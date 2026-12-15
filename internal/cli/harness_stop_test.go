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
