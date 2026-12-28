package screen

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// proxyLocal is one local screen.sock connection.
type proxyLocal struct {
	writeMu sync.Mutex
	conn    net.Conn
	hello   HelloMessage // the last one written, under writeMu
	// shooting: a shot of this connection is under way (muxMu). It may be of the
	// geometry before the newest, which is told only after it.
	shooting bool
	greeted  bool   // it has its first Hello (muxMu)
	from     uint32 // what it watches is of this epoch or a later one (muxMu)
	// out is the connection's one ordered queue for Hello, Status, End and
	// video, drained by its own writer: delivering to it never waits on
	// this or any other socket. Producers hold RemoteProxy.muxMu.
	out      chan RawRecord
	failOnce sync.Once
	// Credit state (guarded by RemoteProxy.muxMu): offered is the highest
	// video seq offered to this connection (queued or dropped), consumed the
	// highest seq it reported presented or dropped (a RecordAck seq), or
	// that the proxy dropped for it. awaitKey: video was dropped for it,
	// so it skips deltas until the next keyframe.
	offered, consumed uint64
	awaitKey          bool
	// progressAt is when consumed last caught up or advanced, or l reported
	// a higher watermark than before (reported): a connection that reports
	// watermarks but has made no progress on what it was offered for
	// proxyLocalStallEvict is a stalled reader. A reader draining what sat
	// on its socket across an eviction reports watermarks below consumed
	// and is reading, not stalled.
	progressAt time.Time
	reported   uint64
	// silent: evicted for proxyLocalStallEvict and no watermark since.
	silent bool
	// stalled: evicted for proxyLocalStallEvict and silent since. A
	// stalled reader never asks the Host for a fresh IDR; its next
	// watermark (it reads again) clears it.
	stalled bool
	// stalledWritten is written when the connection stalled: a consumer
	// that reports no watermark is reading again once its writer moves on.
	stalledWritten uint64
	// watermarks: the connection reported a consumed watermark on this
	// lane. Until it does (a consumer that never reports one), what its
	// writer handed to the socket counts as consumed, so it can never
	// stall the stream.
	watermarks bool
	// written is the highest video seq the writer handed to the socket
	// (lock-free: the writer never takes muxMu, which fanout holds while
	// it waits for room in this queue).
	written atomic.Uint64
	// taken is the highest video seq the writer took from the queue,
	// stored before its socket write: a frame taken but not yet written
	// was handed to l, not discarded.
	taken atomic.Uint64
	// discards are the video ranges the proxy discarded for l (evicted
	// before its writer took them) while frames it was handed are still
	// unconsumed, in seq order. Its watermark skips a range only once it
	// consumed everything before it, so the WAN credit never runs ahead of
	// a frame l may still present (spec §12). Bounded by
	// proxyLocalDiscardRanges; past it a range is not recorded and the
	// watermark waits there until the 1 s stall eviction.
	discards []proxyDiscard
}

// proxyDiscard is one discarded video range: from..to, recorded when the
// writer had taken through takenAt.
type proxyDiscard struct{ from, to, takenAt uint64 }

// proxyLocalDiscardRanges bounds proxyLocal.discards.
const proxyLocalDiscardRanges = 16

// proxyLocalQueueCap bounds one local connection's queue (spec §12: <= 8
// records); a full queue evicts its video and the connection resumes at
// the next keyframe.
const proxyLocalQueueCap = 8

func newProxyLocal(conn net.Conn) *proxyLocal {
	return &proxyLocal{conn: conn, out: make(chan RawRecord, proxyLocalQueueCap)}
}

// fail closes a connection that cannot keep up, alone: its reader and
// writer end, every other connection is untouched.
func (l *proxyLocal) fail() {
	l.failOnce.Do(func() { _ = l.conn.Close() })
}

// enqueueLocked queues a non-video record for l in order with its video
// (muxMu held). A full queue first evicts its queued video (the client is
// saturated: its media drops, a resync follows); a queue still full of
// control records fails l alone. evicted reports dropped video.
func (l *proxyLocal) enqueueLocked(rec RawRecord) (evicted bool) {
	select {
	case l.out <- rec:
		return false
	default:
	}
	evicted = evictQueuedVideo(l.out)
	if evicted {
		l.dropForLocked(0)
	}
	select {
	case l.out <- rec:
	default:
		l.fail()
	}
	return evicted
}

// evictQueuedVideo drops the video queued in ch and keeps every other record
// in order (callers hold muxMu, so nothing else is queued meanwhile). With
// no video left between them, a Hello or a Status superseded by a later one
// of the same type is dropped too: the queue stays bounded however many
// resyncs a stalled connection misses.
func evictQueuedVideo(ch chan RawRecord) (dropped bool) {
	var kept []RawRecord
	for {
		select {
		case r := <-ch:
			if r.Type == RecordVideo {
				dropped = true
				continue
			}
			kept = append(kept, r)
			continue
		default:
		}
		break
	}
	for i, r := range kept {
		if (r.Type == RecordHello || r.Type == RecordStatus) && slices.ContainsFunc(kept[i+1:], func(n RawRecord) bool { return n.Type == r.Type }) {
			continue
		}
		ch <- r
	}
	return dropped
}

// proxyLocalFullGrace is how long a video frame waits for room in a full
// local queue before the queued video is evicted: a reader keeping up
// absorbs a burst (a cached-GOP replay) within it, a stalled one does not.
const proxyLocalFullGrace = 30 * time.Millisecond

// offerVideo queues a video record, waiting up to proxyLocalFullGrace for
// room (muxMu held; the writer frees room without it).
func (l *proxyLocal) offerVideo(rec RawRecord) bool {
	select {
	case l.out <- rec:
		return true
	default:
	}
	t := time.NewTimer(proxyLocalFullGrace)
	defer t.Stop()
	select {
	case l.out <- rec:
		return true
	case <-t.C:
		return false
	}
}

// dropForLocked records that l will never present what it was offered so
// far (its queued video was evicted, or a frame was dropped for it): it
// counts as consumed, and l waits for the next keyframe (muxMu held).
func (l *proxyLocal) dropForLocked(seq uint64) {
	l.offered = max(l.offered, seq)
	l.discardLocked(l.offered)
	l.awaitKey = true
}

// discardLocked records that the video offered to l through seq and not
// handed to its socket will never be presented (muxMu held). A consumer
// that reports no watermark consumed what it was handed, so it counts as
// consumed at once; so does a watermark consumer that consumed all it was
// handed, or one evicted as stalled and silent since. Otherwise the range waits for its watermark (discards): it
// extends the newest range when the writer took nothing since, and starts
// a new one after the last frame the writer took otherwise.
func (l *proxyLocal) discardLocked(through uint64) {
	tk := l.taken.Load()
	// A reader evicted as stalled and silent since never holds the credit
	// (the 1 s stall policy): what is discarded for it counts at once.
	if !l.watermarks || l.silent || l.consumed >= tk {
		l.consumed = max(l.consumed, through)
		l.applyDiscardsLocked()
		return
	}
	if n := len(l.discards); n > 0 && l.discards[n-1].takenAt == tk {
		l.discards[n-1].to = max(l.discards[n-1].to, through)
		return
	}
	if through <= tk || len(l.discards) >= proxyLocalDiscardRanges {
		return
	}
	l.discards = append(l.discards, proxyDiscard{from: tk + 1, to: through, takenAt: tk})
}

// applyDiscardsLocked advances consumed over every discarded range it
// reached (muxMu held).
func (l *proxyLocal) applyDiscardsLocked() {
	for len(l.discards) > 0 && l.consumed+1 >= l.discards[0].from {
		l.consumed = max(l.consumed, l.discards[0].to)
		l.discards = l.discards[1:]
	}
	if len(l.discards) == 0 {
		l.discards = nil
	}
}

// noteWatermarkLocked takes a consumed watermark l reported (a standalone
// RecordAck or a credit_seq on its input; muxMu held): never past what it
// was offered, and over a discarded range only once it consumed what came
// before it.
func (l *proxyLocal) noteWatermarkLocked(seq uint64, now time.Time) {
	l.watermarks, l.stalled, l.silent = true, false, false
	before := l.consumed
	l.consumed = max(l.consumed, min(seq, l.offered))
	l.applyDiscardsLocked()
	if l.consumed > before || seq > l.reported {
		l.progressAt = now
	}
	l.reported = max(l.reported, seq)
}

// markStalledLocked records that l stopped keeping up (its queue overflowed
// or it made no progress): it asks for no fresh IDR until it reads again.
func (l *proxyLocal) markStalledLocked() {
	l.stalled, l.stalledWritten = true, l.written.Load()
}

// readingLocked reports that l is reading: never stalled, or progress since.
func (l *proxyLocal) readingLocked() bool {
	if l.stalled && !l.watermarks && l.written.Load() > l.stalledWritten {
		l.stalled = false
	}
	return !l.stalled
}

// proxyLocalStallEvict bounds how long a connection that reports consumed
// watermarks may hold what it was offered without progress (a stalled tab,
// spec §12). Past it the proxy evicts its queue and counts everything
// offered as consumed, so what sits in its queue and socket buffer never
// holds the Host's credit window: the Host's 4 s busy rule watches the
// carrier, not one local reader.
const proxyLocalStallEvict = time.Second

// evictStalledLocalsLocked applies proxyLocalStallEvict (muxMu held) and
// reports whether it evicted any connection.
func evictStalledLocalsLocked(p *RemoteProxy, now time.Time) bool {
	evicted := false
	for l := range p.streamSubs {
		if l.watermarks && l.offered > l.consumed && now.Sub(l.progressAt) >= proxyLocalStallEvict {
			evictQueuedVideo(l.out)
			// Unlike an overflow discard, a stall counts everything
			// offered as consumed, including what sits on the socket:
			// a reader silent for a second never holds the credit window.
			l.consumed = l.offered
			l.discards, l.silent = nil, true
			l.awaitKey = true
			l.progressAt = now
			l.markStalledLocked()
			evicted = true
		}
	}
	return evicted
}

// runProxyLocalWriter writes l's queue to its socket until the connection
// ends, a write fails, or an End is written.
func runProxyLocalWriter(p *RemoteProxy, l *proxyLocal, ctx context.Context, cancel context.CancelFunc) {
	for {
		select {
		case r := <-l.out:
			if r.Type == RecordVideo && len(r.Body) >= 12 {
				l.taken.Store(binary.BigEndian.Uint64(r.Body[4:12]))
			}
			var err error
			if r.Type == RecordHello {
				err = l.writeHello(r)
			} else {
				err = writeConnRaw(&l.writeMu, l.conn, r)
			}
			if err != nil {
				cancel()
				return
			}
			switch r.Type {
			case RecordVideo:
				if len(r.Body) >= 12 {
					l.written.Store(binary.BigEndian.Uint64(r.Body[4:12]))
					signalProxyQueue(p.creditKick)
				}
				if f, err := DecodeVideoRecord(r.Body); err == nil && f.Flags&FlagVideoKeyFrame != 0 {
					p.saw(l.knows())
				}
			case RecordEnd:
				cancel()
				_ = l.conn.Close()
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func writeConnJSON(mu *sync.Mutex, conn net.Conn, typ RecordType, v any) error {
	mu.Lock()
	defer mu.Unlock()
	return WriteJSONRecord(conn, typ, v)
}

//go:noinline
func writeConnAckErr(mu *sync.Mutex, conn net.Conn, code envelope.Code, msg string) {
	_ = writeConnJSON(mu, conn, RecordAck, AckMessage{OK: false, Code: code, Message: msg})
}

//go:noinline
func writeConnEndErr(mu *sync.Mutex, conn net.Conn, code envelope.Code, msg string) {
	_ = writeConnJSON(mu, conn, RecordEnd, EndMessage{Code: code, Message: msg})
}

func writeConnRaw(mu *sync.Mutex, conn net.Conn, rec RawRecord) error {
	mu.Lock()
	defer mu.Unlock()
	return WriteRawRecord(conn, rec.Type, rec.Body)
}

// writeHello writes a Hello unless l knows its geometry, or a later one: it may
// be told by the queue, before a refusal, and with a shot. So its Hellos never go
// back, and none comes twice.
func (l *proxyLocal) writeHello(r RawRecord) error {
	var h HelloMessage
	if err := DecodeJSONRecord(r.Body, &h); err != nil {
		return err
	}
	gen, _ := ParseStreamGen(h.StreamGen)
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if known, _ := ParseStreamGen(l.hello.StreamGen); gen < known || gen == known && h.Epoch <= l.hello.Epoch {
		return nil
	}
	l.hello = h
	return WriteRawRecord(l.conn, r.Type, r.Body)
}

// greetProxyLocal queues the first Hello of l. When the picture has another size
// than the last one that somebody saw, that is the one from before, and the newest
// is right behind it: whoever makes a connection for each command types for a
// screen that they have not seen, and is refused once. A connection alone shows
// nobody anything: it may only ask whether the screen is there.
func greetProxyLocal(p *RemoteProxy, l *proxyLocal) {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	p.seenMu.Lock()
	seen := p.seen
	p.seenMu.Unlock()
	if seen.Width != p.hello.Width || seen.Height != p.hello.Height {
		l.enqueueLocked(helloRecord(seen))
	}
	l.enqueueLocked(helloRecord(p.hello))
	l.greeted = true
	if p.suspended && p.lane != nil {
		if raw, err := json.Marshal(StatusMessage{State: StatusReconnecting, Path: string(p.lane.Link.Path()), Reason: StatusReasonLaneLost}); err == nil {
			l.enqueueLocked(RawRecord{Type: RecordStatus, Body: raw})
		}
	}
}

// knows returns the last Hello that l was written.
func (l *proxyLocal) knows() HelloMessage {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	return l.hello
}

// past reports whether l knows a later geometry of the same capture than h.
func (l *proxyLocal) past(h HelloMessage) bool {
	known := l.knows()
	return h.StreamGen == known.StreamGen && h.Epoch < known.Epoch
}

// tellBeforeRefusal gives l what its next input needs before it reads that this
// one was superseded. The next capture announces itself, and to a connection that
// watches the Hello comes in order with its picture.
func tellBeforeRefusal(p *RemoteProxy, l *proxyLocal) {
	p.laneMu.Lock()
	p.muxMu.Lock()
	_, watches := p.streamSubs[l]
	cur, later := p.hello, watches || l.shooting || p.suspended || !p.hasHello
	p.muxMu.Unlock()
	p.laneMu.Unlock()
	if !later && cur.StreamGen == l.knows().StreamGen {
		_ = l.writeHello(helloRecord(cur))
	}
}

// localGen parses the stream_gen a local record echoes. A remote lease's
// screen.sock requires it on every lane-scoped record (ok false when
// absent); a malformed one is stale (0).
func localGen(echoed string) (gen uint64, ok bool) {
	if echoed == "" {
		return 0, false
	}
	g, valid := ParseStreamGen(echoed)
	if !valid {
		return 0, true
	}
	return g, true
}

const errNoStreamGen = "stream_gen is required on this screen.sock"

func handleProxyLocalConn(p *RemoteProxy, conn net.Conn) {
	// Register the local connection and start its writer BEFORE waiting on the
	// first remote Hello so pre-Hello cold-boot status records (`state: "booting"`,
	// `boot_phase`) reach connected screenui viewers immediately (spec §6, S2-7).
	l := newProxyLocal(conn)
	connCtx, connCancel := context.WithCancel(p.ctx)
	defer connCancel()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		runProxyLocalWriter(p, l, connCtx, connCancel)
	}()
	p.laneMu.Lock()
	preBootPhase := ""
	if !p.hasHello && p.bootPhase != "" {
		preBootPhase = p.bootPhase
	}
	p.laneMu.Unlock()
	p.muxMu.Lock()
	p.locals[l] = struct{}{}
	if preBootPhase != "" {
		if raw, merr := json.Marshal(StatusMessage{State: StatusBooting, BootPhase: preBootPhase}); merr == nil {
			l.enqueueLocked(RawRecord{Type: RecordStatus, Body: raw})
		}
	}
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		delete(p.locals, l)
		delete(p.streamSubs, l)
		p.muxMu.Unlock()
		connCancel()
		<-writerDone
	}()

	if _, err := awaitFirstLane(p, connCtx); err != nil && !errors.Is(err, errProxySuspended) {
		ae := envelope.As(err)
		p.muxMu.Lock()
		delete(p.locals, l)
		p.muxMu.Unlock()
		connCancel()
		<-writerDone
		_ = WriteJSONRecord(conn, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		return
	}
	greetProxyLocal(p, l)
	stopCtx := context.AfterFunc(connCtx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stopCtx()

	// Inputs and echoes never wait for a WAN round trip on this reader: the
	// sender writes them to the lane in order and the responder returns their
	// acks in the same order as they arrive.
	queue := newProxyInputQueue()
	inflight := make(chan proxyInflight, proxyInflightCap)
	respCtx, respCancel := context.WithCancel(p.ctx)
	defer respCancel()
	senderDone, responderDone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(senderDone)
		runProxyInputSender(p, queue, inflight)
	}()
	go func() {
		defer close(responderDone)
		runProxyAckResponder(respCtx, p, inflight, l)
	}()

	var (
		streaming bool
		// inputGen is the newest stream generation this connection sent
		// input under (0: none). Its release_inputs is bound to that
		// generation: inputs of an older capture were already retired and
		// released by the Host, and must never release the current one.
		inputGen uint64
	)
	// stopSubLocked unsubscribes this connection; the caller holds
	// laneWriteMu and not laneMu. It
	// rechecks the watcher count under laneMu -> muxMu so a newly joined
	// watcher cannot be killed by a stale stop_stream and a queued resync
	// cannot restart streaming after stop_stream.
	stopSubLocked := func() {
		if !streaming {
			return
		}
		p.muxMu.Lock()
		delete(p.streamSubs, l)
		p.muxMu.Unlock()
		streaming = false
		p.laneMu.Lock()
		p.muxMu.Lock()
		empty := len(p.streamSubs) == 0
		p.muxMu.Unlock()
		var stopLane *tunnel.ScreenLane
		if empty && p.remoteStream {
			stopLane = p.lane
			p.setRemoteStreamLocked(false, stopLane)
		}
		genStr := FormatStreamGen(p.streamGen)
		p.laneMu.Unlock()
		if stopLane != nil {
			if rawStop, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stop_stream", StreamGen: genStr}); err == nil {
				_ = writeProxyControl(stopLane, rawStop)
			}
		}
	}
	stopSub := func() {
		p.laneWriteMu.Lock()
		stopSubLocked()
		p.laneWriteMu.Unlock()
	}
	defer func() {
		// release_inputs must follow every input this connection queued, so
		// wait for the sender to finish writing them to the lane first.
		queue.close()
		<-senderDone
		stopSub()
		if inputGen != 0 {
			_ = writeProxyLaneIfGen(p, inputGen, RecordControl, ControlMessage{Op: "release_inputs", StreamGen: FormatStreamGen(inputGen)})
		}
		drain := time.NewTimer(proxyAckDrainTimeout)
		defer drain.Stop()
		select {
		case <-responderDone:
		case <-drain.C:
			respCancel()
			<-responderDone
		}
	}()

	for {
		rec, err := ReadRawRecord(conn)
		if err != nil {
			return
		}
		lane, _, err := ensureProxyRemoteLane(p, connCtx)
		if err != nil && !errors.Is(err, errProxySuspended) {
			ae := envelope.As(err)
			writeConnEndErr(&l.writeMu, conn, ae.Code, ae.Message)
			return
		}

		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if DecodeJSONRecord(rec.Body, &ctrl) != nil {
				writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, "malformed control record")
				continue
			}
			switch ctrl.Op {
			case "echo":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					continue
				}
				if queue.push(connCtx, proxyItem{kind: proxyItemEcho, origID: ctrl.Nonce, gen: gen}) != nil {
					return
				}

			case "stream":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					continue
				}
				// The generation check and the (re)subscription are one
				// critical section (laneWriteMu -> laneMu -> muxMu): a stale
				// stream request never touches the subscription to the current
				// capture. The first one of a connection may cross the hello of a
				// new capture, and nobody sends it again: it joins that one. A
				// re-request keeps this connection subscribed; the
				// Host restarts its subscription on every stream. Between two
				// captures the Host only notes that someone watches.
				p.laneWriteMu.Lock()
				p.laneMu.Lock()
				p.muxMu.Lock()
				_, already := p.streamSubs[l]
				if gen != p.streamGen && (already || gen == 0 || gen > p.streamGen) {
					p.muxMu.Unlock()
					p.laneMu.Unlock()
					p.laneWriteMu.Unlock()
					continue
				}
				if !already {
					// What streamed before this connection joined is not
					// owed by it.
					l.offered, l.consumed, l.awaitKey, l.progressAt = p.rxSeq, p.rxSeq, false, p.nowFn()
					l.discards, l.reported, l.silent = nil, 0, false
					// It may know a geometry whose picture is not here yet, and
					// must not see the one before.
					l.from = p.hello.Epoch
					l.enqueueLocked(helloRecord(p.hello))
				}
				p.streamSubs[l] = struct{}{}
				p.muxMu.Unlock()
				streaming = true
				curLane := p.lane
				alreadyStreaming := p.remoteStream
				genStr := FormatStreamGen(p.streamGen)
				if curLane != nil {
					p.setRemoteStreamLocked(true, curLane)
					p.awaitLive = p.awaitLive || p.suspended
				}
				p.laneMu.Unlock()
				if curLane != nil {
					if rawStream, merr := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: ctrl.Fresh || alreadyStreaming, StreamGen: genStr}); merr == nil {
						_ = writeProxyControl(curLane, rawStream)
					}
				}
				p.laneWriteMu.Unlock()

			case "credit":
				if gen, ok := localGen(ctrl.StreamGen); ok && ctrl.RTTMs > 0 && lane != nil && gen == laneGenOf(p, lane) {
					_ = writeProxyLaneIfGen(p, gen, RecordControl, ControlMessage{Op: "credit", Seq: p.takeCredit(), RTTMs: ctrl.RTTMs, StreamGen: FormatStreamGen(gen)})
				}

			case "shot":
				gen, ok := localGen(ctrl.StreamGen)
				if !ok {
					writeConnEndErr(&l.writeMu, conn, envelope.CodeInvalidInput, errNoStreamGen)
					return
				}
				// A shot is never held between two captures: it fails at once,
				// retryable after the next Hello (spec §11).
				if lane == nil || gen != laneGenOf(p, lane) {
					writeConnEndErr(&l.writeMu, conn, errShotSuperseded.Code, errShotSuperseded.Message)
					return
				}
				if err := handleProxyRemoteShot(p, connCtx, gen, ctrl.Fresh, l); err != nil {
					ae := envelope.As(err)
					writeConnEndErr(&l.writeMu, conn, ae.Code, ae.Message)
					return
				}

			default:
				writeConnAckErr(&l.writeMu, conn, envelope.CodeServiceNotAllowed, "unknown control op "+ctrl.Op)
			}

		case RecordAck:
			// A consumed watermark (spec §12): the highest seq this
			// connection presented or dropped, sent every 2 frames or
			// within 40 ms. It feeds the one WAN credit issuer and is never
			// forwarded on its own.
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) != nil || ack.Seq == 0 {
				continue
			}
			if gen, ok := localGen(ack.StreamGen); !ok || lane == nil || gen != laneGenOf(p, lane) {
				continue
			}
			p.muxMu.Lock()
			if _, ok := p.streamSubs[l]; ok {
				l.noteWatermarkLocked(ack.Seq, p.nowFn())
			}
			p.muxMu.Unlock()
			noteProxyConsumed(p)

		case RecordInput:
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				writeConnAckErr(&l.writeMu, conn, envelope.CodeInvalidInput, "malformed input record")
				continue
			}
			gen, ok := localGen(in.StreamGen)
			if !ok {
				_ = writeConnJSON(&l.writeMu, conn, RecordAck, AckMessage{ID: in.ID, OK: false, Code: envelope.CodeInvalidInput, Message: errNoStreamGen})
				continue
			}
			inputGen = max(inputGen, gen)
			if in.CreditSeq > 0 {
				// A piggybacked consumed watermark feeds the same issuer
				// as a standalone one; the WAN input carries the issuer's
				// own piggyback, never this raw value (spec §12).
				if lane != nil && gen == laneGenOf(p, lane) {
					p.muxMu.Lock()
					if _, ok := p.streamSubs[l]; ok {
						l.noteWatermarkLocked(in.CreditSeq, p.nowFn())
					}
					p.muxMu.Unlock()
					noteProxyConsumed(p)
				}
				in.CreditSeq = 0
			}
			if queue.push(connCtx, proxyItem{kind: proxyItemInput, origID: in.ID, in: in, gen: gen}) != nil {
				return
			}

		default:
			writeConnAckErr(&l.writeMu, conn, envelope.CodeServiceNotAllowed, "unsupported record type")
		}
	}
}

// takeCredit is the watermark to send along with something else.
func (p *RemoteProxy) takeCredit() uint64 {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.pacer == nil {
		return 0
	}
	return p.pacer.TakePiggyback()
}

func laneGenOf(p *RemoteProxy, lane *tunnel.ScreenLane) uint64 {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.lane != lane {
		return 0
	}
	return p.streamGen
}
