package route

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// scheduleEvidence is what the random schedules prove about the asking rule.
type scheduleEvidence struct {
	Runs                   int     `json:"runs"`
	SimulatedHours         float64 `json:"simulated_hours"`
	Commands               int     `json:"commands"`
	Cuts                   int     `json:"cuts"`
	FalseSuspicions        int     `json:"false_suspicions"`
	LateSuspicions         int     `json:"late_suspicions"`
	ForcedRelayRuns        int     `json:"forced_relay_runs"`
	ForcedRelayUDPCalls    int     `json:"forced_relay_udp_calls"`
	BusyRelayRuns          int     `json:"busy_relay_runs"`
	BusySocketDeaths       int     `json:"busy_socket_deaths"`
	SingleSocketDeaths     int     `json:"single_socket_deaths"`
	SingleSocketDeathsMiss int     `json:"single_socket_deaths_missed"`
	SlowestSuspicionMS     int     `json:"slowest_suspicion_ms"`

	mu     sync.Mutex
	first  map[string]string
	failed map[string]int
}

func (e *scheduleEvidence) fail(kind, format string, args ...any) {
	if e.first == nil {
		e.first, e.failed = map[string]string{}, map[string]int{}
	}
	e.failed[kind]++
	if e.first[kind] == "" {
		e.first[kind] = fmt.Sprintf(format, args...)
	}
}

const scheduleRuns = 1200

// TestRandomSchedules drives both selectors through random commands, viewers,
// idle times, moves and cuts on direct, TURN and relay routes, and judges when
// each side suspected its route against what the network did. A short run takes
// a sixth of the schedules.
func TestRandomSchedules(t *testing.T) {
	runs := scheduleRuns
	if testing.Short() {
		runs /= 6
	}
	ev := &scheduleEvidence{}
	t.Run("run", func(t *testing.T) {
		for w := range 12 {
			t.Run(fmt.Sprint(w), func(t *testing.T) {
				t.Parallel()
				for i := w; i < runs; i += 12 {
					schedule(t, ev, i)
				}
			})
		}
	})
	for kind, first := range ev.first {
		t.Errorf("%s: %d; first: %s", kind, ev.failed[kind], first)
	}
	if ev.Runs < runs*5/6 || ev.BusyRelayRuns < runs/120 || ev.ForcedRelayRuns == 0 || ev.Cuts == 0 || ev.SingleSocketDeaths == 0 || ev.BusySocketDeaths == 0 {
		t.Errorf("the schedules covered too little: %+v", ev.Runs)
	}
	b, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	if dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "schedules.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func schedule(t *testing.T, ev *scheduleEvidence, i int) {
	kind := []Kind{Direct, TURN, Relay}[i%3]
	udpRTT := []time.Duration{2 * ms, 100 * ms, 400 * ms}[i/3%3]
	loss := []float64{0, 0, 0.02, 0.10}[i/9%4]
	mode, roomRTT := Auto, 400*ms
	busy := false
	if kind == Relay {
		loss = 0
		mode = RelayOnly
		roomRTT = []time.Duration{40 * ms, 400 * ms, 800 * ms}[i/3%3]
		busy = i/9%4 == 3
	}
	s := newSim(t, int64(i), mode, udpRTT, roomRTT)
	s.loss = loss
	if busy {
		s.roomRate = []int{400_000, 1_000_000, 2_500_000}[s.rnd.Intn(3)]
		// The socket's own buffer, or with what a path holds ahead of a link.
		s.roomBuffer = []int{64 << 10, 320 << 10}[s.rnd.Intn(2)]
	}
	if kind != Relay {
		s.direct(kind)
	}
	s.run(3 * time.Second)

	flood := false
	if busy {
		flood = true
		i := s.rnd.Intn(2)
		from, to := s.side[i], s.side[1-i]
		// What takes the upload acknowledges it, and is owed answers for that.
		ackDue := false
		to.noise = func(c Class) {
			if c == Bulk && !ackDue {
				ackDue = true
				s.at(25*ms, func() { ackDue = false; _ = to.sel.Send(Bulk, make([]byte, 40)) })
			}
		}
		var fill func()
		fill = func() {
			if !flood {
				return
			}
			// QUIC stops at the class's queue limit; so does this.
			for from.sel.lanes[Bulk].bytes < queueLimit && from.sel.via[Bulk] != viaNone {
				had := from.sel.lanes[Bulk].bytes
				if _ = from.sel.Send(Bulk, make([]byte, 1200)); from.sel.lanes[Bulk].bytes == had {
					break // it takes none now
				}
			}
			s.at(ms, fill)
		}
		fill()
	}

	for range 25 {
		switch op := s.rnd.Intn(10); {
		case op < 4: // a command
			s.command(time.Duration(s.rnd.Intn(800)) * ms)
		case op < 6: // a viewer, with a still or a moving picture
			lasts := time.Duration(500+s.rnd.Intn(8000)) * ms
			s.command(lasts)
			if s.rnd.Intn(2) == 0 {
				s.picture(lasts)
			}
		case op < 7: // traffic of its own, nothing open
			s.side[s.rnd.Intn(2)].offer(Class(s.rnd.Intn(Classes)))
		case op < 8 && kind != Relay && loss == 0:
			// A new address that did not hurt the path.
			s.side[s.rnd.Intn(2)].sel.AddressChanged()
			s.run(time.Second)
		}
		s.run([]time.Duration{20 * ms, 300 * ms, 2 * time.Second, 6 * time.Second}[s.rnd.Intn(4)] * time.Duration(1+s.rnd.Intn(100)) / 50)
	}
	// Half of the busy ones end during the upload.
	flood = flood && s.rnd.Intn(2) == 0

	ev.mu.Lock()
	defer ev.mu.Unlock()
	ev.Runs++
	if busy {
		ev.BusyRelayRuns++
	}
	where := fmt.Sprintf("schedule %d (%v, %v / %v round trip, loss %v, busy %v)", i, kind, udpRTT, roomRTT, loss, busy)
	for _, e := range s.side {
		n := e.count("suspect")
		if n > 0 {
			ev.FalseSuspicions += n
			ev.fail("false suspicion", "%s\n%s", where, s.trace())
		}
		if got := e.sel.Status().Serving; got != kind {
			ev.fail("wrong route", "%s serves %v\n%s", where, got, s.trace())
		}
	}
	if kind == Relay {
		ev.ForcedRelayRuns++
		ev.ForcedRelayUDPCalls += s.udpCalls
	}
	if kind == Relay && i/3%2 == 0 {
		s.socketDeath(ev, where, flood)
	} else if loss == 0 {
		s.cut(ev, where, kind)
	}
	ev.Commands += s.doneCmds
	ev.SimulatedHours += s.now.Hours()
}

// offer sends one packet unless its class would have to wait: the simulation
// has one goroutine.
func (e *simSide) offer(c Class) {
	if e.sel.lanes[c].bytes < queueLimit {
		_ = e.sel.Send(c, packet(pktNoise, 0, 0))
	}
}

// picture sends 20 frames a second from the Host for d.
func (s *sim) picture(d time.Duration) {
	end := s.now + d
	var next func()
	next = func() {
		if s.now >= end {
			return
		}
		e := s.side[1]
		for range 3 {
			e.offer(Picture)
		}
		s.at(50*ms, next)
	}
	next()
}

// cut kills the serving route in one direction or both and checks when each
// side suspects it.
func (s *sim) cut(ev *scheduleEvidence, where string, kind Kind) {
	s.run(3 * time.Second)
	rtt := s.udpRTT
	if kind == Relay {
		rtt = s.roomRTT
	}
	asking := s.rnd.Intn(2) == 0
	if asking {
		s.command(time.Hour)
		s.run(2*time.Second + 3*rtt)
	} else {
		s.run(time.Duration(s.rnd.Intn(4000)) * ms)
	}
	// was says who asks the whole time from the cut on.
	was := [2]bool{asking, asking}
	if !asking && s.rnd.Intn(2) == 0 {
		was[0] = true
		// A command that comes as the path dies: only its sender asks.
		s.at(0, func() { s.command(50 * ms) })
	}
	// The contract's numbers, not the selector's constants.
	limit := 300 * ms
	if kind == Relay {
		limit = max(600*ms, rtt*3/2)
	}
	from := s.now
	dir := s.rnd.Intn(3) // which senders fail: Caller, Host, both
	for i := range s.side {
		if dir == i || dir == 2 {
			if kind == Relay {
				if l := s.seat[i][Interactive]; l != nil {
					l.dead[0] = true
				}
			} else {
				s.udpCut[i] = true
			}
		}
	}
	s.run(6 * time.Second)
	ev.Cuts++
	own := func(i int) time.Duration {
		b := limit + rtt*3/2 + 20*ms
		if !was[i] {
			b += 1300 * ms
		}
		return b
	}
	every := 50 * ms
	if kind == Relay {
		every = 250 * ms
	}
	for i, e := range s.side {
		bound := own(i)
		if dir == i { // it still hears the peer, and learns it from there
			bound = own(1-i) + rtt/2 + every + 20*ms
		}
		got, ok := e.first("suspect", from)
		took := got.At - from
		if ok {
			ev.SlowestSuspicionMS = max(ev.SlowestSuspicionMS, int(took/ms))
		}
		if o, healed := s.side[1-i].first("opened", from); healed && (!ok || o.At < got.At) && o.At-from <= bound {
			continue // the peer's new socket works before this side had to notice
		}
		if !ok || took > bound {
			ev.LateSuspicions++
			ev.fail("late suspicion", "%s: side %d (asking %v, cut %d at %v) took %v, bound %v\n%s", where, i, was[i], dir, from, took, bound, s.trace())
		}
	}
}

// socketDeath kills one room socket while the others carry traffic, and checks
// that its lane carries packets both ways again.
func (s *sim) socketDeath(ev *scheduleEvidence, where string, flooded bool) {
	for c := range Class(Classes) {
		s.side[0].offer(c) // it has a socket from then on
	}
	s.run(3 * time.Second)
	c, i := Class(s.rnd.Intn(Classes)), s.rnd.Intn(2)
	wait := time.Duration(0)
	if flooded {
		// What the room holds ahead of the peer's word that it hears nothing.
		wait = 2 * time.Duration(float64(Classes*s.roomBuffer)/float64(s.roomRate)*float64(time.Second))
		ev.BusySocketDeaths++
	} else {
		s.roomRate = 0
	}
	for x := range Class(Classes) {
		if x != c {
			var again func()
			again = func() {
				for _, e := range s.side {
					e.offer(x)
				}
				s.at(40*ms, again)
			}
			again()
		}
	}
	s.command(time.Hour)
	s.run(2 * time.Second)
	l := s.seat[i][c]
	how := s.rnd.Intn(3)
	l.dead[0], l.dead[1] = how != 1, how != 0
	from := s.now
	// Something outstanding on it, from the side whose packet cannot arrive.
	sender := s.side[i]
	if how == 1 {
		sender = s.side[1-i]
	}
	sender.offer(c)
	s.run(max(silenceRoom, guessRTT*3/2) + guessRTT + s.roomRTT*2 + s.dialTime + 100*ms + wait)
	ev.SingleSocketDeaths++
	var got [2]bool
	for side, e := range s.side {
		before := e.noise
		e.noise = func(x Class) {
			if x == c {
				got[side] = true
			}
			if before != nil {
				before(x)
			}
		}
		e.offer(c)
	}
	s.run(s.roomRTT + 50*ms + wait)
	if !got[0] || !got[1] {
		ev.SingleSocketDeathsMiss++
		ev.fail("missed socket death", "%s: side %d's %v socket (kind %d) died at %v; heard since: %v\n%s", where, i, c, how, from, got, s.trace())
	}
}
