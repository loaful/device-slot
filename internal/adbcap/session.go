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
}

type rpcResponse struct {
	OK            bool                       `json:"ok"`
	Code          envelope.Code              `json:"code,omitempty"`
	Message       string                     `json:"message,omitempty"`
	Service       string                     `json:"service,omitempty"`
	Reason        string                     `json:"reason,omitempty"`
	Features      []string                   `json:"features,omitempty"`
	DeviceInfo    *adbbridge.DeviceInfo      `json:"device_info,omitempty"`
	Ports         []uint16                   `json:"ports,omitempty"`
	Targets       []adbbridge.DevToolsTarget `json:"targets,omitempty"`
	Allowed       bool                       `json:"allowed,omitempty"`
	ScreenMode    string                     `json:"screen_mode,omitempty"`
	ScreenChannel string                     `json:"screen_channel,omitempty"`
	ScreenGen     uint32                     `json:"screen_gen,omitempty"`
	ScreenRights  string                     `json:"screen_rights,omitempty"`
	MaxSize       int                        `json:"max_size,omitempty"`
	MaxFPS        int                        `json:"max_fps,omitempty"`
	VideoBitRate  int                        `json:"video_bit_rate,omitempty"`
}

// HostSessionOptions configures optional hooks for ServeHostSessionWithOptions.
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

	BeforeFirstStream func() error
	// OnCallerReleased is invoked asynchronously outside HostSession's handler
	// WaitGroup when the authenticated caller sends a generation-matching
	// caller_released RPC, so invoking Revoke from the supervisor never deadlocks
	// joining the RPC handler itself (v0.3.0 spec §5).
	OnCallerReleased func(tunnel.TerminalNotice)
	// RequireCommit, when true, rejects any ADB data stream until a
	// generation-matching ctl Commit has been accepted on the Session (spec §4
	// rule 5, G2-A1).
	RequireCommit bool

	// Screen lane configuration (v0.5.0 spec §3.1, §3.4).
	AllowScreen  bool
	ScreenRights string
	// RelayScreen attaches relay screen video lanes; nil means no relay
	// screen. The driver never holds handshake keys or the broker dialer.
	RelayScreen          *tunnel.RelayScreenAttacher
	RelayScreenMaxFrames uint64
	RelayScreenMaxBytes  uint64
	// ScreenBudget, when non-nil, is the lease-scoped screen budget shared by
	// every carrier of the lease (v0.9.0 spec §14: reopening a screen or
	// moving to a new epoch never resets it). Nil makes one for this session
	// from RelayScreenMaxFrames/RelayScreenMaxBytes.
	ScreenBudget  *tunnel.ScreenBudget
	ScreenHandler tunnel.ScreenHostHandler
	// ScreenPrepare and ScreenPreparedHandler, when BOTH are set, replace
	// ScreenHandler: device-side preparation runs concurrently with the
	// dedicated lane dial/handshake instead of after it. When either is nil,
	// ScreenHandler serves the lane exactly as before.
	ScreenPrepare         tunnel.ScreenPrepareFunc
	ScreenPreparedHandler tunnel.ScreenPreparedHandler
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

// HostSession serves one live HostBridge over a StreamTransport (typically
// a tunnel.LeaseLink). RevokeDataBarrier() executes the data-plane revocation
// barrier (closing the data lane, cancelling in-flight ADB handlers, running
// HostBridge.Revoke, and joining data handlers) while leaving the independent
// ctl lane open so NotifyOwnerRevoked() can deliver and await ack for a
// generation-bound owner_revoked notice before Close() tears down ctl (spec §5.3).
type HostSession struct {
	bridge    *adbbridge.HostBridge
	transport tunnel.StreamTransport
	session   tunnel.LeaseLink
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

	servedStreams     atomic.Uint64
	admissionEnded    atomic.Bool
	callerReleased    atomic.Bool
	requireCommit     bool
	firstMu           sync.Mutex
	firstCommitted    bool
	beforeFirstStream func() error
	onCallerReleased  func(tunnel.TerminalNotice)

	// Dedicated screen lane state (registered with RevokeDataBarrier).
	allowScreen        bool
	screenRights       string
	relayScreen        *tunnel.RelayScreenAttacher
	screenHandler      tunnel.ScreenHostHandler
	screenPrepare      tunnel.ScreenPrepareFunc
	screenPrepared     tunnel.ScreenPreparedHandler
	screenBudget       *tunnel.ScreenBudget
	screen             screenTracker
	screenGen          uint32
	activeScreenCancel context.CancelFunc
	activeScreenDone   chan struct{}
}

// NewLeaseScreenBudget returns the per-lease screen budget: a relay lease
// gets the relay caps (or the configured ones), a direct lease is unlimited
// unless caps are configured.
func NewLeaseScreenBudget(relay bool, maxFrames, maxBytes uint64) *tunnel.ScreenBudget {
	if relay && maxFrames == 0 && maxBytes == 0 {
		return tunnel.NewScreenBudget(tunnel.DefaultRelayScreenMaxFrames, tunnel.DefaultRelayScreenMaxBytes)
	}
	return tunnel.NewScreenBudget(maxFrames, maxBytes)
}

// ServeHostSession starts serving bridge over transport in background
// goroutines. Call Revoke() or Close() to tear down synchronously.
func ServeHostSession(bridge *adbbridge.HostBridge, transport tunnel.StreamTransport) *HostSession {
	return ServeHostSessionWithOptions(bridge, transport, HostSessionOptions{})
}

// ServeHostSessionWithHook starts serving bridge over transport and invokes
// beforeFirstStream (if non-nil) synchronously before serving the first logical
// stream. Returning a non-nil error rejects the stream and closes transport so
// a retiring candidate session can never execute work after handoff.
func ServeHostSessionWithHook(bridge *adbbridge.HostBridge, transport tunnel.StreamTransport, beforeFirstStream func() error) *HostSession {
	return ServeHostSessionWithOptions(bridge, transport, HostSessionOptions{BeforeFirstStream: beforeFirstStream})
}

// ServeHostSessionWithOptions starts serving bridge over transport with optional
// first-stream and caller-release callbacks.
func ServeHostSessionWithOptions(bridge *adbbridge.HostBridge, transport tunnel.StreamTransport, opts HostSessionOptions) *HostSession {
	ctx, cancel := context.WithCancel(context.Background())
	dataCtx, dataCancel := context.WithCancel(ctx)
	sess, _ := transport.(tunnel.LeaseLink)
	screenBudget := opts.ScreenBudget
	if screenBudget == nil {
		screenBudget = NewLeaseScreenBudget(sess == nil || sess.ScreenMux() == nil, opts.RelayScreenMaxFrames, opts.RelayScreenMaxBytes)
	}
	hs := &HostSession{
		bridge:            bridge,
		transport:         transport,
		session:           sess,
		ctx:               ctx,
		cancel:            cancel,
		dataCtx:           dataCtx,
		dataCancel:        dataCancel,
		portLocks:         map[uint16]*sync.Mutex{},
		portCancels:       map[uint16]context.CancelFunc{},
		beforeFirstStream: opts.BeforeFirstStream,
		onCallerReleased:  opts.OnCallerReleased,
		requireCommit:     opts.RequireCommit,
		allowScreen:       opts.AllowScreen,
		screenRights:      opts.ScreenRights,
		relayScreen:       opts.RelayScreen,
		screenHandler:     opts.ScreenHandler,
		screenBudget:      screenBudget,
	}
	if opts.ScreenPrepare != nil && opts.ScreenPreparedHandler != nil {
		hs.screenPrepare = opts.ScreenPrepare
		hs.screenPrepared = opts.ScreenPreparedHandler
	}
	hs.gate = opts.Gate
	if hs.gate == nil {
		// Private gate (no lend worker): this session's data lanes are its
		// only carrier.
		hs.gate = session.NewGate(bridge.CheckActive)
		_ = hs.gate.AttachCarrier(func() {
			if sess != nil {
				_ = sess.CloseDataLane()
			}
		})
	}
	if err := hs.gate.RegisterSink(session.Sink{Name: "adb", Quiesce: hs.quiesceForBarrier, Abort: hs.abortForBarrier}); err != nil {
		// Stop already passed the barrier snapshot: serve nothing.
		hs.admissionEnded.Store(true)
		_ = closeHostTransport(hs)
	}
	if sess != nil {
		sess.SetScreenStats(func() (uint64, uint64, uint64, uint64, uint64, bool) {
			return screenTrackerSnapshot(&hs.screen, hs.screenBudget != nil && hs.screenBudget.Exhausted())
		})
		// Synchronous pre-ack hook ensures EndAdmission is already true BEFORE
		// terminal_ack is written back on ctl for caller_released (G2-A2).
		sess.SetTerminalSyncHook(func(notice tunnel.TerminalNotice) {
			if notice.Op != tunnel.CtlTypeCallerReleased {
				return
			}
			meta := hs.bridge.LeaseInfo()
			if notice.LeaseID != meta.LeaseID || notice.Fence != meta.Fence {
				return
			}
			hs.EndAdmission()
		})
		sess.SetHandlers(
			func(notice tunnel.TerminalNotice) {
				if notice.Op != tunnel.CtlTypeCallerReleased {
					return
				}
				meta := hs.bridge.LeaseInfo()
				if notice.LeaseID != meta.LeaseID || notice.Fence != meta.Fence {
					return
				}
				hs.EndAdmission()
				if hs.callerReleased.CompareAndSwap(false, true) {
					if cb := hs.onCallerReleased; cb != nil {
						cb(notice)
					}
				}
			},
			nil,
			nil,
			nil,
		)
	}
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
	hs.dataWG.Add(1)
	go watchHostBridgeDone(hs)
	go runHostAcceptLoop(hs)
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

// RecordCause sets the authoritative CloseCause on the underlying Session.
func (h *HostSession) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if h != nil && h.session != nil {
		h.session.RecordCause(cause, phase)
	}
}

// CloseReport returns the zero-secret CloseReport from the underlying Session.
func (h *HostSession) CloseReport() tunnel.CloseReport {
	if h == nil || h.session == nil {
		return tunnel.CloseReport{Cause: tunnel.CauseTransportError, Phase: tunnel.PhaseTeardown}.Sanitized()
	}
	return h.session.CloseReport()
}

// RevokeDataBarrier runs the gate's access barrier (v0.9.0 spec §10.2)
// with this session's data lanes as the carrier: stop admission, quiesce and
// close the screen lane, close ONLY the data lane (ctl stays open for
// NotifyOwnerRevoked), cancel in-flight data/reverse handlers, run
// HostBridge.Revoke, and join every handler and writer permit.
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
	h.screen.mu.Lock()
	screenDone := h.activeScreenDone
	h.screen.mu.Unlock()
	closeHostActiveScreenLane(h)
	if screenDone != nil {
		select {
		case <-screenDone:
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// carrierLostFor returns the stall report of work admitted on st: it ends
// the carrier st arrived on, and only while that carrier still serves (a
// late report from a lost lane never ends its replacement, codex S2-12).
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

// declareCarrierLost ends the serving carrier as lost when a direction
// outside the data mux stalled (spec §9).
// noteScreenSent confirms sent video to the Caller's media-stall clock
// over the serving carrier's ctl (spec §9).
func (h *HostSession) noteScreenSent(gen uint32, seq uint64) {
	if t, ok := h.session.(interface{ SendScreenTx(uint32, uint64) }); ok {
		t.SendScreenTx(gen, seq)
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

// abortForBarrier cancels dataCtx (unblocking any in-flight open_screen),
// revokes the HostBridge, and joins all data/screen goroutines
// unconditionally.
func (h *HostSession) abortForBarrier(reason envelope.Code) error {
	closeHostDataLane(h)
	err := h.bridge.Revoke(reason)
	h.dataWG.Wait()
	return err
}

// NotifyOwnerRevoked sends an authenticated, generation-bound `owner_revoked`
// intent message on the independent ctl lane (valid even while the data lane is
// saturated or already closed by RevokeDataBarrier) and waits bounded by ctx
// for the caller's matching `terminal_ack` (spec §5.3 step 3). Returns nil only
// when acknowledged; timeout/EOF reports unconfirmed without holding the slot.
func (h *HostSession) NotifyOwnerRevoked(ctx context.Context, cause, _ string) error {
	if h == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	h.stateMu.Lock()
	closed := h.closed
	h.stateMu.Unlock()
	if closed {
		return io.EOF
	}
	if h.session == nil {
		return envelope.New(envelope.CodeInternal, "host session has no ctl lane")
	}
	c := tunnel.CloseCause(cause)
	if !c.Valid() {
		c = tunnel.CauseOwnerRevoked
	}
	return h.session.SendTerminal(ctx, tunnel.CtlTypeOwnerRevoked, c)
}

// ServedStreams returns the number of logical tunnel streams accepted by h.
func (h *HostSession) ServedStreams() uint64 {
	if h == nil {
		return 0
	}
	return h.servedStreams.Load()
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
	closeHostActiveScreenLane(h)
	cancelAllHostPorts(h)
	if h.session != nil {
		_ = h.session.CloseDataLane()
	}
}

func closeHostTransport(h *HostSession) error {
	h.closeOnce.Do(func() {
		h.stateMu.Lock()
		h.closed = true
		h.dataClosed = true
		h.stateMu.Unlock()
		h.dataCancel()
		h.cancel()
		closeHostActiveScreenLane(h)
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
			// RevokeDataBarrier is running: keep ctl open for NotifyOwnerRevoked.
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

func runHostAcceptLoop(h *HostSession) {
	defer h.dataWG.Done()
	for {
		st, err := h.transport.AcceptStream(h.dataCtx)
		if err != nil {
			return
		}
		h.stateMu.Lock()
		if h.closed || h.dataClosed {
			h.stateMu.Unlock()
			_ = st.Close()
			return
		}
		h.dataWG.Add(1)
		h.stateMu.Unlock()
		if h.beforeFirstStream != nil {
			h.firstMu.Lock()
			if !h.firstCommitted {
				if herr := h.beforeFirstStream(); herr != nil {
					h.firstMu.Unlock()
					_ = st.Close()
					_ = closeHostTransport(h)
					h.dataWG.Done()
					return
				}
				h.firstCommitted = true
			}
			h.firstMu.Unlock()
		}
		h.servedStreams.Add(1)
		go func(s tunnel.Stream) {
			defer h.dataWG.Done()
			h.dispatch.Dispatch(h.dataCtx, s)
		}(st)
	}
}

//go:noinline
func replyRPCErr(st tunnel.Stream, err error) {
	_ = writeRPC(st, encodeRPCError(err))
}

// handleHostStream serves one admitted stream: internal/session's
// dispatcher already checked the ticket grant for hdr.Cap and holds the
// gate's writer permit for this stream's lifetime.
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

// handleHostStream serves one RPC stream. ctx ends with the lease's data
// plane or with the carrier the stream rides (a crossing), whichever first.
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
	if h.requireCommit {
		if h.session == nil {
			replyRPCErr(st, envelope.New(envelope.CodeGuardRefused, "lease %s requires ctl commit before device operations", h.bridge.LeaseInfo().LeaseID))
			return
		}
		if _, _, ok := h.session.Committed(); !ok {
			replyRPCErr(st, envelope.New(envelope.CodeGuardRefused, "lease %s is not committed yet; send ctl commit before opening streams", h.bridge.LeaseInfo().LeaseID))
			return
		}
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
		handleHostOpenScreen(h, st, req)

	default:
		replyRPCErr(st, envelope.New(envelope.CodeInvalidInput, "unknown tunnel op %q", req.Op))
	}
}

func closeHostActiveScreenLane(h *HostSession) {
	h.screen.mu.Lock()
	cancel := h.activeScreenCancel
	lane := h.screen.active
	h.screen.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if lane != nil {
		_ = lane.Close()
	}
}

// ScreenBudget returns the per-lease screen budget tracker (for tests and telemetry).
func (h *HostSession) ScreenBudget() *tunnel.ScreenBudget {
	if h == nil {
		return nil
	}
	return h.screenBudget
}

func clampScreenEncoder(isRelay bool, reqMaxSize, reqMaxFPS, reqBitRate int) (maxSize, maxFPS, bitRate int, err error) {
	if reqMaxSize < 0 || reqMaxFPS < 0 || reqBitRate < 0 {
		return 0, 0, 0, envelope.New(envelope.CodeInvalidInput, "screen encoder options must be non-negative")
	}
	if isRelay {
		maxSize, maxFPS, bitRate = 1024, 20, 1_000_000
	} else {
		maxSize, maxFPS, bitRate = 1920, 60, 8_000_000
	}
	if reqMaxSize > 0 && reqMaxSize < maxSize {
		maxSize = reqMaxSize
	}
	if reqMaxFPS > 0 && reqMaxFPS < maxFPS {
		maxFPS = reqMaxFPS
	}
	if reqBitRate > 0 && reqBitRate < bitRate {
		bitRate = reqBitRate
	}
	return maxSize, maxFPS, bitRate, nil
}

func errScreenCarrierGone() error {
	return envelope.New(envelope.CodeSlotOffline, "the carrier of this screen open was replaced or lost").WithRetryable(true)
}

func handleHostOpenScreen(h *HostSession, st tunnel.Stream, req rpcRequest) {
	if !h.allowScreen || (h.screenHandler == nil && h.screenPrepare == nil) {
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
	// The attachment holds its carrier's join until its pump and device
	// writer quiesced (clearSlot): the Host never accepts the next epoch
	// while this lane's input can still reach the device (EpochRegistry
	// GJoin, codex S2-4). It is claimed before anything else is touched: an
	// open that arrives late on a replaced carrier must not end the
	// attachment of the carrier that serves now.
	releaseWork, held := session.HoldStreamWork(st)
	if !held {
		replyRPCErr(st, errScreenCarrierGone())
		return
	}
	handed := false // clearSlot releases it from then on
	defer func() {
		if !handed {
			releaseWork()
		}
	}()
	// Every wait below ends with the lease or with that carrier.
	waitCtx, stopWait := context.WithCancel(h.dataCtx)
	defer stopWait()
	carrierCtx := session.StreamContext(st)
	if carrierCtx != nil {
		defer context.AfterFunc(carrierCtx, stopWait)()
	}
	replyWaitEnded := func() {
		if h.dataCtx.Err() == nil {
			replyRPCErr(st, errScreenCarrierGone())
			return
		}
		replyRPCErr(st, envelope.New(envelope.CodePreempted, "lease closed during screen reopen"))
	}
	// A previous screen's device cleanup runs off the Stop barrier
	// (HostBridge.GoCleanup); a reopen waits for it, bounded by the lease's
	// data context so a Stop never waits on it.
	if err := h.bridge.WaitCleanupContext(waitCtx); err != nil {
		replyWaitEnded()
		return
	}
	if h.bridge.CleanupPending() {
		replyRPCErr(st, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", h.bridge.LeaseInfo().Serial))
		return
	}

	screenMux := h.session.ScreenMux()
	isDirect := screenMux != nil
	sessionPath := tunnel.PathRelay
	if h.session != nil {
		sessionPath = h.session.Path()
	}
	useRelayEncoderCap := !isDirect || sessionPath == tunnel.PathTurnUDP
	maxSize, maxFPS, bitRate, err := clampScreenEncoder(useRelayEncoderCap, req.MaxSize, req.MaxFPS, req.VideoBitRate)
	if err != nil {
		replyRPCErr(st, err)
		return
	}

	// Serialize concurrent open_screen RPCs without holding any mutex across
	// <-prevDone or writeRPC so Owner Stop (RevokeDataBarrier) can NEVER block.
	var (
		gen         uint32
		laneCtx     context.Context
		laneCancel  context.CancelFunc
		laneDone    chan struct{}
		releaseLane func()
	)
	for {
		h.screen.mu.Lock()
		if h.activeScreenDone != nil {
			prevCancel, prevLane, prevDone := h.activeScreenCancel, h.screen.active, h.activeScreenDone
			h.screen.mu.Unlock()
			if prevCancel != nil {
				prevCancel()
			}
			if prevLane != nil {
				_ = prevLane.Close()
			}
			select {
			case <-prevDone:
				if err := h.bridge.WaitCleanupContext(waitCtx); err != nil {
					replyWaitEnded()
					return
				}
				if h.bridge.CleanupPending() {
					replyRPCErr(st, envelope.New(envelope.CodeCleanupPending, "slot %s is parked as cleanup_pending", h.bridge.LeaseInfo().Serial))
					return
				}
				continue
			case <-waitCtx.Done():
				replyWaitEnded()
				return
			}
		}
		h.stateMu.Lock()
		closed := h.closed || h.dataClosed || h.admissionEnded.Load()
		h.stateMu.Unlock()
		if closed {
			h.screen.mu.Unlock()
			replyRPCErr(st, envelope.New(envelope.CodePreempted, "lease data lane is closed"))
			return
		}
		if !isDirect {
			if h.relayScreen == nil {
				h.screen.mu.Unlock()
				replyRPCErr(st, envelope.New(envelope.CodeInternal, "relay screen dialer not configured"))
				return
			}
			// Reserve full handshake floor BEFORE replying {ok:true} so failed
			// handshakes stay charged and insufficient-remainder reopens fail cleanly.
			if err := h.screenBudget.AdmitTX(tunnel.MinRelayHandshakeFrames, tunnel.MinRelayHandshakeBytes); err != nil {
				h.screen.mu.Unlock()
				replyRPCErr(st, err)
				return
			}
		}
		lanePermit, perr := h.gate.Acquire()
		if perr != nil {
			h.screen.mu.Unlock()
			replyRPCErr(st, envelope.New(envelope.CodePreempted, "lease data lane is closed"))
			return
		}
		h.screenGen++
		gen = h.screenGen
		laneCtx, laneCancel = context.WithCancel(h.dataCtx)
		if carrierCtx != nil { // the lane ends with its carrier; the lease-scoped capture parks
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
		h.screen.mu.Unlock()
		releaseLane = lanePermit.Release
		break
	}

	clearSlot := func() {
		h.screen.mu.Lock()
		if h.activeScreenDone == laneDone {
			h.activeScreenDone = nil
			h.activeScreenCancel = nil
		}
		h.screen.mu.Unlock()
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
		// Relay input and acks ride the ctl lane (v0.9.0 spec §12); the
		// lane is registered before the reply so no early input is lost.
		if h.session == nil {
			replyRPCErr(st, envelope.New(envelope.CodeCapabilityUnsupported, "relay screen needs the session ctl lane"))
			clearSlot()
			return
		}
		ctlIn, err := h.session.OpenCtlScreenConn(gen)
		if err != nil {
			replyRPCErr(st, err)
			clearSlot()
			return
		}
		relayInput = ctlIn
		cancelPrep = func() { _ = ctlIn.Close() }
	}

	// Bound the RPC write deadline so a wedged caller stream cannot stall reopen/teardown.
	_ = st.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeRPC(st, rpcResponse{
		OK:            true,
		ScreenMode:    mode,
		ScreenChannel: channel,
		ScreenGen:     gen,
		ScreenRights:  h.screenRights,
		MaxSize:       maxSize,
		MaxFPS:        maxFPS,
		VideoBitRate:  bitRate,
	}); err != nil {
		if cancelPrep != nil {
			cancelPrep()
		}
		clearSlot()
		return
	}

	go func() {
		defer clearSlot()
		if cancelPrep != nil {
			defer cancelPrep()
		}

		// Device-side preparation overlaps the lane dial/handshake. Every exit
		// below that does not hand the lane to screenPrepared calls
		// prep.discard() so abort runs before clearSlot closes laneDone.
		prep := startScreenPrepare(laneCtx, h.screenPrepare, tunnel.ScreenOpenInfo{
			Mode:         mode,
			Path:         sessionPath,
			Gen:          gen,
			Rights:       h.screenRights,
			MaxSize:      maxSize,
			MaxFPS:       maxFPS,
			VideoBitRate: bitRate,
		})
		defer prep.release()

		var (
			videoEnc tunnel.ScreenConn
			inputEnc tunnel.ScreenConn
			derr     error
		)
		dialCtx, dialCancel := context.WithTimeout(laneCtx, tunnel.DefaultRelayDialTimeout)
		if isDirect {
			videoEnc, inputEnc, derr = waitDirect(dialCtx)
		} else {
			enc, err := h.relayScreen.DialVideo(dialCtx, gen)
			if err == nil {
				videoEnc = enc
				inputEnc = relayInput
				hsF, hsB := enc.HandshakeWireStats()
				if berr := tunnel.ReconcileScreenHandshake(h.screenBudget, hsF, hsB); berr != nil {
					_ = enc.Close()
					derr = berr
				}
			} else {
				derr = err
			}
		}
		dialCancel()
		if derr != nil {
			prep.discard()
			return
		}

		lane := &tunnel.ScreenLane{
			Video:        videoEnc,
			Input:        inputEnc,
			Mode:         mode,
			Path:         sessionPath,
			Channel:      channel,
			Gen:          gen,
			Rights:       h.screenRights,
			MaxSize:      maxSize,
			MaxFPS:       maxFPS,
			VideoBitRate: bitRate,
			OnStalled:    h.carrierLostFor(st),
		}
		lane.OnSent = func(seq uint64) { h.noteScreenSent(gen, seq) }

		h.stateMu.Lock()
		closed := h.closed || h.dataClosed
		h.stateMu.Unlock()
		if closed {
			_ = lane.Close()
			prep.discard()
			return
		}

		h.screen.mu.Lock()
		h.screen.active = lane
		h.screen.sessions++
		h.screen.mu.Unlock()

		defer func() {
			_ = lane.Close()
			h.screen.mu.Lock()
			if h.screen.active == lane {
				retireScreenTrackerActiveLocked(&h.screen)
			}
			h.screen.mu.Unlock()
		}()

		if prep == nil {
			_ = h.screenHandler(laneCtx, lane, h.screenBudget)
			return
		}
		prepared, perr := prep.wait()
		_ = h.screenPrepared(laneCtx, lane, h.screenBudget, prepared, perr)
	}()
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
// lease's data plane or the carrier the RPC stream rides; the reverse port
// itself is lease-scoped (portCtx).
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
	st, err := session.OpenStream(openCtx, h.transport, tunnel.DirHostToCaller, tunnel.CapADB, tunnel.StreamData)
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
	transport   tunnel.StreamTransport
	session     tunnel.LeaseLink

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

	// Screen lane caller state (v0.5.0 spec §3.1).
	ticket          *tunnel.Ticket
	relayScreen     *tunnel.CallerRelayScreenAttacher
	nowFn           func() time.Time
	screen          screenTracker
	screenBudgetHit atomic.Bool
}

// RemoteSessionOptions configures optional host-revoke notifications and
// screen lane dialing for NewRemoteSessionWithOptions.
type RemoteSessionOptions struct {
	OnOwnerRevoked func(tunnel.TerminalNotice)
	// RelayScreen dials relay screen video lanes; the driver never holds
	// the Caller's keys or the broker dialer.
	RelayScreen *tunnel.CallerRelayScreenAttacher
	Now         func() time.Time
}

// Ensure RemoteSession implements adbbridge.LeaseSession at compile time.
var _ adbbridge.LeaseSession = (*RemoteSession)(nil)

// NewRemoteSession builds a caller-side LeaseSession bound to ticket and transport.
func NewRemoteSession(ticket *tunnel.Ticket, transport tunnel.StreamTransport) *RemoteSession {
	return NewRemoteSessionWithOptions(ticket, transport, RemoteSessionOptions{})
}

// NewRemoteSessionWithOptions builds a caller-side LeaseSession with terminal-notice hooks.
func NewRemoteSessionWithOptions(ticket *tunnel.Ticket, transport tunnel.StreamTransport, opts RemoteSessionOptions) *RemoteSession {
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
	sess, _ := transport.(tunnel.LeaseLink)
	rs := &RemoteSession{
		meta:           meta,
		hostPub:        append(ed25519.PublicKey(nil), ticket.HostPubKey...),
		callerPub:      append([]byte(nil), ticket.CallerPubKey...),
		grantDigest:    append([]byte(nil), ticket.GrantDigest...),
		transport:      transport,
		session:        sess,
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
		relayScreen:    opts.RelayScreen,
		nowFn:          opts.Now,
	}
	if sess != nil {
		sess.SetScreenStats(func() (uint64, uint64, uint64, uint64, uint64, bool) {
			return screenTrackerSnapshot(&rs.screen, rs.screenBudgetHit.Load())
		})
		sess.SetHandlers(
			func(notice tunnel.TerminalNotice) {
				if notice.Op != tunnel.CtlTypeOwnerRevoked {
					return
				}
				if notice.LeaseID != rs.meta.LeaseID || notice.Fence != rs.meta.Fence {
					return
				}
				rs.termMu.Lock()
				first := rs.termNotice == nil
				if first {
					cp := notice
					rs.termNotice = &cp
				}
				cb := rs.onOwnerRevoked
				rs.termMu.Unlock()
				if first && cb != nil {
					cb(notice)
				}
			},
			nil,
			nil,
			nil,
		)
	}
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
	if r.session != nil {
		if sn, ok := r.session.TerminalNotice(); ok && sn.Op == tunnel.CtlTypeOwnerRevoked {
			return sn, true
		}
	}
	return tunnel.TerminalNotice{}, false
}

// RecordCause sets the authoritative CloseCause on the underlying Session.
func (r *RemoteSession) RecordCause(cause tunnel.CloseCause, phase tunnel.ClosePhase) {
	if r != nil && r.session != nil {
		r.session.RecordCause(cause, phase)
	}
}

// CloseReport returns the zero-secret CloseReport from the underlying Session.
func (r *RemoteSession) CloseReport() tunnel.CloseReport {
	if r == nil || r.session == nil {
		return tunnel.CloseReport{Cause: tunnel.CauseTransportError, Phase: tunnel.PhaseTeardown}.Sanitized()
	}
	return r.session.CloseReport()
}

// Path returns the session's negotiated path label (`relay`, `direct_lan`, `direct_p2p`, `turn_udp`).
func (r *RemoteSession) Path() tunnel.PathKind {
	if r == nil || r.session == nil {
		return tunnel.PathRelay
	}
	return r.session.Path()
}

// NotifyCallerReleased sends an authenticated, generation-bound caller_released
// message on the independent ctl lane BEFORE closing the transport (spec §5.3).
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
	if r.session == nil {
		return envelope.New(envelope.CodeInternal, "remote session has no ctl lane")
	}
	return r.session.SendTerminal(ctx, tunnel.CtlTypeCallerReleased, tunnel.CauseCallerReleased)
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
			if herr != nil || hdr.Cap != tunnel.CapADB || hdr.Kind != tunnel.StreamData ||
				hdr.Dir != tunnel.DirHostToCaller || hdr.Epoch != session.Epoch || !r.ticket.Grants(tunnel.CapADB) {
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
		r.screen.mu.Lock()
		lane := retireScreenTrackerActiveLocked(&r.screen)
		r.screen.mu.Unlock()
		if lane != nil {
			_ = lane.Close()
		}
		r.acceptCancel()
		r.cancel()
		close(r.done)
		err = r.transport.Close()
	})
	r.wg.Wait()
	return err
}

// MarkScreenBudgetHit records that the remote host ended the screen session
// with screen_budget_exhausted so CloseReport reflects it without secrets.
func (r *RemoteSession) MarkScreenBudgetHit() {
	if r != nil {
		r.screenBudgetHit.Store(true)
	}
}

// CarrierChanged forwards the lease link's carrier notification (it
// implements screen.CarrierNotifier): the channel closes once the carrier
// serving at the call is replaced, so a suspended screen proxy reopens on
// the replacement at once instead of after its backoff (spec §12 glitch
// budget). A session without a multi-carrier link returns nil.
func (r *RemoteSession) CarrierChanged() <-chan struct{} {
	if r == nil {
		return nil
	}
	if l, ok := r.session.(interface{ CarrierChanged() <-chan struct{} }); ok {
		return l.CarrierChanged()
	}
	return nil
}

// OpenScreen executes the `open_screen` tunnel RPC and establishes the
// dedicated screen lane: two typed native QUIC streams on direct, or the
// video-only `/v1/data?channel=v1-<gen>` WebSocket plus the ctl lane's
// screen class for input and acks on relay (NO smux).
func (r *RemoteSession) OpenScreen(ctx context.Context, req tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	// The carrier this lane is opened on: a stall of its input direction
	// ends that carrier only (codex S2-6, S2-12). A crossing before the
	// reply leaves an older epoch, whose report is then ignored.
	var onStalled func()
	if l, ok := r.session.(interface {
		Epoch() uint64
		DeclareCarrierLostAt(uint64)
	}); ok {
		epoch := l.Epoch()
		onStalled = func() { l.DeclareCarrierLostAt(epoch) }
	}
	if r == nil {
		return nil, envelope.New(envelope.CodeInternal, "nil remote session")
	}
	resp, err := remoteUnaryRPC(r, ctx, rpcRequest{
		Op:           "open_screen",
		MaxSize:      req.MaxSize,
		MaxFPS:       req.MaxFPS,
		VideoBitRate: req.VideoBitRate,
	})
	if err != nil {
		if envelope.As(err).Code == envelope.CodeScreenBudgetExhausted {
			r.screenBudgetHit.Store(true)
		}
		return nil, err
	}

	dialCtx, cancelDial := context.WithCancel(ctx)
	defer cancelDial()
	if r.ctx != nil {
		stopOnSession := context.AfterFunc(r.ctx, cancelDial)
		defer stopOnSession()
	}

	var (
		videoEnc tunnel.ScreenConn
		inputEnc tunnel.ScreenConn
	)
	switch resp.ScreenMode {
	case tunnel.ScreenModeDirect:
		sm := r.session.ScreenMux()
		if sm == nil {
			return nil, envelope.New(envelope.CodeCapabilityUnsupported, "session does not support direct QUIC screen streams")
		}
		videoEnc, inputEnc, err = sm.OpenScreenStreams(dialCtx, resp.ScreenGen)
		if err != nil {
			return nil, err
		}
	case tunnel.ScreenModeRelay:
		if r.relayScreen == nil {
			return nil, envelope.New(envelope.CodeInternal, "relay screen dialer not configured on caller session")
		}
		now := time.Now()
		if r.nowFn != nil {
			now = r.nowFn()
		}
		// Input and acks ride the ctl lane (v0.9.0 spec §12); register the
		// generation before the video lane so no host ack is dropped.
		ctlIn, cerr := r.session.OpenCtlScreenConn(resp.ScreenGen)
		if cerr != nil {
			return nil, cerr
		}
		enc, derr := r.relayScreen.DialVideo(dialCtx, resp.ScreenChannel, resp.ScreenGen, now)
		if derr != nil {
			_ = ctlIn.Close()
			return nil, derr
		}
		videoEnc = enc
		inputEnc = ctlIn
	default:
		return nil, envelope.New(envelope.CodeInternal, "host returned unknown screen mode %q", resp.ScreenMode)
	}

	lane := &tunnel.ScreenLane{
		Video:        videoEnc,
		Input:        inputEnc,
		Mode:         resp.ScreenMode,
		Path:         r.Path(),
		Channel:      resp.ScreenChannel,
		Gen:          resp.ScreenGen,
		Rights:       resp.ScreenRights,
		MaxSize:      resp.MaxSize,
		MaxFPS:       resp.MaxFPS,
		VideoBitRate: resp.VideoBitRate,
		OnStalled:    onStalled,
	}

	r.screen.mu.Lock()
	prev := retireScreenTrackerActiveLocked(&r.screen)
	r.screen.active = lane
	r.screen.sessions++
	r.screen.mu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}
	return lane, nil
}

func remoteUnaryRPC(r *RemoteSession, ctx context.Context, req rpcRequest) (rpcResponse, error) {
	req.Fence = r.meta.Fence
	st, err := openRemoteStream(r, ctx, req.Op)
	if err != nil {
		return rpcResponse{}, err
	}
	defer st.Close()

	stopAbort := context.AfterFunc(ctx, func() {
		_ = st.SetDeadline(time.Unix(1, 0))
		_ = st.Close()
	})
	defer stopAbort()

	if err := writeRPC(st, req); err != nil {
		return rpcResponse{}, err
	}
	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil {
		return rpcResponse{}, err
	}
	if !resp.OK {
		return rpcResponse{}, decodeRPCError(resp)
	}
	return resp, nil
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
	st, err := openRemoteStream(r, ctx, "open_service")
	if err != nil {
		return nil, err
	}
	stopAbort := context.AfterFunc(ctx, func() {
		_ = st.SetDeadline(time.Unix(1, 0))
		_ = st.Close()
	})
	if err := writeRPC(st, rpcRequest{
		Op:      "open_service",
		Fence:   r.meta.Fence,
		Service: service,
	}); err != nil {
		stopAbort()
		_ = st.Close()
		return nil, err
	}
	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil {
		stopAbort()
		_ = st.Close()
		return nil, err
	}
	stopAbort()
	if !resp.OK {
		_ = st.Close()
		return nil, decodeRPCError(resp)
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

	st, err := openRemoteStream(r, ctx, "open_reverse")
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

// screenTracker holds cumulative closed+active screen lane counters shared
// by HostSession and RemoteSession.
type screenTracker struct {
	mu       sync.Mutex
	sessions uint64
	active   *tunnel.ScreenLane
	txB      uint64
	rxB      uint64
	txF      uint64
	rxF      uint64
}

func retireScreenTrackerActiveLocked(t *screenTracker) *tunnel.ScreenLane {
	prev := t.active
	t.active = nil
	if prev != nil {
		txB, rxB, txF, rxF := prev.Stats()
		t.txB += txB
		t.rxB += rxB
		t.txF += txF
		t.rxF += rxF
	}
	return prev
}

func screenTrackerSnapshot(t *screenTracker, budgetHit bool) (sessions, txB, rxB, txF, rxF uint64, hit bool) {
	t.mu.Lock()
	sessions, txB, rxB, txF, rxF, hit = t.sessions, t.txB, t.rxB, t.txF, t.rxF, budgetHit
	if t.active != nil {
		atxB, arxB, atxF, arxF := t.active.Stats()
		txB += atxB
		rxB += arxB
		txF += atxF
		rxF += arxF
	}
	t.mu.Unlock()
	return
}

// screenPrepareRun tracks one in-flight tunnel.ScreenPrepareFunc call for a single
// open_screen generation.
type screenPrepareRun struct {
	cancel   context.CancelFunc
	done     chan struct{}
	prepared any
	abort    func()
	err      error
}

// startScreenPrepare launches prepare on a child of parent. It returns nil
// when prepare is nil (legacy ScreenHandler mode).
func startScreenPrepare(parent context.Context, prepare tunnel.ScreenPrepareFunc, info tunnel.ScreenOpenInfo) *screenPrepareRun {
	if prepare == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	run := &screenPrepareRun{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(run.done)
		run.prepared, run.abort, run.err = prepare(ctx, info)
		if run.err != nil {
			run.prepared, run.abort = nil, nil
		}
	}()
	return run
}

// wait blocks until prepare returns and yields its outcome. The prepare
// context stays live so a successful prepared value keeps working for the
// handler that now owns it; call release when the generation ends.
func (r *screenPrepareRun) wait() (any, error) {
	<-r.done
	return r.prepared, r.err
}

// discard cancels an unfinished prepare, waits for it to return, and calls
// abort when it had succeeded. Used on every path where the lane is not
// handed to ScreenPreparedHandler.
func (r *screenPrepareRun) discard() {
	if r == nil {
		return
	}
	r.cancel()
	<-r.done
	if r.err == nil && r.abort != nil {
		r.abort()
	}
}

// release cancels the prepare context once the generation has ended.
func (r *screenPrepareRun) release() {
	if r != nil {
		r.cancel()
	}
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
func openRemoteStream(r *RemoteSession, ctx context.Context, op string) (tunnel.Stream, error) {
	return session.OpenStream(ctx, r.transport, tunnel.DirCallerToHost, opCap(op, r.meta.Profile), tunnel.StreamData)
}
