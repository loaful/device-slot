package relayproto

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
	"time"
)

const (
	brokerTLSSessionCacheCapacity = 64

	// brokerHedgeDelay starts another connection attempt while the earlier
	// ones are still silent. A DNS query or SYN lost during an outage costs
	// this long after the network heals, not its own multi-second
	// retransmission timer.
	brokerHedgeDelay = 750 * time.Millisecond
	// brokerHedgeMax bounds the attempts of one dial that wait at a time.
	brokerHedgeMax = 5
)

// DialFunc opens one TCP connection.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Transport makes the connections of requests to a broker. An http.Transport goes
// on with the connect of a request that was given up, for a later one to use;
// this one ends it, because no connection here serves another request.
type Transport struct{ *http.Transport }

type requestKey struct{}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	return t.Transport.RoundTrip(req.WithContext(context.WithValue(ctx, requestKey{}, ctx)))
}

// whileWanted ends dial with the request that it is for: the context that an
// http.Transport dials with has the values of the request's, and not its end.
func whileWanted(dial DialFunc) DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if request, ok := ctx.Value(requestKey{}).(context.Context); ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(request, cancel)()
		}
		return dial(ctx, network, addr)
	}
}

// NewBrokerTransport returns the HTTP transport of every outbound broker
// WebSocket: hedged connects and TLS session tickets. It keeps no connection
// that nobody asked for or that a cancelled dial left behind, so while a direct
// route serves a lease has no connection to the broker at all. tlsConfig may be
// nil.
func NewBrokerTransport(tlsConfig *tls.Config) *Transport {
	return newBrokerTransport(tlsConfig, dialTCP)
}

// roomWriteBuffer bounds what one room socket holds in the kernel, so that
// its sender learns soon that the path is slower than it.
const roomWriteBuffer = 64 << 10

// NewRoomTransport is NewBrokerTransport for a lease's room sockets. dial is
// nil outside of tests.
func NewRoomTransport(tlsConfig *tls.Config, dial DialFunc) *Transport {
	if dial == nil {
		dial = dialTCP
	}
	return newBrokerTransport(tlsConfig, func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetWriteBuffer(roomWriteBuffer)
		}
		return conn, err
	})
}

func newBrokerTransport(tlsConfig *tls.Config, dial DialFunc) *Transport {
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
	d := &brokerDialer{cfg: cfg, dial: dial, hedgeDelay: brokerHedgeDelay}
	tr.TLSClientConfig = cfg
	tr.DisableKeepAlives = true
	tr.DialContext = whileWanted(func(ctx context.Context, network, addr string) (net.Conn, error) {
		return hedge(ctx, d.hedgeDelay, func(ctx context.Context) (net.Conn, error) { return d.dial(ctx, network, addr) })
	})
	tr.DialTLSContext = whileWanted(d.dialTLS)
	return &Transport{tr}
}

// dialTCP resolves with its own Resolver: the shared one merges concurrent
// lookups of a name, so a hedged attempt would wait on the lost query.
func dialTCP(ctx context.Context, network, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Resolver: &net.Resolver{}}
	return d.DialContext(ctx, network, addr)
}

type brokerDialer struct {
	cfg        *tls.Config
	dial       DialFunc
	hedgeDelay time.Duration
}

func (d *brokerDialer) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	connect := func(ctx context.Context) (net.Conn, error) {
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
			return nil, &handshakeError{err}
		}
		return conn, nil
	}
	return hedge(ctx, d.hedgeDelay, func(ctx context.Context) (net.Conn, error) {
		for try := 1; ; try++ {
			conn, err := connect(ctx)
			var cut *handshakeError
			if err == nil || try == cutTries || !errors.As(err, &cut) || !cut.cutOff() {
				return conn, err
			}
			select {
			case <-time.After(time.Duration(try) * cutAgain):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	})
}

// A connection that is cut during its TLS handshake is made again at once: the
// host is there and takes connections. Nobody is asked twice who refuses one,
// or the certificate.
const (
	cutTries = 4
	cutAgain = 50 * time.Millisecond
)

type handshakeError struct{ err error }

func (e *handshakeError) Error() string { return e.err.Error() }
func (e *handshakeError) Unwrap() error { return e.err }

func (e *handshakeError) cutOff() bool {
	return errors.Is(e.err, io.EOF) || errors.Is(e.err, io.ErrUnexpectedEOF) || errors.Is(e.err, syscall.ECONNRESET) || errors.Is(e.err, syscall.EPIPE)
}

// hedge runs attempt, and again after every delay while the earlier runs are
// still pending, and returns the first connection. Of too many it gives up the
// oldest but the first: a path that comes back after any time meets an attempt
// that is new, and one that is merely slow the attempt that waited longest. It
// fails as soon as every attempt failed.
func hedge(ctx context.Context, delay time.Duration, attempt func(context.Context) (net.Conn, error)) (net.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type run struct{ cancel context.CancelFunc }
	type result struct {
		run  *run
		conn net.Conn
		err  error
	}
	results := make(chan result)
	var live []*run
	pending := 0 // the given up included
	start := func() {
		actx, acancel := context.WithCancel(ctx)
		r := &run{acancel}
		live = append(live, r)
		pending++
		go func() {
			conn, err := attempt(actx)
			results <- result{r, conn, err}
		}()
	}
	// The rest ends with ctx; what it still produces is closed.
	defer func() {
		go func() {
			for ; pending > 0; pending-- {
				if r := <-results; r.conn != nil {
					_ = r.conn.Close()
				}
			}
		}()
	}()
	start()
	tick := time.NewTicker(delay)
	defer tick.Stop()
	for {
		select {
		case r := <-results:
			pending--
			if r.err == nil {
				return r.conn, nil
			}
			live = slices.DeleteFunc(live, func(l *run) bool { return l == r.run })
			if len(live) == 0 {
				return nil, r.err
			}
		case <-tick.C:
			if len(live) == brokerHedgeMax {
				live[1].cancel()
				live = slices.Delete(live, 1, 2)
			}
			start()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
