package adbadapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
)

// fakeDeviceServer speaks the real ADB smart-socket server protocol behind
// HostBridge (simulating 127.0.0.1:5037 + an attached Android device). It runs
// strictly on an ephemeral loopback port in tests and never touches port 5037.
type fakeDeviceServer struct {
	ln           net.Listener
	leasedSerial string
	otherSerial  string
	features     string

	mu            sync.Mutex
	hostReqs      []string
	deviceReqs    []string
	abbReqs       []string
	installedHash string
	installedSize int
	files         map[string][]byte
	reverses      map[uint16]string
	killFail      bool
	listFail      bool
	devToolsBody  map[string]string
	onDeviceSvc   func(service string, conn net.Conn) bool
	wg            sync.WaitGroup
}

func startFakeDeviceServer(t *testing.T, leasedSerial, otherSerial string) *fakeDeviceServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeDeviceServer{
		ln:           ln,
		leasedSerial: leasedSerial,
		otherSerial:  otherSerial,
		features:     "shell_v2,cmd,stat_v2,ls_v2,fixed_push_mkdir,abb,abb_exec,sendrecv_v2,remount_shell,sendrecv_v2_zstd",
		files:        map[string][]byte{},
		reverses:     map[uint16]string{},
		devToolsBody: map[string]string{
			"localabstract:webview_devtools_remote_4242": `{"Android-Package":"com.example.app","Browser":"Chrome/158.0.0.0","Protocol-Version":"1.3"}`,
			"localabstract:chrome_devtools_remote":       `{"Android-Package":"com.android.chrome","Browser":"Chrome/158.0.0.0","Protocol-Version":"1.3"}`,
		},
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func(conn net.Conn) {
				defer f.wg.Done()
				defer conn.Close()
				f.handleConn(conn)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *fakeDeviceServer) dialer() adbbridge.UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (f *fakeDeviceServer) addr() string { return f.ln.Addr().String() }

func (f *fakeDeviceServer) handleConn(conn net.Conn) {
	selected := ""
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if selected == "" {
			f.mu.Lock()
			f.hostReqs = append(f.hostReqs, req)
			f.mu.Unlock()
			switch req {
			case "host:version":
				_ = adbproto.WriteOKAYData(conn, adbproto.ProtocolVersion)
				return
			case "host:devices":
				_ = adbproto.WriteOKAYData(conn, fmt.Sprintf("%s\tdevice\n%s\tdevice\n", f.leasedSerial, f.otherSerial))
				return
			case "host-serial:" + f.leasedSerial + ":features":
				_ = adbproto.WriteOKAYData(conn, f.features)
				return
			case "host-serial:" + f.leasedSerial + ":get-state":
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			case "host:tport:serial:" + f.leasedSerial:
				_ = adbproto.WriteOKAYTransport(conn, 7)
				selected = f.leasedSerial
				continue
			default:
				_ = adbproto.WriteFAIL(conn, "unexpected host request: "+req)
				return
			}
		}

		f.mu.Lock()
		f.deviceReqs = append(f.deviceReqs, req)
		custom := f.onDeviceSvc
		f.mu.Unlock()

		if custom != nil && custom(req, conn) {
			return
		}

		switch {
		case strings.HasPrefix(req, "shell,v2,") || strings.HasPrefix(req, "shell,v2:"):
			f.handleShellV2(conn, req)
			return
		case strings.HasPrefix(req, "shell:"):
			_ = adbproto.WriteOKAY(conn)
			cmd := strings.TrimPrefix(req, "shell:")
			_, _ = conn.Write([]byte(f.execShellText(cmd)))
			return
		case strings.HasPrefix(req, "exec:"):
			_ = adbproto.WriteOKAY(conn)
			cmd := strings.TrimPrefix(req, "exec:")
			_, _ = conn.Write([]byte(f.execShellText(cmd)))
			return
		case strings.HasPrefix(req, "abb_exec:"):
			f.handleABBExec(conn, req)
			return
		case req == "sync:":
			f.handleSync(conn)
			return
		case req == "tcp:8080":
			_ = adbproto.WriteOKAY(conn)
			_, _ = io.Copy(conn, conn)
			return
		case strings.HasPrefix(req, "localabstract:"):
			f.mu.Lock()
			body, ok := f.devToolsBody[req]
			f.mu.Unlock()
			if !ok {
				_ = adbproto.WriteFAIL(conn, "unknown abstract socket: "+req)
				return
			}
			_ = adbproto.WriteOKAY(conn)
			// Read HTTP request headers and serve JSON CDP response.
			buf := make([]byte, 4096)
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _ = conn.Read(buf)
			resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			_, _ = conn.Write([]byte(resp))
			return
		case strings.HasPrefix(req, "reverse:forward:norebind:"):
			f.handleReverseAdd(conn, req)
			return
		case strings.HasPrefix(req, "reverse:killforward:tcp:"):
			f.handleReverseKill(conn, req)
			return
		case req == "reverse:list-forward":
			f.handleReverseList(conn)
			return
		default:
			_ = adbproto.WriteFAIL(conn, "fake device unsupported service: "+req)
			return
		}
	}
}

func (f *fakeDeviceServer) handleShellV2(conn net.Conn, req string) {
	_, cmd, _ := strings.Cut(req, ":")
	_ = adbproto.WriteOKAY(conn)
	out := f.execShellText(cmd)
	writeShellV2Packet(conn, 1, []byte(out)) // stdout
	writeShellV2Packet(conn, 3, []byte{0})   // exit 0
}

func (f *fakeDeviceServer) execShellText(cmd string) string {
	trimmed := strings.TrimSpace(cmd)
	switch {
	case strings.Contains(trimmed, "exec logcat"):
		return "12-05 12:00:00.000  1000  1000 I ScopedAdb: logcat-ok\n"
	case strings.HasPrefix(trimmed, "echo "):
		arg := strings.TrimSpace(strings.TrimPrefix(trimmed, "echo "))
		arg = strings.Trim(arg, "'\"")
		return arg + "\n"
	case trimmed == "cat /proc/net/unix":
		return "0000000000000000: 00000002 00000000 00010000 0001 01 12345 @webview_devtools_remote_4242\n" +
			"0000000000000000: 00000002 00000000 00010000 0001 01 12346 @webview_devtools_remote_9999\n" +
			"0000000000000000: 00000002 00000000 00010000 0001 01 12347 @chrome_devtools_remote\n"
	case trimmed == "cat /proc/4242/cmdline":
		return "com.example.app\x00"
	case trimmed == "cat /proc/9999/cmdline":
		return "com.other.untrusted\x00"
	default:
		return "ok:" + trimmed + "\n"
	}
}

func writeShellV2Packet(w io.Writer, id byte, data []byte) {
	var hdr [5]byte
	hdr[0] = id
	binary.LittleEndian.PutUint32(hdr[1:], uint32(len(data)))
	_, _ = w.Write(hdr[:])
	if len(data) > 0 {
		_, _ = w.Write(data)
	}
}

func (f *fakeDeviceServer) handleABBExec(conn net.Conn, req string) {
	f.mu.Lock()
	f.abbReqs = append(f.abbReqs, req)
	f.mu.Unlock()

	args := strings.Split(strings.TrimPrefix(req, "abb_exec:"), "\x00")
	if len(args) >= 1 && args[0] == "settings" {
		_ = adbproto.WriteOKAY(conn)
		_, _ = conn.Write([]byte("0\n"))
		return
	}
	if len(args) >= 2 && args[0] == "package" && args[1] == "install" {
		size := -1
		for i := 0; i < len(args)-1; i++ {
			if args[i] == "-S" {
				if n, err := strconv.Atoi(args[i+1]); err == nil {
					size = n
				}
			}
		}
		if size < 0 {
			_ = adbproto.WriteFAIL(conn, "missing -S size")
			return
		}
		_ = adbproto.WriteOKAY(conn)
		payload := make([]byte, size)
		if _, err := io.ReadFull(conn, payload); err != nil {
			_, _ = conn.Write([]byte("Failure [SHORT_READ]\n"))
			return
		}
		sum := sha256.Sum256(payload)
		f.mu.Lock()
		f.installedSize = size
		f.installedHash = hex.EncodeToString(sum[:])
		f.mu.Unlock()
		_, _ = conn.Write([]byte("Success\n"))
		return
	}
	_ = adbproto.WriteFAIL(conn, "unsupported abb_exec: "+strings.Join(args, " "))
}

func (f *fakeDeviceServer) handleSync(conn net.Conn) {
	_ = adbproto.WriteOKAY(conn)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		cmd := string(hdr[:4])
		argLen := binary.LittleEndian.Uint32(hdr[4:])
		switch cmd {
		case "QUIT":
			return
		case "STA2":
			pathBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			f.writeStatV2(conn, string(pathBytes))
		case "STAT":
			pathBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			f.writeStatV1(conn, string(pathBytes))
		case "SND2":
			pathBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			// AOSP sync_send_v2 setup packet is 12 bytes: "SND2" + uint32 mode + uint32 flags.
			var setup [12]byte
			if _, err := io.ReadFull(conn, setup[:]); err != nil {
				return
			}
			if string(setup[:4]) != "SND2" {
				return
			}
			if !f.readSyncFileData(conn, string(pathBytes)) {
				return
			}
		case "SEND":
			specBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, specBytes); err != nil {
				return
			}
			path, _, _ := strings.Cut(string(specBytes), ",")
			if !f.readSyncFileData(conn, path) {
				return
			}
		case "RCV2":
			pathBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			// AOSP sync_recv_v2 setup packet is 8 bytes: "RCV2" + uint32 flags.
			var setup [8]byte
			if _, err := io.ReadFull(conn, setup[:]); err != nil {
				return
			}
			if string(setup[:4]) != "RCV2" {
				return
			}
			f.writeSyncFileData(conn, string(pathBytes))
		case "RECV":
			pathBytes := make([]byte, argLen)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			f.writeSyncFileData(conn, string(pathBytes))
		default:
			writeSyncFail(conn, "unsupported sync cmd "+cmd)
			return
		}
	}
}

func (f *fakeDeviceServer) writeStatV2(conn net.Conn, path string) {
	var resp [72]byte
	copy(resp[:4], "STA2")
	f.mu.Lock()
	data, exists := f.files[path]
	f.mu.Unlock()
	if !exists {
		if path == "/data/local/tmp" || path == "/data/local/tmp/" {
			binary.LittleEndian.PutUint32(resp[4:8], 0)
			binary.LittleEndian.PutUint32(resp[24:28], 0o040755)
			binary.LittleEndian.PutUint32(resp[28:32], 1)
		} else {
			binary.LittleEndian.PutUint32(resp[4:8], 2) // ENOENT
		}
	} else {
		binary.LittleEndian.PutUint32(resp[4:8], 0)
		binary.LittleEndian.PutUint32(resp[24:28], 0o100644)
		binary.LittleEndian.PutUint32(resp[28:32], 1)
		binary.LittleEndian.PutUint64(resp[40:48], uint64(len(data)))
		now := uint64(time.Now().Unix())
		binary.LittleEndian.PutUint64(resp[48:56], now)
		binary.LittleEndian.PutUint64(resp[56:64], now)
		binary.LittleEndian.PutUint64(resp[64:72], now)
	}
	_, _ = conn.Write(resp[:])
}

func (f *fakeDeviceServer) writeStatV1(conn net.Conn, path string) {
	var resp [16]byte
	copy(resp[:4], "STAT")
	f.mu.Lock()
	data, exists := f.files[path]
	f.mu.Unlock()
	if exists {
		binary.LittleEndian.PutUint32(resp[4:8], 0o100644)
		binary.LittleEndian.PutUint32(resp[8:12], uint32(len(data)))
		binary.LittleEndian.PutUint32(resp[12:16], uint32(time.Now().Unix()))
	} else if path == "/data/local/tmp" || path == "/data/local/tmp/" {
		binary.LittleEndian.PutUint32(resp[4:8], 0o040755)
	}
	_, _ = conn.Write(resp[:])
}

func (f *fakeDeviceServer) readSyncFileData(conn net.Conn, path string) bool {
	var buf bytes.Buffer
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return false
		}
		cmd := string(hdr[:4])
		n := binary.LittleEndian.Uint32(hdr[4:])
		switch cmd {
		case "DATA":
			chunk := make([]byte, n)
			if _, err := io.ReadFull(conn, chunk); err != nil {
				return false
			}
			buf.Write(chunk)
		case "DONE":
			f.mu.Lock()
			f.files[path] = append([]byte(nil), buf.Bytes()...)
			f.mu.Unlock()
			var okResp [8]byte
			copy(okResp[:4], "OKAY")
			_, _ = conn.Write(okResp[:])
			return true
		default:
			writeSyncFail(conn, "unexpected sync frame "+cmd)
			return false
		}
	}
}

func (f *fakeDeviceServer) writeSyncFileData(conn net.Conn, path string) {
	f.mu.Lock()
	data, exists := f.files[path]
	f.mu.Unlock()
	if !exists {
		writeSyncFail(conn, "No such file or directory")
		return
	}
	const maxChunk = 64 * 1024
	for off := 0; off < len(data); off += maxChunk {
		end := min(off+maxChunk, len(data))
		chunk := data[off:end]
		var hdr [8]byte
		copy(hdr[:4], "DATA")
		binary.LittleEndian.PutUint32(hdr[4:], uint32(len(chunk)))
		_, _ = conn.Write(hdr[:])
		_, _ = conn.Write(chunk)
	}
	var done [8]byte
	copy(done[:4], "DONE")
	_, _ = conn.Write(done[:])
}

func writeSyncFail(conn net.Conn, msg string) {
	var hdr [8]byte
	copy(hdr[:4], "FAIL")
	binary.LittleEndian.PutUint32(hdr[4:], uint32(len(msg)))
	_, _ = conn.Write(hdr[:])
	_, _ = conn.Write([]byte(msg))
}

func (f *fakeDeviceServer) handleReverseAdd(conn net.Conn, req string) {
	rest := strings.TrimPrefix(req, "reverse:forward:norebind:")
	devSpec, localSpec, ok := strings.Cut(rest, ";")
	if !ok || !strings.HasPrefix(devSpec, "tcp:") {
		_ = adbproto.WriteFAIL(conn, "bad reverse spec")
		return
	}
	var port uint16
	if _, err := fmt.Sscanf(strings.TrimPrefix(devSpec, "tcp:"), "%d", &port); err != nil {
		_ = adbproto.WriteFAIL(conn, "bad reverse port")
		return
	}
	f.mu.Lock()
	if _, exists := f.reverses[port]; exists {
		f.mu.Unlock()
		_ = adbproto.WriteOKAY(conn)
		_ = adbproto.WriteFAIL(conn, "cannot rebind existing socket")
		return
	}
	f.reverses[port] = localSpec
	f.mu.Unlock()
	_ = adbproto.WriteOKAY(conn)
	_ = adbproto.WriteOKAY(conn)
}

func (f *fakeDeviceServer) handleReverseKill(conn net.Conn, req string) {
	var port uint16
	_, _ = fmt.Sscanf(strings.TrimPrefix(req, "reverse:killforward:tcp:"), "%d", &port)
	f.mu.Lock()
	killFail := f.killFail
	if !killFail {
		delete(f.reverses, port)
	}
	f.mu.Unlock()
	_ = adbproto.WriteOKAY(conn)
	if killFail {
		_ = adbproto.WriteFAIL(conn, "device offline during killforward")
		return
	}
	_ = adbproto.WriteOKAY(conn)
}

func (f *fakeDeviceServer) handleReverseList(conn net.Conn) {
	f.mu.Lock()
	listFail := f.listFail
	var b strings.Builder
	for p, loc := range f.reverses {
		fmt.Fprintf(&b, "UsbFfs tcp:%d %s\n", p, loc)
	}
	f.mu.Unlock()
	if listFail {
		_ = adbproto.WriteFAIL(conn, "device offline during list-forward")
		return
	}
	_ = adbproto.WriteOKAYData(conn, b.String())
}

func (f *fakeDeviceServer) reverseSockPath(port uint16) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	loc, ok := f.reverses[port]
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(loc, "localfilesystem:"), true
}

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
