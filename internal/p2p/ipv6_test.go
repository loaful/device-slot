package p2p_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/loaful/device-slot/internal/adbcap"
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
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      5 * time.Second,
		STUNURI:            stunURI,
		STUNGatherTimeout:  500 * time.Millisecond,
		DisableSTUN:        disableSTUN,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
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
	rs := adbcap.NewRemoteSessionWithOptions(bp.callerBoot.Grant.Ticket, callerSess, adbcap.RemoteSessionOptions{})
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

	t.Run("asymmetric_dual_stack_vs_ipv4_only_unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			callerCIDRs []string
			hostCIDR    string
			wantPath    tunnel.PathKind
		}{
			{
				name:        "lan",
				callerCIDRs: []string{"192.168.60.10/24", "2606:4700:6001::10/64"},
				hostCIDR:    "192.168.60.20/24",
				wantPath:    tunnel.PathDirectLAN,
			},
			{
				name:        "p2p",
				callerCIDRs: []string{"10.60.1.10/24", "2606:4700:6001::10/64"},
				hostCIDR:    "10.60.2.20/24",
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
						cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, tc.hostCIDR))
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
				if attr == nil || attr.SelectedPair.Family != tunnel.AddrFamilyIPv4 {
					t.Fatalf("expected ipv4 selected pair, got %+v", attr)
				}
			})
		}
	})

	t.Run("dual_stack_ipv6_blocked_commits_ipv4", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			callerCIDRs []string
			hostCIDRs   []string
			wantPath    tunnel.PathKind
		}{
			{
				name:        "lan_ipv4_survives_v6_drop",
				callerCIDRs: []string{"192.168.61.10/24", "2606:4700:6101::10/64"},
				hostCIDRs:   []string{"192.168.61.20/24", "2606:4700:6102::20/64"},
				wantPath:    tunnel.PathDirectLAN,
			},
			{
				name:        "p2p_ipv4_survives_v6_drop",
				callerCIDRs: []string{"10.61.1.10/24", "2606:4700:6101::10/64"},
				hostCIDRs:   []string{"10.61.2.20/24", "2606:4700:6101::20/64"},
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
				blockedV6 := "2606:4700:6101::10"
				router.dropFromIP.Store(&blockedV6)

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
				if attr == nil || attr.SelectedPair.Family != tunnel.AddrFamilyIPv4 {
					t.Fatalf("expected ipv4 fallback when IPv6 blocked, got %+v", attr)
				}
			})
		}
	})

	t.Run("dual_stack_opposite_classification_truthful_path", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			callerCIDRs []string
			hostCIDRs   []string
			v4Path      tunnel.PathKind
			v6Path      tunnel.PathKind
		}{
			{
				name:        "on_link_v4_off_link_v6",
				callerCIDRs: []string{"192.168.62.10/24", "2606:4700:6201::10/64"},
				hostCIDRs:   []string{"192.168.62.20/24", "2606:4700:6202::20/64"},
				v4Path:      tunnel.PathDirectLAN,
				v6Path:      tunnel.PathDirectP2P,
			},
			{
				name:        "off_link_v4_on_link_v6",
				callerCIDRs: []string{"10.63.1.10/24", "2606:4700:6301::10/64"},
				hostCIDRs:   []string{"10.63.2.20/24", "2606:4700:6301::20/64"},
				v4Path:      tunnel.PathDirectP2P,
				v6Path:      tunnel.PathDirectLAN,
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

				attr := callerSess.CloseReport().Attribution
				if attr == nil {
					t.Fatal("nil caller attribution")
				}
				var wantPath tunnel.PathKind
				switch attr.SelectedPair.Family {
				case tunnel.AddrFamilyIPv4:
					wantPath = tc.v4Path
				case tunnel.AddrFamilyIPv6:
					wantPath = tc.v6Path
				default:
					t.Fatalf("unexpected selected family %q", attr.SelectedPair.Family)
				}
				if callerSess.Path() != wantPath || hostSess.Path() != wantPath {
					t.Fatalf("family=%s committed paths=(%s,%s), want (%s,%s)",
						attr.SelectedPair.Family, callerSess.Path(), hostSess.Path(), wantPath, wantPath)
				}
			})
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
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(5 * time.Millisecond)
		defer router.Close()

		var hostMetrics atomic.Pointer[p2p.DirectAttemptMetrics]
		hostProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast,
					"10.70.1.20/24", "2606:4700:7001::20/64"))
				return p2p.NewFilteredNet(cfg)
			},
			OnAttemptMetrics: func(role string, m p2p.DirectAttemptMetrics) {
				if role == "host" {
					cp := m
					hostMetrics.Store(&cp)
				}
			},
		}

		// Feed Host an incomplete Wave 1 with 2 IPv6 hosts listed BEFORE 6 IPv4
		// hosts, followed by Wave 2 with 2 IPv4 srflx candidates. Host's attempt
		// runs briefly then cancels after Wave 2 is ingested so we can inspect
		// Accepted counts deterministically.
		remoteCh := make(chan lend.PathCandidates, 2)
		wave1Cands := []string{
			"f1 1 udp 2122260223 2606:4700:7002::1 45001 typ host",
			"f2 1 udp 2122260222 2606:4700:7002::2 45002 typ host",
			"f3 1 udp 2122194687 10.71.1.1 45003 typ host",
			"f4 1 udp 2122194686 10.71.1.2 45004 typ host",
			"f5 1 udp 2122194685 10.71.1.3 45005 typ host",
			"f6 1 udp 2122194684 10.71.1.4 45006 typ host",
			"f7 1 udp 2122194683 10.71.1.5 45007 typ host",
			"f8 1 udp 2122194682 10.71.1.6 45008 typ host",
		}
		wave2Cands := []string{
			"f9 1 udp 1694498815 203.0.113.11 55001 typ srflx raddr 0.0.0.0 rport 9",
			"f10 1 udp 1694498814 203.0.113.12 55002 typ srflx raddr 0.0.0.0 rport 9",
		}
		remoteCh <- lend.PathCandidates{
			Attempt: 1, Ufrag: "testufrag1234", Pwd: "testpassword1234567890abcd",
			Candidates: wave1Cands, Complete: false,
		}
		remoteCh <- lend.PathCandidates{
			Attempt: 1, Ufrag: "testufrag1234", Pwd: "testpassword1234567890abcd",
			Candidates: wave2Cands, Complete: true,
		}
		close(remoteCh)

		ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
		defer cancel()
		_, _ = hostProv.EstablishHost(ctx, lend.DirectAttemptParams{
			Token:             bp.hostBoot.Token,
			Signaling:         bp.hostBoot.Signaling,
			SignalingCtx:      context.Background(),
			Ticket:            bp.hostBoot.Grant.Ticket,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DirectTimeout:     300 * time.Millisecond,
			CheckDeadline:     bp.leaseDL.Check,
			CtlCheckDeadline:  bp.ctlDL.Check,
		}, remoteCh)

		m := hostMetrics.Load()
		if m == nil {
			t.Fatal("expected host DirectAttemptMetrics")
		}
		if m.Accepted.IPv4Host != 6 {
			t.Fatalf("Accepted.IPv4Host = %d, want 6", m.Accepted.IPv4Host)
		}
		if m.Accepted.IPv4Srflx != 2 {
			t.Fatalf("Accepted.IPv4Srflx = %d, want 2 (Wave 1 IPv6 must not displace Wave 2 IPv4 srflx)", m.Accepted.IPv4Srflx)
		}
		if m.Accepted.IPv6Host != 0 {
			t.Fatalf("Accepted.IPv6Host = %d, want 0 when 6 IPv4 hosts + 2 reserved srflx fill 8-slot budget", m.Accepted.IPv6Host)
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
