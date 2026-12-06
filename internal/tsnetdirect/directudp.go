package tsnetdirect

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"

	"tailscale.com/net/netmon"
	"tailscale.com/net/netns"
	"tailscale.com/net/packet"
	"tailscale.com/net/sockopts"
	"tailscale.com/tailcfg"
	"tailscale.com/types/logger"
	"tailscale.com/types/nettype"
)

const directUDPSocketBufferSize = 7 << 20 // 7 MiB matching Tailscale magicsock

var (
	errPeerRelayBlocked   = errors.New("tsnetdirect: Tailscale Geneve peer-relay packet structurally blocked")
	errDirectPathRequired = errors.New("tsnetdirect: direct UDP underlay required; relayed WireGuard send blocked")
)

// isGenevePeerRelay reports whether b carries a Tailscale Geneve peer-relay
// header (RFC 8926 + Tailscale Disco/WireGuard ethertypes), matching
// tailscale.com/wgengine/magicsock.packetLooksLike exactly.
func isGenevePeerRelay(b []byte) bool {
	if len(b) < packet.GeneveFixedHeaderLength {
		return false
	}
	if b[0]&0xC0 != 0 || b[1]&0x3F != 0 || b[7] != 0 {
		return false
	}
	proto := binary.BigEndian.Uint16(b[2:4])
	return proto == packet.GeneveProtocolWireGuard || proto == packet.GeneveProtocolDisco
}

// DirectUDPListener implements nettype.PacketListener for magicsock's real OS
// UDP underlay sockets while structurally blocking 100% of Tailscale Geneve
// PeerRelay packets on BOTH ingress and egress right at the OS UDP socket
// before magicsock or wireguard-go can see or emit them.
//
// It binds strictly udp4/udp6 sockets via tailscale.com/net/netns.Listener
// (zero TCP listeners) and exposes SendDirectUDP so DirectBind can transmit
// WireGuard packets directly on the exact OS UDP socket NAT-punched by DISCO.
type DirectUDPListener struct {
	logf   logger.Logf
	netMon *netmon.Monitor

	mu    sync.RWMutex
	conn4 *directOnlyUDPConn
	conn6 *directOnlyUDPConn

	blockedPeerRelayRx atomic.Uint64
	blockedPeerRelayTx atomic.Uint64
}

var _ nettype.PacketListener = (*DirectUDPListener)(nil)

func newDirectUDPListener(logf logger.Logf, netMon *netmon.Monitor) *DirectUDPListener {
	if logf == nil {
		logf = logger.Discard
	}
	return &DirectUDPListener{
		logf:   logf,
		netMon: netMon,
	}
}

func (l *DirectUDPListener) ListenPacket(ctx context.Context, network, addr string) (net.PacketConn, error) {
	if network != "udp4" && network != "udp6" {
		return nil, fmt.Errorf("tsnetdirect: refusing non-UDP underlay socket network %q", network)
	}
	lc := netns.Listener(l.logf, l.netMon)
	raw, err := lc.ListenPacket(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	udpConn, ok := raw.(*net.UDPConn)
	if !ok {
		_ = raw.Close()
		return nil, fmt.Errorf("tsnetdirect: expected *net.UDPConn for %q, got %T", network, raw)
	}
	_, _ = sockopts.SetBufferSize(udpConn, sockopts.ReadDirection, directUDPSocketBufferSize)
	_, _ = sockopts.SetBufferSize(udpConn, sockopts.WriteDirection, directUDPSocketBufferSize)
	_ = sockopts.SetICMPErrImmunity(udpConn)

	wrapped := &directOnlyUDPConn{
		UDPConn:  udpConn,
		listener: l,
		isV6:     network == "udp6",
	}
	l.mu.Lock()
	if network == "udp6" {
		l.conn6 = wrapped
	} else {
		l.conn4 = wrapped
	}
	l.mu.Unlock()
	return wrapped, nil
}

// SendDirectUDP transmits pkt directly to dst over the bound OS udp4/udp6
// socket, refusing DERP magic addresses and any Geneve PeerRelay encapsulation.
func (l *DirectUDPListener) SendDirectUDP(pkt []byte, dst netip.AddrPort) error {
	if !dst.IsValid() || !dst.Addr().IsValid() || dst.Port() == 0 {
		return errDirectPathRequired
	}
	ip := dst.Addr().Unmap()
	if ip == tailcfg.DerpMagicIPAddr {
		return errDirectPathRequired
	}
	if isGenevePeerRelay(pkt) {
		l.blockedPeerRelayTx.Add(1)
		return errPeerRelayBlocked
	}
	norm := netip.AddrPortFrom(ip, dst.Port())

	l.mu.RLock()
	var c *directOnlyUDPConn
	if ip.Is6() {
		c = l.conn6
	} else {
		c = l.conn4
	}
	l.mu.RUnlock()
	if c == nil {
		return fmt.Errorf("tsnetdirect: no bound OS UDP socket for %s", norm)
	}
	_, err := c.WriteToUDPAddrPort(pkt, norm)
	return err
}

// LastSrc returns the UDP source AddrPort of the most recent non-Geneve packet
// returned by ReadFromUDPAddrPort / ReadFrom on the udp4 or udp6 socket.
func (l *DirectUDPListener) LastSrc(isV6 bool) netip.AddrPort {
	l.mu.RLock()
	var c *directOnlyUDPConn
	if isV6 {
		c = l.conn6
	} else {
		c = l.conn4
	}
	l.mu.RUnlock()
	if c == nil {
		return netip.AddrPort{}
	}
	if v, ok := c.lastSrc.Load().(netip.AddrPort); ok {
		return v
	}
	return netip.AddrPort{}
}

// ActiveConn returns the active directOnlyUDPConn for udp4 or udp6 (used by
// deterministic tests to verify outbound Geneve PeerRelay refusal on the real
// socket wrapper).
func (l *DirectUDPListener) ActiveConn(isV6 bool) nettype.PacketConn {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if isV6 {
		if l.conn6 == nil {
			return nil
		}
		return l.conn6
	}
	if l.conn4 == nil {
		return nil
	}
	return l.conn4
}

// BlockedPeerRelayRx returns the count of inbound Geneve PeerRelay datagrams
// dropped directly at the OS UDP socket before reaching magicsock/wireguard-go.
func (l *DirectUDPListener) BlockedPeerRelayRx() uint64 {
	return l.blockedPeerRelayRx.Load()
}

// BlockedPeerRelayTx returns the count of outbound Geneve PeerRelay datagrams
// refused directly at the OS UDP socket before leaving the host.
func (l *DirectUDPListener) BlockedPeerRelayTx() uint64 {
	return l.blockedPeerRelayTx.Load()
}

// directOnlyUDPConn wraps a real OS *net.UDPConn implementing net.PacketConn
// and nettype.PacketConn (deliberately NOT batching.Conn so magicsock reads
// one packet per ReadFromUDPAddrPort call sequentially on each family reader).
type directOnlyUDPConn struct {
	*net.UDPConn
	listener *DirectUDPListener
	isV6     bool
	lastSrc  atomic.Value // netip.AddrPort
}

var (
	_ net.PacketConn     = (*directOnlyUDPConn)(nil)
	_ nettype.PacketConn = (*directOnlyUDPConn)(nil)
)

func (c *directOnlyUDPConn) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		n, ap, err := c.UDPConn.ReadFromUDPAddrPort(b)
		if err != nil {
			return 0, netip.AddrPort{}, err
		}
		if isGenevePeerRelay(b[:n]) {
			c.listener.blockedPeerRelayRx.Add(1)
			continue
		}
		norm := netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
		c.lastSrc.Store(norm)
		return n, norm, nil
	}
}

func (c *directOnlyUDPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, ap, err := c.ReadFromUDPAddrPort(b)
	if err != nil {
		return 0, nil, err
	}
	return n, net.UDPAddrFromAddrPort(ap), nil
}

func (c *directOnlyUDPConn) WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	if isGenevePeerRelay(b) {
		c.listener.blockedPeerRelayTx.Add(1)
		return 0, errPeerRelayBlocked
	}
	if addr.Addr().Unmap() == tailcfg.DerpMagicIPAddr {
		return 0, errDirectPathRequired
	}
	return c.UDPConn.WriteToUDPAddrPort(b, addr)
}

func (c *directOnlyUDPConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if isGenevePeerRelay(b) {
		c.listener.blockedPeerRelayTx.Add(1)
		return 0, errPeerRelayBlocked
	}
	if ua, ok := addr.(*net.UDPAddr); ok && ua != nil {
		ap := ua.AddrPort()
		if ap.Addr().Unmap() == tailcfg.DerpMagicIPAddr {
			return 0, errDirectPathRequired
		}
	}
	return c.UDPConn.WriteTo(b, addr)
}

func (c *directOnlyUDPConn) Close() error {
	c.listener.mu.Lock()
	if c.isV6 {
		if c.listener.conn6 == c {
			c.listener.conn6 = nil
		}
	} else {
		if c.listener.conn4 == c {
			c.listener.conn4 = nil
		}
	}
	c.listener.mu.Unlock()
	return c.UDPConn.Close()
}
