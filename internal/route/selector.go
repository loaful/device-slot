package route

import (
	"errors"
	"sync"
	"time"
)

// ErrClosed answers a send after Close.
var ErrClosed = errors.New("route: closed")

// queueLimit is how far a class may run ahead of its room socket before its
// sender waits. The wait stops QUIC from making packets, as TCP's own
// backpressure would.
const (
	queueLimit = 32 << 10
	bulkBatch  = 8 << 10
	bulkLinger = 10 * time.Millisecond
	// ackLinger is how long after one message with acknowledgements of the
	// picture the Caller sends the next: at one for every frame they cost the
	// broker as many messages as the picture itself. Pictures at 20 a second
	// share one only when it is longer than the 50 ms between them.
	ackLinger = 75 * time.Millisecond
	// freshDial is how long a room socket that nothing answered is left alone
	// before it is dialed again: the peer may simply not be there.
	freshDial   = 5 * time.Second
	retireAfter = time.Second
)

// blindLimit is how many bytes go into a room socket before anything was heard
// on it: a window of the small classes, so that a first picture need not wait.
// They are lost when the peer is not there; more would only fill the buffers
// on the way, and the peer would wait for them when it comes.
var blindLimit = [Classes]int{Interactive: 192 << 10, Picture: 192 << 10, Bulk: 64 << 10}

// borrowLimit is how many bytes of another class the interactive socket takes
// until that class has a socket of its own: a handshake and the beginning of a
// picture. Inputs wait behind what is in the socket already.
const borrowLimit = 64 << 10

// Config wires a Selector. The callbacks run under its lock: they return at
// once and never call back into it.
type Config struct {
	Caller bool
	Mode   Mode
	Keys   *Keys
	// Now is a monotonic clock.
	Now func() time.Duration
	// Dial starts dialing this side's room socket for c. The outcome comes
	// back, with n, through RoomOpened or RoomFailed.
	Dial func(c Class, n uint64) Dialing
	// PathChanged tells the QUIC connection of c that its path changed;
	// window > 0 means the new one controls congestion itself.
	PathChanged func(c Class, window int64)
	// Signal receives a peer's signal.
	Signal func(msg []byte)
	// PictureFell reports that a picture too big for the room lost its route:
	// the sender must start over at the room's tier.
	PictureFell func()
	// Changed receives every new Status.
	Changed func(Status)
	// Observe receives internal events (tests and measurements).
	Observe func(Event)
}

// Dialing is a dial under way.
type Dialing struct {
	// Cancel closes every attempt the dial started.
	Cancel func()
	// Asked says that the broker may have got the request by now: it gives the
	// new socket the seat and closes the one that had it, whatever becomes of
	// the dial. nil: never.
	Asked func() bool
}

// Event is one internal decision.
type Event struct {
	At   time.Duration
	What string // "suspect", "moved", "settled", "dial", "dial_given_up", "opened", "met", "serve", "room_left"
	Slot string
	// Peer: suspect was learned from the peer, not from this side's own silence.
	// dial: the direct or TURN route in use still answers this side.
	Peer bool
}

// Status is what the lease shows of its routes.
type Status struct {
	Serving Kind
	// Epoch counts the Caller's route changes, from 1.
	Epoch uint32
	// Reconnects counts outages, Switches the changes made by choice.
	Reconnects, Switches int
	// Reconnecting is set while the serving route is silent.
	Reconnecting bool
	// Met is set once the peer was heard on a route that carries packets. The
	// broker drops what is sent in the room before the peer's socket is there.
	Met bool
	// Blind is set while this side may send in the room and has not met the
	// peer: whether its socket is there, nobody can say.
	Blind bool
}

type lane struct {
	queue   [][]byte
	bytes   int
	firstAt time.Duration // when the oldest queued packet came
	wroteAt time.Duration // when the last message left the queue
	signals [][]byte
	writing int  // messages a room socket is just taking
	blind   int  // bytes written before anything was heard on the socket, or borrowing another
	used    bool // a packet was sent or received: the class has a socket in the room
	made    bool // its connection is there (Made)

	asksAt time.Duration // first packet that is owed an acknowledgement since one was received, or since it last started over
	nudged int           // nudges since the last packet received

	dialing *Dialing // the dial under way
	dial    uint64   // its number
	retryAt time.Duration
}

// Selector is one side's choice of route. Each side acts on its own evidence;
// where they differ, the Caller's choice, a counter in every ping, decides.
// Packets are accepted on every route at any time, so a disagreement costs
// time and never correctness.
type Selector struct {
	cfg Config

	mu       sync.Mutex
	moved    *sync.Cond // a queue drained, a route changed, or the end
	closed   bool
	dataOver bool // EndData

	probes [slots]probe
	lanes  [Classes]lane
	open   int // commands, transfers and viewers open on the lease

	choice Kind   // what this side uses
	seq    uint32 // the Caller's choice counter, or the newest one heard
	via    [Classes]int
	want   bool // the room, whatever serves (before the first route)

	bad      time.Duration // since when the serving route is suspect; never
	badQuiet bool          // because of silence

	high bool // the picture is too big for the room
	fell bool // and has lost its route

	dials    uint64
	pingNo   uint32
	peer     ping
	peerSeen bool
	say      bool // this side's statement changed: ping everywhere

	retired map[Link]time.Duration // replaced room sockets, until when they may still deliver

	reconnects, switches int
	last                 Status
	started              bool
	met                  bool
	begun                bool // Begun
	startedAt            time.Duration
	quietSince           time.Duration // start of the current silence
	stepped              time.Duration // when the last step ran
}

const viaNone = -1

// maxSignals is how many signals may wait for the room socket.
const maxSignals = 8

// New returns a Selector without a route. Call Tick every 10 ms or so.
func New(cfg Config) *Selector {
	s := &Selector{cfg: cfg, choice: None, bad: never, retired: map[Link]time.Duration{}, last: Status{Serving: None}}
	s.moved = sync.NewCond(&s.mu)
	for i := range s.probes {
		s.probes[i] = newProbe(slot(i))
	}
	for i := range s.via {
		s.via[i] = viaNone
		s.lanes[i].retryAt, s.lanes[i].asksAt = never, never
	}
	s.lanes[Interactive].used = true
	s.peer.serving = None
	s.want = cfg.Mode == RelayOnly
	return s
}

func (s *Selector) observe(now time.Duration, what string, on slot, peer bool) {
	if s.cfg.Observe != nil {
		name := Kind(min(on, slotRelay)).String()
		if on.relay() {
			name += "/" + Class(on-slotRelay).String()
		}
		s.cfg.Observe(Event{At: now, What: what, Slot: name, Peer: peer})
	}
}

// AddUDP installs a UDP route that both sides just established, in place of
// the older one of its kind.
func (s *Selector) AddUDP(k Kind, l UDPLink) error {
	s.mu.Lock()
	if s.closed || k >= udpKinds || s.cfg.Mode == RelayOnly {
		s.mu.Unlock()
		_ = l.Close()
		return ErrClosed
	}
	now := s.cfg.Now()
	p := &s.probes[k]
	old := p.link
	p.open(l, now)
	p.srtt = 0
	p.hope, p.seeking, p.tried = false, false, nil
	p.leftForLoss = false
	p.left, p.nextTry = now, now+askNew+askAgain
	p.fresh = now
	s.observe(now, "opened", p.slot, false)
	if s.choice == k {
		s.bad, s.quietSince = never, now
		s.reset(p.slot)
	}
	s.step(now)
	s.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return nil
}

// AddHope installs a UDP route that both sides know the addresses of and have
// not found to work, and reports whether it took it. Such a route is asked like
// any better one and serves once it has answered for a while. It never takes
// the place of another.
func (s *Selector) AddHope(k Kind, l UDPLink) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &s.probes[k]
	if s.closed || k >= udpKinds || s.cfg.Mode == RelayOnly || p.link != nil {
		_ = l.Close()
		return false
	}
	now := s.cfg.Now()
	p.open(l, now)
	p.srtt = 0
	p.hope = true
	p.seek(now)
	p.leftForLoss = false
	p.left, p.nextTry = now, now+askNew+askAgain
	s.step(now)
	return true
}

// Answers reports whether UDP route k answers without fault, serving or not.
func (s *Selector) Answers(k Kind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probes[k].clean != never
}

// Adopted reports that l can be found at more places. While its settled way
// does not answer, it is looked for at all of them.
func (s *Selector) Adopted(k Kind, l UDPLink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &s.probes[k]
	now := s.cfg.Now()
	if s.closed || p.link != l || p.seeking || s.choice == k || now-p.answer < lostFor {
		return
	}
	p.seek(now)
	l.Seek()
	s.step(now)
}

// UDPClosed reports that l failed.
func (s *Selector) UDPClosed(k Kind, l Link) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := &s.probes[k]; p.link == l {
		p.link = nil
		p.asking, p.clean = false, never
		if !s.closed {
			s.step(s.cfg.Now())
		}
	}
}

// AddressChanged reports that this side's local addresses changed: whatever
// it has may be dead, so it asks everywhere at once and dials the room beside.
// Its UDP links have opened sockets on the new addresses before the call.
func (s *Selector) AddressChanged() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cfg.Mode == RelayOnly {
		return
	}
	now := s.cfg.Now()
	for i := range s.probes {
		p := &s.probes[i]
		if p.link == nil {
			continue
		}
		p.moved = now
		p.fresh = now
		p.asking = false // the count of silence starts over
		p.kick = true
		if !p.slot.relay() {
			p.join++
			p.seek(now)
			p.left, p.nextTry = now, now+askNew+askAgain
			p.link.(UDPLink).Seek()
		}
	}
	for i := range s.lanes {
		s.lanes[i].retryAt = never
	}
	s.step(now)
}

// Seeking reports whether the UDP route k has not been found again since this
// side's addresses changed. A route that is not there is not sought.
func (s *Selector) Seeking(k Kind) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &s.probes[k]
	return p.link != nil && p.seeking
}

// UseRoom makes the room a candidate for the first route.
func (s *Selector) UseRoom() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && s.cfg.Mode != DirectOnly {
		s.want = true
		s.step(s.cfg.Now())
	}
}

// RoomOpened installs a room socket of dial n, in place of an earlier one of
// the same dial. false: it is not wanted any more and the dialer closes it.
func (s *Selector) RoomOpened(c Class, n uint64, l Link) bool {
	s.mu.Lock()
	ln := &s.lanes[c]
	if s.closed || ln.dial != n {
		s.mu.Unlock()
		return false
	}
	now := s.cfg.Now()
	ln.dialing = nil
	p := &s.probes[laneSlot(c)]
	old := p.link
	if old != nil {
		// The room already sends to the new socket; what it wrote to the old
		// one before is still read.
		s.retired[old] = now + retireAfter
	}
	p.open(l, now)
	p.join++
	if c == Interactive {
		p.fresh = now
	}
	ln.retryAt, ln.blind = never, 0
	s.say = true
	s.observe(now, "opened", p.slot, false)
	s.reset(p.slot)
	s.step(now)
	s.mu.Unlock()
	return true
}

// RoomFailed reports that dial n ended without a socket.
func (s *Selector) RoomFailed(c Class, n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ln := &s.lanes[c]
	if s.closed || ln.dialing == nil || ln.dial != n {
		return
	}
	ln.dialing = nil
	ln.retryAt = s.cfg.Now() + redialAfter
}

// RoomClosed reports that socket l of c ended.
func (s *Selector) RoomClosed(c Class, l Link) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probes[laneSlot(c)].link == l {
		s.roomGone(c)
	}
}

// RoomLost reports that socket l of dial n ended while other requests of that
// dial are under way: the dial, which is d, goes on. false: it is not wanted.
func (s *Selector) RoomLost(c Class, n uint64, l Link, d Dialing) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ln := &s.lanes[c]
	if s.closed || ln.dial != n || s.probes[laneSlot(c)].link != l {
		return false
	}
	ln.dialing = &d
	s.roomGone(c)
	return true
}

func (s *Selector) roomGone(c Class) {
	now := s.cfg.Now()
	p := &s.probes[laneSlot(c)]
	p.link = nil
	p.asking = false
	s.lanes[c].retryAt = now + redialAfter
	if p.answered {
		s.lanes[c].retryAt = never
	}
	s.lanes[c].blind = 0
	if s.via[c] == int(p.slot) {
		s.clearLane(c)
	}
	if !s.closed {
		s.step(now)
	}
}

// Open counts a command, transfer or viewer that begins (+1) or ends (-1). A
// side with one open asks on the serving route the whole time.
func (s *Selector) Open(delta int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open += delta
	if !s.closed {
		s.step(s.cfg.Now())
	}
}

// SetPictureHigh says whether the picture now sent is too big for the room.
func (s *Selector) SetPictureHigh(high bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.high = high
	if !high {
		s.fell = false
	}
	if !s.closed {
		s.step(s.cfg.Now())
	}
}

// Tick runs the clock.
func (s *Selector) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.step(s.cfg.Now())
		s.moved.Broadcast() // what waited for company
	}
}

// Status returns the current status.
func (s *Selector) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Unheard is how long nothing at all has proven a route to the peer: since its
// last frame, or since its last answer when it was asked. That a socket opened
// proves nothing, whoever opened it, and neither does data that answers nothing.
func (s *Selector) Unheard() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	if !s.started {
		return 0
	}
	heard := s.startedAt
	for i := range s.probes {
		if p := &s.probes[i]; !p.slot.relay() || s.cfg.Mode != DirectOnly {
			heard = max(heard, p.alive)
		}
	}
	return now - heard
}

// RTT is the round trip of the serving route, 0 before one was measured.
func (s *Selector) RTT() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.via[Interactive]; v != viaNone {
		return s.probes[v].srtt
	}
	return 0
}

// Close ends every route: a blocked Send returns, queues are emptied, dials
// are abandoned and sockets close. It never waits for a peer.
func (s *Selector) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	var links []Link
	for i := range s.probes {
		if l := s.probes[i].link; l != nil {
			links = append(links, l)
			s.probes[i].link = nil
		}
	}
	for l := range s.retired {
		links = append(links, l)
	}
	for c := range s.lanes {
		s.clearLane(Class(c))
		if d := s.lanes[c].dialing; d != nil {
			s.lanes[c].dialing = nil
			d.Cancel()
		}
	}
	s.moved.Broadcast()
	s.mu.Unlock()
	for _, l := range links {
		_ = l.Close()
	}
}

// Made says that the connection of c is there. Until then every packet of c is
// one of a handshake that somebody waits for: none waits for company, and none
// is dropped when the path changes.
func (s *Selector) Made(c Class) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lanes[c].made = true
}

// Begun says that the lease is made, and with it the interactive connection.
// Until then a better route serves as soon as it answers, because nothing runs
// yet that a second move would disturb.
func (s *Selector) Begun() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.begun, s.lanes[Interactive].made = true, true
}

// EndData ends the traffic of the picture and the bulk connection for good.
// What still waits for their sockets is dropped, not sent.
func (s *Selector) EndData() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataOver = true
	for _, c := range []Class{Picture, Bulk} {
		s.clearLane(c)
	}
}

func (s *Selector) clearLane(c Class) {
	ln := &s.lanes[c]
	ln.queue, ln.bytes, ln.signals = nil, 0, nil
	s.moved.Broadcast()
}

// step is the whole decision, run after every event and tick.
func (s *Selector) step(now time.Duration) {
	if gap := now - s.stepped; gap > lapse {
		for i := range s.probes {
			s.probes[i].lapsed(gap, now)
		}
	}
	s.stepped = now
	for l, until := range s.retired {
		if now >= until {
			delete(s.retired, l)
			_ = l.Close()
		}
	}
	s.ask(now)
	s.decide(now)
	s.dialRoom(now)
	s.nudge(now)
	s.pings(now)
	s.publish(now)
}

func (s *Selector) serving(p *probe) bool {
	switch {
	case s.choice == Relay || s.choice == None:
		return p.slot.relay()
	default:
		return p.slot == slot(s.choice)
	}
}

// ask applies the rule of asking to every socket.
func (s *Selector) ask(now time.Duration) {
	for i := range s.probes {
		p := &s.probes[i]
		if p.link == nil {
			p.asking, p.clean = false, never
			continue
		}
		serving := s.serving(p)
		if serving && p.quiet == never && now-max(p.heard, p.opened) > idleSilence && (!p.slot.relay() || p.slot == slotRelay) {
			p.quiet = now
		}
		ask := p.outstanding(now)
		switch {
		case p.slot == slotRelay || !p.slot.relay() && serving:
			ask = ask || serving && s.open > 0
		case p.slot.relay():
			// idle, it asks nothing
		case p.seeking:
			ask = s.better(p, now) // for ever, but not all the time
		default:
			ask = ask || s.better(p, now)
		}
		p.want(ask, now)
		s.judge(p, now)
	}
}

// better says whether to ask on a UDP route that does not serve: for the
// first 15 s, then in bursts, and for as long as a burst is being answered.
func (s *Selector) better(p *probe, now time.Duration) bool {
	if Kind(p.slot) > s.choice && s.bad == never {
		return false
	}
	if now < p.left+askNew {
		return true
	}
	if now >= p.nextTry {
		p.nextTry = now + askAgain
	}
	start := p.nextTry - askAgain
	if now-start < askBurst {
		return true
	}
	// One that was left for its loss must show how much it loses now, which
	// takes six half seconds.
	own, known := p.loss.share(now)
	open := !known || !p.peerLossSeen || max(own, p.peerLoss) < lossReturn
	measuring := p.leftForLoss && open && p.answer > start && !p.silent(now)
	return now-start < 6*askBurst && (measuring || p.clean != never)
}

// judge keeps how long an asked UDP route has been without fault.
func (s *Selector) judge(p *probe, now time.Duration) {
	if p.slot.relay() {
		return
	}
	own, known := p.loss.share(now)
	ok := p.asking && p.answered && !p.seeking && p.answer >= p.since && p.moved == never && !p.silent(now) &&
		max(own, p.peerLoss) < lossReturn && (known && p.peerLossSeen || !p.leftForLoss)
	switch {
	case !ok:
		p.clean = never
	case p.clean == never:
		p.clean = now
	}
	switch v := s.via[Interactive]; {
	case p.silent(now):
		p.proven = false
	case ok && !p.proven:
		p.proven = true
		if v != viaNone && slot(v).relay() && s.second(Interactive, now) == int(p.slot) {
			// What comes now overtakes, on this route, what is still under way
			// in the room, and would wait for it: that goes again here, too.
			s.pathChanged(Interactive)
		}
	}
}

// cleanUDP is the best route before end that has been without fault for a
// second, or at all while the lease is being made.
func (s *Selector) cleanUDP(now time.Duration, end Kind) (Kind, bool) {
	for k := Direct; k < end && k < udpKinds; k++ {
		if c := s.probes[k].clean; c != never && (now-c >= cleanFor || !s.begun) {
			return k, true
		}
	}
	return None, false
}

// fromAnEmptyRoom is the UDP route that answers at this moment while nothing
// was ever heard on this side's room socket: the peer never came to the room,
// so what is sent there is lost, and there is nothing to wait a clean second for.
func (s *Selector) fromAnEmptyRoom(now time.Duration) (Kind, bool) {
	if r := &s.probes[slotRelay]; r.link != nil && r.heard >= r.opened {
		return None, false
	}
	for k := Direct; k < udpKinds; k++ {
		if p := &s.probes[k]; p.clean != never && now-p.answer <= answersNow && !p.leftForLoss {
			return k, true
		}
	}
	return None, false
}

// decide moves the lease between routes.
func (s *Selector) decide(now time.Duration) {
	peerOnRelay := s.peerSeen && s.peer.serving == Relay && s.peer.seq >= s.seq
	switch s.choice {
	case None:
		s.first(now)
	case Relay:
		k, ok := s.cleanUDP(now, Relay)
		if !ok {
			k, ok = s.fromAnEmptyRoom(now)
		}
		if ok && (s.cfg.Caller || s.peer.serving == k) {
			s.move(now, k, false)
			break
		}
		if s.high && !s.fell {
			// It waits where it was; the hold runs while that is silent.
			if v := s.via[Picture]; v != viaNone && !slot(v).relay() {
				if p := &s.probes[v]; p.asking && p.moved == never && !p.leftForLoss && !p.silent(now) {
					s.quietSince = now
				}
			}
			if now-s.quietSince >= pictureHold {
				s.fall()
			}
		}
	default:
		p := &s.probes[s.choice]
		end := s.choice
		if s.badQuiet {
			end = Relay // any route that answers is better than a silent one
		}
		if k, ok := s.cleanUDP(now, end); ok && k != s.choice && s.cfg.Caller {
			s.move(now, k, false)
			break
		}
		own := p.gone(now)
		quiet := own || p.peerAge > p.limit()
		lost, _ := p.loss.share(now)
		lossy := max(lost, p.peerLoss) >= lossLeave
		if quiet && !s.badQuiet {
			s.quietSince = now
			if p.link != nil && p.moved == never {
				s.quietSince = now - p.limit()
			}
			what := "suspect"
			if p.moved != never {
				what = "moved"
			}
			s.observe(now, what, p.slot, !own)
			s.say = true
		}
		if !quiet && s.badQuiet {
			// It came back before the room was open: start over in place, or
			// QUIC sits out its own backoff.
			s.say = true
			if now-s.quietSince >= outageCounted {
				s.reconnects++
			}
			s.reset(p.slot)
		}
		s.badQuiet = quiet
		if !quiet && !lossy && !peerOnRelay {
			s.bad = never
			break
		}
		if s.bad == never {
			s.bad = now
		}
		if s.high && !s.fell && quiet && now-s.quietSince >= pictureHold {
			s.fall()
		}
		if s.cfg.Mode == Auto && s.probes[slotRelay].link != nil {
			p.leftForLoss = lossy && !quiet
			if !quiet {
				s.quietSince = s.bad
			}
			s.move(now, Relay, quiet)
		}
	}
	s.assign(now)
}

// first picks the lease's first route: the Caller takes whichever opens
// first, the Host what the Caller uses.
func (s *Selector) first(now time.Duration) {
	pick := None
	for k := Direct; k < udpKinds; k++ {
		if s.usable(k) && pick == None {
			pick = k
		}
	}
	if pick == None && s.probes[slotRelay].link != nil && s.cfg.Mode != DirectOnly {
		pick = Relay
	}
	if !s.cfg.Caller && s.peerSeen && s.usable(s.peer.serving) {
		pick = s.peer.serving
	}
	if pick != None {
		s.started, s.startedAt = true, now
		s.move(now, pick, false)
		s.switches = 0
	}
}

func (s *Selector) usable(k Kind) bool {
	if k == Relay {
		return s.probes[slotRelay].link != nil && s.cfg.Mode != DirectOnly
	}
	return k < udpKinds && s.probes[k].link != nil && !s.probes[k].seeking
}

// move makes k serve.
func (s *Selector) move(now time.Duration, k Kind, outage bool) {
	if s.choice < udpKinds {
		p := &s.probes[s.choice]
		p.left, p.nextTry = now, now+askNew+askAgain
		p.clean = never
	}
	if outage {
		s.reconnects++
	} else {
		s.switches++
	}
	if k != Relay {
		s.fell = false
		s.want = false
	}
	s.choice, s.say = k, true
	s.bad, s.badQuiet = never, false
	if s.cfg.Caller {
		s.seq++
	}
	s.observe(now, "serve", slot(min(k, Relay)), outage)
}

func (s *Selector) fall() {
	s.fell = true
	if s.cfg.PictureFell != nil {
		s.cfg.PictureFell()
	}
}

// assign gives every class its socket and tells its QUIC connection when that
// is another one.
func (s *Selector) assign(now time.Duration) {
	for c := Class(0); c < Classes; c++ {
		v := viaNone
		udp := viaNone
		for k := Direct; k < udpKinds; k++ {
			if p := &s.probes[k]; p.link != nil && !p.hope && (udp == viaNone || k == s.choice) {
				udp = int(k)
			}
		}
		room := s.inRoom(c)
		switch {
		case s.choice == None:
			// The relay serves once the interactive socket is open.
			if s.cfg.Mode != DirectOnly {
				v = room
			}
		case s.choice != Relay:
			if s.probes[s.choice].link != nil {
				v = int(s.choice)
			}
		case c == Picture && s.high && !s.fell:
			v = udp // too big for the room: it waits out the hold where it was
		case room != viaNone:
			v = room
		default:
			v = udp
		}
		if v == s.via[c] {
			continue
		}
		// What the interactive socket took for c still arrives on it.
		returned := s.via[c] == int(slotRelay) && v == int(laneSlot(c)) && s.probes[slotRelay].link != nil
		s.via[c] = v
		if returned {
			s.moved.Broadcast()
		} else {
			s.startOver(c)
		}
	}
}

// inRoom is the room socket that c goes on: its own once the peer has been at
// the other end of it, and before that the interactive one, where a new
// connection need not wait for a socket.
func (s *Selector) inRoom(c Class) int {
	p := &s.probes[laneSlot(c)]
	switch {
	case p.link != nil && (c == Interactive || p.heard >= p.opened || p.there):
		return int(p.slot)
	case c != Interactive && s.probes[slotRelay].link != nil:
		return int(slotRelay)
	}
	return viaNone
}

// startOver drops what waits for the room socket of c, and QUIC sends it
// again. A connection that is still being made cannot be told to, so what it
// has sent goes on.
func (s *Selector) startOver(c Class) {
	s.dropQueue(c)
	s.pathChanged(c)
}

func (s *Selector) dropQueue(c Class) {
	if s.lanes[c].made {
		s.clearLane(c)
	}
}

func (s *Selector) pathChanged(c Class) {
	s.lanes[c].asksAt = never // it starts over: what it sends from now on is owed an answer
	v := s.via[c]
	if v == viaNone || s.cfg.PathChanged == nil {
		return
	}
	w := int64(0)
	if slot(v).relay() {
		w = roomWindow[c]
	}
	s.cfg.PathChanged(c, w)
}

// reset tells every connection that uses socket x that it is another one now.
func (s *Selector) reset(x slot) {
	for c := Class(0); c < Classes; c++ {
		if s.via[c] == int(x) {
			if x.relay() {
				s.startOver(c)
			} else {
				s.pathChanged(c)
			}
		}
	}
}

// nudge starts a connection over that hears nothing on a route which answers.
// Loss without congestion leaves QUIC a window of two packets, and each pair
// that is lost costs a probe timeout, twice as long every time: a keyframe
// then takes a second. The route's own pings, twenty a second, show that the
// path works. A route suspected of silence is left alone: the end of that, one
// way or the other, starts the connection over by itself.
func (s *Selector) nudge(now time.Duration) {
	if s.bad != never && s.badQuiet {
		return
	}
	for c := Class(0); c < Classes; c++ {
		ln, v := &s.lanes[c], s.via[c]
		if v == viaNone || slot(v).relay() || ln.asksAt == never || ln.nudged >= nudges {
			continue
		}
		p := &s.probes[v]
		if !p.asking || !p.answered || p.silent(now) || now-p.answer > answersNow || now-ln.asksAt < unansweredFor+p.rtt()*3/2 {
			continue
		}
		ln.nudged++
		s.pathChanged(c)
	}
}

// roomWanted says whether this side holds room sockets.
func (s *Selector) roomWanted() bool {
	switch {
	case s.cfg.Mode == RelayOnly:
		return true
	case s.choice == None:
		return s.want
	case s.choice == Relay:
		return true
	default:
		return s.bad != never
	}
}

// dialRoom dials, replaces, gives up and leaves the room's sockets.
func (s *Selector) dialRoom(now time.Duration) {
	roomWanted := s.roomWanted()
	// A side hangs up once the peer has left the room too; closing earlier
	// would lose its last acknowledgements.
	peerLeft := s.peerSeen && s.peer.serving != Relay
	answered := s.choice != None && s.choice != Relay && !s.probes[s.choice].gone(now)
	for c := Class(0); c < Classes; c++ {
		ln, p := &s.lanes[c], &s.probes[laneSlot(c)]
		if s.cfg.Mode == DirectOnly && c != Interactive {
			continue
		}
		wanted := roomWanted && ln.used
		silent := p.link != nil && p.silent(now)
		if silent && (!p.answered || !s.begun) && now-p.opened < freshDial {
			// Just opened: the peer may not be there yet, or its first large
			// packet, or this side's, is on its way for the fourth time
			// (relayproto.LargePacket). On another socket that would begin anew.
			silent = false
		}
		if wanted && silent && p.suspect == never {
			s.observe(now, "suspect", p.slot, p.silence(now) <= p.limit())
			p.suspect, p.kick = now, true
			s.say = true // on the other sockets too: the peer's may be the dead one
		}
		dead := p.link == nil || p.moved != never || p.suspect != never
		switch {
		case wanted && dead && ln.dialing == nil && now >= ln.retryAt:
			s.observe(now, "dial", p.slot, answered)
			s.dials++
			ln.dial = s.dials
			d := s.cfg.Dial(c, ln.dial)
			ln.dialing = &d
		case ln.dialing != nil && (!wanted || !dead && (ln.dialing.Asked == nil || !ln.dialing.Asked())):
			s.observe(now, "dial_given_up", p.slot, false)
			d := ln.dialing
			ln.dialing, ln.dial, ln.retryAt = nil, 0, never
			d.Cancel()
		}
		if !wanted && p.link != nil && peerLeft {
			s.observe(now, "room_left", p.slot, false)
			l := p.link
			p.link, p.asking, p.there = nil, false, false
			ln.dial = 0
			s.dropQueue(c)
			_ = l.Close()
		}
	}
}

// pings sends what is due.
func (s *Selector) pings(now time.Duration) {
	for i := range s.probes {
		p := &s.probes[i]
		if p.link == nil {
			continue
		}
		main := s.serving(p) && (!p.slot.relay() || p.slot == slotRelay)
		if s.say && (!p.slot.relay() || p.slot == slotRelay) {
			p.kick = true
		}
		if !p.due(now, main) {
			continue
		}
		if p.slot.relay() {
			s.moved.Broadcast() // its writer composes the ping
			continue
		}
		p.kick = false
		_ = p.link.(UDPLink).Ask(s.pingFrame(p, now))
	}
	s.say = false
}

func (s *Selector) statement(p *probe, now time.Duration) ping {
	s.pingNo++
	st := ping{n: s.pingNo, seq: s.seq, serving: s.choice, sent: micros(now), echo: p.peerSent}
	if now-p.peerSentAt > echoFor {
		st.echo = 0
	}
	if p.peerSent != 0 {
		st.hold = micros(now - p.peerSentAt)
	}
	for i := range s.probes {
		q := &s.probes[i]
		st.ages[i] = uint16(min(q.silence(now)/time.Millisecond, ageSuspect))
		if q.silence(now) > q.limit() {
			st.ages[i] = ageSuspect // whatever the peer's own limit is
		}
		st.joins[i] = q.join
		if i < udpKinds {
			st.loss[i] = lossUnknown
			if l, ok := q.loss.share(now); ok {
				st.loss[i] = uint8(l)
			}
		}
	}
	return st
}

func micros(d time.Duration) uint32 { return uint32(ticks(d)) }

func ticks(d time.Duration) int64 { return int64(d/time.Microsecond) | 1 }

// asked is when this side sent the ping that echo names, in ticks. The clock of
// a ping starts over every 71 minutes, and no echo is as old (echoFor); a
// question can be, so only the full clock tells which of the two came first.
func asked(echo uint32, now time.Duration) int64 {
	return ticks(now) - int64(micros(now)-echo)
}

func (s *Selector) head(p *probe, typ byte, c Class, now time.Duration) header {
	p.tx++
	// Data in the room asks from its first frame on: an ask that came after it
	// would wait behind all of it.
	ask := p.asking || typ == typeData && p.slot.relay()
	return header{typ: typ, class: c, ask: ask, heard: p.hears(now), counter: p.tx}
}

func (s *Selector) pingFrame(p *probe, now time.Duration) []byte {
	st := s.statement(p, now)
	b := make([]byte, headerBytes, headerBytes+pingBytes)
	b = st.append(b)
	c := Interactive
	if p.slot.relay() {
		c = Class(p.slot - slotRelay)
	}
	s.cfg.Keys.putHeader(b, p.slot, s.head(p, typePing, c, now))
	p.wrote(now, true)
	return b
}

func (s *Selector) signalFrame(p *probe, msg []byte, now time.Duration) []byte {
	h := s.head(p, typeSignal, Interactive, now)
	sealed := s.cfg.Keys.sealSignal(p.slot, h.counter, msg)
	b := append(make([]byte, headerBytes, headerBytes+len(sealed)), sealed...)
	s.cfg.Keys.putHeader(b, p.slot, h)
	p.wrote(now, true)
	return b
}

// SendSignal sends msg to the peer's Signal, sealed, over whatever works now.
// It may be lost: whoever needs an answer sends again.
func (s *Selector) SendSignal(msg []byte) bool {
	if len(msg) > MaxSignal {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	now := s.cfg.Now()
	sent := false
	for i := range s.probes[:slotRelay+1] {
		p := &s.probes[i]
		if p.link == nil || p.seeking || p.silent(now) {
			continue
		}
		if p.slot.relay() {
			ln := &s.lanes[Interactive]
			if len(ln.signals) >= maxSignals {
				continue
			}
			ln.signals = append(ln.signals, append([]byte(nil), msg...))
			s.moved.Broadcast()
		} else {
			_ = p.link.Send(s.signalFrame(p, msg, now))
		}
		sent = true
	}
	return sent
}

func (s *Selector) over(c Class) bool { return s.dataOver && c != Interactive }

// Send sends one QUIC packet of class c on the route that serves. In the room
// it waits while the socket is behind. Without a route the packet is dropped:
// QUIC sends it again.
func (s *Selector) Send(c Class, pkt []byte) error {
	if len(pkt) > MaxPacket {
		return errFrame
	}
	s.mu.Lock()
	s.use(c)
	v := s.via[c]
	for v != viaNone && slot(v).relay() && s.lanes[c].bytes >= queueLimit && !s.closed && !s.over(c) {
		s.moved.Wait()
		v = s.via[c]
	}
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if v == viaNone || s.over(c) {
		s.mu.Unlock()
		return nil
	}
	now := s.cfg.Now()
	if len(pkt) >= noAck && s.lanes[c].asksAt == never {
		s.lanes[c].asksAt = now
	}
	udp := viaNone
	if slot(v).relay() {
		ln := &s.lanes[c]
		if len(ln.queue) == 0 {
			ln.firstAt = now
		}
		ln.queue = append(ln.queue, append([]byte(nil), pkt...))
		ln.bytes += len(pkt)
		s.moved.Broadcast()
		udp = s.second(c, now)
	} else {
		udp = v
	}
	if udp == viaNone {
		s.mu.Unlock()
		return nil
	}
	p := &s.probes[udp]
	link, h := p.link, s.head(p, typeData, c, now)
	p.wrote(now, false)
	s.mu.Unlock()
	b := make([]byte, headerBytes+len(pkt))
	copy(b[headerBytes:], pkt)
	s.cfg.Keys.putHeader(b, p.slot, h)
	_ = link.Send(b)
	return nil
}

// use gives c a socket of its own in the room, from its first packet on.
func (s *Selector) use(c Class) {
	if !s.lanes[c].used && !s.closed {
		s.lanes[c].used = true
		s.step(s.cfg.Now())
	}
}

// second is the UDP route that carries a second copy while the room serves:
// for interactive packets, and for the Caller's picture acknowledgements.
// QUIC drops whichever comes later.
func (s *Selector) second(c Class, now time.Duration) int {
	if c != Interactive && (c != Picture || !s.cfg.Caller) {
		return viaNone
	}
	for k := Direct; k < udpKinds; k++ {
		if p := &s.probes[k]; s.usable(k) && now-p.left < bothWaysFor {
			return int(k)
		}
	}
	return viaNone
}

// message composes the next room message for link l of c, or nil when there
// is nothing to say.
func (s *Selector) message(c Class, now time.Duration) []byte {
	p, ln := &s.probes[laneSlot(c)], &s.lanes[c]
	if len(ln.signals) > 0 {
		msg := ln.signals[0]
		ln.signals = ln.signals[1:]
		return s.signalFrame(p, msg, now)
	}
	main := s.serving(p) && c == Interactive
	if p.due(now, main) {
		p.kick = false
		return s.pingFrame(p, now)
	}
	if p.heard < p.opened && ln.blind >= blindLimit[c] {
		return nil // the peer may not be there
	}
	if c != Interactive {
		if s.via[c] == int(slotRelay) {
			return nil // the interactive socket has it
		}
		return s.data(p, c, maxMessage, now)
	}
	b := s.data(p, c, maxMessage, now)
	for k := c + 1; k < Classes && b == nil; k++ {
		if s.via[k] == int(slotRelay) {
			b = s.data(p, k, min(maxMessage, borrowLimit-s.lanes[k].blind), now)
		}
	}
	return b
}

// data composes a room message for p, of most bytes, of what waits in the queue
// of c. nil: nothing does, or not even one packet fits.
func (s *Selector) data(p *probe, c Class, most int, now time.Duration) []byte {
	ln := &s.lanes[c]
	if len(ln.queue) == 0 || s.lingers(c, now) || headerBytes+2+len(ln.queue[0]) > most {
		return nil
	}
	b := make([]byte, headerBytes, min(headerBytes+ln.bytes+2*len(ln.queue), most))
	n := 0
	for ; n < len(ln.queue); n++ {
		q := ln.queue[n]
		if len(b)+2+len(q) > most {
			break
		}
		b = append(b, byte(len(q)>>8), byte(len(q)))
		b = append(b, q...)
		ln.bytes -= len(q)
	}
	ln.queue = ln.queue[n:]
	ln.firstAt, ln.wroteAt = now, now
	ln.blind += len(b)
	s.cfg.Keys.putHeader(b, p.slot, s.head(p, typeData, c, now))
	p.wrote(now, false)
	s.moved.Broadcast()
	return b
}

// lingers reports whether what is queued for the room socket of c waits for
// company. Nothing does before the connection of c is made: that waits for it.
func (s *Selector) lingers(c Class, now time.Duration) bool {
	ln := &s.lanes[c]
	if !ln.made {
		return false
	}
	switch c {
	case Bulk:
		return ln.bytes < bulkBatch && now-ln.firstAt < bulkLinger
	case Picture:
		return s.cfg.Caller && ln.bytes < noAck && now-ln.wroteAt < ackLinger
	}
	return false
}

// RunRoom writes the messages of c to l until l is replaced or fails.
func (s *Selector) RunRoom(c Class, l Link) {
	for {
		s.mu.Lock()
		var b []byte
		for !s.closed && s.probes[laneSlot(c)].link == l {
			if b = s.message(c, s.cfg.Now()); b != nil {
				s.lanes[c].writing++
				break
			}
			s.moved.Wait()
		}
		s.mu.Unlock()
		if b == nil {
			return
		}
		err := l.Send(b)
		s.mu.Lock()
		s.lanes[c].writing--
		s.moved.Broadcast()
		s.mu.Unlock()
		if err != nil {
			s.RoomClosed(c, l)
			return
		}
	}
}

// Flush waits at most limit until the room socket of c has taken everything
// that was sent on it.
func (s *Selector) Flush(c Class, limit time.Duration) {
	var over bool
	defer time.AfterFunc(limit, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		over = true
		s.moved.Broadcast()
	}).Stop()
	s.mu.Lock()
	defer s.mu.Unlock()
	ln := &s.lanes[c]
	for !over && !s.closed && s.probes[laneSlot(c)].link != nil && (len(ln.queue) > 0 || ln.writing > 0) {
		s.moved.Wait()
	}
}

// Receive takes a frame that arrived on way w of a UDP route and calls deliver
// for its packets. A frame that does not prove itself is dropped. One that does
// counts on whichever way it came; only way decides where the route goes.
func (s *Selector) Receive(k Kind, l UDPLink, w Way, frame []byte, deliver func(Class, []byte)) {
	s.receive(slot(k), l, w, frame, deliver)
}

// ReceiveRoom is Receive for a message from room socket l of c.
func (s *Selector) ReceiveRoom(c Class, l Link, msg []byte, deliver func(Class, []byte)) {
	s.receive(laneSlot(c), l, nil, msg, deliver)
}

func (s *Selector) receive(x slot, l Link, w Way, frame []byte, deliver func(Class, []byte)) {
	if len(frame) > maxMessage {
		return
	}
	h, body, err := s.cfg.Keys.open(x, frame)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	now := s.cfg.Now()
	p := &s.probes[x]
	if !p.seen.first(h.counter) {
		s.mu.Unlock()
		return
	}
	// What still arrives on a replaced socket is delivered, but says nothing
	// about the new one.
	first := x.relay() && p.heard < p.opened
	if p.link == l && p.take(h, now) {
		if first {
			// What this side said when it opened its socket was lost if the
			// peer's was not there yet, and the peer waits to hear something.
			p.kick = true
			s.observe(now, "met", p.slot, false)
		}
		s.met = s.met || !x.relay() && !p.hope || x == slotRelay && s.cfg.Mode != DirectOnly
		switch h.typ {
		case typeData:
			s.lanes[h.class].asksAt, s.lanes[h.class].nudged = never, 0
			s.use(h.class)
			if x.relay() && h.class != Interactive && len(body) >= noAck {
				p.flow = now
			}
		case typePing:
			if st, err := parsePing(body); err == nil {
				s.hear(p, w, st, now)
			}
		case typeSignal:
			if msg, err := s.cfg.Keys.openSignal(x, h.counter, body); err == nil && s.cfg.Signal != nil {
				s.cfg.Signal(msg)
			}
		}
		// A data frame that changes nothing leaves the decision to the clock.
		if h.typ != typeData || p.kick || s.bad != never || s.choice == None {
			s.step(now)
		}
	}
	s.mu.Unlock()
	if h.typ == typeData && !(x.relay() && s.cfg.Mode == DirectOnly) {
		_ = packets(x, body, func(pkt []byte) { deliver(h.class, pkt) })
	}
}

// way judges a ping by where it came from. A UDP link follows the peer to
// another way in one case only: the peer says that it came in anew, or this side
// did, and the ping proves the way. Until then the peer gets one answer for a
// ping, as long as that, and everything else goes on where it was.
func (s *Selector) way(p *probe, w Way, st ping, now time.Duration) {
	anew := int8(st.joins[p.slot]-p.peerJoin) > 0
	switch {
	case !p.seeking && w == nil:
		p.peerJoin = st.joins[p.slot]
	case !p.seeking && !anew:
	case p.proves(w, st, now):
		followed := !p.seeking
		if !p.link.(UDPLink).Settle(w) {
			return
		}
		p.peerJoin = st.joins[p.slot]
		p.hope, p.seeking, p.tried = false, false, nil
		p.srtt, p.loss = 0, lossMeter{}              // of the way before
		p.asking = false                             // the count of silence starts over
		p.kick = true                                // the peer waits for the proof
		p.left, p.nextTry = now, now+askNew+askAgain // it is new, whoever asked
		s.observe(now, "settled", p.slot, followed)
		if s.cfg.Changed != nil {
			s.cfg.Changed(s.last) // the route may be of another kind there
		}
		if followed {
			s.reset(p.slot)
		}
	case w != nil && p.mayAnswer(w, now):
		_ = p.link.(UDPLink).Answer(w, s.pingFrame(p, now))
	}
}

// hear takes the peer's statement, which came on way w.
func (s *Selector) hear(p *probe, w Way, st ping, now time.Duration) {
	if st.echo != 0 {
		defer p.echoed(st.echo, st.hold, now) // after the peer's silence below
	}
	p.peerSent, p.peerSentAt = st.sent, now
	if !p.slot.relay() {
		s.way(p, w, st, now)
	}
	if s.peerSeen && int32(st.n-s.peer.n) <= 0 {
		return // an older statement that took the slower route
	}
	s.peer, s.peerSeen = st, true
	for i := range s.probes {
		q := &s.probes[i]
		q.peerAge = time.Duration(st.ages[i]) * time.Millisecond
		if q.slot.relay() && now-q.opened < q.rtt()+q.limit() {
			q.peerAge = 0 // it speaks of the socket this one replaced
		}
		if i < udpKinds {
			q.peerLossSeen = st.loss[i] != lossUnknown
			q.peerLoss = 0
			if q.peerLossSeen {
				q.peerLoss = int(st.loss[i])
			}
		}
		if q.slot.relay() && st.joins[i] != q.peerJoin {
			q.peerJoin, q.there = st.joins[i], true
			q.kick = true // the peer's new socket has not heard anything yet
			s.reset(q.slot)
		}
	}
	if s.cfg.Caller || int32(st.seq-s.seq) <= 0 {
		return
	}
	// The Caller chose again: follow it if this side can. If it cannot yet, the
	// choice stays unread, and the next ping brings it again.
	if s.choice != st.serving {
		if s.choice == None || !s.usable(st.serving) || st.serving != Relay && s.probes[st.serving].silent(now) {
			return
		}
		if s.bad == never {
			s.quietSince = now
		}
		s.move(now, st.serving, st.serving == Relay)
	}
	s.seq = st.seq
}

func (s *Selector) publish(now time.Duration) {
	st := Status{Serving: s.choice, Epoch: max(s.seq, 1), Reconnects: s.reconnects, Switches: s.switches}
	if s.started {
		v := s.via[Interactive]
		st.Met, st.Blind = s.met, !s.met && v != viaNone && slot(v).relay()
	}
	switch {
	case s.choice == Relay:
		p := &s.probes[slotRelay]
		st.Reconnecting = p.link == nil || p.silent(now)
	case s.choice < udpKinds:
		st.Reconnecting = s.badQuiet
	}
	if st != s.last {
		s.last = st
		if s.cfg.Changed != nil {
			s.cfg.Changed(st)
		}
	}
}
