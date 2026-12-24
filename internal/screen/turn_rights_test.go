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
	if want := (PathDefaults{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}); unknownDef != want || DefaultsForPath(PathSlow) != want {
		t.Fatalf("unknown path = %+v, slow path = %+v, want both %+v", unknownDef, DefaultsForPath(PathSlow), want)
	}

	got, err := ResolveEncoderOptions(PathTurnUDP, EncoderOptions{
		MaxSize:      1920,
		MaxFPS:       60,
		VideoBitRate: 8_000_000,
	})
	if err != nil {
		t.Fatalf("ResolveEncoderOptions(turn_udp): %v", err)
	}
	if got.MaxSize != 1024 || got.MaxFPS != 60 || got.VideoBitRate != 2_000_000 {
		t.Fatalf("ResolveEncoderOptions(turn_udp) = %+v, want clamped to 1024/60/2000000", got)
	}
}

func TestPathAwareIFrameIntervalPreservesDirectAndWidensRelayAndTurn(t *testing.T) {
	enc := EncoderOptions{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}

	// FixedServerArgs / FormatFixedServerArgs / BuildLaunchWrapperCommand preserve direct 4s interval.
	if got := FormatFixedServerArgs("12345678", enc); !containsArg(FixedServerArgs("12345678", enc), "video_codec_options=i-frame-interval:int=4") || got == "" {
		t.Fatalf("FixedServerArgs changed direct contract: %s", got)
	}
	if !containsArg(FixedServerArgsForPath(PathDirect, "12345678", enc), "video_codec_options=i-frame-interval:int=4") {
		t.Fatalf("PathDirect args missing i-frame-interval:int=4: %v", FixedServerArgsForPath(PathDirect, "12345678", enc))
	}
	directCmd, err := BuildLaunchWrapperCommand("/data/local/tmp/ds-screen-1-12345678.jar", "12345678", enc)
	if err != nil || !containsSubstring(directCmd, "video_codec_options=i-frame-interval:int=4") {
		t.Fatalf("BuildLaunchWrapperCommand direct cmd err=%v cmd=%s", err, directCmd)
	}

	// Relay, TURN, and unknown paths widen periodic IDRs to 60s.
	for _, p := range []PathClass{PathRelay, PathTurnUDP, PathSlow, PathClass("unknown_future_tier")} {
		args := FixedServerArgsForPath(p, "12345678", enc)
		if !containsArg(args, "video_codec_options=i-frame-interval:int=60") {
			t.Fatalf("FixedServerArgsForPath(%q) = %v, want i-frame-interval:int=60", p, args)
		}
		cmd, err := BuildLaunchWrapperCommandForPath(p, "/data/local/tmp/ds-screen-1-12345678.jar", "12345678", enc)
		if err != nil || !containsSubstring(cmd, "video_codec_options=i-frame-interval:int=60") {
			t.Fatalf("BuildLaunchWrapperCommandForPath(%q) err=%v cmd=%s", p, err, cmd)
		}
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func containsSubstring(s, sub string) bool {
	return len(sub) <= len(s) && (sub == "" || indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
