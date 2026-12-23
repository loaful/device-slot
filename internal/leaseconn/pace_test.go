package leaseconn

import (
	"testing"
	"time"
)

// A writer that always has more, on links of many rates and lengths: the queue
// it keeps in front of the link is short, and the link stays full.
func TestBulkKeepsAShortQueue(t *testing.T) {
	t.Parallel()
	const maxWindow = 8 << 20
	for _, rate := range []int{300_000, 2_500_000, 6_250_000, 60_000_000} {
		for _, least := range []time.Duration{2 * time.Millisecond, 40 * time.Millisecond, 200 * time.Millisecond} {
			var p pace
			start := time.Unix(1000, 0)
			now, free, srtt := start, start, least
			type ack struct {
				at  time.Time
				rtt time.Duration
			}
			var acks []ack           // of what is in flight
			cwnd := bulkChunk        // QUIC's: here it only ever grows
			var queued time.Duration // the longest an input waits once settled
			sent := 0
			const run, settled = 20 * time.Second, 5 * time.Second
			for now.Sub(start) < run {
				for len(acks) > 0 && !acks[0].at.After(now) {
					srtt = acks[0].rtt                // the mean of a chunk's many packets
					if len(acks)*bulkChunk > cwnd/2 { // as in QUIC, only a window in use grows
						cwnd = min(cwnd+bulkChunk, maxWindow)
					}
					acks = acks[1:]
				}
				if (len(acks)+1)*bulkChunk > cwnd {
					now = acks[0].at
					continue
				}
				wait, _ := p.admit(now, bulkChunk, srtt, least)
				now = now.Add(wait)
				if free.Before(now) {
					free = now
				}
				free = free.Add(bulkChunk * time.Second / time.Duration(rate))
				rtt := free.Sub(now) + least
				acks = append(acks, ack{now.Add(rtt), rtt})
				if now.Sub(start) > settled {
					sent += bulkChunk
					queued = max(queued, free.Sub(now))
				}
				now = now.Add(100 * time.Microsecond) // the writer's own speed
			}
			most := min(float64(rate), maxWindow/least.Seconds()) // what fits
			share := float64(sent) / (most * (run - settled).Seconds())
			limit := 2*bulkQueue*time.Second/time.Duration(rate) + 60*time.Millisecond // and what it overshoots by
			if queued > limit || share < 0.9 {
				t.Errorf("%d bytes/s, %v long: queue up to %v (limit %v), %.2f of what fits", rate, least, queued, limit, share)
			}
		}
	}
}

// Several bulk streams wait their turn beside a watched screen. When a writer
// finds that nobody watches any more, none of them waits on, also when somebody
// watches again at once; those that come then wait as before.
func TestNoWriterWaitsForAScreenNobodyWatches(t *testing.T) {
	t.Parallel()
	var p pace
	now, far := time.Unix(1000, 0), 200*time.Millisecond
	closed := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	var before []<-chan struct{}
	for range 32 {
		_, freed := p.admit(now, bulkChunk, far, far)
		before = append(before, freed)
	}
	p.forgive()
	first, _ := p.admit(now, bulkChunk, far, far)
	second, after := p.admit(now, bulkChunk, far, far)
	for _, freed := range before {
		if !closed(freed) {
			t.Fatal("a writer admitted before still waits")
		}
	}
	if first != 0 || second <= 0 || closed(after) {
		t.Errorf("afterwards the first waits %v, the second %v, freed %v", first, second, closed(after))
	}
}
