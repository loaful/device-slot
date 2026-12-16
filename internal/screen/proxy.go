package screen

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Caller-side remote screen.sock proxy ---

// RemoteScreenSession is what the Caller proxy needs from the lease's remote
// session. It is an interface so a lease that moves between carriers keeps
// one proxy, one screen.sock, and every local connection (v0.9.0 spec §11).
type RemoteScreenSession interface {
	// OpenScreen opens a screen lane on the carrier serving now.
	OpenScreen(ctx context.Context, req tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error)
	// Done is closed when the lease ends (never because one carrier died).
	Done() <-chan struct{}
	// MarkScreenBudgetHit records a screen budget exhaustion.
	MarkScreenBudgetHit()
}

// CarrierNotifier is optionally implemented by a RemoteScreenSession whose
// lease moves between carriers: the channel it returns is closed once the
// carrier that served at the call is replaced, so a suspended proxy retries
// at once instead of on its backoff.
type CarrierNotifier interface {
	CarrierChanged() <-chan struct{}
}

// RemoteProxyConfig configures a caller-side per-lease `screen.sock` server.
type RemoteProxyConfig struct {
	Session            RemoteScreenSession
	StateDir           string
	LeaseID            string
	ExplicitSocketPath string
	OpenRequest        tunnel.ScreenOpenRequest
	Now                func() time.Time
	// ReconnectBudget bounds how long a lost screen lane is retried before
	// the proxy gives up with slot_offline; 0 uses DefaultParkTTL.
	ReconnectBudget time.Duration
	// LinkPath, when non-nil, reports the carrier path for status records
	// (no addresses, zero secrets).
	LinkPath func() string
}

// proxyBackoff is the reconnect schedule of a suspended proxy (capped at its
// last entry).
var proxyBackoff = []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second}

// RemoteProxy serves `0600` AF_UNIX `screen.sock` for a remote `borrow` session.
type RemoteProxy struct {
	*unixConnServer
	cfg   RemoteProxyConfig
	nowFn func() time.Time

	openMu        sync.Mutex
	laneMu        sync.Mutex
	lane          *tunnel.ScreenLane
	laneCancel    context.CancelFunc
	laneWriteMu   sync.Mutex
	hello         HelloMessage
	hasHello      bool
	streamGen     uint64
	remoteStream  bool
	resyncPending bool
	pacer         *CreditPacer
	lastResync    time.Time
	// Media-stall clock (spec §9): the highest video sequence received on
	// the current lane, when its last complete frame arrived, and the
	// highest sequence the Host confirmed it sent on that lane.
	rxSeq       uint64
	lastVideoAt time.Time
	hostSent    uint64
	// suspended: the screen lane was lost with the lease alive; a single
	// reconnect loop is running and every local connection stays open.
	suspended  bool
	awaitLive  bool
	laneReady  chan struct{} // closed when a lane is installed after a suspend
	interrupts uint64

	beforeResume atomic.Pointer[func()] // test hook, unset in production
	// beforeShotWrite runs after a shot took shotQueueMu, before its
	// request is written (test hook, unset in production).
	beforeShotWrite atomic.Pointer[func()]

	muxMu       sync.Mutex
	nextReq     uint64
	waits       map[uint64]proxyWait
	lastAckAt   time.Time       // the last Host ack of any request (a receipt)
	inputLat    []time.Duration // discrete input -> executed ack since InputAcks
	shotNonce   uint64
	shotFrames  chan RawRecord
	shotDone    chan AckMessage
	shotQueueMu sync.Mutex
	streamSubs  map[*proxyLocal]struct{} // locals that stream video
	locals      map[*proxyLocal]struct{}
}

// proxyWait is one request written to the lane whose ack is owed.
type proxyWait struct {
	ch       chan AckMessage
	gen      uint64
	at       time.Time // when the request was written
	discrete bool      // a DOWN/UP/CANCEL touch, a key or a text input
}

// proxyInputLatCap bounds the discrete input latencies kept between two
// InputAcks reads.
const proxyInputLatCap = 64

// discreteInput reports a discrete input (spec §9: DOWN/UP/CANCEL/KEY/
// TEXT); MOVE and SCROLL acks are cumulative and never count.
func discreteInput(in *InputMessage) bool {
	if in == nil {
		return false
	}
	switch in.Op {
	case "touch":
		return in.Action != "move"
	case "key", "text":
		return true
	}
	return false
}

// proxyLocal is one local screen.sock connection.
type proxyLocal struct {
	writeMu sync.Mutex
	conn    net.Conn
	mu      sync.Mutex
	epoch   uint32 // geometry epoch of the last Hello written
	gen     uint64 // stream generation of the last Hello written
	// out is the connection's one ordered queue for Hello, Status, End and
	// video, drained by its own writer: delivering to it never waits on
	// this or any other socket. Producers hold RemoteProxy.muxMu.
	out      chan RawRecord
	failOnce sync.Once
}

// proxyLocalQueueCap holds a full credit window of video plus room for the
// control records ordered with it.
const proxyLocalQueueCap = maxCreditWindow + 16

func newProxyLocal(conn net.Conn) *proxyLocal {
	return &proxyLocal{conn: conn, out: make(chan RawRecord, proxyLocalQueueCap)}
}

// fail closes a connection that cannot keep up, alone: its reader and
// writer end, every other connection is untouched.
func (l *proxyLocal) fail() {
	l.failOnce.Do(func() { _ = l.conn.Close() })
}

// enqueueLocked queues a non-video record for l in order with its video
// (muxMu held). A full queue first evicts its queued video (the client is
// saturated: its media drops, a resync follows); a queue still full of
// control records fails l alone. evicted reports dropped video.
func (l *proxyLocal) enqueueLocked(rec RawRecord) (evicted bool) {
	select {
	case l.out <- rec:
		return false
	default:
	}
	evicted = evictQueuedVideo(l.out)
	select {
	case l.out <- rec:
	default:
		l.fail()
	}
	return evicted
}

// evictQueuedVideo drops the video queued in ch and keeps every other record
// in order (callers hold muxMu, so nothing else is queued meanwhile).
func evictQueuedVideo(ch chan RawRecord) (dropped bool) {
	var kept []RawRecord
	for {
		select {
		case r := <-ch:
			if r.Type == RecordVideo {
				dropped = true
				continue
			}
			kept = append(kept, r)
			continue
		default:
		}
		break
	}
	for _, r := range kept {
		ch <- r
	}
	return dropped
}

// runProxyLocalWriter writes l's queue to its socket until the connection
// ends, a write fails, or an End is written.
func runProxyLocalWriter(l *proxyLocal, ctx context.Context, cancel context.CancelFunc) {
	for {
		select {
		case r := <-l.out:
			if writeConnRaw(&l.writeMu, l.conn, r) != nil {
				cancel()
				return
			}
			switch r.Type {
			case RecordHello:
				var h HelloMessage
				if DecodeJSONRecord(r.Body, &h) == nil {
					g, _ := ParseStreamGen(h.StreamGen)
					l.mu.Lock()
					l.epoch, l.gen = h.Epoch, g
					l.mu.Unlock()
				}
			case RecordEnd:
				cancel()
				_ = l.conn.Close()
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// StartRemoteProxy binds `0600` AF_UNIX `screen.sock` and serves local clients.
func StartRemoteProxy(cfg RemoteProxyConfig) (*RemoteProxy, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "remote screen proxy requires a RemoteSession")
	}
	u, err := startUnixConnServer(cfg.StateDir, cfg.LeaseID, cfg.ExplicitSocketPath)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.ReconnectBudget <= 0 {
		cfg.ReconnectBudget = DefaultParkTTL
	}
	p := &RemoteProxy{
		unixConnServer: u,
		cfg:            cfg,
		nowFn:          nowFn,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
	}
	p.wg.Add(2)
	go runUnixConnAccept(p.unixConnServer, func(nc net.Conn) { handleProxyLocalConn(p, nc) })
	go watchProxySessionDone(p)
	return p, nil
}

func watchProxySessionDone(p *RemoteProxy) {
	defer p.wg.Done()
	select {
	case <-p.cfg.Session.Done():
		closeProxyRemoteLane(p, &EndMessage{Code: envelope.CodePreempted, Message: "remote session ended"})
		stopUnixConnServer(p.unixConnServer)
	case <-p.ctx.Done():
	}
}

// Close shuts down `screen.sock`, closes any open remote screen lane, and
// removes the owned lease socket directory when created by StartRemoteProxy.
func (p *RemoteProxy) Close() error {
	return closeUnixConnServer(p.unixConnServer, func() {
		closeProxyRemoteLane(p, &EndMessage{Code: envelope.CodePreempted, Message: "remote session ended"})
	})
}

// Interrupts counts requests answered as interrupted by a lane loss (tests
// and telemetry).
func (p *RemoteProxy) Interrupts() uint64 {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	return p.interrupts
}

// errProxySuspended is returned to a request that needs the lane while a
// reconnect is running; callers answer it as interrupted, never as an End.
var errProxySuspended = errors.New("screen lane reconnecting")

func (p *RemoteProxy) currentLane() (*tunnel.ScreenLane, uint64) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.lane, p.streamGen
}

// ensureProxyRemoteLane returns the live lane, opening it when none was
// opened yet. While a lost lane is being reconnected it returns
// errProxySuspended without blocking.
func ensureProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	// Serialize open attempts under openMu (NOT laneMu) so RemoteProxy.Close()
	// cancels p.ctx (parent of ctx) and unblocks a stalled RecordHello immediately.
	p.laneMu.Lock()
	if p.suspended {
		p.laneMu.Unlock()
		return nil, HelloMessage{}, errProxySuspended
	}
	p.laneMu.Unlock()
	p.openMu.Lock()
	defer p.openMu.Unlock()

	p.laneMu.Lock()
	if p.lane != nil && p.hasHello {
		lane, hello := p.lane, p.hello
		p.laneMu.Unlock()
		return lane, hello, nil
	}
	if p.suspended {
		p.laneMu.Unlock()
		return nil, HelloMessage{}, errProxySuspended
	}
	p.laneMu.Unlock()
	return openProxyRemoteLane(p, ctx)
}

// proxyOpenError is an open failure with whether a retry may succeed (a
// transport failure) or not (a code the Host sent, such as Stop or budget).
type proxyOpenError struct {
	err      error
	terminal bool
}

func (e *proxyOpenError) Error() string { return e.err.Error() }
func (e *proxyOpenError) Unwrap() error { return e.err }

func terminalScreenCode(c envelope.Code) bool {
	switch c {
	case envelope.CodePreempted, envelope.CodeLeaseExpired, envelope.CodeScreenBudgetExhausted,
		envelope.CodeCleanupPending, envelope.CodeCapabilityUnsupported, envelope.CodeServiceNotAllowed,
		envelope.CodeGuardRefused, envelope.CodeFenceMismatch, envelope.CodeInvalidInput,
		envelope.CodeApprovalBindingFailed:
		return true
	}
	return false
}

// openProxyRemoteLane opens a new lane, reads its Hello, and installs it.
// The caller holds openMu.
func openProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, HelloMessage{}, err
	}
	openCtx, cancel := context.WithTimeout(ctx, tunnel.DefaultRelayDialTimeout)
	defer cancel()

	lane, err := p.cfg.Session.OpenScreen(openCtx, p.cfg.OpenRequest)
	if err != nil {
		var ae *envelope.Error
		terminal := errors.As(err, &ae) && terminalScreenCode(ae.Code)
		return nil, HelloMessage{}, &proxyOpenError{err: err, terminal: terminal}
	}
	stopRead := context.AfterFunc(openCtx, func() { _ = lane.Close() })
	rec, err := ReadRawRecord(lane.Video)
	stopRead()
	if err != nil {
		_ = lane.Close()
		if openCtx.Err() != nil {
			return nil, HelloMessage{}, &proxyOpenError{err: openCtx.Err()}
		}
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(envelope.CodeSlotOffline, "read remote screen hello: %v", err)}
	}
	var hello HelloMessage
	if rec.Type == RecordEnd {
		var end EndMessage
		_ = DecodeJSONRecord(rec.Body, &end)
		_ = lane.Close()
		if end.Code == "" {
			end.Code = envelope.CodeInternal
		}
		if end.Code == envelope.CodeScreenBudgetExhausted {
			p.cfg.Session.MarkScreenBudgetHit()
		}
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(end.Code, "%s", end.Message), terminal: terminalScreenCode(end.Code)}
	}
	gen, genOK := uint64(0), false
	if rec.Type == RecordHello && DecodeJSONRecord(rec.Body, &hello) == nil && hello.Protocol == WireProtocol {
		gen, genOK = ParseStreamGen(hello.StreamGen)
	}
	if !genOK {
		_ = lane.Close()
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(envelope.CodeCapabilityUnsupported, "invalid or unsupported remote screen hello"), terminal: true}
	}

	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.ctx.Err() != nil {
		_ = lane.Close()
		return nil, HelloMessage{}, p.ctx.Err()
	}
	lctx, lcancel := context.WithCancel(p.ctx)
	p.lane, p.laneCancel = lane, lcancel
	p.hello, p.hasHello, p.remoteStream = hello, true, false
	p.streamGen = gen
	p.pacer = NewCreditPacer(p.nowFn)
	p.rxSeq, p.hostSent, p.lastVideoAt = 0, 0, p.nowFn()
	p.wg.Add(2)
	go readProxyRemoteLoop(p, lane, lane.Video, lctx, true)
	go runProxyCreditPacer(p, lane, lctx)
	if lane.OnStalled != nil {
		p.wg.Add(1)
		go watchProxyInput(p, lane, gen, lctx, lcancel)
	}
	if lane.Input != lane.Video {
		p.wg.Add(1)
		go readProxyRemoteLoop(p, lane, lane.Input, lctx, false)
	}
	return lane, hello, nil
}

// proxyInputStallTimeout is the spec §9 busy-direction bound for the input
// direction: requests outstanding with no Host receipt (ack) for this long
// declare the carrier lost.
const proxyInputStallTimeout = 4 * time.Second

// inputStalledFor is how long the input direction of gen has been busy
// without a receipt: the age of the oldest unanswered request, or the time
// since the last ack when that is later; 0 with nothing outstanding.
func (p *RemoteProxy) inputStalledFor(now time.Time, gen uint64) time.Duration {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	var oldest time.Time
	for _, w := range p.waits {
		if w.gen == gen && (oldest.IsZero() || w.at.Before(oldest)) {
			oldest = w.at
		}
	}
	if oldest.IsZero() {
		return 0
	}
	if p.lastAckAt.After(oldest) {
		oldest = p.lastAckAt
	}
	return now.Sub(oldest)
}

// watchProxyInput declares the lane's carrier lost when its input
// direction is busy without a receipt (codex S2-6): the Host's ack path
// can die while video and ctl still flow.
func watchProxyInput(p *RemoteProxy, lane *tunnel.ScreenLane, gen uint64, lctx context.Context, lcancel context.CancelFunc) {
	defer p.wg.Done()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-lctx.Done():
			return
		case <-tick.C:
			if p.inputStalledFor(p.nowFn(), gen) >= proxyInputStallTimeout {
				lane.OnStalled()
				lcancel()
				return
			}
		}
	}
}

func writeProxyRemoteInput(p *RemoteProxy, lane *tunnel.ScreenLane, typ RecordType, v any) error {
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return err
	}
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	_, err = lane.Input.Write(raw)
	return err
}

// writeProxyLaneIfGen writes one record to the installed lane only while gen
// is still its generation, checked under laneMu with laneWriteMu held across
// the write: a reattach (which takes laneWriteMu first) cannot slip between
// the check and the side effect.
func writeProxyLaneIfGen(p *RemoteProxy, gen uint64, typ RecordType, v any) error {
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return err
	}
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	p.laneMu.Lock()
	lane, cur := p.lane, p.streamGen
	p.laneMu.Unlock()
	if lane == nil || cur != gen {
		return errProxySuspended
	}
	_, err = lane.Input.Write(raw)
	return err
}

func (p *RemoteProxy) isCurrentLane(lane *tunnel.ScreenLane) bool {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.lane == lane
}

func tryProxyResync(p *RemoteProxy, lane *tunnel.ScreenLane) {
	now := p.nowFn()
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	p.laneMu.Lock()
	send := p.lane == lane && p.remoteStream && p.resyncPending && now.Sub(p.lastResync) >= 500*time.Millisecond
	if send {
		p.lastResync = now
	}
	gen := FormatStreamGen(p.streamGen)
	p.laneMu.Unlock()
	if !send {
		return
	}
	raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: true, StreamGen: gen})
	if err == nil {
		_, _ = lane.Input.Write(raw)
	}
}

func runProxyCreditPacer(p *RemoteProxy, lane *tunnel.ScreenLane, lctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(StandaloneCreditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-lctx.Done():
			return
		case <-ticker.C:
			p.laneMu.Lock()
			active := p.lane == lane && p.remoteStream
			resync := active && p.resyncPending
			pacer := p.pacer
			gen := FormatStreamGen(p.streamGen)
			p.laneMu.Unlock()
			if resync {
				// Retry pending keyframe recovery on static screens if an earlier
				// recovery keyframe was dropped during the 500ms rate-limit window.
				tryProxyResync(p, lane)
			}
			if active && !resync && pacer != nil {
				if seq, ok := pacer.TakeStandalone(); ok {
					if writeProxyRemoteInput(p, lane, RecordAck, AckMessage{Seq: seq, OK: true, StreamGen: gen}) != nil {
						return
					}
				}
			}
		}
	}
}

// detachProxyLaneLocked clears the installed lane; the caller holds laneMu
// and closes the returned lane after unlocking.
func detachProxyLaneLocked(p *RemoteProxy) (*tunnel.ScreenLane, context.CancelFunc) {
	lane, cancel := p.lane, p.laneCancel
	p.lane, p.laneCancel = nil, nil
	p.remoteStream, p.resyncPending = false, false
	return lane, cancel
}

// failProxyWaits answers every owed request: with an interrupted ack when
// the lane was lost (end == nil), or with end's code.
func failProxyWaits(p *RemoteProxy, end *EndMessage) {
	p.muxMu.Lock()
	for k, w := range p.waits {
		ack := AckMessage{ID: k, EchoNonce: k, OK: false}
		if end == nil {
			ack.Interrupted, ack.StreamGen = true, FormatStreamGen(w.gen)
			p.interrupts++
		} else {
			ack.Code, ack.Message = end.Code, end.Message
		}
		select {
		case w.ch <- ack:
		default:
		}
		delete(p.waits, k)
	}
	if p.shotDone != nil {
		// A shot cut by a lane loss is retried by the caller after the
		// next Hello (docs/screen-wire.md §4.8).
		code, msg := envelope.CodeSuperseded, "screen lane reconnecting"
		if end != nil {
			code, msg = end.Code, end.Message
		}
		select {
		case p.shotDone <- AckMessage{OK: false, Code: code, Message: msg, EchoNonce: p.shotNonce}:
		default:
		}
		p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
	}
	p.muxMu.Unlock()
}

// closeProxyRemoteLane ends the screen for every local connection: the
// lease ended, the Host ended the screen, or a reconnect gave up.
func closeProxyRemoteLane(p *RemoteProxy, end *EndMessage) {
	closeProxyLaneIf(p, nil, end)
}

// closeProxyLaneIf is closeProxyRemoteLane restricted to only (when non-nil):
// it acts only while only is still the installed lane, checked under the
// same lock that detaches it, so the End of a replaced lane never ends a
// newer attachment.
func closeProxyLaneIf(p *RemoteProxy, only *tunnel.ScreenLane, end *EndMessage) {
	p.laneMu.Lock()
	if only != nil && p.lane != only {
		p.laneMu.Unlock()
		return
	}
	lane, cancel := detachProxyLaneLocked(p)
	p.hasHello = false
	wasSuspended := p.suspended
	p.suspended, p.awaitLive = false, false
	ready := p.laneReady
	p.laneReady = nil
	p.laneMu.Unlock()
	if wasSuspended && ready != nil {
		close(ready)
	}

	if cancel != nil {
		cancel()
	}
	if lane != nil {
		_ = lane.Close()
	}
	if end == nil {
		end = &EndMessage{Code: envelope.CodeSlotOffline, Message: "remote screen lane closed"}
	}
	endRaw, _ := json.Marshal(*end)
	endRec := RawRecord{Type: RecordEnd, Body: endRaw}

	failProxyWaits(p, end)
	p.muxMu.Lock()
	for l := range p.streamSubs {
		l.enqueueLocked(endRec)
	}
	p.muxMu.Unlock()
}

// suspendProxyRemoteLane handles a lane lost with the lease alive (a carrier
// switch, a reconnect, or a dropped screen lane): no End reaches any local
// connection; owed requests are answered as interrupted, every local
// connection gets a reconnecting status, and one loop reopens the lane.
func suspendProxyRemoteLane(p *RemoteProxy, lane *tunnel.ScreenLane, reason string) {
	p.laneMu.Lock()
	if p.lane != lane || p.ctx.Err() != nil {
		p.laneMu.Unlock()
		return
	}
	old, cancel := detachProxyLaneLocked(p)
	start := !p.suspended
	p.suspended = true
	if p.laneReady == nil {
		p.laneReady = make(chan struct{})
	}
	p.laneMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if old != nil {
		_ = old.Close()
	}
	failProxyWaits(p, nil)
	drainProxyStreams(p)
	broadcastProxyStatus(p, StatusMessage{State: StatusReconnecting, Path: p.linkPath(), Reason: reason})
	if start {
		p.wg.Add(1)
		go runProxyReconnect(p)
	}
}

func (p *RemoteProxy) linkPath() string {
	if p.cfg.LinkPath == nil {
		return ""
	}
	return p.cfg.LinkPath()
}

func broadcastProxyStatus(p *RemoteProxy, st StatusMessage) {
	if !st.Valid() {
		st.Path = ""
		if !st.Valid() {
			return
		}
	}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	deliverProxyLocals(p, RawRecord{Type: RecordStatus, Body: raw}, nil)
}

// deliverProxyLocals queues rec for every local connection, in order with
// its video; it never waits on a socket. before, when non-nil, runs for each
// connection first (muxMu held). A connection whose queued video had to be
// evicted is resynced from the next keyframe.
func deliverProxyLocals(p *RemoteProxy, rec RawRecord, before func(*proxyLocal)) {
	p.muxMu.Lock()
	evicted := false
	for l := range p.locals {
		if before != nil {
			before(l)
		}
		if l.enqueueLocked(rec) {
			evicted = true
		}
	}
	p.muxMu.Unlock()
	if evicted {
		markProxyResync(p)
	}
}

// ShedBacklog skips the remote screen to a fresh keyframe (spec §9: a
// suppressed switch sheds the backlog while the incumbent keeps serving):
// queued frames are dropped until it arrives, through the same bounded
// resync a local connection's drop uses.
func (p *RemoteProxy) ShedBacklog() { markProxyResync(p) }

// markProxyResync asks the current lane for a fresh keyframe after video was
// dropped for a local connection.
func markProxyResync(p *RemoteProxy) {
	p.laneMu.Lock()
	lane := p.lane
	if lane != nil && p.remoteStream {
		p.resyncPending = true
	}
	p.laneMu.Unlock()
	if lane != nil {
		go tryProxyResync(p, lane)
	}
}

// drainProxyStreams discards video still queued for the local connections
// when a lane is lost: frames of the ended attachment must never be written
// after the next Hello. Queued control records stay.
func drainProxyStreams(p *RemoteProxy) {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	for l := range p.streamSubs {
		evictQueuedVideo(l.out)
	}
}

// runProxyReconnect reopens a lost lane until it succeeds, the Host refuses
// for good, the lease ends, or the reconnect budget runs out.
func runProxyReconnect(p *RemoteProxy) {
	defer p.wg.Done()
	deadline := p.nowFn().Add(p.cfg.ReconnectBudget)
	for attempt := 0; ; attempt++ {
		wait := proxyBackoff[min(attempt, len(proxyBackoff)-1)]
		var changed <-chan struct{}
		if cn, ok := p.cfg.Session.(CarrierNotifier); ok {
			changed = cn.CarrierChanged()
		}
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-t.C:
			case <-changed:
				t.Stop()
			case <-p.ctx.Done():
				t.Stop()
				return
			case <-p.cfg.Session.Done():
				t.Stop()
				return
			}
		}
		p.openMu.Lock()
		lane, hello, err := openProxyRemoteLane(p, p.ctx)
		p.openMu.Unlock()
		if err == nil {
			if resumeProxyLocals(p, lane, hello) {
				return
			}
			// The replacement died before it was published: its reader
			// detached it while the proxy was still suspended, so this loop
			// is still the one that reopens.
			err = &proxyOpenError{err: envelope.New(envelope.CodeSlotOffline, "replacement screen lane lost")}
		}
		if p.ctx.Err() != nil {
			return
		}
		var oe *proxyOpenError
		terminal := errors.As(err, &oe) && oe.terminal
		if terminal || !p.nowFn().Before(deadline) {
			ae := envelope.As(err)
			if !terminal {
				ae = envelope.New(envelope.CodeSlotOffline, "screen lane did not recover")
			}
			closeProxyRemoteLane(p, &EndMessage{Code: ae.Code, Message: ae.Message})
			return
		}
	}
}

// resumeProxyLocals finishes a reconnect onto lane: every local connection
// gets the new Hello (new stream generation), streaming resumes from a fresh
// IDR, and the status turns live once the first keyframe is delivered. It
// publishes the end of the suspend only while lane is still the installed
// one and reports whether it did; otherwise the lane died first and the
// caller's reconnect loop goes on.
func resumeProxyLocals(p *RemoteProxy, lane *tunnel.ScreenLane, hello HelloMessage) bool {
	if fn := p.beforeResume.Load(); fn != nil {
		(*fn)()
	}
	gen, _ := ParseStreamGen(hello.StreamGen)
	raw, _ := json.Marshal(hello)
	rec := RawRecord{Type: RecordHello, Body: raw}

	// The current-lane check, the Hello to every local connection, and the
	// end of the suspend are one transition (lock order laneWriteMu ->
	// laneMu -> muxMu): a lane that died first publishes nothing.
	p.laneWriteMu.Lock()
	p.laneMu.Lock()
	if p.lane != lane || !p.suspended {
		p.laneMu.Unlock()
		p.laneWriteMu.Unlock()
		return false
	}
	streaming, evicted := false, false
	p.muxMu.Lock()
	for l := range p.locals {
		l.mu.Lock()
		l.epoch, l.gen = hello.Epoch, gen
		l.mu.Unlock()
		if _, ok := p.streamSubs[l]; ok {
			streaming = true
		}
		if l.enqueueLocked(rec) {
			evicted = true
		}
	}
	p.muxMu.Unlock()
	ready := p.laneReady
	p.suspended, p.laneReady = false, nil
	if streaming {
		p.remoteStream, p.awaitLive = true, true
	}
	p.laneMu.Unlock()
	if streaming {
		if raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: true, StreamGen: hello.StreamGen}); err == nil {
			_, _ = lane.Input.Write(raw)
		}
	}
	p.laneWriteMu.Unlock()
	if ready != nil {
		close(ready)
	}
	if evicted {
		markProxyResync(p)
	}
	if !streaming {
		broadcastProxyStatus(p, StatusMessage{State: StatusLive, Path: p.linkPath(), Reason: StatusReasonRecovered})
	}
	return true
}

func dispatchProxyAck(p *RemoteProxy, ack AckMessage) {
	p.muxMu.Lock()
	p.lastAckAt = p.nowFn()
	var ch chan AckMessage
	key := ack.EchoNonce
	if key == 0 {
		key = ack.ID
	}
	if key != 0 {
		if w, ok := p.waits[key]; ok {
			delete(p.waits, key)
			ch = w.ch
			if w.discrete && ack.OK && !ack.Interrupted && len(p.inputLat) < proxyInputLatCap {
				p.inputLat = append(p.inputLat, p.lastAckAt.Sub(w.at))
			}
		} else if ack.EchoNonce != 0 && p.shotDone != nil && p.shotNonce == ack.EchoNonce {
			ch = p.shotDone
			p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
		}
	}
	p.muxMu.Unlock()
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}

func readProxyRemoteLoop(p *RemoteProxy, lane *tunnel.ScreenLane, ec tunnel.ScreenConn, lctx context.Context, videoStream bool) {
	defer p.wg.Done()
	for {
		rec, err := ReadRawRecord(ec)
		if err != nil {
			if lctx.Err() == nil {
				// The lane died without an End: the capture and the lease
				// are still alive (spec §11), so reconnect instead of ending.
				suspendProxyRemoteLane(p, lane, StatusReasonLaneLost)
			}
			return
		}
		switch rec.Type {
		case RecordHello:
			var h HelloMessage
			p.laneMu.Lock()
			current := p.lane == lane
			if current && DecodeJSONRecord(rec.Body, &h) == nil {
				p.hello = h
			}
			p.laneMu.Unlock()
			if !current {
				return
			}
			if videoStream {
				fanoutProxyStreamRecord(p, rec)
			}

		case RecordVideo:
			if !videoStream {
				continue
			}
			vf, derr := DecodeVideoRecord(rec.Body)
			if derr != nil {
				continue
			}
			if (vf.Flags & FlagVideoSnapshot) != 0 {
				p.muxMu.Lock()
				sf := p.shotFrames
				p.muxMu.Unlock()
				if sf != nil {
					select {
					case sf <- rec:
					case <-lctx.Done():
						return
					}
				}
				continue
			}
			if !p.isCurrentLane(lane) {
				return
			}
			p.laneMu.Lock()
			if p.lane == lane {
				p.rxSeq = max(p.rxSeq, vf.Seq)
				p.lastVideoAt = p.nowFn()
			}
			p.laneMu.Unlock()
			delivered, dropped := fanoutProxyStreamRecord(p, rec)
			if dropped {
				p.laneMu.Lock()
				if p.lane == lane && p.remoteStream {
					p.resyncPending = true
				}
				p.laneMu.Unlock()
				go tryProxyResync(p, lane)
			} else if delivered {
				isKey := (vf.Flags & FlagVideoKeyFrame) != 0
				live := false
				p.laneMu.Lock()
				if p.lane == lane && p.remoteStream && p.pacer != nil {
					if p.resyncPending {
						if isKey {
							p.resyncPending = false
						}
					}
					if isKey && p.awaitLive {
						p.awaitLive, live = false, true
					}
					if !p.resyncPending {
						p.pacer.NoteReceived(vf.Seq)
						if seq, ok := p.pacer.TakeStandalone(); ok {
							gen := FormatStreamGen(p.streamGen)
							go writeProxyRemoteInput(p, lane, RecordAck, AckMessage{Seq: seq, OK: true, StreamGen: gen})
						}
					}
				}
				p.laneMu.Unlock()
				if live {
					broadcastProxyStatus(p, StatusMessage{State: StatusLive, Path: p.linkPath(), Reason: StatusReasonRecovered})
				}
			}

		case RecordAck:
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) == nil {
				dispatchProxyAck(p, ack)
			}

		case RecordEnd:
			if !p.isCurrentLane(lane) {
				// An End of a lane already replaced never ends the
				// newer attachment.
				return
			}
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			if end.Code == envelope.CodeScreenBudgetExhausted {
				p.cfg.Session.MarkScreenBudgetHit()
			}
			closeProxyLaneIf(p, lane, &end)
			return
		}
	}
}

func fanoutProxyStreamRecord(p *RemoteProxy, rec RawRecord) (delivered, dropped bool) {
	p.muxMu.Lock()
	for l := range p.streamSubs {
		if rec.Type != RecordVideo {
			// A mid-stream Hello is never dropped with the media.
			if l.enqueueLocked(rec) {
				dropped = true
			}
			delivered = true
			continue
		}
		select {
		case l.out <- rec:
			delivered = true
		default:
			dropped = true
		}
	}
	p.muxMu.Unlock()
	return delivered, dropped
}

// sendProxyRequest assigns the next wire id, registers its ack waiter, and
// writes the record inside one laneWriteMu critical section, so wire
// RecordInput ids strictly increase in lane write order across every local
// connection (docs/screen-wire.md §4.3; the host rejects a smaller id with
// invalid_input). The record carries gen, the attachment it was accepted
// under: it is written only while gen is still the lane's generation, and
// the Host rejects it otherwise. Lock order: laneWriteMu -> muxMu, then
// laneMu, never nested.
func sendProxyRequest(p *RemoteProxy, lane *tunnel.ScreenLane, gen uint64, ctrl *ControlMessage, in *InputMessage) (<-chan AckMessage, error) {
	ch := make(chan AckMessage, 1)
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()

	p.laneMu.Lock()
	current := p.lane == lane && p.streamGen == gen
	p.laneMu.Unlock()
	if !current {
		return nil, errProxySuspended
	}

	p.muxMu.Lock()
	p.nextReq++
	key := p.nextReq
	p.waits[key] = proxyWait{ch: ch, gen: gen, at: p.nowFn(), discrete: ctrl == nil && discreteInput(in)}
	p.muxMu.Unlock()

	var (
		raw []byte
		err error
	)
	genStr := FormatStreamGen(gen)
	if ctrl != nil {
		c := *ctrl
		c.Nonce = key
		c.StreamGen = genStr
		raw, err = encodeJSONRecordBytes(RecordControl, c)
	} else {
		msg := *in
		msg.ID = key
		msg.StreamGen = genStr
		p.laneMu.Lock()
		if p.pacer != nil {
			if seq := p.pacer.TakePiggyback(); seq > 0 {
				msg.CreditSeq = seq
			}
		}
		p.laneMu.Unlock()
		raw, err = encodeJSONRecordBytes(RecordInput, msg)
	}
	if err == nil {
		_, err = lane.Input.Write(raw)
	}
	if err != nil {
		p.muxMu.Lock()
		delete(p.waits, key)
		p.muxMu.Unlock()
		return nil, err
	}
	return ch, nil
}

const (
	// proxyPendingCap bounds the items one local connection may queue ahead
	// of its lane sender; the local reader blocks when it is full.
	proxyPendingCap = 256
	// proxyInflightCap bounds the requests written to the lane whose acks the
	// connection's responder has not delivered yet.
	proxyInflightCap = 256
	// proxyAckDrainTimeout bounds how long a closing connection keeps
	// delivering acks for requests already written to the lane.
	proxyAckDrainTimeout = 5 * time.Second
)

type proxyItemKind uint8

const (
	proxyItemInput proxyItemKind = iota
	proxyItemEcho
	// proxyItemCoalesced is a queued move superseded by a later move for the
	// same (pointer_id, epoch); it is acked locally and never sent.
	proxyItemCoalesced
)

type proxyItem struct {
	kind   proxyItemKind
	origID uint64 // local RecordInput.id, or local echo nonce
	in     InputMessage
	gen    uint64 // stream generation the item was accepted under (0: stale)
}

func isProxyMove(it proxyItem) bool {
	return it.kind == proxyItemInput && it.in.Op == "touch" && it.in.Action == "move"
}

// proxyInputQueue orders one local connection's inputs and echoes between its
// reader and its single lane sender, coalescing touch moves that pile up
// while the sender is busy.
type proxyInputQueue struct {
	mu     sync.Mutex
	items  []proxyItem
	closed bool
	wake   chan struct{} // sender: items available or closed
	space  chan struct{} // reader: room freed or closed
}

func newProxyInputQueue() *proxyInputQueue {
	return &proxyInputQueue{wake: make(chan struct{}, 1), space: make(chan struct{}, 1)}
}

func signalProxyQueue(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

var errProxyQueueClosed = envelope.New(envelope.CodeSlotOffline, "screen connection input queue closed")

// push appends it in arrival order. A touch move supersedes the newest
// still-pending sendable item when that item is a move for the same
// (pointer_id, epoch, gen): no reliable event can sit between them, because
// any reliable event would itself be the newest sendable item.
func (q *proxyInputQueue) push(ctx context.Context, it proxyItem) error {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return errProxyQueueClosed
		}
		if len(q.items) < proxyPendingCap {
			if isProxyMove(it) {
				for j := len(q.items) - 1; j >= 0; j-- {
					prev := q.items[j]
					if prev.kind == proxyItemCoalesced {
						continue
					}
					if isProxyMove(prev) && prev.in.PointerID == it.in.PointerID && prev.in.Epoch == it.in.Epoch && prev.gen == it.gen {
						q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
					}
					break
				}
			}
			q.items = append(q.items, it)
			q.mu.Unlock()
			signalProxyQueue(q.wake)
			return nil
		}
		q.mu.Unlock()
		select {
		case <-q.space:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pop returns the oldest item; ok is false once the queue is closed and
// drained, or ctx ends.
func (q *proxyInputQueue) pop(ctx context.Context) (proxyItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = proxyItem{}
			q.items = q.items[1:]
			q.mu.Unlock()
			signalProxyQueue(q.space)
			return it, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return proxyItem{}, false
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return proxyItem{}, false
		}
	}
}

// close stops new pushes; the sender still drains what is queued.
func (q *proxyInputQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signalProxyQueue(q.wake)
	signalProxyQueue(q.space)
}

// proxyInflight is one request whose ack the responder owes the local
// connection, in the order the connection queued it.
type proxyInflight struct {
	origID uint64
	echo   bool
	ch     <-chan AckMessage
	ack    *AckMessage // already resolved (coalesced move, interrupted)
}

func interruptedAck(gen uint64) *AckMessage {
	ack := &AckMessage{OK: false, Interrupted: true}
	if gen != 0 {
		ack.StreamGen = FormatStreamGen(gen)
	}
	return ack
}

// runProxyInputSender is the only writer of one local connection's inputs and
// echoes to the lane. It keeps draining queued items after the connection's
// reader stops (so a quick down/up/close still reaches the host) and exits
// when the queue is closed and empty or the proxy closes. An item whose
// stream generation is no longer the lane's, or that meets no lane, is
// answered as interrupted and never written (spec §11).
func runProxyInputSender(p *RemoteProxy, q *proxyInputQueue, inflight chan<- proxyInflight) {
	defer close(inflight)
	for {
		it, ok := q.pop(p.ctx)
		if !ok {
			return
		}
		var fl proxyInflight
		switch it.kind {
		case proxyItemCoalesced:
			fl = proxyInflight{origID: it.origID, ack: &AckMessage{OK: true, Coalesced: true}}
		default:
			echo := it.kind == proxyItemEcho
			fl = proxyInflight{origID: it.origID, echo: echo}
			lane, gen := p.currentLane()
			if lane == nil || it.gen != gen {
				fl.ack = interruptedAck(it.gen)
				break
			}
			var (
				ch  <-chan AckMessage
				err error
			)
			if echo {
				ch, err = sendProxyRequest(p, lane, gen, &ControlMessage{Op: "echo"}, nil)
			} else {
				ch, err = sendProxyRequest(p, lane, gen, nil, &it.in)
			}
			if err != nil {
				fl.ack = interruptedAck(it.gen)
				break
			}
			fl.ch = ch
		}
		if fl.ack != nil && fl.ack.Interrupted {
			p.muxMu.Lock()
			p.interrupts++
			p.muxMu.Unlock()
		}
		select {
		case inflight <- fl:
		case <-p.ctx.Done():
			return
		}
	}
}

// runProxyAckResponder delivers acks to the local connection in the order the
// connection queued its requests, rewriting wire ids back to local ids. After
// a local write failure or ctx end it only drains inflight so the sender
// never blocks on it.
func runProxyAckResponder(ctx context.Context, p *RemoteProxy, inflight <-chan proxyInflight, l *proxyLocal) {
	dead := false
	for fl := range inflight {
		if dead {
			continue
		}
		var ack AckMessage
		if fl.ack != nil {
			ack = *fl.ack
		} else {
			select {
			case ack = <-fl.ch:
			case <-ctx.Done():
				dead = true
				continue
			}
		}
		syncProxyHello(p, l)
		if fl.echo {
			ack.ID, ack.EchoNonce = 0, fl.origID
		} else {
			ack.ID, ack.EchoNonce = fl.origID, 0
		}
		if writeConnJSON(&l.writeMu, l.conn, RecordAck, ack) != nil {
			dead = true
			_ = l.conn.Close()
		}
	}
}

func writeConnJSON(mu *sync.Mutex, conn net.Conn, typ RecordType, v any) error {
	mu.Lock()
	defer mu.Unlock()
	return WriteJSONRecord(conn, typ, v)
}

//go:noinline
func writeConnAckErr(mu *sync.Mutex, conn net.Conn, code envelope.Code, msg string) {
	_ = writeConnJSON(mu, conn, RecordAck, AckMessage{OK: false, Code: code, Message: msg})
}

//go:noinline
func writeConnEndErr(mu *sync.Mutex, conn net.Conn, code envelope.Code, msg string) {
	_ = writeConnJSON(mu, conn, RecordEnd, EndMessage{Code: code, Message: msg})
}

func writeConnRaw(mu *sync.Mutex, conn net.Conn, rec RawRecord) error {
	mu.Lock()
	defer mu.Unlock()
	return WriteRawRecord(conn, rec.Type, rec.Body)
}

// syncProxyHello re-sends the current Hello to l when its geometry epoch or
// stream generation moved on since the last one l received.
func syncProxyHello(p *RemoteProxy, l *proxyLocal) {
	p.laneMu.Lock()
	cur, has, gen := p.hello, p.hasHello, p.streamGen
	suspended := p.suspended
	p.laneMu.Unlock()
	if !has || suspended {
		return
	}
	l.mu.Lock()
	stale := cur.Epoch != l.epoch || gen != l.gen
	if stale {
		l.epoch, l.gen = cur.Epoch, gen
	}
	l.mu.Unlock()
	if stale {
		_ = writeConnJSON(&l.writeMu, l.conn, RecordHello, cur)
	}
}

// localGen parses the stream_gen a local record echoes. A remote lease's
// screen.sock requires it on every lane-scoped record (ok false when
// absent); a malformed one is stale (0).
func localGen(echoed string) (gen uint64, ok bool) {
	if echoed == "" {
		return 0, false
	}
	g, valid := ParseStreamGen(echoed)
	if !valid {
		return 0, true
	}
	return g, true
}

func (p *RemoteProxy) currentGen() uint64 {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.streamGen
}

const errNoStreamGen = "stream_gen is required on this screen.sock"

func handleProxyLocalConn(p *RemoteProxy, conn net.Conn) {
	_, hello, err := ensureProxyRemoteLane(p, p.ctx)
	suspended := errors.Is(err, errProxySuspended)
	if suspended {
		p.laneMu.Lock()
		hello, suspended = p.hello, p.hasHello
		p.laneMu.Unlock()
		if !suspended {
			err = envelope.New(envelope.CodeSlotOffline, "screen lane reconnecting")
		} else {
			err = nil
		}
	}
	if err != nil {
		ae := envelope.As(err)
		_ = WriteJSONRecord(conn, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		return
	}
	gen, _ := ParseStreamGen(hello.StreamGen)
	l := newProxyLocal(conn)
	l.epoch, l.gen = hello.Epoch, gen
	helloRaw, _ := json.Marshal(hello)
	l.out <- RawRecord{Type: RecordHello, Body: helloRaw}
	if suspended {
		if raw, err := json.Marshal(StatusMessage{State: StatusReconnecting, Path: p.linkPath(), Reason: StatusReasonLaneLost}); err == nil {
			l.out <- RawRecord{Type: RecordStatus, Body: raw}
		}
	}
	connCtx, connCancel := context.WithCancel(p.ctx)
	defer connCancel()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		runProxyLocalWriter(l, connCtx, connCancel)
	}()
	p.muxMu.Lock()
	p.locals[l] = struct{}{}
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		delete(p.locals, l)
		delete(p.streamSubs, l)
		p.muxMu.Unlock()
		connCancel()
		<-writerDone
	}()
	stopCtx := context.AfterFunc(connCtx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stopCtx()

	// Inputs and echoes never wait for a WAN round trip on this reader: the
	// sender writes them to the lane in order and the responder returns their
	// acks in the same order as they arrive.
	queue := newProxyInputQueue()
	inflight := make(chan proxyInflight, proxyInflightCap)
	respCtx, respCancel := context.WithCancel(p.ctx)
	defer respCancel()
	senderDone, responderDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(senderDone)
		runProxyInputSender(p, queue, inflight)
	}()
	go func() {
		defer close(responderDone)
		runProxyAckResponder(respCtx, p, inflight, l)
	}()

	var (
		streaming bool
		// inputGen is the newest stream generation this connection sent
		// input under (0: none). Its release_inputs is bound to that
		// generation: inputs of an older attachment were already retired
		// and released by the Host, and must never release the current
		// one (spec §11).
		inputGen uint64
	)
	// stopSubLocked unsubscribes this connection; the caller holds
	// laneWriteMu (so no reattach can interleave) and not laneMu. It
	// rechecks the watcher count under laneMu -> muxMu so a newly joined
	// watcher cannot be killed by a stale stop_stream and a queued resync
	// cannot restart streaming after stop_stream.
	stopSubLocked := func() {
		if !streaming {
			return
		}
		p.muxMu.Lock()
		delete(p.streamSubs, l)
		p.muxMu.Unlock()
		streaming = false
		p.laneMu.Lock()
		p.muxMu.Lock()
		empty := len(p.streamSubs) == 0
		p.muxMu.Unlock()
		var stopLane *tunnel.ScreenLane
		if empty && p.remoteStream {
			p.remoteStream = false
			p.resyncPending = false
			stopLane = p.lane
		}
		genStr := FormatStreamGen(p.streamGen)
		p.laneMu.Unlock()
		if stopLane != nil {
			if rawStop, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stop_stream", StreamGen: genStr}); err == nil {
				_, _ = stopLane.Input.Write(rawStop)
			}
		}
	}
	stopSub := func() {
		p.laneWriteMu.Lock()
		stopSubLocked()
		p.laneWriteMu.Unlock()
	}
	defer func() {
		// release_inputs must follow every input this connection queued, so
		// wait for the sender to finish writing them to the lane first.
		queue.close()
		<-senderDone
		stopSub()
		if inputGen != 0 {
			_ = writeProxyLaneIfGen(p, inputGen, RecordControl, ControlMessage{Op: "release_inputs", StreamGen: FormatStreamGen(inputGen)})
		}
		drain := time.NewTimer(proxyAckDrainTimeout)
		defer drain.Stop()
		select {
		case <-responderDone:
		case <-drain.C:
			respCancel()
			<-responderDone
		}
	}()

	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			return
		}
		lane, _, err := ensureProxyRemoteLane(p, connCtx)
		if err != nil && !errors.Is(err, errProxySuspended) {
			ae := envelope.As(err)
			writeConnEndErr(&l.writeMu, conn, ae.Code, ae.Message)
			return
		}

		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if DecodeJSONRecord(rec.Body, &ctrl) != nil {
				writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, "malformed control record")
				continue
			}
			switch ctrl.Op {
			case "echo":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					continue
				}
				if queue.push(connCtx, proxyItem{kind: proxyItemEcho, origID: ctrl.Nonce, gen: gen}) != nil {
					return
				}

			case "stream":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					continue
				}
				// The generation check and the (re)subscription are one
				// critical section (laneWriteMu -> laneMu -> muxMu): a stale
				// stream request never touches the current attachment's
				// subscription, and a reattach cannot slip in between
				// (spec §11). A re-request keeps this connection subscribed;
				// the Host restarts its subscription on every stream.
				p.laneWriteMu.Lock()
				p.laneMu.Lock()
				if gen != p.streamGen {
					p.laneMu.Unlock()
					p.laneWriteMu.Unlock()
					continue
				}
				p.muxMu.Lock()
				p.streamSubs[l] = struct{}{}
				p.muxMu.Unlock()
				streaming = true
				curLane := p.lane
				alreadyStreaming := p.remoteStream
				genStr := FormatStreamGen(p.streamGen)
				if curLane != nil {
					p.remoteStream = true
				}
				p.laneMu.Unlock()
				if curLane != nil {
					// While suspended, the reconnect re-streams for every
					// registered watcher; a failed write means the lane is
					// going away and its reader suspends the proxy.
					if rawStream, merr := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: ctrl.Fresh || alreadyStreaming, StreamGen: genStr}); merr == nil {
						_, _ = curLane.Input.Write(rawStream)
					}
				}
				p.laneWriteMu.Unlock()

			case "credit":
				if gen, ok := localGen(ctrl.StreamGen); ok && ctrl.RTTMs > 0 && lane != nil && gen == laneGenOf(p, lane) {
					var seq uint64
					p.laneMu.Lock()
					if p.pacer != nil {
						seq = p.pacer.TakePiggyback()
					}
					genStr := FormatStreamGen(p.streamGen)
					p.laneMu.Unlock()
					_ = writeProxyRemoteInput(p, lane, RecordControl, ControlMessage{Op: "credit", Seq: seq, RTTMs: ctrl.RTTMs, StreamGen: genStr})
				}

			case "shot":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnEndErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					return
				}
				// A shot is never held across a lane gap: it fails at once,
				// retryable after the next Hello (spec §11).
				if lane == nil || gen != laneGenOf(p, lane) {
					writeConnEndErr(&l.writeMu, conn, envelope.CodeSuperseded, "screen lane reconnecting; retry after the next hello")
					return
				}
				if err := handleProxyRemoteShot(p, connCtx, gen, ctrl.Fresh, &l.writeMu, conn); err != nil {
					ae := envelope.As(err)
					writeConnEndErr(&l.writeMu, conn, ae.Code, ae.Message)
					return
				}

			default:
				writeConnAckErr(&l.writeMu, conn, envelope.CodeServiceNotAllowed, "unknown control op "+ctrl.Op)
			}

		case RecordAck:
			// Managed centrally by RemoteProxy.pacer (<= 4/s).

		case RecordInput:
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, "malformed input record")
				continue
			}
			gen, ok := localGen(in.StreamGen)
			if !ok {
				_ = writeConnJSON(&l.writeMu, conn, RecordAck, AckMessage{ID: in.ID, OK: false, Code: envelope.CodeInvalidInput, Message: errNoStreamGen})
				continue
			}
			inputGen = max(inputGen, gen)
			if queue.push(connCtx, proxyItem{kind: proxyItemInput, origID: in.ID, in: in, gen: gen}) != nil {
				return
			}

		default:
			writeConnAckErr(&l.writeMu, conn, envelope.CodeServiceNotAllowed, "unsupported record type")
		}
	}
}

func laneGenOf(p *RemoteProxy, lane *tunnel.ScreenLane) uint64 {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane != lane {
		return 0
	}
	return p.streamGen
}

// errShotSuperseded ends a shot whose attachment was lost before or while it
// ran: an unconfirmed outcome, retryable after the next Hello (spec §11).
var errShotSuperseded = envelope.New(envelope.CodeSuperseded, "screen lane reconnecting; retry after the next hello")

// handleProxyRemoteShot runs one shot on the attachment of generation gen. A
// lane lost before the request is written (waiting for shotQueueMu or
// laneWriteMu included) or while writing it ends the shot superseded, like a
// lane lost while it runs (failProxyWaits).
func handleProxyRemoteShot(p *RemoteProxy, ctx context.Context, gen uint64, fresh bool, writeMu *sync.Mutex, conn net.Conn) error {
	p.shotQueueMu.Lock()
	defer p.shotQueueMu.Unlock()
	if fn := p.beforeShotWrite.Load(); fn != nil {
		(*fn)()
	}

	frames := make(chan RawRecord, 32)
	done := make(chan AckMessage, 1)
	p.muxMu.Lock()
	p.nextReq++
	nonce := p.nextReq
	p.shotNonce, p.shotFrames, p.shotDone = nonce, frames, done
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		if p.shotNonce == nonce {
			p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
		}
		p.muxMu.Unlock()
	}()

	if err := writeProxyLaneIfGen(p, gen, RecordControl, ControlMessage{Op: "shot", Fresh: fresh, Nonce: nonce, StreamGen: FormatStreamGen(gen)}); err != nil {
		return errShotSuperseded
	}
	for {
		select {
		case rec := <-frames:
			if err := writeConnRaw(writeMu, conn, rec); err != nil {
				return err
			}
		case ack := <-done:
			for {
				select {
				case rec := <-frames:
					if err := writeConnRaw(writeMu, conn, rec); err != nil {
						return err
					}
				default:
					if !ack.OK {
						code := ack.Code
						if code == "" {
							code = envelope.CodeInternal
						}
						return envelope.New(code, "%s", ack.Message)
					}
					return writeConnJSON(writeMu, conn, RecordEnd, EndMessage{Code: "ok"})
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// NoteHostSent records the Host's confirmation that it wrote video up to
// seq on screen lane gen (a screen_tx note).
func (p *RemoteProxy) NoteHostSent(gen uint32, seq uint64) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane != nil && p.lane.Gen == gen && seq > p.hostSent {
		p.hostSent = seq
	}
}

// InputAcks feeds the governor's input arm (spec §9): the median discrete
// input -> executed ack latency and the count since the last call.
func (p *RemoteProxy) InputAcks() (time.Duration, int) {
	p.muxMu.Lock()
	lat := p.inputLat
	p.inputLat = nil
	p.muxMu.Unlock()
	if len(lat) == 0 {
		return 0, 0
	}
	slices.Sort(lat)
	return lat[len(lat)/2], len(lat)
}

// Media feeds the media-stall clock (spec §9): the time of the last
// complete frame, and whether the Host confirmed frames this side has not
// received (owed); zero without a remote screen.
func (p *RemoteProxy) Media() (lastFrame time.Time, owed bool) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane == nil || !p.remoteStream {
		return time.Time{}, false
	}
	return p.lastVideoAt, p.hostSent > p.rxSeq
}
