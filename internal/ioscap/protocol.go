package ioscap

import (
	"encoding/binary"
	"encoding/json"
	"io"

	"github.com/loaful/device-slot/internal/envelope"
)

// Closed set of cap/ios RPC operations (v1.0.0 spec §4.2).
const (
	OpInfo       = "info"
	OpApps       = "apps"
	OpInstall    = "install"
	OpUninstall  = "uninstall"
	OpLaunch     = "launch"
	OpTerminate  = "terminate"
	OpLogs       = "logs"
	OpScreenshot = "screenshot"
	OpPull       = "pull"
	OpPush       = "push"
	OpOpenScreen = "open_screen"
)

// DeviceInfo is the typed zero-secret payload returned by `ios info`. It never
// contains raw iOS UDIDs or host filesystem paths (v1.0.0 spec §4.1, §4.2).
type DeviceInfo struct {
	Platform       string `json:"platform"`
	DeviceKind     string `json:"device_kind"`
	Name           string `json:"name,omitempty"`
	Model          string `json:"model,omitempty"`
	OSVersion      string `json:"os_version,omitempty"`
	State          string `json:"state,omitempty"`
	WDAEligibility string `json:"wda_eligibility,omitempty"`
	BootPhase      string `json:"boot_phase,omitempty"`
}

// AppInfo describes one installed iOS application (zero host paths).
type AppInfo struct {
	BundleID string `json:"bundle_id"`
	Name     string `json:"name,omitempty"`
	Version  string `json:"version,omitempty"`
	AppType  string `json:"app_type,omitempty"`
}

// Request is the framed JSON header sent for one cap/ios or cap/info RPC.
type Request struct {
	Op                string            `json:"op"`
	BundleID          string            `json:"bundle_id,omitempty"`
	Args              []string          `json:"args,omitempty"`
	Env               map[string]string `json:"env,omitempty"`
	TerminateExisting bool              `json:"terminate_existing,omitempty"`
	Console           bool              `json:"console,omitempty"`
	Path              string            `json:"path,omitempty"`
	ArchiveFormat     string            `json:"archive_format,omitempty"`
	DurationMS        int64             `json:"duration_ms,omitempty"`
	MaxBytes          int64             `json:"max_bytes,omitempty"`
	MaxSize           int               `json:"max_size,omitempty"`
	MaxFPS            int               `json:"max_fps,omitempty"`
	VideoBitRate      int               `json:"video_bit_rate,omitempty"`
}

// Response is the framed JSON header returned for one cap/ios, cap/info, or cap/screen RPC.
type Response struct {
	OK            bool          `json:"ok"`
	Code          envelope.Code `json:"code,omitempty"`
	Message       string        `json:"message,omitempty"`
	Info          *DeviceInfo   `json:"info,omitempty"`
	Apps          []AppInfo     `json:"apps,omitempty"`
	PID           int           `json:"pid,omitempty"`
	Bytes         int64         `json:"bytes,omitempty"`
	MediaType     string        `json:"media_type,omitempty"`
	Streaming     bool          `json:"streaming,omitempty"`
	ScreenMode    string        `json:"screen_mode,omitempty"`
	ScreenChannel string        `json:"screen_channel,omitempty"`
	ScreenGen     uint32        `json:"screen_gen,omitempty"`
	ScreenRights  string        `json:"screen_rights,omitempty"`
}

func encodeErrorResponse(err error) Response {
	ae := envelope.As(err)
	return Response{
		OK:      false,
		Code:    ae.Code,
		Message: ae.Message,
	}
}

func decodeErrorResponse(r Response) error {
	if r.OK {
		return nil
	}
	code := r.Code
	if code == "" {
		code = envelope.CodeInternal
	}
	return envelope.New(code, "%s", r.Message)
}

func writeJSONFrame(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(raw) > MaxRPCHeaderBytes {
		return envelope.New(envelope.CodeInvalidInput, "RPC header exceeds %d bytes", MaxRPCHeaderBytes)
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err = w.Write(raw)
	return err
}

func readJSONFrame(r io.Reader, dst any) error {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxRPCHeaderBytes {
		return envelope.New(envelope.CodeInvalidInput, "invalid RPC frame length %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return err
	}
	return json.Unmarshal(buf, dst)
}

// writeChunkedStream copies src to w as length-prefixed chunks (<= StreamChunkBytes)
// terminated by a zero-length sentinel chunk.
func writeChunkedStream(w io.Writer, src io.Reader, maxBytes int64) (int64, error) {
	buf := make([]byte, StreamChunkBytes)
	var total int64
	var hdr [4]byte
	for {
		n, rerr := src.Read(buf)
		if n > 0 {
			if maxBytes > 0 && total+int64(n) > maxBytes {
				return total, envelope.New(envelope.CodeInvalidInput, "stream exceeds %d byte cap", maxBytes)
			}
			binary.BigEndian.PutUint32(hdr[:], uint32(n))
			if _, werr := w.Write(hdr[:]); werr != nil {
				return total, werr
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				return total, werr
			}
			total += int64(n)
		}
		if rerr == io.EOF {
			binary.BigEndian.PutUint32(hdr[:], 0)
			_, werr := w.Write(hdr[:])
			return total, werr
		}
		if rerr != nil {
			return total, rerr
		}
	}
}

// chunkedWriter adapts an io.Writer so every Write emits a length-prefixed
// chunk frame on the underlying stream. Call Close() to emit the 0-length EOF
// sentinel.
type chunkedWriter struct {
	w       io.Writer
	written int64
}

func (c *chunkedWriter) Write(p []byte) (int, error) {
	total := 0
	var hdr [4]byte
	for len(p) > 0 {
		chunk := p
		if len(chunk) > StreamChunkBytes {
			chunk = chunk[:StreamChunkBytes]
		}
		binary.BigEndian.PutUint32(hdr[:], uint32(len(chunk)))
		if _, err := c.w.Write(hdr[:]); err != nil {
			return total, err
		}
		n, err := c.w.Write(chunk)
		total += n
		c.written += int64(n)
		if err != nil {
			return total, err
		}
		p = p[n:]
	}
	return total, nil
}

func (c *chunkedWriter) WriteEOF() error {
	var hdr [4]byte
	_, err := c.w.Write(hdr[:])
	return err
}

// limitedWriter bounds bytes written to w at maxBytes so a streaming backend
// cannot exceed the operation's hard wire cap.
type limitedWriter struct {
	w        io.Writer
	maxBytes int64
	written  int64
	exceeded bool
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.maxBytes <= 0 {
		n, err := l.w.Write(p)
		l.written += int64(n)
		return n, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	rem := l.maxBytes - l.written
	if rem <= 0 {
		l.exceeded = true
		return 0, envelope.New(envelope.CodeInvalidInput, "stream payload exceeds %d byte cap", l.maxBytes)
	}
	if int64(len(p)) > rem {
		n, err := l.w.Write(p[:rem])
		l.written += int64(n)
		l.exceeded = true
		if err != nil {
			return n, err
		}
		return n, envelope.New(envelope.CodeInvalidInput, "stream payload exceeds %d byte cap", l.maxBytes)
	}
	n, err := l.w.Write(p)
	l.written += int64(n)
	return n, err
}

// chunkedReader reads length-prefixed chunks until the 0-length EOF sentinel.
type chunkedReader struct {
	r         io.Reader
	remaining uint32
	done      bool
	maxBytes  int64
	readBytes int64
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	for c.remaining == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
			if err == io.EOF {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 {
			c.done = true
			return 0, io.EOF
		}
		if n > 4*StreamChunkBytes {
			return 0, envelope.New(envelope.CodeInvalidInput, "stream chunk size %d exceeds maximum", n)
		}
		if c.maxBytes > 0 && int64(n) > c.maxBytes-c.readBytes {
			return 0, envelope.New(envelope.CodeInvalidInput, "stream payload exceeds %d byte cap", c.maxBytes)
		}
		c.remaining = n
	}
	want := len(p)
	if uint32(want) > c.remaining {
		want = int(c.remaining)
	}
	n, err := c.r.Read(p[:want])
	c.remaining -= uint32(n)
	c.readBytes += int64(n)
	if c.maxBytes > 0 && c.readBytes > c.maxBytes {
		return n, envelope.New(envelope.CodeInvalidInput, "stream payload exceeds %d byte cap", c.maxBytes)
	}
	return n, err
}

// drainChunkedReader consumes any unread chunks up to the EOF sentinel.
func drainChunkedReader(cr *chunkedReader) {
	_, _ = io.Copy(io.Discard, cr)
}
