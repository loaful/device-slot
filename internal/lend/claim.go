package lend

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Pre-authorized claim (spec §4.2, §4.3): a Provider mints one single-use
// claim link for one reserved device and freezes its terms; whoever holds the
// link claims that device as Caller over device-slot-claim/3. The offerer is
// the TLS 1.3 server with the link's offer key h, pinning the client key
// P = pub(i); the claimer is the TLS client with Psk from i, pinning h.

const (
	// ClaimALPN is the exact TLS 1.3 ALPN of the claim bootstrap and its
	// post-Accept signaling channel. Direction 2 keeps LendALPN.
	//
	// The link's offer key h is the lease's host key, and the lease's secret
	// comes from the handshake alone. So a claim that asks for nothing but the
	// relay comes into the lease's room and makes its connection while the Grant
	// is still under way.
	ClaimALPN = "device-slot-claim/3"
	// ClaimURLPrefix is the native claim link prefix; its fields ride in the
	// fragment, never a query.
	ClaimURLPrefix = "device-slot://claim#"
	// ClaimLinkVersion is the only claim link grammar version.
	ClaimLinkVersion = 1
	// MaxClaimWindow bounds how long a claim link stays claimable.
	MaxClaimWindow = MaxOfferTTL

	msgTypeClaimRequest = "claim_request"
	msgTypeClaimFlight  = "claim_flight"

	defaultClaimDecisionTimeout = 20 * time.Second
	claimReadyTimeout           = 10 * time.Second
)

// claimKeys is the exact closed key set of a claim link, in canonical order.
var claimKeys = []string{"v", "b", "r", "h", "i", "x", "a", "p", "k", "s", "t"}

// ClaimOffer is the parsed content of a claim link: the route, the offer key
// h, the claim seed i, the claim window end x, and the frozen offer terms.
// ClaimSeed is bearer key material: it never appears in a URL query, a
// broker API, a log, or a file.
type ClaimOffer struct {
	BrokerURL     string
	RID           string
	OfferPub      ed25519.PublicKey
	ClaimSeed     []byte
	ExpiresAtUnix int64
	Rights        Rights
	Platform      string // android | ios
	DeviceKind    string // physical | emulator | simulator
	RequireScreen bool
	TTLSec        int
}

// String redacts the bearer parts, RID and ClaimSeed.
func (o ClaimOffer) String() string {
	return fmt.Sprintf("ClaimOffer{broker=%s offer=%s exp=%d rights=%s platform=%s kind=%s}",
		o.BrokerURL, tunnel.KeyFingerprint(o.OfferPub), o.ExpiresAtUnix, o.Rights, o.Platform, o.DeviceKind)
}

// GoString prevents %#v from leaking RID and ClaimSeed.
func (o ClaimOffer) GoString() string { return o.String() }

// MarshalJSON refuses serialization so ClaimSeed cannot reach disk or logs.
func (o ClaimOffer) MarshalJSON() ([]byte, error) {
	return nil, envelope.New(envelope.CodeInternal, "claim offer must stay in memory and cannot be marshaled")
}

// RecipientKey derives the claimer's TLS key (P, Psk) from ClaimSeed.
func (o ClaimOffer) RecipientKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	if len(o.ClaimSeed) != InviteSeedBytes {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "claim seed must be %d bytes", InviteSeedBytes)
	}
	priv := ed25519.NewKeyFromSeed(o.ClaimSeed)
	return append(ed25519.PublicKey(nil), priv.Public().(ed25519.PublicKey)...), priv, nil
}

// HasScreen reports whether the frozen offer serves a screen (every right but info).
func (o ClaimOffer) HasScreen() bool { return o.Rights.AllowsScreen() }

// kindFilter maps the frozen exact device kind to the Request kind filter.
func (o ClaimOffer) kindFilter() KindFilter {
	if o.DeviceKind == tunnel.DeviceKindPhysical {
		return KindFilterPhysical
	}
	return KindFilterSimulator
}

func (o ClaimOffer) validate() error {
	canon, err := NormalizeBrokerURL(o.BrokerURL)
	if err != nil || canon != o.BrokerURL {
		return envelope.New(envelope.CodeInvalidInput, "claim link broker is not in canonical form")
	}
	if !v2RIDRe.MatchString(o.RID) {
		return envelope.New(envelope.CodeInvalidInput, "claim link rid must be 32 lowercase hex characters")
	}
	if len(o.OfferPub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeInvalidInput, "claim link offer key must be 32 bytes")
	}
	if len(o.ClaimSeed) != InviteSeedBytes {
		return envelope.New(envelope.CodeInvalidInput, "claim link seed must be 32 bytes")
	}
	if o.ExpiresAtUnix <= 0 || !v2ExpRe.MatchString(strconv.FormatInt(o.ExpiresAtUnix, 10)) {
		return envelope.New(envelope.CodeInvalidInput, "claim link expiry is out of range")
	}
	return validateOfferTerms(o.Rights, o.Platform, o.DeviceKind, o.RequireScreen, o.TTLSec)
}

func validateOfferTerms(rights Rights, platform, kind string, requireScreen bool, ttlSec int) error {
	if !rights.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "claim offer rights must be info, view, interact, or debug")
	}
	if !tunnel.ValidPlatformDeviceKind(platform, kind) {
		return envelope.New(envelope.CodeInvalidInput, "claim offer platform and device kind do not match")
	}
	// The same screen rule as Request.Validate: info has no screen; view and
	// interact always need one.
	if rights == RightsInfo && requireScreen {
		return envelope.New(envelope.CodeInvalidInput, "claim offer info rights carry no screen")
	}
	if (rights == RightsView || rights == RightsInteract) && !requireScreen {
		return envelope.New(envelope.CodeInvalidInput, "claim offer view/interact rights require the screen")
	}
	if ttlSec < int(MinLeaseTTL/time.Second) || ttlSec > int(MaxLeaseTTL/time.Second) {
		return envelope.New(envelope.CodeInvalidInput, "claim offer lease ttl must be between %s and %s", MinLeaseTTL, MaxLeaseTTL)
	}
	return nil
}

// fragment renders the canonical claim link fields (without '#').
func (o ClaimOffer) fragment() (string, error) {
	if err := o.validate(); err != nil {
		return "", err
	}
	screen := "0"
	if o.RequireScreen {
		screen = "1"
	}
	var b strings.Builder
	b.WriteString("v=" + strconv.Itoa(ClaimLinkVersion))
	b.WriteString("&b=" + base64.RawURLEncoding.EncodeToString([]byte(o.BrokerURL)))
	b.WriteString("&r=" + o.RID)
	b.WriteString("&h=" + base64.RawURLEncoding.EncodeToString(o.OfferPub))
	b.WriteString("&i=" + base64.RawURLEncoding.EncodeToString(o.ClaimSeed))
	b.WriteString("&x=" + strconv.FormatInt(o.ExpiresAtUnix, 10))
	b.WriteString("&a=" + string(o.Rights))
	b.WriteString("&p=" + o.Platform)
	b.WriteString("&k=" + o.DeviceKind)
	b.WriteString("&s=" + screen)
	b.WriteString("&t=" + strconv.Itoa(o.TTLSec))
	return b.String(), nil
}

// BuildClaimNativeURL renders device-slot://claim#<fields> (at most 512 bytes).
func BuildClaimNativeURL(o ClaimOffer) (string, error) {
	frag, err := o.fragment()
	if err != nil {
		return "", err
	}
	out := ClaimURLPrefix + frag
	if len(out) > MaxInvitationURLBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "claim link exceeds %d bytes", MaxInvitationURLBytes)
	}
	return out, nil
}

// BuildClaimURL renders the one printed form, <b>/open#<fields>. Its page
// origin and prefix are always the broker's own (no separate open origin),
// and both it and the native form fit in 512 bytes.
func BuildClaimURL(o ClaimOffer) (string, error) {
	if _, err := BuildClaimNativeURL(o); err != nil {
		return "", err
	}
	frag, _ := o.fragment()
	out := o.BrokerURL + OpenWebPath + "#" + frag
	if len(out) > MaxInvitationURLBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "claim link exceeds %d bytes", MaxInvitationURLBytes)
	}
	return out, nil
}

//go:noinline
func badClaim(why string) (ClaimOffer, error) {
	return ClaimOffer{}, envelope.New(envelope.CodeInvalidInput, "claim link %s", why)
}

// IsClaimURL reports whether raw is shaped like a claim link (native, or a
// web link whose fragment carries the claim key h). It never validates.
func IsClaimURL(raw string) bool {
	if strings.HasPrefix(raw, ClaimURLPrefix) {
		return true
	}
	_, frag, ok := strings.Cut(raw, "#")
	return ok && (strings.HasPrefix(frag, "v="+strconv.Itoa(ClaimLinkVersion)+"&") || strings.Contains("&"+frag, "&h="))
}

// ParseClaimURL strictly parses either the printed <b>/open#... claim link
// or the native device-slot://claim#... link, with zero I/O. A web link must
// be served at its own broker: the part before '#' must equal b + "/open".
// Errors never quote raw or the seed.
func ParseClaimURL(raw string) (ClaimOffer, error) {
	if len(raw) > MaxInvitationURLBytes {
		return badClaim("exceeds 512 bytes")
	}
	var before, frag string
	if rest, ok := strings.CutPrefix(raw, ClaimURLPrefix); ok {
		frag = rest
	} else {
		var hasHash bool
		before, frag, hasHash = strings.Cut(raw, "#")
		if !hasHash || !(strings.HasPrefix(before, "https://") || strings.HasPrefix(before, "http://")) {
			return badClaim("must be a " + ClaimURLPrefix + " or https://.../open#... link")
		}
		if strings.ContainsAny(before, "?%") {
			return badClaim("must not carry a query string or percent-encoding")
		}
	}
	if frag == "" || strings.ContainsAny(frag, "#?%") {
		return badClaim("must carry its fields in the fragment without percent-encoding")
	}
	o, err := parseClaimFragment(frag)
	if err != nil {
		return ClaimOffer{}, err
	}
	if before != "" && before != o.BrokerURL+OpenWebPath {
		return badClaim("page origin and prefix must equal its broker")
	}
	if _, err := BuildClaimURL(o); err != nil {
		return ClaimOffer{}, err
	}
	return o, nil
}

func parseClaimFragment(frag string) (ClaimOffer, error) {
	seen := make(map[string]string, len(claimKeys))
	for _, item := range strings.Split(frag, "&") {
		key, val, ok := strings.Cut(item, "=")
		if !ok {
			return badClaim("has an item without '='")
		}
		known := false
		for _, k := range claimKeys {
			if k == key {
				known = true
				break
			}
		}
		if !known {
			return badClaim("has an unknown key")
		}
		if _, dup := seen[key]; dup {
			return badClaim("repeats key " + key)
		}
		if !v2ValueRe.MatchString(val) {
			return badClaim("has a " + key + " value outside [A-Za-z0-9_-]")
		}
		seen[key] = val
	}
	if len(seen) != len(claimKeys) || seen["v"] != strconv.Itoa(ClaimLinkVersion) {
		return badClaim("must carry v=1 and all of b, r, h, i, x, a, p, k, s, t")
	}
	bBytes, err := decodeStrictRawURL(seen["b"])
	if err != nil {
		return badClaim("has invalid base64url in b")
	}
	broker := string(bBytes)
	if canon, err := NormalizeBrokerURL(broker); err != nil || canon != broker {
		return badClaim("has a non-canonical or unsafe broker URL in b")
	}
	hBytes, err := decodeStrictRawURL(seen["h"])
	if err != nil || len(hBytes) != ed25519.PublicKeySize {
		return badClaim("h must be a 32-byte raw base64url Ed25519 public key")
	}
	iBytes, err := decodeStrictRawURL(seen["i"])
	if err != nil || len(iBytes) != InviteSeedBytes {
		return badClaim("i must be a 32-byte raw base64url seed")
	}
	if !v2ExpRe.MatchString(seen["x"]) {
		return badClaim("x must be a positive Unix timestamp in seconds")
	}
	exp, err := strconv.ParseInt(seen["x"], 10, 64)
	if err != nil {
		return badClaim("x is out of range")
	}
	var screen bool
	switch seen["s"] {
	case "0":
	case "1":
		screen = true
	default:
		return badClaim("s must be 0 or 1")
	}
	if !v2ExpRe.MatchString(seen["t"]) || len(seen["t"]) > 4 {
		return badClaim("t must be a lease ttl in seconds")
	}
	ttl, _ := strconv.Atoi(seen["t"])
	o := ClaimOffer{
		BrokerURL:     broker,
		RID:           seen["r"],
		OfferPub:      ed25519.PublicKey(hBytes),
		ClaimSeed:     iBytes,
		ExpiresAtUnix: exp,
		Rights:        Rights(seen["a"]),
		Platform:      seen["p"],
		DeviceKind:    seen["k"],
		RequireScreen: screen,
		TTLSec:        ttl,
	}
	if err := o.validate(); err != nil {
		return badClaim("has invalid offer terms")
	}
	return o, nil
}

// OfferTerms are the frozen terms of one claim offer.
type OfferTerms struct {
	Rights        Rights
	Platform      string
	DeviceKind    string
	RequireScreen bool
	TTL           time.Duration
}

// OfferSecret is the Provider's memory-only material for one claim offer:
// the link view plus the offer signing key Hb. It is never logged,
// persisted, or sent to the broker; the link crosses to the publishing
// parent only on the private readiness channel.
type OfferSecret struct {
	Offer     ClaimOffer
	OfferPriv ed25519.PrivateKey
	CreatedAt time.Time
	Window    time.Duration
}

// String redacts every secret field.
func (s OfferSecret) String() string { return "OfferSecret{" + s.Offer.String() + "}" }

// GoString prevents %#v from leaking secret fields.
func (s OfferSecret) GoString() string { return s.String() }

// MarshalJSON refuses serialization.
func (s OfferSecret) MarshalJSON() ([]byte, error) {
	return nil, envelope.New(envelope.CodeInternal, "claim offer secret must stay in memory and cannot be marshaled")
}

// NewOfferSecret mints a fresh rid, offer key Hb/h, and claim seed i for a
// claim window of at most MaxClaimWindow, freezing terms.
func NewOfferSecret(brokerURL string, window time.Duration, terms OfferTerms, now time.Time) (*OfferSecret, error) {
	canon, err := NormalizeBrokerURL(brokerURL)
	if err != nil {
		return nil, err
	}
	if window <= 0 || window > MaxClaimWindow {
		return nil, envelope.New(envelope.CodeInvalidInput, "claim window must be between 1s and %s", MaxClaimWindow)
	}
	if terms.TTL%time.Second != 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "claim offer lease ttl must be whole seconds")
	}
	if now.IsZero() {
		now = time.Now()
	}
	var rid [RIDBytes]byte
	if _, err := io.ReadFull(rand.Reader, rid[:]); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate claim rid: %v", err)
	}
	hPub, hPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return nil, err
	}
	seed := make([]byte, InviteSeedBytes)
	if _, err := io.ReadFull(rand.Reader, seed); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate claim seed: %v", err)
	}
	exp := now.Add(window).Unix()
	if exp <= now.Unix() {
		return nil, envelope.New(envelope.CodeInvalidInput, "claim window must end at least 1 second in the future")
	}
	s := &OfferSecret{
		Offer: ClaimOffer{
			BrokerURL:     canon,
			RID:           hex.EncodeToString(rid[:]),
			OfferPub:      hPub,
			ClaimSeed:     seed,
			ExpiresAtUnix: exp,
			Rights:        terms.Rights,
			Platform:      terms.Platform,
			DeviceKind:    terms.DeviceKind,
			RequireScreen: terms.RequireScreen,
			TTLSec:        int(terms.TTL / time.Second),
		},
		OfferPriv: hPriv,
		CreatedAt: now,
		Window:    window,
	}
	if _, err := BuildClaimURL(s.Offer); err != nil {
		return nil, err
	}
	return s, nil
}

// ClaimURL renders the one printed bearer link.
func (s *OfferSecret) ClaimURL() (string, error) { return BuildClaimURL(s.Offer) }

// Remaining is the claim window left on both the wall clock (x) and the
// monotonic clock (Window since CreatedAt).
func (s *OfferSecret) Remaining(now time.Time) time.Duration {
	if s == nil {
		return 0
	}
	rem := time.Unix(s.Offer.ExpiresAtUnix, 0).Sub(now.Round(0))
	if mono := s.Window - now.Sub(s.CreatedAt); mono < rem {
		rem = mono
	}
	if rem < 0 {
		return 0
	}
	return rem
}

// ClaimRequest is the claimer's first authenticated message inside the
// device-slot-claim/3 TLS session. It embeds a Request (type claim_request)
// carrying a fresh C and Xc and the echoed frozen terms, plus the exact
// device kind, the offer key h, and C's signature over ClaimRequestHash.
type ClaimRequest struct {
	Request
	DeviceKind string `json:"device_kind"`
	OfferPub   []byte `json:"offer_pub"`
	Sig        []byte `json:"sig"`
}

// ClaimRequestHash is the purpose-bound commitment C signs and the Grant
// digest binds: a versioned claim context over h, P, and the exact device
// kind, then the canonical Request hash.
func ClaimRequestHash(cr ClaimRequest) ([]byte, error) {
	reqHash, err := canonicalRequestHash(cr.Request, msgTypeClaimRequest)
	if err != nil {
		return nil, err
	}
	if len(cr.OfferPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "claim request offer key must be 32 bytes")
	}
	var b []byte
	b = append(b, "device-slot-claim-request-v1\x00"...)
	b = appendLenBytes(b, cr.OfferPub)
	b = appendLenBytes(b, cr.RecipientPub)
	b = appendLenStr(b, cr.DeviceKind)
	b = appendLenBytes(b, reqHash)
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// NewClaimRequest builds the signed ClaimRequest for offer o with a fresh
// Caller identity C and data key Xc, and returns the memory-only
// CallerSecret the shared post-Grant Caller body runs on.
func NewClaimRequest(o ClaimOffer, transport TransportMode, stun bool, now time.Time) (ClaimRequest, *CallerSecret, error) {
	if err := o.validate(); err != nil {
		return ClaimRequest{}, nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	exp := time.Unix(o.ExpiresAtUnix, 0).UTC()
	if !exp.After(now) {
		return ClaimRequest{}, nil, envelope.New(envelope.CodeDeviceCodeExpired, "claim link expired")
	}
	if transport == "" {
		transport = TransportAuto
	}
	pPub, _, err := o.RecipientKey()
	if err != nil {
		return ClaimRequest{}, nil, err
	}
	cPub, cPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return ClaimRequest{}, nil, err
	}
	xc, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return ClaimRequest{}, nil, err
	}
	cr := ClaimRequest{
		Request: Request{
			Type:               msgTypeClaimRequest,
			Version:            ProtocolVersion,
			RID:                o.RID,
			BrokerID:           o.BrokerURL,
			CallerPub:          cPub,
			RecipientPub:       pPub,
			CallerDataPub:      xc.PublicKey().Bytes(),
			RightsVersion:      RightsVersion,
			Rights:             o.Rights,
			Platform:           PlatformFilter(o.Platform),
			Kind:               o.kindFilter(),
			RequireScreen:      o.RequireScreen,
			TTLSec:             o.TTLSec,
			Transport:          transport,
			STUN:               stun,
			OfferExpiresAtUnix: o.ExpiresAtUnix,
		},
		DeviceKind: o.DeviceKind,
		OfferPub:   append([]byte(nil), o.OfferPub...),
	}
	h, err := ClaimRequestHash(cr)
	if err != nil {
		return ClaimRequest{}, nil, err
	}
	cr.Sig = ed25519.Sign(cPriv, h)
	sec := &CallerSecret{
		RID:            o.RID,
		BrokerURL:      o.BrokerURL,
		CallerPub:      cPub,
		CallerPriv:     cPriv,
		InviteSeed:     append([]byte(nil), o.ClaimSeed...),
		RecipientPub:   pPub,
		CallerDataPriv: xc,
		ExpiresAt:      exp,
		OfferTTL:       exp.Sub(now.Round(0)),
		CreatedAt:      now,
	}
	return cr, sec, nil
}

// Verify checks cr's structure and C's signature over ClaimRequestHash.
func (cr ClaimRequest) Verify() ([]byte, error) {
	h, err := ClaimRequestHash(cr)
	if err != nil {
		return nil, err
	}
	if len(cr.Sig) != ed25519.SignatureSize || !ed25519.Verify(ed25519.PublicKey(cr.CallerPub), h, cr.Sig) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "claim request signature verification failed")
	}
	return h, nil
}

// MatchesOffer checks every binding of cr against the Provider's frozen
// offer: rid, broker, h, P, expiry, rights, platform, exact kind, screen,
// and lease ttl. Transport and STUN are negotiated, not frozen.
func (cr ClaimRequest) MatchesOffer(o ClaimOffer) error {
	if _, err := cr.Verify(); err != nil {
		return err
	}
	pPub, _, err := o.RecipientKey()
	if err != nil {
		return err
	}
	mismatch := func(what string) error {
		return envelope.New(envelope.CodeApprovalBindingFailed, "claim request %s does not match the offer", what)
	}
	switch {
	case cr.RID != o.RID:
		return mismatch("rid")
	case cr.BrokerID != o.BrokerURL:
		return mismatch("broker")
	case subtle.ConstantTimeCompare(cr.OfferPub, o.OfferPub) != 1:
		return mismatch("offer key")
	case subtle.ConstantTimeCompare(cr.RecipientPub, pPub) != 1:
		return mismatch("claim key")
	case cr.OfferExpiresAtUnix != o.ExpiresAtUnix:
		return mismatch("expiry")
	case cr.Rights != o.Rights:
		return mismatch("rights")
	case string(cr.Platform) != o.Platform || cr.Kind != o.kindFilter() || cr.DeviceKind != o.DeviceKind:
		return mismatch("device")
	case cr.RequireScreen != o.RequireScreen:
		return mismatch("screen")
	case cr.TTLSec != o.TTLSec:
		return mismatch("lease ttl")
	}
	return nil
}

// BuildSignedClaimGrant signs the Grant for a claim whose frozen terms the
// Provider already matched: rights, device, and ttl must equal the offer.
func BuildSignedClaimGrant(cr ClaimRequest, spec GrantSpec) (*Grant, ed25519.PrivateKey, *ecdh.PrivateKey, error) {
	h, err := cr.Verify()
	if err != nil {
		return nil, nil, nil, err
	}
	if spec.Rights != cr.Rights || spec.DeviceKind != cr.DeviceKind || spec.Platform != string(cr.Platform) ||
		spec.TTL != time.Duration(cr.TTLSec)*time.Second {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "claim grant must carry exactly the frozen offer terms")
	}
	if spec.Executor == "" {
		spec.Executor = "lend"
	}
	return buildSignedGrant(cr.Request, h, spec)
}

// VerifyClaimGrant validates grant against the claimer's own ClaimRequest:
// the shared Grant checks bound by ClaimRequestHash, then the exact frozen
// rights and device kind, and Ticket.CallerIDPub == C, CallerPubKey == Xc.
func VerifyClaimGrant(grant *Grant, cr ClaimRequest, now time.Time) error {
	h, err := cr.Verify()
	if err != nil {
		return err
	}
	if err := verifyGrant(grant, cr.Request, h, now); err != nil {
		return err
	}
	tk := grant.Ticket
	if Rights(tk.Rights) != cr.Rights || tk.DeviceKind != cr.DeviceKind || tk.Platform != string(cr.Platform) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "claim grant does not carry the frozen offer terms")
	}
	if tk.ExpiresAtUnix-tk.IssuedAtUnix != int64(cr.TTLSec) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "claim grant lease ttl differs from the offer")
	}
	return nil
}

// --- broker legs ---

func claimDialError(role string, resp *http.Response, err error, now time.Time) error {
	if resp != nil && resp.StatusCode == http.StatusBadRequest && role == relayproto.RoleOffer {
		return envelope.New(envelope.CodeCapabilityUnsupported,
			"broker refused the claim offer wait (status 400); it predates pre-authorized claims, so upgrade the broker")
	}
	if resp != nil && resp.StatusCode == http.StatusNotFound && role == relayproto.RoleClaim {
		return envelope.New(envelope.CodeNotFound, "no device offer is waiting for this claim link; it was already claimed, stopped, or expired").
			WithHint("ask the Provider to check `device-slot lend status` and run `device-slot lend offer` again").
			WithNextAction("device-slot borrow claim --help")
	}
	return mapLendDialError(role, resp, err, now)
}

// DialClaimOffer opens the Provider's role=offer wait for sec and returns it
// only after the broker's ready frame proves the wait is registered, so a
// published claim link always finds its waiter. It never sends the seed.
func DialClaimOffer(ctx context.Context, sec *OfferSecret, now time.Time, httpClient *http.Client) (*websocket.Conn, error) {
	return dialClaimOffer(ctx, sec, now, httpClient, nil)
}

func dialClaimOffer(ctx context.Context, sec *OfferSecret, now time.Time, httpClient *http.Client, header http.Header) (*websocket.Conn, error) {
	if sec == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil claim offer secret")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if sec.Remaining(now) <= 0 {
		return nil, envelope.New(envelope.CodeDeviceCodeExpired, "claim offer expired")
	}
	wsBase, err := relayproto.NormalizeWSURL(sec.Offer.BrokerURL)
	if err != nil {
		return nil, err
	}
	endpoint := wsBase + "/v1/lend?id=" + sec.Offer.RID + "&role=" + relayproto.RoleOffer + "&exp=" + strconv.FormatInt(sec.Offer.ExpiresAtUnix, 10)
	ws, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:      NoRedirectHTTPClient(httpClient),
		HTTPHeader:      header,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, claimDialError(relayproto.RoleOffer, resp, err, now)
	}
	ws.SetReadLimit(maxBootstrapWSBytes)
	rctx, cancel := context.WithTimeout(ctx, claimReadyTimeout)
	typ, raw, rerr := ws.Read(rctx)
	cancel()
	if rerr != nil || typ != websocket.MessageText || string(raw) != relayproto.LendReadyFrame {
		_ = ws.CloseNow()
		if rerr != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, envelope.New(envelope.CodeCapabilityUnsupported,
			"broker did not acknowledge the claim offer wait; it predates pre-authorized claims, so upgrade the broker")
	}
	return ws, nil
}

// claimEndpoint checks the link, and its broker against configuredBrokers, and
// returns where to ask for its offer.
func claimEndpoint(o ClaimOffer, configuredBrokers []string, now time.Time) (string, error) {
	if err := o.validate(); err != nil {
		return "", err
	}
	matched, err := MatchConfiguredBroker(o.BrokerURL, configuredBrokers)
	if err != nil {
		return "", err
	}
	if now.Unix() >= o.ExpiresAtUnix {
		return "", envelope.New(envelope.CodeDeviceCodeExpired, "claim link expired")
	}
	wsBase, err := relayproto.NormalizeWSURL(matched)
	if err != nil {
		return "", err
	}
	return wsBase + "/v1/lend?id=" + o.RID + "&role=" + relayproto.RoleClaim, nil
}

// DialClaim checks the link's broker against configuredBrokers BEFORE any
// DNS lookup or dial, then joins the offer as role=claim, with one request.
func DialClaim(ctx context.Context, o ClaimOffer, configuredBrokers []string, now time.Time, httpClient *http.Client) (*websocket.Conn, error) {
	if now.IsZero() {
		now = time.Now()
	}
	endpoint, err := claimEndpoint(o, configuredBrokers, now)
	if err != nil {
		return nil, err
	}
	ws, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:      NoRedirectHTTPClient(httpClient),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, claimDialError(relayproto.RoleClaim, resp, err, now)
	}
	ws.SetReadLimit(maxBootstrapWSBytes)
	return ws, nil
}

// --- bootstrap ---

// ClaimBootstrapError carries whether an offer-side failure happened before
// the offer was sealed: Fresh covers an unauthenticated attempt (wrong pin,
// ALPN, or seed, a dropped peer), a mismatched request, and a request picker
// denies before the seal (no transport intersection); the worker then
// re-enters its wait within the original window. The first authenticated
// ClaimRequest matching the offer seals it (spec §3), whatever follows.
type ClaimBootstrapError struct {
	Err   error
	Fresh bool // true: no matching ClaimRequest arrived; the offer stays claimable
}

func (e *ClaimBootstrapError) Error() string { return e.Err.Error() }
func (e *ClaimBootstrapError) Unwrap() error { return e.Err }

// claimFlight carries the first packets of the lease's first connection, which
// the claim's channel brings a room socket's opening earlier than the room. The
// Caller sends one behind a ClaimRequest for the relay alone, and the Host its
// answer before the Grant if it has one. They are as opaque here as they are to
// the broker: the connection proves itself.
type claimFlight struct {
	Type    string   `json:"type"`
	Version int      `json:"version"`
	RID     string   `json:"rid"`
	Packets [][]byte `json:"packets"`
}

// maxFlight is more packets than either side's first flight has.
const maxFlight = 16

func decodeClaimFlight(raw []byte, rid string) (claimFlight, error) {
	var f claimFlight
	if err := decodeStrictJSON(raw, &f); err != nil {
		return f, err
	}
	if f.Type != msgTypeClaimFlight || f.Version != ProtocolVersion || f.RID != rid || len(f.Packets) > maxFlight {
		return f, envelope.New(envelope.CodeApprovalBindingFailed, "invalid claim flight")
	}
	return f, nil
}

func writeClaimFlight(w io.Writer, rid string, pkts [][]byte) error {
	return writeBootstrapFrame(w, claimFlight{msgTypeClaimFlight, ProtocolVersion, rid, pkts[:min(len(pkts), maxFlight)]})
}

// beginOnRelay opens the transport of a lease that is claimed for the relay
// alone, on the claim's own TLS session, and lets it connect. It serves nothing
// before Negotiate has given it the Grant's terms and both sides have confirmed
// them.
func beginOnRelay(conn *tls.Conn, open LeaseOpener, cfg LeaseConfig) (Lease, error) {
	secret, err := leaseSecret(conn)
	if err != nil {
		return nil, err
	}
	cfg.Transport, cfg.Secret = TransportRelay, secret
	l, err := open(cfg)
	if err != nil {
		return nil, err
	}
	l.Begin()
	return l, nil
}

// RunOfferBootstrap runs the offerer (TLS 1.3 server, key Hb) side of
// device-slot-claim/3 over a paired conn:
//  1. the handshake pins P = pub(i) and ALPN; failure never consumes;
//  2. the first ClaimRequest must verify and match the frozen offer; a
//     mismatch gets an authenticated code-only Deny and never consumes;
//  3. picker validates the matched request (transport intersection): a
//     closed-enum Deny there is authenticated and never consumes, so the
//     human can retry with a compatible --transport (spec §4.3); otherwise
//     picker seals the offer and grants;
//  4. Grant, then a timely digest-matching Accept, as for Direction 2. Any
//     failure after the seal consumes the offer.
//
// The transport of a claim for the relay alone begins to connect between 2 and
// 3, with opts.OpenRelay, and the two sides swap its first flights there.
//
// A *ClaimBootstrapError with Fresh=true reports an outcome that left the
// offer claimable.
func RunOfferBootstrap(
	ctx context.Context,
	conn net.Conn,
	sec *OfferSecret,
	opts ProviderBootstrapOptions,
	picker func(ctx context.Context, cr ClaimRequest) (ProviderDecision, error),
) (*BootstrapResult, error) {
	if conn == nil || sec == nil || picker == nil {
		return nil, envelope.New(envelope.CodeInternal, "offer bootstrap requires a conn, a secret, and a picker")
	}
	fresh := func(err error) error { return &ClaimBootstrapError{Err: err, Fresh: true} }
	o := sec.Offer
	pPub, _, err := o.RecipientKey()
	if err != nil {
		return nil, err
	}
	tlsCfg, err := pinnedServerTLSConfig([]string{ClaimALPN}, sec.OfferPriv, pPub, opts.now())
	if err != nil {
		return nil, err
	}
	var openRelay LeaseOpener
	keepOpen := false
	dropRelay := func() {}
	defer func() {
		if !keepOpen { // or the lease may still ask the broker again
			dropRelay()
		}
	}()
	// The broker pairs silently: the handshake budget starts at the
	// claimer's first byte, not while the offer waits for one.
	conn, err = awaitClaimer(ctx, conn)
	if err != nil {
		return nil, fresh(wrapBootstrapErr("await claimer", err))
	}
	if opts.OpenRelay != nil {
		// Only the ClaimRequest, a round trip from now, says whether the lease
		// begins over the relay. To connect takes as long.
		openRelay, dropRelay = opts.OpenRelay(o.BrokerURL)
	}
	tlsConn := tls.Server(conn, tlsCfg)
	defer func() {
		if !keepOpen {
			closeTLSConn(tlsConn)
		}
	}()
	hsCtx, hsCancel := context.WithTimeout(ctx, opts.handshakeTimeout())
	err = tlsConn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		return nil, fresh(wrapBootstrapErr("claim offer TLS handshake failed", err))
	}
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = tlsConn.SetDeadline(time.Now())
	})
	stopCtxWatch := func() {
		if !stopCancel() {
			<-cancelDone
		}
	}
	defer func() {
		if !keepOpen {
			stopCtxWatch()
		}
	}()

	_ = tlsConn.SetReadDeadline(clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout())))
	raw, err := readBootstrapRaw(tlsConn)
	if err != nil {
		return nil, fresh(wrapBootstrapErr("read authenticated claim request", err))
	}
	_ = tlsConn.SetReadDeadline(time.Time{})
	var cr ClaimRequest
	if err := decodeStrictJSON(raw, &cr); err != nil {
		writeClaimDeny(ctx, tlsConn, o.RID, opts)
		return nil, fresh(err)
	}
	if err := cr.MatchesOffer(o); err != nil {
		writeClaimDeny(ctx, tlsConn, o.RID, opts)
		return nil, fresh(err)
	}
	if sec.Remaining(opts.now()) <= 0 {
		return nil, fresh(envelope.New(envelope.CodeDeviceCodeExpired, "claim offer expired"))
	}

	var begun Lease
	if cr.Transport != TransportRelay {
		dropRelay()
	} else if openRelay != nil {
		if begun, err = beginOnRelay(tlsConn, openRelay, LeaseConfig{
			Key: sec.OfferPriv, PeerKey: cr.CallerPub, Broker: o.BrokerURL, HTTPClient: opts.HTTPClient, Now: opts.Now,
		}); err != nil {
			return nil, fresh(err)
		}
		defer func() {
			if !keepOpen {
				_ = begun.Close()
			}
		}()
	}
	if cr.Transport == TransportRelay {
		if err := swapFlight(ctx, tlsConn, o.RID, begun, opts); err != nil {
			return nil, fresh(err)
		}
	}

	decision, err := picker(ctx, cr)
	if err != nil {
		return nil, err
	}
	// A Deny from picker is a validation failure before the seal.
	preSealDeny := decision.Deny && decision.Grant == nil
	res, err := runProviderDecision(ctx, tlsConn, o.RID, opts, decision,
		func() error { return ValidateProviderClock(o.ExpiresAtUnix, opts.now()) },
		func(g *Grant) error { return VerifyClaimGrant(g, cr, opts.now()) },
		time.Unix(o.ExpiresAtUnix, 0).UTC().Add(ProviderClockSkew),
		stopCtxWatch,
	)
	if err != nil {
		if preSealDeny {
			return nil, fresh(err)
		}
		return nil, err
	}
	keepOpen = true
	res.begun = begun
	return res, nil
}

// swapFlight reads the Caller's first flight and answers with the Host's, if a
// transport has begun.
func swapFlight(ctx context.Context, conn *tls.Conn, rid string, begun Lease, opts ProviderBootstrapOptions) error {
	deadline := clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout()))
	_ = conn.SetReadDeadline(deadline)
	raw, err := readBootstrapRaw(conn)
	if err != nil {
		return wrapBootstrapErr("read claim flight", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	f, err := decodeClaimFlight(raw, rid)
	if err != nil || begun == nil || len(f.Packets) == 0 {
		return err
	}
	begun.TakeFlight(f.Packets)
	if pkts := begun.FirstFlight(); len(pkts) > 0 {
		_ = conn.SetWriteDeadline(deadline)
		if err := writeClaimFlight(conn, rid, pkts); err != nil {
			return wrapBootstrapErr("write claim flight", err)
		}
	}
	return nil
}

// awaitClaimer blocks until the paired claimer's first byte arrives or ctx
// ends, and returns conn with that byte still unread.
func awaitClaimer(ctx context.Context, conn net.Conn) (net.Conn, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stop()
	var b [1]byte
	n, err := conn.Read(b[:])
	if n == 1 {
		return &prefixConn{Conn: conn, prefix: []byte{b[0]}}, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		err = io.ErrUnexpectedEOF
	}
	return nil, err
}

// prefixConn replays already-read bytes before reading from Conn.
type prefixConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(p, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}

// writeClaimDeny answers an authenticated but unacceptable ClaimRequest
// with a code-only Deny, then briefly drains so the Deny is delivered.
func writeClaimDeny(ctx context.Context, tlsConn *tls.Conn, rid string, opts ProviderBootstrapOptions) {
	_ = tlsConn.SetWriteDeadline(clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout())))
	if writeBootstrapFrame(tlsConn, Deny{Type: msgTypeDeny, Version: ProtocolVersion, RID: rid, Code: envelope.CodeLeaseNotApproved}) == nil {
		_ = tlsConn.SetReadDeadline(clampDeadline(ctx, time.Now().Add(defaultDrainTimeout)))
		var drain [1]byte
		_, _ = tlsConn.Read(drain[:])
	}
}

// ClaimBootstrapOptions configures RunClaimBootstrap.
type ClaimBootstrapOptions struct {
	Now              func() time.Time
	HandshakeTimeout time.Duration
	DecisionTimeout  time.Duration // Grant/Deny wait after the request (default 20 s)
	// OpenLease, when set, lets the transport of a lease that is claimed for
	// the relay alone begin beside the Grant. Key is C's.
	OpenLease  LeaseOpener
	Key        ed25519.PrivateKey
	HTTPClient *http.Client

	// met runs once the offerer has answered, before the ClaimRequest is sent.
	// false: the connection was given up in that moment.
	met func() bool
}

// RunClaimBootstrap runs the claimer (TLS 1.3 client, key Psk) side of
// device-slot-claim/3: pinned handshake to h, ClaimRequest, then a verified
// Grant answered by Accept. It keeps the TLS session open as the
// post-Accept signaling channel.
func RunClaimBootstrap(ctx context.Context, conn net.Conn, o ClaimOffer, cr ClaimRequest, opts ClaimBootstrapOptions) (*BootstrapResult, error) {
	if conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil claim bootstrap connection")
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	hsTimeout := opts.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = defaultHandshakeTimeout
	}
	decTimeout := opts.DecisionTimeout
	if decTimeout <= 0 {
		decTimeout = defaultClaimDecisionTimeout
	}
	_, pPriv, err := o.RecipientKey()
	if err != nil {
		return nil, err
	}
	tlsCfg, err := pinnedClientTLSConfig([]string{ClaimALPN}, pPriv, o.OfferPub, now())
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(conn, tlsCfg)
	keepOpen := false
	defer func() {
		if !keepOpen {
			closeTLSConn(tlsConn)
		}
	}()
	hsCtx, hsCancel := context.WithTimeout(ctx, hsTimeout)
	err = tlsConn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		err = wrapBootstrapErr("claim TLS handshake failed", err)
		if envelope.As(err).Code == envelope.CodeBrokerUnreachable {
			err = &ClaimBootstrapError{Err: err, Fresh: true}
		}
		return nil, err
	}
	if opts.met != nil && !opts.met() {
		return nil, context.Cause(ctx)
	}
	stopWatch := context.AfterFunc(ctx, func() { _ = tlsConn.SetDeadline(time.Now()) })
	defer stopWatch()

	var begun Lease
	if opts.OpenLease != nil && cr.Transport == TransportRelay {
		if begun, err = beginOnRelay(tlsConn, opts.OpenLease, LeaseConfig{
			Caller: true, Key: opts.Key, PeerKey: o.OfferPub, Broker: o.BrokerURL, HTTPClient: opts.HTTPClient, Now: opts.Now,
		}); err != nil {
			return nil, err
		}
		defer func() {
			if !keepOpen {
				_ = begun.Close()
			}
		}()
	}
	_ = tlsConn.SetWriteDeadline(clampDeadline(ctx, time.Now().Add(hsTimeout)))
	if err := writeBootstrapFrame(tlsConn, cr); err != nil {
		return nil, wrapBootstrapErr("write claim request", err)
	}
	if cr.Transport == TransportRelay {
		var pkts [][]byte
		if begun != nil {
			pkts = begun.FirstFlight()
		}
		if err := writeClaimFlight(tlsConn, o.RID, pkts); err != nil {
			return nil, wrapBootstrapErr("write claim flight", err)
		}
	}
	_ = tlsConn.SetReadDeadline(clampDeadline(ctx, time.Now().Add(decTimeout)))
	next := func() (raw []byte, msgType string, err error) {
		if raw, err = readBootstrapRaw(tlsConn); err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return nil, "", cerr
			}
			return nil, "", wrapBootstrapErr("claim ended without grant or deny", err)
		}
		msgType, err = peekBootstrapMessageType(raw)
		return raw, msgType, err
	}
	raw, msgType, err := next()
	if err == nil && msgType == msgTypeClaimFlight && begun != nil { // once
		f, ferr := decodeClaimFlight(raw, o.RID)
		if ferr != nil {
			return nil, ferr
		}
		begun.TakeFlight(f.Packets)
		raw, msgType, err = next()
	}
	if err != nil {
		return nil, err
	}
	switch msgType {
	case msgTypeDeny:
		var deny Deny
		if err := decodeStrictJSON(raw, &deny); err != nil {
			return nil, err
		}
		if deny.Version != ProtocolVersion || deny.RID != o.RID {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "claim deny rid/version mismatch")
		}
		_, _, localErr, ok := validateWireDeny(deny.Code, deny.Reason)
		if !ok {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid claim deny code or reason")
		}
		return nil, localErr
	case msgTypeGrant:
		var g Grant
		if err := decodeStrictJSON(raw, &g); err != nil {
			return nil, err
		}
		if err := VerifyClaimGrant(&g, cr, now()); err != nil {
			return nil, err
		}
		if !o.OfferPub.Equal(ed25519.PublicKey(g.HostPubKey)) {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "claim grant names another host key than the offer")
		}
		secret, err := leaseSecret(tlsConn)
		if err != nil {
			return nil, err
		}
		_ = tlsConn.SetWriteDeadline(clampDeadline(ctx, time.Now().Add(hsTimeout)))
		if err := writeBootstrapFrame(tlsConn, Accept{Type: msgTypeAccept, Version: ProtocolVersion, RID: o.RID, GrantDigest: append([]byte(nil), g.Ticket.GrantDigest...)}); err != nil {
			return nil, wrapBootstrapErr("write claim Accept", err)
		}
		if !stopWatch() {
			return nil, ctx.Err()
		}
		_ = tlsConn.SetDeadline(time.Time{})
		keepOpen = true
		return &BootstrapResult{
			Grant:     &g,
			Token:     newGrantedPath("caller", &g),
			Signaling: newSignalingConn(o.RID, tlsConn, nil),
			Secret:    secret,
			begun:     begun,
		}, nil
	default:
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected claim decision type")
	}
}
