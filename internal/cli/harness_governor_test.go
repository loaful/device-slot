package cli

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Governor rows (v0.9.0 spec §9, §13 D1-D3, U1) on the hermetic harness:
// auto mode on direct_lan (or relay first for U1), impairing the UDP
// fabric without an outage. Without the two-encoder spike the cross-tier
// capture gate is closed: a voluntary direct -> relay degrade or relay ->
// direct upgrade is refused and counted while the current path keeps
// serving, and a measured media stall still crosses. The "open" rows open
// the gate by test injection to exercise the commit path.

const hxImpairOnset = 3 * time.Second

// hxGovernorScenario returns the row's scenario and, for U1 rows, where
// the UDP opening time (hxNow) is stored.
func hxGovernorScenario(row string, seed int64) (hxScenario, *atomic.Int64) {
	opened := new(atomic.Int64)
	sc := hxScenario{
		Name:          row,
		Broker:        hxPathProfile{RTT: 40 * time.Millisecond},
		UDP:           hxProfileLAN,
		LAN:           true,
		Rights:        lend.RightsDebug,
		Seed:          seed,
		FrameInterval: 33 * time.Millisecond,
	}
	impair := func(d time.Duration) *hxImpairPlan { return &hxImpairPlan{After: hxImpairOnset, For: d} }
	switch row {
	case "D1loss10": // below the 15% threshold: no candidate
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Drop = hxDropCounted(2, 20)
	case "D1loss15": // at the threshold: measured bins straddle 15% (recorded)
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Drop = hxDropCounted(3, 20)
	case "D1loss20": // above, but 1 s bins measure 13-21%: recorded, gate closed
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Drop = hxDropCounted(4, 20)
	case "D1loss25": // above, gate closed
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Drop = hxDropCounted(5, 20)
	case "D1loss25open": // above, gate opened: degrade commits
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Drop = hxDropCounted(5, 20)
		sc.SiblingCapture = true
	case "D1rtt250": // +250 ms RTT, gate closed
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Extra = 125 * time.Millisecond
	case "D1rtt250open": // +250 ms RTT, gate opened
		sc.Impair = impair(8 * time.Second)
		sc.Impair.Extra = 125 * time.Millisecond
		sc.SiblingCapture = true
	case "D2": // datagrams > 400 B dropped: video stalls, ctl healthy
		sc.Impair = impair(10 * time.Second)
		sc.Impair.Drop = hxDropLarger(400)
	case "D3": // spurious reordering on QUIC
		sc.Impair = impair(20 * time.Second)
		sc.Impair.Reorder = &hxReorder{P: 0.05, By: 30 * time.Millisecond}
	case "U1": // relay first, UDP opens at 20 s: one upgrade
		sc.Drop = hxDropUDPUntilMark(20*time.Second, opened)
	case "U1busy": // the same with an ADB stream open throughout: it goes on
		sc.Drop = hxDropUDPUntilMark(20*time.Second, opened)
		sc.OpenStream = true
	case "U1b2":
		// B2 at the governor (spec §12, §13 B2): U1 behind a shared
		// 1 Mbps bottleneck with 200 KiB IDRs. The IDR alone serializes
		// for ~1.6 s, so the qualified upgrade is deferred and counted, and
		// cuts once after the bounded wait.
		sc.Drop = hxDropUDPUntilMark(20*time.Second, opened)
		sc.Broker = hxPathProfile{Name: "relay_1mbps", RTT: 110 * time.Millisecond, Jit: 8 * time.Millisecond, Mbps: 1}
		sc.UDP = hxPathProfile{Name: "lan_1mbps", RTT: 8 * time.Millisecond, Jit: 1 * time.Millisecond, Mbps: 1}
		sc.IDRBytes, sc.GOPFrames = 200<<10, 80
	case "U1slow":
		// A real phone behind a far relay: the relay's round trip counts
		// as bad, and the capture sends one keyframe in all.
		sc.Drop = hxDropUDPUntilMark(20*time.Second, opened)
		sc.Broker = hxPathProfile{Name: "relay_far", RTT: 400 * time.Millisecond, Jit: 10 * time.Millisecond}
		sc.GOPFrames = 1 << 20
	default:
		panic("unknown row " + row)
	}
	if sc.Impair != nil {
		sc.Window = sc.Impair.After + sc.Impair.For + 6*time.Second
	} else {
		sc.Window = 45 * time.Second
	}
	return sc, opened
}

func (r hxResult) govFirst(kind session.ActionKind) (hxGovAction, bool) {
	for _, a := range r.Gov {
		if a.Kind == kind {
			return a, true
		}
	}
	return hxGovAction{}, false
}

func (r hxResult) govCount(kind session.ActionKind) int {
	n := 0
	for _, a := range r.Gov {
		if a.Kind == kind {
			n++
		}
	}
	return n
}

// freshAfter is the arrival of the first frame the device emitted after
// ns under a stream generation other than the one serving at ns (a
// crossing reattaches the screen under a new generation; codex S2-10).
func (r hxResult) freshAfter(ns int64) int64 {
	old := ""
	for i, a := range r.FrameArrNS {
		if a <= ns {
			old = r.FrameGen[i]
		}
	}
	for i, e := range r.FrameEmitNS {
		if e > ns && r.FrameGen[i] != old {
			return r.FrameArrNS[i]
		}
	}
	return 0
}

func hxSince(from, to int64) time.Duration {
	if from == 0 || to == 0 {
		return 0
	}
	return time.Duration(to - from)
}

func TestHarnessGovernorRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Governor rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| row | path | candidate after onset | decision after onset | decision | crossings | fresh frame after onset | predicted / measured cut gap | deferred | captures | owner cause | broker channels: peak pending (longest) / paired; 429/1013/1008 |\n|---|---|---|---|---|---|---|---|---|---|---|---|")
	rows := []string{"D1loss10", "D1loss15", "D1loss20", "D1loss25", "D1rtt250", "D1loss25open", "D1rtt250open", "D2", "D3", "U1", "U1busy", "U1b2", "U1slow"}
	for _, row := range rows {
		t.Run(row, func(t *testing.T) {
			n := hxRuns(1, 10)
			for i := 0; i < n; i++ {
				sc, opened := hxGovernorScenario(row, hxSeed(i))
				r := runHX(t, sc)
				start, _ := r.govFirst(session.ActStartCandidate)
				// The decision a user sees: the crossing at its CommitAck
				// on the published path, else the refusal (borrow_path).
				decision, decided := r.pathFirst("switched")
				if !decided {
					decision, decided = r.pathFirst("refused")
				}
				if !decided {
					decision, decided = r.pathFirst("deferred")
				}
				onset := r.ImpairNS
				if onset == 0 {
					onset = opened.Load() // U1 rows: the UDP opening
				}
				desc := "-"
				if decided {
					desc = decision.Ev.Action + " " + decision.Ev.Switch + " " + decision.Ev.Path
					if decision.Ev.Reason != "" {
						desc += " (" + decision.Ev.Reason + ")"
					}
				}
				fresh := time.Duration(0)
				if decided && decision.Ev.Action == "switched" {
					fresh = hxSince(onset, r.freshAfter(decision.AtNS))
				}
				pred, gap := r.cutGlitch()
				if os.Getenv("HX_DEBUG_CUT") != "" {
					t.Logf("DEBUG cut %s", r.cutTimeline())
				}
				hxReport(t, fmt.Sprintf("| %s | %s | %s | %s | %s | %d | %s | %s / %s | %d | %d | %s | %s |", row, r.Path,
					hxMS(hxSince(onset, start.At)), hxMS(hxSince(onset, decision.AtNS)), desc, r.Crossings,
					hxMS(fresh), hxMS(pred), hxMS(gap), r.pathCount("deferred"), r.Captures, r.OwnerCause, r.Channels))
				for _, p := range hxChannelProblems(row, r.Channels, 6, 6) {
					t.Error(p)
				}
				for _, p := range hxGovernorProblems(row, sc, r, onset, start, decision, decided) {
					t.Error(p)
				}
			}
		})
	}
}

func hxGovernorProblems(row string, sc hxScenario, r hxResult, onset int64, start hxGovAction, decision hxPathEvent, decided bool) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, row+": "+fmt.Sprintf(format, a...)) }
	if !r.Committed {
		add("never committed (caller err %q)", r.CallerErr)
		return p
	}
	if r.CallerExitCode != 0 || r.OwnerCause != lend.CauseCallerReleased {
		add("lease did not survive: caller exit %d, owner cause %q", r.CallerExitCode, r.OwnerCause)
	}
	commits := r.pathCount("switched")
	suppressed := r.pathCount("refused")
	// The counts a user reads on borrow_ended match the events.
	if g := r.EndedGovernor; commits+suppressed > 0 && (g == nil || sumCounts(g.Switched) != commits || sumCounts(g.Refused) != suppressed) {
		add("borrow_ended governor = %+v, want %d switched and %d refused", g, commits, suppressed)
	}
	// What the browser page sees across a governed crossing or refusal
	// (spec §11): screen.sock never ends before the release, and no ack
	// carries an error code (interrupted acks are not errors).
	if r.ScreenEndNS != 0 && (r.ReleaseNS == 0 || r.ScreenEndNS < r.ReleaseNS) {
		add("screen.sock ended %s after onset, before the release: %s", hxMS(hxSince(onset, r.ScreenEndNS)), r.ScreenEnd)
	}
	if r.ErrAcks != 0 {
		add("%d screen acks carried an error code", r.ErrAcks)
	}
	// A refusal leaves the current path serving: frames keep arriving.
	if decided && decision.Ev.Action == "refused" && commits == 0 && r.framesAfter(decision.AtNS) == 0 {
		add("no frame after the refusal: the incumbent stopped serving")
	}
	switch row {
	case "D1loss10", "D3":
		if r.govCount(session.ActStartCandidate) != 0 || commits != 0 || suppressed != 0 || r.Crossings != 0 {
			add("want no governor activity: %d candidates, %d commits, %d suppressed, %d crossings",
				r.govCount(session.ActStartCandidate), commits, suppressed, r.Crossings)
		}
	case "D1loss15", "D1loss20":
		// Near the threshold the measured loss straddles 15% bin to bin
		// (QUIC never declares an ack-only packet lost, and losses land in
		// the bin that detects them: 20% on the wire reads 0.13-0.21 per
		// second), so one low bin restarts the 4-bin run and the decision
		// time is recorded, not gated. Whatever the governor decides, the
		// gate keeps the path serving.
		if commits != 0 || r.Crossings != 0 || suppressed > 1 ||
			(suppressed == 1 && decision.Ev.Reason != string(session.SuppressCrossTier)) {
			add("near the threshold: %d commits, %d crossings, %d refused (%q), want no crossing and at most one cross-tier refusal",
				commits, r.Crossings, suppressed, decision.Ev.Reason)
		}
	case "D1loss25", "D1rtt250":
		// Refused once per episode, the current path keeps serving.
		if suppressed != 1 || decision.Ev.Reason != string(session.SuppressCrossTier) || commits != 0 || r.Crossings != 0 {
			add("want one cross-tier refusal and no crossing: %d refused (%q), %d switched, %d crossings",
				suppressed, decision.Ev.Reason, commits, r.Crossings)
		}
		if d := hxSince(onset, decision.AtNS); !decided || d > 5*time.Second {
			add("degrade decision %v after onset, want <= 5 s", d)
		}
		if r.Path != string(tunnel.PathDirectLAN) {
			add("epoch 1 on %q, want direct_lan", r.Path)
		}
	case "D1rtt250open":
		p = append(p, hxGlitchProblems(row, r)...)
		if commits != 1 || decision.Ev.Switch != string(session.SwitchDegrade) || decision.Ev.Path != string(tunnel.PathRelay) || r.Crossings != 1 {
			add("want one relay degrade: %d switched (%q to %q), %d crossings", commits, decision.Ev.Switch, decision.Ev.Path, r.Crossings)
		}
		if d := hxSince(onset, decision.AtNS); !decided || d > 5*time.Second {
			add("degrade crossing %v after onset, want <= 5 s", d)
		}
		if r.freshAfter(decision.AtNS) == 0 {
			add("no fresh frame after the degrade")
		}
	case "D1loss25open":
		// Spec §12: under 25% incumbent loss the predicted cut gap often
		// exceeds the budget, so the degrade may be deferred (counted, the
		// candidate kept warm) instead of crossing. The decision a user
		// sees is the first switch or deferral, within 5 s; a deferral
		// carries a prediction over the budget or an unknown term; a cut
		// that is admitted meets the glitch budget like any voluntary cut;
		// the row crosses at most once, onto relay. D1rtt250open is the
		// within-budget row whose degrade must cross within 5 s.
		first, firstOK := r.pathFirst("deferred")
		if sw, ok := r.pathFirst("switched"); ok && (!firstOK || sw.AtNS < first.AtNS) {
			first, firstOK = sw, true
		}
		if d := hxSince(onset, first.AtNS); !firstOK || d > 5*time.Second {
			add("degrade decision %v after onset, want <= 5 s", d)
		}
		for _, a := range r.Gov {
			if a.Kind == session.ActSuppressed && a.Reason == session.SuppressGlitchBudget && a.Glitch != 0 && a.Glitch <= session.GlitchBudget {
				add("deferred with a predicted glitch %s within the %s budget", hxMS(a.Glitch), hxMS(session.GlitchBudget))
			}
		}
		if commits > 1 || r.Crossings > 1 || commits != r.Crossings {
			add("want at most one relay degrade: %d switched, %d crossings", commits, r.Crossings)
		}
		if sw, ok := r.pathFirst("switched"); ok {
			p = append(p, hxGlitchProblems(row, r)...)
			if sw.Ev.Switch != string(session.SwitchDegrade) || sw.Ev.Path != string(tunnel.PathRelay) {
				add("switched %q to %q, want a degrade to relay", sw.Ev.Switch, sw.Ev.Path)
			}
			if r.freshAfter(sw.AtNS) == 0 {
				add("no fresh frame after the degrade")
			}
		} else if r.pathCount("deferred") == 0 {
			add("neither crossed nor deferred")
		}
	case "D2":
		if d := hxSince(onset, start.At); start.At == 0 || d > 1800*time.Millisecond {
			add("candidate started %v after onset, want by +1.8 s", d)
		}
		// A recovery: the prepared candidate crosses either by the stall
		// commit or as the replacement of the carrier the watchdog lost.
		if r.Crossings != 1 {
			add("crossings = %d, want exactly 1", r.Crossings)
		}
		if d := hxSince(onset, r.CrossNS); r.CrossNS == 0 || d > 4500*time.Millisecond {
			add("crossing %v after onset, want by +4.5 s", d)
		}
		if d := hxSince(onset, r.freshAfter(r.CrossNS)); r.freshAfter(r.CrossNS) == 0 || d > 5500*time.Millisecond {
			add("first fresh frame %v after onset, want by +5.5 s", d)
		}
		// Hard cross-tier recovery with the gate closed restarts the
		// capture under the target (relay) cap: a second scrcpy capture.
		if r.Captures != 2 {
			add("scrcpy captures = %d, want 2 (a restart under the relay cap)", r.Captures)
		}
	case "U1busy":
		at, ok := r.pathFirst("switched")
		if !ok || commits != 1 || r.Crossings != 1 {
			add("an open ADB stream held the lease on relay: %d crossings, %d commits", r.Crossings, commits)
		}
		if end := r.OpenStreamEndNS.Load(); ok && end != 0 && end < at.AtNS+int64(15*time.Second) {
			add("the open ADB stream ended %s after the crossing", hxMS(time.Duration(end-at.AtNS)))
		}
		if n := r.OpenStreamLines.Load(); n < 100 {
			add("the open ADB stream delivered %d lines", n)
		}
	case "U1b2", "U1slow":
		deferred := r.pathCount("deferred")
		if commits != 1 || r.Crossings != 1 || deferred != 1 {
			add("want the qualified upgrade deferred once, then made: %d deferred, %d switched, %d crossings", deferred, commits, r.Crossings)
		}
		if at, ok := r.pathFirst("switched"); ok && r.freshAfter(at.AtNS) == 0 {
			add("no fresh frame after the upgrade")
		} else if d := hxSince(onset, at.AtNS); ok && d > 30*time.Second {
			add("upgraded %v after UDP opened, want within two trials", d)
		}
		if g := r.EndedGovernor; g == nil || g.Deferred != deferred {
			add("borrow_ended governor = %+v, want %d deferred", g, deferred)
		}
		if first, ok := r.pathFirst("deferred"); ok && (first.Ev.Reason != string(session.SuppressGlitchBudget) || first.Ev.Switch != string(session.SwitchUpgrade)) {
			add("deferral %+v, want a glitch_budget upgrade", first.Ev)
		} else if ok && r.framesAfter(first.AtNS) == 0 {
			add("no frame after the deferral: the incumbent stopped serving")
		}
	case "U1":
		p = append(p, hxGlitchProblems(row, r)...)
		if r.Drained != 1 {
			add("%d replaced carriers drained, want the relay closed", r.Drained)
		}
		if commits != 1 || decision.Ev.Switch != string(session.SwitchUpgrade) || r.Crossings != 1 {
			add("want one upgrade: %d switched (%q), %d crossings", commits, decision.Ev.Switch, r.Crossings)
		}
		if decision.Ev.Path == string(tunnel.PathRelay) || decision.Ev.Path == "" {
			add("upgraded onto %q, want a direct path", decision.Ev.Path)
		}
		// First trial on late ICE, then every 15 s: qualification (3 bins)
		// within one trial period after the opening.
		if d := hxSince(onset, decision.AtNS); d <= 0 || d > 20*time.Second {
			add("upgrade crossing %v after UDP opened, want within 20 s", d)
		}
		if r.freshAfter(decision.AtNS) == 0 {
			add("no fresh frame after the upgrade")
		}
	}
	return p
}

// pathFirst is the Caller's first borrow_path event with action.
func (r hxResult) pathFirst(action string) (hxPathEvent, bool) {
	for _, e := range r.PathEvents {
		if e.Ev.Action == action {
			return e, true
		}
	}
	return hxPathEvent{}, false
}

func (r hxResult) pathCount(action string) int {
	n := 0
	for _, e := range r.PathEvents {
		if e.Ev.Action == action {
			n++
		}
	}
	return n
}

// hxGlitchSlack bounds how far the measured cut gap may exceed the
// governor's prediction: a larger miss makes the precondition decorative.
const hxGlitchSlack = 50 * time.Millisecond

// hxGlitchProblems gates a voluntary cut's picture gap (spec §12, §13 D1
// and U1): <= 250 ms where the budget allowed it, and within the
// prediction plus hxGlitchSlack.
func hxGlitchProblems(row string, r hxResult) []string {
	pred, gap := r.cutGlitch()
	switch {
	case pred == 0:
		return []string{row + ": no predicted glitch on the voluntary commit"}
	case gap > session.GlitchBudget:
		return []string{fmt.Sprintf("%s: voluntary cut gap %s > %s budget (predicted %s)", row, hxMS(gap), hxMS(session.GlitchBudget), hxMS(pred))}
	case gap > pred+hxGlitchSlack:
		return []string{fmt.Sprintf("%s: voluntary cut gap %s exceeds the prediction %s by more than %s", row, hxMS(gap), hxMS(pred), hxMS(hxGlitchSlack))}
	}
	return nil
}

// cutGlitch is the governor's predicted picture gap of the first voluntary
// commit and the measured one (spec §12): the longest gap between frame
// arrivals from the last frame before the commit through the first fresh
// frame after the crossing (zero, zero without such a commit).
func (r hxResult) cutGlitch() (predicted, measured time.Duration) {
	var commit hxGovAction
	for _, a := range r.Gov {
		if a.Kind == session.ActCommit && a.Switch.Voluntary() {
			commit = a
			break
		}
	}
	if commit.At == 0 || r.CrossNS == 0 {
		return 0, 0
	}
	fresh := r.freshAfter(r.CrossNS)
	if fresh == 0 {
		return commit.Glitch, time.Duration(1<<63 - 1)
	}
	prev := int64(0)
	for _, a := range r.FrameArrNS {
		if a <= commit.At {
			prev = a
			continue
		}
		if a > fresh {
			break
		}
		if prev != 0 {
			measured = max(measured, time.Duration(a-prev))
		}
		prev = a
	}
	return commit.Glitch, measured
}

// cutTimeline lays out the first voluntary cut relative to its commit
// action: the frame arrivals around it, the crossing and the fresh frame.
func (r hxResult) cutTimeline() string {
	var commit hxGovAction
	for _, a := range r.Gov {
		if a.Kind == session.ActCommit && a.Switch.Voluntary() {
			commit = a
			break
		}
	}
	if commit.At == 0 {
		return "no voluntary commit"
	}
	rel := func(ns int64) string { return hxMS(time.Duration(ns - commit.At)) }
	var arr []string
	for _, a := range r.FrameArrNS {
		if d := a - commit.At; d > -int64(300*time.Millisecond) && d < int64(500*time.Millisecond) {
			arr = append(arr, rel(a))
		}
	}
	return fmt.Sprintf("predicted %s cross %s fresh %s arrivals %v", hxMS(commit.Glitch), rel(r.CrossNS), rel(r.freshAfter(r.CrossNS)), arr)
}

// framesAfter counts the frames that arrived after ns.
func (r hxResult) framesAfter(ns int64) int {
	n := 0
	for _, a := range r.FrameArrNS {
		if a > ns {
			n++
		}
	}
	return n
}

func sumCounts(m map[string]int) int {
	n := 0
	for _, v := range m {
		n += v
	}
	return n
}

// hxSoakEnv opts into the 600 s soak rows P1a/P1b on the harness (the
// always-on simulations are TestGovernorP1aJitterNeverSwitches and
// TestGovernorP1bFlappingStaysInTheLedger in internal/session).
const hxSoakEnv = "DEVICE_SLOT_HARNESS_SOAK"

func hxCombineDrop(a, b hxDropFunc) hxDropFunc {
	return func(r *hxRouter, dir hxDir, p []byte) bool {
		return a != nil && a(r, dir, p) || b != nil && b(r, dir, p)
	}
}

// TestHarnessGovernorSoak runs P1a (sine jitter 38-95 ms RTT plus 2% loss,
// 0 switches) and P1b under both schedules (40 s clean / 8 s 20% loss, and
// 20% loss toggling every 5 s; <= 2 commits and the ledger never above 2
// per 600 s) for 600 s each, gate forced open so every decision is a real
// commit. The three rows take ~32 min: run with an explicit Go timeout,
//
//	DEVICE_SLOT_HARNESS_SOAK=1 go test ./internal/cli -run TestHarnessGovernorSoak -timeout 40m
func TestHarnessGovernorSoak(t *testing.T) {
	if os.Getenv(hxSoakEnv) == "" {
		t.Skip("set " + hxSoakEnv + "=1 for the 600 s soak rows")
	}
	soak := 600 * time.Second
	if n, err := strconv.Atoi(os.Getenv(hxSoakEnv)); err == nil && n > 1 {
		soak = time.Duration(n) * time.Second // a shorter diagnostic soak
	}
	rows := map[string]func(r *hxRouter, base hxDropFunc, d time.Duration){
		"P1a": func(r *hxRouter, base hxDropFunc, d time.Duration) {
			r.setDrop(hxCombineDrop(base, hxDropRandom(0.02, 7)))
			start := time.Now()
			for time.Since(start) < d {
				// Path RTT 38-95 ms over a 20 s sine: the fabric's own
				// ~10 ms RTT plus a one-way extra of 14-42.5 ms.
				ph := 2 * math.Pi * float64(time.Since(start)) / float64(20*time.Second)
				r.extra.Store(int64(time.Duration(28.25e6 + 14.25e6*math.Sin(ph))))
				time.Sleep(100 * time.Millisecond)
			}
		},
		"P1b": func(r *hxRouter, base hxDropFunc, d time.Duration) {
			start := time.Now()
			for time.Since(start) < d {
				r.setDrop(base)
				time.Sleep(40 * time.Second)
				r.setDrop(hxCombineDrop(base, hxDropCounted(4, 20)))
				time.Sleep(8 * time.Second)
			}
		},
		// The second P1b schedule: 0/30% loss toggling every 5 s (codex S3-9).
		"P1b5s": func(r *hxRouter, base hxDropFunc, d time.Duration) {
			start := time.Now()
			for time.Since(start) < d {
				r.setDrop(base)
				time.Sleep(5 * time.Second)
				r.setDrop(hxCombineDrop(base, hxDropCounted(6, 20)))
				time.Sleep(5 * time.Second)
			}
		},
	}
	for _, row := range []string{"P1a", "P1b", "P1b5s"} {
		t.Run(row, func(t *testing.T) {
			sc, _ := hxGovernorScenario("D3", 1)
			sc.Name = row
			sc.SiblingCapture = true
			sc.Impair = &hxImpairPlan{After: hxImpairOnset, For: soak, Schedule: rows[row]}
			sc.Window = hxImpairOnset + soak + 6*time.Second
			r := runHX(t, sc)
			commits := r.pathCount("switched")
			// The ledger holds voluntary degrades and upgrades only: stall
			// and severe switches are exempt (est9 §18 D2).
			var at []int64
			for _, e := range r.PathEvents {
				if e.Ev.Action == "switched" && (e.Ev.Switch == string(session.SwitchDegrade) || e.Ev.Switch == string(session.SwitchUpgrade)) {
					at = append(at, e.AtNS)
				}
			}
			maxLedger := 0
			for i := range at {
				n := 0
				for j := range at {
					if at[j] <= at[i] && at[i]-at[j] < int64(600*time.Second) {
						n++
					}
				}
				maxLedger = max(maxLedger, n)
			}
			for _, a := range r.Gov {
				t.Logf("%s gov +%s %v %v %v %v", row, hxMS(time.Duration(a.At-r.ImpairNS)), a.Kind, a.Switch, a.Path, a.Reason)
			}
			hxReport(t, fmt.Sprintf("| %s soak | %s | commits %d | ledger max %d | crossings %d | candidates %d | owner cause %s |",
				row, r.Path, commits, maxLedger, r.Crossings, r.govCount(session.ActStartCandidate), r.OwnerCause))
			if !r.Committed || r.OwnerCause != lend.CauseCallerReleased {
				t.Fatalf("%s: lease did not survive (caller err %q, owner cause %q)", row, r.CallerErr, r.OwnerCause)
			}
			if row == "P1a" && commits != 0 {
				t.Errorf("P1a: %d commits under sine jitter + 2%% loss, want 0", commits)
			}
			if row != "P1a" && (commits > 2 || maxLedger > 2) {
				t.Errorf("P1b: %d commits, ledger max %d, want <= 2", commits, maxLedger)
			}
			// Every epoch change is a governed switch: an outage recovery
			// during the soak is a miss, not a pass (codex S3-9).
			if r.Crossings != commits {
				t.Errorf("%s: %d crossings, %d governed switches: a crossing the governor did not make", row, r.Crossings, commits)
			}
		})
	}
}
