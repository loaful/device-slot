package leasetest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/leaseconn"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/roomroute"
)

// Relay is the two sides' TCP paths to a broker.
type Relay struct {
	Caller, Host Link
	Joins        atomic.Int64 // requests for a place in a room that reached the broker
}

// Links are both sides' paths.
func (r *Relay) Links() []*Link { return []*Link{&r.Caller, &r.Host} }

// Link is one side's TCP path to the broker. Its limits may change at any
// time.
type Link struct {
	URL string // of the broker, over this path

	Delay   atomic.Int64 // one way
	Connect atomic.Int64 // what a room connection costs beside its round trips
	Rate    atomic.Int64 // bytes a second that this side can send, 0 unlimited
	Stall   atomic.Bool  // nothing passes; what waits goes on afterwards
	Down    atomic.Bool  // no address: a new room connection fails at once

	Dials    atomic.Int64 // room connections begun
	GivenUp  atomic.Int64 // of them, ended before they were open
	Accepted atomic.Int64 // connections of any kind, so far
	Open     atomic.Int64 // of them, not closed by this side yet
	Sent     atomic.Int64 // bytes this side has sent

	// Wanted reports whether this side dials the room or is in it; nil: always.
	// Unwanted counts the room connections that were made all the same.
	Wanted   func() bool
	Unwanted atomic.Int64

	moves atomic.Int64
	to    string
	up    rateClock // which the connections share
}

const (
	// pathBuffer is what one connection may have on its way ahead of the
	// bottleneck, beside the sender's own buffer. The loopback's own would grow
	// to megabytes, seconds of a slow link.
	pathBuffer = 256 << 10
	maxLate    = 20 * time.Millisecond
)

type rateClock struct {
	mu   sync.Mutex
	free time.Time // when the bytes sent so far have left
}

// NewBroker starts a broker and the paths to it. obs may be nil.
func NewBroker(t testing.TB, obs broker.Observer) *Relay {
	t.Helper()
	srv, err := broker.NewServer(broker.Config{Observer: obs})
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{}
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if strings.HasSuffix(q.URL.Path, "/v1/room") {
			r.Joins.Add(1)
		}
		h.ServeHTTP(w, q)
	}))
	closed := make(chan struct{})
	for _, l := range r.Links() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		l.to, l.URL = ts.Listener.Addr().String(), "http://"+ln.Addr().String()+"/slot"
		go l.serve(ln, closed)
		t.Cleanup(func() { _ = ln.Close() })
	}
	t.Cleanup(func() {
		close(closed)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	return r
}

// Room is the way of one side of a lease into its room, over l.
func (l *Link) Room(t testing.TB, secret []byte, caller bool) leaseconn.Room {
	room, err := roomroute.New(l.URL, relayproto.NewRoomTransport(nil, l.dial), secret, caller)
	if err != nil {
		t.Error(err)
	}
	return room
}

// Move is a new address: the connections so far are silent for good.
func (l *Link) Move() { l.moves.Add(1) }

// synRetries are when TCP asks again after a connect that nobody answered.
var synRetries = []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second}

var errNoAddress = errors.New("network is unreachable")

func (l *Link) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	l.Dials.Add(1)
	began := time.Now()
	for _, again := range synRetries {
		if !pause(ctx, time.Until(began.Add(again))) {
			break
		}
		if l.Down.Load() {
			l.GivenUp.Add(1)
			return nil, errNoAddress
		}
		if l.Stall.Load() {
			continue
		}
		if !pause(ctx, time.Duration(l.Connect.Load())) {
			break
		}
		if l.Wanted != nil && !l.Wanted() {
			if !pause(ctx, 50*time.Millisecond) { // it was being given up
				break
			}
			l.Unwanted.Add(1)
		}
		var d net.Dialer
		if c, err := d.DialContext(ctx, network, addr); err == nil {
			return c, nil
		}
		break
	}
	l.GivenUp.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errNoAddress
}

func pause(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func (l *Link) serve(ln net.Listener, closed <-chan struct{}) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		_ = conn.(*net.TCPConn).SetReadBuffer(pathBuffer)
		l.Accepted.Add(1)
		l.Open.Add(1)
		in := &ownEnd{Conn: conn, gone: sync.OnceFunc(func() { l.Open.Add(-1) })}
		go func() {
			defer in.gone()
			defer in.Close()
			out, err := net.Dial("tcp", l.to)
			if err != nil {
				return
			}
			defer out.Close()
			moves := l.moves.Load()
			held := func() bool { return l.Stall.Load() || l.moves.Load() != moves }
			var both sync.WaitGroup
			both.Go(func() { l.pipe(out, in, &l.up, held, closed) })
			both.Go(func() { l.pipe(in, out, nil, held, closed) })
			both.Wait()
		}()
	}
}

// ownEnd is a side's own end of a connection: gone is called when the side has
// closed it, however long the path still holds what it sent.
type ownEnd struct {
	net.Conn
	gone func()
}

func (c *ownEnd) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		c.gone()
	}
	return n, err
}

type late struct {
	at time.Time
	b  []byte
}

// pipe carries one direction. The connections of one side take turns at its
// rate, and each waits in its own buffers. What is in flight is limited by the
// rate alone: a delay is no window. Its end, too, is held back while nothing
// passes.
func (l *Link) pipe(dst, src net.Conn, clock *rateClock, held func() bool, closed <-chan struct{}) {
	defer src.Close()
	q := make(chan late, 1024)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer dst.Close()
		for p := range q {
			for wait := time.Until(p.at); wait > 0 || held(); wait = time.Until(p.at) {
				select {
				case <-closed:
					return
				case <-time.After(max(wait, 5*time.Millisecond)):
				}
			}
			if _, err := dst.Write(p.b); err != nil {
				break
			}
		}
		// What the other end sent before it closed still arrives, so this does
		// not close src: the other direction does, in its turn.
		for range q {
		}
	}()
	defer func() { close(q); <-done }()
	for {
		buf := make([]byte, 4<<10)
		n, err := src.Read(buf)
		if n > 0 {
			at := time.Now()
			if clock != nil {
				l.Sent.Add(int64(n))
				if rate := l.Rate.Load(); rate > 0 {
					at = clock.take(n, rate)
					time.Sleep(time.Until(at))
				}
			}
			q <- late{at.Add(time.Duration(l.Delay.Load())), buf[:n]}
		}
		if err != nil {
			return
		}
	}
}

func (c *rateClock) take(n int, rate int64) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A sender that wakes up late has not lost its turn.
	if late := time.Now().Add(-maxLate); c.free.Before(late) {
		c.free = late
	}
	c.free = c.free.Add(time.Duration(n) * time.Second / time.Duration(rate))
	if now := time.Now(); c.free.Before(now) {
		return now
	}
	return c.free
}
