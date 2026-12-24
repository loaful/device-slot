package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/loaful/device-slot/internal/wda"
)

type readCountReader struct {
	r     io.Reader
	reads int
}

func (c *readCountReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func TestReadRawRecordReadCallCountAndEdgeCases(t *testing.T) {
	t.Run("zero_body_record_single_read", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteRawRecord(&buf, RecordControl, nil); err != nil {
			t.Fatalf("WriteRawRecord: %v", err)
		}
		cr := &readCountReader{r: bytes.NewReader(buf.Bytes())}
		rec, err := ReadRawRecord(cr)
		if err != nil {
			t.Fatalf("ReadRawRecord: %v", err)
		}
		if rec.Type != RecordControl || len(rec.Body) != 0 {
			t.Fatalf("got type=0x%02x len=%d, want control len=0", rec.Type, len(rec.Body))
		}
		if cr.reads > 1 {
			t.Fatalf("0-body ReadRawRecord issued %d Read calls, want <= 1", cr.reads)
		}
	})

	t.Run("normal_body_record_at_most_two_reads", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0xAB}, 4096)
		var buf bytes.Buffer
		if err := WriteRawRecord(&buf, RecordVideo, payload); err != nil {
			t.Fatalf("WriteRawRecord: %v", err)
		}
		cr := &readCountReader{r: bytes.NewReader(buf.Bytes())}
		rec, err := ReadRawRecord(cr)
		if err != nil {
			t.Fatalf("ReadRawRecord: %v", err)
		}
		if rec.Type != RecordVideo || !bytes.Equal(rec.Body, payload) {
			t.Fatalf("body mismatch: type=0x%02x len=%d", rec.Type, len(rec.Body))
		}
		if cr.reads > 2 {
			t.Fatalf("body ReadRawRecord issued %d Read calls, want <= 2", cr.reads)
		}
	})

	t.Run("zero_length_4_bytes_then_EOF", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader([]byte{0, 0, 0, 0}))
		if err == nil || !strings.Contains(err.Error(), "invalid screen wire record length 0") {
			t.Fatalf("err = %v, want invalid screen wire record length 0", err)
		}
	})

	t.Run("zero_length_5_bytes", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader([]byte{0, 0, 0, 0, byte(RecordControl)}))
		if err == nil || !strings.Contains(err.Error(), "invalid screen wire record length 0") {
			t.Fatalf("err = %v, want invalid screen wire record length 0", err)
		}
	})

	t.Run("oversized_length_4_bytes_then_EOF", func(t *testing.T) {
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(maxWireRecordBytes+1))
		_, err := ReadRawRecord(bytes.NewReader(hdr[:]))
		if err == nil || !strings.Contains(err.Error(), "invalid screen wire record length") {
			t.Fatalf("err = %v, want invalid screen wire record length", err)
		}
	})

	t.Run("oversized_length_5_bytes", func(t *testing.T) {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[:4], uint32(maxWireRecordBytes+1))
		hdr[4] = byte(RecordVideo)
		_, err := ReadRawRecord(bytes.NewReader(hdr[:]))
		if err == nil || !strings.Contains(err.Error(), "invalid screen wire record length") {
			t.Fatalf("err = %v, want invalid screen wire record length", err)
		}
	})

	t.Run("oversized_control_body", func(t *testing.T) {
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[:4], uint32(maxControlRecordBody+2))
		hdr[4] = byte(RecordControl)
		_, err := ReadRawRecord(bytes.NewReader(hdr[:]))
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Fatalf("err = %v, want exceeds limit", err)
		}
	})

	t.Run("clean_EOF", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader(nil))
		if !errors.Is(err, io.EOF) {
			t.Fatalf("err = %v, want io.EOF", err)
		}
	})

	t.Run("truncated_header_3_bytes", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader([]byte{0, 0, 1}))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("truncated_header_4_bytes_valid_len", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader([]byte{0, 0, 0, 5}))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("truncated_body", func(t *testing.T) {
		_, err := ReadRawRecord(bytes.NewReader([]byte{0, 0, 0, 10, byte(RecordControl), '{', '"'}))
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("err = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("one_byte_at_a_time_reader", func(t *testing.T) {
		var buf bytes.Buffer
		if err := WriteJSONRecord(&buf, RecordControl, ControlMessage{Op: "stream", Fresh: true}); err != nil {
			t.Fatal(err)
		}
		if err := WriteVideoRecord(&buf, VideoFrame{Epoch: 1, Seq: 7, PTS: 99, Flags: FlagVideoKeyFrame, AnnexB: []byte{1, 2, 3, 4}}); err != nil {
			t.Fatal(err)
		}
		r := iotest.OneByteReader(bytes.NewReader(buf.Bytes()))
		r1, err := ReadRawRecord(r)
		if err != nil || r1.Type != RecordControl {
			t.Fatalf("rec 1: type=0x%02x err=%v", r1.Type, err)
		}
		r2, err := ReadRawRecord(r)
		if err != nil || r2.Type != RecordVideo {
			t.Fatalf("rec 2: type=0x%02x err=%v", r2.Type, err)
		}
		vf, err := DecodeVideoRecord(r2.Body)
		if err != nil || vf.Seq != 7 || !bytes.Equal(vf.AnnexB, []byte{1, 2, 3, 4}) {
			t.Fatalf("decoded video = %+v err=%v", vf, err)
		}
	})
}

func TestDecodeJSONRecordStrict(t *testing.T) {
	body := []byte(`{"id":9,"epoch":2,"op":"tap","x":10,"y":20,"stream_gen":"4"}`)
	orig := append([]byte(nil), body...)
	var in InputMessage
	if err := DecodeJSONRecord(body, &in); err != nil {
		t.Fatalf("DecodeJSONRecord: %v", err)
	}
	if in.ID != 9 || in.Epoch != 2 || in.Op != "tap" || in.StreamGen != "4" {
		t.Fatalf("unexpected decoded input: %+v", in)
	}
	if !bytes.Equal(body, orig) {
		t.Fatal("DecodeJSONRecord mutated caller slice")
	}

	var bad InputMessage
	if err := DecodeJSONRecord([]byte(`{"id":1,"epoch":1,"op":"tap","rogue":true}`), &bad); err == nil {
		t.Fatal("expected unknown JSON field to be rejected")
	}
}

type noopMJPEGSource struct{}

func (noopMJPEGSource) StreamMJPEG(ctx context.Context, _ func(wda.JPEGFrame) bool) error {
	<-ctx.Done()
	return ctx.Err()
}
func (noopMJPEGSource) ApplyMJPEGSettings(context.Context, string, wda.MJPEGSettings) error {
	return nil
}
func (noopMJPEGSource) WindowSize(context.Context, string) (wda.WindowSize, error) {
	return wda.WindowSize{Width: 390, Height: 844}, nil
}
func (noopMJPEGSource) PerformActions(context.Context, string, []wda.PointerStep, wda.WindowSize) error {
	return nil
}
func (noopMJPEGSource) PressButton(context.Context, string, wda.Button) error { return nil }
func (noopMJPEGSource) Lock(context.Context, string) error                    { return nil }
func (noopMJPEGSource) Unlock(context.Context, string) error                  { return nil }
func (noopMJPEGSource) Keys(context.Context, string, string) error            { return nil }

func makeWhiteboxJPEG(tb testing.TB, w, h int, seed byte) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: byte(x + int(seed)*13), G: byte(y + int(seed)*29), B: byte(x ^ y), A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}

func TestMJPEGIngestFrameClosedZeroAllocsAndDefensiveCopy(t *testing.T) {
	sess, err := StartMJPEGSession(context.Background(), MJPEGSessionConfig{
		Source:              noopMJPEGSource{},
		SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:              RightsInteract,
		DeviceKind:          DeviceKindSimulator,
		Window:              wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:        120,
		InitialHeight:       200,
		InitialCreditWindow: 8,
	})
	if err != nil {
		t.Fatal(err)
	}

	sub, err := sess.Subscribe(false, false)
	if err != nil {
		t.Fatal(err)
	}

	// External IngestFrame must copy frame.Data so caller mutation does not alias.
	frameBuf := makeWhiteboxJPEG(t, 120, 200, 1)
	want := append([]byte(nil), frameBuf...)
	sess.IngestFrame(wda.JPEGFrame{Data: frameBuf, Width: 120, Height: 200})
	// Immediately mutate caller's buffer before subscriber pops.
	for i := range frameBuf {
		frameBuf[i] ^= 0xFF
	}
	ev, ok := sub.NextEvent(t.Context())
	if !ok || ev.Video == nil {
		t.Fatal("expected video event from IngestFrame")
	}
	if !bytes.Equal(ev.Video.AnnexB, want) {
		t.Fatal("IngestFrame aliased caller buffer")
	}

	sess.Unsubscribe(sub)
	_ = sess.Close()

	// Closed session must return immediately with zero heap allocations.
	closedFrame := wda.JPEGFrame{Data: want, Width: 120, Height: 200}
	allocs := testing.AllocsPerRun(50, func() {
		sess.IngestFrame(closedFrame)
	})
	if allocs != 0 {
		t.Fatalf("IngestFrame on closed session allocated %.1f allocs/run, want 0", allocs)
	}
}

func TestMJPEGIngestOwnedFrameZeroCopy(t *testing.T) {
	sess, err := StartMJPEGSession(context.Background(), MJPEGSessionConfig{
		Source:              noopMJPEGSource{},
		SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:              RightsInteract,
		DeviceKind:          DeviceKindSimulator,
		Window:              wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:        120,
		InitialHeight:       200,
		InitialCreditWindow: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	sub, err := sess.Subscribe(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Unsubscribe(sub)

	owned := makeWhiteboxJPEG(t, 120, 200, 7)
	sess.ingestOwnedFrame(wda.JPEGFrame{Data: owned, Width: 120, Height: 200})

	ev, ok := sub.NextEvent(t.Context())
	if !ok || ev.Video == nil {
		t.Fatal("expected video event from ingestOwnedFrame")
	}
	if len(ev.Video.AnnexB) != len(owned) || &ev.Video.AnnexB[0] != &owned[0] {
		t.Fatal("ingestOwnedFrame copied instead of taking zero-copy ownership of frame.Data")
	}
}

func makeWhiteboxSizedJPEG(tb testing.TB, targetBytes int, seed byte) []byte {
	tb.Helper()
	base := makeWhiteboxJPEG(tb, 160, 120, seed)
	if len(base) >= targetBytes {
		return base
	}
	out := make([]byte, 0, targetBytes)
	out = append(out, base[:len(base)-2]...)
	rem := targetBytes - len(base)
	for rem > 4 {
		payloadLen := min(rem-4, 60000)
		segLen := payloadLen + 2
		out = append(out, 0xFF, 0xFE, byte(segLen>>8), byte(segLen))
		for i := 0; i < payloadLen; i++ {
			out = append(out, byte((i+int(seed))&0x7f)+1)
		}
		rem -= payloadLen + 4
	}
	out = append(out, 0xFF, 0xD9)
	return out
}

func BenchmarkMJPEGIngestOwnedFrame128KiB(b *testing.B) {
	frames := [2][]byte{
		makeWhiteboxSizedJPEG(b, 128*1024, 1),
		makeWhiteboxSizedJPEG(b, 128*1024, 2),
	}
	sess, err := StartMJPEGSession(context.Background(), MJPEGSessionConfig{
		Source:              noopMJPEGSource{},
		SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
		Rights:              RightsInteract,
		DeviceKind:          DeviceKindSimulator,
		Window:              wda.WindowSize{Width: 390, Height: 844},
		InitialWidth:        160,
		InitialHeight:       120,
		InitialCreditWindow: 1 << 30,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer sess.Close()
	sub, err := sess.Subscribe(false, false)
	if err != nil {
		b.Fatal(err)
	}
	defer sess.Unsubscribe(sub)

	b.ReportAllocs()
	b.SetBytes(int64(len(frames[0])))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sess.ingestOwnedFrame(wda.JPEGFrame{Data: frames[i&1], Width: 160, Height: 120})
		ev, ok := sub.NextEvent(b.Context())
		if !ok || ev.Video == nil {
			b.Fatalf("expected event at iter %d", i)
		}
		if len(ev.Video.AnnexB) != len(frames[i&1]) {
			b.Fatalf("len=%d want %d", len(ev.Video.AnnexB), len(frames[i&1]))
		}
	}
}
