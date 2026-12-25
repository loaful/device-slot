package leaseconn

import (
	"bytes"
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// lateRoom opens the socket of one class only after until is closed, and
// tells what comes in on it.
type lateRoom struct {
	Room
	class route.Class
	until chan struct{}
	in    func([]byte)
}

func (r *lateRoom) Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing {
	if c != r.class {
		return r.Room.Dial(sel, c, n, deliver)
	}
	go func() {
		<-r.until
		r.Room.Dial(sel, c, n, func(k route.Class, b []byte) {
			r.in(b)
			deliver(k, b)
		})
	}()
	return route.Dialing{Cancel: func() {}}
}

// The broker drops what arrives before the peer's socket does, and QUIC sends
// a lost first flight again only after hundreds of milliseconds, in a new
// packet. Whichever side comes into the room second, and however
// late, the Host begins on the flight the Caller sent first, not on QUIC's
// repetition of it.
func TestNoStartWaitsForARepeatedFirstFlight(t *testing.T) {
	t.Parallel()
	// QUIC repeats after 0.2, 0.6 and 1.4 s: each delay ends well before the
	// next time.
	for _, tc := range []struct {
		name  string
		late  string
		after time.Duration // the Host: the Caller's first packet
	}{
		{"caller late", "caller", 250 * time.Millisecond},
		{"host just late", "host", 5 * time.Millisecond},
		{"host late", "host", 250 * time.Millisecond},
		{"host later than every copy", "host", 1800 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if first, ok := startsOnFirstFlight(t, tc.late, tc.after); !ok {
				t.Errorf("the Host began on a packet of %d bytes that is not of the first flight", len(first))
			}
		})
	}
}

// startsOnFirstFlight makes a lease whose late side comes into the room
// after so long, and reports the first packet that the Host got there and
// whether it is one of the Caller's first flight.
func startsOnFirstFlight(t *testing.T, lateSide string, after time.Duration) ([]byte, bool) {
	t.Helper()
	var (
		mu    sync.Mutex
		f     *flight // the Caller's
		first []byte  // that the Host got
	)
	now := make(chan struct{})
	close(now)
	late := make(chan struct{})
	open := func() { time.AfterFunc(after, func() { close(late) }) }
	untilCaller, untilHost := now, late
	if lateSide == "caller" {
		untilCaller, untilHost = late, now
		open()
	}
	p := newPair(t, lend.TransportRelay, func(cfg *Config) {
		if cfg.Caller {
			cfg.Room = &lateRoom{cfg.Room, route.Interactive, untilCaller, func([]byte) {}}
			return
		}
		cfg.Room = &lateRoom{cfg.Room, route.Interactive, untilHost, func(b []byte) {
			mu.Lock()
			defer mu.Unlock()
			if first == nil {
				first = bytes.Clone(b)
			}
		}}
	})
	pc := p.caller.lanes[route.Interactive].pc
	send := pc.send
	pc.send = func(c route.Class, b []byte) error {
		mu.Lock()
		if f == nil {
			f = pc.flight.Load()
			if lateSide == "host" {
				open()
			}
		}
		mu.Unlock()
		return send(c, b)
	}
	p.caller.UseRoom()
	p.host.UseRoom()
	p.connect(t)
	mu.Lock()
	defer mu.Unlock()
	return first, f != nil && f.has(first)
}

func (f *flight) has(b []byte) bool {
	return slices.ContainsFunc(f.sent(), func(p []byte) bool { return bytes.Equal(p, b) })
}

// QUIC's own repetition goes between two copies and is as large as one. Until
// the Host is heard nothing but the first flight is sent, so whenever the Host
// comes in, it begins on that.
func TestOnlyTheFirstFlightIsSentUntilTheHostIsHeard(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportRelay, nil)
	_ = p.host.Close() // it would come into the room by itself
	var (
		mu          sync.Mutex
		sent, other int
	)
	pc := p.caller.lanes[route.Interactive].pc
	send := pc.send
	pc.send = func(c route.Class, b []byte) error {
		mu.Lock()
		if f := pc.flight.Load(); f != nil && f.has(b) {
			sent++
		} else {
			other++
		}
		mu.Unlock()
		return send(c, b)
	}
	p.caller.UseRoom()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second) // QUIC repeats after 0.2 and 0.6 s
	defer cancel()
	if err := p.caller.Handshake(ctx); err == nil {
		t.Fatal("a lease without a Host")
	}
	mu.Lock()
	defer mu.Unlock()
	if sent == 0 || other != 0 {
		t.Errorf("%d packets of the first flight and %d others before the Host was heard", sent, other)
	}
}

// A busy machine may take longer to write the first packet than QUIC takes to
// repeat it: it is still the first flight, and its copies follow it. What
// comes well after it is QUIC's repetition, and is not sent.
func TestAFirstPacketWrittenLateIsSentAndRepeated(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportRelay, nil)
	_ = p.host.Close() // it would come into the room by itself
	pc := p.caller.lanes[route.Interactive].pc
	sent := make(chan []byte, 2*flightCopies)
	pc.send = func(_ route.Class, b []byte) error {
		sent <- bytes.Clone(b)
		return nil
	}
	defer p.caller.repeatFlight()()
	time.Sleep(flightWritten + 50*time.Millisecond)
	first := []byte("first")
	if _, err := pc.WriteTo(first, nil); err != nil {
		t.Fatal(err)
	}
	for _, what := range []string{"the packet itself", "a copy of it"} {
		select {
		case b := <-sent:
			if !bytes.Equal(b, first) {
				t.Fatalf("%q was sent, not %s", b, what)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s was not sent", what)
		}
	}
	time.Sleep(flightWritten)
	if _, err := pc.WriteTo([]byte("again"), nil); err != nil {
		t.Fatal(err)
	}
	for end := time.After(2 * flightEvery); ; {
		select {
		case b := <-sent:
			if !bytes.Equal(b, first) {
				t.Fatalf("%q was sent before the Host was heard", b)
			}
		case <-end:
			return
		}
	}
}

// A lease may connect before its terms are there. It is no lease before both
// sides have them: a Caller that has its own waits for the Host's answer.
func TestBeginMakesNoLeaseBeforeTheTerms(t *testing.T) {
	t.Parallel()
	var (
		terms lend.LeaseTerms
		links atomic.Int32
	)
	p := newPair(t, lend.TransportRelay, func(cfg *Config) {
		terms = cfg.LeaseTerms
		cfg.PeerKey, cfg.LeaseTerms = pinned(terms.Ticket, cfg.Caller), lend.LeaseTerms{}
	})
	for _, c := range []*Conn{p.caller, p.host} {
		c.Begin()
		c.Begin() // once
	}
	for _, c := range []*Conn{p.caller, p.host} {
		select {
		case <-c.connected:
		case <-time.After(hang):
			t.Fatal("the connections wait for the terms")
		}
		if c.connectErr != nil {
			t.Fatal(c.connectErr)
		}
	}
	other := *terms.Ticket
	other.HostPubKey, other.CallerIDPub = other.CallerIDPub, other.HostPubKey
	if err := p.host.Grant(lend.LeaseTerms{Ticket: &other}); err == nil {
		t.Fatal("the Host took terms for another Caller")
	}
	if err := p.caller.Grant(terms); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hang)
	defer cancel()
	callerErr := make(chan error, 1)
	go func() { callerErr <- p.caller.Handshake(ctx) }()
	select {
	case err := <-callerErr:
		t.Fatalf("the Caller has a lease (%v) without the Host's terms", err)
	case <-time.After(200 * time.Millisecond):
	}
	terms.OnLink = func(lend.LinkStatus) { links.Add(1) }
	if err := p.host.Grant(terms); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(hang); links.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("nobody told the Host's side of the route that serves")
		}
	}
	if err := p.host.Grant(terms); err == nil {
		t.Error("the terms changed")
	}
	if err := p.host.Handshake(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-callerErr; err != nil {
		t.Fatal(err)
	}
}

// The channel that a claim has open carries the first flight of each side. The
// Caller has its connection before the room has a socket, and the lease is there
// a round trip after it has one.
func TestAFirstFlightNeedsNoRoom(t *testing.T) {
	t.Parallel()
	until := make(chan struct{})
	p := newPair(t, lend.TransportRelay, func(cfg *Config) {
		cfg.Room = &lateRoom{cfg.Room, route.Interactive, until, func([]byte) {}}
	})
	p.caller.Begin()
	p.host.Begin()
	first := p.caller.FirstFlight()
	if len(first) == 0 {
		t.Fatal("the Caller has no first flight")
	}
	p.host.TakeFlight(first)
	answer := p.host.FirstFlight()
	if len(answer) == 0 {
		t.Fatal("the Host has no answer to it")
	}
	p.caller.TakeFlight([][]byte{[]byte("not a packet of QUIC")}) // costs nothing
	p.caller.TakeFlight(answer)
	select {
	case <-p.caller.connected:
		if p.caller.connectErr != nil {
			t.Fatal(p.caller.connectErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the Caller waits for the room")
	}
	if st := p.caller.LinkStatus(); st.Path != "" {
		t.Fatalf("status = %+v before there was a socket", st)
	}
	close(until)
	p.connect(t)
}

// Without its terms a lease can only end.
func TestALeaseWithoutTermsEnds(t *testing.T) {
	t.Parallel()
	var ticket *tunnel.Ticket
	p := newPair(t, lend.TransportRelay, func(cfg *Config) {
		ticket = cfg.Ticket
		cfg.PeerKey, cfg.LeaseTerms = pinned(cfg.Ticket, cfg.Caller), lend.LeaseTerms{}
	})
	p.caller.Begin()
	if err := p.caller.Handshake(context.Background()); err == nil {
		t.Fatal("a handshake without terms succeeded")
	}
	p.host.Begin()
	if err := p.host.CloseDataLane(); err != nil {
		t.Fatal(err)
	}
	if err := p.host.Grant(lend.LeaseTerms{Ticket: ticket}); err == nil {
		t.Fatal("a lease whose access is over took terms")
	}
	if err := p.host.Close(); err != nil {
		t.Fatal(err)
	}
	p.host.Begin() // after the end: nothing
	if err := p.host.Grant(lend.LeaseTerms{Ticket: ticket}); err == nil {
		t.Fatal("an ended lease took terms")
	}
}

// The first bulk stream and the first group of a picture wait for no socket of
// their own: their connections begin on the interactive one, and each moves to
// its own when both sides have it.
func TestALaterConnectionBeginsOnTheSocketThereIs(t *testing.T) {
	t.Parallel()
	until := make(chan struct{})
	rooms := map[route.Class]*atomic.Int32{route.Picture: {}, route.Bulk: {}}
	p := newPair(t, lend.TransportRelay, func(cfg *Config) {
		if !cfg.Caller {
			for k, n := range rooms {
				cfg.Room = &lateRoom{cfg.Room, k, until, func([]byte) { n.Add(1) }}
			}
		}
	})
	const delay = 25 * time.Millisecond // a round trip of the lease crosses four
	p.net.delay.Store(int64(delay))
	p.caller.UseRoom()
	p.host.UseRoom()
	p.connect(t)
	start := time.Now()
	p.everyLane(t)
	promised(t, "two connections", time.Since(start), 2*4*delay+150*time.Millisecond)
	go echo(p.host)
	st, err := p.caller.OpenStream(t.Context(), route.Bulk)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	say := func() {
		t.Helper()
		if _, err := st.Write(make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(st, make([]byte, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	say()
	if n := rooms[route.Bulk].Load(); n != 0 {
		t.Fatalf("%d messages on a socket that is not open", n)
	}
	close(until)
	eventually(t, "bulk goes on its own socket", 10*time.Second, func() bool { say(); return rooms[route.Bulk].Load() > 0 })
	if s := p.caller.LinkStatus(); s.Reconnects != 0 || s.Switches != 0 {
		t.Errorf("status = %+v, want the route it had", s)
	}
}

// A lease that runs commands alone opens one socket on each side.
func TestALeaseOpensTheSocketsItNeeds(t *testing.T) {
	t.Parallel()
	var dials atomic.Int32
	p := newPair(t, lend.TransportRelay, func(cfg *Config) { cfg.Room = &countingRoom{cfg.Room, &dials} })
	p.caller.UseRoom()
	p.host.UseRoom()
	p.connect(t)
	go echo(p.host)
	st, err := p.caller.OpenStream(t.Context(), route.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(st, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := dials.Load(); n != 2 {
		t.Errorf("%d sockets for a command, want one on each side", n)
	}
	p.everyLane(t)
	eventually(t, "every connection has its sockets", 10*time.Second, func() bool { return dials.Load() == 2*route.Classes })
}

type countingRoom struct {
	Room
	n *atomic.Int32
}

func (r *countingRoom) Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing {
	r.n.Add(1)
	return r.Room.Dial(sel, c, n, deliver)
}

// On a way that loses full TCP segments, the first large packet of every
// connection comes 1.4 s late, and all behind it. Both sides go through that at
// the same time, not one after the other.
func TestAStartWaitsOnceForLostLargePackets(t *testing.T) {
	t.Parallel()
	const held = 1400 * time.Millisecond
	var took time.Duration
	for range 3 { // a busy machine may pass a ping on together with a large packet
		p := newPair(t, lend.TransportRelay, nil)
		p.net.delay.Store(int64(40 * time.Millisecond))
		p.net.large.Store(int64(held))
		start := time.Now()
		p.caller.UseRoom()
		p.host.UseRoom()
		p.connect(t)
		if took = time.Since(start); took < 2*held {
			return
		}
	}
	t.Errorf("the lease took %v: it waited for %v more than once", took, held)
}
