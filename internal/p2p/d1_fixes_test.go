package p2p_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

type srflxOnlyToHostNet struct {
	transport.Net
	stunAddr string
	hostIP   string
}

func (s *srflxOnlyToHostNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := s.Net.ListenUDP(network, locAddr)
	if err != nil {
		return nil, err
	}
	return &srflxOnlyUDPConn{
		UDPConn:  c,
		stunAddr: s.stunAddr,
		hostIP:   s.hostIP,
	}, nil
}

type srflxOnlyUDPConn struct {
	transport.UDPConn
	stunAddr string
	hostIP   string
	usedSTUN atomic.Bool
}

func (c *srflxOnlyUDPConn) allowDest(addr net.Addr) bool {
	u, ok := addr.(*net.UDPAddr)
	if !ok || u == nil || u.IP == nil {
		return true
	}
	if u.String() == c.stunAddr {
		c.usedSTUN.Store(true)
		return true
	}
	if u.IP.String() == c.hostIP {
		return c.usedSTUN.Load()
	}
	return true
}

func (c *srflxOnlyUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if !c.allowDest(addr) {
		return len(p), nil
	}
	return c.UDPConn.WriteTo(p, addr)
}

func (c *srflxOnlyUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if !c.allowDest(addr) {
		return len(b), nil
	}
	return c.UDPConn.WriteToUDP(b, addr)
}

func (c *srflxOnlyUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if !c.allowDest(addr) {
		return len(b), len(oob), nil
	}
	return c.UDPConn.WriteMsgUDP(b, oob, addr)
}

// 5. D1.6 (F7): FilteredNet skips 198.18.0.0/15 and all other denied ranges in
// STUN DNS answers, uses the next allowed answer, and fails closed when only
// denied answers exist.
func TestFilteredNetSTUNDNSFiltering(t *testing.T) {
	t.Run("skips_198_18_and_denied_ranges_uses_next_allowed", func(t *testing.T) {
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			STUNHost: "stun.example.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, host string) ([]net.IP, error) {
				if host != "stun.example.test" {
					return nil, errors.New("unexpected host")
				}
				return []net.IP{
					net.IPv4(198, 18, 0, 42),
					net.IPv4(198, 19, 255, 1),
					net.IPv4(169, 254, 169, 254),
					net.IPv4(127, 0, 0, 1),
					net.IPv4(100, 100, 100, 200),
					net.IPv4(224, 0, 0, 251),
					net.IPv4(0, 0, 0, 0),
					net.IPv4(198, 51, 100, 77),
					net.IPv4(203, 0, 113, 88),
				}, nil
			},
		})

		u, err := fn.ResolveUDPAddr("udp4", "stun.example.test:3478")
		if err != nil {
			t.Fatalf("ResolveUDPAddr failed: %v", err)
		}
		if u.IP.String() != "198.51.100.77" || u.Port != 3478 {
			t.Fatalf("ResolveUDPAddr = %s, want 198.51.100.77:3478", u)
		}

		ipAddr, err := fn.ResolveIPAddr("ip4", "stun.example.test")
		if err != nil {
			t.Fatalf("ResolveIPAddr failed: %v", err)
		}
		if ipAddr.IP.String() != "198.51.100.77" {
			t.Fatalf("ResolveIPAddr = %s, want 198.51.100.77", ipAddr)
		}
	})

	t.Run("only_denied_answers_fail_closed", func(t *testing.T) {
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			STUNHost: "stun.fakeip.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				return []net.IP{
					net.IPv4(198, 18, 0, 1),
					net.IPv4(198, 19, 10, 20),
					net.IPv4(169, 254, 169, 254),
					net.IPv4(127, 0, 0, 1),
					net.IPv4(100, 100, 100, 200),
				}, nil
			},
		})

		if u, err := fn.ResolveUDPAddr("udp4", "stun.fakeip.test:3478"); err == nil {
			t.Fatalf("ResolveUDPAddr succeeded with only denied answers: %v", u)
		}
		if a, err := fn.ResolveIPAddr("ip4", "stun.fakeip.test"); err == nil {
			t.Fatalf("ResolveIPAddr succeeded with only denied answers: %v", a)
		}
		if fn.STUNDNSRefused() < 2 {
			t.Fatalf("STUNDNSRefused = %d, want >= 2", fn.STUNDNSRefused())
		}
		// Literal denied STUN IP is also refused.
		if u, err := fn.ResolveUDPAddr("udp4", "198.18.0.5:3478"); err == nil {
			t.Fatalf("ResolveUDPAddr allowed literal fake-IP: %v", u)
		}
	})

	t.Run("end_to_end_stun_gather_skips_198_18_and_uses_next_allowed_server", func(t *testing.T) {
		callerNet, _, stunNet, _ := buildVNetRoutedOverlay(t, 2*time.Millisecond, nil)
		stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 3478})
		if err != nil {
			t.Fatal(err)
		}
		reqs := startFakeSTUNServer(t, stunConn, 0, nil)

		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  callerNet,
			STUNHost: "stun.mixed.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				return []net.IP{
					net.IPv4(198, 18, 0, 9),
					net.IPv4(198, 51, 100, 30),
				}, nil
			},
		})
		defer fn.CloseAll()

		stunURI, err := stun.ParseURI("stun:stun.mixed.test:3478")
		if err != nil {
			t.Fatal(err)
		}
		agent, err := ice.NewAgentWithOptions(
			ice.WithUrls([]*stun.URI{stunURI}),
			ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRevealRelatedAddresses(),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()

		gotSrflx := make(chan ice.Candidate, 2)
		done := make(chan struct{})
		_ = agent.OnCandidate(func(c ice.Candidate) {
			if c == nil {
				close(done)
				return
			}
			if c.Type() == ice.CandidateTypeServerReflexive {
				gotSrflx <- c
			}
		})
		if err := agent.GatherCandidates(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("STUN gather timed out")
		}
		select {
		case c := <-gotSrflx:
			if c.Address() != "198.51.100.10" {
				t.Fatalf("srflx mapped IP = %s, want 198.51.100.10", c.Address())
			}
		default:
			t.Fatal("expected srflx candidate from next allowed STUN DNS answer")
		}
		if reqs.Load() == 0 {
			t.Fatal("fake STUN server received 0 requests")
		}
	})
}

// 6. D1.5: Stable per-interface × address-family slot allocation across
// shuffled OS interface orders, no blanket utun/bridge disable, and strict <=8
// internal ICE local candidates (<=6 host + <=2 distinct-egress srflx) and <=64 pairs.
func TestStableCandidateSlotAllocationAndInternalBound(t *testing.T) {
	t.Run("deterministic_per_interface_fairness_and_no_blanket_utun_bridge_ban", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		// Interface set with multi-alias en0, routed utun2, fake-IP utun7, and bridge100.
		ifacesA := []*transport.Interface{
			makeSimIface(4, "bridge100", net.FlagUp|net.FlagBroadcast, "192.168.64.1/24"),
			makeSimIface(3, "utun7", net.FlagUp|net.FlagPointToPoint, "198.18.0.1/15", "10.99.0.1/24"),
			makeSimIface(2, "utun2", net.FlagUp|net.FlagPointToPoint, "100.64.20.1/32"),
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "192.168.1.30/24", "192.168.1.10/24", "192.168.1.20/24", "192.168.1.40/24", "192.168.1.50/24"),
			makeSimIface(5, "en1", net.FlagUp|net.FlagBroadcast, "10.0.1.5/24"),
		}
		// Reverse order to prove OS enumeration order never changes allocation.
		ifacesB := make([]*transport.Interface, len(ifacesA))
		for i := range ifacesA {
			ifacesB[len(ifacesA)-1-i] = ifacesA[i]
		}

		collectIPs := func(ifaces []*transport.Interface) ([]string, []string) {
			fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
				BaseNet:  newSimEndpointNet(router, ifaces...),
				STUNHost: "stun.example.test",
				STUNPort: 3478,
			})
			got, err := fn.Interfaces()
			if err != nil {
				t.Fatal(err)
			}
			var names, ips []string
			for _, ifc := range got {
				names = append(names, ifc.Name)
				addrs, _ := ifc.Addrs()
				for _, a := range addrs {
					ips = append(ips, a.(*net.IPNet).IP.String())
				}
			}
			return names, ips
		}

		namesA, ipsA := collectIPs(ifacesA)
		namesB, ipsB := collectIPs(ifacesB)
		if fmt.Sprint(namesA) != fmt.Sprint(namesB) || fmt.Sprint(ipsA) != fmt.Sprint(ipsB) {
			t.Fatalf("allocation not order-independent:\nA: %v %v\nB: %v %v", namesA, ipsA, namesB, ipsB)
		}
		if len(ipsA) != 6 {
			t.Fatalf("with STUN enabled expected 6 IPv4 host slots (reserving 2 srflx), got %d: %v", len(ipsA), ipsA)
		}
		// Must include en0, en1, utun2, and bridge100 (pass-1 per-interface fairness,
		// no blanket utun/bridge disable) while excluding fake-IP utun7!
		wantNames := []string{"en0", "en1", "utun2", "bridge100"}
		if fmt.Sprint(namesA) != fmt.Sprint(wantNames) {
			t.Fatalf("selected interfaces = %v, want %v", namesA, wantNames)
		}
	})

	t.Run("internal_ice_local_candidates_bounded_to_8_with_distinct_egress_srflx", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		// 10 local interfaces + fake STUN server that maps:
		//   en1, en2 -> egress 203.0.113.1 (duplicate egress!)
		//   en3, en4 -> egress 203.0.113.2 (distinct egress #2!)
		//   en5, en6 -> egress 203.0.113.3 (3rd distinct egress -> over <=2 cap!)
		//   en7..en10 -> excluded by 6-host cap.
		var simIfaces []*transport.Interface
		for i := 1; i <= 10; i++ {
			simIfaces = append(simIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.95.%d.1/24", i)))
		}
		stunIface := makeSimIface(99, "en99", net.FlagUp|net.FlagBroadcast, "198.51.100.55/24")
		stunBase := newSimEndpointNet(router, stunIface)
		stunSock, err := stunBase.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 55), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		stunPort := stunSock.LocalAddr().(*net.UDPAddr).Port
		startFakeSTUNServer(t, stunSock, 0, func(from *net.UDPAddr) (net.IP, int) {
			ip4 := from.IP.To4()
			if ip4 != nil {
				switch ip4[2] {
				case 1, 2:
					return net.IPv4(203, 0, 113, 1), from.Port
				case 3, 4:
					return net.IPv4(203, 0, 113, 2), from.Port
				default:
					return net.IPv4(203, 0, 113, 3), from.Port
				}
			}
			return from.IP, from.Port
		})

		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  newSimEndpointNet(router, simIfaces...),
			STUNHost: "198.51.100.55",
			STUNPort: stunPort,
		})
		defer fn.CloseAll()

		stunURI, err := stun.ParseURI(fmt.Sprintf("stun:198.51.100.55:%d", stunPort))
		if err != nil {
			t.Fatal(err)
		}
		agent, err := ice.NewAgentWithOptions(
			ice.WithUrls([]*stun.URI{stunURI}),
			ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRevealRelatedAddresses(),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()

		done := make(chan struct{})
		_ = agent.OnCandidate(func(c ice.Candidate) {
			if c == nil {
				close(done)
			}
		})
		if err := agent.GatherCandidates(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("gather timed out")
		}

		locals, err := agent.GetLocalCandidates()
		if err != nil {
			t.Fatal(err)
		}
		hostCount := 0
		srflxCount := 0
		egressSet := map[string]bool{}
		for _, c := range locals {
			switch c.Type() {
			case ice.CandidateTypeHost:
				hostCount++
			case ice.CandidateTypeServerReflexive:
				srflxCount++
				egressSet[c.Address()] = true
			}
		}
		t.Logf("internal ICE local candidates: total=%d host=%d srflx=%d distinctEgress=%d", len(locals), hostCount, srflxCount, len(egressSet))
		if len(locals) > lend.MaxCandidatesPerSide {
			t.Fatalf("internal ICE local candidates = %d, exceeds cap %d", len(locals), lend.MaxCandidatesPerSide)
		}
		if hostCount != 6 {
			t.Fatalf("hostCount = %d, want 6", hostCount)
		}
		if srflxCount != 2 || len(egressSet) != 2 {
			t.Fatalf("srflxCount=%d distinctEgress=%d, want 2 distinct-egress srflx candidates", srflxCount, len(egressSet))
		}
	})
}

// A second of lost packets at the start is survived at the production check
// interval, and is not at 50 ms: the checks of a pair are used up by then.
func TestPacedICEChecksSurviveASecondOfLoss(t *testing.T) {
	for _, tc := range []struct {
		interval time.Duration
		found    bool
	}{{50 * time.Millisecond, false}, {0, true}} {
		t.Run(tc.interval.String(), func(t *testing.T) {
			var until, dropped atomic.Int64
			callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(vnet.Chunk) bool {
				if time.Now().UnixNano() < until.Load() {
					dropped.Add(1)
					return false
				}
				return true
			})
			caller, host := providerOn(callerNet), providerOn(hostNet)
			caller.ICECheckIntervalOverride, host.ICECheckIntervalOverride = tc.interval, tc.interval
			g := granted(t, lend.TransportAuto, false)
			until.Store(time.Now().Add(time.Second).UnixNano())
			if tc.found {
				c, h := mustRound(t, g, caller, host, tunnel.PathDirectP2P, nil)
				exchange(t, c.r, h.r)
			} else if c, h := runRound(t, t.Context(), g, caller, host, nil); c.fallback() != tunnel.FallbackICETimeout || h.fallback() != tunnel.FallbackICETimeout {
				t.Fatalf("caller %v, host %v, want ice_timeout", c.err, h.err)
			}
			if dropped.Load() == 0 {
				t.Fatal("no packet was lost")
			}
		})
	}
}

func TestPacedICEChecksDoNotSlowALAN(t *testing.T) {
	median := func(interval time.Duration) time.Duration {
		var took []time.Duration
		for range 3 {
			router := newSimRouter(2 * time.Millisecond)
			defer router.Close()
			caller, host := providerOn(router.host("10.90.0.1/24")), providerOn(router.host("10.90.0.2/24"))
			caller.ICECheckIntervalOverride, host.ICECheckIntervalOverride = interval, interval
			c, h := mustRound(t, granted(t, lend.TransportDirect, false), caller, host, tunnel.PathDirectLAN, nil)
			took = append(took, max(c.took, h.took))
		}
		slices.Sort(took)
		return took[1]
	}
	fast, paced := median(50*time.Millisecond), median(0)
	t.Logf("median of a LAN round: %v at 50 ms, %v at the production interval", fast, paced)
	if paced > 500*time.Millisecond || paced > 2*fast+50*time.Millisecond {
		t.Fatalf("a LAN round takes %v, %v at 50 ms", paced, fast)
	}
}

// Behind two NATs only the second waves can pair, and they come late.
func TestALateSecondWaveFindsARoute(t *testing.T) {
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "198.51.100.0/24", MinDelay: 5 * time.Millisecond, LoggerFactory: testNoopLoggerFactory{}})
	if err != nil {
		t.Fatal(err)
	}
	behindNAT := func(cidr, private, public string) *vnet.Net {
		nat, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: cidr, StaticIPs: []string{public}, LoggerFactory: testNoopLoggerFactory{},
			NATType: &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent}})
		if err != nil {
			t.Fatal(err)
		}
		n, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{private}})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(wan.AddRouter(nat), nat.AddNet(n)); err != nil {
			t.Fatal(err)
		}
		return n
	}
	callerNet := behindNAT("10.10.0.0/24", "10.10.0.2", "198.51.100.11")
	hostNet := behindNAT("10.20.0.0/24", "10.20.0.2", "198.51.100.12")
	stunNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(wan.AddNet(stunNet), wan.Start()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })
	stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 3478})
	if err != nil {
		t.Fatal(err)
	}
	startFakeSTUNServer(t, stunConn, 550*time.Millisecond, nil)
	c, h := mustRound(t, granted(t, lend.TransportDirect, true), providerOn(wrapEphemeralVNet(callerNet)), providerOn(wrapEphemeralVNet(hostNet)), tunnel.PathDirectP2P,
		func(_ string, p *lend.RoundParams) {
			p.STUNURI, p.STUNGatherTimeout = "stun:198.51.100.30:3478", 1200*time.Millisecond
		})
	exchange(t, c.r, h.r)
}

// 8 candidates a side make 64 pairs. When every check is lost, each pair
// spends its 8 checks and then nothing is sent until the round is over.
func TestChecksOf64PairsAreBounded(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	router.dropAll.Store(true)
	var agents [2]atomic.Pointer[ice.Agent]
	side := func(i int) *p2p.Provider {
		var ifaces []*transport.Interface
		for n := 1; n <= 8; n++ {
			ifaces = append(ifaces, makeSimIface(n, fmt.Sprintf("en%d", n), upBroadcast, fmt.Sprintf("10.9%d.%d.1/24", i+1, n)))
		}
		pr := providerOn(newSimEndpointNet(router, ifaces...))
		pr.OnICEAgentCreated = func(_ string, a *ice.Agent) { agents[i].Store(a) }
		return pr
	}
	g, caller, host := granted(t, lend.TransportDirect, false), side(0), side(1)
	var pairs [2]int
	var early, late int64
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		time.Sleep(1200 * time.Millisecond) // the round is under way
		for i := range agents {
			local, _ := agents[i].Load().GetLocalCandidates()
			remote, _ := agents[i].Load().GetRemoteCandidates()
			pairs[i] = len(local) * len(remote)
		}
		time.Sleep(time.Second) // 8 checks of 200 ms are over
		early = router.packetsTX.Load()
		time.Sleep(900 * time.Millisecond)
		late = router.packetsTX.Load()
	}()
	c, h := runRound(t, t.Context(), g, caller, host, func(role string, p *lend.RoundParams) {
		if p.Timeout = 3200 * time.Millisecond; role == "host" {
			p.Timeout = 3500 * time.Millisecond
		}
	})
	<-sampled
	if c.fallback() != tunnel.FallbackICETimeout || h.fallback() != tunnel.FallbackICETimeout {
		t.Fatalf("caller %v, host %v, want ice_timeout", c.err, h.err)
	}
	if pairs != [2]int{64, 64} {
		t.Fatalf("pairs %v, want 64 on each side", pairs)
	}
	// 64 pairs, 8 checks, 2 sides are 1024; a few more may race at the start.
	if total := router.packetsTX.Load(); total < 512 || total > 1152 || late != early {
		t.Fatalf("%d packets, %d of them in the last 900 ms", total, late-early)
	}
}

// The peer's address is learned from its check before its second wave names
// it. The pair stays the same one, and the route with it.
func TestAPeerNamedLaterKeepsThePin(t *testing.T) {
	callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 15*time.Millisecond, nil)
	startVNetSTUNResponder(t, stunNet, "198.51.100.30", 3478)
	// Only the caller's socket that asked STUN reaches the host, so the host
	// learns exactly the address the second wave names.
	caller := providerOn(&srflxOnlyToHostNet{Net: callerNet, stunAddr: "198.51.100.30:3478", hostIP: "198.51.100.20"})
	host := providerOn(hostNet)
	selected, upgraded := make(chan ice.Candidate, 1), make(chan ice.Candidate, 4)
	host.OnPairSelected = func(_ string, _ *ice.Agent, pair *ice.CandidatePair) { selected <- pair.Remote }
	var aborts atomic.Int64
	observe := func(role string, _, remote ice.Candidate, aborted bool) {
		if aborted {
			aborts.Add(1)
		}
		if role == "host" && remote.Type() == ice.CandidateTypeServerReflexive {
			select {
			case upgraded <- remote:
			default:
			}
		}
	}
	caller.OnSelectedPairChangeObserved, host.OnSelectedPairChangeObserved = observe, observe
	var first ice.Candidate
	var named lend.PathCandidates
	pinned := make(chan struct{})
	inner := host.OnPairSelected
	host.OnPairSelected = func(role string, a *ice.Agent, pair *ice.CandidatePair) {
		inner(role, a, pair)
		first = <-selected
		close(pinned)
		select { // the round goes on once the second wave changed the pair
		case remote := <-upgraded:
			upgraded <- remote
		case <-time.After(2 * time.Second):
		}
	}
	c, h := mustRound(t, granted(t, lend.TransportDirect, true), caller, host, tunnel.PathDirectP2P, edits(withSTUN("stun:198.51.100.30:3478"), func(role string, p *lend.RoundParams) {
		if role == "host" {
			p.Remote = beforeWave2(t, p.Remote, func(w lend.PathCandidates) {
				named = w
				select {
				case <-pinned:
				case <-time.After(3 * time.Second):
				}
			})
		}
	}))
	if first.Type() != ice.CandidateTypePeerReflexive {
		t.Fatalf("the host first selected a %s candidate", first.Type())
	}
	select {
	case now := <-upgraded:
		if now.Address() != first.Address() || now.Port() != first.Port() {
			t.Fatalf("the pair moved from port %d to %d", first.Port(), now.Port())
		}
	default:
		t.Fatal("the second wave did not name the peer of the pair")
	}
	if aborts.Load() != 0 {
		t.Fatalf("%d aborts", aborts.Load())
	}
	if len(named.Candidates) == 0 {
		t.Fatal("no second wave")
	}
	for _, line := range named.Candidates {
		if strings.Contains(line, "10.10.0.2") || !strings.Contains(line, "raddr 0.0.0.0 rport 9") {
			t.Fatalf("the second wave shows the private address: %q", line)
		}
	}
	exchange(t, c.r, h.r)
}

// An authenticated peer that nominates another pair does not move a route:
// the route ends.
func TestAnotherSelectedPairEndsTheRoute(t *testing.T) {
	router := newSimRouter(10 * time.Millisecond)
	defer router.Close()
	blocked := "10.81.1.2"
	router.dropFromIP.Store(&blocked) // so the pair is on en1
	side := func(last int) *simEndpointNet {
		return newSimEndpointNet(router, makeSimIface(1, "en0", upBroadcast, fmt.Sprintf("10.81.1.%d/24", last)), makeSimIface(2, "en1", upBroadcast, fmt.Sprintf("10.81.2.%d/24", last)))
	}
	caller, host := providerOn(side(1)), providerOn(side(2))
	var callerAgent, hostAgent atomic.Pointer[ice.Agent]
	caller.OnICEAgentCreated = func(_ string, a *ice.Agent) { callerAgent.Store(a) }
	host.OnICEAgentCreated = func(_ string, a *ice.Agent) { hostAgent.Store(a) }
	var aborted atomic.Bool
	host.OnSelectedPairChangeObserved = func(_ string, _, _ ice.Candidate, abort bool) {
		if abort {
			aborted.Store(true)
		}
	}
	c, h := mustRound(t, granted(t, lend.TransportDirect, false), caller, host, "", nil)
	exchange(t, c.r, h.r)

	router.dropFromIP.Store(nil)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	hostUfrag, hostPwd, err := hostAgent.Load().GetLocalUserCredentials()
	must(err)
	callerUfrag, callerPwd, err := callerAgent.Load().GetLocalUserCredentials()
	must(err)
	pair, err := hostAgent.Load().GetSelectedCandidatePair()
	must(err)
	locals, err := hostAgent.Load().GetLocalCandidates()
	must(err)
	var other *net.UDPAddr
	for _, l := range locals {
		if l.Address() != pair.Local.Address() {
			other = &net.UDPAddr{IP: net.ParseIP(l.Address()), Port: l.Port()}
		}
	}
	sock, err := router.bind(net.IPv4(10, 81, 1, 1))
	must(err)
	defer sock.Close()
	priority := max(pair.Local.Priority(), pair.Remote.Priority()) + 10000
	at := sock.LocalAddr().(*net.UDPAddr)
	better, err := ice.NewCandidateHost(&ice.CandidateHostConfig{Network: "udp4", Address: at.IP.String(), Port: at.Port, Component: ice.ComponentRTP, Priority: priority})
	must(err)
	must(hostAgent.Load().AddRemoteCandidate(better))
	nominate := func() {
		m, err := stun.Build(stun.BindingRequest, stun.TransactionID, stun.NewUsername(hostUfrag+":"+callerUfrag), ice.AttrControlling(999999),
			ice.PriorityAttr(priority), ice.UseCandidate(), stun.NewShortTermIntegrity(hostPwd), stun.Fingerprint)
		if err == nil {
			_, _ = sock.WriteToUDP(m.Raw, other)
		}
	}
	go func() { // answer the host's own checks, or it does not trust the pair
		buf := make([]byte, 1500)
		for {
			n, from, err := sock.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if req.Decode() != nil || req.Type != stun.BindingRequest {
				continue
			}
			if m, err := stun.Build(stun.NewTransactionIDSetter(req.TransactionID), stun.BindingSuccess, &stun.XORMappedAddress{IP: from.IP, Port: from.Port},
				stun.NewShortTermIntegrity(callerPwd), stun.Fingerprint); err == nil {
				_, _ = sock.WriteToUDP(m.Raw, from)
			}
			nominate()
		}
	}()
	ended := make(chan error, 1)
	go func() { _, _, err := h.r.Read(make([]byte, 2048)); ended <- err }()
	nominate()
	time.Sleep(80 * time.Millisecond)
	nominate()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("a frame arrived")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the route goes on after its pair changed")
	}
	if !aborted.Load() || h.r.Send([]byte{0x80}) == nil {
		t.Fatalf("aborted: %v; the route still sends", aborted.Load())
	}
}

// The second wave waits for the reflexive address of every way out.
func TestWave2NamesEveryEgress(t *testing.T) {
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()
	stunSock, err := router.host("198.51.100.66/24").ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 66)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stunSock.Close() })
	go func() { // en1 is answered 200 ms after en0
		buf := make([]byte, 1500)
		for {
			n, from, err := stunSock.ReadFromUDP(buf)
			if err != nil {
				return
			}
			req := stun.Message{Raw: append([]byte(nil), buf[:n]...)}
			if req.Decode() != nil || req.Type != stun.BindingRequest {
				continue
			}
			mapped, wait := net.IPv4(203, 0, 113, 1), time.Duration(0)
			if from.IP.To4()[2] == 2 {
				mapped, wait = net.IPv4(203, 0, 113, 2), 200*time.Millisecond
			}
			m, err := stun.Build(stun.NewTransactionIDSetter(req.TransactionID), stun.BindingSuccess, &stun.XORMappedAddress{IP: mapped, Port: from.Port}, stun.Fingerprint)
			if err == nil {
				time.AfterFunc(wait, func() { _, _ = stunSock.WriteToUDP(m.Raw, from) })
			}
		}
	}()
	blocked := "10.101.1.2"
	router.dropFromIP.Store(&blocked) // no pair before the second wave
	caller := providerOn(newSimEndpointNet(router, makeSimIface(1, "en0", upBroadcast, "10.101.1.1/24"), makeSimIface(2, "en1", upBroadcast, "10.101.2.1/24")))
	named := make(chan []string, 1)
	mustRound(t, granted(t, lend.TransportDirect, true), caller, providerOn(router.host("10.101.1.2/24")), tunnel.PathDirectLAN, func(role string, p *lend.RoundParams) {
		p.STUNURI, p.STUNGatherTimeout = fmt.Sprintf("stun:198.51.100.66:%d", stunSock.LocalAddr().(*net.UDPAddr).Port), 600*time.Millisecond
		if role == "host" {
			p.Remote = beforeWave2(t, p.Remote, func(w lend.PathCandidates) {
				named <- w.Candidates
				router.dropFromIP.Store(nil)
			})
		}
	})
	lines := <-named
	all := strings.Join(lines, "\n")
	if len(lines) != 2 || !strings.Contains(all, " 203.0.113.1 ") || !strings.Contains(all, " 203.0.113.2 ") || strings.Count(all, "raddr 0.0.0.0 rport 9") != 2 {
		t.Fatalf("the second wave is %q", lines)
	}
}
