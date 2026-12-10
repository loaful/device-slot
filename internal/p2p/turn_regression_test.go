package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"

	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
)

func buildXORIPv4Attr(t *testing.T, attrType stun.AttrType, ap netip.AddrPort) stun.RawAttribute {
	t.Helper()
	var val [8]byte
	val[0] = 0x00
	val[1] = 0x01 // IPv4
	binary.BigEndian.PutUint16(val[2:4], ap.Port()^0x2112)
	b4 := ap.Addr().As4()
	ipU32 := binary.BigEndian.Uint32(b4[:]) ^ 0x2112A442
	binary.BigEndian.PutUint32(val[4:8], ipU32)
	return stun.RawAttribute{Type: attrType, Length: 8, Value: val[:]}
}

func buildSTUNPacket(t *testing.T, msgType stun.MessageType, txID [stun.TransactionIDSize]byte, attrs ...stun.RawAttribute) []byte {
	t.Helper()
	m := new(stun.Message)
	m.Type = msgType
	m.TransactionID = txID
	m.WriteHeader()
	for _, a := range attrs {
		m.Add(a.Type, a.Value)
	}
	m.Encode()
	return append([]byte(nil), m.Raw...)
}

func newTestTURNFilteredNet(t *testing.T, ips ...string) (*FilteredNet, *net.UDPAddr) {
	t.Helper()
	var ifaces []*transport.Interface
	for i, ipStr := range ips {
		ifc := transport.NewInterface(net.Interface{
			Index: i + 1,
			MTU:   1500,
			Name:  "en" + string(rune('0'+i)),
			Flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast,
		})
		ifc.AddAddress(&net.IPNet{IP: net.ParseIP(ipStr), Mask: net.CIDRMask(24, 32)})
		ifaces = append(ifaces, ifc)
	}
	turnAddr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 50), Port: 3478}
	fn := NewFilteredNet(FilteredNetConfig{
		BaseNet:  &stubIfaceNet{ifaces: ifaces},
		TURNHost: "198.51.100.50",
		TURNPort: 3478,
	})
	if _, err := fn.ResolveUDPAddr("udp4", "198.51.100.50:3478"); err != nil {
		t.Fatalf("ResolveUDPAddr TURN: %v", err)
	}
	return fn, turnAddr
}

func TestTURNUnadvertisedAllocationCannotSendPeerChecks(t *testing.T) {
	// G4S1-F4: Only allocations explicitly flushed in Wave 1/2 are marked signaled.
	fn, turnAddr := newTestTURNFilteredNet(t, "10.0.0.1")
	defer fn.CloseAll()

	pc, err := fn.ListenPacket("udp4", "10.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	tc := pc.(*turnOuterPacketConn)

	allocA := netip.MustParseAddrPort("198.51.100.200:50100")
	allocOther := netip.MustParseAddrPort("198.51.100.200:50199")
	peer := netip.MustParseAddrPort("198.51.100.20:45000")

	var tx1 [stun.TransactionIDSize]byte
	tx1[0] = 1
	allocResp := buildSTUNPacket(t, stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse), tx1,
		buildXORIPv4Attr(t, stun.AttrXORRelayedAddress, allocA))
	if !tc.allowInbound(turnAddr, allocResp) {
		t.Fatal("Allocate Success Response rejected")
	}

	var tx2 [stun.TransactionIDSize]byte
	tx2[0] = 2
	permReq := buildSTUNPacket(t, stun.NewType(stun.MethodCreatePermission, stun.ClassRequest), tx2,
		buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
	if err := tc.checkOutboundPayload(permReq); !errors.Is(err, errRelayNotSignaled) {
		t.Fatalf("unsignaled CreatePermission err = %v, want errRelayNotSignaled", err)
	}

	// Signaling a DIFFERENT allocation must NOT unblock allocA.
	fn.MarkRelayAllocSignaled(allocOther)
	if err := tc.checkOutboundPayload(permReq); !errors.Is(err, errRelayNotSignaled) {
		t.Fatalf("CreatePermission after signaling unrelated alloc err = %v, want errRelayNotSignaled", err)
	}

	// Signaling allocA unblocks allocA.
	fn.MarkRelayAllocSignaled(allocA)
	if err := tc.checkOutboundPayload(permReq); err != nil {
		t.Fatalf("CreatePermission after signaling allocA err = %v, want nil", err)
	}
}

func TestTURNPinSelectedPairBlocksRelayedDataAndPinsExactAlloc(t *testing.T) {
	// G4S1-F5:
	// 1) Direct PinSelectedPair blocks relayed data on all turnConns while
	//    still allowing TURN Refresh (Lifetime=0 deallocation).
	// 2) PinSelectedRelayPair pins ONLY the matching allocation and rejects
	//    unknown allocations.
	t.Run("direct_pin_blocks_turn_relayed_data_allows_refresh", func(t *testing.T) {
		fn, turnAddr := newTestTURNFilteredNet(t, "10.0.0.1")
		defer fn.CloseAll()

		directConn, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatalf("ListenUDP: %v", err)
		}
		pc, err := fn.ListenPacket("udp4", "10.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		tc := pc.(*turnOuterPacketConn)

		allocA := netip.MustParseAddrPort("198.51.100.200:50200")
		peer := netip.MustParseAddrPort("198.51.100.20:45000")
		var tx [stun.TransactionIDSize]byte
		tx[0] = 10
		allocResp := buildSTUNPacket(t, stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse), tx,
			buildXORIPv4Attr(t, stun.AttrXORRelayedAddress, allocA))
		if !tc.allowInbound(turnAddr, allocResp) {
			t.Fatal("Allocate Success Response rejected")
		}
		fn.MarkRelayAllocSignaled(allocA)

		directLoc := directConn.LocalAddr().(*net.UDPAddr)
		directRem := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 45000}
		if _, ok := fn.PinSelectedPair(directLoc, directRem); !ok {
			t.Fatal("PinSelectedPair failed")
		}

		// Outbound SendIndication and CreatePermission must be blocked.
		sendInd := buildSTUNPacket(t, stun.NewType(stun.MethodSend, stun.ClassIndication), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
		if err := tc.checkOutboundPayload(sendInd); !errors.Is(err, errUnpinnedPeerWrite) {
			t.Fatalf("SendIndication after direct pin err = %v, want errUnpinnedPeerWrite", err)
		}
		permReq := buildSTUNPacket(t, stun.NewType(stun.MethodCreatePermission, stun.ClassRequest), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
		if err := tc.checkOutboundPayload(permReq); !errors.Is(err, errUnpinnedPeerWrite) {
			t.Fatalf("CreatePermission after direct pin err = %v, want errUnpinnedPeerWrite", err)
		}
		// Inbound DataIndication must be dropped.
		dataInd := buildSTUNPacket(t, stun.NewType(stun.MethodData, stun.ClassIndication), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
		if tc.allowInbound(turnAddr, dataInd) {
			t.Fatal("DataIndication allowed after direct pin, want dropped")
		}
		// Outbound Refresh (Lifetime=0 deallocation) MUST remain allowed.
		refreshReq := buildSTUNPacket(t, stun.NewType(stun.MethodRefresh, stun.ClassRequest), tx)
		if err := tc.checkOutboundPayload(refreshReq); err != nil {
			t.Fatalf("Refresh after direct pin err = %v, want nil", err)
		}
	})

	t.Run("relay_pin_matches_exact_allocation_and_peer", func(t *testing.T) {
		fn, turnAddr := newTestTURNFilteredNet(t, "10.0.0.1")
		defer fn.CloseAll()

		directConn, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 0})
		if err != nil {
			t.Fatalf("ListenUDP: %v", err)
		}
		pc, err := fn.ListenPacket("udp4", "10.0.0.1:0")
		if err != nil {
			t.Fatalf("ListenPacket: %v", err)
		}
		tc := pc.(*turnOuterPacketConn)

		allocA := netip.MustParseAddrPort("198.51.100.200:50201")
		allocWrong := netip.MustParseAddrPort("198.51.100.200:50202")
		peerOK := netip.MustParseAddrPort("198.51.100.20:45001")
		peerOther := netip.MustParseAddrPort("198.51.100.21:45002")

		var tx [stun.TransactionIDSize]byte
		tx[0] = 11
		allocResp := buildSTUNPacket(t, stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse), tx,
			buildXORIPv4Attr(t, stun.AttrXORRelayedAddress, allocA))
		if !tc.allowInbound(turnAddr, allocResp) {
			t.Fatal("Allocate Success Response rejected")
		}
		fn.MarkRelayAllocSignaled(allocA)

		// Wrong allocation must fail closed.
		if _, ok := fn.PinSelectedRelayPair(allocWrong, peerOK); ok {
			t.Fatal("PinSelectedRelayPair succeeded for unregistered allocation")
		}
		outer, ok := fn.PinSelectedRelayPair(allocA, peerOK)
		if !ok || outer != tc.inner {
			t.Fatalf("PinSelectedRelayPair(allocA) = (%v, %v), want exact tc.inner", outer, ok)
		}

		// Selected peer allowed, unpinned peer rejected (both outbound & inbound).
		sendOK := buildSTUNPacket(t, stun.NewType(stun.MethodSend, stun.ClassIndication), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peerOK))
		if err := tc.checkOutboundPayload(sendOK); err != nil {
			t.Fatalf("pinned peer SendIndication err = %v, want nil", err)
		}
		sendBad := buildSTUNPacket(t, stun.NewType(stun.MethodSend, stun.ClassIndication), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peerOther))
		if err := tc.checkOutboundPayload(sendBad); !errors.Is(err, errUnpinnedPeerWrite) {
			t.Fatalf("unpinned peer SendIndication err = %v, want errUnpinnedPeerWrite", err)
		}
		dataBad := buildSTUNPacket(t, stun.NewType(stun.MethodData, stun.ClassIndication), tx,
			buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peerOther))
		if tc.allowInbound(turnAddr, dataBad) {
			t.Fatal("unpinned peer DataIndication allowed, want dropped")
		}
		// Direct socket must block non-STUN (QUIC) datagrams after relay pin.
		if _, err := directConn.WriteTo([]byte{0xc0, 0x00, 0x00, 0x01}, &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 45001}); !errors.Is(err, errUnpinnedPeerWrite) {
			t.Fatalf("direct socket non-STUN write after relay pin err = %v, want errUnpinnedPeerWrite", err)
		}
	})
}

func TestTURNListenPacketCapAndInboundDataIndicationBudget(t *testing.T) {
	// G4S1-F7:
	// 1) Multi-interface owner caps TURN ListenPacket sockets to maxIPv4RelaySlots (1).
	// 2) Unpinned inbound DataIndication enforces owner.AdmitRemoteEndpoint budget.
	fn, turnAddr := newTestTURNFilteredNet(t, "10.0.0.1", "10.0.0.2")
	defer fn.CloseAll()

	pc1, err := fn.ListenPacket("udp4", "10.0.0.1:0")
	if err != nil {
		t.Fatalf("first ListenPacket: %v", err)
	}
	if _, err := fn.ListenPacket("udp4", "10.0.0.2:0"); !errors.Is(err, errForbiddenNetOp) {
		t.Fatalf("second ListenPacket err = %v, want errForbiddenNetOp (cap=1)", err)
	}

	tc := pc1.(*turnOuterPacketConn)
	fn.SetMaxRemoteEndpoints(1)
	fn.SetRemoteIPv4SrflxReserve(0)

	peer1 := netip.MustParseAddrPort("198.51.100.10:45001")
	peer2 := netip.MustParseAddrPort("198.51.100.11:45002")
	var tx [stun.TransactionIDSize]byte
	tx[0] = 20
	ind1 := buildSTUNPacket(t, stun.NewType(stun.MethodData, stun.ClassIndication), tx,
		buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer1))
	ind2 := buildSTUNPacket(t, stun.NewType(stun.MethodData, stun.ClassIndication), tx,
		buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer2))
	if !tc.allowInbound(turnAddr, ind1) {
		t.Fatal("first unpinned DataIndication peer1 should be admitted")
	}
	if tc.allowInbound(turnAddr, ind2) {
		t.Fatal("second unpinned DataIndication peer2 should be dropped by remote endpoint budget")
	}
}

func TestTURNCreatePermRetransmitCapAndAbortAllowsRefresh(t *testing.T) {
	// G4S1-F3: per-TxID CreatePermission retransmit cap fails promptly after
	// maxTURNCreatePermSends; AbortTURNPeerOps rejects peer ops while allowing Refresh.
	fn, turnAddr := newTestTURNFilteredNet(t, "10.0.0.1")
	defer fn.CloseAll()

	pc, err := fn.ListenPacket("udp4", "10.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	tc := pc.(*turnOuterPacketConn)
	allocA := netip.MustParseAddrPort("198.51.100.200:50300")
	peer := netip.MustParseAddrPort("198.51.100.20:45000")

	var txAlloc [stun.TransactionIDSize]byte
	txAlloc[0] = 30
	if !tc.allowInbound(turnAddr, buildSTUNPacket(t, stun.NewType(stun.MethodAllocate, stun.ClassSuccessResponse), txAlloc,
		buildXORIPv4Attr(t, stun.AttrXORRelayedAddress, allocA))) {
		t.Fatal("Allocate Success Response rejected")
	}
	fn.MarkRelayAllocSignaled(allocA)

	var txPerm [stun.TransactionIDSize]byte
	txPerm[0] = 31
	permReq := buildSTUNPacket(t, stun.NewType(stun.MethodCreatePermission, stun.ClassRequest), txPerm,
		buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
	for i := 1; i <= maxTURNCreatePermSends; i++ {
		if err := tc.checkOutboundPayload(permReq); err != nil {
			t.Fatalf("CreatePermission send %d/%d err = %v, want nil", i, maxTURNCreatePermSends, err)
		}
	}
	if err := tc.checkOutboundPayload(permReq); !errors.Is(err, errTURNCreatePermTimeout) {
		t.Fatalf("CreatePermission send past cap err = %v, want errTURNCreatePermTimeout", err)
	}

	fn.AbortTURNPeerOps()
	var txPerm2 [stun.TransactionIDSize]byte
	txPerm2[0] = 32
	permReq2 := buildSTUNPacket(t, stun.NewType(stun.MethodCreatePermission, stun.ClassRequest), txPerm2,
		buildXORIPv4Attr(t, stun.AttrXORPeerAddress, peer))
	if err := tc.checkOutboundPayload(permReq2); !errors.Is(err, errTURNPeerOpsAborted) {
		t.Fatalf("CreatePermission after AbortTURNPeerOps err = %v, want errTURNPeerOpsAborted", err)
	}
	refreshReq := buildSTUNPacket(t, stun.NewType(stun.MethodRefresh, stun.ClassRequest), txPerm2)
	if err := tc.checkOutboundPayload(refreshReq); err != nil {
		t.Fatalf("Refresh after AbortTURNPeerOps err = %v, want nil", err)
	}
}

func TestTURNDNSFailureDoesNotIncrementSTUNCounter(t *testing.T) {
	// G4S1-F10: TURN DNS refusals and lookup errors increment TURNDNSFailed /
	// TURNDNSRefused without polluting STUNDNSRefused.
	t.Run("denied_turn_ip", func(t *testing.T) {
		fn := NewFilteredNet(FilteredNetConfig{
			TURNHost: "turn.denied.test",
			TURNPort: 3478,
			LookupIP: func(_ context.Context, _ string, _ string) ([]net.IP, error) {
				return []net.IP{net.IPv4(198, 18, 0, 5)}, nil
			},
		})
		defer fn.CloseAll()
		if _, err := fn.ResolveUDPAddr("udp4", "turn.denied.test:3478"); err == nil {
			t.Fatal("expected denied TURN IP to fail")
		}
		if fn.TURNDNSRefused() != 1 || fn.TURNDNSFailed() != 1 {
			t.Fatalf("TURNDNSRefused=%d TURNDNSFailed=%d, want 1/1", fn.TURNDNSRefused(), fn.TURNDNSFailed())
		}
		if fn.STUNDNSRefused() != 0 {
			t.Fatalf("STUNDNSRefused=%d, want 0 on TURN-only denial", fn.STUNDNSRefused())
		}
	})

	t.Run("turn_dns_lookup_error", func(t *testing.T) {
		fn := NewFilteredNet(FilteredNetConfig{
			TURNHost: "turn.nxdomain.test",
			TURNPort: 3478,
			LookupIP: func(_ context.Context, _ string, _ string) ([]net.IP, error) {
				return nil, errors.New("no such host")
			},
		})
		defer fn.CloseAll()
		if _, err := fn.ResolveUDPAddr("udp4", "turn.nxdomain.test:3478"); err == nil {
			t.Fatal("expected TURN DNS lookup error to fail")
		}
		if fn.TURNDNSFailed() != 1 || fn.TURNDNSRefused() != 0 || fn.STUNDNSRefused() != 0 {
			t.Fatalf("TURNDNSFailed=%d TURNDNSRefused=%d STUNDNSRefused=%d, want 1/0/0",
				fn.TURNDNSFailed(), fn.TURNDNSRefused(), fn.STUNDNSRefused())
		}
	})
}
