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

func TestScreenEncoderCapForTurnUDP(t *testing.T) {
	// Direct QUIC (direct_lan/direct_p2p) allows 1920/60/8Mbps.
	ms, mf, br, err := clampScreenEncoder(false, 1920, 60, 8_000_000)
	if err != nil {
		t.Fatalf("clampScreenEncoder(direct): %v", err)
	}
	if ms != 1920 || mf != 60 || br != 8_000_000 {
		t.Fatalf("direct cap = (%d,%d,%d), want (1920,60,8000000)", ms, mf, br)
	}

	// turn_udp MUST stay clamped at the relay ceiling (1024/20/1Mbps) even
	// though its wire mode uses 2 native QUIC streams (Mode == "direct").
	lane := &ScreenLane{Mode: screenModeDirect, Path: PathTurnUDP}
	if lane.IsRelay() {
		t.Fatal("turn_udp ScreenLane.IsRelay() should be false (uses 2 QUIC streams)")
	}
	if !lane.UsesRelayEncoderCap() {
		t.Fatal("turn_udp ScreenLane.UsesRelayEncoderCap() must be true")
	}
	ms, mf, br, err = clampScreenEncoder(lane.UsesRelayEncoderCap(), 1920, 60, 8_000_000)
	if err != nil {
		t.Fatalf("clampScreenEncoder(turn_udp): %v", err)
	}
	if ms != 1024 || mf != 20 || br != 1_000_000 {
		t.Fatalf("turn_udp cap = (%d,%d,%d), want (1024,20,1000000)", ms, mf, br)
	}

	// CloseReport preserves PathTurnUDP and strips WSCloseCode for non-relay.
	rep := CloseReport{
		Cause:       CauseCallerReleased,
		Phase:       PhaseActive,
		Path:        PathTurnUDP,
		WSCloseCode: 1000,
	}.Sanitized()
	if rep.Path != PathTurnUDP {
		t.Fatalf("CloseReport.Path = %q, want turn_udp", rep.Path)
	}
	if rep.WSCloseCode != 0 {
		t.Fatalf("CloseReport.WSCloseCode = %d, want 0 for turn_udp", rep.WSCloseCode)
	}
}

func TestSessionCommitRejectsDirectTurnMismatchAndNeverDowngrades(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	p := buildPairedDirectSession(t, HostSessionOptions{RequireCommit: true}, RemoteSessionOptions{})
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
