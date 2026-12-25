package route

import (
	"testing"
	"time"
)

// While a lease that began in the room is being made, a direct route serves as
// soon as it answers. Once the lease is made, it first shows a clean second.
func TestDirectServesAtOnceUntilTheLeaseIsMade(t *testing.T) {
	for _, tc := range []struct {
		begun bool
		after time.Duration // when it must not serve yet
		by    time.Duration
	}{
		{false, 0, 100 * ms},
		{true, 900 * ms, 1500 * ms},
	} {
		s := newSim(t, 1, Auto, 40*ms, 400*ms)
		for _, e := range s.side {
			e.sel.begun = tc.begun
			e.sel.UseRoom()
		}
		s.run(2 * time.Second)
		serving := func() [2]Kind {
			return [2]Kind{s.side[0].sel.Status().Serving, s.side[1].sel.Status().Serving}
		}
		if got := serving(); got != [2]Kind{Relay, Relay} {
			t.Fatalf("begun %v: %v before a direct route\n%s", tc.begun, got, s.trace())
		}
		s.direct(Direct)
		s.run(tc.after)
		if got := serving(); got[0] != Relay {
			t.Errorf("begun %v: %v after %v", tc.begun, got, tc.after)
		}
		s.run(tc.by - tc.after)
		if got := serving(); got != [2]Kind{Direct, Direct} {
			t.Errorf("begun %v: %v after %v\n%s", tc.begun, got, tc.by, s.trace())
		}
	}
}

// A bulk packet of a handshake never waits for company; one of a lease that is
// made waits 10 ms at most.
func TestBulkWaitsForCompanyOnlyOnceTheLeaseIsMade(t *testing.T) {
	_, keys := testKeys(t)
	now := time.Second
	dials := map[Class]uint64{}
	s := New(Config{Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return now },
		Dial: func(c Class, n uint64) Dialing { dials[c] = n; return Dialing{Cancel: func() {}} }})
	everyClass(s)
	s.Tick()
	for c := range Class(Classes) {
		if !s.RoomOpened(c, dials[c], newPipe()) {
			t.Fatalf("no socket for %v", c)
		}
	}
	next := func() []byte { s.mu.Lock(); defer s.mu.Unlock(); return s.message(Bulk, now) }
	if next() == nil {
		t.Fatal("a new socket says nothing")
	}
	send := func() {
		if err := s.Send(Bulk, make([]byte, 100)); err != nil {
			t.Fatal(err)
		}
	}
	send()
	if next() == nil {
		t.Error("a packet of the handshake waits")
	}
	made(s)
	send()
	if next() != nil {
		t.Error("a small packet of the lease went out alone")
	}
	now += bulkLinger
	if next() == nil {
		t.Error("it waits longer than 10 ms")
	}
}

// The news that the peer came into the room arrives beside the handshake. It
// drops nothing that waits for the socket: a connection that is not made yet
// cannot be told to send it again.
func TestTheHandshakeOutlivesNewsOfThePeer(t *testing.T) {
	for _, begun := range []bool{false, true} {
		callerKeys, hostKeys := testKeys(t)
		now := time.Second
		var told int
		side := func(caller bool, keys *Keys) *Selector {
			dials := map[Class]uint64{}
			s := New(Config{Caller: caller, Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return now },
				Dial:        func(c Class, n uint64) Dialing { dials[c] = n; return Dialing{Cancel: func() {}} },
				PathChanged: func(Class, int64) { told++ }})
			everyClass(s)
			s.Tick()
			for c := range Class(Classes) {
				if !s.RoomOpened(c, dials[c], newPipe()) {
					t.Fatalf("no socket for %v", c)
				}
			}
			if begun {
				made(s)
			}
			return s
		}
		caller, host := side(true, callerKeys), side(false, hostKeys)
		ping := caller.message(Interactive, now)
		if err := host.Send(Picture, make([]byte, 1200)); err != nil {
			t.Fatal(err)
		}
		told = 0
		host.ReceiveRoom(Interactive, host.probes[slotRelay].link, ping, func(Class, []byte) {})
		if told == 0 {
			t.Fatal("the ping brought no news")
		}
		if got, want := len(host.lanes[Picture].queue), map[bool]int{false: 1, true: 0}[begun]; got != want {
			t.Errorf("begun %v: %d packets wait, want %d", begun, got, want)
		}
	}
}

// Nobody waits for the next tick once the room is let in, under forced relay
// no more than in auto mode.
func TestLettingTheRoomInDialsItAtOnce(t *testing.T) {
	for mode, want := range map[Mode]int{RelayOnly: 1, Auto: 1, DirectOnly: 0} {
		keys, _ := testKeys(t)
		dials := 0
		s := New(Config{Caller: true, Mode: mode, Keys: keys, Now: func() time.Duration { return time.Second },
			Dial:        func(Class, uint64) Dialing { dials++; return Dialing{Cancel: func() {}} },
			PathChanged: func(Class, int64) {}})
		s.UseRoom()
		if dials != want {
			t.Errorf("mode %v: %d sockets dialed, want %d", mode, dials, want)
		}
	}
}

// A UDP route that nobody found to work carries nothing. To hear the peer on it
// does not tell that the peer is in the room, where the packets go.
func TestAHopeDoesNotMeetThePeer(t *testing.T) {
	s := newSim(t, 1, Auto, 40*ms, 400*ms)
	s.udpCut[0] = true // the Host hears nothing
	s.hope([2]time.Duration{})
	s.side[0].sel.UseRoom() // the Host is not there yet
	s.run(2 * time.Second)
	if p := &s.side[0].sel.probes[Direct]; !p.hope || p.heard <= p.opened {
		t.Fatalf("the Caller heard nothing on the hope\n%s", s.trace())
	}
	if st := s.side[0].sel.Status(); st.Met || !st.Blind {
		t.Errorf("met %v, blind %v while the Host is not in the room\n%s", st.Met, st.Blind, s.trace())
	}
	s.side[1].sel.UseRoom()
	s.run(2 * time.Second)
	if st := s.side[0].sel.Status(); !st.Met {
		t.Errorf("met %v with the Host in the room\n%s", st.Met, s.trace())
	}
}

// The peer leaves the room while the lease is being made: what waits for a
// socket there waits for the next one, as after any other change.
func TestTheHandshakeOutlivesTheRoomThatIsLeft(t *testing.T) {
	for _, begun := range []bool{false, true} {
		keys, _ := testKeys(t)
		now := time.Second
		dials := map[Class]uint64{}
		s := New(Config{Caller: true, Mode: RelayOnly, Keys: keys, Now: func() time.Duration { return now },
			Dial:        func(c Class, n uint64) Dialing { dials[c] = n; return Dialing{Cancel: func() {}} },
			PathChanged: func(Class, int64) {}})
		everyClass(s)
		s.Tick()
		for c := range Class(Classes) {
			if !s.RoomOpened(c, dials[c], newPipe()) {
				t.Fatalf("no socket for %v", c)
			}
		}
		if err := s.Send(Picture, make([]byte, 1200)); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		if len(s.lanes[Picture].queue) != 1 {
			t.Fatal("nothing waits for the socket")
		}
		s.lanes[Picture].made, s.cfg.Mode = begun, Auto
		s.choice, s.want, s.bad = Direct, false, never // this side serves elsewhere
		s.peerSeen, s.peer.serving = true, Direct      // and so does the peer
		s.dialRoom(now)
		left, queued := s.probes[laneSlot(Picture)].link == nil, len(s.lanes[Picture].queue)
		s.mu.Unlock()
		if want := map[bool]int{false: 1, true: 0}[begun]; !left || queued != want {
			t.Errorf("begun %v: left the room %v, %d packets wait, want %d", begun, left, queued, want)
		}
	}
}

// While a lease is being made, the first large packet on a room socket may come
// 1.4 s late, and all behind it (relayproto.LargePacket). A socket that answered
// before is not replaced for that: on the next one it would begin anew. One that
// stays silent is, and so is a silent one of a lease that was made.
func TestAStallInTheHandshakeReplacesNoRoomSocket(t *testing.T) {
	for _, c := range []struct {
		name  string
		begun bool
		stall time.Duration
		again bool
	}{
		{"a stall in the handshake", false, 1400 * ms, false},
		{"a dead way in the handshake", false, 10 * time.Second, true},
		{"a stall in the lease", true, 1400 * ms, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSim(t, 1, RelayOnly, 2*ms, 200*ms)
			for _, e := range s.side {
				e.sel.begun = c.begun
				e.sel.UseRoom()
			}
			s.command(time.Hour) // somebody waits for answers, as a handshake does
			s.run(s.dialTime + 400*ms)
			for _, e := range s.side {
				if !e.sel.probes[laneSlot(Interactive)].answered {
					t.Fatalf("no answer before the stall\n%s", s.trace())
				}
			}
			dials := s.dials
			s.stalled = s.now + c.stall
			s.run(6 * time.Second)
			if again := s.dials > dials; again != c.again {
				t.Errorf("dialed again: %v, want %v\n%s", again, c.again, s.trace())
			}
		})
	}
}
