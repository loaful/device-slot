package screen

import (
	"math"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	// HostQueueFrames and HostQueueBytes bound the per-subscriber host video
	// queue, kept strictly separate from the wire credit window (v0.9.0 spec
	// §12): at most 16 unsent frames and 512 KiB (behind the head keyframe
	// when that keyframe alone exceeds 512 KiB: a valid oversized IDR is
	// queued alone instead of evicted by its first delta). On overflow the host jumps
	// to the freshest complete SPS/PPS+IDR (or drops every queued frame and
	// waits for the next keyframe), never dropping an arbitrary P-frame
	// while still sending its dependents.
	HostQueueFrames = 16
	HostQueueBytes  = 512 << 10

	// HostQueueAgePressure is the queue age that counts as pressure: a
	// keyframe arriving while the oldest unsent frame waited this long
	// replaces everything queued before it.
	HostQueueAgePressure = 100 * time.Millisecond

	// MaxStandaloneCreditsPerSecond caps standalone c2h credit messages on
	// relay so the Cloudflare Worker's bidirectional 200,000-frame cap is
	// never exhausted by per-frame ACKs (spec §12, §14).
	MaxStandaloneCreditsPerSecond = 4

	// StandaloneCreditInterval is the minimum spacing between standalone c2h
	// credit messages on relay (250 ms = at most 4/s).
	StandaloneCreditInterval = time.Second / MaxStandaloneCreditsPerSecond

	// CreditCadenceDirect and CreditCadenceRelay are the WAN credit
	// issuer's standalone cadence per path class (spec §12): 80 ms on QUIC,
	// 250 ms (<= 4/s) on relay. Credits also ride every input for free.
	CreditCadenceDirect = 80 * time.Millisecond
	CreditCadenceRelay  = StandaloneCreditInterval

	// ResetVideoMinInterval enforces at most one host RESET_VIDEO per second.
	ResetVideoMinInterval = time.Second

	// creditConsumeSlack is the consumer's own share of the credit loop:
	// the consumed watermark is sent every 2 frames or within 40 ms, plus
	// the present.
	creditConsumeSlack = 50 * time.Millisecond
	// creditAssumedRTT sizes the window before the first RTT report.
	creditAssumedRTT = 150 * time.Millisecond

	minCreditWindow = 4
	// maxReplayFrames bounds the cached-GOP bootstrap replay on the
	// initial local subscribe.
	maxReplayFrames = 120
)

// ComputeCreditWindow sizes the in-flight wire credit window (spec §12):
// ceil((RTT + cadence + consumer slack) x FPS) + 2 frames, capped by the
// path budget of one second of video in flight. An unknown RTT (<= 0)
// assumes 150 ms; an unknown cadence assumes the direct cadence.
func ComputeCreditWindow(rtt, cadence time.Duration, targetFPS int) int {
	if targetFPS <= 0 {
		targetFPS = 20
	}
	if cadence <= 0 {
		cadence = CreditCadenceDirect
	}
	if rtt <= 0 {
		rtt = creditAssumedRTT
	}
	win := int(math.Ceil((rtt+cadence+creditConsumeSlack).Seconds()*float64(targetFPS))) + 2
	budget := max(targetFPS, minCreditWindow)
	return min(max(win, minCreditWindow), budget)
}

// CreditWindow tracks in-flight video frames for one subscriber, separating
// wire credit accounting from the shallow host producer queue.
type CreditWindow struct {
	mu          sync.Mutex
	window      int
	targetFPS   int
	cadence     time.Duration
	replaySeqs  []uint64
	sentCount   uint64
	lastSentSeq uint64
	lastKeySeq  uint64 // the last keyframe sent
	creditedSeq uint64
	// seqOrder maps sent sequence numbers currently in flight (monotonically increasing).
	inFlightSeqs []uint64
	inFlightAt   []time.Time // send time of each in-flight frame
	// lastCredit is when the Caller last credited a frame (the
	// busy-direction rule, spec §9).
	lastCredit time.Time
	path       tunnel.PathRTT
}

// NewCreditWindow initializes a CreditWindow with an explicit starting window
// (or the pre-RTT window at the direct cadence if initial <= 0).
func NewCreditWindow(initial, targetFPS int) *CreditWindow {
	if targetFPS <= 0 {
		targetFPS = 20
	}
	if initial <= 0 {
		initial = ComputeCreditWindow(0, CreditCadenceDirect, targetFPS)
	}
	return &CreditWindow{
		window:    initial,
		targetFPS: targetFPS,
		cadence:   CreditCadenceDirect,
	}
}

// SetCadence sets the credit issuer's cadence of the lane this window
// serves (CreditCadenceRelay or CreditCadenceDirect). An explicit initial
// window stays until the first RTT report.
func (c *CreditWindow) SetCadence(cadence time.Duration, resize bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cadence = cadence
	if resize {
		c.window = ComputeCreditWindow(0, cadence, c.targetFPS)
	}
}

// SetReplaySeqs records the sequence numbers of cached GOP frames replayed at
// live Subscribe time (produced before the subscriber joined) so they neither
// starve live frames while queued in sub.queue nor shrink live BDP headroom if
// UpdateRTT arrives before their cumulative credit returns. Once credited, each
// replay seq drops out and effectiveWindow converges back to c.window.
func (c *CreditWindow) SetReplaySeqs(seqs []uint64) {
	c.mu.Lock()
	c.replaySeqs = append(c.replaySeqs[:0], seqs...)
	c.mu.Unlock()
}

func (c *CreditWindow) effectiveWindowLocked() int {
	win := c.window
	if len(c.replaySeqs) > 0 {
		extra := 0
		for _, seq := range c.replaySeqs {
			if seq > c.creditedSeq {
				extra++
			}
		}
		if extra == 0 {
			c.replaySeqs = nil
		} else {
			win += extra
			if win > maxReplayFrames {
				win = maxReplayFrames
			}
		}
	}
	return win
}

// Window returns the current in-flight credit limit.
func (c *CreditWindow) Window() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.effectiveWindowLocked()
}

// UpdateRTT resizes the credit window from a freshly measured echo RTT.
func (c *CreditWindow) UpdateRTT(rtt time.Duration) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path.Add(rtt)
	c.window = ComputeCreditWindow(rtt, c.cadence, c.targetFPS)
	return c.effectiveWindowLocked()
}

// InFlight returns the number of sent frames not yet covered by cumulative credits.
func (c *CreditWindow) InFlight() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inFlightSeqs)
}

// CanSend reports whether at least one frame slot is available in the wire
// credit window.
func (c *CreditWindow) CanSend() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.inFlightSeqs) < c.effectiveWindowLocked()
}

// OnSend records a video frame sent with sequence number seq.
func (c *CreditWindow) OnSend(seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sentCount++
	c.lastSentSeq = seq
	if seq > c.creditedSeq {
		c.inFlightSeqs = append(c.inFlightSeqs, seq)
		c.inFlightAt = append(c.inFlightAt, time.Now())
	}
}

// inherit takes over prev's in-flight accounting: a re-subscription of the
// same lane (a resync) keeps every frame still in flight charged, so it
// never opens a second window on a bottleneck.
func (c *CreditWindow) inherit(prev *CreditWindow) {
	if prev == nil || prev == c {
		return
	}
	prev.mu.Lock()
	seqs := append([]uint64(nil), prev.inFlightSeqs...)
	at := append([]time.Time(nil), prev.inFlightAt...)
	replay := append([]uint64(nil), prev.replaySeqs...)
	window, cadence, path := prev.window, prev.cadence, prev.path
	sent, key, credited, last := prev.lastSentSeq, prev.lastKeySeq, prev.creditedSeq, prev.lastCredit
	prev.mu.Unlock()
	c.mu.Lock()
	c.inFlightSeqs, c.inFlightAt, c.replaySeqs = seqs, at, replay
	c.window, c.cadence, c.path = window, cadence, path
	c.lastSentSeq, c.lastKeySeq, c.creditedSeq, c.lastCredit = sent, key, credited, last
	c.mu.Unlock()
}

// OnSendKey records a keyframe sent with sequence number seq.
func (c *CreditWindow) OnSendKey(seq uint64) {
	c.OnSend(seq)
	c.mu.Lock()
	c.lastKeySeq = seq
	c.mu.Unlock()
}

// NoteWireSend refreshes the send timestamp of an in-flight frame when the
// lane writer actually hands it to lane.Video.Write (clamping any frames still
// queued behind it in vidCh to at least at), so time spent waiting behind an
// earlier frame's serialization does not prematurely age subsequent frames'
// 4 s busy-direction stall clock.
func (c *CreditWindow) NoteWireSend(seq uint64, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, s := range c.inFlightSeqs {
		if s < seq {
			continue
		}
		if s == seq {
			for j := i; j < len(c.inFlightAt); j++ {
				if at.After(c.inFlightAt[j]) {
					c.inFlightAt[j] = at
				}
			}
		}
		return
	}
}

// maxSerializationFrames caps SerializationFrames (4 s at 60 fps).
const maxSerializationFrames = 240

// SerializationFrames bounds the deltas a host queue holds behind one
// keyframe serialization (spec §12): the video of the Host's busy bound
// (screenBusyTimeout, 4 s: a keyframe uncredited that long declares the
// carrier lost), at most maxSerializationFrames; HostQueueBytes still
// applies. A 200 KiB IDR at 1 Mbps serializes for ~1.6-3 s (B2).
func (c *CreditWindow) SerializationFrames() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return min(max(c.targetFPS*int(screenBusyTimeout/time.Second), HostQueueFrames), maxSerializationFrames)
}

// KeyInFlight reports a sent keyframe the Caller has not credited yet.
func (c *CreditWindow) KeyInFlight() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastKeySeq > c.creditedSeq
}

// LastSent is the highest video sequence sent.
func (c *CreditWindow) LastSent() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSentSeq
}

// StalledFor reports how long the video direction has been busy without
// a peer receipt (spec §9 Dead: outstanding sent bytes and no
// authenticated receipt): the age of the oldest uncredited frame, or the
// time since the last credit when that is later. 0 with nothing in
// flight: a static screen never stalls, at any frame rate (codex S2-6).
func (c *CreditWindow) StalledFor(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.inFlightAt) == 0 {
		return 0
	}
	since := c.inFlightAt[0]
	if c.lastCredit.After(since) {
		since = c.lastCredit
	}
	return now.Sub(since)
}

// Stalled reports a video direction busy without a receipt for longer than
// its path explains: the carrier is lost.
func (c *CreditWindow) Stalled(now time.Time) bool {
	c.mu.Lock()
	limit := c.path.LaneStall(screenBusyTimeout)
	c.mu.Unlock()
	return c.StalledFor(now) >= limit
}

// OnCredit advances the cumulative credited sequence number (from either a
// piggybacked input credit or a standalone credit ack). Credits above
// lastSentSeq are clamped to lastSentSeq so a caller can never pre-credit
// future unsent frames.
func (c *CreditWindow) OnCredit(seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq > c.lastSentSeq {
		seq = c.lastSentSeq
	}
	if seq <= c.creditedSeq {
		return
	}
	c.lastCredit = time.Now()
	c.creditedSeq = seq
	// Drop all in-flight entries <= creditedSeq.
	cut := 0
	for cut < len(c.inFlightSeqs) && c.inFlightSeqs[cut] <= seq {
		cut++
	}
	if cut > 0 {
		c.inFlightSeqs = append(c.inFlightSeqs[:0], c.inFlightSeqs[cut:]...)
		c.inFlightAt = append(c.inFlightAt[:0], c.inFlightAt[cut:]...)
	}
}

// CreditPacer is the rate primitive of the Caller's WAN credit issuer (v0.9.0
// spec §12): it holds the cumulative watermark to credit, piggybacks it on
// every input for free, and spaces standalone credit messages by the
// path's cadence (80 ms on QUIC, 250 ms = <= 4/s on relay).
type CreditPacer struct {
	mu             sync.Mutex
	receivedSeq    uint64
	lastSentSeq    uint64
	lastStandalone time.Time
	cadence        time.Duration
	now            func() time.Time
}

// NewCreditPacer creates a CreditPacer at the relay cadence (<= 4/s).
func NewCreditPacer(now func() time.Time) *CreditPacer {
	if now == nil {
		now = time.Now
	}
	return &CreditPacer{now: now, cadence: StandaloneCreditInterval}
}

// SetCadence sets the minimum spacing of standalone credits.
func (p *CreditPacer) SetCadence(d time.Duration) {
	p.mu.Lock()
	p.cadence = d
	p.mu.Unlock()
}

// Reset forgets every received and credited seq: a new stream generation
// counts credits afresh (docs/screen-wire.md §6).
func (p *CreditPacer) Reset() {
	p.mu.Lock()
	p.receivedSeq, p.lastSentSeq = 0, 0
	p.mu.Unlock()
}

// NoteReceived raises the watermark to credit to seq.
func (p *CreditPacer) NoteReceived(seq uint64) {
	p.mu.Lock()
	if seq > p.receivedSeq {
		p.receivedSeq = seq
	}
	p.mu.Unlock()
}

// TakePiggyback returns the latest cumulative video seq to piggyback onto an
// outgoing input message and marks it sent (zero standalone message cost).
func (p *CreditPacer) TakePiggyback() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.receivedSeq > p.lastSentSeq {
		p.lastSentSeq = p.receivedSeq
	}
	return p.receivedSeq
}

// TakeStandalone returns (seq, true) if the watermark advanced since the
// last credit and at least the cadence elapsed since the previous standalone
// credit message.
func (p *CreditPacer) TakeStandalone() (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.receivedSeq <= p.lastSentSeq {
		return 0, false
	}
	now := p.now()
	if !p.lastStandalone.IsZero() && now.Sub(p.lastStandalone) < p.cadence {
		return 0, false
	}
	p.lastSentSeq = p.receivedSeq
	p.lastStandalone = now
	return p.receivedSeq, true
}

const (
	// ConsumedAckFrames and ConsumedAckDelay pace a local consumer's
	// consumed watermark (spec §12): a RecordAck{seq} every 2 frames, or
	// within 40 ms of the last unreported frame. It travels only over
	// screen.sock, at zero WAN cost.
	ConsumedAckFrames = 2
	ConsumedAckDelay  = 40 * time.Millisecond
)

// ConsumedWatermark paces one local consumer's consumed watermark: the
// highest video seq it presented or dropped.
type ConsumedWatermark struct {
	mu        sync.Mutex
	consumed  uint64
	reported  uint64
	count     int       // frames consumed since the last report
	pendingAt time.Time // when the oldest unreported frame was consumed
}

// Reset forgets the watermark (a new stream generation).
func (w *ConsumedWatermark) Reset() {
	w.mu.Lock()
	w.consumed, w.reported, w.count, w.pendingAt = 0, 0, 0, time.Time{}
	w.mu.Unlock()
}

// Consume records seq as consumed at now and returns the watermark to
// report when ConsumedAckFrames frames are unreported.
func (w *ConsumedWatermark) Consume(seq uint64, now time.Time) (uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if seq <= w.consumed {
		return 0, false
	}
	w.consumed = seq
	if w.count == 0 {
		w.pendingAt = now
	}
	w.count++
	if w.count < ConsumedAckFrames {
		return 0, false
	}
	return w.takeLocked()
}

// Due returns the watermark to report when an unreported frame has waited
// ConsumedAckDelay (call it on a timer finer than the delay).
func (w *ConsumedWatermark) Due(now time.Time) (uint64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.count == 0 || now.Sub(w.pendingAt) < ConsumedAckDelay {
		return 0, false
	}
	return w.takeLocked()
}

func (w *ConsumedWatermark) takeLocked() (uint64, bool) {
	w.count, w.pendingAt = 0, time.Time{}
	if w.consumed <= w.reported {
		return 0, false
	}
	w.reported = w.consumed
	return w.consumed, true
}
