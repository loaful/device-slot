package wda

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

func makeTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type recordedReq struct {
	Method string
	Path   string
	Body   string
}

type fakeWDAServer struct {
	httpSrv  *httptest.Server
	httpPort int

	mjpegLn   net.Listener
	mjpegPort int

	mu             sync.Mutex
	reqs           []recordedReq
	sessionID      string
	upgradedAt     string
	winW, winH     int
	actionDelay    time.Duration
	afterBarrier   atomic.Bool
	postBarrierReq atomic.Int64
	postBarrierB   atomic.Int64
	deleteCalls    atomic.Int64

	mjpegFrame  []byte
	mjpegStopCh chan struct{}
	mjpegWG     sync.WaitGroup
}

func startFakeWDAServer(t *testing.T, upgradedAt string, jpegFrame []byte) *fakeWDAServer {
	t.Helper()
	f := &fakeWDAServer{
		sessionID:   "7138B34B-8831-4DF3-A797-18E33797973D",
		upgradedAt:  upgradedAt,
		winW:        402,
		winH:        874,
		mjpegFrame:  jpegFrame,
		mjpegStopCh: make(chan struct{}),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if f.afterBarrier.Load() {
			f.postBarrierReq.Add(1)
			f.postBarrierB.Add(int64(len(body) + len(r.Method) + len(r.URL.RequestURI())))
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedReq{
			Method: r.Method,
			Path:   r.URL.RequestURI(),
			Body:   string(body),
		})
		sid := f.sessionID
		upg := f.upgradedAt
		winW, winH := f.winW, f.winH
		delay := f.actionDelay
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": map[string]any{
					"ready": true,
					"state": "success",
					"os":    map[string]any{"name": "iOS", "version": "27.0"},
					"ios":   map[string]any{"simulatorVersion": "27.0"},
					"build": map[string]any{
						"productBundleIdentifier": "com.facebook.WebDriverAgentRunner",
						"upgradedAt":              upg,
						"version":                 "16.15.3",
					},
				},
				"sessionId": nil,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/session":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value":     map[string]any{"sessionId": sid},
				"sessionId": sid,
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/session/"+sid:
			f.deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil, "sessionId": nil})
		case r.Method == http.MethodGet && r.URL.Path == "/session/"+sid+"/window/size":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value":     map[string]any{"width": winW, "height": winH},
				"sessionId": sid,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/session/"+sid+"/actions":
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil, "sessionId": sid})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/session/"+sid+"/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"value": nil, "sessionId": sid})
		default:
			http.Error(w, "unexpected route", http.StatusNotFound)
		}
	})
	f.httpSrv = httptest.NewServer(mux)
	f.httpPort = f.httpSrv.Listener.Addr().(*net.TCPAddr).Port

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		f.httpSrv.Close()
		t.Fatal(err)
	}
	f.mjpegLn = ln
	f.mjpegPort = ln.Addr().(*net.TCPAddr).Port

	f.mjpegWG.Add(1)
	go func() {
		defer f.mjpegWG.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mjpegWG.Add(1)
			go func(nc net.Conn) {
				defer f.mjpegWG.Done()
				defer nc.Close()
				// Read client's GET line just like FBMjpegServer.m:202.
				buf := make([]byte, 512)
				_ = nc.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, err := nc.Read(buf)
				if err != nil {
					return
				}
				_ = nc.SetReadDeadline(time.Time{})
				hdr := "HTTP/1.0 200 OK\r\nServer: WDA MJPEG Server\r\nConnection: close\r\n" +
					"Content-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n"
				if _, err := io.WriteString(nc, hdr); err != nil {
					return
				}
				partHdr := fmt.Sprintf("--BoundaryString\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(f.mjpegFrame))
				for {
					select {
					case <-f.mjpegStopCh:
						return
					default:
					}
					if _, err := io.WriteString(nc, partHdr); err != nil {
						return
					}
					if _, err := nc.Write(f.mjpegFrame); err != nil {
						return
					}
					if _, err := io.WriteString(nc, "\r\n\r\n"); err != nil {
						return
					}
					select {
					case <-f.mjpegStopCh:
						return
					case <-time.After(2 * time.Millisecond):
					}
				}
			}(conn)
		}
	}()

	t.Cleanup(func() {
		close(f.mjpegStopCh)
		_ = f.mjpegLn.Close()
		f.httpSrv.Close()
		f.mjpegWG.Wait()
	})
	return f
}

// TestMatrixW2WDAAllowlistTemplatesAndCaps verifies matrix row W2:
// only the closed 10-route template set can ever be written, disallowed routes
// are refused locally, session ID regex and body/input caps hold, and the
// gesture coalescer + path presets match spec §§5-6.
func TestMatrixW2WDAAllowlistTemplatesAndCaps(t *testing.T) {
	jpegFrame := makeTestJPEG(t, 120, 240, color.RGBA{R: 10, G: 200, B: 50, A: 255})
	fake := startFakeWDAServer(t, "ds-sim-token-1234", jpegFrame)

	// Non-loopback host refused on simulator client.
	if _, err := NewClient(Endpoint{IsSimulator: true, LoopbackHost: "192.168.1.5", WDAPort: fake.httpPort}); err == nil {
		t.Fatal("expected non-loopback simulator endpoint to be refused")
	}
	if _, err := NewClient(Endpoint{IsSimulator: true, LoopbackHost: "0.0.0.0", WDAPort: fake.httpPort}); err == nil {
		t.Fatal("expected wildcard 0.0.0.0 simulator endpoint to be refused")
	}

	cl, err := NewClient(Endpoint{
		IsSimulator: true,
		WDAPort:     fake.httpPort,
		MJPEGPort:   fake.mjpegPort,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// Verify /status + identity binding.
	st, err := cl.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if err := VerifyStatus(st, "ds-sim-token-1234", true); err != nil {
		t.Fatalf("VerifyStatus valid token: %v", err)
	}
	if err := VerifyStatus(st, "wrong-lease-token", true); err == nil {
		t.Fatal("expected VerifyStatus mismatch to fail closed")
	} else {
		var ve *VerificationError
		if !errors.As(err, &ve) || ve.Reason != FailureUDIDMismatch {
			t.Fatalf("VerifyStatus mismatch error = %v, want udid_mismatch", err)
		}
	}

	sid, err := cl.CreateSession(ctx)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	win, err := cl.WindowSize(ctx, sid)
	if err != nil || win.Width != 402 || win.Height != 874 {
		t.Fatalf("WindowSize = (%+v, %v), want 402x874", win, err)
	}
	if err := cl.ApplyMJPEGSettings(ctx, sid, PresetForPath(tunnel.PathRelay)); err != nil {
		t.Fatalf("ApplyMJPEGSettings: %v", err)
	}
	if err := cl.PerformActions(ctx, sid, []PointerStep{
		{Kind: "pointerMove", X: 9999, Y: -50, DurationMS: 0},
		{Kind: "pointerDown"},
		{Kind: "pause", DurationMS: 99999}, // clamped to 2000ms
		{Kind: "pointerUp"},
	}, win); err != nil {
		t.Fatalf("PerformActions: %v", err)
	}
	for _, btn := range []Button{ButtonHome, ButtonVolumeUp, ButtonVolumeDown} {
		if err := cl.PressButton(ctx, sid, btn); err != nil {
			t.Fatalf("PressButton(%s): %v", btn, err)
		}
	}
	if err := cl.Lock(ctx, sid); err != nil {
		t.Fatalf("Lock: %v", err)
	}
	if err := cl.Unlock(ctx, sid); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if err := cl.Keys(ctx, sid, "hello 世界"); err != nil {
		t.Fatalf("Keys: %v", err)
	}
	// Normal release sends DELETE /session/{sid} before close.
	if err := cl.Close(true, sid); err != nil {
		t.Fatalf("Close(normalRelease=true): %v", err)
	}
	if fake.deleteCalls.Load() != 1 {
		t.Fatalf("normal release DELETE /session count = %d, want 1", fake.deleteCalls.Load())
	}

	// Verify coordinate clamping & pause cap in the actual body sent to fake WDA.
	fake.mu.Lock()
	reqs := append([]recordedReq(nil), fake.reqs...)
	fake.mu.Unlock()
	foundClampedActions := false
	for _, r := range reqs {
		reqObj, _ := http.NewRequest(r.Method, "http://127.0.0.1"+r.Path, nil)
		if err := ValidateOutboundRequest(reqObj); err != nil {
			t.Fatalf("recorded WDA request %s %s failed allowlist check: %v", r.Method, r.Path, err)
		}
		if strings.HasSuffix(r.Path, "/actions") {
			if !strings.Contains(r.Body, `"x":402`) || !strings.Contains(r.Body, `"y":0`) || !strings.Contains(r.Body, `"duration":2000`) {
				t.Fatalf("expected clamped coordinates (402,0) and capped pause (2000), got %s", r.Body)
			}
			foundClampedActions = true
		}
	}
	if !foundClampedActions {
		t.Fatal("missing recorded /actions request")
	}

	// Explicitly excluded routes MUST be refused by ValidateOutboundRequest.
	sidOK := "7138B34B-8831-4DF3-A797-18E33797973D"
	forbidden := [][2]string{
		{"GET", "/source"},
		{"GET", "/session/" + sidOK + "/source"},
		{"POST", "/session/" + sidOK + "/element"},
		{"POST", "/session/" + sidOK + "/elements"},
		{"POST", "/session/" + sidOK + "/element/abc/click"},
		{"GET", "/screenshot"},
		{"GET", "/session/" + sidOK + "/screenshot"},
		{"POST", "/session/" + sidOK + "/wda/touch/perform"},
		{"POST", "/session/" + sidOK + "/wda/apps/launch"},
		{"POST", "/session/" + sidOK + "/wda/apps/terminate"},
		{"POST", "/session/" + sidOK + "/wda/setPasteboard"},
		{"POST", "/session/" + sidOK + "/wda/getPasteboard"},
		{"POST", "/session/" + sidOK + "/url"},
		{"POST", "/session/" + sidOK + "/wda/siri/activate"},
		{"POST", "/session/" + sidOK + "/execute/sync"},
		{"GET", "/wda/shutdown"},
		{"GET", "/status?foo=bar"},
		{"GET", "/session/../status"},
		{"POST", "/session/" + sidOK + "/wda/lock?extra=1"},
		{"DELETE", "/status"},
	}
	for _, tc := range forbidden {
		u, err := url.Parse("http://127.0.0.1" + tc[1])
		if err != nil {
			continue
		}
		req := &http.Request{Method: tc[0], URL: u}
		if err := ValidateOutboundRequest(req); err == nil {
			t.Fatalf("forbidden route %s %s was NOT refused", tc[0], tc[1])
		}
	}

	// Session ID regex checks.
	for _, badSID := range []string{"", "short", strings.Repeat("a", 65), "12345678/../../source", "12345678?x=1", "1234 5678", "12345678%2fsource", "bad_under_score"} {
		if ValidateSessionID(badSID) == nil {
			t.Fatalf("bad session ID %q passed ValidateSessionID", badSID)
		}
	}

	// Input caps and disallowed buttons/actions.
	if _, err := encodePressButton(Button("siri")); err == nil {
		t.Fatal("expected disallowed button to fail")
	}
	if _, err := encodeKeys(""); err == nil {
		t.Fatal("expected empty keys text to fail")
	}
	if _, err := encodeKeys(strings.Repeat("a", MaxTextBytes+1)); err == nil {
		t.Fatal("expected >300 byte keys text to fail")
	}
	if _, err := encodeKeys("bad\x00nul"); err == nil {
		t.Fatal("expected NUL byte in keys text to fail")
	}
	if _, err := encodeKeys(string([]byte{0xff, 0xfe})); err == nil {
		t.Fatal("expected invalid UTF-8 keys text to fail")
	}
	if _, err := encodeTouchActions([]PointerStep{{Kind: "keyDown"}}, win); err == nil {
		t.Fatal("expected non-touch W3C action kind to fail")
	}

	// Path presets (spec §6).
	if p := PresetForPath(tunnel.PathDirectLAN); p != (MJPEGSettings{Framerate: 30, Quality: 60, ScalingFactor: 50}) {
		t.Fatalf("direct_lan preset = %+v", p)
	}
	if p := PresetForPath(tunnel.PathDirectP2P); p != (MJPEGSettings{Framerate: 20, Quality: 45, ScalingFactor: 50}) {
		t.Fatalf("direct_p2p preset = %+v", p)
	}
	for _, pk := range []tunnel.PathKind{tunnel.PathTurnUDP, tunnel.PathRelay, ""} {
		if p := PresetForPath(pk); p != (MJPEGSettings{Framerate: 8, Quality: 30, ScalingFactor: 33}) {
			t.Fatalf("path %q preset = %+v, want 8/30/33", pk, p)
		}
	}
}

func FuzzWDAAllowlistNeverEscapesTemplates(f *testing.F) {
	f.Add("7138B34B-8831-4DF3-A797-18E33797973D", "home", "hello", int32(100), int32(200), 50)
	f.Add("../../source", "siri", strings.Repeat("x", 400), int32(-999), int32(99999), 99999)
	f.Add("12345678", "volumeUp", "a\x00b", int32(0), int32(0), -10)
	f.Fuzz(func(t *testing.T, sid, btn, text string, x, y int32, durMS int) {
		win := WindowSize{Width: 390, Height: 844}
		if body, err := encodePressButton(Button(btn)); err == nil {
			if req, rerr := buildTemplateRequest(context.Background(), "http://127.0.0.1:8100", tmplPressButton, sid, body); rerr == nil {
				if err := ValidateOutboundRequest(req); err != nil {
					t.Fatalf("pressButton built invalid request: %v", err)
				}
			}
		}
		if body, err := encodeKeys(text); err == nil {
			if req, rerr := buildTemplateRequest(context.Background(), "http://127.0.0.1:8100", tmplKeys, sid, body); rerr == nil {
				if err := ValidateOutboundRequest(req); err != nil {
					t.Fatalf("keys built invalid request: %v", err)
				}
			}
		}
		now := time.Unix(1700000000, 0)
		pts := []Point{{X: x, Y: y, At: now}, {X: x + 20, Y: y + 20, At: now.Add(time.Duration(clampInt(durMS, 0, 5000)) * time.Millisecond)}}
		if cg, err := CompilePointerGesture(pts, 1170, 2532, win); err == nil {
			if body, berr := encodeTouchActions(cg.Steps, win); berr == nil {
				if req, rerr := buildTemplateRequest(context.Background(), "http://127.0.0.1:8100", tmplActions, sid, body); rerr == nil {
					if err := ValidateOutboundRequest(req); err != nil {
						t.Fatalf("actions built invalid request: %v", err)
					}
				}
			}
		}
	})
}

func TestGestureCoalescerAndLatestQueue(t *testing.T) {
	win := WindowSize{Width: 400, Height: 800}
	t0 := time.Unix(1700000000, 0)

	// Tap: <8px travel and <180ms.
	tap, err := CompilePointerGesture([]Point{
		{X: 200, Y: 400, At: t0},
		{X: 203, Y: 404, At: t0.Add(60 * time.Millisecond)},
	}, 800, 1600, win)
	if err != nil || tap.Kind != GestureTap || len(tap.Steps) != 4 {
		t.Fatalf("tap = (%+v, %v)", tap, err)
	}
	if tap.Steps[0].X != 100 || tap.Steps[0].Y != 200 {
		t.Fatalf("tap scaled coords = (%d,%d), want (100,200)", tap.Steps[0].X, tap.Steps[0].Y)
	}

	// Long press: >=350ms, <8px travel, pause capped at 2000ms.
	lp, err := CompilePointerGesture([]Point{
		{X: 400, Y: 800, At: t0},
		{X: 402, Y: 801, At: t0.Add(5 * time.Second)},
	}, 800, 1600, win)
	if err != nil || lp.Kind != GestureLongPress || lp.Steps[2].DurationMS != MaxPauseMS {
		t.Fatalf("long press = (%+v, %v)", lp, err)
	}

	// Swipe with 2 raw points -> resampled to 3 waypoints (3 pointerMoves + down + up = 5 steps).
	sw2, err := CompilePointerGesture([]Point{
		{X: 100, Y: 1400, At: t0},
		{X: 100, Y: 200, At: t0.Add(300 * time.Millisecond)},
	}, 800, 1600, win)
	if err != nil || sw2.Kind != GestureSwipe {
		t.Fatalf("swipe(2) = (%+v, %v)", sw2, err)
	}
	moveCount := 0
	for _, s := range sw2.Steps {
		if s.Kind == "pointerMove" {
			moveCount++
		}
	}
	if moveCount < SwipeMinWaypoints || moveCount > SwipeMaxWaypoints {
		t.Fatalf("swipe(2) waypoints = %d, want in [%d,%d]", moveCount, SwipeMinWaypoints, SwipeMaxWaypoints)
	}

	// Swipe with 80 raw moves -> resampled to <= 6 waypoints.
	many := make([]Point, 80)
	for i := range many {
		many[i] = Point{X: int32(100 + i*5), Y: int32(1400 - i*10), At: t0.Add(time.Duration(i*5) * time.Millisecond)}
	}
	sw80, err := CompilePointerGesture(many, 800, 1600, win)
	if err != nil || sw80.Kind != GestureSwipe {
		t.Fatalf("swipe(80) = (%+v, %v)", sw80, err)
	}
	moveCount = 0
	for _, s := range sw80.Steps {
		if s.Kind == "pointerMove" {
			moveCount++
		}
	}
	if moveCount < SwipeMinWaypoints || moveCount > SwipeMaxWaypoints {
		t.Fatalf("swipe(80) waypoints = %d, want in [%d,%d]", moveCount, SwipeMinWaypoints, SwipeMaxWaypoints)
	}

	// Latest-gesture single-flight queue: while gesture 1 runs, gesture 2 is
	// superseded by gesture 3, while discrete commands are preserved.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := NewInputQueue(ctx)
	defer q.Close(nil)

	started1 := make(chan struct{})
	release1 := make(chan struct{})
	var ran []string
	var ranMu sync.Mutex

	c1 := q.SubmitGesture(func(context.Context) error {
		close(started1)
		<-release1
		ranMu.Lock()
		ran = append(ran, "g1")
		ranMu.Unlock()
		return nil
	})
	<-started1

	c2 := q.SubmitGesture(func(context.Context) error {
		ranMu.Lock()
		ran = append(ran, "g2")
		ranMu.Unlock()
		return nil
	})
	c3 := q.SubmitGesture(func(context.Context) error {
		ranMu.Lock()
		ran = append(ran, "g3")
		ranMu.Unlock()
		return nil
	})
	cDisc := q.SubmitDiscrete(func(context.Context) error {
		ranMu.Lock()
		ran = append(ran, "home")
		ranMu.Unlock()
		return nil
	})

	if err := <-c2; envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("superseded gesture err = %v, want superseded", err)
	}
	close(release1)
	if err := <-c1; err != nil {
		t.Fatalf("g1 err = %v", err)
	}
	if err := <-cDisc; err != nil {
		t.Fatalf("discrete err = %v", err)
	}
	if err := <-c3; err != nil {
		t.Fatalf("g3 err = %v", err)
	}
	ranMu.Lock()
	gotOrder := strings.Join(ran, ",")
	ranMu.Unlock()
	if gotOrder != "g1,home,g3" {
		t.Fatalf("execution order = %q, want g1,home,g3", gotOrder)
	}
}

func TestMJPEGStreamReaderAndJPEGDimensions(t *testing.T) {
	img1 := makeTestJPEG(t, 160, 320, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	img2 := makeTestJPEG(t, 320, 160, color.RGBA{R: 0, G: 0, B: 255, A: 255})

	w, h, ok := ParseJPEGDimensions(img1)
	if !ok || w != 160 || h != 320 {
		t.Fatalf("ParseJPEGDimensions(img1) = (%d,%d,%v), want 160x320", w, h, ok)
	}
	w, h, ok = ParseJPEGDimensions(img2)
	if !ok || w != 320 || h != 160 {
		t.Fatalf("ParseJPEGDimensions(img2) = (%d,%d,%v), want 320x160", w, h, ok)
	}

	// Build a WDA-exact multipart stream (`boundary=--BoundaryString`, parts `--BoundaryString`).
	var stream bytes.Buffer
	stream.WriteString("HTTP/1.0 200 OK\r\nServer: WDA MJPEG Server\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
	fmt.Fprintf(&stream, "--BoundaryString\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(img1))
	stream.Write(img1)
	stream.WriteString("\r\n\r\n")
	fmt.Fprintf(&stream, "--BoundaryString\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(img2))
	stream.Write(img2)
	stream.WriteString("\r\n\r\n--BoundaryString--\r\n")

	var got []JPEGFrame
	err := ReadMJPEGStream(context.Background(), &stream, func(f JPEGFrame) bool {
		got = append(got, f)
		return true
	})
	if err != nil {
		t.Fatalf("ReadMJPEGStream: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d frames, want 2", len(got))
	}
	if got[0].Width != 160 || got[0].Height != 320 || !bytes.Equal(got[0].Data, img1) {
		t.Fatalf("frame 0 mismatch: %dx%d", got[0].Width, got[0].Height)
	}
	if got[1].Width != 320 || got[1].Height != 160 || !bytes.Equal(got[1].Data, img2) {
		t.Fatalf("frame 1 mismatch: %dx%d", got[1].Width, got[1].Height)
	}
}

type wireAuditConn struct {
	net.Conn
	afterBarrier *atomic.Bool
	postTxBytes  *atomic.Int64
	postRxBytes  *atomic.Int64
}

func (w *wireAuditConn) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if n > 0 && w.afterBarrier.Load() {
		w.postRxBytes.Add(int64(n))
	}
	return n, err
}

func (w *wireAuditConn) Write(p []byte) (int, error) {
	if len(p) > 0 && w.afterBarrier.Load() {
		w.postTxBytes.Add(int64(len(p)))
	}
	n, err := w.Conn.Write(p)
	if n > 0 && w.afterBarrier.Load() {
		w.postTxBytes.Add(int64(n))
	}
	return n, err
}

// TestMatrixW3OwnerStop1000Runs verifies matrix row W3:
// >= 1000 -race runs with random-offset Owner Stop during active WDA /actions
// and MJPEG streaming complete in <= 500 ms with 0 post-barrier bytes to or
// from WDA and zero WDA requests (including no DELETE /session) after the barrier.
func TestMatrixW3OwnerStop1000Runs(t *testing.T) {
	jpegFrame := makeTestJPEG(t, 64, 64, color.RGBA{R: 100, G: 150, B: 200, A: 255})
	fake := startFakeWDAServer(t, "ds-w3-token", jpegFrame)
	win := WindowSize{Width: 402, Height: 874}
	sid := fake.sessionID

	const iterations = 1000
	rng := rand.New(rand.NewSource(42))
	var maxBarrier time.Duration

	for i := 0; i < iterations; i++ {
		var afterBarrier atomic.Bool
		var postTxBytes, postRxBytes atomic.Int64
		fake.deleteCalls.Store(0)

		gate := session.NewGate(nil)
		cl, err := NewClient(Endpoint{
			IsSimulator:    true,
			WDAPort:        fake.httpPort,
			MJPEGPort:      fake.mjpegPort,
			RequestTimeout: 2 * time.Second,
			Gate:           gate,
			wrapConn: func(nc net.Conn) net.Conn {
				return &wireAuditConn{
					Conn:         nc,
					afterBarrier: &afterBarrier,
					postTxBytes:  &postTxBytes,
					postRxBytes:  &postRxBytes,
				}
			},
		})
		if err != nil {
			t.Fatalf("iter %d NewClient: %v", i, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var postBarrierFrames atomic.Int64
		var wg sync.WaitGroup

		// Stream MJPEG concurrently to cover both active MJPEG and startup races.
		if i%5 == 0 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = cl.StreamMJPEG(ctx, func(JPEGFrame) bool {
					if afterBarrier.Load() {
						postBarrierFrames.Add(1)
					}
					return true
				})
			}()
		}

		// Issue concurrent WDA /actions requests.
		wg.Add(1)
		go func() {
			defer wg.Done()
			steps := []PointerStep{
				{Kind: "pointerMove", X: 100, Y: 200, DurationMS: 0},
				{Kind: "pointerDown"},
				{Kind: "pause", DurationMS: 20},
				{Kind: "pointerUp"},
			}
			for j := 0; j < 3; j++ {
				if err := cl.PerformActions(ctx, sid, steps, win); err != nil {
					return
				}
			}
		}()

		// Random offset 0..2 ms before Owner Stop.
		if d := time.Duration(rng.Intn(2000)) * time.Microsecond; d > 0 {
			time.Sleep(d)
		}

		t0 := time.Now()
		_ = gate.Revoke(envelope.CodePreempted)
		barrierDur := time.Since(t0)
		afterBarrier.Store(true)
		if barrierDur > maxBarrier {
			maxBarrier = barrierDur
		}
		if barrierDur > 500*time.Millisecond {
			cancel()
			wg.Wait()
			t.Fatalf("iter %d barrier took %s (> 500ms)", i, barrierDur)
		}

		// Calling Close(true, sid) after Stop MUST NOT send DELETE /session.
		_ = cl.Close(true, sid)
		// Attempted post-barrier WDA calls MUST fail locally with zero wire I/O.
		if err := cl.PressButton(ctx, sid, ButtonHome); err == nil {
			cancel()
			wg.Wait()
			t.Fatalf("iter %d post-barrier PressButton succeeded unexpectedly", i)
		}
		if err := cl.DeleteSession(ctx, sid); err == nil {
			cancel()
			wg.Wait()
			t.Fatalf("iter %d post-barrier DeleteSession succeeded unexpectedly", i)
		}

		cancel()
		wg.Wait()

		if got := fake.deleteCalls.Load(); got != 0 {
			t.Fatalf("iter %d DELETE /session sent %d times on Owner Stop (want 0)", i, got)
		}
		if got := postTxBytes.Load(); got != 0 {
			t.Fatalf("iter %d wrote %d post-barrier bytes to WDA (want 0)", i, got)
		}
		if got := postRxBytes.Load(); got != 0 {
			t.Fatalf("iter %d read %d post-barrier bytes from WDA (want 0)", i, got)
		}
		if got := postBarrierFrames.Load(); got != 0 {
			t.Fatalf("iter %d delivered %d post-barrier MJPEG frames (want 0)", i, got)
		}
	}
	t.Logf("W3 WDA Owner Stop %d iterations passed; max barrier=%s", iterations, maxBarrier)
}
