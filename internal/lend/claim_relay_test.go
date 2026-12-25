package lend_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
)

// relayClaim runs one claim for the relay alone on both sides. A side that is
// old does not know ClaimRelayALPN. begun holds the transports that were
// opened beside the Grant.
type relayClaim struct {
	oldHost, oldCaller bool
	decide             func(context.Context, lend.ClaimRequest) (lend.ProviderDecision, error)
}

type relayClaimed struct {
	host, caller       *lend.BootstrapResult
	hostErr, callerErr error
	callerKey          ed25519.PrivateKey
	begun              []lend.Lease
}

func (c relayClaim) run(t *testing.T, ctx context.Context, sec *lend.OfferSecret) relayClaimed {
	t.Helper()
	o, err := lend.ParseClaimURL(mustClaimURL(t, sec))
	if err != nil {
		t.Fatal(err)
	}
	cr, csec, err := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan lend.Lease, 2)
	open := func(cfg lend.LeaseConfig) (lend.Lease, error) {
		l, err := leasetest.Open(cfg)
		if err == nil {
			opened <- l
		}
		return l, err
	}
	host := lend.ProviderBootstrapOptions{HandshakeTimeout: 2 * time.Second, AcceptTimeout: 2 * time.Second}
	if !c.oldHost {
		host.OpenRelay = func(string) (lend.LeaseOpener, func()) { return open, func() {} }
	}
	caller := lend.ClaimBootstrapOptions{HandshakeTimeout: 2 * time.Second, DecisionTimeout: 5 * time.Second, Key: csec.CallerPriv}
	if !c.oldCaller {
		caller.OpenLease = open
	}
	a, b := bufferedConnPair(t)
	res := relayClaimed{callerKey: csec.CallerPriv}
	done := make(chan struct{})
	go func() {
		defer close(done)
		res.host, res.hostErr = lend.RunOfferBootstrap(ctx, a, sec, host, c.decide)
	}()
	res.caller, res.callerErr = lend.RunClaimBootstrap(ctx, b, o, cr, caller)
	if res.callerErr != nil {
		_ = b.Close()
	}
	<-done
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

// Two sides that know ClaimRelayALPN are in the lease's room before the owner's
// side has decided. With an old side the lease begins after Accept, as it
// always did. Either way it is one lease that carries bytes, under the ticket.
func TestClaimForTheRelayBeginsBesideTheGrant(t *testing.T) {
	for _, tc := range []struct {
		name               string
		oldHost, oldCaller bool
		early              int // room sockets before the Grant
	}{
		{"both", false, false, 6},
		{"old host", true, false, 0},
		{"old caller", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := startRoomBroker(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			sec := newTestOffer(t, b.url, androidInteract)
			var (
				early   int32
				hostKey ed25519.PrivateKey
			)
			res := relayClaim{tc.oldHost, tc.oldCaller, func(ctx context.Context, cr lend.ClaimRequest) (lend.ProviderDecision, error) {
				until := time.Now().Add(100 * time.Millisecond)
				if tc.early > 0 {
					until = time.Now().Add(3 * time.Second)
				}
				for b.rooms.Load() < 6 && time.Now().Before(until) {
					time.Sleep(time.Millisecond)
				}
				early = b.rooms.Load()
				spec := claimSpec(androidInteract)
				if !tc.oldHost { // which has a fresh key for each lease
					spec.HostKey = sec.OfferPriv
				}
				g, priv, _, err := lend.BuildSignedClaimGrant(cr, spec)
				hostKey = priv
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
			hostCh := negotiate(t, ctx, lend.NegotiateParams{Boot: res.host, Key: hostKey, Broker: b.url, Open: leasetest.Open})
			c := <-negotiate(t, ctx, lend.NegotiateParams{Boot: res.caller, Key: res.callerKey, Broker: b.url, Open: leasetest.Open})
			h := <-hostCh
			if c.err != nil || h.err != nil {
				t.Fatalf("caller %v, host %v", c.err, h.err)
			}
			if n := b.rooms.Load(); n != 6 {
				t.Errorf("%d requests for the room, want 6", n)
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
	for _, l := range res.begun {
		select {
		case <-l.Done():
		default:
			t.Error("a transport outlived the refused claim")
		}
	}
}

// The Caller made its connections to the key of the link. A Grant that names
// another host key is not the lease it is connected to.
func TestClaimOnTheRelayRefusesAnotherHostKey(t *testing.T) {
	b := startRoomBroker(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := relayClaim{decide: grantPicker(t, claimSpec(androidInteract))}.run(t, ctx, newTestOffer(t, b.url, androidInteract))
	if got := claimCode(res.callerErr); got != envelope.CodeApprovalBindingFailed {
		t.Fatalf("caller: %v, want approval_binding_failed", res.callerErr)
	}
	if res.hostErr == nil {
		t.Fatal("the host has a lease that its caller refused")
	}
}
