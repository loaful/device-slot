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

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
)

// fakeToolchain stands in for osacompile, plutil, codesign, lsregister, and
// the LaunchServices lookup. It builds a minimal bundle on osacompile and
// records every run; nothing reaches the real tools or LaunchServices.
type fakeToolchain struct {
	mu           sync.Mutex
	runs         [][]string
	registered   []string
	preferred    string
	badVerify    bool
	lsFail       bool // lsregister -f fails
	lookupFail   bool // the LaunchServices lookup itself fails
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
	HandlerError string   `json:"handler_error"`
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

func (e *uhEnv) runLendSetup(t *testing.T, extra ...string) (int, envResp, uhReport) {
	t.Helper()
	var out bytes.Buffer
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": e.state, "HOME": e.home}
	args := append([]string{"--json", "lend", "setup", "--broker", "https://relay.example.com/slot"}, extra...)
	p := cli.Process{
		Argv0:      "device-slot",
		Args:       args,
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return nil },
		Home:       e.home,
		Cwd:        e.home,
		Now:        time.Now,
		ADB:        failingADBClient{devices: map[string]adb.DeviceInfo{}},
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		Executable: func() (string, error) { return e.exe, nil },
		Mac:        e.mac,
	}
	code := cli.Execute(cli.BuildFor("device-slot"), p)
	r := decodeEnv(t, out.String())
	var rep uhReport
	if r.OK {
		var wrapper struct {
			Applet struct {
				Report *uhReport `json:"report"`
			} `json:"applet"`
		}
		if err := json.Unmarshal(r.Data, &wrapper); err != nil {
			t.Fatal(err)
		}
		if wrapper.Applet.Report != nil {
			rep = *wrapper.Applet.Report
		}
	}
	return code, r, rep
}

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

func containsRun(runs []string, want string) bool {
	for _, r := range runs {
		if r == want {
			return true
		}
	}
	return false
}

// TestURLHandlerViaLendSetup drives the macOS applet install/repair flow
// through `lend setup` against a temporary HOME and fake toolchain.
func TestURLHandlerViaLendSetup(t *testing.T) {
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

	// Dry run plans the opt link (never the versioned keg) and writes nothing.
	code, _, rep := e.runLendSetup(t, "--dry-run")
	if code != 0 || !rep.Changed || !rep.DryRun || rep.WantCLI != opt || rep.WantStateDir != e.state {
		t.Fatalf("lend setup --dry-run: %d %+v", code, rep)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) || len(tc.take()) != 0 {
		t.Fatalf("lend setup --dry-run changed something: %v", err)
	}

	// Real install builds the v2-only applet (no v1 provider approve branch!).
	code, r, rep := e.runLendSetup(t)
	if code != 0 || !rep.Changed || !rep.Installed || !rep.ToolOwned || len(rep.Drift) != 0 || rep.Handler != bundle || rep.CLI != opt {
		t.Fatalf("lend setup install: %d %+v %+v", code, r.Error, rep)
	}
	runs := tc.take()
	want := []string{"osacompile -o", "plutil -replace", "plutil -replace", "plutil -replace", "codesign --force", "codesign --verify", "lsregister -f"}
	if got := toolsRun(runs); strings.Join(got[:len(want)], "|") != strings.Join(want, "|") {
		t.Fatalf("install tool order %v", got)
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
	if !bytes.Contains(script, []byte(`starts with "device-slot://lend?" then set verbArgs to {"lend", "accept", "--gui"}`)) ||
		!bytes.Contains(script, []byte(`starts with "device-slot://claim#" then set verbArgs to {"borrow", "claim", "--gui"}`)) ||
		!bytes.Contains(script, []byte(`setArguments:verbArgs`)) ||
		bytes.Contains(script, []byte(`device-slot://approve`)) ||
		bytes.Contains(script, []byte(`"provider"`)) ||
		bytes.Contains(script, []byte("do shell script")) {
		t.Fatalf("applet source must route only v2 lend and claim links via stdin:\n%s", script)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}

	// Repeat setup with nothing drifted does not rebuild or re-register.
	if code, _, rep = e.runLendSetup(t); code != 0 || rep.Changed {
		t.Fatalf("repeat lend setup: %d %+v", code, rep)
	}
	for _, r := range tc.take() {
		if r[0] == "osacompile" || r[0] == "lsregister" {
			t.Fatalf("repeat lend setup ran %v", r)
		}
	}

	// Another app preferred: does not rebuild and names the unregister next_action.
	tc.preferred = "/Applications/Other's.app"
	unregisterOther := `'/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister' -u '/Applications/Other'\''s.app'`
	tc.take()
	code, _, rep = e.runLendSetup(t)
	if code != 0 || rep.Changed || strings.Join(rep.Drift, ",") != "other_default_handler" || rep.NextAction != unregisterOther {
		t.Fatalf("with another preferred app: %d %+v", code, rep)
	}
	tc.preferred = ""

	// Registration lost: re-registers only without rebuilding.
	tc.registered = nil
	tc.take()
	if code, _, rep = e.runLendSetup(t); code != 0 || !rep.Changed || len(rep.Drift) != 0 {
		t.Fatalf("re-register lend setup: %d %+v", code, rep)
	}
	if got := toolsRun(tc.take()); containsRun(got, "osacompile -o") || !containsRun(got, "lsregister -f") {
		t.Fatalf("re-register ran %v", got)
	}
}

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
		code, r, _ := e.runLendSetup(t)
		if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) || !strings.Contains(r.Error.Message, "not device-slot's") {
			t.Fatalf("%s: exit %d %+v", name, code, r.Error)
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
	if code, r, _ := e.runLendSetup(t); code != 0 {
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

func TestURLHandlerFailedRepairRestoresPrevious(t *testing.T) {
	e, tc, appDir, bundle := uhFixture(t)
	other := &uhEnv{home: e.home, state: e.state + "2", exe: e.exe, mac: tc}
	tc.lsFail = true
	code, r, _ := other.runLendSetup(t)
	if code == 0 || r.Error == nil || !strings.Contains(r.Error.Message, "previous handler was restored") {
		t.Fatalf("failed repair: %d %+v", code, r.Error)
	}
	if got := bindingStateDir(t, bundle); got != e.state {
		t.Fatalf("live handler bound to %q after a failed repair, want the previous %q", got, e.state)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	tc.lsFail = false
	if code, _, rep := e.runLendSetup(t); code != 0 || len(rep.Drift) != 0 {
		t.Fatalf("re-register after restore: %d %+v", code, rep)
	}
}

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
	if code, r, _ := e.runLendSetup(t); code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) {
		t.Fatalf("symlinked ~/Applications: %d %+v", code, r.Error)
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 || len(tc.take()) != 0 {
		t.Fatalf("wrote through the symlink: %v", ents)
	}
}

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
	if code, r, _ := other.runLendSetup(t); r.Error == nil || r.Error.Code != string(envelope.CodeResourceLocked) {
		t.Fatalf("install while locked: %d %+v", code, r.Error)
	}
}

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
	code, r, _ := other.runLendSetup(t)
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
}

func TestURLHandlerLookupFailureIsNotMissingRegistration(t *testing.T) {
	e, tc, _, _ := uhFixture(t)
	tc.lookupFail = true
	code, _, rep := e.runLendSetup(t, "--dry-run")
	if code != 0 || strings.Join(rep.Drift, ",") != "handler_lookup_failed" || !strings.Contains(rep.HandlerError, "-1743") {
		t.Fatalf("dry-run with a failing lookup: %d %+v", code, rep)
	}
	tc.take()
	if code, _, rep = e.runLendSetup(t); code != 0 || rep.Changed {
		t.Fatalf("install with a failing lookup: %d %+v", code, rep)
	}
	for _, run := range tc.take() {
		if run[0] == "osacompile" || run[0] == "lsregister" {
			t.Fatalf("install acted on an unknown handler state: %v", run)
		}
	}
}

func (e *uhEnv) runLendSetupRaw(t *testing.T, args ...string) (int, envResp, uhReport) {
	t.Helper()
	var out bytes.Buffer
	envMap := map[string]string{"DEVICE_SLOT_STATE_DIR": e.state, "HOME": e.home}
	full := append([]string{"--json", "lend", "setup"}, args...)
	p := cli.Process{
		Argv0:      "device-slot",
		Args:       full,
		Getenv:     func(k string) string { return envMap[k] },
		Environ:    func() []string { return nil },
		Home:       e.home,
		Cwd:        e.home,
		Now:        time.Now,
		ADB:        failingADBClient{devices: map[string]adb.DeviceInfo{}},
		Streams:    envelope.Streams{In: strings.NewReader(""), Out: &out, Err: &bytes.Buffer{}},
		Executable: func() (string, error) { return e.exe, nil },
		Mac:        e.mac,
	}
	code := cli.Execute(cli.BuildFor("device-slot"), p)
	r := decodeEnv(t, out.String())
	var rep uhReport
	if r.OK {
		var wrapper struct {
			Applet struct {
				Report *uhReport `json:"report"`
			} `json:"applet"`
		}
		if err := json.Unmarshal(r.Data, &wrapper); err != nil {
			t.Fatal(err)
		}
		if wrapper.Applet.Report != nil {
			rep = *wrapper.Applet.Report
		}
	}
	return code, r, rep
}

func TestURLHandlerUninstallViaLendSetup(t *testing.T) {
	e, tc, appDir, bundle := uhFixture(t)

	// Conflicting flags are rejected with exit 2 before touching anything.
	code, r, _ := e.runLendSetupRaw(t, "--uninstall", "--broker", "https://relay.example.com/slot")
	if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeUsageError) {
		t.Fatalf("--uninstall --broker = (%d, %+v), want exit 2 usage_error", code, r.Error)
	}

	// --uninstall --dry-run previews removal without unlinking or running lsregister.
	code, r, rep := e.runLendSetupRaw(t, "--uninstall", "--dry-run")
	if code != 0 || !rep.Changed || !rep.DryRun || !rep.Installed {
		t.Fatalf("--uninstall --dry-run = (%d, %+v, %+v)", code, r.Error, rep)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Fatalf("--uninstall --dry-run removed bundle: %v", err)
	}
	for _, run := range tc.take() {
		if run[0] == "lsregister" {
			t.Fatalf("--uninstall --dry-run ran %v", run)
		}
	}

	// Real --uninstall unregisters and removes the owned bundle cleanly.
	code, r, rep = e.runLendSetupRaw(t, "--uninstall")
	if code != 0 || !rep.Changed || rep.Installed || rep.ToolOwned {
		t.Fatalf("--uninstall = (%d, %+v, %+v)", code, r.Error, rep)
	}
	if _, err := os.Stat(bundle); !os.IsNotExist(err) {
		t.Fatalf("bundle still exists after --uninstall: %v", err)
	}
	if got := toolsRun(tc.take()); !containsRun(got, "lsregister -u") {
		t.Fatalf("--uninstall did not run lsregister -u: %v", got)
	}
	if left := stagingLeft(t, appDir); len(left) != 0 {
		t.Fatalf("staging left behind after --uninstall: %v", left)
	}

	// Repeat --uninstall when absent is an idempotent no-op.
	code, r, rep = e.runLendSetupRaw(t, "--uninstall")
	if code != 0 || rep.Changed || rep.Installed {
		t.Fatalf("repeat --uninstall = (%d, %+v, %+v)", code, r.Error, rep)
	}

	// Foreign bundle is refused and left untouched.
	foreignRes := filepath.Join(bundle, "Contents", "Resources")
	if err := os.MkdirAll(foreignRes, 0o755); err != nil {
		t.Fatal(err)
	}
	code, r, _ = e.runLendSetupRaw(t, "--uninstall")
	if code != 2 || r.Error == nil || r.Error.Code != string(envelope.CodeInvalidInput) || !strings.Contains(r.Error.Message, "not device-slot's") {
		t.Fatalf("foreign --uninstall = (%d, %+v), want exit 2 invalid_input", code, r.Error)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Fatalf("foreign bundle was touched by --uninstall: %v", err)
	}
}
