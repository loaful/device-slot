package leaseconn

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// FirstRound runs a round whose candidates travel on the caller's own channel,
// before the lease has any, and installs the route it finds.
func (c *Conn) FirstRound(ctx context.Context, r lend.RoundRequest) (*tunnel.PathAttribution, error) {
	u, a, err := c.cfg.Round(ctx, r)
	if err != nil {
		if u != nil {
			c.addHope(u)
		}
		return a, err
	}
	return a, c.AddRoute(u)
}

// Later rounds use the routes themselves: a wave of candidates travels as
// sealed signals, which pass on any route that still works and, on a lease
// without a relay, through the room. A signal is
// [type][kind][round u32][wave][part][parts] and a part of the wave's JSON.
// Whoever sends a wave repeats each part until it is acknowledged.
//
// The Caller begins every round and numbers it; the Host asks for one when its
// own addresses changed, or when it has a TURN server and no route over it.
const (
	sigWant byte = 1 + iota
	sigWave
	sigAck

	sigHeader   = 9
	sigPart     = route.MaxSignal - sigHeader
	sigMaxParts = 4

	sigAgain     = 250 * time.Millisecond
	pollEvery    = 100 * time.Millisecond
	roundTimeout = 10 * time.Second
	wantFor      = 15 * time.Second
	roundAgain   = 15 * time.Second       // without direct, and after a round that found nothing,
	roundSlowest = 60 * time.Second       // twice as long each time, up to this
	roundApart   = 500 * time.Millisecond // between two the Host lets begin
	rebindFirst  = 500 * time.Millisecond // for the direct route over new sockets, before a round
)

var classes = [2]lend.PathClass{route.Direct: lend.ClassDirect, route.TURN: lend.ClassTURN}

type part struct{ wave, part byte }

// sideRound is one running round of one kind.
type sideRound struct {
	id     uint32
	cancel context.CancelFunc
	remote chan lend.PathCandidates
	parts  [2][][]byte // of the peer's waves
	given  int         // waves passed on, in order
	over   bool
	done   chan struct{}
	acked  map[part]bool
	ack    chan struct{} // closed at the next acknowledgement
	waves  byte
}

type kindRounds struct {
	last  uint32 // highest round seen (Host) or begun (Caller)
	cur   *sideRound
	begun time.Time
	kick  chan struct{} // Caller: begin a round now
}

type rounds struct {
	c     *Conn
	in    chan []byte
	wg    sync.WaitGroup
	mu    sync.Mutex
	kinds [2]kindRounds

	addresses string // before the first round, so that no later change is missed
}

func newRounds(c *Conn) *rounds {
	r := &rounds{c: c, in: make(chan []byte, 64)}
	if c.cfg.Addresses != nil {
		r.addresses = c.cfg.Addresses()
	}
	for i := range r.kinds {
		r.kinds[i].kick = make(chan struct{}, 1)
	}
	return r
}

// receive runs under the selector's lock.
func (r *rounds) receive(msg []byte) {
	select {
	case r.in <- append([]byte(nil), msg...):
	default: // the peer repeats it
	}
}

func (r *rounds) wait() { r.wg.Wait() }

func (r *rounds) begin() {
	if r.c.cfg.Round == nil {
		return
	}
	r.wg.Go(r.read)
	if r.c.cfg.Addresses != nil {
		r.wg.Go(r.watch)
	}
	if r.c.cfg.Caller {
		r.wg.Go(func() { r.drive(route.Direct) })
		r.wg.Go(func() { r.drive(route.TURN) })
	} else if r.c.cfg.TURN {
		r.wg.Go(r.offerTURN)
	}
}

// watch follows this side's addresses. The direct route moves its sockets to
// the new ones and is mostly found again over them, before a round could begin.
// A round makes a new one where it is not, as behind a NAT that lets nothing in,
// and for TURN, whose allocation knows only the old address.
func (r *rounds) watch() {
	last := r.addresses
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-r.c.access.Done():
			return
		case <-t.C:
		}
		now := r.c.cfg.Addresses()
		if now == last {
			continue
		}
		last = now
		moved := r.c.rebind()
		r.c.sel.AddressChanged()
		if now == "" {
			continue // nothing to make a round with
		}
		for k := range r.kinds {
			k := route.Kind(k)
			if k == route.TURN && !r.c.cfg.TURN && !r.c.hadTURN() {
				continue
			}
			r.wg.Go(func() {
				if k == route.Direct && moved && r.found(k) {
					return
				}
				if r.c.cfg.Caller {
					wake(r.kinds[k].kick)
				} else {
					r.want(k)
				}
			})
		}
	}
}

// found waits a moment for route k to answer over its new sockets.
func (r *rounds) found(k route.Kind) bool {
	select {
	case <-r.c.access.Done():
		return true
	case <-time.After(rebindFirst):
		return !r.c.sel.Seeking(k)
	}
}

// rebind moves the sockets of the UDP routes to this side's new addresses, and
// says whether the direct one can be found again over them.
func (c *Conn) rebind() (direct bool) {
	c.mu.Lock()
	routes := c.routes
	c.mu.Unlock()
	for k, r := range routes {
		if r != nil && r.Rebind() && k == int(route.Direct) {
			direct = true
		}
	}
	return direct
}

// hadTURN reports whether a route over the Host's TURN server was ever found.
// Only the Host knows that it has one, so it asks for the first round.
func (c *Conn) hadTURN() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.routes[route.TURN] != nil
}

// want asks the Caller for a round until one begins.
func (r *rounds) want(k route.Kind) {
	r.mu.Lock()
	before := r.kinds[k].last
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.c.access, wantFor)
	defer cancel()
	for {
		r.mu.Lock()
		begun := r.kinds[k].last != before
		r.mu.Unlock()
		if begun {
			return
		}
		wait := pollEvery
		if r.c.sel.SendSignal(signal(sigWant, k, before, part{}, 0, nil)) {
			wait = sigAgain
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// offerTURN asks for a TURN round while only the relay serves.
func (r *rounds) offerTURN() {
	var timer roundTimer
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-r.c.access.Done():
			return
		case now := <-t.C:
			if timer.due(now, r.c.sel.Status().Serving > route.TURN) {
				r.want(route.TURN)
			}
		}
	}
}

// roundTimer says when a lesser route has served long enough for another
// round. A better route that stalls for less comes back by itself; a round would
// put a new one in its place.
type roundTimer struct {
	since time.Time // a lesser route serves, or the last round was due; zero: none does
	again time.Duration
}

func (t *roundTimer) due(now time.Time, lesser bool) bool {
	switch {
	case !lesser:
		*t = roundTimer{}
	case t.since.IsZero():
		*t = roundTimer{now, roundAgain}
	case now.Sub(t.since) >= t.again:
		*t = roundTimer{now, min(2*t.again, roundSlowest)}
		return true
	}
	return false
}

// drive begins the Caller's rounds of kind k: at once when something changed,
// and, for direct, every so often while a lesser route serves.
func (r *rounds) drive(k route.Kind) {
	var timer roundTimer
	var tick <-chan time.Time
	if k == route.Direct {
		t := time.NewTicker(pollEvery)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-r.c.access.Done():
			return
		case <-r.kinds[k].kick:
			timer = roundTimer{}
		case now := <-tick:
			// One that answers now is about to serve.
			if !timer.due(now, r.c.sel.Status().Serving > k && !r.c.sel.Answers(k)) {
				continue
			}
		}
		r.mu.Lock()
		id := r.kinds[k].last + 1
		r.mu.Unlock()
		done := r.start(k, id)
	running:
		for {
			select {
			case <-done:
				break running
			case <-r.kinds[k].kick: // what the round began with is out of date
				r.stop(k)
				wake(r.kinds[k].kick)
				<-done
				break running
			}
		}
	}
}

func (r *rounds) stop(k route.Kind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur := r.kinds[k].cur; cur != nil {
		cur.cancel()
	}
}

// start runs round id of kind k in place of an older one, once that has given
// up its sockets.
func (r *rounds) start(k route.Kind, id uint32) <-chan struct{} {
	ctx, cancel := context.WithTimeout(r.c.access, roundTimeout)
	s := &sideRound{id: id, cancel: cancel, remote: make(chan lend.PathCandidates, 2), acked: map[part]bool{}, ack: make(chan struct{}), done: make(chan struct{})}
	r.mu.Lock()
	old := r.kinds[k].cur
	if old != nil {
		old.cancel()
	}
	r.kinds[k].last, r.kinds[k].cur, r.kinds[k].begun = id, s, time.Now()
	r.mu.Unlock()
	r.wg.Go(func() {
		defer close(s.done)
		defer cancel()
		if old != nil {
			<-old.done
		}
		if ctx.Err() != nil {
			return // the lease ended meanwhile: no socket is opened for it
		}
		u, _, err := r.c.cfg.Round(ctx, lend.RoundRequest{
			Class: classes[k], Timeout: roundTimeout, Remote: s.remote,
			Send: func(sctx context.Context, w lend.PathCandidates) error { return r.send(ctx, k, s, w) },
		})
		if err == nil {
			_ = r.c.AddRoute(u)
		} else if u != nil {
			if errors.Is(err, context.Canceled) {
				_ = u.Close() // the round after this one knows better
			} else {
				r.c.addHope(u)
			}
		}
		r.mu.Lock()
		s.over = true
		r.mu.Unlock()
	})
	return s.done
}

// send repeats the parts of one wave until the peer has them all.
func (r *rounds) send(ctx context.Context, k route.Kind, s *sideRound, w lend.PathCandidates) error {
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	r.mu.Lock()
	wave := s.waves
	s.waves++
	r.mu.Unlock()
	parts := (len(raw) + sigPart - 1) / sigPart
	for {
		sent, missing := true, false
		r.mu.Lock()
		acked, news := s.acked, s.ack
		var out [][]byte
		for i := range parts {
			p := part{wave, byte(i)}
			if !acked[p] {
				missing = true
				out = append(out, signal(sigWave, k, s.id, p, byte(parts), raw[i*sigPart:min(len(raw), (i+1)*sigPart)]))
			}
		}
		r.mu.Unlock()
		if !missing {
			return nil
		}
		for _, b := range out {
			sent = r.c.sel.SendSignal(b) && sent
		}
		wait := sigAgain
		if !sent {
			wait = pollEvery
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-news:
		case <-time.After(wait):
		}
	}
}

func signal(typ byte, k route.Kind, id uint32, p part, parts byte, body []byte) []byte {
	b := binary.BigEndian.AppendUint32([]byte{typ, byte(k)}, id)
	b = append(b, p.wave, p.part, parts)
	return append(b, body...)
}

func (r *rounds) read() {
	for {
		select {
		case <-r.c.access.Done():
			return
		case b := <-r.in:
			r.handle(b)
		}
	}
}

func (r *rounds) handle(b []byte) {
	if len(b) < sigHeader || b[1] >= byte(len(r.kinds)) {
		return
	}
	k, id, p, parts, body := route.Kind(b[1]), binary.BigEndian.Uint32(b[2:]), part{b[6], b[7]}, b[8], b[sigHeader:]
	r.mu.Lock()
	kr := &r.kinds[k]
	switch b[0] {
	case sigWant:
		// A Host that missed a whole round still names the one before it.
		if r.c.cfg.Caller && (id == kr.last || kr.cur == nil || kr.cur.over) {
			wake(kr.kick)
		}
	case sigAck:
		if s := kr.cur; s != nil && s.id == id && !s.acked[p] {
			s.acked[p] = true
			close(s.ack)
			s.ack = make(chan struct{})
		}
	case sigWave:
		if p.wave > 1 || parts == 0 || parts > sigMaxParts || p.part >= parts {
			break
		}
		if !r.c.cfg.Caller && id > kr.last {
			if k == route.TURN && !r.c.cfg.TURN || time.Since(kr.begun) < roundApart {
				break // no such server, or too soon: the Caller repeats it
			}
			r.mu.Unlock()
			r.start(k, id)
			r.mu.Lock()
		}
		s := kr.cur
		if s == nil || s.id != id {
			break
		}
		if s.parts[p.wave] == nil {
			s.parts[p.wave] = make([][]byte, parts)
		}
		if int(p.part) < len(s.parts[p.wave]) {
			s.parts[p.wave][p.part] = body
		}
		s.give()
		r.mu.Unlock()
		r.c.sel.SendSignal(signal(sigAck, k, id, p, 0, nil))
		return
	}
	r.mu.Unlock()
}

// give passes on the waves that are complete, in order.
func (s *sideRound) give() {
	for ; s.given < len(s.parts) && s.parts[s.given] != nil; s.given++ {
		var raw []byte
		for _, p := range s.parts[s.given] {
			if p == nil {
				return
			}
			raw = append(raw, p...)
		}
		var m lend.PathCandidates
		if json.Unmarshal(raw, &m) == nil && len(m.Candidates) <= lend.MaxCandidatesPerSide {
			s.remote <- m // it has room for both
		}
	}
}
