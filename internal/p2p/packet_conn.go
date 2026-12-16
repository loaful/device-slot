package p2p

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/quic-go/quic-go"
)

var (
	errPairAborted       = errors.New("p2p: selected ICE candidate pair changed; aborting connection")
	errUnpinnedPeerWrite = errors.New("p2p: refusing write to unpinned remote address")
)

type udpBufferSetter interface {
	SetReadBuffer(bytes int) error
	SetWriteBuffer(bytes int) error
}

// icePacketConn adapts a connected *ice.Conn into a net.PacketConn for quic-go
// with strict remote-address pinning (disabling QUIC connection migration),
// immediate abort on selected-pair change, and real *net.UDPConn buffer-size
// forwarding without SyscallConn so quic-go emits zero stderr warnings (spec §2).
type icePacketConn struct {
	conn       *ice.Conn
	localAddr  *net.UDPAddr
	remoteAddr *net.UDPAddr
	remoteKey  netip.AddrPort
	bufTarget  udpBufferSetter

	aborted   atomic.Bool
	closeOnce sync.Once
	abortMu   sync.Mutex
	onAbort   func()
}

var _ net.PacketConn = (*icePacketConn)(nil)

func newICEPacketConn(conn *ice.Conn, localAddr, remoteAddr *net.UDPAddr, bufTarget udpBufferSetter, onAbort func()) (*icePacketConn, error) {
	if conn == nil || localAddr == nil || remoteAddr == nil {
		return nil, errors.New("p2p: icePacketConn requires non-nil ice.Conn and pinned addresses")
	}
	if localAddr.Zone != "" || remoteAddr.Zone != "" {
		return nil, errors.New("p2p: zoned addresses are forbidden in icePacketConn")
	}
	locIP, ok := netip.AddrFromSlice(localAddr.IP)
	if !ok {
		return nil, errors.New("p2p: invalid pinned local IP")
	}
	locIP = locIP.Unmap()
	remIP, ok := netip.AddrFromSlice(remoteAddr.IP)
	if !ok {
		return nil, errors.New("p2p: invalid pinned remote IP")
	}
	remIP = remIP.Unmap()
	if (!remIP.Is4() && !remIP.Is6()) || remIP.IsUnspecified() || remoteAddr.Port <= 0 || remoteAddr.Port > 65535 {
		return nil, errors.New("p2p: pinned remote address must be IPv4 or IPv6 with valid port")
	}
	if (!locIP.Is4() && !locIP.Is6()) || locIP.IsUnspecified() || locIP.Is4() != remIP.Is4() {
		return nil, errors.New("p2p: pinned local and remote address families must match")
	}
	return &icePacketConn{
		conn:       conn,
		localAddr:  localAddr,
		remoteAddr: remoteAddr,
		remoteKey:  netip.AddrPortFrom(remIP, uint16(remoteAddr.Port)),
		bufTarget:  bufTarget,
		onAbort:    onAbort,
	}, nil
}

// Aborted reports whether the adapter was aborted due to a real endpoint change.
func (c *icePacketConn) Aborted() bool {
	return c != nil && c.aborted.Load()
}

// SetOnAbort registers the abort callback race-freely; if Abort already fired,
// fn is invoked immediately.
func (c *icePacketConn) SetOnAbort(fn func()) {
	if c == nil {
		return
	}
	c.abortMu.Lock()
	c.onAbort = fn
	already := c.aborted.Load()
	c.abortMu.Unlock()
	if already && fn != nil {
		fn()
	}
}

// Abort immediately invalidates the adapter and closes the underlying ICE conn
// (invoked if pion/ice ever changes the real selected endpoint or local socket).
func (c *icePacketConn) Abort() {
	if c.aborted.Swap(true) {
		return
	}
	_ = c.conn.Close()
	c.abortMu.Lock()
	fn := c.onAbort
	c.abortMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *icePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	if c.aborted.Load() {
		return 0, nil, errPairAborted
	}
	n, err := c.conn.Read(p)
	if err != nil {
		return 0, nil, err
	}
	if c.aborted.Load() {
		return 0, nil, errPairAborted
	}
	return n, c.remoteAddr, nil
}

func (c *icePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.aborted.Load() {
		return 0, errPairAborted
	}
	if !c.matchesPinnedRemote(addr) {
		return 0, errUnpinnedPeerWrite
	}
	return c.conn.Write(p)
}

func (c *icePacketConn) matchesPinnedRemote(addr net.Addr) bool {
	u, ok := addr.(*net.UDPAddr)
	if !ok || u == nil || u.Port <= 0 || u.Port > 65535 || u.Zone != "" {
		return false
	}
	ip, ok := netip.AddrFromSlice(u.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	if !ip.Is4() && !ip.Is6() {
		return false
	}
	return netip.AddrPortFrom(ip, uint16(u.Port)) == c.remoteKey
}

func (c *icePacketConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.conn.Close()
	})
	return err
}

func (c *icePacketConn) LocalAddr() net.Addr { return c.localAddr }

func (c *icePacketConn) SetDeadline(t time.Time) error { return c.conn.SetDeadline(t) }

func (c *icePacketConn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }

func (c *icePacketConn) SetWriteDeadline(t time.Time) error { return c.conn.SetWriteDeadline(t) }

// SetReadBuffer forwards quic-go's receive buffer request to the real
// *net.UDPConn, stepping down to the largest OS-permitted size so setsockopt
// succeeds and quic-go never emits a stderr buffer warning (spec §2).
func (c *icePacketConn) SetReadBuffer(bytes int) error {
	if c.bufTarget == nil || bytes <= 0 {
		return nil
	}
	for sz := bytes; sz >= 256*1024; sz /= 2 {
		if err := c.bufTarget.SetReadBuffer(sz); err == nil {
			return nil
		}
	}
	return nil
}

// SetWriteBuffer forwards quic-go's send buffer request to the real
// *net.UDPConn, stepping down to the largest OS-permitted size so setsockopt
// succeeds and quic-go never emits a stderr buffer warning (spec §2).
func (c *icePacketConn) SetWriteBuffer(bytes int) error {
	if c.bufTarget == nil || bytes <= 0 {
		return nil
	}
	for sz := bytes; sz >= 256*1024; sz /= 2 {
		if err := c.bufTarget.SetWriteBuffer(sz); err == nil {
			return nil
		}
	}
	return nil
}

// quicStreamConn adapts a native *quic.Stream into a net.Conn for
// tunnel.HandshakeCallerConn / tunnel.HandshakeHostConn. Graceful Close() calls
// stream.Close() (sending FIN while keeping reads open) and NEVER calls
// CancelWrite (spec §2 E1.7).
type quicStreamConn struct {
	stream     *quic.Stream
	localAddr  net.Addr
	remoteAddr net.Addr
}

var _ net.Conn = (*quicStreamConn)(nil)

func newQUICStreamConn(stream *quic.Stream, conn *quic.Conn) *quicStreamConn {
	return &quicStreamConn{
		stream:     stream,
		localAddr:  conn.LocalAddr(),
		remoteAddr: conn.RemoteAddr(),
	}
}

// sanitizeQUICError strips peer-supplied reason text from QUIC ApplicationError
// and TransportError values while preserving error codes, Remote flag,
// IsCryptoError(), and net.ErrClosed unwrapping.
func sanitizeQUICError(err error) error {
	if err == nil {
		return nil
	}
	var appErr *quic.ApplicationError
	if errors.As(err, &appErr) {
		return &quic.ApplicationError{
			Remote:    appErr.Remote,
			ErrorCode: appErr.ErrorCode,
		}
	}
	var trErr *quic.TransportError
	if errors.As(err, &trErr) {
		if trErr.Remote || trErr.ErrorMessage != "" {
			return &quic.TransportError{
				Remote:    trErr.Remote,
				FrameType: trErr.FrameType,
				ErrorCode: trErr.ErrorCode,
			}
		}
		return err
	}
	return err
}

func (s *quicStreamConn) Read(p []byte) (int, error) {
	n, err := s.stream.Read(p)
	return n, sanitizeQUICError(err)
}
func (s *quicStreamConn) Write(p []byte) (int, error) {
	n, err := s.stream.Write(p)
	return n, sanitizeQUICError(err)
}
func (s *quicStreamConn) CloseWrite() error { return s.stream.Close() }

// Close ends both directions. A Write blocked on flow control is expired
// first: quic-go v0.66 does not wake a writer when Close (FIN) runs, and once
// FIN is queued a later connection shutdown no longer fails that Write, so
// the writer would block forever (a screen pump on a lost direct carrier).
// The deadline wakes it without a RESET (CancelWrite stays unused).
func (s *quicStreamConn) Close() error {
	_ = s.stream.SetWriteDeadline(time.Unix(1, 0))
	s.stream.CancelRead(0)
	return s.stream.Close()
}
func (s *quicStreamConn) LocalAddr() net.Addr                { return s.localAddr }
func (s *quicStreamConn) RemoteAddr() net.Addr               { return s.remoteAddr }
func (s *quicStreamConn) SetDeadline(t time.Time) error      { return s.stream.SetDeadline(t) }
func (s *quicStreamConn) SetReadDeadline(t time.Time) error  { return s.stream.SetReadDeadline(t) }
func (s *quicStreamConn) SetWriteDeadline(t time.Time) error { return s.stream.SetWriteDeadline(t) }
