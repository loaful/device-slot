package tunnel

import (
	"context"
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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	frameVersion       = 1
	frameTypeData      = 1
	frameTypeEOF       = 2
	frameTypeClose     = 3
	maxFramePayload    = 128 * 1024
	maxWireMessageSize = 512 * 1024
)

// FenceCheck verifies that (leaseID, fence) is still the live active
// generation before admitting or decrypting a tunnel frame (spec §4, X1).
type FenceCheck func(leaseID string, fence uint64) error

// DeadlineCheck verifies that the lease has not expired on either the wall
// clock or the monotonic clock before reading or writing any tunnel frame
// (v0.3.0 spec §8).
type DeadlineCheck func() error

//go:noinline
func runDeadlineCheck(fn DeadlineCheck) error {
	if fn == nil {
		return nil
	}
	return fn()
}

// DualDeadline tracks a lease or offer deadline on BOTH the wall clock
// (stripped of any monotonic reading so OS sleep/wake jumps are caught) AND
// the monotonic clock (catching backward wall-clock steps).
type DualDeadline struct {
	leaseID     string
	expiresWall time.Time
	createdAt   time.Time
	createdMono time.Duration
	ttl         time.Duration
	nowWall     func() time.Time
	nowMono     func() time.Duration
}

// NewDualDeadline builds a wall+monotonic deadline bounded by both expiresWall
// and ttl elapsed from creation. nowWall and nowMono default to time.Now().
func NewDualDeadline(leaseID string, expiresWall time.Time, ttl time.Duration, nowWall func() time.Time, nowMono func() time.Duration) *DualDeadline {
	if nowWall == nil {
		nowWall = time.Now
	}
	created := nowWall()
	var createdMono time.Duration
	if nowMono != nil {
		createdMono = nowMono()
	}
	wall := expiresWall.UTC().Round(0)
	if ttl <= 0 && !wall.IsZero() {
		ttl = wall.Sub(created.UTC().Round(0))
	}
	return &DualDeadline{
		leaseID:     leaseID,
		expiresWall: wall,
		createdAt:   created,
		createdMono: createdMono,
		ttl:         ttl,
		nowWall:     nowWall,
		nowMono:     nowMono,
	}
}

// IsExpired reports whether either the wall-clock deadline or the monotonic
// elapsed TTL has been reached.
func (d *DualDeadline) IsExpired() bool {
	if d == nil || d.expiresWall.IsZero() {
		return false
	}
	now := d.nowWall()
	if !now.UTC().Round(0).Before(d.expiresWall) {
		return true
	}
	if d.ttl > 0 {
		var elapsed time.Duration
		if d.nowMono != nil {
			elapsed = d.nowMono() - d.createdMono
		} else {
			elapsed = now.Sub(d.createdAt)
		}
		if elapsed >= d.ttl {
			return true
		}
	}
	return false
}

// Remaining returns the smaller of the remaining wall-clock and monotonic
// durations, or 0 once expired.
func (d *DualDeadline) Remaining() time.Duration {
	if d == nil || d.expiresWall.IsZero() {
		return 0
	}
	now := d.nowWall()
	wallRem := d.expiresWall.Sub(now.UTC().Round(0))
	if wallRem <= 0 {
		return 0
	}
	rem := wallRem
	if d.ttl > 0 {
		var elapsed time.Duration
		if d.nowMono != nil {
			elapsed = d.nowMono() - d.createdMono
		} else {
			elapsed = now.Sub(d.createdAt)
		}
		monoRem := d.ttl - elapsed
		if monoRem < rem {
			rem = monoRem
		}
	}
	if rem <= 0 {
		return 0
	}
	return rem
}

// Check returns CodeLeaseExpired if the deadline has passed on either clock.
func (d *DualDeadline) Check() error {
	if d.IsExpired() {
		if d.leaseID != "" {
			return envelope.New(envelope.CodeLeaseExpired, "lease %s expired", d.leaseID)
		}
		return envelope.New(envelope.CodeLeaseExpired, "lease deadline expired")
	}
	return nil
}

// WithGrace derives a bounded DualDeadline anchored at the same creation
// instant on both wall and monotonic clocks, extended by grace. Used by the
// independent ctl lane so authenticated terminal notices and acks can complete
// immediately after the data barrier closes on lease expiry (spec §5.3).
func (d *DualDeadline) WithGrace(grace time.Duration) *DualDeadline {
	if d == nil || d.expiresWall.IsZero() {
		return nil
	}
	if grace < 0 {
		grace = 0
	}
	return &DualDeadline{
		leaseID:     d.leaseID,
		expiresWall: d.expiresWall.Add(grace),
		createdAt:   d.createdAt,
		createdMono: d.createdMono,
		ttl:         d.ttl + grace,
		nowWall:     d.nowWall,
		nowMono:     d.nowMono,
	}
}

// CallerAuth carries the caller's cryptographic credentials for the end-to-end
// tunnel handshake. Exactly one of Ed25519Priv (enrolled principal) or
// DisklessX25519Priv (memory-only approved request key) must be populated.
type CallerAuth struct {
	// Ed25519Priv is the enrolled principal's Ed25519 private key.
	Ed25519Priv ed25519.PrivateKey
	// DisklessX25519Priv is the memory-only X25519 private key approved via
	// device-code flow (§2.1); its public key matches Ticket.CallerPubKey.
	DisklessX25519Priv *ecdh.PrivateKey
	// ExpectedHostPub MUST be populated with the independently trusted 32-byte
	// Host Ed25519 public key (pinned host identity for enrolled callers, or
	// the SAS-bound host public key for diskless approval, S1-03).
	ExpectedHostPub ed25519.PublicKey
	// CheckDeadline optionally enforces wall+monotonic deadline expiry before
	// every read and write frame on the caller data lane (v0.3.0 spec §8).
	CheckDeadline DeadlineCheck
	// CtlCheckDeadline optionally enforces a bounded wall+monotonic deadline on
	// the independent ctl lane (allowing bounded terminal delivery after data
	// barrier expiry per spec §5.3). Defaults to CheckDeadline when nil.
	CtlCheckDeadline DeadlineCheck
}

// HostAuth carries the host's cryptographic credentials for one live lease.
type HostAuth struct {
	Ticket                *Ticket
	HostPriv              ed25519.PrivateKey
	HostEphPriv           *ecdh.PrivateKey
	ExpectedCallerEd25519 ed25519.PublicKey // optional: for share grants, proves Caller holds caller_pub_key even under forced relay
	CheckFence            FenceCheck
	CheckDeadline         DeadlineCheck
	CtlCheckFence         FenceCheck    // generation-only check for ctl lane (independent of bridge.CheckActive, spec §5.3)
	CtlCheckDeadline      DeadlineCheck // bounded deadline for ctl lane; defaults to CheckDeadline when nil
}

type wsClientHello struct {
	Version      int    `json:"v"`
	LeaseID      string `json:"lease_id"`
	Fence        uint64 `json:"fence"`
	Channel      string `json:"channel"`
	StreamID     uint32 `json:"stream_id"`
	CallerEphPub []byte `json:"caller_eph_pub"`
	CallerNonce  []byte `json:"caller_nonce"`
	CallerSig    []byte `json:"caller_sig,omitempty"`   // Ed25519 sig (enrolled caller)
	ClientProof  []byte `json:"client_proof,omitempty"` // HMAC proof over static DH (diskless caller)
}

type wsServerHello struct {
	Version       int    `json:"v"`
	LeaseID       string `json:"lease_id"`
	Fence         uint64 `json:"fence"`
	Channel       string `json:"channel"`
	StreamID      uint32 `json:"stream_id"`
	HostEphPub    []byte `json:"host_eph_pub"`
	HostNonce     []byte `json:"host_nonce"`
	HostSig       []byte `json:"host_sig"`
	ServerConfirm []byte `json:"server_confirm"`
}

type wsClientConfirm struct {
	Version       int    `json:"v"`
	ClientConfirm []byte `json:"client_confirm"`
}

// GenerateX25519Keypair creates a fresh X25519 ephemeral keypair.
func GenerateX25519Keypair() (*ecdh.PrivateKey, error) {
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate x25519 keypair: %v", err)
	}
	return priv, nil
}

// frameConn abstracts a message-framed bidirectional connection (either a
// WebSocket over the relay or a length-prefixed bidirectional stream). Both
// carry identical X25519 + HKDF-SHA256 + AES-256-GCM handshakes and fenced frames.
type frameConn interface {
	SetReadLimit(limit int64)
	ReadMessage(ctx context.Context) ([]byte, error)
	WriteMessage(ctx context.Context, p []byte) error
	CloseNow() error
	LastCloseCode() int
}

type wsFrameConn struct {
	ws        *websocket.Conn
	closeCode atomic.Int32
}

func newWSFrameConn(ws *websocket.Conn) *wsFrameConn {
	return &wsFrameConn{ws: ws}
}

func (w *wsFrameConn) SetReadLimit(limit int64) { w.ws.SetReadLimit(limit) }

var errWSTransport = errors.New("websocket transport error")

func (w *wsFrameConn) sanitizeCloseErr(err error) error {
	if err == nil {
		return nil
	}
	if code := websocket.CloseStatus(err); code != -1 {
		w.closeCode.CompareAndSwap(0, int32(code))
		return websocket.CloseError{Code: code}
	}
	var envErr *envelope.Error
	if errors.As(err, &envErr) {
		return envErr
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return err
	}
	return errWSTransport
}

func (w *wsFrameConn) LastCloseCode() int {
	return int(w.closeCode.Load())
}

func (w *wsFrameConn) ReadMessage(ctx context.Context) ([]byte, error) {
	msgType, raw, err := w.ws.Read(ctx)
	if err != nil {
		return nil, w.sanitizeCloseErr(err)
	}
	if msgType != websocket.MessageBinary {
		return nil, envelope.New(envelope.CodeTicketInvalid, "non-binary tunnel frame")
	}
	return raw, nil
}

func (w *wsFrameConn) WriteMessage(ctx context.Context, p []byte) error {
	err := w.ws.Write(ctx, websocket.MessageBinary, p)
	if err != nil {
		return w.sanitizeCloseErr(err)
	}
	return nil
}

func (w *wsFrameConn) CloseNow() error { return w.ws.CloseNow() }

type netFrameConn struct {
	conn      net.Conn
	readLimit atomic.Int64
	closed    atomic.Bool

	rxMu  sync.Mutex
	txMu  sync.Mutex
	txBuf []byte
}

func newNetFrameConn(conn net.Conn) *netFrameConn {
	nc := &netFrameConn{conn: conn}
	nc.readLimit.Store(maxWireMessageSize)
	return nc
}

func (n *netFrameConn) SetReadLimit(limit int64) {
	if limit > 0 {
		n.readLimit.Store(limit)
	}
}

func (n *netFrameConn) ReadMessage(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	n.rxMu.Lock()
	defer n.rxMu.Unlock()

	if dl, ok := ctx.Deadline(); ok {
		_ = n.conn.SetReadDeadline(dl)
	}
	var (
		doneCh chan struct{}
		stop   func() bool
	)
	if ctx.Done() != nil {
		doneCh = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(doneCh)
			_ = n.conn.SetReadDeadline(time.Unix(1, 0))
		})
	}
	defer func() {
		if stop != nil && !stop() {
			<-doneCh
		}
		if !n.closed.Load() {
			_ = n.conn.SetReadDeadline(time.Time{})
		}
	}()

	var hdr [4]byte
	if _, err := io.ReadFull(n.conn, hdr[:]); err != nil {
		return nil, err
	}
	size := int64(binary.BigEndian.Uint32(hdr[:]))
	limit := n.readLimit.Load()
	if size < 0 || size > limit {
		_ = n.CloseNow()
		return nil, envelope.New(envelope.CodeTicketInvalid, "direct tunnel frame size %d exceeds limit %d", size, limit)
	}
	buf := make([]byte, size)
	if size > 0 {
		if _, err := io.ReadFull(n.conn, buf); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func (n *netFrameConn) WriteMessage(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if int64(len(p)) > maxWireMessageSize {
		return envelope.New(envelope.CodeInvalidInput, "direct tunnel frame length %d exceeds max %d", len(p), maxWireMessageSize)
	}
	n.txMu.Lock()
	defer n.txMu.Unlock()

	if dl, ok := ctx.Deadline(); ok {
		_ = n.conn.SetWriteDeadline(dl)
	}
	var (
		doneCh chan struct{}
		stop   func() bool
	)
	if ctx.Done() != nil {
		doneCh = make(chan struct{})
		stop = context.AfterFunc(ctx, func() {
			defer close(doneCh)
			_ = n.conn.SetWriteDeadline(time.Unix(1, 0))
		})
	}
	defer func() {
		if stop != nil && !stop() {
			<-doneCh
		}
		if !n.closed.Load() {
			_ = n.conn.SetWriteDeadline(time.Time{})
		}
	}()

	need := 4 + len(p)
	if cap(n.txBuf) < need {
		n.txBuf = make([]byte, need)
	} else {
		n.txBuf = n.txBuf[:need]
	}
	binary.BigEndian.PutUint32(n.txBuf[:4], uint32(len(p)))
	copy(n.txBuf[4:], p)
	_, err := n.conn.Write(n.txBuf)
	return err
}

func (n *netFrameConn) CloseNow() error {
	n.closed.Store(true)
	return n.conn.Close()
}

func (n *netFrameConn) CloseWrite() error {
	if cw, ok := n.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (n *netFrameConn) LastCloseCode() int { return 0 }

// HandshakeCaller performs the mutually authenticated X25519 + HKDF-SHA256
// handshake on a dialed data WebSocket and returns a fenced EncryptedConn.
func HandshakeCaller(
	ctx context.Context,
	ws *websocket.Conn,
	ticket *Ticket,
	auth CallerAuth,
	channel string,
	streamID uint32,
	now time.Time,
) (*EncryptedConn, error) {
	return handshakeCallerFrame(ctx, newWSFrameConn(ws), ticket, auth, channel, streamID, now)
}

// HandshakeCallerConn performs the identical mutually authenticated X25519 +
// HKDF-SHA256 + AES-256-GCM handshake over a raw bidirectional stream.
func HandshakeCallerConn(
	ctx context.Context,
	conn net.Conn,
	ticket *Ticket,
	auth CallerAuth,
	channel string,
	streamID uint32,
	now time.Time,
) (*EncryptedConn, error) {
	if conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil direct connection")
	}
	return handshakeCallerFrame(ctx, newNetFrameConn(conn), ticket, auth, channel, streamID, now)
}

func wrapHandshakeReadErr(phase string, err error) error {
	return wrapHandshakeIOErr(phase, err)
}

func wrapHandshakeIOErr(phase string, err error) error {
	var envErr *envelope.Error
	if errors.As(err, &envErr) {
		return envErr
	}
	if code := websocket.CloseStatus(err); code != -1 {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s: websocket closed (code %d)", phase, int(code))
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s: timed out", phase)
	}
	if errors.Is(err, context.Canceled) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s: cancelled", phase)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return envelope.New(envelope.CodeBrokerUnreachable, "%s: connection closed", phase)
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "%s: transport error", phase)
}

func handshakeCallerFrame(
	ctx context.Context,
	fc frameConn,
	ticket *Ticket,
	auth CallerAuth,
	channel string,
	streamID uint32,
	now time.Time,
) (*EncryptedConn, error) {
	if auth.CheckDeadline != nil {
		if err := auth.CheckDeadline(); err != nil {
			return nil, err
		}
	}
	if err := VerifyTicket(ticket, auth.ExpectedHostPub, now); err != nil {
		return nil, err
	}
	fc.SetReadLimit(maxWireMessageSize)

	hsCtx := ctx

	cEphPriv, err := GenerateX25519Keypair()
	if err != nil {
		return nil, err
	}
	cNonce := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, cNonce); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate caller nonce: %v", err)
	}

	hostLeaseEphPub, err := ecdh.X25519().NewPublicKey(ticket.HostEphPubKey)
	if err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid host ephemeral pubkey in ticket: %v", err)
	}

	hello := wsClientHello{
		Version:      frameVersion,
		LeaseID:      ticket.LeaseID,
		Fence:        ticket.Fence,
		Channel:      channel,
		StreamID:     streamID,
		CallerEphPub: cEphPriv.PublicKey().Bytes(),
		CallerNonce:  cNonce,
	}

	var leaseDH []byte
	if ticket.Diskless {
		if auth.DisklessX25519Priv == nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "diskless lease requires in-memory x25519 key")
		}
		if subtle.ConstantTimeCompare(auth.DisklessX25519Priv.PublicKey().Bytes(), ticket.CallerPubKey) != 1 {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller diskless key does not match lease ticket")
		}
		leaseDH, err = auth.DisklessX25519Priv.ECDH(hostLeaseEphPub)
		if err != nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "compute diskless static dh: %v", err)
		}
		proofKey, err := hkdf.Key(sha256.New, leaseDH, ticket.GrantDigest, "device-slot-v1|diskless-client-proof", 32)
		if err != nil {
			return nil, envelope.New(envelope.CodeInternal, "derive diskless proof key: %v", err)
		}
		hello.ClientProof = computeHMAC(proofKey, clientHelloSigningBytes(hello, ticket))
		if len(auth.Ed25519Priv) == ed25519.PrivateKeySize {
			hello.CallerSig = ed25519.Sign(auth.Ed25519Priv, clientHelloSigningBytes(hello, ticket))
		}
	} else {
		if len(auth.Ed25519Priv) != ed25519.PrivateKeySize {
			return nil, envelope.New(envelope.CodeTicketInvalid, "enrolled lease requires caller ed25519 key")
		}
		pub := auth.Ed25519Priv.Public().(ed25519.PublicKey)
		if subtle.ConstantTimeCompare(pub, ticket.CallerPubKey) != 1 {
			return nil, envelope.New(envelope.CodeTicketInvalid, "caller ed25519 key does not match lease ticket")
		}
		leaseDH, err = cEphPriv.ECDH(hostLeaseEphPub)
		if err != nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "compute enrolled lease dh: %v", err)
		}
		hello.CallerSig = ed25519.Sign(auth.Ed25519Priv, clientHelloSigningBytes(hello, ticket))
	}

	rawHello, err := json.Marshal(hello)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal client hello: %v", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	if err := fc.WriteMessage(hsCtx, rawHello); err != nil {
		return nil, wrapHandshakeIOErr("write tunnel client hello", err)
	}

	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	rawSrv, err := fc.ReadMessage(hsCtx)
	if err != nil {
		return nil, wrapHandshakeIOErr("read tunnel server hello", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	var srvHello wsServerHello
	if err := json.Unmarshal(rawSrv, &srvHello); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "unmarshal server hello failed")
	}
	if srvHello.Version != frameVersion ||
		srvHello.LeaseID != ticket.LeaseID ||
		srvHello.Fence != ticket.Fence ||
		srvHello.Channel != channel ||
		srvHello.StreamID != streamID ||
		len(srvHello.HostEphPub) != 32 ||
		len(srvHello.HostNonce) != 32 ||
		len(srvHello.HostSig) != ed25519.SignatureSize {
		return nil, envelope.New(envelope.CodeTicketInvalid, "malformed server hello")
	}

	transcript := handshakeTranscript(hello, srvHello, ticket)
	if !ed25519.Verify(ed25519.PublicKey(ticket.HostPubKey), transcript, srvHello.HostSig) {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "host handshake signature failed (possible broker key substitution)")
	}

	hEphPub, err := ecdh.X25519().NewPublicKey(srvHello.HostEphPub)
	if err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid host channel ephemeral key: %v", err)
	}
	ephDH, err := cEphPriv.ECDH(hEphPub)
	if err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "compute channel ecdh: %v", err)
	}

	keys, err := deriveSessionKeys(ephDH, leaseDH, transcript, ticket.LeaseID, ticket.Fence, channel, streamID)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(srvHello.ServerConfirm, keys.serverConfirm) != 1 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "host key confirmation mismatch")
	}

	rawConfirm, err := json.Marshal(wsClientConfirm{
		Version:       frameVersion,
		ClientConfirm: keys.clientConfirm,
	})
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal client confirm: %v", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	if err := fc.WriteMessage(hsCtx, rawConfirm); err != nil {
		return nil, wrapHandshakeIOErr("write tunnel client confirm", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}

	ec, err := newEncryptedConn(fc, ticket.LeaseID, ticket.Fence, streamID, keys.c2hKey, keys.h2cKey, nil, auth.CheckDeadline)
	if err != nil {
		return nil, err
	}
	ec.isClient = true
	ec.channel = channel
	ec.substreamMaster = keys.substreamMaster
	ec.hsWireFrames = 3
	ec.hsWireBytes = uint64(len(rawHello) + len(rawSrv) + len(rawConfirm))
	return ec, nil
}

// HandshakeHost verifies an inbound caller tunnel handshake against HostAuth
// and live fence state, refusing any unauthorized, stale, or MITM'd session.
func HandshakeHost(
	ctx context.Context,
	ws *websocket.Conn,
	auth HostAuth,
	channel string,
	streamID uint32,
) (*EncryptedConn, error) {
	return handshakeHostFrame(ctx, newWSFrameConn(ws), auth, channel, streamID)
}

// HandshakeHostConn performs the identical mutually authenticated host
// handshake over a raw bidirectional stream.
func HandshakeHostConn(
	ctx context.Context,
	conn net.Conn,
	auth HostAuth,
	channel string,
	streamID uint32,
) (*EncryptedConn, error) {
	if conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil direct connection")
	}
	return handshakeHostFrame(ctx, newNetFrameConn(conn), auth, channel, streamID)
}

func handshakeHostFrame(
	ctx context.Context,
	fc frameConn,
	auth HostAuth,
	channel string,
	streamID uint32,
) (*EncryptedConn, error) {
	if auth.Ticket == nil || auth.HostEphPriv == nil || len(auth.HostPriv) != ed25519.PrivateKeySize {
		return nil, envelope.New(envelope.CodeInternal, "incomplete host tunnel auth")
	}
	if auth.CheckDeadline != nil {
		if err := auth.CheckDeadline(); err != nil {
			return nil, err
		}
	}
	if auth.CheckFence != nil {
		if err := auth.CheckFence(auth.Ticket.LeaseID, auth.Ticket.Fence); err != nil {
			return nil, err
		}
	}
	fc.SetReadLimit(maxWireMessageSize)

	hsCtx := ctx

	rawHello, err := fc.ReadMessage(hsCtx)
	if err != nil {
		return nil, wrapHandshakeIOErr("read tunnel client hello", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	var hello wsClientHello
	if err := json.Unmarshal(rawHello, &hello); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "unmarshal client hello failed")
	}
	if hello.Version != frameVersion ||
		hello.LeaseID != auth.Ticket.LeaseID ||
		hello.Fence != auth.Ticket.Fence ||
		hello.Channel != channel ||
		hello.StreamID != streamID ||
		len(hello.CallerEphPub) != 32 ||
		len(hello.CallerNonce) != 32 {
		return nil, envelope.New(envelope.CodeFenceMismatch, "tunnel client hello lease/fence/channel mismatch")
	}
	if auth.CheckFence != nil {
		if err := auth.CheckFence(hello.LeaseID, hello.Fence); err != nil {
			return nil, err
		}
	}

	cEphPub, err := ecdh.X25519().NewPublicKey(hello.CallerEphPub)
	if err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "invalid caller ephemeral pubkey: %v", err)
	}

	var leaseDH []byte
	if auth.Ticket.Diskless {
		callerAuthPub, err := ecdh.X25519().NewPublicKey(auth.Ticket.CallerPubKey)
		if err != nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "invalid approved caller pubkey: %v", err)
		}
		leaseDH, err = auth.HostEphPriv.ECDH(callerAuthPub)
		if err != nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "compute host static dh: %v", err)
		}
		proofKey, err := hkdf.Key(sha256.New, leaseDH, auth.Ticket.GrantDigest, "device-slot-v1|diskless-client-proof", 32)
		if err != nil {
			return nil, envelope.New(envelope.CodeInternal, "derive diskless proof key: %v", err)
		}
		expectedProof := computeHMAC(proofKey, clientHelloSigningBytes(hello, auth.Ticket))
		if subtle.ConstantTimeCompare(hello.ClientProof, expectedProof) != 1 {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller diskless proof verification failed")
		}
		if len(auth.ExpectedCallerEd25519) > 0 {
			if len(auth.ExpectedCallerEd25519) != ed25519.PublicKeySize ||
				len(hello.CallerSig) != ed25519.SignatureSize ||
				!ed25519.Verify(auth.ExpectedCallerEd25519, clientHelloSigningBytes(hello, auth.Ticket), hello.CallerSig) {
				return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller ed25519 signature verification failed")
			}
		}
	} else {
		if len(hello.CallerSig) != ed25519.SignatureSize {
			return nil, envelope.New(envelope.CodeTicketInvalid, "missing caller signature in client hello")
		}
		if !ed25519.Verify(ed25519.PublicKey(auth.Ticket.CallerPubKey), clientHelloSigningBytes(hello, auth.Ticket), hello.CallerSig) {
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller ed25519 signature verification failed (possible broker key substitution)")
		}
		leaseDH, err = auth.HostEphPriv.ECDH(cEphPub)
		if err != nil {
			return nil, envelope.New(envelope.CodeTicketInvalid, "compute host lease dh: %v", err)
		}
	}

	hEphPriv, err := GenerateX25519Keypair()
	if err != nil {
		return nil, err
	}
	hNonce := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, hNonce); err != nil {
		return nil, envelope.New(envelope.CodeInternal, "generate host nonce: %v", err)
	}

	ephDH, err := hEphPriv.ECDH(cEphPub)
	if err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "compute host channel ecdh: %v", err)
	}

	srvHello := wsServerHello{
		Version:    frameVersion,
		LeaseID:    auth.Ticket.LeaseID,
		Fence:      auth.Ticket.Fence,
		Channel:    channel,
		StreamID:   streamID,
		HostEphPub: hEphPriv.PublicKey().Bytes(),
		HostNonce:  hNonce,
	}
	transcript := handshakeTranscript(hello, srvHello, auth.Ticket)
	keys, err := deriveSessionKeys(ephDH, leaseDH, transcript, auth.Ticket.LeaseID, auth.Ticket.Fence, channel, streamID)
	if err != nil {
		return nil, err
	}
	srvHello.ServerConfirm = keys.serverConfirm
	srvHello.HostSig = ed25519.Sign(auth.HostPriv, transcript)

	rawSrv, err := json.Marshal(srvHello)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "marshal server hello: %v", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	if err := fc.WriteMessage(hsCtx, rawSrv); err != nil {
		return nil, wrapHandshakeIOErr("write tunnel server hello", err)
	}

	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	rawConfirm, err := fc.ReadMessage(hsCtx)
	if err != nil {
		return nil, wrapHandshakeIOErr("read tunnel client confirm", err)
	}
	if err := runDeadlineCheck(auth.CheckDeadline); err != nil {
		return nil, err
	}
	var confirm wsClientConfirm
	if err := json.Unmarshal(rawConfirm, &confirm); err != nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "unmarshal client confirm failed")
	}
	if confirm.Version != frameVersion || subtle.ConstantTimeCompare(confirm.ClientConfirm, keys.clientConfirm) != 1 {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "caller key confirmation mismatch")
	}
	if auth.CheckFence != nil {
		if err := auth.CheckFence(auth.Ticket.LeaseID, auth.Ticket.Fence); err != nil {
			return nil, err
		}
	}

	if auth.CheckDeadline != nil {
		if err := auth.CheckDeadline(); err != nil {
			return nil, err
		}
	}
	ec, err := newEncryptedConn(fc, auth.Ticket.LeaseID, auth.Ticket.Fence, streamID, keys.h2cKey, keys.c2hKey, auth.CheckFence, auth.CheckDeadline)
	if err != nil {
		return nil, err
	}
	ec.isClient = false
	ec.channel = channel
	ec.hostPayload = !strings.Contains(channel, ChannelCtl)
	ec.substreamMaster = keys.substreamMaster
	ec.hsWireFrames = 3
	ec.hsWireBytes = uint64(len(rawHello) + len(rawSrv) + len(rawConfirm))
	return ec, nil
}

type derivedKeys struct {
	c2hKey          []byte
	h2cKey          []byte
	clientConfirm   []byte
	serverConfirm   []byte
	substreamMaster []byte
}

func deriveSessionKeys(ephDH, leaseDH, transcript []byte, leaseID string, fence uint64, channel string, streamID uint32) (derivedKeys, error) {
	ikm := make([]byte, 0, len(ephDH)+len(leaseDH))
	ikm = append(ikm, ephDH...)
	ikm = append(ikm, leaseDH...)

	baseInfo := fmt.Sprintf("device-slot-v1|%s|%d|%s|%d", leaseID, fence, channel, streamID)
	c2h, err := hkdf.Key(sha256.New, ikm, transcript, baseInfo+"|c2h", 32)
	if err != nil {
		return derivedKeys{}, envelope.New(envelope.CodeInternal, "hkdf c2h: %v", err)
	}
	h2c, err := hkdf.Key(sha256.New, ikm, transcript, baseInfo+"|h2c", 32)
	if err != nil {
		return derivedKeys{}, envelope.New(envelope.CodeInternal, "hkdf h2c: %v", err)
	}
	cc, err := hkdf.Key(sha256.New, ikm, transcript, baseInfo+"|confirm-c", 32)
	if err != nil {
		return derivedKeys{}, envelope.New(envelope.CodeInternal, "hkdf confirm-c: %v", err)
	}
	sc, err := hkdf.Key(sha256.New, ikm, transcript, baseInfo+"|confirm-s", 32)
	if err != nil {
		return derivedKeys{}, envelope.New(envelope.CodeInternal, "hkdf confirm-s: %v", err)
	}
	sub, err := hkdf.Key(sha256.New, ikm, transcript, baseInfo+"|substream", 32)
	if err != nil {
		return derivedKeys{}, envelope.New(envelope.CodeInternal, "hkdf substream: %v", err)
	}
	return derivedKeys{
		c2hKey:          c2h,
		h2cKey:          h2c,
		clientConfirm:   cc,
		serverConfirm:   sc,
		substreamMaster: sub,
	}, nil
}

func clientHelloSigningBytes(h wsClientHello, t *Ticket) []byte {
	var b []byte
	b = append(b, "device-slot-hs-client-v1\x00"...)
	b = appendUint32(b, uint32(h.Version))
	b = appendLenStr(b, h.LeaseID)
	b = appendUint64(b, h.Fence)
	b = appendLenStr(b, h.Channel)
	b = appendUint32(b, h.StreamID)
	b = appendLenBytes(b, h.CallerEphPub)
	b = appendLenBytes(b, h.CallerNonce)
	b = appendLenBytes(b, t.HostPubKey)
	b = appendLenBytes(b, t.HostEphPubKey)
	b = appendLenBytes(b, t.GrantDigest)
	return b
}

func handshakeTranscript(ch wsClientHello, sh wsServerHello, t *Ticket) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte("device-slot-hs-transcript-v1\x00"))
	_, _ = h.Write(clientHelloSigningBytes(ch, t))
	_, _ = h.Write(appendLenBytes(nil, ch.CallerSig))
	_, _ = h.Write(appendLenBytes(nil, ch.ClientProof))
	_, _ = h.Write(appendLenBytes(nil, sh.HostEphPub))
	_, _ = h.Write(appendLenBytes(nil, sh.HostNonce))
	_, _ = h.Write(appendLenBytes(nil, t.CallerPubKey))
	return h.Sum(nil)
}

func computeHMAC(key, msg []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(msg)
	return m.Sum(nil)
}

// EncryptedConn wraps one framed connection (WebSocket or direct net.Conn)
// with per-frame AES-256-GCM encryption, (stream_id, monotonic_counter) 12-byte
// nonces, (lease_id, fence) authenticated headers, strict monotonic replay
// rejection, and half-close EOF frames.
type EncryptedConn struct {
	fc            frameConn
	leaseID       string
	fence         uint64
	streamID      uint32
	isClient      bool
	hostPayload   bool // Host side of a data or screen lane (observed by ObserveHostPayloadWrites)
	channel       string
	checkFence    FenceCheck
	checkDeadline DeadlineCheck

	substreamMu     sync.Mutex
	substreamMaster []byte

	ctx    context.Context
	cancel context.CancelFunc
	closed atomic.Bool

	txBytes      atomic.Uint64
	rxBytes      atomic.Uint64
	txWireBytes  atomic.Uint64
	rxWireBytes  atomic.Uint64
	txFrames     atomic.Uint64
	rxFrames     atomic.Uint64
	lastTXSeq    atomic.Uint64
	lastRXSeq    atomic.Uint64
	hsWireFrames uint64
	hsWireBytes  uint64

	hookMu   sync.RWMutex
	onTX     func(counter uint64)
	onAuthRX func(counter uint64, payloadLen int)

	txMu      sync.Mutex
	txAEAD    cipher.AEAD
	txCounter uint64
	txEOF     bool
	txScratch []byte

	rxMu          sync.Mutex
	rxAEAD        cipher.AEAD
	rxLastCounter uint64
	rxEOF         bool
	rxBuf         []byte
	rxScratch     []byte
}

// SetHooks installs optional record-layer observability callbacks used by the
// liveness watchdog: onTX runs when a record is sealed and handed to the
// carrier (before carrier write may block), and onAuthRX runs immediately after
// AEAD.Open authenticates an inbound record (independent of application reads).
func (c *EncryptedConn) SetHooks(onTX func(counter uint64), onAuthRX func(counter uint64, payloadLen int)) {
	c.hookMu.Lock()
	c.onTX = onTX
	c.onAuthRX = onAuthRX
	c.hookMu.Unlock()
}

// TxBytes returns total authenticated payload bytes transmitted on this lane.
func (c *EncryptedConn) TxBytes() uint64 { return c.txBytes.Load() }

// RxBytes returns total authenticated payload bytes received on this lane.
func (c *EncryptedConn) RxBytes() uint64 { return c.rxBytes.Load() }

// TxFrames returns total authenticated records transmitted on this lane.
func (c *EncryptedConn) TxFrames() uint64 { return c.txFrames.Load() }

// RxFrames returns total authenticated records received on this lane.
func (c *EncryptedConn) RxFrames() uint64 { return c.rxFrames.Load() }

// LastTXSeq returns the highest transmitted record counter on this lane.
func (c *EncryptedConn) LastTXSeq() uint64 { return c.lastTXSeq.Load() }

// LastAuthRXSeq returns the highest authenticated received record counter.
func (c *EncryptedConn) LastAuthRXSeq() uint64 { return c.lastRXSeq.Load() }

// WSCloseCode returns the first observed WebSocket close status code on this
// lane, or 0 for non-WebSocket carriers or transport errors without a close frame.
//
//go:noinline
func (c *EncryptedConn) WSCloseCode() int {
	if c == nil || c.fc == nil {
		return 0
	}
	return c.fc.LastCloseCode()
}

// LeaseID returns the bound lease ID for this encrypted lane.
func (c *EncryptedConn) LeaseID() string { return c.leaseID }

// Fence returns the bound lease fence generation for this encrypted lane.
func (c *EncryptedConn) Fence() uint64 { return c.fence }

// TxWireBytes returns total encrypted wire bytes transmitted on this lane
// (matching WebSocket binary message lengths counted by the relay broker).
func (c *EncryptedConn) TxWireBytes() uint64 { return c.txWireBytes.Load() }

// RxWireBytes returns total encrypted wire bytes received on this lane.
func (c *EncryptedConn) RxWireBytes() uint64 { return c.rxWireBytes.Load() }

// HandshakeWireStats returns the exact WebSocket frame count and wire bytes
// exchanged during this lane's handshake (3 frames for relay handshakes, 0 for
// derived QUIC substreams).
func (c *EncryptedConn) HandshakeWireStats() (frames, wireBytes uint64) {
	return c.hsWireFrames, c.hsWireBytes
}

// WireCostForPayload returns the exact encrypted frame count and wire byte size
// that Write(payload) will emit on this EncryptedConn.
func (c *EncryptedConn) WireCostForPayload(payloadLen int) (frames, wireBytes uint64) {
	if payloadLen <= 0 {
		return 1, uint64(fixedHeaderSize + len(c.leaseID) + c.txAEAD.Overhead())
	}
	chunks := (payloadLen + maxFramePayload - 1) / maxFramePayload
	overhead := fixedHeaderSize + len(c.leaseID) + c.txAEAD.Overhead()
	return uint64(chunks), uint64(chunks*overhead + payloadLen)
}

// DeriveSubstream constructs an independent per-ADB-stream EncryptedConn bound
// to this handshaked lane's grant-derived substream master secret (spec §9 C1).
// Each substream gets unique directional AES-256-GCM keys, its own strict
// consecutive frame counters, and the same live pre-AEAD.Open CheckFence and
// CheckDeadline enforcement as the parent lane.
func (c *EncryptedConn) DeriveSubstream(conn net.Conn, streamID uint32) (*EncryptedConn, error) {
	return c.DeriveNamedSubstream(conn, streamID, "substream")
}

// DeriveNamedSubstream constructs an independent EncryptedConn with HKDF domain
// separation (e.g. "substream", "screen-video", "screen-input") bound to this
// handshaked lane's substream master secret.
func (c *EncryptedConn) DeriveNamedSubstream(conn net.Conn, streamID uint32, domain string) (*EncryptedConn, error) {
	if c == nil || conn == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "nil parent or substream connection")
	}
	if streamID < 2 {
		return nil, envelope.New(envelope.CodeInvalidInput, "substream id %d must be >= 2", streamID)
	}
	if domain == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "substream HKDF domain must be non-empty")
	}
	if c.checkDeadline != nil {
		if err := c.checkDeadline(); err != nil {
			return nil, err
		}
	}
	if c.checkFence != nil {
		if err := c.checkFence(c.leaseID, c.fence); err != nil {
			return nil, err
		}
	}
	c.substreamMu.Lock()
	if c.closed.Load() || len(c.substreamMaster) != 32 {
		c.substreamMu.Unlock()
		return nil, io.EOF
	}
	master := append([]byte(nil), c.substreamMaster...)
	c.substreamMu.Unlock()
	defer clear(master)

	info := fmt.Sprintf("device-slot-%s-v1|%s|%d|%s|%d", domain, c.leaseID, c.fence, c.channel, streamID)
	c2h, err := hkdf.Key(sha256.New, master, nil, info+"|c2h", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "hkdf %s c2h: %v", domain, err)
	}
	h2c, err := hkdf.Key(sha256.New, master, nil, info+"|h2c", 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "hkdf %s h2c: %v", domain, err)
	}
	txKey, rxKey := h2c, c2h
	if c.isClient {
		txKey, rxKey = c2h, h2c
	}
	sub, err := newEncryptedConn(newNetFrameConn(conn), c.leaseID, c.fence, streamID, txKey, rxKey, c.checkFence, c.checkDeadline)
	if err != nil {
		return nil, err
	}
	sub.isClient = c.isClient
	sub.hostPayload = c.hostPayload
	return sub, nil
}

func newEncryptedConn(
	fc frameConn,
	leaseID string,
	fence uint64,
	streamID uint32,
	txKey, rxKey []byte,
	checkFence FenceCheck,
	checkDeadline DeadlineCheck,
) (*EncryptedConn, error) {
	txBlock, err := aes.NewCipher(txKey)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "aes tx cipher: %v", err)
	}
	txAEAD, err := cipher.NewGCM(txBlock)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "gcm tx: %v", err)
	}
	rxBlock, err := aes.NewCipher(rxKey)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "aes rx cipher: %v", err)
	}
	rxAEAD, err := cipher.NewGCM(rxBlock)
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "gcm rx: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	fc.SetReadLimit(maxWireMessageSize)
	return &EncryptedConn{
		fc:            fc,
		leaseID:       leaseID,
		fence:         fence,
		streamID:      streamID,
		checkFence:    checkFence,
		checkDeadline: checkDeadline,
		ctx:           ctx,
		cancel:        cancel,
		txAEAD:        txAEAD,
		rxAEAD:        rxAEAD,
	}, nil
}

// Header layout:
//
//	[0]        version (1)
//	[1]        frameType (1=data, 2=eof, 3=close)
//	[2..6]     streamID (uint32 BE)
//	[6..14]    counter (uint64 BE)
//	[14..22]   fence (uint64 BE)
//	[22..24]   leaseIDLen (uint16 BE)
//	[24..24+L] leaseID bytes
const fixedHeaderSize = 24

func buildFrameHeader(dst []byte, ftype byte, streamID uint32, counter, fence uint64, leaseID string) []byte {
	hdrLen := fixedHeaderSize + len(leaseID)
	if cap(dst) < hdrLen {
		dst = make([]byte, hdrLen)
	} else {
		dst = dst[:hdrLen]
	}
	dst[0] = frameVersion
	dst[1] = ftype
	binary.BigEndian.PutUint32(dst[2:6], streamID)
	binary.BigEndian.PutUint64(dst[6:14], counter)
	binary.BigEndian.PutUint64(dst[14:22], fence)
	binary.BigEndian.PutUint16(dst[22:24], uint16(len(leaseID)))
	copy(dst[24:], leaseID)
	return dst
}

func makeNonce(streamID uint32, counter uint64) [12]byte {
	var nonce [12]byte
	binary.BigEndian.PutUint32(nonce[0:4], streamID)
	binary.BigEndian.PutUint64(nonce[4:12], counter)
	return nonce
}

func (c *EncryptedConn) writeFrameLocked(ftype byte, payload []byte) error {
	if c.closed.Load() {
		return errors.New("tunnel connection closed")
	}
	if c.checkDeadline != nil {
		if err := c.checkDeadline(); err != nil {
			_ = c.Close()
			return err
		}
	}
	if c.checkFence != nil {
		if err := c.checkFence(c.leaseID, c.fence); err != nil {
			_ = c.Close()
			return err
		}
	}
	if c.txCounter == math.MaxUint64 {
		_ = c.Close()
		return envelope.New(envelope.CodeTicketInvalid, "tunnel frame counter exhausted")
	}
	c.txCounter++
	counter := c.txCounter
	hdrLen := fixedHeaderSize + len(c.leaseID)
	need := hdrLen + len(payload) + c.txAEAD.Overhead()
	if cap(c.txScratch) < need {
		c.txScratch = make([]byte, hdrLen, need)
	}
	hdr := buildFrameHeader(c.txScratch, ftype, c.streamID, counter, c.fence, c.leaseID)
	nonce := makeNonce(c.streamID, counter)
	frame := c.txAEAD.Seal(hdr, nonce[:], payload, hdr)
	c.txScratch = frame
	c.lastTXSeq.Store(counter)
	if c.hostPayload && ftype == frameTypeData && len(payload) > 0 {
		if obs := hostPayloadObserver.Load(); obs != nil {
			(*obs)(len(payload))
		}
	}
	c.hookMu.RLock()
	onTX := c.onTX
	c.hookMu.RUnlock()
	if onTX != nil {
		onTX(counter)
	}
	if err := c.fc.WriteMessage(c.ctx, frame); err != nil {
		return err
	}
	c.txFrames.Add(1)
	c.txWireBytes.Add(uint64(len(frame)))
	if len(payload) > 0 {
		c.txBytes.Add(uint64(len(payload)))
	}
	return nil
}

// WriteRecord encrypts payload into a single bounded authenticated record and
// writes it 1:1 to the underlying carrier (used by the typed ctl lane).
func (c *EncryptedConn) WriteRecord(payload []byte) error {
	if len(payload) > maxFramePayload {
		return envelope.New(envelope.CodeInvalidInput, "tunnel record length %d exceeds max %d", len(payload), maxFramePayload)
	}
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if c.txEOF {
		return errors.New("write after CloseWrite on tunnel stream")
	}
	return c.writeFrameLocked(frameTypeData, payload)
}

// Write encrypts p in bounded frames and writes them over the WebSocket.
func (c *EncryptedConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if c.txEOF {
		return 0, errors.New("write after CloseWrite on tunnel stream")
	}
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > maxFramePayload {
			n = maxFramePayload
		}
		if err := c.writeFrameLocked(frameTypeData, p[:n]); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

// CloseWrite sends an authenticated half-close EOF frame while keeping reads open.
func (c *EncryptedConn) CloseWrite() error {
	c.txMu.Lock()
	defer c.txMu.Unlock()
	if c.txEOF || c.closed.Load() {
		return nil
	}
	c.txEOF = true
	err := c.writeFrameLocked(frameTypeEOF, nil)
	if cw, ok := c.fc.(interface{ CloseWrite() error }); ok {
		if cwErr := cw.CloseWrite(); err == nil && cwErr != nil {
			err = cwErr
		}
	}
	return err
}

// readFrameLocked reads, validates, checks live deadline+fence BEFORE AEAD.Open,
// enforces strict consecutive counters, and decrypts the next wire record.
func (c *EncryptedConn) readFrameLocked() (ftype byte, plain []byte, err error) {
	raw, err := c.fc.ReadMessage(c.ctx)
	if err != nil {
		if c.closed.Load() {
			return 0, nil, io.EOF
		}
		return 0, nil, err
	}
	if len(raw) < fixedHeaderSize {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeTicketInvalid, "truncated tunnel frame header")
	}
	ver := raw[0]
	ftype = raw[1]
	sid := binary.BigEndian.Uint32(raw[2:6])
	counter := binary.BigEndian.Uint64(raw[6:14])
	fence := binary.BigEndian.Uint64(raw[14:22])
	lidLen := int(binary.BigEndian.Uint16(raw[22:24]))
	hdrLen := fixedHeaderSize + lidLen
	if ver != frameVersion || len(raw) < hdrLen+c.rxAEAD.Overhead() {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeTicketInvalid, "malformed tunnel frame")
	}
	lid := string(raw[24:hdrLen])
	if lid != c.leaseID || fence != c.fence || sid != c.streamID {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeFenceMismatch, "tunnel frame lease/fence/stream mismatch")
	}
	// Authoritative live deadline and fence check BEFORE decrypting or
	// delivering a single byte (spec §4, X1, v0.3.0 spec §8, v0.4.0 spec §5.1).
	if c.checkDeadline != nil {
		if err := c.checkDeadline(); err != nil {
			_ = c.Close()
			return 0, nil, err
		}
	}
	if c.checkFence != nil {
		if err := c.checkFence(lid, fence); err != nil {
			_ = c.Close()
			return 0, nil, err
		}
	}
	// Strict consecutive counter check rejects BOTH replays AND dropped
	// intermediate frames (including before EOF) over ordered transport so a
	// broker can never silently omit bytes (spec §2, S1-02).
	if c.rxLastCounter == math.MaxUint64 || counter != c.rxLastCounter+1 {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeTicketInvalid, "missing, replayed, or out-of-order tunnel frame counter %d (want %d)", counter, c.rxLastCounter+1)
	}
	nonce := makeNonce(sid, counter)
	plain, err = c.rxAEAD.Open(c.rxScratch[:0], nonce[:], raw[hdrLen:], raw[:hdrLen])
	if err != nil {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeTicketInvalid, "tunnel frame AEAD authentication failed")
	}
	if len(plain) > maxFramePayload {
		_ = c.Close()
		return 0, nil, envelope.New(envelope.CodeTicketInvalid, "tunnel frame payload %d exceeds max %d", len(plain), maxFramePayload)
	}
	c.rxScratch = plain
	c.rxLastCounter = counter
	c.lastRXSeq.Store(counter)
	c.rxFrames.Add(1)
	c.rxWireBytes.Add(uint64(len(raw)))
	if len(plain) > 0 {
		c.rxBytes.Add(uint64(len(plain)))
	}
	c.hookMu.RLock()
	onAuthRX := c.onAuthRX
	c.hookMu.RUnlock()
	if onAuthRX != nil {
		onAuthRX(counter, len(plain))
	}
	return ftype, plain, nil
}

// ReadRecord reads and authenticates one discrete record from the lane (used by
// the typed ctl lane). Checks live deadline and fence before AEAD.Open and
// before delivering plaintext.
func (c *EncryptedConn) ReadRecord(maxBytes int) ([]byte, error) {
	c.rxMu.Lock()
	defer c.rxMu.Unlock()
	for {
		if c.closed.Load() {
			return nil, io.EOF
		}
		if c.checkDeadline != nil {
			if err := c.checkDeadline(); err != nil {
				_ = c.Close()
				return nil, err
			}
		}
		if c.checkFence != nil {
			if err := c.checkFence(c.leaseID, c.fence); err != nil {
				_ = c.Close()
				return nil, err
			}
		}
		if c.rxEOF {
			return nil, io.EOF
		}
		ftype, plain, err := c.readFrameLocked()
		if err != nil {
			return nil, err
		}
		switch ftype {
		case frameTypeData:
			if maxBytes > 0 && len(plain) > maxBytes {
				_ = c.Close()
				return nil, envelope.New(envelope.CodeTicketInvalid, "tunnel record payload %d exceeds max %d", len(plain), maxBytes)
			}
			// Post-decrypt live check before returning plaintext to caller (spec §5.1).
			if c.checkDeadline != nil {
				if err := c.checkDeadline(); err != nil {
					_ = c.Close()
					return nil, err
				}
			}
			if c.checkFence != nil {
				if err := c.checkFence(c.leaseID, c.fence); err != nil {
					_ = c.Close()
					return nil, err
				}
			}
			out := make([]byte, len(plain))
			copy(out, plain)
			return out, nil
		case frameTypeEOF:
			c.rxEOF = true
			return nil, io.EOF
		case frameTypeClose:
			_ = c.Close()
			return nil, io.EOF
		default:
			_ = c.Close()
			return nil, envelope.New(envelope.CodeTicketInvalid, "unknown tunnel frame type %d", ftype)
		}
	}
}

// Read decrypts the next authenticated frame, enforcing live fence validity
// and strict monotonic counter replay rejection before delivering any byte.
func (c *EncryptedConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.rxMu.Lock()
	defer c.rxMu.Unlock()

	for {
		if c.closed.Load() {
			return 0, io.EOF
		}
		// Recheck live deadline and fence even before draining already-decrypted
		// rxBuf bytes so EncryptedConn itself never delivers post-expiry or
		// post-revocation plaintext (S1-09, v0.3.0 spec §8, v0.4.0 spec §5.1).
		if c.checkDeadline != nil {
			if err := c.checkDeadline(); err != nil {
				_ = c.Close()
				return 0, err
			}
		}
		if c.checkFence != nil {
			if err := c.checkFence(c.leaseID, c.fence); err != nil {
				_ = c.Close()
				return 0, err
			}
		}
		if len(c.rxBuf) > 0 {
			n := copy(p, c.rxBuf)
			c.rxBuf = c.rxBuf[n:]
			return n, nil
		}
		if c.rxEOF {
			return 0, io.EOF
		}
		ftype, plain, err := c.readFrameLocked()
		if err != nil {
			return 0, err
		}

		switch ftype {
		case frameTypeData:
			if len(plain) == 0 {
				continue
			}
			// Post-decrypt delivery check before handing plaintext to bridge/smux (spec §5.1).
			if c.checkDeadline != nil {
				if err := c.checkDeadline(); err != nil {
					_ = c.Close()
					return 0, err
				}
			}
			if c.checkFence != nil {
				if err := c.checkFence(c.leaseID, c.fence); err != nil {
					_ = c.Close()
					return 0, err
				}
			}
			n := copy(p, plain)
			if n < len(plain) {
				c.rxBuf = append(c.rxBuf[:0], plain[n:]...)
			}
			return n, nil
		case frameTypeEOF:
			c.rxEOF = true
			return 0, io.EOF
		case frameTypeClose:
			_ = c.Close()
			return 0, io.EOF
		default:
			_ = c.Close()
			return 0, envelope.New(envelope.CodeTicketInvalid, "unknown tunnel frame type %d", ftype)
		}
	}
}

// SetDeadline satisfies Stream; calling with a past deadline cancels and closes
// the connection cleanly so stalled I/O unblocks immediately on teardown.
func (c *EncryptedConn) SetDeadline(t time.Time) error {
	if !t.IsZero() && !time.Now().Before(t) {
		return c.Close()
	}
	return nil
}

// Close immediately terminates the underlying transport so any blocked Read or
// Write unblocks promptly even during a network partition.
func (c *EncryptedConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.substreamMu.Lock()
	clear(c.substreamMaster)
	c.substreamMaster = nil
	c.substreamMu.Unlock()
	c.cancel()
	return c.fc.CloseNow()
}

// WireFrameHeader parses the unauthenticated routing/fencing header from a raw
// binary WebSocket message (useful for broker inspection tests and replay tests).
type WireFrameHeader struct {
	Version   byte
	FrameType byte
	StreamID  uint32
	Counter   uint64
	Fence     uint64
	LeaseID   string
}

// ParseWireFrameHeader inspects the cleartext header prefix of an encrypted frame.
func ParseWireFrameHeader(raw []byte) (WireFrameHeader, error) {
	if len(raw) < fixedHeaderSize {
		return WireFrameHeader{}, errors.New("frame shorter than fixed header")
	}
	lidLen := int(binary.BigEndian.Uint16(raw[22:24]))
	if len(raw) < fixedHeaderSize+lidLen {
		return WireFrameHeader{}, errors.New("frame shorter than lease_id header")
	}
	return WireFrameHeader{
		Version:   raw[0],
		FrameType: raw[1],
		StreamID:  binary.BigEndian.Uint32(raw[2:6]),
		Counter:   binary.BigEndian.Uint64(raw[6:14]),
		Fence:     binary.BigEndian.Uint64(raw[14:22]),
		LeaseID:   string(raw[24 : 24+lidLen]),
	}, nil
}

var hostPayloadObserver atomic.Pointer[func(n int)]

// ObserveHostPayloadWrites installs fn, called with the plaintext length of
// every payload record the Host side of a data or screen lane is about to
// send (after the record's gate checks passed), and returns a func that
// removes it. It is a test seam for the Owner Stop barrier witness; nothing
// in the shipped binary installs an observer.
func ObserveHostPayloadWrites(fn func(n int)) (restore func()) {
	hostPayloadObserver.Store(&fn)
	return func() { hostPayloadObserver.CompareAndSwap(&fn, nil) }
}
