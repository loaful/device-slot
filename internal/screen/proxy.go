package screen

import (
	"context"
	"encoding/binary"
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
	// the proxy gives up with slot_offline; 0 uses DefaultReconnectBudget.
	ReconnectBudget time.Duration
	// LinkPath, when non-nil, reports the carrier path for status records
	// (no addresses, zero secrets).
	LinkPath func() string
	// CarrierRTT, when non-nil, reports the serving carrier's smoothed RTT so
	// initial stream subscribe and stream_gen reattach immediately seed the
	// Host Subscriber's CreditWindow instead of starving at 150 ms.
	CarrierRTT func() time.Duration
	// InitialHelloTimeout bounds waiting for the first RecordHello/RecordEnd
	// after OpenScreen succeeds (defaults to DefaultRelayDialTimeout, widened
	// to 90s while a cold-booting simulator is in progress).
	InitialHelloTimeout time.Duration
	// OnTerminalEnd, when non-nil, is invoked once when the remote screen lane
	// receives a terminal RecordEnd (e.g. wda_unavailable or budget exhaustion).
	OnTerminalEnd func(end EndMessage)
}

// proxyBackoff is the reconnect schedule of a suspended proxy (capped at its
// last entry).
var proxyBackoff = []time.Duration{0, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second}

// RemoteProxy serves `0600` AF_UNIX `screen.sock` for a remote `borrow` session.
type RemoteProxy struct {
	*unixConnServer
	cfg   RemoteProxyConfig
	nowFn func() time.Time

	relayPacer proxyPacer // the relay lane's aggregate continuous-input clock (spec §14)

	openMu       sync.Mutex
	laneMu       sync.Mutex
	lane         *tunnel.ScreenLane
	laneCancel   context.CancelFunc
	laneWriteMu  sync.Mutex
	hello        HelloMessage
	hasHello     bool
	bootPhase    string // retained closed-enum simulator boot phase before initial Hello (spec §6, S2-7)
	termEndOnce  sync.Once
	streamGen    uint64
	remoteStream bool
	// pacer is the single path-paced WAN credit issuer (spec §12): it
	// credits the consumed watermark, the minimum over the streaming local
	// connections of what each presented, dropped or never received.
	pacer *CreditPacer
	// creditKick wakes the issuer when a local writer handed video to its
	// socket.
	creditKick chan struct{}
	lastResync time.Time
	// Media-stall clock (spec §9): the highest video sequence received on
	// the current lane, when its last complete frame arrived, and the
	// highest sequence the Host confirmed it sent on that lane.
	rxSeq       uint64
	lastVideoAt time.Time
	hostSent    uint64
	// The glitch budget's IDR term (spec §12): when the previous record of
	// the current lane arrived, and the last keyframes' arrivals minus it
	// (their serialization, or more when one followed an idle gap).
	lastRecordAt time.Time
	keySerials   [proxyKeySerialSamples]time.Duration
	keySerialN   int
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
	// continuous: a MOVE or a scroll, acked cumulatively by the Host (spec
	// §14): any later input ack resolves it.
	continuous bool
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
	case "key", "text", "tap", "long_press", "home", "volume_up", "volume_down", "lock":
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
	// Credit state (guarded by RemoteProxy.muxMu): offered is the highest
	// video seq offered to this connection (queued or dropped), consumed the
	// highest seq it reported presented or dropped (a RecordAck seq), or
	// that the proxy dropped for it. awaitKey: video was dropped for it,
	// so it skips deltas until the next keyframe.
	offered, consumed uint64
	awaitKey          bool
	// progressAt is when consumed last caught up or advanced, or l reported
	// a higher watermark than before (reported): a connection that reports
	// watermarks but has made no progress on what it was offered for
	// proxyLocalStallEvict is a stalled reader. A reader draining what sat
	// on its socket across an eviction reports watermarks below consumed
	// and is reading, not stalled.
	progressAt time.Time
	reported   uint64
	// silent: evicted for proxyLocalStallEvict and no watermark since.
	silent bool
	// stalled: evicted for proxyLocalStallEvict and silent since. A
	// stalled reader never asks the Host for a fresh IDR; its next
	// watermark (it reads again) clears it.
	stalled bool
	// stalledWritten is written when the connection stalled: a consumer
	// that reports no watermark is reading again once its writer moves on.
	stalledWritten uint64
	// watermarks: the connection reported a consumed watermark on this
	// lane. Until it does (a consumer that never reports one), what its
	// writer handed to the socket counts as consumed, so it can never
	// stall the stream.
	watermarks bool
	// written is the highest video seq the writer handed to the socket
	// (lock-free: the writer never takes muxMu, which fanout holds while
	// it waits for room in this queue).
	written atomic.Uint64
	// taken is the highest video seq the writer took from the queue,
	// stored before its socket write: a frame taken but not yet written
	// was handed to l, not discarded.
	taken atomic.Uint64
	// discards are the video ranges the proxy discarded for l (evicted
	// before its writer took them) while frames it was handed are still
	// unconsumed, in seq order. Its watermark skips a range only once it
	// consumed everything before it, so the WAN credit never runs ahead of
	// a frame l may still present (spec §12). Bounded by
	// proxyLocalDiscardRanges; past it a range is not recorded and the
	// watermark waits there until the 1 s stall eviction.
	discards []proxyDiscard
}

// proxyDiscard is one discarded video range: from..to, recorded when the
// writer had taken through takenAt.
type proxyDiscard struct{ from, to, takenAt uint64 }

// proxyLocalDiscardRanges bounds proxyLocal.discards.
const proxyLocalDiscardRanges = 16

// proxyLocalQueueCap bounds one local connection's queue (spec §12: <= 8
// records); a full queue evicts its video and the connection resumes at
// the next keyframe.
const proxyLocalQueueCap = 8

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
	if evicted {
		l.dropForLocked(0)
	}
	select {
	case l.out <- rec:
	default:
		l.fail()
	}
	return evicted
}

// evictQueuedVideo drops the video queued in ch and keeps every other record
// in order (callers hold muxMu, so nothing else is queued meanwhile). With
// no video left between them, a Hello or a Status superseded by a later one
// of the same type is dropped too: the queue stays bounded however many
// resyncs a stalled connection misses.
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
	for i, r := range kept {
		if (r.Type == RecordHello || r.Type == RecordStatus) && slices.ContainsFunc(kept[i+1:], func(n RawRecord) bool { return n.Type == r.Type }) {
			continue
		}
		ch <- r
	}
	return dropped
}

// proxyLocalFullGrace is how long a video frame waits for room in a full
// local queue before the queued video is evicted: a reader keeping up
// absorbs a burst (a cached-GOP replay) within it, a stalled one does not.
const proxyLocalFullGrace = 30 * time.Millisecond

// offerVideo queues a video record, waiting up to proxyLocalFullGrace for
// room (muxMu held; the writer frees room without it).
func (l *proxyLocal) offerVideo(rec RawRecord) bool {
	select {
	case l.out <- rec:
		return true
	default:
	}
	t := time.NewTimer(proxyLocalFullGrace)
	defer t.Stop()
	select {
	case l.out <- rec:
		return true
	case <-t.C:
		return false
	}
}

// dropForLocked records that l will never present what it was offered so
// far (its queued video was evicted, or a frame was dropped for it): it
// counts as consumed, and l waits for the next keyframe (muxMu held).
func (l *proxyLocal) dropForLocked(seq uint64) {
	l.offered = max(l.offered, seq)
	l.discardLocked(l.offered)
	l.awaitKey = true
}

// discardLocked records that the video offered to l through seq and not
// handed to its socket will never be presented (muxMu held). A consumer
// that reports no watermark consumed what it was handed, so it counts as
// consumed at once; so does a watermark consumer that consumed all it was
// handed, or one evicted as stalled and silent since. Otherwise the range waits for its watermark (discards): it
// extends the newest range when the writer took nothing since, and starts
// a new one after the last frame the writer took otherwise.
func (l *proxyLocal) discardLocked(through uint64) {
	tk := l.taken.Load()
	// A reader evicted as stalled and silent since never holds the credit
	// (the 1 s stall policy): what is discarded for it counts at once.
	if !l.watermarks || l.silent || l.consumed >= tk {
		l.consumed = max(l.consumed, through)
		l.applyDiscardsLocked()
		return
	}
	if n := len(l.discards); n > 0 && l.discards[n-1].takenAt == tk {
		l.discards[n-1].to = max(l.discards[n-1].to, through)
		return
	}
	if through <= tk || len(l.discards) >= proxyLocalDiscardRanges {
		return
	}
	l.discards = append(l.discards, proxyDiscard{from: tk + 1, to: through, takenAt: tk})
}

// applyDiscardsLocked advances consumed over every discarded range it
// reached (muxMu held).
func (l *proxyLocal) applyDiscardsLocked() {
	for len(l.discards) > 0 && l.consumed+1 >= l.discards[0].from {
		l.consumed = max(l.consumed, l.discards[0].to)
		l.discards = l.discards[1:]
	}
	if len(l.discards) == 0 {
		l.discards = nil
	}
}

// noteWatermarkLocked takes a consumed watermark l reported (a standalone
// RecordAck or a credit_seq on its input; muxMu held): never past what it
// was offered, and over a discarded range only once it consumed what came
// before it.
func (l *proxyLocal) noteWatermarkLocked(seq uint64, now time.Time) {
	l.watermarks, l.stalled, l.silent = true, false, false
	before := l.consumed
	l.consumed = max(l.consumed, min(seq, l.offered))
	l.applyDiscardsLocked()
	if l.consumed > before || seq > l.reported {
		l.progressAt = now
	}
	l.reported = max(l.reported, seq)
}

// markStalledLocked records that l stopped keeping up (its queue overflowed
// or it made no progress): it asks for no fresh IDR until it reads again.
func (l *proxyLocal) markStalledLocked() {
	l.stalled, l.stalledWritten = true, l.written.Load()
}

// readingLocked reports that l is reading: never stalled, or progress since.
func (l *proxyLocal) readingLocked() bool {
	if l.stalled && !l.watermarks && l.written.Load() > l.stalledWritten {
		l.stalled = false
	}
	return !l.stalled
}

// proxyLocalStallEvict bounds how long a connection that reports consumed
// watermarks may hold what it was offered without progress (a stalled tab,
// spec §12). Past it the proxy evicts its queue and counts everything
// offered as consumed, so what sits in its queue and socket buffer never
// holds the Host's credit window: the Host's 4 s busy rule watches the
// carrier, not one local reader.
const proxyLocalStallEvict = time.Second

// evictStalledLocalsLocked applies proxyLocalStallEvict (muxMu held) and
// reports whether it evicted any connection.
func evictStalledLocalsLocked(p *RemoteProxy, now time.Time) bool {
	evicted := false
	for l := range p.streamSubs {
		if l.watermarks && l.offered > l.consumed && now.Sub(l.progressAt) >= proxyLocalStallEvict {
			evictQueuedVideo(l.out)
			// Unlike an overflow discard, a stall counts everything
			// offered as consumed, including what sits on the socket:
			// a reader silent for a second never holds the credit window.
			l.consumed = l.offered
			l.discards, l.silent = nil, true
			l.awaitKey = true
			l.progressAt = now
			l.markStalledLocked()
			evicted = true
		}
	}
	return evicted
}

// runProxyLocalWriter writes l's queue to its socket until the connection
// ends, a write fails, or an End is written.
func runProxyLocalWriter(p *RemoteProxy, l *proxyLocal, ctx context.Context, cancel context.CancelFunc) {
	for {
		select {
		case r := <-l.out:
			if r.Type == RecordVideo && len(r.Body) >= 12 {
				l.taken.Store(binary.BigEndian.Uint64(r.Body[4:12]))
			}
			if writeConnRaw(&l.writeMu, l.conn, r) != nil {
				cancel()
				return
			}
			switch r.Type {
			case RecordVideo:
				if len(r.Body) >= 12 {
					l.written.Store(binary.BigEndian.Uint64(r.Body[4:12]))
					signalProxyQueue(p.creditKick)
				}
			case RecordHello:
				if h, derr := DecodeHelloRecord(r.Body); derr == nil {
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
		cfg.ReconnectBudget = DefaultReconnectBudget
	}
	p := &RemoteProxy{
		unixConnServer: u,
		cfg:            cfg,
		nowFn:          nowFn,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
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

// transportOpenFailure reports an open that the network dropped before the
// Host answered: the lease may still be healthy, so it is worth a retry. An
// answer from the Host (a code it sent) is final for a first open.
func transportOpenFailure(err error) bool {
	var oe *proxyOpenError
	if !errors.As(err, &oe) || oe.terminal {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	ae := envelope.As(err)
	return ae.Code == envelope.CodeBrokerUnreachable || ae.Retryable
}

// awaitFirstLane returns the serving lane for a local connection, retrying a
// first open the network dropped for the reconnect budget.
func awaitFirstLane(p *RemoteProxy, ctx context.Context) (HelloMessage, error) {
	deadline := p.nowFn().Add(p.cfg.ReconnectBudget)
	for attempt := 1; ; attempt++ {
		_, hello, err := ensureProxyRemoteLane(p, ctx)
		if err == nil || !transportOpenFailure(err) || !p.nowFn().Before(deadline) {
			return hello, err
		}
		t := time.NewTimer(proxyBackoff[min(attempt, len(proxyBackoff)-1)])
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return HelloMessage{}, err
		case <-p.cfg.Session.Done():
			t.Stop()
			return HelloMessage{}, err
		}
	}
}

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

// EnsureReady observes remote screen readiness across initial startup and
// transient open/reattach failures until the lane completes Hello, receives a
// terminal screen End/error, the session closes, or ctx expires (v1.0.0 spec §7).
func (p *RemoteProxy) EnsureReady(ctx context.Context) error {
	if p == nil {
		return nil
	}
	backoff := 50 * time.Millisecond
	const maxBackoff = 500 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.ctx.Err(); err != nil {
			return err
		}
		select {
		case <-p.cfg.Session.Done():
			return envelope.New(envelope.CodePreempted, "remote session ended")
		default:
		}
		_, _, err := ensureProxyRemoteLane(p, ctx)
		if err == nil {
			return nil
		}
		var pe *proxyOpenError
		if errors.As(err, &pe) && pe.terminal {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		select {
		case <-p.cfg.Session.Done():
			return envelope.New(envelope.CodePreempted, "remote session ended")
		case <-ctx.Done():
			return ctx.Err()
		case <-p.ctx.Done():
			return p.ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (p *RemoteProxy) notifyTerminalEnd(end EndMessage) {
	if p == nil || p.cfg.OnTerminalEnd == nil || !terminalScreenCode(end.Code) {
		return
	}
	p.termEndOnce.Do(func() {
		p.cfg.OnTerminalEnd(end)
	})
}

func (p *RemoteProxy) initialHelloTimeout() time.Duration {
	if p.cfg.InitialHelloTimeout > 0 {
		return p.cfg.InitialHelloTimeout
	}
	p.laneMu.Lock()
	booting := !p.hasHello && p.bootPhase != "" && p.bootPhase != BootPhaseReady
	p.laneMu.Unlock()
	if booting {
		return 90 * time.Second
	}
	return tunnel.DefaultRelayDialTimeout
}

// openProxyRemoteLane opens a new lane, reads its Hello, and installs it.
// The caller holds openMu.
func openProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, HelloMessage{}, err
	}
	openCtx, cancel := context.WithTimeout(ctx, tunnel.DefaultRelayDialTimeout)
	lane, err := p.cfg.Session.OpenScreen(openCtx, p.cfg.OpenRequest)
	cancel()
	if err != nil {
		var ae *envelope.Error
		terminal := errors.As(err, &ae) && terminalScreenCode(ae.Code)
		return nil, HelloMessage{}, &proxyOpenError{err: err, terminal: terminal}
	}
	helloCtx, helloCancel := context.WithTimeout(ctx, p.initialHelloTimeout())
	stopRead := context.AfterFunc(helloCtx, func() { _ = lane.Close() })
	rec, err := ReadRawRecord(lane.Video)
	stopRead()
	helloErr := helloCtx.Err()
	helloCancel()
	if err != nil {
		_ = lane.Close()
		if helloErr != nil {
			return nil, HelloMessage{}, &proxyOpenError{err: helloErr}
		}
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(envelope.CodeSlotOffline, "read remote screen hello: %v", err).WithRetryable(true)}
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
		p.notifyTerminalEnd(end)
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(end.Code, "%s", end.Message), terminal: terminalScreenCode(end.Code)}
	}
	gen, genOK := uint64(0), false
	if rec.Type == RecordHello {
		if dh, derr := DecodeHelloRecord(rec.Body); derr == nil {
			hello = dh
			gen, genOK = ParseStreamGen(hello.StreamGen)
		}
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
	if p.hasHello {
		if verr := ValidateMidstreamHello(p.hello, hello, true); verr != nil {
			_ = lane.Close()
			return nil, HelloMessage{}, &proxyOpenError{
				err:      envelope.New(envelope.CodeCapabilityUnsupported, "invalid remote screen hello transition: %v", verr),
				terminal: true,
			}
		}
	}
	lctx, lcancel := context.WithCancel(p.ctx)
	p.lane, p.laneCancel = lane, lcancel
	p.hello, p.hasHello, p.remoteStream = hello, true, false
	p.bootPhase = ""
	p.streamGen = gen
	p.pacer = NewCreditPacer(p.nowFn)
	if !lane.IsRelay() {
		p.pacer.SetCadence(CreditCadenceDirect)
	}
	p.rxSeq, p.hostSent, p.lastVideoAt = 0, 0, p.nowFn()
	p.lastRecordAt = time.Time{} // the keySerials stay: the last observations
	p.muxMu.Lock()
	for l := range p.locals {
		l.offered, l.consumed, l.awaitKey, l.watermarks, l.stalled = 0, 0, false, false, false
		l.discards, l.reported, l.silent = nil, 0, false
		l.written.Store(0)
		l.taken.Store(0)
	}
	p.muxMu.Unlock()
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
// declare the carrier lost, plus the tunnel.StallGrace of the carrier RTT. That
// RTT is the smoothed one of the link telemetry: after a queue drains it falls
// slower than the Host's and the watchdog's tunnel.PathRTT.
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
			if p.inputStalledFor(p.nowFn(), gen) >= proxyInputStallTimeout+tunnel.StallGrace(time.Duration(p.carrierRTTMs())*time.Millisecond) {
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

// proxyResyncReady reports a streaming local connection that waits for a
// keyframe and has room to take one. A stalled reader (its queue full)
// never asks the Host for a fresh IDR: on a bottleneck each one is a
// full keyframe serialization it would only drop (spec §12, B2).
func proxyResyncReady(p *RemoteProxy) bool {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	for l := range p.streamSubs {
		if l.awaitKey && l.readingLocked() && len(l.out) <= proxyLocalQueueCap/2 {
			return true
		}
	}
	return false
}

func tryProxyResync(p *RemoteProxy, lane *tunnel.ScreenLane) {
	if !proxyResyncReady(p) {
		return
	}
	now := p.nowFn()
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	p.laneMu.Lock()
	send := p.lane == lane && p.remoteStream && now.Sub(p.lastResync) >= 500*time.Millisecond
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

// proxyCreditTick is how often the issuer flushes a watermark the cadence
// held back.
const proxyCreditTick = 20 * time.Millisecond

func runProxyCreditPacer(p *RemoteProxy, lane *tunnel.ScreenLane, lctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(proxyCreditTick)
	defer ticker.Stop()
	lastResync := time.Time{}
	for {
		select {
		case <-lctx.Done():
			return
		case <-p.creditKick:
			noteProxyConsumed(p)
		case now := <-ticker.C:
			p.muxMu.Lock()
			evictStalledLocalsLocked(p, p.nowFn())
			p.muxMu.Unlock()
			noteProxyConsumed(p)
			p.laneMu.Lock()
			resync := p.lane == lane && p.remoteStream
			p.laneMu.Unlock()
			if resync && now.Sub(lastResync) >= 250*time.Millisecond {
				// Retry pending keyframe recovery on static screens if an earlier
				// recovery keyframe was dropped during the 500ms rate-limit window.
				lastResync = now
				tryProxyResync(p, lane)
			}
			if issueProxyCredit(p, lane) != nil {
				return
			}
		}
	}
}

// proxyWatermarkLocked is the consumed watermark: the minimum consumed seq
// over the streaming local connections (muxMu held). 0 with none.
func proxyWatermarkLocked(p *RemoteProxy) uint64 {
	var w uint64
	first := true
	for l := range p.streamSubs {
		c := l.consumed
		if !l.watermarks {
			// A consumer that reports no watermark has consumed what its
			// writer handed to the socket.
			c = max(c, min(l.written.Load(), l.offered))
		}
		if first || c < w {
			w, first = c, false
		}
	}
	return w
}

// noteProxyConsumed feeds the current watermark to the issuer and sends a
// standalone credit when the cadence allows (spec §12).
func noteProxyConsumed(p *RemoteProxy) {
	p.muxMu.Lock()
	w := proxyWatermarkLocked(p)
	p.muxMu.Unlock()
	p.laneMu.Lock()
	lane := p.lane
	if lane != nil && p.pacer != nil && w > 0 {
		p.pacer.NoteReceived(w)
	}
	p.laneMu.Unlock()
	if lane != nil {
		_ = issueProxyCredit(p, lane)
	}
}

// issueProxyCredit writes one standalone credit for lane when the watermark
// advanced and the cadence elapsed.
func issueProxyCredit(p *RemoteProxy, lane *tunnel.ScreenLane) error {
	p.laneMu.Lock()
	active := p.lane == lane && p.remoteStream && p.pacer != nil
	var (
		seq uint64
		ok  bool
	)
	if active {
		seq, ok = p.pacer.TakeStandalone()
	}
	gen := FormatStreamGen(p.streamGen)
	p.laneMu.Unlock()
	if !ok {
		return nil
	}
	return writeProxyRemoteInput(p, lane, RecordAck, AckMessage{Seq: seq, OK: true, StreamGen: gen})
}

// detachProxyLaneLocked clears the installed lane; the caller holds laneMu
// and closes the returned lane after unlocking.
func detachProxyLaneLocked(p *RemoteProxy) (*tunnel.ScreenLane, context.CancelFunc) {
	lane, cancel := p.lane, p.laneCancel
	p.lane, p.laneCancel = nil, nil
	p.remoteStream = false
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
	if end != nil {
		p.notifyTerminalEnd(*end)
	}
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

func (p *RemoteProxy) carrierRTTMs() uint32 {
	if p == nil || p.cfg.CarrierRTT == nil {
		return 0
	}
	rtt := p.cfg.CarrierRTT()
	if rtt <= 0 {
		return 0
	}
	const maxCarrierRTTMs = 60_000
	ms := (rtt + time.Millisecond/2) / time.Millisecond
	if ms < 1 {
		ms = 1
	} else if ms > maxCarrierRTTMs {
		ms = maxCarrierRTTMs
	}
	return uint32(ms)
}

// SendBootPhase retains and broadcasts a closed-enum simulator boot phase as a
// transient RecordStatus (`state: "booting"`, `boot_phase`) to connected and
// subsequently connecting pre-Hello viewers (spec §6, S2-7).
func (p *RemoteProxy) SendBootPhase(phase string) {
	if p == nil || !ValidBootPhase(phase) {
		return
	}
	p.laneMu.Lock()
	if phase == BootPhaseReady {
		p.bootPhase = ""
	} else if !p.hasHello {
		p.bootPhase = phase
	}
	p.laneMu.Unlock()
	broadcastProxyStatus(p, StatusMessage{State: StatusBooting, BootPhase: phase})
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
func (p *RemoteProxy) ShedBacklog() {
	p.muxMu.Lock()
	for l := range p.streamSubs {
		evictQueuedVideo(l.out)
		l.dropForLocked(0)
	}
	p.muxMu.Unlock()
	noteProxyConsumed(p)
	markProxyResync(p)
}

// markProxyResync asks the current lane for a fresh keyframe after video was
// dropped for a local connection.
func markProxyResync(p *RemoteProxy) {
	p.laneMu.Lock()
	lane := p.lane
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
	carrierChanged := func() <-chan struct{} {
		if cn, ok := p.cfg.Session.(CarrierNotifier); ok {
			return cn.CarrierChanged()
		}
		return nil
	}
	// changed is taken before each open, not after it fails: a carrier
	// published while an attempt was failing on the one it replaced (the
	// Host publishes and closes the old carrier before the Caller's Commit
	// returns) must skip the backoff, not wait on the next carrier's
	// channel (spec §12 glitch budget).
	var changed <-chan struct{}
	for attempt := 0; ; attempt++ {
		wait := proxyBackoff[min(attempt, len(proxyBackoff)-1)]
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
		changed = carrierChanged()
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
	rttMs := p.carrierRTTMs()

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
	var seedSeq uint64
	if streaming {
		p.remoteStream, p.awaitLive = true, true
		if rttMs > 0 && p.pacer != nil {
			seedSeq = p.pacer.TakePiggyback()
		}
	}
	p.laneMu.Unlock()
	if streaming {
		if raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: true, StreamGen: hello.StreamGen}); err == nil {
			_, _ = lane.Input.Write(raw)
		}
		if rttMs > 0 {
			if raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "credit", Seq: seedSeq, RTTMs: rttMs, StreamGen: hello.StreamGen}); err == nil {
				_, _ = lane.Input.Write(raw)
			}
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
	var covered []chan AckMessage
	if ack.EchoNonce == 0 && ack.ID != 0 {
		// Cumulative continuous acks (spec §14): the Host acks inputs in
		// order and every failure at once, so an ack for id X means every
		// earlier MOVE or scroll still owed on this lane succeeded.
		ackGen, _ := ParseStreamGen(ack.StreamGen)
		for k, w := range p.waits {
			if w.continuous && k < ack.ID && (ack.StreamGen == "" || w.gen == ackGen) {
				delete(p.waits, k)
				covered = append(covered, w.ch)
			}
		}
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
	for _, c := range covered {
		select {
		case c <- AckMessage{OK: true, StreamGen: ack.StreamGen}:
		default:
		}
	}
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
		prevAt := time.Time{}
		if videoStream {
			p.laneMu.Lock()
			if p.lane == lane {
				prevAt, p.lastRecordAt = p.lastRecordAt, p.nowFn()
			}
			p.laneMu.Unlock()
		}
		switch rec.Type {
		case RecordHello:
			h, herr := DecodeHelloRecord(rec.Body)
			if herr != nil {
				closeProxyLaneIf(p, lane, &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "invalid midstream remote screen hello"})
				return
			}
			p.laneMu.Lock()
			current := p.lane == lane
			var verr error
			if current {
				verr = ValidateMidstreamHello(p.hello, h, false)
				if verr == nil {
					p.hello = h
				}
			}
			p.laneMu.Unlock()
			if !current {
				return
			}
			if verr != nil {
				closeProxyLaneIf(p, lane, &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "invalid midstream remote screen hello transition"})
				return
			}
			if videoStream {
				fanoutProxyStreamRecord(p, rec, 0, false)
			}

		case RecordVideo:
			if !videoStream {
				continue
			}
			vf, derr := DecodeVideoRecord(rec.Body)
			if derr != nil {
				closeProxyLaneIf(p, lane, &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "malformed remote screen video record"})
				return
			}
			p.laneMu.Lock()
			current := p.lane == lane
			curEpoch := p.hello.Epoch
			p.laneMu.Unlock()
			if !current {
				return
			}
			if vf.Epoch > curEpoch {
				closeProxyLaneIf(p, lane, &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "remote screen video epoch exceeds accepted hello epoch"})
				return
			}
			if vf.Epoch < curEpoch {
				// Drop stale-epoch video without updating rxSeq or forwarding (spec §6, S2-6).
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
			p.laneMu.Lock()
			if p.lane == lane {
				p.rxSeq = max(p.rxSeq, vf.Seq)
				p.lastVideoAt = p.nowFn()
				if vf.Flags&FlagVideoKeyFrame != 0 && !prevAt.IsZero() {
					p.keySerials[p.keySerialN%proxyKeySerialSamples] = p.lastVideoAt.Sub(prevAt)
					p.keySerialN++
				}
			}
			p.laneMu.Unlock()
			delivered, dropped, skipped := fanoutProxyStreamRecord(p, rec, vf.Seq, (vf.Flags&FlagVideoKeyFrame) != 0)
			if skipped && !dropped {
				noteProxyConsumed(p)
			}
			if dropped {
				go tryProxyResync(p, lane)
				noteProxyConsumed(p)
			}
			if delivered {
				isKey := (vf.Flags & FlagVideoKeyFrame) != 0
				live := false
				p.laneMu.Lock()
				if p.lane == lane && p.remoteStream {
					if isKey && p.awaitLive {
						p.awaitLive, live = false, true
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

// fanoutProxyStreamRecord queues rec for every streaming local connection.
// A video frame that does not fit a connection's queue (<= 8 records)
// evicts that connection's queued video; a keyframe then takes its place
// (the jump to the freshest IDR), a delta is dropped, and the connection
// skips deltas until the next keyframe. Every frame dropped for a
// connection counts as consumed by it (spec §12). seq and key describe a
// video rec.
func fanoutProxyStreamRecord(p *RemoteProxy, rec RawRecord, seq uint64, key bool) (delivered, dropped, skipped bool) {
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
		if l.awaitKey && !key {
			l.dropForLocked(seq)
			skipped = true
			continue
		}
		if l.offerVideo(rec) {
			if l.offered <= l.consumed {
				l.progressAt = p.nowFn()
			}
			l.offered, l.awaitKey = max(l.offered, seq), false
			delivered = true
			continue
		}
		evictQueuedVideo(l.out)
		l.markStalledLocked()
		dropped = true
		if key {
			select {
			case l.out <- rec:
				// The keyframe is queued: only what came before it was
				// discarded, and it stays outstanding until consumed.
				l.offered = max(l.offered, seq)
				l.discardLocked(seq - 1)
				l.awaitKey = false
				delivered = true
				continue
			default:
			}
		}
		l.dropForLocked(seq)
	}
	p.muxMu.Unlock()
	return delivered, dropped, skipped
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
	p.waits[key] = proxyWait{ch: ch, gen: gen, at: p.nowFn(), discrete: ctrl == nil && discreteInput(in), continuous: ctrl == nil && ContinuousInput(in)}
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
		msg.CreditSeq = 0 // only the issuer's own piggyback crosses the WAN
		p.laneMu.Lock()
		if p.pacer != nil {
			msg.CreditSeq = p.pacer.TakePiggyback()
		}
		p.laneMu.Unlock()
		raw, err = encodeJSONRecordBytes(RecordInput, msg)
	}
	if err == nil {
		_, err = lane.Input.Write(raw)
	}
	if err == nil && ctrl == nil {
		tunnel.NoteInputActivity(lane.Input) // paces direct QUIC bulk (spec §12)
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

// push appends it in arrival order. A touch move supersedes the pending
// move of the same (pointer_id, epoch, gen) when only moves of other
// pointers lie between them, and a scroll absorbs the pending scroll past
// moves: no discrete event or echo is ever crossed. A run of moves ahead of
// a discrete event is thus at most one move per pointer, each of which the
// relay pacer spaces 50 ms apart (spec §14, codex-02 S3).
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
					if isProxyMove(prev) && prev.in.PointerID == it.in.PointerID {
						if prev.in.Epoch == it.in.Epoch && prev.gen == it.gen {
							q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
						}
						break
					}
					if !isProxyMove(prev) {
						break // never cross a scroll, a discrete event or an echo
					}
				}
			}
			if it.kind == proxyItemInput && it.in.Op == "scroll" {
				// A scroll absorbs the newest pending scroll of the same
				// (epoch, gen): relay paces scrolls to <= 20 Hz (spec §14).
				for j := len(q.items) - 1; j >= 0; j-- {
					prev := q.items[j]
					if prev.kind == proxyItemCoalesced {
						continue
					}
					if prev.kind == proxyItemInput && prev.in.Op == "scroll" {
						if prev.in.Epoch == it.in.Epoch && prev.gen == it.gen {
							it.in.HScroll = max(-16, min(16, it.in.HScroll+prev.in.HScroll))
							it.in.VScroll = max(-16, min(16, it.in.VScroll+prev.in.VScroll))
							q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
						}
						break
					}
					if !isProxyContinuous(prev) {
						break
					}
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

// proxyRelayContinuousGap paces MOVE and scroll on relay to <= 20 Hz (spec
// §14); later moves of the same pointer coalesce into the held one.
const proxyRelayContinuousGap = 50 * time.Millisecond

// isProxyContinuous reports a pending MOVE or scroll.
func isProxyContinuous(it proxyItem) bool {
	return it.kind == proxyItemInput && ContinuousInput(&it.in)
}

// isProxyUrgent reports a queued discrete input or echo (never a coalesced
// move tombstone or continuous MOVE/scroll).
func isProxyUrgent(it proxyItem) bool {
	switch it.kind {
	case proxyItemEcho:
		return true
	case proxyItemInput:
		return !ContinuousInput(&it.in)
	default:
		return false
	}
}

func hasProxyUrgentBehind(items []proxyItem) bool {
	return slices.ContainsFunc(items, isProxyUrgent)
}

// proxyPacer is the relay lane's one continuous-input clock (spec §14):
// every local connection's sender claims its MOVE/SCROLL slot from it, so
// the carrier carries <= 20 Hz of continuous input in aggregate.
type proxyPacer struct {
	mu      sync.Mutex
	last    time.Time
	onClaim func(time.Time) // tests: every slot taken, under mu
}

// claim takes the next continuous slot at now (zero) or reports how long
// until it is free. When urgent is true (a discrete input or echo is queued
// behind the held continuous item), early-release may borrow at most one
// proxyRelayContinuousGap slot of burst debt (advancing pc.last by
// proxyRelayContinuousGap only while pc.last.Sub(now) <= proxyRelayContinuousGap
// after the advance), so human drag -> touch up flushes in 0 ms while tight
// move/discrete loops still strictly obey the <= 20 Hz bound (docs/screen-wire.md
// §4.4, spec §14).
func (pc *proxyPacer) claim(now time.Time, urgent bool) time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.last.IsZero() {
		pc.last = now
		if pc.onClaim != nil {
			pc.onClaim(now)
		}
		return 0
	}
	next := pc.last.Add(proxyRelayContinuousGap)
	if !now.Before(next) {
		pc.last = now
		if pc.onClaim != nil {
			pc.onClaim(now)
		}
		return 0
	}
	if urgent {
		if debt := next.Sub(now); debt <= proxyRelayContinuousGap {
			pc.last = next
			if pc.onClaim != nil {
				pc.onClaim(now)
			}
			return 0
		}
		return pc.last.Sub(now)
	}
	return next.Sub(now)
}

// popPaced is pop, except that with a pacer (relay) a MOVE or scroll at the
// head goes out once it claims the pacer's slot (releasing immediately by
// borrowing at most one slot when a discrete input or echo stands behind it).
// Eligibility is rechecked on every wake, including a discrete arrival behind
// a waiting continuous item or an arrival at an empty queue.
func (q *proxyInputQueue) popPaced(ctx context.Context, pacer *proxyPacer, now func() time.Time) (proxyItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) == 0 {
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
			continue
		}
		if pacer != nil && isProxyContinuous(q.items[0]) {
			urgent := hasProxyUrgentBehind(q.items[1:])
			if wait := pacer.claim(now(), urgent); wait > 0 {
				q.mu.Unlock()
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-q.wake:
				case <-ctx.Done():
					t.Stop()
					return proxyItem{}, false
				}
				t.Stop()
				continue
			}
		}
		it := q.items[0]
		q.items[0] = proxyItem{}
		q.items = q.items[1:]
		q.mu.Unlock()
		signalProxyQueue(q.space)
		return it, true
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
		var pacer *proxyPacer
		if lane, _ := p.currentLane(); lane != nil && lane.IsRelay() {
			pacer = &p.relayPacer
		}
		it, ok := q.popPaced(p.ctx, pacer, p.nowFn)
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
	// Register the local connection and start its writer BEFORE waiting on the
	// first remote Hello so pre-Hello cold-boot status records (`state: "booting"`,
	// `boot_phase`) reach connected screenui viewers immediately (spec §6, S2-7).
	l := newProxyLocal(conn)
	connCtx, connCancel := context.WithCancel(p.ctx)
	defer connCancel()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		runProxyLocalWriter(p, l, connCtx, connCancel)
	}()
	p.laneMu.Lock()
	preBootPhase := ""
	if !p.hasHello && p.bootPhase != "" {
		preBootPhase = p.bootPhase
	}
	p.laneMu.Unlock()
	p.muxMu.Lock()
	p.locals[l] = struct{}{}
	if preBootPhase != "" {
		if raw, merr := json.Marshal(StatusMessage{State: StatusBooting, BootPhase: preBootPhase}); merr == nil {
			l.enqueueLocked(RawRecord{Type: RecordStatus, Body: raw})
		}
	}
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		delete(p.locals, l)
		delete(p.streamSubs, l)
		p.muxMu.Unlock()
		connCancel()
		<-writerDone
	}()

	hello, err := awaitFirstLane(p, connCtx)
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
		p.muxMu.Lock()
		delete(p.locals, l)
		p.muxMu.Unlock()
		connCancel()
		<-writerDone
		_ = WriteJSONRecord(conn, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		return
	}
	gen, _ := ParseStreamGen(hello.StreamGen)
	l.mu.Lock()
	l.epoch, l.gen = hello.Epoch, gen
	l.mu.Unlock()
	helloRaw, _ := json.Marshal(hello)
	p.muxMu.Lock()
	l.enqueueLocked(RawRecord{Type: RecordHello, Body: helloRaw})
	if suspended {
		if raw, merr := json.Marshal(StatusMessage{State: StatusReconnecting, Path: p.linkPath(), Reason: StatusReasonLaneLost}); merr == nil {
			l.enqueueLocked(RawRecord{Type: RecordStatus, Body: raw})
		}
	}
	p.muxMu.Unlock()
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
				rttMs := p.carrierRTTMs()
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
				if _, already := p.streamSubs[l]; !already {
					// What streamed before this connection joined is not
					// owed by it.
					l.offered, l.consumed, l.awaitKey, l.progressAt = p.rxSeq, p.rxSeq, false, p.nowFn()
					l.discards, l.reported, l.silent = nil, 0, false
				}
				p.streamSubs[l] = struct{}{}
				p.muxMu.Unlock()
				streaming = true
				curLane := p.lane
				alreadyStreaming := p.remoteStream
				genStr := FormatStreamGen(p.streamGen)
				var seedSeq uint64
				if curLane != nil {
					p.remoteStream = true
					if rttMs > 0 && p.pacer != nil {
						seedSeq = p.pacer.TakePiggyback()
					}
				}
				p.laneMu.Unlock()
				if curLane != nil {
					// While suspended, the reconnect re-streams for every
					// registered watcher; a failed write means the lane is
					// going away and its reader suspends the proxy.
					if rawStream, merr := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: ctrl.Fresh || alreadyStreaming, StreamGen: genStr}); merr == nil {
						_, _ = curLane.Input.Write(rawStream)
					}
					if rttMs > 0 {
						if rawCredit, merr := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "credit", Seq: seedSeq, RTTMs: rttMs, StreamGen: genStr}); merr == nil {
							_, _ = curLane.Input.Write(rawCredit)
						}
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
				if err := handleProxyRemoteShot(p, connCtx, gen, ctrl.Fresh, l); err != nil {
					ae := envelope.As(err)
					writeConnEndErr(&l.writeMu, conn, ae.Code, ae.Message)
					return
				}

			default:
				writeConnAckErr(&l.writeMu, conn, envelope.CodeServiceNotAllowed, "unknown control op "+ctrl.Op)
			}

		case RecordAck:
			// A consumed watermark (spec §12): the highest seq this
			// connection presented or dropped, sent every 2 frames or
			// within 40 ms. It feeds the one WAN credit issuer and is never
			// forwarded on its own.
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) != nil || ack.Seq == 0 {
				continue
			}
			if gen, ok := localGen(ack.StreamGen); !ok || lane == nil || gen != laneGenOf(p, lane) {
				continue
			}
			p.muxMu.Lock()
			if _, ok := p.streamSubs[l]; ok {
				l.noteWatermarkLocked(ack.Seq, p.nowFn())
			}
			p.muxMu.Unlock()
			noteProxyConsumed(p)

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
			if in.CreditSeq > 0 {
				// A piggybacked consumed watermark feeds the same issuer
				// as a standalone one; the WAN input carries the issuer's
				// own piggyback, never this raw value (spec §12).
				if lane != nil && gen == laneGenOf(p, lane) {
					p.muxMu.Lock()
					if _, ok := p.streamSubs[l]; ok {
						l.noteWatermarkLocked(in.CreditSeq, p.nowFn())
					}
					p.muxMu.Unlock()
					noteProxyConsumed(p)
				}
				in.CreditSeq = 0
			}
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
func handleProxyRemoteShot(p *RemoteProxy, ctx context.Context, gen uint64, fresh bool, l *proxyLocal) error {
	writeMu, conn := &l.writeMu, l.conn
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
			syncProxyHello(p, l)
			if err := writeConnRaw(writeMu, conn, rec); err != nil {
				return err
			}
		case ack := <-done:
			for {
				select {
				case rec := <-frames:
					syncProxyHello(p, l)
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

// proxyKeySerialSamples is how many keyframe observations the IDR term
// keeps.
const proxyKeySerialSamples = 4

// KeySerial feeds the glitch budget's IDR term (spec §12): the longest
// observed serialization of the last proxyKeySerialSamples keyframes
// (zero: none yet). One observation is the keyframe's arrival minus the
// previous record's; on a lossy carrier frames arrive in bursts after a
// retransmission and a keyframe can land microseconds after its
// predecessor, so a single sample understates the term. The maximum over
// recent keyframes keeps the prediction conservative.
func (p *RemoteProxy) KeySerial() time.Duration {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	var ks time.Duration
	for i := range min(p.keySerialN, proxyKeySerialSamples) {
		ks = max(ks, p.keySerials[i])
	}
	return ks
}

// Viewing reports whether a local connection is streaming the screen (the
// governor's glitch budget guards only a picture someone watches).
func (p *RemoteProxy) Viewing() bool {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	return len(p.streamSubs) > 0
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
