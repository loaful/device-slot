package tunnel

import (
	"sync"
	"time"
)

const (
	// DefaultCtlIdleTimeout sends a ctl challenge after 10 s with no
	// authenticated inbound ctl traffic (spec §5.4).
	DefaultCtlIdleTimeout = 10 * time.Second
	// DefaultCtlAckTimeout tears down the session if no matching ctl ack
	// arrives within 20 s of sending a challenge (spec §5.4). Set to 19.5 s
	// (500 ms scheduling headroom) so 10 s + ack timeout stays strictly <= 30 s
	// under -race and OS timer jitter while remaining > 2x a 9 s stall.
	DefaultCtlAckTimeout = 19500 * time.Millisecond
	// DefaultDataAckTimeout tears down the session if any transmitted data-lane
	// record goes without an authenticated peer RX seq report over ctl for 30 s
	// (spec §5.4). Set to 29.5 s (500 ms scheduling headroom) so one-way data
	// loss always tears down strictly <= 30 s while remaining > 3x a 9 s stall.
	// Unsent bytes queued behind smux flow control are never tracked.
	DefaultDataAckTimeout = 29500 * time.Millisecond
	// DefaultDataRXReportInterval bounds coalescing of data_rx_ack reports so
	// steady bulk uploads emit ~2 tiny ctl frames/sec while idle/single frames
	// report immediately.
	DefaultDataRXReportInterval = 500 * time.Millisecond

	dataTXBucketGranularity = 100 * time.Millisecond
)

// WatchdogConfig tunes the independent monotonic liveness watchdog (spec §5.4).
// Zero durations default to the spec §5.4 values (10 s / 20 s / 30 s).
type WatchdogConfig struct {
	CtlIdleTimeout       time.Duration
	CtlAckTimeout        time.Duration
	DataAckTimeout       time.Duration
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
	if out.TickInterval <= 0 {
		minWindow := min(out.CtlIdleTimeout, out.CtlAckTimeout, out.DataAckTimeout, out.DataRXReportInterval)
		tick := minWindow / 4
		if tick <= 0 {
			tick = 5 * time.Millisecond
		}
		if tick > 100*time.Millisecond {
			tick = 100 * time.Millisecond
		}
		out.TickInterval = tick
	}
	if out.NowMono == nil {
		start := time.Now()
		out.NowMono = func() time.Duration { return time.Since(start) }
	}
	return out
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

	mu               sync.Mutex
	stopped          bool
	lastCtlAuthRX    time.Duration
	lastAnyAuthRX    time.Duration
	challengePending bool
	challengeNonce   string
	challengeAttempt uint32
	challengeSentAt  time.Duration

	// Data-lane TX tracking: only transmitted records awaiting peer auth RX.
	peerDataRXSeq uint64
	pendingDataTX []dataTXBucket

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
) *livenessWatchdog {
	norm := cfg.normalized()
	now := norm.NowMono()
	w := &livenessWatchdog{
		cfg:              norm,
		sendChallenge:    sendChallenge,
		sendDataRXAck:    sendDataRXAck,
		onLost:           onLost,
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
// challenge and advancing peerDataRXSeq if piggybacked.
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
	}
	if peerDataSeq > 0 {
		w.advancePeerDataRXLocked(peerDataSeq)
	}
	w.mu.Unlock()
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

func (w *livenessWatchdog) advancePeerDataRXLocked(seq uint64) {
	if seq <= w.peerDataRXSeq {
		return
	}
	w.peerDataRXSeq = seq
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

	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return true
	}

	// 1. Check in-flight ctl challenge timeout (<= CtlAckTimeout).
	if w.challengePending {
		if now-w.challengeSentAt >= w.cfg.CtlAckTimeout {
			livenessLost = true
		}
	} else if now-w.lastCtlAuthRX >= w.cfg.CtlIdleTimeout {
		w.challengeAttempt++
		w.challengeNonce = randomCtlNonce()
		w.challengeSentAt = now
		w.challengePending = true
		sendChal = true
		chalNonce = w.challengeNonce
		chalAttempt = w.challengeAttempt
	}

	// 2. Check oldest unacknowledged transmitted data-lane record (<= DataAckTimeout).
	if !livenessLost && len(w.pendingDataTX) > 0 {
		if now-w.pendingDataTX[0].sentAt >= w.cfg.DataAckTimeout {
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
