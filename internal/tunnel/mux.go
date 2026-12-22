package tunnel

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/xtaci/smux"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

const (
	// Relay and direct smux v2 defaults (spec §5.2, §9 C9).
	// Relay caps concurrent streams at 8 so even 8/8 full-window bulk streams
	// stay well under 20 s grace and the 29.5 s DataAckTimeout at 270 KiB/s
	// (8 * 256 KiB / 270 KiB/s = 7.59 s); Goal 03 direct passes 32 streams and
	// 4 MiB stream buffer.
	// A record is receipted only once it arrived whole, so one record must
	// serialize well inside the watchdog's 4 s busy bound on a slow path:
	// 16 KiB takes 1.6 s at 10 KB/s, where 64 KiB takes 6.5 s and a healthy
	// upload was declared lost.
	DefaultMaxFrameSize               = 16 * 1024
	DefaultRelayStreamBuffer          = 256 * 1024      // 256 KiB per stream on relay
	DefaultDirectStreamBuffer         = 4 * 1024 * 1024 // 4 MiB per stream on direct (Goal 03)
	DefaultMaxConcurrentStreams       = 8
	DefaultDirectMaxConcurrentStreams = 32

	// excessBurstResetWindow resets the consecutive excess-stream burst counter
	// after quiet intervals so sporadic lifetime spikes never kill a healthy
	// session while sustained SYN floods still trip data-lane protection.
	excessBurstResetWindow = 2 * time.Second

	// Relay channel names on /v1/data (v0.9.0 spec §14): c<a> ctl, d<a>
	// data, v<a>-<gen> screen video, for attempt a. Goal 01 runs a single
	// epoch, so a is always RelayAttempt.
	RelayAttempt = 1

	// FrameVersion is the relay E2EE frame and handshake version (2 since
	// v0.9.0: the transcript binds the ticket digest and route).
	FrameVersion = 2
	ChannelCtl   = "c1"
	ChannelData  = "d1"

	// DefaultRelayDialTimeout is the single unified budget covering WS dial,
	// rendezvous, E2EE handshakes, and session activation (spec §4.6).
	DefaultRelayDialTimeout = 20 * time.Second

	// DefaultCtlTerminalGrace bounds how long after lease expiry the independent
	// ctl lane may still deliver and acknowledge an explicit terminal notice
	// once the data barrier is closed (spec §5.3).
	DefaultCtlTerminalGrace = 5 * time.Second

	// dataCloseCtlGrace bounds how long an unexpected data-lane EOF waits for
	// an in-flight explicit terminal notice on ctl before closing Session.Done.
	// Cancelled immediately when ctl closes or delivers a terminal notice.
	dataCloseCtlGrace = 1 * time.Second

	// terminalAckFlushGrace bounds how long handleInboundTerminal lets its tiny
	// terminal_ack write flush onto ctl before firing the local teardown hook.
	terminalAckFlushGrace = 150 * time.Millisecond
)

// Stream is one bidirectional logical byte stream with idempotent half-close.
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

// DataChannelDialer dials one outbound WebSocket data channel to the broker
// for (leaseID, channel, role). Compression is always disabled (spec §7, H12).
type DataChannelDialer func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error)

// sharedBrokerTransport serves relay control, data, screen, and recovery
// WebSocket dials when callers omit a custom transport.
var sharedBrokerTransport = relayproto.NewBrokerTransport(nil)

func brokerHTTPClient(base *http.Client) *http.Client {
	var c http.Client
	if base != nil {
		c = *base
	}
	if c.Transport == nil {
		c.Transport = sharedBrokerTransport
	}
	if c.CheckRedirect == nil {
		c.CheckRedirect = func(*http.Request, []*http.Request) error {
			return envelope.New(envelope.CodeBrokerUnreachable, "broker HTTP/WebSocket redirects are disabled")
		}
	}
	return &c
}

// NewBrokerDataDialer constructs an outbound-only WebSocket dialer targeting
// `<brokerBaseURL>/v1/data?lease_id=...&channel=...&role=...`.
// httpClient may be nil (uses a shared TLS-ticket-caching transport with
// redirects and compression disabled).
func NewBrokerDataDialer(brokerBaseURL string, httpClient *http.Client) (DataChannelDialer, error) {
	u, err := NormalizeWSBaseURL(brokerBaseURL)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(u.String(), "/")
	client := brokerHTTPClient(httpClient)
	return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		q := url.Values{}
		q.Set("lease_id", leaseID)
		q.Set("channel", channel)
		q.Set("role", role)
		endpoint := base + "/v1/data?" + q.Encode()
		opts := &websocket.DialOptions{
			HTTPClient:      client,
			CompressionMode: websocket.CompressionDisabled,
		}
		ws, resp, err := websocket.Dial(ctx, endpoint, opts)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if resp != nil && resp.StatusCode > 0 {
				return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: unexpected broker status %d", channel, resp.StatusCode)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: timed out", channel)
			}
			if errors.Is(err, context.Canceled) {
				return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: cancelled", channel)
			}
			return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: broker unreachable", channel)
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

// SMuxConfig parameterizes the xtaci/smux v2 data-lane multiplexer so both
// relay (256 KiB stream buffer) and direct QUIC (Goal 03: 4 MiB stream buffer)
// share the exact same session stack (spec §5.2).
type SMuxConfig struct {
	MaxFrameSize         int
	MaxStreamBuffer      int
	MaxConcurrentStreams int
	MaxReceiveBuffer     int
}

func (c SMuxConfig) normalized() (SMuxConfig, *smux.Config, error) {
	out := c
	if out.MaxFrameSize <= 0 {
		out.MaxFrameSize = DefaultMaxFrameSize
	}
	if out.MaxFrameSize > 65535 {
		out.MaxFrameSize = 65535
	}
	if out.MaxStreamBuffer <= 0 {
		out.MaxStreamBuffer = DefaultRelayStreamBuffer
	}
	if out.MaxConcurrentStreams <= 0 {
		out.MaxConcurrentStreams = DefaultMaxConcurrentStreams
	}
	// Guarantee MaxReceiveBuffer >= MaxConcurrentStreams * MaxStreamBuffer + 2*MaxFrameSize
	// so honest peers at full window across all admitted streams can never empty
	// smux's shared receive bucket and stall recvLoop (spec §5.2).
	minRecv := out.MaxConcurrentStreams*out.MaxStreamBuffer + 2*out.MaxFrameSize
	if out.MaxReceiveBuffer < minRecv {
		out.MaxReceiveBuffer = minRecv
	}
	sc := &smux.Config{
		Version:           2,
		KeepAliveDisabled: true,
		MaxFrameSize:      out.MaxFrameSize,
		MaxStreamBuffer:   out.MaxStreamBuffer,
		MaxReceiveBuffer:  out.MaxReceiveBuffer,
	}
	if err := smux.VerifyConfig(sc); err != nil {
		return out, nil, envelope.New(envelope.CodeInvalidInput, "invalid smux config: %v", err)
	}
	return out, sc, nil
}

// DataMux is an optional carrier-native stream multiplexer (e.g. per-ADB-stream
// native QUIC streams with per-stream EncryptedConn under spec §9 C1). When
// LanePair.DataMux is nil, Session runs xtaci/smux v2 on LanePair.Data (relay).
type DataMux interface {
	OpenStream(ctx context.Context) (Stream, error)
	AcceptStream(ctx context.Context) (Stream, error)
	Close() error
	Done() <-chan struct{}
	SetActivityHooks(onTX func(seq uint64), onAuthRX func(seq uint64, payloadLen int))
	Stats() (txBytes, rxBytes, txFrames, rxFrames uint64)
}

// LanePair holds the two mutually authenticated, grant-bound EncryptedConns
// produced by any carrier (relay 2-WS on /v1/data, or Goal 03 direct QUIC)
// to construct a unified tunnel.Session.
type LanePair struct {
	// Data carries smux v2 (relay). It may be nil only when DataMux is set;
	// LeaseID and Fence then name the lease generation.
	Data           *EncryptedConn
	Ctl            RecordLane
	DataMux        DataMux // optional per-stream native mux (direct QUIC); nil => smux v2 on Data
	LeaseID        string
	Fence          uint64
	Path           PathKind
	FallbackReason FallbackReason
	SetupDuration  time.Duration
	IsClient       bool
	// OnClose optionally tears down the underlying carrier (e.g. QUIC+ICE
	// resources on the direct path) once data and ctl lanes are closed.
	OnClose func() error
	// LocalAddr is the local IP of a direct carrier's socket (relay lanes
	// carry their own); zero when unknown.
	LocalAddr netip.Addr
}

// SessionConfig configures a unified tunnel.Session on top of a LanePair.
type SessionConfig struct {
	SMux     SMuxConfig
	Watchdog WatchdogConfig
	Now      func() time.Time
	NowMono  func() time.Duration

	// Optional callbacks installed before ctl traffic is processed (can also be
	// registered later via SetHandlers).
	OnTerminal       func(TerminalNotice)
	OnCommit         func(path PathKind, epoch uint64) error
	OnProgress       func(phase ClosePhase, bytes uint64)
	OnDataLaneClosed func()
	// CommitGuard validates Commit(base, epoch) from the first ctl record on
	// (see Session.SetCommitGuard).
	CommitGuard func(path PathKind, base, epoch uint64) error
}

// MuxConfig configures dialing a relay Session over /v1/data (`channel=d1`
// and `channel=c1`).
type MuxConfig struct {
	DialData       DataChannelDialer
	Now            func() time.Time
	NowMono        func() time.Duration
	SMux           SMuxConfig
	Watchdog       WatchdogConfig
	FallbackReason FallbackReason
	// CheckDeadline optionally attaches a wall+monotonic deadline guard before
	// every data-lane frame (combined with any auth.CheckDeadline).
	CheckDeadline DeadlineCheck
	// CtlCheckDeadline optionally attaches a bounded wall+monotonic deadline
	// guard on the ctl lane (combined with any auth.CtlCheckDeadline).
	CtlCheckDeadline DeadlineCheck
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

func defaultGenerationFenceCheck(leaseID string, fence uint64) FenceCheck {
	return func(gotLeaseID string, gotFence uint64) error {
		if gotLeaseID != leaseID || gotFence != fence {
			return envelope.New(
				envelope.CodeFenceMismatch,
				"ctl frame generation (%s,%d) does not match active (%s,%d)",
				gotLeaseID, gotFence, leaseID, fence,
			)
		}
		return nil
	}
}

// DialCallerRelayLanes dials both relay WebSocket lanes (`channel=data` and
// `channel=ctl`) concurrently under the single unified ctx budget and completes
// both mutually authenticated E2EE handshakes.
func DialCallerRelayLanes(ctx context.Context, ticket *Ticket, auth CallerAuth, cfg MuxConfig) (*LanePair, error) {
	if cfg.DialData == nil {
		return nil, envelope.New(envelope.CodeInternal, "tunnel requires a DataChannelDialer")
	}
	if ticket == nil {
		return nil, envelope.New(envelope.CodeTicketInvalid, "nil lease ticket")
	}
	start := time.Now()
	now := cfg.now()

	dataAuth := auth
	dataAuth.CheckDeadline = combineDeadlineCheck(auth.CheckDeadline, cfg.CheckDeadline)

	ctlAuth := auth
	if ctlAuth.CtlCheckDeadline != nil || cfg.CtlCheckDeadline != nil {
		ctlAuth.CheckDeadline = combineDeadlineCheck(auth.CtlCheckDeadline, cfg.CtlCheckDeadline)
	} else {
		ctlAuth.CheckDeadline = dataAuth.CheckDeadline
	}

	dialCtx, cancelDial := context.WithCancel(ctx)
	defer cancelDial()
	// The first lane to fail cancels its sibling; that sibling then fails
	// with a cancellation, so the first failure is the cause to report.
	var cause laneCause
	failLane := func(err error) {
		cause.set(err)
		cancelDial()
	}

	type laneRes struct {
		enc *EncryptedConn
		err error
	}
	dataCh := make(chan laneRes, 1)
	ctlCh := make(chan laneRes, 1)

	go func() {
		ws, local, err := dialLane(dialCtx, cfg.DialData, ticket.LeaseID, ChannelData, "caller")
		if err != nil {
			failLane(err)
			dataCh <- laneRes{err: err}
			return
		}
		enc, err := HandshakeCaller(dialCtx, ws, ticket, dataAuth, ChannelData, 0, now)
		if err != nil {
			_ = ws.CloseNow()
			failLane(err)
			dataCh <- laneRes{err: err}
			return
		}
		enc.localAddr = local
		dataCh <- laneRes{enc: enc}
	}()

	go func() {
		ws, local, err := dialLane(dialCtx, cfg.DialData, ticket.LeaseID, ChannelCtl, "caller")
		if err != nil {
			failLane(err)
			ctlCh <- laneRes{err: err}
			return
		}
		enc, err := HandshakeCaller(dialCtx, ws, ticket, ctlAuth, ChannelCtl, 1, now)
		if err != nil {
			_ = ws.CloseNow()
			failLane(err)
			ctlCh <- laneRes{err: err}
			return
		}
		enc.localAddr = local
		ctlCh <- laneRes{enc: enc}
	}()

	dRes := <-dataCh
	cRes := <-ctlCh
	if dRes.err != nil || cRes.err != nil {
		if dRes.enc != nil {
			_ = dRes.enc.Close()
		}
		if cRes.enc != nil {
			_ = cRes.enc.Close()
		}
		return nil, cause.get()
	}

	return &LanePair{
		Data:           dRes.enc,
		Ctl:            cRes.enc,
		Path:           PathRelay,
		FallbackReason: cfg.FallbackReason,
		SetupDuration:  time.Since(start),
		IsClient:       true,
	}, nil
}

// DialHostRelayLanes dials both relay WebSocket lanes (`channel=data` and
// `channel=ctl`) concurrently under the single unified ctx budget and completes
// both mutually authenticated host handshakes. The ctl lane uses a
// generation-only FenceCheck (independent of bridge.CheckActive, spec §5.3).
func DialHostRelayLanes(ctx context.Context, auth HostAuth, cfg MuxConfig) (*LanePair, error) {
	if cfg.DialData == nil {
		return nil, envelope.New(envelope.CodeInternal, "tunnel requires a DataChannelDialer")
	}
	if auth.Ticket == nil {
		return nil, envelope.New(envelope.CodeInternal, "incomplete host tunnel auth")
	}
	start := time.Now()

	dataAuth := auth
	dataAuth.CheckDeadline = combineDeadlineCheck(auth.CheckDeadline, cfg.CheckDeadline)

	ctlAuth := auth
	if ctlAuth.CtlCheckFence != nil {
		ctlAuth.CheckFence = ctlAuth.CtlCheckFence
	} else {
		ctlAuth.CheckFence = defaultGenerationFenceCheck(auth.Ticket.LeaseID, auth.Ticket.Fence)
	}
	if ctlAuth.CtlCheckDeadline != nil || cfg.CtlCheckDeadline != nil {
		ctlAuth.CheckDeadline = combineDeadlineCheck(auth.CtlCheckDeadline, cfg.CtlCheckDeadline)
	} else {
		ctlAuth.CheckDeadline = dataAuth.CheckDeadline
	}

	dialCtx, cancelDial := context.WithCancel(ctx)
	defer cancelDial()
	// The first lane to fail cancels its sibling; that sibling then fails
	// with a cancellation, so the first failure is the cause to report.
	var cause laneCause
	failLane := func(err error) {
		cause.set(err)
		cancelDial()
	}

	type laneRes struct {
		enc *EncryptedConn
		err error
	}
	dataCh := make(chan laneRes, 1)
	ctlCh := make(chan laneRes, 1)

	go func() {
		ws, local, err := dialLane(dialCtx, cfg.DialData, auth.Ticket.LeaseID, ChannelData, "host")
		if err != nil {
			failLane(err)
			dataCh <- laneRes{err: err}
			return
		}
		enc, err := HandshakeHost(dialCtx, ws, dataAuth, ChannelData, 0)
		if err != nil {
			_ = ws.CloseNow()
			failLane(err)
			dataCh <- laneRes{err: err}
			return
		}
		enc.localAddr = local
		dataCh <- laneRes{enc: enc}
	}()

	go func() {
		ws, local, err := dialLane(dialCtx, cfg.DialData, auth.Ticket.LeaseID, ChannelCtl, "host")
		if err != nil {
			failLane(err)
			ctlCh <- laneRes{err: err}
			return
		}
		enc, err := HandshakeHost(dialCtx, ws, ctlAuth, ChannelCtl, 1)
		if err != nil {
			_ = ws.CloseNow()
			failLane(err)
			ctlCh <- laneRes{err: err}
			return
		}
		enc.localAddr = local
		ctlCh <- laneRes{enc: enc}
	}()

	dRes := <-dataCh
	cRes := <-ctlCh
	if dRes.err != nil || cRes.err != nil {
		if dRes.enc != nil {
			_ = dRes.enc.Close()
		}
		if cRes.enc != nil {
			_ = cRes.enc.Close()
		}
		return nil, cause.get()
	}

	return &LanePair{
		Data:           dRes.enc,
		Ctl:            cRes.enc,
		Path:           PathRelay,
		FallbackReason: cfg.FallbackReason,
		SetupDuration:  time.Since(start),
		IsClient:       false,
	}, nil
}

// DialCallerTransport connects the caller side of a lease's E2EE relay session
// stack (`channel=data` smux v2 + `channel=ctl` typed control lane + watchdog).
func DialCallerTransport(ctx context.Context, ticket *Ticket, auth CallerAuth, cfg MuxConfig) (*Session, error) {
	lanes, err := DialCallerRelayLanes(ctx, ticket, auth, cfg)
	if err != nil {
		return nil, err
	}
	return NewSession(lanes, SessionConfig{
		SMux:     cfg.SMux,
		Watchdog: cfg.Watchdog,
		Now:      cfg.Now,
		NowMono:  cfg.NowMono,
	})
}

// laneCause keeps the first error among concurrently dialed lanes.
type laneCause struct {
	mu  sync.Mutex
	err error
}

func (c *laneCause) set(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
	}
}

func (c *laneCause) get() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// DialHostTransport connects the host side of a lease's E2EE relay session
// stack (`channel=data` smux v2 + `channel=ctl` typed control lane + watchdog).
func DialHostTransport(ctx context.Context, auth HostAuth, cfg MuxConfig) (*Session, error) {
	lanes, err := DialHostRelayLanes(ctx, auth, cfg)
	if err != nil {
		return nil, err
	}
	return NewSession(lanes, SessionConfig{
		SMux:     cfg.SMux,
		Watchdog: cfg.Watchdog,
		Now:      cfg.Now,
		NowMono:  cfg.NowMono,
	})
}

// --- Unified Session (smux v2 data lane + encrypted ctl lane + watchdog) ---

type ctlOutbound struct {
	msg  CtlMessage
	done chan error // optional synchronous write completion signal
}

// Session implements the v0.4.0 unified session stack (spec §§1, 5):
//   - data lane: xtaci/smux v2 on EncryptedConn (<=128 KiB records)
//   - ctl  lane: typed bounded messages on independent EncryptedConn
//   - independent monotonic liveness watchdog
//   - generation-bound terminal RPCs + zero-secret CloseReport
//
// Session implements StreamTransport and is carrier-agnostic (works identically
// on relay 2-WS lanes and Goal 03's direct 2-QUIC-stream lanes).
type Session struct {
	localAddrs     []netip.Addr
	dataEnc        RecordLane
	ctlEnc         RecordLane
	dataMux        DataMux // non-nil for per-stream native QUIC (C1); nil => smuxSess
	windowGuard    *smuxWindowGuard
	smuxSess       *smux.Session
	isClient       bool
	leaseID        string
	fence          uint64
	path           PathKind
	fallbackReason FallbackReason
	setupDuration  time.Duration
	maxConcurrent  int
	onCarrierClose func() error

	nowMono   func() time.Duration
	startedAt time.Duration

	watchdog *livenessWatchdog

	streamsOpened  atomic.Uint64
	activeOpened   atomic.Int64
	activeAccepted atomic.Int64
	livenessHold   atomic.Int32
	// pairedRGen is 1 + the rendezvous generation this recovery carrier was
	// paired on (0: not a recovery carrier).
	pairedRGen        atomic.Uint64
	excessMu          sync.Mutex
	consecutiveExcess int
	lastExcessAt      time.Duration

	acceptCh chan Stream

	prioSendCh chan ctlOutbound
	// screenSendCh queues relay screen input/ack records (expedited, below
	// prioSendCh); screenConns are the per-generation receivers.
	screenSendCh   chan ctlScreenOut
	screenFrames   atomic.Uint64
	screenWriteMu  sync.Mutex // held across one screen record's check and write
	screenMu       sync.Mutex
	screenConns    map[uint32]*ctlScreenConn
	screenClosed   bool
	dataAckWakeCh  chan struct{}
	pendingDataSeq atomic.Uint64
	ctlWriteCancel context.CancelFunc
	ctlWriteCtx    context.Context

	handlerMu           sync.RWMutex
	onTerminalSync      func(TerminalNotice)
	onTerminal          func(TerminalNotice)
	onCommit            func(path PathKind, epoch uint64) error
	commitGuard         func(path PathKind, base, epoch uint64) error
	onProgress          func(phase ClosePhase, bytes uint64)
	onNote              func(Note)
	pendingBootNotes    []Note
	pathStats           func() PathStats
	echoes              echoWaiters
	peerSent, peerLost  atomic.Uint64
	onDataLaneClosed    func()
	onPeerAttribution   func(PathAttribution)
	screenStatsProvider func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)

	termMu       sync.Mutex
	termNotice   *TerminalNotice
	termRecvCh   chan struct{}
	termRecvOnce sync.Once
	termAckCh    chan CtlMessage

	commitMu        sync.Mutex
	commitAckCh     chan CtlMessage
	commitDoneCh    chan struct{}
	confirmCh       chan struct{} // Host: closed on the Caller's commit_confirm
	confirmOnce     sync.Once
	commitDoneOnce  sync.Once
	committed       bool
	commitForbidden bool
	committedPath   PathKind
	committedEpoch  uint64
	committedBase   uint64

	reportMu         sync.Mutex
	cause            CloseCause
	phase            ClosePhase
	endedAt          time.Duration
	finalized        bool
	wsCloseCode      int
	lastAuthAge      time.Duration
	localAttribution *PathAttribution
	peerAttribution  *PathAttribution
	peerAttrCh       chan struct{}
	peerAttrOnce     sync.Once

	localDataClosed atomic.Bool
	dataCloseOnce   sync.Once
	dataDone        chan struct{}
	ctlDone         chan struct{}
	done            chan struct{}
	doneOnce        sync.Once
	closeOnce       sync.Once
	closeCh         chan struct{}
	closeErr        error
	wg              sync.WaitGroup
}

var _ StreamTransport = (*Session)(nil)

// NewSession constructs a unified session stack over a carrier-supplied LanePair.
func NewSession(lanes *LanePair, cfg SessionConfig) (*Session, error) {
	if lanes == nil || lanes.Ctl == nil || (lanes.Data == nil && lanes.DataMux == nil) {
		return nil, envelope.New(envelope.CodeInvalidInput, "session requires a ctl lane and a data lane or data mux")
	}
	var dataLane RecordLane = nopLane{}
	leaseID, fence := lanes.LeaseID, lanes.Fence
	if lanes.Data != nil {
		dataLane = lanes.Data
		leaseID, fence = lanes.Data.LeaseID(), lanes.Data.Fence()
	}
	normSMux, smuxCfg, err := cfg.SMux.normalized()
	if err != nil {
		_ = dataLane.Close()
		_ = lanes.Ctl.Close()
		return nil, err
	}

	var (
		windowGuard *smuxWindowGuard
		smuxSess    *smux.Session
	)
	if lanes.DataMux == nil {
		// Read-only per-stream window-violation guard: rejects a malicious peer
		// that ignores smux v2 MaxStreamBuffer on a single stream before it can
		// exhaust smux's shared receive bucket (spec §11).
		windowGuard = newSMuxWindowGuard(lanes.Data, int64(normSMux.MaxStreamBuffer)+int64(normSMux.MaxFrameSize))

		if lanes.IsClient {
			smuxSess, err = smux.Client(windowGuard, smuxCfg)
		} else {
			smuxSess, err = smux.Server(windowGuard, smuxCfg)
		}
		if err != nil {
			_ = dataLane.Close()
			_ = lanes.Ctl.Close()
			return nil, envelope.New(envelope.CodeInternal, "start smux v2 session: %v", err)
		}
	}

	nowMono := cfg.NowMono
	if nowMono == nil {
		if cfg.Watchdog.NowMono != nil {
			nowMono = cfg.Watchdog.NowMono
		} else {
			start := time.Now()
			nowMono = func() time.Duration { return time.Since(start) }
		}
	}
	wdCfg := cfg.Watchdog
	if wdCfg.NowMono == nil {
		wdCfg.NowMono = nowMono
	}

	ctlWriteCtx, ctlWriteCancel := context.WithCancel(context.Background())
	path := lanes.Path
	if path == "" {
		path = PathRelay
	}
	s := &Session{
		dataEnc:          dataLane,
		ctlEnc:           lanes.Ctl,
		dataMux:          lanes.DataMux,
		windowGuard:      windowGuard,
		smuxSess:         smuxSess,
		isClient:         lanes.IsClient,
		leaseID:          leaseID,
		fence:            fence,
		path:             path,
		fallbackReason:   lanes.FallbackReason,
		setupDuration:    lanes.SetupDuration,
		maxConcurrent:    normSMux.MaxConcurrentStreams,
		onCarrierClose:   lanes.OnClose,
		localAddrs:       lanes.laneAddrs(),
		nowMono:          nowMono,
		startedAt:        nowMono(),
		acceptCh:         make(chan Stream, normSMux.MaxConcurrentStreams),
		prioSendCh:       make(chan ctlOutbound, 64),
		screenSendCh:     make(chan ctlScreenOut, ctlScreenQueue),
		dataAckWakeCh:    make(chan struct{}, 1),
		ctlWriteCtx:      ctlWriteCtx,
		ctlWriteCancel:   ctlWriteCancel,
		onTerminal:       cfg.OnTerminal,
		onCommit:         cfg.OnCommit,
		commitGuard:      cfg.CommitGuard,
		onProgress:       cfg.OnProgress,
		onDataLaneClosed: cfg.OnDataLaneClosed,
		termRecvCh:       make(chan struct{}),
		commitDoneCh:     make(chan struct{}), confirmCh: make(chan struct{}),
		peerAttrCh: make(chan struct{}),
		dataDone:   make(chan struct{}),
		ctlDone:    make(chan struct{}),
		done:       make(chan struct{}),
		closeCh:    make(chan struct{}),
		phase:      PhaseActive,
	}

	s.watchdog = newLivenessWatchdog(
		wdCfg,
		func(nonce string, attempt uint32) {
			s.enqueueCtl(CtlMessage{
				Type:    CtlTypeChallenge,
				Nonce:   nonce,
				Attempt: attempt,
			})
		},
		func(seq uint64) {
			s.scheduleDataRXAck(seq)
		},
		func() {
			s.recordCauseLocked(CauseLivenessLost, PhaseActive)
			s.beginTeardown()
		},
		s.livenessActive,
	)

	// Install record-layer observability hooks for liveness tracking.
	if lanes.DataMux != nil {
		lanes.DataMux.SetActivityHooks(
			func(seq uint64) {
				s.watchdog.OnDataTX(seq)
			},
			func(seq uint64, _ int) {
				s.watchdog.OnDataAuthRX(seq)
			},
		)
	} else {
		lanes.Data.SetHooks(
			func(counter uint64) {
				s.watchdog.OnDataTX(counter)
			},
			func(counter uint64, _ int) {
				s.watchdog.OnDataAuthRX(counter)
			},
		)
	}
	lanes.Ctl.SetHooks(
		nil,
		func(_ uint64, _ int) {
			s.watchdog.OnCtlAuthRX()
		},
	)

	s.wg.Add(4)
	go s.ctlWriteLoop()
	go s.ctlReadLoop()
	go s.acceptRawLoop()
	go s.watchDataLane()

	return s, nil
}

// SetHandlers installs or updates optional ctl-lane callbacks. If an
// authenticated terminal notice already arrived before SetHandlers was called,
// onTerminal is invoked immediately asynchronously.
func (s *Session) SetHandlers(onTerminal func(TerminalNotice), onCommit func(PathKind, uint64) error, onProgress func(ClosePhase, uint64), onDataLaneClosed func()) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	if onTerminal != nil {
		s.onTerminal = onTerminal
	}
	if onCommit != nil {
		s.onCommit = onCommit
	}
	if onProgress != nil {
		s.onProgress = onProgress
	}
	if onDataLaneClosed != nil {
		s.onDataLaneClosed = onDataLaneClosed
	}
	s.handlerMu.Unlock()

	if onTerminal != nil {
		if n, ok := s.TerminalNotice(); ok {
			go onTerminal(n)
		}
	}
}

// SetScreenStats registers the provider of cumulative screen lane counters
// reported in this Session's CloseReport.
func (s *Session) SetScreenStats(fn func() (sessions, txB, rxB, txF, rxF uint64, budgetHit bool)) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.screenStatsProvider = fn
	s.handlerMu.Unlock()
}

// ScreenMux returns the carrier-native screen stream mux, or nil on relay.
// A screen served on it holds the carrier on the active liveness cadence
// (spec §9) until its video stream closes, as a ctl-lane screen does.
func (s *Session) ScreenMux() ScreenStreamMux {
	if s == nil || s.dataMux == nil {
		return nil
	}
	sm, ok := s.dataMux.(ScreenStreamMux)
	if !ok {
		return nil
	}
	return livenessScreenMux{inner: sm, s: s}
}

type livenessScreenMux struct {
	inner ScreenStreamMux
	s     *Session
}

func (m livenessScreenMux) PrepareScreenAccept(gen uint32) (func(ctx context.Context) (ScreenConn, ScreenConn, error), func()) {
	wait, cancel := m.inner.PrepareScreenAccept(gen)
	return func(ctx context.Context) (ScreenConn, ScreenConn, error) {
		video, input, err := wait(ctx)
		if err != nil {
			return video, input, err
		}
		return m.held(video), input, nil
	}, cancel
}

func (m livenessScreenMux) OpenScreenStreams(ctx context.Context, gen uint32) (ScreenConn, ScreenConn, error) {
	video, input, err := m.inner.OpenScreenStreams(ctx, gen)
	if err != nil {
		return video, input, err
	}
	return m.held(video), input, nil
}

func (m livenessScreenMux) held(video ScreenConn) ScreenConn {
	return &heldScreenConn{ScreenConn: video, release: m.s.HoldLive()}
}

// heldScreenConn releases its liveness hold when the screen's video stream
// closes.
type heldScreenConn struct {
	ScreenConn
	release func()
}

func (c *heldScreenConn) Close() error {
	c.release()
	return c.ScreenConn.Close()
}

// SetTerminalSyncHook registers a fast, non-blocking synchronous hook invoked
// right when an authenticated generation-matching terminal notice arrives on
// ctl, strictly BEFORE terminal_ack is written (used by HostSession to run
// EndAdmission synchronously before acknowledging caller_released).
func (s *Session) SetTerminalSyncHook(fn func(TerminalNotice)) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.onTerminalSync = fn
	s.handlerMu.Unlock()
	if fn != nil {
		if n, ok := s.TerminalNotice(); ok {
			fn(n)
		}
	}
}

// Committed reports whether a generation-matching ctl commit has been accepted
// on this Session, along with the committed (path, epoch).
func (s *Session) Committed() (PathKind, uint64, bool) {
	if s == nil {
		return "", 0, false
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	return s.committedPath, s.committedEpoch, s.committed
}

// ForbidCommitIfUncommitted atomically checks whether a generation-matching
// Commit has already been accepted on this Session; if not, it permanently
// forbids future Commit acceptance and returns true. If Commit already won, it
// returns false so the caller MUST stay on this committed Session (single-Commit
// invariant against concurrent path_choose{relay} or signaling close).
func (s *Session) ForbidCommitIfUncommitted() bool {
	if s == nil {
		return true
	}
	s.commitMu.Lock()
	defer s.commitMu.Unlock()
	if s.committed {
		return false
	}
	s.commitForbidden = true
	return true
}

// WaitCommit blocks until a generation-matching ctl Commit is accepted on this
// Session, ctx cancels, or the session closes.
func (s *Session) WaitCommit(ctx context.Context) (PathKind, uint64, error) {
	if s == nil {
		return "", 0, envelope.New(envelope.CodeInvalidInput, "nil session")
	}
	select {
	case <-s.commitDoneCh:
		p, ep, _ := s.Committed()
		return p, ep, nil
	case <-ctx.Done():
		return "", 0, ctx.Err()
	case <-s.ctlDone:
		select {
		case <-s.commitDoneCh:
			p, ep, _ := s.Committed()
			return p, ep, nil
		default:
		}
		return "", 0, io.EOF
	case <-s.closeCh:
		select {
		case <-s.commitDoneCh:
			p, ep, _ := s.Committed()
			return p, ep, nil
		default:
		}
		return "", 0, io.EOF
	}
}

// SetupDuration returns the carrier setup duration measured when constructing
// this Session's LanePair (relay WS dial+handshake or direct carrier setup).
func (s *Session) SetupDuration() time.Duration {
	if s == nil {
		return 0
	}
	return s.setupDuration
}

// SetLocalAttribution records this side's zero-secret PathAttribution snapshot
// for inclusion in CloseReport.
func (s *Session) SetLocalAttribution(attr PathAttribution) {
	if s == nil {
		return
	}
	san := attr.Sanitized()
	s.reportMu.Lock()
	s.localAttribution = &san
	if s.fallbackReason == "" && san.FallbackReason != "" {
		s.fallbackReason = san.FallbackReason
	}
	s.reportMu.Unlock()
}

// LocalAttribution returns a sanitized copy of this side's recorded
// PathAttribution, or nil if none has been set.
func (s *Session) LocalAttribution() *PathAttribution {
	if s == nil {
		return nil
	}
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	return copyPathAttribution(s.localAttribution)
}

// PeerAttribution returns a sanitized copy of the remote peer's post-Commit
// PathAttribution received over the ctl lane, or nil if none was received.
func (s *Session) PeerAttribution() *PathAttribution {
	if s == nil {
		return nil
	}
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	return copyPathAttribution(s.peerAttribution)
}

// WaitPeerAttribution waits until a valid post-Commit peer attribution message
// arrives, ctx cancels, or the session closes. Never called during teardown so
// omitting or lagging attribution never blocks session cleanup.
func (s *Session) WaitPeerAttribution(ctx context.Context) (PathAttribution, bool) {
	if s == nil {
		return PathAttribution{}, false
	}
	select {
	case <-s.peerAttrCh:
		if attr := s.PeerAttribution(); attr != nil {
			return *attr, true
		}
		return PathAttribution{}, false
	case <-ctx.Done():
		return PathAttribution{}, false
	case <-s.ctlDone:
		if attr := s.PeerAttribution(); attr != nil {
			return *attr, true
		}
		return PathAttribution{}, false
	case <-s.closeCh:
		if attr := s.PeerAttribution(); attr != nil {
			return *attr, true
		}
		return PathAttribution{}, false
	}
}

// SetPeerAttributionHandler registers an optional asynchronous callback invoked
// when the peer's post-Commit zero-secret attribution arrives on ctl.
func (s *Session) SetPeerAttributionHandler(fn func(PathAttribution)) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.onPeerAttribution = fn
	s.handlerMu.Unlock()
	if fn != nil {
		if attr := s.PeerAttribution(); attr != nil {
			go fn(*attr)
		}
	}
}

// Path returns the session's committed (or negotiated) path label (`relay`,
// `direct_lan`, `direct_p2p`).
func (s *Session) Path() PathKind {
	if s == nil {
		return ""
	}
	s.commitMu.Lock()
	cp := s.committedPath
	s.commitMu.Unlock()
	if cp.Valid() {
		return cp
	}
	return s.path
}

// FrameCounts returns the cumulative authenticated record counts on both lanes.
func (s *Session) FrameCounts() (dataTX, dataRX, ctlTX, ctlRX uint64) {
	if s == nil {
		return 0, 0, 0, 0
	}
	if s.dataMux != nil {
		_, _, dtx, drx := s.dataMux.Stats()
		return dtx + s.dataEnc.TxFrames(), drx + s.dataEnc.RxFrames(), s.ctlEnc.TxFrames(), s.ctlEnc.RxFrames()
	}
	return s.dataEnc.TxFrames(), s.dataEnc.RxFrames(), s.ctlEnc.TxFrames(), s.ctlEnc.RxFrames()
}

// Done returns a channel closed once the session has ended (and after any
// in-flight ctl terminal notice has been recorded).
func (s *Session) Done() <-chan struct{} { return s.done }

// DataDone returns a channel closed when the smux v2 data lane closes.
func (s *Session) DataDone() <-chan struct{} { return s.dataDone }

// CtlDone returns a channel closed when the independent ctl lane closes.
func (s *Session) CtlDone() <-chan struct{} { return s.ctlDone }

// TerminalNotice returns the first authenticated, generation-bound terminal
// message received on the ctl lane, if any.
func (s *Session) TerminalNotice() (TerminalNotice, bool) {
	if s == nil {
		return TerminalNotice{}, false
	}
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.termNotice == nil {
		return TerminalNotice{}, false
	}
	return *s.termNotice, true
}

// RecordCause sets the authoritative CloseCause for CloseReport, preserving
// precedence: explicit terminal causes (caller_released, owner_revoked,
// expired, interrupted) and liveness_lost always win over EOF/transport_error/
// broker_closed (spec §5.6).
func (s *Session) RecordCause(cause CloseCause, phase ClosePhase) {
	if s == nil {
		return
	}
	s.recordCauseLocked(cause, phase)
}

func (s *Session) recordCauseLocked(cause CloseCause, phase ClosePhase) {
	if !cause.Valid() {
		return
	}
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	if s.cause == "" {
		s.cause = cause
		if phase.Valid() {
			s.phase = phase
		}
		return
	}
	// Explicit terminal cause overrides non-terminal transport/EOF causes.
	if cause.IsExplicitTerminal() && !s.cause.IsExplicitTerminal() {
		s.cause = cause
		if phase.Valid() {
			s.phase = phase
		}
		return
	}
	// liveness_lost overrides generic transport_error/broker_closed.
	if cause == CauseLivenessLost && (s.cause == CauseTransportError || s.cause == CauseBrokerClosed) {
		s.cause = cause
		if phase.Valid() {
			s.phase = phase
		}
	}
}

func (s *Session) recordWSCloseCode(code int) {
	if code <= 0 {
		return
	}
	s.reportMu.Lock()
	if s.wsCloseCode == 0 {
		s.wsCloseCode = code
	}
	s.reportMu.Unlock()
}

func (s *Session) finalizeReportLocked() {
	if s.finalized {
		return
	}
	s.finalized = true
	s.endedAt = s.nowMono()
	s.lastAuthAge = s.watchdog.LastAuthRXAge()
	if s.wsCloseCode == 0 {
		if c := s.ctlEnc.WSCloseCode(); c > 0 {
			s.wsCloseCode = c
		} else if c := s.dataEnc.WSCloseCode(); c > 0 {
			s.wsCloseCode = c
		}
	}
	if s.cause == "" {
		s.cause = ClassifyCloseCause(s.wsCloseCode, CauseTransportError)
	}
}

// CloseReport returns a sanitized, zero-secret CloseReport snapshot (spec §5.6).
func (s *Session) CloseReport() CloseReport {
	if s == nil {
		return CloseReport{Cause: CauseTransportError, Phase: PhaseTeardown}.Sanitized()
	}
	s.reportMu.Lock()
	cause := s.cause
	phase := s.phase
	wsCode := s.wsCloseCode
	finalized := s.finalized
	endedAt := s.endedAt
	lastAge := s.lastAuthAge
	fbReason := s.fallbackReason
	localAttr := copyPathAttribution(s.localAttribution)
	peerAttr := copyPathAttribution(s.peerAttribution)
	s.reportMu.Unlock()

	if wsCode == 0 {
		if c := s.ctlEnc.WSCloseCode(); c > 0 {
			wsCode = c
		} else if c := s.dataEnc.WSCloseCode(); c > 0 {
			wsCode = c
		}
	}
	if cause == "" {
		cause = ClassifyCloseCause(wsCode, CauseTransportError)
	}
	var dur time.Duration
	if finalized {
		dur = endedAt - s.startedAt
	} else {
		dur = s.nowMono() - s.startedAt
		lastAge = s.watchdog.LastAuthRXAge()
	}
	if dur < 0 {
		dur = 0
	}
	txBytes := s.dataEnc.TxBytes() + s.ctlEnc.TxBytes()
	rxBytes := s.dataEnc.RxBytes() + s.ctlEnc.RxBytes()
	if s.dataMux != nil {
		mtx, mrx, _, _ := s.dataMux.Stats()
		txBytes += mtx
		rxBytes += mrx
	}
	var (
		scSessions, scTxB, scRxB, scTxF, scRxF uint64
		scBudgetHit                            bool
	)
	s.handlerMu.RLock()
	ssp := s.screenStatsProvider
	s.handlerMu.RUnlock()
	if ssp != nil {
		scSessions, scTxB, scRxB, scTxF, scRxF, scBudgetHit = ssp()
	}
	var negotiateMS, directAttemptMS int64
	if localAttr != nil {
		negotiateMS = localAttr.NegotiateMS
		directAttemptMS = localAttr.DirectAttemptMS
	}
	return CloseReport{
		Cause:           cause,
		Phase:           phase,
		Path:            s.Path(),
		FallbackReason:  fbReason,
		WSCloseCode:     wsCode,
		TxBytes:         txBytes,
		RxBytes:         rxBytes,
		StreamsOpened:   s.streamsOpened.Load(),
		SetupMS:         DurationMS(s.setupDuration),
		NegotiateMS:     negotiateMS,
		DirectAttemptMS: directAttemptMS,
		DurationMS:      dur.Milliseconds(),
		LastAuthRXAgeMS: lastAge.Milliseconds(),
		Attribution:     localAttr,
		PeerAttribution: peerAttr,
		ScreenSessions:  scSessions,
		ScreenTxBytes:   scTxB,
		ScreenRxBytes:   scRxB,
		ScreenTxFrames:  scTxF,
		ScreenRxFrames:  scRxF,
		ScreenBudgetHit: scBudgetHit,
	}.Sanitized()
}

// CloseDataLane closes ONLY the smux v2 data lane (smux.Session + dataEnc),
// leaving the independent ctl lane open so generation-bound terminal messages
// and acks can still complete after the data revocation barrier (spec §5.3).
func (s *Session) CloseDataLane() error {
	if s == nil {
		return nil
	}
	s.localDataClosed.Store(true)
	return s.closeDataLaneInternal()
}

func (s *Session) closeDataLaneInternal() error {
	var err error
	s.dataCloseOnce.Do(func() {
		s.closeCtlScreens()
		if s.dataMux != nil {
			_ = s.dataMux.Close()
		}
		if s.smuxSess != nil {
			_ = s.smuxSess.Close()
		}
		err = s.dataEnc.Close()
		if c := s.dataEnc.WSCloseCode(); c > 0 {
			s.recordWSCloseCode(c)
		}
		close(s.dataDone)
	})
	return err
}

func (s *Session) closeDone() {
	s.doneOnce.Do(func() {
		s.reportMu.Lock()
		s.finalizeReportLocked()
		s.reportMu.Unlock()
		close(s.done)
	})
}

func (s *Session) beginTeardown() {
	s.closeOnce.Do(func() {
		s.localDataClosed.Store(true)
		close(s.closeCh)
		s.ctlWriteCancel()
		_ = s.closeDataLaneInternal()
		s.closeErr = s.ctlEnc.Close()
		if s.onCarrierClose != nil {
			_ = s.onCarrierClose()
		}
		if c := s.ctlEnc.WSCloseCode(); c > 0 {
			s.recordWSCloseCode(c)
		}
		s.closeDone()
	})
}

// Close stops the watchdog, closes both data and ctl lanes, joins all session
// goroutines, and finalizes CloseReport.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.beginTeardown()
	s.watchdog.Stop()
	s.wg.Wait()
	return s.closeErr
}

// OpenStream opens one smux v2 bidirectional stream on the data lane wrapped
// with an idempotent CloseWrite() guard, bounded by MaxConcurrentStreams on
// the local side so honest callers never trigger peer excess-stream bursts.
func (s *Session) OpenStream(ctx context.Context) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-s.dataDone:
		return nil, io.EOF
	case <-s.done:
		return nil, io.EOF
	default:
	}
	if s.activeOpened.Add(1) > int64(s.maxConcurrent) {
		s.activeOpened.Add(-1)
		return nil, envelope.New(envelope.CodeResourceLocked, "max concurrent streams (%d) reached on data lane", s.maxConcurrent)
	}
	if s.dataMux != nil {
		st, err := s.dataMux.OpenStream(ctx)
		if err != nil {
			s.activeOpened.Add(-1)
			return nil, err
		}
		s.streamsOpened.Add(1)
		return &trackedStream{Stream: st, onClose: func() { s.activeOpened.Add(-1) }}, nil
	}
	wrapOpened := func(st *smux.Stream) Stream {
		sid := st.ID()
		s.windowGuard.RegisterStream(sid)
		s.streamsOpened.Add(1)
		return newSmuxStream(st, func(n int) {
			s.windowGuard.ConsumeStream(sid, n)
		}, func() {
			s.windowGuard.ReleaseStream(sid)
			s.activeOpened.Add(-1)
		})
	}
	if ctx.Done() == nil {
		st, err := s.smuxSess.OpenStream()
		if err != nil {
			s.activeOpened.Add(-1)
			return nil, err
		}
		return wrapOpened(st), nil
	}
	type openRes struct {
		st  *smux.Stream
		err error
	}
	resCh := make(chan openRes, 1)
	go func() {
		st, err := s.smuxSess.OpenStream()
		select {
		case resCh <- openRes{st: st, err: err}:
		case <-ctx.Done():
			if st != nil {
				_ = st.Close()
			}
		case <-s.dataDone:
			if st != nil {
				_ = st.Close()
			}
		}
	}()
	select {
	case res := <-resCh:
		if res.err != nil {
			s.activeOpened.Add(-1)
			return nil, res.err
		}
		return wrapOpened(res.st), nil
	case <-ctx.Done():
		s.activeOpened.Add(-1)
		return nil, ctx.Err()
	case <-s.dataDone:
		s.activeOpened.Add(-1)
		return nil, io.EOF
	case <-s.done:
		s.activeOpened.Add(-1)
		return nil, io.EOF
	}
}

// AcceptStream returns the next admitted smux v2 stream from the data lane.
// Excess streams above MaxConcurrentStreams are closed immediately in
// acceptRawLoop to reclaim smux receive tokens (spec §5.2).
func (s *Session) AcceptStream(ctx context.Context) (Stream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case st, ok := <-s.acceptCh:
		if !ok {
			return nil, io.EOF
		}
		return st, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.dataDone:
		return nil, io.EOF
	case <-s.done:
		return nil, io.EOF
	}
}

func (s *Session) acceptRawLoop() {
	defer s.wg.Done()
	defer func() {
		close(s.acceptCh)
		for st := range s.acceptCh {
			_ = st.Close()
		}
	}()
	for {
		if s.dataMux != nil {
			raw, err := s.dataMux.AcceptStream(s.ctlWriteCtx)
			if err != nil {
				_ = s.closeDataLaneInternal()
				return
			}
			if s.activeAccepted.Load() >= int64(s.maxConcurrent) {
				_ = raw.Close()
				now := s.nowMono()
				s.excessMu.Lock()
				if now-s.lastExcessAt > excessBurstResetWindow {
					s.consecutiveExcess = 0
				}
				s.lastExcessAt = now
				s.consecutiveExcess++
				burst := s.consecutiveExcess
				s.excessMu.Unlock()
				if burst > s.maxConcurrent {
					s.localDataClosed.Store(true)
					s.recordCauseLocked(CauseTransportError, PhaseActive)
					_ = s.closeDataLaneInternal()
					s.handlerMu.RLock()
					cb := s.onDataLaneClosed
					s.handlerMu.RUnlock()
					if cb != nil {
						go cb()
					}
					return
				}
				continue
			}
			s.excessMu.Lock()
			s.consecutiveExcess = 0
			s.excessMu.Unlock()
			s.activeAccepted.Add(1)
			s.streamsOpened.Add(1)
			st := &trackedStream{Stream: raw, onClose: func() { s.activeAccepted.Add(-1) }}
			select {
			case s.acceptCh <- st:
			case <-s.dataDone:
				_ = st.Close()
				return
			case <-s.closeCh:
				_ = st.Close()
				return
			}
			continue
		}
		raw, err := s.smuxSess.AcceptStream()
		if err != nil {
			// When the underlying data WebSocket/carrier closes on its own,
			// smux closes readDone (making AcceptStream return readErr) WITHOUT
			// closing smuxSess.CloseChan(). Close the data lane here so
			// watchDataLane always wakes and tears down cleanly within
			// dataCloseCtlGrace (G2-A3).
			if errors.Is(err, errSMuxWindowViolation) || s.windowGuard.Tripped() {
				// Malicious single-stream over-window flood: kill ONLY the data
				// lane while keeping ctl open for terminal exchange (spec §11).
				s.localDataClosed.Store(true)
				s.recordCauseLocked(CauseTransportError, PhaseActive)
			}
			_ = s.closeDataLaneInternal()
			return
		}
		sid := raw.ID()
		if s.activeAccepted.Load() >= int64(s.maxConcurrent) {
			// Immediately close excess accepted stream to reclaim smux tokens (spec §5.2).
			_ = raw.Close()
			s.windowGuard.ReleaseStream(sid)

			now := s.nowMono()
			s.excessMu.Lock()
			if now-s.lastExcessAt > excessBurstResetWindow {
				s.consecutiveExcess = 0
			}
			s.lastExcessAt = now
			s.consecutiveExcess++
			burst := s.consecutiveExcess
			s.excessMu.Unlock()

			if burst > s.maxConcurrent {
				// Sustained malicious stream-cap flood: kill ONLY the data lane
				// while keeping ctl lane open for terminal exchange (spec §11).
				s.localDataClosed.Store(true)
				s.recordCauseLocked(CauseTransportError, PhaseActive)
				_ = s.closeDataLaneInternal()
				s.handlerMu.RLock()
				cb := s.onDataLaneClosed
				s.handlerMu.RUnlock()
				if cb != nil {
					go cb()
				}
				return
			}
			continue
		}
		s.excessMu.Lock()
		s.consecutiveExcess = 0
		s.excessMu.Unlock()

		s.activeAccepted.Add(1)
		s.streamsOpened.Add(1)
		st := newSmuxStream(raw, func(n int) {
			s.windowGuard.ConsumeStream(sid, n)
		}, func() {
			s.windowGuard.ReleaseStream(sid)
			s.activeAccepted.Add(-1)
		})
		select {
		case s.acceptCh <- st:
		case <-s.dataDone:
			_ = st.Close()
			return
		case <-s.closeCh:
			_ = st.Close()
			return
		}
	}
}

func (s *Session) watchDataLane() {
	defer s.wg.Done()
	var muxDone <-chan struct{}
	if s.dataMux != nil {
		muxDone = s.dataMux.Done()
	} else {
		muxDone = s.smuxSess.CloseChan()
	}
	select {
	case <-muxDone:
		_ = s.closeDataLaneInternal()
	case <-s.dataDone:
	case <-s.closeCh:
		return
	}

	s.handlerMu.RLock()
	cb := s.onDataLaneClosed
	s.handlerMu.RUnlock()
	if cb != nil {
		go cb()
	}

	// If local teardown intentionally closed the data lane first (spec §5.3:
	// close data barrier -> send owner_revoked on ctl -> wait ack -> close ctl),
	// keep ctl and Session.Done open until Close() runs.
	if s.localDataClosed.Load() {
		return
	}

	// Unexpected data-lane close while ctl is still alive: wait briefly for any
	// in-flight explicit terminal notice on ctl (cancelled immediately if ctl
	// closes or delivers a terminal notice).
	timer := time.NewTimer(dataCloseCtlGrace)
	defer timer.Stop()
	select {
	case <-s.termRecvCh:
		// Explicit terminal notice arrived on ctl; ctlReadLoop/caller drives teardown.
		return
	case <-s.ctlDone:
		// Both lanes died together; ctlReadLoop finalizes immediately.
		return
	case <-s.closeCh:
		return
	case <-timer.C:
		s.recordCauseLocked(ClassifyCloseCause(s.dataEnc.WSCloseCode(), CauseTransportError), PhaseActive)
		s.beginTeardown()
	}
}

// --- Control-lane send/receive & RPCs ---

func (s *Session) enqueueCtl(msg CtlMessage) {
	select {
	case s.prioSendCh <- ctlOutbound{msg: msg}:
	case <-s.closeCh:
	default:
		// Queue saturated (stalled ctl writer); never block watchdog or reader.
	}
}

func (s *Session) scheduleDataRXAck(seq uint64) {
	for {
		cur := s.pendingDataSeq.Load()
		if seq <= cur {
			break
		}
		if s.pendingDataSeq.CompareAndSwap(cur, seq) {
			break
		}
	}
	select {
	case s.dataAckWakeCh <- struct{}{}:
	default:
	}
}

func (s *Session) sendCtlSync(ctx context.Context, msg CtlMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	select {
	case s.prioSendCh <- ctlOutbound{msg: msg, done: done}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctlDone:
		return io.EOF
	case <-s.closeCh:
		return io.EOF
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.ctlDone:
		return io.EOF
	case <-s.closeCh:
		return io.EOF
	}
}

func (s *Session) writeOneCtl(msg CtlMessage) error {
	raw, err := marshalCtlMessage(msg)
	if err != nil {
		return err
	}
	return s.ctlEnc.WriteRecord(raw)
}

func (s *Session) ctlWriteLoop() {
	defer s.wg.Done()
	var lastSentSeq uint64
	for {
		// Always prioritize control/terminal/challenge/ack messages over
		// coalesced data_rx_ack notifications.
		select {
		case out := <-s.prioSendCh:
			if out.msg.Type == CtlTypeAttribution && out.done == nil && s.localDataClosed.Load() {
				continue
			}
			err := s.writeOneCtl(out.msg)
			if out.done != nil {
				out.done <- err
			}
			if err != nil {
				if c := s.ctlEnc.WSCloseCode(); c > 0 {
					s.recordWSCloseCode(c)
				}
				return
			}
			continue
		default:
		}
		// Screen input and acks go before data acks (v0.9.0 spec §12).
		select {
		case out := <-s.screenSendCh:
			if !s.writeCtlScreen(out) {
				return
			}
			continue
		default:
		}

		select {
		case <-s.ctlWriteCtx.Done():
			return
		case <-s.ctlDone:
			return
		case out := <-s.screenSendCh:
			if !s.writeCtlScreen(out) {
				return
			}
		case out := <-s.prioSendCh:
			if out.msg.Type == CtlTypeAttribution && out.done == nil && s.localDataClosed.Load() {
				continue
			}
			err := s.writeOneCtl(out.msg)
			if out.done != nil {
				out.done <- err
			}
			if err != nil {
				if c := s.ctlEnc.WSCloseCode(); c > 0 {
					s.recordWSCloseCode(c)
				}
				return
			}
		case <-s.dataAckWakeCh:
			seq := s.pendingDataSeq.Load()
			if seq <= lastSentSeq {
				continue
			}
			lastSentSeq = seq
			if err := s.writeOneCtl(CtlMessage{
				Type:      CtlTypeDataRXAck,
				DataRXSeq: seq,
			}); err != nil {
				if c := s.ctlEnc.WSCloseCode(); c > 0 {
					s.recordWSCloseCode(c)
				}
				return
			}
		}
	}
}

func (s *Session) ctlReadLoop() {
	defer s.wg.Done()
	defer func() {
		if c := s.ctlEnc.WSCloseCode(); c > 0 {
			s.recordWSCloseCode(c)
		}
		close(s.ctlDone)
		s.beginTeardown()
	}()

	for {
		raw, err := s.ctlEnc.ReadRecord(maxCtlMessageBytes)
		if err != nil {
			if c := s.ctlEnc.WSCloseCode(); c > 0 {
				s.recordWSCloseCode(c)
			}
			s.recordCauseLocked(ClassifyCloseCause(s.ctlEnc.WSCloseCode(), CauseTransportError), PhaseActive)
			return
		}
		msg, err := decodeCtlMessage(raw)
		if err != nil {
			s.recordCauseLocked(CauseTransportError, PhaseActive)
			return
		}
		switch msg.Type {
		case CtlTypeChallenge:
			s.enqueueCtl(CtlMessage{
				Type:      CtlTypeAck,
				Nonce:     msg.Nonce,
				Attempt:   msg.Attempt,
				DataRXSeq: s.watchdog.LocalDataRXSeq(),
			})

		case CtlTypeAck:
			s.watchdog.OnCtlAck(msg.Nonce, msg.Attempt, msg.DataRXSeq)

		case CtlTypeDataRXAck:
			s.watchdog.OnPeerDataRXAck(msg.DataRXSeq)

		case CtlTypeEcho:
			s.enqueueCtl(CtlMessage{Type: CtlTypeEchoAck, Nonce: msg.Nonce})

		case CtlTypeEchoAck:
			s.onEchoAck(msg.Nonce)

		case CtlTypePrepare:
			// Only the Caller starts candidates; from the Host only a stop
			// (its round for that candidate ended) reaches the Caller.
			if !s.isClient || msg.Phase == CtlPhaseStop {
				s.deliverNote(Note{Type: CtlTypePrepare, Path: msg.Path, Seq: msg.Attempt, Stop: msg.Phase == CtlPhaseStop})
			}

		case CtlTypePathStats:
			if s.isClient {
				s.peerSent.Store(msg.Bytes)
				s.peerLost.Store(msg.DataRXSeq)
			}

		case CtlTypeScreenTx:
			if s.isClient {
				s.deliverNote(Note{Type: CtlTypeScreenTx, Gen: msg.Gen, Sent: msg.Bytes})
			}

		case CtlTypeBootPhase:
			if s.isClient {
				s.deliverNote(Note{Type: CtlTypeBootPhase, BootPhase: msg.BootPhase})
			}

		case CtlTypeScreen:
			s.deliverCtlScreen(msg.Gen, msg.Screen, len(raw))

		case CtlTypeProgress:
			s.handlerMu.RLock()
			cb := s.onProgress
			s.handlerMu.RUnlock()
			if cb != nil {
				cb(msg.Phase, msg.Bytes)
			}

		case CtlTypeCommit:
			if msg.LeaseID != s.leaseID || msg.Fence != s.fence {
				continue
			}
			// Without a commit guard a carrier accepts only the activation
			// commit (epoch 1, base 0; G3-A6). A lease-scoped coordinator
			// installs a guard that validates later epochs against its floor
			// (v0.9.0 spec §6.3); each carrier still commits exactly once.
			s.handlerMu.RLock()
			guard := s.commitGuard
			s.handlerMu.RUnlock()
			if guard == nil && (msg.Epoch != 1 || msg.Base != 0) {
				continue
			}
			// Bind committed path tier strictly to the actual carrier lane
			// (spec §1 D4): relay matches only relay, turn_udp matches only
			// turn_udp (never equated with direct or relay), and direct_lan /
			// direct_p2p match only direct (with conservative direct_lan ->
			// direct_p2p downgrade, never spoofing direct_lan from remote).
			localPath, ok := commitPathAgrees(s.path, msg.Path)
			if !ok {
				continue
			}
			s.commitMu.Lock()
			if s.commitForbidden {
				s.commitMu.Unlock()
				continue
			}
			if s.committed {
				// The commit identity is (path, base, epoch) (codex S2-9).
				same := s.committedPath == localPath && s.committedEpoch == msg.Epoch && s.committedBase == msg.Base
				s.commitMu.Unlock()
				if !same {
					// Reject conflicting re-commit (G2-A1): keep first committed (path, epoch).
					continue
				}
				s.enqueueCtl(CtlMessage{
					Type:    CtlTypeCommitAck,
					LeaseID: s.leaseID,
					Fence:   s.fence,
					Path:    localPath,
					Epoch:   msg.Epoch,
					Base:    msg.Base,
				})
				continue
			}
			s.handlerMu.RLock()
			cb := s.onCommit
			s.handlerMu.RUnlock()
			if guard != nil {
				if gerr := guard(localPath, msg.Base, msg.Epoch); gerr != nil {
					s.commitMu.Unlock()
					continue
				}
			}
			if cb != nil {
				if cerr := cb(localPath, msg.Epoch); cerr != nil {
					s.commitMu.Unlock()
					continue
				}
			}
			s.committed = true
			s.committedPath = localPath
			s.committedEpoch = msg.Epoch
			s.committedBase = msg.Base
			s.commitMu.Unlock()
			s.commitDoneOnce.Do(func() { close(s.commitDoneCh) })
			s.enqueueCtl(CtlMessage{
				Type:    CtlTypeCommitAck,
				LeaseID: s.leaseID,
				Fence:   s.fence,
				Path:    localPath,
				Epoch:   msg.Epoch,
				Base:    msg.Base,
			})

		case CtlTypeCommitConfirm:
			if s.isClient || msg.LeaseID != s.leaseID || msg.Fence != s.fence {
				continue
			}
			s.commitMu.Lock()
			// The full committed tuple (codex S2-9): path, base and epoch.
			match := s.committed && s.committedPath == msg.Path && s.committedEpoch == msg.Epoch && s.committedBase == msg.Base
			s.commitMu.Unlock()
			if match {
				s.confirmOnce.Do(func() { close(s.confirmCh) })
			}

		case CtlTypeCommitAck:
			if msg.LeaseID != s.leaseID || msg.Fence != s.fence {
				continue
			}
			s.commitMu.Lock()
			ch := s.commitAckCh
			s.commitMu.Unlock()
			if ch != nil {
				select {
				case ch <- msg:
				default:
				}
			}

		case CtlTypeAttribution:
			// Caller -> Owner only, generation-bound, strictly post-Commit.
			if s.isClient || msg.LeaseID != s.leaseID || msg.Fence != s.fence || msg.Attribution == nil {
				continue
			}
			if _, _, ok := s.Committed(); !ok {
				continue
			}
			san := msg.Attribution.Sanitized()
			s.reportMu.Lock()
			first := s.peerAttribution == nil
			if first {
				cp := san
				s.peerAttribution = &cp
			}
			s.reportMu.Unlock()
			if first {
				s.peerAttrOnce.Do(func() { close(s.peerAttrCh) })
				s.handlerMu.RLock()
				cb := s.onPeerAttribution
				s.handlerMu.RUnlock()
				if cb != nil {
					go cb(san)
				}
			}

		case CtlTypeOwnerRevoked, CtlTypeCallerReleased:
			if msg.LeaseID != s.leaseID || msg.Fence != s.fence {
				continue
			}
			cause := msg.Cause
			if !cause.Valid() {
				if msg.Type == CtlTypeOwnerRevoked {
					cause = CauseOwnerRevoked
				} else {
					cause = CauseCallerReleased
				}
			}
			notice := TerminalNotice{
				Op:      msg.Type,
				LeaseID: msg.LeaseID,
				Fence:   msg.Fence,
				Cause:   string(cause),
			}
			s.termMu.Lock()
			first := s.termNotice == nil
			if first {
				cp := notice
				s.termNotice = &cp
			}
			s.termMu.Unlock()
			s.termRecvOnce.Do(func() { close(s.termRecvCh) })
			s.recordCauseLocked(cause, PhaseActive)

			// Run synchronous non-blocking hook (e.g. HostSession.EndAdmission)
			// strictly BEFORE sending terminal_ack so admission is already closed
			// by the time the peer observes confirmed receipt (G2-A2).
			s.handlerMu.RLock()
			syncCB := s.onTerminalSync
			s.handlerMu.RUnlock()
			if syncCB != nil {
				syncCB(notice)
			}

			// Send terminal_ack on ctl and wait briefly for it to flush before
			// firing local teardown so the peer observes confirmed=true cleanly
			// while a stalled return path never blocks teardown.
			ackCtx, ackCancel := context.WithTimeout(s.ctlWriteCtx, terminalAckFlushGrace)
			_ = s.sendCtlSync(ackCtx, CtlMessage{
				Type:    CtlTypeTerminalAck,
				LeaseID: s.leaseID,
				Fence:   s.fence,
				Cause:   cause,
			})
			ackCancel()

			if first {
				s.handlerMu.RLock()
				cb := s.onTerminal
				s.handlerMu.RUnlock()
				if cb != nil {
					go cb(notice)
				}
			}
			// On caller receiving owner_revoked, close data lane and mark done
			// deterministically right after terminal_ack flushes.
			if msg.Type == CtlTypeOwnerRevoked {
				_ = s.closeDataLaneInternal()
				s.closeDone()
			}

		case CtlTypeTerminalAck:
			if msg.LeaseID != s.leaseID || msg.Fence != s.fence {
				continue
			}
			s.termMu.Lock()
			ch := s.termAckCh
			s.termMu.Unlock()
			if ch != nil {
				select {
				case ch <- msg:
				default:
				}
			}
		}
	}
}

// SendTerminal sends an authenticated, generation-bound terminal intent
// (`owner_revoked` or `caller_released`) on the independent ctl lane and waits
// bounded by ctx for the peer's matching `terminal_ack`. Works even when the
// data lane is saturated or already closed (spec §5.3). If ctx expires while a
// ctl write or ack wait is stalled, aborts ctl immediately so teardown never
// exceeds ctx.
func (s *Session) SendTerminal(ctx context.Context, op string, cause CloseCause) error {
	if s == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if op != CtlTypeOwnerRevoked && op != CtlTypeCallerReleased {
		return envelope.New(envelope.CodeInvalidInput, "invalid terminal op %q", op)
	}
	if !cause.Valid() {
		if op == CtlTypeOwnerRevoked {
			cause = CauseOwnerRevoked
		} else {
			cause = CauseCallerReleased
		}
	}
	s.recordCauseLocked(cause, PhaseTeardown)

	ackCh := make(chan CtlMessage, 1)
	s.termMu.Lock()
	s.termAckCh = ackCh
	s.termMu.Unlock()
	defer func() {
		s.termMu.Lock()
		if s.termAckCh == ackCh {
			s.termAckCh = nil
		}
		s.termMu.Unlock()
	}()

	// Bound write + ack strictly by ctx: if ctx expires while ctlEnc.WriteRecord
	// is blocked on a half-open socket, abort ctlEnc immediately.
	stopAbort := context.AfterFunc(ctx, func() {
		s.ctlWriteCancel()
		_ = s.ctlEnc.Close()
	})
	defer stopAbort()

	if err := s.sendCtlSync(ctx, CtlMessage{
		Type:    op,
		LeaseID: s.leaseID,
		Fence:   s.fence,
		Cause:   cause,
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	for {
		select {
		case ack := <-ackCh:
			if ack.LeaseID == s.leaseID && ack.Fence == s.fence && (ack.Cause == "" || ack.Cause == cause) {
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctlDone:
			select {
			case ack := <-ackCh:
				if ack.LeaseID == s.leaseID && ack.Fence == s.fence && (ack.Cause == "" || ack.Cause == cause) {
					return nil
				}
			default:
			}
			return io.EOF
		case <-s.closeCh:
			select {
			case ack := <-ackCh:
				if ack.LeaseID == s.leaseID && ack.Fence == s.fence && (ack.Cause == "" || ack.Cause == cause) {
					return nil
				}
			default:
			}
			return io.EOF
		}
	}
}

// commitPathAgrees enforces strict 3-tier path agreement between local and
// remote Commit / CommitAck labels (v0.7.0 spec §1 D4):
//   - relay matches ONLY relay
//   - turn_udp matches ONLY turn_udp (never equated with direct or relay)
//   - direct_lan / direct_p2p match ONLY direct_lan / direct_p2p, conservatively
//     downgrading direct_lan -> direct_p2p if either side observed P2P and
//     never upgrading direct_p2p -> direct_lan from remote.
func commitPathAgrees(local, remote PathKind) (PathKind, bool) {
	if !local.Valid() || !remote.Valid() {
		return "", false
	}
	switch local {
	case PathRelay:
		if remote != PathRelay {
			return "", false
		}
		return PathRelay, true
	case PathTurnUDP:
		if remote != PathTurnUDP {
			return "", false
		}
		return PathTurnUDP, true
	case PathDirectLAN:
		switch remote {
		case PathDirectLAN:
			return PathDirectLAN, true
		case PathDirectP2P:
			return PathDirectP2P, true
		default:
			return "", false
		}
	case PathDirectP2P:
		switch remote {
		case PathDirectLAN, PathDirectP2P:
			return PathDirectP2P, true
		default:
			return "", false
		}
	default:
		return "", false
	}
}

// SendCommit sends a generation-bound Commit message on the ctl lane and waits
// bounded by ctx for the matching CommitAck (used by Goal 03 single-commit).
func (s *Session) SendCommit(ctx context.Context, path PathKind, epoch uint64) error {
	return s.SendCommitFrom(ctx, path, epoch-1, epoch)
}

// livenessActive reports an open data stream or screen on this carrier
// (v0.9.0 spec §9: active carriers run the 1 s challenge cadence).
func (s *Session) livenessActive() bool {
	if s.activeOpened.Load() > 0 || s.activeAccepted.Load() > 0 || s.livenessHold.Load() > 0 {
		return true
	}
	s.screenMu.Lock()
	n := len(s.screenConns)
	s.screenMu.Unlock()
	return n > 0
}

// Silent reports that nothing proved this carrier alive for longer than a
// healthy path explains. It is a hint, not a loss.
func (s *Session) Silent() bool { return s != nil && s.watchdog.Silent() }

// LastAuthRXAge is the time since the last authenticated record from the peer.
func (s *Session) LastAuthRXAge() time.Duration { return s.watchdog.LastAuthRXAge() }

// DeclareLivenessLost ends this carrier as lost (spec §9): a busy
// direction outside the data mux (the screen video) made no progress.
func (s *Session) DeclareLivenessLost() {
	if s == nil {
		return
	}
	s.recordCauseLocked(CauseLivenessLost, PhaseActive)
	s.beginTeardown()
}

// SetPairedRGen records the rendezvous generation this recovery carrier was
// paired on (v0.9.0 spec §8): the next generation is derived from it.
func (s *Session) SetPairedRGen(rgen uint64) { s.pairedRGen.Store(rgen + 1) }

// PairedRGen reports the rendezvous generation this carrier was paired on.
func (s *Session) PairedRGen() (uint64, bool) {
	v := s.pairedRGen.Load()
	if v == 0 {
		return 0, false
	}
	return v - 1, true
}

// HoldLive keeps this carrier on the active liveness cadence until the
// returned release runs (a screen served outside the ctl lane, a UI).
func (s *Session) HoldLive() (release func()) {
	s.livenessHold.Add(1)
	var once sync.Once
	return func() { once.Do(func() { s.livenessHold.Add(-1) }) }
}

// CommitConfirmed closes on the Host once the Caller confirmed it received
// this carrier's CommitAck.
func (s *Session) CommitConfirmed() <-chan struct{} { return s.confirmCh }

// SetCommitGuard installs the Host-side validator for Commit(base, epoch)
// on this carrier (v0.9.0 spec §6.3). It runs under the carrier's commit
// lock before the commit is accepted; an error drops the Commit unanswered.
func (s *Session) SetCommitGuard(fn func(path PathKind, base, epoch uint64) error) {
	if s == nil {
		return
	}
	s.handlerMu.Lock()
	s.commitGuard = fn
	s.handlerMu.Unlock()
}

// SendCommitFrom sends Commit(base, epoch) and waits for its identical ack:
// base is the highest epoch the Caller issued before this one.
func (s *Session) SendCommitFrom(ctx context.Context, path PathKind, base, epoch uint64) error {
	if s == nil {
		return envelope.New(envelope.CodeInvalidInput, "nil session")
	}
	if !path.Valid() || epoch == 0 || base >= epoch {
		return envelope.New(envelope.CodeInvalidInput, "invalid commit path %q or epoch %d (base %d)", path, epoch, base)
	}
	ackCh := make(chan CtlMessage, 1)
	s.commitMu.Lock()
	s.commitAckCh = ackCh
	s.commitMu.Unlock()
	defer func() {
		s.commitMu.Lock()
		if s.commitAckCh == ackCh {
			s.commitAckCh = nil
		}
		s.commitMu.Unlock()
	}()

	if err := s.sendCtlSync(ctx, CtlMessage{
		Type:    CtlTypeCommit,
		LeaseID: s.leaseID,
		Fence:   s.fence,
		Path:    path,
		Epoch:   epoch,
		Base:    base,
	}); err != nil {
		return err
	}
	for {
		select {
		case ack := <-ackCh:
			finalPath, ok := commitPathAgrees(path, ack.Path)
			if ok && ack.Epoch == epoch && ack.Base == base {
				s.commitMu.Lock()
				s.committed = true
				s.committedPath = finalPath
				s.committedEpoch = epoch
				s.committedBase = base
				s.commitMu.Unlock()
				s.commitDoneOnce.Do(func() { close(s.commitDoneCh) })
				s.enqueueCtl(CtlMessage{Type: CtlTypeCommitConfirm, LeaseID: s.leaseID, Fence: s.fence, Path: finalPath, Epoch: epoch, Base: base})
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-s.ctlDone:
			return io.EOF
		case <-s.closeCh:
			return io.EOF
		}
	}
}

// EnqueueAttribution records Caller's zero-secret PathAttribution locally and
// submits it asynchronously on the independent ctl lane strictly after Commit
// without blocking session startup (v0.7.0 spec §1 D2). Drops silently if the
// ctl send queue is saturated or the session is already closing, so optional
// attribution never delays startup or starves terminal RPCs.
func (s *Session) EnqueueAttribution(attr PathAttribution) error {
	if s == nil {
		return envelope.New(envelope.CodeInvalidInput, "nil session")
	}
	if !s.isClient {
		return envelope.New(envelope.CodeInvalidInput, "only caller may send ctl attribution")
	}
	if _, _, ok := s.Committed(); !ok {
		return envelope.New(envelope.CodeInvalidInput, "ctl attribution requires committed session")
	}
	san := attr.Sanitized()
	s.SetLocalAttribution(san)
	if s.localDataClosed.Load() {
		return nil
	}
	s.enqueueCtl(CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     s.leaseID,
		Fence:       s.fence,
		Attribution: &san,
	})
	return nil
}

// SendAttribution records Caller's zero-secret PathAttribution locally and
// flushes it synchronously to Owner on the independent ctl lane strictly after
// Commit (v0.7.0 spec §1 D2). Bounded by ctx; callers should treat send errors
// as non-fatal so attribution never aborts or stalls a committed session.
func (s *Session) SendAttribution(ctx context.Context, attr PathAttribution) error {
	if s == nil {
		return envelope.New(envelope.CodeInvalidInput, "nil session")
	}
	if !s.isClient {
		return envelope.New(envelope.CodeInvalidInput, "only caller may send ctl attribution")
	}
	if _, _, ok := s.Committed(); !ok {
		return envelope.New(envelope.CodeInvalidInput, "ctl attribution requires committed session")
	}
	san := attr.Sanitized()
	s.SetLocalAttribution(san)
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.sendCtlSync(ctx, CtlMessage{
		Type:        CtlTypeAttribution,
		LeaseID:     s.leaseID,
		Fence:       s.fence,
		Attribution: &san,
	})
}

// SendProgress emits a typed, non-blocking progress notification on the ctl lane.
func (s *Session) SendProgress(phase ClosePhase, bytes uint64) error {
	if s == nil {
		return nil
	}
	if phase != "" && !phase.Valid() {
		return envelope.New(envelope.CodeInvalidInput, "invalid progress phase %q", phase)
	}
	s.enqueueCtl(CtlMessage{
		Type:  CtlTypeProgress,
		Phase: phase,
		Bytes: bytes,
	})
	return nil
}

// --- Read-only smux v2 per-stream window-violation guard (spec §11) ---

var errSMuxWindowViolation = errors.New("smux peer exceeded stream receive window")

// smuxWindowGuard wraps the data-lane EncryptedConn passed into smux.Session
// and passively tracks buffered payload bytes per smux v2 stream ID from the
// 8-byte smux header. If a malicious peer ignores MaxStreamBuffer on a single
// stream (which would otherwise stall smux.recvLoop at bucket <= 0), Read fails
// closed immediately so ONLY the data lane closes while ctl stays open.
type smuxWindowGuard struct {
	inner     *EncryptedConn
	maxPerSid int64
	tripped   atomic.Bool

	// Read parser state (used strictly by smux's single recvLoop goroutine).
	hdr        [8]byte
	hdrFilled  int
	payloadRem int

	mu          sync.Mutex
	openStreams map[uint32]int64
}

func newSMuxWindowGuard(inner *EncryptedConn, maxPerSid int64) *smuxWindowGuard {
	return &smuxWindowGuard{
		inner:       inner,
		maxPerSid:   maxPerSid,
		openStreams: map[uint32]int64{},
	}
}

func (g *smuxWindowGuard) Tripped() bool {
	return g != nil && g.tripped.Load()
}

func (g *smuxWindowGuard) RegisterStream(sid uint32) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if _, ok := g.openStreams[sid]; !ok {
		g.openStreams[sid] = 0
	}
	g.mu.Unlock()
}

func (g *smuxWindowGuard) ConsumeStream(sid uint32, n int) {
	if g == nil || n <= 0 {
		return
	}
	g.mu.Lock()
	if cur, ok := g.openStreams[sid]; ok {
		cur -= int64(n)
		if cur < 0 {
			cur = 0
		}
		g.openStreams[sid] = cur
	}
	g.mu.Unlock()
}

func (g *smuxWindowGuard) ReleaseStream(sid uint32) {
	if g == nil {
		return
	}
	g.mu.Lock()
	delete(g.openStreams, sid)
	g.mu.Unlock()
}

func (g *smuxWindowGuard) Read(p []byte) (int, error) {
	if g.tripped.Load() {
		return 0, errSMuxWindowViolation
	}
	n, err := g.inner.Read(p)
	if n > 0 {
		if verr := g.inspect(p[:n]); verr != nil {
			g.tripped.Store(true)
			return 0, verr
		}
	}
	return n, err
}

func (g *smuxWindowGuard) inspect(data []byte) error {
	for len(data) > 0 {
		if g.payloadRem > 0 {
			skip := min(g.payloadRem, len(data))
			g.payloadRem -= skip
			data = data[skip:]
			continue
		}
		take := min(8-g.hdrFilled, len(data))
		copy(g.hdr[g.hdrFilled:], data[:take])
		g.hdrFilled += take
		data = data[take:]
		if g.hdrFilled < 8 {
			continue
		}
		g.hdrFilled = 0
		ver := g.hdr[0]
		cmd := g.hdr[1]
		length := int(binary.LittleEndian.Uint16(g.hdr[2:4]))
		sid := binary.LittleEndian.Uint32(g.hdr[4:8])
		if ver != 2 {
			continue
		}
		switch cmd {
		case 0: // cmdSYN
			g.RegisterStream(sid)
		case 2: // cmdPSH
			g.payloadRem = length
			if length > 0 {
				g.mu.Lock()
				cur, ok := g.openStreams[sid]
				if ok {
					cur += int64(length)
					g.openStreams[sid] = cur
				}
				g.mu.Unlock()
				if ok && cur > g.maxPerSid {
					return errSMuxWindowViolation
				}
			}
		case 4: // cmdUPD
			g.payloadRem = length
		}
	}
	return nil
}

func (g *smuxWindowGuard) Write(p []byte) (int, error) { return g.inner.Write(p) }
func (g *smuxWindowGuard) Close() error                { return g.inner.Close() }

// --- Idempotent CloseWrite smux v2 Stream wrapper (spec §5.2) ---

type smuxStream struct {
	inner      *smux.Stream
	closeWOnce atomic.Bool
	closeOnce  atomic.Bool
	onRead     func(int)
	onClose    func()
}

func newSmuxStream(inner *smux.Stream, onRead func(int), onClose func()) *smuxStream {
	return &smuxStream{inner: inner, onRead: onRead, onClose: onClose}
}

func (s *smuxStream) Read(p []byte) (int, error) {
	n, err := s.inner.Read(p)
	if n > 0 && s.onRead != nil {
		s.onRead(n)
	}
	return n, err
}

func (s *smuxStream) Write(p []byte) (int, error) { return s.inner.Write(p) }

// CloseWrite half-closes the write side of the smux v2 stream idempotently
// (second call returns nil instead of smux's io.ErrClosedPipe, spec §5.2).
func (s *smuxStream) CloseWrite() error {
	if s.closeWOnce.Swap(true) {
		return nil
	}
	err := s.inner.CloseWrite()
	if errors.Is(err, io.ErrClosedPipe) {
		return nil
	}
	return err
}

func (s *smuxStream) SetDeadline(t time.Time) error { return s.inner.SetDeadline(t) }

func (s *smuxStream) Close() error {
	err := s.inner.Close()
	if !s.closeOnce.Swap(true) && s.onClose != nil {
		s.onClose()
	}
	return err
}

type trackedStream struct {
	Stream
	closeOnce atomic.Bool
	onClose   func()
}

func (s *trackedStream) Close() error {
	err := s.Stream.Close()
	if !s.closeOnce.Swap(true) && s.onClose != nil {
		s.onClose()
	}
	return err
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

// TerminalNotice is an authenticated, generation-bound terminal intent message
// sent on the still-open E2EE tunnel (`caller_released` from Caller to Host, or
// `owner_revoked` from Host to Caller, v0.3.0 spec §5).
type TerminalNotice struct {
	Op      string `json:"op"`
	LeaseID string `json:"lease_id"`
	Fence   uint64 `json:"fence"`
	Cause   string `json:"cause,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// IsRelayCtlChannel reports whether channel names a relay ctl lane (c<a>).
func IsRelayCtlChannel(channel string) bool { return strings.HasPrefix(channel, "c") }
