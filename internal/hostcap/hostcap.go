// Package hostcap is the Host-side capability driver seam (v0.9.0 spec §4):
// the lend worker and share coordinate consent, bootstrap, path
// negotiation, and teardown through these interfaces, and a platform
// driver (internal/androidhost for Android physical devices) supplies the
// device access and the capability service on a committed tunnel.Session.
//
// hostcap imports only internal/session, internal/tunnel, and
// internal/envelope, so neither
// internal/lend nor anything that imports it (internal/p2p) reaches the ADB,
// screen, or iOS packages (enforced by internal/archtest).
package hostcap

import (
	"context"
	"net"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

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
	// (0 = unpinned).
	ExpectedUpstreamTransportID uint64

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
}

// Session is the capability service running on one committed Session. Its
// access barrier is the gate's (internal/session); Close tears down what is
// left after the barrier and waits for every driver goroutine.
type Session interface {
	Close() error
}

// Driver opens device access and serves the granted capabilities.
type Driver interface {
	OpenDevice(spec DeviceSpec) (Device, error)
	// Serve starts the capability service for dev (a Device this driver
	// opened) on the committed transport.
	Serve(dev Device, transport tunnel.LeaseLink, spec ServeSpec) (Session, error)
}
