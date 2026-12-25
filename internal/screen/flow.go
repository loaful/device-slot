package screen

import (
	"math"
	"sync"
	"time"
)

const (
	// HostQueueFrames and HostQueueBytes bound the per-subscriber host video
	// queue, kept strictly separate from the wire credit window (v0.9.0 spec
	// §12): at most 16 unsent frames (more on the relay, QueueFrames) and
	// 512 KiB (behind the head keyframe when that keyframe alone exceeds 512 KiB: a valid oversized IDR is
	// queued alone instead of evicted by its first delta). On overflow the host jumps
	// to the freshest complete SPS/PPS+IDR (or drops every queued frame and
	// waits for the next keyframe), never dropping an arbitrary P-frame
	// while still sending its dependents.
	HostQueueFrames = 16
	HostQueueBytes  = 512 << 10

	// relayQueue is how much video the host queue holds on the relay, whose
	// stalls last up to about that long. Of the 20 frames a second that it shows
	// by default, HostQueueFrames are as much.
	relayQueue = 800 * time.Millisecond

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
	replay := append([]uint64(nil), prev.replaySeqs...)
	window, cadence := prev.window, prev.cadence
	sent, key, credited := prev.lastSentSeq, prev.lastKeySeq, prev.creditedSeq
	prev.mu.Unlock()
	c.mu.Lock()
	c.inFlightSeqs, c.replaySeqs = seqs, replay
	c.window, c.cadence = window, cadence
	c.lastSentSeq, c.lastKeySeq, c.creditedSeq = sent, key, credited
	c.mu.Unlock()
}

// OnSendKey records a keyframe sent with sequence number seq.
func (c *CreditWindow) OnSendKey(seq uint64) {
	c.OnSend(seq)
	c.mu.Lock()
	c.lastKeySeq = seq
	c.mu.Unlock()
}

// Abandon forgets what is in flight: it was given up and will never be
// credited.
func (c *CreditWindow) Abandon() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlightSeqs, c.replaySeqs = c.inFlightSeqs[:0], nil
	c.creditedSeq = max(c.creditedSeq, c.lastSentSeq)
}

// Unsend takes back the newest frame: it was given up and will never be
// credited, while those before it may still arrive.
func (c *CreditWindow) Unsend() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.inFlightSeqs); n > 0 && c.inFlightSeqs[n-1] == c.lastSentSeq {
		c.inFlightSeqs = c.inFlightSeqs[:n-1]
	}
}

// maxKeySerialization is the longest keyframe the queue waits behind.
const maxKeySerialization = 4 * time.Second

// maxSerializationFrames caps SerializationFrames (4 s at 60 fps).
const maxSerializationFrames = 240

// SerializationFrames bounds the deltas a host queue holds behind one
// keyframe serialization: the video of maxKeySerialization, at most
// maxSerializationFrames; HostQueueBytes still applies. A 200 KiB IDR at 1 Mbps serializes for ~1.6-3 s (B2).
func (c *CreditWindow) SerializationFrames() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return min(max(c.targetFPS*int(maxKeySerialization/time.Second), HostQueueFrames), maxSerializationFrames)
}

// QueueFrames bounds the frames a host queue holds. A relay often stands still
// for a moment and then catches up: a queue that is full before that drops the
// picture, and a new keyframe has to make the whole way.
func (c *CreditWindow) QueueFrames() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cadence != CreditCadenceRelay {
		return HostQueueFrames
	}
	return max(HostQueueFrames, int(math.Ceil(relayQueue.Seconds()*float64(c.targetFPS))))
}

// KeyInFlight reports a sent keyframe the Caller has not credited yet.
func (c *CreditWindow) KeyInFlight() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastKeySeq > c.creditedSeq
}

// OnCredit advances the cumulative credited sequence number (from either a
// piggybacked input credit or a standalone credit ack). Credits above
// lastSentSeq are clamped to lastSentSeq so a caller can never pre-credit
// future unsent frames.
func (c *CreditWindow) OnCredit(seq uint64) (advanced bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if seq > c.lastSentSeq {
		seq = c.lastSentSeq
	}
	if seq <= c.creditedSeq {
		return false
	}
	c.creditedSeq = seq
	// Drop all in-flight entries <= creditedSeq.
	cut := 0
	for cut < len(c.inFlightSeqs) && c.inFlightSeqs[cut] <= seq {
		cut++
	}
	if cut > 0 {
		c.inFlightSeqs = append(c.inFlightSeqs[:0], c.inFlightSeqs[cut:]...)
	}
	return true
}

const (
	// A path that lets no frame go for as long as standstill stands still.
	// Frames that wait for credit leave with every credit, which on the relay is
	// one CreditCadenceRelay apart.
	standstill = 300 * time.Millisecond
	// standstillLag is what a standstill counts for at most. It is a little and
	// not nothing for the sake of a path that needs as long for every frame.
	standstillLag = 100 * time.Millisecond
	// overflowTimes is how often in turn the queue overflows on a path that is
	// too slow to add up lag: hardly more than keyframes leave there.
	overflowTimes = 3
)

// lagMeter measures how far a path falls behind the picture while it carries
// it: by how much longer each frame waited in the host queue than the one that
// left just before. On a path that is too slow that adds up. One that stands
// still and catches up takes back more than its standstill counted for, however
// often that happens.
type lagMeter struct {
	at        time.Time // when the last frame left
	waited    time.Duration
	lag       time.Duration
	overflows int  // since the path last caught up
	credited  bool // since the last of them: a path that carries nothing for a while has one alone
}

// overflow notes that the queue dropped the picture.
func (m *lagMeter) overflow() {
	if m.credited {
		m.credited = false
		m.overflows++
	}
}

func (m *lagMeter) behind() time.Duration {
	if m.overflows >= overflowTimes {
		return max(m.lag, overload)
	}
	return m.lag
}

// left notes a frame that leaves at now after waiting in the queue. A keyframe
// may have replaced what waited before it, so it is compared with nothing.
func (m *lagMeter) left(now time.Time, waited time.Duration, key bool) {
	if !key {
		more := waited - m.waited
		if now.Sub(m.at) >= standstill {
			more = min(more, standstillLag)
		}
		m.lag = max(m.lag+more, 0)
		if waited < HostQueueAgePressure {
			m.overflows = 0
		}
	}
	m.at, m.waited = now, waited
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
