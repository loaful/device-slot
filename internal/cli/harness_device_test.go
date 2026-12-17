package cli

// Hermetic network-impairment harness, device half (v0.9.0 spec §13): a fake
// upstream ADB server for one Android phone that runs the scrcpy wrapper
// protocol with deterministic motion (a frame every interval) and an
// input-triggered marker, plus Caller workload services (a persistent
// stamped stream, a short admission probe, and bulk sink/source).
//
// Device writes, admissions, and payload acceptance are measured at the
// Host's final device sink, not at the device: hxSinkDialer wraps every
// upstream connection the Host bridge dials and stamps each Host Write
// (entry and return) and each Host Read on the shared monotonic clock
// (hxNow), classified by the service the connection was opened for
// (spec §10.4: each sink instrumented on its own, guard counters alone do
// not count). During an Owner Stop the wrapper also
//   - holds every device payload chunk the Host reads from a persistent
//     stream between the click and the Stop acknowledgement, and releases it
//     to the Host only after the acknowledgement (a controlled pre-Stop
//     payload witness: delivering any held record proves the Host still
//     forwarded after it reported access revoked), and
//   - slows every Caller payload write to the device, so a writer the
//     barrier did not join finishes after the acknowledgement.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/screen"
)

// hxMarkerMagic tags the trailer appended to every fake video frame:
// "HXMK" + tap id (uint64, 0 = none) + emission hxNow (int64).
var hxMarkerMagic = []byte("HXMK")

const (
	hxStreamService = "shell:hxstream"  // persistent stream: stamped lines down, bytes up
	hxPingService   = "shell:hxping"    // admission probe: one reply, then close
	hxSinkService   = "shell:hxsink:"   // bulk upload (byte count suffix)
	hxSourceService = "shell:hxsource:" // bulk download (byte count suffix)
	hxLineMagic     = "HXST "

	// hxPayloadPad pads every payload record above hxPayloadDatagramMin so
	// payload is distinguishable from control traffic at the egress meters.
	hxPayloadPad = 1200
)

type hxDevice struct {
	t      *testing.T
	ln     net.Listener
	serial string

	frameInterval time.Duration
	gopFrames     int
	// idrPad and deltaPad, when > 0, replace hxPayloadPad for keyframes
	// and delta frames (set before the first scrcpy connection).
	idrPad, deltaPad int

	mu       sync.Mutex
	files    map[string][]byte
	procs    map[int]string
	nextPID  int
	accepts  map[string]int
	secondCh map[string]chan struct{}
	resetCh  map[string]chan struct{}
	conns    map[net.Conn]struct{}
	closing  chan struct{}

	// cleanupDelay (ns) delays each screen-cleanup verification reply.
	cleanupDelay atomic.Int64
	// holdDummy, when set, holds the scrcpy video socket's dummy byte until
	// it is closed (a Stop during screen startup); onVideoConnect runs when
	// the video socket connects.
	holdDummy      chan struct{}
	onVideoConnect func()

	// afterAccept, when set (tests of the device itself), runs between
	// Accept and registration.
	afterAccept atomic.Pointer[func()]

	pendingTap atomic.Uint64 // tap id to stamp on the next emitted frame
	// tapInjected maps a tap id to when the device injected it (hxNow):
	// the tap is visible on every frame emitted after that, so a dropped
	// marker frame never hides it.
	tapInjected sync.Map

	framesEmitted atomic.Int64
	linesEmitted  atomic.Int64

	wg sync.WaitGroup
}

func startHXDevice(t *testing.T, serial string, frameInterval time.Duration) *hxDevice {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &hxDevice{
		t:             t,
		ln:            ln,
		serial:        serial,
		frameInterval: frameInterval,
		gopFrames:     60,
		files:         map[string][]byte{},
		procs:         map[int]string{},
		nextPID:       4000,
		accepts:       map[string]int{},
		secondCh:      map[string]chan struct{}{},
		resetCh:       map[string]chan struct{}{},
		conns:         map[net.Conn]struct{}{},
		closing:       make(chan struct{}),
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if fn := d.afterAccept.Load(); fn != nil {
				(*fn)()
			}
			// Register under the shutdown lock: a connection accepted after
			// shutdown took its snapshot is closed here, never left blocked.
			d.mu.Lock()
			select {
			case <-d.closing:
				d.mu.Unlock()
				_ = c.Close()
				continue
			default:
			}
			d.conns[c] = struct{}{}
			d.wg.Add(1)
			d.mu.Unlock()
			go func(nc net.Conn) {
				defer d.wg.Done()
				defer func() {
					d.mu.Lock()
					delete(d.conns, nc)
					d.mu.Unlock()
					_ = nc.Close()
				}()
				d.handle(nc)
			}(c)
		}
	}()
	t.Cleanup(d.shutdown)
	return d
}

// shutdown stops accepting, wakes every blocked handler, closes every
// accepted connection, and joins all handlers, so a run cut mid-setup (for
// example a Stop between the screen video and control sockets) can never
// hang test cleanup.
func (d *hxDevice) shutdown() {
	_ = d.ln.Close()
	d.mu.Lock()
	select {
	case <-d.closing:
	default:
		close(d.closing)
	}
	for c := range d.conns {
		_ = c.Close()
	}
	d.mu.Unlock()
	d.wg.Wait()
}

func (d *hxDevice) addr() string { return d.ln.Addr().String() }

func (d *hxDevice) port() string {
	_, p, _ := net.SplitHostPort(d.ln.Addr().String())
	return p
}

func (d *hxDevice) handle(conn net.Conn) {
	selected := false
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if !selected {
			switch req {
			case "host-serial:" + d.serial + ":get-state":
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			case "host-serial:" + d.serial + ":features":
				_ = adbproto.WriteOKAYData(conn, "cmd,shell_v2")
				return
			case "host:tport:serial:" + d.serial:
				_ = adbproto.WriteOKAYTransport(conn, 1)
				selected = true
				continue
			}
			_ = adbproto.WriteFAIL(conn, "bad host req")
			return
		}
		switch {
		case req == "reverse:list-forward":
			_ = adbproto.WriteOKAYData(conn, "")
			return
		case req == "sync:":
			d.handleSync(conn)
			return
		case req == hxStreamService:
			_ = adbproto.WriteOKAY(conn)
			d.serveStream(conn)
			return
		case req == hxPingService:
			_ = adbproto.WriteOKAY(conn)
			_, _ = io.WriteString(conn, "pong\n")
			return
		case strings.HasPrefix(req, hxSinkService):
			// Bulk upload: read exactly N bytes, then answer "ok\n".
			n, _ := strconv.ParseInt(strings.TrimPrefix(req, hxSinkService), 10, 64)
			_ = adbproto.WriteOKAY(conn)
			if _, err := io.CopyN(io.Discard, conn, n); err == nil {
				_, _ = io.WriteString(conn, "ok\n")
			}
			return
		case strings.HasPrefix(req, hxSourceService):
			// Bulk download: write exactly N bytes, then close.
			n, _ := strconv.ParseInt(strings.TrimPrefix(req, hxSourceService), 10, 64)
			_ = adbproto.WriteOKAY(conn)
			buf := bytes.Repeat([]byte{0xAB}, 64*1024)
			for n > 0 {
				k := min(int64(len(buf)), n)
				if _, err := conn.Write(buf[:k]); err != nil {
					return
				}
				n -= k
			}
			return
		case strings.HasPrefix(req, "shell:"):
			d.handleShell(conn, strings.TrimPrefix(req, "shell:"))
			return
		case strings.HasPrefix(req, "localabstract:scrcpy_"):
			d.handleScrcpy(conn, strings.TrimPrefix(req, "localabstract:scrcpy_"))
			return
		default:
			_ = adbproto.WriteFAIL(conn, "unsupported")
			return
		}
	}
}

// serveStream emits a stamped, padded line every 5 ms and discards what the
// Caller writes, until either side closes.
func (d *hxDevice) serveStream(conn net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, conn)
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	pad := strings.Repeat("p", hxPayloadPad)
	for {
		select {
		case <-done:
			return
		case <-d.closing:
			return
		case <-tick.C:
			line := hxLineMagic + strconv.FormatInt(hxNow(), 10) + " " + pad + "\n"
			if _, err := io.WriteString(conn, line); err != nil {
				return
			}
			d.linesEmitted.Add(1)
		}
	}
}

func (d *hxDevice) handleShell(conn net.Conn, cmd string) {
	_ = adbproto.WriteOKAY(conn)
	if strings.Contains(cmd, "DS_SCREEN_CLEAN=1") {
		if delay := time.Duration(d.cleanupDelay.Load()); delay > 0 {
			select {
			case <-time.After(delay):
			case <-d.closing:
			}
		}
		jm := cliReJar.FindStringSubmatch(cmd)
		scid, okS := cliExtractScid(cmd)
		if len(jm) != 2 || !okS {
			return
		}
		mutating := strings.Contains(cmd, "kill -TERM") || strings.Contains(cmd, "rm -f")
		d.mu.Lock()
		if mutating {
			delete(d.files, jm[1])
			for pid, cl := range d.procs {
				if strings.Contains(cl, "scid="+scid) {
					delete(d.procs, pid)
				}
			}
		}
		_, jarExists := d.files[jm[1]]
		procFound := false
		for _, cl := range d.procs {
			if strings.Contains(cl, "scid="+scid) {
				procFound = true
			}
		}
		d.mu.Unlock()
		if !jarExists && !procFound {
			_, _ = conn.Write([]byte("DS_SCREEN_CLEAN=1\n"))
		} else {
			_, _ = conn.Write([]byte("DS_SCREEN_DIRTY=still_present\n"))
		}
		return
	}
	if strings.Contains(cmd, "com.genymobile.scrcpy.Server") {
		jm := cliReJar.FindStringSubmatch(cmd)
		scid, okS := cliExtractScid(cmd)
		if len(jm) != 2 || !okS {
			return
		}
		d.mu.Lock()
		d.nextPID++
		pid := d.nextPID
		d.procs[pid] = "app_process / com.genymobile.scrcpy.Server scid=" + scid
		d.secondCh[scid] = make(chan struct{})
		d.resetCh[scid] = make(chan struct{}, 8)
		d.mu.Unlock()
		_, _ = fmt.Fprintf(conn, "DS_SCREEN_PID=%d\n", pid)
		_, _ = io.Copy(io.Discard, conn)
		d.mu.Lock()
		delete(d.procs, pid)
		delete(d.files, jm[1])
		d.mu.Unlock()
		return
	}
	// Any other shell command: echo it back once.
	_, _ = io.WriteString(conn, cmd+"\n")
}

func (d *hxDevice) handleScrcpy(conn net.Conn, scid string) {
	d.mu.Lock()
	d.accepts[scid]++
	acc := d.accepts[scid]
	sec := d.secondCh[scid]
	rst := d.resetCh[scid]
	d.mu.Unlock()
	if sec == nil || acc > 2 {
		_ = adbproto.WriteFAIL(conn, "refused")
		return
	}
	_ = adbproto.WriteOKAY(conn)
	if acc == 1 {
		d.serveVideo(conn, sec, rst)
		return
	}
	close(sec)
	d.serveControl(conn, rst)
}

func (d *hxDevice) serveVideo(conn net.Conn, sec <-chan struct{}, rst <-chan struct{}) {
	if d.onVideoConnect != nil {
		d.onVideoConnect()
	}
	if d.holdDummy != nil {
		select {
		case <-d.holdDummy:
		case <-d.closing:
			return
		}
	}
	_, _ = conn.Write([]byte{0})
	select {
	case <-sec:
	case <-d.closing:
		return
	}
	var name [64]byte
	copy(name[:], "HX_Fake_Phone")
	_, _ = conn.Write(name[:])
	var codec [4]byte
	binary.BigEndian.PutUint32(codec[:], screen.ScrcpyCodecIDH264)
	_, _ = conn.Write(codec[:])
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(screen.ScrcpyPacketFlagSession>>32))
	binary.BigEndian.PutUint32(hdr[4:8], 1080)
	binary.BigEndian.PutUint32(hdr[8:12], 2400)
	if _, err := conn.Write(hdr[:]); err != nil {
		return
	}
	cfgB, _ := hex.DecodeString(cliTestH264ConfigHex)
	idrB, _ := hex.DecodeString(cliTestH264IDRHex)
	deltaB, _ := hex.DecodeString(cliTestH264DeltaHex)
	padFor := func(n int) []byte {
		if n <= 0 {
			n = hxPayloadPad
		}
		return bytes.Repeat([]byte{0xAA}, n)
	}
	keyPad, deltaPad := padFor(d.idrPad), padFor(d.deltaPad)

	var pts uint64
	writePkt := func(cfg, key bool, data []byte) error {
		var ph [12]byte
		var pf uint64
		if cfg {
			pf = screen.ScrcpyPacketFlagConfig
		} else {
			pts += uint64(d.frameInterval / time.Microsecond)
			pf = pts
			if key {
				pf |= screen.ScrcpyPacketFlagKeyFrame
			}
			// Padding, then trailer: marker magic + pending tap id + emission time.
			var tr [20]byte
			copy(tr[0:4], hxMarkerMagic)
			binary.BigEndian.PutUint64(tr[4:12], d.pendingTap.Swap(0))
			binary.BigEndian.PutUint64(tr[12:20], uint64(hxNow()))
			pad := deltaPad
			if key {
				pad = keyPad
			}
			data = append(append(append([]byte(nil), data...), pad...), tr[:]...)
			d.framesEmitted.Add(1)
		}
		binary.BigEndian.PutUint64(ph[0:8], pf)
		binary.BigEndian.PutUint32(ph[8:12], uint32(len(data)))
		_, err := conn.Write(append(ph[:], data...))
		return err
	}
	if writePkt(true, false, cfgB) != nil || writePkt(false, true, idrB) != nil {
		return
	}
	tick := time.NewTicker(d.frameInterval)
	defer tick.Stop()
	n := 0
	for {
		select {
		case <-d.closing:
			return
		case _, ok := <-rst:
			if !ok {
				return
			}
			if writePkt(true, false, cfgB) != nil || writePkt(false, true, idrB) != nil {
				return
			}
			n = 0
		case <-tick.C:
			n++
			key := d.gopFrames > 0 && n%d.gopFrames == 0
			payload := deltaB
			if key {
				payload = idrB
			}
			if writePkt(false, key, payload) != nil {
				return
			}
		}
	}
}

func (d *hxDevice) serveControl(conn net.Conn, rst chan struct{}) {
	defer close(rst)
	var typ [1]byte
	for {
		if _, err := io.ReadFull(conn, typ[:]); err != nil {
			return
		}
		switch typ[0] {
		case screen.ScrcpyTypeInjectKeycode:
			_, _ = io.ReadFull(conn, make([]byte, 13))
		case screen.ScrcpyTypeInjectText:
			var lb [4]byte
			_, _ = io.ReadFull(conn, lb[:])
			_, _ = io.ReadFull(conn, make([]byte, binary.BigEndian.Uint32(lb[:])))
		case screen.ScrcpyTypeInjectTouchEvent:
			body := make([]byte, 31)
			_, _ = io.ReadFull(conn, body)
			// body[0] = action (0 = DOWN); x at body[9:13] carries the tap id.
			if body[0] == 0 {
				id := uint64(binary.BigEndian.Uint32(body[9:13]))
				d.tapInjected.Store(id, hxNow())
				d.pendingTap.Store(id)
			}
		case screen.ScrcpyTypeInjectScrollEvent:
			_, _ = io.ReadFull(conn, make([]byte, 20))
		case screen.ScrcpyTypeBackOrScreenOn:
			_, _ = io.ReadFull(conn, make([]byte, 1))
		case screen.ScrcpyTypeResetVideo:
			select {
			case rst <- struct{}{}:
			default:
			}
		}
	}
}

func (d *hxDevice) handleSync(conn net.Conn) {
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
				if _, err := io.ReadFull(conn, pkt[:]); err != nil {
					return
				}
				if string(pkt[:4]) == "DATA" {
					chunk := make([]byte, binary.LittleEndian.Uint32(pkt[4:]))
					_, _ = io.ReadFull(conn, chunk)
					buf.Write(chunk)
					continue
				}
				d.mu.Lock()
				d.files[p] = buf.Bytes()
				d.mu.Unlock()
				_, _ = conn.Write([]byte("OKAY\x00\x00\x00\x00"))
				break
			}
		case "RECV":
			pb := make([]byte, arg)
			_, _ = io.ReadFull(conn, pb)
			d.mu.Lock()
			data := d.files[string(pb)]
			d.mu.Unlock()
			for off := 0; off < len(data); off += 64 * 1024 {
				end := min(off+64*1024, len(data))
				var dh [8]byte
				copy(dh[:4], "DATA")
				binary.LittleEndian.PutUint32(dh[4:], uint32(end-off))
				_, _ = conn.Write(dh[:])
				_, _ = conn.Write(data[off:end])
			}
			_, _ = conn.Write([]byte("DONE\x00\x00\x00\x00"))
		default:
			return
		}
	}
}

// hxParseMarker extracts (tap id, emission hxNow) from a fake frame.
func hxParseMarker(annexB []byte) (tap uint64, emitNS int64, ok bool) {
	i := bytes.LastIndex(annexB, hxMarkerMagic)
	if i < 0 || len(annexB)-i < 20 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint64(annexB[i+4 : i+12]), int64(binary.BigEndian.Uint64(annexB[i+12 : i+20])), true
}

// --- Host-side device sink instrumentation ---

// hxSinkKind classifies an upstream connection by the service it was opened
// for. Caller kinds carry what the Caller drives; host kinds are the Host's
// own device housekeeping (screen server start and cleanup, jar push,
// reverse list), which spec §10.3 allows after the barrier.
type hxSinkKind string

const (
	hxSinkCallerStream hxSinkKind = "hxstream"
	hxSinkCallerPing   hxSinkKind = "hxping"
	hxSinkCallerBulk   hxSinkKind = "hxsink"
	hxSinkCallerSource hxSinkKind = "hxsource"
	hxSinkCallerScreen hxSinkKind = "scrcpy" // screen video/control sockets
	hxSinkHousekeeping hxSinkKind = "host"
	hxSinkUnclassified hxSinkKind = ""

	// hxSlowSinkWrite is how long one Caller payload write to the device
	// takes while a Stop is in flight (a slow device holding the Host writer).
	hxSlowSinkWrite = 10 * time.Millisecond
)

func (k hxSinkKind) caller() bool {
	switch k {
	case hxSinkCallerStream, hxSinkCallerPing, hxSinkCallerBulk, hxSinkCallerSource, hxSinkCallerScreen:
		return true
	}
	return false
}

func hxClassifyService(svc string) hxSinkKind {
	switch {
	case svc == hxStreamService:
		return hxSinkCallerStream
	case svc == hxPingService:
		return hxSinkCallerPing
	case strings.HasPrefix(svc, hxSinkService):
		return hxSinkCallerBulk
	case strings.HasPrefix(svc, hxSourceService):
		return hxSinkCallerSource
	case strings.HasPrefix(svc, "localabstract:scrcpy_"):
		return hxSinkCallerScreen
	default:
		return hxSinkHousekeeping
	}
}

// hxSinkEvent is one Host Write or Read on an upstream device connection.
type hxSinkEvent struct {
	kind      hxSinkKind
	read      bool  // a Host Read that returned device payload (acceptance)
	admission bool  // the Write carried the service request (a new admission)
	startNS   int64 // hxNow at entry
	endNS     int64 // hxNow at return
	n         int
	ok        bool
}

// hxSinkLog collects the Host's device sink events for one run and runs the
// Stop-window witness.
type hxSinkLog struct {
	mu     sync.Mutex
	events []hxSinkEvent

	// Stop window: from the click until the Stop acknowledgement.
	stopMu     sync.Mutex
	stopping   bool
	release    chan struct{} // closed at the acknowledgement
	heldStamps map[int64]bool
	heldChunks int

	// dialHold, when armed, blocks every new Host upstream dial until it is
	// closed; dialEntered receives once per held dial.
	dialHold    atomic.Pointer[chan struct{}]
	dialEntered chan struct{}
}

func newHXSinkLog() *hxSinkLog {
	return &hxSinkLog{release: make(chan struct{}), heldStamps: map[int64]bool{}, dialEntered: make(chan struct{}, 16)}
}

// beginStop opens the Stop window (at the click).
func (l *hxSinkLog) beginStop() {
	l.stopMu.Lock()
	l.stopping = true
	l.stopMu.Unlock()
}

// endStop closes the Stop window (at the acknowledgement) and releases every
// held chunk to the Host.
func (l *hxSinkLog) endStop() {
	l.stopMu.Lock()
	defer l.stopMu.Unlock()
	if l.stopping {
		l.stopping = false
		close(l.release)
	}
}

func (l *hxSinkLog) inStop() bool {
	l.stopMu.Lock()
	defer l.stopMu.Unlock()
	return l.stopping
}

var hxLineStampRe = regexp.MustCompile(`HXST (\d+) `)

// hold records the stamps inside a held chunk.
func (l *hxSinkLog) hold(b []byte) {
	l.stopMu.Lock()
	defer l.stopMu.Unlock()
	l.heldChunks++
	for _, m := range hxLineStampRe.FindAllSubmatch(b, -1) {
		if ns, err := strconv.ParseInt(string(m[1]), 10, 64); err == nil {
			l.heldStamps[ns] = true
		}
	}
}

// held reports how many chunks the Stop window held, and whether a stamp was
// inside one of them.
func (l *hxSinkLog) heldInfo() (chunks int, stamps map[int64]bool) {
	l.stopMu.Lock()
	defer l.stopMu.Unlock()
	out := make(map[int64]bool, len(l.heldStamps))
	for k := range l.heldStamps {
		out[k] = true
	}
	return l.heldChunks, out
}

func (l *hxSinkLog) add(e hxSinkEvent) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.mu.Unlock()
}

// hxSinkCounts summarizes Caller-kind device sink events against a barrier.
// An event is after the barrier when it started after it, or when it
// returned successfully with bytes after it (a writer or reader the barrier
// did not join).
type hxSinkCounts struct {
	AdmissionsBefore, AdmissionsAfter int
	WritesBefore, WritesAfter         int
	ReadsBefore, ReadsAfter           int
	PingsBefore                       int
	ByKindAfter                       map[hxSinkKind]int
}

func (l *hxSinkLog) counts(barrier int64) hxSinkCounts {
	l.mu.Lock()
	defer l.mu.Unlock()
	c := hxSinkCounts{ByKindAfter: map[hxSinkKind]int{}}
	for _, e := range l.events {
		if !e.kind.caller() {
			continue
		}
		after := e.startNS > barrier || (e.ok && e.n > 0 && e.endNS > barrier)
		if after {
			c.ByKindAfter[e.kind]++
		}
		switch {
		case e.admission && after:
			c.AdmissionsAfter++
		case e.admission:
			c.AdmissionsBefore++
			if e.kind == hxSinkCallerPing {
				c.PingsBefore++
			}
		case e.read && after:
			c.ReadsAfter++
		case e.read:
			c.ReadsBefore++
		case after:
			c.WritesAfter++
		default:
			c.WritesBefore++
		}
	}
	return c
}

// hxSinkDialer returns an UpstreamDialer for the Host bridge that dials the
// fake device and instruments every connection.
func hxSinkDialer(addr string, log *hxSinkLog) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		if hold := log.dialHold.Load(); hold != nil {
			select {
			case log.dialEntered <- struct{}{}:
			default:
			}
			select {
			case <-*hold:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp4", addr)
		if err != nil {
			return nil, err
		}
		return &hxSinkConn{Conn: c, log: log, closed: make(chan struct{})}, nil
	}
}

// hxSinkConn parses the smart-socket requests the Host writes (transport
// selection, then the service) and records every Write and Read after the
// service is known.
type hxSinkConn struct {
	net.Conn
	log *hxSinkLog

	mu   sync.Mutex
	pend []byte
	kind hxSinkKind

	closeOnce sync.Once
	closed    chan struct{}
}

func (c *hxSinkConn) currentKind() hxSinkKind {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kind
}

func (c *hxSinkConn) Write(p []byte) (int, error) {
	start := hxNow()
	c.mu.Lock()
	admission := false
	if c.kind == hxSinkUnclassified {
		c.pend = append(c.pend, p...)
		for len(c.pend) >= 4 {
			n, err := strconv.ParseUint(string(c.pend[:4]), 16, 16)
			if err != nil || len(c.pend) < 4+int(n) {
				break
			}
			req := string(c.pend[4 : 4+n])
			c.pend = c.pend[4+n:]
			if !strings.HasPrefix(req, "host:") && !strings.HasPrefix(req, "host-serial:") {
				c.kind = hxClassifyService(req)
				admission = true
				break
			}
		}
	}
	kind := c.kind
	c.mu.Unlock()
	// The Host's own scrcpy ResetVideo is housekeeping, not Caller input.
	if kind == hxSinkCallerScreen && len(p) == 1 && p[0] == screen.ScrcpyTypeResetVideo {
		kind = hxSinkHousekeeping
	}
	if kind.caller() && !admission && c.log.inStop() {
		time.Sleep(hxSlowSinkWrite)
	}
	n, err := c.Conn.Write(p)
	if kind != hxSinkUnclassified {
		c.log.add(hxSinkEvent{kind: kind, admission: admission, startNS: start, endNS: hxNow(), n: n, ok: err == nil})
	}
	return n, err
}

func (c *hxSinkConn) Read(p []byte) (int, error) {
	start := hxNow()
	n, err := c.Conn.Read(p)
	kind := c.currentKind()
	if n > 0 && kind == hxSinkCallerStream && c.log.inStop() {
		// Controlled witness: device payload emitted before the Stop is
		// handed to the Host only after the acknowledgement, unless the Host
		// closes this connection first.
		c.log.hold(p[:n])
		select {
		case <-c.log.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	if n > 0 && kind.caller() {
		c.log.add(hxSinkEvent{kind: kind, read: true, startNS: start, endNS: hxNow(), n: n, ok: true})
	}
	return n, err
}

func (c *hxSinkConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// CloseWrite forwards the half-close the bridge's fenced streams rely on.
func (c *hxSinkConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// hxScanLines reads stamped hxstream lines from r until EOF.
func hxScanLines(r io.Reader, onLine func(emitNS int64)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 64*1024)
	for sc.Scan() {
		v, ok := strings.CutPrefix(sc.Text(), hxLineMagic)
		if !ok {
			continue
		}
		stamp, _, _ := strings.Cut(v, " ")
		if ns, err := strconv.ParseInt(stamp, 10, 64); err == nil {
			onLine(ns)
		}
	}
}

// admissionsOf counts device admissions of kind.
func (l *hxSinkLog) admissionsOf(kind hxSinkKind) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.events {
		if e.admission && e.kind == kind {
			n++
		}
	}
	return n
}

// tapInjectedAt is when the device injected tap id (hxNow), if it did.
func (d *hxDevice) tapInjectedAt(id uint64) (int64, bool) {
	v, ok := d.tapInjected.Load(id)
	if !ok {
		return 0, false
	}
	return v.(int64), true
}
