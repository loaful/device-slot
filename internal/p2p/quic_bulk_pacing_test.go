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
	m.bulkFrom, m.bulkSent = time.Now(), bulkBudget
	close(m.done)
	if err := m.paceBulk(bulkChunk); err == nil {
		t.Fatal("paceBulk on a closed mux succeeded")
	}
}
