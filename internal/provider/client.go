package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/tunnel"
)

const defaultPollInterval = 150 * time.Millisecond

// RemoteClientConfig configures an enrolled caller's control & tunnel client.
type RemoteClientConfig struct {
	BrokerURL       string
	Principal       string
	PrivKey         ed25519.PrivateKey
	Token           string
	ExpectedHostPub ed25519.PublicKey
	HTTPClient      *http.Client
	DialData        tunnel.DataChannelDialer
	Now             func() time.Time
}

// RemoteClient talks to a remote host through a routing-only broker as an
// enrolled principal. Every returned Ticket is strictly verified against the
// pinned ExpectedHostPub (spec §2, S1-03).
type RemoteClient struct {
	cfg      RemoteClientConfig
	ctrl     *relayproto.ControlClient
	dialData tunnel.DataChannelDialer
}

// DialRemoteClient dials `<broker>/v1/control` and authenticates as RoleCaller.
func DialRemoteClient(ctx context.Context, cfg RemoteClientConfig) (*RemoteClient, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if len(cfg.PrivKey) != ed25519.PrivateKeySize {
		return nil, envelope.New(envelope.CodeTicketInvalid, "remote caller requires a 64-byte ed25519 private key")
	}
	dialData := cfg.DialData
	if dialData == nil {
		var err error
		dialData, err = tunnel.NewBrokerDataDialer(cfg.BrokerURL, cfg.HTTPClient)
		if err != nil {
			return nil, err
		}
	}
	ctrl, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL:  cfg.BrokerURL,
		Role:       relayproto.RoleCaller,
		ID:         cfg.Principal,
		PrivKey:    cfg.PrivKey,
		Token:      cfg.Token,
		HTTPClient: cfg.HTTPClient,
	})
	if err != nil {
		return nil, err
	}
	return &RemoteClient{
		cfg:      cfg,
		ctrl:     ctrl,
		dialData: dialData,
	}, nil
}

// Close closes the underlying control WebSocket.
func (c *RemoteClient) Close() error {
	if c == nil || c.ctrl == nil {
		return nil
	}
	return c.ctrl.Close()
}

// ListSlots queries the broker's advisory slot table.
func (c *RemoteClient) ListSlots(ctx context.Context) ([]relayproto.HostSummary, []relayproto.AnnouncedSlot, error) {
	return c.ctrl.ListSlots(ctx)
}

// Preview signs and routes a read-only lease_preview request (`lease --broker
// ... --dry-run`, spec §8.3, S3-06), verifying full caller, executor, slot,
// and takeover resolution plus pinned host identity without mutating state.
func (c *RemoteClient) Preview(ctx context.Context, targetHost string, req SignedControlRequest) (*LeasePreviewResponse, error) {
	req.Kind = KindLeasePreview
	req.HostID = targetHost
	req.Principal = c.cfg.Principal
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindLeasePreview, req)
	if err != nil {
		return nil, err
	}
	var out LeasePreviewResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "parse lease_preview response: %v", err)
	}
	if err := VerifyLeasePreview(out, c.cfg.ExpectedHostPub, targetHost, req.Nonce, c.cfg.Principal, req.Slot, req.Executor); err != nil {
		return nil, err
	}
	return &out, nil
}

// Acquire signs and routes a direct lease_acquire request and verifies the
// host-signed Ticket against ExpectedHostPub.
func (c *RemoteClient) Acquire(ctx context.Context, targetHost string, req SignedControlRequest) (*LeaseGrantResponse, error) {
	req.Kind = KindLeaseAcquire
	req.HostID = targetHost
	req.Principal = c.cfg.Principal
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindLeaseAcquire, req)
	if err != nil {
		return nil, err
	}
	var out LeaseGrantResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "parse lease_acquire response: %v", err)
	}
	if err := c.verifyGrantedTicket(out.Ticket, req.Slot, req.Executor); err != nil {
		return nil, err
	}
	return &out, nil
}

// Takeover signs and routes an explicit generation-named lease_takeover (§4.1)
// and verifies the returned Ticket against ExpectedHostPub.
func (c *RemoteClient) Takeover(ctx context.Context, targetHost string, req SignedControlRequest) (*LeaseGrantResponse, error) {
	req.Kind = KindLeaseTakeover
	req.HostID = targetHost
	req.Principal = c.cfg.Principal
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindLeaseTakeover, req)
	if err != nil {
		return nil, err
	}
	var out LeaseGrantResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "parse lease_takeover response: %v", err)
	}
	if err := c.verifyGrantedTicket(out.Ticket, req.Slot, req.Executor); err != nil {
		return nil, err
	}
	return &out, nil
}

// Renew extends an active renewable lease.
func (c *RemoteClient) Renew(ctx context.Context, targetHost, slot, leaseID string, fence uint64, ttlSec int) (*LeaseRenewResponse, error) {
	req := SignedControlRequest{
		Kind:      KindLeaseRenew,
		HostID:    targetHost,
		Principal: c.cfg.Principal,
		Slot:      slot,
		LeaseID:   leaseID,
		Fence:     fence,
		TTLSec:    ttlSec,
	}
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindLeaseRenew, req)
	if err != nil {
		return nil, err
	}
	var out LeaseRenewResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse lease_renew response: %v", err)
	}
	if out.Ticket != nil {
		if err := c.verifyGrantedTicket(out.Ticket, slot, ""); err != nil {
			return nil, err
		}
	}
	return &out, nil
}

// RenewSession renews the lease on targetHost AND attaches the host-signed
// renewed Ticket to the live RemoteSession so both yamux and conn-per-stream
// transports continue opening streams seamlessly past the original expiry (S2-07).
func (c *RemoteClient) RenewSession(ctx context.Context, sess *tunnel.RemoteSession, targetHost string, ttlSec int) (*LeaseRenewResponse, error) {
	if sess == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil RemoteSession")
	}
	meta := sess.LeaseInfo()
	resp, err := c.Renew(ctx, targetHost, meta.Slot, meta.LeaseID, meta.Fence, ttlSec)
	if err != nil {
		return nil, err
	}
	if resp.Ticket != nil {
		if err := sess.UpdateTicket(resp.Ticket, c.cfg.Now()); err != nil {
			return nil, err
		}
	}
	return resp, nil
}

// Release releases a specific (leaseID, fence) generation on targetHost.
func (c *RemoteClient) Release(ctx context.Context, targetHost, slot, leaseID string, fence uint64) (*LeaseReleaseResponse, error) {
	req := SignedControlRequest{
		Kind:      KindLeaseRelease,
		HostID:    targetHost,
		Principal: c.cfg.Principal,
		Slot:      slot,
		LeaseID:   leaseID,
		Fence:     fence,
	}
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindLeaseRelease, req)
	if err != nil {
		return nil, err
	}
	var out LeaseReleaseResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse lease_release response: %v", err)
	}
	return &out, nil
}

// OpenRelay notifies targetHost to activate its Goal 04 WSS broker data
// rendezvous on demand for an active TransportAuto lease (Goal 05 S2/S4).
func (c *RemoteClient) OpenRelay(ctx context.Context, targetHost, slot, leaseID string, fence uint64) (*TunnelOpenRelayResponse, error) {
	req := SignedControlRequest{
		Kind:      KindTunnelOpenRelay,
		HostID:    targetHost,
		Principal: c.cfg.Principal,
		Slot:      slot,
		LeaseID:   leaseID,
		Fence:     fence,
	}
	if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
		return nil, err
	}
	resp, err := c.routeSigned(ctx, targetHost, KindTunnelOpenRelay, req)
	if err != nil {
		return nil, err
	}
	var out TunnelOpenRelayResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse tunnel_open_relay response: %v", err)
	}
	return &out, nil
}

// ConnectAutoTunnel negotiates direct (tsnet) or wss relay data transport
// according to cfg.Mode (spec §2) and returns a caller-side RemoteSession plus
// its initial underlay-evidenced TransportReport.
func (c *RemoteClient) ConnectAutoTunnel(ctx context.Context, tk *tunnel.Ticket, cfg tunnel.AutoTransportConfig) (*tunnel.RemoteSession, *tunnel.TransportReport, error) {
	if cfg.Relay.DialData == nil {
		cfg.Relay.DialData = c.dialData
	}
	if cfg.Now == nil {
		cfg.Now = c.cfg.Now
	}
	if cfg.Relay.Now == nil {
		cfg.Relay.Now = c.cfg.Now
	}
	if cfg.Mode == tunnel.TransportAuto && cfg.PrepareRelay == nil && tk != nil {
		cfg.PrepareRelay = func(pctx context.Context) error {
			_, err := c.OpenRelay(pctx, tk.HostID, tk.Slot, tk.LeaseID, tk.Fence)
			return err
		}
	}
	tr, rep, obs, err := tunnel.DialAutoTransport(ctx, tk, tunnel.CallerAuth{
		Ed25519Priv:     c.cfg.PrivKey,
		ExpectedHostPub: c.cfg.ExpectedHostPub,
	}, cfg)
	if err != nil {
		return nil, rep, err
	}
	sess := tunnel.NewRemoteSessionWithTransport(tk, tr, rep, obs)
	return sess, sess.TransportReport(), nil
}

// ConnectTunnel dials the E2EE data tunnel for tk and returns a caller-side
// adbbridge.LeaseSession (*tunnel.RemoteSession).
func (c *RemoteClient) ConnectTunnel(ctx context.Context, tk *tunnel.Ticket, muxCfg tunnel.MuxConfig) (*tunnel.RemoteSession, error) {
	if muxCfg.DialData == nil {
		muxCfg.DialData = c.dialData
	}
	if muxCfg.Now == nil {
		muxCfg.Now = c.cfg.Now
	}
	tr, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
		Ed25519Priv:     c.cfg.PrivKey,
		ExpectedHostPub: c.cfg.ExpectedHostPub,
	}, muxCfg)
	if err != nil {
		return nil, err
	}
	return tunnel.NewRemoteSession(tk, tr), nil
}

func (c *RemoteClient) verifyGrantedTicket(tk *tunnel.Ticket, wantSlot, wantExecutor string) error {
	if err := tunnel.VerifyTicket(tk, c.cfg.ExpectedHostPub, c.cfg.Now()); err != nil {
		return err
	}
	if wantSlot != "" && tk.Slot != wantSlot {
		return envelope.New(envelope.CodeApprovalBindingFailed, "granted ticket slot %q does not match requested %q", tk.Slot, wantSlot)
	}
	if wantExecutor != "" && tk.Executor != wantExecutor {
		return envelope.New(envelope.CodeApprovalBindingFailed, "granted ticket executor %q does not match requested %q", tk.Executor, wantExecutor)
	}
	if tk.Diskless || tk.Principal != c.cfg.Principal {
		return envelope.New(envelope.CodeApprovalBindingFailed, "granted ticket principal %q does not match caller %q", tk.Principal, c.cfg.Principal)
	}
	pub := c.cfg.PrivKey.Public().(ed25519.PublicKey)
	if subtle.ConstantTimeCompare(tk.CallerPubKey, pub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "granted ticket caller key does not match enrolled caller")
	}
	return nil
}

func (c *RemoteClient) routeSigned(ctx context.Context, targetHost, kind string, payload any) (relayproto.ControlMessage, error) {
	msg, err := c.ctrl.Route(ctx, targetHost, kind, payload)
	if err != nil {
		return relayproto.ControlMessage{}, err
	}
	if !msg.OK {
		return relayproto.ControlMessage{}, routeErr(msg)
	}
	return msg, nil
}

func routeErr(msg relayproto.ControlMessage) error {
	code := envelope.Code(msg.Code)
	if code == "" {
		code = envelope.CodeInternal
	}
	return envelope.New(code, "%s", msg.Error)
}

// --- Diskless / Device-code caller client (zero caller disk writes, §2.1) ---

// DeviceCodeRequest configures a host-approved device-code flow (§2.1).
// For pure diskless callers, Principal, PrivKey, and Token are all empty and
// ZERO files are read from or written to caller disk.
type DeviceCodeRequest struct {
	BrokerURL        string
	TargetHost       string
	ExpectedHostPub  ed25519.PublicKey
	Principal        string
	PrivKey          ed25519.PrivateKey
	Token            string
	Slot             string
	Executor         string
	Profile          adbproto.Profile
	EnrolledPackages []string
	ChromeDevTools   bool
	TTLSec           int
	OneShotExec      bool
	ReplaceLeaseID   string
	ReplaceFence     uint64
	AdvisoryCommand  string
	MuxMode          tunnel.MuxMode
	Transport        tunnel.TransportMode
	// IgnoredTrustClaim lets tests assert that smuggling trust_override has no effect.
	IgnoredTrustClaim string
	HTTPClient        *http.Client
	DialData          tunnel.DataChannelDialer
	Now               func() time.Time
	PollInterval      time.Duration
}

// DeviceCodeChallenge holds the verified device-code offer and the 80-bit
// DH-bound out-of-band SAS to display to the human BEFORE polling starts.
// All secret keys and unwrapped tickets live strictly in caller RAM.
type DeviceCodeChallenge struct {
	RequestID string          `json:"request_id"`
	HostID    string          `json:"host_id"`
	Slot      string          `json:"slot"`
	Executor  string          `json:"executor"`
	Code      string          `json:"code"` // 80-bit Crockford Base32 SAS (XXXX-XXXX-XXXX-XXXX)
	ExpiresAt string          `json:"expires_at"`
	Offer     DeviceCodeOffer `json:"offer"`

	cfg           DeviceCodeRequest
	ctrl          *relayproto.ControlClient
	dialData      tunnel.DataChannelDialer
	callerEphPriv *ecdh.PrivateKey
	sharedDH      []byte
	pollSeq       atomic.Uint64
}

// StartDeviceCode generates a fresh memory-only X25519 keypair, sends
// device_code_init through the broker, cryptographically verifies the host's
// signed offer (detecting broker key/scope/swap tampering immediately!), and
// computes the 80-bit DH-bound SAS. It returns BEFORE any polling occurs so
// the CLI can print the approval info before waiting (DONE WHEN (d)).
func StartDeviceCode(ctx context.Context, cfg DeviceCodeRequest) (*DeviceCodeChallenge, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	dialData := cfg.DialData
	if dialData == nil {
		var err error
		dialData, err = tunnel.NewBrokerDataDialer(cfg.BrokerURL, cfg.HTTPClient)
		if err != nil {
			return nil, err
		}
	}

	callerEphPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		return nil, err
	}

	role := relayproto.RoleDisklessCaller
	id := ""
	if cfg.Principal != "" {
		role = relayproto.RoleCaller
		id = cfg.Principal
	}
	ctrl, err := relayproto.DialControl(ctx, relayproto.DialConfig{
		BrokerURL:  cfg.BrokerURL,
		Role:       role,
		ID:         id,
		PrivKey:    cfg.PrivKey,
		Token:      cfg.Token,
		HTTPClient: cfg.HTTPClient,
	})
	if err != nil {
		return nil, err
	}

	initReq := DeviceCodeInitReq{
		Slot:              cfg.Slot,
		Executor:          cfg.Executor,
		Profile:           cfg.Profile,
		EnrolledPackages:  append([]string(nil), cfg.EnrolledPackages...),
		ChromeDevTools:    cfg.ChromeDevTools,
		TTLSec:            cfg.TTLSec,
		OneShotExec:       cfg.OneShotExec,
		ReplaceLeaseID:    cfg.ReplaceLeaseID,
		ReplaceFence:      cfg.ReplaceFence,
		AdvisoryCommand:   cfg.AdvisoryCommand,
		CallerEphPub:      callerEphPriv.PublicKey().Bytes(),
		MuxMode:           cfg.MuxMode,
		Transport:         cfg.Transport,
		IgnoredTrustClaim: cfg.IgnoredTrustClaim,
	}
	if cfg.Principal != "" {
		initReq.Principal = cfg.Principal
		if err := SignDeviceCodeInit(&initReq, cfg.PrivKey, cfg.Now()); err != nil {
			_ = ctrl.Close()
			return nil, err
		}
	}

	resp, err := ctrl.Route(ctx, cfg.TargetHost, KindDeviceCodeInit, initReq)
	if err != nil {
		_ = ctrl.Close()
		return nil, err
	}
	if !resp.OK {
		_ = ctrl.Close()
		return nil, routeErr(resp)
	}

	var offer DeviceCodeOffer
	if err := json.Unmarshal(resp.Payload, &offer); err != nil {
		_ = ctrl.Close()
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "parse device-code offer: %v", err)
	}

	wantProfile := cfg.Profile
	if wantProfile == "" {
		wantProfile = adbproto.ProfileFull
	}
	sharedDH, sas, err := VerifyDeviceCodeOffer(
		offer,
		callerEphPriv,
		cfg.ExpectedHostPub,
		cfg.Principal,
		cfg.Slot,
		cfg.Executor,
		wantProfile,
		cfg.TTLSec,
		cfg.ReplaceLeaseID,
		cfg.ReplaceFence,
		cfg.Now(),
	)
	if err != nil {
		_ = ctrl.Close()
		return nil, err
	}

	return &DeviceCodeChallenge{
		RequestID:     offer.RequestID,
		HostID:        offer.HostID,
		Slot:          offer.Grant.Slot,
		Executor:      offer.Grant.Executor,
		Code:          sas,
		ExpiresAt:     time.Unix(offer.ExpiresAtUnix, 0).UTC().Format(time.RFC3339),
		Offer:         offer,
		cfg:           cfg,
		ctrl:          ctrl,
		dialData:      dialData,
		callerEphPriv: callerEphPriv,
		sharedDH:      sharedDH,
	}, nil
}

// PollStatus performs one monotonic device_code_poll round-trip. It returns
// Status="pending" before approval and Status="ready" + a fresh RedeemNonce
// after approval without consuming single-use ticket delivery (S2-08).
func (c *DeviceCodeChallenge) PollStatus(ctx context.Context) (RedeemStatus, error) {
	seq := c.pollSeq.Add(1)
	pollProof, err := ComputePollProof(
		c.sharedDH,
		c.Offer.RequestID,
		c.callerEphPriv.PublicKey().Bytes(),
		c.Offer.HostPub,
		c.Offer.HostEphPub,
		GrantDigest(c.Offer.Grant),
		seq,
	)
	if err != nil {
		return RedeemStatus{}, err
	}
	req := DeviceCodePollReq{
		RequestID:    c.RequestID,
		CallerEphPub: c.callerEphPriv.PublicKey().Bytes(),
		PollSeq:      seq,
		PollProof:    pollProof,
	}
	resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindDeviceCodePoll, req)
	if err != nil {
		return RedeemStatus{}, err
	}
	if !resp.OK {
		return RedeemStatus{}, routeErr(resp)
	}
	var st RedeemStatus
	if err := json.Unmarshal(resp.Payload, &st); err != nil {
		return RedeemStatus{}, envelope.New(envelope.CodeApprovalBindingFailed, "parse device_code_poll response: %v", err)
	}
	return st, nil
}

// RedeemWithNonce completes the fresh challenge-response redemption bound to
// the host's post-approval redeemNonce, unwraps the Ticket strictly in caller
// RAM, and verifies it against the SAS-bound host key and GrantDigest (S2-08).
func (c *DeviceCodeChallenge) RedeemWithNonce(ctx context.Context, redeemNonce []byte) (*tunnel.Ticket, error) {
	wantDigest := GrantDigest(c.Offer.Grant)
	redeemProof, err := ComputeRedeemProof(
		c.sharedDH,
		c.Offer.RequestID,
		c.callerEphPriv.PublicKey().Bytes(),
		c.Offer.HostPub,
		c.Offer.HostEphPub,
		wantDigest,
		redeemNonce,
	)
	if err != nil {
		return nil, err
	}
	resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindDeviceCodeRedeem, DeviceCodeRedeemReq{
		RequestID:    c.RequestID,
		CallerEphPub: c.callerEphPriv.PublicKey().Bytes(),
		RedeemNonce:  redeemNonce,
		RedeemProof:  redeemProof,
	})
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, routeErr(resp)
	}
	var st RedeemStatus
	if err := json.Unmarshal(resp.Payload, &st); err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "parse device_code_redeem response: %v", err)
	}
	if st.Status != "approved" || len(st.WrappedTicket) == 0 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected device_code_redeem status %q", st.Status)
	}
	tk, err := UnwrapTicket(
		c.sharedDH,
		c.Offer.RequestID,
		c.callerEphPriv.PublicKey().Bytes(),
		c.Offer.HostPub,
		c.Offer.HostEphPub,
		wantDigest,
		st.WrappedTicket,
	)
	if err != nil {
		return nil, err
	}
	if err := tunnel.VerifyTicket(tk, c.Offer.HostPub, c.cfg.Now()); err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(tk.GrantDigest, wantDigest) != 1 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unwrapped ticket grant_digest does not match approved offer")
	}
	if tk.Slot != c.Offer.Grant.Slot || tk.Executor != c.Offer.Grant.Executor || tk.Capabilities.Profile != c.Offer.Grant.Profile {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unwrapped ticket scope does not match approved offer")
	}
	if c.Offer.Grant.ExpiresAtUnix > 0 && tk.ExpiresAtUnix != c.Offer.Grant.ExpiresAtUnix {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unwrapped ticket expiry does not match approved deadline")
	}
	if c.cfg.Principal != "" {
		if tk.Diskless || tk.Principal != c.cfg.Principal {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unwrapped ticket principal mismatch")
		}
	} else {
		if !tk.Diskless || subtle.ConstantTimeCompare(tk.CallerPubKey, c.callerEphPriv.PublicKey().Bytes()) != 1 {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unwrapped diskless ticket key binding mismatch")
		}
	}
	return tk, nil
}

// PollOnce performs a poll and, when the host signals "ready" with a fresh
// RedeemNonce, immediately executes RedeemWithNonce to unwrap and verify the
// Ticket strictly in caller RAM.
func (c *DeviceCodeChallenge) PollOnce(ctx context.Context) (*tunnel.Ticket, bool, error) {
	st, err := c.PollStatus(ctx)
	if err != nil {
		return nil, false, err
	}
	if st.Status == "pending" {
		return nil, false, nil
	}
	if st.Status != "ready" || len(st.RedeemNonce) != 16 {
		return nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected device_code_poll status %q", st.Status)
	}
	tk, err := c.RedeemWithNonce(ctx, st.RedeemNonce)
	if err != nil {
		return nil, false, err
	}
	return tk, true, nil
}

// Wait polls until the host approves the request, it expires/fails, or ctx is
// cancelled. Tickets stay strictly in caller memory and never touch disk.
func (c *DeviceCodeChallenge) Wait(ctx context.Context) (*tunnel.Ticket, error) {
	ticker := time.NewTicker(c.cfg.PollInterval)
	defer ticker.Stop()

	for {
		tk, ready, err := c.PollOnce(ctx)
		if err != nil {
			return nil, err
		}
		if ready {
			return tk, nil
		}
		if c.cfg.Now().Unix() >= c.Offer.ExpiresAtUnix {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "device-code request %s expired waiting for host approval", c.RequestID)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// OpenRelay notifies the host to activate its Goal 04 WSS broker data
// rendezvous on demand for an approved TransportAuto lease (Goal 05 S2/S4).
func (c *DeviceCodeChallenge) OpenRelay(ctx context.Context, tk *tunnel.Ticket) (*TunnelOpenRelayResponse, error) {
	if tk == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil ticket for open_relay")
	}
	if c.cfg.Principal != "" {
		req := SignedControlRequest{
			Kind:      KindTunnelOpenRelay,
			HostID:    tk.HostID,
			Principal: c.cfg.Principal,
			Slot:      tk.Slot,
			LeaseID:   tk.LeaseID,
			Fence:     tk.Fence,
		}
		if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
			return nil, err
		}
		resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindTunnelOpenRelay, req)
		if err != nil {
			return nil, err
		}
		if !resp.OK {
			return nil, routeErr(resp)
		}
		var out TunnelOpenRelayResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return nil, envelope.New(envelope.CodeInternal, "parse tunnel_open_relay response: %v", err)
		}
		return &out, nil
	}
	proof, err := ComputeDisklessOpenRelayProof(c.sharedDH, tk.GrantDigest, tk.LeaseID, tk.Slot, tk.Fence)
	if err != nil {
		return nil, err
	}
	resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindDisklessOpenRelay, DisklessOpenRelayReq{
		LeaseID:      tk.LeaseID,
		Slot:         tk.Slot,
		Fence:        tk.Fence,
		CallerEphPub: c.callerEphPriv.PublicKey().Bytes(),
		Proof:        proof,
	})
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, routeErr(resp)
	}
	var out TunnelOpenRelayResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse diskless_open_relay response: %v", err)
	}
	return &out, nil
}

// ConnectAutoTunnel negotiates direct (tsnet) or wss relay data transport
// for the approved in-memory Ticket according to cfg.Mode (spec §2).
func (c *DeviceCodeChallenge) ConnectAutoTunnel(ctx context.Context, tk *tunnel.Ticket, cfg tunnel.AutoTransportConfig) (*tunnel.RemoteSession, *tunnel.TransportReport, error) {
	if cfg.Relay.DialData == nil {
		cfg.Relay.DialData = c.dialData
	}
	if cfg.Now == nil {
		cfg.Now = c.cfg.Now
	}
	if cfg.Relay.Now == nil {
		cfg.Relay.Now = c.cfg.Now
	}
	if cfg.Mode == tunnel.TransportAuto && cfg.PrepareRelay == nil && tk != nil {
		cfg.PrepareRelay = func(pctx context.Context) error {
			_, err := c.OpenRelay(pctx, tk)
			return err
		}
	}
	auth := tunnel.CallerAuth{
		ExpectedHostPub: c.Offer.HostPub,
	}
	if c.cfg.Principal != "" {
		auth.Ed25519Priv = c.cfg.PrivKey
	} else {
		auth.DisklessX25519Priv = c.callerEphPriv
	}
	tr, rep, obs, err := tunnel.DialAutoTransport(ctx, tk, auth, cfg)
	if err != nil {
		return nil, rep, err
	}
	sess := tunnel.NewRemoteSessionWithTransport(tk, tr, rep, obs)
	return sess, sess.TransportReport(), nil
}

// ConnectTunnel opens the E2EE data tunnel bound to the approved in-memory
// Ticket and SAS-verified HostPub.
func (c *DeviceCodeChallenge) ConnectTunnel(ctx context.Context, tk *tunnel.Ticket, muxCfg tunnel.MuxConfig) (*tunnel.RemoteSession, error) {
	if muxCfg.DialData == nil {
		muxCfg.DialData = c.dialData
	}
	if muxCfg.Now == nil {
		muxCfg.Now = c.cfg.Now
	}
	auth := tunnel.CallerAuth{
		ExpectedHostPub: c.Offer.HostPub,
	}
	if c.cfg.Principal != "" {
		auth.Ed25519Priv = c.cfg.PrivKey
	} else {
		auth.DisklessX25519Priv = c.callerEphPriv
	}
	tr, err := tunnel.DialCallerTransport(ctx, tk, auth, muxCfg)
	if err != nil {
		return nil, err
	}
	return tunnel.NewRemoteSession(tk, tr), nil
}

// Release cleanly releases the approved lease generation when one-shot exec finishes.
func (c *DeviceCodeChallenge) Release(ctx context.Context, tk *tunnel.Ticket) (*LeaseReleaseResponse, error) {
	if tk == nil {
		return nil, nil
	}
	if c.cfg.Principal != "" {
		req := SignedControlRequest{
			Kind:      KindLeaseRelease,
			HostID:    tk.HostID,
			Principal: c.cfg.Principal,
			Slot:      tk.Slot,
			LeaseID:   tk.LeaseID,
			Fence:     tk.Fence,
		}
		if err := SignControlRequest(&req, c.cfg.PrivKey, c.cfg.Now()); err != nil {
			return nil, err
		}
		resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindLeaseRelease, req)
		if err != nil {
			return nil, err
		}
		if !resp.OK {
			return nil, routeErr(resp)
		}
		var out LeaseReleaseResponse
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return nil, err
		}
		return &out, nil
	}
	proof, err := ComputeDisklessReleaseProof(c.sharedDH, tk.GrantDigest, tk.LeaseID, tk.Slot, tk.Fence)
	if err != nil {
		return nil, err
	}
	resp, err := c.ctrl.Route(ctx, c.cfg.TargetHost, KindDisklessRelease, DisklessReleaseReq{
		LeaseID:      tk.LeaseID,
		Slot:         tk.Slot,
		Fence:        tk.Fence,
		CallerEphPub: c.callerEphPriv.PublicKey().Bytes(),
		Proof:        proof,
	})
	if err != nil {
		return nil, err
	}
	if !resp.OK {
		return nil, routeErr(resp)
	}
	var out LeaseReleaseResponse
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Close closes the control connection and scrubs in-memory secret material.
func (c *DeviceCodeChallenge) Close() error {
	for i := range c.sharedDH {
		c.sharedDH[i] = 0
	}
	if c.ctrl != nil {
		return c.ctrl.Close()
	}
	return nil
}

// --- Broker HTTP auth/status helpers ---

// BrokerAuthSession is returned by BrokerLogin (`auth login`).
type BrokerAuthSession struct {
	Token         string `json:"token"`
	Principal     string `json:"principal"`
	ExpiresAt     string `json:"expires_at"`
	ExpiresAtUnix int64  `json:"expires_at_unix"`
}

// BrokerLogin signs a challenge-free login request with priv and requests a
// revocable broker auth session token from `<broker>/v1/auth/login`.
func BrokerLogin(ctx context.Context, brokerURL, principal string, priv ed25519.PrivateKey, ttlSec int, httpClient *http.Client, now time.Time) (BrokerAuthSession, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return BrokerAuthSession{}, envelope.New(envelope.CodeTicketInvalid, "broker login requires a 64-byte ed25519 private key")
	}
	base, err := relayproto.NormalizeHTTPURL(brokerURL)
	if err != nil {
		return BrokerAuthSession{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	var nb [12]byte
	_, _ = rand.Read(nb[:])
	nonce := hex.EncodeToString(nb[:])
	ts := now.Unix()
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, relayproto.LoginSigningPayload(principal, ts, nonce))

	body, _ := json.Marshal(map[string]any{
		"principal": principal,
		"pub_key":   base64.StdEncoding.EncodeToString(pub),
		"timestamp": ts,
		"nonce":     nonce,
		"sig":       base64.StdEncoding.EncodeToString(sig),
		"ttl_sec":   ttlSec,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return BrokerAuthSession{}, envelope.New(envelope.CodeInvalidInput, "build login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return BrokerAuthSession{}, envelope.New(envelope.CodeBrokerUnreachable, "broker login failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return BrokerAuthSession{}, decodeBrokerHTTPErr(raw, envelope.CodeTicketInvalid)
	}
	var wire struct {
		Token     string `json:"token"`
		Principal string `json:"principal"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return BrokerAuthSession{}, envelope.New(envelope.CodeInternal, "parse broker login response: %v", err)
	}
	return BrokerAuthSession{
		Token:         wire.Token,
		Principal:     wire.Principal,
		ExpiresAt:     time.Unix(wire.ExpiresAt, 0).UTC().Format(time.RFC3339),
		ExpiresAtUnix: wire.ExpiresAt,
	}, nil
}

// BrokerLogout revokes a broker auth session token (`auth logout`).
func BrokerLogout(ctx context.Context, brokerURL, token string, httpClient *http.Client) error {
	base, err := relayproto.NormalizeHTTPURL(brokerURL)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/auth/logout", bytes.NewReader(body))
	if err != nil {
		return envelope.New(envelope.CodeInvalidInput, "build logout request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return envelope.New(envelope.CodeBrokerUnreachable, "broker logout failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return decodeBrokerHTTPErr(raw, envelope.CodeInternal)
	}
	return nil
}

// BrokerStatus fetches `<broker>/v1/status` (`broker status`).
func BrokerStatus(ctx context.Context, brokerURL string, httpClient *http.Client) (map[string]any, error) {
	base, err := relayproto.NormalizeHTTPURL(brokerURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/status", nil)
	if err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "build broker status request: %v", err)
	}
	client := httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "broker status failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, decodeBrokerHTTPErr(raw, envelope.CodeBrokerUnreachable)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse broker status: %v", err)
	}
	return out, nil
}

func decodeBrokerHTTPErr(raw []byte, fallback envelope.Code) error {
	var body struct {
		Code  string `json:"code"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err == nil && body.Error != "" {
		code := envelope.Code(body.Code)
		if code == "" {
			code = fallback
		}
		return envelope.New(code, "%s", body.Error)
	}
	return envelope.New(fallback, "broker error: %s", strings.TrimSpace(string(raw)))
}

// --- Local AF_UNIX owner control client ---

// CallHostControl sends one JSON RPC to a running local host daemon over its
// owner-private 0600 AF_UNIX control socket (<stateDir>/host.sock).
func CallHostControl(ctx context.Context, sockPath string, req HostControlReq) (*HostControlResp, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeNotFound, "connect host control socket %s: %v", sockPath, err)
	}
	defer conn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal host control req: %v", err)
	}
	raw = append(raw, '\n')
	if _, err := conn.Write(raw); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "write host control req: %v", err)
	}
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxHostControlLineBytes)
	if !scanner.Scan() {
		if serr := scanner.Err(); serr != nil {
			return nil, envelope.New(envelope.CodeInternal, "read host control response: %v", serr)
		}
		return nil, envelope.New(envelope.CodeInternal, "host control socket closed without response")
	}
	var resp HostControlResp
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "parse host control response: %v", err)
	}
	if !resp.OK {
		code := resp.Code
		if code == "" {
			code = envelope.CodeInternal
		}
		return nil, envelope.New(code, "%s", resp.Error)
	}
	return &resp, nil
}
