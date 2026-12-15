package screen

import (
	"context"
	"encoding/json"
	"github.com/loaful/device-slot/internal/adbcap"
	"net"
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
}

func startHostScreenSession(ctx context.Context, cfg HostScreenHandlerConfig, rights string, isRelay, usesRelayCap bool, maxSize, maxFPS, bitRate int) (*Session, error) {
	pathClass := PathDirect
	if isRelay {
		pathClass = PathRelay
	} else if usesRelayCap {
		pathClass = PathTurnUDP
	}
	return StartSession(ctx, SessionConfig{
		Bridge:              cfg.Bridge,
		StateDir:            cfg.StateDir,
		Rights:              Rights(rights),
		Path:                pathClass,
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
		sess, err := startHostScreenSession(
			ctx,
			cfg,
			info.Rights,
			info.IsRelay(),
			info.UsesRelayEncoderCap(),
			info.MaxSize,
			info.MaxFPS,
			info.VideoBitRate,
		)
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
	vidCh      chan []byte
	inputAckCh chan []byte
	initEpoch  uint32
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
		var raw []byte
		select {
		case raw = <-p.hiCh:
		default:
			select {
			case raw = <-p.hiCh:
			case raw = <-p.vidCh:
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
		if !writePumpChecked(p, p.lane.Video, raw) {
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
				select {
				case p.vidCh <- raw:
				case <-p.ctx.Done():
					return
				}
			}
		case ev.end != nil:
			if shot {
				// Queue onto vidCh so shot completion stays strictly AFTER shot video frames.
				sendPumpJSON(p, p.vidCh, RecordAck, AckMessage{
					OK:        ev.end.Code == "" || ev.end.Code == "ok",
					Code:      ev.end.Code,
					Message:   ev.end.Message,
					Seq:       lastSeq,
					EchoNonce: nonce,
				})
			} else if !p.budgetHit.Load() {
				sendPumpJSON(p, p.hiCh, RecordEnd, *ev.end)
			}
			return
		}
	}
}

func startPumpLiveSub(p *hostLanePump, fresh bool) {
	stopPumpLiveSub(p)
	sub, err := p.sess.Subscribe(false, fresh)
	if err != nil {
		ae := envelope.As(err)
		sendPumpJSON(p, p.hiCh, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		p.cancel()
		return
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
	if sess == nil || lane == nil || lane.Video == nil || lane.Input == nil {
		return envelope.CodeInternal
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
		vidCh:     make(chan []byte, 2),
		initEpoch: initHello.Epoch,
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

	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-sess.Done():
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

	ackPipe := make(chan (<-chan AckMessage), 64)
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		for ch := range ackPipe {
			select {
			case ack := <-ch:
				sendPumpJSON(p, ackCh, RecordAck, ack)
			case <-laneCtx.Done():
				return
			}
		}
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
			if DecodeJSONRecord(rec.Body, &ack) == nil && ack.Seq > 0 {
				p.subMu.Lock()
				sub := p.activeSub
				p.subMu.Unlock()
				if sub != nil {
					sub.OnCredit(ack.Seq)
				}
			}

		case RecordInput:
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				sendPumpAckErr(p, ackCh, envelope.CodeInvalidInput, "malformed input record")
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
			case ackPipe <- ackChIn:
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
	stopPumpLiveSub(p)
	p.subMu.Lock()
	cid := p.clientID
	p.subMu.Unlock()
	if cid != 0 {
		// Bound input release identically to CloseWithReason so a wedged ADB
		// control stream can never hang Owner Stop or teardown.
		relDone := make(chan struct{})
		go func() {
			defer close(relDone)
			sess.ReleaseClientInputs(cid)
		}()
		select {
		case <-relDone:
		case <-time.After(200 * time.Millisecond):
		}
	}
	p.shotWG.Wait()
	writerWG.Wait()
	<-watchDone

	p.endMu.Lock()
	code := p.endCode
	p.endMu.Unlock()
	return code
}

// --- Caller-side remote screen.sock proxy ---

// RemoteProxyConfig configures a caller-side per-lease `screen.sock` server.
type RemoteProxyConfig struct {
	Session            *adbcap.RemoteSession
	StateDir           string
	LeaseID            string
	ExplicitSocketPath string
	OpenRequest        tunnel.ScreenOpenRequest
	Now                func() time.Time
}

// RemoteProxy serves `0600` AF_UNIX `screen.sock` for a remote `borrow` session.
type RemoteProxy struct {
	*unixConnServer
	cfg   RemoteProxyConfig
	nowFn func() time.Time

	openMu        sync.Mutex
	laneMu        sync.Mutex
	lane          *tunnel.ScreenLane
	laneCancel    context.CancelFunc
	laneWriteMu   sync.Mutex
	hello         HelloMessage
	hasHello      bool
	remoteStream  bool
	resyncPending bool
	pacer         *CreditPacer
	lastResync    time.Time

	muxMu       sync.Mutex
	nextReq     uint64
	waits       map[uint64]chan AckMessage
	shotNonce   uint64
	shotFrames  chan RawRecord
	shotDone    chan AckMessage
	shotQueueMu sync.Mutex
	streamSubs  map[chan RawRecord]struct{}
}

// StartRemoteProxy binds `0600` AF_UNIX `screen.sock` and serves local clients.
func StartRemoteProxy(cfg RemoteProxyConfig) (*RemoteProxy, error) {
	if cfg.Session == nil {
		return nil, envelope.New(envelope.CodeInternal, "remote screen proxy requires a RemoteSession")
	}
	u, err := startUnixConnServer(cfg.StateDir, cfg.LeaseID, cfg.ExplicitSocketPath)
	if err != nil {
		return nil, err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	p := &RemoteProxy{
		unixConnServer: u,
		cfg:            cfg,
		nowFn:          nowFn,
		waits:          map[uint64]chan AckMessage{},
		streamSubs:     map[chan RawRecord]struct{}{},
	}
	p.wg.Add(2)
	go runUnixConnAccept(p.unixConnServer, func(nc net.Conn) { handleProxyLocalConn(p, nc) })
	go watchProxySessionDone(p)
	return p, nil
}

func watchProxySessionDone(p *RemoteProxy) {
	defer p.wg.Done()
	select {
	case <-p.cfg.Session.Done():
		closeProxyRemoteLane(p, &EndMessage{Code: envelope.CodePreempted, Message: "remote session ended"})
		stopUnixConnServer(p.unixConnServer)
	case <-p.ctx.Done():
	}
}

// Close shuts down `screen.sock`, closes any open remote screen lane, and
// removes the owned lease socket directory when created by StartRemoteProxy.
func (p *RemoteProxy) Close() error {
	return closeUnixConnServer(p.unixConnServer, func() {
		closeProxyRemoteLane(p, &EndMessage{Code: envelope.CodePreempted, Message: "remote session ended"})
	})
}

func ensureProxyRemoteLane(p *RemoteProxy, ctx context.Context) (*tunnel.ScreenLane, HelloMessage, error) {
	// Serialize open attempts under openMu (NOT laneMu) so RemoteProxy.Close()
	// cancels p.ctx (parent of ctx) and unblocks a stalled RecordHello immediately.
	p.openMu.Lock()
	defer p.openMu.Unlock()

	p.laneMu.Lock()
	if p.lane != nil && p.hasHello {
		lane, hello := p.lane, p.hello
		p.laneMu.Unlock()
		return lane, hello, nil
	}
	p.laneMu.Unlock()

	if err := ctx.Err(); err != nil {
		return nil, HelloMessage{}, err
	}
	openCtx, cancel := context.WithTimeout(ctx, tunnel.DefaultRelayDialTimeout)
	defer cancel()

	lane, err := p.cfg.Session.OpenScreen(openCtx, p.cfg.OpenRequest)
	if err != nil {
		return nil, HelloMessage{}, err
	}
	stopRead := context.AfterFunc(openCtx, func() { _ = lane.Close() })
	rec, err := ReadRawRecord(lane.Video)
	stopRead()
	if err != nil {
		_ = lane.Close()
		if openCtx.Err() != nil {
			return nil, HelloMessage{}, openCtx.Err()
		}
		return nil, HelloMessage{}, envelope.New(envelope.CodeSlotOffline, "read remote screen hello: %v", err)
	}
	var hello HelloMessage
	if rec.Type == RecordEnd {
		var end EndMessage
		_ = DecodeJSONRecord(rec.Body, &end)
		_ = lane.Close()
		if end.Code == "" {
			end.Code = envelope.CodeInternal
		}
		if end.Code == envelope.CodeScreenBudgetExhausted {
			p.cfg.Session.MarkScreenBudgetHit()
		}
		return nil, HelloMessage{}, envelope.New(end.Code, "%s", end.Message)
	}
	if rec.Type != RecordHello || DecodeJSONRecord(rec.Body, &hello) != nil || hello.Protocol != WireProtocol {
		_ = lane.Close()
		return nil, HelloMessage{}, envelope.New(envelope.CodeCapabilityUnsupported, "invalid or unsupported remote screen hello")
	}

	p.laneMu.Lock()
	defer p.laneMu.Unlock()
	if p.ctx.Err() != nil {
		_ = lane.Close()
		return nil, HelloMessage{}, p.ctx.Err()
	}
	lctx, lcancel := context.WithCancel(p.ctx)
	p.lane, p.laneCancel = lane, lcancel
	p.hello, p.hasHello, p.remoteStream = hello, true, false
	p.pacer = NewCreditPacer(p.nowFn)
	p.wg.Add(2)
	go readProxyRemoteLoop(p, lane, lane.Video, lctx, true)
	go runProxyCreditPacer(p, lane, lctx)
	if lane.Input != lane.Video {
		p.wg.Add(1)
		go readProxyRemoteLoop(p, lane, lane.Input, lctx, false)
	}
	return lane, hello, nil
}

func writeProxyRemoteInput(p *RemoteProxy, lane *tunnel.ScreenLane, typ RecordType, v any) error {
	raw, err := encodeJSONRecordBytes(typ, v)
	if err != nil {
		return err
	}
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	_, err = lane.Input.Write(raw)
	return err
}

func tryProxyResync(p *RemoteProxy, lane *tunnel.ScreenLane) {
	raw, err := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: true})
	if err != nil {
		return
	}
	now := p.nowFn()
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()
	p.laneMu.Lock()
	send := p.lane == lane && p.remoteStream && p.resyncPending && now.Sub(p.lastResync) >= 500*time.Millisecond
	if send {
		p.lastResync = now
	}
	p.laneMu.Unlock()
	if send {
		_, _ = lane.Input.Write(raw)
	}
}

func runProxyCreditPacer(p *RemoteProxy, lane *tunnel.ScreenLane, lctx context.Context) {
	defer p.wg.Done()
	ticker := time.NewTicker(StandaloneCreditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-lctx.Done():
			return
		case <-ticker.C:
			p.laneMu.Lock()
			active := p.lane == lane && p.remoteStream
			resync := active && p.resyncPending
			pacer := p.pacer
			p.laneMu.Unlock()
			if resync {
				// Retry pending keyframe recovery on static screens if an earlier
				// recovery keyframe was dropped during the 500ms rate-limit window.
				tryProxyResync(p, lane)
			}
			if active && !resync && pacer != nil {
				if seq, ok := pacer.TakeStandalone(); ok {
					if writeProxyRemoteInput(p, lane, RecordAck, AckMessage{Seq: seq, OK: true}) != nil {
						return
					}
				}
			}
		}
	}
}

func closeProxyRemoteLane(p *RemoteProxy, end *EndMessage) {
	p.laneMu.Lock()
	lane, cancel := p.lane, p.laneCancel
	p.lane, p.laneCancel = nil, nil
	p.hasHello, p.remoteStream, p.resyncPending = false, false, false
	p.laneMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if lane != nil {
		_ = lane.Close()
	}
	if end == nil {
		end = &EndMessage{Code: envelope.CodeSlotOffline, Message: "remote screen lane closed"}
	}
	endRaw, _ := json.Marshal(*end)
	endRec := RawRecord{Type: RecordEnd, Body: endRaw}

	p.muxMu.Lock()
	for k, ch := range p.waits {
		select {
		case ch <- AckMessage{ID: k, EchoNonce: k, OK: false, Code: end.Code, Message: end.Message}:
		default:
		}
		delete(p.waits, k)
	}
	if p.shotDone != nil {
		select {
		case p.shotDone <- AckMessage{OK: false, Code: end.Code, Message: end.Message, EchoNonce: p.shotNonce}:
		default:
		}
		p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
	}
	for ch := range p.streamSubs {
		select {
		case ch <- endRec:
		default:
		}
	}
	p.muxMu.Unlock()
}

func dispatchProxyAck(p *RemoteProxy, ack AckMessage) {
	p.muxMu.Lock()
	var ch chan AckMessage
	key := ack.EchoNonce
	if key == 0 {
		key = ack.ID
	}
	if key != 0 {
		if c, ok := p.waits[key]; ok {
			delete(p.waits, key)
			ch = c
		} else if ack.EchoNonce != 0 && p.shotDone != nil && p.shotNonce == ack.EchoNonce {
			ch = p.shotDone
			p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
		}
	}
	p.muxMu.Unlock()
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}

func readProxyRemoteLoop(p *RemoteProxy, lane *tunnel.ScreenLane, ec tunnel.ScreenConn, lctx context.Context, videoStream bool) {
	defer p.wg.Done()
	for {
		rec, err := ReadRawRecord(ec)
		if err != nil {
			if lctx.Err() == nil {
				closeProxyRemoteLane(p, &EndMessage{Code: envelope.CodeSlotOffline, Message: "remote screen lane closed"})
			}
			return
		}
		switch rec.Type {
		case RecordHello:
			var h HelloMessage
			if DecodeJSONRecord(rec.Body, &h) == nil {
				p.laneMu.Lock()
				if p.lane == lane {
					p.hello = h
				}
				p.laneMu.Unlock()
			}
			if videoStream {
				fanoutProxyStreamRecord(p, rec)
			}

		case RecordVideo:
			if !videoStream {
				continue
			}
			vf, derr := DecodeVideoRecord(rec.Body)
			if derr != nil {
				continue
			}
			if (vf.Flags & FlagVideoSnapshot) != 0 {
				p.muxMu.Lock()
				sf := p.shotFrames
				p.muxMu.Unlock()
				if sf != nil {
					select {
					case sf <- rec:
					case <-lctx.Done():
						return
					}
				}
				continue
			}
			delivered, dropped := fanoutProxyStreamRecord(p, rec)
			if dropped {
				p.laneMu.Lock()
				if p.lane == lane && p.remoteStream {
					p.resyncPending = true
				}
				p.laneMu.Unlock()
				go tryProxyResync(p, lane)
			} else if delivered {
				isKey := (vf.Flags & FlagVideoKeyFrame) != 0
				p.laneMu.Lock()
				if p.lane == lane && p.remoteStream && p.pacer != nil {
					if p.resyncPending {
						if isKey {
							p.resyncPending = false
						}
					}
					if !p.resyncPending {
						p.pacer.NoteReceived(vf.Seq)
						if seq, ok := p.pacer.TakeStandalone(); ok {
							go writeProxyRemoteInput(p, lane, RecordAck, AckMessage{Seq: seq, OK: true})
						}
					}
				}
				p.laneMu.Unlock()
			}

		case RecordAck:
			var ack AckMessage
			if DecodeJSONRecord(rec.Body, &ack) == nil {
				dispatchProxyAck(p, ack)
			}

		case RecordEnd:
			var end EndMessage
			_ = DecodeJSONRecord(rec.Body, &end)
			if end.Code == envelope.CodeScreenBudgetExhausted {
				p.cfg.Session.MarkScreenBudgetHit()
			}
			closeProxyRemoteLane(p, &end)
			return
		}
	}
}

func fanoutProxyStreamRecord(p *RemoteProxy, rec RawRecord) (delivered, dropped bool) {
	p.muxMu.Lock()
	for ch := range p.streamSubs {
		select {
		case ch <- rec:
			delivered = true
		default:
			dropped = true
		}
	}
	p.muxMu.Unlock()
	return delivered, dropped
}

// sendProxyRequest assigns the next wire id, registers its ack waiter, and
// writes the record inside one laneWriteMu critical section, so wire
// RecordInput ids strictly increase in lane write order across every local
// connection (docs/screen-wire.md §4.3; the host rejects a smaller id with
// invalid_input). Lock order: laneWriteMu -> muxMu, then laneMu, never nested.
func sendProxyRequest(p *RemoteProxy, lane *tunnel.ScreenLane, ctrl *ControlMessage, in *InputMessage) (<-chan AckMessage, error) {
	ch := make(chan AckMessage, 1)
	p.laneWriteMu.Lock()
	defer p.laneWriteMu.Unlock()

	p.muxMu.Lock()
	p.nextReq++
	key := p.nextReq
	p.waits[key] = ch
	p.muxMu.Unlock()

	var (
		raw []byte
		err error
	)
	if ctrl != nil {
		c := *ctrl
		c.Nonce = key
		raw, err = encodeJSONRecordBytes(RecordControl, c)
	} else {
		msg := *in
		msg.ID = key
		p.laneMu.Lock()
		if p.pacer != nil {
			if seq := p.pacer.TakePiggyback(); seq > 0 {
				msg.CreditSeq = seq
			}
		}
		p.laneMu.Unlock()
		raw, err = encodeJSONRecordBytes(RecordInput, msg)
	}
	if err == nil {
		_, err = lane.Input.Write(raw)
	}
	if err != nil {
		p.muxMu.Lock()
		delete(p.waits, key)
		p.muxMu.Unlock()
		return nil, err
	}
	return ch, nil
}

const (
	// proxyPendingCap bounds the items one local connection may queue ahead
	// of its lane sender; the local reader blocks when it is full.
	proxyPendingCap = 256
	// proxyInflightCap bounds the requests written to the lane whose acks the
	// connection's responder has not delivered yet.
	proxyInflightCap = 256
	// proxyAckDrainTimeout bounds how long a closing connection keeps
	// delivering acks for requests already written to the lane.
	proxyAckDrainTimeout = 5 * time.Second
)

type proxyItemKind uint8

const (
	proxyItemInput proxyItemKind = iota
	proxyItemEcho
	// proxyItemCoalesced is a queued move superseded by a later move for the
	// same (pointer_id, epoch); it is acked locally and never sent.
	proxyItemCoalesced
)

type proxyItem struct {
	kind   proxyItemKind
	origID uint64 // local RecordInput.id, or local echo nonce
	in     InputMessage
	lane   *tunnel.ScreenLane
}

func isProxyMove(it proxyItem) bool {
	return it.kind == proxyItemInput && it.in.Op == "touch" && it.in.Action == "move"
}

// proxyInputQueue orders one local connection's inputs and echoes between its
// reader and its single lane sender, coalescing touch moves that pile up
// while the sender is busy.
type proxyInputQueue struct {
	mu     sync.Mutex
	items  []proxyItem
	closed bool
	wake   chan struct{} // sender: items available or closed
	space  chan struct{} // reader: room freed or closed
}

func newProxyInputQueue() *proxyInputQueue {
	return &proxyInputQueue{wake: make(chan struct{}, 1), space: make(chan struct{}, 1)}
}

func signalProxyQueue(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

var errProxyQueueClosed = envelope.New(envelope.CodeSlotOffline, "screen connection input queue closed")

// push appends it in arrival order. A touch move supersedes the newest
// still-pending sendable item when that item is a move for the same
// (pointer_id, epoch): no reliable event can sit between them, because any
// reliable event would itself be the newest sendable item.
func (q *proxyInputQueue) push(ctx context.Context, it proxyItem) error {
	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return errProxyQueueClosed
		}
		if len(q.items) < proxyPendingCap {
			if isProxyMove(it) {
				for j := len(q.items) - 1; j >= 0; j-- {
					prev := q.items[j]
					if prev.kind == proxyItemCoalesced {
						continue
					}
					if isProxyMove(prev) && prev.in.PointerID == it.in.PointerID && prev.in.Epoch == it.in.Epoch {
						q.items[j] = proxyItem{kind: proxyItemCoalesced, origID: prev.origID}
					}
					break
				}
			}
			q.items = append(q.items, it)
			q.mu.Unlock()
			signalProxyQueue(q.wake)
			return nil
		}
		q.mu.Unlock()
		select {
		case <-q.space:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// pop returns the oldest item; ok is false once the queue is closed and
// drained, or ctx ends.
func (q *proxyInputQueue) pop(ctx context.Context) (proxyItem, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			it := q.items[0]
			q.items[0] = proxyItem{}
			q.items = q.items[1:]
			q.mu.Unlock()
			signalProxyQueue(q.space)
			return it, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return proxyItem{}, false
		}
		select {
		case <-q.wake:
		case <-ctx.Done():
			return proxyItem{}, false
		}
	}
}

// close stops new pushes; the sender still drains what is queued.
func (q *proxyInputQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	signalProxyQueue(q.wake)
	signalProxyQueue(q.space)
}

// abort stops new pushes and discards what is queued.
func (q *proxyInputQueue) abort() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.mu.Unlock()
	signalProxyQueue(q.wake)
	signalProxyQueue(q.space)
}

// proxyInflight is one request whose ack the responder owes the local
// connection, in the order the connection queued it.
type proxyInflight struct {
	origID uint64
	echo   bool
	ch     <-chan AckMessage
	ack    *AckMessage // already resolved (coalesced move)
}

// runProxyInputSender is the only writer of one local connection's inputs and
// echoes to the lane. It keeps draining queued items after the connection's
// reader stops (so a quick down/up/close still reaches the host) and exits
// when the queue is closed and empty, the proxy closes, or a lane write fails.
func runProxyInputSender(p *RemoteProxy, q *proxyInputQueue, inflight chan<- proxyInflight, writeMu *sync.Mutex, conn net.Conn) {
	defer close(inflight)
	for {
		it, ok := q.pop(p.ctx)
		if !ok {
			return
		}
		var fl proxyInflight
		switch it.kind {
		case proxyItemCoalesced:
			fl = proxyInflight{origID: it.origID, ack: &AckMessage{OK: true, Coalesced: true}}
		case proxyItemEcho:
			ch, err := sendProxyRequest(p, it.lane, &ControlMessage{Op: "echo"}, nil)
			if err != nil {
				failProxyConn(q, writeMu, conn, "remote echo failed")
				return
			}
			fl = proxyInflight{origID: it.origID, echo: true, ch: ch}
		default:
			ch, err := sendProxyRequest(p, it.lane, nil, &it.in)
			if err != nil {
				failProxyConn(q, writeMu, conn, "write remote input failed")
				return
			}
			fl = proxyInflight{origID: it.origID, ch: ch}
		}
		select {
		case inflight <- fl:
		case <-p.ctx.Done():
			return
		}
	}
}

func failProxyConn(q *proxyInputQueue, writeMu *sync.Mutex, conn net.Conn, msg string) {
	q.abort()
	writeConnEndErr(writeMu, conn, envelope.CodeSlotOffline, msg)
	_ = conn.Close()
}

// runProxyAckResponder delivers acks to the local connection in the order the
// connection queued its requests, rewriting wire ids back to local ids. After
// a local write failure or ctx end it only drains inflight so the sender
// never blocks on it.
func runProxyAckResponder(ctx context.Context, p *RemoteProxy, inflight <-chan proxyInflight, writeMu *sync.Mutex, conn net.Conn, clientEpoch uint32) {
	dead := false
	for fl := range inflight {
		if dead {
			continue
		}
		var ack AckMessage
		if fl.ack != nil {
			ack = *fl.ack
		} else {
			select {
			case ack = <-fl.ch:
			case <-ctx.Done():
				dead = true
				continue
			}
		}
		syncProxyHello(p, writeMu, conn, &clientEpoch)
		if fl.echo {
			ack.EchoNonce = fl.origID
		} else {
			ack.ID, ack.EchoNonce = fl.origID, 0
		}
		if writeConnJSON(writeMu, conn, RecordAck, ack) != nil {
			dead = true
			_ = conn.Close()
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

func syncProxyHello(p *RemoteProxy, mu *sync.Mutex, conn net.Conn, clientEpoch *uint32) {
	p.laneMu.Lock()
	cur, has := p.hello, p.hasHello
	p.laneMu.Unlock()
	if has && cur.Epoch != *clientEpoch {
		*clientEpoch = cur.Epoch
		_ = writeConnJSON(mu, conn, RecordHello, cur)
	}
}

func handleProxyLocalConn(p *RemoteProxy, conn net.Conn) {
	lane, hello, err := ensureProxyRemoteLane(p, p.ctx)
	if err != nil {
		ae := envelope.As(err)
		_ = WriteJSONRecord(conn, RecordEnd, EndMessage{Code: ae.Code, Message: ae.Message})
		return
	}
	var writeMu sync.Mutex
	if writeConnJSON(&writeMu, conn, RecordHello, hello) != nil {
		return
	}
	connCtx, connCancel := context.WithCancel(p.ctx)
	defer connCancel()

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
		runProxyInputSender(p, queue, inflight, &writeMu, conn)
	}()
	go func() {
		defer close(responderDone)
		runProxyAckResponder(respCtx, p, inflight, &writeMu, conn, hello.Epoch)
	}()

	var (
		localSub chan RawRecord
		subDone  chan struct{}
		hadInput bool
	)
	stopSub := func() {
		if localSub != nil {
			p.muxMu.Lock()
			delete(p.streamSubs, localSub)
			close(localSub)
			p.muxMu.Unlock()
			<-subDone
			localSub, subDone = nil, nil

			// Re-check watcher count AFTER draining under laneWriteMu -> laneMu -> muxMu
			// so a newly joined watcher cannot be killed by a stale stop_stream and a
			// queued resync cannot restart streaming after stop_stream.
			rawStop, _ := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stop_stream"})
			p.laneWriteMu.Lock()
			p.laneMu.Lock()
			p.muxMu.Lock()
			empty := len(p.streamSubs) == 0
			p.muxMu.Unlock()
			var stopLane *tunnel.ScreenLane
			if empty && p.remoteStream {
				p.remoteStream = false
				p.resyncPending = false
				stopLane = p.lane
			}
			p.laneMu.Unlock()
			if stopLane != nil && len(rawStop) > 0 {
				_, _ = stopLane.Input.Write(rawStop)
			}
			p.laneWriteMu.Unlock()
		}
	}
	defer func() {
		// release_inputs must follow every input this connection queued, so
		// wait for the sender to finish writing them to the lane first.
		queue.close()
		<-senderDone
		stopSub()
		if hadInput {
			p.laneMu.Lock()
			curLane := p.lane
			p.laneMu.Unlock()
			if curLane != nil {
				_ = writeProxyRemoteInput(p, curLane, RecordControl, ControlMessage{Op: "release_inputs"})
			}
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
		p.laneMu.Lock()
		curLane := p.lane
		p.laneMu.Unlock()
		if curLane == nil {
			curLane, _, err = ensureProxyRemoteLane(p, connCtx)
			if err != nil {
				ae := envelope.As(err)
				writeConnEndErr(&writeMu, conn, ae.Code, ae.Message)
				return
			}
		}
		lane = curLane

		switch rec.Type {
		case RecordControl:
			var ctrl ControlMessage
			if DecodeJSONRecord(rec.Body, &ctrl) != nil {
				writeConnAckErr(&writeMu, conn, envelope.CodeInvalidInput, "malformed control record")
				continue
			}
			switch ctrl.Op {
			case "echo":
				if queue.push(connCtx, proxyItem{kind: proxyItemEcho, origID: ctrl.Nonce, lane: lane}) != nil {
					return
				}

			case "stream":
				stopSub()
				sub := make(chan RawRecord, maxCreditWindow+8)
				done := make(chan struct{})
				// Register watcher and emit stream control atomically under
				// laneWriteMu -> laneMu -> muxMu so stop_stream cannot reorder past it.
				p.laneWriteMu.Lock()
				p.laneMu.Lock()
				p.muxMu.Lock()
				p.streamSubs[sub] = struct{}{}
				p.muxMu.Unlock()
				alreadyStreaming := p.remoteStream
				p.remoteStream = true
				p.laneMu.Unlock()
				rawStream, merr := encodeJSONRecordBytes(RecordControl, ControlMessage{Op: "stream", Fresh: ctrl.Fresh || alreadyStreaming})
				var werr error
				if merr != nil {
					werr = merr
				} else {
					_, werr = lane.Input.Write(rawStream)
				}
				p.laneWriteMu.Unlock()

				localSub, subDone = sub, done
				if werr != nil {
					close(done)
					stopSub()
					writeConnEndErr(&writeMu, conn, envelope.CodeSlotOffline, "start remote stream failed")
					return
				}
				go func() {
					defer close(done)
					for {
						select {
						case r, ok := <-sub:
							if !ok {
								return
							}
							if writeConnRaw(&writeMu, conn, r) != nil {
								connCancel()
								return
							}
							if r.Type == RecordEnd {
								connCancel()
								_ = conn.Close()
								return
							}
						case <-connCtx.Done():
							return
						}
					}
				}()

			case "credit":
				if ctrl.RTTMs > 0 {
					var seq uint64
					p.laneMu.Lock()
					if p.pacer != nil {
						seq = p.pacer.TakePiggyback()
					}
					p.laneMu.Unlock()
					_ = writeProxyRemoteInput(p, lane, RecordControl, ControlMessage{Op: "credit", Seq: seq, RTTMs: ctrl.RTTMs})
				}

			case "shot":
				if err := handleProxyRemoteShot(p, connCtx, lane, ctrl.Fresh, &writeMu, conn); err != nil {
					ae := envelope.As(err)
					writeConnEndErr(&writeMu, conn, ae.Code, ae.Message)
					return
				}

			default:
				writeConnAckErr(&writeMu, conn, envelope.CodeServiceNotAllowed, "unknown control op "+ctrl.Op)
			}

		case RecordAck:
			// Managed centrally by RemoteProxy.pacer (<= 4/s).

		case RecordInput:
			var in InputMessage
			if DecodeJSONRecord(rec.Body, &in) != nil {
				writeConnAckErr(&writeMu, conn, envelope.CodeInvalidInput, "malformed input record")
				continue
			}
			hadInput = true
			if queue.push(connCtx, proxyItem{kind: proxyItemInput, origID: in.ID, in: in, lane: lane}) != nil {
				return
			}

		default:
			writeConnAckErr(&writeMu, conn, envelope.CodeServiceNotAllowed, "unsupported record type")
		}
	}
}

func handleProxyRemoteShot(p *RemoteProxy, ctx context.Context, lane *tunnel.ScreenLane, fresh bool, writeMu *sync.Mutex, conn net.Conn) error {
	p.shotQueueMu.Lock()
	defer p.shotQueueMu.Unlock()

	frames := make(chan RawRecord, 32)
	done := make(chan AckMessage, 1)
	p.muxMu.Lock()
	p.nextReq++
	nonce := p.nextReq
	p.shotNonce, p.shotFrames, p.shotDone = nonce, frames, done
	p.muxMu.Unlock()
	defer func() {
		p.muxMu.Lock()
		if p.shotNonce == nonce {
			p.shotNonce, p.shotFrames, p.shotDone = 0, nil, nil
		}
		p.muxMu.Unlock()
	}()

	if err := writeProxyRemoteInput(p, lane, RecordControl, ControlMessage{Op: "shot", Fresh: fresh, Nonce: nonce}); err != nil {
		return envelope.New(envelope.CodeSlotOffline, "send remote shot request: %v", err)
	}
	for {
		select {
		case rec := <-frames:
			if err := writeConnRaw(writeMu, conn, rec); err != nil {
				return err
			}
		case ack := <-done:
			for {
				select {
				case rec := <-frames:
					if err := writeConnRaw(writeMu, conn, rec); err != nil {
						return err
					}
				default:
					if !ack.OK {
						code := ack.Code
						if code == "" {
							code = envelope.CodeInternal
						}
						return envelope.New(code, "%s", ack.Message)
					}
					return writeConnJSON(writeMu, conn, RecordEnd, EndMessage{Code: "ok"})
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
