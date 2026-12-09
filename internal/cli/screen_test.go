package cli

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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/store"
)

const (
	cliTestH264ConfigHex = "000000016742c00ad9096c0440000003004000000a03c489920000000168cb83cb20"
	cliTestH264IDRHex    = "000000016588840cf118a000296b1c0004f6a38000840c9d75e0"
	cliTestH264DeltaHex  = "00000001419a3815e580"
)

type cliFakeScreenUpstream struct {
	t      *testing.T
	ln     net.Listener
	serial string

	mu         sync.Mutex
	files      map[string][]byte
	procs      map[int]string
	nextPID    int
	accepts    map[string]int
	secondCh   map[string]chan struct{}
	resetCh    map[string]chan struct{}
	ctrlEvents [][]byte
	wg         sync.WaitGroup
}

func startCLIFakeScreenUpstream(t *testing.T, serial string) *cliFakeScreenUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &cliFakeScreenUpstream{
		t:        t,
		ln:       ln,
		serial:   serial,
		files:    map[string][]byte{},
		procs:    map[int]string{},
		nextPID:  3000,
		accepts:  map[string]int{},
		secondCh: map[string]chan struct{}{},
		resetCh:  map[string]chan struct{}{},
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
				f.handle(nc)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

func (f *cliFakeScreenUpstream) dialer() adbbridge.UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

var (
	cliReJar       = regexp.MustCompile(`JAR='([^']+)'`)
	cliReScid      = regexp.MustCompile(`scid=([0-9a-f]{8})`)
	cliReScidSplit = regexp.MustCompile(`SCID='scid=''([0-9a-f]{4})''([0-9a-f]{4})'`)
)

func cliExtractScid(cmd string) (string, bool) {
	if m := cliReScid.FindStringSubmatch(cmd); len(m) == 2 {
		return m[1], true
	}
	if m := cliReScidSplit.FindStringSubmatch(cmd); len(m) == 3 {
		return m[1] + m[2], true
	}
	return "", false
}

func (f *cliFakeScreenUpstream) handle(conn net.Conn) {
	selected := ""
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if selected == "" {
			if req == "host-serial:"+f.serial+":get-state" {
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			}
			if req == "host-serial:"+f.serial+":features" {
				_ = adbproto.WriteOKAYData(conn, "cmd")
				return
			}
			if req == "host:tport:serial:"+f.serial {
				_ = adbproto.WriteOKAYTransport(conn, 1)
				selected = f.serial
				continue
			}
			_ = adbproto.WriteFAIL(conn, "bad host req: "+req)
			return
		}
		switch {
		case req == "reverse:list-forward":
			_ = adbproto.WriteOKAYData(conn, "")
			return
		case req == "sync:":
			f.handleSync(conn)
			return
		case strings.HasPrefix(req, "shell:"):
			cmd := strings.TrimPrefix(req, "shell:")
			_ = adbproto.WriteOKAY(conn)
			if strings.Contains(cmd, "DS_SCREEN_CLEAN=1") {
				jm := cliReJar.FindStringSubmatch(cmd)
				scid, okS := cliExtractScid(cmd)
				if len(jm) == 2 && okS {
					mutating := strings.Contains(cmd, "kill -TERM") || strings.Contains(cmd, "rm -f")
					f.mu.Lock()
					if mutating {
						delete(f.files, jm[1])
						for pid, cl := range f.procs {
							if strings.Contains(cl, "com.genymobile.scrcpy.Server") && strings.Contains(cl, "scid="+scid) {
								delete(f.procs, pid)
							}
						}
					}
					_, jarExists := f.files[jm[1]]
					procFound := false
					for _, cl := range f.procs {
						if strings.Contains(cl, "com.genymobile.scrcpy.Server") && strings.Contains(cl, "scid="+scid) {
							procFound = true
						}
					}
					f.mu.Unlock()
					if !jarExists && !procFound {
						_, _ = conn.Write([]byte("DS_SCREEN_CLEAN=1\n"))
					} else {
						_, _ = conn.Write([]byte("DS_SCREEN_DIRTY=still_present\n"))
					}
				}
				return
			}
			if strings.Contains(cmd, "com.genymobile.scrcpy.Server") {
				jm := cliReJar.FindStringSubmatch(cmd)
				scid, okS := cliExtractScid(cmd)
				if len(jm) == 2 && okS {
					f.mu.Lock()
					f.nextPID++
					pid := f.nextPID
					f.procs[pid] = "app_process / com.genymobile.scrcpy.Server scid=" + scid
					f.secondCh[scid] = make(chan struct{})
					f.resetCh[scid] = make(chan struct{}, 8)
					f.mu.Unlock()
					_, _ = fmt.Fprintf(conn, "DS_SCREEN_PID=%d\n", pid)
					_, _ = io.Copy(io.Discard, conn)
					f.mu.Lock()
					delete(f.procs, pid)
					delete(f.files, jm[1])
					f.mu.Unlock()
				}
				return
			}
			return
		case strings.HasPrefix(req, "localabstract:scrcpy_"):
			scid := strings.TrimPrefix(req, "localabstract:scrcpy_")
			f.mu.Lock()
			f.accepts[scid]++
			acc := f.accepts[scid]
			sec := f.secondCh[scid]
			rst := f.resetCh[scid]
			f.mu.Unlock()
			if sec == nil || acc > 2 {
				_ = adbproto.WriteFAIL(conn, "refused")
				return
			}
			_ = adbproto.WriteOKAY(conn)
			if acc == 1 {
				_, _ = conn.Write([]byte{0})
				<-sec
				var name [64]byte
				copy(name[:], "CLI_Fake_Phone")
				_, _ = conn.Write(name[:])
				var codec [4]byte
				binary.BigEndian.PutUint32(codec[:], screen.ScrcpyCodecIDH264)
				_, _ = conn.Write(codec[:])
				writeSession := func(w, h uint32) {
					var hdr [12]byte
					binary.BigEndian.PutUint32(hdr[0:4], uint32(screen.ScrcpyPacketFlagSession>>32))
					binary.BigEndian.PutUint32(hdr[4:8], w)
					binary.BigEndian.PutUint32(hdr[8:12], h)
					_, _ = conn.Write(hdr[:])
				}
				writePkt := func(cfg, key bool, pts uint64, data []byte) {
					var hdr [12]byte
					var pf uint64
					if cfg {
						pf = screen.ScrcpyPacketFlagConfig
					} else {
						pf = pts
						if key {
							pf |= screen.ScrcpyPacketFlagKeyFrame
						}
					}
					binary.BigEndian.PutUint64(hdr[0:8], pf)
					binary.BigEndian.PutUint32(hdr[8:12], uint32(len(data)))
					_, _ = conn.Write(append(hdr[:], data...))
				}
				cfgB, _ := hex.DecodeString(cliTestH264ConfigHex)
				idrB, _ := hex.DecodeString(cliTestH264IDRHex)
				deltaB, _ := hex.DecodeString(cliTestH264DeltaHex)
				writeSession(1080, 2400)
				writePkt(true, false, 0, cfgB)
				writePkt(false, true, 1000, idrB)
				writePkt(false, false, 2000, deltaB)
				for range rst {
					writeSession(1080, 2400)
					writePkt(true, false, 0, cfgB)
					writePkt(false, true, 9000, idrB)
				}
				return
			}
			close(sec)
			var typ [1]byte
			for {
				if _, err := io.ReadFull(conn, typ[:]); err != nil {
					close(rst)
					return
				}
				var body []byte
				switch typ[0] {
				case screen.ScrcpyTypeInjectKeycode:
					body = make([]byte, 13)
					_, _ = io.ReadFull(conn, body)
				case screen.ScrcpyTypeInjectText:
					var lb [4]byte
					_, _ = io.ReadFull(conn, lb[:])
					txt := make([]byte, binary.BigEndian.Uint32(lb[:]))
					_, _ = io.ReadFull(conn, txt)
					body = append(lb[:], txt...)
				case screen.ScrcpyTypeInjectTouchEvent:
					body = make([]byte, 31)
					_, _ = io.ReadFull(conn, body)
				case screen.ScrcpyTypeInjectScrollEvent:
					body = make([]byte, 20)
					_, _ = io.ReadFull(conn, body)
				case screen.ScrcpyTypeBackOrScreenOn:
					body = make([]byte, 1)
					_, _ = io.ReadFull(conn, body)
				case screen.ScrcpyTypeResetVideo:
					select {
					case rst <- struct{}{}:
					default:
					}
				}
				f.mu.Lock()
				f.ctrlEvents = append(f.ctrlEvents, append([]byte{typ[0]}, body...))
				f.mu.Unlock()
			}
		}
	}
}

func (f *cliFakeScreenUpstream) handleSync(conn net.Conn) {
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
			_, _ = io.ReadFull(conn, spec)
			p, _, _ := strings.Cut(string(spec), ",")
			var buf bytes.Buffer
			for {
				var pkt [8]byte
				_, _ = io.ReadFull(conn, pkt[:])
				if string(pkt[:4]) == "DATA" {
					chunk := make([]byte, binary.LittleEndian.Uint32(pkt[4:]))
					_, _ = io.ReadFull(conn, chunk)
					buf.Write(chunk)
				} else {
					f.mu.Lock()
					f.files[p] = buf.Bytes()
					f.mu.Unlock()
					_, _ = conn.Write([]byte("OKAY\x00\x00\x00\x00"))
					break
				}
			}
		case "RECV":
			pb := make([]byte, arg)
			_, _ = io.ReadFull(conn, pb)
			f.mu.Lock()
			data := f.files[string(pb)]
			f.mu.Unlock()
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
			_, _ = conn.Write([]byte("DONE\x00\x00\x00\x00"))
		}
	}
}

func TestScreenCLIVerbsEndToEndAndAdbSlotExclusion(t *testing.T) {
	// 1. Verify adb-slot exposes ZERO screen verbs while device-slot exposes all 8.
	adbReg := BuildFor(registry.LegacyProgram)
	for _, v := range adbReg.Verbs {
		if strings.HasPrefix(v.ID(), "screen") {
			t.Fatalf("legacy adb-slot exposed screen verb %q", v.ID())
		}
	}
	dsReg := BuildFor(registry.DefaultProgram)
	wantVerbs := map[string]bool{
		"screen.tap": true, "screen.swipe": true, "screen.key": true,
		"screen.text": true, "screen.shot": true, "screen.watch": true, "screen.serve": true,
		"screen.ui": true,
	}
	for _, v := range dsReg.Verbs {
		delete(wantVerbs, v.ID())
	}
	if len(wantVerbs) != 0 {
		t.Fatalf("device-slot missing screen verbs: %v", wantVerbs)
	}

	// 2. End-to-end hermetic session: start screen.Session + screen.sock, drive
	// tap, swipe, key, text, shot (h264 + png + --fresh + missing ffmpeg), and
	// watch (wire + h264) through cli.Execute!
	shortDir, err := os.MkdirTemp("/tmp", "ds-cliscr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     "sl-cliscr1",
			Slot:        "emulator-5554",
			Serial:      "emulator-5554",
			Fence:       1,
			Profile:     adbproto.ProfileFull,
			TransportID: 1,
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       fakeUp.dialer(),
		RevSocketRoot:      filepath.Join(shortDir, "rev"),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	sess, err := screen.StartSession(context.Background(), screen.SessionConfig{
		Bridge:   bridge,
		StateDir: shortDir,
		Rights:   screen.RightsInteract,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	srv, err := screen.StartSocketServer(screen.SocketServerConfig{
		Session:  sess,
		StateDir: shortDir,
		LeaseID:  "sl-cliscr1",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	// Create a fake ffmpeg binary on a private PATH for deterministic PNG decode testing.
	fakeBinDir := filepath.Join(shortDir, "bin")
	if err := os.MkdirAll(fakeBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeFFmpeg := filepath.Join(fakeBinDir, "ffmpeg")
	ffScript := "#!/bin/sh\ncat >/dev/null\nout=''\nfor a in \"$@\"; do out=\"$a\"; done\nprintf '\\211PNG\\r\\n\\032\\nCLITESTPNG' > \"$out\"\nexit 0\n"
	if err := os.WriteFile(fakeFFmpeg, []byte(ffScript), 0o755); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args []string, pathEnv string) (int, map[string]any, string) {
		var outBuf, errBuf bytes.Buffer
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR":     shortDir,
			"DEVICE_SLOT_SCREEN_SOCKET": srv.SocketPath(),
			"PATH":                      pathEnv,
		}
		code := Execute(dsReg, Process{
			Argv0: "device-slot",
			Args:  args,
			Getenv: func(k string) string {
				return envMap[k]
			},
			Home:           shortDir,
			Cwd:            shortDir,
			Streams:        envelope.Streams{In: bytes.NewReader(nil), Out: &outBuf, Err: &errBuf},
			UpstreamDialer: fakeUp.dialer(),
		})
		var doc map[string]any
		_ = json.Unmarshal(outBuf.Bytes(), &doc)
		return code, doc, outBuf.String()
	}

	// tap
	code, doc, raw := runCLI([]string{"screen", "tap", "100", "200", "--hold-ms", "1"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen tap failed: code=%d raw=%s", code, raw)
	}
	// swipe
	code, doc, raw = runCLI([]string{"screen", "swipe", "100", "200", "300", "400", "--ms", "5", "--steps", "2"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen swipe failed: code=%d raw=%s", code, raw)
	}
	// key
	code, doc, raw = runCLI([]string{"screen", "key", "BACK"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen key failed: code=%d raw=%s", code, raw)
	}
	// text
	code, doc, raw = runCLI([]string{"screen", "text", "hello screen"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen text failed: code=%d raw=%s", code, raw)
	}

	// shot --format h264
	h264Out := filepath.Join(shortDir, "shot.h264")
	code, doc, raw = runCLI([]string{"screen", "shot", "-o", h264Out, "--format", "h264"}, "")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen shot h264 failed: code=%d raw=%s", code, raw)
	}
	h264Bytes, err := os.ReadFile(h264Out)
	if err != nil || len(h264Bytes) == 0 {
		t.Fatalf("shot.h264 missing or empty: err=%v len=%d", err, len(h264Bytes))
	}

	// shot --format png with missing ffmpeg -> dependency_missing + --format h264 hint!
	pngOut := filepath.Join(shortDir, "shot.png")
	code, doc, raw = runCLI([]string{"screen", "shot", "-o", pngOut}, filepath.Join(shortDir, "empty-path"))
	if code != 1 {
		t.Fatalf("expected exit 1 dependency_missing, got code=%d raw=%s", code, raw)
	}
	errObj, _ := doc["error"].(map[string]any)
	if errObj["code"] != string(envelope.CodeDependencyMissing) || !strings.Contains(fmt.Sprint(errObj["hint"]), "--format h264") {
		t.Fatalf("unexpected dependency_missing error: %+v", errObj)
	}

	// shot --format png --fresh with PATH-resolved ffmpeg -> valid PNG!
	code, doc, raw = runCLI([]string{"screen", "shot", "-o", pngOut, "--fresh"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen shot png --fresh failed: code=%d raw=%s", code, raw)
	}
	pngBytes, err := os.ReadFile(pngOut)
	if err != nil || !bytes.HasPrefix(pngBytes, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		t.Fatalf("shot.png invalid: err=%v bytes=%x", err, pngBytes)
	}

	// watch --out stream.bin --frames 1
	watchOut := filepath.Join(shortDir, "watch.bin")
	code, doc, raw = runCLI([]string{"screen", "watch", "-o", watchOut, "--frames", "1"}, fakeBinDir+":/bin:/usr/bin")
	if code != 0 || doc["ok"] != true {
		t.Fatalf("screen watch failed: code=%d raw=%s", code, raw)
	}
	watchData, err := os.ReadFile(watchOut)
	if err != nil || len(watchData) == 0 {
		t.Fatalf("watch.bin empty: err=%v", err)
	}
	// Verify watch.bin begins with a valid RecordHello.
	rec, err := screen.ReadRawRecord(bytes.NewReader(watchData))
	if err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("watch.bin first record = (type=%d err=%v), want RecordHello", rec.Type, err)
	}
}

func TestScreenJournalUnparkAndDoctorIntegration(t *testing.T) {
	shortDir, err := os.MkdirTemp("/tmp", "ds-unparkscr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	jarPath := screen.JarPathFor(2, "0a1b2c3d")
	fakeUp.mu.Lock()
	fakeUp.files[jarPath] = []byte("orphaned-jar")
	fakeUp.procs[4444] = "app_process / com.genymobile.scrcpy.Server 5.0.1 scid=0a1b2c3d"
	fakeUp.mu.Unlock()

	if err := store.RecordScreenJournal(shortDir, "emulator-5554", store.ScreenJournalRecord{
		LeaseID:   "sl-dead99",
		Fence:     2,
		SCID:      "0a1b2c3d",
		JarPath:   jarPath,
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	reg := BuildFor(registry.DefaultProgram)
	run := func(args []string) (int, map[string]any, string) {
		var outBuf, errBuf bytes.Buffer
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR": shortDir,
			"PATH":                  "/usr/bin:/bin",
		}
		code := Execute(reg, Process{
			Argv0:   "device-slot",
			Args:    args,
			Getenv:  func(k string) string { return envMap[k] },
			Home:    shortDir,
			Cwd:     shortDir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &outBuf, Err: &errBuf},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			UpstreamDialer: fakeUp.dialer(),
		})
		var doc map[string]any
		_ = json.Unmarshal(outBuf.Bytes(), &doc)
		return code, doc, outBuf.String()
	}

	// doctor must surface emulator-5554 in cleanup_pending_slots!
	code, doc, raw := run([]string{"doctor"})
	if code != 0 || doc["ok"] != true {
		t.Fatalf("doctor failed: code=%d raw=%s", code, raw)
	}
	if !strings.Contains(raw, "emulator-5554") || !strings.Contains(raw, "cleanup_pending") {
		t.Fatalf("doctor did not report cleanup_pending screen journal: %s", raw)
	}

	// unpark --dry-run MUST be strictly read-only on device: it must NOT kill
	// the orphaned process or remove the jar, and must fail closed with cleanup_pending!
	code, doc, raw = run([]string{"unpark", "emulator-5554", "--dry-run"})
	if code != 5 {
		t.Fatalf("expected exit 5 cleanup_pending on dirty unpark --dry-run, got code=%d raw=%s", code, raw)
	}
	fakeUp.mu.Lock()
	_, procStillDry := fakeUp.procs[4444]
	_, jarStillDry := fakeUp.files[jarPath]
	fakeUp.mu.Unlock()
	if !procStillDry || !jarStillDry {
		t.Fatalf("unpark --dry-run mutated device state! proc=%v jar=%v", procStillDry, jarStillDry)
	}

	// unpark (real) must reconcile and clear the orphaned screen server + jar + journal!
	code, doc, raw = run([]string{"unpark", "emulator-5554"})
	if code != 0 || doc["ok"] != true {
		t.Fatalf("unpark failed: code=%d raw=%s", code, raw)
	}
	data, _ := doc["data"].(map[string]any)
	if data["was_parked"] != true || data["verified_clean"] != true {
		t.Fatalf("unexpected unpark result: %+v", data)
	}
	if recs, _ := store.ReadScreenJournalsForSerial(shortDir, "emulator-5554"); len(recs) != 0 {
		t.Fatalf("screen journal still present after unpark: %+v", recs)
	}
	fakeUp.mu.Lock()
	_, procStill := fakeUp.procs[4444]
	_, jarStill := fakeUp.files[jarPath]
	fakeUp.mu.Unlock()
	if procStill || jarStill {
		t.Fatalf("orphaned screen server/jar still present after unpark (proc=%v jar=%v)", procStill, jarStill)
	}
}

func TestScreenServeLiveAndControlRevoke(t *testing.T) {
	shortDir, err := os.MkdirTemp("/tmp", "ds-serve-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortDir) })

	fakeUp := startCLIFakeScreenUpstream(t, "emulator-5554")
	reg := BuildFor(registry.DefaultProgram)

	pr, pw := io.Pipe()
	var errBuf bytes.Buffer
	serveDone := make(chan int, 1)
	go func() {
		envMap := map[string]string{
			"DEVICE_SLOT_STATE_DIR": shortDir,
			"PATH":                  "/usr/bin:/bin",
		}
		code := Execute(reg, Process{
			Argv0:   "device-slot",
			Args:    []string{"screen", "serve", "--serial", "emulator-5554", "--owner", "serve-test"},
			Getenv:  func(k string) string { return envMap[k] },
			Home:    shortDir,
			Cwd:     shortDir,
			Streams: envelope.Streams{In: bytes.NewReader(nil), Out: pw, Err: &errBuf},
			ADB: fakeADBClient{devices: map[string]adb.DeviceInfo{
				"emulator-5554": {Serial: "emulator-5554", State: "device", Props: map[string]string{"model": "Pixel_Phone"}},
			}},
			IOS:            fakeEmptyIOSClient{},
			Proc:           proc.OS{},
			UpstreamDialer: fakeUp.dialer(),
		})
		_ = pw.Close()
		serveDone <- code
	}()

	var startupDoc struct {
		OK   bool `json:"ok"`
		Data struct {
			Serial  string `json:"serial"`
			LeaseID string `json:"lease_id"`
			Fence   uint64 `json:"fence"`
			Socket  string `json:"socket"`
		} `json:"data"`
	}
	if err := json.NewDecoder(pr).Decode(&startupDoc); err != nil {
		t.Fatalf("decode screen serve startup envelope failed: %v (stderr=%q)", err, errBuf.String())
	}
	if !startupDoc.OK || startupDoc.Data.Socket == "" || startupDoc.Data.LeaseID == "" {
		t.Fatalf("unexpected screen serve startup envelope: %+v", startupDoc)
	}

	// Drive a tap against the live screen serve instance using --serial resolution!
	var tapOut, tapErr bytes.Buffer
	tapCode := Execute(reg, Process{
		Argv0: "device-slot",
		Args:  []string{"screen", "tap", "120", "240", "--serial", "emulator-5554", "--hold-ms", "1"},
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return shortDir
			}
			return ""
		},
		Home:    shortDir,
		Cwd:     shortDir,
		Streams: envelope.Streams{In: bytes.NewReader(nil), Out: &tapOut, Err: &tapErr},
	})
	if tapCode != 0 {
		t.Fatalf("screen tap against live serve failed: code=%d out=%s err=%s", tapCode, tapOut.String(), tapErr.String())
	}

	// Revoke via control socket synchronously (simulating takeover/release).
	if err := adbadapter.RequestControlRevoke(context.Background(), shortDir, startupDoc.Data.LeaseID, startupDoc.Data.Fence, envelope.CodePreempted); err != nil {
		t.Fatalf("RequestControlRevoke failed: %v", err)
	}

	select {
	case code := <-serveDone:
		if code != 0 {
			t.Fatalf("screen serve exited with %d, want 0 (stderr=%q)", code, errBuf.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("screen serve did not exit after control revoke")
	}

	// Verify screen.sock dir, lease, and screen journal were all cleaned up.
	if _, err := os.Stat(startupDoc.Data.Socket); !os.IsNotExist(err) {
		t.Fatalf("screen.sock still exists after teardown: err=%v", err)
	}
	if recs, _ := store.ReadScreenJournalsForSerial(shortDir, "emulator-5554"); len(recs) != 0 {
		t.Fatalf("screen journal still exists after teardown: %+v", recs)
	}
}

type fakeADBClient struct {
	devices map[string]adb.DeviceInfo
}

func (f fakeADBClient) FindBinary(_ func(string) string, _ string) (string, error) {
	return "/fake/adb", nil
}
func (f fakeADBClient) Devices(_ context.Context, _, _ string) (map[string]adb.DeviceInfo, error) {
	return f.devices, nil
}
func (f fakeADBClient) QueryEmulatorAVD(_ context.Context, _, _, _ string) string {
	return ""
}

type fakeEmptyIOSClient struct{}

func (fakeEmptyIOSClient) FindXcrun(_ func(string) string) (string, error) {
	return "", ios.ErrXcrunNotFound
}
func (fakeEmptyIOSClient) ListSimulators(_ context.Context, _, _ string) (map[string]ios.SimulatorInfo, error) {
	return nil, nil
}
func (fakeEmptyIOSClient) ListPhysicalDevices(_ context.Context, _ string) (map[string]ios.PhysicalDeviceInfo, error) {
	return nil, nil
}
