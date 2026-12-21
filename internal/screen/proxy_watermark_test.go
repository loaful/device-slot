package screen

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// captureScreenConn records what the proxy writes to a lane.
type captureScreenConn struct {
	tunnel.ScreenConn
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureScreenConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(b)
}

// Spec §12: the WAN input carries only the issuer's own piggyback, never
// the raw credit_seq a local connection put on its input (codex-02 S5).
func TestProxyWANPiggybackComesOnlyFromTheIssuer(t *testing.T) {
	in := &captureScreenConn{}
	lane := &tunnel.ScreenLane{Input: in, Mode: "relay"}
	p := &RemoteProxy{nowFn: time.Now, waits: map[uint64]proxyWait{}, streamSubs: map[*proxyLocal]struct{}{}}
	p.lane, p.streamGen, p.pacer = lane, 1, NewCreditPacer(nil)
	send := func() uint64 {
		t.Helper()
		in.mu.Lock()
		in.buf.Reset()
		in.mu.Unlock()
		if _, err := sendProxyRequest(p, lane, 1, nil, &InputMessage{Op: "touch", Action: "down", PointerID: 1, Epoch: 1, CreditSeq: 900}); err != nil {
			t.Fatal(err)
		}
		in.mu.Lock()
		defer in.mu.Unlock()
		rec, err := ReadRawRecord(&in.buf)
		if err != nil {
			t.Fatal(err)
		}
		var msg InputMessage
		if err := DecodeJSONRecord(rec.Body, &msg); err != nil {
			t.Fatal(err)
		}
		return msg.CreditSeq
	}
	if got := send(); got != 0 {
		t.Fatalf("WAN credit_seq %d with a zero proxy watermark, want 0 (the local's raw 900 must not pass)", got)
	}
	p.pacer.NoteReceived(5)
	if got := send(); got != 5 {
		t.Fatalf("WAN credit_seq %d, want the issuer's watermark 5", got)
	}
}

// Spec §12: on a local queue overflow the watermark advances only over the
// video discarded for it. A keyframe re-queued after the eviction stays
// outstanding, and frames already handed to the socket wait for the
// local's own watermark (codex-02 S5).
func TestProxyOverflowWatermarkCoversOnlyDiscardedVideo(t *testing.T) {
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{}, nowFn: time.Now}
	l := newProxyLocal(nil)
	l.watermarks = true
	p.streamSubs[l] = struct{}{}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 8; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	if _, dropped, _ := fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 9, true); !dropped || len(l.out) != 1 {
		t.Fatalf("keyframe 9 at a full queue: dropped %t, %d queued; want the eviction and 9 alone", dropped, len(l.out))
	}
	p.muxMu.Lock()
	w := proxyWatermarkLocked(p)
	p.muxMu.Unlock()
	if w != 8 {
		t.Fatalf("watermark %d with keyframe 9 still queued, want 8 (only 1-8 were discarded)", w)
	}

	// Handed 1-4 to the socket, consumed 2; 5-8 evicted by overflow delta 9.
	l2 := newProxyLocal(nil)
	l2.watermarks = true
	p2 := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l2: {}}, nowFn: time.Now}
	fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 4; seq++ {
		fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, seq, false)
	}
	for len(l2.out) > 0 {
		<-l2.out // the writer handed them to the socket
	}
	l2.taken.Store(4)
	l2.written.Store(4)
	p2.muxMu.Lock()
	l2.noteWatermarkLocked(2, time.Now())
	p2.muxMu.Unlock()
	for seq := uint64(5); seq <= 13; seq++ {
		fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, seq, false)
	}
	wm := func() uint64 {
		p2.muxMu.Lock()
		defer p2.muxMu.Unlock()
		return proxyWatermarkLocked(p2)
	}
	if w := wm(); w != 2 {
		t.Fatalf("watermark %d after the eviction, want 2: frames 3-4 are on the socket, unconsumed", w)
	}
	p2.muxMu.Lock()
	l2.noteWatermarkLocked(3, time.Now())
	p2.muxMu.Unlock()
	if w := wm(); w != 3 {
		t.Fatalf("watermark %d, want 3", w)
	}
	p2.muxMu.Lock()
	l2.noteWatermarkLocked(4, time.Now())
	through := l2.offered
	p2.muxMu.Unlock()
	if w := wm(); w != through {
		t.Fatalf("watermark %d once 1-4 are consumed, want %d (the discarded range follows)", w, through)
	}
}

// Two evictions separated by a keyframe the local was handed stay two
// ranges (codex-02 S5 round 2): an honest watermark below that keyframe
// skips only the first range, and a frame the writer took but has not
// finished writing is never inside a discarded range.
func TestProxyWatermarkKeepsDisjointDiscardRanges(t *testing.T) {
	l := newProxyLocal(nil)
	l.watermarks = true
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l: {}}, nowFn: time.Now}
	wm := func() uint64 {
		p.muxMu.Lock()
		defer p.muxMu.Unlock()
		return proxyWatermarkLocked(p)
	}
	note := func(seq uint64) {
		p.muxMu.Lock()
		l.noteWatermarkLocked(seq, time.Now())
		p.muxMu.Unlock()
	}
	take := func(through uint64) {
		for len(l.out) > 0 {
			<-l.out
		}
		l.taken.Store(through)
		l.written.Store(through)
	}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 4; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	take(4)
	note(2)
	for seq := uint64(5); seq <= 13; seq++ { // 13 overflows: 5-13 discarded
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 14, true)
	take(14)                                  // keyframe 14 handed to the socket
	for seq := uint64(15); seq <= 23; seq++ { // 23 overflows: 15-23 discarded
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	note(4)
	if w := wm(); w != 13 {
		t.Fatalf("watermark %d after consuming 1-4, want 13 (keyframe 14 is on the socket, unconsumed)", w)
	}
	note(14)
	if w, off := wm(), l.offered; w != off {
		t.Fatalf("watermark %d after consuming 14, want %d", w, off)
	}

	// Taken but not yet written: the writer holds 4 while 5-13 overflow.
	l2 := newProxyLocal(nil)
	l2.watermarks = true
	p2 := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l2: {}}, nowFn: time.Now}
	fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 4; seq++ {
		fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, seq, false)
	}
	for len(l2.out) > 0 {
		<-l2.out
	}
	l2.taken.Store(4)
	l2.written.Store(3) // frame 4 is mid-write
	p2.muxMu.Lock()
	l2.noteWatermarkLocked(3, time.Now())
	p2.muxMu.Unlock()
	for seq := uint64(5); seq <= 13; seq++ {
		fanoutProxyStreamRecord(p2, RawRecord{Type: RecordVideo}, seq, false)
	}
	p2.muxMu.Lock()
	w2 := proxyWatermarkLocked(p2)
	p2.muxMu.Unlock()
	if w2 != 3 {
		t.Fatalf("watermark %d with frame 4 taken by the writer, want 3", w2)
	}
}

// A watermark-reporting local silent for proxyLocalStallEvict counts
// everything offered as consumed, frames on its socket included, so a
// stalled tab never freezes the WAN credit until the Host's 4 s busy rule
// drops the carrier (B2r1/B2r4: a 6 s reader stall).
func TestProxyStalledLocalReleasesTheCreditWindow(t *testing.T) {
	now := time.Now()
	l := newProxyLocal(nil)
	l.watermarks = true
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l: {}}, nowFn: func() time.Time { return now }}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 4; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	for len(l.out) > 0 {
		<-l.out // handed to the socket, never consumed: the reader stalled
	}
	l.taken.Store(4)
	l.written.Store(4)
	p.muxMu.Lock()
	l.noteWatermarkLocked(1, now)
	p.muxMu.Unlock()
	for seq := uint64(5); seq <= 13; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	p.muxMu.Lock()
	evicted := evictStalledLocalsLocked(p, now.Add(proxyLocalStallEvict))
	w, offered := proxyWatermarkLocked(p), l.offered
	p.muxMu.Unlock()
	if !evicted || w != offered {
		t.Fatalf("after a %v stall: evicted %t, watermark %d; want the eviction and %d (everything offered)", proxyLocalStallEvict, evicted, w, offered)
	}
}

// Spec §12: a local connection that reports its consumed watermark only on
// its inputs (the browser piggybacks while the user drags, and then sends
// no standalone RecordAck) still advances the one WAN credit issuer
// (codex-02 S5).
func TestProxyLocalPiggybackFeedsTheIssuer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := &captureScreenConn{}
	lane := &tunnel.ScreenLane{Input: wire, Mode: "relay"}
	p := &RemoteProxy{
		unixConnServer: &unixConnServer{ctx: ctx, cancel: cancel},
		nowFn:          time.Now,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
	}
	p.lane, p.hasHello, p.streamGen = lane, true, 1
	p.hello = HelloMessage{Epoch: 1, StreamGen: FormatStreamGen(1)}
	p.pacer = NewCreditPacer(nil)
	local, remote := net.Pipe()
	defer local.Close()
	go handleProxyLocalConn(p, remote)
	go func() { // the local reads everything it is handed
		for {
			if _, err := ReadRawRecord(local); err != nil {
				return
			}
		}
	}()
	gen := FormatStreamGen(1)
	if err := WriteJSONRecord(local, RecordControl, ControlMessage{Op: "stream", StreamGen: gen}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		p.muxMu.Lock()
		defer p.muxMu.Unlock()
		return len(p.streamSubs) == 1
	})
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 3; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	if err := WriteJSONRecord(local, RecordInput, InputMessage{ID: 1, Epoch: 1, Op: "touch", Action: "down", PointerID: 1, CreditSeq: 3, StreamGen: gen}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		p.muxMu.Lock()
		defer p.muxMu.Unlock()
		return proxyWatermarkLocked(p) == 3
	})
}

// Spec §12's IDR term is the longest of the last keyframe observations: a
// keyframe that landed in a burst microseconds after its predecessor never
// makes the cut look cheaper than the recent ones (codex-02 S1/S7).
func TestProxyKeySerialIsTheRecentMaximum(t *testing.T) {
	p := &RemoteProxy{}
	if p.KeySerial() != 0 {
		t.Fatal("KeySerial without an observation is not zero (unknown)")
	}
	for _, d := range []time.Duration{40 * time.Millisecond, 13 * time.Microsecond} {
		p.keySerials[p.keySerialN%proxyKeySerialSamples] = d
		p.keySerialN++
	}
	if got := p.KeySerial(); got != 40*time.Millisecond {
		t.Fatalf("KeySerial = %v after 40 ms and a 13 us burst sample, want 40 ms", got)
	}
	for range proxyKeySerialSamples {
		p.keySerials[p.keySerialN%proxyKeySerialSamples] = 20 * time.Millisecond
		p.keySerialN++
	}
	if got := p.KeySerial(); got != 20*time.Millisecond {
		t.Fatalf("KeySerial = %v, want the 40 ms sample aged out (20 ms)", got)
	}
}

// A reader that resumes after a stall eviction first drains what sat on
// its socket, reporting watermarks below what the eviction counted as
// consumed: it is reading, so the next 1 s eviction (which would make it
// wait for a keyframe, B2r1 ~4 s to a fresh frame) does not come.
func TestProxyResumedReaderBelowConsumedIsNotStalled(t *testing.T) {
	now := time.Now()
	l := newProxyLocal(nil)
	l.watermarks = true
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l: {}}, nowFn: func() time.Time { return now }}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	for seq := uint64(2); seq <= 4; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	for len(l.out) > 0 {
		<-l.out
	}
	l.taken.Store(4)
	l.written.Store(4)
	p.muxMu.Lock()
	l.noteWatermarkLocked(1, now)
	p.muxMu.Unlock()
	for seq := uint64(5); seq <= 7; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	now = now.Add(proxyLocalStallEvict)
	p.muxMu.Lock()
	if !evictStalledLocalsLocked(p, now) {
		t.Fatal("a reader silent for 1 s was not evicted")
	}
	p.muxMu.Unlock()
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 8, true) // the next keyframe
	for seq := uint64(9); seq <= 10; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	// It resumes: frames 2-4 from its socket, reported 200 ms apart.
	for _, seq := range []uint64{2, 3, 4} {
		now = now.Add(400 * time.Millisecond)
		p.muxMu.Lock()
		l.noteWatermarkLocked(seq, now)
		evicted := evictStalledLocalsLocked(p, now)
		p.muxMu.Unlock()
		if evicted {
			t.Fatalf("a reader reporting watermark %d was evicted as stalled", seq)
		}
	}
}

// A reader evicted as stalled and silent since never holds the WAN credit:
// video discarded for it while a frame it was handed sits mid-write on its
// socket counts at once, so the credit is not frozen for another second
// (B2r1: the resumed reader's fresh frame came ~0.8 s later otherwise).
func TestProxySilentEvictedReaderNeverHoldsTheCredit(t *testing.T) {
	now := time.Now()
	l := newProxyLocal(nil)
	l.watermarks = true
	p := &RemoteProxy{streamSubs: map[*proxyLocal]struct{}{l: {}}, nowFn: func() time.Time { return now }}
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 1, true)
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 2, false)
	now = now.Add(proxyLocalStallEvict)
	p.muxMu.Lock()
	evictStalledLocalsLocked(p, now)
	p.muxMu.Unlock()
	fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, 3, true)
	for len(l.out) > 0 {
		<-l.out
	}
	l.taken.Store(3) // keyframe 3 mid-write on the stalled socket
	for seq := uint64(4); seq <= 12; seq++ {
		fanoutProxyStreamRecord(p, RawRecord{Type: RecordVideo}, seq, false)
	}
	p.muxMu.Lock()
	w, off := proxyWatermarkLocked(p), l.offered
	p.muxMu.Unlock()
	if w != off {
		t.Fatalf("watermark %d for a silent evicted reader, want %d (everything offered)", w, off)
	}
	// Once it reports again, the discard rule holds for it.
	p.muxMu.Lock()
	l.noteWatermarkLocked(3, now)
	silent := l.silent
	p.muxMu.Unlock()
	if silent {
		t.Fatal("a reader reporting a watermark is still silent")
	}
}

func TestProxyCarrierRTTSeedsCreditOnInitialStreamAndStreamGenReattach(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	wire1 := &captureScreenConn{}
	lane1 := &tunnel.ScreenLane{Input: wire1, Mode: "relay"}
	var rttNs int64 = int64(360 * time.Millisecond)

	p := &RemoteProxy{
		unixConnServer: &unixConnServer{ctx: ctx, cancel: cancel},
		cfg: RemoteProxyConfig{
			CarrierRTT: func() time.Duration { return time.Duration(rttNs) },
		},
		nowFn:      time.Now,
		waits:      map[uint64]proxyWait{},
		streamSubs: map[*proxyLocal]struct{}{},
		locals:     map[*proxyLocal]struct{}{},
		creditKick: make(chan struct{}, 1),
	}
	p.lane, p.hasHello, p.streamGen = lane1, true, 1
	p.hello = HelloMessage{
		Protocol:   WireProtocol,
		Rights:     RightsInteract,
		Codec:      CodecH264,
		Platform:   PlatformAndroid,
		DeviceKind: DeviceKindPhysical,
		Epoch:      1,
		Width:      1080,
		Height:     2400,
		StreamGen:  FormatStreamGen(1),
	}
	p.pacer = NewCreditPacer(nil)
	p.pacer.NoteReceived(4) // verify piggybacked seq is carried too

	local, remote := net.Pipe()
	defer local.Close()
	go handleProxyLocalConn(p, remote)
	go func() {
		for {
			if _, err := ReadRawRecord(local); err != nil {
				return
			}
		}
	}()

	if err := WriteJSONRecord(local, RecordControl, ControlMessage{Op: "stream", StreamGen: "1"}); err != nil {
		t.Fatal(err)
	}

	readTwoControls := func(c *captureScreenConn) (ControlMessage, ControlMessage, bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		tmp := bytes.NewReader(c.buf.Bytes())
		r1, err1 := ReadRawRecord(tmp)
		r2, err2 := ReadRawRecord(tmp)
		if err1 != nil || err2 != nil || r1.Type != RecordControl || r2.Type != RecordControl {
			return ControlMessage{}, ControlMessage{}, false
		}
		var c1, c2 ControlMessage
		if DecodeJSONRecord(r1.Body, &c1) != nil || DecodeJSONRecord(r2.Body, &c2) != nil {
			return ControlMessage{}, ControlMessage{}, false
		}
		return c1, c2, true
	}

	var initStream, initCredit ControlMessage
	waitUntil(t, 2*time.Second, func() bool {
		var ok bool
		initStream, initCredit, ok = readTwoControls(wire1)
		return ok
	})
	if initStream.Op != "stream" || initStream.StreamGen != "1" {
		t.Fatalf("initial control[0] = %+v, want stream gen 1", initStream)
	}
	if initCredit.Op != "credit" || initCredit.RTTMs != 360 || initCredit.Seq != 4 || initCredit.StreamGen != "1" {
		t.Fatalf("initial control[1] = %+v, want credit{rtt_ms:360, seq:4, stream_gen:1}", initCredit)
	}

	// Simulate stream_gen reattach onto lane2 with updated CarrierRTT = 480 ms.
	rttNs = int64(480 * time.Millisecond)
	wire2 := &captureScreenConn{}
	lane2 := &tunnel.ScreenLane{Input: wire2, Mode: "relay"}
	hello2 := p.hello
	hello2.StreamGen = "2"
	p.laneMu.Lock()
	p.suspended = true
	p.lane = lane2
	p.hello = hello2
	p.streamGen = 2
	p.remoteStream = false
	p.pacer = NewCreditPacer(nil)
	p.laneMu.Unlock()

	if !resumeProxyLocals(p, lane2, hello2) {
		t.Fatal("resumeProxyLocals returned false")
	}
	reStream, reCredit, ok := readTwoControls(wire2)
	if !ok {
		t.Fatal("expected stream + credit records written on stream_gen=2 reattach")
	}
	if reStream.Op != "stream" || !reStream.Fresh || reStream.StreamGen != "2" {
		t.Fatalf("reattach control[0] = %+v, want fresh stream gen 2", reStream)
	}
	if reCredit.Op != "credit" || reCredit.RTTMs != 480 || reCredit.StreamGen != "2" {
		t.Fatalf("reattach control[1] = %+v, want credit{rtt_ms:480, stream_gen:2}", reCredit)
	}

	// Zero / unknown CarrierRTT sends no extra credit record on reattach.
	rttNs = 0
	wire3 := &captureScreenConn{}
	lane3 := &tunnel.ScreenLane{Input: wire3, Mode: "relay"}
	hello3 := p.hello
	hello3.StreamGen = "3"
	p.laneMu.Lock()
	p.suspended = true
	p.lane = lane3
	p.hello = hello3
	p.streamGen = 3
	p.remoteStream = false
	p.pacer = NewCreditPacer(nil)
	p.laneMu.Unlock()
	if !resumeProxyLocals(p, lane3, hello3) {
		t.Fatal("resumeProxyLocals gen 3 returned false")
	}
	wire3.mu.Lock()
	rd3 := bytes.NewReader(wire3.buf.Bytes())
	onlyRec, err := ReadRawRecord(rd3)
	_, extraErr := ReadRawRecord(rd3)
	wire3.mu.Unlock()
	if err != nil || onlyRec.Type != RecordControl || extraErr == nil {
		t.Fatalf("with CarrierRTT=0 expected exactly 1 stream control record, got err=%v extraErr=%v", err, extraErr)
	}
}
