package relayproto

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"
)

const (
	brokerTLSSessionCacheCapacity = 64

	// brokerHedgeDelay starts another connection attempt while the earlier
	// ones are still silent. A DNS query or SYN lost during an outage costs
	// this long after the network heals, not its own multi-second
	// retransmission timer.
	brokerHedgeDelay = 750 * time.Millisecond
	// brokerHedgeMax bounds the attempts of one dial.
	brokerHedgeMax = 5

	// brokerSpareTTL bounds how long an unused spare connection is kept.
	// It is short so that a spare rarely outlives the network it was
	// dialed on.
	brokerSpareTTL = 5 * time.Second
	// brokerSpareDialBound bounds dialing one spare.
	brokerSpareDialBound = 5 * time.Second
)

type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// NewBrokerTransport returns the HTTP transport of every outbound broker
// WebSocket: hedged connects, TLS session tickets, and one spare TLS
// connection per broker. Lanes are dialed in sequences (ctl, data, screen),
// so the spare lets the next lane skip its TCP and TLS round trips. A spare
// carries no request: the broker sees nothing until a lane uses it.
// tlsConfig may be nil.
func NewBrokerTransport(tlsConfig *tls.Config) *http.Transport {
	tr, _ := newBrokerTransport(tlsConfig, dialTCP)
	return tr
}

// roomWriteBuffer bounds what one room socket holds in the kernel, so that
// its sender learns soon that the path is slower than it.
const roomWriteBuffer = 64 << 10

// NewRoomTransport is the transport of a lease's room sockets: the same
// hedged connects, and nothing the lease did not ask for. It prepares no
// spare and keeps no connection a cancelled dial left behind, so while a
// direct route serves there is no connection to the broker at all.
func NewRoomTransport(tlsConfig *tls.Config) *http.Transport {
	tr, d := newBrokerTransport(tlsConfig, func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialTCP(ctx, network, addr)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetWriteBuffer(roomWriteBuffer)
		}
		return conn, err
	})
	d.spareTTL = 0
	tr.DisableKeepAlives = true
	return tr
}

func newBrokerTransport(tlsConfig *tls.Config, dial dialFunc) (*http.Transport, *brokerDialer) {
	tr := &http.Transport{}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	}
	cfg := &tls.Config{}
	if tlsConfig != nil {
		cfg = tlsConfig.Clone()
	}
	if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	if cfg.ClientSessionCache == nil {
		cfg.ClientSessionCache = tls.NewLRUClientSessionCache(brokerTLSSessionCacheCapacity)
	}
	tr.TLSClientConfig = cfg
	d := newBrokerDialer(cfg, dial)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return hedge(ctx, d.hedgeDelay, func(ctx context.Context) (net.Conn, error) { return d.dial(ctx, network, addr) })
	}
	tr.DialTLSContext = d.dialTLS
	return tr, d
}

// dialTCP resolves with its own Resolver: the shared one merges concurrent
// lookups of a name, so a hedged attempt would wait on the lost query.
func dialTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Resolver: &net.Resolver{}}
	return d.DialContext(ctx, network, addr)
}

type brokerDialer struct {
	cfg        *tls.Config
	dial       dialFunc
	hedgeDelay time.Duration
	spareTTL   time.Duration // 0: no spares

	mu      sync.Mutex
	spares  map[string]*spareConn
	filling map[string]bool
}

type spareConn struct {
	conn  net.Conn
	timer *time.Timer
}

func newBrokerDialer(cfg *tls.Config, dial dialFunc) *brokerDialer {
	return &brokerDialer{
		cfg: cfg, dial: dial, hedgeDelay: brokerHedgeDelay, spareTTL: brokerSpareTTL,
		spares: map[string]*spareConn{}, filling: map[string]bool{},
	}
}

// dialTLS returns the spare connection to addr, or a new one, and prepares
// the next spare.
func (d *brokerDialer) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	conn := d.takeSpare(addr)
	if conn == nil {
		var err error
		if conn, err = d.connect(ctx, network, addr); err != nil {
			return nil, err
		}
	}
	d.fillSpare(network, addr)
	return conn, nil
}

func (d *brokerDialer) connect(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	return hedge(ctx, d.hedgeDelay, func(ctx context.Context) (net.Conn, error) {
		raw, err := d.dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		cfg := d.cfg.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = host
		}
		cfg.NextProtos = []string{"http/1.1"} // a WebSocket upgrade needs HTTP/1.1
		conn := tls.Client(raw, cfg)
		if err := conn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, err
		}
		return conn, nil
	})
}

func (d *brokerDialer) takeSpare(addr string) net.Conn {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.spares[addr]
	if s == nil {
		return nil
	}
	delete(d.spares, addr)
	s.timer.Stop()
	return s.conn
}

func (d *brokerDialer) fillSpare(network, addr string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.spareTTL == 0 || d.filling[addr] || d.spares[addr] != nil {
		return
	}
	d.filling[addr] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), brokerSpareDialBound)
		defer cancel()
		conn, err := d.connect(ctx, network, addr)
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.filling, addr)
		if err != nil {
			return // the next lane dials for itself
		}
		s := &spareConn{conn: conn}
		s.timer = time.AfterFunc(d.spareTTL, func() { d.expire(addr, s) })
		d.spares[addr] = s
	}()
}

func (d *brokerDialer) expire(addr string, s *spareConn) {
	d.mu.Lock()
	unused := d.spares[addr] == s
	if unused {
		delete(d.spares, addr)
	}
	d.mu.Unlock()
	if unused {
		_ = s.conn.Close()
	}
}

// hedge runs attempt, and again after every delay while the earlier runs are
// still pending, and returns the first connection. It fails as soon as every
// started attempt failed.
func hedge(ctx context.Context, delay time.Duration, attempt func(context.Context) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		conn net.Conn
		err  error
	}
	results := make(chan result, brokerHedgeMax)
	start := func() {
		go func() {
			conn, err := attempt(ctx)
			results <- result{conn, err}
		}()
	}
	// drain closes what the attempts still pending produce.
	drain := func(n int) {
		go func() {
			for ; n > 0; n-- {
				if r := <-results; r.conn != nil {
					_ = r.conn.Close()
				}
			}
		}()
	}
	start()
	started, pending := 1, 1
	tick := time.NewTicker(delay)
	defer tick.Stop()
	for {
		select {
		case r := <-results:
			pending--
			if r.err == nil {
				drain(pending)
				return r.conn, nil
			}
			if pending == 0 {
				return nil, r.err
			}
		case <-tick.C:
			if started < brokerHedgeMax {
				start()
				started++
				pending++
			}
		case <-ctx.Done():
			drain(pending)
			return nil, ctx.Err()
		}
	}
}
