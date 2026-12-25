package cli

import (
	"image"
	"image/color"
	"testing"
)

// Each EXIF orientation puts the first pixel of a stored 3x2 picture, and the
// last one of its first row, into these corners.
func TestTurnedUpright(t *testing.T) {
	const tl, tr, bl, br = 0, 1, 2, 3
	for o, want := range [][2]int{1: {tl, tr}, {tr, tl}, {br, bl}, {bl, br}, {tl, bl}, {tr, br}, {br, tr}, {bl, tl}} {
		if o == 0 {
			continue
		}
		src := image.NewGray(image.Rect(5, 5, 8, 7)) // not at the origin
		src.SetGray(5, 5, color.Gray{Y: 100})
		src.SetGray(7, 5, color.Gray{Y: 200})
		img := turnedUpright(src, o)
		b := img.Bounds()
		if size := (image.Point{X: 3, Y: 2}); o > 4 && b.Size() != (image.Point{X: 2, Y: 3}) || o <= 4 && b.Size() != size {
			t.Errorf("orientation %d: %v", o, b)
			continue
		}
		at := func(corner int) int {
			x, y := b.Min.X, b.Min.Y
			if corner == tr || corner == br {
				x = b.Max.X - 1
			}
			if corner == bl || corner == br {
				y = b.Max.Y - 1
			}
			r, _, _, _ := img.At(x, y).RGBA()
			return int(r >> 8)
		}
		if at(want[0]) != 100 || at(want[1]) != 200 {
			t.Errorf("orientation %d: the first row goes from %d to %d", o, at(want[0]), at(want[1]))
		}
	}
}
