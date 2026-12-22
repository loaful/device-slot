package cli

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// TestHarnessLendStopWaitsForVerifiedCleanup (review S2-5): the public
// `lend stop` releases the slot only after the holder reports verified
// device cleanup, even though the access barrier (and its acknowledgement)
// no longer waits for that cleanup. With every screen-cleanup verification
// delayed, the Owner's screen journal must be empty when `lend stop`
// returns success.
func TestHarnessLendStopWaitsForVerifiedCleanup(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	for _, transport := range []lend.TransportMode{lend.TransportAuto, lend.TransportRelay} {
		t.Run(string(transport), func(t *testing.T) {
			sc := hxRowScenario("L0", hxSeed(7))
			sc.Name = "lend-stop-cleanup"
			sc.Rights = lend.RightsDebug
			sc.Workload = true
			sc.Window = 2 * time.Second
			sc.Transport = transport
			sc.Stop = &hxStopPlan{Entry: "active", Offset: 200 * time.Millisecond, ViaCLI: true, SlowCleanup: hxR1SlowCleanup}
			r := runHX(t, sc)
			if r.StopHit != "active" || !r.StopIssued {
				t.Fatalf("stop did not land while active (hit=%q issued=%t err=%q)", r.StopHit, r.StopIssued, r.StopErr)
			}
			if r.StopErr != "" {
				t.Fatalf("lend stop failed: %s", r.StopErr)
			}
			if r.JournalAfterStop != 0 {
				t.Fatalf("lend stop returned with %d screen journal entr(ies) still unverified: the slot was released before verified cleanup", r.JournalAfterStop)
			}
			if r.StopClickToDone < hxR1SlowCleanup {
				t.Fatalf("lend stop returned after %v, before the %v cleanup verification could finish", r.StopClickToDone, hxR1SlowCleanup)
			}
		})
	}
}

// TestHarnessOwnerStopAttributedWhenCallerReleasesAtAccess (review S2-6):
// the Caller releases the moment the Owner's access barrier is
// acknowledged, while the Owner's supervisor is still blocked on its
// lend_active event. The Stop won the gate first, so the Owner's history
// must still record owner_revoked.
func TestHarnessOwnerStopAttributedWhenCallerReleasesAtAccess(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	for _, transport := range []lend.TransportMode{lend.TransportAuto, lend.TransportRelay} {
		t.Run(string(transport), func(t *testing.T) {
			sc := hxRowScenario("L0", hxSeed(9))
			sc.Name = "stop-attribution"
			sc.Rights = lend.RightsDebug
			sc.Workload = true
			sc.Window = 2 * time.Second
			sc.Transport = transport
			sc.Stop = &hxStopPlan{Entry: "active", Offset: 200 * time.Millisecond, ReleaseAtAccess: true, SlowActiveEvent: hxR1SlowActiveEvent}
			r := runHX(t, sc)
			if !r.StopIssued || r.StopErr != "" {
				t.Fatalf("stop: issued=%t err=%q", r.StopIssued, r.StopErr)
			}
			if r.OwnerCause != "owner_revoked" {
				t.Fatalf("owner history cause = %q, want owner_revoked (the Stop won before the Caller released)", r.OwnerCause)
			}
		})
	}
}

// An Owner Stop while a replaced relay still carries the ADB streams opened
// on it: the access barrier covers both carriers within its bound, and
// nothing of either reaches a sink after it.
func TestHarnessOwnerStopWhileDraining(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	for i, blackhole := range []bool{false, true} {
		t.Run(map[bool]string{false: "clean", true: "blackhole"}[blackhole], func(t *testing.T) {
			sc := hxRowScenario("X4b", hxSeed(i))
			sc.Name = "stop-draining"
			sc.Rights = lend.RightsDebug
			sc.Workload = true
			sc.OpenStream = true
			sc.TapEvery = 20 * time.Millisecond
			sc.Stop = &hxStopPlan{Entry: "active", AfterCrossing: true, Offset: 500 * time.Millisecond, Blackhole: blackhole, SlowCleanup: hxR1SlowCleanup}
			r := runHX(t, sc)
			if r.Crossings == 0 {
				// Under machine load a trial may end unqualified (as in
				// X4); one more run.
				t.Logf("no upgrade in this run (governor %+v)", r.Gov)
				r = runHX(t, sc)
			}
			t.Logf("stop while draining: click->access %s ms, %d crossings, before %s, after %s",
				hxMS(r.StopClickToDone), r.Crossings, r.PreBarrier, r.PostBarrier)
			if r.Crossings != 1 || r.DrainedBeforeStop {
				t.Fatalf("%d crossings, drained before the Stop: %t; want the replaced relay still draining (governor %+v)", r.Crossings, r.DrainedBeforeStop, r.Gov)
			}
			hxCheckR1(t, i, "active", r)
		})
	}
}
