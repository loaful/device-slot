package screen

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/sanitize"
)

// scrcpy v5.0.1 wire constants verified against upstream:
//   - DesktopConnection.java (64-byte device name, dummy byte)
//   - VideoCodec.java (H264 = 0x68323634)
//   - Streamer.java (4-byte codec header, 12-byte session/frame meta, flags)
//   - ControlMessage.java & ControlMessageReader.java (opcodes 0..22)
const (
	ScrcpyDeviceNameFieldLen = 64
	ScrcpyCodecIDH264        = uint32(0x68323634) // ASCII "h264"

	ScrcpyPacketFlagSession  = uint64(1) << 63
	ScrcpyPacketFlagConfig   = uint64(1) << 62
	ScrcpyPacketFlagKeyFrame = uint64(1) << 61
	ScrcpyPacketPTSMask      = (uint64(1) << 61) - 1

	ScrcpyMaxFrameBytes  = 8 * 1024 * 1024
	ScrcpyMaxConfigBytes = 256 * 1024
	ScrcpyMaxDimension   = 16384
	ScrcpyMaxTextBytes   = 300 // ControlMessageReader.INJECT_TEXT_MAX_LENGTH
)

// scrcpy v5.0.1 ControlMessage opcodes (ControlMessage.java:10-32).
const (
	ScrcpyTypeInjectKeycode            uint8 = 0
	ScrcpyTypeInjectText               uint8 = 1
	ScrcpyTypeInjectTouchEvent         uint8 = 2
	ScrcpyTypeInjectScrollEvent        uint8 = 3
	ScrcpyTypeBackOrScreenOn           uint8 = 4
	ScrcpyTypeExpandNotificationPanel  uint8 = 5
	ScrcpyTypeExpandSettingsPanel      uint8 = 6
	ScrcpyTypeCollapsePanels           uint8 = 7
	ScrcpyTypeGetClipboard             uint8 = 8
	ScrcpyTypeSetClipboard             uint8 = 9
	ScrcpyTypeSetDisplayPower          uint8 = 10
	ScrcpyTypeRotateDevice             uint8 = 11
	ScrcpyTypeUHIDCreate               uint8 = 12
	ScrcpyTypeUHIDInput                uint8 = 13
	ScrcpyTypeUHIDDestroy              uint8 = 14
	ScrcpyTypeOpenHardKeyboardSettings uint8 = 15
	ScrcpyTypeStartApp                 uint8 = 16
	ScrcpyTypeResetVideo               uint8 = 17 // host-only; never caller-allowed
	ScrcpyTypeCameraSetTorch           uint8 = 18
	ScrcpyTypeCameraZoomIn             uint8 = 19
	ScrcpyTypeCameraZoomOut            uint8 = 20
	ScrcpyTypeResizeDisplay            uint8 = 21
	ScrcpyTypeScanFile                 uint8 = 22
	ScrcpyMaxKnownOpcode               uint8 = 22
)

// Android KeyEvent / MotionEvent actions.
const (
	AndroidActionDown   uint8 = 0
	AndroidActionUp     uint8 = 1
	AndroidActionMove   uint8 = 2
	AndroidActionCancel uint8 = 3
)

// ValidateCallerScrcpyOpcode enforces the closed host opcode allowlist for
// caller-originated control messages (v0.5.0 spec §3.3). Only opcodes 0..4
// are permitted; RESET_VIDEO (17) is host-only and all clipboard, UHID, app,
// power, rotate, camera, resize, scan, panel, and unknown opcodes are refused.
func ValidateCallerScrcpyOpcode(opcode uint8) error {
	switch opcode {
	case ScrcpyTypeInjectKeycode,
		ScrcpyTypeInjectText,
		ScrcpyTypeInjectTouchEvent,
		ScrcpyTypeInjectScrollEvent,
		ScrcpyTypeBackOrScreenOn:
		return nil
	default:
		return envelope.New(
			envelope.CodeServiceNotAllowed,
			"scrcpy control opcode %d is refused by host policy",
			opcode,
		).WithDetails(map[string]any{"opcode": opcode})
	}
}

// ScrcpyStreamPacket is one decoded record from the scrcpy v5.0.1 video socket.
type ScrcpyStreamPacket struct {
	IsSession      bool
	IsClientResize bool
	Width          uint32
	Height         uint32
	IsConfig       bool
	IsKeyFrame     bool
	PTS            uint64
	Data           []byte
}

// ReadScrcpyDummyByte reads and validates the 1-byte dummy byte written on the
// first accepted socket by DesktopConnection.open().
func ReadScrcpyDummyByte(r io.Reader) error {
	var b [1]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return fmt.Errorf("read scrcpy dummy byte: %w", err)
	}
	if b[0] != 0 {
		return fmt.Errorf("unexpected scrcpy dummy byte 0x%02x (want 0x00)", b[0])
	}
	return nil
}

// ReadScrcpyVideoStartup reads and validates the scrcpy v5.0.1 startup headers
// on video socket #1 after socket #2 is accepted:
//   - 64-byte UTF-8 NUL-padded device name (DesktopConnection.sendDeviceMeta)
//   - 4-byte codec ID == 0x68323634 ("h264", Streamer.writeVideoHeader)
//   - initial 12-byte session meta packet carrying (width, height) (Streamer.writeSessionMeta)
func ReadScrcpyVideoStartup(r io.Reader) (deviceName string, width, height uint32, err error) {
	var nameBuf [ScrcpyDeviceNameFieldLen]byte
	if _, err := io.ReadFull(r, nameBuf[:]); err != nil {
		return "", 0, 0, fmt.Errorf("read scrcpy device meta: %w", err)
	}
	end := len(nameBuf)
	for i, c := range nameBuf {
		if c == 0 {
			end = i
			break
		}
	}
	deviceName = strings.TrimSpace(sanitize.Strip(string(nameBuf[:end])))

	var codecBuf [4]byte
	if _, err := io.ReadFull(r, codecBuf[:]); err != nil {
		return "", 0, 0, fmt.Errorf("read scrcpy video codec header: %w", err)
	}
	codecID := binary.BigEndian.Uint32(codecBuf[:])
	if codecID != ScrcpyCodecIDH264 {
		return "", 0, 0, fmt.Errorf("unsupported or error scrcpy video codec id 0x%08x (want h264 0x%08x)", codecID, ScrcpyCodecIDH264)
	}

	pkt, err := ReadScrcpyStreamPacket(r)
	if err != nil {
		return "", 0, 0, fmt.Errorf("read initial scrcpy session meta: %w", err)
	}
	if !pkt.IsSession {
		return "", 0, 0, fmt.Errorf("expected initial scrcpy v5 session meta packet before video frames")
	}
	return deviceName, pkt.Width, pkt.Height, nil
}

// ReadScrcpyStreamPacket reads one scrcpy v5.0.1 12-byte header and optional
// payload from the video socket (Streamer.java:91-124).
func ReadScrcpyStreamPacket(r io.Reader) (ScrcpyStreamPacket, error) {
	var hdr [12]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return ScrcpyStreamPacket{}, err
	}
	ptsAndFlags := binary.BigEndian.Uint64(hdr[0:8])
	if (ptsAndFlags & ScrcpyPacketFlagSession) != 0 {
		flags := binary.BigEndian.Uint32(hdr[0:4])
		w := binary.BigEndian.Uint32(hdr[4:8])
		h := binary.BigEndian.Uint32(hdr[8:12])
		if w == 0 || h == 0 || w > ScrcpyMaxDimension || h > ScrcpyMaxDimension {
			return ScrcpyStreamPacket{}, fmt.Errorf("invalid scrcpy session dimensions %dx%d", w, h)
		}
		return ScrcpyStreamPacket{
			IsSession:      true,
			IsClientResize: (flags & 1) != 0,
			Width:          w,
			Height:         h,
		}, nil
	}

	size := binary.BigEndian.Uint32(hdr[8:12])
	isConfig := (ptsAndFlags & ScrcpyPacketFlagConfig) != 0
	isKey := !isConfig && (ptsAndFlags&ScrcpyPacketFlagKeyFrame) != 0
	maxSize := uint32(ScrcpyMaxFrameBytes)
	if isConfig {
		maxSize = ScrcpyMaxConfigBytes
	}
	if size == 0 || size > maxSize {
		return ScrcpyStreamPacket{}, fmt.Errorf("invalid scrcpy packet size %d (max %d)", size, maxSize)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return ScrcpyStreamPacket{}, err
	}
	var pts uint64
	if !isConfig {
		pts = ptsAndFlags & ScrcpyPacketPTSMask
	}
	return ScrcpyStreamPacket{
		IsConfig:   isConfig,
		IsKeyFrame: isKey,
		PTS:        pts,
		Data:       data,
	}, nil
}

// EncodeScrcpyInjectKeycode encodes TYPE_INJECT_KEYCODE (14 bytes).
func EncodeScrcpyInjectKeycode(action uint8, keycode, repeat, metaState int32) []byte {
	var b [14]byte
	b[0] = ScrcpyTypeInjectKeycode
	b[1] = action
	binary.BigEndian.PutUint32(b[2:6], uint32(keycode))
	binary.BigEndian.PutUint32(b[6:10], uint32(repeat))
	binary.BigEndian.PutUint32(b[10:14], uint32(metaState))
	return b[:]
}

// EncodeScrcpyInjectText encodes TYPE_INJECT_TEXT (5 + len(text) bytes).
func EncodeScrcpyInjectText(text string) ([]byte, error) {
	if !utf8.ValidString(text) {
		return nil, envelope.New(envelope.CodeInvalidInput, "text must be valid UTF-8")
	}
	if len(text) == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "text must be non-empty")
	}
	if len(text) > ScrcpyMaxTextBytes {
		return nil, envelope.New(envelope.CodeInvalidInput, "text length %d exceeds scrcpy limit %d bytes", len(text), ScrcpyMaxTextBytes)
	}
	b := make([]byte, 5+len(text))
	b[0] = ScrcpyTypeInjectText
	binary.BigEndian.PutUint32(b[1:5], uint32(len(text)))
	copy(b[5:], text)
	return b, nil
}

// EncodeScrcpyInjectTouch encodes TYPE_INJECT_TOUCH_EVENT (32 bytes).
func EncodeScrcpyInjectTouch(action uint8, pointerID int64, x, y int32, screenW, screenH uint16, pressure float32, actionButton, buttons int32) []byte {
	var b [32]byte
	b[0] = ScrcpyTypeInjectTouchEvent
	b[1] = action
	binary.BigEndian.PutUint64(b[2:10], uint64(pointerID))
	binary.BigEndian.PutUint32(b[10:14], uint32(x))
	binary.BigEndian.PutUint32(b[14:18], uint32(y))
	binary.BigEndian.PutUint16(b[18:20], screenW)
	binary.BigEndian.PutUint16(b[20:22], screenH)
	binary.BigEndian.PutUint16(b[22:24], floatToU16FixedPoint(pressure))
	binary.BigEndian.PutUint32(b[24:28], uint32(actionButton))
	binary.BigEndian.PutUint32(b[28:32], uint32(buttons))
	return b[:]
}

// EncodeScrcpyInjectScroll encodes TYPE_INJECT_SCROLL_EVENT (21 bytes).
// hScroll and vScroll are in scrcpy's [-16, 16] range.
func EncodeScrcpyInjectScroll(x, y int32, screenW, screenH uint16, hScroll, vScroll float32, buttons int32) []byte {
	var b [21]byte
	b[0] = ScrcpyTypeInjectScrollEvent
	binary.BigEndian.PutUint32(b[1:5], uint32(x))
	binary.BigEndian.PutUint32(b[5:9], uint32(y))
	binary.BigEndian.PutUint16(b[9:11], screenW)
	binary.BigEndian.PutUint16(b[11:13], screenH)
	binary.BigEndian.PutUint16(b[13:15], uint16(floatToI16FixedPoint(hScroll/16.0)))
	binary.BigEndian.PutUint16(b[15:17], uint16(floatToI16FixedPoint(vScroll/16.0)))
	binary.BigEndian.PutUint32(b[17:21], uint32(buttons))
	return b[:]
}

// EncodeScrcpyBackOrScreenOn encodes TYPE_BACK_OR_SCREEN_ON (2 bytes).
func EncodeScrcpyBackOrScreenOn(action uint8) []byte {
	return []byte{ScrcpyTypeBackOrScreenOn, action}
}

// EncodeScrcpyResetVideo encodes host-only TYPE_RESET_VIDEO (1 byte).
func EncodeScrcpyResetVideo() []byte {
	return []byte{ScrcpyTypeResetVideo}
}

func floatToU16FixedPoint(v float32) uint16 {
	if math.IsNaN(float64(v)) || v <= 0 {
		return 0
	}
	if v >= 1 {
		return 0xffff
	}
	n := uint32(math.Round(float64(v) * 65536.0))
	if n >= 0xffff {
		return 0xffff
	}
	return uint16(n)
}

func floatToI16FixedPoint(v float32) int16 {
	if math.IsNaN(float64(v)) {
		return 0
	}
	if v >= 1 {
		return 0x7fff
	}
	if v <= -1 {
		return -0x8000
	}
	n := int32(math.Round(float64(v) * 32768.0))
	if n > 0x7fff {
		return 0x7fff
	}
	if n < -0x8000 {
		return -0x8000
	}
	return int16(n)
}

// drainDeviceMessages reads and discards any DeviceMessage frames written by
// scrcpy-server on control socket #2 so the socket buffer never stalls.
func drainDeviceMessages(r io.Reader) {
	var typ [1]byte
	for {
		if _, err := io.ReadFull(r, typ[:]); err != nil {
			return
		}
		switch typ[0] {
		case 0: // TYPE_CLIPBOARD: 4-byte len + text
			var lbuf [4]byte
			if _, err := io.ReadFull(r, lbuf[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(lbuf[:])
			if n > 262144 {
				return
			}
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return
			}
		case 1: // TYPE_ACK_CLIPBOARD: 8-byte seq
			if _, err := io.CopyN(io.Discard, r, 8); err != nil {
				return
			}
		case 2: // TYPE_UHID_OUTPUT: 2-byte id + 2-byte len + data
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint16(hdr[2:4])
			if _, err := io.CopyN(io.Discard, r, int64(n)); err != nil {
				return
			}
		default:
			return
		}
	}
}
