package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/registry"
)

func skipUnlessDarwin(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("needs the macOS tools")
	}
}

// TestApproverScriptsCompile compiles the applet and the LaunchServices
// lookup with the real osacompile; compiling shows no UI.
func TestApproverScriptsCompile(t *testing.T) {
	skipUnlessDarwin(t)
	dir := t.TempDir()
	if out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(dir, "applet.scpt"), "-e", approverScript).CombinedOutput(); err != nil {
		t.Fatalf("applet script: %v\n%s", err, out)
	}
	if out, err := exec.Command("/usr/bin/osacompile", "-l", "JavaScript", "-o", filepath.Join(dir, "lookup.scpt"), "-e", handlerLookupScript).CombinedOutput(); err != nil {
		t.Fatalf("lookup script: %v\n%s", err, out)
	}
}

// TestApproverAppletRunsCLIWithArgv executes the compiled applet's handler
// (loaded by osascript, so LaunchServices is never involved) against a fake
// CLI: the link arrives as one argv item, however hostile, the state root
// comes from the binding file, and a non-approval URL starts nothing.
func TestApproverAppletRunsCLIWithArgv(t *testing.T) {
	skipUnlessDarwin(t)
	dir := t.TempDir()
	scpt := filepath.Join(dir, "main.scpt")
	if out, err := exec.Command("/usr/bin/osacompile", "-o", scpt, "-e", approverScript).CombinedOutput(); err != nil {
		t.Fatalf("compile: %v\n%s", err, out)
	}
	bundle := filepath.Join(dir, "fake.app") + "/"
	res := filepath.Join(bundle, "Contents", "Resources")
	if err := os.MkdirAll(res, 0o755); err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(dir, "argv.txt")
	pwned := filepath.Join(dir, "pwned")
	cliPath := filepath.Join(dir, "fake-cli")
	script := "#!/bin/sh\n{ for a in \"$@\"; do printf '[%s]\\n' \"$a\"; done; echo \"STATE=$DEVICE_SLOT_STATE_DIR\"; echo \"PATH=$PATH\"; } > " + outFile + "\n"
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, _ := json.Marshal(approverConfig{Marker: approverMarker, Version: 1, CLI: cliPath, StateDir: "/tmp/state root", ScriptSHA256: approverScriptSHA256()})
	if err := os.WriteFile(filepath.Join(res, approverConfigName), cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	call := func(link string) string {
		t.Helper()
		out, err := exec.Command("/usr/bin/osascript",
			"-e", "on run argv",
			"-e", "set s to load script POSIX file (item 1 of argv)",
			"-e", "return s's approveLink(item 2 of argv, item 3 of argv)",
			"-e", "end run",
			scpt, link, bundle).CombinedOutput()
		if err != nil {
			t.Fatalf("osascript: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	link := `device-slot://approve?v=1&host=h&req=apr-0123456789ab&code=x"; touch ` + pwned + `; echo "`
	if got := call(link); got != "started" {
		t.Fatalf("approveLink = %q", got)
	}
	var got []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ = os.ReadFile(outFile)
		if strings.Contains(string(got), "PATH=") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	want := "[provider]\n[approve]\n[--gui]\n[--url]\n[" + link + "]\nSTATE=/tmp/state root\nPATH=/usr/bin:/bin:/usr/sbin:/sbin\n"
	if string(got) != want {
		t.Fatalf("fake CLI saw:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatal("the link was run through a shell")
	}
	_ = os.Remove(outFile)
	if got := call("https://example.com/approve"); got != "refused" {
		t.Fatalf("non-approval URL: %q", got)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatal("a non-approval URL started the CLI")
	}
}

// realToolsNoLaunchServices runs osacompile, plutil, and codesign for real,
// but never lsregister or the LaunchServices lookup.
type realToolsNoLaunchServices struct {
	real     execMacTools
	handler  string
	lsCalled []string
}

func (r *realToolsNoLaunchServices) Run(ctx context.Context, tool string, args ...string) (MacToolResult, error) {
	switch {
	case tool == toolLsregister:
		r.lsCalled = append(r.lsCalled, strings.Join(args, " "))
		if args[0] == "-f" {
			r.handler = args[1]
		}
		return MacToolResult{}, nil
	case tool == toolOsascript && len(args) > 1 && args[0] == "-l":
		return MacToolResult{Stdout: r.handler + "\n"}, nil
	}
	return r.real.Run(ctx, tool, args...)
}

// TestURLHandlerInstallWithRealTools builds, edits, and signs a real applet
// in a temporary HOME under a test-only URL scheme, then checks its plist
// and signature with the real tools. LaunchServices is never called.
func TestURLHandlerInstallWithRealTools(t *testing.T) {
	skipUnlessDarwin(t)
	home := t.TempDir()
	exe := filepath.Join(home, "device-slot")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tools := &realToolsNoLaunchServices{real: newExecMacTools(home, os.TempDir())}
	env := &registry.Env{Program: "device-slot", Home: home, Getenv: func(string) string { return "" }, Services: cliServices{
		executable: func() (string, error) { return exe, nil },
		mac:        tools,
	}}
	h := urlHandler{env: env, mac: tools, appDir: filepath.Join(home, "Applications"), scheme: "device-slot-test-only"}
	h.bundle = filepath.Join(h.appDir, approverAppName)
	if err := os.Mkdir(h.appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.open(); err != nil {
		t.Fatal(err)
	}
	defer h.close()
	ctx := context.Background()
	if err := h.install(ctx, approverConfig{Marker: approverMarker, Version: 1, CLI: exe, StateDir: filepath.Join(home, "st"), ScriptSHA256: approverScriptSHA256()}); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", h.bundle).CombinedOutput(); err != nil {
		t.Fatalf("installed bundle does not verify: %v\n%s", err, out)
	}
	plist := filepath.Join(h.bundle, "Contents", "Info.plist")
	for key, want := range map[string]string{
		"CFBundleIdentifier": approverBundleID,
		"LSUIElement":        "true",
		"CFBundleURLTypes.0.CFBundleURLSchemes.0": "device-slot-test-only",
		"CFBundleExecutable":                      "applet",
	} {
		out, err := exec.Command("/usr/bin/plutil", "-extract", key, "raw", "-o", "-", plist).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != want {
			t.Fatalf("%s = %q (%v), want %q", key, out, err, want)
		}
	}
	rep := URLHandlerReport{WantCLI: exe, WantStateDir: filepath.Join(home, "st"), Drift: []string{}}
	if _, err := h.inspect(ctx, &rep); err != nil || len(rep.Drift) != 0 {
		t.Fatalf("status after a real install: %+v %v", rep, err)
	}
	if err := h.uninstall(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.bundle); !os.IsNotExist(err) {
		t.Fatalf("bundle left after uninstall: %v", err)
	}
	if strings.Join(tools.lsCalled, "|") != "-f "+h.bundle+"|-u "+h.bundle {
		t.Fatalf("lsregister calls %v", tools.lsCalled)
	}
}
