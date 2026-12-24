package screen

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// DefaultMJPEGKeepaliveInterval is the 1 Hz keepalive cadence when consecutive
// MJPEG frames are byte-identical (v1.0.0 spec §6, matrix row M2).
const DefaultMJPEGKeepaliveInterval = 1 * time.Second

// maxReuseVideoBuf caps per-writer scratch buffer retention so an occasional
// oversized JPEG frame does not pin a multi-megabyte buffer permanently.
const maxReuseVideoBuf = 512 * 1024

// MJPEGSource is the narrow host-side WebDriverAgent seam consumed by
// MJPEGSession (implemented by *wda.Client).
type MJPEGSource interface {
	StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error
	ApplyMJPEGSettings(ctx context.Context, sid string, settings wda.MJPEGSettings) error
	WindowSize(ctx context.Context, sid string) (wda.WindowSize, error)
	PerformActions(ctx context.Context, sid string, steps []wda.PointerStep, win wda.WindowSize) error
	PressButton(ctx context.Context, sid string, btn wda.Button) error
	Lock(ctx context.Context, sid string) error
	Unlock(ctx context.Context, sid string) error
	Keys(ctx context.Context, sid string, text string) error
}

var _ MJPEGSource = (*wda.Client)(nil)

// MJPEGSessionConfig configures one host-managed iOS MJPEG screen session
// speaking device-slot-screen/2 (v1.0.0 spec §6).
type MJPEGSessionConfig struct {
	Source              MJPEGSource
	SessionID           string
	Rights              Rights
	DeviceKind          string // DeviceKindSimulator | DeviceKindPhysical
	DeviceName          string
	Window              wda.WindowSize
	InitialWidth        uint32
	InitialHeight       uint32
	CheckActive         func() error
	Now                 func() time.Time
	KeepaliveInterval   time.Duration
	InitialCreditWindow int
}

type mjpegCapturedFrame struct {
	data       []byte
	width      uint32
	height     uint32
	epoch      uint32
	capturedAt time.Time
}

// MJPEGEvent is one record emitted by an MJPEGSubscriber.
type MJPEGEvent struct {
	Hello *HelloMessage
	Video *VideoFrame
	End   *EndMessage
}

// MJPEGSubscriber is one viewer/lane attachment with a strict depth-1
// latest-frame mailbox, identical-frame skip with 1 Hz keepalive, and
// RTT-sized credit flow control (spec §6, matrix row M2).
type MJPEGSubscriber struct {
	id        uint64
	session   *MJPEGSession
	shotOnly  bool
	waitFresh bool
	credits   *CreditWindow
	keepalive time.Duration
	nowFn     func() time.Time

	mu           sync.Mutex
	closed       bool
	pendingHello *HelloMessage
	pendingFrame *mjpegCapturedFrame // depth 1: newer frame overwrites unsent frame
	pendingStill bool                // pendingFrame repeats the last one: the screen is still
	pendingEnd   *EndMessage
	lastSentData []byte
	hasSent      bool
	lastSentAt   time.Time
	overwrites   uint64
	skipped      uint64
	keepalives   uint64
	notify       chan struct{}
}

// popLocked takes the next event. recompress says that its picture moves, on a
// way that wants it smaller.
func (sub *MJPEGSubscriber) popLocked() (ev MJPEGEvent, recompress, ok bool) {
	if sub.pendingHello != nil {
		h := sub.pendingHello
		sub.pendingHello = nil
		return MJPEGEvent{Hello: h}, false, true
	}
	if sub.pendingFrame != nil {
		if !sub.shotOnly && !sub.closed && !sub.credits.CanSend() {
			return MJPEGEvent{}, false, false
		}
		f := sub.pendingFrame
		sub.pendingFrame = nil
		now := sub.nowFn()
		sub.lastSentData = f.data
		sub.hasSent = true
		sub.lastSentAt = now
		seq := sub.session.nextSeq.Add(1)
		flags := FlagVideoKeyFrame // MJPEG NEVER sets FlagVideoConfig (spec §6)
		if sub.shotOnly {
			flags |= FlagVideoSnapshot
		}
		ageMs := uint32(0)
		if !f.capturedAt.IsZero() && now.After(f.capturedAt) {
			ageMs = uint32(now.Sub(f.capturedAt).Milliseconds())
		}
		vf := VideoFrame{
			Epoch:        f.epoch,
			Seq:          seq,
			PTS:          uint64(now.UnixMicro()),
			Flags:        flags,
			CaptureAgeMs: ageMs,
			AnnexB:       f.data,
		}
		if !sub.shotOnly {
			sub.credits.OnSendKey(seq)
		} else {
			// Shot completes right after its single JPEG frame.
			sub.pendingEnd = &EndMessage{Code: "ok"}
		}
		return MJPEGEvent{Video: &vf}, !sub.shotOnly && !sub.pendingStill, true
	}
	if sub.pendingEnd != nil {
		e := sub.pendingEnd
		sub.pendingEnd = nil
		sub.lastSentData = nil
		sub.closed = true
		return MJPEGEvent{End: e}, false, true
	}
	return MJPEGEvent{}, false, false
}

// NextEvent pops the next event for this subscriber, respecting credit pacing
// for live video frames (depth-1 mailbox overwrites while waiting for credit).
// Only a picture that is about to be sent is encoded again.
func (sub *MJPEGSubscriber) NextEvent(ctx context.Context) (MJPEGEvent, bool) {
	for {
		sub.mu.Lock()
		if ev, recompress, ok := sub.popLocked(); ok {
			sub.mu.Unlock()
			if q := sub.session.quality.Load(); recompress && q > 0 {
				ev.Video.AnnexB = recompressJPEG(ev.Video.AnnexB, int(q))
			}
			return ev, true
		}
		if sub.closed {
			sub.mu.Unlock()
			return MJPEGEvent{}, false
		}
		sub.mu.Unlock()

		select {
		case <-sub.notify:
		case <-ctx.Done():
			return MJPEGEvent{}, false
		}
	}
}

// OnCredit advances this subscriber's cumulative credit watermark.
func (sub *MJPEGSubscriber) OnCredit(seq uint64) {
	sub.credits.OnCredit(seq)
	sub.signal()
}

// UpdateRTT updates the subscriber's credit window sizing from observed RTT.
func (sub *MJPEGSubscriber) UpdateRTT(rtt time.Duration) {
	sub.credits.UpdateRTT(rtt)
	sub.signal()
}

// SetCadence sizes the credit window for direct QUIC vs relay cadence.
func (sub *MJPEGSubscriber) SetCadence(cadence time.Duration) {
	sub.credits.SetCadence(cadence, sub.session == nil || sub.session.cfg.InitialCreditWindow <= 0)
}

func (sub *MJPEGSubscriber) signal() {
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// MJPEGStats summarizes zero-secret MJPEG host sender counters (tests & telemetry).
type MJPEGStats struct {
	MailboxOverwrites uint64
	IdenticalSkipped  uint64
	KeepalivesSent    uint64
	Epoch             uint32
	Width             uint32
	Height            uint32
}

// MJPEGSession owns one WDA MJPEG capture stream and one decoupled WDA input
// queue, serving device-slot-screen/2 over remote ScreenLanes or a local
// AF_UNIX screen.sock (v1.0.0 spec §6).
type MJPEGSession struct {
	cfg       MJPEGSessionConfig
	nowFn     func() time.Time
	keepalive time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	inputQueue *wda.InputQueue

	mu             sync.Mutex
	closed         bool
	endCode        envelope.Code
	endMsg         string
	epoch          uint32
	width          uint32
	height         uint32
	win            wda.WindowSize
	lastFrame      *mjpegCapturedFrame
	changedAt      time.Time // when the picture last changed
	nextSubID      uint64
	subs           map[uint64]*MJPEGSubscriber
	gestures       map[uint64]*wda.GestureTracker
	clientLastID   map[uint64]uint64
	clientWinScale uint32

	quality           atomic.Int32 // that a moving picture is sent at, 0: as it came
	closedFlag        atomic.Bool
	nextSeq           atomic.Uint64
	mailboxOverwrites atomic.Uint64
	identicalSkipped  atomic.Uint64
	keepalivesSent    atomic.Uint64

	wg        sync.WaitGroup
	closeOnce sync.Once
}

// StartMJPEGSession starts reading MJPEG frames from cfg.Source and accepts
// decoupled WDA inputs on cfg.SessionID.
func StartMJPEGSession(ctx context.Context, cfg MJPEGSessionConfig) (*MJPEGSession, error) {
	if cfg.Source == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "MJPEG session requires a WDA source")
	}
	if err := wda.ValidateSessionID(cfg.SessionID); err != nil {
		return nil, err
	}
	if !ValidRights(cfg.Rights) {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid screen rights %q", cfg.Rights)
	}
	if !ValidDeviceKind(cfg.DeviceKind) {
		cfg.DeviceKind = DeviceKindSimulator
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ka := cfg.KeepaliveInterval
	if ka <= 0 {
		ka = DefaultMJPEGKeepaliveInterval
	}

	win := cfg.Window
	if win.Width <= 0 || win.Height <= 0 {
		if fetched, err := cfg.Source.WindowSize(ctx, cfg.SessionID); err == nil && fetched.Width > 0 && fetched.Height > 0 {
			win = fetched
		}
	}
	initW, initH := cfg.InitialWidth, cfg.InitialHeight
	if initW == 0 && win.Width > 0 {
		initW = uint32(win.Width)
	}
	if initH == 0 && win.Height > 0 {
		initH = uint32(win.Height)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	s := &MJPEGSession{
		cfg:          cfg,
		nowFn:        nowFn,
		keepalive:    ka,
		ctx:          runCtx,
		cancel:       cancel,
		done:         make(chan struct{}),
		inputQueue:   wda.NewInputQueue(runCtx),
		epoch:        1,
		width:        initW,
		height:       initH,
		win:          win,
		subs:         make(map[uint64]*MJPEGSubscriber),
		gestures:     make(map[uint64]*wda.GestureTracker),
		clientLastID: make(map[uint64]uint64),
	}
	s.wg.Add(2)
	go s.runMJPEGLoop()
	go s.runKeepaliveLoop()
	return s, nil
}

// Done is closed when the MJPEGSession ends.
func (s *MJPEGSession) Done() <-chan struct{} { return s.done }

// Stats returns zero-secret MJPEG delivery statistics.
func (s *MJPEGSession) Stats() MJPEGStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return MJPEGStats{
		MailboxOverwrites: s.mailboxOverwrites.Load(),
		IdenticalSkipped:  s.identicalSkipped.Load(),
		KeepalivesSent:    s.keepalivesSent.Load(),
		Epoch:             s.epoch,
		Width:             s.width,
		Height:            s.height,
	}
}

// Info returns the current device-slot-screen/2 HelloMessage for this session.
func (s *MJPEGSession) Info() HelloMessage {
	s.mu.Lock()
	epoch, w, h := s.epoch, s.width, s.height
	s.mu.Unlock()
	initCredits := uint32(ComputeCreditWindow(0, CreditCadenceDirect, 30))
	if s.cfg.InitialCreditWindow > 0 {
		initCredits = uint32(s.cfg.InitialCreditWindow)
	}
	return s.helloFor(epoch, w, h, initCredits)
}

func (s *MJPEGSession) helloFor(epoch, w, h, initCredits uint32) HelloMessage {
	var ops []string
	if s.cfg.Rights.AllowsInput() {
		ops = IOSInputOps()
	}
	return HelloMessage{
		Protocol:       WireProtocol,
		Rights:         s.cfg.Rights,
		Codec:          CodecMJPEG,
		Platform:       PlatformIOS,
		DeviceKind:     s.cfg.DeviceKind,
		Input:          ops,
		Epoch:          epoch,
		Width:          w,
		Height:         h,
		DeviceName:     s.cfg.DeviceName,
		InitialCredits: initCredits,
		StreamGen:      FormatStreamGen(1),
	}
}

// ApplyPathPreset pushes the spec §6 MJPEG preset for path via
// POST /session/{sid}/appium/settings (called on every carrier Commit).
func (s *MJPEGSession) ApplyPathPreset(ctx context.Context, path tunnel.PathKind) error {
	preset := wda.PresetForPath(path)
	if err := s.cfg.Source.ApplyMJPEGSettings(ctx, s.cfg.SessionID, preset); err != nil {
		return err
	}
	quality := preset.Quality
	if path == tunnel.PathDirectLAN {
		quality = 0 // the way has room, and encoding again takes time
	}
	s.quality.Store(int32(quality))
	return nil
}

// Close ends the MJPEG session, notifies subscribers, closes the input queue,
// and joins background loops.
func (s *MJPEGSession) Close() error {
	return s.CloseWithReason(envelope.CodeLeaseExpired, "screen session closed")
}

// CloseWithReason ends the MJPEG session with an explicit RecordEnd code.
func (s *MJPEGSession) CloseWithReason(code envelope.Code, msg string) error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		if code == "" {
			code = envelope.CodeLeaseExpired
		}
		s.mu.Lock()
		s.closed = true
		s.closedFlag.Store(true)
		s.endCode = code
		s.endMsg = msg
		subs := make([]*MJPEGSubscriber, 0, len(s.subs))
		for _, sub := range s.subs {
			subs = append(subs, sub)
		}
		s.subs = map[uint64]*MJPEGSubscriber{}
		s.mu.Unlock()

		s.cancel()
		s.inputQueue.Close(envelope.New(code, "%s", msg))
		for _, sub := range subs {
			sub.mu.Lock()
			if !sub.closed {
				sub.pendingEnd = &EndMessage{Code: code, Message: msg}
				sub.closed = true
			}
			sub.mu.Unlock()
			sub.signal()
		}
		s.wg.Wait()
		close(s.done)
	})
	return nil
}

// Subscribe attaches a live or shot-only MJPEG subscriber.
func (s *MJPEGSession) Subscribe(shotOnly, fresh bool) (*MJPEGSubscriber, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		code := s.endCode
		if code == "" {
			code = envelope.CodePreempted
		}
		return nil, envelope.New(code, "%s", s.endMsg)
	}
	s.nextSubID++
	id := s.nextSubID
	initWin := s.cfg.InitialCreditWindow
	if initWin <= 0 {
		initWin = ComputeCreditWindow(0, CreditCadenceDirect, 30)
	}
	sub := &MJPEGSubscriber{
		id:        id,
		session:   s,
		shotOnly:  shotOnly,
		waitFresh: fresh,
		credits:   NewCreditWindow(initWin, 30),
		keepalive: s.keepalive,
		nowFn:     s.nowFn,
		notify:    make(chan struct{}, 1),
	}
	if shotOnly && !fresh && s.lastFrame != nil {
		// Cached latest JPEG satisfies non-fresh shot immediately.
		sub.pendingFrame = s.lastFrame
		sub.signal()
	} else if !shotOnly && !fresh && s.lastFrame != nil {
		// Seed initial mailbox with latest JPEG if already captured so viewer
		// gets a first frame immediately without waiting for the next tick.
		sub.pendingFrame = s.lastFrame
		sub.signal()
	}
	s.subs[id] = sub
	return sub, nil
}

// retireSubscriber detaches sub's video subscription without clearing held
// gestures (so a live `stream` re-request never cancels an active drag).
func (s *MJPEGSession) retireSubscriber(sub *MJPEGSubscriber) {
	if sub == nil {
		return
	}
	s.mu.Lock()
	delete(s.subs, sub.id)
	s.mu.Unlock()
	sub.mu.Lock()
	sub.closed = true
	sub.lastSentData = nil
	sub.mu.Unlock()
	sub.signal()
}

// ReleaseClientInputs discards any partial gesture held for clientID.
func (s *MJPEGSession) ReleaseClientInputs(clientID uint64) {
	if s == nil || clientID == 0 {
		return
	}
	s.mu.Lock()
	g := s.gestures[clientID]
	delete(s.gestures, clientID)
	s.mu.Unlock()
	if g != nil {
		g.Reset()
	}
}

func (s *MJPEGSession) gestureTrackerFor(clientID uint64) *wda.GestureTracker {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.gestures[clientID]
	if g == nil {
		g = &wda.GestureTracker{}
		s.gestures[clientID] = g
	}
	return g
}

// Unsubscribe detaches sub and discards any partial gesture held for its client ID.
func (s *MJPEGSession) Unsubscribe(sub *MJPEGSubscriber) {
	if sub == nil {
		return
	}
	s.retireSubscriber(sub)
	s.ReleaseClientInputs(sub.id)
}

// IngestFrame validates one JPEG frame (SOI..EOI, <= 2 MiB, pure-Go SOF0/SOF2
// dimension check) and fans it out to every subscriber's depth-1 mailbox.
// It copies frame.Data so external callers may safely reuse their buffer.
// Exported for deterministic hermetic tests alongside StreamMJPEG.
func (s *MJPEGSession) IngestFrame(frame wda.JPEGFrame) {
	s.ingestFrame(frame, true)
}

// ingestOwnedFrame ingests a frame whose Data slice is exclusively owned by
// this session (never reused or mutated by the caller after return, e.g. frames
// allocated per part by wda.ReadMJPEGStream).
func (s *MJPEGSession) ingestOwnedFrame(frame wda.JPEGFrame) {
	s.ingestFrame(frame, false)
}

func (s *MJPEGSession) ingestFrame(frame wda.JPEGFrame, copyData bool) {
	if s.closedFlag.Load() {
		return
	}
	if len(frame.Data) < 4 || len(frame.Data) > wda.MaxJPEGBytes {
		return
	}
	if frame.Data[0] != 0xFF || frame.Data[1] != 0xD8 ||
		frame.Data[len(frame.Data)-2] != 0xFF || frame.Data[len(frame.Data)-1] != 0xD9 {
		return
	}
	w, h := frame.Width, frame.Height
	if w == 0 || h == 0 {
		if pw, ph, ok := wda.ParseJPEGDimensions(frame.Data); ok {
			w, h = pw, ph
		}
	}
	data := frame.Data
	if copyData {
		data = make([]byte, len(frame.Data))
		copy(data, frame.Data)
	}
	now := s.nowFn()
	capAt := frame.CapturedAt
	if capAt.IsZero() {
		capAt = now
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	epochChanged := false
	if w > 0 && h > 0 {
		if s.width == 0 && s.height == 0 {
			s.width, s.height = w, h
		} else if w != s.width || h != s.height {
			s.epoch++
			s.width, s.height = w, h
			epochChanged = true
		}
	}
	curEpoch, curW, curH := s.epoch, s.width, s.height
	capFrame := &mjpegCapturedFrame{
		data:       data,
		width:      curW,
		height:     curH,
		epoch:      curEpoch,
		capturedAt: capAt,
	}
	if s.lastFrame == nil || !bytes.Equal(s.lastFrame.data, data) {
		s.changedAt = now
	}
	s.lastFrame = capFrame
	var newHello *HelloMessage
	if epochChanged {
		nh := s.helloFor(curEpoch, curW, curH, uint32(ComputeCreditWindow(0, CreditCadenceDirect, 30)))
		newHello = &nh
	}
	var stackSubs [4]*MJPEGSubscriber
	subs := stackSubs[:0]
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	if epochChanged {
		// Refresh WDA /window/size asynchronously after orientation change.
		go s.refreshWindowSize()
	}

	for _, sub := range subs {
		s.deliverToSubscriber(sub, capFrame, newHello, now, false)
	}
}

func (s *MJPEGSession) deliverToSubscriber(sub *MJPEGSubscriber, f *mjpegCapturedFrame, newHello *HelloMessage, now time.Time, isKeepaliveTick bool) {
	sub.mu.Lock()
	if sub.closed {
		sub.mu.Unlock()
		return
	}
	if newHello != nil {
		nh := *newHello
		sub.pendingHello = &nh
		// Orientation change forces immediate delivery of the rotated frame.
		sub.hasSent = false
		sub.lastSentData = nil
	}
	if sub.shotOnly {
		if sub.pendingFrame == nil {
			sub.pendingFrame = f
		}
		sub.mu.Unlock()
		sub.signal()
		return
	}
	if !isKeepaliveTick && newHello == nil && sub.hasSent && sub.pendingFrame == nil && bytes.Equal(f.data, sub.lastSentData) {
		if now.Sub(sub.lastSentAt) < sub.keepalive {
			sub.skipped++
			s.identicalSkipped.Add(1)
			sub.mu.Unlock()
			return
		}
		sub.keepalives++
		s.keepalivesSent.Add(1)
	}
	if isKeepaliveTick {
		if !sub.hasSent || sub.pendingFrame != nil || now.Sub(sub.lastSentAt) < sub.keepalive {
			sub.mu.Unlock()
			return
		}
		sub.keepalives++
		s.keepalivesSent.Add(1)
	}
	still := isKeepaliveTick || newHello == nil && sub.hasSent && bytes.Equal(f.data, sub.lastSentData)
	if sub.pendingFrame != nil {
		// Depth-1 mailbox overwrite (spec §6, row M2).
		sub.overwrites++
		s.mailboxOverwrites.Add(1)
	}
	sub.pendingFrame, sub.pendingStill = f, still
	sub.mu.Unlock()
	sub.signal()
}

func (s *MJPEGSession) refreshWindowSize() {
	wctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	win, err := s.cfg.Source.WindowSize(wctx, s.cfg.SessionID)
	if err == nil && win.Width > 0 && win.Height > 0 {
		s.mu.Lock()
		s.win = win
		s.mu.Unlock()
	}
}

func (s *MJPEGSession) runMJPEGLoop() {
	defer s.wg.Done()
	// *wda.Client guarantees each JPEGFrame.Data is freshly allocated per part
	// and never reused after onFrame returns; other MJPEGSource implementations
	// take the defensive copy path to prevent buffer aliasing.
	_, ownedFrames := s.cfg.Source.(*wda.Client)
	err := s.cfg.Source.StreamMJPEG(s.ctx, func(f wda.JPEGFrame) bool {
		if s.ctx.Err() != nil {
			return false
		}
		if ownedFrames {
			s.ingestOwnedFrame(f)
		} else {
			s.IngestFrame(f)
		}
		return true
	})
	if s.ctx.Err() != nil {
		return
	}
	code := envelope.CodeSlotOffline
	msg := "WDA MJPEG stream ended"
	if err != nil {
		ae := envelope.As(err)
		if ae.Code != "" {
			code = ae.Code
		}
		if ae.Message != "" {
			msg = ae.Message
		}
	}
	go func() { _ = s.CloseWithReason(code, msg) }()
}

func (s *MJPEGSession) runKeepaliveLoop() {
	defer s.wg.Done()
	tick := s.keepalive / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	if tick > 250*time.Millisecond {
		tick = 250 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			s.CheckKeepalive()
		}
	}
}

// CheckKeepalive re-enqueues the latest captured JPEG as a 1 Hz keepalive for
// any subscriber whose last sent frame is at least KeepaliveInterval old.
// Exported so deterministic fake-clock tests can trigger keepalive checks.
func (s *MJPEGSession) CheckKeepalive() {
	now := s.nowFn()
	s.mu.Lock()
	if s.closed || s.lastFrame == nil {
		s.mu.Unlock()
		return
	}
	lf := s.lastFrame
	subs := make([]*MJPEGSubscriber, 0, len(s.subs))
	for _, sub := range s.subs {
		if !sub.shotOnly {
			subs = append(subs, sub)
		}
	}
	s.mu.Unlock()
	for _, sub := range subs {
		s.deliverToSubscriber(sub, lf, nil, now, true)
	}
}

// SubmitInput validates and dispatches one device-slot-screen/2 RecordInput
// onto WDA through the decoupled single-flight wda.InputQueue (never waiting
// behind MJPEG video).
func (s *MJPEGSession) SubmitInput(clientID uint64, lastID uint64, msg InputMessage) (<-chan AckMessage, uint64) {
	return s.SubmitInputCtx(nil, clientID, lastID, msg, nil)
}

// SubmitInputCtx validates and dispatches one RecordInput bound to attachCtx
// (an attachment / carrier generation lifetime separate from capture lifetime).
// When attachCtx is canceled, queued work is dropped without calling WDA and
// in-flight WDA calls observe attachCtx cancellation immediately; onDone (when
// non-nil) runs strictly after the submitted WDA call returns or is dropped.
func (s *MJPEGSession) SubmitInputCtx(attachCtx context.Context, clientID uint64, lastID uint64, msg InputMessage, onDone func()) (<-chan AckMessage, uint64) {
	ch := make(chan AckMessage, 1)
	reply := func(ack AckMessage) (<-chan AckMessage, uint64) {
		if onDone != nil {
			onDone()
		}
		ch <- ack
		return ch, lastID
	}
	if attachCtx != nil && attachCtx.Err() != nil {
		return reply(AckMessage{ID: msg.ID, OK: false, Interrupted: true})
	}
	if !s.cfg.Rights.AllowsInput() {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeServiceNotAllowed, Message: "screen rights do not allow input injection"})
	}
	if msg.ID == 0 || msg.ID <= lastID {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeInvalidInput, Message: "input id must strictly increase"})
	}
	lastID = msg.ID
	if s.cfg.CheckActive != nil {
		if err := s.cfg.CheckActive(); err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
	}

	s.mu.Lock()
	closed := s.closed
	curEpoch := s.epoch
	curW, curH := s.width, s.height
	win := s.win
	s.mu.Unlock()

	if closed {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodePreempted, Message: "screen session closed"})
	}
	if msg.Epoch == 0 || msg.Epoch != curEpoch {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeSuperseded, Message: "input epoch does not match current geometry epoch"})
	}
	if win.Width <= 0 || win.Height <= 0 {
		win = wda.WindowSize{Width: int(curW), Height: int(curH)}
	}
	if win.Width <= 0 || win.Height <= 0 {
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeSlotOffline, Message: "WDA window dimensions unavailable"})
	}

	imgW := uint32(msg.Width)
	imgH := uint32(msg.Height)
	if imgW == 0 {
		imgW = curW
	}
	if imgH == 0 {
		imgH = curH
	}
	if imgW == 0 {
		imgW = uint32(win.Width)
	}
	if imgH == 0 {
		imgH = uint32(win.Height)
	}

	dispatchGesture := func(fn func(context.Context) error) (<-chan AckMessage, uint64) {
		resCh := s.inputQueue.SubmitGestureCtx(attachCtx, fn)
		go forwardWDAInputAck(msg.ID, resCh, ch, onDone)
		return ch, lastID
	}
	dispatchDiscrete := func(fn func(context.Context) error) (<-chan AckMessage, uint64) {
		resCh := s.inputQueue.SubmitDiscreteCtx(attachCtx, fn)
		go forwardWDAInputAck(msg.ID, resCh, ch, onDone)
		return ch, lastID
	}

	switch msg.Op {
	case "touch":
		now := s.nowFn()
		gt := s.gestureTrackerFor(clientID)
		switch msg.Action {
		case "down":
			gt.OnDown(msg.PointerID, msg.X, msg.Y, imgW, imgH, now)
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "move":
			gt.OnMove(msg.PointerID, msg.X, msg.Y, now)
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "cancel":
			gt.Reset()
			return reply(AckMessage{ID: msg.ID, OK: true})
		case "up":
			cg, ok, err := gt.OnUp(msg.PointerID, msg.X, msg.Y, now, win)
			if err != nil {
				ae := envelope.As(err)
				return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
			}
			if !ok {
				// Orphan up without down: treat as a single tap at (x, y).
				cg, err = wda.CompilePointerGesture([]wda.Point{
					{X: msg.X, Y: msg.Y, At: now},
					{X: msg.X, Y: msg.Y, At: now.Add(20 * time.Millisecond)},
				}, imgW, imgH, win)
				if err != nil {
					ae := envelope.As(err)
					return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
				}
			}
			return dispatchGesture(func(ctx context.Context) error {
				return s.cfg.Source.PerformActions(ctx, s.cfg.SessionID, cg.Steps, win)
			})
		default:
			return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeInvalidInput, Message: "unknown touch action"})
		}

	case "tap":
		now := s.nowFn()
		cg, err := wda.CompilePointerGesture([]wda.Point{
			{X: msg.X, Y: msg.Y, At: now},
			{X: msg.X, Y: msg.Y, At: now.Add(30 * time.Millisecond)},
		}, imgW, imgH, win)
		if err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
		return dispatchGesture(func(ctx context.Context) error {
			return s.cfg.Source.PerformActions(ctx, s.cfg.SessionID, cg.Steps, win)
		})

	case "long_press":
		now := s.nowFn()
		cg, err := wda.CompilePointerGesture([]wda.Point{
			{X: msg.X, Y: msg.Y, At: now},
			{X: msg.X, Y: msg.Y, At: now.Add(500 * time.Millisecond)},
		}, imgW, imgH, win)
		if err != nil {
			ae := envelope.As(err)
			return reply(AckMessage{ID: msg.ID, OK: false, Code: ae.Code, Message: ae.Message})
		}
		return dispatchGesture(func(ctx context.Context) error {
			return s.cfg.Source.PerformActions(ctx, s.cfg.SessionID, cg.Steps, win)
		})

	case "text":
		text := msg.Text
		return dispatchDiscrete(func(ctx context.Context) error {
			return s.cfg.Source.Keys(ctx, s.cfg.SessionID, text)
		})

	case "home":
		return dispatchDiscrete(func(ctx context.Context) error {
			return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonHome)
		})

	case "volume_up":
		return dispatchDiscrete(func(ctx context.Context) error {
			return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonVolumeUp)
		})

	case "volume_down":
		return dispatchDiscrete(func(ctx context.Context) error {
			return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonVolumeDown)
		})

	case "lock":
		return dispatchDiscrete(func(ctx context.Context) error {
			return s.cfg.Source.Lock(ctx, s.cfg.SessionID)
		})

	case "key":
		// Support `device-slot screen key HOME|VOLUME_UP|VOLUME_DOWN|POWER|SLEEP|WAKEUP`
		// over iOS MJPEG screen sessions: ack "down" immediately and execute
		// once on "up" (or empty action) so down+up pairs trigger a single press.
		if msg.Action == "down" {
			return reply(AckMessage{ID: msg.ID, OK: true})
		}
		var fn func(context.Context) error
		switch msg.Keycode {
		case 3: // HOME
			fn = func(ctx context.Context) error { return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonHome) }
		case 24: // VOLUME_UP
			fn = func(ctx context.Context) error {
				return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonVolumeUp)
			}
		case 25: // VOLUME_DOWN
			fn = func(ctx context.Context) error {
				return s.cfg.Source.PressButton(ctx, s.cfg.SessionID, wda.ButtonVolumeDown)
			}
		case 26, 223: // POWER / SLEEP
			fn = func(ctx context.Context) error { return s.cfg.Source.Lock(ctx, s.cfg.SessionID) }
		case 224: // WAKEUP
			fn = func(ctx context.Context) error { return s.cfg.Source.Unlock(ctx, s.cfg.SessionID) }
		default:
			return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeCapabilityUnsupported, Message: "keycode unsupported on iOS WDA screen"})
		}
		return dispatchDiscrete(fn)

	default:
		return reply(AckMessage{ID: msg.ID, OK: false, Code: envelope.CodeCapabilityUnsupported, Message: "input op unsupported on iOS WDA screen"})
	}
}

func forwardWDAInputAck(id uint64, resCh <-chan error, ackCh chan<- AckMessage, onDone func()) {
	err := <-resCh
	if onDone != nil {
		onDone()
	}
	if err != nil {
		ae := envelope.As(err)
		ackCh <- AckMessage{ID: id, OK: false, Code: ae.Code, Message: ae.Message}
		return
	}
	ackCh <- AckMessage{ID: id, OK: true}
}

// --- Local AF_UNIX screen.sock server for MJPEGSession ---

// MJPEGSocketServer serves one MJPEGSession speaking device-slot-screen/2 over
// a 0600 AF_UNIX screen.sock inside a 0500 per-lease directory (used by local
// tests and M5 simulator verification).
type MJPEGSocketServer struct {
	*unixConnServer
	session *MJPEGSession
}

// StartMJPEGSocketServer binds AF_UNIX screen.sock and serves sess.
func StartMJPEGSocketServer(stateDir, leaseID, explicitPath string, sess *MJPEGSession) (*MJPEGSocketServer, error) {
	if sess == nil {
		return nil, envelope.New(envelope.CodeInternal, "MJPEG socket server requires an MJPEGSession")
	}
	u, err := startUnixConnServer(stateDir, leaseID, explicitPath)
	if err != nil {
		return nil, err
	}
	srv := &MJPEGSocketServer{unixConnServer: u, session: sess}
	srv.wg.Add(2)
	go runUnixConnAccept(srv.unixConnServer, func(nc net.Conn) { handleMJPEGSocketConn(srv, nc) })
	go func() {
		defer srv.wg.Done()
		select {
		case <-sess.Done():
			stopUnixConnServer(srv.unixConnServer)
		case <-srv.ctx.Done():
		}
	}()
	return srv, nil
}

// Close closes the listener, active connections, and removes screen.sock.
func (s *MJPEGSocketServer) Close() error {
	return closeUnixConnServer(s.unixConnServer, nil)
}

func handleMJPEGSocketConn(s *MJPEGSocketServer, conn net.Conn) {
	var writeMu sync.Mutex
	writeJSON := func(typ RecordType, v any) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		return WriteJSONRecord(conn, typ, v)
	}
	writeVideo := func(dst []byte, vf VideoFrame) ([]byte, error) {
		raw, err := encodeVideoRecordBytesInto(dst, vf)
		if err != nil {
			return dst, err
		}
		if cap(raw) <= maxReuseVideoBuf {
			dst = raw
		}
		writeMu.Lock()
		_, err = conn.Write(raw)
		writeMu.Unlock()
		return dst, err
	}

	hello := s.session.Info()
	if err := writeJSON(RecordHello, hello); err != nil {
		return
	}
	var sentEpoch atomic.Uint32
	sentEpoch.Store(hello.Epoch)

	connCtx, connCancel := context.WithCancel(s.ctx)
	defer connCancel()

	var (
		subMu     sync.Mutex
		activeSub *MJPEGSubscriber
		subDone   chan struct{}
		clientID  uint64
		lastID    uint64
		inputWG   sync.WaitGroup
	)
	stopSub := func() {
		inputWG.Wait()
		subMu.Lock()
		sub, done := activeSub, subDone
		activeSub, subDone = nil, nil
		subMu.Unlock()
		if sub != nil {
			s.session.Unsubscribe(sub)
			if done != nil {
				<-done
			}
		}
	}
	defer stopSub()

	startSub := func(shotOnly, fresh bool) error {
		stopSub()
		sub, err := s.session.Subscribe(shotOnly, fresh)
		if err != nil {
			ae := envelope.As(err)
			_ = writeJSON(RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
			return err
		}
		done := make(chan struct{})
		subMu.Lock()
		activeSub, subDone = sub, done
		if clientID == 0 {
			clientID = sub.id
		}
		subMu.Unlock()
		go func() {
			defer close(done)
			var videoBuf []byte
			for {
				ev, ok := sub.NextEvent(connCtx)
				if !ok {
					return
				}
				switch {
				case ev.Hello != nil:
					if ev.Hello.Epoch > sentEpoch.Load() {
						if err := writeJSON(RecordHello, *ev.Hello); err != nil {
							connCancel()
							return
						}
						sentEpoch.Store(ev.Hello.Epoch)
					}
				case ev.Video != nil:
					if ev.Video.Epoch > sentEpoch.Load() {
						nh := s.session.Info()
						if nh.Epoch < ev.Video.Epoch {
							nh.Epoch = ev.Video.Epoch
						}
						if err := writeJSON(RecordHello, nh); err != nil {
							connCancel()
							return
						}
						sentEpoch.Store(nh.Epoch)
					}
					var err error
					videoBuf, err = writeVideo(videoBuf, *ev.Video)
					if err != nil {
						connCancel()
						return
					}
				case ev.End != nil:
					_ = writeJSON(RecordEnd, *ev.End)
					if shotOnly {
						return
					}
					connCancel()
					_ = conn.Close()
					return
				}
			}
		}()
		return nil
	}

	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			return
		}
		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if err := DecodeJSONRecord(rec.Body, &ctrl); err != nil {
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeInvalidInput, Message: "malformed control record"})
				continue
			}
			switch ctrl.Op {
			case "stream":
				if err := startSub(false, ctrl.Fresh); err != nil {
					return
				}
			case "shot":
				if err := startSub(true, ctrl.Fresh); err != nil {
					return
				}
			case "credit":
				subMu.Lock()
				sub := activeSub
				subMu.Unlock()
				if sub != nil {
					if ctrl.RTTMs > 0 {
						sub.UpdateRTT(time.Duration(ctrl.RTTMs) * time.Millisecond)
					}
					if ctrl.Seq > 0 {
						sub.OnCredit(ctrl.Seq)
					}
				}
			case "echo":
				if err := writeJSON(RecordAck, AckMessage{OK: true, EchoNonce: ctrl.Nonce}); err != nil {
					return
				}
			default:
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeServiceNotAllowed, Message: "unknown control op " + ctrl.Op})
			}
		case RecordAck:
			var ack AckMessage
			if err := DecodeJSONRecord(rec.Body, &ack); err == nil && ack.Seq > 0 {
				subMu.Lock()
				sub := activeSub
				subMu.Unlock()
				if sub != nil {
					sub.OnCredit(ack.Seq)
				}
			}
		case RecordInput:
			var in InputMessage
			if err := DecodeJSONRecord(rec.Body, &in); err != nil {
				_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeInvalidInput, Message: "malformed input record"})
				continue
			}
			subMu.Lock()
			cid := clientID
			if cid == 0 {
				s.session.mu.Lock()
				s.session.nextSubID++
				cid = s.session.nextSubID
				s.session.mu.Unlock()
				clientID = cid
			}
			subMu.Unlock()
			inputWG.Add(1)
			ackCh, nextID := s.session.SubmitInputCtx(connCtx, cid, lastID, in, nil)
			lastID = nextID
			go func(ch <-chan AckMessage) {
				defer inputWG.Done()
				ack := <-ch
				if err := writeJSON(RecordAck, ack); err != nil {
					_ = conn.Close()
				}
			}(ackCh)
		default:
			_ = writeJSON(RecordAck, AckMessage{OK: false, Code: envelope.CodeServiceNotAllowed, Message: "unsupported record type"})
		}
	}
}
