package screen

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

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

	got, err := ResolveEncoderOptions(PathTurnUDP, tunnel.ScreenOpenRequest{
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
	for _, p := range []PathClass{PathRelay, PathTurnUDP, PathClass("unknown_future_tier")} {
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

func TestRelaySettingsAskedByTheCaller(t *testing.T) {
	low := EncoderOptions{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}
	high := EncoderOptions{MaxSize: 1024, MaxFPS: 60, VideoBitRate: 2_000_000}
	direct := EncoderOptions{MaxSize: 1920, MaxFPS: 60, VideoBitRate: 8_000_000}
	ask := func(fps, rate int) tunnel.ScreenOpenRequest {
		return tunnel.ScreenOpenRequest{RelayMaxFPS: fps, RelayVideoBitRate: rate}
	}
	for _, tc := range []struct {
		name               string
		ask                tunnel.ScreenOpenRequest
		relay, slow, plain EncoderOptions // plain: on a direct path
	}{
		// The same twice: a relay that falls behind has nothing to step down to.
		{"nothing", ask(0, 0), low, low, direct},
		{"the ceilings", ask(60, 2_000_000), high, low, direct},
		{"more than the ceilings", ask(61, 8_000_000), high, low, direct},
		{"frames alone", ask(60, 0), EncoderOptions{1024, 60, 1_000_000}, low, direct},
		{"bits alone", ask(0, 2_000_000), EncoderOptions{1024, 20, 2_000_000}, low, direct},
		{"less than the default", ask(5, 100_000), EncoderOptions{1024, 5, 100_000}, EncoderOptions{1024, 5, 100_000}, direct},
		{"a lower picture everywhere", tunnel.ScreenOpenRequest{MaxSize: 720, MaxFPS: 30, VideoBitRate: 1_500_000, RelayMaxFPS: 60, RelayVideoBitRate: 2_000_000},
			EncoderOptions{720, 30, 1_500_000}, EncoderOptions{720, 20, 1_000_000}, EncoderOptions{720, 30, 1_500_000}},
	} {
		for path, want := range map[PathClass]EncoderOptions{
			PathRelay: tc.relay, PathTurnUDP: tc.relay, PathSlow: tc.slow, "unknown_future_tier": tc.slow, PathDirect: tc.plain,
		} {
			if got, err := ResolveEncoderOptions(path, tc.ask); err != nil || got != want {
				t.Errorf("%s on %s = %+v, %v, want %+v", tc.name, path, got, err, want)
			}
		}
	}
	for _, bad := range []tunnel.ScreenOpenRequest{ask(-1, 0), ask(0, -1)} {
		if _, err := ResolveEncoderOptions(PathRelay, bad); err == nil {
			t.Errorf("%+v is accepted", bad)
		}
	}
}

// The relay carries more moves only for a picture that shows them.
func TestRelayPacerFollowsThePicture(t *testing.T) {
	for _, tc := range []struct {
		ask tunnel.ScreenOpenRequest
		gap time.Duration
	}{
		{tunnel.ScreenOpenRequest{}, 50 * time.Millisecond},
		{tunnel.ScreenOpenRequest{RelayVideoBitRate: 2_000_000}, 50 * time.Millisecond},
		{tunnel.ScreenOpenRequest{RelayMaxFPS: 20}, 50 * time.Millisecond},
		{tunnel.ScreenOpenRequest{RelayMaxFPS: 60}, 25 * time.Millisecond},
		{tunnel.ScreenOpenRequest{RelayMaxFPS: 60, MaxFPS: 15}, 50 * time.Millisecond},
		{tunnel.ScreenOpenRequest{RelayMaxFPS: -1}, 50 * time.Millisecond},
	} {
		var pc proxyPacer
		now := time.Now()
		pc.follow(tc.ask)
		if first, wait := pc.claim(now, false), pc.claim(now, false); first != 0 || wait != tc.gap {
			t.Errorf("%+v: the second move waits %v, want %v", tc.ask, wait, tc.gap)
		}
	}
}
