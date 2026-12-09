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

// ValidateRemoteCandidate parses and validates one remote ICE candidate string
// before calling Agent.AddRemoteCandidate (spec §3, D3):
//   - literal IP only (no hostnames, .local mDNS names, or zoned IPv6)
//   - IPv4-mapped IPv6 normalized first into IPv4 rules
//   - component 1 (RTP)
//   - UDP4 (host or srflx) or UDP6 (host ONLY; zero v6 srflx)
//   - port in [1024, 65535] excluding forbidden service ports
//   - allowed IPv4 or ordinary global-unicast IPv6 (2000::/3) range
//
// Returns the parsed ice.Candidate and a canonical dedup tuple key.
func ValidateRemoteCandidate(raw string, allowLoopback bool) (ice.Candidate, string, error) {
	line := strings.TrimSpace(raw)
	if line == "" || len(line) > 512 {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "invalid remote candidate length")
	}
	// Reject any zoned IPv6 literal BEFORE pion/ice unmarshaling, because
	// ice.UnmarshalCandidate strips the %zone suffix from cand.Address() while
	// preserving it on the internal resolved *net.UDPAddr (spec D3).
	fields := strings.Fields(strings.TrimPrefix(line, "candidate:"))
	if len(fields) < 8 {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "malformed remote candidate")
	}
	if strings.Contains(fields[4], "%") {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate zoned IP disallowed by policy")
	}
	for i := 6; i+1 < len(fields); i++ {
		if strings.EqualFold(fields[i], "raddr") && strings.Contains(fields[i+1], "%") {
			return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate zoned related IP disallowed by policy")
		}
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
// while keeping IPv4 srflx related addresses masked per RFC 8839 §5.1
// (0.0.0.0:9) even when the local ICE agent uses WithRevealRelatedAddresses().
// Refuses outbound IPv6 srflx candidates (spec D3: zero v6 srflx).
func marshalOutboundCandidate(c ice.Candidate) (string, error) {
	if c == nil {
		return "", envelope.New(envelope.CodeInvalidInput, "nil outbound candidate")
	}
	if c.Type() == ice.CandidateTypeHost {
		return c.Marshal(), nil
	}
	if c.Type() != ice.CandidateTypeServerReflexive {
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported outbound candidate type %s", c.Type())
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(c.Address()))
	if err != nil || ip.Zone() != "" || !ip.Unmap().Is4() {
		return "", envelope.New(envelope.CodeInvalidInput, "IPv6 server-reflexive outbound candidates are disallowed")
	}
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
}
