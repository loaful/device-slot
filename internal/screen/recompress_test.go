package screen_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// scaledScreenshot is a picture as WebDriverAgent sends it: at quality 90, with
// the orientation in an EXIF segment and the colours in an ICC one.
func scaledScreenshot(t *testing.T, seed uint8) (pic, exif, icc []byte) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 200, 432))
	for y := range 432 {
		for x := range 200 {
			v := uint8(x*7) ^ uint8(y*3) + seed
			img.SetRGBA(x, y, color.RGBA{R: v, G: uint8(x), B: uint8(y), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	segment := func(marker byte, body string) []byte {
		return append([]byte{0xFF, marker, 0, byte(2 + len(body))}, body...)
	}
	// Orientation 6: turned to the right.
	exif = segment(0xE1, "Exif\x00\x00MM\x00*\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	icc = segment(0xE2, "ICC_PROFILE\x00\x01\x01profile")
	b := buf.Bytes()
	pic = append(append(append(append([]byte{}, b[:2]...), exif...), icc...), b[2:]...)
	return pic, exif, icc
}

// TestMovingPictureIsSentSmallWhereBytesAreShort: WebDriverAgent does not go
// below quality 90, so the Host brings a moving picture down to the preset's
// quality on every way but the local network, turned and coloured as it was. It
// follows the way that serves, also when a direct route moves under a capture
// that stays. A picture that stands still and a shot are sent as they came.
func TestMovingPictureIsSentSmallWhereBytesAreShort(t *testing.T) {
	t.Parallel()
	const lan, p2p = tunnel.PathDirectLAN, tunnel.PathDirectP2P
	for _, ways := range [][]tunnel.PathKind{{lan, p2p, lan}, {p2p, lan, p2p}, {tunnel.PathTurnUDP}, {tunnel.PathRelay}} {
		t.Run(string(ways[0]), func(t *testing.T) {
			t.Parallel()
			host := newIOSScreen(t, newFakeMJPEGSource(200, 432), 0)
			lc := serveMJPEGLane(t, host, ways[0])
			lc.hello("1")
			lc.stream()
			next := func() []byte {
				h, f := lc.frame()
				if h.StreamGen != "1" {
					t.Fatalf("the capture restarted: gen %s", h.StreamGen)
				}
				return f.AnnexB
			}
			for i, way := range ways {
				lc.link.SetPath(way)
				pic, exif, icc := scaledScreenshot(t, uint8(i))
				host.IngestForTest(wda.JPEGFrame{Data: pic})
				moving := next()
				if way == lan && !bytes.Equal(moving, pic) {
					t.Errorf("%s: the picture was changed for the local network", way)
				}
				if way != lan && len(moving) > len(pic)/2 {
					t.Errorf("%s: a moving picture of %d bytes was sent as %d", way, len(pic), len(moving))
				}
				if !bytes.Contains(moving, exif) || !bytes.Contains(moving, icc) {
					t.Errorf("%s: the picture lost its orientation or its colours", way)
				}
				if img, err := jpeg.Decode(bytes.NewReader(moving)); err != nil || img.Bounds().Dx() != 200 || img.Bounds().Dy() != 432 {
					t.Errorf("%s: the picture cannot be read: %v", way, err)
				}
				if still := next(); !bytes.Equal(still, pic) {
					t.Errorf("%s: a still picture of %d bytes was sent as %d", way, len(pic), len(still))
				}
				lc.send(screen.RecordControl, screen.ControlMessage{Op: "shot", Nonce: uint64(i + 1), StreamGen: "1"})
				for shot := false; !shot; {
					_, f := lc.frame() // or the still picture again, once a second
					shot = f.Flags&screen.FlagVideoSnapshot != 0
					if !bytes.Equal(f.AnnexB, pic) {
						t.Errorf("%s: a shot (%v) of %d bytes was sent as %d", way, shot, len(pic), len(f.AnnexB))
					}
				}
			}
			_ = lc.end()
		})
	}
}

// TestMJPEGWindowHoldsThePicturesAskedFor: at a round trip of 500 ms the window
// has room for what WebDriverAgent takes until a credit is back, and on the
// relay for no more than it is asked for there. A picture that was given up
// takes no room. A second stream request keeps the window: its size, and what
// is in flight.
func TestMJPEGWindowHoldsThePicturesAskedFor(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path tunnel.PathKind
		want int // (round trip + credit cadence + 50 ms) x rate + 2
	}{{tunnel.PathDirectP2P, 40}, {tunnel.PathRelay, 18}} {
		t.Run(string(tc.path), func(t *testing.T) {
			t.Parallel()
			host := newIOSScreen(t, newFakeMJPEGSource(120, 200), 0)
			lc := serveMJPEGLane(t, host, tc.path)
			lc.link.SetRTT(500 * time.Millisecond)
			lc.hello("1")
			lc.stream()
			seed := byte(0)
			inFlight := 0 // pictures that were taken and not credited
			// next offers a new picture and returns the group that comes, or nil
			// once the Host holds the picture back.
			next := func() tunnel.Group {
				seed++
				host.IngestForTest(wda.JPEGFrame{Data: makeTestJPEG(t, 120, 200, seed)})
				for end := time.Now().Add(time.Minute); time.Now().Before(end); {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
					g, _ := lc.link.AcceptGroup(ctx)
					cancel()
					if g != nil {
						return g
					}
					if host.WindowIsFullForTest(inFlight) {
						return nil
					}
				}
				t.Fatal("a picture was neither sent nor held back")
				return nil
			}
			for i := range tc.want + 1 {
				g := next()
				if g == nil {
					t.Fatalf("no picture after %d were given up", i)
				}
				g.Cancel()
			}
			var seq uint64 // of the last picture
			fill := func() (n int) {
				for ; n < 2*tc.want; n++ {
					g := next()
					if g == nil {
						break // nothing is credited, and the window is full
					}
					var rec screen.RawRecord
					for range 2 { // the hello and the picture
						var err error
						if rec, err = screen.ReadRawRecord(g); err != nil {
							t.Fatal(err)
						}
					}
					g.Cancel()
					inFlight++
					f, err := screen.DecodeVideoRecord(rec.Body)
					if err != nil {
						t.Fatal(err)
					}
					seq = f.Seq
				}
				return n
			}
			if got := fill(); got != tc.want {
				t.Errorf("%d pictures were sent before a credit, want %d", got, tc.want)
			}
			lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
			lc.send(screen.RecordControl, screen.ControlMessage{Op: "echo", Nonce: 7})
			lc.waitFor(5*time.Second, "the second stream request served", func(r []screen.RawRecord) bool { return lastAck(r).EchoNonce == 7 })
			if got := fill(); got != 0 {
				t.Errorf("a second stream request let %d more pictures out, want 0", got)
			}
			lc.send(screen.RecordControl, screen.ControlMessage{Op: "credit", Seq: seq, StreamGen: "1"})
			inFlight = 0
			if got := fill(); got != tc.want {
				t.Errorf("%d pictures were sent after a second stream request, want %d", got, tc.want)
			}
			_ = lc.end()
		})
	}
}

// TestRecompressKeepsPaddedSegments: 0xFF may fill the space before a marker.
func TestRecompressKeepsPaddedSegments(t *testing.T) {
	t.Parallel()
	pic, exif, icc := scaledScreenshot(t, 1)
	for _, seg := range [][]byte{exif, icc} {
		pic = bytes.Replace(pic, seg, append([]byte{0xFF, 0xFF}, seg...), 1)
	}
	small := screen.RecompressJPEGForTest(pic, 30)
	if len(small) > len(pic)/2 || !bytes.Contains(small, exif) || !bytes.Contains(small, icc) {
		t.Errorf("%d of %d bytes, orientation kept %v, colours kept %v", len(small), len(pic), bytes.Contains(small, exif), bytes.Contains(small, icc))
	}
	if _, err := jpeg.Decode(bytes.NewReader(small)); err != nil {
		t.Error(err)
	}
}
