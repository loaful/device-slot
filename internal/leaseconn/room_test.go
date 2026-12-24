package leaseconn

import (
	"bytes"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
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
// packet. Whichever side comes into its class of the room second, and however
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
			// A machine that stands still for 200 ms lets QUIC's timer win, now
			// and then. A start that waits for it does so every time.
			var first []byte
			for range 3 {
				var ok bool
				if first, ok = startsOnFirstFlight(t, tc.late, tc.after); ok {
					return
				}
			}
			t.Errorf("the Host began on a packet of %d bytes that is not of the first flight", len(first))
		})
	}
}

// startsOnFirstFlight makes a lease whose late side comes into the picture's
// room after so long, and reports the first packet that the Host got there and
// whether it is one of the Caller's first flight.
func startsOnFirstFlight(t *testing.T, lateSide string, after time.Duration) ([]byte, bool) {
	t.Helper()
	var (
		mu    sync.Mutex
		began time.Time
		sent  [][]byte // of the first flight
		first []byte   // that the Host got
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
			cfg.Room = &lateRoom{nil, route.Picture, untilCaller, func([]byte) {}}
			return
		}
		cfg.Room = &lateRoom{nil, route.Picture, untilHost, func(b []byte) {
			mu.Lock()
			defer mu.Unlock()
			if first == nil {
				first = bytes.Clone(b)
			}
		}}
	})
	pc := p.caller.lanes[route.Picture].pc
	send := pc.send
	pc.send = func(c route.Class, b []byte) error {
		mu.Lock()
		if began.IsZero() {
			began = time.Now()
			if lateSide == "host" {
				open()
			}
		}
		if time.Since(began) < flightWritten {
			sent = append(sent, bytes.Clone(b))
		}
		mu.Unlock()
		return send(c, b)
	}
	p.caller.UseRoom()
	p.host.UseRoom()
	p.connect(t)
	mu.Lock()
	defer mu.Unlock()
	for _, b := range sent {
		if bytes.Equal(b, first) {
			return first, true
		}
	}
	return first, false
}
