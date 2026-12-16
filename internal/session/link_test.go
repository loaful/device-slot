package session_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"io"
	"net/http/httptest"
	"strings"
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
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", RendezvousTimeout: 5 * time.Second})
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
	return &linkFixture{
		bs:         bs,
		tk:         tk,
		callerAuth: tunnel.CallerAuth{ExpectedHostPub: hostPub, DisklessX25519Priv: callerEph, Route: tk.LeaseID},
		hostAuth:   tunnel.HostAuth{Ticket: tk, HostPriv: ed25519.PrivateKey(hostPriv), HostEphPriv: hostEph, Route: tk.LeaseID},
		mux:        tunnel.MuxConfig{DialData: dial},
	}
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
	cfgFor := func(isCaller bool) session.LinkConfig {
		cfg := session.LinkConfig{Caller: isCaller, Grace: grace}
		if recover {
			cfg.Recover = func(ctx context.Context, r session.Round) (session.Carrier, error) {
				rr := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Guard: r.Guard}
				if isCaller {
					a := f.callerAuth
					rr.Caller = &a
				} else {
					a := f.hostAuth
					rr.Host = &a
				}
				return rr.Dial(ctx, r.RGens())
			}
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
