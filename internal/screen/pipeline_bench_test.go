package screen_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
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
