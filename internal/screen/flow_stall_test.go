package screen

import (
	"errors"
	"io"
	"testing"
	"time"
)

// The busy-direction rule (spec §9) counts only a full credit window: an
// uncredited last frame of a static screen never stalls, a full window
// stalls from the moment it filled, and any credit restarts the clock.
func TestCreditWindowStalledForCountsOnlyAFullWindow(t *testing.T) {
	c := NewCreditWindow(4, 20)
	c.OnSend(1) // a static screen: one frame, never credited
	if d := c.StalledFor(time.Now().Add(time.Minute)); d != 0 {
		t.Fatalf("one uncredited frame stalled %v, want 0", d)
	}
	for seq := uint64(2); seq <= 4; seq++ {
		c.OnSend(seq)
	}
	if d := c.StalledFor(time.Now().Add(5 * time.Second)); d < 4*time.Second {
		t.Fatalf("a full window 5 s later stalled %v, want >= 4 s", d)
	}
	c.OnCredit(2)
	if d := c.StalledFor(time.Now().Add(5 * time.Second)); d != 0 {
		t.Fatalf("a credited window stalled %v, want 0", d)
	}
	c.OnSend(5)
	c.OnSend(6) // full again
	if d := c.StalledFor(time.Now().Add(time.Second)); d > 2*time.Second {
		t.Fatalf("a window that just refilled stalled %v", d)
	}
}

// codex S2-5: a release the writer could not write (a closed control
// socket) did not release the device either.
func TestReleaseRetiredReportsAFailedReleaseAsNotReleased(t *testing.T) {
	cw := NewControlWriter(io.Discard)
	cw.StopAccepting(errors.New("control socket closed"))
	if cw.ReleaseRetired(7, 200*time.Millisecond) {
		t.Fatal("ReleaseRetired reported released after the writer refused the release")
	}
}
