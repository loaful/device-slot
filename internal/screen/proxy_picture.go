package screen

import (
	"context"
	"encoding/binary"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// maxShotBytes bounds what a shot may hold on this side until its answer.
const maxShotBytes = 64 << 20

// acceptProxyGroups takes the groups of the lease's picture as they arrive,
// each on a one-way stream of its own.
func acceptProxyGroups(p *RemoteProxy, link tunnel.ScreenLink) {
	defer p.wg.Done()
	for at := uint64(1); ; at++ {
		g, err := link.AcceptGroup(p.ctx)
		if err != nil {
			return // the lease is over
		}
		p.wg.Add(1)
		go readProxyGroup(p, g, at)
	}
}

// laneOfCapture waits until the control stream has said that capture gen
// began, and returns the lane, or nil when it is over already.
func laneOfCapture(p *RemoteProxy, gen uint64) *tunnel.ScreenLane {
	for {
		p.laneMu.Lock()
		cur, lane, changed := p.streamGen, p.lane, p.changed
		if p.suspended {
			lane = nil
		}
		p.laneMu.Unlock()
		if cur >= gen {
			if cur > gen {
				return nil
			}
			return lane
		}
		select {
		case <-changed:
		case <-p.ctx.Done():
			return nil
		}
	}
}

// readProxyGroup reads group number at: a hello that names its capture and
// geometry, then a keyframe and what follows it, or a shot and its answer.
func readProxyGroup(p *RemoteProxy, g tunnel.Group, at uint64) {
	defer p.wg.Done()
	defer g.Close()
	defer context.AfterFunc(p.ctx, g.Cancel)()
	rec, err := ReadRawRecord(g)
	if err != nil || rec.Type != RecordHello {
		return
	}
	hello, err := DecodeHelloRecord(rec.Body)
	gen, ok := ParseStreamGen(hello.StreamGen)
	if err != nil || !ok {
		return
	}
	lane := laneOfCapture(p, gen)
	if lane == nil {
		return
	}
	lane.NoteRx(recordHeader + len(rec.Body))
	malformed := func() {
		closeProxyLaneIf(p, lane, &EndMessage{Code: envelope.CodeCapabilityUnsupported, Message: "malformed remote screen video record"})
	}
	var shot proxyShot
	size := 0
	for {
		rec, err := ReadRawRecord(g)
		if err != nil {
			return // complete, or given up by the Host for a newer one
		}
		lane.NoteRx(recordHeader + len(rec.Body))
		switch rec.Type {
		case RecordVideo:
			f, err := DecodeVideoRecord(rec.Body)
			if err != nil || f.Epoch != hello.Epoch {
				malformed()
				return
			}
			if f.Flags&FlagVideoSnapshot == 0 {
				if !showProxyFrame(p, lane, g, at, hello, rec, f) {
					return
				}
				continue
			}
			if size += len(rec.Body); size > maxShotBytes {
				malformed()
				return
			}
			shot.frames = append(shot.frames, rec)
		case RecordAck:
			if DecodeJSONRecord(rec.Body, &shot.ack) != nil {
				malformed()
				return
			}
			p.picMu.Lock()
			if shot.hello = hello; shot.ack.OK && !adoptProxyGeometry(p, lane, hello) {
				shot = proxyShot{ack: AckMessage{Code: errShotSuperseded.Code, Message: errShotSuperseded.Message, EchoNonce: shot.ack.EchoNonce}}
			}
			p.picMu.Unlock()
			finishProxyShot(p, shot)
			return
		default:
			malformed()
			return
		}
	}
}

// adoptProxyGeometry takes the geometry of a group that has arrived. It refuses a
// group of another capture. One of a geometry before the newest is in order: the
// control stream may be ahead of it.
func adoptProxyGeometry(p *RemoteProxy, lane *tunnel.ScreenLane, hello HelloMessage) bool {
	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	return p.lane == lane && !p.suspended && p.learnLocked(hello)
}

// showProxyFrame passes a frame of group g on. A group is shown once its
// keyframe is here, in place of the one before it, however much of that is
// still on its way; it reports false when g is not, or no longer, the one to
// show.
func showProxyFrame(p *RemoteProxy, lane *tunnel.ScreenLane, g tunnel.Group, at uint64, hello HelloMessage, rec RawRecord, f VideoFrame) bool {
	key := f.Flags&FlagVideoKeyFrame != 0
	p.picMu.Lock()
	defer p.picMu.Unlock()
	p.laneMu.Lock()
	first, newer := p.group != g, at > p.groupAt
	p.laneMu.Unlock()
	if first && (!key || !newer) || !adoptProxyGeometry(p, lane, hello) {
		return false
	}
	p.laneMu.Lock()
	if p.lane != lane {
		p.laneMu.Unlock()
		return false
	}
	var prev tunnel.Group
	turned := false
	if first {
		prev, p.group, p.groupAt = p.group, g, at
		if turned = hello.Epoch > p.shown.Epoch; turned {
			p.shown = hello
		}
	}
	p.rxSeq = max(p.rxSeq, f.Seq)
	p.laneMu.Unlock()
	if prev != nil {
		prev.Cancel()
	}
	if turned {
		if told, _, _ := fanoutProxyStreamRecord(p, helloRecord(hello), 0, false); told {
			p.laneMu.Lock()
			if hello.Epoch > p.told.Epoch {
				p.told = hello
			}
			p.laneMu.Unlock()
		}
	}
	delivered, dropped, skipped := fanoutProxyStreamRecord(p, rec, f.Seq, key)
	if dropped {
		go tryProxyResync(p, lane)
	}
	if dropped || skipped {
		noteProxyConsumed(p)
	}
	if delivered && key {
		p.laneMu.Lock()
		live := p.lane == lane && p.awaitLive
		if live {
			p.awaitLive = false
		}
		p.laneMu.Unlock()
		if live {
			broadcastProxyStatus(p, StatusMessage{State: StatusLive, Path: p.linkPath(), Reason: StatusReasonRecovered})
		}
	}
	return true
}

// fanoutProxyStreamRecord queues rec for every streaming local connection.
// A video frame that does not fit a connection's queue (<= 8 records)
// evicts that connection's queued video; a keyframe then takes its place
// (the jump to the freshest IDR), a delta is dropped, and the connection
// skips deltas until the next keyframe. Every frame dropped for a
// connection counts as consumed by it (spec §12). seq and key describe a
// video rec.
func fanoutProxyStreamRecord(p *RemoteProxy, rec RawRecord, seq uint64, key bool) (delivered, dropped, skipped bool) {
	before := func(epoch uint32) bool {
		return len(rec.Body) >= 4 && binary.BigEndian.Uint32(rec.Body) < epoch
	}
	p.muxMu.Lock()
	for l := range p.streamSubs {
		if rec.Type != RecordVideo {
			// A mid-stream Hello is never dropped with the media.
			if l.enqueueLocked(rec) {
				dropped = true
			}
			delivered = true
			continue
		}
		if l.awaitKey && !key || before(l.from) {
			l.dropForLocked(seq)
			skipped = true
			continue
		}
		if l.offerVideo(rec) {
			if l.offered <= l.consumed {
				l.progressAt = p.nowFn()
			}
			l.offered, l.awaitKey = max(l.offered, seq), false
			delivered = true
			continue
		}
		evictQueuedVideo(l.out)
		l.markStalledLocked()
		dropped = true
		if key {
			select {
			case l.out <- rec:
				// The keyframe is queued: only what came before it was
				// discarded, and it stays outstanding until consumed.
				l.offered = max(l.offered, seq)
				l.discardLocked(seq - 1)
				l.awaitKey = false
				delivered = true
				continue
			default:
			}
		}
		l.dropForLocked(seq)
	}
	p.muxMu.Unlock()
	return delivered, dropped, skipped
}

// markProxyResync asks the current lane for a fresh keyframe after video was
// dropped for a local connection.
func markProxyResync(p *RemoteProxy) {
	p.laneMu.Lock()
	lane := p.lane
	p.laneMu.Unlock()
	if lane != nil {
		go tryProxyResync(p, lane)
	}
}

// drainProxyStreams discards video still queued for the local connections
// when a capture ends: its frames must never be written
// after the next Hello. Queued control records stay.
func drainProxyStreams(p *RemoteProxy) {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	for l := range p.streamSubs {
		evictQueuedVideo(l.out)
	}
}

// proxyResyncReady reports a streaming local connection that waits for a
// keyframe and has room to take one. A stalled reader (its queue full)
// never asks the Host for a fresh IDR: on a bottleneck each one is a
// full keyframe serialization it would only drop (spec §12, B2).
func proxyResyncReady(p *RemoteProxy) bool {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	for l := range p.streamSubs {
		if l.awaitKey && l.readingLocked() && len(l.out) <= proxyLocalQueueCap/2 {
			return true
		}
	}
	return false
}

func tryProxyResync(p *RemoteProxy, lane *tunnel.ScreenLane) {
	if !proxyResyncReady(p) {
		return
	}
	now := p.nowFn()
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	p.laneMu.Lock()
	send := p.lane == lane && !p.suspended && p.remoteStream && now.Sub(p.lastResync) >= 500*time.Millisecond
	if send {
		p.lastResync = now
	}
	gen := FormatStreamGen(p.streamGen)
	p.laneMu.Unlock()
	if !send {
		return
	}
	raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: true, StreamGen: gen})
	if err == nil {
		_ = writeProxyControl(lane, raw)
	}
}

// proxyCreditTick is how often the issuer flushes a watermark the cadence
// held back.
const proxyCreditTick = 20 * time.Millisecond

func runProxyCreditPacer(p *RemoteProxy, lane *tunnel.ScreenLane, lctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(proxyCreditTick)
	defer ticker.Stop()
	lastResync := time.Time{}
	for {
		select {
		case <-lctx.Done():
			return
		case <-p.creditKick:
			noteProxyConsumed(p)
		case now := <-ticker.C:
			p.muxMu.Lock()
			evictStalledLocalsLocked(p, p.nowFn())
			p.muxMu.Unlock()
			noteProxyConsumed(p)
			p.laneMu.Lock()
			resync := p.lane == lane && p.remoteStream
			p.pacer.SetCadence(cadence(lane.OnRelay()))
			p.laneMu.Unlock()
			if resync && now.Sub(lastResync) >= 250*time.Millisecond {
				// Retry pending keyframe recovery on static screens if an earlier
				// recovery keyframe was dropped during the 500ms rate-limit window.
				lastResync = now
				tryProxyResync(p, lane)
			}
			if issueProxyCredit(p, lane) != nil {
				return
			}
		}
	}
}

// proxyWatermarkLocked is the consumed watermark: the minimum consumed seq
// over the streaming local connections (muxMu held). 0 with none.
func proxyWatermarkLocked(p *RemoteProxy) uint64 {
	var w uint64
	first := true
	for l := range p.streamSubs {
		c := l.consumed
		if !l.watermarks {
			// A consumer that reports no watermark has consumed what its
			// writer handed to the socket.
			c = max(c, min(l.written.Load(), l.offered))
		}
		if first || c < w {
			w, first = c, false
		}
	}
	return w
}

// noteProxyConsumed feeds the current watermark to the issuer and sends a
// standalone credit when the cadence allows (spec §12).
func noteProxyConsumed(p *RemoteProxy) {
	p.muxMu.Lock()
	w := proxyWatermarkLocked(p)
	p.muxMu.Unlock()
	p.laneMu.Lock()
	lane := p.lane
	if lane != nil && w > 0 {
		p.pacer.NoteReceived(w)
	}
	p.laneMu.Unlock()
	if lane != nil {
		_ = issueProxyCredit(p, lane)
	}
}

// issueProxyCredit writes one standalone credit for lane when the watermark
// advanced and the cadence elapsed.
func issueProxyCredit(p *RemoteProxy, lane *tunnel.ScreenLane) error {
	p.laneMu.Lock()
	active := p.lane == lane && !p.suspended && p.remoteStream
	var (
		seq uint64
		ok  bool
	)
	if active {
		seq, ok = p.pacer.TakeStandalone()
	}
	gen := FormatStreamGen(p.streamGen)
	p.laneMu.Unlock()
	if !ok {
		return nil
	}
	raw, err := encodeJSONRecordBytes(RecordAck, AckMessage{Seq: seq, OK: true, StreamGen: gen})
	if err != nil {
		return err
	}
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	return writeProxyControl(lane, raw)
}

// --- shots ---

// proxyShot is a shot as its group brought it: complete, with its answer.
type proxyShot struct {
	hello  HelloMessage
	frames []RawRecord
	ack    AckMessage
}

// finishProxyShot hands s to the shot that waits for it, if it still does.
func finishProxyShot(p *RemoteProxy, s proxyShot) {
	p.muxMu.Lock()
	defer p.muxMu.Unlock()
	if p.shotDone != nil && p.shotNonce == s.ack.EchoNonce {
		p.shotDone <- s // it has room for one
		p.shotNonce, p.shotDone = 0, nil
	}
}

// errShotSuperseded ends a shot whose capture was over before or while it ran:
// an unconfirmed outcome, retryable after the next Hello (spec §11).
var errShotSuperseded = envelope.New(envelope.CodeSuperseded, "screen lane reconnecting; retry after the next hello")

// handleProxyRemoteShot runs one shot on capture gen. A geometry that came
// meanwhile is told after it.
func handleProxyRemoteShot(p *RemoteProxy, ctx context.Context, gen uint64, fresh bool, l *proxyLocal) error {
	p.muxMu.Lock()
	l.shooting = true
	p.muxMu.Unlock()
	defer func() {
		p.laneMu.Lock()
		defer p.laneMu.Unlock()
		p.muxMu.Lock()
		defer p.muxMu.Unlock()
		l.shooting = false
		if _, watches := p.streamSubs[l]; !watches && !p.suspended {
			// p.told stays: who only came for the shot is gone and reads no more.
			l.enqueueLocked(helloRecord(p.hello))
		}
	}()
	p.shotQueueMu.Lock()
	defer p.shotQueueMu.Unlock()
	if fn := p.beforeShotWrite.Load(); fn != nil {
		(*fn)()
	}
	done := make(chan proxyShot, 1)
	p.muxMu.Lock()
	p.nextReq++
	nonce := p.nextReq
	p.shotNonce, p.shotDone = nonce, done
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		if p.shotNonce == nonce {
			p.shotNonce, p.shotDone = 0, nil
		}
		p.muxMu.Unlock()
	}()
	if writeProxyLaneIfGen(p, gen, RecordControl, ControlMessage{Op: "shot", Fresh: fresh, Nonce: nonce, StreamGen: FormatStreamGen(gen)}) != nil {
		return errShotSuperseded
	}
	select {
	case s := <-done:
		if !s.ack.OK {
			code := s.ack.Code
			if code == "" {
				code = envelope.CodeInternal
			}
			return envelope.New(code, "%s", s.ack.Message)
		}
		if l.past(s.hello) {
			return errShotSuperseded // it watches too, and has seen the turn
		}
		p.laneMu.Lock()
		p.muxMu.Lock()
		l.from = max(l.from, s.hello.Epoch) // what it watches
		p.muxMu.Unlock()
		if s.hello.StreamGen == p.told.StreamGen && s.hello.Epoch > p.told.Epoch {
			p.told = s.hello
		}
		p.laneMu.Unlock()
		if err := l.writeHello(helloRecord(s.hello)); err != nil {
			return err
		}
		for _, rec := range s.frames {
			if err := writeConnRaw(&l.writeMu, l.conn, rec); err != nil {
				return err
			}
		}
		return writeConnJSON(&l.writeMu, l.conn, RecordEnd, EndMessage{Code: "ok"})
	case <-ctx.Done():
		return ctx.Err()
	}
}
