package lend

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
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
	var req ShareRequest
	if err := decodeStrictJSON(trimmed, &req); err != nil {
		return ShareRequest{}, envelope.New(envelope.CodeInvalidInput, "invalid share grant JSON: %s", envelope.As(err).Message)
	}
	return req.Normalize()
}

// Normalize validates every bound of ShareRequest and returns a canonical copy.
//
//go:noinline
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
	return computeGrantDigest(p, true)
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

	hostPub, hostPriv, hostEphPriv, dataRouteID, err := mintHostGrantKeys(spec.DataRouteID)
	if err != nil {
		return nil, nil, nil, err
	}
	var ridBuf [16]byte
	if _, err := io.ReadFull(rand.Reader, ridBuf[:]); err != nil {
		return nil, nil, nil, envelope.New(envelope.CodeInternal, "generate share rid: %v", err)
	}
	rid := hex.EncodeToString(ridBuf[:])
	hostID := "share-" + tunnel.KeyFingerprint(hostPub)

	platform, deviceKind, err := resolveGrantPlatformKind(spec.Platform, spec.DeviceKind, req.Serial)
	if err != nil {
		return nil, nil, nil, err
	}
	digest, err := ComputeShareGrantDigest(GrantDigestParams{
		RID:                rid,
		BrokerID:           req.Broker,
		CallerPub:          req.CallerPubKey,
		CallerDataPub:      req.CallerDataPubKey,
		HostDataPub:        hostEphPriv.PublicKey().Bytes(),
		HostPubKey:         hostPub,
		Platform:           platform,
		DeviceKind:         deviceKind,
		Serial:             req.Serial,
		TransportID:        transportID,
		RightsVersion:      RightsVersion,
		Rights:             req.Rights,
		AllowScreen:        caps.AllowScreen,
		AllowScreenInput:   caps.AllowScreenInput,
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

	return signTicketGrant(msgTypeShareGrant, rid, req.Broker, hostID, platform, deviceKind, req.Serial, req.Serial, "share", spec.LeaseID, spec.Fence, req.Rights, caps, hostPub, hostPriv, hostEphPriv, req.CallerPubKey, req.CallerDataPubKey, digest, issuedUnix, expiresUnix, transportID, dataRouteID, effTransport, effSTUN, spec.DeviceProps)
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
	tk, err := verifyGrantTicketCommon(grant, msgTypeShareGrant, callerDataPub, requestedTransport, now)
	if err != nil {
		return err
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
	if tk.Executor != "share" || tk.TransportID == 0 || !Rights(tk.Rights).ValidForShare() {
		return envelope.New(envelope.CodeApprovalBindingFailed, "ticket is not a valid share grant")
	}
	if tk.ExpiresAtUnix-tk.IssuedAtUnix > int64(MaxLeaseTTL/time.Second) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "share ticket ttl exceeds hard cap")
	}
	wantDigest, err := ComputeShareGrantDigest(GrantDigestParams{
		RID:                grant.RID,
		BrokerID:           grant.BrokerID,
		CallerPub:          callerPub,
		CallerDataPub:      callerDataPub,
		HostDataPub:        tk.HostEphPubKey,
		HostPubKey:         grant.HostPubKey,
		Platform:           tk.Platform,
		DeviceKind:         tk.DeviceKind,
		Serial:             tk.Serial,
		TransportID:        tk.TransportID,
		RightsVersion:      tk.RightsVersion,
		Rights:             Rights(tk.Rights),
		AllowScreen:        tk.Capabilities.AllowScreen,
		AllowScreenInput:   tk.Capabilities.AllowScreenInput,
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

//go:noinline
func dialShareSignaling(ctx context.Context, isHost bool, dataDialer tunnel.DataChannelDialer, grant *Grant, selfPriv ed25519.PrivateKey, peerPub ed25519.PublicKey, timeout time.Duration, now time.Time) (*BootstrapResult, error) {
	if grant == nil || grant.Ticket == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil share grant")
	}
	role := relayproto.RoleCaller
	if isHost {
		role = relayproto.RoleHost
	}
	if grant.EffectiveTransport == TransportRelay {
		return &BootstrapResult{Grant: grant, Token: newGrantedPath(role, grant, PurposeLend)}, nil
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
		Token:     newGrantedPath(role, grant, PurposeLend),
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
	lgate := newLeaseGate()

	onControlRevoke := func(reason envelope.Code) error {
		cause, detail := CauseOwnerRevoked, "stopped via control socket"
		if reason == envelope.CodeLeaseExpired {
			cause, detail = CauseExpired, "lease deadline reached"
		}
		signalTerm(termSignal{cause: cause, detail: detail, code: reason})
		lgate.recordStopCause(tunnel.CloseCause(cause))
		return lgate.Revoke(reason)
	}

	resSlot, err := reserveSlotInPool(ctx, reserveRequest{
		stateDir:            cfg.StateDir,
		serial:              req.Serial,
		expectedPlatform:    tunnel.PlatformAndroid,
		expectedTransportID: req.TransportID,
		callerFP:            callerFP,
		brokerURL:           req.Broker,
		rights:              req.Rights,
		requireScreen:       true,
		ttl:                 ttl,
		lockTimeout:         cfg.poolLockTimeout(),
		nowFn:               cfg.now,
		nowMono:             cfg.NowMono,
		selfPID:             cfg.selfPID(),
		pidAlive:            cfg.pidAlive,
		discover:            cfg.DiscoverDevices,
		startControl:        lgate.controlStarter(cfg.StartControl),
		onRevoke:            onControlRevoke,
		requireTransportID:  true,
		transport:           "share",
		ownerPrefix:         "share:",
	})
	if err != nil {
		return WorkerResult{}, err
	}

	rollbackLease := func(reason string) error {
		return rollbackReservedSlot(cfg, req.Serial, resSlot, callerFP, "share", "share-local", "share-operator", "share_rolled_back", caps.Profile, reason)
	}

	ownerSTUN := cfg.effectiveSTUN()
	var grantProps map[string]string
	if req.Rights.AllowsDeviceProps() {
		grantProps = resSlot.deviceProps
	}
	grant, hostPriv, hostEphPriv, err := BuildSignedShareGrant(req, GrantSpec{
		Platform:       resSlot.platform,
		DeviceKind:     resSlot.deviceKind,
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

	if aerr := appendSessionAudit(cfg, "share_granted", grant.Ticket.HostID, "share-operator", "share", callerFP, RedactedDeviceID(resSlot.platform, req.Serial), resSlot.platform, resSlot.deviceKind, leaseCodecFor(resSlot.platform, resSlot.caps), "", resSlot.leaseID, resSlot.fence, string(caps.Profile), []string{string(req.Rights)}, "", fmt.Sprintf("ttl=%ds transport_id=%d broker=%s", req.TTLSec, resSlot.transportID, req.Broker)); aerr != nil {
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
				ControlSocket: resolveControlSocketPath(resSlot.ctlSrv, cfg.StateDir, resSlot.leaseID),
			})
		}
	}

	return serveGrantedHostSession(ctx, cfg, req.Broker, callerFP, req.CallerPubKey, nil, func(dctx context.Context, dataDialer tunnel.DataChannelDialer) (*BootstrapResult, error) {
		return dialShareSignalingHost(dctx, dataDialer, grant, hostPriv, req.CallerPubKey, cfg.dataDialTimeout(), cfg.now())
	}, granted, termCh, signalTerm, lgate, "share", "", "share-operator", "share_ended", onBeforeDial)
}
