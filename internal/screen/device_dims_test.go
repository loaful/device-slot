package screen

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

func TestParseWMSize(t *testing.T) {
	cases := []struct {
		name  string
		out   string
		wantW uint32
		wantH uint32
	}{
		{"physical only", "Physical size: 1080x2400\n", 1080, 2400},
		{"override preferred over physical", "Physical size: 1440x3120\r\nOverride size: 1080x2340\r\n", 1080, 2340},
		{"empty output", "", 0, 0},
		{"malformed output", "Physical size: badx100\n", 0, 0},
		{"zero dimension rejected", "Physical size: 0x2400\n", 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, h := parseWMSize(tc.out)
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("parseWMSize(%q) = (%d, %d), want (%d, %d)", tc.out, w, h, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestAlignDeviceDims(t *testing.T) {
	if w, h := alignDeviceDims(1080, 2400, 540, 1200); w != 1080 || h != 2400 {
		t.Fatalf("portrait aligned got (%d, %d), want (1080, 2400)", w, h)
	}
	if w, h := alignDeviceDims(1080, 2400, 1200, 540); w != 2400 || h != 1080 {
		t.Fatalf("landscape aligned got (%d, %d), want (2400, 1080)", w, h)
	}
	if w, h := alignDeviceDims(0, 0, 1200, 540); w != 0 || h != 0 {
		t.Fatalf("unknown dims should stay (0, 0), got (%d, %d)", w, h)
	}
}

func TestValidateHelloDeviceDims(t *testing.T) {
	base := HelloMessage{
		Protocol:   WireProtocol,
		Rights:     RightsView,
		Codec:      CodecH264,
		Platform:   PlatformAndroid,
		DeviceKind: DeviceKindPhysical,
		Epoch:      1,
		Width:      540,
		Height:     1200,
	}
	if err := ValidateHello(base); err != nil {
		t.Fatalf("expected neither device dim set to be valid: %v", err)
	}

	both := base
	both.DeviceWidth, both.DeviceHeight = 1080, 2400
	if err := ValidateHello(both); err != nil {
		t.Fatalf("expected both device dims set to be valid: %v", err)
	}

	halfW := base
	halfW.DeviceWidth = 1080
	if err := ValidateHello(halfW); err == nil {
		t.Fatalf("expected half-specified device_width to be rejected")
	}

	halfH := base
	halfH.DeviceHeight = 2400
	if err := ValidateHello(halfH); err == nil {
		t.Fatalf("expected half-specified device_height to be rejected")
	}
}

func TestAndroidDeviceDimsAndLegacyCallerHelloCompat(t *testing.T) {
	f := startFakeUpstreamADB(t, "SER-DIMS-1")
	f.initWidth = 540
	f.initHeight = 1200
	f.wmSizeOutput = "Physical size: 1080x2400\n"

	bridge := newTestBridge(t, f, adbproto.FullPolicy(), "sl-dims-1", 1)
	defer bridge.Revoke(envelope.CodePreempted)

	host := NewHostScreen(HostScreenConfig{
		Bridge:         bridge,
		StateDir:       t.TempDir(),
		ConnectTimeout: 5 * time.Second,
	})
	defer host.Close(envelope.CodePreempted)

	// 1. Modern Caller (RemoteProxy sets ReportDeviceSize: true) sees both scaled
	// frame dims and physical device dims in Hello and Shot.
	lanes := NewLocalLanes(host, RightsInteract)
	defer lanes.Close()
	sockDir, err := os.MkdirTemp("/tmp", "ds-dims-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "screen.sock")
	proxy, err := StartRemoteProxy(RemoteProxyConfig{Session: lanes, ExplicitSocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	cl, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cl.Close()

	shot, err := cl.Shot(context.Background(), false)
	if err != nil {
		t.Fatalf("Shot: %v", err)
	}
	if shot.Width != 540 || shot.Height != 1200 {
		t.Fatalf("shot frame dims = %dx%d, want 540x1200", shot.Width, shot.Height)
	}
	if shot.DeviceWidth != 1080 || shot.DeviceHeight != 2400 {
		t.Fatalf("shot device dims = %dx%d, want 1080x2400", shot.DeviceWidth, shot.DeviceHeight)
	}
	_ = cl.Close()
	_ = proxy.Close()
	lanes.Close()

	// 2. Legacy Caller (ReportDeviceSize: false) receives raw Hello JSON WITHOUT
	// device_width / device_height keys so strict older decoders never fail.
	legacyLanes := NewLocalLanes(host, RightsView)
	defer legacyLanes.Close()
	legacyLane, err := legacyLanes.OpenScreen(context.Background(), tunnel.ScreenOpenRequest{
		ReportDeviceSize: false,
	})
	if err != nil {
		t.Fatalf("OpenScreen legacy: %v", err)
	}
	defer legacyLane.Close()

	var rawHello []byte
	for {
		rec, err := ReadRawRecord(legacyLane.Control)
		if err != nil {
			t.Fatalf("read legacy lane record: %v", err)
		}
		if rec.Type == RecordHello {
			rawHello = rec.Body
			break
		}
	}

	if strings.Contains(string(rawHello), "device_width") || strings.Contains(string(rawHello), "device_height") {
		t.Fatalf("legacy caller without ReportDeviceSize must not receive device_width/device_height, got %s", string(rawHello))
	}
	var decoded map[string]any
	if err := json.Unmarshal(rawHello, &decoded); err != nil {
		t.Fatalf("unmarshal legacy hello: %v", err)
	}
	if decoded["width"] != float64(540) || decoded["height"] != float64(1200) {
		t.Fatalf("legacy hello width/height = %v x %v, want 540x1200", decoded["width"], decoded["height"])
	}
}

func TestAndroidDeviceDimsLandscapeAlignment(t *testing.T) {
	f := startFakeUpstreamADB(t, "SER-LAND-1")
	f.initWidth = 1200
	f.initHeight = 540
	f.wmSizeOutput = "Physical size: 1080x2400\nOverride size: 900x2000\n"

	bridge := newTestBridge(t, f, adbproto.FullPolicy(), "sl-land-1", 1)
	defer bridge.Revoke(envelope.CodePreempted)

	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:         bridge,
		StateDir:       t.TempDir(),
		Rights:         RightsView,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close()

	h := sess.Info()
	if h.Width != 1200 || h.Height != 540 {
		t.Fatalf("frame dims = %dx%d, want 1200x540", h.Width, h.Height)
	}
	// Override size 900x2000 rotated to landscape -> 2000x900.
	if h.DeviceWidth != 2000 || h.DeviceHeight != 900 {
		t.Fatalf("device dims = %dx%d, want 2000x900", h.DeviceWidth, h.DeviceHeight)
	}
}

func TestAndroidStartSessionDoesNotBlockOnStalledWMSize(t *testing.T) {
	f := startFakeUpstreamADB(t, "SER-HANG-1")
	f.initWidth = 1080
	f.initHeight = 2400
	hang := make(chan struct{})
	defer close(hang)
	f.wmSizeHang = hang

	bridge := newTestBridge(t, f, adbproto.FullPolicy(), "sl-hang-1", 1)
	defer bridge.Revoke(envelope.CodePreempted)

	start := time.Now()
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:         bridge,
		StateDir:       t.TempDir(),
		Rights:         RightsView,
		ConnectTimeout: 5 * time.Second,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close()

	if elapsed > 400*time.Millisecond {
		t.Fatalf("StartSession blocked on stalled wm size for %v (want <= 400ms)", elapsed)
	}
	h := sess.Info()
	if h.Width != 1080 || h.Height != 2400 {
		t.Fatalf("frame dims = %dx%d, want 1080x2400", h.Width, h.Height)
	}
	if h.DeviceWidth != 0 || h.DeviceHeight != 0 {
		t.Fatalf("stalled wm size should omit device dims, got %dx%d", h.DeviceWidth, h.DeviceHeight)
	}
}

func TestIOSHelloDeviceDimsOrientation(t *testing.T) {
	cfg := IOSScreenConfig{
		Rights:       RightsView,
		DeviceKind:   DeviceKindSimulator,
		DeviceName:   "iPhone 16 Pro",
		Window:       wda.WindowSize{Width: 393, Height: 852},
		DeviceWidth:  1179,
		DeviceHeight: 2556,
	}
	hPort := iosHello(cfg, CodecMJPEG, 1, 589, 1278, 4)
	if hPort.DeviceWidth != 1179 || hPort.DeviceHeight != 2556 {
		t.Fatalf("portrait iosHello device dims = %dx%d, want 1179x2556", hPort.DeviceWidth, hPort.DeviceHeight)
	}
	hLand := iosHello(cfg, CodecMJPEG, 2, 1278, 589, 4)
	if hLand.DeviceWidth != 2556 || hLand.DeviceHeight != 1179 {
		t.Fatalf("landscape iosHello device dims = %dx%d, want 2556x1179", hLand.DeviceWidth, hLand.DeviceHeight)
	}
	_ = io.EOF
}
