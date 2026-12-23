package route

import (
	"slices"
	"time"
)

const never = time.Duration(-1 << 62)

// probe is what one side knows about one of its sockets. The rule of asking,
// answers and silence lives here, once, for every route:
//
//   - A side asks while it needs to know whether the socket works. Every frame
//     says whether its sender asks and whether it has heard this side ask.
//   - An answer is a frame whose sender has heard this side ask. Hearing the
//     peer alone never proves that this side's own direction works.
//   - Silence is counted only while asking, from the last answer or from one
//     round trip after the asking began, whichever is later. On a picture or
//     bulk socket of the room the peer's data puts it off, for flowGrace at
//     most.
type probe struct {
	slot slot
	link Link

	asking bool
	since  time.Duration // when the asking began

	// Why a side asks until it is answered, each the moment the question came
	// up, or never. Only a round trip that began after that moment answers it:
	// a peer goes on saying "I have heard you ask" for a while after the last
	// time it did.
	traffic time.Duration // sent something
	quiet   time.Duration // heard nothing for idleSilence
	fresh   time.Duration // came in anew; asks for askNew at most
	moved   time.Duration // this side's address changed
	suspect time.Duration // found this room socket silent

	opened   time.Duration // when the link was opened
	answered bool          // since then
	proven   bool          // answered since it opened or was last silent
	heard    time.Duration
	alive    time.Duration // the last frame that proved a route to the peer
	flow     time.Duration // the last data here that may hold up an answer
	answer   time.Duration
	asked    time.Duration // when the peer was last heard asking
	sent     time.Duration
	pinged   time.Duration
	kick     bool // ping at the next step whatever the interval

	srtt         time.Duration
	peerSent     uint32 // what the peer's last ping here said, to echo
	peerSentAt   time.Duration
	tx, rx       uint64 // counters; they outlive the link
	seen         window
	join         uint8 // how often this side came in anew
	peerJoin     uint8
	peerAge      time.Duration // the peer's silence here, by its newest statement
	peerLoss     int           // percent the peer misses here
	peerLossSeen bool          // it has measured that
	loss         lossMeter
	clean        time.Duration // since when an asked route has answered without fault
	left         time.Duration // when it stopped serving, or began to be tried
	leftForLoss  bool
	nextTry      time.Duration
}

func newProbe(s slot) probe {
	p := probe{slot: s, heard: never, alive: never, flow: never, answer: never, asked: never, sent: never, pinged: never, clean: never, left: never, nextTry: never}
	p.settle()
	return p
}

// settle drops every question.
func (p *probe) settle() {
	p.traffic, p.quiet, p.fresh, p.moved, p.suspect = never, never, never, never, never
}

// open starts over on a new link. Counters go on: a key never sees one twice.
func (p *probe) open(l Link, now time.Duration) {
	p.link = l
	p.settle()
	p.asking, p.answered, p.proven = false, false, false
	p.answer, p.asked, p.clean, p.flow = never, never, never, never
	p.sent, p.pinged = never, never
	p.opened = now
	p.peerAge, p.peerLoss, p.peerLossSeen = 0, 0, false
	p.loss = lossMeter{}
	p.kick = true
}

func (p *probe) rtt() time.Duration {
	if p.srtt == 0 {
		return guessRTT
	}
	return p.srtt
}

// limit is the silence that makes the socket suspect.
func (p *probe) limit() time.Duration {
	if p.slot.relay() {
		return max(silenceRoom, p.rtt()*3/2)
	}
	return silenceUDP
}

// silence is how long this side has gone without an answer it asked for. While
// the peer's data comes through, the answer may only be queued behind it. That
// holds for as long as a full socket takes to drain, not for as long as data
// comes: whoever holds the room can keep data and let it out slowly.
func (p *probe) silence(now time.Duration) time.Duration {
	if !p.asking || p.link == nil {
		return 0
	}
	from := max(p.answer, p.since+p.rtt())
	return max(0, now-max(from, min(p.flow, from+flowGrace)))
}

// lapsed takes gap, in which this side did not run, off the silence: what
// arrived in it was not looked at yet.
func (p *probe) lapsed(gap, now time.Duration) {
	if silence := p.silence(now); silence > 0 {
		p.since = now - max(silence-gap, 0) - p.rtt()
	}
}

// silent reports the socket suspect, by this side's evidence or the peer's.
func (p *probe) silent(now time.Duration) bool {
	return p.silence(now) > p.limit() || p.peerAge > p.limit()
}

// hears reports whether a frame sent now is an answer.
func (p *probe) hears(now time.Duration) bool {
	if p.slot.relay() {
		return now-p.asked < answerForRoom
	}
	return now-p.asked < answerFor
}

// want updates whether this side asks here.
func (p *probe) want(ask bool, now time.Duration) {
	if ask && !p.asking {
		p.since, p.kick = now, true
	}
	p.asking = ask
}

// outstanding reports a question without its answer.
func (p *probe) outstanding(now time.Duration) bool {
	return p.traffic != never || p.quiet != never || p.moved != never || p.suspect != never || p.fresh != never && now-p.fresh < askNew
}

// window knows which counters have come, as far as windowBits below the
// highest. It is what keeps a copy of a frame from counting, or being
// delivered, a second time.
type window struct {
	top  uint64
	bits [windowBits / 64]uint64
}

const windowBits = 4096

// first reports whether counter n came for the first time. It takes one too
// old to tell for a copy.
func (w *window) first(n uint64) bool {
	if n > w.top {
		for i := w.top/64 + 1; i <= n/64 && i <= w.top/64+uint64(len(w.bits)); i++ {
			w.bits[i%uint64(len(w.bits))] = 0
		}
		w.top = n
	} else if n/64+uint64(len(w.bits)) <= w.top/64 {
		return false
	}
	word, bit := &w.bits[n/64%uint64(len(w.bits))], uint64(1)<<(n%64)
	if *word&bit != 0 {
		return false
	}
	*word |= bit
	return true
}

// take records an authenticated frame that came for the first time and
// reports whether it is newer than everything before it. Only then does it
// count as evidence.
func (p *probe) take(h header, now time.Duration) bool {
	if !p.slot.relay() {
		p.loss.got(h.counter, now)
	}
	if h.counter <= p.rx {
		return false
	}
	p.rx = h.counter
	p.heard = now
	if h.ask {
		if !p.hears(now) {
			p.kick = true // answer the first ask at once
		}
		p.asked = now
	}
	if h.heard {
		p.answer, p.answered = now, true
	}
	// A picture or bulk socket that asks nothing never finds out that it is
	// dead, so only an answer proves it.
	if h.heard || !p.asking && p.slot <= slotRelay {
		p.alive = now
	}
	return true
}

// wrote records a frame of this side.
func (p *probe) wrote(now time.Duration, isPing bool) {
	p.sent = now
	if isPing {
		p.pinged = now
	} else {
		p.traffic = now
	}
}

// due reports whether a ping must go out now.
func (p *probe) due(now time.Duration, serving bool) bool {
	if p.kick {
		return true
	}
	fast := p.asking || p.hears(now)
	switch {
	case p.slot.relay() && p.suspect != never:
		return now-p.pinged >= pingAskedRoom
	case p.slot.relay() && fast:
		return now-p.sent >= pingAskedRoom || now-p.pinged >= pingIdle
	case fast && p.peerLoss > 0:
		return now-p.pinged >= pingAsked/2 // the peer misses some: make up for it
	case fast:
		return now-p.pinged >= pingAsked
	default:
		return serving && now-p.pinged >= pingIdle
	}
}

// echoed takes the peer's echo of the clock in an earlier ping of this side,
// which answers every question older than that ping.
func (p *probe) echoed(echo, hold uint32, now time.Duration) {
	p.sample(time.Duration(micros(now)-echo-hold) * time.Microsecond)
	for _, q := range []*time.Duration{&p.traffic, &p.quiet, &p.fresh, &p.moved, &p.suspect} {
		if q == &p.suspect && p.peerAge > p.limit() {
			continue // it works for this side alone
		}
		if *q != never && int32(echo-micros(*q)) >= 0 {
			*q = never
		}
	}
}

func (p *probe) sample(rtt time.Duration) {
	switch {
	case rtt < 0 || rtt > 30*time.Second:
	case p.srtt == 0:
		p.srtt = max(rtt, time.Microsecond)
	default:
		p.srtt += (rtt - p.srtt) / 8
	}
}

// lossMeter reads the share of lost frames from the gaps in a UDP route's
// counter, over the last ten half seconds.
type lossMeter struct {
	next uint64
	slot [10]struct {
		at        int64
		got, lost int
	}
}

const (
	lossSlot = 500 * time.Millisecond
	// lossFrames is how many frames a half second must have had to count. An
	// asked route has ten; an idle one has at most one, and losing that one
	// says nothing.
	lossFrames = 5
)

func (m *lossMeter) got(counter uint64, now time.Duration) {
	at := int64(now / lossSlot)
	s := &m.slot[at%int64(len(m.slot))]
	if s.at != at {
		*s = struct {
			at        int64
			got, lost int
		}{at: at}
	}
	s.got++
	switch {
	case m.next == 0 || counter >= m.next:
		if m.next != 0 {
			s.lost += int(min(counter-m.next, 1<<16))
		}
		m.next = counter + 1
	case s.lost > 0:
		s.lost-- // late, not lost
	}
}

// share is the lost share in percent; ok is false until six half seconds
// carried enough frames. It is the median half second, which a stall does not
// move, or the share of all of them if that is less: the median alone reads a
// tenth lost as a quarter now and then.
func (m *lossMeter) share(now time.Duration) (percent int, ok bool) {
	at := int64(now / lossSlot)
	var v []int
	got, lost := 0, 0
	for _, s := range m.slot {
		if s.got+s.lost >= lossFrames && at-s.at < int64(len(m.slot)) {
			v = append(v, 100*s.lost/(s.got+s.lost))
			got, lost = got+s.got, lost+s.lost
		}
	}
	if len(v) < 6 {
		return 0, false
	}
	slices.Sort(v)
	return min(v[len(v)/2], 100*lost/(got+lost)), true
}
