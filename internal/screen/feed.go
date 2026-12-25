package screen

import (
	"context"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// videoFeed hands the H.264 picture of one encoder to its subscribers: the
// newest group of pictures to who comes late, a new epoch when the geometry or
// the configuration changes, and a new keyframe when somebody cannot go on
// without one.
type videoFeed struct {
	fps     int // what the credit windows are sized for
	credits int // the first credit window, 0: by fps and route
	nowFn   func() time.Time
	hello   func(epoch, w, h, credits uint32) HelloMessage
	askKey  func() // asks the encoder for a keyframe, without waiting for it
	// sameEpoch: a keyframe that was asked for begins no epoch. A scrcpy-server
	// starts its encoder again for one.
	sameEpoch bool

	firstKey chan struct{} // closed with the first keyframe

	mu          sync.Mutex
	gop         *GOPCache
	subs        map[uint64]*Subscriber
	nextID      uint64
	lastAsked   time.Time
	askTimer    *time.Timer
	asked       uint64
	lastFrameAt time.Time
	over        bool
	end         EndMessage
	lost        bool // the device side ended it
}

func newVideoFeed(fps, credits, maxGOPBytes int, nowFn func() time.Time) *videoFeed {
	return &videoFeed{
		fps: fps, credits: credits, nowFn: nowFn,
		firstKey: make(chan struct{}), subs: map[uint64]*Subscriber{}, gop: NewGOPCache(0, 0, maxGOPBytes),
	}
}

func (f *videoFeed) geometry() (epoch, w, h uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gop.State()
}

// info is the hello of a new viewer.
func (f *videoFeed) info() HelloMessage {
	epoch, w, h := f.geometry()
	credits := f.credits
	if credits <= 0 {
		credits = ComputeCreditWindow(0, CreditCadenceDirect, f.fps)
	}
	return f.hello(epoch, w, h, uint32(credits))
}

// newID names a subscription or a client that only sends input.
func (f *videoFeed) newID() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	return f.nextID
}

func (f *videoFeed) ended() (end EndMessage, over, lost bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.end, f.over, f.lost
}

// shut ends the feed, once: nothing is asked of the encoder any more and nobody
// can subscribe. The caller hands the end to the subscribers it returns.
func (f *videoFeed) shut(end EndMessage, lost bool) (subs []*Subscriber, first bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.over {
		return nil, false
	}
	f.over, f.end, f.lost = true, end, lost
	if f.askTimer != nil {
		f.askTimer.Stop()
		f.askTimer = nil
	}
	for _, sub := range f.subs {
		subs = append(subs, sub)
	}
	clear(f.subs)
	return subs, true
}

// subscribe attaches a subscriber. One that only wants a shot gets the cached
// group of the current epoch, or waits for a new epoch when fresh is set or
// nothing is cached, and then the end "ok". With prev the new one takes over its
// lane: it keeps what is still in flight charged, and a keyframe that is on its
// way puts off the request for a fresh one until it is credited.
func (f *videoFeed) subscribe(shotOnly, fresh bool, prev *Subscriber) (*Subscriber, error) {
	f.mu.Lock()
	if f.over {
		code := f.end.Code
		f.mu.Unlock()
		return nil, envelope.New(code, "screen session is closed")
	}
	f.nextID++
	id := f.nextID
	initWin := f.credits
	if initWin <= 0 {
		initWin = ComputeCreditWindow(0, CreditCadenceDirect, f.fps)
	}
	epoch, w, h, snapFrames, snapValid := f.gop.Snapshot()
	hello := f.hello(epoch, w, h, uint32(initWin))
	cw := NewCreditWindow(initWin, f.fps)
	var lag lagMeter
	if prev != nil {
		cw.inherit(prev.credits)
		lag.lag = prev.behind() // the path is the same
		// A resync never replays the cached GOP: it waits for a fresh IDR.
		snapValid, snapFrames = false, nil
	}
	if f.credits <= 0 && !shotOnly && snapValid && len(snapFrames) > 0 && len(snapFrames) <= maxReplayFrames {
		rseqs := make([]uint64, len(snapFrames))
		for i, c := range snapFrames {
			rseqs[i] = c.Seq
		}
		cw.SetReplaySeqs(rseqs)
	}
	sub := &Subscriber{
		id:       id,
		feed:     f,
		shotOnly: shotOnly,
		credits:  cw,
		lag:      lag,
		notify:   make(chan struct{}, 1),
	}
	replayCap := sub.credits.Window()
	if f.credits <= 0 && !shotOnly && snapValid {
		replayCap = maxReplayFrames
	}

	needReset := false
	now := f.nowFn()

	if shotOnly {
		if !fresh && snapValid {
			// Serve directly from contiguous current-epoch GOP cache!
			sub.enqueueControl(subscriberEvent{hello: &hello})
			for _, c := range snapFrames {
				flags := FlagVideoSnapshot
				if c.KeyFrame {
					flags |= FlagVideoKeyFrame
				}
				ageMs := ageMillis(now, c.CapturedAt)
				vf := VideoFrame{
					Epoch:        c.Epoch,
					Seq:          c.Seq,
					PTS:          c.PTS,
					Flags:        flags,
					CaptureAgeMs: ageMs,
					AnnexB:       c.AnnexB,
				}
				sub.enqueueControl(subscriberEvent{video: &vf})
			}
			sub.closeWithEnd(&EndMessage{Code: "ok"})
			f.mu.Unlock()
			return sub, nil
		}
		// Need a fresh epoch (either --fresh or invalid GOP cache).
		sub.awaitingKeyframe = true
		switch {
		case fresh && f.sameEpoch:
			sub.minAsked = f.asked + 1
		case fresh:
			sub.minEpoch = epoch + 1
		}
		f.subs[id] = sub
		needReset = true
		f.mu.Unlock()
		if needReset {
			f.requestKey()
		}
		return sub, nil
	}

	// Live stream subscriber.
	sub.enqueueControl(subscriberEvent{hello: &hello})
	if snapValid && len(snapFrames) <= replayCap {
		// Deliver contiguous cached GOP immediately (only when it fits inside
		// the subscriber's credit window; never serve a truncated/gapped GOP).
		for _, c := range snapFrames {
			flags := uint8(0)
			if c.KeyFrame {
				flags |= FlagVideoKeyFrame
			}
			vf := VideoFrame{
				Epoch:        c.Epoch,
				Seq:          c.Seq,
				PTS:          c.PTS,
				Flags:        flags,
				CaptureAgeMs: ageMillis(now, c.CapturedAt),
				AnnexB:       c.AnnexB,
			}
			sub.enqueueControl(subscriberEvent{video: &vf})
		}
		sub.awaitingKeyframe = false
	} else {
		// Cache invalid or larger than subscriber credit window: wait for fresh
		// keyframe (with prepended config) and trigger rate-limited RESET_VIDEO.
		// A capture that has sent nothing yet begins with one by itself.
		sub.awaitingKeyframe = true
		needReset = !f.lastFrameAt.IsZero()
	}
	if needReset && prev != nil && cw.KeyInFlight() {
		sub.resetOwed, needReset = true, false
	}
	f.subs[id] = sub
	f.mu.Unlock()

	if needReset {
		f.requestKey()
	}
	return sub, nil
}

// attach is subscribe for a lane.
func (f *videoFeed) attach(shotOnly, fresh bool, prev hostSub) (hostSub, error) {
	p, _ := prev.(*Subscriber)
	sub, err := f.subscribe(shotOnly, fresh, p)
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// lastFrame is when the encoder last sent a frame, zero before the first.
func (f *videoFeed) lastFrame() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastFrameAt
}

// retire ends sub's stream and keeps the inputs of its client: a held gesture
// survives a new request on the same connection.
func (f *videoFeed) retire(sub *Subscriber) {
	f.mu.Lock()
	delete(f.subs, sub.id)
	f.mu.Unlock()
	sub.retire()
}

// requestKey asks the encoder for a keyframe, at most once a second. A request
// that comes too early is made when the second is over, so that who waits for it
// (a fresh shot, a queue that overflowed) does not wait for ever.
func (f *videoFeed) requestKey() {
	f.mu.Lock()
	if f.over {
		f.mu.Unlock()
		return
	}
	now := f.nowFn()
	if since := now.Sub(f.lastAsked); !f.lastAsked.IsZero() && since < ResetVideoMinInterval {
		if f.askTimer == nil {
			f.askTimer = time.AfterFunc(ResetVideoMinInterval-since, func() {
				f.mu.Lock()
				f.askTimer = nil
				f.mu.Unlock()
				f.requestKey()
			})
		}
		f.mu.Unlock()
		return
	}
	if f.askTimer != nil {
		f.askTimer.Stop()
		f.askTimer = nil
	}
	f.lastAsked = now
	f.asked++
	f.mu.Unlock()
	f.askKey()
}

// onSession begins a new epoch with a picture of w x h.
func (f *videoFeed) onSession(w, h uint32) {
	f.mu.Lock()
	newEpoch := f.gop.OnSessionMeta(w, h)
	hello := f.hello(newEpoch, w, h, 0)
	for _, sub := range f.subs {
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
	f.mu.Unlock()
}

// onConfig takes the SPS and PPS of the frames that follow.
func (f *videoFeed) onConfig(data []byte) {
	f.mu.Lock()
	epoch, epochChanged, seq := f.gop.OnConfig(data)
	_, w, h := f.gop.State()
	var hello *HelloMessage
	if epochChanged {
		hm := f.hello(epoch, w, h, 0)
		hello = &hm
	}
	cfgBytes := f.gop.Config()
	for _, sub := range f.subs {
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
	f.mu.Unlock()
}

// onFrame takes one encoded frame.
func (f *videoFeed) onFrame(pts uint64, key bool, data []byte) {
	now := f.nowFn()
	f.mu.Lock()
	frame, accepted := f.gop.OnFrame(pts, key, data, now)
	if !accepted {
		f.mu.Unlock()
		f.requestKey()
		return
	}
	if frame.KeyFrame && f.lastFrameAt.IsZero() {
		close(f.firstKey)
	}
	f.lastFrameAt = now
	_, w, h := f.gop.State()
	needReset := false
	var completedShots []*Subscriber

	for _, sub := range f.subs {
		if sub.shotOnly {
			if !frame.KeyFrame {
				continue
			}
			if frame.Epoch < sub.minEpoch || f.asked < sub.minAsked {
				continue
			}
			hello := f.hello(frame.Epoch, w, h, 0)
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
		delete(f.subs, cs.id)
	}
	f.mu.Unlock()

	if needReset {
		f.requestKey()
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

type subscriberEvent struct {
	hello *HelloMessage
	video *VideoFrame
	end   *EndMessage
	at    time.Time // when a live video frame was queued (age pressure)
	// jumped marks a keyframe that replaces frames nobody will send: what was
	// sent before it is worth nothing any more either.
	jumped bool
}

// Subscriber receives framed device-slot-screen/1 events from a videoFeed: an
// evictable host video queue (QueueFrames, HostQueueBytes) decoupled
// from the RTT-sized wire credit window, which is charged only when a frame
// is popped for the wire (v0.9.0 spec §12).
type Subscriber struct {
	id       uint64
	feed     *videoFeed
	shotOnly bool
	minAsked uint64 // a shot waits for the answer to this request for a keyframe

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
	// (sent, not credited). The keyframe request waits for its credit, so a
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
	if sub.feed == nil {
		return time.Now()
	}
	return sub.feed.nowFn()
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
		sub.feed.requestKey()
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
	if reset && sub.feed != nil {
		sub.feed.requestKey()
	}
	select {
	case sub.notify <- struct{}{}:
	default:
	}
}

// SetCadence sizes this subscriber's credit window for the credit issuer
// cadence of its lane (spec §12: 80 ms on QUIC, 250 ms on relay).
func (sub *Subscriber) SetCadence(cadence time.Duration) {
	sub.credits.SetCadence(cadence, sub.feed == nil || sub.feed.credits <= 0)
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
// next keyframe. needReset asks for a rate-limited keyframe request.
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
