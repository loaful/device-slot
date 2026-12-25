package leaseconn

import (
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/route"
)

// inQueue is how many packets a connection may lag behind the routes. A UDP
// packet beyond it is dropped, as a full socket would; a room packet waits,
// which slows the room's TCP down.
const inQueue = 2048

const (
	// quicQueue is how many packets QUIC may have been given and not looked at
	// yet. It throws away what comes while 256 wait. After a stall a room hands
	// over more than that at once, and of what TCP brought none may be lost.
	quicQueue = 192
	// quicStuck is how long QUIC may look at nothing before what it was given
	// counts as looked at: it does not count a packet that it threw away.
	quicStuck = 100 * time.Millisecond
	quicTick  = 200 * time.Microsecond
)

// laneAddr is the address of both ends of a connection: the route below is
// not the connection's business.
type laneAddr struct{ class route.Class }

func (laneAddr) Network() string  { return "lease" }
func (a laneAddr) String() string { return "lease-" + a.class.String() }

// packetConn is the net.PacketConn under one QUIC connection.
type packetConn struct {
	class route.Class
	send  func(route.Class, []byte) error
	in    chan []byte

	done chan struct{}
	once sync.Once

	// taken is how many bytes QUIC has looked at, nil before the connection is
	// established.
	taken atomic.Pointer[func() uint64]
	given uint64   // bytes handed to QUIC; the reader's alone, as is waits
	waits []uint64 // given after each packet that QUIC has not looked at

	flight atomic.Pointer[flight] // of the interactive connection, until it is made

	mu       sync.Mutex
	deadline *time.Timer
	expired  chan struct{} // closed when the read deadline has passed
}

func newPacketConn(c route.Class, send func(route.Class, []byte) error) *packetConn {
	return &packetConn{class: c, send: send, in: make(chan []byte, inQueue), done: make(chan struct{}), expired: make(chan struct{})}
}

// deliver hands over one received packet. wait says to block while the
// connection is behind.
func (p *packetConn) deliver(b []byte, wait bool) {
	b = append([]byte(nil), b...)
	select {
	case p.in <- b:
		return
	case <-p.done:
		return
	default:
	}
	if !wait {
		return
	}
	select {
	case p.in <- b:
	case <-p.done:
	}
}

func (p *packetConn) ReadFrom(b []byte) (int, net.Addr, error) {
	p.mu.Lock()
	expired := p.expired
	p.mu.Unlock()
	select {
	case <-p.done:
		return 0, nil, net.ErrClosed
	case <-expired:
		return 0, nil, os.ErrDeadlineExceeded
	default:
	}
	if err := p.awaitQUIC(expired); err != nil {
		return 0, nil, err
	}
	select {
	case pkt := <-p.in:
		n := copy(b, pkt)
		p.given += uint64(n)
		p.waits = append(p.waits, p.given)
		return n, laneAddr{p.class}, nil
	case <-p.done:
		return 0, nil, net.ErrClosed
	case <-expired:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

// awaitQUIC returns when QUIC can take another packet without losing one.
func (p *packetConn) awaitQUIC(expired <-chan struct{}) error {
	taken := p.taken.Load()
	if taken == nil {
		p.waits = p.waits[:0] // of the handshake, a few packets
		return nil
	}
	var seen uint64
	var since time.Time
	for len(p.waits) >= quicQueue {
		at := (*taken)()
		n := 0
		for n < len(p.waits) && p.waits[n] <= at {
			n++
		}
		if n > 0 {
			p.waits = append(p.waits[:0], p.waits[n:]...)
			continue
		}
		switch now := time.Now(); {
		case since.IsZero() || at != seen:
			seen, since = at, now
		case now.Sub(since) >= quicStuck:
			p.waits, p.given = p.waits[:0], at
			return nil
		}
		select {
		case <-p.done:
			return net.ErrClosed
		case <-expired:
			return os.ErrDeadlineExceeded
		case <-time.After(quicTick):
		}
	}
	return nil
}

func (p *packetConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	if f := p.flight.Load(); f != nil && !f.takes(b) {
		return len(b), nil
	}
	if err := p.send(p.class, b); err != nil {
		return 0, net.ErrClosed
	}
	return len(b), nil
}

func (p *packetConn) Close() error {
	p.once.Do(func() { close(p.done) })
	return nil
}

func (p *packetConn) LocalAddr() net.Addr { return laneAddr{p.class} }

func (p *packetConn) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deadline != nil && !p.deadline.Stop() {
		<-p.expired // its timer ran: wait until it closed the channel
	}
	p.deadline = nil
	select {
	case <-p.expired:
		p.expired = make(chan struct{})
	default:
	}
	if t.IsZero() {
		return nil
	}
	expired := p.expired
	if d := time.Until(t); d > 0 {
		p.deadline = time.AfterFunc(d, func() { close(expired) })
	} else {
		close(expired)
	}
	return nil
}

func (p *packetConn) SetDeadline(t time.Time) error    { return p.SetReadDeadline(t) }
func (p *packetConn) SetWriteDeadline(time.Time) error { return nil }

// SetReadBuffer and SetWriteBuffer satisfy quic-go, which warns on stderr
// about a connection without them. Each route sizes its own socket.
func (p *packetConn) SetReadBuffer(int) error  { return nil }
func (p *packetConn) SetWriteBuffer(int) error { return nil }

// lane is one QUIC connection of the lease with its transport.
type lane struct {
	pc     *packetConn
	tr     *quic.Transport
	conn   atomic.Pointer[quic.Conn] // nil until it is made
	ready  chan struct{}             // closed then
	wanted bool                      // it is being made, or was; under Conn.mu

	changes atomic.Uint64
	window  atomic.Int64
}

// pathChanged runs under the selector's lock and returns at once.
func (l *lane) pathChanged(window int64) {
	l.window.Store(window)
	l.changes.Add(1)
	if q := l.conn.Load(); q != nil {
		q.PathChanged(window)
	}
}

// established installs the connection whose handshake began at change since.
func (l *lane) established(q *quic.Conn, since uint64) {
	l.conn.Store(q)
	taken := func() uint64 { return q.ConnectionStats().BytesReceived }
	l.pc.taken.Store(&taken)
	if w := l.window.Load(); w > 0 || l.changes.Load() != since {
		q.PathChanged(w)
	}
	close(l.ready)
}
