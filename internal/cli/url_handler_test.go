package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
)

// fakeToolchain stands in for osacompile, plutil, codesign, lsregister, and
// the LaunchServices lookup. It builds a minimal bundle on osacompile and
// records every run; nothing reaches the real tools or LaunchServices.
type fakeToolchain struct {
	mu   sync.Mutex
	runs [][]string
	// registered lists the bundles registered with LaunchServices, in order;
	// preferred is an app LaunchServices prefers for device-slot:// whatever
	// is registered (registration cannot change it; unregistering it does).
	registered []string
	preferred  string
	badVerify  bool
	lsFail     bool // lsregister -f fails
	lookupFail bool // the LaunchServices lookup itself fails
	// onLsregister runs inside lsregister, before it returns.
	onLsregister func(args []string)
	t            *testing.T
}

func (f *fakeToolchain) handler() string {
	if f.preferred != "" {
		return f.preferred
	}
	if len(f.registered) > 0 {
		return f.registered[0]
	}
	return ""
}

func (f *fakeToolchain) Run(_ context.Context, tool string, args ...string) (cli.MacToolResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, append([]string{tool}, args...))
	switch tool {
	case "osacompile":
		if len(args) != 3 || args[0] != "-o" {
			return cli.MacToolResult{Exit: 1, Stderr: "bad osacompile argv"}, nil
		}
		src, err := os.ReadFile(args[2])
		if err != nil {
			return cli.MacToolResult{Exit: 1, Stderr: err.Error()}, nil
		}
		out := args[1]
		for _, d := range []string{"Contents/MacOS", "Contents/Resources/Scripts"} {
			if err := os.MkdirAll(filepath.Join(out, d), 0o755); err != nil {
				return cli.MacToolResult{}, err
			}
		}
		_ = os.WriteFile(filepath.Join(out, "Contents/Info.plist"), []byte("plist"), 0o644)
		_ = os.WriteFile(filepath.Join(out, "Contents/MacOS/applet"), []byte("applet"), 0o755)
		_ = os.WriteFile(filepath.Join(out, "Contents/Resources/Scripts/main.scpt"), src, 0o644)
	case "plutil":
	case "codesign":
		if args[0] == "--verify" && f.badVerify {
			return cli.MacToolResult{Exit: 1, Stderr: "invalid signature"}, nil
		}
		if args[0] == "--force" {
			// Signing must come after the binding file is written.
			if _, err := os.Stat(filepath.Join(args[len(args)-1], "Contents/Resources/device-slot-approver.json")); err != nil {
				f.t.Errorf("signed before the binding file was written")
			}
		}
	case "lsregister":
		if f.onLsregister != nil {
			f.onLsregister(args)
		}
		var keep []string
		for _, b := range f.registered {
			if b != args[1] {
				keep = append(keep, b)
			}
		}
		f.registered = keep
		switch args[0] {
		case "-f":
			if f.lsFail {
				return cli.MacToolResult{Exit: 1, Stderr: "registration failed"}, nil
			}
			f.registered = append(f.registered, args[1])
		case "-u":
			if f.preferred == args[1] {
				f.preferred = ""
			}
		}
	case "osascript":
		if len(args) > 2 && args[0] == "-l" && args[1] == "JavaScript" {
			if f.lookupFail {
				return cli.MacToolResult{Exit: 1, Stderr: "execution error: -1743"}, nil
			}
			return cli.MacToolResult{Stdout: f.handler() + "\n"}, nil
		}
		return cli.MacToolResult{Exit: 1, Stderr: "unexpected osascript"}, nil
	default:
		return cli.MacToolResult{Exit: 1, Stderr: "unexpected tool " + tool}, nil
	}
	return cli.MacToolResult{}, nil
}

func (f *fakeToolchain) take() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.runs
	f.runs = nil
	return out
}

func toolsRun(runs [][]string) []string {
	var out []string
	for _, r := range runs {
		out = append(out, r[0]+" "+r[1])
	}
	return out
}

type uhReport struct {
	Bundle       string   `json:"bundle"`
	Installed    bool     `json:"installed"`
	ToolOwned    bool     `json:"tool_owned"`
	CLI          string   `json:"cli"`
	StateDir     string   `json:"state_dir"`
	WantCLI      string   `json:"want_cli"`
	WantStateDir string   `json:"want_state_dir"`
	Handler      string   `json:"handler"`
	Drift        []string `json:"drift"`
	Changed      bool     `json:"changed"`
	DryRun       bool     `json:"dry_run"`
	NextAction   string   `json:"next_action"`
}

type uhEnv struct {
	home, state string
	exe         string
	mac         cli.MacTools
}

func (e *uhEnv) run(t *testing.T, args ...string) (int, envResp, uhReport) {
	t.Helper()
	var out bytes.Buffer
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": e.state, "HOME": e.home}
	p := cli.Process{
		Argv0:      "device-slot",
		Args:       append([]string{"--json", "provider", "url-handler"}, args...),
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return nil },
		Home:       e.home,
		Cwd:        e.home,
		Now:        time.Now,
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		Executable: func() (string, error) { return e.exe, nil },
	}
	if e.mac != nil {
		p.Mac = e.mac
	}
	code := cli.Execute(cli.BuildFor("device-slot"), p)
	r := decodeEnv(t, out.String())
	var rep uhReport
	if r.OK {
		if err := json.Unmarshal(r.Data, &rep); err != nil {
			t.Fatal(err)
		}
	}
	return code, r, rep
}

// homebrewLayout makes <root>/Cellar/device-slot/1.2.3/bin/device-slot with
// the opt link Homebrew keeps pointing at the current keg.
func homebrewLayout(t *testing.T, root string) (keg, opt string) {
	t.Helper()
	keg = filepath.Join(root, "Cellar", "device-slot", "1.2.3", "bin", "device-slot")
	opt = filepath.Join(root, "opt", "device-slot", "bin", "device-slot")
	for _, d := range []string{filepath.Dir(keg), filepath.Join(root, "opt")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(keg, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "Cellar", "device-slot", "1.2.3"), filepath.Join(root, "opt", "device-slot")); err != nil {
		t.Fatal(err)
	}
	return keg, opt
}

func stagingLeft(t *testing.T, appDir string) []string {
	t.Helper()
	ents, _ := os.ReadDir(appDir)
	var left []string
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".device-slot-approver-") {
			left = append(left, e.Name())
		}
	}
	return left
}

// TestURLHandlerInstallStatusUninstall drives `provider url-handler` against
// a temporary HOME with the fake toolchain: the bundle it builds, the tool
// order, drift and repair, idempotence, and marker-checked removal.
func TestURLHandlerInstallStatusUninstall(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	keg, opt := homebrewLayout(t, filepath.Join(root, "brew"))
	tc := &fakeToolchain{t: t}
	e := &uhEnv{home: home, state: filepath.Join(root, "state"), exe: keg, mac: tc}
	appDir := filepath.Join(home, "Applications")
	bundle := filepath.Join(appDir, "device-slot Approver.app")

	// Off darwin (no MacTools): capability_unsupported for every action.
	off := &uhEnv{home: home, state: e.state, exe: keg}
	for _, a := range []string{"install", "status", "uninstall"} {
		if code, r, _ := off.run(t, a); code != 5 || r.Error == nil || r.Error.Code != string(envelope.CodeCapabilityUnsupported) {
			t.Fatalf("%s off darwin: exit %d %+v", a, code, r.Error)
		}
	}
	for _, args := range [][]string{{"remove"}, {"status", "--dry-run"}} {
		if code, r, _ := e.run(t, args...); code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeUsageError) {
			t.Fatalf("%v: exit %d %+v", args, code, r.Error)
		}
	}

	// Nothing installed yet: status says so with the repair, touching no tool.
	code, _, rep := e.run(t, "status")
	if code != 0 || rep.Installed || rep.NextAction != "device-slot provider url-handler install" || rep.WantCLI != opt {
		t.Fatalf("status before install: %d %+v", code, rep)
	}
	if runs := tc.take(); len(runs) != 0 {
		t.Fatalf("status with no bundle ran %v", toolsRun(runs))
	}
	// A dry run plans the opt link (never the versioned keg) and writes nothing.
	if code, _, rep = e.run(t, "install", "--dry-run"); code != 0 || !rep.Changed || !rep.DryRun || rep.WantCLI != opt || rep.WantStateDir != e.state {
		t.Fatalf("install --dry-run: %d %+v", code, rep)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) || len(tc.take()) != 0 {
		t.Fatalf("install --dry-run changed something: %v", err)
	}

	code, r, rep := e.run(t, "install")
	if code != 0 || !rep.Changed || !rep.Installed || !rep.ToolOwned || len(rep.Drift) != 0 || rep.Handler != bundle || rep.CLI != opt {
		t.Fatalf("install: %d %+v %+v", code, r.Error, rep)
	}
	runs := tc.take()
	want := []string{"osacompile -o", "plutil -replace", "plutil -replace", "plutil -replace", "codesign --force", "codesign --verify", "lsregister -f"}
	if got := toolsRun(runs); strings.Join(got[:len(want)], "|") != strings.Join(want, "|") {
		t.Fatalf("install tool order %v", got)
	}
	plutil := map[string][]string{}
	for _, r := range runs {
		if r[0] == "plutil" {
			plutil[r[2]] = r[3:]
		}
	}
	if v := plutil["CFBundleIdentifier"]; len(v) < 2 || v[1] != "io.github.loaful.device-slot.approver" {
		t.Fatalf("bundle id %v", v)
	}
	if v := plutil["LSUIElement"]; len(v) < 2 || v[0] != "-bool" || v[1] != "YES" {
		t.Fatalf("LSUIElement %v", v)
	}
	if v := plutil["CFBundleURLTypes"]; len(v) < 2 || !strings.Contains(v[1], `"CFBundleURLSchemes":["device-slot"]`) {
		t.Fatalf("URL types %v", v)
	}
	raw, err := os.ReadFile(filepath.Join(bundle, "Contents/Resources/device-slot-approver.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg["cli"] != opt || cfg["state_dir"] != e.state || cfg["marker"] != "device-slot approval link handler" {
		t.Fatalf("binding file %s (%v)", raw, err)
	}
	script, _ := os.ReadFile(filepath.Join(bundle, "Contents/Resources/Scripts/main.scpt"))
	if !bytes.Contains(script, []byte(`setArguments:{"provider", "approve", "--gui", "--url", theURL}`)) || bytes.Contains(script, []byte("do shell script")) {
		t.Fatalf("applet source does not run the CLI with an argv array:\n%s", script)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}

	// A second install with nothing drifted changes nothing.
	if code, _, rep = e.run(t, "install"); code != 0 || rep.Changed {
		t.Fatalf("repeat install: %d %+v", code, rep)
	}
	for _, r := range tc.take() {
		if r[0] == "osacompile" || r[0] == "lsregister" {
			t.Fatalf("repeat install ran %v", r)
		}
	}

	// Drift: another state root and a broken signature are reported with the
	// repair; install rebuilds in place.
	other := &uhEnv{home: home, state: filepath.Join(root, "state2"), exe: keg, mac: tc}
	tc.badVerify = true
	code, _, rep = other.run(t, "status")
	if code != 0 || strings.Join(rep.Drift, ",") != "state_dir_changed,signature_invalid" || rep.NextAction != "device-slot provider url-handler install" {
		t.Fatalf("drifted status: %d %+v", code, rep)
	}
	tc.badVerify = false
	tc.take()
	if code, r, rep = other.run(t, "install"); code != 0 || !rep.Changed || len(rep.Drift) != 0 || rep.StateDir != other.state {
		t.Fatalf("repair install: %d %+v %+v", code, r.Error, rep)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind after repair: %v", left)
	}

	// Another app preferred for device-slot://: registration cannot change
	// that, so install rebuilds nothing and both name the app to unregister.
	tc.preferred = "/Applications/Other's.app"
	unregisterOther := `'/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister' -u '/Applications/Other'\''s.app'`
	tc.take()
	for _, a := range []string{"status", "install"} {
		code, _, rep = other.run(t, a)
		if code != 0 || rep.Changed || strings.Join(rep.Drift, ",") != "other_default_handler" || rep.NextAction != unregisterOther {
			t.Fatalf("%s with another preferred app: %d %+v", a, code, rep)
		}
	}
	for _, r := range tc.take() {
		if r[0] == "osacompile" || r[0] == "lsregister" {
			t.Fatalf("install with another preferred app ran %v", r)
		}
	}
	tc.preferred = "" // the owner ran next_action
	// Registration lost (LaunchServices reset): install re-registers only.
	tc.registered = nil
	if code, _, rep = other.run(t, "status"); code != 0 || strings.Join(rep.Drift, ",") != "not_registered" {
		t.Fatalf("unregistered status: %d %+v", code, rep)
	}
	tc.take()
	if code, _, rep = other.run(t, "install"); code != 0 || !rep.Changed || len(rep.Drift) != 0 {
		t.Fatalf("re-register install: %d %+v", code, rep)
	}
	if got := toolsRun(tc.take()); containsRun(got, "osacompile -o") || !containsRun(got, "lsregister -f") {
		t.Fatalf("re-register ran %v", got)
	}

	// The Homebrew link going away (a broken `brew link`) leaves an installed
	// handler visible and removable: status reports cli_missing with the
	// relink repair, install refuses to bind, uninstall still works.
	if err := os.Remove(filepath.Join(root, "brew", "opt", "device-slot")); err != nil {
		t.Fatal(err)
	}
	code, r, rep = other.run(t, "status")
	if code != 0 || !rep.Installed || !containsRun(rep.Drift, "cli_missing") || rep.NextAction != "brew link device-slot" {
		t.Fatalf("status with the Homebrew link gone: %d %+v %+v", code, r.Error, rep)
	}
	if code, r, _ = other.run(t, "install"); code == 0 || r.Error == nil || r.Error.Code != string(envelope.CodeNotFound) {
		t.Fatalf("install with the Homebrew link gone: %d %+v", code, r.Error)
	}

	// Uninstall: dry run first, then unregister and remove; again is a no-op.
	if code, _, rep = other.run(t, "uninstall", "--dry-run"); code != 0 || !rep.Changed || !rep.DryRun {
		t.Fatalf("uninstall --dry-run: %d %+v", code, rep)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Fatalf("uninstall --dry-run removed the bundle: %v", err)
	}
	tc.take()
	if code, r, rep = other.run(t, "uninstall"); code != 0 || !rep.Changed || rep.Installed {
		t.Fatalf("uninstall: %d %+v %+v", code, r.Error, rep)
	}
	if got := toolsRun(tc.take()); !containsRun(got, "lsregister -u") {
		t.Fatalf("uninstall did not unregister: %v", got)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("bundle still there after uninstall: %v", err)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind after uninstall: %v", left)
	}
	if code, _, rep = other.run(t, "uninstall"); code != 0 || rep.Changed {
		t.Fatalf("repeat uninstall: %d %+v", code, rep)
	}
}

func containsRun(runs []string, want string) bool {
	for _, r := range runs {
		if r == want {
			return true
		}
	}
	return false
}

// TestURLHandlerRefusesForeignBundles: a same-named bundle without the
// binding file, one with a foreign binding file, and a symlink are never
// replaced or removed.
func TestURLHandlerRefusesForeignBundles(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	appDir := filepath.Join(home, "Applications")
	bundle := filepath.Join(appDir, "device-slot Approver.app")
	exe := filepath.Join(root, "bin", "device-slot")
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tc := &fakeToolchain{t: t}
	e := &uhEnv{home: home, state: filepath.Join(root, "state"), exe: exe, mac: tc}

	foreignRes := filepath.Join(bundle, "Contents", "Resources")
	setups := map[string]func(){
		"no binding file": func() { _ = os.MkdirAll(foreignRes, 0o755) },
		"foreign binding": func() {
			_ = os.MkdirAll(foreignRes, 0o755)
			_ = os.WriteFile(filepath.Join(foreignRes, "device-slot-approver.json"), []byte(`{"marker":"someone else","version":1}`), 0o644)
		},
		"symlink": func() {
			target := filepath.Join(root, "elsewhere.app")
			_ = os.MkdirAll(filepath.Join(target, "Contents", "Resources"), 0o755)
			_ = os.MkdirAll(appDir, 0o755)
			_ = os.Symlink(target, bundle)
		},
	}
	for name, setup := range setups {
		_ = os.RemoveAll(appDir)
		setup()
		for _, a := range []string{"install", "uninstall", "status"} {
			code, r, _ := e.run(t, a)
			if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) || !strings.Contains(r.Error.Message, "not device-slot's") {
				t.Fatalf("%s %s: exit %d %+v", name, a, code, r.Error)
			}
		}
		if _, err := os.Lstat(bundle); err != nil {
			t.Fatalf("%s: bundle touched: %v", name, err)
		}
		for _, run := range tc.take() {
			if run[0] != "osascript" && run[0] != "codesign" {
				t.Fatalf("%s: ran %v against a foreign bundle", name, run)
			}
		}
	}
}

// uhFixture is a temporary HOME with a standalone binary and the fake
// toolchain, with the handler installed.
func uhFixture(t *testing.T) (e *uhEnv, tc *fakeToolchain, appDir, bundle string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	exe := filepath.Join(root, "bin", "device-slot")
	for _, d := range []string{home, filepath.Dir(exe)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tc = &fakeToolchain{t: t}
	e = &uhEnv{home: home, state: filepath.Join(root, "state"), exe: exe, mac: tc}
	appDir = filepath.Join(home, "Applications")
	bundle = filepath.Join(appDir, "device-slot Approver.app")
	if code, r, _ := e.run(t, "install"); code != 0 {
		t.Fatalf("install: %d %+v", code, r.Error)
	}
	tc.take()
	return e, tc, appDir, bundle
}

func bindingStateDir(t *testing.T, bundle string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(bundle, "Contents/Resources/device-slot-approver.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		StateDir string `json:"state_dir"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.StateDir
}

// TestURLHandlerUninstallKeepsAReplacedBundle: the owner moves the applet
// away and something else takes its name while uninstall unregisters it.
// Uninstall deletes only what it re-verifies as its own after moving it.
func TestURLHandlerUninstallKeepsAReplacedBundle(t *testing.T) {
	e, tc, appDir, bundle := uhFixture(t)
	moved := filepath.Join(filepath.Dir(appDir), "moved.app")
	userFile := filepath.Join(bundle, "notes.txt")
	tc.onLsregister = func(args []string) {
		if args[0] != "-u" {
			return
		}
		if err := os.Rename(bundle, moved); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(bundle, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(userFile, []byte("keep me"), 0o644); err != nil {
			t.Error(err)
		}
	}
	code, r, _ := e.run(t, "uninstall")
	if code == 0 || r.Error == nil || !strings.Contains(r.Error.Message, "not device-slot's") {
		t.Fatalf("uninstall over a replaced bundle: %d %+v", code, r.Error)
	}
	if got, err := os.ReadFile(userFile); err != nil || string(got) != "keep me" {
		t.Fatalf("the replacement was not kept in place: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(moved, "Contents/Resources/device-slot-approver.json")); err != nil {
		t.Fatalf("the moved applet was touched: %v", err)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
}

// TestURLHandlerFailedRepairRestoresPrevious: a repair whose registration
// fails puts the working handler back (and registers it again).
func TestURLHandlerFailedRepairRestoresPrevious(t *testing.T) {
	e, tc, appDir, bundle := uhFixture(t)
	other := &uhEnv{home: e.home, state: e.state + "2", exe: e.exe, mac: tc}
	tc.lsFail = true
	code, r, _ := other.run(t, "install")
	if code == 0 || r.Error == nil || !strings.Contains(r.Error.Message, "previous handler was restored") {
		t.Fatalf("failed repair: %d %+v", code, r.Error)
	}
	if got := bindingStateDir(t, bundle); got != e.state {
		t.Fatalf("live handler bound to %q after a failed repair, want the previous %q", got, e.state)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	// LaunchServices was failing throughout, so the restored bundle is
	// unregistered; once it works, install re-registers without rebuilding.
	tc.lsFail = false
	if code, _, rep := e.run(t, "status"); code != 0 || strings.Join(rep.Drift, ",") != "not_registered" {
		t.Fatalf("status after the restore: %d %+v", code, rep)
	}
	if code, _, rep := e.run(t, "install"); code != 0 || len(rep.Drift) != 0 {
		t.Fatalf("install after the restore: %d %+v", code, rep)
	}
}

// TestURLHandlerConfinedToApplications: a symlinked ~/Applications is
// refused, and nothing is written at its target.
func TestURLHandlerConfinedToApplications(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, elsewhere := filepath.Join(root, "home"), filepath.Join(root, "elsewhere")
	exe := filepath.Join(root, "device-slot")
	for _, d := range []string{home, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(home, "Applications")); err != nil {
		t.Fatal(err)
	}
	tc := &fakeToolchain{t: t}
	e := &uhEnv{home: home, state: filepath.Join(root, "state"), exe: exe, mac: tc}
	for _, a := range []string{"install", "status", "uninstall"} {
		if code, r, _ := e.run(t, a); code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) {
			t.Fatalf("%s with a symlinked ~/Applications: %d %+v", a, code, r.Error)
		}
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 || len(tc.take()) != 0 {
		t.Fatalf("wrote through the symlink: %v", ents)
	}
}

// TestURLHandlerMutationsAreSerialized: install and uninstall refuse to run
// while another one holds ~/Applications.
func TestURLHandlerMutationsAreSerialized(t *testing.T) {
	e, tc, appDir, _ := uhFixture(t)
	other := &uhEnv{home: e.home, state: e.state + "2", exe: e.exe, mac: tc}
	f, err := os.Open(appDir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"install", "uninstall"} {
		if code, r, _ := other.run(t, a); r.Error == nil || r.Error.Code != string(envelope.CodeResourceLocked) {
			t.Fatalf("%s while locked: %d %+v", a, code, r.Error)
		}
	}
	if code, _, _ := other.run(t, "status"); code != 0 {
		t.Fatalf("status must not need the lock: exit %d", code)
	}
}

// TestURLHandlerFailedRepairKeepsAReplacement: the owner moves the new
// applet away and puts something else at its path while a repair's
// registration fails. Rollback leaves their entry in place, keeps the
// previous handler aside and names it, and deletes neither.
func TestURLHandlerFailedRepairKeepsAReplacement(t *testing.T) {
	e, tc, appDir, bundle := uhFixture(t)
	other := &uhEnv{home: e.home, state: e.state + "2", exe: e.exe, mac: tc}
	userFile := filepath.Join(bundle, "notes.txt")
	moved := filepath.Join(filepath.Dir(appDir), "moved.app")
	tc.lsFail = true
	tc.onLsregister = func(args []string) {
		if args[0] != "-f" || tc.onLsregister == nil {
			return
		}
		tc.onLsregister = nil
		if err := os.Rename(bundle, moved); err != nil {
			t.Error(err)
		}
		if err := os.MkdirAll(bundle, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(userFile, []byte("keep me"), 0o644); err != nil {
			t.Error(err)
		}
	}
	code, r, _ := other.run(t, "install")
	if code == 0 || r.Error == nil || !strings.Contains(r.Error.Message, "was replaced meanwhile") || !strings.Contains(r.Error.Message, "previous handler is preserved at") {
		t.Fatalf("failed repair over a replacement: %d %+v", code, r.Error)
	}
	if got, err := os.ReadFile(userFile); err != nil || string(got) != "keep me" {
		t.Fatalf("the replacement was not left in place: %q %v", got, err)
	}
	left := stagingLeft(t, appDir)
	if len(left) != 1 {
		t.Fatalf("staging kept: %v", left)
	}
	if got := bindingStateDir(t, filepath.Join(appDir, left[0], "previous.app")); got != e.state {
		t.Fatalf("preserved previous handler bound to %q, want %q", got, e.state)
	}
	if !strings.Contains(r.Error.Message, filepath.Join(appDir, left[0], "previous.app")) {
		t.Fatalf("error does not name the preserved handler: %s", r.Error.Message)
	}
}

// TestURLHandlerLookupFailureIsNotMissingRegistration: when the
// LaunchServices lookup itself fails, status says so instead of reporting a
// missing registration, and install acts on nothing.
func TestURLHandlerLookupFailureIsNotMissingRegistration(t *testing.T) {
	e, tc, _, _ := uhFixture(t)
	tc.lookupFail = true
	var raw struct {
		HandlerError string `json:"handler_error"`
	}
	code, r, rep := e.run(t, "status")
	_ = json.Unmarshal(r.Data, &raw)
	if code != 0 || strings.Join(rep.Drift, ",") != "handler_lookup_failed" || !strings.Contains(raw.HandlerError, "-1743") || rep.NextAction != "device-slot provider url-handler status" {
		t.Fatalf("status with a failing lookup: %d %+v %+v", code, rep, raw)
	}
	tc.take()
	if code, _, rep = e.run(t, "install"); code != 0 || rep.Changed {
		t.Fatalf("install with a failing lookup: %d %+v", code, rep)
	}
	for _, run := range tc.take() {
		if run[0] == "osacompile" || run[0] == "lsregister" {
			t.Fatalf("install acted on an unknown handler state: %v", run)
		}
	}
}
