package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/store"
)

type localFakeXcrunConfig struct {
	simUDID        string
	simInitial     string // "Booted" or "Shutdown"
	physID         string
	physUDID       string
	simContainer   string
	physContainer  string
	failBootFlag   string // path: if exists, simctl bootstatus exits 1
	failShutFlag   string // path: if exists, simctl shutdown exits 1
	stateFile      string
	argsLogFile    string
	installLogFile string
}

func writeLocalIOSFakeXcrun(t *testing.T, binDir string, cfg localFakeXcrunConfig) string {
	t.Helper()
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if cfg.simInitial == "" {
		cfg.simInitial = "Shutdown"
	}
	if err := os.WriteFile(cfg.stateFile, []byte(cfg.simInitial), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
set -eu
log_file=%q
state_file=%q
fail_boot=%q
fail_shut=%q
sim_udid=%q
phys_id=%q
phys_udid=%q
sim_container=%q
phys_container=%q
install_log=%q

{
  printf 'argc=%%s' "$#"
  for a in "$@"; do
    printf '|%%s' "$a"
  done
  printf '\n'
} >> "$log_file"

tool="$1"; shift
if [ "$tool" = "simctl" ]; then
  if [ "$1" = "--set" ]; then
    shift 2
  fi
  sub="$1"; shift
  case "$sub" in
    list)
      st=$(cat "$state_file")
      printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":"%%s","name":"iPhone 17 Pro","state":"%%s","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}\n' "$sim_udid" "$st"
      exit 0
      ;;
    bootstatus)
      if [ -n "$fail_boot" ] && [ -f "$fail_boot" ]; then
        echo "Failed to boot simulator" >&2
        exit 1
      fi
      echo "Booting simulator"
      printf 'Booted' > "$state_file"
      echo "Finished"
      exit 0
      ;;
    shutdown)
      if [ -n "$fail_shut" ] && [ -f "$fail_shut" ]; then
        echo "Unable to shutdown device" >&2
        exit 1
      fi
      printf 'Shutdown' > "$state_file"
      exit 0
      ;;
    listapps)
      echo '{"com.example.local":{"CFBundleIdentifier":"com.example.local","CFBundleDisplayName":"LocalApp","CFBundleVersion":"1.2","ApplicationType":"User"}}'
      exit 0
      ;;
    install)
      if [ -n "$install_log" ]; then
        echo "$2" >> "$install_log"
      fi
      test -d "$2"
      exit 0
      ;;
    uninstall|terminate)
      exit 0
      ;;
    launch)
      is_console=0
      for a in "$@"; do
        if [ "$a" = "--console-pty" ]; then
          is_console=1
        fi
      done
      if [ "$is_console" = "1" ]; then
        printf 'console-line env=%%s\n' "${SIMCTL_CHILD_APP_MODE:-}"
        exit 0
      fi
      echo "com.example.local: 4242"
      exit 0
      ;;
    spawn)
      printf '{"eventMessage":"local-sim-log"}\n'
      exit 0
      ;;
    io)
      # simctl io <udid> screenshot <dest>
      printf '\211PNG\r\n\032\nLOCALSIMSHOT' > "$3"
      exit 0
      ;;
    get_app_container)
      printf '%%s\n' "$sim_container"
      exit 0
      ;;
  esac
elif [ "$tool" = "devicectl" ]; then
  if [ "$1" = "list" ] && [ "$2" = "devices" ]; then
    if [ -n "$phys_id" ]; then
      printf '{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[{"identifier":"%%s","connectionProperties":{"pairingState":"paired","tunnelState":"connected","transportType":"wired"},"deviceProperties":{"name":"Lab iPhone","developerModeStatus":"enabled"},"hardwareProperties":{"deviceType":"iPhone","marketingName":"iPhone 17","platform":"iOS","reality":"physical","udid":"%%s"}}]}}\n' "$phys_id" "$phys_udid"
    else
      echo '{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[]}}'
    fi
    exit 0
  fi
  if [ "$1" = "device" ]; then
    shift
    op="$1"; shift
    case "$op" in
      info)
        info_sub="$1"; shift
        case "$info_sub" in
          details)
            echo '{"info":{"outcome":"success"},"result":{"deviceProperties":{"name":"Lab iPhone","osVersionNumber":"27.0","bootState":"booted"},"hardwareProperties":{"marketingName":"iPhone 17","platform":"iOS"},"connectionProperties":{"tunnelState":"connected"}}}'
            exit 0
            ;;
          apps)
            echo '{"info":{"outcome":"success"},"result":{"apps":[{"bundleIdentifier":"com.example.phys","name":"PhysApp","version":"3.1","internal":false}]}}'
            exit 0
            ;;
          processes)
            echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[{"processIdentifier":5150,"bundleIdentifier":"com.example.phys","executable":"/private/var/containers/Bundle/Application/X/PhysApp.app/PhysApp"}]}}'
            exit 0
            ;;
        esac
        ;;
      install|uninstall)
        echo '{"info":{"outcome":"success"}}'
        exit 0
        ;;
      process)
        proc_sub="$1"; shift
        case "$proc_sub" in
          launch)
            echo '{"info":{"outcome":"success"},"result":{"process":{"processIdentifier":6160}}}'
            exit 0
            ;;
          terminate)
            echo '{"info":{"outcome":"success"}}'
            exit 0
            ;;
        esac
        ;;
      capture)
        # devicectl device capture screenshot --device <id> --destination <path> --json-output -
        dest=""
        while [ $# -gt 0 ]; do
          if [ "$1" = "--destination" ]; then
            dest="$2"; shift 2; continue
          fi
          shift
        done
        printf '\211PNG\r\n\032\nLOCALPHYSSHOT' > "$dest"
        echo '{"info":{"outcome":"success"}}'
        exit 0
        ;;
      copy)
        dir_sub="$1"; shift
        src=""
        dest=""
        while [ $# -gt 0 ]; do
          case "$1" in
            --source) src="$2"; shift 2 ;;
            --destination) dest="$2"; shift 2 ;;
            *) shift ;;
          esac
        done
        if [ "$dir_sub" = "from" ]; then
          cp "$phys_container/$src" "$dest"
        else
          mkdir -p "$(dirname "$phys_container/$dest")"
          cp "$src" "$phys_container/$dest"
        fi
        echo '{"info":{"outcome":"success"}}'
        exit 0
        ;;
    esac
  fi
fi
echo "unexpected xcrun args: $tool $*" >&2
exit 99
`, cfg.argsLogFile, cfg.stateFile, cfg.failBootFlag, cfg.failShutFlag, cfg.simUDID, cfg.physID, cfg.physUDID, cfg.simContainer, cfg.physContainer, cfg.installLogFile)

	xcrunPath := filepath.Join(binDir, "xcrun")
	if err := os.WriteFile(xcrunPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return xcrunPath
}

func TestIOSLocalDefaultReadOnlyAndOptInBootLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 13 s")
	}
	sb := newSandbox(t)
	simSet := filepath.Join(sb.tmp, "sim-set")
	simContainer := filepath.Join(sb.tmp, "sim-data")
	if err := os.MkdirAll(simSet, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(simContainer, "Documents"), 0o755); err != nil {
		t.Fatal(err)
	}
	simUDID := "7535918F-455F-4792-B342-23A97286BC35"
	stateFile := filepath.Join(sb.tmp, "sim-state.txt")
	argsLog := filepath.Join(sb.tmp, "xcrun-args.log")
	failBootFlag := filepath.Join(sb.tmp, "fail-boot")
	failShutFlag := filepath.Join(sb.tmp, "fail-shut")

	writeLocalIOSFakeXcrun(t, sb.xcrunDir, localFakeXcrunConfig{
		simUDID:      simUDID,
		simInitial:   "Shutdown",
		simContainer: simContainer,
		failBootFlag: failBootFlag,
		failShutFlag: failShutFlag,
		stateFile:    stateFile,
		argsLogFile:  argsLog,
	})
	iosEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet}

	// 1. Default ls, doctor, lease, and exec WITHOUT --boot stay 100% read-only (never call boot/bootstatus).
	code, out, errOut := sb.runDeviceSlot([]string{"ls", "--platform", "ios"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("ls --platform ios = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"doctor"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("doctor = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--owner", "ro-owner"}, "", iosEnv)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "slot_offline" {
		t.Fatalf("lease without --boot = (%d, %s, %s), want exit 5 slot_offline", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--platform", "ios", "--simulator", "--", "true"}, "", iosEnv)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "slot_offline" {
		t.Fatalf("exec without --boot = (%d, %s, %s), want exit 5 slot_offline", code, out, errOut)
	}
	logRaw, _ := os.ReadFile(argsLog)
	if strings.Contains(string(logRaw), "boot") || strings.Contains(string(logRaw), "shutdown") {
		t.Fatalf("read-only defaults invoked boot/shutdown!\n%s", string(logRaw))
	}

	// 2. Reject --boot combined with --platform android or --physical (and --scoped / --takeover).
	for _, badArgs := range [][]string{
		{"lease", "--platform", "android", "--boot", "--owner", "x"},
		{"lease", "--physical", "--boot", "--owner", "x"},
		{"lease", "--platform", "ios", "--physical", "--boot", "--owner", "x"},
		{"lease", "--slot", simUDID, "--takeover", "--replace-lease", "sl-1", "--replace-fence", "1", "--boot", "--owner", "x"},
		{"exec", "--platform", "android", "--boot", "--", "true"},
		{"exec", "--physical", "--boot", "--", "true"},
		{"exec", "--scoped", "--boot", "--", "true"},
	} {
		code, out, errOut = sb.runDeviceSlot(badArgs, "", iosEnv)
		if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
			t.Fatalf("%v = (%d, %s, %s), want exit 2 invalid_input", badArgs, code, out, errOut)
		}
	}

	// 3. --boot --dry-run previews lease_booted:true without booting or creating state.
	_ = os.Remove(argsLog)
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--boot", "--dry-run", "--owner", "dry"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("lease --boot --dry-run = (%d, %s, %s)", code, out, errOut)
	}
	dryData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if dryData["lease_booted"] != true || dryData["dry_run"] != true || dryData["serial"] != simUDID {
		t.Fatalf("unexpected dry-run data: %+v", dryData)
	}
	if raw, _ := os.ReadFile(argsLog); strings.Contains(string(raw), "bootstatus") {
		t.Fatalf("dry-run invoked bootstatus:\n%s", string(raw))
	}

	// 4. Failed boot rolls back lease generation while preserving bumped fence 1.
	if err := os.WriteFile(failBootFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--boot", "--owner", "boot-fail"}, "", iosEnv)
	if code == 0 {
		t.Fatalf("expected failed boot error, got 0: %s", out)
	}
	if _, ok, _ := store.ReadLeaseRaw(sb.stateDir, simUDID); ok {
		t.Fatalf("lease record persisted despite failed boot")
	}
	if f, err := store.ReadFence(sb.stateDir, simUDID); err != nil || f != 1 {
		t.Fatalf("fence after failed boot = (%d, %v), want 1", f, err)
	}
	_ = os.Remove(failBootFlag)

	// 5. Real `lease --platform ios --simulator --boot` boots shutdown simulator, persists lease_booted:true,
	//    and `release` shuts it down cleanly.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--boot", "--owner", "boot-ok"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("lease --boot failed: (%d, %s, %s)", code, out, errOut)
	}
	leaseData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	leaseID := fmt.Sprint(leaseData["lease_id"])
	if leaseData["lease_booted"] != true || leaseData["serial"] != simUDID || leaseData["fence"] != float64(2) {
		t.Fatalf("unexpected lease --boot data: %+v", leaseData)
	}
	rec, ok, err := store.ReadLeaseRaw(sb.stateDir, simUDID)
	if err != nil || !ok || !rec.LeaseBooted {
		t.Fatalf("lease file = (%+v, %v, %v), want LeaseBooted=true", rec, ok, err)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Booted" {
		t.Fatalf("simulator state after --boot = %q, want Booted", string(st))
	}

	code, out, errOut = sb.runDeviceSlot([]string{"release", simUDID, "--owner", "boot-ok", "--lease", leaseID}, "", iosEnv)
	if code != 0 {
		t.Fatalf("release booted sim failed: (%d, %s, %s)", code, out, errOut)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Shutdown" {
		t.Fatalf("simulator state after release = %q, want Shutdown", string(st))
	}

	// 6. Failed shutdown on release parks cleanup_pending (Platform:ios, Kind:simulator),
	//    and Plan 004 `unpark` recovers it cleanly once shutdown works again.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--boot", "--owner", "park-me"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("second lease --boot = (%d, %s, %s)", code, out, errOut)
	}
	if err := os.WriteFile(failShutFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"release", simUDID, "--owner", "park-me"}, "", iosEnv)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "cleanup_pending" {
		t.Fatalf("release with failed shutdown = (%d, %s, %s), want exit 5 cleanup_pending", code, out, errOut)
	}
	cps, err := store.ReadCleanupPending(sb.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	cp, parked := cps[simUDID]
	if !parked || cp.Platform != "ios" || cp.Kind != "simulator" || cp.DeviceSet != simSet {
		t.Fatalf("cleanup_pending marker = (%v, %+v), want ios/simulator/%s", parked, cp, simSet)
	}

	// Re-allow shutdown and recover with `unpark` (without even passing --device-set!).
	_ = os.Remove(failShutFlag)
	code, out, errOut = sb.runDeviceSlot([]string{"unpark", simUDID}, "", map[string]string{})
	if code != 0 {
		t.Fatalf("unpark after failed shutdown = (%d, %s, %s)", code, out, errOut)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Shutdown" {
		t.Fatalf("simulator state after unpark = %q, want Shutdown", string(st))
	}
	if _, err := os.Stat(store.CleanupPendingFile(sb.stateDir, simUDID)); !os.IsNotExist(err) {
		t.Fatalf("cleanup_pending marker remained after unpark")
	}

	// 7. `exec --platform ios --simulator --boot -- device-slot ios info` boots, runs nested `ios info`
	//    against the ephemeral exec lease, propagates exit 0, and shuts down on exit!
	code, out, errOut = sb.runDeviceSlot(
		[]string{"exec", "--platform", "ios", "--simulator", "--boot", "--", sb.deviceSlot, "ios", "info", "--json"},
		"", iosEnv,
	)
	if code != 0 || errOut != "" {
		t.Fatalf("exec --boot -- device-slot ios info = (%d, %q, %q)", code, out, errOut)
	}
	infoDoc := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if infoDoc["platform"] != "ios" || infoDoc["device_kind"] != "simulator" || infoDoc["model"] != "iPhone 17 Pro" {
		t.Fatalf("unexpected nested ios info output: %+v", infoDoc)
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Shutdown" {
		t.Fatalf("simulator state after exec --boot = %q, want Shutdown", string(st))
	}

	// 8. `exec --boot` with failed shutdown preserves child exit code and parks cleanup_pending.
	if err := os.WriteFile(failShutFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut = sb.runDeviceSlot(
		[]string{"exec", "--platform", "ios", "--simulator", "--boot", "--", "/bin/sh", "-c", "exit 11"},
		"", iosEnv,
	)
	if code != 11 || !strings.Contains(errOut, "cleanup warning") {
		t.Fatalf("exec --boot with failed shutdown = (code=%d, err=%q), want exit 11 + cleanup warning", code, errOut)
	}
	cps, _ = store.ReadCleanupPending(sb.stateDir)
	if cp, ok := cps[simUDID]; !ok || cp.Platform != "ios" || cp.Kind != "simulator" {
		t.Fatalf("exec --boot failed shutdown did not park ios simulator: %+v", cps)
	}
	_ = os.Remove(failShutFlag)
	code, out, errOut = sb.runDeviceSlot([]string{"unpark", simUDID}, "", iosEnv)
	if code != 0 {
		t.Fatalf("unpark after exec --boot failed shutdown = (%d, %s, %s)", code, out, errOut)
	}

	// 9. Already-booted simulator with --boot does NOT set lease_booted and does NOT boot or shut down.
	if err := os.WriteFile(stateFile, []byte("Booted"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(argsLog)
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--boot", "--owner", "already-up"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("lease --boot on already-booted sim = (%d, %s, %s)", code, out, errOut)
	}
	upData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if upData["lease_booted"] == true {
		t.Fatalf("already-booted sim unexpectedly set lease_booted=true: %+v", upData)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"release", simUDID, "--owner", "already-up"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("release already-booted sim = (%d, %s, %s)", code, out, errOut)
	}
	if raw, _ := os.ReadFile(argsLog); strings.Contains(string(raw), "bootstatus") || strings.Contains(string(raw), "shutdown") {
		t.Fatalf("already-booted sim with --boot unexpectedly ran bootstatus/shutdown:\n%s", string(raw))
	}
	if st, _ := os.ReadFile(stateFile); string(st) != "Booted" {
		t.Fatalf("already-booted sim was shut down on release: state=%q", string(st))
	}
}

func TestIOSLocalVerbsSimulatorAndPhysical(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 24 s")
	}
	sb := newSandbox(t)
	simSet := filepath.Join(sb.tmp, "sim-set")
	simContainer := filepath.Join(sb.tmp, "sim-container")
	physContainer := filepath.Join(sb.tmp, "phys-container")
	for _, d := range []string{
		simSet,
		filepath.Join(simContainer, "Documents"),
		filepath.Join(physContainer, "Documents"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(simContainer, "Documents", "state.json"), []byte(`{"v":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(physContainer, "Documents", "phys.txt"), []byte("from-physical"), 0o644); err != nil {
		t.Fatal(err)
	}

	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	physID := "F1C710A1-81F7-4BAA-8F11-102030405060"
	physUDID := "00008140-0011223344556677"
	stateFile := filepath.Join(sb.tmp, "sim-state.txt")
	argsLog := filepath.Join(sb.tmp, "xcrun-verbs.log")
	installLog := filepath.Join(sb.tmp, "install-paths.log")

	writeLocalIOSFakeXcrun(t, sb.xcrunDir, localFakeXcrunConfig{
		simUDID:        simUDID,
		simInitial:     "Booted",
		physID:         physID,
		physUDID:       physUDID,
		simContainer:   simContainer,
		physContainer:  physContainer,
		stateFile:      stateFile,
		argsLogFile:    argsLog,
		installLogFile: installLog,
	})

	// Acquire local simulator lease.
	baseEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet}
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--owner", "alice"}, "", baseEnv)
	if code != 0 {
		t.Fatalf("lease sim = (%d, %s, %s)", code, out, errOut)
	}
	simLeaseID := fmt.Sprint(asMap(t, parseJSONStrict(t, out, errOut)["data"])["lease_id"])

	simEnv := map[string]string{
		"SIMULATOR_UDID":       simUDID,
		"SIMULATOR_DEVICE_SET": simSet,
		"DEVICE_SLOT_LEASE":    simLeaseID,
		"DEVICE_SLOT_OWNER":    "alice",
	}

	// Dry-run must NOT invoke xcrun.
	_ = os.Remove(argsLog)
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--dry-run"}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios info --dry-run = (%d, %s, %s)", code, out, errOut)
	}
	dryData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if dryData["dry_run"] != true || dryData["serial"] != simUDID || dryData["lease_id"] != simLeaseID {
		t.Fatalf("unexpected local ios info --dry-run: %+v", dryData)
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		t.Fatalf("ios info --dry-run unexpectedly invoked xcrun")
	}

	// 1. ios info (same shape as remote, zero raw UDID).
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info"}, "", simEnv)
	if code != 0 || strings.Contains(out, simUDID) {
		t.Fatalf("ios info = (%d, %s, %s)", code, out, errOut)
	}
	infoData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if infoData["platform"] != "ios" || infoData["device_kind"] != "simulator" || infoData["model"] != "iPhone 17 Pro" || infoData["os_version"] != "iOS 27.0" || infoData["state"] != "booted" {
		t.Fatalf("unexpected ios info data: %+v", infoData)
	}

	// 2. ios apps.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "apps"}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios apps = (%d, %s, %s)", code, out, errOut)
	}
	appsData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if appsData["count"] != float64(1) || !strings.Contains(out, `"com.example.local"`) {
		t.Fatalf("unexpected ios apps data: %+v", appsData)
	}

	// 3. ios install (.app directory staged through ioscap.StageInstallArchive).
	appDir := filepath.Join(sb.tmp, "Demo.app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "Info.plist"), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "install", appDir}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["installed"] != true {
		t.Fatalf("ios install .app = (%d, %s, %s)", code, out, errOut)
	}
	// Verify staged path was installed (NOT raw caller path) and cleaned up afterwards.
	instRaw, err := os.ReadFile(installLog)
	if err != nil {
		t.Fatalf("read install log: %v", err)
	}
	stagedInstalledPath := strings.TrimSpace(string(instRaw))
	if stagedInstalledPath == appDir || !strings.HasSuffix(stagedInstalledPath, "Demo.app") {
		t.Fatalf("expected staged .app path, got %q", stagedInstalledPath)
	}
	if _, err := os.Stat(stagedInstalledPath); !os.IsNotExist(err) {
		t.Fatalf("staged install dir leaked after ios install: %s", stagedInstalledPath)
	}

	// 3b. ios install (.ipa zip archive staged through ioscap.StageInstallArchive).
	ipaPath := filepath.Join(sb.tmp, "Demo.ipa")
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	zf, err := zw.Create("Payload/DemoIPA.app/Info.plist")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zf.Write([]byte("<plist/>")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ipaPath, zipBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "install", ipaPath}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["installed"] != true || asMap(t, parseJSONStrict(t, out, errOut)["data"])["format"] != "ipa" {
		t.Fatalf("ios install .ipa = (%d, %s, %s)", code, out, errOut)
	}

	// 3c. --slot alias works identically to --serial.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--slot", simUDID, "--owner", "alice", "--lease", simLeaseID}, "", nil)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["model"] != "iPhone 17 Pro" {
		t.Fatalf("ios info --slot = (%d, %s, %s)", code, out, errOut)
	}

	// 4. ios launch (normal + --console with --env).
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "launch", "com.example.local"}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["pid"] != float64(4242) {
		t.Fatalf("ios launch = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "launch", "--console", "--env", "APP_MODE=test", "com.example.local"}, "", simEnv)
	if code != 0 || !strings.Contains(out, "console-line env=test") {
		t.Fatalf("ios launch --console = (%d, %q, %q)", code, out, errOut)
	}

	// 5. ios logs (-o file).
	logOut := filepath.Join(sb.tmp, "sim.ndjson")
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "logs", "com.example.local", "--duration", "2s", "-o", logOut}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios logs -o = (%d, %s, %s)", code, out, errOut)
	}
	if raw, err := os.ReadFile(logOut); err != nil || !strings.Contains(string(raw), "local-sim-log") {
		t.Fatalf("ios logs file = (%q, %v)", raw, err)
	}

	// 6. ios screenshot (both -o file and base64 JSON).
	shotOut := filepath.Join(sb.tmp, "sim-shot.png")
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "screenshot", "-o", shotOut}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["media_type"] != "image/png" {
		t.Fatalf("ios screenshot -o = (%d, %s, %s)", code, out, errOut)
	}
	if raw, err := os.ReadFile(shotOut); err != nil || !bytes.Contains(raw, []byte("LOCALSIMSHOT")) {
		t.Fatalf("ios screenshot file = (%q, %v)", raw, err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "screenshot"}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios screenshot base64 = (%d, %s, %s)", code, out, errOut)
	}
	shotData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	decodedShot, err := base64.StdEncoding.DecodeString(fmt.Sprint(shotData["png_base64"]))
	if err != nil || !bytes.Contains(decodedShot, []byte("LOCALSIMSHOT")) {
		t.Fatalf("ios screenshot base64 decode = (%q, %v)", decodedShot, err)
	}

	// 7. ios pull (preserving existing 0600 permissions) and ios push.
	pullDest := filepath.Join(sb.tmp, "pulled-state.json")
	if err := os.WriteFile(pullDest, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "pull", "com.example.local", "Documents/state.json", pullDest}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios pull = (%d, %s, %s)", code, out, errOut)
	}
	if got, err := os.ReadFile(pullDest); err != nil || string(got) != `{"v":1}` {
		t.Fatalf("pulled content = (%q, %v)", got, err)
	}
	if st, err := os.Stat(pullDest); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("ios pull widened 0600 file mode to %#o", st.Mode().Perm())
	}

	pushSrc := filepath.Join(sb.tmp, "fixture.json")
	if err := os.WriteFile(pushSrc, []byte(`{"pushed":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "push", "com.example.local", pushSrc, "Documents/fixture.json"}, "", simEnv)
	if code != 0 {
		t.Fatalf("ios push = (%d, %s, %s)", code, out, errOut)
	}
	if got, err := os.ReadFile(filepath.Join(simContainer, "Documents", "fixture.json")); err != nil || string(got) != `{"pushed":true}` {
		t.Fatalf("pushed file = (%q, %v)", got, err)
	}

	// 8. ios terminate & ios uninstall.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "terminate", "com.example.local"}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["terminated"] != true {
		t.Fatalf("ios terminate = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "uninstall", "com.example.local"}, "", simEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["uninstalled"] != true {
		t.Fatalf("ios uninstall = (%d, %s, %s)", code, out, errOut)
	}

	// 9. Local physical iOS lease via IOS_DEVICE_ID + DEVICE_SLOT_LEASE.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--physical", "--owner", "bob"}, "", baseEnv)
	if code != 0 {
		t.Fatalf("lease physical iOS = (%d, %s, %s)", code, out, errOut)
	}
	physLeaseID := fmt.Sprint(asMap(t, parseJSONStrict(t, out, errOut)["data"])["lease_id"])
	physEnv := map[string]string{
		"IOS_DEVICE_ID":     physID,
		"DEVICE_SLOT_LEASE": physLeaseID,
		"DEVICE_SLOT_OWNER": "bob",
	}

	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info"}, "", physEnv)
	if code != 0 {
		t.Fatalf("physical ios info = (%d, %s, %s)", code, out, errOut)
	}
	pInfo := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if pInfo["platform"] != "ios" || pInfo["device_kind"] != "physical" || pInfo["model"] != "iPhone 17" {
		t.Fatalf("unexpected physical ios info: %+v", pInfo)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "apps"}, "", physEnv)
	if code != 0 || !strings.Contains(out, `"com.example.phys"`) {
		t.Fatalf("physical ios apps = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "launch", "com.example.phys"}, "", physEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["pid"] != float64(6160) {
		t.Fatalf("physical ios launch = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "terminate", "com.example.phys"}, "", physEnv)
	if code != 0 {
		t.Fatalf("physical ios terminate = (%d, %s, %s)", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "logs", "com.example.phys"}, "", physEnv)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "capability_unsupported" {
		t.Fatalf("physical ios logs = (%d, %s, %s), want exit 5 capability_unsupported", code, out, errOut)
	}
	physPull := filepath.Join(sb.tmp, "phys-pulled.txt")
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "pull", "com.example.phys", "Documents/phys.txt", physPull}, "", physEnv)
	if code != 0 {
		t.Fatalf("physical ios pull = (%d, %s, %s)", code, out, errOut)
	}
	if got, err := os.ReadFile(physPull); err != nil || string(got) != "from-physical" {
		t.Fatalf("physical pulled file = (%q, %v)", got, err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "push", "com.example.phys", pushSrc, "Documents/pushed-phys.json"}, "", physEnv)
	if code != 0 {
		t.Fatalf("physical ios push = (%d, %s, %s)", code, out, errOut)
	}
	if got, err := os.ReadFile(filepath.Join(physContainer, "Documents", "pushed-phys.json")); err != nil || string(got) != `{"pushed":true}` {
		t.Fatalf("physical pushed file = (%q, %v)", got, err)
	}
}

func TestIOSLocalVerbsSecurityValidationAndPrecedence(t *testing.T) {
	sb := newSandbox(t)
	simSet := filepath.Join(sb.tmp, "sim-set")
	simContainer := filepath.Join(sb.tmp, "sim-container")
	if err := os.MkdirAll(simSet, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(simContainer, 0o755); err != nil {
		t.Fatal(err)
	}
	simUDID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	stateFile := filepath.Join(sb.tmp, "sim-state.txt")
	argsLog := filepath.Join(sb.tmp, "xcrun-sec.log")
	writeLocalIOSFakeXcrun(t, sb.xcrunDir, localFakeXcrunConfig{
		simUDID:      simUDID,
		simInitial:   "Booted",
		simContainer: simContainer,
		stateFile:    stateFile,
		argsLogFile:  argsLog,
	})

	// 1. Neither remote socket nor local lease -> backwards-compatible exit 2 invalid_input mentioning DEVICE_SLOT_IOS_SOCKET.
	code, out, errOut := sb.runDeviceSlot([]string{"ios", "info"}, "", nil)
	if code != 2 {
		t.Fatalf("cold ios info exit = %d, want 2 (out=%s err=%s)", code, out, errOut)
	}
	errObj := asMap(t, parseJSONStrict(t, out, errOut)["error"])
	if errObj["code"] != "invalid_input" || !strings.Contains(fmt.Sprint(errObj["message"]), "DEVICE_SLOT_IOS_SOCKET") {
		t.Fatalf("cold ios info error = %+v, want invalid_input mentioning DEVICE_SLOT_IOS_SOCKET", errObj)
	}

	// 2. Unleased simulator targeted via SIMULATOR_UDID -> exit 4 not_found.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info"}, "", map[string]string{
		"SIMULATOR_UDID":    simUDID,
		"DEVICE_SLOT_OWNER": "alice",
	})
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("unleased ios info = (%d, %s, %s), want exit 4 not_found", code, out, errOut)
	}

	// Lease simulator as alice.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--simulator", "--owner", "alice"}, "", map[string]string{
		"DEVICE_SLOT_SIMULATOR_SET": simSet,
	})
	if code != 0 {
		t.Fatalf("lease sim = (%d, %s, %s)", code, out, errOut)
	}
	leaseID := fmt.Sprint(asMap(t, parseJSONStrict(t, out, errOut)["data"])["lease_id"])

	// 3. Another owner -> exit 5 held_by_other.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--serial", simUDID, "--owner", "mallory"}, "", nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "held_by_other" {
		t.Fatalf("other owner ios info = (%d, %s, %s), want exit 5 held_by_other", code, out, errOut)
	}

	// 4. Mismatched --lease / DEVICE_SLOT_LEASE -> exit 5 fence_mismatch.
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--serial", simUDID, "--owner", "alice", "--lease", "sl-wrong"}, "", nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("wrong lease id ios info = (%d, %s, %s), want exit 5 fence_mismatch", code, out, errOut)
	}

	// 5. Remote socket precedence: DEVICE_SLOT_IOS_SOCKET wins over SIMULATOR_UDID when --serial/--slot absent,
	//    while explicit --serial overrides ambient DEVICE_SLOT_IOS_SOCKET, and --socket + --serial is rejected.
	//    Use a short /tmp path so AF_UNIX sun_path stays well under macOS's 104-byte limit.
	shortSockDir, err := os.MkdirTemp("/tmp", "ds-ios-prec-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortSockDir) })
	_ = os.Remove(argsLog)
	missingSock := filepath.Join(shortSockDir, "missing.sock")
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info"}, "", map[string]string{
		"DEVICE_SLOT_IOS_SOCKET": missingSock,
		"SIMULATOR_UDID":         simUDID,
		"DEVICE_SLOT_LEASE":      leaseID,
		"DEVICE_SLOT_OWNER":      "alice",
	})
	if code != 4 || !strings.Contains(out, "missing.sock") {
		t.Fatalf("remote socket precedence failed: (%d, %s, %s)", code, out, errOut)
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		t.Fatalf("remote socket precedence path unexpectedly invoked xcrun")
	}

	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--serial", simUDID, "--owner", "alice", "--lease", leaseID}, "", map[string]string{
		"DEVICE_SLOT_IOS_SOCKET": missingSock,
	})
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["model"] != "iPhone 17 Pro" {
		t.Fatalf("explicit --serial should override ambient DEVICE_SLOT_IOS_SOCKET: (%d, %s, %s)", code, out, errOut)
	}

	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--socket", missingSock, "--serial", simUDID}, "", nil)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("--socket + --serial = (%d, %s, %s), want exit 2 invalid_input", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info", "--serial", simUDID, "--slot", simUDID}, "", nil)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("--serial + --slot = (%d, %s, %s), want exit 2 invalid_input", code, out, errOut)
	}

	// 6. Local validation preserves com.apple.* denial, DYLD_* denial, '..' path denial, and archive hardening.
	simEnv := map[string]string{
		"SIMULATOR_UDID":    simUDID,
		"DEVICE_SLOT_LEASE": leaseID,
		"DEVICE_SLOT_OWNER": "alice",
	}
	_ = os.Remove(argsLog)
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "uninstall", "com.apple.mobilesafari"}, "", simEnv)
	if code != 6 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "guard_refused" {
		t.Fatalf("com.apple.* local denial = (%d, %s, %s), want exit 6 guard_refused", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "launch", "--env", "DYLD_INSERT_LIBRARIES=/tmp/x.dylib", "com.example.local"}, "", simEnv)
	if code != 6 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "guard_refused" {
		t.Fatalf("DYLD_* local denial = (%d, %s, %s), want exit 6 guard_refused", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "pull", "com.example.local", "../escape.txt", filepath.Join(sb.tmp, "out.txt")}, "", simEnv)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf(".. container path local denial = (%d, %s, %s), want exit 2 invalid_input", code, out, errOut)
	}

	// Malicious tar with escaping symlink must be rejected by ioscap.StageInstallArchive BEFORE xcrun!
	badTar := filepath.Join(sb.tmp, "evil.tar")
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	_ = tw.WriteHeader(&tar.Header{Name: "Evil.app/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "Evil.app/escape", Typeflag: tar.TypeSymlink, Linkname: "../../../etc/passwd", Mode: 0o777})
	_ = tw.Close()
	if err := os.WriteFile(badTar, tarBuf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "install", badTar}, "", simEnv)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("malicious local install tar = (%d, %s, %s), want exit 2 invalid_input", code, out, errOut)
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		t.Fatalf("denied local ios ops unexpectedly invoked xcrun")
	}

	// Failed local pull on missing container file must preserve pre-existing destination file (S3-2).
	keepDest := filepath.Join(sb.tmp, "keep-local-pull.txt")
	if err := os.WriteFile(keepDest, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "pull", "com.example.local", "Documents/does-not-exist.txt", keepDest}, "", simEnv)
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("missing file local pull = (%d, %s, %s), want exit 4 not_found", code, out, errOut)
	}
	if got, err := os.ReadFile(keepDest); err != nil || string(got) != "precious" {
		t.Fatalf("failed local ios pull clobbered pre-existing destination: (%q, %v)", got, err)
	}

	// 7. Expired lease is refused with exit 4 not_found.
	expiredRec, ok, err := store.ReadLeaseRaw(sb.stateDir, simUDID)
	if err != nil || !ok {
		t.Fatalf("read lease: %v %v", ok, err)
	}
	expiredRec.ExpiresEpoch = time.Now().Add(-10 * time.Minute).Unix()
	expiredRec.ExpiresAt = time.Unix(expiredRec.ExpiresEpoch, 0).UTC().Format(time.RFC3339)
	if err := store.WriteLeaseAtomic(sb.stateDir, simUDID, expiredRec); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ios", "info"}, "", simEnv)
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("expired local lease ios info = (%d, %s, %s), want exit 4 not_found", code, out, errOut)
	}
}
