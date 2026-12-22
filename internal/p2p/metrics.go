package p2p

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// DirectFailureKind classifies pure-reachability direct-path failures along the
// exact v0.7.0 spec D2 tunnel.FallbackReason boundaries.
type DirectFailureKind string

const (
	FailureNone                 DirectFailureKind = ""
	FailureNoCandidates         DirectFailureKind = "no_candidates"
	FailureSTUNUnreachable      DirectFailureKind = "stun_unreachable"
	FailureTURNUnreachable      DirectFailureKind = "turn_unreachable"
	FailureICETimeout           DirectFailureKind = "ice_timeout"
	FailureICEPairAborted       DirectFailureKind = "ice_pair_aborted"
	FailureQUICHandshakeTimeout DirectFailureKind = "quic_handshake_timeout"
	FailureQUICFailed           DirectFailureKind = "quic_failed"
	FailureLaneHandshakeFailed  DirectFailureKind = "lane_handshake_failed"
	FailureUDPBlocked           DirectFailureKind = "udp_blocked"
)

// fallbackReason maps DirectFailureKind 1:1 onto the split D2 tunnel.FallbackReason enum.
func (k DirectFailureKind) fallbackReason() tunnel.FallbackReason {
	switch k {
	case FailureNoCandidates:
		return tunnel.FallbackNoCandidates
	case FailureSTUNUnreachable:
		return tunnel.FallbackSTUNUnreachable
	case FailureTURNUnreachable:
		return tunnel.FallbackTURNUnreachable
	case FailureICETimeout:
		return tunnel.FallbackICETimeout
	case FailureICEPairAborted:
		return tunnel.FallbackICEPairAborted
	case FailureQUICHandshakeTimeout:
		return tunnel.FallbackQUICHandshakeTimeout
	case FailureQUICFailed:
		return tunnel.FallbackQUICFailed
	case FailureLaneHandshakeFailed:
		return tunnel.FallbackLaneHandshakeFailed
	case FailureUDPBlocked:
		return tunnel.FallbackUDPBlocked
	default:
		return tunnel.FallbackICETimeout
	}
}

// CandidateTypeCounts records zero-secret candidate counts by family × type.
type CandidateTypeCounts struct {
	IPv4Host  int
	IPv4Srflx int
	IPv4Prflx int
	IPv4Relay int
	IPv6Host  int
	IPv6Srflx int
	IPv6Prflx int
	IPv6Relay int
}

func (c *CandidateTypeCounts) addCandidate(cand ice.Candidate) {
	if cand == nil {
		return
	}
	isV4 := true
	if addr, err := netip.ParseAddr(strings.TrimSpace(cand.Address())); err == nil {
		isV4 = addr.Unmap().Is4()
	} else if cand.NetworkType() == ice.NetworkTypeUDP6 || cand.NetworkType() == ice.NetworkTypeTCP6 {
		isV4 = false
	}
	if isV4 {
		switch cand.Type() {
		case ice.CandidateTypeHost:
			c.IPv4Host++
		case ice.CandidateTypeServerReflexive:
			c.IPv4Srflx++
		case ice.CandidateTypePeerReflexive:
			c.IPv4Prflx++
		case ice.CandidateTypeRelay:
			c.IPv4Relay++
		}
		return
	}
	switch cand.Type() {
	case ice.CandidateTypeHost:
		c.IPv6Host++
	case ice.CandidateTypeServerReflexive:
		c.IPv6Srflx++
	case ice.CandidateTypePeerReflexive:
		c.IPv6Prflx++
	case ice.CandidateTypeRelay:
		c.IPv6Relay++
	}
}

// DirectAttemptMetrics captures zero-secret integer phase timings, candidate
// counts, selected pair metadata, and typed failure classification for one
// direct ICE/QUIC attempt (Slice 3 attribution seam).
type DirectAttemptMetrics struct {
	DirectAttemptMS   int64
	GatherMS          int64
	FirstRemoteWaveMS int64
	ICESelectedMS     int64
	QUICHandshakeMS   int64
	LaneAuthMS        int64

	Collected CandidateTypeCounts
	Sent      CandidateTypeCounts
	Accepted  CandidateTypeCounts

	SelectedLocalType  string // "host" | "srflx" | "prflx" | "relay" | "unknown"
	SelectedRemoteType string // "host" | "srflx" | "prflx" | "relay" | "unknown"
	SelectedFamily     string // "ipv4" | "ipv6" | "unknown"

	FailureKind DirectFailureKind
}

type attemptRecorder struct {
	mu    sync.Mutex
	start time.Time
	m     DirectAttemptMetrics
	// lanDenied, once the attempt has sockets, reports that the OS refuses
	// its LAN sends (FilteredNet.LocalNetworkDenied).
	lanDenied func() bool
}

func newAttemptRecorder() *attemptRecorder {
	return &attemptRecorder{
		start: time.Now(),
		m: DirectAttemptMetrics{
			SelectedLocalType:  "unknown",
			SelectedRemoteType: "unknown",
			SelectedFamily:     "unknown",
		},
	}
}

func (r *attemptRecorder) elapsedMS() int64 {
	return tunnel.DurationMS(time.Since(r.start))
}

func (r *attemptRecorder) recordCollected(c ice.Candidate) {
	r.mu.Lock()
	r.m.Collected.addCandidate(c)
	r.mu.Unlock()
}

func (r *attemptRecorder) recordSent(c ice.Candidate) {
	r.mu.Lock()
	r.m.Sent.addCandidate(c)
	r.mu.Unlock()
}

func (r *attemptRecorder) recordAccepted(c ice.Candidate) {
	r.mu.Lock()
	r.m.Accepted.addCandidate(c)
	r.mu.Unlock()
}

func (r *attemptRecorder) markGather() {
	r.mu.Lock()
	if r.m.GatherMS == 0 {
		r.m.GatherMS = max(r.elapsedMS(), 1)
	}
	r.mu.Unlock()
}

func (r *attemptRecorder) markFirstRemoteWave() {
	r.mu.Lock()
	if r.m.FirstRemoteWaveMS == 0 {
		r.m.FirstRemoteWaveMS = max(r.elapsedMS(), 1)
	}
	r.mu.Unlock()
}

func (r *attemptRecorder) markICESelected(local, remote ice.Candidate) {
	r.mu.Lock()
	if r.m.ICESelectedMS == 0 {
		r.m.ICESelectedMS = max(r.elapsedMS(), 1)
	}
	r.m.SelectedLocalType = candidateTypeLabel(local)
	r.m.SelectedRemoteType = candidateTypeLabel(remote)
	r.m.SelectedFamily = candidateFamilyLabel(remote)
	r.mu.Unlock()
}

func (r *attemptRecorder) markQUICDuration(d time.Duration) {
	r.mu.Lock()
	if r.m.QUICHandshakeMS == 0 {
		r.m.QUICHandshakeMS = max(tunnel.DurationMS(d), 1)
	}
	r.mu.Unlock()
}

func (r *attemptRecorder) markLaneAuthDuration(d time.Duration) {
	r.mu.Lock()
	if r.m.LaneAuthMS == 0 {
		r.m.LaneAuthMS = max(tunnel.DurationMS(d), 1)
	}
	r.mu.Unlock()
}

// setFailure records kind and returns what was recorded: a timeout or QUIC
// failure caused by the OS refusing LAN sends is udp_blocked, not packet loss.
func (r *attemptRecorder) setFailure(kind DirectFailureKind) DirectFailureKind {
	switch kind {
	case FailureICETimeout, FailureQUICHandshakeTimeout, FailureQUICFailed:
		if r.lanDenied != nil && r.lanDenied() {
			kind = FailureUDPBlocked
		}
	}
	r.mu.Lock()
	r.m.FailureKind = kind
	r.mu.Unlock()
	return kind
}

// attributeCanceled names the cause of an attempt the peer or the relay race
// ended first (err is a context error), when the OS refusing LAN sends is
// why it had not completed. Other failures keep their own classification.
func (r *attemptRecorder) attributeCanceled(err error) {
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if r.snapshot().FailureKind == FailureNone && r.lanDenied != nil && r.lanDenied() {
		r.setFailure(FailureUDPBlocked)
	}
}

func (r *attemptRecorder) snapshot() DirectAttemptMetrics {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.m
	out.DirectAttemptMS = max(r.elapsedMS(), 1)
	return out
}

func (r *attemptRecorder) pathAttribution() *tunnel.PathAttribution {
	return r.snapshot().toPathAttribution()
}

func (r *attemptRecorder) fallbackError(kind DirectFailureKind, err error) *lend.DirectFallbackError {
	kind = r.setFailure(kind)
	return &lend.DirectFallbackError{
		Reason:      kind.fallbackReason(),
		Err:         err,
		Attribution: r.pathAttribution(),
	}
}

func clampUint16(n int) uint16 {
	if n <= 0 {
		return 0
	}
	if n > 0xffff {
		return 0xffff
	}
	return uint16(n)
}

func (c CandidateTypeCounts) toTunnel() tunnel.CandidateFamilyCounts {
	return tunnel.CandidateFamilyCounts{
		IPv4: tunnel.CandidateTypeCounts{
			Host:  clampUint16(c.IPv4Host),
			Srflx: clampUint16(c.IPv4Srflx),
			Prflx: clampUint16(c.IPv4Prflx),
			Relay: clampUint16(c.IPv4Relay),
		},
		IPv6: tunnel.CandidateTypeCounts{
			Host:  clampUint16(c.IPv6Host),
			Srflx: clampUint16(c.IPv6Srflx),
			Prflx: clampUint16(c.IPv6Prflx),
			Relay: clampUint16(c.IPv6Relay),
		},
	}
}

func (m DirectAttemptMetrics) toPathAttribution() *tunnel.PathAttribution {
	var reason tunnel.FallbackReason
	if m.FailureKind != FailureNone {
		reason = m.FailureKind.fallbackReason()
	}
	attr := tunnel.PathAttribution{
		DirectAttemptMS: m.DirectAttemptMS,
		Phases: tunnel.PhaseMilestones{
			GatherMS:          m.GatherMS,
			FirstRemoteWaveMS: m.FirstRemoteWaveMS,
			ICESelectedMS:     m.ICESelectedMS,
			QUICMS:            m.QUICHandshakeMS,
			LaneAuthMS:        m.LaneAuthMS,
		},
		Candidates: tunnel.CandidateCounts{
			Collected: m.Collected.toTunnel(),
			Sent:      m.Sent.toTunnel(),
			Accepted:  m.Accepted.toTunnel(),
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateType(m.SelectedLocalType),
			RemoteType: tunnel.CandidateType(m.SelectedRemoteType),
			Family:     tunnel.AddressFamily(m.SelectedFamily),
		},
		FallbackReason: reason,
	}.Sanitized()
	return &attr
}

func candidateTypeLabel(c ice.Candidate) string {
	if c == nil {
		return "unknown"
	}
	switch c.Type() {
	case ice.CandidateTypeHost:
		return "host"
	case ice.CandidateTypeServerReflexive:
		return "srflx"
	case ice.CandidateTypePeerReflexive:
		return "prflx"
	case ice.CandidateTypeRelay:
		return "relay"
	default:
		return "unknown"
	}
}

func candidateFamilyLabel(c ice.Candidate) string {
	if c == nil {
		return "unknown"
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(c.Address()))
	if err != nil {
		return "unknown"
	}
	if addr.Unmap().Is4() {
		return "ipv4"
	}
	if addr.Unmap().Is6() {
		return "ipv6"
	}
	return "unknown"
}
