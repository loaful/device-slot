package session

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Epoch is the only carrier epoch v0.9.0 Goal 01 runs: a lease commits
// exactly one carrier (v0.9.0 spec §6, single epoch).
const Epoch uint64 = 1

// streamHeaderTimeout bounds how long an accepted stream may take to send
// its header before it is dropped.
const streamHeaderTimeout = 10 * time.Second

// Handler serves one admitted stream of a capability. It runs under a
// writer permit of the lease gate; the stream is closed when it returns.
type Handler func(ctx context.Context, h tunnel.StreamHeader, st tunnel.Stream)

// RefuseFunc answers a stream refused after its header was read, so the
// opener learns why (reason is an envelope error). It runs without a gate
// permit and must never reach the device.
type RefuseFunc func(h tunnel.StreamHeader, st tunnel.Stream, reason error)

// Dispatcher routes accepted streams to capability handlers by their typed
// header (v0.9.0 spec §4). It is default-deny: a stream is served only when
// its header names a capability the ticket grants, a handler is registered
// for it, its direction is the inbound one, and the gate admits it. Drivers
// register handlers; they never see a stream the dispatcher refused.
type Dispatcher struct {
	gate    *Gate
	granted func(tunnel.CapID) bool
	inbound tunnel.StreamDir

	mu       sync.RWMutex
	handlers map[tunnel.CapID]Handler
	refuse   RefuseFunc

	wg      sync.WaitGroup
	refused atomic.Uint64
	served  atomic.Uint64
}

// NewDispatcher builds a dispatcher for streams arriving in direction
// inbound. granted is the ticket's grant predicate (nil grants nothing);
// gate, when non-nil, must admit every stream before its handler runs.
func NewDispatcher(gate *Gate, granted func(tunnel.CapID) bool, inbound tunnel.StreamDir) *Dispatcher {
	return &Dispatcher{gate: gate, granted: granted, inbound: inbound, handlers: map[tunnel.CapID]Handler{}}
}

// Handle registers h for capability c. Registering a capability outside the
// closed set fails; registering one the ticket does not grant is allowed
// (its streams are refused at accept).
func (d *Dispatcher) Handle(c tunnel.CapID, h Handler) error {
	if !tunnel.ValidCapID(c) || h == nil {
		return envelope.New(envelope.CodeInternal, "cannot register a handler for capability %q", c)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, dup := d.handlers[c]; dup {
		return envelope.New(envelope.CodeInternal, "capability %q already has a handler", c)
	}
	d.handlers[c] = h
	return nil
}

// SetRefuse installs fn to answer refused streams whose header was valid.
// Without it a refused stream is closed with nothing written.
func (d *Dispatcher) SetRefuse(fn RefuseFunc) {
	d.mu.Lock()
	d.refuse = fn
	d.mu.Unlock()
}

// Refused counts streams refused before any handler ran.
func (d *Dispatcher) Refused() uint64 { return d.refused.Load() }

// Served counts streams handed to a handler.
func (d *Dispatcher) Served() uint64 { return d.served.Load() }

// Dispatch reads st's header and serves it, or refuses it: a malformed
// header closes st with nothing written; a valid one is answered by the
// RefuseFunc, if any. It returns when the handler returns and always closes
// st.
func (d *Dispatcher) Dispatch(ctx context.Context, st tunnel.Stream) {
	defer st.Close()
	_ = st.SetDeadline(time.Now().Add(streamHeaderTimeout))
	h, err := tunnel.ReadStreamHeader(st)
	if err != nil {
		d.refused.Add(1)
		return
	}
	_ = st.SetDeadline(time.Time{})
	d.mu.RLock()
	handler, refuse := d.handlers[h.Cap], d.refuse
	d.mu.RUnlock()
	refused := func(reason error) {
		d.refused.Add(1)
		if refuse != nil {
			refuse(h, st, reason)
		}
	}
	switch {
	case h.Kind != tunnel.StreamData:
		// Screen video/input and ctl traffic never ride the dispatched
		// mux: they have their own typed seams (spec §4).
		refused(envelope.New(envelope.CodeGuardRefused, "stream kind %d is not served by the dispatcher", h.Kind))
		return
	case h.Dir != d.inbound:
		refused(envelope.New(envelope.CodeGuardRefused, "stream direction %d is not accepted here", h.Dir))
		return
	case h.Epoch != streamEpoch(st):
		refused(envelope.New(envelope.CodeFenceMismatch, "stream epoch %d is not the epoch of its carrier", h.Epoch))
		return
	case d.granted == nil || !d.granted(h.Cap):
		refused(envelope.New(envelope.CodeGuardRefused, "capability %s is not granted", h.Cap))
		return
	case handler == nil:
		refused(envelope.New(envelope.CodeGuardRefused, "capability %s is not served", h.Cap))
		return
	}
	var permit Permit
	if d.gate != nil {
		p, err := d.gate.Acquire()
		if err != nil {
			refused(err)
			return
		}
		permit = p
	}
	defer permit.Release()
	d.served.Add(1)
	if cctx := streamContext(st); cctx != nil {
		// The handler's work ends with the carrier the stream rides.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(cctx, cancel)
		defer stop()
	}
	handler(ctx, h, st)
}

// Serve accepts streams from tr and dispatches each on its own goroutine
// until tr or ctx ends, then joins every handler.
func (d *Dispatcher) Serve(ctx context.Context, tr tunnel.StreamTransport) {
	defer d.wg.Wait()
	for {
		st, err := tr.AcceptStream(ctx)
		if err != nil {
			return
		}
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.Dispatch(ctx, st)
		}()
	}
}

var openIDs atomic.Uint64

// OpenStream opens a stream on tr for capability c and writes its header.
func OpenStream(ctx context.Context, tr tunnel.StreamTransport, dir tunnel.StreamDir, c tunnel.CapID, kind tunnel.StreamKind) (tunnel.Stream, error) {
	st, err := tr.OpenStream(ctx)
	if err != nil {
		return nil, err
	}
	// The header names the epoch of the carrier the stream rides.
	h := tunnel.StreamHeader{Epoch: streamEpoch(st), OpenID: openIDs.Add(1), Cap: c, Kind: kind, Dir: dir}
	hdr, err := tunnel.AppendStreamHeader(nil, h)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	if _, err := st.Write(hdr); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}
