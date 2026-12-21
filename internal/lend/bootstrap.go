package lend

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// LendALPN is the exact TLS 1.3 ALPN protocol negotiated by the v7 lend
	// bootstrap and post-Accept signaling channel (v1.0.0 clean-slate bump for
	// platform/kind/require_screen Request fields and four-kind lending).
	LendALPN = "device-slot-lend/7"

	defaultHandshakeTimeout        = 10 * time.Second
	defaultAcceptTimeout           = 10 * time.Second
	defaultDrainTimeout            = 2 * time.Second
	defaultWaitPingInterval        = 45 * time.Second
	defaultWaitPingTimeout         = 10 * time.Second
	defaultReconnectInitialBackoff = 50 * time.Millisecond
	defaultReconnectMaxBackoff     = 2 * time.Second
	defaultRateLimitRetryAfter     = 250 * time.Millisecond
	maxRateLimitRetryAfter         = 2 * time.Second
	maxBootstrapWSBytes            = 128 * 1024
	reentryPause                   = 15 * time.Millisecond
	offerDeadlinePollInterval      = 25 * time.Millisecond
)

func selfSignedEd25519Cert(priv ed25519.PrivateKey, isServer bool, now time.Time) (tls.Certificate, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return tls.Certificate{}, envelope.New(envelope.CodeInternal, "invalid ed25519 private key size %d", len(priv))
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, envelope.New(envelope.CodeInternal, "generate cert serial: %v", err)
	}
	if serial.Sign() <= 0 {
		serial = big.NewInt(1)
	}
	extUsage := x509.ExtKeyUsageClientAuth
	cn := "device-slot-lend-provider"
	if isServer {
		extUsage = x509.ExtKeyUsageServerAuth
		cn = "device-slot-lend-caller"
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             now.Add(-10 * time.Minute),
		NotAfter:              now.Add(20 * time.Minute),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{extUsage},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}
	pub := priv.Public().(ed25519.PublicKey)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, envelope.New(envelope.CodeInternal, "create self-signed ed25519 cert: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, envelope.New(envelope.CodeInternal, "parse self-signed cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, nil
}

func verifyPinnedEd25519Cert(rawCerts [][]byte, expectedPub ed25519.PublicKey) error {
	if len(expectedPub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "missing pinned 32-byte ed25519 peer key")
	}
	if len(rawCerts) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "expected exactly one pinned leaf certificate, got %d", len(rawCerts))
	}
	cert, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "parse peer certificate: %v", err)
	}
	if cert.SignatureAlgorithm != x509.PureEd25519 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer certificate must use Ed25519")
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer certificate does not carry an Ed25519 key")
	}
	if subtle.ConstantTimeCompare(pub, expectedPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer certificate key does not match pinned invitation key")
	}
	if !bytes.Equal(cert.RawIssuer, cert.RawSubject) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer certificate must be self-issued")
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer self-signed certificate verification failed")
	}
	return nil
}

func verifyPinnedConnectionState(cs tls.ConnectionState, alpn string, expectedPub ed25519.PublicKey) error {
	if cs.Version != tls.VersionTLS13 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend bootstrap requires TLS 1.3")
	}
	if cs.NegotiatedProtocol != alpn {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend bootstrap ALPN mismatch %q", cs.NegotiatedProtocol)
	}
	if cs.DidResume {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend bootstrap forbids TLS session resumption")
	}
	if len(cs.PeerCertificates) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "lend bootstrap requires one pinned peer certificate")
	}
	pub, ok := cs.PeerCertificates[0].PublicKey.(ed25519.PublicKey)
	if !ok || subtle.ConstantTimeCompare(pub, expectedPub) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "peer key pin mismatch after TLS handshake")
	}
	return nil
}

// CallerServerTLSConfig builds the Caller's TLS 1.3 server config presenting a
// self-signed cert for C and pinning the Provider's exact client key P=pub(I),
// with exact ALPN device-slot-lend/7, no resumption, no 0-RTT, and no Web PKI.
func CallerServerTLSConfig(callerPriv ed25519.PrivateKey, expectedRecipientPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	return pinnedServerTLSConfig(LendALPN, callerPriv, expectedRecipientPub, now)
}

// pinnedServerTLSConfig is the TLS 1.3 server side of a mutually pinned
// bootstrap under exactly alpn: it presents a self-signed cert for priv and
// requires the client's exact key expectedClientPub.
func pinnedServerTLSConfig(alpn string, priv ed25519.PrivateKey, expectedClientPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	if len(expectedClientPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeInvalidInput, "bootstrap TLS server requires a 32-byte client key pin")
	}
	pin := append(ed25519.PublicKey(nil), expectedClientPub...)
	cert, err := selfSignedEd25519Cert(priv, true, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		NextProtos:             []string{alpn},
		SessionTicketsDisabled: true,
		ClientAuth:             tls.RequireAnyClientCert,
		Certificates:           []tls.Certificate{cert},
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPinnedEd25519Cert(rawCerts, pin)
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyPinnedConnectionState(cs, alpn, pin)
		},
	}, nil
}

// ProviderClientTLSConfig builds the Provider's TLS 1.3 client config
// presenting a self-signed cert for P=pub(I) and pinning the Caller's exact
// server key C, with exact ALPN device-slot-lend/7, no resumption, no 0-RTT,
// and no Web PKI fallback.
func ProviderClientTLSConfig(recipientPriv ed25519.PrivateKey, expectedCallerPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	return pinnedClientTLSConfig(LendALPN, recipientPriv, expectedCallerPub, now)
}

// pinnedClientTLSConfig is the TLS 1.3 client side of a mutually pinned
// bootstrap under exactly alpn: it presents a self-signed cert for priv and
// pins the server's exact key expectedServerPub.
func pinnedClientTLSConfig(alpn string, priv ed25519.PrivateKey, expectedServerPub ed25519.PublicKey, now time.Time) (*tls.Config, error) {
	if len(expectedServerPub) != ed25519.PublicKeySize {
		return nil, envelope.New(envelope.CodeInvalidInput, "bootstrap TLS client requires a 32-byte server key pin")
	}
	pin := append(ed25519.PublicKey(nil), expectedServerPub...)
	cert, err := selfSignedEd25519Cert(priv, false, now)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		NextProtos:         []string{alpn},
		ClientSessionCache: nil,
		Certificates:       []tls.Certificate{cert},
		// Go's crypto/tls requires InsecureSkipVerify=true solely to disable
		// system Web PKI CA chain lookup when using exact raw-key pinning;
		// VerifyPeerCertificate and VerifyConnection enforce the exact Ed25519
		// key pin C, TLS 1.3, exact ALPN, and no resumption without bypass.
		InsecureSkipVerify: true,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			return verifyPinnedEd25519Cert(rawCerts, pin)
		},
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyPinnedConnectionState(cs, alpn, pin)
		},
	}, nil
}

// WSToNetConn adapts a binary WebSocket into a net.Conn with a strict read
// limit (websocket.NetConn resets ReadLimit to -1).
func WSToNetConn(ctx context.Context, ws *websocket.Conn) net.Conn {
	conn := websocket.NetConn(ctx, ws, websocket.MessageBinary)
	ws.SetReadLimit(maxBootstrapWSBytes)
	return conn
}

// DialLendCaller opens the Caller's `/v1/lend` waiting WebSocket on the
// normalized broker URL with compression and redirects disabled. It never
// transmits I in any URL, header, or body.
func DialLendCaller(ctx context.Context, secret *CallerSecret, now time.Time, httpClient *http.Client) (*websocket.Conn, error) {
	ws, resp, err := dialLendCallerRaw(ctx, secret, now, httpClient)
	if err != nil {
		return nil, mapLendDialError("caller", resp, err, now)
	}
	return ws, nil
}

func dialLendCallerRaw(ctx context.Context, secret *CallerSecret, now time.Time, httpClient *http.Client) (*websocket.Conn, *http.Response, error) {
	if secret == nil {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "nil caller lend secret")
	}
	if !v2RIDRe.MatchString(secret.RID) {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "invalid caller lend rid")
	}
	if len(secret.CallerPub) != ed25519.PublicKeySize || len(secret.RecipientPub) != ed25519.PublicKeySize {
		return nil, nil, envelope.New(envelope.CodeInvalidInput, "invalid caller lend key material")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if secret.IsExpired(now) {
		return nil, nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
	}
	canonBroker, err := NormalizeBrokerURL(secret.BrokerURL)
	if err != nil {
		return nil, nil, err
	}
	wsBase, err := relayproto.NormalizeWSURL(canonBroker)
	if err != nil {
		return nil, nil, err
	}
	endpoint := wsBase + "/v1/lend?id=" + secret.RID + "&role=caller&exp=" + strconv.FormatInt(secret.ExpiresAt.Unix(), 10)
	ws, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:      NoRedirectHTTPClient(httpClient),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, resp, err
	}
	ws.SetReadLimit(maxBootstrapWSBytes)
	return ws, nil, nil
}

// DialLendHost validates inv's wall-clock bounds and requires an exact match
// against configuredBrokers BEFORE any DNS lookup or network dial. Redirects
// and WebSocket compression are disabled, and I never leaves local memory.
func DialLendHost(ctx context.Context, inv Invitation, configuredBrokers []string, now time.Time, httpClient *http.Client) (*websocket.Conn, error) {
	if !v2RIDRe.MatchString(inv.RID) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid invitation rid")
	}
	if len(inv.CallerPub) != ed25519.PublicKeySize || len(inv.InviteSeed) != InviteSeedBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid invitation key material")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if err := ValidateProviderClock(inv.ExpiresAtUnix, now); err != nil {
		return nil, err
	}
	matched, err := MatchConfiguredBroker(inv.BrokerURL, configuredBrokers)
	if err != nil {
		return nil, err
	}
	wsBase, err := relayproto.NormalizeWSURL(matched)
	if err != nil {
		return nil, err
	}
	endpoint := wsBase + "/v1/lend?id=" + inv.RID + "&role=host"
	ws, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{
		HTTPClient:      NoRedirectHTTPClient(httpClient),
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, mapLendDialError("host", resp, err, now)
	}
	ws.SetReadLimit(maxBootstrapWSBytes)
	return ws, nil
}

// NewLendDataDialer returns a tunnel.DataChannelDialer that routes bulk data
// over `/v1/data` using the opaque DataRouteID exchanged inside TLS (unlinkable
// to rid), with redirects and WebSocket compression disabled.
func NewLendDataDialer(brokerURL, dataRouteID string, httpClient *http.Client) (tunnel.DataChannelDialer, error) {
	canon, err := NormalizeBrokerURL(brokerURL)
	if err != nil {
		return nil, err
	}
	if sanitize.Check(sanitize.ID, dataRouteID) != "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid lend data_route_id")
	}
	inner, err := tunnel.NewBrokerDataDialer(canon, NoRedirectHTTPClient(httpClient))
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, _leaseID, channel, role string) (*websocket.Conn, error) {
		return inner(ctx, dataRouteID, channel, role)
	}, nil
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseRetryAfterBounded(raw string, now time.Time, maxWait time.Duration) time.Duration {
	if maxWait <= 0 {
		maxWait = maxRateLimitRetryAfter
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if isASCIIDigits(raw) {
		maxSecs := int64(maxWait / time.Second)
		if maxWait%time.Second != 0 {
			maxSecs++
		}
		secs, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return maxWait
			}
			return 0
		}
		if secs <= 0 {
			return 0
		}
		if secs >= maxSecs {
			return maxWait
		}
		d := time.Duration(secs) * time.Second
		if d > maxWait {
			return maxWait
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil {
		if now.IsZero() {
			now = time.Now()
		}
		d := t.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxWait {
			return maxWait
		}
		return d
	}
	return 0
}

func rateLimitRetryAfter(resp *http.Response, now time.Time, maxWait time.Duration) time.Duration {
	if maxWait <= 0 {
		maxWait = maxRateLimitRetryAfter
	}
	var ra time.Duration
	if resp != nil {
		ra = parseRetryAfterBounded(resp.Header.Get("Retry-After"), now, maxWait)
	}
	if ra <= 0 {
		ra = min(defaultRateLimitRetryAfter, maxWait)
	}
	return ra
}

func mapLendDialError(role string, resp *http.Response, err error, now time.Time) error {
	var envErr *envelope.Error
	if errors.As(err, &envErr) {
		return envErr
	}
	if resp != nil {
		switch resp.StatusCode {
		case http.StatusNotFound:
			return envelope.New(envelope.CodeNotFound, "no caller waiting for lend invitation")
		case http.StatusConflict:
			// Never attribute route occupation to Caller, never claim the phone is lent,
			// and never use "busy"/"繁忙" wording (v0.7.0 spec D5.3).
			return envelope.New(envelope.CodeLendRouteOccupied, "another connection is already handling this lend invitation route (role=%s, status 409)", role)
		case http.StatusTooManyRequests:
			retryAfter := rateLimitRetryAfter(resp, now, maxRateLimitRetryAfter)
			return envelope.New(
				envelope.CodeBrokerRateLimited,
				"relay broker is at capacity or rate-limiting lend %s connections (status 429)",
				role,
			).WithDetails(map[string]any{"retry_after_ms": retryAfter.Milliseconds()})
		case http.StatusBadRequest:
			return envelope.New(envelope.CodeInvalidInput, "broker rejected lend %s query (status 400)", role)
		}
	}
	if errors.Is(err, errRedirectsDisabled) {
		return envelope.New(envelope.CodeBrokerUnreachable, "dial lend %s: redirects are disabled", role)
	}
	if resp != nil && resp.StatusCode > 0 {
		return envelope.New(envelope.CodeBrokerUnreachable, "dial lend %s: unexpected broker status %d", role, resp.StatusCode)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return envelope.New(envelope.CodeBrokerUnreachable, "dial lend %s: timed out", role)
	}
	if errors.Is(err, context.Canceled) {
		return envelope.New(envelope.CodeBrokerUnreachable, "dial lend %s: cancelled", role)
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "dial lend %s: broker unreachable", role)
}

// ProviderDecision is the owner's decision after reviewing a verified Request.
// Leaving Grant==nil and Deny==false cancels silently without consuming rid.
type ProviderDecision struct {
	Grant      *Grant
	Deny       bool
	DenyCode   envelope.Code
	DenyReason string
	// CheckLeaseDeadline optionally checks the lease's issuance-anchored
	// wall+monotonic deadline before writing Grant, while waiting for Accept,
	// and at Accept commit (S2-1).
	CheckLeaseDeadline func() error
	// OnRollback is invoked if Grant was sent but Caller failed to send a
	// timely, digest-matching Accept before data flow begins.
	OnRollback func()
}

// ProviderBootstrapOptions configures timeouts and clocks for RunProviderBootstrap.
type ProviderBootstrapOptions struct {
	Now              func() time.Time
	HandshakeTimeout time.Duration
	AcceptTimeout    time.Duration
}

func (o ProviderBootstrapOptions) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o ProviderBootstrapOptions) handshakeTimeout() time.Duration {
	if o.HandshakeTimeout > 0 {
		return o.HandshakeTimeout
	}
	return defaultHandshakeTimeout
}

func (o ProviderBootstrapOptions) acceptTimeout() time.Duration {
	if o.AcceptTimeout > 0 {
		return o.AcceptTimeout
	}
	return defaultAcceptTimeout
}

// BootstrapResult holds the verified Grant, the unforgeable post-Accept
// GrantedPath capability token, and the still-open mutually pinned TLS 1.3
// `/v1/lend` SignalingConn (spec §3).
type BootstrapResult struct {
	Grant     *Grant
	Token     GrantedPath
	Signaling *SignalingConn
}

// RunProviderBootstrap runs the Provider (TLS 1.3 client) side of the v3 lend
// bootstrap over a paired stream conn and closes the TLS connection once Accept
// succeeds. Callers that perform post-Accept path signaling should call
// RunProviderBootstrapWithSignaling instead.
func RunProviderBootstrap(
	ctx context.Context,
	conn net.Conn,
	inv Invitation,
	opts ProviderBootstrapOptions,
	picker func(ctx context.Context, req Request) (ProviderDecision, error),
) (*Grant, error) {
	res, err := RunProviderBootstrapWithSignaling(ctx, conn, inv, opts, picker)
	if err != nil {
		return nil, err
	}
	if res.Signaling != nil {
		_ = res.Signaling.Close()
	}
	return res.Grant, nil
}

// RunProviderBootstrapWithSignaling runs the Provider (TLS 1.3 client) side of
// the v3 lend bootstrap over a paired stream conn and keeps the mutually pinned
// TLS 1.3 connection open in BootstrapResult.Signaling after Accept succeeds
// (spec §3).
//
// Security ordering (spec §3, codex F1):
//  1. Mutually pinned TLS 1.3 handshake pinning C and presenting P=pub(I).
//  2. Read and validate Caller's authenticated Request BEFORE invoking picker
//     (TLS client handshake success alone never triggers the picker).
//  3. Invoke picker(ctx, req) only after every Request binding and both clock
//     bounds hold.
//  4. On Grant, send Grant and wait for a timely Accept(grant_digest); roll
//     back via OnRollback and fail closed if Accept is missing, late, or bad.
//  5. Only AFTER Accept succeeds, mint GrantedPath and return the open
//     SignalingConn (caller owns Signaling.Close()).
//
//go:noinline
func runRollbackFn(fn func()) {
	if fn != nil {
		fn()
	}
}

func RunProviderBootstrapWithSignaling(
	ctx context.Context,
	conn net.Conn,
	inv Invitation,
	opts ProviderBootstrapOptions,
	picker func(ctx context.Context, req Request) (ProviderDecision, error),
) (*BootstrapResult, error) {
	if conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil bootstrap connection")
	}
	if picker == nil {
		return nil, envelope.New(envelope.CodeInternal, "provider bootstrap requires a picker callback")
	}
	now := opts.now()
	if err := ValidateProviderClock(inv.ExpiresAtUnix, now); err != nil {
		return nil, err
	}
	_, pPriv, err := inv.RecipientKey()
	if err != nil {
		return nil, err
	}
	tlsCfg, err := ProviderClientTLSConfig(pPriv, inv.CallerPub, now)
	if err != nil {
		return nil, err
	}
	tlsConn := tls.Client(conn, tlsCfg)
	keepOpen := false
	defer func() {
		if !keepOpen {
			closeTLSConn(tlsConn)
		}
	}()

	hsCtx, hsCancel := context.WithTimeout(ctx, opts.handshakeTimeout())
	err = tlsConn.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		return nil, wrapBootstrapErr("provider TLS handshake failed", err)
	}

	// Strictly read and validate Caller's first authenticated Request BEFORE
	// opening the picker, because a TLS 1.3 client can finish its side before
	// the server verifies the client certificate P.
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = tlsConn.SetDeadline(time.Now())
	})
	stopCtxWatch := func() {
		if !stopCancel() {
			<-cancelDone
		}
	}
	defer func() {
		if !keepOpen {
			stopCtxWatch()
		}
	}()

	reqDeadline := clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout()))
	_ = tlsConn.SetReadDeadline(reqDeadline)
	rawReq, err := readBootstrapRaw(tlsConn)
	if err != nil {
		return nil, wrapBootstrapErr("read authenticated lend request", err)
	}
	_ = tlsConn.SetReadDeadline(time.Time{})

	var req Request
	if err := decodeStrictJSON(rawReq, &req); err != nil {
		return nil, err
	}
	if err := req.ValidateAgainstInvitation(inv, opts.now()); err != nil {
		return nil, err
	}

	decision, err := picker(ctx, req)
	if err != nil {
		return nil, err
	}
	res, err := runProviderDecision(ctx, tlsConn, inv.RID, PurposeLend, opts, decision,
		func() error { return ValidateProviderClock(inv.ExpiresAtUnix, opts.now()) },
		func(g *Grant) error { return VerifyGrant(g, req, opts.now()) },
		time.Unix(inv.ExpiresAtUnix, 0).UTC().Add(ProviderClockSkew),
		stopCtxWatch,
	)
	if err != nil {
		return nil, err
	}
	keepOpen = true
	return res, nil
}

// runProviderDecision carries out the owner's decision on a verified request
// over the open bootstrap tlsConn, for either bootstrap purpose: it writes a
// closed-enum Deny, or sends the Grant (after checkOffer and verify) and waits
// for a timely digest-matching Accept bounded by AcceptTimeout, acceptCap, the
// signed lease deadline, and ctx, rolling back on every failure. On success
// it stops the pre-Grant watcher via stopCtxWatch and returns the still-open
// signaling connection; the caller then owns tlsConn through the result.
func runProviderDecision(
	ctx context.Context,
	tlsConn *tls.Conn,
	rid string,
	purpose BootstrapPurpose,
	opts ProviderBootstrapOptions,
	decision ProviderDecision,
	checkOffer func() error,
	verify func(*Grant) error,
	acceptCap time.Time,
	stopCtxWatch func(),
) (*BootstrapResult, error) {
	rollback := func() { runRollbackFn(decision.OnRollback) }

	if decision.Deny && decision.Grant != nil {
		rollback()
		return nil, envelope.New(envelope.CodeInternal, "provider decision cannot set both Deny and Grant")
	}
	if decision.Deny {
		denyCode := decision.DenyCode
		denyReason := strings.TrimSpace(decision.DenyReason)
		switch denyCode {
		case "", envelope.CodeLeaseNotApproved:
			if denyReason != "" && IsClosedDenyReason(denyReason) {
				return nil, envelope.New(envelope.CodeInternal, "invalid structured lend deny decision")
			}
			// Never transmit arbitrary free text on lend/7 Deny frames.
			denyCode = envelope.CodeLeaseNotApproved
			denyReason = ""
		case envelope.CodeCapabilityUnsupported:
			if denyReason != DenyReasonWDAUnavailable {
				if denyReason != "" && IsClosedDenyReason(denyReason) {
					return nil, envelope.New(envelope.CodeInternal, "invalid structured lend deny decision")
				}
				// Strip free-text reasons to code-only capability_unsupported Deny.
				denyReason = ""
			}
		}
		wireCode, wireReason, localErr, ok := validateWireDeny(denyCode, denyReason)
		if !ok {
			return nil, envelope.New(envelope.CodeInternal, "invalid structured lend deny decision")
		}
		deny := Deny{
			Type:    msgTypeDeny,
			Version: ProtocolVersion,
			RID:     rid,
			Code:    wireCode,
			Reason:  wireReason,
		}
		_ = tlsConn.SetWriteDeadline(clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout())))
		if writeErr := writeBootstrapFrame(tlsConn, deny); writeErr == nil {
			// Briefly wait for Caller to consume Deny and close so closing the
			// broker WebSocket does not race Deny frame delivery.
			_ = tlsConn.SetReadDeadline(clampDeadline(ctx, time.Now().Add(defaultDrainTimeout)))
			var drain [1]byte
			_, _ = tlsConn.Read(drain[:])
		}
		if wireCode == envelope.CodeLeaseNotApproved {
			return nil, envelope.New(envelope.CodeLeaseNotApproved, "lend request denied by device owner")
		}
		return nil, localErr
	}
	if decision.Grant == nil {
		// Silent Cancel/Escape/timeout: send nothing so Caller may re-enter wait.
		return nil, envelope.New(envelope.CodeLeaseNotApproved, "lend request cancelled before grant")
	}

	// Re-check offer clock bounds, issuance-anchored lease deadline, and
	// sanity-check our own Grant against Request before transmitting Grant.
	if err := checkOffer(); err != nil {
		rollback()
		return nil, err
	}
	if decision.CheckLeaseDeadline != nil {
		if err := decision.CheckLeaseDeadline(); err != nil {
			rollback()
			return nil, err
		}
	}
	if err := verify(decision.Grant); err != nil {
		rollback()
		return nil, err
	}

	writeDeadline := clampDeadline(ctx, time.Now().Add(opts.handshakeTimeout()))
	_ = tlsConn.SetWriteDeadline(writeDeadline)
	if err := writeBootstrapFrame(tlsConn, decision.Grant); err != nil {
		rollback()
		return nil, wrapBootstrapErr("write lend grant", err)
	}
	_ = tlsConn.SetWriteDeadline(time.Time{})

	// Data flows only after a timely, digest-matching Accept from Caller.
	// Bound the Accept wait by the earliest of AcceptTimeout, the offer skew
	// deadline, the signed lease deadline, and ctx (S3-2).
	acceptStart := opts.now()
	acceptWallDeadline := acceptStart.Add(opts.acceptTimeout())
	if acceptCap.Before(acceptWallDeadline) {
		acceptWallDeadline = acceptCap
	}
	leaseDeadline := time.Unix(decision.Grant.Ticket.ExpiresAtUnix, 0).UTC()
	boundedByLease := false
	if !leaseDeadline.After(acceptWallDeadline) {
		acceptWallDeadline = leaseDeadline
		boundedByLease = true
	}
	if err := ctx.Err(); err != nil {
		rollback()
		return nil, err
	}
	acceptBudget := acceptWallDeadline.Sub(acceptStart)
	if acceptBudget <= 0 || acceptStart.Unix() >= decision.Grant.Ticket.ExpiresAtUnix {
		rollback()
		if boundedByLease || acceptStart.Unix() >= decision.Grant.Ticket.ExpiresAtUnix {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired before caller Accept; lease rolled back")
		}
		return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend offer expired before caller Accept; lease rolled back")
	}
	_ = tlsConn.SetReadDeadline(clampDeadline(ctx, time.Now().Add(acceptBudget)))
	acceptDone := make(chan struct{})
	var leaseExpiredDuringAccept bool
	var acceptWatchWG sync.WaitGroup
	if decision.CheckLeaseDeadline != nil {
		acceptWatchWG.Add(1)
		go func() {
			defer acceptWatchWG.Done()
			ticker := time.NewTicker(25 * time.Millisecond)
			defer ticker.Stop()
			for {
				if decision.CheckLeaseDeadline() != nil {
					leaseExpiredDuringAccept = true
					_ = tlsConn.SetReadDeadline(time.Now())
					return
				}
				select {
				case <-acceptDone:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}
	rawAcc, err := readBootstrapRaw(tlsConn)
	close(acceptDone)
	acceptWatchWG.Wait()
	if err != nil {
		rollback()
		if leaseExpiredDuringAccept || (decision.CheckLeaseDeadline != nil && decision.CheckLeaseDeadline() != nil) {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired while waiting for caller Accept; lease rolled back")
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		if opts.now().Unix() >= decision.Grant.Ticket.ExpiresAtUnix {
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired while waiting for caller Accept; lease rolled back")
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			if boundedByLease {
				return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired while waiting for caller Accept; lease rolled back")
			}
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "timed out waiting for caller Accept; lease rolled back")
		}
		return nil, envelope.New(envelope.CodeLeaseNotApproved, "caller did not Accept grant; lease rolled back")
	}
	_ = tlsConn.SetReadDeadline(time.Time{})

	// Re-check context, lease deadline (wall+monotonic), and Accept window at commit time.
	if cerr := ctx.Err(); cerr != nil {
		rollback()
		return nil, cerr
	}
	if decision.CheckLeaseDeadline != nil {
		if err := decision.CheckLeaseDeadline(); err != nil {
			rollback()
			return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired before caller Accept commit; lease rolled back")
		}
	}
	commitNow := opts.now()
	if commitNow.Unix() >= decision.Grant.Ticket.ExpiresAtUnix {
		rollback()
		return nil, envelope.New(envelope.CodeLeaseExpired, "lend lease expired before caller Accept commit; lease rolled back")
	}
	if commitNow.After(acceptWallDeadline) {
		rollback()
		return nil, envelope.New(envelope.CodeDeviceCodeExpired, "caller Accept arrived past deadline; lease rolled back")
	}
	var acc Accept
	if err := decodeStrictJSON(rawAcc, &acc); err != nil {
		rollback()
		return nil, err
	}
	if acc.Type != msgTypeAccept || acc.Version != ProtocolVersion || acc.RID != rid ||
		subtle.ConstantTimeCompare(acc.GrantDigest, decision.Grant.Ticket.GrantDigest) != 1 {
		rollback()
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller Accept digest or binding mismatch; lease rolled back")
	}
	// Stop the pre-Grant ctx deadline watcher BEFORE clearing deadlines and
	// handing the still-open TLS 1.3 connection to post-Accept signaling.
	stopCtxWatch()
	_ = tlsConn.SetDeadline(time.Time{})
	return &BootstrapResult{
		Grant:     decision.Grant,
		Token:     newGrantedPath("host", decision.Grant, purpose),
		Signaling: newSignalingConn(rid, tlsConn, nil),
	}, nil
}

type offerState uint8

const (
	offerIdle offerState = iota
	offerAccepting
	offerConsumed
)

// CallerOffer owns the Caller-side lifecycle of one v2 invitation rid:
// rid is consumed ONLY by Accept of a verified Grant or an authenticated Deny;
// any pairing ending without either leaves rid unconsumed so the Caller can
// re-enter `/v1/lend` wait with the same rid until x.
type CallerOffer struct {
	Secret  *CallerSecret
	Request Request

	// OnWaiting is called after each `/v1/lend` wait WebSocket connects and
	// before blocking for a Provider, enabling link emission after wait open.
	OnWaiting func()

	nowFn                   func() time.Time
	nowMonoFn               func() time.Duration
	offerDL                 *tunnel.DualDeadline
	handshakeTimeout        time.Duration
	waitPingInterval        time.Duration
	waitPingTimeout         time.Duration
	reconnectInitialBackoff time.Duration
	reconnectMaxBackoff     time.Duration

	mu    sync.Mutex
	state offerState
}

// CallerOfferOptions configures optional clocks, timeouts, keepalive, and
// re-entry backoff bounds for CallerOffer.
type CallerOfferOptions struct {
	Now              func() time.Time
	NowMono          func() time.Duration
	HandshakeTimeout time.Duration
	OnWaiting        func()
	// WaitPingInterval configures idle wait-phase RFC 6455 WebSocket Ping
	// keepalive on `/v1/lend` before pairing begins (0 defaults to 45s;
	// negative disables wait-phase pings).
	WaitPingInterval time.Duration
	// WaitPingTimeout bounds the Pong wait for each wait-phase Ping (0 defaults
	// to min(10s, WaitPingInterval)).
	WaitPingTimeout time.Duration
	// ReconnectInitialBackoff and ReconnectMaxBackoff bound the jittered
	// exponential backoff for re-entry dials (attempt >= 1) across transient
	// broker_unreachable and resource_locked errors (defaults 50ms and 2s).
	ReconnectInitialBackoff time.Duration
	ReconnectMaxBackoff     time.Duration
	// Transport selects the Caller's requested transport preference (default auto).
	Transport TransportMode
	// STUNDisabled disables STUN gathering when true (default false -> stun=true).
	STUNDisabled bool
	// Platform filters eligible remote devices by platform (default all).
	Platform PlatformFilter
	// Kind filters eligible remote devices by kind class (default any).
	Kind KindFilter
	// RequireScreen requires the granted lease to include cap/screen. Always
	// forced true for view/interact rights and rejected for info rights.
	RequireScreen bool
}

// NewCallerOffer constructs a CallerOffer binding secret and requested rights/TTL.
func NewCallerOffer(secret *CallerSecret, rights Rights, ttl time.Duration, advisoryCmd string, opts CallerOfferOptions) (*CallerOffer, error) {
	if secret == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil caller secret")
	}
	if ttl == 0 {
		ttl = DefaultLeaseTTL
	}
	if ttl < MinLeaseTTL || ttl > MaxLeaseTTL {
		return nil, envelope.New(envelope.CodeInvalidInput, "lend request ttl %s outside [%s, %s]", ttl, MinLeaseTTL, MaxLeaseTTL)
	}
	transportMode := opts.Transport
	if transportMode == "" {
		transportMode = TransportAuto
	}
	if !transportMode.Valid() {
		return nil, envelope.New(envelope.CodeInvalidInput, "unsupported transport %q", transportMode)
	}
	platFilter := opts.Platform
	if platFilter == "" {
		platFilter = PlatformFilterAll
	}
	if !platFilter.Valid() {
		return nil, envelope.New(envelope.CodeInvalidInput, "unsupported platform filter %q", platFilter)
	}
	kindFilter := opts.Kind
	if kindFilter == "" {
		kindFilter = KindFilterAny
	}
	if !kindFilter.Valid() {
		return nil, envelope.New(envelope.CodeInvalidInput, "unsupported kind filter %q", kindFilter)
	}
	reqScreen := opts.RequireScreen || rights == RightsView || rights == RightsInteract
	req := Request{
		Type:               msgTypeRequest,
		Version:            ProtocolVersion,
		RID:                secret.RID,
		BrokerID:           secret.BrokerURL,
		CallerPub:          append([]byte(nil), secret.CallerPub...),
		RecipientPub:       append([]byte(nil), secret.RecipientPub...),
		CallerDataPub:      append([]byte(nil), secret.CallerDataPriv.PublicKey().Bytes()...),
		RightsVersion:      RightsVersion,
		Rights:             rights,
		Platform:           platFilter,
		Kind:               kindFilter,
		RequireScreen:      reqScreen,
		TTLSec:             int(ttl / time.Second),
		Transport:          transportMode,
		STUN:               !opts.STUNDisabled,
		AdvisoryCommand:    advisoryCmd,
		OfferExpiresAtUnix: secret.ExpiresAt.Unix(),
	}
	if err := req.Validate(); err != nil {
		return nil, err
	}
	offerDL := tunnel.NewDualDeadline(secret.RID, secret.ExpiresAt, secret.OfferTTL, opts.Now, opts.NowMono)
	return &CallerOffer{
		Secret:                  secret,
		Request:                 req,
		OnWaiting:               opts.OnWaiting,
		nowFn:                   opts.Now,
		nowMonoFn:               opts.NowMono,
		offerDL:                 offerDL,
		handshakeTimeout:        opts.HandshakeTimeout,
		waitPingInterval:        opts.WaitPingInterval,
		waitPingTimeout:         opts.WaitPingTimeout,
		reconnectInitialBackoff: opts.ReconnectInitialBackoff,
		reconnectMaxBackoff:     opts.ReconnectMaxBackoff,
	}, nil
}

func (o *CallerOffer) now() time.Time {
	if o.nowFn != nil {
		return o.nowFn()
	}
	return time.Now()
}

func (o *CallerOffer) offerExpired() bool {
	if o.offerDL != nil {
		return o.offerDL.IsExpired()
	}
	return o.Secret.IsExpired(o.now())
}

func (o *CallerOffer) offerRemaining() time.Duration {
	if o.offerDL != nil {
		return o.offerDL.Remaining()
	}
	return o.Secret.Remaining(o.now())
}

// withOfferDeadline derives a context that cancels immediately when parent ctx
// cancels OR o's issuance-anchored wall+monotonic offer deadline expires, even
// while blocked in network/TLS I/O during a wall-clock jump (S3-3).
func (o *CallerOffer) withOfferDeadline(parent context.Context) (context.Context, func() bool, func()) {
	rem := o.offerRemaining()
	if rem <= 0 {
		cctx, cancel := context.WithCancel(parent)
		cancel()
		return cctx, func() bool { return true }, func() {}
	}
	cctx, cancel := context.WithTimeout(parent, rem)
	var expiredByWatch atomic.Bool
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(offerDeadlinePollInterval)
		defer ticker.Stop()
		for {
			if o.offerExpired() {
				expiredByWatch.Store(true)
				cancel()
				return
			}
			select {
			case <-stopCh:
				return
			case <-cctx.Done():
				if o.offerExpired() {
					expiredByWatch.Store(true)
				}
				return
			case <-ticker.C:
			}
		}
	}()
	cleanup := func() {
		close(stopCh)
		cancel()
		<-doneCh
	}
	return cctx, func() bool { return expiredByWatch.Load() || o.offerExpired() }, cleanup
}

func (o *CallerOffer) hsTimeout() time.Duration {
	if o.handshakeTimeout > 0 {
		return o.handshakeTimeout
	}
	return defaultHandshakeTimeout
}

// IsConsumed reports whether rid has been permanently consumed by an Accept or
// an authenticated Deny.
func (o *CallerOffer) IsConsumed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state == offerConsumed
}

func (o *CallerOffer) claimAccept() (claimed bool, alreadyConsumed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch o.state {
	case offerIdle:
		o.state = offerAccepting
		return true, false
	case offerAccepting:
		return false, false
	default:
		return false, true
	}
}

func (o *CallerOffer) commitConsume() {
	o.mu.Lock()
	o.state = offerConsumed
	o.mu.Unlock()
}

func (o *CallerOffer) releaseAccept() {
	o.mu.Lock()
	if o.state == offerAccepting {
		o.state = offerIdle
	}
	o.mu.Unlock()
}

func (o *CallerOffer) consumeDeny() (consumed bool, alreadyConsumed bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch o.state {
	case offerIdle:
		o.state = offerConsumed
		return true, false
	case offerAccepting:
		return false, false
	default:
		return false, true
	}
}

// acceptWriteTracker observes underlying Write calls made while sending the
// single-record TLS 1.3 Accept frame.
//
// Transport contract:
//   - For any io.Writer-compliant net.Conn (TCP, pipe, outer TLS) and for
//     WSToNetConn (where coder/websocket.Conn.Write buffers the ~140-byte
//     single binary frame in bufio.Writer and returns an error only when
//     Flush fails before delivering the complete frame), a Write returning
//     err != nil with n < len(p) proves the trailing 16-byte TLS 1.3 AEAD
//     tag was never handed off, so the Provider cannot authenticate Accept.
//   - Any Write returning n == len(p) (even alongside an error) or any
//     post-write failure leaves delivery uncertain and is committed
//     conservatively so rid can never emit two Accepts.
type acceptWriteTracker struct {
	net.Conn
	mu                  sync.Mutex
	tracking            bool
	writeCalls          int
	lastWriteIncomplete bool
}

func (w *acceptWriteTracker) beginAcceptWrite() {
	w.mu.Lock()
	w.tracking = true
	w.writeCalls = 0
	w.lastWriteIncomplete = false
	w.mu.Unlock()
}

func (w *acceptWriteTracker) finishAcceptWrite() (provedIncomplete bool) {
	w.mu.Lock()
	w.tracking = false
	provedIncomplete = w.writeCalls == 0 || w.lastWriteIncomplete
	w.mu.Unlock()
	return provedIncomplete
}

func (w *acceptWriteTracker) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	w.mu.Lock()
	if w.tracking {
		w.writeCalls++
		w.lastWriteIncomplete = err != nil && n < len(p)
	}
	w.mu.Unlock()
	return n, err
}

// ServeBootstrapConn runs one Caller-side (TLS 1.3 server) bootstrap attempt
// over a paired stream conn and closes the connection after Accept. Callers
// that continue with post-Accept path signaling should call
// ServeBootstrapConnWithSignaling instead.
func (o *CallerOffer) ServeBootstrapConn(ctx context.Context, conn net.Conn) (grant *Grant, terminal bool, err error) {
	res, term, err := o.ServeBootstrapConnWithSignaling(ctx, conn, nil)
	if err != nil {
		return nil, term, err
	}
	if res.Signaling != nil {
		_ = res.Signaling.Close()
	}
	return res.Grant, term, nil
}

// ServeBootstrapConnWithSignaling runs one Caller-side (TLS 1.3 server)
// bootstrap attempt over a paired stream conn and, upon sending Accept, keeps
// the mutually pinned TLS 1.3 connection open in BootstrapResult.Signaling
// (owning connCleanup when non-nil) and mints a GrantedPath token (spec §3).
//
// terminal is true iff rid was consumed (Grant accepted or Deny received),
// already consumed (replay refused), or expired. When terminal is false (Cancel,
// crash, rogue TLS failure, or dropped link), rid stays unconsumed and the
// Caller may re-enter `/v1/lend` wait with the same rid until x.
func (o *CallerOffer) ServeBootstrapConnWithSignaling(ctx context.Context, conn net.Conn, connCleanup func()) (res *BootstrapResult, terminal bool, err error) {
	if conn == nil {
		return nil, false, envelope.New(envelope.CodeInvalidInput, "nil bootstrap connection")
	}
	if o.IsConsumed() {
		return nil, true, envelope.New(envelope.CodeSuperseded, "lend invitation rid already consumed")
	}
	if o.offerExpired() {
		return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
	}
	now := o.now()

	tlsCfg, err := CallerServerTLSConfig(o.Secret.CallerPriv, o.Secret.RecipientPub, now)
	if err != nil {
		return nil, true, err
	}
	wt := &acceptWriteTracker{Conn: conn}
	tlsConn := tls.Server(wt, tlsCfg)
	keepOpen := false
	defer func() {
		if !keepOpen {
			closeTLSConn(tlsConn)
		}
	}()

	offerCtx, isOfferExpired, stopOfferWatch := o.withOfferDeadline(ctx)
	defer stopOfferWatch()

	// Bound TLS handshake by both wall and monotonic offer lifetime and ctx
	// (including active cancellation on wall-clock jumps while waiting for a
	// peer to pair).
	err = tlsConn.HandshakeContext(offerCtx)
	if err != nil {
		if isOfferExpired() || (offerCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil) {
			return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired before pairing")
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		// Rogue client with wrong P or disconnected peer: do not consume rid.
		return nil, false, wrapBootstrapErr("caller TLS handshake failed", err)
	}

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(offerCtx, func() {
		defer close(cancelDone)
		_ = tlsConn.SetDeadline(time.Now())
	})
	stopCtxWatch := func() {
		if !stopCancel() {
			<-cancelDone
		}
	}
	defer func() {
		if !keepOpen {
			stopCtxWatch()
		}
	}()

	rem := o.offerRemaining()
	if rem <= 0 || isOfferExpired() {
		return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
	}
	writeDur := o.hsTimeout()
	if rem < writeDur {
		writeDur = rem
	}
	_ = tlsConn.SetWriteDeadline(clampDeadline(offerCtx, time.Now().Add(writeDur)))
	if err := writeBootstrapFrame(tlsConn, o.Request); err != nil {
		if isOfferExpired() {
			return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		return nil, false, wrapBootstrapErr("write lend request", err)
	}
	_ = tlsConn.SetWriteDeadline(time.Time{})

	// Wait for Provider's decision (Grant or Deny) up to offer expiry or ctx cancel.
	rem = o.offerRemaining()
	if rem <= 0 || isOfferExpired() {
		return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired without grant")
	}
	_ = tlsConn.SetReadDeadline(clampDeadline(offerCtx, time.Now().Add(rem)))
	rawResp, err := readBootstrapRaw(tlsConn)
	if err != nil {
		if isOfferExpired() {
			return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired without grant")
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		// Provider cancelled/closed without Grant or Deny: rid NOT consumed.
		return nil, false, wrapBootstrapErr("lend bootstrap ended without grant or deny", err)
	}
	_ = tlsConn.SetReadDeadline(time.Time{})

	msgType, err := peekBootstrapMessageType(rawResp)
	if err != nil {
		return nil, false, err
	}

	switch msgType {
	case msgTypeDeny:
		var deny Deny
		if err := decodeStrictJSON(rawResp, &deny); err != nil {
			return nil, false, err
		}
		if deny.Version != ProtocolVersion || deny.RID != o.Secret.RID {
			return nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "lend deny rid/version mismatch")
		}
		_, _, localErr, valid := validateWireDeny(deny.Code, deny.Reason)
		if !valid {
			// Reject unknown codes, arbitrary peer text, or mismatched (Code, Reason)
			// pairs fail-closed without echoing peer text or consuming rid.
			return nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "invalid lend deny code or reason")
		}
		if ok, alreadyConsumed := o.consumeDeny(); !ok {
			return nil, alreadyConsumed, envelope.New(envelope.CodeSuperseded, "lend invitation rid already accepting or consumed")
		}
		return nil, true, localErr

	case msgTypeGrant:
		var g Grant
		if err := decodeStrictJSON(rawResp, &g); err != nil {
			return nil, false, err
		}
		if err := VerifyGrant(&g, o.Request, o.now()); err != nil {
			// Invalid/tampered Grant: send NO Accept and do not consume rid.
			return nil, false, err
		}
		if isOfferExpired() {
			return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired before Accept")
		}
		if claimed, alreadyConsumed := o.claimAccept(); !claimed {
			return nil, alreadyConsumed, envelope.New(envelope.CodeSuperseded, "lend invitation rid already accepting or consumed")
		}
		acc := Accept{
			Type:        msgTypeAccept,
			Version:     ProtocolVersion,
			RID:         o.Secret.RID,
			GrantDigest: append([]byte(nil), g.Ticket.GrantDigest...),
		}
		wt.beginAcceptWrite()
		_ = tlsConn.SetWriteDeadline(clampDeadline(offerCtx, time.Now().Add(o.hsTimeout())))
		writeErr := writeBootstrapFrame(tlsConn, acc)
		provedIncomplete := wt.finishAcceptWrite()
		if writeErr != nil {
			if provedIncomplete {
				// Transport proved the complete authenticated TLS 1.3 Accept
				// record (including its trailing AEAD tag) could not have been
				// sent: release the claim so rid stays reusable until x (S3-1).
				o.releaseAccept()
				if isOfferExpired() {
					return nil, true, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired before Accept")
				}
				if cerr := ctx.Err(); cerr != nil {
					return nil, true, cerr
				}
				return nil, false, wrapBootstrapErr("write lend Accept", writeErr)
			}
			// Complete record may have reached the transport; commit
			// conservatively so we never emit a second Accept on the same rid.
			o.commitConsume()
			return nil, true, wrapBootstrapErr("write lend Accept", writeErr)
		}
		o.commitConsume()
		// Detach pre-Grant offer deadline watcher BEFORE clearing deadlines and
		// handing the still-open TLS 1.3 connection to post-Accept signaling
		// (which may outlive offer expiry during the broker's pairedGrace).
		stopCtxWatch()
		_ = tlsConn.SetDeadline(time.Time{})
		keepOpen = true
		return &BootstrapResult{
			Grant:     &g,
			Token:     newGrantedPath("caller", &g, PurposeLend),
			Signaling: newSignalingConn(o.Secret.RID, tlsConn, connCleanup),
		}, true, nil

	default:
		return nil, false, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected lend decision type")
	}
}

func (o *CallerOffer) waitPingSchedule() (interval, timeout time.Duration, enabled bool) {
	if o.waitPingInterval < 0 {
		return 0, 0, false
	}
	interval = o.waitPingInterval
	if interval == 0 {
		interval = defaultWaitPingInterval
	}
	timeout = o.waitPingTimeout
	if timeout <= 0 {
		timeout = min(defaultWaitPingTimeout, interval)
	}
	return interval, timeout, true
}

func (o *CallerOffer) reconnectBackoffBounds() (initial, maxBackoff time.Duration) {
	maxBackoff = o.reconnectMaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultReconnectMaxBackoff
	}
	initial = o.reconnectInitialBackoff
	if initial <= 0 {
		initial = defaultReconnectInitialBackoff
	}
	if initial > maxBackoff {
		initial = maxBackoff
	}
	return initial, maxBackoff
}

// firstReadNotifyConn wraps a net.Conn and invokes onFirst once as soon as the
// first payload byte is read (signalling that a Provider has paired and begun
// the TLS 1.3 handshake on `/v1/lend`).
type firstReadNotifyConn struct {
	net.Conn
	once    sync.Once
	onFirst func()
}

func (c *firstReadNotifyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onFirst != nil {
		c.once.Do(c.onFirst)
	}
	return n, err
}

const (
	waitPingIdle uint32 = iota
	waitPingStopped
	waitPingClosing
)

// startWaitPing sends periodic RFC 6455 WebSocket Ping control frames while
// waiting idle on `/v1/lend` (zero application frames, so hibernated Durable
// Objects stay asleep).
//
// The idle Pong watchdog is decoupled from ws.Ping's context (which receives
// offerCtx, not WaitPingTimeout) and synchronized with stop() via a single
// atomic idle->stopped / idle->closing CAS, so once the first TLS byte arrives
// neither WaitPingTimeout nor coder/websocket's write-timeout callback can
// close the newly paired socket. Genuine transport failures while still idle
// still close ws so WaitForGrant re-enters on the same unconsumed rid.
func (o *CallerOffer) startWaitPing(offerCtx context.Context, ws *websocket.Conn) (stop func(), wait func()) {
	interval, timeout, enabled := o.waitPingSchedule()
	if !enabled || ws == nil {
		return func() {}, func() {}
	}
	var (
		state    atomic.Uint32
		stopOnce sync.Once
		stopCh   = make(chan struct{})
		doneCh   = make(chan struct{})
		pingWG   sync.WaitGroup
	)
	stop = func() {
		state.CompareAndSwap(waitPingIdle, waitPingStopped)
		stopOnce.Do(func() { close(stopCh) })
	}
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-offerCtx.Done():
				return
			case <-ticker.C:
				if state.Load() != waitPingIdle {
					return
				}
				pingRes := make(chan error, 1)
				pingWG.Add(1)
				go func() {
					defer pingWG.Done()
					pingRes <- ws.Ping(offerCtx)
				}()

				timer := time.NewTimer(timeout)
				select {
				case <-stopCh:
					timer.Stop()
					return
				case <-offerCtx.Done():
					timer.Stop()
					return
				case perr := <-pingRes:
					timer.Stop()
					if perr != nil {
						if offerCtx.Err() == nil && state.CompareAndSwap(waitPingIdle, waitPingClosing) {
							_ = ws.CloseNow()
						}
						return
					}
				case <-timer.C:
					if offerCtx.Err() == nil && state.CompareAndSwap(waitPingIdle, waitPingClosing) {
						_ = ws.CloseNow()
					}
					return
				}
			}
		}
	}()
	return stop, func() {
		<-doneCh
		pingWG.Wait()
	}
}

func isRetryableReentryCode(err error) bool {
	if err == nil {
		return false
	}
	switch envelope.As(err).Code {
	case envelope.CodeResourceLocked,
		envelope.CodeLendRouteOccupied,
		envelope.CodeBrokerRateLimited,
		envelope.CodeBrokerUnreachable:
		return true
	default:
		return false
	}
}

// isRetryableReentryDialFailure distinguishes transient re-entry failures
// (408/409/429, 5xx, unexpected 1xx/2xx non-upgrade proxy pages, and
// network/EOF/TLS/dial timeouts) from explicit permanent HTTP refusals
// (3xx redirects, 400/401/403/404/405/410/etc., or intentional no-redirect
// refusal) and terminal envelope errors.
func isRetryableReentryDialFailure(resp *http.Response, rawErr, mappedErr error) bool {
	if mappedErr == nil || errors.Is(rawErr, errRedirectsDisabled) {
		return false
	}
	if resp != nil {
		code := resp.StatusCode
		switch {
		case code == http.StatusConflict || code == http.StatusTooManyRequests || code == http.StatusRequestTimeout:
			return true
		case code >= 500 && code <= 599:
			return true
		case code >= 300 && code <= 499:
			return false
		default:
			// Unexpected 1xx/2xx non-upgrade responses (e.g. a temporary HTTP 200
			// maintenance page during WS upgrade) fall through to envelope check.
			return isRetryableReentryCode(mappedErr)
		}
	}
	return isRetryableReentryCode(mappedErr)
}

// jitteredBackoff applies equal jitter in [base/2, base] so synchronized
// reconnects spread out while staying strictly <= base and never spinning at 0.
func jitteredBackoff(base time.Duration) time.Duration {
	if base <= 1 {
		return base
	}
	half := base / 2
	span := base - half
	n, err := rand.Int(rand.Reader, big.NewInt(int64(span)+1))
	if err != nil {
		return base
	}
	return half + time.Duration(n.Int64())
}

func sleepOfferContext(offerCtx, parentCtx context.Context, isOfferExpired func() bool, d time.Duration) error {
	if d <= 0 {
		if isOfferExpired() {
			return envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		return parentCtx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-offerCtx.Done():
		if isOfferExpired() || parentCtx.Err() == nil {
			return envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		return parentCtx.Err()
	case <-timer.C:
		if isOfferExpired() {
			return envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		return parentCtx.Err()
	}
}

// WaitForGrant opens `/v1/lend?id=<rid>&role=caller&exp=<x>` and waits for an
// authenticated Grant or Deny, closing `/v1/lend` once Accept completes.
// Callers that perform post-Accept path signaling should call
// WaitForGrantWithSignaling instead.
func (o *CallerOffer) WaitForGrant(ctx context.Context, httpClient *http.Client) (*Grant, error) {
	res, err := o.WaitForGrantWithSignaling(ctx, httpClient)
	if err != nil {
		return nil, err
	}
	if res.Signaling != nil {
		_ = res.Signaling.Close()
	}
	return res.Grant, nil
}

// WaitForGrantWithSignaling opens `/v1/lend?id=<rid>&role=caller&exp=<x>` and
// waits for an authenticated Grant or Deny, keeping the mutually pinned TLS 1.3
// `/v1/lend` connection open in BootstrapResult.Signaling after Accept so
// post-Accept ICE/relay path signaling runs over the same pinned channel until
// Caller closes it after path commit (spec §3).
func (o *CallerOffer) WaitForGrantWithSignaling(ctx context.Context, httpClient *http.Client) (*BootstrapResult, error) {
	if o.IsConsumed() {
		return nil, envelope.New(envelope.CodeSuperseded, "lend invitation rid already consumed")
	}
	offerCtx, isOfferExpired, stopOfferWatch := o.withOfferDeadline(ctx)
	defer stopOfferWatch()

	initialBackoff, maxBackoff := o.reconnectBackoffBounds()
	emptyDropBackoff := initialBackoff
	var (
		attempt               int
		consecutiveEmptyDrops int
	)
	for {
		if o.IsConsumed() {
			return nil, envelope.New(envelope.CodeSuperseded, "lend invitation rid already consumed")
		}
		if isOfferExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		ws, err := o.dialCallerForAttempt(offerCtx, ctx, isOfferExpired, attempt, httpClient)
		if err != nil {
			if isOfferExpired() {
				return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
			}
			return nil, err
		}
		attempt++
		if o.OnWaiting != nil {
			o.OnWaiting()
		}

		connectedAt := time.Now()
		var firstByteSeen atomic.Bool
		stopPing, waitPing := o.startWaitPing(offerCtx, ws)
		// Bind WSToNetConn to a per-attempt context derived from parent ctx
		// (NOT offerCtx) so post-Accept signaling survives stopOfferWatch()
		// and offer expiry during the broker's pairedGrace window (spec §3).
		connCtx, connCancel := context.WithCancel(ctx)
		conn := WSToNetConn(connCtx, ws)
		connCleanup := func() {
			connCancel()
			_ = ws.CloseNow()
			_ = conn.Close()
		}
		waitConn := &firstReadNotifyConn{
			Conn: conn,
			onFirst: func() {
				firstByteSeen.Store(true)
				stopPing()
			},
		}
		res, terminal, berr := o.ServeBootstrapConnWithSignaling(offerCtx, waitConn, connCleanup)
		stopPing()
		waitPing()
		if res == nil {
			connCleanup()
		}

		if terminal {
			if isOfferExpired() && res == nil && !o.IsConsumed() {
				return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
			}
			return res, berr
		}
		if isOfferExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		pause := reentryPause
		if !firstByteSeen.Load() && time.Since(connectedAt) < maxBackoff {
			consecutiveEmptyDrops++
			if consecutiveEmptyDrops >= 2 {
				pause = jitteredBackoff(emptyDropBackoff)
				if emptyDropBackoff < maxBackoff {
					emptyDropBackoff *= 2
					if emptyDropBackoff > maxBackoff {
						emptyDropBackoff = maxBackoff
					}
				}
			}
		} else {
			consecutiveEmptyDrops = 0
			emptyDropBackoff = initialBackoff
		}
		if serr := sleepOfferContext(offerCtx, ctx, isOfferExpired, pause); serr != nil {
			return nil, serr
		}
	}
}

func (o *CallerOffer) dialCallerForAttempt(
	offerCtx, parentCtx context.Context,
	isOfferExpired func() bool,
	attempt int,
	httpClient *http.Client,
) (*websocket.Conn, error) {
	initial, maxBackoff := o.reconnectBackoffBounds()
	backoff := initial
	for {
		if isOfferExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if err := parentCtx.Err(); err != nil {
			return nil, err
		}
		dialCtx, dialCancel := context.WithTimeout(offerCtx, o.hsTimeout())
		ws, resp, rawErr := dialLendCallerRaw(dialCtx, o.Secret, o.now(), httpClient)
		dialCancel()
		if rawErr == nil {
			if isOfferExpired() {
				_ = ws.CloseNow()
				return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
			}
			if cerr := parentCtx.Err(); cerr != nil {
				_ = ws.CloseNow()
				return nil, cerr
			}
			return ws, nil
		}
		err := mapLendDialError("caller", resp, rawErr, o.now())
		if isOfferExpired() {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		if cerr := parentCtx.Err(); cerr != nil {
			return nil, cerr
		}
		if offerCtx.Err() != nil {
			return nil, envelope.New(envelope.CodeDeviceCodeExpired, "lend invitation expired")
		}
		// Never retry attempt 0 (fail fast before lend_link is emitted) and
		// never retry permanent HTTP refusals, redirects, or terminal errors.
		if attempt == 0 || !isRetryableReentryDialFailure(resp, rawErr, err) {
			return nil, err
		}
		wait := jitteredBackoff(backoff)
		if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
			if ra := rateLimitRetryAfter(resp, o.now(), maxBackoff); ra > wait {
				wait = ra
			}
		}
		if serr := sleepOfferContext(offerCtx, parentCtx, isOfferExpired, wait); serr != nil {
			return nil, serr
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func clampDeadline(ctx context.Context, d time.Time) time.Time {
	if dl, ok := ctx.Deadline(); ok && dl.Before(d) {
		return dl
	}
	return d
}

// closeTLSConn bounds the best-effort TLS close_notify write so closing a
// half-open or unbuffered stream can never block for Go's 5 s default Close
// deadline.
func closeTLSConn(c *tls.Conn) {
	if c == nil {
		return
	}
	// Go's crypto/tls.(*Conn).Close overwrites SetWriteDeadline with 5 s when
	// writing close_notify; close the underlying NetConn after a short grace
	// so stalled/unbuffered streams never stall negotiation teardown.
	timer := time.AfterFunc(50*time.Millisecond, func() {
		if nc := c.NetConn(); nc != nil {
			_ = nc.Close()
		}
	})
	_ = c.Close()
	timer.Stop()
}

func wrapBootstrapErr(phase string, err error) error {
	var envErr *envelope.Error
	if errors.As(err, &envErr) {
		return envErr
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s: connection closed", phase)
	}
	if code := websocket.CloseStatus(err); code != -1 {
		if code == websocket.StatusNormalClosure || code == websocket.StatusGoingAway {
			return envelope.New(envelope.CodeBrokerUnreachable, "%s: websocket closed (code %d)", phase, int(code))
		}
		return envelope.New(envelope.CodeApprovalBindingFailed, "%s: websocket closed (code %d)", phase, int(code))
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return envelope.New(envelope.CodeApprovalBindingFailed, "%s: tls alert (%s)", phase, alertErr.Error())
	}
	return envelope.New(envelope.CodeApprovalBindingFailed, "%s", phase)
}
