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
// quality on every way but the local network, turned and coloured as it was. A
// picture that stands still and a shot are sent as they came.
func TestMovingPictureIsSentSmallWhereBytesAreShort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path  tunnel.PathKind
		small bool
	}{
		{tunnel.PathDirectLAN, false}, {tunnel.PathDirectP2P, true}, {tunnel.PathTurnUDP, true}, {tunnel.PathRelay, true},
	} {
		t.Run(string(tc.path), func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			sess, err := screen.StartMJPEGSession(ctx, screen.MJPEGSessionConfig{
				Source: newFakeMJPEGSource(200, 432), SessionID: "11111111-2222-3333-4444-555555555555",
				Rights: screen.RightsView, KeepaliveInterval: 100 * time.Millisecond,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			if err := sess.ApplyPathPreset(ctx, tc.path); err != nil {
				t.Fatal(err)
			}
			sub, err := sess.Subscribe(false, true)
			if err != nil {
				t.Fatal(err)
			}
			next := func(sub *screen.MJPEGSubscriber) []byte {
				for {
					ev, ok := sub.NextEvent(ctx)
					if !ok {
						t.Fatal("no picture")
					}
					if ev.Video != nil {
						return ev.Video.AnnexB
					}
				}
			}
			for seed := range uint8(2) {
				pic, exif, icc := scaledScreenshot(t, seed)
				sess.IngestFrame(wda.JPEGFrame{Data: pic})
				moving := next(sub)
				if small := len(moving) < len(pic)/2; small != tc.small {
					t.Errorf("a moving picture of %d bytes was sent as %d", len(pic), len(moving))
				}
				if !tc.small && !bytes.Equal(moving, pic) {
					t.Error("the picture was changed for the local network")
				}
				if !bytes.Contains(moving, exif) || !bytes.Contains(moving, icc) {
					t.Error("the picture lost its orientation or its colours")
				}
				if img, err := jpeg.Decode(bytes.NewReader(moving)); err != nil || img.Bounds().Dx() != 200 || img.Bounds().Dy() != 432 {
					t.Errorf("the picture cannot be read: %v", err)
				}
				if still := next(sub); !bytes.Equal(still, pic) {
					t.Errorf("a still picture of %d bytes was sent as %d", len(pic), len(still))
				}
				shot, err := sess.Subscribe(true, false)
				if err != nil {
					t.Fatal(err)
				}
				if got := next(shot); !bytes.Equal(got, pic) {
					t.Errorf("a shot of %d bytes was sent as %d", len(pic), len(got))
				}
				sess.Unsubscribe(shot)
			}
		})
	}
}
