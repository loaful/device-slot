package tunnel

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

const (
	maxRPCHeaderBytes       = 64 * 1024
	reverseReconcileTimeout = 5 * time.Second
)

type rpcRequest struct {
	Op         string `json:"op"`
	LeaseID    string `json:"lease_id,omitempty"`
	Fence      uint64 `json:"fence"`
	Service    string `json:"service,omitempty"`
	DevicePort uint16 `json:"device_port,omitempty"`
	PID        int    `json:"pid,omitempty"`
	Cause      string `json:"cause,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

type rpcResponse struct {
	OK         bool                       `json:"ok"`
	Code       envelope.Code              `json:"code,omitempty"`
	Message    string                     `json:"message,omitempty"`
	Service    string                     `json:"service,omitempty"`
	Reason     string                     `json:"reason,omitempty"`
	Features   []string                   `json:"features,omitempty"`
	DeviceInfo *adbbridge.DeviceInfo      `json:"device_info,omitempty"`
	Ports      []uint16                   `json:"ports,omitempty"`
	Targets    []adbbridge.DevToolsTarget `json:"targets,omitempty"`
	Allowed    bool                       `json:"allowed,omitempty"`
}

// TerminalNotice is an authenticated, generation-bound terminal intent message
// sent on the still-open E2EE tunnel (`caller_released` from Caller to Host, or
// `owner_revoked` from Host to Caller, v0.3.0 spec §5).
type TerminalNotice struct {
	Op      string `json:"op"`
	LeaseID string `json:"lease_id"`
	Fence   uint64 `json:"fence"`
	Cause   string `json:"cause,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// HostSessionOptions configures optional hooks for ServeHostSessionWithOptions.
type HostSessionOptions struct {
	BeforeFirstStream func() error
	// OnCallerReleased is invoked asynchronously outside HostSession's handler
	// WaitGroup when the authenticated caller sends a generation-matching
	// caller_released RPC, so invoking Revoke from the supervisor never deadlocks
	// joining the RPC handler itself (v0.3.0 spec §5).
	OnCallerReleased func(TerminalNotice)
	// RequireCommit, when true, rejects any ADB data stream until a
	// generation-matching ctl Commit has been accepted on the Session (spec §4
	// rule 5, G2-A1).
	RequireCommit bool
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
	return writeLengthPrefixed(w, raw)
}

func readRPC(r io.Reader, dst any) error {
	raw, err := readLengthPrefixed(r, maxRPCHeaderBytes)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

// HostSession serves one live HostBridge over a StreamTransport (typically
// *tunnel.Session). RevokeDataBarrier() executes the data-plane revocation
// barrier (closing the data lane, cancelling in-flight ADB handlers, running
// HostBridge.Revoke, and joining data handlers) while leaving the independent
// ctl lane open so NotifyOwnerRevoked() can deliver and await ack for a
// generation-bound owner_revoked notice before Close() tears down ctl (spec §5.3).
type HostSession struct {
	bridge    *adbbridge.HostBridge
	transport StreamTransport
	session   *Session

	ctx        context.Context
	cancel     context.CancelFunc
	dataCtx    context.Context
	dataCancel context.CancelFunc

	stateMu     sync.Mutex
	closed      bool
	dataClosed  bool
	inBarrier   atomic.Bool
	barrierOnce sync.Once
	barrierErr  error
	closeOnce   sync.Once
	closeErr    error
	dataWG      sync.WaitGroup
	wg          sync.WaitGroup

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
	onCallerReleased  func(TerminalNotice)
}

// ServeHostSession starts serving bridge over transport in background
// goroutines. Call Revoke() or Close() to tear down synchronously.
func ServeHostSession(bridge *adbbridge.HostBridge, transport StreamTransport) *HostSession {
	return ServeHostSessionWithOptions(bridge, transport, HostSessionOptions{})
}

// ServeHostSessionWithHook starts serving bridge over transport and invokes
// beforeFirstStream (if non-nil) synchronously before serving the first logical
// stream. Returning a non-nil error rejects the stream and closes transport so
// a retiring candidate session can never execute work after handoff.
func ServeHostSessionWithHook(bridge *adbbridge.HostBridge, transport StreamTransport, beforeFirstStream func() error) *HostSession {
	return ServeHostSessionWithOptions(bridge, transport, HostSessionOptions{BeforeFirstStream: beforeFirstStream})
}

// ServeHostSessionWithOptions starts serving bridge over transport with optional
// first-stream and caller-release callbacks.
func ServeHostSessionWithOptions(bridge *adbbridge.HostBridge, transport StreamTransport, opts HostSessionOptions) *HostSession {
	ctx, cancel := context.WithCancel(context.Background())
	dataCtx, dataCancel := context.WithCancel(ctx)
	sess, _ := transport.(*Session)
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
	}
	if sess != nil {
		// Synchronous pre-ack hook ensures EndAdmission is already true BEFORE
		// terminal_ack is written back on ctl for caller_released (G2-A2).
		sess.SetTerminalSyncHook(func(notice TerminalNotice) {
			if notice.Op != CtlTypeCallerReleased {
				return
			}
			meta := hs.bridge.LeaseInfo()
			if notice.LeaseID != meta.LeaseID || notice.Fence != meta.Fence {
				return
			}
			hs.EndAdmission()
		})
		sess.SetHandlers(
			func(notice TerminalNotice) {
				if notice.Op != CtlTypeCallerReleased {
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
	hs.wg.Add(1)
	hs.dataWG.Add(1)
	go hs.watchBridgeDone()
	go hs.acceptLoop()
	return hs
}

// EndAdmission stops admitting any new caller device operations immediately
// (spec §5.3 step 1).
func (h *HostSession) EndAdmission() {
	if h == nil {
		return
	}
	h.admissionEnded.Store(true)
}

// RecordCause sets the authoritative CloseCause on the underlying Session.
func (h *HostSession) RecordCause(cause CloseCause, phase ClosePhase) {
	if h != nil && h.session != nil {
		h.session.RecordCause(cause, phase)
	}
}

// CloseReport returns the zero-secret CloseReport from the underlying Session.
func (h *HostSession) CloseReport() CloseReport {
	if h == nil || h.session == nil {
		return CloseReport{Cause: CauseTransportError, Phase: PhaseTeardown}.Sanitized()
	}
	return h.session.CloseReport()
}

// RevokeDataBarrier executes spec §5.3 step 2: stops new admission, closes ONLY
// the data lane (leaving ctl open), cancels all in-flight data/reverse handlers,
// runs HostBridge.Revoke (device access barrier + reverse cleanup), and waits
// for every data handler to exit before returning.
func (h *HostSession) RevokeDataBarrier(reason envelope.Code) error {
	if h == nil {
		return nil
	}
	h.EndAdmission()
	h.barrierOnce.Do(func() {
		h.inBarrier.Store(true)
		h.closeDataLane()
		h.barrierErr = h.bridge.Revoke(reason)
		h.dataWG.Wait()
	})
	return h.barrierErr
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
	c := CloseCause(cause)
	if !c.Valid() {
		c = CauseOwnerRevoked
	}
	return h.session.SendTerminal(ctx, CtlTypeOwnerRevoked, c)
}

// ServedStreams returns the number of logical tunnel streams accepted by h.
func (h *HostSession) ServedStreams() uint64 {
	if h == nil {
		return 0
	}
	return h.servedStreams.Load()
}

func (h *HostSession) lockPort(port uint16) func() {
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

func (h *HostSession) setPortCancel(port uint16, cancel context.CancelFunc) {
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

func (h *HostSession) closeDataLane() {
	h.stateMu.Lock()
	if h.dataClosed {
		h.stateMu.Unlock()
		return
	}
	h.dataClosed = true
	h.stateMu.Unlock()

	h.dataCancel()
	h.revMu.Lock()
	for p, c := range h.portCancels {
		c()
		delete(h.portCancels, p)
	}
	h.revMu.Unlock()
	if h.session != nil {
		_ = h.session.CloseDataLane()
	}
}

func (h *HostSession) closeTransport() error {
	h.closeOnce.Do(func() {
		h.stateMu.Lock()
		h.closed = true
		h.dataClosed = true
		h.stateMu.Unlock()
		h.dataCancel()
		h.cancel()
		h.revMu.Lock()
		for p, c := range h.portCancels {
			c()
			delete(h.portCancels, p)
		}
		h.revMu.Unlock()
		h.closeErr = h.transport.Close()
	})
	return h.closeErr
}

func (h *HostSession) watchBridgeDone() {
	defer h.wg.Done()
	select {
	case <-h.bridge.Done():
		if h.inBarrier.Load() {
			// RevokeDataBarrier is running: keep ctl open for NotifyOwnerRevoked.
			h.closeDataLane()
		} else {
			_ = h.closeTransport()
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
	_ = h.closeTransport()
	h.dataWG.Wait()
	h.wg.Wait()
	return revErr
}

// Close closes the tunnel transport (both data and ctl lanes) and waits for
// every handler to exit.
func (h *HostSession) Close() error {
	err := h.closeTransport()
	h.dataWG.Wait()
	h.wg.Wait()
	return err
}

func (h *HostSession) acceptLoop() {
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
					_ = h.closeTransport()
					h.dataWG.Done()
					return
				}
				h.firstCommitted = true
			}
			h.firstMu.Unlock()
		}
		h.servedStreams.Add(1)
		go func(s Stream) {
			defer h.dataWG.Done()
			h.handleStream(s)
		}(st)
	}
}

func (h *HostSession) handleStream(st Stream) {
	defer st.Close()
	var req rpcRequest
	if err := readRPC(st, &req); err != nil {
		return
	}
	if req.Fence != h.bridge.Fence() {
		_ = writeRPC(st, encodeRPCError(envelope.New(
			envelope.CodeFenceMismatch,
			"presented fence %d does not match active fence %d",
			req.Fence, h.bridge.Fence(),
		)))
		return
	}

	if h.admissionEnded.Load() {
		_ = writeRPC(st, encodeRPCError(envelope.New(envelope.CodePreempted, "lease %s is ending; new operations are refused", h.bridge.LeaseInfo().LeaseID)))
		return
	}
	if h.requireCommit {
		if h.session == nil {
			_ = writeRPC(st, encodeRPCError(envelope.New(envelope.CodeGuardRefused, "lease %s requires ctl commit before device operations", h.bridge.LeaseInfo().LeaseID)))
			return
		}
		if _, _, ok := h.session.Committed(); !ok {
			_ = writeRPC(st, encodeRPCError(envelope.New(envelope.CodeGuardRefused, "lease %s is not committed yet; send ctl commit before opening streams", h.bridge.LeaseInfo().LeaseID)))
			return
		}
	}

	switch req.Op {
	case "device_features":
		feats, err := h.bridge.DeviceFeatures(h.dataCtx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Features: feats})

	case "device_info":
		info, err := h.bridge.DeviceInfo(h.dataCtx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, DeviceInfo: &info})

	case "open_service":
		devStream, err := h.bridge.OpenServiceWithFence(h.dataCtx, req.Fence, req.Service)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		if err := writeRPC(st, rpcResponse{OK: true}); err != nil {
			_ = devStream.Close()
			return
		}
		spliceStreams(h.dataCtx, st, devStream)

	case "open_reverse":
		h.handleOpenReverse(st, req)

	case "close_reverse":
		h.handleCloseReverse(st, req)

	case "list_reverse":
		ports, err := h.bridge.ListReverse(h.dataCtx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Ports: ports})

	case "list_devtools":
		targets, err := h.bridge.ListDevToolsTargets(h.dataCtx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Targets: targets})

	case "auth_webview_pid":
		allowed, err := h.bridge.AuthorizeWebViewPID(h.dataCtx, req.PID)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Allowed: allowed})

	default:
		_ = writeRPC(st, encodeRPCError(envelope.New(envelope.CodeInvalidInput, "unknown tunnel op %q", req.Op)))
	}
}

// handleOpenReverse executes a serialized, 2-step committed reverse registration:
//   - Watches st for early caller cancellation/EOF so in-flight device
//     registration cancels and reconciles immediately.
//   - After HostBridge.OpenReverseWithFence succeeds, writes {ok:true} and
//     waits for the caller's commit ACK on st. If the caller disconnected or
//     cancelled before committing, Host rolls back via CloseReverse BEFORE
//     releasing the per-port lock so no orphaned device mapping can survive
//     and any unconfirmed cleanup parks cleanup_pending (S1-01).
func (h *HostSession) handleOpenReverse(st Stream, req rpcRequest) {
	unlock := h.lockPort(req.DevicePort)
	defer unlock()

	rpcCtx, rpcCancel := context.WithCancel(h.dataCtx)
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
		h.handleReverseAccept(portCtx, req.DevicePort, devStream)
	})
	if err != nil {
		portCancel()
		_ = writeRPC(st, encodeRPCError(err))
		_ = st.Close()
		<-commitCh
		return
	}

	h.setPortCancel(req.DevicePort, portCancel)
	if werr := writeRPC(st, rpcResponse{OK: true}); werr != nil {
		_ = st.Close()
		<-commitCh
		h.setPortCancel(req.DevicePort, nil)
		_ = h.bridge.CloseReverse(context.Background(), req.DevicePort)
		return
	}

	var committed bool
	select {
	case committed = <-commitCh:
	case <-h.dataCtx.Done():
		_ = st.Close()
		committed = <-commitCh
	}
	if !committed {
		// Caller cancelled/disconnected before committing: roll back on the
		// device synchronously before releasing the per-port lock (S1-01).
		h.setPortCancel(req.DevicePort, nil)
		_ = h.bridge.CloseReverse(context.Background(), req.DevicePort)
		return
	}
	// Send final commit confirmation so the caller only reports success once
	// the host has recorded the commit (S1-01).
	_ = writeRPC(st, rpcResponse{OK: true})
}

func (h *HostSession) handleCloseReverse(st Stream, req rpcRequest) {
	unlock := h.lockPort(req.DevicePort)
	defer unlock()

	h.setPortCancel(req.DevicePort, nil)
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

func (h *HostSession) handleReverseAccept(portCtx context.Context, devicePort uint16, devStream io.ReadWriteCloser) {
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

	if h.bridge.IsRevoked() {
		return
	}
	openCtx, cancel := context.WithTimeout(portCtx, 10*time.Second)
	st, err := h.transport.OpenStream(openCtx)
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
	transport   StreamTransport
	session     *Session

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
	termNotice     *TerminalNotice
	onOwnerRevoked func(TerminalNotice)
}

// RemoteSessionOptions configures optional host-revoke notifications for
// NewRemoteSessionWithOptions.
type RemoteSessionOptions struct {
	OnOwnerRevoked func(TerminalNotice)
}

// Ensure RemoteSession implements adbbridge.LeaseSession at compile time.
var _ adbbridge.LeaseSession = (*RemoteSession)(nil)

// NewRemoteSession builds a caller-side LeaseSession bound to ticket and transport.
func NewRemoteSession(ticket *Ticket, transport StreamTransport) *RemoteSession {
	return NewRemoteSessionWithOptions(ticket, transport, RemoteSessionOptions{})
}

// NewRemoteSessionWithOptions builds a caller-side LeaseSession with terminal-notice hooks.
func NewRemoteSessionWithOptions(ticket *Ticket, transport StreamTransport, opts RemoteSessionOptions) *RemoteSession {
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
		Profile:          ticket.Capabilities.Profile,
		ExpiresAt:        time.Unix(ticket.ExpiresAtUnix, 0).UTC(),
		TransportID:      tid,
		DeviceProps:      props,
		EnrolledPackages: append([]string(nil), ticket.Capabilities.EnrolledPackages...),
	}
	ctx, cancel := context.WithCancel(context.Background())
	acceptCtx, acceptCancel := context.WithCancel(context.Background())
	sess, _ := transport.(*Session)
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
	}
	if sess != nil {
		sess.SetHandlers(
			func(notice TerminalNotice) {
				if notice.Op != CtlTypeOwnerRevoked {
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
	go rs.watchTransportDone()
	go rs.acceptReverseLoop()
	return rs
}

// TerminalNotice returns the first authenticated, generation-bound owner_revoked
// notice received from the host over the ctl lane, if any.
func (r *RemoteSession) TerminalNotice() (TerminalNotice, bool) {
	if r == nil {
		return TerminalNotice{}, false
	}
	r.termMu.Lock()
	n := r.termNotice
	r.termMu.Unlock()
	if n != nil {
		return *n, true
	}
	if r.session != nil {
		if sn, ok := r.session.TerminalNotice(); ok && sn.Op == CtlTypeOwnerRevoked {
			return sn, true
		}
	}
	return TerminalNotice{}, false
}

// RecordCause sets the authoritative CloseCause on the underlying Session.
func (r *RemoteSession) RecordCause(cause CloseCause, phase ClosePhase) {
	if r != nil && r.session != nil {
		r.session.RecordCause(cause, phase)
	}
}

// CloseReport returns the zero-secret CloseReport from the underlying Session.
func (r *RemoteSession) CloseReport() CloseReport {
	if r == nil || r.session == nil {
		return CloseReport{Cause: CauseTransportError, Phase: PhaseTeardown}.Sanitized()
	}
	return r.session.CloseReport()
}

// Path returns the session's negotiated path label (`relay`, `direct_lan`, `direct_p2p`).
func (r *RemoteSession) Path() PathKind {
	if r == nil || r.session == nil {
		return PathRelay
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
	return r.session.SendTerminal(ctx, CtlTypeCallerReleased, CauseCallerReleased)
}

func (r *RemoteSession) lockPort(port uint16) func() {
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

func (r *RemoteSession) watchTransportDone() {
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

func (r *RemoteSession) acceptReverseLoop() {
	defer r.wg.Done()
	defer close(r.acceptExited)
	for {
		st, err := r.transport.AcceptStream(r.acceptCtx)
		if err != nil {
			return
		}
		r.wg.Add(1)
		go func(s Stream) {
			defer r.wg.Done()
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
		r.acceptCancel()
		r.cancel()
		close(r.done)
		err = r.transport.Close()
	})
	r.wg.Wait()
	return err
}

func (r *RemoteSession) doUnaryRPC(ctx context.Context, req rpcRequest) (rpcResponse, error) {
	req.Fence = r.meta.Fence
	st, err := r.transport.OpenStream(ctx)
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

func (r *RemoteSession) DeviceFeatures(ctx context.Context) ([]string, error) {
	resp, err := r.doUnaryRPC(ctx, rpcRequest{Op: "device_features"})
	if err != nil {
		return nil, err
	}
	return resp.Features, nil
}

func (r *RemoteSession) DeviceInfo(ctx context.Context) (adbbridge.DeviceInfo, error) {
	resp, err := r.doUnaryRPC(ctx, rpcRequest{Op: "device_info"})
	if err != nil {
		return adbbridge.DeviceInfo{}, err
	}
	if resp.DeviceInfo == nil {
		return adbbridge.DeviceInfo{}, envelope.New(envelope.CodeInternal, "host returned empty device_info payload")
	}
	return *resp.DeviceInfo, nil
}

func (r *RemoteSession) OpenService(ctx context.Context, service string) (io.ReadWriteCloser, error) {
	st, err := r.transport.OpenStream(ctx)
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

func (r *RemoteSession) deleteReverseIfGen(devicePort uint16, gen uint64) {
	r.revMu.Lock()
	if cur, ok := r.reverseCbs[devicePort]; ok && cur.gen == gen {
		delete(r.reverseCbs, devicePort)
	}
	r.revMu.Unlock()
}

// reconcileReverse asks the host (serialized behind any in-flight open_reverse
// rollback on the host) to confirm devicePort is clean or return cleanup_pending.
func (r *RemoteSession) reconcileReverse(devicePort uint16) error {
	if r.ctx.Err() != nil {
		return nil
	}
	recCtx, cancel := context.WithTimeout(r.ctx, reverseReconcileTimeout)
	defer cancel()
	_, err := r.doUnaryRPC(recCtx, rpcRequest{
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
	unlock := r.lockPort(devicePort)
	defer unlock()

	gen := r.revSeq.Add(1)
	r.revMu.Lock()
	if _, exists := r.reverseCbs[devicePort]; exists {
		r.revMu.Unlock()
		return envelope.New(envelope.CodeAlreadyLeased, "reverse device port %d already registered", devicePort)
	}
	r.reverseCbs[devicePort] = reverseRegistration{gen: gen, cb: onAccept}
	r.revMu.Unlock()

	st, err := r.transport.OpenStream(ctx)
	if err != nil {
		r.deleteReverseIfGen(devicePort, gen)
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
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}

	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	if !resp.OK {
		stopAbort()
		_ = st.Close()
		r.deleteReverseIfGen(devicePort, gen)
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
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return ctx.Err()
	}
	if err := writeRPC(st, rpcResponse{OK: true}); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	var finalResp rpcResponse
	if err := readRPC(st, &finalResp); err != nil {
		stopAbort()
		_ = st.Close()
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return err
	}
	stopAbort()
	_ = st.Close()
	if !finalResp.OK {
		recErr := r.reconcileReverse(devicePort)
		r.deleteReverseIfGen(devicePort, gen)
		if recErr != nil {
			return recErr
		}
		return decodeRPCError(finalResp)
	}
	return nil
}

func (r *RemoteSession) CloseReverse(ctx context.Context, devicePort uint16) error {
	unlock := r.lockPort(devicePort)
	defer unlock()

	_, err := r.doUnaryRPC(ctx, rpcRequest{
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
	resp, err := r.doUnaryRPC(ctx, rpcRequest{Op: "list_reverse"})
	if err != nil {
		return nil, err
	}
	return resp.Ports, nil
}

func (r *RemoteSession) ListDevToolsTargets(ctx context.Context) ([]adbbridge.DevToolsTarget, error) {
	resp, err := r.doUnaryRPC(ctx, rpcRequest{Op: "list_devtools"})
	if err != nil {
		return nil, err
	}
	return resp.Targets, nil
}

func (r *RemoteSession) AuthorizeWebViewPID(ctx context.Context, pid int) (bool, error) {
	resp, err := r.doUnaryRPC(ctx, rpcRequest{Op: "auth_webview_pid", PID: pid})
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
