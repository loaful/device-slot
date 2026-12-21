package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// makeFakeUnparkXcrun creates a hermetic `xcrun` script on a private PATH that
// persists simulator state in stateFile, logs every simctl invocation into
// logFile, and optionally fails `simctl shutdown`.
func makeFakeUnparkXcrun(t *testing.T, binDir, udid, initialState string, failShutdown bool) (stateFile, logFile string) {
	t.Helper()
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stateFile = filepath.Join(binDir, "sim-state.txt")
	logFile = filepath.Join(binDir, "xcrun.log")
	if err := os.WriteFile(stateFile, []byte(initialState), 0o600); err != nil {
		t.Fatal(err)
	}
	failFlag := "0"
	if failShutdown {
		failFlag = "1"
	}
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
if [ "$1" = "simctl" ]; then
  shift
  while [ "$1" = "--set" ]; do shift 2; done
  cmd="$1"
  shift
  case "$cmd" in
    list)
      st=$(cat %q)
      printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"iPhone 17 Pro","state":"%%s","isAvailable":true}]}}\n' "$st"
      exit 0
      ;;
    shutdown)
      if [ %q = "1" ]; then
        echo "Unable to shutdown device" >&2
        exit 1
      fi
      printf 'Shutdown' > %q
      exit 0
      ;;
    terminate)
      exit 0
      ;;
  esac
fi
if [ "$1" = "devicectl" ]; then
  echo '{"info":{"outcome":"success"},"result":{"devices":[]}}'
  exit 0
fi
exit 0
`, logFile, stateFile, udid, failFlag, stateFile)
	xcrunPath := filepath.Join(binDir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return stateFile, logFile
}

func runCLIUnpark(t *testing.T, stateDir, home, binDir string, args ...string) (int, map[string]any, string) {
	t.Helper()
	envMap := map[string]string{
		"DEVICE_SLOT_STATE_DIR": stateDir,
		"HOME":                  home,
		"PATH":                  binDir + ":/usr/bin:/bin",
	}
	environ := []string{
		"DEVICE_SLOT_STATE_DIR=" + stateDir,
		"HOME=" + home,
		"PATH=" + binDir + ":/usr/bin:/bin",
	}
	var outBuf, errBuf bytes.Buffer
	code := Execute(BuildFor(registry.DefaultProgram), Process{
		Argv0:   "device-slot",
		Args:    append([]string{"--json"}, args...),
		Getenv:  func(k string) string { return envMap[k] },
		Environ: func() []string { return environ },
		Home:    home,
		Cwd:     home,
		Now:     time.Now,
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &outBuf, Err: &errBuf},
		Proc:    proc.OS{PathEnv: envMap["PATH"]},
	})
	var doc map[string]any
	_ = json.Unmarshal(outBuf.Bytes(), &doc)
	return code, doc, outBuf.String()
}

func TestUnparkIOSSimulatorBootedDryRunShutdownAndM1MutexUnblock(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	home := filepath.Join(tmp, "home")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	stateFile, logFile := makeFakeUnparkXcrun(t, binDir, simUDID, "Booted", false)

	now := time.Now().UTC()
	fenceBefore, err := store.BumpFence(stateDir, simUDID, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, tunnel.PlatformIOS, tunnel.DeviceKindSimulator, true, "simctl shutdown failed", now); err != nil {
		t.Fatal(err)
	}

	// Confirm the host-wide M1 virtual-device mutex currently blocks a physical Android lend.
	effBefore, err := store.ReadEffectiveCleanupPending(stateDir, now, func(int) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if blocked, conflict := lend.CheckVirtualDeviceMutex("USB0001", tunnel.DeviceKindPhysical, nil, effBefore, nil); !blocked || conflict != simUDID {
		t.Fatalf("expected M1 mutex blocked by parked simulator %s, got blocked=%v conflict=%q", simUDID, blocked, conflict)
	}

	// 1. --dry-run must fail closed without calling simctl shutdown and keep marker on disk.
	code, doc, raw := runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID, "--dry-run")
	if code != 5 || doc["ok"] != false {
		t.Fatalf("unpark --dry-run on booted parked simulator = (code=%d raw=%s), want exit 5 cleanup_pending", code, raw)
	}
	logRaw, _ := os.ReadFile(logFile)
	if strings.Contains(string(logRaw), "shutdown") {
		t.Fatalf("unpark --dry-run ran mutating simctl shutdown!\nlog:\n%s", string(logRaw))
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Booted" {
		t.Fatalf("dry-run changed simulator state to %q", string(st))
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
		t.Fatalf("dry-run removed cleanup_pending marker: %v", err)
	}

	// 2. Real unpark shuts down the simulator, confirms Shutdown, clears marker, preserves fence.
	code, doc, raw = runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID)
	if code != 0 || doc["ok"] != true {
		t.Fatalf("unpark on booted parked simulator failed: code=%d raw=%s", code, raw)
	}
	data, _ := doc["data"].(map[string]any)
	if data["was_parked"] != true || data["verified_clean"] != true || data["cleared_marker"] != true || data["changed"] != true || data["platform"] != "ios" {
		t.Fatalf("unexpected unpark data: %+v", data)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Shutdown" {
		t.Fatalf("simulator state after unpark = %q, want Shutdown", string(st))
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker still exists after unpark: %v", err)
	}
	fenceAfter, err := store.ReadFence(stateDir, simUDID)
	if err != nil || fenceAfter != fenceBefore {
		t.Fatalf("fence = (%d, %v), want preserved %d", fenceAfter, err, fenceBefore)
	}

	// 3. M1 mutex now allows the remote physical Android lend!
	effAfter, err := store.ReadEffectiveCleanupPending(stateDir, now, func(int) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if blocked, conflict := lend.CheckVirtualDeviceMutex("USB0001", tunnel.DeviceKindPhysical, nil, effAfter, nil); blocked {
		t.Fatalf("M1 mutex still blocked after iOS unpark: conflict=%q", conflict)
	}

	// 4. Idempotent repeat unpark on the now-clean iOS simulator succeeds without touching ADB.
	code, doc, raw = runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID)
	if code != 0 || doc["ok"] != true {
		t.Fatalf("idempotent repeat unpark failed: code=%d raw=%s", code, raw)
	}
	data2, _ := doc["data"].(map[string]any)
	if data2["was_parked"] != false || data2["changed"] != false || data2["platform"] != "ios" {
		t.Fatalf("unexpected repeat unpark data: %+v", data2)
	}
}

func TestUnparkIOSSimulatorAlreadyShutdownAndFailedShutdown(t *testing.T) {
	simUDID := "799E2EDF-7FDF-4759-AB83-E011FCCC088E"

	t.Run("already_shutdown_dry_run_and_real", func(t *testing.T) {
		tmp := t.TempDir()
		stateDir := filepath.Join(tmp, "state")
		home := filepath.Join(tmp, "home")
		binDir := filepath.Join(tmp, "bin")
		_ = os.MkdirAll(home, 0o700)
		_, logFile := makeFakeUnparkXcrun(t, binDir, simUDID, "Shutdown", false)

		if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, tunnel.PlatformIOS, tunnel.DeviceKindSimulator, true, "simctl shutdown failed", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}

		code, doc, raw := runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID, "--dry-run")
		if code != 0 || doc["ok"] != true {
			t.Fatalf("dry-run on already-shutdown simulator = (code=%d raw=%s), want 0", code, raw)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
			t.Fatalf("dry-run deleted marker: %v", err)
		}

		code, doc, raw = runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID)
		if code != 0 || doc["ok"] != true {
			t.Fatalf("real unpark on already-shutdown simulator = (code=%d raw=%s), want 0", code, raw)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
			t.Fatalf("marker still present after unpark: %v", err)
		}
		logRaw, _ := os.ReadFile(logFile)
		if strings.Contains(string(logRaw), "shutdown") {
			t.Fatalf("already-shutdown simulator should not invoke simctl shutdown:\n%s", string(logRaw))
		}
	})

	t.Run("shutdown_error_keeps_marker_parked", func(t *testing.T) {
		tmp := t.TempDir()
		stateDir := filepath.Join(tmp, "state")
		home := filepath.Join(tmp, "home")
		binDir := filepath.Join(tmp, "bin")
		_ = os.MkdirAll(home, 0o700)
		makeFakeUnparkXcrun(t, binDir, simUDID, "Booted", true)

		if err := store.WriteCleanupPendingWithMeta(stateDir, simUDID, tunnel.PlatformIOS, tunnel.DeviceKindSimulator, true, "simctl shutdown failed", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}

		code, doc, raw := runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID)
		if code != 5 || doc["ok"] != false {
			t.Fatalf("expected exit 5 cleanup_pending on shutdown error, got code=%d raw=%s", code, raw)
		}
		if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
			t.Fatalf("marker deleted despite shutdown error: %v", err)
		}
	})
}

func TestUnparkIOSWDAOnlyReapsOrphanWithoutShuttingDownSimulator(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	home := filepath.Join(tmp, "home")
	binDir := filepath.Join(tmp, "bin")
	customSet := filepath.Join(tmp, "custom-sim-set")
	_ = os.MkdirAll(home, 0o700)
	_ = os.MkdirAll(customSet, 0o700)

	simUDID := "899F3FEF-6EFE-486A-BC94-F122FDDD199F"
	stateFile, logFile := makeFakeUnparkXcrun(t, binDir, simUDID, "Booted", false)

	now := time.Now().UTC()
	if err := store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
		Slot:      simUDID,
		Platform:  tunnel.PlatformIOS,
		Kind:      tunnel.DeviceKindSimulator,
		Reason:    store.CleanupReasonWDA,
		LeaseID:   "sl-wda-01",
		Fence:     3,
		Detail:    store.WDACleanupDetailPrefix + "simctl terminate failed",
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	wdaDir := ios.WDARunnerJournalDir(stateDir)
	if err := os.MkdirAll(wdaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jPath := filepath.Join(wdaDir, "wda-sl-wda-01-3.json")
	jRaw, _ := json.Marshal(ios.WDARunnerJournal{
		LeaseID:     "sl-wda-01",
		Fence:       3,
		IsSimulator: true,
		UDID:        simUDID,
		DeviceSet:   customSet,
		BundleID:    ios.DefaultWDARunnerBundleID,
		HostPID:     0,
		CreatedAt:   now.Format(time.RFC3339),
	})
	if err := os.WriteFile(jPath, jRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. --dry-run must fail closed without terminating WDA or shutting down simulator.
	code, doc, raw := runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID, "--device-set", customSet, "--dry-run")
	if code != 5 || doc["ok"] != false {
		t.Fatalf("dry-run with orphan WDA journal = (code=%d raw=%s), want exit 5 cleanup_pending", code, raw)
	}
	if _, err := os.Stat(jPath); err != nil {
		t.Fatalf("dry-run removed WDA journal: %v", err)
	}
	if logRaw, _ := os.ReadFile(logFile); len(logRaw) != 0 {
		t.Fatalf("dry-run invoked xcrun unexpectedly:\n%s", string(logRaw))
	}

	// 2. Real unpark terminates orphan WDA app via --set customSet, removes journal and marker,
	//    and keeps the booted simulator running (zero simctl shutdown calls).
	code, doc, raw = runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID, "--device-set", customSet)
	if code != 0 || doc["ok"] != true {
		t.Fatalf("real unpark for WDA-only marker failed: code=%d raw=%s", code, raw)
	}
	if _, err := os.Stat(jPath); !os.IsNotExist(err) {
		t.Fatalf("WDA journal still exists after unpark: %v", err)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); !os.IsNotExist(err) {
		t.Fatalf("WDA cleanup_pending marker still exists after unpark: %v", err)
	}
	logStrBytes, _ := os.ReadFile(logFile)
	logStr := string(logStrBytes)
	if !strings.Contains(logStr, "terminate "+simUDID+" "+ios.DefaultWDARunnerBundleID) || !strings.Contains(logStr, "--set "+customSet) {
		t.Fatalf("expected simctl --set %s terminate in xcrun log, got:\n%s", customSet, logStr)
	}
	if strings.Contains(logStr, "shutdown") {
		t.Fatalf("WDA-only unpark must NOT shut down booted simulator!\nlog:\n%s", logStr)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Booted" {
		t.Fatalf("booted simulator state changed to %q", string(st))
	}
}

func TestUnparkIOSRefusesActiveHostWDAJournal(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	home := filepath.Join(tmp, "home")
	binDir := filepath.Join(tmp, "bin")
	_ = os.MkdirAll(home, 0o700)
	simUDID := "9AA040F0-5DFD-497B-CD05-0233FEEE2AA0"
	makeFakeUnparkXcrun(t, binDir, simUDID, "Booted", false)

	now := time.Now().UTC()
	if err := store.WriteCleanupPendingRecord(stateDir, store.CleanupPendingRecord{
		Slot:      simUDID,
		Platform:  tunnel.PlatformIOS,
		Kind:      tunnel.DeviceKindSimulator,
		Reason:    store.CleanupReasonWDA,
		LeaseID:   "sl-wda-live",
		Fence:     2,
		Detail:    store.WDACleanupDetailPrefix + "still active",
		UpdatedAt: now.Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}
	wdaDir := ios.WDARunnerJournalDir(stateDir)
	if err := os.MkdirAll(wdaDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jPath := filepath.Join(wdaDir, "wda-sl-wda-live-2.json")
	jRaw, _ := json.Marshal(ios.WDARunnerJournal{
		LeaseID:     "sl-wda-live",
		Fence:       2,
		IsSimulator: true,
		UDID:        simUDID,
		DeviceSet:   filepath.Join(home, "Library", "Developer", "CoreSimulator", "Devices"),
		BundleID:    ios.DefaultWDARunnerBundleID,
		HostPID:     os.Getpid(),
		CreatedAt:   now.Format(time.RFC3339),
	})
	if err := os.WriteFile(jPath, jRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	code, doc, raw := runCLIUnpark(t, stateDir, home, binDir, "unpark", simUDID)
	if code != 5 || doc["ok"] != false {
		t.Fatalf("expected exit 5 cleanup_pending while WDA journal host pid alive, got code=%d raw=%s", code, raw)
	}
	if _, err := os.Stat(store.CleanupPendingFile(stateDir, simUDID)); err != nil {
		t.Fatalf("marker removed despite live WDA journal host pid: %v", err)
	}
	if _, err := os.Stat(jPath); err != nil {
		t.Fatalf("live WDA journal removed: %v", err)
	}
}
