package lend

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	msgTypeShareGrant = "share_grant"
	shareSigChannel   = "sig"
)

// ValidForShare reports whether r is permitted for `device-slot share`
// (explicit subset of view, interact, or debug; empty/unknown/full/info fail closed).
func (r Rights) ValidForShare() bool {
	return r == RightsView || r == RightsInteract || r == RightsDebug
}

// ShareRequest holds per-job operator grant parameters read strictly from stdin
// by `device-slot share` (v0.5.0 spec §5 S3, Goal 04).
type ShareRequest struct {
	Serial           string        `json:"serial"`
	TransportID      uint64        `json:"transport_id"`
	Rights           Rights        `json:"rights"`
	TTLSec           int           `json:"ttl_sec"`
	CallerPubKey     []byte        `json:"caller_pub_key"`
	CallerDataPubKey []byte        `json:"caller_data_pub_key"`
	Broker           string        `json:"broker"`
	Transport        TransportMode `json:"transport,omitempty"`
	STUN             *bool         `json:"stun,omitempty"`
}

// EffectiveSTUN reports whether the grant request allows STUN (default true).
func (r ShareRequest) EffectiveSTUN() bool {
	if r.STUN == nil {
		return true
	}
	return *r.STUN
}

// CallerFingerprint returns the 16-hex-char SHA-256 prefix of CallerPubKey.
func (r ShareRequest) CallerFingerprint() string {
	return tunnel.KeyFingerprint(r.CallerPubKey)
}

// ParseShareRequest strictly decodes and validates a ShareRequest JSON object.
func ParseShareRequest(raw []byte) (ShareRequest, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxMessageBytes {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant stdin JSON is empty or exceeds %d bytes", MaxMessageBytes)
	}
	if err := checkNoDuplicateJSONKeys(trimmed); err != nil {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "invalid share grant JSON: %s", envelope.As(err).Message)
	}
	var req ShareRequest
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "parse share grant JSON: %v", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "trailing data in share grant JSON")
	}
	return req.Normalize()
}

// Normalize validates every bound of ShareRequest and returns a canonical copy.
func (r ShareRequest) Normalize() (ShareRequest, error) {
	if r.Serial == "" || sanitize.Check(sanitize.ID, r.Serial) != "" {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant requires a valid device serial")
	}
	if r.TransportID == 0 {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant requires positive upstream transport_id")
	}
	if !r.Rights.ValidForShare() {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant rights %q must be one of view, interact, or debug", r.Rights)
	}
	minSec := int(MinLeaseTTL / time.Second)
	maxSec := int(MaxLeaseTTL / time.Second)
	if r.TTLSec < minSec || r.TTLSec > maxSec {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant ttl_sec %d outside [%d, %d]", r.TTLSec, minSec, maxSec)
	}
	if len(r.CallerPubKey) != ed25519.PublicKeySize {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "share grant requires 32-byte ed25519 caller_pub_key")
	}
	if err := validateUsableX25519PubKey(r.CallerDataPubKey, "caller data"); err != nil {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "%s", envelope.As(err).Message)
	}
	canonBroker, err := NormalizeBrokerURL(r.Broker)
	if err != nil {
		return ShareRequest{}, err
	}
	r.Broker = canonBroker
	if r.Transport == "" {
		r.Transport = TransportAuto
	} else {
		tm, err := ParseTransportMode(string(r.Transport))
		if err != nil {
			return ShareRequest{}, err
		}
		r.Transport = tm
	}
	if r.STUN != nil {
		v := *r.STUN
		r.STUN = &v
	}
	return r, nil
}

// ComputeShareGrantDigest computes the domain-separated SHA-256 commitment for
// a `device-slot share` ticket.
func ComputeShareGrantDigest(p GrantDigestParams) ([]byte, error) {
	if !v2RIDRe.MatchString(p.RID) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires valid rid")
	}
	if canon, err := NormalizeBrokerURL(p.BrokerID); err != nil || canon != p.BrokerID {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires canonical broker_id")
	}
	if len(p.CallerPub) != ed25519.PublicKeySize || len(p.HostPubKey) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires 32-byte ed25519 keys")
	}
	if err := validateUsableX25519PubKey(p.CallerDataPub, "caller data"); err != nil {
		return nil, err
	}
	if err := validateUsableX25519PubKey(p.HostDataPub, "host data"); err != nil {
		return nil, err
	}
	if sanitize.Check(sanitize.ID, p.Serial) != "" || sanitize.Check(sanitize.ID, p.LeaseID) != "" {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires valid serial and lease_id")
	}
	if p.TransportID == 0 || p.Fence == 0 || p.IssuedAtUnix <= 0 || p.ExpiresAtUnix <= p.IssuedAtUnix {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires positive transport_id, fence, and lifetime")
	}
	if p.RightsVersion != RightsVersion || !p.Rights.ValidForShare() {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires valid share rights")
	}
	if sanitize.Check(sanitize.ID, p.DataRouteID) != "" || p.DataRouteID == p.RID {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires fresh opaque data_route_id")
	}
	if !p.EffectiveTransport.Valid() {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant digest requires valid effective_transport")
	}

	var b []byte
	b = append(b, "device-slot-share-grant-v1\x00"...)
	b = appendLenStr(b, p.RID)
	b = appendLenStr(b, p.BrokerID)
	b = appendLenBytes(b, p.CallerPub)
	b = appendLenBytes(b, p.CallerDataPub)
	b = appendLenBytes(b, p.HostDataPub)
	b = appendLenBytes(b, p.HostPubKey)
	b = appendLenStr(b, p.Serial)
	b = appendU64(b, p.TransportID)
	b = appendU32(b, p.RightsVersion)
	b = appendLenStr(b, string(p.Rights))
	b = appendLenStr(b, p.LeaseID)
	b = appendU64(b, p.Fence)
	b = appendU64(b, uint64(p.IssuedAtUnix))
	b = appendU64(b, uint64(p.ExpiresAtUnix))
	b = appendLenStr(b, p.DataRouteID)
	b = appendLenStr(b, string(p.EffectiveTransport))
	b = appendBool(b, p.EffectiveSTUN)
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// BuildSignedShareGrant mints fresh per-share host keys (Hsk, Xh), computes
// the share GrantDigest, signs tunnel.Ticket with Hsk, and returns the Grant
// plus host-only private keys kept strictly in process memory.
func BuildSignedShareGrant(req ShareRequest, spec GrantSpec, transportID uint64) (*Grant, ed25519.PrivateKey, *ecdh.PrivateKey, error) {
	req, err := req.Normalize()
	if err != nil {
		return nil, nil, nil, err
	}
	if transportID == 0 || transportID != req.TransportID {
		return nil, nil, nil, envelope.New(envelope.CodeSlotOffline, "share transport_id mismatch")
	}
	if spec.TTL < MinLeaseTTL || spec.TTL > MaxLeaseTTL {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "share ttl %s out of bounds", spec.TTL)
	}
	effTransport, err := IntersectTransport(req.Transport, spec.OwnerTransport)
	if err != nil {
		return nil, nil, nil, err
	}
	ownerSTUN := true
	if spec.OwnerSTUN != nil {
		ownerSTUN = *spec.OwnerSTUN
	}
	effSTUN := IntersectSTUN(req.EffectiveSTUN(), ownerSTUN)
	caps, err := req.Rights.Capabilities()
	if err != nil {
		return nil, nil, nil, err
	}
	now := spec.IssuedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	issuedUnix := now.UTC().Unix()
	expiresUnix := issuedUnix + int64(spec.TTL/time.Second)
	if expiresUnix <= issuedUnix {
		return nil, nil, nil, envelope.New(envelope.CodeInvalidInput, "share deadline must be after issued_at")
	}

	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		return nil, nil, nil, err
	}
	hostEphPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return nil, nil, nil, err
	}
	var ridBuf, drBuf [16]byte
	if _, err := io.ReadFull(rand.Reader, ridBuf[:]); err != nil {
		return nil, nil, nil, envelope.New(envelope.CodeInternal, "generate share rid: %v", err)
	}
	rid := hex.EncodeToString(ridBuf[:])
	dataRouteID := spec.DataRouteID
	if dataRouteID == "" {
		if _, err := io.ReadFull(rand.Reader, drBuf[:]); err != nil {
			return nil, nil, nil, envelope.New(envelope.CodeInternal, "generate share data route id: %v", err)
		}
		dataRouteID = "dr-" + hex.EncodeToString(drBuf[:])
	}
	hostID := "share-" + tunnel.KeyFingerprint(hostPub)

	digest, err := ComputeShareGrantDigest(GrantDigestParams{
		RID:                rid,
		BrokerID:           req.Broker,
		CallerPub:          req.CallerPubKey,
		CallerDataPub:      req.CallerDataPubKey,
		HostDataPub:        hostEphPriv.PublicKey().Bytes(),
		HostPubKey:         hostPub,
		Serial:             req.Serial,
		TransportID:        transportID,
		RightsVersion:      RightsVersion,
		Rights:             req.Rights,
		LeaseID:            spec.LeaseID,
		Fence:              spec.Fence,
		IssuedAtUnix:       issuedUnix,
		ExpiresAtUnix:      expiresUnix,
		DataRouteID:        dataRouteID,
		EffectiveTransport: effTransport,
		EffectiveSTUN:      effSTUN,
	})
	if err != nil {
		return nil, nil, nil, err
	}

	return signTicketGrant(msgTypeShareGrant, rid, req.Broker, hostID, req.Serial, req.Serial, "share", spec.LeaseID, spec.Fence, req.Rights, caps, hostPub, hostPriv, hostEphPriv, req.CallerDataPubKey, digest, issuedUnix, expiresUnix, transportID, dataRouteID, effTransport, effSTUN, spec.DeviceProps)
}

// ParseShareGrantJSON strictly parses either a raw share Grant JSON object or a
// `device-slot share --json` success envelope wrapping one in `.data`.
func ParseShareGrantJSON(raw []byte) (*Grant, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxMessageBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "share grant payload is empty or exceeds %d bytes", MaxMessageBytes)
	}
	if err := checkNoDuplicateJSONKeys(trimmed); err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid share grant JSON")
	}
	grantRaw := trimmed
	if rawOK, hasOK := top["ok"]; hasOK {
		var okVal bool
		var ver int
		if err := json.Unmarshal(rawOK, &okVal); err != nil || !okVal {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant envelope is not a valid ok:true v1 response")
		}
		if err := json.Unmarshal(top["v"], &ver); err != nil || ver != envelope.Version || len(top["data"]) == 0 {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "share grant envelope is not a valid ok:true v1 response")
		}
		grantRaw = top["data"]
	}
	var grant Grant
	if err := decodeStrictJSON(grantRaw, &grant); err != nil {
		return nil, err
	}
	return &grant, nil
}

// VerifyShareGrant validates every cryptographic and policy binding of a signed
// share Grant against the Caller's own in-memory public keys.
func VerifyShareGrant(grant *Grant, callerPub ed25519.PublicKey, callerDataPub []byte, expectedBroker string, requestedTransport TransportMode, now time.Time) error {
	if grant == nil || grant.Type != msgTypeShareGrant || grant.Version != ProtocolVersion {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid share grant envelope")
	}
	if !v2RIDRe.MatchString(grant.RID) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid rid in share grant")
	}
	canonBroker, err := NormalizeBrokerURL(grant.BrokerID)
	if err != nil || canonBroker != grant.BrokerID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid broker_id in share grant")
	}
	if expectedBroker != "" && canonBroker != expectedBroker {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share grant broker_id does not match --broker")
	}
	if sanitize.Check(sanitize.ID, grant.DataRouteID) != "" || grant.DataRouteID == grant.RID {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid data_route_id in share grant")
	}
	if !grant.EffectiveTransport.Valid() {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid effective_transport %q in share grant", grant.EffectiveTransport)
	}
	if requestedTransport != "" && requestedTransport != TransportAuto && grant.EffectiveTransport != requestedTransport {
		return envelope.New(envelope.CodeCapabilityUnsupported, "share grant effective_transport %q conflicts with requested %q", grant.EffectiveTransport, requestedTransport)
	}
	if len(grant.HostPubKey) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "invalid host_pub in share grant")
	}
	if grant.Ticket == nil {
		return envelope.New(envelope.CodeTicketInvalid, "share grant missing ticket")
	}
	if err := tunnel.VerifyTicket(grant.Ticket, ed25519.PublicKey(grant.HostPubKey), now); err != nil {
		return err
	}
	tk := grant.Ticket
	if tk.Executor != "share" || !tk.Diskless || tk.CallerLabel != tunnel.UnverifiedRemoteCallerLabel {
		return envelope.New(envelope.CodeApprovalBindingFailed, "ticket is not a valid share grant")
	}
	if tk.TransportID == 0 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket missing upstream transport_id")
	}
	if !Rights(tk.Rights).ValidForShare() {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket rights %q not allowed", tk.Rights)
	}
	if subtle.ConstantTimeCompare(tk.CallerPubKey, callerDataPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket caller key does not match this caller")
	}
	if err := validateUsableX25519PubKey(tk.HostEphPubKey, "host data"); err != nil {
		return err
	}
	if tk.ExpiresAtUnix-tk.IssuedAtUnix > int64(MaxLeaseTTL/time.Second) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket ttl exceeds hard cap")
	}
	if !now.IsZero() && tk.IssuedAtUnix > now.Unix()+int64(ProviderClockSkew/time.Second) {
		return envelope.New(envelope.CodeTicketInvalid, "share ticket issued_at is too far in the future")
	}
	wantDigest, err := ComputeShareGrantDigest(GrantDigestParams{
		RID:                grant.RID,
		BrokerID:           grant.BrokerID,
		CallerPub:          callerPub,
		CallerDataPub:      callerDataPub,
		HostDataPub:        tk.HostEphPubKey,
		HostPubKey:         grant.HostPubKey,
		Serial:             tk.Serial,
		TransportID:        tk.TransportID,
		RightsVersion:      tk.RightsVersion,
		Rights:             Rights(tk.Rights),
		LeaseID:            tk.LeaseID,
		Fence:              tk.Fence,
		IssuedAtUnix:       tk.IssuedAtUnix,
		ExpiresAtUnix:      tk.ExpiresAtUnix,
		DataRouteID:        grant.DataRouteID,
		EffectiveTransport: grant.EffectiveTransport,
		EffectiveSTUN:      grant.EffectiveSTUN,
	})
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(tk.GrantDigest, wantDigest) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket grant_digest mismatch")
	}
	return nil
}

// DialShareSignalingCaller builds a post-grant BootstrapResult for a verified
// share Grant. Under forced relay it makes zero signaling dials; under auto or
// direct it dials /v1/data?channel=sig outbound and completes mutually pinned
// TLS 1.3 (Csk <-> HostPubKey) before minting GrantedPath.
func DialShareSignalingCaller(ctx context.Context, dataDialer tunnel.DataChannelDialer, grant *Grant, callerPriv ed25519.PrivateKey, now time.Time) (*BootstrapResult, error) {
	return dialShareSignaling(ctx, false, dataDialer, grant, callerPriv, ed25519.PublicKey(grant.HostPubKey), tunnel.DefaultRelayDialTimeout, now)
}

func dialShareSignalingHost(ctx context.Context, dataDialer tunnel.DataChannelDialer, grant *Grant, hostPriv ed25519.PrivateKey, expectedCallerPub ed25519.PublicKey, timeout time.Duration, now time.Time) (*BootstrapResult, error) {
	return dialShareSignaling(ctx, true, dataDialer, grant, hostPriv, expectedCallerPub, timeout, now)
}

func dialShareSignaling(ctx context.Context, isHost bool, dataDialer tunnel.DataChannelDialer, grant *Grant, selfPriv ed25519.PrivateKey, peerPub ed25519.PublicKey, timeout time.Duration, now time.Time) (*BootstrapResult, error) {
	if grant == nil || grant.Ticket == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil share grant")
	}
	role := relayproto.RoleCaller
	if isHost {
		role = relayproto.RoleHost
	}
	if grant.EffectiveTransport == TransportRelay {
		return &BootstrapResult{Grant: grant, Token: newGrantedPath(role, grant)}, nil
	}
	if timeout <= 0 {
		timeout = tunnel.DefaultRelayDialTimeout
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, timeout)
	defer cancelDial()
	ws, err := dataDialer(dialCtx, grant.Ticket.LeaseID, shareSigChannel, role)
	if err != nil {
		return nil, err
	}
	sigCtx, cancelSig := context.WithCancel(ctx)
	rawConn := WSToNetConn(sigCtx, ws)
	closeWS := func() {
		cancelSig()
		_ = ws.CloseNow()
		_ = rawConn.Close()
	}
	var tlsCfg *tls.Config
	if isHost {
		tlsCfg, err = ProviderClientTLSConfig(selfPriv, peerPub, now)
	} else {
		tlsCfg, err = CallerServerTLSConfig(selfPriv, peerPub, now)
	}
	if err != nil {
		closeWS()
		return nil, err
	}
	var tlsConn *tls.Conn
	if isHost {
		tlsConn = tls.Client(rawConn, tlsCfg)
	} else {
		tlsConn = tls.Server(rawConn, tlsCfg)
	}
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		closeTLSConn(tlsConn)
		closeWS()
		return nil, wrapBootstrapErr("share signaling TLS handshake failed", err)
	}
	return &BootstrapResult{
		Grant:     grant,
		Token:     newGrantedPath(role, grant),
		Signaling: newSignalingConn(grant.RID, tlsConn, closeWS),
	}, nil
}

// RunShare executes one single-lease, outbound-only `device-slot share` session:
// validates grant parameters, reserves the exact (serial, transport_id) inside
// pool.lock with a new monotonic fence, writes mandatory audit.jsonl, signs the
// full Ticket bound to Caller's public keys, emits it via cfg.OnGrantIssued,
// dials the broker outbound only, serves the E2EE + screen session, and tears
// down cleanly on stdin EOF, SIGINT/SIGTERM, expiry, control revoke, or caller release.
func RunShare(ctx context.Context, req ShareRequest, cfg WorkerConfig) (WorkerResult, error) {
	if cfg.StateDir == "" {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "share requires stateDir")
	}
	if cfg.DiscoverDevices == nil || cfg.DialUpstream == nil || cfg.StartControl == nil {
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "share requires discovery, upstream dialer, and control starter")
	}
	req, err := req.Normalize()
	if err != nil {
		return WorkerResult{}, err
	}
	if len(cfg.ConfiguredBrokers) > 0 {
		if _, err := MatchConfiguredBroker(req.Broker, cfg.ConfiguredBrokers); err != nil {
			return WorkerResult{}, err
		}
	}
	ttl := time.Duration(req.TTLSec) * time.Second
	if maxTTL := cfg.effectiveMaxTTL(); ttl > maxTTL {
		return WorkerResult{}, envelope.New(envelope.CodeInvalidInput, "share ttl %s exceeds host max_ttl %s", ttl, maxTTL)
	}
	if _, err := IntersectTransport(req.Transport, cfg.effectiveTransport()); err != nil {
		return WorkerResult{}, err
	}
	caps, err := req.Rights.Capabilities()
	if err != nil {
		return WorkerResult{}, err
	}

	callerFP := req.CallerFingerprint()
	termCh := make(chan termSignal, 4)
	signalTerm := func(sig termSignal) {
		select {
		case termCh <- sig:
		default:
		}
	}
	barrierDone := make(chan struct{})
	var closeBarrierOnce sync.Once
	closeBarrier := func() { closeBarrierOnce.Do(func() { close(barrierDone) }) }
	var barrierErr error

	onControlRevoke := func(reason envelope.Code) error {
		cause, detail := CauseOwnerRevoked, "stopped via control socket"
		if reason == envelope.CodeLeaseExpired {
			cause, detail = CauseExpired, "lease deadline reached"
		}
		signalTerm(termSignal{cause: cause, detail: detail, code: reason})
		<-barrierDone
		return barrierErr
	}

	resSlot, err := reserveSlotInPool(
		ctx, cfg.StateDir, req.Serial, req.TransportID, callerFP, req.Broker,
		req.Rights, caps.Profile, ttl, cfg.poolLockTimeout(),
		cfg.now, cfg.NowMono, cfg.selfPID(), cfg.pidAlive,
		cfg.DiscoverDevices, cfg.StartControl, onControlRevoke, closeBarrier,
		true, true, "share", "share:",
	)
	if err != nil {
		return WorkerResult{}, err
	}

	rollbackLease := func(reason string) error {
		return rollbackReservedSlot(cfg, req.Serial, resSlot, callerFP, "share", "share-local", "share-operator", "share_rolled_back", caps.Profile, reason, closeBarrier)
	}

	ownerSTUN := cfg.effectiveSTUN()
	var grantProps map[string]string
	if req.Rights.AllowsADB() {
		grantProps = resSlot.deviceProps
	}
	grant, hostPriv, hostEphPriv, err := BuildSignedShareGrant(req, GrantSpec{
		Slot:           req.Serial,
		Serial:         req.Serial,
		Executor:       "share",
		LeaseID:        resSlot.leaseID,
		Fence:          resSlot.fence,
		Rights:         req.Rights,
		TTL:            ttl,
		IssuedAt:       resSlot.startedAt,
		OwnerTransport: cfg.effectiveTransport(),
		OwnerSTUN:      &ownerSTUN,
		DeviceProps:    grantProps,
	}, resSlot.transportID)
	if err != nil {
		if rbErr := rollbackLease("build_grant_failed"); rbErr != nil {
			return WorkerResult{}, envelope.New(envelope.CodeInternal, "%v (rollback failed: %v)", err, rbErr)
		}
		return WorkerResult{}, err
	}

	if aerr := appendSessionAudit(cfg, "share_granted", grant.Ticket.HostID, "share-operator", "share", callerFP, req.Serial, resSlot.leaseID, resSlot.fence, string(caps.Profile), []string{string(req.Rights)}, "", fmt.Sprintf("ttl=%ds transport_id=%d broker=%s", req.TTLSec, resSlot.transportID, req.Broker)); aerr != nil {
		if rbErr := rollbackLease("audit_persistence_failed"); rbErr != nil {
			return WorkerResult{}, envelope.New(envelope.CodeInternal, "persist share audit entry: %v (rollback failed: %v)", aerr, rbErr)
		}
		return WorkerResult{}, envelope.New(envelope.CodeInternal, "persist share audit entry: %v", aerr)
	}

	stopEOF := make(chan struct{})
	defer close(stopEOF)
	if cfg.CancelCh != nil {
		go func() {
			select {
			case <-cfg.CancelCh:
				signalTerm(termSignal{cause: CauseOwnerRevoked, detail: "stdin closed", code: envelope.CodePreempted})
			case <-stopEOF:
			}
		}()
	}

	resSlot.grant = grant
	resSlot.hostPriv = hostPriv
	resSlot.hostEphPriv = hostEphPriv
	resSlot.rights = req.Rights
	resSlot.ttl = ttl
	granted := &resSlot

	var onBeforeDial func() error
	if cfg.OnGrantIssued != nil {
		onBeforeDial = func() error {
			return cfg.OnGrantIssued(grant, ActiveLendInfo{
				LeaseID:       resSlot.leaseID,
				Serial:        req.Serial,
				Model:         resSlot.model,
				Fence:         resSlot.fence,
				Rights:        req.Rights,
				CallerFP:      callerFP,
				Broker:        req.Broker,
				StartedAt:     resSlot.startedAt,
				ExpiresAt:     resSlot.expiresWall,
				ControlSocket: store.LeaseControlSocket(cfg.StateDir, resSlot.leaseID),
			})
		}
	}

	return serveGrantedHostSession(ctx, cfg, req.Broker, callerFP, req.CallerPubKey, nil, func(dctx context.Context, dataDialer tunnel.DataChannelDialer) (*BootstrapResult, error) {
		return dialShareSignalingHost(dctx, dataDialer, grant, hostPriv, req.CallerPubKey, cfg.dataDialTimeout(), cfg.now())
	}, granted, termCh, signalTerm, closeBarrier, &barrierErr, "share", "", "share-operator", "share_ended", onBeforeDial)
}
