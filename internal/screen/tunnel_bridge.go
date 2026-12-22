package screen

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// HostScreenHandlerConfig configures the host-side screen lane handler wired
// into adbcap.HostSessionOptions.ScreenHandler.
type HostScreenHandlerConfig struct {
	Bridge              *adbbridge.HostBridge
	StateDir            string
	Now                 func() time.Time
	ConnectTimeout      time.Duration
	TeardownTimeout     time.Duration
	MaxGOPBytes         int
	InitialCreditWindow int
	// Parking, when non-nil, is the lease-scoped owner of the capture: a lost
	// lane parks it and the next open of the same tier reattaches it (v0.9.0
	// spec §11). Nil keeps one capture per lane.
	Parking *HostParking
}

func screenPathClass(isRelay, usesRelayCap bool) PathClass {
	if isRelay {
		return PathRelay
	}
	if usesRelayCap {
		return PathTurnUDP
	}
	return PathDirect
}

func startHostScreenSession(ctx context.Context, cfg HostScreenHandlerConfig, rights string, isRelay, usesRelayCap bool, maxSize, maxFPS, bitRate int) (*Session, error) {
	return StartSession(ctx, SessionConfig{
		Bridge:              cfg.Bridge,
		StateDir:            cfg.StateDir,
		Rights:              Rights(rights),
		Path:                screenPathClass(isRelay, usesRelayCap),
		Encoder:             EncoderOptions{MaxSize: maxSize, MaxFPS: maxFPS, VideoBitRate: bitRate},
		Now:                 cfg.Now,
		ConnectTimeout:      cfg.ConnectTimeout,
		TeardownTimeout:     cfg.TeardownTimeout,
		MaxGOPBytes:         cfg.MaxGOPBytes,
		InitialCreditWindow: cfg.InitialCreditWindow,
		DeferDeviceCleanup:  true,
	})
}

func writeHostScreenPrepErr(lane *tunnel.ScreenLane, budget *tunnel.ScreenBudget, err error) {
	if lane == nil || lane.Video == nil {
		return
	}
	ae := envelope.As(err)
	if raw, merr := encodeJSONRecordBytes(RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message}); merr == nil {
		f, wb := lane.Video.WireCostForPayload(len(raw))
		if !lane.IsRelay() || tunnel.TryChargeFinalScreenFrame(budget, f, wb, false) {
			_, _ = lane.Video.Write(raw)
		}
	}
}

// NewHostScreenPrepare returns a tunnel.ScreenPrepareFunc that boots the
// host-managed scrcpy-server v5.0.1 Session concurrently with the dedicated
// Relay or Direct screen lane dial/handshake.
func NewHostScreenPrepare(cfg HostScreenHandlerConfig) tunnel.ScreenPrepareFunc {
	return func(ctx context.Context, info tunnel.ScreenOpenInfo) (any, func(), error) {
		start := func(ctx context.Context) (*Session, error) {
			return startHostScreenSession(
				ctx,
				cfg,
				info.Rights,
				info.IsRelay(),
				info.UsesRelayEncoderCap(),
				info.MaxSize,
				info.MaxFPS,
				info.VideoBitRate,
			)
		}
		if cfg.Parking != nil {
			// A capture is compatible across carriers with the same rights
			// and the same resolved encoder envelope: relay and TURN share
			// one tier (spec §11), direct is another.
			enc, err := ResolveEncoderOptions(screenPathClass(info.IsRelay(), info.UsesRelayEncoderCap()),
				EncoderOptions{MaxSize: info.MaxSize, MaxFPS: info.MaxFPS, VideoBitRate: info.VideoBitRate})
			if err != nil {
				return nil, nil, err
			}
			tier := parkTier{rights: Rights(info.Rights), encoder: enc}
			a, err := cfg.Parking.acquire(ctx, cfg, tier, start)
			if err != nil {
				return nil, nil, err
			}
			// A lane that never came up (a dying carrier) parks the capture
			// again; Stop or lease end closes it inside release.
			return a, func() { a.release(true, envelope.CodeSlotOffline) }, nil
		}
		sess, err := start(ctx)
		if err != nil {
			return nil, nil, err
		}
		return sess, func() { sess.CloseDeferringDeviceCleanup(envelope.CodeSlotOffline) }, nil
	}
}

// NewHostScreenPreparedHandler returns a tunnel.ScreenPreparedHandler paired
// with NewHostScreenPrepare to serve an already-booted screen.Session as soon
// as the dedicated ScreenLane handshake finishes.
func NewHostScreenPreparedHandler() tunnel.ScreenPreparedHandler {
	return func(ctx context.Context, lane *tunnel.ScreenLane, budget *tunnel.ScreenBudget, prepared any, prepErr error) error {
		if prepErr != nil {
			writeHostScreenPrepErr(lane, budget, prepErr)
			return prepErr
		}
		if a, ok := prepared.(*hostAttach); ok && a != nil {
			endCode, lost := serveSessionOverLane(ctx, a.sess, lane, budget, a)
			a.release(lost, endCode)
			return nil
		}
		sess, ok := prepared.(*Session)
		if !ok || sess == nil {
			err := envelope.New(envelope.CodeInternal, "missing prepared screen session")
			writeHostScreenPrepErr(lane, budget, err)
			return err
		}
		endCode := ServeSessionOverLane(ctx, sess, lane, budget)
		sess.CloseDeferringDeviceCleanup(endCode)
		return nil
	}
}

// NewHostScreenHandler returns a tunnel.ScreenHostHandler that launches a
// host-managed scrcpy-server v5.0.1 Session and serves it over the dedicated
// direct (2 QUIC streams) or relay (/v1/data?channel=screen WS) ScreenLane
// under credit flow control, per-lease relay budget, and RevokeDataBarrier.
func NewHostScreenHandler(cfg HostScreenHandlerConfig) tunnel.ScreenHostHandler {
	return func(ctx context.Context, lane *tunnel.ScreenLane, budget *tunnel.ScreenBudget) error {
		sess, err := startHostScreenSession(
			ctx,
			cfg,
			lane.Rights,
			lane.IsRelay(),
			lane.UsesRelayEncoderCap(),
			lane.MaxSize,
			lane.MaxFPS,
			lane.VideoBitRate,
		)
		if err != nil {
			writeHostScreenPrepErr(lane, budget, err)
			return err
		}
		endCode := ServeSessionOverLane(ctx, sess, lane, budget)
		sess.CloseDeferringDeviceCleanup(endCode)
		return nil
	}
}

type pumpVidItem struct {
	raw []byte
	sub *Subscriber
	seq uint64
}

type hostLanePump struct {
	sess       *Session
	lane       *tunnel.ScreenLane
	budget     *tunnel.ScreenBudget
	isRelay    bool
	ctx        context.Context
	cancel     context.CancelFunc
	endMu      sync.Mutex
	endCode    envelope.Code
	budgetHit  atomic.Bool
	hiCh       chan []byte
	vidCh      chan pumpVidItem
	inputAckCh chan []byte
	initEpoch  uint32
	streamGen  uint64
	attach     *hostAttach
	reattach   bool // the first live subscribe skips the cached GOP
	subFailed  atomic.Bool
	subMu      sync.Mutex
	activeSub  *Subscriber
	subDone    chan struct{}
	clientID   uint64
	shotMu     sync.Mutex
	shotWG     sync.WaitGroup
}

func sendPumpJSON(p *hostLanePump, ch chan []byte, typ RecordType, v any) bool {
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return true
	}
	select {
	case ch <- raw:
		return true
	case <-p.ctx.Done():
		return false
	}
}

//go:noinline
func sendPumpAckErr(p *hostLanePump, ch chan []byte, code envelope.Code, msg string) {
	sendPumpJSON(p, ch, RecordAck, AckMessage{OK: false, Code: code, Message: msg})
}

func triggerPumpBudgetExhausted(p *hostLanePump) {
	p.budgetHit.Store(true)
	p.endMu.Lock()
	p.endCode = envelope.CodeScreenBudgetExhausted
	p.endMu.Unlock()
	if endRaw, err := encodeJSONRecordBytes(RecordEnd, EndMessage{
		Code:    envelope.CodeScreenBudgetExhausted,
		Message: "screen channel budget exhausted",
	}); err == nil {
		f, wb := p.lane.Video.WireCostForPayload(len(endRaw))
		if tunnel.TryChargeFinalScreenFrame(p.budget, f, wb, true) {
			_, _ = p.lane.Video.Write(endRaw)
		}
	}
	_ = p.lane.Close()
	p.cancel()
}

func writePumpChecked(p *hostLanePump, ec tunnel.ScreenConn, raw []byte) bool {
	if p.isRelay && p.budget != nil {
		f, wb := ec.WireCostForPayload(len(raw))
		if len(raw) >= 5 && RecordType(raw[4]) == RecordEnd {
			// Charge normal RecordEnd against [maxFrames, maxBytes] without bypassing cap.
			if !tunnel.TryChargeFinalScreenFrame(p.budget, f, wb, false) {
				p.cancel()
				return false
			}
		} else if p.budget.AdmitTX(f, wb) != nil {
			triggerPumpBudgetExhausted(p)
			return false
		}
	}
	if _, err := ec.Write(raw); err != nil {
		p.cancel()
		return false
	}
	return true
}

func runPumpVideoWriter(p *hostLanePump, wg *sync.WaitGroup) {
	defer wg.Done()
	for {
		var item pumpVidItem
		select {
		case raw := <-p.hiCh:
			item = pumpVidItem{raw: raw}
		default:
			select {
			case raw := <-p.hiCh:
				item = pumpVidItem{raw: raw}
			case item = <-p.vidCh:
				// Drain every pending hiCh ack BEFORE writing raw from vidCh.
				for {
					select {
					case hi := <-p.hiCh:
						if !writePumpChecked(p, p.lane.Video, hi) {
							return
						}
					default:
						goto writeOne
					}
				}
			case <-p.ctx.Done():
				return
			}
		}
	writeOne:
		if item.sub != nil && item.seq > 0 {
			item.sub.credits.NoteWireSend(item.seq, time.Now())
		}
		if !writePumpChecked(p, p.lane.Video, item.raw) {
			return
		}
	}
}

func stopPumpLiveSub(p *hostLanePump) {
	p.subMu.Lock()
	sub, done := p.activeSub, p.subDone
	p.activeSub, p.subDone = nil, nil
	p.subMu.Unlock()
	if sub != nil {
		p.sess.Unsubscribe(sub)
		if done != nil {
			<-done
		}
	}
}

func pumpSubEvents(p *hostLanePump, sub *Subscriber, shot bool, nonce uint64) {
	skipFirstHello := !shot
	var lastSeq uint64
	for {
		ev, ok := sub.NextEvent(p.ctx)
		if !ok {
			return
		}
		switch {
		case ev.hello != nil:
			if skipFirstHello && ev.hello.Epoch == p.initEpoch {
				skipFirstHello = false
				continue
			}
			skipFirstHello = false
			if !sendPumpJSON(p, p.hiCh, RecordHello, *ev.hello) {
				return
			}
		case ev.video != nil:
			lastSeq = ev.video.Seq
			if raw, err := encodeVideoRecordBytes(*ev.video); err == nil {
				item := pumpVidItem{raw: raw}
				if !shot {
					item.sub = sub
					item.seq = ev.video.Seq
				}
				select {
				case p.vidCh <- item:
				case <-p.ctx.Done():
					return
				}
			}
		case ev.end != nil:
			if p.attach.restarts() {
				return // the lane closes with no End and the Caller reopens it
			}
			if shot {
				// Queue onto vidCh so shot completion stays strictly AFTER shot video frames.
				if raw, err := encodeJSONRecordBytes(RecordAck, AckMessage{
					OK:        ev.end.Code == "" || ev.end.Code == "ok",
					Code:      ev.end.Code,
					Message:   ev.end.Message,
					Seq:       lastSeq,
					EchoNonce: nonce,
				}); err == nil {
					select {
					case p.vidCh <- pumpVidItem{raw: raw}:
					case <-p.ctx.Done():
					}
				}
			} else if !p.budgetHit.Load() {
				sendPumpJSON(p, p.hiCh, RecordEnd, *ev.end)
			}
			return
		}
	}
}

func startPumpLiveSub(p *hostLanePump, fresh bool) {
	p.subMu.Lock()
	prev, prevDone := p.activeSub, p.subDone
	p.activeSub, p.subDone = nil, nil
	p.subMu.Unlock()
	if prev != nil {
		// A re-request replaces the video subscription only: inputs held
		// under p.clientID stay held (a resync never cancels a drag).
		p.sess.retireSubscriber(prev)
		if prevDone != nil {
			<-prevDone
		}
	}
	var (
		sub *Subscriber
		err error
	)
	switch {
	case p.reattach:
		p.reattach = false
		sub, err = p.sess.subscribeReattach()
	case prev != nil:
		// A re-request on this lane (a Caller resync) keeps the frames
		// still in flight charged (spec §12).
		sub, err = p.sess.resubscribe(fresh, prev)
	default:
		sub, err = p.sess.Subscribe(false, fresh)
	}
	if err != nil {
		if p.attach.restarts() {
			p.cancel()
			return
		}
		ae := envelope.As(err)
		sendPumpJSON(p, p.hiCh, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		p.subFailed.Store(true)
		p.cancel()
		return
	}
	if prev == nil {
		if p.isRelay {
			sub.SetCadence(CreditCadenceRelay)
		} else {
			sub.SetCadence(CreditCadenceDirect)
		}
	}
	done := make(chan struct{})
	p.subMu.Lock()
	p.activeSub, p.subDone = sub, done
	if p.clientID == 0 {
		p.clientID = sub.id
	}
	p.subMu.Unlock()
	go func() {
		defer close(done)
		pumpSubEvents(p, sub, false, 0)
	}()
}

func runPumpShot(p *hostLanePump, fresh bool, nonce uint64) {
	p.shotWG.Add(1)
	go func() {
		defer p.shotWG.Done()
		p.shotMu.Lock()
		defer p.shotMu.Unlock()
		sub, err := p.sess.Subscribe(true, fresh)
		if err != nil {
			ae := envelope.As(err)
			sendPumpJSON(p, p.hiCh, RecordAck, AckMessage{OK: false, Code: ae.Code, Message: ae.Message, EchoNonce: nonce})
			return
		}
		defer p.sess.Unsubscribe(sub)
		pumpSubEvents(p, sub, true, nonce)
	}()
}

// ServeSessionOverLane pumps one active host screen.Session over a dedicated
// direct (2 QUIC streams) or relay (1 WebSocket, priority writer) ScreenLane.
func ServeSessionOverLane(ctx context.Context, sess *Session, lane *tunnel.ScreenLane, budget *tunnel.ScreenBudget) envelope.Code {
	code, _ := serveSessionOverLane(ctx, sess, lane, budget, nil)
	return code
}

// serveSessionOverLane serves sess over lane until the lane or the session
// ends. lost reports a lane that ended while the capture is still healthy
// (no End was owed: a carrier switch, a reconnect, or a lane drop), so a
// lease-scoped capture may be parked instead of closed. attach is the lease
// attachment being served (nil: a capture per lane); a reattached one makes
// the first live subscribe start from a fresh IDR instead of the cached GOP.
// screenBusyTimeout is the spec §9 busy-direction bound for the video
// direction; screenBusyCheck is how often the pump checks it.
const (
	screenBusyTimeout = 4 * time.Second
	screenBusyCheck   = 250 * time.Millisecond
)

func serveSessionOverLane(ctx context.Context, sess *Session, lane *tunnel.ScreenLane, budget *tunnel.ScreenBudget, attach *hostAttach) (endCode envelope.Code, lost bool) {
	if sess == nil || lane == nil || lane.Video == nil || lane.Input == nil {
		return envelope.CodeInternal, false
	}
	// isRelay charges the relay screen budget; shared is a lane whose video
	// and input/acks ride one conn (never in v0.9.0: relay input and acks
	// ride the ctl lane, spec §12, direct uses two QUIC streams).
	isRelay := lane.IsRelay()
	shared := lane.Video == lane.Input
	laneCtx, laneCancel := context.WithCancel(ctx)
	defer laneCancel()

	initHello := sess.Info()
	p := &hostLanePump{
		sess:      sess,
		lane:      lane,
		budget:    budget,
		isRelay:   isRelay,
		ctx:       laneCtx,
		cancel:    laneCancel,
		endCode:   envelope.CodeLeaseExpired,
		hiCh:      make(chan []byte, 128),
		vidCh:     make(chan pumpVidItem, 2),
		initEpoch: initHello.Epoch,
		streamGen: sess.StreamGen(),
		attach:    attach,
		reattach:  attach != nil && attach.reattach,
	}
	ackCh := p.hiCh
	if !shared {
		p.inputAckCh = make(chan []byte, 128)
		ackCh = p.inputAckCh
	}

	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go runPumpVideoWriter(p, &writerWG)
	if !shared {
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			for {
				select {
				case raw := <-p.inputAckCh:
					if !writePumpChecked(p, p.lane.Input, raw) {
						return
					}
				case <-laneCtx.Done():
					return
				}
			}
		}()
	}

	sendPumpJSON(p, p.hiCh, RecordHello, initHello)

	if lane.OnStalled != nil {
		// Busy video direction (spec §9): the credit window full with no
		// Caller credit for screenBusyTimeout means the lane carries
		// nothing although the ctl lane may be healthy; the carrier is
		// declared lost and the lease recovers (codex S2-6).
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			tick := time.NewTicker(screenBusyCheck)
			defer tick.Stop()
			var reported uint64
			for {
				select {
				case <-laneCtx.Done():
					return
				case now := <-tick.C:
					p.subMu.Lock()
					sub := p.activeSub
					p.subMu.Unlock()
					if sub != nil && lane.OnSent != nil {
						if seq := sub.credits.LastSent(); seq > reported {
							reported = seq
							lane.OnSent(seq)
						}
					}
					if sub != nil && sub.credits.Stalled(now) {
						lane.OnStalled()
						laneCancel()
						return
					}
				}
			}
		}()
	}

	if !shared {
		// The video conn is h2c only: a read returns only when the Caller
		// or the broker closed it. Without this a lane lost while nothing
		// streams would hold the capture attached until the lease ends.
		writerWG.Add(1)
		go func() {
			defer writerWG.Done()
			var b [1]byte
			_, _ = lane.Video.Read(b[:])
			laneCancel()
		}()
	}

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-sess.Done():
			if p.attach.restarts() {
				_ = lane.Close()
				laneCancel()
				return
			}
			sess.mu.Lock()
			code, msg := sess.endCode, sess.endMsg
			sess.mu.Unlock()
			if code == "" {
				code = envelope.CodePreempted
			}
			p.endMu.Lock()
			if p.endCode == envelope.CodeLeaseExpired || code == envelope.CodeScreenBudgetExhausted || code == envelope.CodePreempted {
				p.endCode = code
			}
			p.endMu.Unlock()
			if !p.budgetHit.Load() {
				endMsg := EndMessage{Code: code, Message: msg}
				sendPumpJSON(p, p.hiCh, RecordEnd, endMsg)
				if !shared {
					sendPumpJSON(p, p.inputAckCh, RecordEnd, endMsg)
				}
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-laneCtx.Done():
			}
			_ = lane.Close()
			laneCancel()
		case <-laneCtx.Done():
			_ = lane.Close()
		}
	}()

	ackPipe := make(chan pumpAck, 64)
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		runPumpAcks(p, ackPipe, ackCh, laneCtx)
	}()

	var prevRxF, prevRxB, lastID uint64
	if isRelay {
		prevRxF, prevRxB = lane.Input.RxFrames(), lane.Input.RxWireBytes()
	}

	for {
		rec, err := ReadRawRecord(lane.Input)
		if isRelay && budget != nil {
			curF, curB := lane.Input.RxFrames(), lane.Input.RxWireBytes()
			if curF > prevRxF || curB > prevRxB {
				df, db := curF-prevRxF, curB-prevRxB
				prevRxF, prevRxB = curF, curB
				if budget.ChargeRX(df, db) {
					triggerPumpBudgetExhausted(p)
					break
				}
			}
		}
		if err != nil {
			break
		}

		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if DecodeJSONRecord(rec.Body, &ctrl) != nil {
				sendPumpAckErr(p, ackCh, envelope.CodeInvalidInput, "malformed control record")
				continue
			}
			if StaleStreamGen(ctrl.StreamGen, p.streamGen) && ctrl.Op != "echo" {
				// A control queued for an attachment that ended never acts
				// on this one (spec §11).
				continue
			}
			switch ctrl.Op {
			case "stream":
				startPumpLiveSub(p, ctrl.Fresh)
			case "stop_stream":
				stopPumpLiveSub(p)
			case "shot":
				runPumpShot(p, ctrl.Fresh, ctrl.Nonce)
			case "credit":
				p.subMu.Lock()
				sub := p.activeSub
				p.subMu.Unlock()
				if sub != nil {
					if ctrl.RTTMs > 0 {
						sub.UpdateRTT(time.Duration(ctrl.RTTMs) * time.Millisecond)
					}
					if ctrl.Seq > 0 {
						sub.OnCredit(ctrl.Seq)
					}
				}
			case "echo":
				sendPumpJSON(p, ackCh, RecordAck, AckMessage{OK: true, EchoNonce: ctrl.Nonce})
			case "release_inputs":
				p.subMu.Lock()
				cid := p.clientID
				p.subMu.Unlock()
				if cid != 0 {
					sess.ReleaseClientInputs(cid)
				}
			default:
				sendPumpAckErr(p, ackCh, envelope.CodeServiceNotAllowed, "unknown control op "+ctrl.Op)
			}

		case RecordAck:
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) == nil && ack.Seq > 0 && !StaleStreamGen(ack.StreamGen, p.streamGen) {
				p.subMu.Lock()
				sub := p.activeSub
				p.subMu.Unlock()
				if sub != nil {
					sub.OnCredit(ack.Seq)
				}
			}

		case RecordInput:
			tunnel.NoteInputActivity(lane.Input) // paces direct QUIC bulk (spec §12)
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				sendPumpAckErr(p, ackCh, envelope.CodeInvalidInput, "malformed input record")
				continue
			}
			if StaleStreamGen(in.StreamGen, p.streamGen) {
				// Interrupted, never executed: checked before the device
				// write, in ack order (spec §11).
				done := make(chan AckMessage, 1)
				done <- AckMessage{ID: in.ID, OK: false, Interrupted: true, StreamGen: in.StreamGen}
				select {
				case ackPipe <- pumpAck{ch: done}:
				case <-laneCtx.Done():
				}
				continue
			}
			p.subMu.Lock()
			if p.clientID == 0 {
				sess.mu.Lock()
				sess.nextSubID++
				p.clientID = sess.nextSubID
				sess.mu.Unlock()
			}
			cid, sub := p.clientID, p.activeSub
			p.subMu.Unlock()
			if in.CreditSeq > 0 && sub != nil {
				sub.OnCredit(in.CreditSeq)
			}
			ackChIn, nextID := sess.SubmitInput(cid, lastID, in)
			lastID = nextID
			select {
			case ackPipe <- pumpAck{ch: ackChIn, continuous: ContinuousInput(&in)}:
			case <-laneCtx.Done():
			}

		default:
			sendPumpAckErr(p, ackCh, envelope.CodeServiceNotAllowed, "unsupported record type")
		}
	}

	laneCancel()
	_ = lane.Close()
	close(ackPipe)
	<-ackDone
	p.subMu.Lock()
	cid := p.clientID
	p.subMu.Unlock()
	wedged := false
	if cid != 0 {
		// Retire this attachment at the device writer before anything else
		// can write for it (the unsubscribe below included): none of its
		// queued inputs may reach the device after the lane is gone, and a
		// reattach must not race a write still in progress. Then release
		// what the device holds for it, which follows accepted writes only.
		// A write or release that cannot finish within the bound means a
		// wedged control socket: the capture is closed rather than parked
		// (spec §11).
		wedged = !sess.retireClient(cid, attachRetireBound)
		if !wedged && !sess.releaseRetired(cid, attachRetireBound) {
			wedged = true
		}
		if wedged {
			// Close the capture before anything else waits on its writer:
			// the barrier closes the device streams (unblocking the stuck
			// write) and joins the writer, so the unsubscribe below cannot
			// queue behind it (codex S2-5).
			sess.RevokeDataBarrier(envelope.CodeInternal, "screen control socket wedged")
		}
	}
	stopPumpLiveSub(p)
	p.shotWG.Wait()
	writerWG.Wait()
	<-watchDone

	p.endMu.Lock()
	code := p.endCode
	p.endMu.Unlock()
	lost = !wedged && !sessionEnded(sess) && !p.budgetHit.Load() && !p.subFailed.Load()
	return code, lost
}

// pumpAck is one input whose ack the lane owes, in input order.
type pumpAck struct {
	ch         <-chan AckMessage
	continuous bool // a touch MOVE or a scroll (spec §14)
}

// ContinuousInput reports a touch MOVE or a scroll: acked cumulatively
// (spec §14), never one ack per event.
func ContinuousInput(in *InputMessage) bool {
	return in != nil && (in.Op == "scroll" || in.Op == "touch" && in.Action == "move")
}

// runPumpAcks writes the lane's input acks in input order (spec §14). A
// discrete input (DOWN/UP/CANCEL/KEY/TEXT) and every failure is acked at
// once, one ack per event. A successful MOVE or scroll is acked
// cumulatively: an ack for id X covers every earlier continuous input
// (the Caller resolves them), so its own ack is held and written only if
// no later ack followed within one credit tick (80 ms on QUIC, 250 ms on
// relay).
func runPumpAcks(p *hostLanePump, pipe <-chan pumpAck, out chan []byte, ctx context.Context) {
	tick := CreditCadenceDirect
	if p.isRelay {
		tick = CreditCadenceRelay
	}
	var (
		held    *AckMessage
		flushAt <-chan time.Time
		timer   *time.Timer
	)
	stopTimer := func() {
		if timer != nil {
			timer.Stop()
			timer, flushAt = nil, nil
		}
	}
	defer stopTimer()
	flush := func() {
		if held != nil {
			sendPumpJSON(p, out, RecordAck, *held)
			held = nil
		}
		stopTimer()
	}
	for {
		select {
		case pa, ok := <-pipe:
			if !ok {
				flush()
				return
			}
			var ack AckMessage
			select {
			case ack = <-pa.ch:
			case <-ctx.Done():
				return
			}
			if !ack.OK && p.attach.restarts() {
				continue // lost with the capture: the Caller answers it interrupted
			}
			if pa.continuous && ack.OK && !ack.Interrupted {
				a := ack
				held = &a
				if timer == nil {
					timer = time.NewTimer(tick)
					flushAt = timer.C
				}
				continue
			}
			// This ack covers every continuous input held before it.
			held = nil
			stopTimer()
			sendPumpJSON(p, out, RecordAck, ack)
		case <-flushAt:
			timer, flushAt = nil, nil
			flush()
		case <-ctx.Done():
			return
		}
	}
}
