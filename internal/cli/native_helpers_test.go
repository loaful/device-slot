package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
)

var (
	buildBinOnce sync.Once
	builtBinDir  string
	builtBinErr  error
)

func testBinaries(t *testing.T) (deviceSlotBin string) {
	t.Helper()
	buildBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "device-slot-testbin-*")
		if err != nil {
			builtBinErr = err
			return
		}
		bin := filepath.Join(dir, "device-slot")
		args := []string{"build", "-o", bin}
		if raceDetector {
			args = append(args, "-race")
		}
		cmd := exec.Command("go", append(args, "../../cmd/device-slot")...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			builtBinErr = fmt.Errorf("go build failed: %v\n%s", err, out)
			return
		}
		firstRuns(bin)
		builtBinDir = dir
	})
	if builtBinErr != nil {
		t.Fatal(builtBinErr)
	}
	return filepath.Join(builtBinDir, "device-slot")
}

// AsCLIEnv makes this test binary run as device-slot over the real process
// streams, but with no adb and no macOS tools, so that `lend setup` saves for
// real while no applet is built or registered and no adb server is asked. The
// value "broken-mac" adds macOS tools that fail.
const AsCLIEnv = "DEVICE_SLOT_TEST_AS_CLI"

func runAsCLI(mode string) int {
	home := os.Getenv("HOME")
	p := Process{
		Argv0:   "device-slot",
		Args:    os.Args[1:],
		Getenv:  os.Getenv,
		Environ: os.Environ,
		Home:    home,
		Cwd:     home,
		ADB:     noADB{},
		Streams: envelope.Process(),
	}
	if mode == "broken-mac" {
		p.Mac = BrokenMacTools{}
	}
	return Execute(BuildFor("device-slot"), p)
}

type noADB struct{ adb.Client }

func (noADB) FindBinary(func(string) string, string) (string, error) {
	return "", envelope.New(envelope.CodeAdbUnavailable, "no adb in this test")
}

// BrokenMacTools is a Mac on which every tool fails.
type BrokenMacTools struct{}

func (BrokenMacTools) Run(context.Context, string, ...string) (MacToolResult, error) {
	return MacToolResult{}, errors.New("no macOS tools here")
}

func TestMain(m *testing.M) {
	if mode := os.Getenv(AsCLIEnv); mode != "" {
		os.Exit(runAsCLI(mode))
	}
	code := m.Run()
	if builtBinDir != "" {
		_ = os.RemoveAll(builtBinDir)
	}
	os.Exit(code)
}

// firstRuns runs each program once and does not care how that ends. macOS holds
// back the first run of a new program while it asks Apple about it, for 3 s
// when there is no answer, and no bound on device-slot is about that.
func firstRuns(programs ...string) {
	var wg sync.WaitGroup
	for _, p := range programs {
		cmd := exec.Command(p)
		cmd.Env = []string{"PATH=/usr/bin:/bin"} // no HOME: nothing of the user's is in reach
		wg.Go(func() { _ = cmd.Run() })
	}
	wg.Wait()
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
}

func newSandbox(t *testing.T) *cliSandbox {
	t.Helper()
	ds := testBinaries(t)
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
	}
}

func (s *cliSandbox) envList(adbPath string, extra map[string]string) []string {
	m := map[string]string{
		"HOME":                  s.home,
		"XDG_CONFIG_HOME":       s.xdgConfig,
		"PATH":                  s.xcrunDir + ":/usr/bin:/bin",
		"DEVICE_SLOT_STATE_DIR": s.stateDir,
	}
	if n, ok := os.LookupEnv("GOMAXPROCS"); ok {
		m["GOMAXPROCS"] = n // the processors of a run are those of its commands too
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

func (s *cliSandbox) runBin(bin string, args []string, adbPath string, extra map[string]string) (int, string, string) {
	s.t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = s.envList(adbPath, extra)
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

func (s *cliSandbox) runDeviceSlot(args []string, adbPath string, extra map[string]string) (int, string, string) {
	return s.runBin(s.deviceSlot, args, adbPath, extra)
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

	// Late release from old exported shell carrying DEVICE_SLOT_LEASE=<gen1> also changes nothing.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "--owner", "alice"},
		fakeADB,
		map[string]string{"ANDROID_SERIAL": "emulator-5554", "DEVICE_SLOT_LEASE": gen1Lease},
	)
	if code != 0 {
		t.Fatalf("exported-env late release exit=%d out=%s", code, out)
	}
	envLate := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if envLate["released"] != false || envLate["changed"] != false || envLate["ignored"] != true {
		t.Fatalf("exported-env late release should be ignored no-op: %+v", envLate)
	}

	// Unscoped release and renew without lease/fence proof cannot touch a takeover winner.
	code, out, errOut = sb.runDeviceSlot([]string{"release", "--owner", "alice"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("unscoped release on takeover winner: code=%d out=%s, want 5/fence_mismatch", code, out)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"renew", "--owner", "alice", "--ttl", "10m"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "fence_mismatch" {
		t.Fatalf("unscoped renew on takeover winner: code=%d out=%s, want 5/fence_mismatch", code, out)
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

	// Winning shell with DEVICE_SLOT_LEASE=<winnerLease> releases cleanly.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "--owner", "alice"},
		fakeADB,
		map[string]string{"DEVICE_SLOT_LEASE": winnerLease},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("winner release failed: code=%d out=%s", code, out)
	}
}

// TestDeviceSlotForceReleaseRefusedInAgentSession pins the agent-session guard
// on `release --force`: any non-empty harness session variable (including a
// misspelled "0" or a lone space) refuses with exit 6 guard_refused and leaves
// the lease held, while the refusal never prints the variable's value. A
// terminal shell (all four unset) lets the confirmed force release proceed, and
// the retired AGY_UNATTENDED / OWL_DISPATCH_RUN* markers no longer participate.
func TestDeviceSlotForceReleaseRefusedInAgentSession(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	if c, o, e := sb.runDeviceSlot([]string{"lease", "--owner", "alice"}, fakeADB, nil); c != 0 {
		t.Fatalf("lease failed: %d %s %s", c, o, e)
	}
	force := []string{"release", "emulator-5554", "--force", "--confirm", "emulator-5554"}
	leaseFile := filepath.Join(sb.stateDir, "leases", "emulator-5554.json")
	sessionVars := []string{"CLAUDECODE", "CODEX_THREAD_ID", "PI_SESSION_ID", "ANTIGRAVITY_AGENT"}

	for _, name := range sessionVars {
		for _, value := range []string{"1", "0", " ", "session-id-xyz"} {
			code, out, errOut := sb.runDeviceSlot(force, fakeADB, map[string]string{name: value})
			doc := parseJSONStrict(t, out, errOut)
			e := asMap(t, doc["error"])
			if code != 6 || e["code"] != "guard_refused" {
				t.Fatalf("%s=%q force release: code=%d out=%s", name, value, code, out)
			}
			d := asMap(t, e["details"])
			if d["reason"] != "agent_session" || d["serial"] != "emulator-5554" {
				t.Fatalf("%s=%q refusal details = %v", name, value, d)
			}
			if set := asSlice(t, d["session_env"]); len(set) != 1 || set[0] != name {
				t.Fatalf("%s=%q refusal session_env = %v", name, value, set)
			}
			if msg, _ := e["message"].(string); !strings.Contains(msg, "agent session") || !strings.Contains(msg, name) {
				t.Fatalf("%s=%q refusal message = %q", name, value, msg)
			}
			if e["next_action"] != "device-slot ls" {
				t.Fatalf("%s=%q refusal next_action = %v", name, value, e["next_action"])
			}
			if strings.Contains(out+errOut, "session-id-xyz") {
				t.Fatalf("%s=%q refusal printed the session variable's value: %s", name, value, out)
			}
			if _, err := os.Stat(leaseFile); err != nil {
				t.Fatalf("%s=%q refusal touched the lease: %v", name, value, err)
			}
		}
	}

	// Several session variables at once are all named.
	code, out, errOut := sb.runDeviceSlot(force, fakeADB, map[string]string{"CLAUDECODE": "1", "PI_SESSION_ID": "2"})
	e := asMap(t, parseJSONStrict(t, out, errOut)["error"])
	if code != 6 || e["code"] != "guard_refused" {
		t.Fatalf("two session variables: code=%d out=%s", code, out)
	}
	if set := asSlice(t, asMap(t, e["details"])["session_env"]); len(set) != 2 || set[0] != "CLAUDECODE" || set[1] != "PI_SESSION_ID" {
		t.Fatalf("two session variables session_env = %v", set)
	}

	// Inside an agent session, --dry-run stays a read-only preview.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "emulator-5554", "--force", "--dry-run"},
		fakeADB,
		map[string]string{"CLAUDECODE": "1"},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["dry_run"] != true {
		t.Fatalf("force dry-run inside an agent session: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(leaseFile); err != nil {
		t.Fatalf("force dry-run touched the lease: %v", err)
	}

	// A terminal shell lets the confirmed force release proceed; the retired
	// dispatch markers do not refuse it. Explicit empty assignments count as
	// unset, and so does a shell where the four keys are absent at all.
	emptyVars := map[string]string{
		"CLAUDECODE":          "",
		"CODEX_THREAD_ID":     "",
		"PI_SESSION_ID":       "",
		"ANTIGRAVITY_AGENT":   "",
		"AGY_UNATTENDED":      "1",
		"OWL_DISPATCH_RUN":    "1",
		"OWL_DISPATCH_RUN_ID": "1",
	}
	code, out, errOut = sb.runDeviceSlot(force, fakeADB, emptyVars)
	if code != 0 {
		t.Fatalf("force release with empty session variables: code=%d out=%s err=%s", code, out, errOut)
	}
	if _, err := os.Stat(leaseFile); !os.IsNotExist(err) {
		t.Fatalf("force release with empty session variables left the lease file: %v", err)
	}
	if c, o, e := sb.runDeviceSlot([]string{"lease", "--owner", "alice"}, fakeADB, nil); c != 0 {
		t.Fatalf("re-lease failed: %d %s %s", c, o, e)
	}
	absentVars := map[string]string{
		"AGY_UNATTENDED":      "1",
		"OWL_DISPATCH_RUN":    "1",
		"OWL_DISPATCH_RUN_ID": "1",
	}
	code, out, errOut = sb.runDeviceSlot(force, fakeADB, absentVars)
	if code != 0 {
		t.Fatalf("force release from a terminal shell: code=%d out=%s err=%s", code, out, errOut)
	}
	if _, err := os.Stat(leaseFile); !os.IsNotExist(err) {
		t.Fatalf("force release left the lease file: %v", err)
	}
}

// TestDeviceSlotReleaseInAgentSession pins what the agent-session guard leaves
// alone: a dry-run preview and a normal scoped owner release still succeed with
// a harness session variable set.
func TestDeviceSlotReleaseInAgentSession(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	if c, o, e := sb.runDeviceSlot([]string{"lease", "--owner", "alice"}, fakeADB, nil); c != 0 {
		t.Fatalf("lease failed: %d %s %s", c, o, e)
	}
	leaseFile := filepath.Join(sb.stateDir, "leases", "emulator-5554.json")
	agent := map[string]string{"PI_SESSION_ID": "sess-1"}

	code, out, errOut := sb.runDeviceSlot([]string{"release", "emulator-5554", "--owner", "alice", "--dry-run"}, fakeADB, agent)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["dry_run"] != true {
		t.Fatalf("scoped dry-run inside an agent session: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(leaseFile); err != nil {
		t.Fatalf("scoped dry-run touched the lease: %v", err)
	}

	code, out, errOut = sb.runDeviceSlot([]string{"release", "emulator-5554", "--owner", "alice", "--lease", "sl-bogus", "--fence", "99"}, fakeADB, agent)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["changed"] != false {
		t.Fatalf("stale scoped release inside an agent session: code=%d out=%s", code, out)
	}

	code, out, errOut = sb.runDeviceSlot([]string{"release", "emulator-5554", "--owner", "alice"}, fakeADB, agent)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["released"] != true {
		t.Fatalf("scoped release inside an agent session: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(leaseFile); !os.IsNotExist(err) {
		t.Fatalf("scoped release left the lease file: %v", err)
	}
}

func TestDeviceSlotReviewRegressionsH5GuardDryRunAndUnownedDir(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// Local --profile h5 fails closed with exit 5 capability_unsupported and writes nothing.
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--profile", "h5", "--owner", "alice"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "capability_unsupported" {
		t.Fatalf("local h5 lease: code=%d out=%s", code, out)
	}
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("h5 refusal created state dir: %v", err)
	}

	// Acquire a normal lease, plant an unrecognized dir inside leases/, and verify `ls` leaves it untouched.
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

	// `device-slot release --force --dry-run` remains a read-only preview.
	code, out, errOut = sb.runDeviceSlot(
		[]string{"release", "emulator-5554", "--force", "--dry-run"},
		fakeADB,
		map[string]string{"CLAUDECODE": "1"},
	)
	if code != 0 || asMap(t, parseJSONStrict(t, out, errOut)["data"])["dry_run"] != true {
		t.Fatalf("native force dry-run preview: code=%d out=%s", code, out)
	}
}

// TestAdbSlotRetirementA6 verifies matrix row A6 (v1.0.0 spec §10/§11):
//   - argv[0] == "adb-slot" behaves identically to device-slot (ignored, not refused);
//   - ADB_SLOT_* env vars and ~/.adb-slot / ~/.config/adb-slot are never read or created;
//   - no legacy adb-slot skill is exposed;
//   - Android leases export ANDROID_SERIAL and DEVICE_SLOT_LEASE (never ADB_SLOT_LEASE).
func TestAdbSlotRetirementA6(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// Symlink invoked with argv[0] == "adb-slot".
	adbSlotLink := filepath.Join(t.TempDir(), "adb-slot")
	if err := os.Symlink(sb.deviceSlot, adbSlotLink); err != nil {
		t.Fatal(err)
	}

	// 1. Invoking via adb-slot symlink behaves identically to device-slot:
	//    version reports name "device-slot" (no adb_slot_compat capability),
	//    schema exposes native commands (upgrade, borrow, lend, screen),
	//    and skill show prints device-slot's JSON envelope (not legacy adb-slot markdown).
	code, out, errOut := sb.runBin(adbSlotLink, []string{"version"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot argv version: code=%d out=%q err=%q", code, out, errOut)
	}
	vdata := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if vdata["name"] != "device-slot" {
		t.Fatalf("adb-slot argv version name = %v, want device-slot", vdata["name"])
	}
	for _, capRaw := range asSlice(t, vdata["capabilities"]) {
		if fmt.Sprint(capRaw) == "adb_slot_compat" {
			t.Fatalf("version capabilities still advertise adb_slot_compat: %v", vdata["capabilities"])
		}
	}

	code, out, errOut = sb.runBin(adbSlotLink, []string{"schema"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot argv schema: code=%d out=%q err=%q", code, out, errOut)
	}
	sdata := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if sdata["name"] != "device-slot" {
		t.Fatalf("adb-slot argv schema name = %v, want device-slot", sdata["name"])
	}
	verbs := asMap(t, sdata["verbs"])
	for _, wantVerb := range []string{"upgrade", "borrow.run", "lend.accept", "screen.serve"} {
		if _, ok := verbs[wantVerb]; !ok {
			t.Fatalf("adb-slot argv schema missing native verb %q", wantVerb)
		}
	}

	code, out, errOut = sb.runBin(adbSlotLink, []string{"skill", "show"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("adb-slot argv skill show: code=%d out=%q err=%q", code, out, errOut)
	}
	skData := asMap(t, parseJSONStrict(t, out, errOut)["data"])
	if skData["name"] != "device-slot" {
		t.Fatalf("skill show name = %v, want device-slot", skData["name"])
	}
	if strings.Contains(fmt.Sprint(skData["markdown"]), "name: adb-slot") {
		t.Fatalf("skill show unexpectedly returned legacy adb-slot markdown")
	}

	// 2. Plant ~/.adb-slot, ~/.config/adb-slot/config.json, and all ADB_SLOT_* env vars;
	//    none of them may be read, and ~/.adb-slot must never be touched.
	tmpHome := filepath.Join(t.TempDir(), "home")
	tmpXDG := filepath.Join(t.TempDir(), "xdg")
	legacyState := filepath.Join(tmpHome, ".adb-slot")
	legacyCfgDir := filepath.Join(tmpXDG, "adb-slot")
	for _, d := range []string{legacyState, legacyCfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Corrupt config under ~/.config/adb-slot/config.json and under ADB_SLOT_CONFIG:
	// if either were read, ls would fail with exit 2 invalid_input.
	badLegacyCfg := filepath.Join(legacyCfgDir, "config.json")
	if err := os.WriteFile(badLegacyCfg, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	badEnvCfg := filepath.Join(t.TempDir(), "bad-adb-slot-cfg.json")
	if err := os.WriteFile(badEnvCfg, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Plant an active lease inside ~/.adb-slot/leases/emulator-5554.json:
	// device-slot must ignore ~/.adb-slot and see emulator-5554 as free.
	if err := os.MkdirAll(filepath.Join(legacyState, "leases"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyState, "leases", "emulator-5554.json"), []byte(`{"lease_id":"sl-legacy","serial":"emulator-5554","owner":"ghost","fence":99,"expires_epoch":4102444800}`), 0o600); err != nil {
		t.Fatal(err)
	}

	argsLog := filepath.Join(t.TempDir(), "adb-args.log")
	adbWithLog := makeFakeADB(t, filepath.Join(t.TempDir(), "adb-bin"), fakeADBOpts{
		devicesOutput:  "List of devices attached\nemulator-5554 device model:Pixel\n",
		recordArgsPath: argsLog,
	})
	cmd := exec.Command(adbSlotLink, "ls")
	cmd.Env = []string{
		"HOME=" + tmpHome,
		"XDG_CONFIG_HOME=" + tmpXDG,
		"PATH=" + sb.xcrunDir + ":/usr/bin:/bin",
		"ADB_PATH=" + adbWithLog,
		"ADB_SLOT_STATE_DIR=" + legacyState,
		"ADB_SLOT_CONFIG=" + badEnvCfg,
		"ADB_SLOT_ADB_PORT=not-a-port",
		"ADB_SLOT_OWNER=bad\nowner",
		"ADB_SLOT_LEASE=bad\nlease",
		"ADB_SLOT_TRACE_ID=legacy-trace-should-ignore",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ls with ignored ADB_SLOT_* vars failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	lsDoc := parseJSONStrict(t, stdout.String(), stderr.String())
	meta := asMap(t, lsDoc["meta"])
	if meta["trace_id"] != nil && fmt.Sprint(meta["trace_id"]) != "" {
		t.Fatalf("ADB_SLOT_TRACE_ID was read into meta.trace_id: %v", meta["trace_id"])
	}
	lsItems := asSlice(t, asMap(t, lsDoc["data"])["items"])
	if len(lsItems) != 1 || asMap(t, lsItems[0])["state"] != "free" {
		t.Fatalf("ls unexpectedly read ~/.adb-slot state: %+v", lsItems)
	}
	loggedArgs, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(loggedArgs), "-P 5037") {
		t.Fatalf("expected default port 5037 when only ADB_SLOT_ADB_PORT is set, got %q", string(loggedArgs))
	}

	// 2b. Directly exercise owner and lease env fallbacks with poisoned ADB_SLOT_OWNER
	//     and ADB_SLOT_LEASE (without --owner / --lease / --fence or native overrides).
	//     Both commands would exit 2 (invalid_input) if those legacy vars were still read.
	implicitOwnerCmd := exec.Command(adbSlotLink, "lease", "--dry-run")
	implicitOwnerCmd.Env = []string{
		"HOME=" + tmpHome,
		"XDG_CONFIG_HOME=" + tmpXDG,
		"PATH=" + sb.xcrunDir + ":/usr/bin:/bin",
		"ADB_PATH=" + adbWithLog,
		"ADB_SLOT_OWNER=bad\nowner",
	}
	stdout.Reset()
	stderr.Reset()
	implicitOwnerCmd.Stdout = &stdout
	implicitOwnerCmd.Stderr = &stderr
	if err := implicitOwnerCmd.Run(); err != nil {
		t.Fatalf("implicit-owner lease --dry-run must ignore poisoned ADB_SLOT_OWNER: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	_ = parseJSONStrict(t, stdout.String(), stderr.String())

	implicitLeaseCmd := exec.Command(adbSlotLink, "release", "--dry-run", "--owner", "native-user")
	implicitLeaseCmd.Env = []string{
		"HOME=" + tmpHome,
		"XDG_CONFIG_HOME=" + tmpXDG,
		"PATH=" + sb.xcrunDir + ":/usr/bin:/bin",
		"ADB_PATH=" + adbWithLog,
		"ADB_SLOT_LEASE=bad\nlease",
	}
	stdout.Reset()
	stderr.Reset()
	implicitLeaseCmd.Stdout = &stdout
	implicitLeaseCmd.Stderr = &stderr
	if err := implicitLeaseCmd.Run(); err != nil {
		t.Fatalf("release --dry-run without --lease/--fence must ignore poisoned ADB_SLOT_LEASE: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	_ = parseJSONStrict(t, stdout.String(), stderr.String())

	// 3. Android local lease exports ANDROID_SERIAL and DEVICE_SLOT_LEASE (never ADB_SLOT_LEASE),
	//    and writes state under ~/.device-slot (leaving ~/.adb-slot untouched).
	leaseCmd := exec.Command(adbSlotLink, "lease", "--owner", "native-user", "--export-env")
	leaseCmd.Env = []string{
		"HOME=" + tmpHome,
		"XDG_CONFIG_HOME=" + tmpXDG,
		"PATH=" + sb.xcrunDir + ":/usr/bin:/bin",
		"ADB_PATH=" + adbWithLog,
		"ADB_SLOT_OWNER=wrong-owner",
		"ADB_SLOT_STATE_DIR=" + legacyState,
	}
	stdout.Reset()
	stderr.Reset()
	leaseCmd.Stdout = &stdout
	leaseCmd.Stderr = &stderr
	if err := leaseCmd.Run(); err != nil {
		t.Fatalf("lease --export-env failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on --export-env: %q", stderr.String())
	}
	expOut := stdout.String()
	if !strings.Contains(expOut, "export ANDROID_SERIAL='emulator-5554'") || !strings.Contains(expOut, "export DEVICE_SLOT_LEASE='sl-") {
		t.Fatalf("Android --export-env must export ANDROID_SERIAL and DEVICE_SLOT_LEASE, got:\n%s", expOut)
	}
	if strings.Contains(expOut, "ADB_SLOT_LEASE") {
		t.Fatalf("Android --export-env must not mention ADB_SLOT_LEASE, got:\n%s", expOut)
	}
	if _, err := os.Stat(filepath.Join(tmpHome, ".device-slot", "leases", "emulator-5554.json")); err != nil {
		t.Fatalf("expected lease under ~/.device-slot, got: %v", err)
	}
}
