// Package wda implements the host-built WebDriverAgent HTTP client, W3C touch
// gesture coalescer, and MJPEG stream reader (v1.0.0 spec §§5, 6).
//
// Security invariants (AST-enforced in internal/archtest):
//   - Zero os/exec reachability and zero TCP/UDP/HTTP listeners.
//   - Every HTTP request is constructed locally from a closed template set;
//     the Caller never supplies paths, methods, headers, or session IDs.
//   - Every HTTP and MJPEG connection is registered on the lease's session.Gate
//     so Owner Stop seals and joins all WDA I/O inside the barrier with zero
//     post-barrier bytes and zero post-barrier WDA requests.
package wda

import (
	"regexp"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// DefaultSimWDAPort and DefaultSimMJPEGPort are the fixed per-host
	// loopback simulator ports (spec §2.4, §5). device-slot never binds a probe
	// port to discover free ports.
	DefaultSimWDAPort   = 8100
	DefaultSimMJPEGPort = 9100

	// PhysicalDeviceWDAPort and PhysicalDeviceMJPEGPort are the on-device ports
	// dialed over /var/run/usbmuxd for physical iOS devices.
	PhysicalDeviceWDAPort   = 8100
	PhysicalDeviceMJPEGPort = 9100

	// MaxRequestBodyBytes caps every host-built WDA JSON request body.
	MaxRequestBodyBytes = 8 * 1024
	// MaxResponseBodyBytes caps every WDA JSON response body.
	MaxResponseBodyBytes = 1 << 20 // 1 MiB
	// MaxJPEGBytes caps a single MJPEG frame (spec §6: <= 2 MiB).
	MaxJPEGBytes = 2 << 20
	// MaxTextBytes caps POST /session/{sid}/wda/keys payload (spec §5: <= 300 bytes).
	MaxTextBytes = 300
	// MaxPauseMS caps every W3C pointer pause duration (spec §5: <= 2000 ms).
	MaxPauseMS = 2000
)

// SessionIDRe is the strict WDA session ID allowlist (spec §5).
var SessionIDRe = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// ValidateSessionID rejects any session ID outside ^[A-Za-z0-9-]{8,64}$.
func ValidateSessionID(sid string) error {
	if !SessionIDRe.MatchString(sid) {
		return envelope.New(envelope.CodeInvalidInput, "invalid WDA session id")
	}
	return nil
}

// Button names the closed WDA hardware button enum (spec §5).
type Button string

const (
	ButtonHome       Button = "home"
	ButtonVolumeUp   Button = "volumeUp"
	ButtonVolumeDown Button = "volumeDown"
)

// Valid reports whether b is in the closed pressButton allowlist.
func (b Button) Valid() bool {
	switch b {
	case ButtonHome, ButtonVolumeUp, ButtonVolumeDown:
		return true
	default:
		return false
	}
}

// FailureReason is the closed post-Commit WDA verification failure enum (spec §7).
type FailureReason string

const (
	FailureRunnerFailed FailureReason = "runner_failed"
	FailureNotLoopback  FailureReason = "not_loopback"
	FailureUDIDMismatch FailureReason = "udid_mismatch"
	FailurePortInUse    FailureReason = "port_in_use"
)

// Valid reports whether r is in the closed verification failure enum.
func (r FailureReason) Valid() bool {
	switch r {
	case FailureRunnerFailed, FailureNotLoopback, FailureUDIDMismatch, FailurePortInUse:
		return true
	default:
		return false
	}
}

// WDAUnavailableDetail returns the canonical "wda_unavailable(<reason>)" tag
// carried in screen End/status records (spec §7).
func (r FailureReason) WDAUnavailableDetail() string {
	if !r.Valid() {
		return "wda_unavailable(" + string(FailureRunnerFailed) + ")"
	}
	return "wda_unavailable(" + string(r) + ")"
}

// MJPEGSettings holds the three host-controlled WDA /appium/settings keys
// applied on every carrier Commit (spec §5, §6).
type MJPEGSettings struct {
	Framerate     int `json:"mjpegServerFramerate"`
	Quality       int `json:"mjpegServerScreenshotQuality"`
	ScalingFactor int `json:"mjpegScalingFactor"`
}

// MaxFramerate is the highest rate WebDriverAgent takes (FBMjpegServer.m). It
// takes one screenshot after the other, so at this rate the device's own
// screenshots are the limit.
const MaxFramerate = 60

// PresetForPath returns the MJPEG preset for the negotiated path. A direct way
// asks for every picture the device can take. TURN shares the relay's tier, and
// so does an unknown path. WebDriverAgent does not go below quality 90 when it
// scales, so the screen session encodes a moving picture again at Quality
// where bytes are short: everywhere but on the local network.
func PresetForPath(path tunnel.PathKind) MJPEGSettings {
	switch path {
	case tunnel.PathDirectLAN:
		return MJPEGSettings{Framerate: MaxFramerate, Quality: 60, ScalingFactor: 50}
	case tunnel.PathDirectP2P:
		return MJPEGSettings{Framerate: MaxFramerate, Quality: 45, ScalingFactor: 50}
	default:
		return MJPEGSettings{Framerate: 20, Quality: 30, ScalingFactor: 33}
	}
}

// Validate checks bounds on MJPEGSettings before building a request.
func (s MJPEGSettings) Validate() error {
	if s.Framerate < 1 || s.Framerate > MaxFramerate {
		return envelope.New(envelope.CodeInvalidInput, "mjpegServerFramerate %d outside [1, %d]", s.Framerate, MaxFramerate)
	}
	if s.Quality < 1 || s.Quality > 100 {
		return envelope.New(envelope.CodeInvalidInput, "mjpegServerScreenshotQuality %d outside [1, 100]", s.Quality)
	}
	if s.ScalingFactor < 1 || s.ScalingFactor > 100 {
		return envelope.New(envelope.CodeInvalidInput, "mjpegScalingFactor %d outside [1, 100]", s.ScalingFactor)
	}
	return nil
}

// Status holds the parsed fields of GET /status (settled against WDA v16.15.3
// FBSessionCommands.m:173-229).
type Status struct {
	Ready                   bool
	State                   string
	OSName                  string
	OSVersion               string
	SimulatorVersion        string
	ProductBundleIdentifier string
	UpgradedAt              string // echoes UPGRADE_TIMESTAMP env var verbatim
	Version                 string
}

// WindowSize holds the iOS window point geometry returned by
// GET /session/{sid}/window/size.
type WindowSize struct {
	Width  int
	Height int
}

// PointerStep is one host-built W3C touch pointer action step.
type PointerStep struct {
	Kind       string // pointerMove | pointerDown | pause | pointerUp
	X          int
	Y          int
	DurationMS int
}

// VerificationError wraps a closed spec §7 verification failure reason.
type VerificationError struct {
	Reason FailureReason
	Cause  error
}

func (e *VerificationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause == nil {
		return e.Reason.WDAUnavailableDetail()
	}
	return e.Reason.WDAUnavailableDetail() + ": " + e.Cause.Error()
}

func (e *VerificationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// VerifyStatus checks GET /status for readiness and simulator identity binding.
//
// Settled fact against pinned WebDriverAgent v16.15.3 (FBSessionCommands.m:173-229):
// GET /status does NOT report the simulator UDID natively; it echoes the
// UPGRADE_TIMESTAMP environment variable verbatim at value.build.upgradedAt
// and sets value.ios.simulatorVersion on simulators. Passing a per-lease
// non-secret identity token via UPGRADE_TIMESTAMP binds fixed simulator ports
// strictly to this lease's spawned runner and rejects any stale/cross-lease
// runner with FailureUDIDMismatch.
func VerifyStatus(st Status, expectedToken string, isSimulator bool) error {
	if !st.Ready {
		return &VerificationError{Reason: FailureRunnerFailed}
	}
	if isSimulator {
		if strings.TrimSpace(st.SimulatorVersion) == "" {
			return &VerificationError{Reason: FailureUDIDMismatch}
		}
		if expectedToken == "" || st.UpgradedAt != expectedToken {
			return &VerificationError{Reason: FailureUDIDMismatch}
		}
	} else if expectedToken != "" && st.UpgradedAt != "" && st.UpgradedAt != expectedToken {
		return &VerificationError{Reason: FailureUDIDMismatch}
	}
	return nil
}
