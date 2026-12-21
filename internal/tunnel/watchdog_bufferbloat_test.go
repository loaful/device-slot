package tunnel

import (
	"sync/atomic"
	"testing"
	"time"
)

type sentChallenge struct {
	nonce   string
	attempt uint32
	sentAt  time.Duration
}

func TestWatchdogBufferbloatResilienceAndBlackholeSLO(t *testing.T) {
	t.Run("true_blackhole_fires_at_3s_and_2s_outage_survives", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		var lostAt time.Duration
		var lostCount int
		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        3,
			BusyAckTimeout:      4 * time.Second,
		}, func(string, uint32) {}, nil, func() {
			lostCount++
			lostAt = clock()
		}, func() bool { return true })

		// Step every 100ms with zero replies: must NOT fire before 3.0s, and MUST fire at 3.0s.
		for ms := int64(0); ms <= 4000; ms += 100 {
			now.Store(ms * int64(time.Millisecond))
			if w.step() {
				break
			}
		}
		if lostCount != 1 || lostAt != 3*time.Second {
			t.Fatalf("true blackhole lost=(count=%d, at=%v), want (1, 3s)", lostCount, lostAt)
		}
	})

	t.Run("temporary_2s_outage_recovers_on_delayed_ack", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		var sent []sentChallenge
		var lost bool
		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        3,
			BusyAckTimeout:      4 * time.Second,
		}, func(n string, a uint32) {
			sent = append(sent, sentChallenge{nonce: n, attempt: a, sentAt: clock()})
		}, nil, func() {
			lost = true
		}, func() bool { return true })

		// 0.0s .. 2.0s: complete silence (2 expired challenges at 1.0s and 2.0s => misses=2).
		for ms := int64(0); ms <= 2000; ms += 100 {
			now.Store(ms * int64(time.Millisecond))
			if w.step() || lost {
				t.Fatalf("watchdog falsely declared loss during 2s blip at %dms", ms)
			}
		}
		// 2.1s: TCP flushes the buffered acks from the 2s outage.
		now.Store(int64(2100 * time.Millisecond))
		w.OnCtlAck(sent[0].nonce, sent[0].attempt, 0)
		if w.misses != 0 {
			t.Fatalf("misses after 2.1s delayed ack = %d, want 0", w.misses)
		}
		for _, c := range sent[1:] {
			w.OnCtlAck(c.nonce, c.attempt, 0)
		}
		// Another 2.0s silence after recovery must still not fire (misses reset cleanly).
		for ms := int64(2200); ms <= 4000; ms += 100 {
			now.Store(ms * int64(time.Millisecond))
			if w.step() || lost {
				t.Fatalf("watchdog declared loss at %dms after 2s recovery", ms)
			}
		}
	})

	t.Run("sustained_1500ms_delayed_replies_survive_over_10s_then_blackhole_fires_in_3_to_4s", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		type pendingAck struct {
			deliverAt time.Duration
			nonce     string
			attempt   uint32
		}
		var inFlight []pendingAck
		var lostAt time.Duration
		curRTT := 1500 * time.Millisecond

		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        3,
			BusyAckTimeout:      4 * time.Second,
		}, func(n string, a uint32) {
			inFlight = append(inFlight, pendingAck{
				deliverAt: clock() + curRTT,
				nonce:     n,
				attempt:   a,
			})
		}, nil, func() {
			lostAt = clock()
		}, func() bool { return true })

		// Run for 10.0s (>6s) with every reply delayed by 1.5s (>1.0s ActiveReplyDeadline).
		for ms := int64(0); ms <= 10000; ms += 50 {
			cur := time.Duration(ms) * time.Millisecond
			now.Store(int64(cur))
			var remaining []pendingAck
			for _, ack := range inFlight {
				if cur >= ack.deliverAt {
					w.OnCtlAck(ack.nonce, ack.attempt, 0)
				} else {
					remaining = append(remaining, ack)
				}
			}
			inFlight = remaining
			if w.step() {
				t.Fatalf("watchdog falsely killed alive 1.5s-RTT session at %v", cur)
			}
			if len(w.expired) > maxExpiredActiveChallenges {
				t.Fatalf("expired ring grew to %d, want <= %d", len(w.expired), maxExpiredActiveChallenges)
			}
		}
		if got := w.RTT(); got != 1500*time.Millisecond {
			t.Fatalf("measured RTT under 1.5s bufferbloat = %v, want 1.5s", got)
		}

		// Congestion drains at 10.5s..11.5s (normal 40ms RTT resumes), then a true
		// blackhole cuts all traffic at 11.6s: must declare loss in [3.0s, 4.0s].
		curRTT = 40 * time.Millisecond
		blackholeStart := 11600 * time.Millisecond
		for ms := int64(10050); ms <= 16500; ms += 50 {
			cur := time.Duration(ms) * time.Millisecond
			now.Store(int64(cur))
			if cur >= blackholeStart {
				inFlight = nil
			} else {
				var remaining []pendingAck
				for _, ack := range inFlight {
					if cur >= ack.deliverAt {
						w.OnCtlAck(ack.nonce, ack.attempt, 0)
					} else {
						remaining = append(remaining, ack)
					}
				}
				inFlight = remaining
			}
			if cur < blackholeStart {
				if w.step() {
					t.Fatalf("watchdog falsely killed session before blackhole at %v", cur)
				}
			} else if w.step() {
				break
			}
		}
		detect := lostAt - blackholeStart
		if lostAt == 0 || detect < 3*time.Second || detect > 4*time.Second {
			t.Fatalf("post-bufferbloat blackhole detection = %v (lostAt=%v), want [3s, 4s]", detect, lostAt)
		}
	})

	t.Run("sustained_3200ms_bufferbloat_spike_survives", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		type pendingAck struct {
			deliverAt time.Duration
			nonce     string
			attempt   uint32
		}
		var inFlight []pendingAck

		currentRTT := 40 * time.Millisecond
		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        3,
			BusyAckTimeout:      4 * time.Second,
		}, func(n string, a uint32) {
			inFlight = append(inFlight, pendingAck{
				deliverAt: clock() + currentRTT,
				nonce:     n,
				attempt:   a,
			})
		}, nil, func() {
			t.Fatalf("watchdog falsely declared loss during 3.2s bufferbloat spike at %v", clock())
		}, func() bool { return true })

		for ms := int64(0); ms <= 14000; ms += 50 {
			cur := time.Duration(ms) * time.Millisecond
			now.Store(int64(cur))
			if cur == 1*time.Second {
				// Spike from 40ms to 2.5s then 3.2s (< 4s BusyAckTimeout), mimicking TCP send-buffer bloat.
				currentRTT = 2500 * time.Millisecond
			} else if cur == 2*time.Second {
				currentRTT = 3200 * time.Millisecond
			}
			var remaining []pendingAck
			for _, ack := range inFlight {
				if cur >= ack.deliverAt {
					w.OnCtlAck(ack.nonce, ack.attempt, 0)
				} else {
					remaining = append(remaining, ack)
				}
			}
			inFlight = remaining
			w.step()
			if len(w.expired) > maxExpiredActiveChallenges {
				t.Fatalf("expired ring len = %d, want <= %d", len(w.expired), maxExpiredActiveChallenges)
			}
		}
		if got := w.RTT(); got < 1500*time.Millisecond || got > 3200*time.Millisecond {
			t.Fatalf("smoothed RTT after 3.2s spike = %v, want converged high RTT", got)
		}
	})

	t.Run("stale_past_busy_timeout_or_mismatched_or_duplicate_acks_never_reset_misses", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		var sent []sentChallenge
		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        5, // allow stepping past 4s BusyAckTimeout to test stale boundary
			BusyAckTimeout:      4 * time.Second,
		}, func(n string, a uint32) {
			sent = append(sent, sentChallenge{nonce: n, attempt: a, sentAt: clock()})
		}, nil, nil, func() bool { return true })

		// t=0s (#1), t=1s (#1 expires -> misses=1, #2 sent), t=2s (#2 expires -> misses=2, #3 sent),
		// t=3s (#3 expires -> misses=3, #4 sent), t=4s (#1 age == 4s >= BusyAckTimeout!).
		for _, sec := range []int64{0, 1, 2, 3} {
			now.Store(sec * int64(time.Second))
			w.step()
		}
		if w.misses != 3 {
			t.Fatalf("misses at 3s = %d, want 3", w.misses)
		}

		// Wrong nonce or wrong attempt never resets misses.
		now.Store(int64(3500 * time.Millisecond))
		w.OnCtlAck("wrong-nonce", sent[0].attempt, 0)
		w.OnCtlAck(sent[0].nonce, sent[0].attempt+99, 0)
		if w.misses != 3 {
			t.Fatalf("mismatched ack reset misses to %d, want 3", w.misses)
		}

		// At t = 4.0s, sent[0] has now - sched == 4.0s == BusyAckTimeout (not < BusyAckTimeout):
		// must NOT reset misses!
		now.Store(int64(4 * time.Second))
		w.OnCtlAck(sent[0].nonce, sent[0].attempt, 0)
		if w.misses != 3 {
			t.Fatalf("ack at >= BusyAckTimeout (4s) reset misses to %d, want 3", w.misses)
		}

		// Valid ack for sent[1] (sched=1s, age=3.0s < 4.0s) DOES reset misses to 0,
		// and replaying sent[1] again later after another miss MUST NOT reset misses twice.
		w.OnCtlAck(sent[1].nonce, sent[1].attempt, 0)
		if w.misses != 0 {
			t.Fatalf("valid 3.0s ack did not reset misses: got %d", w.misses)
		}
		w.step() // t=4s pops sent[3] (sched=3s) -> misses=1
		if w.misses != 1 {
			t.Fatalf("misses after 4s step = %d, want 1", w.misses)
		}
		w.OnCtlAck(sent[1].nonce, sent[1].attempt, 0) // duplicate replay of already-consumed sent[1]
		if w.misses != 1 {
			t.Fatalf("replayed duplicate ack reset misses to %d, want 1", w.misses)
		}
	})

	t.Run("late_ack_arriving_before_step_pops_outstanding_resets_misses", func(t *testing.T) {
		var now atomic.Int64
		clock := func() time.Duration { return time.Duration(now.Load()) }
		var nonce string
		var attempt uint32
		w := newLivenessWatchdog(WatchdogConfig{
			Disabled:            true,
			NowMono:             clock,
			ActiveInterval:      time.Second,
			ActiveReplyDeadline: time.Second,
			ActiveMisses:        3,
			BusyAckTimeout:      4 * time.Second,
		}, func(n string, a uint32) { nonce, attempt = n, a }, nil, nil, func() bool { return true })

		w.step() // t=0: challenge #1 in w.outstanding
		w.misses = 2
		// Ack arrives at 1.2s BEFORE step() runs to pop #1 from w.outstanding:
		// must reset misses to 0 (not increment misses to 3!) and record 1.2s RTT.
		now.Store(int64(1200 * time.Millisecond))
		w.OnCtlAck(nonce, attempt, 0)
		if w.misses != 0 {
			t.Fatalf("unpopped 1.2s ack set misses=%d, want 0", w.misses)
		}
		if got := w.RTT(); got != 1200*time.Millisecond {
			t.Fatalf("RTT = %v, want 1.2s", got)
		}
	})
}
