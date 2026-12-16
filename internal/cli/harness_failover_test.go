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
		Rights:        lend.RightsInteract,
		Seed:          seed,
		FrameInterval: 33 * time.Millisecond,
	}
	switch row {
	case "F1relay": // relay -> relay after a 6 s outage of every path
		sc.Transport = lend.TransportRelay
		sc.Cut = &hxCutPlan{After: 2 * time.Second, For: 6 * time.Second}
	}
	sc.Window = sc.Cut.After + sc.Cut.For + 8*time.Second
	return sc
}

func hxFailoverProblems(row string, r hxResult, mttrMax time.Duration) []string {
	var p []string
	add := func(format string, a ...any) { p = append(p, row+": "+fmt.Sprintf(format, a...)) }
	if !r.Committed {
		add("never committed (caller err %q)", r.CallerErr)
		return p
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
	if r.CallerExitCode != 0 || r.OwnerCause != lend.CauseCallerReleased {
		add("lease did not survive the outage: caller exit %d, owner cause %q", r.CallerExitCode, r.OwnerCause)
	}
	return p
}

func TestHarnessFailoverRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	hxReport(t, "\n### Failover rows ("+time.Now().UTC().Format(time.RFC3339)+")\n\n| row | detect caller | detect host | MTTR | crossings | gens | caller exit | owner cause |\n|---|---|---|---|---|---|---|---|")
	for _, row := range []string{"F1relay"} {
		t.Run(row, func(t *testing.T) {
			n := hxRuns(1, 10)
			for i := 0; i < n; i++ {
				r := runHX(t, hxFailoverScenario(row, hxSeed(i)))
				hxReport(t, fmt.Sprintf("| %s | %s | %s | %s | %d | %d | %d | %s |", row,
					hxMS(r.CutDetectCaller), hxMS(r.CutDetectHost), hxMS(r.CutMTTR), r.Crossings, r.HelloGens, r.CallerExitCode, r.OwnerCause))
				for _, prob := range hxFailoverProblems(row, r, hxRelayMTTRMax) {
					t.Error(prob)
				}
			}
		})
	}
}
