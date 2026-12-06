package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loaful/device-slot/internal/store"
)

type fakeXcrunOpts struct {
	simJSON       string
	devicectlJSON string
	devicectlErr  string
	argsLogPath   string
	simExitCode   int
	dcExitCode    int
}

func makeFakeXcrun(t *testing.T, dir string, opts fakeXcrunOpts) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	simFile := filepath.Join(dir, "simctl.json")
	dcFile := filepath.Join(dir, "devicectl.json")
	dcStderr := filepath.Join(dir, "devicectl.stderr")
	if opts.simJSON == "" {
		opts.simJSON = `{"runtimes":[],"devices":{}}`
	}
	if opts.devicectlJSON == "" {
		opts.devicectlJSON = `{"info":{"outcome":"success","jsonVersion":4,"version":"636.3"},"result":{"devices":[]}}`
	}
	if err := os.WriteFile(simFile, []byte(opts.simJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcFile, []byte(opts.devicectlJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dcStderr, []byte(opts.devicectlErr), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
args_log=%q
if [ -n "$args_log" ]; then
  {
    printf 'argc=%%s' "$#"
    for a in "$@"; do
      printf '|%%s' "$a"
    done
    printf '\n'
  } >> "$args_log"
fi
case "$1" in
  simctl)
    if [ %d -ne 0 ]; then
      printf 'simctl fake failure\n' >&2
      exit %d
    fi
    cat %q
    exit 0
    ;;
  devicectl)
    if [ -s %q ]; then
      cat %q >&2
    fi
    if [ %d -ne 0 ]; then
      exit %d
    fi
    cat %q
    exit 0
    ;;
esac
printf 'unexpected xcrun subcommand: %%s\n' "$*" >&2
exit 99
`, opts.argsLogPath, opts.simExitCode, opts.simExitCode, simFile, dcStderr, dcStderr, opts.dcExitCode, opts.dcExitCode, dcFile)
	p := filepath.Join(dir, "xcrun")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertOnlyFixedXcrunListCommands(t *testing.T, logPath, expectedSimSet string) {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read xcrun args log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		t.Fatalf("expected at least one xcrun invocation")
	}
	wantSim := "argc=5|simctl|--set|" + expectedSimSet + "|list|-j"
	wantDC := "argc=7|devicectl|list|devices|--json-output|-|--timeout|5"
	for _, line := range lines {
		if line != wantSim && line != wantDC {
			t.Fatalf("xcrun executed forbidden or unexpected command %q (allowed strictly %q or %q)", line, wantSim, wantDC)
		}
		if strings.Contains(strings.ToLower(line), "booted") {
			t.Fatalf("xcrun invocation referenced forbidden 'booted' selector: %q", line)
		}
	}
}

func TestIOSSimulatorDiscoveryLeaseRenewReleaseAndExecEndToEnd(t *testing.T) {
	sb := newSandbox(t)
	// Include both spaces and an apostrophe to exercise POSIX single-quote escaping in --export-env.
	simSet := filepath.Join(sb.tmp, "sim's sets", "pool 1")
	if err := os.MkdirAll(simSet, 0o755); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(sb.tmp, "xcrun-sim.log")
	simBooted := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simShutdown := "7535918F-455F-4792-B342-23A97286BC35"

	makeFakeXcrun(t, sb.xcrunDir, fakeXcrunOpts{
		argsLogPath: argsLog,
		simJSON: fmt.Sprintf(`{
  "runtimes": [
    {"identifier": "com.apple.CoreSimulator.SimRuntime.iOS-27-0", "platform": "iOS", "name": "iOS 27.0"},
    {"identifier": "com.apple.CoreSimulator.SimRuntime.watchOS-12-0", "platform": "watchOS", "name": "watchOS 12.0"}
  ],
  "devices": {
    "com.apple.CoreSimulator.SimRuntime.iOS-27-0": [
      {"udid": %q, "name": "iPhone 17 Pro", "state": "Booted", "isAvailable": true, "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"},
      {"udid": %q, "name": "iPad Pro 11-inch", "state": "Shutdown", "isAvailable": true, "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPad-Pro-11-inch"},
      {"udid": "UNAVAIL-9999", "name": "Old Sim", "state": "Shutdown", "isAvailable": false, "deviceTypeIdentifier": "com.apple.CoreSimulator.SimDeviceType.iPhone-15"}
    ],
    "com.apple.CoreSimulator.SimRuntime.watchOS-12-0": [
      {"udid": "WATCH-SIM-1", "name": "Apple Watch", "state": "Booted", "isAvailable": true}
    ]
  }
}`, simBooted, simShutdown),
	})

	// Pure-iOS environment: NO adb binary configured at all.
	iosEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet}

	// 1. Discovery (`ls --platform ios`) returns booted iPhone + shutdown iPad (never watchOS or unavailable).
	code, out, errOut := sb.runDeviceSlot([]string{"ls", "--platform", "ios"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("ls --platform ios failed: code=%d out=%q err=%q", code, out, errOut)
	}
	lsData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	items := asSlice(t, lsData["items"])
	if len(items) != 2 {
		t.Fatalf("expected 2 iOS simulators, got %d: %v", len(items), items)
	}
	byID := map[string]map[string]any{}
	for _, raw := range items {
		m := asMap(t, raw)
		byID[fmt.Sprint(m["id"])] = m
	}
	if byID[simBooted]["state"] != "free" || byID[simBooted]["device_set"] != simSet || byID[simBooted]["backend"] != "sim:"+simBooted {
		t.Fatalf("booted simulator ls item = %+v", byID[simBooted])
	}
	if byID[simShutdown]["state"] != "absent" || byID[simShutdown]["absent"] != "shutdown" || byID[simShutdown]["role"] != "tablet" {
		t.Fatalf("shutdown simulator ls item = %+v", byID[simShutdown])
	}

	// 2. Leasing the shutdown tablet fails with exit 5 slot_offline and an explicit --set + UDID hint.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--platform", "ios", "--tablet", "--owner", "tab-owner"}, "", iosEnv)
	if code != 5 {
		t.Fatalf("shutdown tablet lease code=%d out=%q err=%q, want 5", code, out, errOut)
	}
	errObj := asMap(t, parseJSONStrict(t, out, errOut)["error"])
	if errObj["code"] != "slot_offline" || !strings.Contains(fmt.Sprint(errObj["hint"]), simShutdown) || strings.Contains(fmt.Sprint(errObj["hint"]), "boot booted") {
		t.Fatalf("unexpected shutdown tablet error: %+v", errObj)
	}

	// 3. Lease via `--export-env` and eval it in real /bin/sh (handling spaces in SIMULATOR_DEVICE_SET!),
	// verify renew advances expires_at without bumping fence, exercise CLI --takeover
	// advancing fence 1 -> 2, and release cleanly.
	evalScript := fmt.Sprintf(
		`set -eu; `+
			`slot_env="$("%s" lease --simulator --owner sim-sh --ttl 5m --export-env)"; `+
			`eval "$slot_env"; `+
			`printf '%%s|%%s|%%s\n' "$SIMULATOR_UDID" "$SIMULATOR_DEVICE_SET" "$DEVICE_SLOT_LEASE"`,
		sb.deviceSlot,
	)
	shCmd := exec.Command("/bin/sh", "-c", evalScript)
	shCmd.Env = sb.envList("", iosEnv, true)
	shOut, err := shCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shell eval lease failed: %v\noutput=%s", err, shOut)
	}
	parts := strings.Split(strings.TrimSpace(string(shOut)), "|")
	if len(parts) != 3 || parts[0] != simBooted || parts[1] != simSet || !strings.HasPrefix(parts[2], "sl-") {
		t.Fatalf("unexpected eval exports: %q", string(shOut))
	}
	lease1 := parts[2]
	origRec, ok, err := store.ReadLeaseRaw(sb.stateDir, simBooted)
	if err != nil || !ok {
		t.Fatalf("read initial sim lease: ok=%v err=%v", ok, err)
	}

	// Renew with exported DEVICE_SLOT_LEASE extends expires_at and keeps fence == 1.
	renewEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet, "DEVICE_SLOT_LEASE": lease1}
	code, out, errOut = sb.runDeviceSlot([]string{"renew", simBooted, "--owner", "sim-sh", "--ttl", "30m"}, "", renewEnv)
	if code != 0 {
		t.Fatalf("renew sim failed: code=%d out=%q err=%q", code, out, errOut)
	}
	rnData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if rnData["fence"] != float64(1) || rnData["platform"] != "ios" || fmt.Sprint(rnData["expires_at"]) == origRec.ExpiresAt {
		t.Fatalf("unexpected renew response: %+v (orig expires=%s)", rnData, origRec.ExpiresAt)
	}

	// CLI --takeover on iOS simulator advances fence 1 -> 2 and preserves exports.
	code, out, errOut = sb.runDeviceSlot([]string{
		"lease", "--platform", "ios", "--slot", simBooted, "--takeover",
		"--replace-lease", lease1, "--replace-fence", "1", "--owner", "sim-sh", "--ttl", "10m",
	}, "", iosEnv)
	if code != 0 {
		t.Fatalf("takeover sim failed: code=%d out=%q err=%q", code, out, errOut)
	}
	tkData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	lease2 := fmt.Sprint(tkData["lease_id"])
	tkExports := asMap(t, tkData["exports"])
	if tkData["fence"] != float64(2) || lease2 == lease1 || tkExports["SIMULATOR_UDID"] != simBooted || tkExports["SIMULATOR_DEVICE_SET"] != simSet {
		t.Fatalf("unexpected takeover response: %+v", tkData)
	}

	// Generation-scoped release frees the takeover winner cleanly.
	code, out, errOut = sb.runDeviceSlot([]string{"release", simBooted, "--owner", "sim-sh", "--lease", lease2, "--fence", "2"}, "", iosEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("release sim failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Idempotent second release of unleased simulator succeeds with released:false, changed:false.
	code, out, errOut = sb.runDeviceSlot([]string{"release", simBooted, "--owner", "sim-sh"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("second release failed: code=%d out=%q err=%q", code, out, errOut)
	}
	relData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if relData["released"] != false || relData["changed"] != false {
		t.Fatalf("expected idempotent release no-op, got %+v", relData)
	}

	// 4. One-shot `exec --simulator`: injects explicit SIMULATOR_UDID, SIMULATOR_DEVICE_SET,
	// DEVICE_SLOT_LEASE into child ONLY, strips stale ANDROID_SERIAL / IOS_DEVICE_ID,
	// propagates child exit code, cleans up lease, and preserves monotonic fence (2 -> 3).
	marker := filepath.Join(sb.tmp, "sim-exec-env.txt")
	childCmd := fmt.Sprintf(
		`printf '%%s|%%s|%%s|%%s|%%s\n' "$SIMULATOR_UDID" "$SIMULATOR_DEVICE_SET" "$DEVICE_SLOT_LEASE" "${ANDROID_SERIAL:-unset}" "${IOS_DEVICE_ID:-unset}" > %q; `+
			`test -f "%s/leases/${SIMULATOR_UDID}.json" || exit 91; `+
			`exit 13`,
		marker, sb.stateDir,
	)
	execEnv := map[string]string{
		"DEVICE_SLOT_SIMULATOR_SET": simSet,
		"ANDROID_SERIAL":            "stale-android",
		"IOS_DEVICE_ID":             "stale-ios-phys",
	}
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--simulator", "--", "/bin/sh", "-c", childCmd}, "", execEnv)
	if code != 13 || out != "" || errOut != "" {
		t.Fatalf("exec --simulator = (code=%d, out=%q, err=%q), want exit 13", code, out, errOut)
	}
	obs, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("child observation missing: %v", err)
	}
	obsParts := strings.Split(strings.TrimSpace(string(obs)), "|")
	if len(obsParts) != 5 || obsParts[0] != simBooted || obsParts[1] != simSet || !strings.HasPrefix(obsParts[2], "sl-") || obsParts[3] != "unset" || obsParts[4] != "unset" {
		t.Fatalf("unexpected child exec env: %q", string(obs))
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, simBooted)); !os.IsNotExist(err) {
		t.Fatalf("simulator lease survived exec teardown: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, simBooted)
	if err != nil || fence != 3 {
		t.Fatalf("persisted simulator fence after lease+takeover+exec = (%d, %v), want 3", fence, err)
	}

	// Verify xcrun ONLY ever received the two fixed read-only list commands.
	assertOnlyFixedXcrunListCommands(t, argsLog, simSet)
}

func TestIOSPhysicalDeviceDiscoveryLeaseRenewReleaseAndExecEndToEnd(t *testing.T) {
	sb := newSandbox(t)
	simSet := filepath.Join(sb.tmp, "empty-set")
	argsLog := filepath.Join(sb.tmp, "xcrun-phys.log")
	physID := "F1C710A1-81F7-4BAA-8F11-102030405060"
	physHWUDID := "00008140-0011223344556677"
	unpairedID := "E9A1B2C3-1111-2222-3333-444455556666"

	makeFakeXcrun(t, sb.xcrunDir, fakeXcrunOpts{
		argsLogPath:  argsLog,
		devicectlErr: "Name        Identifier                             State      Reality\nLab iPhone  F1C710A1-81F7-4BAA-8F11-102030405060   connected  physical\n",
		devicectlJSON: fmt.Sprintf(`{
  "info": {"outcome": "success", "jsonVersion": 4, "version": "636.3"},
  "result": {
    "devices": [
      {
        "identifier": %q,
        "connectionProperties": {"pairingState": "paired", "tunnelState": "connected", "transportType": "wired"},
        "deviceProperties": {"name": "Lab iPhone", "developerModeStatus": "enabled"},
        "hardwareProperties": {"deviceType": "iPhone", "marketingName": "Example iPhone", "platform": "iOS", "reality": "physical", "udid": %q}
      },
      {
        "identifier": %q,
        "connectionProperties": {"pairingState": "unpaired", "tunnelState": "unavailable"},
        "deviceProperties": {"name": "Unpaired iPad"},
        "hardwareProperties": {"deviceType": "iPad", "marketingName": "iPad Air", "platform": "iPadOS", "reality": "physical", "udid": "00009999-0001"}
      },
      {
        "identifier": "SIM-DUP-1111",
        "connectionProperties": {"pairingState": "paired", "transportType": "sameMachine"},
        "deviceProperties": {"name": "Simulated iPhone"},
        "hardwareProperties": {"deviceType": "iPhone", "platform": "iOS", "reality": "simulated", "udid": "SIM-DUP-1111"}
      },
      {
        "identifier": "WATCH-PHYS-1111",
        "connectionProperties": {"pairingState": "paired", "tunnelState": "connected"},
        "deviceProperties": {"name": "Apple Watch"},
        "hardwareProperties": {"deviceType": "appleWatch", "platform": "watchOS", "reality": "physical", "udid": "00008310-0001"}
      }
    ]
  }
}`, physID, physHWUDID, unpairedID),
	})

	iosEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet}

	// 1. Discovery lists only physical iOS devices (excludes simulated + watchOS) despite devicectl stderr table.
	code, out, errOut := sb.runDeviceSlot([]string{"ls", "--platform", "ios"}, "", iosEnv)
	if code != 0 {
		t.Fatalf("ls --platform ios failed: code=%d out=%q err=%q", code, out, errOut)
	}
	items := asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])
	if len(items) != 2 {
		t.Fatalf("expected 2 physical iOS devices, got %d: %v", len(items), items)
	}

	// 2. Lease via `--export-env`, eval in /bin/sh, verify renew extends expires_at, and release.
	evalScript := fmt.Sprintf(
		`set -eu; `+
			`slot_env="$("%s" lease --platform ios --physical --owner phys-sh --ttl 5m --export-env)"; `+
			`eval "$slot_env"; `+
			`printf '%%s|%%s|%%s\n' "$IOS_DEVICE_ID" "$IOS_DEVICE_UDID" "$DEVICE_SLOT_LEASE"`,
		sb.deviceSlot,
	)
	shCmd := exec.Command("/bin/sh", "-c", evalScript)
	shCmd.Env = sb.envList("", iosEnv, true)
	shOut, err := shCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("physical iOS shell eval lease failed: %v\noutput=%s", err, shOut)
	}
	parts := strings.Split(strings.TrimSpace(string(shOut)), "|")
	if len(parts) != 3 || parts[0] != physID || parts[1] != physHWUDID || !strings.HasPrefix(parts[2], "sl-") {
		t.Fatalf("unexpected physical iOS eval exports: %q", string(shOut))
	}
	origRec, ok, err := store.ReadLeaseRaw(sb.stateDir, physID)
	if err != nil || !ok {
		t.Fatalf("read initial physical iOS lease: ok=%v err=%v", ok, err)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"renew", physID, "--owner", "phys-sh", "--ttl", "30m"}, "", map[string]string{
		"DEVICE_SLOT_SIMULATOR_SET": simSet,
		"DEVICE_SLOT_LEASE":         parts[2],
	})
	if code != 0 {
		t.Fatalf("renew physical iOS failed: code=%d out=%q err=%q", code, out, errOut)
	}
	rnData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if rnData["fence"] != float64(1) || rnData["platform"] != "ios" || fmt.Sprint(rnData["expires_at"]) == origRec.ExpiresAt {
		t.Fatalf("unexpected physical iOS renew response: %+v (orig=%s)", rnData, origRec.ExpiresAt)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"release", physID, "--owner", "phys-sh", "--lease", parts[2]}, "", iosEnv)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("release physical iOS failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// 3. One-shot `exec --platform ios --physical`: injects IOS_DEVICE_ID, IOS_DEVICE_UDID,
	// DEVICE_SLOT_LEASE, strips stale ANDROID_SERIAL / SIMULATOR_UDID, returns exit status,
	// removes lease, and preserves monotonic fence (1 -> 2).
	marker := filepath.Join(sb.tmp, "phys-exec-env.txt")
	childCmd := fmt.Sprintf(
		`printf '%%s|%%s|%%s|%%s|%%s\n' "$IOS_DEVICE_ID" "$IOS_DEVICE_UDID" "$DEVICE_SLOT_LEASE" "${ANDROID_SERIAL:-unset}" "${SIMULATOR_UDID:-unset}" > %q; exit 9`,
		marker,
	)
	execEnv := map[string]string{
		"DEVICE_SLOT_SIMULATOR_SET": simSet,
		"ANDROID_SERIAL":            "stale-android",
		"SIMULATOR_UDID":            "stale-sim",
	}
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--platform", "ios", "--physical", "--", "/bin/sh", "-c", childCmd}, "", execEnv)
	if code != 9 || out != "" || errOut != "" {
		t.Fatalf("exec --platform ios --physical = (code=%d, out=%q, err=%q), want exit 9", code, out, errOut)
	}
	obs, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("child observation missing: %v", err)
	}
	obsParts := strings.Split(strings.TrimSpace(string(obs)), "|")
	if len(obsParts) != 5 || obsParts[0] != physID || obsParts[1] != physHWUDID || !strings.HasPrefix(obsParts[2], "sl-") || obsParts[3] != "unset" || obsParts[4] != "unset" {
		t.Fatalf("unexpected physical child exec env: %q", string(obs))
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, physID)); !os.IsNotExist(err) {
		t.Fatalf("physical iOS lease survived exec teardown: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, physID)
	if err != nil || fence != 2 {
		t.Fatalf("persisted physical iOS fence = (%d, %v), want 2", fence, err)
	}

	assertOnlyFixedXcrunListCommands(t, argsLog, simSet)
}

func TestIOSRemoteRefusedViaCLI(t *testing.T) {
	sb := newSandbox(t)
	simSet := filepath.Join(sb.tmp, "sim-set")
	simID := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	physID := "F1C710A1-81F7-4BAA-8F11-102030405060"

	makeFakeXcrun(t, sb.xcrunDir, fakeXcrunOpts{
		simJSON:       fmt.Sprintf(`{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"iPhone 17 Pro","state":"Booted","isAvailable":true}]}}`, simID),
		devicectlJSON: fmt.Sprintf(`{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[{"identifier":%q,"connectionProperties":{"pairingState":"paired","tunnelState":"connected"},"deviceProperties":{"name":"Lab iPhone"},"hardwareProperties":{"deviceType":"iPhone","platform":"iOS","reality":"physical","udid":"00008140-0001"}}]}}`, physID),
	})
	iosEnv := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": simSet}

	cases := [][]string{
		{"lease", "--platform", "ios", "--transport", "remote", "--owner", "caller"},
		{"lease", "--platform", "ios", "--transport", "auto", "--owner", "caller"},
		{"lease", "--platform", "ios", "--transport", "p2p", "--owner", "caller"},
		{"lease", "--platform", "ios", "--transport", "relay", "--owner", "caller"},
		{"lease", "--simulator", "--transport", "remote", "--owner", "caller"},
		{"lease", "--slot", simID, "--transport", "remote", "--owner", "caller"},
		{"lease", "--slot", physID, "--transport", "p2p", "--owner", "caller"},
		{"lease", "--takeover", "--platform", "ios", "--slot", simID, "--replace-lease", "sl-1", "--replace-fence", "1", "--transport", "remote", "--owner", "caller"},
		{"exec", "--platform", "ios", "--transport", "remote", "--", "true"},
		{"exec", "--simulator", "--transport", "relay", "--", "true"},
		{"exec", "--slot", physID, "--transport", "remote", "--", "true"},
	}
	for _, args := range cases {
		code, out, errOut := sb.runDeviceSlot(args, "", iosEnv)
		if code != 5 {
			t.Fatalf("%v exit = %d, want 5 (out=%q err=%q)", args, code, out, errOut)
		}
		errObj := asMap(t, parseJSONStrict(t, out, errOut)["error"])
		if errObj["code"] != "capability_unsupported" {
			t.Fatalf("%v error code = %v, want capability_unsupported", args, errObj["code"])
		}
		details := asMap(t, errObj["details"])
		if details["platform"] != "ios" {
			t.Fatalf("%v error details.platform = %v, want ios", args, details["platform"])
		}
	}

	// Config-declared remote iOS slot fails closed even with default --transport local.
	cfgPath := filepath.Join(sb.tmp, "remote-ios-config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"slots":[{"serial":"SIM-REMOTE-99","platform":"ios","kind":"simulator","transport":"remote"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--slot", "SIM-REMOTE-99", "--owner", "caller"}, "", map[string]string{"DEVICE_SLOT_CONFIG": cfgPath})
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "capability_unsupported" {
		t.Fatalf("config remote iOS refusal = (code=%d, out=%q, err=%q), want exit 5 capability_unsupported", code, out, errOut)
	}

	// Zero leases or fences created by any remote refusal.
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("remote iOS refusals created state dir %s", sb.stateDir)
	}
}

func TestIOSSelectorValidationAndLegacyAdbSlotIsolation(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	xcrunLog := filepath.Join(sb.tmp, "legacy-xcrun.log")
	makeFakeXcrun(t, sb.xcrunDir, fakeXcrunOpts{argsLogPath: xcrunLog})

	badCombos := [][]string{
		{"lease", "--platform", "android", "--simulator"},
		{"lease", "--platform", "ios", "--emulator"},
		{"lease", "--platform", "ios", "--fold"},
		{"lease", "--platform", "android", "--device-set", "/tmp/set"},
		{"lease", "--physical", "--device-set", "/tmp/set"},
		{"lease", "--simulator", "--physical"},
		{"exec", "--platform", "android", "--simulator", "--", "true"},
		{"ls", "--platform", "android", "--device-set", "/tmp/set"},
	}
	for _, args := range badCombos {
		code, out, errOut := sb.runDeviceSlot(args, fakeADB, nil)
		if code != 2 {
			t.Fatalf("%v exit = %d, want 2 usage_error (out=%q err=%q)", args, code, out, errOut)
		}
		if asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "usage_error" {
			t.Fatalf("%v got %s, want usage_error", args, out)
		}
	}

	// Legacy adb-slot refuses iOS flags and never invokes xcrun on ls / lease / doctor.
	for _, args := range [][]string{
		{"ls", "--platform", "ios"},
		{"lease", "--simulator"},
		{"lease", "--platform", "ios"},
		{"doctor", "--device-set", "/tmp/set"},
	} {
		code, out, errOut := sb.runAdbSlot(args, fakeADB, nil)
		if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "usage_error" {
			t.Fatalf("adb-slot %v got code=%d out=%q err=%q, want exit 2 usage_error", args, code, out, errOut)
		}
	}
	for _, args := range [][]string{{"ls"}, {"doctor"}, {"lease", "--dry-run", "--owner", "legacy"}} {
		code, out, errOut := sb.runAdbSlot(args, fakeADB, nil)
		if code != 0 {
			t.Fatalf("adb-slot %v failed: code=%d out=%q err=%q", args, code, out, errOut)
		}
	}
	if _, err := os.Stat(xcrunLog); !os.IsNotExist(err) {
		t.Fatalf("legacy adb-slot unexpectedly invoked xcrun: log exists at %s", xcrunLog)
	}

	// S4 regression: legacy adb-slot self-description (version, help, schema)
	// must stay strictly Android-only without advertising iOS capabilities or flags.
	code, out, errOut := sb.runAdbSlot([]string{"version"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot version failed: code=%d out=%q err=%q", code, out, errOut)
	}
	if strings.Contains(out, "local_ios_leasing") {
		t.Fatalf("adb-slot version unexpectedly advertised local_ios_leasing: %s", out)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"version"}, fakeADB, nil)
	if code != 0 || !strings.Contains(out, "local_ios_leasing") {
		t.Fatalf("device-slot version should advertise local_ios_leasing: code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--help", "--pretty"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot lease --help failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, forbidden := range []string{"--platform", "--simulator", "--device-set", "--transport"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("adb-slot lease --help unexpectedly advertised %q:\n%s", forbidden, out)
		}
	}
	code, out, errOut = sb.runAdbSlot([]string{"schema", "lease"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot schema lease failed: code=%d out=%q err=%q", code, out, errOut)
	}
	for _, forbidden := range []string{`"platform"`, `"simulator"`, `"device-set"`, `"transport"`} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("adb-slot schema lease unexpectedly advertised %s:\n%s", forbidden, out)
		}
	}
}

func TestIOSDeviceSetStrictScopingAndCrossPlatformExportEnvSwitching(t *testing.T) {
	sb := newSandbox(t)
	wantedSet := filepath.Join(sb.tmp, "wanted's set")
	configuredSet := filepath.Join(sb.tmp, "configured-set")
	if err := os.MkdirAll(wantedSet, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(configuredSet, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nPIXEL device model:Pixel\n",
	})

	simWanted := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simConfigured := "7535918F-455F-4792-B342-23A97286BC35"
	physWithUDID := "F1C710A1-81F7-4BAA-8F11-102030405060"
	physNoUDID := "E9A1B2C3-1111-2222-3333-444455556666"
	argsLog := filepath.Join(sb.tmp, "scoped-xcrun.log")

	// Set-aware fake xcrun returning simWanted only for wantedSet and simConfigured only for configuredSet.
	script := fmt.Sprintf(`#!/bin/sh
{
  printf 'argc=%%s' "$#"
  for a in "$@"; do
    printf '|%%s' "$a"
  done
  printf '\n'
} >> %q
if [ "$1" = "simctl" ]; then
  if [ "$2" = "--set" ] && [ "$3" = %q ]; then
    printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"Wanted Sim","state":"Booted","isAvailable":true}]}}\n'
    exit 0
  fi
  if [ "$2" = "--set" ] && [ "$3" = %q ]; then
    printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"Configured Sim","state":"Booted","isAvailable":true}]}}\n'
    exit 0
  fi
  printf '{"runtimes":[],"devices":{}}\n'
  exit 0
fi
if [ "$1" = "devicectl" ]; then
  cat <<'JSON'
{
  "info": {"outcome": "success", "jsonVersion": 4},
  "result": {
    "devices": [
      {
        "identifier": %q,
        "connectionProperties": {"pairingState": "paired", "tunnelState": "connected", "transportType": "wired"},
        "deviceProperties": {"name": "Phone With UDID", "developerModeStatus": "enabled"},
        "hardwareProperties": {"deviceType": "iPhone", "platform": "iOS", "reality": "physical", "udid": "00008140-0001"}
      },
      {
        "identifier": %q,
        "connectionProperties": {"pairingState": "paired", "tunnelState": "connected", "transportType": "wired"},
        "deviceProperties": {"name": "Phone Without UDID", "developerModeStatus": "enabled"},
        "hardwareProperties": {"deviceType": "iPhone", "platform": "iOS", "reality": "physical"}
      }
    ]
  }
}
JSON
  exit 0
fi
exit 1
`, argsLog, wantedSet, simWanted, configuredSet, simConfigured, physWithUDID, physNoUDID)
	if err := os.WriteFile(filepath.Join(sb.xcrunDir, "xcrun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// S1-A regression: `lease --device-set <wanted>` without --simulator or --platform ios
	// must NOT select Android PIXEL; it must select the simulator in <wanted>.
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--device-set", wantedSet, "--owner", "probe", "--dry-run"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("lease --device-set failed: code=%d out=%q err=%q", code, out, errOut)
	}
	d := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if d["platform"] != "ios" || d["serial"] != simWanted || d["device_set"] != wantedSet {
		t.Fatalf("lease --device-set selected wrong slot: %+v", d)
	}

	// S1-B regression: with a simulator configured in <configuredSet>, passing
	// `--device-set <wantedSet>` must NOT query or grant <configuredSet>.
	cfgPath := filepath.Join(sb.tmp, "cfg.json")
	cfgBody := fmt.Sprintf(`{"slots":[{"serial":"PIXEL"},{"serial":%q,"platform":"ios","kind":"simulator","device_set":%q}]}`, simConfigured, configuredSet)
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(argsLog)
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--simulator", "--device-set", wantedSet, "--owner", "probe", "--dry-run"}, fakeADB, map[string]string{"DEVICE_SLOT_CONFIG": cfgPath})
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "slot_offline" {
		t.Fatalf("mismatched configured set lease got code=%d out=%q err=%q, want exit 5 slot_offline", code, out, errOut)
	}
	if rawLog, err := os.ReadFile(argsLog); err == nil && strings.Contains(string(rawLog), configuredSet) {
		t.Fatalf("xcrun unexpectedly queried configuredSet %q when --device-set %q was requested:\n%s", configuredSet, wantedSet, string(rawLog))
	}
	// Explicit serial from a different configured set fails with exit 4 not_found.
	code, out, errOut = sb.runDeviceSlot([]string{"lease", "--slot", simConfigured, "--device-set", wantedSet, "--owner", "probe", "--dry-run"}, fakeADB, map[string]string{"DEVICE_SLOT_CONFIG": cfgPath})
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("mismatched explicit slot --device-set got code=%d out=%q err=%q, want exit 4 not_found", code, out, errOut)
	}
	// `ls --device-set <wantedSet>` excludes Android and configuredSet simulators.
	code, out, errOut = sb.runDeviceSlot([]string{"ls", "--device-set", wantedSet}, fakeADB, map[string]string{"DEVICE_SLOT_CONFIG": cfgPath})
	if code != 0 || len(asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])) != 0 {
		t.Fatalf("ls --device-set with non-matching config got code=%d out=%q err=%q, want 0 items", code, out, errOut)
	}

	// S2 regression: switching platforms in one shell via native `--export-env`
	// unsets stale DEVICE_SLOT_LEASE / SIMULATOR_* / optional IOS_DEVICE_UDID
	// so subsequent renew/release target the current lease cleanly.
	switchScript := fmt.Sprintf(`set -eu
slot_env="$("%s" lease --device-set %q --owner switcher --ttl 5m --export-env)" && eval "$slot_env"
test "$SIMULATOR_UDID" = %q
test "$SIMULATOR_DEVICE_SET" = %q
"%s" release --owner switcher >/dev/null

slot_env="$("%s" lease --platform android --owner switcher --ttl 5m --export-env)" && eval "$slot_env"
test "$ANDROID_SERIAL" = "PIXEL"
test -z "${DEVICE_SLOT_LEASE:-}"
test -z "${SIMULATOR_UDID:-}"
test -z "${SIMULATOR_DEVICE_SET:-}"
"%s" renew PIXEL --owner switcher --ttl 15m >/dev/null
"%s" release PIXEL --owner switcher >/dev/null

slot_env="$("%s" lease --slot %q --owner switcher --ttl 5m --export-env)" && eval "$slot_env"
test "$IOS_DEVICE_ID" = %q
test "$IOS_DEVICE_UDID" = "00008140-0001"
"%s" release %q --owner switcher >/dev/null

slot_env="$("%s" lease --slot %q --owner switcher --ttl 5m --export-env)" && eval "$slot_env"
test "$IOS_DEVICE_ID" = %q
test -z "${IOS_DEVICE_UDID:-}"
"%s" release %q --owner switcher >/dev/null
printf 'switch-ok\n'
`, sb.deviceSlot, wantedSet, simWanted, wantedSet, sb.deviceSlot,
		sb.deviceSlot, sb.deviceSlot, sb.deviceSlot,
		sb.deviceSlot, physWithUDID, physWithUDID, sb.deviceSlot, physWithUDID,
		sb.deviceSlot, physNoUDID, physNoUDID, sb.deviceSlot, physNoUDID)
	shCmd := exec.Command("/bin/sh", "-c", switchScript)
	shCmd.Env = sb.envList(fakeADB, nil, true)
	shOut, err := shCmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(shOut)) != "switch-ok" {
		t.Fatalf("cross-platform --export-env switch failed: err=%v out=%q", err, string(shOut))
	}

	// Verify PIXEL and both iOS devices are free after the shell sequence.
	code, out, errOut = sb.runDeviceSlot([]string{"ls", "--platform", "android"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("ls android after switch failed: %d %s %s", code, out, errOut)
	}
	androidItems := asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])
	if len(androidItems) != 1 || asMap(t, androidItems[0])["state"] != "free" {
		t.Fatalf("PIXEL should be free after switch release, got %+v", androidItems)
	}

	// Legacy adb-slot `--export-env` still prints strictly 2 lines (no unset line).
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "legacy-exp", "--export-env"}, fakeADB, nil)
	if code != 0 || errOut != "" {
		t.Fatalf("adb-slot --export-env failed: code=%d out=%q err=%q", code, out, errOut)
	}
	legacyLines := strings.Split(strings.TrimSpace(out), "\n")
	if len(legacyLines) != 2 || !strings.HasPrefix(legacyLines[0], "export ANDROID_SERIAL=") || !strings.HasPrefix(legacyLines[1], "export ADB_SLOT_LEASE=") {
		t.Fatalf("legacy adb-slot --export-env ABI drifted: %q", out)
	}
}

func TestIOSDeviceSetBoundaryWhitespacePreservedAndWhitespaceOnlyRejected(t *testing.T) {
	sb := newSandbox(t)
	poolPlain := filepath.Join(sb.tmp, "pool")
	poolTrailing := filepath.Join(sb.tmp, "pool ")
	if err := os.MkdirAll(poolPlain, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(poolTrailing, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nPIXEL device model:Pixel\n",
	})

	simPlain := "589C0CBE-9DBE-4537-8961-C899FAAAF66C"
	simTrailing := "7535918F-455F-4792-B342-23A97286BC35"
	argsLog := filepath.Join(sb.tmp, "ws-xcrun.log")

	script := fmt.Sprintf(`#!/bin/sh
{
  printf 'argc=%%s' "$#"
  for a in "$@"; do
    printf '|%%s' "$a"
  done
  printf '\n'
} >> %q
if [ "$1" = "simctl" ]; then
  if [ "$2" = "--set" ] && [ "$3" = %q ]; then
    printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"Plain Sim","state":"Booted","isAvailable":true}]}}\n'
    exit 0
  fi
  if [ "$2" = "--set" ] && [ "$3" = %q ]; then
    printf '{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"Trailing Space Sim","state":"Booted","isAvailable":true}]}}\n'
    exit 0
  fi
  printf '{"runtimes":[],"devices":{}}\n'
  exit 0
fi
if [ "$1" = "devicectl" ]; then
  printf '{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[]}}\n'
  exit 0
fi
exit 1
`, argsLog, poolPlain, simPlain, poolTrailing, simTrailing)
	if err := os.WriteFile(filepath.Join(sb.xcrunDir, "xcrun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Trailing space in --device-set must select simTrailing (not trimmed poolPlain)
	// and pass exact untrimmed argv to xcrun simctl --set.
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--device-set", poolTrailing, "--dry-run", "--owner", "probe"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("lease --device-set %q failed: code=%d out=%q err=%q", poolTrailing, code, out, errOut)
	}
	d := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	exports := asMap(t, d["exports"])
	if d["serial"] != simTrailing || d["device_set"] != poolTrailing || exports["SIMULATOR_DEVICE_SET"] != poolTrailing {
		t.Fatalf("trailing-space --device-set returned %+v, want serial=%s device_set=%q", d, simTrailing, poolTrailing)
	}
	rawLog, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read xcrun log: %v", err)
	}
	wantLine := "argc=5|simctl|--set|" + poolTrailing + "|list|-j"
	if strings.TrimSpace(string(rawLog)) != wantLine {
		t.Fatalf("xcrun argv log = %q, want %q", strings.TrimSpace(string(rawLog)), wantLine)
	}

	// Whitespace-only --device-set must fail closed with exit 2 invalid_input
	// with zero xcrun invocations and never fall back to Android PIXEL.
	_ = os.Remove(argsLog)
	for _, args := range [][]string{
		{"lease", "--device-set", "   ", "--dry-run", "--owner", "probe"},
		{"ls", "--device-set", "   "},
		{"exec", "--device-set", "   ", "--dry-run", "--", "true"},
		{"doctor", "--device-set", "   "},
	} {
		code, out, errOut := sb.runDeviceSlot(args, fakeADB, nil)
		if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
			t.Fatalf("%v got code=%d out=%q err=%q, want exit 2 invalid_input", args, code, out, errOut)
		}
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		t.Fatalf("whitespace-only --device-set unexpectedly invoked xcrun")
	}
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("whitespace-only --device-set unexpectedly created state dir")
	}
}
