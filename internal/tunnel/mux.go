package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/loaful/device-slot/internal/envelope"
)

// MuxMode selects the data-plane stream multiplexer inside the E2EE tunnel.
type MuxMode string

const (
	// MuxYamux multiplexes all streams inside one E2EE WebSocket connection
	// using hashicorp/yamux with per-stream flow control (spec §2, A11).
	MuxYamux MuxMode = "yamux"
	// MuxConnPerStream opens one dedicated E2EE WebSocket connection per
	// logical ADB stream through the broker (benchmark competitor, spec §2, §7).
	MuxConnPerStream MuxMode = "conn-per-stream"
)

// DefaultMuxMode and DefaultYamuxWindow are tuned by the Goal 04 Tier A
// transport benchmark (docs/bench/transport.md): yamux with an 8 MiB stream
// window delivers ~93 MB/s on 40 ms RTT (~1.6s per 150 MB APK) while preserving
// 1-RTT (~43 ms) concurrent small-command latency and a single broker WebSocket.
const (
	DefaultMuxMode     MuxMode = MuxYamux
	DefaultYamuxWindow uint32  = 8 * 1024 * 1024 // 8 MiB stream window tuned for 40ms RTT BDP
)

// Stream is one bidirectional logical byte stream with clean half-close.
type Stream interface {
	io.ReadWriteCloser
	CloseWrite() error
	SetDeadline(time.Time) error
}

// StreamTransport carries multiplexed bidirectional streams over an E2EE tunnel.
type StreamTransport interface {
	OpenStream(ctx context.Context) (Stream, error)
	AcceptStream(ctx context.Context) (Stream, error)
	Close() error
	Done() <-chan struct{}
}

// TicketUpdater is optionally implemented by transports (such as conn-per-stream)
// that attach a renewed, host-signed Ticket with an extended deadline onto an
// active generation without replacing the session (S2-07).
type TicketUpdater interface {
	UpdateTicket(ticket *Ticket) error
}

// DataChannelDialer dials one outbound WebSocket data channel to the broker
// for (leaseID, channel, role). Compression is always disabled (spec §7, H12).
type DataChannelDialer func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error)

// NewBrokerDataDialer constructs an outbound-only WebSocket dialer targeting
// `<brokerBaseURL>/v1/data?lease_id=...&channel=...&role=...`.
// httpClient may be nil (uses a clean default http.Client with no compression).
func NewBrokerDataDialer(brokerBaseURL string, httpClient *http.Client) (DataChannelDialer, error) {
	u, err := NormalizeWSBaseURL(brokerBaseURL)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(u.String(), "/")
	return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		q := url.Values{}
		q.Set("lease_id", leaseID)
		q.Set("channel", channel)
		q.Set("role", role)
		endpoint := base + "/v1/data?" + q.Encode()
		opts := &websocket.DialOptions{
			HTTPClient:      httpClient,
			CompressionMode: websocket.CompressionDisabled,
		}
		ws, _, err := websocket.Dial(ctx, endpoint, opts)
		if err != nil {
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: %v", channel, err)
		}
		ws.SetReadLimit(maxWireMessageSize)
		return ws, nil
	}, nil
}

// NormalizeWSBaseURL validates and normalizes an http(s)/ws(s) broker base URL
// into its WebSocket scheme (ws:// for http/ws, wss:// for https/wss).
func NormalizeWSBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid broker url %q", raw)
	}
	switch u.Scheme {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return nil, envelope.New(envelope.CodeInvalidInput, "broker url %q must use wss, ws, https, or http scheme", raw)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

// MuxConfig configures either yamux or conn-per-stream transport.
type MuxConfig struct {
	Mode            MuxMode
	YamuxWindowSize uint32
	DialData        DataChannelDialer
	Now             func() time.Time
	// PingInterval enables periodic WebSocket protocol Ping frames on the
	// underlying data WebSocket (v0.3.0 spec §8). When a Pong does not arrive
	// within PingGrace, the transport closes immediately. Zero disables pings.
	PingInterval time.Duration
	PingGrace    time.Duration
	// CheckDeadline optionally attaches a wall+monotonic deadline guard before
	// every tunnel frame (combined with any auth.CheckDeadline).
	CheckDeadline DeadlineCheck
}

func (c MuxConfig) mode() MuxMode {
	if c.Mode == "" {
		return DefaultMuxMode
	}
	return c.Mode
}

func (c MuxConfig) yamuxWindow() uint32 {
	if c.YamuxWindowSize == 0 {
		return DefaultYamuxWindow
	}
	return c.YamuxWindowSize
}

func (c MuxConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func combineDeadlineCheck(a, b DeadlineCheck) DeadlineCheck {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	default:
		return func() error {
			if err := a(); err != nil {
				return err
			}
			return b()
		}
	}
}

// DialCallerTransport connects the caller side of a lease's E2EE tunnel.
func DialCallerTransport(ctx context.Context, ticket *Ticket, auth CallerAuth, cfg MuxConfig) (StreamTransport, error) {
	if cfg.DialData == nil {
		return nil, envelope.New(envelope.CodeInternal, "tunnel requires a DataChannelDialer")
	}
	auth.CheckDeadline = combineDeadlineCheck(auth.CheckDeadline, cfg.CheckDeadline)
	switch cfg.mode() {
	case MuxYamux:
		ws, err := cfg.DialData(ctx, ticket.LeaseID, "mux-0", "caller")
		if err != nil {
			return nil, err
		}
		enc, err := HandshakeCaller(ctx, ws, ticket, auth, "mux-0", 0, cfg.now())
		if err != nil {
			_ = ws.CloseNow()
			return nil, err
		}
		yt, err := newYamuxTransport(enc, true, cfg.yamuxWindow())
		if err != nil {
			return nil, err
		}
		yt.startWSPing(ws, cfg.PingInterval, cfg.PingGrace)
		return yt, nil
	case MuxConnPerStream:
		return newConnPerStreamCaller(ctx, ticket, auth, cfg)
	default:
		return nil, envelope.New(envelope.CodeInvalidInput, "unknown tunnel mux mode %q", cfg.Mode)
	}
}

// DialHostTransport connects the host side of a lease's E2EE tunnel (outbound
// dial to the broker; zero host listeners).
func DialHostTransport(ctx context.Context, auth HostAuth, cfg MuxConfig) (StreamTransport, error) {
	if cfg.DialData == nil {
		return nil, envelope.New(envelope.CodeInternal, "tunnel requires a DataChannelDialer")
	}
	auth.CheckDeadline = combineDeadlineCheck(auth.CheckDeadline, cfg.CheckDeadline)
	switch cfg.mode() {
	case MuxYamux:
		ws, err := cfg.DialData(ctx, auth.Ticket.LeaseID, "mux-0", "host")
		if err != nil {
			return nil, err
		}
		enc, err := HandshakeHost(ctx, ws, auth, "mux-0", 0)
		if err != nil {
			_ = ws.CloseNow()
			return nil, err
		}
		yt, err := newYamuxTransport(enc, false, cfg.yamuxWindow())
		if err != nil {
			return nil, err
		}
		yt.startWSPing(ws, cfg.PingInterval, cfg.PingGrace)
		return yt, nil
	case MuxConnPerStream:
		return newConnPerStreamHost(ctx, auth, cfg)
	default:
		return nil, envelope.New(envelope.CodeInvalidInput, "unknown tunnel mux mode %q", cfg.Mode)
	}
}

// --- Yamux transport ---

const yamuxEOFDrainGrace = 50 * time.Millisecond

type eofDrainReleaser interface {
	releaseEOFDrain()
}

// isYamuxIncomingAcceptACK reports whether p is strictly a 12-byte yamux v0
// typeWindowUpdate header with flagACK (0x0002) set for a server-initiated
// stream (even non-zero stream ID on a yamux client). This header is emitted
// exclusively by AcceptStreamWithContext -> stream.sendWindowUpdate() when
// accepting a host-opened stream (such as owner_revoked).
func isYamuxIncomingAcceptACK(p []byte) bool {
	if len(p) != 12 || p[0] != 0 || p[1] != 1 {
		return false
	}
	flags := binary.BigEndian.Uint16(p[2:4])
	if flags&0x0002 == 0 { // yamux flagACK
		return false
	}
	streamID := binary.BigEndian.Uint32(p[4:8])
	return streamID != 0 && streamID%2 == 0
}

// yamuxEOFDrainConn wraps EncryptedConn on the caller (client) side of yamux
// so that when the host writes an authenticated terminal stream (owner_revoked)
// and immediately closes the transport without waiting for a peer ACK, neither
// trailing remote EOF nor a failing in-flight 12-byte incoming-stream ACK write
// causes yamux AcceptStreamWithContext to drop the already-buffered terminal
// stream (S3-1). Ordinary stream writes and non-ACK failures still surface
// immediately.
type yamuxEOFDrainConn struct {
	enc *EncryptedConn

	sessPtr     atomic.Pointer[yamux.Session]
	drainingEOF atomic.Bool
	localClosed atomic.Bool
	releaseCh   chan struct{}
	releaseOnce sync.Once

	writeFailOnce sync.Once
	writeFailed   atomic.Bool
	writeFailMu   sync.Mutex
	writeFailErr  error
}

func newYamuxEOFDrainConn(enc *EncryptedConn) *yamuxEOFDrainConn {
	return &yamuxEOFDrainConn{
		enc:       enc,
		releaseCh: make(chan struct{}),
	}
}

func (d *yamuxEOFDrainConn) setSession(sess *yamux.Session) {
	d.sessPtr.Store(sess)
}

func (d *yamuxEOFDrainConn) release() {
	d.releaseOnce.Do(func() { close(d.releaseCh) })
}

func (d *yamuxEOFDrainConn) markLocalClose() {
	d.localClosed.Store(true)
	d.release()
}

func (d *yamuxEOFDrainConn) onAcceptACKWriteFailure(err error) {
	d.writeFailOnce.Do(func() {
		d.writeFailMu.Lock()
		d.writeFailErr = err
		d.writeFailMu.Unlock()
		d.writeFailed.Store(true)
		// Guarantee the failed-write transport still tears down promptly even
		// when the send loop observed close before the receive loop saw EOF:
		// close enc as soon as RemoteSession releases drain (after recording
		// any terminal notice) or after yamuxEOFDrainGrace.
		go func() {
			timer := time.NewTimer(yamuxEOFDrainGrace)
			defer timer.Stop()
			select {
			case <-d.releaseCh:
			case <-timer.C:
			}
			_ = d.enc.Close()
		}()
	})
}

func (d *yamuxEOFDrainConn) Read(p []byte) (int, error) {
	n, err := d.enc.Read(p)
	if n > 0 || err == nil {
		return n, err
	}
	if !d.localClosed.Load() {
		if sess := d.sessPtr.Load(); sess != nil && sess.NumStreams() > 0 {
			d.drainingEOF.Store(true)
			timer := time.NewTimer(yamuxEOFDrainGrace)
			select {
			case <-d.releaseCh:
			case <-timer.C:
			}
			timer.Stop()
			d.drainingEOF.Store(false)
		}
	}
	return 0, err
}

func (d *yamuxEOFDrainConn) Write(p []byte) (int, error) {
	// Strictly for an incoming server-initiated stream's initial 12-byte yamux
	// v0 typeWindowUpdate+flagACK header on the caller side: never let a
	// concurrent remote close (whether observed on recv or on the in-flight
	// write first) make AcceptStreamWithContext discard an already-buffered
	// authenticated owner_revoked stream.
	if isYamuxIncomingAcceptACK(p) && !d.localClosed.Load() {
		if d.drainingEOF.Load() || d.writeFailed.Load() {
			return len(p), nil
		}
		n, err := d.enc.Write(p)
		if err != nil && !d.localClosed.Load() {
			d.onAcceptACKWriteFailure(err)
			return len(p), nil
		}
		return n, err
	}
	if d.writeFailed.Load() {
		d.writeFailMu.Lock()
		err := d.writeFailErr
		d.writeFailMu.Unlock()
		if err != nil {
			return 0, err
		}
		return 0, io.ErrClosedPipe
	}
	return d.enc.Write(p)
}

func (d *yamuxEOFDrainConn) Close() error {
	d.markLocalClose()
	return d.enc.Close()
}

type yamuxTransport struct {
	enc      *EncryptedConn
	eofDrain *yamuxEOFDrainConn
	sess     *yamux.Session
	done     chan struct{}
	once     sync.Once

	pingMu     sync.Mutex
	closed     bool
	pingCancel context.CancelFunc
	pingDone   chan struct{}
	closeErr   error
}

func newYamuxTransport(enc *EncryptedConn, isClient bool, windowSize uint32) (*yamuxTransport, error) {
	return newYamuxTransportWithKeepAlive(enc, isClient, windowSize, 0)
}

func newYamuxTransportWithKeepAlive(enc *EncryptedConn, isClient bool, windowSize uint32, keepAlive time.Duration) (*yamuxTransport, error) {
	ycfg := yamux.DefaultConfig()
	ycfg.MaxStreamWindowSize = windowSize
	ycfg.LogOutput = io.Discard
	ycfg.StreamOpenTimeout = 15 * time.Second
	ycfg.StreamCloseTimeout = 5 * time.Second
	if keepAlive > 0 {
		ycfg.EnableKeepAlive = true
		ycfg.KeepAliveInterval = keepAlive
		ycfg.ConnectionWriteTimeout = max(2*keepAlive, 1*time.Second)
	} else {
		ycfg.EnableKeepAlive = false
		ycfg.ConnectionWriteTimeout = 30 * time.Second
	}

	var (
		sess     *yamux.Session
		eofDrain *yamuxEOFDrainConn
		err      error
	)
	if isClient {
		eofDrain = newYamuxEOFDrainConn(enc)
		sess, err = yamux.Client(eofDrain, ycfg)
		if err == nil {
			eofDrain.setSession(sess)
		}
	} else {
		sess, err = yamux.Server(enc, ycfg)
	}
	if err != nil {
		_ = enc.Close()
		return nil, envelope.New(envelope.CodeInternal, "start yamux session: %v", err)
	}
	yt := &yamuxTransport{
		enc:      enc,
		eofDrain: eofDrain,
		sess:     sess,
		done:     make(chan struct{}),
	}
	go func() {
		<-sess.CloseChan()
		yt.beginClose()
	}()
	return yt, nil
}

// startWSPing runs periodic liveness checks on the underlying lend transport so
// both failure domains end within bounded grace (v0.3.0 spec §8):
//  1. WebSocket protocol Ping (when ws != nil) detects a stalled/half-open
//     endpoint-to-broker hop.
//  2. End-to-end encrypted yamux Ping over EncryptedConn detects a partitioned
//     broker or silent remote endpoint even while the broker still answers
//     WebSocket protocol Pings.
func (y *yamuxTransport) startWSPing(ws *websocket.Conn, interval, grace time.Duration) {
	if interval <= 0 {
		return
	}
	if grace <= 0 {
		grace = min(5*time.Second, interval)
		if grace <= 0 {
			grace = time.Second
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	y.pingMu.Lock()
	if y.closed {
		y.pingMu.Unlock()
		cancel()
		return
	}
	y.pingCancel = cancel
	y.pingDone = done
	y.pingMu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ws != nil {
					pctx, pcancel := context.WithTimeout(ctx, grace)
					err := ws.Ping(pctx)
					pcancel()
					if err != nil {
						y.beginClose()
						return
					}
				}
				e2eErr := make(chan error, 1)
				go func() {
					_, perr := y.sess.Ping()
					e2eErr <- perr
				}()
				timer := time.NewTimer(grace)
				select {
				case err := <-e2eErr:
					timer.Stop()
					if err != nil {
						y.beginClose()
						return
					}
				case <-timer.C:
					y.beginClose()
					<-e2eErr
					return
				case <-ctx.Done():
					timer.Stop()
					y.beginClose()
					<-e2eErr
					return
				}
			}
		}
	}()
}

func (y *yamuxTransport) beginClose() {
	y.once.Do(func() {
		y.pingMu.Lock()
		y.closed = true
		cancel := y.pingCancel
		close(y.done)
		y.pingMu.Unlock()
		if cancel != nil {
			cancel()
		}
		_ = y.sess.Close()
		y.closeErr = y.enc.Close()
	})
}

func (y *yamuxTransport) OpenStream(ctx context.Context) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-y.done:
		return nil, io.EOF
	default:
	}
	if ctx.Done() == nil {
		st, err := y.sess.OpenStream()
		if err != nil {
			return nil, err
		}
		return newHalfCloseStream(st), nil
	}
	type openResult struct {
		st  *yamux.Stream
		err error
	}
	resCh := make(chan openResult)
	go func() {
		st, err := y.sess.OpenStream()
		select {
		case resCh <- openResult{st: st, err: err}:
		case <-ctx.Done():
			if st != nil {
				_ = st.Close()
			}
		case <-y.done:
			if st != nil {
				_ = st.Close()
			}
		}
	}()
	select {
	case res := <-resCh:
		if res.err != nil {
			return nil, res.err
		}
		return newHalfCloseStream(res.st), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-y.done:
		return nil, io.EOF
	}
}

func (y *yamuxTransport) AcceptStream(ctx context.Context) (Stream, error) {
	st, err := y.sess.AcceptStreamWithContext(ctx)
	if err != nil {
		return nil, err
	}
	return newHalfCloseStream(st), nil
}

func (y *yamuxTransport) releaseEOFDrain() {
	if y != nil && y.eofDrain != nil {
		y.eofDrain.release()
	}
}

func (y *yamuxTransport) Close() error {
	if y.eofDrain != nil {
		y.eofDrain.markLocalClose()
	}
	y.beginClose()
	y.pingMu.Lock()
	pingDone := y.pingDone
	y.pingMu.Unlock()
	if pingDone != nil {
		<-pingDone
	}
	return y.closeErr
}

func (y *yamuxTransport) Done() <-chan struct{} { return y.done }

func (y *yamuxTransport) UpdateTicket(_ *Ticket) error { return nil }

// halfCloseStream layers clean bidirectional half-close (CloseWrite) on top of
// a yamux.Stream so abb_exec APK uploads and piped shell streams deliver client
// EOF while still receiving the device's response.
const (
	hcTagData         byte   = 1
	hcTagEOF          byte   = 2
	maxHalfCloseChunk uint32 = 64 * 1024
)

type halfCloseStream struct {
	inner *yamux.Stream

	txMu     sync.Mutex
	txClosed bool

	rxMu      sync.Mutex
	rxEOF     bool
	remaining uint32
}

func newHalfCloseStream(s *yamux.Stream) *halfCloseStream {
	return &halfCloseStream{inner: s}
}

func (h *halfCloseStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	h.txMu.Lock()
	defer h.txMu.Unlock()
	if h.txClosed {
		return 0, errors.New("write after CloseWrite on stream")
	}
	written := 0
	var hdr [5]byte
	hdr[0] = hcTagData
	for len(p) > 0 {
		n := len(p)
		if uint32(n) > maxHalfCloseChunk {
			n = int(maxHalfCloseChunk)
		}
		binary.BigEndian.PutUint32(hdr[1:5], uint32(n))
		if _, err := h.inner.Write(hdr[:]); err != nil {
			return written, err
		}
		w, err := h.inner.Write(p[:n])
		written += w
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

func (h *halfCloseStream) CloseWrite() error {
	h.txMu.Lock()
	defer h.txMu.Unlock()
	if h.txClosed {
		return nil
	}
	h.txClosed = true
	hdr := [5]byte{hcTagEOF, 0, 0, 0, 0}
	_, err := h.inner.Write(hdr[:])
	return err
}

func (h *halfCloseStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	h.rxMu.Lock()
	defer h.rxMu.Unlock()

	for h.remaining == 0 {
		if h.rxEOF {
			return 0, io.EOF
		}
		var hdr [5]byte
		if _, err := io.ReadFull(h.inner, hdr[:]); err != nil {
			return 0, err
		}
		n := binary.BigEndian.Uint32(hdr[1:5])
		switch hdr[0] {
		case hcTagEOF:
			h.rxEOF = true
			h.inner.Shrink()
			return 0, io.EOF
		case hcTagData:
			if n > maxHalfCloseChunk {
				return 0, fmt.Errorf("oversized half-close stream chunk %d", n)
			}
			h.remaining = n
		default:
			return 0, fmt.Errorf("unknown half-close stream tag %d", hdr[0])
		}
	}
	toRead := len(p)
	if uint32(toRead) > h.remaining {
		toRead = int(h.remaining)
	}
	n, err := h.inner.Read(p[:toRead])
	h.remaining -= uint32(n)
	return n, err
}

func (h *halfCloseStream) SetDeadline(t time.Time) error {
	return h.inner.SetDeadline(t)
}

func (h *halfCloseStream) Close() error {
	err := h.inner.Close()
	h.inner.Shrink()
	return err
}

// --- One-connection-per-stream transport ---

type cpsOpenNotice struct {
	Channel  string `json:"channel"`
	StreamID uint32 `json:"stream_id"`
}

type connPerStreamTransport struct {
	isCaller        bool
	leaseID         string
	expectedHostPub ed25519.PublicKey
	nowFn           func() time.Time
	dialData        DataChannelDialer
	dialConn        func(ctx context.Context, channel string, streamID uint32) (*EncryptedConn, error)

	ticketMu sync.RWMutex
	ticket   *Ticket

	ctl        *EncryptedConn
	ctlWriteMu sync.Mutex
	nextSeq    atomic.Uint32

	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	once     sync.Once
	acceptCh chan Stream

	mu      sync.Mutex
	closed  bool
	streams map[*EncryptedConn]struct{}
	wg      sync.WaitGroup
}

func (t *connPerStreamTransport) currentTicket() *Ticket {
	t.ticketMu.RLock()
	tk := t.ticket
	t.ticketMu.RUnlock()
	return tk
}

// UpdateTicket atomically updates the host-signed Ticket used for subsequent
// conn-per-stream handshakes on the SAME (leaseID, fence, keys, grantDigest)
// generation after a valid lease renewal (S2-07).
func (t *connPerStreamTransport) UpdateTicket(next *Ticket) error {
	if next == nil {
		return envelope.New(envelope.CodeTicketInvalid, "nil renewal ticket")
	}
	t.ticketMu.Lock()
	defer t.ticketMu.Unlock()
	cur := t.ticket
	if cur == nil {
		return envelope.New(envelope.CodeTicketInvalid, "transport has no base ticket")
	}
	if next.LeaseID != cur.LeaseID ||
		next.Fence != cur.Fence ||
		next.Slot != cur.Slot ||
		subtle.ConstantTimeCompare(next.HostPubKey, cur.HostPubKey) != 1 ||
		subtle.ConstantTimeCompare(next.HostEphPubKey, cur.HostEphPubKey) != 1 ||
		subtle.ConstantTimeCompare(next.CallerPubKey, cur.CallerPubKey) != 1 ||
		subtle.ConstantTimeCompare(next.GrantDigest, cur.GrantDigest) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "renewal ticket does not match active generation identity")
	}
	if t.isCaller {
		if err := VerifyTicket(next, t.expectedHostPub, t.nowFn()); err != nil {
			return err
		}
	}
	cp := *next
	t.ticket = &cp
	return nil
}

func newConnPerStreamCaller(ctx context.Context, ticket *Ticket, auth CallerAuth, cfg MuxConfig) (*connPerStreamTransport, error) {
	ws, err := cfg.DialData(ctx, ticket.LeaseID, "ctl-0", "caller")
	if err != nil {
		return nil, err
	}
	ctl, err := HandshakeCaller(ctx, ws, ticket, auth, "ctl-0", 0, cfg.now())
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	tCtx, tCancel := context.WithCancel(context.Background())
	baseCopy := *ticket
	t := &connPerStreamTransport{
		isCaller:        true,
		leaseID:         ticket.LeaseID,
		expectedHostPub: append(ed25519.PublicKey(nil), auth.ExpectedHostPub...),
		nowFn:           cfg.now,
		dialData:        cfg.DialData,
		ticket:          &baseCopy,
		ctl:             ctl,
		ctx:             tCtx,
		cancel:          tCancel,
		done:            make(chan struct{}),
		acceptCh:        make(chan Stream, 64),
		streams:         map[*EncryptedConn]struct{}{},
	}
	t.dialConn = func(cctx context.Context, channel string, streamID uint32) (*EncryptedConn, error) {
		curTicket := t.currentTicket()
		cws, derr := cfg.DialData(cctx, curTicket.LeaseID, channel, "caller")
		if derr != nil {
			return nil, derr
		}
		enc, herr := HandshakeCaller(cctx, cws, curTicket, auth, channel, streamID, cfg.now())
		if herr != nil {
			_ = cws.CloseNow()
			return nil, herr
		}
		return enc, nil
	}
	t.wg.Add(1)
	go t.readControlLoop()
	return t, nil
}

func newConnPerStreamHost(ctx context.Context, auth HostAuth, cfg MuxConfig) (*connPerStreamTransport, error) {
	ws, err := cfg.DialData(ctx, auth.Ticket.LeaseID, "ctl-0", "host")
	if err != nil {
		return nil, err
	}
	ctl, err := HandshakeHost(ctx, ws, auth, "ctl-0", 0)
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	tCtx, tCancel := context.WithCancel(context.Background())
	baseCopy := *auth.Ticket
	t := &connPerStreamTransport{
		isCaller: false,
		leaseID:  auth.Ticket.LeaseID,
		nowFn:    cfg.now,
		dialData: cfg.DialData,
		ticket:   &baseCopy,
		ctl:      ctl,
		ctx:      tCtx,
		cancel:   tCancel,
		done:     make(chan struct{}),
		acceptCh: make(chan Stream, 64),
		streams:  map[*EncryptedConn]struct{}{},
	}
	t.dialConn = func(cctx context.Context, channel string, streamID uint32) (*EncryptedConn, error) {
		curTicket := t.currentTicket()
		cws, derr := cfg.DialData(cctx, curTicket.LeaseID, channel, "host")
		if derr != nil {
			return nil, derr
		}
		curAuth := auth
		curAuth.Ticket = curTicket
		enc, herr := HandshakeHost(cctx, cws, curAuth, channel, streamID)
		if herr != nil {
			_ = cws.CloseNow()
			return nil, herr
		}
		return enc, nil
	}
	t.wg.Add(1)
	go t.readControlLoop()
	return t, nil
}

func (t *connPerStreamTransport) track(c *EncryptedConn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.streams[c] = struct{}{}
	return true
}

func (t *connPerStreamTransport) OpenStream(ctx context.Context) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Tie outbound stream opening to the transport's generation lifetime so
	// Close()/Revoke() immediately cancels any blocked data rendezvous (S1-06).
	openCtx, cancel := context.WithCancel(ctx)
	stopWatch := context.AfterFunc(t.ctx, cancel)
	defer func() {
		stopWatch()
		cancel()
	}()

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, errors.New("tunnel transport closed")
	}
	t.wg.Add(1)
	t.mu.Unlock()
	defer t.wg.Done()

	seq := t.nextSeq.Add(1)
	var streamID uint32
	var ch string
	if t.isCaller {
		streamID = seq*2 - 1
		ch = fmt.Sprintf("c-%d", streamID)
	} else {
		streamID = seq * 2
		ch = fmt.Sprintf("h-%d", streamID)
	}

	raw, err := json.Marshal(cpsOpenNotice{Channel: ch, StreamID: streamID})
	if err != nil {
		return nil, err
	}
	t.ctlWriteMu.Lock()
	werr := writeLengthPrefixed(t.ctl, raw)
	t.ctlWriteMu.Unlock()
	if werr != nil {
		return nil, werr
	}

	enc, err := t.dialConn(openCtx, ch, streamID)
	if err != nil {
		return nil, err
	}
	if !t.track(enc) {
		_ = enc.Close()
		return nil, errors.New("tunnel transport closed")
	}
	return &trackedStream{EncryptedConn: enc, parent: t}, nil
}

func (t *connPerStreamTransport) readControlLoop() {
	defer t.wg.Done()
	defer t.beginClose()
	for {
		raw, err := readLengthPrefixed(t.ctl, 4096)
		if err != nil {
			return
		}
		var notice cpsOpenNotice
		if err := json.Unmarshal(raw, &notice); err != nil || notice.Channel == "" || notice.StreamID == 0 {
			return
		}
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return
		}
		t.wg.Add(1)
		t.mu.Unlock()
		go func(ch string, sid uint32) {
			defer t.wg.Done()
			dialCtx, cancel := context.WithTimeout(t.ctx, 15*time.Second)
			defer cancel()
			enc, derr := t.dialConn(dialCtx, ch, sid)
			if derr != nil {
				return
			}
			if !t.track(enc) {
				_ = enc.Close()
				return
			}
			st := &trackedStream{EncryptedConn: enc, parent: t}
			select {
			case t.acceptCh <- st:
			case <-t.done:
				_ = st.Close()
			}
		}(notice.Channel, notice.StreamID)
	}
}

func (t *connPerStreamTransport) AcceptStream(ctx context.Context) (Stream, error) {
	select {
	case st := <-t.acceptCh:
		return st, nil
	case <-t.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *connPerStreamTransport) beginClose() {
	t.once.Do(func() {
		t.mu.Lock()
		t.closed = true
		streams := make([]*EncryptedConn, 0, len(t.streams))
		for s := range t.streams {
			streams = append(streams, s)
		}
		t.streams = map[*EncryptedConn]struct{}{}
		t.mu.Unlock()

		t.cancel()
		close(t.done)
		_ = t.ctl.Close()
		for _, s := range streams {
			_ = s.Close()
		}
	})
}

// Close terminates the control channel, closes all tracked data channels,
// cancels all in-flight handshakes, and joins every transport goroutine so the
// host revocation barrier waits for full completion (S1-06).
func (t *connPerStreamTransport) Close() error {
	t.beginClose()
	t.wg.Wait()
	return nil
}

func (t *connPerStreamTransport) Done() <-chan struct{} { return t.done }

type trackedStream struct {
	*EncryptedConn
	parent *connPerStreamTransport
}

func (s *trackedStream) Close() error {
	s.parent.mu.Lock()
	delete(s.parent.streams, s.EncryptedConn)
	s.parent.mu.Unlock()
	return s.EncryptedConn.Close()
}

func writeLengthPrefixed(w io.Writer, body []byte) error {
	buf := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(body)))
	copy(buf[4:], body)
	_, err := w.Write(buf)
	return err
}

func readLengthPrefixed(r io.Reader, maxLen int) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if int(n) > maxLen {
		return nil, fmt.Errorf("control frame length %d exceeds max %d", n, maxLen)
	}
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
	}
	return buf, nil
}
