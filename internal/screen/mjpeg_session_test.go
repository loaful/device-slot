package screen_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/ioscap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/session"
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

// pipeScreenConn adapts a net.Conn to tunnel.ScreenConn for deterministic lane tests.
type pipeScreenConn struct {
	net.Conn
	rxFrames atomic.Uint64
	rxBytes  atomic.Uint64
}

func (p *pipeScreenConn) Read(b []byte) (int, error) {
	n, err := p.Conn.Read(b)
	if n > 0 {
		p.rxFrames.Add(1)
		p.rxBytes.Add(uint64(n))
	}
	return n, err
}

func (p *pipeScreenConn) WireCostForPayload(n int) (uint64, uint64) { return 1, uint64(n) }
func (p *pipeScreenConn) TxBytes() uint64                           { return 0 }
func (p *pipeScreenConn) RxBytes() uint64                           { return p.rxBytes.Load() }
func (p *pipeScreenConn) TxFrames() uint64                          { return 0 }
func (p *pipeScreenConn) RxFrames() uint64                          { return p.rxFrames.Load() }
func (p *pipeScreenConn) RxWireBytes() uint64                       { return p.rxBytes.Load() }

func newPipeScreenLane(path tunnel.PathKind, gen uint32) (hostLane *tunnel.ScreenLane, callerVideo, callerInput net.Conn) {
	hv, cv := net.Pipe()
	hi, ci := net.Pipe()
	mode := tunnel.ScreenModeDirect
	if path == tunnel.PathRelay {
		mode = tunnel.ScreenModeRelay
	}
	return &tunnel.ScreenLane{
		Video:  &pipeScreenConn{Conn: hv},
		Input:  &pipeScreenConn{Conn: hi},
		Mode:   mode,
		Path:   path,
		Gen:    gen,
		Rights: string(screen.RightsInteract),
	}, cv, ci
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

// TestMatrixM2InputDecoupledPresetsAndCarrierCut proves matrix row M2 over
// ServeMJPEGOverLane:
//   - all 4 path presets (direct_lan 30/60/50, direct_p2p 20/45/50,
//     turn_udp 8/30/33, relay 8/30/33) are pushed via /appium/settings on Commit
//   - inputs execute and ack promptly on lane.Input while lane.Video has 0 credits
//   - carrier-epoch cut clears the mailbox and delivers the next complete JPEG
//     with zero IDR wait and bumped stream_gen
func TestMatrixM2InputDecoupledPresetsAndCarrierCut(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:              src,
		SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:              screen.RightsInteract,
		DeviceKind:          screen.DeviceKindSimulator,
		DeviceName:          "iPhone 16 Pro",
		Window:              wda.WindowSize{Width: 390, Height: 844},
		InitialCreditWindow: 1,
	})
	if err != nil {
		t.Fatalf("StartMJPEGSession: %v", err)
	}
	defer sess.Close()

	// Seed an initial frame before attaching lane 1 so geometry is known (120x200).
	preFrame := makeTestJPEG(t, 120, 200, 10)
	sess.IngestFrame(wda.JPEGFrame{Data: preFrame})

	// Verify path presets across all 4 carrier path classes + input decoupling on lane 1.
	laneSpecs := []struct {
		path tunnel.PathKind
		want wda.MJPEGSettings
	}{
		{tunnel.PathDirectLAN, wda.MJPEGSettings{Framerate: 30, Quality: 60, ScalingFactor: 50}},
		{tunnel.PathDirectP2P, wda.MJPEGSettings{Framerate: 20, Quality: 45, ScalingFactor: 50}},
		{tunnel.PathTurnUDP, wda.MJPEGSettings{Framerate: 8, Quality: 30, ScalingFactor: 33}},
		{tunnel.PathRelay, wda.MJPEGSettings{Framerate: 8, Quality: 30, ScalingFactor: 33}},
	}

	var prevStreamGen string
	for idx, spec := range laneSpecs {
		laneCtx, laneCancel := context.WithCancel(context.Background())
		lane, callerVideo, callerInput := newPipeScreenLane(spec.path, uint32(idx+1))
		done := make(chan struct{})
		go func() {
			defer close(done)
			screen.ServeMJPEGOverLane(laneCtx, sess, lane, nil)
		}()

		// Read initial Hello on callerVideo.
		rec, err := screen.ReadRawRecord(callerVideo)
		if err != nil {
			t.Fatalf("lane %s read Hello: %v", spec.path, err)
		}
		hello, err := screen.DecodeHelloRecord(rec.Body)
		if err != nil {
			t.Fatalf("lane %s decode Hello: %v", spec.path, err)
		}
		if hello.Codec != screen.CodecMJPEG || hello.Platform != screen.PlatformIOS {
			t.Fatalf("lane %s unexpected Hello: %+v", spec.path, hello)
		}
		if prevStreamGen != "" && hello.StreamGen == prevStreamGen {
			t.Fatalf("carrier cut must bump stream_gen, stayed %q", hello.StreamGen)
		}
		prevStreamGen = hello.StreamGen

		// Subscribe to stream.
		if err := screen.WriteJSONRecord(callerInput, screen.RecordControl, screen.ControlMessage{
			Op:        "stream",
			StreamGen: hello.StreamGen,
		}); err != nil {
			t.Fatalf("lane %s write stream ctrl: %v", spec.path, err)
		}

		if idx == 0 {
			// Lane 1 (first attachment): receives preFrame immediately, exhausting window=1.
			vrec, err := screen.ReadRawRecord(callerVideo)
			if err != nil || vrec.Type != screen.RecordVideo {
				t.Fatalf("lane 1 expected initial video frame, err=%v type=%v", err, vrec.Type)
			}
			// DO NOT send any credit! Video is now stalled at credit=0.
			// Burst extra frames into the mailbox so it's full/stalled, and prove
			// inputs still execute and ack promptly on lane.Input!
			sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 11)})
			sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 12)})

			inputs := []screen.InputMessage{
				{ID: 1, Epoch: hello.Epoch, Op: "tap", X: 60, Y: 100, Width: 120, Height: 200, StreamGen: hello.StreamGen},
				{ID: 2, Epoch: hello.Epoch, Op: "touch", Action: "down", PointerID: 1, X: 20, Y: 40, Width: 120, Height: 200, StreamGen: hello.StreamGen},
				{ID: 3, Epoch: hello.Epoch, Op: "touch", Action: "move", PointerID: 1, X: 60, Y: 100, Width: 120, Height: 200, StreamGen: hello.StreamGen},
				{ID: 4, Epoch: hello.Epoch, Op: "touch", Action: "up", PointerID: 1, X: 100, Y: 160, Width: 120, Height: 200, StreamGen: hello.StreamGen},
				{ID: 5, Epoch: hello.Epoch, Op: "home", StreamGen: hello.StreamGen},
				{ID: 6, Epoch: hello.Epoch, Op: "volume_up", StreamGen: hello.StreamGen},
				{ID: 7, Epoch: hello.Epoch, Op: "volume_down", StreamGen: hello.StreamGen},
				{ID: 8, Epoch: hello.Epoch, Op: "lock", StreamGen: hello.StreamGen},
				{ID: 9, Epoch: hello.Epoch, Op: "text", Text: "hello-ios", StreamGen: hello.StreamGen},
			}
			for _, in := range inputs {
				if err := screen.WriteJSONRecord(callerInput, screen.RecordInput, in); err != nil {
					t.Fatalf("write input %d (%s): %v", in.ID, in.Op, err)
				}
				_ = callerInput.SetReadDeadline(time.Now().Add(2 * time.Second))
				arec, err := screen.ReadRawRecord(callerInput)
				if err != nil {
					t.Fatalf("read ack %d (%s) while video stalled: %v", in.ID, in.Op, err)
				}
				var ack screen.AckMessage
				if err := screen.DecodeJSONRecord(arec.Body, &ack); err != nil {
					t.Fatalf("decode ack %d: %v", in.ID, err)
				}
				if !ack.OK || ack.ID != in.ID {
					t.Fatalf("unexpected ack for input %d (%s): %+v", in.ID, in.Op, ack)
				}
			}
			_ = callerInput.SetReadDeadline(time.Time{})
		} else {
			// Carrier-epoch cut (idx > 0): mailbox MUST have been cleared on reattach
			// (no stale pre-cut frame), and the next freshly ingested JPEG MUST arrive
			// immediately with zero IDR wait!
			postCut := makeTestJPEG(t, 120, 200, byte(30+idx))
			// Small yield to ensure startLiveSub registered the subscriber.
			time.Sleep(15 * time.Millisecond)
			sess.IngestFrame(wda.JPEGFrame{Data: postCut})
			_ = callerVideo.SetReadDeadline(time.Now().Add(2 * time.Second))
			vrec, err := screen.ReadRawRecord(callerVideo)
			if err != nil {
				t.Fatalf("lane %s read post-cut video: %v", spec.path, err)
			}
			vf, err := screen.DecodeVideoRecord(vrec.Body)
			if err != nil {
				t.Fatalf("lane %s decode post-cut video: %v", spec.path, err)
			}
			if !bytes.Equal(vf.AnnexB, postCut) {
				t.Fatalf("lane %s reattach delivered stale pre-cut frame instead of next complete JPEG", spec.path)
			}
			_ = callerVideo.SetReadDeadline(time.Time{})
		}

		// Tear down this carrier lane (simulating a carrier cut while MJPEGSession stays alive).
		_ = callerVideo.Close()
		_ = callerInput.Close()
		laneCancel()
		<-done
	}

	// Verify all 4 path presets were applied in exact order via /appium/settings.
	src.mu.Lock()
	defer src.mu.Unlock()
	if len(src.settings) != len(laneSpecs) {
		t.Fatalf("expected %d /appium/settings calls, got %d: %+v", len(laneSpecs), len(src.settings), src.settings)
	}
	for i, spec := range laneSpecs {
		if src.settings[i] != spec.want {
			t.Fatalf("preset[%d] for %s = %+v, want %+v", i, spec.path, src.settings[i], spec.want)
		}
	}
	// Verify decoupled WDA input calls executed while video was stalled on lane 1.
	if len(src.actions) != 2 { // 1 tap + 1 swipe (coalesced down->move->up)
		t.Fatalf("expected 2 PerformActions (tap + swipe), got %d", len(src.actions))
	}
	if len(src.buttons) != 3 || src.buttons[0] != wda.ButtonHome || src.buttons[1] != wda.ButtonVolumeUp || src.buttons[2] != wda.ButtonVolumeDown {
		t.Fatalf("unexpected PressButton sequence: %+v", src.buttons)
	}
	if src.locks != 1 {
		t.Fatalf("expected 1 Lock call, got %d", src.locks)
	}
	if len(src.keys) != 1 || src.keys[0] != "hello-ios" {
		t.Fatalf("unexpected Keys calls: %+v", src.keys)
	}
}

type fakeIOSBackend struct {
	leaseID    string
	fence      uint64
	stagingDir string
	done       chan struct{}
	infoCalls  atomic.Int64
	appsCalls  atomic.Int64
}

func (b *fakeIOSBackend) LeaseID() string       { return b.leaseID }
func (b *fakeIOSBackend) Fence() uint64         { return b.fence }
func (b *fakeIOSBackend) CheckActive() error    { return nil }
func (b *fakeIOSBackend) Done() <-chan struct{} { return b.done }
func (b *fakeIOSBackend) StagingDir() string    { return b.stagingDir }
func (b *fakeIOSBackend) Install(context.Context, string) error {
	return nil
}
func (b *fakeIOSBackend) Uninstall(context.Context, string) error { return nil }
func (b *fakeIOSBackend) Launch(context.Context, ioscap.Request, io.Writer) (int, error) {
	return 123, nil
}
func (b *fakeIOSBackend) Terminate(context.Context, string) error { return nil }
func (b *fakeIOSBackend) Logs(context.Context, ioscap.Request, io.Writer) error {
	return nil
}
func (b *fakeIOSBackend) Screenshot(context.Context) ([]byte, error) { return []byte("png"), nil }
func (b *fakeIOSBackend) Pull(context.Context, string, string, io.Writer) (int64, error) {
	return 0, nil
}
func (b *fakeIOSBackend) Push(context.Context, string, string, io.Reader, int64) (int64, error) {
	return 0, nil
}
func (b *fakeIOSBackend) Info(context.Context) (ioscap.DeviceInfo, error) {
	b.infoCalls.Add(1)
	return ioscap.DeviceInfo{
		Platform:       tunnel.PlatformIOS,
		DeviceKind:     tunnel.DeviceKindSimulator,
		Name:           "iPhone 16 Pro",
		Model:          "iPhone17,1",
		OSVersion:      "iOS 27.0",
		State:          "booted",
		WDAEligibility: "eligible",
		BootPhase:      "ready",
	}, nil
}
func (b *fakeIOSBackend) Apps(context.Context) ([]ioscap.AppInfo, error) {
	b.appsCalls.Add(1)
	return []ioscap.AppInfo{{BundleID: "com.example.demo", Name: "Demo", Version: "1.0", AppType: "User"}}, nil
}

// TestMatrixM3RelayBudgetMathAndExhaustionEndsOnlyScreen proves matrix row M3:
//   - 2 hours of relay MJPEG at 8 fps x 12 KiB fits comfortably inside the
//     per-lease relay ScreenBudget (200,000 frames / 1 GiB)
//   - when ScreenBudget is exhausted on a real relay iOS session (broker +
//     tunnel + ioscap + MJPEGSession + RemoteProxy), ONLY the screen ends with
//     RecordEnd{code: "screen_budget_exhausted"}, CloseReport records
//     ScreenBudgetHit=true, and cap/info + cap/ios remain live and succeed.
func TestMatrixM3RelayBudgetMathAndExhaustionEndsOnlyScreen(t *testing.T) {
	// 1. Exact 2 h relay preset math check (8 fps x 12 KiB).
	const (
		relayFPS         = uint64(8)
		avgJPEGBytes     = uint64(12 * 1024)
		twoHoursSeconds  = uint64(2 * 3600)
		expected2hFrames = relayFPS * twoHoursSeconds
		expected2hBytes  = expected2hFrames * avgJPEGBytes
	)
	if expected2hFrames >= tunnel.DefaultRelayScreenMaxFrames {
		t.Fatalf("2h MJPEG frames %d exceeds relay cap %d", expected2hFrames, tunnel.DefaultRelayScreenMaxFrames)
	}
	if expected2hBytes >= tunnel.DefaultRelayScreenMaxBytes {
		t.Fatalf("2h MJPEG bytes %d exceeds relay cap %d", expected2hBytes, tunnel.DefaultRelayScreenMaxBytes)
	}

	// 2. Full relay broker + tunnel + ioscap + MJPEGSession + RemoteProxy E2E test.
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(c)
		ts.CloseClientConnections()
		ts.Close()
	})
	brokerURL := ts.URL + "/slot"

	now := time.Now().UTC()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "ios m3 budget test", lend.CallerOfferOptions{
		Transport:     lend.TransportRelay,
		STUNDisabled:  true,
		Platform:      tunnel.PlatformIOS,
		Kind:          tunnel.DeviceKindSimulator,
		RequireScreen: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	go func() {
		b, _, berr := offer.ServeBootstrapConnWithSignaling(ctx, c1, func() { _ = c1.Close() })
		cCh <- cRes{boot: b, err: berr}
	}()

	var (
		hostPriv    ed25519.PrivateKey
		hostEphPriv *ecdh.PrivateKey
	)
	inv := sec.Invitation()
	hBoot, hErr := lend.RunProviderBootstrapWithSignaling(ctx, c2, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		oSTUN := false
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Platform:       tunnel.PlatformIOS,
			DeviceKind:     tunnel.DeviceKindSimulator,
			Slot:           "SIM-M3-0001",
			Serial:         "00008110-M3BUDGET0001",
			Executor:       "lend",
			LeaseID:        "sl-iosm3b01",
			Fence:          11,
			Rights:         lend.RightsDebug,
			TTL:            2 * time.Minute,
			IssuedAt:       now,
			OwnerTransport: lend.TransportRelay,
			OwnerSTUN:      &oSTUN,
			WDAEligibility: hostcap.WDAEligible,
		})
		if gerr != nil {
			return lend.ProviderDecision{}, gerr
		}
		hostPriv, hostEphPriv = hp, hep
		return lend.ProviderDecision{Grant: g}, nil
	})
	cr := <-cCh
	if hErr != nil || cr.err != nil {
		t.Fatalf("bootstrap failed: host=%v caller=%v", hErr, cr.err)
	}
	t.Cleanup(func() {
		_ = cr.boot.Signaling.Close()
		_ = hBoot.Signaling.Close()
	})

	tk := cr.boot.Grant.Ticket
	exp := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	dl := tunnel.NewDualDeadline(tk.LeaseID, exp, 2*time.Minute, nil, nil)
	ctlDL := dl.WithGrace(tunnel.DefaultCtlTerminalGrace)
	dataDialer, err := lend.NewLendDataDialer(brokerURL, cr.boot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkFence := func(leaseID string, fence uint64) error {
		if leaseID != tk.LeaseID || fence != tk.Fence {
			return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
		}
		return nil
	}

	var (
		hostRes  lend.HostNegotiateResult
		hostNErr error
		callerTr *tunnel.Session
		callNErr error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		hostRes, hostNErr = lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              hBoot,
			HostPriv:          hostPriv,
			HostEphPriv:       hostEphPriv,
			ExpectedCallerPub: inv.CallerPub,
			DataDialer:        dataDialer,
			LeaseDL:           dl,
			CtlDL:             ctlDL,
			CheckFence:        checkFence,
			CtlCheckFence:     checkFence,
		})
	}()
	go func() {
		defer wg.Done()
		callerTr, callNErr = lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:        cr.boot,
			Secret:      sec,
			DataDialer:  dataDialer,
			LeaseDL:     dl,
			CtlDL:       ctlDL,
			DisableSTUN: true,
		})
	}()
	wg.Wait()
	if hostNErr != nil || callNErr != nil {
		t.Fatalf("negotiate failed: host=%v caller=%v", hostNErr, callNErr)
	}
	hostTr := hostRes.Session
	t.Cleanup(func() {
		_ = callerTr.Close()
		_ = hostTr.Close()
	})

	// Host-side MJPEG session + tight per-lease ScreenBudget (exhausted after a few frames).
	src := newFakeMJPEGSource(390, 844)
	mjpegSess, err := screen.StartMJPEGSession(ctx, screen.MJPEGSessionConfig{
		Source:     src,
		SessionID:  "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:     screen.RightsDebug,
		DeviceKind: screen.DeviceKindSimulator,
		DeviceName: "iPhone 16 Pro",
		Window:     wda.WindowSize{Width: 390, Height: 844},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mjpegSess.Close() })

	backend := &fakeIOSBackend{
		leaseID:    tk.LeaseID,
		fence:      tk.Fence,
		stagingDir: t.TempDir(),
		done:       make(chan struct{}),
	}
	gate := session.NewGate(backend.CheckActive)
	_ = gate.AttachCarrier(func() { _ = hostTr.CloseDataLane() })

	hostAuth := &tunnel.HostAuth{
		Ticket:           tk,
		HostPriv:         hostPriv,
		HostEphPriv:      hostEphPriv,
		CheckFence:       checkFence,
		CheckDeadline:    dl.Check,
		CtlCheckFence:    checkFence,
		CtlCheckDeadline: ctlDL.Check,
		Route:            cr.boot.Grant.DataRouteID,
	}
	callerAuth := &tunnel.CallerAuth{
		ExpectedHostPub:    cr.boot.Grant.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
		CheckDeadline:      dl.Check,
		CtlCheckDeadline:   ctlDL.Check,
		Route:              cr.boot.Grant.DataRouteID,
	}

	budget := ioscap.NewLeaseScreenBudget(25, 64*1024) // small budget to exhaust deterministically
	hostSess := ioscap.ServeHostSession(backend, hostTr, ioscap.HostSessionOptions{
		Gate:          gate,
		Granted:       tk.Grants,
		RequireCommit: true,
		AllowScreen:   true,
		ScreenRights:  tk.Rights,
		RelayScreen:   tunnel.NewRelayScreenAttacher(dataDialer, hostAuth),
		ScreenBudget:  budget,
		ScreenHandler: func(hctx context.Context, lane *tunnel.ScreenLane, b *tunnel.ScreenBudget) error {
			screen.ServeMJPEGOverLane(hctx, mjpegSess, lane, b)
			return nil
		},
	})
	t.Cleanup(func() { _ = hostSess.Close() })

	remoteSess := ioscap.NewRemoteSessionWithOptions(tk, callerTr, ioscap.RemoteSessionOptions{
		RelayScreen: tunnel.NewCallerRelayScreenAttacher(dataDialer, tk, callerAuth),
	})
	t.Cleanup(func() { _ = remoteSess.Close() })

	sockRoot := screen.ShortTmpDirForTest(t)
	proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
		Session:            remoteSess,
		ExplicitSocketPath: filepath.Join(sockRoot, "screen.sock"),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	// Stream frames into MJPEGSession in the background while a viewer watches screen.sock.
	stopFeed := make(chan struct{})
	go func() {
		var seed byte = 1
		for {
			select {
			case <-stopFeed:
				return
			default:
				mjpegSess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 240, 240, seed)})
				seed++
				time.Sleep(15 * time.Millisecond)
			}
		}
	}()
	defer close(stopFeed)

	cl, err := screen.Dial(ctx, proxy.SocketPath())
	if err != nil {
		t.Fatalf("screen.Dial: %v", err)
	}
	defer cl.Close()
	if cl.Hello().Codec != screen.CodecMJPEG || cl.Hello().Platform != screen.PlatformIOS {
		t.Fatalf("unexpected remote Hello: %+v", cl.Hello())
	}

	var sink bytes.Buffer
	_, watchErr := cl.Watch(ctx, &sink, false, 0)
	if watchErr == nil || envelope.As(watchErr).Code != envelope.CodeScreenBudgetExhausted {
		t.Fatalf("expected Watch to end with screen_budget_exhausted, got %v", watchErr)
	}
	if _, _, exhausted := hostSess.ScreenBudget().Used(); !exhausted {
		t.Fatalf("expected host ScreenBudget.Exhausted() == true")
	}

	// Subsequent screen opens MUST fail closed with screen_budget_exhausted.
	if _, err := remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil || envelope.As(err).Code != envelope.CodeScreenBudgetExhausted {
		t.Fatalf("expected OpenScreen after exhaustion to return screen_budget_exhausted, got %v", err)
	}

	// CloseReports reflect ScreenBudgetHit == true on both sides.
	hRep := hostTr.CloseReport()
	cRep := callerTr.CloseReport()
	if !hRep.ScreenBudgetHit || !cRep.ScreenBudgetHit {
		t.Fatalf("expected ScreenBudgetHit=true on both CloseReports, got host=%+v caller=%+v", hRep, cRep)
	}

	// CRITICAL Row M3 invariant: ONLY the screen ended; cap/info AND cap/ios
	// MUST stay live and succeed on the very same lease!
	info, err := remoteSess.Info(ctx)
	if err != nil {
		t.Fatalf("cap/info MUST remain live after screen budget exhaustion, got err=%v", err)
	}
	if info.Platform != tunnel.PlatformIOS || info.Name != "iPhone 16 Pro" {
		t.Fatalf("unexpected Info after budget exhaustion: %+v", info)
	}
	apps, err := remoteSess.Apps(ctx)
	if err != nil {
		t.Fatalf("cap/ios MUST remain live after screen budget exhaustion, got err=%v", err)
	}
	if len(apps) != 1 || apps[0].BundleID != "com.example.demo" {
		t.Fatalf("unexpected Apps after budget exhaustion: %+v", apps)
	}
}

// TestRegressionS2_1OldCarrierInputCancelledAndDroppedBeforeNextGen proves S2-1:
// accepted WDA commands queued on a retired carrier generation are dropped
// without executing on WDA, and in-flight WDA work is canceled and joined
// before ServeMJPEGOverLane returns (and before the next generation serves).
func TestRegressionS2_1OldCarrierInputCancelledAndDroppedBeforeNextGen(t *testing.T) {
	firstStarted := make(chan struct{})
	firstCtxCanceled := make(chan struct{})
	releaseFirst := make(chan struct{})

	src := newFakeMJPEGSource(390, 844)
	src.onKeys = func(ctx context.Context, text string) error {
		if text == "gen2-first" {
			close(firstStarted)
			select {
			case <-ctx.Done():
				close(firstCtxCanceled)
				return ctx.Err()
			case <-releaseFirst:
				return nil
			}
		}
		return nil
	}

	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:        src,
		SessionID:     "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:        screen.RightsInteract,
		DeviceKind:    screen.DeviceKindSimulator,
		DeviceName:    "iPhone 16 Pro",
		Window:        wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:  120,
		InitialHeight: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Lane 1 (gen 2).
	lane1Ctx, lane1Cancel := context.WithCancel(context.Background())
	lane1, cv1, ci1 := newPipeScreenLane(tunnel.PathDirectLAN, 1)
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		screen.ServeMJPEGOverLane(lane1Ctx, sess, lane1, nil)
	}()

	rec1, err := screen.ReadRawRecord(cv1)
	if err != nil {
		t.Fatal(err)
	}
	h1, err := screen.DecodeHelloRecord(rec1.Body)
	if err != nil {
		t.Fatal(err)
	}

	// Send first text (blocks in WDA), then second text (queued behind first),
	// then echo barrier confirming second text was admitted onto the queue.
	if err := screen.WriteJSONRecord(ci1, screen.RecordInput, screen.InputMessage{
		ID: 1, Epoch: h1.Epoch, Op: "text", Text: "gen2-first", StreamGen: h1.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gen2-first to enter fake WDA")
	}
	if err := screen.WriteJSONRecord(ci1, screen.RecordInput, screen.InputMessage{
		ID: 2, Epoch: h1.Epoch, Op: "text", Text: "gen2-second-must-not-run", StreamGen: h1.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	if err := screen.WriteJSONRecord(ci1, screen.RecordControl, screen.ControlMessage{
		Op: "echo", Nonce: 99, StreamGen: h1.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	_ = ci1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if arec, err := screen.ReadRawRecord(ci1); err != nil || arec.Type != screen.RecordAck {
		t.Fatalf("expected echo barrier ack, got type=%v err=%v", arec.Type, err)
	}

	// Retire lane 1: must cancel gen2-first, drop gen2-second, and join before returning.
	_ = cv1.Close()
	_ = ci1.Close()
	lane1Cancel()

	select {
	case <-firstCtxCanceled:
	case <-time.After(2 * time.Second):
		close(releaseFirst)
		t.Fatal("in-flight WDA command was not canceled when old carrier retired")
	}
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeMJPEGOverLane did not return after retiring lane 1")
	}

	// Start lane 2 (gen 3) and send a fresh command.
	lane2Ctx, lane2Cancel := context.WithCancel(context.Background())
	defer lane2Cancel()
	lane2, cv2, ci2 := newPipeScreenLane(tunnel.PathDirectLAN, 2)
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		screen.ServeMJPEGOverLane(lane2Ctx, sess, lane2, nil)
	}()
	rec2, err := screen.ReadRawRecord(cv2)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := screen.DecodeHelloRecord(rec2.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := screen.WriteJSONRecord(ci2, screen.RecordInput, screen.InputMessage{
		ID: 1, Epoch: h2.Epoch, Op: "text", Text: "gen3-live", StreamGen: h2.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	_ = ci2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := screen.ReadRawRecord(ci2); err != nil {
		t.Fatal(err)
	}

	_ = cv2.Close()
	_ = ci2.Close()
	lane2Cancel()
	<-done2

	src.mu.Lock()
	gotKeys := append([]string(nil), src.keys...)
	src.mu.Unlock()
	for _, k := range gotKeys {
		if k == "gen2-second-must-not-run" {
			t.Fatalf("old-carrier queued command executed after carrier retirement: keys=%v", gotKeys)
		}
	}
	if len(gotKeys) != 2 || gotKeys[0] != "gen2-first" || gotKeys[1] != "gen3-live" {
		t.Fatalf("unexpected WDA Keys sequence: got %v, want [gen2-first gen3-live]", gotKeys)
	}
}

// TestRegressionS2_2BlockedVideoWriteDeliversLatestNotOldest proves S2-2:
// when the network video write is blocked (with ample credit window), newer
// JPEGs overwrite the depth-1 mailbox in place right up to the write seam so
// the next write delivers the LATEST frame instead of queued older frames.
func TestRegressionS2_2BlockedVideoWriteDeliversLatestNotOldest(t *testing.T) {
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
		InitialCreditWindow: 8, // credits are NOT the bottleneck
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	laneCtx, laneCancel := context.WithCancel(context.Background())
	defer laneCancel()
	lane, cv, ci := newPipeScreenLane(tunnel.PathDirectLAN, 1)
	var sentSeqs []uint64
	var sentMu sync.Mutex
	lane.OnSent = func(seq uint64) {
		sentMu.Lock()
		sentSeqs = append(sentSeqs, seq)
		sentMu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		screen.ServeMJPEGOverLane(laneCtx, sess, lane, nil)
	}()

	// Read initial Hello so lane.Video is clear before subscribing.
	recH, err := screen.ReadRawRecord(cv)
	if err != nil {
		t.Fatal(err)
	}
	h, err := screen.DecodeHelloRecord(recH.Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := screen.WriteJSONRecord(ci, screen.RecordControl, screen.ControlMessage{
		Op: "stream", StreamGen: h.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	// Ingest f1: writer pops f1 and BLOCKS inside net.Pipe Write (since we do not read cv yet!).
	f1 := makeTestJPEG(t, 120, 200, 1)
	f2 := makeTestJPEG(t, 120, 200, 2)
	f3 := makeTestJPEG(t, 120, 200, 3)
	f4 := makeTestJPEG(t, 120, 200, 4)

	sess.IngestFrame(wda.JPEGFrame{Data: f1})
	time.Sleep(25 * time.Millisecond) // allow writer to enter blocked Write(f1)

	// While Write(f1) is blocked, ingest f2, f3, f4: f4 MUST overwrite f2 & f3 in place!
	sess.IngestFrame(wda.JPEGFrame{Data: f2})
	sess.IngestFrame(wda.JPEGFrame{Data: f3})
	sess.IngestFrame(wda.JPEGFrame{Data: f4})
	time.Sleep(25 * time.Millisecond)

	// Verify OnSent has NOT fired for f1 while Write(f1) is still blocked!
	sentMu.Lock()
	beforeUnblock := len(sentSeqs)
	sentMu.Unlock()
	if beforeUnblock != 0 {
		t.Fatalf("OnSent fired %d times while network write was still blocked", beforeUnblock)
	}

	// Unblock Write(f1) by reading f1, then read the very next frame off the wire.
	_ = cv.SetReadDeadline(time.Now().Add(2 * time.Second))
	r1, err := screen.ReadRawRecord(cv)
	if err != nil {
		t.Fatal(err)
	}
	vf1, err := screen.DecodeVideoRecord(r1.Body)
	if err != nil || !bytes.Equal(vf1.AnnexB, f1) {
		t.Fatalf("first wire frame mismatch (err=%v)", err)
	}
	r2, err := screen.ReadRawRecord(cv)
	if err != nil {
		t.Fatal(err)
	}
	vf2, err := screen.DecodeVideoRecord(r2.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(vf2.AnnexB, f4) {
		t.Fatalf("frame after blocked write was NOT latest f4 (stale buffered frame leaked onto wire)")
	}
	if got := sess.Stats().MailboxOverwrites; got < 2 {
		t.Fatalf("expected >=2 depth-1 mailbox overwrites while write was blocked, got %d", got)
	}

	_ = cv.Close()
	_ = ci.Close()
	laneCancel()
	<-done
}

// TestRegressionS2_4RelaySplitInputAckChargesScreenBudget proves S2-4:
// relay host-to-caller writes on split lane.Input (echo/input acks) MUST be
// charged against the per-lease ScreenBudget.
func TestRegressionS2_4RelaySplitInputAckChargesScreenBudget(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:        src,
		SessionID:     "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:        screen.RightsInteract,
		DeviceKind:    screen.DeviceKindSimulator,
		DeviceName:    "iPhone 16 Pro",
		Window:        wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:  120,
		InitialHeight: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	laneCtx, laneCancel := context.WithCancel(context.Background())
	defer laneCancel()
	lane, cv, ci := newPipeScreenLane(tunnel.PathRelay, 1)
	budget := tunnel.NewScreenBudget(100, 1<<20)
	done := make(chan struct{})
	go func() {
		defer close(done)
		screen.ServeMJPEGOverLane(laneCtx, sess, lane, budget)
	}()

	// 1. Hello TX on lane.Video -> 1 frame charged.
	recH, err := screen.ReadRawRecord(cv)
	if err != nil {
		t.Fatal(err)
	}
	h, err := screen.DecodeHelloRecord(recH.Body)
	if err != nil {
		t.Fatal(err)
	}
	// 2. Echo RX on lane.Input + 3. Echo-ACK TX on split lane.Input -> >=3 total frames charged.
	if err := screen.WriteJSONRecord(ci, screen.RecordControl, screen.ControlMessage{
		Op: "echo", Nonce: 7, StreamGen: h.StreamGen,
	}); err != nil {
		t.Fatal(err)
	}
	_ = ci.SetReadDeadline(time.Now().Add(2 * time.Second))
	if arec, err := screen.ReadRawRecord(ci); err != nil || arec.Type != screen.RecordAck {
		t.Fatalf("expected echo ack, got type=%v err=%v", arec.Type, err)
	}

	usedF, usedB, _ := budget.Used()
	if usedF < 3 || usedB == 0 {
		t.Fatalf("expected split relay echo TX+RX + Hello TX to charge >=3 frames, got frames=%d bytes=%d", usedF, usedB)
	}

	_ = cv.Close()
	_ = ci.Close()
	laneCancel()
	<-done
}

// TestRegressionS2_5FailedPathPresetEndsScreenWithoutVideo proves S2-5:
// if WDA rejects /appium/settings on lane attach, ServeMJPEGOverLane emits a
// screen-only typed RecordEnd and sends ZERO RecordHello and ZERO RecordVideo.
func TestRegressionS2_5FailedPathPresetEndsScreenWithoutVideo(t *testing.T) {
	src := newFakeMJPEGSource(390, 844)
	src.settingsErr = envelope.New(envelope.CodeSlotOffline, "simulated WDA settings rejection")
	sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:        src,
		SessionID:     "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:        screen.RightsInteract,
		DeviceKind:    screen.DeviceKindSimulator,
		DeviceName:    "iPhone 16 Pro",
		Window:        wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:  120,
		InitialHeight: 200,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 1)})

	lane, cv, ci := newPipeScreenLane(tunnel.PathRelay, 1)
	done := make(chan envelope.Code, 1)
	go func() {
		code, _ := screen.ServeMJPEGOverLane(context.Background(), sess, lane, tunnel.NewScreenBudget(100, 1<<20))
		done <- code
	}()

	_ = cv.SetReadDeadline(time.Now().Add(2 * time.Second))
	rec, err := screen.ReadRawRecord(cv)
	if err != nil {
		t.Fatalf("expected terminal RecordEnd on failed preset, got read err=%v", err)
	}
	if rec.Type != screen.RecordEnd {
		t.Fatalf("expected RecordEnd (zero Hello/Video) on failed preset, got record type 0x%02x", rec.Type)
	}
	var end screen.EndMessage
	if err := screen.DecodeJSONRecord(rec.Body, &end); err != nil {
		t.Fatal(err)
	}
	if end.Code == "" || end.Code == "ok" {
		t.Fatalf("expected non-ok error code on failed preset RecordEnd, got %+v", end)
	}
	_ = cv.Close()
	_ = ci.Close()
	if code := <-done; code == "" || code == "ok" {
		t.Fatalf("expected non-ok ServeMJPEGOverLane return code, got %q", code)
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

// TestMJPEGLaneReportsOnSentProgress verifies that ServeMJPEGOverLane reports
// lane.OnSent(seq) strictly monotonically with the highest written frame
// sequence, paced at <= 4 Hz (matching tunnel.ScreenLane.OnSent and H.264
// tunnel_bridge parity), works with or without OnStalled, emits no duplicates
// while idle, and never reports a frame whose Write is still blocked.
func TestMJPEGLaneReportsOnSentProgress(t *testing.T) {
	t.Run("paced_monotonic_progress_and_idle_silence", func(t *testing.T) {
		for _, withStalled := range []bool{false, true} {
			name := "without_on_stalled"
			if withStalled {
				name = "with_on_stalled"
			}
			t.Run(name, func(t *testing.T) {
				src := newFakeMJPEGSource(390, 844)
				sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
					Source:              src,
					SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
					Rights:              screen.RightsInteract,
					DeviceKind:          screen.DeviceKindSimulator,
					Window:              wda.WindowSize{Width: 390, Height: 844},
					InitialWidth:        120,
					InitialHeight:       200,
					InitialCreditWindow: 16,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer sess.Close()

				laneCtx, laneCancel := context.WithCancel(context.Background())
				defer laneCancel()
				lane, cv, ci := newPipeScreenLane(tunnel.PathDirectLAN, 1)
				var (
					mu       sync.Mutex
					sentSeqs []uint64
				)
				sentNotify := make(chan uint64, 64)
				lane.OnSent = func(seq uint64) {
					mu.Lock()
					sentSeqs = append(sentSeqs, seq)
					mu.Unlock()
					select {
					case sentNotify <- seq:
					default:
					}
				}
				if withStalled {
					lane.OnStalled = func() {}
				}

				done := make(chan struct{})
				go func() {
					defer close(done)
					screen.ServeMJPEGOverLane(laneCtx, sess, lane, nil)
				}()

				recH, err := screen.ReadRawRecord(cv)
				if err != nil {
					t.Fatal(err)
				}
				hello, err := screen.DecodeHelloRecord(recH.Body)
				if err != nil {
					t.Fatal(err)
				}
				if err := screen.WriteJSONRecord(ci, screen.RecordControl, screen.ControlMessage{
					Op: "stream", StreamGen: hello.StreamGen,
				}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Millisecond)

				// Helper that ingests one distinct JPEG, reads it off callerVideo, and credits it.
				seed := byte(1)
				sendAndRead := func() uint64 {
					t.Helper()
					frame := makeTestJPEG(t, 120, 200, seed)
					seed++
					sess.IngestFrame(wda.JPEGFrame{Data: frame})
					_ = cv.SetReadDeadline(time.Now().Add(2 * time.Second))
					rec, rerr := screen.ReadRawRecord(cv)
					if rerr != nil {
						t.Fatalf("read video: %v", rerr)
					}
					vf, derr := screen.DecodeVideoRecord(rec.Body)
					if derr != nil {
						t.Fatalf("decode video: %v", derr)
					}
					if err := screen.WriteJSONRecord(ci, screen.RecordAck, screen.AckMessage{
						OK: true, Seq: vf.Seq, StreamGen: hello.StreamGen,
					}); err != nil {
						t.Fatalf("write credit ack: %v", err)
					}
					return vf.Seq
				}

				waitOnSentAtLeast := func(target uint64) {
					t.Helper()
					deadline := time.After(2 * time.Second)
					for {
						mu.Lock()
						var last uint64
						if len(sentSeqs) > 0 {
							last = sentSeqs[len(sentSeqs)-1]
						}
						mu.Unlock()
						if last >= target {
							return
						}
						select {
						case <-sentNotify:
						case <-deadline:
							t.Fatalf("timed out waiting for lane.OnSent >= %d (got %v)", target, sentSeqs)
						}
					}
				}

				// Burst 6 frames rapidly: all 6 reach callerVideo, and OnSent must
				// coalesce them (<= 4 Hz) rather than spamming one ctl note per frame.
				var burstLast uint64
				for i := 0; i < 6; i++ {
					burstLast = sendAndRead()
				}
				waitOnSentAtLeast(burstLast)
				mu.Lock()
				afterBurst := append([]uint64(nil), sentSeqs...)
				mu.Unlock()
				if len(afterBurst) >= 6 {
					t.Fatalf("lane.OnSent fired %d times for a 6-frame burst (%v); expected <= 4 Hz coalescing", len(afterBurst), afterBurst)
				}

				// Send two more frames spaced across ticker ticks and verify strictly
				// increasing OnSent progress up to the final written sequence.
				time.Sleep(280 * time.Millisecond)
				seqMid := sendAndRead()
				waitOnSentAtLeast(seqMid)

				time.Sleep(280 * time.Millisecond)
				seqFinal := sendAndRead()
				waitOnSentAtLeast(seqFinal)

				// Idle period with no new frames must not emit duplicate OnSent callbacks.
				mu.Lock()
				countAtFinal := len(sentSeqs)
				mu.Unlock()
				time.Sleep(320 * time.Millisecond)

				mu.Lock()
				got := append([]uint64(nil), sentSeqs...)
				mu.Unlock()
				if len(got) != countAtFinal {
					t.Fatalf("lane.OnSent fired during idle period: before=%d after=%d (%v)", countAtFinal, len(got), got)
				}
				if len(got) < 3 {
					t.Fatalf("expected >= 3 paced OnSent reports across waves, got %v", got)
				}
				for i := 1; i < len(got); i++ {
					if got[i] <= got[i-1] {
						t.Fatalf("lane.OnSent sequence not strictly increasing: %v", got)
					}
				}
				if got[len(got)-1] != seqFinal {
					t.Fatalf("final lane.OnSent = %d, want %d (all=%v)", got[len(got)-1], seqFinal, got)
				}

				_ = cv.Close()
				_ = ci.Close()
				laneCancel()
				<-done
			})
		}
	})

	t.Run("blocked_write_never_fires_on_sent_across_tick", func(t *testing.T) {
		src := newFakeMJPEGSource(390, 844)
		sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
			Source:              src,
			SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
			Rights:              screen.RightsInteract,
			DeviceKind:          screen.DeviceKindSimulator,
			Window:              wda.WindowSize{Width: 390, Height: 844},
			InitialWidth:        120,
			InitialHeight:       200,
			InitialCreditWindow: 8,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		laneCtx, laneCancel := context.WithCancel(context.Background())
		defer laneCancel()
		lane, cv, ci := newPipeScreenLane(tunnel.PathDirectLAN, 1)
		var (
			mu       sync.Mutex
			sentSeqs []uint64
		)
		sentNotify := make(chan uint64, 16)
		lane.OnStalled = func() {}
		lane.OnSent = func(seq uint64) {
			mu.Lock()
			sentSeqs = append(sentSeqs, seq)
			mu.Unlock()
			select {
			case sentNotify <- seq:
			default:
			}
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			screen.ServeMJPEGOverLane(laneCtx, sess, lane, nil)
		}()

		recH, err := screen.ReadRawRecord(cv)
		if err != nil {
			t.Fatal(err)
		}
		hello, err := screen.DecodeHelloRecord(recH.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := screen.WriteJSONRecord(ci, screen.RecordControl, screen.ControlMessage{
			Op: "stream", StreamGen: hello.StreamGen,
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)

		// Ingest f1 while NOT reading cv: Write(f1) blocks across >1 ticker period (320 ms).
		sess.IngestFrame(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, 1)})
		time.Sleep(320 * time.Millisecond)

		mu.Lock()
		whileBlocked := len(sentSeqs)
		mu.Unlock()
		if whileBlocked != 0 {
			t.Fatalf("lane.OnSent fired %d times while Write was blocked across tick", whileBlocked)
		}

		// Unblock Write(f1) and verify OnSent now reports vf1.Seq.
		_ = cv.SetReadDeadline(time.Now().Add(2 * time.Second))
		r1, err := screen.ReadRawRecord(cv)
		if err != nil {
			t.Fatal(err)
		}
		vf1, err := screen.DecodeVideoRecord(r1.Body)
		if err != nil {
			t.Fatal(err)
		}

		select {
		case got := <-sentNotify:
			if got != vf1.Seq {
				t.Fatalf("lane.OnSent after unblock = %d, want %d", got, vf1.Seq)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for lane.OnSent(%d) after Write unblocked", vf1.Seq)
		}

		_ = cv.Close()
		_ = ci.Close()
		laneCancel()
		<-done
	})
}
