package screen

import (
	"math"
	"sync"
	"time"
)

const (
	// ProducerQueueCapacity is the per-subscriber host producer queue kept
	// strictly separate from the RTT-sized wire credit window (spec §3.2 step 7).
	// Sized to cushion >= 1 s of 20 fps delta frames while a 120-200 KiB IDR
	// keyframe serializes over a 1 Mbps WAN/Relay link without firing a spurious
	// RESET_VIDEO keyframe loop while wire credits are still available.
	ProducerQueueCapacity = 24

	// MaxStandaloneCreditsPerSecond caps standalone c2h credit messages so the
	// Cloudflare Worker's bidirectional 200,000-frame cap is never exhausted by
	// per-frame ACKs (v0.5.0 spec §3.2 step 7, §3.4).
	MaxStandaloneCreditsPerSecond = 4

	// StandaloneCreditInterval is the minimum spacing between standalone c2h
	// credit messages (250 ms = at most 4/s).
	StandaloneCreditInterval = time.Second / MaxStandaloneCreditsPerSecond

	// ResetVideoMinInterval enforces at most one host RESET_VIDEO per second.
	ResetVideoMinInterval = time.Second

	minCreditWindow     = 4
	defaultCreditWindow = 16
	maxCreditWindow     = 120
)

// ComputeCreditWindow sizes the in-flight wire credit window from measured RTT
// plus the standalone credit return cadence (250 ms at <= 4/s) and target FPS
// so low-RTT direct (60 fps) and high-RTT relay (20 fps) both sustain full
// frame rate without tripping RESET_VIDEO (v0.5.0 spec §3.2 step 7).
func ComputeCreditWindow(rtt time.Duration, targetFPS int) int {
	if targetFPS <= 0 {
		targetFPS = 20
	}
	if rtt <= 0 {
		win := int(math.Ceil(StandaloneCreditInterval.Seconds() * float64(targetFPS) * 1.5))
		if win < defaultCreditWindow {
			win = defaultCreditWindow
		}
		if win > maxCreditWindow {
			win = maxCreditWindow
		}
		return win
	}
	feedback := rtt + 2*StandaloneCreditInterval
	bdp := feedback.Seconds() * float64(targetFPS)
	win := int(math.Ceil(bdp * 1.5))
	if win < defaultCreditWindow {
		win = defaultCreditWindow
	}
	if win > maxCreditWindow {
		win = maxCreditWindow
	}
	return win
}

// CreditWindow tracks in-flight video frames for one subscriber, separating
// wire credit accounting from the shallow host producer queue.
type CreditWindow struct {
	mu          sync.Mutex
	window      int
	targetFPS   int
	replaySeqs  []uint64
	sentCount   uint64
	lastSentSeq uint64
	creditedSeq uint64
	// seqOrder maps sent sequence numbers currently in flight (monotonically increasing).
	inFlightSeqs []uint64
	// fullSince is when the window last filled; lastCredit when the Caller
	// last credited a frame (the busy-direction rule, spec §9).
	fullSince, lastCredit time.Time
}

// NewCreditWindow initializes a CreditWindow with an explicit starting window
// (or defaultCreditWindow if initial <= 0).
func NewCreditWindow(initial, targetFPS int) *CreditWindow {
	if initial <= 0 {
		initial = defaultCreditWindow
	}
	if targetFPS <= 0 {
		targetFPS = 20
	}
	return &CreditWindow{
		window:    initial,
		targetFPS: targetFPS,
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
			if win > maxCreditWindow {
				win = maxCreditWindow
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
	c.window = ComputeCreditWindow(rtt, c.targetFPS)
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
	if c.fullSince.IsZero() && len(c.inFlightSeqs) >= c.effectiveWindowLocked() {
		c.fullSince = time.Now()
	}
}

// LastSent is the highest video sequence sent.
func (c *CreditWindow) LastSent() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastSentSeq
}

// StalledFor reports how long the video direction has been busy without
// progress: the window is full, and it has been full and uncredited for
// the returned duration (0 when frames can still be sent). A static screen
// never fills the window, so it never stalls (spec §9).
func (c *CreditWindow) StalledFor(now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fullSince.IsZero() || len(c.inFlightSeqs) < c.effectiveWindowLocked() {
		return 0
	}
	since := c.fullSince
	if c.lastCredit.After(since) {
		since = c.lastCredit
	}
	return now.Sub(since)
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
	}
	if len(c.inFlightSeqs) < c.effectiveWindowLocked() {
		c.fullSince = time.Time{}
	}
}

// CreditPacer enforces the caller-side <= 4 standalone credit messages/second
// cap while allowing immediate piggybacking on input messages.
type CreditPacer struct {
	mu             sync.Mutex
	receivedSeq    uint64
	lastSentSeq    uint64
	lastStandalone time.Time
	now            func() time.Time
}

// NewCreditPacer creates a caller-side CreditPacer.
func NewCreditPacer(now func() time.Time) *CreditPacer {
	if now == nil {
		now = time.Now
	}
	return &CreditPacer{now: now}
}

// Reset forgets every received and credited seq: a new stream generation
// counts credits afresh (docs/screen-wire.md §6).
func (p *CreditPacer) Reset() {
	p.mu.Lock()
	p.receivedSeq, p.lastSentSeq = 0, 0
	p.mu.Unlock()
}

// NoteReceived records a received video frame sequence number.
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

// TakeStandalone returns (seq, true) if new frames have arrived since the last
// credit and at least StandaloneCreditInterval (250 ms) has elapsed since the
// previous standalone credit message.
func (p *CreditPacer) TakeStandalone() (uint64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.receivedSeq <= p.lastSentSeq {
		return 0, false
	}
	now := p.now()
	if !p.lastStandalone.IsZero() && now.Sub(p.lastStandalone) < StandaloneCreditInterval {
		return 0, false
	}
	p.lastSentSeq = p.receivedSeq
	p.lastStandalone = now
	return p.receivedSeq, true
}
