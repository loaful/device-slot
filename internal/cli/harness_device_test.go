package cli

// Hermetic network-impairment harness, device half (v0.9.0 spec §13): a fake
// upstream ADB server for one Android phone that runs the scrcpy wrapper
// protocol with deterministic motion (a frame every interval) and an
// input-triggered marker, plus a caller workload shell service. Every
// Caller-originated device write and every device emission is timestamped
// at the sink, so R1 counts post-barrier device writes and deliveries
// directly instead of trusting guard counters (spec §10.4).

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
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
// "HXMK" + tap id (uint64, 0 = none) + emission unix-nano (int64).
var hxMarkerMagic = []byte("HXMK")

const (
	hxStreamService = "shell:hxstream"  // caller workload: stamped lines down, bytes up
	hxSinkService   = "shell:hxsink:"   // bulk upload benchmark (byte count suffix)
	hxSourceService = "shell:hxsource:" // bulk download benchmark (byte count suffix)
	hxLineMagic     = "HXST "
)

type hxDevice struct {
	t      *testing.T
	ln     net.Listener
	serial string

	frameInterval time.Duration
	gopFrames     int

	mu       sync.Mutex
	files    map[string][]byte
	procs    map[int]string
	nextPID  int
	accepts  map[string]int
	secondCh map[string]chan struct{}
	resetCh  map[string]chan struct{}

	pendingTap atomic.Uint64 // tap id to stamp on the next emitted frame

	// Sinks (unix-nano timestamps). Caller-originated device writes are
	// control-socket input events and hxstream stdin bytes; caller admissions
	// are hxstream opens. Device emissions are frames and hxstream lines.
	sinkMu        sync.Mutex
	inputWritesNS []int64
	streamRxNS    []int64
	streamOpensNS []int64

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
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.wg.Add(1)
			go func(nc net.Conn) {
				defer d.wg.Done()
				defer nc.Close()
				d.handle(nc)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		d.wg.Wait()
	})
	return d
}

func (d *hxDevice) port() string {
	_, p, _ := net.SplitHostPort(d.ln.Addr().String())
	return p
}

func (d *hxDevice) record(dst *[]int64, ts int64) {
	d.sinkMu.Lock()
	*dst = append(*dst, ts)
	d.sinkMu.Unlock()
}

// sinkCountsAfter returns Caller-originated device writes and admissions that
// landed strictly after ns.
func (d *hxDevice) sinkCountsAfter(ns int64) (inputs, streamBytes, opens int) {
	d.sinkMu.Lock()
	defer d.sinkMu.Unlock()
	for _, v := range d.inputWritesNS {
		if v > ns {
			inputs++
		}
	}
	for _, v := range d.streamRxNS {
		if v > ns {
			streamBytes++
		}
	}
	for _, v := range d.streamOpensNS {
		if v > ns {
			opens++
		}
	}
	return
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
			d.record(&d.streamOpensNS, time.Now().UnixNano())
			_ = adbproto.WriteOKAY(conn)
			d.serveStream(conn)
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
			buf := make([]byte, 64*1024)
			for n > 0 {
				k := int64(len(buf))
				if n < k {
					k = n
				}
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

// serveStream emits a stamped line every 5 ms and timestamps every byte the
// Caller writes, until either side closes.
func (d *hxDevice) serveStream(conn net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				now := time.Now().UnixNano()
				d.sinkMu.Lock()
				for i := 0; i < n; i++ {
					d.streamRxNS = append(d.streamRxNS, now)
				}
				d.sinkMu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			line := hxLineMagic + strconv.FormatInt(time.Now().UnixNano(), 10) + "\n"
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
	_, _ = conn.Write([]byte{0})
	<-sec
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
			// Trailer: marker magic + pending tap id + emission time.
			var tr [20]byte
			copy(tr[0:4], hxMarkerMagic)
			binary.BigEndian.PutUint64(tr[4:12], d.pendingTap.Swap(0))
			binary.BigEndian.PutUint64(tr[12:20], uint64(time.Now().UnixNano()))
			data = append(append([]byte(nil), data...), tr[:]...)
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
		now := time.Now().UnixNano()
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
				x := binary.BigEndian.Uint32(body[9:13])
				d.pendingTap.Store(uint64(x))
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
			continue // host-internal recovery, not a Caller write
		}
		d.record(&d.inputWritesNS, now)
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

// hxParseMarker extracts (tap id, emission unix-nano) from a fake frame.
func hxParseMarker(annexB []byte) (tap uint64, emitNS int64, ok bool) {
	i := bytes.LastIndex(annexB, hxMarkerMagic)
	if i < 0 || len(annexB)-i < 20 {
		return 0, 0, false
	}
	return binary.BigEndian.Uint64(annexB[i+4 : i+12]), int64(binary.BigEndian.Uint64(annexB[i+12 : i+20])), true
}

var _ = context.Background
