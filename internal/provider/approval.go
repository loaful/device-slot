package provider

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// MaxApprovalAttempts bounds wrong SAS code submissions per request (spec §2.1).
	MaxApprovalAttempts = 3
	// DefaultApprovalTTL bounds how long a pending device-code request stays valid.
	DefaultApprovalTTL = 2 * time.Minute
	// MaxApprovalTTL caps the approval window.
	MaxApprovalTTL = 10 * time.Minute
	// MaxPendingApprovals bounds concurrent unauthenticated device_code_init entries.
	MaxPendingApprovals = 64
	// crockford32 alphabet (32 unambiguous chars -> 5 bits/char; 16 chars = 80 bits >= 64 bits).
	crockford32 = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
)

// GrantTuple is the exact immutable grant scope bound cryptographically into
// the 80-bit DH-bound SAS and carried unchanged from Offer through approval
// and ticket redemption (spec §2.1, C4+G2).
type GrantTuple struct {
	HostID          string               `json:"host_id"`
	Slot            string               `json:"slot"`
	Executor        string               `json:"executor"`
	TrustMode       string               `json:"trust_mode"`
	Profile         adbproto.Profile     `json:"profile"`
	Capabilities    tunnel.Capabilities  `json:"capabilities"`
	TTLSec          int                  `json:"ttl_sec"`
	ExpiresAtUnix   int64                `json:"expires_at_unix"`
	NonRenewable    bool                 `json:"non_renewable"`
	ReplaceLeaseID  string               `json:"replace_lease_id,omitempty"`
	ReplaceFence    uint64               `json:"replace_fence,omitempty"`
	AdvisoryCommand string               `json:"advisory_command,omitempty"`
	CallerVerified  bool                 `json:"caller_verified"`
	CallerLabel     string               `json:"caller_label"`
	CallerPubKey    string               `json:"caller_pub_key,omitempty"` // base64 32B Ed25519 pubkey when CallerVerified
	Transport       tunnel.TransportMode `json:"transport,omitempty"`
}

// GrantDigest computes the deterministic SHA-256 commitment over every field of g.
func GrantDigest(g GrantTuple) []byte {
	var b []byte
	b = append(b, "device-slot-grant-tuple-v1\x00"...)
	b = appendLenStr(b, g.HostID)
	b = appendLenStr(b, g.Slot)
	b = appendLenStr(b, g.Executor)
	b = appendLenStr(b, g.TrustMode)
	b = appendLenStr(b, string(g.Profile))
	b = appendLenStr(b, string(g.Capabilities.Profile))
	b = appendBoolByte(b, g.Capabilities.AllowForward)
	b = appendBoolByte(b, g.Capabilities.AllowReverse)
	b = appendBoolByte(b, g.Capabilities.AllowChromeDevTools)
	b = appendBoolByte(b, g.Capabilities.DenyDevTools)
	b = appendBoolByte(b, g.Capabilities.NonRenewable)
	pkgs := append([]string(nil), g.Capabilities.EnrolledPackages...)
	sort.Strings(pkgs)
	b = appendU32(b, uint32(len(pkgs)))
	for _, p := range pkgs {
		b = appendLenStr(b, p)
	}
	b = appendU64(b, uint64(g.TTLSec))
	b = appendU64(b, uint64(g.ExpiresAtUnix))
	b = appendBoolByte(b, g.NonRenewable)
	b = appendLenStr(b, g.ReplaceLeaseID)
	b = appendU64(b, g.ReplaceFence)
	b = appendLenStr(b, g.AdvisoryCommand)
	b = appendBoolByte(b, g.CallerVerified)
	b = appendLenStr(b, g.CallerLabel)
	b = appendLenStr(b, g.CallerPubKey)
	// Preserve exact Goal 04 v1 GrantDigest bytes for relay-only grants.
	if g.Transport != "" && g.Transport != tunnel.TransportRelay {
		b = append(b, "transport-v1\x00"...)
		b = appendLenStr(b, string(g.Transport))
	}
	sum := sha256.Sum256(b)
	return sum[:]
}

// ApprovalPrompt holds every mandatory field the device owner MUST see before
// committing a host approval (spec §2.1, §5.5.2, R6, DONE WHEN (f)).
// Approval without a validated ApprovalPrompt is structurally impossible.
type ApprovalPrompt struct {
	RequestID          string   `json:"request_id"`
	CallerLabel        string   `json:"caller_label"`
	CallerVerified     bool     `json:"caller_verified"`
	HostID             string   `json:"host_id"`
	Slot               string   `json:"slot"`
	Executor           string   `json:"executor"`
	TrustMode          string   `json:"trust_mode"`
	Audience           string   `json:"audience"`
	Profile            string   `json:"profile"`
	EffectiveRights    []string `json:"effective_rights"`
	RefusedRights      []string `json:"refused_rights,omitempty"`
	Deadline           string   `json:"deadline"`
	TTLSec             int      `json:"ttl_sec"`
	NonRenewable       bool     `json:"non_renewable"`
	DisplacesIncumbent bool     `json:"displaces_incumbent"`
	IncumbentLeaseID   string   `json:"incumbent_lease_id,omitempty"`
	IncumbentFence     uint64   `json:"incumbent_fence,omitempty"`
	IncumbentHolder    string   `json:"incumbent_holder,omitempty"`
	AdvisoryCommand    string   `json:"advisory_command,omitempty"`
	AdvisoryMarked     bool     `json:"advisory_marked,omitempty"`
}

// BuildApprovalPrompt constructs and strictly validates an ApprovalPrompt from
// grant and incumbent metadata.
func BuildApprovalPrompt(reqID string, grant GrantTuple, now time.Time, incumbentHolder string) (ApprovalPrompt, error) {
	allowed, refused := isolation.DescribeRights(grant.Capabilities, isolation.TrustLevel(grant.TrustMode))
	audience := grant.CallerLabel
	if grant.TrustMode == string(isolation.TrustSharedUID) {
		audience = isolation.SharedUIDAudience(grant.Executor)
	}
	deadline := ""
	if grant.ExpiresAtUnix > 0 {
		deadline = time.Unix(grant.ExpiresAtUnix, 0).UTC().Format(time.RFC3339)
	} else if grant.TTLSec > 0 {
		deadline = now.Add(time.Duration(grant.TTLSec) * time.Second).UTC().Format(time.RFC3339)
	}
	displaces := grant.ReplaceLeaseID != ""
	p := ApprovalPrompt{
		RequestID:          reqID,
		CallerLabel:        grant.CallerLabel,
		CallerVerified:     grant.CallerVerified,
		HostID:             grant.HostID,
		Slot:               grant.Slot,
		Executor:           grant.Executor,
		TrustMode:          grant.TrustMode,
		Audience:           audience,
		Profile:            string(grant.Profile),
		EffectiveRights:    allowed,
		RefusedRights:      refused,
		Deadline:           deadline,
		TTLSec:             grant.TTLSec,
		NonRenewable:       grant.NonRenewable,
		DisplacesIncumbent: displaces,
		IncumbentLeaseID:   grant.ReplaceLeaseID,
		IncumbentFence:     grant.ReplaceFence,
		IncumbentHolder:    incumbentHolder,
		AdvisoryCommand:    grant.AdvisoryCommand,
		AdvisoryMarked:     grant.AdvisoryCommand != "",
	}
	if err := p.Validate(); err != nil {
		return ApprovalPrompt{}, err
	}
	return p, nil
}

// Validate enforces that EVERY mandatory approval prompt field is present and
// truthful (DONE WHEN (f), spec §2.1, §5.5.2, R6).
func (p ApprovalPrompt) Validate() error {
	if strings.TrimSpace(p.RequestID) == "" {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing request_id")
	}
	if strings.TrimSpace(p.CallerLabel) == "" {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing caller identity/unverified label")
	}
	if !p.CallerVerified && p.CallerLabel != tunnel.UnverifiedDisklessLabel {
		return envelope.New(envelope.CodeInvalidInput, "unverified caller prompt must show %s, got %q", tunnel.UnverifiedDisklessLabel, p.CallerLabel)
	}
	if p.CallerVerified && p.CallerLabel == tunnel.UnverifiedDisklessLabel {
		return envelope.New(envelope.CodeInvalidInput, "verified caller prompt cannot carry unverified diskless label")
	}
	if strings.TrimSpace(p.HostID) == "" || strings.TrimSpace(p.Slot) == "" {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing host_id or slot")
	}
	if strings.TrimSpace(p.Executor) == "" || strings.TrimSpace(p.TrustMode) == "" {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing executor or trust_mode")
	}
	if strings.TrimSpace(p.Audience) == "" {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing audience")
	}
	// Spec §5.5.2 & R6: the enum "shared_uid" alone is NOT sufficient — the
	// prompt MUST explicitly warn that the audience is every user of executor X.
	if p.TrustMode == string(isolation.TrustSharedUID) {
		wantAud := isolation.SharedUIDAudience(p.Executor)
		if !strings.Contains(p.Audience, wantAud) {
			return envelope.New(envelope.CodeInvalidInput, "shared_uid approval prompt must disclose audience %q, got %q", wantAud, p.Audience)
		}
	}
	if p.Profile != string(adbproto.ProfileFull) && p.Profile != string(adbproto.ProfileH5) {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing valid lease profile")
	}
	if len(p.EffectiveRights) == 0 {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing effective device rights")
	}
	if strings.TrimSpace(p.Deadline) == "" || p.TTLSec <= 0 {
		return envelope.New(envelope.CodeInvalidInput, "approval prompt missing deadline or ttl")
	}
	if p.DisplacesIncumbent && (strings.TrimSpace(p.IncumbentLeaseID) == "" || p.IncumbentFence == 0) {
		return envelope.New(envelope.CodeInvalidInput, "incumbent displacement prompt missing incumbent lease_id or fence")
	}
	if p.AdvisoryCommand != "" {
		if !p.AdvisoryMarked {
			return envelope.New(envelope.CodeInvalidInput, "caller-supplied command in approval prompt must be marked advisory")
		}
		if why := sanitize.CheckSingleLine(p.AdvisoryCommand, 512); why != "" {
			return envelope.New(envelope.CodeInvalidInput, "approval prompt advisory command %s", why)
		}
	}
	return nil
}

// Render validates and formats the approval prompt for human display.
func (p ApprovalPrompt) Render() (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Approval Request: %s\n", p.RequestID)
	if p.CallerVerified {
		fmt.Fprintf(&b, "  Caller:           %s (verified principal)\n", p.CallerLabel)
	} else {
		fmt.Fprintf(&b, "  Caller:           %s\n", p.CallerLabel)
	}
	fmt.Fprintf(&b, "  Host / Slot:      %s / %s\n", p.HostID, p.Slot)
	fmt.Fprintf(&b, "  Executor:         %s (trust: %s)\n", p.Executor, p.TrustMode)
	if p.TrustMode == string(isolation.TrustSharedUID) {
		fmt.Fprintf(&b, "  Audience WARNING: %s (shared lease — any same-UID process on this executor can use or replace the socket)\n", p.Audience)
	} else {
		fmt.Fprintf(&b, "  Audience:         %s\n", p.Audience)
	}
	fmt.Fprintf(&b, "  Profile:          %s\n", p.Profile)
	fmt.Fprintf(&b, "  Effective rights: %s\n", strings.Join(p.EffectiveRights, ", "))
	if len(p.RefusedRights) > 0 {
		fmt.Fprintf(&b, "  Refused rights:   %s\n", strings.Join(p.RefusedRights, ", "))
	}
	renewTag := "renewable"
	if p.NonRenewable {
		renewTag = "non-renewable"
	}
	fmt.Fprintf(&b, "  Deadline:         %s (ttl=%ds, %s)\n", p.Deadline, p.TTLSec, renewTag)
	if p.DisplacesIncumbent {
		holder := p.IncumbentHolder
		if holder == "" {
			holder = "unknown"
		}
		fmt.Fprintf(&b, "  Incumbent:        DISPLACES lease %s (fence %d, holder %s)\n", p.IncumbentLeaseID, p.IncumbentFence, holder)
	} else {
		fmt.Fprintf(&b, "  Incumbent:        none\n")
	}
	if p.AdvisoryCommand != "" {
		fmt.Fprintf(&b, "  Command (advisory — unverified): %s\n", p.AdvisoryCommand)
	}
	return b.String(), nil
}

// --- 80-bit DH-bound endpoint + grant SAS (§2.1) ---

func approvalTranscript(reqID string, callerEphPub, hostPub, hostEphPub, grantDigest []byte) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte("device-slot-approval-sas-v1\x00"))
	_, _ = h.Write(appendLenStr(nil, reqID))
	_, _ = h.Write(appendLenBytes(nil, callerEphPub))
	_, _ = h.Write(appendLenBytes(nil, hostPub))
	_, _ = h.Write(appendLenBytes(nil, hostEphPub))
	_, _ = h.Write(appendLenBytes(nil, grantDigest))
	return h.Sum(nil)
}

// ComputeApprovalSAS derives an 80-bit (16 Crockford Base32 chars grouped as
// XXXX-XXXX-XXXX-XXXX) out-of-band authenticator bound to the X25519 shared
// secret, both endpoints' keys, the request ID, and the canonical grant tuple
// (spec §2.1, C4+G2).
//
// Because sharedDH = X25519(caller_eph, host_eph) is never visible to the
// broker, the broker neither learns the SAS passively nor can substitute
// caller_eph_pub, host_pub, host_eph_pub, scope, or swap two requests without
// causing an 80-bit verification mismatch on the host.
func ComputeApprovalSAS(sharedDH []byte, reqID string, callerEphPub, hostPub, hostEphPub, grantDigest []byte) (string, error) {
	if len(sharedDH) != 32 || len(callerEphPub) != 32 || len(hostPub) != ed25519.PublicKeySize || len(hostEphPub) != 32 || len(grantDigest) != sha256.Size {
		return "", envelope.New(envelope.CodeApprovalBindingFailed, "invalid key or digest lengths for approval SAS")
	}
	tr := approvalTranscript(reqID, callerEphPub, hostPub, hostEphPub, grantDigest)
	raw10, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-sas-80bit-v1", 10)
	if err != nil {
		return "", envelope.New(envelope.CodeInternal, "derive approval SAS: %v", err)
	}
	return encodeCrockford80(raw10), nil
}

func encodeCrockford80(raw []byte) string {
	// 10 bytes = 80 bits -> 16 groups of 5 bits.
	var chars [16]byte
	var bitBuf uint32
	bits := 0
	idx := 0
	for _, b := range raw[:10] {
		bitBuf = (bitBuf << 8) | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			chars[idx] = crockford32[(bitBuf>>bits)&0x1f]
			idx++
		}
	}
	return string(chars[0:4]) + "-" + string(chars[4:8]) + "-" + string(chars[8:12]) + "-" + string(chars[12:16])
}

// NormalizeSAS strips hyphens/spaces and uppercases an owner-entered SAS code.
func NormalizeSAS(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// ComputePollProof derives a per-sequence HMAC-SHA256 authenticator bound to
// sharedDH, the approval transcript, and monotonic pollSeq so observed pending
// polls cannot be replayed (S2-08).
func ComputePollProof(sharedDH []byte, reqID string, callerEphPub, hostPub, hostEphPub, grantDigest []byte, pollSeq uint64) ([]byte, error) {
	if len(sharedDH) != 32 || len(callerEphPub) != 32 || len(hostPub) != ed25519.PublicKeySize || len(hostEphPub) != 32 || len(grantDigest) != sha256.Size {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid key or digest lengths for poll proof")
	}
	if pollSeq == 0 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "poll_seq must be positive")
	}
	tr := approvalTranscript(reqID, callerEphPub, hostPub, hostEphPub, grantDigest)
	key, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-dc-poll-v2", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive poll proof key: %v", err)
	}
	var msg []byte
	msg = append(msg, "device-slot-dc-poll-msg-v2\x00"...)
	msg = appendLenStr(msg, reqID)
	msg = appendLenBytes(msg, callerEphPub)
	msg = appendU64(msg, pollSeq)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil), nil
}

// ComputeRedeemProof derives a fresh challenge-response HMAC-SHA256 bound to
// sharedDH, the approval transcript, and the host's post-approval random
// redeemNonce so neither a replayed nor a broker-withheld pending poll can
// ever consume the single-use ticket delivery (S2-08).
func ComputeRedeemProof(sharedDH []byte, reqID string, callerEphPub, hostPub, hostEphPub, grantDigest, redeemNonce []byte) ([]byte, error) {
	if len(sharedDH) != 32 || len(callerEphPub) != 32 || len(hostPub) != ed25519.PublicKeySize || len(hostEphPub) != 32 || len(grantDigest) != sha256.Size || len(redeemNonce) != 16 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid key, digest, or nonce length for redeem proof")
	}
	tr := approvalTranscript(reqID, callerEphPub, hostPub, hostEphPub, grantDigest)
	key, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-dc-redeem-v1", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive redeem proof key: %v", err)
	}
	var msg []byte
	msg = append(msg, "device-slot-dc-redeem-msg-v1\x00"...)
	msg = appendLenStr(msg, reqID)
	msg = appendLenBytes(msg, callerEphPub)
	msg = appendLenBytes(msg, redeemNonce)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil), nil
}

// WrapTicket encrypts a host-minted Ticket to the exact DH shared secret and
// approval transcript so even in transit across an untrusted broker only the
// approved caller holding callerEphPriv can unwrap it (spec §2.1).
func WrapTicket(sharedDH []byte, reqID string, callerEphPub, hostPub, hostEphPub, grantDigest []byte, tk *tunnel.Ticket) ([]byte, error) {
	tr := approvalTranscript(reqID, callerEphPub, hostPub, hostEphPub, grantDigest)
	key, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-ticket-wrap-v1", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive ticket wrap key: %v", err)
	}
	nonce, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-ticket-nonce-v1", 12)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive ticket wrap nonce: %v", err)
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "aes wrap: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "gcm wrap: %v", err)
	}
	plain, err := json.Marshal(tk)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal ticket: %v", err)
	}
	return gcm.Seal(nil, nonce, plain, tr), nil
}

// UnwrapTicket decrypts a wrapped ticket strictly in caller memory and binds it
// to the exact approval transcript.
func UnwrapTicket(sharedDH []byte, reqID string, callerEphPub, hostPub, hostEphPub, grantDigest, sealed []byte) (*tunnel.Ticket, error) {
	tr := approvalTranscript(reqID, callerEphPub, hostPub, hostEphPub, grantDigest)
	key, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-ticket-wrap-v1", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive ticket unwrap key: %v", err)
	}
	nonce, err := hkdf.Key(sha256.New, sharedDH, tr, "device-slot-ticket-nonce-v1", 12)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive ticket unwrap nonce: %v", err)
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "aes unwrap: %v", err)
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "gcm unwrap: %v", err)
	}
	plain, err := gcm.Open(nil, nonce, sealed, tr)
	if err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "failed to unwrap approved lease ticket (possible broker key/scope tampering)")
	}
	var tk tunnel.Ticket
	if err := json.Unmarshal(plain, &tk); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "parse unwrapped ticket: %v", err)
	}
	return &tk, nil
}

// DeviceCodeOffer is the host-signed response to device_code_init carrying
// host's identity key, per-request ephemeral X25519 key, echoed caller key,
// and exact immutable GrantTuple.
type DeviceCodeOffer struct {
	RequestID     string     `json:"request_id"`
	HostID        string     `json:"host_id"`
	HostPub       []byte     `json:"host_pub"`
	HostEphPub    []byte     `json:"host_eph_pub"`
	CallerEphPub  []byte     `json:"caller_eph_pub"`
	Grant         GrantTuple `json:"grant"`
	ExpiresAtUnix int64      `json:"expires_at"`
	HostSignature []byte     `json:"host_sig"`
}

func offerSigningPayload(o DeviceCodeOffer) []byte {
	var b []byte
	b = append(b, "device-slot-dc-offer-v1\x00"...)
	b = appendLenStr(b, o.RequestID)
	b = appendLenStr(b, o.HostID)
	b = appendLenBytes(b, o.HostPub)
	b = appendLenBytes(b, o.HostEphPub)
	b = appendLenBytes(b, o.CallerEphPub)
	b = appendLenBytes(b, GrantDigest(o.Grant))
	b = appendU64(b, uint64(o.ExpiresAtUnix))
	return b
}

// SignOffer signs o with the host's Ed25519 private key.
func SignOffer(o *DeviceCodeOffer, hostPriv ed25519.PrivateKey) error {
	if len(hostPriv) != ed25519.PrivateKeySize {
		return envelope.New(envelope.CodeInternal, "invalid host privkey size")
	}
	o.HostPub = append([]byte(nil), hostPriv.Public().(ed25519.PublicKey)...)
	o.HostSignature = ed25519.Sign(hostPriv, offerSigningPayload(*o))
	return nil
}

// VerifyDeviceCodeOffer checks that o was validly signed by o.HostPub (and
// optional expectedHostPub), echoes callerEphPub verbatim, and has NOT had its
// requested slot, executor, profile, TTL, or replacement target tampered with
// by the broker. Returns (sharedDH, 80-bit SAS, nil).
func VerifyDeviceCodeOffer(
	o DeviceCodeOffer,
	callerEphPriv *ecdh.PrivateKey,
	expectedHostPub ed25519.PublicKey,
	wantPrincipal string,
	wantSlot, wantExecutor string,
	wantProfile adbproto.Profile,
	wantTTLSec int,
	wantReplaceLease string,
	wantReplaceFence uint64,
	now time.Time,
) (sharedDH []byte, sas string, err error) {
	if callerEphPriv == nil {
		return nil, "", envelope.New(envelope.CodeInternal, "caller ephemeral key required")
	}
	if len(o.HostPub) != ed25519.PublicKeySize || len(o.HostEphPub) != 32 || len(o.CallerEphPub) != 32 || len(o.HostSignature) != ed25519.SignatureSize {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "malformed device-code offer keys or signature")
	}
	if len(expectedHostPub) > 0 && subtle.ConstantTimeCompare(o.HostPub, expectedHostPub) != 1 {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer host public key does not match pinned host")
	}
	if !ed25519.Verify(ed25519.PublicKey(o.HostPub), offerSigningPayload(o), o.HostSignature) {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer host signature verification failed")
	}
	if !now.IsZero() && now.Unix() >= o.ExpiresAtUnix {
		return nil, "", envelope.New(envelope.CodeDeviceCodeExpired, "device-code offer already expired")
	}
	myPub := callerEphPriv.PublicKey().Bytes()
	if subtle.ConstantTimeCompare(o.CallerEphPub, myPub) != 1 {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer caller_eph_pub mismatch (possible broker key substitution or request swap)")
	}
	if wantSlot != "" && o.Grant.Slot != wantSlot {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer slot %q does not match requested %q", o.Grant.Slot, wantSlot)
	}
	if wantExecutor != "" && o.Grant.Executor != wantExecutor {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer executor %q does not match requested %q", o.Grant.Executor, wantExecutor)
	}
	if wantProfile != "" && o.Grant.Profile != wantProfile {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer profile %q does not match requested %q", o.Grant.Profile, wantProfile)
	}
	if wantTTLSec > 0 && o.Grant.TTLSec > wantTTLSec {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer ttl %ds exceeds requested %ds", o.Grant.TTLSec, wantTTLSec)
	}
	if o.Grant.ExpiresAtUnix <= 0 || (!now.IsZero() && o.Grant.ExpiresAtUnix <= now.Unix()) {
		return nil, "", envelope.New(envelope.CodeDeviceCodeExpired, "offer grant deadline already elapsed")
	}
	if wantTTLSec > 0 && !now.IsZero() && o.Grant.ExpiresAtUnix > now.Unix()+int64(wantTTLSec)+30 {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer absolute deadline exceeds requested ttl window")
	}
	if o.Grant.ReplaceLeaseID != wantReplaceLease || o.Grant.ReplaceFence != wantReplaceFence {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "offer replacement tuple (%s,%d) does not match requested (%s,%d)", o.Grant.ReplaceLeaseID, o.Grant.ReplaceFence, wantReplaceLease, wantReplaceFence)
	}
	if wantPrincipal != "" {
		if !o.Grant.CallerVerified || o.Grant.CallerLabel != wantPrincipal {
			return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "verified offer must carry principal %q, got verified=%v label=%q", wantPrincipal, o.Grant.CallerVerified, o.Grant.CallerLabel)
		}
	} else {
		if o.Grant.CallerVerified || o.Grant.CallerLabel != tunnel.UnverifiedDisklessLabel {
			return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "diskless offer must carry %s label", tunnel.UnverifiedDisklessLabel)
		}
	}

	hostEphPub, err := ecdh.X25519().NewPublicKey(o.HostEphPub)
	if err != nil {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "invalid host ephemeral pubkey: %v", err)
	}
	sharedDH, err = callerEphPriv.ECDH(hostEphPub)
	if err != nil {
		return nil, "", envelope.New(envelope.CodeApprovalBindingFailed, "compute offer ecdh: %v", err)
	}
	sas, err = ComputeApprovalSAS(sharedDH, o.RequestID, myPub, o.HostPub, o.HostEphPub, GrantDigest(o.Grant))
	if err != nil {
		return nil, "", err
	}
	return sharedDH, sas, nil
}

// --- Host-side ApprovalManager ---

type approvalState int

const (
	approvalPending approvalState = iota
	approvalCommitting
	approvalApproved
	approvalRedeemed
	approvalFailed
)

// PendingApproval is the host-side view of one device-code approval request.
// Notice expectedSAS is NEVER exposed over the broker or in JSON exports.
type PendingApproval struct {
	RequestID    string         `json:"request_id"`
	Prompt       ApprovalPrompt `json:"prompt"`
	ExpiresAt    string         `json:"expires_at"`
	Attempts     int            `json:"attempts"`
	MaxAttempts  int            `json:"max_attempts"`
	State        string         `json:"state"`
	RequiresFull bool           `json:"requires_full_rights_consent"`
	RequestKeyFP string         `json:"request_key_fp"`
	// PromptToken is populated EXCLUSIVELY by IssuePrompt (host.sock Op="prompt")
	// alongside the rendered mandatory prompt so commit paths must prove the
	// owner retrieved the prompt before approving (S3-01). Never exposed by List/Status.
	PromptToken   string `json:"prompt_token,omitempty"`
	offer         DeviceCodeOffer
	hostEphPriv   *ecdh.PrivateKey
	sharedDH      []byte
	expectedSAS   string // normalized 16-char uppercase Crockford Base32 (80 bits); NEVER sent to broker!
	promptShown   bool
	promptToken   string
	lastPollSeq   uint64
	redeemNonce   []byte // 16-byte random challenge generated ONLY upon approval (S2-08)
	muxMode       tunnel.MuxMode
	createdAt     time.Time
	createdMono   time.Duration
	ttl           time.Duration
	expiresWall   time.Time
	state         approvalState
	wrappedTicket []byte
	grantedLease  string
	grantedFence  uint64
}

// ApprovalOptions carries owner approval inputs for `provider approve`.
type ApprovalOptions struct {
	RequestID         string
	Code              string
	Approver          string
	ConfirmFullRights bool
	// PromptToken is the single-request confirmation token returned by
	// IssuePrompt (host.sock Op="prompt") alongside the rendered prompt (S3-01).
	PromptToken string
	// RequirePromptAck enforces that IssuePrompt was called and PromptToken
	// matches before Approve can commit (always true over host.sock).
	RequirePromptAck bool
	// PromptOverride allows tests to verify that approval without mandatory
	// prompt fields is rejected fail-closed; production leaves it nil (uses
	// the request's built ApprovalPrompt).
	PromptOverride *ApprovalPrompt
}

// ApprovalGrantFunc is called by ApprovalManager once the 80-bit SAS and full
// consent checks pass, to execute the host's serialized lease grant / incumbent
// replacement barrier and return the signed Ticket.
type ApprovalGrantFunc func(grant GrantTuple, callerEphPub []byte, hostEphPriv *ecdh.PrivateKey, approver string, confirmFullRights bool, muxMode tunnel.MuxMode) (*tunnel.Ticket, error)

// ApprovalManager manages host-side pending device-code requests with bounded
// attempts, expiry, immutable grant tuples, and atomic single-use redemption.
type ApprovalManager struct {
	mu          sync.Mutex
	now         func() time.Time
	nowMono     func() time.Duration
	maxAttempts int
	approvalTTL time.Duration
	requests    map[string]*PendingApproval
}

// NewApprovalManager constructs an ApprovalManager.
func NewApprovalManager(now func() time.Time, maxAttempts int, approvalTTL time.Duration) *ApprovalManager {
	return NewApprovalManagerWithClocks(now, nil, maxAttempts, approvalTTL)
}

// NewApprovalManagerWithClocks constructs an ApprovalManager with optional
// split wall and monotonic clocks so approval expiry is enforced against BOTH
// wall-clock sleep/wake jumps and monotonic elapsed bounds (v0.3.0 spec §8/§10).
func NewApprovalManagerWithClocks(now func() time.Time, nowMono func() time.Duration, maxAttempts int, approvalTTL time.Duration) *ApprovalManager {
	if now == nil {
		now = time.Now
	}
	if maxAttempts <= 0 {
		maxAttempts = MaxApprovalAttempts
	}
	if approvalTTL <= 0 {
		approvalTTL = DefaultApprovalTTL
	}
	if approvalTTL > MaxApprovalTTL {
		approvalTTL = MaxApprovalTTL
	}
	return &ApprovalManager{
		now:         now,
		nowMono:     nowMono,
		maxAttempts: maxAttempts,
		approvalTTL: approvalTTL,
		requests:    map[string]*PendingApproval{},
	}
}

func (m *ApprovalManager) isExpired(pa *PendingApproval, now time.Time) bool {
	if pa == nil {
		return true
	}
	// Compare stripped wall clocks so OS sleep/wake jumps are caught even when
	// Go's monotonic clock froze during sleep.
	if !now.UTC().Round(0).Before(pa.expiresWall) {
		return true
	}
	if pa.ttl > 0 {
		var elapsed time.Duration
		if m.nowMono != nil {
			elapsed = m.nowMono() - pa.createdMono
		} else {
			elapsed = now.Sub(pa.createdAt)
		}
		if elapsed >= pa.ttl {
			return true
		}
	}
	return false
}

func newApprovalRequestID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "apr-" + hex.EncodeToString(b[:])
}

// TTL returns the effective approval window every new request gets.
func (m *ApprovalManager) TTL() time.Duration { return m.approvalTTL }

// Create creates a new host-side pending approval request bound to callerEphPub
// and grant, returning the host-signed DeviceCodeOffer (which does NOT contain
// the SAS) and the host's PendingApproval snapshot.
func (m *ApprovalManager) Create(
	hostPriv ed25519.PrivateKey,
	callerEphPubBytes []byte,
	grant GrantTuple,
	incumbentHolder string,
	muxMode tunnel.MuxMode,
) (DeviceCodeOffer, PendingApproval, error) {
	if len(callerEphPubBytes) != 32 {
		return DeviceCodeOffer{}, PendingApproval{}, envelope.New(envelope.CodeInvalidInput, "device-code init requires 32-byte x25519 caller_eph_pub")
	}
	callerEphPub, err := ecdh.X25519().NewPublicKey(callerEphPubBytes)
	if err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, envelope.New(envelope.CodeInvalidInput, "invalid caller_eph_pub: %v", err)
	}
	hostEphPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, err
	}
	sharedDH, err := hostEphPriv.ECDH(callerEphPub)
	if err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, envelope.New(envelope.CodeApprovalBindingFailed, "compute host ecdh: %v", err)
	}

	reqID := newApprovalRequestID()
	now := m.now()
	prompt, err := BuildApprovalPrompt(reqID, grant, now, incumbentHolder)
	if err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, err
	}

	expiresWall := now.UTC().Round(0).Add(m.approvalTTL)
	var createdMono time.Duration
	if m.nowMono != nil {
		createdMono = m.nowMono()
	}
	offer := DeviceCodeOffer{
		RequestID:     reqID,
		HostID:        grant.HostID,
		HostEphPub:    hostEphPriv.PublicKey().Bytes(),
		CallerEphPub:  append([]byte(nil), callerEphPubBytes...),
		Grant:         grant,
		ExpiresAtUnix: expiresWall.Unix(),
	}
	if err := SignOffer(&offer, hostPriv); err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, err
	}

	sas, err := ComputeApprovalSAS(sharedDH, reqID, offer.CallerEphPub, offer.HostPub, offer.HostEphPub, GrantDigest(grant))
	if err != nil {
		return DeviceCodeOffer{}, PendingApproval{}, err
	}

	pa := &PendingApproval{
		RequestID:    reqID,
		Prompt:       prompt,
		ExpiresAt:    expiresWall.Format(time.RFC3339),
		MaxAttempts:  m.maxAttempts,
		State:        "pending",
		RequiresFull: grant.TrustMode == string(isolation.TrustSharedUID) && grant.Profile == adbproto.ProfileFull,
		RequestKeyFP: tunnel.KeyFingerprint(callerEphPubBytes),
		offer:        offer,
		hostEphPriv:  hostEphPriv,
		sharedDH:     sharedDH,
		expectedSAS:  NormalizeSAS(sas),
		muxMode:      muxMode,
		createdAt:    now,
		createdMono:  createdMono,
		ttl:          m.approvalTTL,
		expiresWall:  expiresWall,
		state:        approvalPending,
	}

	m.mu.Lock()
	m.pruneLocked(now)
	activePending := 0
	for _, existing := range m.requests {
		if existing.state == approvalPending && !m.isExpired(existing, now) {
			activePending++
		}
	}
	if activePending >= MaxPendingApprovals {
		m.mu.Unlock()
		return DeviceCodeOffer{}, PendingApproval{}, envelope.New(envelope.CodeResourceLocked, "too many pending device-code approval requests (%d); retry later", activePending)
	}
	m.requests[reqID] = pa
	m.mu.Unlock()

	return offer, snapshotPending(pa), nil
}

// Get returns a read-only view of one pending approval request (for displaying
// the mandatory prompt before `provider approve` commits).
func (m *ApprovalManager) Get(reqID string) (PendingApproval, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pa, ok := m.requests[reqID]
	if !ok {
		return PendingApproval{}, false
	}
	return snapshotPending(pa), true
}

// IssuePrompt validates and renders every mandatory decision field for reqID,
// marks the prompt as displayed to the owner, and returns the PendingApproval
// carrying a single-request PromptToken bound to this prompt alongside the
// rendered text (S3-01). Only IssuePrompt reveals PromptToken; List/Get/Status
// omit it so callers cannot skip displaying the prompt.
func (m *ApprovalManager) IssuePrompt(reqID string) (PendingApproval, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pa, ok := m.requests[reqID]
	if !ok {
		return PendingApproval{}, "", envelope.New(envelope.CodeNotFound, "approval request %q not found", reqID)
	}
	now := m.now()
	if pa.state == approvalRedeemed || pa.state == approvalApproved || pa.state == approvalCommitting {
		return PendingApproval{}, "", envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q has already been used", reqID)
	}
	if pa.state == approvalFailed {
		return PendingApproval{}, "", envelope.New(envelope.CodeApprovalBindingFailed, "approval request %q is permanently locked", reqID)
	}
	if m.isExpired(pa, now) {
		pa.state = approvalFailed
		pa.State = "expired"
		return PendingApproval{}, "", envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", reqID)
	}
	rendered, err := pa.Prompt.Render()
	if err != nil {
		return PendingApproval{}, "", err
	}
	if pa.promptToken == "" {
		var raw [16]byte
		if _, rerr := rand.Read(raw[:]); rerr != nil {
			return PendingApproval{}, "", envelope.New(envelope.CodeInternal, "generate prompt token: %v", rerr)
		}
		pa.promptToken = "ptok-" + hex.EncodeToString(raw[:])
	}
	pa.promptShown = true
	snap := snapshotPending(pa)
	snap.PromptToken = pa.promptToken
	return snap, rendered, nil
}

// List returns all pending approval requests in deterministic order.
func (m *ApprovalManager) List() []PendingApproval {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var out []PendingApproval
	for _, pa := range m.requests {
		if pa.state == approvalPending && !m.isExpired(pa, now) {
			out = append(out, snapshotPending(pa))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// Approve validates the owner-supplied 80-bit out-of-band SAS, enforces every
// mandatory prompt field, enforces explicit full-rights consent on shared_uid,
// enforces bounded attempts and expiry, atomically transitions the request so
// concurrent approvals grant at most one, and invokes grantFn to mint and wrap
// the Ticket.
func (m *ApprovalManager) Approve(opts ApprovalOptions, grantFn ApprovalGrantFunc) (PendingApproval, *tunnel.Ticket, error) {
	if opts.RequestID == "" {
		return PendingApproval{}, nil, envelope.New(envelope.CodeInvalidInput, "approval requires request_id")
	}
	if why := sanitize.Check(sanitize.ID, opts.Approver); why != "" {
		return PendingApproval{}, nil, envelope.New(envelope.CodeInvalidInput, "approver %s", why)
	}
	if grantFn == nil {
		return PendingApproval{}, nil, envelope.New(envelope.CodeInternal, "approval requires grant callback")
	}

	m.mu.Lock()
	pa, ok := m.requests[opts.RequestID]
	if !ok {
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(envelope.CodeNotFound, "approval request %q not found", opts.RequestID)
	}
	now := m.now()
	if pa.state == approvalRedeemed || pa.state == approvalApproved || pa.state == approvalCommitting {
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q has already been used", opts.RequestID)
	}
	if pa.state == approvalFailed {
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(envelope.CodeApprovalBindingFailed, "approval request %q is permanently locked after failed attempts", opts.RequestID)
	}
	if m.isExpired(pa, now) {
		pa.state = approvalFailed
		pa.State = "expired"
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", opts.RequestID)
	}

	// Enforce ALL mandatory prompt fields before committing approval (DONE WHEN (f)).
	prompt := pa.Prompt
	if opts.PromptOverride != nil {
		prompt = *opts.PromptOverride
	}
	if err := prompt.Validate(); err != nil {
		m.mu.Unlock()
		return PendingApproval{}, nil, err
	}

	// S3-01: When RequirePromptAck is set (always true over host.sock),
	// require proof that the owner retrieved the mandatory prompt first.
	if opts.RequirePromptAck {
		if !pa.promptShown || pa.promptToken == "" || len(opts.PromptToken) != len(pa.promptToken) ||
			subtle.ConstantTimeCompare([]byte(opts.PromptToken), []byte(pa.promptToken)) != 1 {
			m.mu.Unlock()
			return PendingApproval{}, nil, envelope.New(
				envelope.CodeConfirmationRequired,
				"mandatory approval prompt must be displayed before approving request %q; inspect the prompt first and pass --prompt-token",
				opts.RequestID,
			)
		}
	}

	// Enforce explicit full-rights consent for shared_uid full grants (DONE WHEN (e), G1).
	if pa.RequiresFull && !opts.ConfirmFullRights {
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(
			envelope.CodeConfirmationRequired,
			"trust: shared_uid full-rights grant exposes shell/sync/install to %s; pass --confirm-full-rights to confirm",
			isolation.SharedUIDAudience(pa.offer.Grant.Executor),
		)
	}

	// Constant-time verification of the 80-bit out-of-band SAS with bounded attempts.
	gotSAS := NormalizeSAS(opts.Code)
	if len(gotSAS) != len(pa.expectedSAS) || subtle.ConstantTimeCompare([]byte(gotSAS), []byte(pa.expectedSAS)) != 1 {
		pa.Attempts++
		remaining := pa.MaxAttempts - pa.Attempts
		if pa.Attempts >= pa.MaxAttempts {
			pa.state = approvalFailed
			pa.State = "locked"
		}
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(
			envelope.CodeApprovalBindingFailed,
			"approval verification code mismatch (%d attempt(s) remaining)",
			max(0, remaining),
		)
	}

	// Atomically claim the request before running the host grant / incumbent barrier.
	pa.state = approvalCommitting
	pa.State = "committing"
	grant := pa.offer.Grant
	callerEphPub := append([]byte(nil), pa.offer.CallerEphPub...)
	hostEphPriv := pa.hostEphPriv
	sharedDH := append([]byte(nil), pa.sharedDH...)
	offer := pa.offer
	muxMode := pa.muxMode
	m.mu.Unlock()

	tk, err := grantFn(grant, callerEphPub, hostEphPriv, opts.Approver, opts.ConfirmFullRights, muxMode)
	if err != nil {
		m.mu.Lock()
		pa.state = approvalFailed
		pa.State = "failed"
		m.mu.Unlock()
		return PendingApproval{}, nil, err
	}

	sealed, werr := WrapTicket(sharedDH, offer.RequestID, offer.CallerEphPub, offer.HostPub, offer.HostEphPub, GrantDigest(offer.Grant), tk)
	if werr != nil {
		m.mu.Lock()
		pa.state = approvalFailed
		pa.State = "failed"
		m.mu.Unlock()
		return PendingApproval{}, nil, werr
	}

	redeemNonce := make([]byte, 16)
	if _, rerr := rand.Read(redeemNonce); rerr != nil {
		m.mu.Lock()
		pa.state = approvalFailed
		pa.State = "failed"
		m.mu.Unlock()
		return PendingApproval{}, nil, envelope.New(envelope.CodeInternal, "generate redeem nonce: %v", rerr)
	}

	m.mu.Lock()
	pa.wrappedTicket = sealed
	pa.redeemNonce = redeemNonce
	pa.grantedLease = tk.LeaseID
	pa.grantedFence = tk.Fence
	pa.state = approvalApproved
	pa.State = "approved"
	snap := snapshotPending(pa)
	m.mu.Unlock()
	return snap, tk, nil
}

// RedeemStatus is returned to a polling or redeeming caller.
type RedeemStatus struct {
	Status        string `json:"status"` // "pending" | "ready" | "approved"
	RedeemNonce   []byte `json:"redeem_nonce,omitempty"`
	WrappedTicket []byte `json:"wrapped_ticket,omitempty"`
}

// Poll checks approval state using a strictly monotonic pollSeq and DH-bound
// pollProof. When approved, it returns Status="ready" plus a fresh post-approval
// RedeemNonce WITHOUT consuming the single-use ticket so neither a replayed nor
// a broker-withheld pending poll can burn ticket delivery (S2-08).
func (m *ApprovalManager) Poll(reqID string, callerEphPub []byte, pollSeq uint64, pollProof []byte) (RedeemStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	pa, ok := m.requests[reqID]
	if !ok {
		return RedeemStatus{}, envelope.New(envelope.CodeNotFound, "approval request %q not found", reqID)
	}
	if subtle.ConstantTimeCompare(callerEphPub, pa.offer.CallerEphPub) != 1 {
		return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "poll caller key does not match request %q", reqID)
	}
	if pollSeq == 0 || pollSeq <= pa.lastPollSeq {
		return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "replayed or non-monotonic poll sequence %d (last=%d) for request %q", pollSeq, pa.lastPollSeq, reqID)
	}
	wantProof, err := ComputePollProof(pa.sharedDH, pa.offer.RequestID, pa.offer.CallerEphPub, pa.offer.HostPub, pa.offer.HostEphPub, GrantDigest(pa.offer.Grant), pollSeq)
	if err != nil || !hmac.Equal(pollProof, wantProof) {
		return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "poll proof verification failed for request %q", reqID)
	}
	pa.lastPollSeq = pollSeq

	now := m.now()
	switch pa.state {
	case approvalPending, approvalCommitting:
		if m.isExpired(pa, now) {
			pa.state = approvalFailed
			pa.State = "expired"
			return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", reqID)
		}
		return RedeemStatus{Status: "pending"}, nil

	case approvalApproved:
		if m.isExpired(pa, now) {
			pa.wrappedTicket = nil
			pa.redeemNonce = nil
			pa.state = approvalFailed
			pa.State = "expired"
			return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired before redemption", reqID)
		}
		return RedeemStatus{
			Status:      "ready",
			RedeemNonce: append([]byte(nil), pa.redeemNonce...),
		}, nil

	case approvalRedeemed:
		return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q was already redeemed", reqID)

	default:
		return RedeemStatus{}, closedRequestErr(pa, reqID)
	}
}

// Redeem atomically delivers the wrapped ticket ONCE after verifying the
// caller's fresh post-approval challenge-response redeemProof bound to
// pa.redeemNonce and sharedDH. Concurrent redemptions race under m.mu so at
// most one succeeds; replays and expired/locked requests fail closed (spec §2.1, S2-08).
func (m *ApprovalManager) Redeem(reqID string, callerEphPub, redeemNonce, redeemProof []byte) (RedeemStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	pa, ok := m.requests[reqID]
	if !ok {
		return RedeemStatus{}, envelope.New(envelope.CodeNotFound, "approval request %q not found", reqID)
	}
	if subtle.ConstantTimeCompare(callerEphPub, pa.offer.CallerEphPub) != 1 {
		return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "redeem caller key does not match request %q", reqID)
	}
	now := m.now()
	switch pa.state {
	case approvalPending, approvalCommitting:
		if m.isExpired(pa, now) {
			pa.state = approvalFailed
			pa.State = "expired"
			return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", reqID)
		}
		return RedeemStatus{}, envelope.New(envelope.CodeLeaseNotApproved, "approval request %q has not been approved yet", reqID)

	case approvalApproved:
		if m.isExpired(pa, now) {
			pa.wrappedTicket = nil
			pa.redeemNonce = nil
			pa.state = approvalFailed
			pa.State = "expired"
			return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired before redemption", reqID)
		}
		if len(pa.redeemNonce) != 16 || subtle.ConstantTimeCompare(redeemNonce, pa.redeemNonce) != 1 {
			return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "redeem nonce mismatch for request %q", reqID)
		}
		wantProof, err := ComputeRedeemProof(pa.sharedDH, pa.offer.RequestID, pa.offer.CallerEphPub, pa.offer.HostPub, pa.offer.HostEphPub, GrantDigest(pa.offer.Grant), pa.redeemNonce)
		if err != nil || !hmac.Equal(redeemProof, wantProof) {
			return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "redeem proof verification failed for request %q", reqID)
		}
		// Atomic single-use transition: clear wrappedTicket and redeemNonce immediately.
		sealed := pa.wrappedTicket
		pa.wrappedTicket = nil
		pa.redeemNonce = nil
		pa.state = approvalRedeemed
		pa.State = "redeemed"
		return RedeemStatus{
			Status:        "approved",
			WrappedTicket: sealed,
		}, nil

	case approvalRedeemed:
		return RedeemStatus{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q was already redeemed", reqID)

	default:
		return RedeemStatus{}, closedRequestErr(pa, reqID)
	}
}

// closedRequestErr is what a caller's poll or redeem gets for a request that
// can no longer be approved: an owner's denial is lease_not_approved (exit 3,
// not retryable, envelope code table); expiry stays device_code_expired; a
// lockout or a failed grant stays approval_binding_failed.
func closedRequestErr(pa *PendingApproval, reqID string) error {
	switch pa.State {
	case "expired":
		return envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", reqID)
	case "denied":
		// Only the code changes on the wire for a denial; the message stays
		// the one every closed request had before.
		return envelope.New(envelope.CodeLeaseNotApproved, "approval request %q failed or was denied", reqID)
	}
	return envelope.New(envelope.CodeApprovalBindingFailed, "approval request %q failed or was denied", reqID)
}

// Deny explicitly rejects a pending approval request and returns the snapshot
// it denied, so the host can audit the decision.
func (m *ApprovalManager) Deny(reqID string) (PendingApproval, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	pa, ok := m.requests[reqID]
	if !ok {
		return PendingApproval{}, envelope.New(envelope.CodeNotFound, "approval request %q not found", reqID)
	}
	if pa.state != approvalPending {
		return PendingApproval{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q is no longer pending", reqID)
	}
	// A request past its deadline has already expired, whether or not anyone
	// observed it yet: it stays an expiry, never an owner's denial.
	if m.isExpired(pa, m.now()) {
		pa.state = approvalFailed
		pa.State = "expired"
		return PendingApproval{}, envelope.New(envelope.CodeDeviceCodeExpired, "approval request %q expired", reqID)
	}
	pa.state = approvalFailed
	pa.State = "denied"
	pa.wrappedTicket = nil
	return snapshotPending(pa), nil
}

func (m *ApprovalManager) pruneLocked(now time.Time) {
	nowWall := now.UTC().Round(0)
	for id, pa := range m.requests {
		if m.isExpired(pa, now) && pa.state == approvalPending {
			pa.state = approvalFailed
			pa.State = "expired"
		}
		if len(m.requests) >= MaxPendingApprovals && nowWall.Sub(pa.expiresWall) > 2*time.Minute {
			delete(m.requests, id)
		}
	}
}

func snapshotPending(pa *PendingApproval) PendingApproval {
	return PendingApproval{
		RequestID:    pa.RequestID,
		Prompt:       pa.Prompt,
		ExpiresAt:    pa.ExpiresAt,
		Attempts:     pa.Attempts,
		MaxAttempts:  pa.MaxAttempts,
		State:        pa.State,
		RequiresFull: pa.RequiresFull,
		RequestKeyFP: pa.RequestKeyFP,
		grantedLease: pa.grantedLease,
		grantedFence: pa.grantedFence,
	}
}

func appendBoolByte(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

func appendU32(b []byte, v uint32) []byte {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], v)
	return append(b, tmp[:]...)
}

func appendU64(b []byte, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	return append(b, tmp[:]...)
}

func appendLenBytes(b, v []byte) []byte {
	b = appendU32(b, uint32(len(v)))
	return append(b, v...)
}

func appendLenStr(b []byte, s string) []byte {
	b = appendU32(b, uint32(len(s)))
	return append(b, s...)
}
