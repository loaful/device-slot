package cli

// v0.9.0 §13 matrix rows L0, X1, X2, X3, and R1 on the hermetic harness.
//
// Short rows run under every `go test ./...`. Long runs (30 cold starts per
// row, >= 1000 R1 Stop runs) are opt-in:
//
//	DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=/tmp/hx.md \
//	  go test -race -count=1 -timeout 240m -run 'TestHarness' ./internal/cli
//
// DEVICE_SLOT_HARNESS_RUNS overrides the run count, and
// DEVICE_SLOT_HARNESS_WINDOW (e.g. 600s) the streaming window of one run.
//
// Recorded figures (TTFF, p95, gaps) are reported, never tuned; gating
// asserts are limited to what this Goal's BOUNDARIES name.

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"io"
	mrand "math/rand"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
)

func hxLong() bool { return os.Getenv("DEVICE_SLOT_HARNESS_LONG") == "1" }

func hxRuns(short, long int) int {
	if v, err := strconv.Atoi(os.Getenv("DEVICE_SLOT_HARNESS_RUNS")); err == nil && v > 0 {
		return v
	}
	if hxLong() {
		return long
	}
	return short
}

func hxRowScenario(row string, seed int64) hxScenario {
	base := hxScenario{
		Name:          row,
		Broker:        hxProfileRelay,
		Rights:        lend.RightsInteract,
		Transport:     lend.TransportAuto,
		Seed:          seed,
		FrameInterval: 33 * time.Millisecond,
		Window:        1500 * time.Millisecond,
		TapEvery:      150 * time.Millisecond,
	}
	switch row {
	case "L0":
		base.UDP, base.LAN = hxProfileLAN, true
	case "X1":
		base.UDP = hxProfileDirectP2P
	case "X2":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropAllUDP
	case "X4a": // spec §13 X4: ICE late at 0.71 s / 2 s / 5 s
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropUDPUntil(710*time.Millisecond)
		base.Window = 15 * time.Second
	case "X4b":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropUDPUntil(2*time.Second)
		base.Window = 15 * time.Second // the first trial on late ICE qualifies (S3)
	case "X4c":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropUDPUntil(5*time.Second)
		base.Window = 30 * time.Second // the first trial fails; the next runs 15 s later
	case "X3a":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropC2HAfterServerFlight
	case "X3b":
		base.UDP, base.Drop = hxProfileDirectP2P, hxDropAllAfterICE
	default:
		panic("unknown row " + row)
	}
	if hxLong() {
		base.Window = 10 * time.Second
	}
	if d, err := time.ParseDuration(os.Getenv("DEVICE_SLOT_HARNESS_WINDOW")); err == nil && d > 0 {
		base.Window = d // seeded long runs, e.g. 600s
		base.TapEvery = time.Second
	}
	return base
}

func hxRowLine(r hxResult) string {
	return fmt.Sprintf("| %s | %t | %s | %s | %s | %s | %s | %d | %d | %s | %s | %d | %s | %s | %s |",
		r.Scenario, r.Committed, orDash(r.Path), orDash(r.FallbackReason), hxMS(r.TTFF),
		hxMS(hxPercentile(r.TapLatency, 50)), hxMS(hxPercentile(r.TapLatency, 95)), len(r.TapLatency), r.TapsSent,
		hxMS(hxPercentile(r.FrameGaps, 95)), hxMS(hxMax(r.FrameGaps)), r.Freezes1s,
		strconv.FormatInt(r.DataUpgrade, 10), hxAttr(r, "quic_ms"), hxAttr(r, "lane_auth_ms"))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

const hxRowHeader = "| row | committed | path | fallback | ttff_ms | tap_p50_ms | tap_p95_ms | taps_seen | taps_sent | gap_p95_ms | gap_max_ms | freezes>1s | data_ch | owner_quic_ms | owner_lane_auth_ms |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"

// TestHarnessMatrixRows runs rows L0, X1, X2, X3 and records every figure.
func TestHarnessMatrixRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Rows L0/X1/X2/X3 ("+time.Now().UTC().Format(time.RFC3339)+")\n\n"+hxRowHeader)
	for _, row := range []string{"L0", "X1", "X2", "X3a", "X3b"} {
		t.Run(row, func(t *testing.T) {
			n := hxRuns(1, 30)
			var ttffs []time.Duration
			for i := 0; i < n; i++ {
				r := runHX(t, hxRowScenario(row, hxSeed(i)))
				hxReport(t, hxRowLine(r))
				if r.Committed {
					ttffs = append(ttffs, r.TTFF)
				}
				hxCheckRow(t, row, r)
			}
			if n > 1 {
				hxReport(t, fmt.Sprintf("| %s summary | %d/%d committed | | | ttff p50 %s / p95 %s / max %s | | | | | | | | | | |",
					row, len(ttffs), n, hxMS(hxPercentile(ttffs, 50)), hxMS(hxPercentile(ttffs, 95)), hxMS(hxMax(ttffs))))
			}
		})
	}
}

// hxL0TTFFMax is the L0 LAN TTFF gate (spec §13, Goal 01 BOUNDARIES: the
// L0 LAN TTFF gates in Goal 01; X2/X3 TTFF stay recorded only).
const hxL0TTFFMax = 1500 * time.Millisecond

// hxRelayTTFFMax is the X2/X3 relay TTFF gate (v0.9.0 Goal 02 BOUNDARIES,
// spec §13: relay epoch 1 within 4.5 s).
const hxRelayTTFFMax = 4500 * time.Millisecond

// hxCheckRow holds the structural asserts that already hold on v0.8.2
// (commit, path classification, fallback class, zero broker data channels on
// direct), that each row's impairment actually fired, and the L0 TTFF gate.
// Other latency bounds are recorded only.
func hxCheckRow(t *testing.T, row string, r hxResult) {
	t.Helper()
	for _, p := range hxRowProblems(row, r) {
		t.Error(p)
	}
}

func hxRowProblems(row string, r hxResult) []string {
	var out []string
	errf := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if !r.Committed {
		errf("%s: lease never became active (caller_err=%s)", row, orDash(r.CallerErr))
		return out
	}
	if r.Frames == 0 {
		errf("%s: no video frame reached screen.sock", row)
	}
	switch row {
	case "L0":
		if r.Path != "direct_lan" || r.DataUpgrade != 0 {
			errf("L0: path=%q data_channels=%d, want direct_lan with 0 broker data channels", r.Path, r.DataUpgrade)
		}
		if r.TTFF <= 0 || r.TTFF > hxL0TTFFMax {
			errf("L0: TTFF %s, want 0 < TTFF <= %s (consent click to first screen.sock video record)", hxMS(r.TTFF), hxMS(hxL0TTFFMax))
		}
	case "X1":
		if r.Path != "direct_p2p" || r.DataUpgrade != 0 {
			errf("X1: path=%q data_channels=%d, want direct_p2p with 0 broker data channels", r.Path, r.DataUpgrade)
		}
	case "X4a":
		if r.Path != "direct_p2p" && r.Path != "relay" {
			errf("X4a: path=%q, want the first Host-confirmed of direct_p2p or relay", r.Path)
		}
		if r.Path != "relay" && r.Crossings != 0 {
			errf("X4a: %d commits after a direct epoch 1 without an outage, want 0", r.Crossings)
		}
		if r.Path == "relay" && r.TTFF > hxRelayTTFFMax {
			errf("X4a: relay epoch 1 TTFF %s > %s", hxMS(r.TTFF), hxMS(hxRelayTTFFMax))
		}
		if p := hxLateICEGovernorProblem(r); r.Path == "relay" && p != "" {
			errf("X4a: %s", p)
		}
	case "X4b", "X4c":
		if r.Path != "relay" || r.FallbackReason != "relay_dial" {
			errf("%s: path=%q reason=%q, want relay committed first by the Happy Eyeballs relay_dial", row, r.Path, r.FallbackReason)
		}
		if p := hxLateICEGovernorProblem(r); p != "" {
			errf("%s: %s", row, p)
		}
		if r.TTFF > hxRelayTTFFMax {
			errf("%s: relay epoch 1 TTFF %s > %s", row, hxMS(r.TTFF), hxMS(hxRelayTTFFMax))
		}
	case "X2", "X3a", "X3b":
		if r.Path != "relay" {
			errf("%s: path=%q, want relay", row, r.Path)
		}
		// Reachability fallback only: never a security/pin classification.
		// relay_dial: the Happy Eyeballs relay was Host-confirmed first.
		switch r.FallbackReason {
		case "ice_timeout", "ice_failed", "quic_handshake_timeout", "lane_handshake_failed", "no_candidates", "direct_timeout", "relay_dial":
		default:
			errf("%s: fallback_reason=%q, want a pure reachability reason", row, r.FallbackReason)
		}
		// v0.9.0 Goal 02 gate (spec §13 X2/X3): relay epoch 1 with no
		// 5 s ICE wait.
		if r.TTFF <= 0 || r.TTFF > hxRelayTTFFMax {
			errf("%s: TTFF %s, want 0 < TTFF <= %s", row, hxMS(r.TTFF), hxMS(hxRelayTTFFMax))
		}
	}
	// The distinguishing impairment fired.
	switch row {
	case "L0", "X1":
		if r.HookDroppedC2H+r.HookDroppedH2C != 0 {
			errf("%s: %d datagrams dropped by a predicate on an unimpaired row", row, r.HookDroppedC2H+r.HookDroppedH2C)
		}
	case "X2":
		if r.HookDroppedC2H == 0 || r.HookDroppedH2C == 0 {
			errf("X2: UDP block never fired both ways (c2h=%d h2c=%d)", r.HookDroppedC2H, r.HookDroppedH2C)
		}
	case "X3a":
		// The server flight reached the Caller, and the Caller's answer died.
		if r.QUICDeliveredH2C == 0 || r.HookDroppedC2H == 0 || r.HookDroppedH2C != 0 {
			errf("X3a: server flight delivered=%d, c2h dropped=%d, h2c dropped=%d; want >0, >0, 0",
				r.QUICDeliveredH2C, r.HookDroppedC2H, r.HookDroppedH2C)
		}
	case "X3b":
		if r.QUICDeliveredH2C != 0 || r.HookDroppedC2H+r.HookDroppedH2C == 0 {
			errf("X3b: QUIC delivered h2c=%d dropped=%d; want 0 delivered after ICE and >0 dropped",
				r.QUICDeliveredH2C, r.HookDroppedC2H+r.HookDroppedH2C)
		}
	}
	return out
}

// The L0 and X2 TTFF gates fail a row whose first frame is late.
// TestHarnessLateICERows runs spec §13 X4: ICE that only becomes reachable
// at 0.71/2/5 s. Epoch 1 is the first Host-confirmed carrier (a direct pair
// at 0.71 s may beat the relay still dialing; at 2 s and 5 s the Happy
// Eyeballs relay commits first), the lease commits once (the S3 upgrade
// adds at most one more), and the relay epoch 1 stays inside 4.5 s.
// hxLateICEGovernorProblem checks the governor on a relay epoch 1 with a
// late direct path (codex S3-9): an upgrade trial runs, and at most one
// upgrade onto the direct path commits. Whether a trial qualifies inside its
// 10 s bound depends on the machine's load, so a trial that ends unqualified
// is a valid outcome (no flap), counted in the row.
func hxLateICEGovernorProblem(r hxResult) string {
	trial := false
	for _, a := range r.Gov {
		if a.Kind == session.ActStartCandidate && a.Switch == session.SwitchUpgrade {
			trial = true
		}
	}
	if !trial {
		return fmt.Sprintf("no upgrade trial toward the late direct path (governor %+v)", r.Gov)
	}
	if n := r.pathCount("switched"); n > 1 || r.Crossings != n {
		return fmt.Sprintf("%d governed switches, %d crossings, want at most one upgrade and nothing else", n, r.Crossings)
	}
	for _, e := range r.PathEvents {
		if e.Ev.Action == "switched" && (e.Ev.Switch != "upgrade" || !strings.HasPrefix(e.Ev.Path, "direct_")) {
			return fmt.Sprintf("switch %+v, want an upgrade onto a direct path", e.Ev)
		}
		if e.Ev.Action == "refused" {
			return fmt.Sprintf("refusal %+v, want none", e.Ev)
		}
	}
	return ""
}

func TestHarnessLateICERows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Rows X4 ("+time.Now().UTC().Format(time.RFC3339)+")\n\n"+hxRowHeader)
	for _, row := range []string{"X4a", "X4b", "X4c"} {
		t.Run(row, func(t *testing.T) {
			for i := 0; i < hxRuns(1, 10); i++ {
				r := runHX(t, hxRowScenario(row, hxSeed(i)))
				hxReport(t, hxRowLine(r)+fmt.Sprintf(" commits %d | upgrades %d |", 1+r.Crossings, r.pathCount("switched")))
				for _, p := range hxRowProblems(row, r) {
					t.Error(p)
				}
			}
		})
	}
}

func TestHarnessL0TTFFGateFailsALateFirstFrame(t *testing.T) {
	ok := hxResult{Committed: true, Frames: 1, Path: "direct_lan", TTFF: 400 * time.Millisecond}
	if p := hxRowProblems("L0", ok); len(p) != 0 {
		t.Fatalf("on-time L0 row flagged: %v", p)
	}
	late := ok
	late.TTFF = hxL0TTFFMax + time.Millisecond
	if p := hxRowProblems("L0", late); len(p) != 1 || !strings.Contains(p[0], "TTFF") {
		t.Fatalf("late L0 row problems = %v, want one TTFF problem", p)
	}
	// v0.9.0 Goal 02 gates X2/X3 TTFF at 4.5 s (Goal 01 recorded it only).
	x2 := hxResult{Committed: true, Frames: 1, Path: "relay", FallbackReason: "relay_dial", TTFF: 1600 * time.Millisecond, HookDroppedC2H: 1, HookDroppedH2C: 1}
	if p := hxRowProblems("X2", x2); len(p) != 0 {
		t.Fatalf("on-time X2 row flagged: %v", p)
	}
	x2.TTFF = 9 * time.Second
	if p := hxRowProblems("X2", x2); len(p) != 1 || !strings.Contains(p[0], "TTFF") {
		t.Fatalf("late X2 row problems = %v, want one TTFF problem", p)
	}
}

// TestHarnessX3PinFailureNeverFallsBack is the X3 rule that a pin failure
// is never misclassified as reachability: a Caller presenting the wrong
// Ed25519 client key on the direct QUIC path makes the Caller abort with
// approval_binding_failed, the lease never becomes active, the Owner records
// no reachability fallback, and the broker sees zero relay data channels.
// (v0.8.2's Owner CloseReport has no pin-failure cause: it records
// path_negotiation_lost in phase direct_attempt.)
func TestHarnessX3PinFailureNeverFallsBack(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	_, rogue, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	someHost, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rogueCfg, err := lend.DirectClientTLSConfig(rogue, someHost, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	sc := hxRowScenario("L0", hxSeed(0))
	sc.Name = "X3pin"
	sc.CallerTLS = func(base *tls.Config) *tls.Config {
		c := base.Clone()
		c.Certificates = rogueCfg.Certificates // wrong Csk, real Hsk pin
		return c
	}
	r := runHX(t, sc)
	hxReport(t, fmt.Sprintf("\nX3pin: committed=%t caller_err=%s owner_err=%s owner_cause=%s fallback=%s data_ch=%d",
		r.Committed, orDash(r.CallerErr), orDash(r.OwnerErr), orDash(r.OwnerCause), orDash(r.FallbackReason), r.DataUpgrade))
	if r.Committed {
		t.Fatalf("X3pin: lease became active on path %q with a wrong Caller pin", r.Path)
	}
	if r.CallerErr != string(envelope.CodeApprovalBindingFailed) {
		t.Errorf("X3pin: caller error = %q, want approval_binding_failed", r.CallerErr)
	}
	if r.FallbackReason != "" {
		t.Errorf("X3pin: owner history fallback_reason = %q, want none (a pin failure is not reachability)", r.FallbackReason)
	}
	if r.DataUpgrade != 0 {
		t.Errorf("X3pin: %d relay data channels after a pin failure, want 0", r.DataUpgrade)
	}
}

// hxR1AccessBound is the Owner Stop click-to-access SLO (spec §10.5).
const hxR1AccessBound = 500 * time.Millisecond

// hxR1Witness prefixes every post-barrier violation line, so a mutation run
// is killed only by this witness, not by an unrelated failure.
const hxR1Witness = "R1-WITNESS"

// Every R1 run makes device screen cleanup and the Owner's lend_active
// event slow (review S2-1, S2-2): neither may sit on the access barrier.
const (
	hxR1SlowCleanup     = 750 * time.Millisecond
	hxR1SlowActiveEvent = time.Second
)

// TestHarnessR1OwnerStop drives Owner Stop through the per-lease control
// socket, anchored in each run to a boundary observed in that run: the
// Caller's QUIC handshake (lane handshakes still pending), the Host's
// receipt of Commit (held briefly, so the Stop lands while Commit is in
// flight), or an active lease. Each entry runs at 0% and 100% loss. While
// the Caller keeps pushing for hxObserveAfterBarrier past the Stop
// acknowledgement (persistent stream, independent admission loop, taps),
// the Host's device sinks count Caller admissions, writes, and payload
// reads after it, and the Caller counts deliveries emitted after it plus
// any held pre-Stop line (the controlled witness).
func TestHarnessR1OwnerStop(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	n := hxRuns(10, 1000)
	hxReport(t, fmt.Sprintf("\n### Row R1 (%s)\n\n"+
		"| run | entry | hit | loss | outcome | stop_after_click_ms | click_to_access_ms | pre | post | held_chunks | late_stale | err |\n|---|---|---|---|---|---|---|---|---|---|---|---|",
		time.Now().UTC().Format(time.RFC3339)))
	rng := mrand.New(mrand.NewSource(42))
	type pair struct{ entry, loss string }
	runs, hits := map[pair]int{}, map[pair]int{}
	access := map[string][]time.Duration{}
	post := 0
	for i := 0; i < n; i++ {
		sc := hxRowScenario("L0", hxSeed(i))
		sc.Name = "R1"
		sc.Rights = lend.RightsDebug
		sc.Workload = true
		sc.TapEvery = 20 * time.Millisecond
		sc.Window = 2 * time.Second
		// Entries cycle over the direct boundaries, an active Stop on a
		// forced-relay lease (review S2-4: the barrier on RelayCarrier), and
		// a Stop while the Host's screen is still starting (review S2-1).
		entry := [...]string{"handshake", "commit", "active", "relay-active", "screen_startup"}[i%5]
		plan := &hxStopPlan{Entry: entry, Blackhole: (i/5)%2 == 1,
			SlowCleanup: hxR1SlowCleanup, SlowActiveEvent: hxR1SlowActiveEvent}
		if entry == "relay-active" {
			plan.Entry = "active"
			sc.Transport = lend.TransportRelay
		}
		switch plan.Entry {
		case "handshake":
			plan.Offset = time.Duration(rng.Int63n(int64(2 * time.Millisecond)))
		case "commit":
			plan.Offset = time.Duration(rng.Int63n(int64(2 * time.Millisecond)))
			plan.CommitHold = time.Duration(15+rng.Intn(25)) * time.Millisecond
		case "active":
			plan.Offset = time.Duration(100+rng.Intn(300)) * time.Millisecond
		}
		sc.Stop = plan
		loss := "0%"
		if plan.Blackhole {
			loss = "100%"
		}
		t0 := time.Now()
		r := runHX(t, sc)
		k := pair{entry, loss}
		runs[k]++
		if r.StopHit == plan.Entry {
			hits[k]++
		}
		hxReport(t, fmt.Sprintf("| %d | %s | %s | %s | %s | %s | %s | %s | %s | %d | %d | %s |", i, entry, orDash(r.StopHit), loss,
			orDash(r.Outcome), hxMS(r.StopAfterClick), hxMS(r.StopClickToDone), r.PreBarrier, r.PostBarrier,
			r.HeldChunks, r.LateStale, orDash(r.StopErr+r.CallerErr)))
		t.Logf("R1 run %d took %s (caller_exit=%d owner_exit=%d cause=%s setup_err=%q)", i, time.Since(t0).Round(time.Millisecond),
			r.CallerExitCode, r.OwnerExitCode, orDash(r.OwnerCause), r.SetupErr)
		if !r.StopIssued {
			t.Errorf("run %d: Owner Stop was never issued (%s)", i, r.StopErr)
			continue
		}
		access[loss] = append(access[loss], r.StopClickToDone)
		post += r.PostBarrier.Total()
		hxCheckR1(t, i, plan.Entry, r)
	}
	// Coverage: every entry/loss pair hit its own boundary in at least half
	// of its runs, so a pass cannot come from Stops that all landed elsewhere.
	for k, c := range runs {
		if hits[k] == 0 || hits[k]*2 < c {
			t.Errorf("R1 coverage: entry %s at %s loss hit its boundary in %d/%d runs", k.entry, k.loss, hits[k], c)
		}
	}
	for _, loss := range []string{"0%", "100%"} {
		a := access[loss]
		hxReport(t, fmt.Sprintf("\nR1 summary %s loss: runs=%d click->access p50=%s p95=%s max=%s ms", loss, len(a),
			hxMS(hxPercentile(a, 50)), hxMS(hxPercentile(a, 95)), hxMS(hxMax(a))))
	}
	hxReport(t, fmt.Sprintf("R1 post-barrier events=%d; boundary hits %v of runs %v", post, hits, runs))
}

// hxCheckR1 holds R1's asserts: the Stop returns its acknowledgement without
// error; in an active run every positive control fired before it (the
// Caller reached each sink, independent admissions arrived, and the held
// witness captured pre-Stop payload), so a zero after it is meaningful; and
// nothing Caller-driven reaches a sink after it; and the Stop request is
// acknowledged within hxR1AccessBound at 0% and 100% loss (spec §10.5).
func hxCheckR1(t *testing.T, i int, entry string, r hxResult) {
	t.Helper()
	if r.StopErr != "" {
		t.Errorf("run %d: Owner Stop failed: %s", i, r.StopErr)
	}
	// The Owner Stop wins every R1 run (the Caller releases only after the
	// acknowledgement), so the Owner's history must attribute the end to it
	// (review S2-6).
	if r.Committed && r.OwnerCause != "owner_revoked" {
		t.Errorf("run %d entry=%s: owner history cause = %q, want owner_revoked", i, entry, r.OwnerCause)
	}
	if r.StopClickToDone > hxR1AccessBound {
		t.Errorf("run %d entry=%s: click to access revoked took %s, want <= %s", i, entry, r.StopClickToDone, hxR1AccessBound)
	}
	if entry == "active" {
		p := r.PreBarrier
		if r.Outcome != "active_revoked" || p.Admissions == 0 || p.Pings == 0 || p.Writes == 0 || p.Reads == 0 ||
			p.FramesDelivered == 0 || p.LinesDelivered == 0 || p.HostSends == 0 || r.HeldChunks == 0 {
			t.Errorf("run %d: positive control empty before the barrier: outcome=%s %s held_chunks=%d", i, r.Outcome, p, r.HeldChunks)
		}
	}
	if r.PostBarrier.Total() != 0 {
		t.Errorf("%s run=%d entry=%s: post-barrier events at the sinks: %s", hxR1Witness, i, entry, r.PostBarrier)
	}
}

// hxProfileBench is the transport benchmark network: low RTT, no bandwidth
// cap, no loss, so the figure measures the transport stack, not the profile.
var hxProfileBench = hxPathProfile{Name: "bench", RTT: 2 * time.Millisecond}

// hxBulk opens one ADB service through the Caller's ADB_SERVER_SOCKET.
func hxBulk(t *testing.T, sockEnv, serial, service string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", strings.TrimPrefix(sockEnv, "localfilesystem:"))
	if err != nil {
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(conn, "host:transport:"+serial); err != nil {
		t.Fatal(err)
	}
	if err := adbproto.SendRequest(conn, service); err != nil {
		t.Fatal(err)
	}
	return conn
}

// TestHarnessTransportBenchmark measures bulk ADB upload and download
// throughput end to end (Caller ADB socket -> transport -> Host bridge ->
// fake device) on direct and relay. Opt-in: DEVICE_SLOT_RUN_BENCH=1.
func TestHarnessTransportBenchmark(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_BENCH=1 to run the harness transport benchmark")
	}
	const size = 32 << 20
	hxReport(t, "\n### Transport benchmark ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| path | rep | upload_MiBps | download_MiBps |\n|---|---|---|---|")
	for _, mode := range []lend.TransportMode{lend.TransportDirect, lend.TransportRelay} {
		var ups, downs []float64
		for rep := 0; rep < 3; rep++ {
			sc := hxScenario{
				Name: "bench", UDP: hxProfileBench, Broker: hxProfileBench, LAN: true,
				Rights: lend.RightsDebug, Transport: mode, Seed: hxSeed(rep),
			}
			var up, down float64
			sc.Exec = func(t *testing.T, hold borrowHoldInfo) {
				buf := make([]byte, 256*1024)
				c := hxBulk(t, hold.ADBServerSocket, hold.Serial, hxSinkService+strconv.Itoa(size))
				t0 := time.Now()
				for sent := 0; sent < size; sent += len(buf) {
					if _, err := c.Write(buf); err != nil {
						t.Fatalf("upload: %v", err)
					}
				}
				ack := make([]byte, 3)
				if _, err := io.ReadFull(c, ack); err != nil || string(ack) != "ok\n" {
					t.Fatalf("upload ack %q: %v", ack, err)
				}
				up = float64(size) / (1 << 20) / time.Since(t0).Seconds()
				_ = c.Close()

				c = hxBulk(t, hold.ADBServerSocket, hold.Serial, hxSourceService+strconv.Itoa(size))
				t0 = time.Now()
				n, err := io.Copy(io.Discard, c)
				if err != nil || n != size {
					t.Fatalf("download %d/%d: %v", n, size, err)
				}
				down = float64(size) / (1 << 20) / time.Since(t0).Seconds()
				_ = c.Close()
			}
			r := runHX(t, sc)
			if !r.Committed {
				t.Fatalf("%s rep %d: did not commit (%s)", mode, rep, r.CallerErr)
			}
			hxReport(t, fmt.Sprintf("| %s | %d | %.1f | %.1f |", r.Path, rep, up, down))
			ups, downs = append(ups, up), append(downs, down)
		}
		sort.Float64s(ups)
		sort.Float64s(downs)
		hxReport(t, fmt.Sprintf("| %s median | | %.1f | %.1f |", mode, ups[1], downs[1]))
	}
}
