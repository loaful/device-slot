package p2p

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
)

var (
	errPairAborted       = errors.New("p2p: selected ICE candidate pair changed; aborting connection")
	errUnpinnedPeerWrite = errors.New("p2p: refusing write to unpinned remote address")
)

type udpBufferSetter interface {
	SetReadBuffer(bytes int) error
	SetWriteBuffer(bytes int) error
}

// icePacketConn adapts a connected *ice.Conn into a net.PacketConn with
// strict remote-address pinning, immediate abort on selected-pair change, and
// buffer-size forwarding to the real *net.UDPConn.
type icePacketConn struct {
	conn       *ice.Conn
	localAddr  *net.UDPAddr
	remoteAddr *net.UDPAddr
	remoteKey  netip.AddrPort
	bufTarget  udpBufferSetter

	aborted   atomic.Bool
	over      chan struct{} // closed with aborted
	detached  atomic.Bool
	closeOnce sync.Once
}

var _ net.PacketConn = (*icePacketConn)(nil)

func newICEPacketConn(conn *ice.Conn, localAddr, remoteAddr *net.UDPAddr, bufTarget udpBufferSetter) (*icePacketConn, error) {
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
		over:       make(chan struct{}),
	}, nil
}

// noICE stands below a route that no ICE pair was found for.
func noICE() *icePacketConn {
	c := &icePacketConn{over: make(chan struct{})}
	c.detached.Store(true)
	c.closeOnce.Do(func() {})
	return c
}

// Aborted reports whether the adapter was aborted due to a real endpoint change.
func (c *icePacketConn) Aborted() bool {
	return c != nil && c.aborted.Load()
}

// Abort immediately invalidates the adapter and closes the underlying ICE conn
// (invoked if pion/ice ever changes the real selected endpoint or local socket).
func (c *icePacketConn) Abort() {
	if c.detached.Load() || c.aborted.Swap(true) {
		return
	}
	close(c.over)
	_ = c.conn.Close()
}

// Detach ends ICE below a route that goes on without it.
func (c *icePacketConn) Detach() {
	if !c.detached.Swap(true) {
		go func() { _ = c.Close() }()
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

// SetReadBuffer sizes the receive buffer of the real *net.UDPConn, stepping
// down to the largest size the OS permits.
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

// SetWriteBuffer sizes the send buffer of the real *net.UDPConn, stepping down
// to the largest size the OS permits.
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
