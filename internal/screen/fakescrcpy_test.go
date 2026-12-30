package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
)

// Real 32x32 H.264 baseline Annex-B NAL units (70 bytes total) decodable by ffmpeg.
var (
	testH264ConfigHex = "000000016742c00ad9096c0440000003004000000a03c489920000000168cb83cb20"
	testH264IDRHex    = "000000016588840cf118a000296b1c0004f6a38000840c9d75e0"
	testH264DeltaHex  = "00000001419a3815e580"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type fakeProc struct {
	pid     int
	cmdline string
	scid    string
	jarPath string
	alive   bool
}

type fakeScrcpyInstance struct {
	scid        string
	jarPath     string
	args        []string
	pid         int
	width       uint32
	height      uint32
	deviceName  string
	dummyByte   byte
	codecID     uint32
	skipSession bool

	mu           sync.Mutex
	acceptCount  int
	videoConn    net.Conn
	controlConn  net.Conn
	wrapperConn  net.Conn
	lastWords    string // under the upstream's mu
	secondReady  chan struct{}
	secondOnce   sync.Once
	ctrlMsgs     [][]byte
	resetCh      chan struct{}
	paceCh       chan struct{} // the continuous interval changed
	closed       bool
	stopCh       chan struct{}
	stopOnce     sync.Once
	autoEmit     bool
	emitDelta    int
	emitInterval time.Duration
}

// fakeKillLatency is how long the device takes from a kill command to the
// server's death.
const fakeKillLatency = 50 * time.Millisecond

func (inst *fakeScrcpyInstance) stop() {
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
			// What already reached the device is handled before the server
			// dies: a kill takes a shell start, the socket read does not.
			_ = cc.SetReadDeadline(time.Now().Add(fakeKillLatency))
			time.AfterFunc(2*fakeKillLatency, func() { _ = cc.Close() })
		}
	})
}

// fakeUpstreamADB speaks the ADB smart-socket protocol on an ephemeral loopback
// TCP port and hosts an in-process fake scrcpy-server v5.0.1 that strictly
// enforces upstream v5 connect order (withholding device meta + codec + session
// meta on #1 until #2 is accepted).
type fakeUpstreamADB struct {
	t      *testing.T
	ln     net.Listener
	serial string

	mu                      sync.Mutex
	files                   map[string][]byte
	pushes                  int      // files pushed
	launched                [][]byte // the jar of every server, as it was at its start
	procs                   map[int]*fakeProc
	nextPID                 int
	instances               map[string]*fakeScrcpyInstance // scidHex -> instance
	lastInst                *fakeScrcpyInstance
	captures                int           // servers that were connected to
	encoders                int           // that run now
	encodersMax             int           // that ran at once
	oneEncoder              bool          // a second one fails at its start
	bindDelay               time.Duration // from a server's launch until it listens
	corruptReadBack         bool
	offline                 bool
	tportFailMsg            string
	syncFailMsg             string
	dropMidSyncAndGoOffline bool
	failShellCleanup        bool
	unlinkJarOnLaunch       bool
	dummyByteOverride       *byte
	codecIDOverride         *uint32
	skipInitialSession      bool
	rejectSecondAccept      bool
	withholdSecondMeta      bool
	initWidth               uint32
	initHeight              uint32
	wmSizeOutput            string
	wmSizeHang              chan struct{} // if non-nil, wm size blocks until closed or conn closes
	deviceName              string
	autoEmitFrames          bool
	emitDeltasPerGOP        int
	continuousInterval      time.Duration
	framePayloadBytes       int
	onControlWrite          func(opcode uint8, raw []byte)
	killedPIDs              []int
	launchGate              chan struct{} // no server starts before it closes
	refuseLaunch            bool          // the device starts no shell for a server
	refused                 int           // how often it did not
	pushGate                chan struct{} // a push gets no further than its first part before it closes
	wg                      sync.WaitGroup
}

func startFakeUpstreamADB(t *testing.T, serial string) *fakeUpstreamADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeUpstreamADB{
		t:                t,
		ln:               ln,
		serial:           serial,
		files:            map[string][]byte{},
		procs:            map[int]*fakeProc{},
		nextPID:          2000,
		instances:        map[string]*fakeScrcpyInstance{},
		initWidth:        1080,
		initHeight:       2400,
		deviceName:       "Fake_Pixel_8",
		autoEmitFrames:   true,
		emitDeltasPerGOP: 1,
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

func (f *fakeUpstreamADB) dialer() adbbridge.UpstreamDialer {
	addr := f.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		f.mu.Lock()
		off := f.offline
		f.mu.Unlock()
		if off {
			return nil, fmt.Errorf("device %s offline (simulated)", f.serial)
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func (f *fakeUpstreamADB) handleConn(conn net.Conn) {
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
				_ = adbproto.WriteOKAYData(conn, "shell_v2,cmd,stat_v2,ls_v2,sendrecv_v2")
				return
			}
			if req == "host:tport:serial:"+f.serial {
				f.mu.Lock()
				off := f.offline
				failMsg := f.tportFailMsg
				f.mu.Unlock()
				if failMsg != "" {
					_ = adbproto.WriteFAIL(conn, failMsg)
					return
				}
				if off {
					_ = adbproto.WriteFAIL(conn, "device offline")
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 11)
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

func (f *fakeUpstreamADB) handleSync(conn net.Conn) {
	f.mu.Lock()
	syncFail := f.syncFailMsg
	dropMid := f.dropMidSyncAndGoOffline
	f.mu.Unlock()
	if syncFail != "" {
		_ = adbproto.WriteFAIL(conn, syncFail)
		return
	}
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
					f.mu.Lock()
					gate := f.pushGate
					if gate != nil {
						f.files[path] = append([]byte(nil), buf.Bytes()...)
					}
					f.mu.Unlock()
					if gate != nil {
						<-gate
					}
					if dropMid {
						f.mu.Lock()
						f.files[path] = append([]byte(nil), buf.Bytes()...)
						f.tportFailMsg = "device offline"
						f.mu.Unlock()
						return
					}
				} else if pcmd == "DONE" {
					f.mu.Lock()
					f.pushes++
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
			corrupt := f.corruptReadBack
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
			out := append([]byte(nil), data...)
			if corrupt && len(out) > 10 {
				out[10] ^= 0xff
			}
			for off := 0; off < len(out); off += 64 * 1024 {
				end := off + 64*1024
				if end > len(out) {
					end = len(out)
				}
				var dh [8]byte
				copy(dh[:4], "DATA")
				binary.LittleEndian.PutUint32(dh[4:], uint32(end-off))
				_, _ = conn.Write(dh[:])
				_, _ = conn.Write(out[off:end])
			}
			var done [8]byte
			copy(done[:4], "DONE")
			_, _ = conn.Write(done[:])
		default:
			return
		}
	}
}

var (
	reJarAssign  = regexp.MustCompile(`JAR='([^']+)'`)
	reScidAssign = regexp.MustCompile(`scid=([0-9a-f]{8})`)
	reScidSplit  = regexp.MustCompile(`SCID='scid=''([0-9a-f]{4})''([0-9a-f]{4})'`)
)

func extractFakeScid(cmd string) (string, bool) {
	if m := reScidAssign.FindStringSubmatch(cmd); len(m) == 2 {
		return m[1], true
	}
	if m := reScidSplit.FindStringSubmatch(cmd); len(m) == 3 {
		return m[1] + m[2], true
	}
	return "", false
}

func (f *fakeUpstreamADB) handleShell(conn net.Conn, cmd string) {
	// 1. Cleanup & verification command
	if strings.Contains(cmd, cleanSentinel) {
		f.mu.Lock()
		fail := f.failShellCleanup
		f.mu.Unlock()
		if fail {
			_ = adbproto.WriteFAIL(conn, "simulated cleanup shell failure")
			return
		}
		_ = adbproto.WriteOKAY(conn)
		out := f.execFakeCleanupCmd(cmd)
		_, _ = conn.Write([]byte(out))
		return
	}

	// 2. Launch wrapper command
	if strings.Contains(cmd, "com.genymobile.scrcpy.Server") {
		f.mu.Lock()
		gate, refuse := f.launchGate, f.refuseLaunch
		if refuse {
			f.refused++
		}
		f.mu.Unlock()
		if refuse {
			_ = adbproto.WriteFAIL(conn, "closed")
			return
		}
		if gate != nil {
			<-gate
		}
		_ = adbproto.WriteOKAY(conn)
		f.runFakeWrapper(conn, cmd)
		return
	}

	// 3. Read-only prop / wm size queries for info/debug/screen tests
	if cmd == "wm size" {
		f.mu.Lock()
		out := f.wmSizeOutput
		hang := f.wmSizeHang
		f.mu.Unlock()
		_ = adbproto.WriteOKAY(conn)
		if hang != nil {
			closed := make(chan struct{})
			go func() {
				var b [1]byte
				_, _ = conn.Read(b[:])
				close(closed)
			}()
			select {
			case <-hang:
			case <-closed:
				return
			}
		}
		if out != "" {
			_, _ = conn.Write([]byte(out))
		}
		return
	}
	if strings.HasPrefix(cmd, "getprop ") {
		_ = adbproto.WriteOKAY(conn)
		_, _ = conn.Write([]byte("FakePropValue\n"))
		return
	}

	// 4. Bulk sink for concurrent bulk-ADB saturation tests
	if cmd == "bulk_sink" {
		_ = adbproto.WriteOKAY(conn)
		_, _ = io.Copy(io.Discard, conn)
		return
	}

	_ = adbproto.WriteOKAY(conn)
	_, _ = conn.Write([]byte("ok\n"))
}

func (f *fakeUpstreamADB) execFakeCleanupCmd(cmd string) string {
	jm := reJarAssign.FindStringSubmatch(cmd)
	scidHex, okScid := extractFakeScid(cmd)
	if len(jm) != 2 || !okScid {
		return "DS_SCREEN_DIRTY=bad_cmd\n"
	}
	jarPath := jm[1]

	f.mu.Lock()
	defer f.mu.Unlock()

	if strings.Contains(cmd, "kill -TERM") {
		// Kill ONLY processes whose cmdline contains BOTH com.genymobile.scrcpy.Server AND scid=<scidHex>.
		// Never kill unrelated processes (even if PID was reused!).
		for pid, p := range f.procs {
			if !p.alive {
				continue
			}
			if strings.Contains(p.cmdline, "com.genymobile.scrcpy.Server") && strings.Contains(p.cmdline, "scid="+scidHex) {
				p.alive = false
				f.killedPIDs = append(f.killedPIDs, pid)
				if inst, ok := f.instances[scidHex]; ok {
					inst.stop()
				}
			}
		}
	}
	if strings.Contains(cmd, "rm -f") {
		delete(f.files, jarPath)
	}

	// Re-verify absence.
	var found []string
	for pid, p := range f.procs {
		if p.alive && strings.Contains(p.cmdline, "com.genymobile.scrcpy.Server") && strings.Contains(p.cmdline, "scid="+scidHex) {
			found = append(found, strconv.Itoa(pid))
		}
	}
	sort.Strings(found)
	jarExists := 0
	if _, ok := f.files[jarPath]; ok && strings.Contains(cmd, "[ -e \"$JAR\" ]") {
		jarExists = 1
	}
	if len(found) == 0 && jarExists == 0 {
		return cleanSentinel + "\n"
	}
	return fmt.Sprintf("%sproc:%s;jar:%d\n", dirtySentinel, strings.Join(found, " "), jarExists)
}

func (f *fakeUpstreamADB) runFakeWrapper(conn net.Conn, cmd string) {
	jm := reJarAssign.FindStringSubmatch(cmd)
	scidHex, okScid := extractFakeScid(cmd)
	if len(jm) != 2 || !okScid {
		return
	}
	jarPath := jm[1]

	// Extract scrcpy server arguments after com.genymobile.scrcpy.Server
	idx := strings.Index(cmd, "com.genymobile.scrcpy.Server ")
	if idx < 0 {
		return
	}
	rest := cmd[idx+len("com.genymobile.scrcpy.Server "):]
	if cut := strings.Index(rest, " </dev/null"); cut >= 0 {
		rest = rest[:cut]
	}
	args := strings.Fields(rest)
	// Upstream Options.java enforces exact version "5.0.1".
	if len(args) == 0 || args[0] != ScrcpyVersion {
		_, _ = fmt.Fprintf(conn, "ERROR: server version mismatch %v\n", args)
		return
	}

	f.mu.Lock()
	f.nextPID++
	pid := f.nextPID
	cmdline := "app_process / com.genymobile.scrcpy.Server " + strings.Join(args, " ")
	f.procs[pid] = &fakeProc{
		pid:     pid,
		cmdline: cmdline,
		scid:    scidHex,
		jarPath: jarPath,
		alive:   true,
	}
	f.launched = append(f.launched, f.files[jarPath])
	if f.unlinkJarOnLaunch || slices.Contains(args, "cleanup=true") {
		// scrcpy CleanUp.unlinkSelf() removes the jar right after startup.
		delete(f.files, jarPath)
	}
	dummy := byte(0)
	if f.dummyByteOverride != nil {
		dummy = *f.dummyByteOverride
	}
	codec := ScrcpyCodecIDH264
	if f.codecIDOverride != nil {
		codec = *f.codecIDOverride
	}
	inst := &fakeScrcpyInstance{
		scid:        scidHex,
		jarPath:     jarPath,
		args:        args,
		pid:         pid,
		wrapperConn: conn,
		width:       f.initWidth,
		height:      f.initHeight,
		deviceName:  f.deviceName,
		dummyByte:   dummy,
		codecID:     codec,
		skipSession: f.skipInitialSession,
		secondReady: make(chan struct{}),
		resetCh:     make(chan struct{}, 16),
		paceCh:      make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
		autoEmit:    f.autoEmitFrames,
		emitDelta:   f.emitDeltasPerGOP,
	}
	bind := f.bindDelay
	if bind == 0 {
		f.instances[scidHex] = inst
	} else {
		defer time.AfterFunc(bind, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.instances[scidHex] = inst
		}).Stop()
	}
	f.mu.Unlock()

	_, _ = fmt.Fprintf(conn, "DS_SCREEN_PID=%d\n", pid)

	// Block waiting for stdin EOF (simulating `cat >/dev/null`).
	_, _ = io.Copy(io.Discard, conn)

	// On stdin EOF, simulate wrapper's guarded cleanup (verifying exact scid in cmdline!).
	f.mu.Lock()
	if p, ok := f.procs[pid]; ok && p.alive && strings.Contains(p.cmdline, "scid="+scidHex) {
		p.alive = false
		f.killedPIDs = append(f.killedPIDs, pid)
	}
	lastWords := inst.lastWords
	f.mu.Unlock()
	_, _ = io.WriteString(conn, lastWords)
	inst.stop()
}

func (f *fakeUpstreamADB) handleScrcpySocket(conn net.Conn, scidHex string) {
	f.mu.Lock()
	inst, ok := f.instances[scidHex]
	reject2 := f.rejectSecondAccept
	withhold2 := f.withholdSecondMeta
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
	if acc == 2 && reject2 {
		inst.mu.Unlock()
		_ = adbproto.WriteFAIL(conn, "simulated second accept stolen")
		return
	}
	if acc > 2 {
		// With audio=false, upstream DesktopConnection closes listener after accept #2!
		inst.mu.Unlock()
		_ = adbproto.WriteFAIL(conn, "connection refused: scrcpy listener closed after 2 accepts")
		return
	}
	if acc == 1 {
		inst.videoConn = conn
	} else {
		inst.controlConn = conn
	}
	inst.mu.Unlock()
	if acc == 1 {
		f.mu.Lock()
		f.lastInst = inst // one that only waits is no capture yet
		f.captures++
		f.mu.Unlock()
	}

	_ = adbproto.WriteOKAY(conn)

	if acc == 1 {
		// Upstream DesktopConnection.java:68-72: writes ONLY dummy byte on #1
		// BEFORE accepting #2, and withholds device meta + codec + session meta
		// until #2 is accepted!
		if _, err := conn.Write([]byte{inst.dummyByte}); err != nil {
			return
		}
		select {
		case <-inst.secondReady:
		case <-inst.stopCh:
			return
		}
		if withhold2 {
			<-inst.stopCh
			return
		}
		f.serveFakeVideo(inst, conn)
		return
	}

	// Accept #2: unblock #1's device meta + codec + session meta!
	inst.secondOnce.Do(func() { close(inst.secondReady) })
	f.serveFakeControl(inst, conn)
}

func (f *fakeUpstreamADB) serveFakeVideo(inst *fakeScrcpyInstance, conn net.Conn) {
	// 1. 64-byte device meta
	var nameBuf [ScrcpyDeviceNameFieldLen]byte
	copy(nameBuf[:], inst.deviceName)
	if _, err := conn.Write(nameBuf[:]); err != nil {
		return
	}
	// 2. 4-byte video codec ID
	var codecBuf [4]byte
	binary.BigEndian.PutUint32(codecBuf[:], inst.codecID)
	if _, err := conn.Write(codecBuf[:]); err != nil {
		return
	}
	if inst.codecID != ScrcpyCodecIDH264 {
		return
	}
	if inst.skipSession {
		// Write a non-session packet directly to prove startup validation rejects it.
		_ = writeFakeScrcpyPacket(conn, true, false, 0, mustHex(f.t, testH264ConfigHex))
		return
	}
	// 3. Initial 12-byte session meta
	if err := writeFakeScrcpySessionMeta(conn, inst.width, inst.height, false); err != nil {
		return
	}

	f.mu.Lock()
	f.encoders++
	f.encodersMax = max(f.encodersMax, f.encoders)
	refused := f.oneEncoder && f.encoders > 1
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.encoders--
		f.mu.Unlock()
	}()
	if refused {
		return
	}

	cfgBytes := mustHex(f.t, testH264ConfigHex)
	idrBytes := mustHex(f.t, testH264IDRHex)
	deltaBytes := mustHex(f.t, testH264DeltaHex)
	f.mu.Lock()
	contInt := f.continuousInterval
	padBytes := f.framePayloadBytes
	f.mu.Unlock()
	if padBytes > len(deltaBytes) {
		padded := make([]byte, padBytes)
		copy(padded, deltaBytes)
		deltaBytes = padded
	}
	if padBytes > len(idrBytes) {
		padded := make([]byte, padBytes)
		copy(padded, idrBytes)
		idrBytes = padded
	}
	var pts uint64 = 1000

	emitGOP := func() error {
		if err := writeFakeScrcpyPacket(conn, true, false, 0, cfgBytes); err != nil {
			return err
		}
		if err := writeFakeScrcpyPacket(conn, false, true, pts, idrBytes); err != nil {
			return err
		}
		pts += 16666
		for i := 0; i < inst.emitDelta; i++ {
			if err := writeFakeScrcpyPacket(conn, false, false, pts, deltaBytes); err != nil {
				return err
			}
			pts += 16666
		}
		return nil
	}

	if inst.autoEmit {
		if err := emitGOP(); err != nil {
			return
		}
	}

	var ticker *time.Ticker
	var tickCh <-chan time.Time
	if contInt > 0 {
		ticker = time.NewTicker(contInt)
		defer ticker.Stop()
		tickCh = ticker.C
	}
	deltaSinceIDR := 0
	for {
		select {
		case <-inst.stopCh:
			return
		case <-inst.paceCh:
			f.mu.Lock()
			contInt = f.continuousInterval
			f.mu.Unlock()
			if ticker != nil {
				ticker.Stop()
			}
			ticker = time.NewTicker(contInt)
			defer ticker.Stop()
			tickCh = ticker.C
		case <-tickCh:
			deltaSinceIDR++
			isKey := deltaSinceIDR%80 == 0 // IDR every 4s at 20fps
			payload := deltaBytes
			if isKey {
				payload = idrBytes
			}
			if err := writeFakeScrcpyPacket(conn, false, isKey, pts, payload); err != nil {
				return
			}
			pts += uint64(contInt.Microseconds())
		case <-inst.resetCh:
			inst.mu.Lock()
			w, h := inst.width, inst.height
			inst.mu.Unlock()
			if err := writeFakeScrcpySessionMeta(conn, w, h, false); err != nil {
				return
			}
			if err := emitGOP(); err != nil {
				return
			}
			deltaSinceIDR = 0
		}
	}
}

func (f *fakeUpstreamADB) serveFakeControl(inst *fakeScrcpyInstance, conn net.Conn) {
	var typ [1]byte
	for {
		if _, err := io.ReadFull(conn, typ[:]); err != nil {
			return
		}
		op := typ[0]
		var body []byte
		switch op {
		case ScrcpyTypeInjectKeycode:
			body = make([]byte, 13)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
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
			body = append(lb[:], txt...)
		case ScrcpyTypeInjectTouchEvent:
			body = make([]byte, 31)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
		case ScrcpyTypeInjectScrollEvent:
			body = make([]byte, 20)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
		case ScrcpyTypeBackOrScreenOn:
			body = make([]byte, 1)
			if _, err := io.ReadFull(conn, body); err != nil {
				return
			}
		case ScrcpyTypeResetVideo:
			select {
			case inst.resetCh <- struct{}{}:
			default:
			}
		default:
			// Unexpected disallowed opcode! Record and return.
		}
		raw := append([]byte{op}, body...)
		inst.mu.Lock()
		inst.ctrlMsgs = append(inst.ctrlMsgs, raw)
		inst.mu.Unlock()

		f.mu.Lock()
		cb := f.onControlWrite
		f.mu.Unlock()
		if cb != nil {
			cb(op, raw)
		}
	}
}

func writeFakeScrcpySessionMeta(w io.Writer, width, height uint32, isClientResize bool) error {
	var hdr [12]byte
	flags := uint32(ScrcpyPacketFlagSession >> 32)
	if isClientResize {
		flags |= 1
	}
	binary.BigEndian.PutUint32(hdr[0:4], flags)
	binary.BigEndian.PutUint32(hdr[4:8], width)
	binary.BigEndian.PutUint32(hdr[8:12], height)
	_, err := w.Write(hdr[:])
	return err
}

func writeFakeScrcpyPacket(w io.Writer, isConfig, isKey bool, pts uint64, payload []byte) error {
	var hdr [12]byte
	var ptsAndFlags uint64
	if isConfig {
		ptsAndFlags = ScrcpyPacketFlagConfig
	} else {
		ptsAndFlags = pts & ScrcpyPacketPTSMask
		if isKey {
			ptsAndFlags |= ScrcpyPacketFlagKeyFrame
		}
	}
	binary.BigEndian.PutUint64(hdr[0:8], ptsAndFlags)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(payload)))
	buf := make([]byte, 12+len(payload))
	copy(buf[:12], hdr[:])
	copy(buf[12:], payload)
	_, err := w.Write(buf)
	return err
}

func newTestBridge(t *testing.T, fake *fakeUpstreamADB, policy adbproto.Policy, leaseID string, fence uint64) *adbbridge.HostBridge {
	t.Helper()
	b, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     leaseID,
			Slot:        fake.serial,
			Serial:      fake.serial,
			Fence:       fence,
			Profile:     policy.Profile,
			TransportID: 1,
		},
		Policy:             policy,
		DialUpstream:       fake.dialer(),
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}
