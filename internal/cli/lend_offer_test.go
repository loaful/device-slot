package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
)

const (
	offerSimUDID  = "5B2E7C1A-9D3F-4E6B-8A1C-0F2D4B6E8A10"
	offerPhysID   = "F1C710A1-81F7-4BAA-8F11-102030405060"
	offerPhysUDID = "00008140-0011223344556677"
)

type offerSandbox struct {
	*cliSandbox
	adb    string
	broker string
	simSet string
}

// newOfferSandbox: a fake adb listing one physical phone and one emulator, a
// fake xcrun listing one booted simulator and one paired iPhone, a loopback
// broker trusted in lend/config.json (relay only), and no real device.
func newOfferSandbox(t *testing.T) *offerSandbox {
	t.Helper()
	sb := newSandbox(t)
	sb.stateDir = shortCLIStateDir(t, "ds-off-")
	adbPath := makeFakeADB(t, sb.binDir, fakeADBOpts{devicesOutput: "List of devices attached\n" +
		"USB-OFFER-1            device product:panther model:Pixel_9 device:panther transport_id:17\n" +
		"emulator-5554          device product:sdk model:Emu device:emu transport_id:3\n"})
	makeFakeXcrun(t, sb.xcrunDir, fakeXcrunOpts{
		simJSON:       fmt.Sprintf(`{"runtimes":[{"identifier":"com.apple.CoreSimulator.SimRuntime.iOS-27-0","platform":"iOS","name":"iOS 27.0"}],"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-0":[{"udid":%q,"name":"iPhone 17 Pro","state":"Booted","isAvailable":true,"deviceTypeIdentifier":"com.apple.CoreSimulator.SimDeviceType.iPhone-17-Pro"}]}}`, offerSimUDID),
		devicectlJSON: fmt.Sprintf(`{"info":{"outcome":"success","jsonVersion":4},"result":{"devices":[{"identifier":%q,"connectionProperties":{"pairingState":"paired","tunnelState":"connected","transportType":"wired"},"deviceProperties":{"name":"Lab iPhone","developerModeStatus":"enabled"},"hardwareProperties":{"deviceType":"iPhone","marketingName":"Example iPhone","platform":"iOS","reality":"physical","udid":%q}}]}}`, offerPhysID, offerPhysUDID),
	})
	firstRuns(adbPath, filepath.Join(sb.xcrunDir, "xcrun"))
	simSet := filepath.Join(sb.tmp, "sims")
	if err := os.MkdirAll(simSet, 0o755); err != nil {
		t.Fatal(err)
	}
	_, brokerURL := startBorrowE2EBroker(t)
	if _, err := lend.SaveConfig(sb.stateDir, lend.Config{Version: 1, Brokers: []string{brokerURL}, Transport: lend.TransportRelay}); err != nil {
		t.Fatal(err)
	}
	s := &offerSandbox{cliSandbox: sb, adb: adbPath, broker: brokerURL, simSet: simSet}
	t.Cleanup(s.killWorkers)
	return s
}

func (s *offerSandbox) env(extra map[string]string) []string {
	m := map[string]string{"DEVICE_SLOT_SIMULATOR_SET": s.simSet, "DEVICE_SLOT_ADB_PORT": "1"}
	for k, v := range extra {
		m[k] = v
	}
	return s.envList(s.adb, m)
}

// killWorkers stops every worker a test left behind: SIGTERM so it cleans
// its control socket dir, SIGKILL if it is still alive after 2 s.
func (s *offerSandbox) killWorkers() {
	entries, _ := os.ReadDir(store.LeasesDir(s.stateDir))
	var pids []int
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rec, ok, err := store.ReadLeaseRaw(s.stateDir, strings.TrimSuffix(e.Name(), ".json"))
		if err == nil && ok && rec.PID != nil && *rec.PID > 1 && *rec.PID != os.Getpid() {
			pids = append(pids, *rec.PID)
			_ = syscall.Kill(*rec.PID, syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for _, pid := range pids {
		for pidAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if pidAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

type offerCall struct {
	code   int
	stdout string
	stderr string
	took   time.Duration
}

// run executes the binary the way an agent tool does: stdout and stderr
// captured to EOF (cmd.Run waits for both pipes to close).
func (s *offerSandbox) run(t *testing.T, extra map[string]string, args ...string) offerCall {
	t.Helper()
	cmd := exec.Command(s.deviceSlot, args...)
	cmd.Env = s.env(extra)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	start := time.Now()
	err := cmd.Run()
	c := offerCall{stdout: out.String(), stderr: errb.String(), took: time.Since(start)}
	if ee, ok := err.(*exec.ExitError); ok {
		c.code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return c
}

func offerData(t *testing.T, c offerCall) map[string]any {
	t.Helper()
	if c.code != 0 {
		t.Fatalf("exit %d: %s %s", c.code, c.stdout, c.stderr)
	}
	if n := strings.Count(strings.TrimSpace(c.stdout), "\n"); n != 0 {
		t.Fatalf("stdout carries %d lines, want one envelope: %s", n+1, c.stdout)
	}
	env := parseJSONStrict(t, c.stdout, c.stderr)
	return asMap(t, env["data"])
}

func (s *offerSandbox) lease(t *testing.T, serial string) (store.LeaseRecord, bool) {
	t.Helper()
	rec, ok, err := store.ReadLeaseRaw(s.stateDir, serial)
	if err != nil {
		t.Fatal(err)
	}
	return rec, ok
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// TestLendOfferOneCommandEveryDeviceKind witnesses spec §9.1 and §9.13: one
// command with no gate flag (and a harness session variable set) exits 0 within 2 s with one
// envelope whose only URL is claim_url, leaves a live worker whose PID holds
// the `offered` lease, and the printed stop_argv ends it keeping the fence.
func TestLendOfferOneCommandEveryDeviceKind(t *testing.T) {
	cases := []struct {
		name, platform, kind, serial, deviceKind string
		extra                                    []string
		wantRights                               string
	}{
		{"android physical", "android", "physical", "USB-OFFER-1", "physical", nil, "interact"},
		{"android emulator", "android", "simulator", "emulator-5554", "emulator", nil, "interact"},
		{"ios simulator", "ios", "simulator", offerSimUDID, "simulator", []string{"--rights", "info", "--no-screen"}, "info"},
		{"ios physical", "ios", "physical", offerPhysUDID, "physical", []string{"--rights", "info", "--no-screen"}, "info"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newOfferSandbox(t)
			args := append([]string{"--json", "lend", "offer", "--platform", tc.platform, "--kind", tc.kind}, tc.extra...)
			c := s.run(t, map[string]string{"CLAUDECODE": "1"}, args...)
			d := offerData(t, c)
			if c.took > 2*time.Second {
				timed(t, "lend offer took %s, want at most 2 s", c.took)
			}
			claimURL, _ := d["claim_url"].(string)
			if !strings.HasPrefix(claimURL, s.broker+"/open#v=1&") {
				t.Fatalf("claim_url = %q", claimURL)
			}
			if strings.Count(c.stdout, "://") != 1 {
				t.Fatalf("stdout carries a URL besides claim_url: %s", c.stdout)
			}
			for _, raw := range []string{offerSimUDID, offerPhysUDID, offerPhysID} {
				if strings.Contains(c.stdout+c.stderr, raw) {
					t.Fatalf("raw iOS id %s in output", raw)
				}
			}
			if d["rights"] != tc.wantRights || d["device_kind"] != tc.deviceKind || d["platform"] != tc.platform {
				t.Fatalf("terms = %v", d)
			}
			rec, ok := s.lease(t, tc.serial)
			if !ok || rec.Lend == nil || rec.Lend.Phase != store.LendPhaseOffered || rec.PID == nil || !pidAlive(*rec.PID) ||
				rec.LeaseID != d["lease_id"] || float64(rec.Fence) != d["fence"] {
				t.Fatalf("lease = %+v ok=%v", rec, ok)
			}
			// lend status shows the phase and never reprints the link.
			st := s.run(t, nil, "--json", "lend", "status")
			if st.code != 0 || !strings.Contains(st.stdout, `"phase":"offered"`) || strings.Contains(st.stdout, "#v=1") {
				t.Fatalf("lend status: %s", st.stdout)
			}
			for _, raw := range []string{offerSimUDID, offerPhysUDID} {
				if strings.Contains(st.stdout, raw) {
					t.Fatal("lend status prints a raw iOS UDID")
				}
			}
			assertNoClaimSecret(t, s.stateDir, claimURL, *rec.PID, st.stdout+st.stderr)
			stop := asSlice(t, d["stop_argv"])
			argv := make([]string, 0, len(stop))
			for _, a := range stop[1:] {
				argv = append(argv, a.(string))
			}
			sc := s.run(t, nil, append([]string{"--json"}, argv...)...)
			if sc.code != 0 {
				t.Fatalf("stop_argv: %s %s", sc.stdout, sc.stderr)
			}
			waitFor(t, time.Minute, func() bool { return !pidAlive(*rec.PID) })
			if _, ok := s.lease(t, tc.serial); ok {
				t.Fatal("stop left the lease")
			}
			if f, _ := store.ReadFence(s.stateDir, tc.serial); f != rec.Fence {
				t.Fatalf("fence = %d, want %d", f, rec.Fence)
			}
		})
	}
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLendOfferHoldsNoCallerDescriptor witnesses spec §9.2 and the C1 fd-3
// test: with the launcher's stdout, stderr, and an unrelated fd 3 on pipes,
// every pipe reaches EOF when the launcher exits while the worker lives, and
// a shell `$(...)` capture returns at once.
func TestLendOfferHoldsNoCallerDescriptor(t *testing.T) {
	s := newOfferSandbox(t)
	pipes := make([][2]*os.File, 3)
	for i := range pipes {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		pipes[i] = [2]*os.File{r, w}
	}
	cmd := exec.Command(s.deviceSlot, "--json", "lend", "offer", "--platform", "android", "--kind", "physical")
	cmd.Env = s.env(nil)
	cmd.Stdout, cmd.Stderr = pipes[0][1], pipes[1][1]
	cmd.ExtraFiles = []*os.File{pipes[2][1]} // fd 3 in the launcher
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, p := range pipes {
		_ = p[1].Close()
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("launcher: %v", err)
	}
	rec, ok := s.lease(t, "USB-OFFER-1")
	if !ok || rec.PID == nil || !pidAlive(*rec.PID) {
		t.Fatal("no live worker")
	}
	for i, p := range pipes {
		done := make(chan error, 1)
		go func() { _, err := io.ReadAll(p[0]); done <- err }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("pipe %d (fd %d) still open in the worker", i, i+1)
		}
		_ = p[0].Close()
	}
	if !pidAlive(*rec.PID) {
		t.Fatal("worker died with its launcher")
	}

	for _, shape := range []string{"shell", "python"} {
		s2 := newOfferSandbox(t)
		out := captureDetached(t, shape, s2.env(nil), s2.deviceSlot, "--json", "lend", "offer", "--platform", "android", "--kind", "physical")
		if out != "" && !strings.Contains(out, `"claim_url"`) {
			t.Fatalf("capture %s printed no claim_url: %s", shape, out)
		}
	}
}

// TestLendOfferStopExpiryAndStaleFence witnesses spec §9.4 for the offered
// phase: a stale --fence is fence_mismatch and touches nothing; an unclaimed
// offer releases at claim expiry with `offer_expired`, keeping the fence.
func TestLendOfferStopExpiryAndStaleFence(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 11 s")
	}
	s := newOfferSandbox(t)
	d := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--claim-ttl", "10s"))
	lease := d["lease_id"].(string)
	fence := uint64(d["fence"].(float64))
	stale := s.run(t, nil, "--json", "lend", "stop", "--lease", lease, "--fence", strconv.FormatUint(fence+1, 10))
	if stale.code == 0 || !strings.Contains(stale.stdout, `"fence_mismatch"`) {
		t.Fatalf("stale fence: %d %s", stale.code, stale.stdout)
	}
	if _, ok := s.lease(t, "USB-OFFER-1"); !ok {
		t.Fatal("a stale stop removed the lease")
	}
	// The worker releases the lease, then appends history.
	waitFor(t, 15*time.Second, func() bool { _, ok := s.lease(t, "USB-OFFER-1"); return !ok && len(historyOf(t, s)) > 0 })
	if hist := historyOf(t, s); hist[0].Cause != lend.CauseOfferExpired || hist[0].LeaseID != lease {
		t.Fatalf("history = %+v", hist)
	}
	if f, _ := store.ReadFence(s.stateDir, "USB-OFFER-1"); f != fence {
		t.Fatalf("fence = %d", f)
	}
	// The next offer takes a higher fence.
	d2 := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
	if uint64(d2["fence"].(float64)) <= fence {
		t.Fatalf("fence did not increase: %v", d2["fence"])
	}
}

// TestLendOfferCrashLeavesARecoveryRecord witnesses spec §9.12: after SIGKILL
// of an offered or an active worker, the next mutating slot operation removes
// the record, keeps the fence, and appends `lend_reaped` and a `worker_lost`
// history.
func TestLendOfferCrashLeavesARecoveryRecord(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, phase := range []string{store.LendPhaseOffered, store.LendPhaseActive} {
		t.Run(phase, func(t *testing.T) {
			s := newOfferSandbox(t)
			d := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
			if phase == store.LendPhaseActive {
				if _, err := claimOffer(t, ctx, d["claim_url"].(string), s.broker); err != nil {
					t.Fatalf("claim: %v", err)
				}
			}
			rec, _ := s.lease(t, "USB-OFFER-1")
			if rec.Lend == nil || rec.Lend.Phase != phase || rec.PID == nil {
				t.Fatalf("lease before the kill = %+v", rec)
			}
			_ = syscall.Kill(*rec.PID, syscall.SIGKILL)
			waitFor(t, 3*time.Second, func() bool { return !pidAlive(*rec.PID) })
			if c := s.run(t, nil, "--json", "release", "USB-OFFER-1", "--owner", "someone-else"); c.code != 0 {
				t.Fatalf("release: %s %s", c.stdout, c.stderr)
			}
			if _, ok := s.lease(t, "USB-OFFER-1"); ok {
				t.Fatal("the dead worker's lease survived a mutating slot operation")
			}
			if f, _ := store.ReadFence(s.stateDir, "USB-OFFER-1"); float64(f) != d["fence"] {
				t.Fatalf("fence = %d", f)
			}
			audit, _ := os.ReadFile(store.AuditLogPath(s.stateDir))
			if !strings.Contains(string(audit), `"event":"lend_reaped"`) {
				t.Fatal("no lend_reaped audit")
			}
			hist, _ := lend.ReadRecentHistory(s.stateDir, 5)
			if len(hist) == 0 || hist[0].Cause != lend.CauseWorkerLost || hist[0].LeaseID != d["lease_id"] {
				t.Fatalf("history = %+v", hist)
			}
		})
	}
}

// TestLendOfferPolicyRulings witnesses the spec §9.13 flag rulings, all
// refused before any device, broker, or worker.
func TestLendOfferPolicyRulings(t *testing.T) {
	s := newOfferSandbox(t)
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"--claim-ttl", "11m"}, 2},
		{[]string{"--claim-ttl", "5s"}, 2},
		{[]string{"--rights", "info"}, 2},
		{[]string{"--no-screen"}, 2},
		{[]string{"--rights", "interact", "--no-screen"}, 2},
		{[]string{"--rights", "full"}, 2},
		{[]string{"--ttl", "3h"}, 2},
	} {
		c := s.run(t, nil, append([]string{"--json", "lend", "offer", "--platform", "android", "--kind", "physical"}, tc.args...)...)
		if c.code != tc.want {
			t.Fatalf("%v: exit %d (%s)", tc.args, c.code, c.stdout)
		}
	}
	// An untrusted broker is refused with the setup next action, naming no
	// URL the caller passed.
	c := s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical", "--broker", "https://other.example.com/slot")
	if c.code == 0 || !strings.Contains(c.stdout, `"code":"guard_refused"`) ||
		!strings.Contains(c.stdout, `"next_action":"device-slot lend setup --broker <broker-url>"`) || strings.Contains(c.stdout, "other.example.com") {
		t.Fatalf("untrusted broker: %d %s", c.code, c.stdout)
	}
	if _, err := os.Stat(store.LeasesDir(s.stateDir)); err == nil {
		entries, _ := os.ReadDir(store.LeasesDir(s.stateDir))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				t.Fatalf("a refused offer reserved %s", e.Name())
			}
		}
	}
	// --dry-run previews without reserving, spawning, or minting a link, and
	// writes nothing under the state dir.
	before := treeSnapshot(t, s.stateDir)
	c = s.run(t, nil, "--json", "lend", "offer", "--platform", "ios", "--kind", "physical", "--rights", "info", "--no-screen", "--dry-run")
	d := offerData(t, c)
	if d["dry_run"] != true || d["claim_url"] != nil || strings.Contains(c.stdout, offerPhysUDID) || d["claim_ttl_sec"] != float64(300) {
		t.Fatalf("dry run = %s", c.stdout)
	}
	if _, ok := s.lease(t, offerPhysUDID); ok {
		t.Fatal("dry run reserved")
	}
	if after := treeSnapshot(t, s.stateDir); after != before {
		t.Fatalf("dry run wrote under the state dir:\nbefore %s\nafter  %s", before, after)
	}
	var raw map[string]any
	_ = json.Unmarshal([]byte(c.stdout), &raw)
}

// claimOffer claims a printed claim_url the way `borrow claim` does on the
// wire, retrying while a just-closed attempt still holds the route.
func claimOffer(t *testing.T, ctx context.Context, claimURL, broker string) (*lend.BootstrapResult, error) {
	t.Helper()
	o, err := lend.ParseClaimURL(claimURL)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := lend.DialClaim(ctx, o, []string{broker}, time.Now(), nil)
	if err != nil {
		return nil, err
	}
	cr, _, err := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	res, err := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, ws), o, cr, lend.ClaimBootstrapOptions{})
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	t.Cleanup(func() { _ = ws.CloseNow(); res.Signaling.Close() })
	return res, nil
}

// TestLendOfferFaultsAcrossPhases witnesses spec §6.3's faults on the real
// binary: a second claimant after the first sealed the offer is refused; a
// SIGKILL of an `active` worker leaves a recovery record at the next
// mutating operation; a SIGTERM of an `offered` worker ends it as an owner
// stop with history; a stop naming the previous generation never touches the
// next one.
func TestLendOfferFaultsAcrossPhases(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newOfferSandbox(t)

	d := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
	claimURL := d["claim_url"].(string)
	res, err := claimOffer(t, ctx, claimURL, s.broker)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if res.Grant.Ticket.LeaseID != d["lease_id"] {
		t.Fatalf("ticket lease %s", res.Grant.Ticket.LeaseID)
	}
	if _, err := claimOffer(t, ctx, claimURL, s.broker); err == nil {
		t.Fatal("a second claimant claimed a sealed offer")
	}
	rec, _ := s.lease(t, "USB-OFFER-1")
	if rec.Lend == nil || rec.Lend.Phase != store.LendPhaseActive {
		t.Fatalf("lease after claim = %+v", rec.Lend)
	}
	_ = syscall.Kill(*rec.PID, syscall.SIGKILL)
	waitFor(t, 3*time.Second, func() bool { return !pidAlive(*rec.PID) })
	if c := s.run(t, nil, "--json", "release", "USB-OFFER-1", "--owner", "someone-else"); c.code != 0 {
		t.Fatalf("release: %s", c.stdout)
	}
	if _, ok := s.lease(t, "USB-OFFER-1"); ok {
		t.Fatal("the dead active worker's lease survived")
	}
	hist, _ := lend.ReadRecentHistory(s.stateDir, 5)
	if len(hist) == 0 || hist[0].Cause != lend.CauseWorkerLost || hist[0].LeaseID != rec.LeaseID || hist[0].CallerFP == "" {
		t.Fatalf("history after active crash = %+v", hist)
	}

	// SIGTERM in `offered`.
	d2 := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
	rec2, _ := s.lease(t, "USB-OFFER-1")
	if rec2.Fence <= rec.Fence {
		t.Fatalf("fence %d after %d", rec2.Fence, rec.Fence)
	}
	_ = syscall.Kill(*rec2.PID, syscall.SIGTERM)
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(*rec2.PID) })
	if _, ok := s.lease(t, "USB-OFFER-1"); ok {
		t.Fatal("SIGTERM left the offered lease")
	}
	waitFor(t, 3*time.Second, func() bool { h := historyOf(t, s); return len(h) > 0 && h[0].LeaseID == d2["lease_id"] })
	hist = historyOf(t, s)
	if hist[0].Cause != lend.CauseOwnerRevoked {
		t.Fatalf("history after SIGTERM = %+v", hist)
	}

	// A stop for generation 2 never touches generation 3.
	d3 := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
	c := s.run(t, nil, "--json", "lend", "stop", "--lease", d2["lease_id"].(string), "--fence", strconv.FormatUint(rec2.Fence, 10))
	if c.code == 0 || !strings.Contains(c.stdout, `"fence_mismatch"`) {
		t.Fatalf("stale stop: %d %s", c.code, c.stdout)
	}
	rec3, ok := s.lease(t, "USB-OFFER-1")
	if !ok || rec3.LeaseID != d3["lease_id"] || !pidAlive(*rec3.PID) {
		t.Fatal("a stale stop touched the next generation")
	}
}

// treeSnapshot lists every path, mode, size, and mtime under dir.
func treeSnapshot(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		fmt.Fprintf(&b, "%s %v %d %d;", strings.TrimPrefix(p, dir), info.Mode(), info.Size(), info.ModTime().UnixNano())
		return nil
	})
	return b.String()
}

// TestLendOfferStopAndTerminateWhileActive witnesses spec §9.4 for the
// active phase (stop right after the claim, before the Caller negotiated a
// path, so also during Accept) and SIGTERM of an active worker: each ends
// the lease, keeps the fence, and writes history.
func TestLendOfferStopAndTerminateWhileActive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := newOfferSandbox(t)
	for _, how := range []string{"stop_argv", "SIGTERM"} {
		d := offerData(t, s.run(t, nil, "--json", "lend", "offer", "--platform", "android", "--kind", "physical"))
		if _, err := claimOffer(t, ctx, d["claim_url"].(string), s.broker); err != nil {
			t.Fatalf("%s: claim: %v", how, err)
		}
		rec, _ := s.lease(t, "USB-OFFER-1")
		if rec.Lend == nil || rec.Lend.Phase != store.LendPhaseActive {
			t.Fatalf("%s: lease = %+v", how, rec.Lend)
		}
		if how == "stop_argv" {
			var argv []string
			for _, a := range asSlice(t, d["stop_argv"])[1:] {
				argv = append(argv, a.(string))
			}
			if c := s.run(t, nil, append([]string{"--json"}, argv...)...); c.code != 0 {
				t.Fatalf("stop_argv while active: %s %s", c.stdout, c.stderr)
			}
		} else {
			_ = syscall.Kill(*rec.PID, syscall.SIGTERM)
		}
		waitFor(t, 5*time.Second, func() bool { return !pidAlive(*rec.PID) })
		if _, ok := s.lease(t, "USB-OFFER-1"); ok {
			t.Fatalf("%s left the active lease", how)
		}
		if f, _ := store.ReadFence(s.stateDir, "USB-OFFER-1"); f != rec.Fence {
			t.Fatalf("%s: fence = %d, want %d", how, f, rec.Fence)
		}
		waitFor(t, 3*time.Second, func() bool { h := historyOf(t, s); return len(h) > 0 && h[0].LeaseID == rec.LeaseID })
		hist := historyOf(t, s)
		if hist[0].CallerFP == "" {
			t.Fatalf("%s: history = %+v", how, hist)
		}
		st := s.run(t, nil, "--json", "lend", "status")
		assertNoClaimSecret(t, s.stateDir, d["claim_url"].(string), 0, st.stdout+st.stderr)
	}
}

// TestLendOfferFailedStdoutLeavesNothing: when the launcher cannot write its
// envelope (stdout closed), it exits non-zero and the worker rolls the
// reservation back and exits, so a link nobody saw never stays claimable.
func TestLendOfferFailedStdoutLeavesNothing(t *testing.T) {
	s := newOfferSandbox(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close() // writes to w now fail with EPIPE
	cmd := exec.Command(s.deviceSlot, "--json", "lend", "offer", "--platform", "android", "--kind", "physical")
	cmd.Env = s.env(nil)
	cmd.Stdout = w
	var errb bytes.Buffer
	cmd.Stderr = &errb
	runErr := cmd.Run()
	_ = w.Close()
	if runErr == nil {
		t.Fatal("the launcher reported success with a closed stdout")
	}
	waitFor(t, 5*time.Second, func() bool { _, ok := s.lease(t, "USB-OFFER-1"); return !ok })
	waitFor(t, 3*time.Second, func() bool { return len(historyOf(t, s)) > 0 })
	hist := historyOf(t, s)
	if hist[0].Cause != lend.CauseOfferUnserved || hist[0].Detail != "not_published" {
		t.Fatalf("history = %+v", hist)
	}
	waitFor(t, 5*time.Second, func() bool { return len(liveDetachedWorkers(t, s.deviceSlot)) == 0 })
}

// liveDetachedWorkers lists the PIDs of detached workers running this test
// binary's device-slot build. The build dir is unique to this test process
// and the package's tests run one at a time, so a test that already stopped
// its own workers sees only what it leaked.
func liveDetachedWorkers(t *testing.T, deviceSlot string) []string {
	t.Helper()
	exe, err := filepath.EvalSymlinks(deviceSlot)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("pgrep", "-f", exe+" "+detachWorkerArg).Output()
	return strings.Fields(string(out))
}

func historyOf(t *testing.T, s *offerSandbox) []lend.HistoryEntry {
	t.Helper()
	h, err := lend.ReadRecentHistory(s.stateDir, 5)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// detachCapturePy is subprocess.run(capture_output=True): it returns only
// when both of the child's pipes reach EOF, so a detached worker that kept an
// inherited stdout or stderr would hold it open.
const detachCapturePy = `import subprocess, sys, time
t = time.monotonic()
r = subprocess.run(sys.argv[1:], capture_output=True, timeout=10)
sys.stdout.buffer.write(r.stdout)
sys.stderr.write("elapsed_ms=%d\n" % ((time.monotonic() - t) * 1000))
sys.exit(r.returncode)
`

// captureDetached runs argv the way an agent captures a command, shape
// "python" (subprocess.run(capture_output=True)) or "shell" ($(...)), and
// fails unless it exits 0 within 2 s. It logs the time for the acceptance
// evidence and returns stdout. A host without python3 skips that shape.
func captureDetached(t *testing.T, shape string, env []string, argv ...string) string {
	t.Helper()
	var cmd *exec.Cmd
	switch shape {
	case "python":
		py, err := exec.LookPath("python3")
		if err != nil {
			t.Logf("capture %s: python3 not on PATH, shape skipped", argv[1:])
			return ""
		}
		cmd = exec.Command(py, append([]string{"-I", "-c", detachCapturePy}, argv...)...)
	case "shell":
		cmd = exec.Command("/bin/sh", append([]string{"-c", `out=$("$@") && printf '%s' "$out"`, "sh"}, argv...)...)
	default:
		t.Fatalf("unknown capture shape %q", shape)
	}
	cmd.Env = env
	start := time.Now()
	out, err := cmd.Output()
	took := time.Since(start)
	if err != nil {
		t.Fatalf("capture %s %s = %v after %s: %s", shape, argv[1:], err, took, out)
	}
	if took > 2*time.Second {
		timed(t, "capture %s %s took %s, want at most 2 s", shape, argv[1:], took)
	}
	t.Logf("capture %s %s: %s", shape, strings.Join(argv[1:], " "), took.Round(time.Millisecond))
	return string(out)
}

// claimSecrets returns the bearer parts of a claim link: the link itself, its
// fragment, and the fragment's r (route id) and i (seed) values. h is the
// offer's public key and the other fields are the frozen terms.
func claimSecrets(t *testing.T, claimURL string) []string {
	t.Helper()
	_, frag, ok := strings.Cut(claimURL, "#")
	if !ok {
		t.Fatalf("claim_url has no fragment: %q", claimURL)
	}
	out := []string{claimURL, frag}
	for _, kv := range strings.Split(frag, "&") {
		if k, v, _ := strings.Cut(kv, "="); (k == "r" || k == "i") && len(v) >= 16 {
			out = append(out, v)
		}
	}
	if len(out) != 4 {
		t.Fatalf("claim_url lacks r or i: %q", claimURL)
	}
	return out
}

// claimSecretFindings lists every place a claim secret shows up: a regular
// file under stateDir, the worker's argv (pid > 0), or the given output.
func claimSecretFindings(t *testing.T, stateDir, claimURL string, pid int, output string) []string {
	t.Helper()
	secrets := claimSecrets(t, claimURL)
	var found []string
	hit := func(where string, b []byte) {
		for _, sec := range secrets {
			if bytes.Contains(b, []byte(sec)) {
				found = append(found, where+"="+sec)
				return
			}
		}
	}
	_ = filepath.WalkDir(stateDir, func(path string, de os.DirEntry, err error) error {
		if err == nil && de.Type().IsRegular() {
			if b, rerr := os.ReadFile(path); rerr == nil {
				hit(path, b)
			}
		}
		return nil
	})
	if pid > 0 {
		argv, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
		if err != nil || len(bytes.TrimSpace(argv)) == 0 {
			t.Fatalf("ps of worker %d: %v", pid, err)
		}
		hit("worker argv", argv)
	}
	hit("output", []byte(output))
	return found
}

// assertNoClaimSecret is the spec §9.6 leak canary for the offer side: no
// part of the claim link reaches the state dir (leases, fences, audit.jsonl,
// history.jsonl, lend config), the worker's argv, or the status output. The
// worker's env is the launcher's, copied before the link exists.
func assertNoClaimSecret(t *testing.T, stateDir, claimURL string, pid int, output string) {
	t.Helper()
	// Positive control: the same scan finds a planted seed.
	plant := t.TempDir()
	if err := os.WriteFile(filepath.Join(plant, "x.json"), []byte(claimSecrets(t, claimURL)[3]), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(claimSecretFindings(t, plant, claimURL, 0, "")) != 1 {
		t.Fatal("the leak canary cannot see a planted claim secret")
	}
	if f := claimSecretFindings(t, stateDir, claimURL, pid, output); len(f) != 0 {
		t.Fatalf("claim secret leaked into %v", f)
	}
}

// TestLendOfferDryRunAgreesWithLive: --dry-run applies the same readiness
// and capability checks as a live offer, so an iOS simulator with no
// WebDriverAgent under the default interact rights is refused by both with
// capability_unsupported and the `lend setup --ios` next action, and the
// dry run reserves nothing.
func TestLendOfferDryRunAgreesWithLive(t *testing.T) {
	s := newOfferSandbox(t)
	args := []string{"--json", "lend", "offer", "--platform", "ios", "--kind", "simulator"}
	for _, dry := range []bool{true, false} {
		a := args
		if dry {
			a = append(append([]string(nil), args...), "--dry-run")
		}
		c := s.run(t, nil, a...)
		if c.code == 0 || !strings.Contains(c.stdout, `"code":"capability_unsupported"`) ||
			!strings.Contains(c.stdout, `"next_action":"device-slot lend setup --ios"`) {
			t.Fatalf("dry-run=%v: exit %d %s", dry, c.code, c.stdout)
		}
		if strings.Contains(c.stdout, offerSimUDID) {
			t.Fatalf("dry-run=%v printed a raw UDID", dry)
		}
		if _, ok := s.lease(t, offerSimUDID); ok {
			t.Fatalf("dry-run=%v left a lease", dry)
		}
	}
	// The same device under info rights with no screen passes both checks.
	d := offerData(t, s.run(t, nil, append(args, "--rights", "info", "--no-screen", "--dry-run")...))
	if d["dry_run"] != true || d["platform"] != "ios" {
		t.Fatalf("info dry run = %v", d)
	}
}
