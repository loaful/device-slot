package screen_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/screen"
)

// EnsureReady starts the capture before any viewer connects, with keyframes
// every 4 s on a direct route and every 60 s on the relay, and the Host opens
// the credit window for the round trip of the route it is on: a viewer that
// has credited one frame gets clearly more of them on a slow relay than on a
// fast one, before the 1 s stall eviction.
func TestWarmStartAndCreditWindowFollowTheRoute(t *testing.T) {
	t.Parallel()
	frames := func(routes pairRoutes, delay time.Duration, interval string) int {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		up := screen.StartFakeUpstreamForTest(t, "USB-SCR-OPT")
		pair := startScreenPair(t, pairOpts{routes: routes, up: up, relayDelay: delay})
		if err := pair.proxy.EnsureReady(ctx); err != nil {
			t.Fatalf("EnsureReady: %v", err)
		}
		if n := up.InstanceCountForTest(); n != 1 {
			t.Fatalf("scrcpy instances after EnsureReady = %d, want 1 before any viewer", n)
		}
		if _, _, args, _ := up.LastInstanceInfo(); !strings.Contains(strings.Join(args, " "), "video_codec_options=i-frame-interval:int="+interval) {
			t.Fatalf("scrcpy args = %v, want a keyframe every %s s", args, interval)
		}
		lc, _ := dialGen1(t, pair)
		lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
		recs := lc.waitFor(5*time.Second, "first live frame", func(r []screen.RawRecord) bool { return len(videoAfter(r, -1)) >= 1 })
		lc.send(screen.RecordAck, screen.AckMessage{Seq: videoAfter(recs, -1)[0].Seq, OK: true, StreamGen: "1"})
		up.SetContinuous(5*time.Millisecond, 64) // only now: a cached GOP is not charged
		time.Sleep(800 * time.Millisecond)
		recs, _ = lc.snapshot()
		return len(videoAfter(recs, -1))
	}
	frames(directOnly, 0, "4")
	fast, slow := frames(relayOnly, 0, "60"), frames(relayOnly, 225*time.Millisecond, "60")
	t.Logf("frames with one credited: %d on a fast relay, %d on a slow one", fast, slow)
	if slow < fast+3 {
		t.Fatalf("%d frames on a fast relay and %d on a slow one, want at least 3 more", fast, slow)
	}
}
