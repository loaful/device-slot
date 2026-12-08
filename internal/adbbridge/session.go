// Package adbbridge implements the host-side ADB bridge, revocation barrier,
// host-owned reverse unix socket manager, and DevTools target resolver
// (spec §4, §5.1, §5.3, §5.4).
//
// Security invariants enforced here and verified by internal/archtest:
//   - Never executes any child process (os/exec is transitively unreachable).
//   - Never opens or creates any caller-supplied filesystem path.
//   - Never binds any TCP port (outbound dial to 127.0.0.1:<adbPort> and
//     host-chosen 0600 AF_UNIX reverse sockets only).
package adbbridge

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
)

// LeaseMeta describes the active lease bound to a LeaseSession.
type LeaseMeta struct {
	LeaseID          string
	Slot             string
	Serial           string
	Fence            uint64
	Profile          adbproto.Profile
	ExpiresAt        time.Time
	TransportID      uint64
	DeviceProps      map[string]string
	EnrolledPackages []string
}

// DevToolsTarget describes one inspectable Android DevTools abstract socket
// authorized for the active lease (spec §5.4).
type DevToolsTarget struct {
	Service string `json:"service"` // e.g. "localabstract:webview_devtools_remote_1234"
	Kind    string `json:"kind"`    // "webview" or "chrome"
	PID     int    `json:"pid,omitempty"`
	Package string `json:"package,omitempty"`
}

// UpstreamDialer dials the host ADB server smart-socket (outbound client only;
// defaults to 127.0.0.1:<adbPort>).
type UpstreamDialer func(ctx context.Context) (net.Conn, error)

// DeviceInfo is the read-only state and fixed model/SDK property snapshot
// answered by host-built operations under ProfileInfo (v0.3.0 spec §6).
type DeviceInfo struct {
	Serial string            `json:"serial"`
	State  string            `json:"state"`
	Props  map[string]string `json:"props,omitempty"`
}

// LeaseSession is the stream and control seam between the caller-side ADB
// adapter and the host bridge. Goal 03 connects them in-process; Goal 04
// carries this same contract over the end-to-end encrypted multiplexed tunnel.
type LeaseSession interface {
	LeaseInfo() LeaseMeta
	DeviceFeatures(ctx context.Context) ([]string, error)
	// DeviceInfo queries the leased device's state and fixed read-only
	// model/SDK properties using strictly host-built operations.
	DeviceInfo(ctx context.Context) (DeviceInfo, error)
	// OpenService opens one authorized device service stream after transport
	// selection. The host bridge re-verifies fence, deadline, and policy.
	OpenService(ctx context.Context, service string) (io.ReadWriteCloser, error)
	// OpenReverse binds a host-chosen 0600 unix socket and registers
	// `reverse:forward:norebind:tcp:<devicePort>;localfilesystem:<hostSock>`
	// on the device. Each connection accepted from adbd is passed to onAccept.
	OpenReverse(ctx context.Context, devicePort uint16, onAccept func(io.ReadWriteCloser)) error
	// CloseReverse closes the host reverse listener and its live streams,
	// removes the device mapping, and verifies removal via list-forward.
	CloseReverse(ctx context.Context, devicePort uint16) error
	// ListReverse returns the sorted device ports currently mapped on this lease.
	ListReverse(ctx context.Context) ([]uint16, error)
	// ListDevToolsTargets lists inspectable DevTools sockets authorized for this lease.
	ListDevToolsTargets(ctx context.Context) ([]DevToolsTarget, error)
	// AuthorizeWebViewPID checks whether one specific WebView PID belongs to an
	// enrolled package under this lease without enumerating unrelated PIDs.
	AuthorizeWebViewPID(ctx context.Context, pid int) (bool, error)
	// Done is closed when the lease is revoked, expired, or closed.
	Done() <-chan struct{}
	// Close ends the session and releases host resources.
	Close() error
}

// DefaultUpstreamDialer returns an outbound-only dialer to 127.0.0.1:<adbPort>.
func DefaultUpstreamDialer(adbPort string) UpstreamDialer {
	if adbPort == "" {
		adbPort = "5037"
	}
	addr := net.JoinHostPort("127.0.0.1", adbPort)
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		d.Timeout = 5 * time.Second
		return d.DialContext(ctx, "tcp", addr)
	}
}
