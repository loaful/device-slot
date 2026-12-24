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
	Gate             *session.Gate
	Granted          func(tunnel.CapID) bool
	OnCallerReleased func(tunnel.TerminalNotice)
	AllowScreen      bool
	ScreenRights     string
	ScreenHandler    tunnel.ScreenHostHandler
}

// HostSession serves cap/info, cap/ios, and cap/screen RPC streams over a
// Layer 2 tunnel.LeaseLink through a default-deny session.Dispatcher.
type HostSession struct {
	backend          Backend
	session          tunnel.LeaseLink
	gate             *session.Gate
	dispatch         *session.Dispatcher
	onCallerReleased func(tunnel.TerminalNotice)

	allowScreen   bool
	screenRights  string
	screenHandler tunnel.ScreenHostHandler
	screen        tunnel.ScreenTracker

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

// ServeHostSession starts serving cap/info, cap/ios, and cap/screen streams on transport.
func ServeHostSession(backend Backend, transport tunnel.LeaseLink, opts HostSessionOptions) *HostSession {
	ctx, cancel := context.WithCancel(context.Background())
	dataCtx, dataCancel := context.WithCancel(ctx)
	hs := &HostSession{
		backend:          backend,
		session:          transport,
		onCallerReleased: opts.OnCallerReleased,
		allowScreen:      opts.AllowScreen,
		screenRights:     opts.ScreenRights,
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
			hs.screen.End(0)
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
		transport.SetScreenStats(hs.screen.Stats)
		released := func(n tunnel.TerminalNotice) bool {
			return n.Op == tunnel.CtlTypeCallerReleased && n.LeaseID == backend.LeaseID() && n.Fence == backend.Fence()
		}
		// Admission ends before the Caller learns that its release arrived.
		transport.SetTerminalSyncHook(func(n tunnel.TerminalNotice) {
			if released(n) {
				hs.EndAdmission()
			}
		})
		transport.OnTerminal(func(n tunnel.TerminalNotice) {
			if released(n) && hs.callerReleased.CompareAndSwap(false, true) && hs.onCallerReleased != nil {
				hs.onCallerReleased(n)
			}
		})
	}

	hs.dispatch = session.NewDispatcher(hs.gate, opts.Granted, tunnel.DirCallerToHost)
	for _, c := range []tunnel.CapID{tunnel.CapInfo, tunnel.CapIOS, tunnel.CapScreen} {
		_ = hs.dispatch.Handle(c, hs.handleStream)
	}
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
		h.screen.End(0)
		h.cancel()
		if h.session != nil {
			_ = h.session.Close()
		}
		h.dataWG.Wait()
		h.wg.Wait()
	})
	return nil
}

func (h *HostSession) handleStream(ctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
	if h.admissionEnded.Load() {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeLeaseExpired, "admission ended")))
		return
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
		h.handleOpenScreen(ctx, st, req)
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

// handleOpenScreen turns the stream of the request into the screen's lane.
func (h *HostSession) handleOpenScreen(ctx context.Context, st tunnel.Stream, req Request) {
	if !h.allowScreen || h.screenHandler == nil {
		_ = writeJSONFrame(st, encodeErrorResponse(envelope.New(envelope.CodeServiceNotAllowed, "screen capability is not granted for this lease")))
		return
	}
	if err := h.backend.CheckActive(); err != nil {
		_ = writeJSONFrame(st, encodeErrorResponse(err))
		return
	}
	if err := writeJSONFrame(st, Response{OK: true, ScreenRights: h.screenRights}); err != nil {
		return
	}
	_ = h.screen.Serve(ctx, &tunnel.ScreenLane{
		Control: st, Link: h.session, Rights: h.screenRights,
		Asked: tunnel.ScreenOpenRequest{MaxSize: req.MaxSize, MaxFPS: req.MaxFPS, VideoBitRate: req.VideoBitRate},
	}, h.screenHandler)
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
