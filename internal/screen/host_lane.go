package screen

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	laneTick = 50 * time.Millisecond

	// A picture that the relay cannot carry starts again under the relay's
	// ceilings when the link says that its hold is over, or after tierHold on
	// TURN. It goes back up when the screen has been still for tierStill with
	// nothing pressed, or tierRaise after direct came back.
	tierHold  = 800 * time.Millisecond // as long as route.pictureHold
	tierStill = 500 * time.Millisecond
	tierRaise = 10 * time.Second

	// The relay's picture is too much for a path that fell this far behind it
	// while it carried it. The lease then gets PathSlow's, once: no path is
	// found to be fast again, so none makes the encoder restart in turns.
	overload = 800 * time.Millisecond

	// staleWrite is how long a delta may block while a newer keyframe waits
	// behind it.
	staleWrite = 100 * time.Millisecond

	// endFlush bounds how long the last record of a lane may take.
	endFlush = 100 * time.Millisecond

	recordHeader = 5 // length and type
)

// hostLane serves one screen lane. What the Caller asked for (a stream) stays
// asked for across the captures.
type hostLane struct {
	h      *HostScreen
	lane   *tunnel.ScreenLane
	ctx    context.Context
	cancel context.CancelFunc

	out     chan []byte // records for the control stream
	outDone chan struct{}
	acks    chan laneAck
	fell    chan struct{}  // the picture's hold is over
	aside   sync.WaitGroup // servers and captures that start while one runs

	mu     sync.Mutex
	run    *laneRun // nil between two captures
	stream bool     // the Caller wants the picture
	busy   func()
}

// laneAck is one input whose acknowledgement the lane owes, in input order.
type laneAck struct {
	ch         <-chan AckMessage
	continuous bool // a touch move or a scroll
	run        *laneRun
}

func serveHostLane(ctx context.Context, h *HostScreen, lane *tunnel.ScreenLane) error {
	if h == nil || lane == nil || lane.Control == nil || lane.Link == nil {
		return envelope.New(envelope.CodeInternal, "screen lane is not set up")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &hostLane{
		h: h, lane: lane, ctx: ctx, cancel: cancel,
		out: make(chan []byte, 128), acks: make(chan laneAck, 64),
		fell: make(chan struct{}, 1), outDone: make(chan struct{}),
	}
	stop := context.AfterFunc(ctx, func() { _ = lane.Close() })
	defer stop()

	var wg sync.WaitGroup
	wg.Go(l.writeControl)
	wg.Go(l.writeAcks)
	wg.Go(l.readControl)
	end := l.captures()
	l.h.src.unready()
	lane.Link.HoldPicture(nil)
	if end != nil {
		l.send(RecordEnd, *end)
		close(l.outDone)
		select { // the writer closes the lane after the End
		case <-ctx.Done():
		case <-time.After(endFlush):
		}
	}
	cancel()
	_ = lane.Close()
	l.aside.Wait()
	wg.Wait()
	l.setStream(false)
	if end == nil || end.Code == "" {
		return nil
	}
	return envelope.New(end.Code, "%s", end.Message)
}

// startedCapture is a capture that serves no lane yet.
type startedCapture struct {
	c   hostCapture
	gen uint64
}

// below is the tier of a route that is not direct.
func (l *hostLane) below() PathClass {
	if l.h.slow.Load() {
		return PathSlow
	}
	return PathRelay
}

// captures runs one capture after the other until the lane ends (nil) or the
// screen does. For a better picture the next one starts beside the one that
// runs and takes over with its first keyframe; for a smaller one the picture
// has lost its route already, or fell behind it, so the one that runs ends first.
func (l *hostLane) captures() *EndMessage {
	tier := PathDirect
	if tunnel.RelayTier(l.lane.Link.Path()) || !l.h.src.differ(l.lane.Asked, PathDirect, l.below()) {
		tier = l.below()
	}
	var (
		r    *laneRun
		next startedCapture
		fall bool // the one before is only just ending
	)
	for first := true; ; first = false {
		for next.c == nil {
			var err error
			if fall && l.h.src.pairs() {
				next.c, next.gen, err = l.h.start(l.ctx, l.h.src.beside, l.lane, tier)
			}
			if fall = false; next.c == nil {
				next.c, next.gen, err = l.h.start(l.ctx, l.h.src.start, l.lane, tier)
			}
			if err == nil {
				break
			}
			if l.ctx.Err() != nil {
				return nil
			}
			ae := envelope.As(err)
			if first || terminalScreenCode(ae.Code) || !l.h.admitRestart(time.Now()) {
				return &EndMessage{Code: ae.Code, Message: ae.Message}
			}
			select {
			case <-time.After(captureRetryDelay):
			case <-l.ctx.Done():
				return nil
			}
		}
		select {
		case <-l.fell: // of the capture before
		default:
		}
		if tier == PathDirect {
			l.lane.Link.HoldPicture(func() {
				select {
				case l.fell <- struct{}{}:
				default:
				}
			})
		} else {
			l.lane.Link.HoldPicture(nil)
		}
		before := r
		if before != nil {
			before.endPicture()
		}
		r = l.attach(next.c, next.gen)
		next = startedCapture{}
		if before != nil {
			l.detach(before)
		}
		var why captureEnd
		why, next = l.watch(r, tier)
		if next.c != nil {
			tier = PathDirect
			continue
		}
		over := l.ctx.Err() != nil
		if !over && why != captureOver {
			// Said at once: what the Caller waits for from this capture will
			// not be answered by the next one.
			l.sendStatus()
		}
		l.detach(r)
		c := r.c
		r, fall = nil, why == captureLower
		switch {
		case over:
			return nil
		case why == captureOver:
			end, lost := c.ended()
			if !lost || !l.h.admitRestart(time.Now()) {
				if end.Code == "" {
					end.Code = envelope.CodePreempted
				}
				return &end
			}
			l.sendStatus()
		case why == captureLower:
			tier = l.below()
		case why == captureHigher:
			tier = PathDirect
		}
	}
}

func (l *hostLane) sendStatus() {
	l.send(RecordStatus, StatusMessage{State: StatusReconnecting, Path: string(l.lane.Link.Path()), Reason: StatusReasonLaneLost})
}

type captureEnd int

const (
	captureOver captureEnd = iota
	captureLower
	captureHigher
)

// watch returns when the capture of r, of the given tier, is over, the lane is,
// or another tier fits the route; with the sharper capture that takes over,
// when the device could start it beside r.
func (l *hostLane) watch(r *laneRun, tier PathClass) (captureEnd, startedCapture) {
	t := time.NewTicker(laneTick)
	defer t.Stop()
	var (
		direct, turn time.Time // since when, zero: not now
		prepared     bool
		sharper      chan startedCapture // starting, nil: none is
	)
	// taken is the sharper capture, unless the route left it meanwhile.
	taken := func(n startedCapture) startedCapture {
		sharper = nil
		if n.c != nil && (l.ctx.Err() != nil || tunnel.RelayTier(l.lane.Link.Path())) {
			l.h.detach(n.c, 0, envelope.CodeSuperseded)
			n.c = nil
		}
		return n
	}
	ended := func() (captureEnd, startedCapture) {
		if sharper == nil {
			return captureOver, startedCapture{}
		}
		// The device may have given up this capture for the sharper one.
		return captureOver, taken(<-sharper)
	}
	for {
		select {
		case <-l.ctx.Done():
			return ended()
		case <-r.c.Done():
			return ended()
		case <-l.fell:
			if tier == PathDirect {
				return captureLower, startedCapture{}
			}
		case n := <-sharper:
			alone := n.c == nil // it can start once this one has ended
			if n = taken(n); n.c != nil || alone && !tunnel.RelayTier(l.lane.Link.Path()) {
				return captureHigher, n
			}
		case now := <-t.C:
			l.pace(r)
			l.tell(r)
			r.pic.dropStale(now)
			path := l.lane.Link.Path()
			overloaded := r.overloaded(tier == PathRelay && tunnel.RelayTier(path))
			if path != tunnel.PathTurnUDP {
				turn = time.Time{}
			} else if turn.IsZero() {
				turn = now
			}
			if tunnel.RelayTier(path) {
				direct = time.Time{}
				// Of the relay only the link knows: while the lease is served
				// there, the picture may still have its direct route.
				if tier == PathDirect && !turn.IsZero() && now.Sub(turn) >= tierHold {
					return captureLower, startedCapture{}
				}
				if tier == PathRelay && overloaded && l.h.src.differ(l.lane.Asked, PathRelay, PathSlow) {
					l.h.slow.Store(true)
				}
				// A sharper one that still starts is waited for: it ends as soon as
				// it is up, and no other place would end it.
				if tier != PathDirect && tier != l.below() && sharper == nil {
					return captureLower, startedCapture{}
				}
				continue
			}
			if tier != PathDirect && !l.h.src.differ(l.lane.Asked, PathDirect, tier) {
				continue
			}
			if direct.IsZero() {
				direct = now
			}
			since, pressed := r.c.idle()
			if tier == PathDirect {
				if !prepared && !since.IsZero() {
					prepared = true
					l.aside.Go(func() { l.h.src.ready(l.ctx, l.lane, l.below()) })
				}
				continue
			}
			if sharper == nil && (now.Sub(direct) >= tierRaise || !pressed && now.Sub(direct) >= tierStill && now.Sub(since) >= tierStill) {
				if !l.h.src.pairs() {
					return captureHigher, startedCapture{}
				}
				ch := make(chan startedCapture, 1)
				sharper = ch
				l.aside.Go(func() {
					var n startedCapture
					n.c, n.gen, _ = l.h.start(l.ctx, l.h.src.beside, l.lane, PathDirect)
					ch <- n
				})
			}
		}
	}
}

func cadence(onRelay bool) time.Duration {
	if onRelay {
		return CreditCadenceRelay
	}
	return CreditCadenceDirect
}

// pace fits the credit window to the route when that has changed.
func (l *hostLane) pace(r *laneRun) {
	on := l.lane.OnRelay()
	// Under the lock: a subscription that takes over this one's window gets it
	// with the note of its route, both from before the change or both from after.
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live == nil || r.onRelay == on {
		return
	}
	r.onRelay = on
	r.live.SetCadence(cadence(on))
	if rtt := l.lane.Link.RTT(); rtt > 0 {
		r.live.UpdateRTT(rtt)
	}
}

// tell sends the hello of r again when its geometry has changed since the last
// one. The picture says so too, but only to a Caller that asked for one.
func (l *hostLane) tell(r *laneRun) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r == nil || l.run != r {
		return // the next capture has said its own
	}
	if h := r.c.Info(); h.Epoch > r.told {
		r.told, h.InitialCredits = h.Epoch, 0
		l.send(RecordHello, h)
	}
}

// setStream records what the Caller wants. The wish outlives the captures: it
// returns the one that runs, which has to follow it, and none when the next
// one will.
func (l *hostLane) setStream(on bool) *laneRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stream = on
	switch {
	case on && l.busy == nil:
		l.busy = l.lane.Link.Busy()
	case !on && l.busy != nil:
		l.busy()
		l.busy = nil
	}
	return l.run
}

// --- records ---

// formatHelloForLane strips optional physical device dimensions when the
// Caller did not opt into them in open_screen, preserving strict wire
// compatibility with older Callers whose Hello decoder rejects unknown fields.
func formatHelloForLane(lane *tunnel.ScreenLane, h HelloMessage) HelloMessage {
	if lane == nil || !lane.Asked.ReportDeviceSize {
		h.DeviceWidth = 0
		h.DeviceHeight = 0
	}
	return h
}

func (l *hostLane) send(typ RecordType, v any) bool {
	if typ == RecordHello {
		if h, ok := v.(HelloMessage); ok {
			v = formatHelloForLane(l.lane, h)
		}
	}
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return true
	}
	select {
	case l.out <- raw:
		return true
	case <-l.ctx.Done():
		return false
	}
}

// writeControl is the only writer of the control stream. After outDone it
// writes what is queued and ends the lane.
func (l *hostLane) writeControl() {
	defer l.cancel()
	for {
		var raw []byte
		select {
		case raw = <-l.out:
		case <-l.ctx.Done():
			return
		case <-l.outDone:
			select {
			case raw = <-l.out:
			default:
				_ = l.lane.Control.CloseWrite()
				return
			}
		}
		if _, err := l.lane.Control.Write(raw); err != nil {
			return
		}
		l.lane.NoteTx(len(raw))
	}
}

// writeAcks answers the inputs in input order. A discrete input and every
// failure is answered at once. A move or a scroll that succeeded is covered by
// any later answer, so its own is held for one credit tick.
func (l *hostLane) writeAcks() {
	var (
		held  *AckMessage
		timer = time.NewTimer(time.Hour)
	)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case a := <-l.acks:
			var ack AckMessage
			select {
			case ack = <-a.ch:
			case <-l.ctx.Done():
				return
			}
			if !ack.OK && a.run != nil && a.run.lost() {
				ack = AckMessage{ID: ack.ID, Interrupted: true, StreamGen: FormatStreamGen(a.run.gen)}
			}
			if ack.Code == envelope.CodeSuperseded {
				l.tell(a.run) // what the next try needs comes before the refusal
			}
			if a.continuous && ack.OK {
				if held == nil {
					timer.Reset(cadence(l.lane.OnRelay()))
				}
				held = &ack
				continue
			}
			held = nil
			timer.Stop()
			l.send(RecordAck, ack)
		case <-timer.C:
			if held != nil {
				l.send(RecordAck, *held)
				held = nil
			}
		case <-l.ctx.Done():
			return
		}
	}
}

func (l *hostLane) refuse(code envelope.Code, msg string) {
	l.send(RecordAck, AckMessage{Code: code, Message: msg})
}

func (l *hostLane) current() *laneRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.run
}

// stale reports a record that was sent under another capture than the one that
// runs: it never acts on this one.
func (r *laneRun) stale(gen string) bool { return r == nil || StaleStreamGen(gen, r.gen) }

func (l *hostLane) readControl() {
	defer l.cancel()
	for {
		rec, err := ReadRawRecord(l.lane.Control)
		if err != nil {
			return
		}
		l.lane.NoteRx(recordHeader + len(rec.Body))
		r := l.current()
		switch rec.Type {
		case RecordControl:
			var c ControlMessage
			if DecodeJSONRecord(rec.Body, &c) != nil {
				l.refuse(envelope.CodeInvalidInput, "malformed control record")
				continue
			}
			l.control(r, c)
		case RecordAck:
			var a AckMessage
			if DecodeJSONRecord(rec.Body, &a) == nil && a.Seq > 0 && !r.stale(a.StreamGen) {
				r.credit(a.Seq)
			}
		case RecordInput:
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				l.refuse(envelope.CodeInvalidInput, "malformed input record")
				continue
			}
			a := laneAck{run: r}
			if r.stale(in.StreamGen) {
				// Never executed, and said so in input order.
				ch := make(chan AckMessage, 1)
				ch <- AckMessage{ID: in.ID, Interrupted: true, StreamGen: in.StreamGen}
				a.ch, a.run = ch, nil
			} else {
				r.credit(in.CreditSeq)
				a.ch, a.continuous = r.input(in), ContinuousInput(&in)
			}
			select {
			case l.acks <- a:
			case <-l.ctx.Done():
				return
			}
		default:
			l.refuse(envelope.CodeServiceNotAllowed, "unsupported record type")
		}
	}
}

func (l *hostLane) control(r *laneRun, c ControlMessage) {
	if c.Op == "echo" {
		l.send(RecordAck, AckMessage{OK: true, EchoNonce: c.Nonce})
		return
	}
	switch c.Op {
	case "stream":
		fresh := c.Fresh && !r.stale(c.StreamGen)
		if run := l.setStream(true); run != nil {
			run.follow(true, fresh)
		}
		return
	case "stop_stream":
		if run := l.setStream(false); run != nil {
			run.follow(false, false)
		}
		return
	}
	if r.stale(c.StreamGen) {
		if c.Op == "shot" {
			l.send(RecordAck, AckMessage{Code: envelope.CodeSuperseded, Message: "screen capture is starting again", EchoNonce: c.Nonce})
		}
		return
	}
	switch c.Op {
	case "shot":
		r.wg.Go(func() { r.shot(c.Fresh, c.Nonce) })
	case "credit":
		if c.RTTMs > 0 {
			r.mu.Lock()
			sub := r.live
			r.mu.Unlock()
			if sub != nil {
				sub.UpdateRTT(time.Duration(c.RTTMs) * time.Millisecond)
			}
		}
		r.credit(c.Seq)
	case "release_inputs":
		r.mu.Lock()
		client := r.client
		r.mu.Unlock()
		if client != 0 {
			r.c.ReleaseClientInputs(client)
		}
	default:
		l.refuse(envelope.CodeServiceNotAllowed, "unknown control op "+c.Op)
	}
}

// --- one capture on the lane ---

type laneRun struct {
	l      *hostLane
	c      hostCapture
	gen    uint64
	ctx    context.Context
	cancel context.CancelFunc
	pic    pictureWriter
	wg     sync.WaitGroup // shots
	shotMu sync.Mutex     // one shot at a time
	liveMu sync.Mutex     // one change of the subscription at a time
	told   uint32         // the epoch of its last hello on the control stream, under l.mu

	mu       sync.Mutex
	over     bool
	live     hostSub
	liveDone chan struct{}
	onRelay  bool // the route that the credit window of live is made for
	client   uint64
	lastID   uint64
}

func (l *hostLane) attach(c hostCapture, gen uint64) *laneRun {
	ctx, cancel := context.WithCancel(l.ctx)
	hello := c.Info()
	r := &laneRun{l: l, c: c, gen: gen, ctx: ctx, cancel: cancel, told: hello.Epoch}
	r.pic = pictureWriter{link: l.lane.Link, lane: l.lane, ctx: ctx, hello: hello}
	// As one step: what answers the hello finds the capture that it names.
	l.mu.Lock()
	l.send(RecordHello, hello)
	l.run = r
	l.mu.Unlock()
	r.follow(false, false)
	return r
}

// endPicture stops what r sends of the picture, before the next capture sends.
func (r *laneRun) endPicture() {
	r.cancel()
	r.pic.abandon()
}

func (l *hostLane) detach(r *laneRun) {
	l.mu.Lock()
	if l.run == r {
		l.run = nil
	}
	l.mu.Unlock()
	r.mu.Lock()
	r.over = true
	client := r.client
	r.mu.Unlock()
	r.endPicture()
	reason := envelope.CodeSlotOffline
	if l.ctx.Err() != nil {
		reason = envelope.CodeLeaseExpired
	}
	l.h.detach(r.c, client, reason)
	r.liveMu.Lock()
	r.takeLive()
	r.liveMu.Unlock()
	r.wg.Wait()
}

func (r *laneRun) lost() bool {
	r.mu.Lock()
	over := r.over
	r.mu.Unlock()
	if over {
		return true
	}
	_, lost := r.c.ended()
	return lost
}

// subscription is what runs of the picture, or nil.
func (r *laneRun) subscription() hostSub {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.live
}

// overloaded reports whether the relay does not carry its picture. What it fell
// behind on another route says nothing about that.
func (r *laneRun) overloaded(relay bool) bool {
	sub := r.subscription()
	if sub == nil {
		return false
	}
	if !relay {
		sub.forgive()
		return false
	}
	return sub.behind() >= overload
}

func (r *laneRun) credit(seq uint64) {
	if seq == 0 {
		return
	}
	if sub := r.subscription(); sub != nil {
		sub.OnCredit(seq)
	}
}

func (r *laneRun) input(in InputMessage) <-chan AckMessage {
	r.mu.Lock()
	if r.client == 0 && !r.over {
		r.client = r.c.newClient()
	}
	client, last := r.client, r.lastID
	if r.over {
		r.mu.Unlock()
		ch := make(chan AckMessage, 1)
		ch <- AckMessage{ID: in.ID, Interrupted: true, StreamGen: FormatStreamGen(r.gen)}
		return ch
	}
	// Under r.mu, so that detach sees every input that was submitted.
	ch, next := r.c.submit(r.ctx, client, last, in)
	r.lastID = next
	r.mu.Unlock()
	return ch
}

// follow starts or stops the picture as the Caller wants it by now. again
// subscribes anew when a subscription runs: from a new keyframe, with the
// inputs still held.
func (r *laneRun) follow(again, fresh bool) {
	r.liveMu.Lock()
	defer r.liveMu.Unlock()
	r.l.mu.Lock()
	want := r.l.stream
	r.l.mu.Unlock()
	r.mu.Lock()
	runs := r.live != nil
	r.mu.Unlock()
	switch {
	case !want:
		r.takeLive()
	case !runs || again:
		r.startLive(fresh)
	}
}

func (r *laneRun) startLive(fresh bool) {
	prev := r.takeLive()
	sub, err := r.c.subscribe(false, fresh, prev)
	if err != nil {
		return // the capture is over, which watch sees
	}
	r.mu.Lock()
	on := r.onRelay // a window taken over is as it was, and pace changes it
	r.mu.Unlock()
	if prev == nil {
		on = r.l.lane.OnRelay()
		sub.SetCadence(cadence(on))
		if rtt := r.l.lane.Link.RTT(); rtt > 0 {
			sub.UpdateRTT(rtt)
		}
	}
	done := make(chan struct{})
	r.mu.Lock()
	if r.over {
		r.mu.Unlock()
		r.c.unsubscribe(sub)
		return
	}
	r.live, r.liveDone, r.onRelay = sub, done, on
	r.mu.Unlock()
	go func() {
		defer close(done)
		r.pic.pump(sub)
	}()
}

// takeLive ends the running subscription and returns it once nothing writes
// for it any more.
func (r *laneRun) takeLive() hostSub {
	r.mu.Lock()
	sub, done := r.live, r.liveDone
	r.live, r.liveDone = nil, nil
	r.mu.Unlock()
	if sub == nil {
		return nil
	}
	r.c.unsubscribe(sub)
	<-done
	return sub
}

// shot sends one still picture as a group of its own, which its answer ends.
func (r *laneRun) shot(fresh bool, nonce uint64) {
	r.shotMu.Lock()
	defer r.shotMu.Unlock()
	fail := func(err error) {
		ae := envelope.As(err)
		if r.ctx.Err() != nil {
			ae = envelope.New(envelope.CodeSuperseded, "screen capture ended")
		}
		r.l.send(RecordAck, AckMessage{Code: ae.Code, Message: ae.Message, EchoNonce: nonce, StreamGen: FormatStreamGen(r.gen)})
	}
	sub, err := r.c.subscribe(true, fresh, nil)
	if err != nil {
		fail(err)
		return
	}
	defer r.c.unsubscribe(sub)
	w := pictureWriter{link: r.l.lane.Link, lane: r.l.lane, ctx: r.ctx, hello: r.c.Info()}
	defer w.abandon()
	var last uint64
	for {
		ev, ok := sub.next(r.ctx)
		switch {
		case !ok:
			fail(errScreenClosed)
			return
		case ev.hello != nil:
			w.hello = *ev.hello
		case ev.video != nil:
			last = ev.video.Seq
			if err := w.write(ev); err != nil {
				fail(err)
				return
			}
		case ev.end != nil:
			if w.cur == nil {
				fail(envelope.New(ev.end.Code, "%s", ev.end.Message))
				return
			}
			ok := ev.end.Code == "" || ev.end.Code == "ok"
			raw, err := encodeJSONRecordBytes(RecordAck, AckMessage{OK: ok, Code: ev.end.Code, Message: ev.end.Message, Seq: last, EchoNonce: nonce, StreamGen: FormatStreamGen(r.gen)})
			if err == nil {
				err = w.record(raw)
			}
			if err != nil {
				fail(err)
				return
			}
			w.finish()
			return
		}
	}
}

// --- the picture ---

// pictureWriter writes a subscription as groups. A group is complete in
// itself: a hello that names its capture and geometry, a keyframe, and what
// follows it.
type pictureWriter struct {
	link  tunnel.ScreenLink
	lane  *tunnel.ScreenLane
	ctx   context.Context
	hello HelloMessage // of the frames that come next
	buf   []byte

	mu    sync.Mutex
	cur   tunnel.Group
	prev  tunnel.Group // finished, and perhaps still on its way
	stale bool         // cur was cancelled in the middle of a write
	sub   hostSub
	since atomic.Int64 // when the write of a delta began, 0: none
}

var errGroupLost = errors.New("picture group was given up")

func (w *pictureWriter) pump(sub hostSub) {
	w.mu.Lock()
	w.sub = sub
	w.mu.Unlock()
	for {
		ev, ok := sub.next(w.ctx)
		if !ok || ev.end != nil {
			return
		}
		if ev.hello != nil {
			w.hello = *ev.hello
			continue
		}
		if w.write(ev) != nil {
			if w.ctx.Err() != nil {
				return
			}
			sub.lost()
		}
	}
}

// write writes one frame, a keyframe into a group of its own. What follows a
// group that was given up is dropped until the next keyframe.
func (w *pictureWriter) write(ev subscriberEvent) error {
	f := *ev.video
	key := f.Flags&FlagVideoKeyFrame != 0
	if key {
		if err := w.begin(f, ev.jumped); err != nil {
			return err
		}
	}
	w.mu.Lock()
	none := w.cur == nil
	w.mu.Unlock()
	if none {
		return nil
	}
	raw, err := encodeVideoRecordBytesInto(w.buf, f)
	if err != nil {
		return nil // larger than a record can be: skipped, like any lost frame
	}
	if cap(raw) <= maxReuseVideoBuf {
		w.buf = raw
	}
	if !key {
		w.since.Store(time.Now().UnixNano())
		defer w.since.Store(0)
	}
	return w.record(raw)
}

func (w *pictureWriter) begin(f VideoFrame, jumped bool) error {
	w.mu.Lock()
	cur, prev := w.cur, w.prev
	w.cur, w.prev = nil, nil
	if cur != nil && !jumped {
		w.prev = cur
	}
	w.mu.Unlock()
	if prev != nil {
		prev.Cancel()
	}
	if cur != nil {
		if jumped {
			cur.Cancel()
		} else {
			_ = cur.Finish()
		}
	}
	g, err := w.link.OpenGroup(w.ctx)
	if err != nil {
		return err
	}
	w.mu.Lock()
	if w.ctx.Err() != nil {
		w.mu.Unlock()
		g.Cancel()
		return w.ctx.Err()
	}
	w.cur, w.stale = g, false
	w.mu.Unlock()
	h := formatHelloForLane(w.lane, w.hello)
	h.Epoch = f.Epoch
	raw, err := encodeJSONRecordBytes(RecordHello, h)
	if err != nil {
		return err
	}
	return w.record(raw)
}

func (w *pictureWriter) record(raw []byte) error {
	w.mu.Lock()
	g := w.cur
	w.mu.Unlock()
	if g == nil {
		return errGroupLost
	}
	if _, err := g.Write(raw); err != nil {
		w.mu.Lock()
		stale := w.stale
		if w.cur == g {
			w.cur = nil
		}
		w.mu.Unlock()
		g.Cancel()
		if stale {
			return nil // for a keyframe that waits already
		}
		return err
	}
	w.lane.NoteTx(len(raw))
	return nil
}

// dropStale cancels the running group when a delta of it has been blocked for
// a while and a keyframe waits. A keyframe under way is never cancelled for
// the next one: on a slow path none would ever arrive.
func (w *pictureWriter) dropStale(now time.Time) {
	at := w.since.Load()
	if at == 0 || now.UnixNano()-at < int64(staleWrite) {
		return
	}
	w.mu.Lock()
	g, sub := w.cur, w.sub
	if g == nil || sub == nil || !sub.keyWaits() || w.since.Load() != at {
		w.mu.Unlock()
		return
	}
	w.stale = true
	w.mu.Unlock()
	sub.lost()
	g.Cancel()
}

func (w *pictureWriter) finish() {
	w.mu.Lock()
	g := w.cur
	w.cur = nil
	w.mu.Unlock()
	if g != nil {
		_ = g.Finish()
	}
}

// abandon gives up every group: nothing of them is sent any more.
func (w *pictureWriter) abandon() {
	w.mu.Lock()
	cur, prev := w.cur, w.prev
	w.cur, w.prev = nil, nil
	w.mu.Unlock()
	for _, g := range []tunnel.Group{cur, prev} {
		if g != nil {
			g.Cancel()
		}
	}
}

// ContinuousInput reports a touch move or a scroll: answered cumulatively,
// never one answer per event.
func ContinuousInput(in *InputMessage) bool {
	return in != nil && (in.Op == "scroll" || in.Op == "touch" && in.Action == "move")
}
