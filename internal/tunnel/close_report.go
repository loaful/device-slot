package tunnel

// CloseCause is the closed enum of session termination causes (spec §5.6).
// No free text, addresses, serials, tokens, or peer-supplied strings are ever
// admitted into CloseReport.
type CloseCause string

const (
	CauseCallerReleased      CloseCause = "caller_released"
	CauseOwnerRevoked        CloseCause = "owner_revoked"
	CauseExpired             CloseCause = "expired"
	CauseLivenessLost        CloseCause = "liveness_lost"
	CausePathNegotiationLost CloseCause = "path_negotiation_lost"
	CauseTransportError      CloseCause = "transport_error"
	CauseBrokerClosed        CloseCause = "broker_closed"
	CauseInterrupted         CloseCause = "interrupted"
)

// Valid reports whether c is one of the closed CloseCause enum values.
//
//go:noinline
func (c CloseCause) Valid() bool {
	switch c {
	case CauseCallerReleased,
		CauseOwnerRevoked,
		CauseExpired,
		CauseLivenessLost,
		CausePathNegotiationLost,
		CauseTransportError,
		CauseBrokerClosed,
		CauseInterrupted:
		return true
	default:
		return false
	}
}

// IsExplicitTerminal reports whether c is an explicit terminal cause that takes
// precedence over generic EOF / transport_error / broker_closed (spec §5.6).
func (c CloseCause) IsExplicitTerminal() bool {
	switch c {
	case CauseCallerReleased, CauseOwnerRevoked, CauseExpired, CauseInterrupted:
		return true
	default:
		return false
	}
}

// ClosePhase is the closed enum of lifecycle phases when a session ended (spec §5.6).
type ClosePhase string

const (
	PhaseSignaling     ClosePhase = "signaling"
	PhaseDirectAttempt ClosePhase = "direct_attempt"
	PhaseRelayDial     ClosePhase = "relay_dial"
	PhaseActive        ClosePhase = "active"
	PhaseTeardown      ClosePhase = "teardown"
)

// Valid reports whether p is one of the closed ClosePhase enum values.
//
//go:noinline
func (p ClosePhase) Valid() bool {
	switch p {
	case PhaseSignaling, PhaseDirectAttempt, PhaseRelayDial, PhaseActive, PhaseTeardown:
		return true
	default:
		return false
	}
}

// PathKind is the closed enum of negotiated data-plane path labels (spec §4.8).
type PathKind string

const (
	PathRelay     PathKind = "relay"
	PathDirectLAN PathKind = "direct_lan"
	PathDirectP2P PathKind = "direct_p2p"
	PathTurnUDP   PathKind = "turn_udp"
)

// Valid reports whether p is one of the closed PathKind enum values.
//
//go:noinline
func (p PathKind) Valid() bool {
	switch p {
	case PathRelay, PathDirectLAN, PathDirectP2P, PathTurnUDP:
		return true
	default:
		return false
	}
}

// FallbackReason is the closed enum explaining why a session used relay instead
// of a direct ICE/QUIC path (v0.7.0 spec §1 D2). Security, pin, binding, fence,
// deadline, signaling, and possible-prior-Commit failures abort and NEVER map
// to a FallbackReason.
type FallbackReason string

const (
	FallbackForcedRelay          FallbackReason = "forced_relay"
	FallbackNoCandidates         FallbackReason = "no_candidates"
	FallbackSTUNUnreachable      FallbackReason = "stun_unreachable"
	FallbackTURNUnreachable      FallbackReason = "turn_unreachable"
	FallbackICETimeout           FallbackReason = "ice_timeout"
	FallbackICEPairAborted       FallbackReason = "ice_pair_aborted"
	FallbackQUICHandshakeTimeout FallbackReason = "quic_handshake_timeout"
	FallbackQUICFailed           FallbackReason = "quic_failed"
	FallbackLaneHandshakeFailed  FallbackReason = "lane_handshake_failed"
	FallbackUDPBlocked           FallbackReason = "udp_blocked"
	// FallbackRelayDial: the Happy Eyeballs relay dial (v0.9.0 spec §7),
	// sent at 700 ms unresolved while ICE keeps running; as a committed
	// path's reason, relay was Host-confirmed first.
	FallbackRelayDial FallbackReason = "relay_dial"
)

// Valid reports whether r is empty or one of the closed D2/D4 FallbackReason values.
//
//go:noinline
func (r FallbackReason) Valid() bool {
	switch r {
	case "",
		FallbackForcedRelay,
		FallbackNoCandidates,
		FallbackSTUNUnreachable,
		FallbackTURNUnreachable,
		FallbackICETimeout,
		FallbackICEPairAborted,
		FallbackQUICHandshakeTimeout,
		FallbackQUICFailed,
		FallbackLaneHandshakeFailed,
		FallbackUDPBlocked,
		FallbackRelayDial:
		return true
	default:
		return false
	}
}

// CloseReport is the zero-secret structured termination summary emitted into
// borrow_ended, lendui, and history.jsonl (spec §5.6, v0.7.0 spec §1 D2).
// Every field is either a closed enum or a numeric counter/duration: zero
// addresses, ports, URLs, usernames, serials, tokens, hostnames, commands, or
// peer free text.
type CloseReport struct {
	Cause           CloseCause       `json:"cause"`
	Phase           ClosePhase       `json:"phase"`
	Path            PathKind         `json:"path,omitempty"`
	FallbackReason  FallbackReason   `json:"fallback_reason,omitempty"`
	WSCloseCode     int              `json:"ws_close_code,omitempty"`
	TxBytes         uint64           `json:"tx_bytes"`
	RxBytes         uint64           `json:"rx_bytes"`
	StreamsOpened   uint64           `json:"streams_opened"`
	SetupMS         int64            `json:"setup_ms"`
	NegotiateMS     int64            `json:"negotiate_ms,omitempty"`
	DirectAttemptMS int64            `json:"direct_attempt_ms,omitempty"`
	DurationMS      int64            `json:"duration_ms"`
	LastAuthRXAgeMS int64            `json:"last_auth_rx_age_ms"`
	Attribution     *PathAttribution `json:"attribution,omitempty"`
	PeerAttribution *PathAttribution `json:"peer_attribution,omitempty"`
	ScreenSessions  uint64           `json:"screen_sessions,omitempty"`
	ScreenTxBytes   uint64           `json:"screen_tx_bytes,omitempty"`
	ScreenRxBytes   uint64           `json:"screen_rx_bytes,omitempty"`
	ScreenTxFrames  uint64           `json:"screen_tx_frames,omitempty"`
	ScreenRxFrames  uint64           `json:"screen_rx_frames,omitempty"`
	ScreenBudgetHit bool             `json:"screen_budget_hit,omitempty"`
}

// Sanitized returns a copy of r whose enum fields are guaranteed to belong to
// the closed spec §5.6 / v0.7.0 D2 sets and whose ws_close_code is only kept
// for relay.
func (r CloseReport) Sanitized() CloseReport {
	if !r.Cause.Valid() {
		r.Cause = CauseTransportError
	}
	if !r.Phase.Valid() {
		r.Phase = PhaseTeardown
	}
	if r.Path != "" && !r.Path.Valid() {
		r.Path = ""
	}
	if !r.FallbackReason.Valid() {
		r.FallbackReason = ""
	}
	if r.Path != PathRelay || r.WSCloseCode < 0 || r.WSCloseCode > 4999 {
		r.WSCloseCode = 0
	}
	if r.SetupMS < 0 {
		r.SetupMS = 0
	}
	if r.NegotiateMS < 0 {
		r.NegotiateMS = 0
	}
	if r.DirectAttemptMS < 0 {
		r.DirectAttemptMS = 0
	}
	if r.DurationMS < 0 {
		r.DurationMS = 0
	}
	if r.LastAuthRXAgeMS < 0 {
		r.LastAuthRXAgeMS = 0
	}
	if r.Attribution != nil {
		cp := r.Attribution.Sanitized()
		r.Attribution = &cp
		if r.NegotiateMS == 0 && cp.NegotiateMS > 0 {
			r.NegotiateMS = cp.NegotiateMS
		}
		if r.DirectAttemptMS == 0 && cp.DirectAttemptMS > 0 {
			r.DirectAttemptMS = cp.DirectAttemptMS
		}
		if r.FallbackReason == "" && cp.FallbackReason != "" {
			r.FallbackReason = cp.FallbackReason
		}
	}
	if r.PeerAttribution != nil {
		cp := r.PeerAttribution.Sanitized()
		r.PeerAttribution = &cp
	}
	return r
}

// ClassifyCloseCause maps a WebSocket close code (if any) to CauseBrokerClosed,
// otherwise returning fallback (defaulting to CauseTransportError).
func ClassifyCloseCause(wsCloseCode int, fallback CloseCause) CloseCause {
	if wsCloseCode > 0 {
		return CauseBrokerClosed
	}
	if fallback.Valid() {
		return fallback
	}
	return CauseTransportError
}
