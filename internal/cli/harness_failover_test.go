package cli

// v0.9.0 §13 failover rows on the hermetic harness: a mid-lease outage of
// every path while the screen streams. The lease, its local sockets and the
// screen.sock connection stay open; both sides detect the dead carrier on
// their own, recover onto a replacement carrier, and the screen goes live
// again under a new stream generation.

import (
	"fmt"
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
	case "F1direct5": // forced direct: recovery over ICE signaled on the ladder
		sc.Transport = lend.TransportDirect
		sc.UDP, sc.LAN = hxProfileLAN, true
		sc.Cut = cut(5 * time.Second)
	default:
		panic("unknown row " + row)
	}
	sc.Window = sc.Cut.After + sc.Cut.For + 8*time.Second
	return sc
}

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
	if r.CutMTTR == 0 {
		add("no video frame after the outage")
	} else if r.CutMTTR > mttrMax {
		add("MTTR %v > %v", r.CutMTTR, mttrMax)
	}
	if r.HelloGens < 2 {
		add("screen never reattached under a new stream generation (%d gens)", r.HelloGens)
	}
	return p
}

func TestHarnessFailoverRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Failover rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| row | outage | recovered path | detect caller | detect host | MTTR | crossings | gens | in-flight stream | shells after | caller exit | owner cause |\n|---|---|---|---|---|---|---|---|---|---|---|---|")
	for _, row := range []string{"F1relay0.5", "F1relay2", "F1relay5", "F1relay15", "F1auto5", "F1direct5"} {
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
				hxReport(t, fmt.Sprintf("| %s | %s | %s | %s | %s | %s | %d | %d | %s | %d/%d | %d | %s |", row, hxMS(sc.Cut.For), r.RecoveredPath,
					hxMS(r.CutDetectCaller), hxMS(r.CutDetectHost), hxMS(r.CutMTTR), r.Crossings, r.HelloGens,
					inflight, r.PostShellOK, r.PostShellTried, r.CallerExitCode, r.OwnerCause))
				// Live within 3 s on a direct/TURN replacement, 4 s on relay.
				mttrMax := hxRelayMTTRMax
				if r.RecoveredPath != "" && r.RecoveredPath != "relay" {
					mttrMax = hxDirectMTTRMax
				}
				if sc.Transport == lend.TransportDirect && r.RecoveredPath != "" && r.RecoveredPath == "relay" {
					t.Errorf("%s: a forced-direct lease recovered onto the relay", row)
				}
				for _, prob := range hxFailoverProblems(row, r, *sc.Cut, mttrMax) {
					t.Error(prob)
				}
			}
		})
	}
}
