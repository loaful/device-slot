package session

import (
	"context"
	"net"
	"testing"
	"time"
)

// Two joiners of the lost carriers (a candidate's guard and a recovery
// round) may run at once, and a carrier may be retired while they wait:
// each removes only what it joined, and a work retired mid-join stays
// owed (codex S3-1: the shared prefix truncation panicked).
func TestJoinLostConcurrentJoinersRemoveOnlyWhatTheyJoined(t *testing.T) {
	l := &Link{ctx: context.Background()}
	w1 := newCarrierWork(l.ctx, 1)
	a, b := net.Pipe()
	defer b.Close()
	st := w1.wrap(&probeStream{Conn: a}, true)
	l.lost = []*carrierWork{w1}
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { done <- l.joinLost(context.Background()) }()
	}
	time.Sleep(100 * time.Millisecond) // both joiners hold their snapshot
	w2 := newCarrierWork(l.ctx, 2)
	c, d := net.Pipe()
	defer d.Close()
	st2 := w2.wrap(&probeStream{Conn: c}, true)
	defer st2.Close()
	l.mu.Lock()
	l.lost = append(l.lost, w2) // retired while the joins wait
	l.mu.Unlock()
	_ = st.Close() // the old handler returns
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a joiner never returned")
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lost) != 1 || l.lost[0] != w2 {
		t.Fatalf("lost = %d entries, want only the work retired mid-join", len(l.lost))
	}
}
