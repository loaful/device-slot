package screen

import (
	"testing"
	"time"
)

type countedSub struct {
	hostSub
	n uint64
}

func (s *countedSub) overflows() uint64 { return s.n }

func TestOverloadNeedsThreeOverflowsWithinTheWindow(t *testing.T) {
	at := time.Now()
	var o overload
	s := &countedSub{}
	step := func(d time.Duration, n uint64) bool {
		at = at.Add(d)
		s.n = n
		return o.seen(s, at)
	}
	if o.seen(nil, at) || step(0, 1) || step(overloadWindow/2, 2) {
		t.Fatal("fewer than three overflows count as an overload")
	}
	// The first one has left the window when the third comes.
	if step(overloadWindow/2, 3) {
		t.Fatal("overflows that lie further apart than the window count as an overload")
	}
	if !step(time.Second, 4) {
		t.Fatal("three overflows within the window are no overload")
	}

	// Another subscription starts to count at zero.
	o = overload{}
	step(0, 2)
	s = &countedSub{}
	if step(0, 0) {
		t.Fatal("a new subscription without an overflow made an overload")
	}
	if !step(0, 1) {
		t.Fatal("the overflows of two subscriptions within the window are no overload")
	}
}

// A path that carries nothing for a while overflows the queue without a credit
// in between: that says nothing about the picture.
func TestOverflowsWithoutACreditCountOnce(t *testing.T) {
	sub := &Subscriber{credits: NewCreditWindow(4, 60), notify: make(chan struct{}, 1), credited: true}
	seq := uint64(1)
	overflow := func() {
		sub.mu.Lock()
		defer sub.mu.Unlock()
		sub.awaitingKeyframe = false
		for reset := false; !reset; {
			seq++
			reset = sub.admitLiveLocked(&VideoFrame{Seq: seq, AnnexB: make([]byte, 600)}, time.Now())
		}
	}
	overflow()
	overflow()
	if n := sub.overflows(); n != 1 {
		t.Fatalf("%d overflows without a credit in between, want 1", n)
	}
	sub.OnCredit(1)
	overflow()
	if n := sub.overflows(); n != 2 {
		t.Fatalf("%d overflows with a credit in between, want 2", n)
	}
}
