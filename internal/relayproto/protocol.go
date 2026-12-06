// Package relayproto defines the in-WebSocket control-plane message types and
// Ed25519 challenge-response authentication helpers shared by the routing-only
// broker, the outbound-only device host, and remote callers (spec §2).
//
// Security invariants enforced by internal/archtest:
//   - os/exec and process-start APIs are transitively unreachable.
//   - Dial-only: zero TCP, UDP, or HTTP listeners exist in this package.
package relayproto

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// Control WebSocket message types.
const (
	TypeChallenge     = "challenge"
	TypeHello         = "hello"
	TypeWelcome       = "welcome"
	TypeHostAnnounce  = "host_announce"
	TypeListSlotsReq  = "list_slots"
	TypeListSlotsResp = "list_slots_resp"
	TypeRouteReq      = "route_req"
	TypeRouteResp     = "route_resp"
	TypePreemptNotice = "preempt_notice"
)

// Control peer roles authenticated inside the control WebSocket.
const (
	RoleHost           = "host"
	RoleCaller         = "caller"
	RoleDisklessCaller = "diskless_caller"
)

// AnnouncedSlot is the advisory slot metadata a host daemon announces to the
// broker on connect and within 1 s of a broker restart (spec §2).
type AnnouncedSlot struct {
	HostID       string   `json:"host_id"`
	ID           string   `json:"id"`
	Serial       string   `json:"serial"`
	Platform     string   `json:"platform"`
	Kind         string   `json:"kind"`
	Role         string   `json:"role"`
	Label        string   `json:"label,omitempty"`
	State        string   `json:"state"`
	Absent       string   `json:"absent,omitempty"`
	Fence        uint64   `json:"fence"`
	Capabilities []string `json:"capabilities,omitempty"`
}

// HostSummary describes one connected host in broker status and slot listings.
type HostSummary struct {
	HostID    string          `json:"host_id"`
	HostPub   string          `json:"host_pub"` // base64 Ed25519 pubkey
	Slots     []AnnouncedSlot `json:"slots"`
	UpdatedAt string          `json:"updated_at"`
}

// ControlMessage is the JSON envelope exchanged over `<prefix>/v1/control`.
type ControlMessage struct {
	Type string `json:"type"`

	// Challenge / Welcome
	BrokerID string `json:"broker_id,omitempty"`
	Nonce    string `json:"nonce,omitempty"`
	OK       bool   `json:"ok,omitempty"`
	Code     string `json:"code,omitempty"`
	Error    string `json:"error,omitempty"`

	// Hello (in-WS authentication, spec §2)
	Role   string `json:"role,omitempty"`
	ID     string `json:"id,omitempty"`
	PubKey string `json:"pub_key,omitempty"` // base64 raw Ed25519 pubkey
	Sig    string `json:"sig,omitempty"`     // base64 Ed25519 sig over HelloSigningPayload
	Token  string `json:"token,omitempty"`   // revocable broker auth session token (callers)

	// HostAnnounce / ListSlotsResp
	HostID string          `json:"host_id,omitempty"`
	Slots  []AnnouncedSlot `json:"slots,omitempty"`
	Hosts  []HostSummary   `json:"hosts,omitempty"`

	// RouteReq / RouteResp (opaque control routing; host verifies payload signatures)
	RequestID  string          `json:"request_id,omitempty"`
	TargetHost string          `json:"target_host,omitempty"`
	Kind       string          `json:"kind,omitempty"`
	SenderRole string          `json:"sender_role,omitempty"`
	SenderID   string          `json:"sender_id,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`

	// PreemptNotice (best-effort; host fence is authoritative)
	LeaseID string `json:"lease_id,omitempty"`
	Fence   uint64 `json:"fence,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// HelloSigningPayload returns the exact domain-separated bytes signed by a host
// or enrolled caller during the in-WebSocket challenge-response handshake.
func HelloSigningPayload(brokerID, nonce, role, id string) []byte {
	return []byte("device-slot-broker-hello-v1\x00" + brokerID + "\x00" + nonce + "\x00" + role + "\x00" + id)
}

// SignHello signs a control WebSocket challenge with priv.
func SignHello(priv ed25519.PrivateKey, brokerID, nonce, role, id string) (pubB64, sigB64 string) {
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, HelloSigningPayload(brokerID, nonce, role, id))
	return base64.StdEncoding.EncodeToString(pub), base64.StdEncoding.EncodeToString(sig)
}

// VerifyHello verifies a peer's in-WebSocket Ed25519 challenge signature.
func VerifyHello(pubB64, sigB64, brokerID, nonce, role, id string) (ed25519.PublicKey, bool) {
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubB64))
	if err != nil || len(pubRaw) != ed25519.PublicKeySize {
		return nil, false
	}
	sigRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(sigB64))
	if err != nil || len(sigRaw) != ed25519.SignatureSize {
		return nil, false
	}
	pub := ed25519.PublicKey(pubRaw)
	if !ed25519.Verify(pub, HelloSigningPayload(brokerID, nonce, role, id), sigRaw) {
		return nil, false
	}
	return pub, true
}

// LoginSigningPayload returns the domain-separated bytes signed by a caller
// when requesting a revocable broker auth session token (`auth login`).
func LoginSigningPayload(principal string, tsUnix int64, nonce string) []byte {
	return []byte("device-slot-broker-login-v1\x00" + principal + "\x00" + nonce + "\x00" + jsonInt(tsUnix))
}

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
