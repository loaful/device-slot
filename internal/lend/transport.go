package lend

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// TransportMode selects the data-plane path negotiation mode (spec §§3, 4).
type TransportMode string

const (
	TransportAuto   TransportMode = "auto"
	TransportDirect TransportMode = "direct"
	TransportRelay  TransportMode = "relay"

	// DefaultSTUNURI is the publicly disclosed default STUN server used for
	// bounded post-Accept srflx gathering when STUN is enabled (spec §3, §9 C6).
	DefaultSTUNURI = "stun:stun.cloudflare.com:3478"

	// Direct path timing and candidate bounds (v0.7.0 spec §1 D1.4).
	// DefaultDirectTimeout is the budget of the Caller's first ICE round.
	DefaultDirectTimeout            = 5 * time.Second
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
	role               string // "caller" or "host"
	rid                string
	leaseID            string
	fence              uint64
	effectiveTransport TransportMode
	effectiveSTUN      bool
}

func newGrantedPath(role string, g *Grant) GrantedPath {
	if g == nil || g.Ticket == nil {
		return GrantedPath{}
	}
	return GrantedPath{
		sealed:             true,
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

// PathChoose is sent ONLY by the Caller on `/v1/lend` and lets the lease
// begin over the relay as well: direct found nothing, or not yet.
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
	conn      *tls.Conn
	closeConn func()
	cleanup   func()

	writeMu   sync.Mutex
	readMu    sync.Mutex
	closeOnce sync.Once
	closedCh  chan struct{}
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

// leaseSecretLabel names the export of the Grant exchange's TLS session that is
// the lease secret.
const leaseSecretLabel = "EXPORTER-device-slot-lease-secret/2"

// leaseSecret derives the lease secret from the Grant exchange itself, which
// only the two sides of that exchange can do. The keys of the lease's route
// frames and its room at the broker come from it. It is of the session alone,
// because a lease may begin before its ticket is there: a session grants one
// lease at most, and the lease's Hello binds the ticket.
func leaseSecret(conn *tls.Conn) ([]byte, error) {
	cs := conn.ConnectionState()
	secret, err := cs.ExportKeyingMaterial(leaseSecretLabel, nil, 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "lend TLS session cannot export the lease secret")
	}
	return secret, nil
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

// PathClass restricts the ICE pairs of a direct attempt.
type PathClass string

const (
	// ClassAny pairs on any allowed candidate (the first round).
	ClassAny PathClass = ""
	// ClassDirect pairs only host/srflx candidates: no TURN allocation.
	ClassDirect PathClass = "direct"
	// ClassTURN pairs only with the owner's TURN relay candidates.
	ClassTURN PathClass = "turn"
)

// RoundParams is what one ICE round of a lease needs. Every address, socket
// and TURN allocation stays behind the post-Accept GrantedPath gate, whichever
// round of the lease it is.
type RoundParams struct {
	Token               GrantedPath
	TicketExpiresAtUnix int64
	STUNURI             string
	STUNGatherTimeout   time.Duration
	// Owner-only TURN/UDP, never populated on the Caller.
	TURNURI        string
	TURNCredential TURNCredentialProvider
	CheckDeadline  tunnel.DeadlineCheck
	Now            func() time.Time
	RoundRequest
}

// RoundRequest is what differs from one round of a lease to the next. Send
// carries this side's candidate waves to the peer, Remote brings the peer's.
type RoundRequest struct {
	Class   PathClass
	Timeout time.Duration // default DefaultDirectTimeout
	Send    func(context.Context, PathCandidates) error
	Remote  <-chan PathCandidates
}

// RoundFunc runs one ICE round until ctx ends.
type RoundFunc func(ctx context.Context, r RoundRequest) (UDPRoute, *tunnel.PathAttribution, error)

// UDPRoute is one UDP route between the two sides of a lease, on sockets of its
// own. It carries opaque frames.
type UDPRoute interface {
	route.UDPLink
	// Path is the kind of route this is now: another way may be another kind.
	Path() tunnel.PathKind
	// Read returns the next frame and the way it came on, nil for the settled
	// one.
	Read([]byte) (int, route.Way, error)
	// Rebind moves the sockets to the addresses this side has now, and says
	// whether the peer may be found again over them.
	Rebind() bool
	// Adopt lets the route also be found where the later round that left u, a
	// route without a settled way, looked for it. u is the route's then; it
	// stays the caller's when Adopt says no.
	Adopt(u UDPRoute) bool
}

// DirectProvider finds UDP routes after Accept. Implemented exclusively by
// internal/p2p and injected from internal/cli.
type DirectProvider interface {
	// Round runs one ICE round, controlling on the Caller. The attribution is
	// never nil once sockets were involved. A round that found no path yet may
	// return, beside its error, a route without a settled way: the sides know
	// each other's addresses, and may ask there again.
	Round(ctx context.Context, p RoundParams) (UDPRoute, *tunnel.PathAttribution, error)
	// LocalInterfaces digests the local addresses a round would gather from,
	// "" while there is none. It opens no socket.
	LocalInterfaces(token GrantedPath) (string, error)
}

// LeaseConfig is one side of one lease's transport.
type LeaseConfig struct {
	Caller    bool
	Transport TransportMode
	// Key is this side's own key: Csk on the Caller, Hsk on the Host. PeerKey
	// pins the peer's; the ticket's is taken when it is empty.
	Key     ed25519.PrivateKey
	PeerKey ed25519.PublicKey
	// Secret is the lease secret both sides hold from the Grant exchange
	// (BootstrapResult.Secret).
	Secret     []byte
	Broker     string
	HTTPClient *http.Client // nil in production

	// Round runs one ICE round, and Addresses digests the local addresses it
	// would use. Both are nil under forced relay.
	Round     RoundFunc
	Addresses func() string
	// TURN says that this Host has a TURN server to offer.
	TURN bool
	Now  func() time.Time

	// LeaseTerms may come later (Lease.Grant) when PeerKey is set.
	LeaseTerms
}

// LeaseTerms is what the Grant brings.
type LeaseTerms struct {
	Ticket *tunnel.Ticket
	// CheckFence and CheckDeadline gate every byte of payload. The control
	// stream outlives the access to the device by a moment, to say why it
	// ended, and has its own two.
	CheckFence       tunnel.FenceCheck
	CheckDeadline    tunnel.DeadlineCheck
	CheckCtlFence    tunnel.FenceCheck
	CheckCtlDeadline tunnel.DeadlineCheck

	// OnLink receives every change of the routes, in order.
	OnLink      func(LinkStatus)
	OnBootPhase func(string)
}

// LeaseTiming is how long the parts of a lease's handshake took.
type LeaseTiming struct {
	Opened       time.Time
	Began        time.Time // when a route was there to begin on
	Answered     bool      // the Host answered the Caller's Hello
	QUIC, Commit time.Duration
}

// Lease is the transport of one lease (internal/leaseconn, injected from
// internal/cli): connections that live as long as the lease, over routes that
// come and go below them.
type Lease interface {
	tunnel.LeaseLink

	// FirstRound runs a round whose candidates travel on the /v1/lend
	// channel, before the lease has any, and adds the route it finds.
	FirstRound(ctx context.Context, r RoundRequest) (*tunnel.PathAttribution, error)
	// UseRoom lets the lease begin over the relay.
	UseRoom()
	// Begin starts to make the connections, before Handshake asks for them.
	// Nothing is committed by it, and nothing served.
	Begin()
	// FirstFlight is what this side's first connection has sent first, and
	// TakeFlight gives a side the peer's: a channel that is open already may
	// carry both before the lease has a route. FirstFlight may return nothing.
	FirstFlight() [][]byte
	TakeFlight(pkts [][]byte)
	// Grant gives the terms to a lease that was opened without. A ticket that
	// pins another peer than PeerKey is refused.
	Grant(LeaseTerms) error
	// Handshake makes the connections over whatever route appears first and
	// commits the lease. After an error the lease has ended.
	Handshake(ctx context.Context) error
	Timing() LeaseTiming

	// SetSetup records how the first route was found: how long it took, and
	// why it was not direct.
	SetSetup(took time.Duration, why tunnel.FallbackReason)
	SetLocalAttribution(a tunnel.PathAttribution)
	SendAttribution(ctx context.Context, a tunnel.PathAttribution) error
	SendBootPhase(ctx context.Context, phase string) error

	LinkStatus() LinkStatus
	RTT() time.Duration
}

// LeaseOpener prepares the transport of a lease. It has no route yet.
type LeaseOpener func(LeaseConfig) (Lease, error)

// RelayOpener makes ready to open one lease whose room is at broker: it
// connects there and asks for nothing yet. drop closes what the lease did not
// take. A lease that does not begin over the relay for certain drops it at
// once, so that none that is found direct leaves a connection at the broker.
type RelayOpener func(broker string) (open LeaseOpener, drop func())

// --- TLS 1.3 pinning of a lease's QUIC connections (reusing bootstrap.go helpers, spec §2) ---

// ConnProof ties a connection that a lease makes later to the one that the
// lease was confirmed on: each side's certificate carries what only the two ends
// of that one can compute. The zero value is for that one itself.
type ConnProof struct{ Own, Peer []byte }

func verifyDirectConnectionState(cs tls.ConnectionState, expectedPub ed25519.PublicKey, alpn string, proof []byte) error {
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
	if subtle.ConstantTimeCompare(cs.PeerCertificates[0].SubjectKeyId, proof) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC connection belongs to another lease")
	}
	return nil
}

// PinnedServerTLS is the Host's TLS 1.3 config for one QUIC connection of a
// lease, named by alpn: both ends pinned to the ticket's keys and holding proof,
// no tickets, no resumption, no early data.
func PinnedServerTLS(hostPriv ed25519.PrivateKey, expectedCallerPub ed25519.PublicKey, now time.Time, alpn string, proof ConnProof) (*tls.Config, error) {
	if len(expectedCallerPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC server requires 32-byte caller key pin C")
	}
	pin := append(ed25519.PublicKey(nil), expectedCallerPub...)
	cert, err := selfSignedEd25519Cert(hostPriv, true, now, proof.Own)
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
			return verifyDirectConnectionState(cs, pin, alpn, proof.Peer)
		},
	}, nil
}

// PinnedClientTLS is the Caller's side of PinnedServerTLS.
func PinnedClientTLS(callerPriv ed25519.PrivateKey, expectedHostPub ed25519.PublicKey, now time.Time, alpn string, proof ConnProof) (*tls.Config, error) {
	if len(expectedHostPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC client requires 32-byte host key pin H")
	}
	pin := append(ed25519.PublicKey(nil), expectedHostPub...)
	cert, err := selfSignedEd25519Cert(callerPriv, false, now, proof.Own)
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
			return verifyDirectConnectionState(cs, pin, alpn, proof.Peer)
		},
	}, nil
}
