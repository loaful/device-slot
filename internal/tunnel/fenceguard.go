package tunnel

import (
	"encoding/binary"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// GuardedRaw is the raw carrier stream a FenceGuard gates: a native QUIC
// stream whose confidentiality and integrity come from the connection's
// mutually pinned TLS 1.3 (v0.9.0 spec §5).
type GuardedRaw interface {
	io.ReadWriteCloser
	CloseWrite() error
	SetDeadline(time.Time) error
}

var _ Stream = (*FenceGuard)(nil)

// FenceGuard is the zero-crypto gate on every stream of the single-layer
// QUIC carrier (v0.9.0 spec §5, §6.2). It checks the lease deadline and the
// live fence before every blocking Read and again after it returns, clearing
// p[:n] and delivering nothing when the second check fails (also when n > 0
// and err != nil), and before every Write. A failed check closes the stream.
// Bytes quic-go has already buffered are therefore never delivered past a
// revocation.
type FenceGuard struct {
	raw           GuardedRaw
	leaseID       string
	fence         uint64
	checkFence    FenceCheck
	checkDeadline DeadlineCheck
	hostPayload   bool

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error

	txBytes, rxBytes atomic.Uint64
}

// FenceGuardConfig names the generation a FenceGuard enforces.
type FenceGuardConfig struct {
	LeaseID       string
	Fence         uint64
	CheckFence    FenceCheck
	CheckDeadline DeadlineCheck
	// HostPayload marks the Host side of a data or screen stream: its
	// payload writes are reported to ObserveHostPayloadWrites.
	HostPayload bool
}

// NewFenceGuard gates raw with cfg.
func NewFenceGuard(raw GuardedRaw, cfg FenceGuardConfig) *FenceGuard {
	return &FenceGuard{
		raw:           raw,
		leaseID:       cfg.LeaseID,
		fence:         cfg.Fence,
		checkFence:    cfg.CheckFence,
		checkDeadline: cfg.CheckDeadline,
		hostPayload:   cfg.HostPayload,
	}
}

func (g *FenceGuard) check() error {
	if g.closed.Load() {
		return io.ErrClosedPipe
	}
	if err := runDeadlineCheck(g.checkDeadline); err != nil {
		_ = g.Close()
		return err
	}
	if g.checkFence != nil {
		if err := g.checkFence(g.leaseID, g.fence); err != nil {
			_ = g.Close()
			return err
		}
	}
	return nil
}

// Read reads from the stream between two gate checks.
func (g *FenceGuard) Read(p []byte) (int, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	n, err := g.raw.Read(p)
	if cerr := g.check(); cerr != nil {
		clear(p[:n])
		return 0, cerr
	}
	if n > 0 {
		g.rxBytes.Add(uint64(n))
	}
	return n, err
}

// Write writes to the stream after a gate check.
func (g *FenceGuard) Write(p []byte) (int, error) {
	if err := g.check(); err != nil {
		return 0, err
	}
	if g.hostPayload && len(p) > 0 {
		if obs := hostPayloadObserver.Load(); obs != nil {
			(*obs)(len(p))
		}
	}
	n, err := g.raw.Write(p)
	if n > 0 {
		g.txBytes.Add(uint64(n))
	}
	return n, err
}

// CloseWrite half-closes the stream (FIN).
func (g *FenceGuard) CloseWrite() error {
	if g.closed.Load() {
		return io.ErrClosedPipe
	}
	return g.raw.CloseWrite()
}

// SetDeadline sets the raw stream's read and write deadlines.
func (g *FenceGuard) SetDeadline(t time.Time) error { return g.raw.SetDeadline(t) }

// Close aborts the stream in both directions.
func (g *FenceGuard) Close() error {
	g.closeOnce.Do(func() {
		g.closed.Store(true)
		g.closeErr = g.raw.Close()
	})
	return g.closeErr
}

// TxBytes and RxBytes count the payload the guard passed.
func (g *FenceGuard) TxBytes() uint64 { return g.txBytes.Load() }
func (g *FenceGuard) RxBytes() uint64 { return g.rxBytes.Load() }

// frameLaneHeader is the length prefix of a FramedLane record.
const frameLaneHeader = 4

// maxFramePayload is the largest record of a FramedLane.
const maxFramePayload = 128 * 1024

// FramedLane carries records on a guarded stream: a big-endian length, then the
// payload. Every byte passes the guard, so a record is delivered only when the
// checks after its last read pass.
type FramedLane struct {
	g    *FenceGuard
	rxMu sync.Mutex
	txMu sync.Mutex
}

// NewFramedLane frames records on g.
func NewFramedLane(g *FenceGuard) *FramedLane { return &FramedLane{g: g} }

// WriteRecord writes one record.
func (l *FramedLane) WriteRecord(payload []byte) error {
	if len(payload) > maxFramePayload {
		return envelope.New(envelope.CodeInvalidInput, "record payload %d exceeds max %d", len(payload), maxFramePayload)
	}
	l.txMu.Lock()
	defer l.txMu.Unlock()
	buf := make([]byte, frameLaneHeader+len(payload))
	binary.BigEndian.PutUint32(buf, uint32(len(payload)))
	copy(buf[frameLaneHeader:], payload)
	_, err := l.g.Write(buf)
	return err
}

// ReadRecord reads one record of at most maxBytes (<= 0: the frame cap).
func (l *FramedLane) ReadRecord(maxBytes int) ([]byte, error) {
	l.rxMu.Lock()
	defer l.rxMu.Unlock()
	var hdr [frameLaneHeader]byte
	if _, err := io.ReadFull(l.g, hdr[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			_ = l.g.Close()
			return nil, envelope.New(envelope.CodeTicketInvalid, "truncated record header")
		}
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(hdr[:]))
	limit := maxFramePayload
	if maxBytes > 0 && maxBytes < limit {
		limit = maxBytes
	}
	if n > limit {
		_ = l.g.Close()
		return nil, envelope.New(envelope.CodeTicketInvalid, "record payload %d exceeds max %d", n, limit)
	}
	out := make([]byte, n)
	if _, err := io.ReadFull(l.g, out); err != nil {
		_ = l.g.Close()
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, envelope.New(envelope.CodeTicketInvalid, "truncated record")
		}
		return nil, err
	}
	return out, nil
}

// Close closes the lane's stream.
func (l *FramedLane) Close() error { return l.g.Close() }

var hostPayloadObserver atomic.Pointer[func(n int)]

// ObserveHostPayloadWrites installs fn, called with the plaintext length of
// every payload record the Host side of a data or screen lane is about to
// send (after the record's gate checks passed), and returns a func that
// removes it. It is a test seam for the Owner Stop barrier witness; nothing
// in the shipped binary installs an observer.
func ObserveHostPayloadWrites(fn func(n int)) (restore func()) {
	hostPayloadObserver.Store(&fn)
	return func() { hostPayloadObserver.CompareAndSwap(&fn, nil) }
}
