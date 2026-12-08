package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/upgrade"
)

const (
	// approverAppName is the tool-owned applet under ~/Applications.
	approverAppName = "device-slot Approver.app"
	// approverBundleID is the applet's CFBundleIdentifier.
	approverBundleID = "io.github.loaful.device-slot.approver"
	// approverConfigName is the applet's binding file in Contents/Resources.
	// It is also the ownership marker: only a bundle carrying a valid one is
	// ever replaced or removed.
	approverConfigName = "device-slot-approver.json"
	approverSourceName = "approver.applescript"
	approverMarker     = "device-slot approval link handler"
	approverURLScheme  = "device-slot"
)

// approverScript is the applet v2 constant source. LaunchServices hands it a
// device-slot:// link:
//   - v1 device-slot://approve?... keeps its existing argv flow (`<cli> provider approve --gui --url <link>`)
//   - v2 device-slot://lend?... pipes the URL on stdin to `<cli> lend accept --gui` (never argv)
//   - opening the applet directly (`on run` from Finder) runs `<cli> lend status --open --gui`
//
// In every path the CLI path and state root are read from the bundle's own
// binding file, never from a link, and no shell is ever invoked.
const approverScript = `use AppleScript version "2.4"
use framework "Foundation"
use scripting additions

on open location theURL
	approveLink(theURL as text, POSIX path of (path to me))
end open location

on run
	reopenLends(POSIX path of (path to me))
end run

on loadConfig(bundlePath)
	set cfgData to (current application's NSData's dataWithContentsOfFile:(bundlePath & "Contents/Resources/` + approverConfigName + `"))
	if cfgData is missing value then return "no-config"
	set cfg to (current application's NSJSONSerialization's JSONObjectWithData:cfgData options:0 |error|:(missing value))
	if cfg is missing value then return "bad-config"
	set cli to (cfg's objectForKey:"cli")
	set stateDir to (cfg's objectForKey:"state_dir")
	if cli is missing value or stateDir is missing value then return "bad-config"
	set homeDir to (cfg's objectForKey:"home")
	if homeDir is missing value then set homeDir to (current application's NSHomeDirectory())
	return {cli, stateDir, homeDir}
end loadConfig

on baseEnv(stateDir, homeDir)
	set env to current application's NSMutableDictionary's dictionary()
	(env's setObject:stateDir forKey:"DEVICE_SLOT_STATE_DIR")
	(env's setObject:homeDir forKey:"HOME")
	(env's setObject:"/usr/bin:/bin:/usr/sbin:/sbin" forKey:"PATH")
	return env
end baseEnv

on approveLink(theURL, bundlePath)
	if theURL contains linefeed or theURL contains return then return "refused"
	set isV1 to (theURL starts with "device-slot://approve?")
	set isV2 to (theURL starts with "device-slot://lend?")
	if (not isV1) and (not isV2) then return "refused"
	set loaded to loadConfig(bundlePath)
	if class of loaded is not list then return loaded
	set cli to item 1 of loaded
	set stateDir to item 2 of loaded
	set homeDir to item 3 of loaded
	set env to baseEnv(stateDir, homeDir)
	set task to current application's NSTask's alloc()'s init()
	(task's setExecutableURL:(current application's NSURL's fileURLWithPath:cli))
	(task's setEnvironment:env)
	if isV1 then
		(task's setArguments:{"provider", "approve", "--gui", "--url", theURL})
		set {started, launchErr} to (task's launchAndReturnError:(reference))
		if started as boolean then return "started"
		return "launch-failed"
	end if
	set inPipe to current application's NSPipe's pipe()
	(task's setArguments:{"lend", "accept", "--gui"})
	(task's setStandardInput:inPipe)
	set {started, launchErr} to (task's launchAndReturnError:(reference))
	if not (started as boolean) then return "launch-failed"
	try
		set fh to inPipe's fileHandleForWriting()
		set nsStr to current application's NSString's stringWithString:((theURL as text) & linefeed)
		set nsData to nsStr's dataUsingEncoding:(current application's NSUTF8StringEncoding)
		(fh's writeData:nsData)
		(fh's closeFile())
	end try
	return "started"
end approveLink

on reopenLends(bundlePath)
	set loaded to loadConfig(bundlePath)
	if class of loaded is not list then return loaded
	set cli to item 1 of loaded
	set stateDir to item 2 of loaded
	set homeDir to item 3 of loaded
	set env to baseEnv(stateDir, homeDir)
	set task to current application's NSTask's alloc()'s init()
	(task's setExecutableURL:(current application's NSURL's fileURLWithPath:cli))
	(task's setArguments:{"lend", "status", "--open", "--gui"})
	(task's setEnvironment:env)
	set {started, launchErr} to (task's launchAndReturnError:(reference))
	if started as boolean then return "started"
	return "launch-failed"
end reopenLends
`

// handlerLookupScript asks LaunchServices which application would open a
// device-slot:// link; it changes nothing.
const handlerLookupScript = `ObjC.import("AppKit");
function run(argv) {
	var app = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString(argv[0]));
	return (app.isNil() ? "" : app.path.js);
}`

// approverScriptSHA256 identifies the applet source an install embedded.
func approverScriptSHA256() string {
	sum := sha256.Sum256([]byte(approverScript))
	return hex.EncodeToString(sum[:])
}

// approverConfig is the binding file the applet reads.
type approverConfig struct {
	Marker       string `json:"marker"`
	Version      int    `json:"version"`
	CLI          string `json:"cli"`
	StateDir     string `json:"state_dir"`
	Home         string `json:"home,omitempty"`
	ScriptSHA256 string `json:"script_sha256"`
}

func urlHandlerVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:       []string{"provider", "url-handler"},
		Summary:    "macOS: install, report, or remove the device-slot:// approval link handler (an applet under ~/Applications)",
		Mutating:   true,
		Idempotent: true,
		Args: []registry.Arg{
			{Name: "action", Kind: sanitize.Name, Required: true, Help: "install, status, or uninstall"},
		},
		Flags: []registry.Flag{
			{Name: "dry-run", Kind: registry.FlagBool, Help: "install/uninstall: report the plan and change nothing"},
		},
		Guardrails: []string{
			"macOS desktop only; elsewhere fails with capability_unsupported",
			"install generates `~/Applications/" + approverAppName + "` from a constant embedded AppleScript with osacompile, sets its bundle id, the device-slot URL scheme, and LSUIElement, signs it ad hoc after the last edit, and registers it with lsregister",
			"for v2 device-slot://lend links the applet pipes the URL on stdin to `<cli> lend accept --gui` (never argv); v1 device-slot://approve links keep `<cli> provider approve --gui --url <link>`; opening the applet from Finder runs `<cli> lend status --open --gui`",
			"status reports drift (CLI moved or missing, state root changed, applet outdated, signature broken, not registered, another app preferred for device-slot://) with a repair next_action; it works on an installed handler even when no CLI can be bound now",
			"install and uninstall run one at a time per ~/Applications (flock); a failed swap or registration restores the previous handler; a symlinked ~/Applications is refused",
			"install and uninstall replace or remove only a bundle carrying device-slot's binding file; a same-named bundle without it, or a symlink, is refused",
		},
		Examples: []string{
			program + " provider url-handler status",
			program + " provider url-handler install --dry-run",
			program + " provider url-handler install",
			program + " provider url-handler uninstall",
		},
		Run:  runURLHandler,
		Text: textURLHandler,
	}
}

// URLHandlerReport is `provider url-handler`'s data.
type URLHandlerReport struct {
	Action       string `json:"action"`
	Bundle       string `json:"bundle"`
	Installed    bool   `json:"installed"`
	ToolOwned    bool   `json:"tool_owned"`
	CLI          string `json:"cli,omitempty"`
	StateDir     string `json:"state_dir,omitempty"`
	WantCLI      string `json:"want_cli"`
	WantStateDir string `json:"want_state_dir"`
	Handler      string `json:"handler,omitempty"`
	// HandlerError is why the LaunchServices lookup failed, if it did.
	HandlerError string   `json:"handler_error,omitempty"`
	Drift        []string `json:"drift"`
	Changed      bool     `json:"changed"`
	DryRun       bool     `json:"dry_run"`
	NextAction   string   `json:"next_action,omitempty"`
}

func runURLHandler(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"provider", "url-handler"}
	action := in.Arg("action")
	switch action {
	case "install", "status", "uninstall":
	default:
		return registry.Result{}, registry.UsageFor(env.Program, path, "action must be install, status, or uninstall")
	}
	if action == "status" && in.Bool("dry-run") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "status changes nothing; --dry-run applies to install and uninstall")
	}
	mac := servicesOf(env).mac
	if mac == nil {
		return registry.Result{}, envelope.New(envelope.CodeCapabilityUnsupported, "the device-slot:// link handler needs macOS; on this platform approve at a terminal").
			WithNextAction(env.Program + " provider approve <request-id>")
	}
	if env.Home == "" {
		return registry.Result{}, envelope.New(envelope.CodeUsageError, "HOME is unset, so ~/Applications cannot be found")
	}
	h := urlHandler{env: env, mac: mac, appDir: filepath.Join(env.Home, "Applications"), scheme: approverURLScheme}
	h.bundle = filepath.Join(h.appDir, approverAppName)
	rep := URLHandlerReport{Action: action, Bundle: h.bundle, Drift: []string{}, DryRun: in.Bool("dry-run")}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	rep.WantStateDir = stateDir
	// Only install needs a CLI to bind; status and uninstall work on an
	// installed handler even when no CLI path can be resolved now.
	var wantErr error
	rep.WantCLI, wantErr = h.wantCLI()
	if wantErr != nil && action == "install" {
		return registry.Result{}, wantErr
	}
	if action == "install" && !rep.DryRun {
		if err := os.MkdirAll(h.appDir, 0o755); err != nil {
			return registry.Result{}, envelope.New(envelope.CodeInternal, "creating %s: %v", h.appDir, err)
		}
	}
	if err := h.open(); err != nil {
		return registry.Result{}, err
	}
	defer h.close()
	if action != "status" && !rep.DryRun && h.root != nil {
		unlock, err := h.lock()
		if err != nil {
			return registry.Result{}, err
		}
		defer unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := h.inspect(ctx, &rep); err != nil {
		return registry.Result{}, err
	}
	switch action {
	case "status":
		h.setNextAction(&rep, wantErr)
		return ok(rep)
	case "uninstall":
		if !rep.Installed {
			return ok(rep)
		}
		rep.Changed = true
		if rep.DryRun {
			return registry.Result{Data: rep, Warnings: []string{"dry run: nothing changed"}}, nil
		}
		if err := h.uninstall(ctx); err != nil {
			return registry.Result{Data: rep, Incomplete: true}, err
		}
		rep.Installed, rep.ToolOwned, rep.CLI, rep.StateDir, rep.Handler, rep.Drift = false, false, "", "", "", []string{}
		return ok(rep)
	}
	// install: rebuild for bundle drift, only re-register for a missing
	// registration, and change nothing when another app is preferred
	// (registration cannot change that; next_action names the fix).
	after, changed, err := h.applyInstall(ctx, &rep)
	if err != nil {
		return registry.Result{Data: rep, Incomplete: true}, err
	}
	if rep.DryRun && changed {
		return registry.Result{Data: after, Warnings: []string{"dry run: nothing changed"}}, nil
	}
	return ok(after)
}

// installOrRepairURLHandler runs the same marker-verified, root-confined,
// flock-serialized applet install/repair flow used by `provider url-handler
// install`, for `lend setup` on macOS.
func installOrRepairURLHandler(ctx context.Context, env *registry.Env, mac MacTools, dryRun bool) (URLHandlerReport, error) {
	if env.Home == "" {
		return URLHandlerReport{}, envelope.New(envelope.CodeUsageError, "HOME is unset, so ~/Applications cannot be found")
	}
	h := urlHandler{env: env, mac: mac, appDir: filepath.Join(env.Home, "Applications"), scheme: approverURLScheme}
	h.bundle = filepath.Join(h.appDir, approverAppName)
	rep := URLHandlerReport{Action: "install", Bundle: h.bundle, Drift: []string{}, DryRun: dryRun}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return rep, err
	}
	rep.WantStateDir = stateDir
	rep.WantCLI, err = h.wantCLI()
	if err != nil {
		return rep, err
	}
	if !dryRun {
		if err := os.MkdirAll(h.appDir, 0o755); err != nil {
			return rep, envelope.New(envelope.CodeInternal, "creating %s: %v", h.appDir, err)
		}
	}
	if err := h.open(); err != nil {
		return rep, err
	}
	defer h.close()
	if !dryRun && h.root != nil {
		unlock, err := h.lock()
		if err != nil {
			return rep, err
		}
		defer unlock()
	}
	if _, err := h.inspect(ctx, &rep); err != nil {
		return rep, err
	}
	after, _, err := h.applyInstall(ctx, &rep)
	return after, err
}

func (h *urlHandler) applyInstall(ctx context.Context, rep *URLHandlerReport) (URLHandlerReport, bool, error) {
	rebuild, register := !rep.Installed, false
	for _, d := range rep.Drift {
		switch d {
		case "not_registered":
			register = true
		case "other_default_handler", "handler_lookup_failed":
		default:
			rebuild = true
		}
	}
	if !rebuild && !register {
		h.setNextAction(rep, nil)
		return *rep, false, nil
	}
	rep.Changed = true
	if rep.DryRun {
		return *rep, true, nil
	}
	if rebuild {
		want := approverConfig{Marker: approverMarker, Version: 1, CLI: rep.WantCLI, StateDir: rep.WantStateDir, Home: h.env.Home, ScriptSHA256: approverScriptSHA256()}
		if err := h.install(ctx, want); err != nil {
			return *rep, true, err
		}
	} else if err := h.run(ctx, toolLsregister, "-f", h.bundle); err != nil {
		return *rep, true, err
	}
	// Report the installed state as status would see it now.
	after := URLHandlerReport{Action: rep.Action, Bundle: h.bundle, Drift: []string{}, WantCLI: rep.WantCLI, WantStateDir: rep.WantStateDir, Changed: true}
	if _, err := h.inspect(ctx, &after); err != nil {
		return *rep, true, err
	}
	h.setNextAction(&after, nil)
	return after, true, nil
}

type urlHandler struct {
	env    *registry.Env
	mac    MacTools
	appDir string
	bundle string
	// root confines every file operation device-slot itself does under
	// ~/Applications; nil when the directory does not exist yet.
	root *os.Root
	// scheme is approverURLScheme; only package tests that run the real
	// Apple tools change it, so they never claim device-slot://.
	scheme string
}

// open refuses a symlinked ~/Applications and opens it as the root of all
// later file operations.
func (h *urlHandler) open() error {
	fi, err := os.Lstat(h.appDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return envelope.New(envelope.CodeInternal, "reading %s: %v", h.appDir, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return envelope.New(envelope.CodeInvalidInput, "%s is a symlink or not a directory; device-slot installs its link handler only into a real ~/Applications directory", h.appDir)
	}
	if h.root, err = os.OpenRoot(h.appDir); err != nil {
		return envelope.New(envelope.CodeInternal, "opening %s: %v", h.appDir, err)
	}
	return nil
}

func (h *urlHandler) close() {
	if h.root != nil {
		_ = h.root.Close()
	}
}

// lock serializes install and uninstall on this ~/Applications.
func (h *urlHandler) lock() (func(), error) {
	f, err := h.root.Open(".")
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "opening %s: %v", h.appDir, err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, envelope.New(envelope.CodeResourceLocked, "another device-slot url-handler install or uninstall is running on %s", h.appDir)
		}
		return nil, envelope.New(envelope.CodeInternal, "locking %s: %v", h.appDir, err)
	}
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

// wantCLI is the path the applet should run: for a Homebrew install the
// stable opt (else prefix bin) link that `brew upgrade` repoints, never the
// versioned keg; otherwise the running binary.
func (h *urlHandler) wantCLI() (string, error) {
	inst, err := installOf(servicesOf(h.env))
	if err != nil {
		return "", err
	}
	if inst.Kind != upgrade.InstallHomebrew {
		return inst.Path, nil
	}
	for _, p := range upgrade.HomebrewLinkedPaths(inst.Path) {
		if isExecutable(p) {
			return p, nil
		}
	}
	return "", envelope.New(envelope.CodeNotFound, "this Homebrew install (%s) has no opt or bin link to bind the handler to", inst.Path).
		WithNextAction("brew link device-slot")
}

func isExecutable(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0
}

// inspect fills rep from the bundle on disk and LaunchServices. A same-named
// bundle that is not device-slot's (or a symlink) is an error: nothing here
// will replace or remove it.
func (h *urlHandler) inspect(ctx context.Context, rep *URLHandlerReport) (*approverConfig, error) {
	if h.root == nil {
		rep.Drift = append(rep.Drift, "not_installed")
		return nil, nil
	}
	cfg, err := h.ownedConfig(approverAppName)
	if errors.Is(err, fs.ErrNotExist) {
		rep.Drift = append(rep.Drift, "not_installed")
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rep.Installed, rep.ToolOwned, rep.CLI, rep.StateDir = true, true, cfg.CLI, cfg.StateDir
	if rep.WantCLI != "" && cfg.CLI != rep.WantCLI {
		rep.Drift = append(rep.Drift, "cli_path_changed")
	}
	if !isExecutable(cfg.CLI) {
		rep.Drift = append(rep.Drift, "cli_missing")
	}
	if cfg.StateDir != rep.WantStateDir {
		rep.Drift = append(rep.Drift, "state_dir_changed")
	}
	if cfg.Home != "" && h.env.Home != "" && filepath.Clean(cfg.Home) != filepath.Clean(h.env.Home) {
		rep.Drift = append(rep.Drift, "home_changed")
	}
	if cfg.ScriptSHA256 != approverScriptSHA256() {
		rep.Drift = append(rep.Drift, "applet_outdated")
	}
	if res, err := h.mac.Run(ctx, toolCodesign, "--verify", "--strict", h.bundle); err != nil || res.Exit != 0 {
		rep.Drift = append(rep.Drift, "signature_invalid")
	}
	res, err := h.mac.Run(ctx, toolOsascript, "-l", "JavaScript", "-e", handlerLookupScript, h.scheme+"://approve?v=1")
	if err == nil && res.Exit == 0 {
		rep.Handler = strings.TrimSpace(res.Stdout)
	}
	switch {
	case err != nil || res.Exit != 0:
		// Unknown is not missing: report it, and let nothing act on it.
		rep.Drift = append(rep.Drift, "handler_lookup_failed")
		if err != nil {
			rep.HandlerError = err.Error()
		} else {
			rep.HandlerError = clip(fmt.Sprintf("osascript exited %d: %s", res.Exit, strings.TrimSpace(res.Stderr)))
		}
	case rep.Handler == "":
		rep.Drift = append(rep.Drift, "not_registered")
	case filepath.Clean(rep.Handler) != filepath.Clean(h.bundle):
		rep.Drift = append(rep.Drift, "other_default_handler")
	}
	return cfg, nil
}

func notOurs(bundle, why string) error {
	return envelope.New(envelope.CodeInvalidInput, "%s exists but is not device-slot's link handler (%s); device-slot will not replace or remove it", bundle, why).
		WithHint("move it out of ~/Applications yourself if you want device-slot to install its handler there")
}

// ownedConfig checks that name (relative to ~/Applications) is a real
// directory carrying device-slot's binding file, the ownership marker, and
// returns it. A missing name is fs.ErrNotExist.
func (h *urlHandler) ownedConfig(name string) (*approverConfig, error) {
	shown := filepath.Join(h.appDir, name)
	fi, err := h.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "reading %s: %v", shown, err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return nil, notOurs(shown, "it is a symlink or not a directory")
	}
	rel := filepath.Join(name, "Contents", "Resources", approverConfigName)
	if fi, err := h.root.Lstat(rel); err != nil || !fi.Mode().IsRegular() {
		return nil, notOurs(shown, "it carries no "+approverConfigName)
	}
	raw, err := h.root.ReadFile(rel)
	if err != nil {
		return nil, notOurs(shown, "its binding file is unreadable")
	}
	var cfg approverConfig
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Marker != approverMarker || cfg.Version != 1 {
		return nil, notOurs(shown, "its binding file is not device-slot's")
	}
	return &cfg, nil
}

func (h *urlHandler) setNextAction(rep *URLHandlerReport, wantErr error) {
	if len(rep.Drift) == 0 {
		return
	}
	switch {
	case wantErr != nil && envelope.As(wantErr).NextAction != "":
		// No CLI to bind right now (a broken Homebrew link): fix that first.
		rep.NextAction = envelope.As(wantErr).NextAction
	case len(rep.Drift) == 1 && rep.Drift[0] == "handler_lookup_failed":
		// Nothing is known to be wrong; look again.
		rep.NextAction = h.env.Program + " provider url-handler status"
	case len(rep.Drift) == 1 && rep.Drift[0] == "other_default_handler":
		// Registration cannot override another app LaunchServices prefers;
		// unregistering that app leaves this one as the handler.
		rep.NextAction = shellQuote(macToolPaths[toolLsregister]) + " -u " + shellQuote(rep.Handler)
	default:
		rep.NextAction = h.env.Program + " provider url-handler install"
	}
}

// shellQuote single-quotes s for a command line shown to the owner.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func clip(s string) string {
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

// run runs one tool and turns a non-zero exit into an error.
func (h *urlHandler) run(ctx context.Context, tool string, args ...string) error {
	res, err := h.mac.Run(ctx, tool, args...)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return envelope.New(envelope.CodeInternal, "%s exited %d: %s", tool, res.Exit, clip(strings.TrimSpace(res.Stderr)))
	}
	return nil
}

// install builds the applet in a private staging directory inside
// ~/Applications and swaps it in as one transaction: the previous
// tool-owned bundle is moved aside (and re-verified there), and a failed
// swap or registration puts it back. Staging goes through discard, so no
// bundle moved out of the live path is deleted unverified.
func (h *urlHandler) install(ctx context.Context, cfg approverConfig) (err error) {
	stage, err := h.stagingDir()
	if err != nil {
		return err
	}
	keep := false // the previous handler is preserved in staging on purpose
	defer func() {
		if keep {
			return
		}
		if kept := h.discard(stage); kept != "" && err == nil {
			err = envelope.New(envelope.CodeInternal, "installed, but %s holds a bundle that is not device-slot's and was kept", kept)
		}
	}()
	stagePath := filepath.Join(h.appDir, stage)
	if err := h.root.WriteFile(filepath.Join(stage, approverSourceName), []byte(approverScript), 0o600); err != nil {
		return envelope.New(envelope.CodeInternal, "writing the applet source: %v", err)
	}
	built := filepath.Join(stage, approverAppName)
	builtPath := filepath.Join(h.appDir, built)
	if err := h.run(ctx, toolOsacompile, "-o", builtPath, filepath.Join(stagePath, approverSourceName)); err != nil {
		return err
	}
	plist := filepath.Join(builtPath, "Contents", "Info.plist")
	urlTypes := `[{"CFBundleURLName":"device-slot approval link","CFBundleURLSchemes":["` + h.scheme + `"]}]`
	for _, args := range [][]string{
		{"-replace", "CFBundleIdentifier", "-string", approverBundleID, plist},
		{"-replace", "LSUIElement", "-bool", "YES", plist},
		{"-replace", "CFBundleURLTypes", "-json", urlTypes, plist},
	} {
		if err := h.run(ctx, toolPlutil, args...); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return envelope.New(envelope.CodeInternal, "encoding the binding file: %v", err)
	}
	if err := h.root.WriteFile(filepath.Join(built, "Contents", "Resources", approverConfigName), append(raw, '\n'), 0o644); err != nil {
		return envelope.New(envelope.CodeInternal, "writing the binding file: %v", err)
	}
	// Every edit above breaks osacompile's ad-hoc seal; sign after the last.
	if err := h.run(ctx, toolCodesign, "--force", "--sign", "-", builtPath); err != nil {
		return err
	}
	if err := h.run(ctx, toolCodesign, "--verify", "--strict", builtPath); err != nil {
		return err
	}

	previous := filepath.Join(stage, "previous.app")
	hadPrevious := false
	switch _, err := h.ownedConfig(approverAppName); {
	case err == nil:
		if err := h.root.Rename(approverAppName, previous); err != nil {
			return envelope.New(envelope.CodeInternal, "moving the previous handler aside: %v", err)
		}
		hadPrevious = true
		// Whatever was moved must still be ours; if it is not, put it back.
		if _, err := h.ownedConfig(previous); err != nil {
			if rerr := h.root.Rename(previous, approverAppName); rerr != nil {
				return envelope.New(envelope.CodeInternal, "a bundle that is not device-slot's took the handler's place and could not be put back; it is kept at %s", filepath.Join(h.appDir, previous))
			}
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// preserved keeps the previous handler in staging and says where.
	preserved := func() string {
		if !hadPrevious {
			return ""
		}
		keep = true
		return "; the previous handler is preserved at " + filepath.Join(h.appDir, previous)
	}
	restore := func(cause error) error {
		if !hadPrevious {
			return cause
		}
		if err := h.root.Rename(previous, approverAppName); err != nil {
			return envelope.New(envelope.CodeInternal, "%s; the previous handler could not be restored%s", envelope.As(cause).Message, preserved())
		}
		_ = h.run(ctx, toolLsregister, "-f", h.bundle)
		return envelope.New(envelope.As(cause).Code, "%s; the previous handler was restored", envelope.As(cause).Message).
			WithNextAction(h.env.Program + " provider url-handler install")
	}
	if err := h.root.Rename(built, approverAppName); err != nil {
		return restore(envelope.New(envelope.CodeInternal, "installing %s: %v", h.bundle, err))
	}
	if err := h.run(ctx, toolLsregister, "-f", h.bundle); err != nil {
		msg := envelope.As(err).Message
		failed := filepath.Join(stage, "failed.app")
		if mvErr := h.root.Rename(approverAppName, failed); mvErr != nil {
			return envelope.New(envelope.CodeInternal, "%s; the new handler could not be moved out (%v)%s", msg, mvErr, preserved())
		}
		if _, oerr := h.ownedConfig(failed); oerr != nil {
			// Someone put another bundle at the handler's path meanwhile:
			// it goes back where it was, and the previous handler stays aside.
			if rerr := h.root.Rename(failed, approverAppName); rerr != nil {
				return envelope.New(envelope.CodeInternal, "%s; a bundle that is not device-slot's took the handler's place and is kept at %s%s", msg, filepath.Join(h.appDir, failed), preserved())
			}
			return envelope.New(envelope.CodeInternal, "%s; %s was replaced meanwhile and was left as it is%s", msg, h.bundle, preserved())
		}
		return restore(err)
	}
	return nil
}

// uninstall unregisters the tool-owned bundle, moves it into a private
// staging directory, and deletes it only after re-verifying, there, that what
// it moved carries the ownership marker. Anything else is put back (or
// preserved and named) instead of deleted.
func (h *urlHandler) uninstall(ctx context.Context) error {
	if _, err := h.ownedConfig(approverAppName); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return notOurs(h.bundle, "it vanished")
		}
		return err
	}
	// Unregister first; a failure leaves the bundle for a retry.
	if err := h.run(ctx, toolLsregister, "-u", h.bundle); err != nil {
		return envelope.As(err).WithNextAction(h.env.Program + " provider url-handler uninstall")
	}
	stage, err := h.stagingDir()
	if err != nil {
		return err
	}
	moved := filepath.Join(stage, "removed.app")
	if err := h.root.Rename(approverAppName, moved); err != nil {
		h.discard(stage)
		return envelope.New(envelope.CodeInternal, "removing %s: %v", h.bundle, err)
	}
	if _, err := h.ownedConfig(moved); err != nil {
		if rerr := h.root.Rename(moved, approverAppName); rerr == nil {
			h.discard(stage)
			return err
		}
		return envelope.New(envelope.CodeInternal, "a bundle that is not device-slot's took the handler's place during uninstall; it was not deleted and is kept at %s", filepath.Join(h.appDir, moved))
	}
	if kept := h.discard(stage); kept != "" {
		return envelope.New(envelope.CodeInternal, "unregistered, but %s holds a bundle that is not device-slot's and was kept", kept)
	}
	return nil
}

// discard deletes a staging directory only when everything in it is
// device-slot's: the applet source, the bundle built there (it never left
// the private directory under that name), or a bundle that still carries
// the ownership marker. Otherwise it deletes nothing and returns the
// directory's path. Every staging cleanup goes through here.
func (h *urlHandler) discard(stage string) (kept string) {
	keptAt := filepath.Join(h.appDir, stage)
	ents, err := fs.ReadDir(h.root.FS(), stage)
	if err != nil {
		return keptAt
	}
	for _, e := range ents {
		switch name := e.Name(); {
		case name == approverSourceName && e.Type().IsRegular():
		case name == approverAppName && e.IsDir():
		default:
			if _, err := h.ownedConfig(filepath.Join(stage, name)); err != nil {
				return keptAt
			}
		}
	}
	if err := h.root.RemoveAll(stage); err != nil {
		return keptAt
	}
	return ""
}

// stagingDir creates a fresh private directory inside ~/Applications (one
// volume for every rename; the leading '.' hides it in Finder) and returns
// its name relative to the root.
func (h *urlHandler) stagingDir() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", envelope.New(envelope.CodeInternal, "random: %v", err)
	}
	name := ".device-slot-approver-" + hex.EncodeToString(b[:])
	if err := h.root.Mkdir(name, 0o700); err != nil {
		return "", envelope.New(envelope.CodeInternal, "creating %s: %v", filepath.Join(h.appDir, name), err)
	}
	return name, nil
}

func textURLHandler(d any) string {
	r := d.(URLHandlerReport)
	var b strings.Builder
	switch {
	case r.Action == "uninstall" && r.Changed && r.DryRun:
		fmt.Fprintf(&b, "would remove %s", r.Bundle)
	case r.Action == "uninstall" && r.Changed:
		fmt.Fprintf(&b, "removed %s", r.Bundle)
	case r.Action == "uninstall":
		fmt.Fprintf(&b, "no link handler installed at %s", r.Bundle)
	case r.Action == "install" && r.DryRun && r.Changed:
		fmt.Fprintf(&b, "would install %s\n  runs: %s provider approve --gui --url <link>\n  state root: %s", r.Bundle, r.WantCLI, r.WantStateDir)
	case r.Installed:
		fmt.Fprintf(&b, "%s\n  runs: %s provider approve --gui --url <link>\n  state root: %s\n  device-slot:// opens: %s", r.Bundle, r.CLI, r.StateDir, orNone(r.Handler))
	default:
		fmt.Fprintf(&b, "no link handler installed at %s", r.Bundle)
	}
	if len(r.Drift) > 0 && r.Installed {
		fmt.Fprintf(&b, "\n  drift: %s", strings.Join(r.Drift, ", "))
	}
	if r.NextAction != "" {
		fmt.Fprintf(&b, "\n  next: %s", r.NextAction)
	}
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "(no application)"
	}
	return s
}
