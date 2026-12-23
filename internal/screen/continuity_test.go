package screen_test

// What a viewer of a remote lease sees when routes and captures change below
// its connection to screen.sock: a route change within a tier leaves no trace,
// and a capture that starts again is a new stream generation on the same
// connection, never an End.

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// localScreenConn is a raw screen.sock client that records every record.
type localScreenConn struct {
	t    testing.TB
	conn net.Conn
	mu   sync.Mutex
	recs []screen.RawRecord
	err  error
	done chan struct{}
	wake chan struct{}
}

func dialLocalScreen(t *testing.T, sock string) *localScreenConn {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("dial screen.sock: %v", err)
	}
	return recordConn(t, conn)
}

func recordConn(t testing.TB, conn net.Conn) *localScreenConn {
	c := &localScreenConn{t: t, conn: conn, done: make(chan struct{}), wake: make(chan struct{}, 1)}
	go func() {
		defer close(c.done)
		for {
			rec, err := screen.ReadRawRecord(conn)
			c.mu.Lock()
			if err != nil {
				c.err = err
				c.mu.Unlock()
				select {
				case c.wake <- struct{}{}:
				default:
				}
				return
			}
			c.recs = append(c.recs, rec)
			c.mu.Unlock()
			select {
			case c.wake <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close(); <-c.done })
	return c
}

func (c *localScreenConn) send(typ screen.RecordType, v any) {
	c.t.Helper()
	if err := screen.WriteJSONRecord(c.conn, typ, v); err != nil {
		c.t.Fatalf("write local record: %v", err)
	}
}

func (c *localScreenConn) snapshot() ([]screen.RawRecord, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]screen.RawRecord(nil), c.recs...), c.err
}

// waitFor polls until pred holds over the records seen so far.
func (c *localScreenConn) waitFor(d time.Duration, what string, pred func([]screen.RawRecord) bool) []screen.RawRecord {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		recs, err := c.snapshot()
		if pred(recs) {
			return recs
		}
		if err != nil {
			c.t.Fatalf("waiting for %s: connection ended: %v (records: %s)", what, err, describeRecords(recs))
		}
		left := time.Until(deadline)
		if left <= 0 {
			c.t.Fatalf("timed out waiting for %s (records: %s)", what, describeRecords(recs))
		}
		select {
		case <-c.wake:
		case <-time.After(min(left, 50*time.Millisecond)):
		}
	}
}

func describeRecords(recs []screen.RawRecord) string {
	var b strings.Builder
	for i, r := range recs {
		if i > 0 {
			b.WriteByte(' ')
		}
		switch r.Type {
		case screen.RecordHello:
			var h screen.HelloMessage
			_ = screen.DecodeJSONRecord(r.Body, &h)
			b.WriteString("hello(gen=" + h.StreamGen + ")")
		case screen.RecordVideo:
			vf, _ := screen.DecodeVideoRecord(r.Body)
			switch {
			case vf.Flags&screen.FlagVideoConfig != 0:
				b.WriteString("cfg")
			case vf.Flags&screen.FlagVideoKeyFrame != 0:
				b.WriteString("idr")
			default:
				b.WriteString("p")
			}
		case screen.RecordStatus:
			var st screen.StatusMessage
			_ = screen.DecodeJSONRecord(r.Body, &st)
			b.WriteString("status(" + st.State + ")")
		case screen.RecordEnd:
			b.WriteString("END:" + string(r.Body))
		case screen.RecordAck:
			b.WriteString("ack:" + string(r.Body))
		default:
			b.WriteString("?")
		}
	}
	return b.String()
}

func helloGens(recs []screen.RawRecord) []string {
	var out []string
	for _, r := range recs {
		if r.Type == screen.RecordHello {
			var h screen.HelloMessage
			if screen.DecodeJSONRecord(r.Body, &h) == nil {
				out = append(out, h.StreamGen)
			}
		}
	}
	return out
}

func countType(recs []screen.RawRecord, typ screen.RecordType) int {
	n := 0
	for _, r := range recs {
		if r.Type == typ {
			n++
		}
	}
	return n
}

func statusStates(recs []screen.RawRecord) []string {
	var out []string
	for _, r := range recs {
		if r.Type == screen.RecordStatus {
			var st screen.StatusMessage
			if screen.DecodeJSONRecord(r.Body, &st) == nil {
				out = append(out, st.State)
			}
		}
	}
	return out
}

// lastHelloIndex returns the index of the last Hello advertising gen.
func lastHelloIndex(recs []screen.RawRecord, gen string) int {
	idx := -1
	for i, r := range recs {
		if r.Type != screen.RecordHello {
			continue
		}
		var h screen.HelloMessage
		if screen.DecodeJSONRecord(r.Body, &h) == nil && h.StreamGen == gen {
			idx = i
		}
	}
	return idx
}

// videoAfter returns the video frames after index i.
func videoAfter(recs []screen.RawRecord, i int) []screen.VideoFrame {
	var out []screen.VideoFrame
	for _, r := range recs[i+1:] {
		if r.Type == screen.RecordVideo {
			if vf, err := screen.DecodeVideoRecord(r.Body); err == nil {
				out = append(out, vf)
			}
		}
	}
	return out
}

// releaseLog counts scrcpy touch UP/CANCEL and key UP control writes.
type releaseLog struct {
	touchUp, keyUp, any atomic.Int64
}

func (l *releaseLog) attach(up *screen.FakeUpstreamForTest) {
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		l.any.Add(1)
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			l.keyUp.Add(1)
		}
		if op == 2 && len(raw) >= 2 && (raw[1] == 1 || raw[1] == 3) {
			l.touchUp.Add(1)
		}
	})
}

// lastAck decodes the last RecordAck in recs.
func lastAck(recs []screen.RawRecord) screen.AckMessage {
	var ack screen.AckMessage
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Type == screen.RecordAck {
			_ = screen.DecodeJSONRecord(recs[i].Body, &ack)
			break
		}
	}
	return ack
}

func (c *localScreenConn) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.recs)
}

// relayTier is a picture that every route can carry.
var relayTier = tunnel.ScreenOpenRequest{MaxSize: 1024, MaxFPS: 20, VideoBitRate: 1_000_000}

// dialGen1 connects to the pair's screen.sock and returns the first hello.
func dialGen1(t *testing.T, p *testScreenPair) (*localScreenConn, screen.HelloMessage) {
	t.Helper()
	lc := dialLocalScreen(t, p.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	if g := helloGens(recs); g[0] != "1" {
		t.Fatalf("first hello stream_gen = %v, want \"1\"", g)
	}
	var h screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &h)
	return lc, h
}

func watchGen1(lc *localScreenConn) {
	lc.t.Helper()
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })
}

// input sends in and returns its acknowledgement.
func (c *localScreenConn) input(in screen.InputMessage) screen.AckMessage {
	c.t.Helper()
	c.send(screen.RecordInput, in)
	var ack screen.AckMessage
	c.waitFor(5*time.Second, "an ack", func(r []screen.RawRecord) bool {
		ack = lastAck(r)
		return ack.ID == in.ID
	})
	return ack
}

func touchDown(id uint64, h screen.HelloMessage) screen.InputMessage {
	return screen.InputMessage{ID: id, Epoch: h.Epoch, StreamGen: h.StreamGen, Op: "touch", Action: "down", PointerID: 3, X: 10, Y: 20, Width: uint16(h.Width), Height: uint16(h.Height), Pressure: 1}
}

func key(id uint64, h screen.HelloMessage, action string, code int32) screen.InputMessage {
	return screen.InputMessage{ID: id, Epoch: h.Epoch, StreamGen: h.StreamGen, Op: "key", Action: action, Keycode: code}
}

func text(id uint64, h screen.HelloMessage, s string) screen.InputMessage {
	return screen.InputMessage{ID: id, Epoch: h.Epoch, StreamGen: h.StreamGen, Op: "text", Text: s}
}

// waitLiveOn waits for the picture of gen and returns every record so far and
// the generation's newest hello.
func waitLiveOn(lc *localScreenConn, gen string) ([]screen.RawRecord, screen.HelloMessage) {
	lc.t.Helper()
	recs := lc.waitFor(10*time.Second, "live video on gen "+gen, func(r []screen.RawRecord) bool {
		hi := lastHelloIndex(r, gen)
		st := statusStates(r)
		return hi >= 0 && len(videoAfter(r, hi)) > 0 && len(st) > 0 && st[len(st)-1] == screen.StatusLive
	})
	var h screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[lastHelloIndex(recs, gen)].Body, &h)
	return recs, h
}

// A picture that every route can carry does not notice that the direct route
// dies, that the relay takes over, and that direct comes back: one capture, no
// status, no new hello, and what is held down stays down.
func TestRouteChangeWithinATierLeavesNoTrace(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-ROUTE")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up, ask: relayTier})
	lc, h := dialGen1(t, pair)
	watchGen1(lc)
	var rel releaseLog
	rel.attach(up)
	if ack := lc.input(touchDown(1, h)); !ack.OK {
		t.Fatalf("touch down ack = %+v", ack)
	}
	flows := func(what string, path tunnel.PathKind) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); pair.host.Path() != path || pair.caller.Path() != path; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: host on %q, caller on %q, want %q", what, pair.host.Path(), pair.caller.Path(), path)
			}
		}
		n := countType(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }(), screen.RecordVideo)
		lc.waitFor(5*time.Second, what, func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= n+20 })
	}
	pair.wire.Cut.Store(true)
	flows("video over the relay", tunnel.PathRelay)
	pair.wire.Cut.Store(false)
	flows("video over direct again", tunnel.PathDirectLAN)
	recs, err := lc.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range helloGens(recs) {
		if g != "1" {
			t.Fatalf("a route change started stream generation %s", g)
		}
	}
	if n := countType(recs, screen.RecordStatus); n != 0 {
		t.Fatalf("a route change showed: %s", describeRecords(recs))
	}
	if n := up.InstanceCountForTest(); n != 1 {
		t.Fatalf("scrcpy-server launched %d times, want once", n)
	}
	if rel.touchUp.Load() != 0 {
		t.Fatal("a route change released the touch")
	}
	var last uint64
	for _, vf := range videoAfter(recs, -1) {
		if vf.Seq <= last {
			t.Fatalf("frame %d after frame %d", vf.Seq, last)
		}
		last = vf.Seq
	}
}

// A picture the relay cannot carry waits out a short failure of its direct
// route: nothing starts again.
func TestShortDirectFailureRestartsNoCapture(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-HOLD")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up})
	lc, _ := dialGen1(t, pair)
	watchGen1(lc)
	pair.wire.Cut.Store(true)
	time.Sleep(450 * time.Millisecond)
	pair.wire.Cut.Store(false)
	n := countType(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }(), screen.RecordVideo)
	lc.waitFor(5*time.Second, "video after the failure", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= n+20 })
	time.Sleep(time.Second)
	recs, _ := lc.snapshot()
	if gens := helloGens(recs); gens[len(gens)-1] != "1" || countType(recs, screen.RecordStatus) != 0 || pair.screen.Captures() != 1 {
		t.Fatalf("a failure of 450 ms restarted the capture: %s", describeRecords(recs))
	}
}

// A picture the relay cannot carry starts again under the relay's ceilings
// after the hold. The viewer sees reconnecting, a new generation from a fresh
// keyframe, and live; what was held down is released once, on the device that
// received it; a record of the old generation reaches nothing.
func TestLostDirectRouteRestartsAtTheRelayTier(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-CONT")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up})
	lc, h := dialGen1(t, pair)
	watchGen1(lc)
	if _, _, args, _ := up.LastInstanceInfo(); !strings.Contains(strings.Join(args, " "), "max_size=1920") {
		t.Fatalf("direct capture args %v", args)
	}
	var rel releaseLog
	rel.attach(up)
	for _, in := range []screen.InputMessage{touchDown(1, h), key(2, h, "down", 4)} {
		if ack := lc.input(in); !ack.OK {
			t.Fatalf("ack = %+v, want ok", ack)
		}
	}
	if rel.touchUp.Load() != 0 || rel.keyUp.Load() != 0 {
		t.Fatalf("held inputs released before the cut: touchUp=%d keyUp=%d", rel.touchUp.Load(), rel.keyUp.Load())
	}

	cutAt := lc.len()
	cut := time.Now()
	pair.wire.Cut.Store(true)
	recs, h2 := waitLiveOn(lc, "2")
	if took := time.Since(cut); took < 700*time.Millisecond {
		t.Fatalf("the capture restarted after %v, before the hold was over", took)
	}
	after := recs[cutAt:]
	if n := countType(after, screen.RecordEnd); n != 0 {
		t.Fatalf("a lost route sent %d End records: %s", n, describeRecords(after))
	}
	if st := statusStates(after); st[0] != screen.StatusReconnecting {
		t.Fatalf("statuses after the cut = %v, want reconnecting first", st)
	}
	vids := videoAfter(recs, lastHelloIndex(recs, "2"))
	if vids[0].Flags&screen.FlagVideoKeyFrame == 0 && vids[0].Flags&screen.FlagVideoConfig == 0 {
		t.Fatalf("gen 2 does not begin with a keyframe: %s", describeRecords(after))
	}
	if _, _, args, _ := up.LastInstanceInfo(); !strings.Contains(strings.Join(args, " "), "max_size=1024") {
		t.Fatalf("capture args over the relay %v", args)
	}
	if n := up.InstanceCountForTest(); n != 2 {
		t.Fatalf("scrcpy-server launched %d times, want 2", n)
	}
	if rel.touchUp.Load() != 1 || rel.keyUp.Load() != 1 {
		t.Fatalf("held inputs released touchUp=%d keyUp=%d, want exactly 1 each", rel.touchUp.Load(), rel.keyUp.Load())
	}

	before := rel.any.Load()
	if ack := lc.input(key(3, h, "up", 4)); ack.OK || !ack.Interrupted || ack.Code != "" {
		t.Fatalf("stale input ack = %+v, want interrupted without a code", ack)
	}
	time.Sleep(100 * time.Millisecond)
	if got := rel.any.Load(); got != before {
		t.Fatalf("a stale input reached the device (%d control writes)", got-before)
	}
	if ack := lc.input(key(4, h2, "down", 5)); !ack.OK {
		t.Fatalf("gen 2 input ack = %+v, want ok", ack)
	}
}

// Once direct is back, a still screen goes back to the full picture at once,
// and one with something held down waits.
func TestDirectRouteBackRaisesTheTierOnAStillScreen(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-RAISE")
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up})
	lc, _ := dialGen1(t, pair)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 1 })
	pair.wire.Cut.Store(true)
	_, h2 := waitLiveOn(lc, "2")
	if ack := lc.input(touchDown(1, h2)); !ack.OK {
		t.Fatalf("touch down ack = %+v", ack)
	}
	pair.wire.Cut.Store(false)
	time.Sleep(3 * time.Second)
	if n := pair.screen.Captures(); n != 2 {
		t.Fatalf("%d captures while a finger is down, want 2", n)
	}
	in := touchDown(2, h2)
	in.Action, in.Pressure = "up", 0
	if ack := lc.input(in); !ack.OK {
		t.Fatalf("touch up ack = %+v", ack)
	}
	waitLiveOn(lc, "3")
	if _, _, args, _ := up.LastInstanceInfo(); !strings.Contains(strings.Join(args, " "), "max_size=1920") {
		t.Fatalf("capture args over direct again %v", args)
	}
}

// The end of the lane ends the capture; Owner Stop ends it too, with its
// cleanup registered before it returns, and no capture starts afterwards.
func TestCaptureEndsWithTheLaneAndWithStop(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STOP")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{up: up})
	dialGen1(t, pair)
	scid, _, _, _ := up.LastInstanceInfo()
	_ = pair.proxy.Close()
	for end := time.Now().Add(5 * time.Second); up.HasAliveScrcpy(scid) || pair.screen.RunningForTest(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the capture outlived its lane")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	lane, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if rec, err := screen.ReadRawRecord(lane.Control); err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("second lane: %v %v", rec.Type, err)
	}
	scid, _, _, _ = up.LastInstanceInfo()
	pair.screen.Close(envelope.CodePreempted)
	pair.bridge.WaitCleanup()
	if up.HasAliveScrcpy(scid) {
		t.Fatal("WaitCleanup returned with the scrcpy-server still alive")
	}
	if lane, err = pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil {
		if rec, err := screen.ReadRawRecord(lane.Control); err == nil && rec.Type != screen.RecordEnd {
			t.Fatalf("a lane after Stop got record %d, want an End", rec.Type)
		}
	}
	if n := up.InstanceCountForTest(); n != 2 {
		t.Fatalf("scrcpy-server launched %d times, want 2: none after Stop", n)
	}
}

// holdText stalls the device writer on a text for hold and returns once that
// write began, with the count of what waits behind it.
func holdText(t *testing.T, pair *testScreenPair, lc *localScreenConn, id uint64, h screen.HelloMessage, hold time.Duration) (queued func(n int)) {
	t.Helper()
	held, waiting := screen.HoldControlWriteForTest(pair.screen, []byte("hold-text"), hold)
	lc.send(screen.RecordInput, text(id, h, "hold-text"))
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held device write never started")
	}
	return func(n int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); waiting() < n; time.Sleep(2 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d inputs queued behind the held write, want %d", waiting(), n)
			}
		}
	}
}

// An input the Host queued for the device under a capture that then ends
// never reaches the device, and a writer stuck past the bound does not hold
// the next capture up.
func TestQueuedInputNeverOutlivesItsCapture(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-RETIRE")
	up.SetContinuous(20*time.Millisecond, 512)
	var lateWrites atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if bytes.Contains(raw, []byte("late-text")) {
			lateWrites.Add(1)
		}
	})
	pair := startScreenPair(t, pairOpts{routes: directAndRelay, up: up})
	lc, h := dialGen1(t, pair)
	watchGen1(lc)
	if ack := lc.input(key(1, h, "down", 29)); !ack.OK {
		t.Fatalf("key down ack = %+v", ack)
	}
	const stall = 6 * time.Second
	queued := holdText(t, pair, lc, 2, h, stall)
	lc.send(screen.RecordInput, text(3, h, "late-text"))
	queued(1)
	cut := time.Now()
	pair.wire.Cut.Store(true)
	waitLiveOn(lc, "2")
	if took := time.Since(cut); took > 4*time.Second {
		t.Fatalf("the next capture came after %v: it waited for the stuck writer", took)
	}
	time.Sleep(time.Until(cut.Add(stall + 500*time.Millisecond)))
	if n := lateWrites.Load(); n != 0 {
		t.Fatalf("an input queued under the ended capture reached the device %d time(s)", n)
	}
}

// A key whose DOWN reached the device and whose UP was still queued when the
// capture ended is released on the device: the release follows what the device
// received, not what was queued.
func TestDroppedUpStillReleasesTheDevice(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-UPREL")
	up.SetContinuous(20*time.Millisecond, 512)
	var rel releaseLog
	rel.attach(up)
	pair := startScreenPair(t, pairOpts{up: up})
	lc, h := dialGen1(t, pair)
	if ack := lc.input(key(1, h, "down", 29)); !ack.OK {
		t.Fatalf("key down ack = %+v", ack)
	}
	queued := holdText(t, pair, lc, 2, h, 150*time.Millisecond)
	lc.send(screen.RecordInput, key(3, h, "up", 29))
	queued(1)
	_ = pair.proxy.ActiveLaneForTest().Close()
	time.Sleep(500 * time.Millisecond)
	if n := rel.keyUp.Load(); n != 1 {
		t.Fatalf("device key UPs = %d, want exactly 1 for the key held when the lane ended", n)
	}
}

// Whatever was queued before a release goes first, so a DOWN that the device
// accepts after the release was asked for is still released.
func TestReleaseFollowsAQueuedDown(t *testing.T) {
	t.Parallel()
	for name, release := range map[string]func(*testScreenPair, *localScreenConn){
		"connection closed": func(_ *testScreenPair, lc *localScreenConn) { _ = lc.conn.Close() },
		"stop":              func(p *testScreenPair, _ *localScreenConn) { p.screen.Close(envelope.CodePreempted) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			up := screen.StartFakeUpstreamForTest(t, "USB-SCR-QREL")
			up.SetContinuous(20*time.Millisecond, 512)
			var rel releaseLog
			rel.attach(up)
			pair := startScreenPair(t, pairOpts{up: up})
			lc, h := dialGen1(t, pair)
			queued := holdText(t, pair, lc, 1, h, 100*time.Millisecond)
			lc.send(screen.RecordInput, key(2, h, "down", 29))
			queued(1)
			release(pair, lc)
			time.Sleep(500 * time.Millisecond)
			if n := rel.keyUp.Load(); n != 1 {
				t.Fatalf("device key UPs = %d, want 1", n)
			}
		})
	}
}

// restart ends the capture on the device side and returns the next one's
// hello.
func restart(t *testing.T, up *screen.FakeUpstreamForTest, lc *localScreenConn) screen.HelloMessage {
	t.Helper()
	up.CrashScrcpyForTest(t, "")
	_, h := waitLiveOn(lc, "2")
	return h
}

// A record that echoes an older generation never acts on the capture that
// runs, and a remote screen.sock refuses lane-scoped records without
// stream_gen.
func TestStaleControlNeverTouchesTheNextCapture(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STALE")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{up: up})
	a := dialLocalScreen(t, pair.proxy.SocketPath())
	lc, h1 := dialGen1(t, pair)
	if ack := a.input(text(1, h1, "gen1")); !ack.OK {
		t.Fatalf("gen 1 text ack = %+v", ack)
	}
	watchGen1(lc)
	h2 := restart(t, up, lc)

	var rel releaseLog
	rel.attach(up)
	if ack := lc.input(touchDown(10, h2)); !ack.OK {
		t.Fatalf("gen 2 touch down ack = %+v, want ok", ack)
	}
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	// a sent input under gen 1 only: its end releases nothing of gen 2.
	_ = a.conn.Close()
	time.Sleep(400 * time.Millisecond)
	recs, _ := lc.snapshot()
	nVid := countType(recs, screen.RecordVideo)
	lc.waitFor(5*time.Second, "video still flowing", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) > nVid+2 })

	untagged := key(11, h2, "down", 4)
	untagged.StreamGen = ""
	if ack := lc.input(untagged); ack.OK || ack.Code != envelope.CodeInvalidInput {
		t.Fatalf("untagged input ack = %+v, want invalid_input", ack)
	}
	recs, _ = lc.snapshot()
	nAcks := countType(recs, screen.RecordAck)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream"})
	recs = lc.waitFor(5*time.Second, "untagged stream refused", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.OK || ack.Code != envelope.CodeInvalidInput {
		t.Fatalf("untagged stream ack = %+v, want invalid_input", ack)
	}
	if n := rel.touchUp.Load(); n != 0 {
		t.Fatalf("a stale or refused record released the gen 2 touch (%d CANCEL/UP)", n)
	}
}

// A shot between two captures fails at once and retryable, and so does one
// whose capture ends after it was admitted.
func TestShotBetweenCapturesFailsPromptly(t *testing.T) {
	t.Parallel()
	for _, admitted := range []bool{false, true} {
		t.Run(map[bool]string{false: "during the gap", true: "cut after admission"}[admitted], func(t *testing.T) {
			t.Parallel()
			up := screen.StartFakeUpstreamForTest(t, "USB-SCR-SHOTGAP")
			up.SetContinuous(20*time.Millisecond, 512)
			pair := startScreenPair(t, pairOpts{up: up})
			lc, _ := dialGen1(t, pair)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			release := up.HoldLaunchForTest()
			defer release()
			crash := func() {
				up.CrashScrcpyForTest(t, "")
				lc.waitFor(5*time.Second, "reconnecting", func(r []screen.RawRecord) bool { return len(statusStates(r)) > 0 })
			}
			if admitted {
				pair.proxy.SetBeforeShotWriteForTest(sync.OnceFunc(crash))
			} else {
				crash()
			}
			cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer cl.Close()
			start := time.Now()
			_, err = cl.Shot(ctx, false)
			if ae := envelope.As(err); err == nil || ae.Code != envelope.CodeSuperseded || !ae.Retryable {
				t.Fatalf("shot = %v, want a retryable superseded", err)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("the shot took %v, want a prompt failure", took)
			}
			release()
			lc.waitFor(10*time.Second, "gen 2 after the gap", func(r []screen.RawRecord) bool { return lastHelloIndex(r, "2") >= 0 })
		})
	}
}

// A viewer that stops reading holds back neither another one's picture and
// next capture, nor the lease; when it reads again it gets fresh video.
func TestStuckViewerNeverBlocksAnother(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STUCK")
	up.SetContinuous(10*time.Millisecond, 32*1024) // fills the socket buffers
	pair := startScreenPair(t, pairOpts{up: up})
	stuck, err := net.Dial("unix", pair.proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Close()
	if rec, err := screen.ReadRawRecord(stuck); err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("stuck client hello: %+v %v", rec, err)
	}
	if err := screen.WriteJSONRecord(stuck, screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	watcher, _ := dialGen1(t, pair)
	watchGen1(watcher)
	n := countType(func() []screen.RawRecord { r, _ := watcher.snapshot(); return r }(), screen.RecordVideo)
	time.Sleep(5 * time.Second)
	watcher.waitFor(5*time.Second, "video beside the stuck client", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= n+50 })
	restart(t, up, watcher)
	select {
	case <-pair.host.Done():
		t.Fatalf("the lease ended: %s", pair.host.CloseReport().Cause)
	default:
	}
	_ = stuck.SetReadDeadline(time.Now().Add(5 * time.Second))
	for gen2, videos := false, 0; videos < 3; {
		r, err := screen.ReadRawRecord(stuck)
		if err != nil {
			t.Fatalf("the stuck client after the stall: %v", err)
		}
		switch {
		case r.Type == screen.RecordHello:
			gen2 = helloGens([]screen.RawRecord{r})[0] == "2"
		case r.Type == screen.RecordVideo && gen2:
			videos++
		}
	}
}

// flakySession fails its first opens the way a network does.
type flakySession struct {
	screen.RemoteScreenSession
	fails atomic.Int32
}

func (s *flakySession) OpenScreen(ctx context.Context, req tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	if s.fails.Add(-1) >= 0 {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "the network dropped the open")
	}
	return s.RemoteScreenSession.OpenScreen(ctx, req)
}

// A first open that the network drops is tried again: the viewer that is
// already connected gets the picture, never an End.
func TestFirstOpenSurvivesTransportFailure(t *testing.T) {
	t.Parallel()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-FIRST")
	up.SetContinuous(20*time.Millisecond, 512)
	pair := startScreenPair(t, pairOpts{up: up, noProxy: true})
	sess := &flakySession{RemoteScreenSession: pair.remoteSess}
	sess.fails.Store(2)
	var err error
	pair.proxy, err = screen.StartRemoteProxy(screen.RemoteProxyConfig{Session: sess, StateDir: screen.ShortTmpDirForTest(t), LeaseID: pair.ticket.LeaseID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pair.proxy.Close() })
	lc, _ := dialGen1(t, pair)
	watchGen1(lc)
}
