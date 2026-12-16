package cli

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A refused degrade is reported with the running counts and sheds the
// screen backlog while the bad path keeps serving (spec §9, codex S3-8);
// a refused upgrade leaves a healthy path's picture alone.
func TestGovernorTallyReportsRefusalsAndShedsOnARefusedDegrade(t *testing.T) {
	var events []borrowPathEvent
	sheds := 0
	tl := newGovernorTally("sl-1", func(v any) { events = append(events, v.(borrowPathEvent)) }, func() { sheds++ })
	tl.onAction(session.Action{Kind: session.ActStartCandidate, Path: tunnel.PathRelay, Switch: session.SwitchDegrade})
	tl.onAction(session.Action{Kind: session.ActSuppressed, Path: tunnel.PathRelay, Switch: session.SwitchDegrade, Reason: session.SuppressCrossTier})
	tl.onAction(session.Action{Kind: session.ActSuppressed, Path: tunnel.PathDirectLAN, Switch: session.SwitchUpgrade, Reason: session.SuppressLedger})
	tl.onSwitch(session.SwitchDegrade, tunnel.PathTurnUDP, time.Now())
	if sheds != 1 {
		t.Fatalf("sheds = %d, want 1 (the refused degrade only)", sheds)
	}
	if len(events) != 3 || events[0].Action != "refused" || events[0].Reason != "cross_tier" || events[1].Refused["ledger"] != 1 || events[1].Refused["cross_tier"] != 1 || events[2].Action != "switched" || events[2].Path != "turn_udp" {
		t.Fatalf("events = %+v", events)
	}
	sum := tl.summary()
	if sum == nil || sum.Switched["degrade"] != 1 || sum.Refused["cross_tier"] != 1 || sum.Refused["ledger"] != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if newGovernorTally("sl-2", nil, nil).summary() != nil {
		t.Fatal("an idle governor printed a summary")
	}
}
