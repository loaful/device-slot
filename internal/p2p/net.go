// Package p2p implements the post-Accept ICE rounds that find the UDP routes for
// device-slot v0.4.0 (spec §§1, 2, 3, 4, 7).
//
// Security boundaries (AST-enforced in internal/archtest):
//   - Imported ONLY by internal/cli at the composition root.
//   - Transitively zero os/exec on both linux and darwin (noExecRoots).
//   - Exactly ONE function (listenEnumeratedUDP) calls net.ListenUDP, strictly
//     with literal "udp4" or "udp6", a non-wildcard enumerated local unicast
//     IPv4 or global-unicast IPv6 (2000::/3) address, and literal port 0. Zero
//     TCP/HTTP/mDNS/wildcard listeners.
//   - Every ICE agent and lease UDP socket requires an unforgeable post-Accept
//     lend.GrantedPath token with EffectiveTransport != relay.
package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/deadline"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
)

const (
	// maxIPv4SrflxSlots reserves up to 2 candidate slots for distinct-egress
	// IPv4 srflx candidates when STUN is enabled (spec D1.5).
	maxIPv4SrflxSlots = 2
	// maxIPv4RelaySlots reserves 1 candidate slot for the owner-only TURN/UDP
	// relay candidate when configured in auto mode (spec D4).
	maxIPv4RelaySlots = 1
	// maxIPv6HostSlots caps ordinary global-unicast IPv6 host candidates at 2
	// per side (and at most 1 per interface), never displacing IPv4 (spec D3).
	maxIPv6HostSlots = 2
)

var (
	errForbiddenNetOp        = errors.New("p2p: operation forbidden by filtered transport.Net")
	errIneligibleBind        = errors.New("p2p: udp bind refused for ineligible or non-enumerated address")
	errNoAllowedSTUNAddr     = fmt.Errorf("%w: no allowed STUN IPv4 addresses after filtering", errForbiddenNetOp)
	errSTUNQuotaExceeded     = errors.New("p2p: srflx egress quota reached or duplicate egress IP")
	errRelayNotSignaled      = errors.New("p2p: deferring TURN peer check until relay candidate is signaled")
	errTURNCreatePermTimeout = errors.New("p2p: TURN CreatePermission retransmit limit reached")
	errTURNPeerOpsAborted    = errors.New("p2p: TURN peer operations aborted")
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

	// Strict IPv6 global-unicast filter tables (spec D3).
	prefixIPv6GlobalUnicast  = netip.MustParsePrefix("2000::/3")
	prefixIPv6LinkLocal      = netip.MustParsePrefix("fe80::/10")
	prefixIPv6Multicast      = netip.MustParsePrefix("ff00::/8")
	prefixIPv6ULA            = netip.MustParsePrefix("fc00::/7")
	prefixIPv6NAT64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	prefixIPv6NAT64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	prefixIPv6DocRFC3849     = netip.MustParsePrefix("2001:db8::/32")
	prefixIPv6DocRFC9637     = netip.MustParsePrefix("3fff::/20")
	prefixIPv6BMWG           = netip.MustParsePrefix("2001:2::/48")
	prefixIPv6ORCHID         = netip.MustParsePrefix("2001:10::/28")
	prefixIPv6ORCHIDv2       = netip.MustParsePrefix("2001:20::/28")
	prefixIPv6DRIP           = netip.MustParsePrefix("2001:30::/28")
	prefixIPv6Teredo         = netip.MustParsePrefix("2001::/32")
	prefixIPv66to4           = netip.MustParsePrefix("2002::/16")
	prefixIPv6AS112          = netip.MustParsePrefix("2620:4f:8000::/48")
	prefixIPv66bone          = netip.MustParsePrefix("3ffe::/16")
	prefixIPv6Discard        = netip.MustParsePrefix("100::/64")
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

// isAllowedGlobalIPv6Addr reports whether addr is an ordinary global unicast
// IPv6 address inside 2000::/3 (spec D3). Never relies solely on
// netip.Addr.IsGlobalUnicast(): explicitly refuses zoned addresses, IPv4-mapped
// literals (callers must Unmap() into IPv4 rules), unspecified, loopback,
// link-local, multicast, ULA fc00::/7, NAT64 64:ff9b::/96 & 64:ff9b:1::/48,
// documentation 2001:db8::/32 & 3fff::/20, BMWG 2001:2::/48, Teredo 2001::/32,
// 6to4 2002::/16, discard-only 100::/64, and anything outside 2000::/3.
func isAllowedGlobalIPv6Addr(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" || addr.Is4In6() || !addr.Is6() {
		return false
	}
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsPrivate() {
		return false
	}
	if prefixIPv6LinkLocal.Contains(addr) ||
		prefixIPv6Multicast.Contains(addr) ||
		prefixIPv6ULA.Contains(addr) ||
		prefixIPv6NAT64WellKnown.Contains(addr) ||
		prefixIPv6NAT64Local.Contains(addr) ||
		prefixIPv6Discard.Contains(addr) {
		return false
	}
	if !prefixIPv6GlobalUnicast.Contains(addr) {
		return false
	}
	if prefixIPv6DocRFC3849.Contains(addr) ||
		prefixIPv6DocRFC9637.Contains(addr) ||
		prefixIPv6BMWG.Contains(addr) ||
		prefixIPv6ORCHID.Contains(addr) ||
		prefixIPv6ORCHIDv2.Contains(addr) ||
		prefixIPv6DRIP.Contains(addr) ||
		prefixIPv6Teredo.Contains(addr) ||
		prefixIPv66to4.Contains(addr) ||
		prefixIPv6AS112.Contains(addr) ||
		prefixIPv66bone.Contains(addr) {
		return false
	}
	return addr.IsGlobalUnicast()
}

// isAllowedLocalIPAddr enforces local/remote IP policy across both IPv4 and
// ordinary global-unicast IPv6, rejecting any zoned address and unmapping
// IPv4-mapped IPv6 literals strictly into the IPv4 policy (spec §3, D3).
func isAllowedLocalIPAddr(addr netip.Addr, allowLoopback bool) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return isAllowedLocalIPv4(net.IP(addr.AsSlice()), allowLoopback)
	}
	if addr.Is6() {
		return isAllowedGlobalIPv6Addr(addr)
	}
	return false
}

func isAllowedLocalIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	return isAllowedLocalIPAddr(addr, allowLoopback)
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

// listenEnumeratedUDP is the SINGLE function in internal/p2p permitted to
// call net.ListenUDP (spec §7, D3; AST-enforced in internal/archtest). It binds
// strictly "udp4" or "udp6" on a verified enumerated non-wildcard local unicast
// IPv4 or global-unicast IPv6 address with literal port 0.
func listenEnumeratedUDP(ip net.IP, allowLoopback bool) (*net.UDPConn, error) {
	if ip == nil {
		return nil, errIneligibleBind
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil, errIneligibleBind
	}
	addr = addr.Unmap()
	if addr.Is4() {
		ip4 := net.IP(addr.AsSlice())
		if ip4.IsUnspecified() || !isAllowedLocalIPv4(ip4, allowLoopback) {
			return nil, errIneligibleBind
		}
		return net.ListenUDP("udp4", &net.UDPAddr{IP: ip4, Port: 0})
	}
	if addr.Is6() {
		if addr.IsUnspecified() || !isAllowedGlobalIPv6Addr(addr) {
			return nil, errIneligibleBind
		}
		ip6 := net.IP(addr.AsSlice())
		return net.ListenUDP("udp6", &net.UDPAddr{IP: ip6, Port: 0})
	}
	return nil, errIneligibleBind
}

type localPrefixEntry struct {
	prefix       netip.Prefix
	pointToPoint bool
}

// addrFamily distinguishes address families in the stable per-interface ×
// address-family slot allocator (structured so Goal 03 can slot IPv6 host
// candidates cleanly alongside IPv4).
type addrFamily uint8

const (
	familyIPv4 addrFamily = iota + 1
	familyIPv6
)

type candidateSlotPolicy struct {
	TotalMax         int
	ReserveIPv4Srflx int
	ReserveIPv4Relay int
	ReserveIPv6Host  int
	MaxIPv6Host      int
}

func (n *FilteredNet) slotPolicy() candidateSlotPolicy {
	srflxReserve := 0
	if n.stunHost != "" {
		srflxReserve = maxIPv4SrflxSlots
		if srflxReserve >= lend.MaxCandidatesPerSide {
			srflxReserve = lend.MaxCandidatesPerSide - 1
		}
	}
	relayReserve := 0
	if n.turnHost != "" {
		relayReserve = maxIPv4RelaySlots
		if srflxReserve+relayReserve >= lend.MaxCandidatesPerSide {
			relayReserve = max(lend.MaxCandidatesPerSide-1-srflxReserve, 0)
		}
	}
	return candidateSlotPolicy{
		TotalMax:         lend.MaxCandidatesPerSide,
		ReserveIPv4Srflx: srflxReserve,
		ReserveIPv4Relay: relayReserve,
		ReserveIPv6Host:  0, // IPv6 host fills remaining slots without displacing IPv4 (spec D3)
		MaxIPv6Host:      maxIPv6HostSlots,
	}
}

// ifacePriorityTier assigns a deterministic priority tier to eligible
// interfaces without blanket-disabling utun or bridge interfaces (spec D1.5).
func ifacePriorityTier(ifc *transport.Interface) int {
	if ifc.Flags&net.FlagLoopback != 0 {
		return 3
	}
	lower := strings.ToLower(strings.TrimSpace(ifc.Name))
	if ifc.Flags&net.FlagPointToPoint != 0 ||
		strings.HasPrefix(lower, "utun") ||
		strings.HasPrefix(lower, "tun") ||
		strings.HasPrefix(lower, "wg") ||
		strings.HasPrefix(lower, "tailscale") {
		return 1
	}
	if strings.HasPrefix(lower, "en") ||
		strings.HasPrefix(lower, "eth") ||
		strings.HasPrefix(lower, "wl") {
		return 0
	}
	return 2
}

type candidateAddrRecord struct {
	family addrFamily
	addr   netip.Addr
	prefix netip.Prefix
	raw    net.Addr
}

type eligibleIface struct {
	raw   *transport.Interface
	tier  int
	isP2P bool
	v4    []candidateAddrRecord
	v6    []candidateAddrRecord
}

// FilteredNet is the repo-owned transport.Net passed to pion/ice AgentConfig
// (spec §§2, 3, 7, D1.5, D1.6, D3). It enforces:
//   - Interfaces() returns ONLY eligible local unicast IPv4 and ordinary
//     global-unicast IPv6 (2000::/3) addresses selected stably per eligible
//     interface × address family (dropping loopback, link-local/zoned,
//     multicast, broadcast, unspecified, ULA, NAT64, documentation, BMWG,
//     Teredo, 6to4, discard, 198.18.0.0/15, and every address on any utun
//     interface carrying 198.18.0.0/15). IPv6 host slots (<=1/iface, <=2/side)
//     never displace IPv4 slots.
//   - ListenUDP accepts ONLY enumerated local IPv4/IPv6 addresses with port 0.
//   - ListenTCP, ListenPacket, Dial, DialUDP, DialTCP, mDNS, IPv6 STUN, and
//     non-STUN DNS are strictly refused; STUN DNS answers are IPv4-only and
//     filtered against denied ranges.
//   - STUN srflx responses are IPv4-only and bounded to <=2 distinct egress IPs
//     so ICE internal local candidates stay <=8 and pairs <=64.
//   - Optional baseNet / lookupIP allow hermetic tests to inject virtual
//     networks and DNS answers while still enforcing all filtering.
type FilteredNet struct {
	baseNet           transport.Net // nil => real OS net
	lookupIP          func(ctx context.Context, network, host string) ([]net.IP, error)
	dnsCtx            context.Context
	cancelDNS         context.CancelFunc
	allowLoopback     bool
	stunHost          string // normalized lowercase host, empty when STUN disabled
	stunPort          int
	stunGatherTimeout time.Duration
	maxSTUNSrflx      int
	turnHost          string // normalized lowercase owner-only TURN/UDP host, empty when disabled
	turnPort          int
	frames            atomic.Pointer[chan datagram] // where its sockets put route frames

	mu                sync.Mutex
	enumerated        bool
	ifaces            []*transport.Interface
	allowedBind       map[netip.Addr]bool
	allowedIPv4Count  int
	allowedIPv6Count  int
	localPrefixes     map[netip.Addr][]localPrefixEntry
	connsByAddr       map[netip.AddrPort]*pinnedUDPConn
	openedConns       []*pinnedUDPConn
	turnSlotsReserved int
	turnConns         []*turnOuterPacketConn
	turnConnsByAlloc  map[netip.AddrPort]*turnOuterPacketConn
	signaledAllocs    map[netip.AddrPort]struct{}

	egressMu   sync.Mutex
	peerEgress map[egressFlow]bool // last send to a peer: true when the OS had no route

	remoteMu           sync.Mutex
	maxRemoteEndpoints int
	reservedRemoteV4   int
	remoteV6Count      int
	remoteEndpoints    map[netip.AddrPort]struct{}

	stunMu             sync.Mutex
	stunServerAddrs    map[netip.AddrPort]struct{}
	stunResolvedIPs    []netip.Addr
	stunNextIdx        int
	stunAdmittedEgress map[netip.Addr]*pinnedUDPConn
	stunAdmittedConns  map[*pinnedUDPConn]netip.Addr
	turnServerAddrs    map[netip.AddrPort]struct{}
	turnResolvedIPs    []netip.Addr
	turnNextIdx        int

	udpSocketsOpened       atomic.Int64
	udp6SocketsOpened      atomic.Int64
	turnSocketsOpened      atomic.Int64
	dnsLookups             atomic.Int64
	refusedOps             atomic.Int64
	stunDNSRefused         atomic.Int64
	turnDNSRefused         atomic.Int64
	turnDNSFailed          atomic.Int64
	stunRequestsSent       atomic.Int64
	turnAllocRequests      atomic.Int64
	turnPrivatePeerBlocked atomic.Int64
	stunResponsesAdmitted  atomic.Int64
	stunResponsesRejected  atomic.Int64
	remoteEndpointsDrop    atomic.Int64
}

var _ transport.Net = (*FilteredNet)(nil)

// FilteredNetConfig configures a repo-owned FilteredNet.
type FilteredNetConfig struct {
	// Context binds STUN DNS lookups so attempt cancellation or teardown
	// aborts blocked DNS promptly (spec D1.6). Nil defaults to context.Background().
	Context context.Context
	// BaseNet optionally replaces real OS sockets/interfaces for hermetic tests.
	BaseNet transport.Net
	// LookupIP optionally replaces net.DefaultResolver.LookupIP for STUN host
	// resolution in hermetic tests. Production leaves this nil.
	LookupIP func(ctx context.Context, network, host string) ([]net.IP, error)
	// AllowLoopback permits 127.0.0.0/8 in hermetic loopback tests ONLY.
	// Production callers always leave this false.
	AllowLoopback bool
	// STUNHost and STUNPort name the sole external host:port allowed for DNS
	// resolution when STUN is enabled. Leave STUNHost empty when STUN is off.
	STUNHost          string
	STUNPort          int
	STUNGatherTimeout time.Duration
	// TURNHost and TURNPort name the sole owner-only TURN/UDP server allowed
	// for post-Grant UDP4 resolution and ListenPacket TURN allocation. Empty
	// when TURN is disabled (always empty on Caller, forced relay, or direct).
	TURNHost string
	TURNPort int
}

// NewFilteredNet constructs a repo-owned FilteredNet. Production code only
// invokes this behind the GrantedPath Pre-Grant gate.
func NewFilteredNet(cfg FilteredNetConfig) *FilteredNet {
	stunHost := strings.ToLower(strings.TrimSpace(cfg.STUNHost))
	turnHost := strings.ToLower(strings.TrimSpace(cfg.TURNHost))
	maxSrflx := 0
	if stunHost != "" {
		maxSrflx = maxIPv4SrflxSlots
	}
	parent := cfg.Context
	if parent == nil {
		parent = context.Background()
	}
	dnsCtx, cancelDNS := context.WithCancel(parent)
	n := &FilteredNet{
		baseNet:            cfg.BaseNet,
		lookupIP:           cfg.LookupIP,
		dnsCtx:             dnsCtx,
		cancelDNS:          cancelDNS,
		allowLoopback:      cfg.AllowLoopback,
		stunHost:           stunHost,
		stunPort:           cfg.STUNPort,
		stunGatherTimeout:  cfg.STUNGatherTimeout,
		maxSTUNSrflx:       maxSrflx,
		turnHost:           turnHost,
		turnPort:           cfg.TURNPort,
		allowedBind:        map[netip.Addr]bool{},
		localPrefixes:      map[netip.Addr][]localPrefixEntry{},
		peerEgress:         map[egressFlow]bool{},
		connsByAddr:        map[netip.AddrPort]*pinnedUDPConn{},
		turnConnsByAlloc:   map[netip.AddrPort]*turnOuterPacketConn{},
		signaledAllocs:     map[netip.AddrPort]struct{}{},
		remoteEndpoints:    map[netip.AddrPort]struct{}{},
		stunServerAddrs:    map[netip.AddrPort]struct{}{},
		stunAdmittedEgress: map[netip.Addr]*pinnedUDPConn{},
		stunAdmittedConns:  map[*pinnedUDPConn]netip.Addr{},
		turnServerAddrs:    map[netip.AddrPort]struct{}{},
	}
	frames := make(chan datagram, frameQueue)
	n.frames.Store(&frames)
	return n
}

func (n *FilteredNet) stunTimeout() time.Duration {
	if n.stunGatherTimeout > 0 {
		return n.stunGatherTimeout
	}
	return lend.DefaultSTUNGatherTimeout
}

// CancelDNS cancels any in-flight STUN DNS lookup immediately.
func (n *FilteredNet) CancelDNS() {
	if n != nil && n.cancelDNS != nil {
		n.cancelDNS()
	}
}

// SetMaxRemoteEndpoints bounds the total number of distinct remote peer
// endpoints admitted across both signaled candidates and inbound STUN prflx
// checks (spec D1.5, keeping local*remote pairs <= 64).
func (n *FilteredNet) SetMaxRemoteEndpoints(limit int) {
	if limit < 0 {
		limit = 0
	}
	n.remoteMu.Lock()
	n.maxRemoteEndpoints = limit
	n.remoteMu.Unlock()
}

// SetRemoteIPv4SrflxReserve reserves slots in the shared remote-endpoint
// budget for pending Wave 2 IPv4 srflx candidates so signaled or inbound
// IPv6 endpoints never displace Wave 2 IPv4 srflx (spec D3).
func (n *FilteredNet) SetRemoteIPv4SrflxReserve(reserve int) {
	if reserve < 0 {
		reserve = 0
	}
	n.remoteMu.Lock()
	n.reservedRemoteV4 = reserve
	n.remoteMu.Unlock()
}

// AdmitRemoteEndpoint admits a canonical remote endpoint into the shared
// signaled+prflx budget. If ap is already admitted (e.g. prflx -> srflx at
// the exact same ip:port), its existing slot is reused and true is returned.
// IPv6 remote endpoints are additionally capped at <= maxIPv6HostSlots (2) and
// cannot consume slots reserved for pending Wave 2 IPv4 srflx (spec D3).
func (n *FilteredNet) AdmitRemoteEndpoint(ap netip.AddrPort) bool {
	if !ap.IsValid() || ap.Addr().Zone() != "" {
		return false
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.remoteMu.Lock()
	defer n.remoteMu.Unlock()
	if _, exists := n.remoteEndpoints[norm]; exists {
		return true
	}
	if norm.Addr().Is6() {
		if n.remoteV6Count >= maxIPv6HostSlots {
			n.remoteEndpointsDrop.Add(1)
			return false
		}
		if n.maxRemoteEndpoints > 0 {
			v6TotalLimit := n.maxRemoteEndpoints - n.reservedRemoteV4
			if v6TotalLimit < 0 {
				v6TotalLimit = 0
			}
			if len(n.remoteEndpoints) >= v6TotalLimit {
				n.remoteEndpointsDrop.Add(1)
				return false
			}
		}
	}
	if n.maxRemoteEndpoints > 0 && len(n.remoteEndpoints) >= n.maxRemoteEndpoints {
		n.remoteEndpointsDrop.Add(1)
		return false
	}
	n.remoteEndpoints[norm] = struct{}{}
	if norm.Addr().Is6() {
		n.remoteV6Count++
	}
	return true
}

// AdmittedRemoteEndpointCount returns how many distinct remote endpoints have
// been admitted across signaled candidates and prflx checks.
func (n *FilteredNet) AdmittedRemoteEndpointCount() int {
	n.remoteMu.Lock()
	defer n.remoteMu.Unlock()
	return len(n.remoteEndpoints)
}

// UDPSocketsOpened returns how many UDP sockets this FilteredNet opened.
func (n *FilteredNet) UDPSocketsOpened() int64 { return n.udpSocketsOpened.Load() }

// UDP6SocketsOpened returns how many udp6 sockets this FilteredNet opened.
func (n *FilteredNet) UDP6SocketsOpened() int64 { return n.udp6SocketsOpened.Load() }

// DNSLookups returns how many non-literal STUN host resolutions occurred.
func (n *FilteredNet) DNSLookups() int64 { return n.dnsLookups.Load() }

// RefusedOps returns how many forbidden network operations were blocked.
func (n *FilteredNet) RefusedOps() int64 { return n.refusedOps.Load() }

// STUNDNSRefused returns how many STUN DNS lookups failed closed because all
// answers fell in denied IP ranges.
func (n *FilteredNet) STUNDNSRefused() int64 { return n.stunDNSRefused.Load() }

// STUNRequestsSent returns how many outbound STUN requests were sent to the
// resolved local STUN server.
func (n *FilteredNet) STUNRequestsSent() int64 { return n.stunRequestsSent.Load() }

// TURNSocketsOpened returns how many owner-only outer TURN UDP sockets were opened.
func (n *FilteredNet) TURNSocketsOpened() int64 { return n.turnSocketsOpened.Load() }

// TURNDNSRefused returns how many TURN DNS lookups failed closed because all
// answers fell in denied IP ranges.
func (n *FilteredNet) TURNDNSRefused() int64 { return n.turnDNSRefused.Load() }

// TURNDNSFailed returns how many TURN DNS lookups failed (error or denied IPs).
func (n *FilteredNet) TURNDNSFailed() int64 { return n.turnDNSFailed.Load() }

// TURNAllocRequests returns how many outbound TURN Allocate requests were sent.
func (n *FilteredNet) TURNAllocRequests() int64 { return n.turnAllocRequests.Load() }

// TURNPrivatePeersBlocked returns how many TURN CreatePermission / ChannelBind /
// SendIndication packets targeting private or CGNAT peers were blocked.
func (n *FilteredNet) TURNPrivatePeersBlocked() int64 { return n.turnPrivatePeerBlocked.Load() }

func (n *FilteredNet) registerTURNAllocConn(allocAP netip.AddrPort, c *turnOuterPacketConn) {
	if n == nil || c == nil || !allocAP.IsValid() {
		return
	}
	norm := netip.AddrPortFrom(allocAP.Addr().Unmap(), allocAP.Port())
	n.mu.Lock()
	n.turnConnsByAlloc[norm] = c
	_, alreadySignaled := n.signaledAllocs[norm]
	n.mu.Unlock()
	if alreadySignaled {
		c.signaled.Store(true)
	}
}

// MarkRelayAllocSignaled opens outbound TURN peer connectivity checks STRICTLY
// for the specific relayed allocation address that was actually flushed to the
// peer on /v1/lend (G4S1-F4), preventing unadvertised/late allocations from
// sending peer checks or racing ahead of Wave 1/2.
func (n *FilteredNet) MarkRelayAllocSignaled(allocAP netip.AddrPort) {
	if n == nil || !allocAP.IsValid() {
		return
	}
	norm := netip.AddrPortFrom(allocAP.Addr().Unmap(), allocAP.Port())
	n.mu.Lock()
	n.signaledAllocs[norm] = struct{}{}
	tc := n.turnConnsByAlloc[norm]
	n.mu.Unlock()
	if tc != nil {
		tc.signaled.Store(true)
	}
}

// AbortTURNPeerOps immediately rejects any in-flight or new TURN peer
// operations (CreatePermission, ChannelBind, SendIndication, ChannelData) on
// outer TURN sockets so pion/turn aborts blocked CreatePermission retransmits
// immediately on cancel/teardown while leaving Refresh (Lifetime=0 deallocation)
// unblocked (G4S1-F3).
func (n *FilteredNet) AbortTURNPeerOps() {
	if n == nil {
		return
	}
	n.mu.Lock()
	conns := append([]*turnOuterPacketConn(nil), n.turnConns...)
	n.mu.Unlock()
	for _, tc := range conns {
		if tc != nil {
			tc.peerOpsAborted.Store(true)
		}
	}
}

// egressFlow is one local socket's traffic to one peer endpoint.
type egressFlow struct{ local, remote netip.AddrPort }

func (n *FilteredNet) notePeerSend(c *pinnedUDPConn, addr net.Addr, err error) {
	noRoute := errors.Is(err, syscall.EHOSTUNREACH)
	if n == nil || (err != nil && !noRoute) {
		return
	}
	remote, ok := parseUDPAddrPort(addr)
	if !ok {
		return
	}
	local, ok := parseUDPAddrPort(c.inner.LocalAddr())
	if !ok {
		return
	}
	n.egressMu.Lock()
	n.peerEgress[egressFlow{local, remote}] = noRoute
	n.egressMu.Unlock()
}

// LocalNetworkDenied reports that the OS refuses every on-link peer this
// attempt last sent to with EHOSTUNREACH. macOS Local Network Privacy does
// this to a worker whose SSH session closed: the first datagram to a peer
// leaves, every later one is refused, and off-link traffic (STUN) still works.
func (n *FilteredNet) LocalNetworkDenied() bool {
	n.egressMu.Lock()
	flows := maps.Clone(n.peerEgress)
	n.egressMu.Unlock()
	denied := false
	for f, noRoute := range flows {
		if !n.IsOnLink(f.local.Addr().String(), f.remote.Addr().String()) {
			continue
		}
		if !noRoute {
			return false
		}
		denied = true
	}
	return denied
}

// CloseAll closes every UDP socket opened through this FilteredNet and cancels
// any in-flight STUN/TURN DNS lookup.
func (n *FilteredNet) CloseAll() {
	n.CancelDNS()
	n.mu.Lock()
	conns := n.openedConns
	turnConns := n.turnConns
	n.openedConns = nil
	n.turnConns = nil
	n.turnSlotsReserved = 0
	n.connsByAddr = map[netip.AddrPort]*pinnedUDPConn{}
	n.turnConnsByAlloc = map[netip.AddrPort]*turnOuterPacketConn{}
	n.signaledAllocs = map[netip.AddrPort]struct{}{}
	n.mu.Unlock()
	for _, c := range conns {
		if c != nil {
			_ = c.shut()
		}
	}
	for _, tc := range turnConns {
		if tc != nil {
			_ = tc.Close()
		}
	}
}

// keep gives the open sockets to a Route: from now on ICE closes only its half
// of them.
func (n *FilteredNet) keep() []*pinnedUDPConn {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []*pinnedUDPConn
	for _, c := range n.openedConns {
		if c.kept.Store(true); !c.dead.Load() {
			c.read()
			out = append(out, c)
		}
	}
	return out
}

// renew looks at the local addresses again, closes the sockets on those that
// are gone and opens one on each that has none, under the rules every socket
// was opened by. It returns the sockets a Route may use.
func (n *FilteredNet) renew() ([]*pinnedUDPConn, error) {
	n.mu.Lock()
	n.enumerated = false
	n.mu.Unlock()
	if _, err := n.Interfaces(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	missing := maps.Clone(n.allowedBind)
	n.openedConns = slices.DeleteFunc(n.openedConns, func(c *pinnedUDPConn) bool {
		at, ok := parseUDPAddrPort(c.inner.LocalAddr())
		if ok && n.allowedBind[at.Addr()] && !c.dead.Load() {
			delete(missing, at.Addr())
			return false
		}
		delete(n.connsByAddr, at)
		_ = c.shut()
		return true
	})
	n.mu.Unlock()
	for a := range missing {
		network := "udp4"
		if a.Is6() {
			network = "udp6"
		}
		// An address that went again meanwhile is the next renewal's.
		_, _ = n.ListenUDP(network, &net.UDPAddr{IP: a.AsSlice()})
	}
	return n.keep(), nil
}

// LookupUDPConn returns the underlying UDPConn bound to addr (host:port), if any.
func (n *FilteredNet) LookupUDPConn(addr string) transport.UDPConn {
	ap, err := netip.ParseAddrPort(strings.TrimSpace(addr))
	if err != nil {
		return nil
	}
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.mu.Lock()
	defer n.mu.Unlock()
	c := n.connsByAddr[ap]
	if c == nil {
		return nil
	}
	return c.inner
}

func (n *FilteredNet) lookupPinnedConn(ap netip.AddrPort) *pinnedUDPConn {
	if !ap.IsValid() {
		return nil
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.connsByAddr[norm]
}

// PinSelectedPair synchronously pins the exact local UDP socket carrying the
// selected pair so that WriteTo/WriteToUDP/WriteMsgUDP refuse any destination
// other than remoteAddr and ReadFrom/ReadFromUDP/ReadMsgUDP ignore packets from
// any other source (spec §2, D1.2). Simultaneously blocks all non-STUN datagrams
// (such as route frames) on every other opened UDP socket so no frame
// can leak onto an unpinned socket even if pion switches selectedPair before the
// asynchronous OnSelectedCandidatePairChange callback fires.
//
// localAddr MUST be the real bound local socket address (the host address for
// host candidates, or the revealed RelatedAddress for srflx candidates). If
// localAddr does not match an exact bound socket in connsByAddr, PinSelectedPair
// fails closed rather than guessing by peer-observation heuristics.
func (n *FilteredNet) PinSelectedPair(localAddr, remoteAddr *net.UDPAddr) (transport.UDPConn, bool) {
	locAP, ok := parseUDPAddrPort(localAddr)
	if !ok || locAP.Addr().IsUnspecified() {
		return nil, false
	}
	remAP, ok := parseUDPAddrPort(remoteAddr)
	if !ok || remAP.Addr().IsUnspecified() {
		return nil, false
	}
	if locAP.Addr().Is4() != remAP.Addr().Is4() {
		return nil, false
	}

	n.mu.Lock()
	c := n.connsByAddr[locAP]
	if c == nil {
		n.mu.Unlock()
		return nil, false
	}
	c.pin.Store(&remAP)
	for _, other := range n.openedConns {
		if other != nil && other != c {
			other.blockNonSTUN.Store(true)
		}
	}
	// Block relayed peer data on every unused TURN socket while keeping
	// Refresh (including Lifetime=0 deallocation) allowed (G4S1-F5).
	for _, tc := range n.turnConns {
		if tc != nil {
			tc.blockRelayedData.Store(true)
		}
	}
	n.mu.Unlock()
	return c.inner, true
}

// PinSelectedRelayPair locks the inner relayed peer endpoint ONLY on the exact
// outer TURN UDP socket owning localAllocAP (without pinning the outer socket
// away from the TURN server, so TURN Refresh / Data / Deallocate continue
// uninterrupted), blocks relayed data on every other TURN socket, and blocks
// all non-STUN datagrams on every direct UDP socket so no route frame can
// leak onto direct or non-selected sockets (v0.7.0 spec §1 D4, G4S1-F5).
// Returns that exact outer UDPConn for SetReadBuffer/SetWriteBuffer forwarding.
func (n *FilteredNet) PinSelectedRelayPair(localAllocAP, remoteAP netip.AddrPort) (transport.UDPConn, bool) {
	if !localAllocAP.IsValid() || localAllocAP.Addr().Zone() != "" || !remoteAP.IsValid() || remoteAP.Addr().Zone() != "" {
		return nil, false
	}
	allocNorm := netip.AddrPortFrom(localAllocAP.Addr().Unmap(), localAllocAP.Port())
	remNorm := netip.AddrPortFrom(remoteAP.Addr().Unmap(), remoteAP.Port())
	if !allocNorm.Addr().Is4() || !remNorm.Addr().Is4() || !IsPublicRoutableIPv4(remNorm.Addr()) || !IsAllowedRemotePort(int(remNorm.Port())) {
		return nil, false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	target := n.turnConnsByAlloc[allocNorm]
	if target == nil {
		return nil, false
	}
	cp := remNorm
	target.innerPeerPin.Store(&cp)
	for _, tc := range n.turnConns {
		if tc != nil && tc != target {
			tc.blockRelayedData.Store(true)
		}
	}
	for _, other := range n.openedConns {
		if other != nil {
			other.blockNonSTUN.Store(true)
		}
	}
	return target.inner, true
}

func (n *FilteredNet) recordSTUNServerAddr(ap netip.AddrPort) {
	if !ap.IsValid() {
		return
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.stunMu.Lock()
	n.stunServerAddrs[norm] = struct{}{}
	n.stunMu.Unlock()
}

func (n *FilteredNet) isSTUNServerAddr(ap netip.AddrPort) bool {
	if !ap.IsValid() {
		return false
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.stunMu.Lock()
	_, ok := n.stunServerAddrs[norm]
	n.stunMu.Unlock()
	return ok
}

func (n *FilteredNet) recordTURNServerAddr(ap netip.AddrPort) {
	if !ap.IsValid() {
		return
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.stunMu.Lock()
	n.turnServerAddrs[norm] = struct{}{}
	n.stunMu.Unlock()
}

func (n *FilteredNet) isTURNServerAddr(ap netip.AddrPort) bool {
	if !ap.IsValid() {
		return false
	}
	norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	n.stunMu.Lock()
	_, ok := n.turnServerAddrs[norm]
	n.stunMu.Unlock()
	return ok
}

func (n *FilteredNet) isConfiguredServerAddr(ap netip.AddrPort) bool {
	return n.isSTUNServerAddr(ap) || n.isTURNServerAddr(ap)
}

func (n *FilteredNet) admitSTUNEgress(c *pinnedUDPConn, egressIP netip.Addr) bool {
	egressIP = egressIP.Unmap()
	if !egressIP.Is4() {
		n.stunResponsesRejected.Add(1)
		return false
	}
	n.stunMu.Lock()
	defer n.stunMu.Unlock()
	if _, already := n.stunAdmittedConns[c]; already {
		return true
	}
	if _, dup := n.stunAdmittedEgress[egressIP]; dup {
		n.stunResponsesRejected.Add(1)
		return false
	}
	if len(n.stunAdmittedEgress) >= n.maxSTUNSrflx {
		n.stunResponsesRejected.Add(1)
		return false
	}
	n.stunAdmittedEgress[egressIP] = c
	n.stunAdmittedConns[c] = egressIP
	n.stunResponsesAdmitted.Add(1)
	return true
}

// EligibleLocalIPCount returns the total number of eligible local unicast IPv4
// and global-unicast IPv6 addresses selected by Interfaces().
func (n *FilteredNet) EligibleLocalIPCount() (int, error) {
	if _, err := n.Interfaces(); err != nil {
		return 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.allowedBind), nil
}

// EligibleLocalIPCounts returns the selected local IPv4 and IPv6 host counts.
func (n *FilteredNet) EligibleLocalIPCounts() (ipv4Count, ipv6Count int, err error) {
	if _, err := n.Interfaces(); err != nil {
		return 0, 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.allowedIPv4Count, n.allowedIPv6Count, nil
}

func (n *FilteredNet) onLink(c *pinnedUDPConn, peer netip.AddrPort) bool {
	at, ok := parseUDPAddrPort(c.inner.LocalAddr())
	return ok && n.IsOnLink(at.Addr().String(), peer.Addr().String())
}

// IsOnLink reports whether remoteIPStr falls within the on-link prefix of the
// non-point-to-point local interface holding localIPStr (spec §4 rule 8, D3).
func (n *FilteredNet) IsOnLink(localIPStr, remoteIPStr string) bool {
	locAddr, err := netip.ParseAddr(strings.TrimSpace(localIPStr))
	if err != nil || locAddr.Zone() != "" {
		return false
	}
	locAddr = locAddr.Unmap()
	remAddr, err := netip.ParseAddr(strings.TrimSpace(remoteIPStr))
	if err != nil || remAddr.Zone() != "" {
		return false
	}
	remAddr = remAddr.Unmap()
	if locAddr.Is4() != remAddr.Is4() {
		return false
	}

	n.mu.Lock()
	entries := append([]localPrefixEntry(nil), n.localPrefixes[locAddr]...)
	n.mu.Unlock()

	hostBits := 32
	if locAddr.Is6() {
		hostBits = 128
	}
	for _, e := range entries {
		if e.pointToPoint {
			continue
		}
		if e.prefix.Bits() >= hostBits {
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

	filtered, allowedBind, localPrefixes, v4Count, v6Count := n.selectStableInterfaceSlots(rawIfaces)

	n.mu.Lock()
	if !n.enumerated {
		n.ifaces = filtered
		n.allowedBind = allowedBind
		n.allowedIPv4Count = v4Count
		n.allowedIPv6Count = v6Count
		n.localPrefixes = localPrefixes
		n.enumerated = true
	}
	out := append([]*transport.Interface(nil), n.ifaces...)
	n.mu.Unlock()
	return out, nil
}

// selectStableInterfaceSlots filters rawIfaces and allocates candidate slots
// deterministically per eligible interface × address family (spec D1.5, D3).
// Pass 1 grants one primary IPv4 address per eligible interface in deterministic
// priority-tier order; Pass 2 fills any remaining IPv4 host slots with secondary
// aliases (reserving <=2 slots for distinct-egress IPv4 srflx when STUN is
// enabled); Pass 3 grants at most one ordinary global-unicast IPv6 host address
// per interface (<=2 per side) strictly from slots remaining after IPv4 host +
// reserved IPv4 srflx, never displacing IPv4 slots and keeping local candidates <=8.
func (n *FilteredNet) selectStableInterfaceSlots(
	rawIfaces []*transport.Interface,
) ([]*transport.Interface, map[netip.Addr]bool, map[netip.Addr][]localPrefixEntry, int, int) {
	policy := n.slotPolicy()
	maxIPv4Host := policy.TotalMax - policy.ReserveIPv4Srflx - policy.ReserveIPv4Relay
	if maxIPv4Host < 1 && policy.TotalMax >= 1 {
		maxIPv4Host = 1
	}

	var candidates []eligibleIface
	for _, ifc := range rawIfaces {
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
		// Drop any utun carrying a 198.18.0.0/15 TUN fake-IP address (spec §3, D3).
		// Refuses EVERY address on that interface, including any global IPv6.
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

		isP2P := ifc.Flags&net.FlagPointToPoint != 0 || isUTUNName(ifc.Name)
		seenOnIface := map[netip.Addr]bool{}
		var v4Recs []candidateAddrRecord
		var v6Recs []candidateAddrRecord
		for _, a := range addrs {
			var (
				ip     net.IP
				zone   string
				ipNet  *net.IPNet
				prefix netip.Prefix
			)
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
				ipNet = v
			case *net.IPAddr:
				ip = v.IP
				zone = v.Zone
			default:
				continue
			}
			if zone != "" || ip == nil {
				continue
			}
			rawAddr, ok := netip.AddrFromSlice(ip)
			if !ok {
				continue
			}
			addr := rawAddr.Unmap()
			if seenOnIface[addr] {
				continue
			}

			if addr.Is4() {
				ip4 := net.IP(addr.AsSlice())
				if !isAllowedLocalIPv4(ip4, n.allowLoopback) {
					continue
				}
				seenOnIface[addr] = true
				var outAddr net.Addr
				if ipNet != nil {
					ones, bits := ipNet.Mask.Size()
					if bits == 128 && ones >= 96 {
						ones -= 96
						bits = 32
					}
					if bits == 32 && ones >= 0 && ones <= 32 {
						if p, perr := addr.Prefix(ones); perr == nil {
							prefix = p
						}
						outAddr = &net.IPNet{IP: ip4, Mask: net.CIDRMask(ones, 32)}
					} else {
						outAddr = &net.IPAddr{IP: ip4}
					}
				} else {
					outAddr = &net.IPAddr{IP: ip4}
				}
				v4Recs = append(v4Recs, candidateAddrRecord{
					family: familyIPv4,
					addr:   addr,
					prefix: prefix,
					raw:    outAddr,
				})
				continue
			}

			if addr.Is6() {
				if !isAllowedGlobalIPv6Addr(addr) {
					continue
				}
				seenOnIface[addr] = true
				ip6 := net.IP(addr.AsSlice())
				var outAddr net.Addr
				if ipNet != nil {
					ones, bits := ipNet.Mask.Size()
					if bits == 128 && ones >= 0 && ones <= 128 {
						if p, perr := addr.Prefix(ones); perr == nil {
							prefix = p
						}
						outAddr = &net.IPNet{IP: ip6, Mask: net.CIDRMask(ones, 128)}
					} else {
						outAddr = &net.IPAddr{IP: ip6}
					}
				} else {
					outAddr = &net.IPAddr{IP: ip6}
				}
				v6Recs = append(v6Recs, candidateAddrRecord{
					family: familyIPv6,
					addr:   addr,
					prefix: prefix,
					raw:    outAddr,
				})
			}
		}
		if len(v4Recs) == 0 && len(v6Recs) == 0 {
			continue
		}
		sort.Slice(v4Recs, func(i, j int) bool {
			return v4Recs[i].addr.Compare(v4Recs[j].addr) < 0
		})
		sort.Slice(v6Recs, func(i, j int) bool {
			return v6Recs[i].addr.Compare(v6Recs[j].addr) < 0
		})
		candidates = append(candidates, eligibleIface{
			raw:   ifc,
			tier:  ifacePriorityTier(ifc),
			isP2P: isP2P,
			v4:    v4Recs,
			v6:    v6Recs,
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].tier != candidates[j].tier {
			return candidates[i].tier < candidates[j].tier
		}
		if candidates[i].raw.Index != candidates[j].raw.Index {
			return candidates[i].raw.Index < candidates[j].raw.Index
		}
		return candidates[i].raw.Name < candidates[j].raw.Name
	})

	allowedBind := map[netip.Addr]bool{}
	localPrefixes := map[netip.Addr][]localPrefixEntry{}
	chosen := make([][]candidateAddrRecord, len(candidates))
	v4Count := 0
	v6Count := 0

	addAddr := func(idx int, rec candidateAddrRecord) bool {
		if allowedBind[rec.addr] {
			return false
		}
		allowedBind[rec.addr] = true
		if rec.prefix.IsValid() {
			localPrefixes[rec.addr] = append(localPrefixes[rec.addr], localPrefixEntry{
				prefix:       rec.prefix,
				pointToPoint: candidates[idx].isP2P,
			})
		}
		chosen[idx] = append(chosen[idx], rec)
		return true
	}

	// Pass 1: 1 primary IPv4 address per eligible interface in deterministic order.
	for i := range candidates {
		if v4Count >= maxIPv4Host {
			break
		}
		for _, rec := range candidates[i].v4 {
			if addAddr(i, rec) {
				v4Count++
				break
			}
		}
	}

	// Pass 2: fill any remaining IPv4 host slots with secondary aliases.
	for i := range candidates {
		if v4Count >= maxIPv4Host {
			break
		}
		for _, rec := range candidates[i].v4 {
			if v4Count >= maxIPv4Host {
				break
			}
			if addAddr(i, rec) {
				v4Count++
			}
		}
	}

	// Pass 3: fill up to <=2 global-unicast IPv6 host slots (at most 1 per
	// interface) from remaining slots after IPv4 host + actual IPv4 srflx
	// reserve, NEVER displacing IPv4 host or reserved IPv4 srflx slots (spec D3).
	effectiveSrflxReserve := min(v4Count, policy.ReserveIPv4Srflx)
	effectiveRelayReserve := min(v4Count, policy.ReserveIPv4Relay)
	remainingForV6 := policy.TotalMax - v4Count - effectiveSrflxReserve - effectiveRelayReserve
	maxV6 := min(policy.MaxIPv6Host, remainingForV6)
	if maxV6 < 0 {
		maxV6 = 0
	}
	for i := range candidates {
		if v6Count >= maxV6 {
			break
		}
		for _, rec := range candidates[i].v6 {
			if addAddr(i, rec) {
				v6Count++
				break // strictly at most 1 IPv6 host per interface
			}
		}
	}

	filtered := make([]*transport.Interface, 0, len(candidates))
	for i, recs := range chosen {
		if len(recs) == 0 {
			continue
		}
		ifc := candidates[i].raw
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
		for _, rec := range recs {
			outIface.AddAddress(rec.raw)
		}
		filtered = append(filtered, outIface)
	}
	return filtered, allowedBind, localPrefixes, v4Count, v6Count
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

// ListenUDP enforces that only enumerated local unicast IPv4 or
// global-unicast IPv6 (2000::/3) addresses with port 0 and empty zone may be
// bound (spec §§3, 7, D3).
func (n *FilteredNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	if network != "udp4" && network != "udp6" && network != "udp" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	if locAddr == nil || locAddr.IP == nil || locAddr.Port != 0 || locAddr.Zone != "" {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	rawAddr, ok := netip.AddrFromSlice(locAddr.IP)
	if !ok {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	addr := rawAddr.Unmap()
	if (network == "udp4" && !addr.Is4()) || (network == "udp6" && !addr.Is6()) {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	if addr.IsUnspecified() || !isAllowedLocalIPAddr(addr, n.allowLoopback) {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	// Ensure Interfaces() has been enumerated so allowedBind is populated.
	if _, err := n.Interfaces(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	permitted := n.allowedBind[addr]
	n.mu.Unlock()
	if !permitted {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}

	bindNet := "udp4"
	if addr.Is6() {
		bindNet = "udp6"
	}
	bindIP := net.IP(addr.AsSlice())

	var (
		conn transport.UDPConn
		err  error
	)
	if n.baseNet != nil {
		conn, err = n.baseNet.ListenUDP(bindNet, &net.UDPAddr{IP: bindIP, Port: 0})
	} else {
		conn, err = listenEnumeratedUDP(bindIP, n.allowLoopback)
	}
	if err != nil {
		return nil, err
	}
	wrapped := newPinnedUDPConn(conn, n, addr.Is6())
	n.udpSocketsOpened.Add(1)
	if addr.Is6() {
		n.udp6SocketsOpened.Add(1)
	}
	n.mu.Lock()
	if locAP, ok := parseUDPAddrPort(conn.LocalAddr()); ok {
		n.connsByAddr[locAP] = wrapped
	}
	n.openedConns = append(n.openedConns, wrapped)
	n.mu.Unlock()
	return wrapped, nil
}

// ListenPacket is permitted ONLY for post-Grant, owner-configured TURN/UDP4
// gathering on an enumerated non-wildcard local IPv4 address with literal port
// 0 (v0.7.0 spec §1 D4). It delegates strictly to the single listenEnumeratedUDP
// socket factory and wraps the socket in turnOuterPacketConn so outer UDP goes
// ONLY to the configured resolved TURN server while inner relayed peers are
// guarded and pinned separately. When TURN is disabled (Caller, forced relay,
// forced direct, or unconfigured owner), all ListenPacket calls are refused.
func (n *FilteredNet) ListenPacket(network, address string) (net.PacketConn, error) {
	if n.turnHost == "" || network != "udp4" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil || portStr != "0" {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	rawAddr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil || rawAddr.Zone() != "" {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	addr := rawAddr.Unmap()
	if !addr.Is4() || addr.IsUnspecified() || !isAllowedLocalIPAddr(addr, n.allowLoopback) {
		n.refusedOps.Add(1)
		return nil, errIneligibleBind
	}
	if _, err := n.Interfaces(); err != nil {
		return nil, err
	}
	n.mu.Lock()
	permitted := n.allowedBind[addr]
	if !permitted || n.turnSlotsReserved >= maxIPv4RelaySlots {
		n.mu.Unlock()
		n.refusedOps.Add(1)
		if !permitted {
			return nil, errIneligibleBind
		}
		return nil, errForbiddenNetOp
	}
	n.turnSlotsReserved++
	n.mu.Unlock()

	bindIP := net.IP(addr.AsSlice())
	var conn transport.UDPConn
	if n.baseNet != nil {
		conn, err = n.baseNet.ListenUDP("udp4", &net.UDPAddr{IP: bindIP, Port: 0})
	} else {
		conn, err = listenEnumeratedUDP(bindIP, n.allowLoopback)
	}
	if err != nil {
		n.mu.Lock()
		if n.turnSlotsReserved > 0 {
			n.turnSlotsReserved--
		}
		n.mu.Unlock()
		return nil, err
	}
	wrapped := &turnOuterPacketConn{
		inner:         conn,
		owner:         n,
		chanPeers:     map[uint16]netip.AddrPort{},
		permTxRetries: map[[stun.TransactionIDSize]byte]int{},
	}
	n.udpSocketsOpened.Add(1)
	n.turnSocketsOpened.Add(1)
	n.mu.Lock()
	n.turnConns = append(n.turnConns, wrapped)
	n.mu.Unlock()
	return wrapped, nil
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

func (n *FilteredNet) filterAllowedSTUNIPv4List(ips []net.IP) []netip.Addr {
	seen := make(map[netip.Addr]struct{}, len(ips))
	allowed := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if ip == nil {
			continue
		}
		addr, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		if !addr.Is4() {
			continue
		}
		ip4 := net.IP(addr.AsSlice())
		if !IsAllowedRemoteIPv4(ip4, n.allowLoopback) {
			continue
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		allowed = append(allowed, addr)
	}
	return allowed
}

func (n *FilteredNet) lookupAllowedIPv4List(host string, port int, forSTUN, forTURN bool) ([]netip.Addr, error) {
	if err := n.dnsCtx.Err(); err != nil {
		if forTURN {
			n.turnDNSFailed.Add(1)
		}
		return nil, err
	}
	var (
		ips []net.IP
		err error
	)
	if n.lookupIP != nil {
		ctx, cancel := context.WithTimeout(n.dnsCtx, n.stunTimeout())
		defer cancel()
		ips, err = n.lookupIP(ctx, "ip4", host)
	} else if n.baseNet != nil {
		if port > 0 {
			var u *net.UDPAddr
			u, err = n.baseNet.ResolveUDPAddr("udp4", formatHostPort(host, port))
			if err == nil && u != nil && u.IP != nil {
				ips = []net.IP{u.IP}
			}
		} else {
			var a *net.IPAddr
			a, err = n.baseNet.ResolveIPAddr("ip4", host)
			if err == nil && a != nil && a.IP != nil {
				ips = []net.IP{a.IP}
			}
		}
	} else {
		ctx, cancel := context.WithTimeout(n.dnsCtx, n.stunTimeout())
		defer cancel()
		ips, err = net.DefaultResolver.LookupIP(ctx, "ip4", host)
	}
	if err != nil {
		if forTURN {
			n.turnDNSFailed.Add(1)
		}
		return nil, err
	}
	allowed := n.filterAllowedSTUNIPv4List(ips)
	if len(allowed) == 0 {
		n.refusedOps.Add(1)
		if forSTUN {
			n.stunDNSRefused.Add(1)
		}
		if forTURN {
			n.turnDNSRefused.Add(1)
			n.turnDNSFailed.Add(1)
		}
		return nil, errNoAllowedSTUNAddr
	}
	return allowed, nil
}

// nextAllowedSTUNIPv4 returns the next allowed IPv4 answer from the filtered
// STUN DNS list, rotating across retained allowed answers on subsequent calls
// so multi-interface or retry lookups can try later allowed IPs within budget.
func (n *FilteredNet) nextAllowedSTUNIPv4(host string, port int, rotate, alsoTURN bool) (net.IP, netip.Addr, error) {
	if rotate {
		n.stunMu.Lock()
		if len(n.stunResolvedIPs) > 0 {
			addr := n.stunResolvedIPs[n.stunNextIdx%len(n.stunResolvedIPs)]
			n.stunNextIdx++
			n.stunMu.Unlock()
			if alsoTURN && port > 0 {
				n.recordTURNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
			}
			return net.IP(addr.AsSlice()), addr, nil
		}
		n.stunMu.Unlock()
	}

	allowed, err := n.lookupAllowedIPv4List(host, port, true, alsoTURN)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	if port > 0 {
		for _, a := range allowed {
			n.recordSTUNServerAddr(netip.AddrPortFrom(a, uint16(port)))
			if alsoTURN {
				n.recordTURNServerAddr(netip.AddrPortFrom(a, uint16(port)))
			}
		}
	}
	n.stunMu.Lock()
	if len(n.stunResolvedIPs) == 0 {
		n.stunResolvedIPs = append([]netip.Addr(nil), allowed...)
	}
	if alsoTURN && len(n.turnResolvedIPs) == 0 {
		n.turnResolvedIPs = append([]netip.Addr(nil), allowed...)
	}
	addr := allowed[0]
	if rotate && len(n.stunResolvedIPs) > 0 {
		addr = n.stunResolvedIPs[n.stunNextIdx%len(n.stunResolvedIPs)]
		n.stunNextIdx++
	}
	n.stunMu.Unlock()
	return net.IP(addr.AsSlice()), addr, nil
}

func (n *FilteredNet) nextAllowedTURNIPv4(host string, port int, rotate bool) (net.IP, netip.Addr, error) {
	if rotate {
		n.stunMu.Lock()
		if len(n.turnResolvedIPs) > 0 {
			addr := n.turnResolvedIPs[n.turnNextIdx%len(n.turnResolvedIPs)]
			n.turnNextIdx++
			n.stunMu.Unlock()
			return net.IP(addr.AsSlice()), addr, nil
		}
		n.stunMu.Unlock()
	}

	allowed, err := n.lookupAllowedIPv4List(host, port, false, true)
	if err != nil {
		return nil, netip.Addr{}, err
	}
	if port > 0 {
		for _, a := range allowed {
			n.recordTURNServerAddr(netip.AddrPortFrom(a, uint16(port)))
		}
	}
	n.stunMu.Lock()
	if len(n.turnResolvedIPs) == 0 {
		n.turnResolvedIPs = append([]netip.Addr(nil), allowed...)
	}
	addr := allowed[0]
	if rotate && len(n.turnResolvedIPs) > 0 {
		addr = n.turnResolvedIPs[n.turnNextIdx%len(n.turnResolvedIPs)]
		n.turnNextIdx++
	}
	n.stunMu.Unlock()
	return net.IP(addr.AsSlice()), addr, nil
}

func (n *FilteredNet) ResolveIPAddr(network, address string) (*net.IPAddr, error) {
	if network != "ip4" && network != "ip" {
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	trimmed := strings.TrimSpace(address)
	if ip := net.ParseIP(trimmed); ip != nil {
		if allowed := n.filterAllowedSTUNIPv4List([]net.IP{ip}); len(allowed) > 0 {
			return &net.IPAddr{IP: net.IP(allowed[0].AsSlice())}, nil
		}
		n.refusedOps.Add(1)
		return nil, errForbiddenNetOp
	}
	matchesSTUN := n.stunHost != "" && strings.EqualFold(trimmed, n.stunHost)
	matchesTURN := n.turnHost != "" && strings.EqualFold(trimmed, n.turnHost)
	if matchesSTUN {
		n.dnsLookups.Add(1)
		ip4, _, err := n.nextAllowedSTUNIPv4(trimmed, 0, false, matchesTURN)
		if err != nil {
			return nil, err
		}
		return &net.IPAddr{IP: ip4}, nil
	}
	if matchesTURN {
		n.dnsLookups.Add(1)
		ip4, _, err := n.nextAllowedTURNIPv4(trimmed, 0, false)
		if err != nil {
			return nil, err
		}
		return &net.IPAddr{IP: ip4}, nil
	}
	n.refusedOps.Add(1)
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
	matchesSTUN := n.stunHost != "" && strings.EqualFold(host, n.stunHost) && port == n.stunPort
	matchesTURN := n.turnHost != "" && strings.EqualFold(host, n.turnHost) && port == n.turnPort

	// Literal IPv4 addresses are allowed without DNS for ICE connectivity checks
	// and literal STUN/TURN endpoints, subject to the denied-range filter.
	if ip := net.ParseIP(host); ip != nil {
		allowed := n.filterAllowedSTUNIPv4List([]net.IP{ip})
		if len(allowed) == 0 {
			n.refusedOps.Add(1)
			return nil, errForbiddenNetOp
		}
		addr := allowed[0]
		if matchesSTUN {
			n.recordSTUNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
		}
		if matchesTURN {
			n.recordTURNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
		}
		return &net.UDPAddr{IP: net.IP(addr.AsSlice()), Port: port}, nil
	}
	// Hostname resolution is permitted ONLY for the configured local STUN or
	// owner-only TURN host:port. When STUN and TURN share the exact same
	// hostname:port (standard coturn :3478), record BOTH allowlists (G4S1-F8).
	if matchesSTUN {
		n.dnsLookups.Add(1)
		ip4, addr, err := n.nextAllowedSTUNIPv4(host, port, true, matchesTURN)
		if err != nil {
			return nil, err
		}
		n.recordSTUNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
		if matchesTURN {
			n.recordTURNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
		}
		return &net.UDPAddr{IP: ip4, Port: port}, nil
	}
	if matchesTURN {
		n.dnsLookups.Add(1)
		ip4, addr, err := n.nextAllowedTURNIPv4(host, port, true)
		if err != nil {
			return nil, err
		}
		n.recordTURNServerAddr(netip.AddrPortFrom(addr, uint16(port)))
		return &net.UDPAddr{IP: ip4, Port: port}, nil
	}
	n.refusedOps.Add(1)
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

// pinnedUDPConn is one UDP socket of a lease, returned by
// FilteredNet.ListenUDP. It has one reader of its own, which tells route frames
// (first byte 0x80..0xbf, RFC 7983) from ICE's datagrams. The frames go to the
// Route, which alone decides where frames go; ICE never sees them. What
// transport.UDPConn offers is ICE's half: before ICE selects a pair, pin is
// nil, STUN server srflx responses are bounded to <=2 distinct egress IPs, and
// inbound ICE STUN checks share the <=8 remote-endpoint budget with signaled
// candidates (spec D1.5). PinSelectedPair then holds ICE's half of the selected
// socket to the pair's peer, and that of every other to STUN.
type pinnedUDPConn struct {
	inner        transport.UDPConn
	owner        *FilteredNet
	isIPv6       bool
	pin          atomic.Pointer[netip.AddrPort]
	blockNonSTUN atomic.Bool
	sentToSTUN   atomic.Bool

	kept    atomic.Bool // the Route uses the socket: ICE closes its half only
	dead    atomic.Bool // the socket itself is closed
	reading sync.Once
	forICE  chan datagram
	readBy  *deadline.Deadline // of ICE's reads
	over    chan struct{}      // ICE's half has ended
	ended   sync.Once
}

// datagram is what arrived on a socket of a lease.
type datagram struct {
	sock *pinnedUDPConn
	from *net.UDPAddr
	b    []byte
}

const (
	// iceQueue is what ICE may lag behind: a check that is lost comes again.
	iceQueue = 64
	// frameQueue is what the lease may lag behind its route, about a socket's
	// own buffer.
	frameQueue = 1024
	// readAgain is the pause after a read that failed on an open socket.
	readAgain = 10 * time.Millisecond
)

func isRouteFrame(b []byte) bool { return len(b) > 0 && b[0]&0xc0 == 0x80 }

func newPinnedUDPConn(inner transport.UDPConn, owner *FilteredNet, isIPv6 bool) *pinnedUDPConn {
	return &pinnedUDPConn{
		inner: inner, owner: owner, isIPv6: isIPv6,
		forICE: make(chan datagram, iceQueue), readBy: deadline.New(), over: make(chan struct{}),
	}
}

// read starts the socket's reader.
func (c *pinnedUDPConn) read() { c.reading.Do(func() { go c.readLoop() }) }

func (c *pinnedUDPConn) readLoop() {
	defer c.endICE()
	buf := make([]byte, 2048)
	for {
		n, from, err := c.inner.ReadFromUDP(buf)
		if err != nil {
			if c.dead.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(readAgain)
			continue
		}
		to := c.forICE
		if isRouteFrame(buf[:n]) {
			to = *c.owner.frames.Load()
		}
		select {
		case to <- datagram{c, from, bytes.Clone(buf[:n])}:
		default: // as a socket whose buffer is full
		}
	}
}

func (c *pinnedUDPConn) endICE() { c.ended.Do(func() { close(c.over) }) }

// shut closes the socket itself.
func (c *pinnedUDPConn) shut() error {
	c.dead.Store(true)
	c.endICE()
	return c.inner.Close()
}

// sendFrame writes a route frame; only the Route calls it. One that the OS
// refuses is lost like any other: the silence that follows is what counts.
func (c *pinnedUDPConn) sendFrame(b []byte, to netip.AddrPort) {
	_, _ = c.inner.WriteToUDP(b, net.UDPAddrFromAddrPort(to))
}

var _ transport.UDPConn = (*pinnedUDPConn)(nil)

// isSTUNPacket reports whether payload starts with an RFC 5389/8489 STUN
// header (two zero MSBs and magic cookie 0x2112A442 in bytes 4..7).
func isSTUNPacket(payload []byte) bool {
	return len(payload) >= 20 &&
		(payload[0]&0xC0) == 0 &&
		binary.BigEndian.Uint32(payload[4:8]) == 0x2112A442
}

func parseUDPAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	u, ok := addr.(*net.UDPAddr)
	if !ok || u == nil || u.Port <= 0 || u.Port > 65535 || u.Zone != "" {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(u.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	ip = ip.Unmap()
	if !ip.Is4() && !ip.Is6() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, uint16(u.Port)), true
}

func (c *pinnedUDPConn) noteSTUNOutbound(addr net.Addr) {
	if c.isIPv6 || c.owner == nil || c.owner.maxSTUNSrflx <= 0 {
		return
	}
	if ap, ok := parseUDPAddrPort(addr); ok && c.owner.isConfiguredServerAddr(ap) {
		c.sentToSTUN.Store(true)
		c.owner.stunRequestsSent.Add(1)
	}
}

func (c *pinnedUDPConn) admitInboundSTUN(addr net.Addr, payload []byte) bool {
	if c.isIPv6 {
		return true
	}
	if !c.sentToSTUN.Load() || c.owner == nil || c.owner.maxSTUNSrflx <= 0 {
		return true
	}
	ap, ok := parseUDPAddrPort(addr)
	if !ok || !c.owner.isConfiguredServerAddr(ap) {
		return true
	}
	if !stun.IsMessage(payload) {
		return true
	}
	var msg stun.Message
	msg.Raw = payload
	if err := msg.Decode(); err != nil || msg.Type != stun.BindingSuccess {
		return true
	}
	var xorAddr stun.XORMappedAddress
	if err := xorAddr.GetFrom(&msg); err != nil {
		return true
	}
	egress, ok := netip.AddrFromSlice(xorAddr.IP)
	if !ok {
		c.owner.stunResponsesRejected.Add(1)
		return false
	}
	egress = egress.Unmap()
	if !egress.Is4() || !IsAllowedRemoteIPv4(net.IP(egress.AsSlice()), c.owner.allowLoopback) {
		c.owner.stunResponsesRejected.Add(1)
		return false
	}
	return c.owner.admitSTUNEgress(c, egress)
}

func udpAddrMatchesPin(addr net.Addr, want netip.AddrPort) bool {
	ap, ok := parseUDPAddrPort(addr)
	return ok && ap == want
}

type inboundVerdict uint8

const (
	inboundDeliver inboundVerdict = iota
	inboundDrop
	inboundSTUNQuotaErr
)

func (c *pinnedUDPConn) checkInbound(addr net.Addr, payload []byte) inboundVerdict {
	if want := c.pin.Load(); want != nil {
		if !udpAddrMatchesPin(addr, *want) {
			return inboundDrop
		}
		return inboundDeliver
	}
	if c.blockNonSTUN.Load() && !isSTUNPacket(payload) {
		return inboundDrop
	}
	if c.isIPv6 {
		ap, ok := parseUDPAddrPort(addr)
		if !ok || !ap.Addr().Is6() || !isAllowedGlobalIPv6Addr(ap.Addr()) || !IsAllowedRemotePort(int(ap.Port())) {
			return inboundDrop
		}
	}
	if !c.admitInboundSTUN(addr, payload) {
		return inboundSTUNQuotaErr
	}
	// Enforce the shared remote-endpoint budget on inbound peer STUN checks
	// (preventing >8 prflx remote endpoints from pushing pairs over 64).
	if c.owner != nil && isSTUNPacket(payload) {
		if ap, ok := parseUDPAddrPort(addr); ok && !c.owner.isConfiguredServerAddr(ap) {
			if !c.owner.AdmitRemoteEndpoint(ap) {
				return inboundDrop
			}
		}
	}
	return inboundDeliver
}

func (c *pinnedUDPConn) checkOutbound(addr net.Addr, payload []byte) error {
	if want := c.pin.Load(); want != nil {
		if !udpAddrMatchesPin(addr, *want) {
			return errUnpinnedPeerWrite
		}
		return nil
	}
	if c.blockNonSTUN.Load() && !isSTUNPacket(payload) {
		return errUnpinnedPeerWrite
	}
	if c.isIPv6 {
		ap, ok := parseUDPAddrPort(addr)
		if !ok || !ap.Addr().Is6() || !isAllowedGlobalIPv6Addr(ap.Addr()) || !IsAllowedRemotePort(int(ap.Port())) {
			return errForbiddenNetOp
		}
		if c.owner != nil && c.owner.isConfiguredServerAddr(ap) {
			return errForbiddenNetOp
		}
		return nil
	}
	c.noteSTUNOutbound(addr)
	return nil
}

// ReadFromUDP returns the next datagram for ICE.
func (c *pinnedUDPConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	c.read()
	for {
		select {
		case <-c.over:
			return 0, nil, net.ErrClosed
		case <-c.readBy.Done():
			return 0, nil, os.ErrDeadlineExceeded
		case d := <-c.forICE:
			switch c.checkInbound(d.from, d.b) {
			case inboundDrop:
				continue
			case inboundSTUNQuotaErr:
				return 0, nil, errSTUNQuotaExceeded
			default:
				return copy(b, d.b), d.from, nil
			}
		}
	}
}

func (c *pinnedUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.ReadFromUDP(p)
	if err != nil {
		return 0, nil, err
	}
	return n, addr, nil
}

func (c *pinnedUDPConn) ReadMsgUDP(b, _ []byte) (int, int, int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFromUDP(b)
	return n, 0, 0, addr, err
}

func (c *pinnedUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if err := c.checkOutbound(addr, p); err != nil {
		return 0, err
	}
	n, err := c.inner.WriteTo(p, addr)
	c.owner.notePeerSend(c, addr, err)
	return n, err
}

func (c *pinnedUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if err := c.checkOutbound(addr, b); err != nil {
		return 0, err
	}
	n, err := c.inner.WriteToUDP(b, addr)
	c.owner.notePeerSend(c, addr, err)
	return n, err
}

func (c *pinnedUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if err := c.checkOutbound(addr, b); err != nil {
		return 0, 0, err
	}
	n, oobn, err := c.inner.WriteMsgUDP(b, oob, addr)
	c.owner.notePeerSend(c, addr, err)
	return n, oobn, err
}

// Close ends ICE's half, and the socket unless the Route uses it.
func (c *pinnedUDPConn) Close() error {
	if c.kept.Load() {
		c.endICE()
		return nil
	}
	return c.shut()
}

func (c *pinnedUDPConn) LocalAddr() net.Addr           { return c.inner.LocalAddr() }
func (c *pinnedUDPConn) RemoteAddr() net.Addr          { return c.inner.RemoteAddr() }
func (c *pinnedUDPConn) Read(b []byte) (int, error)    { n, _, err := c.ReadFromUDP(b); return n, err }
func (c *pinnedUDPConn) Write(b []byte) (int, error)   { return c.inner.Write(b) }
func (c *pinnedUDPConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }
func (c *pinnedUDPConn) SetReadDeadline(t time.Time) error {
	c.readBy.Set(t)
	return nil
}

// SetWriteDeadline changes nothing: a UDP write does not wait.
func (c *pinnedUDPConn) SetWriteDeadline(time.Time) error { return nil }
func (c *pinnedUDPConn) SetReadBuffer(bytes int) error    { return c.inner.SetReadBuffer(bytes) }
func (c *pinnedUDPConn) SetWriteBuffer(bytes int) error   { return c.inner.SetWriteBuffer(bytes) }

// turnOuterPacketConn wraps the owner-only outer TURN UDP4 socket returned by
// FilteredNet.ListenPacket (v0.7.0 spec §1 D4).
//
// Security separation:
//   - Outer UDP packets are strictly restricted to the configured resolved TURN
//     server IP:port (pinned on first write) so TURN Allocate, Refresh
//     (including Lifetime=0 deallocation), CreatePermission, ChannelBind,
//     SendIndication, DataIndication, and ChannelData always reach the TURN
//     server cleanly.
//   - Inner relayed peer enforcement (separate from the outer server pin):
//     1. Private/CGNAT guard (BOUNDARY #4): refuses every CreatePermission,
//     ChannelBind, or SendIndication whose XOR-PEER-ADDRESS is not a
//     publicly routable IPv4 address (blocking RFC1918, 100.64.0.0/10,
//     loopback, link-local, etc.).
//     2. Relay-signaled gate: defers outbound TURN peer checks until the
//     owner's typ relay candidate has been flushed on /v1/lend, preventing
//     Caller from observing TURN packets as prflx before Wave 1/2 arrives.
//     3. Inner peer pin: once ICE selects the relay pair and PinSelectedRelayPair
//     sets innerPeerPin, both outbound TURN peer messages/ChannelData and
//     inbound DataIndication/ChannelData are strictly pinned to *innerPeerPin.
type turnOuterPacketConn struct {
	inner            transport.UDPConn
	owner            *FilteredNet
	pinnedServer     atomic.Pointer[netip.AddrPort]
	relayedAlloc     atomic.Pointer[netip.AddrPort]
	innerPeerPin     atomic.Pointer[netip.AddrPort]
	signaled         atomic.Bool
	peerOpsAborted   atomic.Bool
	blockRelayedData atomic.Bool

	chanMu    sync.RWMutex
	chanPeers map[uint16]netip.AddrPort

	permMu        sync.Mutex
	permTxRetries map[[stun.TransactionIDSize]byte]int
}

var _ net.PacketConn = (*turnOuterPacketConn)(nil)

const maxTURNCreatePermSends = 3 // initial send + 2 retransmits (~600 ms) so dropped perm replies never stall ICE 25 s (G4S1-F3)

func isTURNChannelData(payload []byte) bool {
	return len(payload) >= 4 && (payload[0]&0xC0) == 0x40
}

// decodeXORIPv4Addrs extracts every IPv4 XOR-address attribute of wantType
// (AttrXORPeerAddress or AttrXORRelayedAddress) from msg. Returns ok=false if
// any matching attribute is malformed or non-IPv4.
func decodeXORIPv4Addrs(msg *stun.Message, wantType stun.AttrType) ([]netip.AddrPort, bool) {
	var out []netip.AddrPort
	for _, a := range msg.Attributes {
		if a.Type != wantType {
			continue
		}
		if len(a.Value) != 8 || a.Value[1] != 0x01 {
			return nil, false
		}
		port := binary.BigEndian.Uint16(a.Value[2:4]) ^ 0x2112
		ipBits := binary.BigEndian.Uint32(a.Value[4:8]) ^ 0x2112A442
		var ipBytes [4]byte
		binary.BigEndian.PutUint32(ipBytes[:], ipBits)
		out = append(out, netip.AddrPortFrom(netip.AddrFrom4(ipBytes), port))
	}
	return out, true
}

func decodeXORPeerAddrs(msg *stun.Message) ([]netip.AddrPort, bool) {
	return decodeXORIPv4Addrs(msg, stun.AttrXORPeerAddress)
}

func decodeTURNChannelNumber(msg *stun.Message) (uint16, bool) {
	for _, a := range msg.Attributes {
		if a.Type == stun.AttrChannelNumber && len(a.Value) >= 2 {
			return binary.BigEndian.Uint16(a.Value[0:2]), true
		}
	}
	return 0, false
}

func (c *turnOuterPacketConn) checkOuterDest(addr net.Addr) (netip.AddrPort, error) {
	ap, ok := parseUDPAddrPort(addr)
	if !ok || !ap.Addr().Is4() || c.owner == nil || !c.owner.isTURNServerAddr(ap) {
		if c.owner != nil {
			c.owner.refusedOps.Add(1)
		}
		return netip.AddrPort{}, errForbiddenNetOp
	}
	if pinned := c.pinnedServer.Load(); pinned != nil {
		if *pinned != ap {
			c.owner.refusedOps.Add(1)
			return netip.AddrPort{}, errForbiddenNetOp
		}
	} else {
		cp := ap
		c.pinnedServer.CompareAndSwap(nil, &cp)
	}
	return ap, nil
}

func (c *turnOuterPacketConn) checkOutboundPayload(payload []byte) error {
	if isTURNChannelData(payload) {
		if c.peerOpsAborted.Load() {
			return errTURNPeerOpsAborted
		}
		if c.blockRelayedData.Load() {
			return errUnpinnedPeerWrite
		}
		chNum := binary.BigEndian.Uint16(payload[0:2])
		c.chanMu.RLock()
		peerAP, ok := c.chanPeers[chNum]
		c.chanMu.RUnlock()
		if !ok {
			return errForbiddenNetOp
		}
		if !IsPublicRoutableIPv4(peerAP.Addr()) || !IsAllowedRemotePort(int(peerAP.Port())) {
			c.owner.turnPrivatePeerBlocked.Add(1)
			return errForbiddenNetOp
		}
		if !c.signaled.Load() {
			return errRelayNotSignaled
		}
		if pin := c.innerPeerPin.Load(); pin != nil && peerAP != *pin {
			return errUnpinnedPeerWrite
		}
		return nil
	}
	if !isSTUNPacket(payload) {
		return errForbiddenNetOp
	}
	var msg stun.Message
	msg.Raw = payload
	if err := msg.Decode(); err != nil {
		return errForbiddenNetOp
	}
	if msg.Type.Method == stun.MethodAllocate && msg.Type.Class == stun.ClassRequest {
		c.owner.turnAllocRequests.Add(1)
		return nil
	}
	if msg.Type.Method == stun.MethodRefresh {
		// Always allow TURN Refresh (including Lifetime=0 deallocation) even
		// when peer ops are aborted or relayed data is blocked (G4S1-F3/F5).
		return nil
	}
	switch msg.Type.Method {
	case stun.MethodCreatePermission, stun.MethodChannelBind, stun.MethodSend:
		if c.peerOpsAborted.Load() {
			return errTURNPeerOpsAborted
		}
		if c.blockRelayedData.Load() {
			return errUnpinnedPeerWrite
		}
		peers, ok := decodeXORPeerAddrs(&msg)
		if !ok || len(peers) == 0 {
			c.owner.turnPrivatePeerBlocked.Add(1)
			return errForbiddenNetOp
		}
		requirePort := msg.Type.Method != stun.MethodCreatePermission
		pin := c.innerPeerPin.Load()
		for _, peer := range peers {
			if !IsPublicRoutableIPv4(peer.Addr()) {
				c.owner.turnPrivatePeerBlocked.Add(1)
				return errForbiddenNetOp
			}
			if requirePort && !IsAllowedRemotePort(int(peer.Port())) {
				c.owner.turnPrivatePeerBlocked.Add(1)
				return errForbiddenNetOp
			}
			if pin != nil {
				if msg.Type.Method == stun.MethodCreatePermission {
					if peer.Addr() != pin.Addr() {
						return errUnpinnedPeerWrite
					}
				} else if peer != *pin {
					return errUnpinnedPeerWrite
				}
			}
		}
		if !c.signaled.Load() {
			return errRelayNotSignaled
		}
		if msg.Type.Method == stun.MethodCreatePermission && msg.Type.Class == stun.ClassRequest {
			c.permMu.Lock()
			if len(c.permTxRetries) > 64 {
				clear(c.permTxRetries)
			}
			c.permTxRetries[msg.TransactionID]++
			count := c.permTxRetries[msg.TransactionID]
			if count > maxTURNCreatePermSends {
				delete(c.permTxRetries, msg.TransactionID)
				c.permMu.Unlock()
				return errTURNCreatePermTimeout
			}
			c.permMu.Unlock()
		}
		if msg.Type.Method == stun.MethodChannelBind {
			if chNum, okCh := decodeTURNChannelNumber(&msg); okCh && len(peers) == 1 {
				c.chanMu.Lock()
				c.chanPeers[chNum] = peers[0]
				c.chanMu.Unlock()
			}
		}
	}
	return nil
}

func (c *turnOuterPacketConn) allowInbound(addr net.Addr, payload []byte) bool {
	ap, ok := parseUDPAddrPort(addr)
	if !ok || !ap.Addr().Is4() || c.owner == nil || !c.owner.isTURNServerAddr(ap) {
		return false
	}
	if pinned := c.pinnedServer.Load(); pinned != nil && *pinned != ap {
		return false
	}
	pin := c.innerPeerPin.Load()
	if isTURNChannelData(payload) {
		if c.blockRelayedData.Load() {
			return false
		}
		chNum := binary.BigEndian.Uint16(payload[0:2])
		c.chanMu.RLock()
		peerAP, okCh := c.chanPeers[chNum]
		c.chanMu.RUnlock()
		if !okCh || !IsPublicRoutableIPv4(peerAP.Addr()) || !IsAllowedRemotePort(int(peerAP.Port())) {
			return false
		}
		if pin != nil && peerAP != *pin {
			return false
		}
		return true
	}
	if isSTUNPacket(payload) {
		var msg stun.Message
		msg.Raw = payload
		if err := msg.Decode(); err == nil {
			switch msg.Type.Method {
			case stun.MethodAllocate:
				if msg.Type.Class == stun.ClassSuccessResponse {
					if relAddrs, okRel := decodeXORIPv4Addrs(&msg, stun.AttrXORRelayedAddress); okRel && len(relAddrs) == 1 {
						allocAP := relAddrs[0]
						cp := allocAP
						c.relayedAlloc.Store(&cp)
						c.owner.registerTURNAllocConn(allocAP, c)
					}
				}
			case stun.MethodCreatePermission:
				if msg.Type.Class == stun.ClassSuccessResponse || msg.Type.Class == stun.ClassErrorResponse {
					c.permMu.Lock()
					delete(c.permTxRetries, msg.TransactionID)
					c.permMu.Unlock()
				}
			case stun.MethodData:
				if msg.Type.Class == stun.ClassIndication {
					if c.blockRelayedData.Load() {
						return false
					}
					peers, okPeers := decodeXORPeerAddrs(&msg)
					if !okPeers || len(peers) != 1 {
						return false
					}
					peer := peers[0]
					if !IsPublicRoutableIPv4(peer.Addr()) || !IsAllowedRemotePort(int(peer.Port())) {
						return false
					}
					if pin != nil {
						if peer != *pin {
							return false
						}
					} else if !c.owner.AdmitRemoteEndpoint(peer) {
						return false
					}
				}
			}
		}
	}
	return true
}

func (c *turnOuterPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.inner.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		if !c.allowInbound(addr, p[:n]) {
			continue
		}
		return n, addr, nil
	}
}

func (c *turnOuterPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if _, err := c.checkOuterDest(addr); err != nil {
		return 0, err
	}
	if err := c.checkOutboundPayload(p); err != nil {
		return 0, err
	}
	return c.inner.WriteTo(p, addr)
}

func (c *turnOuterPacketConn) Close() error                       { return c.inner.Close() }
func (c *turnOuterPacketConn) LocalAddr() net.Addr                { return c.inner.LocalAddr() }
func (c *turnOuterPacketConn) SetDeadline(t time.Time) error      { return c.inner.SetDeadline(t) }
func (c *turnOuterPacketConn) SetReadDeadline(t time.Time) error  { return c.inner.SetReadDeadline(t) }
func (c *turnOuterPacketConn) SetWriteDeadline(t time.Time) error { return c.inner.SetWriteDeadline(t) }
