package provider

import (
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Routed control message kinds exchanged over broker RouteReq/RouteResp.
const (
	KindLeaseAcquire      = "lease_acquire"
	KindLeasePreview      = "lease_preview"
	KindLeaseTakeover     = "lease_takeover"
	KindLeaseRenew        = "lease_renew"
	KindLeaseRelease      = "lease_release"
	KindDisklessRelease   = "diskless_release"
	KindTunnelOpenRelay   = "tunnel_open_relay"
	KindDisklessOpenRelay = "diskless_open_relay"
	KindDeviceCodeInit    = "device_code_init"
	KindDeviceCodePoll    = "device_code_poll"
	KindDeviceCodeRedeem  = "device_code_redeem"
)

// SignedControlRequest is sent by an enrolled caller and verified directly by
// the host against its own principals.json allowlist (never trusting the broker).
type SignedControlRequest struct {
	Kind             string               `json:"kind"`
	HostID           string               `json:"host_id,omitempty"`
	Principal        string               `json:"principal"`
	CallerPub        string               `json:"caller_pub"` // base64 32B Ed25519 pubkey
	Slot             string               `json:"slot,omitempty"`
	Executor         string               `json:"executor,omitempty"`
	Profile          adbproto.Profile     `json:"profile,omitempty"`
	EnrolledPackages []string             `json:"enrolled_packages,omitempty"`
	ChromeDevTools   bool                 `json:"chrome_devtools,omitempty"`
	TTLSec           int                  `json:"ttl_sec,omitempty"`
	OneShotExec      bool                 `json:"one_shot_exec,omitempty"`
	LeaseID          string               `json:"lease_id,omitempty"`
	Fence            uint64               `json:"fence,omitempty"`
	ReplaceLeaseID   string               `json:"replace_lease_id,omitempty"`
	ReplaceFence     uint64               `json:"replace_fence,omitempty"`
	MuxMode          tunnel.MuxMode       `json:"mux_mode,omitempty"`
	Transport        tunnel.TransportMode `json:"transport,omitempty"`
	// IgnoredTrustClaim exists so callers attempting to smuggle a claimed trust
	// mode or isolation override over the wire can be explicitly tested and
	// ignored/rejected by the host (spec §5.5.1, BOUNDARIES).
	IgnoredTrustClaim string `json:"trust_override,omitempty"`
	Timestamp         int64  `json:"ts"`
	Nonce             string `json:"nonce"`
	Signature         string `json:"sig"` // base64 64B Ed25519 signature by caller
}

func signedControlPayload(r SignedControlRequest) []byte {
	var b []byte
	b = append(b, "device-slot-ctrl-req-v1\x00"...)
	b = appendLenStr(b, r.Kind)
	b = appendLenStr(b, r.HostID)
	b = appendLenStr(b, r.Principal)
	b = appendLenStr(b, r.CallerPub)
	b = appendLenStr(b, r.Slot)
	b = appendLenStr(b, r.Executor)
	b = appendLenStr(b, string(r.Profile))
	pkgs := append([]string(nil), r.EnrolledPackages...)
	sort.Strings(pkgs)
	b = appendU32(b, uint32(len(pkgs)))
	for _, p := range pkgs {
		b = appendLenStr(b, p)
	}
	b = appendBoolByte(b, r.ChromeDevTools)
	b = appendU64(b, uint64(r.TTLSec))
	b = appendBoolByte(b, r.OneShotExec)
	b = appendLenStr(b, r.LeaseID)
	b = appendU64(b, r.Fence)
	b = appendLenStr(b, r.ReplaceLeaseID)
	b = appendU64(b, r.ReplaceFence)
	b = appendLenStr(b, string(r.MuxMode))
	b = appendU64(b, uint64(r.Timestamp))
	b = appendLenStr(b, r.Nonce)
	// Preserve exact Goal 04 v1 canonical bytes for relay/empty requests; bind
	// non-relay transport modes via a domain-separated suffix only when set.
	if r.Transport != "" && r.Transport != tunnel.TransportRelay {
		b = append(b, "transport-v1\x00"...)
		b = appendLenStr(b, string(r.Transport))
	}
	return b
}

// SignControlRequest populates CallerPub, Timestamp, Nonce, and Signature.
func SignControlRequest(req *SignedControlRequest, priv ed25519.PrivateKey, now time.Time) error {
	if len(priv) != ed25519.PrivateKeySize {
		return envelope.New(envelope.CodeTicketInvalid, "enrolled request requires 64-byte ed25519 private key")
	}
	if req.Timestamp == 0 {
		req.Timestamp = now.Unix()
	}
	if req.Nonce == "" {
		var nb [16]byte
		_, _ = rand.Read(nb[:])
		req.Nonce = hex.EncodeToString(nb[:])
	}
	pub := priv.Public().(ed25519.PublicKey)
	req.CallerPub = base64.StdEncoding.EncodeToString(pub)
	sig := ed25519.Sign(priv, signedControlPayload(*req))
	req.Signature = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// VerifyControlRequest verifies that req.Principal is enrolled in store, that
// req.CallerPub matches the enrolled public key, that the timestamp is fresh,
// and that req.Signature verifies over the canonical request bytes.
func VerifyControlRequest(st *Store, req SignedControlRequest, expectedKind string, now time.Time) (ed25519.PublicKey, error) {
	if req.Kind != expectedKind {
		return nil, envelope.New(envelope.CodeInvalidInput, "unexpected request kind %q (want %q)", req.Kind, expectedKind)
	}
	if req.Principal == "" {
		return nil, envelope.New(envelope.CodeTicketInvalid, "signed request missing principal")
	}
	rec, ok := st.LookupPrincipal(req.Principal)
	if !ok {
		return nil, envelope.New(envelope.CodeTicketInvalid, "principal %q is not enrolled on this host", req.Principal)
	}
	enrolledPub, err := rec.PublicKey()
	if err != nil {
		return nil, err
	}
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.CallerPub))
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeTicketInvalid, "malformed caller_pub")
	}
	if !enrolledPub.Equal(ed25519.PublicKey(pubRaw)) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "request caller_pub does not match host-enrolled key for %q", req.Principal)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Signature))
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		return nil, envelope.New(envelope.CodeTicketInvalid, "malformed request signature")
	}
	skew := now.Unix() - req.Timestamp
	if skew < -300 || skew > 300 {
		return nil, envelope.New(envelope.CodeTicketInvalid, "signed request timestamp outside allowed clock skew")
	}
	if len(req.Nonce) < 8 || len(req.Nonce) > 128 {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid request nonce")
	}
	if !ed25519.Verify(enrolledPub, signedControlPayload(req), sigRaw) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "enrolled caller signature verification failed (possible broker tampering)")
	}
	return enrolledPub, nil
}

// LeaseGrantResponse is returned by the host on successful lease_acquire or lease_takeover.
type LeaseGrantResponse struct {
	Ticket          *tunnel.Ticket `json:"ticket"`
	ReplacedLeaseID string         `json:"replaced_lease_id,omitempty"`
	ReplacedFence   uint64         `json:"replaced_fence,omitempty"`
}

// LeasePreviewResponse is returned by the host on read-only lease_preview
// (`lease --broker ... --dry-run`, spec §8.3, S3-06). It proves full caller,
// executor, slot, and takeover resolution without creating leases, advancing
// fences, or writing audit entries.
type LeasePreviewResponse struct {
	HostID          string               `json:"host_id"`
	HostPub         []byte               `json:"host_pub"`
	Slot            string               `json:"slot"`
	Serial          string               `json:"serial"`
	Principal       string               `json:"principal"`
	Executor        string               `json:"executor"`
	TrustMode       string               `json:"trust_mode"`
	Profile         adbproto.Profile     `json:"profile"`
	TTLSec          int                  `json:"ttl_sec"`
	Takeover        bool                 `json:"takeover,omitempty"`
	CurrentFence    uint64               `json:"current_fence"`
	NextFence       uint64               `json:"next_fence"`
	ReplacedLeaseID string               `json:"replaced_lease_id,omitempty"`
	ReplacedFence   uint64               `json:"replaced_fence,omitempty"`
	Transport       tunnel.TransportMode `json:"transport,omitempty"`
	DirectAvailable bool                 `json:"direct_available,omitempty"`
	ReqNonce        string               `json:"req_nonce"`
	HostSignature   []byte               `json:"host_sig"`
}

func leasePreviewSigningPayload(r LeasePreviewResponse) []byte {
	var b []byte
	b = append(b, "device-slot-lease-preview-v1\x00"...)
	b = appendLenStr(b, r.HostID)
	b = appendLenBytes(b, r.HostPub)
	b = appendLenStr(b, r.Slot)
	b = appendLenStr(b, r.Serial)
	b = appendLenStr(b, r.Principal)
	b = appendLenStr(b, r.Executor)
	b = appendLenStr(b, r.TrustMode)
	b = appendLenStr(b, string(r.Profile))
	b = appendU64(b, uint64(r.TTLSec))
	b = appendBoolByte(b, r.Takeover)
	b = appendU64(b, r.CurrentFence)
	b = appendU64(b, r.NextFence)
	b = appendLenStr(b, r.ReplacedLeaseID)
	b = appendU64(b, r.ReplacedFence)
	b = appendLenStr(b, r.ReqNonce)
	// Preserve exact Goal 04 v1 preview bytes for relay-only previews.
	if (r.Transport != "" && r.Transport != tunnel.TransportRelay) || r.DirectAvailable {
		b = append(b, "transport-v1\x00"...)
		b = appendLenStr(b, string(r.Transport))
		b = appendBoolByte(b, r.DirectAvailable)
	}
	return b
}

// SignLeasePreview signs r with the host's Ed25519 private key.
func SignLeasePreview(r *LeasePreviewResponse, hostPriv ed25519.PrivateKey) error {
	if len(hostPriv) != ed25519.PrivateKeySize {
		return envelope.New(envelope.CodeInternal, "invalid host privkey size")
	}
	r.HostPub = append([]byte(nil), hostPriv.Public().(ed25519.PublicKey)...)
	r.HostSignature = ed25519.Sign(hostPriv, leasePreviewSigningPayload(*r))
	return nil
}

// VerifyLeasePreview verifies the host's signature against expectedHostPub and
// ensures the preview response matches the caller's request nonce and tuple.
func VerifyLeasePreview(r LeasePreviewResponse, expectedHostPub ed25519.PublicKey, wantHostID, wantReqNonce, wantPrincipal, wantSlot, wantExecutor string) error {
	if len(r.HostPub) != ed25519.PublicKeySize || len(r.HostSignature) != ed25519.SignatureSize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "malformed lease preview signature")
	}
	if len(expectedHostPub) != ed25519.PublicKeySize || subtle.ConstantTimeCompare(r.HostPub, expectedHostPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview host public key does not match pinned host")
	}
	if !ed25519.Verify(ed25519.PublicKey(r.HostPub), leasePreviewSigningPayload(r), r.HostSignature) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview host signature verification failed")
	}
	if wantHostID != "" && r.HostID != wantHostID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview host_id %q does not match requested %q", r.HostID, wantHostID)
	}
	if wantReqNonce != "" && r.ReqNonce != wantReqNonce {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview nonce mismatch (possible broker replay)")
	}
	if wantPrincipal != "" && r.Principal != wantPrincipal {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview principal %q does not match %q", r.Principal, wantPrincipal)
	}
	if wantSlot != "" && r.Slot != wantSlot {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview slot %q does not match requested %q", r.Slot, wantSlot)
	}
	if wantExecutor != "" && r.Executor != wantExecutor {
		return envelope.New(envelope.CodeApprovalBindingFailed, "preview executor %q does not match requested %q", r.Executor, wantExecutor)
	}
	return nil
}

// LeaseRenewResponse is returned by the host on successful lease_renew.
type LeaseRenewResponse struct {
	LeaseID       string         `json:"lease_id"`
	Slot          string         `json:"slot"`
	Fence         uint64         `json:"fence"`
	ExpiresAt     string         `json:"expires_at"`
	ExpiresAtUnix int64          `json:"expires_at_unix"`
	Ticket        *tunnel.Ticket `json:"ticket,omitempty"`
}

// LeaseReleaseResponse is returned by the host on lease_release.
type LeaseReleaseResponse struct {
	Slot     string `json:"slot"`
	LeaseID  string `json:"lease_id"`
	Fence    uint64 `json:"fence"`
	Released bool   `json:"released"`
	Ignored  bool   `json:"ignored,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// DeviceCodeInitReq is sent by a diskless caller (or an enrolled principal
// requesting host-approved access, e.g. on trust: shared_uid) to initiate §2.1
// approval. For diskless callers Principal/CallerPub/Signature stay empty.
type DeviceCodeInitReq struct {
	Slot             string               `json:"slot"`
	Executor         string               `json:"executor"`
	Profile          adbproto.Profile     `json:"profile,omitempty"`
	EnrolledPackages []string             `json:"enrolled_packages,omitempty"`
	ChromeDevTools   bool                 `json:"chrome_devtools,omitempty"`
	TTLSec           int                  `json:"ttl_sec"`
	OneShotExec      bool                 `json:"one_shot_exec"`
	ReplaceLeaseID   string               `json:"replace_lease_id,omitempty"`
	ReplaceFence     uint64               `json:"replace_fence,omitempty"`
	AdvisoryCommand  string               `json:"advisory_command,omitempty"`
	CallerEphPub     []byte               `json:"caller_eph_pub"` // 32B X25519 ephemeral pubkey
	MuxMode          tunnel.MuxMode       `json:"mux_mode,omitempty"`
	Transport        tunnel.TransportMode `json:"transport,omitempty"`
	// IgnoredTrustClaim is intentionally ignored by the host (spec §5.5.1).
	IgnoredTrustClaim string `json:"trust_override,omitempty"`
	// Optional enrolled-caller authentication for verified-principal approvals.
	Principal string `json:"principal,omitempty"`
	CallerPub string `json:"caller_pub,omitempty"`
	Timestamp int64  `json:"ts,omitempty"`
	Nonce     string `json:"nonce,omitempty"`
	Signature string `json:"sig,omitempty"`
}

func deviceCodeInitSigningPayload(r DeviceCodeInitReq) []byte {
	var b []byte
	b = append(b, "device-slot-dc-init-v1\x00"...)
	b = appendLenStr(b, r.Principal)
	b = appendLenStr(b, r.CallerPub)
	b = appendLenStr(b, r.Slot)
	b = appendLenStr(b, r.Executor)
	b = appendLenStr(b, string(r.Profile))
	pkgs := append([]string(nil), r.EnrolledPackages...)
	sort.Strings(pkgs)
	b = appendU32(b, uint32(len(pkgs)))
	for _, p := range pkgs {
		b = appendLenStr(b, p)
	}
	b = appendBoolByte(b, r.ChromeDevTools)
	b = appendU64(b, uint64(r.TTLSec))
	b = appendBoolByte(b, r.OneShotExec)
	b = appendLenStr(b, r.ReplaceLeaseID)
	b = appendU64(b, r.ReplaceFence)
	b = appendLenStr(b, r.AdvisoryCommand)
	b = appendLenBytes(b, r.CallerEphPub)
	b = appendLenStr(b, string(r.MuxMode))
	b = appendU64(b, uint64(r.Timestamp))
	b = appendLenStr(b, r.Nonce)
	// Preserve exact Goal 04 v1 canonical bytes for relay/empty device-code requests.
	if r.Transport != "" && r.Transport != tunnel.TransportRelay {
		b = append(b, "transport-v1\x00"...)
		b = appendLenStr(b, string(r.Transport))
	}
	return b
}

// SignDeviceCodeInit signs r with an enrolled principal's Ed25519 key so the
// host prompt shows a verified principal instead of [UNVERIFIED DISKLESS CALLER].
func SignDeviceCodeInit(req *DeviceCodeInitReq, priv ed25519.PrivateKey, now time.Time) error {
	if len(priv) != ed25519.PrivateKeySize {
		return envelope.New(envelope.CodeTicketInvalid, "signed device-code init requires 64-byte ed25519 private key")
	}
	if req.Timestamp == 0 {
		req.Timestamp = now.Unix()
	}
	if req.Nonce == "" {
		var nb [16]byte
		_, _ = rand.Read(nb[:])
		req.Nonce = hex.EncodeToString(nb[:])
	}
	pub := priv.Public().(ed25519.PublicKey)
	req.CallerPub = base64.StdEncoding.EncodeToString(pub)
	sig := ed25519.Sign(priv, deviceCodeInitSigningPayload(*req))
	req.Signature = base64.StdEncoding.EncodeToString(sig)
	return nil
}

// VerifyDeviceCodeInitPrincipal verifies an optional enrolled principal signature
// on DeviceCodeInitReq against the host's own principals.json. Returns (false, nil)
// when no principal is claimed (diskless caller).
func VerifyDeviceCodeInitPrincipal(st *Store, req DeviceCodeInitReq, now time.Time) (bool, error) {
	if req.Principal == "" && req.CallerPub == "" && req.Signature == "" {
		return false, nil
	}
	if req.Principal == "" {
		return false, envelope.New(envelope.CodeTicketInvalid, "signed device-code init missing principal")
	}
	rec, ok := st.LookupPrincipal(req.Principal)
	if !ok {
		return false, envelope.New(envelope.CodeTicketInvalid, "principal %q is not enrolled on this host", req.Principal)
	}
	enrolledPub, err := rec.PublicKey()
	if err != nil {
		return false, err
	}
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.CallerPub))
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return false, envelope.New(envelope.CodeTicketInvalid, "malformed caller_pub in device-code init")
	}
	if !enrolledPub.Equal(ed25519.PublicKey(pubRaw)) {
		return false, envelope.New(envelope.CodeApprovalBindingFailed, "device-code init caller_pub does not match enrolled key for %q", req.Principal)
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.Signature))
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		return false, envelope.New(envelope.CodeTicketInvalid, "malformed signature in device-code init")
	}
	skew := now.Unix() - req.Timestamp
	if skew < -300 || skew > 300 {
		return false, envelope.New(envelope.CodeTicketInvalid, "device-code init timestamp outside allowed clock skew")
	}
	if len(req.Nonce) < 8 || len(req.Nonce) > 128 {
		return false, envelope.New(envelope.CodeTicketInvalid, "invalid device-code init nonce")
	}
	if !ed25519.Verify(enrolledPub, deviceCodeInitSigningPayload(req), sigRaw) {
		return false, envelope.New(envelope.CodeApprovalBindingFailed, "device-code init principal signature verification failed")
	}
	return true, nil
}

// DeviceCodePollReq polls a pending approval request using a monotonic sequence
// number and DH-bound proof so observed pending polls cannot be replayed (S2-08).
type DeviceCodePollReq struct {
	RequestID    string `json:"request_id"`
	CallerEphPub []byte `json:"caller_eph_pub"`
	PollSeq      uint64 `json:"poll_seq"`
	PollProof    []byte `json:"poll_proof"`
}

// DeviceCodeRedeemReq completes single-use ticket redemption using a fresh
// challenge-response proof bound to the host's post-approval RedeemNonce (S2-08).
type DeviceCodeRedeemReq struct {
	RequestID    string `json:"request_id"`
	CallerEphPub []byte `json:"caller_eph_pub"`
	RedeemNonce  []byte `json:"redeem_nonce"`
	RedeemProof  []byte `json:"redeem_proof"`
}

// DisklessReleaseReq lets a diskless one-shot exec caller cleanly release its
// own active generation upon child exit without disturbing any newer generation.
type DisklessReleaseReq struct {
	LeaseID      string `json:"lease_id"`
	Slot         string `json:"slot"`
	Fence        uint64 `json:"fence"`
	CallerEphPub []byte `json:"caller_eph_pub"`
	Proof        []byte `json:"proof"`
}

// ComputeDisklessReleaseProof computes the authenticated HMAC-SHA256 proof for
// releasing a diskless lease generation using the lease's X25519 sharedDH.
func ComputeDisklessReleaseProof(sharedDH, grantDigest []byte, leaseID, slot string, fence uint64) ([]byte, error) {
	if len(sharedDH) != 32 || len(grantDigest) != sha256.Size {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid key or digest length for diskless release proof")
	}
	key, err := hkdf.Key(sha256.New, sharedDH, grantDigest, "device-slot-v1|diskless-release", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive diskless release key: %v", err)
	}
	var msg []byte
	msg = append(msg, "device-slot-diskless-release-v1\x00"...)
	msg = appendLenStr(msg, leaseID)
	msg = appendLenStr(msg, slot)
	msg = appendU64(msg, fence)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil), nil
}

// TunnelOpenRelayResponse acknowledges on-demand Goal 04 WSS relay activation
// for an active TransportAuto lease after direct discovery fails or falls back.
type TunnelOpenRelayResponse struct {
	Slot    string `json:"slot"`
	LeaseID string `json:"lease_id"`
	Fence   uint64 `json:"fence"`
	Ready   bool   `json:"ready"`
}

// DisklessOpenRelayReq requests on-demand Goal 04 WSS relay activation for a
// diskless TransportAuto lease authenticated with its DH-bound HMAC proof.
type DisklessOpenRelayReq struct {
	LeaseID      string `json:"lease_id"`
	Slot         string `json:"slot"`
	Fence        uint64 `json:"fence"`
	CallerEphPub []byte `json:"caller_eph_pub"`
	Proof        []byte `json:"proof"`
}

// ComputeDisklessOpenRelayProof computes the authenticated HMAC-SHA256 proof
// for activating Goal 04 WSS relay fallback on a diskless TransportAuto lease.
func ComputeDisklessOpenRelayProof(sharedDH, grantDigest []byte, leaseID, slot string, fence uint64) ([]byte, error) {
	if len(sharedDH) != 32 || len(grantDigest) != sha256.Size {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid key or digest length for diskless open-relay proof")
	}
	key, err := hkdf.Key(sha256.New, sharedDH, grantDigest, "device-slot-v1|diskless-open-relay", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "derive diskless open-relay key: %v", err)
	}
	var msg []byte
	msg = append(msg, "device-slot-diskless-open-relay-v1\x00"...)
	msg = appendLenStr(msg, leaseID)
	msg = appendLenStr(msg, slot)
	msg = appendU64(msg, fence)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(msg)
	return mac.Sum(nil), nil
}
