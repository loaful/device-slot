// Package usbmux implements a pure-Go client for Apple's /var/run/usbmuxd
// AF_UNIX daemon (v1.0.0 spec §5). It speaks the version-1 plist framing
// (16-byte little-endian header, network-byte-order PortNumber on Connect),
// keeps USB-attached devices only, and re-resolves UDID -> DeviceID before
// every dial. It has zero os/exec reachability and zero TCP/UDP/HTTP listeners
// (AST-enforced by internal/archtest).
package usbmux

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

const (
	// DefaultSocketPath is macOS's standard usbmuxd AF_UNIX socket.
	DefaultSocketPath = "/var/run/usbmuxd"

	// Protocol framing constants (usbmuxd v1 plist protocol).
	headerBytes    = 16
	protoVersion   = 1
	msgTypePlist   = 8
	libUSBMuxVer   = 3
	maxPacketBytes = 4 << 20 // 4 MiB defensive cap

	defaultDialTimeout = 5 * time.Second
	clientProgName     = "device-slot"
	clientVersionStr   = "device-slot-usbmux/1"
)

// Result codes returned in usbmuxd Result replies.
const (
	ResultOK                = 0
	ResultBadCommand        = 1
	ResultBadDevice         = 2
	ResultConnectionRefused = 3
	ResultBadVersion        = 6
)

// ErrDeviceNotFound indicates the requested UDID was not present among
// USB-attached usbmuxd devices.
var ErrDeviceNotFound = errors.New("usbmux: USB device not found")

// ResultError reports a non-zero Result reply from usbmuxd.
type ResultError struct {
	Code int
}

func (e *ResultError) Error() string {
	switch e.Code {
	case ResultBadCommand:
		return "usbmux: bad command (result 1)"
	case ResultBadDevice:
		return "usbmux: bad device (result 2)"
	case ResultConnectionRefused:
		return "usbmux: connection refused (result 3)"
	case ResultBadVersion:
		return "usbmux: bad version (result 6)"
	default:
		return fmt.Sprintf("usbmux: reply error (result %d)", e.Code)
	}
}

// Device describes one attached device entry returned by usbmuxd ListDevices.
type Device struct {
	DeviceID       int
	SerialNumber   string // UDID (may omit hyphen on newer iPhones)
	ConnectionType string // "USB" | "Network" | ...
	ProductID      int
	LocationID     int
}

// Client dials a local usbmuxd AF_UNIX socket.
type Client struct {
	// SocketPath overrides DefaultSocketPath (used in hermetic tests).
	SocketPath string
	// DialTimeout bounds each usbmuxd dial/handshake when ctx has no deadline.
	DialTimeout time.Duration

	tagSeq atomic.Uint32
}

// HTONS converts a 16-bit host-order TCP port to network byte order as
// required by usbmuxd's Connect plist PortNumber field (e.g. 8100 -> 42015).
func HTONS(port uint16) uint16 {
	return (port >> 8) | (port << 8)
}

func (c *Client) socketPath() string {
	if c != nil && c.SocketPath != "" {
		return c.SocketPath
	}
	return DefaultSocketPath
}

func (c *Client) timeout() time.Duration {
	if c != nil && c.DialTimeout > 0 {
		return c.DialTimeout
	}
	return defaultDialTimeout
}

func (c *Client) nextTag() uint32 {
	if c == nil {
		return 1
	}
	t := c.tagSeq.Add(1)
	if t == 0 {
		t = c.tagSeq.Add(1)
	}
	return t
}

func (c *Client) dialDaemon(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var d net.Dialer
	if _, hasDL := ctx.Deadline(); !hasDL {
		d.Timeout = c.timeout()
	}
	conn, err := d.DialContext(ctx, "unix", c.socketPath())
	if err != nil {
		return nil, envelope.New(envelope.CodeCapabilityUnsupported, "connect usbmuxd: %v", err)
	}
	return conn, nil
}

func applyConnDeadline(ctx context.Context, conn net.Conn, fallback time.Duration) {
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
		return
	}
	_ = conn.SetDeadline(time.Now().Add(fallback))
}

// ListDevices queries usbmuxd for attached devices and returns USB-attached
// devices only (Network / Wi-Fi entries are filtered out per spec §5).
func (c *Client) ListDevices(ctx context.Context) ([]Device, error) {
	conn, err := c.dialDaemon(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	applyConnDeadline(ctx, conn, c.timeout())
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	defer stopWatch()

	tag := c.nextTag()
	req := buildPlistDict([][2]any{
		{"ClientVersionString", clientVersionStr},
		{"MessageType", "ListDevices"},
		{"ProgName", clientProgName},
		{"kLibUSBMuxVersion", libUSBMuxVer},
	})
	if err := writePacket(conn, tag, req); err != nil {
		return nil, err
	}
	replyTag, payload, err := readPacket(conn)
	if err != nil {
		return nil, err
	}
	if replyTag != tag {
		return nil, fmt.Errorf("usbmux: mismatched reply tag %d (want %d)", replyTag, tag)
	}
	root, err := parsePlistDict(payload)
	if err != nil {
		return nil, fmt.Errorf("usbmux: decode ListDevices reply: %w", err)
	}
	if mt, _ := root["MessageType"].(string); mt == "Result" {
		code, ok := asInt(root["Number"])
		if !ok {
			return nil, errors.New("usbmux: malformed Result reply for ListDevices")
		}
		if code != ResultOK {
			return nil, &ResultError{Code: code}
		}
	}
	rawList, _ := root["DeviceList"].([]any)
	var out []Device
	for _, entry := range rawList {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		props, _ := m["Properties"].(map[string]any)
		if props == nil {
			continue
		}
		connType, _ := props["ConnectionType"].(string)
		if !strings.EqualFold(strings.TrimSpace(connType), "USB") {
			continue
		}
		devID, ok := asInt(m["DeviceID"])
		if !ok {
			devID, ok = asInt(props["DeviceID"])
		}
		if !ok || devID <= 0 {
			continue
		}
		serial, _ := props["SerialNumber"].(string)
		serial = strings.TrimSpace(serial)
		if serial == "" {
			continue
		}
		prodID, _ := asInt(props["ProductID"])
		locID, _ := asInt(props["LocationID"])
		out = append(out, Device{
			DeviceID:       devID,
			SerialNumber:   serial,
			ConnectionType: "USB",
			ProductID:      prodID,
			LocationID:     locID,
		})
	}
	return out, nil
}

// ReadBUID queries usbmuxd's host system BUID (lightweight liveness probe).
func (c *Client) ReadBUID(ctx context.Context) (string, error) {
	conn, err := c.dialDaemon(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	applyConnDeadline(ctx, conn, c.timeout())
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	defer stopWatch()

	tag := c.nextTag()
	req := buildPlistDict([][2]any{
		{"ClientVersionString", clientVersionStr},
		{"MessageType", "ReadBUID"},
		{"ProgName", clientProgName},
		{"kLibUSBMuxVersion", libUSBMuxVer},
	})
	if err := writePacket(conn, tag, req); err != nil {
		return "", err
	}
	replyTag, payload, err := readPacket(conn)
	if err != nil {
		return "", err
	}
	if replyTag != tag {
		return "", fmt.Errorf("usbmux: mismatched reply tag %d (want %d)", replyTag, tag)
	}
	root, err := parsePlistDict(payload)
	if err != nil {
		return "", fmt.Errorf("usbmux: decode ReadBUID reply: %w", err)
	}
	if mt, _ := root["MessageType"].(string); mt == "Result" {
		if code, ok := asInt(root["Number"]); ok && code != ResultOK {
			return "", &ResultError{Code: code}
		}
	}
	buid, _ := root["BUID"].(string)
	if strings.TrimSpace(buid) == "" {
		return "", errors.New("usbmux: empty BUID reply")
	}
	return buid, nil
}

// Connect opens a raw TCP tunnel through usbmuxd to devicePort (host byte
// order) on the given usbmux DeviceID. The returned net.Conn carries raw
// application bytes after Result=0 and has its handshake deadline cleared.
func (c *Client) Connect(ctx context.Context, deviceID int, devicePort uint16) (net.Conn, error) {
	if deviceID <= 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "usbmux: invalid device id %d", deviceID)
	}
	if devicePort == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "usbmux: device port must be non-zero")
	}
	conn, err := c.dialDaemon(ctx)
	if err != nil {
		return nil, err
	}

	applyConnDeadline(ctx, conn, c.timeout())
	stopWatch := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Unix(1, 0))
	})

	tag := c.nextTag()
	req := buildPlistDict([][2]any{
		{"ClientVersionString", clientVersionStr},
		{"DeviceID", deviceID},
		{"MessageType", "Connect"},
		{"PortNumber", int(HTONS(devicePort))},
		{"ProgName", clientProgName},
		{"kLibUSBMuxVersion", libUSBMuxVer},
	})
	if err := writePacket(conn, tag, req); err != nil {
		stopWatch()
		_ = conn.Close()
		return nil, err
	}
	replyTag, payload, err := readPacket(conn)
	stopWatch()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if replyTag != tag {
		_ = conn.Close()
		return nil, fmt.Errorf("usbmux: mismatched Connect reply tag %d (want %d)", replyTag, tag)
	}
	root, err := parsePlistDict(payload)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("usbmux: decode Connect reply: %w", err)
	}
	if mt, _ := root["MessageType"].(string); mt != "Result" {
		_ = conn.Close()
		return nil, fmt.Errorf("usbmux: unexpected Connect reply type %q", mt)
	}
	code, ok := asInt(root["Number"])
	if !ok {
		_ = conn.Close()
		return nil, errors.New("usbmux: Connect reply missing integer Number")
	}
	if code != ResultOK {
		_ = conn.Close()
		return nil, &ResultError{Code: code}
	}
	// Clear the handshake deadline so the caller controls stream deadlines.
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

// DialUDID re-resolves udid -> USB DeviceID via ListDevices on every call and
// connects to devicePort (host byte order) on that USB device (spec §5).
func (c *Client) DialUDID(ctx context.Context, udid string, devicePort uint16) (net.Conn, error) {
	if strings.TrimSpace(udid) == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "usbmux: empty UDID")
	}
	if devicePort == 0 {
		return nil, envelope.New(envelope.CodeInvalidInput, "usbmux: device port must be non-zero")
	}
	devices, err := c.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	dev, ok := findUSBDeviceByUDID(devices, udid)
	if !ok {
		return nil, ErrDeviceNotFound
	}
	return c.Connect(ctx, dev.DeviceID, devicePort)
}

func findUSBDeviceByUDID(devices []Device, wantUDID string) (Device, bool) {
	wantExact := strings.ToLower(strings.TrimSpace(wantUDID))
	if wantExact == "" {
		return Device{}, false
	}
	for _, d := range devices {
		if strings.ToLower(strings.TrimSpace(d.SerialNumber)) == wantExact {
			return d, true
		}
	}
	// Newer iOS devices report 8-16 hyphenated UDIDs in devicectl
	// (00008130-001A2B3C4D5E6F7A) while usbmuxd may omit the hyphen.
	wantNoHyphen := strings.ReplaceAll(wantExact, "-", "")
	if len(wantNoHyphen) == 24 || len(wantNoHyphen) == 40 {
		for _, d := range devices {
			got := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(d.SerialNumber)), "-", "")
			if got == wantNoHyphen {
				return d, true
			}
		}
	}
	return Device{}, false
}

func writePacket(w io.Writer, tag uint32, plistBody []byte) error {
	total := headerBytes + len(plistBody)
	if total > maxPacketBytes {
		return fmt.Errorf("usbmux: outgoing packet too large (%d bytes)", total)
	}
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(total))
	binary.LittleEndian.PutUint32(buf[4:8], protoVersion)
	binary.LittleEndian.PutUint32(buf[8:12], msgTypePlist)
	binary.LittleEndian.PutUint32(buf[12:16], tag)
	copy(buf[headerBytes:], plistBody)
	_, err := w.Write(buf)
	return err
}

func readPacket(r io.Reader) (tag uint32, body []byte, err error) {
	var hdr [headerBytes]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, fmt.Errorf("usbmux: read header: %w", err)
	}
	total := binary.LittleEndian.Uint32(hdr[0:4])
	version := binary.LittleEndian.Uint32(hdr[4:8])
	msgType := binary.LittleEndian.Uint32(hdr[8:12])
	tag = binary.LittleEndian.Uint32(hdr[12:16])
	if total < headerBytes || total > maxPacketBytes {
		return 0, nil, fmt.Errorf("usbmux: invalid packet length %d", total)
	}
	if version != protoVersion {
		return 0, nil, fmt.Errorf("usbmux: unsupported protocol version %d", version)
	}
	if msgType != msgTypePlist {
		return 0, nil, fmt.Errorf("usbmux: unexpected message type %d", msgType)
	}
	bodyLen := total - headerBytes
	body = make([]byte, bodyLen)
	if bodyLen > 0 {
		if _, err := io.ReadFull(r, body); err != nil {
			return 0, nil, fmt.Errorf("usbmux: read payload: %w", err)
		}
	}
	return tag, body, nil
}

// --- Pure-Go minimal Apple XML plist encoder/decoder ---

func buildPlistDict(entries [][2]any) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0"><dict>`)
	for _, kv := range entries {
		k, _ := kv[0].(string)
		b.WriteString("<key>")
		_ = xml.EscapeText(&b, []byte(k))
		b.WriteString("</key>")
		switch v := kv[1].(type) {
		case string:
			b.WriteString("<string>")
			_ = xml.EscapeText(&b, []byte(v))
			b.WriteString("</string>")
		case int:
			b.WriteString("<integer>")
			b.WriteString(strconv.Itoa(v))
			b.WriteString("</integer>")
		case int64:
			b.WriteString("<integer>")
			b.WriteString(strconv.FormatInt(v, 10))
			b.WriteString("</integer>")
		case uint16:
			b.WriteString("<integer>")
			b.WriteString(strconv.FormatUint(uint64(v), 10))
			b.WriteString("</integer>")
		case bool:
			if v {
				b.WriteString("<true/>")
			} else {
				b.WriteString("<false/>")
			}
		}
	}
	b.WriteString(`</dict></plist>`)
	return b.Bytes()
}

func parsePlistDict(raw []byte) (map[string]any, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if se.Name.Local == "plist" {
			val, err := decodePlistValue(dec, 0)
			if err != nil {
				return nil, err
			}
			m, ok := val.(map[string]any)
			if !ok {
				return nil, errors.New("plist root is not a dict")
			}
			return m, nil
		}
	}
}

const maxPlistDepth = 16

func decodePlistValue(dec *xml.Decoder, depth int) (any, error) {
	if depth > maxPlistDepth {
		return nil, errors.New("plist nesting too deep")
	}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return decodePlistElement(dec, t, depth)
		case xml.EndElement:
			return nil, io.EOF
		}
	}
}

func decodePlistElement(dec *xml.Decoder, start xml.StartElement, depth int) (any, error) {
	if depth > maxPlistDepth {
		return nil, errors.New("plist nesting too deep")
	}
	switch start.Name.Local {
	case "dict":
		out := map[string]any{}
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return out, nil
			case xml.StartElement:
				if t.Name.Local != "key" {
					return nil, fmt.Errorf("expected <key> in plist dict, got <%s>", t.Name.Local)
				}
				keyStr, err := readElemText(dec)
				if err != nil {
					return nil, err
				}
				val, err := decodePlistValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
				out[keyStr] = val
			}
		}
	case "array":
		var out []any
		for {
			tok, err := dec.Token()
			if err != nil {
				return nil, err
			}
			switch t := tok.(type) {
			case xml.EndElement:
				return out, nil
			case xml.StartElement:
				val, err := decodePlistElement(dec, t, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, val)
			}
		}
	case "string", "date":
		return readElemText(dec)
	case "integer":
		s, err := readElemText(dec)
		if err != nil {
			return nil, err
		}
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return nil, err
		}
		return n, nil
	case "real":
		s, err := readElemText(dec)
		if err != nil {
			return nil, err
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return nil, err
		}
		return f, nil
	case "true":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return true, nil
	case "false":
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return false, nil
	case "data":
		s, err := readElemText(dec)
		if err != nil {
			return nil, err
		}
		cleaned := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, s)
		return base64.StdEncoding.DecodeString(cleaned)
	default:
		if err := dec.Skip(); err != nil {
			return nil, err
		}
		return nil, nil
	}
}

func readElemText(dec *xml.Decoder) (string, error) {
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.EndElement:
			return b.String(), nil
		case xml.StartElement:
			if err := dec.Skip(); err != nil {
				return "", err
			}
		}
	}
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint16:
		return int(n), true
	default:
		return 0, false
	}
}
