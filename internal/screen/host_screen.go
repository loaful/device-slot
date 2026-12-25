package screen

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// A capture that the device side ended (scrcpy-server died, its stream broke)
// is started again at most maxCaptureRestarts times per captureRestartWindow,
// so a device that cannot hold a capture ends the screen instead of looping.
const (
	maxCaptureRestarts   = 3
	captureRestartWindow = time.Minute
	captureRetryDelay    = 250 * time.Millisecond
)

// hostSub is one subscription to a capture.
type hostSub interface {
	next(ctx context.Context) (subscriberEvent, bool)
	OnCredit(seq uint64)
	UpdateRTT(rtt time.Duration)
	SetCadence(cadence time.Duration)
	// keyWaits reports a keyframe that is queued behind what is being written.
	keyWaits() bool
	// lost says that a group was given up: the subscription goes on from a new
	// keyframe.
	lost()
	// behind is how far the path fell behind the picture while it carried it
	// (lagMeter). forgive forgets that: another route carries it now.
	behind() time.Duration
	forgive()
}

// hostCapture is one running capture as a lane serves it.
type hostCapture interface {
	Info() HelloMessage
	Done() <-chan struct{}
	// ended is why the capture is over, and whether the device side ended it
	// under a live lease.
	ended() (end EndMessage, lost bool)
	subscribe(shotOnly, fresh bool, prev hostSub) (hostSub, error)
	// unsubscribe ends sub's stream and keeps the inputs held.
	unsubscribe(sub hostSub)
	newClient() uint64
	submit(ctx context.Context, client, lastID uint64, in InputMessage) (<-chan AckMessage, uint64)
	ReleaseClientInputs(client uint64)
	// idle is since when the screen has not changed, and whether an input is
	// held down.
	idle() (since time.Time, pressed bool)
	// detach ends client's use of the capture: nothing it queued reaches the
	// device any more, and what it held down is released.
	detach(client uint64, reason envelope.Code)
}

// hostSource starts captures of one device.
type hostSource interface {
	// differ reports whether the ceilings of a and b give different pictures.
	differ(asked tunnel.ScreenOpenRequest, a, b PathClass) bool
	// start runs a capture as stream generation gen, under the ceilings of
	// tier.
	start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error)
	// pairs reports whether beside is worth a try.
	pairs() bool
	// beside is start next to a capture that runs or is just ending, and
	// returns once the new one has its first keyframe. It fails on a device
	// that does not run two, which pairs then knows; start works all the same
	// once the other one is gone.
	beside(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error)
	// ready prepares the capture that lane falls to from its direct route, of
	// the given tier, so that it starts faster. unready gives that up at the
	// end of the lane.
	ready(ctx context.Context, lane *tunnel.ScreenLane, tier PathClass)
	unready()
	// close ends the source for good, with the captures that still run. It
	// does not wait: the lease owner's WaitCleanup does.
	close(running []hostCapture, reason envelope.Code)
}

// HostScreen owns the one screen of a lease on the Host. It serves one lane at
// a time and starts one capture after the other below it: a lane does not
// notice a route, and it sees a new capture as a new stream generation. Close,
// which the driver registers with the gate, ends it for good.
type HostScreen struct {
	src     hostSource
	serveMu sync.Mutex  // one lane at a time
	slow    atomic.Bool // the relay did not carry its picture, and gets PathSlow's until the lease ends

	mu       sync.Mutex
	closed   bool
	running  []hostCapture // two while one takes over from the other
	gen      uint64
	restarts []time.Time // admitted within captureRestartWindow
}

// Serve is the lane's tunnel.ScreenHostHandler. The driver has closed the lane
// before it.
func (h *HostScreen) Serve(ctx context.Context, lane *tunnel.ScreenLane) error {
	h.serveMu.Lock()
	defer h.serveMu.Unlock()
	return serveHostLane(ctx, h, lane)
}

// Captures is how many captures the lease has started (tests).
func (h *HostScreen) Captures() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen
}

func (h *HostScreen) admitRestart(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.restarts = slices.DeleteFunc(h.restarts, func(t time.Time) bool { return now.Sub(t) >= captureRestartWindow })
	if h.closed || len(h.restarts) >= maxCaptureRestarts {
		return false
	}
	h.restarts = append(h.restarts, now)
	return true
}

var errScreenClosed = envelope.New(envelope.CodePreempted, "screen capture is closed")

type startCapture func(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error)

// start runs a capture that how starts, as the next stream generation.
func (h *HostScreen) start(ctx context.Context, how startCapture, lane *tunnel.ScreenLane, tier PathClass) (hostCapture, uint64, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, 0, errScreenClosed
	}
	h.gen++
	gen := h.gen
	h.mu.Unlock()
	c, err := how(ctx, lane, gen, tier)
	if err != nil {
		return nil, 0, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		c.detach(0, envelope.CodePreempted)
		return nil, 0, errScreenClosed
	}
	h.running = append(h.running, c)
	h.mu.Unlock()
	return c, gen, nil
}

func (h *HostScreen) detach(c hostCapture, client uint64, reason envelope.Code) {
	h.mu.Lock()
	h.running = slices.DeleteFunc(h.running, func(r hostCapture) bool { return r == c })
	h.mu.Unlock()
	c.detach(client, reason)
}

// Close ends the screen for good (Owner Stop, lease end): no capture is
// started afterwards. The one that runs is closed off the caller's goroutine,
// so the access barrier never waits for it, but the close is registered with
// the bridge's deferred cleanup before Close returns: the lease owner's
// WaitCleanup joins it before the slot is released.
func (h *HostScreen) Close(reason envelope.Code) {
	if h == nil {
		return
	}
	if reason == "" {
		reason = envelope.CodePreempted
	}
	h.mu.Lock()
	running := h.running
	h.closed, h.running = true, nil
	h.mu.Unlock()
	h.src.close(running, reason)
}

// --- Android ---

// HostScreenConfig configures the screen of an Android device.
type HostScreenConfig struct {
	Bridge              *adbbridge.HostBridge
	StateDir            string
	Now                 func() time.Time
	ConnectTimeout      time.Duration
	TeardownTimeout     time.Duration
	MaxGOPBytes         int
	InitialCreditWindow int
}

// NewHostScreen returns the screen of cfg.Bridge's device.
func NewHostScreen(cfg HostScreenConfig) *HostScreen {
	id, _ := randomSCID() // crypto/rand.Read never fails
	return &HostScreen{src: &androidSource{cfg: cfg, jar: newDeviceJar(cfg.Bridge, cfg.StateDir, fmt.Sprintf("%08x", id), cfg.Now, cfg.TeardownTimeout)}}
}

// androidSource starts one scrcpy-server per capture. While the picture of the
// direct tier runs, a server of the tier below waits on the device: it
// has everything but an encoder, which it starts when it is connected to.
type androidSource struct {
	cfg HostScreenConfig
	jar *deviceJar // of the lease

	single atomic.Bool // the device failed to run two encoders

	mu      sync.Mutex
	closed  bool
	waiting *waitingServer
}

type waitingServer struct {
	launched chan struct{}
	s        *Session // nil when the launch failed
}

// encoderStart bounds the time from a server's answer to its first keyframe.
const encoderStart = time.Second

func (a *androidSource) differ(asked tunnel.ScreenOpenRequest, x, y PathClass) bool {
	of, err := ResolveEncoderOptions(x, asked)
	other, oerr := ResolveEncoderOptions(y, asked)
	return err == nil && oerr == nil && of != other
}

// start waits for the device cleanup of the captures before: afterwards no
// encoder of the lease runs.
func (a *androidSource) start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	b := a.cfg.Bridge
	if err := b.WaitCleanupContext(ctx); err != nil {
		return nil, envelope.New(envelope.CodePreempted, "lease closed during screen start")
	}
	if b.CleanupPending() {
		return nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.LeaseInfo().Serial)
	}
	s, err := a.open(ctx, lane, tier)
	if err != nil {
		return nil, err
	}
	s.setStreamGen(gen)
	return androidCapture{s}, nil
}

func (a *androidSource) pairs() bool { return !a.single.Load() }

var errOneEncoder = envelope.New(envelope.CodeCapabilityUnsupported, "the device runs one encoder at a time")

func (a *androidSource) beside(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	s, err := a.open(ctx, lane, tier)
	if err == nil {
		t := time.NewTimer(encoderStart)
		defer t.Stop()
		select {
		case <-s.firstKey:
			s.setStreamGen(gen)
			return androidCapture{s}, nil
		case <-s.Done():
		case <-t.C:
		case <-ctx.Done():
		}
		s.CloseDeferringDeviceCleanup(envelope.CodeSlotOffline)
		err = errOneEncoder
	}
	if ctx.Err() == nil && a.cfg.Bridge.CheckActive() == nil {
		a.single.Store(true)
	}
	return nil, err
}

// open connects to the server that waits, or to a new one. One waits only while
// the lane is on its direct route, for the tier it falls to.
func (a *androidSource) open(ctx context.Context, lane *tunnel.ScreenLane, tier PathClass) (*Session, error) {
	if tier != PathDirect {
		a.mu.Lock()
		w := a.waiting
		a.waiting = nil
		a.mu.Unlock()
		if w != nil {
			<-w.launched // bounded like every launch, and by the lane
			if w.s != nil {
				err := w.s.connect(ctx)
				if err == nil {
					return w.s, nil
				}
				if !w.s.absent || ctx.Err() != nil {
					return nil, err
				}
			}
		}
	}
	s, err := launchSession(ctx, a.session(lane, tier))
	if err != nil {
		return nil, err
	}
	if err := s.connect(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (a *androidSource) session(lane *tunnel.ScreenLane, tier PathClass) SessionConfig {
	return SessionConfig{
		Bridge:              a.cfg.Bridge,
		jar:                 a.jar,
		StateDir:            a.cfg.StateDir,
		Rights:              Rights(lane.Rights),
		Path:                tier,
		Encoder:             lane.Asked,
		Now:                 a.cfg.Now,
		ConnectTimeout:      a.cfg.ConnectTimeout,
		TeardownTimeout:     a.cfg.TeardownTimeout,
		MaxGOPBytes:         a.cfg.MaxGOPBytes,
		InitialCreditWindow: a.cfg.InitialCreditWindow,
		DeferDeviceCleanup:  true,
	}
}

func (a *androidSource) ready(ctx context.Context, lane *tunnel.ScreenLane, tier PathClass) {
	w := &waitingServer{launched: make(chan struct{})}
	a.mu.Lock()
	if a.closed || a.waiting != nil {
		a.mu.Unlock()
		return
	}
	a.waiting = w
	a.mu.Unlock()
	w.s, _ = launchSession(ctx, a.session(lane, tier)) // without it the fall starts a new one
	close(w.launched)
}

func (a *androidSource) unready() {
	a.mu.Lock()
	w := a.waiting
	a.waiting = nil
	a.mu.Unlock()
	if w == nil {
		return
	}
	a.cfg.Bridge.GoCleanup(func() {
		<-w.launched
		if w.s != nil {
			_ = w.s.cleanDevice()
		}
	})
}

func (a *androidSource) close(running []hostCapture, reason envelope.Code) {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	a.unready()
	for _, c := range running {
		s := c.(androidCapture)
		s.closeInCleanup(reason)
	}
	a.cfg.Bridge.GoCleanup(func() { _ = a.jar.remove() })
}

type androidCapture struct{ *Session }

func (c androidCapture) ended() (EndMessage, bool) {
	c.mu.Lock()
	end := EndMessage{Code: c.endCode, Message: c.endMsg}
	lost := c.captureLost
	c.mu.Unlock()
	return end, lost && c.bridge.CheckActive() == nil
}

func (c androidCapture) subscribe(shotOnly, fresh bool, prev hostSub) (hostSub, error) {
	var (
		sub *Subscriber
		err error
	)
	if p, ok := prev.(*Subscriber); ok {
		// A new request keeps what is still in flight charged.
		sub, err = c.resubscribe(fresh, p)
	} else {
		sub, err = c.Subscribe(shotOnly, fresh)
	}
	if err != nil {
		return nil, err
	}
	return sub, nil
}

func (c androidCapture) unsubscribe(sub hostSub) { c.retireSubscriber(sub.(*Subscriber)) }

func (c androidCapture) newClient() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSubID++
	return c.nextSubID
}

func (c androidCapture) submit(_ context.Context, client, lastID uint64, in InputMessage) (<-chan AckMessage, uint64) {
	return c.SubmitInput(client, lastID, in)
}

func (c androidCapture) idle() (time.Time, bool) {
	c.mu.Lock()
	since := c.lastFrameAt
	c.mu.Unlock()
	return since, c.ctrlWriter.pressed()
}

// clientRetireBound bounds how long the end of a lane waits for a device write
// that is in progress.
const clientRetireBound = 200 * time.Millisecond

func (c androidCapture) detach(client uint64, reason envelope.Code) {
	if client != 0 && !c.ctrlWriter.Retire(client, clientRetireBound) {
		// The control socket is wedged. The barrier closes the device's
		// streams, which unblocks the write, before anything waits for it.
		c.RevokeDataBarrier(envelope.CodeInternal, "screen control socket wedged")
	}
	c.CloseDeferringDeviceCleanup(reason)
}

// --- iOS ---

// NewMJPEGHostScreen returns the screen that serves sess.
func NewMJPEGHostScreen(sess *MJPEGSession) *HostScreen {
	return &HostScreen{src: mjpegSource{sess}}
}

// mjpegSource serves one WebDriverAgent stream, which outlives the lanes: a
// tier is a setting of it.
type mjpegSource struct{ s *MJPEGSession }

// differ: there are two presets, one of them for every route but a direct one.
func (m mjpegSource) differ(_ tunnel.ScreenOpenRequest, a, b PathClass) bool {
	return (a == PathDirect) != (b == PathDirect)
}

func (m mjpegSource) start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, tier PathClass) (hostCapture, error) {
	path := lane.Link.Path()
	switch {
	case tier != PathDirect:
		path = tunnel.PathRelay
	case tunnel.RelayTier(path):
		path = tunnel.PathDirectP2P
	}
	if err := applyPathPresetWithRetry(ctx, m.s, path); err != nil {
		code := envelope.CodeCapabilityUnsupported
		if ctx.Err() != nil {
			code = envelope.CodePreempted
		} else if ae := envelope.As(err); ae.Code != "" && ae.Code != envelope.CodeInternal {
			code = ae.Code
		}
		return nil, envelope.New(code, "wda_unavailable(preset_failed)")
	}
	if gen > 1 {
		// The picture begins with the next JPEG, not with one from before.
		m.s.mu.Lock()
		m.s.lastFrame = nil
		m.s.mu.Unlock()
	}
	return &mjpegCapture{MJPEGSession: m.s, link: lane.Link, gen: FormatStreamGen(gen)}, nil
}

// pairs: there is one stream, and its tier is a setting of it.
func (m mjpegSource) pairs() bool { return false }

func (m mjpegSource) beside(context.Context, *tunnel.ScreenLane, uint64, PathClass) (hostCapture, error) {
	return nil, errOneEncoder
}

func (m mjpegSource) ready(context.Context, *tunnel.ScreenLane, PathClass) {}
func (m mjpegSource) unready()                                             {}

// close leaves the stream alone: the lease's driver ends it.
func (m mjpegSource) close([]hostCapture, envelope.Code) {}

type mjpegCapture struct {
	*MJPEGSession
	link     tunnel.ScreenLink
	gen      string
	inflight sync.WaitGroup // inputs that WebDriverAgent may still run
}

func (c *mjpegCapture) Info() HelloMessage {
	h := c.MJPEGSession.Info()
	h.StreamGen = c.gen
	return h
}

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
	return mjpegSub{sub, c.link, c.gen}, nil
}

func (c *mjpegCapture) unsubscribe(sub hostSub) { c.retireSubscriber(sub.(mjpegSub).MJPEGSubscriber) }

func (c *mjpegCapture) newClient() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSubID++
	return c.nextSubID
}

func (c *mjpegCapture) submit(ctx context.Context, client, lastID uint64, in InputMessage) (<-chan AckMessage, uint64) {
	c.inflight.Add(1)
	return c.SubmitInputCtx(ctx, client, lastID, in, c.inflight.Done)
}

func (c *mjpegCapture) idle() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, g := range c.gestures {
		if g.Active() {
			return c.changedAt, true
		}
	}
	return c.changedAt, false
}

func (c *mjpegCapture) detach(client uint64, _ envelope.Code) {
	c.inputQueue.DrainCancelled()
	c.ReleaseClientInputs(client)
	c.inflight.Wait()
}

type mjpegSub struct {
	*MJPEGSubscriber
	link tunnel.ScreenLink
	gen  string
}

// next encodes a moving picture again for the way that serves now: a direct
// route goes from the local network to another way, and back, under a capture
// that stays. The local network has room for the picture as it came.
func (s mjpegSub) next(ctx context.Context) (subscriberEvent, bool) {
	ev, ok := s.NextEvent(ctx)
	if path := s.link.Path(); ev.Moving && path != tunnel.PathDirectLAN {
		ev.Video.AnnexB = recompressJPEG(ev.Video.AnnexB, wda.PresetForPath(path).Quality)
	}
	if ev.Hello != nil {
		ev.Hello.StreamGen = s.gen
	}
	return subscriberEvent{hello: ev.Hello, video: ev.Video, end: ev.End}, ok
}

func (s mjpegSub) keyWaits() bool { return false }

// lost: each picture is a group of its own, so only that one is gone.
func (s mjpegSub) lost() { s.credits.Unsend() }

// behind: every JPEG is complete, so a slow path only shows fewer of them.
func (s mjpegSub) behind() time.Duration { return 0 }
func (s mjpegSub) forgive()              {}

func applyPathPresetWithRetry(ctx context.Context, sess *MJPEGSession, path tunnel.PathKind) error {
	err := sess.ApplyPathPreset(ctx, path)
	if err == nil {
		return nil
	}
	select {
	case <-time.After(50 * time.Millisecond):
	case <-ctx.Done():
		return ctx.Err()
	}
	return sess.ApplyPathPreset(ctx, path)
}
