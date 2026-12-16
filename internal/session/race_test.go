package session_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A completed pin or binding failure of the direct attempt is not a
// reachability failure: the Caller's recovery race never starts relay for
// it (spec §7, codex S2-11), and the Host stops waiting on relay.
func TestRaceRecoverFatalDirectFailureNeverFallsBackToRelay(t *testing.T) {
	for _, caller := range []bool{true, false} {
		var relayDials atomic.Int32
		relayCtxDone := make(chan struct{})
		direct := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
			time.Sleep(50 * time.Millisecond)
			return nil, session.Fatal(envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC accept rejected by TLS pin"))
		}
		relay := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
			relayDials.Add(1)
			select {
			case <-ctx.Done():
				close(relayCtxDone)
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
				return nil, errors.New("relay attempt not cancelled")
			}
		}
		start := time.Now()
		_, err := session.RaceRecover(direct, relay, 700*time.Millisecond, caller)(context.Background(), session.Round{})
		if !session.IsFatal(err) {
			t.Fatalf("caller=%t: err = %v, want the fatal direct failure", caller, err)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Fatalf("caller=%t: race returned after %v, want at the direct failure", caller, took)
		}
		time.Sleep(800 * time.Millisecond) // past the Happy Eyeballs delay
		if caller && relayDials.Load() != 0 {
			t.Fatalf("Caller dialed relay %d times after a fatal direct failure", relayDials.Load())
		}
		if !caller {
			select {
			case <-relayCtxDone:
			default:
				t.Fatal("Host relay attempt still running after a fatal direct failure")
			}
		}
	}
}

// A reachability failure still falls back at once.
func TestRaceRecoverReachabilityFailureFallsBackToRelay(t *testing.T) {
	var relayDials atomic.Int32
	direct := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
		return nil, errors.New("ice timeout")
	}
	relay := func(ctx context.Context, _ session.Round) (session.Carrier, error) {
		relayDials.Add(1)
		return nil, errors.New("relay down")
	}
	if _, err := session.RaceRecover(direct, relay, 700*time.Millisecond, true)(context.Background(), session.Round{}); err == nil || session.IsFatal(err) {
		t.Fatalf("err = %v, want a non-fatal joined failure", err)
	}
	if relayDials.Load() != 1 {
		t.Fatalf("relay dials = %d, want 1", relayDials.Load())
	}
}

// Link ends the lease on a fatal recovery failure with path_negotiation_lost
// instead of retrying until grace runs out.
func TestLinkEndsTheLeaseOnAFatalRecoveryFailure(t *testing.T) {
	f := newLinkFixture(t)
	var rounds atomic.Int32
	f.callerRecover = func(next session.RecoverFunc) session.RecoverFunc {
		return func(ctx context.Context, r session.Round) (session.Carrier, error) {
			rounds.Add(1)
			return nil, session.Fatal(envelope.New(envelope.CodeApprovalBindingFailed, "pin mismatch"))
		}
	}
	caller, host := f.pair(t, 10*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	f.bs.DisconnectAll()
	select {
	case <-caller.Done():
	case <-time.After(8 * time.Second):
		t.Fatal("Caller lease still alive 8 s after a fatal recovery failure (retried until grace)")
	}
	if c := caller.CloseReport().Cause; c != tunnel.CausePathNegotiationLost {
		t.Fatalf("cause = %q, want path_negotiation_lost", c)
	}
	if n := rounds.Load(); n != 1 {
		t.Fatalf("recovery rounds = %d, want 1", n)
	}
}
