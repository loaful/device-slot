package leaseconn

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/route"
)

// The first flight of the interactive connection in the room, the first that a
// lease makes; the others begin once the sides have met. The broker drops what comes
// before the peer's socket is there, and tells nobody when it is. To wait until
// the peer is heard costs a round trip, and QUIC sends a lost flight again only
// after 200 ms. So the Caller begins once its own socket is open and sends the
// flight again, byte for byte, until it hears the peer. The first copy that
// finds the Host's socket starts the Host, and QUIC drops the others. The
// copies stand in for QUIC's own repetition, which says the same in as many
// bytes and is not sent meanwhile.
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
)

// flight is what one connection sent first.
type flight struct {
	heard *atomic.Int64 // when the Host was, on this connection; 0 is never
	began chan struct{} // closed once the first packet is here, however late

	mu    sync.Mutex
	until time.Time // flightWritten after the last packet
	pkts  [][]byte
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
	case !now.Before(f.until):
		return f.heard.Load() != 0
	}
	f.until = now.Add(flightWritten)
	f.pkts = append(f.pkts, bytes.Clone(b))
	return true
}

func (f *flight) sent() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pkts[:len(f.pkts):len(f.pkts)]
}

// repeatFlight sends what the interactive connection sends first again and
// again until the Host has answered it, or until stop.
func (c *Conn) repeatFlight() (stop func()) {
	const k = route.Interactive
	pc := c.lanes[k].pc
	f := &flight{heard: &c.heard[k], began: make(chan struct{})}
	pc.flight.Store(f)
	ctx, cancel := context.WithCancel(c.ctx)
	met := func(ctx context.Context) bool {
		_, err := c.await(ctx, func(st status) bool { return st.Met })
		return err == nil
	}
	again := func() {
		for _, b := range f.sent() {
			_ = pc.send(k, b)
		}
	}
	c.run(func() {
		defer pc.flight.Store(nil)
		select {
		case <-f.began:
		case <-ctx.Done():
			return
		}
		gap := flightSoon
		for range flightCopies {
			wait, done := context.WithTimeout(ctx, gap)
			heard := met(wait)
			done()
			if heard || ctx.Err() != nil {
				break
			}
			again()
			gap = flightEvery
		}
		if !met(ctx) {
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
