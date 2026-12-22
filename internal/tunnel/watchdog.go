package tunnel

import (
	"slices"
	"sync"
	"time"
)

const (
	// Idle carriers (no open stream, no screen; v0.9.0 spec §9): a ctl
	// challenge after 10 s with no authenticated inbound ctl traffic, dead
	// 10 s later (20 s in all).
	DefaultCtlIdleTimeout = 10 * time.Second
	DefaultCtlAckTimeout  = 10 * time.Second
	// DefaultDataAckTimeout bounds an idle carrier's transmitted data-lane
	// record without an authenticated peer RX report (20 s). Unsent bytes
	// queued behind smux flow control are never tracked.
	DefaultDataAckTimeout = 20 * time.Second

	// Active carriers (an open stream or screen; v0.9.0 spec §9): an
	// authenticated nonce challenge every 1 s whose reply expires 1 s after
	// its scheduled send (a stalled writer counts); 3 consecutive misses
	// (3.0-4.05 s from a blackhole) or 4 s with transmitted data-lane bytes
	// and no authenticated peer receipt declare the carrier dead.
	DefaultActiveInterval      = time.Second
	DefaultActiveReplyDeadline = time.Second
	DefaultActiveMisses        = 3
	DefaultBusyAckTimeout      = 4 * time.Second
	// DefaultDataRXReportInterval bounds coalescing of data_rx_ack reports so
	// steady bulk uploads emit ~2 tiny ctl frames/sec while idle/single frames
	// report immediately.
	DefaultDataRXReportInterval = 500 * time.Millisecond

	dataTXBucketGranularity = 100 * time.Millisecond

	// maxExpiredActiveChallenges bounds the ring of recently expired active
	// challenges whose late authenticated replies (within BusyAckTimeout)
	// still prove end-to-end liveness under TCP HoL / bufferbloat.
	maxExpiredActiveChallenges = 10
)

// StallGrace is what a loss bound adds for a path of round trip rtt: 1 s per
// 450 ms, at most 3 s. TCP repairs a lost segment after at least one round
// trip and doubles the wait each time, so two losses in a row silence a
// 900 ms path for about 4 s without the path being gone. A LAN or an
// ordinary relay adds nothing and keeps the 3 s and 4 s bounds.
func StallGrace(rtt time.Duration) time.Duration {
	return min(max(rtt, 0)/(450*time.Millisecond), 3) * time.Second
}

// PathRTT is a path's round trip as the loss bounds see it: the least of the
// latest three samples, so queueing delay that has drained stops counting at
// once. The zero value has no sample.
type PathRTT struct {
	recent [3]time.Duration
	n      int
}

// Add records one measured round trip.
func (p *PathRTT) Add(d time.Duration) {
	if d <= 0 {
		return
	}
	p.recent[p.n%len(p.recent)] = d
	p.n++
}

// RTT is the path round trip, zero before a sample.
func (p *PathRTT) RTT() time.Duration {
	if p.n == 0 {
		return 0
	}
	return slices.Min(p.recent[:min(p.n, len(p.recent))])
}

// Grace is StallGrace of the path round trip.
func (p *PathRTT) Grace() time.Duration { return StallGrace(p.RTT()) }

// maxLaneStall caps LaneStall.
const maxLaneStall = 12 * time.Second

// LaneStall bounds one busy lane without a receipt while the ctl lane still
// answers (its own misses declare a dead path in 3 s): base, or 16 round
// trips when that is longer. Every relay lane is a TCP connection of its own,
// and three losses in a row keep it silent for about ten round trips; a
// replacement carrier costs as much and breaks the open streams.
func (p *PathRTT) LaneStall(base time.Duration) time.Duration {
	return max(base, min(16*p.RTT(), maxLaneStall))
}

// WatchdogConfig tunes the independent monotonic liveness watchdog (spec §5.4).
// Zero durations default to the spec §5.4 values (10 s / 20 s / 30 s).
type WatchdogConfig struct {
	CtlIdleTimeout       time.Duration
	CtlAckTimeout        time.Duration
	DataAckTimeout       time.Duration
	ActiveInterval       time.Duration
	ActiveReplyDeadline  time.Duration
	ActiveMisses         int
	BusyAckTimeout       time.Duration
	DataRXReportInterval time.Duration
	TickInterval         time.Duration
	// NowMono returns a monotonically non-decreasing duration. Defaults to
	// time.Since(startTime) when nil.
	NowMono func() time.Duration
	// Disabled turns off the watchdog (only for isolated unit tests that inject
	// custom non-liveness scenarios; production sessions always enable it).
	Disabled bool
}

func (c WatchdogConfig) normalized() WatchdogConfig {
	out := c
	if out.CtlIdleTimeout <= 0 {
		out.CtlIdleTimeout = DefaultCtlIdleTimeout
	}
	if out.CtlAckTimeout <= 0 {
		out.CtlAckTimeout = DefaultCtlAckTimeout
	}
	if out.DataAckTimeout <= 0 {
		out.DataAckTimeout = DefaultDataAckTimeout
	}
	if out.DataRXReportInterval <= 0 {
		out.DataRXReportInterval = DefaultDataRXReportInterval
	}
	if out.ActiveInterval <= 0 {
		out.ActiveInterval = DefaultActiveInterval
	}
	if out.ActiveReplyDeadline <= 0 {
		out.ActiveReplyDeadline = DefaultActiveReplyDeadline
	}
	if out.ActiveMisses <= 0 {
		out.ActiveMisses = DefaultActiveMisses
	}
	if out.BusyAckTimeout <= 0 {
		out.BusyAckTimeout = DefaultBusyAckTimeout
	}
	if out.TickInterval <= 0 {
		minWindow := min(out.CtlIdleTimeout, out.CtlAckTimeout, out.DataAckTimeout, out.DataRXReportInterval, out.ActiveInterval, out.ActiveReplyDeadline, out.BusyAckTimeout)
		tick := minWindow / 4
		if tick <= 0 {
			tick = 5 * time.Millisecond
		}
		if tick > 50*time.Millisecond {
			tick = 50 * time.Millisecond
		}
		out.TickInterval = tick
	}
	if out.NowMono == nil {
		start := time.Now()
		out.NowMono = func() time.Duration { return time.Since(start) }
	}
	return out
}

type activeChallenge struct {
	nonce   string
	attempt uint32
	sched   time.Duration // its liveness deadline counts from here
	sentAt  time.Duration // when it was handed to the ctl lane (the RTT start)
}

type dataTXBucket struct {
	seq    uint64
	sentAt time.Duration
}

// livenessWatchdog enforces spec §5.4 independent monotonic liveness on both
// ctl and data lanes without ever blocking on ctl writes or smux flow control.
type livenessWatchdog struct {
	cfg WatchdogConfig

	sendChallenge func(nonce string, attempt uint32)
	sendDataRXAck func(seq uint64)
	onLost        func()
	// isActive reports an open stream or screen (nil: always idle).
	isActive func() bool

	mu               sync.Mutex
	stopped          bool
	lastCtlAuthRX    time.Duration
	lastAnyAuthRX    time.Duration
	challengePending bool
	challengeNonce   string
	challengeAttempt uint32
	challengeSentAt  time.Duration
	// challengeRTTFrom is when the pending idle challenge was handed to
	// the ctl lane: its answer samples the RTT from here, never from a
	// schedule a late watchdog step fell behind.
	challengeRTTFrom time.Duration

	// Active mode: challenges scheduled every ActiveInterval, each expiring
	// ActiveReplyDeadline after its scheduled send.
	wasActive   bool
	activeSince time.Duration
	nextSched   time.Duration
	outstanding []activeChallenge
	expired     []activeChallenge
	misses      int
	// rtt is the smoothed round trip of answered liveness challenges (an
	// EWMA, 1/8 weight; zero until the first answer): the carrier RTT a
	// relay path reports in its zero-secret link telemetry.
	rtt  time.Duration
	path PathRTT

	// Data-lane TX tracking: only transmitted records awaiting peer auth RX.
	peerDataRXSeq uint64
	pendingDataTX []dataTXBucket
	// lastReceipt is when the peer last acknowledged new data-lane records.
	lastReceipt time.Duration

	// Local data-lane RX reporting (coalesced over ctl).
	localDataRXSeq    uint64
	lastSentDataRXSeq uint64
	lastDataRXReport  time.Duration

	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

func newLivenessWatchdog(
	cfg WatchdogConfig,
	sendChallenge func(nonce string, attempt uint32),
	sendDataRXAck func(seq uint64),
	onLost func(),
	isActive func() bool,
) *livenessWatchdog {
	norm := cfg.normalized()
	now := norm.NowMono()
	w := &livenessWatchdog{
		cfg:              norm,
		sendChallenge:    sendChallenge,
		sendDataRXAck:    sendDataRXAck,
		onLost:           onLost,
		isActive:         isActive,
		lastCtlAuthRX:    now,
		lastAnyAuthRX:    now,
		lastDataRXReport: now - norm.DataRXReportInterval, // first RX reports immediately
		stopCh:           make(chan struct{}),
		doneCh:           make(chan struct{}),
	}
	if norm.Disabled {
		close(w.doneCh)
		return w
	}
	go w.loop()
	return w
}

// Stop cancels the watchdog immediately (even if a ctl write is blocked) and
// waits for the watchdog goroutine to exit.
func (w *livenessWatchdog) Stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.stopped = true
		w.mu.Unlock()
		close(w.stopCh)
	})
	<-w.doneCh
}

// OnCtlAuthRX records an authenticated inbound ctl record.
func (w *livenessWatchdog) OnCtlAuthRX() {
	if w == nil {
		return
	}
	now := w.cfg.NowMono()
	w.mu.Lock()
	w.lastCtlAuthRX = now
	if now > w.lastAnyAuthRX {
		w.lastAnyAuthRX = now
	}
	w.mu.Unlock()
}

// OnCtlAck handles an inbound ctl ack message, clearing any matching in-flight
// or recently expired challenge and advancing peerDataRXSeq if piggybacked.
func (w *livenessWatchdog) OnCtlAck(nonce string, attempt uint32, peerDataSeq uint64) {
	if w == nil {
		return
	}
	now := w.cfg.NowMono()
	w.mu.Lock()
	w.lastCtlAuthRX = now
	if now > w.lastAnyAuthRX {
		w.lastAnyAuthRX = now
	}
	if w.challengePending && w.challengeNonce == nonce && w.challengeAttempt == attempt {
		w.challengePending = false
		w.challengeNonce = ""
		w.misses = 0
		w.sampleRTTLocked(now - w.challengeRTTFrom)
	}
	matched := false
	for i, c := range w.outstanding {
		if c.nonce != nonce || c.attempt != attempt {
			continue
		}
		matched = true
		w.outstanding = append(w.outstanding[:i], w.outstanding[i+1:]...)
		if now-c.sched < max(w.cfg.ActiveReplyDeadline, w.busyLimitLocked()) {
			w.sampleRTTLocked(now - c.sentAt)
			w.misses = 0
		} else {
			w.misses++
		}
		break
	}
	if !matched {
		for i, c := range w.expired {
			if c.nonce != nonce || c.attempt != attempt {
				continue
			}
			w.expired = append(w.expired[:i], w.expired[i+1:]...)
			if now-c.sched < w.busyLimitLocked() {
				w.sampleRTTLocked(now - c.sentAt)
				w.misses = 0
			}
			break
		}
	}
	if peerDataSeq > 0 {
		w.advancePeerDataRXLocked(peerDataSeq)
	}
	w.mu.Unlock()
}

func (w *livenessWatchdog) pushExpiredLocked(c activeChallenge) {
	if len(w.expired) >= maxExpiredActiveChallenges {
		copy(w.expired, w.expired[1:])
		w.expired[len(w.expired)-1] = c
		return
	}
	w.expired = append(w.expired, c)
}

func (w *livenessWatchdog) sampleRTTLocked(d time.Duration) {
	if d <= 0 {
		return
	}
	w.path.Add(d)
	if w.rtt == 0 {
		w.rtt = d
		return
	}
	w.rtt += (d - w.rtt) / 8
}

// busyLimitLocked bounds how late a reply still proves the path alive.
func (w *livenessWatchdog) busyLimitLocked() time.Duration {
	return w.cfg.BusyAckTimeout + w.path.Grace()
}

// RTT is the smoothed liveness-challenge round trip (zero: none answered).
func (w *livenessWatchdog) RTT() time.Duration {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rtt
}

// OnDataTX records that data-lane EncryptedConn record seq has been sealed and
// handed to the carrier for transmission. Unsent bytes queued behind smux flow
// control never call OnDataTX (spec §5.4).
func (w *livenessWatchdog) OnDataTX(seq uint64) {
	if w == nil || seq == 0 {
		return
	}
	now := w.cfg.NowMono()
	gran := min(dataTXBucketGranularity, w.cfg.DataAckTimeout/4)
	if gran <= 0 {
		gran = time.Millisecond
	}
	w.mu.Lock()
	if seq <= w.peerDataRXSeq {
		w.mu.Unlock()
		return
	}
	if n := len(w.pendingDataTX); n > 0 {
		last := &w.pendingDataTX[n-1]
		if seq <= last.seq {
			w.mu.Unlock()
			return
		}
		if now-last.sentAt < gran {
			last.seq = seq
			w.mu.Unlock()
			return
		}
	}
	w.pendingDataTX = append(w.pendingDataTX, dataTXBucket{seq: seq, sentAt: now})
	w.mu.Unlock()
}

// OnDataAuthRX records that the local data-lane EncryptedConn authenticated
// inbound record seq (independent of whether the application has read from
// smux). Immediately queues a coalesced data_rx_ack if the report interval has
// elapsed; otherwise the watchdog loop flushes it within DataRXReportInterval.
func (w *livenessWatchdog) OnDataAuthRX(seq uint64) {
	if w == nil || seq == 0 {
		return
	}
	now := w.cfg.NowMono()
	var toSend uint64
	w.mu.Lock()
	if now > w.lastAnyAuthRX {
		w.lastAnyAuthRX = now
	}
	if seq > w.localDataRXSeq {
		w.localDataRXSeq = seq
	}
	if !w.stopped && !w.cfg.Disabled && w.localDataRXSeq > w.lastSentDataRXSeq && now-w.lastDataRXReport >= w.cfg.DataRXReportInterval {
		toSend = w.localDataRXSeq
		w.lastSentDataRXSeq = toSend
		w.lastDataRXReport = now
	}
	w.mu.Unlock()
	if toSend > 0 && w.sendDataRXAck != nil {
		w.sendDataRXAck(toSend)
	}
}

// OnPeerDataRXAck records the peer's cumulative authenticated data-lane RX seq.
func (w *livenessWatchdog) OnPeerDataRXAck(seq uint64) {
	if w == nil || seq == 0 {
		return
	}
	w.mu.Lock()
	w.advancePeerDataRXLocked(seq)
	w.mu.Unlock()
}

// LocalDataRXSeq returns the highest locally authenticated data-lane RX seq.
func (w *livenessWatchdog) LocalDataRXSeq() uint64 {
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.localDataRXSeq
}

// LastAuthRXAge returns elapsed monotonic time since the most recent
// authenticated record received on either ctl or data lane.
func (w *livenessWatchdog) LastAuthRXAge() time.Duration {
	if w == nil {
		return 0
	}
	now := w.cfg.NowMono()
	w.mu.Lock()
	age := now - w.lastAnyAuthRX
	w.mu.Unlock()
	if age < 0 {
		return 0
	}
	return age
}

// silenceBase is how long a carrier may be quiet before the peer is worth
// listening for on the wake lane: past one 1 s challenge interval, well
// before the 3 s loss bound.
const silenceBase = 1500 * time.Millisecond

// Silent reports a carrier too quiet to be sure of, long before the loss
// bounds: nothing authenticated arrived for silenceBase plus two round trips
// while busy, or the idle challenge is that old. It never proves a loss.
func (w *livenessWatchdog) Silent() bool {
	if w == nil {
		return false
	}
	now := w.cfg.NowMono()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return false
	}
	bound := silenceBase + 2*w.path.RTT()
	if w.wasActive {
		return w.misses >= 2 || now-max(w.lastAnyAuthRX, w.activeSince) >= bound
	}
	return w.challengePending && now-w.challengeSentAt >= bound
}

func (w *livenessWatchdog) advancePeerDataRXLocked(seq uint64) {
	if seq <= w.peerDataRXSeq {
		return
	}
	w.peerDataRXSeq = seq
	w.lastReceipt = w.cfg.NowMono()
	// New records arrived there and their receipt arrived here: a round
	// trip as good as an answered challenge.
	w.misses = 0
	drop := 0
	for drop < len(w.pendingDataTX) && w.pendingDataTX[drop].seq <= seq {
		drop++
	}
	if drop > 0 {
		rem := copy(w.pendingDataTX, w.pendingDataTX[drop:])
		w.pendingDataTX = w.pendingDataTX[:rem]
	}
}

func (w *livenessWatchdog) loop() {
	defer close(w.doneCh)
	ticker := time.NewTicker(w.cfg.TickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			if w.step() {
				return
			}
		}
	}
}

// step runs one watchdog evaluation pass. Returns true when liveness is lost
// and teardown has been triggered.
func (w *livenessWatchdog) step() bool {
	now := w.cfg.NowMono()
	var (
		sendChal     bool
		chalNonce    string
		chalAttempt  uint32
		sendDataSeq  uint64
		livenessLost bool
	)

	// Evaluated outside w.mu: the predicate takes Session locks.
	active := w.isActive != nil && w.isActive()
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return true
	}

	if active != w.wasActive {
		// A mode change carries what is outstanding into the new mode, so
		// streams that open and close during a blackhole never postpone
		// detection: an idle challenge becomes an active one scheduled at
		// its send, and active challenges become the idle challenge sent at
		// the oldest of them. Misses are kept.
		w.wasActive = active
		if active {
			w.activeSince = now
			if w.challengePending {
				w.outstanding = append(w.outstanding, activeChallenge{nonce: w.challengeNonce, attempt: w.challengeAttempt, sched: w.challengeSentAt, sentAt: w.challengeRTTFrom})
				w.challengePending = false
				w.challengeNonce = ""
			}
			w.nextSched = now
		} else if len(w.outstanding) > 0 {
			oldest := w.outstanding[0]
			w.challengePending = true
			w.challengeNonce = oldest.nonce
			w.challengeAttempt = max(w.challengeAttempt, oldest.attempt)
			w.challengeSentAt = oldest.sched
			w.challengeRTTFrom = oldest.sentAt
			w.outstanding = w.outstanding[:0]
		}
	}

	// 1. Ctl challenges: scheduled every second while active, after the
	// idle timeout otherwise.
	if active {
		for len(w.expired) > 0 && now-w.expired[0].sched >= w.busyLimitLocked() {
			w.expired = w.expired[1:]
		}
		for len(w.outstanding) > 0 && now >= w.outstanding[0].sched+w.cfg.ActiveReplyDeadline {
			c := w.outstanding[0]
			w.outstanding = w.outstanding[1:]
			w.pushExpiredLocked(c)
			w.misses++
		}
		if w.misses >= w.cfg.ActiveMisses+int(w.path.Grace()/w.cfg.ActiveInterval) {
			livenessLost = true
		} else if now >= w.nextSched {
			w.challengeAttempt++
			c := activeChallenge{nonce: randomCtlNonce(), attempt: w.challengeAttempt, sched: w.nextSched, sentAt: now}
			w.outstanding = append(w.outstanding, c)
			w.nextSched += w.cfg.ActiveInterval
			if w.nextSched <= now {
				w.nextSched = now + w.cfg.ActiveInterval
			}
			sendChal = true
			chalNonce = c.nonce
			chalAttempt = c.attempt
		}
	} else if w.challengePending {
		if now-w.challengeSentAt >= w.cfg.CtlAckTimeout {
			livenessLost = true
		}
	} else if now-w.lastCtlAuthRX >= w.cfg.CtlIdleTimeout {
		w.challengeAttempt++
		w.challengeNonce = randomCtlNonce()
		w.challengeSentAt, w.challengeRTTFrom = now, now
		w.challengePending = true
		sendChal = true
		chalNonce = w.challengeNonce
		chalAttempt = w.challengeAttempt
	}

	// 2. Check oldest unacknowledged transmitted data-lane record: 4 s on
	// a busy carrier, DataAckTimeout on an idle one.
	if !livenessLost && len(w.pendingDataTX) > 0 {
		if active {
			// Busy direction: records outstanding and no new authenticated
			// peer receipt for the lane bound (4 s on a short path). A deep but moving queue
			// (smux windows on a slow relay) keeps receipts coming.
			lim := w.path.LaneStall(w.cfg.BusyAckTimeout)
			if now-w.pendingDataTX[0].sentAt >= lim && now-max(w.lastReceipt, w.pendingDataTX[0].sentAt) >= lim {
				livenessLost = true
			}
		} else if now-w.pendingDataTX[0].sentAt >= w.cfg.DataAckTimeout {
			livenessLost = true
		}
	}

	// 3. Flush trailing coalesced local data_rx_ack if due.
	if !livenessLost && w.localDataRXSeq > w.lastSentDataRXSeq && now-w.lastDataRXReport >= w.cfg.DataRXReportInterval {
		sendDataSeq = w.localDataRXSeq
		w.lastSentDataRXSeq = sendDataSeq
		w.lastDataRXReport = now
	}
	w.mu.Unlock()

	if livenessLost {
		if w.onLost != nil {
			w.onLost()
		}
		return true
	}
	if sendChal && w.sendChallenge != nil {
		w.sendChallenge(chalNonce, chalAttempt)
	}
	if sendDataSeq > 0 && w.sendDataRXAck != nil {
		w.sendDataRXAck(sendDataSeq)
	}
	return false
}
