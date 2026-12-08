package tunnel

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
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

const (
	// callerReleaseAckGrace bounds how long handleCallerReleased lets its tiny
	// {ok:true} ACK flush onto the transport before firing onCallerReleased
	// (whose supervisor calls Revoke and closes the transport). A healthy link
	// flushes in microseconds so Caller sees confirmed=true reliably; a stalled
	// return path still triggers host teardown within 100ms (never holds slot).
	callerReleaseAckGrace = 100 * time.Millisecond
)

// HostSessionOptions configures optional hooks for ServeHostSessionWithOptions.
type HostSessionOptions struct {
	BeforeFirstStream func() error
	// OnCallerReleased is invoked asynchronously outside HostSession's handler
	// WaitGroup when the authenticated caller sends a generation-matching
	// caller_released RPC, so invoking Revoke from the supervisor never deadlocks
	// joining the RPC handler itself (v0.3.0 spec §5).
	OnCallerReleased func(TerminalNotice)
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

// HostSession serves one live HostBridge over a StreamTransport. Revoke()
// executes the unified synchronous host barrier: cancels all in-flight tunnel
// operations and reverse callbacks, closes the transport (joining transport
// goroutines), runs HostBridge.Revoke (access barrier + device reverse cleanup),
// and joins every session handler before returning (spec §4, X1, S1-06).
type HostSession struct {
	bridge    *adbbridge.HostBridge
	transport StreamTransport

	ctx       context.Context
	cancel    context.CancelFunc
	stateMu   sync.Mutex
	closed    bool
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup

	revMu       sync.Mutex
	portLocks   map[uint16]*sync.Mutex
	portCancels map[uint16]context.CancelFunc

	servedStreams     atomic.Uint64
	admissionEnded    atomic.Bool
	callerReleased    atomic.Bool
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
	hs := &HostSession{
		bridge:            bridge,
		transport:         transport,
		ctx:               ctx,
		cancel:            cancel,
		portLocks:         map[uint16]*sync.Mutex{},
		portCancels:       map[uint16]context.CancelFunc{},
		beforeFirstStream: opts.BeforeFirstStream,
		onCallerReleased:  opts.OnCallerReleased,
	}
	hs.wg.Add(2)
	go hs.watchBridgeDone()
	go hs.acceptLoop()
	return hs
}

// EndAdmission stops admitting any new caller device operations immediately
// while leaving the transport briefly open for a best-effort owner_revoked
// intent notice before Revoke closes the transport (v0.3.0 spec §5).
func (h *HostSession) EndAdmission() {
	if h == nil {
		return
	}
	h.admissionEnded.Store(true)
}

// NotifyOwnerRevoked sends a best-effort, bounded, authenticated, generation-bound
// `owner_revoked` intent RPC on the still-open tunnel BEFORE Revoke closes the
// transport. Callers must bound ctx tightly and never hold the slot waiting for
// a peer ACK (v0.3.0 spec §5).
func (h *HostSession) NotifyOwnerRevoked(ctx context.Context, cause, reason string) error {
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
	// Terminal-only bound: if ctx expires while yamux waitForSendErr or stream
	// finalization is stalled, abort the transport (which teardown is about to
	// close anyway) so NotifyOwnerRevoked never exceeds ctx (S2).
	stopAbort := context.AfterFunc(ctx, func() { _ = h.closeTransport() })
	defer stopAbort()

	meta := h.bridge.LeaseInfo()
	st, err := h.transport.OpenStream(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer st.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}

	if cause == "" {
		cause = "owner_revoked"
	}
	if err := writeRPC(st, rpcRequest{
		Op:      "owner_revoked",
		LeaseID: meta.LeaseID,
		Fence:   meta.Fence,
		Cause:   cause,
		Reason:  reason,
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := st.CloseWrite(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Never hold the lease waiting for a peer ACK (v0.3.0 spec §5); proceed
	// straight to host teardown as soon as the notice frame is written.
	return nil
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

func (h *HostSession) closeTransport() error {
	h.closeOnce.Do(func() {
		h.stateMu.Lock()
		h.closed = true
		h.stateMu.Unlock()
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
		_ = h.closeTransport()
	case <-h.ctx.Done():
	}
}

// Revoke executes the full synchronous host barrier across BOTH the tunnel
// session and the underlying HostBridge, guaranteeing every reverse callback,
// tunnel stream handler, and transport handshake goroutine has exited and
// device reverse cleanup has settled before returning (spec §4, S1-06).
func (h *HostSession) Revoke(reason envelope.Code) error {
	_ = h.closeTransport()
	revErr := h.bridge.Revoke(reason)
	h.wg.Wait()
	return revErr
}

// Close closes the tunnel transport and waits for every handler to exit.
func (h *HostSession) Close() error {
	err := h.closeTransport()
	h.wg.Wait()
	return err
}

// UpdateTicket updates the active generation's renewed ticket on the transport
// (e.g. conn-per-stream) so streams opened past the original expiry verify cleanly.
func (h *HostSession) UpdateTicket(tk *Ticket) error {
	if u, ok := h.transport.(TicketUpdater); ok {
		return u.UpdateTicket(tk)
	}
	return nil
}

func (h *HostSession) acceptLoop() {
	defer h.wg.Done()
	for {
		st, err := h.transport.AcceptStream(h.ctx)
		if err != nil {
			return
		}
		h.stateMu.Lock()
		if h.closed {
			h.stateMu.Unlock()
			_ = st.Close()
			return
		}
		h.wg.Add(1)
		h.stateMu.Unlock()
		if h.beforeFirstStream != nil {
			h.firstMu.Lock()
			if !h.firstCommitted {
				if herr := h.beforeFirstStream(); herr != nil {
					h.firstMu.Unlock()
					_ = st.Close()
					_ = h.closeTransport()
					h.wg.Done()
					return
				}
				h.firstCommitted = true
			}
			h.firstMu.Unlock()
		}
		h.servedStreams.Add(1)
		go func(s Stream) {
			defer h.wg.Done()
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

	if req.Op == "caller_released" {
		meta := h.bridge.LeaseInfo()
		if req.LeaseID != meta.LeaseID || req.Fence != meta.Fence {
			_ = writeRPC(st, encodeRPCError(envelope.New(
				envelope.CodeFenceMismatch,
				"caller_released generation (%s,%d) does not match active (%s,%d)",
				req.LeaseID, req.Fence, meta.LeaseID, meta.Fence,
			)))
			return
		}
		h.EndAdmission()
		ackDone := make(chan struct{})
		if h.callerReleased.CompareAndSwap(false, true) {
			if cb := h.onCallerReleased; cb != nil {
				notice := TerminalNotice{
					Op:      "caller_released",
					LeaseID: req.LeaseID,
					Fence:   req.Fence,
					Cause:   "caller_released",
					Reason:  req.Reason,
				}
				// Wait briefly (bounded by callerReleaseAckGrace) for the tiny
				// {ok:true} ACK to flush onto the transport BEFORE firing the
				// supervisor callback (which calls Revoke and closes transport).
				// Runs outside h.wg so Revoke can safely join handleStream, and
				// a stalled return path can never hold the slot hostage.
				go func() {
					t := time.NewTimer(callerReleaseAckGrace)
					defer t.Stop()
					select {
					case <-ackDone:
					case <-t.C:
					}
					cb(notice)
				}()
			}
		}
		_ = writeRPC(st, rpcResponse{OK: true})
		_ = st.CloseWrite()
		close(ackDone)
		return
	}

	if h.admissionEnded.Load() {
		_ = writeRPC(st, encodeRPCError(envelope.New(envelope.CodePreempted, "lease %s is ending; new operations are refused", h.bridge.LeaseInfo().LeaseID)))
		return
	}

	switch req.Op {
	case "device_features":
		feats, err := h.bridge.DeviceFeatures(h.ctx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Features: feats})

	case "device_info":
		info, err := h.bridge.DeviceInfo(h.ctx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, DeviceInfo: &info})

	case "open_service":
		devStream, err := h.bridge.OpenServiceWithFence(h.ctx, req.Fence, req.Service)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		if err := writeRPC(st, rpcResponse{OK: true}); err != nil {
			_ = devStream.Close()
			return
		}
		spliceStreams(h.ctx, st, devStream)

	case "open_reverse":
		h.handleOpenReverse(st, req)

	case "close_reverse":
		h.handleCloseReverse(st, req)

	case "list_reverse":
		ports, err := h.bridge.ListReverse(h.ctx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Ports: ports})

	case "list_devtools":
		targets, err := h.bridge.ListDevToolsTargets(h.ctx)
		if err != nil {
			_ = writeRPC(st, encodeRPCError(err))
			return
		}
		_ = writeRPC(st, rpcResponse{OK: true, Targets: targets})

	case "auth_webview_pid":
		allowed, err := h.bridge.AuthorizeWebViewPID(h.ctx, req.PID)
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

	rpcCtx, rpcCancel := context.WithCancel(h.ctx)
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

	portCtx, portCancel := context.WithCancel(h.ctx)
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
	case <-h.ctx.Done():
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
	err := h.bridge.CloseReverse(h.ctx, req.DevicePort)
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
	if h.closed {
		h.stateMu.Unlock()
		_ = devStream.Close()
		return
	}
	h.wg.Add(1)
	h.stateMu.Unlock()
	defer h.wg.Done()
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

	ctx          context.Context
	cancel       context.CancelFunc
	acceptCtx    context.Context
	acceptCancel context.CancelFunc
	acceptExited chan struct{}
	termWG       sync.WaitGroup
	done         chan struct{}
	closeOnce    sync.Once

	revMu      sync.RWMutex
	revSeq     atomic.Uint64
	reverseCbs map[uint16]reverseRegistration
	portLocks  map[uint16]*sync.Mutex
	wg         sync.WaitGroup

	reportMu sync.RWMutex
	report   *TransportReport
	observer *PathObserver

	termMu         sync.Mutex
	termNotice     *TerminalNotice
	onOwnerRevoked func(TerminalNotice)
}

// RemoteSessionOptions configures optional transport telemetry and host-revoke
// notifications for NewRemoteSessionWithOptions.
type RemoteSessionOptions struct {
	Report         *TransportReport
	Observer       *PathObserver
	OnOwnerRevoked func(TerminalNotice)
}

// Ensure RemoteSession implements adbbridge.LeaseSession at compile time.
var _ adbbridge.LeaseSession = (*RemoteSession)(nil)

// NewRemoteSession builds a caller-side LeaseSession bound to ticket and transport.
func NewRemoteSession(ticket *Ticket, transport StreamTransport) *RemoteSession {
	return NewRemoteSessionWithOptions(ticket, transport, RemoteSessionOptions{})
}

// NewRemoteSessionWithTransport builds a caller-side LeaseSession and attaches
// its negotiated TransportReport and live underlay PathObserver.
func NewRemoteSessionWithTransport(ticket *Ticket, transport StreamTransport, report *TransportReport, observer *PathObserver) *RemoteSession {
	return NewRemoteSessionWithOptions(ticket, transport, RemoteSessionOptions{
		Report:   report,
		Observer: observer,
	})
}

// NewRemoteSessionWithOptions builds a caller-side LeaseSession with full
// transport and terminal-notice hooks.
func NewRemoteSessionWithOptions(ticket *Ticket, transport StreamTransport, opts RemoteSessionOptions) *RemoteSession {
	report := opts.Report
	observer := opts.Observer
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
	var repCopy *TransportReport
	if report != nil {
		cp := *report
		repCopy = &cp
	}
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
		report:         repCopy,
		observer:       observer,
		onOwnerRevoked: opts.OnOwnerRevoked,
	}
	if observer != nil {
		observer.Start(ctx)
	}
	rs.wg.Add(2)
	go rs.watchTransportDone()
	go rs.acceptReverseLoop()
	return rs
}

// TerminalNotice returns the first authenticated, generation-bound owner_revoked
// notice received from the host, if any.
func (r *RemoteSession) TerminalNotice() (TerminalNotice, bool) {
	if r == nil {
		return TerminalNotice{}, false
	}
	r.termMu.Lock()
	defer r.termMu.Unlock()
	if r.termNotice == nil {
		return TerminalNotice{}, false
	}
	return *r.termNotice, true
}

// NotifyCallerReleased sends an authenticated, generation-bound caller_released
// RPC on the still-open tunnel BEFORE closing the transport (v0.3.0 spec §5).
// Returns nil only when the host explicitly acknowledges receipt; any EOF,
// truncated ACK, disconnect, or timeout returns a non-nil error ("release
// unconfirmed") while allowing immediate local teardown.
func (r *RemoteSession) NotifyCallerReleased(ctx context.Context, reason string) error {
	if r == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Terminal-only bound: if ctx expires during a stalled yamux write or ACK
	// wait, close the transport (caller teardown is next) so we never hang.
	stopAbort := context.AfterFunc(ctx, func() { _ = r.transport.Close() })
	defer stopAbort()

	meta := r.LeaseInfo()
	st, err := r.transport.OpenStream(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer st.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}

	if err := writeRPC(st, rpcRequest{
		Op:      "caller_released",
		LeaseID: meta.LeaseID,
		Fence:   meta.Fence,
		Cause:   "caller_released",
		Reason:  reason,
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if err := st.CloseWrite(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	var resp rpcResponse
	if err := readRPC(st, &resp); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if !resp.OK {
		return decodeRPCError(resp)
	}
	return nil
}

// TransportReport returns a snapshot of the negotiated transport report merged
// with all underlay path switches and unknown/mixed intervals observed so far.
func (r *RemoteSession) TransportReport() *TransportReport {
	if r == nil {
		return nil
	}
	r.reportMu.RLock()
	var cp TransportReport
	if r.report != nil {
		cp = *r.report
		cp.UDPSockets = append([]string(nil), r.report.UDPSockets...)
	} else {
		cp.Requested = TransportRelay
		cp.Selected = TransportRelay
	}
	obs := r.observer
	r.reportMu.RUnlock()
	if obs != nil {
		obs.ApplyToReport(&cp)
	}
	return &cp
}

// SampleTransportNow takes one synchronous underlay observation on a live
// direct session before reading its final TransportReport (used before session
// teardown so end-of-transfer path evidence and switches are captured).
func (r *RemoteSession) SampleTransportNow(ctx context.Context) {
	if r == nil {
		return
	}
	r.reportMu.RLock()
	obs := r.observer
	r.reportMu.RUnlock()
	if obs != nil {
		obs.SampleNow(ctx)
	}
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
		// Drain acceptReverseLoop and any in-flight terminal notice reader
		// BEFORE closing r.done so callers observing <-r.Done() deterministically
		// see any authenticated owner_revoked notice via r.TerminalNotice() (S3-1).
		<-r.acceptExited
		r.termWG.Wait()
		r.closeOnce.Do(func() {
			r.acceptCancel()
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
		r.termWG.Add(1)
		go func(s Stream) {
			defer r.wg.Done()
			termDone := false
			finishTerm := func() {
				if !termDone {
					termDone = true
					r.termWG.Done()
				}
			}
			defer finishTerm()

			var req rpcRequest
			if err := readRPC(s, &req); err != nil {
				_ = s.Close()
				return
			}
			if req.Op == "owner_revoked" {
				if req.LeaseID != r.meta.LeaseID || req.Fence != r.meta.Fence {
					finishTerm()
					_ = writeRPC(s, encodeRPCError(envelope.New(envelope.CodeFenceMismatch, "owner_revoked generation mismatch")))
					_ = s.Close()
					return
				}
				notice := TerminalNotice{
					Op:      "owner_revoked",
					LeaseID: req.LeaseID,
					Fence:   req.Fence,
					Cause:   req.Cause,
					Reason:  req.Reason,
				}
				if notice.Cause == "" {
					notice.Cause = "owner_revoked"
				}
				r.termMu.Lock()
				first := r.termNotice == nil
				if first {
					cp := notice
					r.termNotice = &cp
				}
				cb := r.onOwnerRevoked
				r.termMu.Unlock()
				finishTerm()
				if dr, ok := r.transport.(eofDrainReleaser); ok {
					dr.releaseEOFDrain()
				}
				if first && cb != nil {
					go cb(notice)
				}
				_ = writeRPC(s, rpcResponse{OK: true})
				_ = s.Close()
				return
			}
			finishTerm()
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

// UpdateTicket attaches a host-signed renewed Ticket onto an already-connected
// RemoteSession so both yamux and conn-per-stream sessions seamlessly continue
// opening streams past the initial deadline (S2-07).
func (r *RemoteSession) UpdateTicket(tk *Ticket, now time.Time) error {
	if err := VerifyTicket(tk, r.hostPub, now); err != nil {
		return err
	}
	r.metaMu.RLock()
	sameGen := tk.LeaseID == r.meta.LeaseID && tk.Fence == r.meta.Fence && tk.Slot == r.meta.Slot
	r.metaMu.RUnlock()
	if !sameGen ||
		subtle.ConstantTimeCompare(tk.CallerPubKey, r.callerPub) != 1 ||
		subtle.ConstantTimeCompare(tk.GrantDigest, r.grantDigest) != 1 {
		return envelope.New(envelope.CodeApprovalBindingFailed, "renewed ticket does not match attached session")
	}
	if u, ok := r.transport.(TicketUpdater); ok {
		if err := u.UpdateTicket(tk); err != nil {
			return err
		}
	}
	r.metaMu.Lock()
	r.meta.ExpiresAt = time.Unix(tk.ExpiresAtUnix, 0).UTC()
	r.metaMu.Unlock()
	return nil
}

func (r *RemoteSession) Done() <-chan struct{} { return r.done }

func (r *RemoteSession) Close() error {
	var err error
	r.closeOnce.Do(func() {
		r.acceptCancel()
		r.cancel()
		if r.observer != nil {
			r.observer.Stop()
		}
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
