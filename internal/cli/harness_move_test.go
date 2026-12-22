package cli

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// One side changes network mid-lease (Wi-Fi to Wi-Fi, LAN to a hotspot): all
// its old sockets are dead for good and it comes back under a new address.
// The lease must go on over whatever path the new network allows, and the
// side that did not move must not wait for its own loss bounds. The full
// matrix runs with the long rows.
func TestHarnessMoveRows(t *testing.T) {
	if testing.Short() {
		t.Skip("harness rows need full lend flows")
	}
	for _, row := range []struct {
		name, from, to string
		gap, live      time.Duration // the outage; the bound from the new network to a live screen
		sides          []string      // sides run by default
	}{
		{"direct_direct_fast", "direct_lan", "direct_lan", 300 * time.Millisecond, 2500 * time.Millisecond, []string{"host", "caller"}},
		{"direct_direct", "direct_lan", "direct_lan", 3 * time.Second, hxRelayMTTRMax, nil},
		{"direct_relay", "direct_lan", "relay", 3 * time.Second, hxRelayMTTRMax, []string{"host"}},
		{"relay_direct", "relay", "direct_lan", 3 * time.Second, hxRelayMTTRMax, []string{"caller"}},
		{"relay_relay", "relay", "relay", 3 * time.Second, hxRelayMTTRMax, nil},
	} {
		sides := row.sides
		if hxLong() {
			sides = []string{"host", "caller", "both"}
		}
		for _, side := range sides {
			t.Run(row.name+"_"+side, func(t *testing.T) {
				sc := hxFailoverScenario("F1auto5", hxSeed(0))
				sc.Name = row.name + "_" + side
				sc.Cut = &hxCutPlan{After: 2 * time.Second, For: row.gap, Move: side}
				sc.Window = sc.Cut.After + sc.Cut.For + 8*time.Second
				if row.from == "relay" {
					sc.Drop = hxDropAllUDP
				}
				if row.to == "relay" {
					sc.Cut.Then = hxDropAllUDP
				}
				r := runHX(t, sc)
				t.Logf("MOVE | %s | %s -> %s | gap %v | detect c/h %v/%v | live %v after the new network | crossings %d | shells %d/%d | exit %d %s",
					sc.Name, r.Path, r.RecoveredPath, row.gap, r.CutDetectCaller.Round(time.Millisecond), r.CutDetectHost.Round(time.Millisecond), r.CutMTTR.Round(time.Millisecond), r.Crossings, r.PostShellOK, r.PostShellTried, r.CallerExitCode, r.OwnerCause)
				if r.Path != row.from || r.RecoveredPath != row.to {
					t.Errorf("path %q -> %q, want %q -> %q", r.Path, r.RecoveredPath, row.from, row.to)
				}
				if r.CallerExitCode != 0 || r.OwnerCause != lend.CauseCallerReleased || r.PostShellOK != 10 || r.Crossings < 1 {
					t.Errorf("the lease did not carry over the move")
				}
				if r.CutMTTR == 0 || r.CutMTTR > row.live {
					t.Errorf("live %v after the new network, want within %v", r.CutMTTR, row.live)
				}
			})
		}
	}
}
