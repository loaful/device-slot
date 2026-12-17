package usbmux

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fakeUSBMuxd struct {
	sockPath string
	ln       net.Listener

	mu               sync.Mutex
	devices          []Device
	buid             string
	connectResult    int
	lastConnectDevID int
	lastConnectPort  int
	listCalls        int
	connectCalls     int
	tunnelHandler    func(net.Conn)
}

func startFakeUSBMuxd(t *testing.T) *fakeUSBMuxd {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-umux-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "u.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeUSBMuxd{
		sockPath: sockPath,
		ln:       ln,
		buid:     "TEST-HOST-BUID-0001",
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(nc net.Conn) {
				defer wg.Done()
				defer nc.Close()
				f.serveConn(nc)
			}(conn)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return f
}

func (f *fakeUSBMuxd) serveConn(conn net.Conn) {
	tag, payload, err := readPacket(conn)
	if err != nil {
		return
	}
	dict, err := parsePlistDict(payload)
	if err != nil {
		return
	}
	mt, _ := dict["MessageType"].(string)
	switch mt {
	case "ReadBUID":
		f.mu.Lock()
		buid := f.buid
		f.mu.Unlock()
		resp := buildPlistDict([][2]any{{"BUID", buid}})
		_ = writePacket(conn, tag, resp)
	case "ListDevices":
		f.mu.Lock()
		f.listCalls++
		devs := append([]Device(nil), f.devices...)
		f.mu.Unlock()
		_ = writePacket(conn, tag, encodeDeviceListPlist(devs))
	case "Connect":
		devID, _ := asInt(dict["DeviceID"])
		portNum, _ := asInt(dict["PortNumber"])
		f.mu.Lock()
		f.connectCalls++
		f.lastConnectDevID = devID
		f.lastConnectPort = portNum
		res := f.connectResult
		handler := f.tunnelHandler
		f.mu.Unlock()
		resp := buildPlistDict([][2]any{
			{"MessageType", "Result"},
			{"Number", res},
		})
		if err := writePacket(conn, tag, resp); err != nil {
			return
		}
		if res == ResultOK && handler != nil {
			handler(conn)
		}
	default:
		resp := buildPlistDict([][2]any{
			{"MessageType", "Result"},
			{"Number", ResultBadCommand},
		})
		_ = writePacket(conn, tag, resp)
	}
}

func encodeDeviceListPlist(devs []Device) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>DeviceList</key><array>`)
	for _, d := range devs {
		fmt.Fprintf(&b,
			`<dict><key>DeviceID</key><integer>%d</integer><key>MessageType</key><string>Attached</string><key>Properties</key><dict><key>ConnectionType</key><string>%s</string><key>DeviceID</key><integer>%d</integer><key>LocationID</key><integer>%d</integer><key>ProductID</key><integer>%d</integer><key>SerialNumber</key><string>%s</string></dict></dict>`,
			d.DeviceID, d.ConnectionType, d.DeviceID, d.LocationID, d.ProductID, d.SerialNumber,
		)
	}
	b.WriteString(`</array></dict></plist>`)
	return b.Bytes()
}

// TestMatrixW1USBMuxFramingFilterAndReResolve verifies matrix row W1:
// 16-byte little-endian header, htons(8100)==42015, USB-only filter,
// per-dial UDID -> DeviceID re-resolve, ReadBUID, and non-zero Result errors.
func TestMatrixW1USBMuxFramingFilterAndReResolve(t *testing.T) {
	if got := HTONS(8100); got != 42015 {
		t.Fatalf("HTONS(8100) = %d, want 42015", got)
	}
	if got := HTONS(9100); got != 35875 {
		t.Fatalf("HTONS(9100) = %d, want 35875", got)
	}

	fake := startFakeUSBMuxd(t)
	fake.devices = []Device{
		{DeviceID: 10, SerialNumber: "00008130001A2B3C4D5E6F7A", ConnectionType: "Network", ProductID: 4776},
		{DeviceID: 11, SerialNumber: "00008130001A2B3C4D5E6F7A", ConnectionType: "USB", ProductID: 4776},
		{DeviceID: 12, SerialNumber: "NET-ONLY-UDID-9999", ConnectionType: "Network", ProductID: 4776},
	}
	fake.tunnelHandler = func(c net.Conn) {
		_, _ = io.WriteString(c, "WDA-STREAM-OK")
	}

	cl := &Client{SocketPath: fake.sockPath, DialTimeout: 2 * time.Second}
	ctx := context.Background()

	// ReadBUID round-trip.
	buid, err := cl.ReadBUID(ctx)
	if err != nil || buid != "TEST-HOST-BUID-0001" {
		t.Fatalf("ReadBUID = (%q, %v), want TEST-HOST-BUID-0001", buid, err)
	}

	// USB-only filter drops Network entries.
	devs, err := cl.ListDevices(ctx)
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	if len(devs) != 1 || devs[0].DeviceID != 11 || devs[0].ConnectionType != "USB" {
		t.Fatalf("ListDevices USB-only filter got %+v", devs)
	}

	// Network-only UDID is never dialed.
	if _, err := cl.DialUDID(ctx, "NET-ONLY-UDID-9999", 8100); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("DialUDID on Network-only device = %v, want ErrDeviceNotFound", err)
	}

	// Hyphenated devicectl UDID resolves USB device (DeviceID 11) and encodes htons(8100)=42015.
	conn, err := cl.DialUDID(ctx, "00008130-001A2B3C4D5E6F7A", 8100)
	if err != nil {
		t.Fatalf("DialUDID first dial: %v", err)
	}
	gotPayload, err := io.ReadAll(conn)
	_ = conn.Close()
	if err != nil || string(gotPayload) != "WDA-STREAM-OK" {
		t.Fatalf("tunnel payload = (%q, %v), want WDA-STREAM-OK", string(gotPayload), err)
	}
	fake.mu.Lock()
	if fake.lastConnectDevID != 11 || fake.lastConnectPort != 42015 {
		t.Fatalf("Connect saw DeviceID=%d PortNumber=%d, want 11 and 42015", fake.lastConnectDevID, fake.lastConnectPort)
	}
	// Simulate USB replug assigning a new DeviceID (42) for the same UDID.
	fake.devices = []Device{
		{DeviceID: 42, SerialNumber: "00008130001A2B3C4D5E6F7A", ConnectionType: "USB", ProductID: 4776},
	}
	listBefore := fake.listCalls
	fake.mu.Unlock()

	conn2, err := cl.DialUDID(ctx, "00008130-001A2B3C4D5E6F7A", 9100)
	if err != nil {
		t.Fatalf("DialUDID re-resolved dial: %v", err)
	}
	_ = conn2.Close()
	fake.mu.Lock()
	if fake.listCalls != listBefore+1 {
		t.Fatalf("expected fresh ListDevices on second dial: got %d vs %d", fake.listCalls, listBefore+1)
	}
	if fake.lastConnectDevID != 42 || fake.lastConnectPort != int(HTONS(9100)) {
		t.Fatalf("re-resolved Connect saw DeviceID=%d PortNumber=%d, want 42 and %d", fake.lastConnectDevID, fake.lastConnectPort, HTONS(9100))
	}
	// Reply error -> typed ResultError (degrades to CLI-only upstream).
	fake.connectResult = ResultConnectionRefused
	fake.mu.Unlock()

	_, err = cl.DialUDID(ctx, "00008130-001A2B3C4D5E6F7A", 8100)
	var re *ResultError
	if !errors.As(err, &re) || re.Code != ResultConnectionRefused {
		t.Fatalf("Connect refused error = %v, want *ResultError{Code: 3}", err)
	}
}

func TestUSBMuxWireHeaderLittleEndian(t *testing.T) {
	var buf bytes.Buffer
	body := []byte("<plist/>")
	if err := writePacket(&buf, 7, body); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	if len(raw) != headerBytes+len(body) {
		t.Fatalf("len=%d, want %d", len(raw), headerBytes+len(body))
	}
	if got := binary.LittleEndian.Uint32(raw[0:4]); got != uint32(len(raw)) {
		t.Fatalf("length=%d, want %d", got, len(raw))
	}
	if got := binary.LittleEndian.Uint32(raw[4:8]); got != protoVersion {
		t.Fatalf("version=%d, want %d", got, protoVersion)
	}
	if got := binary.LittleEndian.Uint32(raw[8:12]); got != msgTypePlist {
		t.Fatalf("msgType=%d, want %d", got, msgTypePlist)
	}
	if got := binary.LittleEndian.Uint32(raw[12:16]); got != 7 {
		t.Fatalf("tag=%d, want 7", got)
	}
}

func TestUSBMuxRejectsBadFramesAndBadInputs(t *testing.T) {
	// Oversized length header rejected without huge allocation.
	var hdr [headerBytes]byte
	binary.LittleEndian.PutUint32(hdr[0:4], maxPacketBytes+1)
	binary.LittleEndian.PutUint32(hdr[4:8], protoVersion)
	binary.LittleEndian.PutUint32(hdr[8:12], msgTypePlist)
	binary.LittleEndian.PutUint32(hdr[12:16], 1)
	if _, _, err := readPacket(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("expected error for oversized usbmux packet")
	}
	// Short length (<16) rejected.
	binary.LittleEndian.PutUint32(hdr[0:4], 8)
	if _, _, err := readPacket(bytes.NewReader(hdr[:])); err == nil {
		t.Fatal("expected error for short usbmux packet")
	}
	cl := &Client{SocketPath: "/nonexistent/usbmux.sock"}
	if _, err := cl.Connect(context.Background(), 0, 8100); err == nil {
		t.Fatal("expected error for zero deviceID")
	}
	if _, err := cl.Connect(context.Background(), 1, 0); err == nil {
		t.Fatal("expected error for zero port")
	}
	if _, err := cl.DialUDID(context.Background(), "", 8100); err == nil {
		t.Fatal("expected error for empty UDID")
	}
}
