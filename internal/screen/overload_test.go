package screen

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// countedSub has overflowed n times, but not yet when it is first looked at.
type countedSub struct {
	hostSub
	n      uint64
	looked bool
}

func (s *countedSub) overflows() uint64 {
	if !s.looked {
		s.looked = true
		return 0
	}
	return s.n
}

func TestOverloadNeedsThreeOverflowsWithinTheWindow(t *testing.T) {
	at := time.Now()
	var o overload
	s := &countedSub{}
	step := func(d time.Duration, n uint64) bool {
		at = at.Add(d)
		s.n = n
		return o.seen(s, at, true)
	}
	if o.seen(nil, at, true) || step(0, 0) || step(0, 1) || step(overloadWindow/2, 2) {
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
	o, s = overload{}, &countedSub{}
	step(0, 0)
	step(0, 2)
	s = &countedSub{}
	if step(0, 0) {
		t.Fatal("a new subscription without an overflow made an overload")
	}
	if !step(0, 1) {
		t.Fatal("the overflows of two subscriptions within the window are no overload")
	}

	// What overflowed on a direct route says nothing about the relay, also not
	// once the picture has moved there.
	o = overload{}
	s = &countedSub{n: 2, looked: true}
	if o.seen(s, at, false) {
		t.Fatal("overflows on a direct route count against the relay")
	}
	// The picture may move, and overflow before it does, between two looks.
	if step(0, 5) || step(0, 7) {
		t.Fatal("overflows from before the relay carried the picture count against it")
	}
	if !step(0, 8) {
		t.Fatal("three overflows on the relay are no overload")
	}
}

// A path that carries nothing for a while overflows the queue without a credit
// in between: that says nothing about the picture.
func TestOverflowsWithoutACreditCountOnce(t *testing.T) {
	sub := &Subscriber{credits: NewCreditWindow(4, 60), notify: make(chan struct{}, 1), credited: true}
	sub.credits.OnSend(1)
	sub.credits.OnSend(2)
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
	// Every input repeats the last credit: that is no news of the path.
	sub.OnCredit(1)
	overflow()
	if n := sub.overflows(); n != 2 {
		t.Fatalf("%d overflows after a credit that was repeated, want 2", n)
	}
}

type relayLink struct{ tunnel.ScreenLink }

func (relayLink) Path() tunnel.PathKind { return tunnel.PathRelay }

type tieredSource struct{ hostSource }

func (tieredSource) differ(tunnel.ScreenOpenRequest, PathClass, PathClass) bool { return true }

type endingCapture struct {
	hostCapture
	done chan struct{}
}

func (c endingCapture) Done() <-chan struct{} { return c.done }

// The count of overflows belongs to the lease: a capture that ended in between
// does not start it anew, and the lease is slow from then on.
func TestAnOverloadOutlivesTheCapture(t *testing.T) {
	h := &HostScreen{src: tieredSource{}}
	watch := func(overflows uint64) captureEnd {
		lane := &tunnel.ScreenLane{Link: relayLink{}}
		l := &hostLane{h: h, lane: lane, ctx: t.Context()}
		c := endingCapture{done: make(chan struct{})}
		defer time.AfterFunc(5*laneTick, func() { close(c.done) }).Stop()
		why, _ := l.watch(&laneRun{l: l, c: c, live: &countedSub{n: overflows}, onRelay: true}, l.below())
		return why
	}
	if why := watch(overloadTimes - 1); why != captureOver || h.slow.Load() {
		t.Fatalf("the first capture ended with %v, slow %t", why, h.slow.Load())
	}
	if why := watch(1); why != captureLower || !h.slow.Load() {
		t.Fatalf("one more overflow in the next capture ended it with %v, slow %t", why, h.slow.Load())
	}
	if why := watch(overloadTimes); why != captureOver {
		t.Fatalf("a slow lease changed its tier again: %v", why)
	}
}

// movingLink is a link whose route a test changes.
type movingLink struct {
	tunnel.ScreenLink
	path atomic.Value
}

func (l *movingLink) Path() tunnel.PathKind { return l.path.Load().(tunnel.PathKind) }
func (l *movingLink) RTT() time.Duration    { return 0 }

// pacedSub overflows when a test says so.
type pacedSub struct {
	hostSub
	n atomic.Uint64
}

func (s *pacedSub) overflows() uint64        { return s.n.Load() }
func (*pacedSub) SetCadence(_ time.Duration) {}

type slowSource struct {
	tieredSource
	began, release chan struct{}
	late           *lateCapture
}

func (*slowSource) pairs() bool { return true }
func (s *slowSource) beside(context.Context, *tunnel.ScreenLane, uint64, PathClass) (hostCapture, error) {
	close(s.began)
	<-s.release
	return s.late, nil
}

type lateCapture struct {
	hostCapture
	detached atomic.Bool
}

func (c *lateCapture) detach(uint64, envelope.Code) { c.detached.Store(true) }

type stillCapture struct{ endingCapture }

func (stillCapture) idle() (time.Time, bool) { return time.Time{}, false }

// The relay turns out too slow while the sharper picture of a direct route that
// is gone again still starts: the step down leaves no capture behind, and comes
// also when that start outlives the overflows that called for it.
func TestAnOverloadDuringASharperStart(t *testing.T) {
	for _, late := range []bool{false, true} {
		src := &slowSource{began: make(chan struct{}), release: make(chan struct{}), late: &lateCapture{}}
		sub := &pacedSub{}
		expiry := time.Now().Add(2 * time.Second)
		seen := expiry.Add(-overloadWindow)
		h := &HostScreen{src: src, over: overload{sub: sub, at: []time.Time{seen, seen}}}
		link := &movingLink{}
		link.path.Store(tunnel.PathDirectLAN)
		l := &hostLane{h: h, lane: &tunnel.ScreenLane{Link: link}, ctx: t.Context()}
		c := stillCapture{endingCapture{done: make(chan struct{})}}
		got := make(chan captureEnd, 1)
		go func() {
			why, _ := l.watch(&laneRun{l: l, c: c, live: sub}, l.below())
			got <- why
		}()
		select {
		case <-src.began:
		case <-time.After(5 * time.Second):
			t.Fatal("no sharper capture was started")
		}
		link.path.Store(tunnel.PathRelay)
		time.Sleep(3 * laneTick)
		sub.n.Store(1)
		time.Sleep(3 * laneTick)
		if time.Now().After(expiry) {
			t.Skip("too slow a machine to overflow within the window")
		}
		if late {
			time.Sleep(time.Until(expiry) + 3*laneTick)
		}
		close(src.release)
		select {
		case why := <-got:
			if why != captureLower || !h.slow.Load() {
				t.Fatalf("late %t: the relay's overload ended the capture with %v, slow %t", late, why, h.slow.Load())
			}
		case <-time.After(2 * time.Second):
			close(c.done)
			t.Fatalf("late %t: the relay's picture did not step down", late)
		}
		l.aside.Wait()
		h.mu.Lock()
		if len(h.running) != 0 || !src.late.detached.Load() {
			t.Fatalf("late %t: %d captures run that no lane serves", late, len(h.running))
		}
		h.mu.Unlock()
	}
}

// cadenceSub keeps the cadence its credit window is made for.
type cadenceSub struct {
	hostSub
	now atomic.Int64
}

func (s *cadenceSub) SetCadence(d time.Duration)                 { s.now.Store(int64(d)) }
func (*cadenceSub) next(context.Context) (subscriberEvent, bool) { return subscriberEvent{}, false }

// resubscribed hands out next, which inherits the window of the one before.
type resubscribed struct {
	hostCapture
	next      *cadenceSub
	meanwhile func()
}

func (c resubscribed) unsubscribe(hostSub) {}
func (c resubscribed) subscribe(_, _ bool, prev hostSub) (hostSub, error) {
	c.next.SetCadence(time.Duration(prev.(*cadenceSub).now.Load()))
	c.meanwhile()
	return c.next, nil
}

// A second stream request takes the credit window over as it was. When the
// route changed just before, the window still has to follow.
func TestAWindowTakenOverFollowsTheRoute(t *testing.T) {
	link := &movingLink{}
	link.path.Store(tunnel.PathRelay) // by now
	l := &hostLane{h: &HostScreen{src: tieredSource{}}, lane: &tunnel.ScreenLane{Link: link}, ctx: t.Context(), stream: true}
	old, next, done := &cadenceSub{}, &cadenceSub{}, make(chan struct{})
	close(done)
	old.SetCadence(CreditCadenceDirect)
	r := &laneRun{l: l, live: old, liveDone: done}
	// The route is also looked at while no subscription runs.
	r.c = resubscribed{next: next, meanwhile: func() { l.pace(r) }}
	r.follow(true, false)
	l.pace(r)
	if got := time.Duration(next.now.Load()); got != CreditCadenceRelay {
		t.Errorf("credits every %v on the relay, want %v", got, CreditCadenceRelay)
	}
}
