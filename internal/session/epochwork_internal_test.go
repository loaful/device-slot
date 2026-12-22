package session

import (
	"context"
	"net"
	"testing"
	"time"
)

func trackedPipe(t *testing.T) *probeStream {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
	return &probeStream{Conn: a}
}

// A lost carrier's work takes no stream any more once a joiner can see it:
// a handler added after that would be missed by the join.
func TestLostWorkTakesNoStreamOnceItIsJoinable(t *testing.T) {
	l := &Link{ctx: context.Background(), work: map[Carrier]*carrierWork{}}
	w := newCarrierWork(l.ctx, 1)
	l.work[nil] = w
	w.mu.Lock() // the retirement stops right before it ends the work
	retired := make(chan struct{})
	go func() {
		defer close(retired)
		l.retireWork(nil)
	}()
	for range 20 {
		time.Sleep(5 * time.Millisecond)
		if l.mu.TryLock() {
			n := len(l.lost)
			l.mu.Unlock()
			if n > 0 {
				w.mu.Unlock()
				t.Fatal("work that still takes streams is already waited for")
			}
		}
	}
	w.mu.Unlock()
	<-retired
	st := trackedPipe(t)
	_ = w.wrap(st, true)
	if len(l.lost) != 1 || !st.closed.Load() {
		t.Fatalf("lost = %d, late stream closed = %t; want 1, true", len(l.lost), st.closed.Load())
	}
}

// The data barrier reads the draining carriers. One that is evicted for a
// newer one stays there until it is closed.
func TestEvictedCarrierStaysUnderTheBarrier(t *testing.T) {
	l := &Link{}
	cs := []Carrier{{}, {}, {}, {}}
	for i, c := range cs {
		evicted := l.addDrainingLocked(c)
		if want := max(0, i+1-maxDraining); len(evicted) != want {
			t.Fatalf("after %d carriers: %d evicted, want %d", i+1, len(evicted), want)
		}
		if len(l.draining) != i+1 || l.draining[0] != cs[0] {
			t.Fatalf("after %d carriers the barrier sees %d", i+1, len(l.draining))
		}
	}
}

// An open the peer sent before the switch may arrive after the replaced
// carrier went idle: the idle interval starts over once its stream ended.
func TestDrainedCarrierWaitsForALateStream(t *testing.T) {
	const grace = 200 * time.Millisecond
	w := newCarrierWork(context.Background(), 1)
	if err := w.drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{})
	go func() {
		defer close(idle)
		_ = w.awaitIdle(context.Background(), grace)
	}()
	time.Sleep(grace / 2)
	late := w.wrap(trackedPipe(t), true)
	select {
	case <-idle:
		t.Fatal("the carrier counted as idle under an open stream")
	case <-time.After(3 * grace):
	}
	_ = late.Close()
	ended := time.Now()
	select {
	case <-idle:
	case <-time.After(5 * time.Second):
		t.Fatal("the carrier never became idle")
	}
	if d := time.Since(ended); d < grace*9/10 {
		t.Fatalf("idle %v after the late stream ended, want the full interval", d)
	}
}
