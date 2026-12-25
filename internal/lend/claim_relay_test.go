package lend_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
)

// relayClaim runs one claim on both sides, for the relay alone unless ask says
// otherwise. begun holds the transports that were opened beside the Grant.
type relayClaim struct {
	ask    lend.TransportMode
	decide func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error)
}

type relayClaimed struct {
	host, caller       *lend.BootstrapResult
	hostErr, callerErr error
	callerKey          ed25519.PrivateKey
	begun              []lend.Lease
	dropped            bool // the Host let go of what it had made ready
	droppedFirst       bool // before its side decided
	flights            int  // that either side was given beside the Grant
}

func (c relayClaim) run(t *testing.T, ctx context.Context, sec *lend.OfferSecret) relayClaimed {
	t.Helper()
	o, err := lend.ParseClaimURL(mustClaimURL(t, sec))
	if err != nil {
		t.Fatal(err)
	}
	cr, csec, err := lend.NewClaimRequest(o, cmp.Or(c.ask, lend.TransportRelay), false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan lend.Lease, 2)
	var flights atomic.Int32
	open := func(cfg lend.LeaseConfig) (lend.Lease, error) {
		l, err := leasetest.Open(cfg)
		if err == nil {
			opened <- l
		}
		return flown{l, &flights}, err
	}
	var dropped atomic.Bool
	host := lend.ProviderBootstrapOptions{
		HandshakeTimeout: 2 * time.Second, AcceptTimeout: 2 * time.Second,
		OpenRelay: func(string) (lend.LeaseOpener, func()) { return open, func() { dropped.Store(true) } },
	}
	caller := lend.ClaimBootstrapOptions{HandshakeTimeout: 2 * time.Second, DecisionTimeout: 5 * time.Second, Key: csec.CallerPriv, OpenLease: open}
	a, b := bufferedConnPair(t)
	res := relayClaimed{callerKey: csec.CallerPriv}
	decide := func(ctx context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
		res.droppedFirst = dropped.Load()
		return c.decide(ctx, cr)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		res.host, res.hostErr = lend.RunOfferBootstrap(ctx, a, sec, host, decide)
	}()
	res.caller, res.callerErr = lend.RunClaimBootstrap(ctx, b, o, cr, caller)
	if res.callerErr != nil {
		_ = b.Close()
	}
	<-done
	res.dropped, res.flights = dropped.Load(), int(flights.Load())
	close(opened)
	for l := range opened {
		res.begun = append(res.begun, l)
	}
	for _, r := range []*lend.BootstrapResult{res.host, res.caller} {
		if r != nil {
			t.Cleanup(func() { _ = r.Close() })
		}
	}
	return res
}

// flown counts the flights that a lease is given.
type flown struct {
	lend.Lease
	n *atomic.Int32
}

func (l flown) TakeFlight(pkts [][]byte) {
	if len(pkts) > 0 {
		l.n.Add(1)
	}
	l.Lease.TakeFlight(pkts)
}

// Both sides of a claim for the relay alone are in the lease's room before the
// owner's side has decided. Any other claim begins after Accept, and the Host
// keeps no connection to the broker for it. Either way it is one lease that
// carries bytes, under the ticket.
func TestClaimForTheRelayBeginsBesideTheGrant(t *testing.T) {
	for _, tc := range []struct {
		ask   lend.TransportMode
		early int // room sockets before the Grant
	}{
		{lend.TransportRelay, 2},
		{lend.TransportAuto, 0},
	} {
		t.Run(string(tc.ask), func(t *testing.T) {
			b := startRoomBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			sec := newTestOffer(t, b.url, androidInteract)
			var early int32
			res := relayClaim{tc.ask, func(ctx context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
				until := time.Now().Add(100 * time.Millisecond)
				if tc.early > 0 {
					until = time.Now().Add(3 * time.Second)
				}
				for b.rooms.Load() < 2 && time.Now().Before(until) {
					time.Sleep(time.Millisecond)
				}
				early = b.rooms.Load()
				g, _, _, err := lend.BuildSignedClaimGrant(cr, claimSpec(sec, androidInteract))
				return lend.ProviderDecision{Grant: g}, err
			}}.run(t, ctx, sec)
			if res.hostErr != nil || res.callerErr != nil {
				t.Fatalf("host %v, caller %v", res.hostErr, res.callerErr)
			}
			if !bytes.Equal(res.host.Secret, res.caller.Secret) {
				t.Error("the two sides hold different lease secrets")
			}
			if int(early) != tc.early {
				t.Fatalf("%d room sockets before the Grant, want %d", early, tc.early)
			}
			if want := tc.early; res.flights != want {
				t.Errorf("%d first flights beside the Grant, want %d", res.flights, want)
			}
			if ready := tc.early > 0; res.dropped == ready || res.droppedFirst == ready {
				t.Errorf("the Host let go of its connections to the broker: %v, before it decided: %v, want %v", res.dropped, res.droppedFirst, !ready)
			}
			hostCh := negotiate(t, ctx, lend.NegotiateParams{Boot: res.host, Key: sec.OfferPriv, Broker: b.url, Open: leasetest.Open})
			c := <-negotiate(t, ctx, lend.NegotiateParams{Boot: res.caller, Key: res.callerKey, Broker: b.url, Open: leasetest.Open})
			h := <-hostCh
			if c.err != nil || h.err != nil {
				t.Fatalf("caller %v, host %v", c.err, h.err)
			}
			if n := b.rooms.Load(); n != 2 {
				t.Errorf("%d requests for the room, want one of each side", n)
			}
			echo(t, ctx, c.Lease, h.Lease, "over the room")
		})
	}
}

// What began beside a Grant that never came ends with the claim.
func TestARefusedClaimEndsWhatItBegan(t *testing.T) {
	b := startRoomBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := relayClaim{decide: func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error) {
		return lend.ProviderDecision{Deny: true, DenyCode: envelope.CodeCapabilityUnsupported}, nil
	}}.run(t, ctx, newTestOffer(t, b.url, androidInteract))
	if res.hostErr == nil || res.callerErr == nil {
		t.Fatalf("host %v, caller %v, want both refused", res.hostErr, res.callerErr)
	}
	if len(res.begun) != 2 {
		t.Fatalf("%d transports began, want 2", len(res.begun))
	}
	if !res.dropped {
		t.Error("the Host kept its connections to the broker")
	}
	for _, l := range res.begun {
		select {
		case <-l.Done():
		default:
			t.Error("a transport outlived the refused claim")
		}
	}
}

// The lease's host key is the key of the link. A Grant that names another is
// refused, whether the Caller has connected to that key already or not.
func TestAClaimRefusesAnotherHostKey(t *testing.T) {
	for _, ask := range []lend.TransportMode{lend.TransportRelay, lend.TransportAuto} {
		t.Run(string(ask), func(t *testing.T) {
			b := startRoomBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			sec := newTestOffer(t, b.url, androidInteract)
			spec := claimSpec(sec, androidInteract)
			spec.HostKey = nil // a fresh one
			res := relayClaim{ask, grantPicker(t, spec)}.run(t, ctx, sec)
			if got := claimCode(res.callerErr); got != envelope.CodeApprovalBindingFailed {
				t.Fatalf("caller: %v, want approval_binding_failed", res.callerErr)
			}
			if res.hostErr == nil {
				t.Fatal("the host has a lease that its caller refused")
			}
		})
	}
}
