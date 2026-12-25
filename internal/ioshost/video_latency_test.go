package ioshost

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/wda"
)

// stampedWDA says when each of WebDriverAgent's pictures was there.
type stampedWDA struct {
	screen.WDA
	mu   sync.Mutex
	at   []time.Time
	last []byte
}

func (s *stampedWDA) StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error {
	return s.WDA.StreamMJPEG(ctx, func(f wda.JPEGFrame) bool {
		s.mu.Lock()
		if !bytes.Equal(f.Data, s.last) { // one that repeats is not encoded
			s.at, s.last = append(s.at, time.Now()), bytes.Clone(f.Data)
		}
		s.mu.Unlock()
		return onFrame(f)
	})
}

// shown is when the picture of the frame that has just come was there: the newest
// one of those that waited for the encoder when it became free, at before, or else
// the first one after that.
func (s *stampedWDA) shown(before time.Time) (at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for n < len(s.at) && (n == 0 || !s.at[n].After(before)) {
		at = s.at[n]
		n++
	}
	s.at = s.at[n:]
	return at
}

// TestVideoHelperLatency measures how long the video helper takes on the live
// pictures of a simulator, from a JPEG that is there to its H.264, in 5 encoders
// after each other. scripts/record-ios-picture.sh runs it, with the scene of
// tests/ios-picture on the simulator.
func TestVideoHelperLatency(t *testing.T) {
	raw := os.Getenv("DEVICE_SLOT_IOS_LATENCY")
	if raw == "" {
		t.Skip("scripts/record-ios-picture.sh runs this")
	}
	var job struct {
		DeviceSet  string `json:"device_set"`
		UDID       string `json:"udid"`
		StateDir   string `json:"state_dir"`
		Generation string `json:"generation"`
		Out        string `json:"out"`
	}
	if err := json.Unmarshal([]byte(raw), &job); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(job.DeviceSet, "/tmp/") {
		t.Fatalf("device set %q is not a throwaway one", job.DeviceSet)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	xcrun, err := ios.Runner{}.FindXcrun(os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	h, err := startVerifiedWDA(ctx, wdaLaunchParams{
		target: ios.Target{IsSimulator: true, UDID: job.UDID, DeviceSet: job.DeviceSet}, stateDir: job.StateDir, stagingDir: t.TempDir(),
		leaseID: "sl-ios-latency", fence: 1, gate: session.NewGate(nil), cfg: WDAConfig{Generation: job.Generation, BundleID: ios.DefaultWDARunnerBundleID},
		getenv: os.Getenv, xcrunPath: xcrun, lsofPath: ios.DefaultLsofPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = h.Abort(envelope.CodeLeaseExpired)
		_ = h.WaitCleanup()
	}()
	// The start of WebDriverAgent put its own app in front.
	if _, err := (ios.Runner{}).LaunchApp(ctx, nil, xcrun, ios.Target{IsSimulator: true, UDID: job.UDID, DeviceSet: job.DeviceSet}, ios.LaunchOptions{BundleID: "com.loaful.device-slot.scene"}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)

	src, ok := h.Video.(wdaVideo)
	if !ok {
		t.Fatalf("the source is %T: this state has another encoder", h.Video)
	}
	out, err := os.OpenFile(job.Out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ms := func(d time.Duration) float64 { return math.Round(float64(d.Microseconds())/100) / 10 }
	for range 5 {
		w := &stampedWDA{WDA: h.Source}
		src.wda = w
		began := time.Now()
		enc, err := src.Start(ctx, screen.EncoderOptions{MaxSize: 1024, MaxFPS: 60, VideoBitRate: 2_000_000})
		if err != nil {
			t.Fatal(err)
		}
		var run struct {
			Picture string    `json:"picture"`
			Path    string    `json:"path"`
			FirstMS float64   `json:"first_ms"` // from the start of the encoder
			FPS     float64   `json:"fps"`
			Encode  []float64 `json:"encode_ms"`
			Key     []float64 `json:"keyframe_ms"` // from asking for one, in a moving picture
		}
		run.Picture, run.Path = "videotoolbox", "live_latency"
		next := func() screen.EncodedFrame {
			f, err := enc.Next()
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
		next()
		first, before := time.Now(), time.Now()
		run.FirstMS = ms(first.Sub(began))
		w.shown(before)
		for time.Since(first) < 5*time.Second {
			next()
			now := time.Now()
			run.Encode = append(run.Encode, ms(now.Sub(w.shown(before))))
			before = now
		}
		run.FPS = float64(len(run.Encode)) / before.Sub(first).Seconds()
		for range 5 {
			asked := time.Now()
			enc.KeyFrame()
			for !next().Key {
			}
			run.Key = append(run.Key, ms(time.Since(asked)))
			for range 20 {
				next()
			}
		}
		enc.Close()
		b, _ := json.Marshal(run)
		if _, err := out.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
		slices.Sort(run.Encode)
		t.Logf("%d frames, %.1f fps, median %v ms, keyframes %v ms", len(run.Encode), run.FPS, run.Encode[len(run.Encode)/2], run.Key)
	}
}
