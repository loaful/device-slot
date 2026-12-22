package session_test

import (
	"context"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A carrier that still answers survives a change of the local addresses (a
// second interface, a rotated IPv6 address, the same Wi-Fi coming back).
func TestNetworkChangeKeepsAHealthyCarrier(t *testing.T) {
	f := newLinkFixture(t)
	f.wake = true
	var digest atomic.Value
	digest.Store("a")
	f.network = func() string { return digest.Load().(string) }
	caller, host := f.pair(t, 10*time.Second, true)
	for _, d := range []string{"a,b", "", "a,b", "c"} {
		digest.Store(d)
		time.Sleep(600 * time.Millisecond)
	}
	time.Sleep(1500 * time.Millisecond)
	if caller.Epoch() != 1 || host.Epoch() != 1 {
		t.Fatalf("epochs %d/%d after address changes on a healthy carrier, want 1/1", caller.Epoch(), host.Epoch())
	}
	roundTrip(t, caller, host, "still here")
}

// The Host changes network: its carrier goes quiet, it finds out by a probe,
// and it wakes the Caller, which saw nothing but silence. Both are live again
// before the 3 s loss bound of either side.
func TestNetworkChangeRecoversBeforeTheLossBounds(t *testing.T) {
	f := newLinkFixture(t)
	f.wake = true
	var digest atomic.Value
	digest.Store(tunnel.AddressToken(netip.MustParseAddr("127.0.0.1")) + ".en0") // the carrier's own
	f.network = func() string { return digest.Load().(string) }
	caller, host := f.pair(t, 10*time.Second, true)
	release := f.firstCaller.HoldLive() // a screen is open: the active cadence
	defer release()
	defer f.firstHost.HoldLive()()
	time.Sleep(1200 * time.Millisecond) // one answered challenge
	f.bs.SetPartition(true)
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	digest.Store("b")
	// The old sockets stay partitioned for as long as the Host needs to
	// notice; then the new network carries new sockets.
	for deadline := time.Now().Add(2 * time.Second); host.Recoveries() == 0 && time.Now().Before(deadline); {
		if live := hostLive(host); !live {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	noticed := time.Since(start)
	f.bs.SetPartition(false)
	waitEpoch(t, caller, 2, 5*time.Second)
	waitEpoch(t, host, 2, 5*time.Second)
	total := time.Since(start)
	t.Logf("host noticed after %v, both live after %v", noticed, total)
	if noticed > 1500*time.Millisecond || total > 2900*time.Millisecond {
		t.Fatalf("noticed %v, live %v; want the probe bound and less than the 3 s loss bound", noticed, total)
	}
	roundTrip(t, caller, host, "moved")
}

func hostLive(l *session.Link) bool { return l.Telemetry().State == "live" }

// Two sides that only hear silence never take each other for a peer that
// lost the carrier: each waits on its own lane.
func TestWakeListenersNeverPair(t *testing.T) {
	f := newLinkFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	caller := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Caller: &f.callerAuth}
	host := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Host: &f.hostAuth}
	errs := make(chan error, 2)
	go func() { errs <- caller.AwaitWake(ctx, []uint64{0}) }()
	go func() { errs <- host.AwaitWake(ctx, []uint64{0}) }()
	for range 2 {
		if err := <-errs; err == nil {
			t.Fatal("a listener was woken by another listener")
		}
	}
}

// Each side's wake reaches the other, on the generation both are at only.
func TestWakeReachesThePeer(t *testing.T) {
	f := newLinkFixture(t)
	caller := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Caller: &f.callerAuth}
	host := tunnel.RelayRecovery{Ticket: f.tk, Mux: f.mux, Host: &f.hostAuth}
	run := func(name string, wake, await tunnel.RelayRecovery, wakeGen, awaitGen uint64, want bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		go func() { _ = wake.WakePeer(ctx, []uint64{wakeGen}) }()
		if got := await.AwaitWake(ctx, []uint64{awaitGen}) == nil; got != want {
			t.Errorf("%s: woken = %t, want %t", name, got, want)
		}
	}
	run("caller wakes host", caller, host, 3, 3, true)
	run("host wakes caller", host, caller, 4, 4, true)
	run("another generation", caller, host, 5, 6, false)
}

// Another address that comes or goes says nothing about the serving carrier,
// which keeps its own: a short stall at that moment is not a loss.
func TestOtherAddressDuringAShortStallKeepsTheCarrier(t *testing.T) {
	own := tunnel.AddressToken(netip.MustParseAddr("127.0.0.1"))
	for _, tc := range []struct{ name, before, after string }{
		{"added", own, own + ",b"},
		{"removed", own + ",b", own},
		{"replaced", own + ".x,b", own + ".x,c"},
		{"own unknown", "a,b", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newLinkFixture(t)
			var digest atomic.Value
			digest.Store(tc.before)
			f.network = func() string { return digest.Load().(string) }
			caller, host := f.pair(t, 10*time.Second, true)
			defer f.firstCaller.HoldLive()()
			defer f.firstHost.HoldLive()()
			time.Sleep(1200 * time.Millisecond) // one answered challenge
			f.stall.Lock()                      // both ways, in order: nothing is dropped
			digest.Store(tc.after)
			time.Sleep(1500 * time.Millisecond)
			f.stall.Unlock()
			time.Sleep(2500 * time.Millisecond)
			if caller.Epoch() != 1 || host.Epoch() != 1 || !hostLive(host) {
				t.Fatalf("epochs %d/%d after a 1.5 s stall, want 1/1", caller.Epoch(), host.Epoch())
			}
			roundTrip(t, caller, host, "still here")
		})
	}
}
