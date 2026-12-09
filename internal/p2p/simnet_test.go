package p2p_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/transport/v5"
)

// loopbackTestNet is a hermetic test transport.Net backed by real OS loopback
// 127.0.0.1:0 UDP sockets (*net.UDPConn), proving real SetReadBuffer /
// SetWriteBuffer forwarding with zero quic-go stderr warnings.
type loopbackTestNet struct {
	socketsOpened atomic.Int64
}

var _ transport.Net = (*loopbackTestNet)(nil)

func (l *loopbackTestNet) Interfaces() ([]*transport.Interface, error) {
	ifc := transport.NewInterface(net.Interface{
		Index: 1,
		MTU:   16384,
		Name:  "lo0",
		Flags: net.FlagUp | net.FlagLoopback,
	})
	ifc.AddAddress(&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)})
	return []*transport.Interface{ifc}, nil
}

func (l *loopbackTestNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	ifaces, _ := l.Interfaces()
	for _, i := range ifaces {
		if i.Index == index {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (l *loopbackTestNet) InterfaceByName(name string) (*transport.Interface, error) {
	ifaces, _ := l.Interfaces()
	for _, i := range ifaces {
		if i.Name == name {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (l *loopbackTestNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, err
	}
	l.socketsOpened.Add(1)
	return c, nil
}

func (l *loopbackTestNet) ListenPacket(string, string) (net.PacketConn, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) Dial(string, string) (net.Conn, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) ResolveIPAddr(network, address string) (*net.IPAddr, error) {
	return net.ResolveIPAddr(network, address)
}
func (l *loopbackTestNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	return net.ResolveUDPAddr(network, address)
}
func (l *loopbackTestNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	return nil, errors.New("forbidden")
}
func (l *loopbackTestNet) CreateDialer(*net.Dialer) transport.Dialer                   { return nil }
func (l *loopbackTestNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig { return nil }

// --- In-memory virtual UDP router with deterministic RTT + loss + burst loss ---

type simPacket struct {
	data []byte
	from *net.UDPAddr
}

type simQueuedPacket struct {
	deliverAt time.Time
	dst       *simUDPConn
	pkt       simPacket
}

type simRouter struct {
	dropAll         atomic.Bool
	dropFromIP      atomic.Pointer[string] // optional: drop all packets sourced from this IPv4 string
	oneWayDelay     time.Duration
	singleLossEvery uint64 // drop every Nth packet (0 = disabled)
	burstEvery      uint64 // start a burst drop every Mth packet (0 = disabled)
	burstLen        uint64 // consecutive packets dropped per burst
	minLossBytes    int    // only apply loss to packets >= minLossBytes (0 = all)

	mu          sync.Mutex
	sockets     map[netip.AddrPort]*simUDPConn
	nextPort    uint16
	txSeq       uint64
	burstRem    uint64
	packetsTX   atomic.Int64
	packetsV6TX atomic.Int64
	packetsDrp  atomic.Int64

	queueMu sync.Mutex
	queue   []simQueuedPacket
	wakeCh  chan struct{}
	stopCh  chan struct{}
	doneCh  chan struct{}
	once    sync.Once
}

func newSimRouter(oneWayDelay time.Duration) *simRouter {
	r := &simRouter{
		oneWayDelay: oneWayDelay,
		sockets:     map[netip.AddrPort]*simUDPConn{},
		nextPort:    40000,
		wakeCh:      make(chan struct{}, 1),
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	go r.deliverLoop()
	return r
}

func (r *simRouter) Close() {
	r.once.Do(func() {
		close(r.stopCh)
		<-r.doneCh
	})
}

func (r *simRouter) deliverLoop() {
	defer close(r.doneCh)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		now := time.Now()
		var ready []simQueuedPacket
		var nextWait time.Duration = -1

		r.queueMu.Lock()
		i := 0
		for i < len(r.queue) && !r.queue[i].deliverAt.After(now) {
			ready = append(ready, r.queue[i])
			i++
		}
		if i > 0 {
			r.queue = append(r.queue[:0], r.queue[i:]...)
		}
		if len(r.queue) > 0 {
			nextWait = time.Until(r.queue[0].deliverAt)
			if nextWait < 0 {
				nextWait = 0
			}
		}
		r.queueMu.Unlock()

		for _, item := range ready {
			item.dst.deliver(item.pkt)
		}

		if nextWait >= 0 {
			if timer == nil {
				timer = time.NewTimer(nextWait)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(nextWait)
			}
			select {
			case <-timer.C:
			case <-r.wakeCh:
			case <-r.stopCh:
				return
			}
		} else {
			select {
			case <-r.wakeCh:
			case <-r.stopCh:
				return
			}
		}
	}
}

func (r *simRouter) bind(ip net.IP) (*simUDPConn, error) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil, errors.New("simRouter: invalid IP")
	}
	addr = addr.Unmap()
	if !addr.Is4() && !addr.Is6() {
		return nil, errors.New("simRouter: unsupported IP family")
	}
	bindIP := net.IP(addr.AsSlice())
	r.mu.Lock()
	defer r.mu.Unlock()
	for tries := 0; tries < 20000; tries++ {
		port := r.nextPort
		r.nextPort++
		if r.nextPort < 40000 || r.nextPort > 60000 {
			r.nextPort = 40000
		}
		ap := netip.AddrPortFrom(addr, port)
		if _, used := r.sockets[ap]; !used {
			c := &simUDPConn{
				router: r,
				local:  &net.UDPAddr{IP: append(net.IP(nil), bindIP...), Port: int(port)},
				ap:     ap,
				rxCh:   make(chan simPacket, 2048),
				closed: make(chan struct{}),
			}
			r.sockets[ap] = c
			return c, nil
		}
	}
	return nil, errors.New("simRouter out of ports")
}

func (r *simRouter) unbind(ap netip.AddrPort) {
	r.mu.Lock()
	delete(r.sockets, ap)
	r.mu.Unlock()
}

func (r *simRouter) shouldDropLocked(pktLen int) bool {
	if r.dropAll.Load() {
		return true
	}
	if r.minLossBytes > 0 && pktLen < r.minLossBytes {
		return false
	}
	r.txSeq++
	seq := r.txSeq
	if r.burstRem > 0 {
		r.burstRem--
		return true
	}
	if r.burstEvery > 0 && r.burstLen > 0 && seq%r.burstEvery == 0 {
		r.burstRem = r.burstLen - 1
		return true
	}
	if r.singleLossEvery > 0 && seq%r.singleLossEvery == 0 {
		return true
	}
	return false
}

func (r *simRouter) send(from *net.UDPAddr, to *net.UDPAddr, payload []byte) {
	r.packetsTX.Add(1)
	if to == nil || to.IP == nil || to.Port <= 0 || to.Port > 65535 {
		return
	}
	addr, ok := netip.AddrFromSlice(to.IP)
	if !ok {
		return
	}
	addr = addr.Unmap()
	if !addr.Is4() && !addr.Is6() {
		return
	}
	if addr.Is6() {
		r.packetsV6TX.Add(1)
	}
	if from != nil && from.IP != nil {
		if fromAddr, ok := netip.AddrFromSlice(from.IP); ok {
			if fromAddr.Unmap().Is4() != addr.Is4() {
				return
			}
		}
	}
	ap := netip.AddrPortFrom(addr, uint16(to.Port))

	r.mu.Lock()
	drop := r.shouldDropLocked(len(payload))
	if !drop {
		if src := r.dropFromIP.Load(); src != nil && from != nil && from.IP != nil && from.IP.String() == *src {
			drop = true
		}
	}
	dst := r.sockets[ap]
	r.mu.Unlock()

	if drop {
		r.packetsDrp.Add(1)
		return
	}
	if dst == nil {
		return
	}
	cp := make([]byte, len(payload))
	copy(cp, payload)
	pkt := simPacket{
		data: cp,
		from: &net.UDPAddr{IP: append(net.IP(nil), from.IP...), Port: from.Port},
	}
	if r.oneWayDelay <= 0 {
		dst.deliver(pkt)
		return
	}
	deliverAt := time.Now().Add(r.oneWayDelay)
	r.queueMu.Lock()
	r.queue = append(r.queue, simQueuedPacket{deliverAt: deliverAt, dst: dst, pkt: pkt})
	r.queueMu.Unlock()
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

type simUDPConn struct {
	router   *simRouter
	local    *net.UDPAddr
	ap       netip.AddrPort
	rxCh     chan simPacket
	closed   chan struct{}
	closeO   sync.Once
	mu       sync.Mutex
	readDL   time.Time
	writeDL  time.Time
	dlWakeCh chan struct{}
}

var _ transport.UDPConn = (*simUDPConn)(nil)

func (c *simUDPConn) deliver(p simPacket) {
	select {
	case <-c.closed:
		return
	default:
	}
	select {
	case c.rxCh <- p:
	default:
		// Drop on receive buffer overflow, matching real UDP semantics.
	}
}

func (c *simUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		dl := c.readDL
		wake := c.dlWakeCh
		if wake == nil {
			wake = make(chan struct{})
			c.dlWakeCh = wake
		}
		c.mu.Unlock()

		var timer *time.Timer
		var timeoutCh <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, nil, &simTimeoutErr{}
			}
			timer = time.NewTimer(rem)
			timeoutCh = timer.C
		}

		select {
		case pkt := <-c.rxCh:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, pkt.data)
			return n, pkt.from, nil
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-timeoutCh:
			return 0, nil, &simTimeoutErr{}
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *simUDPConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFrom(b)
	if err != nil {
		return 0, nil, err
	}
	return n, addr.(*net.UDPAddr), nil
}

func (c *simUDPConn) ReadMsgUDP(b, _ []byte) (int, int, int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFromUDP(b)
	return n, 0, 0, addr, err
}

func (c *simUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	u, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errors.New("simUDPConn requires *net.UDPAddr")
	}
	c.router.send(c.local, u, p)
	return len(p), nil
}

func (c *simUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	return c.WriteTo(b, addr)
}

func (c *simUDPConn) WriteMsgUDP(b, _ []byte, addr *net.UDPAddr) (int, int, error) {
	n, err := c.WriteToUDP(b, addr)
	return n, 0, err
}

func (c *simUDPConn) Read(b []byte) (int, error) {
	n, _, err := c.ReadFrom(b)
	return n, err
}

func (c *simUDPConn) Write(b []byte) (int, error) { return 0, io.ErrClosedPipe }

func (c *simUDPConn) Close() error {
	c.closeO.Do(func() {
		c.router.unbind(c.ap)
		close(c.closed)
	})
	return nil
}

func (c *simUDPConn) LocalAddr() net.Addr  { return c.local }
func (c *simUDPConn) RemoteAddr() net.Addr { return nil }

func (c *simUDPConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

func (c *simUDPConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDL = t
	if c.dlWakeCh != nil {
		close(c.dlWakeCh)
		c.dlWakeCh = make(chan struct{})
	}
	c.mu.Unlock()
	return nil
}

func (c *simUDPConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	c.writeDL = t
	c.mu.Unlock()
	return nil
}

func (c *simUDPConn) SetReadBuffer(int) error  { return nil }
func (c *simUDPConn) SetWriteBuffer(int) error { return nil }

type simTimeoutErr struct{}

func (*simTimeoutErr) Error() string   { return "i/o timeout" }
func (*simTimeoutErr) Timeout() bool   { return true }
func (*simTimeoutErr) Temporary() bool { return true }

type simEndpointNet struct {
	router *simRouter
	ifaces []*transport.Interface
}

var _ transport.Net = (*simEndpointNet)(nil)

func newSimEndpointNet(router *simRouter, ifaces ...*transport.Interface) *simEndpointNet {
	return &simEndpointNet{router: router, ifaces: ifaces}
}

func makeSimIface(index int, name string, flags net.Flags, cidrs ...string) *transport.Interface {
	ifc := transport.NewInterface(net.Interface{
		Index: index,
		MTU:   1500,
		Name:  name,
		Flags: flags,
	})
	for _, cidr := range cidrs {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err == nil {
			ifc.AddAddress(&net.IPNet{IP: ip, Mask: ipNet.Mask})
		}
	}
	return ifc
}

func (s *simEndpointNet) Interfaces() ([]*transport.Interface, error) {
	return append([]*transport.Interface(nil), s.ifaces...), nil
}

func (s *simEndpointNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	for _, i := range s.ifaces {
		if i.Index == index {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *simEndpointNet) InterfaceByName(name string) (*transport.Interface, error) {
	for _, i := range s.ifaces {
		if i.Name == name {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *simEndpointNet) ListenUDP(_ string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	return s.router.bind(locAddr.IP)
}

func (s *simEndpointNet) ListenPacket(string, string) (net.PacketConn, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) Dial(string, string) (net.Conn, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) ResolveIPAddr(_ string, address string) (*net.IPAddr, error) {
	ip := net.ParseIP(address)
	if ip == nil {
		return nil, errors.New("unresolvable")
	}
	return &net.IPAddr{IP: ip}, nil
}
func (s *simEndpointNet) ResolveUDPAddr(_ string, address string) (*net.UDPAddr, error) {
	h, pStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return nil, errors.New("unresolvable")
	}
	p, err := strconv.Atoi(pStr)
	if err != nil {
		return nil, err
	}
	return &net.UDPAddr{IP: ip, Port: p}, nil
}
func (s *simEndpointNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	return nil, errors.New("forbidden")
}
func (s *simEndpointNet) CreateDialer(*net.Dialer) transport.Dialer { return nil }
func (s *simEndpointNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	return nil
}

var _ = context.Background
