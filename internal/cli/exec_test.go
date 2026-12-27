package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/store"
)

func TestExecTakesOwnLeaseInjectsChildOnlyEnvPropagatesExitAndCleansUpKeepingFence(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// Pre-populate a 0500 tool-owned lease socket dir check: also verify during
	// child execution the active lease exists on disk, then after orderly exit
	// no active lease file and no socket directory remain while the persisted
	// fence stays at 1.
	stateMarker := filepath.Join(sb.tmp, "child-observed.txt")
	childScript := fmt.Sprintf(
		`printf '%%s|%%s|%%s\n' "$ANDROID_SERIAL" "$DEVICE_SLOT_LEASE" "${ADB_SERVER_SOCKET:-unset}" > %q; `+
			`test -f "%s/leases/${ANDROID_SERIAL}.json" || exit 91; `+
			`printf 'child-stdout-ok\n'; printf 'child-stderr-ok\n' >&2; exit 7`,
		stateMarker, sb.stateDir,
	)

	code, out, errOut := sb.runDeviceSlot(
		[]string{"exec", "--owner", "exec-tester", "--", "/bin/sh", "-c", childScript},
		fakeADB,
		map[string]string{"ANDROID_SERIAL": "parent-original-serial"},
	)
	if code != 7 {
		t.Fatalf("exec exit = %d, want child exit 7 (out=%q err=%q)", code, out, errOut)
	}
	if out != "child-stdout-ok\n" || errOut != "child-stderr-ok\n" {
		t.Fatalf("exec stdio mismatch: out=%q err=%q", out, errOut)
	}

	// Verify child observed injected lease env (and no ADB_SERVER_SOCKET).
	obsBytes, err := os.ReadFile(stateMarker)
	if err != nil {
		t.Fatalf("child observation file missing: %v", err)
	}
	parts := strings.Split(strings.TrimSpace(string(obsBytes)), "|")
	if len(parts) != 3 || parts[0] != "emulator-5554" || !strings.HasPrefix(parts[1], "sl-") || parts[2] != "unset" {
		t.Fatalf("unexpected child env observation: %q", string(obsBytes))
	}
	leaseID := parts[1]

	// Parent process environment was never mutated.
	if os.Getenv("DEVICE_SLOT_LEASE") == leaseID {
		t.Fatalf("parent process environment was unexpectedly mutated with child lease %q", leaseID)
	}

	// After orderly exit: NO active lease file, NO socket directory, persisted fence == 1!
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("active lease file survived orderly exec exit: %v", err)
	}
	if _, err := os.Stat(store.LeaseSocketDir(sb.stateDir, leaseID)); !os.IsNotExist(err) {
		t.Fatalf("lease socket dir exists after orderly exec exit: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, "emulator-5554")
	if err != nil || fence != 1 {
		t.Fatalf("persisted fence after exec = (%d, %v), want 1", fence, err)
	}

	// A second exec gets fence == 2 (never decreases) and cleans up a 0500 owned
	// socket directory if one was created for its lease during execution.
	secondScript := fmt.Sprintf(
		`dir="%s/leases/${DEVICE_SLOT_LEASE}"; mkdir -p "$dir" && printf '%%s\n' "$DEVICE_SLOT_LEASE" > "$dir/.device-slot-socket" && touch "$dir/adb.sock" && chmod 0500 "$dir"; printf '%%s' "$DEVICE_SLOT_LEASE"`,
		sb.stateDir,
	)
	code, out, errOut = sb.runDeviceSlot(
		[]string{"exec", "--owner", "exec-tester", "--", "/bin/sh", "-c", secondScript},
		fakeADB,
		nil,
	)
	if code != 0 || errOut != "" {
		t.Fatalf("second exec failed: code=%d out=%q err=%q", code, out, errOut)
	}
	secondLeaseID := strings.TrimSpace(out)
	if !strings.HasPrefix(secondLeaseID, "sl-") || secondLeaseID == leaseID {
		t.Fatalf("unexpected second lease id %q", secondLeaseID)
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("second lease file remained after orderly exit: %v", err)
	}
	if _, err := os.Stat(store.LeaseSocketDir(sb.stateDir, secondLeaseID)); !os.IsNotExist(err) {
		t.Fatalf("0500 socket dir remained after orderly exit: %v", err)
	}
	fence2, err := store.ReadFence(sb.stateDir, "emulator-5554")
	if err != nil || fence2 != 2 {
		t.Fatalf("persisted fence after second exec = (%d, %v), want 2", fence2, err)
	}
}

func TestExecNeverAttachesToExistingLeaseAndPassesFlagsAfterDoubleDashLiterally(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// Holder "alice" takes a standalone lease on the only slot.
	code, out, errOut := sb.runDeviceSlot([]string{"lease", "--owner", "alice"}, fakeADB, nil)
	if code != 0 {
		t.Fatalf("initial lease failed: %d %s %s", code, out, errOut)
	}
	heldLease := fmt.Sprint(asMap(t, parseJSONStrict(t, out, errOut)["data"])["lease_id"])

	// `exec --owner alice` MUST NOT attach to alice's existing lease; with only 1
	// slot it fails with exit 5 no_free_slot and leaves alice's lease intact.
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--owner", "alice", "--", "/bin/sh", "-c", "echo ran"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "no_free_slot" {
		t.Fatalf("exec attached to existing lease! code=%d out=%q err=%q", code, out, errOut)
	}
	code, out, errOut = sb.runDeviceSlot([]string{"ls"}, fakeADB, nil)
	if code != 0 || asMap(t, asSlice(t, asMap(t, parseJSONStrict(t, out, errOut)["data"])["items"])[0])["lease_id"] != heldLease {
		t.Fatalf("alice's existing lease was disturbed: %s", out)
	}

	// Release alice's lease, then verify global flags after "--" pass through literally.
	if c, _, _ := sb.runDeviceSlot([]string{"release", "--owner", "alice"}, fakeADB, nil); c != 0 {
		t.Fatalf("release failed: %d", c)
	}
	code, out, errOut = sb.runDeviceSlot(
		[]string{"exec", "--", "/bin/echo", "--json", "--pretty", "--help", "-y"},
		fakeADB,
		nil,
	)
	if code != 0 || errOut != "" || strings.TrimSpace(out) != "--json --pretty --help -y" {
		t.Fatalf("pass-through flags failed: code=%d out=%q err=%q", code, out, errOut)
	}

	// Local --profile h5 fails closed before starting child.
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--profile", "h5", "--", "/bin/echo", "bad"}, fakeADB, nil)
	if code != 5 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "capability_unsupported" {
		t.Fatalf("exec --profile h5 got code=%d out=%q err=%q", code, out, errOut)
	}
}

func TestExecDryRunAndMissingCommandCreateNoState(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// Missing command after "--" fails with exit 2 usage_error.
	for _, argv := range [][]string{{"exec"}, {"exec", "--"}} {
		code, out, errOut := sb.runDeviceSlot(argv, fakeADB, nil)
		if code != 2 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "usage_error" {
			t.Fatalf("%v got code=%d out=%q err=%q", argv, code, out, errOut)
		}
	}

	// Non-existent command fails before acquiring a lease (exit 4 not_found).
	code, out, errOut := sb.runDeviceSlot([]string{"exec", "--", "definitely-no-such-binary-xyz"}, fakeADB, nil)
	if code != 4 || asMap(t, parseJSONStrict(t, out, errOut)["error"])["code"] != "not_found" {
		t.Fatalf("missing binary got code=%d out=%q err=%q", code, out, errOut)
	}

	// --dry-run previews slot and command without running child or mutating state.
	sentinel := filepath.Join(sb.tmp, "must-not-exist")
	code, out, errOut = sb.runDeviceSlot([]string{"exec", "--dry-run", "--", "/bin/sh", "-c", "touch " + sentinel}, fakeADB, nil)
	if code != 0 || errOut != "" {
		t.Fatalf("exec --dry-run failed: code=%d out=%q err=%q", code, out, errOut)
	}
	var doc struct {
		OK   bool `json:"ok"`
		Data struct {
			Serial  string   `json:"serial"`
			DryRun  bool     `json:"dry_run"`
			Changed bool     `json:"changed"`
			Command []string `json:"command"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid dry-run JSON: %v (%s)", err, out)
	}
	if !doc.OK || doc.Data.Serial != "emulator-5554" || !doc.Data.DryRun || doc.Data.Changed || len(doc.Data.Command) != 3 {
		t.Fatalf("unexpected exec dry-run doc: %+v", doc)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("exec --dry-run executed child command!")
	}
	if _, err := os.Stat(sb.stateDir); !os.IsNotExist(err) {
		t.Fatalf("exec pre-flight/dry-run created stateDir: %v", err)
	}
}

func TestExecSIGTERMReleasesLeaseAndKeepsFence(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	readyFile := filepath.Join(sb.tmp, "ready")
	cmd := exec.Command(sb.deviceSlot, "exec", "--", "/bin/sh", "-c", fmt.Sprintf("touch %q; exec /bin/sleep 30", readyFile))
	cmd.Env = sb.envList(fakeADB, nil)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("child did not start in time; out=%q err=%q", outBuf.String(), errBuf.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 143 {
		t.Fatalf("SIGTERM exec exit = %v, want exit 143", err)
	}

	// Lease must be released while persisted fence remains at 1.
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("lease survived SIGTERM cleanup: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, "emulator-5554")
	if err != nil || fence != 1 {
		t.Fatalf("persisted fence after SIGTERM = (%d, %v), want 1", fence, err)
	}
}

func TestExecCleanupSucceedsEvenIfConfigCorruptedMidRun(t *testing.T) {
	sb := newSandbox(t)
	cfgPath := filepath.Join(sb.tmp, "slots.json")
	if err := os.WriteFile(cfgPath, []byte(`{"slots":[{"serial":"emulator-5554","kind":"emulator","role":"phone"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// S3-1: child corrupts DEVICE_SLOT_CONFIG while running, then exits 0.
	// Orderly exec cleanup must NOT reload config, must return exit 0, and must remove its lease.
	childScript := fmt.Sprintf(`printf 'child-stdout\n'; printf '{' > %q; exit 0`, cfgPath)
	code, out, errOut := sb.runDeviceSlot(
		[]string{"exec", "--owner", "alice", "--", "/bin/sh", "-c", childScript},
		fakeADB,
		map[string]string{"DEVICE_SLOT_CONFIG": cfgPath},
	)
	if code != 0 || out != "child-stdout\n" || errOut != "" {
		t.Fatalf("exec with corrupted config mid-run: code=%d out=%q err=%q, want 0/child-stdout/empty", code, out, errOut)
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("lease record remained after orderly exit: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, "emulator-5554")
	if err != nil || fence != 1 {
		t.Fatalf("persisted fence = (%d, %v), want 1", fence, err)
	}
}

func TestExecSIGTERMKillsTermIgnoringChildBeforeReleasingLease(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})
	pidFile := filepath.Join(sb.tmp, "child.pid")
	// S3-2: direct child ignores SIGTERM and stays alive; exec must force-kill
	// and reap it before releasing the lease so no second caller overlaps with it.
	cmd := exec.Command(sb.deviceSlot, "exec", "--", "/bin/sh", "-c",
		fmt.Sprintf(`trap '' TERM; printf '%%d' "$$" > %q; while true; do sleep 1; done`, pidFile))
	cmd.Env = sb.envList(fakeADB, nil)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	var childPID int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if raw, err := os.ReadFile(pidFile); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &childPID); err == nil && childPID > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("child did not write PID in time; out=%q err=%q", outBuf.String(), errBuf.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	if err := cmd.Process.Signal(unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 143 {
		t.Fatalf("SIGTERM exit = %v, want 143", err)
	}

	// Direct child must already be dead before the lease was released!
	if err := unix.Kill(childPID, 0); err == nil {
		_ = unix.Kill(childPID, unix.SIGKILL)
		t.Fatalf("direct child PID %d is still alive after exec released lease!", childPID)
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("lease survived SIGTERM+SIGKILL cleanup: %v", err)
	}
}

func TestExecRelativePATHAndPassthroughSchema(t *testing.T) {
	sb := newSandbox(t)
	fakeADB := makeFakeADB(t, sb.binDir, fakeADBOpts{
		devicesOutput: "List of devices attached\nemulator-5554 device model:Pixel\n",
	})

	// S3-4: schema exec must declare output:"passthrough".
	code, out, errOut := sb.runDeviceSlot([]string{"schema", "exec"}, fakeADB, nil)
	if code != 0 || errOut != "" {
		t.Fatalf("schema exec failed: code=%d err=%q", code, errOut)
	}
	if asMap(t, parseJSONStrict(t, out, errOut)["data"])["output"] != "passthrough" {
		t.Fatalf("schema exec output != passthrough: %s", out)
	}

	// S3-3: executable found via PATH=. succeeds in both --dry-run and real exec.
	workDir := filepath.Join(sb.tmp, "cwd")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localScript := filepath.Join(workDir, "probe-local-cmd")
	if err := os.WriteFile(localScript, []byte("#!/bin/sh\nexit 24\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runInWorkDir := func(args ...string) (int, string, string) {
		cmd := exec.Command(sb.deviceSlot, args...)
		cmd.Dir = workDir
		cmd.Env = sb.envList(fakeADB, map[string]string{"PATH": ".:" + sb.xcrunDir + ":/usr/bin:/bin"})
		var o, e bytes.Buffer
		cmd.Stdout = &o
		cmd.Stderr = &e
		err := cmd.Run()
		rc := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				rc = ee.ExitCode()
			} else {
				t.Fatalf("exec error: %v", err)
			}
		}
		return rc, o.String(), e.String()
	}

	rc, o, e := runInWorkDir("exec", "--dry-run", "--", "probe-local-cmd")
	if rc != 0 || e != "" {
		t.Fatalf("dry-run relative PATH: rc=%d out=%q err=%q", rc, o, e)
	}
	rc, o, e = runInWorkDir("exec", "--", "probe-local-cmd")
	if rc != 24 || e != "" {
		t.Fatalf("real exec relative PATH: rc=%d out=%q err=%q, want 24", rc, o, e)
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("lease left behind after relative PATH exec: %v", err)
	}
}

func TestExecCleanupNotBlockedBySlowConcurrentUnknownRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 11 s")
	}
	sb := newSandbox(t)
	childReady := filepath.Join(sb.tmp, "child-ready")
	adbEntered := filepath.Join(sb.tmp, "adb-entered")
	slowFlag := filepath.Join(sb.tmp, "slow-next-adb")

	// Fake adb sleeps 3.5s (> 3s pool lock timeout) once slowFlag exists,
	// touching adbEntered so the exec child exits right while slow adb runs.
	slowADB := filepath.Join(sb.binDir, "adb-slow")
	script := fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
  touch %q
  sleep 3.5
fi
printf 'List of devices attached\nemulator-5554 device model:Pixel\n'
exit 0
`, slowFlag, adbEntered)
	if err := os.WriteFile(slowADB, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Start `exec`: child signals readiness, waits for adbEntered, prints child-ok, exits 0.
	childCmd := fmt.Sprintf(`touch %q; while [ ! -f %q ]; do sleep 0.05; done; printf 'child-ok\n'; exit 0`, childReady, adbEntered)
	execCmd := exec.Command(sb.deviceSlot, "exec", "--owner", "alice", "--", "/bin/sh", "-c", childCmd)
	execCmd.Env = sb.envList(slowADB, nil)
	var execOut, execErr bytes.Buffer
	execCmd.Stdout = &execOut
	execCmd.Stderr = &execErr
	if err := execCmd.Start(); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(childReady); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = execCmd.Process.Kill()
			_ = execCmd.Wait()
			t.Fatalf("exec child did not start in time; out=%q err=%q", execOut.String(), execErr.String())
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Now arm slow adb and launch concurrent `release UNKNOWN-DEVICE --owner other` (S3-1).
	if err := os.WriteFile(slowFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	relDone := make(chan int, 1)
	go func() {
		c, _, _ := sb.runDeviceSlot([]string{"release", "UNKNOWN-DEVICE", "--owner", "other"}, slowADB, nil)
		relDone <- c
	}()

	// Exec must finish promptly with exit 0, empty stderr, and its lease cleanly removed
	// BEFORE the 3.5s slow adb call even completes!
	if err := execCmd.Wait(); err != nil {
		t.Fatalf("exec failed under slow concurrent unknown release: %v (out=%q err=%q)", err, execOut.String(), execErr.String())
	}
	if execOut.String() != "child-ok\n" || execErr.String() != "" {
		t.Fatalf("unexpected exec stdio: out=%q err=%q", execOut.String(), execErr.String())
	}
	if _, err := os.Stat(store.LeaseFile(sb.stateDir, "emulator-5554")); !os.IsNotExist(err) {
		t.Fatalf("lease file remained after orderly exec exit: %v", err)
	}
	fence, err := store.ReadFence(sb.stateDir, "emulator-5554")
	if err != nil || fence != 1 {
		t.Fatalf("persisted fence = (%d, %v), want 1", fence, err)
	}
	if relCode := <-relDone; relCode != 4 {
		t.Fatalf("concurrent unknown release exit = %d, want 4", relCode)
	}
}
