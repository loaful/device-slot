package p2p_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// grants is what both sides of a lease hold after Accept.
type grants struct {
	caller, host       *lend.BootstrapResult
	callerKey, hostKey ed25519.PrivateKey
}

// accept runs the real bootstrap: only it makes a GrantedPath.
func accept(t *testing.T, callerMode, ownerMode lend.TransportMode, callerSTUN, ownerSTUN bool) (g *grants, callerErr, hostErr error) {
	t.Helper()
	sec, err := lend.NewCallerSecret("https://broker.example.com/slot", 5*time.Minute, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo ok", lend.CallerOfferOptions{
		Transport: callerMode, STUNDisabled: !callerSTUN,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c1, c2 := newBufferedTestPipe()
	g = &grants{callerKey: sec.CallerPriv}
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.caller, _, callerErr = offer.ServeBootstrapConnWithSignaling(ctx, c1, func() { _ = c1.Close() })
	}()
	g.host, hostErr = lend.RunProviderBootstrapWithSignaling(ctx, c2, sec.Invitation(), lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		if _, err := lend.IntersectTransport(req.Transport, ownerMode); err != nil {
			return lend.ProviderDecision{Deny: true, DenyCode: envelope.CodeCapabilityUnsupported, DenyReason: envelope.As(err).Message}, nil
		}
		grant, key, _, err := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot: "USB-P2P-1", Serial: "USB-P2P-1", Executor: "lend", LeaseID: "sl-p2p-test-01", Fence: 7,
			Rights: lend.RightsDebug, TTL: 2 * time.Minute, IssuedAt: time.Now().UTC(),
			OwnerTransport: ownerMode, OwnerSTUN: &ownerSTUN,
		})
		if err != nil {
			return lend.ProviderDecision{}, err
		}
		g.hostKey = key
		return lend.ProviderDecision{Grant: grant}, nil
	})
	<-done
	if callerErr != nil || hostErr != nil {
		_, _ = c1.Close(), c2.Close()
		return nil, callerErr, hostErr
	}
	t.Cleanup(func() { _, _ = g.caller.Signaling.Close(), g.host.Signaling.Close() })
	return g, nil, nil
}

// granted is accept with the same policy on both sides.
func granted(t *testing.T, mode lend.TransportMode, stun bool) *grants {
	t.Helper()
	g, callerErr, hostErr := accept(t, mode, mode, stun, stun)
	if callerErr != nil || hostErr != nil {
		t.Fatalf("bootstrap: caller %v, host %v", callerErr, hostErr)
	}
	return g
}

// providerOn makes rounds on a network of the test.
func providerOn(base transport.Net) *p2p.Provider { return makeVNetProvider(base, nil) }

func makeVNetProvider(base transport.Net, lookupIP func(context.Context, string, string) ([]net.IP, error)) *p2p.Provider {
	return &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = base
		if lookupIP != nil {
			cfg.LookupIP = lookupIP
		}
		return p2p.NewFilteredNet(cfg)
	}}
}

func loopbackProvider(n *loopbackTestNet) *p2p.Provider {
	p := providerOn(n)
	p.AllowLoopbackForTest = true
	return p
}

// host is one computer on r whose interface en0 has the addresses cidrs.
func (r *simRouter) host(cidrs ...string) *simEndpointNet {
	return newSimEndpointNet(r, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, cidrs...))
}

// open is how many sockets are bound on r.
func (r *simRouter) open() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sockets)
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("still waiting: %s", what)
		}
	}
}

var anAddress = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b|(?i)[0-9a-f]{1,4}:[0-9a-f]{0,4}:[0-9a-f:]+|(stuns?|turns?):|example\.`)

type roundOut struct {
	r    lend.UDPRoute
	attr *tunnel.PathAttribution
	err  error
	took time.Duration
	end  time.Time
}

// fallback is why the round found nothing, "" when its error is none of
// reachability: only a DirectFallbackError lets a lease go on without a route.
func (o roundOut) fallback() tunnel.FallbackReason {
	fb, ok := lend.AsDirectFallbackError(o.err)
	if !ok {
		return ""
	}
	return fb.Reason
}

// runRound runs one ICE round on both sides, its candidates carried by
// channels. edit changes one side's parameters; Token.Role says whose. The
// context of the rounds ends with them, as it does on a lease.
func runRound(t *testing.T, ctx context.Context, g *grants, caller, host *p2p.Provider, edit func(role string, p *lend.RoundParams)) (c, h roundOut) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	toHost, toCaller := make(chan lend.PathCandidates, 2), make(chan lend.PathCandidates, 2)
	run := func(pr *p2p.Provider, b *lend.BootstrapResult, out chan<- lend.PathCandidates, in <-chan lend.PathCandidates) roundOut {
		p := lend.RoundParams{
			Token: b.Token, TicketExpiresAtUnix: b.Grant.Ticket.ExpiresAtUnix,
			RoundRequest: lend.RoundRequest{
				Timeout: 5 * time.Second, Remote: in,
				Send: func(_ context.Context, w lend.PathCandidates) error { out <- w; return nil },
			},
		}
		if edit != nil {
			edit(b.Token.Role(), &p)
		}
		begin := time.Now()
		r, attr, err := pr.Round(ctx, p)
		end := time.Now()
		o := roundOut{r, attr, err, end.Sub(begin), end}
		// Beside a route that has no way yet there is the reason why.
		if r == nil && err == nil || r != nil && err != nil && o.fallback() == "" && ctx.Err() == nil {
			t.Errorf("%s: route %v with error %v", b.Token.Role(), r, err)
		}
		if r != nil {
			t.Cleanup(func() { _ = r.Close() })
		}
		report, _ := json.Marshal(attr)
		if err != nil {
			report = append(report, err.Error()...)
		}
		if m := anAddress.Find(report); m != nil {
			t.Errorf("%s: an address in what the round reports: %s", b.Token.Role(), m)
		}
		return o
	}
	done := make(chan roundOut, 1)
	go func() { done <- run(host, g.host, toCaller, toHost) }()
	c = run(caller, g.caller, toHost, toCaller)
	return c, <-done
}

// mustRound is runRound where both sides find a route of the kind want.
func mustRound(t *testing.T, g *grants, caller, host *p2p.Provider, want tunnel.PathKind, edit func(role string, p *lend.RoundParams)) (c, h roundOut) {
	t.Helper()
	c, h = runRound(t, t.Context(), g, caller, host, edit)
	if c.err != nil || h.err != nil {
		t.Fatalf("round: caller %v, host %v", c.err, h.err)
	}
	if want != "" && (c.r.Path() != want || h.r.Path() != want) {
		t.Fatalf("paths: caller %q, host %q, want %q", c.r.Path(), h.r.Path(), want)
	}
	return c, h
}

// exchange passes a frame each way over what a round found. Route frames
// begin with 0x80..0xbf, clear of STUN and TURN on the same socket.
func exchange(t *testing.T, a, b lend.UDPRoute) {
	t.Helper()
	frame := append([]byte{0x80}, bytes.Repeat([]byte{7}, 1300)...)
	for _, dir := range [][2]lend.UDPRoute{{a, b}, {b, a}} {
		got := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 2048)
			n, _, _ := dir[1].Read(buf)
			got <- buf[:n]
		}()
		for i := 0; ; i++ {
			if err := dir[0].Send(frame); err != nil {
				t.Fatal(err)
			}
			select {
			case b := <-got:
				if !bytes.Equal(b, frame) {
					t.Fatalf("a frame arrived as %d bytes", len(b))
				}
			case <-time.After(300 * time.Millisecond):
				if i < 10 {
					continue
				}
				t.Fatal("no frame arrives")
			}
			break
		}
	}
}

// bufferedPipeConn is a non-blocking buffered in-memory net.Conn pair that
// avoids Go crypto/tls.Conn.Close()'s 5-second close_notify write stall on
// unbuffered net.Pipe() when one side closes /v1/lend.
type bufferedPipeSide struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	closed  bool
	notify  chan struct{}
	readDL  time.Time
	writeDL time.Time
}

type bufferedPipeConn struct {
	rx *bufferedPipeSide
	tx *bufferedPipeSide
}

func newBufferedTestPipe() (net.Conn, net.Conn) {
	a := &bufferedPipeSide{notify: make(chan struct{}, 1)}
	b := &bufferedPipeSide{notify: make(chan struct{}, 1)}
	return &bufferedPipeConn{rx: a, tx: b}, &bufferedPipeConn{rx: b, tx: a}
}

func (s *bufferedPipeSide) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (c *bufferedPipeConn) Read(p []byte) (int, error) {
	for {
		c.rx.mu.Lock()
		if c.rx.buf.Len() > 0 {
			n, _ := c.rx.buf.Read(p)
			c.rx.mu.Unlock()
			return n, nil
		}
		if c.rx.closed {
			c.rx.mu.Unlock()
			return 0, io.EOF
		}
		dl := c.rx.readDL
		c.rx.mu.Unlock()

		var timer *time.Timer
		var timeoutCh <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, &simTimeoutErr{}
			}
			timer = time.NewTimer(rem)
			timeoutCh = timer.C
		}
		select {
		case <-c.rx.notify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeoutCh:
			return 0, &simTimeoutErr{}
		}
	}
}

func (c *bufferedPipeConn) Write(p []byte) (int, error) {
	c.tx.mu.Lock()
	defer c.tx.mu.Unlock()
	if c.tx.closed {
		return 0, io.ErrClosedPipe
	}
	n, _ := c.tx.buf.Write(p)
	c.tx.signal()
	return n, nil
}

func (c *bufferedPipeConn) Close() error {
	c.rx.mu.Lock()
	c.rx.closed = true
	c.rx.signal()
	c.rx.mu.Unlock()
	c.tx.mu.Lock()
	c.tx.closed = true
	c.tx.signal()
	c.tx.mu.Unlock()
	return nil
}

func (c *bufferedPipeConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *bufferedPipeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *bufferedPipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}
func (c *bufferedPipeConn) SetReadDeadline(t time.Time) error {
	c.rx.mu.Lock()
	c.rx.readDL = t
	c.rx.signal()
	c.rx.mu.Unlock()
	return nil
}
func (c *bufferedPipeConn) SetWriteDeadline(t time.Time) error {
	c.tx.mu.Lock()
	c.tx.writeDL = t
	c.tx.mu.Unlock()
	return nil
}

// startFakeSTUNServer runs a hermetic in-memory STUN Binding responder on conn.
// mapFn optionally overrides the XOR-MAPPED-ADDRESS returned for a sender (nil
// returns the sender's observed ip:port as seen by the server, e.g. after vnet NAT).
func startFakeSTUNServer(
	t *testing.T,
	conn transport.UDPConn,
	delay time.Duration,
	mapFn func(from *net.UDPAddr) (net.IP, int),
) (requests *atomic.Int64) {
	t.Helper()
	var reqCount atomic.Int64
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var req stun.Message
			req.Raw = append([]byte(nil), buf[:n]...)
			if err := req.Decode(); err != nil || req.Type != stun.BindingRequest {
				continue
			}
			reqCount.Add(1)
			txID := req.TransactionID
			peer := &net.UDPAddr{IP: append(net.IP(nil), from.IP...), Port: from.Port}
			reply := func() {
				ip, port := peer.IP, peer.Port
				if mapFn != nil {
					ip, port = mapFn(peer)
				}
				resp, berr := stun.Build(
					stun.NewTransactionIDSetter(txID),
					stun.BindingSuccess,
					&stun.XORMappedAddress{IP: ip, Port: port},
					stun.Fingerprint,
				)
				if berr != nil {
					return
				}
				_, _ = conn.WriteToUDP(resp.Raw, peer)
			}
			if delay > 0 {
				go func() {
					time.Sleep(delay)
					reply()
				}()
			} else {
				reply()
			}
		}
	}()
	return &reqCount
}

type testNoopLoggerFactory struct{}

func (testNoopLoggerFactory) NewLogger(string) logging.LeveledLogger { return testNoopLogger{} }

type testNoopLogger struct{}

func (testNoopLogger) Trace(string)          {}
func (testNoopLogger) Tracef(string, ...any) {}
func (testNoopLogger) Debug(string)          {}
func (testNoopLogger) Debugf(string, ...any) {}
func (testNoopLogger) Info(string)           {}
func (testNoopLogger) Infof(string, ...any)  {}
func (testNoopLogger) Warn(string)           {}
func (testNoopLogger) Warnf(string, ...any)  {}
func (testNoopLogger) Error(string)          {}
func (testNoopLogger) Errorf(string, ...any) {}

// ephemeralVNet wraps *vnet.Net so Port==0 binds allocate from macOS-like
// ephemeral ports [49152, 60000] instead of pion/vnet's default [5000, 5999],
// avoiding random collisions with forbiddenRemotePorts (5060/5061/5351/5353/5355).
type ephemeralVNet struct {
	*vnet.Net
	nextPort atomic.Int32
}

func wrapEphemeralVNet(n *vnet.Net) *ephemeralVNet {
	e := &ephemeralVNet{Net: n}
	e.nextPort.Store(49152)
	return e
}

func (e *ephemeralVNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	if locAddr != nil && locAddr.Port == 0 {
		for range 64 {
			port := int(e.nextPort.Add(1))
			if port > 60000 {
				e.nextPort.Store(49152)
				port = int(e.nextPort.Add(1))
			}
			cp := &net.UDPAddr{IP: locAddr.IP, Port: port, Zone: locAddr.Zone}
			c, err := e.Net.ListenUDP(network, cp)
			if err == nil {
				return c, nil
			}
		}
	}
	return e.Net.ListenUDP(network, locAddr)
}

// buildVNetRoutedOverlay constructs a two-subnet pion vnet overlay:
//   - WAN router 198.51.100.0/24 with optional ChunkFilter and MinDelay
//   - Caller behind EIM/EIF NAT router (LAN 10.10.0.0/24 -> WAN 198.51.100.10)
//   - Host on WAN 198.51.100.20 (non-on-link with Caller -> direct_p2p)
//   - STUN endpoint on WAN 198.51.100.30
func buildVNetRoutedOverlay(
	t *testing.T,
	oneWayDelay time.Duration,
	filter vnet.ChunkFilter,
) (callerNet, hostNet, stunNet transport.Net, wan *vnet.Router) {
	t.Helper()
	var err error
	wan, err = vnet.NewRouter(&vnet.RouterConfig{
		CIDR:          "198.51.100.0/24",
		MinDelay:      oneWayDelay,
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if filter != nil {
		wan.AddChunkFilter(filter)
	}

	nat, err := vnet.NewRouter(&vnet.RouterConfig{
		CIDR:      "10.10.0.0/24",
		StaticIPs: []string{"198.51.100.10"},
		NATType: &vnet.NATType{
			MappingBehavior:   vnet.EndpointIndependent,
			FilteringBehavior: vnet.EndpointIndependent,
		},
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddRouter(nat); err != nil {
		t.Fatal(err)
	}

	rawCallerNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.10.0.2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := nat.AddNet(rawCallerNet); err != nil {
		t.Fatal(err)
	}

	rawHostNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.20"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawHostNet); err != nil {
		t.Fatal(err)
	}

	rawStunNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawStunNet); err != nil {
		t.Fatal(err)
	}

	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })
	return wrapEphemeralVNet(rawCallerNet), wrapEphemeralVNet(rawHostNet), wrapEphemeralVNet(rawStunNet), wan
}

const upBroadcast = net.FlagUp | net.FlagBroadcast

type roundEdit = func(role string, p *lend.RoundParams)

func edits(all ...roundEdit) roundEdit {
	return func(role string, p *lend.RoundParams) {
		for _, e := range all {
			e(role, p)
		}
	}
}

func withSTUN(uri string) roundEdit {
	return func(_ string, p *lend.RoundParams) { p.STUNURI = uri }
}

// ownerTURN gives the Host, and only it, a TURN server.
func ownerTURN(secret, host string, port int) roundEdit {
	return func(role string, p *lend.RoundParams) {
		if role == "host" {
			p.TURNURI = fmt.Sprintf("turn:%s:%d", host, port)
			p.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(secret, now, ttl)
			}
		}
	}
}

// beforeWave2 brings in's first wave at once and calls f before the second.
func beforeWave2(t *testing.T, in <-chan lend.PathCandidates, f func(lend.PathCandidates)) <-chan lend.PathCandidates {
	out := make(chan lend.PathCandidates, 2)
	go func() {
		for i := range 2 {
			select {
			case w := <-in:
				if i == 1 {
					f(w)
				}
				out <- w
			case <-t.Context().Done():
				return
			}
		}
	}()
	return out
}
