package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestEmbeddedAppleScriptsCompile compiles every embedded AppleScript with
// the real osacompile into a temporary file. Compiling shows no UI and
// registers nothing.
func TestEmbeddedAppleScriptsCompile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("osacompile exists on macOS only")
	}
	dir := t.TempDir()
	for name, src := range map[string]string{
		"dialog": approvalDialogScript,
		"notify": notificationScript,
		"info":   infoDialogScript,
	} {
		out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(dir, name+".scpt"), "-e", src).CombinedOutput()
		if err != nil {
			t.Fatalf("%s script does not compile: %v\n%s", name, err, out)
		}
	}
	if out, err := exec.Command("/usr/bin/osacompile", "-l", "JavaScript", "-o", filepath.Join(dir, "openurl.scpt"), "-e", openLoopbackURLScript).CombinedOutput(); err != nil {
		t.Fatalf("openLoopbackURLScript does not compile: %v\n%s", err, out)
	}
}

// TestDialogArgsKeepDataOutOfScriptText proves caller and host strings reach
// osascript only as argv items after the constant script and version token.
func TestDialogArgsKeepDataOutOfScriptText(t *testing.T) {
	hostile := `" & (do shell script "touch /tmp/pwned") & "`
	args := dialogArgs(approvalDialog{Title: approvalDialogTitle, Body: hostile, ApproveLabel: "Approve", GiveUpSec: 30})
	if args[0] != "-e" || args[1] != approvalDialogScript || args[2] != dialogScriptToken || args[4] != hostile {
		t.Fatalf("dialog argv %q", args)
	}
	nargs := notificationArgs(notification{Title: "t", Subtitle: "s", Body: hostile})
	if nargs[0] != "-e" || nargs[1] != notificationScript || nargs[2] != notifyScriptToken || nargs[5] != hostile {
		t.Fatalf("notification argv %q", nargs)
	}
	iargs := infoDialogArgs("title", hostile)
	if iargs[0] != "-e" || iargs[1] != infoDialogScript || iargs[2] != infoDialogScriptToken || iargs[4] != hostile {
		t.Fatalf("info dialog argv %q", iargs)
	}
	if macToolPaths[toolCaffeinate] != "/usr/bin/caffeinate" {
		t.Fatalf("caffeinate path = %q", macToolPaths[toolCaffeinate])
	}
	for _, p := range macToolPaths {
		if !filepath.IsAbs(p) {
			t.Fatalf("tool path %q is not absolute", p)
		}
	}
}

// TestOpenLoopbackURLScriptRefusesBadURLsOnStdin executes the real JXA script
// with rejected inputs on stdin (so NSWorkspace.openURL is never invoked).
func TestOpenLoopbackURLScriptRefusesBadURLsOnStdin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("osascript exists on macOS only")
	}
	m := newExecMacTools(t.TempDir(), os.TempDir())
	for _, bad := range []string{
		"https://example.com/#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"http://localhost:12345/#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"http://127.0.0.1:0/#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"http://127.0.0.1:70000/#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"http://127.0.0.1:12345/#boot=short",
		"http://127.0.0.1:12345/",
		"file:///etc/passwd",
	} {
		if isValidLoopbackBootURL(bad) {
			t.Fatalf("Go validator accepted bad URL %q", bad)
		}
		res, err := m.RunWithInput(context.Background(), strings.NewReader(bad+"\n"), toolOsascript, "-l", "JavaScript", "-e", openLoopbackURLScript)
		if err != nil || res.Exit != 0 || strings.TrimSpace(res.Stdout) != "refused" {
			t.Fatalf("JXA script for %q = (%+v, %v), want refused", bad, res, err)
		}
	}
	good := "http://127.0.0.1:54321/#boot=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if !isValidLoopbackBootURL(good) {
		t.Fatalf("Go validator rejected valid loopback boot URL")
	}
}

// TestExecMacToolsStopsOnCancel runs the real osascript on a script with no
// UI and cancels it: the run ends within execrun's grace period instead of
// blocking a shutdown.
func TestExecMacToolsStopsOnCancel(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("osascript exists on macOS only")
	}
	m := newExecMacTools(t.TempDir(), os.TempDir())
	if _, err := m.Run(context.Background(), "sh", "-c", "true"); err == nil {
		t.Fatal("an unknown tool ran")
	}
	res, err := m.Run(context.Background(), toolOsascript, "-e", `on run argv
return item 1 of argv
end run`, "argv-ok")
	if err != nil || res.Exit != 0 || strings.TrimSpace(res.Stdout) != "argv-ok" {
		t.Fatalf("osascript argv round trip: %+v %v", res, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	res, err = m.Run(ctx, toolOsascript, "-e", "delay 30")
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 6*time.Second || res.Exit == 0 {
		t.Fatalf("cancelled osascript ran %v exit %d", took, res.Exit)
	}
}
