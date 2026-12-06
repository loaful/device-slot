package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tsnetdirect"
)

var (
	buildBinOnce sync.Once
	builtBinDir  string
	builtBinErr  error
)

func testBinaries(t *testing.T) (deviceSlotBin, adbSlotBin string) {
	t.Helper()
	buildBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "device-slot-testbin-*")
		if err != nil {
			builtBinErr = err
			return
		}
		bin := filepath.Join(dir, "device-slot")
		cmd := exec.Command("go", "build", "-tags", tsnetdirect.SelectedBuildTags, "-o", bin, "../../cmd/device-slot")
		out, err := cmd.CombinedOutput()
		if err != nil {
			builtBinErr = fmt.Errorf("go build failed: %v\n%s", err, out)
			return
		}
		if err := os.Symlink(bin, filepath.Join(dir, "adb-slot")); err != nil {
			builtBinErr = err
			return
		}
		builtBinDir = dir
	})
	if builtBinErr != nil {
		t.Fatal(builtBinErr)
	}
	return filepath.Join(builtBinDir, "device-slot"), filepath.Join(builtBinDir, "adb-slot")
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builtBinDir != "" {
		_ = os.RemoveAll(builtBinDir)
	}
	os.Exit(code)
}

type fakeADBOpts struct {
	devicesOutput  string
	exitCode       int
	stderrText     string
	recordArgsPath string
	avdBySerial    map[string]string
	emuAVDOnly     bool
}

func makeFakeADB(t *testing.T, dir string, opts fakeADBOpts) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	devicesFile := filepath.Join(dir, "adb-devices.txt")
	if err := os.WriteFile(devicesFile, []byte(opts.devicesOutput), 0o600); err != nil {
		t.Fatal(err)
	}
	stderrFile := filepath.Join(dir, "adb-stderr.txt")
	if err := os.WriteFile(stderrFile, []byte(opts.stderrText), 0o600); err != nil {
		t.Fatal(err)
	}
	var avdCases strings.Builder
	for serial, avd := range opts.avdBySerial {
		fmt.Fprintf(&avdCases, "    %q) avd=%q ;;\n", serial, avd)
	}
	emuOnly := "0"
	if opts.emuAVDOnly {
		emuOnly = "1"
	}
	script := fmt.Sprintf(`#!/bin/sh
args_log=%q
if [ -n "$args_log" ]; then
  printf '%%s\n' "$*" >> "$args_log"
fi
serial=""
has_devices=0
has_getprop=0
has_avd_prop=0
has_emu=0
has_avd=0
has_name=0
prev=""
for a in "$@"; do
  if [ "$prev" = "-s" ]; then
    serial="$a"
  fi
  case "$a" in
    devices) has_devices=1 ;;
    getprop) has_getprop=1 ;;
    ro.boot.qemu.avd_name) has_avd_prop=1 ;;
    emu) has_emu=1 ;;
    avd) has_avd=1 ;;
    name) has_name=1 ;;
  esac
  prev="$a"
done
if [ "$has_devices" = "1" ]; then
  if [ -s %q ]; then
    cat %q >&2
  fi
  cat %q
  exit %d
fi
avd=""
case "$serial" in
%s
esac
if [ "$has_getprop" = "1" ] && [ "$has_avd_prop" = "1" ]; then
  if [ %q = "1" ]; then
    exit 1
  fi
  if [ -n "$avd" ]; then
    printf '%%s\n' "$avd"
  fi
  exit 0
fi
if [ "$has_emu" = "1" ] && [ "$has_avd" = "1" ] && [ "$has_name" = "1" ]; then
  if [ -n "$avd" ]; then
    printf '%%s\nOK\n' "$avd"
    exit 0
  fi
  exit 1
fi
exit 1
`, opts.recordArgsPath, stderrFile, stderrFile, devicesFile, opts.exitCode, avdCases.String(), emuOnly)

	p := filepath.Join(dir, "adb")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

type cliSandbox struct {
	t          *testing.T
	tmp        string
	home       string
	xdgConfig  string
	stateDir   string
	binDir     string
	xcrunDir   string
	deviceSlot string
	adbSlot    string
}

func newSandbox(t *testing.T) *cliSandbox {
	t.Helper()
	ds, as := testBinaries(t)
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	xdg := filepath.Join(tmp, "xdg-config")
	binDir := filepath.Join(tmp, "bin")
	xcrunDir := filepath.Join(tmp, "xcrun-bin")
	for _, d := range []string{home, xdg, binDir, xcrunDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Install an empty fake xcrun on PATH by default so Android CLI tests are
	// strictly hermetic and never touch the host's CoreSimulator or iPhone.
	emptyXcrun := `#!/bin/sh
case "$1" in
  simctl)
    printf '{"runtimes":[],"devices":{}}\n'
    exit 0
    ;;
  devicectl)
    printf '{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[]}}\n'
    exit 0
    ;;
esac
exit 1
`
	if err := os.WriteFile(filepath.Join(xcrunDir, "xcrun"), []byte(emptyXcrun), 0o755); err != nil {
		t.Fatal(err)
	}
	return &cliSandbox{
		t:          t,
		tmp:        tmp,
		home:       home,
		xdgConfig:  xdg,
		stateDir:   filepath.Join(tmp, "state"),
		binDir:     binDir,
		xcrunDir:   xcrunDir,
		deviceSlot: ds,
		adbSlot:    as,
	}
}

func (s *cliSandbox) envList(adbPath string, extra map[string]string, native bool) []string {
	m := map[string]string{
		"HOME":            s.home,
		"XDG_CONFIG_HOME": s.xdgConfig,
		"PATH":            s.xcrunDir + ":/usr/bin:/bin",
	}
	if native {
		m["DEVICE_SLOT_STATE_DIR"] = s.stateDir
	} else {
		m["ADB_SLOT_STATE_DIR"] = s.stateDir
	}
	if adbPath != "" {
		m["ADB_PATH"] = adbPath
	}
	for k, v := range extra {
		m[k] = v
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func (s *cliSandbox) runBin(bin string, args []string, adbPath string, extra map[string]string, native bool) (int, string, string) {
	s.t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = s.envList(adbPath, extra, native)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			s.t.Fatalf("exec %s %v: %v", bin, args, err)
		}
	}
	return code, stdout.String(), stderr.String()
}

func (s *cliSandbox) runAdbSlot(args []string, adbPath string, extra map[string]string) (int, string, string) {
	return s.runBin(s.adbSlot, args, adbPath, extra, false)
}

func (s *cliSandbox) runDeviceSlot(args []string, adbPath string, extra map[string]string) (int, string, string) {
	return s.runBin(s.deviceSlot, args, adbPath, extra, true)
}

func parseJSONStrict(t *testing.T, stdout, stderr string) map[string]any {
	t.Helper()
	if stderr != "" {
		t.Fatalf("unexpected stderr in JSON mode: %q (stdout=%q)", stderr, stdout)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("invalid JSON %v: %q", err, stdout)
	}
	return doc
}

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("expected object, got %T (%v)", v, v)
	}
	return m
}

func asSlice(t *testing.T, v any) []any {
	t.Helper()
	s, ok := v.([]any)
	if !ok {
		t.Fatalf("expected slice, got %T (%v)", v, v)
	}
	return s
}

// ---------------------------------------------------------------------------
// All 16 cases from tools/tests/test_adb_slot.py run against binary as adb-slot
// ---------------------------------------------------------------------------

func TestAdbSlotParity01ConfigModeViaEnvAndOfflineHint(t *testing.T) {
	sb := newSandbox(t)
	cfgPath := filepath.Join(sb.tmp, "custom-slots.json")
	cfg := `{
		"slots": [
			{"serial":"emulator-5554","role":"phone","kind":"emulator","avd":"Generic_Phone_API_35","label":"Generic Phone","offline_hint":"start emulator @Generic_Phone_API_35 -port 5554"},
			{"serial":"emulator-5556","role":"fold","kind":"emulator","avd":"Generic_Fold_API_35","label":"Generic Fold","offline_hint":"start emulator @Generic_Fold_API_35 -port 5556"},
			{"serial":"USB0001","role":"physical","kind":"physical","avd":null,"label":"Test Physical Device","offline_hint":"connect Test Physical Device over USB"}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\n" +
			"emulator-5554          device product:sdk_phone model:Pixel_Phone device:emu64a\n" +
			"USB0001                offline usb:1-1\n",
	})
	extra := map[string]string{"ADB_SLOT_CONFIG": cfgPath}

	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, extra)
	if code != 0 {
		t.Fatalf("ls exit=%d out=%s err=%s", code, out, errOut)
	}
	doc := parseJSONStrict(t, out, errOut)
	if doc["ok"] != true {
		t.Fatalf("expected ok=true: %v", doc)
	}
	data := asMap(t, doc["data"])
	if data["source"] != "config" {
		t.Fatalf("source = %v, want config", data["source"])
	}
	items := asSlice(t, data["items"])
	if len(items) != 3 {
		t.Fatalf("got %d items, want 3", len(items))
	}
	wantSerials := []string{"emulator-5554", "emulator-5556", "USB0001"}
	wantStates := []string{"free", "offline", "offline"}
	for i := range 3 {
		it := asMap(t, items[i])
		if it["serial"] != wantSerials[i] || it["state"] != wantStates[i] {
			t.Fatalf("item[%d] = (%v, %v), want (%s, %s)", i, it["serial"], it["state"], wantSerials[i], wantStates[i])
		}
	}

	// Requesting an offline configured slot surfaces its configured offline_hint.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--fold", "--owner", "agent-a"}, fakeADB, extra)
	if code != 5 {
		t.Fatalf("fold lease exit=%d, want 5", code)
	}
	foldDoc := parseJSONStrict(t, out, errOut)
	foldErr := asMap(t, foldDoc["error"])
	if foldErr["code"] != "slot_offline" || !strings.Contains(fmt.Sprint(foldErr["hint"]), "start emulator @Generic_Fold_API_35 -port 5556") {
		t.Fatalf("unexpected fold error: %+v", foldErr)
	}

	// Leasing default picks online phone slot, and re-leasing by same owner is idempotent.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "agent-a"}, fakeADB, extra)
	if code != 0 {
		t.Fatalf("lease1 exit=%d out=%s err=%s", code, out, errOut)
	}
	d1 := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if d1["serial"] != "emulator-5554" || d1["source"] != "config" || d1["changed"] != true {
		t.Fatalf("lease1 data = %+v", d1)
	}

	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "agent-a"}, fakeADB, extra)
	if code != 0 {
		t.Fatalf("lease2 exit=%d", code)
	}
	d2 := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if d2["serial"] != "emulator-5554" || d2["lease_id"] != d1["lease_id"] || d2["changed"] != false {
		t.Fatalf("lease2 data = %+v", d2)
	}

	// Renew and release succeed.
	code, out, errOut = sb.runAdbSlot([]string{"renew", "--owner", "agent-a", "--ttl", "10m"}, fakeADB, extra)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["ttl_sec"] != float64(600) {
		t.Fatalf("renew failed: code=%d out=%s", code, out)
	}
	code, out, errOut = sb.runAdbSlot([]string{"release", "--owner", "agent-a"}, fakeADB, extra)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("release failed: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity02ConfigModeViaXDGDefaultPath(t *testing.T) {
	sb := newSandbox(t)
	xdgFile := filepath.Join(sb.xdgConfig, "adb-slot", "config.json")
	if err := os.MkdirAll(filepath.Dir(xdgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgFile, []byte(`{"slots":[{"serial":"USB_XDG_1","kind":"physical","role":"physical"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nUSB_XDG_1 device model:Test_Phone\n",
	})
	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("exit=%d out=%s err=%s", code, out, errOut)
	}
	data := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if data["source"] != "config" {
		t.Fatalf("source = %v, want config", data["source"])
	}
	items := asSlice(t, data["items"])
	if len(items) != 1 || asMap(t, items[0])["serial"] != "USB_XDG_1" {
		t.Fatalf("unexpected items: %v", items)
	}
}

func TestAdbSlotParity03MalformedConfigFailsLoudlyWithoutFallback(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\nemulator-5554 device\n"})

	badCfg := filepath.Join(sb.tmp, "broken.json")
	_ = os.WriteFile(badCfg, []byte("{not valid json"), 0o600)
	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, map[string]string{"ADB_SLOT_CONFIG": badCfg})
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("malformed config: code=%d out=%s err=%s", code, out, errOut)
	}

	dupCfg := filepath.Join(sb.tmp, "dup.json")
	_ = os.WriteFile(dupCfg, []byte(`{"slots":[{"serial":"emulator-5554"},{"serial":"emulator-5554"}]}`), 0o600)
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, fakeADB, map[string]string{"ADB_SLOT_CONFIG": dupCfg})
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("duplicate config: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestAdbSlotParity04ZeroConfigAutodiscoveryOrderingRoleInferenceAndPort(t *testing.T) {
	sb := newSandbox(t)
	argsLog := filepath.Join(sb.tmp, "adb-args.log")
	devicesOut := "* daemon not running; starting now at tcp:5039\n" +
		"* daemon started successfully\n" +
		"List of devices attached\n" +
		"USB9999                device usb:1-2 product:husky model:Pixel_8_Pro device:husky transport_id:1\n" +
		"USB_FOLD               device usb:1-3 product:felix model:Pixel_Fold device:felix transport_id:2\n" +
		"emulator-5556          device product:sdk_gphone64_arm64 model:Resizable_API_35 device:emu64a transport_id:3\n" +
		"emulator-5554          device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a transport_id:4\n"
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: devicesOut, recordArgsPath: argsLog})

	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, map[string]string{"ADB_SLOT_ADB_PORT": "5039"})
	if code != 0 {
		t.Fatalf("ls exit=%d out=%s err=%s", code, out, errOut)
	}
	data := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if data["source"] != "autodiscovery" {
		t.Fatalf("source = %v", data["source"])
	}
	want := [][3]string{
		{"emulator-5554", "emulator", "phone"},
		{"emulator-5556", "emulator", "fold"},
		{"USB9999", "physical", "physical"},
		{"USB_FOLD", "physical", "fold"},
	}
	items := asSlice(t, data["items"])
	if len(items) != len(want) {
		t.Fatalf("got %d items, want %d", len(items), len(want))
	}
	for i, w := range want {
		it := asMap(t, items[i])
		if it["serial"] != w[0] || it["kind"] != w[1] || it["role"] != w[2] {
			t.Fatalf("item[%d] = (%v,%v,%v), want %v", i, it["serial"], it["kind"], it["role"], w)
		}
	}
	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if len(lines) == 0 || lines[0] != "-P 5039 devices -l" {
		t.Fatalf("first adb call = %q, want %q", lines, "-P 5039 devices -l")
	}

	// Acquire phone, fold, physical 1, physical 2 in exact order.
	for _, tc := range []struct {
		args   []string
		serial string
	}{
		{[]string{"lease", "--owner", "w1"}, "emulator-5554"},
		{[]string{"lease", "--fold", "--owner", "w2"}, "emulator-5556"},
		{[]string{"lease", "--physical", "--owner", "w3"}, "USB9999"},
		{[]string{"lease", "--physical", "--owner", "w4"}, "USB_FOLD"},
	} {
		code, out, errOut = sb.runAdbSlot(tc.args, fakeADB, nil)
		if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["serial"] != tc.serial {
			t.Fatalf("lease %v: code=%d out=%s err=%s, want %s", tc.args, code, out, errOut, tc.serial)
		}
	}
}

func TestAdbSlotParity05ZeroConfigFoldInferredFromEmulatorAVDName(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\n" +
			"emulator-5554          device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a transport_id:1\n" +
			"emulator-5556          device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a transport_id:2\n",
		avdBySerial: map[string]string{
			"emulator-5554": "Pixel_Phone_API_35",
			"emulator-5556": "Resizable_Fold_API_35",
		},
	})
	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("ls exit=%d out=%s err=%s", code, out, errOut)
	}
	items := asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])
	if asMap(t, items[0])["role"] != "phone" || asMap(t, items[0])["avd"] != "Pixel_Phone_API_35" ||
		asMap(t, items[1])["role"] != "fold" || asMap(t, items[1])["avd"] != "Resizable_Fold_API_35" {
		t.Fatalf("unexpected AVD-inferred items: %+v", items)
	}

	code, out, errOut = sb.runAdbSlot([]string{"lease", "--fold", "--owner", "fold-worker"}, fakeADB, nil)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["serial"] != "emulator-5556" {
		t.Fatalf("fold lease failed: code=%d out=%s", code, out)
	}

	// Fallback to `emu avd name` when getprop fails.
	fakeADBEmu := makeFakeADB(t, filepath.Join(sb.tmp, "bin2"), fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5558 device product:sdk_gphone64_arm64 model:sdk_gphone64_arm64 device:emu64a\n",
		avdBySerial:   map[string]string{"emulator-5558": "Tablet_Fold_API_35"},
		emuAVDOnly:    true,
	})
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, fakeADBEmu, nil)
	if code != 0 {
		t.Fatalf("emu fallback ls failed: code=%d", code)
	}
	emuItem := asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])
	if emuItem["role"] != "fold" || emuItem["avd"] != "Tablet_Fold_API_35" {
		t.Fatalf("emu fallback item = %+v", emuItem)
	}

	// Filter mismatch reports other online devices count.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--physical", "--owner", "phys-worker"}, fakeADBEmu, nil)
	if code != 5 {
		t.Fatalf("filter mismatch exit=%d, want 5", code)
	}
	errObj := asMap(t, parseJSONStrict(t, out, errOut)["error"])
	hint := fmt.Sprint(errObj["hint"])
	if errObj["code"] != "slot_offline" || !strings.Contains(hint, "matches the requested filter") || !strings.Contains(hint, "1 other device(s) online") {
		t.Fatalf("unexpected filter mismatch error: %+v", errObj)
	}
}

func TestAdbSlotParity06ZeroConfigEmptyDevicesLsAndLease(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\n\n"})

	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("empty ls exit=%d", code)
	}
	data := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if len(asSlice(t, data["items"])) != 0 || data["total"] != float64(0) {
		t.Fatalf("empty ls data = %+v", data)
	}

	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "w1"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "slot_offline" {
		t.Fatalf("empty lease: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity07AdbFallbackResolutionOrder(t *testing.T) {
	sb := newSandbox(t)
	// 1. ANDROID_HOME
	androidHome := filepath.Join(sb.tmp, "sdk-home")
	makeFakeADB(t, filepath.Join(androidHome, "platform-tools"), fakeADBOpts{devicesOutput: "List of devices attached\nHOME_DEV device\n"})
	code, out, errOut := sb.runAdbSlot([]string{"ls"}, "", map[string]string{"ANDROID_HOME": androidHome})
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["serial"] != "HOME_DEV" {
		t.Fatalf("ANDROID_HOME failed: code=%d out=%s", code, out)
	}

	// 2. ANDROID_SDK_ROOT
	sdkRoot := filepath.Join(sb.tmp, "sdk-root")
	makeFakeADB(t, filepath.Join(sdkRoot, "platform-tools"), fakeADBOpts{devicesOutput: "List of devices attached\nROOT_DEV device\n"})
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, "", map[string]string{"ANDROID_SDK_ROOT": sdkRoot})
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["serial"] != "ROOT_DEV" {
		t.Fatalf("ANDROID_SDK_ROOT failed: code=%d out=%s", code, out)
	}

	// 3. ~/Library/Android/sdk/platform-tools/adb
	macSDK := filepath.Join(sb.home, "Library", "Android", "sdk", "platform-tools")
	macBin := makeFakeADB(t, macSDK, fakeADBOpts{devicesOutput: "List of devices attached\nMAC_SDK_DEV device\n"})
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, "", nil)
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["serial"] != "MAC_SDK_DEV" {
		t.Fatalf("mac SDK failed: code=%d out=%s", code, out)
	}
	_ = os.Remove(macBin)

	// 4. ~/Android/Sdk/platform-tools/adb
	linuxSDK := filepath.Join(sb.home, "Android", "Sdk", "platform-tools")
	linuxBin := makeFakeADB(t, linuxSDK, fakeADBOpts{devicesOutput: "List of devices attached\nLINUX_SDK_DEV device\n"})
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, "", nil)
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["serial"] != "LINUX_SDK_DEV" {
		t.Fatalf("linux SDK failed: code=%d out=%s", code, out)
	}
	_ = os.Remove(linuxBin)

	// 5. Missing everywhere -> exit 1 adb_unavailable
	code, out, errOut = sb.runAdbSlot([]string{"ls"}, "", nil)
	if code != 1 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "adb_unavailable" {
		t.Fatalf("missing adb: code=%d out=%s err=%s", code, out, errOut)
	}
}

func TestAdbSlotParity08ConcurrentLeasesAndConflict(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:PhoneA\nemulator-5556 device model:PhoneB\n",
	})

	type res struct {
		code int
		doc  map[string]any
	}
	owners := []string{"worker-1", "worker-2", "worker-3", "worker-4"}
	results := make([]res, len(owners))
	var wg sync.WaitGroup
	for i, owner := range owners {
		wg.Add(1)
		go func(idx int, own string) {
			defer wg.Done()
			c, out, errOut := sb.runAdbSlot([]string{"lease", "--owner", own}, fakeADB, nil)
			results[idx] = res{code: c, doc: parseJSONStrict(t, out, errOut)}
		}(i, owner)
	}
	wg.Wait()

	var okSerials []string
	var failCodes []string
	for _, r := range results {
		if r.code == 0 {
			okSerials = append(okSerials, fmt.Sprint(asMap(t, r.doc["data"])["serial"]))
		} else {
			failCodes = append(failCodes, fmt.Sprintf("%d:%v", r.code, asMap(t, r.doc["error"])["code"]))
		}
	}
	sort.Strings(okSerials)
	if strings.Join(okSerials, ",") != "emulator-5554,emulator-5556" {
		t.Fatalf("ok serials = %v, want emulator-5554,emulator-5556", okSerials)
	}
	if len(failCodes) != 2 || failCodes[0] != "5:no_free_slot" || failCodes[1] != "5:no_free_slot" {
		t.Fatalf("fail codes = %v, want two 5:no_free_slot", failCodes)
	}

	// Non-owner cannot release without --force --confirm.
	code, out, errOut := sb.runAdbSlot([]string{"release", "emulator-5554", "--owner", "intruder-owner"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "held_by_other" {
		t.Fatalf("non-owner release: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity09DeadPIDAutoReap(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:PhoneA\n",
	})
	sleeper := exec.Command("/bin/sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	pid := sleeper.Process.Pid
	cleaned := false
	defer func() {
		if !cleaned {
			_ = sleeper.Process.Kill()
			_ = sleeper.Wait()
		}
	}()

	code, out, errOut := sb.runAdbSlot([]string{"lease", "--owner", "ephemeral-agent", "--bind-pid", strconv.Itoa(pid)}, fakeADB, nil)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["pid"] != float64(pid) {
		t.Fatalf("bind-pid lease failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// While PID is alive, second owner gets no_free_slot.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "next-agent"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
		t.Fatalf("blocked lease got code=%d out=%s", code, out)
	}

	_ = sleeper.Process.Kill()
	_ = sleeper.Wait()
	cleaned = true

	// Once bound PID exits, next lease auto-reaps and acquires emulator-5554.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "next-agent"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("reacquire failed: code=%d out=%s err=%s", code, out, errOut)
	}
	d := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if d["serial"] != "emulator-5554" || d["owner"] != "next-agent" {
		t.Fatalf("reacquired data = %+v", d)
	}

	// Binding directly to an already-dead PID fails with exit 2 invalid_input.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "another", "--bind-pid", strconv.Itoa(pid)}, fakeADB, nil)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
		t.Fatalf("dead bind-pid: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity10ExpiredTTLReapWaitAndDisconnectedRelease(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:PhoneA\n",
	})
	leasesDir := filepath.Join(sb.stateDir, "leases")
	if err := os.MkdirAll(leasesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expired := `{"lease_id":"sl-expired1","serial":"emulator-5554","owner":"stale-owner","pid":null,"created_at":"2020-01-01T00:00:00Z","ttl_sec":60,"expires_epoch":1,"expires_at":"1970-01-01T00:00:01Z"}`
	if err := os.WriteFile(filepath.Join(leasesDir, "emulator-5554.json"), []byte(expired), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := sb.runAdbSlot([]string{"lease", "--owner", "holder-1"}, fakeADB, nil)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["owner"] != "holder-1" {
		t.Fatalf("expired reap failed: code=%d out=%s", code, out)
	}

	// --wait acquires as soon as holder-1 releases.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(300 * time.Millisecond)
		sb.runAdbSlot([]string{"release", "--owner", "holder-1"}, fakeADB, nil)
	}()
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--owner", "holder-2", "--wait", "3s"}, fakeADB, nil)
	wg.Wait()
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["owner"] != "holder-2" {
		t.Fatalf("wait acquire failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// Releasing an active lease succeeds even if the device has disconnected from adb.
	emptyADB := makeFakeADB(t, filepath.Join(sb.tmp, "bin-empty"), fakeADBOpts{devicesOutput: "List of devices attached\n"})
	code, out, errOut = sb.runAdbSlot([]string{"release", "--owner", "holder-2"}, emptyADB, nil)
	if code != 0 {
		t.Fatalf("disconnected release failed: code=%d out=%s err=%s", code, out, errOut)
	}
	d := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if d["released"] != true || d["serial"] != "emulator-5554" {
		t.Fatalf("disconnected release data = %+v", d)
	}

	// Releasing an unknown serial with no live lease returns exit 4 not_found.
	code, out, errOut = sb.runAdbSlot([]string{"release", "emulator-9999", "--owner", "holder-2"}, emptyADB, nil)
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("unknown release: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity11ExportEnvSuccessAndFailFastError(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:PhoneA\n",
	})
	shCmd := fmt.Sprintf(
		`slot_env="$("%s" lease --export-env --owner env-owner)" || exit "$?"; eval "$slot_env" || exit "$?"; trap '"%s" release --owner env-owner >/dev/null' EXIT; printf "%%s|%%s" "$ANDROID_SERIAL" "$ADB_SLOT_LEASE"`,
		sb.adbSlot, sb.adbSlot,
	)
	cmd := exec.Command("/bin/sh", "-c", shCmd)
	cmd.Env = sb.envList(fakeADB, nil, false)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("export-env shell failed: %v stderr=%q", err, errBuf.String())
	}
	parts := strings.SplitN(outBuf.String(), "|", 2)
	if len(parts) != 2 || parts[0] != "emulator-5554" || !strings.HasPrefix(parts[1], "sl-") {
		t.Fatalf("unexpected export-env output: %q", outBuf.String())
	}

	// Confirm the EXIT trap released the slot.
	code, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["state"] != "free" {
		t.Fatalf("slot not free after trap: code=%d out=%s", code, out)
	}

	// Failure path: offline pool -> empty stdout, stderr has slot_offline, exit 5.
	offlineADB := makeFakeADB(t, filepath.Join(sb.tmp, "bin-off"), fakeADBOpts{devicesOutput: "List of devices attached\nemulator-5554 offline\n"})
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--export-env", "--owner", "env-owner"}, offlineADB, nil)
	if code != 5 || out != "" || !strings.Contains(errOut, "slot_offline") {
		t.Fatalf("offline export-env: code=%d out=%q err=%q", code, out, errOut)
	}

	// Shell fail-fast aborts before SHOULD_NOT_RUN.
	shFail := fmt.Sprintf(
		`slot_env="$("%s" lease --export-env --owner env-owner)" || exit "$?"; eval "$slot_env" || exit "$?"; echo SHOULD_NOT_RUN`,
		sb.adbSlot,
	)
	failCmd := exec.Command("/bin/sh", "-c", shFail)
	failCmd.Env = sb.envList(offlineADB, nil, false)
	outBuf.Reset()
	errBuf.Reset()
	failCmd.Stdout = &outBuf
	failCmd.Stderr = &errBuf
	err := failCmd.Run()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 5 || strings.Contains(outBuf.String(), "SHOULD_NOT_RUN") {
		t.Fatalf("shell fail-fast: err=%v out=%q", err, outBuf.String())
	}

	// --dry-run cannot be combined with --export-env: exit 2, empty stdout, usage_error on stderr.
	code, out, errOut = sb.runAdbSlot([]string{"lease", "--dry-run", "--export-env", "--owner", "env-owner"}, fakeADB, nil)
	if code != 2 || out != "" || !strings.Contains(errOut, "usage_error") {
		t.Fatalf("dry-run export-env: code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestAdbSlotParity12HostileIDsRejectedBeforeStateMutation(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\nemulator-5554 device\n"})
	hostile := []string{
		"../../etc/passwd",
		"res_123?fields=secret",
		"res_123#frag",
		"res_123%2f..",
		"res_123\x07",
		"\u202eevil",
		"zero\u200bwidth",
		"two words",
		"foo';id;'",
	}
	for _, payload := range hostile {
		for _, argv := range [][]string{
			{"lease", "--serial", payload},
			{"lease", "--owner", payload},
			{"renew", payload},
			{"release", payload},
			{"release", "emulator-5554", "--force", "--confirm", payload},
			{"ls", "--fields", payload},
		} {
			code, out, errOut := sb.runAdbSlot(argv, fakeADB, nil)
			if code != 2 {
				t.Fatalf("argv=%q exit=%d, want 2 (out=%s err=%s)", argv, code, out, errOut)
			}
			if asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "invalid_input" {
				t.Fatalf("argv=%q expected invalid_input: %s", argv, out)
			}
		}
	}
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("pre-flight rejections created state dir: %v", err)
	}
}

func TestAdbSlotParity13YesFlagRejectedForForceRelease(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\nemulator-5554 device\n"})
	if code, _, _ := sb.runAdbSlot([]string{"lease", "--owner", "holder-a"}, fakeADB, nil); code != 0 {
		t.Fatalf("initial lease failed: %d", code)
	}
	for _, yFlag := range []string{"-y", "--yes"} {
		code, out, errOut := sb.runAdbSlot([]string{"release", "emulator-5554", "--force", yFlag}, fakeADB, nil)
		if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "confirmation_required" {
			t.Fatalf("flag %s: code=%d out=%s", yFlag, code, out)
		}
	}
	// Lease stays held by holder-a.
	_, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["owner"] != "holder-a" {
		t.Fatalf("lease was released by -y!")
	}
	// Explicit --force --confirm <serial> succeeds.
	code, out, errOut := sb.runAdbSlot([]string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554", "--owner", "operator"}, fakeADB, nil)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("explicit force release failed: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity14UnattendedGuardRefusesForceRelease(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\nemulator-5554 device\n"})
	if code, _, _ := sb.runAdbSlot([]string{"lease", "--owner", "holder-a"}, fakeADB, nil); code != 0 {
		t.Fatalf("initial lease failed: %d", code)
	}
	for _, key := range []string{"ME_UNATTENDED", "AGY_UNATTENDED", "OWL_DISPATCH_RUN"} {
		code, out, errOut := sb.runAdbSlot(
			[]string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554"},
			fakeADB,
			map[string]string{key: "1"},
		)
		if code != 6 {
			t.Fatalf("%s=1 exited %d, want 6 (out=%s)", key, code, out)
		}
		errObj := asMap(t, parseJSONStrict(t, out, errOut)["error"])
		if errObj["code"] != "guard_refused" || asMap(t, errObj["details"])["unattended_by"] != key {
			t.Fatalf("%s=1 unexpected error: %+v", key, errObj)
		}
	}
	// Lease remained intact.
	_, out, errOut := sb.runAdbSlot([]string{"ls"}, fakeADB, nil)
	if asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["owner"] != "holder-a" {
		t.Fatalf("lease changed under unattended guard")
	}
	// ME_UNATTENDED=0 does not trigger guard.
	code, out, errOut := sb.runAdbSlot(
		[]string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554"},
		fakeADB,
		map[string]string{"ME_UNATTENDED": "0"},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("ME_UNATTENDED=0 failed: code=%d out=%s", code, out)
	}
}

func TestAdbSlotParity15SchemaWorksWithoutConfigOrPath(t *testing.T) {
	sb := newSandbox(t)
	emptyPath := filepath.Join(sb.tmp, "empty-path")
	if err := os.MkdirAll(emptyPath, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sb.adbSlot, "schema")
	cmd.Env = []string{
		"HOME=" + sb.home,
		"XDG_CONFIG_HOME=" + sb.xdgConfig,
		"PATH=" + emptyPath,
	}
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("schema failed: %v stderr=%q", err, errOut.String())
	}
	doc := parseJSONStrict(t, out.String(), errOut.String())
	if doc["ok"] != true {
		t.Fatalf("ok != true")
	}
	data := asMap(t, doc["data"])
	if data["slot_source"] != "config_or_autodiscovery" {
		t.Fatalf("slot_source = %v", data["slot_source"])
	}
	verbs := asMap(t, data["verbs"])
	for _, verb := range []string{"ls", "lease", "renew", "release", "schema", "skill", "version"} {
		if _, ok := verbs[verb]; !ok {
			t.Errorf("schema verbs missing %q", verb)
		}
	}
}

func TestAdbSlotParity16EmbeddedSkillHasFailFastSnippetAndNoPersonalData(t *testing.T) {
	sb := newSandbox(t)
	code, out, errOut := sb.runAdbSlot([]string{"skill"}, "", nil)
	if code != 0 || errOut != "" {
		t.Fatalf("adb-slot skill failed: code=%d err=%q", code, errOut)
	}
	for _, want := range []string{
		`slot_env="$(adb-slot lease --export-env)" || exit "$?"`,
		`eval "$slot_env" || exit "$?"`,
		`trap 'adb-slot release' EXIT`,
		"ls", "lease", "renew", "release", "schema", "skill", "version",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("adb-slot skill missing %q", want)
		}
	}
	userHomeRe := regexp.MustCompile(`/(?:Users|home)/[A-Za-z0-9._-]+`)
	if m := userHomeRe.FindString(out); m != "" {
		t.Fatalf("hardcoded user home path found in embedded skill: %q", m)
	}
}

// ---------------------------------------------------------------------------
// Native device-slot end-to-end process tests: persisted fence & takeover race
// ---------------------------------------------------------------------------

func TestDeviceSlotFencePersistsAcrossProcessRestarts(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	var prevFence float64
	for i := 1; i <= 3; i++ {
		owner := fmt.Sprintf("proc-%d", i)
		code, out, errOut := sb.runDeviceSlot([]string{"lease", "--owner", owner}, fakeADB, nil)
		if code != 0 {
			t.Fatalf("iter %d lease failed: code=%d out=%s err=%s", i, code, out, errOut)
		}
		d := asMap(t, parseJSONStrict(t, out, errOut)["data"])
		fence := d["fence"].(float64)
		if fence <= prevFence {
			t.Fatalf("iter %d fence %v did not increase above %v", i, fence, prevFence)
		}
		prevFence = fence

		code, out, errOut = sb.runDeviceSlot([]string{"release", "--owner", owner}, fakeADB, nil)
		if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
			t.Fatalf("iter %d release failed: code=%d out=%s", i, code, out)
		}
	}
	if prevFence != 3 {
		t.Fatalf("final fence = %v, want 3", prevFence)
	}
}

func TestDeviceSlotTakeoverConcurrentProcessRace(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--slot", "emulator-5554", "--owner", "alice"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("initial lease failed: %d %s", code, out)
	}
	d1 := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	gen1Lease := fmt.Sprint(d1["lease_id"])
	gen1Fence := strconv.Itoa(int(d1["fence"].(float64)))

	// Different principal gets held_by_other and changes nothing.
	code, out, errOut = sb.runDeviceSlot([]string{
		"lease", "--slot", "emulator-5554", "--takeover",
		"--replace-lease", gen1Lease, "--replace-fence", gen1Fence, "--owner", "mallory",
	}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "held_by_other" {
		t.Fatalf("mallory takeover: code=%d out=%s", code, out)
	}

	// Two concurrent processes race to take over (gen1Lease, gen1Fence).
	type procOutcome struct {
		code int
		doc  map[string]any
	}
	outcomes := make([]procOutcome, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			c, o, e := sb.runDeviceSlot([]string{
				"lease", "--slot", "emulator-5554", "--takeover",
				"--replace-lease", gen1Lease, "--replace-fence", gen1Fence, "--owner", "alice",
			}, fakeADB, nil)
			outcomes[idx] = procOutcome{code: c, doc: parseJSONStrict(t, o, e)}
		}(i)
	}
	close(start)
	wg.Wait()

	var winnerLease string
	wins, superseded := 0, 0
	for _, o := range outcomes {
		if o.code == 0 {
			wins++
			data := asMap(t, o.doc["data"])
			winnerLease = fmt.Sprint(data["lease_id"])
			if data["fence"] != float64(2) {
				t.Fatalf("winner fence = %v, want 2", data["fence"])
			}
		} else if o.code == 5 && asMap(t, o.doc["error"])["code"] == "superseded" {
			superseded++
		} else {
			t.Fatalf("unexpected takeover outcome: %+v", o)
		}
	}
	if wins != 1 || superseded != 1 {
		t.Fatalf("process race outcomes: wins=%d superseded=%d, want 1/1", wins, superseded)
	}

	// Late release from old generation via explicit flags changes nothing.
	code, out, errOut = sb.runDeviceSlot([]string{
		"release", "emulator-5554", "--owner", "alice", "--lease", gen1Lease, "--fence", gen1Fence,
	}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("late release exit=%d out=%s", code, out)
	}
	lateData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if lateData["released"] != false || lateData["changed"] != false || lateData["ignored"] != true {
		t.Fatalf("late release should be ignored no-op: %+v", lateData)
	}

	// Late release from old exported shell carrying ADB_SLOT_LEASE=<gen1> also changes nothing (S2-1).
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "--owner", "alice"},
		fakeADB,
		map[string]string{"ANDROID_SERIAL": "emulator-5554", "ADB_SLOT_LEASE": gen1Lease},
	)
	if code != 0 {
		t.Fatalf("exported-env late release exit=%d out=%s", code, out)
	}
	envLate := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if envLate["released"] != false || envLate["changed"] != false || envLate["ignored"] != true {
		t.Fatalf("exported-env late release should be ignored no-op: %+v", envLate)
	}

	// Unscoped native release without lease/fence proof cannot delete a takeover winner (S2-1).
	code, out, errOut = sb.runDeviceSlot([]string{"release", "--owner", "alice"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("unscoped native release on takeover winner: code=%d out=%s, want 5/fence_mismatch", code, out)
	}

	// Unscoped legacy `adb-slot` release and renew on the same shared state root also cannot
	// touch a takeover winner without generation proof (S2-1 / spec §8.1).
	code, out, errOut = sb.runAdbSlot([]string{"release", "--owner", "alice"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("unscoped legacy release on takeover winner: code=%d out=%s, want 5/fence_mismatch", code, out)
	}
	code, out, errOut = sb.runAdbSlot([]string{"renew", "--owner", "alice", "--ttl", "10m"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("unscoped legacy renew on takeover winner: code=%d out=%s, want 5/fence_mismatch", code, out)
	}

	// Winner's lease is still held!
	code, out, errOut = sb.runDeviceSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("ls exit=%d", code)
	}
	item := asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])
	if item["state"] != "leased" || item["lease_id"] != winnerLease || item["fence"] != float64(2) {
		t.Fatalf("winner lease disturbed after late old releases: %+v", item)
	}

	// Winning shell with ADB_SLOT_LEASE=<winnerLease> releases cleanly.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "--owner", "alice"},
		fakeADB,
		map[string]string{"ADB_SLOT_LEASE": winnerLease},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("winner release failed: code=%d out=%s", code, out)
	}
}

func TestDeviceSlotReviewRegressionsH5UnattendedDryRunAndUnownedDir(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// S2-5: local --profile h5 fails closed with exit 5 capability_unsupported and writes nothing.
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--profile", "h5", "--owner", "alice"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "capability_unsupported" {
		t.Fatalf("local h5 lease: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("h5 refusal created state dir: %v", err)
	}

	// Acquire a normal lease, plant an unrecognized dir inside leases/, and verify `ls` leaves it untouched (S2-4).
	if c, o, _ := sb.runDeviceSlot([]string{"lease", "--owner", "alice"}, fakeADB, nil); c != 0 {
		t.Fatalf("lease failed: %d %s", c, o)
	}
	unownedFile := filepath.Join(sb.stateDir, "leases", "scratch-not-a-lease", "keep.txt")
	if err := os.MkdirAll(filepath.Dir(unownedFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unownedFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, o, e := sb.runDeviceSlot([]string{"ls"}, fakeADB, nil); c != 0 || e != "" {
		t.Fatalf("ls failed: %d %s %s", c, o, e)
	}
	if _, err := os.Stat(unownedFile); err != nil {
		t.Fatalf("ls removed unrecognized directory: %v", err)
	}

	// S2-6: legacy `adb-slot release --force --dry-run` preserves confirmation and unattended guard.
	code, out, errOut = sb.runAdbSlot([]string{"release", "emulator-5554", "--force", "--dry-run"}, fakeADB, nil)
	if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "confirmation_required" {
		t.Fatalf("legacy force dry-run without confirm: code=%d out=%s", code, out)
	}
	code, out, errOut = sb.runAdbSlot(
		[]string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554", "--dry-run"},
		fakeADB,
		map[string]string{"ME_UNATTENDED": "1"},
	)
	if code != 6 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "guard_refused" {
		t.Fatalf("legacy force dry-run unattended: code=%d out=%s", code, out)
	}
	// Native `device-slot release --force --dry-run` remains a read-only preview.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "emulator-5554", "--force", "--dry-run"},
		fakeADB,
		map[string]string{"ME_UNATTENDED": "1"},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["dry_run"] != true {
		t.Fatalf("native force dry-run preview: code=%d out=%s", code, out)
	}
}

// TestAdbSlotParityAgainstDrainedLegacyStateRoot proves Goal 05 DONE WHEN (b):
// the hardened Go binary invoked via an `adb-slot` symlink passes end-to-end
// parity against a drained legacy `~/.adb-slot` state root (with NO state-dir
// env overrides), safely reaps stale legacy Python-format lease JSON without
// breaking monotonic fences, rejects native-only verbs, and shares mutual
// exclusion with `device-slot` when `~/.adb-slot` is unified onto `~/.device-slot`.
func TestAdbSlotParityAgainstDrainedLegacyStateRoot(t *testing.T) {
	dsBin, asBin := testBinaries(t)

	runNoStateOverride := func(t *testing.T, bin string, args []string, home, xdg, adbPath, xcrunDir string, extra map[string]string) (int, string, string) {
		t.Helper()
		env := []string{
			"HOME=" + home,
			"XDG_CONFIG_HOME=" + xdg,
			"ADB_PATH=" + adbPath,
			"PATH=" + xcrunDir + ":/usr/bin:/bin",
		}
		for k, v := range extra {
			env = append(env, k+"="+v)
		}
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else {
				t.Fatalf("exec %s %v: %v", bin, args, err)
			}
		}
		return code, out.String(), errBuf.String()
	}

	t.Run("drained_legacy_home_root", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		xdg := filepath.Join(tmp, "xdg")
		binDir := filepath.Join(tmp, "bin")
		xcrunDir := filepath.Join(tmp, "xcrun")
		for _, d := range []string{home, xdg, binDir, xcrunDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// Sentinel xcrun that fails loudly if legacy adb-slot ever invokes it.
		xcrunMarker := filepath.Join(tmp, "xcrun-invoked")
		xcrunScript := fmt.Sprintf("#!/bin/sh\ntouch %q\nexit 99\n", xcrunMarker)
		if err := os.WriteFile(filepath.Join(xcrunDir, "xcrun"), []byte(xcrunScript), 0o755); err != nil {
			t.Fatal(err)
		}

		// Populate the exact layout left by Python adb-slot after draining:
		// ~/.adb-slot/ (0700), empty ~/.adb-slot/leases/ (0700), 0-byte pool.lock (0600),
		// plus legacy XDG config at ~/.config/adb-slot/config.json.
		legacyRoot := filepath.Join(home, ".adb-slot")
		if err := os.MkdirAll(filepath.Join(legacyRoot, "leases"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacyRoot, "pool.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		xdgCfg := filepath.Join(xdg, "adb-slot", "config.json")
		if err := os.MkdirAll(filepath.Dir(xdgCfg), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(xdgCfg, []byte(`{
			"slots": [
				{"serial": "emulator-5554", "role": "phone", "kind": "emulator", "label": "Phone"},
				{"serial": "USB-TEST", "role": "physical", "kind": "physical", "label": "Lab Phone"}
			]
		}`), 0o600); err != nil {
			t.Fatal(err)
		}

		fakeADB := makeFakeADB(t, binDir, fakeADBOpts{
			devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\nUSB-TEST device model:Example_Android\n",
		})

		// 1. `adb-slot ls` reads drained legacy root cleanly.
		code, out, errOut := runNoStateOverride(t, asBin, []string{"ls"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("adb-slot ls on drained root: code=%d out=%q err=%q", code, out, errOut)
		}
		items := asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])
		if len(items) != 2 {
			t.Fatalf("expected 2 configured Android slots, got %d (%v)", len(items), items)
		}
		for _, raw := range items {
			it := asMap(t, raw)
			if it["state"] != "free" {
				t.Fatalf("expected free slot on drained root, got %+v", it)
			}
		}

		// 2. `adb-slot lease --export-env` emits exact 2 legacy export lines (no ADB_SERVER_SOCKET)
		//    and persists under ~/.adb-slot/leases/ + ~/.adb-slot/fences/.
		code, out, errOut = runNoStateOverride(t, asBin, []string{"lease", "--physical", "--owner", "cutover-agent", "--export-env"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 || errOut != "" {
			t.Fatalf("adb-slot lease --export-env: code=%d out=%q err=%q", code, out, errOut)
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 2 ||
			!strings.HasPrefix(lines[0], "export ANDROID_SERIAL=") ||
			!strings.HasPrefix(lines[1], "export ADB_SLOT_LEASE=") ||
			strings.Contains(out, "ADB_SERVER_SOCKET") {
			t.Fatalf("unexpected legacy --export-env lines: %q", out)
		}
		if _, err := os.Stat(filepath.Join(legacyRoot, "leases", "USB-TEST.json")); err != nil {
			t.Fatalf("expected lease under ~/.adb-slot/leases/: %v", err)
		}
		if _, err := os.Stat(filepath.Join(legacyRoot, "fences", "USB-TEST.json")); err != nil {
			t.Fatalf("expected fence under ~/.adb-slot/fences/: %v", err)
		}

		// 3. `adb-slot renew` and `adb-slot release` persist across separate invocations.
		code, out, errOut = runNoStateOverride(t, asBin, []string{"renew", "--owner", "cutover-agent", "--ttl", "30m"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("adb-slot renew: code=%d out=%q err=%q", code, out, errOut)
		}
		if ttl := asMap(t, parseJSONStrict(t, out, errOut)["data"])["ttl_sec"]; ttl != float64(1800) {
			t.Fatalf("renew ttl_sec = %v, want 1800", ttl)
		}
		code, out, errOut = runNoStateOverride(t, asBin, []string{"release", "--owner", "cutover-agent"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
			t.Fatalf("adb-slot release: code=%d out=%q err=%q", code, out, errOut)
		}

		// 4. Stale Python-format legacy lease JSON (missing fence/platform/slot) is cleanly reaped
		//    and the next lease strictly advances the fence to 2.
		staleLegacyLease := `{"lease_id":"legacy-py-001","serial":"USB-TEST","owner":"old-py","pid":99999999,"created_at":"2026-01-01T00:00:00Z","ttl_sec":60,"expires_epoch":1700000000,"expires_at":"2023-11-14T22:13:20Z"}`
		if err := os.WriteFile(filepath.Join(legacyRoot, "leases", "USB-TEST.json"), []byte(staleLegacyLease), 0o600); err != nil {
			t.Fatal(err)
		}
		code, out, errOut = runNoStateOverride(t, asBin, []string{"lease", "--serial", "USB-TEST", "--owner", "cutover-agent"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("re-lease after stale Python lease: code=%d out=%q err=%q", code, out, errOut)
		}
		lease2 := asMap(t, parseJSONStrict(t, out, errOut)["data"])
		if lease2["fence"] != float64(2) {
			t.Fatalf("expected monotonic fence=2 after reaping legacy Python lease, got %+v", lease2)
		}
		code, out, errOut = runNoStateOverride(t, asBin, []string{"release", "USB-TEST", "--owner", "cutover-agent"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("release lease2: code=%d out=%q err=%q", code, out, errOut)
		}

		// 5. `adb-slot exec` runs cleanly on drained legacy root and propagates child exit status.
		code, out, errOut = runNoStateOverride(t, asBin, []string{
			"exec", "--serial", "USB-TEST", "--owner", "cutover-exec", "--",
			"/bin/sh", "-c", `printf '%s|%s' "$ANDROID_SERIAL" "${ADB_SERVER_SOCKET:-unset}"; exit 9`,
		}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 9 || out != "USB-TEST|unset" || errOut != "" {
			t.Fatalf("adb-slot exec: code=%d out=%q err=%q, want 9 / USB-TEST|unset", code, out, errOut)
		}

		// 6. Legacy adb-slot stays Android-only: rejects native-only verbs and never invokes xcrun.
		for _, forbidden := range [][]string{{"devtools"}, {"provider", "status"}, {"broker", "status"}, {"auth", "status"}} {
			code, _, _ = runNoStateOverride(t, asBin, forbidden, home, xdg, fakeADB, xcrunDir, nil)
			if code != 2 {
				t.Fatalf("legacy adb-slot %v exited %d, want 2", forbidden, code)
			}
		}
		if _, err := os.Stat(xcrunMarker); !os.IsNotExist(err) {
			t.Fatal("legacy adb-slot unexpectedly invoked xcrun")
		}
	})

	t.Run("unified_symlink_shared_state_root_mutual_exclusion", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		xdg := filepath.Join(tmp, "xdg")
		binDir := filepath.Join(tmp, "bin")
		xcrunDir := filepath.Join(tmp, "xcrun")
		for _, d := range []string{home, xdg, binDir, xcrunDir} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		emptyXcrun := "#!/bin/sh\nif [ \"$1\" = \"simctl\" ]; then printf '{\"runtimes\":[],\"devices\":{}}\\n'; else printf '{\"info\":{\"outcome\":\"success\",\"jsonVersion\":4},\"result\":{\"devices\":[]}}\\n'; fi\n"
		if err := os.WriteFile(filepath.Join(xcrunDir, "xcrun"), []byte(emptyXcrun), 0o755); err != nil {
			t.Fatal(err)
		}

		// Mirror the runbook's post-drain unified state root:
		// real ~/.device-slot (0700) + symlink ~/.adb-slot -> ~/.device-slot.
		deviceRoot := filepath.Join(home, ".device-slot")
		if err := os.MkdirAll(deviceRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(deviceRoot, filepath.Join(home, ".adb-slot")); err != nil {
			t.Fatal(err)
		}

		fakeADB := makeFakeADB(t, binDir, fakeADBOpts{
			devicesOutput: "List of devices attached\nUSB-TEST device model:Example_Android\n",
		})

		// Acquire via `adb-slot` (resolving ~/.adb-slot -> ~/.device-slot).
		code, out, errOut := runNoStateOverride(t, asBin, []string{"lease", "--serial", "USB-TEST", "--owner", "legacy-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("adb-slot lease on unified root: code=%d out=%q err=%q", code, out, errOut)
		}
		legLease := asMap(t, parseJSONStrict(t, out, errOut)["data"])
		leaseID, _ := legLease["lease_id"].(string)

		// `device-slot ls` (resolving ~/.device-slot natively) sees the exact same lease!
		code, out, errOut = runNoStateOverride(t, dsBin, []string{"ls", "--platform", "android"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("device-slot ls on unified root: code=%d out=%q err=%q", code, out, errOut)
		}
		items := asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])
		if len(items) != 1 {
			t.Fatalf("expected 1 android slot, got %d", len(items))
		}
		item := asMap(t, items[0])
		if item["state"] != "leased" || item["owner"] != "legacy-caller" || item["lease_id"] != leaseID {
			t.Fatalf("device-slot did not observe adb-slot lease on unified root: %+v", item)
		}

		// `device-slot lease` on the same serial is refused with native exit 5 (`no_free_slot`).
		code, out, errOut = runNoStateOverride(t, dsBin, []string{"lease", "--serial", "USB-TEST", "--owner", "native-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
			t.Fatalf("device-slot double-lease on unified root: code=%d out=%q err=%q, want 5/no_free_slot", code, out, errOut)
		}

		// Release via `adb-slot`, then `device-slot` acquires with strictly advancing fence=2.
		code, out, errOut = runNoStateOverride(t, asBin, []string{"release", "USB-TEST", "--owner", "legacy-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("adb-slot release: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runNoStateOverride(t, dsBin, []string{"lease", "--serial", "USB-TEST", "--owner", "native-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("device-slot lease after release: code=%d out=%q err=%q", code, out, errOut)
		}
		if f := asMap(t, parseJSONStrict(t, out, errOut)["data"])["fence"]; f != float64(2) {
			t.Fatalf("expected fence=2 on unified root, got %v", f)
		}
		// While `device-slot` holds it, legacy `adb-slot` is also refused with exit 5 (`no_free_slot`).
		code, out, errOut = runNoStateOverride(t, asBin, []string{"lease", "--serial", "USB-TEST", "--owner", "legacy-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
			t.Fatalf("adb-slot double-lease while device-slot holds slot: code=%d out=%q err=%q, want 5/no_free_slot", code, out, errOut)
		}
		code, _, _ = runNoStateOverride(t, dsBin, []string{"release", "USB-TEST", "--owner", "native-caller"}, home, xdg, fakeADB, xcrunDir, nil)
		if code != 0 {
			t.Fatalf("device-slot final release exit=%d", code)
		}
	})

	t.Run("shared_override_env_mutual_exclusion", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		xdg := filepath.Join(tmp, "xdg")
		binDir := filepath.Join(tmp, "bin")
		xcrunDir := filepath.Join(tmp, "xcrun")
		sharedOverride := filepath.Join(tmp, "custom-shared-root")
		for _, d := range []string{home, xdg, binDir, xcrunDir, filepath.Join(sharedOverride, "leases")} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(sharedOverride, "pool.lock"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		emptyXcrun := "#!/bin/sh\nif [ \"$1\" = \"simctl\" ]; then printf '{\"runtimes\":[],\"devices\":{}}\\n'; else printf '{\"info\":{\"outcome\":\"success\",\"jsonVersion\":4},\"result\":{\"devices\":[]}}\\n'; fi\n"
		if err := os.WriteFile(filepath.Join(xcrunDir, "xcrun"), []byte(emptyXcrun), 0o755); err != nil {
			t.Fatal(err)
		}
		fakeADB := makeFakeADB(t, binDir, fakeADBOpts{
			devicesOutput: "List of devices attached\nUSB-TEST device model:Example_Android\n",
		})

		// When ADB_SLOT_STATE_DIR and DEVICE_SLOT_STATE_DIR point to the same
		// drained override root, both binaries share one pool.lock and refuse
		// conflicting leases in both directions (exit 5 / no_free_slot).
		sharedEnv := map[string]string{
			"ADB_SLOT_STATE_DIR":    sharedOverride,
			"DEVICE_SLOT_STATE_DIR": sharedOverride,
		}
		code, out, errOut := runNoStateOverride(t, asBin, []string{"lease", "--serial", "USB-TEST", "--owner", "ovr-legacy"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 0 {
			t.Fatalf("adb-slot lease on shared override: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runNoStateOverride(t, dsBin, []string{"lease", "--platform", "android", "--serial", "USB-TEST", "--owner", "ovr-native"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
			t.Fatalf("device-slot conflict on shared override: code=%d out=%q err=%q, want 5/no_free_slot", code, out, errOut)
		}
		code, _, _ = runNoStateOverride(t, asBin, []string{"release", "USB-TEST", "--owner", "ovr-legacy"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 0 {
			t.Fatalf("adb-slot release on shared override exit=%d", code)
		}

		code, out, errOut = runNoStateOverride(t, dsBin, []string{"lease", "--platform", "android", "--serial", "USB-TEST", "--owner", "ovr-native"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 0 {
			t.Fatalf("device-slot lease on shared override: code=%d out=%q err=%q", code, out, errOut)
		}
		code, out, errOut = runNoStateOverride(t, asBin, []string{"lease", "--serial", "USB-TEST", "--owner", "ovr-legacy"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
			t.Fatalf("adb-slot conflict on shared override: code=%d out=%q err=%q, want 5/no_free_slot", code, out, errOut)
		}
		code, _, _ = runNoStateOverride(t, dsBin, []string{"release", "USB-TEST", "--owner", "ovr-native"}, home, xdg, fakeADB, xcrunDir, sharedEnv)
		if code != 0 {
			t.Fatalf("device-slot release on shared override exit=%d", code)
		}
	})
}
