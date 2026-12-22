package cli

// v0.9.0 §13 failover rows on the hermetic harness: a mid-lease outage of
// every path while the screen streams. The lease, its local sockets and the
// screen.sock connection stay open; both sides detect the dead carrier on
// their own, recover onto a replacement carrier, and the screen goes live
// again under a new stream generation.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// Spec §1/§9 SLOs for these rows.
const (
	hxDetectMin     = 2900 * time.Millisecond // 3 missed 1 s challenges ...
	hxDetectMax     = 5 * time.Second         // ... inside the 3-5 s detection SLO
	hxRelayMTTRMax  = 4 * time.Second         // relay: live within 4 s after the outage
	hxDirectMTTRMax = 3 * time.Second         // direct/TURN: within 3 s
)

func hxFailoverScenario(row string, seed int64) hxScenario {
	sc := hxScenario{
		Name:          row,
		Broker:        hxPathProfile{RTT: 40 * time.Millisecond},
		Rights:        lend.RightsDebug, // screen plus ADB: the F rows check adb shell across the outage
		Seed:          seed,
		FrameInterval: 33 * time.Millisecond,
	}
	cut := func(d time.Duration) *hxCutPlan { return &hxCutPlan{After: 2 * time.Second, For: d} }
	switch row {
	// Spec §13 F1: a blackhole of every path for 0.5/2/5/15 s, then restore.
	case "F1relay0.5":
		sc.Transport, sc.Cut = lend.TransportRelay, cut(500*time.Millisecond)
	case "F1relay2":
		sc.Transport, sc.Cut = lend.TransportRelay, cut(2*time.Second)
	case "F1relay5":
		sc.Transport, sc.Cut = lend.TransportRelay, cut(5*time.Second)
	case "F1relay15":
		sc.Transport, sc.Cut = lend.TransportRelay, cut(15*time.Second)
	case "F1auto5": // auto mode on direct_lan; recovery races direct and relay
		sc.UDP, sc.LAN = hxProfileLAN, true
		sc.Cut = cut(5 * time.Second)
	// Spec §13 F3 partial blackholes on relay, each for 6 s.
	case "F3screen": // screen video only; ctl and data healthy
		sc.Transport, sc.Cut = lend.TransportRelay, cut(6*time.Second)
		sc.Cut.Hold = &hxHold{Prefixes: []string{"v"}}
	case "F3ctl": // the activation ctl lane only
		sc.Transport, sc.Cut = lend.TransportRelay, cut(6*time.Second)
		sc.Cut.Hold = &hxHold{Prefixes: []string{"c1"}}
	case "F3data": // the activation data lane only
		sc.Transport, sc.Cut = lend.TransportRelay, cut(6*time.Second)
		sc.Cut.Hold = &hxHold{Prefixes: []string{"d1"}}
	case "F3oneway": // every channel, broker -> Host only
		sc.Transport, sc.Cut = lend.TransportRelay, cut(6*time.Second)
		// Broker -> Host only: Caller -> Host is lost end to end while
		// Host -> Caller keeps flowing (codex S2-15).
		sc.Cut.Hold = &hxHold{Prefixes: []string{""}, ToPeerOnly: true, Role: "host"}
	case "F1direct5": // forced direct: recovery over ICE signaled on the ladder
		sc.Transport = lend.TransportDirect
		sc.UDP, sc.LAN = hxProfileLAN, true
		sc.Cut = cut(5 * time.Second)
	// Spec §13 F2: an outage inside the grace heals; one past it ends the
	// lease liveness_lost at the declaration plus the grace.
	case "F2relay31":
		sc.Transport, sc.Cut = lend.TransportRelay, cut(31*time.Second)
	case "F2relay36": // the end of the window, with a 30 s one
		sc.Grace = 30 * time.Second
		sc.Transport, sc.Cut = lend.TransportRelay, cut(36*time.Second)
	default:
		panic("unknown row " + row)
	}
	sc.Window = sc.Cut.After + sc.Cut.For + 8*time.Second
	return sc
}

// hxProbeTap is the tap id of the post-restore input probe: inside the
// 1080 px fake display, outside the 1..1000 ids of the tap workload.
const hxProbeTap = 1050

// hxBlipMax is the longest outage that may miss no challenge (spec §13
// F1: a 0.5-2 s drop must then change nothing).
const hxBlipMax = 2 * time.Second

func hxFailoverProblems(row string, r hxResult, cut hxCutPlan, mttrMax time.Duration) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, row+": "+fmt.Sprintf(format, a...)) }
	if !r.Committed {
		add("never committed (caller err %q)", r.CallerErr)
		return p
	}
	if r.CallerExitCode != 0 || r.OwnerCause != lend.CauseCallerReleased {
		add("lease did not survive the outage: caller exit %d, owner cause %q", r.CallerExitCode, r.OwnerCause)
	}
	if r.PostShellOK != 10 || r.PostShellTried != 10 {
		add("adb shell after the outage: %d/%d succeeded, want 10/10", r.PostShellOK, r.PostShellTried)
	}
	if cut.For <= hxBlipMax {
		// Undeclared: nothing changes.
		if r.CutDetectCaller != 0 || r.CutDetectHost != 0 {
			add("a %v blip was declared lost (caller %v, host %v)", cut.For, r.CutDetectCaller, r.CutDetectHost)
		}
		if r.Crossings != 0 || r.HelloGens != 1 {
			add("a %v blip changed the carrier (crossings %d, stream gens %d)", cut.For, r.Crossings, r.HelloGens)
		}
		if r.InflightEnded || r.InflightLinesAfterRestore == 0 {
			add("the ADB stream open across a %v blip did not survive (ended %t, lines after restore %d)",
				cut.For, r.InflightEnded, r.InflightLinesAfterRestore)
		}
		return p
	}
	if !r.InflightEnded {
		add("the ADB stream open across the outage never ended (want EOF, no replay)")
	} else if r.InflightLinesAfterRestore != 0 {
		add("the ADB stream open across the outage carried %d lines after the restore (replay)", r.InflightLinesAfterRestore)
	}
	for side, d := range map[string]time.Duration{"caller": r.CutDetectCaller, "host": r.CutDetectHost} {
		if d == 0 {
			add("%s never declared the carrier lost", side)
		} else if d < hxDetectMin || d > hxDetectMax {
			add("%s detection %v outside [%v, %v]", side, d, hxDetectMin, hxDetectMax)
		}
	}
	if r.Crossings < 1 {
		add("no replacement carrier was published")
	}
	if r.CutFrameMTTR == 0 {
		add("no fresh current-generation frame after the outage")
	} else if r.CutInputMTTR == 0 {
		add("no input executed after the outage")
	} else if r.CutMTTR > mttrMax {
		add("MTTR %v > %v (frame %v, input %v)", r.CutMTTR, mttrMax, r.CutFrameMTTR, r.CutInputMTTR)
	}
	if r.HelloGens < 2 {
		add("screen never reattached under a new stream generation (%d gens)", r.HelloGens)
	}
	return p
}

// hxGraceEndSlack bounds an F2 end around declaration + 30 s.
const hxGraceEndSlack = time.Second

// hxGraceExpiryProblems checks an outage past the grace window: both sides
// declared the loss, nothing was published, and each side ended
// liveness_lost at its declaration + 30 s.
func hxGraceExpiryProblems(row string, r hxResult) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, row+": "+fmt.Sprintf(format, a...)) }
	if !r.Committed {
		add("never committed (caller err %q)", r.CallerErr)
		return p
	}
	if r.Crossings != 0 {
		add("%d replacement carriers published during an outage past grace", r.Crossings)
	}
	for side, v := range map[string]struct {
		d     time.Duration
		cause string
	}{"caller": {r.EndAfterLossCaller, r.EndCauseCaller}, "host": {r.EndAfterLossHost, r.EndCauseHost}} {
		if v.d == 0 {
			add("%s did not end inside the outage", side)
			continue
		}
		if v.cause != "liveness_lost" {
			add("%s ended %q, want liveness_lost", side, v.cause)
		}
		if lo, hi := 30*time.Second-hxGraceEndSlack, 30*time.Second+hxGraceEndSlack; v.d < lo || v.d > hi {
			add("%s ended %v after its declaration, want 30 s ± %v", side, v.d, hxGraceEndSlack)
		}
	}
	// borrow --hold exits 0 for every end cause and reports it in
	// borrow_ended (Goal 01); the owner records the lease's end cause.
	if r.OwnerCause != "liveness_lost" {
		add("owner cause %q, want liveness_lost", r.OwnerCause)
	}
	return p
}

func TestHarnessGraceRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Grace rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| row | outage | detect caller | detect host | end caller | end host | crossings | MTTR | shells after | caller exit | owner cause |\n|---|---|---|---|---|---|---|---|---|---|---|")
	for _, row := range []string{"F2relay31", "F2relay36"} {
		t.Run(row, func(t *testing.T) {
			sc := hxFailoverScenario(row, hxSeed(0))
			r := runHX(t, sc)
			hxReport(t, fmt.Sprintf("| %s | %s | %s | %s | %s %s | %s %s | %d | %s | %d/%d | %d | %s |", row, hxMS(sc.Cut.For),
				hxMS(r.CutDetectCaller), hxMS(r.CutDetectHost), hxMS(r.EndAfterLossCaller), r.EndCauseCaller,
				hxMS(r.EndAfterLossHost), r.EndCauseHost, r.Crossings, hxMS(r.CutMTTR), r.PostShellOK, r.PostShellTried,
				r.CallerExitCode, r.OwnerCause))
			var probs []string
			if row == "F2relay31" {
				probs = hxFailoverProblems(row, r, *sc.Cut, hxRelayMTTRMax)
			} else {
				probs = hxGraceExpiryProblems(row, r)
			}
			for _, prob := range probs {
				t.Error(prob)
			}
		})
	}
}

func TestHarnessFailoverRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Failover rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| row | outage | recovered path | detect caller | detect host | MTTR (frame/input) | crossings | gens | in-flight stream | shells after | caller exit | owner cause | broker channels: peak pending (longest) / paired; 429/1013/1008 |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, row := range []string{"F1relay0.5", "F1relay2", "F1relay5", "F1relay15", "F1auto5", "F1direct5", "F3screen", "F3ctl", "F3data", "F3oneway"} {
		t.Run(row, func(t *testing.T) {
			// Serial: the Link event observer is process-wide.
			n := hxRuns(1, 10)
			for i := 0; i < n; i++ {
				sc := hxFailoverScenario(row, hxSeed(i))
				r := runHX(t, sc)
				inflight := "survived"
				if r.InflightEnded {
					inflight = "EOF +" + hxMS(r.InflightEndAfterCut)
				}
				hxReport(t, fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %d | %d | %s | %d/%d | %d | %s | %s |", row, hxMS(sc.Cut.For), r.RecoveredPath,
					hxMS(r.CutDetectCaller), hxMS(r.CutDetectHost), hxMS(r.CutMTTR)+" ("+hxMS(r.CutFrameMTTR)+"/"+hxMS(r.CutInputMTTR)+")", r.Crossings, r.HelloGens,
					inflight, r.PostShellOK, r.PostShellTried, r.CallerExitCode, r.OwnerCause, r.Channels))
				// Recovery channel peaks are reported, not gated: spec §14
				// bounds recovery at <= 3 pending sockets normally and <= 6
				// nested without fixing whether ctl, data and signaling
				// ladder lanes count separately; the matrix lists each
				// excess for est9 (docs/evidence/v090-03-slo-matrix.md).
				// Live within 3 s on a direct/TURN replacement, 4 s on relay.
				mttrMax := hxRelayMTTRMax
				if r.RecoveredPath != "" && r.RecoveredPath != "relay" {
					mttrMax = hxDirectMTTRMax
				}
				if row == "F3oneway" {
					// One end-to-end direction only (codex S2-15): nothing
					// reaches the Host, while Host -> Caller keeps flowing,
					// and both peers still declare the carrier lost.
					if r.CutToHost != 0 || r.CutToCaller == 0 {
						t.Errorf("%s: during the cut %d bytes reached the Host (want 0) and %d the Caller (want > 0)", row, r.CutToHost, r.CutToCaller)
					}
				}
				if sc.Transport == lend.TransportDirect && r.RecoveredPath != "" && r.RecoveredPath == "relay" {
					t.Errorf("%s: a forced-direct lease recovered onto the relay", row)
				}
				// Forced paths hold through recovery (GrantedPath, codex
				// S2-8): forced relay never touches UDP, and forced direct
				// opens only encrypted ICE signaling lanes (rs-) and the wake
				// lanes (rw-), which close right after their handshake.
				if sc.Transport == lend.TransportRelay && r.UDPSent != 0 {
					t.Errorf("%s: forced relay sent %d UDP datagrams", row, r.UDPSent)
				}
				if sc.Transport == lend.TransportDirect {
					for _, ch := range r.ChannelsAfterCut {
						if !strings.HasPrefix(ch, "rs-") && !strings.HasPrefix(ch, "rw-") {
							t.Errorf("%s: forced direct opened relay channel %q after the cut", row, ch)
						}
					}
					if len(r.ChannelsAfterCut) == 0 {
						t.Errorf("%s: forced direct recovery opened no signaling lane", row)
					}
				}
				for _, prob := range hxFailoverProblems(row, r, *sc.Cut, mttrMax) {
					t.Error(prob)
				}
			}
		})
	}
}
