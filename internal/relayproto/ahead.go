package relayproto

import (
	"context"
	"net"
	"net/url"
	"slices"
	"sync"
	"time"
)

// aheadFor is how long a connection made ahead may wait for its request. A
// broker closes one that asks for nothing after 10 s.
const aheadFor = 5 * time.Second

// ConnectAhead begins n connections to the broker at brokerURL, which take two
// round trips each, and returns a transport like base whose first requests go
// out on them. Nothing is asked on them before. The request that takes the last
// one begins another, so who needs more requests than it thought, needs no more
// round trips for them. One that waited too long is
// closed, and drop closes what no request took at once. A request that finds
// none has a new one made.
func ConnectAhead(base *Transport, brokerURL string, n int) (tr *Transport, drop func()) {
	tr = &Transport{base.Clone()}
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
	a := &ahead{addr: net.JoinHostPort(u.Hostname(), port), dial: dial}
	for range n {
		a.start()
	}
	use := func(fresh DialFunc) DialFunc {
		return whileWanted(func(ctx context.Context, network, addr string) (net.Conn, error) {
			if conn := a.take(ctx, addr); conn != nil {
				return conn, nil
			}
			if err := ctx.Err(); err != nil {
				return nil, err // given up while it waited
			}
			return fresh(ctx, network, addr)
		})
	}
	tr.DialContext, tr.DialTLSContext = use(base.DialContext), use(base.DialTLSContext)
	return tr, a.drop
}

type ahead struct {
	addr string
	dial DialFunc

	mu      sync.Mutex
	free    []*early
	dropped bool
}

// early is one connection under way or made.
type early struct {
	cancel context.CancelFunc
	done   chan struct{}
	conn   net.Conn // once done is closed; nil after a failure
	since  time.Time
}

func (a *ahead) start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.dropped {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &early{cancel: cancel, done: make(chan struct{})}
	a.free = append(a.free, e)
	go func() {
		defer close(e.done)
		e.conn, _ = a.dial(ctx, "tcp", a.addr)
		e.since = time.Now()
		time.AfterFunc(aheadFor, func() { a.expire(e) })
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
		last := len(a.free) == 0
		a.mu.Unlock()
		select {
		case <-e.done:
			if e.conn != nil && time.Since(e.since) < aheadFor {
				if last {
					a.start()
				}
				return e.conn
			}
			e.close()
		case <-ctx.Done():
			e.close()
			return nil
		}
	}
}

// expire closes e if no request took it.
func (a *ahead) expire(e *early) {
	a.mu.Lock()
	i := slices.Index(a.free, e)
	if i >= 0 {
		a.free = slices.Delete(a.free, i, i+1)
	}
	a.mu.Unlock()
	if i >= 0 {
		e.close()
	}
}

func (a *ahead) drop() {
	a.mu.Lock()
	free := a.free
	a.free, a.dropped = nil, true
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
