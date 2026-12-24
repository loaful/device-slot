package p2p_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Nothing before Accept: without the path only a bootstrap grants there is no
// interface enumeration, no socket, no lookup.
func TestPreGrantZeroSocketAndZeroSTUN(t *testing.T) {
	var nets atomic.Int64
	base := &loopbackTestNet{}
	prov := loopbackProvider(base)
	prov.OnFilteredNetCreated = func(string, *p2p.FilteredNet) { nets.Add(1) }
	p := lend.RoundParams{STUNURI: lend.DefaultSTUNURI, RoundRequest: lend.RoundRequest{
		Send: func(context.Context, lend.PathCandidates) error { return nil }, Remote: make(chan lend.PathCandidates), Timeout: time.Second,
	}}
	if r, _, err := prov.Round(t.Context(), p); r != nil || err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("a round without a granted path: %v", err)
	}
	if _, err := prov.LocalInterfaces(lend.GrantedPath{}); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("addresses without a granted path: %v", err)
	}
	if nets.Load() != 0 || base.socketsOpened.Load() != 0 {
		t.Fatalf("%d networks, %d sockets before Accept", nets.Load(), base.socketsOpened.Load())
	}
}

// Forced relay makes no ICE on either side, and a relay-only owner makes no
// lease with a direct-only caller.
func TestForcedRelayZeroICESocketsAndConflictFailClosed(t *testing.T) {
	_, cerr, herr := accept(t, lend.TransportDirect, lend.TransportRelay, true, true)
	if envelope.As(cerr).Code != envelope.CodeCapabilityUnsupported || envelope.As(herr).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("direct against relay: caller %v, host %v, want capability_unsupported", cerr, herr)
	}
	g, cerr, herr := accept(t, lend.TransportRelay, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatal(cerr, herr)
	}
	router := newSimRouter(0)
	defer router.Close()
	var nets, credentials atomic.Int64
	prov := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		nets.Add(1)
		cfg.BaseNet = router.host("10.95.1.10/24", "2606:4700:1001::10/64")
		return p2p.NewFilteredNet(cfg)
	}}
	for _, b := range []*lend.BootstrapResult{g.caller, g.host} {
		if _, err := prov.LocalInterfaces(b.Token); err == nil || envelope.As(err).Code != envelope.CodeGuardRefused {
			t.Errorf("%s: addresses under forced relay: %v", b.Token.Role(), err)
		}
	}
	for _, class := range []lend.PathClass{lend.ClassAny, lend.ClassDirect, lend.ClassTURN} {
		c, h := runRound(t, t.Context(), g, prov, prov, func(_ string, p *lend.RoundParams) {
			p.Class, p.STUNURI, p.TURNURI = class, "stun:stun.example.test:3478", "turn:turn.example.test:3478"
			p.TURNCredential = func(time.Time, time.Duration) (lend.TURNCredential, error) {
				credentials.Add(1)
				return lend.TURNCredential{Username: "u", Password: "p"}, nil
			}
		})
		for role, o := range map[string]roundOut{"caller": c, "host": h} {
			if o.err == nil || envelope.As(o.err).Code != envelope.CodeGuardRefused {
				t.Errorf("%s, class %q under forced relay: %v", role, class, o.err)
			}
		}
	}
	if nets.Load() != 0 || credentials.Load() != 0 || router.packetsTX.Load() != 0 {
		t.Fatalf("forced relay made %d networks, read %d TURN credentials, sent %d packets", nets.Load(), credentials.Load(), router.packetsTX.Load())
	}
}

// A routed VPN is no LAN.
func TestDirectPathLabelP2POnRoutedVPN(t *testing.T) {
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()
	vpn := func(cidr string) *p2p.Provider {
		return providerOn(newSimEndpointNet(router, makeSimIface(1, "utun2", net.FlagUp|net.FlagPointToPoint, cidr)))
	}
	mustRound(t, granted(t, lend.TransportDirect, false), vpn("100.64.10.1/32"), vpn("100.64.10.2/32"), tunnel.PathDirectP2P, nil)
}

// Lost packets are a failure of reachability, which lets an auto lease go on
// over the relay. The round gives up its sockets.
func TestDroppedUDPIsAReachabilityFailure(t *testing.T) {
	for _, mode := range []lend.TransportMode{lend.TransportAuto, lend.TransportDirect} {
		router := newSimRouter(0)
		defer router.Close()
		router.dropAll.Store(true)
		c, h := runRound(t, t.Context(), granted(t, mode, false), providerOn(router.host("10.20.0.1/24")), providerOn(router.host("10.20.0.2/24")),
			func(_ string, p *lend.RoundParams) { p.Timeout = 600 * time.Millisecond })
		for role, o := range map[string]roundOut{"caller": c, "host": h} {
			if o.fallback() != tunnel.FallbackICETimeout || o.attr.FallbackReason != tunnel.FallbackICETimeout {
				t.Errorf("%s in %s: %v, attribution %+v", role, mode, o.err, o.attr)
			}
			if o.attr.Phases.GatherMS <= 0 || o.attr.Phases.FirstRemoteWaveMS <= 0 || o.attr.Phases.ICESelectedMS != 0 || o.attr.SelectedPair != tunnel.UnknownSelectedPair() {
				t.Errorf("%s: %+v of a round without a pair", role, o.attr)
			}
			if o.took > 2*time.Second {
				t.Errorf("%s: a round of 600 ms took %v", role, o.took)
			}
		}
		// What the round left is the lease's, which here has no use for it.
		_, _ = c.r.Close(), h.r.Close()
		waitFor(t, "the sockets of a failed round", func() bool { return router.open() == 0 })
	}
}

// What ends a round for another reason than reachability never reads as one:
// a lease must not go on over the relay after it.
func TestSignalsAndDeadlinesAreNoReachabilityFailure(t *testing.T) {
	lost := envelope.New(envelope.CodeBrokerUnreachable, "signaling lost")
	expired := envelope.New(envelope.CodeLeaseExpired, "lease expired")
	for name, tc := range map[string]struct {
		edit func(role string, p *lend.RoundParams, cancel func())
		want func(error) bool
	}{
		"first wave cannot be sent": {
			func(role string, p *lend.RoundParams, _ func()) {
				if role == "caller" {
					p.Send = func(context.Context, lend.PathCandidates) error { return lost }
				}
			},
			func(err error) bool { return errors.Is(err, lost) },
		},
		"second wave cannot be sent": {
			func(role string, p *lend.RoundParams, _ func()) {
				p.STUNURI, p.STUNGatherTimeout = "stun:198.51.100.99:3478", 200*time.Millisecond // nobody answers
				if send := p.Send; role == "caller" {
					p.Send = func(ctx context.Context, w lend.PathCandidates) error {
						if w.Complete {
							return lost
						}
						return send(ctx, w)
					}
				}
			},
			func(err error) bool { return errors.Is(err, lost) },
		},
		"the peer's waves end before the first": {
			func(role string, p *lend.RoundParams, _ func()) {
				if role == "caller" {
					gone := make(chan lend.PathCandidates)
					close(gone)
					p.Remote = gone
				}
			},
			func(err error) bool { return envelope.As(err).Code == envelope.CodeBrokerUnreachable },
		},
		"the peer changes its credentials": {
			func(role string, p *lend.RoundParams, _ func()) {
				if role == "caller" {
					other := make(chan lend.PathCandidates, 2)
					w := lend.PathCandidates{Attempt: 1, Ufrag: "testufrag1234", Pwd: "testpassword1234567890abcd", Candidates: []string{"f1 1 udp 2122260223 10.30.0.2 45001 typ host"}}
					other <- w
					w.Pwd, w.Complete = "anotherpassword1234567890", true
					other <- w
					p.Remote = other
				}
			},
			func(err error) bool { return envelope.As(err).Code == envelope.CodeApprovalBindingFailed },
		},
		"the lease expires": {
			func(role string, p *lend.RoundParams, _ func()) {
				begin := time.Now()
				p.Timeout = 400 * time.Millisecond
				p.CheckDeadline = func() error {
					if time.Since(begin) > 200*time.Millisecond {
						return expired
					}
					return nil
				}
			},
			func(err error) bool { return errors.Is(err, expired) },
		},
		"the lease ends": {
			func(role string, _ *lend.RoundParams, cancel func()) {
				if role == "caller" {
					time.AfterFunc(200*time.Millisecond, cancel)
				}
			},
			func(err error) bool { return errors.Is(err, context.Canceled) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			router := newSimRouter(0)
			defer router.Close()
			router.dropAll.Store(true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c, h := runRound(t, ctx, granted(t, lend.TransportAuto, true), providerOn(router.host("10.30.0.1/24")), providerOn(router.host("10.30.0.2/24")),
				func(role string, p *lend.RoundParams) {
					p.Timeout = 1500 * time.Millisecond
					tc.edit(role, p, cancel)
				})
			if c.err == nil || c.fallback() != "" || !tc.want(c.err) {
				t.Fatalf("the round ended with %v", c.err)
			}
			if c.took > time.Second {
				t.Fatalf("the round ended after %v", c.took)
			}
			if c.r != nil && !errors.Is(c.err, context.Canceled) {
				t.Fatal("a round that must not go on left a route")
			}
			if c.r != nil {
				_ = c.r.Close()
			}
			if h.r != nil {
				_ = h.r.Close()
			}
			waitFor(t, "the sockets of an ended round", func() bool { return router.open() == 0 })
		})
	}
}

// A round on an expired lease opens nothing.
func TestNoRoundOnAnExpiredLease(t *testing.T) {
	base := &loopbackTestNet{}
	c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), loopbackProvider(base), loopbackProvider(base), func(_ string, p *lend.RoundParams) {
		p.CheckDeadline = func() error { return envelope.New(envelope.CodeLeaseExpired, "lease expired") }
	})
	if envelope.As(c.err).Code != envelope.CodeLeaseExpired || envelope.As(h.err).Code != envelope.CodeLeaseExpired || base.socketsOpened.Load() != 0 {
		t.Fatalf("caller %v, host %v, %d sockets", c.err, h.err, base.socketsOpened.Load())
	}
}

// 2. FilteredNet & remote candidate validation policy tests.
func TestFilteredNetAndCandidatePolicy(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()

	base := newSimEndpointNet(
		router,
		makeSimIface(1, "lo0", net.FlagUp|net.FlagLoopback, "127.0.0.1/8"),
		makeSimIface(2, "utun7", net.FlagUp|net.FlagPointToPoint, "198.18.0.1/15", "10.99.0.1/24"),
		makeSimIface(3, "en0", net.FlagUp|net.FlagBroadcast, "192.168.1.42/24", "169.254.10.20/16", "fe80::1/64"),
		makeSimIface(4, "utun3", net.FlagUp|net.FlagPointToPoint, "100.64.2.5/32"),
		makeSimIface(5, "en1", 0, "10.0.0.5/24"), // down interface
	)
	fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
		BaseNet:       base,
		AllowLoopback: false,
		STUNHost:      "stun.cloudflare.com",
		STUNPort:      3478,
	})

	ifaces, err := fn.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	var gotIPs []string
	for _, ifc := range ifaces {
		if ifc.Name == "utun7" || ifc.Name == "lo0" || ifc.Name == "en1" {
			t.Fatalf("excluded interface %q leaked through FilteredNet", ifc.Name)
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			gotIPs = append(gotIPs, a.(*net.IPNet).IP.String())
		}
	}
	sort.Strings(gotIPs)
	wantIPs := []string{"100.64.2.5", "192.168.1.42"}
	if fmt.Sprint(gotIPs) != fmt.Sprint(wantIPs) {
		t.Fatalf("FilteredNet IPs = %v, want %v", gotIPs, wantIPs)
	}

	// On-link check: en0 192.168.1.42/24 contains 192.168.1.99, NOT 192.168.2.1; utun3 /32 is never on-link.
	if !fn.IsOnLink("192.168.1.42", "192.168.1.99") {
		t.Fatal("expected 192.168.1.99 to be on-link with 192.168.1.42/24")
	}
	if fn.IsOnLink("192.168.1.42", "192.168.2.1") {
		t.Fatal("192.168.2.1 must not be on-link with 192.168.1.42/24")
	}
	if fn.IsOnLink("100.64.2.5", "100.64.2.6") {
		t.Fatal("utun /32 peer must not be classified as on-link")
	}

	// ListenUDP refuses wildcard, non-zero port, non-enumerated IP.
	if _, err := fn.ListenUDP("udp4", nil); err == nil {
		t.Fatal("ListenUDP(nil) succeeded")
	}
	if _, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0}); err == nil {
		t.Fatal("ListenUDP(0.0.0.0:0) succeeded")
	}
	if _, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 42), Port: 5353}); err == nil {
		t.Fatal("ListenUDP(non-zero port) succeeded")
	}
	if _, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 0}); err == nil {
		t.Fatal("ListenUDP(non-enumerated IP) succeeded")
	}
	// ListenUDP accepts enumerated IP + port 0.
	c, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 42), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP(enumerated IP:0) failed: %v", err)
	}
	_ = c.Close()

	// Forbidden operations.
	if _, err := fn.ListenTCP("tcp4", nil); err == nil {
		t.Fatal("ListenTCP succeeded")
	}
	if _, err := fn.ListenPacket("udp4", "192.168.1.42:0"); err == nil {
		t.Fatal("ListenPacket succeeded")
	}
	if _, err := fn.Dial("tcp", "1.1.1.1:443"); err == nil {
		t.Fatal("Dial succeeded")
	}
	if _, err := fn.ResolveUDPAddr("udp4", "evil.example.com:3478"); err == nil {
		t.Fatal("ResolveUDPAddr for non-STUN host succeeded")
	}
	if _, err := fn.ResolveUDPAddr("udp4", "stun.cloudflare.com:9999"); err == nil {
		t.Fatal("ResolveUDPAddr for wrong STUN port succeeded")
	}

	// Remote candidate validator: rejects bad IPs/ports/types/mDNS; accepts RFC1918 + 100.64/10.
	badCands := []string{
		"foundation 1 udp 2122260223 127.0.0.1 45000 typ host",
		"foundation 1 udp 2122260223 169.254.169.254 45000 typ host",
		"foundation 1 udp 2122260223 198.18.0.5 45000 typ host",
		"foundation 1 udp 2122260223 100.100.100.200 45000 typ host",
		"foundation 1 udp 2122260223 224.0.0.251 45000 typ host",
		"foundation 1 udp 2122260223 0.0.0.0 45000 typ host",
		"foundation 1 udp 2122260223 ::ffff:127.0.0.1 45000 typ host",
		"foundation 1 udp 2122260223 ::ffff:169.254.169.254 45000 typ host",
		"foundation 1 udp 2122260223 ::ffff:198.18.1.1 45000 typ host",
		"foundation 1 udp 2122260223 2001:db8::1 45000 typ host",
		"foundation 1 udp 2122260223 host.local 45000 typ host",
		"foundation 1 udp 2122260223 192.168.1.5 5353 typ host",
		"foundation 1 udp 2122260223 192.168.1.5 1900 typ host",
		"foundation 1 udp 2122260223 192.168.1.5 500 typ host",
		"foundation 2 udp 2122260223 192.168.1.5 45000 typ host",
		"foundation 1 udp 2122260223 192.168.1.5 45000 typ relay raddr 0.0.0.0 rport 0",
		"foundation 1 tcp 2122260223 192.168.1.5 45000 typ host tcptype passive",
	}
	for _, raw := range badCands {
		if _, _, err := p2p.ValidateRemoteCandidate(raw, false); err == nil {
			t.Errorf("ValidateRemoteCandidate unexpectedly accepted %q", raw)
		}
	}
	goodCands := []string{
		"foundation 1 udp 2122260223 192.168.1.5 45000 typ host",
		"foundation 1 udp 2122260223 10.20.30.40 50001 typ host",
		"foundation 1 udp 2122260223 100.64.5.9 51234 typ host",
		"foundation 1 udp 1694498815 198.51.100.20 55555 typ srflx raddr 0.0.0.0 rport 0",
	}
	for _, raw := range goodCands {
		if _, _, err := p2p.ValidateRemoteCandidate(raw, false); err != nil {
			t.Errorf("ValidateRemoteCandidate rejected valid %q: %v", raw, err)
		}
	}
}

// 11. Audit hardening regressions (G3-A3, G3-A4, G3-A6).
func TestAuditHardeningRegressions(t *testing.T) {
	t.Run("local_interface_cap_bounds_pairs_to_64", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()
		var simIfaces []*transport.Interface
		for i := 1; i <= 12; i++ {
			simIfaces = append(simIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.70.%d.1/24", i)))
		}
		base := newSimEndpointNet(router, simIfaces...)

		fnNoSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: base})
		cntNoSTUN, err := fnNoSTUN.EligibleLocalIPCount()
		if err != nil {
			t.Fatal(err)
		}
		if cntNoSTUN != lend.MaxCandidatesPerSide {
			t.Fatalf("EligibleLocalIPCount(no STUN) = %d, want %d", cntNoSTUN, lend.MaxCandidatesPerSide)
		}

		fnWithSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: base, STUNHost: "stun.example.test", STUNPort: 3478})
		cntWithSTUN, err := fnWithSTUN.EligibleLocalIPCount()
		if err != nil {
			t.Fatal(err)
		}
		// D1.5 reserves up to 2 slots for distinct-egress IPv4 srflx candidates.
		if cntWithSTUN != lend.MaxCandidatesPerSide-2 {
			t.Fatalf("EligibleLocalIPCount(with STUN) = %d, want %d", cntWithSTUN, lend.MaxCandidatesPerSide-2)
		}
	})

	t.Run("pinned_udp_socket_rejects_unpinned_write_and_drops_unpinned_read", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()
		netA := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.71.0.1/24"))
		netB := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.71.0.2/24"))
		netC := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.71.0.3/24"))

		fnA := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: netA})
		cA, err := fnA.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 71, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cA.Close()
		cB, err := netB.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 71, 0, 2), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cB.Close()
		cC, err := netC.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 71, 0, 3), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cC.Close()

		if _, ok := fnA.PinSelectedPair(cA.LocalAddr().(*net.UDPAddr), cB.LocalAddr().(*net.UDPAddr)); !ok {
			t.Fatal("PinSelectedPair returned false")
		}
		// Write to unpinned peer C MUST fail synchronously.
		if _, err := cA.WriteTo([]byte("rogue"), cC.LocalAddr()); err == nil {
			t.Fatal("WriteTo unpinned peer C succeeded, want error")
		}
		// Packet from unpinned peer C MUST be ignored; packet from pinned peer B arrives.
		_, _ = cC.WriteTo([]byte("from-rogue"), cA.LocalAddr())
		_, _ = cB.WriteTo([]byte("from-pinned"), cA.LocalAddr())
		buf := make([]byte, 64)
		_ = cA.SetReadDeadline(time.Now().Add(time.Second))
		n, src, err := cA.ReadFrom(buf)
		if err != nil {
			t.Fatalf("ReadFrom pinned peer: %v", err)
		}
		if string(buf[:n]) != "from-pinned" || src.String() != cB.LocalAddr().String() {
			t.Fatalf("ReadFrom got (%q, %s), want (from-pinned, %s)", buf[:n], src, cB.LocalAddr())
		}
	})

	t.Run("srflx_masked_related_addr_still_resolves_and_pins_real_udp_socket", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()
		// Multi-homed local endpoint with 2 interfaces so single-socket fallback cannot mask bugs.
		netA := newSimEndpointNet(router,
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.72.0.1/24"),
			makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "10.72.1.1/24"),
		)
		netB := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.72.2.2/24"))
		netC := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.72.2.3/24"))

		fnA := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: netA})
		cA0, err := fnA.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 72, 0, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cA0.Close()
		cA1, err := fnA.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 72, 1, 1), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cA1.Close()
		cB, err := netB.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 72, 2, 2), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cB.Close()
		cC, err := netC.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 72, 2, 3), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		defer cC.Close()

		// Simulate ICE connectivity checks from BOTH local sockets to cB (the
		// exact multi-homed race that broke the old sawPeer heuristic, D1.2).
		if _, err := cA0.WriteTo([]byte("ice-check-0"), cB.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		if _, err := cA1.WriteTo([]byte("ice-check-1"), cB.LocalAddr()); err != nil {
			t.Fatal(err)
		}
		// Passing an unbound/masked public srflx address MUST fail closed instead
		// of guessing the first socket that saw the peer (D1.2).
		srflxPublicLocal := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 5), Port: 55555}
		if inner, ok := fnA.PinSelectedPair(srflxPublicLocal, cB.LocalAddr().(*net.UDPAddr)); ok || inner != nil {
			t.Fatalf("PinSelectedPair(unbound public srflx) = (%v, %v), want (<nil>, false)", inner, ok)
		}
		// Passing the revealed related address of cA1 resolves and pins cA1
		// deterministically even though cA0 also exchanged traffic with cB.
		inner, ok := fnA.PinSelectedPair(cA1.LocalAddr().(*net.UDPAddr), cB.LocalAddr().(*net.UDPAddr))
		if !ok || inner == nil {
			t.Fatalf("PinSelectedPair(revealed related addr) = (%v, %v), want real inner socket", inner, ok)
		}
		if inner.LocalAddr().String() != cA1.LocalAddr().String() {
			t.Fatalf("resolved socket = %s, want %s (exact related-address socket)", inner.LocalAddr(), cA1.LocalAddr())
		}
		// Verify cA1 is now synchronously pinned to cB (rejects writes to cC).
		if _, err := cA1.WriteTo([]byte("rogue"), cC.LocalAddr()); err == nil {
			t.Fatal("cA1 allowed write to unpinned peer after related-address PinSelectedPair")
		}
	})

	// Each side names the path from its own interfaces: here the Caller sees
	// the Host on its own link, the Host sees a routed peer.
	t.Run("each_side_names_its_own_path", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()
		c, h := mustRound(t, granted(t, lend.TransportDirect, false), providerOn(router.host("10.80.1.1/16")),
			providerOn(newSimEndpointNet(router, makeSimIface(1, "utun2", net.FlagUp|net.FlagPointToPoint, "10.80.2.2/32"))), "", nil)
		if c.r.Path() != tunnel.PathDirectLAN || h.r.Path() != tunnel.PathDirectP2P {
			t.Fatalf("caller %q, host %q", c.r.Path(), h.r.Path())
		}
	})
}
