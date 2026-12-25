package screen

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// pathSim plays a picture of fps frames a second into a host queue, and out of it
// over a path of the relay's round trip. The path takes perFrame for each frame
// and perKey more for a keyframe, and carries nothing while stands says so. A
// keyframe comes when the last one was credited, once a second at most.
type pathSim struct {
	sub      *Subscriber
	f        *videoFeed
	now      time.Time
	fps      time.Duration
	perFrame time.Duration
	perKey   time.Duration
	stands   func(at time.Duration) bool
}

func newPathSim(fps int) *pathSim {
	p := &pathSim{now: time.Now(), fps: time.Duration(fps)}
	p.f = &videoFeed{nowFn: func() time.Time { return p.now }, over: true}
	p.sub = &Subscriber{feed: p.f, credits: NewCreditWindow(0, fps), notify: make(chan struct{}, 1)}
	p.sub.SetCadence(CreditCadenceRelay)
	p.sub.UpdateRTT(400 * time.Millisecond)
	return p
}

// run returns after d, or after the time it took to fall overload behind, and
// how often the queue had to drop the picture.
func (p *pathSim) run(d time.Duration) (fell time.Duration, dropped int) {
	const step, rtt = time.Millisecond, 400 * time.Millisecond
	type onWay struct {
		seq uint64
		at  time.Duration
	}
	var (
		way            []onWay
		seq, seen      uint64
		free, credited time.Duration
		asked          = -time.Second
		begin          = p.now
	)
	seq = 1
	p.sub.admitLiveLocked(&VideoFrame{Seq: seq, Flags: FlagVideoKeyFrame}, p.now)
	for at := time.Duration(0); at < d; at += step {
		p.now = begin.Add(at)
		if at/(time.Second/p.fps) != (at+step)/(time.Second/p.fps) {
			seq++
			f := &VideoFrame{Seq: seq}
			if p.sub.awaitingKeyframe && !p.sub.credits.KeyInFlight() && at-asked >= time.Second {
				asked = at
				f.Flags, p.sub.awaitingKeyframe = FlagVideoKeyFrame, false
			}
			if p.sub.admitLiveLocked(f, p.now) {
				dropped++
			}
		}
		if p.stands != nil && p.stands(at) {
			for i := range way {
				way[i].at += step
			}
			free, credited = max(free, at)+step, max(credited, at)
			continue
		}
		for len(way) > 0 && way[0].at <= at {
			seen, way = way[0].seq, way[1:]
		}
		if at-credited >= CreditCadenceRelay {
			credited = at
			p.sub.OnCredit(seen)
		}
		if free <= at && len(p.sub.queue) > 0 && p.sub.credits.CanSend() {
			ev, _ := p.sub.NextEvent(context.Background())
			free = max(free, at-step) + p.perFrame
			if ev.video.Flags&FlagVideoKeyFrame != 0 {
				free += p.perKey
			}
			way = append(way, onWay{ev.video.Seq, free + rtt})
		}
		if p.sub.behind() >= overload {
			return at, dropped
		}
	}
	return 0, dropped
}

// A relay that stands still and catches up is not too slow for its picture,
// however often it does. A short stall costs no picture either.
func TestAStallIsNoOverload(t *testing.T) {
	every := func(period, stall time.Duration) func(time.Duration) bool {
		return func(at time.Duration) bool { return at > time.Second && at%period < stall }
	}
	for _, c := range []struct {
		name   string
		stands func(time.Duration) bool
		drops  bool
	}{
		{"none", nil, false},
		{"200 ms every second", every(time.Second, 200*time.Millisecond), false},
		{"500 ms every 2 s", every(2*time.Second, 500*time.Millisecond), false},
		{"800 ms every 2 s", every(2*time.Second, 800*time.Millisecond), true},
		{"1.5 s every 4 s", every(4*time.Second, 1500*time.Millisecond), true},
		{"5 s every 15 s", every(15*time.Second, 5*time.Second), true},
	} {
		p := newPathSim(60)
		p.perFrame, p.stands = 5*time.Millisecond, c.stands
		fell, dropped := p.run(5 * time.Minute)
		if fell > 0 {
			t.Errorf("%s: an overload after %v", c.name, fell)
		}
		if (dropped > 0) != c.drops {
			t.Errorf("%s: the picture was dropped %d times", c.name, dropped)
		}
	}
}

// A path that never catches up is one, also when it stands still at times.
func TestASlowPathIsAnOverload(t *testing.T) {
	for _, c := range []struct {
		fps      int
		perFrame time.Duration
	}{{60, 19 * time.Millisecond}, {60, 21 * time.Millisecond}, {60, 42 * time.Millisecond}, {60, 84 * time.Millisecond}, {10, 500 * time.Millisecond}} {
		for _, stands := range []func(time.Duration) bool{nil, func(at time.Duration) bool { return at%(4*time.Second) < 500*time.Millisecond }} {
			p := newPathSim(c.fps)
			p.perFrame, p.stands = c.perFrame, stands
			if fell, _ := p.run(20 * time.Second); fell == 0 {
				t.Errorf("no overload within 20 s when each of %d frames a second takes %v (with stalls: %t)", c.fps, c.perFrame, stands != nil)
			}
		}
	}
}

// So is one on which hardly more than keyframes leave the queue, whose waits
// say nothing.
func TestAPathOfKeyframesIsAnOverload(t *testing.T) {
	for _, c := range []struct {
		fps      int
		perFrame time.Duration
	}{{60, 200 * time.Millisecond}, {30, 400 * time.Millisecond}, {60, 400 * time.Millisecond}, {30, 800 * time.Millisecond}, {30, 1600 * time.Millisecond}} {
		p := newPathSim(c.fps)
		p.perFrame, p.perKey = c.perFrame, 19*c.perFrame
		within := 4*20*c.perFrame + 2*time.Second // four keyframes
		if fell, _ := p.run(within); fell == 0 {
			t.Errorf("no overload within %v when each of %d frames a second takes %v, and a keyframe 20 times that", within, c.fps, c.perFrame)
		}
	}
	// One that carries nothing at all is not found to be slow.
	p := newPathSim(60)
	p.perFrame, p.stands = 5*time.Millisecond, func(at time.Duration) bool { return at > time.Second && at < time.Minute }
	if fell, _ := p.run(2 * time.Minute); fell != 0 {
		t.Errorf("an overload after %v on a path that stood still for a minute", fell)
	}
}

// What the picture fell behind survives a second stream request on the path.
func TestARepeatedStreamRequestKeepsTheLag(t *testing.T) {
	f := newVideoFeed(60, 0, 0, time.Now)
	f.hello = func(uint32, uint32, uint32, uint32) HelloMessage { return HelloMessage{} }
	prev := &Subscriber{credits: NewCreditWindow(4, 60), lag: lagMeter{lag: time.Second}}
	sub, err := f.subscribe(false, false, prev)
	if err != nil || sub.behind() != time.Second {
		t.Fatalf("%v behind after the request (%v), want 1s", sub.behind(), err)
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

// A lease whose relay did not carry the picture is slow from then on, and a slow
// one changes its tier no more. What a picture fell behind on a direct route says
// nothing about the relay.
func TestAnOverloadCountsOnTheRelayAndOnce(t *testing.T) {
	h := &HostScreen{src: tieredSource{}}
	watch := func(sub *pacedSub, link tunnel.ScreenLink) captureEnd {
		l := &hostLane{h: h, lane: &tunnel.ScreenLane{Link: link}, ctx: t.Context()}
		c := stillCapture{endingCapture{done: make(chan struct{})}}
		defer time.AfterFunc(5*laneTick, func() { close(c.done) }).Stop()
		why, _ := l.watch(&laneRun{l: l, c: c, live: sub, onRelay: true}, l.below())
		return why
	}
	behind := func(d time.Duration) *pacedSub {
		s := &pacedSub{}
		s.lag.Store(int64(d))
		return s
	}
	if why := watch(behind(overload-1), relayLink{}); why != captureOver || h.slow.Load() {
		t.Fatalf("less than an overload ended the capture with %v, slow %t", why, h.slow.Load())
	}
	direct := &movingLink{}
	direct.path.Store(tunnel.PathDirectLAN)
	sub := behind(2 * overload)
	if watch(sub, direct); h.slow.Load() || sub.behind() != 0 {
		t.Fatalf("a direct route made the relay slow (%t), or its lag stayed: %v", h.slow.Load(), sub.behind())
	}
	if why := watch(behind(overload), relayLink{}); why != captureLower || !h.slow.Load() {
		t.Fatalf("an overload ended the capture with %v, slow %t", why, h.slow.Load())
	}
	if why := watch(behind(2*overload), relayLink{}); why != captureOver {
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

// pacedSub falls behind when a test says so.
type pacedSub struct {
	hostSub
	lag atomic.Int64
}

func (s *pacedSub) behind() time.Duration    { return time.Duration(s.lag.Load()) }
func (s *pacedSub) forgive()                 { s.lag.Store(0) }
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
// also when the path has caught up before that start is over.
func TestAnOverloadDuringASharperStart(t *testing.T) {
	for _, late := range []bool{false, true} {
		src := &slowSource{began: make(chan struct{}), release: make(chan struct{}), late: &lateCapture{}}
		sub := &pacedSub{}
		h := &HostScreen{src: src}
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
		sub.lag.Store(int64(overload))
		time.Sleep(3 * laneTick)
		if late {
			sub.lag.Store(0)
			time.Sleep(3 * laneTick)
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
