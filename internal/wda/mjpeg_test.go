package wda

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"strings"
	"testing"
)

func makeBenchJPEG(tb testing.TB, w, h, quality int, seed byte) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			v := uint8(((x*37 + y*17 + int(seed)*53) ^ (x * y)) & 0xff)
			img.SetRGBA(x, y, color.RGBA{
				R: v,
				G: uint8((int(v)*3 + y) & 0xff),
				B: uint8((int(v)*7 + x) & 0xff),
				A: 0xff,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		tb.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// buildSizedJPEG builds a valid SOI..EOI JPEG with a deterministic COM marker
// padded to targetBytes, including stray non-EOI 0xD9 bytes to exercise EOI scanning.
func buildSizedJPEG(tb testing.TB, targetBytes int, seed byte) []byte {
	tb.Helper()
	base := makeBenchJPEG(tb, 160, 120, 75, seed)
	if len(base) >= targetBytes {
		return base
	}
	// Insert JPEG COM (0xFF 0xFE) segments right before EOI (last 2 bytes).
	out := make([]byte, 0, targetBytes)
	out = append(out, base[:len(base)-2]...)
	rem := targetBytes - len(base)
	for rem > 0 {
		// Each COM segment overhead is 4 bytes (0xFF 0xFE + uint16 len including the 2 len bytes).
		if rem <= 4 {
			break
		}
		payloadLen := min(rem-4, 60000)
		segLen := payloadLen + 2
		out = append(out, 0xFF, 0xFE, byte(segLen>>8), byte(segLen))
		for i := 0; i < payloadLen; i++ {
			switch i % 64 {
			case 17:
				out = append(out, 0xD9) // stray 0xD9 preceded by non-0xFF
			case 31:
				out = append(out, 0xFE)
			default:
				out = append(out, byte((i+int(seed))&0x7f)+1)
			}
		}
		rem -= payloadLen + 4
	}
	out = append(out, 0xFF, 0xD9)
	if !IsValidJPEG(out) {
		tb.Fatalf("buildSizedJPEG produced invalid JPEG (len=%d)", len(out))
	}
	return out
}

func TestReadJPEGUntilEOI(t *testing.T) {
	t.Run("stray_0xD9_not_preceded_by_0xFF", func(t *testing.T) {
		frame := []byte{
			0xFF, 0xD8,
			0x00, 0xD9, 0x12, 0xD9, 0xD9, 0xFE, 0xD9,
			0xAA, 0xBB,
			0xFF, 0xD9,
		}
		trailing := []byte("\r\n--BoundaryString\r\n")
		br := bufio.NewReaderSize(bytes.NewReader(append(append([]byte(nil), frame...), trailing...)), 64)
		got, err := readJPEGUntilEOI(br, 1024)
		if err != nil {
			t.Fatalf("readJPEGUntilEOI: %v", err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("got %x, want %x", got, frame)
		}
		rest, err := io.ReadAll(br)
		if err != nil || !bytes.Equal(rest, trailing) {
			t.Fatalf("remaining stream = %q (err=%v), want %q", rest, err, trailing)
		}
	})

	t.Run("split_0xFF_and_0xD9_across_16B_bufio_boundary", func(t *testing.T) {
		// Place 0xFF at index 15 (end of first 16-byte bufio chunk) and 0xD9 at index 16.
		frame := make([]byte, 17)
		frame[0], frame[1] = 0xFF, 0xD8
		for i := 2; i < 15; i++ {
			frame[i] = byte(i)
		}
		frame[15] = 0xFF
		frame[16] = 0xD9

		br := bufio.NewReaderSize(bytes.NewReader(append(append([]byte(nil), frame...), []byte("NEXT")...)), 16)
		got, err := readJPEGUntilEOI(br, 1024)
		if err != nil {
			t.Fatalf("readJPEGUntilEOI across boundary: %v", err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("got %x, want %x", got, frame)
		}
		rest, _ := io.ReadAll(br)
		if string(rest) != "NEXT" {
			t.Fatalf("trailing = %q, want NEXT", rest)
		}
	})

	t.Run("split_non_0xFF_and_0xD9_across_16B_bufio_boundary", func(t *testing.T) {
		// Byte 15 is 0xFE, byte 16 is 0xD9 (NOT an EOI); real EOI follows at 20..21.
		frame := make([]byte, 22)
		frame[0], frame[1] = 0xFF, 0xD8
		for i := 2; i < 15; i++ {
			frame[i] = 0x11
		}
		frame[15] = 0xFE
		frame[16] = 0xD9
		frame[17], frame[18], frame[19] = 0x22, 0x33, 0x44
		frame[20], frame[21] = 0xFF, 0xD9

		br := bufio.NewReaderSize(bytes.NewReader(frame), 16)
		got, err := readJPEGUntilEOI(br, 1024)
		if err != nil {
			t.Fatalf("readJPEGUntilEOI: %v", err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("got %x, want %x", got, frame)
		}
	})

	t.Run("early_0xFF_0xD9_under_4_bytes_continues", func(t *testing.T) {
		frame := []byte{0xFF, 0xD9, 0x11, 0x22, 0xFF, 0xD9}
		br := bufio.NewReaderSize(bytes.NewReader(frame), 16)
		got, err := readJPEGUntilEOI(br, 64)
		if err != nil {
			t.Fatalf("readJPEGUntilEOI: %v", err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("got %x, want %x", got, frame)
		}
	})

	t.Run("exact_maxBytes_with_EOI_succeeds", func(t *testing.T) {
		frame := []byte{0xFF, 0xD8, 0x01, 0x02, 0x03, 0x04, 0xFF, 0xD9}
		br := bufio.NewReaderSize(bytes.NewReader(frame), 64)
		got, err := readJPEGUntilEOI(br, len(frame))
		if err != nil {
			t.Fatalf("readJPEGUntilEOI exact cap: %v", err)
		}
		if !bytes.Equal(got, frame) {
			t.Fatalf("got %x, want %x", got, frame)
		}
	})

	t.Run("exceeds_maxBytes_no_EOI", func(t *testing.T) {
		data := append([]byte{0xFF, 0xD8}, bytes.Repeat([]byte{0x42}, 100)...)
		br := bufio.NewReaderSize(bytes.NewReader(data), 16)
		if _, err := readJPEGUntilEOI(br, 32); err == nil || !strings.Contains(err.Error(), "exceeded 32 byte cap") {
			t.Fatalf("err = %v, want cap error", err)
		}
	})

	t.Run("exceeds_maxBytes_EOI_past_cap_with_large_bufio", func(t *testing.T) {
		// bufio buffer (64B) is larger than maxBytes (16B) and EOI sits at byte 40.
		data := append([]byte{0xFF, 0xD8}, bytes.Repeat([]byte{0x42}, 38)...)
		data = append(data, 0xFF, 0xD9)
		br := bufio.NewReaderSize(bytes.NewReader(data), 64)
		if _, err := readJPEGUntilEOI(br, 16); err == nil || !strings.Contains(err.Error(), "exceeded 16 byte cap") {
			t.Fatalf("err = %v, want cap error", err)
		}
	})

	t.Run("exact_maxBytes_without_EOI_then_EOF", func(t *testing.T) {
		data := []byte{0xFF, 0xD8, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06}
		br := bufio.NewReaderSize(bytes.NewReader(data), 64)
		if _, err := readJPEGUntilEOI(br, len(data)); err == nil || !strings.Contains(err.Error(), "exceeded 8 byte cap") {
			t.Fatalf("err = %v, want cap error", err)
		}
	})

	t.Run("truncated_EOF_under_maxBytes", func(t *testing.T) {
		data := []byte{0xFF, 0xD8, 0x01, 0x02, 0xFF}
		br := bufio.NewReaderSize(bytes.NewReader(data), 16)
		if _, err := readJPEGUntilEOI(br, 64); !errors.Is(err, io.EOF) {
			t.Fatalf("err = %v, want io.EOF", err)
		}
	})

	t.Run("returned_slices_do_not_alias_bufio_buffer", func(t *testing.T) {
		f1 := buildSizedJPEG(t, 128, 1)
		f2 := buildSizedJPEG(t, 128, 2)
		f1Copy := append([]byte(nil), f1...)

		var wire bytes.Buffer
		wire.Write(f1)
		wire.Write(f2)
		br := bufio.NewReaderSize(&wire, 32)

		got1, err := readJPEGUntilEOI(br, MaxJPEGBytes)
		if err != nil {
			t.Fatalf("frame 1: %v", err)
		}
		got2, err := readJPEGUntilEOI(br, MaxJPEGBytes)
		if err != nil {
			t.Fatalf("frame 2: %v", err)
		}
		if !bytes.Equal(got1, f1Copy) {
			t.Fatalf("frame 1 mutated after reading frame 2 (buffer aliasing)")
		}
		if !bytes.Equal(got2, f2) {
			t.Fatalf("frame 2 mismatch")
		}
	})
}

func TestReadMJPEGStreamWithoutContentLength(t *testing.T) {
	f1 := buildSizedJPEG(t, 4096, 1)
	f2 := buildSizedJPEG(t, 8192, 2)
	f3 := buildSizedJPEG(t, 12000, 3)
	want := [][]byte{f1, f2, f3}

	var stream bytes.Buffer
	stream.WriteString("HTTP/1.0 200 OK\r\nServer: WDA MJPEG Server\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
	for _, f := range want {
		stream.WriteString("--BoundaryString\r\nContent-type: image/jpeg\r\n\r\n")
		stream.Write(f)
		stream.WriteString("\r\n\r\n")
	}
	stream.WriteString("--BoundaryString--\r\n")

	var got []JPEGFrame
	if err := ReadMJPEGStream(context.Background(), &stream, func(f JPEGFrame) bool {
		got = append(got, f)
		return true
	}); err != nil {
		t.Fatalf("ReadMJPEGStream: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d frames, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i].Data, want[i]) {
			t.Fatalf("frame %d bytes mismatch (len=%d want %d)", i, len(got[i].Data), len(want[i]))
		}
		if got[i].Width != 160 || got[i].Height != 120 {
			t.Fatalf("frame %d dimensions = %dx%d, want 160x120", i, got[i].Width, got[i].Height)
		}
	}
}

var benchWDABytesSink []byte

func BenchmarkReadJPEGUntilEOI(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"12KiB", 12 * 1024},
		{"128KiB", 128 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frame := buildSizedJPEG(b, tc.size, 7)
			r := bytes.NewReader(frame)
			br := bufio.NewReaderSize(r, 64*1024)
			b.ReportAllocs()
			b.SetBytes(int64(len(frame)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(frame)
				br.Reset(r)
				got, err := readJPEGUntilEOI(br, MaxJPEGBytes)
				if err != nil {
					b.Fatal(err)
				}
				if len(got) != len(frame) {
					b.Fatalf("len=%d want %d", len(got), len(frame))
				}
				benchWDABytesSink = got
			}
		})
	}
}

func BenchmarkReadMJPEGStreamNoContentLength(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"12KiB", 12 * 1024},
		{"128KiB", 128 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frame := buildSizedJPEG(b, tc.size, 9)
			const batch = 16
			var stream bytes.Buffer
			stream.WriteString("HTTP/1.0 200 OK\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
			for i := 0; i < batch; i++ {
				stream.WriteString("--BoundaryString\r\nContent-type: image/jpeg\r\n\r\n")
				stream.Write(frame)
				stream.WriteString("\r\n\r\n")
			}
			stream.WriteString("--BoundaryString--\r\n")
			raw := stream.Bytes()
			ctx := context.Background()
			r := bytes.NewReader(raw)

			b.ReportAllocs()
			b.SetBytes(int64(len(frame) * batch))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(raw)
				count := 0
				if err := ReadMJPEGStream(ctx, r, func(f JPEGFrame) bool {
					count++
					benchWDABytesSink = f.Data
					return true
				}); err != nil {
					b.Fatal(err)
				}
				if count != batch {
					b.Fatalf("count=%d want %d", count, batch)
				}
			}
		})
	}
}

func BenchmarkReadMJPEGStreamWithContentLength(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"12KiB", 12 * 1024},
		{"128KiB", 128 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frame := buildSizedJPEG(b, tc.size, 11)
			const batch = 16
			var stream bytes.Buffer
			stream.WriteString("HTTP/1.0 200 OK\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
			partHdr := fmt.Sprintf("--BoundaryString\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			for i := 0; i < batch; i++ {
				stream.WriteString(partHdr)
				stream.Write(frame)
				stream.WriteString("\r\n\r\n")
			}
			stream.WriteString("--BoundaryString--\r\n")
			raw := stream.Bytes()
			ctx := context.Background()
			r := bytes.NewReader(raw)

			b.ReportAllocs()
			b.SetBytes(int64(len(frame) * batch))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				r.Reset(raw)
				count := 0
				if err := ReadMJPEGStream(ctx, r, func(f JPEGFrame) bool {
					count++
					benchWDABytesSink = f.Data
					return true
				}); err != nil {
					b.Fatal(err)
				}
				if count != batch {
					b.Fatalf("count=%d want %d", count, batch)
				}
			}
		})
	}
}
