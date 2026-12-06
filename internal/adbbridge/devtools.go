package adbbridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
)

// DevToolsInspector inspects live DevTools sockets and process package names
// on the leased device. Tests may inject a fake inspector; production queries
// read-only /proc files directly over the host's upstream ADB connection
// without invoking any external process.
type DevToolsInspector interface {
	ListRawSockets(ctx context.Context) ([]string, error)
	PackageForPID(ctx context.Context, pid int) (string, error)
}

type adbProcInspector struct {
	dial   UpstreamDialer
	serial string
}

func (a adbProcInspector) ListRawSockets(ctx context.Context) ([]string, error) {
	out, err := a.readShell(ctx, "cat /proc/net/unix")
	if err != nil {
		return nil, err
	}
	return parseDevToolsUnixSockets(out), nil
}

func (a adbProcInspector) PackageForPID(ctx context.Context, pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	out, err := a.readShell(ctx, fmt.Sprintf("cat /proc/%d/cmdline", pid))
	if err != nil {
		return "", err
	}
	pkg := parsePackageFromCmdline(out)
	if pkg == "" {
		return "", fmt.Errorf("pid %d has empty cmdline", pid)
	}
	return pkg, nil
}

func (a adbProcInspector) readShell(ctx context.Context, cmd string) ([]byte, error) {
	conn, stopAbort, err := dialUpstreamWithCancel(ctx, a.dial, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() {
		stopAbort()
		_ = conn.Close()
	}()

	if err := selectTransport(conn, a.serial); err != nil {
		return nil, err
	}
	if err := adbproto.SendRequest(conn, "exec:"+cmd); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Fall back to plain shell: when exec: is unavailable on older adbd.
		stopAbort()
		_ = conn.Close()
		conn2, stopAbort2, err2 := dialUpstreamWithCancel(ctx, a.dial, 3*time.Second)
		if err2 != nil {
			return nil, err2
		}
		defer func() {
			stopAbort2()
			_ = conn2.Close()
		}()
		if err2 := selectTransport(conn2, a.serial); err2 != nil {
			return nil, err2
		}
		if err2 := adbproto.SendRequest(conn2, "shell:"+cmd); err2 != nil {
			return nil, err2
		}
		return io.ReadAll(io.LimitReader(conn2, 1<<20))
	}
	return io.ReadAll(io.LimitReader(conn, 1<<20))
}

// parseDevToolsUnixSockets extracts unique DevTools abstract socket names
// from `/proc/net/unix` output (e.g. "webview_devtools_remote_1234",
// "chrome_devtools_remote").
func parseDevToolsUnixSockets(raw []byte) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		last := fields[len(fields)-1]
		name := strings.TrimPrefix(last, "@")
		if name == "chrome_devtools_remote" {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
			continue
		}
		if _, ok := adbproto.ParseWebViewDevToolsPID("localabstract:" + name); ok {
			if !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// parsePackageFromCmdline extracts the Android package name from Linux
// `/proc/<pid>/cmdline` bytes (NUL-separated argv, stripping any `:process`
// suffix such as `com.example.app:sandboxed_process0`).
func parsePackageFromCmdline(raw []byte) string {
	argv0 := raw
	if idx := bytes.IndexByte(raw, 0); idx >= 0 {
		argv0 = raw[:idx]
	}
	s := strings.TrimSpace(string(argv0))
	if s == "" {
		return ""
	}
	if pkg, _, hasColon := strings.Cut(s, ":"); hasColon {
		s = pkg
	}
	return strings.TrimSpace(s)
}

func (b *HostBridge) inspector() DevToolsInspector {
	if b.cfg.DevToolsInspector != nil {
		return b.cfg.DevToolsInspector
	}
	return adbProcInspector{dial: b.cfg.DialUpstream, serial: b.cfg.Meta.Serial}
}

const defaultH5WebViewAuthTimeout = 500 * time.Millisecond

func (b *HostBridge) authorizeEnrolledWebViewPID(ctx context.Context, pid int) (bool, error) {
	if len(b.enrolledSet) == 0 {
		return false, nil
	}
	authCtx, cancel := context.WithTimeout(ctx, defaultH5WebViewAuthTimeout)
	defer cancel()
	pkg, err := b.inspector().PackageForPID(authCtx, pid)
	if err != nil {
		return false, err
	}
	return b.enrolledSet[pkg], nil
}

// AuthorizeWebViewPID verifies whether one specific WebView PID is authorized
// under this lease's policy without enumerating unrelated PIDs (spec §5.4, H10).
// Bounded so an unresponsive upstream still fails closed well within 1s (S4).
func (b *HostBridge) AuthorizeWebViewPID(ctx context.Context, pid int) (bool, error) {
	if pid <= 0 {
		return false, nil
	}
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return false, err
	}
	defer release()

	if b.policy.DenyDevTools {
		return false, nil
	}
	if b.policy.Profile == adbproto.ProfileFull {
		return true, nil
	}
	if b.policy.Profile != adbproto.ProfileH5 {
		return false, nil
	}
	if b.policy.AuthorizeWebViewPID == nil {
		return false, nil
	}
	authCtx, cancel := context.WithTimeout(opCtx, defaultH5WebViewAuthTimeout)
	defer cancel()
	return b.policy.AuthorizeWebViewPID(authCtx, pid)
}

// ListDevToolsTargets returns all live DevTools abstract sockets on the device
// that the active lease policy authorizes (spec §5.4, H10).
func (b *HostBridge) ListDevToolsTargets(ctx context.Context) ([]DevToolsTarget, error) {
	opCtx, release, err := b.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if b.policy.DenyDevTools {
		return nil, nil
	}
	insp := b.inspector()
	sockets, err := insp.ListRawSockets(opCtx)
	if err != nil {
		return nil, err
	}
	out := make([]DevToolsTarget, 0, len(sockets))
	for _, name := range sockets {
		svc := "localabstract:" + name
		if err := b.policy.AuthorizeDeviceService(opCtx, svc); err != nil {
			continue
		}
		if name == "chrome_devtools_remote" {
			out = append(out, DevToolsTarget{
				Service: svc,
				Kind:    "chrome",
			})
			continue
		}
		if pid, ok := adbproto.ParseWebViewDevToolsPID(svc); ok {
			pkg, _ := insp.PackageForPID(opCtx, pid)
			out = append(out, DevToolsTarget{
				Service: svc,
				Kind:    "webview",
				PID:     pid,
				Package: pkg,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		if out[i].PID != out[j].PID {
			return out[i].PID < out[j].PID
		}
		return out[i].Service < out[j].Service
	})
	return out, nil
}

// ResolveDevToolsTarget selects one authorized DevTools target matching appPkg,
// pid, or chrome (spec §5.4).
func ResolveDevToolsTarget(targets []DevToolsTarget, appPkg string, pid int, chrome bool) (DevToolsTarget, error) {
	if chrome {
		for _, t := range targets {
			if t.Kind == "chrome" {
				return t, nil
			}
		}
		return DevToolsTarget{}, fmt.Errorf("no authorized chrome_devtools_remote target found")
	}
	if pid > 0 {
		for _, t := range targets {
			if t.Kind == "webview" && t.PID == pid {
				return t, nil
			}
		}
		return DevToolsTarget{}, fmt.Errorf("no authorized webview target found for pid %d", pid)
	}
	var matches []DevToolsTarget
	for _, t := range targets {
		if appPkg != "" {
			if t.Kind == "webview" && t.Package == appPkg {
				matches = append(matches, t)
			}
		} else {
			matches = append(matches, t)
		}
	}
	if len(matches) == 0 {
		if appPkg != "" {
			return DevToolsTarget{}, fmt.Errorf("no authorized webview target found for package %q", appPkg)
		}
		return DevToolsTarget{}, fmt.Errorf("no authorized DevTools target found on device")
	}
	if len(matches) > 1 {
		pids := make([]string, 0, len(matches))
		for _, m := range matches {
			if m.PID > 0 {
				pids = append(pids, strconv.Itoa(m.PID))
			} else {
				pids = append(pids, m.Kind)
			}
		}
		return DevToolsTarget{}, fmt.Errorf("multiple DevTools targets match (%s); specify --pid or --app", strings.Join(pids, ", "))
	}
	return matches[0], nil
}
