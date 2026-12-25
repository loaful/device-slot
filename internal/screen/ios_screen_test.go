package screen_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

var (
	testSPS = []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x1f, 1, 0, 0, 0, 1, 0x68, 0xee}
	turnSPS = []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x1f, 2, 0, 0, 0, 1, 0x68, 0xee}
)

func keyFrame(w, h uint32, sps []byte, tag byte) screen.EncodedFrame {
	return screen.EncodedFrame{Width: w, Height: h, Config: sps, Key: true, Data: []byte{0, 0, 0, 1, 0x65, tag}}
}

func deltaFrame(w, h uint32, tag byte) screen.EncodedFrame {
	return screen.EncodedFrame{Width: w, Height: h, Data: []byte{0, 0, 0, 1, 0x41, tag}}
}

// fakeVideo is an encoder of a 120x200 picture whose frames the test sends.
type fakeVideo struct {
	pairs bool
	fail  error // of Start
	mute  bool  // an encoder sends no first frame

	mu      sync.Mutex
	opts    []screen.EncoderOptions
	running []*fakeEncoder
}

type fakeEncoder struct {
	frames chan screen.EncodedFrame
	broken chan struct{}
	closed chan struct{}
	once   sync.Once
	asked  chan struct{}
}

func (v *fakeVideo) Pairs() bool { return v.pairs }

func (v *fakeVideo) Start(_ context.Context, opt screen.EncoderOptions) (screen.VideoEncoder, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.opts = append(v.opts, opt)
	if v.fail != nil {
		return nil, v.fail
	}
	e := &fakeEncoder{frames: make(chan screen.EncodedFrame, 16), broken: make(chan struct{}), closed: make(chan struct{}), asked: make(chan struct{}, 16)}
	if !v.mute {
		e.frames <- keyFrame(120, 200, testSPS, 1)
	}
	v.running = append(v.running, e)
	return e, nil
}

// encoder waits for encoder number i of the lease.
func (v *fakeVideo) encoder(t *testing.T, i int) *fakeEncoder {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		v.mu.Lock()
		n := len(v.running)
		v.mu.Unlock()
		if n > i {
			return v.running[i]
		}
	}
	t.Fatalf("encoder %d did not start", i)
	return nil
}

func (e *fakeEncoder) Next() (screen.EncodedFrame, error) {
	select {
	case f := <-e.frames:
		return f, nil
	case <-e.broken:
		return screen.EncodedFrame{}, errors.New("the encoder died")
	case <-e.closed:
		return screen.EncodedFrame{}, errors.New("closed")
	}
}

func (e *fakeEncoder) KeyFrame() { e.asked <- struct{}{} }
func (e *fakeEncoder) Close()    { e.once.Do(func() { close(e.closed) }) }

func (e *fakeEncoder) over() bool {
	select {
	case <-e.closed:
		return true
	default:
		return false
	}
}

func newVideoScreen(t *testing.T, src *fakeMJPEGSource, v screen.VideoSource, onFallback func(*screen.VideoError)) *screen.HostScreen {
	t.Helper()
	h, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
		WDA: src, SessionID: "ABCDEF01-2345-6789-ABCD-EF0123456789", Rights: screen.RightsInteract,
		DeviceKind: screen.DeviceKindSimulator, Window: wda.WindowSize{Width: 390, Height: 650},
		Video: v, OnFallback: onFallback,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(envelope.CodePreempted) })
	return h
}

// An iOS screen with an encoder is H.264: a keyframe with its configuration
// first, a new epoch when the device is turned, and the inputs beside it go to
// WebDriverAgent in points of the window. WebDriverAgent takes no pictures.
func TestIOSScreenIsH264WithInputOverWDA(t *testing.T) {
	t.Parallel()
	src, v := newFakeMJPEGSource(390, 650), &fakeVideo{}
	lc := serveMJPEGLane(t, newVideoScreen(t, src, v, nil), tunnel.PathDirectLAN)
	h := lc.hello("1")
	if h.Codec != screen.CodecH264 || h.Fallback != "" || h.Platform != screen.PlatformIOS || h.Width != 120 || h.Height != 200 || len(h.Input) == 0 {
		t.Fatalf("hello: %+v", h)
	}
	lc.stream()
	if _, f := lc.frame(); f.Flags&screen.FlagVideoKeyFrame == 0 || !bytes.Equal(f.AnnexB, append(bytes.Clone(testSPS), 0, 0, 0, 1, 0x65, 1)) {
		t.Fatalf("the picture begins with %+v", f)
	}
	if ack := lc.input(screen.InputMessage{ID: 1, Op: "tap", X: 60, Y: 100, Width: 120, Height: 200, Epoch: h.Epoch, StreamGen: h.StreamGen}); !ack.OK {
		t.Fatalf("tap: %+v", ack)
	}
	src.mu.Lock()
	tap := src.actions[0][0]
	src.mu.Unlock()
	if tap.X != 195 || tap.Y != 325 {
		t.Fatalf("the tap in the middle went to %v,%v", tap.X, tap.Y)
	}

	v.encoder(t, 0).frames <- keyFrame(200, 120, turnSPS, 2)
	gh, f := lc.frame()
	if gh.Width != 200 || gh.Height != 120 || gh.Epoch != h.Epoch+1 || gh.StreamGen != "1" || f.Epoch != gh.Epoch {
		t.Fatalf("after a turn: %+v, frame of epoch %d", gh, f.Epoch)
	}
	if ack := lc.input(screen.InputMessage{ID: 2, Op: "tap", X: 60, Y: 100, Width: 120, Height: 200, Epoch: h.Epoch, StreamGen: "1"}); ack.Code != envelope.CodeSuperseded {
		t.Fatalf("a tap on the picture before the turn: %+v", ack)
	}
	// WebDriverAgent still tells the size from before the turn.
	if ack := lc.input(screen.InputMessage{ID: 3, Op: "tap", X: 100, Y: 60, Width: 200, Height: 120, Epoch: gh.Epoch, StreamGen: "1"}); !ack.OK {
		t.Fatalf("a tap after the turn: %+v", ack)
	}
	src.mu.Lock()
	tap = src.actions[1][0]
	src.mu.Unlock()
	if tap.X != 325 || tap.Y != 195 {
		t.Fatalf("after the turn the tap in the middle went to %v,%v", tap.X, tap.Y)
	}
	_ = lc.end()
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.settings) != 0 {
		t.Fatalf("WebDriverAgent was asked for pictures: %+v", src.settings)
	}
}

// A fresh shot of a still screen is the keyframe that the encoder makes for it,
// and neither the picture nor the inputs beside it begin anew.
func TestIOSFreshShotIsTheKeyframeAskedForIt(t *testing.T) {
	t.Parallel()
	src, v := newFakeMJPEGSource(390, 650), &fakeVideo{}
	lc := serveMJPEGLane(t, newVideoScreen(t, src, v, nil), tunnel.PathDirectLAN)
	h := lc.hello("1")
	lc.stream()
	lc.frame()
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "shot", Fresh: true, Nonce: 7, StreamGen: "1"})
	enc := v.encoder(t, 0)
	select {
	case <-enc.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("no keyframe was asked for")
	}
	enc.frames <- keyFrame(120, 200, testSPS, 9)
	for range 2 { // the shot, and the picture that goes on with the same keyframe
		gh, f := lc.frame()
		if gh.Epoch != h.Epoch || f.AnnexB[len(f.AnnexB)-1] != 9 {
			t.Fatalf("group of epoch %d with % x", gh.Epoch, f.AnnexB)
		}
		if f.Flags&screen.FlagVideoSnapshot != 0 {
			return
		}
	}
	t.Fatal("no shot was sent")
}

// Without H.264 the screen is WebDriverAgent's MJPEG, says why, and tells the
// Host once.
func TestIOSFallsBackToMJPEG(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		v    *fakeVideo
		want string
	}{
		{"missing", &fakeVideo{fail: &screen.VideoError{Reason: screen.FallbackVideoMissing}}, screen.FallbackVideoMissing},
		{"none", nil, screen.FallbackVideoMissing},
		{"start", &fakeVideo{fail: errors.New("exec failed")}, screen.FallbackVideoFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			said := make(chan *screen.VideoError, 4)
			var video screen.VideoSource
			starts := func() int { return 1 }
			if tc.v != nil {
				video, starts = tc.v, func() int { return len(tc.v.opts) }
			}
			host := newVideoScreen(t, newFakeMJPEGSource(390, 650), video, func(e *screen.VideoError) { said <- e })
			for _, gen := range []string{"1", "2"} { // it is not tried again
				lc := serveMJPEGLane(t, host, tunnel.PathDirectLAN)
				if h := lc.hello(gen); h.Codec != screen.CodecMJPEG || h.Fallback != tc.want {
					t.Fatalf("hello: %+v", h)
				}
				lc.stream()
				pic := makeTestJPEG(t, 120, 200, 5)
				host.IngestForTest(wda.JPEGFrame{Data: pic})
				if _, f := lc.frame(); !bytes.Equal(f.AnnexB, pic) {
					t.Fatal("the picture is not WebDriverAgent's")
				}
				_ = lc.end()
			}
			if len(said) != 1 || (<-said).Reason != tc.want || starts() != 1 {
				t.Fatalf("%d starts, %d words to the Host", starts(), len(said))
			}
		})
	}
}

// An encoder that ends is started again once; the second end makes the lease go
// on with MJPEG, on the lane that is open.
func TestIOSEncoderThatEndsTwiceIsGivenUp(t *testing.T) {
	t.Parallel()
	v := &fakeVideo{}
	host := newVideoScreen(t, newFakeMJPEGSource(390, 650), v, nil)
	lc := serveMJPEGLane(t, host, tunnel.PathDirectLAN)
	lc.hello("1")
	lc.stream()
	lc.frame()
	close(v.encoder(t, 0).broken)
	if h := lc.hello("2"); h.Codec != screen.CodecH264 {
		t.Fatalf("after one end: %+v", h)
	}
	if h, _ := lc.frame(); h.StreamGen != "2" {
		t.Fatalf("group of gen %s", h.StreamGen)
	}
	close(v.encoder(t, 1).broken)
	if h := lc.hello("3"); h.Codec != screen.CodecMJPEG || h.Fallback != screen.FallbackVideoFailed {
		t.Fatalf("after two ends: %+v", h)
	}
	pic := makeTestJPEG(t, 120, 200, 5)
	host.IngestForTest(wda.JPEGFrame{Data: pic})
	if h, f := lc.frame(); h.StreamGen != "3" || !bytes.Equal(f.AnnexB, pic) {
		t.Fatalf("group of gen %s", h.StreamGen)
	}
	if _, err := lc.snapshot(); err != nil {
		t.Fatalf("the lane ended: %v", err)
	}
	_ = lc.end()
}

// Close leaves no encoder, also none that has not sent its first frame, and
// starts none afterwards.
func TestIOSCloseLeavesNoEncoder(t *testing.T) {
	t.Parallel()
	for _, mute := range []bool{false, true} {
		v := &fakeVideo{mute: mute}
		host := newVideoScreen(t, newFakeMJPEGSource(390, 650), v, nil)
		lc := serveMJPEGLane(t, host, tunnel.PathDirectLAN)
		enc := v.encoder(t, 0)
		if !mute {
			lc.hello("1")
		}
		at := time.Now()
		host.Close(envelope.CodePreempted)
		if took := time.Since(at); !enc.over() || took > 200*time.Millisecond {
			t.Fatalf("mute %v: Close returned after %v, encoder over: %v", mute, took, enc.over())
		}
		<-lc.served
		if err := <-serveMJPEGLane(t, host, tunnel.PathDirectLAN).served; envelope.As(err).Code != envelope.CodePreempted {
			t.Fatalf("a lane after Close: %v", err)
		}
		if len(v.opts) != 1 {
			t.Fatalf("%d encoders started", len(v.opts))
		}
	}
}

// The picture keeps to the ceilings of its route, and one encoder runs beside
// the other only where the device allows it.
func TestIOSVideoFollowsTheRoute(t *testing.T) {
	t.Parallel()
	for _, pairs := range []bool{false, true} {
		v := &fakeVideo{pairs: pairs}
		lc := serveMJPEGLane(t, newVideoScreen(t, newFakeMJPEGSource(390, 650), v, nil), tunnel.PathRelay)
		lc.hello("1")
		lc.stream()
		lc.frame()
		lc.link.SetPath(tunnel.PathDirectLAN)
		v.encoder(t, 1)
		if h := lc.hello("2"); h.Codec != screen.CodecH264 {
			t.Fatalf("hello: %+v", h)
		}
		statuses := 0
		recs, _ := lc.snapshot()
		statuses = countType(recs, screen.RecordStatus)
		if pairs != (statuses == 0) {
			t.Errorf("pairs %v: %d interruptions", pairs, statuses)
		}
		if a, b := v.opts[0], v.opts[1]; a.MaxFPS != 20 || a.VideoBitRate != 1_000_000 || b.MaxFPS != 60 {
			t.Errorf("options: %+v, then %+v", a, b)
		}
		_ = lc.end()
	}
}

// localScreen serves host the way a screen.sock on the device's own Mac does.
func localScreen(t *testing.T, host *screen.HostScreen) (*screen.LocalLanes, *screen.RemoteProxy) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-ios-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	lanes := screen.NewLocalLanes(host, screen.RightsInteract)
	t.Cleanup(lanes.Close)
	srv, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: lanes, ExplicitSocketPath: filepath.Join(dir, "screen.sock")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.EnsureReady(ctx); err != nil {
		t.Fatal(err)
	}
	return lanes, srv
}

// A local screen.sock stays open when the encoder is given up: a framed watch
// goes on with the JPEGs, a raw H.264 one ends with a reason, and a shot is a
// JPEG from then on. The end of the screen ends the lanes.
func TestIOSLocalScreenGoesOnInMJPEG(t *testing.T) {
	t.Parallel()
	v, src := &fakeVideo{}, newFakeMJPEGSource(390, 650)
	host := newVideoScreen(t, src, v, nil)
	lanes, srv := localScreen(t, host)
	if h := srv.Hello(); h.Codec != screen.CodecH264 || h.Width != 120 {
		t.Fatalf("hello: %+v", h)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	watch := func(raw bool) (io.Reader, chan error) {
		cl, err := screen.Dial(ctx, srv.SocketPath())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cl.Close() })
		r, w := io.Pipe()
		done := make(chan error, 1)
		go func() {
			_, err := cl.Watch(ctx, w, raw, 0)
			_ = w.Close()
			done <- err
		}()
		return r, done
	}
	rawOut, rawDone := watch(true)
	if _, err := io.ReadFull(rawOut, make([]byte, len(testSPS))); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, rawOut) }()
	framed, framedDone := watch(false)
	if rec, err := screen.ReadRawRecord(framed); err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("the framed watch begins with a record of type %#x, %v", rec.Type, err)
	}
	codecs := []string{screen.CodecH264}

	pic := makeTestJPEG(t, 120, 200, 5)
	close(v.encoder(t, 0).broken)
	close(v.encoder(t, 1).broken)
	// WebDriverAgent sends its screenshot at the rate it was asked for, also
	// when nothing has changed.
	still := make(chan struct{})
	defer close(still)
	go func() {
		for {
			select {
			case src.streamCh <- wda.JPEGFrame{Data: pic}:
				time.Sleep(20 * time.Millisecond)
			case <-still:
				return
			}
		}
	}()
	if err := <-rawDone; envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Errorf("the raw watch ended with %v", err)
	}
	for jpeg := false; !jpeg; {
		rec, err := screen.ReadRawRecord(framed)
		if err != nil {
			t.Fatalf("the framed watch ended after %v: %v", codecs, <-framedDone)
		}
		switch rec.Type {
		case screen.RecordHello:
			h, err := screen.DecodeHelloRecord(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			if codecs[len(codecs)-1] != h.Codec {
				codecs = append(codecs, h.Codec)
			}
		case screen.RecordVideo:
			f, err := screen.DecodeVideoRecord(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			jpeg = bytes.Equal(f.AnnexB, pic)
		}
	}
	if len(codecs) != 2 || codecs[1] != screen.CodecMJPEG {
		t.Errorf("the framed watch saw %v", codecs)
	}
	go func() { _, _ = io.Copy(io.Discard, framed) }()
	cl, err := screen.Dial(ctx, srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if h := cl.Hello(); h.Fallback != screen.FallbackVideoFailed {
		t.Errorf("a new client's hello: %+v", h)
	}
	if shot, err := cl.Shot(ctx, false); err != nil || shot.Codec != screen.CodecMJPEG || !bytes.Equal(shot.AnnexB, pic) {
		t.Errorf("shot: %s of %d bytes, %v", shot.Codec, len(shot.AnnexB), err)
	}
	if ack, err := cl.SendInput(ctx, screen.InputMessage{Epoch: cl.Hello().Epoch, Op: "home"}); err != nil || !ack.OK {
		t.Errorf("home: %+v, %v", ack, err)
	}

	host.Close(envelope.CodePreempted)
	select {
	case <-lanes.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the lanes outlived the screen")
	}
}

// A connection that asks for the picture after the device was turned is told of
// the new geometry before the first frame of it, also when its own hello is
// older.
func TestIOSLocalViewerThatJoinsAfterATurn(t *testing.T) {
	t.Parallel()
	v := &fakeVideo{}
	_, srv := localScreen(t, newVideoScreen(t, newFakeMJPEGSource(390, 650), v, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, err := screen.Dial(ctx, srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	late, err := net.Dial("unix", srv.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer late.Close()
	_ = late.SetDeadline(time.Now().Add(10 * time.Second))
	if rec, err := screen.ReadRawRecord(late); err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("record of type %#x, %v", rec.Type, err)
	}
	r, w := io.Pipe()
	defer r.Close()
	go func() { _, _ = first.Watch(ctx, w, false, 0) }()
	enc := v.encoder(t, 0)
	enc.frames <- keyFrame(200, 120, turnSPS, 2)
	go func() { // an encoder makes the keyframes that it is asked for
		for {
			select {
			case <-enc.asked:
				enc.frames <- keyFrame(200, 120, turnSPS, 3)
			case <-enc.closed:
				return
			}
		}
	}()
	for turned := false; !turned; {
		rec, err := screen.ReadRawRecord(r)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Type == screen.RecordHello {
			h, err := screen.DecodeHelloRecord(rec.Body)
			turned = err == nil && h.Width == 200
		}
	}
	go func() { _, _ = io.Copy(io.Discard, r) }()
	if err := screen.WriteJSONRecord(late, screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	for width := uint32(120); ; {
		rec, err := screen.ReadRawRecord(late)
		if err != nil {
			t.Fatal(err)
		}
		switch rec.Type {
		case screen.RecordHello:
			h, err := screen.DecodeHelloRecord(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			width = h.Width
		case screen.RecordVideo:
			if width != 200 {
				t.Fatalf("a frame came to a viewer that knows a picture %d wide", width)
			}
			return
		}
	}
}
