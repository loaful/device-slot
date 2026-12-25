package leaseconn

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/route"
)

// The first flight of the interactive connection, the first that a lease makes;
// the others begin once the sides have met. The broker drops what comes in the
// room before the peer's socket is there, and tells nobody when it is. To wait
// until the peer is heard costs a round trip, and QUIC sends a lost flight again
// only after 200 ms. So the Caller sends the flight again, byte for byte, from
// the moment its own socket is open until it hears the peer. The first copy that
// finds the Host's socket starts the Host, and QUIC drops the others. The copies
// stand in for QUIC's own repetition, which says the same in as many bytes and
// is not sent meanwhile.
//
// A lease that begins beside its Grant need not wait for a socket at all: the
// channel of the Grant is open, and carries the first flight of each side to the
// other (FirstFlight, TakeFlight). The copies in the room are then for the case
// that some of it was not ready in time.
const (
	// The two sides' sockets open within some milliseconds of what the first
	// flight needs to the broker, so one copy follows soon. A copy is 2.5 KB,
	// which an uplink of 1 Mbit/s carries in 20 ms: more of them would hold up
	// the handshake itself.
	flightSoon  = 10 * time.Millisecond
	flightEvery = 40 * time.Millisecond
	// flightCopies, 1.5 s of them, stay below what a room socket takes before
	// anything was heard on it. A Host that comes later is heard first.
	flightCopies = 38
	// flightWritten is how long after one packet of the first flight another is
	// of it, too. QUIC's own repetition is made 200 ms after the flight. The
	// first packet is of the flight however late a busy machine writes it.
	flightWritten = 100 * time.Millisecond
	// flightAnswer is how soon after its first word the Host's answer to a copy
	// that found it follows.
	flightAnswer = 10 * time.Millisecond
	// QUIC writes the packets of a flight one right after the other. Whoever
	// waits for them takes what is there flightGap after the last, and gives up
	// after flightMost: a flight that is not complete costs time, nothing else.
	flightGap  = 2 * time.Millisecond
	flightMost = 100 * time.Millisecond
	flightTick = 500 * time.Microsecond
)

// flight is what one connection sent first.
type flight struct {
	heard *atomic.Int64 // when the Host was, on this connection; 0 is never
	began chan struct{} // closed once the first packet is here, however late

	mu   sync.Mutex
	last time.Time // when the last packet came
	pkts [][]byte
}

func (c *Conn) newFlight() *flight {
	return &flight{heard: &c.heard[route.Interactive], began: make(chan struct{})}
}

// takes records b if it is of the first flight, and reports whether b is to be
// sent: not if it is QUIC's repetition.
func (f *flight) takes(b []byte) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	switch {
	case len(f.pkts) == 0:
		close(f.began)
	case now.Sub(f.last) >= flightWritten:
		return f.heard.Load() != 0
	}
	f.last = now
	f.pkts = append(f.pkts, bytes.Clone(b))
	return true
}

func (f *flight) sent() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pkts[:len(f.pkts):len(f.pkts)]
}

// FirstFlight is what the interactive connection has sent first. It waits a
// moment for it, and may return nothing.
func (c *Conn) FirstFlight() [][]byte {
	f := c.first
	most := time.NewTimer(flightMost)
	defer most.Stop()
	select {
	case <-f.began:
	case <-most.C:
		return nil
	case <-c.ctx.Done():
		return nil
	}
	for {
		f.mu.Lock()
		quiet, pkts := time.Since(f.last), f.pkts[:len(f.pkts):len(f.pkts)]
		f.mu.Unlock()
		if quiet >= flightGap {
			return pkts
		}
		select {
		case <-time.After(flightTick):
		case <-most.C:
			return pkts
		case <-c.ctx.Done():
			return nil
		}
	}
}

// TakeFlight hands the interactive connection the peer's first flight, as if a
// route had brought it. QUIC trusts none of it more for that.
func (c *Conn) TakeFlight(pkts [][]byte) {
	for _, b := range pkts {
		c.deliver(route.Interactive, b, false)
	}
}

// repeatFlight sends in the room what the interactive connection sends first
// again and again until the Host has answered it, or until stop.
func (c *Conn) repeatFlight() (stop func()) {
	const k = route.Interactive
	pc, f := c.lanes[k].pc, c.first
	ctx, cancel := context.WithCancel(c.ctx)
	until := func(ctx context.Context, ok func(status) bool) bool {
		_, err := c.await(ctx, ok)
		return err == nil
	}
	met := func(st status) bool { return st.Met }
	again := func() {
		for _, b := range f.sent() {
			_ = pc.send(k, b)
		}
	}
	lost := !until(alreadyOver, onRoute) // what is written now goes nowhere
	c.run(func() {
		defer pc.flight.Store(nil)
		select {
		case <-f.began:
		case <-ctx.Done():
			return
		}
		if lost {
			if !until(ctx, onRoute) {
				return
			}
			again()
		}
		gap := flightSoon
		for range flightCopies {
			wait, done := context.WithTimeout(ctx, gap)
			heard := until(wait, met)
			done()
			if heard || ctx.Err() != nil {
				break
			}
			again()
			gap = flightEvery
		}
		if !until(ctx, met) {
			return
		}
		// The Host is there now, and its answer follows its first word at once
		// if a copy found it. Otherwise this one does.
		select {
		case <-ctx.Done():
		case <-time.After(flightAnswer):
			if c.heard[k].Load() == 0 {
				again()
			}
		}
	})
	return cancel
}

// onRoute says that what this side sends goes somewhere.
func onRoute(st status) bool { return st.Met || st.Blind }

// alreadyOver makes await look once.
var alreadyOver = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()
