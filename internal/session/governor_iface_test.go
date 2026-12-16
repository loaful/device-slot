package session_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A local interface change resets the upgrade trial backoff through the
// runner (spec §9, codex S3-5): after two failed trials the next one is
// 30 s away, and a changed interface digest starts it at the next poll.
// The runner clock runs 8x real time.
func TestRunGovernorInterfaceChangeResetsTheTrialBackoff(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	f.callerCandidateErr = envelope.New(envelope.CodeSlotOffline, "no direct path").WithRetryable(true)
	caller, _ := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	start := time.Now()
	now := func() time.Time { return start.Add(8 * time.Since(start)) }
	var digest atomic.Value
	digest.Store("a")
	var (
		mu     sync.Mutex
		starts []time.Duration
	)
	flipped := make(chan time.Duration, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		session.RunGovernor(ctx, caller, session.GovernorRun{
			Paths:          []tunnel.PathKind{tunnel.PathDirectLAN, tunnel.PathRelay},
			SiblingCapture: true,
			UpgradeOnStart: true,
			Now:            now,
			Interfaces:     func() string { return digest.Load().(string) },
			OnAction: func(a session.Action) {
				if a.Kind != session.ActStartCandidate {
					return
				}
				mu.Lock()
				starts = append(starts, a.At.Sub(start))
				n := len(starts)
				mu.Unlock()
				if n == 2 {
					digest.Store("b") // the interface changes after the second trial
					flipped <- a.At.Sub(start)
				}
				if n == 3 {
					cancel()
				}
			},
		})
	}()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if len(starts) < 3 {
		t.Fatalf("trial starts = %v, want 3", starts)
	}
	second := <-flipped
	// Without the reset the third trial waits the 30 s backoff after the
	// second failure; the poll (every 2 s real = 16 s here) must beat it.
	if gap := starts[2] - second; gap >= 29*time.Second {
		t.Fatalf("third trial %v after the second (starts %v): the interface change did not reset the backoff", gap, starts)
	}
	if gap := starts[1] - starts[0]; gap < 14*time.Second {
		t.Fatalf("second trial %v after the first, want the 15 s schedule (starts %v)", gap, starts)
	}
}
