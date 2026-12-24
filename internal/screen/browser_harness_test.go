package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

// Real 320x240 H.264 Baseline Level 3.0 Annex-B NAL units generated with ffmpeg
// libx264 (yuv420p, baseline, no B-frames, no SEI). Both states share identical
// SPS/PPS; RED renders solid ~#e61919 and GREEN renders solid ~#19e619.
const (
	browserTestWidth  uint32 = 320
	browserTestHeight uint32 = 240

	browserH264ConfigHex   = "000000016742c01ed90141fb0110000003001000000303c0f162e4800000000168cb83cb20"
	browserH264RedIDRHex   = "000000016588840bf118a000238b1c00043363800095549c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75e"
	browserH264GreenIDRHex = "000000016588840bf118a00021091c00046f63800091ac9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9c9d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75d75e"
)

// Sequential skip P-slices (frame_num = 1..10) valid after either RED or GREEN IDR.
var browserH264DeltaHexSeq = []string{
	"00000001419a3817e012d8",
	"00000001419a5405f804b6",
	"00000001419a602fc025b0",
	"00000001419a802fc025b0",
	"00000001419aa02fc025b0",
	"00000001419ac02fc025b0",
	"00000001419ae02fc025b0",
	"00000001419b002fc025b0",
	"00000001419b202bc025b0",
	"00000001419b4027c025b0",
}

type browserFakeInstance struct {
	scid        string
	jarPath     string
	pid         int
	mu          sync.Mutex
	acceptCount int
	videoConn   net.Conn
	controlConn net.Conn
	secondReady chan struct{}
	secondOnce  sync.Once
	resetCh     chan struct{}
	keyframeCh  chan struct{}
	stopCh      chan struct{}
	stopOnce    sync.Once
	closed      bool
	greenState  atomic.Bool
}

func (inst *browserFakeInstance) stop() {
	inst.stopOnce.Do(func() {
		inst.mu.Lock()
		inst.closed = true
		vc := inst.videoConn
		cc := inst.controlConn
		inst.mu.Unlock()
		close(inst.stopCh)
		if vc != nil {
			_ = vc.Close()
		}
		if cc != nil {
			// The server still reads what had reached it when the wrapper
			// looks for it to end it; serveControl's return closes cc.
			_ = cc.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		}
	})
}

type browserFakeADB struct {
	ln       net.Listener
	serial   string
	emitLine func(prefix string, v any)
	// rotateFile, when set, is polled by the video loop: once it exists the
	// harness removes it and swaps the session width/height (a device
	// rotation: new scrcpy session meta, so the host advances the epoch and
	// sends a new hello).
	rotateFile string
	// frameInterval is the device frame cadence (DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS,
	// default 33 ms; 16 gives the idle-input 60 fps row).
	frameInterval time.Duration

	mu        sync.Mutex
	files     map[string][]byte
	procs     map[int]*fakeProc
	nextPID   int
	instances map[string]*browserFakeInstance
	wg        sync.WaitGroup

	cfgBytes      []byte
	redIDRBytes   []byte
	greenIDRBytes []byte
	deltaSeqBytes [][]byte
}

func startBrowserFakeADB(t *testing.T, serial string, emitLine func(prefix string, v any)) *browserFakeADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deltas := make([][]byte, len(browserH264DeltaHexSeq))
	for i, h := range browserH264DeltaHexSeq {
		deltas[i] = mustHex(t, h)
	}
	f := &browserFakeADB{
		ln:            ln,
		serial:        serial,
		emitLine:      emitLine,
		rotateFile:    strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_ROTATE_FILE")),
		frameInterval: browserHarnessFrameInterval(),
		files:         map[string][]byte{},
		procs:         map[int]*fakeProc{},
		nextPID:       3000,
		instances:     map[string]*browserFakeInstance{},
		cfgBytes:      mustHex(t, browserH264ConfigHex),
		redIDRBytes:   mustHex(t, browserH264RedIDRHex),
		greenIDRBytes: mustHex(t, browserH264GreenIDRHex),
		deltaSeqBytes: deltas,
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
			go func(nc net.Conn) {
				defer f.wg.Done()
				defer nc.Close()
				f.handleConn(nc)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for _, inst := range f.instances {
			inst.stop()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

func (f *browserFakeADB) dialer() adbbridge.UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (f *browserFakeADB) handleConn(conn net.Conn) {
	selected := ""
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if selected == "" {
			if req == "host:tport:serial:"+f.serial {
				_ = adbproto.WriteOKAYTransport(conn, 21)
				selected = f.serial
				continue
			}
			_ = adbproto.WriteFAIL(conn, "unexpected host request: "+req)
			return
		}
		switch {
		case req == "sync:":
			f.handleSync(conn)
			return
		case req == "reverse:list-forward":
			_ = adbproto.WriteOKAYData(conn, "")
			return
		case strings.HasPrefix(req, "shell:"):
			f.handleShell(conn, strings.TrimPrefix(req, "shell:"))
			return
		case strings.HasPrefix(req, "localabstract:scrcpy_"):
			f.handleScrcpySocket(conn, strings.TrimPrefix(req, "localabstract:scrcpy_"))
			return
		default:
			_ = adbproto.WriteFAIL(conn, "unsupported service: "+req)
			return
		}
	}
}

func (f *browserFakeADB) handleSync(conn net.Conn) {
	_ = adbproto.WriteOKAY(conn)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		cmd := string(hdr[:4])
		arg := binary.LittleEndian.Uint32(hdr[4:])
		switch cmd {
		case "QUIT":
			return
		case "SEND":
			spec := make([]byte, arg)
			if _, err := io.ReadFull(conn, spec); err != nil {
				return
			}
			path, _, _ := strings.Cut(string(spec), ",")
			var buf bytes.Buffer
			for {
				var pkt [8]byte
				if _, err := io.ReadFull(conn, pkt[:]); err != nil {
					return
				}
				pcmd := string(pkt[:4])
				parg := binary.LittleEndian.Uint32(pkt[4:])
				if pcmd == "DATA" {
					chunk := make([]byte, parg)
					if _, err := io.ReadFull(conn, chunk); err != nil {
						return
					}
					buf.Write(chunk)
				} else if pcmd == "DONE" {
					f.mu.Lock()
					f.files[path] = append([]byte(nil), buf.Bytes()...)
					f.mu.Unlock()
					var ok [8]byte
					copy(ok[:4], "OKAY")
					_, _ = conn.Write(ok[:])
					break
				} else {
					return
				}
			}
		case "RECV":
			pathBytes := make([]byte, arg)
			if _, err := io.ReadFull(conn, pathBytes); err != nil {
				return
			}
			path := string(pathBytes)
			f.mu.Lock()
			data, ok := f.files[path]
			f.mu.Unlock()
			if !ok {
				msg := "no such file"
				var fh [8]byte
				copy(fh[:4], "FAIL")
				binary.LittleEndian.PutUint32(fh[4:], uint32(len(msg)))
				_, _ = conn.Write(fh[:])
				_, _ = conn.Write([]byte(msg))
				return
			}
			for off := 0; off < len(data); off += 64 * 1024 {
				end := off + 64*1024
				if end > len(data) {
					end = len(data)
				}
				var dh [8]byte
				copy(dh[:4], "DATA")
				binary.LittleEndian.PutUint32(dh[4:], uint32(end-off))
				_, _ = conn.Write(dh[:])
				_, _ = conn.Write(data[off:end])
			}
			var done [8]byte
			copy(done[:4], "DONE")
			_, _ = conn.Write(done[:])
		default:
			return
		}
	}
}

func (f *browserFakeADB) handleShell(conn net.Conn, cmd string) {
	if strings.Contains(cmd, cleanSentinel) {
		_ = adbproto.WriteOKAY(conn)
		jm := reJarAssign.FindStringSubmatch(cmd)
		scidHex, okScid := extractFakeScid(cmd)
		if len(jm) != 2 || !okScid {
			_, _ = conn.Write([]byte("DS_SCREEN_DIRTY=bad_cmd\n"))
			return
		}
		jarPath := jm[1]
		f.mu.Lock()
		for _, p := range f.procs {
			if p.alive && strings.Contains(p.cmdline, "com.genymobile.scrcpy.Server") && strings.Contains(p.cmdline, "scid="+scidHex) {
				p.alive = false
				if inst, ok := f.instances[scidHex]; ok {
					inst.stop()
				}
			}
		}
		if strings.Contains(cmd, "rm -f") {
			delete(f.files, jarPath)
		}
		f.mu.Unlock()
		_, _ = conn.Write([]byte(cleanSentinel + "\n"))
		return
	}

	if strings.Contains(cmd, "com.genymobile.scrcpy.Server") {
		_ = adbproto.WriteOKAY(conn)
		f.runWrapper(conn, cmd)
		return
	}

	_ = adbproto.WriteOKAY(conn)
	_, _ = conn.Write([]byte("ok\n"))
}

func (f *browserFakeADB) runWrapper(conn net.Conn, cmd string) {
	jm := reJarAssign.FindStringSubmatch(cmd)
	scidHex, okScid := extractFakeScid(cmd)
	if len(jm) != 2 || !okScid {
		return
	}
	jarPath := jm[1]

	idx := strings.Index(cmd, "com.genymobile.scrcpy.Server ")
	if idx < 0 {
		return
	}
	rest := cmd[idx+len("com.genymobile.scrcpy.Server "):]
	if cut := strings.Index(rest, " </dev/null"); cut >= 0 {
		rest = rest[:cut]
	}
	args := strings.Fields(rest)
	if len(args) == 0 || args[0] != ScrcpyVersion {
		_, _ = fmt.Fprintf(conn, "ERROR: server version mismatch %v\n", args)
		return
	}

	f.mu.Lock()
	f.nextPID++
	pid := f.nextPID
	f.procs[pid] = &fakeProc{
		pid:     pid,
		cmdline: "app_process / com.genymobile.scrcpy.Server " + strings.Join(args, " "),
		scid:    scidHex,
		jarPath: jarPath,
		alive:   true,
	}
	inst := &browserFakeInstance{
		scid:        scidHex,
		jarPath:     jarPath,
		pid:         pid,
		secondReady: make(chan struct{}),
		resetCh:     make(chan struct{}, 16),
		keyframeCh:  make(chan struct{}, 16),
		stopCh:      make(chan struct{}),
	}
	f.instances[scidHex] = inst
	f.mu.Unlock()

	_, _ = fmt.Fprintf(conn, "DS_SCREEN_PID=%d\n", pid)
	_, _ = io.Copy(io.Discard, conn)

	f.mu.Lock()
	if p, ok := f.procs[pid]; ok {
		p.alive = false
	}
	f.mu.Unlock()
	inst.stop()
}

func (f *browserFakeADB) handleScrcpySocket(conn net.Conn, scidHex string) {
	f.mu.Lock()
	inst, ok := f.instances[scidHex]
	f.mu.Unlock()
	if !ok {
		_ = adbproto.WriteFAIL(conn, "no such abstract socket scrcpy_"+scidHex)
		return
	}
	inst.mu.Lock()
	if inst.closed {
		inst.mu.Unlock()
		_ = adbproto.WriteFAIL(conn, "scrcpy server closed")
		return
	}
	inst.acceptCount++
	acc := inst.acceptCount
	if acc > 2 {
		inst.mu.Unlock()
		_ = adbproto.WriteFAIL(conn, "connection refused: scrcpy listener closed")
		return
	}
	if acc == 1 {
		inst.videoConn = conn
	} else {
		inst.controlConn = conn
	}
	inst.mu.Unlock()

	_ = adbproto.WriteOKAY(conn)
	if acc == 1 {
		if _, err := conn.Write([]byte{0}); err != nil {
			return
		}
		select {
		case <-inst.secondReady:
		case <-inst.stopCh:
			return
		}
		f.serveVideo(inst, conn)
		return
	}
	inst.secondOnce.Do(func() { close(inst.secondReady) })
	f.serveControl(inst, conn)
}

func (f *browserFakeADB) serveVideo(inst *browserFakeInstance, conn net.Conn) {
	var nameBuf [ScrcpyDeviceNameFieldLen]byte
	copy(nameBuf[:], "Fake_Browser_Phone")
	if _, err := conn.Write(nameBuf[:]); err != nil {
		return
	}
	var codecBuf [4]byte
	binary.BigEndian.PutUint32(codecBuf[:], ScrcpyCodecIDH264)
	if _, err := conn.Write(codecBuf[:]); err != nil {
		return
	}
	if err := writeFakeScrcpySessionMeta(conn, browserTestWidth, browserTestHeight, false); err != nil {
		return
	}

	var pts uint64 = 1000
	deltaIdx := 0
	emitKeyframe := func(includeConfig bool) error {
		if includeConfig {
			if err := writeFakeScrcpyPacket(conn, true, false, 0, f.cfgBytes); err != nil {
				return err
			}
		}
		idr := f.redIDRBytes
		if inst.greenState.Load() {
			idr = f.greenIDRBytes
		}
		if err := writeFakeScrcpyPacket(conn, false, true, pts, idr); err != nil {
			return err
		}
		pts += uint64(f.frameInterval / time.Microsecond)
		deltaIdx = 0
		return nil
	}

	emitNextFrame := func() error {
		if deltaIdx >= len(f.deltaSeqBytes) {
			return emitKeyframe(false)
		}
		delta := f.deltaSeqBytes[deltaIdx]
		deltaIdx++
		if err := writeFakeScrcpyPacket(conn, false, false, pts, delta); err != nil {
			return err
		}
		pts += uint64(f.frameInterval / time.Microsecond)
		return nil
	}

	if err := emitKeyframe(true); err != nil {
		return
	}

	width, height := browserTestWidth, browserTestHeight
	rotateIfAsked := func() error {
		if f.rotateFile == "" {
			return nil
		}
		if err := os.Remove(f.rotateFile); err != nil {
			return nil
		}
		width, height = height, width
		if err := writeFakeScrcpySessionMeta(conn, width, height, false); err != nil {
			return err
		}
		if err := emitKeyframe(true); err != nil {
			return err
		}
		if f.emitLine != nil {
			f.emitLine("DS_HARNESS_EVENT=", map[string]any{"event": "rotate", "width": width, "height": height})
		}
		return nil
	}

	ticker := time.NewTicker(f.frameInterval)
	defer ticker.Stop()

	for {
		select {
		case <-inst.stopCh:
			return
		case <-inst.resetCh:
			if err := writeFakeScrcpySessionMeta(conn, width, height, false); err != nil {
				return
			}
			if err := emitKeyframe(true); err != nil {
				return
			}
		case <-inst.keyframeCh:
			if err := emitKeyframe(false); err != nil {
				return
			}
		case <-ticker.C:
			if err := rotateIfAsked(); err != nil {
				return
			}
			if err := emitNextFrame(); err != nil {
				return
			}
		}
	}
}

func (f *browserFakeADB) emitEvent(v map[string]any) {
	if f.emitLine != nil {
		f.emitLine("DS_HARNESS_EVENT=", v)
	}
}

func (f *browserFakeADB) serveControl(inst *browserFakeInstance, conn net.Conn) {
	var typ [1]byte
	for {
		if _, err := io.ReadFull(conn, typ[:]); err != nil {
			return
		}
		op := typ[0]
		switch op {
		case ScrcpyTypeInjectKeycode:
			body := make([]byte, 13)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
			f.emitEvent(map[string]any{
				"event":      "key",
				"action":     body[0],
				"keycode":    binary.BigEndian.Uint32(body[1:5]),
				"repeat":     binary.BigEndian.Uint32(body[5:9]),
				"meta_state": binary.BigEndian.Uint32(body[9:13]),
			})
		case ScrcpyTypeInjectText:
			var lb [4]byte
			if _, err := io.ReadFull(conn, lb[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(lb[:])
			txt := make([]byte, n)
			if _, err := io.ReadFull(conn, txt); err != nil {
				return
			}
			f.emitEvent(map[string]any{"event": "text", "text": string(txt)})
		case ScrcpyTypeInjectTouchEvent:
			body := make([]byte, 31)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
			action := body[0]
			pointerID := int64(binary.BigEndian.Uint64(body[1:9]))
			x := int32(binary.BigEndian.Uint32(body[9:13]))
			y := int32(binary.BigEndian.Uint32(body[13:17]))
			w := binary.BigEndian.Uint16(body[17:19])
			h := binary.BigEndian.Uint16(body[19:21])

			if action == AndroidActionDown {
				nextGreen := !inst.greenState.Load()
				inst.greenState.Store(nextGreen)
				select {
				case inst.keyframeCh <- struct{}{}:
				default:
				}
			}
			if f.emitLine != nil {
				state := "red"
				if inst.greenState.Load() {
					state = "green"
				}
				f.emitLine("DS_HARNESS_EVENT=", map[string]any{
					"event":      "touch",
					"action":     action,
					"pointer_id": pointerID,
					"x":          x,
					"y":          y,
					"width":      w,
					"height":     h,
					"marker":     state,
				})
			}
		case ScrcpyTypeInjectScrollEvent:
			body := make([]byte, 20)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
			f.emitEvent(map[string]any{
				"event":    "scroll",
				"x":        int32(binary.BigEndian.Uint32(body[0:4])),
				"y":        int32(binary.BigEndian.Uint32(body[4:8])),
				"width":    binary.BigEndian.Uint16(body[8:10]),
				"height":   binary.BigEndian.Uint16(body[10:12]),
				"h_scroll": int16(binary.BigEndian.Uint16(body[12:14])),
				"v_scroll": int16(binary.BigEndian.Uint16(body[14:16])),
			})
		case ScrcpyTypeBackOrScreenOn:
			body := make([]byte, 1)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
			f.emitEvent(map[string]any{"event": "back_or_screen_on", "action": body[0]})
		case ScrcpyTypeResetVideo:
			select {
			case inst.resetCh <- struct{}{}:
			default:
			}
		default:
			return
		}
	}
}

// TestBrowserHarnessBitstreamsValid verifies the embedded H.264 visual marker
// Annex-B NAL hex constants are valid even-length hex with 4-byte start codes.
func TestBrowserHarnessBitstreamsValid(t *testing.T) {
	check := func(name, h string) {
		t.Helper()
		b, err := hex.DecodeString(h)
		if err != nil {
			t.Fatalf("%s: invalid hex: %v", name, err)
		}
		if len(b) < 5 || !bytes.Equal(b[:4], []byte{0, 0, 0, 1}) {
			t.Fatalf("%s: missing 4-byte Annex-B start code", name)
		}
	}
	check("config", browserH264ConfigHex)
	check("red_idr", browserH264RedIDRHex)
	check("green_idr", browserH264GreenIDRHex)
	for i, h := range browserH264DeltaHexSeq {
		check(fmt.Sprintf("delta_%d", i+1), h)
	}
}

// TestScreenBrowserHarness is a test-only harness spawned by the Playwright
// Chromium E2E test (tests/screen-browser) to serve a real `screen.sock`
// backed by a hermetic fake upstream ADB + fake scrcpy-server v5.0.1 that
// emits real decodable 320x240 H.264 visual marker frames (red -> green on tap).
func TestScreenBrowserHarness(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_SCREEN_BROWSER_HARNESS") != "1" {
		t.Skip("set DEVICE_SLOT_SCREEN_BROWSER_HARNESS=1 to run the real screen.sock browser test harness")
	}

	var outMu sync.Mutex
	emitLine := func(prefix string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			return
		}
		outMu.Lock()
		fmt.Printf("%s%s\n", prefix, raw)
		outMu.Unlock()
	}

	rights := RightsInteract
	if envRights := Rights(strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_RIGHTS"))); envRights != "" {
		if !ValidRights(envRights) {
			t.Fatalf("invalid DEVICE_SLOT_SCREEN_HARNESS_RIGHTS %q", envRights)
		}
		rights = envRights
	}

	fake := startBrowserFakeADB(t, "fake-browser-1", emitLine)
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     "lease-browser-e2e",
			Slot:        fake.serial,
			Serial:      fake.serial,
			Fence:       1,
			Profile:     adbproto.ProfileFull,
			TransportID: 21,
		},
		Policy:             adbproto.Policy{Profile: adbproto.ProfileFull},
		DialUpstream:       fake.dialer(),
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	defer bridge.Revoke(envelope.CodeLeaseExpired)

	stateDir := t.TempDir()
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: stateDir,
		Rights:   rights,
		Path:     PathDirect,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer func() {
		_ = sess.Close()
	}()

	// Always bind screen.sock inside a freshly created 0700 private directory so
	// concurrent harnesses or preset host env vars can never race or unlink an
	// existing socket path.
	sockDir, err := os.MkdirTemp("/tmp", "ds-sb-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	if err := os.Chmod(sockDir, 0o700); err != nil {
		_ = os.RemoveAll(sockDir)
		t.Fatalf("Chmod %s: %v", sockDir, err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "screen.sock")

	srv, err := StartSocketServer(SocketServerConfig{
		Session:            sess,
		ExplicitSocketPath: sockPath,
	})
	if err != nil {
		t.Fatalf("StartSocketServer: %v", err)
	}
	defer func() {
		_ = srv.Close()
	}()

	// Sanity-check that our embedded test H.264 hex is valid hex and well-formed.
	if len(hex.EncodeToString(fake.cfgBytes)) == 0 {
		t.Fatal("empty config bytes")
	}

	emitLine("DS_HARNESS_READY=", map[string]any{
		"socket": srv.SocketPath(),
		"serial": fake.serial,
		"width":  browserTestWidth,
		"height": browserTestHeight,
		"rights": rights,
	})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	// Note: `go test` redirects the test binary's stdin to /dev/null, so do NOT
	// exit on stdin EOF. Instead, exit cleanly on SIGINT/SIGTERM, session end,
	// parent PID exit (when DEVICE_SLOT_SCREEN_HARNESS_PPID is set), or safety
	// timeout so no orphaned harness process can survive.
	parentDead := make(chan struct{})
	if ppidStr := strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_PPID")); ppidStr != "" {
		var ppid int
		if _, err := fmt.Sscanf(ppidStr, "%d", &ppid); err == nil && ppid > 1 {
			go func() {
				ticker := time.NewTicker(250 * time.Millisecond)
				defer ticker.Stop()
				for range ticker.C {
					if err := syscall.Kill(ppid, 0); err != nil {
						close(parentDead)
						return
					}
				}
			}()
		}
	}

	safetyTimer := time.NewTimer(120 * time.Second)
	defer safetyTimer.Stop()

	select {
	case <-sigCh:
	case <-parentDead:
	case <-sess.Done():
	case <-safetyTimer.C:
	}
}

// browserHarnessFrameInterval is DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS (1..1000), else 33 ms.
func browserHarnessFrameInterval() time.Duration {
	if ms, err := strconv.Atoi(strings.TrimSpace(os.Getenv("DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS"))); err == nil && ms >= 1 && ms <= 1000 {
		return time.Duration(ms) * time.Millisecond
	}
	return 33 * time.Millisecond
}
