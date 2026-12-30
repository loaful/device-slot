package adbbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const defaultReverseCleanupTimeout = 3 * time.Second

// Config configures one lease-bound HostBridge.
type Config struct {
	Meta         LeaseMeta
	Policy       adbproto.Policy
	DialUpstream UpstreamDialer
	// RevSocketRoot is the host-owned directory under which reverse unix
	// sockets are created at <RevSocketRoot>/<leaseID>/<devicePort>.sock.
	// It is always chosen by the host, never by the caller (spec §5.3).
	RevSocketRoot string
	// Now overrides the wall clock in tests (and monotonic clock when NowMono
	// is nil and Now returns real time.Now()).
	Now func() time.Time
	// NowMono optionally overrides the monotonic clock in split-clock tests so
	// wall-clock jumps and monotonic elapsed bounds can be exercised independently.
	NowMono func() time.Duration
	// CheckDeadline optionally binds this bridge to an external wall+monotonic
	// DualDeadline captured at lease issuance (so elapsed time between Grant
	// issuance and bridge attach counts against the same monotonic budget).
	CheckDeadline func() error
	// ExpectedUpstreamTransportID optionally pins every host-side ADB transport
	// selection to the exact upstream transport_id observed at approval time so
	// a disconnect/reconnect on the same serial is rejected fail-closed (S2-9).
	// Zero selects by serial alone.
	ExpectedUpstreamTransportID uint64
	// DevToolsInspector optionally overrides /proc inspection in tests.
	DevToolsInspector DevToolsInspector
	// OnBeforeReverseAdd is invoked synchronously before registering a reverse
	// mapping on the device so durable cleanup responsibility is persisted
	// write-ahead before any handset rule exists (S3, S4). If it returns an
	// error, OpenReverse aborts before contacting the device.
	OnBeforeReverseAdd func(serial, leaseID string, fence uint64, devicePort uint16, sockPath string) error
	// OnAfterReverseClean is invoked after a single reverse mapping's removal
	// has been confirmed via reverse:list-forward read-back.
	OnAfterReverseClean func(serial, leaseID string, fence uint64, devicePort uint16) error
	// OnCleanupPending is invoked when reverse mapping removal cannot be
	// confirmed via reverse:list-forward read-back (spec §4, §5.3).
	OnCleanupPending func(serial, detail string) error
	// OnCleanupConfirmed is invoked when VerifyReverseClean confirms no
	// mappings remain on the device.
	OnCleanupConfirmed func(serial string) error
	// ReverseCleanupTimeout bounds upstream reverse:killforward + list-forward
	// confirmation on revocation. Defaults to 3s.
	ReverseCleanupTimeout time.Duration
	// DisableExpiryTimer disables the automatic wall/monotonic expiry timer
	// (useful in deterministic unit tests that control Now directly).
	DisableExpiryTimer bool
}

type reverseState int

const (
	revOpening reverseState = iota + 1
	revActive
	revClosing
)

// HostBridge is the host-side authority for one leased Android slot.
// It enforces the service allowlist, fence and deadline admission/I/O checks,
// the synchronous revocation barrier, and host-owned reverse unix sockets.
type fencedClosable interface {
	forceClose()
}

type HostBridge struct {
	cfg         Config
	policy      adbproto.Policy
	enrolledSet map[string]bool
	createdAt   time.Time
	createdMono time.Duration
	expiresWall time.Time
	ttl         time.Duration

	// ioMu serializes enterIO/open registration (RLock) against Revoke (Lock)
	// so ioWG.Add(1) can never race with ioWG.Wait(), and protects reverse
	// state transitions and cleanupPending/cleanupErr.
	ioMu         sync.RWMutex
	revoked      bool
	revokeReason envelope.Code
	streams      map[fencedClosable]struct{}
	barrierHooks map[uint64]func()
	nextHookID   uint64
	reverses     map[uint16]*reverseEntry
	closing      []*reverseEntry
	cleanupPend  bool
	cleanupErr   error
	persistErr   error

	ioWG       sync.WaitGroup
	genCtx     context.Context
	genCancel  context.CancelFunc
	done       chan struct{}
	revokeOnce sync.Once
	revokeDone chan struct{}

	// cleanups counts the deferred device housekeeping that runs (GoCleanup),
	// and noCleanup is closed when the last of it is done. Not a WaitGroup:
	// a capture may end, and register its own, while the lease owner waits.
	cleanupMu sync.Mutex
	cleanups  int
	noCleanup chan struct{}
	revokeErr error
	stopTimer func() bool
	timerGen  uint64
}

type reverseEntry struct {
	port     uint16
	sockPath string
	state    reverseState

	mu      sync.Mutex
	ln      net.Listener
	closed  bool
	streams map[*fencedStream]struct{}
	doneWG  sync.WaitGroup

	// closeDone is closed when device-side teardown/reconciliation finishes
	// (recording closeErr before closing closeDone).
	closeDone chan struct{}
	closeErr  error
}

type reverseTarget struct {
	port     uint16
	sockPath string
}

// New constructs and starts a HostBridge for one granted lease.
func New(cfg Config) (*HostBridge, error) {
	if cfg.Meta.Serial == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge requires a non-empty slot serial")
	}
	if cfg.Meta.LeaseID == "" || sanitize.Check(sanitize.ID, cfg.Meta.LeaseID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge requires a valid lease id, got %q", cfg.Meta.LeaseID)
	}
	if cfg.Meta.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge requires a positive lease fence")
	}
	if cfg.DialUpstream == nil {
		return nil, envelope.New(envelope.CodeInternal, "host bridge requires an UpstreamDialer")
	}
	if !adbproto.ValidProfile(cfg.Policy.Profile) {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge requires a valid explicit policy profile, got %q", cfg.Policy.Profile)
	}
	if !adbproto.ValidProfile(cfg.Meta.Profile) {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge requires a valid explicit lease profile, got %q", cfg.Meta.Profile)
	}
	if cfg.Meta.Profile != cfg.Policy.Profile {
		return nil, envelope.New(envelope.CodeInvalidInput, "host bridge policy profile %q does not match lease profile %q", cfg.Policy.Profile, cfg.Meta.Profile)
	}
	if cfg.Meta.TransportID == 0 {
		cfg.Meta.TransportID = 1
	}
	if cfg.ReverseCleanupTimeout <= 0 {
		cfg.ReverseCleanupTimeout = defaultReverseCleanupTimeout
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	createdAt := nowFn()
	var createdMono time.Duration
	if cfg.NowMono != nil {
		createdMono = cfg.NowMono()
	}
	var (
		expiresWall time.Time
		ttl         time.Duration
	)
	if !cfg.Meta.ExpiresAt.IsZero() {
		// Strip any monotonic component so wall-clock comparisons stay true
		// across OS sleep/wake when the monotonic clock freezes (spec §8).
		expiresWall = cfg.Meta.ExpiresAt.UTC().Round(0)
		cfg.Meta.ExpiresAt = expiresWall
		ttl = expiresWall.Sub(createdAt.UTC().Round(0))
	}

	genCtx, genCancel := context.WithCancel(context.Background())
	enrolled := make(map[string]bool, len(cfg.Meta.EnrolledPackages))
	for _, pkg := range cfg.Meta.EnrolledPackages {
		if p := strings.TrimSpace(pkg); p != "" {
			enrolled[p] = true
		}
	}

	b := &HostBridge{
		cfg:          cfg,
		policy:       cfg.Policy,
		enrolledSet:  enrolled,
		createdAt:    createdAt,
		createdMono:  createdMono,
		expiresWall:  expiresWall,
		ttl:          ttl,
		streams:      map[fencedClosable]struct{}{},
		barrierHooks: map[uint64]func(){},
		reverses:     map[uint16]*reverseEntry{},
		genCtx:       genCtx,
		genCancel:    genCancel,
		done:         make(chan struct{}),
		revokeDone:   make(chan struct{}),
	}
	// HostBridge never lets raw `host:forward:*` / `host:killforward*` through
	// its device-service gate; those stay caller-local in internal/adbadapter.
	b.policy.AllowForward = false
	if b.policy.Profile == adbproto.ProfileInfo || b.policy.Profile == adbproto.ProfileScreen {
		b.policy.AllowReverse = false
		b.policy.AllowChromeDevTools = false
		b.policy.DenyDevTools = true
	}
	if b.policy.Profile == adbproto.ProfileH5 && b.policy.AuthorizeWebViewPID == nil && len(b.enrolledSet) > 0 {
		b.policy.AuthorizeWebViewPID = b.authorizeEnrolledWebViewPID
	}

	if !cfg.DisableExpiryTimer && !cfg.Meta.ExpiresAt.IsZero() {
		if ttl <= 0 {
			_ = b.Revoke(envelope.CodeLeaseExpired)
		} else {
			b.ioMu.Lock()
			b.scheduleExpiryTimerLocked(ttl)
			b.ioMu.Unlock()
		}
	}
	return b, nil
}

func (b *HostBridge) scheduleExpiryTimerLocked(d time.Duration) {
	if b.stopTimer != nil {
		b.stopTimer()
		b.stopTimer = nil
	}
	b.timerGen++
	gen := b.timerGen
	t := time.AfterFunc(d, func() {
		b.ioMu.RLock()
		stale := b.timerGen != gen || b.revoked || !b.isExpiredNow()
		b.ioMu.RUnlock()
		if stale {
			return
		}
		_ = b.Revoke(envelope.CodeLeaseExpired)
	})
	b.stopTimer = t.Stop
}

// ExtendDeadline updates the authoritative lease expiry for an active,
// non-revoked, non-expired bridge generation (used by remote lease_renew).
func (b *HostBridge) ExtendDeadline(newExpires time.Time) error {
	b.ioMu.Lock()
	defer b.ioMu.Unlock()
	if b.revoked {
		return b.closedErrLocked()
	}
	if b.isExpiredNow() {
		go func() { _ = b.Revoke(envelope.CodeLeaseExpired) }()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", b.cfg.Meta.LeaseID, b.cfg.Meta.Fence)
	}
	now := b.now()
	newWall := newExpires.UTC().Round(0)
	if !newWall.After(now.UTC().Round(0)) {
		return envelope.New(envelope.CodeInvalidInput, "renewed expiry must be in the future")
	}
	b.cfg.Meta.ExpiresAt = newWall
	b.expiresWall = newWall
	if b.cfg.NowMono != nil {
		b.ttl = (b.cfg.NowMono() - b.createdMono) + newWall.Sub(now.UTC().Round(0))
	} else {
		b.ttl = now.Sub(b.createdAt) + newWall.Sub(now.UTC().Round(0))
	}
	if !b.cfg.DisableExpiryTimer {
		b.scheduleExpiryTimerLocked(newWall.Sub(now.UTC().Round(0)))
	}
	return nil
}

func (b *HostBridge) now() time.Time {
	if b.cfg.Now != nil {
		return b.cfg.Now()
	}
	return time.Now()
}

func (b *HostBridge) monoElapsed(now time.Time) time.Duration {
	if b.cfg.NowMono != nil {
		return b.cfg.NowMono() - b.createdMono
	}
	return now.Sub(b.createdAt)
}

// isExpiredNow enforces BOTH wall-clock expiry (stripping Go's monotonic
// component so sleep/wake jumps are always caught) AND monotonic elapsed TTL
// (protecting against backward wall-clock steps, spec §8 / X1).
func (b *HostBridge) isExpiredNow() bool {
	if b.cfg.CheckDeadline != nil && b.cfg.CheckDeadline() != nil {
		return true
	}
	if b.expiresWall.IsZero() {
		return false
	}
	now := b.now()
	if !now.UTC().Round(0).Before(b.expiresWall) {
		return true
	}
	if b.ttl > 0 && b.monoElapsed(now) >= b.ttl {
		return true
	}
	return false
}

// CheckActive returns nil iff this generation is neither revoked nor expired
// on either the wall clock or the monotonic clock.
func (b *HostBridge) CheckActive() error {
	b.ioMu.RLock()
	if b.revoked {
		err := b.closedErrLocked()
		b.ioMu.RUnlock()
		return err
	}
	if b.isExpiredNow() {
		b.ioMu.RUnlock()
		go func() { _ = b.Revoke(envelope.CodeLeaseExpired) }()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", b.cfg.Meta.LeaseID, b.cfg.Meta.Fence)
	}
	b.ioMu.RUnlock()
	return nil
}

// LeaseInfo returns a copy of the bound lease metadata.
func (b *HostBridge) LeaseInfo() LeaseMeta {
	b.ioMu.RLock()
	meta := b.cfg.Meta
	if len(b.cfg.Meta.DeviceProps) > 0 {
		meta.DeviceProps = make(map[string]string, len(b.cfg.Meta.DeviceProps))
		for k, v := range b.cfg.Meta.DeviceProps {
			meta.DeviceProps[k] = v
		}
	}
	if len(b.cfg.Meta.EnrolledPackages) > 0 {
		meta.EnrolledPackages = append([]string(nil), b.cfg.Meta.EnrolledPackages...)
	}
	b.ioMu.RUnlock()
	return meta
}

// Fence returns this bridge generation's monotonic fence.
func (b *HostBridge) Fence() uint64 { return b.cfg.Meta.Fence }

// Done is closed as soon as revocation begins.
func (b *HostBridge) Done() <-chan struct{} { return b.done }

// IsRevoked reports whether this generation has been revoked or expired.
func (b *HostBridge) IsRevoked() bool {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	return b.revoked || b.isExpiredNow()
}

// GoCleanup runs device housekeeping (verified cleanup, journal) off the
// access barrier; WaitCleanup joins it. The lease owner calls WaitCleanup
// before it releases or reuses the slot, and CleanupPending is only read
// after that join.
func (b *HostBridge) GoCleanup(fn func()) {
	b.cleanupMu.Lock()
	if b.cleanups == 0 {
		b.noCleanup = make(chan struct{})
	}
	b.cleanups++
	b.cleanupMu.Unlock()
	go func() {
		defer func() {
			b.cleanupMu.Lock()
			defer b.cleanupMu.Unlock()
			if b.cleanups--; b.cleanups == 0 {
				close(b.noCleanup)
			}
		}()
		fn()
	}()
}

// WaitCleanup joins every GoCleanup started so far.
func (b *HostBridge) WaitCleanup() { _ = b.WaitCleanupContext(context.Background()) }

// WaitCleanupContext is WaitCleanup bounded by ctx.
func (b *HostBridge) WaitCleanupContext(ctx context.Context) error {
	b.cleanupMu.Lock()
	done, running := b.noCleanup, b.cleanups > 0
	b.cleanupMu.Unlock()
	if !running {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CleanupPending reports whether reverse-mapping removal failed confirmation
// and parked this slot as absent: cleanup_pending.
func (b *HostBridge) CleanupPending() bool {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	return b.cleanupPend
}

// CleanupPersistError returns any error encountered while persisting the
// cleanup_pending marker on disk, surfaced separately from the device cleanup
// failure (S4).
func (b *HostBridge) CleanupPersistError() error {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	return b.persistErr
}

// Close revokes the bridge generation cleanly on orderly lease release.
func (b *HostBridge) Close() error {
	return b.Revoke(envelope.CodeLeaseExpired)
}

func (b *HostBridge) closedErrLocked() error {
	code := b.revokeReason
	if code == "" {
		if b.isExpiredNow() {
			code = envelope.CodeLeaseExpired
		} else {
			code = envelope.CodePreempted
		}
	}
	return envelope.New(code, "lease %s (fence %d) is no longer active (%s)", b.cfg.Meta.LeaseID, b.cfg.Meta.Fence, code)
}

func (b *HostBridge) closedErr() error {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	return b.closedErrLocked()
}

func (b *HostBridge) markCleanupPending(detail string) error {
	details := map[string]any{
		"serial": b.cfg.Meta.Serial,
		"detail": detail,
	}
	var persistErr error
	if b.cfg.OnCleanupPending != nil {
		persistErr = b.cfg.OnCleanupPending(b.cfg.Meta.Serial, detail)
		if persistErr != nil {
			details["persist_error"] = persistErr.Error()
		}
	}
	err := envelope.New(
		envelope.CodeCleanupPending,
		"reverse cleanup unconfirmed on %s (%s); slot parked as cleanup_pending",
		b.cfg.Meta.Serial, detail,
	)
	if b.cfg.RevSocketRoot != "" && filepath.Base(b.cfg.RevSocketRoot) == "rev" {
		stateDir := filepath.Dir(b.cfg.RevSocketRoot)
		cleanupPath := filepath.Join(stateDir, "cleanup_pending", b.cfg.Meta.Serial+".json")
		auditPath := filepath.Join(stateDir, "audit.jsonl")
		details["cleanup_pending_path"] = cleanupPath
		details["audit_log_path"] = auditPath
		err.WithHint(fmt.Sprintf("inspect %s and %s, verify reverse rules are cleared, then run `device-slot unpark %s`", cleanupPath, auditPath, b.cfg.Meta.Serial))
		err.WithNextAction("device-slot unpark " + b.cfg.Meta.Serial)
	}
	err.WithDetails(details)
	b.ioMu.Lock()
	b.cleanupPend = true
	if b.cleanupErr == nil {
		b.cleanupErr = err
	}
	if persistErr != nil && b.persistErr == nil {
		b.persistErr = persistErr
	}
	b.ioMu.Unlock()
	return err
}

// dialUpstreamWithCancel dials upstream and binds conn's I/O lifetime to ctx
// so caller cancellation OR generation Revoke unblocks any stalled read/write
// promptly (S4).
func dialUpstreamWithCancel(ctx context.Context, dial UpstreamDialer, fallbackTimeout time.Duration) (net.Conn, func(), error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else if fallbackTimeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(fallbackTimeout))
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
		_ = conn.Close()
	})
	return conn, func() { _ = stopAbort() }, nil
}

// beginOp registers an in-flight bridge operation under ioMu so Revoke joins
// it before returning. Returns a context cancelled on caller cancel OR revoke.
func (b *HostBridge) beginOp(ctx context.Context) (context.Context, func(), error) {
	b.ioMu.RLock()
	if b.revoked {
		err := b.closedErrLocked()
		b.ioMu.RUnlock()
		return nil, nil, err
	}
	if b.isExpiredNow() {
		b.ioMu.RUnlock()
		go func() { _ = b.Revoke(envelope.CodeLeaseExpired) }()
		return nil, nil, envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", b.cfg.Meta.LeaseID, b.cfg.Meta.Fence)
	}
	if b.cleanupPend {
		b.ioMu.RUnlock()
		return nil, nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.cfg.Meta.Serial)
	}
	b.ioWG.Add(1)
	b.ioMu.RUnlock()

	opCtx, cancel := context.WithCancel(ctx)
	stopWatch := context.AfterFunc(b.genCtx, cancel)
	release := func() {
		stopWatch()
		cancel()
		b.ioWG.Done()
	}
	return opCtx, release, nil
}

// DeviceFeatures queries the leased device's advertised features from the
// upstream ADB server and intersects them with adbproto.SupportedFeatures.
// Under ProfileInfo, returns an empty feature list so stock adb uses plain
// single-line legacy getprop queries rather than shell_v2/abb/sendrecv_v2.
func (b *HostBridge) DeviceFeatures(ctx context.Context) ([]string, error) {
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if b.policy.Profile == adbproto.ProfileScreen {
		return nil, &adbproto.ServiceNotAllowedError{Service: "device_features", Reason: "screen-only rights forbid ADB device features"}
	}
	if b.policy.Profile == adbproto.ProfileInfo {
		return nil, nil
	}

	if b.cfg.ExpectedUpstreamTransportID > 0 {
		if err := b.verifyUpstreamTransport(opCtx); err != nil {
			return nil, err
		}
	}
	conn, stopAbort, err := dialUpstreamWithCancel(opCtx, b.cfg.DialUpstream, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()

	req := "host-serial:" + b.cfg.Meta.Serial + ":features"
	if err := adbproto.WriteMessage(conn, req); err != nil {
		return nil, err
	}
	raw, err := adbproto.ReadOKAYData(conn)
	if err != nil {
		return nil, err
	}
	return adbproto.IntersectFeatures(strings.Split(raw, ",")), nil
}

// DeviceInfo queries the leased device's state and fixed read-only model/SDK
// properties using strictly host-built upstream operations with zero caller
// input passed through (v0.3.0 spec §6).
func (b *HostBridge) DeviceInfo(ctx context.Context) (DeviceInfo, error) {
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return DeviceInfo{}, err
	}
	defer release()

	if b.policy.Profile == adbproto.ProfileScreen {
		return DeviceInfo{}, &adbproto.ServiceNotAllowedError{Service: "device_info", Reason: "screen-only rights forbid ADB device info and state"}
	}
	if b.cfg.ExpectedUpstreamTransportID > 0 {
		if err := b.verifyUpstreamTransport(opCtx); err != nil {
			return DeviceInfo{}, err
		}
	}
	state, err := b.queryDeviceState(opCtx)
	if err != nil {
		return DeviceInfo{}, err
	}
	props := make(map[string]string, len(adbproto.InfoPropKeys))
	for _, key := range adbproto.InfoPropKeys {
		val, perr := b.readFixedProp(opCtx, key)
		if perr != nil {
			if opCtx.Err() != nil {
				return DeviceInfo{}, b.closedErr()
			}
			if envelope.As(perr).Code == envelope.CodeSlotOffline {
				return DeviceInfo{}, perr
			}
			continue
		}
		if val != "" {
			props[key] = val
		}
	}
	return DeviceInfo{
		Serial: b.cfg.Meta.Serial,
		State:  state,
		Props:  props,
	}, nil
}

func (b *HostBridge) queryDeviceState(ctx context.Context) (string, error) {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	req := "host-serial:" + b.cfg.Meta.Serial + ":get-state"
	if err := adbproto.WriteMessage(conn, req); err != nil {
		return "", err
	}
	raw, err := adbproto.ReadOKAYData(conn)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(sanitize.Strip(raw)), nil
}

func (b *HostBridge) readFixedProp(ctx context.Context, canonicalKey string) (string, error) {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := b.selectTransport(conn); err != nil {
		return "", err
	}
	// Strictly host-built command from the static allowlist; never caller bytes.
	if err := adbproto.SendRequest(conn, "shell:getprop "+canonicalKey); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(conn, 512))
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(sanitize.Strip(string(raw)))
	if idx := strings.IndexByte(line, '\n'); idx >= 0 {
		line = strings.TrimSpace(line[:idx])
	}
	return line, nil
}

// infoPropStream serves one host-fetched read-only property value and refuses
// caller writes so no caller input can ever reach the device under ProfileInfo.
type infoPropStream struct {
	bridge *HostBridge
	mu     sync.Mutex
	buf    []byte
	closed atomic.Bool
}

func (s *infoPropStream) enterIO() error {
	if s.closed.Load() {
		return s.bridge.closedErr()
	}
	s.bridge.ioMu.RLock()
	if s.closed.Load() || s.bridge.revoked {
		err := s.bridge.closedErrLocked()
		s.bridge.ioMu.RUnlock()
		return err
	}
	if s.bridge.isExpiredNow() {
		s.bridge.ioMu.RUnlock()
		go func() { _ = s.bridge.Revoke(envelope.CodeLeaseExpired) }()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", s.bridge.cfg.Meta.LeaseID, s.bridge.cfg.Meta.Fence)
	}
	s.bridge.ioWG.Add(1)
	s.bridge.ioMu.RUnlock()
	return nil
}

func (s *infoPropStream) Read(p []byte) (int, error) {
	if err := s.enterIO(); err != nil {
		return 0, err
	}
	defer s.bridge.ioWG.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return 0, s.bridge.closedErr()
	}
	if len(s.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *infoPropStream) Write(_ []byte) (int, error) {
	if err := s.enterIO(); err != nil {
		return 0, err
	}
	defer s.bridge.ioWG.Done()
	return 0, &adbproto.ServiceNotAllowedError{
		Service: "stdin",
		Reason:  "info rights are read-only and refuse caller input",
	}
}

func (s *infoPropStream) forceClose() {
	s.closed.Store(true)
	s.mu.Lock()
	s.buf = nil
	s.mu.Unlock()
}

func (s *infoPropStream) Close() error {
	s.forceClose()
	if s.bridge != nil {
		s.bridge.ioMu.Lock()
		delete(s.bridge.streams, s)
		s.bridge.ioMu.Unlock()
	}
	return nil
}

// MarkCleanupPending parks this bridge generation as cleanup_pending and
// invokes OnCleanupPending so durable state records the unconfirmed device
// cleanup obligation (used by host-managed reverse and screen teardown).
func (b *HostBridge) MarkCleanupPending(detail string) error {
	return b.markCleanupPending(detail)
}

// RegisterBarrierHook registers a synchronous callback invoked during Phase 1
// of Revoke (the data-plane revocation barrier) alongside closing all active
// device streams. If the bridge is already revoked, fn is invoked immediately
// and a no-op unregister func is returned.
func (b *HostBridge) RegisterBarrierHook(fn func()) func() {
	if fn == nil {
		return func() {}
	}
	b.ioMu.Lock()
	if b.revoked {
		b.ioMu.Unlock()
		fn()
		return func() {}
	}
	b.nextHookID++
	id := b.nextHookID
	b.barrierHooks[id] = fn
	b.ioMu.Unlock()
	return func() {
		b.ioMu.Lock()
		delete(b.barrierHooks, id)
		b.ioMu.Unlock()
	}
}

// openHostInternalStream opens a host-constructed device service stream under
// the active lease's fence, deadline, transport pinning, and revocation
// barrier without exposing that service to the caller-facing allowlist.
func (b *HostBridge) openHostInternalStream(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	conn, stopAbort, err := dialUpstreamWithCancel(opCtx, b.cfg.DialUpstream, 5*time.Second)
	if err != nil {
		return nil, err
	}
	fs := &fencedStream{
		bridge: b,
		conn:   conn,
	}
	// Admit the stream BEFORE any byte goes upstream (v0.9.0 spec §11): a
	// Revoke, expiry, park, or requester cancel that landed while the dial
	// was in flight sends neither the transport selection nor the service
	// string. Once admitted, Revoke force-closes the stream like any other.
	if err := b.admitStream(opCtx, fs); err != nil {
		stopAbort()
		_ = conn.Close()
		return nil, err
	}
	if err := b.selectTransport(conn); err != nil {
		stopAbort()
		_ = fs.Close()
		return nil, b.openErr(err)
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		stopAbort()
		_ = fs.Close()
		return nil, b.openErr(err)
	}
	stopAbort()
	_ = conn.SetDeadline(time.Time{})
	return fs, nil
}

// admitStream registers fs as a live device stream, or refuses it when the
// bridge was revoked, expired, or parked, or the requester went away.
func (b *HostBridge) admitStream(opCtx context.Context, fs *fencedStream) error {
	b.ioMu.Lock()
	defer b.ioMu.Unlock()
	if b.revoked || b.isExpiredNow() || b.cleanupPend {
		if b.cleanupPend && !b.revoked {
			return envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.cfg.Meta.Serial)
		}
		return b.closedErrLocked()
	}
	if err := opCtx.Err(); err != nil {
		return err
	}
	b.streams[fs] = struct{}{}
	return nil
}

// openErr reports a failed open as the revocation when one raced it, so the
// requester sees the lease state rather than a closed-socket error.
func (b *HostBridge) openErr(err error) error {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	if b.revoked {
		return b.closedErrLocked()
	}
	return err
}

// OpenScrcpySocket opens the exact host-internal abstract socket
// `localabstract:scrcpy_<scid>` for the host-managed screen engine (v0.5.0
// spec §3.1). Caller-facing OpenService continues refusing `localabstract:scrcpy*`.
func (b *HostBridge) OpenScrcpySocket(ctx context.Context, scid uint32) (io.ReadWriteCloser, error) {
	service, err := adbproto.FormatScrcpyAbstractSocket(scid)
	if err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "%v", err)
	}
	return b.openHostInternalStream(ctx, service)
}

// OpenHostSync opens a host-internal `sync:` stream under the lease fence and
// revocation barrier for pushing and reading back the pinned scrcpy-server jar.
func (b *HostBridge) OpenHostSync(ctx context.Context) (io.ReadWriteCloser, error) {
	return b.openHostInternalStream(ctx, "sync:")
}

// OpenHostShell opens a host-internal `shell:<cmd>` stream under the lease
// fence and revocation barrier for launching the host-built screen wrapper.
func (b *HostBridge) OpenHostShell(ctx context.Context, cmd string) (io.ReadWriteCloser, error) {
	if cmd == "" || strings.ContainsRune(cmd, '\x00') {
		return nil, envelope.New(envelope.CodeInvalidInput, "host shell command must be non-empty without NUL bytes")
	}
	return b.openHostInternalStream(ctx, "shell:"+cmd)
}

// RunCleanupShell runs one bounded, host-built shell command on the leased
// device during Phase 2 teardown (after Revoke Phase 1 has closed data
// streams). It enforces serial and optional ExpectedUpstreamTransportID pinning.
func (b *HostBridge) RunCleanupShell(ctx context.Context, cmd string) (string, error) {
	if cmd == "" || strings.ContainsRune(cmd, '\x00') {
		return "", envelope.New(envelope.CodeInvalidInput, "cleanup shell command must be non-empty without NUL bytes")
	}
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, defaultReverseCleanupTimeout)
	if err != nil {
		return "", err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := b.selectTransport(conn); err != nil {
		return "", err
	}
	if err := adbproto.SendRequest(conn, "shell:"+cmd); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(conn, 256*1024))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// RunDeviceShell selects serial on the upstream ADB server without spawning a
// subprocess and executes one bounded host-built shell command (used for
// standalone screen cleanup verification and unpark reconciliation).
func RunDeviceShell(ctx context.Context, dial UpstreamDialer, serial, cmd string) (string, error) {
	if dial == nil {
		return "", envelope.New(envelope.CodeCleanupPending, "upstream dialer unavailable for %s", serial)
	}
	if serial == "" || sanitize.Check(sanitize.ID, serial) != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid serial %q", serial)
	}
	if cmd == "" || strings.ContainsRune(cmd, '\x00') {
		return "", envelope.New(envelope.CodeInvalidInput, "device shell command must be non-empty without NUL bytes")
	}
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, dial, defaultReverseCleanupTimeout)
	if err != nil {
		return "", err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := selectTransport(conn, serial); err != nil {
		return "", err
	}
	if err := adbproto.SendRequest(conn, "shell:"+cmd); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(conn, 256*1024))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// OpenService opens one authorized device service stream for the active lease.
func (b *HostBridge) OpenService(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	return b.OpenServiceWithFence(ctx, b.cfg.Meta.Fence, service)
}

// OpenServiceWithFence enforces an explicit caller-supplied fence (used by
// tunnel frames in Goal 04 and stale-fence tests in Goal 03, spec §4).
func (b *HostBridge) OpenServiceWithFence(ctx context.Context, fence uint64, service string) (io.ReadWriteCloser, error) {
	if fence != b.cfg.Meta.Fence {
		return nil, envelope.New(
			envelope.CodeFenceMismatch,
			"presented fence %d does not match active fence %d for lease %s",
			fence, b.cfg.Meta.Fence, b.cfg.Meta.LeaseID,
		)
	}
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if err := b.policy.AuthorizeDeviceService(opCtx, service); err != nil {
		return nil, err
	}

	// Under ProfileInfo, answer strictly from host-built operations and never
	// pass caller bytes to upstream ADB (v0.3.0 spec §6).
	if b.policy.Profile == adbproto.ProfileInfo {
		canonicalKey, ok := adbproto.CanonicalInfoProp(service)
		if !ok {
			return nil, &adbproto.ServiceNotAllowedError{
				Service: service,
				Reason:  "info rights allow only fixed read-only device state and model/SDK properties",
			}
		}
		val, perr := b.readFixedProp(opCtx, canonicalKey)
		if perr != nil {
			return nil, perr
		}
		var body []byte
		if val != "" {
			body = []byte(val + "\n")
		}
		is := &infoPropStream{bridge: b, buf: body}
		b.ioMu.Lock()
		if b.revoked || b.isExpiredNow() || b.cleanupPend {
			err := b.closedErrLocked()
			if b.cleanupPend && !b.revoked {
				err = envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.cfg.Meta.Serial)
			}
			b.ioMu.Unlock()
			is.forceClose()
			return nil, err
		}
		b.streams[is] = struct{}{}
		b.ioMu.Unlock()
		return is, nil
	}

	conn, stopAbort, err := dialUpstreamWithCancel(opCtx, b.cfg.DialUpstream, 5*time.Second)
	if err != nil {
		return nil, err
	}
	fs := &fencedStream{
		bridge: b,
		conn:   conn,
	}
	// Admit the stream BEFORE any byte goes upstream (v0.9.0 spec §11): a
	// Revoke, expiry, park, or requester cancel that landed while the dial
	// was in flight sends neither the transport selection nor the service
	// string. Once admitted, Revoke force-closes the stream like any other.
	if err := b.admitStream(opCtx, fs); err != nil {
		stopAbort()
		_ = conn.Close()
		return nil, err
	}
	if err := b.selectTransport(conn); err != nil {
		stopAbort()
		_ = fs.Close()
		return nil, b.openErr(err)
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		stopAbort()
		_ = fs.Close()
		return nil, b.openErr(err)
	}
	stopAbort()
	_ = conn.SetDeadline(time.Time{})
	if b.policy.InspectInstallRestriction && adbproto.IsPackageInstallService(service) {
		return wrapInstallGuardStream(fs, adbproto.IsShellV2FramedService(service)), nil
	}
	return fs, nil
}

// OpenReverse binds a host-chosen 0600 AF_UNIX socket under RevSocketRoot and
// registers `reverse:forward:norebind:tcp:<D>;localfilesystem:<hostSock>` on
// the leased device (spec §5.3, H4, H8, X8).
func (b *HostBridge) OpenReverse(ctx context.Context, devicePort uint16, onAccept func(io.ReadWriteCloser)) error {
	return b.OpenReverseWithFence(ctx, b.cfg.Meta.Fence, devicePort, onAccept)
}

// OpenReverseWithFence enforces an explicit fence before opening a reverse mapping.
func (b *HostBridge) OpenReverseWithFence(ctx context.Context, fence uint64, devicePort uint16, onAccept func(io.ReadWriteCloser)) error {
	if fence != b.cfg.Meta.Fence {
		return envelope.New(
			envelope.CodeFenceMismatch,
			"presented fence %d does not match active fence %d for lease %s",
			fence, b.cfg.Meta.Fence, b.cfg.Meta.LeaseID,
		)
	}
	if !b.policy.AllowReverse {
		return envelope.New(envelope.CodeReverseUnsupported, "reverse port forwarding is disallowed under this lease policy")
	}
	if devicePort < adbproto.MinReverseDevicePort {
		return envelope.New(envelope.CodeInvalidInput, "reverse device port %d must be in 1024..65535", devicePort)
	}
	if onAccept == nil {
		return envelope.New(envelope.CodeInvalidInput, "reverse mapping requires an accept callback")
	}
	if b.cfg.RevSocketRoot == "" {
		return envelope.New(envelope.CodeInternal, "host bridge has no reverse socket root configured")
	}

	leaseRevDir := filepath.Join(b.cfg.RevSocketRoot, b.cfg.Meta.LeaseID)
	sockPath := filepath.Join(leaseRevDir, fmt.Sprintf("%d.sock", devicePort))
	if len(sockPath) > adbproto.MaxUnixSocketPathBytes {
		return envelope.New(
			envelope.CodeInternal,
			"host reverse unix socket path %q is %d bytes (macOS limit %d); use a shorter reverse root",
			sockPath, len(sockPath), adbproto.MaxUnixSocketPathBytes,
		)
	}

	// Atomically reserve devicePort and its share of MaxReverseMappingsPerLease
	// BEFORE touching the filesystem or device (fixes S3 concurrent same-port race
	// and tracks pending registrations for S1/S2).
	entry := &reverseEntry{
		port:      devicePort,
		sockPath:  sockPath,
		state:     revOpening,
		streams:   map[*fencedStream]struct{}{},
		closeDone: make(chan struct{}),
	}

	b.ioMu.Lock()
	if b.revoked {
		err := b.closedErrLocked()
		b.ioMu.Unlock()
		return err
	}
	if b.isExpiredNow() {
		b.ioMu.Unlock()
		go func() { _ = b.Revoke(envelope.CodeLeaseExpired) }()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", b.cfg.Meta.LeaseID, b.cfg.Meta.Fence)
	}
	if b.cleanupPend {
		b.ioMu.Unlock()
		return envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.cfg.Meta.Serial)
	}
	if _, exists := b.reverses[devicePort]; exists {
		b.ioMu.Unlock()
		return envelope.New(envelope.CodeAlreadyLeased, "reverse device port %d is already mapped on lease %s", devicePort, b.cfg.Meta.LeaseID)
	}
	if len(b.reverses) >= adbproto.MaxReverseMappingsPerLease {
		b.ioMu.Unlock()
		return envelope.New(envelope.CodeInvalidInput, "lease %s already has the maximum %d reverse mappings", b.cfg.Meta.LeaseID, adbproto.MaxReverseMappingsPerLease)
	}
	b.reverses[devicePort] = entry
	b.ioWG.Add(1)
	b.ioMu.Unlock()

	opCtx, cancel := context.WithCancel(ctx)
	stopWatch := context.AfterFunc(b.genCtx, cancel)
	defer func() {
		stopWatch()
		cancel()
		b.ioWG.Done()
	}()

	releaseLocalReservation := func() {
		b.ioMu.Lock()
		if b.reverses[devicePort] == entry {
			delete(b.reverses, devicePort)
		}
		b.ioMu.Unlock()
		close(entry.closeDone)
	}

	if err := os.MkdirAll(leaseRevDir, 0o700); err != nil {
		releaseLocalReservation()
		return envelope.New(envelope.CodeInternal, "create reverse socket dir %s: %v", leaseRevDir, err)
	}
	if err := os.Chmod(leaseRevDir, 0o700); err != nil {
		releaseLocalReservation()
		return envelope.New(envelope.CodeInternal, "chmod reverse socket dir %s: %v", leaseRevDir, err)
	}
	// Only this reserved entry owns sockPath now; remove any leftover file from
	// a crashed prior run before binding.
	_ = os.Remove(sockPath)

	// Strictly AF_UNIX — never TCP (spec §5.3, H4, H8, archtest).
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		releaseLocalReservation()
		return envelope.New(envelope.CodeInternal, "listen host reverse unix socket %s: %v", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		releaseLocalReservation()
		return envelope.New(envelope.CodeInternal, "chmod host reverse unix socket %s: %v", sockPath, err)
	}

	entry.mu.Lock()
	entry.ln = ln
	entry.mu.Unlock()

	// Persist write-ahead reverse cleanup obligation BEFORE registering any
	// mapping on the handset so SIGKILL or an unwritable cleanup_pending dir
	// cannot lose device-side cleanup responsibility (S3, S4).
	if b.cfg.OnBeforeReverseAdd != nil {
		if err := b.cfg.OnBeforeReverseAdd(b.cfg.Meta.Serial, b.cfg.Meta.LeaseID, b.cfg.Meta.Fence, devicePort, sockPath); err != nil {
			_ = ln.Close()
			_ = os.Remove(sockPath)
			releaseLocalReservation()
			return err
		}
	}

	// Register reverse mapping on the device using norebind so any pre-existing
	// rule on the handset is never silently overwritten (spec §5.3, X8).
	if opCtx.Err() != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		retireErr := b.retireReverseTargets([]reverseTarget{{port: devicePort, sockPath: sockPath}})
		releaseLocalReservation()
		if retireErr != nil {
			return retireErr
		}
		return b.closedErr()
	}
	sent, regErr := b.registerDeviceReverse(opCtx, devicePort, sockPath)
	if regErr != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)

		// If the reverse command was never sent, or adbd returned an explicit
		// FAIL (e.g. norebind rejection), our rule was not installed and any
		// pre-existing rule on the device stays untouched.
		var wf *adbproto.WireFailError
		if !sent || errors.As(regErr, &wf) {
			retireErr := b.retireReverseTargets([]reverseTarget{{port: devicePort, sockPath: sockPath}})
			releaseLocalReservation()
			if retireErr != nil {
				return retireErr
			}
			return regErr
		}

		// Ambiguous failure after sending the reverse command (EOF, timeout,
		// cancel, I/O error): adbd may have installed our host-owned rule
		// before the reply was lost (S1). Transition to revClosing and
		// reconcile our exact sockPath before releasing the port or returning.
		b.ioMu.Lock()
		entry.state = revClosing
		b.closing = append(b.closing, entry)
		b.ioMu.Unlock()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), b.cfg.ReverseCleanupTimeout)
		reconErr := b.reconcileAmbiguousReverse(cleanupCtx, reverseTarget{port: devicePort, sockPath: sockPath}, regErr)
		cleanupCancel()

		b.ioMu.Lock()
		entry.closeErr = reconErr
		if b.reverses[devicePort] == entry {
			delete(b.reverses, devicePort)
		}
		b.ioMu.Unlock()
		close(entry.closeDone)

		if reconErr != nil {
			return reconErr
		}
		return regErr
	}

	b.ioMu.Lock()
	if b.revoked || b.isExpiredNow() || b.cleanupPend {
		retErr := b.closedErrLocked()
		entry.state = revClosing
		b.closing = append(b.closing, entry)
		b.ioMu.Unlock()

		_ = ln.Close()
		_ = os.Remove(sockPath)
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), b.cfg.ReverseCleanupTimeout)
		cleanErr := b.removeAndVerifyReverse(cleanupCtx, []reverseTarget{{port: devicePort, sockPath: sockPath}})
		cleanupCancel()

		b.ioMu.Lock()
		entry.closeErr = cleanErr
		if b.reverses[devicePort] == entry {
			delete(b.reverses, devicePort)
		}
		b.ioMu.Unlock()
		close(entry.closeDone)
		if cleanErr != nil {
			return cleanErr
		}
		return retErr
	}
	entry.state = revActive
	b.ioWG.Add(1)
	entry.doneWG.Add(1)
	b.ioMu.Unlock()

	go b.acceptReverseLoop(entry, onAccept)
	return nil
}

// reconcileAmbiguousReverse checks whether an ambiguous reverse registration
// actually installed our exact host-owned sockPath on the device (S1).
//   - If list-forward succeeds and our exact sockPath is absent: clean (preserves
//     any unrelated pre-existing rule).
//   - If our exact sockPath IS present: kills tcp:<D> and confirms removal via
//     list-forward, parking cleanup_pending if removal cannot be confirmed.
//   - If list-forward fails: ownership/removal cannot be confirmed, so parks
//     cleanup_pending.
func (b *HostBridge) reconcileAmbiguousReverse(ctx context.Context, target reverseTarget, regErr error) error {
	listed, listErr := b.listDeviceReverses(ctx)
	if listErr != nil {
		detail := fmt.Sprintf("ambiguous reverse add tcp:%d (%v) and list-forward failed (%v)", target.port, regErr, listErr)
		return b.markCleanupPending(detail)
	}
	matched, malformed := reverseListMatchesExact(listed, target)
	if malformed != "" {
		detail := fmt.Sprintf("ambiguous reverse add tcp:%d (%v) and unparseable list-forward row %q", target.port, regErr, malformed)
		return b.markCleanupPending(detail)
	}
	if !matched {
		return b.retireReverseTargets([]reverseTarget{target})
	}
	return b.removeAndVerifyReverse(ctx, []reverseTarget{target})
}

// parseReverseListLine parses one AOSP `reverse:list-forward` row formatted as
// `<transport> <source> <dest>` where `<dest>` is the verbatim remainder after
// the second space (preserving spaces in host-owned unix socket paths).
func parseReverseListLine(line string) (transport, source, dest string, ok bool) {
	transport, rest, has1 := strings.Cut(line, " ")
	if !has1 || transport == "" {
		return "", "", "", false
	}
	source, dest, has2 := strings.Cut(rest, " ")
	if !has2 || source == "" || dest == "" {
		return "", "", "", false
	}
	return transport, source, dest, true
}

func reverseListMatchesExact(listed []string, target reverseTarget) (matched bool, malformed string) {
	portTok := fmt.Sprintf("tcp:%d", target.port)
	sockTok := "localfilesystem:" + target.sockPath
	for _, line := range listed {
		_, source, dest, ok := parseReverseListLine(line)
		if !ok {
			return false, line
		}
		if source == portTok && dest == sockTok {
			return true, ""
		}
	}
	return false, ""
}

func (b *HostBridge) acceptReverseLoop(entry *reverseEntry, onAccept func(io.ReadWriteCloser)) {
	defer b.ioWG.Done()
	defer entry.doneWG.Done()

	entry.mu.Lock()
	ln := entry.ln
	entry.mu.Unlock()
	if ln == nil {
		return
	}

	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		fs := &fencedStream{
			bridge:   b,
			conn:     conn,
			revEntry: entry,
		}
		b.ioMu.RLock()
		if b.revoked || b.isExpiredNow() {
			b.ioMu.RUnlock()
			_ = conn.Close()
			return
		}
		entry.mu.Lock()
		if entry.closed {
			entry.mu.Unlock()
			b.ioMu.RUnlock()
			_ = conn.Close()
			return
		}
		entry.streams[fs] = struct{}{}
		entry.mu.Unlock()
		b.ioMu.RUnlock()

		go onAccept(fs)
	}
}

// CloseReverse stops one reverse mapping, closes its listener and active
// streams, unlinks the unix socket, sends reverse:killforward, and confirms
// removal via reverse:list-forward read-back (spec §5.3).
// The port stays reserved in revClosing until confirmation completes, and
// Revoke joins this cleanup before returning (S2).
func (b *HostBridge) CloseReverse(ctx context.Context, devicePort uint16) error {
	b.ioMu.Lock()
	alreadyRevoked := b.revoked
	entry, ok := b.reverses[devicePort]
	if !ok {
		b.ioMu.Unlock()
		if alreadyRevoked {
			<-b.revokeDone
			return b.revokeErr
		}
		return nil
	}
	switch entry.state {
	case revClosing:
		b.ioMu.Unlock()
		<-entry.closeDone
		return entry.closeErr
	case revOpening:
		b.ioMu.Unlock()
		return envelope.New(envelope.CodeResourceLocked, "reverse device port %d is still registering", devicePort)
	}
	entry.state = revClosing
	b.closing = append(b.closing, entry)
	b.ioMu.Unlock()

	closeReverseEntry(entry)
	// Always bound device-side reverse cleanup by ReverseCleanupTimeout while
	// preserving any earlier caller deadline so a stalled killforward cannot
	// block a joining Revoke indefinitely (S4).
	cleanupCtx, cancel := context.WithTimeout(ctx, b.cfg.ReverseCleanupTimeout)
	defer cancel()
	err := b.removeAndVerifyReverse(cleanupCtx, []reverseTarget{{port: entry.port, sockPath: entry.sockPath}})

	b.ioMu.Lock()
	entry.closeErr = err
	if b.reverses[devicePort] == entry {
		delete(b.reverses, devicePort)
	}
	b.ioMu.Unlock()
	close(entry.closeDone)
	return err
}

// ListReverse returns the sorted device ports currently active on this lease.
func (b *HostBridge) ListReverse(_ context.Context) ([]uint16, error) {
	b.ioMu.RLock()
	defer b.ioMu.RUnlock()
	if b.revoked || b.isExpiredNow() {
		return nil, b.closedErrLocked()
	}
	ports := make([]uint16, 0, len(b.reverses))
	for p, entry := range b.reverses {
		if entry.state == revActive {
			ports = append(ports, p)
		}
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i] < ports[j] })
	return ports, nil
}

// Revoke executes the two-phase revocation barrier (spec §4, X1, A8, H9):
//  1. Access barrier: synchronously refuses new ops/I/O, cancels every in-flight
//     control handshake, closes every live service stream, closes every reverse
//     unix listener and accepted stream, unlinks reverse socket files, and joins
//     all active bridge I/O goroutines. Zero bytes from this generation can reach
//     the device after this step.
//  2. Device cleanup: sends `reverse:killforward` per active mapping, joins any
//     in-flight CloseReverse / ambiguous-registration reconciliation (S1, S2), and
//     verifies removal via `reverse:list-forward`. If any removal was unconfirmed
//     (including an earlier CloseReverse), surfaces CodeCleanupPending.
func (b *HostBridge) Revoke(reason envelope.Code) error {
	if reason == "" {
		reason = envelope.CodePreempted
	}
	b.revokeOnce.Do(func() {
		defer close(b.revokeDone)

		// Phase 1: serialize with enterIO / OpenService / OpenReverse / CloseReverse.
		b.ioMu.Lock()
		stopTimer := b.stopTimer
		b.stopTimer = nil
		b.revoked = true
		b.revokeReason = reason
		close(b.done)
		b.genCancel()

		streams := make([]fencedClosable, 0, len(b.streams))
		for s := range b.streams {
			streams = append(streams, s)
		}
		b.streams = map[fencedClosable]struct{}{}

		hooks := make([]func(), 0, len(b.barrierHooks))
		for _, fn := range b.barrierHooks {
			hooks = append(hooks, fn)
		}
		b.barrierHooks = map[uint64]func(){}

		var revokeOwned []*reverseEntry
		for _, r := range b.reverses {
			if r.state == revActive {
				r.state = revClosing
				b.closing = append(b.closing, r)
				revokeOwned = append(revokeOwned, r)
			}
		}
		b.ioMu.Unlock()

		if stopTimer != nil {
			stopTimer()
		}

		// Close and force-unblock every active device stream, registered
		// data-plane barrier hook (e.g. screen media/input lanes), and reverse socket.
		for _, s := range streams {
			s.forceClose()
		}
		for _, fn := range hooks {
			fn()
		}
		targets := make([]reverseTarget, 0, len(revokeOwned))
		for _, r := range revokeOwned {
			closeReverseEntry(r)
			targets = append(targets, reverseTarget{port: r.port, sockPath: r.sockPath})
		}

		// Join every in-flight Read/Write/OpenService/DeviceFeatures/OpenReverse/Accept goroutine.
		// Once Wait returns, no goroutine of this generation can touch upstream I/O.
		b.ioWG.Wait()

		// Phase 2: device-side reverse cleanup for entries owned by Revoke.
		var ownErr error
		if len(targets) > 0 {
			sort.Slice(targets, func(i, j int) bool { return targets[i].port < targets[j].port })
			cleanupCtx, cancel := context.WithTimeout(context.Background(), b.cfg.ReverseCleanupTimeout)
			ownErr = b.removeAndVerifyReverse(cleanupCtx, targets)
			cancel()
		}
		for _, r := range revokeOwned {
			b.ioMu.Lock()
			r.closeErr = ownErr
			if b.reverses[r.port] == r {
				delete(b.reverses, r.port)
			}
			b.ioMu.Unlock()
			close(r.closeDone)
		}

		// Join every in-flight CloseReverse and ambiguous OpenReverse rollback (S1, S2).
		b.ioMu.Lock()
		allClosing := append([]*reverseEntry(nil), b.closing...)
		b.ioMu.Unlock()
		for _, r := range allClosing {
			<-r.closeDone
		}

		// Surface cleanup_pending if ANY removal in this generation failed confirmation.
		b.ioMu.Lock()
		cleanupErr := b.cleanupErr
		b.ioMu.Unlock()
		if ownErr != nil {
			b.revokeErr = ownErr
		} else if cleanupErr != nil {
			b.revokeErr = cleanupErr
		} else {
			for _, r := range allClosing {
				if r.closeErr != nil {
					b.revokeErr = r.closeErr
					break
				}
			}
		}

		if b.cfg.RevSocketRoot != "" {
			_ = os.RemoveAll(filepath.Join(b.cfg.RevSocketRoot, b.cfg.Meta.LeaseID))
		}
	})
	<-b.revokeDone
	return b.revokeErr
}

// VerifyReverseClean queries `reverse:list-forward` on the upstream ADB server
// and clears the slot's cleanup_pending state only when zero mappings remain.
func (b *HostBridge) VerifyReverseClean(ctx context.Context) error {
	listed, err := b.listDeviceReverses(ctx)
	if err != nil {
		return envelope.New(envelope.CodeCleanupPending, "unable to confirm clean reverse list on %s: %v", b.cfg.Meta.Serial, err)
	}
	if len(listed) > 0 {
		return envelope.New(envelope.CodeCleanupPending, "reverse mappings still present on %s: %s", b.cfg.Meta.Serial, strings.Join(listed, "; "))
	}
	b.ioMu.Lock()
	b.cleanupPend = false
	b.cleanupErr = nil
	b.ioMu.Unlock()
	if b.cfg.OnCleanupConfirmed != nil {
		return b.cfg.OnCleanupConfirmed(b.cfg.Meta.Serial)
	}
	return nil
}

// VerifyDeviceReverseClean selects the exact serial on the upstream ADB server
// without executing any subprocess, reads `reverse:list-forward`, and returns
// nil ONLY when the device responds cleanly with zero active reverse mappings
// (spec §5.3, S5). Any transport error, unparseable row, or remaining mapping
// fails closed with CodeCleanupPending.
func VerifyDeviceReverseClean(ctx context.Context, dial UpstreamDialer, serial string) error {
	if dial == nil {
		return envelope.New(envelope.CodeCleanupPending, "cannot verify reverse cleanup on %s: upstream dialer unavailable", serial)
	}
	if serial == "" || sanitize.Check(sanitize.ID, serial) != "" {
		return envelope.New(envelope.CodeInvalidInput, "invalid serial %q for reverse verification", serial)
	}
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, dial, defaultReverseCleanupTimeout)
	if err != nil {
		return envelope.New(envelope.CodeCleanupPending, "unable to reach upstream adb to verify reverse list on %s: %v", serial, err)
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := selectTransport(conn, serial); err != nil {
		return envelope.New(envelope.CodeCleanupPending, "unable to select transport %s for reverse verification: %v", serial, err)
	}
	if err := adbproto.WriteMessage(conn, "reverse:list-forward"); err != nil {
		return envelope.New(envelope.CodeCleanupPending, "write reverse:list-forward on %s: %v", serial, err)
	}
	raw, err := adbproto.ReadOKAYData(conn)
	if err != nil {
		return envelope.New(envelope.CodeCleanupPending, "read reverse:list-forward on %s: %v", serial, err)
	}
	var remaining []string
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line != "" {
			remaining = append(remaining, line)
		}
	}
	if len(remaining) > 0 {
		return envelope.New(
			envelope.CodeCleanupPending,
			"reverse mappings still present on %s: %s",
			serial, strings.Join(remaining, "; "),
		)
	}
	return nil
}

func closeReverseEntry(entry *reverseEntry) {
	entry.mu.Lock()
	entry.closed = true
	ln := entry.ln
	streams := make([]*fencedStream, 0, len(entry.streams))
	for s := range entry.streams {
		streams = append(streams, s)
	}
	entry.streams = map[*fencedStream]struct{}{}
	entry.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	_ = os.Remove(entry.sockPath)
	for _, s := range streams {
		s.forceClose()
	}
	entry.doneWG.Wait()
}

func (b *HostBridge) registerDeviceReverse(ctx context.Context, devicePort uint16, sockPath string) (bool, error) {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, 5*time.Second)
	if err != nil {
		return false, err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := b.selectTransport(conn); err != nil {
		return false, err
	}
	req := fmt.Sprintf("reverse:forward:norebind:tcp:%d;localfilesystem:%s", devicePort, sockPath)
	if err := adbproto.WriteMessage(conn, req); err != nil {
		return true, err
	}
	if err := adbproto.ReadStatus(conn); err != nil {
		return true, err
	}
	// adbd sends a second status frame confirming reverse registration.
	return true, adbproto.ReadStatus(conn)
}

func (b *HostBridge) killDeviceReverse(ctx context.Context, devicePort uint16) error {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, b.cfg.ReverseCleanupTimeout)
	if err != nil {
		return err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := b.selectTransport(conn); err != nil {
		return err
	}
	req := fmt.Sprintf("reverse:killforward:tcp:%d", devicePort)
	if err := adbproto.SendRequest(conn, req); err != nil {
		return err
	}
	return adbproto.ReadStatus(conn)
}

func (b *HostBridge) listDeviceReverses(ctx context.Context) ([]string, error) {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, b.cfg.ReverseCleanupTimeout)
	if err != nil {
		return nil, err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	if err := b.selectTransport(conn); err != nil {
		return nil, err
	}
	if err := adbproto.WriteMessage(conn, "reverse:list-forward"); err != nil {
		return nil, err
	}
	raw, err := adbproto.ReadOKAYData(conn)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, rawLine := range strings.Split(raw, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines, nil
}

func (b *HostBridge) removeAndVerifyReverse(ctx context.Context, targets []reverseTarget) error {
	var failures []string
	for _, t := range targets {
		if err := b.killDeviceReverse(ctx, t.port); err != nil {
			failures = append(failures, fmt.Sprintf("killforward tcp:%d: %v", t.port, err))
		}
	}
	listed, listErr := b.listDeviceReverses(ctx)
	if listErr != nil {
		failures = append(failures, fmt.Sprintf("list-forward read-back: %v", listErr))
	} else {
		for _, line := range listed {
			_, source, dest, ok := parseReverseListLine(line)
			if !ok {
				failures = append(failures, fmt.Sprintf("unparseable list-forward row %q", line))
				continue
			}
			for _, t := range targets {
				portTok := fmt.Sprintf("tcp:%d", t.port)
				sockTok := "localfilesystem:" + t.sockPath
				if source == portTok || dest == sockTok {
					failures = append(failures, fmt.Sprintf("mapping %s still present after killforward (%s)", portTok, line))
					break
				}
			}
		}
	}
	if len(failures) == 0 {
		return b.retireReverseTargets(targets)
	}
	return b.markCleanupPending(strings.Join(failures, "; "))
}

// retireReverseTargets durably removes every confirmed-clean reverse target
// from the persisted lease journal via OnAfterReverseClean. Any journal update
// error parks the slot as cleanup_pending so a barrier never reports clean
// completion while the persisted lease still records unretired reverse targets.
func (b *HostBridge) retireReverseTargets(targets []reverseTarget) error {
	if b.cfg.OnAfterReverseClean == nil || len(targets) == 0 {
		return nil
	}
	var failures []string
	for _, t := range targets {
		if err := b.cfg.OnAfterReverseClean(b.cfg.Meta.Serial, b.cfg.Meta.LeaseID, b.cfg.Meta.Fence, t.port); err != nil {
			failures = append(failures, fmt.Sprintf("retire reverse journal tcp:%d: %v", t.port, err))
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return b.markCleanupPending(strings.Join(failures, "; "))
}

func (b *HostBridge) selectTransport(conn net.Conn) error {
	tid, err := selectTransportID(conn, b.cfg.Meta.Serial)
	if err != nil {
		return err
	}
	if b.cfg.ExpectedUpstreamTransportID > 0 && tid != b.cfg.ExpectedUpstreamTransportID {
		return envelope.New(
			envelope.CodeSlotOffline,
			"device %s reconnected on upstream adb transport %d (expected approved transport %d)",
			b.cfg.Meta.Serial, tid, b.cfg.ExpectedUpstreamTransportID,
		)
	}
	return nil
}

func (b *HostBridge) verifyUpstreamTransport(ctx context.Context) error {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, b.cfg.DialUpstream, 3*time.Second)
	if err != nil {
		return err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()
	return b.selectTransport(conn)
}

func selectTransportID(conn net.Conn, serial string) (uint64, error) {
	if err := adbproto.WriteMessage(conn, "host:tport:serial:"+serial); err != nil {
		return 0, err
	}
	return adbproto.ReadOKAYTransport(conn)
}

func selectTransport(conn net.Conn, serial string) error {
	_, err := selectTransportID(conn, serial)
	return err
}

// fencedStream wraps one live device-side connection (either an opened device
// service or an accepted host-side reverse connection) under the HostBridge's
// revocation barrier.
type fencedStream struct {
	bridge   *HostBridge
	conn     net.Conn
	revEntry *reverseEntry
	closed   atomic.Bool
}

func (s *fencedStream) enterIO() error {
	if s.closed.Load() {
		return s.bridge.closedErr()
	}
	s.bridge.ioMu.RLock()
	if s.closed.Load() || s.bridge.revoked {
		err := s.bridge.closedErrLocked()
		s.bridge.ioMu.RUnlock()
		return err
	}
	if s.bridge.isExpiredNow() {
		s.bridge.ioMu.RUnlock()
		go func() { _ = s.bridge.Revoke(envelope.CodeLeaseExpired) }()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", s.bridge.cfg.Meta.LeaseID, s.bridge.cfg.Meta.Fence)
	}
	s.bridge.ioWG.Add(1)
	s.bridge.ioMu.RUnlock()
	return nil
}

func (s *fencedStream) Read(p []byte) (int, error) {
	if err := s.enterIO(); err != nil {
		return 0, err
	}
	defer s.bridge.ioWG.Done()
	n, err := s.conn.Read(p)
	if err != nil && s.closed.Load() {
		if n > 0 {
			return n, s.bridge.closedErr()
		}
		return 0, s.bridge.closedErr()
	}
	return n, err
}

func (s *fencedStream) Write(p []byte) (int, error) {
	if err := s.enterIO(); err != nil {
		return 0, err
	}
	defer s.bridge.ioWG.Done()
	n, err := s.conn.Write(p)
	if err != nil && s.closed.Load() {
		return n, s.bridge.closedErr()
	}
	return n, err
}

// CloseWrite propagates half-close (SHUT_WR) to the underlying TCP/Unix
// connection when supported so ADB services like abb_exec install and piped
// shell/exec-out receive client EOF while keeping the reply direction open.
func (s *fencedStream) CloseWrite() error {
	if err := s.enterIO(); err != nil {
		return err
	}
	defer s.bridge.ioWG.Done()
	if cw, ok := s.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (s *fencedStream) forceClose() {
	if s.closed.Swap(true) {
		return
	}
	_ = s.conn.SetDeadline(time.Unix(1, 0))
	_ = s.conn.Close()
}

func (s *fencedStream) Close() error {
	already := s.closed.Swap(true)
	if !already {
		if s.revEntry != nil {
			s.revEntry.mu.Lock()
			delete(s.revEntry.streams, s)
			s.revEntry.mu.Unlock()
		} else {
			s.bridge.ioMu.Lock()
			delete(s.bridge.streams, s)
			s.bridge.ioMu.Unlock()
		}
		_ = s.conn.SetDeadline(time.Unix(1, 0))
		err := s.conn.Close()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		return err
	}
	return nil
}
