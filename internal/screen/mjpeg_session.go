package screen

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/wda"
)

// DefaultMJPEGKeepaliveInterval is the 1 Hz keepalive cadence when consecutive
// MJPEG frames are byte-identical (v1.0.0 spec §6, matrix row M2).
const DefaultMJPEGKeepaliveInterval = 1 * time.Second

// maxReuseVideoBuf caps per-writer scratch buffer retention so an occasional
// oversized JPEG frame does not pin a multi-megabyte buffer permanently.
const maxReuseVideoBuf = 512 * 1024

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
	// Moving says that Video is live and not the picture sent before it.
	Moving bool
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

func (sub *MJPEGSubscriber) popLocked() (MJPEGEvent, bool) {
	if sub.pendingHello != nil {
		h := sub.pendingHello
		sub.pendingHello = nil
		return MJPEGEvent{Hello: h}, true
	}
	if sub.pendingFrame != nil {
		if !sub.shotOnly && !sub.closed && !sub.credits.CanSend() {
			return MJPEGEvent{}, false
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
		return MJPEGEvent{Video: &vf, Moving: !sub.shotOnly && !sub.pendingStill}, true
	}
	if sub.pendingEnd != nil {
		e := sub.pendingEnd
		sub.pendingEnd = nil
		sub.lastSentData = nil
		sub.closed = true
		return MJPEGEvent{End: e}, true
	}
	return MJPEGEvent{}, false
}

// NextEvent pops the next event for this subscriber, respecting credit pacing
// for live video frames (depth-1 mailbox overwrites while waiting for credit).
func (sub *MJPEGSubscriber) NextEvent(ctx context.Context) (MJPEGEvent, bool) {
	for {
		sub.mu.Lock()
		if ev, ok := sub.popLocked(); ok {
			sub.mu.Unlock()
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

// MJPEGSession is one WDA MJPEG stream and who watches it (v1.0.0 spec §6):
// WebDriverAgent takes screenshots for as long as it runs.
type MJPEGSession struct {
	cfg       IOSScreenConfig
	nowFn     func() time.Time
	keepalive time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu        sync.Mutex
	closed    bool
	endCode   envelope.Code
	endMsg    string
	epoch     uint32
	width     uint32
	height    uint32
	lastFrame *mjpegCapturedFrame
	changedAt time.Time // when the picture last changed
	nextSubID uint64
	subs      map[uint64]*MJPEGSubscriber

	closedFlag        atomic.Bool
	nextSeq           atomic.Uint64
	mailboxOverwrites atomic.Uint64
	identicalSkipped  atomic.Uint64
	keepalivesSent    atomic.Uint64

	wg        sync.WaitGroup
	closeOnce sync.Once
}

// StartMJPEGSession reads MJPEG frames from cfg.WDA until ctx or the session
// ends.
func StartMJPEGSession(ctx context.Context, cfg IOSScreenConfig) (*MJPEGSession, error) {
	if cfg.WDA == nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "an iOS screen requires WebDriverAgent")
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

	initW, initH := cfg.InitialWidth, cfg.InitialHeight
	if initW == 0 {
		initW = uint32(max(cfg.Window.Width, 0))
	}
	if initH == 0 {
		initH = uint32(max(cfg.Window.Height, 0))
	}

	runCtx, cancel := context.WithCancel(ctx)
	s := &MJPEGSession{
		cfg:       cfg,
		nowFn:     nowFn,
		keepalive: ka,
		ctx:       runCtx,
		cancel:    cancel,
		done:      make(chan struct{}),
		epoch:     1,
		width:     initW,
		height:    initH,
		subs:      make(map[uint64]*MJPEGSubscriber),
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
	initCredits := uint32(ComputeCreditWindow(0, CreditCadenceDirect, s.creditRate()))
	if s.cfg.InitialCreditWindow > 0 {
		initCredits = uint32(s.cfg.InitialCreditWindow)
	}
	return iosHello(s.cfg, CodecMJPEG, epoch, w, h, initCredits)
}

// creditRate is the rate that credit windows are sized for.
func (s *MJPEGSession) creditRate() int {
	if s.cfg.rate > 0 {
		return s.cfg.rate
	}
	return 30 // no preset was applied
}

// Close ends the MJPEG session, notifies subscribers and joins its loops.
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
		initWin = ComputeCreditWindow(0, CreditCadenceDirect, s.creditRate())
	}
	sub := &MJPEGSubscriber{
		id:        id,
		session:   s,
		shotOnly:  shotOnly,
		waitFresh: fresh,
		credits:   NewCreditWindow(initWin, s.creditRate()),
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

// Unsubscribe ends sub's stream.
func (s *MJPEGSession) Unsubscribe(sub *MJPEGSubscriber) {
	if sub == nil {
		return
	}
	s.mu.Lock()
	delete(s.subs, sub.id)
	s.mu.Unlock()
	sub.mu.Lock()
	sub.closed = true
	sub.pendingFrame = nil // its successor begins with the newest one
	sub.lastSentData = nil
	sub.mu.Unlock()
	sub.signal()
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
		nh := iosHello(s.cfg, CodecMJPEG, curEpoch, curW, curH, uint32(ComputeCreditWindow(0, CreditCadenceDirect, s.creditRate())))
		newHello = &nh
	}
	var stackSubs [4]*MJPEGSubscriber
	subs := stackSubs[:0]
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	s.mu.Unlock()

	if epochChanged {
		if s.cfg.onTurn != nil {
			go s.cfg.onTurn()
		}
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

func (s *MJPEGSession) runMJPEGLoop() {
	defer s.wg.Done()
	// *wda.Client guarantees each JPEGFrame.Data is freshly allocated per part
	// and never reused after onFrame returns; other WDA implementations
	// take the defensive copy path to prevent buffer aliasing.
	_, ownedFrames := s.cfg.WDA.(*wda.Client)
	err := s.cfg.WDA.StreamMJPEG(s.ctx, func(f wda.JPEGFrame) bool {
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
