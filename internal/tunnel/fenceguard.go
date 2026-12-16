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

// ScreenConn is one screen lane direction as the screen bridge uses it: an
// EncryptedConn on relay, a FenceGuard on direct QUIC.
// InputActivityNoter is a screen input conn whose carrier paces bulk
// traffic while screen input is active (direct QUIC, spec §12).
type InputActivityNoter interface {
	NoteInputActivity()
}

// NoteInputActivity tells c's carrier that a screen input record was just
// sent or received on it (a no-op for carriers that do not pace bulk).
// Credits, echoes and stream control never count as input.
func NoteInputActivity(c ScreenConn) {
	if n, ok := c.(InputActivityNoter); ok {
		n.NoteInputActivity()
	}
}

type ScreenConn interface {
	io.ReadWriteCloser
	TxBytes() uint64
	RxBytes() uint64
	TxFrames() uint64
	RxFrames() uint64
	RxWireBytes() uint64
	// WireCostForPayload is the frame count and wire bytes Write(payload)
	// emits, for relay budgets.
	WireCostForPayload(payloadLen int) (frames, wireBytes uint64)
}

var (
	_ ScreenConn = (*EncryptedConn)(nil)
	_ ScreenConn = (*FenceGuard)(nil)
	_ Stream     = (*FenceGuard)(nil)
)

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

	txBytes, rxBytes   atomic.Uint64
	txFrames, rxFrames atomic.Uint64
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
		g.rxFrames.Add(1)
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
		g.txFrames.Add(1)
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

func (g *FenceGuard) TxBytes() uint64     { return g.txBytes.Load() }
func (g *FenceGuard) RxBytes() uint64     { return g.rxBytes.Load() }
func (g *FenceGuard) TxFrames() uint64    { return g.txFrames.Load() }
func (g *FenceGuard) RxFrames() uint64    { return g.rxFrames.Load() }
func (g *FenceGuard) RxWireBytes() uint64 { return g.rxBytes.Load() }

// WireCostForPayload counts one write of payloadLen bytes.
func (g *FenceGuard) WireCostForPayload(payloadLen int) (frames, wireBytes uint64) {
	return 1, uint64(payloadLen)
}

// LeaseID and Fence name the generation the guard enforces.
func (g *FenceGuard) LeaseID() string { return g.leaseID }
func (g *FenceGuard) Fence() uint64   { return g.fence }

// frameLaneHeader is the length prefix of a FramedLane record.
const frameLaneHeader = 4

// FramedLane is a RecordLane over a FenceGuard: u32 big-endian length then
// payload, ordered and authenticated by the carrier's TLS. Every byte of a
// record passes the guard, so a record is delivered only when the checks
// after its last read pass.
type FramedLane struct {
	g *FenceGuard

	rxMu sync.Mutex
	txMu sync.Mutex

	hookMu   sync.RWMutex
	onTX     func(counter uint64)
	onAuthRX func(counter uint64, payloadLen int)

	txCounter, rxCounter uint64
	txFrames, rxFrames   atomic.Uint64
	txBytes, rxBytes     atomic.Uint64
}

var _ RecordLane = (*FramedLane)(nil)

// NewFramedLane frames records on g.
func NewFramedLane(g *FenceGuard) *FramedLane { return &FramedLane{g: g} }

// Guard returns the lane's FenceGuard.
func (l *FramedLane) Guard() *FenceGuard { return l.g }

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
	l.txCounter++
	counter := l.txCounter
	l.hookMu.RLock()
	onTX := l.onTX
	l.hookMu.RUnlock()
	if onTX != nil {
		onTX(counter)
	}
	if _, err := l.g.Write(buf); err != nil {
		return err
	}
	l.txFrames.Add(1)
	l.txBytes.Add(uint64(len(payload)))
	return nil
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
	l.rxCounter++
	l.rxFrames.Add(1)
	l.rxBytes.Add(uint64(n))
	l.hookMu.RLock()
	onAuthRX := l.onAuthRX
	l.hookMu.RUnlock()
	if onAuthRX != nil {
		onAuthRX(l.rxCounter, n)
	}
	return out, nil
}

// Close closes the lane's stream.
func (l *FramedLane) Close() error { return l.g.Close() }

// SetHooks reports each sent and each received record.
func (l *FramedLane) SetHooks(onTX func(counter uint64), onAuthRX func(counter uint64, payloadLen int)) {
	l.hookMu.Lock()
	l.onTX, l.onAuthRX = onTX, onAuthRX
	l.hookMu.Unlock()
}

func (l *FramedLane) TxBytes() uint64  { return l.txBytes.Load() }
func (l *FramedLane) RxBytes() uint64  { return l.rxBytes.Load() }
func (l *FramedLane) TxFrames() uint64 { return l.txFrames.Load() }
func (l *FramedLane) RxFrames() uint64 { return l.rxFrames.Load() }
func (l *FramedLane) WSCloseCode() int { return 0 }
