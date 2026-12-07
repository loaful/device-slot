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
	for name, src := range map[string]string{"dialog": approvalDialogScript, "notify": notificationScript} {
		out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(dir, name+".scpt"), "-e", src).CombinedOutput()
		if err != nil {
			t.Fatalf("%s script does not compile: %v\n%s", name, err, out)
		}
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
	for _, p := range macToolPaths {
		if !filepath.IsAbs(p) {
			t.Fatalf("tool path %q is not absolute", p)
		}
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
