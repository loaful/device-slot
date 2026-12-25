package ioshost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/wda"
)

// phone is a fake iPhone on a fake usbmuxd, with a WebDriverAgent that runs once
// the fake xcodebuild has started it.
type phone struct {
	usbmux string // its socket
	token  string // the file that names the lease's WebDriverAgent
	pics   chan []byte
	taps   atomic.Int32
}

const (
	phoneUDID   = "00008130-001A2B3C4D5E6F7A"
	phoneTeam   = "TEAM123456"
	phoneBundle = "com.loaful.device-slot.wda.team123456"
)

func newPhone(t *testing.T, dir string) *phone {
	t.Helper()
	p := &phone{usbmux: filepath.Join(dir, "u.sock"), token: filepath.Join(dir, "token"), pics: make(chan []byte)}
	ln, err := net.Listen("unix", p.usbmux)
	if err != nil {
		t.Fatal(err)
	}
	http8100 := connListener{make(chan net.Conn), make(chan struct{})}
	srv := &http.Server{Handler: http.HandlerFunc(p.serveWDA)}
	go func() { _ = srv.Serve(http8100) }()
	t.Cleanup(func() { _ = ln.Close(); _ = srv.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serveUSB(c, http8100.conns)
		}
	}()
	return p
}

type connListener struct {
	conns chan net.Conn
	over  chan struct{}
}

func (l connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.over:
		return nil, net.ErrClosed
	}
}
func (l connListener) Close() error {
	select {
	case <-l.over:
	default:
		close(l.over)
	}
	return nil
}
func (l connListener) Addr() net.Addr { return &net.UnixAddr{} }

var portRe = regexp.MustCompile(`<key>PortNumber</key>\s*<integer>(\d+)</integer>`)

func (p *phone) serveUSB(c net.Conn, http8100 chan<- net.Conn) {
	head := make([]byte, 16)
	if _, err := io.ReadFull(c, head); err != nil {
		_ = c.Close()
		return
	}
	body := make([]byte, binary.LittleEndian.Uint32(head)-16)
	_, _ = io.ReadFull(c, body)
	say := func(dict string) {
		doc := `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>` + dict + `</dict></plist>`
		binary.LittleEndian.PutUint32(head, uint32(16+len(doc)))
		_, _ = c.Write(append(head, doc...))
	}
	port := portRe.FindSubmatch(body)
	if port == nil {
		say(`<key>DeviceList</key><array><dict><key>DeviceID</key><integer>7</integer><key>MessageType</key><string>Attached</string><key>Properties</key><dict><key>ConnectionType</key><string>USB</string><key>DeviceID</key><integer>7</integer><key>SerialNumber</key><string>` + phoneUDID + `</string></dict></dict></array>`)
		_ = c.Close()
		return
	}
	say(`<key>MessageType</key><string>Result</string><key>Number</key><integer>0</integer>`)
	n, _ := strconv.Atoi(string(port[1]))
	if n = int(uint16(n)>>8 | uint16(n)<<8); n == wda.PhysicalDeviceWDAPort {
		http8100 <- c
		return
	}
	defer func() { _ = c.Close() }()
	if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
		return
	}
	_, _ = io.WriteString(c, "HTTP/1.0 200 OK\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
	for pic := range p.pics {
		if _, err := fmt.Fprintf(c, "--BoundaryString\r\nContent-type: image/jpg\r\nContent-Length: %d\r\n\r\n%s\r\n", len(pic), pic); err != nil {
			return
		}
	}
}

func (p *phone) serveWDA(w http.ResponseWriter, r *http.Request) {
	var value any
	switch {
	case r.URL.Path == "/status":
		token, _ := os.ReadFile(p.token)
		value = map[string]any{"ready": len(token) > 0, "build": map[string]any{"upgradedAt": strings.TrimSpace(string(token))}}
	case r.URL.Path == "/session":
		value = map[string]any{"sessionId": "11111111-2222-3333-4444-555555555555"}
	case strings.HasSuffix(r.URL.Path, "/window/size"):
		value = map[string]any{"width": 402, "height": 874}
	case strings.HasSuffix(r.URL.Path, "/actions"):
		p.taps.Add(1)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"value": value})
}

// jpegOf wraps a picture of the fake helper so that it passes for a JPEG.
func jpegOf(w, h uint16, tag byte) []byte {
	return append(append([]byte{0xFF, 0xD8}, picture(w, h, tag)...), 0xFF, 0xD9)
}

// phoneFiles makes the signed WebDriverAgent of generation "gen-1" and the tools
// of its lease in dir, and builds helper as the video helper unless it is "".
func phoneFiles(t *testing.T, dir, stateDir, token, helper string) (xcrun, xcodebuild string) {
	t.Helper()
	write := func(path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	gen := ios.WDAGenerationDir(stateDir, "v16.15.3", "gen-1")
	prod := filepath.Join(gen, "build-ios", "Build", "Products")
	app := filepath.Join(prod, "Debug-iphoneos", "WebDriverAgentRunner-Runner.app")
	runner := ios.RunnerBundleID(phoneBundle, false)
	write(filepath.Join(app, "Info.plist"), `<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>`+runner+`</string></dict></plist>`, 0o600)
	write(filepath.Join(app, "WebDriverAgentRunner-Runner"), "x", 0o700)
	write(filepath.Join(app, "PlugIns", "WebDriverAgentRunner.xctest", "Info.plist"), "x", 0o600)
	write(filepath.Join(app, "_CodeSignature", "CodeResources"), "x", 0o600)
	write(filepath.Join(app, "embedded.mobileprovision"), `<plist version="1.0"><dict><key>TeamIdentifier</key><array><string>`+phoneTeam+`</string></array><key>ExpirationDate</key><date>2099-01-01T00:00:00Z</date><key>Entitlements</key><dict><key>application-identifier</key><string>`+phoneTeam+"."+runner+`</string></dict></dict></plist>`, 0o600)
	write(filepath.Join(prod, "WebDriverAgentRunner_iphoneos27.0-arm64.xctestrun"), `<plist version="1.0"><dict><key>WebDriverAgentRunner</key><dict><key>TestHostPath</key><string>__TESTROOT__/Debug-iphoneos/WebDriverAgentRunner-Runner.app</string><key>TestBundlePath</key><string>__TESTHOST__/PlugIns/WebDriverAgentRunner.xctest</string><key>EnvironmentVariables</key><dict></dict></dict></dict></plist>`, 0o600)
	if err := ios.WriteWDAGenerationManifest(gen, ios.WDAGenerationManifest{Generation: "gen-1", WDAVersion: "v16.15.3", PhysicalBuilt: true, AppleTeamID: phoneTeam, WDABundleID: phoneBundle, RunnerBundleID: runner}); err != nil {
		t.Fatal(err)
	}

	xcrun, xcodebuild = filepath.Join(dir, "xcrun"), filepath.Join(dir, "xcodebuild")
	write(xcodebuild, `#!/bin/sh
f=$(basename "$3" .xctestrun)
echo "${f#ds-wda-}" > '`+token+`'
exec sleep 60
`, 0o700)
	write(xcrun, `#!/bin/sh
case "$*" in
  *swiftc*) while [ $# -gt 1 ]; do [ "$1" = -o ] && out="$2"; shift; done; cp '`+helper+`' "$out" ;;
  *"info processes"*) echo '{"info":{"outcome":"success"},"result":{"runningProcesses":[]}}' ;;
  *) echo '{"info":{"outcome":"success"}}' ;;
esac
`, 0o700)
	if helper != "" {
		if _, err := (ios.Runner{}).BuildVideoHelper(context.Background(), func(string) string { return dir }, stateDir); err != nil {
			t.Fatal(err)
		}
	}
	return xcrun, xcodebuild
}

// The screen of an iPhone is H.264 made of WebDriverAgent's pictures, its inputs
// go to WebDriverAgent, and its end leaves no helper. A Host without the helper
// shows the pictures as they are and says why.
func TestPhoneScreenIsH264(t *testing.T) {
	t.Parallel()
	for _, built := range []bool{true, false} {
		t.Run(fmt.Sprintf("helper=%v", built), func(t *testing.T) {
			t.Parallel()
			dir, err := os.MkdirTemp("/tmp", "ds-phone-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			p, stateDir, helper := newPhone(t, dir), filepath.Join(dir, "s"), fakeHelper{}
			if built {
				helper = newFakeHelper(t, "jpeg")
			}
			xcrun, xcodebuild := phoneFiles(t, dir, stateDir, p.token, helper.path)
			over := make(chan struct{})
			defer close(over)
			show := make(chan []byte, 1)
			go func() { // WebDriverAgent repeats its picture
				pic := jpegOf(400, 860, 1)
				for {
					select {
					case pic = <-show:
					case p.pics <- pic:
						time.Sleep(5 * time.Millisecond)
					case <-over:
						return
					}
				}
			}()

			ls, err := StartLocalScreen(context.Background(), LocalScreenConfig{
				Target:   ios.Target{UDID: phoneUDID, CoreDeviceID: "CD-PHYS-0001"},
				StateDir: stateDir, LeaseID: "sl-phone", Fence: 3, Rights: screen.RightsInteract,
				WDA:       WDAConfig{AppleTeamID: phoneTeam, BundleID: phoneBundle, Generation: "gen-1", StartupTimeout: 20 * time.Second},
				XcrunPath: xcrun, XcodebuildPath: xcodebuild, UsbmuxSockPath: p.usbmux,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ls.Revoke(envelope.CodePreempted) }()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cl, err := screen.Dial(ctx, ls.SocketPath())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cl.Close() }()

			h := cl.Hello()
			if !built {
				if h.Codec != screen.CodecMJPEG || h.Fallback != screen.FallbackVideoMissing {
					t.Fatalf("hello %+v", h)
				}
				return
			}
			if h.Codec != screen.CodecH264 || h.Fallback != "" || h.DeviceKind != screen.DeviceKindPhysical || h.Width != 400 || h.Height != 860 {
				t.Fatalf("hello %+v", h)
			}
			var out bytes.Buffer
			if _, err := cl.Watch(ctx, &out, true, 1); err != nil || !bytes.Equal(out.Bytes(), append(bytes.Clone(fakeConfig), 0, 0, 0, 1, 0x65, 1)) {
				t.Fatalf("the picture begins with % x, %v", out.Bytes(), err)
			}
			show <- jpegOf(400, 860, 2)
			for !bytes.HasSuffix(out.Bytes(), []byte{0, 0, 0, 1, 0x41, 2}) && !bytes.HasSuffix(out.Bytes(), []byte{0, 0, 0, 1, 0x65, 2}) {
				if _, err := cl.Watch(ctx, &out, true, 1); err != nil || ctx.Err() != nil {
					t.Fatalf("the picture that changed did not come: % x, %v", out.Bytes(), err)
				}
			}
			if ack, err := cl.SendInput(ctx, screen.InputMessage{Op: "tap", X: 200, Y: 430, Width: 400, Height: 860, Epoch: h.Epoch}); err != nil || !ack.OK || p.taps.Load() != 1 {
				t.Fatalf("tap %+v, %v, %d at WebDriverAgent", ack, err, p.taps.Load())
			}

			pid, args := helper.started(t)
			if args != "8000000 60 1920" {
				t.Errorf("the helper got %q", args)
			}
			at := time.Now()
			_ = ls.gate.Revoke(envelope.CodePreempted)
			if took := time.Since(at); took > 500*time.Millisecond || alive(pid) {
				t.Errorf("the barrier took %v, helper alive: %v", took, alive(pid))
			}
		})
	}
}
