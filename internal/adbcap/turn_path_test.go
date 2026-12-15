package adbcap

import (
	"github.com/loaful/device-slot/internal/tunnel"
	"testing"
)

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
	lane := &tunnel.ScreenLane{Mode: tunnel.ScreenModeDirect, Path: tunnel.PathTurnUDP}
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
	rep := tunnel.CloseReport{
		Cause:       tunnel.CauseCallerReleased,
		Phase:       tunnel.PhaseActive,
		Path:        tunnel.PathTurnUDP,
		WSCloseCode: 1000,
	}.Sanitized()
	if rep.Path != tunnel.PathTurnUDP {
		t.Fatalf("CloseReport.Path = %q, want turn_udp", rep.Path)
	}
	if rep.WSCloseCode != 0 {
		t.Fatalf("CloseReport.WSCloseCode = %d, want 0 for turn_udp", rep.WSCloseCode)
	}
}
