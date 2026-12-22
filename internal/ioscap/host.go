package ioscap

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Backend is the host-side iOS device implementation supplied by
// internal/ioshost. Keeping this interface in internal/ioscap guarantees
// internal/ioscap never imports internal/ios or os/exec (AST-enforced).
type Backend interface {
	LeaseID() string
	Fence() uint64
	CheckActive() error
	Done() <-chan struct{}
	StagingDir() string

	Info(ctx context.Context) (DeviceInfo, error)
	Apps(ctx context.Context) ([]AppInfo, error)
	Install(ctx context.Context, stagedAppPath string) error
	Uninstall(ctx context.Context, bundleID string) error
	Launch(ctx context.Context, req Request, consoleOut io.Writer) (int, error)
	Terminate(ctx context.Context, bundleID string) error
	Logs(ctx context.Context, req Request, out io.Writer) error
	Screenshot(ctx context.Context) ([]byte, error)
	Pull(ctx context.Context, bundleID, relPath string, out io.Writer) (int64, error)
	Push(ctx context.Context, bundleID, relPath string, src io.Reader, maxBytes int64) (int64, error)
}

// HostSessionOptions configures ServeHostSession.
type HostSessionOptions struct {
	Gate                 *session.Gate
	Granted              func(tunnel.CapID) bool
	RequireCommit        bool
	OnCallerReleased     func(tunnel.TerminalNotice)
	AllowScreen          bool
	ScreenRights         string
	RelayScreen          *tunnel.RelayScreenAttacher
	RelayScreenMaxFrames uint64
	RelayScreenMaxBytes  uint64
	ScreenBudget         *tunnel.ScreenBudget
	ScreenHandler        tunnel.ScreenHostHandler
	Now                  func() time.Time
}

// HostSession serves cap/info, cap/ios, and cap/screen RPC streams over a
// Layer 2 tunnel.LeaseLink through a default-deny session.Dispatcher.
type HostSession struct {
	backend          Backend
	session          tunnel.LeaseLink
	gate             *session.Gate
	dispatch         *session.Dispatcher
	requireCommit    bool
	onCallerReleased func(tunnel.TerminalNotice)
	nowFn            func() time.Time

	allowScreen   bool
	screenRights  string
	relayScreen   *tunnel.RelayScreenAttacher
	screenBudget  *tunnel.ScreenBudget
	screenHandler tunnel.ScreenHostHandler

	screenMu           sync.Mutex
	screenGen          uint32
	screenSessions     uint64
	activeScreenLane   *tunnel.ScreenLane
	activeScreenCancel context.CancelFunc
	activeScreenDone   chan struct{}

	ctx        context.Context
	cancel     context.CancelFunc
	dataCtx    context.Context
	dataCancel context.CancelFunc

	admissionEnded atomic.Bool
	callerReleased atomic.Bool
	closeOnce      sync.Once
	dataWG         sync.WaitGroup
	wg             sync.WaitGroup
}

// NewLeaseScreenBudget returns the per-lease relay screen budget (200,000
// frames and 1 GiB by default, v1.0.0 spec §6).
func NewLeaseScreenBudget(maxFrames, maxBytes uint64) *tunnel.ScreenBudget {
	if maxFrames == 0 && maxBytes == 0 {
		return tunnel.NewScreenBudget(tunnel.DefaultRelayScreenMaxFrames, tunnel.DefaultRelayScreenMaxBytes)
	}
	return tunnel.NewScreenBudget(maxFrames, maxBytes)
}

// ServeHostSession starts serving cap/info, cap/ios, and cap/screen streams on transport.
func ServeHostSession(backend Backend, transport tunnel.LeaseLink, opts HostSessionOptions) *HostSession {
	ctx, cancel := context.WithCancel(context.Background())
	dataCtx, dataCancel := context.WithCancel(ctx)
	budget := opts.ScreenBudget
	if budget == nil {
		budget = NewLeaseScreenBudget(opts.RelayScreenMaxFrames, opts.RelayScreenMaxBytes)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	hs := &HostSession{
		backend:          backend,
		session:          transport,
		requireCommit:    opts.RequireCommit,
		onCallerReleased: opts.OnCallerReleased,
		nowFn:            nowFn,
		allowScreen:      opts.AllowScreen,
		screenRights:     opts.ScreenRights,
		relayScreen:      opts.RelayScreen,
		screenBudget:     budget,
		screenHandler:    opts.ScreenHandler,
		ctx:              ctx,
		cancel:           cancel,
		dataCtx:          dataCtx,
		dataCancel:       dataCancel,
	}
	hs.gate = opts.Gate
	if hs.gate == nil {
		hs.gate = session.NewGate(backend.CheckActive)
		if transport != nil {
			_ = hs.gate.AttachCarrier(func() { _ = transport.CloseDataLane() })
		}
	}
	if err := hs.gate.RegisterSink(session.Sink{
		Name: "ioscap",
		Abort: func(envelope.Code) error {
			hs.admissionEnded.Store(true)
			hs.dataCancel()
			hs.abortActiveScreen()
			if hs.session != nil {
				_ = hs.session.CloseDataLane()
			}
			hs.dataWG.Wait()
			return nil
		},
	}); err != nil {
		hs.admissionEnded.Store(true)
		hs.dataCancel()
		if transport != nil {
			_ = transport.CloseDataLane()
		}
	}

	if transport != nil {
		transport.SetScreenStats(func() (uint64, uint64, uint64, uint64, uint64, bool) {
			hs.screenMu.Lock()
			sessions := hs.screenSessions
			hs.screenMu.Unlock()
			var usedF, usedB uint64
			var exhausted bool
			if hs.screenBudget != nil {
				usedF, usedB, exhausted = hs.screenBudget.Used()
			}
			return sessions, usedF, 0, usedB, 0, exhausted
		})
		transport.SetTerminalSyncHook(func(notice tunnel.TerminalNotice) {
			if notice.Op != tunnel.CtlTypeCallerReleased {
				return
			}
			if notice.LeaseID != backend.LeaseID() || notice.Fence != backend.Fence() {
				return
			}
			hs.EndAdmission()
		})
		transport.SetHandlers(
			func(notice tunnel.TerminalNotice) {
				if notice.Op != tunnel.CtlTypeCallerReleased {
					return
				}
				if notice.LeaseID != backend.LeaseID() || notice.Fence != backend.Fence() {
					return
				}
				hs.EndAdmission()
				if hs.callerReleased.CompareAndSwap(false, true) && hs.onCallerReleased != nil {
					hs.onCallerReleased(notice)
				}
			},
			nil,
			nil,
			nil,
		)
	}

	hs.dispatch = session.NewDispatcher(hs.gate, opts.Granted, tunnel.DirCallerToHost)
	_ = hs.dispatch.Handle(tunnel.CapInfo, func(sctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
		hs.handleStream(sctx, hdr, st)
	})
	_ = hs.dispatch.Handle(tunnel.CapIOS, func(sctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
		hs.handleStream(sctx, hdr, st)
	})
	_ = hs.dispatch.Handle(tunnel.CapScreen, func(sctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
		hs.handleStream(sctx, hdr, st)
	})
	hs.dispatch.SetRefuse(func(_ tunnel.StreamHeader, st tunnel.Stream, reason error) {
		_ = st.SetDeadline(time.Now().Add(2 * time.Second))
		_ = writeJSONFrame(st, encodeErrorResponse(reason))
	})

	hs.wg.Add(1)
	go func() {
		defer hs.wg.Done()
		select {
		case <-hs.ctx.Done():
		case <-backend.Done():
			hs.dataCancel()
		}
	}()

	hs.dataWG.Add(1)
	go func() {
		defer hs.dataWG.Done()
		if transport == nil {
			return
		}
		hs.dispatch.Serve(hs.dataCtx, transport)
	}()
	return hs
}

// ScreenBudget returns the per-lease screen budget tracker.
func (h *HostSession) ScreenBudget() *tunnel.ScreenBudget {
	if h == nil {
		return nil
	}
	return h.screenBudget
}

func (h *HostSession) carrierLostFor(st tunnel.Stream) func() {
	es, ok := st.(interface{ Epoch() uint64 })
	if !ok {
		return h.declareCarrierLost
	}
	epoch := es.Epoch()
	return func() {
		if t, ok := h.session.(interface{ DeclareCarrierLostAt(uint64) }); ok {
			t.DeclareCarrierLostAt(epoch)
			return
		}
		h.declareCarrierLost()
	}
}

func (h *HostSession) declareCarrierLost() {
	switch t := h.session.(type) {
	case interface{ DeclareCarrierLost() }:
		t.DeclareCarrierLost()
	case interface{ DeclareLivenessLost() }:
		t.DeclareLivenessLost()
	}
}

func (h *HostSession) noteScreenSent(gen uint32, seq uint64) {
	if t, ok := h.session.(interface{ SendScreenTx(uint32, uint64) }); ok {
		t.SendScreenTx(gen, seq)
	}
}

// EndAdmission stops admitting new cap/ios streams immediately.
func (h *HostSession) EndAdmission() {
	if h == nil {
		return
	}
	h.admissionEnded.Store(true)
	h.gate.SealAdmission()
}

// Close tears down the session and joins all goroutines.
func (h *HostSession) Close() error {
	if h == nil {
		return nil
	}
	h.closeOnce.Do(func() {
		h.EndAdmission()
		h.dataCancel()
		h.abortActiveScreen()
		h.cancel()
		if h.session != nil {
			_ = h.session.Close()
		}
		h.dataWG.Wait()
		h.wg.Wait()
	})
	return nil
}

func (h *HostSession) abortActiveScreen() {
	h.screenMu.Lock()
	cancel := h.activeScreenCancel
	lane := h.activeScreenLane
	h.screenMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if lane != nil {
		_ = lane.Close()
	}
}

func (h *HostSession) handleStream(ctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
	if h.admissionEnded.Load() {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeLeaseExpired, "admission ended")))
		return
	}
	if h.requireCommit && h.session != nil {
		if _, _, committed := h.session.Committed(); !committed {
			_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "session path not committed")))
			return
		}
	}
	if err := h.gate.CheckActive(); err != nil {
		_ = writeJSONFrame(st, encodeErrorResponse(err))
		return
	}

	var req Request
	_ = st.SetDeadline(time.Now().Add(15 * time.Second))
	if err := readJSONFrame(st, &req); err != nil {
		_ = writeJSONFrame(st, encodeErrorResponse(err))
		return
	}
	_ = st.SetDeadline(time.Time{})

	// cap/info strictly permits OpInfo only; cap/screen strictly permits
	// OpOpenScreen only; every other verb requires cap/ios.
	if hdr.Cap == tunnel.CapInfo && req.Op != OpInfo {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "op %q requires cap/ios", req.Op)))
		return
	}
	if hdr.Cap == tunnel.CapScreen {
		if req.Op != OpOpenScreen {
			_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "op %q is not allowed on cap/screen", req.Op)))
			return
		}
		h.handleOpenScreen(st, req)
		return
	}
	if req.Op == OpOpenScreen {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeGuardRefused, "op %q requires cap/screen", req.Op)))
		return
	}

	switch req.Op {
	case OpInfo:
		info, err := h.backend.Info(ctx)
		if err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true, Info: &info})

	case OpApps:
		apps, err := h.backend.Apps(ctx)
		if err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true, Apps: apps})

	case OpInstall:
		cr := &chunkedReader{r: st, maxBytes: MaxInstallArchiveBytes}
		staged, err := StageInstallArchive(h.backend.StagingDir(), req.ArchiveFormat, cr, MaxInstallArchiveBytes)
		if err != nil {
			drainChunkedReader(cr)
			_ = writeJSONFrame(st, encodeStagingError(err))
			return
		}
		defer staged.Cleanup()
		if err := h.gate.CheckActive(); err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		if err := h.backend.Install(ctx, staged.AppPath); err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true})

	case OpUninstall:
		if err := ValidateBundleID(req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if err := h.backend.Uninstall(ctx, req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true})

	case OpLaunch:
		if err := ValidateBundleID(req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if err := ValidateEnv(req.Env); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if req.Console {
			if err := writeJSONFrame(st, Response{OK: true, Streaming: true}); err != nil {
				return
			}
			cw := &chunkedWriter{w: st}
			_, lerr := h.backend.Launch(ctx, req, cw)
			_ = cw.WriteEOF()
			if lerr != nil {
				_ = writeJSONFrame(st, encodeBackendError(req.Op, lerr))
			} else {
				_ = writeJSONFrame(st, Response{OK: true, Bytes: cw.written})
			}
			return
		}
		pid, err := h.backend.Launch(ctx, req, nil)
		if err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true, PID: pid})

	case OpTerminate:
		if err := ValidateBundleID(req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if err := h.backend.Terminate(ctx, req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true})

	case OpLogs:
		if err := ValidateBundleID(req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if err := writeJSONFrame(st, Response{OK: true, Streaming: true}); err != nil {
			return
		}
		cw := &chunkedWriter{w: st}
		lerr := h.backend.Logs(ctx, req, cw)
		_ = cw.WriteEOF()
		if lerr != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, lerr))
		} else {
			_ = writeJSONFrame(st, Response{OK: true, Bytes: cw.written})
		}

	case OpScreenshot:
		pngBytes, err := h.backend.Screenshot(ctx)
		if err != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, err))
			return
		}
		if int64(len(pngBytes)) > MaxScreenshotBytes {
			_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeInvalidInput, "screenshot exceeds %d byte cap", MaxScreenshotBytes)))
			return
		}
		if err := writeJSONFrame(st, Response{
			OK:        true,
			Bytes:     int64(len(pngBytes)),
			MediaType: "image/png",
			Streaming: true,
		}); err != nil {
			return
		}
		cw := &chunkedWriter{w: st}
		_, werr := cw.Write(pngBytes)
		_ = cw.WriteEOF()
		if werr != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, werr))
		} else {
			_ = writeJSONFrame(st, Response{OK: true, Bytes: int64(len(pngBytes)), MediaType: "image/png"})
		}

	case OpPull:
		if err := ValidateBundleID(req.BundleID); err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		cleanRel, err := ValidateRelPath(req.Path)
		if err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		if err := writeJSONFrame(st, Response{OK: true, Streaming: true}); err != nil {
			return
		}
		cw := &chunkedWriter{w: st}
		lw := &limitedWriter{w: cw, maxBytes: MaxPullFileBytes}
		n, perr := h.backend.Pull(ctx, req.BundleID, cleanRel, lw)
		if perr == nil && lw.exceeded {
			perr = envelope.New(envelope.CodeInvalidInput, "pulled file exceeds %d byte cap", MaxPullFileBytes)
		}
		_ = cw.WriteEOF()
		if perr != nil {
			_ = writeJSONFrame(st, encodeBackendError(req.Op, perr))
		} else {
			_ = writeJSONFrame(st, Response{OK: true, Bytes: n})
		}

	case OpPush:
		if err := ValidateBundleID(req.BundleID); err != nil {
			drainChunkedReader(&chunkedReader{r: st, maxBytes: MaxPushFileBytes})
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		cleanRel, err := ValidateRelPath(req.Path)
		if err != nil {
			drainChunkedReader(&chunkedReader{r: st, maxBytes: MaxPushFileBytes})
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			return
		}
		cr := &chunkedReader{r: st, maxBytes: MaxPushFileBytes}
		n, perr := h.backend.Push(ctx, req.BundleID, cleanRel, cr, MaxPushFileBytes)
		if perr != nil {
			drainChunkedReader(cr)
			_ = writeJSONFrame(st, encodeBackendError(req.Op, perr))
			return
		}
		_ = writeJSONFrame(st, Response{OK: true, Bytes: n})

	default:
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeInvalidInput, "unknown cap/ios op %q", req.Op)))
	}
}

func errScreenCarrierGone() error {
	return envelope.New(envelope.CodeSlotOffline, "the carrier of this screen open was replaced or lost").WithRetryable(true)
}

func (h *HostSession) handleOpenScreen(st tunnel.Stream, req Request) {
	if !h.allowScreen || h.screenHandler == nil {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeServiceNotAllowed, "screen capability is not granted for this lease")))
		return
	}
	if err := h.backend.CheckActive(); err != nil {
		_ = writeJSONFrame(st, encodeErrorResponse(err))
		return
	}

	// Claimed before the current attachment is touched: an open that arrives
	// late on a replaced carrier must not end the attachment of the carrier
	// that serves now.
	releaseWork, held := session.HoldStreamWork(st)
	if !held {
		_ = writeJSONFrame(st, encodeErrorResponse(errScreenCarrierGone()))
		return
	}
	handed := false // clearSlot releases it from then on
	defer func() {
		if !handed {
			releaseWork()
		}
	}()
	// The wait below ends with the lease or with that carrier.
	waitCtx, stopWait := context.WithCancel(h.dataCtx)
	defer stopWait()
	carrierCtx := session.StreamContext(st)
	if carrierCtx != nil {
		defer context.AfterFunc(carrierCtx, stopWait)()
	}

	screenMux := h.session.ScreenMux()
	isDirect := screenMux != nil
	sessionPath := tunnel.PathRelay
	if h.session != nil {
		sessionPath = h.session.Path()
	}

	var (
		gen         uint32
		laneCtx     context.Context
		laneCancel  context.CancelFunc
		laneDone    chan struct{}
		releaseLane func()
	)
	for {
		h.screenMu.Lock()
		if h.activeScreenDone != nil {
			prevCancel, prevLane, prevDone := h.activeScreenCancel, h.activeScreenLane, h.activeScreenDone
			h.screenMu.Unlock()
			if prevCancel != nil {
				prevCancel()
			}
			if prevLane != nil {
				_ = prevLane.Close()
			}
			select {
			case <-prevDone:
				continue
			case <-waitCtx.Done():
				if h.dataCtx.Err() == nil {
					_ = writeJSONFrame(st, encodeErrorResponse(errScreenCarrierGone()))
					return
				}
				_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodePreempted, "lease closed during screen reopen")))
				return
			}
		}
		if h.admissionEnded.Load() || h.dataCtx.Err() != nil {
			h.screenMu.Unlock()
			_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodePreempted, "lease data lane is closed")))
			return
		}
		if !isDirect {
			if h.relayScreen == nil {
				h.screenMu.Unlock()
				_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeInternal, "relay screen dialer not configured")))
				return
			}
			if err := h.screenBudget.AdmitTX(tunnel.MinRelayHandshakeFrames, tunnel.MinRelayHandshakeBytes); err != nil {
				h.screenMu.Unlock()
				_ = writeJSONFrame(st, encodeErrorResponse(err))
				return
			}
		}
		lanePermit, perr := h.gate.Acquire()
		if perr != nil {
			h.screenMu.Unlock()
			_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodePreempted, "lease data lane is closed")))
			return
		}
		h.screenGen++
		gen = h.screenGen
		laneCtx, laneCancel = context.WithCancel(h.dataCtx)
		if carrierCtx != nil {
			stopCarrierWatch := context.AfterFunc(carrierCtx, laneCancel)
			release := releaseWork
			releaseWork = func() {
				stopCarrierWatch()
				release()
			}
		}
		handed = true
		laneDone = make(chan struct{})
		h.activeScreenCancel, h.activeScreenDone = laneCancel, laneDone
		h.dataWG.Add(1)
		h.screenMu.Unlock()
		releaseLane = lanePermit.Release
		break
	}

	clearSlot := func() {
		h.screenMu.Lock()
		if h.activeScreenDone == laneDone {
			h.activeScreenDone = nil
			h.activeScreenCancel = nil
			h.activeScreenLane = nil
		}
		h.screenMu.Unlock()
		laneCancel()
		close(laneDone)
		releaseLane()
		h.dataWG.Done()
		releaseWork()
	}

	var (
		mode       string
		channel    string
		waitDirect func(ctx context.Context) (video, input tunnel.ScreenConn, err error)
		cancelPrep func()
		relayInput tunnel.ScreenConn
	)
	if isDirect {
		mode = tunnel.ScreenModeDirect
		waitDirect, cancelPrep = screenMux.PrepareScreenAccept(gen)
	} else {
		mode = tunnel.ScreenModeRelay
		channel = h.relayScreen.Channel(gen)
		ctlIn, err := h.session.OpenCtlScreenConn(gen)
		if err != nil {
			_ = writeJSONFrame(st, encodeErrorResponse(err))
			clearSlot()
			return
		}
		relayInput = ctlIn
		cancelPrep = func() { _ = ctlIn.Close() }
	}

	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeJSONFrame(st, Response{
		OK:            true,
		ScreenMode:    mode,
		ScreenChannel: channel,
		ScreenGen:     gen,
		ScreenRights:  h.screenRights,
	}); err != nil {
		if cancelPrep != nil {
			cancelPrep()
		}
		clearSlot()
		return
	}
	_ = st.SetDeadline(time.Time{})

	go func() {
		defer clearSlot()
		dialCtx, dialCancel := context.WithTimeout(laneCtx, tunnel.DefaultRelayDialTimeout)
		var (
			videoConn tunnel.ScreenConn
			inputConn tunnel.ScreenConn
			err       error
		)
		if isDirect {
			videoConn, inputConn, err = waitDirect(dialCtx)
		} else {
			enc, derr := h.relayScreen.DialVideo(dialCtx, gen)
			if derr == nil {
				hsF, hsB := enc.HandshakeWireStats()
				if berr := tunnel.ReconcileScreenHandshake(h.screenBudget, hsF, hsB); berr != nil {
					_ = enc.Close()
					err = berr
				} else {
					videoConn = enc
					inputConn = relayInput
				}
			} else {
				err = derr
			}
		}
		dialCancel()
		if err != nil {
			if cancelPrep != nil {
				cancelPrep()
			}
			return
		}

		lane := &tunnel.ScreenLane{
			Video:        videoConn,
			Input:        inputConn,
			Mode:         mode,
			Path:         sessionPath,
			Channel:      channel,
			Gen:          gen,
			Rights:       h.screenRights,
			MaxSize:      req.MaxSize,
			MaxFPS:       req.MaxFPS,
			VideoBitRate: req.VideoBitRate,
			OnStalled:    h.carrierLostFor(st),
		}
		lane.OnSent = func(seq uint64) { h.noteScreenSent(gen, seq) }
		h.screenMu.Lock()
		h.activeScreenLane = lane
		h.screenSessions++
		h.screenMu.Unlock()

		_ = h.screenHandler(laneCtx, lane, h.screenBudget)
		_ = lane.Close()
	}()
}

// encodeBackendError maps every host-side backend error onto a closed,
// locally authored message so raw iOS UDIDs, host filesystem paths, or raw
// xcrun/OS diagnostics can never cross the remote RPC boundary to the Caller.
func encodeBackendError(op string, err error) Response {
	ae := envelope.As(err)
	switch ae.Code {
	case envelope.CodePreempted:
		return Response{OK: false, Code: ae.Code, Message: "access revoked"}
	case envelope.CodeLeaseExpired:
		return Response{OK: false, Code: ae.Code, Message: "lease expired"}
	case envelope.CodeFenceMismatch:
		return Response{OK: false, Code: ae.Code, Message: "fence mismatch"}
	case envelope.CodeSlotOffline:
		return Response{OK: false, Code: ae.Code, Message: "iOS target unavailable"}
	case envelope.CodeCapabilityUnsupported:
		if op == OpLogs {
			return Response{OK: false, Code: ae.Code, Message: "iOS OS syslog streaming is supported on simulators only"}
		}
		return Response{OK: false, Code: ae.Code, Message: "operation unsupported on this iOS target"}
	case envelope.CodeGuardRefused:
		return Response{OK: false, Code: ae.Code, Message: "operation refused by iOS host policy"}
	case envelope.CodeNotFound:
		return Response{OK: false, Code: ae.Code, Message: "requested iOS resource not found"}
	case envelope.CodeInvalidInput:
		return Response{OK: false, Code: ae.Code, Message: "invalid input for iOS host operation"}
	default:
		if ae.Retryable {
			return Response{OK: false, Code: envelope.CodeInternal, Message: "iOS host operation timed out"}
		}
		return Response{OK: false, Code: envelope.CodeInternal, Message: "iOS host operation failed"}
	}
}

// encodeStagingError scrubs internal OS/host-path errors from archive staging
// while keeping caller-input validation messages intact.
func encodeStagingError(err error) Response {
	ae := envelope.As(err)
	if ae.Code == envelope.CodeInvalidInput {
		return Response{OK: false, Code: ae.Code, Message: ae.Message}
	}
	return Response{OK: false, Code: envelope.CodeInternal, Message: "iOS install staging failed"}
}
