package p2p

import (
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"

	"github.com/loaful/device-slot/internal/tunnel"
)

// DirectFailureKind classifies pure-reachability direct-path failures cleanly
// along the spec D2 boundaries so Slice 3 can map directly onto the split
// tunnel.FallbackReason enum with minimal diff.
type DirectFailureKind string

const (
	FailureNone                 DirectFailureKind = ""
	FailureNoCandidates         DirectFailureKind = "no_candidates"
	FailureSTUNUnreachable      DirectFailureKind = "stun_unreachable"
	FailureICETimeout           DirectFailureKind = "ice_timeout"
	FailureICEPairAborted       DirectFailureKind = "ice_pair_aborted"
	FailureQUICHandshakeTimeout DirectFailureKind = "quic_handshake_timeout"
	FailureQUICFailed           DirectFailureKind = "quic_failed"
	FailureLaneHandshakeFailed  DirectFailureKind = "lane_handshake_failed"
	FailureUDPBlocked           DirectFailureKind = "udp_blocked"
)

// fallbackReason maps DirectFailureKind onto the current tunnel.FallbackReason
// enum (Slice 3 wires directly to the expanded D2 tunnel.FallbackReason set).
func (k DirectFailureKind) fallbackReason() tunnel.FallbackReason {
	switch k {
	case FailureNoCandidates:
		return tunnel.FallbackNoCandidates
	case FailureUDPBlocked:
		return tunnel.FallbackUDPBlocked
	case FailureSTUNUnreachable, FailureICETimeout:
		return tunnel.FallbackICETimeout
	case FailureICEPairAborted, FailureQUICHandshakeTimeout, FailureQUICFailed, FailureLaneHandshakeFailed:
		return tunnel.FallbackQUICTimeout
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
	now   func() time.Time
	m     DirectAttemptMetrics
}

func newAttemptRecorder(nowFn func() time.Time) *attemptRecorder {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &attemptRecorder{
		start: nowFn(),
		now:   nowFn,
		m: DirectAttemptMetrics{
			SelectedLocalType:  "unknown",
			SelectedRemoteType: "unknown",
			SelectedFamily:     "unknown",
		},
	}
}

func (r *attemptRecorder) elapsedMS() int64 {
	ms := r.now().Sub(r.start).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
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

func (r *attemptRecorder) markQUICHandshake() {
	r.mu.Lock()
	if r.m.QUICHandshakeMS == 0 {
		r.m.QUICHandshakeMS = max(r.elapsedMS(), 1)
	}
	r.mu.Unlock()
}

func (r *attemptRecorder) markLaneAuth() {
	r.mu.Lock()
	if r.m.LaneAuthMS == 0 {
		r.m.LaneAuthMS = max(r.elapsedMS(), 1)
	}
	r.mu.Unlock()
}

func (r *attemptRecorder) setFailure(kind DirectFailureKind) {
	r.mu.Lock()
	r.m.FailureKind = kind
	r.mu.Unlock()
}

func (r *attemptRecorder) snapshot() DirectAttemptMetrics {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.m
	out.DirectAttemptMS = max(r.elapsedMS(), 1)
	return out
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
