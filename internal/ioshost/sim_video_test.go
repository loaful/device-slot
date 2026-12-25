package ioshost

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
)

// simVideoSample is what sim-video wrote for three frames of a simulator at a
// tenth of its size, each of them a keyframe.
func simVideoSample(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/sim-video.mp4")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFMP4FramesOfSimVideo(t *testing.T) {
	t.Parallel()
	sample := simVideoSample(t)
	r := newFMP4Reader(io.MultiReader(bytes.NewReader(sample), bytes.NewReader(sample)))
	var pts []uint64
	for i := range 6 {
		f, err := r.next()
		if err != nil {
			t.Fatal(err)
		}
		if f.Width != 120 || f.Height != 262 || !f.Key || !bytes.HasPrefix(f.Data, []byte{0, 0, 0, 1, 0x25, 0xb8}) {
			t.Fatalf("frame %d: %dx%d, key %v, % x", i, f.Width, f.Height, f.Key, f.Data[:6])
		}
		// The parameter sets come with the first frame of each format.
		if sets := bytes.Count(f.Config, []byte{0, 0, 0, 1}); sets != map[bool]int{true: 2}[i%3 == 0] {
			t.Errorf("frame %d has %d parameter sets", i, sets)
		}
		pts = append(pts, f.PTS)
	}
	if pts[0] != 0 || pts[1] != 0x1872*100/9 {
		t.Errorf("times %v", pts)
	}
	if _, err := r.next(); err != io.EOF {
		t.Errorf("at the end: %v", err)
	}

	// A delta frame differs in its flags alone.
	delta := bytes.Clone(sample)
	i := bytes.LastIndex(delta, []byte("trun"))
	copy(delta[i+24:], []byte{1, 1, 0, 0})
	r = newFMP4Reader(bytes.NewReader(delta))
	_, _ = r.next()
	_, _ = r.next()
	if f, err := r.next(); err != nil || f.Key {
		t.Errorf("a delta frame: key %v, %v", f.Key, err)
	}
}

func FuzzFMP4(f *testing.F) {
	b, _ := os.ReadFile("testdata/sim-video.mp4")
	f.Add(b)
	f.Fuzz(func(t *testing.T, b []byte) {
		for r := newFMP4Reader(bytes.NewReader(b)); ; {
			if _, err := r.next(); err != nil {
				return
			}
		}
	})
}

// fakeSimVideo is a source whose sim-video is script, a shell script that finds
// the sample in $SAMPLE and its arguments in args.
func fakeSimVideo(t *testing.T, script string) (s *simVideo, args string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sample"), simVideoSample(t), 0o600); err != nil {
		t.Fatal(err)
	}
	args = filepath.Join(dir, "args")
	path := filepath.Join(dir, "sim-video")
	if err := os.WriteFile(path, fmt.Appendf(nil, "#!/bin/sh\nSAMPLE=%s/sample\necho \"$@\" > %s\n%s\n", dir, args, script), 0o700); err != nil {
		t.Fatal(err)
	}
	return &simVideo{
		path: path, target: ios.Target{IsSimulator: true, UDID: "SIM-1", DeviceSet: "/tmp/ds-sim-test"},
		tracker: ios.NewProcessTracker(), alive: func() bool { return true },
		display: func(context.Context) (int, int, error) { return 1206, 2622, nil },
	}, args
}

func startSim(t *testing.T, s *simVideo, opt screen.EncoderOptions) *simEncoder {
	t.Helper()
	e, err := s.Start(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e.(*simEncoder)
}

func TestSimVideoIsAskedForTheCeilingsAndForKeyframes(t *testing.T) {
	t.Parallel()
	s, args := fakeSimVideo(t, `cat $SAMPLE; while read -r l; do [ "$l" = '{"method":"force_keyframe"}' ] && cat $SAMPLE; done`)
	e := startSim(t, s, screen.EncoderOptions{MaxSize: 1024, MaxFPS: 60, VideoBitRate: 1_000_000})
	for range 3 {
		if _, err := e.Next(); err != nil {
			t.Fatal(err)
		}
	}
	e.KeyFrame()
	if f, err := e.Next(); err != nil || !f.Key {
		t.Fatalf("after a request: %+v, %v", f, err)
	}
	got, _ := os.ReadFile(args)
	if want := "stream --set /tmp/ds-sim-test --udid SIM-1 --transport fmp4 --avg-bitrate 1000000 --key-frame-rate 60 --scale 0.3905\n"; string(got) != want {
		t.Errorf("arguments %q", got)
	}
	startSim(t, s, screen.EncoderOptions{MaxSize: 4096, MaxFPS: 60, VideoBitRate: 1}).Next()
	if got, _ := os.ReadFile(args); strings.Contains(string(got), "--scale") {
		t.Errorf("a display within the ceiling is scaled: %q", got)
	}
}

// Next fails, with what sim-video said last, when it ends, breaks, or is silent
// on a simulator that is gone. A silent one on a live simulator goes on.
func TestSimVideoThatEnds(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		script string
		dead   bool
		want   string
	}{
		"exit":      {script: `cat $SAMPLE; echo no display >&2; exit 3`, want: "no display"},
		"garbage":   {script: `cat $SAMPLE; head -c 4096 /dev/zero | tr '\0' x; sleep 60`, want: "malformed"},
		"simulator": {script: `cat $SAMPLE; sleep 60`, dead: true, want: "the simulator has ended"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _ := fakeSimVideo(t, tc.script)
			var asked atomic.Int32
			s.alive = func() bool { return asked.Add(1) < 2 || !tc.dead }
			e := startSim(t, s, screen.EncoderOptions{MaxFPS: 60})
			for range 3 {
				if _, err := e.Next(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := e.Next(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("the end: %v", err)
			}
		})
	}
	s := &simVideo{}
	var ve *screen.VideoError
	if _, err := s.Start(context.Background(), screen.EncoderOptions{}); !errors.As(err, &ve) || ve.Reason != screen.FallbackVideoMissing {
		t.Errorf("without sim-video: %v", err)
	}
}

// Close, and the end of the lease, end a process that is stopped between two
// frames at once, and a Next that waits.
func TestSimVideoEndsWhileItIsStopped(t *testing.T) {
	t.Parallel()
	for _, abort := range []bool{false, true} {
		s, _ := fakeSimVideo(t, `while :; do cat $SAMPLE; done`)
		e := startSim(t, s, screen.EncoderOptions{MaxFPS: 1})
		for range 2 {
			if _, err := e.Next(); err != nil {
				t.Fatal(err)
			}
		}
		over := make(chan error)
		go func() {
			for {
				if _, err := e.Next(); err != nil {
					over <- err
					return
				}
			}
		}()
		at := time.Now()
		if abort {
			_ = s.tracker.Abort(envelope.CodePreempted)
		} else {
			e.Close()
		}
		if took := time.Since(at); took > 200*time.Millisecond {
			t.Errorf("abort %v: it took %v", abort, took)
		}
		select {
		case <-e.p.Done():
		default:
			t.Errorf("abort %v: sim-video still runs", abort)
		}
		<-over
	}
}

// The pacer lets one frame through in each period however fast they come, does
// not make up for a still time, and a wake is never held back.
func TestPacer(t *testing.T) {
	t.Parallel()
	const every = 40 * time.Millisecond
	sent := make(chan os.Signal, 100)
	p := newPacer(int(time.Second/every), func(s os.Signal) { sent <- s })
	defer p.stop()
	next := func(want syscall.Signal) {
		t.Helper()
		select {
		case s := <-sent:
			if s != want {
				t.Fatalf("%v, want %v", s, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %v", want)
		}
	}
	p.took() // the first is due at once
	at := time.Now()
	for range 5 {
		p.took()
		next(syscall.SIGSTOP)
		next(syscall.SIGCONT)
	}
	if took := time.Since(at); took < 5*every-5*time.Millisecond {
		t.Errorf("5 frames in %v", took)
	}
	time.Sleep(3 * every)
	p.took() // late: the next one may follow at once, and only that one
	if len(sent) != 0 {
		t.Error("a frame after a still time stopped it")
	}
	p.took()
	next(syscall.SIGSTOP)
	p.wake()
	next(syscall.SIGCONT)

	full := newPacer(60, func(s os.Signal) { t.Errorf("%v at full rate", s) })
	full.took()
	full.took()
	full.wake()
	full.stop()
}
