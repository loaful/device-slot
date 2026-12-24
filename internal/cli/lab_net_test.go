package cli

// The UDP half of the lab: an in-memory network below ICE and QUIC. It is
// plugged into p2p.Provider as the FilteredNet's base network, so everything
// above it is what ships. Each side has one interface; what it sends passes
// one bottleneck of its own.

import (
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/transport/v5"
)

// labT0 anchors the lab's one monotonic clock.
var labT0 = time.Now()

func labNow() time.Duration { return time.Since(labT0) }

type labSide int

const (
	labCaller labSide = iota
	labHost
)

func (s labSide) String() string {
	if s == labCaller {
		return "caller"
	}
	return "host"
}

var labSides = []labSide{labCaller, labHost}

type labPacket struct {
	at   time.Time
	dst  *labUDP
	from *net.UDPAddr
	data []byte
}

// labRouter carries datagrams between the sides' sockets.
type labRouter struct {
	oneWay time.Duration
	mbps   float64

	blocked atomic.Bool    // UDP is dropped without a word
	mute    [2]atomic.Bool // only what one side sends is
	loss    atomic.Uint64  // math.Float64bits of the share lost at random
	sent    [2]atomic.Int64
	// tap sees every datagram as it leaves, and keeps what it returns true for.
	tap atomic.Pointer[func(from labSide, src, dst netip.AddrPort, b []byte) bool]

	mu       sync.Mutex
	sockets  map[netip.AddrPort]*labUDP
	nextPort uint16
	free     [2]time.Time // when each side's bottleneck is idle again

	queues [2]chan labPacket
	closed chan struct{}
	wg     sync.WaitGroup
}

func newLabRouter(rtt time.Duration, mbps float64) *labRouter {
	r := &labRouter{oneWay: rtt / 2, mbps: mbps, sockets: map[netip.AddrPort]*labUDP{}, nextPort: 40000, closed: make(chan struct{})}
	for i := range r.queues {
		r.queues[i] = make(chan labPacket, 8192)
		r.wg.Go(func() { r.run(r.queues[i]) })
	}
	return r
}

func (r *labRouter) setLoss(p float64) { r.loss.Store(math.Float64bits(p)) }

func (r *labRouter) run(q <-chan labPacket) {
	for {
		select {
		case <-r.closed:
			return
		case p := <-q:
			if d := time.Until(p.at); d > 0 {
				select {
				case <-time.After(d):
				case <-r.closed:
					return
				}
			}
			if !r.blocked.Load() && !r.mute[1-p.dst.side].Load() {
				p.dst.deliver(p)
			}
		}
	}
}

func (r *labRouter) close() {
	close(r.closed)
	r.wg.Wait()
}

func (r *labRouter) bind(side labSide, ip net.IP) (*labUDP, error) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil, errors.New("invalid IP")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextPort++
	c := &labUDP{
		router: r, side: side, ap: netip.AddrPortFrom(addr.Unmap(), r.nextPort),
		rxCh: make(chan labPacket, 4096), closed: make(chan struct{}),
	}
	c.local = net.UDPAddrFromAddrPort(c.ap)
	r.sockets[c.ap] = c
	return c, nil
}

func (r *labRouter) send(c *labUDP, to *net.UDPAddr, payload []byte) {
	r.sent[c.side].Add(1)
	ap := to.AddrPort()
	ap = netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	if tap := r.tap.Load(); tap != nil && (*tap)(c.side, c.ap, ap, payload) {
		return
	}
	if r.blocked.Load() || r.mute[c.side].Load() || rand.Float64() < math.Float64frombits(r.loss.Load()) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	dst := r.sockets[ap]
	if dst == nil {
		return
	}
	at := time.Now()
	if r.free[c.side].After(at) {
		at = r.free[c.side]
	}
	at = at.Add(time.Duration(float64(len(payload)*8) / r.mbps * float64(time.Microsecond)))
	r.free[c.side] = at
	select {
	case r.queues[c.side] <- labPacket{at: at.Add(r.oneWay), dst: dst, from: c.local, data: append([]byte(nil), payload...)}:
	default: // the bottleneck's buffer is full
	}
}

// inject delivers a datagram that somebody else sent, under any source.
func (r *labRouter) inject(src, dst netip.AddrPort, b []byte) {
	r.mu.Lock()
	c := r.sockets[dst]
	r.mu.Unlock()
	if c != nil {
		c.deliver(labPacket{dst: c, from: net.UDPAddrFromAddrPort(src), data: append([]byte(nil), b...)})
	}
}

// --- transport.Net endpoint ---

type labNet struct {
	router *labRouter
	side   labSide
	uses   atomic.Int64 // looks at the interfaces, sockets and names asked for

	mu     sync.Mutex
	mine   []*labUDP
	ifaces []*transport.Interface
}

var _ transport.Net = (*labNet)(nil)

// move gives the side a new address, or none: what it has bound so far stays
// silent for good.
func (s *labNet) move(cidr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.mine {
		c.dead.Store(true)
	}
	s.mine, s.ifaces = nil, nil
	if cidr == "" {
		return
	}
	ifc := transport.NewInterface(net.Interface{Index: 1, MTU: 1500, Name: "en0", Flags: net.FlagUp | net.FlagBroadcast})
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	ifc.AddAddress(&net.IPNet{IP: ip, Mask: ipNet.Mask})
	s.ifaces = []*transport.Interface{ifc}
}

func (s *labNet) Interfaces() ([]*transport.Interface, error) {
	s.uses.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*transport.Interface(nil), s.ifaces...), nil
}

func (s *labNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	list, _ := s.Interfaces()
	for _, i := range list {
		if i.Index == index {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *labNet) InterfaceByName(name string) (*transport.Interface, error) {
	list, _ := s.Interfaces()
	for _, i := range list {
		if i.Name == name {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *labNet) ListenUDP(_ string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	s.uses.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ifaces) == 0 {
		return nil, errors.New("cannot assign requested address")
	}
	c, err := s.router.bind(s.side, locAddr.IP)
	if err != nil {
		return nil, err
	}
	s.mine = append(s.mine, c)
	return c, nil
}

func (s *labNet) ListenPacket(string, string) (net.PacketConn, error) {
	return nil, errors.New("forbidden")
}
func (s *labNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, errors.New("forbidden")
}
func (s *labNet) Dial(string, string) (net.Conn, error) { return nil, errors.New("forbidden") }
func (s *labNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *labNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *labNet) ResolveIPAddr(_ string, address string) (*net.IPAddr, error) {
	s.uses.Add(1)
	ip := net.ParseIP(address)
	if ip == nil {
		return nil, errors.New("unresolvable")
	}
	return &net.IPAddr{IP: ip}, nil
}
func (s *labNet) ResolveUDPAddr(_ string, address string) (*net.UDPAddr, error) {
	s.uses.Add(1)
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
func (s *labNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	return nil, errors.New("forbidden")
}
func (s *labNet) CreateDialer(*net.Dialer) transport.Dialer { return nil }
func (s *labNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	return nil
}

// --- UDP socket ---

type labUDP struct {
	side     labSide
	router   *labRouter
	local    *net.UDPAddr
	ap       netip.AddrPort
	dead     atomic.Bool
	rxCh     chan labPacket
	closed   chan struct{}
	closeO   sync.Once
	mu       sync.Mutex
	readDL   time.Time
	dlWakeCh chan struct{}
}

var _ transport.UDPConn = (*labUDP)(nil)

// deliver hands p to the socket's receive buffer and reports whether it got
// there (a closed socket or a full buffer drops it, like real UDP).
func (c *labUDP) deliver(p labPacket) bool {
	if c.dead.Load() {
		return false
	}
	select {
	case <-c.closed:
		return false
	default:
	}
	select {
	case c.rxCh <- p:
		return true
	default:
		return false
	}
}

func (c *labUDP) ReadFrom(p []byte) (int, net.Addr, error) {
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
				return 0, nil, labTimeout{}
			}
			timer = time.NewTimer(rem)
			timeoutCh = timer.C
		}
		select {
		case pkt := <-c.rxCh:
			if timer != nil {
				timer.Stop()
			}
			return copy(p, pkt.data), pkt.from, nil
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-timeoutCh:
			return 0, nil, labTimeout{}
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *labUDP) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFrom(b)
	if err != nil {
		return 0, nil, err
	}
	return n, addr.(*net.UDPAddr), nil
}

func (c *labUDP) ReadMsgUDP(b, _ []byte) (int, int, int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFromUDP(b)
	return n, 0, 0, addr, err
}

func (c *labUDP) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	u, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errors.New("labUDP requires *net.UDPAddr")
	}
	if c.dead.Load() {
		return len(p), nil // the old address is gone: silence
	}
	c.router.send(c, u, p)
	return len(p), nil
}

func (c *labUDP) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) { return c.WriteTo(b, addr) }

func (c *labUDP) WriteMsgUDP(b, _ []byte, addr *net.UDPAddr) (int, int, error) {
	n, err := c.WriteToUDP(b, addr)
	return n, 0, err
}

func (c *labUDP) Read(b []byte) (int, error) {
	n, _, err := c.ReadFrom(b)
	return n, err
}

func (c *labUDP) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func (c *labUDP) Close() error {
	c.closeO.Do(func() {
		c.router.mu.Lock()
		delete(c.router.sockets, c.ap)
		c.router.mu.Unlock()
		close(c.closed)
	})
	return nil
}

func (c *labUDP) LocalAddr() net.Addr  { return c.local }
func (c *labUDP) RemoteAddr() net.Addr { return nil }

func (c *labUDP) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *labUDP) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDL = t
	if c.dlWakeCh != nil {
		close(c.dlWakeCh)
		c.dlWakeCh = make(chan struct{})
	}
	c.mu.Unlock()
	return nil
}

func (c *labUDP) SetWriteDeadline(time.Time) error { return nil }
func (c *labUDP) SetReadBuffer(int) error          { return nil }
func (c *labUDP) SetWriteBuffer(int) error         { return nil }

type labTimeout struct{}

func (labTimeout) Error() string   { return "i/o timeout" }
func (labTimeout) Timeout() bool   { return true }
func (labTimeout) Temporary() bool { return true }

// --- Drop predicates for §13 rows ---
