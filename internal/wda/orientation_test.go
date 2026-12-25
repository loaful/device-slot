package wda

import (
	"encoding/binary"
	"testing"
)

// turnedJPEG is the header of a picture stored as 40x90, with an EXIF segment
// that says how to turn it.
func turnedJPEG(order binary.AppendByteOrder, mark string, orientation uint16) []byte {
	tiff := order.AppendUint16([]byte(mark), 42)
	tiff = order.AppendUint32(tiff, 8)
	tiff = order.AppendUint16(tiff, 2)
	for _, tag := range [][2]uint16{{0x0100, 40}, {0x0112, orientation}} {
		tiff = order.AppendUint16(order.AppendUint16(tiff, tag[0]), 3)
		tiff = order.AppendUint32(tiff, 1)
		tiff = order.AppendUint16(order.AppendUint16(tiff, tag[1]), 0)
	}
	seg := append([]byte("Exif\x00\x00"), tiff...)
	b := binary.BigEndian.AppendUint16([]byte{0xFF, 0xD8, 0xFF, 0xE1}, uint16(2+len(seg)))
	return append(append(b, seg...), 0xFF, 0xC0, 0, 11, 8, 0, 90, 0, 40, 1, 1, 0x11, 0, 0xFF, 0xD9)
}

// The size of a screenshot is that of the picture as it is shown.
func TestJPEGDimensionsAreUpright(t *testing.T) {
	for mark, order := range map[string]binary.AppendByteOrder{"II": binary.LittleEndian, "MM": binary.BigEndian} {
		for o := uint16(0); o <= 9; o++ {
			data := turnedJPEG(order, mark, o)
			want, w, h := int(o), uint32(40), uint32(90)
			if o == 0 || o == 9 {
				want = 1
			}
			if want > 4 {
				w, h = h, w
			}
			gotW, gotH, ok := ParseJPEGDimensions(data)
			if got := JPEGOrientation(data); got != want || gotW != w || gotH != h || !ok {
				t.Errorf("%s orientation %d: %d, %dx%d, %v", mark, o, got, gotW, gotH, ok)
			}
			for n := range data { // cut off anywhere
				ParseJPEGDimensions(data[:n])
			}
			for i := range data { // broken anywhere
				b := append([]byte(nil), data...)
				b[i] = 0xFF
				ParseJPEGDimensions(b)
			}
		}
	}
}
