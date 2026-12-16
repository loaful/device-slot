package p2p

import (
	"testing"
	"time"
)

// Spec §12: while screen input is active, ADB bulk writes are chunked and
// held to <= 512 KiB per smoothed RTT; without input they are not paced.
func TestQUICBulkPacingOnlyWhileInputIsActive(t *testing.T) {
	const rtt = 40 * time.Millisecond
	m := &quicDataMux{done: make(chan struct{}), srtt: func() time.Duration { return rtt }, nowFn: time.Now}

	pace := func(total int) time.Duration {
		start := time.Now()
		for sent := 0; sent < total; sent += bulkChunk {
			if err := m.paceBulk(bulkChunk); err != nil {
				t.Fatal(err)
			}
		}
		return time.Since(start)
	}

	if d := pace(4 << 20); d > 20*time.Millisecond {
		t.Fatalf("4 MiB with no input took %v, want unpaced", d)
	}

	m.noteInput()
	// 2 MiB = 4 budgets: at least 3 RTT waits.
	if d := pace(2 << 20); d < 3*rtt-5*time.Millisecond {
		t.Fatalf("2 MiB while input is active took %v, want >= %v (paced to %d KiB per RTT)", d, 3*rtt, bulkBudget>>10)
	}

	// Input goes quiet: pacing stops once bulkInputActive has passed.
	m.inputAt.Store(time.Now().Add(-bulkInputActive).UnixNano())
	if d := pace(4 << 20); d > 20*time.Millisecond {
		t.Fatalf("4 MiB after input went quiet took %v, want unpaced", d)
	}

	// A closing mux never leaves a writer waiting.
	m.noteInput()
	m.bulkLog = []bulkWrite{{at: time.Now(), n: bulkBudget}}
	close(m.done)
	if err := m.paceBulk(bulkChunk); err == nil {
		t.Fatal("paceBulk on a closed mux succeeded")
	}
}

// The budget slides with time: no trailing smoothed RTT ever holds more
// than bulkBudget of bulk writes. A fixed bucket started by one write and
// filled just before it expired, then refilled just after, admitted ~1 MiB
// within microseconds (codex-02 S9).
func TestQUICBulkPacingBudgetSlides(t *testing.T) {
	const rtt = 100 * time.Millisecond
	m := &quicDataMux{done: make(chan struct{})}
	start := time.Unix(1000, 0)
	var times []time.Time
	times = append(times, start)
	for i := 0; i < 40; i++ {
		times = append(times, start.Add(rtt-time.Microsecond))
	}
	for i := 0; i < 40; i++ {
		times = append(times, start.Add(rtt+time.Microsecond))
	}
	for at := start.Add(rtt + time.Millisecond); at.Before(start.Add(5 * rtt)); at = at.Add(time.Millisecond) {
		times = append(times, at)
	}
	var admitted []time.Time
	for _, now := range times {
		if m.admitBulkLocked(now, rtt, bulkChunk) <= 0 {
			admitted = append(admitted, now)
		}
	}
	for i, from := range admitted {
		n := 0
		for _, at := range admitted[i:] {
			if at.Sub(from) < rtt {
				n++
			}
		}
		if n*bulkChunk > bulkBudget {
			t.Fatalf("%d KiB of bulk writes within one RTT from %v, budget %d KiB", n*bulkChunk>>10, from.Sub(start), bulkBudget>>10)
		}
	}
	if len(admitted) < 3*bulkBudget/bulkChunk {
		t.Fatalf("only %d writes admitted over 5 RTTs: the budget never slid", len(admitted))
	}
}
