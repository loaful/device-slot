package p2p_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// runTestBootstrapRealWS pairs Caller and Host over a real loopback broker
// `/slot/v1/lend` WebSocket wrapped with lend.WSToNetConn (exact production
// signaling transport where SetReadDeadline kills the WebSocket).
func runTestBootstrapRealWS(
	t *testing.T,
	callerTransport, ownerTransport lend.TransportMode,
	callerSTUN, ownerSTUN bool,
) *bootstrapPair {
	t.Helper()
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
	brokerURL := ts.URL + "/slot"

	now := time.Now().UTC()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo ok", lend.CallerOfferOptions{
		Transport:    callerTransport,
		STUNDisabled: !callerSTUN,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Keep the WebSocket net.Conn lifetime bound to wsCtx (cleaned up on test exit).
	wsCtx, wsCancel := context.WithCancel(context.Background())
	t.Cleanup(wsCancel)

	bootCtx, bootCancel := context.WithTimeout(wsCtx, 10*time.Second)
	defer bootCancel()

	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	callerReady := make(chan error, 1)
	go func() {
		ws, derr := lend.DialLendCaller(bootCtx, sec, now, ts.Client())
		callerReady <- derr
		if derr != nil {
			cCh <- cRes{err: derr}
			return
		}
		conn := lend.WSToNetConn(wsCtx, ws)
		b, _, berr := offer.ServeBootstrapConnWithSignaling(bootCtx, conn, func() {
			_ = conn.Close()
			_ = ws.Close(websocket.StatusNormalClosure, "")
		})
		cCh <- cRes{boot: b, err: berr}
	}()
	if derr := <-callerReady; derr != nil {
		t.Fatalf("DialLendCaller: %v", derr)
	}

	inv := sec.Invitation()
	hWS, err := lend.DialLendHost(bootCtx, inv, []string{brokerURL}, now, ts.Client())
	if err != nil {
		t.Fatalf("DialLendHost: %v", err)
	}
	hConn := lend.WSToNetConn(wsCtx, hWS)
	t.Cleanup(func() {
		_ = hConn.Close()
		_ = hWS.Close(websocket.StatusNormalClosure, "")
	})

	var (
		hostPriv    ed25519.PrivateKey
		hostEphPriv *ecdh.PrivateKey
	)
	hBoot, hErr := lend.RunProviderBootstrapWithSignaling(bootCtx, hConn, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		oSTUN := ownerSTUN
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot:           "USB-WS-1",
			Serial:         "USB-WS-1",
			Executor:       "lend",
			LeaseID:        "sl-p2p-ws-01",
			Fence:          7,
			Rights:         lend.RightsDebug,
			TTL:            2 * time.Minute,
			IssuedAt:       time.Now().UTC(),
			OwnerTransport: ownerTransport,
			OwnerSTUN:      &oSTUN,
		})
		if gerr != nil {
			return lend.ProviderDecision{}, gerr
		}
		hostPriv = hp
		hostEphPriv = hep
		return lend.ProviderDecision{Grant: g}, nil
	})
	cr := <-cCh
	if hErr != nil || cr.err != nil {
		t.Fatalf("real WS bootstrap failed: caller=%v host=%v", cr.err, hErr)
	}

	var relayDials atomic.Int64
	rawDialer, err := lend.NewLendDataDialer(brokerURL, cr.boot.Grant.DataRouteID, ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	countingDialer := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		relayDials.Add(1)
		return rawDialer(dctx, leaseID, channel, role)
	}

	tk := cr.boot.Grant.Ticket
	exp := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	dl := tunnel.NewDualDeadline(tk.LeaseID, exp, 2*time.Minute, nil, nil)
	ctlDL := dl.WithGrace(tunnel.DefaultCtlTerminalGrace)

	t.Cleanup(func() {
		if cr.boot != nil && cr.boot.Signaling != nil {
			_ = cr.boot.Signaling.Close()
		}
		if hBoot != nil && hBoot.Signaling != nil {
			_ = hBoot.Signaling.Close()
		}
	})

	return &bootstrapPair{
		callerSecret: sec,
		callerBoot:   cr.boot,
		hostBoot:     hBoot,
		hostPriv:     hostPriv,
		hostEphPriv:  hostEphPriv,
		leaseDL:      dl,
		ctlDL:        ctlDL,
		brokerSrv:    bs,
		brokerURL:    brokerURL,
		dataDialer:   countingDialer,
		relayDials:   &relayDials,
	}
}

// G2S1-F1: Over a real coder/websocket + lend.WSToNetConn `/v1/lend` signaling
// connection, EstablishCaller MUST NOT cancel ReadMessage with a local read
// deadline (which terminates the WebSocket). Proves:
//
//	(a) LAN direct commits cleanly while Host's STUN Wave 2 is delayed 1.8 s
//	    without closing /v1/lend before Commit.
//	(b) ICE timeout while Host's STUN Wave 2 is delayed 1.8 s leaves /v1/lend
//	    open so Caller's SendChoose(relay) succeeds and both commit relay.
func TestRealWebSocketSignalingPreservedAcrossDirectAndFallback(t *testing.T) {
	t.Run("direct_lan_commits_with_delayed_host_wave2_over_real_websocket", func(t *testing.T) {
		bp := runTestBootstrapRealWS(t, lend.TransportAuto, lend.TransportAuto, true, true)
		router := newSimRouter(2 * time.Millisecond)
		defer router.Close()

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.96.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.96.0.2/24"))
		cProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		t0 := time.Now()
		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hProv,
				STUNURI:           "stun:198.51.100.99:3478", // blackholed -> Wave 2 delayed 1.8 s
				STUNGatherTimeout: 1800 * time.Millisecond,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if err != nil {
				t.Errorf("host negotiate over real WS: %v", err)
			}
			hCh <- r
		}()

		cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             cProv,
			STUNURI:            "stun:198.51.100.99:3478",
			STUNGatherTimeout:  1800 * time.Millisecond,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		elapsed := time.Since(t0)
		if err != nil {
			t.Fatalf("caller negotiate over real WS: %v", err)
		}
		defer cs.Close()
		hr := <-hCh
		if hr.Session == nil {
			t.Fatal("host session nil")
		}
		defer hr.Session.Close()

		if elapsed >= 1200*time.Millisecond {
			t.Fatalf("direct LAN over real WS blocked on Wave 2: elapsed=%s", elapsed)
		}
		if cs.Path() != tunnel.PathDirectLAN || hr.Session.Path() != tunnel.PathDirectLAN {
			t.Fatalf("paths caller=%q host=%q, want direct_lan", cs.Path(), hr.Session.Path())
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("relay dialed %d times, want 0", bp.relayDials.Load())
		}
	})

	t.Run("ice_timeout_with_delayed_host_wave2_preserves_websocket_for_relay_fallback", func(t *testing.T) {
		bp := runTestBootstrapRealWS(t, lend.TransportAuto, lend.TransportAuto, true, true)
		router := newSimRouter(0)
		defer router.Close()
		router.dropAll.Store(true) // 100% UDP dropped -> ICE timeout at 500 ms

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.97.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.97.0.2/24"))
		cProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hProv,
				STUNURI:           "stun:198.51.100.99:3478", // Wave 2 delayed 1.8 s (> DirectTimeout 500 ms!)
				STUNGatherTimeout: 1800 * time.Millisecond,
				DirectWaitCap:     5 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if err != nil {
				t.Errorf("host fallback over real WS: %v", err)
			}
			hCh <- r
		}()

		cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             cProv,
			DisableSTUN:        true,
			DirectTimeout:      500 * time.Millisecond,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("caller fallback over real WS failed (WebSocket killed?): %v", err)
		}
		defer cs.Close()
		hr := <-hCh
		if hr.Session == nil {
			t.Fatal("host fallback session nil")
		}
		defer hr.Session.Close()

		if cs.Path() != tunnel.PathRelay || hr.Session.Path() != tunnel.PathRelay {
			t.Fatalf("paths caller=%q host=%q, want relay", cs.Path(), hr.Session.Path())
		}
		if rep := cs.CloseReport(); rep.FallbackReason != tunnel.FallbackICETimeout {
			t.Fatalf("fallback reason = %q, want ice_timeout", rep.FallbackReason)
		}

		// Verify encrypted stream data flows over the fallback relay session.
		go func() {
			st, aerr := hr.Session.AcceptStream(ctx)
			if aerr == nil {
				defer st.Close()
				buf := make([]byte, 32)
				n, _ := st.Read(buf)
				_, _ = st.Write(buf[:n])
			}
		}()
		st, err := cs.OpenStream(ctx)
		if err != nil {
			t.Fatalf("OpenStream on fallback relay: %v", err)
		}
		_, _ = st.Write([]byte("ws-fallback-ok"))
		got := make([]byte, len("ws-fallback-ok"))
		if _, err := io.ReadFull(st, got); err != nil || string(got) != "ws-fallback-ok" {
			t.Fatalf("echo = %q err=%v", got, err)
		}
		_ = st.Close()
	})
}

// G2S1-F2: PinSelectedPair blocks all non-STUN (QUIC-shaped) datagrams on
// every OTHER opened socket while still delivering STUN checks so
// OnSelectedCandidatePairChange can fire and abort on a real endpoint switch.
func TestPinSelectedPairBlocksNonSTUNOnOtherSockets(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()

	netA := newSimEndpointNet(router,
		makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.98.0.1/24"),
		makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "10.98.1.1/24"),
	)
	netB := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.98.0.2/24"))
	netC := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.98.1.2/24"))

	fnA := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: netA})
	defer fnA.CloseAll()

	cA0, err := fnA.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 98, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	cA1, err := fnA.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 98, 1, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	cB, err := netB.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 98, 0, 2), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cB.Close()
	cC, err := netC.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 98, 1, 2), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cC.Close()

	if _, ok := fnA.PinSelectedPair(cA0.LocalAddr().(*net.UDPAddr), cB.LocalAddr().(*net.UDPAddr)); !ok {
		t.Fatal("PinSelectedPair(cA0, cB) failed")
	}

	// 1. Outbound QUIC-shaped (non-STUN) datagram on unpinned cA1 MUST fail.
	quicPkt := make([]byte, 48)
	quicPkt[0] = 0xC3 // QUIC long header (MSBs 11 != 00)
	if _, err := cA1.WriteTo(quicPkt, cC.LocalAddr()); err == nil {
		t.Fatal("non-pinned socket cA1 allowed outbound QUIC datagram after PinSelectedPair")
	}

	// 2. Inbound QUIC-shaped datagram on unpinned cA1 MUST be dropped, while a
	// valid STUN Binding Request arrives normally so ICE callbacks still work.
	stunMsg, err := stun.Build(stun.TransactionID, stun.BindingRequest, stun.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cC.WriteTo(quicPkt, cA1.LocalAddr())
	_, _ = cC.WriteTo(stunMsg.Raw, cA1.LocalAddr())

	buf := make([]byte, 128)
	_ = cA1.SetReadDeadline(time.Now().Add(time.Second))
	n, src, err := cA1.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom STUN on cA1 failed: %v", err)
	}
	if !stun.IsMessage(buf[:n]) || src.String() != cC.LocalAddr().String() {
		t.Fatalf("expected STUN packet from cC after dropping QUIC packet, got len=%d src=%s", n, src)
	}
}

// G2S1-F3: Shared remote-endpoint budget in FilteredNet bounds total remote
// endpoints (signaled + inbound STUN prflx) to <= 8 so local*remote pairs stay
// <= 64 even under >8 distinct prflx senders, while reusing an existing slot on
// prflx -> srflx upgrade at the exact same ip:port.
func TestSharedRemoteEndpointBudgetCapsPrflxPairsAt64(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()

	var simIfaces []*transport.Interface
	for i := 1; i <= 8; i++ {
		simIfaces = append(simIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.99.%d.1/24", i)))
	}
	fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{BaseNet: newSimEndpointNet(router, simIfaces...)})
	defer fn.CloseAll()
	fn.SetMaxRemoteEndpoints(lend.MaxCandidatesPerSide)

	agent, err := ice.NewAgentWithOptions(
		ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
		ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
		ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost}),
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

	gathered := make(chan struct{})
	_ = agent.OnCandidate(func(c ice.Candidate) {
		if c == nil {
			close(gathered)
		}
	})
	if err := agent.GatherCandidates(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-gathered:
	case <-time.After(3 * time.Second):
		t.Fatal("gather timed out")
	}

	locals, err := agent.GetLocalCandidates()
	if err != nil || len(locals) != 8 {
		t.Fatalf("expected 8 local candidates, got %d (err=%v)", len(locals), err)
	}
	target := &net.UDPAddr{IP: net.ParseIP(locals[0].Address()), Port: locals[0].Port()}
	lUfrag, lPwd, err := agent.GetLocalUserCredentials()
	if err != nil {
		t.Fatal(err)
	}

	// Start agent.Accept in background so pion processes inbound STUN checks and
	// creates prflx remote candidates for every unblocked sender.
	acceptCtx, cancelAccept := context.WithCancel(context.Background())
	defer cancelAccept()
	go func() { _, _ = agent.Accept(acceptCtx, "remufrag", "rempassword1234567890") }()
	time.Sleep(50 * time.Millisecond)

	// Flood valid authenticated STUN Binding Requests from 15 distinct remote
	// endpoints. FilteredNet MUST cap admitted endpoints at 8!
	var senders []*simUDPConn
	for i := 1; i <= 15; i++ {
		s, berr := router.bind(net.IPv4(198, 51, 100, byte(10+i)))
		if berr != nil {
			t.Fatal(berr)
		}
		defer s.Close()
		senders = append(senders, s)
		msg, merr := stun.Build(
			stun.BindingRequest,
			stun.TransactionID,
			stun.NewUsername(lUfrag+":remufrag"),
			ice.AttrControlling(uint64(100+i)),
			ice.PriorityAttr(1853824767),
			stun.NewShortTermIntegrity(lPwd),
			stun.Fingerprint,
		)
		if merr != nil {
			t.Fatal(merr)
		}
		_, _ = s.WriteToUDP(msg.Raw, target)
	}
	time.Sleep(250 * time.Millisecond)

	remotes, err := agent.GetRemoteCandidates()
	if err != nil {
		t.Fatal(err)
	}
	pairs := len(locals) * len(remotes)
	t.Logf("prflx flood result: locals=%d remotes=%d pairs=%d admitted=%d", len(locals), len(remotes), pairs, fn.AdmittedRemoteEndpointCount())
	if len(remotes) > lend.MaxCandidatesPerSide {
		t.Fatalf("agent learned %d remote candidates (> cap %d)", len(remotes), lend.MaxCandidatesPerSide)
	}
	if pairs > lend.MaxCandidatePairs {
		t.Fatalf("total pairs = %d (> cap %d)", pairs, lend.MaxCandidatePairs)
	}
	if len(remotes) == 0 {
		t.Fatal("expected at least 1 admitted prflx candidate")
	}

	// Verify slot reuse: an already-admitted prflx endpoint can still be
	// upgraded by srflx at the exact same ip:port even when all 8 slots are full!
	firstRem := remotes[0]
	firstAddr := netip.MustParseAddr(firstRem.Address())
	firstAP := netip.AddrPortFrom(firstAddr, uint16(firstRem.Port()))
	if !fn.AdmitRemoteEndpoint(firstAP) {
		t.Fatalf("expected AdmitRemoteEndpoint to reuse slot for existing prflx endpoint %s", firstAP)
	}
	// While a brand-new 16th endpoint MUST be rejected!
	if fn.AdmitRemoteEndpoint(netip.MustParseAddrPort("203.0.113.250:55555")) {
		t.Fatal("expected 16th remote endpoint to be rejected once 8-slot budget is full")
	}
}

// G2S1-F4: On a multi-homed host, Wave 2 waits within STUNGatherTimeout for a
// second distinct-egress srflx arriving at ~200 ms (not truncated at 50 ms)
// and advertises both distinct-egress srflx candidates in Wave 2.
func TestWave2IncludesSecondDistinctEgressSrflxArrivingAt200ms(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()

	// Caller has 2 interfaces: en0 (fast STUN -> 203.0.113.1) and en1 (200 ms STUN -> 203.0.113.2).
	cNet := newSimEndpointNet(router,
		makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.101.1.1/24"),
		makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "10.101.2.1/24"),
	)
	hNet := newSimEndpointNet(router,
		makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.101.1.2/24"),
	)
	stunBase := newSimEndpointNet(router, makeSimIface(99, "en99", net.FlagUp|net.FlagBroadcast, "198.51.100.66/24"))
	stunSock, err := stunBase.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 66), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	stunPort := stunSock.LocalAddr().(*net.UDPAddr).Port
	t.Cleanup(func() { _ = stunSock.Close() })

	// Custom per-interface delayed STUN responder: en0 replies immediately; en1 replies after 200 ms.
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, rerr := stunSock.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			var req stun.Message
			req.Raw = append([]byte(nil), buf[:n]...)
			if derr := req.Decode(); derr != nil || req.Type != stun.BindingRequest {
				continue
			}
			txID := req.TransactionID
			peer := &net.UDPAddr{IP: append(net.IP(nil), from.IP...), Port: from.Port}
			go func() {
				ip4 := peer.IP.To4()
				var mapped net.IP
				if ip4 != nil && ip4[2] == 2 {
					time.Sleep(200 * time.Millisecond)
					mapped = net.IPv4(203, 0, 113, 2)
				} else {
					mapped = net.IPv4(203, 0, 113, 1)
				}
				resp, berr := stun.Build(
					stun.NewTransactionIDSetter(txID),
					stun.BindingSuccess,
					&stun.XORMappedAddress{IP: mapped, Port: peer.Port},
					stun.Fingerprint,
				)
				if berr == nil {
					_, _ = stunSock.WriteToUDP(resp.Raw, peer)
				}
			}()
		}
	}()

	// Block direct UDP between Caller and Host for 600 ms so Caller stays in
	// negotiation long enough to emit Wave 2 (without ending at 30 ms on LAN).
	blockIP := "10.101.1.2"
	router.dropFromIP.Store(&blockIP)
	go func() {
		time.Sleep(550 * time.Millisecond)
		router.dropFromIP.Store(nil)
	}()

	wave2Ch := make(chan lend.PathCandidates, 1)
	releaseCh := make(chan struct{})
	close(releaseCh)

	cProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = cNet
		return p2p.NewFilteredNet(cfg)
	}}
	hInner := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = hNet
		return p2p.NewFilteredNet(cfg)
	}}
	hProv := &wave2HoldingProvider{
		inner:     hInner,
		releaseCh: releaseCh,
		onWave2: func(w lend.PathCandidates) {
			select {
			case wave2Ch <- w:
			default:
			}
		},
	}

	stunURI := fmt.Sprintf("stun:198.51.100.66:%d", stunPort)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, nerr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hProv,
			STUNURI:           stunURI,
			STUNGatherTimeout: 1 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if nerr != nil {
			t.Errorf("host negotiate: %v", nerr)
		}
		hCh <- r
	}()

	cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             cProv,
		STUNURI:            stunURI,
		STUNGatherTimeout:  1 * time.Second,
		DirectTimeout:      5 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller negotiate: %v", err)
	}
	defer cs.Close()
	hr := <-hCh
	if hr.Session != nil {
		defer hr.Session.Close()
	}

	select {
	case w2 := <-wave2Ch:
		if len(w2.Candidates) != 2 {
			t.Fatalf("Wave 2 srflx count = %d (%v), want 2 distinct-egress srflx candidates", len(w2.Candidates), w2.Candidates)
		}
		joined := strings.Join(w2.Candidates, "\n")
		if !strings.Contains(joined, "203.0.113.1") || !strings.Contains(joined, "203.0.113.2") {
			t.Fatalf("Wave 2 missing expected distinct egresses: %v", w2.Candidates)
		}
		for _, line := range w2.Candidates {
			if !strings.Contains(line, "raddr 0.0.0.0 rport 9") {
				t.Fatalf("Wave 2 srflx did not mask related address: %q", line)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe Wave 2 from multi-homed Caller")
	}
}

// G2S1-F5: FilteredNet STUN DNS binds to the attempt context (prompt cancel)
// and retains all filtered allowed answers so subsequent calls rotate across them.
func TestFilteredNetSTUNDNSContextCancelAndMultipleAllowedAnswers(t *testing.T) {
	t.Run("context_cancellation_aborts_blocked_stun_dns_promptly", func(t *testing.T) {
		dnsCtx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			Context:           dnsCtx,
			STUNHost:          "stun.slow.test",
			STUNPort:          3478,
			STUNGatherTimeout: 5 * time.Second,
			LookupIP: func(ctx context.Context, _, _ string) ([]net.IP, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		})
		defer fn.CloseAll()

		errCh := make(chan error, 1)
		t0 := time.Now()
		go func() {
			_, err := fn.ResolveUDPAddr("udp4", "stun.slow.test:3478")
			errCh <- err
		}()
		<-started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ResolveUDPAddr err = %v, want context.Canceled", err)
			}
			if elapsed := time.Since(t0); elapsed > 500*time.Millisecond {
				t.Fatalf("blocked STUN DNS took %s to abort after cancel, want <500ms", elapsed)
			}
		case <-time.After(time.Second):
			t.Fatal("ResolveUDPAddr did not abort promptly on context cancellation")
		}
	})

	t.Run("retains_and_rotates_multiple_allowed_answers", func(t *testing.T) {
		var lookupCalls atomic.Int64
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			STUNHost: "stun.multi.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				lookupCalls.Add(1)
				return []net.IP{
					net.IPv4(198, 18, 0, 42),
					net.IPv4(198, 51, 100, 77),
					net.IPv4(203, 0, 113, 88),
				}, nil
			},
		})
		defer fn.CloseAll()

		u1, err := fn.ResolveUDPAddr("udp4", "stun.multi.test:3478")
		if err != nil {
			t.Fatalf("1st ResolveUDPAddr: %v", err)
		}
		u2, err := fn.ResolveUDPAddr("udp4", "stun.multi.test:3478")
		if err != nil {
			t.Fatalf("2nd ResolveUDPAddr: %v", err)
		}
		if u1.IP.String() != "198.51.100.77" || u2.IP.String() != "203.0.113.88" {
			t.Fatalf("ResolveUDPAddr sequence = (%s, %s), want (198.51.100.77, 203.0.113.88)", u1.IP, u2.IP)
		}
		if lookupCalls.Load() != 1 {
			t.Fatalf("LookupIP called %d times, want 1 (reusing retained allowed list)", lookupCalls.Load())
		}
	})
}

// G2S1-F6: Post-Wave-1 signaling loss aborts direct negotiation instead of
// misclassifying as fallback-eligible ice_timeout and dialing relay.
func TestPostWave1SignalingFailureAbortsWithoutRelayFallback(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	router := newSimRouter(0)
	defer router.Close()
	router.dropAll.Store(true) // ICE cannot complete

	cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.102.0.1/24"))
	hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.102.0.2/24"))
	cProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = cNet
		return p2p.NewFilteredNet(cfg)
	}}
	hProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = hNet
		return p2p.NewFilteredNet(cfg)
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Allow Wave 1 (Complete: false, STUN blackholed for 3 s) to exchange, then
	// kill /v1/lend at 200 ms (well before DirectTimeout = 2.5 s!).
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = bp.hostBoot.Signaling.Close()
	}()

	hDone := make(chan struct{})
	go func() {
		defer close(hDone)
		_, _ = lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hProv,
			STUNURI:           "stun:198.51.100.99:3478",
			STUNGatherTimeout: 3 * time.Second,
			DirectWaitCap:     5 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
	}()

	t0 := time.Now()
	_, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             cProv,
		STUNURI:            "stun:198.51.100.99:3478",
		STUNGatherTimeout:  3 * time.Second,
		DirectTimeout:      2500 * time.Millisecond,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	elapsed := time.Since(t0)
	<-hDone

	if err == nil {
		t.Fatal("expected post-Wave-1 signaling loss to abort Caller negotiation")
	}
	if _, isFB := lend.AsDirectFallbackError(err); isFB {
		t.Fatalf("post-Wave-1 signaling loss misclassified as DirectFallbackError: %v", err)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("post-Wave-1 signaling loss waited for ICE timeout instead of aborting promptly: elapsed=%s", elapsed)
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("post-Wave-1 signaling loss dialed relay %d times, want 0", bp.relayDials.Load())
	}
}
