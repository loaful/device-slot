package cli

import (
	"testing"

	"github.com/loaful/device-slot/internal/lend"
)

// borrow_path says "switched" for each change that was chosen, borrow_ended
// counts them, and an outage is neither.
func TestPathReporterReportsChosenChangesOnly(t *testing.T) {
	var events []borrowPathEvent
	r := newPathReporter()
	r.leaseID, r.last.Path = "sl-1", "relay"
	r.emit = func(v any) { events = append(events, v.(borrowPathEvent)) }
	r.report(lend.LinkStatus{Path: "direct_lan", Switches: 1})
	r.report(lend.LinkStatus{Path: "relay", Switches: 1, Reconnects: 1}) // direct died
	r.report(lend.LinkStatus{Path: "turn_udp", Switches: 2, Reconnects: 1})
	r.report(lend.LinkStatus{Path: "relay", Switches: 3, Reconnects: 1}) // too much was lost
	want := []borrowPathEvent{
		{Event: "borrow_path", LeaseID: "sl-1", Action: "switched", Switch: "upgrade", Path: "direct_lan"},
		{Event: "borrow_path", LeaseID: "sl-1", Action: "switched", Switch: "upgrade", Path: "turn_udp"},
		{Event: "borrow_path", LeaseID: "sl-1", Action: "switched", Switch: "severe", Path: "relay"},
	}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event %d = %+v, want %+v", i, events[i], want[i])
		}
	}
	if sum := r.summary(); sum == nil || sum.Switched["upgrade"] != 2 || sum.Switched["severe"] != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if newPathReporter().summary() != nil {
		t.Fatal("a lease without a switch printed a summary")
	}
}
