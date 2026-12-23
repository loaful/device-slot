package route

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"
	"time"
)

func testKeys(t *testing.T) (caller, host *Keys) {
	t.Helper()
	secret := bytes.Repeat([]byte{7}, 32)
	caller, err := DeriveKeys(secret, true)
	if err != nil {
		t.Fatal(err)
	}
	host, err = DeriveKeys(secret, false)
	if err != nil {
		t.Fatal(err)
	}
	return caller, host
}

func TestFramesProveTheirSender(t *testing.T) {
	caller, host := testKeys(t)
	st := ping{n: 9, seq: 3, serving: TURN, loss: [udpKinds]uint8{lossUnknown, 12}, ages: [slots]uint16{1, 2, 3, 4, 5}, joins: [slots]uint8{5, 4, 3, 2, 1}, sent: 11, echo: 12, hold: 13}
	b := st.append(make([]byte, headerBytes))
	want := header{typ: typePing, ask: true, counter: 77}
	caller.putHeader(b, 0, want)
	if b[0]&0xc0 != 0x80 {
		t.Fatalf("first byte %#x collides with STUN or ChannelData", b[0])
	}
	h, body, err := host.open(0, b)
	if err != nil || h != want {
		t.Fatalf("open = %+v, %v", h, err)
	}
	if got, err := parsePing(body); err != nil || got != st {
		t.Fatalf("ping = %+v, %v", got, err)
	}
	if _, _, err := caller.open(0, b); err == nil {
		t.Error("a side took its own frame back for the peer's")
	}
	if _, _, err := host.open(1, b); err == nil {
		t.Error("a frame passed on another route")
	}
	for i := range b {
		bad := bytes.Clone(b)
		bad[i] ^= 1
		if _, _, err := host.open(0, bad); err == nil {
			t.Errorf("a frame with byte %d changed passed", i)
		}
	}
	for n := range len(b) {
		if _, _, err := host.open(0, b[:n]); err == nil {
			t.Errorf("a frame cut to %d bytes passed", n)
		}
	}
	if _, err := DeriveKeys(make([]byte, 16), true); err == nil {
		t.Error("a short secret was taken")
	}
}

func TestSignalsAreSealed(t *testing.T) {
	caller, host := testKeys(t)
	msg := []byte("candidate 192.0.2.1")
	sealed := caller.sealSignal(slotRelay, 5, msg)
	if bytes.Contains(sealed, msg) {
		t.Fatal("the broker can read a signal")
	}
	if got, err := host.openSignal(slotRelay, 5, sealed); err != nil || !bytes.Equal(got, msg) {
		t.Fatalf("openSignal = %q, %v", got, err)
	}
	if _, err := host.openSignal(slotRelay, 6, sealed); err == nil {
		t.Error("a signal passed under another counter")
	}
}

// pipe is a link that keeps what it was given.
type pipe struct {
	frames [][]byte
	closed chan struct{}
	block  bool
}

func newPipe() *pipe { return &pipe{closed: make(chan struct{})} }
func (p *pipe) Send(b []byte) error {
	if p.block {
		<-p.closed
		return errors.New("closed")
	}
	p.frames = append(p.frames, bytes.Clone(b))
	return nil
}
func (p *pipe) Close() error {
	select {
	case <-p.closed:
	default:
		close(p.closed)
	}
	return nil
}

func TestReplayedFramesProveNothing(t *testing.T) {
	caller, host := testKeys(t)
	now := time.Second
	clock := func() time.Duration { return now }
	a, b := New(Config{Caller: true, Mode: DirectOnly, Keys: caller, Now: clock, Dial: func(Class, uint64) func() { return func() {} }}),
		New(Config{Mode: DirectOnly, Keys: host, Now: clock, Dial: func(Class, uint64) func() { return func() {} }})
	la, lb := newPipe(), newPipe()
	if err := errors.Join(a.AddUDP(Direct, la), b.AddUDP(Direct, lb)); err != nil {
		t.Fatal(err)
	}
	if len(la.frames) == 0 {
		t.Fatal("a new route sent nothing")
	}
	old := la.frames[0]
	b.Receive(Direct, lb, old, nil)
	heard := b.probes[Direct].heard
	now += time.Minute
	b.Receive(Direct, lb, old, nil)
	if b.probes[Direct].heard != heard {
		t.Error("a replayed ping counted as hearing the peer")
	}
}

// TestCloseWaitsForNoPeer is the order of Owner Stop: a sender blocked behind
// a stalled room socket returns, whatever the peer does.
func TestCloseWaitsForNoPeer(t *testing.T) {
	keys, _ := testKeys(t)
	start := time.Now()
	cancelled := 0
	var dial [Classes]uint64
	s := New(Config{Caller: true, Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return time.Since(start) }, Dial: func(c Class, n uint64) func() { dial[c] = n; return func() { cancelled++ } }})
	s.Tick()
	l := newPipe()
	l.block = true
	if !s.RoomOpened(Bulk, dial[Bulk], l) || !s.RoomOpened(Interactive, dial[Interactive], newPipe()) {
		t.Fatal("the dialed sockets were refused")
	}
	writer, sender := make(chan struct{}), make(chan error, 1)
	go func() { s.RunRoom(Bulk, l); close(writer) }()
	go func() {
		for {
			if err := s.Send(Bulk, make([]byte, 1200)); err != nil {
				sender <- err
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-sender:
		t.Fatal("the sender ended before Close")
	default:
	}
	closing := time.Now()
	s.Close()
	if err := <-sender; !errors.Is(err, ErrClosed) {
		t.Errorf("blocked Send = %v", err)
	}
	<-writer
	if d := time.Since(closing); d > 100*time.Millisecond {
		t.Errorf("Close took %v", d)
	}
	if cancelled != 1 {
		t.Errorf("%d dials abandoned, want the picture's", cancelled)
	}
	if s.RoomOpened(Picture, dial[Picture], newPipe()) {
		t.Error("a socket was taken after Close")
	}
}

// What QUIC gets came from the peer: before its handshake ends QUIC itself
// cannot tell, and a route that carries spoiled packets must not count as one
// that works.
func TestSpoiledPacketsAreNeitherDeliveredNorHeard(t *testing.T) {
	caller, host := testKeys(t)
	now := time.Second
	clock := func() time.Duration { return now }
	dial := func(Class, uint64) func() { return func() {} }
	a, b := New(Config{Caller: true, Mode: DirectOnly, Keys: caller, Now: clock, Dial: dial}),
		New(Config{Mode: DirectOnly, Keys: host, Now: clock, Dial: dial})
	la, lb := newPipe(), newPipe()
	if err := errors.Join(a.AddUDP(Direct, la), b.AddUDP(Direct, lb)); err != nil {
		t.Fatal(err)
	}
	pkt := bytes.Repeat([]byte{1}, 100)
	la.frames = nil
	if err := a.Send(Interactive, pkt); err != nil || len(la.frames) != 1 {
		t.Fatalf("Send = %v, %d frames", err, len(la.frames))
	}
	good, before := la.frames[0], b.probes[Direct].rx
	flipped := bytes.Clone(good)
	flipped[len(flipped)-1] ^= 1
	forged := append(bytes.Clone(good[:headerBytes]), "FORGED"...)
	got := 0
	take := func(Class, []byte) { got++ }
	for name, bad := range map[string][]byte{"emptied": good[:headerBytes], "cut": good[:len(good)-1], "changed": flipped, "replaced": forged} {
		if b.Receive(Direct, lb, bad, take); got != 0 || b.probes[Direct].rx != before {
			t.Fatalf("%s: delivered %d packets, counter %d -> %d", name, got, before, b.probes[Direct].rx)
		}
	}
	if b.Receive(Direct, lb, good, take); got != 1 || b.probes[Direct].rx == before {
		t.Fatalf("the frame itself: delivered %d packets", got)
	}
}

// A copy is neither delivered again nor taken for one of the missing frames,
// and a late frame is neither a copy nor lost.
func TestCopiesAreNeitherDeliveredNorHideLoss(t *testing.T) {
	for _, x := range []slot{slot(Direct), slotRelay} {
		caller, host := testKeys(t)
		now := time.Second
		b := New(Config{Mode: Auto, Keys: host, Now: func() time.Duration { return now }, Dial: func(Class, uint64) func() { return func() {} }})
		l := newPipe()
		p := &b.probes[x]
		p.open(l, now)
		frame := func(n uint64) []byte {
			f := make([]byte, headerBytes)
			if x.relay() {
				f = append(f, 0, 1)
			}
			f = append(f, 1)
			caller.putHeader(f, x, header{typ: typeData, counter: n})
			return f
		}
		got := 0
		take := func(n uint64) { b.receive(x, l, frame(n), func(Class, []byte) { got++ }) }
		for n := uint64(5); n <= 200; n += 5 {
			now += 250 * time.Millisecond
			take(n)
			take(n)
			take(5)
		}
		if got != 40 {
			t.Fatalf("slot %d: delivered %d of 40 frames", x, got)
		}
		if share, ok := p.loss.share(now); !x.relay() && (!ok || share < 70) {
			t.Fatalf("share = %d%%, %t with four of five frames lost", share, ok)
		}
		now += time.Minute
		got = 0
		for n := uint64(1001); n < 1201; n += 4 {
			now += 100 * time.Millisecond
			for _, k := range []uint64{n + 3, n + 1, n, n + 2} {
				take(k)
			}
		}
		if share, ok := p.loss.share(now); got != 200 || !x.relay() && (!ok || share > 2) {
			t.Fatalf("slot %d: delivered %d of 200, share = %d%%, %t with every frame there, out of order", x, got, share, ok)
		}
	}
}

func TestWindow(t *testing.T) {
	var w window
	seen := map[uint64]bool{}
	rng := rand.New(rand.NewPCG(1, 2))
	top := uint64(1)
	for range 200000 {
		if rng.IntN(1000) == 0 {
			top += rng.Uint64N(3 * windowBits)
		}
		n := top + rng.Uint64N(200)
		if back := rng.Uint64N(windowBits + 500); rng.IntN(3) == 0 && back < n {
			n -= back
		}
		high := w.top
		first := w.first(n)
		if first && seen[n] {
			t.Fatalf("%d passed twice", n)
		}
		if !first && !seen[n] && n+windowBits-64 > high {
			t.Fatalf("%d, new, was refused at %d", n, high)
		}
		if first {
			seen[n] = true
		}
		top = max(top, n)
	}
}

// Only the peer proves a route: a broker that opens a socket for every dial
// must not keep a dead lease alive, nor its commands waiting.
func TestABrokerAloneIsNotHeard(t *testing.T) {
	caller, host := testKeys(t)
	now := time.Second
	clock := func() time.Duration { return now }
	type dial struct {
		c Class
		n uint64
	}
	var dials []dial
	a := New(Config{Caller: true, Mode: Auto, Keys: caller, Now: clock,
		Dial: func(c Class, n uint64) func() { dials = append(dials, dial{c, n}); return func() {} }})
	b := New(Config{Mode: Auto, Keys: host, Now: clock, Dial: func(Class, uint64) func() { return func() {} }})
	la, lb := newPipe(), newPipe()
	if err := errors.Join(a.AddUDP(Direct, la), b.AddUDP(Direct, lb)); err != nil {
		t.Fatal(err)
	}
	a.Open(1)
	a.Receive(Direct, la, lb.frames[0], nil)
	last := now
	opened := 0
	for now < last+130*time.Second {
		now += 20 * time.Millisecond
		a.Tick()
		for _, d := range dials {
			if a.RoomOpened(d.c, d.n, newPipe()) {
				opened++
			}
		}
		dials = nil
		if un, want := a.Unheard(), now-last; un < want-time.Second || un > want+time.Second {
			t.Fatalf("Unheard = %v, %v after the peer's last frame and %d opened sockets", un, want, opened)
		}
	}
	if opened < 10 {
		t.Fatalf("only %d sockets opened", opened)
	}
}
