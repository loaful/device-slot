package ios_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/session"
)

// TestV100MatrixA5FakeXcrunExactArgvAndGuards verifies Matrix Row A5 against a
// hermetic fake xcrun script on PATH:
//   - exact argv for every simulator and physical cap/ios verb;
//   - every simctl call passes --set <dir> and never uses "booted";
//   - screenshot never uses "-" and unlinks its temp file;
//   - simctl spawn passes relative "log" (never a leading-/ path);
//   - SIMCTL_CHILD_* validation, DYLD_* refusal, ambient SIMCTL_CHILD_ scrubbing;
//   - physical launch --console omits --json-output -;
//   - physical terminate resolves bundle -> pid and refuses pid<=1, /System/*, WDA;
//   - simulator pull/push enforces os.OpenRoot confinement;
//   - physical logs returns capability_unsupported.
func TestV100MatrixA5FakeXcrunExactArgvAndGuards(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	argvLog := filepath.Join(tmp, "argv.log")
	envLog := filepath.Join(tmp, "env.log")
	simDataContainer := filepath.Join(tmp, "sim-container")
	if err := os.MkdirAll(filepath.Join(simDataContainer, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(simDataContainer, "Documents", "hello.txt"), []byte("from-sim"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Plant an outside file + escaping symlink inside simDataContainer to prove os.OpenRoot blocks escape.
	outsideFile := filepath.Join(tmp, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("HOST-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(simDataContainer, "Documents", "escape.txt")); err != nil {
		t.Fatal(err)
	}

	const (
		simUDID    = "11111111-2222-3333-4444-555555555555"
		physID     = "CORE-DEV-001"
		simSetPath = "/tmp/ds-a5-fake-set"
	)

	fakeXcrun := filepath.Join(binDir, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
env | grep '^SIMCTL_CHILD_' >> %q || true

tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  if [ "$1" != "--set" ]; then
    echo "missing --set" >&2
    exit 99
  fi
  shift; shift # skip --set <dir>
  sub="$1"; shift
  case "$sub" in
    bootstatus)
      echo "Monitoring boot status"
      echo "Waiting on data migration"
      echo "Finished"
      exit 0
      ;;
    shutdown)
      exit 0
      ;;
    list)
      cat <<'EOF'
{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"%s","name":"iPhone 17 Pro","state":"Booted","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}
EOF
      exit 0
      ;;
    listapps)
      cat <<'EOF'
{
    "com.example.demo" = {
        ApplicationType = User;
        CFBundleDisplayName = "Demo App";
        CFBundleIdentifier = "com.example.demo";
        CFBundleVersion = "42";
    };
}
EOF
      exit 0
      ;;
    install|uninstall|terminate)
      exit 0
      ;;
    launch)
      # check if --console-pty present
      for a in "$@"; do
        if [ "$a" = "--console-pty" ]; then
          echo "console-line-1"
          exit 0
        fi
      done
      echo "com.example.demo: 4321"
      exit 0
      ;;
    spawn)
      # $1 is udid, $2 is executable (must be relative "log")
      printf '{"eventMessage":"sim-log-1"}\n'
      printf '{"eventMessage":"sim-log-2"}\n'
      exit 0
      ;;
    io)
      # io <udid> screenshot <path>
      outpath="$3"
      printf '\211PNG\r\n\032\nSIMSHOT' > "$outpath"
      exit 0
      ;;
    get_app_container)
      printf '%%s\n' %q
      exit 0
      ;;
  esac
elif [ "$tool" = "devicectl" ]; then
  # devicectl device <sub1> <sub2> ...
  shift # device
  sub1="$1"; shift
  sub2="$1"; shift
  case "$sub1:$sub2" in
    info:details)
      echo '{"info":{"outcome":"success"},"result":{"deviceProperties":{"name":"QA iPhone","osVersionNumber":"26.1"},"hardwareProperties":{"marketingName":"iPhone 16 Pro","platform":"iOS"},"connectionProperties":{"tunnelState":"connected"}}}'
      exit 0
      ;;
    info:apps)
      echo '{"info":{"outcome":"success"},"result":{"apps":[{"bundleIdentifier":"com.example.demo","name":"Demo","version":"1.0","url":"file:///private/var/containers/Bundle/Application/UUID/Demo.app"}]}}'
      exit 0
      ;;
    info:processes)
      if [ "${FAKE_PROC_MODE:-normal}" = "protected" ]; then
        echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":55,"bundleIdentifier":"com.example.demo","executable":"/System/Library/CoreServices/SpringBoard"}]}}'
      elif [ "${FAKE_PROC_MODE:-normal}" = "pid1" ]; then
        echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":1,"bundleIdentifier":"com.example.demo","executable":"/private/var/containers/Bundle/Application/UUID/Demo.app/Demo"}]}}'
      elif [ "${FAKE_PROC_MODE:-normal}" = "wda" ]; then
        echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":88,"bundleIdentifier":"com.example.demo","executable":"/private/var/containers/Bundle/Application/UUID/WebDriverAgentRunner-Runner.app/Runner"}]}}'
      else
        echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":777,"bundleIdentifier":"com.example.demo","executable":"/private/var/containers/Bundle/Application/UUID/Demo.app/Demo"}]}}'
      fi
      exit 0
      ;;
    install:app|uninstall:app)
      echo '{"info":{"outcome":"success"},"result":{}}'
      exit 0
      ;;
    process:launch)
      has_console=0
      has_json=0
      for a in "$@"; do
        [ "$a" = "--console" ] && has_console=1
        [ "$a" = "--json-output" ] && has_json=1
      done
      if [ "$has_console" = "1" ] && [ "$has_json" = "1" ]; then
        echo "devicectl error: --console cannot be combined with --json-output -" >&2
        exit 64
      fi
      if [ "$has_console" = "1" ]; then
        echo "phys-console-ok"
        exit 0
      fi
      echo '{"info":{"outcome":"success"},"result":{"process":{"processIdentifier":9001}}}'
      exit 0
      ;;
    process:terminate)
      echo '{"info":{"outcome":"success"},"result":{}}'
      exit 0
      ;;
    capture:screenshot)
      dest=""
      prev=""
      for a in "$@"; do
        if [ "$prev" = "--destination" ]; then dest="$a"; fi
        prev="$a"
      done
      printf '\211PNG\r\n\032\nPHYSSHOT' > "$dest"
      echo '{"info":{"outcome":"success"},"result":{}}'
      exit 0
      ;;
    copy:from)
      dest=""
      prev=""
      for a in "$@"; do
        if [ "$prev" = "--destination" ]; then dest="$a"; fi
        prev="$a"
      done
      printf 'from-phys' > "$dest"
      echo '{"info":{"outcome":"success"},"result":{}}'
      exit 0
      ;;
    copy:to)
      echo '{"info":{"outcome":"success"},"result":{}}'
      exit 0
      ;;
  esac
fi
echo "unexpected xcrun invocation: $tool $*" >&2
exit 98
`, argvLog, envLog, simUDID, simDataContainer)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	baseEnv := []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"SIMCTL_CHILD_AMBIENT_LEAK=must-be-scrubbed",
	}
	runner := ios.Runner{Environ: baseEnv}
	tracker := ios.NewProcessTracker()
	ctx := context.Background()
	stagingDir := filepath.Join(tmp, "stage")
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedApp := filepath.Join(tmp, "Demo.app")
	if err := os.MkdirAll(stagedApp, 0o755); err != nil {
		t.Fatal(err)
	}

	simTarget := ios.Target{IsSimulator: true, UDID: simUDID, DeviceSet: simSetPath}
	physTarget := ios.Target{IsSimulator: false, CoreDeviceID: physID}

	// --- Simulator operations ---
	var phases []string
	if err := runner.BootSimulator(ctx, tracker, fakeXcrun, simSetPath, simUDID, func(p string) {
		phases = append(phases, p)
	}); err != nil {
		t.Fatalf("BootSimulator: %v", err)
	}
	if len(phases) < 3 || phases[0] != "starting" || phases[len(phases)-1] != "ready" {
		t.Fatalf("boot phases = %v, want starting..ready", phases)
	}
	if det, err := runner.DeviceInfo(ctx, tracker, fakeXcrun, simTarget); err != nil || det.OSVersion != "iOS 27.0" {
		t.Fatalf("sim DeviceInfo = (%+v, %v)", det, err)
	}
	if apps, err := runner.ListApps(ctx, tracker, fakeXcrun, simTarget); err != nil || len(apps) != 1 || apps[0].BundleID != "com.example.demo" || apps[0].Name != "Demo App" {
		t.Fatalf("sim ListApps = (%+v, %v)", apps, err)
	}
	if err := runner.InstallApp(ctx, tracker, fakeXcrun, simTarget, stagedApp); err != nil {
		t.Fatalf("sim InstallApp: %v", err)
	}
	if res, err := runner.LaunchApp(ctx, tracker, fakeXcrun, simTarget, ios.LaunchOptions{
		BundleID:          "com.example.demo",
		Args:              []string{"--mode", "test"},
		Env:               map[string]string{"FOO_BAR": "baz"},
		TerminateExisting: true,
	}, nil); err != nil || res.PID != 4321 {
		t.Fatalf("sim LaunchApp = (%+v, %v)", res, err)
	}
	var simConsole bytes.Buffer
	if _, err := runner.LaunchApp(ctx, tracker, fakeXcrun, simTarget, ios.LaunchOptions{
		BundleID: "com.example.demo",
		Console:  true,
	}, &simConsole); err != nil || !strings.Contains(simConsole.String(), "console-line-1") {
		t.Fatalf("sim LaunchApp(--console) = (%q, %v)", simConsole.String(), err)
	}
	var simLogs bytes.Buffer
	if err := runner.StreamLogs(ctx, tracker, fakeXcrun, simTarget, ios.LogsOptions{
		BundleID: "com.example.demo",
		Duration: 2 * time.Second,
		MaxBytes: 4096,
	}, &simLogs); err != nil || !strings.Contains(simLogs.String(), "sim-log-1") {
		t.Fatalf("sim StreamLogs = (%q, %v)", simLogs.String(), err)
	}
	if png, err := runner.Screenshot(ctx, tracker, fakeXcrun, simTarget, stagingDir); err != nil || !bytes.Contains(png, []byte("SIMSHOT")) {
		t.Fatalf("sim Screenshot = (%d bytes, %v)", len(png), err)
	}
	// Verify temporary screenshot file was unlinked.
	if ents, _ := os.ReadDir(stagingDir); len(ents) != 0 {
		t.Fatalf("screenshot left temp files in stagingDir: %v", ents)
	}
	var pulled bytes.Buffer
	if n, err := runner.PullFile(ctx, tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/hello.txt", stagingDir, &pulled); err != nil || n != 8 || pulled.String() != "from-sim" {
		t.Fatalf("sim PullFile = (%d, %q, %v)", n, pulled.String(), err)
	}
	// Verify os.OpenRoot blocks escaping symlink inside simulator data container!
	var escaped bytes.Buffer
	if _, err := runner.PullFile(ctx, tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/escape.txt", stagingDir, &escaped); err == nil {
		t.Fatalf("sim PullFile followed symlink escaping container: %q", escaped.String())
	}
	if n, err := runner.PushFile(ctx, tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/sub/pushed.txt", stagingDir, strings.NewReader("to-sim"), 1024); err != nil || n != 6 {
		t.Fatalf("sim PushFile = (%d, %v)", n, err)
	}
	if got, err := os.ReadFile(filepath.Join(simDataContainer, "Documents", "sub", "pushed.txt")); err != nil || string(got) != "to-sim" {
		t.Fatalf("pushed file content = (%q, %v)", got, err)
	}
	if err := runner.TerminateApp(ctx, tracker, fakeXcrun, simTarget, "com.example.demo"); err != nil {
		t.Fatalf("sim TerminateApp: %v", err)
	}
	if err := runner.UninstallApp(ctx, tracker, fakeXcrun, simTarget, "com.example.demo"); err != nil {
		t.Fatalf("sim UninstallApp: %v", err)
	}
	if err := runner.ShutdownSimulator(ctx, fakeXcrun, simSetPath, simUDID); err != nil {
		t.Fatalf("ShutdownSimulator: %v", err)
	}

	// --- Physical operations ---
	if det, err := runner.DeviceInfo(ctx, tracker, fakeXcrun, physTarget); err != nil || det.Name != "QA iPhone" {
		t.Fatalf("phys DeviceInfo = (%+v, %v)", det, err)
	}
	if apps, err := runner.ListApps(ctx, tracker, fakeXcrun, physTarget); err != nil || len(apps) != 1 || apps[0].BundleID != "com.example.demo" {
		t.Fatalf("phys ListApps = (%+v, %v)", apps, err)
	}
	if err := runner.InstallApp(ctx, tracker, fakeXcrun, physTarget, stagedApp); err != nil {
		t.Fatalf("phys InstallApp: %v", err)
	}
	if res, err := runner.LaunchApp(ctx, tracker, fakeXcrun, physTarget, ios.LaunchOptions{
		BundleID:          "com.example.demo",
		Args:              []string{"a1"},
		Env:               map[string]string{"FOO": "1"},
		TerminateExisting: true,
	}, nil); err != nil || res.PID != 9001 {
		t.Fatalf("phys LaunchApp = (%+v, %v)", res, err)
	}
	var physConsole bytes.Buffer
	if _, err := runner.LaunchApp(ctx, tracker, fakeXcrun, physTarget, ios.LaunchOptions{
		BundleID: "com.example.demo",
		Console:  true,
	}, &physConsole); err != nil || !strings.Contains(physConsole.String(), "phys-console-ok") {
		t.Fatalf("phys LaunchApp(--console) = (%q, %v)", physConsole.String(), err)
	}
	// Physical OS syslog MUST fail closed with capability_unsupported.
	if err := runner.StreamLogs(ctx, tracker, fakeXcrun, physTarget, ios.LogsOptions{BundleID: "com.example.demo"}, &bytes.Buffer{}); envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("phys StreamLogs = %v, want capability_unsupported", err)
	}
	if png, err := runner.Screenshot(ctx, tracker, fakeXcrun, physTarget, stagingDir); err != nil || !bytes.Contains(png, []byte("PHYSSHOT")) {
		t.Fatalf("phys Screenshot = (%d bytes, %v)", len(png), err)
	}
	if ents, _ := os.ReadDir(stagingDir); len(ents) != 0 {
		t.Fatalf("phys screenshot left temp files in stagingDir: %v", ents)
	}
	var physPulled bytes.Buffer
	if n, err := runner.PullFile(ctx, tracker, fakeXcrun, physTarget, "com.example.demo", "Documents/a.txt", stagingDir, &physPulled); err != nil || n != 9 || physPulled.String() != "from-phys" {
		t.Fatalf("phys PullFile = (%d, %q, %v)", n, physPulled.String(), err)
	}
	if n, err := runner.PushFile(ctx, tracker, fakeXcrun, physTarget, "com.example.demo", "Documents/b.txt", stagingDir, strings.NewReader("to-phys"), 1024); err != nil || n != 7 {
		t.Fatalf("phys PushFile = (%d, %v)", n, err)
	}
	if err := runner.TerminateApp(ctx, tracker, fakeXcrun, physTarget, "com.example.demo"); err != nil {
		t.Fatalf("phys TerminateApp: %v", err)
	}
	if err := runner.UninstallApp(ctx, tracker, fakeXcrun, physTarget, "com.example.demo"); err != nil {
		t.Fatalf("phys UninstallApp: %v", err)
	}

	// Physical TerminateApp guard tests: pid<=1, /System/*, and WDA runner refused!
	for _, mode := range []string{"protected", "pid1", "wda"} {
		rGuard := ios.Runner{Environ: append(append([]string(nil), baseEnv...), "FAKE_PROC_MODE="+mode)}
		if err := rGuard.TerminateApp(ctx, tracker, fakeXcrun, physTarget, "com.example.demo"); envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Fatalf("phys TerminateApp(%s) = %v, want guard_refused", mode, err)
		}
	}

	// Guard refusals: DYLD_*, com.apple.*, WDA bundle, "booted" UDID, missing --set.
	if _, err := runner.LaunchApp(ctx, tracker, fakeXcrun, simTarget, ios.LaunchOptions{
		BundleID: "com.example.demo",
		Env:      map[string]string{"DYLD_INSERT_LIBRARIES": "/tmp/a.dylib"},
	}, nil); envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Fatalf("DYLD_* launch = %v, want guard_refused", err)
	}
	if err := runner.UninstallApp(ctx, tracker, fakeXcrun, simTarget, "com.apple.Preferences"); envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Fatalf("com.apple.* uninstall = %v, want guard_refused", err)
	}
	if err := runner.UninstallApp(ctx, tracker, fakeXcrun, simTarget, "com.facebook.WebDriverAgentRunner.xctrunner"); envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Fatalf("WDA uninstall = %v, want guard_refused", err)
	}
	if err := runner.UninstallApp(ctx, tracker, fakeXcrun, ios.Target{IsSimulator: true, UDID: "booted", DeviceSet: simSetPath}, "com.example.demo"); err == nil {
		t.Fatalf("booted selector should fail closed")
	}

	// Audit EVERY logged xcrun invocation!
	rawArgv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawArgv)), "\n")
	if len(lines) < 15 {
		t.Fatalf("expected >= 15 logged xcrun invocations, got %d:\n%s", len(lines), rawArgv)
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		for _, f := range fields {
			if strings.EqualFold(f, "booted") {
				t.Fatalf("forbidden 'booted' arg in xcrun invocation: %s", line)
			}
		}
		if fields[0] == "simctl" {
			if len(fields) < 3 || fields[1] != "--set" || fields[2] != simSetPath {
				t.Fatalf("simctl invocation missing --set %s: %s", simSetPath, line)
			}
			sub := fields[3]
			if sub == "spawn" {
				// simctl --set <dir> spawn <udid> <exe> ...
				if len(fields) < 6 || fields[5] != "log" || strings.HasPrefix(fields[5], "/") {
					t.Fatalf("simctl spawn must invoke relative 'log', got: %s", line)
				}
			}
			if sub == "io" {
				// simctl --set <dir> io <udid> screenshot <tmpfile>
				if fields[len(fields)-1] == "-" {
					t.Fatalf("simctl screenshot passed '-': %s", line)
				}
			}
		}
		if fields[0] == "devicectl" && strings.Contains(line, "capture screenshot") {
			if strings.Contains(line, "--destination - ") || strings.HasSuffix(line, "--destination -") {
				t.Fatalf("devicectl screenshot passed '-': %s", line)
			}
		}
	}

	// Verify SIMCTL_CHILD_FOO_BAR=baz was passed and ambient SIMCTL_CHILD_AMBIENT_LEAK was scrubbed!
	rawEnv, _ := os.ReadFile(envLog)
	if !strings.Contains(string(rawEnv), "SIMCTL_CHILD_FOO_BAR=baz") {
		t.Fatalf("envLog missing SIMCTL_CHILD_FOO_BAR=baz:\n%s", rawEnv)
	}
	if strings.Contains(string(rawEnv), "SIMCTL_CHILD_AMBIENT_LEAK") {
		t.Fatalf("envLog leaked ambient SIMCTL_CHILD_AMBIENT_LEAK:\n%s", rawEnv)
	}
}

// TestProcessTrackerKillsAndJoinsProcessGroupInsideGateBarrier verifies Matrix
// Row A5 process-group barrier invariant: when session.Gate.Revoke runs while
// a child process and its own spawned grandchild are blocked, BOTH processes in
// the process group are SIGKILLed and cmd.Wait() is joined BEFORE Revoke
// returns (<= 500 ms), and no subsequent child can start.
func TestProcessTrackerKillsAndJoinsProcessGroupInsideGateBarrier(t *testing.T) {
	tmp := t.TempDir()
	childPIDFile := filepath.Join(tmp, "child.pid")
	grandPIDFile := filepath.Join(tmp, "grand.pid")
	readyFile := filepath.Join(tmp, "ready")

	fakeXcrun := filepath.Join(tmp, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
echo "$$" > %q
sleep 60 &
GPID=$!
echo "$GPID" > %q
touch %q
wait
`, childPIDFile, grandPIDFile, readyFile)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	tracker := ios.NewProcessTracker()
	gate := session.NewGate(nil)
	if err := gate.RegisterSink(session.Sink{
		Name:  "ios-process-groups",
		Abort: tracker.Abort,
	}); err != nil {
		t.Fatal(err)
	}

	runner := ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}}
	opDone := make(chan error, 1)
	go func() {
		permit, err := gate.Acquire()
		if err != nil {
			opDone <- err
			return
		}
		defer permit.Release()
		opDone <- runner.InstallApp(context.Background(), tracker, fakeXcrun, ios.Target{
			IsSimulator: true,
			UDID:        "11111111-2222-3333-4444-555555555555",
			DeviceSet:   "/tmp/ds-pg-test",
		}, "/tmp/fake.app")
	}()

	// Wait until both child and grandchild are running.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake xcrun child did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	readPID := func(p string) int {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			t.Fatalf("parse pid from %s (%q): %v", p, b, err)
		}
		return n
	}
	childPID := readPID(childPIDFile)
	grandPID := readPID(grandPIDFile)

	// Trigger Owner Stop barrier and time it.
	start := time.Now()
	if err := gate.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("gate.Revoke: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("gate.Revoke took %s, want <= 500ms", elapsed)
	}

	// Immediately after Revoke returns, BOTH child and grandchild MUST be dead.
	// Allow a brief kernel reap settle for grandchild (orphan reaped by launchd/init),
	// verifying ESRCH without any long wait.
	waitDead := func(label string, pid int) {
		deadDeadline := time.Now().Add(200 * time.Millisecond)
		for {
			err := unix.Kill(pid, 0)
			if err == unix.ESRCH {
				return
			}
			if time.Now().After(deadDeadline) {
				t.Fatalf("%s pid %d still alive after Revoke returned (err=%v)", label, pid, err)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	waitDead("child", childPID)
	waitDead("grandchild", grandPID)

	if err := <-opDone; err == nil || envelope.As(err).Code != envelope.CodePreempted {
		t.Fatalf("aborted op returned %v, want preempted", err)
	}

	// Post-barrier call MUST fail closed without starting a child.
	if err := runner.InstallApp(context.Background(), tracker, fakeXcrun, ios.Target{
		IsSimulator: true,
		UDID:        "11111111-2222-3333-4444-555555555555",
		DeviceSet:   "/tmp/ds-pg-test",
	}, "/tmp/fake.app"); err == nil || envelope.As(err).Code != envelope.CodePreempted {
		t.Fatalf("post-barrier InstallApp = %v, want preempted", err)
	}
}

// TestParseSimctlListAppsOpenStepMultiline verifies ParseSimctlListApps handles
// Apple's real OpenStep ASCII plist formatting (multiline `key =\n {`, braces
// inside quoted strings, arrays, data literals, comments).
func TestParseSimctlListAppsOpenStepMultiline(t *testing.T) {
	raw := `/* real simctl listapps format */
{
    "com.loaful.deviceslot.i1probe" =     {
        ApplicationType = User;
        Bundle = "file:///tmp/ds-sim/{brace}/I1Probe.app/";
        CFBundleDisplayName = "I1 Probe";
        CFBundleIdentifier = "com.loaful.deviceslot.i1probe";
        CFBundleVersion = 1;
        GroupContainers =         {
        };
        Entitlements = ( "a", "b" );
        RawData = <deadbeef>;
    };
    "com.apple.Preferences" =     {
        ApplicationType = System;
        CFBundleName = "Settings";
        CFBundleIdentifier = "com.apple.Preferences";
    };
}
`
	apps := ios.ParseSimctlListApps([]byte(raw))
	if len(apps) != 2 {
		t.Fatalf("ParseSimctlListApps got %d apps, want 2: %+v", len(apps), apps)
	}
	if apps[0].BundleID != "com.apple.Preferences" || apps[0].Name != "Settings" {
		t.Fatalf("apps[0] = %+v", apps[0])
	}
	if apps[1].BundleID != "com.loaful.deviceslot.i1probe" || apps[1].Name != "I1 Probe" || apps[1].Version != "1" || apps[1].AppType != "User" {
		t.Fatalf("apps[1] = %+v", apps[1])
	}
}

type failingReader struct {
	prefix []byte
	sent   bool
	err    error
}

func (f *failingReader) Read(p []byte) (int, error) {
	if !f.sent && len(f.prefix) > 0 {
		f.sent = true
		n := copy(p, f.prefix)
		return n, nil
	}
	return 0, f.err
}

// TestS33SimulatorPushFileAtomicOnMidStreamError verifies S3-3: a simulator
// PushFile writes to a sibling temporary file inside os.Root and renames it
// only after full copy + cap check + close + active check succeed, leaving any
// pre-existing destination intact and cleaning up temp files on error.
func TestS33SimulatorPushFileAtomicOnMidStreamError(t *testing.T) {
	tmp := t.TempDir()
	containerDir := filepath.Join(tmp, "container")
	docsDir := filepath.Join(containerDir, "Documents")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(docsDir, "existing.txt")
	if err := os.WriteFile(targetFile, []byte("original-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeXcrun := filepath.Join(tmp, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' %q
`, containerDir)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	runner := ios.Runner{Environ: []string{"PATH=/usr/bin:/bin"}}
	tracker := ios.NewProcessTracker()
	simTarget := ios.Target{
		IsSimulator: true,
		UDID:        "11111111-2222-3333-4444-555555555555",
		DeviceSet:   "/tmp/ds-s33-set",
	}

	// Case 1: Mid-stream read error must preserve original file and clean temp.
	_, err := runner.PushFile(context.Background(), tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/existing.txt", tmp, &failingReader{
		prefix: []byte("partial"),
		err:    errors.New("broken stream"),
	}, 1024)
	if err == nil {
		t.Fatal("expected error from mid-stream read failure")
	}
	got, rerr := os.ReadFile(targetFile)
	if rerr != nil || string(got) != "original-content" {
		t.Fatalf("existing file clobbered after read error: (%q, %v)", got, rerr)
	}
	if ents, _ := os.ReadDir(docsDir); len(ents) != 1 || ents[0].Name() != "existing.txt" {
		t.Fatalf("leftover temp files in Documents: %v", ents)
	}

	// Case 2: Size-cap overflow must preserve original file and clean temp.
	_, err = runner.PushFile(context.Background(), tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/existing.txt", tmp, strings.NewReader("0123456789"), 4)
	if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("expected invalid_input on size cap overflow, got %v", err)
	}
	got, rerr = os.ReadFile(targetFile)
	if rerr != nil || string(got) != "original-content" {
		t.Fatalf("existing file clobbered after size cap error: (%q, %v)", got, rerr)
	}
	if ents, _ := os.ReadDir(docsDir); len(ents) != 1 || ents[0].Name() != "existing.txt" {
		t.Fatalf("leftover temp files after size cap error: %v", ents)
	}

	// Case 3 (S3-3 Round 2): Successful push over an existing 0600 file MUST
	// preserve 0600 permissions rather than widening to 0644.
	if err := os.Chmod(targetFile, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := runner.PushFile(context.Background(), tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/existing.txt", tmp, strings.NewReader("updated-secret"), 1024); err != nil || n != 14 {
		t.Fatalf("PushFile over 0600 target = (%d, %v)", n, err)
	}
	got, rerr = os.ReadFile(targetFile)
	if rerr != nil || string(got) != "updated-secret" {
		t.Fatalf("updated 0600 target content = (%q, %v)", got, rerr)
	}
	st, serr := os.Stat(targetFile)
	if serr != nil {
		t.Fatal(serr)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("PushFile widened existing 0600 destination to %#o", st.Mode().Perm())
	}
	if ents, _ := os.ReadDir(docsDir); len(ents) != 1 || ents[0].Name() != "existing.txt" {
		t.Fatalf("leftover temp files after 0600 push: %v", ents)
	}
	_ = io.EOF
}

func TestPullFileBoundsAndPhysicalDirectoryCleanup(t *testing.T) {
	tmp := t.TempDir()
	simContainer := filepath.Join(tmp, "sim-container")
	if err := os.MkdirAll(filepath.Join(simContainer, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(tmp, "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("DO-NOT-LEAK"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Sparse file 1 byte past the 256 MiB pull cap (uses zero disk blocks).
	hugeSimFile := filepath.Join(simContainer, "Documents", "huge.bin")
	hf, err := os.Create(hugeSimFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := hf.Truncate((256 << 20) + 1); err != nil {
		_ = hf.Close()
		t.Fatal(err)
	}
	if err := hf.Close(); err != nil {
		t.Fatal(err)
	}

	fakeXcrun := filepath.Join(tmp, "xcrun")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  printf '%%s\n' %q
  exit 0
fi
dest=""
prev=""
for a in "$@"; do
  if [ "$prev" = "--destination" ]; then dest="$a"; fi
  prev="$a"
done
case "${FAKE_PULL_MODE:-dir}" in
  dir)
    mkdir -p "$dest/nested"
    printf 'leaked-dir-file' > "$dest/nested/item.txt"
    ;;
  symlink)
    ln -s %q "$dest"
    ;;
  oversized)
    dd if=/dev/zero bs=1 seek=268435456 count=1 of="$dest" 2>/dev/null
    ;;
esac
echo '{"info":{"outcome":"success"},"result":{}}'
`, simContainer, outsideFile)
	if err := os.WriteFile(fakeXcrun, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	baseEnv := []string{"PATH=/usr/bin:/bin"}
	tracker := ios.NewProcessTracker()
	ctx := context.Background()
	simTarget := ios.Target{
		IsSimulator: true,
		UDID:        "11111111-2222-3333-4444-555555555555",
		DeviceSet:   "/tmp/ds-pull-bounds-set",
	}
	physTarget := ios.Target{
		IsSimulator:  false,
		CoreDeviceID: "CORE-DEV-PULL-1",
	}

	t.Run("physical_pull_directory_rejected_and_temp_dir_removed", func(t *testing.T) {
		stagingDir := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runner := ios.Runner{Environ: append(append([]string(nil), baseEnv...), "FAKE_PULL_MODE=dir")}
		var out bytes.Buffer
		_, err := runner.PullFile(ctx, tracker, fakeXcrun, physTarget, "com.example.demo", "Documents", stagingDir, &out)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("PullFile(dir) = %v, want invalid_input", err)
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("PullFile(dir) err = %q, want 'not a regular file'", err.Error())
		}
		if ents, _ := os.ReadDir(stagingDir); len(ents) != 0 {
			t.Fatalf("PullFile(dir) leaked entries in stagingDir: %v", ents)
		}
	})

	t.Run("physical_pull_symlink_rejected_and_cleaned", func(t *testing.T) {
		stagingDir := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runner := ios.Runner{Environ: append(append([]string(nil), baseEnv...), "FAKE_PULL_MODE=symlink")}
		var out bytes.Buffer
		_, err := runner.PullFile(ctx, tracker, fakeXcrun, physTarget, "com.example.demo", "Documents/link", stagingDir, &out)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("PullFile(symlink) = %v, want invalid_input", err)
		}
		if out.Len() != 0 {
			t.Fatalf("PullFile(symlink) wrote %d bytes to out", out.Len())
		}
		if ents, _ := os.ReadDir(stagingDir); len(ents) != 0 {
			t.Fatalf("PullFile(symlink) leaked entries in stagingDir: %v", ents)
		}
	})

	t.Run("simulator_pull_rejects_oversized_file", func(t *testing.T) {
		runner := ios.Runner{Environ: baseEnv}
		var out bytes.Buffer
		_, err := runner.PullFile(ctx, tracker, fakeXcrun, simTarget, "com.example.demo", "Documents/huge.bin", tmp, &out)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("sim PullFile(oversized) = %v, want invalid_input", err)
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("sim PullFile(oversized) err = %q, want cap exceeded", err.Error())
		}
		if out.Len() != 0 {
			t.Fatalf("sim PullFile(oversized) wrote %d bytes to out", out.Len())
		}
	})

	t.Run("physical_pull_rejects_oversized_file_and_cleans_up", func(t *testing.T) {
		stagingDir := filepath.Join(t.TempDir(), "stage")
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			t.Fatal(err)
		}
		runner := ios.Runner{Environ: append(append([]string(nil), baseEnv...), "FAKE_PULL_MODE=oversized")}
		var out bytes.Buffer
		_, err := runner.PullFile(ctx, tracker, fakeXcrun, physTarget, "com.example.demo", "Documents/huge.bin", stagingDir, &out)
		if err == nil || envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("phys PullFile(oversized) = %v, want invalid_input", err)
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("phys PullFile(oversized) err = %q, want cap exceeded", err.Error())
		}
		if out.Len() != 0 {
			t.Fatalf("phys PullFile(oversized) wrote %d bytes to out", out.Len())
		}
		if ents, _ := os.ReadDir(stagingDir); len(ents) != 0 {
			t.Fatalf("phys PullFile(oversized) leaked entries in stagingDir: %v", ents)
		}
	})
}
