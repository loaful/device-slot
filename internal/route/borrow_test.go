package route

import (
	"testing"
	"time"
)

// borrowed is a lease in the room whose Host counts the packets it gets.
func borrowed(t *testing.T, roomRTT time.Duration) (s *sim, got *[Classes]int) {
	s = newSim(t, 1, RelayOnly, 2*ms, roomRTT)
	got = new([Classes]int)
	s.side[1].noise = func(c Class) { got[c]++ }
	s.run(3 * time.Second)
	for i := range s.side {
		if s.seat[i][Interactive] == nil || s.seat[i][Picture] != nil || s.seat[i][Bulk] != nil {
			t.Fatalf("want the interactive socket alone\n%s", s.trace())
		}
	}
	return s, got
}

// The first packet of a class travels on the interactive socket: it waits for
// no socket of its own. From then on both sides get one, and the class moves
// there without starting its connection over or losing a packet.
func TestAClassBeginsOnTheInteractiveSocket(t *testing.T) {
	for _, c := range []Class{Picture, Bulk} {
		s, got := borrowed(t, 400*ms)
		reset := s.side[0].reset
		s.side[0].offer(c)
		s.run(250 * ms) // half a round trip
		if got[c] != 1 {
			t.Fatalf("%v: %d packets arrived before there was a socket, want 1\n%s", c, got[c], s.trace())
		}
		sent := 1
		for range 60 {
			s.side[0].offer(c)
			sent++
			s.run(50 * ms)
		}
		s.run(time.Second)
		if got[c] != sent {
			t.Errorf("%v: %d of %d packets arrived", c, got[c], sent)
		}
		for i, e := range s.side {
			if s.seat[i][c] == nil || e.sel.via[c] != int(laneSlot(c)) {
				t.Errorf("%v: side %d does not use a socket of its own\n%s", c, i, s.trace())
			}
		}
		if s.side[0].reset != reset {
			t.Errorf("%v: the connection started over on its way to its own socket", c)
		}
		if other := Picture + Bulk - c; s.seat[0][other] != nil || s.seat[1][other] != nil {
			t.Errorf("%v: a socket for %v, which nobody used", c, other)
		}
	}
}

// Without a socket of its own a class takes only so much of the interactive
// one, and what is interactive goes first.
func TestABorrowedSocketServesItsOwnClassFirst(t *testing.T) {
	_, keys := testKeys(t)
	now := time.Second
	dials := map[Class]uint64{}
	s := New(Config{Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return now },
		Dial: func(c Class, n uint64) Dialing { dials[c] = n; return Dialing{Cancel: func() {}} }})
	made(s)
	s.Tick()
	if len(dials) != 1 || !s.RoomOpened(Interactive, dials[Interactive], newPipe()) {
		t.Fatalf("dials %v, want the interactive one alone", dials)
	}
	next := func() []byte { s.mu.Lock(); defer s.mu.Unlock(); return s.message(Interactive, now) }
	next()           // the ping of a new socket
	fill := func() { // the test has one goroutine, and a full queue blocks
		for s.lanes[Bulk].bytes+1200 < queueLimit {
			if err := s.Send(Bulk, make([]byte, 1200)); err != nil {
				t.Fatal(err)
			}
		}
	}
	fill()
	if _, ok := dials[Bulk]; !ok {
		t.Fatal("a bulk packet asked for no socket")
	}
	if err := s.Send(Interactive, make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.probes[slotRelay].heard = now // the peer is there
	s.mu.Unlock()
	now += 20 * ms // whatever waits for company has waited
	if b := next(); len(b) == 0 || len(b) > 1000 {
		t.Fatalf("a message of %d bytes first, want the interactive packet", len(b))
	}
	taken := 0
	for b := next(); b != nil; b = next() {
		taken += len(b)
		fill()
		now += 20 * ms
	}
	if taken > borrowLimit || taken < borrowLimit-headerBytes-2-1200 {
		t.Errorf("bulk took %d bytes of the interactive socket, want at most %d and no packet less", taken, borrowLimit)
	}
	if s.lanes[Bulk].bytes == 0 {
		t.Error("what did not fit is gone")
	}
}

// That the peer had a socket for a class in an earlier stay says nothing about
// this one: a class borrows again until the peer is there again.
func TestAnEarlierStayMakesNoPeerThere(t *testing.T) {
	s := newSim(t, 1, Auto, 2*ms, 100*ms)
	s.direct(Direct)
	s.run(3 * time.Second)
	for stay := range 2 {
		s.udpCut = [2]bool{true, true}
		for range 100 {
			s.side[0].offer(Bulk)
			s.run(50 * ms)
		}
		for i, e := range s.side {
			if p := &e.sel.probes[laneSlot(Bulk)]; p.link == nil || !p.there || e.sel.inRoom(Bulk) != int(laneSlot(Bulk)) {
				t.Fatalf("stay %d: side %d has no bulk socket of its own\n%s", stay, i, s.trace())
			}
		}
		s.udpCut = [2]bool{}
		s.run(30 * time.Second)
		for i, e := range s.side {
			if p := &e.sel.probes[laneSlot(Bulk)]; p.link != nil || p.there {
				t.Fatalf("stay %d: side %d is out of the room: %t, and holds the peer to be there: %t\n%s", stay, i, p.link == nil, p.there, s.trace())
			}
		}
	}
}
