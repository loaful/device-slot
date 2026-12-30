package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

func TestScreenShotJSONReportsDeviceDimensions(t *testing.T) {
	// Landscape 64x48 scaled frame with portrait 1179x2556 physical display ->
	// screen shot reports width=64, height=48 AND device_width=2556, device_height=1179.
	wantJPEG := makeCLITestJPEG(t, 64, 48)
	host, err := screen.NewIOSHostScreen(screen.IOSScreenConfig{
		WDA:          cliFakeMJPEGSource{wantJPEG},
		SessionID:    "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:       screen.RightsInteract,
		DeviceKind:   screen.DeviceKindSimulator,
		DeviceName:   "iPhone 16 Pro",
		Window:       wda.WindowSize{Width: 64, Height: 48},
		DeviceWidth:  1179,
		DeviceHeight: 2556,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close(envelope.CodePreempted)

	sockDir, err := os.MkdirTemp("/tmp", "ds-shotdims-")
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
	pngPath := filepath.Join(outDir, "shot.png")

	var stdout, stderr bytes.Buffer
	code := Execute(dsReg, Process{
		Argv0:   "device-slot",
		Args:    []string{"screen", "shot", "--json", "--socket", sockPath, "-o", pngPath},
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &stdout, Err: &stderr},
		Getenv:  func(k string) string { return "" },
		Cwd:     outDir,
		Home:    outDir,
	})
	if code != 0 {
		t.Fatalf("screen shot --json exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var env struct {
		OK   bool             `json:"ok"`
		Data screenShotResult `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal json: %v\nraw=%s", err, stdout.String())
	}
	if !env.OK {
		t.Fatalf("expected ok=true, got %s", stdout.String())
	}
	if env.Data.Width != 64 || env.Data.Height != 48 {
		t.Fatalf("frame dims = %dx%d, want 64x48", env.Data.Width, env.Data.Height)
	}
	if env.Data.DeviceWidth != 2556 || env.Data.DeviceHeight != 1179 {
		t.Fatalf("device dims = %dx%d, want 2556x1179", env.Data.DeviceWidth, env.Data.DeviceHeight)
	}

	// Text output also displays both frame and physical device dimensions.
	var textOut, textErr bytes.Buffer
	textPath := filepath.Join(outDir, "shot-text.png")
	code = Execute(dsReg, Process{
		Argv0:   "device-slot",
		Args:    []string{"screen", "shot", "--socket", sockPath, "-o", textPath},
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &textOut, Err: &textErr, OutTTY: true},
		Getenv:  func(k string) string { return "" },
		Cwd:     outDir,
		Home:    outDir,
	})
	if code != 0 {
		t.Fatalf("screen shot text exit=%d stderr=%s", code, textErr.String())
	}
	if !strings.Contains(textOut.String(), "64x48, device 2556x1179") {
		t.Fatalf("expected text output to include frame and device dims, got %q", textOut.String())
	}
}

func TestRemoteADBGuardrailsEndToEnd(t *testing.T) {
	var upstreamDials atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			upstreamDials.Add(1)
			go func(conn net.Conn) {
				defer conn.Close()
				req1, err := adbproto.ReadMessage(conn)
				if err != nil || !strings.HasPrefix(req1, "host:tport:serial:") {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 7)
				req2, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				switch {
				case strings.HasPrefix(req2, "abb_exec:package\x00install"):
					_, _ = conn.Write([]byte("Failure [INSTALL_FAILED_USER_RESTRICTED: Install canceled by user]\n"))
				case strings.Contains(req2, "logcat"):
					_, _ = conn.Write([]byte("01-01 00:00:00.000 I/Test: bounded dump\n"))
				default:
					_, _ = conn.Write([]byte("ok\n"))
				}
			}(c)
		}
	}()

	caps := tunnel.Capabilities{
		Profile:      tunnel.ProfileFull,
		AllowForward: true,
		AllowReverse: true,
	}
	policy := adbcap.PolicyFor(caps)
	now := time.Now()
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   "sl-guard-e2e",
			Serial:    "SER-GUARD-1",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Policy: policy,
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", ln.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Revoke(envelope.CodePreempted)

	stateDir, err := os.MkdirTemp("/tmp", "ds-guard-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	var restrictedEvents atomic.Int32
	var lastRestrictedService string
	adapter, err := adbadapter.Start(adbadapter.Config{
		Session:  bridge,
		Policy:   policy,
		StateDir: stateDir,
		OnInstallUserRestricted: func(svc string) {
			restrictedEvents.Add(1)
			lastRestrictedService = svc
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()

	runDeviceReq := func(service string) (ok bool, payload string) {
		conn, err := net.Dial("unix", adapter.SocketPath())
		if err != nil {
			t.Fatalf("dial adapter: %v", err)
		}
		defer conn.Close()
		if err := adbproto.SendRequest(conn, "host:transport:SER-GUARD-1"); err != nil {
			t.Fatalf("transport: %v", err)
		}
		if err := adbproto.WriteMessage(conn, service); err != nil {
			t.Fatalf("write service: %v", err)
		}
		var status [4]byte
		if _, err := io.ReadFull(conn, status[:]); err != nil {
			t.Fatalf("read status: %v", err)
		}
		if string(status[:]) == "FAIL" {
			msg, err := adbproto.ReadMessage(conn)
			if err != nil {
				t.Fatalf("read fail msg: %v", err)
			}
			return false, msg
		}
		if string(status[:]) != "OKAY" {
			t.Fatalf("unexpected status %q", string(status[:]))
		}
		body, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return true, string(body)
	}

	// 1. Unbounded remote `adb logcat` is rejected before dialing upstream.
	ok, msg := runDeviceReq(`shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat`)
	if ok {
		t.Fatalf("expected unbounded logcat to fail, got OKAY: %q", msg)
	}
	if !strings.Contains(msg, "service_not_allowed") || !strings.Contains(msg, "-d") {
		t.Fatalf("expected service_not_allowed with -d hint, got %q", msg)
	}
	if upstreamDials.Load() != 0 {
		t.Fatalf("unbounded logcat must be rejected before dialing upstream, got %d dials", upstreamDials.Load())
	}

	// 2. Bounded `adb logcat -d` succeeds cleanly.
	ok, body := runDeviceReq(`shell,v2,raw:export ANDROID_LOG_TAGS=""; exec logcat -d`)
	if !ok || !strings.Contains(body, "bounded dump") {
		t.Fatalf("expected bounded logcat -d to succeed, ok=%v body=%q", ok, body)
	}

	// 3. Package install hitting INSTALL_FAILED_USER_RESTRICTED surfaces hint on
	// stream AND triggers the non-retryable adapter callback once.
	installSvc := "abb_exec:package\x00install\x00-S\x0010"
	ok, body = runDeviceReq(installSvc)
	if !ok {
		t.Fatalf("expected install service stream to open, got FAIL: %q", body)
	}
	if !strings.Contains(body, adbproto.InstallUserRestrictedToken) {
		t.Fatalf("expected original token in install output, got %q", body)
	}
	if !strings.Contains(body, "device_prompt_required") || !strings.Contains(body, "retryable=false") {
		t.Fatalf("expected non-retryable device_prompt_required hint on stream, got %q", body)
	}
	if restrictedEvents.Load() != 1 || lastRestrictedService != installSvc {
		t.Fatalf("expected OnInstallUserRestricted fired once for %q, got count=%d svc=%q", installSvc, restrictedEvents.Load(), lastRestrictedService)
	}
}

func TestInstallRestrictedAsyncSinkDoesNotBlockADBReplyOrClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				req1, err := adbproto.ReadMessage(conn)
				if err != nil || !strings.HasPrefix(req1, "host:tport:serial:") {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 8)
				if _, err := adbproto.ReadMessage(conn); err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				_, _ = conn.Write([]byte("Failure [INSTALL_FAILED_USER_RESTRICTED: blocked]\n"))
			}(c)
		}
	}()

	policy := adbcap.PolicyFor(tunnel.Capabilities{Profile: tunnel.ProfileFull})
	now := time.Now()
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:   "sl-guard-stall",
			Serial:    "SER-STALL-1",
			Fence:     1,
			Profile:   adbproto.ProfileFull,
			ExpiresAt: now.Add(5 * time.Minute),
		},
		Policy: policy,
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", ln.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Revoke(envelope.CodePreempted)

	stateDir, err := os.MkdirTemp("/tmp", "ds-guard-stall-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })

	// Completely undrained stderr pipe: synchronous writes would deadlock both
	// ADB reply forwarding and adapter.Close().
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()

	sink := newAsyncStderrSink(func(ev any) {
		raw, _ := json.Marshal(ev)
		_, _ = pw.Write(append(raw, '\n'))
	}, 2)
	defer sink.close()

	adapter, err := adbadapter.Start(adbadapter.Config{
		Session:  bridge,
		Policy:   policy,
		StateDir: stateDir,
		OnInstallUserRestricted: func(svc string) {
			sink.emit(map[string]any{"event": "device_prompt_required", "service": svc})
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Send multiple installs while stderr is completely wedged.
	for i := 0; i < 4; i++ {
		conn, err := net.Dial("unix", adapter.SocketPath())
		if err != nil {
			t.Fatalf("dial adapter: %v", err)
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if err := adbproto.SendRequest(conn, "host:transport:SER-STALL-1"); err != nil {
			t.Fatalf("transport: %v", err)
		}
		if err := adbproto.SendRequest(conn, "abb_exec:package\x00install\x00-S\x0010"); err != nil {
			t.Fatalf("install req: %v", err)
		}
		body, err := io.ReadAll(conn)
		_ = conn.Close()
		if err != nil {
			t.Fatalf("read install reply under blocked stderr: %v", err)
		}
		if !strings.Contains(string(body), adbproto.InstallUserRestrictedHint) {
			t.Fatalf("expected inline hint despite blocked stderr, got %q", string(body))
		}
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- adapter.Close() }()
	select {
	case cerr := <-closeDone:
		if cerr != nil {
			t.Fatalf("adapter.Close: %v", cerr)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("adapter.Close deadlocked on blocked stderr pipe")
	}
}
