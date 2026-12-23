package lend

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TransportMode selects the data-plane path negotiation mode (spec §§3, 4).
type TransportMode string

const (
	TransportAuto   TransportMode = "auto"
	TransportDirect TransportMode = "direct"
	TransportRelay  TransportMode = "relay"

	// DirectALPN is the exact TLS 1.3 ALPN negotiated on the direct QUIC
	// connection (v0.7.0 clean-slate bump matching LendALPN v5 and ctl
	// attribution support).
	DirectALPN = "device-slot-data/7"

	// DefaultSTUNURI is the publicly disclosed default STUN server used for
	// bounded post-Accept srflx gathering when STUN is enabled (spec §3, §9 C6).
	DefaultSTUNURI = "stun:stun.cloudflare.com:3478"

	// Direct path timing and candidate bounds (v0.7.0 spec §1 D1.4).
	// DefaultDirectTimeout is the ICE connect budget (stays 5 s).
	// DefaultDirectHandshakeTimeout is the independent post-selection budget
	// for QUIC TLS 1.3 + dual-lane E2EE handshakes.
	DefaultDirectTimeout            = 5 * time.Second
	DefaultDirectHandshakeTimeout   = 3 * time.Second
	MinDirectTimeout                = 1 * time.Second
	MaxDirectTimeout                = 30 * time.Second
	DefaultSTUNGatherTimeout        = 1 * time.Second
	DefaultBrokerPairedGrace        = 35 * time.Second
	DefaultPostAcceptNegotiationCap = DefaultBrokerPairedGrace
	MaxCandidatesPerSide            = 8
	MaxCandidatePairs               = 64

	msgTypePathCandidates = "path_candidates"
	msgTypePathChoose     = "path_choose"

	maxICECredLen       = 256
	maxICECandidateLine = 512
)

// Valid reports whether m is one of auto, direct, or relay.
//
//go:noinline
func (m TransportMode) Valid() bool {
	switch m {
	case TransportAuto, TransportDirect, TransportRelay:
		return true
	default:
		return false
	}
}

// ParseTransportMode parses a user-supplied transport mode flag/config value.
func ParseTransportMode(raw string) (TransportMode, error) {
	m := TransportMode(strings.ToLower(strings.TrimSpace(raw)))
	if !m.Valid() {
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported transport %q (must be auto, direct, or relay)", raw)
	}
	return m, nil
}

// IntersectTransport computes the stricter effective transport mode from the
// Caller's preference and the owner's local policy (spec §3).
// Incompatible combinations (direct vs relay) fail closed with
// capability_unsupported.
func IntersectTransport(caller, owner TransportMode) (TransportMode, error) {
	if caller == "" {
		caller = TransportAuto
	}
	if owner == "" {
		owner = TransportAuto
	}
	if !caller.Valid() {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid caller transport %q", caller)
	}
	if !owner.Valid() {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid owner transport %q", owner)
	}
	if caller == owner {
		return caller, nil
	}
	if caller == TransportAuto {
		return owner, nil
	}
	if owner == TransportAuto {
		return caller, nil
	}
	return "", envelope.New(
		envelope.CodeCapabilityUnsupported,
		"incompatible transport policies: caller requested %s but owner requires %s",
		caller, owner,
	)
}

// IntersectSTUN returns true iff both Caller and owner allow STUN gathering.
func IntersectSTUN(caller, owner bool) bool {
	return caller && owner
}

// ValidateSTUNURI validates and normalizes a local STUN URI of the exact form
// `stun:host[:port]` (default port 3478). Rejects TURN, credentials, queries,
// fragments, paths, or invalid hosts/ports (spec §3).
func ValidateSTUNURI(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "STUN URI cannot be empty; pass --no-stun to disable STUN")
	}
	if why := sanitize.CheckSingleLine(s, 256); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "STUN URI %s", why)
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "stun:") {
		return "", envelope.New(envelope.CodeInvalidInput, "STUN URI must use stun: scheme (TURN and other schemes are unsupported)")
	}
	rest := s[len("stun:"):]
	if rest == "" || strings.HasPrefix(rest, "//") || strings.ContainsAny(rest, "/?#@ \t\r\n") {
		return "", envelope.New(envelope.CodeInvalidInput, "STUN URI must have the form stun:<host>[:<port>] without path, query, or userinfo")
	}
	host := rest
	port := 3478
	if strings.Contains(rest, ":") {
		h, pStr, err := net.SplitHostPort(rest)
		if err != nil {
			return "", envelope.New(envelope.CodeInvalidInput, "invalid STUN host:port")
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			return "", envelope.New(envelope.CodeInvalidInput, "STUN port out of range [1, 65535]")
		}
		host = h
		port = p
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "STUN URI missing host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() == nil {
			return "", envelope.New(envelope.CodeInvalidInput, "IPv6 STUN host is unsupported in v0.4.0 (udp4 only)")
		}
		return fmt.Sprintf("stun:%s:%d", ip.To4().String(), port), nil
	}
	// Hostname validation: strict RFC 1123 labels.
	if len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid STUN hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", envelope.New(envelope.CodeInvalidInput, "invalid STUN hostname")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return "", envelope.New(envelope.CodeInvalidInput, "invalid STUN hostname")
			}
		}
	}
	return fmt.Sprintf("stun:%s:%d", strings.ToLower(host), port), nil
}

// ParseSTUNHostPort returns the normalized host and numeric port from a
// validated STUN URI.
func ParseSTUNHostPort(uri string) (host string, port int, err error) {
	norm, err := ValidateSTUNURI(uri)
	if err != nil {
		return "", 0, err
	}
	h, pStr, err := net.SplitHostPort(strings.TrimPrefix(norm, "stun:"))
	if err != nil {
		return "", 0, envelope.New(envelope.CodeInvalidInput, "invalid STUN host:port")
	}
	p, err := strconv.Atoi(pStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, envelope.New(envelope.CodeInvalidInput, "invalid STUN port")
	}
	return h, p, nil
}

// --- Structural Pre-Grant Gate (spec §3) ---

// GrantedPath is an unforgeable capability token proving that either:
//   - Provider validated the Caller's digest-matching Accept, OR
//   - Caller verified Grant and transmitted Accept.
//
// Because `sealed` is unexported, GrantedPath can ONLY be constructed by
// internal/lend's post-Accept bootstrap functions. internal/p2p's ONLY
// constructor for ICE agents and lease UDP sockets requires a valid
// GrantedPath whose EffectiveTransport != TransportRelay.
type GrantedPath struct {
	sealed             bool
	purpose            BootstrapPurpose
	role               string // "caller" or "host"
	rid                string
	leaseID            string
	fence              uint64
	effectiveTransport TransportMode
	effectiveSTUN      bool
}

func newGrantedPath(role string, g *Grant, purpose BootstrapPurpose) GrantedPath {
	if g == nil || g.Ticket == nil {
		return GrantedPath{}
	}
	return GrantedPath{
		sealed:             true,
		purpose:            purpose,
		role:               role,
		rid:                g.RID,
		leaseID:            g.Ticket.LeaseID,
		fence:              g.Ticket.Fence,
		effectiveTransport: g.EffectiveTransport,
		effectiveSTUN:      g.EffectiveSTUN,
	}
}

// Valid reports whether t was minted by a completed post-Accept bootstrap.
func (t GrantedPath) Valid() bool {
	return t.sealed &&
		(t.role == "caller" || t.role == "host") &&
		t.rid != "" &&
		t.leaseID != "" &&
		t.fence > 0 &&
		t.effectiveTransport.Valid()
}

// BootstrapPurpose names the authenticated bootstrap that minted a
// GrantedPath: a Direction 2 lend (device-slot-lend/7) or a pre-authorized
// claim (device-slot-claim/1).
type BootstrapPurpose string

const (
	PurposeLend  BootstrapPurpose = "lend"
	PurposeClaim BootstrapPurpose = "claim"
)

// RequiresCallerSig reports whether every data-lane carrier of this session
// must carry the Caller's CallerSig by the ticket's CallerIDPub: true exactly
// for sessions minted by the claim bootstrap. Direction 2 hosts keep
// accepting shipped Callers that send no CallerSig.
func (t GrantedPath) RequiresCallerSig() bool { return t.sealed && t.purpose == PurposeClaim }

// HostCallerSigPub is the key a Host requires as CallerSig on every
// data-lane carrier of the session boot minted: the ticket's CallerIDPub on
// a claim session, nil (CallerSig not required) on a Direction 2 session.
func HostCallerSigPub(boot *BootstrapResult) ed25519.PublicKey {
	if boot == nil || boot.Grant == nil || boot.Grant.Ticket == nil || !boot.Token.RequiresCallerSig() {
		return nil
	}
	return append(ed25519.PublicKey(nil), boot.Grant.Ticket.CallerIDPub...)
}

func (t GrantedPath) Role() string                      { return t.role }
func (t GrantedPath) RID() string                       { return t.rid }
func (t GrantedPath) LeaseID() string                   { return t.leaseID }
func (t GrantedPath) Fence() uint64                     { return t.fence }
func (t GrantedPath) EffectiveTransport() TransportMode { return t.effectiveTransport }
func (t GrantedPath) EffectiveSTUN() bool               { return t.effectiveSTUN }

// --- Post-Accept Signaling Messages on /v1/lend (spec §3, §4) ---

// PathCandidates carries one wave of bounded ICE candidates inside the open
// mutually pinned TLS 1.3 `/v1/lend` connection (at most 2 waves, <= 8 tuples
// total per side).
type PathCandidates struct {
	Type       string   `json:"type"`
	Version    int      `json:"v"`
	RID        string   `json:"rid"`
	Attempt    uint32   `json:"attempt"`
	Ufrag      string   `json:"ufrag"`
	Pwd        string   `json:"pwd"`
	Candidates []string `json:"candidates"`
	Complete   bool     `json:"complete"`
}

// Validate checks structural bounds of a PathCandidates wave.
func (m PathCandidates) Validate(expectedRID string) error {
	if m.Type != msgTypePathCandidates || m.Version != ProtocolVersion {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid path_candidates envelope")
	}
	if m.RID != expectedRID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "path_candidates rid mismatch")
	}
	if m.Attempt == 0 {
		return envelope.New(envelope.CodeInvalidInput, "path_candidates attempt must be positive")
	}
	if m.Ufrag == "" || len(m.Ufrag) > maxICECredLen || m.Pwd == "" || len(m.Pwd) > maxICECredLen {
		return envelope.New(envelope.CodeInvalidInput, "path_candidates requires bounded ufrag and pwd")
	}
	if len(m.Candidates) > MaxCandidatesPerSide {
		return envelope.New(envelope.CodeInvalidInput, "path_candidates exceeds %d candidate cap", MaxCandidatesPerSide)
	}
	for _, c := range m.Candidates {
		if len(c) == 0 || len(c) > maxICECandidateLine {
			return envelope.New(envelope.CodeInvalidInput, "path_candidates entry length out of bounds")
		}
	}
	return nil
}

// PathChoose is sent ONLY by the Caller on `/v1/lend` after closing its direct
// ICE/QUIC resources to instruct Provider to transition to relay dial (spec §4).
type PathChoose struct {
	Type    string                `json:"type"`
	Version int                   `json:"v"`
	RID     string                `json:"rid"`
	Path    tunnel.PathKind       `json:"path"`
	Attempt uint32                `json:"attempt"`
	Reason  tunnel.FallbackReason `json:"reason"`
}

// Validate checks structural bounds of a PathChoose message.
func (m PathChoose) Validate(expectedRID string) error {
	if m.Type != msgTypePathChoose || m.Version != ProtocolVersion {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid path_choose envelope")
	}
	if m.RID != expectedRID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "path_choose rid mismatch")
	}
	if m.Path != tunnel.PathRelay {
		return envelope.New(envelope.CodeInvalidInput, "path_choose only permits path=relay")
	}
	if m.Attempt == 0 {
		return envelope.New(envelope.CodeInvalidInput, "path_choose attempt must be positive")
	}
	if !m.Reason.Valid() || m.Reason == "" {
		return envelope.New(envelope.CodeInvalidInput, "path_choose requires valid fallback reason")
	}
	return nil
}

// SignalingMessage is a decoded post-Accept message from `/v1/lend`.
type SignalingMessage struct {
	Candidates *PathCandidates
	Choose     *PathChoose
}

// SignalingConn owns the open mutually pinned TLS 1.3 `/v1/lend` connection
// after Accept until Caller closes it after path commit (spec §3).
type SignalingConn struct {
	rid       string
	conn      signalConn
	closeConn func()
	cleanup   func()

	writeMu   sync.Mutex
	readMu    sync.Mutex
	closeOnce sync.Once
	closedCh  chan struct{}
}

// signalConn is the transport under a SignalingConn: the mutually pinned
// TLS 1.3 /v1/lend conn at activation, or the authenticated signaling ladder
// lane of a direct recovery.
type signalConn interface {
	io.Reader
	io.Writer
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func newSignalingConn(rid string, tlsConn *tls.Conn, cleanup func()) *SignalingConn {
	return &SignalingConn{
		rid:       rid,
		conn:      tlsConn,
		closeConn: func() { closeTLSConn(tlsConn) },
		cleanup:   cleanup,
		closedCh:  make(chan struct{}),
	}
}

// RID returns the bound invitation rid.
func (s *SignalingConn) RID() string {
	if s == nil {
		return ""
	}
	return s.rid
}

// Close closes the underlying TLS 1.3 and WebSocket connections idempotently.
func (s *SignalingConn) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		close(s.closedCh)
		if s.closeConn != nil {
			s.closeConn()
		}
		if s.cleanup != nil {
			s.cleanup()
		}
	})
	return nil
}

// SendCandidates writes one validated PathCandidates wave onto `/v1/lend`.
func (s *SignalingConn) SendCandidates(ctx context.Context, msg PathCandidates) error {
	if s == nil || s.conn == nil {
		return envelope.New(envelope.CodeBrokerUnreachable, "signaling channel closed")
	}
	msg.Type = msgTypePathCandidates
	msg.Version = ProtocolVersion
	msg.RID = s.rid
	if err := msg.Validate(s.rid); err != nil {
		return err
	}
	return s.writeFrame(ctx, msg)
}

// SendChoose writes one validated PathChoose{relay} message onto `/v1/lend`.
func (s *SignalingConn) SendChoose(ctx context.Context, msg PathChoose) error {
	if s == nil || s.conn == nil {
		return envelope.New(envelope.CodeBrokerUnreachable, "signaling channel closed")
	}
	msg.Type = msgTypePathChoose
	msg.Version = ProtocolVersion
	msg.RID = s.rid
	if err := msg.Validate(s.rid); err != nil {
		return err
	}
	return s.writeFrame(ctx, msg)
}

func (s *SignalingConn) writeFrame(ctx context.Context, v any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	var (
		doneCh chan struct{}
		stop   func() bool
	)
	if dl, ok := ctx.Deadline(); ok {
		_ = s.conn.SetWriteDeadline(dl)
	} else {
		_ = s.conn.SetWriteDeadline(time.Now().Add(defaultHandshakeTimeout))
	}
	if ctx.Done() != nil {
		doneCh = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(doneCh)
			_ = s.conn.SetWriteDeadline(time.Unix(1, 0))
		})
	}
	defer func() {
		if stop != nil && !stop() {
			<-doneCh
		}
		_ = s.conn.SetWriteDeadline(time.Time{})
	}()

	if err := writeBootstrapFrame(s.conn, v); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return wrapBootstrapErr("write lend signaling message", err)
	}
	return nil
}

// ReadMessage reads and strictly decodes the next post-Accept signaling message
// from `/v1/lend`.
func (s *SignalingConn) ReadMessage(ctx context.Context) (SignalingMessage, error) {
	if s == nil || s.conn == nil {
		return SignalingMessage{}, envelope.New(envelope.CodeBrokerUnreachable, "signaling channel closed")
	}
	if err := ctx.Err(); err != nil {
		return SignalingMessage{}, err
	}
	s.readMu.Lock()
	defer s.readMu.Unlock()

	var (
		doneCh chan struct{}
		stop   func() bool
	)
	if dl, ok := ctx.Deadline(); ok {
		_ = s.conn.SetReadDeadline(dl)
	} else {
		_ = s.conn.SetReadDeadline(time.Time{})
	}
	if ctx.Done() != nil {
		doneCh = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(doneCh)
			_ = s.conn.SetReadDeadline(time.Unix(1, 0))
		})
	}
	defer func() {
		if stop != nil && !stop() {
			<-doneCh
		}
		_ = s.conn.SetReadDeadline(time.Time{})
	}()

	raw, err := readBootstrapRaw(s.conn)
	if err != nil {
		if ctx.Err() != nil {
			return SignalingMessage{}, ctx.Err()
		}
		return SignalingMessage{}, wrapBootstrapErr("read lend signaling message", err)
	}
	msgType, err := peekBootstrapMessageType(raw)
	if err != nil {
		return SignalingMessage{}, err
	}
	switch msgType {
	case msgTypePathCandidates:
		var pc PathCandidates
		if err := decodeStrictJSON(raw, &pc); err != nil {
			return SignalingMessage{}, err
		}
		if err := pc.Validate(s.rid); err != nil {
			return SignalingMessage{}, err
		}
		return SignalingMessage{Candidates: &pc}, nil

	case msgTypePathChoose:
		var ch PathChoose
		if err := decodeStrictJSON(raw, &ch); err != nil {
			return SignalingMessage{}, err
		}
		if err := ch.Validate(s.rid); err != nil {
			return SignalingMessage{}, err
		}
		return SignalingMessage{Choose: &ch}, nil

	default:
		return SignalingMessage{}, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected lend signaling message type")
	}
}

// --- Direct Path Interface (consumed by internal/lend & internal/cli; implemented by internal/p2p) ---

// DirectBudgets holds the clamped ICE connect budget, post-selection QUIC +
// dual-lane handshake budget, combined direct attempt cap, and total
// post-Accept signaling/pre-Commit cap (v0.7.0 spec §1 D1.4).
type DirectBudgets struct {
	ICETimeout       time.Duration
	HandshakeTimeout time.Duration
	DirectTotal      time.Duration
	PostAcceptCap    time.Duration
}

// ComputeDirectBudgets clamps the split ICE connect budget and post-selection
// QUIC + dual-lane handshake budget against every outer bound: remaining lease
// lifetime, owner wait cap, broker paired grace, and post-Accept total cap.
// Pass <= 0 for any optional bound to use its default (or omit leaseRem when
// unbounded). A negative leaseRem yields all-zero budgets.
func ComputeDirectBudgets(iceTimeout, handshakeTimeout, leaseRem, ownerWaitCap, brokerPairedGrace, postAcceptCap time.Duration) DirectBudgets {
	if leaseRem < 0 {
		return DirectBudgets{}
	}
	if iceTimeout <= 0 {
		iceTimeout = DefaultDirectTimeout
	}
	if handshakeTimeout <= 0 {
		handshakeTimeout = DefaultDirectHandshakeTimeout
	}
	capDur := postAcceptCap
	if capDur <= 0 {
		capDur = DefaultPostAcceptNegotiationCap
	}
	if brokerPairedGrace <= 0 {
		brokerPairedGrace = DefaultBrokerPairedGrace
	}
	if capDur > brokerPairedGrace {
		capDur = brokerPairedGrace
	}
	if ownerWaitCap > 0 && capDur > ownerWaitCap {
		capDur = ownerWaitCap
	}
	if leaseRem > 0 && capDur > leaseRem {
		capDur = leaseRem
	}
	if iceTimeout > capDur {
		iceTimeout = capDur
	}
	if handshakeTimeout > capDur {
		handshakeTimeout = capDur
	}
	directTotal := iceTimeout + handshakeTimeout
	if directTotal > capDur {
		directTotal = capDur
	}
	return DirectBudgets{
		ICETimeout:       iceTimeout,
		HandshakeTimeout: handshakeTimeout,
		DirectTotal:      directTotal,
		PostAcceptCap:    capDur,
	}
}

// DirectFallbackError classifies a pure reachability failure during direct
// ICE/QUIC negotiation that permits Caller (in auto mode) to fall back to relay.
// Security/policy/binding/fence/deadline failures MUST NEVER return this error.
type DirectFallbackError struct {
	Reason      tunnel.FallbackReason
	Err         error
	Attribution *tunnel.PathAttribution
}

func (e *DirectFallbackError) Error() string {
	if e == nil || e.Reason == "" {
		return "direct path unreachable"
	}
	return fmt.Sprintf("direct path unreachable (%s)", e.Reason)
}

func (e *DirectFallbackError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AsDirectFallbackError unwraps err as a *DirectFallbackError if present.
func AsDirectFallbackError(err error) (*DirectFallbackError, bool) {
	var fe *DirectFallbackError
	if errors.As(err, &fe) && fe != nil && fe.Reason.Valid() && fe.Reason != "" {
		return fe, true
	}
	return nil, false
}

// DirectAttemptParams carries post-Accept credentials, hooks, and local budgets
// for one direct ICE+QUIC establishment attempt.
type DirectAttemptParams struct {
	// Token is the unforgeable post-Accept GrantedPath capability.
	Token        GrantedPath
	Signaling    *SignalingConn
	SignalingCtx context.Context // optional outer /v1/lend lifetime ctx (never cancelled by directCtx so live WebSockets survive direct fallback/commit)
	Ticket       *tunnel.Ticket

	// Caller-side credentials (used by EstablishCaller).
	CallerPriv      ed25519.PrivateKey // Csk
	CallerDataPriv  *ecdh.PrivateKey   // Xc
	ExpectedHostPub ed25519.PublicKey  // Hsk pub

	// Host-side credentials (used by EstablishHost).
	HostPriv          ed25519.PrivateKey // Hsk
	HostEphPriv       *ecdh.PrivateKey   // Xh
	ExpectedCallerPub ed25519.PublicKey  // Csk pub

	// Record-layer live security & deadline checks.
	CheckFence       tunnel.FenceCheck
	CtlCheckFence    tunnel.FenceCheck
	CheckDeadline    tunnel.DeadlineCheck
	CtlCheckDeadline tunnel.DeadlineCheck

	// Local-only STUN config (never populated from peer).
	STUNURI           string
	STUNGatherTimeout time.Duration
	// Owner-only TURN/UDP config (never populated on Caller, never from peer,
	// and never read or allocated under forced relay or forced direct).
	TURNURI        string
	TURNCredential TURNCredentialProvider
	// Class restricts a governed candidate's ICE pairs (v0.9.0 spec §9
	// order direct -> TURN -> relay): ClassTURN pairs only with the owner's
	// TURN relay candidates, ClassDirect never allocates or accepts TURN.
	Class                  PathClass
	DirectTimeout          time.Duration // ICE connect budget (default 5 s)
	DirectHandshakeTimeout time.Duration // post-selection QUIC + dual-lane handshake budget (default 3 s)
	Epoch                  uint64
	Watchdog               tunnel.WatchdogConfig
	Now                    func() time.Time
	NowMono                func() time.Duration
	OnCommit               func(path tunnel.PathKind, epoch uint64) error
	// CommitGuard is the Host floor check for a recovery carrier (v0.9.0
	// spec §6.3), installed on the Session before it reads ctl.
	CommitGuard func(path tunnel.PathKind, base, epoch uint64) error
}

// DirectResult holds the established direct Session (wrapping 2 native QUIC
// streams running the unified Goal 02 smux v2 + EncryptedConn + ctl stack)
// and optional zero-secret direct-attempt attribution.
type DirectResult struct {
	Session     *tunnel.Session
	Attribution *tunnel.PathAttribution
}

// DirectProvider establishes a direct ICE/QUIC tunnel.Session after Accept.
// Implemented exclusively by internal/p2p and injected from internal/cli.
// PathClass restricts the ICE pairs of a direct attempt.
type PathClass string

const (
	// ClassAny pairs on any allowed candidate (epoch 1 and recovery).
	ClassAny PathClass = ""
	// ClassDirect pairs only host/srflx candidates: no TURN allocation.
	ClassDirect PathClass = "direct"
	// ClassTURN pairs only with the owner's TURN relay candidates.
	ClassTURN PathClass = "turn"
)

// CandidateClass is the ICE class of a governed candidate for path: a
// TURN candidate pairs only through the owner's relay, a direct-tier one
// never uses TURN.
func CandidateClass(path tunnel.PathKind) PathClass {
	if path == tunnel.PathTurnUDP {
		return ClassTURN
	}
	return ClassDirect
}

type DirectProvider interface {
	// EstablishCaller runs ICE (controlling) + QUIC client + 2-lane handshakes
	// and returns a unified tunnel.Session ready for Caller's single Commit.
	EstablishCaller(ctx context.Context, p DirectAttemptParams) (*DirectResult, error)

	// EstablishHost runs ICE (controlled) + QUIC server + 2-lane handshakes.
	// Incoming SignalingConn messages are delivered via remoteCandCh; if the
	// remote peer chooses relay or /v1/lend closes before direct completes,
	// ctx is cancelled by the Provider state machine.
	EstablishHost(ctx context.Context, p DirectAttemptParams, remoteCandCh <-chan PathCandidates) (*DirectResult, error)
}

// --- Direct QUIC TLS 1.3 Pinning Helpers (reusing bootstrap.go helpers, spec §2) ---

func verifyDirectConnectionState(cs tls.ConnectionState, expectedPub ed25519.PublicKey, alpn string) error {
	if cs.Version != tls.VersionTLS13 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC requires TLS 1.3")
	}
	if cs.NegotiatedProtocol != alpn {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC ALPN mismatch %q", cs.NegotiatedProtocol)
	}
	if cs.DidResume {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC forbids TLS session resumption")
	}
	if len(cs.PeerCertificates) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC requires one pinned peer certificate")
	}
	pub, ok := cs.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC peer certificate missing Ed25519 key")
	}
	if err := verifyPinnedEd25519Cert([][]byte{cs.PeerCertificates[0].Raw}, expectedPub); err != nil {
		return err
	}
	return nil
}

// DirectServerTLSConfig builds the Provider/Host QUIC TLS 1.3 server config:
// presents self-signed Ed25519 cert for Hsk, pins Caller's Csk public key C,
// enforces TLS 1.3, exact ALPN device-slot-data/7, no 0-RTT, no session tickets.
func DirectServerTLSConfig(hostPriv ed25519.PrivateKey, expectedCallerPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	return PinnedServerTLS(hostPriv, expectedCallerPub, now, DirectALPN)
}

// PinnedServerTLS is the Host's TLS 1.3 config for one QUIC connection of a
// lease, named by alpn: both ends pinned to the ticket's keys, no tickets, no
// resumption, no early data.
func PinnedServerTLS(hostPriv ed25519.PrivateKey, expectedCallerPub ed25519.PublicKey, now time.Time, alpn string) (*tls.Config, error) {
	if len(expectedCallerPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC server requires 32-byte caller key pin C")
	}
	pin := append(ed25519.PublicKey(nil), expectedCallerPub...)
	cert, err := selfSignedEd25519Cert(hostPriv, true, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		NextProtos:             []string{alpn},
		SessionTicketsDisabled: true,
		ClientAuth:             tls.RequireAnyClientCert,
		Certificates:           []tls.Certificate{cert},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPinnedEd25519Cert(rawCerts, pin)
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyDirectConnectionState(cs, pin, alpn)
		},
	}, nil
}

// DirectClientTLSConfig builds the Caller QUIC TLS 1.3 client config:
// presents self-signed Ed25519 cert for Csk, pins Host's Hsk public key H,
// enforces TLS 1.3, exact ALPN device-slot-data/7, no 0-RTT, no session tickets.
func DirectClientTLSConfig(callerPriv ed25519.PrivateKey, expectedHostPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	return PinnedClientTLS(callerPriv, expectedHostPub, now, DirectALPN)
}

// PinnedClientTLS is the Caller's side of PinnedServerTLS.
func PinnedClientTLS(callerPriv ed25519.PrivateKey, expectedHostPub ed25519.PublicKey, now time.Time, alpn string) (*tls.Config, error) {
	if len(expectedHostPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC client requires 32-byte host key pin H")
	}
	pin := append(ed25519.PublicKey(nil), expectedHostPub...)
	cert, err := selfSignedEd25519Cert(callerPriv, false, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		NextProtos:             []string{alpn},
		SessionTicketsDisabled: true,
		ClientSessionCache:     nil,
		Certificates:           []tls.Certificate{cert},
		// InsecureSkipVerify disables system Web PKI CA lookup ONLY; exact
		// raw Ed25519 key pinning on Hsk, TLS 1.3, exact ALPN, and no
		// resumption are enforced by VerifyPeerCertificate + VerifyConnection.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPinnedEd25519Cert(rawCerts, pin)
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyDirectConnectionState(cs, pin, alpn)
		},
	}, nil
}
