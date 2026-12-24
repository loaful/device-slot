package lend

import (
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// The states of a lease's link.
const (
	LinkStateLive         = "live"
	LinkStateReconnecting = "reconnecting"
	LinkStateEnded        = "ended"
)

// LinkStatus is the zero-secret link telemetry of a lend (v0.9.0 spec
// §11) shown by the lend page, the screen page and history.jsonl: closed
// enums and counters only, never an address, URL, candidate, key or peer
// text.
type LinkStatus struct {
	// State is live, reconnecting, or ended.
	State string `json:"state"`
	// Path is the class of the route that serves, or served last.
	Path string `json:"path,omitempty"`
	// Epoch counts the changes of the route, from 1.
	Epoch uint64 `json:"epoch,omitempty"`
	// RTTMs is the round trip of the serving route in milliseconds; zero
	// when not measured yet.
	RTTMs uint32 `json:"rtt_ms,omitempty"`
	// Reconnects counts outages, Switches the changes made by choice.
	Reconnects int `json:"reconnects"`
	Switches   int `json:"switches"`
}

// RTTMs is d as LinkStatus reports it.
func RTTMs(d time.Duration) uint32 {
	if d <= 0 {
		return 0
	}
	ms := (d + time.Millisecond/2) / time.Millisecond
	return uint32(min(max(ms, 1), maxLinkRTTMs))
}

// Sanitized drops any value outside the closed vocabularies.
func (s LinkStatus) Sanitized() LinkStatus {
	switch s.State {
	case LinkStateLive, LinkStateReconnecting, LinkStateEnded:
	default:
		s.State = ""
	}
	switch tunnel.PathKind(s.Path) {
	case tunnel.PathDirectLAN, tunnel.PathDirectP2P, tunnel.PathTurnUDP, tunnel.PathRelay:
	default:
		s.Path = ""
	}
	s.Reconnects, s.Switches = max(s.Reconnects, 0), max(s.Switches, 0)
	s.RTTMs = min(s.RTTMs, maxLinkRTTMs)
	return s
}

// maxLinkRTTMs bounds a reported RTT (one minute).
const maxLinkRTTMs = 60_000

// Ended is s as the final status of a link that is over: state ended and
// no RTT (nothing is measured any more).
func (s LinkStatus) Ended() LinkStatus {
	s.State, s.RTTMs = LinkStateEnded, 0
	return s
}
