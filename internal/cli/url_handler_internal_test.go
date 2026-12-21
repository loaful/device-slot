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

// TestApproverAppletRefusesV1ApproveLinks proves the retired v1
// device-slot://approve?... branch and non-lend URLs are refused and launch nothing.
func TestApproverAppletRefusesV1ApproveLinks(t *testing.T) {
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
	cliPath := filepath.Join(dir, "fake-cli")
	script := "#!/bin/sh\necho ran > " + outFile + "\n"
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
	for _, link := range []string{
		"device-slot://approve?v=1&host=h&req=apr-0123456789ab&code=ABCD-EFGH-JKMN-PQRS",
		"https://example.com/approve",
	} {
		if got := call(link); got != "refused" {
			t.Fatalf("approveLink(%q) = %q, want refused", link, got)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(outFile); !os.IsNotExist(err) {
		t.Fatal("a refused URL started the CLI")
	}
}

// TestApproverAppletV2LendStdinAndFinderReopen compiles the real applet v2
// source and proves:
//  1. device-slot://lend?... is passed strictly on stdin to `lend accept --gui`
//     and device-slot://claim#... to `borrow claim --gui` (never in argv,
//     hostile shell syntax never runs a shell, newlines refused);
//  2. Finder `on run` (`reopenLends`) invokes `lend status --open --gui` with
//     the bound state root and stripped PATH.
func TestApproverAppletV2LendStdinAndFinderReopen(t *testing.T) {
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
	argvFile := filepath.Join(dir, "argv.txt")
	stdinFile := filepath.Join(dir, "stdin.txt")
	doneFile := filepath.Join(dir, "done.txt")
	pwned := filepath.Join(dir, "pwned")
	cliPath := filepath.Join(dir, "fake-cli")
	script := "#!/bin/sh\n" +
		"{ for a in \"$@\"; do printf '[%s]\\n' \"$a\"; done; echo \"STATE=$DEVICE_SLOT_STATE_DIR\"; echo \"HOME=$HOME\"; echo \"PATH=$PATH\"; } > " + argvFile + "\n" +
		"cat > " + stdinFile + "\n" +
		"echo ok > " + doneFile + "\n"
	if err := os.WriteFile(cliPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	boundHome := filepath.Join(dir, "bound home")
	cfg, _ := json.Marshal(approverConfig{Marker: approverMarker, Version: 1, CLI: cliPath, StateDir: "/tmp/lend state", Home: boundHome, ScriptSHA256: approverScriptSHA256()})
	if err := os.WriteFile(filepath.Join(res, approverConfigName), cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	waitDone := func() (string, string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(doneFile); err == nil {
				a, _ := os.ReadFile(argvFile)
				s, _ := os.ReadFile(stdinFile)
				return string(a), string(s)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("timed out waiting for fake-cli launched by applet v2")
		return "", ""
	}
	resetFiles := func() {
		_ = os.Remove(argvFile)
		_ = os.Remove(stdinFile)
		_ = os.Remove(doneFile)
	}

	// 1. v2 lend link goes strictly on stdin, NEVER in argv, and receives the
	// exact bound HOME from device-slot-approver.json (matching lend setup's
	// GUI environment check).
	secretCanary := "SECRETSEEDCANARY_NEVER_IN_ARGV"
	lendURL := `device-slot://lend?v=2&b=aHR0cHM6Ly9leGFtcGxlLnRlc3Q&r=0123456789abcdef0123456789abcdef&c=AAAA&i=` + secretCanary + `&x=9999999999"; touch ` + pwned + `; echo "`
	out, err := exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "set s to load script POSIX file (item 1 of argv)",
		"-e", "return s's approveLink(item 2 of argv, item 3 of argv)",
		"-e", "end run",
		scpt, lendURL, bundle).CombinedOutput()
	if err != nil {
		t.Fatalf("osascript lend: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "started" {
		t.Fatalf("approveLink(lend) = %q, want started", got)
	}
	gotArgv, gotStdin := waitDone()
	wantArgv := "[lend]\n[accept]\n[--gui]\nSTATE=/tmp/lend state\nHOME=" + boundHome + "\nPATH=/usr/bin:/bin:/usr/sbin:/sbin\n"
	if gotArgv != wantArgv {
		t.Fatalf("lend argv:\n%s\nwant:\n%s", gotArgv, wantArgv)
	}
	if strings.Contains(gotArgv, secretCanary) || strings.Contains(gotArgv, "device-slot://lend") {
		t.Fatalf("lend URL or secret leaked into argv:\n%s", gotArgv)
	}
	if strings.TrimSpace(gotStdin) != lendURL {
		t.Fatalf("lend stdin = %q, want %q", gotStdin, lendURL)
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatal("hostile lend URL executed through a shell")
	}

	// 1b. A claim link goes strictly on stdin to `borrow claim --gui`.
	resetFiles()
	claimURL := "device-slot://claim#v=1&b=aHR0cHM6Ly9leGFtcGxlLnRlc3Q&r=0123456789abcdef0123456789abcdef&k=AAAA&i=" + secretCanary + "&x=9999999999"
	out, err = exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "set s to load script POSIX file (item 1 of argv)",
		"-e", "return s's approveLink(item 2 of argv, item 3 of argv)",
		"-e", "end run",
		scpt, claimURL, bundle).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "started" {
		t.Fatalf("approveLink(claim) = (%q, %v), want started", out, err)
	}
	gotArgv, gotStdin = waitDone()
	wantArgv = "[borrow]\n[claim]\n[--gui]\nSTATE=/tmp/lend state\nHOME=" + boundHome + "\nPATH=/usr/bin:/bin:/usr/sbin:/sbin\n"
	if gotArgv != wantArgv || strings.Contains(gotArgv, secretCanary) {
		t.Fatalf("claim argv:\n%s\nwant:\n%s", gotArgv, wantArgv)
	}
	if strings.TrimSpace(gotStdin) != claimURL {
		t.Fatalf("claim stdin = %q", gotStdin)
	}
	for _, refused := range []string{"device-slot://claim?v=1", "device-slot://claimx#v=1", "device-slot://claim#v=1\ninjected"} {
		resetFiles()
		out, err = exec.Command("/usr/bin/osascript",
			"-e", "on run argv",
			"-e", "set s to load script POSIX file (item 1 of argv)",
			"-e", "return s's approveLink(item 2 of argv, item 3 of argv)",
			"-e", "end run",
			scpt, refused, bundle).CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "refused" {
			t.Fatalf("approveLink(%q) = (%q, %v), want refused", refused, out, err)
		}
	}

	// 2. Link containing newline is refused and launches nothing.
	resetFiles()
	out, err = exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "set s to load script POSIX file (item 1 of argv)",
		"-e", "return s's approveLink(item 2 of argv, item 3 of argv)",
		"-e", "end run",
		scpt, "device-slot://lend?v=2&b=a\ninjected", bundle).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "refused" {
		t.Fatalf("newline URL = (%q, %v), want refused", out, err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(doneFile); !os.IsNotExist(err) {
		t.Fatal("newline URL launched CLI")
	}

	// 3. Finder `on run` (`reopenLends`) invokes `lend status --open --gui`.
	resetFiles()
	out, err = exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "set s to load script POSIX file (item 1 of argv)",
		"-e", "return s's reopenLends(item 2 of argv)",
		"-e", "end run",
		scpt, bundle).CombinedOutput()
	if err != nil {
		t.Fatalf("osascript reopenLends: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "started" {
		t.Fatalf("reopenLends = %q, want started", got)
	}
	gotArgv, _ = waitDone()
	wantReopenArgv := "[lend]\n[status]\n[--open]\n[--gui]\nSTATE=/tmp/lend state\nHOME=" + boundHome + "\nPATH=/usr/bin:/bin:/usr/sbin:/sbin\n"
	if gotArgv != wantReopenArgv {
		t.Fatalf("reopenLends argv:\n%s\nwant:\n%s", gotArgv, wantReopenArgv)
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
