package p2p_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

type bootstrapPair struct {
	callerSecret *lend.CallerSecret
	callerBoot   *lend.BootstrapResult
	hostBoot     *lend.BootstrapResult
	hostPriv     ed25519.PrivateKey
	hostEphPriv  *ecdh.PrivateKey
	leaseDL      *tunnel.DualDeadline
	ctlDL        *tunnel.DualDeadline
	brokerSrv    *broker.Server
	brokerURL    string
	dataDialer   tunnel.DataChannelDialer
	relayDials   *atomic.Int64
}

func runTestBootstrap(
	t *testing.T,
	callerTransport, ownerTransport lend.TransportMode,
	callerSTUN, ownerSTUN bool,
) (*bootstrapPair, error, error) {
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

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	go func() {
		b, _, berr := offer.ServeBootstrapConnWithSignaling(ctx, c1, func() { _ = c1.Close() })
		cCh <- cRes{boot: b, err: berr}
	}()

	var (
		hostPriv    ed25519.PrivateKey
		hostEphPriv *ecdh.PrivateKey
	)
	inv := sec.Invitation()
	hBoot, hErr := lend.RunProviderBootstrapWithSignaling(ctx, c2, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		if _, ierr := lend.IntersectTransport(req.Transport, ownerTransport); ierr != nil {
			return lend.ProviderDecision{
				Deny:       true,
				DenyCode:   envelope.CodeCapabilityUnsupported,
				DenyReason: envelope.As(ierr).Message,
			}, nil
		}
		oSTUN := ownerSTUN
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot:           "USB-P2P-1",
			Serial:         "USB-P2P-1",
			Executor:       "lend",
			LeaseID:        "sl-p2p-test-01",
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
		_ = c1.Close()
		_ = c2.Close()
		return nil, cr.err, hErr
	}

	var relayDials atomic.Int64
	rawDialer, err := lend.NewLendDataDialer(brokerURL, cr.boot.Grant.DataRouteID, nil)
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
	}, nil, nil
}

// 1. Pre-Accept zero socket and zero STUN + structural GrantedPath gate.
func TestPreGrantZeroSocketAndZeroSTUN(t *testing.T) {
	var netsCreated atomic.Int64
	prov := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			netsCreated.Add(1)
			cfg.BaseNet = &loopbackTestNet{}
			return p2p.NewFilteredNet(cfg)
		},
	}

	// Zero-value GrantedPath (unauthenticated / pre-Accept) MUST fail closed
	// before creating FilteredNet or opening any UDP socket or DNS lookup.
	_, err := prov.EstablishCaller(context.Background(), lend.DirectAttemptParams{
		Token:     lend.GrantedPath{},
		Signaling: &lend.SignalingConn{},
		Ticket:    &tunnel.Ticket{LeaseID: "sl-fake", Fence: 1},
		STUNURI:   lend.DefaultSTUNURI,
	})
	if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("EstablishCaller with empty GrantedPath = %v, want approval_binding_failed", err)
	}
	if netsCreated.Load() != 0 {
		t.Fatalf("FilteredNet created %d times before Grant/Accept, want 0", netsCreated.Load())
	}

	_, err = prov.EstablishHost(context.Background(), lend.DirectAttemptParams{
		Token:     lend.GrantedPath{},
		Signaling: &lend.SignalingConn{},
		Ticket:    &tunnel.Ticket{LeaseID: "sl-fake", Fence: 1},
		STUNURI:   lend.DefaultSTUNURI,
	}, make(chan lend.PathCandidates))
	if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("EstablishHost with empty GrantedPath = %v, want approval_binding_failed", err)
	}
	if netsCreated.Load() != 0 {
		t.Fatalf("FilteredNet created %d times before Grant/Accept, want 0", netsCreated.Load())
	}

	// The governor's interface digest is gated the same way (codex S3-5).
	if _, err := prov.LocalInterfaces(lend.GrantedPath{}); err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("LocalInterfaces with empty GrantedPath = %v, want approval_binding_failed", err)
	}
	if netsCreated.Load() != 0 {
		t.Fatalf("FilteredNet created %d times before Grant/Accept, want 0", netsCreated.Load())
	}

	// Also prove Deny during bootstrap creates zero FilteredNet / sockets / STUN.
	sec, err := lend.NewCallerSecret("https://broker.example.com/slot", 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, time.Minute, "", lend.CallerOfferOptions{
		Transport: lend.TransportAuto,
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	go func() { _, _, _ = offer.ServeBootstrapConn(context.Background(), c1) }()
	_, derr := lend.RunProviderBootstrap(context.Background(), c2, sec.Invitation(), lend.ProviderBootstrapOptions{}, func(_ context.Context, _ lend.Request) (lend.ProviderDecision, error) {
		return lend.ProviderDecision{Deny: true, DenyReason: "no"}, nil
	})
	if envelope.As(derr).Code != envelope.CodeLeaseNotApproved {
		t.Fatalf("deny err = %v, want lease_not_approved", derr)
	}
	if netsCreated.Load() != 0 {
		t.Fatalf("FilteredNet created %d times on Deny, want 0", netsCreated.Load())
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

// 3. Direct commit on loopback via injected test transport.Net (real OS 127.0.0.1:0 UDP sockets).
func TestDirectCommitOnLoopbackViaInjectedNet(t *testing.T) {
	bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
	}

	callerLB := &loopbackTestNet{}
	hostLB := &loopbackTestNet{}
	callerProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerLB
			return p2p.NewFilteredNet(cfg)
		},
	}
	hostProv := &p2p.Provider{
		AllowLoopbackForTest: true,
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostLB
			return p2p.NewFilteredNet(cfg)
		},
	}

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
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		hCh <- hOut{res: r, err: err}
	}()

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      5 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession(loopback direct): %v", err)
	}
	defer callerSess.Close()

	ho := <-hCh
	if ho.err != nil || ho.res.Session == nil {
		t.Fatalf("NegotiateHostSession(loopback direct): err=%v res=%+v", ho.err, ho.res)
	}
	hostSess := ho.res.Session
	defer hostSess.Close()

	if callerSess.Path() != tunnel.PathDirectLAN || hostSess.Path() != tunnel.PathDirectLAN {
		t.Fatalf("committed paths caller=%q host=%q, want direct_lan", callerSess.Path(), hostSess.Path())
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("relay data dialer was called %d times during direct commit, want 0", bp.relayDials.Load())
	}

	// Prove smux v2 half-close (CloseWrite -> EOF -> trailing "Success\n" reply, spec §2 E1.7).
	payload := make([]byte, 512*1024)
	_, _ = rand.Read(payload)
	wantHash := sha256.Sum256(payload)

	srvDone := make(chan error, 1)
	go func() {
		st, aerr := hostSess.AcceptStream(ctx)
		if aerr != nil {
			srvDone <- aerr
			return
		}
		defer st.Close()
		got, rerr := io.ReadAll(st)
		if rerr != nil {
			srvDone <- rerr
			return
		}
		if sha256.Sum256(got) != wantHash {
			srvDone <- errors.New("sha256 mismatch on direct bulk stream")
			return
		}
		_, werr := st.Write([]byte("Success\n"))
		srvDone <- werr
	}()

	st, err := callerSess.OpenStream(ctx)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if _, err := st.Write(payload); err != nil {
		t.Fatalf("Write bulk: %v", err)
	}
	if err := st.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	reply, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("ReadAll trailing reply after CloseWrite: %v", err)
	}
	_ = st.Close()
	if string(reply) != "Success\n" {
		t.Fatalf("trailing reply = %q, want Success\\n", reply)
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("server stream error: %v", err)
	}
}

// 4. Path label classification: routed VPN / utun pair reports direct_p2p (not direct_lan).
func TestDirectPathLabelP2POnRoutedVPN(t *testing.T) {
	bp, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap failed: caller=%v host=%v", cerr, herr)
	}
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()

	cNet := newSimEndpointNet(router, makeSimIface(1, "utun2", net.FlagUp|net.FlagPointToPoint, "100.64.10.1/32"))
	hNet := newSimEndpointNet(router, makeSimIface(1, "utun2", net.FlagUp|net.FlagPointToPoint, "100.64.10.2/32"))

	callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = cNet
		return p2p.NewFilteredNet(cfg)
	}}
	hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = hNet
		return p2p.NewFilteredNet(cfg)
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host negotiate: %v", err)
		}
		hCh <- r
	}()

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      5 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller negotiate: %v", err)
	}
	defer callerSess.Close()
	hostRes := <-hCh
	if hostRes.Session != nil {
		defer hostRes.Session.Close()
	}
	if callerSess.Path() != tunnel.PathDirectP2P || hostRes.Session.Path() != tunnel.PathDirectP2P {
		t.Fatalf("VPN paths caller=%q host=%q, want direct_p2p", callerSess.Path(), hostRes.Session.Path())
	}
}

// 5. Forced relay never constructs ICE on either side; direct vs relay conflict fails closed.
func TestForcedRelayZeroICESocketsAndConflictFailClosed(t *testing.T) {
	// Incompatible policies: direct vs relay fails closed with capability_unsupported.
	_, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportRelay, true, true)
	if envelope.As(cerr).Code != envelope.CodeCapabilityUnsupported || envelope.As(herr).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("direct vs relay conflict: caller=%v host=%v, want capability_unsupported on both", cerr, herr)
	}

	// Forced relay: zero ICE construction on both sides.
	bp, cerr, herr := runTestBootstrap(t, lend.TransportRelay, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap(relay): caller=%v host=%v", cerr, herr)
	}
	var iceCreated atomic.Int64
	guardProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			iceCreated.Add(1)
			return p2p.NewFilteredNet(cfg)
		},
	}
	if _, err := guardProv.LocalInterfaces(bp.callerBoot.Token); err == nil || envelope.As(err).Code != envelope.CodeGuardRefused {
		t.Fatalf("LocalInterfaces under forced relay = %v, want guard_refused", err)
	}
	if iceCreated.Load() != 0 {
		t.Fatalf("forced relay enumerated interfaces (%d FilteredNets)", iceCreated.Load())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            guardProv,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host relay negotiate: %v", err)
		}
		hCh <- r
	}()

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             guardProv,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller relay negotiate: %v", err)
	}
	defer callerSess.Close()
	hostRes := <-hCh
	if hostRes.Session != nil {
		defer hostRes.Session.Close()
	}

	if iceCreated.Load() != 0 {
		t.Fatalf("forced relay constructed ICE %d times, want 0", iceCreated.Load())
	}
	if callerSess.Path() != tunnel.PathRelay || hostRes.Session.Path() != tunnel.PathRelay {
		t.Fatalf("paths caller=%q host=%q, want relay", callerSess.Path(), hostRes.Session.Path())
	}
	if rep := callerSess.CloseReport(); rep.FallbackReason != tunnel.FallbackForcedRelay {
		t.Fatalf("FallbackReason = %q, want forced_relay", rep.FallbackReason)
	}
}

// 6. Auto falling back to relay when UDP is dropped; forced direct fails closed.
func TestAutoFallbackToRelayWhenUDPDropped(t *testing.T) {
	bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	router := newSimRouter(0)
	defer router.Close()
	router.dropAll.Store(true) // 100% UDP dropped

	cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.20.0.1/24"))
	hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.20.0.2/24"))
	callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = cNet
		return p2p.NewFilteredNet(cfg)
	}}
	hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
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
			Direct:            hostProv,
			DirectWaitCap:     5 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host fallback negotiate: %v", err)
		}
		hCh <- r
	}()

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      600 * time.Millisecond,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller auto fallback failed: %v", err)
	}
	defer callerSess.Close()
	hostRes := <-hCh
	if hostRes.Session != nil {
		defer hostRes.Session.Close()
	}

	if callerSess.Path() != tunnel.PathRelay || hostRes.Session.Path() != tunnel.PathRelay {
		t.Fatalf("fallback paths caller=%q host=%q, want relay", callerSess.Path(), hostRes.Session.Path())
	}
	if rep := callerSess.CloseReport(); rep.FallbackReason != tunnel.FallbackICETimeout {
		t.Fatalf("fallback reason = %q, want ice_timeout", rep.FallbackReason)
	}
	if bp.relayDials.Load() == 0 {
		t.Fatal("expected relay dial after UDP drop fallback")
	}

	// Verify data actually flows over the committed relay session.
	go func() {
		st, aerr := hostRes.Session.AcceptStream(ctx)
		if aerr == nil {
			defer st.Close()
			buf := make([]byte, 32)
			n, _ := st.Read(buf)
			_, _ = st.Write(buf[:n])
		}
	}()
	st, err := callerSess.OpenStream(ctx)
	if err != nil {
		t.Fatalf("OpenStream on fallback relay: %v", err)
	}
	_, _ = st.Write([]byte("hello-relay"))
	got := make([]byte, len("hello-relay"))
	if _, err := io.ReadFull(st, got); err != nil || string(got) != "hello-relay" {
		t.Fatalf("relay echo = %q err=%v", got, err)
	}
	_ = st.Close()

	// Now verify --transport direct fails closed without dialing relay when UDP is dropped.
	bpDirect, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap(direct): caller=%v host=%v", cerr, herr)
	}
	hDone := make(chan error, 1)
	go func() {
		_, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bpDirect.hostBoot,
			HostPriv:          bpDirect.hostPriv,
			HostEphPriv:       bpDirect.hostEphPriv,
			ExpectedCallerPub: bpDirect.callerSecret.CallerPub,
			DataDialer:        bpDirect.dataDialer,
			Direct:            hostProv,
			DirectWaitCap:     1200 * time.Millisecond,
			LeaseDL:           bpDirect.leaseDL,
			CtlDL:             bpDirect.ctlDL,
		})
		hDone <- err
	}()
	if _, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bpDirect.callerBoot,
		Secret:             bpDirect.callerSecret,
		DataDialer:         bpDirect.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      500 * time.Millisecond,
		LeaseDL:            bpDirect.leaseDL,
		CtlDL:              bpDirect.ctlDL,
	}); err == nil {
		t.Fatal("forced direct succeeded despite 100% UDP drop")
	}
	<-hDone
	if bpDirect.relayDials.Load() != 0 {
		t.Fatalf("forced direct dialed relay %d times, want 0", bpDirect.relayDials.Load())
	}
}

// 7. Aborts on lost /v1/lend before commit, lost CommitAck, and Provider local timeout (no timer fallback).
func TestAbortsOnLostSignalingAndLostCommitAckAndProviderNoTimerFallback(t *testing.T) {
	t.Run("lost_signaling_before_commit", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(0)
		defer router.Close()
		router.dropAll.Store(true)

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.30.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.30.0.2/24"))
		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Drop /v1/lend 150ms into negotiation before Commit or path_choose.
		go func() {
			time.Sleep(150 * time.Millisecond)
			_ = bp.callerBoot.Signaling.Close()
			_ = bp.hostBoot.Signaling.Close()
		}()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, _ := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				DirectWaitCap:     5 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hCh <- r
		}()

		_, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      600 * time.Millisecond,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err == nil {
			t.Fatal("caller succeeded despite /v1/lend loss before commit")
		}
		hRes := <-hCh
		if hRes.Session != nil {
			_ = hRes.Session.Close()
			t.Fatal("host activated despite /v1/lend loss before commit")
		}
		if hRes.Cause != tunnel.CausePathNegotiationLost {
			t.Fatalf("host cause = %q, want path_negotiation_lost", hRes.Cause)
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("lost /v1/lend dialed relay %d times, want 0", bp.relayDials.Load())
		}
	})

	t.Run("lost_commit_ack_aborts_never_switches_path", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(2 * time.Millisecond)
		defer router.Close()

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.31.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.31.0.2/24"))
		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// True rule-3 lost-CommitAck test (G3-A13): Host actually receives and
		// accepts Commit, then Host->Caller UDP is dropped right before
		// CommitAck can reach Caller. Host commits; Caller never gets Ack and
		// MUST abort with zero relay dials.
		var hostCommitted atomic.Bool
		hostIP := "10.31.0.2"
		hDone := make(chan struct{})
		go func() {
			defer close(hDone)
			r, _ := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				DirectWaitCap:     2 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
				OnHostCommit: func(_ tunnel.PathKind, _ uint64) error {
					hostCommitted.Store(true)
					router.dropFromIP.Store(&hostIP)
					return nil
				},
			})
			if r.Session != nil {
				_ = r.Session.Close()
			}
		}()

		_, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      2 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err == nil {
			t.Fatal("caller unexpectedly succeeded with lost CommitAck")
		}
		<-hDone
		if !hostCommitted.Load() {
			t.Fatal("host did not receive and commit before CommitAck drop")
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("lost CommitAck switched to relay (%d dials), want 0 (spec §4 rule 3)", bp.relayDials.Load())
		}
	})

	t.Run("provider_local_timeout_aborts_never_switches_to_relay", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(0)
		defer router.Close()
		router.dropAll.Store(true)

		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.32.0.2/24"))
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Caller never sends path_choose; Provider's local DirectWaitCap expires -> MUST abort, NEVER dial relay!
		res, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			DirectWaitCap:     300 * time.Millisecond,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err == nil || res.Session != nil {
			t.Fatalf("host did not abort on local timeout: res=%+v err=%v", res, err)
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("provider dialed relay on local timer (%d dials), want 0 (spec §4 rule 2)", bp.relayDials.Load())
		}
	})
}

// 8. Refused QUIC TLS pin or fence mismatch NEVER falls back to relay in auto mode (spec §4 rule 4).
func TestRefusedPinOrFenceMismatchNeverFallsBackToRelay(t *testing.T) {
	t.Run("quic_tls_pin_mismatch_never_falls_back", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(2 * time.Millisecond)
		defer router.Close()

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.40.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.40.0.2/24"))

		// Host presents a rogue Ed25519 key NOT matching Ticket.HostPubKey (Hsk)!
		_, roguePriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		rogueTLS, err := lend.DirectServerTLSConfig(roguePriv, bp.callerSecret.CallerPub, time.Now())
		if err != nil {
			t.Fatal(err)
		}

		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = hNet
				return p2p.NewFilteredNet(cfg)
			},
			DirectTLSConfigOverride: func(role string, _ *tls.Config) *tls.Config {
				return rogueTLS
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		hDone := make(chan error, 1)
		go func() {
			_, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				DirectWaitCap:     5 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hDone <- err
		}()

		_, err = lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err == nil || envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("pin mismatch err = %v, want approval_binding_failed", err)
		}
		<-hDone
		if bp.relayDials.Load() != 0 {
			t.Fatalf("QUIC pin mismatch fell back to relay (%d dials), want 0", bp.relayDials.Load())
		}
	})

	t.Run("fence_mismatch_never_falls_back", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(2 * time.Millisecond)
		defer router.Close()

		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.41.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.41.0.2/24"))

		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		fenceErr := envelope.New(envelope.CodeFenceMismatch, "simulated fence mismatch on host")
		hDone := make(chan error, 1)
		go func() {
			_, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				DirectWaitCap:     5 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
				CheckFence:        func(string, uint64) error { return fenceErr },
				CtlCheckFence:     func(string, uint64) error { return fenceErr },
			})
			hDone <- err
		}()

		// Caller's direct handshake fails when host rejects fence; wait — host
		// closes QUIC stream immediately on fence mismatch and aborts /v1/lend
		// (never accepting path_choose). Verify BOTH fail and zero relay dials occur!
		_, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      3 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err == nil {
			t.Fatal("caller succeeded despite host fence mismatch")
		}
		hErr := <-hDone
		if envelope.As(hErr).Code != envelope.CodeFenceMismatch {
			t.Fatalf("host err = %v, want fence_mismatch", hErr)
		}
		if bp.relayDials.Load() != 0 {
			t.Fatalf("fence mismatch caused relay dial (%d dials), want 0", bp.relayDials.Load())
		}
	})
}

// 9. Spec §9 C1 + DONE WHEN 4: Direct bulk + concurrent shell under deterministic
// single-datagram loss AND burst loss at 100 ms RTT with shell p95 <= 1 s.
func TestDirectBulkPlusConcurrentShellUnderLossAndBurstAt100msRTT(t *testing.T) {
	bp, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	// 50 ms each way == 100 ms RTT; deterministic single-datagram loss (1 in 90)
	// + deterministic 3-datagram burst loss (every 280 packets) on data packets.
	router := newSimRouter(50 * time.Millisecond)
	defer router.Close()
	router.singleLossEvery = 90
	router.burstEvery = 280
	router.burstLen = 3
	router.minLossBytes = 200

	cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.50.0.1/24"))
	hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.50.0.2/24"))

	callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = cNet
		return p2p.NewFilteredNet(cfg)
	}}
	hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
		cfg.BaseNet = hNet
		return p2p.NewFilteredNet(cfg)
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host negotiate: %v", err)
		}
		hCh <- r
	}()

	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      10 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller negotiate at 100ms RTT: %v", err)
	}
	defer callerSess.Close()
	hostRes := <-hCh
	if hostRes.Session == nil {
		t.Fatal("host session nil")
	}
	hostSess := hostRes.Session
	defer hostSess.Close()

	// Host echo/bulk dispatcher: 1-byte op ('B' = bulk hash + OKAY, 'S' = shell echo).
	bulkData := make([]byte, 2*1024*1024) // 2 MiB bulk stream in 65,544 B chunks
	_, _ = rand.Read(bulkData)
	wantHash := sha256.Sum256(bulkData)

	var srvWG sync.WaitGroup
	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	srvWG.Add(1)
	go func() {
		defer srvWG.Done()
		for {
			st, aerr := hostSess.AcceptStream(srvCtx)
			if aerr != nil {
				return
			}
			srvWG.Add(1)
			go func(s tunnel.Stream) {
				defer srvWG.Done()
				defer s.Close()
				var op [1]byte
				if _, rerr := io.ReadFull(s, op[:]); rerr != nil {
					return
				}
				switch op[0] {
				case 'B':
					h := sha256.New()
					if _, cerr := io.Copy(h, s); cerr != nil {
						return
					}
					if bytes.Equal(h.Sum(nil), wantHash[:]) {
						_, _ = s.Write([]byte("OKAY"))
					} else {
						_, _ = s.Write([]byte("FAIL"))
					}
				case 'S':
					buf := make([]byte, 64)
					n, rerr := s.Read(buf)
					if rerr != nil && n == 0 {
						return
					}
					_, _ = s.Write(buf[:n])
				}
			}(st)
		}
	}()

	// Launch concurrent bulk upload stream and track drops specifically during bulk+shell flight (G3-A13).
	dropsBeforeBulk := router.packetsDrp.Load()
	bulkErrCh := make(chan error, 1)
	go func() {
		st, oerr := callerSess.OpenStream(ctx)
		if oerr != nil {
			bulkErrCh <- oerr
			return
		}
		defer st.Close()
		if _, werr := st.Write([]byte{'B'}); werr != nil {
			bulkErrCh <- werr
			return
		}
		const chunk = 65544
		for off := 0; off < len(bulkData); off += chunk {
			end := min(off+chunk, len(bulkData))
			if _, werr := st.Write(bulkData[off:end]); werr != nil {
				bulkErrCh <- werr
				return
			}
		}
		if cerr := st.CloseWrite(); cerr != nil {
			bulkErrCh <- cerr
			return
		}
		resp, rerr := io.ReadAll(st)
		if rerr != nil {
			bulkErrCh <- rerr
			return
		}
		if string(resp) != "OKAY" {
			bulkErrCh <- fmt.Errorf("bulk reply = %q, want OKAY", resp)
			return
		}
		bulkErrCh <- nil
	}()

	// Concurrently run 20 sequential shell probes and measure RTT of each.
	const numProbes = 20
	latencies := make([]time.Duration, 0, numProbes)
	for i := 0; i < numProbes; i++ {
		t0 := time.Now()
		st, oerr := callerSess.OpenStream(ctx)
		if oerr != nil {
			t.Fatalf("shell probe %d OpenStream: %v", i, oerr)
		}
		msg := fmt.Sprintf("Sprobe-%02d", i)
		if _, werr := st.Write([]byte(msg)); werr != nil {
			_ = st.Close()
			t.Fatalf("shell probe %d Write: %v", i, werr)
		}
		want := fmt.Sprintf("probe-%02d", i)
		got := make([]byte, len(want))
		if _, rerr := io.ReadFull(st, got); rerr != nil {
			_ = st.Close()
			t.Fatalf("shell probe %d Read: %v", i, rerr)
		}
		_ = st.Close()
		if string(got) != want {
			t.Fatalf("shell probe %d = %q, want %q", i, got, want)
		}
		latencies = append(latencies, time.Since(t0))
	}

	if berr := <-bulkErrCh; berr != nil {
		t.Fatalf("bulk stream failed under 100ms RTT + loss: %v", berr)
	}
	dropsDuringBulk := router.packetsDrp.Load() - dropsBeforeBulk
	cancelSrv()
	_ = callerSess.Close()
	_ = hostSess.Close()
	srvWG.Wait()

	dropped := router.packetsDrp.Load()
	sent := router.packetsTX.Load()
	if dropsDuringBulk < 10 {
		t.Fatalf("expected >=10 deterministic single+burst datagram drops during bulk+shell flight (during=%d total=%d sent=%d)", dropsDuringBulk, dropped, sent)
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95Idx := (len(latencies)*95+99)/100 - 1
	if p95Idx < 0 {
		p95Idx = 0
	}
	p95 := latencies[p95Idx]
	maxLat := latencies[len(latencies)-1]
	t.Logf("100ms RTT + loss+burst (sent=%d dropped=%d during_bulk=%d): shell p50=%s p95=%s max=%s", sent, dropped, dropsDuringBulk, p50, p95, maxLat)

	// Spec §9 C1 + DONE WHEN 4: shell p95 <= 1 s!
	if p95 > 1*time.Second {
		t.Fatalf("shell p95=%s exceeds 1s limit under 100ms RTT + deterministic loss + burst loss", p95)
	}
}

// 10. Spec §5.4 + G3-A2 regression: on DIRECT QUIC, a healthy reader paused
// longer than DataAckTimeout with 512 KiB in flight MUST NOT tear down, while
// an actual UDP blackhole MUST tear down with liveness_lost within the budget.
func TestDirectHealthyPausedReaderSurvivesAndBlackholeTearsDown(t *testing.T) {
	fastWD := tunnel.WatchdogConfig{
		CtlIdleTimeout:       120 * time.Millisecond,
		CtlAckTimeout:        250 * time.Millisecond,
		DataAckTimeout:       350 * time.Millisecond,
		DataRXReportInterval: 50 * time.Millisecond,
		TickInterval:         25 * time.Millisecond,
	}

	t.Run("healthy_paused_reader_survives_beyond_data_ack_timeout", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportDirect, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		callerProv := &p2p.Provider{
			AllowLoopbackForTest: true,
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = &loopbackTestNet{}
				return p2p.NewFilteredNet(cfg)
			},
		}
		hostProv := &p2p.Provider{
			AllowLoopbackForTest: true,
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = &loopbackTestNet{}
				return p2p.NewFilteredNet(cfg)
			},
		}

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
				Direct:            hostProv,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
				Watchdog:          fastWD,
			})
			if err != nil {
				t.Errorf("host negotiate: %v", err)
			}
			hCh <- r
		}()
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
			Watchdog:           fastWD,
		})
		if err != nil {
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()
		hostSess := (<-hCh).Session
		if hostSess == nil {
			t.Fatal("host session nil")
		}
		defer hostSess.Close()

		// Host accepts 4 concurrent streams and pauses reading on ALL 4 for >3x
		// DataAckTimeout while Caller writes 512 KiB on each (2 MiB total, far
		// above a single stream's 256 KiB InitialStreamReceiveWindow) — proving
		// connection-level QUIC flow control never starves direct-data or
		// direct-ctl (G3-A2).
		const numPaused = 4
		payloads := make([][]byte, numPaused)
		wantSums := make([][32]byte, numPaused)
		for i := 0; i < numPaused; i++ {
			payloads[i] = make([]byte, 512*1024)
			_, _ = rand.Read(payloads[i])
			payloads[i][0] = byte(i)
			wantSums[i] = sha256.Sum256(payloads[i])
		}

		hostStreamsCh := make(chan tunnel.Stream, numPaused)
		go func() {
			for i := 0; i < numPaused; i++ {
				st, aerr := hostSess.AcceptStream(ctx)
				if aerr != nil {
					return
				}
				hostStreamsCh <- st
			}
		}()

		callerStreams := make([]tunnel.Stream, numPaused)
		writeErrs := make(chan error, numPaused)
		for i := 0; i < numPaused; i++ {
			st, oerr := callerSess.OpenStream(ctx)
			if oerr != nil {
				t.Fatalf("OpenStream %d: %v", i, oerr)
			}
			callerStreams[i] = st
			defer st.Close()
			go func(idx int, s tunnel.Stream) {
				if _, werr := s.Write(payloads[idx]); werr != nil {
					writeErrs <- werr
					return
				}
				writeErrs <- s.CloseWrite()
			}(i, st)
		}

		hostStreams := make([]tunnel.Stream, numPaused)
		for i := 0; i < numPaused; i++ {
			hostStreams[i] = <-hostStreamsCh
			defer hostStreams[i].Close()
		}

		// Pause reading on ALL 4 streams for 1.2s (> 3x DataAckTimeout=350ms AND > 3x CtlIdle+CtlAck=370ms).
		select {
		case <-callerSess.Done():
			t.Fatalf("caller session tore down during %d healthy paused reads: %+v", numPaused, callerSess.CloseReport())
		case <-hostSess.Done():
			t.Fatalf("host session tore down during %d healthy paused reads: %+v", numPaused, hostSess.CloseReport())
		case <-time.After(1200 * time.Millisecond):
		}

		// Resume reading on all 4 streams: every 512 KiB payload must arrive intact!
		for i := 0; i < numPaused; i++ {
			got, rerr := io.ReadAll(hostStreams[i])
			if rerr != nil {
				t.Fatalf("host ReadAll stream %d after pause: %v", i, rerr)
			}
			if len(got) != len(payloads[0]) {
				t.Fatalf("stream %d len = %d, want %d", i, len(got), len(payloads[0]))
			}
			idx := int(got[0])
			if idx < 0 || idx >= numPaused || sha256.Sum256(got) != wantSums[idx] {
				t.Fatalf("payload mismatch on paused stream %d (idx=%d)", i, idx)
			}
		}
		for i := 0; i < numPaused; i++ {
			if werr := <-writeErrs; werr != nil {
				t.Fatalf("caller write %d after pause: %v", i, werr)
			}
		}
	})

	t.Run("udp_blackhole_tears_down_with_liveness_lost", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportDirect, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(2 * time.Millisecond)
		defer router.Close()
		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.60.0.1/24"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.60.0.2/24"))
		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, _ := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
				Watchdog:          fastWD,
			})
			hCh <- r
		}()
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
			Watchdog:           fastWD,
		})
		if err != nil {
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()
		hostSess := (<-hCh).Session
		if hostSess == nil {
			t.Fatal("host session nil")
		}
		defer hostSess.Close()

		// Blackhole all UDP packets and verify bounded liveness_lost teardown.
		router.dropAll.Store(true)
		t0 := time.Now()
		select {
		case <-callerSess.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("caller session did not tear down on UDP blackhole within 2s")
		}
		if rep := callerSess.CloseReport(); rep.Cause != tunnel.CauseLivenessLost {
			t.Fatalf("blackhole CloseReport.Cause = %q, want liveness_lost (%+v)", rep.Cause, rep)
		}
		t.Logf("UDP blackhole tore down in %s with liveness_lost", time.Since(t0))
	})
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

	t.Run("host_path_not_spoofed_by_caller_commit_and_epoch_must_be_1", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrap(t, lend.TransportDirect, lend.TransportDirect, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(0)
		defer router.Close()
		// Asymmetric topology: Caller thinks 10.80.0.0/16 is on-link (direct_lan),
		// Host is a point-to-point utun interface (direct_p2p).
		cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.80.1.1/16"))
		hNet := newSimEndpointNet(router, makeSimIface(1, "utun2", net.FlagUp|net.FlagPointToPoint, "10.80.2.2/32"))
		callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if err != nil {
				t.Errorf("host negotiate: %v", err)
			}
			hCh <- r
		}()
		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
			OnBeforeCommit: func(_ tunnel.PathKind, s *tunnel.Session) error {
				// First prove epoch != 1 is rejected (times out without ack).
				shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
				defer shortCancel()
				if err := s.SendCommit(shortCtx, tunnel.PathDirectLAN, 2); err == nil {
					return errors.New("host accepted commit with epoch=2")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()
		hostRes := <-hCh
		if hostRes.Session == nil {
			t.Fatal("host session nil")
		}
		defer hostRes.Session.Close()

		// Host MUST keep its own authoritative direct_p2p (never spoofed to direct_lan),
		// and Caller conservatively downgrades to direct_p2p from CommitAck.
		if hostRes.Session.Path() != tunnel.PathDirectP2P {
			t.Fatalf("host Path() = %q, want direct_p2p (caller must not spoof direct_lan)", hostRes.Session.Path())
		}
		if callerSess.Path() != tunnel.PathDirectP2P {
			t.Fatalf("caller Path() = %q, want direct_p2p after host CommitAck", callerSess.Path())
		}
	})
}
