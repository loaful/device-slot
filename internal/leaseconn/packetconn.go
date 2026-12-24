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
	select {
	case pkt := <-p.in:
		return copy(b, pkt), laneAddr{p.class}, nil
	case <-p.done:
		return 0, nil, net.ErrClosed
	case <-expired:
		return 0, nil, os.ErrDeadlineExceeded
	}
}

func (p *packetConn) WriteTo(b []byte, _ net.Addr) (int, error) {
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
	pc   *packetConn
	tr   *quic.Transport
	conn atomic.Pointer[quic.Conn]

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
	if w := l.window.Load(); w > 0 || l.changes.Load() != since {
		q.PathChanged(w)
	}
}
