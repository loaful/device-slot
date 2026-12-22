package cli

// Hermetic network-impairment harness, UDP half (v0.9.0 spec §13).
//
// hxRouter is an in-memory UDP fabric that sits BELOW QUIC/ICE: it is
// plugged into p2p.Provider.NetFactory as FilteredNetConfig.BaseNet, so the
// production FilteredNet, ICE agent, QUIC stack, and lend negotiation all run
// unmodified above it. Each direction (Caller->Host, Host->Caller) has its own
// one-way delay, jitter, bottleneck bandwidth, and seeded random loss, plus an
// optional trigger-based drop predicate used by rows X2/X3/R1.
//
// The harness never names carrier internals (*tunnel.Session, lanes, keys):
// it observes rows only through the CLI surface, screen.sock, the fake device
// sinks, and the Owner's history.jsonl, so the v0.8.2 baseline and the
// post-cut runs measure the same thing.

import (
	"errors"
	"io"
	"math/rand"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/transport/v5"
)

// hxProfile is one direction of a §13 impairment profile.
type hxProfile struct {
	OneWay time.Duration // propagation delay
	Jitter time.Duration // uniform +/- jitter added per packet
	Mbps   float64       // bottleneck bandwidth (0 = unlimited)
	Loss   float64       // random loss probability in [0,1]
}

// hxPathProfile is a symmetric §13 profile (RTT/jitter/Mbps/loss).
type hxPathProfile struct {
	Name string
	RTT  time.Duration
	Jit  time.Duration
	Mbps float64
	Loss float64
}

var (
	hxProfileLAN       = hxPathProfile{Name: "lan", RTT: 8 * time.Millisecond, Jit: 1 * time.Millisecond, Mbps: 50, Loss: 0}
	hxProfileDirectP2P = hxPathProfile{Name: "direct_p2p", RTT: 70 * time.Millisecond, Jit: 5 * time.Millisecond, Mbps: 20, Loss: 0.002}
	hxProfileRelay     = hxPathProfile{Name: "relay", RTT: 110 * time.Millisecond, Jit: 8 * time.Millisecond, Mbps: 20, Loss: 0.002}
)

func (p hxPathProfile) oneWay() hxProfile {
	return hxProfile{OneWay: p.RTT / 2, Jitter: p.Jit, Mbps: p.Mbps, Loss: p.Loss}
}

type hxDir int

const (
	hxC2H hxDir = 0 // Caller -> Host
	hxH2C hxDir = 1 // Host -> Caller
)

func (d hxDir) String() string {
	if d == hxC2H {
		return "c2h"
	}
	return "h2c"
}

// hxDropFunc decides whether to drop one datagram. It runs before random
// loss and sees the router so it can consult trigger state.
type hxDropFunc func(r *hxRouter, dir hxDir, payload []byte) bool

type hxPacket struct {
	data []byte
	from *net.UDPAddr
	quic bool
}

type hxRouter struct {
	callerPrefix netip.Prefix
	callerNew    atomic.Pointer[netip.Addr] // the Caller's address after a move

	mu       sync.Mutex
	sockets  map[netip.AddrPort]*hxUDPConn
	nextPort uint16
	prof     [2]hxProfile
	linkFree [2]time.Time
	lastAt   [2]time.Time
	rng      *rand.Rand

	queues    [2]chan hxScheduled
	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	drop atomic.Pointer[hxDropFunc]
	// extra adds one-way delay (ns); reorder delays a fraction of datagrams
	// past later ones (governor rows).
	extra   atomic.Int64
	reorder atomic.Pointer[hxReorder]

	// Observability (zero-secret counters).
	sent          [2]atomic.Int64
	dropped       [2]atomic.Int64
	hookDropped   [2]atomic.Int64 // drops decided by the drop predicate (the row's impairment fired)
	quicSeen      [2]atomic.Int64 // QUIC (non-STUN) datagrams offered per direction
	quicDelivered [2]atomic.Int64 // QUIC datagrams placed in the far socket's receive buffer per direction
	firstQUICNS   [2]atomic.Int64 // hxNow of the first QUIC datagram per direction

	egressMu sync.Mutex
	largeH2C []int64 // hxNow send times of payload-size Host->Caller QUIC datagrams
}

// hxT0 anchors the harness's single monotonic clock: every cutoff and every
// sink sample uses hxNow, never wall time.
var hxT0 = time.Now()

func hxNow() int64 { return int64(time.Since(hxT0)) }

// hxPayloadDatagramMin separates payload-bearing datagrams from control
// traffic on the direct carrier. The fake device pads every payload record
// (video frames, hxstream lines, bulk data) well above it, while ACKs,
// CONNECTION_CLOSE, and ctl terminal notices stay far below it.
const hxPayloadDatagramMin = 1000

// newHXRouter builds a fabric where every address inside callerPrefix is the
// Caller and every other address is the Host.
func newHXRouter(callerPrefix string, c2h, h2c hxProfile, seed int64) *hxRouter {
	r := &hxRouter{
		callerPrefix: netip.MustParsePrefix(callerPrefix),
		sockets:      map[netip.AddrPort]*hxUDPConn{},
		nextPort:     40000,
		prof:         [2]hxProfile{c2h, h2c},
		rng:          rand.New(rand.NewSource(seed)),
		closed:       make(chan struct{}),
	}
	for i := range r.queues {
		r.queues[i] = make(chan hxScheduled, 8192)
		r.wg.Add(1)
		go r.runQueue(r.queues[i])
	}
	return r
}

func (r *hxRouter) setDrop(fn hxDropFunc) {
	if fn == nil {
		r.drop.Store(nil)
		return
	}
	r.drop.Store(&fn)
}

// isSTUN reports whether b is an RFC 5389 STUN message (ICE checks/consent).
func hxIsSTUN(b []byte) bool {
	return len(b) >= 20 && b[0]&0xC0 == 0 &&
		b[4] == 0x21 && b[5] == 0x12 && b[6] == 0xA4 && b[7] == 0x42
}

func (r *hxRouter) dirOf(from *net.UDPAddr) hxDir {
	if from != nil {
		if a, ok := netip.AddrFromSlice(from.IP); ok && (r.callerPrefix.Contains(a.Unmap()) || r.callerNew.Load() != nil && *r.callerNew.Load() == a.Unmap()) {
			return hxC2H
		}
	}
	return hxH2C
}

func (r *hxRouter) bind(ip net.IP) (*hxUDPConn, error) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return nil, errors.New("hxRouter: invalid IP")
	}
	addr = addr.Unmap()
	r.mu.Lock()
	defer r.mu.Unlock()
	for tries := 0; tries < 20000; tries++ {
		port := r.nextPort
		r.nextPort++
		if r.nextPort < 40000 || r.nextPort > 60000 {
			r.nextPort = 40000
		}
		ap := netip.AddrPortFrom(addr, port)
		if _, used := r.sockets[ap]; used {
			continue
		}
		c := &hxUDPConn{
			router: r,
			local:  &net.UDPAddr{IP: net.IP(addr.AsSlice()), Port: int(port)},
			ap:     ap,
			rxCh:   make(chan hxPacket, 4096),
			closed: make(chan struct{}),
		}
		r.sockets[ap] = c
		return c, nil
	}
	return nil, errors.New("hxRouter out of ports")
}

func (r *hxRouter) unbind(ap netip.AddrPort) {
	r.mu.Lock()
	delete(r.sockets, ap)
	r.mu.Unlock()
}

func (r *hxRouter) send(from, to *net.UDPAddr, payload []byte) {
	if to == nil || to.IP == nil {
		return
	}
	addr, ok := netip.AddrFromSlice(to.IP)
	if !ok {
		return
	}
	dir := r.dirOf(from)
	now := hxNow()
	r.sent[dir].Add(1)
	quic := !hxIsSTUN(payload)
	if quic {
		if r.quicSeen[dir].Add(1) == 1 {
			r.firstQUICNS[dir].Store(now)
		}
		if dir == hxH2C && len(payload) >= hxPayloadDatagramMin {
			r.egressMu.Lock()
			r.largeH2C = append(r.largeH2C, now)
			r.egressMu.Unlock()
		}
	}
	if fn := r.drop.Load(); fn != nil && (*fn)(r, dir, payload) {
		r.dropped[dir].Add(1)
		r.hookDropped[dir].Add(1)
		return
	}
	ap := netip.AddrPortFrom(addr.Unmap(), uint16(to.Port))
	pkt := hxPacket{
		data: append([]byte(nil), payload...),
		from: &net.UDPAddr{IP: append(net.IP(nil), from.IP...), Port: from.Port},
		quic: quic,
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.prof[dir]
	if p.Loss > 0 && r.rng.Float64() < p.Loss {
		r.dropped[dir].Add(1)
		return
	}
	dst := r.sockets[ap]
	if dst == nil {
		return
	}
	wall := time.Now()
	start := wall
	if p.Mbps > 0 {
		if r.linkFree[dir].After(start) {
			start = r.linkFree[dir]
		}
		ser := time.Duration(float64(len(payload)*8) / (p.Mbps * 1e6) * float64(time.Second))
		start = start.Add(ser)
		r.linkFree[dir] = start
	}
	jit := time.Duration(0)
	if p.Jitter > 0 {
		jit = time.Duration(r.rng.Int63n(int64(2*p.Jitter))) - p.Jitter
	}
	at := start.Add(p.OneWay + jit + time.Duration(r.extra.Load()))
	if ro := r.reorder.Load(); ro != nil && quic && r.rng.Float64() < ro.P {
		// Delivered after datagrams sent later: reordering, not loss.
		time.AfterFunc(time.Until(at.Add(ro.By)), func() {
			select {
			case <-r.closed:
			default:
				if dst.deliver(pkt) {
					r.quicDelivered[dir].Add(1)
				}
			}
		})
		return
	}
	// Jitter never reorders: delivery times are monotonic per direction, as
	// on a single bottleneck queue (spec §13 profiles are RTT/jitter, not
	// reordering; QUIC would read reordering as loss). Timestamp assignment
	// and queue insertion happen under the same lock, so concurrent senders
	// cannot enqueue out of order.
	if at.Before(r.lastAt[dir]) {
		at = r.lastAt[dir]
	}
	r.lastAt[dir] = at
	select {
	case r.queues[dir] <- hxScheduled{at: at, dst: dst, dir: dir, pkt: pkt}:
	default:
		r.dropped[dir].Add(1) // bottleneck queue overflow
	}
}

// largeH2CBetween counts Host->Caller QUIC datagrams of payload size sent
// in (lo, hi] (hxNow clock): the Host's direct carrier egress meter.
func (r *hxRouter) largeH2CBetween(lo, hi int64) (n int) {
	r.egressMu.Lock()
	defer r.egressMu.Unlock()
	for _, v := range r.largeH2C {
		if v > lo && v <= hi {
			n++
		}
	}
	return
}

// move gives one side a new address: every socket it has bound so far stays
// dead for good, as after a Wi-Fi change; sockets bound later work.
func (r *hxRouter) move(ep *hxEndpointNet, caller bool, cidr string) {
	ip, _, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	oldIP := ep.addr
	if caller {
		a, _ := netip.AddrFromSlice(ip)
		a = a.Unmap()
		r.callerNew.Store(&a)
	}
	ep.set("en0", cidr)
	r.mu.Lock()
	defer r.mu.Unlock()
	for ap, c := range r.sockets {
		if o, ok := netip.AddrFromSlice(oldIP); ok && ap.Addr() == o.Unmap() {
			c.dead.Store(true)
		}
	}
}

type hxScheduled struct {
	at  time.Time
	dst *hxUDPConn
	dir hxDir
	pkt hxPacket
}

func (r *hxRouter) runQueue(q <-chan hxScheduled) {
	defer r.wg.Done()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		select {
		case <-r.closed:
			return
		case s := <-q:
			if d := time.Until(s.at); d > 0 {
				timer.Reset(d)
				select {
				case <-timer.C:
				case <-r.closed:
					return
				}
			}
			if s.dst.deliver(s.pkt) && s.pkt.quic {
				r.quicDelivered[s.dir].Add(1)
			}
		}
	}
}

func (r *hxRouter) Close() {
	r.closeOnce.Do(func() { close(r.closed) })
	r.wg.Wait()
}

// --- transport.Net endpoint ---

type hxEndpointNet struct {
	router *hxRouter
	mu     sync.Mutex
	addr   net.IP // the current or, while down, the last address
	ifaces []*transport.Interface
}

var _ transport.Net = (*hxEndpointNet)(nil)

func newHXEndpointNet(r *hxRouter, name, cidr string) *hxEndpointNet {
	s := &hxEndpointNet{router: r}
	s.set(name, cidr)
	return s
}

func (s *hxEndpointNet) set(name, cidr string) {
	ifc := transport.NewInterface(net.Interface{Index: 1, MTU: 1500, Name: name, Flags: net.FlagUp | net.FlagBroadcast})
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	ifc.AddAddress(&net.IPNet{IP: ip, Mask: ipNet.Mask})
	s.mu.Lock()
	s.addr, s.ifaces = ip, []*transport.Interface{ifc}
	s.mu.Unlock()
}

// down takes the only address away, as a Wi-Fi change does at its start.
func (s *hxEndpointNet) down() {
	s.mu.Lock()
	s.ifaces = nil
	s.mu.Unlock()
}

func (s *hxEndpointNet) Interfaces() ([]*transport.Interface, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*transport.Interface(nil), s.ifaces...), nil
}

func (s *hxEndpointNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	list, _ := s.Interfaces()
	for _, i := range list {
		if i.Index == index {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *hxEndpointNet) InterfaceByName(name string) (*transport.Interface, error) {
	list, _ := s.Interfaces()
	for _, i := range list {
		if i.Name == name {
			return i, nil
		}
	}
	return nil, errors.New("not found")
}

func (s *hxEndpointNet) ListenUDP(_ string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	return s.router.bind(locAddr.IP)
}

func (s *hxEndpointNet) ListenPacket(string, string) (net.PacketConn, error) {
	return nil, errors.New("forbidden")
}
func (s *hxEndpointNet) ListenTCP(string, *net.TCPAddr) (transport.TCPListener, error) {
	return nil, errors.New("forbidden")
}
func (s *hxEndpointNet) Dial(string, string) (net.Conn, error) { return nil, errors.New("forbidden") }
func (s *hxEndpointNet) DialUDP(string, *net.UDPAddr, *net.UDPAddr) (transport.UDPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *hxEndpointNet) DialTCP(string, *net.TCPAddr, *net.TCPAddr) (transport.TCPConn, error) {
	return nil, errors.New("forbidden")
}
func (s *hxEndpointNet) ResolveIPAddr(_ string, address string) (*net.IPAddr, error) {
	ip := net.ParseIP(address)
	if ip == nil {
		return nil, errors.New("unresolvable")
	}
	return &net.IPAddr{IP: ip}, nil
}
func (s *hxEndpointNet) ResolveUDPAddr(_ string, address string) (*net.UDPAddr, error) {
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
func (s *hxEndpointNet) ResolveTCPAddr(string, string) (*net.TCPAddr, error) {
	return nil, errors.New("forbidden")
}
func (s *hxEndpointNet) CreateDialer(*net.Dialer) transport.Dialer { return nil }
func (s *hxEndpointNet) CreateListenConfig(*net.ListenConfig) transport.ListenConfig {
	return nil
}

// --- UDP socket ---

type hxUDPConn struct {
	router   *hxRouter
	local    *net.UDPAddr
	ap       netip.AddrPort
	dead     atomic.Bool
	rxCh     chan hxPacket
	closed   chan struct{}
	closeO   sync.Once
	mu       sync.Mutex
	readDL   time.Time
	dlWakeCh chan struct{}
}

var _ transport.UDPConn = (*hxUDPConn)(nil)

// deliver hands p to the socket's receive buffer and reports whether it got
// there (a closed socket or a full buffer drops it, like real UDP).
func (c *hxUDPConn) deliver(p hxPacket) bool {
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

func (c *hxUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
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
				return 0, nil, hxTimeoutErr{}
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
			return 0, nil, hxTimeoutErr{}
		case <-wake:
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *hxUDPConn) ReadFromUDP(b []byte) (int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFrom(b)
	if err != nil {
		return 0, nil, err
	}
	return n, addr.(*net.UDPAddr), nil
}

func (c *hxUDPConn) ReadMsgUDP(b, _ []byte) (int, int, int, *net.UDPAddr, error) {
	n, addr, err := c.ReadFromUDP(b)
	return n, 0, 0, addr, err
}

func (c *hxUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	u, ok := addr.(*net.UDPAddr)
	if !ok {
		return 0, errors.New("hxUDPConn requires *net.UDPAddr")
	}
	if c.dead.Load() {
		return len(p), nil // the old address is gone: silence
	}
	c.router.send(c.local, u, p)
	return len(p), nil
}

func (c *hxUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) { return c.WriteTo(b, addr) }

func (c *hxUDPConn) WriteMsgUDP(b, _ []byte, addr *net.UDPAddr) (int, int, error) {
	n, err := c.WriteToUDP(b, addr)
	return n, 0, err
}

func (c *hxUDPConn) Read(b []byte) (int, error) {
	n, _, err := c.ReadFrom(b)
	return n, err
}

func (c *hxUDPConn) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func (c *hxUDPConn) Close() error {
	c.closeO.Do(func() {
		c.router.unbind(c.ap)
		close(c.closed)
	})
	return nil
}

func (c *hxUDPConn) LocalAddr() net.Addr  { return c.local }
func (c *hxUDPConn) RemoteAddr() net.Addr { return nil }

func (c *hxUDPConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *hxUDPConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDL = t
	if c.dlWakeCh != nil {
		close(c.dlWakeCh)
		c.dlWakeCh = make(chan struct{})
	}
	c.mu.Unlock()
	return nil
}

func (c *hxUDPConn) SetWriteDeadline(time.Time) error { return nil }
func (c *hxUDPConn) SetReadBuffer(int) error          { return nil }
func (c *hxUDPConn) SetWriteBuffer(int) error         { return nil }

type hxTimeoutErr struct{}

func (hxTimeoutErr) Error() string   { return "i/o timeout" }
func (hxTimeoutErr) Timeout() bool   { return true }
func (hxTimeoutErr) Temporary() bool { return true }

// --- Drop predicates for §13 rows ---

// hxDropUDPUntil blocks every datagram until d after the first one the
// fabric saw (ICE starts at t=0 of the race), then passes everything (X4:
// late ICE).
func hxDropUDPUntil(d time.Duration) hxDropFunc {
	return hxDropUDPUntilMark(d, nil)
}

// hxDropUDPUntilMark is hxDropUDPUntil that stores the opening time
// (hxNow) in opened.
func hxDropUDPUntilMark(d time.Duration, opened *atomic.Int64) hxDropFunc {
	var first atomic.Int64
	return func(*hxRouter, hxDir, []byte) bool {
		now := hxNow()
		if first.CompareAndSwap(0, now) && opened != nil {
			opened.Store(now + int64(d))
		}
		return time.Duration(now-first.Load()) < d
	}
}

// hxReorder delays fraction P of QUIC datagrams by By past later ones.
type hxReorder struct {
	P  float64
	By time.Duration
}

// hxDropRandom drops fraction p of QUIC datagrams in both directions.
func hxDropRandom(p float64, seed int64) hxDropFunc {
	var mu sync.Mutex
	rng := rand.New(rand.NewSource(seed))
	return func(_ *hxRouter, _ hxDir, payload []byte) bool {
		if hxIsSTUN(payload) {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		return rng.Float64() < p
	}
}

// hxDropCounted drops k of every n QUIC datagrams per direction, spread
// evenly (an exact loss fraction for the threshold rows).
func hxDropCounted(k, n int) hxDropFunc {
	var count [2]atomic.Int64
	return func(_ *hxRouter, dir hxDir, payload []byte) bool {
		if hxIsSTUN(payload) {
			return false
		}
		i := int(count[dir].Add(1)-1) % n
		return i*k%n < k
	}
}

// hxDropLarger drops every QUIC datagram larger than n bytes (D2:
// size-dependent loss; ctl stays healthy).
func hxDropLarger(n int) hxDropFunc {
	return func(_ *hxRouter, _ hxDir, payload []byte) bool { return !hxIsSTUN(payload) && len(payload) > n }
}

// hxDropAllUDP blocks every datagram (X2: UDP blocked, no IPv6/TURN).
func hxDropAllUDP(*hxRouter, hxDir, []byte) bool { return true }

// hxDropC2HAfterServerFlight drops every Caller->Host datagram once a Host
// QUIC (non-STUN) datagram has been delivered to the Caller, i.e. the
// server's handshake flight arrived (X3, #27 per agy-10's probe). STUN in
// either direction passes until then so ICE selects a pair normally.
func hxDropC2HAfterServerFlight(r *hxRouter, dir hxDir, _ []byte) bool {
	return dir == hxC2H && r.quicDelivered[hxH2C].Load() > 0
}

// hxDropAllAfterICE drops every datagram in both directions once either side
// has emitted its first QUIC datagram (X3 variant: all UDP lost after ICE).
// The counters already include the datagram being judged, so the very first
// QUIC datagram is dropped too.
func hxDropAllAfterICE(r *hxRouter, _ hxDir, _ []byte) bool {
	return r.quicSeen[hxC2H].Load() > 0 || r.quicSeen[hxH2C].Load() > 0
}
