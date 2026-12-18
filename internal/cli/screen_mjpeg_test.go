package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/wda"
)

type cliFakeMJPEGSource struct{}

func (cliFakeMJPEGSource) StreamMJPEG(ctx context.Context, _ func(wda.JPEGFrame) bool) error {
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
	mjpegSess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
		Source:     cliFakeMJPEGSource{},
		SessionID:  "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:     screen.RightsInteract,
		DeviceKind: screen.DeviceKindSimulator,
		DeviceName: "iPhone 16 Pro",
		Window:     wda.WindowSize{Width: 64, Height: 48},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mjpegSess.Close()

	wantJPEG := makeCLITestJPEG(t, 64, 48)
	mjpegSess.IngestFrame(wda.JPEGFrame{Data: wantJPEG})

	sockDir, err := os.MkdirTemp("/tmp", "ds-mjpeg-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "screen.sock")
	srv, err := screen.StartMJPEGSocketServer("", "", sockPath, mjpegSess)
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
