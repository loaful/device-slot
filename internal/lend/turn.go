package lend

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 5766 / draft-uberti-behave-turn-rest-00 mandates HMAC-SHA1 for TURN REST credentials.
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

const (
	// DefaultTURNCredentialTTL is the minimum lifetime of locally derived
	// TURN REST HMAC-SHA1 credentials (spec S1 = Option A).
	DefaultTURNCredentialTTL = 10 * time.Minute

	// turnCredentialMargin pads credential expiry past the granted lease
	// deadline so TURN Refresh and final Lifetime=0 Deallocate never fail on
	// long leases (30 m..2 h) or modest clock skew.
	turnCredentialMargin = 5 * time.Minute

	// MaxTURNCredentialTTL bounds derived TURN REST credential lifetimes.
	MaxTURNCredentialTTL = MaxLeaseTTL + 10*time.Minute

	maxTURNSecretBytes = 512
)

// TURNCredential holds one short-lived TURN REST credential derived locally on
// the owner's machine from the owner-scoped shared secret. It must stay strictly
// in process memory and never appear in logs, events, UI, history, CloseReport,
// links, or broker traffic (v0.7.0 spec §1 D4, S1).
type TURNCredential struct {
	Username string
	Password string
	Expires  time.Time
}

// TURNCredentialProvider lazily derives a short-lived TURN REST credential
// bounded by ttl strictly when an owner auto-mode ICE attempt is authorized to
// allocate TURN (never called under forced relay or forced direct).
type TURNCredentialProvider func(now time.Time, ttl time.Duration) (TURNCredential, error)

// ComputeTURNCredentialTTL returns a bounded TURN REST credential lifetime
// covering the granted lease's remaining duration plus skew/cleanup margin,
// clamped to [DefaultTURNCredentialTTL, MaxTURNCredentialTTL] so 30 m..2 h
// turn_udp leases never lose Refresh or Lifetime=0 Deallocate authentication.
func ComputeTURNCredentialTTL(expiresAtUnix int64, now time.Time) time.Duration {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ttl := DefaultTURNCredentialTTL
	if expiresAtUnix > 0 {
		rem := time.Unix(expiresAtUnix, 0).UTC().Sub(now.UTC())
		if rem > 0 {
			cand := rem + turnCredentialMargin
			if cand > ttl {
				ttl = cand
			}
		}
	}
	if ttl > MaxTURNCredentialTTL {
		ttl = MaxTURNCredentialTTL
	}
	return ttl
}

// ValidateTURNURI validates and canonicalizes an owner-side TURN/UDP URI of the
// form `turn:<host>[:<port>]` (optional `?transport=udp` normalized away; default
// port 3478). Strictly rejects leading/trailing whitespace, control characters,
// `turns:`, `?transport=tcp`, `?transport=tls`, any non-UDP query, embedded
// credentials/userinfo, paths, fragments, IPv6/IPv4-mapped IPv6 literals, non-
// digit ports, and non-TURN schemes without echoing raw query strings or
// sensitive substrings in error messages (v0.7.0 spec §1 D4).
func ValidateTURNURI(raw string) (string, error) {
	if raw == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI cannot be empty; pass --clear-turn to disable TURN")
	}
	if raw != strings.TrimSpace(raw) {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI must not contain leading or trailing whitespace")
	}
	if why := sanitize.CheckSingleLine(raw, 256); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI %s", why)
	}
	lower := strings.ToLower(raw)
	if !strings.HasPrefix(lower, "turn:") {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI must use turn: UDP scheme (turns: and other schemes are unsupported)")
	}
	rest := raw[len("turn:"):]
	if rest == "" || strings.HasPrefix(rest, "//") || strings.ContainsAny(rest, "/#@[] \t\r\n") {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI must have the form turn:<host>[:<port>] without path, fragment, brackets, or embedded credentials")
	}
	if qIdx := strings.IndexByte(rest, '?'); qIdx >= 0 {
		query := strings.ToLower(rest[qIdx+1:])
		if query != "transport=udp" {
			return "", envelope.New(envelope.CodeInvalidInput, "TURN URI supports UDP only (non-UDP query parameters are unsupported)")
		}
		rest = rest[:qIdx]
	}
	if rest == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI missing host")
	}
	host := rest
	port := 3478
	if strings.Contains(rest, ":") {
		h, pStr, err := net.SplitHostPort(rest)
		if err != nil {
			return "", envelope.New(envelope.CodeInvalidInput, "invalid TURN host:port")
		}
		if !isASCIIDigits(pStr) {
			return "", envelope.New(envelope.CodeInvalidInput, "TURN port must be an unsigned decimal integer in [1, 65535]")
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p < 1 || p > 65535 {
			return "", envelope.New(envelope.CodeInvalidInput, "TURN port out of range [1, 65535]")
		}
		host = h
		port = p
	}
	if host == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN URI missing host")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.Is4() || addr.Is4In6() || addr.Zone() != "" {
			return "", envelope.New(envelope.CodeInvalidInput, "IPv6 and IPv4-mapped IPv6 TURN hosts are unsupported (udp4 only)")
		}
		return fmt.Sprintf("turn:%s:%d", addr.String(), port), nil
	}
	if len(host) > 253 || strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return "", envelope.New(envelope.CodeInvalidInput, "invalid TURN hostname")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", envelope.New(envelope.CodeInvalidInput, "invalid TURN hostname")
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return "", envelope.New(envelope.CodeInvalidInput, "invalid TURN hostname")
			}
		}
	}
	return fmt.Sprintf("turn:%s:%d", strings.ToLower(host), port), nil
}

// ParseTURNHostPort returns the normalized host and numeric port from a
// validated TURN/UDP URI.
func ParseTURNHostPort(uri string) (host string, port int, err error) {
	norm, err := ValidateTURNURI(uri)
	if err != nil {
		return "", 0, err
	}
	h, pStr, err := net.SplitHostPort(strings.TrimPrefix(norm, "turn:"))
	if err != nil {
		return "", 0, envelope.New(envelope.CodeInvalidInput, "invalid TURN host:port")
	}
	p, err := strconv.Atoi(pStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, envelope.New(envelope.CodeInvalidInput, "invalid TURN port")
	}
	return h, p, nil
}

// ValidateTURNSecret validates an owner-scoped TURN REST shared secret while
// preserving exact secret bytes (no trimming) and never echoing its contents in
// any error message.
func ValidateTURNSecret(raw string) (string, error) {
	if raw == "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN shared secret cannot be empty")
	}
	if len(raw) > maxTURNSecretBytes {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN shared secret exceeds %d bytes", maxTURNSecretBytes)
	}
	if why := sanitize.CheckSingleLine(raw, maxTURNSecretBytes); why != "" {
		return "", envelope.New(envelope.CodeInvalidInput, "TURN shared secret %s", why)
	}
	return raw, nil
}

// DeriveTURNRESTCredential locally derives a short-lived TURN REST API
// credential (`<unix-expiry>:<opaque-id>` + `base64(HMAC-SHA1(secret, username))`)
// compatible with RFC 5766 / draft-uberti-behave-turn-rest-00 / coturn
// `use-auth-secret` and `pion/turn/v5` `LongTermTURNRESTAuthHandler`.
func DeriveTURNRESTCredential(secret string, now time.Time, ttl time.Duration) (TURNCredential, error) {
	sec, err := ValidateTURNSecret(secret)
	if err != nil {
		return TURNCredential{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ttl <= 0 {
		ttl = DefaultTURNCredentialTTL
	}
	if ttl > MaxTURNCredentialTTL {
		ttl = MaxTURNCredentialTTL
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return TURNCredential{}, envelope.New(envelope.CodeInternal, "generate TURN opaque id: %v", err)
	}
	expires := now.UTC().Add(ttl)
	username := fmt.Sprintf("%d:%s", expires.Unix(), hex.EncodeToString(rnd[:]))
	mac := hmac.New(sha1.New, []byte(sec))
	_, _ = mac.Write([]byte(username))
	password := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return TURNCredential{
		Username: username,
		Password: password,
		Expires:  expires,
	}, nil
}
