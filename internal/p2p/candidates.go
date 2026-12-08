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

// RemoteIPFilter returns the pion/ice AgentConfig.RemoteIPFilter callback.
func RemoteIPFilter(allowLoopback bool) func(net.IP) bool {
	return func(ip net.IP) bool {
		return IsAllowedRemoteIPv4(ip, allowLoopback)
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

// ValidateRemoteEndpoint verifies that a literal IPv4 address and port satisfy
// the remote candidate IP and port policies (spec §3, §9 C8). Used both when
// ingesting signaled candidates and when validating a selected pair (including
// inbound prflx candidates learned during connectivity checks).
func ValidateRemoteEndpoint(ipStr string, port int, allowLoopback bool) (netip.Addr, error) {
	addr, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate address must be a literal IP")
	}
	addr = addr.Unmap()
	if !addr.Is4() {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate must be IPv4")
	}
	ip4 := net.IP(addr.AsSlice())
	if !IsAllowedRemoteIPv4(ip4, allowLoopback) {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate IP disallowed by policy")
	}
	if !IsAllowedRemotePort(port) {
		return netip.Addr{}, envelope.New(envelope.CodeInvalidInput, "remote candidate port disallowed by policy")
	}
	return addr, nil
}

// ValidateRemoteCandidate parses and validates one remote ICE candidate string
// before calling Agent.AddRemoteCandidate (spec §3):
//   - literal IP only (no hostnames or .local mDNS names)
//   - IPv4-mapped IPv6 normalized first, IPv4 only
//   - component 1 (RTP)
//   - UDP4 only
//   - candidate type host or srflx only
//   - port in [1024, 65535] excluding forbidden service ports
//   - allowed IPv4 range
//
// Returns the parsed ice.Candidate and a canonical dedup tuple key.
func ValidateRemoteCandidate(raw string, allowLoopback bool) (ice.Candidate, string, error) {
	line := strings.TrimSpace(raw)
	if line == "" || len(line) > 512 {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "invalid remote candidate length")
	}
	cand, err := ice.UnmarshalCandidate(line)
	if err != nil {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "malformed remote candidate")
	}
	if cand.Component() != ice.ComponentRTP {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate component must be 1")
	}
	if cand.NetworkType() != ice.NetworkTypeUDP4 {
		return nil, "", envelope.New(envelope.CodeInvalidInput, "remote candidate must be udp4")
	}
	switch cand.Type() {
	case ice.CandidateTypeHost, ice.CandidateTypeServerReflexive:
	default:
		return nil, "", envelope.New(envelope.CodeInvalidInput, "unsupported remote candidate type")
	}
	addr, err := ValidateRemoteEndpoint(cand.Address(), cand.Port(), allowLoopback)
	if err != nil {
		return nil, "", err
	}
	key := fmt.Sprintf("%s:%s:%d", cand.Type().String(), addr.String(), cand.Port())
	return cand, key, nil
}
