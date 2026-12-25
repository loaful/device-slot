package ioshost

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
)

var (
	red    = color.RGBA{220, 30, 30, 255}
	green  = color.RGBA{30, 200, 30, 255}
	blue   = color.RGBA{30, 30, 220, 255}
	yellow = color.RGBA{220, 220, 30, 255}
)

// quarters is a JPEG of w x h with a colour in each quarter: red and green above
// blue and yellow, as they are stored. orientation goes into its EXIF.
func quarters(t *testing.T, w, h int, orientation byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, [2][2]color.RGBA{{red, green}, {blue, yellow}}[y*2/h][x*2/w])
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	exif := append([]byte("Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00"), orientation, 0, 0, 0, 0, 0, 0)
	out := append([]byte{0xFF, 0xD8, 0xFF, 0xE1}, binary.BigEndian.AppendUint16(nil, uint16(len(exif)+2))...)
	return append(append(out, exif...), b.Bytes()[2:]...)
}

// decode returns the colours in the middle of the quarters of a keyframe, from
// the top left by rows.
func decode(t *testing.T, ffmpeg string, f screen.EncodedFrame) (out [4]color.RGBA) {
	t.Helper()
	cmd := exec.Command(ffmpeg, "-v", "error", "-f", "h264", "-i", "pipe:0", "-frames:v", "1", "-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1")
	cmd.Stdin = bytes.NewReader(append(bytes.Clone(f.Config), f.Data...))
	raw, err := cmd.Output()
	w, h := int(f.Width), int(f.Height)
	if err != nil || len(raw) != w*h*3 {
		t.Fatalf("decode %dx%d: %d bytes, %v", w, h, len(raw), err)
	}
	for i := range out {
		at := ((h/4+i/2*(h/2))*w + w/4 + i%2*(w/2)) * 3
		out[i] = color.RGBA{raw[at], raw[at+1], raw[at+2], 255}
	}
	return out
}

func near(a, b color.RGBA) bool {
	d := func(x, y uint8) bool { return max(x, y)-min(x, y) < 30 }
	return d(a.R, b.R) && d(a.G, b.G) && d(a.B, b.B)
}

// The real helper turns each picture upright, as its EXIF says, keeps it within
// the ceiling and in its colours, and begins a new configuration with its size.
func TestVideoHelperEncodes(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("compiles the video helper")
	}
	if err := exec.Command("/usr/bin/xcrun", "--sdk", "macosx", "--find", "swiftc").Run(); err != nil {
		t.Skip("no swiftc")
	}
	ffmpeg, _ := exec.LookPath("ffmpeg")
	helper, err := ios.Runner{}.BuildVideoHelper(context.Background(), os.Getenv, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w := newFeedWDA()
	enc, err := wdaVideo{wda: w, helper: helper, procs: ios.NewProcessTracker()}.Start(context.Background(), relayOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	next := func() screen.EncodedFrame {
		t.Helper()
		watch := time.AfterFunc(20*time.Second, enc.Close)
		defer watch.Stop()
		f, err := enc.Next()
		if err != nil {
			t.Fatal(err)
		}
		if f.Key != (len(f.Config) > 0) || !bytes.HasPrefix(f.Data, []byte{0, 0, 0, 1}) {
			t.Fatalf("key %v, config % x, data % x", f.Key, f.Config, f.Data[:min(8, len(f.Data))])
		}
		return f
	}

	for i, want := range [][4]color.RGBA{
		{red, green, blue, yellow},
		{green, red, yellow, blue},
		{yellow, blue, green, red},
		{blue, yellow, red, green},
		{red, blue, green, yellow},
		{blue, red, yellow, green},
		{yellow, green, blue, red},
		{green, yellow, red, blue},
	} {
		// The size differs each time, so each is a keyframe of its own.
		pw, ph := 200+4*i, 400
		w.pics <- quarters(t, pw, ph, byte(i+1))
		if i >= 4 {
			pw, ph = ph, pw
		}
		f := next()
		if !f.Key || int(f.Width) != pw || int(f.Height) != ph {
			t.Fatalf("orientation %d: %dx%d, key %v, want %dx%d", i+1, f.Width, f.Height, f.Key, pw, ph)
		}
		if ffmpeg == "" {
			continue
		}
		for q, got := range decode(t, ffmpeg, f) {
			if !near(got, want[q]) {
				t.Errorf("orientation %d, quarter %d: %v, want %v", i+1, q, got, want[q])
			}
		}
	}

	w.pics <- quarters(t, 1001, 2101, 1) // above the ceiling, and odd
	if f := next(); f.Width != 486 || f.Height != 1024 {
		t.Errorf("a large picture is %dx%d", f.Width, f.Height)
	}
	w.pics <- quarters(t, 1001, 2101, 3)
	if f := next(); f.Key {
		t.Error("a picture of the same size is a keyframe")
	}
	enc.KeyFrame()
	if f := next(); !f.Key {
		t.Error("no keyframe of a still screen")
	}
	if ffmpeg == "" {
		t.Log("no ffmpeg: the pictures were not looked at")
	}
}
