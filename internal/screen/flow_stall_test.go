package screen

import (
	"errors"
	"io"
	"testing"
	"time"
)

// The busy-direction rule (spec §9): a full window stalls from its oldest
// uncredited frame, and any credit restarts the clock. (A live Caller
// credits every received frame within 250 ms, so a static screen's last
// frame is credited; see TestCreditWindowStallsOnOutstandingAgeWithoutAFullWindow.)
func TestCreditWindowStalledForRestartsOnCredit(t *testing.T) {
	c := NewCreditWindow(4, 20)
	c.OnSend(1)
	for seq := uint64(2); seq <= 4; seq++ {
		c.OnSend(seq)
	}
	if d := c.StalledFor(time.Now().Add(5 * time.Second)); d < 4*time.Second {
		t.Fatalf("a full window 5 s later stalled %v, want >= 4 s", d)
	}
	c.OnCredit(2)
	if d := c.StalledFor(time.Now()); d > time.Second {
		t.Fatalf("a window credited just now stalled %v, want the clock restarted", d)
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

// codex S2-6 (round 3): the video direction is busy when a frame stays
// uncredited, whether or not the window ever fills: a device emitting at a
// low rate into a dead lane still stalls. Nothing in flight never stalls.
func TestCreditWindowStallsOnOutstandingAgeWithoutAFullWindow(t *testing.T) {
	c := NewCreditWindow(32, 30)
	if d := c.StalledFor(time.Now().Add(time.Hour)); d != 0 {
		t.Fatalf("nothing in flight: stalled %v, want 0", d)
	}
	c.OnSend(1)
	if c.InFlight() >= c.Window() {
		t.Fatal("one frame filled the window; the case needs a window that never fills")
	}
	if d := c.StalledFor(time.Now().Add(5 * time.Second)); d < 4*time.Second {
		t.Fatalf("one uncredited frame 5 s old: stalled %v, want >= 4 s", d)
	}
	c.OnCredit(1)
	if d := c.StalledFor(time.Now().Add(5 * time.Second)); d != 0 {
		t.Fatalf("credited: stalled %v, want 0", d)
	}
}

// The input direction of a lane is busy when a request of its generation
// stays unanswered with no Host ack since; another generation's request
// and an ack received after it do not count (codex S2-6).
func TestProxyInputStalledForOutstandingRequests(t *testing.T) {
	t0 := time.Unix(1000, 0)
	p := &RemoteProxy{waits: map[uint64]proxyWait{}, nowFn: func() time.Time { return t0 }}
	if d := p.inputStalledFor(t0.Add(time.Hour), 2); d != 0 {
		t.Fatalf("nothing owed: %v, want 0", d)
	}
	p.waits[1] = proxyWait{gen: 1, at: t0}
	if d := p.inputStalledFor(t0.Add(time.Hour), 2); d != 0 {
		t.Fatalf("only another generation owed: %v, want 0", d)
	}
	p.waits[2] = proxyWait{gen: 2, at: t0.Add(time.Second)}
	if d := p.inputStalledFor(t0.Add(5*time.Second), 2); d != 4*time.Second {
		t.Fatalf("owed since t0+1s: %v, want 4 s", d)
	}
	p.lastAckAt = t0.Add(3 * time.Second)
	if d := p.inputStalledFor(t0.Add(5*time.Second), 2); d != 2*time.Second {
		t.Fatalf("ack at t0+3s: %v, want 2 s", d)
	}
}
