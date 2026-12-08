package lend

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// InvitationVersion is the only v2 lend invitation grammar version.
	InvitationVersion = 2
	// DirectURLPrefix is the canonical native scheme prefix for v2 lends.
	DirectURLPrefix = "device-slot://lend?"
	// OpenWebPath is the static bridge route serving the v1/v2 fragment opener.
	OpenWebPath = "/open"
	// MaxInvitationURLBytes caps both direct and web v2 invitation links.
	MaxInvitationURLBytes = 512
	// MaxOfferTTL bounds a lend invitation lifetime on both wall and monotonic clocks.
	MaxOfferTTL = 10 * time.Minute
	// ProviderClockSkew is the maximum wall-clock skew the Provider tolerates on x.
	ProviderClockSkew = 2 * time.Minute
	// RIDBytes is the entropy of a 128-bit route id (32 lowercase hex chars).
	RIDBytes = 16
	// InviteSeedBytes is the length of the 32-byte recipient Ed25519 seed I.
	InviteSeedBytes = ed25519.SeedSize
)

var (
	v2ValueRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	v2RIDRe   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	v2ExpRe   = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// CallerSecret holds the Caller's memory-only cryptographic material for one
// v2 lend invitation. None of its secret fields are ever logged, persisted, or
// sent to the broker.
type CallerSecret struct {
	RID            string
	BrokerURL      string
	CallerPub      ed25519.PublicKey
	CallerPriv     ed25519.PrivateKey
	InviteSeed     []byte
	RecipientPub   ed25519.PublicKey
	CallerDataPriv *ecdh.PrivateKey
	ExpiresAt      time.Time
	OfferTTL       time.Duration
	CreatedAt      time.Time
}

// String returns a redacted summary without exposing any secret material.
// Value receiver covers both CallerSecret values and *CallerSecret pointers.
func (s CallerSecret) String() string {
	return fmt.Sprintf("CallerSecret{rid=%s broker=%s fp=%s exp=%d}", s.RID, s.BrokerURL, s.CallerFingerprint(), s.ExpiresAt.Unix())
}

// GoString prevents %#v formatting from leaking secret fields on values or pointers.
func (s CallerSecret) GoString() string { return s.String() }

// MarshalJSON refuses serialization on both values and pointers so caller
// secrets can never be written to disk or structured JSON logs.
func (s CallerSecret) MarshalJSON() ([]byte, error) {
	return nil, envelope.New(envelope.CodeInternal, "caller lend secret must stay in memory and cannot be marshaled")
}

// NewCallerSecret mints fresh random rid, Caller Ed25519 keypair (Csk/C),
// 32-byte recipient seed I (P = pub(I)), and X25519 data keypair Xc bounded by
// ttl (at most MaxOfferTTL) against both wall and monotonic clocks.
func NewCallerSecret(brokerURL string, ttl time.Duration, now time.Time) (*CallerSecret, error) {
	canonBroker, err := NormalizeBrokerURL(brokerURL)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 || ttl > MaxOfferTTL {
		return nil, envelope.New(envelope.CodeInvalidInput, "lend offer ttl must be between 1s and %s", MaxOfferTTL)
	}
	if now.IsZero() {
		now = time.Now()
	}

	var ridBuf [RIDBytes]byte
	if _, err := io.ReadFull(rand.Reader, ridBuf[:]); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate lend rid: %v", err)
	}
	cPub, cPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return nil, err
	}
	seed := make([]byte, InviteSeedBytes)
	if _, err := io.ReadFull(rand.Reader, seed); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate invitation seed: %v", err)
	}
	pPriv := ed25519.NewKeyFromSeed(seed)
	pPub := append(ed25519.PublicKey(nil), pPriv.Public().(ed25519.PublicKey)...)

	xcPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return nil, err
	}

	// Preserve monotonic clock on CreatedAt when now came from time.Now().
	expUnix := now.Add(ttl).Unix()
	if expUnix <= now.Unix() {
		return nil, envelope.New(envelope.CodeInvalidInput, "lend offer deadline must be at least 1 second in the future")
	}

	s := &CallerSecret{
		RID:            hex.EncodeToString(ridBuf[:]),
		BrokerURL:      canonBroker,
		CallerPub:      cPub,
		CallerPriv:     cPriv,
		InviteSeed:     seed,
		RecipientPub:   pPub,
		CallerDataPriv: xcPriv,
		ExpiresAt:      time.Unix(expUnix, 0).UTC(),
		OfferTTL:       ttl,
		CreatedAt:      now,
	}
	if _, err := s.DirectURL(); err != nil {
		return nil, err
	}
	return s, nil
}

// Invitation returns the link-carryable view of s.
func (s *CallerSecret) Invitation() Invitation {
	return Invitation{
		Version:       InvitationVersion,
		BrokerURL:     s.BrokerURL,
		RID:           s.RID,
		CallerPub:     append(ed25519.PublicKey(nil), s.CallerPub...),
		InviteSeed:    append([]byte(nil), s.InviteSeed...),
		ExpiresAtUnix: s.ExpiresAt.Unix(),
	}
}

// CallerFingerprint returns the 16-hex-char SHA-256 fingerprint of C, matching
// tunnel.KeyFingerprint.
func (s CallerSecret) CallerFingerprint() string {
	return tunnel.KeyFingerprint(s.CallerPub)
}

// DirectURL builds the canonical device-slot://lend?... link for s.
func (s *CallerSecret) DirectURL() (string, error) {
	return BuildDirectURL(s.Invitation())
}

// WebURL builds the clickable <openOrigin>/open#... web link for s. When
// openOrigin is empty, the broker's own normalized origin+prefix is used.
func (s *CallerSecret) WebURL(openOrigin string) (string, error) {
	return BuildWebURL(openOrigin, s.Invitation())
}

// IsExpired reports whether the invitation has expired on either the wall clock
// or the monotonic clock.
func (s *CallerSecret) IsExpired(now time.Time) bool {
	if s == nil {
		return true
	}
	return s.IsExpiredAt(now, now.Sub(s.CreatedAt))
}

// IsExpiredAt checks wall-clock expiry against wallNow and monotonic expiry
// against monoElapsed. Either condition expiring ends the offer.
func (s *CallerSecret) IsExpiredAt(wallNow time.Time, monoElapsed time.Duration) bool {
	if s == nil {
		return true
	}
	if wallNow.Unix() >= s.ExpiresAt.Unix() {
		return true
	}
	if s.OfferTTL > 0 && monoElapsed >= s.OfferTTL {
		return true
	}
	return false
}

// Remaining returns the remaining offer lifetime bounded by both the wall clock
// (ExpiresAt) and the monotonic clock (OfferTTL elapsed since CreatedAt).
func (s *CallerSecret) Remaining(now time.Time) time.Duration {
	if s == nil || s.IsExpired(now) {
		return 0
	}
	// Strip any monotonic component from now before comparing against wall-clock ExpiresAt.
	rem := s.ExpiresAt.Sub(now.Round(0))
	if rem <= 0 {
		return 0
	}
	if s.OfferTTL > 0 {
		monoRem := s.OfferTTL - now.Sub(s.CreatedAt)
		if monoRem < rem {
			rem = monoRem
		}
	}
	if rem <= 0 {
		return 0
	}
	return rem
}

// Invitation is the parsed contents of a v2 lend link (direct or web).
// InviteSeed (I) is sensitive recipient key material and must never appear in
// HTTP requests, broker APIs, logs, or files.
type Invitation struct {
	Version       int
	BrokerURL     string
	RID           string
	CallerPub     ed25519.PublicKey
	InviteSeed    []byte
	ExpiresAtUnix int64
}

// String redacts InviteSeed so accidental logging never leaks I.
func (inv Invitation) String() string {
	return fmt.Sprintf("Invitation{v=%d rid=%s broker=%s fp=%s exp=%d}", inv.Version, inv.RID, inv.BrokerURL, inv.CallerFingerprint(), inv.ExpiresAtUnix)
}

// GoString prevents %#v formatting from leaking InviteSeed.
func (inv Invitation) GoString() string { return inv.String() }

// MarshalJSON refuses serialization so InviteSeed cannot leak to disk or logs.
func (inv Invitation) MarshalJSON() ([]byte, error) {
	return nil, envelope.New(envelope.CodeInternal, "lend invitation must stay in memory and cannot be marshaled")
}

// CallerFingerprint returns the 16-hex-char SHA-256 prefix of C.
func (inv Invitation) CallerFingerprint() string {
	return tunnel.KeyFingerprint(inv.CallerPub)
}

// RecipientKey derives the recipient Ed25519 keypair (P, Psk) from InviteSeed I.
func (inv Invitation) RecipientKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	if len(inv.InviteSeed) != InviteSeedBytes {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "invitation recipient seed must be %d bytes", InviteSeedBytes)
	}
	priv := ed25519.NewKeyFromSeed(inv.InviteSeed)
	pub := append(ed25519.PublicKey(nil), priv.Public().(ed25519.PublicKey)...)
	return pub, priv, nil
}

// ValidateProviderClock checks x against the Provider's wall clock on both
// bounds: not past now by more than ProviderClockSkew (2 min), and not further
// ahead than MaxOfferTTL + ProviderClockSkew (12 min).
func ValidateProviderClock(expiresAtUnix int64, now time.Time) error {
	if expiresAtUnix <= 0 {
		return envelope.New(envelope.CodeInvalidInput, "invitation deadline must be positive")
	}
	nowUnix := now.Unix()
	maxSkewSec := int64(ProviderClockSkew / time.Second)
	maxFutureSec := int64((MaxOfferTTL + ProviderClockSkew) / time.Second)
	if nowUnix-expiresAtUnix > maxSkewSec {
		return envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired past allowed clock skew")
	}
	if expiresAtUnix-nowUnix > maxFutureSec {
		return envelope.New(envelope.CodeInvalidInput, "lend invitation deadline exceeds allowed 10-minute window")
	}
	return nil
}

func encodeInvitationParams(inv Invitation) (string, error) {
	if inv.Version != 0 && inv.Version != InvitationVersion {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation version must be %d", InvitationVersion)
	}
	canonBroker, err := NormalizeBrokerURL(inv.BrokerURL)
	if err != nil {
		return "", err
	}
	if !v2RIDRe.MatchString(inv.RID) {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation rid must be 32 lowercase hex characters")
	}
	if len(inv.CallerPub) != ed25519.PublicKeySize {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation caller key must be 32 bytes")
	}
	if len(inv.InviteSeed) != InviteSeedBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation seed must be 32 bytes")
	}
	if inv.ExpiresAtUnix <= 0 {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation deadline must be positive")
	}
	expStr := strconv.FormatInt(inv.ExpiresAtUnix, 10)
	if !v2ExpRe.MatchString(expStr) {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation deadline is out of range")
	}

	var b strings.Builder
	b.WriteString("v=2&b=")
	b.WriteString(base64.RawURLEncoding.EncodeToString([]byte(canonBroker)))
	b.WriteString("&r=")
	b.WriteString(inv.RID)
	b.WriteString("&c=")
	b.WriteString(base64.RawURLEncoding.EncodeToString(inv.CallerPub))
	b.WriteString("&i=")
	b.WriteString(base64.RawURLEncoding.EncodeToString(inv.InviteSeed))
	b.WriteString("&x=")
	b.WriteString(expStr)
	return b.String(), nil
}

// BuildDirectURL renders the canonical device-slot://lend?... link, enforcing
// the 512-byte bound.
func BuildDirectURL(inv Invitation) (string, error) {
	params, err := encodeInvitationParams(inv)
	if err != nil {
		return "", err
	}
	out := DirectURLPrefix + params
	if len(out) > MaxInvitationURLBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation link exceeds %d bytes", MaxInvitationURLBytes)
	}
	return out, nil
}

// BuildWebURL renders <openBase>/open#<params>. When openOrigin is empty,
// inv.BrokerURL is used as openBase. Both the web URL and the underlying direct
// URL must fit within 512 bytes.
func BuildWebURL(openOrigin string, inv Invitation) (string, error) {
	direct, err := BuildDirectURL(inv)
	if err != nil {
		return "", err
	}
	baseRaw := openOrigin
	if baseRaw == "" {
		baseRaw = inv.BrokerURL
	}
	openBase, err := NormalizeBrokerURL(baseRaw)
	if err != nil {
		return "", err
	}
	params := strings.TrimPrefix(direct, DirectURLPrefix)
	out := openBase + OpenWebPath + "#" + params
	if len(out) > MaxInvitationURLBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "lend invitation web link exceeds %d bytes", MaxInvitationURLBytes)
	}
	return out, nil
}

// ParseInvitationURL strictly parses either a direct device-slot://lend?... URL
// or a web https://<origin><prefix>/open#... URL. Errors never quote raw or I.
func ParseInvitationURL(raw string) (Invitation, error) {
	if strings.HasPrefix(raw, DirectURLPrefix) {
		return ParseDirectURL(raw)
	}
	if strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "http://") {
		return ParseWebURL(raw)
	}
	return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation must be a %s or https://.../open#... link", DirectURLPrefix)
}

// ParseDirectURL strictly parses a device-slot://lend?... link with zero I/O.
// Refuses >512 bytes, wrong scheme/authority, userinfo, port, path, fragment,
// unknown or duplicate keys, percent-encoding, non-canonical base64url, and
// non-canonical broker URLs. Errors never quote raw or I.
func ParseDirectURL(raw string) (Invitation, error) {
	bad := func(why string) (Invitation, error) {
		return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation %s", why)
	}
	if len(raw) > MaxInvitationURLBytes {
		return bad("exceeds 512 bytes")
	}
	params, ok := strings.CutPrefix(raw, DirectURLPrefix)
	if !ok {
		return bad("must start with " + DirectURLPrefix)
	}
	if strings.ContainsAny(params, "#?%") {
		return bad("contains forbidden delimiter or percent-encoding")
	}
	return parseInvitationParams(params)
}

// ParseWebURL strictly parses a clickable <origin><prefix>/open#... v2 link
// with zero I/O. Refuses >512 bytes, query strings, userinfo, unclean paths,
// non-loopback http, and any invalid fragment field. Errors never quote raw or I.
func ParseWebURL(raw string) (Invitation, error) {
	bad := func(why string) (Invitation, error) {
		return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation web link %s", why)
	}
	if len(raw) > MaxInvitationURLBytes {
		return bad("exceeds 512 bytes")
	}
	beforeHash, frag, hasHash := strings.Cut(raw, "#")
	if !hasHash || frag == "" {
		return bad("must carry invitation fields in the URL fragment")
	}
	if strings.ContainsAny(beforeHash, "?%") || strings.ContainsAny(frag, "#?%") {
		return bad("must not carry a query string or percent-encoding")
	}
	openBase, hasOpen := strings.CutSuffix(beforeHash, OpenWebPath)
	if !hasOpen {
		return bad("path must end with " + OpenWebPath)
	}
	canonOrigin, err := NormalizeBrokerURL(openBase)
	if err != nil || canonOrigin != openBase {
		return bad("origin and prefix are not in canonical form")
	}
	inv, err := parseInvitationParams(frag)
	if err != nil {
		return Invitation{}, err
	}
	// Ensure the corresponding native device-slot://lend URL also fits within 512 bytes.
	if _, err := BuildDirectURL(inv); err != nil {
		return Invitation{}, err
	}
	return inv, nil
}

// ParseFragmentParams strictly parses a browser-style v2 fragment string
// starting with '#' into an Invitation and verifies the resulting native link
// fits within 512 bytes.
func ParseFragmentParams(fragment string) (Invitation, error) {
	frag, ok := strings.CutPrefix(fragment, "#")
	if !ok || frag == "" {
		return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation fragment is empty")
	}
	if len(fragment) > MaxInvitationURLBytes {
		return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation fragment exceeds 512 bytes")
	}
	inv, err := parseInvitationParams(frag)
	if err != nil {
		return Invitation{}, err
	}
	if _, err := BuildDirectURL(inv); err != nil {
		return Invitation{}, err
	}
	return inv, nil
}

func parseInvitationParams(params string) (Invitation, error) {
	bad := func(why string) (Invitation, error) {
		return Invitation{}, envelope.New(envelope.CodeInvalidInput, "lend invitation %s", why)
	}
	if params == "" {
		return bad("has empty parameters")
	}
	seen := make(map[string]string, 6)
	for _, item := range strings.Split(params, "&") {
		key, val, ok := strings.Cut(item, "=")
		if !ok {
			return bad("has an item without '='")
		}
		switch key {
		case "v", "b", "r", "c", "i", "x":
		default:
			return bad("has an unknown key")
		}
		if _, dup := seen[key]; dup {
			return bad("repeats key " + key)
		}
		if !v2ValueRe.MatchString(val) {
			return bad("has a " + key + " value outside [A-Za-z0-9_-]")
		}
		seen[key] = val
	}
	if seen["v"] != "2" {
		return bad("must carry v=2")
	}
	if len(seen) != 6 {
		return bad("must carry all required fields v, b, r, c, i, and x")
	}

	bBytes, err := decodeStrictRawURL(seen["b"])
	if err != nil {
		return bad("has invalid base64url in b")
	}
	brokerRaw := string(bBytes)
	brokerCanon, err := NormalizeBrokerURL(brokerRaw)
	if err != nil || brokerCanon != brokerRaw {
		return bad("has a non-canonical or unsafe broker URL in b")
	}

	rid := seen["r"]
	if !v2RIDRe.MatchString(rid) {
		return bad("r must be 32 lowercase hex characters")
	}

	cBytes, err := decodeStrictRawURL(seen["c"])
	if err != nil || len(cBytes) != ed25519.PublicKeySize {
		return bad("c must be a 32-byte raw base64url Ed25519 public key")
	}

	iBytes, err := decodeStrictRawURL(seen["i"])
	if err != nil || len(iBytes) != InviteSeedBytes {
		return bad("i must be a 32-byte raw base64url seed")
	}

	xRaw := seen["x"]
	if !v2ExpRe.MatchString(xRaw) {
		return bad("x must be a positive Unix timestamp in seconds")
	}
	expUnix, err := strconv.ParseInt(xRaw, 10, 64)
	if err != nil || expUnix <= 0 {
		return bad("x is out of range")
	}

	return Invitation{
		Version:       InvitationVersion,
		BrokerURL:     brokerCanon,
		RID:           rid,
		CallerPub:     ed25519.PublicKey(cBytes),
		InviteSeed:    iBytes,
		ExpiresAtUnix: expUnix,
	}, nil
}

func decodeStrictRawURL(s string) ([]byte, error) {
	if s == "" || !v2ValueRe.MatchString(s) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid base64url")
	}
	out, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, err
	}
	if base64.RawURLEncoding.EncodeToString(out) != s {
		return nil, envelope.New(envelope.CodeInvalidInput, "non-canonical base64url")
	}
	return out, nil
}
