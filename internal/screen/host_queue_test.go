package screen

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
)

// Spec §12 host queue: deltas pass one bounded keyframe serialization (a
// sent, uncredited IDR) up to the 4 s busy bound's video, never more; with the keyframe
// credited the queue holds <= HostQueueFrames; a keyframe under pressure
// jumps the queue to itself.
func TestHostQueueBoundedThroughKeyframeSerializationThenIDRJump(t *testing.T) {
	const fps = 60
	sub := &Subscriber{credits: NewCreditWindow(4, fps), notify: make(chan struct{}, 1)}
	sub.credits.OnSendKey(1) // the IDR is on the wire, uncredited
	now := time.Now()
	limit := sub.credits.SerializationFrames()
	if limit != 4*fps {
		t.Fatalf("serialization bound = %d frames, want %d (4 s at %d fps)", limit, 4*fps, fps)
	}
	delta := func(seq uint64) *VideoFrame { return &VideoFrame{Seq: seq, AnnexB: make([]byte, 600)} } // 240 x 600 B < HostQueueBytes

	sub.mu.Lock()
	reset := false
	seq := uint64(2)
	for ; seq < 2+10*fps && !reset; seq++ { // 10 s of deltas with no credit
		reset = sub.admitLiveLocked(delta(seq), now.Add(time.Duration(seq)*time.Second/fps))
		if n, _, _ := sub.queuedVideoLocked(); n > limit {
			sub.mu.Unlock()
			t.Fatalf("host queue holds %d frames behind an uncredited IDR, bound %d", n, limit)
		}
	}
	sub.mu.Unlock()
	if !reset || seq-2 != uint64(limit)+1 {
		t.Fatalf("overflow after %d deltas (reset=%t), want after %d", seq-2, reset, limit+1)
	}

	// The IDR credited: the 16-frame cap applies again.
	sub.credits.OnCredit(1)
	sub.mu.Lock()
	sub.awaitingKeyframe = false
	for i := 0; i < 3*HostQueueFrames; i++ {
		seq++
		sub.admitLiveLocked(delta(seq), now)
		if n, _, _ := sub.queuedVideoLocked(); n > HostQueueFrames {
			sub.mu.Unlock()
			t.Fatalf("host queue holds %d frames, cap %d", n, HostQueueFrames)
		}
	}
	// A keyframe at a full queue: the IDR jump leaves only it.
	sub.awaitingKeyframe = false
	for len(sub.queue) < HostQueueFrames {
		seq++
		sub.queue = append(sub.queue, subscriberEvent{video: delta(seq), at: now})
	}
	seq++
	sub.admitLiveLocked(&VideoFrame{Seq: seq, Flags: FlagVideoKeyFrame, AnnexB: make([]byte, 4096)}, now.Add(time.Second))
	n, _, _ := sub.queuedVideoLocked()
	head := sub.queue[len(sub.queue)-1].video
	sub.mu.Unlock()
	if n != 1 || head.Seq != seq || sub.Jumps() == 0 {
		t.Fatalf("after the IDR jump: %d queued, last seq %d (want 1, %d), jumps %d", n, head.Seq, seq, sub.Jumps())
	}

	// The byte cap binds inside the serialization bound too: 16 KiB deltas
	// behind an uncredited IDR overflow at HostQueueBytes, far below 240.
	big := &Subscriber{credits: NewCreditWindow(4, fps), notify: make(chan struct{}, 1)}
	big.credits.OnSendKey(1)
	big.mu.Lock()
	defer big.mu.Unlock()
	const deltaBytes = 16 << 10
	admitted := 0
	for s := uint64(2); s < 2+uint64(limit); s++ {
		if big.admitLiveLocked(&VideoFrame{Seq: s, AnnexB: make([]byte, deltaBytes)}, now) {
			break
		}
		admitted++
		if _, b, _ := big.queuedVideoLocked(); b > HostQueueBytes {
			t.Fatalf("host queue holds %d bytes behind an uncredited IDR, cap %d", b, HostQueueBytes)
		}
	}
	if want := HostQueueBytes / deltaBytes; admitted != want {
		t.Fatalf("admitted %d x 16 KiB deltas before the byte cap, want %d", admitted, want)
	}
}

// On the relay the queue holds the video of relayQueue, whatever the frame rate;
// at the default one that is what it holds on every path.
func TestRelayQueueHoldsAStall(t *testing.T) {
	for fps, want := range map[int]int{20: HostQueueFrames, 30: 24, 60: 48} {
		c := NewCreditWindow(0, fps)
		if got := c.QueueFrames(); got != HostQueueFrames {
			t.Errorf("%d fps on a direct path: %d frames, want %d", fps, got, HostQueueFrames)
		}
		c.SetCadence(CreditCadenceRelay, true)
		if got := c.QueueFrames(); got != want {
			t.Errorf("%d fps on the relay: %d frames, want %d", fps, got, want)
		}
	}
}

// A live `stream` re-request (the page asking for a fresh keyframe after an
// overflow or a visibility resume) replaces the video subscription only: a
// held touch is never cancelled, and a later disconnect still releases it.
func TestLocalStreamReRequestKeepsHeldInputs(t *testing.T) {
	fake := startFakeUpstreamADB(t, "emulator-5554")
	bridge := newTestBridge(t, fake, adbproto.FullPolicy(), "sl-rereq", 1)
	defer bridge.Close()
	sess, err := StartSession(context.Background(), SessionConfig{Bridge: bridge, StateDir: t.TempDir(), Rights: RightsInteract})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	sockPath := filepath.Join(shortTempDir(t), "screen.sock")
	srv, err := StartSocketServer(SocketServerConfig{Session: sess, ExplicitSocketPath: sockPath})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	cl, err := Dial(context.Background(), sockPath)
	if err != nil {
		t.Fatal(err)
	}
	control := func(m ControlMessage) {
		cl.writeMu.Lock()
		defer cl.writeMu.Unlock()
		if err := WriteJSONRecord(cl.conn, RecordControl, m); err != nil {
			t.Fatal(err)
		}
	}
	released := func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.lastInst == nil {
			return false
		}
		fake.lastInst.mu.Lock()
		defer fake.lastInst.mu.Unlock()
		for _, m := range fake.lastInst.ctrlMsgs {
			if m[0] == ScrcpyTypeInjectTouchEvent && (m[1] == AndroidActionCancel || m[1] == AndroidActionUp) {
				return true
			}
		}
		return false
	}

	control(ControlMessage{Op: "stream", StreamGen: cl.streamGen()})
	if _, err := cl.SendInput(context.Background(), InputMessage{ID: 1, Epoch: 1, Op: "touch", Action: "down", PointerID: 7, X: 50, Y: 60}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		control(ControlMessage{Op: "stream", Fresh: true, StreamGen: cl.streamGen()})
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if released() {
		t.Fatal("a live stream re-request cancelled the held touch")
	}
	_ = cl.Close()
	waitUntil(t, 2*time.Second, released)
}

// Spec §12: the proxy holds at most proxyLocalQueueCap (8) records for a
// local connection that does not read, whatever the credit window lets
// the Host send; on overflow it evicts that connection's video to the
// next keyframe and counts the evicted frames as consumed.
func TestProxyLocalQueueBoundedAndEvictsToKeyframe(t *testing.T) {
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{}, nowFn: time.Now}
	l := newProxyLocal(nil)
	p.streamSubs[l] = struct{}{}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	overflowAt := uint64(0)
	for seq := uint64(2); seq <= 40 && overflowAt == 0; seq++ {
		if _, dropped, _ := fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false); dropped {
			overflowAt = seq
		}
		if n := len(l.out); n > 8 {
			t.Fatalf("proxy holds %d records for a non-reading local, cap 8", n)
		}
	}
	if overflowAt == 0 || overflowAt > 9 {
		t.Fatalf("overflow at seq %d, want by the 9th record (spec §12: <= 8 queued)", overflowAt)
	}
	p.muxMu.Lock()
	consumed, awaitKey := l.consumed, l.awaitKey
	p.muxMu.Unlock()
	if !awaitKey || consumed != overflowAt || len(l.out) != 0 {
		t.Fatalf("after overflow: awaitKey %t, consumed %d (want %d), %d queued (want 0)", awaitKey, consumed, overflowAt, len(l.out))
	}
	// Deltas are skipped (and consumed) until the next keyframe, which is
	// queued alone.
	if _, _, skipped := fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, overflowAt+1, false); !skipped || len(l.out) != 0 {
		t.Fatalf("a delta after the eviction was queued (skipped %t, %d queued)", skipped, len(l.out))
	}
	if delivered, _, _ := fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, overflowAt+2, true); !delivered || len(l.out) != 1 {
		t.Fatalf("the next keyframe was not queued alone (delivered %t, %d queued)", delivered, len(l.out))
	}
}

// A re-request (stream after an overflow or a visibility resume) ends the
// old subscription without draining its unsent video: with the credit
// window full behind an IDR, the queued delta never reaches the wire, and
// the writer sees the subscription end at once.
func TestRetiredSubscriberDropsUnsentVideo(t *testing.T) {
	sub := &Subscriber{credits: NewCreditWindow(1, 20), notify: make(chan struct{}, 1)}
	now := time.Now()
	sub.mu.Lock()
	sub.admitLiveLocked(&VideoFrame{Seq: 1, Flags: FlagVideoKeyFrame, AnnexB: make([]byte, 4096)}, now)
	sub.mu.Unlock()
	if ev, ok := sub.NextEvent(context.Background()); !ok || ev.video == nil || ev.video.Seq != 1 {
		t.Fatalf("first pop: %+v %t, want the IDR", ev, ok)
	}
	sub.mu.Lock()
	sub.admitLiveLocked(&VideoFrame{Seq: 2, AnnexB: make([]byte, 600)}, now)
	sub.mu.Unlock()
	sub.retire()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for {
		ev, ok := sub.NextEvent(ctx)
		if !ok {
			break
		}
		if ev.video != nil {
			t.Fatalf("a retired subscription sent queued frame %d", ev.video.Seq)
		}
	}
	if ctx.Err() != nil {
		t.Fatal("the retired subscription's writer did not end")
	}
}

// A valid IDR larger than HostQueueBytes is queued alone and survives the
// deltas behind it up to the byte cap; it is never evicted by its own
// first delta (which would loop on RESET_VIDEO at a full window).
func TestOversizedKeyframeQueuedAloneAndKept(t *testing.T) {
	sub := &Subscriber{credits: NewCreditWindow(4, 20), notify: make(chan struct{}, 1)}
	sub.credits.OnSendKey(1)
	sub.credits.OnSend(2)
	sub.credits.OnSend(3)
	sub.credits.OnSend(4) // window full: nothing pops
	now := time.Now()
	sub.mu.Lock()
	defer sub.mu.Unlock()
	sub.queue = append(sub.queue, subscriberEvent{video: &VideoFrame{Seq: 5, AnnexB: make([]byte, 600)}, at: now})
	big := &VideoFrame{Seq: 6, Flags: FlagVideoKeyFrame, AnnexB: make([]byte, HostQueueBytes+1)}
	if sub.admitLiveLocked(big, now) {
		t.Fatal("an oversized keyframe requested a reset")
	}
	if n, _, _ := sub.queuedVideoLocked(); n != 1 {
		t.Fatalf("%d frames queued after the oversized IDR, want it alone", n)
	}
	for seq := uint64(7); seq < 7+HostQueueFrames-1; seq++ {
		if sub.admitLiveLocked(&VideoFrame{Seq: seq, AnnexB: make([]byte, 16<<10)}, now) {
			t.Fatalf("delta %d behind the oversized IDR dropped the queue", seq)
		}
	}
	if head := sub.queue[0].video; head.Seq != 6 {
		t.Fatalf("queue head %d, want the oversized IDR 6", head.Seq)
	}
	_, bytes, _ := sub.queuedVideoLocked()
	if bytes-len(big.AnnexB) > HostQueueBytes {
		t.Fatalf("%d bytes queued behind the IDR, cap %d", bytes-len(big.AnnexB), HostQueueBytes)
	}
}

// The oversized-IDR exemption is narrow (codex-02 S8 round 2): a keyframe
// that fits HostQueueBytes counts against the cap, so a 300 KiB IDR and a
// 240 KiB delta never stand queued together.
func TestOrdinaryKeyframeCountsAgainstTheByteCap(t *testing.T) {
	sub := &Subscriber{credits: NewCreditWindow(4, 20), notify: make(chan struct{}, 1)}
	sub.credits.OnSendKey(1)
	sub.credits.OnSend(2)
	sub.credits.OnSend(3)
	sub.credits.OnSend(4) // window full: nothing pops
	now := time.Now()
	sub.mu.Lock()
	defer sub.mu.Unlock()
	sub.admitLiveLocked(&VideoFrame{Seq: 5, Flags: FlagVideoKeyFrame, AnnexB: make([]byte, 300<<10)}, now)
	sub.admitLiveLocked(&VideoFrame{Seq: 6, AnnexB: make([]byte, 240<<10)}, now)
	if _, bytes, _ := sub.queuedVideoLocked(); bytes > HostQueueBytes {
		t.Fatalf("%d KiB queued, cap %d KiB", bytes>>10, HostQueueBytes>>10)
	}
}
