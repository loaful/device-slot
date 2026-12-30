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
	// DeviceWidth and DeviceHeight optionally seed pre-discovered effective
	// display pixel dimensions (Android `wm size` Override/Physical size) so
	// reconnect captures do not re-query the device.
	DeviceWidth  uint32
	DeviceHeight uint32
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
	physW      uint32
	physH      uint32
	dimMu      sync.Mutex
	dimCancel  context.CancelFunc
	dimCh      chan [2]uint32
	dimDone    chan struct{}

	launchedAt    time.Time
	absent        bool // nobody answered connect: the server died while it waited, or never listened
	wrapperStream io.ReadWriteCloser
	wrapperOutput chan struct{} // signalled (non-blocking) on every wrapper stdout line
	videoStream   io.ReadWriteCloser
	controlStream io.ReadWriteCloser
	ctrlWriter    *ControlWriter

	unregBarrier func()

	// feed is the picture. That it is over is that of the session: the barrier
	// shuts it first.
	feed *videoFeed

	mu        sync.Mutex
	lostCause string   // what the audit says of a capture that the device side ended
	serverLog []string // last scrcpy-server output lines (Host-local)

	inputMu       sync.Mutex
	inputDraining bool

	done        chan struct{}
	barrierDone chan struct{}
	pumpDone    chan struct{}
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
		if cfg.Bridge != nil {
			err = withScreenDiagHint(err, cfg.StateDir, cfg.Bridge.LeaseInfo().Serial)
		}
		return nil, err
	}
	if err := s.connect(ctx); err != nil {
		return nil, withScreenDiagHint(err, cfg.StateDir, s.meta.Serial)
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
		return nil, withScreenDiagHint(
			envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", cfg.Bridge.LeaseInfo().Serial),
			cfg.StateDir, cfg.Bridge.LeaseInfo().Serial,
		)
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
			return nil, withScreenDiagHint(
				envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending (%s)", meta.Serial, rec.Detail),
				cfg.StateDir, meta.Serial,
			)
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
			return nil, withScreenDiagHint(envelope.New(
				envelope.CodeCleanupPending,
				"slot %s has %d unreconciled screen journal(s); reconcile or unpark before starting a new screen session",
				meta.Serial, stale,
			), cfg.StateDir, meta.Serial)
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
		done:        make(chan struct{}),
		barrierDone: make(chan struct{}),
		pumpDone:    make(chan struct{}),
		feed:        newVideoFeed(enc.MaxFPS, cfg.InitialCreditWindow, cfg.MaxGOPBytes, nowFn),

		wrapperOutput: make(chan struct{}, 1),
	}
	s.feed.hello, s.feed.askKey = s.helloFor, s.resetVideo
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
	if cfg.DeviceWidth > 0 && cfg.DeviceHeight > 0 {
		s.physW, s.physH = cfg.DeviceWidth, cfg.DeviceHeight
	} else {
		s.startDimProbe()
	}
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
	s.finishDimProbe(ctx)
	s.feed.gop = NewGOPCache(initW, initH, s.cfg.MaxGOPBytes)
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
	dw, dh := alignDeviceDims(s.physW, s.physH, w, h)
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
		DeviceWidth:    dw,
		DeviceHeight:   dh,
		DeviceName:     s.deviceName,
		InitialCredits: initCredits,
		StreamGen:      FormatStreamGen(s.streamGen.Load()),
	}
}

const (
	wmSizeQueryTimeout = 500 * time.Millisecond
	wmSizeConnectGrace = 50 * time.Millisecond
)

// startDimProbe runs best-effort `wm size` discovery in parallel with scrcpy
// startup so optional display-size metadata never blocks media startup on a
// slow or stalled shell stream.
func (s *Session) startDimProbe() {
	if s.bridge == nil {
		return
	}
	qctx, cancel := context.WithTimeout(context.Background(), wmSizeQueryTimeout)
	ch := make(chan [2]uint32, 1)
	done := make(chan struct{})
	s.dimMu.Lock()
	s.dimCancel = cancel
	s.dimCh = ch
	s.dimDone = done
	s.dimMu.Unlock()
	go func() {
		defer close(done)
		defer cancel()
		w, h := s.queryDevicePhysicalSize(qctx)
		if w > 0 && h > 0 {
			ch <- [2]uint32{w, h}
		}
	}()
}

// finishDimProbe harvests the in-flight `wm size` result within a short grace
// window after scrcpy startup completes, then cancels and joins the probe.
func (s *Session) finishDimProbe(ctx context.Context) {
	s.dimMu.Lock()
	ch := s.dimCh
	s.dimMu.Unlock()
	if ch == nil {
		return
	}
	defer s.stopDimProbe()
	select {
	case dims := <-ch:
		s.physW, s.physH = dims[0], dims[1]
		return
	default:
	}
	t := time.NewTimer(wmSizeConnectGrace)
	defer t.Stop()
	select {
	case dims := <-ch:
		s.physW, s.physH = dims[0], dims[1]
	case <-t.C:
	case <-ctx.Done():
	}
}

func (s *Session) stopDimProbe() {
	s.dimMu.Lock()
	cancel := s.dimCancel
	done := s.dimDone
	s.dimCancel = nil
	s.dimMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// queryDevicePhysicalSize queries `wm size` best-effort over the active lease's
// HostBridge to obtain Android's effective display pixel dimensions (preferring
// Override size over Physical size when set, matching Android input/UI
// coordinates). Returns (0, 0) on any error or unparseable output without
// failing the screen session.
func (s *Session) queryDevicePhysicalSize(ctx context.Context) (uint32, uint32) {
	if s.bridge == nil {
		return 0, 0
	}
	stream, err := s.bridge.OpenHostShell(ctx, "wm size")
	if err != nil {
		return 0, 0
	}
	stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
	raw, rerr := io.ReadAll(io.LimitReader(stream, 4096))
	stop()
	_ = stream.Close()
	if rerr != nil {
		return 0, 0
	}
	return parseWMSize(string(raw))
}

// parseWMSize parses Android `wm size` output into effective display pixel
// dimensions, preferring Override size over Physical size (matching Android's
// `input tap` and uiautomator coordinate space).
func parseWMSize(out string) (uint32, uint32) {
	var physW, physH uint32
	var overW, overH uint32
	for _, rawLine := range strings.Split(out, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if rest, ok := strings.CutPrefix(line, "Override size:"); ok {
			if w, h, ok2 := parseWxH(strings.TrimSpace(rest)); ok2 {
				overW, overH = w, h
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Physical size:"); ok {
			if w, h, ok2 := parseWxH(strings.TrimSpace(rest)); ok2 {
				physW, physH = w, h
			}
		}
	}
	if overW > 0 && overH > 0 {
		return overW, overH
	}
	return physW, physH
}

func parseWxH(s string) (uint32, uint32, bool) {
	ws, hs, ok := strings.Cut(s, "x")
	if !ok {
		return 0, 0, false
	}
	w, errW := strconv.ParseUint(strings.TrimSpace(ws), 10, 32)
	h, errH := strconv.ParseUint(strings.TrimSpace(hs), 10, 32)
	if errW != nil || errH != nil || w == 0 || h == 0 {
		return 0, 0, false
	}
	return uint32(w), uint32(h), true
}

// Info returns the current HelloMessage metadata for this session.
func (s *Session) Info() HelloMessage { return s.feed.info() }

// SCID returns the 8-hex-digit session SCID.
func (s *Session) SCID() string { return s.scidHex }

// JarPath returns the device jar path used by this session.
func (s *Session) JarPath() string { return s.jar.path() }

// Encoder returns the resolved clamped encoder options.
func (s *Session) Encoder() EncoderOptions { return s.encoder }

// ResetVideoCount returns the total number of host RESET_VIDEO messages sent.
func (s *Session) ResetVideoCount() uint64 {
	s.feed.mu.Lock()
	defer s.feed.mu.Unlock()
	return s.feed.asked
}

// Done is closed once the session's video pump terminates or teardown starts.
func (s *Session) Done() <-chan struct{} { return s.done }

// Subscribe attaches a new video subscriber (videoFeed.subscribe).
func (s *Session) Subscribe(shotOnly, fresh bool) (*Subscriber, error) {
	return s.feed.subscribe(shotOnly, fresh, nil)
}

// Unsubscribe detaches sub from the session and releases any pressed inputs
// held by sub's client ID while the generation is still active.
func (s *Session) Unsubscribe(sub *Subscriber) {
	if sub == nil {
		return
	}
	s.feed.mu.Lock()
	delete(s.feed.subs, sub.id)
	s.feed.mu.Unlock()
	sub.closeWithEnd(nil)
	s.ReleaseClientInputs(sub.id)
}

// ReleaseClientInputs releases any pressed pointers and keys held by clientID
// while the lease generation is still active (used for input-only connections).
func (s *Session) ReleaseClientInputs(clientID uint64) {
	if _, over, _ := s.feed.ended(); !over && s.ctrlWriter != nil {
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
	s.feed.mu.Lock()
	over, code := s.feed.over, s.feed.end.Code
	epoch, w, h := s.feed.gop.State()
	sub := s.feed.subs[clientID]
	s.feed.mu.Unlock()
	if over {
		ackCh <- AckMessage{ID: msg.ID, OK: false, Code: code, Message: "screen session is closed"}
		return ackCh, lastID
	}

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

// resetVideo is the feed's askKey: a host-only RESET_VIDEO on the control
// socket (v0.5.0 spec §3.2 step 6 & 7).
func (s *Session) resetVideo() {
	go func() { _ = s.ctrlWriter.EnqueueHostResetVideo() }()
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
		switch {
		case pkt.IsSession:
			s.feed.onSession(pkt.Width, pkt.Height)
		case pkt.IsConfig:
			s.feed.onConfig(pkt.Data)
		default:
			s.feed.onFrame(pkt.PTS, pkt.IsKeyFrame, pkt.Data)
		}
	}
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
	end := EndMessage{Code: code, Message: msg}
	subs, first := s.feed.shut(end, captureLost)
	if !first {
		<-s.barrierDone
		return false
	}
	defer close(s.barrierDone)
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
		sub.closeWithEnd(&end)
	}
	if s.closed.CompareAndSwap(false, true) {
		close(s.done)
	}
	return true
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
			if _, over, _ := s.feed.ended(); !over {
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
	s.stopDimProbe()
	if s.videoStream != nil {
		_ = s.videoStream.Close()
	}
	if s.controlStream != nil {
		_ = s.controlStream.Close()
	}
	if s.wrapperStream != nil {
		if cw, ok := s.wrapperStream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
			if _, _, lost := s.feed.ended(); lost && s.wrapperDone != nil {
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
