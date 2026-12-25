package screen

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// DefaultConnectTimeout bounds each phase of the scrcpy connect handshake
	// (dummy byte on #1, connect #2, device meta + codec + session meta on #1).
	DefaultConnectTimeout = 3 * time.Second

	// scrcpy socket #1 retry backoff while scrcpy-server has not bound
	// localabstract:scrcpy_<scid> yet. The cap bounds how long a session can
	// sit idle after the server binds; each failed attempt is one cheap
	// loopback ADB round trip.
	scrcpyDialBackoffMin = 5 * time.Millisecond
	scrcpyDialBackoffMax = 20 * time.Millisecond

	// scrcpyWaitingDial bounds the connection to a server that has been
	// waiting: it answers at once or is gone.
	scrcpyWaitingDial = time.Second
)

// SessionConfig configures one host-managed scrcpy-server v5.0.1 screen session.
type SessionConfig struct {
	Bridge   *adbbridge.HostBridge
	StateDir string
	Rights   Rights
	Path     PathClass
	Encoder  tunnel.ScreenOpenRequest

	// jar is the lease's jar, which outlives the session. A session without
	// one brings its own and removes it.
	jar *deviceJar

	// Optional overrides for deterministic tests.
	Now                 func() time.Time
	ConnectTimeout      time.Duration
	TeardownTimeout     time.Duration
	MaxGOPBytes         int
	InitialCreditWindow int
	// OnAfterJournal, if set in tests, runs right after write-ahead journal
	// persistence and before pushing the jar (for crash-during-upload tests).
	OnAfterJournal func(rec store.ScreenJournalRecord) error
	// OnAfterPush, if set in tests, runs right after push+read-back and before
	// launching the wrapper.
	OnAfterPush func(rec store.ScreenJournalRecord) error
	// DeferDeviceCleanup makes a failed startup close its device streams
	// synchronously but hand the device verification and journal to the
	// HostBridge's deferred cleanup (joined before slot reuse), so an Owner
	// Stop during startup never waits on device housekeeping. Standalone
	// sessions leave it false and clean up synchronously.
	DeferDeviceCleanup bool
}

type subscriberEvent struct {
	hello *HelloMessage
	video *VideoFrame
	end   *EndMessage
	at    time.Time // when a live video frame was queued (age pressure)
	// jumped marks a keyframe that replaces frames nobody will send: what was
	// sent before it is worth nothing any more either.
	jumped bool
}

// Subscriber receives framed device-slot-screen/1 events from a Session: an
// evictable host video queue (QueueFrames, HostQueueBytes) decoupled
// from the RTT-sized wire credit window, which is charged only when a frame
// is popped for the wire (v0.9.0 spec §12).
type Subscriber struct {
	id         uint64
	session    *Session
	shotOnly   bool
	freshEpoch uint32 // >0 when waiting for a fresh epoch before completing shot

	credits *CreditWindow

	mu               sync.Mutex
	closed           bool
	awaitingKeyframe bool
	minEpoch         uint32
	queue            []subscriberEvent // evictable host queue (QueueFrames / HostQueueBytes of live video)
	notify           chan struct{}
	droppedCount     uint64
	jumps            uint64 // IDR jumps: queued video evicted in favor of a fresher keyframe
	jumped           bool   // video was dropped since the last keyframe was popped
	// resetOwed: the queue overflowed while a keyframe was still in flight
	// (sent, not credited). The RESET_VIDEO waits for its credit, so a
	// bottleneck carries one keyframe at a time instead of a reset loop
	// (spec §12: one bounded keyframe serialization).
	resetOwed bool
	lag       lagMeter
}

// Events returns a channel signaled whenever events are queued or closed.
func (sub *Subscriber) Events() <-chan struct{} { return sub.notify }

// NextEvent pops the next queued event, or returns (zero, false) when closed.
// A live video frame is popped only while the wire credit window has room,
// and is charged to it on pop (the lane's one writer sends it next), so
// frames evicted from the host queue never leak credits. Control events
// queued behind a frame wait with it (order is kept).
func (sub *Subscriber) NextEvent(ctx context.Context) (subscriberEvent, bool) {
	for {
		sub.mu.Lock()
		if len(sub.queue) > 0 {
			ev := sub.queue[0]
			if ev.video != nil && ev.video.Flags&FlagVideoKeyFrame != 0 && sub.jumped && !sub.credits.KeyInFlight() {
				// The keyframe replaces what is still in flight, which will
				// never be credited.
				sub.jumped, ev.jumped = false, true
				sub.credits.Abandon()
			}
			if ev.video != nil && !ev.jumped && !sub.shotOnly && !sub.closed && !sub.credits.CanSend() {
				sub.mu.Unlock()
				select {
				case <-sub.notify:
				case <-ctx.Done():
					return subscriberEvent{}, false
				}
				continue
			}
			sub.queue = sub.queue[1:]
			if ev.video != nil {
				if ev.video.Flags&FlagVideoKeyFrame != 0 {
					sub.credits.OnSendKey(ev.video.Seq)
				} else {
					sub.credits.OnSend(ev.video.Seq)
				}
				if !ev.at.IsZero() { // of a replay nothing says how long it waited
					now := sub.now()
					sub.lag.left(now, now.Sub(ev.at), ev.video.Flags&FlagVideoKeyFrame != 0)
				}
			}
			sub.mu.Unlock()
			return ev, true
		}
		if sub.closed {
			sub.mu.Unlock()
			return subscriberEvent{}, false
		}
		sub.mu.Unlock()

		select {
		case <-sub.notify:
		case <-ctx.Done():
			return subscriberEvent{}, false
		}
	}
}

func (sub *Subscriber) next(ctx context.Context) (subscriberEvent, bool) { return sub.NextEvent(ctx) }

func (sub *Subscriber) keyWaits() bool {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.lastKeyLocked() >= 0
}

// now is the clock that dates the queued frames.
func (sub *Subscriber) now() time.Time {
	if sub.session == nil {
		return time.Now()
	}
	return sub.session.nowFn()
}

func (sub *Subscriber) behind() time.Duration {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.lag.behind()
}

func (sub *Subscriber) forgive() {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	sub.lag.lag, sub.lag.overflows = 0, 0
}

// lost drops what is queued before the freshest keyframe, or asks for one.
func (sub *Subscriber) lost() {
	sub.mu.Lock()
	reset := false
	if !sub.closed && !sub.evictBeforeLastKeyLocked() {
		sub.queue = dropQueuedVideo(sub.queue, &sub.droppedCount)
		sub.awaitingKeyframe, reset = true, true
	}
	sub.jumped = true
	sub.mu.Unlock()
	if reset {
		sub.session.requestResetVideo()
	}
	sub.wake()
}

func (sub *Subscriber) wake() {
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// OnCredit advances this subscriber's cumulative video credit window and
// wakes a writer waiting for credit.
func (sub *Subscriber) OnCredit(seq uint64) {
	advanced := sub.credits.OnCredit(seq)
	sub.mu.Lock()
	sub.lag.credited = sub.lag.credited || advanced
	reset := sub.resetOwed && !sub.closed && sub.awaitingKeyframe && !sub.credits.KeyInFlight()
	if reset || !sub.awaitingKeyframe {
		sub.resetOwed = false
	}
	sub.mu.Unlock()
	if reset && sub.session != nil {
		sub.session.requestResetVideo()
	}
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// SetCadence sizes this subscriber's credit window for the credit issuer
// cadence of its lane (spec §12: 80 ms on QUIC, 250 ms on relay).
func (sub *Subscriber) SetCadence(cadence time.Duration) {
	sub.credits.SetCadence(cadence, sub.session == nil || sub.session.cfg.InitialCreditWindow <= 0)
}

// Jumps returns how many times queued video was evicted in favor of a
// fresher keyframe.
func (sub *Subscriber) Jumps() uint64 {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.jumps
}

// queuedVideoLocked counts the live video frames and bytes queued, and the
// queue time of the oldest one.
func (sub *Subscriber) queuedVideoLocked() (frames, bytes int, oldest time.Time) {
	for _, ev := range sub.queue {
		if ev.video == nil || ev.at.IsZero() {
			// A cached-GOP replay frame (queued with no live time) is
			// bounded by maxReplayFrames and its own credit, not by the
			// live queue.
			continue
		}
		if frames == 0 {
			oldest = ev.at
		}
		frames++
		bytes += len(ev.video.AnnexB)
	}
	return frames, bytes, oldest
}

// headKeyBytesLocked is the size of an oversized keyframe (larger than
// HostQueueBytes alone) at the head of the live queue, else 0: the byte
// cap then bounds the video queued behind it, so a valid IDR over 512 KiB
// reaches the wire instead of being evicted by its own first delta into a
// reset loop. The queue then holds at most that one keyframe (scrcpy caps a
// frame at 8 MiB) plus HostQueueBytes of video; every keyframe that fits
// the cap counts against it like any frame (codex-02 S8 round 2).
func (sub *Subscriber) headKeyBytesLocked() int {
	for _, ev := range sub.queue {
		if ev.video == nil || ev.at.IsZero() {
			continue
		}
		if ev.video.Flags&FlagVideoKeyFrame != 0 && len(ev.video.AnnexB) > HostQueueBytes {
			return len(ev.video.AnnexB)
		}
		return 0
	}
	return 0
}

// admitLiveLocked queues one live frame under the host queue bounds (spec
// §12). A keyframe arriving under pressure (the queue full, or its oldest
// frame queued HostQueueAgePressure ago) evicts every queued frame before
// it: the IDR jump. A delta that does not fit first evicts the frames
// before the freshest queued keyframe; if there is none, or it still does
// not fit, every queued frame is dropped and the subscriber waits for the
// next keyframe. needReset asks for a rate-limited RESET_VIDEO.
func (sub *Subscriber) admitLiveLocked(vf *VideoFrame, now time.Time) (needReset bool) {
	frames, bytes, oldest := sub.queuedVideoLocked()
	bytes -= sub.headKeyBytesLocked()
	key := vf.Flags&FlagVideoKeyFrame != 0
	// Contiguous deltas are allowed through one bounded keyframe
	// serialization (spec §12): while a sent keyframe is still uncredited,
	// the deltas behind it may exceed QueueFrames up to the busy
	// bound's video (SerializationFrames) and the byte cap. Once it is
	// credited QueueFrames applies again: a backlog that no longer
	// fits jumps to the next keyframe rather than draining seconds of
	// stale deltas (B2: lower glass latency on a saturated link).
	queueCap := sub.credits.QueueFrames()
	frameCap := queueCap
	if !key && sub.credits.KeyInFlight() {
		frameCap = sub.credits.SerializationFrames()
	}
	fits := frames+1 <= frameCap && bytes+len(vf.AnnexB) <= HostQueueBytes
	switch {
	case key && frames > 0 && (!fits || now.Sub(oldest) >= HostQueueAgePressure):
		sub.queue = dropQueuedVideo(sub.queue, &sub.droppedCount)
		sub.jumps++
		sub.jumped = true
	case !key && !fits:
		if sub.evictBeforeLastKeyLocked() {
			frames, bytes, _ = sub.queuedVideoLocked()
			bytes -= sub.headKeyBytesLocked()
			if frames+1 <= queueCap && bytes+len(vf.AnnexB) <= HostQueueBytes {
				break
			}
		}
		sub.queue = dropQueuedVideo(sub.queue, &sub.droppedCount)
		sub.droppedCount++
		sub.awaitingKeyframe, sub.jumped = true, true
		sub.lag.overflow()
		return true
	}
	sub.queue = append(sub.queue, subscriberEvent{video: vf, at: now})
	return false
}

// evictBeforeLastKeyLocked drops the queued video before the freshest
// queued keyframe (keeping control events), reporting whether it found one.
func (sub *Subscriber) evictBeforeLastKeyLocked() bool {
	last := sub.lastKeyLocked()
	if last <= 0 {
		return last == 0
	}
	kept := make([]subscriberEvent, 0, len(sub.queue))
	for i, ev := range sub.queue {
		if i < last && ev.video != nil {
			sub.droppedCount++
			continue
		}
		kept = append(kept, ev)
	}
	sub.queue = kept
	sub.jumps++
	sub.jumped = true
	return true
}

// lastKeyLocked is the index of the freshest queued keyframe, or -1.
func (sub *Subscriber) lastKeyLocked() int {
	for i := len(sub.queue) - 1; i >= 0; i-- {
		if v := sub.queue[i].video; v != nil && v.Flags&FlagVideoKeyFrame != 0 {
			return i
		}
	}
	return -1
}

// UpdateRTT updates this subscriber's RTT-sized credit window and wakes any
// writer waiting for credit room.
func (sub *Subscriber) UpdateRTT(rtt time.Duration) {
	sub.credits.UpdateRTT(rtt)
	sub.wake()
}

// DroppedFrames returns the number of frames dropped due to credit/queue pressure.
func (sub *Subscriber) DroppedFrames() uint64 {
	sub.mu.Lock()
	defer sub.mu.Unlock()
	return sub.droppedCount
}

func (sub *Subscriber) enqueueControl(ev subscriberEvent) {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	sub.queue = append(sub.queue, ev)
	sub.mu.Unlock()
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

func (sub *Subscriber) closeWithEnd(end *EndMessage) {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	if end != nil {
		sub.queue = append(sub.queue, subscriberEvent{end: end})
	}
	sub.closed = true
	sub.mu.Unlock()
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// Session is one host-managed scrcpy-server v5.0.1 session bound to one
// HostBridge lease generation (v0.5.0 spec §3.2).
type Session struct {
	cfg     SessionConfig
	bridge  *adbbridge.HostBridge
	meta    adbbridge.LeaseMeta
	rights  Rights
	encoder EncoderOptions
	scid    uint32
	scidHex string
	jar     *deviceJar
	ownJar  bool // its journal entry is the session's too
	journal store.ScreenJournalRecord
	nowFn   func() time.Time

	deviceName string

	launchedAt    time.Time
	absent        bool // nobody answered connect: the server died while it waited, or never listened
	wrapperStream io.ReadWriteCloser
	wrapperOutput chan struct{} // signalled (non-blocking) on every wrapper stdout line
	videoStream   io.ReadWriteCloser
	controlStream io.ReadWriteCloser
	ctrlWriter    *ControlWriter

	unregBarrier func()

	mu             sync.Mutex
	gop            *GOPCache
	subs           map[uint64]*Subscriber
	nextSubID      uint64
	lastResetVideo time.Time
	resetTimer     *time.Timer
	resetCount     uint64
	barrierClosed  bool
	endCode        envelope.Code
	endMsg         string
	lastFrameAt    time.Time
	captureLost    bool     // the device side ended the capture, not a barrier
	lostCause      string   // what the audit says of it
	serverLog      []string // last scrcpy-server output lines (Host-local)

	inputMu       sync.Mutex
	inputDraining bool

	done        chan struct{}
	barrierDone chan struct{}
	pumpDone    chan struct{}
	firstKey    chan struct{} // closed with the first keyframe
	wrapperDone chan struct{}
	closeOnce   sync.Once
	cleanOnce   sync.Once
	cleanErr    error
	closed      atomic.Bool

	// streamGen is the stream generation of every Hello: 1 for a local
	// session, the number of the capture for a lease's HostScreen.
	streamGen atomic.Uint64
}

// StreamGen returns the current attachment generation.
func (s *Session) StreamGen() uint64 { return s.streamGen.Load() }

func (s *Session) setStreamGen(g uint64) { s.streamGen.Store(g) }

// StartSession launches a verified scrcpy-server v5.0.1 session for cfg.Bridge
// following every step of v0.5.0 spec §3.2:
//  1. Admission (active lease, valid rights, clamped encoder options, not cleanup_pending).
//  2. Write-ahead journal persisted before any device side effect.
//  3. Embedded jar SHA-256 verification -> sync: push -> sync: read-back verification.
//  4. Host-built shell: wrapper launch holding stdin open.
//  5. Exact connect order: #1 -> dummy byte (3s) -> #2 -> device meta + h264 + session meta on #1 (3s).
//  6. Video pump + epoch/config/GOP cache + control single-writer.
func StartSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	s, err := launchSession(ctx, cfg)
	if err != nil {
		if s != nil {
			s.abort(err)
		}
		return nil, err
	}
	if err := s.connect(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// launchSession runs steps 1-4: a server that listens, or is about to, and
// has no encoder until connect. Until then it ends with abort. So does a session
// that comes with an error: its server may run all the same.
func launchSession(ctx context.Context, cfg SessionConfig) (*Session, error) {
	if cfg.Bridge == nil {
		return nil, envelope.New(envelope.CodeInternal, "screen session requires a HostBridge")
	}
	if !ValidRights(cfg.Rights) {
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "invalid or missing screen rights %q", cfg.Rights)
	}
	if err := cfg.Bridge.CheckActive(); err != nil {
		return nil, err
	}
	if cfg.Bridge.CleanupPending() {
		return nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", cfg.Bridge.LeaseInfo().Serial)
	}
	meta := cfg.Bridge.LeaseInfo()

	// Refuse new screen sessions if cleanup_pending or unreconciled screen
	// journals exist for this serial (v0.5.0 spec §3.2 step 9).
	if cfg.StateDir != "" {
		markers, err := store.ReadCleanupPending(cfg.StateDir)
		if err != nil {
			return nil, err
		}
		if rec, parked := markers[meta.Serial]; parked {
			return nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", meta.Serial, rec.Detail)
		}
		existingJournals, err := store.ReadScreenJournalsForSerial(cfg.StateDir, meta.Serial)
		if err != nil {
			return nil, err
		}
		stale := 0
		for _, rec := range existingJournals {
			// The owner of a lease's jar knows what else of its lease runs.
			if cfg.jar == nil || rec.LeaseID != meta.LeaseID || rec.Fence != meta.Fence {
				stale++
			}
		}
		if stale > 0 {
			return nil, envelope.New(
				envelope.CodeCleanupPending,
				"slot %s has %d unreconciled screen journal(s); reconcile or unpark before starting a new screen session",
				meta.Serial, stale,
			)
		}
	}

	pathClass := cfg.Path
	if pathClass == "" {
		pathClass = PathDirect
	}
	enc, err := ResolveEncoderOptions(pathClass, cfg.Encoder)
	if err != nil {
		return nil, err
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	teardownTimeout := cfg.TeardownTimeout
	if teardownTimeout <= 0 {
		teardownTimeout = DefaultTeardownTimeout
	}
	cfg.TeardownTimeout = teardownTimeout

	scid, err := randomSCID()
	if err != nil {
		return nil, err
	}
	scidHex := fmt.Sprintf("%08x", scid)
	jar, ownJar := cfg.jar, cfg.jar == nil
	if ownJar {
		jar = newDeviceJar(cfg.Bridge, cfg.StateDir, scidHex, nowFn, teardownTimeout)
	}
	started := false // cleanDevice releases the jar
	if !ownJar {
		if err := jar.acquire(); err != nil {
			return nil, err
		}
		defer func() {
			if !started {
				jar.release()
			}
		}()
	}
	journal := store.ScreenJournalRecord{
		LeaseID:   meta.LeaseID,
		Fence:     meta.Fence,
		SCID:      scidHex,
		JarPath:   jar.path(),
		StartedAt: nowFn().UTC().Format(time.RFC3339),
	}

	// Step 2: write-ahead journal BEFORE any device side effect.
	if err := jar.record(); err != nil {
		return nil, err
	}
	if !ownJar && cfg.StateDir != "" {
		if err := store.RecordScreenJournal(cfg.StateDir, meta.Serial, journal); err != nil {
			return nil, err
		}
	}
	if cfg.OnAfterJournal != nil {
		if err := cfg.OnAfterJournal(journal); err != nil {
			return nil, err
		}
	}

	s := &Session{
		cfg:         cfg,
		bridge:      cfg.Bridge,
		meta:        meta,
		rights:      cfg.Rights,
		encoder:     enc,
		scid:        scid,
		scidHex:     scidHex,
		jar:         jar,
		ownJar:      ownJar,
		journal:     journal,
		nowFn:       nowFn,
		subs:        map[uint64]*Subscriber{},
		done:        make(chan struct{}),
		barrierDone: make(chan struct{}),
		pumpDone:    make(chan struct{}),
		firstKey:    make(chan struct{}),

		wrapperOutput: make(chan struct{}, 1),
	}
	s.streamGen.Store(1)

	failed := func(cause error) (*Session, error) {
		started = true
		return s, cause
	}

	// Step 3: the jar on the device is the pinned one, by size + SHA-256.
	if err := jar.verified(ctx); err != nil {
		if ownJar && jar.touched() {
			return failed(err)
		}
		// No server ran, and no byte of a jar of its own reached the device:
		// retire the write-ahead journal cleanly without falsely parking
		// cleanup_pending. A lease's jar is its owner's to remove.
		if jar.touched() && ctx.Err() == nil {
			s.auditStartFailure(err)
		}
		if jerr := retireOrPark(s.bridge, cfg.StateDir, nowFn, journal); jerr != nil {
			return nil, jerr
		}
		return nil, err
	}
	if cfg.OnAfterPush != nil {
		if err := cfg.OnAfterPush(journal); err != nil {
			return failed(err)
		}
	}

	// Step 4: launch host-built shell: wrapper holding stdin open.
	wrapperCmd, err := BuildLaunchWrapperCommandForPath(pathClass, jar.path(), scidHex, enc)
	if err != nil {
		return failed(err)
	}
	wrapperStream, err := cfg.Bridge.OpenHostShell(ctx, wrapperCmd)
	if err != nil {
		return failed(classifyScreenDeviceError("launch scrcpy-server wrapper", err))
	}
	s.wrapperStream = wrapperStream
	s.launchedAt = time.Now()
	s.wrapperDone = make(chan struct{})
	go s.watchWrapperOutput(wrapperStream, s.wrapperDone)
	started = true
	return s, nil
}

// connect runs steps 5-6 on a launched server, whose encoder starts with it.
// When it fails, the session is over and its cleanup has begun.
func (s *Session) connect(ctx context.Context) error {
	fail := func(err error, format string) error {
		cause := envelope.New(envelope.CodeInternal, format, err)
		s.abort(cause)
		return cause
	}
	connectTimeout := s.cfg.ConnectTimeout

	// Step 5: exact connect order (spec §3.2 step 5):
	//  a) Connect #1 (video) to localabstract:scrcpy_<scid> with retry while server binds.
	videoStream, err := s.dialScrcpyWithRetry(ctx, connectTimeout)
	if err != nil {
		s.absent = true
		return fail(err, "connect scrcpy video socket #1: %v")
	}
	s.videoStream = videoStream

	//  b) Read exact 1-byte dummy byte on #1 (bounded at 3 s).
	if err := runWithTimeout(ctx, connectTimeout, func() { _ = videoStream.Close() }, func() error {
		return ReadScrcpyDummyByte(videoStream)
	}); err != nil {
		s.absent = true
		return fail(err, "scrcpy video socket #1 dummy byte failed: %v")
	}

	//  c) Connect #2 (control) immediately.
	ctrlCtx, ctrlCancel := context.WithTimeout(ctx, connectTimeout)
	controlStream, err := s.bridge.OpenScrcpySocket(ctrlCtx, s.scid)
	ctrlCancel()
	if err != nil {
		return fail(err, "connect scrcpy control socket #2: %v")
	}
	s.controlStream = controlStream

	//  d) Within 3 s, read and validate v5 device meta + h264 codec header + initial session meta on #1.
	var (
		devName      string
		initW, initH uint32
	)
	if err := runWithTimeout(ctx, connectTimeout, func() { _ = videoStream.Close() }, func() error {
		var serr error
		devName, initW, initH, serr = ReadScrcpyVideoStartup(videoStream)
		return serr
	}); err != nil {
		return fail(err, "scrcpy v5 video header validation failed: %v")
	}

	s.deviceName = devName
	s.gop = NewGOPCache(initW, initH, s.cfg.MaxGOPBytes)
	s.ctrlWriter = NewControlWriter(controlStream)

	// Register synchronous Phase-1 revocation barrier hook on HostBridge so
	// Revoke closes media/input lanes and guarantees zero newly admitted host
	// writes after the barrier returns (v0.5.0 spec §3.2 step 9).
	s.unregBarrier = s.bridge.RegisterBarrierHook(func() {
		s.RevokeDataBarrier(envelope.CodePreempted, "lease revoked")
	})

	go drainDeviceMessages(controlStream)
	go s.pumpVideo()
	go s.watchBridgeDone()
	return nil
}

// serverArgs is what a server of c is launched with, apart from its name.
func (c SessionConfig) serverArgs() string {
	path := c.Path
	if path == "" {
		path = PathDirect
	}
	enc, err := ResolveEncoderOptions(path, c.Encoder)
	if err != nil {
		return ""
	}
	return FormatFixedServerArgsForPath(path, "", enc)
}

// abort ends a session that never began to serve.
func (s *Session) abort(cause error) {
	if !s.cfg.DeferDeviceCleanup {
		_ = s.cleanDevice()
		s.auditStartFailure(cause)
		return
	}
	s.closeDeviceStreams()
	s.auditStartFailure(cause)
	s.bridge.GoCleanup(func() { _ = s.cleanDevice() })
}

func (s *Session) auditStartFailure(cause error) {
	if cause != nil && s.bridge.CheckActive() == nil {
		s.auditCaptureEnd("start capture: " + cause.Error())
	}
}

func (s *Session) watchWrapperOutput(r io.Reader, exited chan struct{}) {
	defer close(exited)
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		select {
		case s.wrapperOutput <- struct{}{}:
		default:
		}
		line := strings.TrimSpace(sc.Text())
		if pidStr, ok := strings.CutPrefix(line, "DS_SCREEN_PID="); ok {
			if pid, err := strconv.Atoi(strings.TrimSpace(pidStr)); err == nil && pid > 0 {
				if s.cfg.StateDir != "" {
					_ = store.UpdateScreenJournalPID(s.cfg.StateDir, s.meta.Serial, s.meta.LeaseID, s.meta.Fence, s.scidHex, pid)
				}
			}
			continue
		}
		s.noteServerLog(line)
	}
}

// dialScrcpyWithRetry connects socket #1, retrying while scrcpy-server has not
// bound its abstract socket yet. Retries back off from scrcpyDialBackoffMin to
// scrcpyDialBackoffMax. A wrapper stdout line (scrcpy-server logs during
// startup, shortly before it binds) cuts the pending wait to
// scrcpyDialBackoffMin and resets the backoff, so a chatty wrapper can never
// push the retry rate above one attempt per scrcpyDialBackoffMin. The server has
// timeout since its launch to listen: one that has waited for longer and
// refuses is dead.
func (s *Session) dialScrcpyWithRetry(ctx context.Context, timeout time.Duration) (io.ReadWriteCloser, error) {
	deadline := s.launchedAt.Add(timeout)
	var lastErr error
	backoff := scrcpyDialBackoffMin
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 && lastErr != nil {
			return nil, lastErr
		}
		dctx, cancel := context.WithTimeout(ctx, max(remaining, scrcpyWaitingDial))
		conn, err := s.bridge.OpenScrcpySocket(dctx, s.scid)
		cancel()
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if s.bridge.IsRevoked() {
			return nil, err
		}
		// Go >= 1.23 timers never deliver a stale tick after Reset.
		timer.Reset(backoff)
		backoff = min(backoff*2, scrcpyDialBackoffMax)
	wait:
		for {
			select {
			case <-s.wrapperDone:
				return nil, fmt.Errorf("scrcpy-server wrapper exited before listening (%w)", lastErr)
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-s.wrapperOutput:
				timer.Reset(scrcpyDialBackoffMin)
				backoff = scrcpyDialBackoffMin
			case <-timer.C:
				break wait
			}
		}
	}
}

func runWithTimeout(ctx context.Context, timeout time.Duration, onTimeout func(), fn func() error) error {
	done := make(chan error, 1)
	go func() {
		done <- fn()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		if onTimeout != nil {
			onTimeout()
		}
		<-done
		return context.DeadlineExceeded
	case <-ctx.Done():
		if onTimeout != nil {
			onTimeout()
		}
		<-done
		return ctx.Err()
	}
}

func randomSCID() (uint32, error) {
	var b [4]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, envelope.New(envelope.CodeInternal, "generate scrcpy scid: %v", err)
		}
		v := binary.BigEndian.Uint32(b[:]) & 0x7fffffff
		if v != 0 {
			return v, nil
		}
	}
}

func (s *Session) helloFor(epoch, w, h, initCredits uint32) HelloMessage {
	kind := DeviceKindPhysical
	if s.bridge != nil && strings.HasPrefix(s.bridge.LeaseInfo().Serial, "emulator-") {
		kind = DeviceKindEmulator
	}
	return HelloMessage{
		Protocol:       WireProtocol,
		Rights:         s.rights,
		Codec:          CodecH264,
		Platform:       PlatformAndroid,
		DeviceKind:     kind,
		Input:          AndroidInputOps(),
		Epoch:          epoch,
		Width:          w,
		Height:         h,
		DeviceName:     s.deviceName,
		InitialCredits: initCredits,
		StreamGen:      FormatStreamGen(s.streamGen.Load()),
	}
}

// Info returns the current HelloMessage metadata for this session.
func (s *Session) Info() HelloMessage {
	s.mu.Lock()
	epoch, w, h := s.gop.State()
	s.mu.Unlock()
	initCredits := uint32(ComputeCreditWindow(0, CreditCadenceDirect, s.encoder.MaxFPS))
	if s.cfg.InitialCreditWindow > 0 {
		initCredits = uint32(s.cfg.InitialCreditWindow)
	}
	return s.helloFor(epoch, w, h, initCredits)
}

// SCID returns the 8-hex-digit session SCID.
func (s *Session) SCID() string { return s.scidHex }

// JarPath returns the device jar path used by this session.
func (s *Session) JarPath() string { return s.jar.path() }

// Encoder returns the resolved clamped encoder options.
func (s *Session) Encoder() EncoderOptions { return s.encoder }

// ResetVideoCount returns the total number of host RESET_VIDEO messages sent.
func (s *Session) ResetVideoCount() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resetCount
}

// Done is closed once the session's video pump terminates or teardown starts.
func (s *Session) Done() <-chan struct{} { return s.done }

// Subscribe attaches a new video subscriber. When shotOnly is true, the
// subscriber receives the current-epoch cached GOP (or waits for a fresh epoch
// when fresh is true or cache is invalid) and then receives RecordEnd{code:"ok"}.
func (s *Session) Subscribe(shotOnly, fresh bool) (*Subscriber, error) {
	return s.subscribe(shotOnly, fresh, nil)
}

// resubscribe replaces prev's live subscription on the same lane: the new
// subscriber keeps prev's in-flight credit accounting, and a keyframe
// already in flight defers the fresh RESET_VIDEO until it is credited.
func (s *Session) resubscribe(fresh bool, prev *Subscriber) (*Subscriber, error) {
	return s.subscribe(false, fresh, prev)
}

func (s *Session) subscribe(shotOnly, fresh bool, prev *Subscriber) (*Subscriber, error) {
	s.mu.Lock()
	if s.barrierClosed {
		code := s.endCode
		if code == "" {
			code = envelope.CodePreempted
		}
		s.mu.Unlock()
		return nil, envelope.New(code, "screen session is closed")
	}
	s.nextSubID++
	id := s.nextSubID
	initWin := s.cfg.InitialCreditWindow
	if initWin <= 0 {
		initWin = ComputeCreditWindow(0, CreditCadenceDirect, s.encoder.MaxFPS)
	}
	epoch, w, h, snapFrames, snapValid := s.gop.Snapshot()
	hello := s.helloFor(epoch, w, h, uint32(initWin))
	cw := NewCreditWindow(initWin, s.encoder.MaxFPS)
	var lag lagMeter
	if prev != nil {
		cw.inherit(prev.credits)
		lag.lag = prev.behind() // the path is the same
		// A resync never replays the cached GOP: it waits for a fresh IDR.
		snapValid, snapFrames = false, nil
	}
	if s.cfg.InitialCreditWindow <= 0 && !shotOnly && snapValid && len(snapFrames) > 0 && len(snapFrames) <= maxReplayFrames {
		rseqs := make([]uint64, len(snapFrames))
		for i, f := range snapFrames {
			rseqs[i] = f.Seq
		}
		cw.SetReplaySeqs(rseqs)
	}
	sub := &Subscriber{
		id:       id,
		session:  s,
		shotOnly: shotOnly,
		credits:  cw,
		lag:      lag,
		notify:   make(chan struct{}, 1),
	}
	replayCap := sub.credits.Window()
	if s.cfg.InitialCreditWindow <= 0 && !shotOnly && snapValid {
		replayCap = maxReplayFrames
	}

	needReset := false
	now := s.nowFn()

	if shotOnly {
		if !fresh && snapValid {
			// Serve directly from contiguous current-epoch GOP cache!
			sub.enqueueControl(subscriberEvent{hello: &hello})
			for _, f := range snapFrames {
				flags := FlagVideoSnapshot
				if f.KeyFrame {
					flags |= FlagVideoKeyFrame
				}
				ageMs := ageMillis(now, f.CapturedAt)
				vf := VideoFrame{
					Epoch:        f.Epoch,
					Seq:          f.Seq,
					PTS:          f.PTS,
					Flags:        flags,
					CaptureAgeMs: ageMs,
					AnnexB:       f.AnnexB,
				}
				sub.enqueueControl(subscriberEvent{video: &vf})
			}
			sub.closeWithEnd(&EndMessage{Code: "ok"})
			s.mu.Unlock()
			return sub, nil
		}
		// Need a fresh epoch (either --fresh or invalid GOP cache).
		sub.awaitingKeyframe = true
		if fresh {
			sub.freshEpoch = epoch + 1
			sub.minEpoch = epoch + 1
		}
		s.subs[id] = sub
		needReset = true
		s.mu.Unlock()
		if needReset {
			s.requestResetVideo()
		}
		return sub, nil
	}

	// Live stream subscriber.
	sub.enqueueControl(subscriberEvent{hello: &hello})
	if snapValid && len(snapFrames) <= replayCap {
		// Deliver contiguous cached GOP immediately (only when it fits inside
		// the subscriber's credit window; never serve a truncated/gapped GOP).
		for _, f := range snapFrames {
			flags := uint8(0)
			if f.KeyFrame {
				flags |= FlagVideoKeyFrame
			}
			vf := VideoFrame{
				Epoch:        f.Epoch,
				Seq:          f.Seq,
				PTS:          f.PTS,
				Flags:        flags,
				CaptureAgeMs: ageMillis(now, f.CapturedAt),
				AnnexB:       f.AnnexB,
			}
			sub.enqueueControl(subscriberEvent{video: &vf})
		}
		sub.awaitingKeyframe = false
	} else {
		// Cache invalid or larger than subscriber credit window: wait for fresh
		// keyframe (with prepended config) and trigger rate-limited RESET_VIDEO.
		// A capture that has sent nothing yet begins with one by itself.
		sub.awaitingKeyframe = true
		needReset = !s.lastFrameAt.IsZero()
	}
	if needReset && prev != nil && cw.KeyInFlight() {
		sub.resetOwed, needReset = true, false
	}
	s.subs[id] = sub
	s.mu.Unlock()

	if needReset {
		s.requestResetVideo()
	}
	return sub, nil
}

// Unsubscribe detaches sub from the session and releases any pressed inputs
// held by sub's client ID while the generation is still active.
func (s *Session) Unsubscribe(sub *Subscriber) {
	if sub == nil {
		return
	}
	s.mu.Lock()
	delete(s.subs, sub.id)
	barrierClosed := s.barrierClosed
	s.mu.Unlock()
	sub.closeWithEnd(nil)
	if !barrierClosed && s.ctrlWriter != nil {
		s.ctrlWriter.ReleaseClientInputs(sub.id)
	}
}

// retireSubscriber ends sub's stream for a re-request on the same
// connection (a fresh keyframe, a resync). Unlike Unsubscribe it never
// releases the connection's inputs: a held gesture survives it.
func (s *Session) retireSubscriber(sub *Subscriber) {
	if sub == nil {
		return
	}
	s.mu.Lock()
	delete(s.subs, sub.id)
	s.mu.Unlock()
	sub.retire()
}

// retire ends sub for a re-request: video it queued but never sent is
// dropped (a frame of the old subscription never reaches the wire after the
// re-request, and its writer hands off at once instead of draining a full
// window of obsolete frames), and the writer wakes. Control events stay.
func (sub *Subscriber) retire() {
	sub.mu.Lock()
	if !sub.closed {
		kept := sub.queue[:0]
		for _, ev := range sub.queue {
			if ev.video == nil {
				kept = append(kept, ev)
			}
		}
		clear(sub.queue[len(kept):])
		sub.queue = kept
	}
	sub.mu.Unlock()
	sub.closeWithEnd(nil)
}

// ReleaseClientInputs releases any pressed pointers and keys held by clientID
// while the lease generation is still active (used for input-only connections).
func (s *Session) ReleaseClientInputs(clientID uint64) {
	s.mu.Lock()
	barrierClosed := s.barrierClosed
	s.mu.Unlock()
	if !barrierClosed && s.ctrlWriter != nil {
		s.ctrlWriter.ReleaseClientInputs(clientID)
	}
}

// SubmitInput validates and synchronously enqueues one caller InputMessage in
// exact arrival order, returning a channel that yields the AckMessage once the
// single control-socket writer has written the message (or immediately on
// validation/policy error). This guarantees strict ordering while allowing
// pipelined MOVE coalescing over real sockets.
func (s *Session) SubmitInput(clientID uint64, lastID uint64, msg InputMessage) (<-chan AckMessage, uint64) {
	ackCh := make(chan AckMessage, 1)
	s.mu.Lock()
	if s.barrierClosed {
		code := s.endCode
		if code == "" {
			code = envelope.CodePreempted
		}
		s.mu.Unlock()
		ackCh <- AckMessage{ID: msg.ID, OK: false, Code: code, Message: "screen session is closed"}
		return ackCh, lastID
	}
	epoch, w, h := s.gop.State()
	sub := s.subs[clientID]
	s.mu.Unlock()

	if msg.CreditSeq > 0 && sub != nil {
		sub.OnCredit(msg.CreditSeq)
	}

	opcode, payload, isMove, touchAct, ptrState, keyAct, err := ValidateAndEncodeInput(msg, s.rights, lastID, epoch, w, h)
	if err != nil {
		ae := envelope.As(err)
		ackCh <- AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message}
		return ackCh, lastID
	}
	newLastID := msg.ID

	var (
		coalesced bool
		resCh     <-chan error
	)
	s.inputMu.Lock()
	if s.inputDraining {
		s.inputMu.Unlock()
		ackCh <- AckMessage{ID: msg.ID, OK: false, Code: envelope.CodePreempted, Message: "screen session is closing"}
		return ackCh, lastID
	}
	switch {
	case opcode == ScrcpyTypeInjectTouchEvent:
		// Pressed state is recorded when the device accepted the write, so
		// a release after a lost attachment matches what the device holds.
		coalesced, resCh = s.ctrlWriter.submitPointer(clientID, msg.PointerID, msg.Epoch, isMove, payload, touchAct, ptrState)
	case opcode == ScrcpyTypeInjectKeycode:
		resCh = s.ctrlWriter.submitKey(clientID, payload, keyAct, msg.Keycode, msg.MetaState)
	default:
		resCh = s.ctrlWriter.SubmitClientReliable(clientID, payload)
	}
	s.inputMu.Unlock()

	go func() {
		werr := <-resCh
		if werr != nil {
			ae := envelope.As(werr)
			ackCh <- AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message}
			return
		}
		ackCh <- AckMessage{ID: msg.ID, OK: true, Coalesced: coalesced}
	}()
	return ackCh, newLastID
}

// HandleInput validates, injects, and waits for control-socket write ack for
// one caller InputMessage.
func (s *Session) HandleInput(clientID uint64, lastID uint64, msg InputMessage) (AckMessage, uint64) {
	ch, nextID := s.SubmitInput(clientID, lastID, msg)
	return <-ch, nextID
}

// requestResetVideo sends a host-only RESET_VIDEO on the control socket,
// rate-limited to at most once per second (v0.5.0 spec §3.2 step 6 & 7).
// When called inside the 1 s cooldown window, schedules one coalesced timer
// so callers waiting for a fresh epoch (such as `shot --fresh` or credit
// recovery) do not hang indefinitely.
func (s *Session) requestResetVideo() {
	s.mu.Lock()
	if s.barrierClosed {
		s.mu.Unlock()
		return
	}
	now := s.nowFn()
	if !s.lastResetVideo.IsZero() {
		elapsed := now.Sub(s.lastResetVideo)
		if elapsed < ResetVideoMinInterval {
			if s.resetTimer == nil {
				wait := ResetVideoMinInterval - elapsed
				s.resetTimer = time.AfterFunc(wait, func() {
					s.mu.Lock()
					s.resetTimer = nil
					closed := s.barrierClosed
					s.mu.Unlock()
					if !closed {
						s.requestResetVideo()
					}
				})
			}
			s.mu.Unlock()
			return
		}
	}
	if s.resetTimer != nil {
		s.resetTimer.Stop()
		s.resetTimer = nil
	}
	s.lastResetVideo = now
	s.resetCount++
	cw := s.ctrlWriter
	s.mu.Unlock()

	if cw != nil {
		go func() {
			_ = cw.EnqueueHostResetVideo()
		}()
	}
}

func (s *Session) pumpVideo() {
	defer close(s.pumpDone)
	for {
		pkt, err := ReadScrcpyStreamPacket(s.videoStream)
		if err != nil {
			// A revoked lease closes this stream too; only an end under a
			// live lease came from the device side.
			lost := s.bridge.CheckActive() == nil
			if !lost {
				s.RevokeDataBarrier(envelope.CodePreempted, "lease revoked")
			} else if s.revokeDataBarrier(envelope.CodeSlotOffline, "scrcpy video stream ended", true) {
				// The server's last output, which says why, comes over a
				// connection of its own: the cleanup hears it out.
				s.mu.Lock()
				s.lostCause = "read video stream: " + err.Error()
				s.mu.Unlock()
			}
			return
		}
		now := s.nowFn()

		if pkt.IsSession {
			s.mu.Lock()
			newEpoch := s.gop.OnSessionMeta(pkt.Width, pkt.Height)
			hello := s.helloFor(newEpoch, pkt.Width, pkt.Height, 0)
			for _, sub := range s.subs {
				sub.mu.Lock()
				sub.awaitingKeyframe = true
				if !sub.shotOnly {
					hcopy := hello
					sub.queue = append(sub.queue, subscriberEvent{hello: &hcopy})
				}
				sub.mu.Unlock()
				select {
				case sub.notify <- struct{}{}:
				default:
				}
			}
			s.mu.Unlock()
			continue
		}

		if pkt.IsConfig {
			s.mu.Lock()
			epoch, epochChanged, seq := s.gop.OnConfig(pkt.Data)
			_, w, h := s.gop.State()
			var hello *HelloMessage
			if epochChanged {
				hm := s.helloFor(epoch, w, h, 0)
				hello = &hm
			}
			cfgBytes := s.gop.Config()
			for _, sub := range s.subs {
				if sub.shotOnly {
					continue
				}
				sub.mu.Lock()
				if hello != nil {
					hcopy := *hello
					sub.queue = append(sub.queue, subscriberEvent{hello: &hcopy})
					sub.awaitingKeyframe = true
				}
				// Emit explicit config frame for consumers expecting config records
				// in addition to keyframe-prepended config.
				if frames, _, _ := sub.queuedVideoLocked(); !sub.awaitingKeyframe && frames < sub.credits.QueueFrames() {
					vf := VideoFrame{
						Epoch:  epoch,
						Seq:    seq,
						PTS:    0,
						Flags:  FlagVideoConfig,
						AnnexB: cfgBytes,
					}
					sub.queue = append(sub.queue, subscriberEvent{video: &vf})
				}
				sub.mu.Unlock()
				select {
				case sub.notify <- struct{}{}:
				default:
				}
			}
			s.mu.Unlock()
			continue
		}

		// Regular video frame (keyframe or delta).
		s.mu.Lock()
		frame, accepted := s.gop.OnFrame(pkt.PTS, pkt.IsKeyFrame, pkt.Data, now)
		if !accepted {
			s.mu.Unlock()
			s.requestResetVideo()
			continue
		}
		if frame.KeyFrame && s.lastFrameAt.IsZero() {
			close(s.firstKey)
		}
		s.lastFrameAt = now
		_, w, h := s.gop.State()
		needReset := false
		var completedShots []*Subscriber

		for _, sub := range s.subs {
			if sub.shotOnly {
				if !frame.KeyFrame {
					continue
				}
				if sub.minEpoch > 0 && frame.Epoch < sub.minEpoch {
					continue
				}
				hello := s.helloFor(frame.Epoch, w, h, 0)
				vf := VideoFrame{
					Epoch:        frame.Epoch,
					Seq:          frame.Seq,
					PTS:          frame.PTS,
					Flags:        FlagVideoKeyFrame | FlagVideoSnapshot,
					CaptureAgeMs: 0,
					AnnexB:       frame.AnnexB,
				}
				sub.enqueueControl(subscriberEvent{hello: &hello})
				sub.enqueueControl(subscriberEvent{video: &vf})
				sub.closeWithEnd(&EndMessage{Code: "ok"})
				completedShots = append(completedShots, sub)
				continue
			}

			// Live subscriber: the evictable host queue (spec §12). Credit
			// is not checked here: the writer waits for it on pop.
			sub.mu.Lock()
			if sub.closed {
				sub.mu.Unlock()
				continue
			}
			if sub.awaitingKeyframe {
				if !frame.KeyFrame || (sub.minEpoch > 0 && frame.Epoch < sub.minEpoch) {
					sub.droppedCount++
					sub.mu.Unlock()
					continue
				}
				sub.awaitingKeyframe = false
				sub.minEpoch = 0
			}
			flags := uint8(0)
			if frame.KeyFrame {
				flags |= FlagVideoKeyFrame
			}
			vf := &VideoFrame{
				Epoch:        frame.Epoch,
				Seq:          frame.Seq,
				PTS:          frame.PTS,
				Flags:        flags,
				CaptureAgeMs: 0,
				AnnexB:       frame.AnnexB,
			}
			if sub.admitLiveLocked(vf, now) {
				if sub.credits.KeyInFlight() {
					sub.resetOwed = true
				} else {
					needReset = true
				}
			}
			sub.mu.Unlock()
			select {
			case sub.notify <- struct{}{}:
			default:
			}
		}

		for _, cs := range completedShots {
			delete(s.subs, cs.id)
		}
		s.mu.Unlock()

		if needReset {
			s.requestResetVideo()
		}
	}
}

func countQueuedVideo(q []subscriberEvent) int {
	n := 0
	for _, ev := range q {
		if ev.video != nil {
			n++
		}
	}
	return n
}

func dropQueuedVideo(q []subscriberEvent, dropped *uint64) []subscriberEvent {
	kept := q[:0]
	for _, ev := range q {
		if ev.video != nil {
			*dropped++
			continue
		}
		kept = append(kept, ev)
	}
	return kept
}

func ageMillis(now, captured time.Time) uint32 {
	if captured.IsZero() || !now.After(captured) {
		return 0
	}
	ms := now.Sub(captured).Milliseconds()
	if ms < 0 {
		return 0
	}
	if ms > int64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(ms)
}

func (s *Session) watchBridgeDone() {
	select {
	case <-s.bridge.Done():
		s.RevokeDataBarrier(envelope.CodePreempted, "lease revoked")
	case <-s.done:
	}
}

// RevokeDataBarrier executes the synchronous data-plane revocation barrier for
// this screen session (v0.5.0 spec §3.2 step 9): stops admitting new control
// writes, closes device video/control streams first (unblocking any stuck
// control write), joins the single control writer, and closes media/input
// subscribers with EndMessage. Any concurrent caller waits until the full
// barrier has completed. After RevokeDataBarrier returns, zero newly admitted
// host writes or injections can occur.
func (s *Session) RevokeDataBarrier(code envelope.Code, msg string) {
	s.revokeDataBarrier(code, msg, false)
}

// revokeDataBarrier runs the barrier and reports whether this call closed it.
// captureLost marks an end that came from the device side.
func (s *Session) revokeDataBarrier(code envelope.Code, msg string, captureLost bool) bool {
	if code == "" {
		code = envelope.CodePreempted
	}
	s.mu.Lock()
	if s.barrierClosed {
		s.mu.Unlock()
		<-s.barrierDone
		return false
	}
	s.barrierClosed = true
	s.captureLost = captureLost
	s.endCode = code
	s.endMsg = msg
	rt := s.resetTimer
	s.resetTimer = nil
	subs := make([]*Subscriber, 0, len(s.subs))
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	s.subs = map[uint64]*Subscriber{}
	s.mu.Unlock()

	defer close(s.barrierDone)
	if rt != nil {
		rt.Stop()
	}
	// 1. Refuse all new control writes immediately without blocking.
	if s.ctrlWriter != nil {
		s.ctrlWriter.StopAccepting(envelope.New(code, "%s", msg))
	}
	// 2. Close device streams BEFORE waiting on ctrlWriter so a stuck TCP/ADB
	//    Write is unblocked immediately and can never stall revoke.
	if s.videoStream != nil {
		_ = s.videoStream.Close()
	}
	if s.controlStream != nil {
		_ = s.controlStream.Close()
	}
	// 3. Join the single control writer goroutine so zero writes remain in flight.
	if s.ctrlWriter != nil {
		s.ctrlWriter.WaitDone()
	}
	for _, sub := range subs {
		sub.closeWithEnd(&EndMessage{Code: code, Message: msg})
	}
	if s.closed.CompareAndSwap(false, true) {
		close(s.done)
	}
	return true
}

func (s *Session) lostCapture() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.captureLost
}

const (
	// lastOutputWait bounds how long the wrapper may take to end by itself once
	// its input has ended.
	lastOutputWait   = 250 * time.Millisecond
	serverLogLines   = 8
	serverLogLineMax = 240
)

func (s *Session) noteServerLog(line string) {
	line = sanitize.Strip(line)
	if line == "" {
		return
	}
	if len(line) > serverLogLineMax {
		line = strings.ToValidUTF8(line[:serverLogLineMax], "")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.serverLog) == serverLogLines {
		s.serverLog = s.serverLog[1:]
	}
	s.serverLog = append(s.serverLog, line)
}

// auditCaptureEnd records why the device side ended the capture, with the
// last scrcpy-server output, in the Host's audit log. The Caller only ever
// gets the closed end code: this text comes from the device.
func (s *Session) auditCaptureEnd(cause string) {
	if s.cfg.StateDir == "" {
		return
	}
	s.mu.Lock()
	out := strings.Join(s.serverLog, " | ")
	s.mu.Unlock()
	detail := sanitize.Strip(cause)
	if out != "" {
		detail += "; scrcpy-server: " + out
	}
	_ = store.AppendAudit(s.cfg.StateDir, store.AuditEntry{
		Event:   "screen_capture_ended",
		HostID:  "local",
		Slot:    s.meta.Serial,
		LeaseID: s.meta.LeaseID,
		Fence:   s.meta.Fence,
		Detail:  detail,
	}, s.nowFn)
}

// Close performs orderly teardown (v0.5.0 spec §3.2 step 9).
func (s *Session) Close() error {
	return s.CloseWithReason(envelope.CodeLeaseExpired)
}

// CloseWithReason performs orderly teardown with an explicit end reason:
//  1. While generation is still active, releases any stuck pressed pointers/keys
//     (bounded so a stalled control socket never blocks teardown).
//  2. Runs RevokeDataBarrier (zero newly admitted host writes after barrier).
//  3. Joins the video pump goroutine.
//  4. Closes the wrapper stdin (EOF triggers wrapper cleanup helper) and stream.
//  5. Verifies exact absence of server process + jar on device within 3 s;
//     removes journal only when confirmed clean, else keeps journal + parks
//     cleanup_pending and returns CodeCleanupPending.
func (s *Session) CloseWithReason(reason envelope.Code) error {
	s.closePayload(reason)
	return s.cleanDevice()
}

// CloseDeferringDeviceCleanup runs steps 1-3 of CloseWithReason (every
// payload path stopped and joined) and hands steps 4-5 (device
// verification, journal) to the HostBridge's deferred cleanup, which the
// lease owner joins before releasing the slot. The Owner Stop access
// barrier therefore never waits on device housekeeping (v0.9.0 spec §10.3).
func (s *Session) CloseDeferringDeviceCleanup(reason envelope.Code) {
	s.closePayload(reason)
	s.bridge.GoCleanup(func() { _ = s.cleanDevice() })
}

// closeInCleanup hands the whole close (payload, then device cleanup) to the
// HostBridge's deferred cleanup. The cleanup is registered before it
// returns, so a lease owner that joins WaitCleanup afterwards always waits
// for it, while the caller (an access barrier, a timer) never blocks on it.
func (s *Session) closeInCleanup(reason envelope.Code) {
	s.bridge.GoCleanup(func() {
		s.closePayload(reason)
		_ = s.cleanDevice()
	})
}

func (s *Session) cleanDevice() error {
	s.cleanOnce.Do(func() {
		s.cleanErr = s.abortAndCleanDevice()
		if !s.ownJar {
			s.jar.release()
		}
	})
	return s.cleanErr
}

func (s *Session) closePayload(reason envelope.Code) {
	if reason == "" {
		reason = envelope.CodeLeaseExpired
	}
	s.closeOnce.Do(func() {
		if s.unregBarrier != nil {
			s.unregBarrier()
		}
		// Stop admitting any new external input BEFORE snapshotting & releasing
		// pressed pointers/keys so no late press can slip past ReleaseAllInputs.
		s.inputMu.Lock()
		s.inputDraining = true
		s.inputMu.Unlock()
		if !s.bridge.IsRevoked() && s.ctrlWriter != nil {
			s.mu.Lock()
			alreadyClosed := s.barrierClosed
			s.mu.Unlock()
			if !alreadyClosed {
				relDone := make(chan struct{})
				go func() {
					defer close(relDone)
					s.ctrlWriter.ReleaseAllInputs()
				}()
				select {
				case <-relDone:
				case <-time.After(200 * time.Millisecond):
				}
			}
		}
		s.RevokeDataBarrier(reason, "screen session closed")
		<-s.pumpDone
	})
}

func (s *Session) abortAndCleanDevice() error {
	s.closeDeviceStreams()
	s.mu.Lock()
	lost := s.lostCause
	s.mu.Unlock()
	if lost != "" {
		s.auditCaptureEnd(lost)
	}
	return s.verifyDeviceClean()
}

// closeDeviceStreams closes every device stream of the session and joins
// the wrapper output watcher: after it, no device byte reaches any path.
func (s *Session) closeDeviceStreams() {
	if s.videoStream != nil {
		_ = s.videoStream.Close()
	}
	if s.controlStream != nil {
		_ = s.controlStream.Close()
	}
	if s.wrapperStream != nil {
		if cw, ok := s.wrapperStream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
			if s.lostCapture() && s.wrapperDone != nil {
				// What is on its way is still read. The server is gone, so the
				// wrapper has nothing to wait for and ends at once.
				select {
				case <-s.wrapperDone:
				case <-time.After(lastOutputWait):
				}
			}
		}
		_ = s.wrapperStream.Close()
	}
	if s.wrapperDone != nil {
		<-s.wrapperDone
	}
}

// verifyDeviceClean verifies that the server process is gone, with its jar when
// that is the session's own, and drops the journal entry, or parks the slot as
// cleanup_pending.
func (s *Session) verifyDeviceClean() error {
	if s.ownJar {
		return s.jar.remove()
	}
	if err := cleanOrPark(s.bridge, s.cfg.StateDir, s.nowFn, func(ctx context.Context) error {
		return verifyScreenEntry(ctx, s.bridge.RunCleanupShell, s.journal, s.cfg.TeardownTimeout, BuildStopServerCommand)
	}, s.cfg.TeardownTimeout); err != nil {
		return err
	}
	return retireOrPark(s.bridge, s.cfg.StateDir, s.nowFn, s.journal)
}

// IsErrClosed reports whether err indicates a normal session/socket close.
func IsErrClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}
