// Package adbproto implements ADB smart-socket wire framing, service
// classification, and lease-profile allowlist enforcement (spec §5.1, §5.3,
// §5.4, §9). It is pure protocol and policy logic with zero process execution,
// filesystem access, or network listeners.
package adbproto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// ProtocolVersion is ADB server protocol version 41 ("0029"), matching
	// stock adb client 1.0.41 / platform-tools 37.x (spec §5, H3, E3).
	ProtocolVersion = "0029"

	// MaxControlMessageBytes caps any single smart-socket length-prefixed
	// control request or response so malformed headers cannot exhaust memory.
	MaxControlMessageBytes = 64 * 1024

	// MaxUnixSocketPathBytes is the measured macOS AF_UNIX sun_path limit
	// (spec §5, A1: 103 bytes passed, 104 failed).
	MaxUnixSocketPathBytes = 103

	// MaxReverseMappingsPerLease bounds reverse mappings per lease (spec §5.3).
	MaxReverseMappingsPerLease = 16

	// MinReverseDevicePort is the lowest device-side TCP port allowed for
	// reverse mappings (spec §5.3: 1024-65535 only).
	MinReverseDevicePort = 1024
)

// WireFailError is returned when an ADB smart-socket peer responds with FAIL.
type WireFailError struct {
	Message string
}

func (e *WireFailError) Error() string {
	return "adb FAIL: " + e.Message
}

// ServiceNotAllowedError records a refused ADB service along with its exact
// raw service string (spec §5.1, §9).
type ServiceNotAllowedError struct {
	Service  string
	Reason   string
	WireHint string
}

func (e *ServiceNotAllowedError) Error() string {
	return e.WireMessage()
}

// WireMessage returns the FAIL payload sent on the ADB smart-socket wire.
// It always begins with "service_not_allowed: " followed by the exact raw
// service string so callers can distinguish policy refusals without prose parsing.
// When WireHint is set (for actionable guardrails such as unbounded remote
// logcat), the hint is appended in parentheses so stock adb surfaces it on stderr.
func (e *ServiceNotAllowedError) WireMessage() string {
	base := string(envelope.CodeServiceNotAllowed) + ": " + e.Service
	if e.WireHint != "" {
		return base + " (" + e.WireHint + ")"
	}
	return base
}

// AsEnvelope converts the refusal into a structured device-slot envelope error.
func (e *ServiceNotAllowedError) AsEnvelope() *envelope.Error {
	details := map[string]any{"service": e.Service}
	if e.Reason != "" {
		details["reason"] = e.Reason
	}
	ae := envelope.New(envelope.CodeServiceNotAllowed, "%s", e.WireMessage()).WithDetails(details)
	if e.WireHint != "" {
		ae = ae.WithHint(e.WireHint)
	}
	return ae
}

// ReadMessageBytes reads one 4-hex-digit length-prefixed ADB smart-socket frame,
// preserving embedded NUL bytes intact (required for abb: and abb_exec: framing).
func ReadMessageBytes(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n, err := parseHexLen(hdr[:])
	if err != nil {
		return nil, err
	}
	if n > MaxControlMessageBytes {
		return nil, fmt.Errorf("adb control message length %d exceeds limit %d", n, MaxControlMessageBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// ReadMessage reads one length-prefixed ADB smart-socket frame as a string.
func ReadMessage(r io.Reader) (string, error) {
	b, err := ReadMessageBytes(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// WriteMessageBytes writes one 4-hex-digit length-prefixed ADB smart-socket frame.
func WriteMessageBytes(w io.Writer, payload []byte) error {
	if len(payload) > 0xffff {
		return fmt.Errorf("adb message length %d exceeds 65535", len(payload))
	}
	buf := make([]byte, 4+len(payload))
	encodeHex4(buf[:4], len(payload))
	copy(buf[4:], payload)
	_, err := w.Write(buf)
	return err
}

// WriteMessage writes one length-prefixed string frame.
//
//go:noinline
func WriteMessage(w io.Writer, payload string) error {
	return WriteMessageBytes(w, []byte(payload))
}

// WriteOKAY writes a bare "OKAY" status frame.
//
//go:noinline
func WriteOKAY(w io.Writer) error {
	_, err := w.Write([]byte("OKAY"))
	return err
}

// WriteOKAYData writes "OKAY" followed by a length-prefixed payload in one write.
func WriteOKAYData(w io.Writer, data string) error {
	if len(data) > 0xffff {
		return fmt.Errorf("adb OKAY payload length %d exceeds 65535", len(data))
	}
	buf := make([]byte, 8+len(data))
	copy(buf[:4], "OKAY")
	encodeHex4(buf[4:8], len(data))
	copy(buf[8:], data)
	_, err := w.Write(buf)
	return err
}

// WriteOKAYTransport writes "OKAY" followed by an 8-byte little-endian transport id
// (response to host:tport:*).
func WriteOKAYTransport(w io.Writer, transportID uint64) error {
	var buf [12]byte
	copy(buf[:4], "OKAY")
	binary.LittleEndian.PutUint64(buf[4:], transportID)
	_, err := w.Write(buf[:])
	return err
}

// WriteFAIL writes "FAIL" followed by a length-prefixed message.
func WriteFAIL(w io.Writer, msg string) error {
	b := []byte(msg)
	if len(b) > 0xffff {
		b = b[:0xffff]
	}
	buf := make([]byte, 8+len(b))
	copy(buf[:4], "FAIL")
	encodeHex4(buf[4:8], len(b))
	copy(buf[8:], b)
	_, err := w.Write(buf)
	return err
}

// WriteServiceNotAllowed writes a FAIL frame for a refused service.
//
//go:noinline
func WriteServiceNotAllowed(w io.Writer, err *ServiceNotAllowedError) error {
	return WriteFAIL(w, err.WireMessage())
}

// ReadStatus reads an "OKAY" or "FAIL<len><msg>" status response.
func ReadStatus(r io.Reader) error {
	var st [4]byte
	if _, err := io.ReadFull(r, st[:]); err != nil {
		return err
	}
	switch string(st[:]) {
	case "OKAY":
		return nil
	case "FAIL":
		msg, err := ReadMessage(r)
		if err != nil {
			return fmt.Errorf("adb FAIL without message: %w", err)
		}
		return &WireFailError{Message: msg}
	default:
		return fmt.Errorf("unexpected adb status %q", string(st[:]))
	}
}

// ReadOKAYData reads an OKAY/FAIL status followed by a length-prefixed string.
func ReadOKAYData(r io.Reader) (string, error) {
	if err := ReadStatus(r); err != nil {
		return "", err
	}
	return ReadMessage(r)
}

// ReadOKAYTransport reads an OKAY/FAIL status followed by an 8-byte LE transport id.
func ReadOKAYTransport(r io.Reader) (uint64, error) {
	if err := ReadStatus(r); err != nil {
		return 0, err
	}
	var raw [8]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(raw[:]), nil
}

// SendRequest writes a smart-socket request and verifies the immediate OKAY status.
func SendRequest(rw io.ReadWriter, req string) error {
	if err := WriteMessage(rw, req); err != nil {
		return err
	}
	return ReadStatus(rw)
}

// IsServiceNotAllowed reports whether err wraps ServiceNotAllowedError and
// returns it when present.
//
//go:noinline
func IsServiceNotAllowed(err error) (*ServiceNotAllowedError, bool) {
	var target *ServiceNotAllowedError
	if errors.As(err, &target) {
		return target, true
	}
	return nil, false
}

func parseHexLen(hdr []byte) (int, error) {
	for _, c := range hdr {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return 0, fmt.Errorf("invalid adb length header %q", string(hdr))
		}
	}
	n, err := strconv.ParseInt(string(hdr), 16, 32)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid adb length header %q", string(hdr))
	}
	return int(n), nil
}

func encodeHex4(dst []byte, n int) {
	const digits = "0123456789abcdef"
	dst[0] = digits[(n>>12)&0xf]
	dst[1] = digits[(n>>8)&0xf]
	dst[2] = digits[(n>>4)&0xf]
	dst[3] = digits[n&0xf]
}
