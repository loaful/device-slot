package p2p_test

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestRoundFindsAPinnedRoute(t *testing.T) {
	c, h := mustRound(t, granted(t, lend.TransportAuto, false), loopbackProvider(&loopbackTestNet{}), loopbackProvider(&loopbackTestNet{}), tunnel.PathDirectLAN, nil)
	exchange(t, c.r, h.r)
	buf := make([]byte, 2048)
	ended := make(chan error, 1)
	go func() { _, _, err := h.r.Read(buf); ended <- err }()
	begin := time.Now()
	_, _ = h.r.Close(), c.r.Close()
	if d := time.Since(begin); d > 20*time.Millisecond {
		t.Fatalf("close took %v", d)
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("a closed route still reads")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("close does not end a blocked read")
	}
}

// The peer's second wave may be late or never come; the route does not wait.
func TestRouteDoesNotWaitForWave2(t *testing.T) {
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()
	c, h := mustRound(t, granted(t, lend.TransportDirect, true), providerOn(router.host("10.93.0.1/24")), providerOn(router.host("10.93.0.2/24")), tunnel.PathDirectLAN,
		func(_ string, p *lend.RoundParams) {
			p.STUNURI, p.STUNGatherTimeout = "stun:198.51.100.99:3478", 1800*time.Millisecond // nobody answers
		})
	if c.took > 1200*time.Millisecond || h.took > 1200*time.Millisecond {
		t.Fatalf("the rounds took %v and %v", c.took, h.took)
	}
	exchange(t, c.r, h.r)
	_, _ = c.r.Close(), h.r.Close()
	waitFor(t, "the sockets of a closed route", func() bool { return router.open() == 0 })
}

// A route found shortly before the round's time is over lives on after it.
func TestARouteFoundLateOutlivesItsRound(t *testing.T) {
	const limit = 1650 * time.Millisecond
	begin := time.Now()
	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 120*time.Millisecond, func(vnet.Chunk) bool { return time.Since(begin) > 950*time.Millisecond })
	g := granted(t, lend.TransportDirect, false)
	begin = time.Now()
	c, h := mustRound(t, g, providerOn(callerNet), providerOn(hostNet), tunnel.PathDirectP2P, func(_ string, p *lend.RoundParams) { p.Timeout = limit })
	for role, a := range map[string]*tunnel.PathAttribution{"caller": c.attr, "host": h.attr} {
		if a.Phases.GatherMS <= 0 || a.Phases.FirstRemoteWaveMS <= 0 || a.Phases.ICESelectedMS < 850 || a.DirectAttemptMS < a.Phases.ICESelectedMS || a.DirectAttemptMS > limit.Milliseconds()+100 {
			t.Errorf("%s: %+v", role, a)
		}
	}
	time.Sleep(limit - time.Since(begin) + 100*time.Millisecond)
	exchange(t, c.r, h.r)
}

// A later round of a lease has new credentials and sockets of its own. The
// routes of the rounds before it serve until they are closed.
func TestALaterRoundLeavesTheOlderRoute(t *testing.T) {
	topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	caller, host := providerOn(topo.callerNet), providerOn(topo.hostNet)
	g := granted(t, lend.TransportAuto, false)
	ufrags := map[string]bool{}
	var routes [][2]lend.UDPRoute
	for i, class := range []lend.PathClass{lend.ClassDirect, lend.ClassTURN, lend.ClassDirect, lend.ClassTURN} {
		want := tunnel.PathDirectP2P
		if class == lend.ClassTURN {
			want = tunnel.PathTurnUDP
		}
		c, h := mustRound(t, g, caller, host, want, func(role string, p *lend.RoundParams) {
			p.Class = class
			ownerTURN(turnSecret, turnIP, turnPort)(role, p)
			if send := p.Send; role == "caller" {
				p.Send = func(ctx context.Context, w lend.PathCandidates) error {
					ufrags[w.Ufrag+w.Pwd] = true
					return send(ctx, w)
				}
			}
		})
		if class == lend.ClassTURN && (c.r.Rebind() || h.r.Rebind()) {
			t.Fatal("a route over an allocation says that it can move")
		}
		routes = append(routes, [2]lend.UDPRoute{c.r, h.r})
		if len(ufrags) != i+1 {
			t.Fatalf("round %d used old credentials", i+1)
		}
		for _, r := range routes {
			exchange(t, r[0], r[1])
		}
	}
	if n := srv.activeAllocations.Load(); n != 2 {
		t.Fatalf("%d allocations for two TURN routes", n)
	}
	_, _ = routes[1][0].Close(), routes[1][1].Close()
	waitFor(t, "the allocation of the closed route", func() bool { return srv.activeAllocations.Load() == 1 })
	exchange(t, routes[3][0], routes[3][1])
	for _, r := range routes {
		_, _ = r[0].Close(), r[1].Close()
	}
	srv.WaitActiveAllocationsZero(t, 3*time.Second)
}

// The digest names an address without showing it, and changes with it. After
// a change a new round finds a route from the new address.
func TestANewAddressChangesTheDigestAndMakesARoute(t *testing.T) {
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()
	phone := router.host("10.40.1.10/24")
	caller, host := providerOn(phone), providerOn(router.host("10.40.9.9/24"))
	g := granted(t, lend.TransportDirect, false)
	digest := func() string {
		d, err := caller.LocalInterfaces(g.caller.Token)
		if err != nil {
			t.Fatal(err)
		}
		if anAddress.MatchString(d) || strings.Contains(d, "10.40") {
			t.Fatalf("digest %q shows the address", d)
		}
		return d
	}
	old := digest()
	if old == "" || old != digest() {
		t.Fatalf("digest %q does not stand still", old)
	}
	c, h := mustRound(t, g, caller, host, tunnel.PathDirectP2P, nil)
	exchange(t, c.r, h.r)

	addr := "10.40.1.10"
	router.dropFromIP.Store(&addr) // the old network is gone
	phone.ifaces = nil
	if d := digest(); d != "" {
		t.Fatalf("digest %q of no address", d)
	}
	seen := map[string]bool{old: true}
	for _, now := range []*transport.Interface{
		makeSimIface(1, "en0", upBroadcast, "10.40.1.11/24"),
		makeSimIface(1, "en0", upBroadcast, "10.40.1.10/16"),
		makeSimIface(2, "en5", upBroadcast, "10.40.1.10/24"),
		makeSimIface(2, "en5", upBroadcast, "10.41.2.20/24"),
	} {
		phone.ifaces = []*transport.Interface{now}
		if d := digest(); seen[d] {
			t.Fatalf("%v: a digest seen before", now.Name)
		} else {
			seen[d] = true
		}
	}
	c, h = mustRound(t, g, caller, host, tunnel.PathDirectP2P, nil)
	exchange(t, c.r, h.r)
}

// What a round finds carries a whole lease with the production transport,
// first over a direct route, then over the owner's TURN server.
func TestARouteCarriesALease(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(ctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	for _, want := range []tunnel.PathKind{tunnel.PathDirectP2P, tunnel.PathTurnUDP} {
		t.Run(string(want), func(t *testing.T) {
			filter := vnet.ChunkFilter(nil)
			if want == tunnel.PathTurnUDP {
				filter = blockDirectWANFilter
			}
			topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, filter)
			srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
			g := granted(t, lend.TransportAuto, false)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			type out struct {
				n   lend.Negotiated
				err error
			}
			run := func(b *lend.BootstrapResult, prov *p2p.Provider, edit func(*lend.NegotiateParams)) out {
				p := lend.NegotiateParams{Boot: b, Broker: ts.URL + "/slot", Open: leasetest.Open, Direct: prov, DirectTimeout: 8 * time.Second, RelayAfter: -1}
				edit(&p)
				n, err := lend.Negotiate(ctx, p)
				return out{n, err}
			}
			done := make(chan out, 1)
			go func() {
				done <- run(g.host, providerOn(topo.hostNet), func(p *lend.NegotiateParams) {
					var r lend.RoundParams
					ownerTURN(turnSecret, turnIP, turnPort)("host", &r)
					p.Key, p.TURNURI, p.TURNCredential = g.hostKey, r.TURNURI, r.TURNCredential
				})
			}()
			c := run(g.caller, providerOn(topo.callerNet), func(p *lend.NegotiateParams) { p.Key = g.callerKey })
			h := <-done
			if c.err != nil || h.err != nil {
				t.Fatalf("caller %v, host %v", c.err, h.err)
			}
			defer h.n.Lease.Close()
			defer c.n.Lease.Close()
			if c.n.Lease.Path() != want || h.n.Lease.Path() != want {
				t.Fatalf("the lease is on %q and %q, want %q", c.n.Lease.Path(), h.n.Lease.Path(), want)
			}
			go func() {
				st, err := h.n.Lease.AcceptStream(ctx)
				if err != nil {
					return
				}
				_, _ = io.Copy(st, st)
				_ = st.CloseWrite()
			}()
			st, err := c.n.Lease.OpenStream(ctx, route.Bulk)
			if err != nil {
				t.Fatal(err)
			}
			payload := strings.Repeat("a frame of the lease ", 20_000)
			go func() { _, _ = io.WriteString(st, payload); _ = st.CloseWrite() }()
			if got, err := io.ReadAll(st); err != nil || string(got) != payload {
				t.Fatalf("%d of %d bytes came back: %v", len(got), len(payload), err)
			}
			_, _ = c.n.Lease.Close(), h.n.Lease.Close()
			srv.WaitActiveAllocationsZero(t, 5*time.Second)
		})
	}
}
