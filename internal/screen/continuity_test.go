package screen_test

// v0.9.0 Goal 02 Slice 1: lease-scoped screen continuity (spec §11). A screen
// lane lost with the lease alive never ends the screen: the Host parks its
// one capture, the Caller keeps screen.sock and every local connection open,
// and the reattached lane announces a new stream generation and starts from
// a fresh IDR.

import (
	"context"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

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
	if len(vids) == 0 || vids[0].Flags&(screen.FlagVideoConfig|screen.FlagVideoKeyFrame) == 0 {
		t.Fatalf("first frame after the gen 2 hello is not config/IDR: %s", describeRecords(recs[hi:]))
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
