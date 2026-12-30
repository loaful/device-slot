package screen

import (
	"bytes"
	"context"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// VideoSource makes H.264 of an iOS screen.
type VideoSource interface {
	// Start begins to encode under the ceilings of opt. What it returns lives
	// until Close, not only as long as ctx. Once ctx is over Start returns
	// without delay, and nothing that it began is left.
	Start(ctx context.Context, opt EncoderOptions) (VideoEncoder, error)
	// Pairs reports whether two encoders of the device can run at a time.
	Pairs() bool
}

// VideoEncoder is one running encoder.
type VideoEncoder interface {
	// Next returns the next frame, in the order they were encoded, and an error
	// once the encoder is over. A still screen may have none for minutes.
	Next() (EncodedFrame, error)
	// KeyFrame asks for a keyframe, also of a still screen, and does not wait
	// for it.
	KeyFrame()
	// Close ends the encoder, with its process, before it returns. Next fails
	// then, also one that waits. It may be called again.
	Close()
}

// EncodedFrame is one H.264 frame in Annex B.
type EncodedFrame struct {
	Width, Height uint32
	Config        []byte // SPS and PPS that hold from this frame on, a keyframe; nil: as before
	Key           bool
	PTS           uint64 // in microseconds
	Data          []byte
}

// VideoError is why there is no H.264, in a word that the Caller may read
// (HelloMessage.Fallback).
type VideoError struct {
	Reason string
	Err    error // for the Host alone
}

func (e *VideoError) Error() string {
	if e.Err == nil {
		return e.Reason
	}
	return e.Reason + ": " + e.Err.Error()
}

func (e *VideoError) Unwrap() error { return e.Err }

// IOSScreenConfig is the screen of an iOS device whose WebDriverAgent runs.
type IOSScreenConfig struct {
	WDA        WDA
	SessionID  string
	Rights     Rights
	DeviceKind string // DeviceKindSimulator | DeviceKindPhysical
	DeviceName string
	Window     wda.WindowSize
	// Video makes the picture; without it, and once it has failed, the picture
	// is the MJPEG stream of WebDriverAgent.
	Video VideoSource
	// OnFallback hears once why the screen gave up H.264.
	OnFallback func(err *VideoError)

	InitialWidth        uint32
	InitialHeight       uint32
	DeviceWidth         uint32
	DeviceHeight        uint32
	CheckActive         func() error
	Now                 func() time.Time
	KeepaliveInterval   time.Duration
	InitialCreditWindow int

	// Of one capture.
	onTurn   func() // the device was turned
	gen      uint64
	fallback string
	rate     int // pictures a second asked of WebDriverAgent
}

func iosHello(cfg IOSScreenConfig, codec string, epoch, w, h, credits uint32) HelloMessage {
	var ops []string
	if cfg.Rights.AllowsInput() {
		ops = IOSInputOps()
	}
	dw, dh := alignDeviceDims(cfg.DeviceWidth, cfg.DeviceHeight, w, h)
	return HelloMessage{
		Protocol:       WireProtocol,
		Rights:         cfg.Rights,
		Codec:          codec,
		Fallback:       cfg.fallback,
		Platform:       PlatformIOS,
		DeviceKind:     cfg.DeviceKind,
		Input:          ops,
		Epoch:          epoch,
		Width:          w,
		Height:         h,
		DeviceWidth:    dw,
		DeviceHeight:   dh,
		DeviceName:     cfg.DeviceName,
		InitialCredits: credits,
		StreamGen:      FormatStreamGen(max(cfg.gen, 1)),
	}
}

// videoStart bounds the time until an encoder's first frame. The first one after
// a simulator has booted took 2.8 s and, on a busy Mac, more than 8; later ones
// 0.6 s. The Caller waits laneOpenTimeout for a screen.
const videoStart = 12 * time.Second

// iosSource takes the picture from the encoder, or from WebDriverAgent when
// there is no H.264, and gives every input to WebDriverAgent. An encoder that
// ends by itself is started again once in a lease: after that it is no longer
// trusted.
type iosSource struct {
	cfg    IOSScreenConfig
	input  *wdaInput
	ctx    context.Context // of the lease
	cancel context.CancelFunc

	mu       sync.Mutex
	fallback *VideoError    // why there is no H.264, nil: there is
	broke    int            // encoders that ended by themselves
	nextID   uint64         // of the clients: a gesture belongs to one of the lease
	starting sync.WaitGroup // captures; none is added once ctx is over
	closing  sync.Once
}

// NewIOSHostScreen returns the screen of cfg's device. Close ends everything
// that runs for it before it returns.
func NewIOSHostScreen(cfg IOSScreenConfig) (*HostScreen, error) {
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
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &iosSource{cfg: cfg, ctx: ctx, cancel: cancel, input: newWDAInput(ctx, cfg)}
	s.cfg.Window, s.cfg.onTurn = s.input.win, s.input.refresh
	if cfg.Video == nil {
		s.giveUp(&VideoError{Reason: FallbackVideoMissing})
	}
	return &HostScreen{src: s}, nil
}

// h264 reports whether the next capture is to be H.264.
func (s *iosSource) h264() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fallback == nil
}

// giveUp makes every later capture MJPEG.
func (s *iosSource) giveUp(why *VideoError) {
	s.mu.Lock()
	first := s.fallback == nil
	if first {
		s.fallback = why
	}
	s.mu.Unlock()
	if first && s.cfg.OnFallback != nil {
		s.cfg.OnFallback(why)
	}
}

func (s *iosSource) newClient() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	return s.nextID
}

// differ: MJPEG has two presets, one of them for every route but a direct one.
func (s *iosSource) differ(asked tunnel.ScreenOpenRequest, a, b PathClass) bool {
	if s.h264() {
		return encodersDiffer(asked, a, b)
	}
	return (a == PathDirect) != (b == PathDirect)
}

// begin bounds the start of a capture by the lease as well, whose close waits
// for it.
func (s *iosSource) begin(ctx context.Context) (context.Context, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, nil, errScreenClosed
	}
	s.starting.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		s.starting.Done()
	}, nil
}

func (s *iosSource) start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if s.h264() {
		c, err := s.startVideo(ctx, lane, gen, tier)
		if err == nil || ctx.Err() != nil {
			return c, err
		}
		s.giveUp(err.(*VideoError))
	}
	return s.startMJPEG(ctx, lane, gen, tier)
}

// pairs: there is one MJPEG stream, and its tier is a setting of it.
func (s *iosSource) pairs() bool { return s.h264() && s.cfg.Video.Pairs() }

func (s *iosSource) beside(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	if !s.pairs() {
		return nil, errOneEncoder
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return s.startVideo(ctx, lane, gen, tier)
}

func (s *iosSource) ready(context.Context, *tunnel.ScreenLane, PathClass) {}
func (s *iosSource) unready()                                             {}

// close leaves nothing running: no input reaches WebDriverAgent afterwards, no
// stream of it is read, and no encoder is left.
func (s *iosSource) close(running []hostCapture, reason envelope.Code) {
	s.closing.Do(func() {
		s.mu.Lock()
		s.cancel()
		s.mu.Unlock()
		s.starting.Wait()
		s.input.queue.Close(envelope.New(reason, "access revoked"))
		for _, c := range running {
			c.(interface{ end(envelope.Code, string) }).end(reason, "access revoked")
		}
	})
}

// wdaClient is the half of a capture that takes its inputs.
type wdaClient struct {
	src      *iosSource
	inflight sync.WaitGroup // inputs that WebDriverAgent may still run
}

func (c *wdaClient) newClient() uint64 { return c.src.newClient() }

func (c *wdaClient) ReleaseClientInputs(client uint64) { c.src.input.release(client) }

func (c *wdaClient) put(ctx context.Context, client, lastID uint64, in InputMessage, at pictureSize) (<-chan AckMessage, uint64) {
	c.inflight.Add(1)
	return c.src.input.submit(ctx, client, lastID, in, at, c.inflight.Done)
}

// leave drops what client queued and waits for what runs.
func (c *wdaClient) leave(client uint64) {
	c.src.input.queue.DrainCancelled()
	c.src.input.release(client)
	c.inflight.Wait()
}

// --- H.264 ---

type videoCapture struct {
	wdaClient
	feed   *videoFeed
	enc    VideoEncoder
	done   chan struct{}
	pumped chan struct{}
}

// startVideo returns once the encoder has sent its first frame, which tells the
// size of the picture. An error other than the end of ctx is a *VideoError.
func (s *iosSource) startVideo(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	opt, err := ResolveEncoderOptions(tier, lane.Asked)
	if err != nil {
		return nil, &VideoError{Reason: FallbackVideoFailed, Err: err}
	}
	enc, err := s.cfg.Video.Start(ctx, opt)
	if err != nil {
		return nil, asVideoError(err)
	}
	type first struct {
		f   EncodedFrame
		err error
	}
	got := make(chan first, 1)
	go func() {
		f, err := enc.Next()
		got <- first{f, err}
	}()
	var one first
	t := time.NewTimer(videoStart)
	defer t.Stop()
	select {
	case one = <-got:
	case <-t.C:
		one.err = envelope.New(envelope.CodeSlotOffline, "no picture within %v", videoStart)
	case <-ctx.Done():
		one.err = ctx.Err()
	}
	if one.err == nil && (!one.f.Key || len(one.f.Config) == 0) {
		one.err = envelope.New(envelope.CodeInternal, "the picture does not begin with a keyframe")
	}
	if one.err != nil {
		enc.Close()
		return nil, asVideoError(one.err)
	}
	c := &videoCapture{wdaClient: wdaClient{src: s}, enc: enc, done: make(chan struct{}), pumped: make(chan struct{})}
	c.feed = newVideoFeed(opt.MaxFPS, s.cfg.InitialCreditWindow, 0, s.cfg.Now)
	c.feed.sameEpoch = true
	c.feed.gop = NewGOPCache(one.f.Width, one.f.Height, 0)
	c.feed.askKey = enc.KeyFrame
	cfg := s.cfg
	cfg.gen = gen
	c.feed.hello = func(epoch, w, h, credits uint32) HelloMessage {
		return iosHello(cfg, CodecH264, epoch, w, h, credits)
	}
	c.take(one.f)
	go c.pump()
	return c, nil
}

func asVideoError(err error) *VideoError {
	if ve, ok := err.(*VideoError); ok {
		return ve
	}
	return &VideoError{Reason: FallbackVideoFailed, Err: err}
}

func (c *videoCapture) take(f EncodedFrame) {
	if f.Config != nil {
		if _, w, h := c.feed.geometry(); f.Width != w || f.Height != h {
			c.feed.onSession(f.Width, f.Height)
			go c.src.input.refresh()
		}
		if !bytes.Equal(c.feed.gop.config, f.Config) { // of this goroutine alone
			c.feed.onConfig(f.Config)
		}
	}
	c.feed.onFrame(f.PTS, f.Key, f.Data)
}

func (c *videoCapture) pump() {
	defer close(c.pumped)
	for {
		f, err := c.enc.Next()
		if err != nil {
			// The next capture starts once this one is over: what it is to be is
			// settled before.
			c.shut(EndMessage{Code: envelope.CodeSlotOffline, Message: "the encoder ended"}, true, func() { c.src.encoderBroke(err) })
			return
		}
		c.take(f)
	}
}

func (s *iosSource) encoderBroke(err error) {
	s.mu.Lock()
	s.broke++
	again := s.broke == 1
	s.mu.Unlock()
	if !again {
		s.giveUp(asVideoError(err))
	}
}

// shut ends the picture for who watches it, once, and does then before that is
// known.
func (c *videoCapture) shut(end EndMessage, lost bool, then func()) {
	subs, first := c.feed.shut(end, lost)
	if !first {
		return
	}
	if then != nil {
		then()
	}
	for _, sub := range subs {
		sub.closeWithEnd(&end)
	}
	close(c.done)
}

func (c *videoCapture) end(code envelope.Code, msg string) {
	c.shut(EndMessage{Code: code, Message: msg}, false, nil)
	c.enc.Close()
	<-c.pumped
}

func (c *videoCapture) Info() HelloMessage    { return c.feed.info() }
func (c *videoCapture) Done() <-chan struct{} { return c.done }

func (c *videoCapture) ended() (EndMessage, bool) {
	end, _, lost := c.feed.ended()
	return end, lost && c.src.ctx.Err() == nil
}

func (c *videoCapture) subscribe(shotOnly, fresh bool, prev hostSub) (hostSub, error) {
	return c.feed.attach(shotOnly, fresh, prev)
}

func (c *videoCapture) unsubscribe(sub hostSub) { c.feed.retire(sub.(*Subscriber)) }

func (c *videoCapture) submit(ctx context.Context, client, lastID uint64, in InputMessage) (<-chan AckMessage, uint64) {
	epoch, w, h := c.feed.geometry()
	return c.put(ctx, client, lastID, in, pictureSize{epoch, w, h})
}

func (c *videoCapture) idle() (time.Time, bool) { return c.feed.lastFrame(), c.src.input.pressed() }

func (c *videoCapture) detach(client uint64, reason envelope.Code) {
	c.leave(client)
	c.end(reason, "screen session closed")
}

// --- MJPEG ---

type mjpegCapture struct {
	wdaClient
	*MJPEGSession
	link tunnel.ScreenLink
}

func (s *iosSource) startMJPEG(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	path := lane.Link.Path()
	switch {
	case tier != PathDirect:
		path = tunnel.PathRelay
	case tunnel.RelayTier(path):
		path = tunnel.PathDirectP2P
	}
	preset := wda.PresetForPath(path)
	apply := func() error { return s.cfg.WDA.ApplyMJPEGSettings(ctx, s.cfg.SessionID, preset) }
	err := apply()
	if err != nil {
		select {
		case <-time.After(50 * time.Millisecond):
			err = apply()
		case <-ctx.Done():
		}
	}
	if err != nil {
		code := envelope.CodeCapabilityUnsupported
		if ctx.Err() != nil {
			code = envelope.CodePreempted
		} else if ae := envelope.As(err); ae.Code != "" && ae.Code != envelope.CodeInternal {
			code = ae.Code
		}
		return nil, envelope.New(code, "wda_unavailable(preset_failed)")
	}
	cfg := s.cfg
	s.mu.Lock()
	if s.fallback != nil {
		cfg.fallback = s.fallback.Reason
	}
	s.mu.Unlock()
	cfg.gen, cfg.rate = gen, preset.Framerate
	m, err := StartMJPEGSession(s.ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &mjpegCapture{wdaClient: wdaClient{src: s}, MJPEGSession: m, link: lane.Link}, nil
}

func (c *mjpegCapture) end(code envelope.Code, msg string) { _ = c.CloseWithReason(code, msg) }

func (c *mjpegCapture) ended() (EndMessage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return EndMessage{Code: c.endCode, Message: c.endMsg}, false
}

func (c *mjpegCapture) subscribe(shotOnly, fresh bool, prev hostSub) (hostSub, error) {
	sub, err := c.Subscribe(shotOnly, fresh)
	if err != nil {
		return nil, err
	}
	if p, ok := prev.(mjpegSub); ok {
		// A new request keeps what is still in flight charged.
		sub.credits.inherit(p.credits)
	}
	hello := c.Info() // of the frame that may be queued already
	sub.mu.Lock()
	if sub.pendingHello == nil {
		sub.pendingHello = &hello
	}
	sub.mu.Unlock()
	return mjpegSub{sub, c.link}, nil
}

func (c *mjpegCapture) unsubscribe(sub hostSub) { c.Unsubscribe(sub.(mjpegSub).MJPEGSubscriber) }

func (c *mjpegCapture) submit(ctx context.Context, client, lastID uint64, in InputMessage) (<-chan AckMessage, uint64) {
	c.mu.Lock()
	at := pictureSize{c.epoch, c.width, c.height}
	c.mu.Unlock()
	return c.put(ctx, client, lastID, in, at)
}

func (c *mjpegCapture) idle() (time.Time, bool) {
	c.mu.Lock()
	since := c.changedAt
	c.mu.Unlock()
	return since, c.src.input.pressed()
}

func (c *mjpegCapture) detach(client uint64, reason envelope.Code) {
	c.leave(client)
	c.end(reason, "screen session closed")
}

type mjpegSub struct {
	*MJPEGSubscriber
	link tunnel.ScreenLink
}

// next encodes a moving picture again for the way that serves now: a direct
// route goes from the local network to another way, and back, under a capture
// that stays. The local network has room for the picture as it came.
func (s mjpegSub) next(ctx context.Context) (subscriberEvent, bool) {
	ev, ok := s.NextEvent(ctx)
	if path := s.link.Path(); ev.Moving && path != tunnel.PathDirectLAN {
		ev.Video.AnnexB = recompressJPEG(ev.Video.AnnexB, wda.PresetForPath(path).Quality)
	}
	return subscriberEvent{hello: ev.Hello, video: ev.Video, end: ev.End}, ok
}

func (s mjpegSub) keyWaits() bool { return false }

// lost: each picture is a group of its own, so only that one is gone.
func (s mjpegSub) lost() { s.credits.Unsend() }

// behind: every JPEG is complete, so a slow path only shows fewer of them.
func (s mjpegSub) behind() time.Duration { return 0 }
func (s mjpegSub) forgive()              {}
