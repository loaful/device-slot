package screen_test

// v0.9.0 Goal 02 Slice 1: lease-scoped screen continuity (spec §11). A screen
// lane lost with the lease alive never ends the screen: the Host parks its
// one capture, the Caller keeps screen.sock and every local connection open,
// and the reattached lane announces a new stream generation and starts from
// a fresh IDR.

import (
	"bytes"
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// localScreenConn is a raw screen.sock client that records every record.
type localScreenConn struct {
	t    *testing.T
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

// laneKiller records the Caller's relay screen video WebSockets so a test
// can drop one with the ctl and data lanes still alive.
type laneKiller struct {
	mu    sync.Mutex
	video []*websocket.Conn
}

func (k *laneKiller) wrap(base tunnel.DataChannelDialer) tunnel.DataChannelDialer {
	return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		c, err := base(ctx, leaseID, channel, role)
		if err == nil && strings.HasPrefix(channel, "v") && role == "caller" {
			k.mu.Lock()
			k.video = append(k.video, c)
			k.mu.Unlock()
		}
		return c, err
	}
}

func (k *laneKiller) killLast(t *testing.T) {
	t.Helper()
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.video) == 0 {
		t.Fatal("no relay screen video lane was dialed")
	}
	_ = k.video[len(k.video)-1].CloseNow()
}

func (k *laneKiller) dialed() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.video)
}

func TestScreenContinuityRelayVideoLaneLossReattachesParkedCapture(t *testing.T) {
	runScreenContinuity(t, lend.TransportRelay)
}

func TestScreenContinuityDirectStreamResetReattachesParkedCapture(t *testing.T) {
	runScreenContinuity(t, lend.TransportDirect)
}

func runScreenContinuity(t *testing.T, transport lend.TransportMode) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-CONT")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	var wrap func(tunnel.DataChannelDialer) tunnel.DataChannelDialer
	if transport == lend.TransportRelay {
		wrap = killer.wrap
	}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, transport, up, 0, 0, tunnel.ScreenOpenRequest{}, wrap, nil,
		screenPairParking{parking: parking})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	if g := helloGens(recs); len(g) == 0 || g[0] != "1" {
		t.Fatalf("first hello stream_gen = %v, want \"1\"", g)
	}
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 5 })

	// Hold a touch and a key down across the cut.
	var rel releaseLog
	rel.attach(up)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "touch", Action: "down", PointerID: 3, X: 10, Y: 20, Width: uint16(hello.Width), Height: uint16(hello.Height), Pressure: 1})
	lc.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "down", Keycode: 4})
	lc.waitFor(5*time.Second, "acks for held inputs", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) >= 2 })
	if rel.touchUp.Load() != 0 || rel.keyUp.Load() != 0 {
		t.Fatalf("held inputs released before the cut: touchUp=%d keyUp=%d", rel.touchUp.Load(), rel.keyUp.Load())
	}

	// Cut the screen lane only: the carrier and the lease stay up.
	cutAt := len(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }())
	switch transport {
	case lend.TransportRelay:
		killer.killLast(t)
	default:
		lane := pair.proxy.ActiveLaneForTest()
		if lane == nil {
			t.Fatal("no active direct screen lane")
		}
		_ = lane.Video.Close()
		_ = lane.Input.Close()
	}

	recs = lc.waitFor(10*time.Second, "gen 2 hello and live status", func(r []screen.RawRecord) bool {
		st := statusStates(r[cutAt:])
		hi := lastHelloIndex(r, "2")
		return hi >= 0 && len(videoAfter(r, hi)) > 0 && len(st) >= 2 && st[len(st)-1] == screen.StatusLive
	})
	after := recs[cutAt:]
	if n := countType(after, screen.RecordEnd); n != 0 {
		t.Fatalf("lane loss sent %d End records to the local connection: %s", n, describeRecords(after))
	}
	if st := statusStates(after); st[0] != screen.StatusReconnecting {
		t.Fatalf("status after the cut = %v, want reconnecting first then live", st)
	}
	hi := lastHelloIndex(recs, "2")
	vids := videoAfter(recs, hi)
	// The new attachment starts from a fresh config + IDR, never a replay of
	// the cached GOP: its first decodable frame is a keyframe (the fake
	// device carries SPS/PPS inline), and every frame is newer than anything
	// sent before the cut (a replay resends cached seqs).
	var maxPre uint64
	for _, vf := range videoAfter(recs[:cutAt], -1) {
		if vf.Seq > maxPre {
			maxPre = vf.Seq
		}
	}
	if len(vids) == 0 {
		t.Fatalf("no video after the gen 2 hello: %s", describeRecords(recs[hi:]))
	}
	for _, vf := range vids {
		if vf.Flags&screen.FlagVideoConfig != 0 {
			continue
		}
		if vf.Flags&screen.FlagVideoKeyFrame == 0 {
			t.Fatalf("first decodable frame after the gen 2 hello is not an IDR: %s", describeRecords(recs[hi:]))
		}
		break
	}
	for _, vf := range vids {
		if vf.Flags&screen.FlagVideoConfig == 0 && vf.Seq <= maxPre {
			t.Fatalf("gen 2 replayed frame seq %d sent before the cut (max %d): %s", vf.Seq, maxPre, describeRecords(recs[hi:]))
		}
	}
	lc.waitFor(5*time.Second, "video on gen 2", func(r []screen.RawRecord) bool { return len(videoAfter(r, hi)) >= 5 })

	starts, resumes := parking.Stats()
	if starts != 1 || resumes != 1 {
		t.Fatalf("capture starts=%d resumes=%d, want 1 start and 1 reattach", starts, resumes)
	}
	if n := up.InstanceCountForTest(); n != 1 {
		t.Fatalf("scrcpy-server launched %d times, want once", n)
	}
	// The Host released the held touch and key once, before the new
	// attachment admits input.
	if rel.touchUp.Load() != 1 || rel.keyUp.Load() != 1 {
		t.Fatalf("held inputs released touchUp=%d keyUp=%d, want exactly 1 each", rel.touchUp.Load(), rel.keyUp.Load())
	}
	if transport == lend.TransportRelay && killer.dialed() != 2 {
		t.Fatalf("relay screen video lanes dialed = %d, want 2 (v1-1 then v1-2)", killer.dialed())
	}

	// A record still echoing gen 1 never reaches the device: interrupted.
	before := rel.any.Load()
	nAcks := countType(recs, screen.RecordAck)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 3, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "up", Keycode: 4})
	recs = lc.waitFor(5*time.Second, "interrupted ack for a stale gen", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	var ack screen.AckMessage
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Type == screen.RecordAck {
			_ = screen.DecodeJSONRecord(recs[i].Body, &ack)
			break
		}
	}
	if ack.ID != 3 || ack.OK || !ack.Interrupted || ack.Code != "" {
		t.Fatalf("stale-gen input ack = %+v, want id 3 interrupted with no error code", ack)
	}
	time.Sleep(100 * time.Millisecond)
	if got := rel.any.Load(); got != before {
		t.Fatalf("a stale-gen input reached the device (%d control writes)", got-before)
	}

	// Input on the new generation is executed (the fresh IDR may also have
	// moved the geometry epoch: use the latest Hello).
	var hello2 screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[lastHelloIndex(recs, "2")].Body, &hello2)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 4, Epoch: hello2.Epoch, StreamGen: "2", Op: "key", Action: "down", Keycode: 5})
	recs = lc.waitFor(5*time.Second, "ack on gen 2", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks+1 })
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].Type == screen.RecordAck {
			ack = screen.AckMessage{}
			_ = screen.DecodeJSONRecord(recs[i].Body, &ack)
			break
		}
	}
	if ack.ID != 4 || !ack.OK {
		t.Fatalf("gen 2 input ack = %+v, want ok", ack)
	}
	if _, err := lc.snapshot(); err != nil {
		t.Fatalf("local connection closed across the switch: %v", err)
	}
}

// A capture parked with no lane attached is closed by the TTL, and a later
// open starts a fresh capture under a new stream generation.
func TestScreenContinuityParkTTLClosesCapture(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-TTL")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(300 * time.Millisecond)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	scid, _, _, _ := up.LastInstanceInfo()
	// Close the proxy (the Caller went away): the Host parks, then the TTL
	// closes the capture.
	_ = pair.proxy.Close()
	deadline := time.Now().Add(5 * time.Second)
	for up.HasAliveScrcpy(scid) {
		if time.Now().After(deadline) {
			t.Fatalf("parked capture still alive after its TTL (parked=%v)", parking.Parked())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if parking.Parked() {
		t.Fatal("parking still holds a capture after its TTL")
	}
}

// Owner Stop closes a capture parked with no lane attached.
func TestScreenContinuityStopClosesParkedCapture(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STOP")
	up.SetContinuous(20*time.Millisecond, 512)
	parking := screen.NewHostParking(time.Minute)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil, nil,
		screenPairParking{parking: parking})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	scid, _, _, _ := up.LastInstanceInfo()
	_ = pair.proxy.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !parking.Parked() {
		if time.Now().After(deadline) {
			t.Fatal("capture was not parked after its lane closed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	parking.Close("preempted")
	for up.HasAliveScrcpy(scid) {
		if time.Now().After(deadline) {
			t.Fatal("Stop did not close the parked capture")
		}
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil {
		// The Host answers the open, but the prepared capture is refused
		// once the parking is closed: no new capture starts.
		time.Sleep(200 * time.Millisecond)
	}
	if n := up.InstanceCountForTest(); n != 1 {
		t.Fatalf("scrcpy-server launched %d times after Stop closed the parking, want 1", n)
	}
}

// A Stop that closes a parked capture registers its cleanup before it
// returns: the lease owner's WaitCleanup right after it already finds the
// scrcpy-server gone (no slot release with screen cleanup still running).
func TestScreenContinuityStopCleanupJoinedByWaitCleanup(t *testing.T) {
	for i := 0; i < 5; i++ {
		up := screen.StartFakeUpstreamForTest(t, "USB-SCR-JOIN")
		up.SetContinuous(20*time.Millisecond, 512)
		parking := screen.NewHostParking(time.Minute)
		pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil, nil,
			screenPairParking{parking: parking})
		lc := dialLocalScreen(t, pair.proxy.SocketPath())
		lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
		scid, _, _, _ := up.LastInstanceInfo()
		_ = pair.proxy.Close()
		deadline := time.Now().Add(5 * time.Second)
		for !parking.Parked() {
			if time.Now().After(deadline) {
				t.Fatal("capture was not parked after its lane closed")
			}
			time.Sleep(5 * time.Millisecond)
		}
		parking.Close("preempted")
		pair.bridge.WaitCleanup()
		if up.HasAliveScrcpy(scid) {
			t.Fatalf("run %d: WaitCleanup returned with the parked scrcpy-server still alive", i)
		}
	}
}

// An input the Host queued for the device under an attachment whose lane is
// then lost never reaches the device afterwards (review G2 S1-1): the lost
// attachment is retired at the device writer, and a write of it that cannot
// settle within the bound closes the capture instead of parking it.
func TestScreenContinuityQueuedInputNeverOutlivesItsAttachment(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-RETIRE")
	up.SetContinuous(20*time.Millisecond, 512)
	var lateWrites atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if bytes.Contains(raw, []byte("late-text")) {
			lateWrites.Add(1)
		}
	})
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)

	// The first write stalls past the retire bound (200 ms), as on a wedged
	// control socket.
	held, queued := screen.HoldControlWriteForTest(parking, []byte("hold-text"), time.Second)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "hold-text"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the first device write never started")
	}
	heldAt := time.Now()
	lc.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "late-text"})
	deadline := time.Now().Add(5 * time.Second)
	for queued() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the second input never queued behind the held write")
		}
		time.Sleep(5 * time.Millisecond)
	}

	cutAt := len(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }())
	killer.killLast(t)
	lc.waitFor(10*time.Second, "gen 2 hello", func(r []screen.RawRecord) bool { return lastHelloIndex(r[cutAt:], "2") >= 0 })
	// Past the stalled write, whatever still queued behind it would be written.
	time.Sleep(time.Until(heldAt.Add(1500 * time.Millisecond)))

	if n := lateWrites.Load(); n != 0 {
		s, r := parking.Stats()
		t.Fatalf("an input queued under the lost attachment reached the device %d time(s) (starts=%d resumes=%d)", n, s, r)
	}
	// The held write outlived the retire bound: the capture was closed and
	// a fresh one started rather than reattached over a wedged writer.
	if starts, resumes := parking.Stats(); starts != 2 || resumes != 0 {
		t.Fatalf("capture starts=%d resumes=%d, want a restart (2, 0) after a wedged device write", starts, resumes)
	}
}

// A replacement lane that dies after its Hello but before the proxy
// publishes it never strands the page (review G2 S1-2): the same reconnect
// loop keeps reopening until a lane goes live.
func TestScreenContinuityReplacementLostBeforeResumeKeepsReconnecting(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-REPL")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })

	var once sync.Once
	pair.proxy.SetBeforeResumeForTest(func() {
		once.Do(func() {
			// Kill the replacement and wait until its reader detached it.
			killer.killLast(t)
			deadline := time.Now().Add(5 * time.Second)
			for pair.proxy.ActiveLaneForTest() != nil && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
		})
	})
	killer.killLast(t)

	recs := lc.waitFor(15*time.Second, "a live lane after the replacement died", func(r []screen.RawRecord) bool {
		hi := lastHelloIndex(r, "3")
		st := statusStates(r)
		return hi >= 0 && len(videoAfter(r, hi)) >= 3 && len(st) > 0 && st[len(st)-1] == screen.StatusLive
	})
	if n := countType(recs, screen.RecordEnd); n != 0 {
		t.Fatalf("the page got %d End records: %s", n, describeRecords(recs))
	}
	// The replacement died before it was published: the page never sees
	// its generation (review G2 S1-2, round 2).
	if i := lastHelloIndex(recs, "2"); i >= 0 {
		t.Fatalf("the page got the Hello of a replacement lane that was already gone: %s", describeRecords(recs))
	}
	if d := killer.dialed(); d != 3 {
		t.Fatalf("relay screen video lanes dialed = %d, want 3", d)
	}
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

// cutToGen2 streams gen 1 on lc, cuts the relay video lane, and returns the
// gen 2 Hello once the stream is live again.
func cutToGen2(t *testing.T, lc *localScreenConn, killer *laneKiller) screen.HelloMessage {
	t.Helper()
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })
	killer.killLast(t)
	recs := lc.waitFor(10*time.Second, "gen 2 live", func(r []screen.RawRecord) bool {
		hi := lastHelloIndex(r, "2")
		st := statusStates(r)
		return hi >= 0 && len(videoAfter(r, hi)) >= 2 && len(st) > 0 && st[len(st)-1] == screen.StatusLive
	})
	var h screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[lastHelloIndex(recs, "2")].Body, &h)
	return h
}

// A record echoing an older generation never acts on the current attachment,
// and a remote screen.sock refuses lane-scoped records without stream_gen
// (review G2 S1-3).
func TestScreenContinuityStaleControlNeverTouchesNewAttachment(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STALE")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	h2 := cutToGen2(t, lc, killer)

	var rel releaseLog
	rel.attach(up)
	recs, _ := lc.snapshot()
	nAcks := countType(recs, screen.RecordAck)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 10, Epoch: h2.Epoch, StreamGen: "2", Op: "touch", Action: "down", PointerID: 5, X: 10, Y: 20, Width: uint16(h2.Width), Height: uint16(h2.Height), Pressure: 1})
	recs = lc.waitFor(5*time.Second, "gen 2 down ack", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.ID != 10 || !ack.OK {
		t.Fatalf("gen 2 touch down ack = %+v, want ok", ack)
	}

	// A stale stream request: no unsubscribe, so no CANCEL for the held
	// gen 2 touch, and the stream keeps flowing.
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	time.Sleep(300 * time.Millisecond)
	if n := rel.touchUp.Load(); n != 0 {
		t.Fatalf("a stale stream control released the gen 2 touch (%d CANCEL/UP)", n)
	}
	recs, _ = lc.snapshot()
	nVid := countType(recs, screen.RecordVideo)
	lc.waitFor(5*time.Second, "video still flowing", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) > nVid+2 })

	// Records without stream_gen are refused.
	recs, _ = lc.snapshot()
	nAcks = countType(recs, screen.RecordAck)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 11, Epoch: h2.Epoch, Op: "key", Action: "down", Keycode: 4})
	recs = lc.waitFor(5*time.Second, "untagged input refused", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.ID != 11 || ack.OK || ack.Code != "invalid_input" {
		t.Fatalf("untagged input ack = %+v, want invalid_input", ack)
	}
	nAcks = countType(recs, screen.RecordAck)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream"})
	recs = lc.waitFor(5*time.Second, "untagged stream refused", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.OK || ack.Code != "invalid_input" {
		t.Fatalf("untagged stream ack = %+v, want invalid_input", ack)
	}
	if n := rel.touchUp.Load(); n != 0 {
		t.Fatalf("a refused record released the gen 2 touch (%d CANCEL/UP)", n)
	}
}

// A shot issued while the screen lane is reconnecting fails at once with a
// retryable superseded, never held for the replacement (review G2 S1-6).
func TestScreenContinuityShotDuringGapFailsPromptly(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-SHOTGAP")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })

	gate := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	pair.proxy.SetBeforeResumeForTest(func() {
		once.Do(func() { close(entered); <-gate })
	})
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	killer.killLast(t)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the replacement lane never opened")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("dial during the gap: %v", err)
	}
	defer cl.Close()
	start := time.Now()
	_, err = cl.Shot(ctx, false)
	took := time.Since(start)
	ae := envelope.As(err)
	if err == nil || ae.Code != envelope.CodeSuperseded || !ae.Retryable {
		t.Fatalf("shot during the gap = %v (code %q retryable %v), want retryable superseded", err, ae.Code, ae.Retryable)
	}
	if took > time.Second {
		t.Fatalf("shot during the gap took %v, want a prompt failure", took)
	}
	close(gate)
	lc.waitFor(10*time.Second, "gen 2 after the gap", func(r []screen.RawRecord) bool { return lastHelloIndex(r, "2") >= 0 })
}

// A local client that stops reading never holds back another one's
// reconnect (review G2 S1-4): each connection has its own bounded, ordered
// queue, and a saturated one drops media or fails alone.
func TestScreenContinuityStuckLocalNeverBlocksOtherWatchers(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-STUCK")
	up.SetContinuous(10*time.Millisecond, 8192)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})

	watcher := dialLocalScreen(t, pair.proxy.SocketPath())
	watcher.waitFor(5*time.Second, "watcher hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	watcher.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})

	// The stuck client streams and never reads after its Hello.
	stuck, err := net.Dial("unix", pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("dial stuck client: %v", err)
	}
	defer stuck.Close()
	if rec, err := screen.ReadRawRecord(stuck); err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("stuck client hello: %+v %v", rec, err)
	}
	if err := screen.WriteJSONRecord(stuck, screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"}); err != nil {
		t.Fatalf("stuck client stream: %v", err)
	}
	// The stuck client's queue overflows: its drops resync the stream (the
	// watcher sees a resync Hello + IDR).
	watcher.waitFor(10*time.Second, "the stuck client saturated", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 3 })

	recs, _ := watcher.snapshot()
	cutAt := len(recs)
	killer.killLast(t)
	watcher.waitFor(10*time.Second, "watcher reconnects past the stuck client", func(r []screen.RawRecord) bool {
		after := r[cutAt:]
		st := statusStates(after)
		hi := lastHelloIndex(after, "2")
		return hi >= 0 && len(videoAfter(after, hi)) > 0 && len(st) > 0 && st[0] == screen.StatusReconnecting
	})
	if d := killer.dialed(); d != 2 {
		t.Fatalf("relay screen video lanes dialed = %d, want 2", d)
	}
}

// A streaming attachment with a key held: the teardown of its lost lane must
// retire the attachment before anything can write for it, so a text queued
// behind a stalled write never reaches the device, and the held key is still
// released on the device (review G2 S1-1, round 2).
func TestScreenContinuityStreamingAttachmentRetiresBeforeRelease(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-RETIRE2")
	up.SetContinuous(20*time.Millisecond, 512)
	var lateWrites, keyUps atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if bytes.Contains(raw, []byte("late-text")) {
			lateWrites.Add(1)
		}
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			keyUps.Add(1)
		}
	})
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })

	nAcks := countType(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }(), screen.RecordAck)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "down", Keycode: 29})
	recs = lc.waitFor(5*time.Second, "key down ack", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.ID != 1 || !ack.OK {
		t.Fatalf("key down ack = %+v, want ok", ack)
	}
	held, queued := screen.HoldControlWriteForTest(parking, []byte("hold-text"), 500*time.Millisecond)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "hold-text"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held device write never started")
	}
	heldAt := time.Now()
	lc.send(screen.RecordInput, screen.InputMessage{ID: 3, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "late-text"})
	for deadline := time.Now().Add(5 * time.Second); queued() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the second text never queued behind the held write")
		}
	}
	cutAt := len(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }())
	killer.killLast(t)
	lc.waitFor(10*time.Second, "gen 2 hello", func(r []screen.RawRecord) bool { return lastHelloIndex(r[cutAt:], "2") >= 0 })
	time.Sleep(time.Until(heldAt.Add(time.Second)))
	if n := lateWrites.Load(); n != 0 {
		t.Fatalf("a text queued under the lost streaming attachment reached the device %d time(s)", n)
	}
}

// A key whose DOWN reached the device and whose UP was still queued when the
// lane was lost is released on the device before the capture is reused: the
// release follows what the device received, not what was queued (review G2
// S1-1, round 2).
func TestScreenContinuityDroppedUpStillReleasesTheDevice(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-UPREL")
	up.SetContinuous(20*time.Millisecond, 512)
	var keyUps atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			keyUps.Add(1)
		}
	})
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)

	nAcks := countType(recs, screen.RecordAck)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "down", Keycode: 29})
	recs = lc.waitFor(5*time.Second, "key down ack", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) > nAcks })
	if ack := lastAck(recs); ack.ID != 1 || !ack.OK {
		t.Fatalf("key down ack = %+v, want ok", ack)
	}
	// An unrelated write stalls inside the retire bound; the UP queues behind it.
	held, queued := screen.HoldControlWriteForTest(parking, []byte("hold-text"), 150*time.Millisecond)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "hold-text"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held device write never started")
	}
	lc.send(screen.RecordInput, screen.InputMessage{ID: 3, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "up", Keycode: 29})
	for deadline := time.Now().Add(5 * time.Second); queued() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the key up never queued behind the held write")
		}
	}
	cutAt := len(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }())
	killer.killLast(t)
	lc.waitFor(10*time.Second, "gen 2 hello", func(r []screen.RawRecord) bool { return lastHelloIndex(r[cutAt:], "2") >= 0 })
	time.Sleep(300 * time.Millisecond)
	if n := keyUps.Load(); n != 1 {
		s, r := parking.Stats()
		t.Fatalf("device key UPs = %d, want exactly 1 for the key held when the lane was lost (starts=%d resumes=%d)", n, s, r)
	}
}

// A connection that sent input only under an older generation never
// releases the current attachment when it closes: its release is bound to
// the generation that admitted its input (review G2 S1-3, round 2).
func TestScreenContinuityOldGenerationCloseNeverReleasesCurrentInput(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-OLDREL")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	a := dialLocalScreen(t, pair.proxy.SocketPath())
	b := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := a.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var h1 screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &h1)
	a.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: h1.Epoch, StreamGen: "1", Op: "text", Text: "gen1"})
	a.waitFor(5*time.Second, "gen 1 text ack", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) >= 1 })

	h2 := cutToGen2(t, b, killer)
	var rel releaseLog
	rel.attach(up)
	b.send(screen.RecordInput, screen.InputMessage{ID: 10, Epoch: h2.Epoch, StreamGen: "2", Op: "touch", Action: "down", PointerID: 5, X: 10, Y: 20, Width: uint16(h2.Width), Height: uint16(h2.Height), Pressure: 1})
	recs = b.waitFor(5*time.Second, "gen 2 down ack", func(r []screen.RawRecord) bool { return countType(r, screen.RecordAck) >= 1 })
	if ack := lastAck(recs); ack.ID != 10 || !ack.OK {
		t.Fatalf("gen 2 touch down ack = %+v, want ok", ack)
	}
	_ = a.conn.Close()
	time.Sleep(400 * time.Millisecond)
	if n := rel.touchUp.Load(); n != 0 {
		t.Fatalf("closing a connection with only gen 1 input released the gen 2 touch (%d CANCEL/UP)", n)
	}
}

// A shot admitted on a live lane whose lane is lost before its request is
// written ends superseded and retryable, like one cut while it runs (review
// G2 S1-6, round 2).
func TestScreenContinuityShotCutAfterAdmissionIsSuperseded(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-SHOTCUT")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })

	var once sync.Once
	pair.proxy.SetBeforeShotWriteForTest(func() {
		once.Do(func() {
			killer.killLast(t)
			for deadline := time.Now().Add(5 * time.Second); pair.proxy.ActiveLaneForTest() != nil && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cl.Close()
	_, err = cl.Shot(ctx, false)
	ae := envelope.As(err)
	if err == nil || ae.Code != envelope.CodeSuperseded || !ae.Retryable {
		t.Fatalf("shot cut after admission = %v (code %q retryable %v), want retryable superseded", err, ae.Code, ae.Retryable)
	}
	lc.waitFor(10*time.Second, "gen 2 after the cut", func(r []screen.RawRecord) bool { return lastHelloIndex(r, "2") >= 0 })
}

// releaseAfterQueuedDown holds an unrelated device write, queues a key DOWN
// behind it, runs release, and returns the device key UP count once the
// writer drained: a release follows every write queued before it, so a
// DOWN accepted after the release was requested is still released.
func releaseAfterQueuedDown(t *testing.T, release func(pair *testScreenPair, lc *localScreenConn, parking *screen.HostParking)) int64 {
	t.Helper()
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-QREL")
	up.SetContinuous(20*time.Millisecond, 512)
	var keyUps atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			keyUps.Add(1)
		}
	})
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)
	held, queued := screen.HoldControlWriteForTest(parking, []byte("hold-text"), 100*time.Millisecond)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "hold-text"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held device write never started")
	}
	lc.send(screen.RecordInput, screen.InputMessage{ID: 2, Epoch: hello.Epoch, StreamGen: "1", Op: "key", Action: "down", Keycode: 29})
	for deadline := time.Now().Add(5 * time.Second); queued() == 0; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the key down never queued behind the held write")
		}
	}
	release(pair, lc, parking)
	time.Sleep(500 * time.Millisecond)
	return keyUps.Load()
}

// Closing the only local connection releases a key whose DOWN was still
// queued when the release was requested (advisor, G2 S1 round 2).
func TestScreenContinuityLocalCloseReleasesQueuedDown(t *testing.T) {
	n := releaseAfterQueuedDown(t, func(_ *testScreenPair, lc *localScreenConn, _ *screen.HostParking) { _ = lc.conn.Close() })
	if n != 1 {
		t.Fatalf("device key UPs after closing the connection = %d, want 1", n)
	}
}

// Closing the capture (Owner Stop path) releases a key whose DOWN was still
// queued when the session began closing.
func TestScreenContinuityCaptureCloseReleasesQueuedDown(t *testing.T) {
	n := releaseAfterQueuedDown(t, func(_ *testScreenPair, _ *localScreenConn, parking *screen.HostParking) {
		parking.Close(envelope.CodePreempted)
	})
	if n != 1 {
		t.Fatalf("device key UPs after closing the capture = %d, want 1", n)
	}
}

// codex S2-5: a device write stuck past the retire bound when the lane is
// lost closes the capture without the teardown queuing behind the stuck
// writer; the Caller reattaches to a fresh capture promptly instead of
// after the stall.
func TestScreenContinuityWedgedWriterClosesTheCapturePromptly(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-WEDGE")
	up.SetContinuous(20*time.Millisecond, 512)
	killer := &laneKiller{}
	parking := screen.NewHostParking(5 * time.Second)
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, killer.wrap, nil,
		screenPairParking{parking: parking})
	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(5*time.Second, "first hello", func(r []screen.RawRecord) bool { return countType(r, screen.RecordHello) >= 1 })
	var hello screen.HelloMessage
	_ = screen.DecodeJSONRecord(recs[0].Body, &hello)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"})
	lc.waitFor(5*time.Second, "video on gen 1", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })
	const stall = 6 * time.Second
	held, _ := screen.HoldControlWriteForTest(parking, []byte("wedge-text"), stall)
	lc.send(screen.RecordInput, screen.InputMessage{ID: 1, Epoch: hello.Epoch, StreamGen: "1", Op: "text", Text: "wedge-text"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("the held device write never started")
	}
	cutAt := len(func() []screen.RawRecord { r, _ := lc.snapshot(); return r }())
	killed := time.Now()
	killer.killLast(t)
	lc.waitFor(stall+5*time.Second, "gen 2 hello", func(r []screen.RawRecord) bool { return lastHelloIndex(r[cutAt:], "2") >= 0 })
	if d := time.Since(killed); d > 2*time.Second {
		t.Fatalf("reattached %v after the lane loss; the teardown waited on the wedged writer (stall %v)", d, stall)
	} else {
		t.Logf("reattached %v after the lane loss", d)
	}
	if s, _ := parking.Stats(); s < 2 {
		t.Fatalf("captures started = %d, want a fresh capture after the wedged one", s)
	}
}

// Review of codex S2-6: the busy video rule watches receipts from the
// Caller's proxy, not the local viewer. A viewer that stops reading
// screen.sock for longer than the 4 s bound while the screen moves never
// makes the Host declare the carrier lost.
func TestScreenContinuityStalledLocalViewerNeverDeclaresTheCarrierLost(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-SLOWVIEW")
	up.SetContinuous(20*time.Millisecond, 32*1024) // fills the local socket buffers
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil, nil,
		screenPairParking{parking: screen.NewHostParking(5 * time.Second)})
	conn, err := net.Dial("unix", pair.proxy.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	rec, err := screen.ReadRawRecord(conn)
	if err != nil || rec.Type != screen.RecordHello {
		t.Fatalf("hello: type=%d err=%v", rec.Type, err)
	}
	if err := screen.WriteJSONRecord(conn, screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}
	for videos := 0; videos < 3; {
		r, err := screen.ReadRawRecord(conn)
		if err != nil {
			t.Fatal(err)
		}
		if r.Type == screen.RecordVideo {
			videos++
		}
	}
	// The viewer stops reading; the device keeps producing frames.
	select {
	case <-pair.hostTr.Done():
		t.Fatalf("carrier ended while the local viewer was stalled (cause %s)", pair.hostTr.CloseReport().Cause)
	case <-time.After(7 * time.Second):
	}
	// The viewer resumes and still gets fresh video.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for videos := 0; videos < 3; {
		r, err := screen.ReadRawRecord(conn)
		if err != nil {
			t.Fatalf("after the stall: %v", err)
		}
		if r.Type == screen.RecordVideo {
			videos++
		}
	}
}

// A first open that the network drops is retried like any lost lane: the
// lease is alive, so the viewer that is already connected gets the picture
// when the lane comes up, never a RecordEnd.
func TestScreenContinuityFirstOpenSurvivesTransportFailure(t *testing.T) {
	up := screen.StartFakeUpstreamForTest(t, "USB-SCR-FIRST")
	up.SetContinuous(20*time.Millisecond, 512)
	var dials atomic.Int32
	flaky := func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			if strings.HasPrefix(channel, "v") && role == "caller" && dials.Add(1) <= 2 {
				return nil, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: timed out", channel)
			}
			return base(ctx, leaseID, channel, role)
		}
	}
	pair := startScreenLendPairWithHandler(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, flaky, nil,
		screenPairParking{parking: screen.NewHostParking(5 * time.Second)})

	lc := dialLocalScreen(t, pair.proxy.SocketPath())
	recs := lc.waitFor(15*time.Second, "hello or end", func(r []screen.RawRecord) bool {
		return countType(r, screen.RecordHello) >= 1 || countType(r, screen.RecordEnd) >= 1
	})
	if countType(recs, screen.RecordEnd) != 0 {
		t.Fatalf("a dropped first open ended the screen: %s", describeRecords(recs))
	}
	hellos := helloGens(recs)
	lc.send(screen.RecordControl, screen.ControlMessage{Op: "stream", StreamGen: hellos[len(hellos)-1]})
	lc.waitFor(5*time.Second, "video", func(r []screen.RawRecord) bool { return countType(r, screen.RecordVideo) >= 3 })
}
