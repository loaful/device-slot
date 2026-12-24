package screen

import (
	"bytes"
	"encoding/binary"
	"image/jpeg"
)

// recompressJPEG encodes a picture again at quality, or returns it as it came
// when that saves nothing or its content cannot be read. WebDriverAgent encodes
// a scaled screenshot at quality 90 or above whatever it is asked for
// (FBImageProcessor.m), three times the bytes that a slow way has room for.
//
// The marker segments that say how to show the picture stay: iOS takes every
// screenshot upright and puts the orientation into the EXIF segment, and the
// colours are those of the ICC profile.
func recompressJPEG(data []byte, quality int) []byte {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return data
	}
	var out bytes.Buffer
	out.Grow(len(data) / 2)
	if jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}) != nil {
		return data
	}
	kept := presentationSegments(data)
	if out.Len()+len(kept) >= len(data) {
		return data
	}
	b := out.Bytes()
	again := make([]byte, 0, len(b)+len(kept))
	again = append(again, b[:2]...) // SOI
	again = append(again, kept...)
	return append(again, b[2:]...)
}

// presentationSegments returns the APP1 (EXIF) and APP2 (ICC) segments of a
// JPEG, which stand before its scan. Any number of 0xFF may fill the space
// before a marker.
func presentationSegments(data []byte) (kept []byte) {
	for at := 2; at+4 <= len(data) && data[at] == 0xFF; {
		if data[at+1] == 0xFF {
			at++
			continue
		}
		marker, size := data[at+1], 2+int(binary.BigEndian.Uint16(data[at+2:]))
		if marker == 0xDA || at+size > len(data) {
			break
		}
		if marker == 0xE1 || marker == 0xE2 {
			kept = append(kept, data[at:at+size]...)
		}
		at += size
	}
	return kept
}
