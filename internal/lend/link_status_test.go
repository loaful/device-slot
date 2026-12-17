package lend

import "testing"

// The 60 s RTT bound is part of the DTO boundary: Sanitized applies it to
// any value, not only what LinkStatusOf produced (codex-02 S2-5).
func TestLinkStatusSanitizedBoundsRTT(t *testing.T) {
	got := LinkStatus{State: "live", Path: "relay", Epoch: 2, RTTMs: 900_000}.Sanitized()
	if got.RTTMs != maxLinkRTTMs {
		t.Fatalf("Sanitized rtt_ms = %d, want %d", got.RTTMs, maxLinkRTTMs)
	}
	if e := got.Ended(); e.State != "ended" || e.RTTMs != 0 || e.Path != "relay" || e.Epoch != 2 {
		t.Fatalf("Ended = %+v, want ended with no RTT, path and epoch kept", e)
	}
}
