package relayproto

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// aheadFor is how long a connection made ahead may wait for its request. A
// broker closes one that asks for nothing after 10 s.
const aheadFor = 5 * time.Second

// ConnectAhead begins n connections to the broker at brokerURL, which take two
// round trips each, and returns a transport like base whose first requests go
// out on them. Nothing is asked on them before. drop closes those that no
// request took; one that waited too long, or failed, is replaced by a new one
// when its request comes.
func ConnectAhead(base *http.Transport, brokerURL string, n int) (tr *http.Transport, drop func()) {
	tr = base.Clone()
	u, err := url.Parse(brokerURL)
	if err != nil || u.Host == "" {
		return tr, func() {}
	}
	dial, port := base.DialContext, "80"
	if u.Scheme == "https" || u.Scheme == "wss" {
		dial, port = base.DialTLSContext, "443"
	}
	if p := u.Port(); p != "" {
		port = p
	}
	a := &ahead{addr: net.JoinHostPort(u.Hostname(), port)}
	for range n {
		a.start(dial)
	}
	use := func(fresh DialFunc) DialFunc {
		return func(ctx context.Context, network, addr string) (net.Conn, error) {
			if conn := a.take(ctx, addr); conn != nil {
				return conn, nil
			}
			return fresh(ctx, network, addr)
		}
	}
	tr.DialContext, tr.DialTLSContext = use(base.DialContext), use(base.DialTLSContext)
	return tr, a.drop
}

type ahead struct {
	addr string
	mu   sync.Mutex
	free []*early
}

// early is one connection under way or made.
type early struct {
	cancel context.CancelFunc
	done   chan struct{}
	conn   net.Conn // once done is closed; nil after a failure
	since  time.Time
}

func (a *ahead) start(dial DialFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	e := &early{cancel: cancel, done: make(chan struct{})}
	a.free = append(a.free, e)
	go func() {
		defer close(e.done)
		e.conn, _ = dial(ctx, "tcp", a.addr)
		e.since = time.Now()
	}()
}

// take returns the next connection made ahead, waiting for it if need be, or
// nil when a new one has to be made.
func (a *ahead) take(ctx context.Context, addr string) net.Conn {
	if addr != a.addr {
		return nil
	}
	for {
		a.mu.Lock()
		if len(a.free) == 0 {
			a.mu.Unlock()
			return nil
		}
		e := a.free[0]
		a.free = a.free[1:]
		a.mu.Unlock()
		select {
		case <-e.done:
			if e.conn != nil && time.Since(e.since) < aheadFor {
				return e.conn
			}
			e.close()
		case <-ctx.Done():
			e.close()
			return nil
		}
	}
}

func (a *ahead) drop() {
	a.mu.Lock()
	free := a.free
	a.free = nil
	a.mu.Unlock()
	for _, e := range free {
		e.close()
	}
}

// close ends e, made or not, without waiting for it.
func (e *early) close() {
	e.cancel()
	go func() {
		<-e.done
		if e.conn != nil {
			_ = e.conn.Close()
		}
	}()
}
