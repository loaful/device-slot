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
// measured while epoch 1 serves, and the Commit makes it epoch 2 on both
// sides. The replaced carrier's exclusive work (a screen attachment) is reset
// and joined before the ack; its other streams run on to their own end on the
// replaced carrier, which then closes; new streams ride the candidate.
func TestLinkGovernedSwitchIsMakeBeforeBreak(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// The exclusive stream: its handler and its held work unwind slowly.
	var releasedAt atomic.Int64
	screen, hostScreen := openPair(t, ctx, caller, host)
	defer screen.Close()
	release, ok := session.HoldStreamWork(hostScreen)
	if !ok {
		t.Fatal("hold refused on the serving carrier")
	}
	// The handler answers and returns; the work it started goes on.
	workCtx := session.StreamContext(hostScreen)
	_ = hostScreen.Close()
	if workCtx.Err() != nil {
		t.Fatal("held work ended with the stream that started it")
	}
	go func() {
		<-workCtx.Done()
		time.Sleep(300 * time.Millisecond)
		releasedAt.Store(time.Now().UnixNano())
		release()
	}()
	// A command in flight.
	old, hostOld := openPair(t, ctx, caller, host)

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
	if r := releasedAt.Load(); r == 0 || r > ackedAt {
		t.Fatalf("the Host acked the Commit before the exclusive work was released (released %d, acked %d)", r, ackedAt)
	}
	if caller.Current() != cand {
		t.Fatal("the candidate does not serve after the switch")
	}
	// New streams ride the candidate while the old one goes on.
	for _, msg := range []string{"one", "two", "three"} {
		roundTrip(t, caller, host, "epoch-2")
		exchange(t, old, hostOld, msg)
		exchange(t, hostOld, old, msg)
	}
	if _, ok := session.HoldStreamWork(hostOld); ok {
		t.Fatal("the replaced carrier took exclusive work after the switch")
	}
	select {
	case <-from.Done():
		t.Fatal("the replaced carrier closed under an open stream")
	default:
	}
	_ = screen.Close()
	_ = old.Close()
	_ = hostOld.Close()
	select {
	case <-from.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the drained carrier never closed")
	}
	if caller.Recoveries() != 1 {
		t.Fatalf("crossings = %d, want 1", caller.Recoveries())
	}
	if tm := caller.Telemetry(); tm.Switches != 1 || tm.Reconnects != 0 || tm.Epoch != 2 || tm.State != session.LinkStateLive {
		t.Fatalf("telemetry after a governed switch = %+v, want 1 switch, 0 reconnects, epoch 2, live", tm)
	}
}

// openPair opens one stream from caller and returns both ends, with one byte
// already through it.
func openPair(t *testing.T, ctx context.Context, caller, host *session.Link) (c, h tunnel.Stream) {
	t.Helper()
	got := make(chan tunnel.Stream, 1)
	go func() {
		if st, err := host.AcceptStream(ctx); err == nil {
			got <- st
		}
	}()
	c, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case h = <-got:
	case <-ctx.Done():
		t.Fatal("the stream was never accepted")
	}
	if _, err := io.ReadFull(h, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return c, h
}

func exchange(t *testing.T, from, to tunnel.Stream, msg string) {
	t.Helper()
	_ = to.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := from.Write([]byte(msg)); err != nil {
		t.Fatalf("write on the draining carrier: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(to, buf); err != nil || string(buf) != msg {
		t.Fatalf("read on the draining carrier: %q, %v", buf, err)
	}
}

// The access barrier covers a draining carrier like the serving one: after
// CloseDataLane returns, no stream of either still reaches the Host.
func TestLinkStopEndsTheDrainingCarrierToo(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	old, hostOld := openPair(t, ctx, caller, host)
	defer old.Close()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	if err := caller.Switch(ctx, caller.Current(), cand); err != nil {
		t.Fatal(err)
	}
	waitEpoch(t, host, 2, 5*time.Second)
	cur, hostCur := openPair(t, ctx, caller, host)
	defer cur.Close()
	exchange(t, old, hostOld, "draining")
	start := time.Now()
	_ = host.CloseDataLane()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("the barrier took %v", d)
	}
	for name, st := range map[string]tunnel.Stream{"draining": hostOld, "serving": hostCur} {
		_ = st.SetDeadline(time.Now().Add(time.Second))
		if n, err := st.Read(make([]byte, 1)); err == nil || n != 0 {
			t.Errorf("the %s stream still reads after the barrier: %d bytes, %v", name, n, err)
		}
		if _, err := st.Write([]byte("z")); err == nil {
			t.Errorf("the %s stream still writes after the barrier", name)
		}
	}
}

// Only maxDraining replaced carriers stay for their streams; the oldest goes.
func TestLinkKeepsFewDrainingCarriers(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var carriers []session.Carrier
	for i := range 3 {
		st, _ := openPair(t, ctx, caller, host)
		defer st.Close()
		carriers = append(carriers, caller.Current())
		cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
		if err != nil {
			t.Fatal(err)
		}
		if err := caller.Switch(ctx, caller.Current(), cand); err != nil {
			t.Fatal(err)
		}
		waitEpoch(t, host, uint64(i+2), 5*time.Second)
	}
	select {
	case <-carriers[0].Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the oldest replaced carrier was kept")
	}
	for _, c := range carriers[1:] {
		select {
		case <-c.Done():
			t.Fatal("a newer draining carrier closed under its stream")
		default:
		}
	}
	roundTrip(t, caller, host, "epoch-4")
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

// A switch whose join times out (exclusive work on the replaced carrier that
// never ends) is not acked, and the carrier whose work it reset is declared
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
		done, _ := session.HoldStreamWork(st)
		close(accepted)
		<-release // never returns within the join bound
		done()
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

// A recovery round whose lost carrier was replaced by a governed candidate
// ends at its next check even while that candidate is lost in turn: the
// stale round neither dials again nor reads its own cancelled window as
// the lease's (which would end the lease liveness_lost while the
// candidate's own recovery runs).
func TestLinkStaleRecoveryEndsOnceACandidateReplacedItsCarrier(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	var calls atomic.Int32
	started := [3]chan struct{}{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	release1, release2 := make(chan struct{}), make(chan struct{})
	f.callerRecover = func(next session.RecoverFunc) session.RecoverFunc {
		return func(ctx context.Context, r session.Round) (session.Carrier, error) {
			n := calls.Add(1)
			if n <= 3 {
				close(started[n-1])
			}
			switch n {
			case 1:
				// A dial slow to honor its cancelled round.
				select {
				case <-release1:
				case <-time.After(15 * time.Second):
				}
				return nil, errors.New("unreachable")
			case 2:
				select {
				case <-release2:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return next(ctx, r)
		}
	}
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a := caller.Current()
	b, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	a.DeclareLivenessLost()
	f.firstHost.DeclareLivenessLost()
	<-started[0] // the round for a is dialing
	if err := caller.Switch(ctx, a, b); err != nil {
		t.Fatalf("switch after loss: %v", err)
	}
	waitEpoch(t, host, 2, 5*time.Second)
	hb := host.Current()
	b.DeclareLivenessLost()
	hb.DeclareLivenessLost()
	<-started[1] // b's own round is dialing
	close(release1)
	select {
	case <-started[2]:
		t.Fatal("the stale round for the replaced carrier dialed again while the candidate's own recovery ran")
	case <-time.After(time.Second):
	}
	close(release2)
	time.Sleep(200 * time.Millisecond)
	select {
	case <-caller.Done():
		t.Fatalf("the stale round ended the lease: %s", caller.CloseReport().Cause)
	default:
	}
	waitEpoch(t, caller, 3, 10*time.Second)
	waitEpoch(t, host, 3, 5*time.Second)
	roundTrip(t, caller, host, "epoch-3")
}

// A Host whose candidate attempt fails at once (a TURN candidate on an
// owner without TURN) ends the Caller's dial at once with a reachability
// error, so the governor prepares the next tier instead of waiting out the
// Caller's dial budget (codex S3-4).
func TestLinkHostCandidateFailureEndsTheCallerDialAtOnce(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	f.hostCandidateErr = errors.New("no owner TURN/UDP")
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := caller.PrepareCandidate(ctx, tunnel.PathTurnUDP)
	if err == nil {
		t.Fatal("a candidate the Host failed was prepared")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the Caller's dial ended %v after the Host failed, want at once", d)
	}
	if session.IsFatal(err) {
		t.Fatalf("a Host reachability failure ended the lease: %v", err)
	}
	roundTrip(t, caller, host, "epoch-1")
}

// The crossing's instant is its publication, not the replaced carrier's
// teardown (codex S3-2): SwitchNotify runs onPublish with the candidate
// already serving and the old carrier not yet closed, so the governor's
// ledger and the borrow_path event never include the teardown time.
func TestLinkSwitchNotifyRunsAtPublicationBeforeTheOldCarrierCloses(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	// The Host closes its side of the replaced carrier once it has acked,
	// and that close may overtake the ack. Hold it at its post-ack admission
	// until the Caller published, so only the Caller's own close can end the
	// old carrier early. The admissions before the ack wait out the bound.
	var switching atomic.Bool
	published := make(chan struct{})
	f.hostAdmit = func() error {
		if switching.Load() {
			select {
			case <-published:
			case <-time.After(500 * time.Millisecond):
			}
		}
		return nil
	}
	caller, _ := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	from := caller.Current()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	var calls int
	var serving, oldOpen bool
	switching.Store(true)
	err = caller.SwitchNotify(ctx, from, cand, func() {
		defer close(published)
		calls++
		serving = caller.Current() == cand
		select {
		case <-from.Done():
		default:
			oldOpen = true
		}
	})
	if err != nil {
		t.Fatalf("switch: %v", err)
	}
	if calls != 1 || !serving || !oldOpen {
		t.Fatalf("onPublish calls %d, candidate serving %v, old carrier still open %v; want 1, true, true", calls, serving, oldOpen)
	}
	select {
	case <-from.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the replaced carrier never closed")
	}
}

// The Caller gives up a switch after the Host already ended the serving
// carrier's exclusive work for it. That carrier can take no screen any more,
// so the lease must move to a new one instead of serving on it for good.
func TestLinkAbandonedCommitNeverLeavesAHalfRetiredCarrier(t *testing.T) {
	f := newLinkFixture(t)
	f.candidates = true
	caller, host := f.pair(t, 30*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st, hostSt := openPair(t, ctx, caller, host)
	defer st.Close()
	release, ok := session.HoldStreamWork(hostSt)
	if !ok {
		t.Fatal("hold refused on the serving carrier")
	}
	work := session.StreamContext(hostSt)
	go func() {
		<-work.Done()
		_ = hostSt.Close()
		time.Sleep(700 * time.Millisecond) // within the join bound, after the Caller gave up
		release()
	}()
	from := caller.Current()
	cand, err := caller.PrepareCandidate(ctx, tunnel.PathRelay)
	if err != nil {
		t.Fatal(err)
	}
	sctx, giveUp := context.WithTimeout(ctx, 300*time.Millisecond)
	defer giveUp()
	if err := caller.Switch(sctx, from, cand); err == nil {
		t.Fatal("the switch was acked before the exclusive work ended")
	}
	caller.DropCandidate(cand)
	_ = cand.Close()

	waitEpoch(t, host, 2, 10*time.Second)
	waitEpoch(t, caller, 2, 10*time.Second)
	_, next := openPair(t, ctx, caller, host)
	done, ok := session.HoldStreamWork(next)
	if !ok {
		t.Fatal("the lease refuses a new screen after an abandoned switch")
	}
	done()
}
