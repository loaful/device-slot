package route

import (
	"bytes"
	"errors"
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
	caller.putHeader(b, 0, want, b[headerBytes:])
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
