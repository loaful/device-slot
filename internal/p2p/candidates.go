package p2p

import (
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/pion/ice/v4"

	"github.com/loaful/device-slot/internal/envelope"
)

// forbiddenRemotePorts excludes well-known UDP local/discovery/amplification
// service ports >= 1024 that fall outside OS ephemeral ranges (spec §3).
var forbiddenRemotePorts = map[int]bool{
	1900:  true, // SSDP
	3702:  true, // WS-Discovery
	5060:  true, // SIP
	5061:  true, // SIPS
	5351:  true, // NAT-PMP / PCP
	5353:  true, // mDNS
	5355:  true, // LLMNR
	11211: true, // memcached
}

// IsAllowedRemoteIPv4 checks whether a remote candidate IP is permitted after
// normalizing any IPv4-mapped IPv6 form (spec §3, §9 C8):
//   - Rejects unspecified, 0.0.0.0/8, loopback (unless allowLoopback for tests),
//     link-local (169.254.0.0/16 incl. cloud metadata 169.254.169.254),
//     multicast (224.0.0.0/4), broadcast (255.255.255.255), 198.18.0.0/15,
//     reserved (240.0.0.0/4), and Alibaba metadata 100.100.100.200.
//   - Permits RFC1918, 100.64.0.0/10 (excluding 100.100.100.200), and global
//     unicast IPv4 addresses.
func IsAllowedRemoteIPv4(ip net.IP, allowLoopback bool) bool {
	return isAllowedLocalIPv4(ip, allowLoopback)
}

// IsAllowedRemoteIP checks whether a remote candidate IP is permitted after
// normalizing any IPv4-mapped IPv6 form (spec §3, §9 C8, D3):
//   - IPv4-mapped IPv6 literals are unmapped first and evaluated strictly under
//     IsAllowedRemoteIPv4.
//   - IPv6 literals are accepted ONLY if ordinary global unicast in 2000::/3
//     (refusing unspecified, loopback, link-local, multicast, ULA fc00::/7,
//     NAT64 64:ff9b::/96 & 64:ff9b:1::/48, documentation 2001:db8::/32 &
//     3fff::/20, BMWG 2001:2::/48, Teredo 2001::/32, 6to4 2002::/16,
//     discard-only 100::/64, and anything outside 2000::/3).
func IsAllowedRemoteIP(ip net.IP, allowLoopback bool) bool {
	return isAllowedLocalIP(ip, allowLoopback)
}

// RemoteIPFilter returns the pion/ice AgentConfig.RemoteIPFilter callback.
func RemoteIPFilter(allowLoopback bool) func(net.IP) bool {
	return func(ip net.IP) bool {
		return IsAllowedRemoteIP(ip, allowLoopback)
	}
}

// IsAllowedRemotePort checks that port is in [1024, 65535] and not a forbidden
// UDP service port (spec §3).
func IsAllowedRemotePort(port int) bool {
	if port < 1024 || port > 65535 {
		return false
	}
	return !forbiddenRemotePorts[port]
}

// ValidateRemoteEndpoint verifies that a literal IPv4 or global-unicast IPv6
// address and port satisfy the remote candidate IP and port policies (spec §3,
// §9 C8, D3). Used both when ingesting signaled candidates and when validating
// a selected pair (including inbound prflx candidates learned during
// connectivity checks).
func ValidateRemoteEndpoint(ipStr string, port int, allowLoopback bool) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate address must be a literal IP")
	}
	if addr.Zone() != "" {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate zoned IP disallowed by policy")
	}
	addr = addr.Unmap()
	if addr.Is4() {
		ip4 := net.IP(addr.AsSlice())
		if !IsAllowedRemoteIPv4(ip4, allowLoopback) {
			return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate IP disallowed by policy")
		}
	} else if addr.Is6() {
		if !isAllowedGlobalIPv6Addr(addr) {
			return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate IP disallowed by policy")
		}
	} else {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate must be IPv4 or global IPv6")
	}
	if !IsAllowedRemotePort(port) {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate port disallowed by policy")
	}
	return addr, nil
}

var (
	prefixRFC1918_10  = netip.MustParsePrefix("10.0.0.0/8")
	prefixRFC1918_172 = netip.MustParsePrefix("172.16.0.0/12")
	prefixRFC1918_192 = netip.MustParsePrefix("192.168.0.0/16")
	prefixCGNAT100_64 = netip.MustParsePrefix("100.64.0.0/10")
)

// IsPublicRoutableIPv4 reports whether addr is a publicly routable IPv4
// address eligible to be paired with a local TURN/UDP relay candidate (v0.7.0
// spec §1 D4, BOUNDARY #4). Strictly excludes RFC1918 (10/8, 172.16/12,
// 192.168/16), CGNAT (100.64.0.0/10), loopback (127/8), link-local (169.254/16),
// 0.0.0.0/8, multicast (224/4), 198.18.0.0/15, reserved (240/4), broadcast,
// and Alibaba metadata (100.100.100.200).
func IsPublicRoutableIPv4(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.Is4() {
		return false
	}
	if !isAllowedLocalIPv4(net.IP(addr.AsSlice()), false) {
		return false
	}
	if prefixRFC1918_10.Contains(addr) ||
		prefixRFC1918_172.Contains(addr) ||
		prefixRFC1918_192.Contains(addr) ||
		prefixCGNAT100_64.Contains(addr) {
		return false
	}
	return true
}

// ValidateRemoteCandidate parses and validates one remote ICE candidate string
// before calling Agent.AddRemoteCandidate (spec §3, D3), disallowing relay
// candidates (used by Host and direct-only validation).
func ValidateRemoteCandidate(raw string, allowLoopback bool) (ice.Candidate, string, error) {
	return ValidateRemoteCandidateWithOptions(raw, allowLoopback, false)
}

// ValidateRemoteCandidateWithOptions parses and validates one remote ICE
// candidate string before calling Agent.AddRemoteCandidate (spec §3, D3, D4):
//   - literal IP only (no hostnames, .local mDNS names, or zoned IPv6)
//   - IPv4-mapped IPv6 normalized first into IPv4 rules
//   - component 1 (RTP)
//   - UDP4 (host, srflx, or relay when allowRelay is true — Caller side only)
//     or UDP6 (host ONLY; zero v6 srflx, zero v6 relay)
//   - port in [1024, 65535] excluding forbidden service ports
//   - allowed IPv4 or ordinary global-unicast IPv6 (2000::/3) range
//
// Returns the parsed ice.Candidate and a canonical dedup tuple key.
func ValidateRemoteCandidateWithOptions(raw string, allowLoopback, allowRelay bool) (ice.Candidate, string, error) {
	line := strings.TrimSpace(raw)
	if line == "" || len(line) > 512 {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "invalid remote candidate length")
	}
	// Reject any '%' BEFORE pion/ice unmarshaling: RFC 8839 candidate syntax
	// never uses '%', and ice.UnmarshalCandidate strips %zone suffixes from
	// cand.Address() while preserving them on the resolved *net.UDPAddr
	// (including when an empty foundation shifts whitespace-delimited fields).
	if strings.Contains(line, "%") {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate zoned IP disallowed by policy")
	}
	cand, err := ice.UnmarshalCandidate(line)
	if err != nil {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "malformed remote candidate")
	}
	if cand.Component() != ice.ComponentRTP {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate component must be 1")
	}
	switch cand.NetworkType() {
	case ice.NetworkTypeUDP4:
		switch cand.Type() {
		case ice.CandidateTypeHost, ice.CandidateTypeServerReflexive:
		case ice.CandidateTypeRelay:
			if !allowRelay {
				return nil, "", envelope.New(envelope.CodeInvalidInput, "unsupported remote candidate type")
			}
		default:
			return nil, "", envelope.New(envelope.CodeInvalidInput, "unsupported remote candidate type")
		}
	case ice.NetworkTypeUDP6:
		if cand.Type() != ice.CandidateTypeHost {
			return nil, "", envelope.New(envelope.CodeInvalidInput, "unsupported IPv6 remote candidate type (host only)")
		}
	default:
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate must be udp4 or udp6")
	}
	addr, err := ValidateRemoteEndpoint(cand.Address(), cand.Port(), allowLoopback)
	if err != nil {
		return nil, "", err
	}
	if cand.NetworkType() == ice.NetworkTypeUDP4 && !addr.Is4() {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "udp4 remote candidate must have IPv4 address")
	}
	if cand.NetworkType() == ice.NetworkTypeUDP6 && (!addr.Is6() || cand.Type() != ice.CandidateTypeHost) {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "udp6 remote candidate must be global IPv6 host")
	}
	if cand.Type() == ice.CandidateTypeRelay && !IsPublicRoutableIPv4(addr) {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote relay candidate must use a publicly routable IPv4 address")
	}
	key := fmt.Sprintf("%s:%s", cand.Type().String(), netip.AddrPortFrom(addr, uint16(cand.Port())).String())
	return cand, key, nil
}

// candidateAddrPort parses a candidate's canonical transport address (IPv4 or
// IPv6, unmapped, unzoned, valid port). Returns ok=false for nil, non-literal,
// zoned, or unspecified addresses.
func candidateAddrPort(c ice.Candidate) (netip.AddrPort, bool) {
	if c == nil || c.Port() <= 0 || c.Port() > 65535 {
		return netip.AddrPort{}, false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(c.Address()))
	if err != nil || addr.Zone() != "" {
		return netip.AddrPort{}, false
	}
	addr = addr.Unmap()
	if (!addr.Is4() && !addr.Is6()) || addr.IsUnspecified() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, uint16(c.Port())), true
}

// candidateLocalSocketAddrPort returns the real local UDP socket endpoint
// bound by FilteredNet for a local ICE candidate:
//   - for host candidates: (c.Address(), c.Port())
//   - for reflexive candidates (srflx/prflx) with WithRevealRelatedAddresses():
//     (c.RelatedAddress().Address, c.RelatedAddress().Port)
//
// Rejects masked/unspecified/zoned related addresses (0.0.0.0:9 / :::9) so
// callers never guess a socket by peer-observation heuristics.
func candidateLocalSocketAddrPort(c ice.Candidate) (netip.AddrPort, bool) {
	if c == nil {
		return netip.AddrPort{}, false
	}
	if c.Type() == ice.CandidateTypeHost {
		return candidateAddrPort(c)
	}
	rel := c.RelatedAddress()
	if rel == nil || rel.Address == "" || rel.Port <= 0 || rel.Port > 65535 {
		return netip.AddrPort{}, false
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(rel.Address))
	if err != nil || addr.Zone() != "" {
		return netip.AddrPort{}, false
	}
	addr = addr.Unmap()
	if (!addr.Is4() && !addr.Is6()) || addr.IsUnspecified() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, uint16(rel.Port)), true
}

// marshalOutboundCandidate serializes a local ICE candidate for signaling
// while keeping IPv4 srflx and relay related addresses masked per RFC 8839
// §5.1 (0.0.0.0:9) even when the local ICE agent uses
// WithRevealRelatedAddresses(). Refuses outbound IPv6 srflx/relay candidates
// (spec D3, D4).
func marshalOutboundCandidate(c ice.Candidate) (string, error) {
	if c == nil {
		return "", envelope.New(envelope.CodeInvalidInput, "nil outbound candidate")
	}
	if c.Type() == ice.CandidateTypeHost {
		return c.Marshal(), nil
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(c.Address()))
	if err != nil || ip.Zone() != "" || !ip.Unmap().Is4() {
		return "", envelope.New(envelope.CodeInvalidInput, "IPv6 non-host outbound candidates are disallowed")
	}
	switch c.Type() {
	case ice.CandidateTypeServerReflexive:
		masked, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
			Network:    c.NetworkType().String(),
			Address:    c.Address(),
			Port:       c.Port(),
			Component:  c.Component(),
			Priority:   c.Priority(),
			Foundation: c.Foundation(),
			RelAddr:    "0.0.0.0",
			RelPort:    9,
		})
		if err != nil {
			return "", err
		}
		for _, ext := range c.Extensions() {
			_ = masked.AddExtension(ext)
		}
		return masked.Marshal(), nil
	case ice.CandidateTypeRelay:
		masked, err := ice.NewCandidateRelay(&ice.CandidateRelayConfig{
			Network:       c.NetworkType().String(),
			Address:       c.Address(),
			Port:          c.Port(),
			Component:     c.Component(),
			Priority:      c.Priority(),
			Foundation:    c.Foundation(),
			RelAddr:       "0.0.0.0",
			RelPort:       9,
			RelayProtocol: "udp",
		})
		if err != nil {
			return "", err
		}
		for _, ext := range c.Extensions() {
			_ = masked.AddExtension(ext)
		}
		return masked.Marshal(), nil
	default:
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported outbound candidate type %s", c.Type())
	}
}
