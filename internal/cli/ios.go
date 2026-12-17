package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
)

func iosGroup() registry.Group {
	return registry.Group{
		Name:    "ios",
		Summary: "run remote iOS operations over a borrowed lease's ios.sock",
	}
}

var iosSocketFlags = []registry.Flag{
	{Name: "socket", Kind: registry.FlagString, Input: sanitize.Path, Help: "explicit ios.sock path (or DEVICE_SLOT_IOS_SOCKET)"},
	{Name: "dry-run", Kind: registry.FlagBool, Help: "validate arguments and target socket without I/O"},
}

func iosFlags(extra ...registry.Flag) []registry.Flag {
	return append(extra, iosSocketFlags...)
}

func iosVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:       []string{"ios", "info"},
			Summary:    "read zero-secret device info and WDA readiness over ios.sock",
			Idempotent: true,
			Flags:      iosFlags(),
			Guardrails: []string{
				"speaks strictly to ios.sock (never invokes local xcrun); returns zero raw UDIDs or host paths",
				"allowed under cap/info or cap/ios",
			},
			Examples: []string{program + " ios info"},
			Run:      runIOSInfo,
			Text:     textIOSInfo,
		},
		{
			Path:       []string{"ios", "apps"},
			Summary:    "list installed applications on the borrowed iOS target over ios.sock",
			Idempotent: true,
			Flags:      iosFlags(),
			Guardrails: []string{
				"read-only; requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios apps"},
			Run:      runIOSApps,
			Text:     textIOSApps,
		},
		{
			Path:     []string{"ios", "install"},
			Summary:  "stream a .app directory, .tar/.tar.gz, or .ipa archive to install on the borrowed iOS target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "path", Kind: sanitize.Path, Required: true, Help: "local path to a .app directory, .tar/.tar.gz, or .ipa archive"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"streams up to 2 GiB; host validates every archive entry type before os.OpenRoot extraction and cleans up on completion or revoke",
				"requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios install ./build/MyApp.app", program + " ios install ./MyApp.ipa"},
			Run:      runIOSInstall,
			Text:     textIOSAction,
		},
		{
			Path:     []string{"ios", "uninstall"},
			Summary:  "uninstall an application bundle on the borrowed iOS target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"refuses com.apple.* and WDA runner bundles; requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios uninstall com.example.app"},
			Run:      runIOSUninstall,
			Text:     textIOSAction,
		},
		{
			Path:            []string{"ios", "launch"},
			Summary:         "launch an installed iOS application with optional args, env, and --console streaming",
			Mutating:        true,
			PassThroughArgs: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(
				registry.Flag{Name: "terminate-existing", Kind: registry.FlagBool, Help: "terminate any existing running copy before launching"},
				registry.Flag{Name: "console", Kind: registry.FlagBool, Help: "stream launched app stdout/stderr until exit or interrupt"},
				registry.Flag{Name: "env", Kind: registry.FlagString, Input: sanitize.SingleLine, Help: "comma-separated KEY=VALUE child env pairs (DYLD_* denied)"},
			),
			Guardrails: []string{
				"passes args as argv list; validates KEY against ^[A-Z_][A-Z0-9_]{0,63}$ and refuses DYLD_*",
				"refuses com.apple.* and WDA runner bundles; requires cap/ios (debug rights)",
			},
			Examples: []string{
				program + " ios launch com.example.app",
				program + " ios launch --terminate-existing --console --env FOO=1 com.example.app -- --flag",
			},
			Run:  runIOSLaunch,
			Text: textIOSLaunch,
		},
		{
			Path:     []string{"ios", "terminate"},
			Summary:  "terminate a running iOS application on the borrowed target",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier (com.apple.* and WDA bundles denied)"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"on physical iOS devices resolves bundle -> pid and refuses pid <= 1, system paths, and WDA runner",
				"requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios terminate com.example.app"},
			Run:      runIOSTerminate,
			Text:     textIOSAction,
		},
		{
			Path:       []string{"ios", "logs"},
			Summary:    "stream bounded NDJSON logs for a simulator application over ios.sock",
			Idempotent: true,
			Output:     registry.OutputPassthrough,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier to filter simulator logs"},
			},
			Flags: iosFlags(
				registry.Flag{Name: "duration", Kind: registry.FlagDuration, Default: "10s", MinDur: time.Second, MaxDur: 60 * time.Second, Help: "max log stream duration (1s..60s)"},
				registry.Flag{Name: "max-bytes", Kind: registry.FlagInt, Default: "1048576", Min: 1024, Max: int(ioscap.MaxLogsBytes), Help: "max bytes to stream"},
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "write NDJSON log stream to file instead of stdout"},
			),
			Guardrails: []string{
				"simulators only (physical OS syslog returns capability_unsupported; use `ios launch --console`)",
				"host builds predicate from validated bundle ID and invokes relative `log`, never raw `simctl spawn`",
			},
			Examples: []string{program + " ios logs com.example.app --duration 5s"},
			Run:      runIOSLogs,
			Text:     textIOSAction,
		},
		{
			Path:       []string{"ios", "screenshot"},
			Summary:    "capture a PNG screenshot from the borrowed iOS target over ios.sock",
			Idempotent: true,
			Flags: iosFlags(
				registry.Flag{Name: "out", Short: "o", Kind: registry.FlagString, Input: sanitize.Path, Help: "output PNG file path (omit to return base64 PNG in JSON)"},
			),
			Guardrails: []string{
				"host captures to a per-lease temporary .png file (never `-`), streams PNG bytes, and unlinks it",
				"requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios screenshot -o screen.png"},
			Run:      runIOSScreenshot,
			Text:     textIOSScreenshot,
		},
		{
			Path:       []string{"ios", "pull"},
			Summary:    "download a file from an iOS app's data container over ios.sock",
			Idempotent: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier"},
				{Name: "remote-path", Kind: sanitize.Path, Required: true, Help: "clean relative path inside the app's data container"},
				{Name: "local-path", Kind: sanitize.Path, Required: true, Help: "local destination file path"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"confined inside the app's data container; denies com.apple.*, WDA bundles, absolute paths, and '..'",
				"requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios pull com.example.app Documents/state.json ./state.json"},
			Run:      runIOSPull,
			Text:     textIOSFileTransfer,
		},
		{
			Path:     []string{"ios", "push"},
			Summary:  "upload a local file into an iOS app's data container over ios.sock",
			Mutating: true,
			Args: []registry.Arg{
				{Name: "bundle-id", Kind: sanitize.ID, Required: true, Help: "reverse-DNS bundle identifier"},
				{Name: "local-path", Kind: sanitize.Path, Required: true, Help: "local source file path"},
				{Name: "remote-path", Kind: sanitize.Path, Required: true, Help: "clean relative path inside the app's data container"},
			},
			Flags: iosFlags(),
			Guardrails: []string{
				"confined inside the app's data container; denies com.apple.*, WDA bundles, absolute paths, and '..'",
				"requires cap/ios (debug rights)",
			},
			Examples: []string{program + " ios push com.example.app ./fixture.json Documents/fixture.json"},
			Run:      runIOSPush,
			Text:     textIOSFileTransfer,
		},
	}
}

func resolveIOSSocketPath(env *registry.Env, in registry.Input) (string, error) {
	sock := strings.TrimSpace(in.Str("socket"))
	if sock == "" {
		sock = strings.TrimSpace(env.Getenv("DEVICE_SLOT_IOS_SOCKET"))
	}
	if sock == "" {
		return "", envelope.New(
			envelope.CodeInvalidInput,
			"ios socket path is required: set DEVICE_SLOT_IOS_SOCKET (from `borrow --platform ios`) or pass --socket",
		)
	}
	if why := sanitize.Check(sanitize.Path, sock); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid ios socket path: %s", why)
	}
	if !filepath.IsAbs(sock) {
		if env.Cwd == "" {
			return "", envelope.New(envelope.CodeUsageError, "cannot resolve relative --socket %q without working directory", sock)
		}
		sock = filepath.Join(env.Cwd, sock)
	}
	return filepath.Clean(sock), nil
}

func resolveLocalCLIPath(env *registry.Env, raw string) (string, error) {
	if raw == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "path cannot be empty")
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	if env.Cwd == "" {
		return "", envelope.New(envelope.CodeUsageError, "cannot resolve relative path %q without working directory", raw)
	}
	return filepath.Clean(filepath.Join(env.Cwd, raw)), nil
}

func iosOpContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), unix.SIGINT, unix.SIGTERM)
}

func parseIOSEnvFlag(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		k, v, ok := strings.Cut(pair, "=")
		if !ok || k == "" {
			return nil, envelope.New(envelope.CodeInvalidInput, "invalid --env entry %q (expected KEY=VALUE)", sanitize.Strip(pair))
		}
		out[k] = v
	}
	if err := ioscap.ValidateEnv(out); err != nil {
		return nil, err
	}
	return out, nil
}

func runIOSInfo(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpInfo, "socket": sock, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	info, err := ioscap.NewLocalClient(sock).Info(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(info)
}

func textIOSInfo(d any) string {
	switch v := d.(type) {
	case ioscap.DeviceInfo:
		return fmt.Sprintf("platform=%s kind=%s model=%s os=%s state=%s wda=%s boot_phase=%s",
			v.Platform, v.DeviceKind, v.Model, v.OSVersion, v.State, v.WDAEligibility, v.BootPhase)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func runIOSApps(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpApps, "socket": sock, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	apps, err := ioscap.NewLocalClient(sock).Apps(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"apps": apps, "count": len(apps)})
}

func textIOSApps(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	apps, _ := m["apps"].([]ioscap.AppInfo)
	var b strings.Builder
	for _, a := range apps {
		fmt.Fprintf(&b, "%s", a.BundleID)
		if a.Name != "" {
			fmt.Fprintf(&b, "\t%s", a.Name)
		}
		if a.Version != "" {
			fmt.Fprintf(&b, "\t%s", a.Version)
		}
		if a.AppType != "" {
			fmt.Fprintf(&b, "\t[%s]", a.AppType)
		}
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func detectInstallFormat(localPath string) (format string, isDir bool, err error) {
	st, err := os.Stat(localPath)
	if err != nil {
		return "", false, envelope.New(envelope.CodeNotFound, "stat install input %s: %v", localPath, err)
	}
	low := strings.ToLower(localPath)
	if st.IsDir() {
		if !strings.HasSuffix(low, ".app") {
			return "", true, envelope.New(envelope.CodeInvalidInput, "install directory must end with .app, got %q", filepath.Base(localPath))
		}
		return ioscap.ArchiveFormatTar, true, nil
	}
	switch {
	case strings.HasSuffix(low, ".ipa"):
		return ioscap.ArchiveFormatIPA, false, nil
	case strings.HasSuffix(low, ".tar.gz") || strings.HasSuffix(low, ".tgz"):
		return ioscap.ArchiveFormatTarGz, false, nil
	case strings.HasSuffix(low, ".tar"):
		return ioscap.ArchiveFormatTar, false, nil
	default:
		return "", false, envelope.New(envelope.CodeInvalidInput, "unsupported install artifact %q (expected .app dir, .tar, .tar.gz, or .ipa)", filepath.Base(localPath))
	}
}

func runIOSInstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("path"))
	if err != nil {
		return registry.Result{}, err
	}
	format, isDir, err := detectInstallFormat(localPath)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpInstall, "socket": sock, "path": localPath, "format": format, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()

	client := ioscap.NewLocalClient(sock)
	if isDir {
		pr, pw := io.Pipe()
		packErrCh := make(chan error, 1)
		go func() {
			perr := ioscap.PackAppDirToTar(localPath, pw)
			_ = pw.CloseWithError(perr)
			packErrCh <- perr
		}()
		ierr := client.Install(ctx, format, pr)
		_ = pr.Close()
		perr := <-packErrCh
		if ierr != nil {
			return registry.Result{}, ierr
		}
		if perr != nil {
			return registry.Result{}, perr
		}
	} else {
		f, err := os.Open(localPath)
		if err != nil {
			return registry.Result{}, envelope.New(envelope.CodeNotFound, "open install archive %s: %v", localPath, err)
		}
		defer f.Close()
		if err := client.Install(ctx, format, f); err != nil {
			return registry.Result{}, err
		}
	}
	return ok(map[string]any{"op": ioscap.OpInstall, "installed": true, "format": format})
}

func runIOSUninstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpUninstall, "socket": sock, "bundle_id": bundleID, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	if err := ioscap.NewLocalClient(sock).Uninstall(ctx, bundleID); err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"op": ioscap.OpUninstall, "bundle_id": bundleID, "uninstalled": true})
}

func runIOSLaunch(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	childEnv, err := parseIOSEnvFlag(in.Str("env"))
	if err != nil {
		return registry.Result{}, err
	}
	req := ioscap.Request{
		Op:                ioscap.OpLaunch,
		BundleID:          bundleID,
		Args:              in.Tail(),
		Env:               childEnv,
		TerminateExisting: in.Bool("terminate-existing"),
		Console:           in.Bool("console"),
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{
			"op":                 ioscap.OpLaunch,
			"socket":             sock,
			"bundle_id":          bundleID,
			"args":               req.Args,
			"terminate_existing": req.TerminateExisting,
			"console":            req.Console,
			"dry_run":            true,
		})
	}
	ctx, cancel := iosOpContext()
	defer cancel()

	var consoleOut io.Writer
	if req.Console {
		consoleOut = env.Streams.Out
	}
	pid, err := ioscap.NewLocalClient(sock).Launch(ctx, req, consoleOut)
	if err != nil {
		return registry.Result{}, err
	}
	if req.Console {
		zero := 0
		return registry.Result{RawExit: &zero}, nil
	}
	return ok(map[string]any{"op": ioscap.OpLaunch, "bundle_id": bundleID, "pid": pid})
}

func textIOSLaunch(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	if pid, _ := m["pid"].(int); pid > 0 {
		return fmt.Sprintf("launched %v (pid %d)", m["bundle_id"], pid)
	}
	return fmt.Sprintf("launched %v", m["bundle_id"])
}

func runIOSTerminate(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpTerminate, "socket": sock, "bundle_id": bundleID, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	if err := ioscap.NewLocalClient(sock).Terminate(ctx, bundleID); err != nil {
		return registry.Result{}, err
	}
	return ok(map[string]any{"op": ioscap.OpTerminate, "bundle_id": bundleID, "terminated": true})
}

func runIOSLogs(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	dur := in.Duration("duration")
	maxBytes := int64(in.Int("max-bytes"))
	outFlag := in.Str("out")
	if in.Bool("dry-run") {
		return ok(map[string]any{
			"op":          ioscap.OpLogs,
			"socket":      sock,
			"bundle_id":   bundleID,
			"duration_ms": dur.Milliseconds(),
			"max_bytes":   maxBytes,
			"dry_run":     true,
		})
	}
	ctx, cancel := iosOpContext()
	defer cancel()

	dst := env.Streams.Out
	var (
		outPath string
		tmpFile *os.File
		tmpPath string
	)
	if outFlag != "" {
		var perr error
		outPath, perr = resolveLocalCLIPath(env, outFlag)
		if perr != nil {
			return registry.Result{}, perr
		}
		f, ferr := os.CreateTemp(filepath.Dir(outPath), ".device-slot-logs-*")
		if ferr != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "create temporary logs output near %s: %v", outPath, ferr)
		}
		tmpPath = f.Name()
		tmpFile = f
		dst = f
	}

	err = ioscap.NewLocalClient(sock).Logs(ctx, ioscap.Request{
		Op:         ioscap.OpLogs,
		BundleID:   bundleID,
		DurationMS: dur.Milliseconds(),
		MaxBytes:   maxBytes,
	}, dst)
	if tmpFile != nil {
		cerr := tmpFile.Close()
		if err != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, err
		}
		if cerr != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, envelope.New(envelope.CodeInternal, "close temporary logs output: %v", cerr)
		}
		if rerr := publishPrivateTempFile(tmpPath, outPath, 0o600); rerr != nil {
			_ = os.Remove(tmpPath)
			return registry.Result{}, rerr
		}
		return ok(map[string]any{"op": ioscap.OpLogs, "bundle_id": bundleID, "out": outFlag})
	}
	if err != nil {
		return registry.Result{}, err
	}
	zero := 0
	return registry.Result{RawExit: &zero}, nil
}

func runIOSScreenshot(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	outFlag := in.Str("out")
	if in.Bool("dry-run") {
		return ok(map[string]any{"op": ioscap.OpScreenshot, "socket": sock, "out": outFlag, "dry_run": true})
	}
	ctx, cancel := iosOpContext()
	defer cancel()
	pngBytes, err := ioscap.NewLocalClient(sock).Screenshot(ctx)
	if err != nil {
		return registry.Result{}, err
	}
	if outFlag != "" {
		outPath, perr := resolveLocalCLIPath(env, outFlag)
		if perr != nil {
			return registry.Result{}, perr
		}
		if err := os.WriteFile(outPath, pngBytes, 0o644); err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "write screenshot %s: %v", outPath, err)
		}
		return ok(map[string]any{
			"op":         ioscap.OpScreenshot,
			"out":        outPath,
			"bytes":      len(pngBytes),
			"media_type": "image/png",
		})
	}
	return ok(map[string]any{
		"op":         ioscap.OpScreenshot,
		"bytes":      len(pngBytes),
		"media_type": "image/png",
		"png_base64": base64.StdEncoding.EncodeToString(pngBytes),
	})
}

func textIOSScreenshot(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	if out, _ := m["out"].(string); out != "" {
		return fmt.Sprintf("wrote %v bytes to %s", m["bytes"], out)
	}
	return fmt.Sprintf("captured %v bytes (image/png)", m["bytes"])
}

func runIOSPull(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	relPath, err := ioscap.ValidateRelPath(in.Arg("remote-path"))
	if err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("local-path"))
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{
			"op":          ioscap.OpPull,
			"socket":      sock,
			"bundle_id":   bundleID,
			"remote_path": relPath,
			"local_path":  localPath,
			"dry_run":     true,
		})
	}
	tmpFile, err := os.CreateTemp(filepath.Dir(localPath), ".device-slot-pull-*")
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "create temporary pull destination near %s: %v", localPath, err)
	}
	tmpPath := tmpFile.Name()
	ctx, cancel := iosOpContext()
	defer cancel()
	n, perr := ioscap.NewLocalClient(sock).Pull(ctx, bundleID, relPath, tmpFile)
	cerr := tmpFile.Close()
	if perr != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, perr
	}
	if cerr != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, envelope.New(envelope.CodeInternal, "close temporary pull destination: %v", cerr)
	}
	if err := publishPrivateTempFile(tmpPath, localPath, 0o666); err != nil {
		_ = os.Remove(tmpPath)
		return registry.Result{}, err
	}
	return ok(map[string]any{
		"op":          ioscap.OpPull,
		"bundle_id":   bundleID,
		"remote_path": relPath,
		"local_path":  localPath,
		"bytes":       n,
	})
}

// publishPrivateTempFile atomically renames a 0600 temporary file onto destPath
// while preserving an existing destination file's permissions and respecting
// the process umask when creating a new file (without exposing payload bytes
// under a broader mode during transfer or mutating process-global umask).
func publishPrivateTempFile(tmpPath, destPath string, createMode os.FileMode) error {
	targetPerm := createMode & 0o777
	if st, err := os.Stat(destPath); err == nil {
		targetPerm = st.Mode().Perm()
	} else if os.IsNotExist(err) {
		if createMode == 0o600 {
			targetPerm = 0o600
		} else {
			if umaskPerm, ok := probeUmaskFilePerm(filepath.Dir(destPath), createMode); ok {
				targetPerm = umaskPerm
			} else {
				targetPerm = 0o600
			}
		}
	} else {
		return envelope.New(envelope.CodeInternal, "stat destination %s: %v", destPath, err)
	}
	if targetPerm != 0o600 {
		if err := os.Chmod(tmpPath, targetPerm); err != nil {
			return envelope.New(envelope.CodeInternal, "chmod destination %s: %v", destPath, err)
		}
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return envelope.New(envelope.CodeInternal, "move output into %s: %v", destPath, err)
	}
	return nil
}

// probeUmaskFilePerm creates and immediately removes an empty 0-byte file with
// createMode to read the exact kernel-applied (createMode &^ umask) permission
// without touching process-global umask.
func probeUmaskFilePerm(dir string, createMode os.FileMode) (os.FileMode, bool) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return 0, false
	}
	probePath := filepath.Join(dir, ".device-slot-mode-"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(probePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, createMode)
	if err != nil {
		return 0, false
	}
	st, serr := f.Stat()
	_ = f.Close()
	_ = os.Remove(probePath)
	if serr != nil {
		return 0, false
	}
	return st.Mode().Perm(), true
}

func runIOSPush(env *registry.Env, in registry.Input) (registry.Result, error) {
	sock, err := resolveIOSSocketPath(env, in)
	if err != nil {
		return registry.Result{}, err
	}
	bundleID := in.Arg("bundle-id")
	if err := ioscap.ValidateBundleID(bundleID); err != nil {
		return registry.Result{}, err
	}
	localPath, err := resolveLocalCLIPath(env, in.Arg("local-path"))
	if err != nil {
		return registry.Result{}, err
	}
	relPath, err := ioscap.ValidateRelPath(in.Arg("remote-path"))
	if err != nil {
		return registry.Result{}, err
	}
	st, err := os.Stat(localPath)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeNotFound, "stat local file %s: %v", localPath, err)
	}
	if !st.Mode().IsRegular() {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "push source %s must be a regular file", localPath)
	}
	if in.Bool("dry-run") {
		return ok(map[string]any{
			"op":          ioscap.OpPush,
			"socket":      sock,
			"bundle_id":   bundleID,
			"local_path":  localPath,
			"remote_path": relPath,
			"dry_run":     true,
		})
	}
	f, err := os.Open(localPath)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeNotFound, "open local file %s: %v", localPath, err)
	}
	defer f.Close()
	ctx, cancel := iosOpContext()
	defer cancel()
	n, perr := ioscap.NewLocalClient(sock).Push(ctx, bundleID, relPath, f)
	if perr != nil {
		return registry.Result{}, perr
	}
	return ok(map[string]any{
		"op":          ioscap.OpPush,
		"bundle_id":   bundleID,
		"local_path":  localPath,
		"remote_path": relPath,
		"bytes":       n,
	})
}

func textIOSAction(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	return fmt.Sprintf("ios %v ok", m["op"])
}

func textIOSFileTransfer(d any) string {
	m, ok := d.(map[string]any)
	if !ok {
		return fmt.Sprintf("%v", d)
	}
	return fmt.Sprintf("ios %v: %v bytes (%v <-> %v)", m["op"], m["bytes"], m["local_path"], m["remote_path"])
}
