package lend_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// roomBroker is a broker that counts the room sockets it was asked for.
type roomBroker struct {
	url   string
	rooms atomic.Int32
	// room, when set, answers /v1/room in place of the broker.
	room atomic.Pointer[http.HandlerFunc]
}

func startRoomBroker(t *testing.T) *roomBroker {
	t.Helper()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	b := &roomBroker{}
	real := bs.Handler()
	stop := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/room") {
			b.rooms.Add(1)
			if h := b.room.Load(); h != nil {
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				go func() {
					select {
					case <-stop:
						cancel()
					case <-ctx.Done():
					}
				}()
				(*h)(w, r.WithContext(ctx))
				return
			}
		}
		real.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		close(stop)
		_ = bs.Close(context.Background())
		ts.Close()
	})
	b.url = ts.URL + "/slot"
	return b
}

func (b *roomBroker) setRoom(h http.HandlerFunc) { b.room.Store(&h) }

func stalledRoom(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func refusedRoom(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusServiceUnavailable)
}

// memRoute is one end of a UDP path in memory.
type memRoute struct {
	path tunnel.PathKind
	lost *atomic.Bool // drops what this end sends
	peer *memRoute
	in   chan []byte
	done chan struct{}
	once sync.Once
}

func newMemRoutes(path tunnel.PathKind, lostA, lostB *atomic.Bool) (a, b *memRoute) {
	a = &memRoute{path: path, lost: lostA, in: make(chan []byte, 4096), done: make(chan struct{})}
	b = &memRoute{path: path, lost: lostB, in: make(chan []byte, 4096), done: make(chan struct{})}
	a.peer, b.peer = b, a
	return a, b
}

func (r *memRoute) Path() tunnel.PathKind { return r.path }

func (r *memRoute) Send(b []byte) error {
	if !r.lost.Load() {
		select {
		case r.peer.in <- bytes.Clone(b):
		default:
		}
	}
	return nil
}

// It has one way, which neither end can leave.
func (r *memRoute) Ask(b []byte) error                 { return r.Send(b) }
func (r *memRoute) Answer(_ route.Way, b []byte) error { return r.Send(b) }
func (r *memRoute) Settle(route.Way) bool              { return true }
func (r *memRoute) Seek()                              {}
func (r *memRoute) Rebind() bool                       { return false }
func (r *memRoute) Adopt(lend.UDPRoute) bool           { return false }

func (r *memRoute) Read(b []byte) (int, route.Way, error) {
	select {
	case p := <-r.in:
		return copy(b, p), nil, nil
	case <-r.done:
		return 0, nil, net.ErrClosed
	}
}

func (r *memRoute) Close() error {
	r.once.Do(func() { close(r.done) })
	return nil
}

// sideRound says how one side's rounds end.
type sideRound struct {
	attr  *tunnel.PathAttribution
	err   error         // nil: the first round finds the route
	after time.Duration // how long a round takes

	rounds atomic.Int32
	begun  chan struct{} // closed when the first round begins
	first  lend.RoundParams
	lost   atomic.Bool // loses what this side sends
}

// fakeDirect is the direct provider of both sides of one lease: the first
// rounds of the two find one route in memory, later ones find nothing.
type fakeDirect struct {
	caller, host sideRound
	path         tunnel.PathKind
	once         sync.Once
	a, b         *memRoute
}

func newFakeDirect() *fakeDirect {
	f := &fakeDirect{path: tunnel.PathDirectP2P}
	f.caller.begun, f.host.begun = make(chan struct{}), make(chan struct{})
	return f
}

func (f *fakeDirect) LocalInterfaces(lend.GrantedPath) (string, error) { return "", nil }

func (f *fakeDirect) Round(ctx context.Context, p lend.RoundParams) (lend.UDPRoute, *tunnel.PathAttribution, error) {
	s := &f.host
	if p.Token.Role() == "caller" {
		s = &f.caller
	}
	first := s.rounds.Add(1) == 1
	if first {
		s.first = p
		close(s.begun)
	}
	nothing := &lend.DirectFallbackError{Reason: tunnel.FallbackICETimeout, Err: errors.New("no pair"), Attribution: s.attr}
	wait := s.after
	late := p.Timeout > 0 && wait > p.Timeout
	if late {
		wait = p.Timeout
	}
	select {
	case <-time.After(wait):
	case <-ctx.Done():
		return nil, s.attr, nothing
	}
	switch {
	case s.err != nil:
		return nil, s.attr, s.err
	case !first || late:
		return nil, s.attr, nothing
	}
	f.once.Do(func() { f.a, f.b = newMemRoutes(f.path, &f.caller.lost, &f.host.lost) })
	if s == &f.caller {
		return f.a, s.attr, nil
	}
	return f.b, s.attr, nil
}

func noPair(why tunnel.FallbackReason) error {
	return &lend.DirectFallbackError{Reason: why, Err: errors.New("no pair")}
}

// params are the NegotiateParams of one side of bp.
func (bp *bootstrappedPair) params(caller bool, brokerURL string, direct lend.DirectProvider) lend.NegotiateParams {
	p := lend.NegotiateParams{
		Boot: bp.hostBoot, Key: bp.hostPriv, Broker: brokerURL, Open: leasetest.Open, Direct: direct,
		LeaseDL: bp.leaseDL, CtlDL: bp.ctlDL,
	}
	if caller {
		p.Boot, p.Key = bp.callerBoot, bp.sec.CallerPriv
	}
	return p
}

type negotiated struct {
	lend.Negotiated
	err  error
	took time.Duration
}

// negotiate runs one side and closes its lease when the test ends.
func negotiate(t *testing.T, ctx context.Context, p lend.NegotiateParams) <-chan negotiated {
	ch := make(chan negotiated, 1)
	start := time.Now()
	go func() {
		n, err := lend.Negotiate(ctx, p)
		if n.Lease != nil {
			t.Cleanup(func() { _ = n.Lease.Close() })
		}
		ch <- negotiated{Negotiated: n, err: err, took: time.Since(start)}
	}()
	return ch
}

// negotiateBoth runs both sides of bp to their end.
func negotiateBoth(t *testing.T, ctx context.Context, bp *bootstrappedPair, brokerURL string, direct lend.DirectProvider, edit func(caller bool, p *lend.NegotiateParams)) (caller, host negotiated) {
	t.Helper()
	cp, hp := bp.params(true, brokerURL, direct), bp.params(false, brokerURL, direct)
	if edit != nil {
		edit(true, &cp)
		edit(false, &hp)
	}
	hostCh := negotiate(t, ctx, hp)
	callerCh := negotiate(t, ctx, cp)
	return <-callerCh, <-hostCh
}

func mustBoth(t *testing.T, caller, host negotiated) {
	t.Helper()
	if caller.err != nil || host.err != nil {
		t.Fatalf("negotiate: caller %v, host %v", caller.err, host.err)
	}
}

// eventually waits for something the lease does on its own.
func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", within, what)
		}
	}
}

// echo proves that a stream of the lease passes in both directions.
func echo(t *testing.T, ctx context.Context, caller, host lend.Lease, msg string) {
	t.Helper()
	failed := make(chan error, 1)
	go func() {
		st, err := host.AcceptStream(ctx)
		if err == nil {
			buf := make([]byte, len(msg))
			if _, err = io.ReadFull(st, buf); err == nil {
				_, err = st.Write(buf)
			}
			defer st.Close()
		}
		failed <- err
	}()
	st, err := caller.OpenStream(ctx, route.Interactive)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer st.Close()
	if _, err := st.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(st, got); err != nil || string(got) != msg {
		t.Fatalf("echo = %q, %v", got, err)
	}
	if err := <-failed; err != nil {
		t.Fatalf("host: %v", err)
	}
}

// The Caller's direct attempt has 700 ms to itself. Then both sides use the
// relay, the Host only once it was told so, and the attempt goes on: the
// route it finds later takes the running lease over.
func TestRelayJoinsAfter700msAndALateDirectRouteTakesOver(t *testing.T) {
	b := startRoomBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
	direct := newFakeDirect()
	direct.caller.after, direct.host.after = 1800*time.Millisecond, 1800*time.Millisecond

	hostCh := negotiate(t, ctx, bp.params(false, b.url, direct))
	callerCh := negotiate(t, ctx, bp.params(true, b.url, direct))
	<-direct.caller.begun
	time.Sleep(600 * time.Millisecond)
	if n := b.rooms.Load(); n != 0 {
		t.Fatalf("%d room sockets before the direct attempt had its 700 ms", n)
	}
	c, h := <-callerCh, <-hostCh
	mustBoth(t, c, h)
	if c.took < 700*time.Millisecond || c.took > 1700*time.Millisecond {
		t.Fatalf("the lease began after %s, want over the relay between 0.7 s and the end of the round", c.took)
	}
	for side, n := range map[string]negotiated{"caller": c, "host": h} {
		if n.Lease.Path() != tunnel.PathRelay || n.FallbackReason != tunnel.FallbackRelayDial {
			t.Fatalf("%s began on %s (%s), want relay (relay_dial)", side, n.Lease.Path(), n.FallbackReason)
		}
	}
	echo(t, ctx, c.Lease, h.Lease, "over the relay")
	eventually(t, 5*time.Second, "both sides on the late direct route", func() bool {
		return c.Lease.Path() == tunnel.PathDirectP2P && h.Lease.Path() == tunnel.PathDirectP2P
	})
	echo(t, ctx, c.Lease, h.Lease, "over the direct route")
}

// A direct route that answers in time leaves the broker's room alone.
func TestDirectInTimeNeverTouchesTheRelay(t *testing.T) {
	b := startRoomBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
	c, h := negotiateBoth(t, ctx, bp, b.url, newFakeDirect(), nil)
	mustBoth(t, c, h)
	if c.Lease.Path() != tunnel.PathDirectP2P || h.Lease.Path() != tunnel.PathDirectP2P || c.FallbackReason != "" || h.FallbackReason != "" {
		t.Fatalf("paths %s/%s, reasons %q/%q", c.Lease.Path(), h.Lease.Path(), c.FallbackReason, h.FallbackReason)
	}
	time.Sleep(900 * time.Millisecond)
	if n := b.rooms.Load(); n != 0 {
		t.Fatalf("%d room sockets on a lease that began direct", n)
	}
}

// Only the Caller lets the relay in: a Host whose own round found nothing
// waits for it, and a Caller refuses a path_choose from the Host.
func TestOnlyTheCallerChoosesTheRelay(t *testing.T) {
	t.Run("host waits", func(t *testing.T) {
		b := startRoomBroker(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
		direct := newFakeDirect()
		direct.host.err = noPair(tunnel.FallbackUDPBlocked)
		p := bp.params(false, b.url, direct)
		p.Limit = 1500 * time.Millisecond
		var chose atomic.Bool
		go func() {
			for {
				m, err := bp.callerBoot.Signaling.ReadMessage(ctx)
				if err != nil {
					return
				}
				if m.Choose != nil {
					chose.Store(true)
				}
			}
		}()
		h := <-negotiate(t, ctx, p)
		if h.err == nil || h.took < 1400*time.Millisecond {
			t.Fatalf("host alone: %v after %s, want its limit", h.err, h.took)
		}
		if n := b.rooms.Load(); n != 0 || chose.Load() {
			t.Fatalf("the Host opened %d room sockets by itself (told the Caller: %v)", n, chose.Load())
		}
	})
	t.Run("caller refuses", func(t *testing.T) {
		b := startRoomBroker(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
		direct := newFakeDirect()
		direct.caller.after = 3 * time.Second
		p := bp.params(true, b.url, direct)
		p.RelayAfter = -1
		callerCh := negotiate(t, ctx, p)
		if err := bp.hostBoot.Signaling.SendChoose(ctx, lend.PathChoose{Path: tunnel.PathRelay, Attempt: 1, Reason: tunnel.FallbackICETimeout}); err != nil {
			t.Fatal(err)
		}
		c := <-callerCh
		if envelope.As(c.err).Code != envelope.CodeCapabilityUnsupported || b.rooms.Load() != 0 {
			t.Fatalf("caller: %v, %d room sockets", c.err, b.rooms.Load())
		}
	})
	t.Run("host under forced direct refuses", func(t *testing.T) {
		b := startRoomBroker(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportDirect, lend.TransportAuto)
		direct := newFakeDirect()
		direct.host.after = 3 * time.Second
		hostCh := negotiate(t, ctx, bp.params(false, b.url, direct))
		if err := bp.callerBoot.Signaling.SendChoose(ctx, lend.PathChoose{Path: tunnel.PathRelay, Attempt: 1, Reason: tunnel.FallbackICETimeout}); err != nil {
			t.Fatal(err)
		}
		h := <-hostCh
		if envelope.As(h.err).Code != envelope.CodeCapabilityUnsupported || b.rooms.Load() != 0 {
			t.Fatalf("host: %v, %d room sockets", h.err, b.rooms.Load())
		}
	})
}

// Under forced direct a round that finds nothing ends the lease.
func TestForcedDirectNeverUsesTheRelay(t *testing.T) {
	b := startRoomBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportDirect, lend.TransportAuto)
	direct := newFakeDirect()
	direct.caller.err, direct.caller.after = noPair(tunnel.FallbackUDPBlocked), 900*time.Millisecond
	direct.host.err, direct.host.after = noPair(tunnel.FallbackUDPBlocked), 900*time.Millisecond
	c, h := negotiateBoth(t, ctx, bp, b.url, direct, nil)
	for side, n := range map[string]negotiated{"caller": c, "host": h} {
		if envelope.As(n.err).Code != envelope.CodeBrokerUnreachable || n.Lease != nil {
			t.Fatalf("%s: %v", side, n.err)
		}
	}
	if c.FallbackReason != tunnel.FallbackUDPBlocked || c.Phase != tunnel.PhaseDirectAttempt {
		t.Fatalf("caller reports %q in %q", c.FallbackReason, c.Phase)
	}
	if n := b.rooms.Load(); n != 0 {
		t.Fatalf("%d room sockets under forced direct", n)
	}

	bp = setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportDirect, lend.TransportAuto)
	c = <-negotiate(t, ctx, bp.params(true, b.url, nil))
	if envelope.As(c.err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("forced direct without a provider: %v", c.err)
	}
}

// Once the lease runs and the first round is over, neither side keeps its
// /v1/lend connection; while the round goes on, both do.
func TestLendConnectionEndsWithTheFirstRound(t *testing.T) {
	closed := func(bp *bootstrappedPair) func() bool {
		return func() bool { return bp.callerClosed.Load() && bp.hostClosed.Load() }
	}
	for _, mode := range []lend.TransportMode{lend.TransportRelay, lend.TransportAuto} {
		t.Run(string(mode)+" without a running round", func(t *testing.T) {
			b := startRoomBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			bp := setupPipeBootstrappedPair(t, ctx, b.url, mode, lend.TransportAuto)
			c, h := negotiateBoth(t, ctx, bp, b.url, newFakeDirect(), nil)
			mustBoth(t, c, h)
			eventually(t, 5*time.Second, "both ends of /v1/lend closed", closed(bp))
			echo(t, ctx, c.Lease, h.Lease, "still there")
		})
	}
	t.Run("a round goes on", func(t *testing.T) {
		b := startRoomBroker(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bp := setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportAuto, lend.TransportAuto)
		direct := newFakeDirect()
		direct.caller.after, direct.host.after = 1200*time.Millisecond, 1200*time.Millisecond
		c, h := negotiateBoth(t, ctx, bp, b.url, direct, func(caller bool, p *lend.NegotiateParams) {
			if caller {
				p.RelayAfter = 50 * time.Millisecond
			}
		})
		mustBoth(t, c, h)
		if c.took > time.Second || bp.callerClosed.Load() || bp.hostClosed.Load() {
			t.Fatalf("after %s, /v1/lend closed while the first round still needs it: caller %v, host %v", c.took, bp.callerClosed.Load(), bp.hostClosed.Load())
		}
		eventually(t, 3*time.Second, "both ends of /v1/lend closed", closed(bp))
	})
}

// Both sides of one Accept hold the same secret, and no other lease has it.
func TestLeaseSecretIsSharedAndUnique(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const url = "https://relay.example.com/slot"
	seen := map[string]bool{}
	check := func(host, caller *lend.BootstrapResult) {
		t.Helper()
		if len(host.Secret) < 32 || !bytes.Equal(host.Secret, caller.Secret) {
			t.Fatalf("secrets of %d and %d bytes, equal %v", len(host.Secret), len(caller.Secret), bytes.Equal(host.Secret, caller.Secret))
		}
		if seen[string(host.Secret)] {
			t.Fatal("two leases share a secret")
		}
		seen[string(host.Secret)] = true
	}
	for range 2 {
		bp := setupPipeBootstrappedPair(t, ctx, url, lend.TransportAuto, lend.TransportAuto)
		check(bp.hostBoot, bp.callerBoot)
		sec := newTestOffer(t, url, androidInteract)
		cr, _, err := lend.NewClaimRequest(sec.Offer, lend.TransportAuto, true, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ores, oerr, cres, cerr := claimPair(t, sec, sec.Offer, cr, grantPicker(t, claimSpec(sec, androidInteract)))
		if oerr != nil || cerr != nil {
			t.Fatalf("claim: %v / %v", oerr, cerr)
		}
		check(ores, cres)
	}
}

// Every lease, granted on a request or on a claim, admits only the key its
// ticket names, on both sides.
func TestLeaseAdmitsOnlyTheKeysOfItsTicket(t *testing.T) {
	b := startRoomBroker(t)
	_, other, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(t *testing.T, ctx context.Context) *bootstrappedPair {
		sec := newTestOffer(t, b.url, androidInteract)
		cr, csec, err := lend.NewClaimRequest(sec.Offer, lend.TransportRelay, false, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		bp := &bootstrappedPair{sec: csec}
		ores, oerr, cres, cerr := claimPair(t, sec, sec.Offer, cr, func(_ context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
			g, hp, _, err := lend.BuildSignedClaimGrant(cr, claimSpec(sec, androidInteract))
			bp.hostPriv = hp
			return lend.ProviderDecision{Grant: g}, err
		})
		if oerr != nil || cerr != nil {
			t.Fatalf("bootstrap: %v / %v", oerr, cerr)
		}
		bp.hostBoot, bp.callerBoot = ores, cres
		bp.leaseDL, bp.ctlDL = leaseDeadlines(cres.Grant.Ticket, nil, nil)
		return bp
	}
	request := func(t *testing.T, ctx context.Context) *bootstrappedPair {
		return setupPipeBootstrappedPair(t, ctx, b.url, lend.TransportRelay, lend.TransportAuto)
	}
	for kind, boot := range map[string]func(*testing.T, context.Context) *bootstrappedPair{"lend": request, "claim": claim} {
		for _, tc := range []struct {
			name       string
			callerSide bool
			key        ed25519.PrivateKey
			ok         bool
		}{
			{name: "the ticket's keys", ok: true},
			{name: "another caller key", callerSide: true, key: other},
			{name: "another host key", key: other},
		} {
			t.Run(kind+" "+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				c, h := negotiateBoth(t, ctx, boot(t, ctx), b.url, nil, func(caller bool, p *lend.NegotiateParams) {
					p.Limit = 1500 * time.Millisecond
					if tc.key != nil && caller == tc.callerSide {
						p.Key = tc.key
					}
				})
				if tc.ok {
					mustBoth(t, c, h)
					echo(t, ctx, c.Lease, h.Lease, "admitted")
					return
				}
				if c.err == nil || h.err == nil || c.Lease != nil || h.Lease != nil {
					t.Fatalf("a lease with %s: caller %v, host %v", tc.name, c.err, h.err)
				}
				if !tc.callerSide && envelope.As(c.err).Code != envelope.CodeApprovalBindingFailed {
					t.Fatalf("caller: %v, want approval_binding_failed", c.err)
				}
			})
		}
	}
}
