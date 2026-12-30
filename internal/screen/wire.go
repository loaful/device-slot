package screen

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
)

// WireProtocol is the versioned device-slot screen wire protocol spoken over
// screen.sock and the screen tunnel lane (v1.0.0 spec §6).
const WireProtocol = "device-slot-screen/2"

// RecordType identifies one framed device-slot-screen/2 record:
//
//	[length: uint32 big-endian][type: uint8][body: length-1 bytes]
type RecordType uint8

const (
	RecordHello   RecordType = 0x01
	RecordVideo   RecordType = 0x02
	RecordInput   RecordType = 0x03
	RecordAck     RecordType = 0x04
	RecordControl RecordType = 0x05
	RecordEnd     RecordType = 0x06
	// RecordStatus (h2c, JSON) is a non-terminal link status record: the
	// screen.sock proxy of a remote lease announces a carrier switch or
	// reconnect and its recovery (v0.9.0 spec §11). Local screen servers
	// never send it.
	RecordStatus RecordType = 0x07
)

// Video record flag bits in RecordVideo header.
const (
	FlagVideoConfig   uint8 = 1 << 0
	FlagVideoKeyFrame uint8 = 1 << 1
	FlagVideoSnapshot uint8 = 1 << 2
)

const (
	videoHeaderSize      = 4 + 8 + 8 + 1 + 4 // epoch(4) + seq(8) + pts_us(8) + flags(1) + capture_age_ms(4) = 25 bytes
	maxWireRecordBytes   = 8*1024*1024 + 64
	maxControlRecordBody = 64 * 1024
)

// Closed device-slot-screen/2 codec, platform, device_kind, and input op
// vocabularies (v1.0.0 spec §6).
const (
	CodecH264  = "h264"
	CodecMJPEG = "mjpeg"

	PlatformAndroid = "android"
	PlatformIOS     = "ios"

	DeviceKindPhysical  = "physical"
	DeviceKindEmulator  = "emulator"
	DeviceKindSimulator = "simulator"
)

// Why an iOS screen is not H.264 (HelloMessage.Fallback).
const (
	FallbackVideoMissing = "video_encoder_missing" // `device-slot lend setup --ios` brings it
	FallbackVideoFailed  = "video_encoder_failed"
)

// ValidFallback reports whether f is empty or one of the closed reasons.
func ValidFallback(f string) bool {
	return f == "" || f == FallbackVideoMissing || f == FallbackVideoFailed
}

// ValidCodec reports whether c is a closed device-slot-screen/2 codec.
func ValidCodec(c string) bool {
	return c == CodecH264 || c == CodecMJPEG
}

// ValidPlatform reports whether p is a closed device-slot-screen/2 platform.
func ValidPlatform(p string) bool {
	return p == PlatformAndroid || p == PlatformIOS
}

// ValidDeviceKind reports whether k is a closed device-slot-screen/2 device kind.
func ValidDeviceKind(k string) bool {
	return k == DeviceKindPhysical || k == DeviceKindEmulator || k == DeviceKindSimulator
}

// AndroidInputOps returns the closed scrcpy input op list advertised in Android Hellos.
func AndroidInputOps() []string {
	return []string{"touch", "key", "text", "scroll", "back_or_screen_on"}
}

// IOSInputOps returns the closed WDA input op list advertised in iOS Hellos (spec §6).
func IOSInputOps() []string {
	return []string{"tap", "swipe", "long_press", "text", "home", "volume_up", "volume_down", "lock"}
}

// ValidInputOp reports whether op belongs to the closed Android or iOS input op set.
func ValidInputOp(op string) bool {
	switch op {
	case "touch", "key", "text", "scroll", "back_or_screen_on",
		"tap", "swipe", "long_press", "home", "volume_up", "volume_down", "lock":
		return true
	default:
		return false
	}
}

// HelloMessage is the JSON body of RecordHello (h2c). Sent immediately on
// connect and again whenever the geometry epoch changes.
type HelloMessage struct {
	Protocol string `json:"protocol"`
	Rights   Rights `json:"rights"`
	Codec    string `json:"codec"`
	// Fallback is why an iOS screen shows MJPEG and not H.264.
	Fallback   string   `json:"fallback,omitempty"`
	Platform   string   `json:"platform"`
	DeviceKind string   `json:"device_kind"`
	Input      []string `json:"input,omitempty"`
	Epoch      uint32   `json:"epoch"`
	Width      uint32   `json:"width"`
	Height     uint32   `json:"height"`
	// DeviceWidth and DeviceHeight carry the device's effective display pixel
	// dimensions oriented to match Width x Height (Android `wm size` preferring
	// Override size over Physical size to match Android input/UI coordinates;
	// iOS simulator main display pixels from `simctl io enumerate`; omitted
	// when unknown).
	DeviceWidth    uint32 `json:"device_width,omitempty"`
	DeviceHeight   uint32 `json:"device_height,omitempty"`
	DeviceName     string `json:"device_name,omitempty"`
	InitialCredits uint32 `json:"initial_credits,omitempty"`
	// StreamGen identifies the capture attachment this Hello belongs to: a
	// decimal uint64 (JSON string for JS uint64 fidelity), >= 1, that
	// strictly increases every time a lease-scoped capture is attached to a
	// new screen lane or restarted (v0.9.0 spec §11). Clients echo it on
	// every input, control, and credit record so a stale record queued
	// before a switch can never act on the new attachment.
	StreamGen string `json:"stream_gen,omitempty"`
}

// after reports whether h is of a later capture than o, or later in the same one.
func (h HelloMessage) after(o HelloMessage) bool {
	hg, _ := ParseStreamGen(h.StreamGen)
	og, _ := ParseStreamGen(o.StreamGen)
	return hg > og || hg == og && h.Epoch > o.Epoch
}

func (h HelloMessage) sameSize(o HelloMessage) bool {
	return h.Width == o.Width && h.Height == o.Height
}

// sameShape reports whether h can be o in another scale. An encoder rounds each
// side to a multiple of 8 or 16, which is up to 3% of a small picture.
func (h HelloMessage) sameShape(o HelloMessage) bool {
	a, b := uint64(h.Width)*uint64(o.Height), uint64(o.Width)*uint64(h.Height)
	return max(a, b)-min(a, b) <= max(a, b)/32
}

// alignDeviceDims returns (physW, physH) oriented to match the encoded frame's
// aspect orientation (portrait vs landscape). Returns (0, 0) when physical
// dimensions are unknown so callers never receive fabricated device dimensions.
func alignDeviceDims(physW, physH, frameW, frameH uint32) (uint32, uint32) {
	if physW == 0 || physH == 0 {
		return 0, 0
	}
	if frameW > 0 && frameH > 0 && (physW > physH) != (frameW > frameH) {
		return physH, physW
	}
	return physW, physH
}

// ValidateHello enforces device-slot-screen/2's closed Hello contract:
// protocol must equal device-slot-screen/2 (screen/1 rejected), codec in
// {h264, mjpeg}, platform in {android, ios}, device_kind in
// {physical, emulator, simulator}, epoch >= 1, valid rights, closed input ops,
// and canonical stream_gen when present.
func ValidateHello(h HelloMessage) error {
	if h.Protocol != WireProtocol {
		return fmt.Errorf("unsupported screen protocol %q (want %q)", h.Protocol, WireProtocol)
	}
	if !ValidRights(h.Rights) {
		return fmt.Errorf("invalid screen rights %q", h.Rights)
	}
	if !ValidCodec(h.Codec) {
		return fmt.Errorf("unsupported screen codec %q", h.Codec)
	}
	if !ValidFallback(h.Fallback) || h.Fallback != "" && h.Codec != CodecMJPEG {
		return fmt.Errorf("unsupported screen fallback %q of codec %q", h.Fallback, h.Codec)
	}
	if !ValidPlatform(h.Platform) {
		return fmt.Errorf("unsupported screen platform %q", h.Platform)
	}
	if !ValidDeviceKind(h.DeviceKind) {
		return fmt.Errorf("unsupported screen device_kind %q", h.DeviceKind)
	}
	if h.Epoch == 0 {
		return fmt.Errorf("screen hello epoch must be >= 1")
	}
	if (h.DeviceWidth == 0) != (h.DeviceHeight == 0) {
		return fmt.Errorf("screen hello device dimensions must set both device_width and device_height or neither")
	}
	if len(h.Input) > 16 {
		return fmt.Errorf("screen hello input list exceeds cap (%d)", len(h.Input))
	}
	seen := make(map[string]struct{}, len(h.Input))
	for _, op := range h.Input {
		if !ValidInputOp(op) {
			return fmt.Errorf("unsupported screen input op %q", op)
		}
		if _, dup := seen[op]; dup {
			return fmt.Errorf("duplicate screen input op %q", op)
		}
		seen[op] = struct{}{}
	}
	if h.StreamGen != "" {
		if _, ok := ParseStreamGen(h.StreamGen); !ok {
			return fmt.Errorf("hello stream_gen %q is not a canonical generation", h.StreamGen)
		}
	}
	return nil
}

// ValidateMidstreamHello validates a mid-stream or reattach Hello transition
// from prev to next (spec §6, S2-6):
//   - next must pass ValidateHello
//   - platform and device_kind cannot change mid-session, and the codec only
//     with a new stream_gen
//   - when allowGenAdvance is false (same lane), stream_gen must match prev
//     and epoch must not go backward (next.Epoch >= prev.Epoch)
//   - when allowGenAdvance is true (proxy/client across reattach), a changed
//     stream_gen must strictly increase; on the same stream_gen, epoch must
//     not go backward.
func ValidateMidstreamHello(prev, next HelloMessage, allowGenAdvance bool) error {
	if err := ValidateHello(next); err != nil {
		return err
	}
	if prev.Codec != "" && next.Codec != prev.Codec && (!allowGenAdvance || next.StreamGen == prev.StreamGen) {
		return fmt.Errorf("midstream codec change %q -> %q refused", prev.Codec, next.Codec)
	}
	if prev.Platform != "" && next.Platform != prev.Platform {
		return fmt.Errorf("midstream platform change %q -> %q refused", prev.Platform, next.Platform)
	}
	if prev.DeviceKind != "" && next.DeviceKind != prev.DeviceKind {
		return fmt.Errorf("midstream device_kind change %q -> %q refused", prev.DeviceKind, next.DeviceKind)
	}
	if prev.StreamGen != "" && next.StreamGen != prev.StreamGen {
		if !allowGenAdvance {
			return fmt.Errorf("midstream stream_gen change %q -> %q refused on same lane", prev.StreamGen, next.StreamGen)
		}
		prevGen, okPrev := ParseStreamGen(prev.StreamGen)
		nextGen, okNext := ParseStreamGen(next.StreamGen)
		if !okPrev || !okNext || nextGen <= prevGen {
			return fmt.Errorf("retrograde or invalid stream_gen transition %q -> %q", prev.StreamGen, next.StreamGen)
		}
		return nil
	}
	if prev.Epoch > 0 && next.Epoch < prev.Epoch {
		return fmt.Errorf("retrograde geometry epoch %d -> %d refused", prev.Epoch, next.Epoch)
	}
	return nil
}

// VideoFrame is the decoded payload of RecordVideo (h2c).
type VideoFrame struct {
	Epoch        uint32
	Seq          uint64
	PTS          uint64 // microseconds
	Flags        uint8
	CaptureAgeMs uint32
	AnnexB       []byte
}

// InputMessage is the JSON body of RecordInput (c2h).
type InputMessage struct {
	ID           uint64  `json:"id"`
	Epoch        uint32  `json:"epoch"`
	Op           string  `json:"op"`
	ScrcpyOpcode *uint8  `json:"scrcpy_opcode,omitempty"` // rejected if disallowed
	Action       string  `json:"action,omitempty"`        // down | up | move | cancel
	PointerID    int64   `json:"pointer_id,omitempty"`
	X            int32   `json:"x,omitempty"`
	Y            int32   `json:"y,omitempty"`
	Width        uint16  `json:"width,omitempty"`
	Height       uint16  `json:"height,omitempty"`
	Pressure     float32 `json:"pressure,omitempty"`
	ActionButton int32   `json:"action_button,omitempty"`
	Buttons      int32   `json:"buttons,omitempty"`
	Keycode      int32   `json:"keycode,omitempty"`
	Repeat       int32   `json:"repeat,omitempty"`
	MetaState    int32   `json:"meta_state,omitempty"`
	Text         string  `json:"text,omitempty"`
	HScroll      float32 `json:"h_scroll,omitempty"`
	VScroll      float32 `json:"v_scroll,omitempty"`
	CreditSeq    uint64  `json:"credit_seq,omitempty"` // piggybacked cumulative video credit
	StreamGen    string  `json:"stream_gen,omitempty"` // echoed Hello.stream_gen
}

// placed reports whether m names a place on the picture.
func (m *InputMessage) placed() bool {
	switch m.Op {
	case "touch", "scroll", "tap", "swipe", "long_press":
		return true
	}
	return false
}

// AckMessage is the JSON body of RecordAck (h2c input ack / echo reply, or c2h
// cumulative video credit ack).
type AckMessage struct {
	ID        uint64        `json:"id,omitempty"`
	Seq       uint64        `json:"seq,omitempty"`
	OK        bool          `json:"ok"`
	Code      envelope.Code `json:"code,omitempty"`
	Message   string        `json:"message,omitempty"`
	Coalesced bool          `json:"coalesced,omitempty"`
	EchoNonce uint64        `json:"echo_nonce,omitempty"`
	// StreamGen is echoed on c2h credit acks; on h2c it names the
	// attachment an interrupted request belonged to.
	StreamGen string `json:"stream_gen,omitempty"`
	// Interrupted (h2c, with ok=false and no code) means the request was
	// not executed because its stream generation ended (a carrier switch
	// or reconnect). It is not an error: the client drops the request and
	// resumes on the next Hello.
	Interrupted bool `json:"interrupted,omitempty"`
}

// ControlMessage is the JSON body of RecordControl (c2h).
type ControlMessage struct {
	Op    string `json:"op"` // "stream" | "shot" | "credit" | "echo"
	Fresh bool   `json:"fresh,omitempty"`
	Seq   uint64 `json:"seq,omitempty"`
	Nonce uint64 `json:"nonce,omitempty"`
	RTTMs uint32 `json:"rtt_ms,omitempty"`
	// StreamGen echoes Hello.stream_gen (optional on local servers).
	StreamGen string `json:"stream_gen,omitempty"`
}

// Link states, boot phases, and reasons a RecordStatus may carry (closed sets).
const (
	StatusBooting      = "booting"
	StatusSwitching    = "switching"
	StatusReconnecting = "reconnecting"
	StatusLive         = "live"

	BootPhaseStarting  = "starting"
	BootPhaseBooting   = "booting"
	BootPhaseMigration = "migration"
	BootPhaseReady     = "ready"
	BootPhaseFailed    = "failed"

	StatusReasonCarrierLost = "carrier_lost"
	StatusReasonLaneLost    = "lane_lost"
	StatusReasonPlanned     = "planned_switch"
	StatusReasonDegraded    = "degraded"
	StatusReasonUpgrade     = "upgrade"
	StatusReasonRecovered   = "recovered"
)

// ValidBootPhase reports whether p is a closed simulator boot phase enum value.
func ValidBootPhase(p string) bool {
	switch p {
	case BootPhaseStarting, BootPhaseBooting, BootPhaseMigration, BootPhaseReady, BootPhaseFailed:
		return true
	default:
		return false
	}
}

// StatusMessage is the JSON body of RecordStatus (h2c). It carries no peer
// text, addresses, URLs, candidates, keys, or identifiers.
type StatusMessage struct {
	State     string `json:"state"`                // booting | switching | reconnecting | live
	BootPhase string `json:"boot_phase,omitempty"` // closed boot phase enum (only when state == booting)
	Path      string `json:"path,omitempty"`       // direct_lan | direct_p2p | turn_udp | relay
	RTTMs     uint32 `json:"rtt_ms,omitempty"`     // smoothed carrier RTT when known
	Reason    string `json:"reason,omitempty"`     // closed reason enum
}

// Valid reports whether m uses only the closed vocabularies.
func (m StatusMessage) Valid() bool {
	switch m.State {
	case StatusBooting, StatusSwitching, StatusReconnecting, StatusLive:
	default:
		return false
	}
	if m.BootPhase != "" {
		if m.State != StatusBooting || !ValidBootPhase(m.BootPhase) {
			return false
		}
	}
	switch m.Path {
	case "", "direct_lan", "direct_p2p", "turn_udp", "relay":
	default:
		return false
	}
	switch m.Reason {
	case "", StatusReasonCarrierLost, StatusReasonLaneLost, StatusReasonPlanned, StatusReasonDegraded, StatusReasonUpgrade, StatusReasonRecovered:
	default:
		return false
	}
	return true
}

// DecodeStatusRecord strictly decodes a RecordStatus body: unknown fields and
// values outside the closed state/boot_phase/path/reason enums are refused.
func DecodeStatusRecord(body []byte) (StatusMessage, error) {
	var st StatusMessage
	if err := DecodeJSONRecord(body, &st); err != nil {
		return StatusMessage{}, err
	}
	if !st.Valid() {
		return StatusMessage{}, fmt.Errorf("status record outside the closed state/boot_phase/path/reason enums")
	}
	return st, nil
}

// DecodeHelloRecord strictly decodes and validates a device-slot-screen/2
// RecordHello body. Unknown fields, screen/1, unknown codec/platform/kind,
// epoch 0, unknown input ops, and non-canonical stream_gen fail closed.
func DecodeHelloRecord(body []byte) (HelloMessage, error) {
	var h HelloMessage
	if err := DecodeJSONRecord(body, &h); err != nil {
		return HelloMessage{}, err
	}
	if err := ValidateHello(h); err != nil {
		return HelloMessage{}, err
	}
	return h, nil
}

// FormatStreamGen renders a stream generation for the wire.
func FormatStreamGen(g uint64) string { return strconv.FormatUint(g, 10) }

// ParseStreamGen parses a wire stream generation: a canonical decimal
// uint64 >= 1 (no sign, no leading zeros).
func ParseStreamGen(s string) (uint64, bool) {
	if s == "" || len(s) > 20 || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	g, err := strconv.ParseUint(s, 10, 64)
	if err != nil || g == 0 {
		return 0, false
	}
	return g, true
}

// StaleStreamGen reports whether a c2h record echoing echoed (empty: not
// echoed) belongs to an attachment other than current. A client that does
// not echo the generation is treated as current.
func StaleStreamGen(echoed string, current uint64) bool {
	if echoed == "" {
		return false
	}
	g, ok := ParseStreamGen(echoed)
	return !ok || g != current
}

// EndMessage is the JSON body of RecordEnd (h2c).
type EndMessage struct {
	Code    envelope.Code `json:"code"`
	Message string        `json:"message,omitempty"`
}

// RawRecord is one framed device-slot-screen/2 record on the wire.
type RawRecord struct {
	Type RecordType
	Body []byte
}

func encodeRawRecordBytes(typ RecordType, body []byte) ([]byte, error) {
	total := 1 + len(body)
	if total > maxWireRecordBytes {
		return nil, fmt.Errorf("screen wire record too large (%d bytes)", total)
	}
	buf := make([]byte, 4+total)
	binary.BigEndian.PutUint32(buf[0:4], uint32(total))
	buf[4] = byte(typ)
	copy(buf[5:], body)
	return buf, nil
}

func encodeJSONRecordBytes(typ RecordType, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return encodeRawRecordBytes(typ, raw)
}

// encodeVideoRecordBytesInto encodes f into dst when cap(dst) is sufficient,
// otherwise allocating a new slice. Callers that reuse dst must write the
// returned slice synchronously before the next call and never pass it across
// goroutines.
func encodeVideoRecordBytesInto(dst []byte, f VideoFrame) ([]byte, error) {
	total := 1 + videoHeaderSize + len(f.AnnexB)
	if total > maxWireRecordBytes {
		return nil, fmt.Errorf("video wire record too large (%d bytes)", total)
	}
	need := 4 + total
	var buf []byte
	if cap(dst) >= need {
		buf = dst[:need]
	} else {
		buf = make([]byte, need)
	}
	binary.BigEndian.PutUint32(buf[0:4], uint32(total))
	buf[4] = byte(RecordVideo)
	binary.BigEndian.PutUint32(buf[5:9], f.Epoch)
	binary.BigEndian.PutUint64(buf[9:17], f.Seq)
	binary.BigEndian.PutUint64(buf[17:25], f.PTS)
	buf[25] = f.Flags
	binary.BigEndian.PutUint32(buf[26:30], f.CaptureAgeMs)
	copy(buf[30:], f.AnnexB)
	return buf, nil
}

func encodeVideoRecordBytes(f VideoFrame) ([]byte, error) {
	return encodeVideoRecordBytesInto(nil, f)
}

// WriteRawRecord writes one length-prefixed record to w in a single Write call.
func WriteRawRecord(w io.Writer, typ RecordType, body []byte) error {
	buf, err := encodeRawRecordBytes(typ, body)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// ReadRawRecord reads one length-prefixed record from r.
// Reads the 5-byte [len:4][type:1] header in a single ReadFull call, then the
// body (when non-empty) in one more ReadFull call.
func ReadRawRecord(r io.Reader) (RawRecord, error) {
	var hdr [5]byte
	if n, err := io.ReadFull(r, hdr[:]); err != nil {
		if n == 4 && errors.Is(err, io.ErrUnexpectedEOF) {
			if total := binary.BigEndian.Uint32(hdr[:4]); total < 1 || total > maxWireRecordBytes {
				return RawRecord{}, fmt.Errorf("invalid screen wire record length %d", total)
			}
		}
		return RawRecord{}, err
	}
	total := binary.BigEndian.Uint32(hdr[:4])
	if total < 1 || total > maxWireRecordBytes {
		return RawRecord{}, fmt.Errorf("invalid screen wire record length %d", total)
	}
	typ := RecordType(hdr[4])
	bodyLen := total - 1
	if typ != RecordVideo && bodyLen > maxControlRecordBody {
		return RawRecord{}, fmt.Errorf("control record type 0x%02x length %d exceeds limit %d", typ, bodyLen, maxControlRecordBody)
	}
	body := make([]byte, bodyLen)
	if bodyLen > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return RawRecord{}, err
		}
	}
	return RawRecord{Type: typ, Body: body}, nil
}

// WriteJSONRecord marshals v and writes it as a length-prefixed wire record.
func WriteJSONRecord(w io.Writer, typ RecordType, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteRawRecord(w, typ, raw)
}

// WriteVideoRecord encodes and writes one RecordVideo in a single write.
func WriteVideoRecord(w io.Writer, f VideoFrame) error {
	buf, err := encodeVideoRecordBytes(f)
	if err != nil {
		return err
	}
	_, err = w.Write(buf)
	return err
}

// DecodeVideoRecord decodes the body of a RecordVideo.
func DecodeVideoRecord(body []byte) (VideoFrame, error) {
	if len(body) < videoHeaderSize {
		return VideoFrame{}, fmt.Errorf("short video record body (%d bytes)", len(body))
	}
	epoch := binary.BigEndian.Uint32(body[0:4])
	if epoch == 0 {
		return VideoFrame{}, fmt.Errorf("video record epoch must be >= 1")
	}
	return VideoFrame{
		Epoch:        epoch,
		Seq:          binary.BigEndian.Uint64(body[4:12]),
		PTS:          binary.BigEndian.Uint64(body[12:20]),
		Flags:        body[20],
		CaptureAgeMs: binary.BigEndian.Uint32(body[21:25]),
		AnnexB:       body[25:],
	}, nil
}

// DecodeJSONRecord decodes a JSON wire record body strictly.
func DecodeJSONRecord(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

var namedKeycodes = map[string]int32{
	"HOME":        3,
	"BACK":        4,
	"CALL":        5,
	"ENDCALL":     6,
	"DPAD_UP":     19,
	"DPAD_DOWN":   20,
	"DPAD_LEFT":   21,
	"DPAD_RIGHT":  22,
	"DPAD_CENTER": 23,
	"VOLUME_UP":   24,
	"VOLUME_DOWN": 25,
	"POWER":       26,
	"CAMERA":      27,
	"CLEAR":       28,
	"TAB":         61,
	"SPACE":       62,
	"ENTER":       66,
	"DEL":         67,
	"BACKSPACE":   67,
	"MENU":        82,
	"SEARCH":      84,
	"MEDIA_PLAY":  126,
	"MEDIA_PAUSE": 127,
	"ESCAPE":      111,
	"ESC":         111,
	"FORWARD_DEL": 112,
	"MOVE_HOME":   122,
	"MOVE_END":    123,
	"APP_SWITCH":  187,
	"RECENTS":     187,
	"SLEEP":       223,
	"WAKEUP":      224,
}

// ParseKeycode parses either a positive Android KeyEvent numeric code or a
// symbolic key name (with or without the KEYCODE_ prefix, case-insensitive).
func ParseKeycode(raw string) (int32, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, envelope.New(envelope.CodeInvalidInput, "keycode must be non-empty")
	}
	if n, err := strconv.ParseInt(s, 10, 32); err == nil {
		if n < 0 || n > 10000 {
			return 0, envelope.New(envelope.CodeInvalidInput, "keycode %d out of valid Android range 0..10000", n)
		}
		return int32(n), nil
	}
	up := strings.ToUpper(s)
	up = strings.TrimPrefix(up, "KEYCODE_")
	if code, ok := namedKeycodes[up]; ok {
		return code, nil
	}
	return 0, envelope.New(envelope.CodeInvalidInput, "unknown keycode %q (pass an Android integer keycode or name such as BACK, HOME, ENTER, POWER, DEL)", raw)
}
