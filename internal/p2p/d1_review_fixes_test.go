package p2p_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
)

// G2S1-F2: PinSelectedPair blocks all non-STUN datagrams on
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

	// 1. An outbound datagram that is no STUN on unpinned cA1 MUST fail: 0x80
	// begins a route frame, 0xC3 is neither.
	for _, first := range []byte{0x80, 0xBF, 0xC3} {
		if _, err := cA1.WriteTo(append([]byte{first}, make([]byte, 47)...), cC.LocalAddr()); err == nil {
			t.Fatalf("non-pinned socket cA1 sent a datagram beginning with %#x after PinSelectedPair", first)
		}
	}

	// 2. Inbound route frame on unpinned cA1 MUST be dropped, while a
	// valid STUN Binding Request arrives normally so ICE callbacks still work.
	stunMsg, err := stun.Build(stun.TransactionID, stun.BindingRequest, stun.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = cC.WriteTo(append([]byte{0x80}, make([]byte, 47)...), cA1.LocalAddr())
	_, _ = cC.WriteTo(stunMsg.Raw, cA1.LocalAddr())

	buf := make([]byte, 128)
	_ = cA1.SetReadDeadline(time.Now().Add(time.Second))
	n, src, err := cA1.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom STUN on cA1 failed: %v", err)
	}
	if !stun.IsMessage(buf[:n]) || src.String() != cC.LocalAddr().String() {
		t.Fatalf("expected STUN packet from cC after dropping the route frame, got len=%d src=%s", n, src)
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
