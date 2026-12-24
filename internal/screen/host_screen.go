package screen

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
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
	// tiers reports whether a direct route gets a picture that the relay
	// cannot carry.
	tiers(asked tunnel.ScreenOpenRequest) bool
	// start runs a capture as stream generation gen, under the relay's
	// ceilings when low.
	start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, low bool) (hostCapture, error)
	// close ends the source for good, with the capture that still runs, if
	// any. It does not wait: the lease owner's WaitCleanup does.
	close(running hostCapture, reason envelope.Code)
}

// HostScreen owns the one screen of a lease on the Host. It serves one lane at
// a time and starts one capture after the other below it: a lane does not
// notice a route, and it sees a new capture as a new stream generation. Close,
// which the driver registers with the gate, ends it for good.
type HostScreen struct {
	src     hostSource
	serveMu sync.Mutex // one lane at a time

	mu       sync.Mutex
	closed   bool
	current  hostCapture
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

func (h *HostScreen) start(ctx context.Context, lane *tunnel.ScreenLane, low bool) (hostCapture, uint64, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, 0, errScreenClosed
	}
	h.gen++
	gen := h.gen
	h.mu.Unlock()
	c, err := h.src.start(ctx, lane, gen, low)
	if err != nil {
		return nil, 0, err
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		c.detach(0, envelope.CodePreempted)
		return nil, 0, errScreenClosed
	}
	h.current = c
	h.mu.Unlock()
	return c, gen, nil
}

func (h *HostScreen) detach(c hostCapture, client uint64, reason envelope.Code) {
	h.mu.Lock()
	if h.current == c {
		h.current = nil
	}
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
	c := h.current
	h.closed, h.current = true, nil
	h.mu.Unlock()
	h.src.close(c, reason)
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
	return &HostScreen{src: androidSource{cfg, newDeviceJar(cfg.Bridge, cfg.StateDir, fmt.Sprintf("%08x", id), cfg.Now, cfg.TeardownTimeout)}}
}

type androidSource struct {
	cfg HostScreenConfig
	jar *deviceJar // of the lease
}

func (a androidSource) tiers(asked tunnel.ScreenOpenRequest) bool {
	high, err := ResolveEncoderOptions(PathDirect, EncoderOptions(asked))
	low, lerr := ResolveEncoderOptions(PathRelay, EncoderOptions(asked))
	return err == nil && lerr == nil && high != low
}

// start waits for the device cleanup of the capture before: the journal admits
// one capture per device.
func (a androidSource) start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, low bool) (hostCapture, error) {
	b := a.cfg.Bridge
	if err := b.WaitCleanupContext(ctx); err != nil {
		return nil, envelope.New(envelope.CodePreempted, "lease closed during screen start")
	}
	if b.CleanupPending() {
		return nil, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", b.LeaseInfo().Serial)
	}
	path := PathDirect
	if low {
		path = PathRelay
	}
	s, err := StartSession(ctx, SessionConfig{
		Bridge:              b,
		jar:                 a.jar,
		StateDir:            a.cfg.StateDir,
		Rights:              Rights(lane.Rights),
		Path:                path,
		Encoder:             EncoderOptions(lane.Asked),
		Now:                 a.cfg.Now,
		ConnectTimeout:      a.cfg.ConnectTimeout,
		TeardownTimeout:     a.cfg.TeardownTimeout,
		MaxGOPBytes:         a.cfg.MaxGOPBytes,
		InitialCreditWindow: a.cfg.InitialCreditWindow,
		DeferDeviceCleanup:  true,
	})
	if err != nil {
		return nil, err
	}
	s.setStreamGen(gen)
	return androidCapture{s}, nil
}

func (a androidSource) close(running hostCapture, reason envelope.Code) {
	if s, ok := running.(androidCapture); ok {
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

func (m mjpegSource) tiers(tunnel.ScreenOpenRequest) bool { return true }

func (m mjpegSource) start(ctx context.Context, lane *tunnel.ScreenLane, gen uint64, low bool) (hostCapture, error) {
	path := lane.Link.Path()
	switch {
	case low:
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
	return &mjpegCapture{MJPEGSession: m.s, gen: FormatStreamGen(gen)}, nil
}

// close leaves the stream alone: the lease's driver ends it.
func (m mjpegSource) close(hostCapture, envelope.Code) {}

type mjpegCapture struct {
	*MJPEGSession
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
	hello := c.Info() // of the frame that may be queued already
	sub.mu.Lock()
	if sub.pendingHello == nil {
		sub.pendingHello = &hello
	}
	sub.mu.Unlock()
	return mjpegSub{sub, c.gen}, nil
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
	gen string
}

func (s mjpegSub) next(ctx context.Context) (subscriberEvent, bool) {
	ev, ok := s.NextEvent(ctx)
	if ev.Hello != nil {
		ev.Hello.StreamGen = s.gen
	}
	return subscriberEvent{hello: ev.Hello, video: ev.Video, end: ev.End}, ok
}

func (s mjpegSub) keyWaits() bool { return false }
func (s mjpegSub) lost()          {}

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
