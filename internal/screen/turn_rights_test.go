package screen

import "testing"

func TestDefaultsForPathTurnUDPUsesRelayCap(t *testing.T) {
	relayDef := DefaultsForPath(PathRelay)
	turnDef := DefaultsForPath(PathTurnUDP)
	directDef := DefaultsForPath(PathDirect)
	unknownDef := DefaultsForPath(PathClass("unknown_future_tier"))

	if turnDef != relayDef {
		t.Fatalf("DefaultsForPath(turn_udp) = %+v, want relay cap %+v (must not inherit direct %+v)", turnDef, relayDef, directDef)
	}
	if turnDef == directDef {
		t.Fatalf("turn_udp must not inherit direct 8Mbps/60fps cap: %+v", turnDef)
	}
	if unknownDef != relayDef {
		t.Fatalf("unknown path must fail safe to relay cap %+v, got %+v", relayDef, unknownDef)
	}

	got, err := ResolveEncoderOptions(PathTurnUDP, EncoderOptions{
		MaxSize:      1920,
		MaxFPS:       60,
		VideoBitRate: 8_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveEncoderOptions(turn_udp): %v", err)
	}
	if got.MaxSize != 1024 || got.MaxFPS != 20 || got.VideoBitRate != 1_000_000 {
		t.Fatalf("ResolveEncoderOptions(turn_udp) = %+v, want clamped to 1024/20/1000000", got)
	}
}
