package p2p

import (
	"context"
	"encoding/binary"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	laneTagStream byte = 0x03

	// defaultDataProbeInterval rate-limits 1-byte authenticated liveness probes
	// on the non-backpressured direct-data anchor stream whenever substreams
	// transmit data (spec §5.4 + §9 C1).
	defaultDataProbeInterval = 1 * time.Second
)

// quicDataMux implements tunnel.DataMux using one native bidirectional QUIC
// stream per ADB stream, each wrapped in its own grant-bound EncryptedConn
// derived from the handshaked direct-data lane (spec §9 C1).
//
// Liveness & flow-control separation (spec §5.4):
//   - Individual ADB substreams enforce QUIC stream flow control when a healthy
//     application pauses reading, so their records are not drained into
//     unbounded memory.
//   - The handshaked direct-data anchor stream (dataEnc) is NEVER backpressured:
//     drainDataAnchor continuously authenticates its 1-byte liveness probes
//     independent of application reads and reports its single strictly-monotonic
//     EncryptedConn counter to the Session watchdog. Substream TX activity
//     triggers rate-limited 1-byte probes on dataEnc, so a healthy paused reader
//     never trips liveness_lost while a real data-path blackhole still tears
//     down within DataAckTimeout (<=30 s).
type quicDataMux struct {
	qConn    *quic.Conn
	dataEnc  *tunnel.EncryptedConn
	isClient bool

	nextStreamID atomic.Uint32 // caller: even >=2; host: odd >=3

	probeInterval time.Duration
	lastProbeNS   atomic.Int64
	probeCh       chan struct{}

	mu             sync.Mutex
	closed         bool
	live           map[*tunnel.EncryptedConn]struct{}
	seenRemoteIDs  map[uint32]struct{}
	closedTxBytes  uint64
	closedRxBytes  uint64
	closedTxFrames uint64
	closedRxFrames uint64

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	done      chan struct{}
}

var _ tunnel.DataMux = (*quicDataMux)(nil)

func newQUICDataMux(qConn *quic.Conn, dataEnc *tunnel.EncryptedConn, isClient bool, dataAckTimeout time.Duration) *quicDataMux {
	ctx, cancel := context.WithCancel(context.Background())
	probeInt := defaultDataProbeInterval
	if dataAckTimeout > 0 && dataAckTimeout/4 < probeInt {
		probeInt = dataAckTimeout / 4
		if probeInt < 10*time.Millisecond {
			probeInt = 10 * time.Millisecond
		}
	}
	m := &quicDataMux{
		qConn:         qConn,
		dataEnc:       dataEnc,
		isClient:      isClient,
		probeInterval: probeInt,
		probeCh:       make(chan struct{}, 1),
		live:          map[*tunnel.EncryptedConn]struct{}{},
		seenRemoteIDs: map[uint32]struct{}{},
		ctx:           ctx,
		cancel:        cancel,
		done:          make(chan struct{}),
	}
	if isClient {
		m.nextStreamID.Store(0) // first Add(2) yields 2 (even)
	} else {
		m.nextStreamID.Store(1) // first Add(2) yields 3 (odd)
	}
	go func() {
		select {
		case <-qConn.Context().Done():
			_ = m.Close()
		case <-m.done:
		}
	}()
	go m.drainDataAnchor()
	go m.probeLoop()
	return m
}

func (m *quicDataMux) Done() <-chan struct{} { return m.done }

// SetActivityHooks wires the Session watchdog directly to the single strictly-
// monotonic direct-data anchor EncryptedConn (no cross-stream count aliasing).
func (m *quicDataMux) SetActivityHooks(onTX func(seq uint64), onAuthRX func(seq uint64, payloadLen int)) {
	m.dataEnc.SetHooks(onTX, onAuthRX)
}

func (m *quicDataMux) drainDataAnchor() {
	for {
		if _, err := m.dataEnc.ReadRecord(64); err != nil {
			_ = m.Close()
			return
		}
	}
}

func (m *quicDataMux) probeLoop() {
	for {
		select {
		case <-m.probeCh:
			if err := m.dataEnc.WriteRecord([]byte{0x01}); err != nil {
				return
			}
		case <-m.done:
			return
		}
	}
}

func (m *quicDataMux) notifySubstreamTX() {
	now := time.Now().UnixNano()
	interval := m.probeInterval.Nanoseconds()
	if interval <= 0 {
		interval = defaultDataProbeInterval.Nanoseconds()
	}
	for {
		prev := m.lastProbeNS.Load()
		if prev != 0 && now-prev < interval {
			return
		}
		if m.lastProbeNS.CompareAndSwap(prev, now) {
			break
		}
	}
	select {
	case m.probeCh <- struct{}{}:
	default:
	}
}

func (m *quicDataMux) Stats() (txBytes, rxBytes, txFrames, rxFrames uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	txBytes = m.closedTxBytes
	rxBytes = m.closedRxBytes
	txFrames = m.closedTxFrames
	rxFrames = m.closedRxFrames
	for ec := range m.live {
		txBytes += ec.TxBytes()
		rxBytes += ec.RxBytes()
		txFrames += ec.TxFrames()
		rxFrames += ec.RxFrames()
	}
	return txBytes, rxBytes, txFrames, rxFrames
}

func (m *quicDataMux) Close() error {
	m.closeOnce.Do(func() {
		m.cancel()
		m.mu.Lock()
		m.closed = true
		live := make([]*tunnel.EncryptedConn, 0, len(m.live))
		for ec := range m.live {
			live = append(live, ec)
		}
		m.mu.Unlock()
		for _, ec := range live {
			_ = ec.Close()
		}
		close(m.done)
	})
	return nil
}

func (m *quicDataMux) registerStream(ec *tunnel.EncryptedConn) (tunnel.Stream, error) {
	ec.SetHooks(
		func(_ uint64) {
			m.notifySubstreamTX()
		},
		nil,
	)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ec.Close()
		return nil, io.EOF
	}
	m.live[ec] = struct{}{}
	m.mu.Unlock()

	return &quicSubstream{
		EncryptedConn: ec,
		mux:           m,
	}, nil
}

func (m *quicDataMux) unregisterStream(ec *tunnel.EncryptedConn) {
	m.mu.Lock()
	if _, ok := m.live[ec]; ok {
		delete(m.live, ec)
		m.closedTxBytes += ec.TxBytes()
		m.closedRxBytes += ec.RxBytes()
		m.closedTxFrames += ec.TxFrames()
		m.closedRxFrames += ec.RxFrames()
	}
	m.mu.Unlock()
}

func (m *quicDataMux) OpenStream(ctx context.Context) (tunnel.Stream, error) {
	select {
	case <-m.done:
		return nil, io.EOF
	default:
	}
	openCtx := ctx
	if m.ctx.Done() != nil {
		var cancel context.CancelFunc
		openCtx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(m.ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}

	st, err := m.qConn.OpenStreamSync(openCtx)
	if err != nil {
		return nil, err
	}
	streamID := m.nextStreamID.Add(2)
	var hdr [5]byte
	hdr[0] = laneTagStream
	binary.BigEndian.PutUint32(hdr[1:5], streamID)
	if dl, ok := openCtx.Deadline(); ok {
		_ = st.SetWriteDeadline(dl)
	}
	if _, err := st.Write(hdr[:]); err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, err
	}
	_ = st.SetWriteDeadline(time.Time{})

	ec, err := m.dataEnc.DeriveSubstream(newQUICStreamConn(st, m.qConn), streamID)
	if err != nil {
		st.CancelRead(0)
		_ = st.Close()
		return nil, err
	}
	return m.registerStream(ec)
}

func (m *quicDataMux) AcceptStream(ctx context.Context) (tunnel.Stream, error) {
	accCtx := ctx
	if m.ctx.Done() != nil {
		var cancel context.CancelFunc
		accCtx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(m.ctx, cancel)
		defer func() {
			stop()
			cancel()
		}()
	}

	for {
		st, err := m.qConn.AcceptStream(accCtx)
		if err != nil {
			return nil, err
		}
		var hdr [5]byte
		_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(st, hdr[:]); err != nil {
			st.CancelRead(0)
			_ = st.Close()
			if accCtx.Err() != nil {
				return nil, accCtx.Err()
			}
			continue
		}
		_ = st.SetReadDeadline(time.Time{})

		if hdr[0] != laneTagStream {
			st.CancelRead(0)
			_ = st.Close()
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "unexpected direct QUIC stream tag")
		}
		streamID := binary.BigEndian.Uint32(hdr[1:5])
		// Enforce strict opener parity (caller opens even >=2, host opens odd >=3)
		// so a remote peer can NEVER collide with locally opened substream IDs or
		// induce AES-GCM key/nonce reuse (G3-A1).
		wantOdd := m.isClient
		if streamID < 2 || (streamID%2 == 1) != wantOdd {
			st.CancelRead(0)
			_ = st.Close()
			return nil, envelope.New(envelope.CodeApprovalBindingFailed, "invalid direct QUIC substream id parity")
		}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			st.CancelRead(0)
			_ = st.Close()
			return nil, io.EOF
		}
		if _, dup := m.seenRemoteIDs[streamID]; dup {
			m.mu.Unlock()
			st.CancelRead(0)
			_ = st.Close()
			return nil, envelope.New(envelope.CodeTicketInvalid, "duplicate direct QUIC substream id")
		}
		m.seenRemoteIDs[streamID] = struct{}{}
		m.mu.Unlock()

		ec, err := m.dataEnc.DeriveSubstream(newQUICStreamConn(st, m.qConn), streamID)
		if err != nil {
			st.CancelRead(0)
			_ = st.Close()
			return nil, err
		}
		return m.registerStream(ec)
	}
}

type quicSubstream struct {
	*tunnel.EncryptedConn
	mux       *quicDataMux
	closeOnce sync.Once
}

func (s *quicSubstream) Close() error {
	err := s.EncryptedConn.Close()
	s.closeOnce.Do(func() {
		s.mux.unregisterStream(s.EncryptedConn)
	})
	return err
}
