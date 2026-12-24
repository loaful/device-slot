// Package tunnel implements the end-to-end encrypted, fenced, multiplexed
// data-plane tunnel between a remote caller and a device host across a
// routing-only WebSocket broker (spec §2, §4, §7).
//
// Security invariants enforced here and verified by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Dial-only: zero TCP, UDP, or HTTP listeners exist in this package.
//   - WebSocket compression (permessage-deflate) is always disabled (spec §7, H12).
//   - Every data frame carries (lease_id, fence) authenticated as AEAD AAD,
//     uses (stream_id, monotonic_counter) as the 12-byte GCM nonce, rejects
//     replays, and checks live host fence validity before delivering any byte.
package tunnel

import (
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"sort"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// UnverifiedDisklessLabel is the mandatory caller label for any lease granted
// through diskless device-code approval without an enrolled principal (spec §2.1, R6).
const UnverifiedDisklessLabel = "[UNVERIFIED DISKLESS CALLER]"

// UnverifiedRemoteCallerLabel is the mandatory caller label for any v2
// click-to-lend lease granted to an unenrolled remote caller (v0.3.0 spec §6).
const UnverifiedRemoteCallerLabel = "[UNVERIFIED REMOTE CALLER]"

// LendRightsVersion is the current version of explicit lend ticket rights (v0.5.0 spec §3.3).
const LendRightsVersion uint32 = 2

const (
	// LendRightsInfo grants read-only device state and fixed properties only.
	LendRightsInfo = "info"
	// LendRightsView grants screen video streaming only (no input, no ADB, no fixed props).
	LendRightsView = "view"
	// LendRightsInteract grants screen video plus allowlisted typed input (no ADB shell, no fixed props).
	LendRightsInteract = "interact"
	// LendRightsDebug grants full ADB debugging plus screen video and input under
	// the shared_uid ceiling (no forward, no reverse, DevTools denied, non-renewable).
	LendRightsDebug = "debug"
)

// TicketVersion is the current signed lease ticket format version (Ticket v2,
// v0.9.0 spec §4).
const TicketVersion = 2

// Platform and DeviceKind bind the device class a ticket authorizes (v1.0.0
// spec §1.2, §2.3). Closed vocabularies: any value outside these sets or any
// cross-platform pairing fails closed.
const (
	PlatformAndroid = "android"
	PlatformIOS     = "ios"

	DeviceKindPhysical  = "physical"
	DeviceKindEmulator  = "emulator"
	DeviceKindSimulator = "simulator"
)

// ValidPlatform reports whether p is in the closed platform vocabulary.
func ValidPlatform(p string) bool {
	return p == PlatformAndroid || p == PlatformIOS
}

// ValidDeviceKind reports whether k is in the closed wire device_kind vocabulary.
func ValidDeviceKind(k string) bool {
	return k == DeviceKindPhysical || k == DeviceKindEmulator || k == DeviceKindSimulator
}

// ValidPlatformDeviceKind reports whether (platform, kind) is an allowed pair:
// android/{physical,emulator} or ios/{physical,simulator}.
func ValidPlatformDeviceKind(platform, kind string) bool {
	switch platform {
	case PlatformAndroid:
		return kind == DeviceKindPhysical || kind == DeviceKindEmulator
	case PlatformIOS:
		return kind == DeviceKindPhysical || kind == DeviceKindSimulator
	default:
		return false
	}
}

// CapID names one Layer 3 capability a ticket can grant. The set is closed:
// a ticket naming any other id fails verification, and a stream naming a
// capability its ticket does not grant is refused before any driver sees it
// (default-deny, v0.9.0 spec §4, v1.0.0 spec §1.2).
type CapID string

const (
	// CapInfo serves read-only device state (features, fixed properties).
	CapInfo CapID = "cap/info"
	// CapADB serves ADB device services under the ticket's profile policy (Android).
	CapADB CapID = "cap/adb"
	// CapIOS serves iOS device operations under the ticket's profile policy (iOS).
	CapIOS CapID = "cap/ios"
	// CapScreen serves screen video and, when granted, screen input.
	CapScreen CapID = "cap/screen"
)

// ValidCapID reports whether c is in the closed capability set.
func ValidCapID(c CapID) bool {
	switch c {
	case CapInfo, CapADB, CapIOS, CapScreen:
		return true
	}
	return false
}

// GrantedCaps derives the capability set a ticket grants from its platform and
// effective Capabilities (v1.0.0 spec §2.3): cap/info always; cap/adb on
// Android for full/h5 profiles; cap/ios on iOS for full profile; and cap/screen
// when screen video is allowed. The result is sorted.
func GrantedCaps(platform string, c Capabilities) []CapID {
	out := []CapID{CapInfo}
	switch platform {
	case PlatformAndroid:
		if c.Profile == ProfileFull || c.Profile == ProfileH5 {
			out = append(out, CapADB)
		}
	case PlatformIOS:
		if c.Profile == ProfileFull {
			out = append(out, CapIOS)
		}
	}
	if c.AllowScreen {
		out = append(out, CapScreen)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Grants reports whether t grants capability c.
func (t *Ticket) Grants(c CapID) bool {
	if t == nil {
		return false
	}
	for _, g := range t.Caps {
		if g == c {
			return true
		}
	}
	return false
}

// Profile names the effective device-access profile carried in a ticket. The
// values are the wire strings of adbproto.Profile; Layer 2 keeps its own type
// so it never imports a driver package (v0.9.0 spec §4).
type Profile string

// Profile wire values.
const (
	ProfileFull   Profile = "full"
	ProfileH5     Profile = "h5"
	ProfileInfo   Profile = "info"
	ProfileScreen Profile = "screen"
)

// Capabilities encodes the host-authorized effective ADB rights carried in a
// signed lease ticket. Both the caller adapter and the host bridge enforce this
// policy, with the host bridge remaining authoritative.
type Capabilities struct {
	Profile             Profile  `json:"profile"`
	AllowForward        bool     `json:"allow_forward"`
	AllowReverse        bool     `json:"allow_reverse"`
	AllowChromeDevTools bool     `json:"allow_chrome_devtools,omitempty"`
	DenyDevTools        bool     `json:"deny_devtools,omitempty"`
	EnrolledPackages    []string `json:"enrolled_packages,omitempty"`
	NonRenewable        bool     `json:"non_renewable,omitempty"`
	AllowScreen         bool     `json:"allow_screen,omitempty"`
	AllowScreenInput    bool     `json:"allow_screen_input,omitempty"`
}

// Ticket is a host-minted, host-signed lease authorization carrying the host's
// per-lease ephemeral X25519 public key, the authorized caller public key, the
// monotonic fence, effective capabilities, and deadline (spec §2, §3).
//
// The broker can relay Ticket verbatim but cannot mint or alter one without
// possessing the host's Ed25519 private key.
type Ticket struct {
	Version       int               `json:"v"`
	Platform      string            `json:"platform"`
	DeviceKind    string            `json:"device_kind"`
	LeaseID       string            `json:"lease_id"`
	HostID        string            `json:"host_id"`
	Slot          string            `json:"slot"`
	Serial        string            `json:"serial"`
	Fence         uint64            `json:"fence"`
	Principal     string            `json:"principal,omitempty"`
	Diskless      bool              `json:"diskless,omitempty"`
	CallerLabel   string            `json:"caller_label"`
	Executor      string            `json:"executor"`
	TrustMode     string            `json:"trust_mode"`
	Capabilities  Capabilities      `json:"capabilities"`
	Caps          []CapID           `json:"caps"`
	PathPolicy    string            `json:"path_policy,omitempty"`
	HostPubKey    []byte            `json:"host_pub"`
	HostEphPubKey []byte            `json:"host_eph_pub"`
	CallerPubKey  []byte            `json:"caller_pub"`
	CallerIDPub   []byte            `json:"caller_id_pub,omitempty"`
	GrantDigest   []byte            `json:"grant_digest"`
	IssuedAtUnix  int64             `json:"issued_at"`
	ExpiresAtUnix int64             `json:"expires_at"`
	TransportID   uint64            `json:"transport_id"`
	DeviceProps   map[string]string `json:"device_props,omitempty"`
	RightsVersion uint32            `json:"rights_v,omitempty"`
	Rights        string            `json:"rights,omitempty"`
	HostSignature []byte            `json:"host_sig"`
}

// GenerateEd25519Keypair creates a fresh Ed25519 identity keypair.
func GenerateEd25519Keypair() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, envelope.New(envelope.CodeInternal, "generate ed25519 keypair: %v", err)
	}
	return pub, priv, nil
}

// KeyFingerprint returns a stable 16-hex-character SHA-256 prefix for logging
// and audit entries without exposing raw private key material.
func KeyFingerprint(pub []byte) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// SignTicket sets Version, HostPubKey, and HostSignature using hostPriv.
func SignTicket(t *Ticket, hostPriv ed25519.PrivateKey) error {
	if t == nil {
		return envelope.New(envelope.CodeInvalidInput, "nil lease ticket")
	}
	if len(hostPriv) != ed25519.PrivateKeySize {
		return envelope.New(envelope.CodeInternal, "invalid host ed25519 private key size %d", len(hostPriv))
	}
	t.Version = TicketVersion
	t.HostPubKey = append([]byte(nil), hostPriv.Public().(ed25519.PublicKey)...)
	t.Caps = GrantedCaps(t.Platform, t.Capabilities)
	if err := validateTicketFields(t); err != nil {
		return err
	}
	payload := canonicalTicketPayload(t)
	t.HostSignature = ed25519.Sign(hostPriv, payload)
	return nil
}

// VerifyTicket validates every structural invariant, host Ed25519 signature,
// independently trusted pinned host public key (required; empty pin fails
// closed, S1-03), and host-issued expiry against now.
func VerifyTicket(t *Ticket, expectedHostPub ed25519.PublicKey, now time.Time) error {
	if len(expectedHostPub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeTicketInvalid, "ticket verification requires a pinned 32-byte host ed25519 public key")
	}
	if err := VerifyTicketSelfSigned(t, now); err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(t.HostPubKey, expectedHostPub) != 1 {
		return envelope.New(envelope.CodeTicketInvalid, "lease ticket host public key does not match pinned host identity")
	}
	return nil
}

// VerifyTicketSelfSigned checks structural validity, expiry, and that
// HostSignature matches the self-declared HostPubKey without verifying trust in
// HostPubKey. Never use this for caller transport admission; callers must call
// VerifyTicket with an independently trusted host public key.
func VerifyTicketSelfSigned(t *Ticket, now time.Time) error {
	if t == nil {
		return envelope.New(envelope.CodeTicketInvalid, "nil lease ticket")
	}
	if t.Version != TicketVersion {
		return envelope.New(envelope.CodeTicketInvalid, "unsupported lease ticket version %d", t.Version)
	}
	if err := validateTicketFields(t); err != nil {
		return err
	}
	if len(t.HostSignature) != ed25519.SignatureSize {
		return envelope.New(envelope.CodeTicketInvalid, "lease ticket missing valid host signature")
	}
	payload := canonicalTicketPayload(t)
	if !ed25519.Verify(ed25519.PublicKey(t.HostPubKey), payload, t.HostSignature) {
		return envelope.New(envelope.CodeTicketInvalid, "lease ticket host signature verification failed")
	}
	if !now.IsZero() && now.Unix() >= t.ExpiresAtUnix {
		return envelope.New(envelope.CodeLeaseExpired, "lease ticket %s expired", t.LeaseID)
	}
	return nil
}

func validateTicketFields(t *Ticket) error {
	if !ValidPlatform(t.Platform) {
		return envelope.New(envelope.CodeTicketInvalid, "unsupported ticket platform")
	}
	if !ValidDeviceKind(t.DeviceKind) {
		return envelope.New(envelope.CodeTicketInvalid, "unsupported ticket device kind")
	}
	if !ValidPlatformDeviceKind(t.Platform, t.DeviceKind) {
		return envelope.New(envelope.CodeTicketInvalid, "incompatible ticket platform and device kind")
	}
	want := GrantedCaps(t.Platform, t.Capabilities)
	if len(t.Caps) != len(want) {
		return envelope.New(envelope.CodeTicketInvalid, "ticket caps do not match its capabilities")
	}
	for i, c := range t.Caps {
		if !ValidCapID(c) || c != want[i] {
			return envelope.New(envelope.CodeTicketInvalid, "ticket caps do not match its capabilities")
		}
	}
	switch t.PathPolicy {
	case "", "auto", "direct", "relay":
	default:
		return envelope.New(envelope.CodeTicketInvalid, "invalid ticket path policy")
	}
	if t.LeaseID == "" || sanitize.Check(sanitize.ID, t.LeaseID) != "" {
		return envelope.New(envelope.CodeTicketInvalid, "invalid lease_id in ticket")
	}
	if t.HostID == "" || sanitize.Check(sanitize.ID, t.HostID) != "" {
		return envelope.New(envelope.CodeTicketInvalid, "invalid host_id in ticket")
	}
	if t.Serial == "" || sanitize.Check(sanitize.ID, t.Serial) != "" {
		return envelope.New(envelope.CodeTicketInvalid, "invalid serial in ticket")
	}
	if t.Slot == "" {
		return envelope.New(envelope.CodeTicketInvalid, "empty slot in ticket")
	}
	if t.Fence == 0 {
		return envelope.New(envelope.CodeTicketInvalid, "ticket fence must be positive")
	}
	if t.Capabilities.AllowScreenInput && !t.Capabilities.AllowScreen {
		return envelope.New(envelope.CodeTicketInvalid, "ticket cannot grant screen input without screen video")
	}
	isLendTicket := t.RightsVersion != 0 || t.Rights != "" || t.CallerLabel == UnverifiedRemoteCallerLabel
	if isLendTicket {
		if t.RightsVersion != LendRightsVersion {
			return envelope.New(envelope.CodeTicketInvalid, "unsupported lend rights version %d", t.RightsVersion)
		}
		switch t.Rights {
		case LendRightsInfo, LendRightsView, LendRightsInteract, LendRightsDebug:
		default:
			return envelope.New(envelope.CodeTicketInvalid, "invalid lend rights in ticket")
		}
		if !t.Diskless {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket must be diskless")
		}
		if t.Principal != "" {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket must not carry a named principal")
		}
		if t.CallerLabel != UnverifiedRemoteCallerLabel {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket must carry %s label", UnverifiedRemoteCallerLabel)
		}
		if t.TrustMode != "shared_uid" {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket must enforce shared_uid trust ceiling")
		}
		if len(t.CallerIDPub) != ed25519.PublicKeySize {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket requires the caller's 32-byte ed25519 identity key")
		}
		switch t.PathPolicy {
		case "auto", "direct", "relay":
		default:
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket requires a path policy")
		}
		if t.Capabilities.AllowForward || t.Capabilities.AllowReverse || t.Capabilities.AllowChromeDevTools ||
			!t.Capabilities.DenyDevTools || !t.Capabilities.NonRenewable || len(t.Capabilities.EnrolledPackages) > 0 {
			return envelope.New(envelope.CodeTicketInvalid, "lend ticket capabilities exceed shared_uid ceiling")
		}
		switch t.Rights {
		case LendRightsDebug:
			if t.Capabilities.Profile != ProfileFull {
				return envelope.New(envelope.CodeTicketInvalid, "debug lend ticket requires full profile")
			}
			switch t.Platform {
			case PlatformAndroid:
				if !t.Capabilities.AllowScreen || !t.Capabilities.AllowScreenInput {
					return envelope.New(envelope.CodeTicketInvalid, "android debug lend ticket requires screen video and input")
				}
			case PlatformIOS:
				// v1.0.0 spec §2.3: iOS debug allows either screen+input (WDA
				// eligible) or CLI-only without screen (WDA not eligible);
				// screen without input is invalid.
				if t.Capabilities.AllowScreen != t.Capabilities.AllowScreenInput {
					return envelope.New(envelope.CodeTicketInvalid, "ios debug lend ticket requires both screen video and input or neither")
				}
			}
		case LendRightsInteract:
			if t.Capabilities.Profile != ProfileScreen || !t.Capabilities.AllowScreen || !t.Capabilities.AllowScreenInput {
				return envelope.New(envelope.CodeTicketInvalid, "interact lend ticket requires screen profile with video and input")
			}
		case LendRightsView:
			if t.Capabilities.Profile != ProfileScreen || !t.Capabilities.AllowScreen || t.Capabilities.AllowScreenInput {
				return envelope.New(envelope.CodeTicketInvalid, "view lend ticket requires screen profile with video only")
			}
		case LendRightsInfo:
			if t.Capabilities.Profile != ProfileInfo || t.Capabilities.AllowScreen || t.Capabilities.AllowScreenInput {
				return envelope.New(envelope.CodeTicketInvalid, "info lend ticket requires info profile without screen")
			}
		}
	} else if t.Diskless {
		if t.Principal != "" {
			return envelope.New(envelope.CodeTicketInvalid, "diskless ticket must not carry a named principal")
		}
		if t.CallerLabel != UnverifiedDisklessLabel {
			return envelope.New(envelope.CodeTicketInvalid, "diskless ticket must carry %s label", UnverifiedDisklessLabel)
		}
	} else {
		if t.Principal == "" || sanitize.Check(sanitize.ID, t.Principal) != "" {
			return envelope.New(envelope.CodeTicketInvalid, "enrolled ticket requires a valid principal")
		}
		if t.CallerLabel == "" {
			t.CallerLabel = t.Principal
		}
	}
	if t.Executor == "" || sanitize.Check(sanitize.ID, t.Executor) != "" {
		return envelope.New(envelope.CodeTicketInvalid, "invalid executor in ticket")
	}
	if t.TrustMode == "" {
		return envelope.New(envelope.CodeTicketInvalid, "empty trust_mode in ticket")
	}
	if !isLendTicket {
		if t.Platform == PlatformIOS {
			if t.Capabilities.Profile != ProfileFull {
				return envelope.New(envelope.CodeTicketInvalid, "invalid capability profile in ios ticket")
			}
		} else if t.Capabilities.Profile != ProfileFull && t.Capabilities.Profile != ProfileH5 {
			return envelope.New(envelope.CodeTicketInvalid, "invalid capability profile in ticket")
		}
	}
	if len(t.HostPubKey) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeTicketInvalid, "invalid host_pub length %d", len(t.HostPubKey))
	}
	if len(t.HostEphPubKey) != 32 {
		return envelope.New(envelope.CodeTicketInvalid, "invalid host_eph_pub length %d", len(t.HostEphPubKey))
	}
	if len(t.CallerPubKey) != 32 {
		return envelope.New(envelope.CodeTicketInvalid, "invalid caller_pub length %d", len(t.CallerPubKey))
	}
	if len(t.GrantDigest) != sha256.Size {
		return envelope.New(envelope.CodeTicketInvalid, "invalid grant_digest length %d", len(t.GrantDigest))
	}
	if t.ExpiresAtUnix <= t.IssuedAtUnix || t.ExpiresAtUnix <= 0 {
		return envelope.New(envelope.CodeTicketInvalid, "invalid ticket lifetime (issued=%d expires=%d)", t.IssuedAtUnix, t.ExpiresAtUnix)
	}
	return nil
}

// canonicalTicketPayload builds a deterministic, unambiguous length-prefixed
// binary encoding of every field of t except HostSignature.
func canonicalTicketPayload(t *Ticket) []byte {
	var b []byte
	b = append(b, "device-slot-ticket-v2\x00"...)
	b = appendUint32(b, uint32(t.Version))
	b = appendLenStr(b, t.Platform)
	b = appendLenStr(b, t.DeviceKind)
	b = appendLenStr(b, t.LeaseID)
	b = appendLenStr(b, t.HostID)
	b = appendLenStr(b, t.Slot)
	b = appendLenStr(b, t.Serial)
	b = appendUint64(b, t.Fence)
	b = appendLenStr(b, t.Principal)
	b = appendBool(b, t.Diskless)
	b = appendLenStr(b, t.CallerLabel)
	b = appendLenStr(b, t.Executor)
	b = appendLenStr(b, t.TrustMode)
	b = appendLenStr(b, string(t.Capabilities.Profile))
	b = appendBool(b, t.Capabilities.AllowForward)
	b = appendBool(b, t.Capabilities.AllowReverse)
	b = appendBool(b, t.Capabilities.AllowChromeDevTools)
	b = appendBool(b, t.Capabilities.DenyDevTools)
	b = appendBool(b, t.Capabilities.NonRenewable)
	b = appendBool(b, t.Capabilities.AllowScreen)
	b = appendBool(b, t.Capabilities.AllowScreenInput)

	pkgs := append([]string(nil), t.Capabilities.EnrolledPackages...)
	sort.Strings(pkgs)
	b = appendUint32(b, uint32(len(pkgs)))
	for _, p := range pkgs {
		b = appendLenStr(b, p)
	}

	b = appendUint32(b, uint32(len(t.Caps)))
	for _, c := range t.Caps {
		b = appendLenStr(b, string(c))
	}
	b = appendLenStr(b, t.PathPolicy)

	b = appendLenBytes(b, t.HostPubKey)
	b = appendLenBytes(b, t.HostEphPubKey)
	b = appendLenBytes(b, t.CallerPubKey)
	b = appendLenBytes(b, t.CallerIDPub)
	b = appendLenBytes(b, t.GrantDigest)
	b = appendUint64(b, uint64(t.IssuedAtUnix))
	b = appendUint64(b, uint64(t.ExpiresAtUnix))
	b = appendUint64(b, t.TransportID)

	keys := make([]string, 0, len(t.DeviceProps))
	for k := range t.DeviceProps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	b = appendUint32(b, uint32(len(keys)))
	for _, k := range keys {
		b = appendLenStr(b, k)
		b = appendLenStr(b, t.DeviceProps[k])
	}
	// Bind explicit versioned lend rights via a domain-separated suffix when present.
	if t.RightsVersion != 0 || t.Rights != "" {
		b = append(b, "lend-rights-v2\x00"...)
		b = appendUint32(b, t.RightsVersion)
		b = appendLenStr(b, t.Rights)
	}
	return b
}

//go:noinline
func appendBool(b []byte, v bool) []byte {
	if v {
		return append(b, 1)
	}
	return append(b, 0)
}

//go:noinline
func appendUint32(b []byte, v uint32) []byte {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], v)
	return append(b, tmp[:]...)
}

//go:noinline
func appendUint64(b []byte, v uint64) []byte {
	var tmp [8]byte
	binary.BigEndian.PutUint64(tmp[:], v)
	return append(b, tmp[:]...)
}

//go:noinline
func appendLenBytes(b, v []byte) []byte {
	b = appendUint32(b, uint32(len(v)))
	return append(b, v...)
}

//go:noinline
func appendLenStr(b []byte, s string) []byte {
	b = appendUint32(b, uint32(len(s)))
	return append(b, s...)
}

// TicketDigest is the SHA-256 of the ticket's canonical signed payload: the
// handle carriers bind their transcripts to (v0.9.0 spec §5).
func TicketDigest(t *Ticket) [32]byte {
	return sha256.Sum256(canonicalTicketPayload(t))
}

// GenerateX25519Keypair creates a fresh X25519 ephemeral keypair.
func GenerateX25519Keypair() (*ecdh.PrivateKey, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate x25519 keypair: %v", err)
	}
	return priv, nil
}
