package route

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"
)

const ms = time.Millisecond

// sim runs both sides of one lease in simulated time: the real selectors over
// a model of a UDP path and of the broker's room.
type sim struct {
	t    *testing.T
	rnd  *rand.Rand
	now  time.Duration
	q    events
	n    int
	side [2]*simSide // Caller, Host

	udpRTT, roomRTT time.Duration
	loss            float64 // of a UDP frame
	udpCut          [2]bool // by sender
	roomCut         [2]bool // by side: its network to the broker is gone
	stalled         time.Duration
	roomRate        int // bytes a second and direction, shared by its busy lanes; 0 is no limit
	roomBuffer      int // bytes a room socket and its path hold before the sender blocks
	dialTime        time.Duration
	seat            [2][Classes]*simSock
	dials, sends    int
	udpCalls        int
	addrs           int // given out so far
	doneCmds        int
}

type simSide struct {
	s     *sim
	i     int
	sel   *Selector
	off   time.Duration // its clock's offset
	tick  time.Duration
	udp   *simUDP
	ev    []Event
	reset [Classes]int
	cmds  map[uint32]*simCmd
	fell  int
	noise func(Class)
	again func(Class)   // what QUIC does when told PathChanged
	awake time.Duration // it does not run before
}

type simCmd struct {
	id    uint32
	lasts time.Duration
	host  int // 0 unseen, 1 runs, 2 done
	done  bool
	next  time.Duration
}

type event struct {
	at time.Duration
	n  int
	do func()
}
type events []event

func (e events) Len() int { return len(e) }
func (e events) Less(i, j int) bool {
	return e[i].at < e[j].at || e[i].at == e[j].at && e[i].n < e[j].n
}
func (e events) Swap(i, j int) { e[i], e[j] = e[j], e[i] }
func (e *events) Push(x any)   { *e = append(*e, x.(event)) }
func (e *events) Pop() any     { x := (*e)[len(*e)-1]; *e = (*e)[:len(*e)-1]; return x }

// A Host that cannot follow the Caller's choice yet follows it as soon as it
// can: the choice is stated in every ping, not once.
func TestSelectorFollowsAChoiceThatComesEarly(t *testing.T) {
	s := newSim(t, 1, Auto, 2*ms, 400*ms)
	s.direct(TURN)
	s.run(2 * time.Second)
	caller, host := s.side[0], s.side[1]
	a, b := s.wire(Direct)
	_ = caller.sel.AddUDP(Direct, a)
	caller.sel.mu.Lock()
	caller.sel.move(caller.sel.cfg.Now(), Direct, false)
	caller.sel.mu.Unlock()
	s.run(200 * ms)
	if got := host.sel.Status().Serving; got != TURN {
		t.Fatalf("host serves %v without a direct route", got)
	}
	_ = host.sel.AddUDP(Direct, b)
	s.run(3 * time.Second)
	if c, h := caller.sel.Status().Serving, host.sel.Status().Serving; c != Direct || h != Direct {
		t.Fatalf("caller serves %v, host %v\n%s", c, h, s.trace())
	}
}

func (s *sim) at(d time.Duration, do func()) {
	s.n++
	heap.Push(&s.q, event{s.now + d, s.n, do})
}

// simUDP is one side's end of the UDP path. It has one address at a time, or
// none (0), and knows the peer's by what the lease told it.
type simUDP struct {
	from *simSide
	peer *simUDP
	kind Kind
	gone bool

	addr    int
	to      int // the peer's address that is settled
	seeking bool
	known   []int
	spy     func(from, to int, b []byte) // sees every frame this end sends
}

type simWay struct {
	peer  int
	known bool
}

func (w simWay) Known() bool { return w.known }

func (l *simUDP) Send(b []byte) error {
	if l.seeking {
		return nil
	}
	return l.sendTo(l.to, b)
}

func (l *simUDP) Ask(b []byte) error {
	if !l.seeking {
		return l.sendTo(l.to, b)
	}
	for _, a := range l.known {
		_ = l.sendTo(a, b)
	}
	return nil
}

func (l *simUDP) Answer(w Way, b []byte) error { return l.sendTo(w.(simWay).peer, b) }

func (l *simUDP) Seek() { l.seeking = true }

func (l *simUDP) Settle(w Way) bool {
	l.seeking = false
	if w, ok := w.(simWay); ok {
		l.to = w.peer
		if !slices.Contains(l.known, w.peer) {
			l.known = append(l.known, w.peer)
		}
	}
	return true
}

// arrive hands the side a frame that came from address from.
func (l *simUDP) arrive(from int, b []byte) {
	var w Way
	if l.seeking || from != l.to {
		w = simWay{from, slices.Contains(l.known, from)}
	}
	l.from.sel.Receive(l.kind, l, w, b, l.from.deliver)
}

// move gives side i a new address, or none; it notices after a while.
func (s *sim) move(i int, notice time.Duration, none bool) {
	l := s.side[i].udp
	s.addrs++
	l.addr = s.addrs
	if none {
		l.addr = 0
	}
	addr := l.addr
	s.at(notice, func() {
		if l.addr == addr {
			l.from.sel.AddressChanged()
		}
	})
}

func (l *simUDP) sendTo(dst int, b []byte) error {
	s, src := l.from.s, l.addr
	if src == 0 {
		return nil
	}
	if l.spy != nil {
		l.spy(src, dst, b)
	}
	s.udpCalls++
	if l.gone || s.udpCut[l.from.i] || s.rnd.Float64() < s.loss {
		return nil
	}
	b = append([]byte(nil), b...)
	var arrive func()
	arrive = func() {
		if to := l.peer.from; s.now < to.awake {
			s.at(to.awake-s.now+ms, arrive) // the socket keeps it; the clock wakes first
		} else if !l.peer.gone && l.peer.addr == dst {
			l.peer.arrive(src, b)
		}
	}
	s.at(s.udpRTT/2, arrive)
	return nil
}
func (l *simUDP) Close() error { l.gone = true; return nil }

// simSock is one side's room socket. dead drops what it sends (0) or gets (1).
type simSock struct {
	from  *simSide
	c     Class
	gone  bool
	dead  [2]bool
	lastU time.Duration
	busy  time.Duration // until when its bytes are on the wire
}

// full reports that the socket's buffers are full, so its writer blocks.
func (l *simSock) full() bool {
	s := l.from.s
	return s.roomRate > 0 && l.busy-s.now > time.Duration(float64(s.roomBuffer)/float64(s.roomRate)*float64(time.Second))
}

func (l *simSock) Send([]byte) error { return nil }
func (l *simSock) Close() error {
	l.gone = true
	s := l.from.s
	s.at(s.roomRTT/4, func() {
		if s.seat[l.from.i][l.c] == l {
			s.seat[l.from.i][l.c] = nil
		}
	})
	return nil
}

func (l *simSock) carry(b []byte) {
	s := l.from.s
	if l.gone || l.dead[0] || s.roomCut[l.from.i] {
		return
	}
	if s.roomRate > 0 {
		busy := 1
		for c, o := range s.seat[l.from.i] {
			if o != nil && Class(c) != l.c && o.busy > s.now {
				busy++
			}
		}
		l.busy = max(l.busy, s.now) + time.Duration(float64(len(b)*busy)/float64(s.roomRate)*float64(time.Second))
	}
	at := max(s.now, l.busy) + s.roomRTT/2
	at = max(at, l.lastU, s.stalled)
	l.lastU = at
	s.at(at-s.now, func() {
		p := s.seat[1-l.from.i][l.c]
		if p == nil || p.gone || p.dead[1] || s.roomCut[p.from.i] {
			return
		}
		p.from.sel.ReceiveRoom(l.c, p, b, p.from.deliver)
	})
}

func newSim(t *testing.T, seed int64, mode Mode, udpRTT, roomRTT time.Duration) *sim {
	s := &sim{t: t, rnd: rand.New(rand.NewSource(seed)), udpRTT: udpRTT, roomRTT: roomRTT, dialTime: 560 * ms, stalled: never}
	secret := make([]byte, 32)
	s.rnd.Read(secret)
	for i := range s.side {
		e := &simSide{s: s, i: i, off: time.Duration(s.rnd.Intn(1e9)), tick: time.Duration(s.rnd.Intn(10)) * ms, cmds: map[uint32]*simCmd{}}
		keys, err := DeriveKeys(secret, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		e.sel = New(Config{
			Caller: i == 0, Mode: mode, Keys: keys,
			Now: func() time.Duration { return s.now + e.off },
			PathChanged: func(c Class, _ int64) {
				e.reset[c]++
				if e.again != nil {
					s.at(0, func() { e.again(c) })
				}
			},
			PictureFell: func() { e.fell++ },
			Observe: func(ev Event) {
				ev.At -= e.off
				e.ev = append(e.ev, ev)
			},
			Dial: e.dial,
		})
		made(e.sel)
		s.side[i] = e
	}
	return s
}

// made says that the lease and all of its connections are there.
func made(s *Selector) {
	s.Begun()
	s.Made(Picture)
	s.Made(Bulk)
}

// everyClass makes s hold a room socket for every class, and says that the peer
// had them in an earlier stay.
func everyClass(s *Selector) {
	for c := range Class(Classes) {
		s.lanes[c].used, s.probes[laneSlot(c)].peerJoin = true, 9
	}
}

func (e *simSide) dial(c Class, n uint64) Dialing {
	s := e.s
	s.dials++
	cancelled, asked := false, false
	hop := min(s.roomRTT/4, s.dialTime/2) // to the broker
	s.at(s.dialTime-2*hop, func() { asked = !cancelled })
	s.at(s.dialTime-hop, func() {
		if !asked {
			return
		}
		if s.roomCut[e.i] {
			// The dialer hedges: its attempts go on until one gets through.
			s.at(hop+50*ms, func() { e.sel.RoomFailed(c, n) })
			return
		}
		// The broker seats the new socket and closes the old one.
		l, old := &simSock{from: e, c: c}, s.seat[e.i][c]
		s.seat[e.i][c] = l
		opened := func() {
			if !e.sel.RoomOpened(c, n, l) {
				_ = l.Close()
			}
		}
		closed := func() {
			if old != nil {
				e.sel.RoomClosed(c, old)
			}
		}
		if s.rnd.Intn(2) == 0 {
			opened, closed = closed, opened
		}
		s.at(hop, opened)
		s.at(hop, closed)
	})
	return Dialing{Cancel: func() { cancelled = true }, Asked: func() bool { return asked }}
}

func (s *sim) wire(k Kind) (a, b *simUDP) {
	a, b = &simUDP{from: s.side[0], kind: k, addr: s.addrs + 1}, &simUDP{from: s.side[1], kind: k, addr: s.addrs + 2}
	s.addrs += 2
	a.peer, b.peer = b, a
	a.to, b.to = b.addr, a.addr
	a.known, b.known = []int{a.to}, []int{b.to}
	return a, b
}

func (s *sim) direct(k Kind) {
	a, b := s.wire(k)
	s.side[0].udp, s.side[1].udp = a, b
	_ = s.side[0].sel.AddUDP(k, a)
	_ = s.side[1].sel.AddUDP(k, b)
}

// run advances the clock from one event, tick or command to the next.
func (s *sim) run(d time.Duration) {
	end := s.now + d
	for s.now < end {
		for len(s.q) > 0 && s.q[0].at <= s.now {
			heap.Pop(&s.q).(event).do()
		}
		next := end
		for _, e := range s.side {
			if s.now < e.awake {
				next = min(next, e.awake)
				continue
			}
			e.tick = max(e.tick, e.awake)
			e.commands()
			if s.now >= e.tick {
				e.tick += 10 * ms
				e.sel.Tick()
			}
			e.write()
			next = min(next, e.tick)
			for _, c := range e.cmds {
				next = min(next, max(c.next, s.now+ms))
			}
		}
		if len(s.q) > 0 {
			next = min(next, s.q[0].at)
		}
		s.now = max(next, s.now)
	}
}

// write does what the room sockets' writers do.
func (e *simSide) write() {
	for c := Class(0); c < Classes; c++ {
		l, _ := e.sel.probes[laneSlot(c)].link.(*simSock)
		if l == nil {
			continue
		}
		for !l.full() {
			e.sel.mu.Lock()
			b := e.sel.message(c, e.sel.cfg.Now())
			e.sel.mu.Unlock()
			if b == nil {
				break
			}
			e.s.sends++
			l.carry(b)
		}
	}
}

// A command is a packet and its answer, both sent again until they arrive.
const (
	pktCommand = 1
	pktResult  = 2
	pktNoise   = 3
)

func packet(kind byte, id uint32, lasts time.Duration) []byte {
	b := make([]byte, 100)
	b[0] = kind
	binary.BigEndian.PutUint32(b[1:], id)
	binary.BigEndian.PutUint64(b[5:], uint64(lasts))
	return b
}

func (s *sim) command(lasts time.Duration) *simCmd {
	c := &simCmd{id: s.rnd.Uint32(), lasts: lasts, next: s.now}
	s.side[0].cmds[c.id] = c
	s.side[0].sel.Open(+1)
	return c
}

func (e *simSide) commands() {
	s := e.s
	for id, c := range e.cmds {
		if s.now < c.next {
			continue
		}
		again := max(s.udpRTT, s.roomRTT)*3/2 + 100*ms
		if e.i == 0 {
			_ = e.sel.Send(Interactive, packet(pktCommand, id, c.lasts))
			c.next = s.now + again
		} else if c.host == 1 {
			c.host = 2
			_ = e.sel.Send(Interactive, packet(pktResult, id, 0))
			e.sel.Open(-1)
			c.next = 1 << 60
		}
	}
}

func (e *simSide) deliver(c Class, b []byte) {
	s := e.s
	id := binary.BigEndian.Uint32(b[1:])
	switch b[0] {
	case 0, pktNoise:
		if e.noise != nil {
			e.noise(c)
		}
	case pktCommand:
		cmd := e.cmds[id]
		if cmd == nil {
			lasts := time.Duration(binary.BigEndian.Uint64(b[5:]))
			e.cmds[id] = &simCmd{id: id, host: 1, next: s.now + lasts}
			s.at(0, func() { e.sel.Open(+1) })
		} else if cmd.host == 2 {
			s.at(0, func() { _ = e.sel.Send(Interactive, packet(pktResult, id, 0)) })
		}
	case pktResult:
		if cmd := e.cmds[id]; cmd != nil {
			delete(e.cmds, id)
			cmd.done = true
			s.doneCmds++
			s.at(0, func() { e.sel.Open(-1) })
		}
	}
}

func (e *simSide) count(what string) (n int) {
	for _, ev := range e.ev {
		if ev.What == what {
			n++
		}
	}
	return n
}

func (e *simSide) first(what string, after time.Duration) (Event, bool) {
	for _, ev := range e.ev {
		if ev.What == what && ev.At >= after {
			return ev, true
		}
	}
	return Event{}, false
}

func (s *sim) trace() string {
	out := ""
	for i, name := range []string{"Caller", "Host"} {
		for _, ev := range s.side[i].ev {
			out += fmt.Sprintf("%8d ms %-6s %-13s %s peer=%v\n", ev.At/ms, name, ev.What, ev.Slot, ev.Peer)
		}
	}
	return out
}

func TestSelectorLeavesADeadDirectPathAndReturns(t *testing.T) {
	for seed := range int64(20) {
		s := newSim(t, seed, Auto, 2*ms, 400*ms)
		s.direct(Direct)
		s.run(3 * time.Second)
		if s.dials != 0 {
			t.Fatalf("a healthy direct path dialed the room\n%s", s.trace())
		}
		cmd := s.command(200 * time.Second)
		s.run(time.Second)
		cut := s.now
		s.udpCut = [2]bool{true, true}
		s.run(4 * time.Second)
		for i, e := range s.side {
			ev, ok := e.first("serve", cut)
			if !ok || ev.Slot != "relay/interactive" || ev.At-cut > 1000*ms {
				t.Fatalf("seed %d side %d: serves %+v after %v\n%s", seed, i, ev, ev.At-cut, s.trace())
			}
		}
		s.udpCut = [2]bool{}
		back := s.now
		s.run(1500 * ms)
		for i, e := range s.side {
			if st := e.sel.Status(); st.Serving != Direct || st.Reconnecting {
				t.Fatalf("seed %d side %d: %+v\n%s", seed, i, st, s.trace())
			}
			for c := range Classes {
				if e.sel.probes[laneSlot(Class(c))].link != nil || s.seat[i][c] != nil {
					t.Fatalf("seed %d side %d keeps a room socket %v after direct is back\n%s", seed, i, s.now-back, s.trace())
				}
			}
			if e.sel.Status().Epoch != 3 {
				t.Errorf("epoch %d, want 3", e.sel.Status().Epoch)
			}
		}
		_ = cmd
	}
}

// A path that dies again soon after it came back is left as fast as the first
// time, and so is a room socket that was opened a moment ago.
func TestSelectorDialsAgainSoonAfterADial(t *testing.T) {
	for seed := range int64(20) {
		s := newSim(t, seed, Auto, 2*ms, 400*ms)
		s.direct(Direct)
		s.command(200 * time.Second)
		s.run(3 * time.Second)
		dialed := func(what string, slot string, side int, from, within time.Duration) {
			t.Helper()
			for _, ev := range s.side[side].ev {
				if ev.What == "dial" && ev.Slot == slot && ev.At >= from && ev.At-from <= within {
					return
				}
			}
			t.Fatalf("seed %d side %d: no dial within %v of %s at %v\n%s", seed, side, within, what, from, s.trace())
		}
		for range 2 {
			cut := s.now
			s.udpCut = [2]bool{true, true}
			s.run(time.Second)
			dialed("the cut", "relay/interactive", 0, cut, 350*ms)
			dialed("the cut", "relay/interactive", 1, cut, 350*ms)
			s.udpCut = [2]bool{}
			s.run(2 * time.Second)
		}
		s.udpCut = [2]bool{true, true}
		s.run(2 * time.Second) // on the room, and answered there
		cut := s.now
		s.seat[0][Interactive].dead[0], s.seat[0][Interactive].dead[1] = true, true
		s.run(3 * time.Second)
		dialed("the socket's death", "relay/interactive", 0, cut, 1300*ms)
	}
}

// A side that did not run, on a busy machine or one that slept, was not
// listening: it suspects a healthy route no more for that, and a dead one as
// soon as it has listened long enough. Both sides lapse here, as in one
// process; a side alone is rightly missed by the other.
func TestSelectorDoesNotBlameTheRouteForItsOwnLapse(t *testing.T) {
	for seed := range int64(40) {
		s := newSim(t, seed, Auto, 8*ms, 400*ms)
		s.direct(Direct)
		s.command(time.Hour)
		s.run(3 * time.Second)
		lapse := func(d time.Duration) {
			for _, e := range s.side {
				e.awake = s.now + d
			}
		}
		for range 5 {
			lapse(time.Duration(150+s.rnd.Intn(2000)) * ms)
			s.run(3 * time.Second)
		}
		if n := s.side[0].count("suspect") + s.side[1].count("suspect"); n+s.dials != 0 {
			t.Fatalf("seed %d: %d suspicions of a healthy route, %d dials\n%s", seed, n, s.dials, s.trace())
		}
		s.udpCut = [2]bool{true, true}
		lapse(500 * ms)
		s.run(500*ms + silenceUDP + 50*ms)
		if s.side[0].count("suspect") == 0 || s.side[1].count("suspect") == 0 {
			t.Fatalf("seed %d: a dead route is not suspected\n%s", seed, s.trace())
		}
	}
}

// The broker closes the old socket of a lane when it seats the new one, so a
// dial that got that far is not given up when the old one answers again: the
// lane would have none.
func TestSelectorKeepsADialTheBrokerMayHaveSeated(t *testing.T) {
	for seed := range int64(5) {
		for stall := 600 * ms; stall < 1600*ms; stall += 20 * ms {
			s := newSim(t, seed, RelayOnly, 2*ms, 400*ms)
			s.command(time.Minute)
			s.run(3 * time.Second)
			s.stalled = s.now + stall
			s.run(4 * time.Second)
			for i, e := range s.side {
				dials := 0
				for _, ev := range e.ev {
					if ev.At > time.Second && ev.What == "dial" && ev.Slot == "relay/interactive" {
						dials++
					}
				}
				if dials > 1 {
					t.Fatalf("seed %d stall %v side %d dialed %d times\n%s", seed, stall, i, dials, s.trace())
				}
			}
		}
	}
}

// A picture whose packets are owed acknowledgements across a stall starts over
// once when the route is back: the restart for the route is the restart for the
// connection too.
func TestSelectorStallUnderAPictureResetsItOnce(t *testing.T) {
	for seed := int64(0); seed < 50; seed++ {
		for _, rtt := range []time.Duration{2 * ms, 100 * ms} {
			for _, stall := range []time.Duration{250 * ms, 500 * ms, 800 * ms} {
				s := newSim(t, seed, Auto, rtt, 400*ms)
				s.direct(Direct)
				s.command(time.Minute)
				s.run(2 * time.Second)
				caller, host := s.side[0], s.side[1]
				owed, ackDue := 0, false
				send := func() { _ = host.sel.Send(Picture, make([]byte, 1200)) }
				host.again = func(c Class) {
					if c == Picture && owed > 0 {
						send()
					}
				}
				host.noise = func(c Class) {
					if c == Picture {
						owed = 0
					}
				}
				caller.noise = func(c Class) {
					if c == Picture && !ackDue {
						ackDue = true
						s.at(25*ms, func() { ackDue = false; _ = caller.sel.Send(Picture, packet(pktNoise, 0, 0)[:40]) })
					}
				}
				var frame func()
				frame = func() {
					if owed < 8 {
						owed++
						send()
					}
					s.at(50*ms, frame)
				}
				frame()
				s.run(time.Second)
				before := host.reset[Picture]
				s.udpCut = [2]bool{true, true}
				s.run(stall)
				s.udpCut = [2]bool{}
				s.run(3 * time.Second)
				// A room that opens before direct is back costs three: this side
				// moves, the peer moves, and both return.
				want := 1
				if host.sel.Status().Epoch != 1 {
					want = 3
				}
				if got := host.reset[Picture] - before; got > want || stall > 400*ms+rtt && got != want {
					t.Errorf("seed %d, round trip %v, stall %v: %d resets, want %d", seed, rtt, stall, got, want)
				}
			}
		}
	}
}

// A connection that is owed an acknowledgement and hears nothing starts over
// while its route answers, a few times and no more. A mere acknowledgement is
// owed nothing, and on a route that is silent itself nothing helps.
func TestSelectorNudgesAConnectionThatHearsNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bytes int
		cut   bool
		heard bool
		want  int
	}{
		{"a long packet unanswered", 1200, false, false, nudges},
		{"a long packet answered", 1200, false, true, 0},
		{"a mere acknowledgement", 60, false, false, 0},
		{"a silent route", 1200, true, false, 0},
	} {
		s := newSim(t, 1, Auto, 2*ms, 400*ms)
		s.direct(Direct)
		s.command(time.Minute)
		s.run(2 * time.Second)
		host := s.side[1]
		before := host.reset[Picture]
		if tc.cut {
			s.udpCut = [2]bool{true, true}
			s.run(100 * ms)
		}
		send := func() { _ = host.sel.Send(Picture, make([]byte, tc.bytes)) }
		host.again = func(c Class) {
			if c == Picture {
				send()
			}
		}
		send()
		if tc.heard {
			s.run(25 * ms)
			_ = s.side[0].sel.Send(Picture, packet(pktNoise, 0, 0))
		}
		s.run(200 * ms)
		if tc.cut {
			s.udpCut = [2]bool{}
		} else {
			s.run(time.Second)
		}
		if got := host.reset[Picture] - before; got != tc.want {
			t.Errorf("%s: %d resets, want %d", tc.name, got, tc.want)
		}
	}
}

func TestSelectorShortStallChangesNoRoute(t *testing.T) {
	for _, stall := range []time.Duration{250 * ms, 500 * ms, 800 * ms} {
		s := newSim(t, 1, Auto, 2*ms, 400*ms)
		s.direct(Direct)
		s.run(2 * time.Second)
		s.command(time.Minute)
		s.run(time.Second)
		s.udpCut = [2]bool{true, true}
		s.run(stall)
		s.udpCut = [2]bool{}
		s.run(3 * time.Second)
		for _, e := range s.side {
			if st := e.sel.Status(); st.Epoch != 1 || st.Serving != Direct || e.count("serve") != 1 || e.count("opened") != 1 {
				t.Fatalf("stall %v: %+v\n%s", stall, st, s.trace())
			}
			if stall > 400*ms && e.reset[Interactive] != 2 {
				t.Errorf("stall %v: %d resets, want the first route and one restart", stall, e.reset[Interactive])
			}
		}
	}
}

func TestSelectorRelayOnlyNeverTouchesUDP(t *testing.T) {
	s := newSim(t, 1, RelayOnly, 2*ms, 400*ms)
	if err := s.side[0].sel.AddUDP(Direct, &simUDP{from: s.side[0], kind: Direct}); err == nil {
		t.Fatal("a relay-only lease took a UDP route")
	}
	s.side[0].sel.AddressChanged()
	s.run(3 * time.Second)
	c := s.command(50 * ms)
	s.run(2 * time.Second)
	if !c.done || s.udpCalls != 0 || s.side[0].sel.Status().Serving != Relay {
		t.Fatalf("done %v, %d UDP calls, %+v", c.done, s.udpCalls, s.side[0].sel.Status())
	}
}

func TestSelectorLeavesALossyPathOnce(t *testing.T) {
	for seed := range int64(10) {
		s := newSim(t, seed, Auto, 30*ms, 400*ms)
		s.direct(Direct)
		s.command(time.Hour)
		s.run(8 * time.Second)
		s.loss = 0.4
		s.run(12 * time.Second)
		for i, e := range s.side {
			if st := e.sel.Status(); st.Serving != Relay {
				t.Fatalf("seed %d side %d stays on a path that loses 40%%\n%s", seed, i, s.trace())
			}
		}
		s.run(40 * time.Second)
		if n := s.side[0].count("serve"); n != 2 {
			t.Errorf("seed %d: %d routes in 50 s of loss, want no return to a lossy path\n%s", seed, n, s.trace())
		}
		s.loss = 0
		s.run(25 * time.Second)
		for i, e := range s.side {
			if st := e.sel.Status(); st.Serving != Direct {
				t.Errorf("seed %d side %d did not return to a clean path\n%s", seed, i, s.trace())
			}
		}
	}
}

func TestPictureTooBigForTheRoomWaitsOutTheHold(t *testing.T) {
	for _, c := range []struct {
		cut  time.Duration
		fell int
	}{{450 * ms, 0}, {650 * ms, 0}, {5 * time.Second, 1}} {
		s := newSim(t, 3, Auto, 2*ms, 40*ms)
		s.dialTime = 100 * ms
		s.direct(Direct)
		host := s.side[1]
		host.sel.SetPictureHigh(true)
		s.command(time.Hour)
		s.run(2 * time.Second)
		s.udpCut = [2]bool{true, true}
		cut := s.now
		for host.fell == 0 && s.now-cut < c.cut {
			if v := host.sel.via[Picture]; v != viaNone && slot(v).relay() {
				t.Fatalf("cut %v: a picture too big for the room was sent there after %v", c.cut, s.now-cut)
			}
			s.run(10 * ms)
		}
		if c.fell == 1 {
			if took := s.now - cut; host.fell != 1 || took < pictureHold-60*ms || took > pictureHold+60*ms {
				t.Errorf("the picture fell %d times, after %v, want once after %v", host.fell, took, pictureHold)
			}
			if v := host.sel.via[Picture]; v == viaNone || !slot(v).relay() {
				t.Error("the picture did not follow to the room once it fell")
			}
		}
		s.udpCut = [2]bool{}
		s.run(3 * time.Second)
		if host.fell != c.fell {
			t.Errorf("cut %v: the picture fell %d times, want %d\n%s", c.cut, host.fell, c.fell, s.trace())
		}
	}
}

// Each side says of its dial whether the route in use still answered it.
func TestADialSaysWhoseSilenceItIsFor(t *testing.T) {
	for deaf := range 2 {
		s := newSim(t, int64(deaf), Auto, 100*ms, 400*ms)
		s.direct(Direct)
		s.command(time.Hour)
		s.run(2 * time.Second)
		at := s.now
		s.udpCut[1-deaf] = true // what the other side sends
		s.run(900 * ms)
		for side, e := range s.side {
			ev, ok := e.first("dial", at)
			if !ok {
				t.Fatalf("side %d did not dial\n%s", side, s.trace())
			}
			if want := side != deaf; ev.Peer != want {
				t.Errorf("side %d of a path that is dead towards side %d says that it is answered: %v\n%s", side, deaf, ev.Peer, s.trace())
			}
		}
	}
}

func TestSelectorAfterAnAddressChange(t *testing.T) {
	for side := range 2 {
		s := newSim(t, int64(side), Auto, 100*ms, 400*ms)
		s.direct(Direct)
		s.command(time.Hour)
		s.run(2 * time.Second)
		// The old path is gone and only a new round makes another.
		s.udpCut = [2]bool{true, true}
		s.side[side].sel.AddressChanged()
		at := s.now
		s.run(1500 * ms)
		if ev, ok := s.side[side].first("dial", at); !ok || ev.At != at {
			t.Fatalf("side %d waited to dial after its address changed\n%s", side, s.trace())
		}
		for i, e := range s.side {
			if st := e.sel.Status(); st.Serving != Relay {
				t.Fatalf("side %d serves %v after side %d moved\n%s", i, st.Serving, side, s.trace())
			}
		}
		s.udpCut = [2]bool{}
		s.direct(Direct)
		s.run(3 * time.Second)
		for i, e := range s.side {
			if st := e.sel.Status(); st.Serving != Direct {
				t.Fatalf("side %d serves %v after a new path opened\n%s", i, st.Serving, s.trace())
			}
		}
	}
}

// A side that moves while UDP passes is back within two round trips of its
// notice, and no room socket opens, whichever side it is and whatever goes on.
func TestSelectorFollowsAPeerThatMoved(t *testing.T) {
	for seed := range int64(20) {
		for side := range 2 {
			for _, rtt := range []time.Duration{2 * ms, 100 * ms, 400 * ms} {
				for _, idle := range []bool{false, true} {
					s := newSim(t, seed, Auto, rtt, 400*ms)
					s.direct(Direct)
					if !idle {
						s.command(time.Hour)
					}
					s.run(3 * time.Second)
					before := [2]int{s.side[0].reset[Interactive], s.side[1].reset[Interactive]}
					moved := s.now
					s.move(side, 100*ms, false)
					s.run(100*ms + 2*rtt + 5*ms)
					for i, e := range s.side {
						if ev, ok := e.first("settled", moved); !ok || ev.Peer != (i != side) {
							t.Fatalf("seed %d, side %d moved, %v: side %d did not follow within %v\n%s", seed, side, rtt, i, s.now-moved, s.trace())
						}
						if e.udp.to != e.udp.peer.addr {
							t.Fatalf("side %d sends to %d, the peer is at %d", i, e.udp.to, e.udp.peer.addr)
						}
					}
					s.run(4 * time.Second)
					for i, e := range s.side {
						if st := e.sel.Status(); st.Serving != Direct || st.Epoch != 1 || st.Reconnecting || e.count("suspect")+e.count("opened")-1 != 0 {
							t.Fatalf("seed %d, side %d moved, %v, idle %v: side %d %+v\n%s", seed, side, rtt, idle, i, st, s.trace())
						}
						if got := e.reset[Interactive] - before[i]; got != 1 {
							t.Errorf("side %d started its connections over %d times, want once\n%s", i, got, s.trace())
						}
					}
				}
			}
		}
	}
}

// The clock in a ping starts over every 71 minutes. A side that seeks for longer
// than half of that finds its peer as soon as one that has just begun, and after
// all of it a frame that answers nothing proves as little as before.
func TestSelectorFindsAPeerThatWasAwayForHours(t *testing.T) {
	for _, tc := range []struct {
		away  time.Duration
		moved bool // or the Host's frames still come through
	}{{40 * time.Minute, true}, {75 * time.Minute, false}} {
		t.Run(tc.away.String(), func(t *testing.T) {
			t.Parallel()
			s := newSim(t, 1, Auto, 100*ms, 400*ms)
			s.direct(Direct)
			s.command(4 * time.Hour)
			s.run(3 * time.Second)
			s.udpCut[0] = true
			if tc.moved {
				s.move(0, 0, false)
			} else {
				s.side[0].sel.AddressChanged()
			}
			s.run(tc.away)
			caller := s.side[0].sel
			if st := caller.Status(); st.Serving != Relay || !caller.Seeking(Direct) {
				t.Fatalf("the Caller, unheard: %+v, seeking %v\n%s", st, caller.Seeking(Direct), s.trace())
			}
			s.udpCut[0] = false
			back := s.now
			for s.side[0].sel.Status().Serving != Direct || s.side[1].sel.Status().Serving != Direct {
				if s.now-back > 17*time.Second {
					t.Fatalf("not back after %v\n%s", s.now-back, s.trace())
				}
				s.run(10 * ms)
			}
		})
	}
}

// After four seconds without an address the side that stayed waits alone in
// the room, where nobody comes: it goes back as soon as direct answers.
func TestSelectorReturnsAtOnceFromAnEmptyRoom(t *testing.T) {
	for seed := range int64(20) {
		for side := range 2 {
			s := newSim(t, seed, Auto, 8*ms, 400*ms)
			s.direct(Direct)
			s.command(time.Hour)
			s.run(3 * time.Second)
			s.roomCut[side] = true
			s.move(side, 100*ms, true)
			s.run(4 * time.Second)
			if st := s.side[1-side].sel.Status(); st.Serving != Relay {
				t.Fatalf("the side that stayed serves %v\n%s", st.Serving, s.trace())
			}
			s.roomCut[side] = false
			back := s.now
			s.move(side, 100*ms, false)
			s.run(200 * ms)
			for i, e := range s.side {
				if st := e.sel.Status(); st.Serving != Direct || st.Reconnecting {
					t.Fatalf("seed %d, side %d was away: side %d %+v after %v\n%s", seed, side, i, st, s.now-back, s.trace())
				}
			}
		}
	}
}

// hope leaves a route without a way on each side i that does not wait for ever,
// as a round does that found nothing.
func (s *sim) hope(wait [2]time.Duration) {
	a, b := s.wire(Direct)
	a.seeking, b.seeking = true, true
	s.side[0].udp, s.side[1].udp = a, b
	for i, l := range []*simUDP{a, b} {
		s.at(wait[i], func() { s.side[i].sel.AddHope(Direct, l) })
	}
}

// upgraded is how long after now direct serves both sides.
func (s *sim) upgraded() time.Duration {
	from := s.now
	for s.side[0].sel.Status().Serving != Direct || s.side[1].sel.Status().Serving != Direct {
		if s.now-from > 40*time.Second {
			s.t.Fatalf("no upgrade\n%s", s.trace())
		}
		s.run(10 * ms)
	}
	return s.now - from
}

// onRelay starts a lease whose UDP is blocked.
func onRelay(t *testing.T, seed int64, rtt time.Duration) *sim {
	s := newSim(t, seed, Auto, rtt, 400*ms)
	s.udpCut = [2]bool{true, true}
	for _, e := range s.side {
		e.sel.UseRoom()
	}
	s.command(time.Hour)
	s.run(3 * time.Second)
	return s
}

// A lease begins on the relay because UDP is blocked. The path between the
// addresses both sides know opens later, at any point of the bursts: it serves
// within a second and a half in the first fifteen, and within seventeen after
// that. A hoped-for route carries nothing before it answers.
func TestSelectorFindsAPathThatOpensLater(t *testing.T) {
	for _, early := range []bool{true, false} {
		for n := range 8 {
			t.Run(fmt.Sprintf("%v/%d", early, n), func(t *testing.T) {
				t.Parallel()
				for i := range 8 {
					opensLater(t, early, n, i)
				}
			})
		}
	}
}

func opensLater(t *testing.T, early bool, n, i int) {
	s := onRelay(t, int64(8*n+i), []time.Duration{2 * ms, 100 * ms}[i%2])
	// The Host's round may be cut short some seconds after the Caller's.
	apart := []time.Duration{0, 200 * ms, 2 * time.Second, 4 * time.Second}[i/2]
	wait := [2]time.Duration{0, apart}
	if n%2 == 1 {
		wait = [2]time.Duration{apart, 0}
	}
	s.hope(wait)
	open, most := apart+100*ms+time.Duration(n)*(14*time.Second-apart)/8, 1500*ms
	if !early {
		open, most = 32*time.Second+time.Duration(n)*2*time.Second+time.Duration(i)*250*ms, 17*time.Second
	}
	if n/2%2 == 1 {
		// A side moves meanwhile. The other learns where to when it asks.
		s.at(open/2, func() { s.move(n%2, 0, false) })
	}
	s.run(open)
	for x, e := range s.side {
		if st := e.sel.Status(); st.Serving != Relay || st.Reconnecting || !e.sel.Seeking(Direct) {
			t.Fatalf("run %d: side %d %+v before the path opened\n%s", i, x, st, s.trace())
		}
	}
	s.udpCut = [2]bool{}
	if took := s.upgraded(); took > most {
		t.Errorf("run %d: direct served %v after it opened, want %v\n%s", i, took, most, s.trace())
	}
}

// A side whose peer kept nothing of a round goes on over the relay until a
// round finds a route, which takes the place of what it hoped for.
func TestAHopeOfOneSide(t *testing.T) {
	for i := range 2 {
		s := onRelay(t, 1, 2*ms)
		wait := [2]time.Duration{time.Hour, time.Hour}
		wait[i] = 0
		s.hope(wait)
		s.side[1-i].udp.gone = true
		s.udpCut = [2]bool{}
		s.run(40 * time.Second)
		for x, e := range s.side {
			if st := e.sel.Status(); st.Serving != Relay || st.Reconnecting || st.Switches != 0 {
				t.Fatalf("side %d: %+v", x, st)
			}
		}
		hoped := s.side[i].udp
		s.direct(Direct)
		if took := s.upgraded(); took > 1500*ms || !hoped.gone {
			t.Fatalf("a route served after %v, the hope closed %v", took, hoped.gone)
		}
	}
}

// Beside a route there is, a hope is refused and closed. What the route itself
// adopts is only looked for while the route is lost.
func TestAHopeGivesWay(t *testing.T) {
	s := newSim(t, 1, Auto, 2*ms, 400*ms)
	s.direct(Direct)
	s.run(time.Second)
	for _, e := range s.side {
		a, _ := s.wire(Direct)
		if e.sel.AddHope(Direct, a) || !a.gone || e.udp.gone {
			t.Fatal("a hope replaced a route that works")
		}
		if e.sel.Adopted(Direct, e.udp); e.sel.Seeking(Direct) {
			t.Fatal("a route that serves was left")
		}
	}
	s.udpCut = [2]bool{true, true}
	s.command(time.Hour)
	s.run(4 * time.Second)
	for i, e := range s.side {
		if e.sel.Adopted(Direct, e.udp); !e.sel.Seeking(Direct) || e.sel.Status().Serving != Relay {
			t.Fatalf("side %d: a lost route is not looked for\n%s", i, s.trace())
		}
	}
	s.udpCut = [2]bool{}
	if took := s.upgraded(); took > 1500*ms {
		t.Fatalf("back after %v", took)
	}
}

// attack is what somebody who sees the frames of a lease, and does not hold its
// key, sends from address evil.
const evil = -1

// Nothing but a peer's own word and presence moves a route, and nobody gets
// more bytes out of a side than went in.
func TestNobodyElseMovesARoute(t *testing.T) {
	type world struct {
		s        *sim
		victim   *simUDP
		peer     *simUDP
		captured [][]byte // the peer's pings since it moved, none delivered
	}
	for _, tc := range []struct {
		name  string
		moves bool // the peer moves, and its frames reach only the attacker
		send  func(w *world) [][]byte
	}{
		{"noise", false, func(w *world) [][]byte {
			b := make([]byte, headerBytes+pingBytes)
			w.s.rnd.Read(b)
			b[0] = frameBase | typePing<<4 | flagAsk
			return [][]byte{b}
		}},
		{"a forged ping", true, func(w *world) (out [][]byte) {
			for _, b := range w.captured {
				b = slices.Clone(b)
				b[2]++ // a counter of its own
				out = append(out, b)
			}
			return out
		}},
		{"another lease's ping", false, func(w *world) [][]byte {
			o := newSim(w.s.t, 77, Auto, 2*ms, 400*ms)
			o.direct(Direct)
			var out [][]byte
			from := o.side[1-w.victim.from.i].udp
			from.spy = func(_, _ int, b []byte) { out = append(out, slices.Clone(b)) }
			o.move(from.from.i, 0, false)
			o.run(200 * ms)
			return out
		}},
		{"copies of delivered pings", false, func(w *world) (out [][]byte) {
			w.peer.spy = func(_, _ int, b []byte) { out = append(out, slices.Clone(b)) }
			w.s.run(300 * ms)
			w.peer.spy = nil
			return out
		}},
		{"copies that come first", false, func(w *world) (out [][]byte) {
			w.peer.spy = func(_, _ int, b []byte) { out = append(out, slices.Clone(b)) }
			w.s.udpCut[w.peer.from.i] = true
			w.s.run(200 * ms)
			w.s.udpCut[w.peer.from.i] = false
			w.peer.spy = nil
			return out
		}},
		{"the pings of a move, held back", true, func(w *world) [][]byte { return w.captured }},
	} {
		for side := range 2 {
			s := newSim(t, int64(side), Auto, 2*ms, 400*ms)
			s.direct(Direct)
			s.command(time.Hour)
			s.run(2 * time.Second)
			w := &world{s: s, victim: s.side[side].udp, peer: s.side[1-side].udp}
			if tc.moves {
				w.peer.spy = func(_, _ int, b []byte) { w.captured = append(w.captured, slices.Clone(b)) }
				s.udpCut[1-side] = true
				s.move(1-side, 0, false)
				s.run(200 * ms)
				w.peer.spy = nil
			}
			in, out := 0, 0
			w.victim.spy = func(_, to int, b []byte) {
				if to == evil {
					out += len(b)
				}
			}
			at, settled := w.victim.to, w.victim.from.count("settled")
			frames := tc.send(w)
			if len(frames) == 0 {
				t.Fatalf("%s: nothing to send", tc.name)
			}
			for range 2 {
				for _, b := range frames {
					in += len(b)
					w.victim.arrive(evil, b)
					s.run(ms)
				}
			}
			s.run(100 * ms)
			if w.victim.to != at || w.victim.from.count("settled") != settled {
				t.Errorf("%s: side %d follows\n%s", tc.name, side, s.trace())
			}
			if out > in || out > 0 && !tc.moves {
				t.Errorf("%s: %d bytes out for %d in", tc.name, out, in)
			}
			// The peer itself is still found.
			s.udpCut = [2]bool{}
			s.run(3 * time.Second)
			if w.victim.to != w.peer.addr || w.victim.from.sel.Status().Serving != Direct {
				t.Errorf("%s: side %d lost its peer\n%s", tc.name, side, s.trace())
			}
		}
	}
}

func TestDirectOnlySendsNoPacketThroughTheRoom(t *testing.T) {
	s := newSim(t, 1, DirectOnly, 2*ms, 100*ms)
	s.direct(Direct)
	got := 0
	s.side[1].noise = func(Class) { got++ }
	s.run(2 * time.Second)
	s.udpCut = [2]bool{true, true}
	s.command(time.Hour)
	s.run(3 * time.Second)
	if s.seat[0][Interactive] == nil || s.seat[0][Picture] != nil || s.seat[0][Bulk] != nil {
		t.Fatalf("want the interactive socket alone, for signals\n%s", s.trace())
	}
	var signal []byte
	s.side[1].sel.cfg.Signal = func(b []byte) { signal = b }
	if !s.side[0].sel.SendSignal([]byte("offer")) {
		t.Fatal("no route took the signal")
	}
	s.side[0].offer(Interactive)
	s.run(time.Second)
	if string(signal) != "offer" || got != 0 {
		t.Fatalf("signal %q, %d packets through the room", signal, got)
	}
}

// Whoever holds the room can keep the peer's data and let it out one frame at
// a time, also on the sockets that replace the dead one. Data that answers
// nothing hides neither a dead direction for long nor the end of every route.
func TestDataWithoutAnAnswerHidesNoDeadRoom(t *testing.T) {
	for c := Class(0); c < Classes; c++ {
		for _, reopens := range []bool{false, true} {
			s := newSim(t, 1, RelayOnly, 2*ms, 40*ms)
			caller, host := s.side[0], s.side[1]
			caller.offer(c) // it has a socket on both sides from then on
			host.offer(c)
			s.run(2 * time.Second)
			var kept [][]byte
			host.sel.mu.Lock()
			p := &host.sel.probes[laneSlot(c)]
			for range 400 {
				b := make([]byte, headerBytes+noAck)
				p.tx++
				host.sel.cfg.Keys.putHeader(b, p.slot, header{typ: typeData, class: c, counter: p.tx})
				kept = append(kept, b)
			}
			host.sel.mu.Unlock()
			s.roomCut = [2]bool{!reopens, true}
			caller.sel.Open(+1)
			caller.offer(c)
			from := s.now
			for _, b := range kept {
				s.run(500 * ms)
				if l := s.seat[0][c]; l != nil {
					caller.sel.ReceiveRoom(c, l, b, func(Class, []byte) {})
				}
				if un, past := caller.sel.Unheard(), s.now-from; un < past-time.Second {
					t.Fatalf("%v, reopens %v: unheard for %v, %v after the cut", c, reopens, un, past)
				}
			}
			within := silenceRoom + 200*ms
			if c != Interactive { // nor has it measured this socket's round trip
				within = guessRTT + guessRTT*3/2 + flowGrace + 200*ms
			}
			found := false
			for _, e := range caller.ev {
				found = found || e.What == "suspect" && e.Slot == "relay/"+c.String() && e.At > from && e.At-from <= within
			}
			if !found {
				t.Errorf("%v, reopens %v: not suspected within %v\n%s", c, reopens, within, s.trace())
			}
			if n := caller.count("opened"); reopens && n < Classes+1 {
				t.Errorf("%v: only %d sockets opened", c, n)
			}
		}
	}
}

// A stall of 650 ms is longer for the selector: it began up to one ping
// before, and ends for it with the answer to the next one. No phase of it
// takes a picture that is too big for the room off its direct route.
func TestNoPhaseOfAShortStallEndsTheHold(t *testing.T) {
	for _, rtt := range []time.Duration{2 * ms, 10 * ms, 40 * ms} {
		for phase := time.Duration(0); phase < 100*ms; phase += 5 * ms {
			s := newSim(t, 3, Auto, rtt, 40*ms)
			s.dialTime = 100 * ms
			s.direct(Direct)
			host := s.side[1]
			host.sel.SetPictureHigh(true)
			s.command(time.Hour)
			s.run(2*time.Second + phase)
			s.udpCut = [2]bool{true, true}
			s.run(650 * ms)
			s.udpCut = [2]bool{}
			s.run(2 * time.Second)
			if host.fell != 0 {
				t.Errorf("round trip %v, phase %v: the picture fell", rtt, phase)
			}
		}
	}
}
