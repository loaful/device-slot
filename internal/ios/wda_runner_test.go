package ios

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
)

func TestBuildXCTestConfigurationPlistAndXCTestRunPatch(t *testing.T) {
	raw, err := BuildXCTestConfigurationPlist("/tmp/WebDriverAgentRunner-Runner.app/PlugIns/WebDriverAgentRunner.xctest", "WebDriverAgentRunner")
	if err != nil {
		t.Fatalf("BuildXCTestConfigurationPlist: %v", err)
	}
	if !strings.HasPrefix(string(raw), "bplist00") {
		t.Fatalf("expected bplist00 magic prefix, got %q", string(raw[:min(8, len(raw))]))
	}
	// On macOS, validate the generated binary plist with Apple's plutil -lint!
	if runtime.GOOS == "darwin" {
		if plutil, err := exec.LookPath("plutil"); err == nil {
			p := filepath.Join(t.TempDir(), "test.xctestconfiguration")
			if err := os.WriteFile(p, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(plutil, "-lint", p).CombinedOutput()
			if err != nil {
				t.Fatalf("plutil -lint failed: %v\n%s", err, string(out))
			}
		}
	}

	// Test per-lease .xctestrun env injection and __TESTROOT__ expansion.
	dir := t.TempDir()
	srcRun := filepath.Join(dir, "WebDriverAgentRunner.xctestrun")
	dstRun := filepath.Join(t.TempDir(), "lease.xctestrun")
	sampleXML := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>WebDriverAgentRunner</key><dict>
<key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string>
<key>EnvironmentVariables</key><dict>
	<key>USE_PORT</key><string></string>
	<key>MJPEG_SERVER_PORT</key><string></string>
	<key>UPGRADE_TIMESTAMP</key><string></string>
</dict></dict></dict></plist>`
	if err := os.WriteFile(srcRun, []byte(sampleXML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePerLeaseXCTestRun(srcRun, dstRun, map[string]string{
		"USE_PORT":          "8100",
		"MJPEG_SERVER_PORT": "9100",
		"UPGRADE_TIMESTAMP": "ds-token-xyz",
		"USE_IP":            "127.0.0.1",
	}); err != nil {
		t.Fatalf("WritePerLeaseXCTestRun: %v", err)
	}
	got, err := os.ReadFile(dstRun)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if strings.Contains(s, "__TESTROOT__") {
		t.Fatalf("unexpanded __TESTROOT__ remained:\n%s", s)
	}
	for _, want := range []string{
		"<string>" + dir + "/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string>",
		"<key>USE_PORT</key><string>8100</string>",
		"<key>MJPEG_SERVER_PORT</key><string>9100</string>",
		"<key>UPGRADE_TIMESTAMP</key><string>ds-token-xyz</string>",
		"<key>USE_IP</key>",
		"<string>127.0.0.1</string>",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("patched xctestrun missing %q:\n%s", want, s)
		}
	}
}

func TestParseAndEvaluateLsofLoopbackGate(t *testing.T) {
	cases := []struct {
		name      string
		pid       int
		output    string
		wantOK    bool
		wantNonLB bool
	}{
		{
			name: "positive_both_ipv4_loopback",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv4 0x1111      0t0  TCP 127.0.0.1:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:9100 (LISTEN)\n",
			wantOK: true,
		},
		{
			name: "positive_ipv6_loopback",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv6 0x1111      0t0  TCP [::1]:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv6 0x2222      0t0  TCP [::1]:9100 (LISTEN)\n",
			wantOK: true,
		},
		{
			name:   "empty_result_fails_closed",
			pid:    30056,
			output: "",
			wantOK: false,
		},
		{
			name: "missing_mjpeg_port_fails_closed",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv4 0x1111      0t0  TCP 127.0.0.1:8100 (LISTEN)\n",
			wantOK: false,
		},
		{
			name: "wildcard_star_fails_closed",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv4 0x1111      0t0  TCP *:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:9100 (LISTEN)\n",
			wantOK:    false,
			wantNonLB: true,
		},
		{
			name: "wildcard_0000_fails_closed",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv4 0x1111      0t0  TCP 0.0.0.0:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:9100 (LISTEN)\n",
			wantOK:    false,
			wantNonLB: true,
		},
		{
			name: "lan_address_fails_closed",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv4 0x1111      0t0  TCP 192.168.1.25:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:9100 (LISTEN)\n",
			wantOK:    false,
			wantNonLB: true,
		},
		{
			name: "ipv6_wildcard_fails_closed",
			pid:  30056,
			output: "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME\n" +
				"WebDriver 30056 user    3u  IPv6 0x1111      0t0  TCP [::]:8100 (LISTEN)\n" +
				"WebDriver 30056 user    4u  IPv6 0x2222      0t0  TCP [::1]:9100 (LISTEN)\n",
			wantOK:    false,
			wantNonLB: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lns, err := ParseLsofTCPListeners(tc.pid, []byte(tc.output))
			if err != nil {
				t.Fatalf("ParseLsofTCPListeners: %v", err)
			}
			res := EvaluateLoopbackListeners(lns, 8100, 9100)
			ok := len(res.NonLoopback) == 0 && res.HasWDAPort && res.HasMJPEG
			if ok != tc.wantOK {
				t.Fatalf("ok=%v (want %v); res=%+v", ok, tc.wantOK, res)
			}
			if (len(res.NonLoopback) > 0) != tc.wantNonLB {
				t.Fatalf("nonLoopback=%v (want %v)", res.NonLoopback, tc.wantNonLB)
			}
		})
	}
}

// writeFakeSimWDAEnv creates a hermetic fake xcrun + fake lsof + fake runner
// helper process (sleep in its own process group) for testing W3/W4/W5 without
// touching CoreSimulator or real ports.
func writeFakeSimWDAEnv(t *testing.T, lsofMode string, wdaPort, mjpegPort int) (xcrunPath, lsofPath, runnerApp, dataDir, pidFile, termLog string) {
	t.Helper()
	dir := t.TempDir()
	runnerApp = filepath.Join(dir, "WebDriverAgentRunner-Runner.app")
	if err := os.MkdirAll(filepath.Join(runnerApp, "PlugIns", "WebDriverAgentRunner.xctest"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir = filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile = filepath.Join(dir, "runner.pid")
	termLog = filepath.Join(dir, "terminate.log")
	envLog := filepath.Join(dir, "launch.env")

	// Fake runner subprocess launched in its own session/PGID (modeling
	// CoreSimulator's launchd_sim spawning WebDriverAgentRunner-Runner in its
	// own process group, independent of simctl's PGID).
	fakeRunnerScript := filepath.Join(dir, "WebDriverAgentRunner-Fake")
	if err := os.WriteFile(fakeRunnerScript, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 required for hermetic fake runner session spawn: %v", err)
	}

	xcrunPath = filepath.Join(dir, "xcrun")
	xcrunScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--sdk" ]; then
  echo "%s"
  exit 0
fi
# simctl --set <dir> <subcmd> ...
sub="$4"
case "$sub" in
  install)
    exit 0
    ;;
  get_app_container)
    if [ "$7" = "app" ]; then
      echo "%s"
    else
      echo "%s"
    fi
    exit 0
    ;;
  launch)
    env | grep '^SIMCTL_CHILD_' | sort > "%s"
    rpid=$("%s" -c 'import subprocess,sys; p=subprocess.Popen([sys.argv[1]], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True); print(p.pid)' "%s")
    echo "$rpid" > "%s"
    echo "com.facebook.WebDriverAgentRunner.xctrunner: $rpid"
    exit 0
    ;;
  terminate)
    echo "$*" >> "%s"
    if [ -f "%s" ]; then
      rpid=$(cat "%s")
      kill -9 -"$rpid" "$rpid" 2>/dev/null || true
    fi
    exit 0
    ;;
esac
exit 0
`, dir, runnerApp, dataDir, envLog, pyBin, fakeRunnerScript, pidFile, termLog, pidFile, pidFile)
	if err := os.WriteFile(xcrunPath, []byte(xcrunScript), 0o755); err != nil {
		t.Fatal(err)
	}

	lsofPath = filepath.Join(dir, "lsof")
	var lsofBody string
	switch lsofMode {
	case "loopback":
		lsofBody = fmt.Sprintf(`#!/bin/sh
pid=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then pid="$2"; shift 2; continue; fi
  shift
done
echo "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME"
echo "WebDriver $pid user    3u  IPv4 0x1111      0t0  TCP 127.0.0.1:%d (LISTEN)"
echo "WebDriver $pid user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:%d (LISTEN)"
exit 0
`, wdaPort, mjpegPort)
	case "wildcard":
		lsofBody = fmt.Sprintf(`#!/bin/sh
pid=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then pid="$2"; shift 2; continue; fi
  shift
done
echo "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME"
echo "WebDriver $pid user    3u  IPv4 0x1111      0t0  TCP *:%d (LISTEN)"
echo "WebDriver $pid user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:%d (LISTEN)"
exit 0
`, wdaPort, mjpegPort)
	case "empty":
		lsofBody = "#!/bin/sh\nexit 1\n"
	default:
		t.Fatalf("unknown lsofMode %q", lsofMode)
	}
	if err := os.WriteFile(lsofPath, []byte(lsofBody), 0o755); err != nil {
		t.Fatal(err)
	}
	return xcrunPath, lsofPath, runnerApp, dataDir, pidFile, termLog
}

func readPIDFile(t *testing.T, p string) int {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read pid file %s: %v", p, err)
	}
	var pid int
	_, _ = fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &pid)
	return pid
}

// TestMatrixW5LoopbackGateKillsWildcardAndEmptyRunner verifies matrix row W5:
// a runner reporting a wildcard listen OR an empty lsof result is killed and
// fails closed with not_loopback (degrading the device to CLI-only).
func TestMatrixW5LoopbackGateKillsWildcardAndEmptyRunner(t *testing.T) {
	for _, mode := range []string{"wildcard", "empty"} {
		t.Run(mode, func(t *testing.T) {
			xcrunPath, lsofPath, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, mode, 18100, 19100)
			gate := session.NewGate(nil)
			_, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
				Target: Target{
					IsSimulator: true,
					UDID:        "SIM-W5-TEST-0001",
					DeviceSet:   t.TempDir(),
				},
				StateDir:       t.TempDir(),
				LeaseID:        "sl-w5-" + mode,
				Fence:          1,
				RunnerAppPath:  runnerApp,
				WDAPort:        18100,
				MJPEGPort:      19100,
				XcrunPath:      xcrunPath,
				LsofPath:       lsofPath,
				StartupTimeout: 600 * time.Millisecond,
				Gate:           gate,
			}, func(context.Context, string) (bool, error) {
				t.Error("status probe must NOT run when loopback gate fails")
				return false, nil
			})
			if err == nil {
				t.Fatalf("mode %s: expected failure, got nil", mode)
			}
			var fe *WDAFailureError
			if !errors.As(err, &fe) || fe.Reason != WDAFailureNotLoopback {
				t.Fatalf("mode %s: err = %v, want WDAFailureNotLoopback", mode, err)
			}
			rpid := readPIDFile(t, pidFile)
			if pidAlive(rpid) {
				_ = syscall.Kill(rpid, syscall.SIGKILL)
				t.Fatalf("mode %s: fake runner pid %d survived loopback gate refusal", mode, rpid)
			}
		})
	}
}

// TestMatrixW4NoSurvivingRunnerAndStalePortMismatch verifies matrix row W4:
//   - Owner Stop, normal release/expiry, and crash-restart reap leave zero
//     surviving runner processes and zero listeners.
//   - A stale runner on a fixed port returns udid_mismatch and never attaches cross-lease.
func TestMatrixW4NoSurvivingRunnerAndStalePortMismatch(t *testing.T) {
	t.Run("stop_and_post_barrier_cleanup_kills_runner", func(t *testing.T) {
		xcrunPath, lsofPath, runnerApp, _, pidFile, termLog := writeFakeSimWDAEnv(t, "loopback", 18101, 19101)
		stateDir := t.TempDir()
		gate := session.NewGate(nil)
		h, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target: Target{
				IsSimulator: true,
				UDID:        "SIM-W4-STOP-0001",
				DeviceSet:   t.TempDir(),
			},
			StateDir:       stateDir,
			LeaseID:        "sl-w4-stop",
			Fence:          2,
			RunnerAppPath:  runnerApp,
			WDAPort:        18101,
			MJPEGPort:      19101,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 3 * time.Second,
			Gate:           gate,
		}, func(_ context.Context, tok string) (bool, error) {
			if tok == "" {
				return false, errors.New("missing token")
			}
			return true, nil
		})
		if err != nil {
			t.Fatalf("StartWDARunner: %v", err)
		}
		if err := h.PublishScreenReady(nil); err != nil {
			t.Fatalf("PublishScreenReady: %v", err)
		}
		rpid := readPIDFile(t, pidFile)
		if !pidAlive(rpid) {
			t.Fatalf("expected fake runner pid %d alive before Stop", rpid)
		}

		// Verify simulator launch received USE_IP=127.0.0.1, fixed ports, and UPGRADE_TIMESTAMP.
		envBytes, err := os.ReadFile(filepath.Join(filepath.Dir(xcrunPath), "launch.env"))
		if err != nil {
			t.Fatalf("read launch.env: %v", err)
		}
		envStr := string(envBytes)
		for _, want := range []string{
			"SIMCTL_CHILD_USE_IP=127.0.0.1",
			"SIMCTL_CHILD_USE_PORT=18101",
			"SIMCTL_CHILD_MJPEG_SERVER_PORT=19101",
			"SIMCTL_CHILD_UPGRADE_TIMESTAMP=" + h.LeaseToken(),
		} {
			if !strings.Contains(envStr, want) {
				t.Fatalf("launch.env missing %q:\n%s", want, envStr)
			}
		}

		// Owner Stop kills and joins the runner INSIDE the barrier (<= 500ms).
		t0 := time.Now()
		if err := gate.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("gate.Revoke: %v", err)
		}
		if dur := time.Since(t0); dur > 500*time.Millisecond {
			t.Fatalf("Owner Stop barrier took %s (> 500ms)", dur)
		}
		if pidAlive(rpid) {
			_ = syscall.Kill(rpid, syscall.SIGKILL)
			t.Fatalf("runner pid %d survived Owner Stop barrier", rpid)
		}
		// Post-barrier terminate must NOT have run inside the barrier yet.
		if _, err := os.Stat(termLog); !os.IsNotExist(err) {
			t.Fatalf("in-device terminate ran inside barrier instead of WaitCleanup")
		}
		// Post-barrier WaitCleanup terminates in-device app and removes journal.
		h.WaitCleanup()
		if _, err := os.Stat(termLog); err != nil {
			t.Fatalf("expected post-barrier terminate log after WaitCleanup: %v", err)
		}
		entries, _ := os.ReadDir(WDARunnerJournalDir(stateDir))
		if len(entries) != 0 {
			t.Fatalf("expected 0 remaining runner journals, got %d", len(entries))
		}
	})

	t.Run("stale_runner_on_fixed_port_returns_udid_mismatch", func(t *testing.T) {
		xcrunPath, lsofPath, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, "loopback", 18102, 19102)
		gate := session.NewGate(nil)
		_, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target: Target{
				IsSimulator: true,
				UDID:        "SIM-W4-MISMATCH",
				DeviceSet:   t.TempDir(),
			},
			StateDir:       t.TempDir(),
			LeaseID:        "sl-w4-stale",
			Fence:          3,
			RunnerAppPath:  runnerApp,
			WDAPort:        18102,
			MJPEGPort:      19102,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 2 * time.Second,
			Gate:           gate,
		}, func(context.Context, string) (bool, error) {
			return false, &WDAFailureError{Reason: WDAFailureUDIDMismatch, Detail: "stale runner token mismatch"}
		})
		var fe *WDAFailureError
		if !errors.As(err, &fe) || fe.Reason != WDAFailureUDIDMismatch {
			t.Fatalf("stale port err = %v, want udid_mismatch", err)
		}
		rpid := readPIDFile(t, pidFile)
		if pidAlive(rpid) {
			_ = syscall.Kill(rpid, syscall.SIGKILL)
			t.Fatalf("runner pid %d survived udid_mismatch failure", rpid)
		}
	})

	t.Run("crash_restart_reap_kills_orphan_listener", func(t *testing.T) {
		// Start a real orphan child process holding a loopback TCP port to simulate
		// a Provider host process dying with SIGKILL while WDA was running.
		pythonBin, err := exec.LookPath("python3")
		if err != nil {
			t.Skip("python3 required for orphan listener process")
		}
		stateDir := t.TempDir()
		portFile := filepath.Join(t.TempDir(), "orphan.port")
		orphanCmd := exec.Command(pythonBin, "-c", fmt.Sprintf(
			`import socket,time,sys
s=socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(('127.0.0.1', 0))
s.listen(1)
open(%q, 'w').write(str(s.getsockname()[1]))
time.sleep(60)
`, portFile), "WebDriverAgentRunner-OrphanMarker")
		orphanCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := orphanCmd.Start(); err != nil {
			t.Fatalf("start orphan listener: %v", err)
		}
		orphanPID := orphanCmd.Process.Pid
		t.Cleanup(func() {
			_ = syscall.Kill(-orphanPID, syscall.SIGKILL)
			_ = orphanCmd.Wait()
		})

		// Wait for orphan to bind its loopback port.
		var port int
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(portFile); err == nil && len(b) > 0 {
				_, _ = fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &port)
				if port > 0 {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if port == 0 {
			t.Fatal("orphan listener did not bind port in time")
		}
		// Verify port is currently listening.
		c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
		if err != nil {
			t.Fatalf("expected orphan port %d listening: %v", port, err)
		}
		_ = c.Close()

		// Persist journal pointing at a dead host PID (simulating crash).
		jdir := WDARunnerJournalDir(stateDir)
		if err := os.MkdirAll(jdir, 0o700); err != nil {
			t.Fatal(err)
		}
		jbytes, _ := json.Marshal(WDARunnerJournal{
			LeaseID:     "sl-crashed",
			Fence:       9,
			IsSimulator: true,
			UDID:        "SIM-CRASH-0001",
			DeviceSet:   t.TempDir(),
			BundleID:    DefaultWDARunnerBundleID,
			HostPID:     999999, // dead host
			RunnerPID:   orphanPID,
			RunnerPGID:  orphanPID,
			ExpectedCmd: "WebDriverAgentRunner-OrphanMarker",
			CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(jdir, "wda-sl-crashed-9.json"), jbytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Reap orphan runner as on restart.
		reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, "", func(int) bool { return false })
		if err != nil {
			t.Fatalf("ReapOrphanWDARunners: %v", err)
		}
		if reaped != 1 {
			t.Fatalf("reaped = %d, want 1", reaped)
		}
		// Reap zombie in this test parent so pidAlive reflects exit.
		_ = orphanCmd.Wait()
		if pidAlive(orphanPID) {
			t.Fatalf("orphan runner pid %d survived crash-restart reap", orphanPID)
		}
		if c2, derr := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); derr == nil {
			_ = c2.Close()
			t.Fatalf("orphan port %d still listening after crash-restart reap", port)
		}
	})
}

// TestMatrixW3RunnerStopDuringStartupAndNoLateScreenReady verifies the W3
// runner startup/verification Stop invariant: Owner Stop during startup or
// verification kills and joins the runner inside the barrier, and a late
// verification completion can NEVER publish screen-ready.
func TestMatrixW3RunnerStopDuringStartupAndNoLateScreenReady(t *testing.T) {
	xcrunPath, lsofPath, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, "loopback", 18103, 19103)
	gate := session.NewGate(nil)

	inProbe := make(chan struct{})
	releaseProbe := make(chan struct{})
	var published atomic.Bool

	var wg sync.WaitGroup
	var startErr error
	var runnerHandle *WDARunner
	wg.Add(1)
	go func() {
		defer wg.Done()
		h, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target: Target{
				IsSimulator: true,
				UDID:        "SIM-W3-STARTUP",
				DeviceSet:   t.TempDir(),
			},
			StateDir:       t.TempDir(),
			LeaseID:        "sl-w3-start",
			Fence:          4,
			RunnerAppPath:  runnerApp,
			WDAPort:        18103,
			MJPEGPort:      19103,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 5 * time.Second,
			Gate:           gate,
		}, func(ctx context.Context, _ string) (bool, error) {
			select {
			case <-inProbe:
			default:
				close(inProbe)
			}
			select {
			case <-releaseProbe:
				return true, nil
			case <-ctx.Done():
				return false, ctx.Err()
			}
		})
		runnerHandle = h
		startErr = err
		if h != nil {
			_ = h.PublishScreenReady(func() { published.Store(true) })
		}
	}()

	<-inProbe
	t0 := time.Now()
	if err := gate.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("gate.Revoke during verification: %v", err)
	}
	if dur := time.Since(t0); dur > 500*time.Millisecond {
		t.Fatalf("Stop during verification took %s (> 500ms)", dur)
	}
	close(releaseProbe)
	wg.Wait()

	if startErr == nil {
		t.Fatal("expected StartWDARunner to fail when stopped during verification")
	}
	if published.Load() {
		t.Fatal("late verification published screen-ready after Owner Stop")
	}
	if runnerHandle != nil && runnerHandle.ScreenReady() {
		t.Fatal("ScreenReady is true after Owner Stop")
	}
	rpid := readPIDFile(t, pidFile)
	if pidAlive(rpid) {
		_ = syscall.Kill(rpid, syscall.SIGKILL)
		t.Fatalf("runner pid %d survived Stop during verification", rpid)
	}

	// Also prove PublishScreenReady directly refuses after Stop even if called on a live handle.
	gate2 := session.NewGate(nil)
	h2, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
		Target:         Target{IsSimulator: true, UDID: "SIM-W3-LATE", DeviceSet: t.TempDir()},
		StateDir:       t.TempDir(),
		LeaseID:        "sl-w3-late",
		Fence:          5,
		RunnerAppPath:  runnerApp,
		WDAPort:        18103,
		MJPEGPort:      19103,
		XcrunPath:      xcrunPath,
		LsofPath:       lsofPath,
		StartupTimeout: 3 * time.Second,
		Gate:           gate2,
	}, func(context.Context, string) (bool, error) { return true, nil })
	if err != nil {
		t.Fatalf("StartWDARunner h2: %v", err)
	}
	_ = gate2.Revoke(envelope.CodePreempted)
	var lateCalled atomic.Bool
	if perr := h2.PublishScreenReady(func() { lateCalled.Store(true) }); perr == nil {
		t.Fatal("PublishScreenReady succeeded after gate.Revoke")
	}
	if lateCalled.Load() || h2.ScreenReady() {
		t.Fatal("onReady callback executed after Owner Stop")
	}
	h2.WaitCleanup()
}

func TestPhysicalXcodebuildRunnerStopKillsProcessGroupAndTerminatesPostBarrier(t *testing.T) {
	dir := t.TempDir()
	stageDir := t.TempDir()
	stateDir := t.TempDir()
	srcRun := filepath.Join(dir, "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun")
	if err := os.WriteFile(srcRun, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>WebDriverAgentRunner</key><dict>
<key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string>
<key>EnvironmentVariables</key><dict>
	<key>USE_PORT</key><string></string>
	<key>MJPEG_SERVER_PORT</key><string></string>
	<key>UPGRADE_TIMESTAMP</key><string></string>
</dict></dict></dict></plist>`), 0o600); err != nil {
		t.Fatal(err)
	}

	childPIDFile := filepath.Join(dir, "grandchild.pid")
	xcodebuildPath := filepath.Join(dir, "xcodebuild")
	if err := os.WriteFile(xcodebuildPath, []byte(fmt.Sprintf(`#!/bin/sh
sleep 60 &
echo $! > "%s"
wait
`, childPIDFile)), 0o755); err != nil {
		t.Fatal(err)
	}

	termLog := filepath.Join(dir, "devicectl_term.log")
	xcrunPath := filepath.Join(dir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = "devicectl" ] && [ "$3" = "info" ] && [ "$4" = "processes" ]; then
  echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":4321,"bundleIdentifier":"com.loaful.device-slot.wda.team123456.xctrunner","executable":"file:///var/containers/Bundle/Application/X/WebDriverAgentRunner-Runner.app/WebDriverAgentRunner-Runner"}]}}'
  exit 0
fi
if [ "$1" = "devicectl" ] && [ "$3" = "process" ] && [ "$4" = "terminate" ]; then
  echo "$*" >> "%s"
  echo '{"info":{"outcome":"success"}}'
  exit 0
fi
exit 0
`, termLog)), 0o755); err != nil {
		t.Fatal(err)
	}

	gate := session.NewGate(nil)
	h, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
		Target: Target{
			IsSimulator:  false,
			UDID:         "00008130-001A2B3C4D5E6F7A",
			CoreDeviceID: "CD-PHYS-0001",
		},
		StateDir:       stateDir,
		StagingDir:     stageDir,
		LeaseID:        "sl-phys-w3",
		Fence:          7,
		XCTestRunPath:  srcRun,
		BundleID:       "com.loaful.device-slot.wda.team123456.xctrunner",
		WDAPort:        8100,
		MJPEGPort:      9100,
		XcrunPath:      xcrunPath,
		XcodebuildPath: xcodebuildPath,
		StartupTimeout: 3 * time.Second,
		Gate:           gate,
	}, func(context.Context, string) (bool, error) {
		// Wait until fake xcodebuild has spawned its grandchild.
		if _, serr := os.Stat(childPIDFile); serr != nil {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("StartWDARunner physical: %v", err)
	}
	xbPID := h.RunnerPID()
	gcPID := readPIDFile(t, childPIDFile)
	if !pidAlive(xbPID) || !pidAlive(gcPID) {
		t.Fatalf("expected xcodebuild(%d) and grandchild(%d) alive before Stop", xbPID, gcPID)
	}

	t0 := time.Now()
	if err := gate.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("gate.Revoke physical: %v", err)
	}
	if dur := time.Since(t0); dur > 500*time.Millisecond {
		t.Fatalf("physical Stop barrier took %s (> 500ms)", dur)
	}
	if pidAlive(xbPID) || pidAlive(gcPID) {
		_ = syscall.Kill(-xbPID, syscall.SIGKILL)
		t.Fatalf("process group survived Stop: xcodebuild=%v grandchild=%v", pidAlive(xbPID), pidAlive(gcPID))
	}
	if _, err := os.Stat(termLog); !os.IsNotExist(err) {
		t.Fatal("post-barrier devicectl terminate ran inside barrier")
	}

	h.WaitCleanup()
	tb, err := os.ReadFile(termLog)
	if err != nil {
		t.Fatalf("expected post-barrier devicectl terminate call: %v", err)
	}
	if !strings.Contains(string(tb), "--pid 4321") {
		t.Fatalf("devicectl terminate args = %q, want --pid 4321", string(tb))
	}
}
