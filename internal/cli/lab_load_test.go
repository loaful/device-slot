package cli

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/screen"
)

// service opens one adb service on the borrower's side. The dial has no time-out:
// the kernel takes it or refuses it at once, whether or not anybody accepts, so one
// could only run out while this process gets no processor.
func (l *lab) service(name string) (net.Conn, error) {
	c, err := net.Dial("unix", strings.TrimPrefix(l.hold.ADBServerSocket, "localfilesystem:"))
	if err != nil {
		return nil, err
	}
	for _, req := range []string{"host:transport:" + l.hold.Serial, name} {
		if err := adbproto.SendRequest(c, req); err != nil {
			_ = c.Close()
			return nil, err
		}
	}
	return c, nil
}

// command runs command n of the lease and returns what went wrong.
func (l *lab) command(n int64) error {
	name := strconv.FormatInt(n, 10)
	c, err := l.service(labPingService + name)
	if err != nil {
		return err
	}
	defer c.Close()
	out, err := io.ReadAll(c)
	if err == nil && string(out) != "pong "+name+"\n" {
		err = fmt.Errorf("command %s answered %q", name, out)
	}
	return err
}

// labViewer watches the screen and taps on it, as the page does.
type labViewer struct {
	conn net.Conn

	wmu sync.Mutex
	gen string

	mu        sync.Mutex
	hello     screen.HelloMessage
	shown     []time.Duration // when each frame arrived
	made      []time.Duration // when the phone made it
	keys      int
	lastBytes int // of the last frame
	hellos    int
	tapped    map[uint64]time.Duration // input ID -> when it was sent
	answered  []time.Duration          // when each input was
	took      []time.Duration          // and after how long
	refused   int
	end       string // the terminal record

	first chan struct{} // the first frame
	done  chan struct{} // the reader ended
	tap   uint64
}

func (l *lab) view() (*labViewer, error) {
	c, err := net.Dial("unix", l.hold.DeviceSlotScreenSocket)
	if err != nil {
		return nil, err
	}
	v := &labViewer{conn: c, tapped: map[uint64]time.Duration{}, first: make(chan struct{}), done: make(chan struct{})}
	rec, err := screen.ReadRawRecord(c)
	if err != nil || rec.Type != screen.RecordHello {
		_ = c.Close()
		return nil, fmt.Errorf("no hello: type %d, %q, %v", rec.Type, rec.Body, err)
	}
	_ = screen.DecodeJSONRecord(rec.Body, &v.hello)
	v.gen = v.hello.StreamGen
	if err := v.write(func(gen string) (screen.RecordType, any) {
		return screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: gen}
	}); err != nil {
		_ = c.Close()
		return nil, err
	}
	go v.read()
	return v, nil
}

func (v *labViewer) write(rec func(gen string) (screen.RecordType, any)) error {
	v.wmu.Lock()
	defer v.wmu.Unlock()
	typ, body := rec(v.gen)
	_ = v.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return screen.WriteJSONRecord(v.conn, typ, body)
}

func (v *labViewer) read() {
	defer close(v.done)
	var water screen.ConsumedWatermark
	due := make(chan uint64, 1)
	go func() { // apart from the reader, which must not wait for a writer
		for {
			seq, ok := uint64(0), true
			select {
			case <-v.done:
				return
			case seq = <-due:
			case now := <-time.After(screen.ConsumedAckDelay / 4):
				seq, ok = water.Due(now)
			}
			if ok {
				_ = v.write(func(gen string) (screen.RecordType, any) {
					return screen.RecordAck, screen.AckMessage{Seq: seq, OK: true, StreamGen: gen}
				})
			}
		}
	}()
	for {
		rec, err := screen.ReadRawRecord(v.conn)
		if err != nil {
			return
		}
		now := labNow()
		switch rec.Type {
		case screen.RecordHello:
			var h screen.HelloMessage
			_ = screen.DecodeJSONRecord(rec.Body, &h)
			v.wmu.Lock()
			if v.gen != h.StreamGen {
				water.Reset()
			}
			v.gen = h.StreamGen
			v.wmu.Unlock()
			v.mu.Lock()
			v.hello = h
			v.hellos++
			v.mu.Unlock()
		case screen.RecordVideo:
			f, err := screen.DecodeVideoRecord(rec.Body)
			if err != nil || f.Flags&screen.FlagVideoConfig != 0 {
				continue
			}
			made, _ := labFrameMade(f.AnnexB)
			v.mu.Lock()
			if len(v.shown) == 0 {
				close(v.first)
			}
			v.shown, v.made, v.lastBytes = append(v.shown, now), append(v.made, made), len(f.AnnexB)
			if f.Flags&screen.FlagVideoKeyFrame != 0 {
				v.keys++
			}
			v.mu.Unlock()
			if seq, ok := water.Consume(f.Seq, time.Now()); ok {
				select {
				case <-due: // an older one says less
				default:
				}
				due <- seq
			}
		case screen.RecordAck:
			var a screen.AckMessage
			_ = screen.DecodeJSONRecord(rec.Body, &a)
			v.mu.Lock()
			if at, ok := v.tapped[a.ID]; ok {
				delete(v.tapped, a.ID)
				if a.OK {
					v.answered, v.took = append(v.answered, now), append(v.took, now-at)
				} else {
					v.refused++
				}
			}
			v.mu.Unlock()
		case screen.RecordEnd:
			v.mu.Lock()
			v.end = string(rec.Body)
			v.mu.Unlock()
			return
		}
	}
}

// press touches the screen at a place that no other tap has.
func (v *labViewer) press() error {
	v.tap++
	x, y := labTapPlace(v.tap)
	for i, action := range []string{"down", "up"} {
		v.mu.Lock()
		h, id := v.hello, v.tap*2+uint64(i)
		v.tapped[id] = labNow()
		v.mu.Unlock()
		if err := v.write(func(gen string) (screen.RecordType, any) {
			return screen.RecordInput, screen.InputMessage{
				ID: id, Epoch: h.Epoch, Op: "touch", Action: action, X: x, Y: y,
				Width: uint16(h.Width), Height: uint16(h.Height), Pressure: float32(1 - i), StreamGen: gen,
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// labLoad is everything a lease can be busy with at once. Every part of it is
// one stream that has to live from start to finish.
type labLoad struct {
	l       *lab
	v       *labViewer
	stop    chan struct{}
	wg      sync.WaitGroup
	next    atomic.Int64 // number of the last command
	mu      sync.Mutex
	broken  []string
	hashes  []string
	late    []string // commands that failed
	allowed int      // commands that ran
	logged  []time.Duration
}

type labLoadConfig struct {
	NoScreen, NoTransfers bool
	TapEvery              time.Duration // default 50 ms, negative: none
}

func (l *lab) load(cfg labLoadConfig) *labLoad {
	l.t.Helper()
	w := &labLoad{l: l, stop: make(chan struct{})}
	if !cfg.NoScreen {
		var err error
		if w.v, err = l.view(); err != nil {
			l.t.Fatal(err)
		}
		select {
		case <-w.v.first:
		case <-time.After(guard(15 * time.Second)):
			l.t.Fatal("no picture in time")
		}
		if cfg.TapEvery == 0 {
			cfg.TapEvery = 50 * time.Millisecond
		}
		if cfg.TapEvery > 0 {
			w.wg.Go(func() {
				for w.wait(cfg.TapEvery) {
					if err := w.v.press(); err != nil {
						return // the reader tells
					}
				}
			})
		}
	}
	w.run("echo", w.echo)
	w.run("log", w.log)
	if !cfg.NoTransfers {
		w.run("push", w.push)
		w.run("pull", w.pull)
	}
	return w
}

func (w *labLoad) wait(d time.Duration) bool {
	select {
	case <-w.stop:
		return false
	case <-time.After(d):
		return true
	}
}

func (w *labLoad) run(name string, stream func() error) {
	w.wg.Go(func() {
		if err := stream(); err != nil {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.broken = append(w.broken, fmt.Sprintf("%s: %v", name, err))
		}
	})
}

// echo sends numbers and has to get each back once, in order, to the last.
func (w *labLoad) echo() error {
	c, err := w.l.service(labEchoService)
	if err != nil {
		return err
	}
	defer c.Close()
	var sent atomic.Uint64
	wrote := make(chan error, 1)
	go func() {
		for w.wait(20 * time.Millisecond) {
			if _, err := c.Write(binary.BigEndian.AppendUint64(nil, sent.Add(1))); err != nil {
				wrote <- err
				return
			}
		}
		wrote <- c.(*net.UnixConn).CloseWrite()
	}()
	var b [8]byte
	for n := uint64(1); ; n++ {
		if _, err := io.ReadFull(c, b[:]); err != nil {
			select {
			case werr := <-wrote:
				if err = errors.Join(werr, noEOF(err)); err == nil && n-1 != sent.Load() {
					err = fmt.Errorf("%d of %d came back", n-1, sent.Load())
				}
			case <-time.After(time.Second):
				err = fmt.Errorf("ended after %d: %w", n-1, err)
			}
			return err
		}
		if got := binary.BigEndian.Uint64(b[:]); got != n {
			return fmt.Errorf("got %d for %d", got, n)
		}
	}
}

func noEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// log reads the phone's numbered lines.
func (w *labLoad) log() error {
	c, err := w.l.service(labLogService)
	if err != nil {
		return err
	}
	defer c.Close()
	go func() { <-w.stop; _ = c.Close() }()
	sc := bufio.NewScanner(c)
	for n := 0; sc.Scan(); n++ {
		var got int
		var made time.Duration
		if _, err := fmt.Sscan(sc.Text(), &got, &made); err != nil || got != n {
			return fmt.Errorf("line %d reads %q", n, sc.Text())
		}
		w.mu.Lock()
		w.logged = append(w.logged, made)
		w.mu.Unlock()
	}
	select {
	case <-w.stop:
		return nil
	default:
		return errors.New("ended early")
	}
}

func syncRecord(id string, b []byte) []byte {
	return append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(b))), b...)
}

// push uploads a file for as long as the load lasts.
func (w *labLoad) push() error {
	c, err := w.l.service("sync:")
	if err != nil {
		return err
	}
	defer c.Close()
	const name = labFiles + "up"
	if _, err := c.Write(syncRecord("SEND", []byte(name+",33188"))); err != nil {
		return err
	}
	h, buf := sha256.New(), make([]byte, labChunk)
	for w.wait(labChunkEvery) {
		labFill(buf)
		h.Write(buf)
		if _, err := c.Write(syncRecord("DATA", buf)); err != nil {
			return err
		}
	}
	if _, err := c.Write(syncRecord("DONE", nil)); err != nil {
		return err
	}
	answer := make([]byte, 8)
	if _, err := io.ReadFull(c, answer); err != nil || string(answer[:4]) != "OKAY" {
		return fmt.Errorf("answer %q: %w", answer, err)
	}
	w.compare(name, hex.EncodeToString(h.Sum(nil)))
	return nil
}

func (w *labLoad) compare(name, sum string) {
	if want := w.l.dev.sum(name); sum != want {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.hashes = append(w.hashes, fmt.Sprintf("%s: %s, on the phone %s", name, sum, want))
	}
}

// pull downloads one.
func (w *labLoad) pull() error {
	c, err := w.l.service("sync:")
	if err != nil {
		return err
	}
	defer c.Close()
	const name = labFiles + "down"
	go func() { <-w.stop; w.l.dev.endPull(name) }()
	if _, err := c.Write(syncRecord("RECV", []byte(name))); err != nil {
		return err
	}
	h, hdr := sha256.New(), make([]byte, 8)
	for {
		if _, err := io.ReadFull(c, hdr); err != nil {
			return err
		}
		if string(hdr[:4]) == "DONE" {
			w.compare(name, hex.EncodeToString(h.Sum(nil)))
			return nil
		}
		if _, err := io.CopyN(h, c, int64(binary.LittleEndian.Uint32(hdr[4:]))); err != nil {
			return err
		}
	}
}

// commands starts one every so often for d; each has to succeed.
func (w *labLoad) commands(every, d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end) && w.wait(every); {
		n := w.next.Add(1)
		w.wg.Go(func() {
			err := w.l.command(n)
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.allowed++; err != nil {
				w.late = append(w.late, fmt.Sprintf("command %d: %v", n, err))
			}
		})
	}
}

// labOutcome is what the load saw.
type labOutcome struct {
	Broken, Hashes, Late []string
	Commands             int
	Repeated             int
	Refused              int
}

// finish ends every stream in order and says how they fared.
func (w *labLoad) finish() labOutcome {
	w.l.t.Helper()
	close(w.stop)
	ended := make(chan struct{})
	go func() { w.wg.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(guard(20 * time.Second)):
		w.l.t.Error("the load did not end in time")
		w.l.release()
		<-ended
	}
	var out labOutcome
	if w.v != nil {
		w.v.mu.Lock()
		if w.v.end != "" {
			w.broken = append(w.broken, "screen: "+w.v.end)
		}
		out.Refused = w.v.refused
		w.v.mu.Unlock()
		select {
		case <-w.v.done:
			w.broken = append(w.broken, "screen: the connection ended")
		default:
		}
		_ = w.v.conn.Close()
		<-w.v.done
	}
	w.l.dev.mu.Lock()
	defer w.l.dev.mu.Unlock()
	for _, n := range w.l.dev.taps {
		out.Repeated += n - 1
	}
	for _, n := range w.l.dev.pings {
		out.Repeated += n - 1
	}
	out.Broken, out.Hashes, out.Late, out.Commands = w.broken, w.hashes, w.late, w.allowed
	return out
}

// longestGap is the longest time without one of at that began before to and
// ended after from.
func longestGap(at []time.Duration, from, to time.Duration) (gap span) {
	for _, s := range gapsOver(at, from, to, 0) {
		if s.long() > gap.long() {
			gap = s
		}
	}
	return gap
}

// gapsOver are all such times that are longer than most.
func gapsOver(at []time.Duration, from, to, most time.Duration) (gaps []span) {
	last := time.Duration(0)
	for _, t := range append(append([]time.Duration(nil), at...), max(to, labNow())) {
		if last != 0 && t > from && last < to && t-last > most {
			gaps = append(gaps, span{last, t, most})
		}
		last = t
	}
	return gaps
}

// gaps are the longest times without a new picture and without an answered
// input.
func (v *labViewer) gaps(from, to time.Duration) (picture, input span) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return longestGap(v.shown, from, to), longestGap(v.answered, from, to)
}

// missed are all of them that are over their bounds.
func (v *labViewer) missed(from, to, picture, input time.Duration) []span {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append(gapsOver(v.shown, from, to, picture), gapsOver(v.answered, from, to, input)...)
}

// latencies are how long the inputs answered in that time took.
func (v *labViewer) latencies(from, to time.Duration) (ds []time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for i, at := range v.answered {
		if at > from && at <= to {
			ds = append(ds, v.took[i])
		}
	}
	return ds
}

// deliveredAfter counts the frames and lines that the phone made after t and
// that reached the borrower.
func (w *labLoad) deliveredAfter(t time.Duration) (n int) {
	w.v.mu.Lock()
	defer w.v.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, made := range slices.Concat(w.v.made, w.logged) {
		if made > t {
			n++
		}
	}
	return n
}

// abandon ends a load whose lease has ended.
func (w *labLoad) abandon() {
	close(w.stop)
	_ = w.v.conn.Close()
	<-w.v.done
	w.wg.Wait()
}

// startUpload pushes a file as fast as it goes, until it is closed.
func (l *lab) startUpload() (net.Conn, error) {
	c, err := l.service("sync:")
	if err != nil {
		return nil, err
	}
	if _, err := c.Write(syncRecord("SEND", []byte(labFiles+"flood,33188"))); err != nil {
		return nil, err
	}
	go func() {
		buf := make([]byte, 64<<10)
		labFill(buf)
		for rec := syncRecord("DATA", buf); err == nil; {
			_, err = c.Write(rec)
		}
	}()
	return c, nil
}
