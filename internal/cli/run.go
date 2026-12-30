package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/upgrade"
)

// Process is everything an invocation reads from the operating system.
// Main fills it from the real process; tests construct their own hermetically.
type Process struct {
	Argv0   string
	Args    []string
	Getenv  func(string) string
	Environ func() []string
	Home    string
	Cwd     string
	Now     func() time.Time
	NowMono func() time.Duration
	Streams envelope.Streams
	// ADB, IOS, and Proc override the real OS implementations in tests when non-nil.
	ADB  adb.Client
	IOS  ios.Client
	Proc proc.Inspector
	// Executable resolves the running binary's path, and Releases is the
	// release feed; only `version --check` and `upgrade` use them. Main sets
	// both; when nil those commands fail instead of reaching the real network
	// or filesystem, so tests stay hermetic by construction.
	Executable func() (string, error)
	Releases   *upgrade.Source
	// Mac runs the macOS GUI tools (dialogs, notifications, the URL handler).
	// Main sets it on darwin only; when nil, those commands fail with
	// capability_unsupported.
	Mac MacTools
	// LendPresenter overrides the interactive TTY consent presenter in Go tests
	// only. Main never sets it, and no CLI flag, env var, or config key can
	// select a non-interactive approver in the shipped binary.
	LendPresenter lend.Presenter
	// AllowSyntheticTTY allows in-process Go tests to drive the built-in TTY
	// presenter over an in-memory io.Reader (no OS TTY fd) without termios echo
	// suppression. Main never sets it; the shipped binary always requires real
	// termios ECHO suppression before prompting for an invitation link.
	AllowSyntheticTTY bool
	// DirectProvider optionally overrides the direct ICE/QUIC provider in Go
	// tests (e.g. injecting a loopback or fault-injected transport.Net). When
	// nil, internal/cli wires p2p.NewProvider() at the composition root.
	DirectProvider lend.DirectProvider
	// RelayAfter optionally overrides lend.DefaultRelayAfter in Go tests
	// (negative: never). Main never sets it.
	RelayAfter time.Duration
	// UpstreamDialer optionally overrides the host upstream ADB smart-socket
	// dialer in Go tests so screen and unpark commands stay strictly hermetic.
	UpstreamDialer adbbridge.UpstreamDialer
	// LendUIUnattendedPicker optionally overrides lendui.DefaultUnattendedPickerPolicy()
	// in Go tests so pre-Grant unattended-picker tests run fast without changing
	// the shipped 75 s default (spec D5.4 / S3). Main never sets it.
	LendUIUnattendedPicker *lendui.UnattendedPickerPolicy
	// LendUILongPollMaxWait optionally overrides lendui's 5 s long-poll wait in Go tests.
	LendUILongPollMaxWait time.Duration
	// WDAFetch optionally overrides the third-party pinned WDA archive source
	// (URL/SHA-256/HTTP client) in Go tests. Completely separate from Releases.
	WDAFetch *upgrade.PinnedFetchConfig
	// SimVideoFetch does the same for idb's release with sim-video.
	SimVideoFetch *upgrade.PinnedFetchConfig
	// ScreenInitialHelloTimeout and RequiredScreenReadyTimeout optionally
	// override remote screen readiness budgets in Go tests. Main never sets them.
	ScreenInitialHelloTimeout  time.Duration
	RequiredScreenReadyTimeout time.Duration
	// ScreenAsk lowers the picture of a borrowed Android screen in
	// Go tests. Main never sets it.
	ScreenAsk tunnel.ScreenOpenRequest

	// BrokerHTTPClient optionally overrides the HTTP client `borrow claim`
	// dials the broker with, so Go tests can observe that a refused link
	// makes zero DNS lookups or dials. Main never sets it.
	BrokerHTTPClient *http.Client

	// detach, when set, marks this Execute as a detached worker's verb run
	// (set only by runDetachedWorker; spec §4.7).
	detach *detachHandoff

	// acquireConfigLock is a package-private test seam wrapping
	// lock.AcquireNamed for deterministic lock-contention tests (S3-11).
	acquireConfigLock func(context.Context, string, string, time.Duration) (*lock.Handle, error)
}

type cliServices struct {
	adb                        adb.Client
	ios                        ios.Client
	proc                       proc.Inspector
	executable                 func() (string, error)
	releases                   *upgrade.Source
	mac                        MacTools
	lendPresenter              lend.Presenter
	allowSyntheticTTY          bool
	nowMono                    func() time.Duration
	directProvider             lend.DirectProvider
	relayAfter                 time.Duration
	upstreamDialer             adbbridge.UpstreamDialer
	brokerHTTPClient           *http.Client
	lendUIUnattendedPicker     *lendui.UnattendedPickerPolicy
	lendUILongPollMaxWait      time.Duration
	wdaFetch                   *upgrade.PinnedFetchConfig
	simVideoFetch              *upgrade.PinnedFetchConfig
	screenInitialHelloTimeout  time.Duration
	screenAsk                  tunnel.ScreenOpenRequest
	requiredScreenReadyTimeout time.Duration
	acquireConfigLock          func(context.Context, string, string, time.Duration) (*lock.Handle, error)
	detach                     *detachHandoff
}

//go:noinline
func servicesOf(env *registry.Env) cliServices {
	svc, _ := env.Services.(cliServices)
	return svc
}

// Main runs the real process and returns its exit status.
func Main() int {
	home, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	argv0 := registry.DefaultProgram
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	var args []string
	if len(os.Args) > 1 {
		args = os.Args[1:]
	}
	p := Process{
		Argv0:   argv0,
		Args:    args,
		Getenv:  os.Getenv,
		Environ: os.Environ,
		Home:    home,
		Cwd:     cwd,
		Now:     time.Now,
		Streams: envelope.Process(),

		Executable: os.Executable,
		Releases:   upgrade.DefaultSource(registry.DefaultProgram + "/" + version),
	}
	if runtime.GOOS == "darwin" {
		p.Mac = newExecMacTools(home, os.Getenv("TMPDIR"))
	}
	return Execute(Build(), p)
}

// StateDir resolves the state root without touching the filesystem.
func StateDir(getenv func(string) string, home string) (string, error) {
	const key = "DEVICE_SLOT_STATE_DIR"
	if getenv != nil {
		if raw := strings.TrimSpace(getenv(key)); raw != "" {
			return expandHome(raw, home), nil
		}
	}
	if home == "" {
		return "", envelope.New(envelope.CodeUsageError, "HOME is unset and no state directory override (%s) was provided", key)
	}
	return filepath.Join(home, ".device-slot"), nil
}

func expandHome(p, home string) string {
	if p == "~" && home != "" {
		return home
	}
	if strings.HasPrefix(p, "~/") && home != "" {
		return filepath.Join(home, p[2:])
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

// HelpText is the data of a --help request.
type HelpText struct {
	Text string `json:"text"`
}

func textHelp(d any) string { return d.(HelpText).Text }

// Execute runs one invocation against reg and returns the exit status.
func Execute(reg *registry.Registry, p Process) (code int) {
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.Getenv == nil {
		p.Getenv = func(string) string { return "" }
	}
	if p.Environ == nil {
		p.Environ = func() []string { return nil }
	}
	program := reg.Program
	if program == "" {
		program = registry.DefaultProgram
	}
	if p.detach == nil && len(p.Args) > 0 && p.Args[0] == detachWorkerArg {
		return runDetachedWorker(reg, p, p.Args[1:])
	}

	format := envelope.FormatJSON
	if p.Streams.OutTTY {
		format = envelope.FormatText
	}
	meta := envelope.MetaFor("", p.Now(), true)
	meta.TraceID = traceID(p.Getenv)
	var parsedFlags []string
	defer func() {
		if r := recover(); r != nil {
			code = crashed(program, p, meta, parsedFlags, format, r)
		}
	}()
	write := func(r envelope.Response, render envelope.Renderer) int {
		r.Meta = meta
		return envelope.Write(p.Streams, format, r, render)
	}
	ensureNextAction := func(e *envelope.Error, verb *registry.Verb, group string) *envelope.Error {
		if e == nil || e.HasExplicitNextAction() {
			return e
		}
		if e.NextAction == "" || e.NextAction == registry.DefaultProgram+" --help" {
			switch {
			case verb != nil:
				e.WithNextAction(program + " " + strings.Join(verb.Path, " ") + " --help")
			case group != "":
				e.WithNextAction(program + " " + group + " --help")
			default:
				e.WithNextAction(program + " --help")
			}
			return e
		}
		if program != registry.DefaultProgram {
			if rest, ok := strings.CutPrefix(e.NextAction, registry.DefaultProgram+" "); ok {
				e.WithNextAction(program + " " + rest)
			}
		}
		return e
	}
	fail := func(err error, verb *registry.Verb, group string) int {
		return write(envelope.Response{Err: ensureNextAction(envelope.As(err), verb, group)}, nil)
	}

	inv, err := reg.Parse(p.Args)
	g := inv.Globals
	switch {
	case g.JSON:
		format = envelope.FormatJSON
	case g.Pretty:
		format = envelope.FormatText
	}
	if inv.Verb != nil && !g.JSON {
		if inv.Verb.Output == registry.OutputText || (inv.Verb.ForceText != nil && inv.Verb.ForceText(inv.RawArgs, program)) {
			format = envelope.FormatText
		}
	}
	if err != nil {
		if inv.Verb != nil {
			meta.Command = inv.Verb.ID()
		}
		return fail(err, inv.Verb, inv.Group)
	}
	if g.Version {
		if inv.Verb != nil || inv.Group != "" {
			return fail(reg.Usage(nil, "--version cannot be combined with a command; run `%s version`", program), nil, "")
		}
		inv.Verb = reg.Find("version")
	}
	if g.Help {
		text := reg.HelpRoot()
		switch {
		case inv.Verb != nil:
			meta.Command = inv.Verb.ID()
			text = inv.Verb.HelpVerb(program)
		case inv.Group != "":
			meta.Command = inv.Group
			text = reg.HelpGroup(inv.Group)
		}
		return write(envelope.Response{Data: HelpText{Text: text}}, textHelp)
	}
	verb := inv.Verb
	if verb == nil {
		// A bare invocation is a help request, never a usage error: root help
		// in text mode, the full schema in JSON mode, exit 0 either way.
		if format == envelope.FormatJSON {
			meta.Command = "help"
			return write(envelope.Response{Data: reg.SchemaAll(version)}, nil)
		}
		return write(envelope.Response{Data: HelpText{Text: reg.HelpRoot()}}, textHelp)
	}
	meta.Command = verb.ID()
	parsedFlags = inv.Input.GivenFlagNames()
	if err := verb.Gate(program, inv.Input); err != nil {
		return fail(err, verb, inv.Group)
	}
	env := &registry.Env{
		Program:  program,
		Args:     append([]string(nil), p.Args...),
		Getenv:   p.Getenv,
		Environ:  p.Environ,
		Home:     p.Home,
		Cwd:      p.Cwd,
		Now:      p.Now,
		TTY:      p.Streams.OutTTY,
		Format:   format,
		TraceID:  meta.TraceID,
		NoInput:  g.NoInput,
		Streams:  p.Streams,
		Registry: reg,
		Services: cliServices{adb: p.ADB, ios: p.IOS, proc: p.Proc, executable: p.Executable, releases: p.Releases, mac: p.Mac, lendPresenter: p.LendPresenter, allowSyntheticTTY: p.AllowSyntheticTTY, nowMono: p.NowMono, directProvider: p.DirectProvider, relayAfter: p.RelayAfter, upstreamDialer: p.UpstreamDialer, lendUIUnattendedPicker: p.LendUIUnattendedPicker, lendUILongPollMaxWait: p.LendUILongPollMaxWait, wdaFetch: p.WDAFetch, simVideoFetch: p.SimVideoFetch, screenInitialHelloTimeout: p.ScreenInitialHelloTimeout, screenAsk: p.ScreenAsk, requiredScreenReadyTimeout: p.RequiredScreenReadyTimeout, acquireConfigLock: p.acquireConfigLock, detach: p.detach, brokerHTTPClient: p.BrokerHTTPClient},
	}
	res, err := verb.Run(env, inv.Input)
	if p.detach != nil && err != nil {
		// A detached worker's failure before ready reaches its launcher.
		p.detach.fail(ensureNextAction(envelope.As(err), verb, inv.Group))
	}
	if res.RawExit != nil && err == nil {
		return *res.RawExit
	}
	meta.Complete = !res.Incomplete
	meta.Transport = res.Transport
	r := envelope.Response{Data: res.Data, Warnings: res.Warnings}
	if err != nil {
		r.Err = ensureNextAction(envelope.As(err), verb, inv.Group)
	}
	code = write(r, verb.Text)
	if res.Published != nil {
		res.Published(err == nil && code == 0)
	}
	return code
}

// traceID reads DEVICE_SLOT_TRACE_ID, then AGENT_TRACE_ID.
func traceID(getenv func(string) string) string {
	for _, k := range []string{"DEVICE_SLOT_TRACE_ID", "AGENT_TRACE_ID"} {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// crashed turns a panic into an internal error (exit 1; Go's native panic exit
// 2 would read as a usage error) and writes a redacted crash dump in the state
// directory when one is available. It never echoes the panic value or raw argv
// values to stdout, stderr, or the crash dump (spec §8.3 / R7).
func crashed(program string, p Process, meta envelope.Meta, parsedFlags []string, format envelope.Format, r any) int {
	e := envelope.New(envelope.CodeInternal, "device-slot encountered an unexpected internal panic").
		WithNextAction(program + " --help")
	if parsedFlags == nil {
		parsedFlags = []string{}
	}
	if dir, err := StateDir(p.Getenv, p.Home); err == nil {
		path := filepath.Join(dir, "crash", "last-crash.json")
		if err := writeCrash(path, map[string]any{
			"ts":         p.Now().UTC().Format(time.RFC3339),
			"command":    meta.Command,
			"flags":      parsedFlags,
			"panic_type": fmt.Sprintf("%T", r),
			"stack":      string(debug.Stack()),
			"trace_id":   meta.TraceID,
			"version":    version,
		}); err == nil {
			e.WithHint("redacted crash dump written to " + path)
		}
	}
	meta.Complete = false
	return envelope.Write(p.Streams, format, envelope.Response{Meta: meta, Err: e}, nil)
}

func writeCrash(path string, dump map[string]any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(dump); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}
