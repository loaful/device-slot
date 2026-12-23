package p2p_test

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TestIPv6OnlyRouteCarriesFrames: two peers with nothing but ordinary global
// IPv6 find a direct route; what they report of it holds no address.
func TestIPv6OnlyRouteCarriesFrames(t *testing.T) {
	router := newSimRouter(10 * time.Millisecond)
	defer router.Close()
	c, h := mustRound(t, granted(t, lend.TransportAuto, false), providerOn(router.host("2606:4700:1001::10/64")), providerOn(router.host("2606:4700:2002::20/64")), tunnel.PathDirectP2P, nil)
	exchange(t, c.r, h.r)
	if router.packetsV6TX.Load() == 0 || router.packetsV6TX.Load() != router.packetsTX.Load() {
		t.Fatalf("%d of %d packets are IPv6", router.packetsV6TX.Load(), router.packetsTX.Load())
	}
	for role, a := range map[string]*tunnel.PathAttribution{"caller": c.attr, "host": h.attr} {
		if want := (tunnel.SelectedPairAttribution{LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeHost, Family: tunnel.AddrFamilyIPv6}); a.SelectedPair != want {
			t.Errorf("%s: pair %+v, want %+v", role, a.SelectedPair, want)
		}
		want := tunnel.CandidateFamilyCounts{IPv6: tunnel.CandidateTypeCounts{Host: 1}}
		if n := a.Candidates; n.Collected != want || n.Sent != want || n.Accepted != want {
			t.Errorf("%s: candidates %+v, want one IPv6 host in each", role, n)
		}
	}
}

// TestIPv6OnLinkAndP2PClassification verifies on-link vs non-on-link IPv6
// classification matches IPv4 semantics (non-P2P shared prefix => direct_lan,
// different prefix or P2P utun => direct_p2p).
func TestIPv6OnLinkAndP2PClassification(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()

	base := newSimEndpointNet(
		router,
		makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "2606:4700:1001::10/64"),
		makeSimIface(2, "utun2", net.FlagUp|net.FlagPointToPoint, "2606:4700:3003::10/64"),
	)
	fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: base})
	if _, err := fn.Interfaces(); err != nil {
		t.Fatal(err)
	}

	if !fn.IsOnLink("2606:4700:1001::10", "2606:4700:1001::20") {
		t.Fatal("expected same /64 non-P2P IPv6 peer to be on-link")
	}
	if fn.IsOnLink("2606:4700:1001::10", "2606:4700:2002::20") {
		t.Fatal("different /64 IPv6 peer must not be on-link")
	}
	if fn.IsOnLink("2606:4700:3003::10", "2606:4700:3003::20") {
		t.Fatal("point-to-point utun IPv6 peer must not be classified as on-link")
	}
	if fn.IsOnLink("2606:4700:1001::10", "192.168.1.20") {
		t.Fatal("cross-family IsOnLink must return false")
	}
}

// TestDualStackAndIPv4OnlyCommitAndSlotPreservation: each side names the path of
// the pair it uses, whatever family that has, and
// IPv6 host slots (<=1/iface, <=2/side) NEVER displace IPv4 slots inside the
// 8-candidate cap.
func TestDualStackAndIPv4OnlyCommitAndSlotPreservation(t *testing.T) {
	const lan, p2pPath = tunnel.PathDirectLAN, tunnel.PathDirectP2P
	const v4, v6 = tunnel.AddrFamilyIPv4, tunnel.AddrFamilyIPv6
	for _, tc := range []struct {
		name         string
		caller, host []string
		drop         string                                   // the address whose packets are lost
		want         map[tunnel.AddressFamily]tunnel.PathKind // by the family of the pair
	}{
		{"ipv4_only_lan", []string{"192.168.10.10/24"}, []string{"192.168.10.20/24"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: lan}},
		{"ipv4_only_p2p", []string{"10.20.1.10/24"}, []string{"10.20.2.20/24"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: p2pPath}},
		{"dual_stack_lan", []string{"192.168.50.10/24", "2606:4700:5001::10/64"}, []string{"192.168.50.20/24", "2606:4700:5001::20/64"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: lan, v6: lan}},
		{"dual_stack_p2p", []string{"10.50.1.10/24", "2606:4700:5001::10/64"}, []string{"10.50.2.20/24", "2606:4700:5002::20/64"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: p2pPath, v6: p2pPath}},
		{"ipv4_lost", []string{"10.55.1.10/24", "2606:4700:5501::10/64"}, []string{"10.55.2.20/24", "2606:4700:5502::20/64"}, "10.55.1.10", map[tunnel.AddressFamily]tunnel.PathKind{v6: p2pPath}},
		{"dual_stack_with_ipv4_only_lan", []string{"192.168.60.10/24", "2606:4700:6001::10/64"}, []string{"192.168.60.20/24"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: lan}},
		{"dual_stack_with_ipv4_only_p2p", []string{"10.60.1.10/24", "2606:4700:6001::10/64"}, []string{"10.60.2.20/24"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: p2pPath}},
		{"ipv6_lost_lan", []string{"192.168.61.10/24", "2606:4700:6101::10/64"}, []string{"192.168.61.20/24", "2606:4700:6102::20/64"}, "2606:4700:6101::10", map[tunnel.AddressFamily]tunnel.PathKind{v4: lan}},
		{"ipv6_lost_p2p", []string{"10.61.1.10/24", "2606:4700:6101::10/64"}, []string{"10.61.2.20/24", "2606:4700:6101::20/64"}, "2606:4700:6101::10", map[tunnel.AddressFamily]tunnel.PathKind{v4: p2pPath}},
		{"on_link_ipv4_off_link_ipv6", []string{"192.168.62.10/24", "2606:4700:6201::10/64"}, []string{"192.168.62.20/24", "2606:4700:6202::20/64"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: lan, v6: p2pPath}},
		{"off_link_ipv4_on_link_ipv6", []string{"10.63.1.10/24", "2606:4700:6301::10/64"}, []string{"10.63.2.20/24", "2606:4700:6301::20/64"}, "", map[tunnel.AddressFamily]tunnel.PathKind{v4: p2pPath, v6: lan}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := newSimRouter(5 * time.Millisecond)
			defer router.Close()
			if tc.drop != "" {
				router.dropFromIP.Store(&tc.drop)
			}
			c, h := mustRound(t, granted(t, lend.TransportAuto, false), providerOn(router.host(tc.caller...)), providerOn(router.host(tc.host...)), "", nil)
			exchange(t, c.r, h.r)
			for role, side := range map[string]struct {
				roundOut
				own []string
			}{"caller": {c, tc.caller}, "host": {h, tc.host}} {
				family := side.attr.SelectedPair.Family
				if want, ok := tc.want[family]; !ok || side.r.Path() != want {
					t.Errorf("%s: %s over %s, want one of %v", role, side.r.Path(), family, tc.want)
				}
				if sent := side.attr.Candidates.Sent; sent.IPv4.Host != 1 || int(sent.IPv6.Host) != len(side.own)-1 {
					t.Errorf("%s sent %+v from %v", role, sent, side.own)
				}
			}
			if len(tc.caller)+len(tc.host) == 2 && router.packetsV6TX.Load() != 0 {
				t.Error("IPv6 packets between two IPv4 hosts")
			}
		})
	}

	t.Run("ipv6_slot_caps_and_never_displaces_ipv4", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		extract := func(fn *p2p.FilteredNet) (v4 []string, v6 []string) {
			ifaces, err := fn.Interfaces()
			if err != nil {
				t.Fatal(err)
			}
			for _, ifc := range ifaces {
				addrs, _ := ifc.Addrs()
				for _, a := range addrs {
					var ip net.IP
					switch v := a.(type) {
					case *net.IPNet:
						ip = v.IP
					case *net.IPAddr:
						ip = v.IP
					}
					addr, ok := netip.AddrFromSlice(ip)
					if !ok {
						t.Fatalf("unexpected non-IP addr %v", a)
					}
					addr = addr.Unmap()
					if addr.Is4() {
						v4 = append(v4, addr.String())
					} else {
						v6 = append(v6, addr.String())
					}
				}
			}
			return v4, v6
		}

		// 1. Single interface with 3 global IPv6 addresses -> strictly 1 v6 host (lowest canonical).
		fnSingle := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet: newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast,
				"2606:4700:1::30/64", "2606:4700:1::10/64", "2606:4700:1::20/64")),
		})
		v4, v6 := extract(fnSingle)
		if len(v4) != 0 || fmt.Sprint(v6) != "[2606:4700:1::10]" {
			t.Fatalf("single v6 iface got v4=%v v6=%v, want [] [2606:4700:1::10]", v4, v6)
		}

		// 2. 4 interfaces with 2 global IPv6 each -> strictly 2 v6 hosts (1 each from top 2 ifaces).
		ifaces4 := []*transport.Interface{
			makeSimIface(4, "en3", net.FlagUp|net.FlagBroadcast, "2606:4700:4::2/64", "2606:4700:4::1/64"),
			makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "2606:4700:2::2/64", "2606:4700:2::1/64"),
			makeSimIface(3, "en2", net.FlagUp|net.FlagBroadcast, "2606:4700:3::2/64", "2606:4700:3::1/64"),
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "2606:4700:1::2/64", "2606:4700:1::1/64"),
		}
		fn4 := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: newSimEndpointNet(router, ifaces4...)})
		v4, v6 = extract(fn4)
		if len(v4) != 0 || fmt.Sprint(v6) != "[2606:4700:1::1 2606:4700:2::1]" {
			t.Fatalf("4 v6 ifaces got v4=%v v6=%v, want [] [2606:4700:1::1 2606:4700:2::1]", v4, v6)
		}

		// 3. 6 IPv4 interfaces + global IPv6, STUN enabled -> ALL 6 IPv4 slots kept, 0 v6 (2 srflx reserved = 8).
		var sixDual []*transport.Interface
		for i := 1; i <= 6; i++ {
			sixDual = append(sixDual, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast,
				fmt.Sprintf("10.80.%d.1/24", i), fmt.Sprintf("2606:4700:80:%d::1/64", i)))
		}
		fnSixSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  newSimEndpointNet(router, sixDual...),
			STUNHost: "stun.example.test",
			STUNPort: 3478,
		})
		v4, v6 = extract(fnSixSTUN)
		if len(v4) != 6 || len(v6) != 0 {
			t.Fatalf("6 dual-stack + STUN got v4=%d v6=%d, want (6, 0) so IPv4 is never displaced", len(v4), len(v6))
		}

		// 4. 8 IPv4 addresses + global IPv6, no STUN -> ALL 8 IPv4 slots kept, 0 v6.
		var eightDual []*transport.Interface
		for i := 1; i <= 8; i++ {
			eightDual = append(eightDual, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast,
				fmt.Sprintf("10.81.%d.1/24", i), fmt.Sprintf("2606:4700:81:%d::1/64", i)))
		}
		fnEightNoSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet: newSimEndpointNet(router, eightDual...),
		})
		v4, v6 = extract(fnEightNoSTUN)
		if len(v4) != 8 || len(v6) != 0 {
			t.Fatalf("8 dual-stack no STUN got v4=%d v6=%d, want (8, 0)", len(v4), len(v6))
		}

		// 5. 5 IPv4 + global IPv6, STUN enabled -> 5 IPv4 + 1 IPv6 (+ 2 srflx reserve) = 8 total.
		fnFiveSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  newSimEndpointNet(router, sixDual[:5]...),
			STUNHost: "stun.example.test",
			STUNPort: 3478,
		})
		v4, v6 = extract(fnFiveSTUN)
		if len(v4) != 5 || len(v6) != 1 {
			t.Fatalf("5 dual-stack + STUN got v4=%d v6=%d, want (5, 1)", len(v4), len(v6))
		}

		// 6. 4 IPv4 + 4 global IPv6, STUN enabled -> 4 IPv4 + 2 IPv6 (+ 2 srflx reserve) = 8 total.
		fnFourSTUN := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  newSimEndpointNet(router, sixDual[:4]...),
			STUNHost: "stun.example.test",
			STUNPort: 3478,
		})
		v4, v6 = extract(fnFourSTUN)
		if len(v4) != 4 || len(v6) != 2 {
			t.Fatalf("4 dual-stack + STUN got v4=%d v6=%d, want (4, 2)", len(v4), len(v6))
		}
	})
}

// TestIPv6ExclusionTableLocalAndRemote proves Goal 03 DONE WHEN #3:
// EVERY excluded range in BOUNDARIES is refused on BOTH local interface
// enumeration/binding AND remote candidate/endpoint/RemoteIPFilter checks,
// IPv4-mapped literals unmap strictly into IPv4 rules, and a fake-IP utun
// carrying 198.18.0.0/15 drops EVERY address including global IPv6.
func TestIPv6ExclusionTableLocalAndRemote(t *testing.T) {
	type excludedCase struct {
		name      string
		addr      string // literal IP (possibly with %zone)
		cidrMask  int    // prefix bits when adding as IPNet (0 => use IPAddr)
		zone      string // non-empty for zoned local/remote tests
		isIPv4Map bool
	}
	excluded := []excludedCase{
		{name: "unspecified", addr: "::", cidrMask: 128},
		{name: "loopback", addr: "::1", cidrMask: 128},
		{name: "link_local_fe80", addr: "fe80::1", cidrMask: 64},
		{name: "link_local_febf", addr: "febf:ffff::1", cidrMask: 64},
		{name: "zoned_link_local", addr: "fe80::1%en0", zone: "en0"},
		{name: "zoned_global_unicast", addr: "2606:4700:1001::1%en0", zone: "en0"},
		{name: "multicast_ff00", addr: "ff00::1", cidrMask: 8},
		{name: "multicast_ff02", addr: "ff02::1", cidrMask: 8},
		{name: "multicast_ff0e", addr: "ff0e::1", cidrMask: 8},
		{name: "ula_fc00", addr: "fc00::1", cidrMask: 64},
		{name: "ula_fd00", addr: "fd00::1", cidrMask: 64},
		{name: "ula_fd12", addr: "fd12:3456:789a::1", cidrMask: 64},
		{name: "nat64_well_known", addr: "64:ff9b::192.0.2.1", cidrMask: 96},
		{name: "nat64_well_known_low", addr: "64:ff9b::1", cidrMask: 96},
		{name: "nat64_local_use", addr: "64:ff9b:1::1", cidrMask: 48},
		{name: "nat64_local_use_sub", addr: "64:ff9b:1:abcd::1", cidrMask: 48},
		{name: "doc_2001_db8", addr: "2001:db8::1", cidrMask: 32},
		{name: "doc_2001_db8_sub", addr: "2001:db8:cafe::42", cidrMask: 64},
		{name: "doc_3fff", addr: "3fff::1", cidrMask: 20},
		{name: "doc_3fff_high", addr: "3fff:fff:ffff::1", cidrMask: 64},
		{name: "bmwg_2001_2", addr: "2001:2::1", cidrMask: 48},
		{name: "bmwg_2001_2_sub", addr: "2001:2:0:1::1", cidrMask: 64},
		{name: "orchid_2001_10", addr: "2001:10::1", cidrMask: 28},
		{name: "orchidv2_2001_20", addr: "2001:20::1", cidrMask: 28},
		{name: "drip_2001_30", addr: "2001:30::1", cidrMask: 28},
		{name: "teredo_2001_0", addr: "2001::1", cidrMask: 32},
		{name: "teredo_client", addr: "2001:0:4136:e378::1", cidrMask: 64},
		{name: "6to4_2002", addr: "2002::1", cidrMask: 16},
		{name: "6to4_ipv4_embedded", addr: "2002:c000:0201::1", cidrMask: 64},
		{name: "as112_2620_4f_8000", addr: "2620:4f:8000::1", cidrMask: 48},
		{name: "retired_6bone_3ffe", addr: "3ffe::1", cidrMask: 16},
		{name: "discard_100", addr: "100::1", cidrMask: 64},
		{name: "discard_100_high", addr: "100::ffff", cidrMask: 64},
		{name: "outside_2000_slash3_low", addr: "1000::1", cidrMask: 64},
		{name: "outside_2000_slash3_4000", addr: "4000::1", cidrMask: 64},
		{name: "outside_2000_slash3_8000", addr: "8000::1", cidrMask: 64},
		{name: "deprecated_sitelocal", addr: "fec0::1", cidrMask: 64},
		{name: "deprecated_ipv4_compat", addr: "::192.168.1.1", cidrMask: 128},
		{name: "ipv4_mapped_loopback", addr: "::ffff:127.0.0.1", cidrMask: 128, isIPv4Map: true},
		{name: "ipv4_mapped_link_local", addr: "::ffff:169.254.169.254", cidrMask: 128, isIPv4Map: true},
		{name: "ipv4_mapped_fake_ip", addr: "::ffff:198.18.0.1", cidrMask: 128, isIPv4Map: true},
		{name: "ipv4_mapped_unspecified", addr: "::ffff:0.0.0.0", cidrMask: 128, isIPv4Map: true},
		{name: "ipv4_mapped_multicast", addr: "::ffff:224.0.0.1", cidrMask: 128, isIPv4Map: true},
		{name: "ipv4_mapped_alibaba_meta", addr: "::ffff:100.100.100.200", cidrMask: 128, isIPv4Map: true},
	}

	router := newSimRouter(0)
	defer router.Close()

	for _, tc := range excluded {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := netip.ParseAddr(tc.addr)
			if err != nil {
				t.Fatalf("bad test addr %q: %v", tc.addr, err)
			}
			rawIP := net.IP(parsed.AsSlice())

			// 1. LOCAL side: FilteredNet.Interfaces() must drop it (even with
			// AllowLoopback=true for ::1, except ::ffff:127.0.0.1 which unmaps to IPv4 loopback).
			for _, allowLB := range []bool{false, true} {
				if allowLB && tc.name == "ipv4_mapped_loopback" {
					continue
				}
				ifc := transport.NewInterface(net.Interface{
					Index: 1, MTU: 1500, Name: "en0", Flags: net.FlagUp | net.FlagBroadcast,
				})
				if tc.zone != "" {
					ifc.AddAddress(&net.IPAddr{IP: rawIP, Zone: tc.zone})
				} else {
					ifc.AddAddress(&net.IPNet{IP: rawIP, Mask: net.CIDRMask(tc.cidrMask, 128)})
				}
				fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
					BaseNet:       newSimEndpointNet(router, ifc),
					AllowLoopback: allowLB,
				})
				gotIfaces, err := fn.Interfaces()
				if err != nil {
					t.Fatal(err)
				}
				if len(gotIfaces) != 0 {
					t.Errorf("LOCAL Interfaces(allowLB=%v) leaked excluded %q: %+v", allowLB, tc.addr, gotIfaces)
				}
				if _, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: rawIP, Port: 0, Zone: tc.zone}); err == nil {
					t.Errorf("LOCAL ListenUDP(udp6, %q, allowLB=%v) unexpectedly succeeded", tc.addr, allowLB)
				}
			}

			// 2. REMOTE side: ValidateRemoteEndpoint, ValidateRemoteCandidate, RemoteIPFilter.
			if _, err := p2p.ValidateRemoteEndpoint(tc.addr, 45000, false); err == nil {
				t.Errorf("REMOTE ValidateRemoteEndpoint(%q) unexpectedly accepted", tc.addr)
			}
			if tc.name == "loopback" {
				if _, err := p2p.ValidateRemoteEndpoint(tc.addr, 45000, true); err == nil {
					t.Errorf("REMOTE ValidateRemoteEndpoint(::1, allowLoopback=true) unexpectedly accepted")
				}
			}
			rawCand := fmt.Sprintf("foundation 1 udp 2122260223 %s 45000 typ host", tc.addr)
			if _, _, err := p2p.ValidateRemoteCandidate(rawCand, false); err == nil {
				t.Errorf("REMOTE ValidateRemoteCandidate(%q) unexpectedly accepted", rawCand)
			}
			if tc.zone == "" {
				if p2p.RemoteIPFilter(false)(rawIP) {
					t.Errorf("REMOTE RemoteIPFilter(false)(%q) unexpectedly returned true", tc.addr)
				}
			}
		})
	}

	// Verify IPv4-mapped allowed IPv4 unmaps cleanly into IPv4 rules (never IPv6).
	t.Run("ipv4_mapped_allowed_unmaps_to_ipv4_rules", func(t *testing.T) {
		mapped := netip.MustParseAddr("::ffff:192.168.1.5")
		ifc := transport.NewInterface(net.Interface{
			Index: 1, MTU: 1500, Name: "en0", Flags: net.FlagUp | net.FlagBroadcast,
		})
		ifc.AddAddress(&net.IPNet{IP: net.IP(mapped.AsSlice()), Mask: net.CIDRMask(120, 128)})
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: newSimEndpointNet(router, ifc)})
		v4Count, v6Count, err := fn.EligibleLocalIPCounts()
		if err != nil {
			t.Fatal(err)
		}
		if v4Count != 1 || v6Count != 0 {
			t.Fatalf("IPv4-mapped 192.168.1.5 counts = (v4=%d, v6=%d), want (1, 0)", v4Count, v6Count)
		}
		cand, _, err := p2p.ValidateRemoteCandidate("foundation 1 udp 2122260223 ::ffff:192.168.1.5 45000 typ host", false)
		if err != nil {
			t.Fatalf("ValidateRemoteCandidate(::ffff:192.168.1.5) failed: %v", err)
		}
		if cand.NetworkType() != ice.NetworkTypeUDP4 {
			t.Fatalf("unmapped IPv4-mapped candidate NetworkType = %v, want udp4", cand.NetworkType())
		}
	})

	// Verify fake-IP utun carrying 198.18.0.0/15 drops EVERY address including global IPv6,
	// while routed-VPN utun without 198.18/15 keeps both IPv4 and global IPv6.
	t.Run("fake_ip_utun_drops_global_ipv6_while_routed_utun_keeps_it", func(t *testing.T) {
		base := newSimEndpointNet(
			router,
			makeSimIface(1, "utun7", net.FlagUp|net.FlagPointToPoint, "198.18.0.1/15", "2606:4700:7777::1/64"),
			makeSimIface(2, "utun2", net.FlagUp|net.FlagPointToPoint, "100.64.20.1/32", "2606:4700:2222::1/128"),
		)
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: base})
		ifaces, err := fn.Interfaces()
		if err != nil {
			t.Fatal(err)
		}
		if len(ifaces) != 1 || ifaces[0].Name != "utun2" {
			t.Fatalf("filtered interfaces = %+v, want ONLY utun2", ifaces)
		}
		addrs, _ := ifaces[0].Addrs()
		var got []string
		for _, a := range addrs {
			got = append(got, a.(*net.IPNet).IP.String())
		}
		sort.Strings(got)
		if fmt.Sprint(got) != "[100.64.20.1 2606:4700:2222::1]" {
			t.Fatalf("utun2 addrs = %v, want [100.64.20.1 2606:4700:2222::1]", got)
		}
		if _, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:7777::1"), Port: 0}); err == nil {
			t.Fatal("ListenUDP allowed binding global IPv6 from fake-IP utun7")
		}
		c, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:2222::1"), Port: 0})
		if err != nil {
			t.Fatalf("ListenUDP(udp6, utun2 global v6) failed: %v", err)
		}
		_ = c.Close()
	})

	// Verify remote IPv6 srflx is refused, while ordinary global IPv6 host is accepted.
	t.Run("remote_ipv6_srflx_refused_and_global_host_accepted", func(t *testing.T) {
		if _, _, err := p2p.ValidateRemoteCandidate(
			"foundation 1 udp 1694498815 2606:4700:1001::10 45000 typ srflx raddr :: rport 9", false,
		); err == nil {
			t.Fatal("ValidateRemoteCandidate unexpectedly accepted IPv6 srflx candidate")
		}
		for _, goodV6 := range []string{
			"2606:4700:1001::10",
			"2400:cb00:2048::1",
			"2a00:1450:4001::1",
			"2001:4860:4860::8888",
		} {
			cand, _, err := p2p.ValidateRemoteCandidate(
				fmt.Sprintf("foundation 1 udp 2122260223 %s 45000 typ host", goodV6), false,
			)
			if err != nil {
				t.Errorf("ValidateRemoteCandidate rejected ordinary global IPv6 %q: %v", goodV6, err)
				continue
			}
			if cand.NetworkType() != ice.NetworkTypeUDP6 {
				t.Errorf("global IPv6 %q NetworkType = %v, want udp6", goodV6, cand.NetworkType())
			}
		}
	})

	// Verify empty-foundation candidates: zoned IPv6 still rejected, while
	// valid empty-foundation IPv4 and global IPv6 candidates stay accepted (G3S1-F1).
	t.Run("empty_foundation_zoned_rejected_and_valid_accepted", func(t *testing.T) {
		if _, _, err := p2p.ValidateRemoteCandidate(
			"candidate: 1 udp 2122260223 2606:4700:1001::1%en0 45000 typ host generation 0", false,
		); err == nil {
			t.Fatal("ValidateRemoteCandidate unexpectedly accepted empty-foundation zoned IPv6 candidate")
		}
		if _, _, err := p2p.ValidateRemoteCandidate(
			"candidate: 1 udp 2122260223 192.168.1.5 45000 typ host", false,
		); err != nil {
			t.Fatalf("ValidateRemoteCandidate rejected valid empty-foundation IPv4 candidate: %v", err)
		}
		if _, _, err := p2p.ValidateRemoteCandidate(
			"candidate: 1 udp 2122260223 2606:4700:1001::1 45000 typ host", false,
		); err != nil {
			t.Fatalf("ValidateRemoteCandidate rejected valid empty-foundation global IPv6 candidate: %v", err)
		}
	})

	// Verify ListenUDP rejects wildcard IPv6, non-zero port, zoned IPv6, and mismatched family.
	t.Run("listen_udp_enforces_ipv6_bind_boundaries", func(t *testing.T) {
		base := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "192.168.1.42/24", "2606:4700:1001::10/64"))
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: base})
		badBinds := []struct {
			net  string
			addr *net.UDPAddr
		}{
			{"udp6", nil},
			{"udp6", &net.UDPAddr{IP: net.IPv6unspecified, Port: 0}},
			{"udp6", &net.UDPAddr{IP: net.IPv6zero, Port: 0}},
			{"udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:1001::10"), Port: 5353}},
			{"udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:1001::10"), Port: 0, Zone: "en0"}},
			{"udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:9999::99"), Port: 0}},
			{"udp6", &net.UDPAddr{IP: net.IPv4(192, 168, 1, 42), Port: 0}},
			{"udp4", &net.UDPAddr{IP: net.ParseIP("2606:4700:1001::10"), Port: 0}},
		}
		for _, bb := range badBinds {
			if _, err := fn.ListenUDP(bb.net, bb.addr); err == nil {
				t.Errorf("ListenUDP(%q, %+v) unexpectedly succeeded", bb.net, bb.addr)
			}
		}
	})
}

// TestZeroIPv6STUNAndForcedRelayZeroUDP proves Goal 03 DONE WHEN #5:
// with STUN enabled and AAAA records present, ZERO IPv6 STUN requests are sent
// during gather and ZERO IPv6 srflx candidates are gathered; under forced relay,
// ZERO UDP sockets (v4 or v6) are opened.
func TestZeroIPv6STUNAndForcedRelayZeroUDP(t *testing.T) {
	t.Run("dual_stack_with_stun_and_aaaa_sends_zero_v6_stun", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		stunV4Base := newSimEndpointNet(router, makeSimIface(98, "en98", net.FlagUp|net.FlagBroadcast, "198.51.100.55/24"))
		stunV4Sock, err := stunV4Base.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 55), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		stunPort := stunV4Sock.LocalAddr().(*net.UDPAddr).Port
		v4STUNReqs := startFakeSTUNServer(t, stunV4Sock, 0, func(from *net.UDPAddr) (net.IP, int) {
			return net.IPv4(203, 0, 113, 77), from.Port
		})

		stunV6Base := newSimEndpointNet(router, makeSimIface(99, "en99", net.FlagUp|net.FlagBroadcast, "2606:4700:9999::55/64"))
		stunV6Sock, err := stunV6Base.ListenUDP("udp6", &net.UDPAddr{IP: net.ParseIP("2606:4700:9999::55"), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		v6STUNReqs := startFakeSTUNServer(t, stunV6Sock, 0, func(from *net.UDPAddr) (net.IP, int) {
			return net.ParseIP("2606:4700:8888::77"), from.Port
		})

		var ip6Lookups atomic.Int64
		lookupBothAAndAAAA := func(_ context.Context, network, _ string) ([]net.IP, error) {
			if network == "ip6" {
				ip6Lookups.Add(1)
			}
			// Intentionally return BOTH AAAA and A records (AAAA first!) to prove
			// FilteredNet drops AAAA and never sends v6 STUN.
			return []net.IP{
				net.ParseIP("2606:4700:9999::55"),
				net.IPv4(198, 51, 100, 55),
			}, nil
		}

		dualBase := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast,
			"10.95.1.10/24", "2606:4700:1001::10/64"))
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  dualBase,
			LookupIP: lookupBothAAndAAAA,
			STUNHost: "stun.example.test",
			STUNPort: stunPort,
		})
		defer fn.CloseAll()

		stunURI, err := stun.ParseURI(fmt.Sprintf("stun:stun.example.test:%d", stunPort))
		if err != nil {
			t.Fatal(err)
		}
		agent, err := ice.NewAgentWithOptions(
			ice.WithUrls([]*stun.URI{stunURI}),
			ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRemoteIPFilter(p2p.RemoteIPFilter(false)),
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
		var v4Host, v4Srflx, v6Host, v6Srflx int
		for _, c := range locals {
			addr, perr := netip.ParseAddr(c.Address())
			if perr != nil {
				t.Fatalf("unexpected non-literal candidate %v", c)
			}
			if addr.Unmap().Is4() {
				switch c.Type() {
				case ice.CandidateTypeHost:
					v4Host++
				case ice.CandidateTypeServerReflexive:
					v4Srflx++
				}
			} else {
				switch c.Type() {
				case ice.CandidateTypeHost:
					v6Host++
				case ice.CandidateTypeServerReflexive:
					v6Srflx++
				}
			}
		}
		if v4Host != 1 || v4Srflx != 1 || v6Host != 1 || v6Srflx != 0 {
			t.Fatalf("gathered counts = (v4Host=%d, v4Srflx=%d, v6Host=%d, v6Srflx=%d), want (1, 1, 1, 0)",
				v4Host, v4Srflx, v6Host, v6Srflx)
		}
		if v4STUNReqs.Load() < 1 {
			t.Fatalf("expected >=1 IPv4 STUN request, got %d", v4STUNReqs.Load())
		}
		if v6STUNReqs.Load() != 0 {
			t.Fatalf("IPv6 STUN server received %d requests, want 0", v6STUNReqs.Load())
		}
		if ip6Lookups.Load() != 0 {
			t.Fatalf("LookupIP called %d times with ip6, want 0", ip6Lookups.Load())
		}
		if router.packetsV6TX.Load() != 0 {
			t.Fatalf("expected 0 IPv6 packets transmitted during gather (zero v6 STUN), got %d", router.packetsV6TX.Load())
		}
		if _, err := fn.ResolveUDPAddr("udp6", fmt.Sprintf("stun.example.test:%d", stunPort)); err == nil {
			t.Fatal("ResolveUDPAddr(udp6, stun) unexpectedly succeeded")
		}
	})

	t.Run("ipv6_only_with_stun_enabled_and_aaaa_zero_v6_stun", func(t *testing.T) {
		router := newSimRouter(5 * time.Millisecond)
		defer router.Close()
		var dnsCalls atomic.Int64
		var nets [2]atomic.Pointer[p2p.FilteredNet]
		side := func(i int, cidr string) *p2p.Provider {
			pr := makeVNetProvider(router.host(cidr), func(context.Context, string, string) ([]net.IP, error) {
				dnsCalls.Add(1)
				return []net.IP{net.ParseIP("2606:4700:9999::55")}, nil
			})
			pr.OnFilteredNetCreated = func(_ string, fn *p2p.FilteredNet) { nets[i].Store(fn) }
			return pr
		}
		c, h := mustRound(t, granted(t, lend.TransportAuto, true), side(0, "2606:4700:1001::10/64"), side(1, "2606:4700:2002::20/64"),
			tunnel.PathDirectP2P, func(_ string, p *lend.RoundParams) { p.STUNURI = "stun:stun.example.test:3478" })
		for i := range nets {
			if fn := nets[i].Load(); fn.STUNRequestsSent() != 0 || fn.DNSLookups() != 0 {
				t.Errorf("side %d: %d STUN requests, %d lookups, want none", i, fn.STUNRequestsSent(), fn.DNSLookups())
			}
		}
		if dnsCalls.Load() != 0 {
			t.Errorf("%d lookups for STUN between IPv6-only peers", dnsCalls.Load())
		}
		if c.attr.Candidates.Collected.IPv6.Srflx != 0 || h.attr.Candidates.Collected.IPv6.Srflx != 0 {
			t.Errorf("an IPv6 srflx candidate: %+v, %+v", c.attr.Candidates, h.attr.Candidates)
		}
	})

	// G3S1-F3: An IPv4 STUN server returning an IPv6 XOR-MAPPED-ADDRESS must be
	// rejected before pion registers an IPv6 srflx and must not consume IPv4 srflx quota.
	t.Run("ipv4_stun_returning_ipv6_xor_mapped_addr_rejected_without_consuming_quota", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		stunBase := newSimEndpointNet(router, makeSimIface(98, "en98", net.FlagUp|net.FlagBroadcast, "198.51.100.55/24"))
		stunSock, err := stunBase.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 55), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		stunPort := stunSock.LocalAddr().(*net.UDPAddr).Port
		startFakeSTUNServer(t, stunSock, 0, func(from *net.UDPAddr) (net.IP, int) {
			ip4 := from.IP.To4()
			if ip4 != nil {
				switch ip4[2] {
				case 1:
					// Malicious/misconfigured IPv4 STUN server returns native IPv6 XOR-MAPPED-ADDRESS.
					return net.ParseIP("2606:4700:8888::77"), from.Port
				case 2:
					return net.IPv4(203, 0, 113, 77), from.Port
				case 3:
					return net.IPv4(203, 0, 113, 78), from.Port
				}
			}
			return from.IP, from.Port
		})

		base := newSimEndpointNet(
			router,
			makeSimIface(1, "en1", net.FlagUp|net.FlagBroadcast, "10.96.1.10/24"),
			makeSimIface(2, "en2", net.FlagUp|net.FlagBroadcast, "10.96.2.10/24"),
			makeSimIface(3, "en3", net.FlagUp|net.FlagBroadcast, "10.96.3.10/24"),
		)
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  base,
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
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4, ice.NetworkTypeUDP6}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRemoteIPFilter(p2p.RemoteIPFilter(false)),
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
		var v4Srflx []string
		var v6Srflx int
		for _, c := range locals {
			if c.Type() != ice.CandidateTypeServerReflexive {
				continue
			}
			addr := netip.MustParseAddr(c.Address()).Unmap()
			if addr.Is4() {
				v4Srflx = append(v4Srflx, addr.String())
			} else {
				v6Srflx++
			}
		}
		sort.Strings(v4Srflx)
		if v6Srflx != 0 {
			t.Fatalf("pion registered %d IPv6 srflx from IPv4 STUN IPv6 XOR-MAPPED-ADDRESS, want 0", v6Srflx)
		}
		if fmt.Sprint(v4Srflx) != "[203.0.113.77 203.0.113.78]" {
			t.Fatalf("IPv4 srflx = %v, want both [203.0.113.77 203.0.113.78] (rejected IPv6 mapped addr must not consume quota)", v4Srflx)
		}
	})
}

// TestRemoteIPv6CapAndWave2Preservation proves G3S1-F4:
// (1) an incomplete Wave 1 carrying 2 IPv6 hosts before 6 IPv4 hosts does NOT
// displace Wave 2 IPv4 srflx, (2) a 3rd inbound IPv6 prflx source is dropped
// (<=2 IPv6/side), and (3) inbound IPv6 STUN from a forbidden remote port is
// dropped before reaching pion or consuming remote-endpoint budget.
func TestRemoteIPv6CapAndWave2Preservation(t *testing.T) {
	t.Run("incomplete_wave1_v6_does_not_displace_wave2_v4_srflx", func(t *testing.T) {
		router := newSimRouter(5 * time.Millisecond)
		defer router.Close()
		// Two IPv6 hosts are named before six IPv4 hosts, the reflexive
		// candidates only in the second wave.
		remote := make(chan lend.PathCandidates, 2)
		wave := lend.PathCandidates{Attempt: 1, Ufrag: "testufrag1234", Pwd: "testpassword1234567890abcd", Candidates: []string{
			"f1 1 udp 2122260223 2606:4700:7002::1 45001 typ host",
			"f2 1 udp 2122260222 2606:4700:7002::2 45002 typ host",
			"f3 1 udp 2122194687 10.71.1.1 45003 typ host",
			"f4 1 udp 2122194686 10.71.1.2 45004 typ host",
			"f5 1 udp 2122194685 10.71.1.3 45005 typ host",
			"f6 1 udp 2122194684 10.71.1.4 45006 typ host",
			"f7 1 udp 2122194683 10.71.1.5 45007 typ host",
			"f8 1 udp 2122194682 10.71.1.6 45008 typ host",
		}}
		remote <- wave
		wave.Complete, wave.Candidates = true, []string{
			"f9 1 udp 1694498815 203.0.113.11 55001 typ srflx raddr 0.0.0.0 rport 9",
			"f10 1 udp 1694498814 203.0.113.12 55002 typ srflx raddr 0.0.0.0 rport 9",
		}
		remote <- wave
		_, attr, err := providerOn(router.host("10.70.1.20/24", "2606:4700:7001::20/64")).Round(t.Context(), lend.RoundParams{
			Token: granted(t, lend.TransportAuto, false).host.Token,
			RoundRequest: lend.RoundRequest{Timeout: 300 * time.Millisecond, Remote: remote,
				Send: func(context.Context, lend.PathCandidates) error { return nil }},
		})
		if err == nil || attr == nil {
			t.Fatalf("a round with nobody: err %v, attribution %v", err, attr)
		}
		got := attr.Candidates.Accepted
		if got.IPv4.Host != 6 || got.IPv4.Srflx != 2 || got.IPv6.Host != 0 {
			t.Fatalf("accepted %+v, want 6 IPv4 hosts and both reflexive candidates", got)
		}
	})

	t.Run("inbound_ipv6_prflx_capped_at_2_and_forbidden_ports_dropped", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		localV6 := net.ParseIP("2606:4700:7101::10")
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet: newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "2606:4700:7101::10/64")),
		})
		defer fn.CloseAll()
		fn.SetMaxRemoteEndpoints(lend.MaxCandidatesPerSide)
		fn.SetRemoteIPv4SrflxReserve(0)

		rxConn, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: localV6, Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		dstAddr := rxConn.LocalAddr().(*net.UDPAddr)

		stunReq, err := stun.Build(stun.TransactionID, stun.BindingRequest)
		if err != nil {
			t.Fatal(err)
		}

		// 1. Send inbound IPv6 STUN from forbidden remote ports (53, 5353, 1900):
		// must be dropped before reaching ReadFromUDP AND must not consume budget.
		for _, badPort := range []int{53, 5353, 1900} {
			router.send(
				&net.UDPAddr{IP: net.ParseIP("2606:4700:7102::1"), Port: badPort},
				dstAddr,
				stunReq.Raw,
			)
		}
		_ = rxConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
		buf := make([]byte, 256)
		if n, from, rerr := rxConn.ReadFromUDP(buf); rerr == nil {
			t.Fatalf("ReadFromUDP unexpectedly delivered forbidden-port IPv6 STUN (%d bytes from %v)", n, from)
		}
		if got := fn.AdmittedRemoteEndpointCount(); got != 0 {
			t.Fatalf("AdmittedRemoteEndpointCount after forbidden-port IPv6 STUN = %d, want 0", got)
		}

		// 2. Send inbound IPv6 STUN from 3 distinct allowed global IPv6 endpoints:
		// first 2 admitted, 3rd dropped (<=2 IPv6/side).
		senders := []*net.UDPAddr{
			{IP: net.ParseIP("2606:4700:7102::11"), Port: 45001},
			{IP: net.ParseIP("2606:4700:7102::12"), Port: 45002},
			{IP: net.ParseIP("2606:4700:7102::13"), Port: 45003},
		}
		for _, s := range senders {
			router.send(s, dstAddr, stunReq.Raw)
		}
		for i := range 2 {
			_ = rxConn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			if _, _, rerr := rxConn.ReadFromUDP(buf); rerr != nil {
				t.Fatalf("expected inbound IPv6 prflx #%d to be delivered: %v", i+1, rerr)
			}
		}
		_ = rxConn.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
		if n, from, rerr := rxConn.ReadFromUDP(buf); rerr == nil {
			t.Fatalf("3rd inbound IPv6 prflx unexpectedly delivered (%d bytes from %v)", n, from)
		}
		if got := fn.AdmittedRemoteEndpointCount(); got != 2 {
			t.Fatalf("AdmittedRemoteEndpointCount after 3 IPv6 prflx sources = %d, want 2", got)
		}
	})
}
