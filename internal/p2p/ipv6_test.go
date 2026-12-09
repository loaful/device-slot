package p2p_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

func negotiateTestPair(
	t *testing.T,
	bp *bootstrapPair,
	callerProv, hostProv *p2p.Provider,
	stunURI string,
	disableSTUN bool,
) (callerSess, hostSess *tunnel.Session) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hOut, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			DirectWaitCap:     8 * time.Second,
			STUNURI:           stunURI,
			STUNGatherTimeout: 500 * time.Millisecond,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		hCh <- hOut{res: r, err: err}
	}()

	cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		Boot:              bp.callerBoot,
		Secret:            bp.callerSecret,
		DataDialer:        bp.dataDialer,
		Direct:            callerProv,
		DirectTimeout:     5 * time.Second,
		STUNURI:           stunURI,
		STUNGatherTimeout: 500 * time.Millisecond,
		DisableSTUN:       disableSTUN,
		LeaseDL:           bp.leaseDL,
		CtlDL:             bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession: %v", err)
	}
	ho := <-hCh
	if ho.err != nil || ho.res.Session == nil {
		_ = cSess.Close()
		t.Fatalf("NegotiateHostSession: err=%v res=%+v", ho.err, ho.res)
	}
	return cSess, ho.res.Session
}

// TestIPv6OnlyDirectQUICCommitAndData proves Goal 03 DONE WHEN #1:
// two peers holding ONLY ordinary global-unicast IPv6 (2000::/3, no IPv4, no
// STUN) commit direct_p2p over an IPv6-capable injected network, transfer real
// application bytes over QUIC, report ipv6 attribution without leaking any IPv6
// literal, and never dial the relay.
func TestIPv6OnlyDirectQUICCommitAndData(t *testing.T) {
	const (
		callerV6 = "2606:4700:1001::10"
		hostV6   = "2606:4700:2002::20"
	)

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
	}

	router := newSimRouter(10 * time.Millisecond)
	defer router.Close()

	callerBase := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, callerV6+"/64"))
	hostBase := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, hostV6+"/64"))

	var callerNet, hostNet atomic.Pointer[p2p.FilteredNet]
	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerBase
			fn := p2p.NewFilteredNet(cfg)
			callerNet.Store(fn)
			return fn
		},
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostBase
			fn := p2p.NewFilteredNet(cfg)
			hostNet.Store(fn)
			return fn
		},
	}

	callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "", true)
	defer func() {
		_ = callerSess.Close()
		_ = hostSess.Close()
	}()

	if callerSess.Path() != tunnel.PathDirectP2P || hostSess.Path() != tunnel.PathDirectP2P {
		t.Fatalf("committed paths = (caller=%s, host=%s), want (direct_p2p, direct_p2p)", callerSess.Path(), hostSess.Path())
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("relay dialled %d times on IPv6 direct_p2p commit, want 0", bp.relayDials.Load())
	}
	if fn := callerNet.Load(); fn == nil || fn.UDP6SocketsOpened() < 1 {
		t.Fatalf("expected caller to open >=1 udp6 socket, got fn=%v", fn)
	}
	if fn := hostNet.Load(); fn == nil || fn.UDP6SocketsOpened() < 1 {
		t.Fatalf("expected host to open >=1 udp6 socket, got fn=%v", fn)
	}
	if router.packetsV6TX.Load() == 0 {
		t.Fatal("expected IPv6 packets to traverse simRouter")
	}

	// Verify real bidirectional application bytes move over QUIC stream.
	ioCtx, cancelIO := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelIO()
	payload := []byte("ipv6-direct-quic-payload-0123456789-abcdef")
	echoErrCh := make(chan error, 1)
	go func() {
		st, aerr := hostSess.AcceptStream(ioCtx)
		if aerr != nil {
			echoErrCh <- aerr
			return
		}
		defer st.Close()
		buf := make([]byte, len(payload))
		if _, rerr := io.ReadFull(st, buf); rerr != nil {
			echoErrCh <- rerr
			return
		}
		_, werr := st.Write(buf)
		echoErrCh <- werr
	}()
	cSt, err := callerSess.OpenStream(ioCtx)
	if err != nil {
		t.Fatalf("caller OpenStream over IPv6 QUIC: %v", err)
	}
	if _, err := cSt.Write(payload); err != nil {
		t.Fatalf("caller stream Write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(cSt, got); err != nil {
		t.Fatalf("caller stream ReadFull: %v", err)
	}
	_ = cSt.Close()
	if err := <-echoErrCh; err != nil {
		t.Fatalf("host stream echo: %v", err)
	}
	if string(got) != string(payload) {
		t.Fatalf("echoed payload = %q, want %q", string(got), string(payload))
	}

	// Graceful close and inspect CloseReport + two-sided PathAttribution.
	rs := tunnel.NewRemoteSessionWithOptions(bp.callerBoot.Grant.Ticket, callerSess, tunnel.RemoteSessionOptions{})
	if err := rs.NotifyCallerReleased(ioCtx, "ipv6-test-done"); err != nil {
		t.Fatalf("NotifyCallerReleased: %v", err)
	}
	_ = rs.Close()
	_ = callerSess.Close()
	_ = hostSess.Close()

	callerRep := callerSess.CloseReport()
	hostRep := hostSess.CloseReport()

	for side, attr := range map[string]*tunnel.PathAttribution{
		"caller": callerRep.Attribution,
		"host":   hostRep.Attribution,
	} {
		if attr == nil {
			t.Fatalf("%s attribution is nil", side)
		}
		if attr.SelectedPair.Family != tunnel.AddrFamilyIPv6 {
			t.Errorf("%s SelectedPair.Family = %q, want ipv6", side, attr.SelectedPair.Family)
		}
		if attr.SelectedPair.LocalType != tunnel.CandidateTypeHost || attr.SelectedPair.RemoteType != tunnel.CandidateTypeHost {
			t.Errorf("%s SelectedPair types = (%q,%q), want (host,host)", side, attr.SelectedPair.LocalType, attr.SelectedPair.RemoteType)
		}
		if attr.Candidates.Collected.IPv6.Host < 1 || attr.Candidates.Sent.IPv6.Host < 1 || attr.Candidates.Accepted.IPv6.Host < 1 {
			t.Errorf("%s IPv6 host counts = collected:%d sent:%d accepted:%d, want all >=1",
				side, attr.Candidates.Collected.IPv6.Host, attr.Candidates.Sent.IPv6.Host, attr.Candidates.Accepted.IPv6.Host)
		}
		if attr.Candidates.Collected.IPv6.Srflx != 0 || attr.Candidates.Sent.IPv6.Srflx != 0 || attr.Candidates.Accepted.IPv6.Srflx != 0 {
			t.Errorf("%s IPv6 srflx counts must be 0, got %+v", side, attr.Candidates)
		}
		if attr.Candidates.Collected.IPv4.Total() != 0 || attr.Candidates.Sent.IPv4.Total() != 0 || attr.Candidates.Accepted.IPv4.Total() != 0 {
			t.Errorf("%s IPv4 counts must be 0 on IPv6-only peers, got %+v", side, attr.Candidates)
		}
	}

	// Assert ZERO IPv6 literal leak in serialized JSON of CloseReport + Attribution.
	blob, err := json.Marshal(struct {
		CallerReport tunnel.CloseReport `json:"caller_report"`
		HostReport   tunnel.CloseReport `json:"host_report"`
	}{
		CallerReport: callerRep,
		HostReport:   hostRep,
	})
	if err != nil {
		t.Fatal(err)
	}
	jsonText := string(blob)
	ipv6LeakRe := regexp.MustCompile(`(?i)[0-9a-f]{1,4}:[0-9a-f]{0,4}:[0-9a-f:]+`)
	for _, needle := range []string{callerV6, hostV6, "2606:4700"} {
		if strings.Contains(jsonText, needle) {
			t.Fatalf("IPv6 literal %q leaked in serialized CloseReport/Attribution: %s", needle, jsonText)
		}
	}
	if m := ipv6LeakRe.FindString(jsonText); m != "" {
		t.Fatalf("IPv6 regex matched %q in serialized CloseReport/Attribution: %s", m, jsonText)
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

// TestDualStackAndIPv4OnlyCommitAndSlotPreservation proves Goal 03 DONE WHEN #2:
// IPv4-only and dual-stack paths commit the same paths as before Goal 03, and
// IPv6 host slots (<=1/iface, <=2/side) NEVER displace IPv4 slots inside the
// 8-candidate cap.
func TestDualStackAndIPv4OnlyCommitAndSlotPreservation(t *testing.T) {
	t.Run("ipv4_only_lan_and_p2p_unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			callerIP string
			hostIP   string
			wantPath tunnel.PathKind
		}{
			{"lan_same_subnet", "192.168.10.10/24", "192.168.10.20/24", tunnel.PathDirectLAN},
			{"p2p_diff_subnet", "10.20.1.10/24", "10.20.2.20/24", tunnel.PathDirectP2P},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
				if cerr != nil || herr != nil {
					t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
				}
				router := newSimRouter(5 * time.Millisecond)
				defer router.Close()

				var callerFN, hostFN atomic.Pointer[p2p.FilteredNet]
				callerProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, tc.callerIP))
						fn := p2p.NewFilteredNet(cfg)
						callerFN.Store(fn)
						return fn
					},
				}
				hostProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, tc.hostIP))
						fn := p2p.NewFilteredNet(cfg)
						hostFN.Store(fn)
						return fn
					},
				}

				callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "", true)
				defer callerSess.Close()
				defer hostSess.Close()

				if callerSess.Path() != tc.wantPath || hostSess.Path() != tc.wantPath {
					t.Fatalf("paths = (%s,%s), want (%s,%s)", callerSess.Path(), hostSess.Path(), tc.wantPath, tc.wantPath)
				}
				attr := callerSess.CloseReport().Attribution
				if attr == nil || attr.SelectedPair.Family != tunnel.AddrFamilyIPv4 {
					t.Fatalf("SelectedPair.Family = %+v, want ipv4", attr)
				}
				if callerFN.Load().UDP6SocketsOpened() != 0 || hostFN.Load().UDP6SocketsOpened() != 0 {
					t.Fatalf("IPv4-only peer opened udp6 sockets: caller=%d host=%d",
						callerFN.Load().UDP6SocketsOpened(), hostFN.Load().UDP6SocketsOpened())
				}
			})
		}
	})

	t.Run("dual_stack_commits_direct_lan_and_p2p", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			callerCIDRs []string
			hostCIDRs   []string
			wantPath    tunnel.PathKind
		}{
			{
				name:        "dual_stack_lan",
				callerCIDRs: []string{"192.168.50.10/24", "2606:4700:5001::10/64"},
				hostCIDRs:   []string{"192.168.50.20/24", "2606:4700:5001::20/64"},
				wantPath:    tunnel.PathDirectLAN,
			},
			{
				name:        "dual_stack_routed_p2p",
				callerCIDRs: []string{"10.50.1.10/24", "2606:4700:5001::10/64"},
				hostCIDRs:   []string{"10.50.2.20/24", "2606:4700:5002::20/64"},
				wantPath:    tunnel.PathDirectP2P,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
				if cerr != nil || herr != nil {
					t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
				}
				router := newSimRouter(5 * time.Millisecond)
				defer router.Close()

				callerProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, tc.callerCIDRs...))
						return p2p.NewFilteredNet(cfg)
					},
				}
				hostProv := &p2p.Provider{
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, tc.hostCIDRs...))
						return p2p.NewFilteredNet(cfg)
					},
				}

				callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "", true)
				defer callerSess.Close()
				defer hostSess.Close()

				if callerSess.Path() != tc.wantPath || hostSess.Path() != tc.wantPath {
					t.Fatalf("paths = (%s,%s), want (%s,%s)", callerSess.Path(), hostSess.Path(), tc.wantPath, tc.wantPath)
				}
				attr := callerSess.CloseReport().Attribution
				if attr == nil || attr.Candidates.Sent.IPv4.Host != 1 || attr.Candidates.Sent.IPv6.Host != 1 {
					t.Fatalf("dual-stack caller sent counts = %+v, want v4=1 v6=1", attr)
				}
			})
		}
	})

	t.Run("dual_stack_ipv4_blocked_commits_direct_p2p_over_ipv6", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(5 * time.Millisecond)
		defer router.Close()
		blockedV4 := "10.55.1.10"
		router.dropFromIP.Store(&blockedV4)

		callerProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast,
					"10.55.1.10/24", "2606:4700:5501::10/64"))
				return p2p.NewFilteredNet(cfg)
			},
		}
		hostProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast,
					"10.55.2.20/24", "2606:4700:5502::20/64"))
				return p2p.NewFilteredNet(cfg)
			},
		}

		callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "", true)
		defer callerSess.Close()
		defer hostSess.Close()

		if callerSess.Path() != tunnel.PathDirectP2P || hostSess.Path() != tunnel.PathDirectP2P {
			t.Fatalf("paths = (%s,%s), want (direct_p2p, direct_p2p)", callerSess.Path(), hostSess.Path())
		}
		attr := callerSess.CloseReport().Attribution
		if attr == nil || attr.SelectedPair.Family != tunnel.AddrFamilyIPv6 {
			t.Fatalf("expected IPv6 fallback when IPv4 blocked, got %+v", attr)
		}
	})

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
		{name: "teredo_2001_0", addr: "2001::1", cidrMask: 32},
		{name: "teredo_client", addr: "2001:0:4136:e378::1", cidrMask: 64},
		{name: "6to4_2002", addr: "2002::1", cidrMask: 16},
		{name: "6to4_ipv4_embedded", addr: "2002:c000:0201::1", cidrMask: 64},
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
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
		}

		router := newSimRouter(5 * time.Millisecond)
		defer router.Close()

		var dnsCalls atomic.Int64
		aaaaOnlyLookup := func(_ context.Context, _ string, _ string) ([]net.IP, error) {
			dnsCalls.Add(1)
			return []net.IP{net.ParseIP("2606:4700:9999::55")}, nil
		}

		var mu sync.Mutex
		var fns []*p2p.FilteredNet
		makeProv := func(cidr string) *p2p.Provider {
			return &p2p.Provider{
				NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
					cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, cidr))
					cfg.LookupIP = aaaaOnlyLookup
					fn := p2p.NewFilteredNet(cfg)
					mu.Lock()
					fns = append(fns, fn)
					mu.Unlock()
					return fn
				},
			}
		}

		callerProv := makeProv("2606:4700:1001::10/64")
		hostProv := makeProv("2606:4700:2002::20/64")

		callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "stun:stun.example.test:3478", false)
		defer callerSess.Close()
		defer hostSess.Close()

		if callerSess.Path() != tunnel.PathDirectP2P || hostSess.Path() != tunnel.PathDirectP2P {
			t.Fatalf("paths = (%s,%s), want (direct_p2p, direct_p2p)", callerSess.Path(), hostSess.Path())
		}
		if dnsCalls.Load() != 0 {
			t.Fatalf("expected 0 STUN DNS lookups on IPv6-only peers, got %d", dnsCalls.Load())
		}
		mu.Lock()
		for _, fn := range fns {
			if fn.STUNRequestsSent() != 0 {
				t.Fatalf("STUNRequestsSent = %d on IPv6-only peer, want 0", fn.STUNRequestsSent())
			}
			if fn.DNSLookups() != 0 {
				t.Fatalf("DNSLookups = %d on IPv6-only peer, want 0", fn.DNSLookups())
			}
		}
		mu.Unlock()
		cAttr := callerSess.CloseReport().Attribution
		hAttr := hostSess.CloseReport().Attribution
		if cAttr == nil || hAttr == nil || cAttr.Candidates.Collected.IPv6.Srflx != 0 || hAttr.Candidates.Collected.IPv6.Srflx != 0 {
			t.Fatalf("expected 0 IPv6 srflx collected, got caller=%+v host=%+v", cAttr, hAttr)
		}
	})

	t.Run("forced_relay_opens_zero_udp_v4_or_v6_sockets", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportRelay, lend.TransportAuto, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
		}

		router := newSimRouter(0)
		defer router.Close()

		var netsCreated atomic.Int64
		makeProv := func(cidrs ...string) *p2p.Provider {
			return &p2p.Provider{
				NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
					netsCreated.Add(1)
					cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, cidrs...))
					return p2p.NewFilteredNet(cfg)
				},
			}
		}
		callerProv := makeProv("10.95.1.10/24", "2606:4700:1001::10/64")
		hostProv := makeProv("10.95.2.20/24", "2606:4700:2002::20/64")

		callerSess, hostSess := negotiateTestPair(t, bp, callerProv, hostProv, "stun:stun.example.test:3478", false)
		defer callerSess.Close()
		defer hostSess.Close()

		if callerSess.Path() != tunnel.PathRelay || hostSess.Path() != tunnel.PathRelay {
			t.Fatalf("forced relay paths = (%s,%s), want (relay, relay)", callerSess.Path(), hostSess.Path())
		}
		if netsCreated.Load() != 0 {
			t.Fatalf("FilteredNet created %d times under forced relay, want 0", netsCreated.Load())
		}
		if router.packetsTX.Load() != 0 || router.packetsV6TX.Load() != 0 {
			t.Fatalf("UDP packets sent under forced relay: total=%d v6=%d, want (0,0)",
				router.packetsTX.Load(), router.packetsV6TX.Load())
		}

		// Direct EstablishCaller with a forced-relay GrantedPath must fail closed with zero sockets.
		_, derr := callerProv.EstablishCaller(context.Background(), lend.DirectAttemptParams{
			Token:     bp.callerBoot.Token,
			Signaling: bp.callerBoot.Signaling,
			Ticket:    bp.callerBoot.Grant.Ticket,
			STUNURI:   "stun:stun.example.test:3478",
		})
		if derr == nil || envelope.As(derr).Code != envelope.CodeGuardRefused {
			t.Fatalf("EstablishCaller(forced relay token) = %v, want guard_refused", derr)
		}
		if netsCreated.Load() != 0 {
			t.Fatalf("FilteredNet created %d times after direct forced-relay refusal, want 0", netsCreated.Load())
		}
	})
}
