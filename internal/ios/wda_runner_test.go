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
				StartupTimeout: 2500 * time.Millisecond,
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
	copiedXCTestRun := filepath.Join(dir, "observed.xctestrun")
	xcodebuildPath := filepath.Join(dir, "xcodebuild")
	if err := os.WriteFile(xcodebuildPath, []byte(fmt.Sprintf(`#!/bin/sh
prev=""
for arg in "$@"; do
  if [ "$prev" = "-xctestrun" ]; then
    cp "$arg" "%s"
  fi
  prev="$arg"
done
sleep 60 &
echo $! > "%s"
wait
`, copiedXCTestRun, childPIDFile)), 0o755); err != nil {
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
	// Verify per-lease physical .xctestrun explicitly binds loopback (S1-6).
	xrunRaw, err := os.ReadFile(copiedXCTestRun)
	if err != nil {
		t.Fatalf("read observed physical .xctestrun: %v", err)
	}
	xrunStr := string(xrunRaw)
	for _, want := range []string{
		"<key>USE_IP</key>",
		"<string>127.0.0.1</string>",
		"<key>USE_PORT</key><string>8100</string>",
		"<key>MJPEG_SERVER_PORT</key><string>9100</string>",
		"<key>UPGRADE_TIMESTAMP</key><string>" + h.LeaseToken() + "</string>",
	} {
		if !strings.Contains(xrunStr, want) {
			t.Fatalf("physical .xctestrun missing %q:\n%s", want, xrunStr)
		}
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

// TestRegressionS1_1HeldSimctlLaunchStopKillsIndependentRunnerBeforeRevokeReturns
// proves S1-1 and S1-2: if Owner Stop arrives after CoreSimulator spawned the
// independent runner process but before `simctl launch` printed its PID,
// (a) the write-ahead pending journal is already on disk before spawn, and
// (b) Gate.Revoke kills the independent runner BEFORE Revoke returns (without
// relying on post-barrier WaitCleanup).
func TestRegressionS1_1HeldSimctlLaunchStopKillsIndependentRunnerBeforeRevokeReturns(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	runnerApp := filepath.Join(dir, "WebDriverAgentRunner-Runner.app")
	if err := os.MkdirAll(filepath.Join(runnerApp, "PlugIns", "WebDriverAgentRunner.xctest"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "held_runner.pid")
	spawnedMarker := filepath.Join(dir, "spawned.ready")
	fakeRunner := filepath.Join(dir, "WebDriverAgentRunner-Held")
	if err := os.WriteFile(fakeRunner, []byte("#!/bin/sh\n[ -z \"$FIRST_RUN\" ] || exit 0\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 required: %v", err)
	}
	xcrunPath := filepath.Join(dir, "xcrun")
	xcrunScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--sdk" ]; then
  echo "%s"
  exit 0
fi
sub="$4"
case "$sub" in
  install) exit 0 ;;
  get_app_container)
    if [ "$7" = "app" ]; then echo "%s"; else echo "%s"; fi
    exit 0 ;;
  launch)
    rpid=$("%s" -c 'import subprocess,sys; p=subprocess.Popen([sys.argv[1]], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True); print(p.pid)' "%s")
    echo "$rpid" > "%s"
    touch "%s"
    # Hold BEFORE printing PID line to stdout.
    sleep 60
    exit 0 ;;
  terminate)
    if [ -f "%s" ]; then
      rpid=$(cat "%s")
      kill -9 -"$rpid" "$rpid" 2>/dev/null || true
      i=0
      while kill -0 "$rpid" 2>/dev/null && [ $i -lt 20 ]; do
        sleep 0.01
        i=$((i+1))
      done
    fi
    exit 0 ;;
esac
exit 0
`, dir, runnerApp, dataDir, pyBin, fakeRunner, pidFile, spawnedMarker, pidFile, pidFile)
	if err := os.WriteFile(xcrunPath, []byte(xcrunScript), 0o755); err != nil {
		t.Fatal(err)
	}
	lsofPath := filepath.Join(dir, "lsof")
	if err := os.WriteFile(lsofPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// macOS holds back the first run of a new program while it asks Apple about
	// it, for 3 s when there is no answer. The times below are not about that.
	for _, p := range []string{fakeRunner, xcrunPath, lsofPath} {
		cmd := exec.Command(p)
		cmd.Env = append(os.Environ(), "FIRST_RUN=1")
		_ = cmd.Run()
	}

	gate := session.NewGate(nil)
	startDone := make(chan error, 1)
	go func() {
		_, serr := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target:         Target{IsSimulator: true, UDID: "SIM-HELD-0001", DeviceSet: t.TempDir()},
			StateDir:       stateDir,
			LeaseID:        "sl-held-s1",
			Fence:          11,
			RunnerAppPath:  runnerApp,
			WDAPort:        18111,
			MJPEGPort:      19111,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 5 * time.Second,
			Gate:           gate,
		}, func(context.Context, string) (bool, error) {
			return true, nil
		})
		startDone <- serr
	}()

	// Wait for fake simctl to spawn the independent runner and stall before PID output.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(spawnedMarker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(spawnedMarker); err != nil {
		t.Fatal("fake simctl did not reach held launch point in time")
	}
	rpid := readPIDFile(t, pidFile)
	t.Cleanup(func() {
		if rpid > 1 {
			_ = syscall.Kill(-rpid, syscall.SIGKILL)
			_ = syscall.Kill(rpid, syscall.SIGKILL)
		}
	})
	if !pidAlive(rpid) {
		t.Fatalf("expected independent runner pid %d alive before Stop", rpid)
	}

	// S1-2 witness: write-ahead pending journal MUST already exist before simctl returns.
	jPath := filepath.Join(WDARunnerJournalDir(stateDir), "wda-sl-held-s1-11.json")
	jRaw, err := os.ReadFile(jPath)
	if err != nil {
		t.Fatalf("expected write-ahead pending journal at %s before launch returned: %v", jPath, err)
	}
	var jRec WDARunnerJournal
	if err := json.Unmarshal(jRaw, &jRec); err != nil {
		t.Fatalf("unmarshal pending journal: %v", err)
	}
	if !jRec.Pending || !jRec.IsSimulator || jRec.UDID != "SIM-HELD-0001" {
		t.Fatalf("unexpected pending journal: %+v", jRec)
	}

	// S1-1 witness: Owner Stop MUST kill the independent runner BEFORE gate.Revoke returns!
	t0 := time.Now()
	if err := gate.Revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("gate.Revoke: %v", err)
	}
	if dur := time.Since(t0); dur > 500*time.Millisecond {
		t.Fatalf("Owner Stop barrier took %s (> 500ms)", dur)
	}
	if pidAlive(rpid) {
		t.Fatalf("independent runner pid %d survived Gate.Revoke() return!", rpid)
	}
	if serr := <-startDone; serr == nil {
		t.Fatal("expected StartWDARunner to fail after Owner Stop")
	}
}

// TestRegressionS1_2JournalWriteFailureFailsClosedBeforeLaunch verifies that
// unavailable crash-recovery storage fails closed before spawning any runner
// (simulator or physical) and never reaches PublishScreenReady or deadlocks.
func TestRegressionS1_2JournalWriteFailureFailsClosedBeforeLaunch(t *testing.T) {
	badStateFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(badStateFile, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("simulator_regular_file_statedir", func(t *testing.T) {
		xcrunPath, lsofPath, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, "loopback", 18112, 19112)
		gate := session.NewGate(nil)
		h, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target:         Target{IsSimulator: true, UDID: "SIM-BAD-STATE", DeviceSet: t.TempDir()},
			StateDir:       badStateFile,
			LeaseID:        "sl-bad-state-sim",
			Fence:          1,
			RunnerAppPath:  runnerApp,
			WDAPort:        18112,
			MJPEGPort:      19112,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 2 * time.Second,
			Gate:           gate,
		}, func(context.Context, string) (bool, error) { return true, nil })
		if err == nil || h != nil {
			t.Fatalf("expected fail-closed error on unwriteable StateDir, got (%v, %v)", h, err)
		}
		if _, serr := os.Stat(pidFile); !os.IsNotExist(serr) {
			t.Fatal("simulator runner was spawned despite journal write failure")
		}
	})

	t.Run("physical_regular_file_statedir_no_spawn_no_deadlock", func(t *testing.T) {
		dir := t.TempDir()
		srcRun := filepath.Join(dir, "wda.xctestrun")
		if err := os.WriteFile(srcRun, []byte(`<plist version="1.0"><dict><key>W</key><dict><key>EnvironmentVariables</key><dict></dict></dict></dict></plist>`), 0o600); err != nil {
			t.Fatal(err)
		}
		spawnMarker := filepath.Join(dir, "xcodebuild.ran")
		xbPath := filepath.Join(dir, "xcodebuild")
		if err := os.WriteFile(xbPath, []byte(fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 0\n", spawnMarker)), 0o755); err != nil {
			t.Fatal(err)
		}
		gate := session.NewGate(nil)
		h, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target:         Target{IsSimulator: false, UDID: "00008130-001A2B3C4D5E6F7A", CoreDeviceID: "CD-BAD-STATE"},
			StateDir:       badStateFile,
			StagingDir:     t.TempDir(),
			LeaseID:        "sl-bad-state-phys",
			Fence:          1,
			XCTestRunPath:  srcRun,
			XcodebuildPath: xbPath,
			WDAPort:        8100,
			MJPEGPort:      9100,
			StartupTimeout: 2 * time.Second,
			Gate:           gate,
		}, func(context.Context, string) (bool, error) { return true, nil })
		if err == nil || h != nil {
			t.Fatalf("expected fail-closed error on unwriteable StateDir, got (%v, %v)", h, err)
		}
		if _, serr := os.Stat(spawnMarker); !os.IsNotExist(serr) {
			t.Fatal("physical xcodebuild was spawned despite journal write failure")
		}
	})

	t.Run("empty_statedir_fails_closed", func(t *testing.T) {
		_, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target: Target{IsSimulator: true, UDID: "SIM-EMPTY-STATE", DeviceSet: t.TempDir()},
		}, func(context.Context, string) (bool, error) { return true, nil })
		if envelope.As(err).Code != envelope.CodeInvalidInput {
			t.Fatalf("empty StateDir err = %v, want invalid_input", err)
		}
	})
}

// TestRegressionS1_3PhysicalCrashRecoveryReap verifies physical dead-Provider
// journals invoke checked devicectl termination and retain the journal unless
// termination is confirmed.
func TestRegressionS1_3PhysicalCrashRecoveryReap(t *testing.T) {
	writePhysJournal := func(t *testing.T, stateDir string) string {
		t.Helper()
		jdir := WDARunnerJournalDir(stateDir)
		if err := os.MkdirAll(jdir, 0o700); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(jdir, "wda-sl-phys-crash-4.json")
		raw, _ := json.Marshal(WDARunnerJournal{
			LeaseID:      "sl-phys-crash",
			Fence:        4,
			IsSimulator:  false,
			UDID:         "00008130-001A2B3C4D5E6F7A",
			CoreDeviceID: "CD-REAP-0001",
			BundleID:     "com.loaful.device-slot.wda.team123456.xctrunner",
			HostPID:      999999,
			RunnerPID:    999998,
			ExpectedCmd:  "xcodebuild",
			CreatedAt:    time.Now().UTC().Format(time.RFC3339),
		})
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("confirmed_devicectl_terminate_reaps_journal", func(t *testing.T) {
		stateDir := t.TempDir()
		jPath := writePhysJournal(t, stateDir)
		dir := t.TempDir()
		termLog := filepath.Join(dir, "term.log")
		xcrunPath := filepath.Join(dir, "xcrun")
		if err := os.WriteFile(xcrunPath, []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = "devicectl" ] && [ "$3" = "info" ] && [ "$4" = "processes" ]; then
  echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":7777,"bundleIdentifier":"com.loaful.device-slot.wda.team123456.xctrunner","executable":"file:///var/containers/Bundle/Application/X/WebDriverAgentRunner-Runner.app/WebDriverAgentRunner-Runner"}]}}'
  exit 0
fi
if [ "$1" = "devicectl" ] && [ "$3" = "process" ] && [ "$4" = "terminate" ]; then
  echo "$*" >> "%s"
  echo '{"info":{"outcome":"success"}}'
  exit 0
fi
exit 1
`, termLog)), 0o755); err != nil {
			t.Fatal(err)
		}

		reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, xcrunPath, func(int) bool { return false })
		if err != nil {
			t.Fatalf("ReapOrphanWDARunners: %v", err)
		}
		if reaped != 1 {
			t.Fatalf("reaped = %d, want 1", reaped)
		}
		if _, serr := os.Stat(jPath); !os.IsNotExist(serr) {
			t.Fatal("expected confirmed physical journal to be removed")
		}
		tb, err := os.ReadFile(termLog)
		if err != nil {
			t.Fatalf("expected devicectl terminate call: %v", err)
		}
		if !strings.Contains(string(tb), "--device CD-REAP-0001") || !strings.Contains(string(tb), "--pid 7777") {
			t.Fatalf("unexpected devicectl terminate args: %q", string(tb))
		}
	})

	t.Run("failed_devicectl_retains_journal_and_returns_error", func(t *testing.T) {
		stateDir := t.TempDir()
		jPath := writePhysJournal(t, stateDir)
		dir := t.TempDir()
		xcrunPath := filepath.Join(dir, "xcrun")
		if err := os.WriteFile(xcrunPath, []byte(`#!/bin/sh
echo '{"info":{"outcome":"failure","error":{"localizedDescription":"device disconnected"}}}'
exit 0
`), 0o755); err != nil {
			t.Fatal(err)
		}

		reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, xcrunPath, func(int) bool { return false })
		if err == nil {
			t.Fatal("expected error when devicectl cannot confirm physical termination")
		}
		if reaped != 0 {
			t.Fatalf("reaped = %d, want 0", reaped)
		}
		if _, serr := os.Stat(jPath); serr != nil {
			t.Fatalf("journal must be retained when cleanup is unconfirmed: %v", serr)
		}
	})

	t.Run("missing_xcrun_retains_physical_journal", func(t *testing.T) {
		stateDir := t.TempDir()
		jPath := writePhysJournal(t, stateDir)
		reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, "", func(int) bool { return false })
		if err == nil || reaped != 0 {
			t.Fatalf("expected (0, err) without xcrun, got (%d, %v)", reaped, err)
		}
		if _, serr := os.Stat(jPath); serr != nil {
			t.Fatalf("physical journal must be retained without xcrun: %v", serr)
		}
	})
}

// TestRegressionS1_4LsofNonZeroAndDuplicatePortsFailClosed verifies S1-4:
// an incomplete/non-zero lsof scan fails closed even if stdout contains both
// expected loopback rows, and duplicate ports are rejected.
func TestRegressionS1_4LsofNonZeroAndDuplicatePortsFailClosed(t *testing.T) {
	dir := t.TempDir()
	lsofPath := filepath.Join(dir, "lsof")
	if err := os.WriteFile(lsofPath, []byte(`#!/bin/sh
pid=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then pid="$2"; shift 2; continue; fi
  shift
done
echo "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME"
echo "WebDriver $pid user    3u  IPv4 0x1111      0t0  TCP 127.0.0.1:18104 (LISTEN)"
echo "WebDriver $pid user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:19104 (LISTEN)"
echo "lsof: WARNING: incomplete scan" >&2
exit 2
`), 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := (Runner{}).CheckLoopbackListeners(context.Background(), nil, lsofPath, os.Getpid(), 18104, 19104); err == nil {
		t.Fatal("expected non-zero lsof exit with matching rows to fail closed")
	}
	if _, err := (Runner{}).CheckLoopbackListeners(context.Background(), nil, lsofPath, os.Getpid(), 18104, 18104); envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("duplicate ports err = %v, want invalid_input", err)
	}

	// End-to-end StartWDARunner check: incomplete lsof must actually run and
	// never invoke /status probe.
	lsofRanMarker := filepath.Join(dir, "lsof.ran")
	if err := os.WriteFile(lsofPath, []byte(fmt.Sprintf(`#!/bin/sh
touch %q
pid=""
while [ $# -gt 0 ]; do
  if [ "$1" = "-p" ]; then pid="$2"; shift 2; continue; fi
  shift
done
echo "COMMAND     PID USER   FD   TYPE DEVICE SIZE/OFF NODE NAME"
echo "WebDriver $pid user    3u  IPv4 0x1111      0t0  TCP 127.0.0.1:18104 (LISTEN)"
echo "WebDriver $pid user    4u  IPv4 0x2222      0t0  TCP 127.0.0.1:19104 (LISTEN)"
echo "lsof: WARNING: incomplete scan" >&2
exit 2
`, lsofRanMarker)), 0o755); err != nil {
		t.Fatal(err)
	}
	xcrunPath, _, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, "loopback", 18104, 19104)
	gate := session.NewGate(nil)
	_, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
		Target:         Target{IsSimulator: true, UDID: "SIM-S14-LSOF", DeviceSet: t.TempDir()},
		StateDir:       t.TempDir(),
		LeaseID:        "sl-s14",
		Fence:          1,
		RunnerAppPath:  runnerApp,
		WDAPort:        18104,
		MJPEGPort:      19104,
		XcrunPath:      xcrunPath,
		LsofPath:       lsofPath,
		StartupTimeout: 2500 * time.Millisecond,
		Gate:           gate,
	}, func(context.Context, string) (bool, error) {
		t.Error("status probe must NOT run on incomplete lsof scan")
		return true, nil
	})
	if err == nil {
		t.Fatal("expected StartWDARunner to fail on incomplete lsof scan")
	}
	if _, serr := os.Stat(lsofRanMarker); serr != nil {
		t.Fatalf("fake lsof was never invoked before startup timeout: %v", serr)
	}
	rpid := readPIDFile(t, pidFile)
	if pidAlive(rpid) {
		_ = syscall.Kill(rpid, syscall.SIGKILL)
		t.Fatalf("runner pid %d survived incomplete lsof failure", rpid)
	}
}

// TestRegressionS1_5MandatoryStatusProbeAndVerifiedPublish verifies S1-5:
// StartWDARunner rejects nil probe before launching any runner, and an
// unverified WDARunner handle refuses PublishScreenReady.
func TestRegressionS1_5MandatoryStatusProbeAndVerifiedPublish(t *testing.T) {
	xcrunPath, lsofPath, runnerApp, _, pidFile, _ := writeFakeSimWDAEnv(t, "loopback", 18105, 19105)
	if _, err := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
		Target:        Target{IsSimulator: true, UDID: "SIM-S15-NILPROBE", DeviceSet: t.TempDir()},
		StateDir:      t.TempDir(),
		LeaseID:       "sl-s15",
		Fence:         1,
		RunnerAppPath: runnerApp,
		WDAPort:       18105,
		MJPEGPort:     19105,
		XcrunPath:     xcrunPath,
		LsofPath:      lsofPath,
	}, nil); envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("nil probe err = %v, want invalid_input", err)
	}
	if _, serr := os.Stat(pidFile); !os.IsNotExist(serr) {
		t.Fatal("runner must not launch when probe is nil")
	}

	unverified := &WDARunner{}
	called := false
	if err := unverified.PublishScreenReady(func() { called = true }); err == nil || called || unverified.ScreenReady() {
		t.Fatalf("unverified handle allowed PublishScreenReady: err=%v called=%v ready=%v", err, called, unverified.ScreenReady())
	}
}

// TestRegressionS1_1FailingTerminateReturnsBarrierError proves that when Stop
// interrupts a held `simctl launch` before the PID is printed and `simctl
// terminate` fails to confirm termination, Gate.Revoke returns a non-nil
// barrier error rather than falsely acknowledging Stop.
func TestRegressionS1_1FailingTerminateReturnsBarrierError(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	runnerApp := filepath.Join(dir, "WebDriverAgentRunner-Runner.app")
	if err := os.MkdirAll(filepath.Join(runnerApp, "PlugIns", "WebDriverAgentRunner.xctest"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(dir, "held_runner.pid")
	spawnedMarker := filepath.Join(dir, "spawned.ready")
	termCalled := filepath.Join(dir, "terminate.called")
	fakeRunner := filepath.Join(dir, "WebDriverAgentRunner-HeldFail")
	if err := os.WriteFile(fakeRunner, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 required: %v", err)
	}
	xcrunPath := filepath.Join(dir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--sdk" ]; then echo "%s"; exit 0; fi
sub="$4"
case "$sub" in
  install) exit 0 ;;
  get_app_container)
    if [ "$7" = "app" ]; then echo "%s"; else echo "%s"; fi
    exit 0 ;;
  launch)
    rpid=$("%s" -c 'import subprocess,sys; p=subprocess.Popen([sys.argv[1]], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True); print(p.pid)' "%s")
    echo "$rpid" > "%s"
    touch "%s"
    sleep 60
    exit 0 ;;
  terminate)
    touch "%s"
    exit 1 ;;
esac
exit 0
`, dir, runnerApp, dataDir, pyBin, fakeRunner, pidFile, spawnedMarker, termCalled)), 0o755); err != nil {
		t.Fatal(err)
	}
	lsofPath := filepath.Join(dir, "lsof")
	if err := os.WriteFile(lsofPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	gate := session.NewGate(nil)
	startDone := make(chan error, 1)
	go func() {
		_, serr := (Runner{}).StartWDARunner(context.Background(), WDARunnerConfig{
			Target:         Target{IsSimulator: true, UDID: "SIM-HELD-FAIL-0001", DeviceSet: t.TempDir()},
			StateDir:       stateDir,
			LeaseID:        "sl-held-fail",
			Fence:          12,
			RunnerAppPath:  runnerApp,
			WDAPort:        18113,
			MJPEGPort:      19113,
			XcrunPath:      xcrunPath,
			LsofPath:       lsofPath,
			StartupTimeout: 5 * time.Second,
			Gate:           gate,
		}, func(context.Context, string) (bool, error) { return true, nil })
		startDone <- serr
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(spawnedMarker); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(spawnedMarker); err != nil {
		t.Fatal("fake simctl did not reach held launch point in time")
	}
	rpid := readPIDFile(t, pidFile)
	t.Cleanup(func() {
		if rpid > 1 {
			_ = syscall.Kill(-rpid, syscall.SIGKILL)
			_ = syscall.Kill(rpid, syscall.SIGKILL)
		}
	})

	revErr := gate.Revoke(envelope.CodePreempted)
	if revErr == nil {
		t.Fatal("expected Gate.Revoke to return barrier failure when simctl terminate fails during launch handoff")
	}
	if _, err := os.Stat(termCalled); err != nil {
		t.Fatalf("expected simctl terminate fallback to be attempted: %v", err)
	}
	<-startDone
}

// TestRegressionS1_2PendingPhysicalJournalKillsLiveXcodebuildGroup proves that
// a pending physical journal written before cmd.Start records the lease-unique
// LeaseToken, enabling crash-restart reap to locate and SIGKILL the entire live
// xcodebuild process group (including grandchildren) even when RunnerPID was
// never persisted.
func TestRegressionS1_2PendingPhysicalJournalKillsLiveXcodebuildGroup(t *testing.T) {
	dir := t.TempDir()
	stateDir := t.TempDir()
	token := "ds-wda-pendingphys123456"
	gcPIDFile := filepath.Join(dir, "gc.pid")

	fakeXB := filepath.Join(dir, "xcodebuild")
	if err := os.WriteFile(fakeXB, []byte(fmt.Sprintf(`#!/bin/sh
sleep 60 &
echo $! > %q
wait
`, gcPIDFile)), 0o755); err != nil {
		t.Fatal(err)
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 required: %v", err)
	}
	// Spawn fake xcodebuild detached in its own session (reparented to init/launchd
	// so SIGKILL reaps cleanly, modeling a crashed Provider).
	out, err := exec.Command(pyBin, "-c",
		`import subprocess,sys; p=subprocess.Popen(sys.argv[1:], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True); print(p.pid)`,
		fakeXB, "test-without-building", "-xctestrun", filepath.Join(dir, token+".xctestrun"), "-destination", "id=00008130-001A2B3C4D5E6F7A",
	).Output()
	if err != nil {
		t.Fatalf("spawn detached fake xcodebuild: %v", err)
	}
	var xbPID int
	_, _ = fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &xbPID)
	if xbPID <= 1 {
		t.Fatalf("bad xbPID from output %q", string(out))
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-xbPID, syscall.SIGKILL)
		_ = syscall.Kill(xbPID, syscall.SIGKILL)
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(gcPIDFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	gcPID := readPIDFile(t, gcPIDFile)
	t.Cleanup(func() {
		if gcPID > 1 {
			_ = syscall.Kill(gcPID, syscall.SIGKILL)
		}
	})
	if !pidAlive(xbPID) || !pidAlive(gcPID) {
		t.Fatalf("expected detached xcodebuild(%d) and grandchild(%d) alive", xbPID, gcPID)
	}

	jdir := WDARunnerJournalDir(stateDir)
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	jPath := filepath.Join(jdir, "wda-sl-pending-phys-5.json")
	raw, _ := json.Marshal(WDARunnerJournal{
		LeaseID:      "sl-pending-phys",
		Fence:        5,
		Pending:      true,
		LeaseToken:   token,
		IsSimulator:  false,
		UDID:         "00008130-001A2B3C4D5E6F7A",
		CoreDeviceID: "CD-PENDING-0001",
		BundleID:     "com.loaful.device-slot.wda.team123456.xctrunner",
		HostPID:      999999,
		RunnerPID:    0,
		ExpectedCmd:  "xcodebuild",
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	})
	if err := os.WriteFile(jPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	xcrunPath := filepath.Join(dir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(`#!/bin/sh
echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[]}}'
exit 0
`), 0o755); err != nil {
		t.Fatal(err)
	}

	reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, xcrunPath, func(int) bool { return false })
	if err != nil {
		t.Fatalf("ReapOrphanWDARunners: %v", err)
	}
	if reaped != 1 {
		t.Fatalf("reaped = %d, want 1", reaped)
	}
	if pidAlive(xbPID) || pidAlive(gcPID) {
		t.Fatalf("pending physical reap left host process group alive: xb=%v gc=%v", pidAlive(xbPID), pidAlive(gcPID))
	}
	if _, serr := os.Stat(jPath); !os.IsNotExist(serr) {
		t.Fatal("expected reaped pending physical journal to be deleted")
	}

	// Missing lease_token on a pending physical journal MUST fail closed and retain the journal.
	jNoTok := filepath.Join(jdir, "wda-sl-pending-notok-6.json")
	rawNoTok, _ := json.Marshal(WDARunnerJournal{
		LeaseID:      "sl-pending-notok",
		Fence:        6,
		Pending:      true,
		IsSimulator:  false,
		UDID:         "00008130-001A2B3C4D5E6F7A",
		CoreDeviceID: "CD-PENDING-0001",
		BundleID:     "com.loaful.device-slot.wda.team123456.xctrunner",
		HostPID:      999999,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	})
	if err := os.WriteFile(jNoTok, rawNoTok, 0o600); err != nil {
		t.Fatal(err)
	}
	reaped2, err2 := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, xcrunPath, func(int) bool { return false })
	if err2 == nil || reaped2 != 0 {
		t.Fatalf("missing lease_token pending physical reap = (%d, %v), want (0, err)", reaped2, err2)
	}
	if _, serr := os.Stat(jNoTok); serr != nil {
		t.Fatalf("journal without lease_token must be retained: %v", serr)
	}
}

// TestRegressionS1_3StrictDevicectlRequiresOutcomeAndRunningProcesses proves
// that incomplete devicectl JSON outputs (empty, {}, missing runningProcesses,
// or missing terminate outcome) fail closed and retain the physical journal.
func TestRegressionS1_3StrictDevicectlRequiresOutcomeAndRunningProcesses(t *testing.T) {
	cases := []struct {
		name    string
		infoOut string
		termOut string
	}{
		{name: "empty_info_output", infoOut: ""},
		{name: "empty_object_info", infoOut: "{}"},
		{name: "success_without_result", infoOut: `{"info":{"outcome":"success"}}`},
		{name: "success_without_runningProcesses", infoOut: `{"info":{"outcome":"success"},"result":{}}`},
		{
			name:    "terminate_missing_outcome",
			infoOut: `{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":4242,"bundleIdentifier":"com.loaful.device-slot.wda.team123456.xctrunner","executable":"file:///var/containers/Bundle/Application/X/WebDriverAgentRunner-Runner.app/WebDriverAgentRunner-Runner"}]}}`,
			termOut: `{}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			jdir := WDARunnerJournalDir(stateDir)
			if err := os.MkdirAll(jdir, 0o700); err != nil {
				t.Fatal(err)
			}
			jPath := filepath.Join(jdir, "wda-sl-s13-9.json")
			raw, _ := json.Marshal(WDARunnerJournal{
				LeaseID:      "sl-s13",
				Fence:        9,
				IsSimulator:  false,
				UDID:         "00008130-001A2B3C4D5E6F7A",
				CoreDeviceID: "CD-S13-0001",
				BundleID:     "com.loaful.device-slot.wda.team123456.xctrunner",
				HostPID:      999999,
				RunnerPID:    999998,
				LeaseToken:   "ds-wda-s13token",
				ExpectedCmd:  "xcodebuild",
				CreatedAt:    time.Now().UTC().Format(time.RFC3339),
			})
			if err := os.WriteFile(jPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			xcrunPath := filepath.Join(dir, "xcrun")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "devicectl" ] && [ "$3" = "info" ]; then
  printf '%%s' %q
  exit 0
fi
if [ "$1" = "devicectl" ] && [ "$3" = "process" ]; then
  printf '%%s' %q
  exit 0
fi
exit 0
`, tc.infoOut, tc.termOut)
			if err := os.WriteFile(xcrunPath, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}

			reaped, err := (Runner{}).ReapOrphanWDARunners(context.Background(), stateDir, xcrunPath, func(int) bool { return false })
			if err == nil || reaped != 0 {
				t.Fatalf("%s: ReapOrphanWDARunners = (%d, %v), want (0, error)", tc.name, reaped, err)
			}
			if _, serr := os.Stat(jPath); serr != nil {
				t.Fatalf("%s: journal must be retained on unconfirmed devicectl evidence: %v", tc.name, serr)
			}
		})
	}
}

func TestTerminateWDARunnerAppSimulatorESRCHAndErrors(t *testing.T) {
	t.Parallel()
	target := Target{IsSimulator: true, UDID: "589C0CBE-9DBE-4537-8961-C899FAAAF66C", DeviceSet: t.TempDir()}

	cases := []struct {
		name     string
		exitCode int
		stderr   string
		wantErr  bool
	}{
		{
			name:     "already_stopped_esrch",
			exitCode: 3,
			stderr:   "An error was encountered processing the command (domain=NSPOSIXErrorDomain, code=3):\nThe operation couldn't be completed. No such process",
			wantErr:  false,
		},
		{
			name:     "simulator_already_shutdown",
			exitCode: 149,
			stderr:   "Unable to terminate app in current state: Shutdown",
			wantErr:  false,
		},
		{
			name:     "exit_3_without_esrch_still_fails",
			exitCode: 3,
			stderr:   "unexpected simctl transport error",
			wantErr:  true,
		},
		{
			name:     "exit_1_generic_failure",
			exitCode: 1,
			stderr:   "invalid device",
			wantErr:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			xcrun := filepath.Join(t.TempDir(), "xcrun")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q >&2\nexit %d\n", tc.stderr, tc.exitCode)
			if err := os.WriteFile(xcrun, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			err := (Runner{}).TerminateWDARunnerApp(context.Background(), xcrun, target, DefaultWDARunnerBundleID)
			if tc.wantErr && err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("%s: expected nil, got %v", tc.name, err)
			}
		})
	}
}
