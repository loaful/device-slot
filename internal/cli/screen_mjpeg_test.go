package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

type cliFakeMJPEGSource struct{ pic []byte }

func (f cliFakeMJPEGSource) StreamMJPEG(ctx context.Context, onFrame func(wda.JPEGFrame) bool) error {
	onFrame(wda.JPEGFrame{Data: f.pic})
	<-ctx.Done()
	return ctx.Err()
}
func (cliFakeMJPEGSource) ApplyMJPEGSettings(context.Context, string, wda.MJPEGSettings) error {
	return nil
}
func (cliFakeMJPEGSource) WindowSize(context.Context, string) (wda.WindowSize, error) {
	return wda.WindowSize{Width: 64, Height: 48}, nil
}
func (cliFakeMJPEGSource) PerformActions(context.Context, string, []wda.PointerStep, wda.WindowSize) error {
	return nil
}
func (cliFakeMJPEGSource) PressButton(context.Context, string, wda.Button) error { return nil }
func (cliFakeMJPEGSource) Lock(context.Context, string) error                    { return nil }
func (cliFakeMJPEGSource) Unlock(context.Context, string) error                  { return nil }
func (cliFakeMJPEGSource) Keys(context.Context, string, string) error            { return nil }

func makeCLITestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 3), G: uint8(y * 5), B: 0x99, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestScreenShotMJPEGPureGoAndCodecMismatch proves:
//   - `screen shot --format png` decodes MJPEG JPEG->PNG in pure Go with PATH="" (zero ffmpeg)
//   - `screen shot --format jpeg` writes valid raw JPEG bytes
//   - `screen shot --format h264` and `screen watch --format h264` refuse MJPEG with capability_unsupported (exit 5)
func TestScreenShotMJPEGPureGoAndCodecMismatch(t *testing.T) {
	wantJPEG := makeCLITestJPEG(t, 64, 48)
	host, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
		WDA:        cliFakeMJPEGSource{wantJPEG},
		SessionID:  "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:     screen.RightsInteract,
		DeviceKind: screen.DeviceKindSimulator,
		DeviceName: "iPhone 16 Pro",
		Window:     wda.WindowSize{Width: 64, Height: 48},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(envelope.CodePreempted)

	sockDir, err := os.MkdirTemp("/tmp", "ds-mjpeg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "screen.sock")
	lanes := screen.NewLocalLanes(host, screen.RightsInteract)
	defer lanes.Close()
	srv, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: lanes, ExplicitSocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	dsReg := Build()
	outDir := t.TempDir()
	runNoPath := func(args ...string) (int, []byte, []byte) {
		var stdout, stderr bytes.Buffer
		env := map[string]string{
			"PATH": "", // guarantee zero ffmpeg can be resolved
		}
		code := Execute(dsReg, Process{
			Argv0:   "device-slot",
			Args:    args,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &stdout, Err: &stderr},
			Getenv:  func(k string) string { return env[k] },
			Cwd:     outDir,
			Home:    outDir,
		})
		return code, stdout.Bytes(), stderr.Bytes()
	}

	// 1. Default --format png on MJPEG with PATH="": pure-Go JPEG->PNG!
	pngPath := filepath.Join(outDir, "shot.png")
	code, out, errOut := runNoPath("--json", "screen", "shot", "--socket", sockPath, "-o", pngPath)
	if code != 0 {
		t.Fatalf("screen shot png failed (exit %d): out=%s err=%s", code, string(out), string(errOut))
	}
	pngRaw, err := os.ReadFile(pngPath)
	if err != nil {
		t.Fatalf("read png output: %v", err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(pngRaw))
	if err != nil {
		t.Fatalf("output is not valid PNG: %v", err)
	}
	if cfg.Width != 64 || cfg.Height != 48 {
		t.Fatalf("unexpected PNG dimensions %dx%d, want 64x48", cfg.Width, cfg.Height)
	}

	// 2. --format jpeg on MJPEG: exact raw JPEG frame.
	jpgPath := filepath.Join(outDir, "shot.jpg")
	code, out, errOut = runNoPath("--json", "screen", "shot", "--socket", sockPath, "--format", "jpeg", "-o", jpgPath)
	if code != 0 {
		t.Fatalf("screen shot jpeg failed (exit %d): out=%s err=%s", code, string(out), string(errOut))
	}
	jpgRaw, err := os.ReadFile(jpgPath)
	if err != nil {
		t.Fatalf("read jpeg output: %v", err)
	}
	if !bytes.Equal(jpgRaw, wantJPEG) {
		t.Fatalf("jpeg output bytes mismatch (got %d, want %d)", len(jpgRaw), len(wantJPEG))
	}

	wantUnsupportedExit := envelope.New(envelope.CodeCapabilityUnsupported, "").ExitStatus()

	// 3. --format h264 on MJPEG: fails closed with capability_unsupported (exit 5).
	h264Path := filepath.Join(outDir, "shot.h264")
	code, out, _ = runNoPath("--json", "screen", "shot", "--socket", sockPath, "--format", "h264", "-o", h264Path)
	if code != wantUnsupportedExit {
		t.Fatalf("expected exit %d for h264 on MJPEG, got %d (out=%s)", wantUnsupportedExit, code, string(out))
	}
	var envResp struct {
		Error *struct {
			Code envelope.Code `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(out, &envResp); err != nil || envResp.Error == nil || envResp.Error.Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("expected capability_unsupported envelope, got %s", string(out))
	}

	// 4. screen watch --format h264 on MJPEG: fails closed with capability_unsupported (exit 5).
	watchPath := filepath.Join(outDir, "watch.h264")
	code, out, _ = runNoPath("--json", "screen", "watch", "--socket", sockPath, "--format", "h264", "--frames", "1", "-o", watchPath)
	if code != wantUnsupportedExit {
		t.Fatalf("expected exit %d for watch --format h264 on MJPEG, got %d (out=%s)", wantUnsupportedExit, code, string(out))
	}

	// 5. --format jpeg on an H.264 screen socket: fails closed with capability_unsupported (exit 5).
	h264Sock := filepath.Join(sockDir, "h264.sock")
	ln, err := net.Listen("unix", h264Sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer conn.Close()
		_ = screen.WriteJSONRecord(conn, screen.RecordHello, screen.HelloMessage{
			Protocol:   screen.WireProtocol,
			Rights:     screen.RightsInteract,
			Codec:      screen.CodecH264,
			Platform:   screen.PlatformAndroid,
			DeviceKind: screen.DeviceKindEmulator,
			Input:      screen.AndroidInputOps(),
			Epoch:      1,
			Width:      64,
			Height:     48,
		})
		_, _ = screen.ReadRawRecord(conn) // shot control
		_ = screen.WriteVideoRecord(conn, screen.VideoFrame{
			Epoch:  1,
			Seq:    1,
			Flags:  screen.FlagVideoKeyFrame | screen.FlagVideoSnapshot,
			AnnexB: []byte{0x00, 0x00, 0x00, 0x01, 0x65, 0x88},
		})
		_ = screen.WriteJSONRecord(conn, screen.RecordEnd, screen.EndMessage{Code: "ok"})
	}()
	badJPGPath := filepath.Join(outDir, "h264-as-jpg.jpg")
	code, out, _ = runNoPath("--json", "screen", "shot", "--socket", h264Sock, "--format", "jpeg", "-o", badJPGPath)
	if code != wantUnsupportedExit {
		t.Fatalf("expected exit %d for --format jpeg on H.264, got %d (out=%s)", wantUnsupportedExit, code, string(out))
	}
}

// pipeScreenStream is a lane's control stream in memory.
type pipeScreenStream struct{ net.Conn }

func (s pipeScreenStream) CloseWrite() error { return s.Close() }

// idleScreenLink is the network of a lane without a picture.
type idleScreenLink struct{}

func (idleScreenLink) OpenGroup(ctx context.Context) (tunnel.Group, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (l idleScreenLink) AcceptGroup(ctx context.Context) (tunnel.Group, error) {
	return l.OpenGroup(ctx)
}
func (idleScreenLink) Path() tunnel.PathKind { return tunnel.PathDirectLAN }
func (idleScreenLink) RTT() time.Duration    { return 0 }
func (idleScreenLink) HoldPicture(func())    {}
func (idleScreenLink) Busy() func()          { return func() {} }

type gatedRemoteScreenSession struct {
	done   chan struct{}
	openCh chan struct{}
	lane   *tunnel.ScreenLane
}

func (g *gatedRemoteScreenSession) Done() <-chan struct{} { return g.done }
func (g *gatedRemoteScreenSession) OpenScreen(ctx context.Context, _ tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	select {
	case <-g.openCh:
		return g.lane, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// TestRegressionS2_7ColdBootStatusThroughRemoteProxyAndScreenUI proves S2-7:
// cold-boot status retained on RemoteProxy before any viewer connects AND before
// the first remote Hello arrives is delivered live through real screenui /ws,
// followed seamlessly by RecordHello once simulator boot finishes (and screen.Dial
// skips pre-Hello RecordStatus cleanly). Also verifies S2-6 proxy fail-closed on
// a retrograde midstream Hello.
func TestRegressionS2_7ColdBootStatusThroughRemoteProxyAndScreenUI(t *testing.T) {
	host, caller := net.Pipe()
	t.Cleanup(func() {
		_ = host.Close()
		_ = caller.Close()
	})
	sess := &gatedRemoteScreenSession{
		done:   make(chan struct{}),
		openCh: make(chan struct{}),
		lane:   &tunnel.ScreenLane{Control: pipeScreenStream{caller}, Link: idleScreenLink{}, Rights: string(screen.RightsInteract)},
	}

	sockDir, err := os.MkdirTemp("/tmp", "ds-s27-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "screen.sock")

	proxy, err := screen.StartRemoteProxy(screen.RemoteProxyConfig{
		Session:            sess,
		ExplicitSocketPath: sockPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	// 1. Replay initial boot phase BEFORE any browser or local client connects!
	proxy.SendBootPhase(screen.BootPhaseStarting)

	// 2. Start real screenui.Server backed by proxy's screen.sock.
	uiSrv, err := screenui.Start(screenui.Config{SocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = uiSrv.Close() })

	launchURL, err := uiSrv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	bootTok := strings.TrimPrefix(launchURL, uiSrv.Origin()+"/#boot=")
	req, _ := http.NewRequest(http.MethodPost, uiSrv.Origin()+"/api/session", strings.NewReader(`{"boot":"`+bootTok+`"}`))
	req.Header.Set("Origin", uiSrv.Origin())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var exch struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&exch)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || exch.Token == "" {
		t.Fatalf("session exchange failed: status=%d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(uiSrv.Origin(), "http")+"/ws", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{uiSrv.Origin()}},
		Subprotocols: []string{screenui.WSSubprotocol, "auth." + exch.Token},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer ws.CloseNow()

	readRec := func() (screen.RecordType, []byte) {
		t.Helper()
		_, msg, rerr := ws.Read(ctx)
		if rerr != nil {
			t.Fatalf("ws.Read: %v", rerr)
		}
		if len(msg) < 5 || int(binary.BigEndian.Uint32(msg[:4])) != len(msg)-4 {
			t.Fatalf("malformed framed ws record (%d bytes)", len(msg))
		}
		return screen.RecordType(msg[4]), msg[5:]
	}

	// 3. While OpenScreen is STILL blocked (simulator booting), browser MUST receive
	// the retained pre-connect `starting` status immediately!
	typ1, body1 := readRec()
	if typ1 != screen.RecordStatus {
		t.Fatalf("expected retained RecordStatus(booting) before Hello, got type 0x%02x", typ1)
	}
	var st1 screen.StatusMessage
	if err := screen.DecodeJSONRecord(body1, &st1); err != nil || st1.State != screen.StatusBooting || st1.BootPhase != screen.BootPhaseStarting {
		t.Fatalf("unexpected first boot status: %+v err=%v", st1, err)
	}

	// 4. Subsequent boot phase update arrives live BEFORE Hello!
	proxy.SendBootPhase(screen.BootPhaseMigration)
	typ2, body2 := readRec()
	if typ2 != screen.RecordStatus {
		t.Fatalf("expected live RecordStatus(migration) before Hello, got type 0x%02x", typ2)
	}
	var st2 screen.StatusMessage
	if err := screen.DecodeJSONRecord(body2, &st2); err != nil || st2.State != screen.StatusBooting || st2.BootPhase != screen.BootPhaseMigration {
		t.Fatalf("unexpected second boot status: %+v err=%v", st2, err)
	}

	// 5. Also verify screen.Dial skips pre-Hello RecordStatus(booting) cleanly.
	dialDone := make(chan error, 1)
	go func() {
		cl, derr := screen.Dial(ctx, sockPath)
		if derr == nil {
			_ = cl.Close()
		}
		dialDone <- derr
	}()

	// 6. Unblock OpenScreen and emit initial remote RecordHello (epoch=2, stream_gen="1").
	close(sess.openCh)
	go func() {
		_ = screen.WriteJSONRecord(host, screen.RecordHello, screen.HelloMessage{
			Protocol:   screen.WireProtocol,
			Rights:     screen.RightsInteract,
			Codec:      screen.CodecMJPEG,
			Platform:   screen.PlatformIOS,
			DeviceKind: screen.DeviceKindSimulator,
			Input:      screen.IOSInputOps(),
			Epoch:      2,
			Width:      160,
			Height:     120,
			StreamGen:  "1",
		})
	}()

	typ3, body3 := readRec()
	if typ3 != screen.RecordHello {
		t.Fatalf("expected RecordHello after boot completes, got type 0x%02x", typ3)
	}
	h, err := screen.DecodeHelloRecord(body3)
	if err != nil || h.Codec != screen.CodecMJPEG || h.Epoch != 2 {
		t.Fatalf("unexpected post-boot Hello: %+v err=%v", h, err)
	}
	if err := <-dialDone; err != nil {
		t.Fatalf("screen.Dial failed over pre-Hello RecordStatus(booting): %v", err)
	}

	// 7. S2-6 proxy witness: subscribe to stream (like the real browser), then
	// emit a retrograde midstream Hello (epoch 2 -> 1); proxy MUST fail closed
	// with RecordEnd{code: capability_unsupported}!
	go func() { _, _ = io.Copy(io.Discard, host) }() // what the proxy sends on
	streamBody, _ := json.Marshal(screen.ControlMessage{Op: "stream", StreamGen: h.StreamGen})
	streamMsg := make([]byte, 5+len(streamBody))
	binary.BigEndian.PutUint32(streamMsg[:4], uint32(1+len(streamBody)))
	streamMsg[4] = byte(screen.RecordControl)
	copy(streamMsg[5:], streamBody)
	if err := ws.Write(ctx, websocket.MessageBinary, streamMsg); err != nil {
		t.Fatalf("ws write stream ctrl: %v", err)
	}
	time.Sleep(25 * time.Millisecond)
	go func() {
		_ = screen.WriteJSONRecord(host, screen.RecordHello, screen.HelloMessage{
			Protocol:   screen.WireProtocol,
			Rights:     screen.RightsInteract,
			Codec:      screen.CodecMJPEG,
			Platform:   screen.PlatformIOS,
			DeviceKind: screen.DeviceKindSimulator,
			Input:      screen.IOSInputOps(),
			Epoch:      1,
			Width:      160,
			Height:     120,
			StreamGen:  "1",
		})
	}()
	typ4, body4 := readRec()
	for typ4 == screen.RecordStatus {
		typ4, body4 = readRec() // live, once the lane is up
	}
	if typ4 != screen.RecordEnd {
		t.Fatalf("expected proxy to fail closed with RecordEnd on retrograde Hello, got type 0x%02x", typ4)
	}
	var end screen.EndMessage
	if err := screen.DecodeJSONRecord(body4, &end); err != nil || end.Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("expected capability_unsupported RecordEnd, got %+v err=%v", end, err)
	}
}

// TestRegressionS2_7StandaloneScreenUILaunchesWhileBooting proves standalone
// `device-slot screen ui --socket <sock> --no-open` opens immediately when a
// cold-booting iOS simulator socket emits RecordStatus(booting) before Hello,
// relays the booting status over /ws, refuses input until Hello arrives, and
// transitions cleanly to streaming once Hello is emitted (S2-7).
func TestRegressionS2_7StandaloneScreenUILaunchesWhileBooting(t *testing.T) {
	t.Parallel()

	tmpDir, err := os.MkdirTemp("/tmp", "ds-s27r2-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })
	sockPath := filepath.Join(tmpDir, "screen.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	releaseHello := make(chan struct{})
	jpegBytes := makeCLITestJPEG(t, 160, 120)
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = screen.WriteJSONRecord(conn, screen.RecordStatus, screen.StatusMessage{
					State:     screen.StatusBooting,
					BootPhase: screen.BootPhaseMigration,
				})
				select {
				case <-releaseHello:
				case <-time.After(15 * time.Second):
					return
				}
				_ = screen.WriteJSONRecord(conn, screen.RecordHello, screen.HelloMessage{
					Protocol:   screen.WireProtocol,
					Rights:     screen.RightsInteract,
					Codec:      screen.CodecMJPEG,
					Platform:   screen.PlatformIOS,
					DeviceKind: screen.DeviceKindSimulator,
					Input:      screen.IOSInputOps(),
					Epoch:      1,
					Width:      160,
					Height:     120,
					StreamGen:  "1",
				})
				_ = screen.WriteVideoRecord(conn, screen.VideoFrame{
					Epoch:  1,
					Seq:    1,
					Flags:  screen.FlagVideoKeyFrame,
					AnnexB: jpegBytes,
				})
				// Keep connection open until peer closes.
				_, _ = io.Copy(io.Discard, conn)
			}(c)
		}
	}()

	// Launch standalone `device-slot screen ui` while releaseHello is STILL CLOSED-NOT-YET!
	pr, pw := io.Pipe()
	exitCh := make(chan int, 1)
	var errBuf bytes.Buffer
	go func() {
		code := Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "ui", "--socket", sockPath, "--no-open", "--json"},
			Streams: envelope.Streams{In: strings.NewReader(""), Out: pw, Err: &errBuf},
			Getenv:  func(string) string { return "" },
			Home:    tmpDir,
			Cwd:     tmpDir,
			Now:     time.Now,
		})
		_ = pw.Close()
		exitCh <- code
	}()

	type uiResp struct {
		OK   bool         `json:"ok"`
		Data screenUIInfo `json:"data"`
	}
	respCh := make(chan uiResp, 1)
	decErrCh := make(chan error, 1)
	go func() {
		var doc uiResp
		if derr := json.NewDecoder(pr).Decode(&doc); derr != nil {
			decErrCh <- derr
			return
		}
		respCh <- doc
	}()

	var doc uiResp
	select {
	case doc = <-respCh:
	case derr := <-decErrCh:
		t.Fatalf("decode screen ui output: %v stderr=%s", derr, errBuf.String())
	case code := <-exitCh:
		t.Fatalf("screen ui exited early (%d) while simulator was booting: stderr=%s", code, errBuf.String())
	case <-time.After(3 * time.Second):
		t.Fatalf("standalone `screen ui` blocked during cold simulator boot (S2-7)")
	}
	if !doc.OK || doc.Data.URL == "" || doc.Data.BootPhase != screen.BootPhaseMigration {
		t.Fatalf("expected immediate booting launch URL with boot_phase=migration, got %+v", doc)
	}

	// Exchange #boot= -> session token and open /ws while STILL booting.
	parts := strings.SplitN(doc.Data.URL, "#boot=", 2)
	if len(parts) != 2 {
		t.Fatalf("unexpected launch url %q", doc.Data.URL)
	}
	origin := strings.TrimSuffix(parts[0], "/")
	req, _ := http.NewRequest(http.MethodPost, origin+"/api/session", strings.NewReader(`{"boot":"`+parts[1]+`"}`))
	req.Header.Set("Origin", origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/session: %v", err)
	}
	var sessResp struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&sessResp)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || sessResp.Token == "" {
		t.Fatalf("session exchange failed: status=%d", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(origin, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{origin}},
		Subprotocols: []string{screenui.WSSubprotocol, "auth." + sessResp.Token},
	})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer ws.CloseNow()

	readRec := func() (screen.RecordType, []byte) {
		t.Helper()
		_, msg, rerr := ws.Read(ctx)
		if rerr != nil {
			t.Fatalf("ws read: %v", rerr)
		}
		if len(msg) < 5 {
			t.Fatalf("short ws frame %d", len(msg))
		}
		return screen.RecordType(msg[4]), msg[5:]
	}

	// 1. Browser immediately receives RecordStatus(booting, migration).
	typ1, body1 := readRec()
	if typ1 != screen.RecordStatus {
		t.Fatalf("expected RecordStatus before Hello, got 0x%02x", typ1)
	}
	var st screen.StatusMessage
	if err := screen.DecodeJSONRecord(body1, &st); err != nil || st.State != screen.StatusBooting || st.BootPhase != screen.BootPhaseMigration {
		t.Fatalf("unexpected pre-Hello status: %+v err=%v", st, err)
	}

	// 2. Any browser input before Hello arrives MUST be refused (allowInput=false).
	inBody, _ := json.Marshal(screen.InputMessage{ID: 7, Op: "tap", X: 10, Y: 20})
	inMsg := make([]byte, 5+len(inBody))
	binary.BigEndian.PutUint32(inMsg[:4], uint32(1+len(inBody)))
	inMsg[4] = byte(screen.RecordInput)
	copy(inMsg[5:], inBody)
	if err := ws.Write(ctx, websocket.MessageBinary, inMsg); err != nil {
		t.Fatalf("ws write pre-Hello input: %v", err)
	}
	typ2, body2 := readRec()
	if typ2 != screen.RecordAck {
		t.Fatalf("expected RecordAck refusing pre-Hello input, got 0x%02x", typ2)
	}
	var ack screen.AckMessage
	if err := screen.DecodeJSONRecord(body2, &ack); err != nil || ack.OK || ack.Code != envelope.CodeServiceNotAllowed {
		t.Fatalf("expected service_not_allowed for pre-Hello input, got %+v err=%v", ack, err)
	}

	// 3. Release Hello: browser transitions cleanly to RecordHello + RecordVideo!
	close(releaseHello)
	typ3, body3 := readRec()
	if typ3 != screen.RecordHello {
		t.Fatalf("expected RecordHello after boot completes, got 0x%02x", typ3)
	}
	h, err := screen.DecodeHelloRecord(body3)
	if err != nil || h.Codec != screen.CodecMJPEG || h.Epoch != 1 {
		t.Fatalf("unexpected Hello: %+v err=%v", h, err)
	}
	typ4, _ := readRec()
	if typ4 != screen.RecordVideo {
		t.Fatalf("expected RecordVideo after Hello, got 0x%02x", typ4)
	}

	// 4. Remove screen.sock so standalone `screen ui` shuts down cleanly (exit 0).
	_ = ws.CloseNow()
	_ = ln.Close()
	_ = os.Remove(sockPath)
	select {
	case code := <-exitCh:
		if code != 0 {
			t.Fatalf("expected screen ui exit 0 after socket removal, got %d stderr=%s", code, errBuf.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("screen ui did not exit after screen.sock was removed")
	}

	// 5. Verify booting pre-Hello release gate respects bctl rights and fails closed for view.
	stateDir := t.TempDir()
	bctlDir, err := os.MkdirTemp("/tmp", "ds-brw-s27-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(bctlDir) })
	fakeLeaseSock := filepath.Join(bctlDir, "leases", "sl-bootview", "screen.sock")
	bctlView, err := startBorrowControlServer(stateDir, "sl-bootview", borrowControlStatus{
		Serial:       "ios-sim-1",
		Rights:       lend.RightsView,
		ExpiresUnix:  time.Now().Add(time.Minute).Unix(),
		ScreenSocket: fakeLeaseSock,
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bctlView.Close() })

	fakeLeaseSockInt := filepath.Join(bctlDir, "leases", "sl-bootint", "screen.sock")
	bctlInt, err := startBorrowControlServer(stateDir, "sl-bootint", borrowControlStatus{
		Serial:       "ios-sim-1",
		Rights:       lend.RightsInteract,
		ExpiresUnix:  time.Now().Add(time.Minute).Unix(),
		ScreenSocket: fakeLeaseSockInt,
	}, func() bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bctlInt.Close() })

	env := &registry.Env{
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return stateDir
			}
			return ""
		},
		Home: stateDir,
		Now:  time.Now,
	}
	if l := resolveScreenUILease(env, registry.Input{}, fakeLeaseSock, ""); l == nil || l.release != nil {
		t.Fatalf("expected view-rights booting borrow lease to disable browser release, got %+v", l)
	}
	if l := resolveScreenUILease(env, registry.Input{}, fakeLeaseSockInt, ""); l == nil || l.release == nil {
		t.Fatalf("expected interact-rights booting borrow lease to preserve browser release, got %+v", l)
	}
}
