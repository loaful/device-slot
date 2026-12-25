package ioshost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/wda"
)

// feedWDA is a WebDriverAgent whose pictures the test sends.
type feedWDA struct {
	screen.WDA
	pics     chan []byte
	ended    chan struct{} // closed: its stream ends
	settings chan wda.MJPEGSettings
	refuse   int // settings requests that fail first

	mu      sync.Mutex
	reading int
}

func newFeedWDA() *feedWDA {
	return &feedWDA{pics: make(chan []byte), ended: make(chan struct{}), settings: make(chan wda.MJPEGSettings, 8)}
}

func (w *feedWDA) ApplyMJPEGSettings(ctx context.Context, _ string, s wda.MJPEGSettings) error {
	w.settings <- s
	if w.refuse > 0 {
		w.refuse--
		return errors.New("HTTP 500")
	}
	return ctx.Err()
}

func (w *feedWDA) StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error {
	w.mu.Lock()
	w.reading++
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.reading--
		w.mu.Unlock()
	}()
	for {
		select {
		case pic := <-w.pics:
			if !onFrame(wda.JPEGFrame{Data: pic}) {
				return nil
			}
		case <-w.ended:
			return nil
		case <-ctx.Done():
			time.Sleep(30 * time.Millisecond) // who does not wait for it leaves it behind
			return ctx.Err()
		}
	}
}

func (w *feedWDA) readers() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reading
}

// picture is what the fake helper takes for a JPEG of w x h.
func picture(w, h uint16, tag byte) []byte {
	return append(binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint16(nil, w), h), tag)
}

var fakeConfig = []byte{0, 0, 0, 1, 0x67, 0, 0, 0, 1, 0x68}

// TestFakeVideoHelper is the video helper of the other tests, which run it as a
// process of its own: its frames hold the tag of their picture.
func TestFakeVideoHelper(t *testing.T) {
	mode := os.Getenv("FAKE_VIDEO_HELPER")
	if mode == "" {
		t.Skip("only as a process of another test")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	if err := os.WriteFile(os.Getenv("FAKE_VIDEO_HELPER_LOG"), []byte(strconv.Itoa(os.Getpid())+" "+strings.Join(args, " ")), 0o600); err != nil {
		panic(err)
	}
	in, last := bufio.NewReader(os.Stdin), []byte(nil)
	for n := 0; ; n++ {
		head := make([]byte, 5)
		if _, err := io.ReadFull(in, head); err != nil {
			os.Exit(0)
		}
		pic := make([]byte, binary.BigEndian.Uint32(head[1:]))
		_, _ = io.ReadFull(in, pic)
		if mode == "jpeg" { // of jpegOf
			pic = pic[2:]
		}
		switch {
		case mode == "die" && n == 1:
			fmt.Fprintln(os.Stderr, "encode: -12903")
			os.Exit(1)
		case mode == "hang" && n == 1:
			select {}
		case mode == "garbage" && n == 1:
			_, _ = os.Stdout.Write(bytes.Repeat([]byte("garbage "), 100))
			select {}
		case mode == "slow":
			time.Sleep(100 * time.Millisecond)
		case mode == "drop" && n%3 != 2:
			_, _ = os.Stdout.Write(append(make([]byte, 8), pic[:4]...))
			continue
		}
		key := head[0] == 1 || last == nil || !bytes.Equal(last[:4], pic[:4])
		last = pic
		var config []byte
		nal := byte(0x41)
		if key {
			config, nal = fakeConfig, 0x65
		}
		data := []byte{0, 0, 0, 1, nal, pic[4]}
		out := binary.BigEndian.AppendUint32(nil, uint32(len(config)))
		out = binary.BigEndian.AppendUint32(out, uint32(len(data)))
		out = append(append(append(out, pic[:4]...), config...), data...)
		_, _ = os.Stdout.Write(out)
	}
}

type fakeHelper struct{ path, log string }

func newFakeHelper(t *testing.T, mode string) fakeHelper {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h := fakeHelper{filepath.Join(dir, "helper"), filepath.Join(dir, "log")}
	script := fmt.Sprintf("#!/bin/sh\nFAKE_VIDEO_HELPER=%s FAKE_VIDEO_HELPER_LOG='%s' exec '%s' -test.run='^TestFakeVideoHelper$' -- \"$@\"\n", mode, h.log, self)
	if err := os.WriteFile(h.path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return h
}

// started returns the pid of the helper and its arguments.
func (h fakeHelper) started(t *testing.T) (int, string) {
	t.Helper()
	raw, err := os.ReadFile(h.log)
	if err != nil {
		t.Fatal(err)
	}
	pid, args, _ := strings.Cut(string(raw), " ")
	n, err := strconv.Atoi(pid)
	if err != nil {
		t.Fatal(err)
	}
	return n, args
}

func alive(pid int) bool { return unix.Kill(pid, 0) == nil }

var relayOptions = screen.EncoderOptions{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}

type videoTest struct {
	*testing.T
	w      *feedWDA
	helper fakeHelper
	procs  *ios.ProcessTracker
	enc    screen.VideoEncoder
	frames chan screen.EncodedFrame
	over   chan error
}

func startVideoTest(t *testing.T, mode string, opt screen.EncoderOptions) *videoTest {
	t.Helper()
	v := &videoTest{T: t, w: newFeedWDA(), helper: newFakeHelper(t, mode), procs: ios.NewProcessTracker(), frames: make(chan screen.EncodedFrame, 64), over: make(chan error, 1)}
	enc, err := wdaVideo{wda: v.w, sid: "s", helper: v.helper.path, procs: v.procs}.Start(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	v.enc = enc
	t.Cleanup(enc.Close)
	go func() {
		for {
			f, err := enc.Next()
			if err != nil {
				v.over <- err
				return
			}
			v.frames <- f
		}
	}()
	return v
}

func (v *videoTest) send(pic []byte) {
	v.Helper()
	select {
	case v.w.pics <- pic:
	case <-time.After(5 * time.Second):
		v.Fatal("nobody reads WebDriverAgent's pictures")
	}
}

func (v *videoTest) frame(w, h uint32, tag byte, key bool) {
	v.Helper()
	select {
	case f := <-v.frames:
		if f.Width != w || f.Height != h || f.Key != key || key != bytes.Equal(f.Config, fakeConfig) || len(f.Data) != 6 || f.Data[5] != tag || f.PTS == 0 {
			v.Fatalf("frame %+v, want %dx%d of picture %d, key %v", f, w, h, tag, key)
		}
	case err := <-v.over:
		v.Fatalf("the encoder ended: %v", err)
	case <-time.After(10 * time.Second):
		v.Fatalf("no frame of picture %d", tag)
	}
}

func (v *videoTest) noFrame() {
	v.Helper()
	select {
	case f := <-v.frames:
		v.Fatalf("a frame of a still screen: %+v", f)
	case <-time.After(300 * time.Millisecond):
	}
}

// gone fails unless the helper and the reading of pictures are over.
func (v *videoTest) gone() {
	v.Helper()
	if pid, _ := v.helper.started(v.T); alive(pid) {
		v.Errorf("the helper still runs")
	}
	if n := v.w.readers(); n != 0 {
		v.Errorf("%d still read WebDriverAgent's pictures", n)
	}
}

// A picture that changes is a frame, one that WebDriverAgent repeats is none, and
// a keyframe that is asked for comes also while the screen is still.
func TestWDAVideoSendsWhatChanges(t *testing.T) {
	t.Parallel()
	v := startVideoTest(t, "ok", relayOptions)
	v.send(picture(400, 860, 1))
	v.frame(400, 860, 1, true)
	v.send(picture(400, 860, 2))
	v.frame(400, 860, 2, false)
	for range 5 {
		v.send(picture(400, 860, 2))
	}
	v.noFrame()
	v.enc.KeyFrame()
	v.frame(400, 860, 2, true)
	v.noFrame()
	v.send(picture(860, 400, 3)) // turned
	v.frame(860, 400, 3, true)

	if _, args := v.helper.started(t); args != "1000000 20 1024" {
		t.Errorf("the helper got %q", args)
	}
	if s := <-v.w.settings; s.Framerate != 20 || s.ScalingFactor != 33 {
		t.Errorf("WebDriverAgent got %+v", s)
	}
}

func TestWDAVideoAsksForThePicturesOfItsTier(t *testing.T) {
	t.Parallel()
	w := newFeedWDA()
	w.refuse = 1 // one refusal does not cost the lease its H.264
	enc, err := wdaVideo{wda: w, helper: newFakeHelper(t, "ok").path, procs: ios.NewProcessTracker()}.Start(context.Background(), screen.EncoderOptions{MaxSize: 1920, MaxFPS: 60, VideoBitRate: 8_000_000})
	if err != nil {
		t.Fatal(err)
	}
	enc.Close()
	if a, b := <-w.settings, <-w.settings; a != b || a.Framerate != 60 || a.ScalingFactor != 50 {
		t.Errorf("WebDriverAgent got %+v, then %+v", a, b)
	}
}

// A slow helper gets the newest picture next, never one from a queue.
func TestWDAVideoSkipsToTheNewestPicture(t *testing.T) {
	t.Parallel()
	v := startVideoTest(t, "slow", relayOptions)
	v.send(picture(400, 860, 0))
	time.Sleep(20 * time.Millisecond)
	for tag := byte(1); tag <= 30; tag++ {
		v.send(picture(400, 860, tag))
	}
	v.frame(400, 860, 0, true)
	v.frame(400, 860, 30, false)
	v.noFrame()
}

// The encoder drops pictures to keep its bit rate. The last one before the screen
// is still is shown all the same, and so is a keyframe that was asked for.
func TestWDAVideoOwesADroppedPicture(t *testing.T) {
	t.Parallel()
	v := startVideoTest(t, "drop", relayOptions)
	v.send(picture(400, 860, 1))
	v.frame(400, 860, 1, true)
	v.send(picture(400, 860, 2))
	v.frame(400, 860, 2, false)
	v.enc.KeyFrame()
	v.frame(400, 860, 2, true)
	v.noFrame()
}

// An encoder that ends by itself has released everything when Next says so, and
// says why.
func TestWDAVideoEndsByItself(t *testing.T) {
	t.Parallel()
	for mode, want := range map[string]string{
		"die": "encode: -12903", "hang": "no answer within", "garbage": "no record", "ok": "WebDriverAgent's pictures",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			v := startVideoTest(t, mode, relayOptions)
			v.send(picture(400, 860, 1))
			v.frame(400, 860, 1, true)
			if mode == "ok" {
				close(v.w.ended)
			} else {
				v.send(picture(400, 860, 2))
			}
			select {
			case err := <-v.over:
				var ve *screen.VideoError
				if !errors.As(err, &ve) || ve.Reason != screen.FallbackVideoFailed || !strings.Contains(err.Error(), want) {
					t.Errorf("it ended with %v", err)
				}
			case <-time.After(helperAnswer + 5*time.Second):
				t.Fatal("it did not end")
			}
			v.gone()
		})
	}
}

// Close and the end of the lease's processes leave no helper and no reader of
// WebDriverAgent, also while the helper hangs, and end a Next that waits.
func TestWDAVideoCloseLeavesNothing(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"ok", "hang"} {
		for _, abort := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s abort=%v", mode, abort), func(t *testing.T) {
				t.Parallel()
				v := startVideoTest(t, mode, relayOptions)
				v.send(picture(400, 860, 1))
				v.frame(400, 860, 1, true)
				if mode == "hang" {
					v.send(append(picture(400, 860, 2), make([]byte, 1<<20)...)) // more than a pipe holds
					time.Sleep(50 * time.Millisecond)
				}
				at := time.Now()
				if abort {
					_ = v.procs.Abort(envelope.CodePreempted)
				}
				v.enc.Close()
				if took := time.Since(at); took > 500*time.Millisecond {
					t.Errorf("it took %v", took)
				}
				v.gone()
				select {
				case <-v.over:
				case <-time.After(5 * time.Second):
					t.Error("Next still waits")
				}
				v.enc.Close()
				if _, err := v.enc.Next(); err == nil {
					t.Error("a frame after Close")
				}
			})
		}
	}
}

func TestWDAVideoStartFails(t *testing.T) {
	t.Parallel()
	over, cancel := context.WithCancel(context.Background())
	cancel()
	refuses := newFeedWDA()
	refuses.refuse = 2
	for name, tc := range map[string]struct {
		ctx    context.Context
		w      *feedWDA
		helper string
	}{
		"ctx":      {over, newFeedWDA(), newFakeHelper(t, "ok").path},
		"settings": {context.Background(), refuses, newFakeHelper(t, "ok").path},
		"helper":   {context.Background(), newFeedWDA(), filepath.Join(t.TempDir(), "none")},
	} {
		enc, err := wdaVideo{wda: tc.w, helper: tc.helper, procs: ios.NewProcessTracker()}.Start(tc.ctx, relayOptions)
		if enc != nil || err == nil {
			t.Fatalf("%s: started", name)
		}
		var ve *screen.VideoError
		if tc.ctx.Err() == nil && (!errors.As(err, &ve) || ve.Reason != screen.FallbackVideoFailed) {
			t.Errorf("%s: %v", name, err)
		}
		if n := tc.w.readers(); n != 0 {
			t.Errorf("%s: %d still read WebDriverAgent's pictures", name, n)
		}
	}
}
