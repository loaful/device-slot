package screen_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

// rawProxyConn is a fire-and-forget screen.sock client that, like the browser
// WebUI, writes input records back-to-back without waiting for each ack.
type rawProxyConn struct {
	conn  net.Conn
	hello screen.HelloMessage
	wmu   sync.Mutex
}

func dialRawProxy(t *testing.T, ctx context.Context, sock string) *rawProxyConn {
	t.Helper()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		t.Fatalf("dial %s: %v", sock, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	rec, err := screen.ReadRawRecord(conn)
	if err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("read hello: rec=%+v err=%v", rec, err)
	}
	var h screen.HelloMessage
	if err := screen.DecodeJSONRecord(rec.Body, &h); err != nil {
		t.Fatalf("decode hello: %v", err)
	}
	return &rawProxyConn{conn: conn, hello: h}
}

// write stamps the Hello's stream_gen on lane-scoped records, as every
// shipped client does (a remote screen.sock refuses records without it).
func (c *rawProxyConn) write(typ screen.RecordType, v any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	gen := c.hello.StreamGen
	switch m := v.(type) {
	case screen.ControlMessage:
		if m.StreamGen == "" {
			m.StreamGen = gen
		}
		v = m
	case screen.InputMessage:
		if m.StreamGen == "" {
			m.StreamGen = gen
		}
		v = m
	case screen.AckMessage:
		if m.StreamGen == "" {
			m.StreamGen = gen
		}
		v = m
	}
	return screen.WriteJSONRecord(c.conn, typ, v)
}

// next reads the next ack, tracking epoch updates from interleaved hellos.
func (c *rawProxyConn) nextAck() (screen.AckMessage, error) {
	for {
		rec, err := screen.ReadRawRecord(c.conn)
		if err != nil {
			return screen.AckMessage{}, err
		}
		switch rec.Type {
		case screen.RecordHello:
			var h screen.HelloMessage
			if screen.DecodeJSONRecord(rec.Body, &h) == nil {
				c.wmu.Lock()
				c.hello = h
				c.wmu.Unlock()
			}
		case screen.RecordAck:
			var ack screen.AckMessage
			if err := screen.DecodeJSONRecord(rec.Body, &ack); err != nil {
				return screen.AckMessage{}, err
			}
			return ack, nil
		case screen.RecordEnd:
			return screen.AckMessage{}, fmt.Errorf("unexpected RecordEnd: %s", rec.Body)
		}
	}
}

func (c *rawProxyConn) echo(nonce uint64) (time.Duration, error) {
	t0 := time.Now()
	if err := c.write(screen.RecordControl, screen.ControlMessage{Op: "echo", Nonce: nonce}); err != nil {
		return 0, err
	}
	for {
		ack, err := c.nextAck()
		if err != nil {
			return 0, err
		}
		if ack.EchoNonce == nonce {
			return time.Since(t0), nil
		}
	}
}

func (c *rawProxyConn) touch(id uint64, action string, pointer int64, x, y int32) screen.InputMessage {
	return screen.InputMessage{
		ID: id, Epoch: c.hello.Epoch, Op: "touch", Action: action, PointerID: pointer,
		X: x, Y: y, Width: uint16(c.hello.Width), Height: uint16(c.hello.Height), Pressure: 1,
	}
}

type hostTouch struct {
	action  uint8
	pointer int64
	at      time.Time
}

// hostTouchLog records every touch control-socket write the fake device sees.
type hostTouchLog struct {
	mu  sync.Mutex
	evs []hostTouch
}

func (l *hostTouchLog) attach(up *screen.FakeUpstreamForTest) {
	up.SetOnControlWrite(func(opcode uint8, raw []byte) {
		if opcode != screen.ScrcpyTypeInjectTouchEvent || len(raw) < 10 {
			return
		}
		ev := hostTouch{action: raw[1], pointer: int64(binary.BigEndian.Uint64(raw[2:10])), at: time.Now()}
		l.mu.Lock()
		l.evs = append(l.evs, ev)
		l.mu.Unlock()
	})
}

func (l *hostTouchLog) since(t0 time.Time) []hostTouch {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []hostTouch
	for _, e := range l.evs {
		if !e.at.Before(t0) {
			out = append(out, e)
		}
	}
	return out
}

func (l *hostTouchLog) waitFor(t *testing.T, t0 time.Time, timeout time.Duration, done func([]hostTouch) bool) []hostTouch {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		evs := l.since(t0)
		if done(evs) || time.Now().After(deadline) {
			return evs
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startDelayedRelayPair starts a click-to-lend relay screen pair whose every
// WebSocket frame is delayed by oneWay in each direction (RTT = 2*oneWay).
func startDelayedRelayPair(t *testing.T, oneWay time.Duration, up *screen.FakeUpstreamForTest) *testScreenPair {
	t.Helper()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		cctx, cc := context.WithTimeout(context.Background(), 2*time.Second)
		_ = bs.Close(cctx)
		cc()
		ts.CloseClientConnections()
		ts.Close()
	})
	relay := startCountingWSRelay(t, ts.URL+"/slot", oneWay, 0)
	return startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, func(_ tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return relay.dialer("pipeline-route-01")
	})
}

type gestureResult struct {
	allAcks   time.Duration // first input write -> 15th ack read
	hostDnUp  time.Duration // host control-socket write: down -> up
	coalesced int
}

// runGesture sends down + 13 moves + up back-to-back on one connection and
// waits for all 15 acks.
func runGesture(t *testing.T, c *rawProxyConn, log *hostTouchLog, firstID uint64) gestureResult {
	t.Helper()
	const moves = 13
	t0 := time.Now()
	ids := make([]uint64, 0, moves+2)
	id := firstID
	send := func(in screen.InputMessage) {
		if err := c.write(screen.RecordInput, in); err != nil {
			t.Fatalf("write input %d: %v", in.ID, err)
		}
		ids = append(ids, in.ID)
	}
	send(c.touch(id, "down", 1, 100, 200))
	for i := 1; i <= moves; i++ {
		id++
		send(c.touch(id, "move", 1, 100+int32(i)*10, 200+int32(i)*20))
	}
	id++
	send(c.touch(id, "up", 1, 100+moves*10, 200+moves*20))

	res := gestureResult{}
	for i, want := range ids {
		ack, err := c.nextAck()
		if err != nil {
			t.Fatalf("read ack %d: %v", i, err)
		}
		if ack.ID != want || !ack.OK {
			t.Fatalf("ack %d = %+v, want ok ack for id %d in FIFO order", i, ack, want)
		}
		if ack.Coalesced {
			if i == 0 || i == len(ids)-1 {
				t.Fatalf("reliable down/up ack %d reported coalesced: %+v", i, ack)
			}
			res.coalesced++
		}
	}
	res.allAcks = time.Since(t0)

	evs := log.waitFor(t, t0, 3*time.Second, func(evs []hostTouch) bool {
		for _, e := range evs {
			if e.action == screen.AndroidActionUp {
				return true
			}
		}
		return false
	})
	var dn, upAt time.Time
	for _, e := range evs {
		if e.action == screen.AndroidActionDown && dn.IsZero() {
			dn = e.at
		}
		if e.action == screen.AndroidActionUp {
			upAt = e.at
		}
	}
	if dn.IsZero() || upAt.IsZero() || upAt.Before(dn) {
		t.Fatalf("host did not observe ordered down->up: %+v", evs)
	}
	res.hostDnUp = upAt.Sub(dn)
	return res
}

func medianRange(ds []time.Duration) (med, lo, hi time.Duration) {
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2], s[0], s[len(s)-1]
}

// A 15-event gesture over a 300 ms RTT relay lane must complete in a small
// constant number of RTTs instead of 15 serialized RTTs, and the host must see
// down -> up back-to-back (a tap must not stretch into a long-press).
//
// DEVICE_SLOT_RUN_BENCH=1 repeats the gesture 7 times and logs median/range.
func TestRemoteProxyPipelinedGestureUnderRelayRTT(t *testing.T) {
	const oneWay = 150 * time.Millisecond
	iters := 1
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") == "1" {
		iters = 7
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second+time.Duration(iters)*10*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-PIPE-RTT")
	var log hostTouchLog
	log.attach(up)
	pair := startDelayedRelayPair(t, oneWay, up)

	c := dialRawProxy(t, ctx, pair.proxy.SocketPath())
	rtt, err := c.echo(1 << 40)
	if err != nil {
		t.Fatalf("echo: %v", err)
	}
	if rtt < 2*oneWay {
		t.Fatalf("measured echo RTT %v below injected %v: relay delay not applied", rtt, 2*oneWay)
	}

	var totals, dnUps []time.Duration
	coalesced := 0
	for i := 0; i < iters; i++ {
		r := runGesture(t, c, &log, uint64(i*100+1))
		totals = append(totals, r.allAcks)
		dnUps = append(dnUps, r.hostDnUp)
		coalesced += r.coalesced
	}
	tm, tl, th := medianRange(totals)
	dm, dl, dh := medianRange(dnUps)
	t.Logf("PIPELINE GESTURE (15 events, echo_rtt=%v, n=%d): all_acks median=%v range=[%v..%v] (%.2f RTT); host down->up median=%v range=[%v..%v]; coalesced_acks=%d",
		rtt, iters, tm, tl, th, float64(tm)/float64(rtt), dm, dl, dh, coalesced)

	if limit := rtt * 5 / 2; tm > limit {
		t.Fatalf("15-event gesture took %v (median), want < 2.5*RTT = %v (serialized stop-and-wait is ~15*RTT)", tm, limit)
	}
	if limit := rtt / 2; dm > limit {
		t.Fatalf("host down->up spacing %v (median), want < RTT/2 = %v", dm, limit)
	}
}

// Wire RecordInput ids must stay strictly increasing in lane write order even
// when two local connections burst inputs while echo, live-stream standalone
// credits, and RTT credit controls share the lane: the host rejects any
// non-monotonic id with invalid_input, so every ack must be ok, and each
// connection must get its acks back in its own FIFO order.
func TestRemoteProxyWireIDsMonotonicUnderConcurrentTraffic(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-PIPE-MONO")
	up.SetContinuous(20*time.Millisecond, 2000)
	pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil)
	sock := pair.proxy.SocketPath()

	watch, err := screen.Dial(ctx, sock)
	if err != nil {
		t.Fatalf("dial watch: %v", err)
	}
	defer watch.Close()
	watchCtx, watchCancel := context.WithCancel(ctx)
	watchDone := make(chan screen.WatchStats, 1)
	go func() {
		st, _ := watch.Watch(watchCtx, discardWriter{}, false, 0)
		watchDone <- st
	}()

	stopEcho := make(chan struct{})
	echoDone := make(chan int, 1)
	echoWarm := make(chan struct{})
	ec := dialRawProxy(t, ctx, sock)
	go func() {
		n := 0
		for nonce := uint64(1); ; nonce++ {
			select {
			case <-stopEcho:
				echoDone <- n
				return
			default:
			}
			if _, err := ec.echo(nonce); err != nil {
				echoDone <- -1
				return
			}
			_ = ec.write(screen.RecordControl, screen.ControlMessage{Op: "credit", RTTMs: 5})
			n++
			if n == 3 {
				close(echoWarm)
			}
		}
	}()
	// Let the live stream and echo loop reach steady state so standalone
	// credits and echoes genuinely interleave with the input bursts.
	select {
	case <-echoWarm:
	case <-ctx.Done():
		t.Fatal("echo loop never warmed up")
	}
	time.Sleep(300 * time.Millisecond)

	const perConn = 120
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for k := 0; k < 2; k++ {
		wg.Add(1)
		c := dialRawProxy(t, ctx, sock)
		go func(k int, c *rawProxyConn) {
			defer wg.Done()
			ids := make([]uint64, 0, perConn)
			for i := 0; i < perConn; i++ {
				action := "down"
				if i%2 == 1 {
					action = "up"
				}
				id := uint64(1000*k + i + 1)
				in := screen.InputMessage{ID: id, Epoch: c.hello.Epoch, Op: "key", Action: action, Keycode: int32(29 + k)}
				if err := c.write(screen.RecordInput, in); err != nil {
					errs <- err
					return
				}
				ids = append(ids, id)
			}
			for i, want := range ids {
				ack, err := c.nextAck()
				if err != nil {
					errs <- fmt.Errorf("conn %d ack %d: %w", k, i, err)
					return
				}
				if ack.ID != want || !ack.OK {
					errs <- fmt.Errorf("conn %d ack %d = %+v, want ok id %d", k, i, ack, want)
					return
				}
			}
		}(k, c)
	}
	wg.Wait()
	close(stopEcho)
	echoes := <-echoDone
	watchCancel()
	st := <-watchDone
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if echoes < 1 {
		t.Fatalf("concurrent echo loop failed or never ran (n=%d)", echoes)
	}
	if st.Frames < 1 {
		t.Fatalf("watch client received no frames; standalone credits never exercised")
	}
	t.Logf("monotonic: 2x%d inputs ok alongside %d echoes and %d streamed frames", perConn, echoes, st.Frames)
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// A client that writes down(p1), down(p2), up(p1) and closes at once must have
// all three delivered in order, and release_inputs must follow them: the host
// cancels only the still-pressed p2, after the queued events.
func TestRemoteProxyDisconnectReleasesAfterQueuedInputs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-PIPE-REL")
	var log hostTouchLog
	log.attach(up)
	pair := startDelayedRelayPair(t, 40*time.Millisecond, up)

	c := dialRawProxy(t, ctx, pair.proxy.SocketPath())
	t0 := time.Now()
	for _, in := range []screen.InputMessage{
		c.touch(1, "down", 1, 10, 10),
		c.touch(2, "down", 2, 20, 20),
		c.touch(3, "up", 1, 10, 10),
	} {
		if err := c.write(screen.RecordInput, in); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	_ = c.conn.Close()

	evs := log.waitFor(t, t0, 5*time.Second, func(evs []hostTouch) bool { return len(evs) >= 4 })
	type pa struct {
		action  uint8
		pointer int64
	}
	var got []pa
	for _, e := range evs {
		got = append(got, pa{e.action, e.pointer})
	}
	want := []pa{
		{screen.AndroidActionDown, 1},
		{screen.AndroidActionDown, 2},
		{screen.AndroidActionUp, 1},
		{screen.AndroidActionCancel, 2},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("host touch sequence = %v, want %v (release_inputs must follow queued inputs)", got, want)
	}
}

type benchCountingReader struct {
	r     *bytes.Reader
	reads int64
}

func (c *benchCountingReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

func makeBenchSizedJPEG(tb testing.TB, targetBytes int, seed byte) []byte {
	tb.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 160, 120))
	for y := 0; y < 120; y++ {
		for x := 0; x < 160; x++ {
			v := uint8(((x*37 + y*17 + int(seed)*53) ^ (x * y)) & 0xff)
			img.SetRGBA(x, y, color.RGBA{R: v, G: uint8(int(v)*3 + y), B: uint8(int(v)*7 + x), A: 0xff})
		}
	}
	var base bytes.Buffer
	if err := jpeg.Encode(&base, img, &jpeg.Options{Quality: 75}); err != nil {
		tb.Fatalf("jpeg.Encode: %v", err)
	}
	raw := base.Bytes()
	if len(raw) >= targetBytes {
		return raw
	}
	out := make([]byte, 0, targetBytes)
	out = append(out, raw[:len(raw)-2]...)
	rem := targetBytes - len(raw)
	for rem > 4 {
		payloadLen := min(rem-4, 60000)
		segLen := payloadLen + 2
		out = append(out, 0xFF, 0xFE, byte(segLen>>8), byte(segLen))
		for i := 0; i < payloadLen; i++ {
			out = append(out, byte((i+int(seed))&0x7f)+1)
		}
		rem -= payloadLen + 4
	}
	out = append(out, 0xFF, 0xD9)
	return out
}

var (
	benchRawRecordSink screen.RawRecord
	benchInputSink     screen.InputMessage
	benchVideoSink     screen.VideoFrame
)

func BenchmarkReadRawRecordVideo(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"12KiB", 12 * 1024},
		{"128KiB", 128 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			payload := make([]byte, tc.size)
			for i := range payload {
				payload[i] = byte(i)
			}
			var wire bytes.Buffer
			if err := screen.WriteVideoRecord(&wire, screen.VideoFrame{
				Epoch:        1,
				Seq:          42,
				PTS:          12345678,
				Flags:        screen.FlagVideoKeyFrame,
				CaptureAgeMs: 4,
				AnnexB:       payload,
			}); err != nil {
				b.Fatal(err)
			}
			raw := wire.Bytes()
			wantBodyLen := len(raw) - 5
			cr := &benchCountingReader{r: bytes.NewReader(raw)}

			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				cr.r.Reset(raw)
				rec, err := screen.ReadRawRecord(cr)
				if err != nil {
					b.Fatal(err)
				}
				if rec.Type != screen.RecordVideo || len(rec.Body) != wantBodyLen {
					b.Fatalf("unexpected record type=%v len=%d", rec.Type, len(rec.Body))
				}
				benchRawRecordSink = rec
			}
			b.StopTimer()
			b.ReportMetric(float64(cr.reads)/float64(b.N), "reads/op")
		})
	}
}

func BenchmarkReadRawRecordUnixSocket(b *testing.B) {
	for _, tc := range []struct {
		name string
		size int
	}{
		{"12KiB", 12 * 1024},
		{"128KiB", 128 * 1024},
	} {
		b.Run(tc.name, func(b *testing.B) {
			payload := make([]byte, tc.size)
			var wire bytes.Buffer
			if err := screen.WriteVideoRecord(&wire, screen.VideoFrame{
				Epoch: 1, Seq: 1, PTS: 1000, Flags: screen.FlagVideoKeyFrame, AnnexB: payload,
			}); err != nil {
				b.Fatal(err)
			}
			raw := wire.Bytes()
			wantBodyLen := len(raw) - 5

			dir, err := os.MkdirTemp("/tmp", "ds-bench-unix-")
			if err != nil {
				b.Fatal(err)
			}
			defer os.RemoveAll(dir)
			sock := filepath.Join(dir, "s.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				b.Fatal(err)
			}
			defer ln.Close()

			srvConnCh := make(chan net.Conn, 1)
			go func() {
				c, aerr := ln.Accept()
				if aerr == nil {
					srvConnCh <- c
				}
			}()
			cliConn, err := net.Dial("unix", sock)
			if err != nil {
				b.Fatal(err)
			}
			defer cliConn.Close()
			srvConn := <-srvConnCh
			defer srvConn.Close()

			stopCh := make(chan struct{})
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				for {
					select {
					case <-stopCh:
						return
					default:
					}
					if _, werr := srvConn.Write(raw); werr != nil {
						return
					}
				}
			}()

			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec, rerr := screen.ReadRawRecord(cliConn)
				if rerr != nil {
					b.Fatal(rerr)
				}
				if rec.Type != screen.RecordVideo || len(rec.Body) != wantBodyLen {
					b.Fatalf("unexpected record type=%v len=%d", rec.Type, len(rec.Body))
				}
				benchRawRecordSink = rec
			}
			b.StopTimer()
			close(stopCh)
			_ = cliConn.Close()
			_ = srvConn.Close()
			<-writerDone
		})
	}
}

func BenchmarkDecodeJSONRecordInput(b *testing.B) {
	var wire bytes.Buffer
	in := screen.InputMessage{
		ID: 42, Epoch: 1, Op: "touch", Action: "move", PointerID: 1,
		X: 540, Y: 1200, Width: 1080, Height: 2400, Pressure: 1, CreditSeq: 128, StreamGen: "3",
	}
	if err := screen.WriteJSONRecord(&wire, screen.RecordInput, in); err != nil {
		b.Fatal(err)
	}
	body := wire.Bytes()[5:]

	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var dst screen.InputMessage
		if err := screen.DecodeJSONRecord(body, &dst); err != nil {
			b.Fatal(err)
		}
		if dst.ID != 42 || dst.Op != "touch" {
			b.Fatalf("unexpected decoded input: %+v", dst)
		}
		benchInputSink = dst
	}
}

func BenchmarkReadRawRecordAndDecodeInput(b *testing.B) {
	var wire bytes.Buffer
	in := screen.InputMessage{
		ID: 42, Epoch: 1, Op: "touch", Action: "move", PointerID: 1,
		X: 540, Y: 1200, Width: 1080, Height: 2400, Pressure: 1, CreditSeq: 128, StreamGen: "3",
	}
	if err := screen.WriteJSONRecord(&wire, screen.RecordInput, in); err != nil {
		b.Fatal(err)
	}
	raw := wire.Bytes()
	cr := &benchCountingReader{r: bytes.NewReader(raw)}

	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		cr.r.Reset(raw)
		rec, err := screen.ReadRawRecord(cr)
		if err != nil {
			b.Fatal(err)
		}
		var dst screen.InputMessage
		if err := screen.DecodeJSONRecord(rec.Body, &dst); err != nil {
			b.Fatal(err)
		}
		if dst.ID != 42 {
			b.Fatalf("unexpected id=%d", dst.ID)
		}
		benchInputSink = dst
	}
	b.StopTimer()
	b.ReportMetric(float64(cr.reads)/float64(b.N), "reads/op")
}

func BenchmarkMJPEGIngestFrame(b *testing.B) {
	frames := [2][]byte{
		makeBenchSizedJPEG(b, 128*1024, 1),
		makeBenchSizedJPEG(b, 128*1024, 2),
	}

	b.Run("open_128KiB", func(b *testing.B) {
		src := newFakeMJPEGSource(390, 844)
		sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
			Source:              src,
			SessionID:           "ABCDEF01-2345-6789-ABCD-EF0123456789",
			Rights:              screen.RightsInteract,
			DeviceKind:          screen.DeviceKindSimulator,
			Window:              wda.WindowSize{Width: 390, Height: 844},
			InitialWidth:        160,
			InitialHeight:       120,
			InitialCreditWindow: 1 << 30,
		})
		if err != nil {
			b.Fatal(err)
		}
		defer sess.Close()
		sub, err := sess.Subscribe(false, false)
		if err != nil {
			b.Fatal(err)
		}
		defer sess.Unsubscribe(sub)

		b.ReportAllocs()
		b.SetBytes(int64(len(frames[0])))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sess.IngestFrame(wda.JPEGFrame{Data: frames[i&1], Width: 160, Height: 120})
			ev, ok := sub.TryPopEvent()
			if !ok || ev.Video == nil {
				b.Fatalf("expected popped video event at iter %d", i)
			}
			benchVideoSink = *ev.Video
		}
	})

	b.Run("closed_128KiB", func(b *testing.B) {
		src := newFakeMJPEGSource(390, 844)
		sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
			Source:        src,
			SessionID:     "ABCDEF01-2345-6789-ABCD-EF0123456789",
			Rights:        screen.RightsInteract,
			DeviceKind:    screen.DeviceKindSimulator,
			Window:        wda.WindowSize{Width: 390, Height: 844},
			InitialWidth:  160,
			InitialHeight: 120,
		})
		if err != nil {
			b.Fatal(err)
		}
		_ = sess.Close()

		b.ReportAllocs()
		b.SetBytes(int64(len(frames[0])))
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sess.IngestFrame(wda.JPEGFrame{Data: frames[i&1], Width: 160, Height: 120})
		}
	})
}

// BenchmarkMJPEGLaneVideoPipeline measures the full production host MJPEG hot
// path in lockstep: wda.Client.StreamMJPEG (no-Content-Length multipart) ->
// MJPEGSession -> ServeMJPEGOverLane -> ReadRawRecord.
func BenchmarkMJPEGLaneVideoPipeline(b *testing.B) {
	for _, tc := range []struct {
		name      string
		size      int
		contentCL bool
	}{
		{"12KiB_content_length", 12 * 1024, true},
		{"128KiB_content_length", 128 * 1024, true},
		{"128KiB_no_content_length", 128 * 1024, false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			frames := [2][]byte{
				makeBenchSizedJPEG(b, tc.size, 3),
				makeBenchSizedJPEG(b, tc.size, 4),
			}
			const sid = "ABCDEF01-2345-6789-ABCD-EF0123456789"

			// Minimal WDA HTTP server answering /appium/settings for ServeMJPEGOverLane.
			httpSrv := httptest.NewServer(httpHandlerOK(sid))
			defer httpSrv.Close()
			httpPort := httpSrv.Listener.Addr().(*net.TCPAddr).Port

			mjpegLn, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			defer mjpegLn.Close()
			mjpegPort := mjpegLn.Addr().(*net.TCPAddr).Port

			triggerCh := make(chan int, 1)
			stopSrv := make(chan struct{})
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				conn, aerr := mjpegLn.Accept()
				if aerr != nil {
					return
				}
				defer conn.Close()
				buf := make([]byte, 512)
				_, _ = conn.Read(buf)
				_, _ = io.WriteString(conn, "HTTP/1.0 200 OK\r\nContent-Type: multipart/x-mixed-replace; boundary=--BoundaryString\r\n\r\n")
				var partHdrs [2][]byte
				for k := 0; k < 2; k++ {
					if tc.contentCL {
						partHdrs[k] = []byte(fmt.Sprintf("--BoundaryString\r\nContent-type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frames[k])))
					} else {
						partHdrs[k] = []byte("--BoundaryString\r\nContent-type: image/jpeg\r\n\r\n")
					}
				}
				tail := []byte("\r\n\r\n")
				for {
					select {
					case <-stopSrv:
						return
					case idx := <-triggerCh:
						if _, werr := conn.Write(partHdrs[idx]); werr != nil {
							return
						}
						if _, werr := conn.Write(frames[idx]); werr != nil {
							return
						}
						if _, werr := conn.Write(tail); werr != nil {
							return
						}
					}
				}
			}()

			cl, err := wda.NewClient(wda.Endpoint{
				IsSimulator: true,
				WDAPort:     httpPort,
				MJPEGPort:   mjpegPort,
			})
			if err != nil {
				b.Fatal(err)
			}
			defer cl.Close(false, "")

			sess, err := screen.StartMJPEGSession(context.Background(), screen.MJPEGSessionConfig{
				Source:              cl,
				SessionID:           sid,
				Rights:              screen.RightsInteract,
				DeviceKind:          screen.DeviceKindSimulator,
				Window:              wda.WindowSize{Width: 390, Height: 844},
				InitialWidth:        160,
				InitialHeight:       120,
				InitialCreditWindow: 1 << 30,
			})
			if err != nil {
				b.Fatal(err)
			}
			defer sess.Close()

			laneCtx, laneCancel := context.WithCancel(context.Background())
			lane, cv, ci := newPipeScreenLane(tunnel.PathDirectLAN, 1)
			laneDone := make(chan struct{})
			go func() {
				defer close(laneDone)
				screen.ServeMJPEGOverLane(laneCtx, sess, lane, nil)
			}()

			recH, err := screen.ReadRawRecord(cv)
			if err != nil {
				b.Fatal(err)
			}
			hello, err := screen.DecodeHelloRecord(recH.Body)
			if err != nil {
				b.Fatal(err)
			}
			if err := screen.WriteJSONRecord(ci, screen.RecordControl, screen.ControlMessage{
				Op: "stream", StreamGen: hello.StreamGen,
			}); err != nil {
				b.Fatal(err)
			}
			// Warm up 1 frame so TCP/WDA reader and subscriber are settled.
			triggerCh <- 0
			if _, err := screen.ReadRawRecord(cv); err != nil {
				b.Fatal(err)
			}

			var seqCount atomic.Uint64
			b.ReportAllocs()
			b.SetBytes(int64(len(frames[0])))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				idx := (i + 1) & 1
				triggerCh <- idx
				rec, rerr := screen.ReadRawRecord(cv)
				if rerr != nil {
					b.Fatal(rerr)
				}
				if rec.Type != screen.RecordVideo || len(rec.Body) != 25+len(frames[idx]) {
					b.Fatalf("unexpected record type=%v len=%d want %d", rec.Type, len(rec.Body), 25+len(frames[idx]))
				}
				seqCount.Add(1)
				benchRawRecordSink = rec
			}
			b.StopTimer()
			close(stopSrv)
			_ = cv.Close()
			_ = ci.Close()
			laneCancel()
			<-laneDone
			_ = cl.Close(false, "")
			_ = sess.Close()
			<-srvDone
		})
	}
}

func httpHandlerOK(sid string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"value":null,"sessionId":%q}`, sid)
	})
}
