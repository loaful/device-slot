// Package p2p implements the post-Accept direct ICE/QUIC data plane carrier for
// device-slot v0.4.0 (spec §§1, 2, 3, 4, 7).
//
// Security boundaries (AST-enforced in internal/archtest):
//   - Imported ONLY by internal/cli at the composition root.
//   - Transitively zero os/exec on both linux and darwin (noExecRoots).
//   - Exactly ONE function (listenEnumeratedUDP4) calls net.ListenUDP, strictly
//     with literal "udp4", a non-wildcard enumerated local unicast IPv4 address,
//     and literal port 0. Zero TCP/HTTP/mDNS/wildcard listeners.
//   - Every ICE agent and lease UDP socket requires an unforgeable post-Accept
//     lend.GrantedPath token with EffectiveTransport != relay.
package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/logging"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

var (
	errForbiddenNetOp = errors.New("p2p: operation forbidden by filtered transport.Net")
	errIneligibleBind = errors.New("p2p: udp4 bind refused for ineligible or non-enumerated address")
)

var (
	prefixBenchmark198_18 = netip.MustParsePrefix("198.18.0.0/15")
	prefixThisNet0        = netip.MustParsePrefix("0.0.0.0/8")
	prefixLoopback        = netip.MustParsePrefix("127.0.0.0/8")
	prefixLinkLocal       = netip.MustParsePrefix("169.254.0.0/16")
	prefixMulticast       = netip.MustParsePrefix("224.0.0.0/4")
	prefixReserved        = netip.MustParsePrefix("240.0.0.0/4")
	addrBroadcast         = netip.MustParseAddr("255.255.255.255")
	addrAlibabaMetadata   = netip.MustParseAddr("100.100.100.200")
)

// isAllowedLocalIPv4 reports whether ip is an eligible local unicast IPv4
// address for ICE host/srflx gathering (spec §3). Loopback, link-local,
// multicast, broadcast, unspecified, 0.0.0.0/8, 198.18.0.0/15 (proxy TUN
// fake-IP), and reserved ranges are always rejected unless allowLoopback is
// explicitly set for hermetic loopback tests.
func isAllowedLocalIPv4(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.Is4() {
		return false
	}
	if addr.IsUnspecified() || addr == addrBroadcast {
		return false
	}
	if prefixThisNet0.Contains(addr) ||
		prefixLinkLocal.Contains(addr) ||
		prefixMulticast.Contains(addr) ||
		prefixReserved.Contains(addr) ||
		prefixBenchmark198_18.Contains(addr) ||
		addr == addrAlibabaMetadata {
		return false
	}
	if prefixLoopback.Contains(addr) {
		return allowLoopback
	}
	return true
}

func isBenchmark198_18Addr(a net.Addr) bool {
	var ip net.IP
	switch v := a.(type) {
	case *net.IPNet:
		ip = v.IP
	case *net.IPAddr:
		ip = v.IP
	default:
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	return addr.Is4() && prefixBenchmark198_18.Contains(addr)
}

func isUTUNName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "utun")
}

// listenEnumeratedUDP4 is the SINGLE function in internal/p2p permitted to
// call net.ListenUDP (spec §7, AST-enforced in internal/archtest). It binds
// strictly "udp4" on a verified enumerated non-wildcard local unicast IPv4
// address with port 0.
func listenEnumeratedUDP4(ip net.IP, allowLoopback bool) (*net.UDPConn, error) {
	if ip == nil {
		return nil, errIneligibleBind
	}
	ip4 := ip.To4()
	if ip4 == nil || ip4.IsUnspecified() || !isAllowedLocalIPv4(ip4, allowLoopback) {
		return nil, errIneligibleBind
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: 0})
}

type localPrefixEntry struct {
	prefix       netip.Prefix
	pointToPoint bool
}

// FilteredNet is the repo-owned transport.Net passed to pion/ice AgentConfig
// (spec §§2, 3, 7). It enforces:
//   - Interfaces() returns ONLY eligible local unicast IPv4 addresses (dropping
//     loopback, link-local, multicast, broadcast, unspecified, 198.18.0.0/15,
//     and any utun interface carrying an address in 198.18.0.0/15).
//   - ListenUDP accepts ONLY enumerated local IPv4 addresses with port 0.
//   - ListenTCP, ListenPacket, Dial, DialUDP, DialTCP, mDNS, and non-STUN DNS
//     are strictly refused.
//   - Optional baseNet allows hermetic tests to inject a virtual/loopback
//     transport.Net while still enforcing all filtering and accounting.
type FilteredNet struct {
	baseNet       transport.Net // nil => real OS net
	allowLoopback bool
	stunHost      string // normalized lowercase host, empty when STUN disabled
	stunPort      int

	mu            sync.Mutex
	enumerated    bool
	ifaces        []*transport.Interface
	allowedBind   map[[4]byte]bool
	localPrefixes map[[4]byte][]localPrefixEntry
	connsByAddr   map[string]*pinnedUDPConn
	openedConns   []*pinnedUDPConn

	udpSocketsOpened atomic.Int64
	dnsLookups       atomic.Int64
	refusedOps       atomic.Int64
}

var _ transport.Net = (*FilteredNet)(nil)

// FilteredNetConfig configures a repo-owned FilteredNet.
type FilteredNetConfig struct {
	// BaseNet optionally replaces real OS sockets/interfaces for hermetic tests.
	BaseNet transport.Net
	// AllowLoopback permits 127.0.0.0/8 in hermetic loopback tests ONLY.
	// Production callers always leave this false.
	AllowLoopback bool
	// STUNHost and STUNPort name the sole external host:port allowed for DNS
	// resolution when STUN is enabled. Leave STUNHost empty when STUN is off.
	STUNHost string
	STUNPort int
}

// NewFilteredNet constructs a repo-owned FilteredNet. Production code only
// invokes this behind the GrantedPath Pre-Grant gate.
func NewFilteredNet(cfg FilteredNetConfig) *FilteredNet {
	return &FilteredNet{
		baseNet:       cfg.BaseNet,
		allowLoopback: cfg.AllowLoopback,
		stunHost:      strings.ToLower(strings.TrimSpace(cfg.STUNHost)),
		stunPort:      cfg.STUNPort,
		allowedBind:   map[[4]byte]bool{},
		localPrefixes: map[[4]byte][]localPrefixEntry{},
		connsByAddr:   map[string]*pinnedUDPConn{},
	}
}

// UDPSocketsOpened returns how many UDP sockets this FilteredNet opened.
func (n *FilteredNet) UDPSocketsOpened() int64 { return n.udpSocketsOpened.Load() }

// DNSLookups returns how many non-literal STUN host resolutions occurred.
func (n *FilteredNet) DNSLookups() int64 { return n.dnsLookups.Load() }

// RefusedOps returns how many forbidden network operations were blocked.
func (n *FilteredNet) RefusedOps() int64 { return n.refusedOps.Load() }

// CloseAll closes every UDP socket opened through this FilteredNet.
func (n *FilteredNet) CloseAll() {
	n.mu.Lock()
	conns := n.openedConns
	n.openedConns = nil
	n.connsByAddr = map[string]*pinnedUDPConn{}
	n.mu.Unlock()
	for _, c := range conns {
		if c != nil {
			_ = c.Close()
		}
	}
}

// LookupUDPConn returns the underlying UDPConn bound to addr (host:port), if any.
func (n *FilteredNet) LookupUDPConn(addr string) transport.UDPConn {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.connsByAddr[addr]
	if c == nil {
		return nil
	}
	return c.inner
}

// PinSelectedPair synchronously pins the UDP socket carrying the selected pair
// so that WriteTo/WriteToUDP/WriteMsgUDP refuse any destination other than
// remoteAddr and ReadFrom/ReadFromUDP/ReadMsgUDP ignore packets from any other
// source (spec §2, G3-A4).
//
// For NAT-mapped srflx local candidates whose RelatedAddress() is masked by
// pion/ice to 0.0.0.0:9, localAddr will not match connsByAddr; PinSelectedPair
// falls back to locating the exact bound socket that exchanged ICE packets with
// remoteAddr (or the sole opened socket), returning its underlying inner
// transport.UDPConn for SetReadBuffer/SetWriteBuffer forwarding.
func (n *FilteredNet) PinSelectedPair(localAddr, remoteAddr *net.UDPAddr) (transport.UDPConn, bool) {
	if remoteAddr == nil || remoteAddr.IP == nil || remoteAddr.Port <= 0 || remoteAddr.Port > 65535 {
		return nil, false
	}
	remIP, ok := netip.AddrFromSlice(remoteAddr.IP)
	if !ok {
		return nil, false
	}
	remIP = remIP.Unmap()
	if !remIP.Is4() {
		return nil, false
	}
	ap := netip.AddrPortFrom(remIP, uint16(remoteAddr.Port))

	n.mu.Lock()
	var c *pinnedUDPConn
	if localAddr != nil && localAddr.IP != nil && localAddr.Port > 0 {
		c = n.connsByAddr[localAddr.String()]
	}
	if c == nil {
		// Masked srflx fallback: find the bound socket that actually talked to
		// remoteAddr during ICE connectivity checks (G3-A4).
		for _, cand := range n.openedConns {
			if cand != nil && cand.sawPeer(ap) {
				c = cand
				break
			}
		}
	}
	if c == nil && len(n.openedConns) == 1 {
		c = n.openedConns[0]
	}
	n.mu.Unlock()
	if c == nil {
		return nil, false
	}
	c.pin.Store(&ap)
	return c.inner, true
}

// EligibleLocalIPCount returns the number of eligible local unicast IPv4
// addresses discovered by Interfaces().
func (n *FilteredNet) EligibleLocalIPCount() (int, error) {
	if _, err := n.Interfaces(); err != nil {
		return 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.allowedBind), nil
}

// IsOnLink reports whether remoteIPStr falls within the on-link IPv4 prefix of
// the non-point-to-point local interface holding localIPStr (spec §4 rule 8).
func (n *FilteredNet) IsOnLink(localIPStr, remoteIPStr string) bool {
	locAddr, err := netip.ParseAddr(strings.TrimSpace(localIPStr))
	if err != nil {
		return false
	}
	locAddr = locAddr.Unmap()
	remAddr, err := netip.ParseAddr(strings.TrimSpace(remoteIPStr))
	if err != nil {
		return false
	}
	remAddr = remAddr.Unmap()
	if !locAddr.Is4() || !remAddr.Is4() {
		return false
	}
	key := locAddr.As4()

	n.mu.Lock()
	entries := append([]localPrefixEntry(nil), n.localPrefixes[key]...)
	n.mu.Unlock()

	for _, e := range entries {
		if e.pointToPoint {
			continue
		}
		if e.prefix.Bits() >= 32 {
			continue
		}
		if e.prefix.Contains(remAddr) {
			return true
		}
	}
	return false
}

// Interfaces enumerates and caches ONLY eligible local unicast IPv4 addresses.
func (n *FilteredNet) Interfaces() ([]*transport.Interface, error) {
	n.mu.Lock()
	if n.enumerated {
		out := append([]*transport.Interface(nil), n.ifaces...)
		n.mu.Unlock()
		return out, nil
	}
	n.mu.Unlock()

	var rawIfaces []*transport.Interface
	if n.baseNet != nil {
		list, err := n.baseNet.Interfaces()
		if err != nil {
			return nil, err
		}
		rawIfaces = list
	} else {
		osIfaces, err := net.Interfaces()
		if err != nil {
			return nil, err
		}
		for i := range osIfaces {
			ifc := transport.NewInterface(osIfaces[i])
			addrs, aerr := osIfaces[i].Addrs()
			if aerr != nil {
				continue
			}
			for _, a := range addrs {
				ifc.AddAddress(a)
			}
			rawIfaces = append(rawIfaces, ifc)
		}
	}

	filtered := make([]*transport.Interface, 0, len(rawIfaces))
	allowedBind := map[[4]byte]bool{}
	localPrefixes := map[[4]byte][]localPrefixEntry{}
	maxLocalAddrs := lend.MaxCandidatesPerSide
	if n.stunHost != "" && maxLocalAddrs > 1 {
		// Reserve 1 slot for the <=1 srflx candidate so gathered local
		// candidates stay <= MaxCandidatesPerSide (8) and pairs <= 64 (G3-A3).
		maxLocalAddrs--
	}

	for _, ifc := range rawIfaces {
		if len(allowedBind) >= maxLocalAddrs {
			break
		}
		if ifc == nil {
			continue
		}
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		if ifc.Flags&net.FlagLoopback != 0 && !n.allowLoopback {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil || len(addrs) == 0 {
			continue
		}
		// Drop any utun carrying a 198.18.0.0/15 TUN fake-IP address (spec §3).
		if isUTUNName(ifc.Name) {
			hasFakeIP := false
			for _, a := range addrs {
				if isBenchmark198_18Addr(a) {
					hasFakeIP = true
					break
				}
			}
			if hasFakeIP {
				continue
			}
		}

		// Clear FlagLoopback when allowLoopback is enabled so pion's
		// localInterfaces includes it only when tests explicitly opt in.
		flags := ifc.Flags
		if n.allowLoopback && flags&net.FlagLoopback != 0 {
			flags &^= net.FlagLoopback
		}
		outIface := transport.NewInterface(net.Interface{
			Index:        ifc.Index,
			MTU:          ifc.MTU,
			Name:         ifc.Name,
			HardwareAddr: ifc.HardwareAddr,
			Flags:        flags,
		})
		isP2P := ifc.Flags&net.FlagPointToPoint != 0 || isUTUNName(ifc.Name)

		kept := 0
		for _, a := range addrs {
			var (
				ip     net.IP
				ipNet  *net.IPNet
				prefix netip.Prefix
			)
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
				ipNet = v
			case *net.IPAddr:
				ip = v.IP
			default:
				continue
			}
			if !isAllowedLocalIPv4(ip, n.allowLoopback) {
				continue
			}
			ip4 := ip.To4()
			addr4, ok := netip.AddrFromSlice(ip4)
			if !ok {
				continue
			}
			key := addr4.As4()
			if !allowedBind[key] && len(allowedBind) >= maxLocalAddrs {
				break
			}
			if ipNet != nil {
				ones, bits := ipNet.Mask.Size()
				if bits == 128 && ones >= 96 {
					ones -= 96
					bits = 32
				}
				if bits == 32 && ones >= 0 && ones <= 32 {
					if p, perr := addr4.Prefix(ones); perr == nil {
						prefix = p
					}
				}
				outIface.AddAddress(&net.IPNet{IP: ip4, Mask: net.CIDRMask(ones, 32)})
			} else {
				outIface.AddAddress(&net.IPAddr{IP: ip4})
			}
			allowedBind[key] = true
			if prefix.IsValid() {
				localPrefixes[key] = append(localPrefixes[key], localPrefixEntry{
					prefix:       prefix,
					pointToPoint: isP2P,
				})
			}
			kept++
		}
		if kept > 0 {
			filtered = append(filtered, outIface)
		}
	}

	n.mu.Lock()
	if !n.enumerated {
		n.ifaces = filtered
		n.allowedBind = allowedBind
		n.localPrefixes = localPrefixes
		n.enumerated = true
	}
	out := append([]*transport.Interface(nil), n.ifaces...)
	n.mu.Unlock()
	return out, nil
}

func (n *FilteredNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, ifc := range ifaces {
		if ifc.Index == index {
			return ifc, nil
		}
	}
	return nil, envelope.New(envelope.CodeNotFound, "interface index %d not found", index)
}

func (n *FilteredNet) InterfaceByName(name string) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, ifc := range ifaces {
		if ifc.Name == name {
			return ifc, nil
		}
	}
	return nil, envelope.New(envelope.CodeNotFound, "interface %q not found", name)
}

// ListenUDP enforces that only enumerated local unicast IPv4 addresses with
// port 0 may be bound (spec §§3, 7).
func (n *FilteredNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	if network != "udp4" && network != "udp" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	if locAddr == nil || locAddr.IP == nil || locAddr.Port != 0 {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	ip4 := locAddr.IP.To4()
	if ip4 == nil || ip4.IsUnspecified() || !isAllowedLocalIPv4(ip4, n.allowLoopback) {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	// Ensure Interfaces() has been enumerated so allowedBind is populated.
	if _, err := n.Interfaces(); err != nil {
		return nil, err
	}
	addr4, ok := netip.AddrFromSlice(ip4)
	if !ok {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	n.mu.Lock()
	permitted := n.allowedBind[addr4.As4()]
	n.mu.Unlock()
	if !permitted {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}

	var (
		conn transport.UDPConn
		err  error
	)
	if n.baseNet != nil {
		conn, err = n.baseNet.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: 0})
	} else {
		conn, err = listenEnumeratedUDP4(ip4, n.allowLoopback)
	}
	if err != nil {
		return nil, err
	}
	wrapped := &pinnedUDPConn{inner: conn}
	n.udpSocketsOpened.Add(1)
	n.mu.Lock()
	if conn.LocalAddr() != nil {
		n.connsByAddr[conn.LocalAddr().String()] = wrapped
	}
	n.openedConns = append(n.openedConns, wrapped)
	n.mu.Unlock()
	return wrapped, nil
}

func (n *FilteredNet) ListenPacket(string, string) (net.PacketConn, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) Dial(string, string) (net.Conn, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	n.refusedOps.Add(1)
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) ResolveIPAddr(network, address string) (*net.IPAddr, error) {
	if network != "ip4" && network != "ip" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	if ip := net.ParseIP(strings.TrimSpace(address)); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.IPAddr{IP: ip4}, nil
		}
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	if n.stunHost == "" || !strings.EqualFold(strings.TrimSpace(address), n.stunHost) {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	n.dnsLookups.Add(1)
	if n.baseNet != nil {
		return n.baseNet.ResolveIPAddr("ip4", address)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lend.DefaultSTUNGatherTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", strings.TrimSpace(address))
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.IPAddr{IP: ip4}, nil
		}
	}
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	if network != "udp4" && network != "udp" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	// Literal IPv4 addresses are allowed without DNS for ICE connectivity checks.
	if ip := net.ParseIP(host); ip != nil {
		ip4 := ip.To4()
		if ip4 == nil {
			n.refusedOps.Add(1)
			return nil, errForbiddenNetOp
		}
		return &net.UDPAddr{IP: ip4, Port: port}, nil
	}
	// Hostname resolution is permitted ONLY for the configured local STUN host:port.
	if n.stunHost == "" || !strings.EqualFold(host, n.stunHost) || port != n.stunPort {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	n.dnsLookups.Add(1)
	if n.baseNet != nil {
		return n.baseNet.ResolveUDPAddr("udp4", address)
	}
	ctx, cancel := context.WithTimeout(context.Background(), lend.DefaultSTUNGatherTimeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return &net.UDPAddr{IP: ip4, Port: port}, nil
		}
	}
	return nil, errForbiddenNetOp
}

type forbiddenDialer struct{}

func (forbiddenDialer) Dial(string, string) (net.Conn, error) { return nil, errForbiddenNetOp }

type forbiddenListenConfig struct{}

func (forbiddenListenConfig) Listen(context.Context, string, string) (net.Listener, error) {
	return nil, errForbiddenNetOp
}

func (forbiddenListenConfig) ListenPacket(context.Context, string, string) (net.PacketConn, error) {
	return nil, errForbiddenNetOp
}

func (n *FilteredNet) CreateDialer(*net.Dialer) transport.Dialer {
	n.refusedOps.Add(1)
	return forbiddenDialer{}
}

func (n *FilteredNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	n.refusedOps.Add(1)
	return forbiddenListenConfig{}
}

// --- No-op pion logger (guarantees zero stderr output, spec §§2, 11) ---

type noopLoggerFactory struct{}

func (noopLoggerFactory) NewLogger(string) logging.LeveledLogger { return noopLogger{} }

type noopLogger struct{}

func (noopLogger) Trace(string)          {}
func (noopLogger) Tracef(string, ...any) {}
func (noopLogger) Debug(string)          {}
func (noopLogger) Debugf(string, ...any) {}
func (noopLogger) Info(string)           {}
func (noopLogger) Infof(string, ...any)  {}
func (noopLogger) Warn(string)           {}
func (noopLogger) Warnf(string, ...any)  {}
func (noopLogger) Error(string)          {}
func (noopLogger) Errorf(string, ...any) {}

func formatHostPort(ip string, port int) string {
	return net.JoinHostPort(ip, fmt.Sprintf("%d", port))
}

// pinnedUDPConn wraps a transport.UDPConn returned by FilteredNet.ListenUDP.
// Before ICE selects a candidate pair, pin is nil, all ICE checks pass through
// normally, and observed remote peers are recorded so NAT-mapped srflx pairs
// (whose RelatedAddress is masked to 0.0.0.0:9 by pion/ice) can still resolve
// their exact local socket. Once PinSelectedPair sets pin, every WriteTo/
// WriteToUDP/WriteMsgUDP refuses any address other than *pin, and every
// ReadFrom/ReadFromUDP/ReadMsgUDP drops datagrams from any other source
// synchronously (spec §2, G3-A4).
type pinnedUDPConn struct {
	inner     transport.UDPConn
	pin       atomic.Pointer[netip.AddrPort]
	seenMu    sync.Mutex
	seenPeers map[netip.AddrPort]struct{}
}

var _ transport.UDPConn = (*pinnedUDPConn)(nil)

func parseUDPAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	u, ok := addr.(*net.UDPAddr)
	if !ok || u == nil || u.Port <= 0 || u.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(u.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	ip = ip.Unmap()
	if !ip.Is4() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, uint16(u.Port)), true
}

func (c *pinnedUDPConn) recordPeer(addr net.Addr) {
	if c.pin.Load() != nil {
		return
	}
	ap, ok := parseUDPAddrPort(addr)
	if !ok {
		return
	}
	c.seenMu.Lock()
	if c.seenPeers == nil {
		c.seenPeers = map[netip.AddrPort]struct{}{}
	}
	if len(c.seenPeers) < 128 {
		c.seenPeers[ap] = struct{}{}
	}
	c.seenMu.Unlock()
}

func (c *pinnedUDPConn) sawPeer(ap netip.AddrPort) bool {
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	_, ok := c.seenPeers[ap]
	return ok
}

func udpAddrMatchesPin(addr net.Addr, want netip.AddrPort) bool {
	ap, ok := parseUDPAddrPort(addr)
	return ok && ap == want
}

func (c *pinnedUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.inner.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		if want := c.pin.Load(); want != nil {
			if !udpAddrMatchesPin(addr, *want) {
				continue
			}
		} else {
			c.recordPeer(addr)
		}
		return n, addr, nil
	}
}

func (c *pinnedUDPConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	for {
		n, addr, err := c.inner.ReadFromUDP(b)
		if err != nil {
			return 0, nil, err
		}
		if want := c.pin.Load(); want != nil {
			if !udpAddrMatchesPin(addr, *want) {
				continue
			}
		} else {
			c.recordPeer(addr)
		}
		return n, addr, nil
	}
}

func (c *pinnedUDPConn) ReadMsgUDP(b, oob []byte) (int, int, int, *net.UDPAddr, error) {
	for {
		n, oobn, flags, addr, err := c.inner.ReadMsgUDP(b, oob)
		if err != nil {
			return 0, 0, 0, nil, err
		}
		if want := c.pin.Load(); want != nil {
			if !udpAddrMatchesPin(addr, *want) {
				continue
			}
		} else {
			c.recordPeer(addr)
		}
		return n, oobn, flags, addr, nil
	}
}

func (c *pinnedUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if want := c.pin.Load(); want != nil {
		if !udpAddrMatchesPin(addr, *want) {
			return 0, errUnpinnedPeerWrite
		}
	} else {
		c.recordPeer(addr)
	}
	return c.inner.WriteTo(p, addr)
}

func (c *pinnedUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if want := c.pin.Load(); want != nil {
		if !udpAddrMatchesPin(addr, *want) {
			return 0, errUnpinnedPeerWrite
		}
	} else {
		c.recordPeer(addr)
	}
	return c.inner.WriteToUDP(b, addr)
}

func (c *pinnedUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if want := c.pin.Load(); want != nil {
		if !udpAddrMatchesPin(addr, *want) {
			return 0, 0, errUnpinnedPeerWrite
		}
	} else {
		c.recordPeer(addr)
	}
	return c.inner.WriteMsgUDP(b, oob, addr)
}

func (c *pinnedUDPConn) Close() error                       { return c.inner.Close() }
func (c *pinnedUDPConn) LocalAddr() net.Addr                { return c.inner.LocalAddr() }
func (c *pinnedUDPConn) RemoteAddr() net.Addr               { return c.inner.RemoteAddr() }
func (c *pinnedUDPConn) Read(b []byte) (int, error)         { return c.inner.Read(b) }
func (c *pinnedUDPConn) Write(b []byte) (int, error)        { return c.inner.Write(b) }
func (c *pinnedUDPConn) SetDeadline(t time.Time) error      { return c.inner.SetDeadline(t) }
func (c *pinnedUDPConn) SetReadDeadline(t time.Time) error  { return c.inner.SetReadDeadline(t) }
func (c *pinnedUDPConn) SetWriteDeadline(t time.Time) error { return c.inner.SetWriteDeadline(t) }
func (c *pinnedUDPConn) SetReadBuffer(bytes int) error      { return c.inner.SetReadBuffer(bytes) }
func (c *pinnedUDPConn) SetWriteBuffer(bytes int) error     { return c.inner.SetWriteBuffer(bytes) }
