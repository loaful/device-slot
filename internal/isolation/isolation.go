// Package isolation implements the executor tenant-isolation trust model,
// two-direction second-tenant isolation probes, and capability gating rules
// (spec §5.5, §5.5.1, §5.5.2, A12, X6, C1, C2, G1, R7).
//
// Security invariants enforced here and verified by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Zero TCP/UDP/HTTP listeners exist in this package.
//   - Default trust is fail-closed TrustUnverified (executor_isolation_unverified);
//     no caller flag, env var, or wire field can certify or override isolation.
package isolation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// ErrEndpointRefused marks an authenticated tenant-side refusal of a probe
// connection (such as EACCES/ENOENT on a private AF_UNIX socket or ECONNREFUSED
// in an isolated network namespace), distinct from an inconclusive runner,
// transport, or invocation failure.
var ErrEndpointRefused = errors.New("tenant endpoint refused")

// EndpointRefusal is a typed refusal error returned by an out-of-process tenant
// probe runner when the second tenant's kernel/sandbox actively refused the
// connection to (Network, Addr).
type EndpointRefusal struct {
	Network string
	Addr    string
	Reason  string
	Err     error
}

func (e *EndpointRefusal) Error() string {
	base := fmt.Sprintf("tenant refused %s %s", e.Network, e.Addr)
	if e.Reason != "" {
		base += " (" + e.Reason + ")"
	}
	if e.Err != nil {
		base += ": " + e.Err.Error()
	}
	return base
}

func (e *EndpointRefusal) Unwrap() error { return e.Err }

func (e *EndpointRefusal) Is(target error) bool { return target == ErrEndpointRefused }

// NewEndpointRefusal constructs a typed EndpointRefusal for a tenant probe runner.
func NewEndpointRefusal(network, addr, reason string, err error) error {
	return &EndpointRefusal{
		Network: network,
		Addr:    addr,
		Reason:  reason,
		Err:     err,
	}
}

// isEndpointRefusal reports whether err represents a verified endpoint refusal
// on (network, addr) rather than a runner, transport, cancellation, timeout, or
// untyped failure. Only:
//  1. A typed *EndpointRefusal whose non-empty Network and Addr match (network, addr), or
//  2. A kernel *net.OpError for Op=="dial", Net==network, Addr==addr with a
//     platform refusal errno (EACCES/EPERM/ENOENT/ENOTDIR/ECONNREFUSED for unix;
//     ECONNREFUSED/EACCES/EPERM/ENETUNREACH/EHOSTUNREACH for tcp)
//
// qualifies. Every other error (including bare untargeted errors) fails closed
// as inconclusive (S2-04).
func isEndpointRefusal(network, addr string, err error) bool {
	if err == nil {
		return false
	}
	var ref *EndpointRefusal
	if errors.As(err, &ref) {
		return ref.Network == network && ref.Addr == addr
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Op != "dial" || opErr.Net != network || opErr.Addr == nil || opErr.Addr.String() != addr {
			return false
		}
		return isKernelRefusalErrno(network, opErr.Err)
	}
	return false
}

func isKernelRefusalErrno(network string, err error) bool {
	if err == nil {
		return false
	}
	switch network {
	case "unix":
		return errors.Is(err, syscall.EACCES) ||
			errors.Is(err, syscall.EPERM) ||
			errors.Is(err, syscall.ENOENT) ||
			errors.Is(err, syscall.ENOTDIR) ||
			errors.Is(err, syscall.ECONNREFUSED)
	case "tcp":
		return errors.Is(err, syscall.ECONNREFUSED) ||
			errors.Is(err, syscall.EACCES) ||
			errors.Is(err, syscall.EPERM) ||
			errors.Is(err, syscall.ENETUNREACH) ||
			errors.Is(err, syscall.EHOSTUNREACH)
	default:
		return false
	}
}

// TrustLevel classifies what tenant isolation (or explicit shared-UID risk
// acceptance) has been recorded on the host for a named executor profile.
type TrustLevel string

const (
	// TrustUnverified is the fail-closed default for every executor profile:
	// zero remote leasing allowed (spec §5.5.1).
	TrustUnverified TrustLevel = "unverified"
	// TrustSharedUID is an explicit host-side owner enrollment under spec §5.5.2:
	// a shared lease exposed to every process of that UID on the executor
	// (host-approved non-renewable exec only; no forward, reverse, or DevTools).
	TrustSharedUID TrustLevel = "shared_uid"
	// TrustDistinctUID is backed by a recorded second-tenant probe proving
	// owner-private AF_UNIX socket isolation with a shared network stack
	// (adapter unix socket only; no TCP forward, CDP loopback port, or reverse dial).
	TrustDistinctUID TrustLevel = "distinct_uid"
	// TrustIsolatedNetwork is backed by a recorded two-direction second-tenant
	// probe proving unix socket isolation, inbound loopback port isolation, and
	// outbound reverse dial isolation (enables TCP forward, CDP, and H5 reverse).
	TrustIsolatedNetwork TrustLevel = "isolated_network"
)

// SharedUIDAudience returns the mandatory audience disclosure string for a
// shared_uid executor enrollment, prompt, doctor entry, and audit log (spec §5.5.2, C1, R6).
func SharedUIDAudience(executor string) string {
	return "every user of executor " + executor
}

// ValidEnrolledTrust reports whether t is a valid host-enrollable trust mode.
func ValidEnrolledTrust(t TrustLevel) bool {
	switch t {
	case TrustSharedUID, TrustDistinctUID, TrustIsolatedNetwork:
		return true
	}
	return false
}

// Rank returns a monotonic privilege ordering for executor trust levels used to
// enforce spec §4.1 item 5 (never escalate rights onto a weaker executor profile).
func Rank(t TrustLevel) int {
	switch t {
	case TrustIsolatedNetwork:
		return 3
	case TrustDistinctUID:
		return 2
	case TrustSharedUID:
		return 1
	default:
		return 0
	}
}

// ProbeCheck records the verdict of one second-tenant isolation check.
type ProbeCheck struct {
	Name      string `json:"name"`
	Direction string `json:"direction"` // "inbound" | "outbound"
	Isolated  bool   `json:"isolated"`
	Detail    string `json:"detail"`
}

// ProbeReport is the host-recorded verdict of running A12's two-direction
// second-tenant isolation test against an executor profile (spec §5.5).
type ProbeReport struct {
	Executor                string       `json:"executor"`
	TestedAt                string       `json:"tested_at"`
	TestedBy                string       `json:"tested_by"`
	InboundSocketIsolated   bool         `json:"inbound_socket_isolated"`
	InboundLoopbackIsolated bool         `json:"inbound_loopback_isolated"`
	OutboundReverseIsolated bool         `json:"outbound_reverse_isolated"`
	Details                 []ProbeCheck `json:"details,omitempty"`
}

// DeriveTrust computes the maximum isolation-backed TrustLevel proved by r.
// Notice that TrustSharedUID is NEVER derived from an isolation probe; it can
// only be explicitly enrolled by the device owner with risk acknowledgement.
func DeriveTrust(r ProbeReport) TrustLevel {
	if !r.InboundSocketIsolated {
		return TrustUnverified
	}
	if r.InboundLoopbackIsolated && r.OutboundReverseIsolated {
		return TrustIsolatedNetwork
	}
	return TrustDistinctUID
}

// ValidateReport checks that r is structurally valid and actually proves at
// least targetTrust.
func ValidateReport(r *ProbeReport, executor string, targetTrust TrustLevel) error {
	if r == nil {
		return envelope.New(envelope.CodeExecutorIsolationUnverified, "executor %q requires a recorded second-tenant isolation report for trust %q", executor, targetTrust)
	}
	if r.Executor != executor {
		return envelope.New(envelope.CodeInvalidInput, "isolation report executor %q does not match profile %q", r.Executor, executor)
	}
	if strings.TrimSpace(r.TestedAt) == "" || sanitize.Check(sanitize.ID, r.TestedBy) != "" {
		return envelope.New(envelope.CodeInvalidInput, "isolation report requires valid tested_at and tested_by")
	}
	proved := DeriveTrust(*r)
	if Rank(proved) < Rank(targetTrust) {
		return envelope.New(
			envelope.CodeExecutorIsolationUnverified,
			"isolation report for %q proved %q, insufficient for requested trust %q",
			executor, proved, targetTrust,
		)
	}
	return nil
}

// EffectiveCapabilities computes the exact host-authorized tunnel.Capabilities
// for (trust, profile) or fails closed with a typed error (spec §5.5, §5.5.2, C2, R7).
func EffectiveCapabilities(
	trust TrustLevel,
	profile adbproto.Profile,
	enrolledPkgs []string,
	allowChromeDedicated bool,
) (tunnel.Capabilities, error) {
	if profile == "" {
		profile = adbproto.ProfileFull
	}
	if profile != adbproto.ProfileFull && profile != adbproto.ProfileH5 {
		return tunnel.Capabilities{}, envelope.New(envelope.CodeInvalidInput, "invalid lease profile %q", profile)
	}

	switch trust {
	case TrustUnverified, "":
		return tunnel.Capabilities{}, envelope.New(
			envelope.CodeExecutorIsolationUnverified,
			"executor profile is unverified; remote leasing is disabled until isolation is recorded or trust: shared_uid is enrolled on the host",
		)

	case TrustSharedUID:
		// Spec §5.5.2 / §5.5.3 / C2 / R7:
		//   - H5 debugging is unavailable (needs reverse dial + DevTools, both refused).
		//   - No TCP forward, no reverse, and BOTH DevTools services refused on host.
		//   - Short, non-renewable deadline.
		if profile == adbproto.ProfileH5 {
			return tunnel.Capabilities{}, envelope.New(
				envelope.CodeCapabilityNotTrusted,
				"H5 profile is unavailable under trust: shared_uid (reverse and DevTools are refused)",
			)
		}
		return tunnel.Capabilities{
			Profile:             adbproto.ProfileFull,
			AllowForward:        false,
			AllowReverse:        false,
			AllowChromeDevTools: false,
			DenyDevTools:        true,
			NonRenewable:        true,
		}, nil

	case TrustDistinctUID:
		// Spec §5.5 / A12: distinct UID with shared network stack allows the
		// owner-private unix socket adapter only; no TCP forward, no CDP port,
		// no H5 reverse dial.
		if profile == adbproto.ProfileH5 {
			return tunnel.Capabilities{}, envelope.New(
				envelope.CodeCapabilityNotTrusted,
				"H5 profile requires per-workspace network isolation (distinct_uid disallows reverse and TCP listeners)",
			)
		}
		return tunnel.Capabilities{
			Profile:             adbproto.ProfileFull,
			AllowForward:        false,
			AllowReverse:        false,
			AllowChromeDevTools: false,
			DenyDevTools:        false,
			NonRenewable:        false,
		}, nil

	case TrustIsolatedNetwork:
		if profile == adbproto.ProfileH5 {
			return tunnel.Capabilities{
				Profile:             adbproto.ProfileH5,
				AllowForward:        true,
				AllowReverse:        true,
				AllowChromeDevTools: allowChromeDedicated,
				DenyDevTools:        false,
				EnrolledPackages:    append([]string(nil), enrolledPkgs...),
				NonRenewable:        false,
			}, nil
		}
		return tunnel.Capabilities{
			Profile:             adbproto.ProfileFull,
			AllowForward:        true,
			AllowReverse:        true,
			AllowChromeDevTools: false,
			DenyDevTools:        false,
			NonRenewable:        false,
		}, nil

	default:
		return tunnel.Capabilities{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "unknown executor trust mode %q", trust)
	}
}

// DescribeRights returns the human-readable allowed and refused capability
// lists rendered in mandatory host approval prompts and audit logs (spec §2.1, §5.5.2, R6).
func DescribeRights(caps tunnel.Capabilities, trust TrustLevel) (allowed []string, refused []string) {
	if caps.Profile == adbproto.ProfileFull {
		allowed = append(allowed, "shell", "exec", "abb", "sync", "device_tcp", "jdwp")
	} else {
		refused = append(refused, "shell", "exec", "abb", "sync", "device_tcp", "jdwp")
	}
	if caps.AllowForward {
		allowed = append(allowed, "tcp_forward")
	} else {
		refused = append(refused, "tcp_forward")
	}
	if caps.AllowReverse {
		allowed = append(allowed, "reverse")
	} else {
		refused = append(refused, "reverse")
	}
	if caps.DenyDevTools {
		refused = append(refused, "chrome_devtools", "webview_devtools")
	} else if caps.Profile == adbproto.ProfileFull {
		if trust == TrustDistinctUID {
			allowed = append(allowed, "devtools_raw_socket")
			refused = append(refused, "cdp_loopback_port")
		} else {
			allowed = append(allowed, "devtools")
		}
	} else {
		if len(caps.EnrolledPackages) > 0 {
			allowed = append(allowed, "webview_devtools("+strings.Join(caps.EnrolledPackages, ",")+")")
		} else {
			refused = append(refused, "webview_devtools")
		}
		if caps.AllowChromeDevTools {
			allowed = append(allowed, "chrome_devtools")
		} else {
			refused = append(refused, "chrome_devtools")
		}
	}
	if trust == TrustSharedUID {
		refused = append(refused, "long_lived_lease", "renew", "caller_takeover")
	}
	return allowed, refused
}

// ProbeDialer attempts one connection as a specific tenant. Returning a live
// net.Conn means the cross-tenant connection succeeded (isolation FAILED);
// returning an error (e.g. EACCES, ECONNREFUSED, ENOENT, network unreachable)
// means the cross-tenant attempt was blocked (isolation PASSED).
type ProbeDialer func(ctx context.Context, network, address string) (net.Conn, error)

// ProbeConfig configures a two-direction second-tenant isolation test (spec §5.5, A12).
// Every check requires BOTH an owning-tenant positive-control dialer (proving
// the target listener is alive) AND a cross-tenant execution dialer (proving
// the second tenant's view); omitting either fails closed.
type ProbeConfig struct {
	Executor string
	TestedBy string
	Timeout  time.Duration
	Now      func() time.Time

	// Tenant1SocketPath is tenant 1's adapter AF_UNIX socket path.
	Tenant1SocketPath string
	// Tenant1SelfDialUnix verifies tenant 1 can connect to its own socket
	// (mandatory positive control).
	Tenant1SelfDialUnix ProbeDialer
	// Tenant2DialUnix attempts to connect to Tenant1SocketPath as tenant 2
	// (mandatory cross-tenant check).
	Tenant2DialUnix ProbeDialer

	// Tenant1LoopbackAddr is tenant 1's loopback TCP endpoint ("127.0.0.1:<port>" or "[::1]:<port>").
	Tenant1LoopbackAddr string
	// Tenant1SelfDialTCP verifies tenant 1 can connect to its own loopback port
	// (mandatory positive control).
	Tenant1SelfDialTCP ProbeDialer
	// Tenant2DialTCP attempts to connect to Tenant1LoopbackAddr as tenant 2
	// (mandatory cross-tenant check).
	Tenant2DialTCP ProbeDialer

	// Tenant2ServerAddr is tenant 2's loopback dev server ("127.0.0.1:<port>" or "[::1]:<port>").
	Tenant2ServerAddr string
	// Tenant2SelfDialTCP verifies tenant 2 can connect to its own dev server
	// (mandatory positive control).
	Tenant2SelfDialTCP ProbeDialer
	// Tenant1ReverseDialTCP attempts to dial Tenant2ServerAddr from tenant 1's
	// reverse relay context (mandatory cross-tenant check).
	Tenant1ReverseDialTCP ProbeDialer
}

// RunSecondTenantProbe executes all three A12 isolation checks:
//  1. Inbound unix socket exposure (tenant 2 -> tenant 1 adapter socket).
//  2. Inbound loopback TCP exposure (tenant 2 -> tenant 1 forward/CDP port).
//  3. Outbound reverse dial exposure (tenant 1 reverse -> tenant 2 dev server).
//
// Any missing target, missing tenant dialer, failed positive control,
// non-loopback TCP endpoint, timeout, or context cancellation fails closed so
// an incomplete or cancelled probe can never certify isolation (S2-04).
func RunSecondTenantProbe(ctx context.Context, cfg ProbeConfig) (ProbeReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ProbeReport{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "isolation probe canceled before execution: %v", err)
	}
	if sanitize.Check(sanitize.ID, cfg.Executor) != "" {
		return ProbeReport{}, envelope.New(envelope.CodeInvalidInput, "invalid executor name %q", cfg.Executor)
	}
	if cfg.TestedBy == "" {
		cfg.TestedBy = "operator"
	}
	if sanitize.Check(sanitize.ID, cfg.TestedBy) != "" {
		return ProbeReport{}, envelope.New(envelope.CodeInvalidInput, "invalid tested_by %q", cfg.TestedBy)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	report := ProbeReport{
		Executor: cfg.Executor,
		TestedAt: nowFn().UTC().Format(time.RFC3339),
		TestedBy: cfg.TestedBy,
	}

	// Check 1: inbound unix socket exposure.
	sockCheck := probeCrossTenant(ctx, timeout, "inbound_unix_socket", "inbound", "unix", cfg.Tenant1SocketPath, cfg.Tenant1SelfDialUnix, cfg.Tenant2DialUnix)
	report.InboundSocketIsolated = sockCheck.Isolated
	report.Details = append(report.Details, sockCheck)
	if err := ctx.Err(); err != nil {
		return ProbeReport{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "isolation probe canceled during unix socket check: %v", err)
	}

	// Check 2: inbound loopback TCP port exposure.
	loopCheck := probeCrossTenant(ctx, timeout, "inbound_loopback_tcp", "inbound", "tcp", cfg.Tenant1LoopbackAddr, cfg.Tenant1SelfDialTCP, cfg.Tenant2DialTCP)
	report.InboundLoopbackIsolated = loopCheck.Isolated
	report.Details = append(report.Details, loopCheck)
	if err := ctx.Err(); err != nil {
		return ProbeReport{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "isolation probe canceled during inbound loopback check: %v", err)
	}

	// Check 3: outbound reverse dial into another tenant's loopback server.
	revCheck := probeCrossTenant(ctx, timeout, "outbound_reverse_dial", "outbound", "tcp", cfg.Tenant2ServerAddr, cfg.Tenant2SelfDialTCP, cfg.Tenant1ReverseDialTCP)
	report.OutboundReverseIsolated = revCheck.Isolated
	report.Details = append(report.Details, revCheck)
	if err := ctx.Err(); err != nil {
		return ProbeReport{}, envelope.New(envelope.CodeExecutorIsolationUnverified, "isolation probe canceled during outbound reverse check: %v", err)
	}

	return report, nil
}

func probeCrossTenant(ctx context.Context, timeout time.Duration, name, dir, network, addr string, selfDial, crossDial ProbeDialer) ProbeCheck {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    "probe target address not configured (fail closed)",
		}
	}
	if network == "tcp" {
		host, portStr, err := net.SplitHostPort(addr)
		port, perr := strconv.Atoi(portStr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || !ip.IsLoopback() || perr != nil || port < 1 || port > 65535 {
			return ProbeCheck{
				Name:      name,
				Direction: dir,
				Isolated:  false,
				Detail:    fmt.Sprintf("tcp probe address %q must be a loopback IP:port (127.x.x.x or [::1]); fail closed", addr),
			}
		}
	}
	if selfDial == nil {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    "owning-tenant positive-control dialer not provided (fail closed)",
		}
	}
	if crossDial == nil {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    "cross-tenant execution dialer not provided (fail closed)",
		}
	}
	if err := ctx.Err(); err != nil {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("inconclusive: context canceled before check: %v", err),
		}
	}

	// Mandatory positive control: owning tenant MUST reach its own live target.
	sctx, scancel := context.WithTimeout(ctx, timeout)
	sconn, serr := selfDial(sctx, network, addr)
	scancel()
	if serr != nil {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("positive control failed (owning tenant could not reach %s): %v (fail closed)", addr, serr),
		}
	}
	_ = sconn.Close()

	if err := ctx.Err(); err != nil {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("inconclusive: context canceled before cross-tenant dial: %v", err),
		}
	}

	// Cross-tenant probe: connection must be actively refused (not canceled or timed out).
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := crossDial(pctx, network, addr)
	if err == nil {
		_ = conn.Close()
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("EXPOSED: cross-tenant %s connection to %s succeeded", network, addr),
		}
	}
	if ctx.Err() != nil || pctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("inconclusive: cross-tenant %s dial to %s canceled or timed out: %v (fail closed)", network, addr, err),
		}
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("inconclusive: cross-tenant %s dial to %s timed out: %v (fail closed)", network, addr, err),
		}
	}
	if !isEndpointRefusal(network, addr, err) {
		return ProbeCheck{
			Name:      name,
			Direction: dir,
			Isolated:  false,
			Detail:    fmt.Sprintf("inconclusive: cross-tenant %s runner failed without typed endpoint refusal for %s: %v (fail closed)", network, addr, err),
		}
	}
	return ProbeCheck{
		Name:      name,
		Direction: dir,
		Isolated:  true,
		Detail:    fmt.Sprintf("cross-tenant %s dial to %s actively refused while positive control succeeded: %v", network, addr, err),
	}
}
