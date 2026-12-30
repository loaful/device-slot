package screen

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// Client speaks `device-slot-screen/2` over a local per-lease `screen.sock`.
type Client struct {
	conn    net.Conn
	genMu   sync.Mutex
	hello   HelloMessage
	writeMu sync.Mutex
	nextID  uint64
	pacer   *CreditPacer
	closeMu sync.Mutex
	closed  bool
}

// ProbeResult describes the initial state advertised by an active screen.sock
// without blocking through a cold simulator boot.
type ProbeResult struct {
	HasHello  bool
	Hello     HelloMessage
	Booting   bool
	BootPhase string
}

// Probe connects to sockPath and reads the initial protocol state so callers
// such as `screen ui` can fail fast when no session serves the socket while
// opening immediately on a pre-Hello booting status (spec §6, S2-7).
func Probe(ctx context.Context, sockPath string) (ProbeResult, error) {
	if sockPath == "" {
		return ProbeResult{}, envelope.New(envelope.CodeInvalidInput, "screen socket path is empty")
	}
	var d net.Dialer
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		d.Timeout = 5 * time.Second
	}
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return ProbeResult{}, envelope.New(envelope.CodeNotFound, "connect screen socket %s: %v", sockPath, err).
			WithHint("start a local screen session with `device-slot screen serve --serial <serial>` or pass --socket <path>")
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	} else {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	}
	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			return ProbeResult{}, envelope.New(envelope.CodeInternal, "read screen hello from %s: %v", sockPath, err)
		}
		switch rec.Type {
		case RecordStatus:
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				return ProbeResult{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status before hello")
			}
			if st.State == StatusBooting {
				return ProbeResult{Booting: true, BootPhase: st.BootPhase}, nil
			}
		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			code := end.Code
			if code == "" {
				code = envelope.CodePreempted
			}
			return ProbeResult{}, envelope.New(code, "%s", end.Message)
		case RecordHello:
			dh, derr := DecodeHelloRecord(rec.Body)
			if derr != nil {
				return ProbeResult{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid or unsupported screen hello: %v", derr)
			}
			return ProbeResult{HasHello: true, Hello: dh}, nil
		default:
			return ProbeResult{}, envelope.New(envelope.CodeInternal, "expected screen hello record, got type 0x%02x", rec.Type)
		}
	}
}

// Dial connects to an active `screen.sock` AF_UNIX socket and reads the initial
// RecordHello handshake.
func Dial(ctx context.Context, sockPath string) (*Client, error) {
	if sockPath == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "screen socket path is empty")
	}
	var d net.Dialer
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		d.Timeout = 5 * time.Second
	}
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return nil, envelope.New(envelope.CodeNotFound, "connect screen socket %s: %v", sockPath, err).
			WithHint("start a local screen session with `device-slot screen serve --serial <serial>` or pass --socket <path>")
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetReadDeadline(dl)
	} else {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	}
	var hello HelloMessage
	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			_ = conn.Close()
			return nil, envelope.New(envelope.CodeInternal, "read screen hello from %s: %v", sockPath, err)
		}
		switch rec.Type {
		case RecordStatus:
			// Transient status (e.g. simulator cold boot `state: "booting"`)
			// may arrive before the first RecordHello (spec §6, S2-7).
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				_ = conn.Close()
				return nil, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status before hello")
			}
			continue
		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			_ = conn.Close()
			code := end.Code
			if code == "" {
				code = envelope.CodePreempted
			}
			return nil, envelope.New(code, "%s", end.Message)
		case RecordHello:
			dh, derr := DecodeHelloRecord(rec.Body)
			if derr != nil {
				_ = conn.Close()
				return nil, envelope.New(envelope.CodeCapabilityUnsupported, "invalid or unsupported screen hello: %v", derr)
			}
			hello = dh
		default:
			_ = conn.Close()
			return nil, envelope.New(envelope.CodeInternal, "expected screen hello record, got type 0x%02x", rec.Type)
		}
		break
	}
	_ = conn.SetReadDeadline(time.Time{})
	return &Client{
		conn:  conn,
		hello: hello,
		pacer: NewCreditPacer(time.Now),
	}, nil
}

// Hello returns the latest HelloMessage received.
func (c *Client) Hello() HelloMessage {
	c.genMu.Lock()
	defer c.genMu.Unlock()
	return c.hello
}

// noteHello records a Hello; a new stream generation resets the credit pacer.
func (c *Client) noteHello(h HelloMessage) {
	c.genMu.Lock()
	changed := h.StreamGen != c.hello.StreamGen
	c.hello = h
	c.genMu.Unlock()
	if changed {
		c.pacer.Reset()
	}
}

// applyMidstreamHello validates and records a midstream RecordHello received
// after initial Dial (spec §6, S2-6). Any malformed payload or invalid
// transition fails closed with capability_unsupported.
func (c *Client) applyMidstreamHello(body []byte) (HelloMessage, error) {
	h, derr := DecodeHelloRecord(body)
	if derr != nil {
		return HelloMessage{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid midstream screen hello: %v", derr)
	}
	cur := c.Hello()
	if verr := ValidateMidstreamHello(cur, h, true); verr != nil {
		return HelloMessage{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen hello transition: %v", verr)
	}
	c.noteHello(h)
	return h, nil
}

// streamGen is the generation every lane-scoped record echoes: the latest
// Hello's (docs/screen-wire.md §4.4).
func (c *Client) streamGen() string {
	c.genMu.Lock()
	defer c.genMu.Unlock()
	return c.hello.StreamGen
}

// Close closes the underlying Unix socket connection.
func (c *Client) Close() error {
	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		return nil
	}
	c.closed = true
	c.closeMu.Unlock()
	return c.conn.Close()
}

// SendInput sends one typed InputMessage and waits for the host's RecordAck
// confirming the message was written to the scrcpy control socket.
func (c *Client) SendInput(ctx context.Context, msg InputMessage) (AckMessage, error) {
	c.writeMu.Lock()
	if msg.ID == 0 {
		c.nextID++
		msg.ID = c.nextID
	} else if msg.ID > c.nextID {
		c.nextID = msg.ID
	}
	if msg.CreditSeq == 0 {
		msg.CreditSeq = c.pacer.TakePiggyback()
	}
	if msg.StreamGen == "" {
		msg.StreamGen = c.streamGen()
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
		defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
	}
	err := WriteJSONRecord(c.conn, RecordInput, msg)
	c.writeMu.Unlock()
	if err != nil {
		return AckMessage{}, envelope.New(envelope.CodeInternal, "write screen input: %v", err)
	}

	for {
		rec, rerr := ReadRawRecord(c.conn)
		if rerr != nil {
			return AckMessage{}, envelope.New(envelope.CodeInternal, "read screen input ack: %v", rerr)
		}
		switch rec.Type {
		case RecordHello:
			if _, herr := c.applyMidstreamHello(rec.Body); herr != nil {
				return AckMessage{}, herr
			}
		case RecordStatus:
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				return AckMessage{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status record")
			}
		case RecordAck:
			var ack AckMessage
			if derr := DecodeJSONRecord(rec.Body, &ack); derr != nil {
				return AckMessage{}, envelope.New(envelope.CodeInternal, "decode screen ack: %v", derr)
			}
			if ack.Interrupted {
				return ack, envelope.New(envelope.CodeSuperseded, "screen input interrupted by a carrier switch; resend it")
			}
			if !ack.OK {
				code := ack.Code
				if code == "" {
					code = envelope.CodeInternal
				}
				return ack, envelope.New(code, "%s", ack.Message)
			}
			return ack, nil
		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			code := end.Code
			if code == "" {
				code = envelope.CodePreempted
			}
			return AckMessage{}, envelope.New(code, "screen session ended: %s", end.Message)
		}
	}
}

// Echo measures one authenticated round-trip echo against the screen server.
func (c *Client) Echo(ctx context.Context, nonce uint64) (time.Duration, error) {
	start := time.Now()
	c.writeMu.Lock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
		defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
	}
	err := WriteJSONRecord(c.conn, RecordControl, ControlMessage{Op: "echo", Nonce: nonce, StreamGen: c.streamGen()})
	c.writeMu.Unlock()
	if err != nil {
		return 0, envelope.New(envelope.CodeInternal, "write screen echo: %v", err)
	}
	for {
		rec, rerr := ReadRawRecord(c.conn)
		if rerr != nil {
			return 0, envelope.New(envelope.CodeInternal, "read screen echo ack: %v", rerr)
		}
		if rec.Type == RecordHello {
			if _, herr := c.applyMidstreamHello(rec.Body); herr != nil {
				return 0, herr
			}
		} else if rec.Type == RecordStatus {
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				return 0, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status record")
			}
		} else if rec.Type == RecordAck {
			var ack AckMessage
			if derr := DecodeJSONRecord(rec.Body, &ack); derr == nil && ack.EchoNonce == nonce {
				if ack.Interrupted {
					return 0, envelope.New(envelope.CodeSuperseded, "screen echo interrupted by a carrier switch")
				}
				return time.Since(start), nil
			}
		} else if rec.Type == RecordEnd {
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			code := end.Code
			if code == "" {
				code = envelope.CodePreempted
			}
			return 0, envelope.New(code, "screen session ended: %s", end.Message)
		}
	}
}

// ShotResult holds the captured current-epoch video bytes returned by
// Client.Shot: Annex-B H.264 GOP when Codec == "h264", or a single complete
// JPEG frame when Codec == "mjpeg".
type ShotResult struct {
	Codec        string
	Epoch        uint32
	Seq          uint64
	Width        uint32
	Height       uint32
	DeviceWidth  uint32
	DeviceHeight uint32
	CaptureAgeMs uint32
	FrameCount   int
	AnnexB       []byte
}

// Shot requests the current-epoch cached config+GOP (for h264) or latest JPEG
// frame (for mjpeg), forcing a fresh epoch when fresh is true, and returns the
// payload along with the last observed frame's seq and capture age.
func (c *Client) Shot(ctx context.Context, fresh bool) (ShotResult, error) {
	c.writeMu.Lock()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.conn.SetDeadline(dl)
		defer func() { _ = c.conn.SetDeadline(time.Time{}) }()
	}
	err := WriteJSONRecord(c.conn, RecordControl, ControlMessage{Op: "shot", Fresh: fresh, StreamGen: c.streamGen()})
	c.writeMu.Unlock()
	if err != nil {
		return ShotResult{}, envelope.New(envelope.CodeInternal, "send shot request: %v", err)
	}

	curHello := c.Hello()
	var (
		buf bytes.Buffer
		res = ShotResult{
			Codec:        curHello.Codec,
			Epoch:        curHello.Epoch,
			Width:        curHello.Width,
			Height:       curHello.Height,
			DeviceWidth:  curHello.DeviceWidth,
			DeviceHeight: curHello.DeviceHeight,
		}
	)
	for {
		rec, rerr := ReadRawRecord(c.conn)
		if rerr != nil {
			return ShotResult{}, envelope.New(envelope.CodeInternal, "read shot stream: %v", rerr)
		}
		switch rec.Type {
		case RecordHello:
			h, herr := c.applyMidstreamHello(rec.Body)
			if herr != nil {
				return ShotResult{}, herr
			}
			if h.StreamGen != curHello.StreamGen {
				buf.Reset() // of a capture that is over
				res.FrameCount = 0
			}
			curHello = h
			res.Codec = h.Codec
			res.Epoch = h.Epoch
			res.Width = h.Width
			res.Height = h.Height
			res.DeviceWidth = h.DeviceWidth
			res.DeviceHeight = h.DeviceHeight
		case RecordStatus:
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				return ShotResult{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status record during shot")
			}
		case RecordVideo:
			vf, derr := DecodeVideoRecord(rec.Body)
			if derr != nil {
				return ShotResult{}, envelope.New(envelope.CodeInternal, "decode shot video frame: %v", derr)
			}
			if vf.Epoch > curHello.Epoch {
				return ShotResult{}, envelope.New(envelope.CodeCapabilityUnsupported, "shot video epoch %d exceeds accepted hello epoch %d", vf.Epoch, curHello.Epoch)
			}
			if vf.Epoch < curHello.Epoch {
				// Drop stale-epoch frame (spec §6, S2-6).
				continue
			}
			buf.Write(vf.AnnexB)
			res.Epoch = vf.Epoch
			res.Seq = vf.Seq
			res.CaptureAgeMs = vf.CaptureAgeMs
			res.FrameCount++
		case RecordEnd:
			var end EndMessage
			if derr := DecodeJSONRecord(rec.Body, &end); derr != nil {
				return ShotResult{}, envelope.New(envelope.CodeInternal, "decode shot end: %v", derr)
			}
			if end.Code != "" && end.Code != "ok" {
				e := envelope.New(end.Code, "screen shot ended: %s", end.Message)
				if end.Code == envelope.CodeSuperseded {
					// The screen lane is reconnecting or moved to a new
					// stream generation: the same shot succeeds later.
					e = e.WithRetryable(true)
				}
				return ShotResult{}, e
			}
			if buf.Len() == 0 {
				return ShotResult{}, envelope.New(envelope.CodeInternal, "screen shot returned zero video bytes")
			}
			res.AnnexB = buf.Bytes()
			return res, nil
		}
	}
}

// WatchStats summarizes a completed Client.Watch call.
type WatchStats struct {
	Frames  int    `json:"frames"`
	Bytes   int64  `json:"bytes"`
	Epoch   uint32 `json:"epoch"`
	Width   uint32 `json:"width"`
	Height  uint32 `json:"height"`
	LastSeq uint64 `json:"last_seq"`
}

// Watch streams the screen session to out in either framed `device-slot-screen/2`
// wire format (rawH264=false) or raw video payload (rawH264=true), returning
// its consumed watermark every 2 frames or within 40 ms. Stops after maxFrames (>0),
// ctx cancellation, or server RecordEnd.
func (c *Client) Watch(ctx context.Context, out io.Writer, rawH264 bool, maxFrames int) (WatchStats, error) {
	// Measure initial authenticated echo RTT BEFORE snapshotting/writing the
	// initial Hello so any valid midstream Hello received during the bootstrap
	// echo advances curHello and any invalid/retrograde Hello fails closed
	// before exporting anything (spec §6, S2-6).
	var rttMs uint32
	if rtt, eerr := c.Echo(ctx, 1); eerr == nil {
		ms := rtt.Milliseconds()
		if ms < 1 {
			ms = 1
		}
		rttMs = uint32(ms)
	} else if envelope.As(eerr).Code == envelope.CodeCapabilityUnsupported {
		return WatchStats{}, eerr
	}

	curHello := c.Hello()
	stats := WatchStats{
		Epoch:  curHello.Epoch,
		Width:  curHello.Width,
		Height: curHello.Height,
	}
	if !rawH264 {
		if err := WriteJSONRecord(out, RecordHello, curHello); err != nil {
			return stats, envelope.New(envelope.CodeInternal, "write watch hello: %v", err)
		}
	}

	c.writeMu.Lock()
	err := WriteJSONRecord(c.conn, RecordControl, ControlMessage{Op: "stream", StreamGen: c.streamGen()})
	if err == nil && rttMs > 0 {
		_ = WriteJSONRecord(c.conn, RecordControl, ControlMessage{Op: "credit", RTTMs: rttMs, StreamGen: c.streamGen()})
	}
	c.writeMu.Unlock()
	if err != nil {
		return stats, envelope.New(envelope.CodeInternal, "send stream subscribe: %v", err)
	}

	stopCancel := context.AfterFunc(ctx, func() {
		_ = c.conn.SetReadDeadline(time.Unix(1, 0))
	})
	defer stopCancel()

	// Consumed watermark (spec §12): every 2 frames written to out, or
	// within 40 ms of the last unreported one.
	var water ConsumedWatermark
	report := func(seq uint64) {
		c.writeMu.Lock()
		_ = WriteJSONRecord(c.conn, RecordAck, AckMessage{Seq: seq, OK: true, StreamGen: c.streamGen()})
		c.writeMu.Unlock()
	}
	paceDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(ConsumedAckDelay / 4)
		defer ticker.Stop()
		for {
			select {
			case <-paceDone:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if seq, ok := water.Due(now); ok {
					report(seq)
				}
			}
		}
	}()
	defer close(paceDone)

	for {
		rec, rerr := ReadRawRecord(c.conn)
		if rerr != nil {
			if ctx.Err() != nil {
				return stats, nil
			}
			return stats, envelope.New(envelope.CodeSlotOffline, "watch stream closed unexpectedly without end record: %v", rerr)
		}
		switch rec.Type {
		case RecordHello:
			prevGen := curHello.StreamGen
			h, herr := c.applyMidstreamHello(rec.Body)
			if herr != nil {
				return stats, herr
			}
			if rawH264 && h.Codec != CodecH264 {
				return stats, envelope.New(envelope.CodeCapabilityUnsupported, "the screen went on in %s; use --format wire", h.Codec)
			}
			if h.StreamGen != prevGen {
				water.Reset() // a new generation counts its seqs afresh
			}
			curHello = h
			stats.Epoch = h.Epoch
			stats.Width = h.Width
			stats.Height = h.Height
			if !rawH264 {
				if err := WriteRawRecord(out, rec.Type, rec.Body); err != nil {
					return stats, err
				}
				stats.Bytes += int64(5 + len(rec.Body))
			}
		case RecordStatus:
			var st StatusMessage
			if derr := DecodeJSONRecord(rec.Body, &st); derr != nil || !st.Valid() {
				return stats, envelope.New(envelope.CodeCapabilityUnsupported, "invalid screen status record")
			}
			if !rawH264 {
				if err := WriteRawRecord(out, rec.Type, rec.Body); err != nil {
					return stats, err
				}
				stats.Bytes += int64(5 + len(rec.Body))
			}
		case RecordVideo:
			vf, derr := DecodeVideoRecord(rec.Body)
			if derr != nil {
				return stats, envelope.New(envelope.CodeInternal, "decode watch video: %v", derr)
			}
			if vf.Epoch > curHello.Epoch {
				return stats, envelope.New(envelope.CodeCapabilityUnsupported, "watch video epoch %d exceeds accepted hello epoch %d", vf.Epoch, curHello.Epoch)
			}
			if vf.Epoch < curHello.Epoch {
				// Drop stale-epoch video so it is never exported or counted (spec §6, S2-6).
				continue
			}
			stats.Epoch = vf.Epoch
			stats.LastSeq = vf.Seq
			if rawH264 {
				n, werr := out.Write(vf.AnnexB)
				stats.Bytes += int64(n)
				if werr != nil {
					return stats, werr
				}
			} else {
				if err := WriteRawRecord(out, rec.Type, rec.Body); err != nil {
					return stats, err
				}
				stats.Bytes += int64(5 + len(rec.Body))
			}
			if seq, ok := water.Consume(vf.Seq, time.Now()); ok {
				report(seq)
			}
			if (vf.Flags & FlagVideoConfig) == 0 {
				stats.Frames++
				if maxFrames > 0 && stats.Frames >= maxFrames {
					return stats, nil
				}
			}
		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			if !rawH264 {
				_ = WriteRawRecord(out, rec.Type, rec.Body)
				stats.Bytes += int64(5 + len(rec.Body))
			}
			if end.Code != "" && end.Code != "ok" {
				return stats, envelope.New(end.Code, "screen stream ended: %s", end.Message)
			}
			return stats, nil
		}
	}
}
