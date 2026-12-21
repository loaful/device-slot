// Package hostcap is the Host-side capability driver seam (v0.9.0 spec §4,
// v1.0.0 spec §1.1, §2.1): the lend and offer workers coordinate consent,
// bootstrap, path negotiation, and teardown through these interfaces, and
// platform drivers (internal/androidhost, internal/ioshost) supply device
// discovery, revocable device access, and capability services on a committed
// tunnel.Session.
//
// hostcap imports only internal/session, internal/tunnel, and
// internal/envelope, so neither internal/lend nor anything that imports it
// (internal/p2p) reaches the ADB, screen, or iOS packages (enforced by
// internal/archtest).
package hostcap

import (
	"context"
	"net"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// WDAEligibility is the pre-Grant iOS WDA readiness classification computed
// live without contacting WDA (v1.0.0 spec §7). Empty for Android devices.
type WDAEligibility string

const (
	WDAEligible         WDAEligibility = "eligible"
	WDANotBuilt         WDAEligibility = "not_built"
	WDAUnsigned         WDAEligibility = "unsigned"
	WDADeviceLocked     WDAEligibility = "device_locked"
	WDADeveloperModeOff WDAEligibility = "developer_mode_off"
)

// ValidWDAEligibility reports whether s is in the closed pre-Grant eligibility
// enum (v1.0.0 spec §7).
func ValidWDAEligibility(s WDAEligibility) bool {
	switch s {
	case WDAEligible, WDANotBuilt, WDAUnsigned, WDADeviceLocked, WDADeveloperModeOff:
		return true
	default:
		return false
	}
}

// Closed post-Commit WDA live verification status enum (v1.0.0 spec §7).
// WDAStatusReady is never emitted before post-Commit runner verification succeeds.
const (
	WDAStatusReady        = "ready"
	WDAStatusRunnerFailed = "runner_failed"
	WDAStatusNotLoopback  = "not_loopback"
	WDAStatusUDIDMismatch = "udid_mismatch"
	WDAStatusPortInUse    = "port_in_use"
)

// ValidWDAStatus reports whether s is in the closed post-Commit verification
// status enum (v1.0.0 spec §7).
func ValidWDAStatus(s string) bool {
	switch s {
	case WDAStatusReady, WDAStatusRunnerFailed, WDAStatusNotLoopback, WDAStatusUDIDMismatch, WDAStatusPortInUse:
		return true
	default:
		return false
	}
}

// DiscoveredDevice is one platform-neutral host device reported by a
// Discoverer for the lend picker and pool.lock identity verification.
type DiscoveredDevice struct {
	Platform       string            // tunnel.PlatformAndroid | tunnel.PlatformIOS
	DeviceKind     string            // tunnel.DeviceKindPhysical | tunnel.DeviceKindEmulator | tunnel.DeviceKindSimulator
	Serial         string            // Android serial, or iOS simulator/physical UDID
	State          string            // Android: device|unauthorized|offline; iOS sim: booted|shutdown; iOS phys: device|locked|offline
	Model          string            // human model name (e.g. Pixel_9, iPhone 16 Pro)
	Product        string            // optional Android product name
	Device         string            // optional Android device codename
	OSVersion      string            // optional OS version (e.g. "iOS 27.0")
	TransportID    uint64            // Android upstream adb transport_id
	DeviceSet      string            // iOS simulator CoreSimulator device-set path
	CoreDeviceID   string            // iOS physical devicectl CoreDevice identifier
	RequiresBoot   bool              // true for shutdown iOS simulators booted on Grant
	WDAEligibility WDAEligibility    // closed §7 enum for iOS; empty for Android
	Props          map[string]string // read-only properties exposed only for info/debug
}

// Discoverer enumerates host-attached devices for one platform driver
// (v1.0.0 spec §1.1, §2.1).
type Discoverer interface {
	Discover(ctx context.Context) ([]DiscoveredDevice, error)
}

// DeviceSpec is what a driver needs to open revocable access to the device
// a signed grant names.
type DeviceSpec struct {
	Ticket      *tunnel.Ticket
	ExpiresAt   time.Time
	DeviceProps map[string]string

	// DialUpstream dials the device's upstream service endpoint (for
	// Android, the adb server's smart socket).
	DialUpstream func(ctx context.Context) (net.Conn, error)
	// ExpectedUpstreamTransportID pins the upstream device transport
	// (0 = unpinned, Android).
	ExpectedUpstreamTransportID uint64

	// iOS device identity bindings re-verified inside pool.lock (spec §2.2).
	DeviceSet      string         // iOS simulator CoreSimulator --set path
	CoreDeviceID   string         // iOS physical CoreDevice identifier
	RequiresBoot   bool           // true when a shutdown simulator must boot on Grant
	WDAEligibility WDAEligibility // pre-Grant live WDA eligibility observed under pool.lock
	// OnBootPhase optionally observes simulator boot progress phases.
	OnBootPhase func(phase string)

	// Gate, when non-nil, is the lease's Layer 2 delivery gate so drivers that
	// spawn host child processes during OpenDevice (such as iOS simulator boot)
	// can register their process-group sinks and take writer permits under the
	// same access barrier before Serve begins.
	Gate *session.Gate

	StateDir      string
	RevSocketRoot string
	Now           func() time.Time
	NowMono       func() time.Duration
	CheckDeadline func() error
}

// Device is the Host's revocable access to one leased device: the revoke
// primitive the access barrier leans on.
type Device interface {
	// CheckActive fails once the device access was revoked or expired.
	CheckActive() error
	// Revoke seals and force-closes every device stream and joins every
	// in-flight device operation before returning.
	Revoke(reason envelope.Code) error
	// Done is closed when the device access is revoked.
	Done() <-chan struct{}
	// WaitCleanup joins device housekeeping the driver deferred off the
	// access barrier; call it before CleanupPending and before the slot is
	// released.
	WaitCleanup()
	// CleanupPending reports device-side cleanup that could not be verified.
	CleanupPending() bool
	Close() error
}

// ServeSpec configures the capability service on a committed Session.
type ServeSpec struct {
	// Gate is the lease's delivery gate: the driver registers its sinks on
	// it and takes a writer permit for every device operation. The access
	// barrier runs in internal/session, never in the driver.
	Gate          *session.Gate
	RequireCommit bool
	// Ticket is the signed grant (no keys).
	Ticket *tunnel.Ticket
	// RelayScreen attaches relay screen video lanes without exposing the
	// Host's keys or the broker dialer; nil on a lease with no relay.
	RelayScreen          *tunnel.RelayScreenAttacher
	RelayScreenMaxFrames uint64
	RelayScreenMaxBytes  uint64
	StateDir             string
	Now                  func() time.Time
	// ScreenHandler, when non-nil, replaces the driver's screen service
	// (tests).
	ScreenHandler tunnel.ScreenHostHandler
	// OnCallerReleased runs when the authenticated Caller releases the lease.
	OnCallerReleased func(tunnel.TerminalNotice)
	// OnWDAStatus observes closed-enum post-Commit WDA verification status
	// ("ready" | "runner_failed" | "not_loopback" | "udid_mismatch" | "port_in_use").
	// Never called with "ready" before post-Commit verification succeeds.
	OnWDAStatus func(status string)
}

// Session is the capability service running on one committed Session. Its
// access barrier is the gate's (internal/session); Close tears down what is
// left after the barrier and waits for every driver goroutine.
type Session interface {
	Close() error
}

// OrphanReapEntry describes one device's orphan-cleanup result (e.g. crashed
// WDA runner journal) reported before slot reservation (S3-6).
type OrphanReapEntry struct {
	Serial     string
	Platform   string
	DeviceKind string
	LeaseID    string
	Fence      uint64
	Detail     string
}

// OrphanReapResult summarizes confirmed reaps and unconfirmed failures from an
// OrphanReaper pass.
type OrphanReapResult struct {
	Reaped []OrphanReapEntry
	Failed []OrphanReapEntry
}

// OrphanReaper is optionally implemented by a Driver (and delegated by Router)
// to reap crashed per-device host helpers before pool slot reservation so
// confirmed cleanup can retire matching WDA cleanup_pending markers (S3-6).
type OrphanReaper interface {
	ReapOrphans(ctx context.Context, stateDir string) OrphanReapResult
}

// Driver opens device access and serves the granted capabilities.
type Driver interface {
	OpenDevice(spec DeviceSpec) (Device, error)
	// Serve starts the capability service for dev (a Device this driver
	// opened) on the committed transport.
	Serve(dev Device, transport tunnel.LeaseLink, spec ServeSpec) (Session, error)
}

// Router dispatches OpenDevice and Serve to the registered platform Driver
// matching Ticket.Platform (v1.0.0 spec §1.1, §2.1).
type Router struct {
	Drivers map[string]Driver
}

var _ Driver = Router{}

func (r Router) driverFor(tk *tunnel.Ticket) (Driver, error) {
	if tk == nil {
		return nil, envelope.New(envelope.CodeInternal, "host driver router requires a ticket")
	}
	drv, ok := r.Drivers[tk.Platform]
	if !ok || drv == nil {
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "no host driver registered for platform %q", tk.Platform)
	}
	return drv, nil
}

// OpenDevice routes to the platform Driver matching spec.Ticket.Platform.
func (r Router) OpenDevice(spec DeviceSpec) (Device, error) {
	drv, err := r.driverFor(spec.Ticket)
	if err != nil {
		return nil, err
	}
	return drv.OpenDevice(spec)
}

// Serve routes to the platform Driver matching spec.Ticket.Platform.
func (r Router) Serve(dev Device, transport tunnel.LeaseLink, spec ServeSpec) (Session, error) {
	drv, err := r.driverFor(spec.Ticket)
	if err != nil {
		return nil, err
	}
	return drv.Serve(dev, transport, spec)
}

// ReapOrphans aggregates orphan-cleanup passes across every registered Driver
// implementing OrphanReaper.
func (r Router) ReapOrphans(ctx context.Context, stateDir string) OrphanReapResult {
	var out OrphanReapResult
	for _, drv := range r.Drivers {
		if reaper, ok := drv.(OrphanReaper); ok && reaper != nil {
			res := reaper.ReapOrphans(ctx, stateDir)
			out.Reaped = append(out.Reaped, res.Reaped...)
			out.Failed = append(out.Failed, res.Failed...)
		}
	}
	return out
}
