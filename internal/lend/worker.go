package lend

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	defaultWorkerDataDialTimeout = tunnel.DefaultRelayDialTimeout
	// defaultTerminalNoticeTimeout bounds the post-barrier owner_revoked ack
	// wait (v0.9.0 spec §10.3: <=250 ms, never before the access barrier).
	defaultTerminalNoticeTimeout = 250 * time.Millisecond
	defaultPhoneVerifyTimeout    = 2 * time.Second
	deadlinePollInterval         = 100 * time.Millisecond
	poolReleaseRetryAttempts     = 2
	poolReleaseRetryBackoff      = 50 * time.Millisecond
	defaultHostRateLimitRetries  = 2
	defaultHostRateLimitInitial  = 250 * time.Millisecond
	defaultHostRateLimitMax      = 1 * time.Second
)

// ConsentAction is the device owner's explicit decision on a lend prompt.
type ConsentAction string

const (
	ActionCancel ConsentAction = "cancel"
	ActionDeny   ConsentAction = "deny"
	ActionGrant  ConsentAction = "grant"
)

// DeviceOption describes one host device shown in the lend picker across all
// four supported kinds: android/{physical,emulator} and ios/{physical,simulator}
// (v1.0.0 spec §1.2, §2.2).
type DeviceOption struct {
	Platform       string                 `json:"platform,omitempty"`    // "android" | "ios"
	DeviceKind     string                 `json:"device_kind,omitempty"` // "physical" | "emulator" | "simulator"
	Serial         string                 `json:"serial"`
	State          string                 `json:"state"` // Android: "device"|"unauthorized"|"offline"; iOS sim: "booted"|"shutdown"; iOS phys: "device"|"locked"|"offline"
	Model          string                 `json:"model,omitempty"`
	Product        string                 `json:"product,omitempty"`
	Device         string                 `json:"device,omitempty"`
	OSVersion      string                 `json:"os_version,omitempty"`
	TransportID    uint64                 `json:"transport_id,omitempty"`
	DeviceSet      string                 `json:"device_set,omitempty"`
	CoreDeviceID   string                 `json:"core_device_id,omitempty"`
	RequiresBoot   bool                   `json:"requires_boot,omitempty"`
	WDAEligibility hostcap.WDAEligibility `json:"wda_eligibility,omitempty"`
	Props          map[string]string      `json:"props,omitempty"`
	Busy           bool                   `json:"busy,omitempty"`
	BusyReason     string                 `json:"busy_reason,omitempty"`
}

// DeviceOptionFromDiscovered adapts a platform-neutral hostcap.DiscoveredDevice
// into a lend picker DeviceOption.
func DeviceOptionFromDiscovered(d hostcap.DiscoveredDevice) DeviceOption {
	var props map[string]string
	if len(d.Props) > 0 {
		props = make(map[string]string, len(d.Props))
		for k, v := range d.Props {
			props[k] = v
		}
	}
	opt := DeviceOption{
		Platform:       d.Platform,
		DeviceKind:     d.DeviceKind,
		Serial:         d.Serial,
		State:          d.State,
		Model:          d.Model,
		Product:        d.Product,
		Device:         d.Device,
		OSVersion:      d.OSVersion,
		TransportID:    d.TransportID,
		DeviceSet:      d.DeviceSet,
		CoreDeviceID:   d.CoreDeviceID,
		RequiresBoot:   d.RequiresBoot,
		WDAEligibility: d.WDAEligibility,
		Props:          props,
	}
	opt.Platform = opt.EffectivePlatform()
	opt.DeviceKind = opt.EffectiveDeviceKind()
	if opt.TransportID == 0 {
		opt.TransportID = opt.EffectiveTransportID()
	}
	return opt
}

// EffectivePlatform returns d.Platform if set, else tunnel.PlatformAndroid.
func (d DeviceOption) EffectivePlatform() string {
	if d.Platform != "" {
		return d.Platform
	}
	return tunnel.PlatformAndroid
}

// EffectiveDeviceKind returns d.DeviceKind if set; for Android it infers
// emulator vs physical from the serial prefix.
func (d DeviceOption) EffectiveDeviceKind() string {
	if d.DeviceKind != "" {
		return d.DeviceKind
	}
	if d.EffectivePlatform() == tunnel.PlatformAndroid {
		if strings.HasPrefix(d.Serial, "emulator-") {
			return tunnel.DeviceKindEmulator
		}
		return tunnel.DeviceKindPhysical
	}
	return ""
}

// IsVirtual reports whether d is an Android emulator or iOS simulator.
func (d DeviceOption) IsVirtual() bool {
	return IsVirtualDevice(d.EffectiveDeviceKind(), d.Serial)
}

// ScreenEligible reports whether d can satisfy cap/screen pre-Grant (spec §7).
func (d DeviceOption) ScreenEligible() bool {
	if d.EffectivePlatform() == tunnel.PlatformIOS {
		return d.WDAEligibility == hostcap.WDAEligible
	}
	return true
}

// ReadyForRequest reports whether d can be selected for a request with the
// given rights and requireScreen requirement (spec §7: ineligible iOS devices
// are disabled whenever a live screen is required).
func (d DeviceOption) ReadyForRequest(rights Rights, requireScreen bool) bool {
	if !d.Ready() {
		return false
	}
	needsScreen := requireScreen || rights == RightsView || rights == RightsInteract
	if needsScreen && !d.ScreenEligible() {
		return false
	}
	return true
}

// ValidWDAStatus reports whether s is in the closed post-Commit WDA
// verification status enum (v1.0.0 spec §7).
func ValidWDAStatus(s string) bool {
	return hostcap.ValidWDAStatus(s)
}

// EffectiveTransportID returns d.TransportID if set, else parses
// d.Props["transport_id"] if present.
func (d DeviceOption) EffectiveTransportID() uint64 {
	if d.TransportID > 0 {
		return d.TransportID
	}
	if raw := strings.TrimSpace(d.Props["transport_id"]); raw != "" {
		if n, err := strconv.ParseUint(raw, 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// DisplayName returns a human-readable device name for consent prompts.
//
//go:noinline
func (d DeviceOption) DisplayName() string {
	switch {
	case d.Model != "" && d.Device != "" && d.Model != d.Device:
		return d.Model + " (" + d.Device + ")"
	case d.Model != "":
		return d.Model
	case d.Device != "":
		return d.Device
	default:
		return d.Serial
	}
}

// Ready reports whether the device is selectable and free to be lent right now.
// Shutdown iOS simulators with RequiresBoot=true are ready (booted on Grant).
func (d DeviceOption) Ready() bool {
	if d.Busy {
		return false
	}
	plat := d.EffectivePlatform()
	kind := d.EffectiveDeviceKind()
	switch plat {
	case tunnel.PlatformAndroid:
		return d.State == "device"
	case tunnel.PlatformIOS:
		if kind == tunnel.DeviceKindSimulator {
			return d.State == "booted" || d.State == "device" || (d.State == "shutdown" && d.RequiresBoot)
		}
		return d.State == "device"
	default:
		return false
	}
}

// ConsentPrompt carries every verified field rendered by a lend Presenter.
// It is constructed strictly AFTER TLS 1.3 key pinning and Request validation.
type ConsentPrompt struct {
	RID               string         `json:"rid"`
	Broker            string         `json:"broker"`
	CallerFingerprint string         `json:"caller_fingerprint"`
	CallerLabel       string         `json:"caller_label"`
	RequestedRights   Rights         `json:"requested_rights"`
	PlatformFilter    PlatformFilter `json:"platform_filter,omitempty"`
	KindFilter        KindFilter     `json:"kind_filter,omitempty"`
	RequireScreen     bool           `json:"require_screen,omitempty"`
	RequestedTTL      time.Duration  `json:"requested_ttl"`
	MaxGrantTTL       time.Duration  `json:"max_grant_ttl"`
	AdvisoryCommand   string         `json:"advisory_command,omitempty"`
	OfferExpiresAt    time.Time      `json:"offer_expires_at"`
	Devices           []DeviceOption `json:"devices"`
	DiscoveryErr      string         `json:"discovery_err,omitempty"`
}

// ConsentSelection is the owner's decision returned by a Presenter.
type ConsentSelection struct {
	Action         ConsentAction
	Serial         string                 // required for ActionGrant
	Platform       string                 // optional; inferred from discovered device when empty
	DeviceKind     string                 // optional; inferred from discovered device when empty
	TransportID    uint64                 // optional fresh adb transport_id observed by live picker at Grant
	DeviceSet      string                 // optional iOS simulator CoreSimulator --set path
	CoreDeviceID   string                 // optional iOS physical CoreDevice identifier
	WDAEligibility hostcap.WDAEligibility // optional iOS pre-Grant WDA eligibility observed at Grant
	Rights         Rights                 // explicit subset of RequestedRights; required for ActionGrant
	TTL            time.Duration          // bounded by [MinLeaseTTL, MaxGrantTTL]; required for ActionGrant
	DenyCode       envelope.Code          // optional structured Deny code for ActionDeny
	Reason         string                 // optional for ActionDeny (closed enum or owner denial; never untrusted free text persisted)
}

// Presenter displays a verified ConsentPrompt to the device owner and returns
// their explicit decision. The shipped CLI only uses an interactive TTY
// presenter; tests inject a fake Presenter via cli.Process.LendPresenter.
type Presenter interface {
	Present(ctx context.Context, prompt ConsentPrompt) (ConsentSelection, error)
}

// PresenterFunc adapts a plain function into a Presenter.
type PresenterFunc func(ctx context.Context, prompt ConsentPrompt) (ConsentSelection, error)

func (f PresenterFunc) Present(ctx context.Context, prompt ConsentPrompt) (ConsentSelection, error) {
	return f(ctx, prompt)
}

// ControlHandle represents a bound per-lease AF_UNIX revocation control server
// (adbadapter.ControlServer injected by internal/cli so internal/lend stays
// transitively free of TCP/UDP/HTTP listeners).
type ControlHandle interface {
	Close() error
}

// ControlStarter binds an owner-private control socket indexed under
// <stateDir>/ctl/<leaseID>.json for one live lend.
type ControlStarter func(stateDir, leaseID string, fence uint64, onRevoke func(reason envelope.Code) error) (ControlHandle, error)

func resolveControlSocketPath(ctl ControlHandle, stateDir, leaseID string) string {
	if sp, ok := ctl.(interface{ SocketPath() string }); ok && sp.SocketPath() != "" {
		return sp.SocketPath()
	}
	if p, err := store.ResolveLeaseControlSocket(stateDir, leaseID); err == nil {
		return p
	}
	return ""
}

// ActiveLendInfo summarizes a newly activated lend generation for observers.
type ActiveLendInfo struct {
	LeaseID          string                 `json:"lease_id"`
	Platform         string                 `json:"platform,omitempty"`
	DeviceKind       string                 `json:"device_kind,omitempty"`
	WDAEligibility   hostcap.WDAEligibility `json:"wda_eligibility,omitempty"`
	Serial           string                 `json:"serial"`
	Model            string                 `json:"model,omitempty"`
	Fence            uint64                 `json:"fence"`
	Rights           Rights                 `json:"rights"`
	CallerFP         string                 `json:"caller_fp"`
	Broker           string                 `json:"broker"`
	Path             string                 `json:"path,omitempty"`
	FallbackReason   tunnel.FallbackReason  `json:"fallback_reason,omitempty"`
	OwnerAttribution *PathAttribution       `json:"owner_attribution,omitempty"`
	StartedAt        time.Time              `json:"started_at"`
	ExpiresAt        time.Time              `json:"expires_at"`
	ControlSocket    string                 `json:"control_socket"`
	// Link reads the lease's live zero-secret link telemetry (nil when
	// unknown); never serialized.
	Link func() LinkStatus `json:"-"`
	// WDAStatus reads the live post-Commit WDA verification status
	// ("" before verification, then closed §7 enum); never serialized.
	WDAStatus func() string `json:"-"`
}

// WorkerResult summarizes the completed lifecycle of one ephemeral lend worker.
type WorkerResult struct {
	Granted           bool                   `json:"granted"`
	LeaseID           string                 `json:"lease_id,omitempty"`
	Platform          string                 `json:"platform,omitempty"`
	DeviceKind        string                 `json:"device_kind,omitempty"`
	WDAEligibility    hostcap.WDAEligibility `json:"wda_eligibility,omitempty"`
	Serial            string                 `json:"serial,omitempty"`
	Model             string                 `json:"model,omitempty"`
	Fence             uint64                 `json:"fence,omitempty"`
	Rights            Rights                 `json:"rights,omitempty"`
	CallerFP          string                 `json:"caller_fp,omitempty"`
	Broker            string                 `json:"broker,omitempty"`
	Path              string                 `json:"path,omitempty"`
	TerminalCause     string                 `json:"terminal_cause,omitempty"`
	Detail            string                 `json:"detail,omitempty"`
	CloseReport       *CloseReport           `json:"close_report,omitempty"`
	OwnerAttribution  *PathAttribution       `json:"owner_attribution,omitempty"`
	CallerAttribution *PathAttribution       `json:"caller_attribution,omitempty"`
	CleanupError      string                 `json:"cleanup_error,omitempty"`
	StartedAt         string                 `json:"started_at,omitempty"`
	EndedAt           string                 `json:"ended_at,omitempty"`
	ExpiresAt         string                 `json:"expires_at,omitempty"`
}

// WorkerConfig configures one ephemeral host lend worker invocation.
type WorkerConfig struct {
	StateDir          string
	ConfiguredBrokers []string
	MaxTTL            time.Duration
	Transport         TransportMode          // owner transport policy: auto (default), direct, or relay
	STUN              *bool                  // owner STUN policy: nil/true enabled, false disabled
	STUNURI           string                 // local STUN URI (default DefaultSTUNURI; never from peer)
	TURNURI           string                 // owner-only TURN/UDP URI (auto mode only; never from peer)
	TURNCredential    TURNCredentialProvider // lazy owner-only credential provider (never called under forced relay/direct)
	Direct            DirectProvider
	DiscoverDevices   func(ctx context.Context) ([]DeviceOption, error)
	DialUpstream      func(ctx context.Context) (net.Conn, error)
	// HostDriver opens device access and serves the granted capabilities
	// (internal/androidhost for Android physical devices, wired by
	// internal/cli). Required.
	HostDriver   hostcap.Driver
	StartControl ControlStarter
	Presenter    Presenter
	HTTPClient   *http.Client
	OwnerName    string

	Now                    func() time.Time
	NowMono                func() time.Duration
	SelfPID                int
	PIDAlive               func(int) bool
	Watchdog               tunnel.WatchdogConfig
	DataDialTimeout        time.Duration
	DirectWaitCap          time.Duration
	DirectHandshakeTimeout time.Duration
	STUNGatherTimeout      time.Duration
	AcceptTimeout          time.Duration
	HandshakeTimeout       time.Duration
	TerminalNoticeTimeout  time.Duration
	PoolLockTimeout        time.Duration
	DispatchLockTimeout    time.Duration
	// Bounded 429 rate-limit backoff for host broker dials (spec D5.3).
	// Zero uses defaults (2 retries, 250ms..1s); negative RateLimitMaxRetries disables retries.
	RateLimitMaxRetries     int
	RateLimitInitialBackoff time.Duration
	RateLimitMaxBackoff     time.Duration

	OnRIDLocked      func(ctx context.Context, rid string) (cleanup func(), err error)
	OnGrantActivated func(ActiveLendInfo)
	// OnBootPhase observes closed-enum simulator boot-on-grant transitions on
	// the Host (in addition to streaming them to the Caller over ctl).
	OnBootPhase func(phase string)
	// OnWDAStatus observes closed-enum post-Commit WDA verification results
	// ("ready" | "runner_failed" | "not_loopback" | "udid_mismatch" | "port_in_use").
	OnWDAStatus func(status string)
	// Share-only callbacks (nil for interactive lend).
	OnGrantIssued func(grant *Grant, info ActiveLendInfo) error
	CancelCh      <-chan struct{}

	// Optional screen-lane overrides for deterministic hermetic tests.
	ScreenHandler        tunnel.ScreenHostHandler
	RelayScreenMaxFrames uint64
	RelayScreenMaxBytes  uint64
}

//go:noinline
func (c WorkerConfig) effectiveTransport() TransportMode {
	if c.Transport == "" {
		return TransportAuto
	}
	return c.Transport
}

//go:noinline
func (c WorkerConfig) effectiveSTUN() bool {
	if c.STUN == nil {
		return true
	}
	return *c.STUN
}

//go:noinline
func (c WorkerConfig) effectiveSTUNURI() string {
	if strings.TrimSpace(c.STUNURI) == "" {
		return DefaultSTUNURI
	}
	return c.STUNURI
}

//go:noinline
func (c WorkerConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

//go:noinline
func (c WorkerConfig) effectiveMaxTTL() time.Duration {
	if c.MaxTTL <= 0 {
		return DefaultOwnerMaxTTL
	}
	if c.MaxTTL > MaxLeaseTTL {
		return MaxLeaseTTL
	}
	return c.MaxTTL
}

//go:noinline
func (c WorkerConfig) dataDialTimeout() time.Duration {
	if c.DataDialTimeout > 0 {
		return c.DataDialTimeout
	}
	return defaultWorkerDataDialTimeout
}

//go:noinline
func (c WorkerConfig) terminalNoticeTimeout() time.Duration {
	if c.TerminalNoticeTimeout > 0 {
		return c.TerminalNoticeTimeout
	}
	return defaultTerminalNoticeTimeout
}

//go:noinline
func (c WorkerConfig) poolLockTimeout() time.Duration {
	if c.PoolLockTimeout > 0 {
		return c.PoolLockTimeout
	}
	return lock.DefaultTimeout
}

//go:noinline
func (c WorkerConfig) dispatchLockTimeout() time.Duration {
	if c.DispatchLockTimeout > 0 {
		return c.DispatchLockTimeout
	}
	return lock.DefaultTimeout
}

func (c WorkerConfig) rateLimitBackoffPolicy() (maxRetries int, initial, maxBackoff time.Duration) {
	if c.RateLimitMaxRetries < 0 {
		return 0, 0, 0
	}
	maxRetries = c.RateLimitMaxRetries
	if maxRetries == 0 {
		maxRetries = defaultHostRateLimitRetries
	}
	maxBackoff = c.RateLimitMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultHostRateLimitMax
	}
	initial = c.RateLimitInitialBackoff
	if initial <= 0 {
		initial = defaultHostRateLimitInitial
	}
	if initial > maxBackoff {
		initial = maxBackoff
	}
	return maxRetries, initial, maxBackoff
}

//go:noinline
func (c WorkerConfig) selfPID() int {
	if c.SelfPID > 0 {
		return c.SelfPID
	}
	return os.Getpid()
}

func (c WorkerConfig) pidAlive(pid int) bool {
	if c.PIDAlive != nil {
		return c.PIDAlive(pid)
	}
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || err == unix.EPERM
}

//go:noinline
func (c WorkerConfig) ownerName() string {
	if s := strings.TrimSpace(c.OwnerName); s != "" {
		return s
	}
	return "owner"
}

type reservedGrant struct {
	leaseID        string
	fence          uint64
	platform       string
	deviceKind     string
	caps           tunnel.Capabilities
	wdaEligibility hostcap.WDAEligibility
	deviceSet      string
	coreDeviceID   string
	requiresBoot   bool
	grant          *Grant
	hostPriv       ed25519.PrivateKey
	hostEphPriv    *ecdh.PrivateKey
	leaseDL        *tunnel.DualDeadline
	ctlSrv         ControlHandle
	rights         Rights
	ttl            time.Duration
	startedAt      time.Time
	expiresWall    time.Time
	model          string
	transportID    uint64
	deviceProps    map[string]string
}

type termSignal struct {
	cause  string
	detail string // always a closed host-owned string, never caller-controlled free text
	code   envelope.Code
}

// RunWorker executes the complete lifecycle of one ephemeral host lend worker
// for a single parsed invitation (spec §§3, 5, 6, 8):
//  1. Validates invitation clock and exact configured broker match before any
//     DNS lookup, network dial, or state-dir write.
//  2. Deduplicates concurrent handlers for the same rid via dispatch.lock +
//     per-rid flock (unlinking rid-*.lock only after reacquiring dispatch.lock).
//  3. Runs TLS 1.3 pinned bootstrap bounded by both wall and monotonic offer
//     deadlines; validates Caller Request before opening the Presenter.
//  4. On Grant: verifies the chosen physical Android phone and its transport
//     INSIDE pool.lock before bumping the fence, binds the 0600 control socket
//     before publishing the pool lease, anchors the wall+monotonic lease
//     DualDeadline once at issuance (enforced through Accept, bridge, tunnel,
//     and supervisor), persists mandatory audit.jsonl, and requires a timely
//     digest-matching Accept (rolling back on failure).
//  5. Serves the live E2EE tunnel over /v1/data with WS + encrypted keepalive
//     and dual wall/monotonic per-frame deadlines under a single-cause
//     supervisor. Ends with exactly ONE ordered cleanup and propagates any
//     unrecovered cleanup error instead of silently reporting success.
func RunWorker(ctx context.Context, inv Invitation, cfg WorkerConfig) (WorkerResult, error) {
	if cfg.StateDir == "" {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "lend worker requires stateDir")
	}
	if cfg.Presenter == nil {
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend worker requires a consent presenter")
	}
	if cfg.DiscoverDevices == nil {
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend worker requires device discovery")
	}
	if cfg.HostDriver == nil {
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend worker requires a host driver")
	}
	if cfg.StartControl == nil {
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "lend worker requires a control socket starter")
	}
	if !v2RIDRe.MatchString(inv.RID) {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "invalid lend invitation rid")
	}
	if len(inv.CallerPub) != ed25519.PublicKeySize || len(inv.InviteSeed) != InviteSeedBytes {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "invalid lend invitation key material")
	}

	// Step 1: Validate clock bounds and exact configured broker match BEFORE
	// touching disk, DNS, or the network (spec §3).
	startNow := cfg.now()
	if err := ValidateProviderClock(inv.ExpiresAtUnix, startNow); err != nil {
		return WorkerResult{}, err
	}
	matchedBroker, err := MatchConfiguredBroker(inv.BrokerURL, cfg.ConfiguredBrokers)
	if err != nil {
		return WorkerResult{}, err
	}
	inv.BrokerURL = matchedBroker

	// Step 1.5: Refuse same-state self-open BEFORE touching rid dedup lock,
	// loopback UI, or dialing the broker (D5.2).
	if ownErr := CheckNotOwnInvitation(cfg.StateDir, inv.RID); ownErr != nil {
		return WorkerResult{}, ownErr
	}

	// Anchor the pre-Grant wall+monotonic DualDeadline ONCE right after Step 1
	// (before any lock wait or potentially slow OnRIDLocked browser launch) so
	// backward wall steps during startup can never reset the monotonic budget.
	offerWallDeadline := time.Unix(inv.ExpiresAtUnix, 0).UTC().Add(ProviderClockSkew)
	offerTTL := offerWallDeadline.Sub(startNow.UTC().Round(0))
	if offerTTL <= 0 {
		return WorkerResult{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
	}
	offerDL := tunnel.NewDualDeadline("offer-"+inv.RID, offerWallDeadline, offerTTL, cfg.now, cfg.NowMono)

	// Step 2: Deduplicate concurrent workers for the same rid with safe
	// dispatch.lock-guarded inode cleanup (S2-6).
	releaseRIDLock, err := acquireRIDDedupLock(ctx, cfg.StateDir, inv.RID, cfg.dispatchLockTimeout())
	if err != nil {
		return WorkerResult{}, err
	}
	defer releaseRIDLock()

	// Step 3: Bound pre-Grant hook, bootstrap, and consent wait on BOTH wall
	// and monotonic clocks.
	preGrantCtx, cancelPreGrant := context.WithCancel(ctx)
	var preGrantExpired atomic.Bool
	offerWatchDone := make(chan struct{})
	go func() {
		defer close(offerWatchDone)
		watchDualDeadline(preGrantCtx, offerDL, func() {
			preGrantExpired.Store(true)
			cancelPreGrant()
		})
	}()
	stopOfferWatch := func() {
		cancelPreGrant()
		<-offerWatchDone
	}

	// Step 3.5: Optional post-lock hook invoked strictly after clock, trusted-
	// broker, and rid-lock checks pass and before dialing the broker. Cleanup
	// runs before releasing the rid lock (LIFO defer).
	if cfg.OnRIDLocked != nil {
		cleanupRID, hookErr := cfg.OnRIDLocked(preGrantCtx, inv.RID)
		if hookErr != nil {
			stopOfferWatch()
			if preGrantExpired.Load() || offerDL.IsExpired() {
				return WorkerResult{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
			}
			return WorkerResult{}, hookErr
		}
		if cleanupRID != nil {
			defer cleanupRID()
		}
	}

	// Synchronously reject an expired offer before dialing the broker so a
	// deadline crossed during OnRIDLocked never makes any network request.
	if preGrantExpired.Load() || offerDL.IsExpired() {
		stopOfferWatch()
		return WorkerResult{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
	}

	ws, err := dialLendHostWithRateLimitBackoff(preGrantCtx, inv, cfg, offerDL)
	if err != nil {
		stopOfferWatch()
		if preGrantExpired.Load() {
			return WorkerResult{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		return WorkerResult{}, err
	}
	// Bind bootConn to a context derived from parent ctx (NOT preGrantCtx) so
	// post-Accept signaling on /v1/lend stays open across stopOfferWatch() and
	// offer expiry during the broker's pairedGrace window (spec §3).
	sigConnCtx, cancelSigConn := context.WithCancel(ctx)
	bootConn := WSToNetConn(sigConnCtx, ws)
	closeBootWS := func() {
		cancelSigConn()
		_ = ws.CloseNow()
		_ = bootConn.Close()
	}

	callerFP := tunnel.KeyFingerprint(inv.CallerPub)

	// Shared termination + control-socket barrier state created before Grant so
	// the per-lease control socket can be bound before publishing the pool lease
	// file (eliminating any pre-Accept unguarded window without holding
	// pool.lock across barrier wait).
	termCh := make(chan termSignal, 4)
	signalTerm := func(sig termSignal) {
		select {
		case termCh <- sig:
		default:
		}
	}
	// The lease's delivery gate exists before the control socket, so a Stop
	// at handler arrival sets the tombstone and runs the access barrier
	// itself (v0.9.0 spec §10.1), whatever the supervisor is blocked on.
	lgate := newLeaseGate()
	var inPreGrant atomic.Bool
	inPreGrant.Store(true)

	onControlRevoke := func(reason envelope.Code) error {
		cause := CauseOwnerRevoked
		detail := "stopped via control socket"
		if reason == envelope.CodeLeaseExpired {
			cause = CauseExpired
			detail = "lease deadline reached"
		}
		signalTerm(termSignal{cause: cause, detail: detail, code: reason})
		lgate.recordStopCause(tunnel.CloseCause(cause))
		if inPreGrant.Load() {
			cancelPreGrant()
		}
		return lgate.Revoke(reason)
	}

	var granted *reservedGrant
	var rollbackErr error

	bootRes, bootErr := RunProviderBootstrapWithSignaling(preGrantCtx, bootConn, inv, ProviderBootstrapOptions{
		Now:              cfg.now,
		HandshakeTimeout: cfg.HandshakeTimeout,
		AcceptTimeout:    cfg.AcceptTimeout,
	}, func(pctx context.Context, req Request) (ProviderDecision, error) {
		if offerDL.IsExpired() {
			return ProviderDecision{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired before consent")
		}
		// Enforce strict transport policy intersection before presenting or
		// reserving a slot: direct vs relay fails closed with capability_unsupported (spec §3).
		if _, ierr := IntersectTransport(req.Transport, cfg.effectiveTransport()); ierr != nil {
			return ProviderDecision{
				Deny:     true,
				DenyCode: envelope.CodeCapabilityUnsupported,
			}, nil
		}
		devices, discErr := cfg.DiscoverDevices(pctx)
		if discErr == nil {
			var annErr error
			devices, annErr = FilterAndAnnotateDevicesForFilter(pctx, cfg.StateDir, devices, req.Platform, req.Kind, cfg.now(), cfg.pidAlive)
			if annErr != nil {
				devices = nil
				discErr = annErr
			}
		} else {
			devices = nil
		}

		maxGrantTTL := min(time.Duration(req.TTLSec)*time.Second, cfg.effectiveMaxTTL(), MaxLeaseTTL)
		prompt := ConsentPrompt{
			RID:               req.RID,
			Broker:            req.BrokerID,
			CallerFingerprint: callerFP,
			CallerLabel:       tunnel.UnverifiedRemoteCallerLabel,
			RequestedRights:   req.Rights,
			PlatformFilter:    req.Platform,
			KindFilter:        req.Kind,
			RequireScreen:     req.RequireScreen,
			RequestedTTL:      time.Duration(req.TTLSec) * time.Second,
			MaxGrantTTL:       maxGrantTTL,
			AdvisoryCommand:   req.AdvisoryCommand,
			OfferExpiresAt:    time.Unix(req.OfferExpiresAtUnix, 0).UTC(),
			Devices:           devices,
		}
		if discErr != nil {
			prompt.DiscoveryErr = discErr.Error()
		}

		sel, perr := cfg.Presenter.Present(pctx, prompt)
		if perr != nil {
			if preGrantExpired.Load() || offerDL.IsExpired() {
				return ProviderDecision{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired during consent")
			}
			// Treat presenter abort/interrupt as silent Cancel so rid stays unconsumed.
			return ProviderDecision{}, nil
		}
		switch sel.Action {
		case ActionCancel, "":
			return ProviderDecision{}, nil

		case ActionDeny:
			denyCode := envelope.CodeLeaseNotApproved
			denyReason := ""
			auditDetail := "denied by owner"
			if IsClosedDenyReason(sel.Reason) {
				denyReason = sel.Reason
				auditDetail = sel.Reason
				switch sel.Reason {
				case DenyReasonVirtualDeviceExclusive:
					denyCode = envelope.CodeResourceLocked
				case DenyReasonWDAUnavailable:
					denyCode = envelope.CodeCapabilityUnsupported
				case DenyReasonNoMatchingDevice:
					denyCode = envelope.CodeNotFound
				}
			}
			// Never persist caller/untrusted free text verbatim (S2-3).
			_ = store.AppendAudit(cfg.StateDir, store.AuditEntry{
				Event:                   "lend_denied",
				HostID:                  "lend-local",
				Approver:                cfg.ownerName(),
				CallerLabel:             tunnel.UnverifiedRemoteCallerLabel,
				RequestKeyFingerprint:   callerFP,
				Executor:                "lend",
				TrustMode:               "shared_uid",
				DeviceActionAttribution: "none",
				Detail:                  auditDetail,
			}, cfg.now)
			return ProviderDecision{Deny: true, DenyCode: denyCode, DenyReason: denyReason}, nil

		case ActionGrant:
			if offerDL.IsExpired() {
				return ProviderDecision{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired before grant")
			}
			if sel.Serial == "" || sanitize.Check(sanitize.ID, sel.Serial) != "" {
				return ProviderDecision{}, envelope.New(envelope.CodeInvalidInput, "grant requires a valid device serial")
			}
			if !sel.Rights.Valid() {
				return ProviderDecision{}, envelope.New(envelope.CodeInvalidInput, "grant requires explicit rights (info, view, interact, or debug), got %q", sel.Rights)
			}
			if !sel.Rights.IsSubsetOf(req.Rights) {
				return ProviderDecision{}, envelope.New(envelope.CodeInvalidInput, "granted rights %q exceed requested rights %q", sel.Rights, req.Rights)
			}
			if sel.TTL < MinLeaseTTL || sel.TTL > maxGrantTTL {
				return ProviderDecision{}, envelope.New(envelope.CodeInvalidInput, "granted ttl %s outside [%s, %s]", sel.TTL, MinLeaseTTL, maxGrantTTL)
			}

			// Remember the device identity observed when the owner picked the
			// device so any disconnect/reconnect or identity swap during
			// pool.lock contention is rejected inside the locked reservation
			// transaction (v0.9.0 S2-4, v1.0.0 spec §2.2).
			expectedTransportID := sel.TransportID
			expectedPlatform := sel.Platform
			expectedDeviceKind := sel.DeviceKind
			expectedDeviceSet := sel.DeviceSet
			expectedCoreDeviceID := sel.CoreDeviceID
			expectedWDAEligibility := sel.WDAEligibility
			for _, d := range devices {
				if d.Serial == sel.Serial {
					if expectedTransportID == 0 {
						expectedTransportID = d.EffectiveTransportID()
					}
					if expectedPlatform == "" {
						expectedPlatform = d.EffectivePlatform()
					}
					if expectedDeviceKind == "" {
						expectedDeviceKind = d.EffectiveDeviceKind()
					}
					if expectedDeviceSet == "" {
						expectedDeviceSet = d.DeviceSet
					}
					if expectedCoreDeviceID == "" {
						expectedCoreDeviceID = d.CoreDeviceID
					}
					if expectedWDAEligibility == "" {
						expectedWDAEligibility = d.WDAEligibility
					}
					break
				}
			}

			// Reap any orphaned per-device host helpers (such as dead-host WDA
			// runner journals) BEFORE checking cleanup_pending inside pool.lock:
			// failed reaps park the affected slot as WDA cleanup_pending, while
			// confirmed reaps retire matching WDA cleanup_pending markers so a
			// reconnected device becomes reusable immediately (S3-6).
			if reaper, ok := cfg.HostDriver.(hostcap.OrphanReaper); ok && reaper != nil && cfg.StateDir != "" {
				rctx, rcancel := context.WithTimeout(pctx, 5*time.Second)
				reapRes := reaper.ReapOrphans(rctx, cfg.StateDir)
				rcancel()
				ApplyOrphanReapResult(cfg.StateDir, reapRes, cfg.now(), cfg.pidAlive, cfg.poolLockTimeout())
			}

			// Verify selected device identity + symmetric virtual-device mutex
			// INSIDE pool.lock (bounded), bump fence, bind 0600 control socket,
			// write pool lease, and anchor the single issuance DualDeadline
			// once (v0.9.0 S2-1/S2-4, v1.0.0 spec §§2.2, 2.3, 3).
			resSlot, rerr := reserveSlotInPool(pctx, reserveRequest{
				stateDir:               cfg.StateDir,
				serial:                 sel.Serial,
				expectedPlatform:       expectedPlatform,
				expectedDeviceKind:     expectedDeviceKind,
				expectedTransportID:    expectedTransportID,
				expectedDeviceSet:      expectedDeviceSet,
				expectedCoreDeviceID:   expectedCoreDeviceID,
				expectedWDAEligibility: expectedWDAEligibility,
				reqPlatformFilter:      req.Platform,
				reqKindFilter:          req.Kind,
				callerFP:               callerFP,
				brokerURL:              inv.BrokerURL,
				rights:                 sel.Rights,
				requireScreen:          req.RequireScreen,
				ttl:                    sel.TTL,
				lockTimeout:            cfg.poolLockTimeout(),
				nowFn:                  cfg.now,
				nowMono:                cfg.NowMono,
				selfPID:                cfg.selfPID(),
				pidAlive:               cfg.pidAlive,
				discover:               cfg.DiscoverDevices,
				startControl:           lgate.controlStarter(cfg.StartControl),
				onRevoke:               onControlRevoke,
				requireTransportID:     false,
				transport:              "lend",
				ownerPrefix:            "lend:",
			})
			if rerr != nil {
				if IsVirtualMutexError(rerr) {
					return ProviderDecision{
						Deny:       true,
						DenyCode:   envelope.CodeResourceLocked,
						DenyReason: DenyReasonVirtualDeviceExclusive,
					}, nil
				}
				if IsWDAUnavailableError(rerr) {
					return ProviderDecision{
						Deny:       true,
						DenyCode:   envelope.CodeCapabilityUnsupported,
						DenyReason: DenyReasonWDAUnavailable,
					}, nil
				}
				if IsNoMatchingDeviceError(rerr) {
					return ProviderDecision{
						Deny:       true,
						DenyCode:   envelope.CodeNotFound,
						DenyReason: DenyReasonNoMatchingDevice,
					}, nil
				}
				return ProviderDecision{}, rerr
			}

			rollbackLease := func(reason string) error {
				return rollbackReservedSlot(cfg, sel.Serial, resSlot, callerFP, "lend", "lend-local", cfg.ownerName(), "lend_rolled_back", resSlot.caps.Profile, reason)
			}

			ttlSec := int(sel.TTL / time.Second)
			codec := leaseCodecFor(resSlot.platform, resSlot.caps)
			// Mandatory audit persistence BEFORE transmitting Grant; failure
			// rolls back the pool lease while preserving the bumped fence.
			if aerr := appendSessionAudit(cfg, "lend_granted", "lend-local", cfg.ownerName(), "lend", callerFP, RedactedDeviceID(resSlot.platform, sel.Serial), resSlot.platform, resSlot.deviceKind, codec, string(resSlot.wdaEligibility), resSlot.leaseID, resSlot.fence, string(resSlot.caps.Profile), []string{string(sel.Rights)}, "anyone using the caller's computer account", fmt.Sprintf("ttl=%ds broker=%s", ttlSec, inv.BrokerURL)); aerr != nil {
				if rbErr := rollbackLease("audit_persistence_failed"); rbErr != nil {
					return ProviderDecision{}, envelope.New(envelope.CodeInternal, "persist lend audit entry: %v (rollback release also failed: %v)", aerr, rbErr)
				}
				return ProviderDecision{}, envelope.New(envelope.CodeInternal, "persist lend audit entry: %v", aerr)
			}

			ownerSTUN := cfg.effectiveSTUN()
			var grantProps map[string]string
			if sel.Rights.AllowsDeviceProps() {
				// Spec §3.3: fixed props are exposed only for info and debug, never view or interact.
				grantProps = resSlot.deviceProps
			}
			grant, hostPriv, hostEphPriv, gerr := BuildSignedGrant(req, GrantSpec{
				Platform:       resSlot.platform,
				DeviceKind:     resSlot.deviceKind,
				WDAEligibility: resSlot.wdaEligibility,
				Slot:           sel.Serial,
				Serial:         sel.Serial,
				Executor:       "lend",
				LeaseID:        resSlot.leaseID,
				Fence:          resSlot.fence,
				Rights:         sel.Rights,
				TTL:            sel.TTL,
				IssuedAt:       resSlot.startedAt,
				OwnerTransport: cfg.effectiveTransport(),
				OwnerSTUN:      &ownerSTUN,
				DeviceProps:    grantProps,
			})
			if gerr != nil {
				if rbErr := rollbackLease("build_grant_failed"); rbErr != nil {
					return ProviderDecision{}, envelope.New(envelope.CodeInternal, "%v (rollback release also failed: %v)", gerr, rbErr)
				}
				return ProviderDecision{}, gerr
			}

			resSlot.grant = grant
			resSlot.hostPriv = hostPriv
			resSlot.hostEphPriv = hostEphPriv
			resSlot.rights = sel.Rights
			resSlot.ttl = sel.TTL
			granted = &resSlot
			return ProviderDecision{
				Grant:              grant,
				CheckLeaseDeadline: resSlot.leaseDL.Check,
				OnRollback: func() {
					rollbackErr = rollbackLease("caller_accept_failed")
				},
			}, nil

		default:
			return ProviderDecision{}, envelope.New(envelope.CodeInvalidInput, "unknown consent action %q", sel.Action)
		}
	})

	inPreGrant.Store(false)
	stopOfferWatch()

	if bootErr != nil {
		closeBootWS()
		if rollbackErr != nil {
			return WorkerResult{}, envelope.New(envelope.As(bootErr).Code, "%s (pool rollback failed: %v)", envelope.As(bootErr).Message, rollbackErr)
		}
		if preGrantExpired.Load() && envelope.As(bootErr).Code != envelope.CodeDeviceCodeExpired {
			return WorkerResult{}, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		return WorkerResult{}, bootErr
	}
	if bootRes == nil || granted == nil || granted.grant == nil || granted.grant.Ticket == nil {
		closeBootWS()
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "bootstrap succeeded without reserved grant")
	}
	if bootRes.Signaling != nil {
		bootRes.Signaling.cleanup = closeBootWS
	}
	defer func() {
		if bootRes.Signaling != nil {
			_ = bootRes.Signaling.Close()
		} else {
			closeBootWS()
		}
	}()

	// Step 5: Post-Accept live lend phase sharing the EXACT issuance-anchored
	// DualDeadline (S2-1) and pre-bound ControlServer.
	return serveGrantedHostSession(ctx, cfg, inv.BrokerURL, callerFP, inv.CallerPub, bootRes, nil, granted, termCh, signalTerm, lgate, "lend", "lend-local", cfg.ownerName(), "lend_ended", nil)
}

func serveGrantedHostSession(
	ctx context.Context, cfg WorkerConfig,
	brokerURL, callerFP string, expectedCallerPub ed25519.PublicKey,
	bootResIn *BootstrapResult, dialBoot func(context.Context, tunnel.DataChannelDialer) (*BootstrapResult, error),
	granted *reservedGrant, termCh <-chan termSignal, signalTerm func(termSignal),
	lgate *leaseGate,
	auditExecutor, auditHostID, auditApprover, auditEndedEvent string,
	onBeforeDial func() error,
) (WorkerResult, error) {
	tk := granted.grant.Ticket
	leaseDL := granted.leaseDL
	ctlSrv := granted.ctlSrv
	// callerSigPub, when set, is required as CallerSig on every data-lane
	// carrier: on claim sessions (the authenticated bootstrap purpose) it is
	// the ticket's CallerIDPub.
	callerSigPub := HostCallerSigPub(bootResIn)
	if callerSigPub == nil && tk.Executor == "share" {
		callerSigPub = expectedCallerPub
	}

	var (
		bootPhaseMu  sync.Mutex
		bootPhases   []string
		bootTerminal bool
		bootLink     *session.Link
	)
	onBootPhase := func(phase string) {
		if !tunnel.ValidBootPhase(phase) {
			return
		}
		bootPhaseMu.Lock()
		if bootTerminal {
			bootPhaseMu.Unlock()
			return
		}
		if len(bootPhases) == 0 || bootPhases[len(bootPhases)-1] != phase {
			if len(bootPhases) >= 8 {
				copy(bootPhases[1:], bootPhases[2:])
				bootPhases[len(bootPhases)-1] = phase
			} else {
				bootPhases = append(bootPhases, phase)
			}
		}
		if phase == tunnel.BootPhaseReady || phase == tunnel.BootPhaseFailed {
			bootTerminal = true
		}
		if bootLink != nil {
			// Serialize live sends with replay under bootPhaseMu so a live
			// phase can never overtake replayed history or leave a stale
			// non-terminal phase after ready/failed (enqueueCtl is non-blocking).
			bootLink.SendBootPhase(phase)
		}
		bootPhaseMu.Unlock()
		if cfg.OnBootPhase != nil {
			cfg.OnBootPhase(phase)
		}
	}

	bridge, err := cfg.HostDriver.OpenDevice(hostcap.DeviceSpec{
		Ticket:                      tk,
		ExpiresAt:                   granted.expiresWall,
		DeviceProps:                 granted.deviceProps,
		DialUpstream:                cfg.DialUpstream,
		ExpectedUpstreamTransportID: granted.transportID,
		DeviceSet:                   granted.deviceSet,
		CoreDeviceID:                granted.coreDeviceID,
		RequiresBoot:                granted.requiresBoot,
		WDAEligibility:              granted.wdaEligibility,
		OnBootPhase:                 onBootPhase,
		Gate:                        lgate.Gate,
		StateDir:                    cfg.StateDir,
		RevSocketRoot:               store.RevSocketDir(cfg.StateDir),
		Now:                         cfg.now,
		NowMono:                     cfg.NowMono,
		CheckDeadline:               leaseDL.Check,
	})
	if err != nil {
		if envelope.As(err).Code == envelope.CodeCleanupPending {
			parkErr := markLendWDACleanupPending(cfg.StateDir, tk.Serial, tk.Platform, tk.DeviceKind, tk.LeaseID, tk.Fence, envelope.As(err).Message, cfg.now(), cfg.poolLockTimeout())
			_ = ctlSrv.Close()
			if parkErr != nil {
				return WorkerResult{}, envelope.New(envelope.CodeCleanupPending, "%s (mark cleanup_pending failed: %v)", envelope.As(err).Message, parkErr)
			}
			return WorkerResult{}, err
		}
		relErr := releaseLendSlotInPoolWithRetry(cfg.StateDir, tk.Serial, tk.LeaseID, tk.Fence, cfg.poolLockTimeout())
		_ = ctlSrv.Close()
		if relErr != nil {
			return WorkerResult{}, envelope.New(envelope.As(err).Code, "%s (pool release failed: %v)", envelope.As(err).Message, relErr)
		}
		return WorkerResult{}, err
	}

	// The lease's delivery gate (v0.9.0 spec §6.2): its predicate is now
	// the device access's liveness, and the device access is its first
	// sink, so a Stop before any capability is served still revokes it
	// through the one barrier. A Stop that already passed the barrier
	// snapshot refuses the sink: revoke the device here and serve nothing.
	ctlGenCheck := func(leaseID string, fence uint64) error {
		if leaseID != tk.LeaseID || fence != tk.Fence {
			return envelope.New(envelope.CodeFenceMismatch, "frame generation (%s,%d) does not match active (%s,%d)", leaseID, fence, tk.LeaseID, tk.Fence)
		}
		return nil
	}
	gate := lgate.Gate
	lgate.dev.Store(&bridge)
	stoppedBeforeServe := false
	if serr := gate.RegisterSink(session.Sink{Name: "device", Abort: bridge.Revoke}); serr != nil {
		_ = bridge.Revoke(envelope.As(serr).Code)
		stoppedBeforeServe = true
	}
	gateFenceCheck := func(leaseID string, fence uint64) error {
		if err := ctlGenCheck(leaseID, fence); err != nil {
			return err
		}
		return gate.CheckActive()
	}

	dataDialer, err := NewLendDataDialer(brokerURL, granted.grant.DataRouteID, cfg.HTTPClient)
	if err != nil {
		_ = gate.Revoke(envelope.CodeInternal)
		bridge.WaitCleanup()
		var relErr error
		if bridge.CleanupPending() {
			lgate.settleReuse(envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending: device cleanup could not be verified", RedactedDeviceID(tk.Platform, tk.Serial)))
			relErr = markLendCleanupPending(cfg.StateDir, tk.Serial, tk.Platform, tk.DeviceKind, tk.LeaseID, tk.Fence, "device cleanup unconfirmed during "+auditExecutor+" teardown", cfg.now(), cfg.poolLockTimeout())
		} else {
			lgate.settleReuse(nil)
			relErr = releaseLendSlotInPoolWithRetry(cfg.StateDir, tk.Serial, tk.LeaseID, tk.Fence, cfg.poolLockTimeout())
		}
		_ = ctlSrv.Close()
		_ = bridge.Close()
		if relErr != nil {
			return WorkerResult{}, envelope.New(envelope.As(err).Code, "%s (pool release failed: %v)", envelope.As(err).Message, relErr)
		}
		return WorkerResult{}, err
	}

	var hs hostcap.Session
	var host *session.Host
	var hostLink *session.Link // the lease's link, for its telemetry
	var wdaStatusMu sync.Mutex
	var wdaStatus string
	setWDAStatus := func(st string) {
		if !hostcap.ValidWDAStatus(st) {
			return
		}
		wdaStatusMu.Lock()
		changed := wdaStatus != st
		wdaStatus = st
		wdaStatusMu.Unlock()
		if changed && cfg.OnWDAStatus != nil {
			cfg.OnWDAStatus(st)
		}
	}
	getWDAStatus := func() string {
		wdaStatusMu.Lock()
		defer wdaStatusMu.Unlock()
		return wdaStatus
	}
	var chosen termSignal
	var hasChosen bool
	if stoppedBeforeServe {
		chosen = termSignal{cause: CauseOwnerRevoked, detail: "stopped before serving", code: envelope.CodePreempted}
		select {
		case sig := <-termCh:
			chosen = sig
		default:
		}
		hasChosen = true
	}
	var dialPhase tunnel.ClosePhase = tunnel.PhaseRelayDial
	var dialFallback tunnel.FallbackReason
	var dialOwnerAttr *tunnel.PathAttribution
	var dialSetupDur time.Duration
	dialStart := time.Now()
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	// Check if deadline already crossed or control stop arrived before emit/dial.
	if leaseDL.IsExpired() {
		chosen = termSignal{cause: CauseExpired, detail: "lease expired before data channel connected", code: envelope.CodeLeaseExpired}
		hasChosen = true
	} else {
		select {
		case sig := <-termCh:
			chosen = sig
			hasChosen = true
		case <-ctx.Done():
			chosen = termSignal{cause: CauseInterrupted, detail: "interrupted", code: envelope.CodePreempted}
			hasChosen = true
		default:
		}
	}

	if !hasChosen {
		negCtx, cancelNeg := context.WithCancel(ctx)
		negStop := make(chan struct{})
		negWatchDone := make(chan struct{})
		var earlySig atomic.Pointer[termSignal]
		go func() {
			defer close(negWatchDone)
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				if leaseDL.IsExpired() {
					s := termSignal{cause: CauseExpired, detail: "lease expired before path commit", code: envelope.CodeLeaseExpired}
					earlySig.CompareAndSwap(nil, &s)
					cancelNeg()
					return
				}
				select {
				case <-negStop:
					return
				case sig := <-termCh:
					s := sig
					earlySig.CompareAndSwap(nil, &s)
					cancelNeg()
					return
				case <-ctx.Done():
					s := termSignal{cause: CauseOwnerRevoked, detail: "worker cancelled", code: envelope.CodePreempted}
					earlySig.CompareAndSwap(nil, &s)
					cancelNeg()
					return
				case <-ticker.C:
				}
			}
		}()

		var (
			negRes    HostNegotiateResult
			negParams HostNegotiateParams
			dialErr   error
		)
		if onBeforeDial != nil {
			if negCtx.Err() != nil {
				dialErr = negCtx.Err()
			} else {
				emitErrCh := make(chan error, 1)
				go func() { emitErrCh <- onBeforeDial() }()
				select {
				case dialErr = <-emitErrCh:
				case <-negCtx.Done():
					dialErr = negCtx.Err()
				}
			}
			if dialErr != nil {
				negRes = HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CauseOwnerRevoked}
			}
		}

		wdCfg := cfg.Watchdog
		if wdCfg.NowMono == nil {
			wdCfg.NowMono = cfg.NowMono
		}

		bootRes := bootResIn
		if dialErr == nil && bootRes == nil && dialBoot != nil {
			bootRes, dialErr = dialBoot(negCtx, dataDialer)
			if dialErr != nil {
				negRes = HostNegotiateResult{Phase: tunnel.PhaseSignaling, Cause: tunnel.CausePathNegotiationLost}
			} else if bootRes != nil && bootRes.Signaling != nil {
				defer bootRes.Signaling.Close()
			}
		}
		if dialErr == nil {
			negParams = HostNegotiateParams{
				Boot:                   bootRes,
				HostPriv:               granted.hostPriv,
				HostEphPriv:            granted.hostEphPriv,
				ExpectedCallerPub:      expectedCallerPub,
				DataDialer:             dataDialer,
				Direct:                 cfg.Direct,
				STUNURI:                cfg.effectiveSTUNURI(),
				STUNGatherTimeout:      cfg.STUNGatherTimeout,
				TURNURI:                cfg.TURNURI,
				TURNCredential:         cfg.TURNCredential,
				DirectWaitCap:          cfg.DirectWaitCap,
				DirectHandshakeTimeout: cfg.DirectHandshakeTimeout,
				RelayDialTimeout:       cfg.dataDialTimeout(),
				LeaseDL:                leaseDL,
				CtlDL:                  ctlDL,
				CheckFence:             gateFenceCheck,
				CtlCheckFence:          ctlGenCheck,
				Watchdog:               wdCfg,
				Now:                    cfg.now,
				NowMono:                cfg.NowMono,
			}
			negRes, dialErr = NegotiateHostSession(negCtx, negParams)
		}
		close(negStop)
		cancelNeg()
		<-negWatchDone

		dialPhase = negRes.Phase
		dialFallback = negRes.FallbackReason
		dialOwnerAttr = negRes.OwnerAttribution
		dialSetupDur = negRes.SetupDuration
		var hostTr *session.Link
		if negRes.Session != nil {
			// The lease-scoped session over successive carriers (v0.9.0
			// spec §6, §8): a lost relay carrier is replaced through the
			// rendezvous ladder within the grace window; Done closes only
			// when the logical session ends.
			recAuth := tunnel.HostAuth{
				Ticket:           tk,
				HostPriv:         granted.hostPriv,
				HostEphPriv:      granted.hostEphPriv,
				CheckFence:       gateFenceCheck,
				CheckDeadline:    leaseDL.Check,
				CtlCheckFence:    ctlGenCheck,
				CtlCheckDeadline: ctlDL.Check,
				Route:            granted.grant.DataRouteID,
			}
			if callerSigPub != nil {
				recAuth.ExpectedCallerEd25519 = callerSigPub
			}
			ladder := func(guard func(tunnel.PathKind, uint64, uint64) error) tunnel.RelayRecovery {
				a := recAuth
				return tunnel.RelayRecovery{
					Ticket: tk,
					Host:   &a,
					Mux:    tunnel.MuxConfig{DialData: dataDialer, Watchdog: wdCfg, Now: cfg.Now, NowMono: cfg.NowMono},
					Guard:  guard,
				}
			}
			relay := func(rctx context.Context, r session.Round) (session.Carrier, error) {
				return ladder(r.Guard).Dial(rctx, r.RGens())
			}
			direct := func(rctx context.Context, r session.Round) (session.Carrier, error) {
				return DirectRecovery{
					Ladder:   ladder(r.Guard),
					Provider: cfg.Direct,
					Params:   HostRecoveryParams(negParams),
				}.Dial(rctx, r.RGens(), r.Guard)
			}
			var recover session.RecoverFunc
			switch mode := granted.grant.EffectiveTransport; {
			case mode == TransportRelay || cfg.Direct == nil && mode != TransportDirect:
				recover = relay
			case mode == TransportDirect && cfg.Direct != nil:
				recover = direct
			case mode == TransportDirect:
				// No direct provider: a forced-direct lease is not recovered.
			default:
				recover = func(rctx context.Context, r session.Round) (session.Carrier, error) {
					return AutoRecovery{
						Direct: DirectRecovery{Ladder: ladder(r.Guard), Provider: cfg.Direct, Params: HostRecoveryParams(negParams)},
						Relay:  ladder(r.Guard),
						Delay:  session.DefaultRaceDelay,
					}.Dial(rctx, r.RGens(), r.Guard)
				}
			}
			// Governed candidates (v0.9.0 spec §9): the Caller asks for one
			// over ctl; it pairs on the candidate ladder and waits for the
			// Caller's Commit while it is measured. Forced relay and a
			// lease without a direct provider have nothing to govern.
			var candidate func(context.Context, session.Round, tunnel.PathKind) (session.Carrier, error)
			if mode := granted.grant.EffectiveTransport; mode != TransportRelay && cfg.Direct != nil {
				candidate = func(rctx context.Context, r session.Round, path tunnel.PathKind) (session.Carrier, error) {
					rr := ladder(r.Guard)
					rr.Names = tunnel.CandidateNames(r.Candidate)
					rr.Ladder.CommitWait = r.CommitWait
					if path == tunnel.PathRelay {
						if mode == TransportDirect {
							return nil, envelope.New(envelope.CodeGuardRefused, "relay candidate under forced direct transport")
						}
						return rr.Dial(rctx, r.RGens())
					}
					params := HostRecoveryParams(negParams)
					params.Class = CandidateClass(path)
					return DirectRecovery{
						Ladder:   rr,
						Provider: cfg.Direct,
						Params:   params,
					}.Dial(rctx, r.RGens(), r.Guard)
				}
			}
			hostTr = session.NewLink(negRes.Session, session.LinkConfig{
				Candidate:     candidate,
				Recover:       recover,
				LeaseDeadline: func() time.Time { return time.Now().Add(leaseDL.Remaining()) },
				Admit: func() error {
					if gate.Stopped() {
						return envelope.New(envelope.CodePreempted, "owner stopped the lease")
					}
					return leaseDL.Check()
				},
			})
			hostLink = hostTr
		}

		if dialErr != nil || hostTr == nil {
			if sig := earlySig.Load(); sig != nil {
				chosen = *sig
			} else if leaseDL.IsExpired() {
				chosen = termSignal{cause: CauseExpired, detail: "lease expired before path commit", code: envelope.CodeLeaseExpired}
			} else {
				c := negRes.Cause
				if !c.Valid() {
					c = tunnel.CauseTransportError
				}
				chosen = termSignal{cause: string(c), detail: closedDetailForCause(c), code: envelope.CodeLeaseExpired}
			}
			hasChosen = true
		} else {
			dialPhase = tunnel.PhaseActive
			hostAuth := &tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      granted.hostPriv,
				HostEphPriv:   granted.hostEphPriv,
				CheckDeadline: leaseDL.Check,
				CheckFence:    gateFenceCheck,
				Route:         granted.grant.DataRouteID,
			}
			if callerSigPub != nil {
				hostAuth.ExpectedCallerEd25519 = callerSigPub
			}
			var serveErr error
			host, serveErr = session.AttachHost(hostTr, gate)
			if serveErr == nil {
				lgate.attachHost(host)
				hs, serveErr = cfg.HostDriver.Serve(bridge, hostTr, hostcap.ServeSpec{
					Gate:                 gate,
					RequireCommit:        true,
					Ticket:               tk,
					RelayScreen:          tunnel.NewRelayScreenAttacher(dataDialer, hostAuth),
					RelayScreenMaxFrames: cfg.RelayScreenMaxFrames,
					RelayScreenMaxBytes:  cfg.RelayScreenMaxBytes,
					StateDir:             cfg.StateDir,
					Now:                  cfg.now,
					ScreenHandler:        cfg.ScreenHandler,
					OnWDAStatus:          setWDAStatus,
					OnCallerReleased: func(tunnel.TerminalNotice) {
						// Host-owned constant detail: never persist caller-supplied free text (S2-3).
						signalTerm(termSignal{
							cause:  CauseCallerReleased,
							detail: "caller released",
							code:   envelope.CodeLeaseExpired,
						})
					},
				})
			} else {
				// Stop passed the barrier snapshot while the carrier was
				// committing: it never serves.
				_ = hostTr.Close()
				chosen = termSignal{cause: CauseOwnerRevoked, detail: "stopped before serving", code: envelope.CodePreempted}
				if sig := earlySig.Load(); sig != nil {
					chosen = *sig
				}
				hs, host = nil, nil
				hasChosen = true
			}
			if serveErr != nil && !hasChosen {
				// Only a driver/device mismatch fails here: end the grant
				// on the transport, with no capability ever served.
				hs, host = nil, nil
				_ = hostTr.Close()
				chosen = termSignal{cause: string(tunnel.CauseTransportError), detail: closedDetailForCause(tunnel.CauseTransportError), code: envelope.As(serveErr).Code}
				hasChosen = true
			}
			if serveErr == nil && !gate.Stopped() {
				bootPhaseMu.Lock()
				for _, p := range bootPhases {
					hostTr.SendBootPhase(p)
				}
				bootLink = hostTr
				bootPhaseMu.Unlock()
			}
			if serveErr == nil && !gate.Stopped() && cfg.OnGrantActivated != nil {
				var actOwnerAttr *PathAttribution
				if a := hostTr.LocalAttribution(); a != nil {
					cp := a.Sanitized()
					actOwnerAttr = &cp
				}
				cfg.OnGrantActivated(ActiveLendInfo{
					LeaseID:          tk.LeaseID,
					Platform:         tk.Platform,
					DeviceKind:       tk.DeviceKind,
					WDAEligibility:   granted.wdaEligibility,
					Serial:           tk.Serial,
					Model:            granted.model,
					Fence:            tk.Fence,
					Rights:           granted.rights,
					CallerFP:         callerFP,
					Broker:           brokerURL,
					Path:             string(hostTr.Path()),
					FallbackReason:   dialFallback,
					OwnerAttribution: actOwnerAttr,
					StartedAt:        granted.startedAt,
					ExpiresAt:        granted.expiresWall,
					ControlSocket:    resolveControlSocketPath(ctlSrv, cfg.StateDir, tk.LeaseID),
					Link:             func() LinkStatus { return LinkStatusOf(hostTr.Telemetry()) },
					WDAStatus:        getWDAStatus,
				})
			}

			if sig := earlySig.Load(); sig != nil {
				chosen = *sig
				hasChosen = true
			}
		}

		// Single-cause supervisor wait: pick exactly ONE terminal cause.
		if !hasChosen {
			ticker := time.NewTicker(deadlinePollInterval)
			for !hasChosen {
				if leaseDL.IsExpired() {
					chosen = termSignal{cause: CauseExpired, detail: "lease deadline reached", code: envelope.CodeLeaseExpired}
					hasChosen = true
					break
				}
				select {
				case sig := <-termCh:
					chosen = sig
					hasChosen = true
				case <-ctx.Done():
					chosen = termSignal{cause: CauseInterrupted, detail: "interrupted", code: envelope.CodePreempted}
					hasChosen = true
				case <-hostTr.Done():
					select {
					case sig := <-termCh:
						chosen = sig
					default:
						if leaseDL.IsExpired() {
							chosen = termSignal{cause: CauseExpired, detail: "lease deadline reached", code: envelope.CodeLeaseExpired}
						} else {
							rep := hostTr.CloseReport()
							chosen = termSignal{cause: string(rep.Cause), detail: closedDetailForCause(rep.Cause), code: envelope.CodeLeaseExpired}
						}
					}
					hasChosen = true
				case <-bridge.Done():
					select {
					case sig := <-termCh:
						chosen = sig
					default:
						if leaseDL.IsExpired() {
							chosen = termSignal{cause: CauseExpired, detail: "lease deadline reached", code: envelope.CodeLeaseExpired}
						} else {
							chosen = termSignal{cause: CauseOwnerRevoked, detail: "bridge revoked", code: envelope.CodePreempted}
						}
					}
					hasChosen = true
				case <-ticker.C:
				}
			}
			ticker.Stop()
		}
	}

	// Single ordered teardown (spec §5.3, v0.9.0 spec §10):
	//  1. End admission immediately.
	//  2. Run (or, when the Stop handler already runs it, wait for) the
	//     gate's access barrier BEFORE sending owner_revoked on ctl (so zero
	//     ADB bytes can pass). A Stop's acknowledgement is that barrier's
	//     completion in the handler itself; nothing here gates it.
	//  3. Join deferred device housekeeping (screen cleanup) before any
	//     pool release, so slot reuse still waits for verified cleanup.
	//  4. Send generation-bound owner_revoked on independent ctl lane with
	//     bounded (<=250 ms) wait for peer terminal_ack (timeout = unconfirmed,
	//     never hostage).
	//  5. Close ctl lane & finalize zero-secret CloseReport.
	//  6. Generation-conditioned pool release (with bounded retry) keeping fence.
	//  7. Record local history (with CloseReport) and audit once.
	//  8. Always close control socket and bridge even on cleanup failure.
	//  9. Propagate any remaining cleanup failure rather than reporting success (S2-5).
	var closeReport CloseReport
	if hs != nil {
		host.EndAdmission()
		host.RecordCause(tunnel.CloseCause(chosen.cause), tunnel.PhaseTeardown)
		_ = host.RevokeAccess(chosen.code)
		if chosen.cause == CauseOwnerRevoked || chosen.cause == CauseExpired || chosen.cause == CauseInterrupted {
			noticeCause := chosen.cause
			if noticeCause == CauseInterrupted {
				noticeCause = CauseOwnerRevoked
			}
			nctx, ncancel := context.WithTimeout(context.Background(), cfg.terminalNoticeTimeout())
			_ = host.NotifyOwnerRevoked(nctx, noticeCause)
			ncancel()
		}
		_ = hs.Close()
		closeReport = host.CloseReport()
	} else {
		_ = gate.Revoke(chosen.code)
		var ownerAttr tunnel.PathAttribution
		if dialOwnerAttr != nil {
			ownerAttr = dialOwnerAttr.Sanitized()
		} else {
			ownerAttr = tunnel.PathAttribution{
				NegotiateMS:    tunnel.DurationMS(time.Since(dialStart)),
				SelectedPair:   tunnel.UnknownSelectedPair(),
				FallbackReason: dialFallback,
			}.Sanitized()
		}
		// Preserve setup_ms strictly as carrier setup time (0 when no carrier
		// completed setup; completed direct or WS carrier setup duration if
		// carrier connected before Commit failed).
		setupMS := tunnel.DurationMS(dialSetupDur)
		if setupMS == 0 {
			setupMS = ownerAttr.Phases.WSSetupMS
		}
		closeReport = tunnel.CloseReport{
			Cause:           tunnel.CloseCause(chosen.cause),
			Phase:           dialPhase,
			FallbackReason:  dialFallback,
			SetupMS:         setupMS,
			NegotiateMS:     ownerAttr.NegotiateMS,
			DirectAttemptMS: ownerAttr.DirectAttemptMS,
			Attribution:     &ownerAttr,
		}.Sanitized()
	}

	var cleanupErr error
	recordCleanupErr := func(err error) {
		if err != nil && cleanupErr == nil {
			cleanupErr = err
		}
	}

	bridge.WaitCleanup()
	if bridge.CleanupPending() {
		lgate.settleReuse(envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending: device cleanup could not be verified", RedactedDeviceID(tk.Platform, tk.Serial)))
		type wdaOnlyCleanup interface{ WDACleanupPendingOnly() bool }
		if wc, ok := bridge.(wdaOnlyCleanup); ok && wc.WDACleanupPendingOnly() {
			recordCleanupErr(markLendWDACleanupPending(cfg.StateDir, tk.Serial, tk.Platform, tk.DeviceKind, tk.LeaseID, tk.Fence, "WDA runner cleanup unconfirmed during "+auditExecutor+" teardown", cfg.now(), cfg.poolLockTimeout()))
		} else {
			recordCleanupErr(markLendCleanupPending(cfg.StateDir, tk.Serial, tk.Platform, tk.DeviceKind, tk.LeaseID, tk.Fence, "device cleanup unconfirmed during "+auditExecutor+" teardown", cfg.now(), cfg.poolLockTimeout()))
		}
	} else {
		lgate.settleReuse(nil)
		recordCleanupErr(releaseLendSlotInPoolWithRetry(cfg.StateDir, tk.Serial, tk.LeaseID, tk.Fence, cfg.poolLockTimeout()))
	}

	endedAt := cfg.now().UTC()
	reportCopy := closeReport
	var histOwnerAttr, histCallerAttr *PathAttribution
	if closeReport.Attribution != nil {
		cp := closeReport.Attribution.Sanitized()
		histOwnerAttr = &cp
	}
	if closeReport.PeerAttribution != nil {
		cp := closeReport.PeerAttribution.Sanitized()
		histCallerAttr = &cp
	}
	var histLink *LinkStatus
	if hostLink != nil {
		ls := LinkStatusOf(hostLink.Telemetry())
		ls = ls.Ended()
		histLink = &ls
	}
	redactedID := RedactedDeviceID(tk.Platform, tk.Serial)
	codec := leaseCodecFor(tk.Platform, tk.Capabilities)
	finalWDA := string(granted.wdaEligibility)
	if ws := getWDAStatus(); ws != "" {
		finalWDA = ws
	}
	recordCleanupErr(AppendHistory(cfg.StateDir, HistoryEntry{
		Timestamp:         endedAt.Format(time.RFC3339),
		LeaseID:           tk.LeaseID,
		Platform:          tk.Platform,
		DeviceKind:        tk.DeviceKind,
		Codec:             codec,
		WDA:               finalWDA,
		Serial:            redactedID,
		Model:             granted.model,
		Fence:             tk.Fence,
		Rights:            granted.rights,
		CallerFP:          callerFP,
		Broker:            brokerURL,
		Path:              string(closeReport.Path),
		Cause:             string(closeReport.Cause),
		Detail:            chosen.detail,
		CloseReport:       &reportCopy,
		OwnerAttribution:  histOwnerAttr,
		CallerAttribution: histCallerAttr,
		Link:              histLink,
		StartedAt:         granted.startedAt.Format(time.RFC3339),
		EndedAt:           endedAt.Format(time.RFC3339),
		ExpiresAt:         granted.expiresWall.Format(time.RFC3339),
	}))
	if auditHostID == "" {
		auditHostID = tk.HostID
	}
	recordCleanupErr(appendSessionAudit(cfg, auditEndedEvent, auditHostID, auditApprover, auditExecutor, callerFP, redactedID, tk.Platform, tk.DeviceKind, codec, finalWDA, tk.LeaseID, tk.Fence, string(tk.Capabilities.Profile), []string{string(granted.rights)}, "", string(closeReport.Cause)))

	// Always close sockets and bridge even when pool/history/audit cleanup fails.
	_ = ctlSrv.Close()
	recordCleanupErr(bridge.Close())

	resReport := closeReport
	var resOwnerAttr, resCallerAttr *PathAttribution
	if histOwnerAttr != nil {
		cp := *histOwnerAttr
		resOwnerAttr = &cp
	}
	if histCallerAttr != nil {
		cp := *histCallerAttr
		resCallerAttr = &cp
	}
	res := WorkerResult{
		Granted:           true,
		LeaseID:           tk.LeaseID,
		Platform:          tk.Platform,
		DeviceKind:        tk.DeviceKind,
		WDAEligibility:    granted.wdaEligibility,
		Serial:            tk.Serial,
		Model:             granted.model,
		Fence:             tk.Fence,
		Rights:            granted.rights,
		CallerFP:          callerFP,
		Broker:            brokerURL,
		Path:              string(closeReport.Path),
		TerminalCause:     string(closeReport.Cause),
		Detail:            chosen.detail,
		CloseReport:       &resReport,
		OwnerAttribution:  resOwnerAttr,
		CallerAttribution: resCallerAttr,
		StartedAt:         granted.startedAt.Format(time.RFC3339),
		EndedAt:           endedAt.Format(time.RFC3339),
		ExpiresAt:         granted.expiresWall.Format(time.RFC3339),
	}
	if cleanupErr != nil {
		res.CleanupError = cleanupErr.Error()
		return res, cleanupErr
	}
	return res, nil
}

func leaseCodecFor(platform string, caps tunnel.Capabilities) string {
	if !caps.AllowScreen {
		return ""
	}
	if platform == tunnel.PlatformIOS {
		return "mjpeg"
	}
	return "h264"
}

//go:noinline
func appendSessionAudit(cfg WorkerConfig, event, hostID, approver, executor, callerFP, slot, platform, deviceKind, codec, wda, leaseID string, fence uint64, profile string, rights []string, audience, detail string) error {
	return store.AppendAudit(cfg.StateDir, store.AuditEntry{
		Event:                   event,
		HostID:                  hostID,
		Approver:                approver,
		CallerLabel:             tunnel.UnverifiedRemoteCallerLabel,
		RequestKeyFingerprint:   callerFP,
		Executor:                executor,
		TrustMode:               "shared_uid",
		Audience:                audience,
		Slot:                    slot,
		Platform:                platform,
		DeviceKind:              deviceKind,
		Codec:                   codec,
		WDA:                     wda,
		LeaseID:                 leaseID,
		Fence:                   fence,
		Profile:                 profile,
		EffectiveRights:         rights,
		DeviceActionAttribution: "none",
		Detail:                  detail,
	}, cfg.now)
}

//go:noinline
func rollbackReservedSlot(cfg WorkerConfig, serial string, resSlot reservedGrant, callerFP, executor, hostID, approver, event string, profile tunnel.Profile, reason string) error {
	relErr := releaseLendSlotInPoolWithRetry(cfg.StateDir, serial, resSlot.leaseID, resSlot.fence, cfg.poolLockTimeout())
	if resSlot.ctlSrv != nil {
		_ = resSlot.ctlSrv.Close()
	}
	_ = appendSessionAudit(cfg, event, hostID, approver, executor, callerFP, RedactedDeviceID(resSlot.platform, serial), resSlot.platform, resSlot.deviceKind, leaseCodecFor(resSlot.platform, resSlot.caps), string(resSlot.wdaEligibility), resSlot.leaseID, resSlot.fence, string(profile), nil, "", reason)
	return relErr
}

func closedDetailForCause(c tunnel.CloseCause) string {
	switch c {
	case tunnel.CauseLivenessLost:
		return "liveness watchdog timed out"
	case tunnel.CauseBrokerClosed:
		return "relay broker closed connection"
	case tunnel.CausePathNegotiationLost:
		return "path negotiation lost"
	case tunnel.CauseInterrupted:
		return "interrupted"
	case tunnel.CauseExpired:
		return "lease deadline reached"
	case tunnel.CauseOwnerRevoked:
		return "owner revoked"
	case tunnel.CauseCallerReleased:
		return "caller released"
	default:
		return "transport error"
	}
}

// IsRIDLocked reports whether err indicates that another local worker already
// holds the per-invitation deduplication lock for this rid.
func IsRIDLocked(err error) bool {
	if err == nil {
		return false
	}
	ae := envelope.As(err)
	if ae.Code != envelope.CodeResourceLocked {
		return false
	}
	m, ok := ae.Details.(map[string]any)
	if !ok {
		return false
	}
	v, ok := m["rid_locked"].(bool)
	return ok && v
}

func acquireRIDDedupLock(ctx context.Context, stateDir, rid string, dispatchTimeout time.Duration) (func(), error) {
	dir := LendDir(stateDir)
	dispatch, err := lock.AcquireNamed(ctx, dir, DispatchLockFilename, dispatchTimeout)
	if err != nil {
		return nil, err
	}
	ridFile := RIDLockFilename(rid)
	ridHandle, err := lock.TryAcquireNamed(dir, ridFile, fmt.Sprintf("lend invitation %s is already being handled by another worker", rid))
	_ = dispatch.Release()
	if err != nil {
		ae := envelope.As(err)
		if ae.Code == envelope.CodeResourceLocked {
			return nil, ae.WithDetails(map[string]any{"rid": rid, "rid_locked": true})
		}
		return nil, err
	}
	var releaseOnce sync.Once
	return func() {
		releaseOnce.Do(func() {
			d, derr := lock.AcquireNamed(context.Background(), dir, DispatchLockFilename, dispatchTimeout)
			if derr == nil {
				// Only unlink while holding dispatch.lock so no concurrent
				// entrant can lock an unlinked inode (S2-6).
				_ = os.Remove(filepath.Join(dir, ridFile))
				_ = ridHandle.Release()
				_ = d.Release()
				return
			}
			// Reacquiring dispatch.lock failed: release ridHandle WITHOUT
			// unlinking so the inode stays stable for any concurrent entrant.
			_ = ridHandle.Release()
		})
	}, nil
}

func dialLendHostWithRateLimitBackoff(
	ctx context.Context,
	inv Invitation,
	cfg WorkerConfig,
	offerDL *tunnel.DualDeadline,
) (*websocket.Conn, error) {
	maxRetries, initial, maxBackoff := cfg.rateLimitBackoffPolicy()
	backoff := initial
	for attempt := 0; ; attempt++ {
		if offerDL != nil && offerDL.IsExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		ws, err := DialLendHost(ctx, inv, cfg.ConfiguredBrokers, cfg.now(), cfg.HTTPClient)
		if err == nil {
			return ws, nil
		}
		if offerDL != nil && offerDL.IsExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		ae := envelope.As(err)
		if ae.Code != envelope.CodeBrokerRateLimited || attempt >= maxRetries {
			return nil, err
		}
		wait := jitteredBackoff(backoff)
		if m, ok := ae.Details.(map[string]any); ok {
			if ms, ok := m["retry_after_ms"].(int64); ok && ms > 0 {
				ra := time.Duration(ms) * time.Millisecond
				if ra > maxBackoff {
					ra = maxBackoff
				}
				if ra > wait {
					wait = ra
				}
			}
		}
		if wait > maxBackoff {
			wait = maxBackoff
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			if offerDL != nil && offerDL.IsExpired() {
				return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
			}
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func watchDualDeadline(ctx context.Context, dl *tunnel.DualDeadline, onExpired func()) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if dl.IsExpired() {
			onExpired()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// FilterAndAnnotateDevices annotates discovered host devices (all four kinds)
// with live pool lease / cleanup_pending / revocation-pending / virtual-device
// mutex busy status without creating any state directory or lock file. When
// pool state cannot be read (e.g. LOCK_SH timeout or corrupt lease store), it
// fails closed by marking every returned device busy so no device appears ready.
func FilterAndAnnotateDevices(ctx context.Context, stateDir string, devices []DeviceOption, now time.Time, pidAlive func(int) bool) []DeviceOption {
	out, err := FilterAndAnnotateDevicesForFilter(ctx, stateDir, devices, PlatformFilterAll, KindFilterAny, now, pidAlive)
	if err != nil {
		return markDevicesPoolUnavailable(devices, PlatformFilterAll, KindFilterAny)
	}
	return out
}

func markDevicesPoolUnavailable(devices []DeviceOption, platFilter PlatformFilter, kindFilter KindFilter) []DeviceOption {
	out := make([]DeviceOption, 0, len(devices))
	for _, d := range devices {
		if d.Serial == "" {
			continue
		}
		d.Platform = d.EffectivePlatform()
		d.DeviceKind = d.EffectiveDeviceKind()
		if !tunnel.ValidPlatformDeviceKind(d.Platform, d.DeviceKind) {
			continue
		}
		if !platFilter.Matches(d.Platform) || !kindFilter.Matches(d.DeviceKind) {
			continue
		}
		if d.TransportID == 0 {
			d.TransportID = d.EffectiveTransportID()
		}
		d.Busy = true
		d.BusyReason = "pool_state_unavailable"
		out = append(out, d)
	}
	return out
}

// FilterAndAnnotateDevicesForFilter filters discovered host devices against the
// Caller's (platFilter, kindFilter) and annotates every matching device under
// pool.lock (LOCK_SH) using the exact same CheckVirtualDeviceMutex predicate
// enforced by reserveSlotInPool (v1.0.0 spec §§1.4, 3). It fails closed on any
// pool.lock or lease-store read error so locked/corrupt pool state never marks
// a conflicting device ready.
func FilterAndAnnotateDevicesForFilter(
	ctx context.Context,
	stateDir string,
	devices []DeviceOption,
	platFilter PlatformFilter,
	kindFilter KindFilter,
	now time.Time,
	pidAlive func(int) bool,
) ([]DeviceOption, error) {
	if platFilter == "" {
		platFilter = PlatformFilterAll
	}
	if kindFilter == "" {
		kindFilter = KindFilterAny
	}
	h, err := lock.AcquireIfExists(ctx, stateDir, lock.DefaultTimeout)
	if err != nil {
		return nil, err
	}
	defer h.Release()

	live, err := store.ReadAndReapLeases(stateDir, now, pidAlive, false)
	if err != nil {
		return nil, err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(stateDir, now, pidAlive)
	if err != nil {
		return nil, err
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(stateDir, now, pidAlive)
	if err != nil {
		return nil, err
	}
	expSet := make(map[string]store.LeaseRecord, len(expScoped))
	for _, rec := range expScoped {
		expSet[rec.Serial] = rec
	}

	out := make([]DeviceOption, 0, len(devices))
	for _, d := range devices {
		if d.Serial == "" {
			continue
		}
		d.Platform = d.EffectivePlatform()
		d.DeviceKind = d.EffectiveDeviceKind()
		if !tunnel.ValidPlatformDeviceKind(d.Platform, d.DeviceKind) {
			continue
		}
		if !platFilter.Matches(d.Platform) || !kindFilter.Matches(d.DeviceKind) {
			continue
		}
		if d.TransportID == 0 {
			d.TransportID = d.EffectiveTransportID()
		}
		if cp, parked := effCleanup[d.Serial]; parked {
			d.Busy = true
			d.BusyReason = "cleanup_pending: " + cp.Detail
		} else if rec, pending := expSet[d.Serial]; pending {
			d.Busy = true
			d.BusyReason = fmt.Sprintf("revocation pending for lease %s", rec.LeaseID)
		} else if cur, busy := live[d.Serial]; busy {
			d.Busy = true
			d.BusyReason = fmt.Sprintf("leased by %s (%s)", cur.Owner, cur.LeaseID)
		} else if blocked, _ := CheckVirtualDeviceMutex(d.Serial, d.DeviceKind, live, effCleanup, expScoped); blocked {
			d.Busy = true
			d.BusyReason = DenyReasonVirtualDeviceExclusive
		}
		out = append(out, d)
	}
	return out, nil
}

type reserveRequest struct {
	stateDir               string
	serial                 string
	expectedPlatform       string
	expectedDeviceKind     string
	expectedTransportID    uint64
	expectedDeviceSet      string
	expectedCoreDeviceID   string
	expectedWDAEligibility hostcap.WDAEligibility
	reqPlatformFilter      PlatformFilter
	reqKindFilter          KindFilter
	callerFP               string
	brokerURL              string
	rights                 Rights
	requireScreen          bool
	ttl                    time.Duration
	lockTimeout            time.Duration
	nowFn                  func() time.Time
	nowMono                func() time.Duration
	selfPID                int
	pidAlive               func(int) bool
	discover               func(context.Context) ([]DeviceOption, error)
	startControl           ControlStarter
	onRevoke               func(envelope.Code) error
	requireTransportID     bool
	transport              string
	ownerPrefix            string
	phase                  string // LendLeaseMeta.Phase; empty for consent-granted lends
}

func reserveSlotInPool(ctx context.Context, r reserveRequest) (reservedGrant, error) {
	h, err := lock.Acquire(ctx, r.stateDir, r.lockTimeout)
	if err != nil {
		return reservedGrant{}, err
	}
	poolReleased := false
	releasePoolLock := func() {
		if !poolReleased {
			poolReleased = true
			_ = h.Release()
		}
	}
	defer releasePoolLock()

	now := r.nowFn().UTC()
	live, err := store.ReadAndReapLeases(r.stateDir, now, r.pidAlive, true)
	if err != nil {
		return reservedGrant{}, err
	}
	effCleanup, err := store.ReadEffectiveCleanupPending(r.stateDir, now, r.pidAlive)
	if err != nil {
		return reservedGrant{}, err
	}
	if cp, parked := effCleanup[r.serial]; parked {
		return reservedGrant{}, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", RedactedDeviceID(cp.Platform, r.serial), cp.Detail)
	}
	expScoped, err := store.ReadExpiredLiveScopedLeases(r.stateDir, now, r.pidAlive)
	if err != nil {
		return reservedGrant{}, err
	}
	for _, rec := range expScoped {
		if rec.Serial == r.serial {
			return reservedGrant{}, envelope.New(envelope.CodeResourceLocked, "slot %s expired scoped lease %s (fence %d) has not completed revocation barrier", RedactedDeviceID(rec.Platform, r.serial), rec.LeaseID, rec.Fence)
		}
	}
	if cur, busy := live[r.serial]; busy {
		return reservedGrant{}, envelope.New(envelope.CodeHeldByOther, "slot %s is currently leased by %s (lease %s, fence %d)", RedactedDeviceID(cur.Platform, r.serial), cur.Owner, cur.LeaseID, cur.Fence)
	}
	if rawRec, hasRaw, rerr := store.ReadLeaseRaw(r.stateDir, r.serial); rerr == nil && hasRaw {
		if store.HasPendingReverseCleanup(rawRec) {
			return reservedGrant{}, envelope.New(envelope.CodeCleanupPending, "slot %s has unconfirmed reverse cleanup from lease %s", RedactedDeviceID(rawRec.Platform, r.serial), rawRec.LeaseID)
		}
	}
	// Early symmetric virtual-device mutex check BEFORE discovery or fence bump
	// (catches M1 unconditionally and M2 whenever target kind is already known).
	if blocked, _ := CheckVirtualDeviceMutex(r.serial, r.expectedDeviceKind, live, effCleanup, expScoped); blocked {
		return reservedGrant{}, VirtualMutexError()
	}

	// Re-verify the chosen device and its platform-specific transport identity
	// INSIDE pool.lock with a bounded observation BEFORE bumping the fence
	// (v0.9.0 S2-4, v1.0.0 spec §2.2).
	verifyCtx, verifyCancel := context.WithTimeout(ctx, defaultPhoneVerifyTimeout)
	freshDevices, derr := r.discover(verifyCtx)
	verifyCancel()
	if derr != nil {
		return reservedGrant{}, derr
	}
	var chosen *DeviceOption
	for i := range freshDevices {
		d := &freshDevices[i]
		if d.Serial == r.serial {
			chosen = d
			break
		}
	}
	if chosen == nil {
		hasOtherMatch := false
		for i := range freshDevices {
			d := freshDevices[i]
			if d.Serial == "" {
				continue
			}
			dp := d.EffectivePlatform()
			dk := d.EffectiveDeviceKind()
			if !tunnel.ValidPlatformDeviceKind(dp, dk) {
				continue
			}
			if (r.reqPlatformFilter == "" || r.reqPlatformFilter.Matches(dp)) &&
				(r.reqKindFilter == "" || r.reqKindFilter.Matches(dk)) {
				hasOtherMatch = true
				break
			}
		}
		if !hasOtherMatch {
			return reservedGrant{}, NoMatchingDeviceError()
		}
		return reservedGrant{}, envelope.New(envelope.CodeNotFound, "selected device is no longer attached")
	}

	plat := chosen.EffectivePlatform()
	kind := chosen.EffectiveDeviceKind()
	if !tunnel.ValidPlatformDeviceKind(plat, kind) {
		return reservedGrant{}, envelope.New(envelope.CodeCapabilityUnsupported, "selected device has unsupported platform/kind")
	}
	if r.expectedPlatform != "" && plat != r.expectedPlatform {
		return reservedGrant{}, envelope.New(envelope.CodeSlotOffline, "selected device platform changed; retry approval")
	}
	if r.expectedDeviceKind != "" && kind != r.expectedDeviceKind {
		return reservedGrant{}, envelope.New(envelope.CodeSlotOffline, "selected device kind changed; retry approval")
	}
	if r.reqPlatformFilter != "" && !r.reqPlatformFilter.Matches(plat) {
		return reservedGrant{}, envelope.New(envelope.CodeInvalidInput, "selected device does not match requested platform filter")
	}
	if r.reqKindFilter != "" && !r.reqKindFilter.Matches(kind) {
		return reservedGrant{}, envelope.New(envelope.CodeInvalidInput, "selected device does not match requested kind filter")
	}

	// Full symmetric virtual-device mutex check with freshly verified kind
	// BEFORE bumping the fence (v1.0.0 spec §3).
	if blocked, _ := CheckVirtualDeviceMutex(r.serial, kind, live, effCleanup, expScoped); blocked {
		return reservedGrant{}, VirtualMutexError()
	}

	// Platform-specific identity & readiness re-verification (v1.0.0 spec §2.2).
	observedTID, err := verifyDeviceIdentity(chosen, plat, kind, deviceIdentity{
		serial:             r.serial,
		transportID:        r.expectedTransportID,
		requireTransportID: r.requireTransportID,
		deviceSet:          r.expectedDeviceSet,
		coreDeviceID:       r.expectedCoreDeviceID,
		wdaEligibility:     r.expectedWDAEligibility,
	})
	if err != nil {
		return reservedGrant{}, err
	}
	wdaEligible := plat == tunnel.PlatformAndroid || chosen.WDAEligibility == hostcap.WDAEligible
	caps, cerr := r.rights.CapabilitiesFor(plat, wdaEligible, r.requireScreen)
	if cerr != nil {
		return reservedGrant{}, cerr
	}

	leaseID, err := store.NewLeaseID()
	if err != nil {
		return reservedGrant{}, err
	}
	grantNow := r.nowFn().UTC()
	ttlSec := int(r.ttl / time.Second)
	expiresWall := time.Unix(grantNow.Unix()+int64(ttlSec), 0).UTC()
	// Anchor the wall+monotonic DualDeadline ONCE at issuance so Accept delay
	// and bridge attach count against the exact same monotonic budget (S2-1).
	leaseDL := tunnel.NewDualDeadline(leaseID, expiresWall, r.ttl, r.nowFn, r.nowMono)

	fence, err := store.BumpFence(r.stateDir, r.serial, 0, grantNow)
	if err != nil {
		return reservedGrant{}, err
	}

	// Bind the 0600 control socket BEFORE writing leases/<serial>.json so no
	// pre-Accept pool lease ever exists without a live revocation barrier.
	ctlSrv, err := r.startControl(r.stateDir, leaseID, fence, r.onRevoke)
	if err != nil {
		return reservedGrant{}, err
	}

	model := chosen.DisplayName()
	propsCopy := make(map[string]string, len(chosen.Props))
	for k, v := range chosen.Props {
		propsCopy[k] = v
	}
	pid := r.selfPID
	udid := ""
	if plat == tunnel.PlatformIOS {
		udid = r.serial
	}
	rec := store.LeaseRecord{
		LeaseID:      leaseID,
		Serial:       r.serial,
		Slot:         r.serial,
		Platform:     plat,
		Kind:         kind,
		DeviceSet:    chosen.DeviceSet,
		UDID:         udid,
		Owner:        r.ownerPrefix + r.callerFP,
		Principal:    tunnel.UnverifiedRemoteCallerLabel,
		PID:          &pid,
		Fence:        fence,
		Transport:    r.transport,
		Profile:      string(caps.Profile),
		Scoped:       true,
		Lend:         &store.LendLeaseMeta{Rights: string(r.rights), CallerFP: r.callerFP, Broker: r.brokerURL, Model: model, Phase: r.phase},
		CreatedAt:    grantNow.Format(time.RFC3339),
		TTLSec:       ttlSec,
		ExpiresEpoch: expiresWall.Unix(),
		ExpiresAt:    expiresWall.Format(time.RFC3339),
	}
	if err := store.WriteLeaseAtomic(r.stateDir, r.serial, rec); err != nil {
		// WriteLeaseAtomic may fail after atomic rename (e.g. dir fsync);
		// clean up any partially published exact (leaseID, fence) record while
		// still holding pool.lock, keeping the bumped fence.
		if cur, ok, rerr := store.ReadLeaseRaw(r.stateDir, r.serial); rerr == nil && ok && cur.LeaseID == leaseID && cur.Fence == fence {
			_ = store.DeleteLease(r.stateDir, r.serial)
		}
		// Release pool.lock BEFORE joining ctlSrv.Close() so failed
		// publication can never deadlock (S2-8); the control handler never
		// waits on this worker (its Stop runs the gate's barrier itself).
		releasePoolLock()
		_ = ctlSrv.Close()
		return reservedGrant{}, err
	}
	return reservedGrant{
		leaseID:        leaseID,
		fence:          fence,
		platform:       plat,
		deviceKind:     kind,
		caps:           caps,
		wdaEligibility: chosen.WDAEligibility,
		deviceSet:      chosen.DeviceSet,
		coreDeviceID:   chosen.CoreDeviceID,
		requiresBoot:   chosen.RequiresBoot,
		startedAt:      grantNow,
		expiresWall:    expiresWall,
		leaseDL:        leaseDL,
		ctlSrv:         ctlSrv,
		model:          model,
		transportID:    observedTID,
		deviceProps:    propsCopy,
	}, nil
}

// deviceIdentity is what a reservation or an offer activation expects the
// freshly discovered device to still be.
type deviceIdentity struct {
	serial             string
	transportID        uint64
	requireTransportID bool
	deviceSet          string
	coreDeviceID       string
	wdaEligibility     hostcap.WDAEligibility
}

// verifyDeviceIdentity re-verifies chosen's platform-specific identity and
// readiness against want (v1.0.0 spec §2.2) and returns the observed
// Android adb transport id.
func verifyDeviceIdentity(chosen *DeviceOption, plat, kind string, want deviceIdentity) (uint64, error) {
	var observedTID uint64
	switch plat {
	case tunnel.PlatformAndroid:
		if chosen.State != "device" {
			return 0, envelope.New(envelope.CodeSlotOffline, "selected device %s is %s (must be device)", want.serial, chosen.State)
		}
		observedTID = chosen.EffectiveTransportID()
		if want.requireTransportID && (want.transportID == 0 || observedTID == 0 || observedTID != want.transportID) {
			return 0, envelope.New(envelope.CodeSlotOffline, "selected device %s adb transport_id mismatch (want %d, got %d)", want.serial, want.transportID, observedTID)
		}
		if want.transportID > 0 && observedTID != want.transportID {
			return 0, envelope.New(envelope.CodeSlotOffline, "selected device %s adb transport changed or disappeared (%d -> %d); retry approval", want.serial, want.transportID, observedTID)
		}
	case tunnel.PlatformIOS:
		if kind == tunnel.DeviceKindSimulator {
			if chosen.State != "booted" && chosen.State != "device" && !(chosen.State == "shutdown" && chosen.RequiresBoot) {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS simulator is %s", chosen.State)
			}
			if chosen.DeviceSet == "" {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS simulator is missing device_set binding")
			}
			if want.deviceSet != "" && chosen.DeviceSet != want.deviceSet {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS simulator device_set changed; retry approval")
			}
		} else {
			if chosen.State != "device" {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS device is %s (must be device)", chosen.State)
			}
			if chosen.CoreDeviceID == "" {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS physical device is missing CoreDevice identifier")
			}
			if want.coreDeviceID != "" && chosen.CoreDeviceID != want.coreDeviceID {
				return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS physical device CoreDevice identifier changed; retry approval")
			}
		}
	}

	if plat == tunnel.PlatformIOS && chosen.WDAEligibility != "" && !hostcap.ValidWDAEligibility(chosen.WDAEligibility) {
		return 0, envelope.New(envelope.CodeInternal, "invalid iOS WDA eligibility from discovery")
	}
	if plat == tunnel.PlatformIOS && want.wdaEligibility != "" && chosen.WDAEligibility != want.wdaEligibility {
		return 0, envelope.New(envelope.CodeSlotOffline, "selected iOS device WDA eligibility changed; retry approval")
	}
	return observedTID, nil
}

func releaseLendSlotInPoolWithRetry(stateDir, serial, leaseID string, fence uint64, lockTimeout time.Duration) error {
	var lastErr error
	for attempt := 0; attempt < poolReleaseRetryAttempts; attempt++ {
		err := releaseLendSlotInPool(stateDir, serial, leaseID, fence, lockTimeout)
		if err == nil {
			return nil
		}
		lastErr = err
		if envelope.As(err).Code != envelope.CodeResourceLocked {
			return err
		}
		if attempt+1 < poolReleaseRetryAttempts {
			time.Sleep(poolReleaseRetryBackoff)
		}
	}
	return lastErr
}

func releaseLendSlotInPool(stateDir, serial, leaseID string, fence uint64, lockTimeout time.Duration) error {
	h, err := lock.Acquire(context.Background(), stateDir, lockTimeout)
	if err != nil {
		return err
	}
	defer h.Release()

	rec, ok, err := store.ReadLeaseRaw(stateDir, serial)
	if err != nil || !ok {
		return err
	}
	if rec.LeaseID != leaseID || rec.Fence != fence {
		return nil
	}
	if store.HasPendingReverseCleanup(rec) {
		return envelope.New(envelope.CodeCleanupPending, "slot %s lease %s (fence %d) still has unretired reverse targets", serial, leaseID, fence)
	}
	return store.DeleteLease(stateDir, serial)
}

// MarkCleanupPending parks a slot in <stateDir>/cleanup_pending/<serial>.json
// under pool.lock so neither local leases nor remote lend workers reuse the
// device until unconfirmed cleanup is cleared.
func MarkCleanupPending(stateDir, serial, platform, kind, leaseID string, fence uint64, detail string, now time.Time, lockTimeout time.Duration) error {
	return markLendCleanupPending(stateDir, serial, platform, kind, leaseID, fence, detail, now, lockTimeout)
}

// MarkWDACleanupPending parks a slot specifically for unconfirmed WDA runner
// cleanup (tagged CleanupReasonWDA + lease_id + fence) so confirmed later WDA
// orphan cleanup can retire ONLY matching WDA markers without affecting
// unrelated cleanup reasons or newer generations (S3-6).
func MarkWDACleanupPending(stateDir, serial, platform, kind, leaseID string, fence uint64, detail string, now time.Time, lockTimeout time.Duration) error {
	return markLendWDACleanupPending(stateDir, serial, platform, kind, leaseID, fence, detail, now, lockTimeout)
}

// ClearWDACleanupPending retires a matching WDA-only cleanup_pending marker
// under pool.lock after confirmed orphan cleanup (S3-6).
func ClearWDACleanupPending(stateDir, serial string, confirmedFence uint64, now time.Time, pidAlive func(int) bool, lockTimeout time.Duration) (bool, error) {
	h, err := lock.Acquire(context.Background(), stateDir, lockTimeout)
	if err != nil {
		return false, err
	}
	defer h.Release()
	return store.ClearMatchingWDACleanupPending(stateDir, serial, confirmedFence, now, pidAlive)
}

// ApplyOrphanReapResult parks every device with an unconfirmed orphan-cleanup
// failure as WDA cleanup_pending and retires matching WDA cleanup_pending
// markers for devices whose orphan cleanup succeeded with zero remaining
// failures (S3-6).
func ApplyOrphanReapResult(stateDir string, res hostcap.OrphanReapResult, now time.Time, pidAlive func(int) bool, lockTimeout time.Duration) {
	if stateDir == "" || (len(res.Failed) == 0 && len(res.Reaped) == 0) {
		return
	}
	failedSerials := make(map[string]bool, len(res.Failed))
	for _, f := range res.Failed {
		if f.Serial == "" {
			continue
		}
		failedSerials[f.Serial] = true
		_ = markLendWDACleanupPending(stateDir, f.Serial, f.Platform, f.DeviceKind, f.LeaseID, f.Fence, f.Detail, now, lockTimeout)
	}
	maxReapedFence := make(map[string]uint64, len(res.Reaped))
	seenReaped := make(map[string]bool, len(res.Reaped))
	for _, r := range res.Reaped {
		if r.Serial == "" || failedSerials[r.Serial] {
			continue
		}
		seenReaped[r.Serial] = true
		if r.Fence > maxReapedFence[r.Serial] {
			maxReapedFence[r.Serial] = r.Fence
		}
	}
	for serial := range seenReaped {
		_, _ = ClearWDACleanupPending(stateDir, serial, maxReapedFence[serial], now, pidAlive, lockTimeout)
	}
}

func markLendWDACleanupPending(stateDir, serial, platform, kind, leaseID string, fence uint64, detail string, now time.Time, lockTimeout time.Duration) error {
	tagged := detail
	if !strings.HasPrefix(tagged, store.WDACleanupDetailPrefix) {
		tagged = store.WDACleanupDetailPrefix + strings.TrimSpace(detail)
	}
	h, err := lock.Acquire(context.Background(), stateDir, lockTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	_ = store.MarkLeaseCleanupPending(stateDir, serial, leaseID, fence, tagged)
	return store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
		Slot:      serial,
		Platform:  platform,
		Kind:      kind,
		Remote:    true,
		Reason:    store.CleanupReasonWDA,
		LeaseID:   leaseID,
		Fence:     fence,
		Detail:    tagged,
		UpdatedAt: now.UTC().Format(time.RFC3339),
	})
}

func markLendCleanupPending(stateDir, serial, platform, kind, leaseID string, fence uint64, detail string, now time.Time, lockTimeout time.Duration) error {
	h, err := lock.Acquire(context.Background(), stateDir, lockTimeout)
	if err != nil {
		return err
	}
	defer h.Release()
	_ = store.MarkLeaseCleanupPending(stateDir, serial, leaseID, fence, detail)
	return store.WriteCleanupPendingWithMeta(stateDir, serial, platform, kind, true, detail, now)
}

// leaseGate is the lease's session.Gate whose predicate follows the device
// access once it is open.
type leaseGate struct {
	*session.Gate
	dev atomic.Pointer[hostcap.Device]

	// reusable is closed once the worker's device housekeeping finished
	// and before it takes pool.lock to release the slot: the second phase
	// of a control-socket revoke (verified cleanup), which every releasing
	// consumer waits for (review S2-5).
	reuseOnce sync.Once
	reusable  chan struct{}
	reuseErr  error

	// causeMu orders the Stop's cause against the transport attach: the
	// Stop's cause is recorded on the attached transport the moment the
	// Stop wins, so a Caller release that follows its acknowledgement
	// cannot take the attribution (review S2-6).
	causeMu   sync.Mutex
	stopCause tunnel.CloseCause
	host      *session.Host
}

func (lg *leaseGate) recordStopCause(c tunnel.CloseCause) {
	lg.causeMu.Lock()
	defer lg.causeMu.Unlock()
	if lg.stopCause == "" {
		lg.stopCause = c
	}
	if lg.host != nil {
		lg.host.RecordCause(lg.stopCause, tunnel.PhaseActive)
	}
}

func (lg *leaseGate) attachHost(h *session.Host) {
	lg.causeMu.Lock()
	defer lg.causeMu.Unlock()
	lg.host = h
	if lg.stopCause != "" {
		h.RecordCause(lg.stopCause, tunnel.PhaseActive)
	}
}

func newLeaseGate() *leaseGate {
	lg := &leaseGate{reusable: make(chan struct{})}
	lg.Gate = session.NewGate(func() error {
		if d := lg.dev.Load(); d != nil {
			return (*d).CheckActive()
		}
		return nil
	})
	return lg
}

// settleReuse publishes the slot's reuse state once: nil when device
// cleanup was verified, the cleanup error when the slot stays parked.
func (lg *leaseGate) settleReuse(err error) {
	lg.reuseOnce.Do(func() {
		lg.reuseErr = err
		close(lg.reusable)
	})
}

func (lg *leaseGate) awaitReusable(ctx context.Context) error {
	select {
	case <-lg.reusable:
		return lg.reuseErr
	case <-ctx.Done():
		return envelope.New(envelope.CodeResourceLocked, "lease cleanup is still running")
	}
}

type reusableControl interface {
	SetAwaitReusable(func(context.Context) error)
}

// settlingControl settles the reuse state before its control socket
// closes, so a revoke waiting on it always gets a reply: every worker path
// closes the control socket only after its last device side effect.
type settlingControl struct {
	ControlHandle
	lg *leaseGate
}

func (c settlingControl) Close() error {
	c.lg.settleReuse(nil)
	return c.ControlHandle.Close()
}

func (c settlingControl) SocketPath() string {
	if sp, ok := c.ControlHandle.(interface{ SocketPath() string }); ok {
		return sp.SocketPath()
	}
	return ""
}

// controlStarter wraps start so the control socket's revoke waits for this
// lease's verified cleanup before reporting the slot reusable.
func (lg *leaseGate) controlStarter(start ControlStarter) ControlStarter {
	if start == nil {
		return nil
	}
	return func(stateDir, leaseID string, fence uint64, onRevoke func(reason envelope.Code) error) (ControlHandle, error) {
		h, err := start(stateDir, leaseID, fence, onRevoke)
		if err != nil {
			return nil, err
		}
		if r, ok := h.(reusableControl); ok {
			r.SetAwaitReusable(lg.awaitReusable)
		}
		return settlingControl{ControlHandle: h, lg: lg}, nil
	}
}
