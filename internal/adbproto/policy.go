package adbproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Profile identifies a lease's device capability scope (spec §3, §5.1).
type Profile string

const (
	ProfileFull   Profile = "full"
	ProfileH5     Profile = "h5"
	ProfileInfo   Profile = "info"
	ProfileScreen Profile = "screen"
)

// Policy is the authoritative ADB service allowlist for one lease. Both the
// caller-side adapter and the host bridge enforce it independently (defense in
// depth; the host bridge is the security authority).
type Policy struct {
	Profile Profile

	// AllowForward enables caller-side `adb forward` handling in the adapter
	// (spec §5.2). Always disabled on the host bridge's raw device service gate.
	AllowForward bool

	// AllowReverse enables typed reverse port forwarding (spec §5.3).
	AllowReverse bool

	// AllowChromeDevTools allows `localabstract:chrome_devtools_remote` on an
	// h5 profile (spec §5.1, §5.4: dedicated test profile only). On full it is
	// allowed by default unless DenyDevTools is set.
	AllowChromeDevTools bool

	// DenyDevTools refuses both DevTools services regardless of profile
	// (spec §5.5.2 / C2 for shared_uid executors).
	DenyDevTools bool

	// AuthorizeWebViewPID verifies on h5 leases that pid belongs to an enrolled
	// package (spec §5.4, H10). When nil on h5, all webview sockets fail closed.
	AuthorizeWebViewPID func(ctx context.Context, pid int) (bool, error)

	// DenyUnboundedLogcat rejects streaming `adb logcat` invocations that lack
	// a bounding flag (-d/--dump, -t, -m/--max-count, -c, -g, -S, -h/--help,
	// --version) or an on-device `timeout` wrapper. Enabled on remote leases.
	DenyUnboundedLogcat bool

	// InspectInstallRestriction enables HostBridge stream inspection on
	// package-install services to surface a clear non-retryable hint when the
	// device reports INSTALL_FAILED_USER_RESTRICTED. Enabled on remote leases.
	InspectInstallRestriction bool
}

// ValidProfile reports whether p is a recognized lease capability profile.
// Empty or unknown profiles are never valid and fail closed.
func ValidProfile(p Profile) bool {
	switch p {
	case ProfileFull, ProfileH5, ProfileInfo, ProfileScreen:
		return true
	default:
		return false
	}
}

// ScreenPolicy returns the strict no-ADB policy for screen-only lend rights
// (view / interact, v0.5.0 spec §3.3): every ADB device service, fixed prop,
// state read, forward, reverse, and DevTools service is refused fail-closed.
func ScreenPolicy() Policy {
	return Policy{
		Profile:             ProfileScreen,
		AllowForward:        false,
		AllowReverse:        false,
		AllowChromeDevTools: false,
		DenyDevTools:        true,
	}
}

// InfoPolicy returns the read-only policy for lend `info` rights (spec §6):
// fixed device state and model/SDK properties only, with no forward, no
// reverse, and DevTools denied.
func InfoPolicy() Policy {
	return Policy{
		Profile:             ProfileInfo,
		AllowForward:        false,
		AllowReverse:        false,
		AllowChromeDevTools: false,
		DenyDevTools:        true,
	}
}

// InfoPropKeys is the closed, host-owned set of read-only Android model and
// SDK properties exposed under ProfileInfo (v0.3.0 spec §6).
var InfoPropKeys = []string{
	"ro.product.model",
	"ro.product.manufacturer",
	"ro.product.brand",
	"ro.product.device",
	"ro.product.name",
	"ro.build.version.release",
	"ro.build.version.sdk",
	"ro.build.version.codename",
	"ro.build.version.incremental",
	"ro.build.version.security_patch",
	"ro.product.cpu.abi",
}

var infoPropLookup = func() map[string]string {
	m := make(map[string]string, len(InfoPropKeys))
	for _, k := range InfoPropKeys {
		m[k] = k
	}
	return m
}()

// CanonicalInfoProp checks whether service is an exact fixed-property read
// (`shell:getprop <key>` or `exec:getprop <key>`) for one of InfoPropKeys and
// returns the host-owned constant property key. No caller bytes are returned.
func CanonicalInfoProp(service string) (string, bool) {
	var rest string
	if r, ok := strings.CutPrefix(service, "shell:getprop "); ok {
		rest = r
	} else if r, ok := strings.CutPrefix(service, "exec:getprop "); ok {
		rest = r
	} else {
		return "", false
	}
	canonical, ok := infoPropLookup[rest]
	return canonical, ok
}

// FullPolicy returns the standard spec §5.1 policy for a full-device lease.
func FullPolicy() Policy {
	return Policy{
		Profile:      ProfileFull,
		AllowForward: true,
		AllowReverse: true,
	}
}

// H5Policy returns the standard spec §5.1 policy for an H5-only lease.
// WebView DevTools requires authorizeWebViewPID to confirm an enrolled package;
// Chrome DevTools requires allowChromeDedicated to be explicitly true.
func H5Policy(authorizeWebViewPID func(ctx context.Context, pid int) (bool, error), allowChromeDedicated bool) Policy {
	return Policy{
		Profile:             ProfileH5,
		AllowForward:        true,
		AllowReverse:        true,
		AllowChromeDevTools: allowChromeDedicated,
		AuthorizeWebViewPID: authorizeWebViewPID,
	}
}

// SupportedFeatures is the ordered feature set the adapter can advertise after
// intersecting with what the host/device supports (spec §5.1).
//
// Deliberately excluded:
//   - remount_shell: omitting it keeps stock `adb remount` sending `remount:`
//     which fails closed with service_not_allowed.
//   - sendrecv_v2_{brotli,lz4,zstd}: wire compression stays off (spec §7, H12).
var SupportedFeatures = []string{
	"shell_v2",
	"cmd",
	"stat_v2",
	"ls_v2",
	"fixed_push_mkdir",
	"abb",
	"abb_exec",
	"sendrecv_v2",
}

// IntersectFeatures returns the ordered intersection of SupportedFeatures with
// deviceFeatures. Unknown or unsupported device features are dropped.
func IntersectFeatures(deviceFeatures []string) []string {
	if len(deviceFeatures) == 0 {
		return nil
	}
	avail := make(map[string]bool, len(deviceFeatures))
	for _, raw := range deviceFeatures {
		f := strings.TrimSpace(raw)
		if f != "" {
			avail[f] = true
		}
	}
	out := make([]string, 0, len(SupportedFeatures))
	for _, f := range SupportedFeatures {
		if avail[f] {
			out = append(out, f)
		}
	}
	return out
}

// HostRequestKind classifies Stage 1 (pre-transport) smart-socket requests.
type HostRequestKind int

const (
	HostVersion HostRequestKind = iota + 1
	HostDevices
	HostDevicesLong
	HostTrackDevices
	HostFeatures
	HostGetState
	HostGetSerialNo
	HostWaitForAnyDevice
	HostTransportSerial // host:tport:serial:<leased> or host:tport:any (returns OKAY + 8B id)
	HostTransportLegacy // host:transport:<leased> or host:transport-any (returns bare OKAY)
	HostListForward
	HostForward
	HostKillForward
	HostKillForwardAll
)

// HostRequest is a validated Stage 1 request.
type HostRequest struct {
	Kind    HostRequestKind
	Raw     string
	Forward *ForwardCommand // populated for HostForward, HostKillForward, HostKillForwardAll
}

// ClassifyHostService validates a Stage 1 (pre-transport) smart-socket request
// against spec §5.1 and leasedSerial. Anything outside the allowlist returns
// *ServiceNotAllowedError carrying the exact raw service string.
func (p Policy) ClassifyHostService(service, leasedSerial string) (HostRequest, error) {
	return p.ClassifyHostServiceForLease(service, leasedSerial, 0)
}

// ClassifyHostServiceForLease validates a Stage 1 request against both
// leasedSerial and (when non-zero) the lease's advertised transport_id so
// `adb -t <leased-tid>` works while any other transport id is refused.
func (p Policy) ClassifyHostServiceForLease(service, leasedSerial string, leasedTransportID uint64) (HostRequest, error) {
	if service == "" || strings.ContainsRune(service, '\x00') {
		return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "empty or invalid host service"}
	}
	switch service {
	case "host:version":
		return HostRequest{Kind: HostVersion, Raw: service}, nil
	case "host:devices":
		return HostRequest{Kind: HostDevices, Raw: service}, nil
	case "host:devices-l":
		return HostRequest{Kind: HostDevicesLong, Raw: service}, nil
	case "host:track-devices":
		return HostRequest{Kind: HostTrackDevices, Raw: service}, nil
	case "host:features", "host:host-features":
		return HostRequest{Kind: HostFeatures, Raw: service}, nil
	case "host:tport:any":
		return HostRequest{Kind: HostTransportSerial, Raw: service}, nil
	case "host:transport-any":
		return HostRequest{Kind: HostTransportLegacy, Raw: service}, nil
	case "host:wait-for-any-device":
		return HostRequest{Kind: HostWaitForAnyDevice, Raw: service}, nil
	case "host:list-forward":
		return HostRequest{Kind: HostListForward, Raw: service}, nil
	}

	if serial, ok := strings.CutPrefix(service, "host:tport:serial:"); ok {
		if leasedSerial != "" && serial == leasedSerial {
			return HostRequest{Kind: HostTransportSerial, Raw: service}, nil
		}
		return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "serial is not the leased device"}
	}

	if tidStr, ok := strings.CutPrefix(service, "host:tport:id:"); ok {
		if leasedTransportID != 0 && tidStr == strconv.FormatUint(leasedTransportID, 10) {
			return HostRequest{Kind: HostTransportSerial, Raw: service}, nil
		}
		return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "transport id is not the leased device"}
	}

	if serial, ok := strings.CutPrefix(service, "host:transport:"); ok {
		if leasedSerial != "" && serial == leasedSerial {
			return HostRequest{Kind: HostTransportLegacy, Raw: service}, nil
		}
		return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "serial is not the leased device"}
	}

	if tidStr, ok := strings.CutPrefix(service, "host:transport-id:"); ok {
		if leasedTransportID != 0 && tidStr == strconv.FormatUint(leasedTransportID, 10) {
			return HostRequest{Kind: HostTransportLegacy, Raw: service}, nil
		}
		return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "transport id is not the leased device"}
	}

	if strings.HasPrefix(service, "host:forward:") || strings.HasPrefix(service, "host:killforward:") || service == "host:killforward-all" {
		if !p.AllowForward {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "forward disabled under active policy"}
		}
		cmd, err := ParseForwardCommand(service)
		if err != nil {
			return HostRequest{}, err
		}
		return HostRequest{Kind: hostKindForForward(cmd.Kind), Raw: service, Forward: &cmd}, nil
	}

	if rest, ok := strings.CutPrefix(service, "host-serial:"); ok {
		if leasedSerial == "" {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "no leased serial"}
		}
		sub, match := strings.CutPrefix(rest, leasedSerial+":")
		if !match {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "serial is not the leased device"}
		}
		return p.classifyScopedHostSubcmd(service, sub)
	}

	if rest, ok := strings.CutPrefix(service, "host-transport-id:"); ok {
		if leasedTransportID == 0 {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "no leased transport id"}
		}
		sub, match := strings.CutPrefix(rest, strconv.FormatUint(leasedTransportID, 10)+":")
		if !match {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "transport id is not the leased device"}
		}
		return p.classifyScopedHostSubcmd(service, sub)
	}

	return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "host service not in allowlist"}
}

func (p Policy) classifyScopedHostSubcmd(service, sub string) (HostRequest, error) {
	switch sub {
	case "features":
		return HostRequest{Kind: HostFeatures, Raw: service}, nil
	case "get-state":
		return HostRequest{Kind: HostGetState, Raw: service}, nil
	case "get-serialno":
		return HostRequest{Kind: HostGetSerialNo, Raw: service}, nil
	case "wait-for-any-device":
		return HostRequest{Kind: HostWaitForAnyDevice, Raw: service}, nil
	case "list-forward":
		return HostRequest{Kind: HostListForward, Raw: service}, nil
	}
	if strings.HasPrefix(sub, "forward:") || strings.HasPrefix(sub, "killforward:") || sub == "killforward-all" {
		if !p.AllowForward {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "forward disabled under active policy"}
		}
		cmd, err := ParseForwardCommand("host:" + sub)
		if err != nil {
			return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: err.Error()}
		}
		return HostRequest{Kind: hostKindForForward(cmd.Kind), Raw: service, Forward: &cmd}, nil
	}
	return HostRequest{}, &ServiceNotAllowedError{Service: service, Reason: "scoped host subcommand not allowed"}
}

func hostKindForForward(k ForwardKind) HostRequestKind {
	switch k {
	case ForwardAdd:
		return HostForward
	case ForwardRemove:
		return HostKillForward
	default:
		return HostKillForwardAll
	}
}

// AuthorizeDeviceService enforces the spec §5.1 Stage 2 device-service
// allowlist. This is a strict default-deny allowlist used by BOTH the caller
// adapter (for direct services and forward targets) and the host bridge
// (authoritatively before dialing any upstream device service).
//
// Note: `host:forward:*`, `host:killforward*`, `host:attach`, and raw
// `reverse:*` are ALWAYS refused here; the caller adapter handles local
// forwards (§5.2) and translates valid reverse commands into typed host RPCs
// (§5.3), so none of them ever pass through raw device-service opening.
func (p Policy) AuthorizeDeviceService(ctx context.Context, service string) error {
	if service == "" {
		return &ServiceNotAllowedError{Service: service, Reason: "empty device service"}
	}
	if !ValidProfile(p.Profile) {
		return &ServiceNotAllowedError{Service: service, Reason: "empty or unknown lease profile"}
	}
	if p.Profile == ProfileInfo {
		if _, ok := CanonicalInfoProp(service); ok {
			return nil
		}
		return &ServiceNotAllowedError{Service: service, Reason: "info rights allow only fixed read-only device state and model/SDK properties"}
	}
	if p.Profile == ProfileScreen {
		return &ServiceNotAllowedError{Service: service, Reason: "screen-only rights (view/interact) forbid ADB device services"}
	}

	// DevTools abstract sockets (spec §5.1, §5.4, H10, A9, C2).
	if service == "localabstract:chrome_devtools_remote" {
		if p.DenyDevTools {
			return &ServiceNotAllowedError{Service: service, Reason: "devtools refused by trust policy"}
		}
		if p.Profile == ProfileFull {
			return nil
		}
		if p.Profile == ProfileH5 && p.AllowChromeDevTools {
			return nil
		}
		return &ServiceNotAllowedError{Service: service, Reason: "chrome_devtools_remote requires full lease or dedicated h5 test profile"}
	}
	if pid, ok := ParseWebViewDevToolsPID(service); ok {
		if p.DenyDevTools {
			return &ServiceNotAllowedError{Service: service, Reason: "devtools refused by trust policy"}
		}
		if p.Profile == ProfileFull {
			return nil
		}
		if p.Profile == ProfileH5 {
			if p.AuthorizeWebViewPID == nil {
				return &ServiceNotAllowedError{Service: service, Reason: "h5 lease has no enrolled package authorizer"}
			}
			allowed, err := p.AuthorizeWebViewPID(ctx, pid)
			if err != nil || !allowed {
				return &ServiceNotAllowedError{Service: service, Reason: "webview pid does not belong to an enrolled package"}
			}
			return nil
		}
		return &ServiceNotAllowedError{Service: service, Reason: "unknown lease profile"}
	}

	// All remaining allowed device services require ProfileFull (spec §5.1).
	// Validate syntax first so even on ProfileFull malformed services fail closed.
	switch {
	case isAllowedShellService(service):
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "shell requires full profile"}
		}
		if p.DenyUnboundedLogcat && IsUnboundedLogcatService(service) {
			return &ServiceNotAllowedError{Service: service, Reason: UnboundedLogcatReason, WireHint: UnboundedLogcatReason}
		}
		return nil

	case isAllowedExecService(service):
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "exec requires full profile"}
		}
		if p.DenyUnboundedLogcat && IsUnboundedLogcatService(service) {
			return &ServiceNotAllowedError{Service: service, Reason: UnboundedLogcatReason, WireHint: UnboundedLogcatReason}
		}
		return nil

	case isAllowedABBService(service):
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "abb requires full profile"}
		}
		return nil

	case service == "sync:":
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "sync requires full profile"}
		}
		return nil

	case isAllowedDeviceTCPService(service):
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "device tcp requires full profile"}
		}
		return nil

	case isAllowedJDWPService(service):
		if p.Profile != ProfileFull {
			return &ServiceNotAllowedError{Service: service, Reason: "jdwp requires full profile"}
		}
		return nil
	}

	return &ServiceNotAllowedError{Service: service, Reason: "device service not in allowlist"}
}

// ParseWebViewDevToolsPID matches the exact A9 allowlist pattern
// `^localabstract:webview_devtools_remote_[0-9]{1,7}$` with positive PID >= 1
// and no leading zeros.
func ParseWebViewDevToolsPID(service string) (int, bool) {
	suffix, ok := strings.CutPrefix(service, "localabstract:webview_devtools_remote_")
	if !ok || len(suffix) < 1 || len(suffix) > 7 {
		return 0, false
	}
	if suffix[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(suffix)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// ValidateScrcpySCID enforces that scid is a positive 31-bit value matching
// scrcpy-server's non-negative int32 SCID range (1..0x7fffffff).
func ValidateScrcpySCID(scid uint32) error {
	if scid == 0 || scid > 0x7fffffff {
		return fmt.Errorf("invalid scrcpy scid 0x%08x: must be in 0x00000001..0x7fffffff", scid)
	}
	return nil
}

// ParseScrcpySCID parses an 8-character lowercase hex 31-bit SCID.
func ParseScrcpySCID(hexStr string) (uint32, error) {
	if len(hexStr) != 8 {
		return 0, fmt.Errorf("invalid scrcpy scid %q: must be 8 lowercase hex digits", hexStr)
	}
	for i := 0; i < len(hexStr); i++ {
		c := hexStr[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return 0, fmt.Errorf("invalid scrcpy scid %q: must be lowercase hex", hexStr)
		}
	}
	n, err := strconv.ParseUint(hexStr, 16, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid scrcpy scid %q: %w", hexStr, err)
	}
	scid := uint32(n)
	if err := ValidateScrcpySCID(scid); err != nil {
		return 0, err
	}
	return scid, nil
}

// FormatScrcpyAbstractSocket formats the exact host-internal scrcpy abstract
// socket service string (`localabstract:scrcpy_<8-hex>`). Callers are NEVER
// allowed to open this service via AuthorizeDeviceService; only HostBridge's
// typed host-internal OpenScrcpySocket uses it (v0.5.0 spec §3.1).
func FormatScrcpyAbstractSocket(scid uint32) (string, error) {
	if err := ValidateScrcpySCID(scid); err != nil {
		return "", err
	}
	return fmt.Sprintf("localabstract:scrcpy_%08x", scid), nil
}

func isAllowedShellService(s string) bool {
	if strings.ContainsRune(s, '\x00') {
		return false
	}
	if strings.HasPrefix(s, "shell:") {
		return true
	}
	if rest, ok := strings.CutPrefix(s, "shell,"); ok {
		opts, _, hasColon := strings.Cut(rest, ":")
		return hasColon && opts != ""
	}
	return false
}

func isAllowedExecService(s string) bool {
	if strings.ContainsRune(s, '\x00') {
		return false
	}
	return strings.HasPrefix(s, "exec:")
}

// isAllowedABBService validates `abb:<args>` and `abb_exec:<args>` where
// arguments are separated by NUL bytes (spec §5.1, G7, X5).
func isAllowedABBService(s string) bool {
	var payload string
	switch {
	case strings.HasPrefix(s, "abb:"):
		payload = s[len("abb:"):]
	case strings.HasPrefix(s, "abb_exec:"):
		payload = s[len("abb_exec:"):]
	default:
		return false
	}
	if payload == "" {
		return false
	}
	firstTok := payload
	if idx := strings.IndexByte(payload, 0); idx >= 0 {
		firstTok = payload[:idx]
	}
	return isValidBinderServiceName(firstTok)
}

func isValidBinderServiceName(name string) bool {
	if len(name) == 0 || len(name) > 128 || name[0] == '-' {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func isAllowedDeviceTCPService(s string) bool {
	portStr, ok := strings.CutPrefix(s, "tcp:")
	if !ok {
		return false
	}
	_, valid := parseTCPPort(portStr, 1, 65535)
	return valid
}

func isAllowedJDWPService(s string) bool {
	if s == "jdwp" {
		return true
	}
	pidStr, ok := strings.CutPrefix(s, "jdwp:")
	if !ok || len(pidStr) < 1 || len(pidStr) > 7 || pidStr[0] == '0' {
		return false
	}
	for i := 0; i < len(pidStr); i++ {
		if pidStr[i] < '0' || pidStr[i] > '9' {
			return false
		}
	}
	return true
}

func parseTCPPort(s string, minPort, maxPort uint16) (uint16, bool) {
	if len(s) == 0 || len(s) > 5 {
		return 0, false
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, false
	}
	p := uint16(n)
	if p < minPort || p > maxPort {
		return 0, false
	}
	return p, true
}

// ForwardKind distinguishes caller-local `adb forward` operations (spec §5.2).
type ForwardKind int

const (
	ForwardAdd ForwardKind = iota + 1
	ForwardRemove
	ForwardRemoveAll
)

// ForwardCommand is a parsed caller-local forward operation.
type ForwardCommand struct {
	Kind      ForwardKind
	NoRebind  bool
	LocalPort uint16 // 0 means ephemeral port requested (tcp:0) for ForwardAdd
	LocalSpec string // normalized "tcp:<port>"
	Remote    string // raw device service string (validated via AuthorizeDeviceService)
}

// ParseForwardCommand parses `host:forward:[norebind:]<local>;<remote>`,
// `host:killforward:<local>`, or `host:killforward-all`.
// Local endpoints are restricted to caller loopback `tcp:<port>` (0..65535 for
// add, 1..65535 for remove).
func ParseForwardCommand(service string) (ForwardCommand, error) {
	if service == "host:killforward-all" {
		return ForwardCommand{Kind: ForwardRemoveAll}, nil
	}
	if rest, ok := strings.CutPrefix(service, "host:killforward:"); ok {
		portStr, isTCP := strings.CutPrefix(rest, "tcp:")
		if !isTCP {
			return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "forward local endpoint must be tcp:<port>"}
		}
		port, valid := parseTCPPort(portStr, 1, 65535)
		if !valid {
			return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "invalid forward local port"}
		}
		return ForwardCommand{
			Kind:      ForwardRemove,
			LocalPort: port,
			LocalSpec: fmt.Sprintf("tcp:%d", port),
		}, nil
	}
	if rest, ok := strings.CutPrefix(service, "host:forward:"); ok {
		noRebind := false
		if trimmed, has := strings.CutPrefix(rest, "norebind:"); has {
			noRebind = true
			rest = trimmed
		}
		localSpec, remoteSpec, hasSemi := strings.Cut(rest, ";")
		if !hasSemi || localSpec == "" || remoteSpec == "" {
			return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "malformed forward spec"}
		}
		portStr, isTCP := strings.CutPrefix(localSpec, "tcp:")
		if !isTCP {
			return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "forward local endpoint must be tcp:<port>"}
		}
		port, valid := parseTCPPort(portStr, 0, 65535)
		if !valid {
			return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "invalid forward local port"}
		}
		return ForwardCommand{
			Kind:      ForwardAdd,
			NoRebind:  noRebind,
			LocalPort: port,
			LocalSpec: fmt.Sprintf("tcp:%d", port),
			Remote:    remoteSpec,
		}, nil
	}
	return ForwardCommand{}, &ServiceNotAllowedError{Service: service, Reason: "unrecognized forward command"}
}

// ReverseKind distinguishes caller-facing `adb reverse` operations (spec §5.3).
type ReverseKind int

const (
	ReverseAdd ReverseKind = iota + 1
	ReverseList
	ReverseRemove
	ReverseRemoveAll
)

// ReverseCommand is a parsed, bounds-checked reverse operation (spec §5.3).
type ReverseCommand struct {
	Kind          ReverseKind
	NoRebind      bool
	DevicePort    uint16 // 1024..65535 only
	WorkspacePort uint16 // 1..65535 on caller loopback 127.0.0.1 only
}

// ParseReverseCommand parses `reverse:forward:[norebind:]tcp:<D>;tcp:<W>`,
// `reverse:list-forward`, `reverse:killforward:tcp:<D>`, or
// `reverse:killforward-all`, enforcing spec §5.3 port and endpoint bounds.
func ParseReverseCommand(service string) (ReverseCommand, error) {
	switch service {
	case "reverse:list-forward":
		return ReverseCommand{Kind: ReverseList}, nil
	case "reverse:killforward-all":
		return ReverseCommand{Kind: ReverseRemoveAll}, nil
	}
	if rest, ok := strings.CutPrefix(service, "reverse:killforward:"); ok {
		portStr, isTCP := strings.CutPrefix(rest, "tcp:")
		if !isTCP {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse remote endpoint must be tcp:<1024-65535>"}
		}
		port, valid := parseTCPPort(portStr, MinReverseDevicePort, 65535)
		if !valid {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse device port must be 1024..65535"}
		}
		return ReverseCommand{Kind: ReverseRemove, DevicePort: port}, nil
	}
	if rest, ok := strings.CutPrefix(service, "reverse:forward:"); ok {
		noRebind := false
		if trimmed, has := strings.CutPrefix(rest, "norebind:"); has {
			noRebind = true
			rest = trimmed
		}
		devSpec, wsSpec, hasSemi := strings.Cut(rest, ";")
		if !hasSemi || devSpec == "" || wsSpec == "" {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "malformed reverse spec"}
		}
		devPortStr, devIsTCP := strings.CutPrefix(devSpec, "tcp:")
		if !devIsTCP {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse device endpoint must be tcp:<1024-65535>"}
		}
		devPort, devValid := parseTCPPort(devPortStr, MinReverseDevicePort, 65535)
		if !devValid {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse device port must be 1024..65535"}
		}
		wsPortStr, wsIsTCP := strings.CutPrefix(wsSpec, "tcp:")
		if !wsIsTCP {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse workspace endpoint must be tcp:<1-65535> on caller loopback"}
		}
		wsPort, wsValid := parseTCPPort(wsPortStr, 1, 65535)
		if !wsValid {
			return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "reverse workspace port must be 1..65535"}
		}
		return ReverseCommand{
			Kind:          ReverseAdd,
			NoRebind:      noRebind,
			DevicePort:    devPort,
			WorkspacePort: wsPort,
		}, nil
	}
	return ReverseCommand{}, &ServiceNotAllowedError{Service: service, Reason: "unrecognized reverse command"}
}
