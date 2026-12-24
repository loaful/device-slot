package adbcap

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	maxRPCHeaderBytes       = 64 * 1024
	reverseReconcileTimeout = 5 * time.Second
)

type rpcRequest struct {
	Op           string `json:"op"`
	LeaseID      string `json:"lease_id,omitempty"`
	Fence        uint64 `json:"fence"`
	Service      string `json:"service,omitempty"`
	DevicePort   uint16 `json:"device_port,omitempty"`
	PID          int    `json:"pid,omitempty"`
	Cause        string `json:"cause,omitempty"`
	Reason       string `json:"reason,omitempty"`
	MaxSize      int    `json:"max_size,omitempty"`
	MaxFPS       int    `json:"max_fps,omitempty"`
	VideoBitRate int    `json:"video_bit_rate,omitempty"`

	RelayMaxFPS       int `json:"relay_max_fps,omitempty"`
	RelayVideoBitRate int `json:"relay_video_bit_rate,omitempty"`
}

type rpcResponse struct {
	OK           bool                       `json:"ok"`
	Code         envelope.Code              `json:"code,omitempty"`
	Message      string                     `json:"message,omitempty"`
	Service      string                     `json:"service,omitempty"`
	Reason       string                     `json:"reason,omitempty"`
	Features     []string                   `json:"features,omitempty"`
	DeviceInfo   *adbbridge.DeviceInfo      `json:"device_info,omitempty"`
	Ports        []uint16                   `json:"ports,omitempty"`
	Targets      []adbbridge.DevToolsTarget `json:"targets,omitempty"`
	Allowed      bool                       `json:"allowed,omitempty"`
	ScreenRights string                     `json:"screen_rights,omitempty"`

	// What open_screen asked for the relay, from a Host that knows it.
	RelayMaxFPS       int `json:"relay_max_fps,omitempty"`
	RelayVideoBitRate int `json:"relay_video_bit_rate,omitempty"`
}

// HostSessionOptions configures ServeHostSession.
type HostSessionOptions struct {
	// Gate is the lease's Layer 2 delivery gate. HostSession registers its
	// device sink on it and takes a writer permit for every device operation;
	// RevokeDataBarrier runs the gate's access barrier. Nil makes a private
	// gate over the bridge's CheckActive.
	Gate *session.Gate
	// Granted is the ticket's capability grant predicate (Ticket.Grants);
	// streams naming any other capability are refused before a handler
	// runs. Nil derives the grant from the bridge's profile and AllowScreen.
	Granted func(tunnel.CapID) bool

	// OnCallerReleased is invoked asynchronously outside HostSession's handler
	// WaitGroup when the authenticated caller sends a generation-matching
	// caller_released message, so invoking Revoke from the supervisor never
	// deadlocks joining a handler (v0.3.0 spec §5).
	OnCallerReleased func(tunnel.TerminalNotice)

	AllowScreen   bool
	ScreenRights  string
	ScreenHandler tunnel.ScreenHostHandler
}

func encodeRPCError(err error) rpcResponse {
	if sna, ok := adbproto.IsServiceNotAllowed(err); ok {
		return rpcResponse{
			OK:      false,
			Code:    envelope.CodeServiceNotAllowed,
			Message: sna.Error(),
			Service: sna.Service,
			Reason:  sna.Reason,
		}
	}
	ae := envelope.As(err)
	return rpcResponse{
		OK:      false,
		Code:    ae.Code,
		Message: ae.Message,
	}
}

func decodeRPCError(r rpcResponse) error {
	if r.OK {
		return nil
	}
	if r.Code == envelope.CodeServiceNotAllowed {
		return &adbproto.ServiceNotAllowedError{
			Service: r.Service,
			Reason:  r.Reason,
		}
	}
	code := r.Code
	if code == "" {
		code = envelope.CodeInternal
	}
	return envelope.New(code, "%s", r.Message)
}

func writeRPC(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeRPCFrame(w, raw)
}

func readRPC(r io.Reader, dst any) error {
	raw, err := readRPCFrame(r, maxRPCHeaderBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// HostSession serves one live HostBridge over a lease's transport.
// RevokeDataBarrier executes the data-plane revocation barrier (ending every
// stream, cancelling in-flight ADB handlers, running HostBridge.Revoke, and
// joining the handlers) and leaves the control stream open, so that
// session.Host can still say why before Close (spec §5.3).
type HostSession struct {
	bridge    *adbbridge.HostBridge
	transport tunnel.LeaseLink
	gate      *session.Gate
	dispatch  *session.Dispatcher

	ctx        context.Context
	cancel     context.CancelFunc
	dataCtx    context.Context
	dataCancel context.CancelFunc

	stateMu    sync.Mutex
	closed     bool
	dataClosed bool
	inBarrier  atomic.Bool
	closeOnce  sync.Once
	closeErr   error
	dataWG     sync.WaitGroup
	wg         sync.WaitGroup

	revMu       sync.Mutex
	portLocks   map[uint16]*sync.Mutex
	portCancels map[uint16]context.CancelFunc

	admissionEnded   atomic.Bool
	callerReleased   atomic.Bool
	onCallerReleased func(tunnel.TerminalNotice)

	allowScreen   bool
	screenRights  string
	screenHandler tunnel.ScreenHostHandler
	screen        tunnel.ScreenTracker
}

// ServeHostSession starts serving bridge over transport in background
// goroutines. Call Revoke or Close to tear down synchronously.
func ServeHostSession(bridge *adbbridge.HostBridge, transport tunnel.LeaseLink, opts HostSessionOptions) *HostSession {
	ctx, cancel := context.WithCancel(context.Background())
	dataCtx, dataCancel := context.WithCancel(ctx)
	hs := &HostSession{
		bridge:           bridge,
		transport:        transport,
		ctx:              ctx,
		cancel:           cancel,
		dataCtx:          dataCtx,
		dataCancel:       dataCancel,
		portLocks:        map[uint16]*sync.Mutex{},
		portCancels:      map[uint16]context.CancelFunc{},
		onCallerReleased: opts.OnCallerReleased,
		allowScreen:      opts.AllowScreen,
		screenRights:     opts.ScreenRights,
		screenHandler:    opts.ScreenHandler,
	}
	hs.gate = opts.Gate
	if hs.gate == nil {
		// Private gate (no lend worker).
		hs.gate = session.NewGate(bridge.CheckActive)
		_ = hs.gate.AttachCarrier(func() { _ = transport.CloseDataLane() })
	}
	if err := hs.gate.RegisterSink(session.Sink{Name: "adb", Quiesce: hs.quiesceForBarrier, Abort: hs.abortForBarrier}); err != nil {
		// Stop already passed the barrier snapshot: serve nothing.
		hs.admissionEnded.Store(true)
		_ = closeHostTransport(hs)
	}
	transport.SetScreenStats(hs.screen.Stats)
	released := func(n tunnel.TerminalNotice) bool {
		meta := hs.bridge.LeaseInfo()
		return n.Op == tunnel.CtlTypeCallerReleased && n.LeaseID == meta.LeaseID && n.Fence == meta.Fence
	}
	// Admission ends before the Caller learns that its release arrived
	// (G2-A2).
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
	granted := opts.Granted
	if granted == nil {
		// No ticket predicate (direct ServeHostSession use): grant what
		// a ticket for this bridge's policy would (tunnel.GrantedCaps).
		caps := tunnel.GrantedCaps(tunnel.PlatformAndroid, tunnel.Capabilities{Profile: tunnel.Profile(bridge.LeaseInfo().Profile), AllowScreen: opts.AllowScreen})
		granted = func(c tunnel.CapID) bool {
			for _, g := range caps {
				if g == c {
					return true
				}
			}
			return false
		}
	}
	hs.dispatch = session.NewDispatcher(hs.gate, granted, tunnel.DirCallerToHost)
	for _, c := range []tunnel.CapID{tunnel.CapInfo, tunnel.CapADB, tunnel.CapScreen} {
		_ = hs.dispatch.Handle(c, func(ctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
			handleHostStream(hs, ctx, hdr, st)
		})
	}
	hs.dispatch.SetRefuse(func(_ tunnel.StreamHeader, st tunnel.Stream, reason error) {
		refuseHostStream(hs, st, reason)
	})
	hs.wg.Add(1)
	go watchHostBridgeDone(hs)
	hs.dataWG.Go(func() { hs.dispatch.Serve(hs.dataCtx, transport) })
	return hs
}

// EndAdmission stops admitting any new caller device operations immediately
// (spec §5.3 step 1).
func (h *HostSession) EndAdmission() {
	if h == nil {
		return
	}
	h.admissionEnded.Store(true)
	h.gate.SealAdmission()
}

// RevokeDataBarrier runs the gate's access barrier (v0.9.0 spec §10.2): stop
// admission, end the screen lane, end every stream but the control stream,
// cancel in-flight data/reverse handlers, run HostBridge.Revoke, and join
// every handler and writer permit.
func (h *HostSession) RevokeDataBarrier(reason envelope.Code) error {
	if h == nil {
		return nil
	}
	h.EndAdmission()
	return h.gate.Revoke(reason)
}

// quiesceForBarrier halts any active screen lane WITHOUT taking any blocking
// lock, giving bounded time (~300 ms) for held touches/keys to flush
// synthetic UP/CANCEL before the device access is revoked.
func (h *HostSession) quiesceForBarrier() {
	h.admissionEnded.Store(true)
	h.inBarrier.Store(true)
	h.screen.End(300 * time.Millisecond)
}

// abortForBarrier cancels dataCtx (unblocking any in-flight open_screen),
// revokes the HostBridge, and joins all data/screen goroutines
// unconditionally.
func (h *HostSession) abortForBarrier(reason envelope.Code) error {
	closeHostDataLane(h)
	err := h.bridge.Revoke(reason)
	h.dataWG.Wait()
	return err
}

func lockHostPort(h *HostSession, port uint16) func() {
	h.revMu.Lock()
	mu, ok := h.portLocks[port]
	if !ok {
		mu = &sync.Mutex{}
		h.portLocks[port] = mu
	}
	h.revMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func setHostPortCancel(h *HostSession, port uint16, cancel context.CancelFunc) {
	h.revMu.Lock()
	if old := h.portCancels[port]; old != nil {
		old()
	}
	if cancel != nil {
		h.portCancels[port] = cancel
	} else {
		delete(h.portCancels, port)
	}
	h.revMu.Unlock()
}

func cancelAllHostPorts(h *HostSession) {
	h.revMu.Lock()
	for p, c := range h.portCancels {
		c()
		delete(h.portCancels, p)
	}
	h.revMu.Unlock()
}

func closeHostDataLane(h *HostSession) {
	h.stateMu.Lock()
	if h.dataClosed {
		h.stateMu.Unlock()
		return
	}
	h.dataClosed = true
	h.stateMu.Unlock()

	h.dataCancel()
	h.screen.End(0)
	cancelAllHostPorts(h)
	_ = h.transport.CloseDataLane()
}

func closeHostTransport(h *HostSession) error {
	h.closeOnce.Do(func() {
		h.stateMu.Lock()
		h.closed = true
		h.dataClosed = true
		h.stateMu.Unlock()
		h.dataCancel()
		h.cancel()
		h.screen.End(0)
		cancelAllHostPorts(h)
		h.closeErr = h.transport.Close()
	})
	return h.closeErr
}

func watchHostBridgeDone(h *HostSession) {
	defer h.wg.Done()
	select {
	case <-h.bridge.Done():
		if h.inBarrier.Load() {
			// The barrier is running: the control stream stays open to say why.
			closeHostDataLane(h)
		} else {
			_ = closeHostTransport(h)
		}
	case <-h.ctx.Done():
	}
}

// Revoke executes the full synchronous host barrier across BOTH the tunnel
// session and the underlying HostBridge, guaranteeing every reverse callback,
// tunnel stream handler, and transport goroutine has exited and device reverse
// cleanup has settled before returning (spec §4, S1-06).
func (h *HostSession) Revoke(reason envelope.Code) error {
	revErr := h.RevokeDataBarrier(reason)
	_ = closeHostTransport(h)
	h.dataWG.Wait()
	h.wg.Wait()
	return revErr
}

// Close closes the tunnel transport (both data and ctl lanes) and waits for
// every handler to exit.
func (h *HostSession) Close() error {
	err := closeHostTransport(h)
	h.dataWG.Wait()
	h.wg.Wait()
	return err
}

//go:noinline
func replyRPCErr(st tunnel.Stream, err error) {
	_ = writeRPC(st, encodeRPCError(err))
}

// refuseHostStream answers a stream the dispatcher refused with the error
// the Caller's operation would have met, reading its request but touching
// nothing on the device.
func refuseHostStream(h *HostSession, st tunnel.Stream, reason error) {
	_ = st.SetDeadline(time.Now().Add(2 * time.Second))
	var req rpcRequest
	if err := readRPC(st, &req); err != nil {
		return
	}
	switch {
	case h.admissionEnded.Load():
		reason = envelope.New(envelope.CodePreempted, "lease %s is ending; new operations are refused", h.bridge.LeaseInfo().LeaseID)
	case envelope.As(reason).Code == envelope.CodeGuardRefused && strings.Contains(req.Op, "reverse"):
		reason = envelope.New(envelope.CodeReverseUnsupported, "reverse is not granted on this lease")
	case envelope.As(reason).Code == envelope.CodeGuardRefused && req.Op == "open_screen":
		reason = &adbproto.ServiceNotAllowedError{Service: "open_screen", Reason: "screen capability is not granted for this lease"}
	}
	replyRPCErr(st, reason)
}

// handleHostStream serves one admitted stream: internal/session's dispatcher
// already checked the ticket grant for hdr.Cap and holds the gate's writer
// permit for this stream's lifetime. ctx ends with the lease's data plane.
func handleHostStream(h *HostSession, ctx context.Context, hdr tunnel.StreamHeader, st tunnel.Stream) {
	defer st.Close()
	var req rpcRequest
	if err := readRPC(st, &req); err != nil {
		return
	}
	if req.Fence != h.bridge.Fence() {
		replyRPCErr(st, envelope.New(envelope.CodeFenceMismatch, "presented fence %d does not match active fence %d", req.Fence, h.bridge.Fence()))
		return
	}
	if h.admissionEnded.Load() {
		replyRPCErr(st, envelope.New(envelope.CodePreempted, "lease %s is ending; new operations are refused", h.bridge.LeaseInfo().LeaseID))
		return
	}
	if want := opCap(req.Op, h.bridge.LeaseInfo().Profile); want != hdr.Cap {
		replyRPCErr(st, envelope.New(envelope.CodeGuardRefused, "operation %q is not served on capability %s", sanitizeOp(req.Op), hdr.Cap))
		return
	}
	switch req.Op {
	case "device_features":
		feats, err := h.bridge.DeviceFeatures(ctx)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Features: feats})

	case "device_info":
		info, err := h.bridge.DeviceInfo(ctx)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, DeviceInfo: &info})

	case "open_service":
		// The Caller sends nothing on this stream until the reply; if it
		// closes the stream first, its requester went away: cancel the open
		// so the service never reaches the device (v0.9.0 spec §11).
		pf := adbproto.StartPrefetch(st)
		defer pf.Stop()
		opCtx, cancelOp := context.WithCancel(ctx)
		defer cancelOp()
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-pf.Gone():
				cancelOp()
			case <-stopWatch:
			}
		}()
		devStream, err := h.bridge.OpenServiceWithFence(opCtx, req.Fence, req.Service)
		close(stopWatch)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		if err := writeRPC(st, rpcResponse{OK: true}); err != nil {
			_ = devStream.Close()
			return
		}
		pf.Detach()
		spliceStreams(ctx, prefetchedStream{Stream: st, pf: pf}, devStream)

	case "open_reverse":
		handleHostOpenReverse(h, ctx, st, req)

	case "close_reverse":
		handleHostCloseReverse(h, st, req)

	case "list_reverse":
		ports, err := h.bridge.ListReverse(ctx)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Ports: ports})

	case "list_devtools":
		targets, err := h.bridge.ListDevToolsTargets(ctx)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Targets: targets})

	case "auth_webview_pid":
		allowed, err := h.bridge.AuthorizeWebViewPID(ctx, req.PID)
		if err != nil {
			replyRPCErr(st, err)
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Allowed: allowed})

	case "open_screen":
		handleHostOpenScreen(h, ctx, st, req)

	default:
		replyRPCErr(st, envelope.New(envelope.CodeInvalidInput, "unknown tunnel op %q", req.Op))
	}
}

// handleHostOpenScreen turns st into the control stream of a screen lane and
// serves it until the screen or the lane ends.
func handleHostOpenScreen(h *HostSession, ctx context.Context, st tunnel.Stream, req rpcRequest) {
	if !h.allowScreen || h.screenHandler == nil {
		replyRPCErr(st, &adbproto.ServiceNotAllowedError{
			Service: "open_screen",
			Reason:  "screen capability is not granted for this lease",
		})
		return
	}
	if err := h.bridge.CheckActive(); err != nil {
		replyRPCErr(st, err)
		return
	}
	if min(req.MaxSize, req.MaxFPS, req.VideoBitRate, req.RelayMaxFPS, req.RelayVideoBitRate) < 0 {
		replyRPCErr(st, envelope.New(envelope.CodeInvalidInput, "screen encoder options must be non-negative"))
		return
	}
	if h.bridge.CleanupPending() {
		replyRPCErr(st, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", h.bridge.LeaseInfo().Serial))
		return
	}
	if err := writeRPC(st, rpcResponse{OK: true, ScreenRights: h.screenRights, RelayMaxFPS: req.RelayMaxFPS, RelayVideoBitRate: req.RelayVideoBitRate}); err != nil {
		return
	}
	_ = h.screen.Serve(ctx, &tunnel.ScreenLane{
		Control: st, Link: h.transport, Rights: h.screenRights,
		Asked: tunnel.ScreenOpenRequest{
			MaxSize: req.MaxSize, MaxFPS: req.MaxFPS, VideoBitRate: req.VideoBitRate,
			RelayMaxFPS: req.RelayMaxFPS, RelayVideoBitRate: req.RelayVideoBitRate,
		},
	}, h.screenHandler)
}

// handleOpenReverse executes a serialized, 2-step committed reverse registration:
//   - Watches st for early caller cancellation/EOF so in-flight device
//     registration cancels and reconciles immediately.
//   - After HostBridge.OpenReverseWithFence succeeds, writes {ok:true} and
//     waits for the caller's commit ACK on st. If the caller disconnected or
//     cancelled before committing, Host rolls back via CloseReverse BEFORE
//     releasing the per-port lock so no orphaned device mapping can survive
//     and any unconfirmed cleanup parks cleanup_pending (S1-01).
//
// handleHostOpenReverse runs the two-phase reverse open. ctx ends with the
// lease's data plane; the reverse port itself is lease-scoped (portCtx).
func handleHostOpenReverse(h *HostSession, ctx context.Context, st tunnel.Stream, req rpcRequest) {
	unlock := lockHostPort(h, req.DevicePort)
	defer unlock()

	rpcCtx, rpcCancel := context.WithCancel(ctx)
	defer rpcCancel()

	commitCh := make(chan bool, 1)
	go func() {
		var ack rpcResponse
		if err := readRPC(st, &ack); err != nil || !ack.OK {
			rpcCancel()
			commitCh <- false
			return
		}
		commitCh <- true
	}()

	portCtx, portCancel := context.WithCancel(h.dataCtx)
	err := h.bridge.OpenReverseWithFence(rpcCtx, req.Fence, req.DevicePort, func(devStream io.ReadWriteCloser) {
		handleHostReverseAccept(h, portCtx, req.DevicePort, devStream)
	})
	if err != nil {
		portCancel()
		_ = writeRPC(st, encodeRPCError(err))
		_ = st.Close()
		<-commitCh
		return
	}

	setHostPortCancel(h, req.DevicePort, portCancel)
	if werr := writeRPC(st, rpcResponse{OK: true}); werr != nil {
		_ = st.Close()
		<-commitCh
		setHostPortCancel(h, req.DevicePort, nil)
		_ = h.bridge.CloseReverse(context.Background(), req.DevicePort)
		return
	}

	var committed bool
	select {
	case committed = <-commitCh:
	case <-ctx.Done():
		_ = st.Close()
		committed = <-commitCh
	}
	if !committed {
		// Caller cancelled/disconnected before committing: roll back on the
		// device synchronously before releasing the per-port lock (S1-01).
		setHostPortCancel(h, req.DevicePort, nil)
		_ = h.bridge.CloseReverse(context.Background(), req.DevicePort)
		return
	}
	// Send final commit confirmation so the caller only reports success once
	// the host has recorded the commit (S1-01).
	_ = writeRPC(st, rpcResponse{OK: true})
}

func handleHostCloseReverse(h *HostSession, st tunnel.Stream, req rpcRequest) {
	unlock := lockHostPort(h, req.DevicePort)
	defer unlock()

	setHostPortCancel(h, req.DevicePort, nil)
	err := h.bridge.CloseReverse(h.dataCtx, req.DevicePort)
	if err == nil && h.bridge.CleanupPending() {
		err = envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", h.bridge.LeaseInfo().Serial)
	}
	if err != nil {
		_ = writeRPC(st, encodeRPCError(err))
		return
	}
	_ = writeRPC(st, rpcResponse{OK: true})
}

func handleHostReverseAccept(h *HostSession, portCtx context.Context, devicePort uint16, devStream io.ReadWriteCloser) {
	h.stateMu.Lock()
	if h.closed || h.dataClosed {
		h.stateMu.Unlock()
		_ = devStream.Close()
		return
	}
	h.dataWG.Add(1)
	h.stateMu.Unlock()
	defer h.dataWG.Done()
	defer devStream.Close()
	permit, perr := h.gate.Acquire()
	if perr != nil {
		return
	}
	defer permit.Release()

	if h.bridge.IsRevoked() {
		return
	}
	openCtx, cancel := context.WithTimeout(portCtx, 10*time.Second)
	st, err := session.OpenStream(openCtx, h.transport, route.Interactive, tunnel.DirHostToCaller, tunnel.CapADB)
	cancel()
	if err != nil {
		return
	}
	defer st.Close()

	stopAbort := context.AfterFunc(portCtx, func() {
		forceClose(st)
	})
	if err := writeRPC(st, rpcRequest{
		Op:         "reverse_accept",
		Fence:      h.bridge.Fence(),
		DevicePort: devicePort,
	}); err != nil {
		stopAbort()
		return
	}
	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil || !resp.OK {
		stopAbort()
		return
	}
	stopAbort()
	spliceStreams(portCtx, st, devStream)
}

type reverseRegistration struct {
	gen uint64
	cb  func(io.ReadWriteCloser)
}

// RemoteSession implements adbbridge.LeaseSession on the caller side by
// carrying every ADB bridge operation over an end-to-end encrypted tunnel.
type RemoteSession struct {
	metaMu      sync.RWMutex
	meta        adbbridge.LeaseMeta
	hostPub     ed25519.PublicKey
	callerPub   []byte
	grantDigest []byte
	transport   tunnel.LeaseLink

	ctx          context.Context
	cancel       context.CancelFunc
	acceptCtx    context.Context
	acceptCancel context.CancelFunc
	acceptExited chan struct{}
	done         chan struct{}
	closeOnce    sync.Once

	revMu      sync.RWMutex
	revSeq     atomic.Uint64
	reverseCbs map[uint16]reverseRegistration
	portLocks  map[uint16]*sync.Mutex
	wg         sync.WaitGroup

	termMu         sync.Mutex
	termNotice     *tunnel.TerminalNotice
	onOwnerRevoked func(tunnel.TerminalNotice)

	featuresMu     sync.Mutex
	featuresCached bool
	features       []string

	ticket *tunnel.Ticket
	nowFn  func() time.Time
	screen tunnel.ScreenTracker
}

// RemoteSessionOptions configures NewRemoteSession.
type RemoteSessionOptions struct {
	OnOwnerRevoked func(tunnel.TerminalNotice)
	Now            func() time.Time
}

// Ensure RemoteSession implements adbbridge.LeaseSession at compile time.
var _ adbbridge.LeaseSession = (*RemoteSession)(nil)

// NewRemoteSession builds a caller-side LeaseSession bound to ticket and transport.
func NewRemoteSession(ticket *tunnel.Ticket, transport tunnel.LeaseLink, opts RemoteSessionOptions) *RemoteSession {
	props := make(map[string]string, len(ticket.DeviceProps))
	for k, v := range ticket.DeviceProps {
		props[k] = v
	}
	tid := ticket.TransportID
	if tid == 0 {
		tid = 1
	}
	meta := adbbridge.LeaseMeta{
		LeaseID:          ticket.LeaseID,
		Slot:             ticket.Slot,
		Serial:           ticket.Serial,
		Fence:            ticket.Fence,
		Profile:          adbproto.Profile(ticket.Capabilities.Profile),
		ExpiresAt:        time.Unix(ticket.ExpiresAtUnix, 0).UTC(),
		TransportID:      tid,
		DeviceProps:      props,
		EnrolledPackages: append([]string(nil), ticket.Capabilities.EnrolledPackages...),
	}
	ctx, cancel := context.WithCancel(context.Background())
	acceptCtx, acceptCancel := context.WithCancel(context.Background())
	rs := &RemoteSession{
		meta:           meta,
		hostPub:        append(ed25519.PublicKey(nil), ticket.HostPubKey...),
		callerPub:      append([]byte(nil), ticket.CallerPubKey...),
		grantDigest:    append([]byte(nil), ticket.GrantDigest...),
		transport:      transport,
		ctx:            ctx,
		cancel:         cancel,
		acceptCtx:      acceptCtx,
		acceptCancel:   acceptCancel,
		acceptExited:   make(chan struct{}),
		done:           make(chan struct{}),
		reverseCbs:     map[uint16]reverseRegistration{},
		portLocks:      map[uint16]*sync.Mutex{},
		onOwnerRevoked: opts.OnOwnerRevoked,
		ticket:         ticket,
		nowFn:          opts.Now,
	}
	transport.SetScreenStats(rs.screen.Stats)
	transport.OnTerminal(func(notice tunnel.TerminalNotice) {
		if notice.Op != tunnel.CtlTypeOwnerRevoked || notice.LeaseID != rs.meta.LeaseID || notice.Fence != rs.meta.Fence {
			return
		}
		rs.termMu.Lock()
		first := rs.termNotice == nil
		if first {
			rs.termNotice = &notice
		}
		cb := rs.onOwnerRevoked
		rs.termMu.Unlock()
		if first && cb != nil {
			cb(notice)
		}
	})
	rs.wg.Add(2)
	go watchRemoteTransportDone(rs)
	go acceptRemoteReverseLoop(rs)
	return rs
}

// tunnel.TerminalNotice returns the first authenticated, generation-bound owner_revoked
// notice received from the host over the ctl lane, if any.
func (r *RemoteSession) TerminalNotice() (tunnel.TerminalNotice, bool) {
	if r == nil {
		return tunnel.TerminalNotice{}, false
	}
	r.termMu.Lock()
	n := r.termNotice
	r.termMu.Unlock()
	if n != nil {
		return *n, true
	}
	if sn, ok := r.transport.TerminalNotice(); ok && sn.Op == tunnel.CtlTypeOwnerRevoked {
		return sn, true
	}
	return tunnel.TerminalNotice{}, false
}

// RecordCause sets the authoritative CloseCause of the lease.
func (r *RemoteSession) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if r != nil {
		r.transport.RecordCause(cause, phase)
	}
}

// CloseReport returns the lease's zero-secret CloseReport.
func (r *RemoteSession) CloseReport() tunnel.CloseReport {
	if r == nil {
		return tunnel.CloseReport{Cause: tunnel.CauseTransportError, Phase: tunnel.PhaseTeardown}.Sanitized()
	}
	return r.transport.CloseReport()
}

// Path is the kind of route that serves the lease, or the last one that did.
func (r *RemoteSession) Path() tunnel.PathKind {
	if r == nil {
		return tunnel.PathRelay
	}
	return r.transport.Path()
}

// NotifyCallerReleased sends an authenticated, generation-bound caller_released
// message on the control stream BEFORE closing the transport (spec §5.3).
// Returns nil only when the host explicitly acknowledges receipt with a matching
// terminal_ack; any EOF, disconnect, or timeout returns a non-nil error ("release
// unconfirmed") while allowing immediate local teardown.
func (r *RemoteSession) NotifyCallerReleased(ctx context.Context, _ string) error {
	if r == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.transport.SendTerminal(ctx, tunnel.CtlTypeCallerReleased, tunnel.CauseCallerReleased)
}

func lockRemotePort(r *RemoteSession, port uint16) func() {
	r.revMu.Lock()
	mu, ok := r.portLocks[port]
	if !ok {
		mu = &sync.Mutex{}
		r.portLocks[port] = mu
	}
	r.revMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func watchRemoteTransportDone(r *RemoteSession) {
	defer r.wg.Done()
	select {
	case <-r.transport.Done():
		r.acceptCancel()
		<-r.acceptExited
		r.closeOnce.Do(func() {
			r.cancel()
			close(r.done)
		})
	case <-r.ctx.Done():
	}
}

func acceptRemoteReverseLoop(r *RemoteSession) {
	defer r.wg.Done()
	defer close(r.acceptExited)
	for {
		st, err := r.transport.AcceptStream(r.acceptCtx)
		if err != nil {
			return
		}
		r.wg.Add(1)
		go func(s tunnel.Stream) {
			defer r.wg.Done()
			_ = s.SetDeadline(time.Now().Add(10 * time.Second))
			hdr, herr := tunnel.ReadStreamHeader(s)
			if herr != nil || hdr.Cap != tunnel.CapADB || hdr.Dir != tunnel.DirHostToCaller || !r.ticket.Grants(tunnel.CapADB) {
				_ = s.Close()
				return
			}
			_ = s.SetDeadline(time.Time{})
			var req rpcRequest
			if err := readRPC(s, &req); err != nil {
				_ = s.Close()
				return
			}
			if req.Op != "reverse_accept" || req.Fence != r.meta.Fence {
				_ = writeRPC(s, encodeRPCError(envelope.New(envelope.CodeFenceMismatch, "unexpected reverse_accept op or fence")))
				_ = s.Close()
				return
			}
			r.revMu.RLock()
			reg, ok := r.reverseCbs[req.DevicePort]
			r.revMu.RUnlock()
			if !ok || reg.cb == nil {
				_ = writeRPC(s, encodeRPCError(envelope.New(envelope.CodeNotFound, "no reverse handler for device port %d", req.DevicePort)))
				_ = s.Close()
				return
			}
			if err := writeRPC(s, rpcResponse{OK: true}); err != nil {
				_ = s.Close()
				return
			}
			reg.cb(s)
		}(st)
	}
}

func (r *RemoteSession) LeaseInfo() adbbridge.LeaseMeta {
	r.metaMu.RLock()
	meta := r.meta
	if len(r.meta.DeviceProps) > 0 {
		meta.DeviceProps = make(map[string]string, len(r.meta.DeviceProps))
		for k, v := range r.meta.DeviceProps {
			meta.DeviceProps[k] = v
		}
	}
	if len(r.meta.EnrolledPackages) > 0 {
		meta.EnrolledPackages = append([]string(nil), r.meta.EnrolledPackages...)
	}
	r.metaMu.RUnlock()
	return meta
}

func (r *RemoteSession) Done() <-chan struct{} { return r.done }

func (r *RemoteSession) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.screen.End(0)
		r.acceptCancel()
		r.cancel()
		close(r.done)
		err = r.transport.Close()
	})
	r.wg.Wait()
	return err
}

// OpenScreen opens the lease's screen lane: the stream of the `open_screen`
// call goes on as the lane's control stream.
func (r *RemoteSession) OpenScreen(ctx context.Context, req tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	if r == nil {
		return nil, envelope.New(envelope.CodeInternal, "nil remote session")
	}
	st, resp, err := startRemoteRPC(r, ctx, "", rpcRequest{
		Op: "open_screen", MaxSize: req.MaxSize, MaxFPS: req.MaxFPS, VideoBitRate: req.VideoBitRate,
		RelayMaxFPS: req.RelayMaxFPS, RelayVideoBitRate: req.RelayVideoBitRate,
	})
	if err != nil {
		return nil, err
	}
	req.RelayMaxFPS, req.RelayVideoBitRate = resp.RelayMaxFPS, resp.RelayVideoBitRate
	lane := &tunnel.ScreenLane{Control: st, Link: r.transport, Rights: resp.ScreenRights, Asked: req}
	r.screen.Set(lane)
	return lane, nil
}

// startRemoteRPC opens a stream, sends req and reads the answer. The stream
// is the caller's when that was a yes; ctx bounds the exchange only.
func startRemoteRPC(r *RemoteSession, ctx context.Context, what string, req rpcRequest) (tunnel.Stream, rpcResponse, error) {
	req.Fence = r.meta.Fence
	st, err := openRemoteStream(r, ctx, req.Op, what)
	if err != nil {
		return nil, rpcResponse{}, err
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = st.SetDeadline(time.Unix(1, 0))
		_ = st.Close()
	})
	var resp rpcResponse
	if err = writeRPC(st, req); err == nil {
		err = readRPC(st, &resp)
	}
	if !stopAbort() && err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = decodeRPCError(resp)
	}
	if err != nil {
		_ = st.Close()
		return nil, rpcResponse{}, err
	}
	return st, resp, nil
}

func remoteUnaryRPC(r *RemoteSession, ctx context.Context, req rpcRequest) (rpcResponse, error) {
	st, resp, err := startRemoteRPC(r, ctx, "", req)
	if err != nil {
		return rpcResponse{}, err
	}
	return resp, st.Close()
}

func (r *RemoteSession) checkCachedSessionLive(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-r.done:
		return envelope.New(envelope.CodePreempted, "remote session is closed")
	case <-r.transport.Done():
		return envelope.New(envelope.CodePreempted, "remote session transport is closed")
	default:
	}
	if _, revoked := r.TerminalNotice(); revoked {
		return envelope.New(envelope.CodePreempted, "remote session was revoked by owner")
	}
	now := time.Now
	if r.nowFn != nil {
		now = r.nowFn
	}
	r.metaMu.RLock()
	exp := r.meta.ExpiresAt
	r.metaMu.RUnlock()
	if !exp.IsZero() && !now().Before(exp) {
		return envelope.New(envelope.CodeLeaseExpired, "remote lease has expired")
	}
	return nil
}

func (r *RemoteSession) DeviceFeatures(ctx context.Context) ([]string, error) {
	if err := r.checkCachedSessionLive(ctx); err != nil {
		return nil, err
	}
	r.featuresMu.Lock()
	if r.featuresCached {
		out := slices.Clone(r.features)
		r.featuresMu.Unlock()
		return out, nil
	}
	r.featuresMu.Unlock()

	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{Op: "device_features"})
	if err != nil {
		return nil, err
	}
	r.featuresMu.Lock()
	if !r.featuresCached {
		r.features = slices.Clone(resp.Features)
		r.featuresCached = true
	}
	out := slices.Clone(r.features)
	r.featuresMu.Unlock()
	return out, nil
}

func (r *RemoteSession) DeviceInfo(ctx context.Context) (adbbridge.DeviceInfo, error) {
	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{Op: "device_info"})
	if err != nil {
		return adbbridge.DeviceInfo{}, err
	}
	if resp.DeviceInfo == nil {
		return adbbridge.DeviceInfo{}, envelope.New(envelope.CodeInternal, "host returned empty device_info payload")
	}
	return *resp.DeviceInfo, nil
}

func (r *RemoteSession) OpenService(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	st, _, err := startRemoteRPC(r, ctx, service, rpcRequest{Op: "open_service", Service: service})
	if err != nil {
		return nil, err
	}
	return st, nil
}

func deleteRemoteReverseIfGen(r *RemoteSession, devicePort uint16, gen uint64) {
	r.revMu.Lock()
	if cur, ok := r.reverseCbs[devicePort]; ok && cur.gen == gen {
		delete(r.reverseCbs, devicePort)
	}
	r.revMu.Unlock()
}

// reconcileReverse asks the host (serialized behind any in-flight open_reverse
// rollback on the host) to confirm devicePort is clean or return cleanup_pending.
func reconcileRemoteReverse(r *RemoteSession, devicePort uint16) error {
	if r.ctx.Err() != nil {
		return nil
	}
	recCtx, cancel := context.WithTimeout(r.ctx, reverseReconcileTimeout)
	defer cancel()
	_, err := remoteUnaryRPC(r, recCtx, rpcRequest{
		Op:         "close_reverse",
		DevicePort: devicePort,
	})
	if err == nil {
		return nil
	}
	if envelope.As(err).Code == envelope.CodeCleanupPending {
		return err
	}
	if r.ctx.Err() != nil {
		return nil
	}
	return envelope.New(envelope.CodeCleanupPending, "unable to confirm reverse cleanup for tcp:%d after cancel: %v", devicePort, err)
}

func (r *RemoteSession) OpenReverse(ctx context.Context, devicePort uint16, onAccept func(io.ReadWriteCloser)) error {
	if onAccept == nil {
		return envelope.New(envelope.CodeInvalidInput, "reverse mapping requires an accept callback")
	}
	unlock := lockRemotePort(r, devicePort)
	defer unlock()

	gen := r.revSeq.Add(1)
	r.revMu.Lock()
	if _, exists := r.reverseCbs[devicePort]; exists {
		r.revMu.Unlock()
		return envelope.New(envelope.CodeAlreadyLeased, "reverse device port %d already registered", devicePort)
	}
	r.reverseCbs[devicePort] = reverseRegistration{gen: gen, cb: onAccept}
	r.revMu.Unlock()

	st, err := openRemoteStream(r, ctx, "open_reverse", "")
	if err != nil {
		deleteRemoteReverseIfGen(r, devicePort, gen)
		return err
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = st.SetDeadline(time.Unix(1, 0))
		_ = st.Close()
	})
	if err := writeRPC(st, rpcRequest{
		Op:         "open_reverse",
		Fence:      r.meta.Fence,
		DevicePort: devicePort,
	}); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}

	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	if !resp.OK {
		stopAbort()
		_ = st.Close()
		deleteRemoteReverseIfGen(r, devicePort, gen)
		return decodeRPCError(resp)
	}

	// 2-step commit with host confirmation: keep stopAbort active through BOTH
	// writing our commit ACK and reading the host's final confirmation. Any
	// failure or cancellation before final confirmation is ambiguous and MUST
	// run bounded reconciliation so caller never reports success on a rolled-
	// back mapping nor leaks an orphaned device mapping (S1-01).
	if ctx.Err() != nil {
		stopAbort()
		_ = st.Close()
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return ctx.Err()
	}
	if err := writeRPC(st, rpcResponse{OK: true}); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	var finalResp rpcResponse
	if err := readRPC(st, &finalResp); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	stopAbort()
	_ = st.Close()
	if !finalResp.OK {
		recErr := reconcileRemoteReverse(r, devicePort)
		deleteRemoteReverseIfGen(r, devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return decodeRPCError(finalResp)
	}
	return nil
}

func (r *RemoteSession) CloseReverse(ctx context.Context, devicePort uint16) error {
	unlock := lockRemotePort(r, devicePort)
	defer unlock()

	_, err := remoteUnaryRPC(r, ctx, rpcRequest{
		Op:         "close_reverse",
		DevicePort: devicePort,
	})
	if err == nil {
		r.revMu.Lock()
		delete(r.reverseCbs, devicePort)
		r.revMu.Unlock()
	}
	return err
}

func (r *RemoteSession) ListReverse(ctx context.Context) ([]uint16, error) {
	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{Op: "list_reverse"})
	if err != nil {
		return nil, err
	}
	return resp.Ports, nil
}

func (r *RemoteSession) ListDevToolsTargets(ctx context.Context) ([]adbbridge.DevToolsTarget, error) {
	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{Op: "list_devtools"})
	if err != nil {
		return nil, err
	}
	return resp.Targets, nil
}

func (r *RemoteSession) AuthorizeWebViewPID(ctx context.Context, pid int) (bool, error) {
	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{Op: "auth_webview_pid", PID: pid})
	if err != nil {
		return false, err
	}
	return resp.Allowed, nil
}

// --- Symmetrical half-close stream splice ---

type closeWriter interface {
	CloseWrite() error
}

type deadliner interface {
	SetDeadline(time.Time) error
}

func forceClose(c io.Closer) {
	if c == nil {
		return
	}
	if d, ok := c.(deadliner); ok {
		_ = d.SetDeadline(time.Unix(1, 0))
	}
	_ = c.Close()
}

func spliceStreams(ctx context.Context, a, b io.ReadWriteCloser) {
	stopAbort := context.AfterFunc(ctx, func() {
		forceClose(a)
		forceClose(b)
	})
	defer stopAbort()

	var wg sync.WaitGroup
	copyDir := func(dst, src io.ReadWriteCloser) {
		defer wg.Done()
		buf := make([]byte, 64*1024)
		_, err := io.CopyBuffer(dst, src, buf)
		if err != nil && !errors.Is(err, io.EOF) {
			forceClose(dst)
			forceClose(src)
			return
		}
		if cw, ok := dst.(closeWriter); ok {
			_ = cw.CloseWrite()
		} else {
			forceClose(dst)
		}
	}

	wg.Add(2)
	go copyDir(b, a)
	go copyDir(a, b)
	wg.Wait()

	_ = a.Close()
	_ = b.Close()
}

func writeRPCFrame(w io.Writer, body []byte) error {
	buf := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(body)))
	copy(buf[4:], body)
	_, err := w.Write(buf)
	return err
}

func readRPCFrame(r io.Reader, maxLen int) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if int(n) > maxLen {
		return nil, fmt.Errorf("control frame length %d exceeds max %d", n, maxLen)
	}
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// prefetchedStream reads through an open's read-ahead and keeps the
// stream's half-close and deadline.
type prefetchedStream struct {
	tunnel.Stream
	pf *adbproto.Prefetch
}

func (s prefetchedStream) Read(b []byte) (int, error) { return s.pf.Read(b) }

// opCap names the capability an RPC operation is served on. Under info
// rights, open_service reaches only host-built fixed properties, so it is a
// cap/info operation.
func opCap(op string, profile adbproto.Profile) tunnel.CapID {
	if op == "open_screen" {
		return tunnel.CapScreen
	}
	// Under info and screen-only rights the bridge's profile policy serves
	// the reduced form of each op (allowlisted getprop, empty lists, no-op
	// close) or refuses it with its own code, so every op but the screen
	// rides cap/info, the one device capability those tickets grant.
	if profile != adbproto.ProfileFull && profile != adbproto.ProfileH5 {
		return tunnel.CapInfo
	}
	switch op {
	case "device_features", "device_info":
		return tunnel.CapInfo
	default:
		return tunnel.CapADB
	}
}

func sanitizeOp(op string) string {
	if len(op) > 32 {
		op = op[:32]
	}
	for i := 0; i < len(op); i++ {
		if c := op[i]; c < 'a' || c > 'z' {
			if c != '_' {
				return "invalid"
			}
		}
	}
	return op
}

// openRemoteStream opens a Caller->Host stream for op on r's transport.
func openRemoteStream(r *RemoteSession, ctx context.Context, op, service string) (tunnel.Stream, error) {
	return session.OpenStream(ctx, r.transport, serviceClass(service), tunnel.DirCallerToHost, opCap(op, r.meta.Profile))
}

// serviceClass is the connection that carries an adb service: transfers and
// installs go on bulk, where they hold nothing else up.
func serviceClass(service string) route.Class {
	if strings.HasPrefix(service, "sync:") {
		return route.Bulk
	}
	for _, p := range []string{"exec:cmd package ", "exec:pm ", "abb_exec:package\x00"} {
		if rest, ok := strings.CutPrefix(service, p); ok && strings.HasPrefix(strings.TrimLeft(rest, "'\""), "install") {
			return route.Bulk
		}
	}
	return route.Interactive
}
