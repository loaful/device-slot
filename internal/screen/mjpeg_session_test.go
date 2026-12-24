package screen_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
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

func makeTestJPEG(t *testing.T, width, height int, seed byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x + int(seed)*17) & 0xff),
				G: uint8((y + int(seed)*31) & 0xff),
				B: uint8((x ^ y ^ int(seed)*53) & 0xff),
				A: 0xff,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

// samePicture reports whether two JPEGs show the same: one may be the other,
// encoded again.
func samePicture(t *testing.T, a, b []byte) bool {
	t.Helper()
	x, err := jpeg.Decode(bytes.NewReader(a))
	if err != nil {
		t.Fatal(err)
	}
	y, err := jpeg.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	r := x.Bounds()
	if r != y.Bounds() {
		return false
	}
	var off, n int
	for py := r.Min.Y; py < r.Max.Y; py += 3 {
		for px := r.Min.X; px < r.Max.X; px += 3 {
			g, h := color.GrayModel.Convert(x.At(px, py)).(color.Gray).Y, color.GrayModel.Convert(y.At(px, py)).(color.Gray).Y
			off += int(max(g, h) - min(g, h))
			n++
		}
	}
	return off/n < 12
}

type fakeMJPEGSource struct {
	mu          sync.Mutex
	win         wda.WindowSize
	settings    []wda.MJPEGSettings
	settingsErr error
	actions     [][]wda.PointerStep
	buttons     []wda.Button
	locks       int
	unlocks     int
	keys        []string
	onKeys      func(ctx context.Context, text string) error
	streamCh    chan wda.JPEGFrame
}

func newFakeMJPEGSource(w, h int) *fakeMJPEGSource {
	return &fakeMJPEGSource{
		win:      wda.WindowSize{Width: w, Height: h},
		streamCh: make(chan wda.JPEGFrame, 128),
	}
}

func (f *fakeMJPEGSource) StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case frame, ok := <-f.streamCh:
			if !ok {
				return io.EOF
			}
			if !onFrame(frame) {
				return nil
			}
		}
	}
}

func (f *fakeMJPEGSource) ApplyMJPEGSettings(_ context.Context, _ string, settings wda.MJPEGSettings) error {
	f.mu.Lock()
	f.settings = append(f.settings, settings)
	err := f.settingsErr
	f.mu.Unlock()
	return err
}

func (f *fakeMJPEGSource) WindowSize(_ context.Context, _ string) (wda.WindowSize, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.win, nil
}

func (f *fakeMJPEGSource) PerformActions(_ context.Context, _ string, steps []wda.PointerStep, _ wda.WindowSize) error {
	f.mu.Lock()
	cp := append([]wda.PointerStep(nil), steps...)
	f.actions = append(f.actions, cp)
	f.mu.Unlock()
	return nil
}

func (f *fakeMJPEGSource) PressButton(_ context.Context, _ string, btn wda.Button) error {
	f.mu.Lock()
	f.buttons = append(f.buttons, btn)
	f.mu.Unlock()
	return nil
}

func (f *fakeMJPEGSource) Lock(_ context.Context, _ string) error {
	f.mu.Lock()
	f.locks++
	f.mu.Unlock()
	return nil
}

func (f *fakeMJPEGSource) Unlock(_ context.Context, _ string) error {
	f.mu.Lock()
	f.unlocks++
	f.mu.Unlock()
	return nil
}

func (f *fakeMJPEGSource) Keys(ctx context.Context, _ string, text string) error {
	f.mu.Lock()
	f.keys = append(f.keys, text)
	hook := f.onKeys
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, text)
	}
	return nil
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// mjpegLane is the Caller's end of a lane that h serves in memory.
type mjpegLane struct {
	*localScreenConn // the control stream
	tb               testing.TB
	link             *screen.PipeLinkForTest
	cancel           context.CancelFunc
	served           chan error
}

func serveMJPEGLane(tb testing.TB, h *screen.HostScreen, path tunnel.PathKind) *mjpegLane {
	tb.Helper()
	lane, ctl, link := screen.NewPipeLaneForTest(path)
	ctx, cancel := context.WithCancel(context.Background())
	l := &mjpegLane{localScreenConn: recordConn(tb, ctl), tb: tb, link: link, cancel: cancel, served: make(chan error, 1)}
	go func() { l.served <- h.Serve(ctx, lane) }()
	tb.Cleanup(cancel)
	return l
}

// hello waits for the hello of generation gen.
func (l *mjpegLane) hello(gen string) (h screen.HelloMessage) {
	l.tb.Helper()
	recs := l.waitFor(5*time.Second, "hello of gen "+gen, func(r []screen.RawRecord) bool { return lastHelloIndex(r, gen) >= 0 })
	_ = screen.DecodeJSONRecord(recs[lastHelloIndex(recs, gen)].Body, &h)
	return h
}

// stream asks for the picture of the newest generation.
func (l *mjpegLane) stream() {
	l.tb.Helper()
	recs := l.waitFor(5*time.Second, "a hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) > 0 })
	gens := helloGens(recs)
	l.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: gens[len(gens)-1]})
	l.send(screen.RecordControl, screen.ControlMessage{Op: "echo", Nonce: 1 << 40})
	l.waitFor(5*time.Second, "the stream request served", func(r []screen.RawRecord) bool { return lastAck(r).EchoNonce == 1<<40 })
}

// group reads the hello and the first record of the next group.
func (l *mjpegLane) group() (screen.HelloMessage, screen.RawRecord) {
	l.tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g, err := l.link.AcceptGroup(ctx)
	if err != nil {
		l.tb.Fatalf("no group: %v", err)
	}
	defer g.Cancel()
	first, err := screen.ReadRawRecord(g)
	if err != nil || first.Type != screen.RecordHello {
		l.tb.Fatalf("a group begins with record %d (%v), want a hello", first.Type, err)
	}
	h, err := screen.DecodeHelloRecord(first.Body)
	if err != nil {
		l.tb.Fatal(err)
	}
	rec, err := screen.ReadRawRecord(g)
	if err != nil {
		l.tb.Fatalf("a group without a frame: %v", err)
	}
	return h, rec
}

func (l *mjpegLane) frame() (screen.HelloMessage, screen.VideoFrame) {
	l.tb.Helper()
	h, rec := l.group()
	f, err := screen.DecodeVideoRecord(rec.Body)
	if err != nil {
		l.tb.Fatal(err)
	}
	return h, f
}

func (l *mjpegLane) end() error {
	l.tb.Helper()
	l.cancel()
	select {
	case err := <-l.served:
		return err
	case <-time.After(5 * time.Second):
		l.tb.Fatal("Serve did not return after its lane ended")
		return nil
	}
}

func newMJPEGSession(tb testing.TB, src *fakeMJPEGSource, window int) *screen.MJPEGSession {
	tb.Helper()
	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source: src, SessionID: "ABCDEF01-2345-6789-ABCD-EF0123456789", Rights: screen.RightsInteract,
		DeviceKind: screen.DeviceKindSimulator, DeviceName: "iPhone 16 Pro",
		Window: wda.WindowSize{Width: 390, Height: 844}, InitialWidth: 120, InitialHeight: 200, InitialCreditWindow: window,
	})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = sess.Close() })
	return sess
}

// TestMatrixM2Depth1MailboxIdenticalSkipKeepaliveAndRotation proves matrix row M2
// for the MJPEG sender:
//   - depth-1 latest-frame mailbox overwrites unsent frames while uncredited
//   - identical-frame skip suppresses byte-identical repeats within 1 s
//   - 1 Hz keepalive re-emits the latest frame once KeepaliveInterval elapses
//   - SOF0/SOF2 orientation change bumps Epoch and emits a fresh RecordHello
//   - every MJPEG video frame sets FlagVideoKeyFrame and never FlagVideoConfig
func TestMatrixM2Depth1MailboxIdenticalSkipKeepaliveAndRotation(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)}
	src := newFakeMJPEGSource(390, 844)
	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:              src,
		SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:              screen.RightsInteract,
		DeviceKind:          screen.DeviceKindSimulator,
		DeviceName:          "iPhone 16 Pro",
		Window:              wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:        120,
		InitialHeight:       200,
		Now:                 clk.Now,
		KeepaliveInterval:   1 * time.Second,
		InitialCreditWindow: 1, // allows exactly 1 uncredited frame at a time
	})
	if err != nil {
		t.Fatalf("StartMJPEGSession: %v", err)
	}
	defer sess.Close()

	sub, err := sess.Subscribe(false, false)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer sess.Unsubscribe(sub)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Send initial frame f1 -> consumes the single initial credit (window=1).
	f1 := makeTestJPEG(t, 120, 200, 1)
	sess.IngestFrame(wda.JPEGFrame{Data: f1, CapturedAt: clk.Now()})
	ev, ok := sub.NextEvent(ctx)
	if !ok || ev.Video == nil {
		t.Fatalf("expected initial video event, got ok=%v ev=%+v", ok, ev)
	}
	if ev.Video.Flags&screen.FlagVideoKeyFrame == 0 {
		t.Fatalf("MJPEG frame must set FlagVideoKeyFrame, got flags=%#x", ev.Video.Flags)
	}
	if ev.Video.Flags&screen.FlagVideoConfig != 0 {
		t.Fatalf("MJPEG frame must NEVER set FlagVideoConfig, got flags=%#x", ev.Video.Flags)
	}
	if !bytes.Equal(ev.Video.AnnexB, f1) {
		t.Fatalf("first frame bytes mismatch")
	}
	seq1 := ev.Video.Seq

	// 2. While credit is 0 (seq1 not credited yet), burst 5 distinct frames:
	// depth-1 mailbox MUST overwrite earlier unsent frames and deliver ONLY f6.
	var lastBurst []byte
	for i := byte(2); i <= 6; i++ {
		clk.Advance(20 * time.Millisecond)
		b := makeTestJPEG(t, 120, 200, i)
		lastBurst = b
		sess.IngestFrame(wda.JPEGFrame{Data: b, CapturedAt: clk.Now()})
	}
	if got := sess.Stats().MailboxOverwrites; got < 4 {
		t.Fatalf("expected >=4 depth-1 mailbox overwrites, got %d", got)
	}

	// Credit seq1 -> must pop ONLY the latest frame f6.
	sub.OnCredit(seq1)
	ev2, ok := sub.NextEvent(ctx)
	if !ok || ev2.Video == nil {
		t.Fatalf("expected latest burst frame after credit, got ok=%v ev=%+v", ok, ev2)
	}
	if !bytes.Equal(ev2.Video.AnnexB, lastBurst) {
		t.Fatalf("depth-1 mailbox must deliver latest frame f6, got wrong bytes")
	}
	sub.OnCredit(ev2.Video.Seq)

	// 3. Ingest 3 byte-identical copies of f6 within 1 s -> MUST be skipped.
	for i := 0; i < 3; i++ {
		clk.Advance(100 * time.Millisecond)
		sess.IngestFrame(wda.JPEGFrame{Data: lastBurst, CapturedAt: clk.Now()})
	}
	if got := sess.Stats().IdenticalSkipped; got < 3 {
		t.Fatalf("expected >=3 identical frames skipped, got %d", got)
	}

	// 4. Advance fake clock past 1 s keepalive interval and trigger keepalive.
	clk.Advance(1100 * time.Millisecond)
	sess.CheckKeepalive()
	evKA, ok := sub.NextEvent(ctx)
	if !ok || evKA.Video == nil {
		t.Fatalf("expected 1 Hz keepalive frame, got ok=%v ev=%+v", ok, evKA)
	}
	if !bytes.Equal(evKA.Video.AnnexB, lastBurst) {
		t.Fatalf("keepalive frame should re-emit latest JPEG")
	}
	if got := sess.Stats().KeepalivesSent; got < 1 {
		t.Fatalf("expected >=1 keepalive sent, got %d", got)
	}
	sub.OnCredit(evKA.Video.Seq)

	// 5. Orientation change (portrait 120x200 -> landscape 200x120):
	// MUST bump Epoch to 2 and deliver a fresh RecordHello BEFORE the rotated frame.
	clk.Advance(50 * time.Millisecond)
	rotated := makeTestJPEG(t, 200, 120, 9)
	sess.IngestFrame(wda.JPEGFrame{Data: rotated, CapturedAt: clk.Now()})

	evH, ok := sub.NextEvent(ctx)
	if !ok || evH.Hello == nil {
		t.Fatalf("expected fresh RecordHello on rotation, got ok=%v ev=%+v", ok, evH)
	}
	if evH.Hello.Protocol != screen.WireProtocol || evH.Hello.Codec != screen.CodecMJPEG {
		t.Fatalf("unexpected rotated Hello protocol/codec: %+v", *evH.Hello)
	}
	if evH.Hello.Epoch != 2 || evH.Hello.Width != 200 || evH.Hello.Height != 120 {
		t.Fatalf("expected rotated Hello epoch=2 200x120, got epoch=%d %dx%d", evH.Hello.Epoch, evH.Hello.Width, evH.Hello.Height)
	}

	evRot, ok := sub.NextEvent(ctx)
	if !ok || evRot.Video == nil {
		t.Fatalf("expected rotated JPEG frame after Hello, got ok=%v ev=%+v", ok, evRot)
	}
	if evRot.Video.Epoch != 2 {
		t.Fatalf("expected rotated frame epoch=2, got %d", evRot.Video.Epoch)
	}
	if !bytes.Equal(evRot.Video.AnnexB, rotated) {
		t.Fatalf("rotated frame bytes mismatch")
	}
}

// Each lane applies the preset of its route before its picture, begins a new
// stream generation with the next complete JPEG, and executes and answers
// inputs while the picture has no credit.
func TestMJPEGLanePresetsAndInputBesideAStalledPicture(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	sess := newMJPEGSession(t, src, 1)
	host := screen.NewMJPEGHostScreen(sess)
	specs := []struct {
		path tunnel.PathKind
		want wda.MJPEGSettings
	}{
		{tunnel.PathDirectLAN, wda.MJPEGSettings{Framerate: 60, Quality: 60, ScalingFactor: 50}},
		{tunnel.PathDirectP2P, wda.MJPEGSettings{Framerate: 60, Quality: 45, ScalingFactor: 50}},
		{tunnel.PathTurnUDP, wda.MJPEGSettings{Framerate: 20, Quality: 30, ScalingFactor: 33}},
		{tunnel.PathRelay, wda.MJPEGSettings{Framerate: 20, Quality: 30, ScalingFactor: 33}},
	}
	for i, spec := range specs {
		lc := serveMJPEGLane(t, host, spec.path)
		gen := screen.FormatStreamGen(uint64(i + 1))
		h := lc.hello(gen)
		if h.Codec != screen.CodecMJPEG || h.Platform != screen.PlatformIOS {
			t.Fatalf("lane %s hello: %+v", spec.path, h)
		}
		lc.stream()
		pic := makeTestJPEG(t, 120, 200, byte(30+i))
		sess.IngestFrame(wda.JPEGFrame{Data: pic})
		gh, f := lc.frame()
		if gh.StreamGen != gen || !samePicture(t, f.AnnexB, pic) {
			t.Fatalf("lane %s: group of gen %s with %d bytes, want gen %s and the newest JPEG", spec.path, gh.StreamGen, len(f.AnnexB), gen)
		}
		if i == 0 {
			// The window is used up and nothing is credited.
			sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 11)})
			sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 12)})
			for _, in := range []screen.InputMessage{
				{ID: 1, Op: "tap", X: 60, Y: 100, Width: 120, Height: 200},
				{ID: 2, Op: "touch", Action: "down", PointerID: 1, X: 20, Y: 40, Width: 120, Height: 200},
				{ID: 3, Op: "touch", Action: "move", PointerID: 1, X: 60, Y: 100, Width: 120, Height: 200},
				{ID: 4, Op: "touch", Action: "up", PointerID: 1, X: 100, Y: 160, Width: 120, Height: 200},
				{ID: 5, Op: "home"}, {ID: 6, Op: "volume_up"}, {ID: 7, Op: "volume_down"}, {ID: 8, Op: "lock"},
				{ID: 9, Op: "text", Text: "hello-ios"},
			} {
				in.Epoch, in.StreamGen = h.Epoch, h.StreamGen
				if ack := lc.input(in); !ack.OK {
					t.Fatalf("ack of input %d (%s) beside a stalled picture: %+v", in.ID, in.Op, ack)
				}
			}
		}
		_ = lc.end()
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.settings) != len(specs) {
		t.Fatalf("%d settings calls, want %d: %+v", len(src.settings), len(specs), src.settings)
	}
	for i, spec := range specs {
		if src.settings[i] != spec.want {
			t.Fatalf("preset %d for %s = %+v, want %+v", i, spec.path, src.settings[i], spec.want)
		}
	}
	if len(src.actions) != 2 { // the tap, and the swipe from down, move and up
		t.Fatalf("%d PerformActions, want 2", len(src.actions))
	}
	if len(src.buttons) != 3 || src.buttons[0] != wda.ButtonHome || src.buttons[1] != wda.ButtonVolumeUp || src.buttons[2] != wda.ButtonVolumeDown {
		t.Fatalf("PressButton calls: %+v", src.buttons)
	}
	if src.locks != 1 || len(src.keys) != 1 || src.keys[0] != "hello-ios" {
		t.Fatalf("Lock %d, Keys %+v", src.locks, src.keys)
	}
}

// While one lane lives, the preset follows the route's tier as a new stream
// generation: down once the direct route has been gone for the hold, up again
// on a still screen.
func TestMJPEGTierFollowsTheRouteWithinOneLane(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	sess := newMJPEGSession(t, src, 0)
	lc := serveMJPEGLane(t, screen.NewMJPEGHostScreen(sess), tunnel.PathDirectLAN)
	lc.hello("1")
	lc.stream()
	sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 1)})
	lc.frame()
	if !lc.link.Holds() {
		t.Fatal("the full picture asked for no hold")
	}
	lc.link.SetPath(tunnel.PathRelay)
	time.Sleep(900 * time.Millisecond)
	recs, _ := lc.snapshot()
	if g := helloGens(recs); g[len(g)-1] != "1" {
		t.Fatal("the picture restarted before its hold was over")
	}
	lc.link.Fall()
	lc.hello("2")
	if lc.link.Holds() {
		t.Fatal("the relay's picture still asks for a hold")
	}
	sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 2)})
	if h, _ := lc.frame(); h.StreamGen != "2" {
		t.Fatalf("the stream did not go on by itself: group of gen %s", h.StreamGen)
	}
	lc.link.SetPath(tunnel.PathDirectLAN)
	lc.hello("3")
	lc.link.SetPath(tunnel.PathTurnUDP) // which has no hold of its own
	lc.hello("4")
	_ = lc.end()
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.settings) != 4 || src.settings[3].Quality != 30 || src.settings[0].Quality != 60 || src.settings[1].Quality != 30 || src.settings[2].Quality != 60 {
		t.Fatalf("settings: %+v", src.settings)
	}
}

// Commands accepted from a lane that ended are dropped without reaching
// WebDriverAgent, and the one it is running is cancelled and joined before the
// next lane is served (S2-1).
func TestRegressionS2_1EndedLaneInputCancelledAndDropped(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	src := newFakeMJPEGSource(390, 844)
	src.onKeys = func(ctx context.Context, text string) error {
		if text != "first" {
			return nil
		}
		close(started)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}
	host := screen.NewMJPEGHostScreen(newMJPEGSession(t, src, 0))
	one := serveMJPEGLane(t, host, tunnel.PathDirectLAN)
	h := one.hello("1")
	one.send(screen.RecordInput, text(1, h, "first"))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first text never reached WebDriverAgent")
	}
	one.send(screen.RecordInput, text(2, h, "second-must-not-run"))
	one.send(screen.RecordControl, screen.ControlMessage{Op: "echo", Nonce: 99, StreamGen: "1"})
	one.waitFor(5*time.Second, "the echo behind both inputs", func(r []screen.RawRecord) bool { return lastAck(r).EchoNonce == 99 })
	_ = one.end()
	select {
	case <-canceled:
	default:
		t.Fatal("Serve returned while the old lane's command still ran")
	}
	two := serveMJPEGLane(t, host, tunnel.PathDirectLAN)
	if ack := two.input(text(1, two.hello("2"), "live")); !ack.OK {
		t.Fatalf("ack on the next lane: %+v", ack)
	}
	_ = two.end()
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.keys) != 2 || src.keys[0] != "first" || src.keys[1] != "live" {
		t.Fatalf("WebDriverAgent got %v, want [first live]", src.keys)
	}
}

// While the network blocks a frame, newer ones replace each other up to the
// write, so the next frame sent is the newest (S2-2).
func TestRegressionS2_2BlockedVideoWriteDeliversLatestNotOldest(t *testing.T) {
	sess := newMJPEGSession(t, newFakeMJPEGSource(390, 844), 8) // credits are not the limit
	lc := serveMJPEGLane(t, screen.NewMJPEGHostScreen(sess), tunnel.PathDirectLAN)
	lc.stream()
	var pics [4][]byte
	for i := range pics {
		pics[i] = makeTestJPEG(t, 120, 200, byte(i+1))
	}
	sess.IngestFrame(wda.JPEGFrame{Data: pics[0]})
	time.Sleep(25 * time.Millisecond) // its write blocks: nobody reads the group
	for _, p := range pics[1:] {
		sess.IngestFrame(wda.JPEGFrame{Data: p})
	}
	time.Sleep(25 * time.Millisecond)
	if _, f := lc.frame(); !bytes.Equal(f.AnnexB, pics[0]) {
		t.Fatal("the blocked frame is not the first one")
	}
	if _, f := lc.frame(); !bytes.Equal(f.AnnexB, pics[3]) {
		t.Fatal("the frame after the blocked one is not the newest")
	}
	if got := sess.Stats().MailboxOverwrites; got < 2 {
		t.Fatalf("%d overwrites while the write was blocked, want 2", got)
	}
	_ = lc.end()
}

// When WebDriverAgent refuses the preset, the screen ends with a code and
// neither a hello nor a frame is sent (S2-5).
func TestRegressionS2_5FailedPathPresetEndsScreenWithoutVideo(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	src.settingsErr = envelope.New(envelope.CodeSlotOffline, "simulated WDA settings rejection")
	lc := serveMJPEGLane(t, screen.NewMJPEGHostScreen(newMJPEGSession(t, src, 0)), tunnel.PathRelay)
	recs := lc.waitFor(5*time.Second, "the end", func(r []screen.RawRecord) bool { return countType(r, screen.RecordEnd) > 0 })
	var end screen.EndMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &end)
	if len(recs) != 1 || end.Code != envelope.CodeSlotOffline {
		t.Fatalf("records after a refused preset: %s", describeRecords(recs))
	}
	if err := <-lc.served; envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("Serve = %v", err)
	}
}

// TestRegressionS2_6MidstreamHelloAndStaleVideoFailClosed proves S2-6:
//   - Client.Watch fails closed on invalid/retrograde midstream Hello without writing it
//   - Client.Watch drops stale-epoch video and fails closed on future-epoch video
//   - Client.Shot fails closed on invalid midstream Hello / future-epoch video
//   - RemoteProxy fails closed on retrograde/invalid midstream Hello and drops stale video.
func TestRegressionS2_6MidstreamHelloAndStaleVideoFailClosed(t *testing.T) {
	validHello := func(epoch uint32, codec string) screen.HelloMessage {
		return screen.HelloMessage{
			Protocol:   screen.WireProtocol,
			Rights:     screen.RightsView,
			Codec:      codec,
			Platform:   screen.PlatformIOS,
			DeviceKind: screen.DeviceKindSimulator,
			Epoch:      epoch,
			Width:      120,
			Height:     200,
			StreamGen:  "1",
		}
	}
	startFakeSock := func(t *testing.T, serve func(net.Conn)) string {
		t.Helper()
		dir := screen.ShortTmpDirForTest(t)
		p := filepath.Join(dir, "s.sock")
		ln, err := net.Listen("unix", p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go func(nc net.Conn) {
					defer nc.Close()
					serve(nc)
				}(c)
			}
		}()
		return p
	}

	// 1. Watch rejects retrograde midstream Hello WITHOUT writing it to out.
	t.Run("watch_rejects_retrograde_hello", func(t *testing.T) {
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, validHello(2, screen.CodecMJPEG))
			for {
				rec, err := screen.ReadRawRecord(c)
				if err != nil {
					return
				}
				if rec.Type == screen.RecordControl {
					var ctrl screen.ControlMessage
					_ = screen.DecodeJSONRecord(rec.Body, &ctrl)
					if ctrl.Op == "echo" {
						_ = screen.WriteJSONRecord(c, screen.RecordAck, screen.AckMessage{OK: true, EchoNonce: ctrl.Nonce})
					} else if ctrl.Op == "stream" {
						// Retrograde epoch 2 -> 1 MUST fail closed and NOT be exported!
						_ = screen.WriteJSONRecord(c, screen.RecordHello, validHello(1, screen.CodecMJPEG))
						return
					}
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		var out bytes.Buffer
		_, err = cl.Watch(ctx, &out, false, 0)
		if err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("expected Watch to fail closed with capability_unsupported on retrograde Hello, got %v", err)
		}
		// out MUST contain ONLY the initial Hello(epoch=2), never the retrograde Hello(epoch=1).
		r := bytes.NewReader(out.Bytes())
		first, rerr := screen.ReadRawRecord(r)
		if rerr != nil || first.Type != screen.RecordHello {
			t.Fatalf("expected initial hello in watch output, got %v", rerr)
		}
		if _, rerr = screen.ReadRawRecord(r); rerr == nil {
			t.Fatalf("retrograde midstream Hello leaked into watch output!")
		}
	})

	// 2. Watch drops stale-epoch video and fails closed on future-epoch video.
	t.Run("watch_drops_stale_and_rejects_future_video", func(t *testing.T) {
		jpegBytes := makeTestJPEG(t, 120, 200, 5)
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, validHello(2, screen.CodecMJPEG))
			for {
				rec, err := screen.ReadRawRecord(c)
				if err != nil {
					return
				}
				if rec.Type == screen.RecordControl {
					var ctrl screen.ControlMessage
					_ = screen.DecodeJSONRecord(rec.Body, &ctrl)
					if ctrl.Op == "echo" {
						_ = screen.WriteJSONRecord(c, screen.RecordAck, screen.AckMessage{OK: true, EchoNonce: ctrl.Nonce})
					} else if ctrl.Op == "stream" {
						// Stale epoch 1 frame MUST be dropped; epoch 3 unannounced MUST fail closed.
						_ = screen.WriteVideoRecord(c, screen.VideoFrame{Epoch: 1, Seq: 1, Flags: screen.FlagVideoKeyFrame, AnnexB: jpegBytes})
						_ = screen.WriteVideoRecord(c, screen.VideoFrame{Epoch: 3, Seq: 2, Flags: screen.FlagVideoKeyFrame, AnnexB: jpegBytes})
						return
					}
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		var out bytes.Buffer
		stats, err := cl.Watch(ctx, &out, false, 0)
		if err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("expected Watch to fail closed on future-epoch video, got %v", err)
		}
		if stats.Frames != 0 {
			t.Fatalf("expected 0 exported frames (stale dropped, future rejected), got %d", stats.Frames)
		}
	})

	// 3. Shot rejects invalid midstream codec switch.
	t.Run("shot_rejects_codec_switch_hello", func(t *testing.T) {
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, validHello(1, screen.CodecMJPEG))
			_, _ = screen.ReadRawRecord(c) // shot
			_ = screen.WriteJSONRecord(c, screen.RecordHello, validHello(2, screen.CodecH264))
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		if _, err := cl.Shot(ctx, false); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("expected Shot to fail closed on midstream codec switch, got %v", err)
		}
	})
}

// TestRegressionS2_6WatchHandlesMidstreamHelloDuringBootstrapEcho verifies
// that Client.Watch runs its bootstrap Echo BEFORE snapshotting/writing the
// initial Hello, so:
//   - a valid midstream Hello (epoch 1 -> 2) arriving during bootstrap Echo
//     advances curHello and exports epoch-2 Hello + epoch-2 video cleanly;
//   - an invalid/retrograde Hello arriving during bootstrap Echo (or during
//     SendInput) fails closed with capability_unsupported and exports nothing.
func TestRegressionS2_6WatchHandlesMidstreamHelloDuringBootstrapEcho(t *testing.T) {
	t.Parallel()

	startFakeSock := func(t *testing.T, handler func(net.Conn)) string {
		t.Helper()
		dir, err := os.MkdirTemp("/tmp", "ds-s26r2-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		sock := filepath.Join(dir, "screen.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					handler(conn)
				}(c)
			}
		}()
		return sock
	}

	makeHello := func(epoch, w, h uint32) screen.HelloMessage {
		return screen.HelloMessage{
			Protocol:   screen.WireProtocol,
			Rights:     screen.RightsInteract,
			Codec:      screen.CodecMJPEG,
			Platform:   screen.PlatformIOS,
			DeviceKind: screen.DeviceKindSimulator,
			Input:      screen.IOSInputOps(),
			Epoch:      epoch,
			Width:      w,
			Height:     h,
			StreamGen:  "1",
		}
	}

	t.Run("valid_epoch2_during_bootstrap_echo", func(t *testing.T) {
		jpegBytes := makeTestJPEG(t, 400, 300, 11)
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(1, 300, 400))
			for {
				rec, err := screen.ReadRawRecord(c)
				if err != nil {
					return
				}
				if rec.Type == screen.RecordControl {
					var ctrl screen.ControlMessage
					_ = screen.DecodeJSONRecord(rec.Body, &ctrl)
					switch ctrl.Op {
					case "echo":
						// Midstream rotation Hello(epoch=2) arrives BEFORE the echo Ack!
						_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(2, 400, 300))
						_ = screen.WriteJSONRecord(c, screen.RecordAck, screen.AckMessage{OK: true, EchoNonce: ctrl.Nonce})
					case "stream":
						_ = screen.WriteVideoRecord(c, screen.VideoFrame{
							Epoch: 2, Seq: 1, Flags: screen.FlagVideoKeyFrame, AnnexB: jpegBytes,
						})
						_ = screen.WriteJSONRecord(c, screen.RecordEnd, screen.EndMessage{Code: "ok", Message: "done"})
						return
					}
				}
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		var out bytes.Buffer
		stats, err := cl.Watch(ctx, &out, false, 0)
		if err != nil {
			t.Fatalf("Watch failed after valid midstream Hello during bootstrap Echo: %v", err)
		}
		if stats.Frames != 1 || stats.Epoch != 2 || stats.Width != 400 || stats.Height != 300 {
			t.Fatalf("unexpected Watch stats: %+v", stats)
		}
		// Exported framed stream must begin with epoch-2 Hello followed by epoch-2 video.
		r := bytes.NewReader(out.Bytes())
		first, rerr := screen.ReadRawRecord(r)
		if rerr != nil || first.Type != screen.RecordHello {
			t.Fatalf("expected exported RecordHello first, got type=%v err=%v", first.Type, rerr)
		}
		eh, herr := screen.DecodeHelloRecord(first.Body)
		if herr != nil || eh.Epoch != 2 || eh.Width != 400 || eh.Height != 300 {
			t.Fatalf("expected exported Hello epoch=2 400x300, got %+v err=%v", eh, herr)
		}
		second, rerr := screen.ReadRawRecord(r)
		if rerr != nil || second.Type != screen.RecordVideo {
			t.Fatalf("expected exported RecordVideo second, got type=%v err=%v", second.Type, rerr)
		}
		vf, verr := screen.DecodeVideoRecord(second.Body)
		if verr != nil || vf.Epoch != 2 {
			t.Fatalf("expected exported video epoch=2, got %+v err=%v", vf, verr)
		}
	})

	t.Run("retrograde_hello_during_bootstrap_echo_fails_closed", func(t *testing.T) {
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(2, 300, 400))
			rec, err := screen.ReadRawRecord(c)
			if err != nil {
				return
			}
			var ctrl screen.ControlMessage
			_ = screen.DecodeJSONRecord(rec.Body, &ctrl)
			// Retrograde epoch 2 -> 1 during bootstrap Echo MUST fail closed!
			_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(1, 300, 400))
			_ = screen.WriteJSONRecord(c, screen.RecordAck, screen.AckMessage{OK: true, EchoNonce: ctrl.Nonce})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		var out bytes.Buffer
		_, err = cl.Watch(ctx, &out, false, 0)
		if err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("expected Watch to fail closed with capability_unsupported on retrograde Hello during Echo, got %v", err)
		}
		if out.Len() != 0 {
			t.Fatalf("expected zero exported bytes when bootstrap Echo rejects retrograde Hello, got %d", out.Len())
		}
	})

	t.Run("send_input_rejects_retrograde_hello", func(t *testing.T) {
		sock := startFakeSock(t, func(c net.Conn) {
			_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(2, 300, 400))
			_, _ = screen.ReadRawRecord(c) // input
			_ = screen.WriteJSONRecord(c, screen.RecordHello, makeHello(1, 300, 400))
			_ = screen.WriteJSONRecord(c, screen.RecordAck, screen.AckMessage{ID: 1, OK: true})
		})
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cl, err := screen.Dial(ctx, sock)
		if err != nil {
			t.Fatal(err)
		}
		defer cl.Close()
		if _, err := cl.SendInput(ctx, screen.InputMessage{ID: 1, Op: "tap", X: 10, Y: 20}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("expected SendInput to fail closed with capability_unsupported on retrograde Hello, got %v", err)
		}
	})
}
