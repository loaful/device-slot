package session_test

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A governed switch is make-before-break: the candidate is paired and
// measured while epoch 1 serves, the Commit makes it epoch 2 on both
// sides, the replaced carrier's in-flight stream is reset and its Host
// handler joined before the ack, and new streams ride the candidate.
func TestLinkGovernedSwitchIsMakeBeforeBreak(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// An in-flight stream on epoch 1 whose Host handler blocks on it.
	handlerDone := make(chan struct{})
	var handlerReturnedAt atomic.Int64
	go func() {
		st, err := host.AcceptStream(ctx)
		if err != nil {
			return
		}
		buf := make([]byte, 1)
		_, _ = io.ReadFull(st, buf)
		_, _ = st.Read(buf)                // blocks until the crossing resets it
		time.Sleep(300 * time.Millisecond) // a handler that unwinds slowly
		handlerReturnedAt.Store(time.Now().UnixNano())
		_ = st.Close()
		close(handlerDone)
	}()
	old, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	from := caller.Current()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// Measured before Commit, while epoch 1 still serves.
	for i := 0; i < 3; i++ {
		if _, err := cand.Echo(ctx); err != nil {
			t.Fatalf("candidate echo: %v", err)
		}
	}
	if caller.Epoch() != 1 || host.Epoch() != 1 {
		t.Fatalf("epochs before switch: caller %d host %d", caller.Epoch(), host.Epoch())
	}
	roundTrip(t, caller, host, "still-epoch-1") // the incumbent serves during the trial
	if err := caller.Switch(ctx, from, cand); err != nil {
		t.Fatalf("switch: %v", err)
	}
	ackedAt := time.Now().UnixNano()
	if caller.Epoch() != 2 {
		t.Fatalf("caller epoch %d after switch", caller.Epoch())
	}
	waitEpoch(t, host, 2, 5*time.Second)
	select {
	case <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced carrier's handler never returned")
	}
	if r := handlerReturnedAt.Load(); r > ackedAt {
		t.Fatalf("the Host acked the Commit %v before the replaced carrier's handler returned", time.Duration(r-ackedAt))
	}
	if _, err := old.Write([]byte("y")); err == nil {
		if _, rerr := old.Read(make([]byte, 1)); rerr == nil {
			t.Fatal("the replaced carrier's stream survived the crossing")
		}
	}
	if caller.Current() != cand {
		t.Fatal("the candidate does not serve after the switch")
	}
	roundTrip(t, caller, host, "epoch-2")
	if caller.Recoveries() != 1 {
		t.Fatalf("crossings = %d, want 1", caller.Recoveries())
	}
}

// A stale switch (the carrier it was prepared against no longer serves)
// is refused before any Commit is sent.
func TestLinkGovernedSwitchRefusesAStaleCandidate(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	from := caller.Current()
	a, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	if err := caller.Switch(ctx, from, a); err != nil {
		t.Fatal(err)
	}
	waitEpoch(t, host, 2, 5*time.Second)
	b, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := caller.Switch(ctx, from, b); err == nil {
		t.Fatal("a candidate prepared against a replaced carrier committed")
	}
	if _, _, ok := b.Committed(); ok {
		t.Fatal("the stale candidate received a Commit")
	}
	roundTrip(t, caller, host, "epoch-2")
}

// A candidate that is ready when the serving carrier dies replaces it: the
// recovery stops and exactly one crossing happens.
func TestLinkCandidateReplacesALostCarrier(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	from := caller.Current()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	from.DeclareLivenessLost()
	f.firstHost.DeclareLivenessLost()
	if err := caller.Switch(ctx, from, cand); err != nil {
		t.Logf("switch after loss: %v (recovery may have won)", err)
		_ = cand.Close()
	}
	waitEpoch(t, caller, 2, 10*time.Second)
	waitEpoch(t, host, 2, 10*time.Second)
	time.Sleep(time.Second)
	if caller.Epoch() != 2 || host.Epoch() != 2 {
		t.Fatalf("epochs caller %d host %d, want one crossing", caller.Epoch(), host.Epoch())
	}
	roundTrip(t, caller, host, "after-loss")
	_ = session.DefaultGrace
}

// A switch whose join times out (a replaced-carrier handler that never
// returns) is not acked, and the carrier whose work it reset is declared
// lost: the lease recovers and the next stream works, instead of a carrier
// that looks healthy but closes every new stream at once.
func TestLinkFailedSwitchJoinLeavesAWorkingLease(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	release := make(chan struct{})
	defer close(release)
	accepted := make(chan struct{})
	go func() {
		st, err := host.AcceptStream(ctx)
		if err != nil {
			return
		}
		close(accepted)
		<-release // never returns within the join bound
		_ = st.Close()
	}()
	old, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := old.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	<-accepted
	from := caller.Current()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if err := caller.Switch(ctx, from, cand); err == nil {
		t.Fatal("a switch whose join timed out was acked")
	}
	_ = cand.Close()
	// The handler finally returns: the recovery's own join completes.
	go func() {
		time.Sleep(500 * time.Millisecond)
		release <- struct{}{}
	}()
	waitEpoch(t, host, 2, 15*time.Second)
	waitEpoch(t, caller, 2, 5*time.Second)
	roundTrip(t, caller, host, "after-failed-switch")
}

// A candidate the Caller drops ends the Host's candidate round at once
// (prepare stop): the Host's ladder does not keep re-dialing the candidate
// lanes until its 90 s bound.
func TestLinkDroppedCandidateEndsTheHostRound(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	var hostCandidateEnded atomic.Int64
	f.hostCandidateDone = func() { hostCandidateEnded.Store(time.Now().UnixNano()) }
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	droppedAt := time.Now()
	caller.DropCandidate(cand)
	_ = cand.Close()
	for time.Since(droppedAt) < 5*time.Second && hostCandidateEnded.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if hostCandidateEnded.Load() == 0 {
		t.Fatal("the Host's candidate round still runs 5 s after the Caller dropped the candidate")
	}
	roundTrip(t, caller, host, "epoch-1")
	if caller.Epoch() != 1 || host.Epoch() != 1 {
		t.Fatalf("epochs caller %d host %d, want 1", caller.Epoch(), host.Epoch())
	}
}

// A completed pin or binding failure on a candidate path is the activation
// rule's abort (codex S2-11 class): the lease ends path_negotiation_lost;
// a reachability failure only fails the candidate.
func TestLinkFatalCandidateFailureEndsTheLease(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	f.callerCandidateErr = errors.New("ice timeout")
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := caller.PrepareCandidate(ctx, tunnel.PathDirectLAN); err == nil {
		t.Fatal("a failing candidate dial reported success")
	}
	roundTrip(t, caller, host, "after-reachability-failure")
	f.callerCandidateErr = session.Fatal(envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC accept rejected by TLS pin"))
	if _, err := caller.PrepareCandidate(ctx, tunnel.PathDirectLAN); err == nil {
		t.Fatal("a fatal candidate dial reported success")
	}
	select {
	case <-caller.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the lease survived a fatal candidate failure")
	}
	if c := caller.CloseReport().Cause; c != tunnel.CausePathNegotiationLost {
		t.Fatalf("cause = %q, want path_negotiation_lost", c)
	}
}
