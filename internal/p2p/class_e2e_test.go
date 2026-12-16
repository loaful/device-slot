package p2p_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// classProvider stamps a path class on every direct attempt, the way a
// governed TURN or direct candidate does (internal/cli, internal/lend).
type classProvider struct {
	inner *p2p.Provider
	class lend.PathClass
}

func (c classProvider) EstablishCaller(ctx context.Context, p lend.DirectAttemptParams) (*lend.DirectResult, error) {
	p.Class = c.class
	return c.inner.EstablishCaller(ctx, p)
}

func (c classProvider) EstablishHost(ctx context.Context, p lend.DirectAttemptParams, ch <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	p.Class = c.class
	return c.inner.EstablishHost(ctx, p, ch)
}

// lanWithTURN is the TURN topology with a public Caller (198.51.100.11)
// and an Owner behind NAT: a direct pair is reachable, and so is the
// owner TURN server.
func lanWithTURN(t *testing.T, turnIP string, turnPort int, secret string) (caller, host *p2p.Provider) {
	t.Helper()
	topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
	startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, secret)
	return makeVNetProvider(topo.callerNet, nil), makeVNetProvider(topo.hostNet, nil)
}

func negotiateWithClass(t *testing.T, callerProv, hostProv *p2p.Provider, class lend.PathClass, turnURI, secret string) (tunnel.PathKind, tunnel.PathKind, error, error) {
	t.Helper()
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type hRes struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hRes, 1)
	go func() {
		hp := lend.HostNegotiateParams{
			Boot: bp.hostBoot, HostPriv: bp.hostPriv, HostEphPriv: bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
			DataDialer:        bp.dataDialer,
			Direct:            classProvider{inner: hostProv, class: class},
			LeaseDL:           bp.leaseDL, CtlDL: bp.ctlDL,
		}
		if turnURI != "" {
			hp.TURNURI = turnURI
			hp.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(secret, now, ttl)
			}
		}
		r, err := lend.NegotiateHostSession(ctx, hp)
		hCh <- hRes{res: r, err: err}
	}()
	cSess, cErr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1,
		Boot:               bp.callerBoot, Secret: bp.callerSecret, DataDialer: bp.dataDialer,
		Direct:        classProvider{inner: callerProv, class: class},
		DirectTimeout: 5 * time.Second,
		LeaseDL:       bp.leaseDL, CtlDL: bp.ctlDL,
	})
	ho := <-hCh
	var cp, hpth tunnel.PathKind
	if cSess != nil {
		cp = cSess.Path()
		_ = cSess.Close()
	}
	if ho.res.Session != nil {
		hpth = ho.res.Session.Path()
		_ = ho.res.Session.Close()
	}
	return cp, hpth, cErr, ho.err
}

// A TURN candidate (v0.9.0 spec §9 order direct -> TURN -> relay) commits
// turn_udp even where a direct pair is reachable; a direct candidate
// commits a direct-tier path with TURN configured (codex S3-4).
func TestPathClassTURNPairsOnlyThroughTheOwnerRelay(t *testing.T) {
	const turnIP, turnPort, secret = "198.51.100.50", 3478, "test-turn-secret-class"
	turnURI := fmt.Sprintf("turn:%s:%d", turnIP, turnPort)
	t.Run("turn", func(t *testing.T) {
		c, h := lanWithTURN(t, turnIP, turnPort, secret)
		cp, hp, cerr, herr := negotiateWithClass(t, c, h, lend.ClassTURN, turnURI, secret)
		if cerr != nil || herr != nil {
			t.Fatalf("negotiate: caller %v host %v", cerr, herr)
		}
		if cp != tunnel.PathTurnUDP || hp != tunnel.PathTurnUDP {
			t.Fatalf("paths = (%q, %q), want turn_udp on both sides", cp, hp)
		}
	})
	t.Run("direct", func(t *testing.T) {
		c, h := lanWithTURN(t, turnIP, turnPort, secret)
		cp, hp, cerr, herr := negotiateWithClass(t, c, h, lend.ClassDirect, turnURI, secret)
		if cerr != nil || herr != nil {
			t.Fatalf("negotiate: caller %v host %v", cerr, herr)
		}
		if cp == tunnel.PathTurnUDP || cp == tunnel.PathRelay || cp != hp {
			t.Fatalf("paths = (%q, %q), want one direct-tier path", cp, hp)
		}
	})
}

// A TURN candidate on an owner without TURN fails at once as a
// reachability failure (turn_unreachable): the Host's round ends and the
// governor prepares the next tier, never a security abort.
func TestPathClassTURNWithoutOwnerTURNFailsFast(t *testing.T) {
	_, h := lanWithTURN(t, "198.51.100.50", 3478, "unused")
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	res, err := h.EstablishHost(ctx, lend.DirectAttemptParams{
		Token:     bp.hostBoot.Token,
		Signaling: bp.hostBoot.Signaling,
		Ticket:    bp.hostBoot.Grant.Ticket,
		Class:     lend.ClassTURN,
	}, make(chan lend.PathCandidates))
	if res != nil && res.Session != nil {
		_ = res.Session.Close()
		t.Fatal("a TURN candidate without owner TURN established a session")
	}
	fb, ok := lend.AsDirectFallbackError(err)
	if !ok || fb.Reason != tunnel.FallbackTURNUnreachable {
		t.Fatalf("err = %v, want a turn_unreachable fallback", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("failed after %v, want at once", d)
	}
}
