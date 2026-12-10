package p2p

import (
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5"
	"github.com/quic-go/quic-go"
)

type stubIfaceNet struct {
	ifaces []*transport.Interface
}

func (s *stubIfaceNet) Interfaces() ([]*transport.Interface, error) { return s.ifaces, nil }
func (s *stubIfaceNet) InterfaceByIndex(int) (*transport.Interface, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) InterfaceByName(string) (*transport.Interface, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) ListenUDP(_ string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
}
func (s *stubIfaceNet) ListenPacket(string, string) (net.PacketConn, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) Dial(string, string) (net.Conn, error) { return nil, errForbiddenNetOp }
func (s *stubIfaceNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) ResolveIPAddr(string, string) (*net.IPAddr, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) ResolveUDPAddr(string, string) (*net.UDPAddr, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	return nil, errForbiddenNetOp
}
func (s *stubIfaceNet) CreateDialer(*net.Dialer) transport.Dialer { return forbiddenDialer{} }
func (s *stubIfaceNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	return forbiddenListenConfig{}
}

func TestSamePinnedEndpointBoundaryCases(t *testing.T) {
	ifc := transport.NewInterface(net.Interface{
		Index: 1,
		MTU:   1500,
		Name:  "lo0",
		Flags: net.FlagUp | net.FlagLoopback,
	})
	ifc.AddAddress(&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)})

	fn := NewFilteredNet(FilteredNetConfig{
		BaseNet:       &stubIfaceNet{ifaces: []*transport.Interface{ifc}},
		AllowLoopback: true,
	})
	defer fn.CloseAll()

	c1, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := fn.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	loc1 := c1.LocalAddr().(*net.UDPAddr)
	loc2 := c2.LocalAddr().(*net.UDPAddr)
	pinnedLocalAP := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(loc1.Port))
	pinnedRemoteAP := netip.MustParseAddrPort("198.51.100.20:45000")
	pinnedConn := fn.lookupPinnedConn(pinnedLocalAP)
	if pinnedConn == nil {
		t.Fatal("lookupPinnedConn returned nil")
	}

	localHost1, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp4", Address: "127.0.0.1", Port: loc1.Port, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	localSrflx1, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp4", Address: "203.0.113.10", Port: 55000, Component: 1,
		RelAddr: "127.0.0.1", RelPort: loc1.Port,
	})
	if err != nil {
		t.Fatal(err)
	}
	localSrflxMasked, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp4", Address: "203.0.113.10", Port: 55000, Component: 1,
		RelAddr: "0.0.0.0", RelPort: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	localHost2, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp4", Address: "127.0.0.1", Port: loc2.Port, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	remotePrflx, err := ice.NewCandidatePeerReflexive(&ice.CandidatePeerReflexiveConfig{
		Network: "udp4", Address: "198.51.100.20", Port: 45000, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteSrflxSame, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp4", Address: "198.51.100.20", Port: 45000, Component: 1,
		RelAddr: "0.0.0.0", RelPort: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteDiffPort, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp4", Address: "198.51.100.20", Port: 45001, Component: 1,
		RelAddr: "0.0.0.0", RelPort: 9,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteDiffIP, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network: "udp4", Address: "198.51.100.21", Port: 45000, Component: 1,
		RelAddr: "0.0.0.0", RelPort: 9,
	})
	if err != nil {
		t.Fatal(err)
	}

	if !samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remotePrflx) {
		t.Fatal("same host + remote prflx must keep pin")
	}
	if !samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remoteSrflxSame) {
		t.Fatal("prflx -> srflx metadata update at same ip:port must keep pin")
	}
	if !samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localSrflx1, remoteSrflxSame) {
		t.Fatal("srflx referencing exact same bound local socket must keep pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remoteDiffPort) {
		t.Fatal("different remote port must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remoteDiffIP) {
		t.Fatal("different remote IP must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost2, remoteSrflxSame) {
		t.Fatal("different local socket must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localSrflxMasked, remoteSrflxSame) {
		t.Fatal("masked 0.0.0.0:9 related address must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, nil, remoteSrflxSame) {
		t.Fatal("nil local candidate must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, nil) {
		t.Fatal("nil remote candidate must abort pin")
	}
}

func TestMarshalOutboundCandidateMasksRelatedAddress(t *testing.T) {
	srflx, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network:    "udp4",
		Address:    "203.0.113.42",
		Port:       54321,
		Component:  1,
		Foundation: "12345",
		Priority:   1694498815,
		RelAddr:    "192.168.1.99",
		RelPort:    49152,
	})
	if err != nil {
		t.Fatal(err)
	}
	wire, err := marshalOutboundCandidate(srflx)
	if err != nil {
		t.Fatalf("marshalOutboundCandidate: %v", err)
	}
	if strings.Contains(wire, "192.168.1.99") || strings.Contains(wire, "49152") {
		t.Fatalf("outbound srflx leaked real local related address: %q", wire)
	}
	if !strings.Contains(wire, "raddr 0.0.0.0 rport 9") {
		t.Fatalf("outbound srflx missing RFC 8839 masked related address: %q", wire)
	}
	if _, _, err := ValidateRemoteCandidate(wire, false); err != nil {
		t.Fatalf("masked outbound srflx failed ValidateRemoteCandidate: %v (%q)", err, wire)
	}

	// Outbound IPv6 srflx must always be refused (spec D3: zero v6 srflx).
	srflxV6, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network:    "udp6",
		Address:    "2606:4700:1001::10",
		Port:       54321,
		Component:  1,
		Foundation: "12346",
		Priority:   1694498815,
		RelAddr:    "2606:4700:1001::10",
		RelPort:    49152,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := marshalOutboundCandidate(srflxV6); err == nil {
		t.Fatal("marshalOutboundCandidate unexpectedly accepted IPv6 srflx candidate")
	}

	// Outbound IPv6 host marshals cleanly and round-trips through ValidateRemoteCandidate.
	hostV6, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network:    "udp6",
		Address:    "2606:4700:1001::10",
		Port:       45678,
		Component:  1,
		Foundation: "12347",
		Priority:   2122260223,
	})
	if err != nil {
		t.Fatal(err)
	}
	wireV6, err := marshalOutboundCandidate(hostV6)
	if err != nil {
		t.Fatalf("marshalOutboundCandidate(hostV6): %v", err)
	}
	if _, _, err := ValidateRemoteCandidate(wireV6, false); err != nil {
		t.Fatalf("outbound IPv6 host failed ValidateRemoteCandidate: %v (%q)", err, wireV6)
	}
}

func TestSamePinnedEndpointIPv6(t *testing.T) {
	const (
		localV6  = "2606:4700:1001::10"
		remoteV6 = "2606:4700:2002::20"
	)
	localIP := net.ParseIP(localV6)
	ifc := transport.NewInterface(net.Interface{
		Index: 1, MTU: 1500, Name: "en0", Flags: net.FlagUp | net.FlagBroadcast,
	})
	ifc.AddAddress(&net.IPNet{IP: localIP, Mask: net.CIDRMask(64, 128)})

	// Fake UDPConn returning our global IPv6 local address so PinSelectedPair /
	// samePinnedEndpoint work hermetically without requiring host IPv6 interfaces.
	nextPort := 45000
	base := &stubV6IfaceNet{
		ifaces: []*transport.Interface{ifc},
		listenFn: func(locAddr *net.UDPAddr) (transport.UDPConn, error) {
			nextPort++
			return &fakeLocalUDPConn{local: &net.UDPAddr{IP: append(net.IP(nil), locAddr.IP...), Port: nextPort}}, nil
		},
	}

	fn := NewFilteredNet(FilteredNetConfig{BaseNet: base})
	defer fn.CloseAll()

	c1, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: localIP, Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := fn.ListenUDP("udp6", &net.UDPAddr{IP: localIP, Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	loc1 := c1.LocalAddr().(*net.UDPAddr)
	loc2 := c2.LocalAddr().(*net.UDPAddr)
	pinnedLocalAP := netip.AddrPortFrom(netip.MustParseAddr(localV6), uint16(loc1.Port))
	pinnedRemoteAP := netip.MustParseAddrPort("[" + remoteV6 + "]:46000")
	pinnedConn := fn.lookupPinnedConn(pinnedLocalAP)
	if pinnedConn == nil {
		t.Fatal("lookupPinnedConn(IPv6) returned nil")
	}

	// PinSelectedPair succeeds for matching IPv6 pair and rejects mismatched family.
	if _, ok := fn.PinSelectedPair(loc1, &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 46000}); ok {
		t.Fatal("PinSelectedPair allowed cross-family v6/v4 pin")
	}
	if _, ok := fn.PinSelectedPair(loc1, &net.UDPAddr{IP: net.ParseIP(remoteV6), Port: 46000}); !ok {
		t.Fatal("PinSelectedPair failed for valid IPv6 pair")
	}

	localHost1, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp6", Address: localV6, Port: loc1.Port, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	localHost2, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp6", Address: localV6, Port: loc2.Port, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteHost, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp6", Address: remoteV6, Port: 46000, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	remotePrflx, err := ice.NewCandidatePeerReflexive(&ice.CandidatePeerReflexiveConfig{
		Network: "udp6", Address: remoteV6, Port: 46000, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteDiffPort, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
		Network: "udp6", Address: remoteV6, Port: 46001, Component: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remoteHost) {
		t.Fatal("same IPv6 host pair must keep pin")
	}
	if !samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remotePrflx) {
		t.Fatal("same IPv6 remote prflx at identical [ip]:port must keep pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost1, remoteDiffPort) {
		t.Fatal("different IPv6 remote port must abort pin")
	}
	if samePinnedEndpoint(fn, pinnedLocalAP, pinnedConn, pinnedRemoteAP, localHost2, remoteHost) {
		t.Fatal("different IPv6 local socket must abort pin")
	}
}

type stubV6IfaceNet struct {
	stubIfaceNet
	ifaces   []*transport.Interface
	listenFn func(*net.UDPAddr) (transport.UDPConn, error)
}

func (s *stubV6IfaceNet) Interfaces() ([]*transport.Interface, error) { return s.ifaces, nil }
func (s *stubV6IfaceNet) ListenUDP(_ string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	return s.listenFn(locAddr)
}

type fakeLocalUDPConn struct {
	transport.UDPConn
	local *net.UDPAddr
}

func (f *fakeLocalUDPConn) LocalAddr() net.Addr { return f.local }
func (f *fakeLocalUDPConn) Close() error        { return nil }

func TestSanitizeQUICErrorPreservesCodesAndCryptoAlerts(t *testing.T) {
	const sentinel = "PEER-QUIC-SECRET-SENTINEL-81c4"

	appErr := &quic.ApplicationError{
		Remote:       true,
		ErrorCode:    0x42,
		ErrorMessage: sentinel,
	}
	sanApp := sanitizeQUICError(appErr)
	if strings.Contains(sanApp.Error(), sentinel) {
		t.Fatalf("sanitizeQUICError(ApplicationError) leaked sentinel: %q", sanApp.Error())
	}
	var gotApp *quic.ApplicationError
	if !errors.As(sanApp, &gotApp) || !gotApp.Remote || gotApp.ErrorCode != 0x42 || gotApp.ErrorMessage != "" {
		t.Fatalf("sanitizeQUICError(ApplicationError) = %#v, want Remote=true Code=0x42 empty msg", gotApp)
	}
	if !errors.Is(sanApp, net.ErrClosed) {
		t.Fatalf("sanitizeQUICError(ApplicationError) lost net.ErrClosed unwrap")
	}

	cryptoErr := &quic.TransportError{
		Remote:       true,
		ErrorCode:    0x0100 + 42, // bad_certificate TLS alert
		ErrorMessage: sentinel,
	}
	sanCrypto := sanitizeQUICError(cryptoErr)
	if strings.Contains(sanCrypto.Error(), sentinel) {
		t.Fatalf("sanitizeQUICError(TransportError) leaked sentinel: %q", sanCrypto.Error())
	}
	if !isQUICCryptoOrAlertError(sanCrypto) {
		t.Fatalf("sanitizeQUICError(TransportError) lost IsCryptoError() classification")
	}
	if !errors.Is(sanCrypto, net.ErrClosed) {
		t.Fatalf("sanitizeQUICError(TransportError) lost net.ErrClosed unwrap")
	}

	// Local TransportError without ErrorMessage (e.g. from local TLS verifier)
	// MUST stay intact so callers preserve any wrapped cause.
	localTr := &quic.TransportError{
		Remote:    false,
		ErrorCode: 0x0100 + 42,
	}
	if got := sanitizeQUICError(localTr); got != localTr {
		t.Fatalf("sanitizeQUICError(local TransportError) = %#v, want original untouched instance", got)
	}
}
