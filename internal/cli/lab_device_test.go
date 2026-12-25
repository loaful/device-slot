package cli

// The lab's phone, as the ADB server of the Host's Mac shows it: a screen
// that moves, services that count what reached them, and files whose bytes
// are checked. Everything the Host does to it goes through a log.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/screen"
)

const (
	labSerial = "USB-LAB-1"

	labEchoService = "shell:labecho"  // gives back what it reads
	labLogService  = "shell:lablog"   // a numbered line every 10 ms, like logcat
	labPingService = "shell:labping " // with a number: one answer, then its end

	labFiles = "/lab/" // a pull from here lasts until the test ends it
	labFast  = labFiles + "fast"
)

var labMarker = []byte("LABM") // then the time the frame was made and its padding

type labDevice struct {
	ln         net.Listener
	frameEvery time.Duration
	keyBytes   int
	deltaBytes int
	still      atomic.Bool  // the screen does not move
	pushed     atomic.Int64 // bytes of files under labFiles
	jars       atomic.Int64 // how often the screen's server was pushed
	encoders   atomic.Int64 // how many encoders were started
	encoding   atomic.Int64 // how many run

	// What the encoder of the direct tier makes, when it is more than the
	// relay's.
	highKeyBytes, highDeltaBytes int
	// How long the server takes until it listens, and its encoder from the
	// connection to the first frame.
	launch, encode time.Duration
	oneEncoder     bool                         // a second encoder beside a running one fails
	encoder        labEncoder                   // what its pictures are, instead of the fixed ones above
	dragged        atomic.Bool                  // a touch move came since the last refresh of the screen
	atServer       atomic.Pointer[func(string)] // hears "launch" and "connect"

	// set before the lease begins, for an Owner Stop at a certain moment
	cleanupDelay time.Duration // each verification of the screen's cleanup
	atVideo      func()        // when the Host opened the capture

	mu       sync.Mutex
	files    map[string][]byte
	sums     map[string]string        // of files pushed or being pulled
	stops    map[string]chan struct{} // ends the pull of a file
	procs    map[int]string
	nextPID  int
	accepts  map[string]int
	secondCh map[string]chan struct{}
	resetCh  map[string]chan struct{}
	conns    map[net.Conn]struct{}
	servers  map[string]string // scid -> arguments of a running server
	hangUps  map[string]net.Conn
	taps     map[uint64]int // how often each touch arrived
	pings    map[string]int // and each command
	closing  chan struct{}
	wg       sync.WaitGroup
}

// labEncoder makes the phone's pictures follow what its server was asked for:
// the screen refreshes at 60 Hz, max_fps drops pictures as Android's encoder
// does, and video_bit_rate is spread over what max_fps lets through.
type labEncoder string

const (
	labAlways labEncoder = "always" // everything moves all the time
	labOnDrag labEncoder = "drag"   // the screen moves with the finger alone

	labRefresh = time.Second / 60
)

// labDropper is the frame dropper of Android's encoder: pictures come at the
// asked rate on average, and one that is more than 2 ms early is lost.
type labDropper struct {
	gap  time.Duration
	next time.Time
}

func (f *labDropper) drops(now time.Time) bool {
	const jitter = 2 * time.Millisecond
	if f.next.IsZero() {
		f.next = now.Add(f.gap)
		return false
	}
	if now.Before(f.next.Add(-jitter)) {
		return true
	}
	n := now.Sub(f.next.Add(-jitter)) / f.gap
	f.next = f.next.Add((n + 1) * f.gap)
	return false
}

// labArg is a number among the arguments of the phone's screen server.
func labArg(args, name string) int {
	_, v, _ := strings.Cut(args, " "+name+"=")
	v, _, _ = strings.Cut(v, " ")
	n, _ := strconv.Atoi(strings.Trim(v, "'\";"))
	return n
}

// asked is what the server that makes the picture was asked for.
func (d *labDevice) asked() (enc screen.EncoderOptions) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for scid, args := range d.servers {
		if d.accepts[scid] > 0 {
			enc = screen.EncoderOptions{MaxSize: labArg(args, "max_size"), MaxFPS: labArg(args, "max_fps"), VideoBitRate: labArg(args, "video_bit_rate")}
		}
	}
	return enc
}

func startLabDevice(t testing.TB, d *labDevice) *labDevice {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d.ln, d.nextPID, d.closing = ln, 4000, make(chan struct{})
	d.files, d.sums, d.stops = map[string][]byte{}, map[string]string{}, map[string]chan struct{}{}
	d.procs, d.accepts = map[int]string{}, map[string]int{}
	d.secondCh, d.resetCh = map[string]chan struct{}{}, map[string]chan struct{}{}
	d.servers, d.hangUps = map[string]string{}, map[string]net.Conn{}
	d.conns, d.taps, d.pings = map[net.Conn]struct{}{}, map[uint64]int{}, map[string]int{}
	d.wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			select {
			case <-d.closing:
				_ = c.Close()
			default:
				d.conns[c] = struct{}{}
				d.wg.Go(func() {
					d.handle(c)
					_ = c.Close()
					d.mu.Lock()
					delete(d.conns, c)
					d.mu.Unlock()
				})
			}
			d.mu.Unlock()
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		d.mu.Lock()
		close(d.closing)
		for c := range d.conns {
			_ = c.Close()
		}
		d.mu.Unlock()
		d.wg.Wait()
	})
	return d
}

func (d *labDevice) handle(conn net.Conn) {
	selected := false
	for {
		req, err := adbproto.ReadMessage(conn)
		if err != nil {
			return
		}
		if !selected {
			switch req {
			case "host-serial:" + labSerial + ":get-state":
				_ = adbproto.WriteOKAYData(conn, "device")
				return
			case "host-serial:" + labSerial + ":features":
				_ = adbproto.WriteOKAYData(conn, "cmd,shell_v2")
				return
			case "host:tport:serial:" + labSerial:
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
		case req == "sync:":
			_ = adbproto.WriteOKAY(conn)
			d.serveSync(conn)
		case req == labEchoService:
			_ = adbproto.WriteOKAY(conn)
			_, _ = io.Copy(conn, conn)
		case req == labLogService:
			_ = adbproto.WriteOKAY(conn)
			d.serveLog(conn)
		case strings.HasPrefix(req, labPingService):
			n := strings.TrimPrefix(req, labPingService)
			d.mu.Lock()
			d.pings[n]++
			d.mu.Unlock()
			_ = adbproto.WriteOKAY(conn)
			_, _ = io.WriteString(conn, "pong "+n+"\n")
		case strings.HasPrefix(req, "shell:"):
			d.handleShell(conn, strings.TrimPrefix(req, "shell:"))
		case strings.HasPrefix(req, "localabstract:scrcpy_"):
			d.handleScrcpy(conn, strings.TrimPrefix(req, "localabstract:scrcpy_"))
		default:
			_ = adbproto.WriteFAIL(conn, "unsupported")
		}
		return
	}
}

func (d *labDevice) pause(t time.Duration) bool {
	select {
	case <-time.After(t):
		return true
	case <-d.closing:
		return false
	}
}

func (d *labDevice) serveLog(conn net.Conn) {
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_, _ = io.Copy(io.Discard, conn)
	}()
	for n := 0; ; n++ {
		select {
		case <-gone:
			return
		default:
		}
		if _, err := fmt.Fprintf(conn, "%d %d\n", n, labNow()); err != nil || !d.pause(10*time.Millisecond) {
			return
		}
	}
}

func (d *labDevice) handleShell(conn net.Conn, cmd string) {
	_ = adbproto.WriteOKAY(conn)
	if strings.Contains(cmd, "DS_SCREEN_CLEAN=1") {
		d.pause(d.cleanupDelay)
		jm := cliReJar.FindStringSubmatch(cmd)
		scid, okS := cliExtractScid(cmd)
		if len(jm) != 2 || !okS {
			return
		}
		d.mu.Lock()
		if strings.Contains(cmd, "rm -f") {
			delete(d.files, jm[1])
		}
		if strings.Contains(cmd, "kill -TERM") {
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
		if !strings.Contains(cmd, `[ -e "$JAR" ]`) {
			jarExists = false // the command does not ask for it
		}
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
		d.tell("launch")
		d.mu.Lock()
		d.nextPID++
		pid := d.nextPID
		d.procs[pid] = "app_process / com.genymobile.scrcpy.Server scid=" + scid
		d.servers[scid], d.hangUps[scid] = cmd, conn
		if d.files[jm[1]] == nil {
			d.mu.Unlock()
			_, _ = io.WriteString(conn, "Error: Could not find or load main class\n")
			return
		}
		if strings.Contains(cmd, "cleanup=true") {
			delete(d.files, jm[1]) // scrcpy's CleanUp process does so at once
		}
		d.mu.Unlock()
		_, _ = fmt.Fprintf(conn, "DS_SCREEN_PID=%d\n", pid)
		up := time.AfterFunc(d.launch, func() {
			d.mu.Lock()
			d.secondCh[scid] = make(chan struct{})
			d.resetCh[scid] = make(chan struct{}, 8)
			d.mu.Unlock()
		})
		_, _ = io.Copy(io.Discard, conn)
		up.Stop()
		d.mu.Lock()
		delete(d.procs, pid)
		delete(d.servers, scid)
		if strings.Contains(cmd, "cat >/dev/null") && strings.Contains(cmd[strings.Index(cmd, "cat >/dev/null"):], "rm -f") {
			delete(d.files, jm[1])
		}
		d.mu.Unlock()
		return
	}
	// Any other shell command: echo it back once.
	_, _ = io.WriteString(conn, cmd+"\n")
}

func (d *labDevice) handleScrcpy(conn net.Conn, scid string) {
	d.mu.Lock()
	sec := d.secondCh[scid]
	rst := d.resetCh[scid]
	if sec != nil { // before that the server does not listen yet
		d.accepts[scid]++
	}
	acc, args := d.accepts[scid], d.servers[scid]
	d.mu.Unlock()
	if sec == nil || acc > 2 {
		_ = adbproto.WriteFAIL(conn, "refused")
		return
	}
	_ = adbproto.WriteOKAY(conn)
	if acc == 1 {
		d.tell("connect")
		d.serveVideo(conn, args, sec, rst)
		return
	}
	close(sec)
	d.serveControl(conn, rst)
}

// screenLeft counts the screen's servers and jars on the phone.
func (d *labDevice) screenLeft() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	left := len(d.procs)
	for name := range d.files {
		if strings.HasSuffix(name, ".jar") {
			left++
		}
	}
	return left
}

func (d *labDevice) tell(what string) {
	if f := d.atServer.Load(); f != nil {
		(*f)(what)
	}
}

// killParked ends every server that nobody has connected to, as Android does
// when it wants the memory.
func (d *labDevice) killParked() (n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for scid := range d.servers {
		if d.accepts[scid] == 0 {
			_ = d.hangUps[scid].Close()
			delete(d.secondCh, scid)
			n++
		}
	}
	return n
}

func (d *labDevice) serveVideo(conn net.Conn, args string, sec <-chan struct{}, rst <-chan struct{}) {
	if d.atVideo != nil {
		d.atVideo()
	}
	_, _ = conn.Write([]byte{0})
	select {
	case <-sec:
	case <-d.closing:
		return
	}
	d.encoders.Add(1)
	if n := d.encoding.Add(1); n > 1 && d.oneEncoder {
		d.encoding.Add(-1)
		return
	}
	defer d.encoding.Add(-1)
	if !d.pause(d.encode) {
		return
	}
	keyBytes, deltaBytes, every := d.keyBytes, d.deltaBytes, d.frameEvery
	if d.encoder != "" {
		every = labRefresh
	}
	drop := labDropper{gap: time.Second / time.Duration(max(labArg(args, "max_fps"), 1))}
	if rate := labArg(args, "video_bit_rate"); d.encoder != "" {
		keyBytes, deltaBytes = rate/8/5, rate/8/labArg(args, "max_fps")
	} else if d.highDeltaBytes > 0 && strings.Contains(args, "video_bit_rate=8000000") {
		keyBytes, deltaBytes = d.highKeyBytes, d.highDeltaBytes
	}
	var name [64]byte
	copy(name[:], "Lab_Phone")
	head := binary.BigEndian.AppendUint32(name[:], screen.ScrcpyCodecIDH264)
	head = binary.BigEndian.AppendUint32(head, uint32(screen.ScrcpyPacketFlagSession>>32))
	head = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(head, 1080), 2400)
	if _, err := conn.Write(head); err != nil {
		return
	}
	cfg, _ := hex.DecodeString(cliTestH264ConfigHex)
	key, _ := hex.DecodeString(cliTestH264IDRHex)
	delta, _ := hex.DecodeString(cliTestH264DeltaHex)
	var pts uint64
	write := func(flags uint64, data []byte) bool {
		pkt := binary.BigEndian.AppendUint64(nil, flags)
		pkt = binary.BigEndian.AppendUint32(pkt, uint32(len(data)))
		_, err := conn.Write(append(pkt, data...))
		return err == nil
	}
	frame := func(isKey bool) bool {
		pts += uint64(max(every, time.Millisecond) / time.Microsecond)
		flags, data, size := pts, delta, deltaBytes
		if isKey {
			flags, data, size = pts|screen.ScrcpyPacketFlagKeyFrame, key, keyBytes
		}
		data = append(append([]byte(nil), data...), labMarker...)
		data = fmt.Appendf(data, "%016x", int64(labNow()))
		return write(flags, append(data, bytes.Repeat([]byte{0xAA}, max(size-len(data), 0))...))
	}
	start := func() bool { return write(screen.ScrcpyPacketFlagConfig, cfg) && frame(true) }
	if !start() {
		return
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-d.closing:
			return
		case _, ok := <-rst:
			if !ok || !start() {
				return
			}
		case now := <-tick.C:
			moved := d.encoder != labOnDrag || d.dragged.Swap(false)
			if d.still.Load() || !moved || d.encoder != "" && drop.drops(now) {
				continue
			}
			if !frame(false) {
				return
			}
		}
	}
}

// labFrameMade is when the phone made a frame.
func labFrameMade(annexB []byte) (time.Duration, bool) {
	i := bytes.LastIndex(annexB, labMarker)
	if i < 0 || len(annexB)-i < 20 {
		return 0, false
	}
	made, err := strconv.ParseInt(string(annexB[i+4:i+20]), 16, 64)
	return time.Duration(made), err == nil
}

func (d *labDevice) serveControl(conn net.Conn, rst chan struct{}) {
	defer close(rst)
	read := func(n int) []byte {
		b := make([]byte, n)
		_, _ = io.ReadFull(conn, b)
		return b
	}
	var typ [1]byte
	for {
		if _, err := io.ReadFull(conn, typ[:]); err != nil {
			return
		}
		switch typ[0] {
		case screen.ScrcpyTypeInjectKeycode:
			read(13)
		case screen.ScrcpyTypeInjectText:
			read(int(binary.BigEndian.Uint32(read(4))))
		case screen.ScrcpyTypeInjectTouchEvent:
			switch b := read(31); b[0] {
			case 0: // down
				d.mu.Lock()
				d.taps[labTapAt(binary.BigEndian.Uint32(b[9:]), binary.BigEndian.Uint32(b[13:]))]++
				d.mu.Unlock()
			case 2: // move
				d.dragged.Store(true)
			}
		case screen.ScrcpyTypeInjectScrollEvent:
			read(20)
		case screen.ScrcpyTypeBackOrScreenOn:
			read(1)
		case screen.ScrcpyTypeResetVideo:
			select {
			case rst <- struct{}{}:
			default:
			}
		}
	}
}

// A tap's place on the screen is its number.
func labTapPlace(n uint64) (x, y int32) { return int32(n % 1000), int32(n / 1000) }
func labTapAt(x, y uint32) (n uint64)   { return uint64(y)*1000 + uint64(x) }

// endPull ends the pull of name after what is on its way.
func (d *labDevice) endPull(name string) { close(d.pullStop(name)) }

func (d *labDevice) pullStop(name string) chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stops[name] == nil {
		d.stops[name] = make(chan struct{})
	}
	return d.stops[name]
}

func (d *labDevice) sum(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sums[name]
}

func (d *labDevice) setSum(name string, h hash.Hash) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sums[name] = hex.EncodeToString(h.Sum(nil))
}

func (d *labDevice) serveSync(conn net.Conn) {
	var hdr [8]byte
	chunk := func(id string, b []byte) error {
		_, err := conn.Write(append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(b))), b...))
		return err
	}
	for {
		if _, err := io.ReadFull(conn, hdr[:]); err != nil {
			return
		}
		arg := make([]byte, binary.LittleEndian.Uint32(hdr[4:]))
		if _, err := io.ReadFull(conn, arg); err != nil {
			return
		}
		switch string(hdr[:4]) {
		case "SEND":
			name, _, _ := strings.Cut(string(arg), ",")
			var file bytes.Buffer
			h := sha256.New()
			for {
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				if string(hdr[:4]) != "DATA" {
					break
				}
				w := io.Writer(h)
				if !strings.HasPrefix(name, labFiles) {
					w = &file
				}
				n, err := io.CopyN(w, conn, int64(binary.LittleEndian.Uint32(hdr[4:])))
				if d.pushed.Add(n); err != nil {
					return
				}
			}
			d.setSum(name, h)
			if strings.Contains(name, "/ds-screen-") {
				d.jars.Add(1)
			}
			d.mu.Lock()
			d.files[name] = file.Bytes()
			d.mu.Unlock()
			_ = chunk("OKAY", nil)
		case "RECV":
			name := string(arg)
			if !strings.HasPrefix(name, labFiles) {
				d.mu.Lock()
				data := d.files[name]
				d.mu.Unlock()
				for part := range slices.Chunk(data, 64<<10) {
					_ = chunk("DATA", part)
				}
				_ = chunk("DONE", nil)
				continue
			}
			stop, h, buf, every := d.pullStop(name), sha256.New(), make([]byte, labChunk), labChunkEvery
			if name == labFast {
				buf, every = make([]byte, 64<<10), 0
			}
			for ended := false; !ended; {
				labFill(buf)
				h.Write(buf)
				if chunk("DATA", buf) != nil {
					return
				}
				select {
				case <-stop:
					ended = true
				case <-d.closing:
					return
				case <-time.After(every):
				}
			}
			d.setSum(name, h)
			_ = chunk("DONE", nil)
		default:
			return
		}
	}
}

// A transfer moves 160 KB a second, one of labFast as much as fits.
const (
	labChunk      = 4 << 10
	labChunkEvery = 25 * time.Millisecond
)

func labFill(b []byte) {
	for i := 0; i+8 <= len(b); i += 8 {
		binary.LittleEndian.PutUint64(b[i:], rand.Uint64())
	}
}
