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

func TestCreditWindowNoteWireSendRefreshesQueuedFramesAndPreservesHeadStall(t *testing.T) {
	c := NewCreditWindow(8, 20)
	t0 := time.Now()
	c.OnSendKey(1)
	c.OnSend(2)
	c.OnSend(3)

	// Normalize initial pop timestamps so we can test deterministic offsets.
	c.mu.Lock()
	c.inFlightAt[0] = t0
	c.inFlightAt[1] = t0.Add(50 * time.Millisecond)
	c.inFlightAt[2] = t0.Add(100 * time.Millisecond)
	c.mu.Unlock()

	// Frame 1 hits lane.Video.Write at t0: if the video lane is blackholed
	// (F3screen), frame 1 still stalls at t0 + 4 s.
	c.NoteWireSend(1, t0)
	if d := c.StalledFor(t0.Add(4100 * time.Millisecond)); d < 4*time.Second {
		t.Fatalf("uncredited head frame stalled %v, want >= 4 s (F3screen)", d)
	}

	// Frame 1 took 1.8 s to serialize; frame 2 hits lane.Video.Write at t0 + 1.8 s
	// (clamping frame 3 still waiting in vidCh to >= t0 + 1.8 s as well).
	c.NoteWireSend(2, t0.Add(1800*time.Millisecond))
	// Before frame 1 is credited, head stall age still reflects frame 1 (t0).
	if d := c.StalledFor(t0.Add(4100 * time.Millisecond)); d < 4*time.Second {
		t.Fatalf("head frame 1 still uncredited: stalled %v, want >= 4 s", d)
	}

	// Once frame 1 was credited earlier (e.g. lastCredit at t0 + 1.75 s) or we
	// inspect inFlightAt[0] after dropping frame 1, frame 2's age starts at
	// t0 + 1.8 s rather than t0 + 50 ms.
	c.mu.Lock()
	c.creditedSeq = 1
	c.lastCredit = t0.Add(1750 * time.Millisecond)
	c.inFlightSeqs = c.inFlightSeqs[1:]
	c.inFlightAt = c.inFlightAt[1:]
	at2, at3 := c.inFlightAt[0], c.inFlightAt[1]
	c.mu.Unlock()

	if !at2.Equal(t0.Add(1800*time.Millisecond)) || !at3.Equal(t0.Add(1800*time.Millisecond)) {
		t.Fatalf("inFlightAt after NoteWireSend(2, +1.8s) = [%v, %v], want both %v", at2, at3, t0.Add(1800*time.Millisecond))
	}
	if d := c.StalledFor(t0.Add(4100 * time.Millisecond)); d != 2300*time.Millisecond {
		t.Fatalf("frame 2 stalled %v at +4.1s, want 2.3s (no vidCh queueing false stall)", d)
	}
}

func TestCreditWindowStallLimitFollowsThePathRTT(t *testing.T) {
	c := NewCreditWindow(4, 20)
	c.OnSend(1)
	at := time.Now().Add(5 * time.Second)
	if !c.Stalled(at) {
		t.Fatal("5 s without a credit on an unmeasured path is a loss")
	}
	c.UpdateRTT(40 * time.Millisecond)
	if !c.Stalled(at) {
		t.Fatal("5 s without a credit on a 40 ms path is a loss")
	}
	for range 3 {
		c.UpdateRTT(900 * time.Millisecond)
	}
	if c.Stalled(at) {
		t.Fatal("5 s without a credit on a 900 ms path is a retransmission, not a loss")
	}
	if !c.Stalled(at.Add(8 * time.Second)) {
		t.Fatal("13 s without a credit is a loss on any path")
	}
	c.UpdateRTT(40 * time.Millisecond)
	if !c.Stalled(at) {
		t.Fatal("a drained queue must restore the short bound at once")
	}
}
