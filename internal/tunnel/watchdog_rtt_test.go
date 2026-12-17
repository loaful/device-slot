package tunnel

import (
	"sync/atomic"
	"testing"
	"time"
)

// The ctl RTT counts from when a challenge is handed to the ctl lane, not
// from its schedule: a watchdog step that runs late (a busy goroutine, a
// coarse tick) never adds its lateness to the network measurement
// (codex-02 S2-4). Liveness keeps the scheduled deadline.
func TestCtlRTTCountsFromTheSendNotTheSchedule(t *testing.T) {
	var now atomic.Int64
	clock := func() time.Duration { return time.Duration(now.Load()) }
	var nonce string
	var attempt uint32
	w := newLivenessWatchdog(WatchdogConfig{
		Disabled:            true, // stepped by hand
		NowMono:             clock,
		ActiveInterval:      time.Second,
		ActiveReplyDeadline: 2 * time.Second,
	}, func(n string, a uint32) { nonce, attempt = n, a }, nil, nil, func() bool { return true })
	w.step() // enters active mode: the first challenge is due now (0)
	if nonce == "" {
		t.Fatal("no challenge at the active start")
	}
	now.Store(int64(20 * time.Millisecond))
	w.OnCtlAck(nonce, attempt, 0)
	nonce = ""
	// The next challenge is due at 1000 ms; the step runs at 1050 ms and
	// the answer arrives at 1070 ms.
	now.Store(int64(1050 * time.Millisecond))
	w.step()
	if nonce == "" {
		t.Fatal("no challenge at 1050 ms")
	}
	now.Store(int64(1070 * time.Millisecond))
	w.OnCtlAck(nonce, attempt, 0)
	// EWMA of 20 ms and 20 ms: 20 ms. Counting from the 1000 ms schedule
	// would give 20 + (70-20)/8 = 26.25 ms.
	if got := w.RTT(); got != 20*time.Millisecond {
		t.Fatalf("ctl RTT %v, want 20 ms (send to answer)", got)
	}
}
