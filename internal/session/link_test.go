package session_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type linkFixture struct {
	bs         *broker.Server
	tk         *tunnel.Ticket
	callerAuth tunnel.CallerAuth
	hostAuth   tunnel.HostAuth
	mux        tunnel.MuxConfig

	firstCaller, firstHost *tunnel.Session

	// Optional hooks, set before pair: the Host's lease predicate, a wrap
	// of the Host's Commit guard, and a hook around each Caller recovery
	// dial (n counts the Caller's recovery rounds from 1; before is true
	// ahead of the dial).
	hostAdmit   func() error
	hostGuard   func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error
	callerRound func(n int, before bool)
	// candidates enables governed candidates on the relay candidate ladder.
	candidates bool
	// hostCandidateDone, when set, observes each Host candidate dial ending.
	hostCandidateDone func()
	// callerCandidateErr, when set, fails every Caller candidate dial.
	callerCandidateErr error
	// hostCandidateErr, when set, fails every Host candidate dial at once.
	hostCandidateErr error
	// hostGrace, when set, overrides the Host's grace window.
	hostGrace time.Duration
	// callerRecover, when set, wraps the Caller's recovery dial.
	callerRecover func(next session.RecoverFunc) session.RecoverFunc
	// wake enables the wake lanes on both sides; network, when set, is the
	// Host's address digest.
	wake    bool
	network func() string
	// stall, while locked, holds every relayed frame back in order.
	stall stallGate
}

type stallGate struct{ sync.RWMutex }

func (g *stallGate) OnDataFrame(_, _, _ string, _ []byte) ([]byte, bool) {
	g.RLock()
	defer g.RUnlock()
	return nil, false
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	var hostEph, callerEph *ecdh.PrivateKey
	if hostEph, err = tunnel.GenerateX25519Keypair(); err != nil {
		t.Fatal(err)
	}
	if callerEph, err = tunnel.GenerateX25519Keypair(); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("link"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		LeaseID: "sl-link-1", Slot: "USB-LINK-1", Serial: "USB-LINK-1", Fence: 7,
		HostID: "mac-link", Executor: "lend", TrustMode: "lend",
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(), CallerPubKey: callerEph.PublicKey().Bytes(),
		CallerLabel: tunnel.UnverifiedDisklessLabel, Diskless: true, GrantDigest: sum[:],
		Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, NonRenewable: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	f := &linkFixture{}
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", RendezvousTimeout: 5 * time.Second, Observer: &f.stall})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})
	dial, err := tunnel.NewBrokerDataDialer("ws"+strings.TrimPrefix(ts.URL, "http")+"/slot", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.bs, f.tk = bs, tk
	f.callerAuth = tunnel.CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph, Route: tk.LeaseID}
	f.hostAuth = tunnel.HostAuth{Ticket: tk, HostPriv: ed25519.PrivateKey(hostPriv), HostEphPriv: hostEph, Route: tk.LeaseID}
	f.mux = tunnel.MuxConfig{DialData: dial}
	return f
}

// pair dials the activation carriers (epoch 1) and wraps both in Links.
func (f *linkFixture) pair(t *testing.T, grace time.Duration, recover bool) (caller, host *session.Link) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type res struct {
		s   *tunnel.Session
		err error
	}
	hc := make(chan res, 1)
	go func() {
		s, err := tunnel.DialHostTransport(ctx, f.hostAuth, f.mux)
		hc <- res{s, err}
	}()
	cs, err := tunnel.DialCallerTransport(ctx, f.tk, f.callerAuth, f.mux)
	if err != nil {
		t.Fatalf("dial caller: %v", err)
	}
	h := <-hc
	if h.err != nil {
		t.Fatalf("dial host: %v", h.err)
	}
	if err := cs.SendCommit(ctx, tunnel.PathRelay, 1); err != nil {
		t.Fatalf("commit 1: %v", err)
	}
	var callerRounds atomic.Int32
	cfgFor := func(isCaller bool) session.LinkConfig {
		cfg := session.LinkConfig{Caller: isCaller, Grace: grace}
		if !isCaller {
			cfg.Admit = f.hostAdmit
			if f.hostGrace > 0 {
				cfg.Grace = f.hostGrace
			}
		}
		if recover {
			cfg.Recover = func(ctx context.Context, r session.Round) (session.Carrier, error) {
				guard := r.Guard
				if !isCaller && f.hostGuard != nil && guard != nil {
					guard = f.hostGuard(guard)
				}
				rr := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Guard: guard}
				if isCaller {
					a := f.callerAuth
					rr.Caller = &a
				} else {
					a := f.hostAuth
					rr.Host = &a
				}
				if !isCaller {
					return rr.Dial(ctx, r.RGens())
				}
				n := int(callerRounds.Add(1))
				if f.callerRound != nil {
					f.callerRound(n, true)
				}
				c, err := rr.Dial(ctx, r.RGens())
				if f.callerRound != nil && err == nil {
					f.callerRound(n, false)
				}
				return c, err
			}
		}
		if f.wake {
			rr := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux}
			if isCaller {
				rr.Caller = &f.callerAuth
			} else {
				rr.Host = &f.hostAuth
			}
			cfg.WakePeer = func(ctx context.Context, r session.Round) error { return rr.WakePeer(ctx, r.RGens()) }
			cfg.AwaitWake = func(ctx context.Context, r session.Round) error { return rr.AwaitWake(ctx, r.RGens()) }
		}
		if !isCaller {
			cfg.Network = f.network
		}
		if f.candidates {
			cfg.Candidate = func(ctx context.Context, r session.Round, _ tunnel.PathKind) (session.Carrier, error) {
				rr := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Guard: r.Guard, Names: tunnel.CandidateNames(r.Candidate)}
				rr.Ladder.CommitWait = r.CommitWait
				if isCaller {
					a := f.callerAuth
					rr.Caller = &a
				} else {
					a := f.hostAuth
					rr.Host = &a
				}
				if isCaller && f.callerCandidateErr != nil {
					return nil, f.callerCandidateErr
				}
				if !isCaller && f.hostCandidateErr != nil {
					return nil, f.hostCandidateErr
				}
				if !isCaller && f.hostCandidateDone != nil {
					defer f.hostCandidateDone()
				}
				return rr.Dial(ctx, r.RGens())
			}
		}
		if recover && isCaller && f.callerRecover != nil {
			cfg.Recover = f.callerRecover(cfg.Recover)
		}
		return cfg
	}
	f.firstCaller, f.firstHost = cs, h.s
	caller = session.NewLink(cs, cfgFor(true))
	host = session.NewLink(h.s, cfgFor(false))
	t.Cleanup(func() {
		_ = caller.Close()
		_ = host.Close()
	})
	return caller, host
}

// roundTrip opens a stream on caller and echoes one message through host.
func roundTrip(t *testing.T, caller, host *session.Link, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got := make(chan string, 1)
	go func() {
		st, err := host.AcceptStream(ctx)
		if err != nil {
			got <- "accept: " + err.Error()
			return
		}
		defer st.Close()
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(st, buf); err != nil {
			got <- "read: " + err.Error()
			return
		}
		got <- string(buf)
	}()
	st, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer st.Close()
	if _, err := st.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if g := <-got; g != msg {
		t.Fatalf("host got %q, want %q", g, msg)
	}
}

func waitEpoch(t *testing.T, l *session.Link, epoch uint64, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	for l.Epoch() < epoch {
		select {
		case <-l.Done():
			t.Fatalf("lease ended while waiting for epoch %d (cause %s)", epoch, l.CloseReport().Cause)
		default:
		}
		if time.Since(start) > within {
			t.Fatalf("epoch %d not reached within %v (at %d)", epoch, within, l.Epoch())
		}
		time.Sleep(5 * time.Millisecond)
	}
	return time.Since(start)
}

// A dead carrier with the lease alive: both sides recover onto a new relay
// carrier through the ladder, commit the next epoch, and keep the lease.
func TestLinkRecoversAcrossSuccessiveCarrierLosses(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 10*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	for epoch := uint64(2); epoch <= 3; epoch++ {
		f.bs.DisconnectAll()
		took := waitEpoch(t, caller, epoch, 5*time.Second)
		waitEpoch(t, host, epoch, 5*time.Second)
		t.Logf("epoch %d committed %v after the cut", epoch, took)
		roundTrip(t, caller, host, "after-cut")
	}
	select {
	case <-caller.Done():
		t.Fatal("caller lease ended")
	case <-host.Done():
		t.Fatal("host lease ended")
	default:
	}
	if n := caller.Recoveries(); n != 2 {
		t.Fatalf("caller recoveries = %d, want 2", n)
	}
	// The zero-secret link telemetry both UIs and history read (§11).
	for name, l := range map[string]*session.Link{"caller": caller, "host": host} {
		got := l.Telemetry()
		got.RTT = 0 // measured; asserted in internal/tunnel
		want := session.LinkTelemetry{State: session.LinkStateLive, Path: tunnel.PathRelay, Epoch: 3, Reconnects: 2}
		if got != want {
			t.Fatalf("%s telemetry = %+v, want %+v", name, got, want)
		}
	}
	_ = caller.Close()
	<-caller.Done()
	if st := caller.Telemetry().State; st != session.LinkStateEnded {
		t.Fatalf("telemetry state after close = %q, want ended", st)
	}
}

// New opens while no carrier serves fail at once and are retryable (§11).
func TestLinkOpenDuringRecoveryFailsPromptlyRetryable(t *testing.T) {
	f := newLinkFixture(t)
	f.bs.SetPartition(false)
	caller, host := f.pair(t, 10*time.Second, true)
	_ = host
	f.bs.DisconnectAll()
	// Wait until the caller noticed the loss.
	deadline := time.Now().Add(3 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		start := time.Now()
		st, err := caller.OpenStream(ctx)
		cancel()
		if st != nil {
			_ = st.Close()
		}
		if err != nil {
			if d := time.Since(start); d > 100*time.Millisecond {
				t.Fatalf("open during recovery took %v", d)
			}
			if ae := envelope.As(err); !ae.Retryable {
				t.Fatalf("open during recovery = %v, want retryable", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("open never failed during the outage")
		}
	}
	waitEpoch(t, caller, 2, 5*time.Second)
}

// No replacement within the grace window: the lease ends liveness_lost.
func TestLinkGraceExhaustionEndsLivenessLost(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 1500*time.Millisecond, true)
	f.bs.SetPartition(true) // frames dropped: handshakes never finish
	f.bs.DisconnectAll()
	start := time.Now()
	for _, l := range []*session.Link{caller, host} {
		select {
		case <-l.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("lease outlived its grace window")
		}
		if c := l.CloseReport().Cause; c != tunnel.CauseLivenessLost {
			t.Fatalf("cause = %s, want liveness_lost", c)
		}
	}
	if d := time.Since(start); d < 1200*time.Millisecond {
		t.Fatalf("lease ended after %v, before its grace window", d)
	}
}

// Without a RecoverFunc a lost carrier ends the lease (single-carrier
// behaviour).
func TestLinkWithoutRecoveryEndsWithTheCarrier(t *testing.T) {
	f := newLinkFixture(t)
	caller, _ := f.pair(t, 10*time.Second, false)
	f.bs.DisconnectAll()
	select {
	case <-caller.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("lease survived a lost carrier without recovery")
	}
}

// Frames lost after a ladder socket paired (a partition that heals inside
// the grace window): the stalled handshake is re-dialed, so the lease
// recovers soon after the partition heals instead of at grace end.
func TestLinkRecoversAfterAPartitionHeals(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 20*time.Second, true)
	f.bs.SetPartition(true)
	f.bs.DisconnectAll()
	time.Sleep(2 * time.Second)
	f.bs.SetPartition(false)
	healed := time.Now()
	waitEpoch(t, caller, 2, 6*time.Second)
	waitEpoch(t, host, 2, 6*time.Second)
	t.Logf("recovered %v after the partition healed", time.Since(healed).Round(time.Millisecond))
	if d := time.Since(healed); d > 4*time.Second {
		t.Fatalf("recovered %v after the partition healed, want <= 4 s", d)
	}
	roundTrip(t, caller, host, "after-partition")
}

// A carrier that ended for a non-reachability cause (here its lease
// deadline) ends the lease with that cause: no recovery is attempted.
func TestLinkNonReachabilityEndIsNotRecovered(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 10*time.Second, true)
	f.firstHost.RecordCause(tunnel.CauseExpired, tunnel.PhaseActive)
	_ = f.firstHost.Close()
	select {
	case <-host.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("host lease kept recovering after an expired carrier")
	}
	if c := host.CloseReport().Cause; c != tunnel.CauseExpired {
		t.Fatalf("host cause = %s, want expired", c)
	}
	if n := host.Recoveries(); n != 0 {
		t.Fatalf("host recoveries = %d, want 0", n)
	}
	_ = caller
}

// Owner Stop that lands after the Host guard accepted a recovery Commit and
// before the Host published the carrier: the carrier is never published
// (EpochRegistry GStopRecheck; ER_nostoprecheck is the trace without it).
func TestLinkStopBetweenGuardAndPublish(t *testing.T) {
	f := newLinkFixture(t)
	var stopped, accepted atomic.Bool
	f.hostAdmit = func() error {
		if stopped.Load() {
			return envelope.New(envelope.CodePreempted, "access revoked")
		}
		return nil
	}
	f.hostGuard = func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error {
		return func(p tunnel.PathKind, base, epoch uint64) error {
			err := next(p, base, epoch)
			if err == nil {
				accepted.Store(true)
				stopped.Store(true) // Stop arrives right after the guard accepted
			}
			return err
		}
	}
	var hostCrossings atomic.Int32
	restore := session.ObserveLinkEvents(func(e session.LinkEvent) {
		if e.Kind == "crossing" && !e.Caller {
			hostCrossings.Add(1)
		}
	})
	defer restore()
	caller, host := f.pair(t, 10*time.Second, true)
	f.bs.DisconnectAll()
	waitEpoch(t, caller, 2, 5*time.Second) // the Caller got its CommitAck
	if !accepted.Load() {
		t.Fatal("host guard never accepted Commit(2)")
	}
	time.Sleep(500 * time.Millisecond)
	if e := host.Epoch(); e != 1 {
		t.Fatalf("host epoch = %d after Stop, want 1 (nothing published)", e)
	}
	if n := hostCrossings.Load(); n != 0 {
		t.Fatalf("host crossings = %d after Stop, want 0", n)
	}
	if n := host.Recoveries(); n != 0 {
		t.Fatalf("host recoveries = %d after Stop, want 0", n)
	}
}

// Spec §13 F4 at the Link: Ack(2) lost, then Commit(3) lost, then the
// network restores. The lease recovers on epoch 4 on both sides, epoch 3 is
// burned, and both sides agree on the served epoch (EpochRegistry
// ER_witness is this trace).
func TestLinkRecoversAfterLostAckThenLostCommit(t *testing.T) {
	f := newLinkFixture(t)
	var ackDropped atomic.Bool
	f.hostGuard = func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error {
		return func(p tunnel.PathKind, base, epoch uint64) error {
			err := next(p, base, epoch)
			if err == nil && epoch == 2 {
				f.bs.SetPartition(true) // CommitAck(2) is dropped
				ackDropped.Store(true)
			}
			if epoch == 3 {
				t.Errorf("host received Commit(3); it was to be dropped")
			}
			return err
		}
	}
	f.callerRound = func(n int, before bool) {
		switch {
		case n == 2 && before:
			f.bs.SetPartition(false) // the ladder pairs again
		case n == 2 && !before:
			f.bs.SetPartition(true) // Commit(3) is dropped
		case n == 3 && before:
			f.bs.SetPartition(false) // restore
		}
	}
	caller, host := f.pair(t, 30*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	f.bs.DisconnectAll()
	waitEpoch(t, caller, 4, 20*time.Second)
	waitEpoch(t, host, 4, 5*time.Second)
	if !ackDropped.Load() {
		t.Fatal("CommitAck(2) was never dropped")
	}
	if c, h := caller.Epoch(), host.Epoch(); c != 4 || h != 4 {
		t.Fatalf("epochs caller=%d host=%d, want 4 and 4", c, h)
	}
	if n := caller.Recoveries(); n != 1 {
		t.Fatalf("caller recoveries = %d, want 1 (epochs 2 and 3 never published)", n)
	}
	roundTrip(t, caller, host, "epoch-4")
}

// codex S2-1: two consecutive lost recovery acks. The Host crossed epochs 2
// and 3 without the Caller confirming either; it must still dial the
// generation the Caller dials (the next rgen follows the paired one), so
// the lease recovers on epoch 4.
func TestLinkRecoversAfterTwoLostAcks(t *testing.T) {
	f := newLinkFixture(t)
	var dropped atomic.Int32
	f.hostGuard = func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error {
		return func(p tunnel.PathKind, base, epoch uint64) error {
			err := next(p, base, epoch)
			if err == nil && (epoch == 2 || epoch == 3) {
				f.bs.SetPartition(true) // CommitAck(epoch) is dropped
				dropped.Add(1)
			}
			return err
		}
	}
	f.callerRound = func(n int, before bool) {
		if before {
			f.bs.SetPartition(false)
		}
	}
	caller, host := f.pair(t, 40*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	f.bs.DisconnectAll()
	waitEpoch(t, caller, 4, 25*time.Second)
	waitEpoch(t, host, 4, 5*time.Second)
	if n := dropped.Load(); n != 2 {
		t.Fatalf("dropped acks = %d, want 2", n)
	}
	if c, h := caller.Epoch(), host.Epoch(); c != 4 || h != 4 {
		t.Fatalf("epochs caller=%d host=%d, want 4 and 4", c, h)
	}
	roundTrip(t, caller, host, "epoch-4")
}

// codex S2-7: the Host accepts a replacement carrier whose ack never
// reaches the Caller, and the partition never heals. That unconfirmed
// carrier must not restart the Host's window: the Host ends liveness_lost
// near the first declaration + Grace, not a full Grace after the
// unconfirmed carrier dies too.
func TestLinkUnconfirmedCarrierKeepsTheFirstGraceWindow(t *testing.T) {
	const grace = 6 * time.Second
	f := newLinkFixture(t)
	f.hostGuard = func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error {
		return func(p tunnel.PathKind, base, epoch uint64) error {
			err := next(p, base, epoch)
			if err == nil {
				f.bs.SetPartition(true) // the ack is lost and nothing heals
			}
			return err
		}
	}
	var lossAt atomic.Int64
	restore := session.ObserveLinkEvents(func(e session.LinkEvent) {
		if !e.Caller && e.Kind == "loss" {
			lossAt.CompareAndSwap(0, time.Now().UnixNano())
		}
	})
	defer restore()
	caller, host := f.pair(t, grace, true)
	roundTrip(t, caller, host, "epoch-1")
	f.bs.DisconnectAll()
	waitEpoch(t, host, 2, 10*time.Second)
	select {
	case <-host.Done():
	case <-time.After(60 * time.Second):
		t.Fatal("host never ended")
	}
	ended := time.Now()
	if c := host.CloseReport().Cause; c != tunnel.CauseLivenessLost {
		t.Fatalf("host cause = %s, want liveness_lost", c)
	}
	first := time.Unix(0, lossAt.Load())
	if over := ended.Sub(first); over > grace+1500*time.Millisecond {
		t.Fatalf("host ended %v after the first loss declaration; the unconfirmed carrier extended grace %v", over, grace)
	} else {
		t.Logf("host ended %v after the first loss declaration (grace %v)", over, grace)
	}
}

// codex S2-4 (EpochRegistry GJoin): a lost carrier's streams are reset and
// their context ends, and the Host accepts the next epoch only after every
// handler of the lost carrier returned.
func TestLinkHostJoinsLostCarrierHandlersBeforeTheNextEpoch(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 40*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	accepted := make(chan tunnel.Stream, 1)
	go func() {
		st, err := host.AcceptStream(ctx)
		if err == nil {
			accepted <- st
		}
	}()
	cst, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cst.Close()
	if _, err := cst.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var hst tunnel.Stream
	select {
	case hst = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("host never accepted the stream")
	}
	sctx := hst.(interface{ Context() context.Context }).Context()
	if e := hst.(interface{ Epoch() uint64 }).Epoch(); e != 1 {
		t.Fatalf("stream epoch = %d, want 1", e)
	}
	// The handler of hst does not return until released.
	f.bs.DisconnectAll()
	select {
	case <-sctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the lost carrier's stream context never ended")
	}
	time.Sleep(3 * time.Second) // recovery would have committed by now
	if e := host.Epoch(); e != 1 {
		t.Fatalf("host accepted epoch %d while a handler of the lost carrier still ran", e)
	}
	_ = hst.Close() // the handler returns
	waitEpoch(t, host, 2, 10*time.Second)
	waitEpoch(t, caller, 2, 5*time.Second)
	roundTrip(t, caller, host, "epoch-2")
}

// codex S2 round 2 (review of the S2-4 fix): a stream a lost carrier
// still hands out after the Link retired it is closed at once and never
// tracked anew, and a Host-opened stream is reset with its carrier without
// holding the join.
func TestLinkRetiredCarrierStreamsAreClosedAndOpenedStreamsDoNotHoldTheJoin(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 40*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// A Host-opened stream that its owner never closes.
	accepted := make(chan tunnel.Stream, 1)
	go func() {
		st, err := caller.AcceptStream(ctx)
		if err == nil {
			accepted <- st
		}
	}()
	hst, err := host.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hst.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case cst := <-accepted:
		defer cst.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("caller never accepted the Host-opened stream")
	}
	sctx := hst.(interface{ Context() context.Context }).Context()
	first := f.firstHost
	f.bs.DisconnectAll()
	select {
	case <-sctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the Host-opened stream's carrier context never ended")
	}
	// The unclosed Host-opened stream does not hold the Host back.
	waitEpoch(t, host, 2, 15*time.Second)
	waitEpoch(t, caller, 2, 5*time.Second)
	// A late stream from the retired carrier is closed at once.
	if !session.WrapRetiredForTest(host, first) {
		t.Fatal("a stream from the retired carrier was tracked anew instead of closed")
	}
	roundTrip(t, caller, host, "epoch-2")
}

// codex S2-4 (round 3): a handler that hands its work to a goroutine (a
// screen attachment) holds the carrier's join past its own return: the
// Host accepts the next epoch only after that work released it, and the
// hold is refused on a carrier already lost.
func TestLinkHostJoinWaitsForWorkHeldPastTheHandler(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 40*time.Second, true)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	type held struct {
		release func()
		sctx    context.Context
	}
	got := make(chan held, 1)
	go func() {
		st, err := host.AcceptStream(ctx)
		if err != nil {
			return
		}
		release, ok := session.HoldStreamWork(st)
		if !ok {
			t.Error("hold refused on a live carrier")
			return
		}
		got <- held{release, session.StreamContext(st)}
		_ = st.Close() // the handler returns; its work goes on
	}()
	cst, err := caller.OpenStream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cst.Close()
	if _, err := cst.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var h held
	select {
	case h = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("host never accepted the stream")
	}
	f.bs.DisconnectAll()
	select {
	case <-h.sctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the held work's carrier context never ended")
	}
	time.Sleep(3 * time.Second) // recovery would have committed by now
	if e := host.Epoch(); e != 1 {
		t.Fatalf("host accepted epoch %d while work of the lost carrier was still held", e)
	}
	h.release()
	waitEpoch(t, host, 2, 10*time.Second)
	waitEpoch(t, caller, 2, 5*time.Second)
	roundTrip(t, caller, host, "epoch-2")
}

// codex S2-12: a stall report bound to an older carrier (a lost screen
// lane's watcher firing after the replacement was published) never ends
// the replacement; a report bound to the serving carrier still does.
func TestLinkLateStallReportOfAnOlderCarrierNeverEndsItsReplacement(t *testing.T) {
	f := newLinkFixture(t)
	caller, host := f.pair(t, 20*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	f.bs.DisconnectAll()
	waitEpoch(t, host, 2, 10*time.Second)
	waitEpoch(t, caller, 2, 5*time.Second)
	host.DeclareCarrierLostAt(1) // the old lane's late report
	time.Sleep(time.Second)
	if e := host.Epoch(); e != 2 {
		t.Fatalf("host epoch = %d after a late report of epoch 1, want 2", e)
	}
	roundTrip(t, caller, host, "epoch-2")
	host.DeclareCarrierLostAt(2)
	waitEpoch(t, host, 3, 10*time.Second)
	waitEpoch(t, caller, 3, 5*time.Second)
	roundTrip(t, caller, host, "epoch-3")
}

// codex S2-7 (round 3): the grace window binds a Host carrier the Caller
// never confirmed. The partition starts right after the Host acked
// Commit(2): the Host publishes epoch 2 provisionally, but its lease ends
// at loss + grace, not after the new carrier's own liveness timeout.
func TestLinkHostUnconfirmedCarrierNeverOutlivesTheWindow(t *testing.T) {
	f := newLinkFixture(t)
	f.hostGuard = func(next func(tunnel.PathKind, uint64, uint64) error) func(tunnel.PathKind, uint64, uint64) error {
		return func(p tunnel.PathKind, base, epoch uint64) error {
			err := next(p, base, epoch)
			if err == nil && epoch == 2 {
				f.bs.SetPartition(true) // CommitAck(2) and the confirmation are lost
			}
			return err
		}
	}
	const grace = 1500 * time.Millisecond
	f.hostGrace = grace
	caller, host := f.pair(t, 30*time.Second, true)
	roundTrip(t, caller, host, "epoch-1")
	cut := time.Now()
	f.bs.DisconnectAll()
	select {
	case <-host.Done():
	case <-time.After(grace + 4*time.Second):
		t.Fatal("host lease never ended")
	}
	took := time.Since(cut)
	t.Logf("host lease ended %v after the loss at epoch %d", took, host.Epoch())
	if took > grace+700*time.Millisecond {
		t.Fatalf("host lease ended %v after the loss, want by grace %v (+700 ms)", took, grace)
	}
	if c := host.CloseReport().Cause; c != tunnel.CauseLivenessLost {
		t.Fatalf("host cause = %q, want liveness_lost", c)
	}
}
