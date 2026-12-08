package provider

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	defaultLeaseTTLSec      = 1800
	maxEnrolledLeaseTTLSec  = 86400
	defaultDrainGrace       = 10 * time.Second
	defaultReconnectMin     = 50 * time.Millisecond
	defaultReconnectMax     = 250 * time.Millisecond
	maxHostControlLineBytes = 256 * 1024
	nonceWindowSec          = 300
	maxTrackedNonces        = 4096
	// leaseExpiryRecheck bounds how long the per-lease expiry scheduler sleeps
	// between wall-clock checks. Go timers run on the monotonic clock, which
	// stops while a Mac sleeps, so a wall deadline that passes during sleep is
	// noticed at most this long after wake (G-a); the teardown then takes as
	// long as its revoke, reverse read-back, and pool write need.
	leaseExpiryRecheck = time.Second
)

// HostSlot describes one local device slot observed by the host daemon.
// Only online physical Android slots can be leased remotely; emulators and iOS
// slots are refused fail-closed with capability_unsupported (Goal 04 BOUNDARIES).
type HostSlot struct {
	Serial      string            `json:"serial"`
	ID          string            `json:"id,omitempty"`
	Platform    string            `json:"platform,omitempty"` // "android" | "ios"
	Kind        string            `json:"kind,omitempty"`     // "physical" | "emulator" | "simulator"
	Role        string            `json:"role,omitempty"`
	Label       string            `json:"label,omitempty"`
	Online      bool              `json:"online"`
	TransportID uint64            `json:"transport_id,omitempty"`
	DeviceProps map[string]string `json:"device_props,omitempty"`
}

// SlotDiscoveryFunc dynamically discovers local device slots. It is injected by
// internal/cli (using internal/adb) so internal/provider remains strictly free
// of os/exec.
type SlotDiscoveryFunc func(ctx context.Context) ([]HostSlot, error)

// DirectHost abstracts the host's direct UDP overlay listener (implemented by
// internal/tsnetdirect.HostNode). Keeping it an interface keeps
// internal/provider transitively free of os/exec and TCP/UDP/HTTP listeners.
type DirectHost interface {
	OverlayAddr() string
	NodeKey() string
	UDPSockets() []string
	HostTCPListeners() int
	HardenedBuild() bool
	PortMapperDisabled() bool
	RoutingDisabled() bool
	SetAdmitHandler(fn func(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error)
	Close() error
}

// DirectHostStatus summarizes the host's direct transport overlay for
// `provider status` and `doctor` (spec §2, R4, G3).
type DirectHostStatus struct {
	Enabled            bool     `json:"enabled"`
	HardenedBuild      bool     `json:"hardened_build"`
	OverlayAddr        string   `json:"overlay_addr,omitempty"`
	NodeKey            string   `json:"node_key,omitempty"`
	UDPSockets         []string `json:"udp_sockets,omitempty"`
	HostTCPListeners   int      `json:"host_tcp_listeners"`
	PortMapperDisabled bool     `json:"port_mapper_disabled"`
	RoutingDisabled    bool     `json:"routing_disabled"`
}

// DaemonConfig configures the outbound-only host authority daemon.
type DaemonConfig struct {
	StateDir          string
	HostID            string
	BrokerURL         string
	HTTPClient        *http.Client
	DialData          tunnel.DataChannelDialer
	DirectHost        DirectHost
	DialUpstream      adbbridge.UpstreamDialer
	DevToolsInspector adbbridge.DevToolsInspector
	DiscoverSlots     SlotDiscoveryFunc
	Slots             []HostSlot
	MuxMode           tunnel.MuxMode
	YamuxWindowSize   uint32
	Now               func() time.Time
	PIDAlive          func(int) bool
	DaemonPID         int
	// DisableExpiryTimer turns off the daemon's per-lease expiry scheduler, the
	// sole expiry timer of provider leases (the provider's HostBridges never arm
	// their own). Expired leases are then torn down only lazily, on the next
	// request that reaches their slot. Tests that drive a fake clock set it.
	DisableExpiryTimer    bool
	DrainGrace            time.Duration
	ReverseCleanupTimeout time.Duration
	ApprovalTTL           time.Duration
	MaxApprovalAttempts   int
	ReconnectBackoff      time.Duration
	// ControlSocketPath optionally overrides <StateDir>/host.sock (helpful in
	// tests on macOS where AF_UNIX socket paths must stay <= 103 bytes).
	ControlSocketPath string
	// ServeLock, when non-nil, supplies the lifetime <StateDir>/serve.lock handle
	// already acquired by the caller (e.g. `provider serve` before identity/tsnet
	// startup). When nil, NewDaemon acquires and owns serve.lock itself.
	ServeLock *lock.Handle
	// OnApprovalPending, when set, is told the id of each new device-code
	// request. It runs on a daemon goroutine of its own, fed by a bounded
	// queue with a non-blocking send after the request exists, so a slow or
	// stuck callback never delays or fails a grant; when the queue is full
	// the event is dropped. `pending` and `status` stay the source of truth.
	OnApprovalPending func(requestID string)
}

// approvalPendingQueue bounds the OnApprovalPending events waiting for the
// callback; it matches the pending-request cap.
const approvalPendingQueue = MaxPendingApprovals

// ActiveLeaseInfo is the read-only host status snapshot of one active remote lease.
type ActiveLeaseInfo struct {
	LeaseID     string `json:"lease_id"`
	Slot        string `json:"slot"`
	Fence       uint64 `json:"fence"`
	Principal   string `json:"principal,omitempty"`
	CallerLabel string `json:"caller_label"`
	Diskless    bool   `json:"diskless"`
	Executor    string `json:"executor"`
	TrustMode   string `json:"trust_mode"`
	Audience    string `json:"audience"`
	Profile     string `json:"profile"`
	Transport   string `json:"transport,omitempty"`
	Approver    string `json:"approver,omitempty"`
	OneShotExec bool   `json:"one_shot_exec"`
	ExpiresAt   string `json:"expires_at"`
}

// HostStatus is returned by local `provider status`.
type HostStatus struct {
	HostID            string `json:"host_id"`
	HostPub           string `json:"host_pub"`
	BrokerURL         string `json:"broker_url,omitempty"`
	ConnectedToBroker bool   `json:"connected_to_broker"`
	Draining          bool   `json:"draining"`
	// ApprovalTTLSec is the effective (post-clamp) device-code approval window.
	ApprovalTTLSec   int                 `json:"approval_ttl_sec"`
	DirectTransport  *DirectHostStatus   `json:"direct_transport,omitempty"`
	Slots            []HostSlotStatus    `json:"slots"`
	ActiveLeases     []ActiveLeaseInfo   `json:"active_leases"`
	PendingApprovals []PendingApproval   `json:"pending_approvals"`
	Executors        []ExecutorProfile   `json:"executors"`
	Principals       []EnrolledPrincipal `json:"principals"`
}

// HostSlotStatus combines local slot discovery with durable fence and cleanup state.
type HostSlotStatus struct {
	Serial         string `json:"serial"`
	Platform       string `json:"platform"`
	Kind           string `json:"kind"`
	Online         bool   `json:"online"`
	State          string `json:"state"`
	Absent         string `json:"absent,omitempty"`
	Fence          uint64 `json:"fence"`
	ActiveLeaseID  string `json:"active_lease_id,omitempty"`
	CleanupPending bool   `json:"cleanup_pending,omitempty"`
	// StateError explains State "unknown": the cleanup, lease, or fence state
	// for this slot could not be read, so it is never reported free.
	StateError string `json:"state_error,omitempty"`
}

// ApproveResult summarizes a completed owner approval.
type ApproveResult struct {
	RequestID       string         `json:"request_id"`
	LeaseID         string         `json:"lease_id"`
	Slot            string         `json:"slot"`
	Fence           uint64         `json:"fence"`
	Executor        string         `json:"executor"`
	TrustMode       string         `json:"trust_mode"`
	Audience        string         `json:"audience"`
	ExpiresAt       string         `json:"expires_at"`
	ReplacedLeaseID string         `json:"replaced_lease_id,omitempty"`
	ReplacedFence   uint64         `json:"replaced_fence,omitempty"`
	Prompt          ApprovalPrompt `json:"prompt"`
}

// PreemptResult summarizes a host-side lease preemption.
type PreemptResult struct {
	Slot           string `json:"slot"`
	Preempted      bool   `json:"preempted"`
	LeaseID        string `json:"lease_id,omitempty"`
	Fence          uint64 `json:"fence,omitempty"`
	CleanupPending bool   `json:"cleanup_pending,omitempty"`
}

// DrainResult summarizes `provider drain`.
type DrainResult struct {
	Draining       bool     `json:"draining"`
	PreemptedSlots []string `json:"preempted_slots,omitempty"`
	CleanupPending []string `json:"cleanup_pending,omitempty"`
}

// leaseSnapshot is an immutable point-in-time view of activeLease fields (S2-06).
type leaseSnapshot struct {
	ticket     tunnel.Ticket
	expiresAt  time.Time
	revoked    bool
	revokeCode envelope.Code
}

type leaseSessionState int

const (
	sessionStateIdle leaseSessionState = iota
	sessionStateDirectCandidate
	sessionStateDirectCommitted
	sessionStateRelayCommitted
)

type activeLease struct {
	executor      ExecutorProfile
	trust         isolation.TrustLevel
	oneShotExec   bool
	approver      string
	hostEphPriv   *ecdh.PrivateKey
	sharedDH      []byte
	bridge        *adbbridge.HostBridge
	muxMode       tunnel.MuxMode
	transportMode tunnel.TransportMode
	dialCtx       context.Context

	// mu protects ALL mutable fields below (ticket, expiresAt, revoked, revokeCode,
	// session, sessionState, dialCancel, dialDone) so concurrent Renew / Status /
	// CheckFence / Announce / Admit / OpenRelay are completely linearizable and
	// race-free (S2-06, Goal 05 S4).
	mu           sync.Mutex
	ticket       *tunnel.Ticket
	expiresAt    time.Time
	revoked      bool
	revokeCode   envelope.Code
	session      *tunnel.HostSession
	sessionState leaseSessionState
	dialCancel   context.CancelFunc
	dialDone     chan struct{}
	admitWG      sync.WaitGroup
	revokeOnce   sync.Once
	revokeErr    error
}

func (al *activeLease) snapshot() leaseSnapshot {
	al.mu.Lock()
	var tk tunnel.Ticket
	if al.ticket != nil {
		tk = *al.ticket
	}
	snap := leaseSnapshot{
		ticket:     tk,
		expiresAt:  al.expiresAt,
		revoked:    al.revoked,
		revokeCode: al.revokeCode,
	}
	al.mu.Unlock()
	return snap
}

// isDue reports whether this generation must be torn down: revoked, its bridge
// revoked or expired (wall or elapsed check), or its wall deadline reached.
func (al *activeLease) isDue(snap leaseSnapshot, now time.Time) bool {
	return snap.revoked || al.bridge.IsRevoked() || !now.Before(snap.expiresAt)
}

func (al *activeLease) isRevoked() bool {
	al.mu.Lock()
	r := al.revoked
	al.mu.Unlock()
	return r
}

func (al *activeLease) updateRenewed(next *tunnel.Ticket, newExp time.Time) *tunnel.HostSession {
	al.mu.Lock()
	cp := *next
	al.ticket = &cp
	al.expiresAt = newExp
	sess := al.session
	al.mu.Unlock()
	return sess
}

func (al *activeLease) revoke(reason envelope.Code) error {
	if reason == "" {
		reason = envelope.CodePreempted
	}
	al.revokeOnce.Do(func() {
		al.mu.Lock()
		al.revoked = true
		al.revokeCode = reason
		cancel := al.dialCancel
		dialDone := al.dialDone
		al.mu.Unlock()

		if cancel != nil {
			cancel()
		}
		if dialDone != nil {
			<-dialDone
		}
		al.admitWG.Wait()

		al.mu.Lock()
		sess := al.session
		al.mu.Unlock()

		if sess != nil {
			al.revokeErr = sess.Revoke(reason)
		} else if al.bridge != nil {
			al.revokeErr = al.bridge.Revoke(reason)
		}
	})
	return al.revokeErr
}

// Daemon is the outbound-only host lease authority (spec §2, §4, §5.5).
// It shares <stateDir>/pool.lock, <stateDir>/leases/<serial>.json,
// <stateDir>/fences/<serial>.json, and <stateDir>/cleanup_pending/<serial>.json
// transactionally with local leasing (S2-01), and owns executor trust profiles,
// device-code approvals, HostBridge revocation barriers, and the local 0600
// AF_UNIX owner control socket.
type Daemon struct {
	cfg       DaemonConfig
	store     *Store
	approvals *ApprovalManager
	hostID    string
	hostPub   ed25519.PublicKey
	hostPriv  ed25519.PrivateKey
	dialData  tunnel.DataChannelDialer
	pidAlive  func(int) bool
	daemonPID int

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	draining  bool
	active    map[string]*activeLease
	slotLocks map[string]*sync.Mutex

	ctrlMu      sync.Mutex
	ctrl        *relayproto.ControlClient
	connected   bool
	connWaiters []chan struct{}

	nonceMu    sync.Mutex
	seenNonces map[string]int64

	ctlLn         net.Listener
	ctlSockPath   string
	serveLock     *lock.Handle
	ownsServeLock bool
	closeOnce     sync.Once

	// pendingCh queues OnApprovalPending events (see DaemonConfig).
	pendingCh chan string
}

func defaultPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

// CheckHostControlSocketFree verifies that sockPath is not a live, connectable
// provider host.sock (or a non-socket path). A connectable lockless host.sock
// is always refused with CodeResourceLocked and never unlinked (v0.3.0 spec §10).
func CheckHostControlSocketFree(sockPath string) error {
	if sockPath == "" {
		return nil
	}
	fi, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return envelope.New(envelope.CodeResourceLocked, "stat host control socket %s: %v", sockPath, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || fi.Mode()&os.ModeSocket == 0 {
		return envelope.New(envelope.CodeResourceLocked, "refusing to overwrite non-socket host control path %s", sockPath)
	}
	conn, derr := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if derr == nil {
		_ = conn.Close()
		return envelope.New(
			envelope.CodeResourceLocked,
			"another live provider serve daemon is already listening on %s",
			sockPath,
		).WithDetails(map[string]any{"socket": sockPath})
	}
	if errors.Is(derr, unix.ECONNREFUSED) || errors.Is(derr, unix.ENOENT) {
		return nil
	}
	return envelope.New(
		envelope.CodeResourceLocked,
		"host control socket %s could not be verified idle (%v); refusing to unlink",
		sockPath, derr,
	).WithDetails(map[string]any{"socket": sockPath})
}

// NewDaemon constructs a host Daemon without yet starting background loops.
func NewDaemon(cfg DaemonConfig) (*Daemon, error) {
	if cfg.StateDir == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "host daemon requires stateDir")
	}
	if cfg.DialUpstream == nil {
		return nil, envelope.New(envelope.CodeInternal, "host daemon requires DialUpstream")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.PIDAlive == nil {
		cfg.PIDAlive = defaultPIDAlive
	}
	daemonPID := cfg.DaemonPID
	if daemonPID <= 0 {
		daemonPID = os.Getpid()
	}
	if cfg.DrainGrace <= 0 {
		cfg.DrainGrace = defaultDrainGrace
	}
	if cfg.ReconnectBackoff <= 0 {
		cfg.ReconnectBackoff = defaultReconnectMin
	}
	if cfg.MuxMode == "" {
		cfg.MuxMode = tunnel.DefaultMuxMode
	}

	ctlPath := cfg.ControlSocketPath
	if ctlPath == "" {
		ctlPath = HostControlSocket(cfg.StateDir)
	}

	// Pool-mode hygiene: acquire the lifetime serve.lock (never unlinked) and
	// refuse any live connectable lockless host.sock BEFORE creating or mutating
	// host identity, tsnet, host.sock, or broker state (v0.3.0 spec §10).
	serveLock := cfg.ServeLock
	ownsServeLock := false
	if serveLock == nil {
		var lerr error
		serveLock, lerr = lock.TryAcquireServe(cfg.StateDir)
		if lerr != nil {
			return nil, lerr
		}
		ownsServeLock = true
	}
	releaseLockOnErr := func() {
		if ownsServeLock && serveLock != nil {
			_ = serveLock.Release()
		}
	}
	if err := CheckHostControlSocketFree(ctlPath); err != nil {
		releaseLockOnErr()
		return nil, err
	}

	st, err := OpenStore(cfg.StateDir, cfg.Now)
	if err != nil {
		releaseLockOnErr()
		return nil, err
	}
	id, err := st.EnsureHostIdentity(cfg.HostID)
	if err != nil {
		releaseLockOnErr()
		return nil, err
	}
	pub, err := id.PublicKey()
	if err != nil {
		releaseLockOnErr()
		return nil, err
	}
	priv, err := id.PrivateKey()
	if err != nil {
		releaseLockOnErr()
		return nil, err
	}

	dialData := cfg.DialData
	if dialData == nil && cfg.BrokerURL != "" {
		dialData, err = tunnel.NewBrokerDataDialer(cfg.BrokerURL, cfg.HTTPClient)
		if err != nil {
			releaseLockOnErr()
			return nil, err
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Daemon{
		cfg:           cfg,
		store:         st,
		approvals:     NewApprovalManager(cfg.Now, cfg.MaxApprovalAttempts, cfg.ApprovalTTL),
		hostID:        id.HostID,
		hostPub:       pub,
		hostPriv:      priv,
		dialData:      dialData,
		pidAlive:      cfg.PIDAlive,
		daemonPID:     daemonPID,
		ctx:           ctx,
		cancel:        cancel,
		active:        map[string]*activeLease{},
		slotLocks:     map[string]*sync.Mutex{},
		seenNonces:    map[string]int64{},
		ctlSockPath:   ctlPath,
		serveLock:     serveLock,
		ownsServeLock: ownsServeLock,
		pendingCh:     make(chan string, approvalPendingQueue),
	}, nil
}

// Store returns the host's authoritative enrollment and audit store.
func (d *Daemon) Store() *Store { return d.store }

// Approvals returns the host's pending device-code approval manager.
func (d *Daemon) Approvals() *ApprovalManager { return d.approvals }

// HostID returns the host's stable identifier.
func (d *Daemon) HostID() string { return d.hostID }

// HostPubKey returns a copy of the host's Ed25519 public key.
func (d *Daemon) HostPubKey() ed25519.PublicKey { return append(ed25519.PublicKey(nil), d.hostPub...) }

// ControlSocketPath returns the local owner-private AF_UNIX control socket path.
func (d *Daemon) ControlSocketPath() string { return d.ctlSockPath }

// Start binds the owner-private 0600 AF_UNIX local control socket and starts
// the outbound-only broker control loop (when BrokerURL is configured).
func (d *Daemon) Start(ctx context.Context) error {
	if err := d.startLocalControl(); err != nil {
		return err
	}
	if d.cfg.DirectHost != nil {
		d.cfg.DirectHost.SetAdmitHandler(d.admitDirectConn)
	}
	if d.cfg.BrokerURL != "" {
		d.wg.Add(1)
		go d.controlLoop()
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = d.Close()
		case <-d.ctx.Done():
		}
	}()
	if cb := d.cfg.OnApprovalPending; cb != nil {
		// Not in d.wg: Close must never wait on the callback.
		go func() {
			for {
				select {
				case id := <-d.pendingCh:
					cb(id)
				case <-d.ctx.Done():
					return
				}
			}
		}()
	}
	return nil
}

// Close shuts down the local control socket, outbound broker connection, and
// revokes every active lease synchronously before releasing their pool files.
func (d *Daemon) Close() error {
	d.closeOnce.Do(func() {
		if d.cfg.DirectHost != nil {
			d.cfg.DirectHost.SetAdmitHandler(nil)
		}
		d.cancel()
		if d.ctlLn != nil {
			_ = d.ctlLn.Close()
		}
		d.ctrlMu.Lock()
		ctrl := d.ctrl
		d.ctrl = nil
		d.connected = false
		d.ctrlMu.Unlock()
		if ctrl != nil {
			_ = ctrl.Close()
		}

		// Revoke every active lease synchronously, then release clean pool reservations.
		d.mu.Lock()
		type pair struct {
			serial string
			al     *activeLease
		}
		leases := make([]pair, 0, len(d.active))
		for serial, al := range d.active {
			leases = append(leases, pair{serial: serial, al: al})
			delete(d.active, serial)
		}
		d.mu.Unlock()
		for _, p := range leases {
			snap := p.al.snapshot()
			_ = p.al.revoke(envelope.CodePreempted)
			if p.al.bridge.CleanupPending() {
				_ = d.markCleanupPendingForLease(p.serial, snap.ticket.LeaseID, snap.ticket.Fence, "reverse cleanup unconfirmed during daemon shutdown")
			} else {
				_ = d.releaseSlotInPool(p.serial, snap.ticket.LeaseID, snap.ticket.Fence)
			}
		}
		d.wg.Wait()
		if d.ownsServeLock && d.serveLock != nil {
			_ = d.serveLock.Release()
			d.serveLock = nil
		}
	})
	return nil
}

// ConnectedToBroker reports whether the host's outbound broker control
// connection is currently live.
func (d *Daemon) ConnectedToBroker() bool {
	d.ctrlMu.Lock()
	ok := d.connected
	d.ctrlMu.Unlock()
	return ok
}

// WaitBrokerConnected blocks until the host has connected and announced its
// slots to the broker, or ctx expires.
func (d *Daemon) WaitBrokerConnected(ctx context.Context) error {
	d.ctrlMu.Lock()
	if d.connected {
		d.ctrlMu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	d.connWaiters = append(d.connWaiters, ch)
	d.ctrlMu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ctx.Done():
		return envelope.New(envelope.CodeBrokerUnreachable, "host daemon closed before connecting to broker")
	}
}

func (d *Daemon) notifyConnWaitersLocked() {
	for _, ch := range d.connWaiters {
		close(ch)
	}
	d.connWaiters = nil
}

func (d *Daemon) now() time.Time { return d.cfg.Now() }

func (d *Daemon) slotLock(serial string) func() {
	d.mu.Lock()
	mu, ok := d.slotLocks[serial]
	if !ok {
		mu = &sync.Mutex{}
		d.slotLocks[serial] = mu
	}
	d.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// --- Shared pool.lock + leases/<serial>.json transaction helpers (S2-01) ---

// checkPoolSlotAvailabilityLocked runs the shared pool conflict, cleanup_pending,
// and expired-scoped revocation barrier checks used by both reserveSlotInPool
// (under LOCK_EX, mutateReap=true) and handleLeasePreview (under LOCK_SH,
// mutateReap=false) so remote --dry-run and live acquisition stay 1-for-1 (S3-06).
func (d *Daemon) checkPoolSlotAvailabilityLocked(
	serial string,
	now time.Time,
	replaceLeaseID string,
	replaceFence uint64,
	mutateReap bool,
) (existingFence uint64, err error) {
	live, err := store.ReadAndReapLeases(d.cfg.StateDir, now, d.pidAlive, mutateReap)
	if err != nil {
		return 0, err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(d.cfg.StateDir, now, d.pidAlive)
	if err != nil {
		return 0, err
	}
	if cp, parked := effCleanup[serial]; parked {
		return 0, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", serial, cp.Detail)
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(d.cfg.StateDir, now, d.pidAlive)
	if err != nil {
		return 0, err
	}
	for _, rec := range expScoped {
		if rec.Serial == serial && (replaceLeaseID == "" || rec.LeaseID != replaceLeaseID || rec.Fence != replaceFence) {
			return 0, envelope.New(envelope.CodeResourceLocked, "slot %s expired scoped lease %s (fence %d) has not completed revocation barrier", serial, rec.LeaseID, rec.Fence)
		}
	}

	if cur, busy := live[serial]; busy {
		if replaceLeaseID != "" && cur.LeaseID == replaceLeaseID && cur.Fence == replaceFence {
			existingFence = cur.Fence
		} else {
			return 0, envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s (lease %s, fence %d)", serial, cur.Owner, cur.LeaseID, cur.Fence)
		}
	}
	if rawRec, hasRaw, rerr := store.ReadLeaseRaw(d.cfg.StateDir, serial); rerr == nil && hasRaw {
		isLiveTakeoverTarget := !mutateReap && replaceLeaseID != "" && rawRec.LeaseID == replaceLeaseID && rawRec.Fence == replaceFence
		if !isLiveTakeoverTarget && store.HasPendingReverseCleanup(rawRec) {
			return 0, envelope.New(envelope.CodeCleanupPending, "slot %s has unconfirmed reverse cleanup from lease %s", serial, rawRec.LeaseID)
		}
	}
	return existingFence, nil
}

func (d *Daemon) reserveSlotInPool(
	serial, leaseID, owner, principal, profile, transport string,
	fenceFloor uint64,
	expiresAt time.Time,
	ttlSec int,
	replaceLeaseID string,
	replaceFence uint64,
) (uint64, error) {
	if transport == "" {
		transport = string(tunnel.TransportRelay)
	}
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return 0, err
	}
	defer h.Release()

	now := d.now()
	existingFence, err := d.checkPoolSlotAvailabilityLocked(serial, now, replaceLeaseID, replaceFence, true)
	if err != nil {
		return 0, err
	}

	floor := max(fenceFloor, existingFence)
	fence, err := store.BumpFence(d.cfg.StateDir, serial, floor, now)
	if err != nil {
		return 0, err
	}

	pid := d.daemonPID
	rec := store.LeaseRecord{
		LeaseID:         leaseID,
		Serial:          serial,
		Slot:            serial,
		Platform:        "android",
		Kind:            "physical",
		Owner:           "remote:" + owner,
		Principal:       principal,
		PID:             &pid,
		Fence:           fence,
		ReplacedLeaseID: replaceLeaseID,
		Transport:       transport,
		Profile:         profile,
		Scoped:          true,
		CreatedAt:       now.UTC().Format(time.RFC3339),
		TTLSec:          ttlSec,
		ExpiresEpoch:    expiresAt.Unix(),
		ExpiresAt:       expiresAt.UTC().Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(d.cfg.StateDir, serial, rec); err != nil {
		return 0, err
	}
	return fence, nil
}

func (d *Daemon) releaseSlotInPool(serial, leaseID string, fence uint64) error {
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()

	rec, ok, err := store.ReadLeaseRaw(d.cfg.StateDir, serial)
	if err != nil || !ok {
		return err
	}
	if rec.LeaseID != leaseID || rec.Fence != fence {
		return nil
	}
	if store.HasPendingReverseCleanup(rec) {
		return envelope.New(envelope.CodeCleanupPending, "slot %s lease %s (fence %d) still has unretired reverse targets in pool record; parked as cleanup_pending", serial, leaseID, fence)
	}
	return store.DeleteLease(d.cfg.StateDir, serial)
}

func (d *Daemon) extendLeaseInPool(serial, leaseID string, fence uint64, newExp time.Time, ttlSec int) error {
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()

	rec, ok, err := store.ReadLeaseRaw(d.cfg.StateDir, serial)
	if err != nil {
		return err
	}
	if !ok || rec.LeaseID != leaseID || rec.Fence != fence {
		return envelope.New(envelope.CodeFenceMismatch, "lease %s (fence %d) no longer owns slot %s in pool", leaseID, fence, serial)
	}
	rec.TTLSec = ttlSec
	rec.ExpiresEpoch = newExp.Unix()
	rec.ExpiresAt = newExp.UTC().Format(time.RFC3339)
	return store.WriteLeaseAtomic(d.cfg.StateDir, serial, rec)
}

func (d *Daemon) recordReverseTarget(serial, leaseID string, fence uint64, target store.ReverseTargetRecord) error {
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	return store.RecordLeaseReverseTarget(d.cfg.StateDir, serial, leaseID, fence, target)
}

func (d *Daemon) removeReverseTarget(serial, leaseID string, fence uint64, devicePort uint16) error {
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	return store.RemoveLeaseReverseTarget(d.cfg.StateDir, serial, leaseID, fence, devicePort)
}

// markCleanupPendingForLease parks serial for the (leaseID, fence) generation.
// It writes the per-slot marker unless the pool record provably belongs to a
// different generation: a late callback of a superseded generation must never
// park its successor (G-b). Fences strictly increase, so only a record that
// names a well-formed lease id and a fence above this generation's proves a
// successor holds the slot. Any other record (absent, unreadable, incomplete,
// malformed, or not newer) proves nothing, and the slot still parks, so an
// unproved reverse cleanup is never forgotten.
func (d *Daemon) markCleanupPendingForLease(serial, leaseID string, fence uint64, detail string) error {
	h, err := lock.Acquire(context.Background(), d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	if rec, ok, rerr := store.ReadLeaseRaw(d.cfg.StateDir, serial); rerr == nil && ok &&
		sanitize.Check(sanitize.ID, rec.LeaseID) == "" && rec.Fence > fence {
		return nil
	}
	errLease := store.MarkLeaseCleanupPending(d.cfg.StateDir, serial, leaseID, fence, detail)
	errMarker := store.WriteCleanupPending(d.cfg.StateDir, serial, detail, d.now())
	if errMarker != nil {
		return errMarker
	}
	return errLease
}

func (d *Daemon) checkNotCleanupPending(serial string) error {
	pending, err := store.ReadEffectiveCleanupPending(d.cfg.StateDir, d.now(), d.pidAlive)
	if err != nil {
		return err
	}
	if rec, ok := pending[serial]; ok {
		return envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", serial, rec.Detail)
	}
	return nil
}

// --- Outbound broker control loop & re-announcement (<1s on broker restart) ---

func (d *Daemon) controlLoop() {
	defer d.wg.Done()
	backoff := d.cfg.ReconnectBackoff
	if backoff <= 0 {
		backoff = defaultReconnectMin
	}

	for {
		if d.ctx.Err() != nil {
			return
		}
		dialCtx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
		ctrl, err := relayproto.DialControl(dialCtx, relayproto.DialConfig{
			BrokerURL:  d.cfg.BrokerURL,
			Role:       relayproto.RoleHost,
			ID:         d.hostID,
			PrivKey:    d.hostPriv,
			HTTPClient: d.cfg.HTTPClient,
		})
		cancel()
		if err != nil {
			select {
			case <-d.ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > defaultReconnectMax {
				backoff = defaultReconnectMax
			}
			continue
		}

		backoff = d.cfg.ReconnectBackoff
		if backoff <= 0 {
			backoff = defaultReconnectMin
		}

		slots := d.buildAnnouncedSlots(d.ctx)
		annCtx, annCancel := context.WithTimeout(d.ctx, 3*time.Second)
		annErr := ctrl.Send(annCtx, relayproto.ControlMessage{
			Type:   relayproto.TypeHostAnnounce,
			HostID: d.hostID,
			Slots:  slots,
		})
		annCancel()
		if annErr != nil {
			_ = ctrl.Close()
			continue
		}

		d.ctrlMu.Lock()
		d.ctrl = ctrl
		d.connected = true
		d.notifyConnWaitersLocked()
		d.ctrlMu.Unlock()

		for {
			msg, rerr := ctrl.Recv(d.ctx)
			if rerr != nil {
				break
			}
			if msg.Type == relayproto.TypeRouteReq {
				reqMsg := msg
				d.wg.Add(1)
				go func() {
					defer d.wg.Done()
					resp := d.handleRouteReq(reqMsg)
					sendCtx, scancel := context.WithTimeout(d.ctx, 10*time.Second)
					_ = ctrl.Send(sendCtx, resp)
					scancel()
				}()
			}
		}

		d.ctrlMu.Lock()
		if d.ctrl == ctrl {
			d.ctrl = nil
			d.connected = false
		}
		d.ctrlMu.Unlock()
		_ = ctrl.Close()
	}
}

func (d *Daemon) announceSlotsAsync() {
	d.ctrlMu.Lock()
	ctrl := d.ctrl
	d.ctrlMu.Unlock()
	if ctrl == nil {
		return
	}
	slots := d.buildAnnouncedSlots(d.ctx)
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Second)
	defer cancel()
	_ = ctrl.Send(ctx, relayproto.ControlMessage{
		Type:   relayproto.TypeHostAnnounce,
		HostID: d.hostID,
		Slots:  slots,
	})
}

func (d *Daemon) sendPreemptNotice(leaseID string, fence uint64, reason envelope.Code) {
	d.ctrlMu.Lock()
	ctrl := d.ctrl
	d.ctrlMu.Unlock()
	if ctrl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(d.ctx, 2*time.Second)
	defer cancel()
	_ = ctrl.Send(ctx, relayproto.ControlMessage{
		Type:    relayproto.TypePreemptNotice,
		HostID:  d.hostID,
		LeaseID: leaseID,
		Fence:   fence,
		Reason:  string(reason),
	})
}

func (d *Daemon) discoverSlots(ctx context.Context) []HostSlot {
	if d.cfg.DiscoverSlots != nil {
		list, err := d.cfg.DiscoverSlots(ctx)
		if err == nil {
			return list
		}
	}
	return append([]HostSlot(nil), d.cfg.Slots...)
}

func (d *Daemon) snapshotActiveMap() (bool, map[string]leaseSnapshot, map[string]*activeLease) {
	d.mu.Lock()
	draining := d.draining
	snaps := make(map[string]leaseSnapshot, len(d.active))
	refs := make(map[string]*activeLease, len(d.active))
	for k, al := range d.active {
		snaps[k] = al.snapshot()
		refs[k] = al
	}
	d.mu.Unlock()
	return draining, snaps, refs
}

func (d *Daemon) buildAnnouncedSlots(ctx context.Context) []relayproto.AnnouncedSlot {
	discovered := d.discoverSlots(ctx)
	now := d.now()
	pendingMap, _ := store.ReadEffectiveCleanupPending(d.cfg.StateDir, now, d.pidAlive)
	livePool, _ := store.ReadAndReapLeases(d.cfg.StateDir, now, d.pidAlive, false)
	// An expired scoped record whose holder is alive still blocks the slot
	// (revocation barrier) until its file is deleted, so it is not free yet.
	unsettled := map[string]store.LeaseRecord{}
	if recs, err := store.ReadExpiredLiveScopedLeases(d.cfg.StateDir, now, d.pidAlive); err == nil {
		for _, rec := range recs {
			unsettled[rec.Serial] = rec
		}
	}
	draining, activeSnaps, _ := d.snapshotActiveMap()

	out := make([]relayproto.AnnouncedSlot, 0, len(discovered))
	for _, s := range discovered {
		plat := s.Platform
		if plat == "" {
			plat = "android"
		}
		kind := s.Kind
		if kind == "" {
			if strings.HasPrefix(s.Serial, "emulator-") {
				kind = "emulator"
			} else {
				kind = "physical"
			}
		}
		if plat != "android" || kind != "physical" || strings.HasPrefix(s.Serial, "emulator-") {
			continue
		}
		fence, _ := store.ReadFence(d.cfg.StateDir, s.Serial)
		state := "free"
		absent := ""
		if _, parked := pendingMap[s.Serial]; parked {
			state = "absent"
			absent = "cleanup_pending"
		} else if !s.Online {
			state = "offline"
		} else if snap, ok := activeSnaps[s.Serial]; ok && !snap.revoked && now.Before(snap.expiresAt) {
			state = "leased"
			if snap.ticket.Fence > fence {
				fence = snap.ticket.Fence
			}
		} else if rec, busy := livePool[s.Serial]; busy {
			state = "leased"
			if rec.Fence > fence {
				fence = rec.Fence
			}
		} else if rec, busy := unsettled[s.Serial]; busy {
			state = "leased"
			if rec.Fence > fence {
				fence = rec.Fence
			}
		} else if draining {
			state = "draining"
		}
		id := s.ID
		if id == "" {
			id = s.Serial
		}
		role := s.Role
		if role == "" {
			role = "physical"
		}
		out = append(out, relayproto.AnnouncedSlot{
			HostID:       d.hostID,
			ID:           id,
			Serial:       s.Serial,
			Platform:     plat,
			Kind:         kind,
			Role:         role,
			Label:        s.Label,
			State:        state,
			Absent:       absent,
			Fence:        fence,
			Capabilities: []string{"full", "h5", "scoped"},
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Serial < out[j].Serial })
	return out
}

// --- Routed broker control request handlers ---

func (d *Daemon) handleRouteReq(msg relayproto.ControlMessage) relayproto.ControlMessage {
	var (
		res any
		err error
	)
	switch msg.Kind {
	case KindLeaseAcquire:
		res, err = d.handleLeaseAcquire(msg.Payload)
	case KindLeasePreview:
		res, err = d.handleLeasePreview(msg.Payload)
	case KindLeaseTakeover:
		res, err = d.handleLeaseTakeover(msg.Payload)
	case KindLeaseRenew:
		res, err = d.handleLeaseRenew(msg.Payload)
	case KindLeaseRelease:
		res, err = d.handleLeaseRelease(msg.Payload)
	case KindDisklessRelease:
		res, err = d.handleDisklessRelease(msg.Payload)
	case KindTunnelOpenRelay:
		res, err = d.handleTunnelOpenRelay(msg.Payload)
	case KindDisklessOpenRelay:
		res, err = d.handleDisklessOpenRelay(msg.Payload)
	case KindDeviceCodeInit:
		res, err = d.handleDeviceCodeInit(msg.Payload)
	case KindDeviceCodePoll:
		res, err = d.handleDeviceCodePoll(msg.Payload)
	case KindDeviceCodeRedeem:
		res, err = d.handleDeviceCodeRedeem(msg.Payload)
	default:
		err = envelope.New(envelope.CodeInvalidInput, "unknown routed control kind %q", msg.Kind)
	}

	if err != nil {
		ae := envelope.As(err)
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: msg.RequestID,
			HostID:    d.hostID,
			OK:        false,
			Code:      string(ae.Code),
			Error:     ae.Message,
		}
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		return relayproto.ControlMessage{
			Type:      relayproto.TypeRouteResp,
			RequestID: msg.RequestID,
			HostID:    d.hostID,
			OK:        false,
			Code:      string(envelope.CodeInternal),
			Error:     "marshal host response: " + merr.Error(),
		}
	}
	return relayproto.ControlMessage{
		Type:      relayproto.TypeRouteResp,
		RequestID: msg.RequestID,
		HostID:    d.hostID,
		OK:        true,
		Payload:   raw,
	}
}

func (d *Daemon) checkReplayNonce(principal, nonce string, now time.Time) error {
	key := principal + ":" + nonce
	nowSec := now.Unix()
	d.nonceMu.Lock()
	defer d.nonceMu.Unlock()
	if exp, exists := d.seenNonces[key]; exists && exp >= nowSec {
		return envelope.New(envelope.CodeApprovalBindingFailed, "replayed signed control request nonce")
	}
	if len(d.seenNonces) >= maxTrackedNonces {
		for k, exp := range d.seenNonces {
			if exp < nowSec {
				delete(d.seenNonces, k)
			}
		}
		if len(d.seenNonces) >= maxTrackedNonces {
			return envelope.New(envelope.CodeResourceLocked, "replay-nonce cache full; retry shortly")
		}
	}
	d.seenNonces[key] = nowSec + nonceWindowSec + 60
	return nil
}

func (d *Daemon) validateRemoteSlot(ctx context.Context, serial string) (HostSlot, error) {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return HostSlot{}, envelope.New(envelope.CodeInvalidInput, "slot %q %s", serial, why)
	}
	if strings.HasPrefix(serial, "emulator-") {
		return HostSlot{}, envelope.New(envelope.CodeCapabilityUnsupported, "remote emulator slot %q is not supported (spec §10, Goal 04 BOUNDARIES)", serial)
	}
	discovered := d.discoverSlots(ctx)
	for _, s := range discovered {
		if s.Serial == serial || (s.ID != "" && s.ID == serial) {
			plat := s.Platform
			if plat == "" {
				plat = "android"
			}
			kind := s.Kind
			if kind == "" {
				kind = "physical"
			}
			if plat == "ios" {
				return HostSlot{}, envelope.New(envelope.CodeCapabilityUnsupported, "remote iOS slot %q is not supported (Goal 04 BOUNDARIES)", serial)
			}
			if kind != "physical" {
				return HostSlot{}, envelope.New(envelope.CodeCapabilityUnsupported, "remote %s slot %q is not supported", kind, serial)
			}
			if !s.Online {
				return HostSlot{}, envelope.New(envelope.CodeSlotOffline, "slot %q is offline on host %s", serial, d.hostID)
			}
			return s, nil
		}
	}
	return HostSlot{}, envelope.New(envelope.CodeNotFound, "slot %q not found on host %s", serial, d.hostID)
}

func (d *Daemon) checkDraining() error {
	d.mu.Lock()
	draining := d.draining
	d.mu.Unlock()
	if draining {
		return envelope.New(envelope.CodeSlotOffline, "host %s is draining and refusing new leases", d.hostID)
	}
	return nil
}

func (d *Daemon) validateRemoteTransport(raw tunnel.TransportMode) (tunnel.TransportMode, error) {
	mode := raw
	if mode == "" {
		return tunnel.TransportRelay, nil
	}
	switch mode {
	case tunnel.TransportRelay, tunnel.TransportAuto:
		return mode, nil
	case tunnel.TransportP2P:
		if d.cfg.DirectHost == nil || strings.TrimSpace(d.cfg.DirectHost.OverlayAddr()) == "" {
			return "", envelope.New(envelope.CodeCapabilityUnsupported, "direct p2p transport is not enabled on host %s", d.hostID)
		}
		return mode, nil
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported remote transport %q", mode)
	}
}

// reconcileExpiredSlotLocked must be called while holding slotLock(serial).
// It is the lazy safety net: a request that reaches a slot first tears down an
// active generation that is already due.
func (d *Daemon) reconcileExpiredSlotLocked(serial string) error {
	d.mu.Lock()
	al := d.active[serial]
	d.mu.Unlock()
	if al == nil {
		return nil
	}
	snap := al.snapshot()
	if !al.isDue(snap, d.now()) {
		return nil
	}
	return d.teardownExpiredLocked(serial, al, snap)
}

// expireLeaseIfDue is the expiry scheduler's fire path for the (leaseID,
// fence) generation al. Under slotLock it revalidates, before any effect, that
// al is still the slot's active generation with that lease id and fence and
// that its latest deadline is due. It reports whether the generation is
// finished (torn down now, or already gone); false means the deadline moved
// (renewed) and the scheduler should keep waiting.
func (d *Daemon) expireLeaseIfDue(serial string, al *activeLease, leaseID string, fence uint64) bool {
	unlock := d.slotLock(serial)
	defer unlock()
	d.mu.Lock()
	current := d.active[serial] == al
	d.mu.Unlock()
	if !current {
		return true
	}
	snap := al.snapshot()
	if snap.ticket.LeaseID != leaseID || snap.ticket.Fence != fence {
		return true
	}
	if !al.isDue(snap, d.now()) {
		return false
	}
	_ = d.teardownExpiredLocked(serial, al, snap)
	return true
}

// runLeaseExpiry owns one lease generation's deadline from activation until
// that generation ends (spec section 7). It sleeps until the wall deadline but
// never longer than leaseExpiryRecheck, so a deadline that passes while the
// host sleeps is noticed soon after wake (G-a), and a wake that finds time
// remaining waits again for the remainder (G-d). Each wake re-reads the
// latest deadline, so a renew re-arms it within one recheck. It
// exits when the bridge is revoked by any path or the daemon closes, and never
// holds a lock while it waits; Close joins it through d.wg.
func (d *Daemon) runLeaseExpiry(serial string, al *activeLease, leaseID string, fence uint64) {
	defer d.wg.Done()
	for {
		snap := al.snapshot()
		now := d.now()
		if al.isDue(snap, now) {
			if d.expireLeaseIfDue(serial, al, leaseID, fence) {
				return
			}
			continue
		}
		wait := min(snap.expiresAt.Sub(now), leaseExpiryRecheck)
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-al.bridge.Done():
			t.Stop()
			return
		case <-d.ctx.Done():
			t.Stop()
			return
		}
	}
}

// teardownExpiredLocked tears down exactly the due generation al on serial
// while holding slotLock(serial): it revokes al (its bridge, tunnel session,
// and data socket only), deletes its lease file generation-checked or parks the
// slot cleanup_pending when reverse cleanup is unproved, keeps the fence, and
// re-announces the slot. It never touches the host adb server, another slot's
// lease, the broker control connection, or the direct host node.
func (d *Daemon) teardownExpiredLocked(serial string, al *activeLease, snap leaseSnapshot) error {
	revErr := al.revoke(envelope.CodeLeaseExpired)
	d.mu.Lock()
	if d.active[serial] == al {
		delete(d.active, serial)
	}
	d.mu.Unlock()
	if al.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending) {
		_ = d.markCleanupPendingForLease(serial, snap.ticket.LeaseID, snap.ticket.Fence, "reverse cleanup unconfirmed during lease expiry")
		d.announceSlotsAsync()
		return envelope.New(envelope.CodeCleanupPending, "slot %s parked as cleanup_pending after expired lease teardown", serial)
	}
	if err := d.releaseSlotInPool(serial, snap.ticket.LeaseID, snap.ticket.Fence); err != nil {
		d.retryReleaseLater(serial, snap.ticket.LeaseID, snap.ticket.Fence, err)
		d.announceSlotsAsync()
		return err
	}
	d.announceSlotsAsync()
	return nil
}

// retryReleaseLater keeps deleting the (leaseID, fence) lease file after a
// transient failure (such as a pool.lock timeout) that left an ended
// generation's record on disk, so the slot is not stranded behind its expired
// scoped record until the daemon exits. Each attempt is generation-checked, and
// it sleeps between attempts without holding any lock. A record that still
// carries unretired reverse targets (cleanup_pending) is not retried: it keeps
// the slot parked until the owner clears it.
func (d *Daemon) retryReleaseLater(serial, leaseID string, fence uint64, cause error) {
	if envelope.As(cause).Code == envelope.CodeCleanupPending {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			t := time.NewTimer(leaseExpiryRecheck)
			select {
			case <-t.C:
			case <-d.ctx.Done():
				t.Stop()
				return
			}
			err := d.releaseSlotInPool(serial, leaseID, fence)
			if err == nil {
				d.announceSlotsAsync()
				return
			}
			if envelope.As(err).Code == envelope.CodeCleanupPending {
				d.announceSlotsAsync()
				return
			}
		}
	}()
}

// handleLeasePreview runs the full enrolled lease/takeover resolution chain
// strictly read-only (`lease --broker ... --dry-run`, spec §8.3, S3-06). It
// creates no lease, advances no fence, mutates no pool/audit files, and signs
// the preview so callers verify pinned host identity end-to-end.
func (d *Daemon) handleLeasePreview(raw json.RawMessage) (*LeasePreviewResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse lease_preview: %v", err)
	}
	var out *LeasePreviewResponse
	err := d.store.WithPolicyReadLock(func() error {
		now := d.now()
		if _, err := VerifyControlRequest(d.store, req, KindLeasePreview, now); err != nil {
			return err
		}
		if req.HostID != "" && req.HostID != d.hostID {
			return envelope.New(envelope.CodeApprovalBindingFailed, "request host_id %q does not match host %q", req.HostID, d.hostID)
		}
		if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
			return err
		}
		if err := d.checkDraining(); err != nil {
			return err
		}

		takeover := req.ReplaceLeaseID != "" || req.ReplaceFence > 0
		if takeover && (req.ReplaceLeaseID == "" || req.ReplaceFence == 0) {
			return envelope.New(envelope.CodeInvalidInput, "takeover requires explicit replace_lease_id and positive replace_fence (spec §4.1)")
		}

		execProf, ok := d.store.LookupExecutor(req.Executor)
		if !ok || execProf.Trust == isolation.TrustUnverified {
			return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q is not enrolled on host %s (remote leasing disabled until isolation is verified or shared_uid is explicitly enrolled)", req.Executor, d.hostID)
		}
		if !execProf.AllowsSlot(req.Slot) {
			return envelope.New(envelope.CodeSlotNotEnrolled, "slot %q is not enrolled for executor %q", req.Slot, req.Executor)
		}
		if execProf.Trust == isolation.TrustSharedUID {
			if takeover {
				return envelope.New(envelope.CodeCapabilityNotTrusted, "caller-initiated takeover is refused under trust: shared_uid (only host-owner approval may replace an incumbent)")
			}
			return envelope.New(envelope.CodeCapabilityNotTrusted, "executor %q uses trust: shared_uid; direct or long-lived leases are refused — use host-approved device-code exec", req.Executor)
		}

		caps, err := isolation.EffectiveCapabilities(execProf.Trust, req.Profile, req.EnrolledPackages, req.ChromeDevTools)
		if err != nil {
			return err
		}
		transportMode, err := d.validateRemoteTransport(req.Transport)
		if err != nil {
			return err
		}
		slotInfo, err := d.validateRemoteSlot(d.ctx, req.Slot)
		if err != nil {
			return err
		}

		ttlSec := req.TTLSec
		if ttlSec <= 0 {
			ttlSec = defaultLeaseTTLSec
		}
		if ttlSec > maxEnrolledLeaseTTLSec {
			return envelope.New(envelope.CodeInvalidInput, "requested ttl %ds exceeds maximum %ds", ttlSec, maxEnrolledLeaseTTLSec)
		}

		unlock := d.slotLock(slotInfo.Serial)
		defer unlock()

		if err := d.checkNotCleanupPending(slotInfo.Serial); err != nil {
			return err
		}

		// Read-only shared pool lock (creates no pool.lock if absent) running the
		// exact same pool conflict and expired-scoped barrier checks as live
		// reserveSlotInPool (S3-06).
		h, err := lock.AcquireIfExists(d.ctx, d.cfg.StateDir, 5*time.Second)
		if err != nil {
			return err
		}
		defer func() { _ = h.Release() }()

		curFence, err := store.ReadFence(d.cfg.StateDir, slotInfo.Serial)
		if err != nil {
			return err
		}

		d.mu.Lock()
		cur := d.active[slotInfo.Serial]
		d.mu.Unlock()
		var liveActive *leaseSnapshot
		if cur != nil {
			snap := cur.snapshot()
			if !snap.revoked && now.Before(snap.expiresAt) {
				liveActive = &snap
			}
		}

		var (
			replacedLease string
			replacedFence uint64
			baseFence     = curFence
		)
		if takeover {
			if liveActive == nil {
				return envelope.New(envelope.CodeSuperseded, "expected incumbent lease %s (fence %d) on %s is no longer active", req.ReplaceLeaseID, req.ReplaceFence, slotInfo.Serial)
			}
			// Spec §4.1: check principal equality BEFORE generation matching.
			if liveActive.ticket.Diskless || liveActive.ticket.Principal != req.Principal {
				return envelope.New(envelope.CodeHeldByOther, "slot %s is held by another principal (%s); takeover refused", slotInfo.Serial, liveActive.ticket.CallerLabel)
			}
			if liveActive.ticket.LeaseID != req.ReplaceLeaseID || liveActive.ticket.Fence != req.ReplaceFence {
				return envelope.New(envelope.CodeSuperseded, "expected lease %s (fence %d) on %s was already replaced by %s (fence %d)", req.ReplaceLeaseID, req.ReplaceFence, slotInfo.Serial, liveActive.ticket.LeaseID, liveActive.ticket.Fence)
			}
			replacedLease = liveActive.ticket.LeaseID
			replacedFence = liveActive.ticket.Fence
			if replacedFence > baseFence {
				baseFence = replacedFence
			}
		} else {
			if liveActive != nil {
				if !liveActive.ticket.Diskless && liveActive.ticket.Principal == req.Principal {
					return envelope.New(envelope.CodeAlreadyLeased, "slot %s is already leased by %s (lease %s, fence %d); use explicit generation takeover to replace", slotInfo.Serial, req.Principal, liveActive.ticket.LeaseID, liveActive.ticket.Fence)
				}
				return envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s", slotInfo.Serial, liveActive.ticket.CallerLabel)
			}
		}

		existingFence, err := d.checkPoolSlotAvailabilityLocked(slotInfo.Serial, now, replacedLease, replacedFence, false)
		if err != nil {
			return err
		}
		if existingFence > baseFence {
			baseFence = existingFence
		}

		if baseFence == ^uint64(0) {
			return envelope.New(envelope.CodeInternal, "fence exhausted for slot %s", slotInfo.Serial)
		}
		wantDirect := transportMode == tunnel.TransportAuto || transportMode == tunnel.TransportP2P
		resp := &LeasePreviewResponse{
			HostID:          d.hostID,
			Slot:            slotInfo.Serial,
			Serial:          slotInfo.Serial,
			Principal:       req.Principal,
			Executor:        execProf.Name,
			TrustMode:       string(execProf.Trust),
			Profile:         caps.Profile,
			TTLSec:          ttlSec,
			Takeover:        takeover,
			CurrentFence:    curFence,
			NextFence:       baseFence + 1,
			ReplacedLeaseID: replacedLease,
			ReplacedFence:   replacedFence,
			Transport:       transportMode,
			DirectAvailable: wantDirect && d.cfg.DirectHost != nil && strings.TrimSpace(d.cfg.DirectHost.OverlayAddr()) != "",
			ReqNonce:        req.Nonce,
		}
		if err := SignLeasePreview(resp, d.hostPriv); err != nil {
			return err
		}
		out = resp
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// handleLeaseAcquire serves direct enrolled caller lease acquisitions.
func (d *Daemon) handleLeaseAcquire(raw json.RawMessage) (*LeaseGrantResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse lease_acquire: %v", err)
	}
	var out *LeaseGrantResponse
	err := d.store.WithPolicyReadLock(func() error {
		now := d.now()
		callerPub, err := VerifyControlRequest(d.store, req, KindLeaseAcquire, now)
		if err != nil {
			return err
		}
		if req.HostID != "" && req.HostID != d.hostID {
			return envelope.New(envelope.CodeApprovalBindingFailed, "request host_id %q does not match host %q", req.HostID, d.hostID)
		}
		if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
			return err
		}
		if err := d.checkDraining(); err != nil {
			return err
		}

		execProf, ok := d.store.LookupExecutor(req.Executor)
		if !ok || execProf.Trust == isolation.TrustUnverified {
			return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q is not enrolled on host %s (remote leasing disabled until isolation is verified or shared_uid is explicitly enrolled)", req.Executor, d.hostID)
		}
		if !execProf.AllowsSlot(req.Slot) {
			return envelope.New(envelope.CodeSlotNotEnrolled, "slot %q is not enrolled for executor %q", req.Slot, req.Executor)
		}
		if execProf.Trust == isolation.TrustSharedUID {
			return envelope.New(envelope.CodeCapabilityNotTrusted, "executor %q uses trust: shared_uid; direct or long-lived leases are refused — use host-approved device-code exec", req.Executor)
		}

		caps, err := isolation.EffectiveCapabilities(execProf.Trust, req.Profile, req.EnrolledPackages, req.ChromeDevTools)
		if err != nil {
			return err
		}
		transportMode, err := d.validateRemoteTransport(req.Transport)
		if err != nil {
			return err
		}
		slotInfo, err := d.validateRemoteSlot(d.ctx, req.Slot)
		if err != nil {
			return err
		}

		ttlSec := req.TTLSec
		if ttlSec <= 0 {
			ttlSec = defaultLeaseTTLSec
		}
		if ttlSec > maxEnrolledLeaseTTLSec {
			return envelope.New(envelope.CodeInvalidInput, "requested ttl %ds exceeds maximum %ds", ttlSec, maxEnrolledLeaseTTLSec)
		}

		unlock := d.slotLock(slotInfo.Serial)
		defer unlock()

		if err := d.reconcileExpiredSlotLocked(slotInfo.Serial); err != nil {
			return err
		}
		if err := d.checkNotCleanupPending(slotInfo.Serial); err != nil {
			return err
		}

		d.mu.Lock()
		cur := d.active[slotInfo.Serial]
		d.mu.Unlock()
		if cur != nil {
			curSnap := cur.snapshot()
			if !curSnap.ticket.Diskless && curSnap.ticket.Principal == req.Principal {
				return envelope.New(envelope.CodeAlreadyLeased, "slot %s is already leased by %s (lease %s, fence %d); use explicit generation takeover to replace", slotInfo.Serial, req.Principal, curSnap.ticket.LeaseID, curSnap.ticket.Fence)
			}
			return envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s", slotInfo.Serial, curSnap.ticket.CallerLabel)
		}

		expiresAt := time.Unix(now.Unix()+int64(ttlSec), 0).UTC()
		grant := GrantTuple{
			HostID:         d.hostID,
			Slot:           slotInfo.Serial,
			Executor:       execProf.Name,
			TrustMode:      string(execProf.Trust),
			Profile:        caps.Profile,
			Capabilities:   caps,
			TTLSec:         ttlSec,
			ExpiresAtUnix:  expiresAt.Unix(),
			NonRenewable:   caps.NonRenewable,
			CallerVerified: true,
			CallerLabel:    req.Principal,
			CallerPubKey:   req.CallerPub,
			Transport:      transportMode,
		}
		al, tk, err := d.mintAndActivateLeaseLocked(slotInfo, execProf, grant, callerPub, nil, nil, req.OneShotExec, "", req.MuxMode, 0, "", 0)
		if err != nil {
			return err
		}

		allowed, _ := isolation.DescribeRights(caps, execProf.Trust)
		if err := d.store.AppendAudit(AuditEntry{
			Event:                   "lease_acquire",
			HostID:                  d.hostID,
			CallerLabel:             req.Principal,
			RequestKeyFingerprint:   tunnel.KeyFingerprint(callerPub),
			Executor:                execProf.Name,
			TrustMode:               string(execProf.Trust),
			Audience:                execProf.Audience(req.Principal),
			Slot:                    slotInfo.Serial,
			LeaseID:                 tk.LeaseID,
			Fence:                   tk.Fence,
			Profile:                 string(caps.Profile),
			EffectiveRights:         allowed,
			DeviceActionAttribution: "none",
		}); err != nil {
			d.rollbackActivatedLeaseLocked(slotInfo.Serial, al, tk)
			return envelope.New(envelope.CodeInternal, "persist mandatory acquire audit entry: %v", err)
		}
		d.announceSlotsAsync()
		out = &LeaseGrantResponse{Ticket: tk}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// handleLeaseTakeover implements spec §4.1 generation-named remote takeover.
func (d *Daemon) handleLeaseTakeover(raw json.RawMessage) (*LeaseGrantResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse lease_takeover: %v", err)
	}
	var out *LeaseGrantResponse
	err := d.store.WithPolicyReadLock(func() error {
		now := d.now()
		callerPub, err := VerifyControlRequest(d.store, req, KindLeaseTakeover, now)
		if err != nil {
			return err
		}
		if req.HostID != "" && req.HostID != d.hostID {
			return envelope.New(envelope.CodeApprovalBindingFailed, "request host_id %q does not match host %q", req.HostID, d.hostID)
		}
		if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
			return err
		}
		if err := d.checkDraining(); err != nil {
			return err
		}
		if req.ReplaceLeaseID == "" || req.ReplaceFence == 0 {
			return envelope.New(envelope.CodeInvalidInput, "takeover requires explicit replace_lease_id and positive replace_fence (spec §4.1)")
		}

		execProf, ok := d.store.LookupExecutor(req.Executor)
		if !ok || execProf.Trust == isolation.TrustUnverified {
			return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q is not enrolled on host %s", req.Executor, d.hostID)
		}
		if !execProf.AllowsSlot(req.Slot) {
			return envelope.New(envelope.CodeSlotNotEnrolled, "slot %q is not enrolled for executor %q", req.Slot, req.Executor)
		}
		if execProf.Trust == isolation.TrustSharedUID {
			return envelope.New(envelope.CodeCapabilityNotTrusted, "caller-initiated takeover is refused under trust: shared_uid (only host-owner approval may replace an incumbent)")
		}

		caps, err := isolation.EffectiveCapabilities(execProf.Trust, req.Profile, req.EnrolledPackages, req.ChromeDevTools)
		if err != nil {
			return err
		}
		transportMode, err := d.validateRemoteTransport(req.Transport)
		if err != nil {
			return err
		}
		slotInfo, err := d.validateRemoteSlot(d.ctx, req.Slot)
		if err != nil {
			return err
		}

		ttlSec := req.TTLSec
		if ttlSec <= 0 {
			ttlSec = defaultLeaseTTLSec
		}
		if ttlSec > maxEnrolledLeaseTTLSec {
			return envelope.New(envelope.CodeInvalidInput, "requested ttl %ds exceeds maximum %ds", ttlSec, maxEnrolledLeaseTTLSec)
		}

		unlock := d.slotLock(slotInfo.Serial)
		defer unlock()

		if err := d.reconcileExpiredSlotLocked(slotInfo.Serial); err != nil {
			return err
		}
		if err := d.checkNotCleanupPending(slotInfo.Serial); err != nil {
			return err
		}

		d.mu.Lock()
		incumbent := d.active[slotInfo.Serial]
		d.mu.Unlock()
		if incumbent == nil {
			return envelope.New(envelope.CodeSuperseded, "expected incumbent lease %s (fence %d) on %s is no longer active", req.ReplaceLeaseID, req.ReplaceFence, slotInfo.Serial)
		}
		incSnap := incumbent.snapshot()

		// Spec §4.1: check principal equality BEFORE generation matching.
		if incSnap.ticket.Diskless || incSnap.ticket.Principal != req.Principal {
			return envelope.New(envelope.CodeHeldByOther, "slot %s is held by another principal (%s); takeover refused", slotInfo.Serial, incSnap.ticket.CallerLabel)
		}
		if incSnap.ticket.LeaseID != req.ReplaceLeaseID || incSnap.ticket.Fence != req.ReplaceFence {
			return envelope.New(envelope.CodeSuperseded, "expected lease %s (fence %d) on %s was already replaced by %s (fence %d)", req.ReplaceLeaseID, req.ReplaceFence, slotInfo.Serial, incSnap.ticket.LeaseID, incSnap.ticket.Fence)
		}

		oldLeaseID := incSnap.ticket.LeaseID
		oldFence := incSnap.ticket.Fence

		// Execute incumbent's synchronous barrier + reverse cleanup BEFORE
		// releasing pool reservation or minting any new ticket (S2-01).
		revErr := incumbent.revoke(envelope.CodeSuperseded)
		d.mu.Lock()
		if d.active[slotInfo.Serial] == incumbent {
			delete(d.active, slotInfo.Serial)
		}
		d.mu.Unlock()
		d.sendPreemptNotice(oldLeaseID, oldFence, envelope.CodeSuperseded)

		if incumbent.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending) {
			_ = d.markCleanupPendingForLease(slotInfo.Serial, oldLeaseID, oldFence, "reverse cleanup unconfirmed during remote takeover")
			d.announceSlotsAsync()
			return envelope.New(envelope.CodeCleanupPending, "incumbent lease %s reverse cleanup could not be confirmed; slot %s parked as cleanup_pending and no new ticket was issued", oldLeaseID, slotInfo.Serial)
		}

		commitNow := d.now()
		expiresAt := time.Unix(commitNow.Unix()+int64(ttlSec), 0).UTC()
		grant := GrantTuple{
			HostID:         d.hostID,
			Slot:           slotInfo.Serial,
			Executor:       execProf.Name,
			TrustMode:      string(execProf.Trust),
			Profile:        caps.Profile,
			Capabilities:   caps,
			TTLSec:         ttlSec,
			ExpiresAtUnix:  expiresAt.Unix(),
			NonRenewable:   caps.NonRenewable,
			ReplaceLeaseID: oldLeaseID,
			ReplaceFence:   oldFence,
			CallerVerified: true,
			CallerLabel:    req.Principal,
			CallerPubKey:   req.CallerPub,
			Transport:      transportMode,
		}
		al, tk, err := d.mintAndActivateLeaseLocked(slotInfo, execProf, grant, callerPub, nil, nil, req.OneShotExec, "", req.MuxMode, oldFence, oldLeaseID, oldFence)
		if err != nil {
			_ = d.releaseSlotInPool(slotInfo.Serial, oldLeaseID, oldFence)
			return err
		}

		allowed, _ := isolation.DescribeRights(caps, execProf.Trust)
		if err := d.store.AppendAudit(AuditEntry{
			Event:                   "lease_takeover",
			HostID:                  d.hostID,
			CallerLabel:             req.Principal,
			RequestKeyFingerprint:   tunnel.KeyFingerprint(callerPub),
			Executor:                execProf.Name,
			TrustMode:               string(execProf.Trust),
			Audience:                execProf.Audience(req.Principal),
			Slot:                    slotInfo.Serial,
			LeaseID:                 tk.LeaseID,
			Fence:                   tk.Fence,
			Profile:                 string(caps.Profile),
			ReplacedLeaseID:         oldLeaseID,
			ReplacedFence:           oldFence,
			EffectiveRights:         allowed,
			DeviceActionAttribution: "none",
		}); err != nil {
			d.rollbackActivatedLeaseLocked(slotInfo.Serial, al, tk)
			return envelope.New(envelope.CodeInternal, "persist mandatory takeover audit entry: %v", err)
		}
		d.announceSlotsAsync()
		out = &LeaseGrantResponse{
			Ticket:          tk,
			ReplacedLeaseID: oldLeaseID,
			ReplacedFence:   oldFence,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// handleLeaseRenew extends an active renewable enrolled lease, updating
// HostBridge, the shared pool LeaseRecord, the activeLease snapshot, and any
// live HostSession transport (S2-01, S2-06, S2-07).
func (d *Daemon) handleLeaseRenew(raw json.RawMessage) (*LeaseRenewResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse lease_renew: %v", err)
	}
	now := d.now()
	if _, err := VerifyControlRequest(d.store, req, KindLeaseRenew, now); err != nil {
		return nil, err
	}
	if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
		return nil, err
	}
	if req.Slot == "" || req.LeaseID == "" || req.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "lease_renew requires slot, lease_id, and fence")
	}

	unlock := d.slotLock(req.Slot)
	defer unlock()

	if err := d.reconcileExpiredSlotLocked(req.Slot); err != nil {
		return nil, err
	}
	d.mu.Lock()
	al := d.active[req.Slot]
	d.mu.Unlock()
	if al == nil {
		return nil, envelope.New(envelope.CodeLeaseExpired, "no active lease on slot %s", req.Slot)
	}
	snap := al.snapshot()
	if al.trust == isolation.TrustSharedUID || snap.ticket.Capabilities.NonRenewable {
		return nil, envelope.New(envelope.CodeCapabilityNotTrusted, "lease %s on executor %q (%s) is non-renewable", snap.ticket.LeaseID, al.executor.Name, al.trust)
	}
	if snap.ticket.Diskless || snap.ticket.Principal != req.Principal {
		return nil, envelope.New(envelope.CodeHeldByOther, "slot %s is leased by %s", req.Slot, snap.ticket.CallerLabel)
	}
	if snap.ticket.LeaseID != req.LeaseID || snap.ticket.Fence != req.Fence {
		return nil, envelope.New(envelope.CodeFenceMismatch, "lease_id/fence (%s,%d) does not match active (%s,%d)", req.LeaseID, req.Fence, snap.ticket.LeaseID, snap.ticket.Fence)
	}

	ttlSec := req.TTLSec
	if ttlSec <= 0 {
		ttlSec = defaultLeaseTTLSec
	}
	if ttlSec > maxEnrolledLeaseTTLSec {
		return nil, envelope.New(envelope.CodeInvalidInput, "renew ttl %ds exceeds maximum %ds", ttlSec, maxEnrolledLeaseTTLSec)
	}
	newExp := time.Unix(now.Unix()+int64(ttlSec), 0).UTC()
	if err := al.bridge.ExtendDeadline(newExp); err != nil {
		return nil, err
	}
	if err := d.extendLeaseInPool(req.Slot, snap.ticket.LeaseID, snap.ticket.Fence, newExp, ttlSec); err != nil {
		return nil, err
	}

	renewedTicket := snap.ticket
	renewedTicket.ExpiresAtUnix = newExp.Unix()
	if err := tunnel.SignTicket(&renewedTicket, d.hostPriv); err != nil {
		return nil, err
	}
	if sess := al.updateRenewed(&renewedTicket, newExp); sess != nil {
		_ = sess.UpdateTicket(&renewedTicket)
	}

	return &LeaseRenewResponse{
		LeaseID:       renewedTicket.LeaseID,
		Slot:          req.Slot,
		Fence:         renewedTicket.Fence,
		ExpiresAt:     newExp.UTC().Format(time.RFC3339),
		ExpiresAtUnix: newExp.Unix(),
		Ticket:        &renewedTicket,
	}, nil
}

// handleLeaseRelease releases an enrolled caller's exact (lease_id, fence).
func (d *Daemon) handleLeaseRelease(raw json.RawMessage) (*LeaseReleaseResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse lease_release: %v", err)
	}
	now := d.now()
	if _, err := VerifyControlRequest(d.store, req, KindLeaseRelease, now); err != nil {
		return nil, err
	}
	if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
		return nil, err
	}
	if req.Slot == "" || req.LeaseID == "" || req.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "lease_release requires slot, lease_id, and fence")
	}

	unlock := d.slotLock(req.Slot)
	defer unlock()

	d.mu.Lock()
	al := d.active[req.Slot]
	d.mu.Unlock()
	if al == nil {
		return &LeaseReleaseResponse{
			Slot:     req.Slot,
			LeaseID:  req.LeaseID,
			Fence:    req.Fence,
			Released: false,
			Ignored:  true,
			Reason:   "slot has no active lease",
		}, nil
	}
	snap := al.snapshot()
	if snap.ticket.LeaseID != req.LeaseID || snap.ticket.Fence != req.Fence {
		return &LeaseReleaseResponse{
			Slot:     req.Slot,
			LeaseID:  req.LeaseID,
			Fence:    req.Fence,
			Released: false,
			Ignored:  true,
			Reason:   "stale lease_id/fence ignored; incumbent untouched",
		}, nil
	}
	if snap.ticket.Diskless || snap.ticket.Principal != req.Principal {
		return nil, envelope.New(envelope.CodeHeldByOther, "slot %s is leased by another principal", req.Slot)
	}

	revErr := al.revoke(envelope.CodeLeaseExpired)
	d.mu.Lock()
	if d.active[req.Slot] == al {
		delete(d.active, req.Slot)
	}
	d.mu.Unlock()
	if al.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending) {
		_ = d.markCleanupPendingForLease(req.Slot, snap.ticket.LeaseID, snap.ticket.Fence, "reverse cleanup unconfirmed during lease release")
		d.announceSlotsAsync()
		return nil, envelope.New(envelope.CodeCleanupPending, "reverse cleanup unconfirmed on %s; slot parked as cleanup_pending", req.Slot)
	}
	if err := d.releaseSlotInPool(req.Slot, snap.ticket.LeaseID, snap.ticket.Fence); err != nil {
		d.announceSlotsAsync()
		return nil, err
	}
	d.announceSlotsAsync()
	return &LeaseReleaseResponse{
		Slot:     req.Slot,
		LeaseID:  req.LeaseID,
		Fence:    req.Fence,
		Released: true,
	}, nil
}

// handleDisklessRelease lets a diskless one-shot exec caller cleanly release
// its own exact generation using its DH-bound HMAC proof.
func (d *Daemon) handleDisklessRelease(raw json.RawMessage) (*LeaseReleaseResponse, error) {
	var req DisklessReleaseReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse diskless_release: %v", err)
	}
	if req.Slot == "" || req.LeaseID == "" || req.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "diskless_release requires slot, lease_id, and fence")
	}

	unlock := d.slotLock(req.Slot)
	defer unlock()

	d.mu.Lock()
	al := d.active[req.Slot]
	d.mu.Unlock()
	if al == nil {
		return &LeaseReleaseResponse{
			Slot: req.Slot, LeaseID: req.LeaseID, Fence: req.Fence,
			Released: false, Ignored: true, Reason: "stale or inactive lease ignored",
		}, nil
	}
	snap := al.snapshot()
	if snap.ticket.LeaseID != req.LeaseID || snap.ticket.Fence != req.Fence {
		return &LeaseReleaseResponse{
			Slot: req.Slot, LeaseID: req.LeaseID, Fence: req.Fence,
			Released: false, Ignored: true, Reason: "stale or inactive lease ignored",
		}, nil
	}
	if !snap.ticket.Diskless || len(al.sharedDH) != 32 {
		return nil, envelope.New(envelope.CodeHeldByOther, "slot %s active lease is not matching diskless lease", req.Slot)
	}
	wantProof, err := ComputeDisklessReleaseProof(al.sharedDH, snap.ticket.GrantDigest, req.LeaseID, req.Slot, req.Fence)
	if err != nil || !hmac.Equal(req.Proof, wantProof) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid diskless release proof")
	}

	revErr := al.revoke(envelope.CodeLeaseExpired)
	d.mu.Lock()
	if d.active[req.Slot] == al {
		delete(d.active, req.Slot)
	}
	d.mu.Unlock()
	if al.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending) {
		_ = d.markCleanupPendingForLease(req.Slot, snap.ticket.LeaseID, snap.ticket.Fence, "reverse cleanup unconfirmed during diskless release")
		d.announceSlotsAsync()
		return nil, envelope.New(envelope.CodeCleanupPending, "reverse cleanup unconfirmed on %s; slot parked as cleanup_pending", req.Slot)
	}
	if err := d.releaseSlotInPool(req.Slot, snap.ticket.LeaseID, snap.ticket.Fence); err != nil {
		d.announceSlotsAsync()
		return nil, err
	}
	d.announceSlotsAsync()
	return &LeaseReleaseResponse{
		Slot:     req.Slot,
		LeaseID:  req.LeaseID,
		Fence:    req.Fence,
		Released: true,
	}, nil
}

// --- Device-code approval flow (§2.1, DONE WHEN (d), (e), (f), S2-02, S2-03, S2-05, S2-08) ---

func (d *Daemon) handleDeviceCodeInit(raw json.RawMessage) (*DeviceCodeOffer, error) {
	var req DeviceCodeInitReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse device_code_init: %v", err)
	}
	var offer *DeviceCodeOffer
	err := d.store.WithPolicyReadLock(func() error {
		if err := d.checkDraining(); err != nil {
			return err
		}
		now := d.now()

		callerVerified, err := VerifyDeviceCodeInitPrincipal(d.store, req, now)
		if err != nil {
			return err
		}
		callerLabel := tunnel.UnverifiedDisklessLabel
		callerPubStr := ""
		if callerVerified {
			if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
				return err
			}
			callerLabel = req.Principal
			callerPubStr = req.CallerPub
		}

		execProf, ok := d.store.LookupExecutor(req.Executor)
		if !ok || execProf.Trust == isolation.TrustUnverified {
			return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q is not enrolled on host %s", req.Executor, d.hostID)
		}
		if !execProf.AllowsSlot(req.Slot) {
			return envelope.New(envelope.CodeSlotNotEnrolled, "slot %q is not enrolled for executor %q", req.Slot, req.Executor)
		}
		if !req.OneShotExec {
			return envelope.New(envelope.CodeCapabilityNotTrusted, "device-code approval grants bounded one-shot exec only; long-lived leases are refused")
		}

		caps, err := isolation.EffectiveCapabilities(execProf.Trust, req.Profile, req.EnrolledPackages, req.ChromeDevTools)
		if err != nil {
			return err
		}
		caps.NonRenewable = true

		ttlSec := req.TTLSec
		maxSec := DeviceCodeMaxTTLSec(execProf)
		if execProf.Trust == isolation.TrustSharedUID {
			if ttlSec <= 0 {
				ttlSec = min(300, maxSec)
			}
			if ttlSec > maxSec {
				return envelope.New(envelope.CodeCapabilityNotTrusted, "requested ttl %ds exceeds trust: shared_uid cap %ds for executor %q", ttlSec, maxSec, execProf.Name)
			}
		} else {
			if ttlSec <= 0 {
				ttlSec = 600
			}
			if ttlSec > maxSec {
				return envelope.New(envelope.CodeInvalidInput, "device-code exec ttl %ds exceeds maximum %ds", ttlSec, maxSec)
			}
		}

		if req.AdvisoryCommand != "" {
			if why := sanitize.CheckSingleLine(req.AdvisoryCommand, 512); why != "" {
				return envelope.New(envelope.CodeInvalidInput, "advisory_command %s", why)
			}
		}
		if (req.ReplaceLeaseID == "") != (req.ReplaceFence == 0) {
			return envelope.New(envelope.CodeInvalidInput, "replace_lease_id and replace_fence must be supplied together")
		}
		if req.MuxMode != "" && req.MuxMode != tunnel.MuxYamux && req.MuxMode != tunnel.MuxConnPerStream {
			return envelope.New(envelope.CodeInvalidInput, "unsupported tunnel mux mode %q", req.MuxMode)
		}
		transportMode, err := d.validateRemoteTransport(req.Transport)
		if err != nil {
			return err
		}
		if !callerVerified {
			// Goal 05 S6: enforce diskless confinement at host grant time until
			// post-approval single-use tailnet enrollment exists.
			if transportMode == tunnel.TransportP2P {
				return envelope.New(envelope.CodeCapabilityUnsupported, "diskless device-code callers are confined to Goal 04 wss relay; direct p2p is refused")
			}
			if transportMode == tunnel.TransportAuto {
				transportMode = tunnel.TransportRelay
			}
		}

		slotInfo, err := d.validateRemoteSlot(d.ctx, req.Slot)
		if err != nil {
			return err
		}
		if err := d.checkNotCleanupPending(slotInfo.Serial); err != nil {
			return err
		}

		// Inspect active incumbent (remote or local pool).
		incumbentHolder := ""
		d.mu.Lock()
		cur := d.active[slotInfo.Serial]
		d.mu.Unlock()
		if cur != nil {
			curSnap := cur.snapshot()
			if !curSnap.revoked && now.Before(curSnap.expiresAt) {
				if req.ReplaceLeaseID == "" {
					return envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s (lease %s, fence %d); owner approval must name the incumbent to replace it", slotInfo.Serial, curSnap.ticket.CallerLabel, curSnap.ticket.LeaseID, curSnap.ticket.Fence)
				}
				if curSnap.ticket.LeaseID != req.ReplaceLeaseID || curSnap.ticket.Fence != req.ReplaceFence {
					return envelope.New(envelope.CodeSuperseded, "requested replacement (%s, fence %d) does not match active incumbent (%s, fence %d)", req.ReplaceLeaseID, req.ReplaceFence, curSnap.ticket.LeaseID, curSnap.ticket.Fence)
				}
				incumbentHolder = curSnap.ticket.CallerLabel
			} else if req.ReplaceLeaseID != "" {
				return envelope.New(envelope.CodeSuperseded, "requested replacement (%s, fence %d) is no longer active", req.ReplaceLeaseID, req.ReplaceFence)
			}
		} else {
			livePool, _ := store.ReadAndReapLeases(d.cfg.StateDir, now, d.pidAlive, false)
			if localRec, busy := livePool[slotInfo.Serial]; busy {
				return envelope.New(envelope.CodeHeldByOther, "slot %s is currently held by local lease %s (owner %s, fence %d)", slotInfo.Serial, localRec.LeaseID, localRec.Owner, localRec.Fence)
			}
			if req.ReplaceLeaseID != "" {
				return envelope.New(envelope.CodeSuperseded, "requested replacement (%s, fence %d) is no longer active", req.ReplaceLeaseID, req.ReplaceFence)
			}
		}

		// Bind absolute wall-clock deadline ONCE into GrantTuple & SAS (S2-03).
		absDeadline := time.Unix(now.Unix()+int64(ttlSec), 0).UTC()
		grant := GrantTuple{
			HostID:          d.hostID,
			Slot:            slotInfo.Serial,
			Executor:        execProf.Name,
			TrustMode:       string(execProf.Trust),
			Profile:         caps.Profile,
			Capabilities:    caps,
			TTLSec:          ttlSec,
			ExpiresAtUnix:   absDeadline.Unix(),
			NonRenewable:    true,
			ReplaceLeaseID:  req.ReplaceLeaseID,
			ReplaceFence:    req.ReplaceFence,
			AdvisoryCommand: req.AdvisoryCommand,
			CallerVerified:  callerVerified,
			CallerLabel:     callerLabel,
			CallerPubKey:    callerPubStr,
			Transport:       transportMode,
		}

		o, _, err := d.approvals.Create(d.hostPriv, req.CallerEphPub, grant, incumbentHolder, req.MuxMode)
		if err != nil {
			return err
		}
		offer = &o
		return nil
	})
	if err != nil {
		return nil, err
	}
	if d.cfg.OnApprovalPending != nil {
		select {
		case d.pendingCh <- offer.RequestID:
		default:
		}
	}
	return offer, nil
}

func (d *Daemon) handleDeviceCodePoll(raw json.RawMessage) (*RedeemStatus, error) {
	var req DeviceCodePollReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse device_code_poll: %v", err)
	}
	st, err := d.approvals.Poll(req.RequestID, req.CallerEphPub, req.PollSeq, req.PollProof)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func (d *Daemon) handleDeviceCodeRedeem(raw json.RawMessage) (*RedeemStatus, error) {
	var req DeviceCodeRedeemReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse device_code_redeem: %v", err)
	}
	st, err := d.approvals.Redeem(req.RequestID, req.CallerEphPub, req.RedeemNonce, req.RedeemProof)
	if err != nil {
		return nil, err
	}
	return &st, nil
}

func capabilitiesEqual(a, b tunnel.Capabilities) bool {
	if a.Profile != b.Profile ||
		a.AllowForward != b.AllowForward ||
		a.AllowReverse != b.AllowReverse ||
		a.AllowChromeDevTools != b.AllowChromeDevTools ||
		a.DenyDevTools != b.DenyDevTools ||
		a.NonRenewable != b.NonRenewable ||
		len(a.EnrolledPackages) != len(b.EnrolledPackages) {
		return false
	}
	ap := append([]string(nil), a.EnrolledPackages...)
	bp := append([]string(nil), b.EnrolledPackages...)
	sort.Strings(ap)
	sort.Strings(bp)
	for i := range ap {
		if ap[i] != bp[i] {
			return false
		}
	}
	return true
}

// Approve commits a pending device-code approval on the host after verifying
// the 80-bit out-of-band SAS, mandatory prompt fields, CURRENT authoritative
// executor & principal policy (S2-02), absolute bound deadline before and after
// any incumbent barrier (S2-03), shared pool reservation (S2-01), and mandatory
// durable audit persistence (S2-05).
func (d *Daemon) Approve(opts ApprovalOptions) (*ApproveResult, error) {
	if err := d.checkDraining(); err != nil {
		return nil, err
	}
	var replacedID string
	var replacedFence uint64

	snap, tk, err := d.approvals.Approve(opts, func(grant GrantTuple, callerEphPub []byte, hostEphPriv *ecdh.PrivateKey, approver string, confirmFullRights bool, muxMode tunnel.MuxMode) (*tunnel.Ticket, error) {
		var minted *tunnel.Ticket
		err := d.store.WithPolicyReadLock(func() error {
			// S2-02: Re-verify pending grant against CURRENT authoritative enrollment
			// (trust mode, slot allowlist, effective capabilities, TTL cap, consent,
			// and verified principal key) serialized with Enroll/Reload!
			execProf, ok := d.store.LookupExecutor(grant.Executor)
			if !ok || execProf.Trust == isolation.TrustUnverified {
				return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q is no longer enrolled", grant.Executor)
			}
			if string(execProf.Trust) != grant.TrustMode {
				return envelope.New(envelope.CodeSuperseded, "executor %q trust mode changed from %q to %q since offer creation; request a fresh approval", grant.Executor, grant.TrustMode, execProf.Trust)
			}
			if !execProf.AllowsSlot(grant.Slot) {
				return envelope.New(envelope.CodeSlotNotEnrolled, "slot %q is no longer enrolled for executor %q", grant.Slot, grant.Executor)
			}
			wantCaps, err := isolation.EffectiveCapabilities(execProf.Trust, grant.Profile, grant.Capabilities.EnrolledPackages, grant.Capabilities.AllowChromeDevTools)
			if err != nil {
				return err
			}
			wantCaps.NonRenewable = true
			if !capabilitiesEqual(grant.Capabilities, wantCaps) {
				return envelope.New(envelope.CodeSuperseded, "executor %q effective rights changed since offer creation; request a fresh approval", grant.Executor)
			}
			now := d.now()
			if execProf.Trust == isolation.TrustSharedUID {
				if grant.TTLSec > execProf.MaxTTLSec || (grant.ExpiresAtUnix-now.Unix()) > int64(execProf.MaxTTLSec) {
					return envelope.New(envelope.CodeSuperseded, "executor %q shared_uid max_ttl_sec (%ds) is now tighter than pending grant; request a fresh approval", grant.Executor, execProf.MaxTTLSec)
				}
				if grant.Profile == adbproto.ProfileFull && !confirmFullRights {
					return envelope.New(envelope.CodeConfirmationRequired, "trust: shared_uid full-rights grant requires --confirm-full-rights for %s", isolation.SharedUIDAudience(execProf.Name))
				}
			}

			// S2-03: Enforce bound absolute deadline BEFORE touching any incumbent.
			if grant.ExpiresAtUnix <= now.Unix() {
				return envelope.New(envelope.CodeDeviceCodeExpired, "approved grant deadline (%s) already elapsed before commit", time.Unix(grant.ExpiresAtUnix, 0).UTC().Format(time.RFC3339))
			}

			// S2-02: Verify enrolled principal still exists with identical key.
			var ticketCallerPub []byte
			var sharedDH []byte
			if grant.CallerVerified {
				rec, ok := d.store.LookupPrincipal(grant.CallerLabel)
				if !ok {
					return envelope.New(envelope.CodeTicketInvalid, "principal %q is no longer enrolled", grant.CallerLabel)
				}
				if grant.CallerPubKey != "" && rec.PubKey != grant.CallerPubKey {
					return envelope.New(envelope.CodeSuperseded, "principal %q enrolled public key changed since offer creation; request a fresh approval", grant.CallerLabel)
				}
				pub, err := rec.PublicKey()
				if err != nil {
					return err
				}
				ticketCallerPub = pub
			} else {
				ticketCallerPub = callerEphPub
				cPub, err := ecdh.X25519().NewPublicKey(callerEphPub)
				if err != nil {
					return envelope.New(envelope.CodeApprovalBindingFailed, "invalid caller ephemeral key: %v", err)
				}
				sharedDH, err = hostEphPriv.ECDH(cPub)
				if err != nil {
					return envelope.New(envelope.CodeApprovalBindingFailed, "compute lease sharedDH: %v", err)
				}
			}

			slotInfo, err := d.validateRemoteSlot(d.ctx, grant.Slot)
			if err != nil {
				return err
			}

			unlock := d.slotLock(slotInfo.Serial)
			defer unlock()

			if err := d.reconcileExpiredSlotLocked(slotInfo.Serial); err != nil {
				return err
			}
			if err := d.checkNotCleanupPending(slotInfo.Serial); err != nil {
				return err
			}

			var floor uint64
			d.mu.Lock()
			incumbent := d.active[slotInfo.Serial]
			d.mu.Unlock()
			if incumbent != nil {
				incSnap := incumbent.snapshot()
				if grant.ReplaceLeaseID == "" {
					return envelope.New(envelope.CodeHeldByOther, "slot %s is leased by %s; approval did not name incumbent", slotInfo.Serial, incSnap.ticket.CallerLabel)
				}
				if incSnap.ticket.LeaseID != grant.ReplaceLeaseID || incSnap.ticket.Fence != grant.ReplaceFence {
					return envelope.New(envelope.CodeSuperseded, "named incumbent (%s, fence %d) was superseded by (%s, fence %d); incumbent untouched", grant.ReplaceLeaseID, grant.ReplaceFence, incSnap.ticket.LeaseID, incSnap.ticket.Fence)
				}
				replacedID = incSnap.ticket.LeaseID
				replacedFence = incSnap.ticket.Fence
				floor = replacedFence

				revErr := incumbent.revoke(envelope.CodeSuperseded)
				d.mu.Lock()
				if d.active[slotInfo.Serial] == incumbent {
					delete(d.active, slotInfo.Serial)
				}
				d.mu.Unlock()
				d.sendPreemptNotice(replacedID, replacedFence, envelope.CodeSuperseded)

				if incumbent.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending) {
					_ = d.markCleanupPendingForLease(slotInfo.Serial, replacedID, replacedFence, "reverse cleanup unconfirmed during owner-approved replacement")
					d.announceSlotsAsync()
					return envelope.New(envelope.CodeCleanupPending, "incumbent %s reverse cleanup unconfirmed; slot %s parked as cleanup_pending", replacedID, slotInfo.Serial)
				}
			} else if grant.ReplaceLeaseID != "" {
				return envelope.New(envelope.CodeSuperseded, "named incumbent (%s, fence %d) is no longer active", grant.ReplaceLeaseID, grant.ReplaceFence)
			}

			// S2-03: Re-check bound absolute deadline AFTER waiting at incumbent barrier!
			if grant.ExpiresAtUnix <= d.now().Unix() {
				if replacedID != "" {
					_ = d.releaseSlotInPool(slotInfo.Serial, replacedID, replacedFence)
					d.announceSlotsAsync()
				}
				return envelope.New(envelope.CodeDeviceCodeExpired, "approved grant deadline (%s) elapsed while waiting at incumbent barrier", time.Unix(grant.ExpiresAtUnix, 0).UTC().Format(time.RFC3339))
			}

			if muxMode == "" {
				muxMode = d.cfg.MuxMode
			}
			al, tkNew, err := d.mintAndActivateLeaseLocked(slotInfo, execProf, grant, ticketCallerPub, hostEphPriv, sharedDH, true, approver, muxMode, floor, replacedID, replacedFence)
			if err != nil {
				if replacedID != "" {
					_ = d.releaseSlotInPool(slotInfo.Serial, replacedID, replacedFence)
					d.announceSlotsAsync()
				}
				return err
			}

			// S2-05: Mandatory durable audit persistence; failure rolls back the
			// grant completely so zero usable ticket or active session survives.
			allowed, _ := isolation.DescribeRights(grant.Capabilities, execProf.Trust)
			if err := d.store.AppendAudit(AuditEntry{
				Event:                   "approve_device_code",
				HostID:                  d.hostID,
				Approver:                approver,
				CallerLabel:             grant.CallerLabel,
				RequestKeyFingerprint:   tunnel.KeyFingerprint(callerEphPub),
				Executor:                execProf.Name,
				TrustMode:               string(execProf.Trust),
				Audience:                execProf.Audience(grant.CallerLabel),
				Slot:                    slotInfo.Serial,
				LeaseID:                 tkNew.LeaseID,
				Fence:                   tkNew.Fence,
				Profile:                 string(grant.Profile),
				ReplacedLeaseID:         replacedID,
				ReplacedFence:           replacedFence,
				EffectiveRights:         allowed,
				DeviceActionAttribution: "none",
			}); err != nil {
				d.rollbackActivatedLeaseLocked(slotInfo.Serial, al, tkNew)
				return envelope.New(envelope.CodeInternal, "persist mandatory approval audit entry: %v", err)
			}

			d.announceSlotsAsync()
			minted = tkNew
			return nil
		})
		if err != nil {
			return nil, err
		}
		return minted, nil
	})
	if err != nil {
		return nil, err
	}

	return &ApproveResult{
		RequestID:       snap.RequestID,
		LeaseID:         tk.LeaseID,
		Slot:            tk.Slot,
		Fence:           tk.Fence,
		Executor:        tk.Executor,
		TrustMode:       tk.TrustMode,
		Audience:        snap.Prompt.Audience,
		ExpiresAt:       time.Unix(tk.ExpiresAtUnix, 0).UTC().Format(time.RFC3339),
		ReplacedLeaseID: replacedID,
		ReplacedFence:   replacedFence,
		Prompt:          snap.Prompt,
	}, nil
}

// Deny rejects a pending device-code approval request and records the owner's
// explicit decision in audit.jsonl. Only this explicit deny is audited; a
// cancelled prompt or an expired request writes nothing. The denial takes
// effect before the audit write and stands if that write fails (the safe
// direction: the request can no longer be approved), and the error says so.
func (d *Daemon) Deny(reqID, approver string) error {
	if why := sanitize.Check(sanitize.ID, approver); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "approver %s", why)
	}
	pa, err := d.approvals.Deny(reqID)
	if err != nil {
		return err
	}
	p := pa.Prompt
	if err := d.store.AppendAudit(AuditEntry{
		Event:                   "deny_device_code",
		HostID:                  d.hostID,
		Approver:                approver,
		CallerLabel:             p.CallerLabel,
		RequestKeyFingerprint:   pa.RequestKeyFP,
		Executor:                p.Executor,
		TrustMode:               p.TrustMode,
		Audience:                p.Audience,
		Slot:                    p.Slot,
		Profile:                 p.Profile,
		DeviceActionAttribution: "none",
		Detail:                  "request " + reqID,
	}); err != nil {
		return envelope.New(envelope.CodeInternal, "approval request %q is denied, but persisting its audit entry failed: %v", reqID, err)
	}
	return nil
}

// --- Core lease activation & host revocation ---

func newRemoteLeaseID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "sl-" + hex.EncodeToString(b[:])
}

func (d *Daemon) rollbackActivatedLeaseLocked(serial string, al *activeLease, tk *tunnel.Ticket) {
	_ = al.revoke(envelope.CodeInternal)
	d.mu.Lock()
	if d.active[serial] == al {
		delete(d.active, serial)
	}
	d.mu.Unlock()
	_ = d.releaseSlotInPool(serial, tk.LeaseID, tk.Fence)
	d.announceSlotsAsync()
}

// mintAndActivateLeaseLocked must be called while holding slotLock(slotInfo.Serial).
func (d *Daemon) mintAndActivateLeaseLocked(
	slotInfo HostSlot,
	execProf ExecutorProfile,
	grant GrantTuple,
	callerPub []byte,
	hostEphPriv *ecdh.PrivateKey,
	sharedDH []byte,
	oneShotExec bool,
	approver string,
	muxMode tunnel.MuxMode,
	fenceFloor uint64,
	replaceLeaseID string,
	replaceFence uint64,
) (*activeLease, *tunnel.Ticket, error) {
	if hostEphPriv == nil {
		var err error
		hostEphPriv, err = tunnel.GenerateX25519Keypair()
		if err != nil {
			return nil, nil, err
		}
	}
	if muxMode == "" {
		muxMode = d.cfg.MuxMode
	}
	if muxMode != tunnel.MuxYamux && muxMode != tunnel.MuxConnPerStream {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "unsupported tunnel mux mode %q", muxMode)
	}

	now := d.now()
	var expiresAt time.Time
	if grant.ExpiresAtUnix > 0 {
		expiresAt = time.Unix(grant.ExpiresAtUnix, 0).UTC()
	} else {
		expiresAt = time.Unix(now.Unix()+int64(grant.TTLSec), 0).UTC()
	}
	if !expiresAt.After(now) {
		return nil, nil, envelope.New(envelope.CodeDeviceCodeExpired, "grant deadline already elapsed")
	}

	leaseID := newRemoteLeaseID()
	principal := ""
	if grant.CallerVerified {
		principal = grant.CallerLabel
	}
	transportMode := grant.Transport
	if transportMode == "" {
		transportMode = tunnel.TransportRelay
	}
	if !grant.CallerVerified {
		if transportMode == tunnel.TransportP2P {
			return nil, nil, envelope.New(envelope.CodeCapabilityUnsupported, "diskless device-code leases are confined to Goal 04 wss relay; direct p2p is refused")
		}
		transportMode = tunnel.TransportRelay
	}
	var directAddr, directNodeKey string
	if grant.CallerVerified && (transportMode == tunnel.TransportAuto || transportMode == tunnel.TransportP2P) && d.cfg.DirectHost != nil {
		directAddr = strings.TrimSpace(d.cfg.DirectHost.OverlayAddr())
		directNodeKey = strings.TrimSpace(d.cfg.DirectHost.NodeKey())
	}
	if transportMode == tunnel.TransportP2P && directAddr == "" {
		return nil, nil, envelope.New(envelope.CodeCapabilityUnsupported, "direct p2p transport is not enabled on host %s", d.hostID)
	}

	// S2-01: Single shared pool.lock transaction verifying no live local/remote
	// holder or cleanup_pending exists, bumping durable fence, and writing
	// <stateDir>/leases/<serial>.json BEFORE any grant.
	fence, err := d.reserveSlotInPool(
		slotInfo.Serial,
		leaseID,
		grant.CallerLabel,
		principal,
		string(grant.Capabilities.Profile),
		string(transportMode),
		fenceFloor,
		expiresAt,
		grant.TTLSec,
		replaceLeaseID,
		replaceFence,
	)
	if err != nil {
		return nil, nil, err
	}

	tid := slotInfo.TransportID
	if tid == 0 {
		tid = 1
	}

	tk := &tunnel.Ticket{
		Version:       tunnel.TicketVersion,
		LeaseID:       leaseID,
		HostID:        d.hostID,
		Slot:          slotInfo.Serial,
		Serial:        slotInfo.Serial,
		Fence:         fence,
		Principal:     principal,
		Diskless:      !grant.CallerVerified,
		CallerLabel:   grant.CallerLabel,
		Executor:      execProf.Name,
		TrustMode:     string(execProf.Trust),
		Capabilities:  grant.Capabilities,
		HostEphPubKey: hostEphPriv.PublicKey().Bytes(),
		CallerPubKey:  append([]byte(nil), callerPub...),
		GrantDigest:   GrantDigest(grant),
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: expiresAt.Unix(),
		TransportID:   tid,
		DeviceProps:   cloneStringMap(slotInfo.DeviceProps),
		DirectAddr:    directAddr,
		DirectNodeKey: directNodeKey,
	}
	if err := tunnel.SignTicket(tk, d.hostPriv); err != nil {
		_ = d.releaseSlotInPool(slotInfo.Serial, leaseID, fence)
		return nil, nil, err
	}

	meta := adbbridge.LeaseMeta{
		LeaseID:          leaseID,
		Slot:             slotInfo.Serial,
		Serial:           slotInfo.Serial,
		Fence:            fence,
		Profile:          grant.Capabilities.Profile,
		ExpiresAt:        expiresAt,
		TransportID:      tid,
		DeviceProps:      cloneStringMap(slotInfo.DeviceProps),
		EnrolledPackages: append([]string(nil), grant.Capabilities.EnrolledPackages...),
	}
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta:                  meta,
		Policy:                grant.Capabilities.ToPolicy(),
		DialUpstream:          d.cfg.DialUpstream,
		RevSocketRoot:         store.RevSocketDir(d.cfg.StateDir),
		Now:                   d.cfg.Now,
		DevToolsInspector:     d.cfg.DevToolsInspector,
		ReverseCleanupTimeout: d.cfg.ReverseCleanupTimeout,
		// The daemon's per-lease scheduler (runLeaseExpiry) is the single
		// owner of this generation's deadline; the bridge keeps only its
		// per-frame wall/elapsed checks.
		DisableExpiryTimer: true,
		// S2-01: Wire the durable write-ahead reverse-target journal so crash
		// recovery or marker-write failures never forget a device reverse mapping.
		OnBeforeReverseAdd: func(serial, lid string, f uint64, devicePort uint16, sockPath string) error {
			return d.recordReverseTarget(serial, lid, f, store.ReverseTargetRecord{
				Port:     devicePort,
				SockPath: sockPath,
			})
		},
		OnAfterReverseClean: func(serial, lid string, f uint64, devicePort uint16) error {
			return d.removeReverseTarget(serial, lid, f, devicePort)
		},
		OnCleanupPending: func(serial, detail string) error {
			return d.markCleanupPendingForLease(serial, leaseID, fence, detail)
		},
	})
	if err != nil {
		_ = d.releaseSlotInPool(slotInfo.Serial, leaseID, fence)
		return nil, nil, err
	}

	dialCtx, dialCancel := context.WithCancel(d.ctx)
	tkCopy := *tk
	al := &activeLease{
		executor:      execProf,
		trust:         execProf.Trust,
		oneShotExec:   oneShotExec,
		approver:      approver,
		hostEphPriv:   hostEphPriv,
		sharedDH:      append([]byte(nil), sharedDH...),
		bridge:        bridge,
		muxMode:       muxMode,
		transportMode: transportMode,
		dialCtx:       dialCtx,
		ticket:        &tkCopy,
		expiresAt:     expiresAt,
		dialCancel:    dialCancel,
	}

	d.mu.Lock()
	d.active[slotInfo.Serial] = al
	d.mu.Unlock()

	// Goal 04 TransportRelay leases dial the broker data channel immediately at
	// grant time for full backwards compatibility. Goal 05 TransportAuto leases
	// open the broker data channel on demand via tunnel_open_relay /
	// diskless_open_relay so long direct discovery timeouts (up to 30s) never
	// exhaust the 10s host handshake window or broker unpaired-socket TTL.
	if d.dialData != nil && transportMode == tunnel.TransportRelay {
		al.mu.Lock()
		if !al.revoked {
			al.sessionState = sessionStateRelayCommitted
			d.startRelayDialLocked(slotInfo.Serial, al)
		}
		al.mu.Unlock()
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		select {
		case <-bridge.Done():
			d.cleanupEndedLease(slotInfo.Serial, al, envelope.CodeLeaseExpired)
		case <-d.ctx.Done():
		}
	}()
	if !d.cfg.DisableExpiryTimer {
		d.wg.Add(1)
		go d.runLeaseExpiry(slotInfo.Serial, al, leaseID, fence)
	}

	return al, tk, nil
}

// startRelayDialLocked launches the host's Goal 04 WSS broker data dial for al.
// Caller MUST hold al.mu and have verified !al.revoked and d.dialData != nil.
func (d *Daemon) startRelayDialLocked(serial string, al *activeLease) {
	if al.dialDone != nil {
		return
	}
	dialDone := make(chan struct{})
	al.dialDone = dialDone
	dialCtx := al.dialCtx
	hostEphPriv := al.hostEphPriv
	bridge := al.bridge
	muxMode := al.muxMode
	oneShotExec := al.oneShotExec

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		dialDoneClosed := false
		closeDialDone := func() {
			if !dialDoneClosed {
				dialDoneClosed = true
				close(dialDone)
			}
		}
		defer closeDialDone()
		curTk := al.snapshot().ticket
		transport, derr := tunnel.DialHostTransport(dialCtx, tunnel.HostAuth{
			Ticket:      &curTk,
			HostPriv:    d.hostPriv,
			HostEphPriv: hostEphPriv,
			CheckFence: func(lid string, f uint64) error {
				return d.checkActiveFence(serial, lid, f, al)
			},
		}, tunnel.MuxConfig{
			Mode:            muxMode,
			YamuxWindowSize: d.cfg.YamuxWindowSize,
			DialData:        d.dialData,
			Now:             d.cfg.Now,
		})
		if derr != nil {
			return
		}
		al.mu.Lock()
		if al.revoked || al.session != nil || al.sessionState != sessionStateRelayCommitted {
			al.mu.Unlock()
			_ = transport.Close()
			return
		}
		sess := tunnel.ServeHostSession(bridge, transport)
		latestTk := *al.ticket
		al.session = sess
		al.mu.Unlock()
		_ = sess.UpdateTicket(&latestTk)
		closeDialDone()

		if oneShotExec {
			select {
			case <-transport.Done():
				d.cleanupEndedLease(serial, al, envelope.CodeLeaseExpired)
			case <-bridge.Done():
			case <-dialCtx.Done():
			}
		}
	}()
}

// openRelayForLease transitions an active TransportAuto lease cleanly to Goal 04
// WSS relay, synchronously retiring any zero-stream direct candidate and
// refusing fallback once any direct stream has been served (Goal 05 S2/S4).
func (d *Daemon) openRelayForLease(serial string, al *activeLease) error {
	al.mu.Lock()
	if al.revoked || al.bridge.IsRevoked() {
		al.mu.Unlock()
		return envelope.New(envelope.CodeLeaseExpired, "lease on slot %s is no longer active", serial)
	}
	switch al.transportMode {
	case tunnel.TransportRelay:
		al.mu.Unlock()
		return nil
	case tunnel.TransportP2P:
		al.mu.Unlock()
		return envelope.New(envelope.CodeCapabilityUnsupported, "lease on slot %s was granted for direct p2p only; relay fallback is refused", serial)
	case tunnel.TransportAuto:
		switch al.sessionState {
		case sessionStateDirectCommitted:
			al.mu.Unlock()
			return envelope.New(envelope.CodeResourceLocked, "direct transport already carried traffic on slot %s; relay fallback/replay is refused", serial)
		case sessionStateRelayCommitted:
			al.mu.Unlock()
			return nil
		case sessionStateIdle, sessionStateDirectCandidate:
			retiring := al.session
			if retiring != nil && retiring.ServedStreams() > 0 {
				al.sessionState = sessionStateDirectCommitted
				al.mu.Unlock()
				return envelope.New(envelope.CodeResourceLocked, "direct transport already carried traffic on slot %s; relay fallback/replay is refused", serial)
			}
			if d.dialData == nil {
				al.mu.Unlock()
				return envelope.New(envelope.CodeBrokerUnreachable, "host has no broker relay dialer configured")
			}
			al.session = nil
			al.sessionState = sessionStateRelayCommitted
			d.startRelayDialLocked(serial, al)
			al.mu.Unlock()
			// Synchronously retire any 0-stream direct candidate outside al.mu
			// so it cannot accept new work or leak goroutines.
			if retiring != nil {
				_ = retiring.Close()
			}
			return nil
		default:
			al.mu.Unlock()
			return envelope.New(envelope.CodeInternal, "unexpected lease session state")
		}
	default:
		al.mu.Unlock()
		return envelope.New(envelope.CodeInvalidInput, "unsupported transport mode %q", al.transportMode)
	}
}

// handleTunnelOpenRelay activates the host's Goal 04 WSS data rendezvous on
// demand for an enrolled caller falling back from TransportAuto (Goal 05 S2/S4).
func (d *Daemon) handleTunnelOpenRelay(raw json.RawMessage) (*TunnelOpenRelayResponse, error) {
	var req SignedControlRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse tunnel_open_relay: %v", err)
	}
	now := d.now()
	if _, err := VerifyControlRequest(d.store, req, KindTunnelOpenRelay, now); err != nil {
		return nil, err
	}
	if req.HostID != "" && req.HostID != d.hostID {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "request host_id %q does not match host %q", req.HostID, d.hostID)
	}
	if err := d.checkReplayNonce(req.Principal, req.Nonce, now); err != nil {
		return nil, err
	}
	if req.Slot == "" || req.LeaseID == "" || req.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "tunnel_open_relay requires slot, lease_id, and fence")
	}

	unlock := d.slotLock(req.Slot)
	defer unlock()

	if err := d.reconcileExpiredSlotLocked(req.Slot); err != nil {
		return nil, err
	}
	d.mu.Lock()
	al := d.active[req.Slot]
	d.mu.Unlock()
	if al == nil {
		return nil, envelope.New(envelope.CodeLeaseExpired, "no active lease on slot %s", req.Slot)
	}
	snap := al.snapshot()
	if snap.ticket.Diskless || snap.ticket.Principal != req.Principal {
		return nil, envelope.New(envelope.CodeHeldByOther, "slot %s is leased by another principal", req.Slot)
	}
	if snap.ticket.LeaseID != req.LeaseID || snap.ticket.Fence != req.Fence {
		return nil, envelope.New(envelope.CodeFenceMismatch, "lease_id/fence (%s,%d) does not match active (%s,%d)", req.LeaseID, req.Fence, snap.ticket.LeaseID, snap.ticket.Fence)
	}
	if err := d.openRelayForLease(req.Slot, al); err != nil {
		return nil, err
	}
	return &TunnelOpenRelayResponse{
		Slot:    req.Slot,
		LeaseID: req.LeaseID,
		Fence:   req.Fence,
		Ready:   true,
	}, nil
}

// handleDisklessOpenRelay activates the host's Goal 04 WSS data rendezvous on
// demand for a diskless TransportAuto caller authenticated with its DH-bound proof.
func (d *Daemon) handleDisklessOpenRelay(raw json.RawMessage) (*TunnelOpenRelayResponse, error) {
	var req DisklessOpenRelayReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "parse diskless_open_relay: %v", err)
	}
	if req.Slot == "" || req.LeaseID == "" || req.Fence == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "diskless_open_relay requires slot, lease_id, and fence")
	}

	unlock := d.slotLock(req.Slot)
	defer unlock()

	if err := d.reconcileExpiredSlotLocked(req.Slot); err != nil {
		return nil, err
	}
	d.mu.Lock()
	al := d.active[req.Slot]
	d.mu.Unlock()
	if al == nil {
		return nil, envelope.New(envelope.CodeLeaseExpired, "no active lease on slot %s", req.Slot)
	}
	snap := al.snapshot()
	if snap.ticket.LeaseID != req.LeaseID || snap.ticket.Fence != req.Fence {
		return nil, envelope.New(envelope.CodeFenceMismatch, "lease_id/fence (%s,%d) does not match active (%s,%d)", req.LeaseID, req.Fence, snap.ticket.LeaseID, snap.ticket.Fence)
	}
	if !snap.ticket.Diskless || len(al.sharedDH) != 32 {
		return nil, envelope.New(envelope.CodeHeldByOther, "slot %s active lease is not matching diskless lease", req.Slot)
	}
	wantProof, err := ComputeDisklessOpenRelayProof(al.sharedDH, snap.ticket.GrantDigest, req.LeaseID, req.Slot, req.Fence)
	if err != nil || !hmac.Equal(req.Proof, wantProof) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid diskless open-relay proof")
	}
	if err := d.openRelayForLease(req.Slot, al); err != nil {
		return nil, err
	}
	return &TunnelOpenRelayResponse{
		Slot:    req.Slot,
		LeaseID: req.LeaseID,
		Fence:   req.Fence,
		Ready:   true,
	}, nil
}

func (d *Daemon) findActiveLeaseByTicket(leaseID string, fence uint64) (string, *activeLease) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for serial, al := range d.active {
		snap := al.snapshot()
		if snap.ticket.LeaseID == leaseID && snap.ticket.Fence == fence {
			return serial, al
		}
	}
	return "", nil
}

// admitDirectConn validates a caller's direct overlay connection against an
// active lease generation (lease_id, fence), runs the mutually authenticated
// E2EE handshake + live fence check above the tailnet, and binds the session
// to the lease's HostBridge. An invalid or unauthorized probe never revokes
// the incumbent lease.
func (d *Daemon) admitDirectConn(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error {
	serial, al := d.findActiveLeaseByTicket(adm.LeaseID, adm.Fence)
	if al == nil {
		return envelope.New(envelope.CodeFenceMismatch, "no active lease matching (%s, fence %d)", adm.LeaseID, adm.Fence)
	}
	al.mu.Lock()
	if al.revoked || al.bridge.IsRevoked() {
		al.mu.Unlock()
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) is no longer active", adm.LeaseID, adm.Fence)
	}
	if al.ticket != nil && al.ticket.Diskless {
		al.mu.Unlock()
		return envelope.New(envelope.CodeCapabilityUnsupported, "lease %s is diskless and confined to Goal 04 wss relay; direct overlay admission is refused", adm.LeaseID)
	}
	if al.transportMode != tunnel.TransportP2P && al.transportMode != tunnel.TransportAuto {
		al.mu.Unlock()
		return envelope.New(envelope.CodeCapabilityUnsupported, "lease %s was granted for relay transport only", adm.LeaseID)
	}
	if al.sessionState != sessionStateIdle || al.session != nil {
		al.mu.Unlock()
		return envelope.New(envelope.CodeResourceLocked, "lease %s already has a bound or completed data session", adm.LeaseID)
	}
	al.admitWG.Add(1)
	curTk := *al.ticket
	dialCtx := al.dialCtx
	al.mu.Unlock()

	admitCtx, admitCancel := context.WithCancel(dialCtx)
	stopParent := context.AfterFunc(ctx, admitCancel)
	transport, err := tunnel.AcceptHostDirectTransport(admitCtx, conn, adm, tunnel.HostAuth{
		Ticket:      &curTk,
		HostPriv:    d.hostPriv,
		HostEphPriv: al.hostEphPriv,
		CheckFence: func(lid string, f uint64) error {
			return d.checkActiveFence(serial, lid, f, al)
		},
	}, d.cfg.YamuxWindowSize)
	stopParent()
	admitCancel()
	if err != nil {
		al.admitWG.Done()
		return err
	}

	al.mu.Lock()
	if al.revoked || al.sessionState != sessionStateIdle || al.session != nil {
		al.mu.Unlock()
		al.admitWG.Done()
		_ = transport.Close()
		return envelope.New(envelope.CodeResourceLocked, "lease %s could not bind direct transport", adm.LeaseID)
	}
	var sess *tunnel.HostSession
	sess = tunnel.ServeHostSessionWithHook(al.bridge, transport, func() error {
		al.mu.Lock()
		defer al.mu.Unlock()
		if al.revoked || al.session != sess || (al.sessionState != sessionStateDirectCandidate && al.sessionState != sessionStateDirectCommitted) {
			return envelope.New(envelope.CodeResourceLocked, "retiring direct candidate session refused stream after handoff")
		}
		al.sessionState = sessionStateDirectCommitted
		return nil
	})
	latestTk := *al.ticket
	al.session = sess
	al.sessionState = sessionStateDirectCandidate
	al.mu.Unlock()
	_ = sess.UpdateTicket(&latestTk)
	al.admitWG.Done()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		select {
		case <-transport.Done():
			al.mu.Lock()
			if al.session != sess {
				// Direct candidate was already retired/superseded (e.g.
				// synchronous OpenRelay handoff); never tear down the active
				// lease or touch the handed-off relay session.
				al.mu.Unlock()
				_ = sess.Close()
				return
			}
			if al.transportMode == tunnel.TransportAuto && !al.revoked &&
				al.sessionState == sessionStateDirectCandidate && sess.ServedStreams() == 0 {
				al.session = nil
				al.sessionState = sessionStateIdle
				al.mu.Unlock()
				_ = sess.Close()
				return
			}
			if al.sessionState == sessionStateDirectCandidate {
				al.sessionState = sessionStateDirectCommitted
			}
			al.mu.Unlock()
			if al.oneShotExec {
				d.cleanupEndedLease(serial, al, envelope.CodeLeaseExpired)
			}
		case <-al.bridge.Done():
		case <-d.ctx.Done():
		}
	}()
	return nil
}

// cleanupEndedLease tears down al after its bridge or transport ended. It is
// generation-checked under slotLock before any effect: when al is no longer the
// slot's active generation, whoever removed it (release, takeover, preempt,
// reconcile, rollback, shutdown) already revoked it and settled its pool record
// or cleanup_pending marker, so a late callback must not touch the successor.
func (d *Daemon) cleanupEndedLease(serial string, al *activeLease, reason envelope.Code) {
	unlock := d.slotLock(serial)
	defer unlock()

	d.mu.Lock()
	current := d.active[serial] == al
	d.mu.Unlock()
	if !current {
		return
	}

	snap := al.snapshot()
	_ = al.revoke(reason)
	d.mu.Lock()
	if d.active[serial] == al {
		delete(d.active, serial)
	}
	d.mu.Unlock()
	if al.bridge.CleanupPending() {
		_ = d.markCleanupPendingForLease(serial, snap.ticket.LeaseID, snap.ticket.Fence, "reverse cleanup unconfirmed on lease end")
	} else if err := d.releaseSlotInPool(serial, snap.ticket.LeaseID, snap.ticket.Fence); err != nil {
		d.retryReleaseLater(serial, snap.ticket.LeaseID, snap.ticket.Fence, err)
	}
	d.announceSlotsAsync()
}

func (d *Daemon) checkActiveFence(serial, leaseID string, fence uint64, al *activeLease) error {
	snap := al.snapshot()
	if snap.revoked {
		code := snap.revokeCode
		if code == "" {
			code = envelope.CodePreempted
		}
		return envelope.New(code, "lease %s (fence %d) was revoked", leaseID, fence)
	}
	if al.bridge.IsRevoked() {
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) is no longer active", leaseID, fence)
	}
	d.mu.Lock()
	cur := d.active[serial]
	d.mu.Unlock()
	if cur != al || snap.ticket.LeaseID != leaseID || snap.ticket.Fence != fence {
		return envelope.New(envelope.CodeFenceMismatch, "presented lease %s (fence %d) does not match active host state", leaseID, fence)
	}
	if !d.now().Before(snap.expiresAt) {
		return envelope.New(envelope.CodeLeaseExpired, "lease %s (fence %d) expired", leaseID, fence)
	}
	return nil
}

// Preempt immediately revokes the active lease on serial (works even when the
// broker is partitioned, spec §4, DONE WHEN (b)).
func (d *Daemon) Preempt(serial, approver, reason string) (*PreemptResult, error) {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "slot %q %s", serial, why)
	}
	unlock := d.slotLock(serial)
	defer unlock()

	d.mu.Lock()
	al := d.active[serial]
	d.mu.Unlock()
	if al == nil {
		return &PreemptResult{Slot: serial, Preempted: false}, nil
	}

	snap := al.snapshot()
	leaseID := snap.ticket.LeaseID
	fence := snap.ticket.Fence
	revErr := al.revoke(envelope.CodePreempted)
	d.mu.Lock()
	if d.active[serial] == al {
		delete(d.active, serial)
	}
	d.mu.Unlock()

	cleanupPend := al.bridge.CleanupPending() || (revErr != nil && envelope.As(revErr).Code == envelope.CodeCleanupPending)
	if cleanupPend {
		_ = d.markCleanupPendingForLease(serial, leaseID, fence, "reverse cleanup unconfirmed during host preempt")
	} else if relErr := d.releaseSlotInPool(serial, leaseID, fence); relErr != nil {
		cleanupPend = true
		_ = d.markCleanupPendingForLease(serial, leaseID, fence, relErr.Error())
	}
	_ = d.store.AppendAudit(AuditEntry{
		Event:                   "preempt",
		HostID:                  d.hostID,
		Approver:                approver,
		CallerLabel:             snap.ticket.CallerLabel,
		Executor:                al.executor.Name,
		TrustMode:               string(al.trust),
		Audience:                al.executor.Audience(snap.ticket.CallerLabel),
		Slot:                    serial,
		LeaseID:                 leaseID,
		Fence:                   fence,
		Profile:                 string(snap.ticket.Capabilities.Profile),
		DeviceActionAttribution: "none",
		Detail:                  reason,
	})
	d.sendPreemptNotice(leaseID, fence, envelope.CodePreempted)
	d.announceSlotsAsync()
	return &PreemptResult{
		Slot:           serial,
		Preempted:      true,
		LeaseID:        leaseID,
		Fence:          fence,
		CleanupPending: cleanupPend,
	}, nil
}

// Drain stops accepting new grants immediately, waits up to grace for active
// leases to finish cleanly, and then preempts any remaining active leases (spec §8.1).
func (d *Daemon) Drain(ctx context.Context, grace time.Duration, approver string) (*DrainResult, error) {
	if grace < 0 {
		grace = 0
	}
	d.mu.Lock()
	d.draining = true
	d.mu.Unlock()
	d.announceSlotsAsync()

	if grace > 0 {
		deadline := time.NewTimer(grace)
		tick := time.NewTicker(25 * time.Millisecond)
	waitLoop:
		for {
			d.mu.Lock()
			remaining := len(d.active)
			d.mu.Unlock()
			if remaining == 0 {
				break waitLoop
			}
			select {
			case <-deadline.C:
				break waitLoop
			case <-ctx.Done():
				break waitLoop
			case <-d.ctx.Done():
				break waitLoop
			case <-tick.C:
			}
		}
		deadline.Stop()
		tick.Stop()
	}

	d.mu.Lock()
	slots := make([]string, 0, len(d.active))
	for s := range d.active {
		slots = append(slots, s)
	}
	d.mu.Unlock()
	sort.Strings(slots)

	res := &DrainResult{Draining: true}
	for _, s := range slots {
		pr, err := d.Preempt(s, approver, "host drain")
		if err == nil && pr.Preempted {
			res.PreemptedSlots = append(res.PreemptedSlots, s)
			if pr.CleanupPending {
				res.CleanupPending = append(res.CleanupPending, s)
			}
		}
	}
	_ = d.store.AppendAudit(AuditEntry{
		Event:                   "drain",
		HostID:                  d.hostID,
		Approver:                approver,
		DeviceActionAttribution: "none",
		Detail:                  "host entered draining state",
	})
	return res, nil
}

// Undrain resumes accepting new grants on the host.
func (d *Daemon) Undrain(approver string) {
	d.mu.Lock()
	d.draining = false
	d.mu.Unlock()
	_ = d.store.AppendAudit(AuditEntry{
		Event:                   "undrain",
		HostID:                  d.hostID,
		Approver:                approver,
		DeviceActionAttribution: "none",
		Detail:                  "host resumed accepting leases",
	})
	d.announceSlotsAsync()
}

// ClearCleanupPending verifies via upstream reverse:list-forward that zero
// lingering reverse mappings exist on serial, then clears both the explicit
// cleanup_pending marker and any dead parked lease record (S2-01).
func (d *Daemon) ClearCleanupPending(ctx context.Context, serial string) error {
	if why := sanitize.Check(sanitize.ID, serial); why != "" {
		return envelope.New(envelope.CodeInvalidInput, "slot %q %s", serial, why)
	}
	unlock := d.slotLock(serial)
	defer unlock()

	if err := adbbridge.VerifyDeviceReverseClean(ctx, d.cfg.DialUpstream, serial); err != nil {
		return err
	}
	h, err := lock.Acquire(ctx, d.cfg.StateDir, lock.DefaultTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	if err := store.DeleteCleanupPending(d.cfg.StateDir, serial); err != nil {
		return err
	}
	d.mu.Lock()
	_, activeInMem := d.active[serial]
	d.mu.Unlock()
	if !activeInMem {
		if rec, ok, rerr := store.ReadLeaseRaw(d.cfg.StateDir, serial); rerr == nil && ok {
			if rec.CleanupPending || (!store.IsLeaseAlive(rec, d.now(), d.pidAlive) && store.HasPendingReverseCleanup(rec)) {
				_ = store.DeleteLease(d.cfg.StateDir, serial)
			}
		}
	}
	d.announceSlotsAsync()
	return nil
}

// boundedStateError is a one-line diagnostic of at most 200 bytes.
func boundedStateError(err error) string {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	if len(msg) > 200 {
		msg = msg[:197] + "..."
	}
	return msg
}

// Status returns a complete race-free read-only snapshot of host daemon state (S2-06).
func (d *Daemon) Status(ctx context.Context) HostStatus {
	discovered := d.discoverSlots(ctx)
	now := d.now()
	// A read failure never defaults a slot to free: the request path refuses
	// on the same errors (checkNotCleanupPending, the lease pool).
	pendingCleanup, cleanupErr := store.ReadEffectiveCleanupPending(d.cfg.StateDir, now, d.pidAlive)
	livePool, poolErr := store.ReadAndReapLeases(d.cfg.StateDir, now, d.pidAlive, false)
	draining, activeSnaps, activeRefs := d.snapshotActiveMap()

	slots := make([]HostSlotStatus, 0, len(discovered))
	for _, s := range discovered {
		plat := s.Platform
		if plat == "" {
			plat = "android"
		}
		kind := s.Kind
		if kind == "" {
			if strings.HasPrefix(s.Serial, "emulator-") {
				kind = "emulator"
			} else {
				kind = "physical"
			}
		}
		fence, fenceErr := store.ReadFence(d.cfg.StateDir, s.Serial)
		st := HostSlotStatus{
			Serial:   s.Serial,
			Platform: plat,
			Kind:     kind,
			Online:   s.Online,
			State:    "free",
			Fence:    fence,
		}
		if readErr := errors.Join(cleanupErr, poolErr, fenceErr); readErr != nil {
			st.State = "unknown"
			st.StateError = boundedStateError(readErr)
		} else if _, parked := pendingCleanup[s.Serial]; parked {
			st.State = "absent"
			st.Absent = "cleanup_pending"
			st.CleanupPending = true
		} else if !s.Online {
			st.State = "offline"
		} else if snap, ok := activeSnaps[s.Serial]; ok && !snap.revoked && now.Before(snap.expiresAt) {
			st.State = "leased"
			st.ActiveLeaseID = snap.ticket.LeaseID
			if snap.ticket.Fence > st.Fence {
				st.Fence = snap.ticket.Fence
			}
		} else if rec, busy := livePool[s.Serial]; busy {
			st.State = "leased"
			st.ActiveLeaseID = rec.LeaseID
			if rec.Fence > st.Fence {
				st.Fence = rec.Fence
			}
		} else if draining {
			st.State = "draining"
		}
		slots = append(slots, st)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Serial < slots[j].Serial })

	activeList := make([]ActiveLeaseInfo, 0, len(activeSnaps))
	for serial, snap := range activeSnaps {
		if snap.revoked || !now.Before(snap.expiresAt) {
			continue
		}
		al := activeRefs[serial]
		activeList = append(activeList, ActiveLeaseInfo{
			LeaseID:     snap.ticket.LeaseID,
			Slot:        snap.ticket.Slot,
			Fence:       snap.ticket.Fence,
			Principal:   snap.ticket.Principal,
			CallerLabel: snap.ticket.CallerLabel,
			Diskless:    snap.ticket.Diskless,
			Executor:    al.executor.Name,
			TrustMode:   string(al.trust),
			Audience:    al.executor.Audience(snap.ticket.CallerLabel),
			Profile:     string(snap.ticket.Capabilities.Profile),
			Transport:   string(al.transportMode),
			Approver:    al.approver,
			OneShotExec: al.oneShotExec,
			ExpiresAt:   snap.expiresAt.UTC().Format(time.RFC3339),
		})
	}
	sort.Slice(activeList, func(i, j int) bool { return activeList[i].Slot < activeList[j].Slot })

	var directStatus *DirectHostStatus
	if d.cfg.DirectHost != nil {
		directStatus = &DirectHostStatus{
			Enabled:            true,
			HardenedBuild:      d.cfg.DirectHost.HardenedBuild(),
			OverlayAddr:        d.cfg.DirectHost.OverlayAddr(),
			NodeKey:            d.cfg.DirectHost.NodeKey(),
			UDPSockets:         d.cfg.DirectHost.UDPSockets(),
			HostTCPListeners:   d.cfg.DirectHost.HostTCPListeners(),
			PortMapperDisabled: d.cfg.DirectHost.PortMapperDisabled(),
			RoutingDisabled:    d.cfg.DirectHost.RoutingDisabled(),
		}
	}

	return HostStatus{
		HostID:            d.hostID,
		HostPub:           base64.StdEncoding.EncodeToString(d.hostPub),
		BrokerURL:         d.cfg.BrokerURL,
		ConnectedToBroker: d.ConnectedToBroker(),
		Draining:          draining,
		ApprovalTTLSec:    int(d.approvals.TTL() / time.Second),
		DirectTransport:   directStatus,
		Slots:             slots,
		ActiveLeases:      activeList,
		PendingApprovals:  d.approvals.List(),
		Executors:         d.store.ListExecutors(),
		Principals:        d.store.ListPrincipals(),
	}
}

// --- Local owner-private 0600 AF_UNIX control socket ---

// HostControlReq is one newline-delimited JSON RPC sent over <stateDir>/host.sock.
type HostControlReq struct {
	Op                string `json:"op"` // status | pending | prompt | approve | deny | preempt | drain | undrain | clear_cleanup | reload
	RequestID         string `json:"request_id,omitempty"`
	Code              string `json:"code,omitempty"`
	PromptToken       string `json:"prompt_token,omitempty"`
	Approver          string `json:"approver,omitempty"`
	ConfirmFullRights bool   `json:"confirm_full_rights,omitempty"`
	Slot              string `json:"slot,omitempty"`
	Reason            string `json:"reason,omitempty"`
	GraceSec          int    `json:"grace_sec,omitempty"`
}

// HostControlResp is the response returned over <stateDir>/host.sock.
type HostControlResp struct {
	OK       bool            `json:"ok"`
	Code     envelope.Code   `json:"code,omitempty"`
	Error    string          `json:"error,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Rendered string          `json:"rendered,omitempty"`
}

func (d *Daemon) startLocalControl() error {
	dir := filepath.Dir(d.ctlSockPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create host control dir %s: %v", dir, err)
	}
	ln, err := net.Listen("unix", d.ctlSockPath)
	if err != nil {
		// Path already exists (or cannot be bound). Probe it without touching a
		// live incumbent or non-socket, and reclaim ONLY if the exact probed
		// socket inode is dead (ECONNREFUSED).
		fiBefore, lerr := os.Lstat(d.ctlSockPath)
		if lerr != nil {
			return envelope.New(envelope.CodeInternal, "listen host control socket %s: %v", d.ctlSockPath, err)
		}
		if fiBefore.Mode()&os.ModeSymlink != 0 || fiBefore.Mode()&os.ModeSocket == 0 {
			return envelope.New(envelope.CodeResourceLocked, "refusing to overwrite non-socket host control path %s", d.ctlSockPath)
		}
		if err := CheckHostControlSocketFree(d.ctlSockPath); err != nil {
			return err
		}
		fiAfter, aerr := os.Lstat(d.ctlSockPath)
		if aerr == nil {
			if !os.SameFile(fiBefore, fiAfter) {
				return envelope.New(envelope.CodeResourceLocked, "host control socket %s changed during liveness probe; refusing to unlink", d.ctlSockPath)
			}
			if rerr := os.Remove(d.ctlSockPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return envelope.New(envelope.CodeInternal, "remove stale host control socket %s: %v", d.ctlSockPath, rerr)
			}
		}
		ln, err = net.Listen("unix", d.ctlSockPath)
		if err != nil {
			if errors.Is(err, unix.EADDRINUSE) {
				return envelope.New(envelope.CodeResourceLocked, "another live provider serve daemon bound %s concurrently", d.ctlSockPath)
			}
			return envelope.New(envelope.CodeInternal, "listen host control socket %s: %v", d.ctlSockPath, err)
		}
	}
	if err := os.Chmod(d.ctlSockPath, 0o600); err != nil {
		_ = ln.Close()
		return envelope.New(envelope.CodeInternal, "chmod host control socket %s: %v", d.ctlSockPath, err)
	}
	d.ctlLn = ln
	d.wg.Add(1)
	go d.acceptLocalControl(ln)
	return nil
}

func (d *Daemon) acceptLocalControl(ln net.Listener) {
	defer d.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		d.wg.Add(1)
		go func(c net.Conn) {
			defer d.wg.Done()
			defer c.Close()
			d.serveLocalControlConn(c)
		}(conn)
	}
}

func (d *Daemon) serveLocalControlConn(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxHostControlLineBytes)
	if !scanner.Scan() {
		return
	}
	var req HostControlReq
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		writeControlResp(conn, HostControlResp{
			OK:    false,
			Code:  envelope.CodeInvalidInput,
			Error: "invalid host control request: " + err.Error(),
		})
		return
	}
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))

	var (
		data     any
		rendered string
		err      error
	)
	switch req.Op {
	case "status":
		data = d.Status(d.ctx)
	case "pending":
		data = d.approvals.List()
	case "prompt":
		var pa PendingApproval
		pa, rendered, err = d.approvals.IssuePrompt(req.RequestID)
		if err == nil {
			data = pa
		}
	case "approve":
		approver := req.Approver
		if approver == "" {
			approver = "owner"
		}
		data, err = d.Approve(ApprovalOptions{
			RequestID:         req.RequestID,
			Code:              req.Code,
			PromptToken:       req.PromptToken,
			RequirePromptAck:  true,
			Approver:          approver,
			ConfirmFullRights: req.ConfirmFullRights,
		})
	case "deny":
		approver := req.Approver
		if approver == "" {
			approver = "owner"
		}
		err = d.Deny(req.RequestID, approver)
		data = map[string]any{"request_id": req.RequestID, "denied": true}
	case "preempt":
		approver := req.Approver
		if approver == "" {
			approver = "owner"
		}
		data, err = d.Preempt(req.Slot, approver, req.Reason)
	case "drain":
		approver := req.Approver
		if approver == "" {
			approver = "owner"
		}
		grace := d.cfg.DrainGrace
		if req.GraceSec > 0 {
			grace = time.Duration(req.GraceSec) * time.Second
		}
		data, err = d.Drain(d.ctx, grace, approver)
	case "undrain":
		approver := req.Approver
		if approver == "" {
			approver = "owner"
		}
		d.Undrain(approver)
		data = map[string]any{"draining": false}
	case "clear_cleanup", "clear_cleanup_pending":
		err = d.ClearCleanupPending(d.ctx, req.Slot)
		data = map[string]any{"slot": req.Slot, "cleanup_pending": false}
	case "reload":
		err = d.store.Reload()
		data = map[string]any{"reloaded": err == nil}
	default:
		err = envelope.New(envelope.CodeInvalidInput, "unknown host control op %q", req.Op)
	}

	if err != nil {
		ae := envelope.As(err)
		writeControlResp(conn, HostControlResp{
			OK:    false,
			Code:  ae.Code,
			Error: ae.Message,
		})
		return
	}
	raw, merr := json.Marshal(data)
	if merr != nil {
		writeControlResp(conn, HostControlResp{
			OK:    false,
			Code:  envelope.CodeInternal,
			Error: merr.Error(),
		})
		return
	}
	writeControlResp(conn, HostControlResp{
		OK:       true,
		Data:     raw,
		Rendered: rendered,
	})
}

func writeControlResp(conn net.Conn, resp HostControlResp) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	_, _ = conn.Write(raw)
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
