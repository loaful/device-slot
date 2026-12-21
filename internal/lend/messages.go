package lend

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// ProtocolVersion is the v7 click-to-lend bootstrap + post-Accept signaling
	// wire protocol version (v1.0.0, ALPN device-slot-lend/7).
	ProtocolVersion = 7
	// RightsVersion is the versioned rights schema carried in Request, Grant, and Ticket.
	RightsVersion uint32 = tunnel.LendRightsVersion

	// Closed Deny reason enum values carried in Deny.Reason and error details
	// (v1.0.0 spec §2.3, §3).
	DenyReasonNoMatchingDevice       = "no_matching_device"
	DenyReasonVirtualDeviceExclusive = "virtual_device_exclusive"
	DenyReasonWDAUnavailable         = "wda_unavailable"

	// MinLeaseTTL and MaxLeaseTTL bound requested and granted lend durations (spec §6).
	MinLeaseTTL     = 10 * time.Second
	DefaultLeaseTTL = 15 * time.Minute
	MaxLeaseTTL     = 2 * time.Hour

	// MaxMessageBytes caps a single length-prefixed JSON bootstrap message inside TLS.
	MaxMessageBytes = 64 * 1024

	maxJSONDepth      = 16
	maxJSONObjectKeys = 256

	msgTypeRequest = "request"
	msgTypeGrant   = "grant"
	msgTypeDeny    = "deny"
	msgTypeAccept  = "accept"
)

// x25519ProbeKey is a fixed valid clamped X25519 private scalar used solely to
// check RFC 7748 ECDH usability (rejecting all low-order points before picker
// or Accept).
var x25519ProbeKey = mustX25519ProbeKey()

func mustX25519ProbeKey() *ecdh.PrivateKey {
	var scalar [32]byte
	scalar[0] = 9
	k, err := ecdh.X25519().NewPrivateKey(scalar[:])
	if err != nil {
		panic("lend: build x25519 probe key: " + err.Error())
	}
	return k
}

func validateUsableX25519PubKey(raw []byte, label string) error {
	if len(raw) != 32 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid %s x25519 key length", label)
	}
	pub, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid %s x25519 key", label)
	}
	if _, err := x25519ProbeKey.ECDH(pub); err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "unusable low-order %s x25519 key", label)
	}
	return nil
}

// Rights is the explicit closed set of lend capabilities an unenrolled Caller
// can ask for and a Provider can grant (spec §6). Empty or unknown never maps
// to full access.
type Rights string

const (
	RightsInfo     Rights = Rights(tunnel.LendRightsInfo)
	RightsView     Rights = Rights(tunnel.LendRightsView)
	RightsInteract Rights = Rights(tunnel.LendRightsInteract)
	RightsDebug    Rights = Rights(tunnel.LendRightsDebug)
)

// Valid reports whether r is an explicit supported lend right.
//
//go:noinline
func (r Rights) Valid() bool {
	switch r {
	case RightsInfo, RightsView, RightsInteract, RightsDebug:
		return true
	default:
		return false
	}
}

// AllowsScreen reports whether r grants host-managed screen streaming.
func (r Rights) AllowsScreen() bool {
	return r == RightsView || r == RightsInteract || r == RightsDebug
}

// AllowsADB reports whether r grants an ADB smart-socket adapter (info or debug).
func (r Rights) AllowsADB() bool {
	return r == RightsInfo || r == RightsDebug
}

// IsSubsetOf reports whether granting r stays within the rights the Caller asked for
// under the v0.5.0 spec §3.3 partial order (info ⊂ debug; view ⊂ interact ⊂ debug;
// info is incomparable with view/interact).
func (r Rights) IsSubsetOf(requested Rights) bool {
	if !r.Valid() || !requested.Valid() {
		return false
	}
	if r == requested {
		return true
	}
	switch requested {
	case RightsDebug:
		return true
	case RightsInteract:
		return r == RightsView
	default:
		return false
	}
}

// PlatformFilter is the Caller's closed platform filter in Request (v1.0.0
// spec §1.4).
type PlatformFilter string

const (
	PlatformFilterAll     PlatformFilter = "all"
	PlatformFilterAndroid PlatformFilter = "android"
	PlatformFilterIOS     PlatformFilter = "ios"
)

// Valid reports whether f is in the closed platform filter set.
func (f PlatformFilter) Valid() bool {
	switch f {
	case PlatformFilterAll, PlatformFilterAndroid, PlatformFilterIOS:
		return true
	default:
		return false
	}
}

// ParsePlatformFilter parses a CLI --platform filter value. Empty defaults to all.
func ParsePlatformFilter(raw string) (PlatformFilter, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return PlatformFilterAll, nil
	}
	f := PlatformFilter(s)
	if !f.Valid() {
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported --platform %q (must be all, android, or ios)", raw)
	}
	return f, nil
}

// Matches reports whether platform (android|ios) satisfies filter f.
func (f PlatformFilter) Matches(platform string) bool {
	if !tunnel.ValidPlatform(platform) {
		return false
	}
	switch f {
	case PlatformFilterAll:
		return true
	case PlatformFilterAndroid:
		return platform == tunnel.PlatformAndroid
	case PlatformFilterIOS:
		return platform == tunnel.PlatformIOS
	default:
		return false
	}
}

// KindFilter is the Caller's closed device-kind class filter in Request
// (v1.0.0 spec §1.2, §1.4). simulator matches both Android emulators and iOS
// simulators.
type KindFilter string

const (
	KindFilterAny       KindFilter = "any"
	KindFilterPhysical  KindFilter = "physical"
	KindFilterSimulator KindFilter = "simulator"
)

// Valid reports whether f is in the closed kind filter set.
func (f KindFilter) Valid() bool {
	switch f {
	case KindFilterAny, KindFilterPhysical, KindFilterSimulator:
		return true
	default:
		return false
	}
}

// ParseKindFilter parses a CLI --kind filter value. Empty defaults to any.
func ParseKindFilter(raw string) (KindFilter, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return KindFilterAny, nil
	}
	f := KindFilter(s)
	if !f.Valid() {
		return "", envelope.New(envelope.CodeInvalidInput, "unsupported --kind %q (must be any, physical, or simulator)", raw)
	}
	return f, nil
}

// Matches reports whether wire deviceKind (physical|emulator|simulator)
// satisfies class filter f.
func (f KindFilter) Matches(deviceKind string) bool {
	if !tunnel.ValidDeviceKind(deviceKind) {
		return false
	}
	switch f {
	case KindFilterAny:
		return true
	case KindFilterPhysical:
		return deviceKind == tunnel.DeviceKindPhysical
	case KindFilterSimulator:
		return deviceKind == tunnel.DeviceKindEmulator || deviceKind == tunnel.DeviceKindSimulator
	default:
		return false
	}
}

// IsClosedDenyReason reports whether reason is one of the three spec §2.3
// structured Deny reason enum values.
func IsClosedDenyReason(reason string) bool {
	switch reason {
	case DenyReasonNoMatchingDevice, DenyReasonVirtualDeviceExclusive, DenyReasonWDAUnavailable:
		return true
	default:
		return false
	}
}

// validateWireDeny strictly validates a (Code, Reason) pair on a lend/7 wire
// Deny frame and returns its normalized wire fields plus a locally authored
// envelope error (never echoing peer-supplied text). Any unrecognized code,
// free-text reason, or mismatched (Code, Reason) pair fails closed.
func validateWireDeny(code envelope.Code, reason string) (wireCode envelope.Code, wireReason string, localErr error, ok bool) {
	switch code {
	case "", envelope.CodeLeaseNotApproved:
		if reason != "" {
			return "", "", nil, false
		}
		return envelope.CodeLeaseNotApproved, "", envelope.New(envelope.CodeLeaseNotApproved, "device owner denied the lend request"), true
	case envelope.CodeResourceLocked:
		if reason != DenyReasonVirtualDeviceExclusive {
			return "", "", nil, false
		}
		return envelope.CodeResourceLocked, DenyReasonVirtualDeviceExclusive, VirtualMutexError(), true
	case envelope.CodeCapabilityUnsupported:
		switch reason {
		case "":
			return envelope.CodeCapabilityUnsupported, "", envelope.New(envelope.CodeCapabilityUnsupported, "requested transport or capability is unsupported by host policy"), true
		case DenyReasonWDAUnavailable:
			return envelope.CodeCapabilityUnsupported, DenyReasonWDAUnavailable, WDAUnavailableError(), true
		default:
			return "", "", nil, false
		}
	case envelope.CodeNotFound:
		if reason != DenyReasonNoMatchingDevice {
			return "", "", nil, false
		}
		return envelope.CodeNotFound, DenyReasonNoMatchingDevice, NoMatchingDeviceError(), true
	default:
		return "", "", nil, false
	}
}

// RedactedDeviceID returns the non-secret device identifier persisted to
// history.jsonl and audit.jsonl (v1.0.0 spec §2.4): Android keeps its serial
// unchanged; iOS hashes its raw UDID into a stable 16-hex fingerprint so raw
// UDIDs never land in logs or history.
func RedactedDeviceID(platform, serial string) string {
	if platform == tunnel.PlatformIOS && serial != "" {
		return "ios-" + tunnel.KeyFingerprint([]byte("ios-udid\x00"+serial))
	}
	return serial
}

// AllowsIOS reports whether r grants an iOS CLI/info socket (info or debug).
func (r Rights) AllowsIOS() bool {
	return r == RightsInfo || r == RightsDebug
}

// AllowsDeviceProps reports whether r may expose fixed read-only device
// properties in the ticket (info or debug, never view or interact).
func (r Rights) AllowsDeviceProps() bool {
	return r == RightsInfo || r == RightsDebug
}

// CapabilitiesFor returns the host-enforced tunnel.Capabilities for r on
// platform under the shared_uid ceiling and the v1.0.0 spec §2.3 validity
// table. For iOS devices without WDA eligibility, view/interact or any request
// with requireScreen=true fails with WDAUnavailableError(); debug with
// requireScreen=false degrades to CLI-only (full profile, no screen).
func (r Rights) CapabilitiesFor(platform string, wdaEligible bool, requireScreen bool) (tunnel.Capabilities, error) {
	if !tunnel.ValidPlatform(platform) {
		return tunnel.Capabilities{}, envelope.New(envelope.CodeInvalidInput, "unsupported platform")
	}
	base := tunnel.Capabilities{
		AllowForward:        false,
		AllowReverse:        false,
		AllowChromeDevTools: false,
		DenyDevTools:        true,
		NonRenewable:        true,
	}
	switch r {
	case RightsInfo:
		if requireScreen {
			return tunnel.Capabilities{}, envelope.New(envelope.CodeInvalidInput, "info rights cannot satisfy require_screen")
		}
		base.Profile = tunnel.ProfileInfo
		return base, nil
	case RightsView:
		if platform == tunnel.PlatformIOS && !wdaEligible {
			return tunnel.Capabilities{}, WDAUnavailableError()
		}
		base.Profile = tunnel.ProfileScreen
		base.AllowScreen = true
		base.AllowScreenInput = false
		return base, nil
	case RightsInteract:
		if platform == tunnel.PlatformIOS && !wdaEligible {
			return tunnel.Capabilities{}, WDAUnavailableError()
		}
		base.Profile = tunnel.ProfileScreen
		base.AllowScreen = true
		base.AllowScreenInput = true
		return base, nil
	case RightsDebug:
		base.Profile = tunnel.ProfileFull
		if platform == tunnel.PlatformIOS && !wdaEligible {
			if requireScreen {
				return tunnel.Capabilities{}, WDAUnavailableError()
			}
			// CLI-only iOS debug (cap/info + cap/ios, no cap/screen).
			base.AllowScreen = false
			base.AllowScreenInput = false
			return base, nil
		}
		base.AllowScreen = true
		base.AllowScreenInput = true
		return base, nil
	default:
		return tunnel.Capabilities{}, envelope.New(envelope.CodeInvalidInput, "unknown lend rights %q", r)
	}
}

// Capabilities returns the Android host-enforced tunnel.Capabilities for r
// under the shared_uid ceiling.
func (r Rights) Capabilities() (tunnel.Capabilities, error) {
	return r.CapabilitiesFor(tunnel.PlatformAndroid, true, false)
}

// Request is the Caller's first authenticated application message inside the
// mutually pinned TLS 1.3 bootstrap (spec §3). The Provider opens its picker
// only after reading and verifying every binding of Request.
type Request struct {
	Type               string         `json:"type"`
	Version            int            `json:"v"`
	RID                string         `json:"rid"`
	BrokerID           string         `json:"broker_id"`
	CallerPub          []byte         `json:"caller_pub"`
	RecipientPub       []byte         `json:"recipient_pub"`
	CallerDataPub      []byte         `json:"caller_data_pub"`
	RightsVersion      uint32         `json:"rights_v"`
	Rights             Rights         `json:"rights"`
	Platform           PlatformFilter `json:"platform"`
	Kind               KindFilter     `json:"kind"`
	RequireScreen      bool           `json:"require_screen"`
	TTLSec             int            `json:"ttl_sec"`
	Transport          TransportMode  `json:"transport"`
	STUN               bool           `json:"stun"`
	AdvisoryCommand    string         `json:"advisory_command,omitempty"`
	OfferExpiresAtUnix int64          `json:"offer_expires_at"`
}

// Validate checks every structural invariant of Request.
func (r Request) Validate() error {
	return r.validate(msgTypeRequest)
}

// validate checks every structural invariant of Request carried under
// message type wantType (a lend request, or the Request inside a claim).
func (r Request) validate(wantType string) error {
	if r.Type != wantType {
		return envelope.New(envelope.CodeApprovalBindingFailed, "expected lend request message")
	}
	if r.Version != ProtocolVersion {
		return envelope.New(envelope.CodeApprovalBindingFailed, "unsupported lend request version %d", r.Version)
	}
	if !v2RIDRe.MatchString(r.RID) {
		return envelope.New(envelope.CodeInvalidInput, "invalid lend request rid")
	}
	canonBroker, err := NormalizeBrokerURL(r.BrokerID)
	if err != nil || canonBroker != r.BrokerID {
		return envelope.New(envelope.CodeInvalidInput, "invalid lend request broker_id")
	}
	if len(r.CallerPub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid caller public key in lend request")
	}
	if len(r.RecipientPub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid recipient public key in lend request")
	}
	if err := validateUsableX25519PubKey(r.CallerDataPub, "caller data"); err != nil {
		return err
	}
	if r.RightsVersion != RightsVersion {
		return envelope.New(envelope.CodeInvalidInput, "unsupported lend rights version %d", r.RightsVersion)
	}
	if !r.Rights.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "unknown lend rights")
	}
	if !r.Platform.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "lend request invalid platform")
	}
	if !r.Kind.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "lend request invalid kind")
	}
	if (r.Rights == RightsView || r.Rights == RightsInteract) && !r.RequireScreen {
		return envelope.New(envelope.CodeInvalidInput, "lend request view/interact requires require_screen")
	}
	if r.Rights == RightsInfo && r.RequireScreen {
		return envelope.New(envelope.CodeInvalidInput, "lend request info forbids require_screen")
	}
	if r.TTLSec < int(MinLeaseTTL/time.Second) || r.TTLSec > int(MaxLeaseTTL/time.Second) {
		return envelope.New(envelope.CodeInvalidInput, "lend request ttl_sec %d outside [%d, %d]", r.TTLSec, int(MinLeaseTTL/time.Second), int(MaxLeaseTTL/time.Second))
	}
	if !r.Transport.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "lend request invalid transport")
	}
	if r.AdvisoryCommand != "" {
		if why := sanitize.CheckSingleLine(r.AdvisoryCommand, 512); why != "" {
			return envelope.New(envelope.CodeInvalidInput, "lend request advisory_command %s", why)
		}
	}
	if r.OfferExpiresAtUnix <= 0 {
		return envelope.New(envelope.CodeInvalidInput, "lend request offer_expires_at must be positive")
	}
	return nil
}

// ValidateAgainstInvitation verifies that every binding in Request matches the
// Provider's parsed Invitation and both wall-clock deadline bounds (spec §3).
func (r Request) ValidateAgainstInvitation(inv Invitation, now time.Time) error {
	if err := r.Validate(); err != nil {
		return err
	}
	if r.RID != inv.RID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend request rid does not match invitation")
	}
	if r.BrokerID != inv.BrokerURL {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend request broker_id does not match invitation")
	}
	if subtle.ConstantTimeCompare(r.CallerPub, inv.CallerPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend request caller key C does not match invitation")
	}
	pPub, _, err := inv.RecipientKey()
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(r.RecipientPub, pPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend request recipient key P does not match invitation")
	}
	if r.OfferExpiresAtUnix != inv.ExpiresAtUnix {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend request offer_expires_at does not match invitation")
	}
	return ValidateProviderClock(r.OfferExpiresAtUnix, now)
}

// CanonicalRequestHash returns the versioned deterministic SHA-256 commitment
// over every field of Request.
func CanonicalRequestHash(req Request) ([]byte, error) {
	return canonicalRequestHash(req, msgTypeRequest)
}

func canonicalRequestHash(req Request, wantType string) ([]byte, error) {
	if err := req.validate(wantType); err != nil {
		return nil, err
	}
	var b []byte
	b = append(b, "device-slot-lend-request-v7\x00"...)
	b = appendU32(b, uint32(req.Version))
	b = appendLenStr(b, req.RID)
	b = appendLenStr(b, req.BrokerID)
	b = appendLenBytes(b, req.CallerPub)
	b = appendLenBytes(b, req.RecipientPub)
	b = appendLenBytes(b, req.CallerDataPub)
	b = appendU32(b, req.RightsVersion)
	b = appendLenStr(b, string(req.Rights))
	b = appendLenStr(b, string(req.Platform))
	b = appendLenStr(b, string(req.Kind))
	b = appendBool(b, req.RequireScreen)
	b = appendU64(b, uint64(req.TTLSec))
	b = appendLenStr(b, string(req.Transport))
	b = appendBool(b, req.STUN)
	b = appendLenStr(b, req.AdvisoryCommand)
	b = appendU64(b, uint64(req.OfferExpiresAtUnix))
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// GrantDigestParams holds every value bound into a lend ticket's GrantDigest
// (Goal 01 BOUNDARIES, spec §3).
type GrantDigestParams struct {
	RequestHash        []byte
	RID                string
	BrokerID           string
	CallerPub          []byte // C
	RecipientPub       []byte // P
	CallerDataPub      []byte // Xc.pub
	HostDataPub        []byte // Xh.pub
	HostPubKey         []byte // H
	Platform           string // android | ios
	DeviceKind         string // physical | emulator | simulator
	Serial             string
	TransportID        uint64
	RightsVersion      uint32
	Rights             Rights
	AllowScreen        bool
	AllowScreenInput   bool
	LeaseID            string
	Fence              uint64
	IssuedAtUnix       int64
	ExpiresAtUnix      int64
	DataRouteID        string
	EffectiveTransport TransportMode
	EffectiveSTUN      bool
}

//go:noinline
func validateGrantDigestCommon(p GrantDigestParams, share bool) error {
	if !v2RIDRe.MatchString(p.RID) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires valid rid")
	}
	if canon, err := NormalizeBrokerURL(p.BrokerID); err != nil || canon != p.BrokerID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires canonical broker_id")
	}
	if len(p.CallerPub) != ed25519.PublicKeySize || len(p.HostPubKey) != ed25519.PublicKeySize || (!share && len(p.RecipientPub) != ed25519.PublicKeySize) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires 32-byte ed25519 keys")
	}
	if err := validateUsableX25519PubKey(p.CallerDataPub, "caller data"); err != nil {
		return err
	}
	if err := validateUsableX25519PubKey(p.HostDataPub, "host data"); err != nil {
		return err
	}
	if sanitize.Check(sanitize.ID, p.Serial) != "" || sanitize.Check(sanitize.ID, p.LeaseID) != "" {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires valid serial and lease_id")
	}
	if !tunnel.ValidPlatformDeviceKind(p.Platform, p.DeviceKind) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires valid platform and device_kind")
	}
	if p.RightsVersion != RightsVersion || (!share && !p.Rights.Valid()) || (share && !p.Rights.ValidForShare()) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires valid versioned rights")
	}
	if p.Fence == 0 || p.ExpiresAtUnix <= 0 || (share && (p.TransportID == 0 || p.IssuedAtUnix <= 0 || p.ExpiresAtUnix <= p.IssuedAtUnix)) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires positive fence and deadline")
	}
	if sanitize.Check(sanitize.ID, p.DataRouteID) != "" || p.DataRouteID == p.RID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires fresh opaque data_route_id")
	}
	if !p.EffectiveTransport.Valid() {
		return envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires valid effective_transport")
	}
	return nil
}

// ComputeGrantDigest computes the deterministic SHA-256 commitment carried in
// Grant.Ticket.GrantDigest and echoed in Caller's Accept(grant_digest).
func ComputeGrantDigest(p GrantDigestParams) ([]byte, error) {
	return computeGrantDigest(p, false)
}

//go:noinline
func computeGrantDigest(p GrantDigestParams, share bool) ([]byte, error) {
	if !share && len(p.RequestHash) != sha256.Size {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "grant digest requires 32-byte request hash")
	}
	if err := validateGrantDigestCommon(p, share); err != nil {
		return nil, err
	}

	var b []byte
	if share {
		b = append(b, "device-slot-share-grant-v2\x00"...)
	} else {
		b = append(b, "device-slot-lend-grant-v7\x00"...)
		b = appendLenBytes(b, p.RequestHash)
	}
	b = appendLenStr(b, p.RID)
	b = appendLenStr(b, p.BrokerID)
	b = appendLenBytes(b, p.CallerPub)
	if !share {
		b = appendLenBytes(b, p.RecipientPub)
	}
	b = appendLenBytes(b, p.CallerDataPub)
	b = appendLenBytes(b, p.HostDataPub)
	b = appendLenBytes(b, p.HostPubKey)
	b = appendLenStr(b, p.Platform)
	b = appendLenStr(b, p.DeviceKind)
	b = appendLenStr(b, p.Serial)
	if share {
		b = appendU64(b, p.TransportID)
	}
	b = appendU32(b, p.RightsVersion)
	b = appendLenStr(b, string(p.Rights))
	b = appendBool(b, p.AllowScreen)
	b = appendBool(b, p.AllowScreenInput)
	b = appendLenStr(b, p.LeaseID)
	b = appendU64(b, p.Fence)
	if share {
		b = appendU64(b, uint64(p.IssuedAtUnix))
	}
	b = appendU64(b, uint64(p.ExpiresAtUnix))
	b = appendLenStr(b, p.DataRouteID)
	b = appendLenStr(b, string(p.EffectiveTransport))
	b = appendBool(b, p.EffectiveSTUN)
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// Grant is the Provider's approval payload inside the mutually pinned TLS 1.3
// bootstrap: ephemeral host signing key H, a host-signed ticket committing to
// GrantDigest, and a fresh opaque /v1/data route id.
type Grant struct {
	Type               string         `json:"type"`
	Version            int            `json:"v"`
	RID                string         `json:"rid"`
	BrokerID           string         `json:"broker_id"`
	HostPubKey         []byte         `json:"host_pub"`
	Ticket             *tunnel.Ticket `json:"ticket"`
	DataRouteID        string         `json:"data_route_id"`
	EffectiveTransport TransportMode  `json:"effective_transport"`
	EffectiveSTUN      bool           `json:"effective_stun"`
}

// Deny is the Provider's explicit authenticated refusal inside TLS 1.3.
type Deny struct {
	Type    string        `json:"type"`
	Version int           `json:"v"`
	RID     string        `json:"rid"`
	Code    envelope.Code `json:"code,omitempty"`
	Reason  string        `json:"reason,omitempty"`
}

// Accept is the Caller's authenticated commitment after verifying Grant.
// Bulk data flows only after the Provider receives a timely, matching Accept.
type Accept struct {
	Type        string `json:"type"`
	Version     int    `json:"v"`
	RID         string `json:"rid"`
	GrantDigest []byte `json:"grant_digest"`
}

// GrantSpec specifies host-chosen lease parameters when building a signed Grant.
type GrantSpec struct {
	HostID         string
	Platform       string                 // android (default when empty) | ios
	DeviceKind     string                 // physical | emulator | simulator
	WDAEligibility hostcap.WDAEligibility // iOS pre-Grant eligibility enum; empty for Android
	Slot           string
	Serial         string
	Executor       string
	LeaseID        string
	Fence          uint64
	Rights         Rights // must be a subset of Request.Rights
	TTL            time.Duration
	IssuedAt       time.Time
	DataRouteID    string        // optional; generated randomly when empty
	OwnerTransport TransportMode // optional; defaults to TransportAuto
	OwnerSTUN      *bool         // optional; defaults to true
	DeviceProps    map[string]string
}

func resolveGrantPlatformKind(platform, kind, serial string) (string, string, error) {
	if platform == "" {
		platform = tunnel.PlatformAndroid
	}
	if !tunnel.ValidPlatform(platform) {
		return "", "", envelope.New(envelope.CodeInvalidInput, "unsupported grant platform")
	}
	if kind == "" && platform == tunnel.PlatformAndroid {
		if strings.HasPrefix(serial, "emulator-") {
			kind = tunnel.DeviceKindEmulator
		} else {
			kind = tunnel.DeviceKindPhysical
		}
	}
	if !tunnel.ValidPlatformDeviceKind(platform, kind) {
		return "", "", envelope.New(envelope.CodeInvalidInput, "invalid grant platform/device_kind pair")
	}
	return platform, kind, nil
}

// BuildSignedGrant mints fresh per-lend host signing key H and tunnel key Xh,
// computes GrantDigest, signs the tunnel.Ticket with H, and returns the Grant
// along with (Hsk, Xh) kept strictly in host memory.
func BuildSignedGrant(req Request, spec GrantSpec) (*Grant, ed25519.PrivateKey, *ecdh.PrivateKey, error) {
	reqHash, err := CanonicalRequestHash(req)
	if err != nil {
		return nil, nil, nil, err
	}
	return buildSignedGrant(req, reqHash, spec)
}

// buildSignedGrant signs a Grant for the already validated req whose
// purpose-bound commitment is reqHash.
func buildSignedGrant(req Request, reqHash []byte, spec GrantSpec) (*Grant, ed25519.PrivateKey, *ecdh.PrivateKey, error) {
	if !spec.Rights.IsSubsetOf(req.Rights) {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "granted rights %q exceed requested rights %q", spec.Rights, req.Rights)
	}
	if spec.TTL < MinLeaseTTL || spec.TTL > MaxLeaseTTL || spec.TTL > time.Duration(req.TTLSec)*time.Second {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "granted ttl %s exceeds requested ttl %ds", spec.TTL, req.TTLSec)
	}
	platform, deviceKind, err := resolveGrantPlatformKind(spec.Platform, spec.DeviceKind, spec.Serial)
	if err != nil {
		return nil, nil, nil, err
	}
	if !req.Platform.Matches(platform) {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "granted platform does not match requested platform filter")
	}
	if !req.Kind.Matches(deviceKind) {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "granted device_kind does not match requested kind filter")
	}
	if platform == tunnel.PlatformIOS && spec.WDAEligibility != "" && !hostcap.ValidWDAEligibility(spec.WDAEligibility) {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "invalid iOS WDA eligibility value")
	}
	wdaEligible := platform == tunnel.PlatformAndroid || spec.WDAEligibility == hostcap.WDAEligible
	effTransport, err := IntersectTransport(req.Transport, spec.OwnerTransport)
	if err != nil {
		return nil, nil, nil, err
	}
	ownerSTUN := true
	if spec.OwnerSTUN != nil {
		ownerSTUN = *spec.OwnerSTUN
	}
	effSTUN := IntersectSTUN(req.STUN, ownerSTUN)
	caps, err := spec.Rights.CapabilitiesFor(platform, wdaEligible, req.RequireScreen)
	if err != nil {
		return nil, nil, nil, err
	}
	now := spec.IssuedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	issuedUnix := now.UTC().Unix()
	ttlSec := int64(spec.TTL / time.Second)
	expiresUnix := issuedUnix + ttlSec
	if expiresUnix <= issuedUnix {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "grant deadline must be after issued_at")
	}

	hostPub, hostPriv, hostEphPriv, dataRouteID, err := mintHostGrantKeys(spec.DataRouteID)
	if err != nil {
		return nil, nil, nil, err
	}

	hostID := spec.HostID
	if hostID == "" {
		hostID = "lend-" + tunnel.KeyFingerprint(hostPub)
	}
	slot := spec.Slot
	if slot == "" {
		slot = spec.Serial
	}
	executor := spec.Executor
	if executor == "" {
		executor = "lend-remote"
	}

	digest, err := ComputeGrantDigest(GrantDigestParams{
		RequestHash:        reqHash,
		RID:                req.RID,
		BrokerID:           req.BrokerID,
		CallerPub:          req.CallerPub,
		RecipientPub:       req.RecipientPub,
		CallerDataPub:      req.CallerDataPub,
		HostDataPub:        hostEphPriv.PublicKey().Bytes(),
		HostPubKey:         hostPub,
		Platform:           platform,
		DeviceKind:         deviceKind,
		Serial:             spec.Serial,
		RightsVersion:      RightsVersion,
		Rights:             spec.Rights,
		AllowScreen:        caps.AllowScreen,
		AllowScreenInput:   caps.AllowScreenInput,
		LeaseID:            spec.LeaseID,
		Fence:              spec.Fence,
		ExpiresAtUnix:      expiresUnix,
		DataRouteID:        dataRouteID,
		EffectiveTransport: effTransport,
		EffectiveSTUN:      effSTUN,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	return signTicketGrant(msgTypeGrant, req.RID, req.BrokerID, hostID, platform, deviceKind, slot, spec.Serial, executor, spec.LeaseID, spec.Fence, spec.Rights, caps, hostPub, hostPriv, hostEphPriv, req.CallerPub, req.CallerDataPub, digest, issuedUnix, expiresUnix, 0, dataRouteID, effTransport, effSTUN, spec.DeviceProps)
}

//go:noinline
func signTicketGrant(
	msgType, rid, brokerID, hostID, platform, deviceKind, slot, serial, executor, leaseID string,
	fence uint64, rights Rights, caps tunnel.Capabilities,
	hostPub ed25519.PublicKey, hostPriv ed25519.PrivateKey, hostEphPriv *ecdh.PrivateKey,
	callerIDPub, callerDataPub, digest []byte, issuedUnix, expiresUnix int64, transportID uint64,
	dataRouteID string, effTransport TransportMode, effSTUN bool, deviceProps map[string]string,
) (*Grant, ed25519.PrivateKey, *ecdh.PrivateKey, error) {
	tk := &tunnel.Ticket{
		Platform:      platform,
		DeviceKind:    deviceKind,
		LeaseID:       leaseID,
		HostID:        hostID,
		Slot:          slot,
		Serial:        serial,
		Fence:         fence,
		Diskless:      true,
		CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
		Executor:      executor,
		TrustMode:     "shared_uid",
		Capabilities:  caps,
		HostPubKey:    hostPub,
		HostEphPubKey: hostEphPriv.PublicKey().Bytes(),
		CallerPubKey:  append([]byte(nil), callerDataPub...),
		CallerIDPub:   append([]byte(nil), callerIDPub...),
		PathPolicy:    string(effTransport),
		GrantDigest:   digest,
		IssuedAtUnix:  issuedUnix,
		ExpiresAtUnix: expiresUnix,
		TransportID:   transportID,
		RightsVersion: RightsVersion,
		Rights:        string(rights),
		DeviceProps:   deviceProps,
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		return nil, nil, nil, err
	}
	return &Grant{
		Type:               msgType,
		Version:            ProtocolVersion,
		RID:                rid,
		BrokerID:           brokerID,
		HostPubKey:         hostPub,
		Ticket:             tk,
		DataRouteID:        dataRouteID,
		EffectiveTransport: effTransport,
		EffectiveSTUN:      effSTUN,
	}, hostPriv, hostEphPriv, nil
}

//go:noinline
func mintHostGrantKeys(explicitRouteID string) (ed25519.PublicKey, ed25519.PrivateKey, *ecdh.PrivateKey, string, error) {
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return nil, nil, nil, "", err
	}
	hostEphPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return nil, nil, nil, "", err
	}
	dataRouteID := explicitRouteID
	if dataRouteID == "" {
		var buf [16]byte
		if _, err := io.ReadFull(rand.Reader, buf[:]); err != nil {
			return nil, nil, nil, "", envelope.New(envelope.CodeInternal, "generate data route id: %v", err)
		}
		dataRouteID = "dr-" + hex.EncodeToString(buf[:])
	}
	return hostPub, hostPriv, hostEphPriv, dataRouteID, nil
}

//go:noinline
func verifyGrantTicketCommon(grant *Grant, wantType string, callerDataPub []byte, reqTransport TransportMode, now time.Time) (*tunnel.Ticket, error) {
	if grant == nil || grant.Type != wantType || grant.Version != ProtocolVersion {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid grant envelope")
	}
	if len(grant.HostPubKey) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid host public key H in grant")
	}
	if sanitize.Check(sanitize.ID, grant.DataRouteID) != "" || grant.DataRouteID == grant.RID {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid or non-fresh data_route_id in grant")
	}
	if !grant.EffectiveTransport.Valid() {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid effective_transport in grant")
	}
	if reqTransport != "" && reqTransport != TransportAuto && grant.EffectiveTransport != reqTransport {
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "grant effective_transport conflicts with requested transport")
	}
	if grant.Ticket == nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "grant missing ticket")
	}
	if err := tunnel.VerifyTicket(grant.Ticket, ed25519.PublicKey(grant.HostPubKey), now); err != nil {
		return nil, err
	}
	tk := grant.Ticket
	if !tk.Diskless || tk.CallerLabel != tunnel.UnverifiedRemoteCallerLabel {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "ticket is not bound as an unverified remote grant")
	}
	if subtle.ConstantTimeCompare(tk.CallerPubKey, callerDataPub) != 1 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "ticket caller data key Xc mismatch")
	}
	if err := validateUsableX25519PubKey(tk.HostEphPubKey, "host data"); err != nil {
		return nil, err
	}
	if tk.IssuedAtUnix <= 0 || tk.ExpiresAtUnix <= tk.IssuedAtUnix {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid ticket lifetime")
	}
	if !now.IsZero() && tk.IssuedAtUnix > now.Unix()+int64(ProviderClockSkew/time.Second) {
		return nil, envelope.New(envelope.CodeTicketInvalid, "ticket issued_at is too far in the future")
	}
	return tk, nil
}

// VerifyGrant validates every cryptographic and policy binding of Grant against
// the Caller's original Request before sending Accept (Goal 01 BOUNDARIES, spec §3).
func VerifyGrant(grant *Grant, req Request, now time.Time) error {
	reqHash, err := CanonicalRequestHash(req)
	if err != nil {
		return err
	}
	return verifyGrant(grant, req, reqHash, now)
}

// verifyGrant checks grant against the validated req whose purpose-bound
// commitment is reqHash.
func verifyGrant(grant *Grant, req Request, reqHash []byte, now time.Time) error {
	tk, err := verifyGrantTicketCommon(grant, msgTypeGrant, req.CallerDataPub, req.Transport, now)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(tk.CallerIDPub, req.CallerPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket caller identity C mismatch")
	}
	if grant.RID != req.RID || grant.BrokerID != req.BrokerID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend grant rid or broker_id mismatch")
	}
	if !req.STUN && grant.EffectiveSTUN {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend grant enabled effective_stun despite caller disabling stun")
	}
	if tk.RightsVersion != req.RightsVersion {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket rights version %d does not match request %d", tk.RightsVersion, req.RightsVersion)
	}
	grantedRights := Rights(tk.Rights)
	if !grantedRights.IsSubsetOf(req.Rights) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket rights %q are not a subset of requested %q", grantedRights, req.Rights)
	}
	if !req.Platform.Matches(tk.Platform) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend grant platform does not match requested platform filter")
	}
	if !req.Kind.Matches(tk.DeviceKind) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend grant device_kind does not match requested kind filter")
	}
	if req.RequireScreen && (!tk.Capabilities.AllowScreen || !tk.Grants(tunnel.CapScreen)) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend grant omits screen capability despite require_screen")
	}
	if tk.ExpiresAtUnix-tk.IssuedAtUnix > int64(req.TTLSec) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket TTL exceeds requested TTL")
	}
	if !now.IsZero() {
		maxAbsExp := now.Unix() + int64(req.TTLSec) + int64(ProviderClockSkew/time.Second)
		if tk.ExpiresAtUnix > maxAbsExp {
			return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket absolute deadline exceeds requested TTL bound")
		}
	}

	wantDigest, err := ComputeGrantDigest(GrantDigestParams{
		RequestHash:        reqHash,
		RID:                req.RID,
		BrokerID:           req.BrokerID,
		CallerPub:          req.CallerPub,
		RecipientPub:       req.RecipientPub,
		CallerDataPub:      req.CallerDataPub,
		HostDataPub:        tk.HostEphPubKey,
		HostPubKey:         grant.HostPubKey,
		Platform:           tk.Platform,
		DeviceKind:         tk.DeviceKind,
		Serial:             tk.Serial,
		RightsVersion:      tk.RightsVersion,
		Rights:             grantedRights,
		AllowScreen:        tk.Capabilities.AllowScreen,
		AllowScreenInput:   tk.Capabilities.AllowScreenInput,
		LeaseID:            tk.LeaseID,
		Fence:              tk.Fence,
		ExpiresAtUnix:      tk.ExpiresAtUnix,
		DataRouteID:        grant.DataRouteID,
		EffectiveTransport: grant.EffectiveTransport,
		EffectiveSTUN:      grant.EffectiveSTUN,
	})
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(tk.GrantDigest, wantDigest) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend ticket grant_digest mismatch")
	}
	return nil
}

func writeBootstrapFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "marshal bootstrap message: %v", err)
	}
	if len(raw) == 0 || len(raw) > MaxMessageBytes {
		return envelope.New(envelope.CodeInvalidInput, "bootstrap message size %d out of bounds", len(raw))
	}
	buf := make([]byte, 4+len(raw))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(raw)))
	copy(buf[4:], raw)
	_, err = w.Write(buf)
	return err
}

func readBootstrapRaw(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || int(n) > MaxMessageBytes {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap message length %d out of bounds", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func checkNoDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid bootstrap JSON")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap JSON message must be an object")
	}
	if err := walkJSONObject(dec, 1); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "trailing data in bootstrap JSON")
	}
	return nil
}

func walkJSONObject(dec *json.Decoder, depth int) error {
	if depth > maxJSONDepth {
		return envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap JSON exceeds maximum nesting depth")
	}
	var seen []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return envelope.New(envelope.CodeApprovalBindingFailed, "invalid bootstrap JSON key")
		}
		key, ok := tok.(string)
		if !ok {
			return envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap JSON object key must be a string")
		}
		if len(seen) >= maxJSONObjectKeys {
			return envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap JSON object exceeds maximum key count")
		}
		for _, prev := range seen {
			if strings.EqualFold(prev, key) {
				return envelope.New(envelope.CodeApprovalBindingFailed, "duplicate JSON key in bootstrap message")
			}
		}
		seen = append(seen, key)
		if err := walkJSONValue(dec, depth); err != nil {
			return err
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "unterminated bootstrap JSON object")
	}
	if delim, ok := endTok.(json.Delim); !ok || delim != '}' {
		return envelope.New(envelope.CodeApprovalBindingFailed, "expected closing brace in bootstrap JSON")
	}
	return nil
}

func walkJSONValue(dec *json.Decoder, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid bootstrap JSON value")
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		return walkJSONObject(dec, depth+1)
	case '[':
		if depth+1 > maxJSONDepth {
			return envelope.New(envelope.CodeApprovalBindingFailed, "bootstrap JSON exceeds maximum nesting depth")
		}
		for dec.More() {
			if err := walkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return envelope.New(envelope.CodeApprovalBindingFailed, "unterminated bootstrap JSON array")
		}
		if endDelim, ok := endTok.(json.Delim); !ok || endDelim != ']' {
			return envelope.New(envelope.CodeApprovalBindingFailed, "expected closing bracket in bootstrap JSON")
		}
		return nil
	default:
		return envelope.New(envelope.CodeApprovalBindingFailed, "unexpected JSON delimiter in bootstrap message")
	}
}

func peekBootstrapMessageType(raw []byte) (string, error) {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return "", err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", envelope.New(envelope.CodeApprovalBindingFailed, "invalid lend decision JSON")
	}
	rawType, ok := fields["type"]
	if !ok {
		return "", envelope.New(envelope.CodeApprovalBindingFailed, "lend decision missing type field")
	}
	var msgType string
	if err := json.Unmarshal(rawType, &msgType); err != nil || msgType == "" {
		return "", envelope.New(envelope.CodeApprovalBindingFailed, "lend decision has invalid type field")
	}
	return msgType, nil
}

func decodeStrictJSON(raw []byte, dst any) error {
	if err := checkNoDuplicateJSONKeys(raw); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid bootstrap JSON")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "trailing data in bootstrap JSON")
	}
	return nil
}

//go:noinline
func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

//go:noinline
func appendU32(b []byte, v uint32) []byte {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], v)
	return append(b, tmp[:]...)
}

//go:noinline
func appendU64(b []byte, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	return append(b, tmp[:]...)
}

//go:noinline
func appendLenBytes(b, v []byte) []byte {
	b = appendU32(b, uint32(len(v)))
	return append(b, v...)
}

//go:noinline
func appendLenStr(b []byte, s string) []byte {
	b = appendU32(b, uint32(len(s)))
	return append(b, s...)
}
