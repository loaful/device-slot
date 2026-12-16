package tunnel

import (
	"context"
	"testing"
	"time"
)

func TestCommitPathAgreesTurnUDPThreeTierSymmetry(t *testing.T) {
	cases := []struct {
		local    PathKind
		remote   PathKind
		wantPath PathKind
		wantOK   bool
	}{
		{PathRelay, PathRelay, PathRelay, true},
		{PathRelay, PathTurnUDP, "", false},
		{PathRelay, PathDirectLAN, "", false},
		{PathRelay, PathDirectP2P, "", false},

		{PathTurnUDP, PathTurnUDP, PathTurnUDP, true},
		{PathTurnUDP, PathRelay, "", false},
		{PathTurnUDP, PathDirectLAN, "", false},
		{PathTurnUDP, PathDirectP2P, "", false},

		{PathDirectLAN, PathDirectLAN, PathDirectLAN, true},
		{PathDirectLAN, PathDirectP2P, PathDirectP2P, true},
		{PathDirectLAN, PathTurnUDP, "", false},
		{PathDirectLAN, PathRelay, "", false},

		{PathDirectP2P, PathDirectP2P, PathDirectP2P, true},
		{PathDirectP2P, PathDirectLAN, PathDirectP2P, true},
		{PathDirectP2P, PathTurnUDP, "", false},
		{PathDirectP2P, PathRelay, "", false},
	}
	for _, tc := range cases {
		got, ok := commitPathAgrees(tc.local, tc.remote)
		if ok != tc.wantOK || got != tc.wantPath {
			t.Errorf("commitPathAgrees(%q, %q) = (%q, %v), want (%q, %v)",
				tc.local, tc.remote, got, ok, tc.wantPath, tc.wantOK)
		}
	}
}

func TestSessionCommitRejectsDirectTurnMismatchAndNeverDowngrades(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, pairOpts{RequireCommit: true}, pairOpts{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()

	// Host observes PathTurnUDP while Caller attempts to commit PathDirectP2P:
	// MUST be rejected (no arbitrary direct/turn equivalence).
	p.hs.session.path = PathTurnUDP
	p.rs.session.path = PathDirectP2P

	shortCtx, shortCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	err := p.rs.session.SendCommit(shortCtx, PathDirectP2P, 1)
	shortCancel()
	if err == nil {
		t.Fatal("SendCommit(direct_p2p) unexpectedly succeeded against Host(turn_udp)")
	}
	if _, _, committed := p.hs.session.Committed(); committed {
		t.Fatal("Host(turn_udp) committed mismatched direct_p2p path")
	}

	// Matching PathTurnUDP commits cleanly on both sides.
	p.rs.session.path = PathTurnUDP
	if err := p.rs.session.SendCommit(ctx, PathTurnUDP, 1); err != nil {
		t.Fatalf("SendCommit(turn_udp) failed: %v", err)
	}
	hp, he, hok := p.hs.session.Committed()
	cp, ce, cok := p.rs.session.Committed()
	if !hok || !cok || hp != PathTurnUDP || cp != PathTurnUDP || he != 1 || ce != 1 {
		t.Fatalf("committed = host(%q,%d,%v) caller(%q,%d,%v), want turn_udp/1", hp, he, hok, cp, ce, cok)
	}

	// Conflicting re-commit after commit MUST be rejected and NEVER downgrade.
	shortCtx2, shortCancel2 := context.WithTimeout(ctx, 150*time.Millisecond)
	err = p.rs.session.SendCommit(shortCtx2, PathRelay, 1)
	shortCancel2()
	if err == nil {
		t.Fatal("conflicting re-commit to relay succeeded after turn_udp commit")
	}
	if p.hs.session.Path() != PathTurnUDP || p.rs.session.Path() != PathTurnUDP {
		t.Fatalf("committed path downgraded after conflicting re-commit: host=%q caller=%q", p.hs.session.Path(), p.rs.session.Path())
	}
}

// codex S2-9: the commit identity is (path, base, epoch). A replayed Commit
// with the same epoch but another base is a different commit: the Host
// neither acks it nor confirms on it.
func TestSessionCommitIdentityIncludesBase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := buildPairedDirectSession(t, pairOpts{RequireCommit: true}, pairOpts{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()
	p.hs.session.SetCommitGuard(func(PathKind, uint64, uint64) error { return nil })
	if err := p.rs.session.SendCommitFrom(ctx, PathRelay, 1, 2); err != nil {
		t.Fatalf("SendCommitFrom(base 1, epoch 2): %v", err)
	}
	// The identical replay is acked again (idempotent).
	if err := p.rs.session.SendCommitFrom(ctx, PathRelay, 1, 2); err != nil {
		t.Fatalf("identical replay not acked: %v", err)
	}
	short, shortCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	err := p.rs.session.SendCommitFrom(short, PathRelay, 0, 2)
	shortCancel()
	if err == nil {
		t.Fatal("a Commit(base 0, epoch 2) was acked by a carrier committed at (base 1, epoch 2)")
	}
}

// codex S2-9 (round 3): the Host confirms only the full committed tuple; a
// commit_confirm naming another path never confirms the carrier.
func TestSessionCommitConfirmMatchesTheFullTuple(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p := buildPairedDirectSession(t, pairOpts{RequireCommit: true}, pairOpts{})
	defer func() {
		_ = p.rs.Close()
		_ = p.hs.Close()
	}()
	cs, hs := p.rs.session, p.hs.session
	hs.SetCommitGuard(func(PathKind, uint64, uint64) error { return nil })
	cs.enqueueCtl(CtlMessage{Type: CtlTypeCommit, LeaseID: cs.leaseID, Fence: cs.fence, Path: PathRelay, Epoch: 2, Base: 1})
	if _, _, err := hs.WaitCommit(ctx); err != nil {
		t.Fatalf("host never committed: %v", err)
	}
	cs.enqueueCtl(CtlMessage{Type: CtlTypeCommitConfirm, LeaseID: cs.leaseID, Fence: cs.fence, Path: PathDirectLAN, Epoch: 2, Base: 1})
	select {
	case <-hs.CommitConfirmed():
		t.Fatal("a confirm naming direct_lan confirmed a relay commit")
	case <-time.After(300 * time.Millisecond):
	}
	cs.enqueueCtl(CtlMessage{Type: CtlTypeCommitConfirm, LeaseID: cs.leaseID, Fence: cs.fence, Path: PathRelay, Epoch: 2, Base: 1})
	select {
	case <-hs.CommitConfirmed():
	case <-time.After(2 * time.Second):
		t.Fatal("the matching confirm never confirmed the carrier")
	}
}
