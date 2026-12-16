package session

import (
	"net"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

type probeStream struct {
	net.Conn
	closed atomic.Bool
}

func (p *probeStream) CloseWrite() error           { return nil }
func (p *probeStream) SetDeadline(time.Time) error { return nil }
func (p *probeStream) Close() error                { p.closed.Store(true); return p.Conn.Close() }

// WrapRetiredForTest hands l a stream as if carrier c delivered it now and
// reports whether the Link closed it.
func WrapRetiredForTest(l *Link, c Carrier) (closed bool) {
	a, b := net.Pipe()
	defer b.Close()
	ps := &probeStream{Conn: a}
	_ = l.workFor(c).wrap(ps, true)
	return ps.closed.Load()
}

var _ tunnel.Stream = (*probeStream)(nil)
