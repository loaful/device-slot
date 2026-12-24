package leaseconn

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
)

// lateRoom opens the socket of one class only after until is closed.
type lateRoom struct {
	Room
	class route.Class
	until chan struct{}
}

func (r lateRoom) Dial(sel *route.Selector, c route.Class, n uint64, deliver func(route.Class, []byte)) route.Dialing {
	if c == r.class {
		go func() {
			<-r.until
			r.Room.Dial(sel, c, n, deliver)
		}()
		return route.Dialing{Cancel: func() {}}
	}
	return r.Room.Dial(sel, c, n, deliver)
}

// The broker drops what arrives before the peer's socket does, and QUIC sends
// a lost first flight again only after hundreds of milliseconds. So a
// connection starts when its own class has met the peer, not when another has,
// and whoever comes second is answered.
func TestAConnectionWaitsForItsOwnSocket(t *testing.T) {
	t.Parallel()
	for _, late := range []string{"caller", "host"} {
		t.Run(late, func(t *testing.T) {
			t.Parallel()
			p := newPair(t, lend.TransportRelay, nil)
			until := make(chan struct{})
			side := map[string]*Conn{"caller": p.caller, "host": p.host}[late]
			side.cfg.Room = lateRoom{side.cfg.Room, route.Picture, until}
			var early atomic.Int64
			pc := p.caller.lanes[route.Picture].pc
			send := pc.send
			pc.send = func(c route.Class, b []byte) error {
				select {
				case <-until:
				default:
					early.Add(1)
				}
				return send(c, b)
			}
			p.caller.UseRoom()
			p.host.UseRoom()
			go func() {
				for end := time.Now().Add(5 * time.Second); p.caller.lanes[route.Bulk].conn.Load() == nil && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
				close(until)
			}()
			p.connect(t)
			if n := early.Load(); n > 0 {
				t.Errorf("%d packets sent before the picture socket of the %s was there", n, late)
			}
		})
	}
}
