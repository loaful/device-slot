package screen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Caller-side remote screen.sock proxy ---
//
// One screen.sock serves any number of local connections over one lane to the
// Host. The lane lives as long as the screen: routes change below it without a
// trace here, and a capture the Host starts again appears as a new stream
// generation. Between the two, owed requests are answered as interrupted and
// every local connection stays open.
//
// Locks, outermost first: picMu, laneWriteMu, laneMu, muxMu.

// RemoteScreenSession is what the Caller proxy needs from the lease's remote
// session.
type RemoteScreenSession interface {
	OpenScreen(ctx context.Context, req tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error)
	// Done is closed when the lease ends.
	Done() <-chan struct{}
}

// DefaultOpenBudget is how long a first open that the network dropped is
// tried again.
const DefaultOpenBudget = 2 * time.Minute

// RemoteProxyConfig configures a caller-side per-lease `screen.sock` server.
type RemoteProxyConfig struct {
	Session            RemoteScreenSession
	StateDir           string
	LeaseID            string
	ExplicitSocketPath string
	OpenRequest        tunnel.ScreenOpenRequest
	Now                func() time.Time
	// OpenBudget bounds how long a first open that the network dropped is
	// tried again; 0 uses DefaultOpenBudget.
	OpenBudget time.Duration
	// InitialHelloTimeout bounds waiting for the first RecordHello/RecordEnd
	// after OpenScreen succeeds (defaults to laneOpenTimeout, widened
	// to 90s while a cold-booting simulator is in progress).
	InitialHelloTimeout time.Duration
	// OnTerminalEnd, when non-nil, is invoked once when the remote screen lane
	// receives a terminal RecordEnd (e.g. wda_unavailable).
	OnTerminalEnd func(end EndMessage)
}

// laneOpenTimeout bounds one attempt to open the lane, and the wait for the
// first capture on it unless a simulator is still booting.
const laneOpenTimeout = 20 * time.Second

// openBackoff spaces the attempts of a first open (its last entry repeats).
var openBackoff = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second}

// RemoteProxy serves `0600` AF_UNIX `screen.sock` for a remote `borrow` session.
type RemoteProxy struct {
	*unixConnServer
	cfg   RemoteProxyConfig
	nowFn func() time.Time

	relayPacer proxyPacer // the relay's one continuous-input clock (spec §14)

	openMu      sync.Mutex
	laneWriteMu sync.Mutex
	picMu       sync.Mutex // orders what reaches the local connections

	seenMu sync.Mutex // taken last, and by the writers of the connections
	// seen is the newest geometry that somebody got a picture of, or a refusal
	// for. The first one of the lease counts as seen. A capture that begins shows
	// nobody anything, so it stays across them.
	seen HelloMessage

	laneMu     sync.Mutex
	lane       *tunnel.ScreenLane
	laneCancel context.CancelFunc
	hello      HelloMessage // the newest geometry that the Host has named
	shown      HelloMessage // of the picture that is shown
	said       uint32       // the epoch of the last hello on the control stream
	hasHello   bool
	streamGen  uint64
	// suspended: the Host said that its capture is over and starts another.
	suspended bool
	changed   chan struct{} // closed when a capture begins or the lane ends
	// awaitLive: the picture has not come back yet since the capture did.
	awaitLive   bool
	bootPhase   string // retained closed-enum simulator boot phase before initial Hello (spec §6, S2-7)
	termEndOnce sync.Once
	// remoteStream is what the Host was last told: whether anyone watches.
	remoteStream bool
	busy         func() // releases the lease's close watch of its route
	// pacer is the single path-paced WAN credit issuer (spec §12): it
	// credits the consumed watermark, the minimum over the streaming local
	// connections of what each presented, dropped or never received.
	pacer      *CreditPacer
	lastResync time.Time
	rxSeq      uint64       // highest video sequence of this capture
	group      tunnel.Group // the one that is shown
	groupAt    uint64       // its place in the order of arrival
	groupsOnce sync.Once

	// creditKick wakes the issuer when a local writer handed video to its
	// socket.
	creditKick chan struct{}
	// beforeShotWrite runs after a shot took shotQueueMu, before its
	// request is written (test hook, unset in production).
	beforeShotWrite atomic.Pointer[func()]
	shotQueueMu     sync.Mutex

	muxMu      sync.Mutex
	nextReq    uint64
	waits      map[uint64]proxyWait
	interrupts uint64
	shotNonce  uint64
	shotDone   chan proxyShot
	streamSubs map[*proxyLocal]struct{} // locals that stream video
	locals     map[*proxyLocal]struct{}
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
	if cfg.OpenBudget <= 0 {
		cfg.OpenBudget = DefaultOpenBudget
	}
	p := &RemoteProxy{
		unixConnServer: u,
		cfg:            cfg,
		nowFn:          nowFn,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
		changed:        make(chan struct{}),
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

// Hello is the hello of the newest capture, zero before the first (EnsureReady).
func (p *RemoteProxy) Hello() HelloMessage {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.hello
}

// Interrupts counts the requests answered as interrupted because the capture
// they were meant for ended (tests).
func (p *RemoteProxy) Interrupts() uint64 {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	return p.interrupts
}

// errProxySuspended is returned to a request that needs a capture while the
// Host starts another; callers answer it as interrupted, never as an End.
var errProxySuspended = errors.New("screen capture is starting again")

// currentLane returns the lane while a capture runs on it, or nil, and the
// generation of the newest capture.
func (p *RemoteProxy) currentLane() (*tunnel.ScreenLane, uint64) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.suspended {
		return nil, p.streamGen
	}
	return p.lane, p.streamGen
}

// ensureProxyRemoteLane returns the lane, opening it when none was opened yet.
// Between two captures it returns errProxySuspended without blocking.
func ensureProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	// Serialize open attempts under openMu (NOT laneMu) so RemoteProxy.Close()
	// cancels p.ctx (parent of ctx) and unblocks a stalled RecordHello immediately.
	if lane, hello, err := installedLane(p); lane != nil || err != nil {
		return lane, hello, err
	}
	p.openMu.Lock()
	defer p.openMu.Unlock()
	if lane, hello, err := installedLane(p); lane != nil || err != nil {
		return lane, hello, err
	}
	return openProxyRemoteLane(p, ctx)
}

func installedLane(p *RemoteProxy) (*tunnel.ScreenLane, HelloMessage, error) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.suspended {
		return nil, HelloMessage{}, errProxySuspended
	}
	return p.lane, p.hello, nil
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
// first open the network dropped for the open budget.
func awaitFirstLane(p *RemoteProxy, ctx context.Context) (HelloMessage, error) {
	deadline := p.nowFn().Add(p.cfg.OpenBudget)
	for attempt := 0; ; attempt++ {
		_, hello, err := ensureProxyRemoteLane(p, ctx)
		if err == nil || !transportOpenFailure(err) || !p.nowFn().Before(deadline) {
			return hello, err
		}
		t := time.NewTimer(openBackoff[min(attempt, len(openBackoff)-1)])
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
// transient open failures until the lane completes Hello, receives a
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
		if err == nil || errors.Is(err, errProxySuspended) {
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
	return laneOpenTimeout
}

// openProxyRemoteLane opens a lane, waits for its first capture and installs
// it. The caller holds openMu.
func openProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, HelloMessage{}, err
	}
	openCtx, cancel := context.WithTimeout(ctx, laneOpenTimeout)
	req := p.cfg.OpenRequest
	req.ReportDeviceSize = true
	lane, err := p.cfg.Session.OpenScreen(openCtx, req)
	cancel()
	if err != nil {
		var ae *envelope.Error
		terminal := errors.As(err, &ae) && terminalScreenCode(ae.Code)
		return nil, HelloMessage{}, &proxyOpenError{err: err, terminal: terminal}
	}
	helloCtx, helloCancel := context.WithTimeout(ctx, p.initialHelloTimeout())
	stopRead := context.AfterFunc(helloCtx, func() { _ = lane.Close() })
	rec, err := readProxyControlRecord(lane)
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
	if rec.Type == RecordEnd {
		var end EndMessage
		_ = DecodeJSONRecord(rec.Body, &end)
		_ = lane.Close()
		if end.Code == "" {
			end.Code = envelope.CodeInternal
		}
		p.notifyTerminalEnd(end)
		return nil, HelloMessage{}, &proxyOpenError{err: envelope.New(end.Code, "%s", end.Message), terminal: terminalScreenCode(end.Code)}
	}
	var hello HelloMessage
	if rec.Type == RecordHello {
		hello, err = DecodeHelloRecord(rec.Body)
	}
	if _, ok := ParseStreamGen(hello.StreamGen); err != nil || !ok {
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
	p.lane, p.laneCancel, p.bootPhase = lane, lcancel, ""
	p.pacer = NewCreditPacer(p.nowFn)
	p.relayPacer.follow(lane.Asked)
	p.muxMu.Lock()
	beginCaptureLocked(p, hello)
	p.muxMu.Unlock()
	p.wg.Add(2)
	go readProxyControl(p, lane)
	go runProxyCreditPacer(p, lane, lctx)
	p.groupsOnce.Do(func() {
		p.wg.Add(1)
		go acceptProxyGroups(p, lane.Link)
	})
	return lane, hello, nil
}

// beginCaptureLocked makes hello's capture the current one: sequence numbers
// and credits start again (laneMu and muxMu held).
func beginCaptureLocked(p *RemoteProxy, hello HelloMessage) {
	p.hello, p.hasHello, p.suspended = hello, true, false
	p.shown, p.said = hello, hello.Epoch
	p.seenMu.Lock()
	if p.seen.StreamGen == "" {
		p.seen = hello
	}
	p.seenMu.Unlock()
	p.streamGen, _ = ParseStreamGen(hello.StreamGen)
	p.rxSeq = 0
	p.pacer.Reset()
	for l := range p.locals {
		l.offered, l.consumed, l.awaitKey, l.watermarks, l.stalled = 0, 0, false, false, false
		l.discards, l.reported, l.silent, l.from = nil, 0, false, 0
		l.written.Store(0)
		l.taken.Store(0)
	}
	close(p.changed)
	p.changed = make(chan struct{})
}

func readProxyControlRecord(lane *tunnel.ScreenLane) (RawRecord, error) {
	rec, err := ReadRawRecord(lane.Control)
	if err == nil {
		lane.NoteRx(recordHeader + len(rec.Body))
	}
	return rec, err
}

// readProxyControl reads what the Host says about the screen: a capture that
// ended, the next one, answers, and the end.
func readProxyControl(p *RemoteProxy, lane *tunnel.ScreenLane) {
	defer p.wg.Done()
	invalid := &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "invalid midstream remote screen hello"}
	for {
		rec, err := readProxyControlRecord(lane)
		if err != nil {
			closeProxyLaneIf(p, lane, nil)
			return
		}
		switch rec.Type {
		case RecordStatus:
			if st, derr := DecodeStatusRecord(rec.Body); derr == nil && st.State == StatusReconnecting {
				suspendProxyCapture(p, lane)
			}
		case RecordHello:
			h, herr := DecodeHelloRecord(rec.Body)
			if herr != nil || !noteProxyGeometry(p, lane, h) && !resumeProxyCapture(p, lane, h) {
				closeProxyLaneIf(p, lane, invalid)
				return
			}
		case RecordAck:
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) == nil {
				dispatchProxyAck(p, ack)
			}
		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			closeProxyLaneIf(p, lane, &end)
			return
		}
	}
}

// suspendProxyCapture handles a capture that ended while the screen goes on:
// what it owed is answered as interrupted, its queued picture is dropped, and
// every local connection hears that another one is coming.
func suspendProxyCapture(p *RemoteProxy, lane *tunnel.ScreenLane) {
	p.picMu.Lock()
	defer p.picMu.Unlock()
	p.laneMu.Lock()
	if p.lane != lane || p.suspended {
		p.laneMu.Unlock()
		return
	}
	p.suspended = true
	g := p.group
	p.group = nil
	p.laneMu.Unlock()
	if g != nil {
		g.Cancel()
	}
	failProxyWaits(p, nil)
	drainProxyStreams(p)
	broadcastProxyStatus(p, StatusMessage{State: StatusReconnecting, Path: p.linkPath(), Reason: StatusReasonLaneLost})
}

// noteProxyGeometry takes the hello that the Host sends when the geometry of the
// running capture has changed, and tells the connections that do not watch. One
// that watches hears of it with the picture. It reports false when hello is not
// of that capture, or goes back: a group may be ahead of the control stream, but
// that one is in order.
func noteProxyGeometry(p *RemoteProxy, lane *tunnel.ScreenLane, hello HelloMessage) bool {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane != lane || hello.Epoch < p.said || !p.learnLocked(hello) {
		return false
	}
	p.said = hello.Epoch
	if p.suspended {
		return true // the next capture has a hello of its own
	}
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	for l := range p.locals {
		if _, watches := p.streamSubs[l]; watches || !l.greeted || l.shooting {
			continue // it hears of it with the picture, or after its shot
		}
		l.enqueueLocked(helloRecord(p.hello))
	}
	return true
}

// learnLocked takes a geometry of the running capture, from the control stream
// or from a group. They come in no order, so it may be known, or be past, and
// the newest one stays. It refuses a hello of anything else (laneMu held).
func (p *RemoteProxy) learnLocked(hello HelloMessage) bool {
	same := hello
	same.Epoch = max(hello.Epoch, p.hello.Epoch)
	if hello.StreamGen != p.hello.StreamGen || ValidateMidstreamHello(p.hello, same, false) != nil {
		return false
	}
	if hello.Epoch > p.hello.Epoch {
		p.hello = hello
	}
	return true
}

// show writes rec to l, a picture of h or a refusal because of it, and notes h as
// seen in one step with its last byte: whoever has read rec may act on it at once,
// over a connection of their own, and what was not written in full shows nothing.
// Without h it is the geometry that l knows by then. No lock but that of l is held
// while l does not read.
func (p *RemoteProxy) show(l *proxyLocal, rec RawRecord, h *HelloMessage) error {
	buf, err := encodeRawRecordBytes(rec.Type, rec.Body)
	if err != nil {
		return err
	}
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if h == nil {
		h = &l.hello
	}
	sock, ok := l.conn.(syscall.Conn)
	if !ok {
		return errors.New("a screen connection is not a socket")
	}
	raw, err := sock.SyscallConn()
	if err != nil {
		return err
	}
	// The socket does not block: when it is full, raw waits until it takes more.
	write := func(fd uintptr) error {
		p.seenMu.Lock()
		defer p.seenMu.Unlock()
		n, err := syscall.Write(int(fd), buf)
		buf = buf[max(n, 0):]
		if len(buf) == 0 && h.after(p.seen) {
			p.seen = *h
		}
		return err
	}
	var failed error
	if err := raw.Write(func(fd uintptr) bool {
		for len(buf) > 0 && failed == nil {
			switch err := write(fd); err {
			case nil, syscall.EINTR:
			case syscall.EAGAIN:
				return false
			default:
				failed = err
			}
		}
		return true
	}); err != nil {
		return err
	}
	return failed
}

// unseen reports whether in is meant for a screen that nobody has seen, as far as
// l knows: l was made after the picture changed, and no picture or refusal has
// reached anybody since. A picture in another scale, for another route, shows the
// screen that was seen, but a place on it is another one. Only the sender of l
// asks, one input after the other.
func (p *RemoteProxy) unseen(l *proxyLocal, in *InputMessage) *AckMessage {
	if !l.blind {
		return nil
	}
	p.laneMu.Lock()
	now := p.hello
	p.laneMu.Unlock()
	p.seenMu.Lock()
	seen := p.seen
	p.seenMu.Unlock()
	if l.blind = !seen.sameSize(now); !l.blind || !in.placed() && seen.sameShape(now) {
		return nil
	}
	return &AckMessage{Code: envelope.CodeSuperseded, Message: fmt.Sprintf(
		"the picture went from %dx%d to %dx%d and nobody has seen it since; take a shot, then send the input again",
		seen.Width, seen.Height, now.Width, now.Height)}
}

func helloRecord(h HelloMessage) RawRecord {
	raw, _ := json.Marshal(h)
	return RawRecord{Type: RecordHello, Body: raw}
}

// resumeProxyCapture hands the next capture to every local connection. The
// Host streams on its own when someone watches. After a suspension the status
// turns live with the first keyframe. Without one the capture takes over from
// a running one: its keyframe is right behind, nobody is told of a gap, and the
// Host itself still answers what the one before owed.
func resumeProxyCapture(p *RemoteProxy, lane *tunnel.ScreenLane, hello HelloMessage) bool {
	gen, _ := ParseStreamGen(hello.StreamGen)
	raw, _ := json.Marshal(hello)
	p.picMu.Lock()
	defer p.picMu.Unlock()
	p.laneMu.Lock()
	if p.lane != lane || ValidateMidstreamHello(p.hello, hello, true) != nil || gen <= p.streamGen {
		p.laneMu.Unlock()
		return false
	}
	wasSuspended, g := p.suspended, p.group
	p.group = nil
	p.muxMu.Lock()
	beginCaptureLocked(p, hello)
	streaming, evicted := len(p.streamSubs) > 0, false
	for l := range p.streamSubs {
		evictQueuedVideo(l.out)
	}
	for l := range p.locals {
		if l.enqueueLocked(RawRecord{Type: RecordHello, Body: raw}) {
			evicted = true
		}
	}
	p.muxMu.Unlock()
	p.awaitLive = streaming && wasSuspended
	p.laneMu.Unlock()
	if g != nil {
		g.Cancel()
	}
	if evicted {
		markProxyResync(p)
	}
	if !streaming && wasSuspended {
		broadcastProxyStatus(p, StatusMessage{State: StatusLive, Path: p.linkPath(), Reason: StatusReasonRecovered})
	}
	return true
}

// failProxyWaits answers every owed request: with an interrupted ack when the
// capture ended (end == nil), or with end's code.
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
	nonce := p.shotNonce
	p.muxMu.Unlock()
	// The caller tries a shot again after the next Hello.
	shot := AckMessage{Code: errShotSuperseded.Code, Message: errShotSuperseded.Message, EchoNonce: nonce}
	if end != nil {
		shot.Code, shot.Message = end.Code, end.Message
	}
	finishProxyShot(p, proxyShot{ack: shot})
}

// closeProxyRemoteLane ends the screen for every local connection: the lease
// or the screen is over.
func closeProxyRemoteLane(p *RemoteProxy, end *EndMessage) { closeProxyLaneIf(p, nil, end) }

// closeProxyLaneIf is closeProxyRemoteLane while only, when set, is still the
// installed lane: the end of a lane that was replaced ends nothing newer.
func closeProxyLaneIf(p *RemoteProxy, only *tunnel.ScreenLane, end *EndMessage) {
	p.laneMu.Lock()
	if only != nil && p.lane != only {
		p.laneMu.Unlock()
		return
	}
	lane, cancel, g := p.lane, p.laneCancel, p.group
	p.lane, p.laneCancel, p.group = nil, nil, nil
	p.hasHello, p.suspended, p.awaitLive = false, false, false
	p.setRemoteStreamLocked(false, lane)
	close(p.changed)
	p.changed = make(chan struct{})
	p.laneMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if g != nil {
		g.Cancel()
	}
	_ = lane.Close()
	if end == nil {
		end = &EndMessage{Code: envelope.CodeSlotOffline, Message: "remote screen lane closed"}
	}
	endRaw, _ := json.Marshal(*end)
	failProxyWaits(p, end)
	p.muxMu.Lock()
	for l := range p.streamSubs {
		l.enqueueLocked(RawRecord{Type: RecordEnd, Body: endRaw})
	}
	p.muxMu.Unlock()
	p.notifyTerminalEnd(*end)
}

// setRemoteStreamLocked records whether the Host streams (laneMu held). While
// someone watches, the lease watches its route closely.
func (p *RemoteProxy) setRemoteStreamLocked(on bool, lane *tunnel.ScreenLane) {
	p.remoteStream = on
	switch {
	case on && p.busy == nil:
		p.busy = lane.Link.Busy()
	case !on && p.busy != nil:
		p.busy()
		p.busy = nil
	}
}

func (p *RemoteProxy) linkPath() string {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane == nil {
		return ""
	}
	return string(p.lane.Link.Path())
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

// writeProxyControl writes one record to the control stream (laneWriteMu
// held).
func writeProxyControl(lane *tunnel.ScreenLane, raw []byte) error {
	if _, err := lane.Control.Write(raw); err != nil {
		return err
	}
	lane.NoteTx(len(raw))
	return nil
}

// writeProxyLaneIfGen writes one record to the installed lane only while gen
// is still the capture that runs. The Host checks it again: a capture may end
// while the record is on its way.
func writeProxyLaneIfGen(p *RemoteProxy, gen uint64, typ RecordType, v any) error {
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return err
	}
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	lane, cur := p.currentLane()
	if lane == nil || cur != gen {
		return errProxySuspended
	}
	return writeProxyControl(lane, raw)
}
