package wda

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	mjpegMaxHTTPHeaderBytes = 16 * 1024
	mjpegMaxPartHeaderBytes = 4 * 1024
	mjpegInitialBufCap      = 16 * 1024
)

// JPEGFrame is one validated complete JPEG frame read from WDA's MJPEG server.
type JPEGFrame struct {
	Data       []byte
	Width      uint32
	Height     uint32
	CapturedAt time.Time
}

// StreamMJPEG dials the WDA MJPEG port (through loopback TCP on simulator or
// usbmux on physical, registered on the Client's Gate sink) and invokes onFrame
// for every complete JPEG frame (SOI..EOI, <= MaxJPEGBytes) until ctx is
// cancelled, Abort fires, or the stream terminates. Holds a gate permit and an
// active I/O slot for the entire stream so Owner Stop joins it before returning
// and zero buffered frames can be delivered after the barrier. Each delivered
// JPEGFrame.Data is a freshly allocated slice owned exclusively by onFrame.
func (c *Client) StreamMJPEG(ctx context.Context, onFrame func(JPEGFrame) bool) error {
	if onFrame == nil {
		return envelope.New(envelope.CodeInvalidInput, "StreamMJPEG requires onFrame callback")
	}
	if c.reg.Stopped() || (c.gate != nil && c.gate.Stopped()) {
		return envelope.New(envelope.CodePreempted, "WDA access revoked")
	}
	if c.gate != nil {
		p, err := c.gate.Acquire()
		if err != nil {
			return err
		}
		defer p.Release()
	}
	if err := c.reg.enterIO(); err != nil {
		return err
	}
	defer c.reg.leaveIO()

	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopClient := context.AfterFunc(c.ctx, cancel)
	defer stopClient()

	conn, err := c.dialPort(streamCtx, c.ep.MJPEGPort)
	if err != nil {
		return err
	}
	defer conn.Close()

	stopWatch := context.AfterFunc(streamCtx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
		_ = conn.Close()
	})
	defer stopWatch()

	// Host-built minimal MJPEG GET request (FBMjpegServer.m:202 responds on first data).
	if _, err := io.WriteString(conn, "GET / HTTP/1.0\r\nHost: 127.0.0.1\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	return ReadMJPEGStream(streamCtx, conn, func(f JPEGFrame) bool {
		if c.reg.Stopped() || (c.gate != nil && c.gate.Stopped()) {
			return false
		}
		return onFrame(f)
	})
}

// ReadMJPEGStream parses a WDA multipart/x-mixed-replace MJPEG HTTP response
// stream from r and invokes onFrame for each valid complete JPEG (SOI..EOI,
// <= MaxJPEGBytes). Each JPEGFrame.Data passed to onFrame is a freshly
// allocated slice that ReadMJPEGStream never reuses or mutates after onFrame
// returns. Handles both standard MIME boundaries and WDA's quirk
// where the header advertises `boundary=--BoundaryString` while part lines
// begin with `--BoundaryString` (verified against WDA v16.15.3 FBMjpegServer.m:151,211).
func ReadMJPEGStream(ctx context.Context, r io.Reader, onFrame func(JPEGFrame) bool) error {
	br := bufio.NewReaderSize(r, 64*1024)
	tp := textproto.NewReader(br)

	statusLine, err := tp.ReadLine()
	if err != nil {
		return fmt.Errorf("mjpeg: read status line: %w", err)
	}
	if !strings.HasPrefix(statusLine, "HTTP/1.") || !strings.Contains(statusLine, " 200") {
		return fmt.Errorf("mjpeg: unexpected HTTP status %q", statusLine)
	}
	hdrs, err := readBoundedHeaders(br, mjpegMaxHTTPHeaderBytes)
	if err != nil {
		return fmt.Errorf("mjpeg: read HTTP headers: %w", err)
	}
	ct := hdrs.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "multipart/x-mixed-replace") {
		return fmt.Errorf("mjpeg: unexpected Content-Type %q", ct)
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return errors.New("mjpeg: missing multipart boundary")
	}
	// WDA sets `boundary=--BoundaryString` in the HTTP header and emits
	// `--BoundaryString\r\n` before each part (NOT `----BoundaryString`).
	markerA := "--" + strings.TrimPrefix(boundary, "--")
	markerB := "--" + boundary

	lastFrameLen := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Advance to the next boundary line.
		if err := advanceToBoundary(br, markerA, markerB); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		partHdrs, err := readBoundedHeaders(br, mjpegMaxPartHeaderBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("mjpeg: read part headers: %w", err)
		}
		var jpegBytes []byte
		if clStr := strings.TrimSpace(partHdrs.Get("Content-Length")); clStr != "" {
			cl, perr := strconv.Atoi(clStr)
			if perr != nil || cl < 4 || cl > MaxJPEGBytes {
				return fmt.Errorf("mjpeg: invalid part Content-Length %q", clStr)
			}
			jpegBytes = make([]byte, cl)
			if _, rerr := io.ReadFull(br, jpegBytes); rerr != nil {
				return fmt.Errorf("mjpeg: read JPEG body: %w", rerr)
			}
		} else {
			var rerr error
			jpegBytes, rerr = readJPEGUntilEOIHint(br, MaxJPEGBytes, lastFrameLen)
			if rerr != nil {
				return rerr
			}
		}

		if !IsValidJPEG(jpegBytes) {
			continue
		}
		lastFrameLen = len(jpegBytes)
		w, h, _ := ParseJPEGDimensions(jpegBytes)
		if !onFrame(JPEGFrame{
			Data:       jpegBytes,
			Width:      w,
			Height:     h,
			CapturedAt: time.Now(),
		}) {
			return nil
		}
	}
}

func readBoundedHeaders(br *bufio.Reader, maxBytes int) (textproto.MIMEHeader, error) {
	hdrs := make(textproto.MIMEHeader)
	total := 0
	for {
		line, err := readLineBounded(br, maxBytes-total)
		if err != nil {
			return nil, err
		}
		total += len(line) + 2
		if line == "" {
			return hdrs, nil
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		k := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(line[:colon]))
		v := strings.TrimSpace(line[colon+1:])
		hdrs.Add(k, v)
	}
}

func readLineBounded(br *bufio.Reader, limit int) (string, error) {
	if limit <= 0 {
		return "", errors.New("mjpeg: header exceeds limit")
	}
	var buf []byte
	for {
		frag, isPrefix, err := br.ReadLine()
		if err != nil {
			return "", err
		}
		if len(buf)+len(frag) > limit {
			return "", errors.New("mjpeg: header line exceeds limit")
		}
		if !isPrefix && len(buf) == 0 {
			return string(frag), nil
		}
		buf = append(buf, frag...)
		if !isPrefix {
			return string(buf), nil
		}
	}
}

func advanceToBoundary(br *bufio.Reader, markerA, markerB string) error {
	for skips := 0; skips < 64; skips++ {
		line, err := readLineBounded(br, 1024)
		if err != nil {
			return err
		}
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if t == markerA || t == markerB {
			return nil
		}
		if t == markerA+"--" || t == markerB+"--" {
			return io.EOF
		}
	}
	return errors.New("mjpeg: multipart boundary not found")
}

func readJPEGUntilEOI(br *bufio.Reader, maxBytes int) ([]byte, error) {
	return readJPEGUntilEOIHint(br, maxBytes, 0)
}

func readJPEGUntilEOIHint(br *bufio.Reader, maxBytes, hintBytes int) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("mjpeg: JPEG frame exceeded %d byte cap without EOI", maxBytes)
	}
	initCap := mjpegInitialBufCap
	if hintBytes > 0 {
		// Size slightly above the previous frame to avoid reallocation on
		// steady-state streams whose consecutive JPEGs vary mildly in size.
		initCap = hintBytes + hintBytes/8
	}
	initCap = min(maxBytes, max(initCap, 4))
	out := make([]byte, 0, initCap)
	for len(out) < maxBytes {
		chunk, err := br.ReadSlice(0xD9)
		need := len(out) + len(chunk)
		if need > maxBytes {
			return nil, fmt.Errorf("mjpeg: JPEG frame exceeded %d byte cap without EOI", maxBytes)
		}
		if need > cap(out) {
			// Double explicitly (capped at maxBytes) instead of append's 1.25x
			// curve above 64 KiB so large frames reallocate fewer times and bytes.
			newCap := min(maxBytes, max(cap(out)*2, need))
			grown := make([]byte, len(out), newCap)
			copy(grown, out)
			out = grown
		}
		out = append(out, chunk...)
		if err == nil {
			if len(out) >= 4 && out[len(out)-2] == 0xFF && out[len(out)-1] == 0xD9 {
				return out, nil
			}
			continue
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(out) >= maxBytes {
			return nil, fmt.Errorf("mjpeg: JPEG frame exceeded %d byte cap without EOI", maxBytes)
		}
		return nil, err
	}
	return nil, fmt.Errorf("mjpeg: JPEG frame exceeded %d byte cap without EOI", maxBytes)
}

// IsValidJPEG reports whether data starts with JPEG SOI (0xFF 0xD8), ends with
// EOI (0xFF 0xD9), and fits inside MaxJPEGBytes (spec §6).
func IsValidJPEG(data []byte) bool {
	n := len(data)
	return n >= 4 && n <= MaxJPEGBytes &&
		data[0] == 0xFF && data[1] == 0xD8 &&
		data[n-2] == 0xFF && data[n-1] == 0xD9
}

// ParseJPEGDimensions extracts pixel (width, height) from a baseline (SOF0) or
// progressive (SOF2) JPEG header in pure Go with zero allocations (spec §6), of
// the picture as it is shown: iOS stores every screenshot as on an upright device
// and says in the EXIF segment how to turn it.
func ParseJPEGDimensions(data []byte) (width, height uint32, ok bool) {
	width, height, orientation, ok := parseJPEG(data)
	if orientation > 4 {
		width, height = height, width
	}
	return width, height, ok
}

// JPEGOrientation is the EXIF orientation of a JPEG, 1 (as it is stored) to 8.
func JPEGOrientation(data []byte) int {
	_, _, orientation, _ := parseJPEG(data)
	return orientation
}

func parseJPEG(data []byte) (width, height uint32, orientation int, ok bool) {
	orientation = 1
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 0, 0, orientation, false
	}
	i := 2
	for i < len(data) {
		// Find marker prefix 0xFF (skip padding 0xFF bytes).
		if data[i] != 0xFF {
			return 0, 0, orientation, false
		}
		for i < len(data) && data[i] == 0xFF {
			i++
		}
		if i >= len(data) {
			return 0, 0, orientation, false
		}
		marker := data[i]
		i++
		// Standalone markers without length: SOI, EOI, RST0..RST7, TEM.
		if marker == 0xD8 || marker == 0xD9 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			if marker == 0xD9 {
				return 0, 0, orientation, false
			}
			continue
		}
		// Start of scan: compressed data follows, no more SOF markers.
		if marker == 0xDA {
			return 0, 0, orientation, false
		}
		if i+2 > len(data) {
			return 0, 0, orientation, false
		}
		segLen := int(binary.BigEndian.Uint16(data[i : i+2]))
		if segLen < 2 || i+segLen > len(data) {
			return 0, 0, orientation, false
		}
		// SOF0 (0xC0) baseline DCT, SOF1 (0xC1) extended sequential, SOF2 (0xC2) progressive DCT.
		if marker == 0xC0 || marker == 0xC1 || marker == 0xC2 {
			if segLen < 7 {
				return 0, 0, orientation, false
			}
			h := uint32(binary.BigEndian.Uint16(data[i+3 : i+5]))
			w := uint32(binary.BigEndian.Uint16(data[i+5 : i+7]))
			if w == 0 || h == 0 {
				return 0, 0, orientation, false
			}
			return w, h, orientation, true
		}
		if marker == 0xE1 {
			if o := exifOrientation(data[i+2 : i+segLen]); o != 0 {
				orientation = o
			}
		}
		i += segLen
	}
	return 0, 0, orientation, false
}

// exifOrientation reads tag 0x0112 of the first directory of an EXIF segment, 0
// when there is none.
func exifOrientation(seg []byte) int {
	tiff, isEXIF := bytes.CutPrefix(seg, []byte("Exif\x00\x00"))
	if !isEXIF || len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder = binary.BigEndian
	if tiff[0] == 'I' {
		order = binary.LittleEndian
	}
	at := uint64(order.Uint32(tiff[4:]))
	if at+2 > uint64(len(tiff)) {
		return 0
	}
	entries := tiff[at+2:]
	for range order.Uint16(tiff[at:]) {
		if len(entries) < 12 {
			return 0
		}
		if order.Uint16(entries) == 0x0112 {
			if o := int(order.Uint16(entries[8:])); o >= 1 && o <= 8 {
				return o
			}
			return 0
		}
		entries = entries[12:]
	}
	return 0
}
