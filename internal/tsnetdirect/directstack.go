package tsnetdirect

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/control/controlclient"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnauth"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/ipn/localapi"
	"tailscale.com/ipn/store"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/memnet"
	"tailscale.com/net/netmon"
	"tailscale.com/net/tsdial"
	"tailscale.com/tsd"
	"tailscale.com/types/logger"
	"tailscale.com/types/logid"
	"tailscale.com/types/nettype"
	"tailscale.com/wgengine/netstack"
)

type directStackConfig struct {
	Dir           string
	Store         ipn.StateStore
	Hostname      string
	ControlURL    string
	AuthKey       string
	Ephemeral     bool
	AdvertiseTags []string
	Now           func() time.Time
}

// DirectStack is device-slot's dedicated, structurally direct-only embedded
// Tailscale userspace netstack node (replacing tsnet.Server inside
// internal/tsnetdirect). It wires Tailscale's public control plane, ACL filter,
// gVisor userspace netstack, and LocalAPI over an in-memory pipe while using
// directEngine + DirectBind + DirectUDPListener + OnDERPRecv so zero WireGuard
// data packets can ever traverse DERP or Tailscale PeerRelay, zero host TCP
// listeners are ever opened, and only explicitly registered FixedDirectPort
// overlay TCP flows are accepted.
type DirectStack struct {
	cfg directStackConfig

	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc

	sys              *tsd.System
	eng              *directEngine
	netMon           *netmon.Monitor
	dialer           *tsdial.Dialer
	netstack         *netstack.Impl
	lb               *ipnlocal.LocalBackend
	localAPIListener *memnet.Listener
	localAPIServer   *http.Server
	localClient      *local.Client

	mu        sync.Mutex
	listeners map[uint16]*directNetstackListener
	closeOnce sync.Once
}

func startDirectStack(cfg directStackConfig) (_ *DirectStack, reterr error) {
	hostinfo.SetPackage("tsnet")
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Hostname == "" {
		return nil, errors.New("directStack: hostname required")
	}
	if cfg.Store != nil {
		if _, isMem := cfg.Store.(*mem.Store); isMem && !cfg.Ephemeral {
			return nil, errors.New("directStack: in-memory store requires Ephemeral=true")
		}
	}
	if cfg.Dir == "" {
		return nil, errors.New("directStack: state dir required")
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}

	var closers []func()
	defer func() {
		if reterr != nil {
			for i := len(closers) - 1; i >= 0; i-- {
				closers[i]()
			}
		}
	}()

	logf := logger.Discard
	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	closers = append(closers, shutdownCancel)

	sys := tsd.NewSystem()
	closers = append(closers, func() {
		if bus, ok := sys.Bus.GetOK(); ok && bus != nil {
			bus.Close()
		}
	})

	netMon, err := netmon.New(sys.Bus.Get(), logf)
	if err != nil {
		return nil, err
	}
	closers = append(closers, func() { _ = netMon.Close() })

	dialer := &tsdial.Dialer{Logf: logf}
	dialer.SetBus(sys.Bus.Get())
	closers = append(closers, func() { _ = dialer.Close() })

	eng, err := newDirectEngine(logf, directEngineConfig{
		EventBus:      sys.Bus.Get(),
		NetMon:        netMon,
		Dialer:        dialer,
		HealthTracker: sys.HealthTracker.Get(),
		ControlKnobs:  sys.ControlKnobs(),
		ExtraRootCAs:  sys.ExtraRootCAs,
		Metrics:       sys.UserMetricsRegistry(),
		SetSubsystem:  sys.Set,
		Now:           cfg.Now,
	})
	if err != nil {
		return nil, err
	}
	sys.Set(eng)
	sys.HealthTracker.Get().SetMetricsRegistry(sys.UserMetricsRegistry())

	ns, err := netstack.Create(logf, sys.Tun.Get(), eng, sys.MagicSock.Get(), dialer, sys.DNSManager.Get(), sys.ProxyMapper())
	if err != nil {
		return nil, fmt.Errorf("netstack.Create: %w", err)
	}
	ns.SetMetricsRegistry(sys.UserMetricsRegistry())
	sys.Tun.Get().Start()
	sys.Set(ns)
	ns.ProcessLocalIPs = true
	ns.ProcessSubnets = true
	closers = append(closers, func() { _ = ns.Close() })

	st := cfg.Store
	if st == nil {
		stateFile := filepath.Join(cfg.Dir, "tailscaled.state")
		st, err = store.New(logf, stateFile)
		if err != nil {
			return nil, err
		}
	}
	sys.Set(st)

	s := &DirectStack{
		cfg:            cfg,
		shutdownCtx:    shutdownCtx,
		shutdownCancel: shutdownCancel,
		sys:            sys,
		eng:            eng,
		netMon:         netMon,
		dialer:         dialer,
		netstack:       ns,
		listeners:      make(map[uint16]*directNetstackListener),
	}

	ns.GetTCPHandlerForFlow = s.getTCPHandlerForFlow
	ns.GetUDPHandlerForFlow = s.getUDPHandlerForFlow

	dialer.UseNetstackForIP = func(ip netip.Addr) bool {
		if s.lb == nil {
			return false
		}
		_, ok := s.lb.PeerForIP(ip)
		return ok
	}
	dialer.NetstackDialTCP = func(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
		v4, v6 := s.TailscaleIPs()
		src := v4
		if dst.Addr().Is6() {
			src = v6
		}
		tcpConn, derr := ns.DialContextTCPWithBind(ctx, src, dst)
		if derr != nil {
			return nil, derr
		}
		return tcpConn, nil
	}
	dialer.NetstackDialUDP = func(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
		v4, v6 := s.TailscaleIPs()
		src := v4
		if dst.Addr().Is6() {
			src = v6
		}
		udpConn, derr := ns.DialContextUDPWithBind(ctx, src, dst)
		if derr != nil {
			return nil, derr
		}
		return udpConn, nil
	}

	loginFlags := controlclient.LoginDefault
	if cfg.Ephemeral {
		loginFlags = controlclient.LoginEphemeral
	}
	var lid logid.PublicID
	lb, err := ipnlocal.NewLocalBackend(logf, lid, sys, loginFlags|controlclient.LocalBackendStartKeyOSNeutral)
	if err != nil {
		return nil, fmt.Errorf("NewLocalBackend: %w", err)
	}
	lb.SetVarRoot(cfg.Dir)
	s.lb = lb
	if err := ns.Start(lb); err != nil {
		return nil, fmt.Errorf("netstack.Start: %w", err)
	}
	closers = append(closers, lb.Shutdown)

	prefs := ipn.NewPrefs()
	prefs.Hostname = cfg.Hostname
	prefs.WantRunning = true
	prefs.ControlURL = cfg.ControlURL
	prefs.RunWebClient = false
	prefs.AdvertiseTags = append([]string(nil), cfg.AdvertiseTags...)
	if err := lb.Start(ipn.Options{
		UpdatePrefs: prefs,
		AuthKey:     cfg.AuthKey,
	}); err != nil {
		return nil, fmt.Errorf("LocalBackend.Start: %w", err)
	}
	if lb.State() == ipn.NeedsLogin {
		if err := lb.StartLoginInteractive(shutdownCtx); err != nil {
			return nil, fmt.Errorf("StartLoginInteractive: %w", err)
		}
	}

	lah := localapi.NewHandler(localapi.HandlerConfig{
		Actor:    ipnauth.Self,
		Backend:  lb,
		Logf:     logf,
		LogID:    lid,
		EventBus: sys.Bus.Get(),
	})
	lah.PermitRead = true
	lah.PermitWrite = true

	lal := memnet.Listen("local-tailscaled.sock:80")
	s.localAPIListener = lal
	s.localClient = &local.Client{Dial: lal.Dial}
	s.localAPIServer = &http.Server{Handler: lah}
	go func() {
		_ = s.localAPIServer.Serve(lal)
	}()
	closers = append(closers, func() { _ = lal.Close() })

	return s, nil
}

// Up waits until the backend reaches ipn.Running with an assigned tailnet IP.
func (s *DirectStack) Up(ctx context.Context) (*ipnstate.Status, error) {
	watcher, err := s.localClient.WatchIPNBus(ctx, ipn.NotifyInitialState)
	if err != nil {
		return nil, fmt.Errorf("directStack.Up: %w", err)
	}
	defer watcher.Close()

	for {
		n, err := watcher.Next()
		if err != nil {
			return nil, fmt.Errorf("directStack.Up: %w", err)
		}
		if n.ErrMessage != nil {
			return nil, fmt.Errorf("directStack.Up: backend: %s", *n.ErrMessage)
		}
		if n.State != nil && *n.State == ipn.Running {
			status, err := s.localClient.Status(ctx)
			if err != nil {
				return nil, fmt.Errorf("directStack.Up: %w", err)
			}
			if len(status.TailscaleIPs) == 0 {
				return nil, errors.New("directStack.Up: running, but no tailnet IP")
			}
			return status, nil
		}
	}
}

func (s *DirectStack) awaitRunning(ctx context.Context) error {
	st := s.lb.State()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch st {
		case ipn.Running:
			return nil
		case ipn.NeedsLogin, ipn.Starting:
			s.lb.WatchNotifications(ctx, ipn.NotifyInitialState, nil, func(n *ipn.Notify) bool {
				if n.State != nil {
					st = *n.State
				}
				return st == ipn.NeedsLogin || st == ipn.Starting
			})
		default:
			return fmt.Errorf("directStack: backend in state %v", st)
		}
	}
}

// Dial dials an overlay TCP destination via gVisor userspace netstack.
func (s *DirectStack) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	if err := s.awaitRunning(ctx); err != nil {
		return nil, err
	}
	return s.dialer.UserDial(ctx, network, address)
}

// Listen registers an overlay TCP listener inside gVisor userspace netstack.
// It never opens any host OS socket.
func (s *DirectStack) Listen(network, addr string) (net.Listener, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("directStack.Listen: unsupported network %q", network)
	}
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("directStack.Listen: invalid addr %q: %w", addr, err)
	}
	p, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil || p == 0 {
		return nil, fmt.Errorf("directStack.Listen: invalid port %q", portStr)
	}
	port := uint16(p)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.listeners[port]; exists {
		return nil, fmt.Errorf("directStack.Listen: overlay port %d already listening", port)
	}
	ln := &directNetstackListener{
		stack:   s,
		port:    port,
		addr:    addr,
		connCh:  make(chan net.Conn),
		closedc: make(chan struct{}),
	}
	s.listeners[port] = ln
	return ln, nil
}

func (s *DirectStack) getTCPHandlerForFlow(_ netip.AddrPort, dst netip.AddrPort) (func(net.Conn), bool) {
	ip4, ip6 := s.TailscaleIPs()
	if dst.Addr() != ip4 && dst.Addr() != ip6 {
		return nil, true
	}
	s.mu.Lock()
	ln := s.listeners[dst.Port()]
	s.mu.Unlock()
	if ln == nil {
		return nil, true // refuse, never forward to host localhost
	}
	return ln.handle, true
}

func (s *DirectStack) getUDPHandlerForFlow(_, _ netip.AddrPort) (func(nettype.ConnPacketConn), bool) {
	return nil, true // never accept overlay UDP or forward to host localhost
}

// LocalClient returns the in-memory LocalAPI client for this node.
func (s *DirectStack) LocalClient() (*local.Client, error) {
	return s.localClient, nil
}

// TailscaleIPs returns this node's assigned IPv4 and IPv6 tailnet addresses.
func (s *DirectStack) TailscaleIPs() (ip4, ip6 netip.Addr) {
	if s.lb == nil {
		return
	}
	nm := s.lb.NetMapNoPeers()
	if nm == nil {
		return
	}
	for _, pfx := range nm.GetAddresses().All() {
		ip := pfx.Addr()
		if ip.Is6() {
			ip6 = ip
		}
		if ip.Is4() {
			ip4 = ip
		}
	}
	return ip4, ip6
}

// Sys returns the underlying Tailscale subsystem container.
func (s *DirectStack) Sys() *tsd.System { return s.sys }

// DirectBind exposes the structural direct-only WireGuard conn.Bind wrapper.
func (s *DirectStack) DirectBind() *DirectBind { return s.eng.DirectBind() }

// UDPListener exposes the Geneve-dropping OS UDP PacketListener wrapper.
func (s *DirectStack) UDPListener() *DirectUDPListener { return s.eng.UDPListener() }

// Close shuts down listeners, LocalAPI, netstack, LocalBackend, directEngine,
// and all underlying OS UDP sockets.
func (s *DirectStack) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		for _, ln := range s.listeners {
			ln.closeLocked()
		}
		s.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.localAPIServer != nil {
				_ = s.localAPIServer.Shutdown(ctx)
			}
		}()

		if s.shutdownCancel != nil {
			s.shutdownCancel()
		}
		if s.netstack != nil {
			_ = s.netstack.Close()
		}
		if s.lb != nil {
			s.lb.Shutdown()
		}
		if s.netMon != nil {
			_ = s.netMon.Close()
		}
		if s.dialer != nil {
			_ = s.dialer.Close()
		}
		if s.localAPIListener != nil {
			_ = s.localAPIListener.Close()
		}
		wg.Wait()
		if s.sys != nil {
			if bus, ok := s.sys.Bus.GetOK(); ok && bus != nil {
				bus.Close()
			}
		}
	})
	return nil
}

type directNetstackListener struct {
	stack   *DirectStack
	port    uint16
	addr    string
	connCh  chan net.Conn
	closedc chan struct{}
	closed  bool
}

func (ln *directNetstackListener) Accept() (net.Conn, error) {
	select {
	case c := <-ln.connCh:
		return c, nil
	case <-ln.closedc:
		return nil, net.ErrClosed
	}
}

func (ln *directNetstackListener) Addr() net.Addr {
	return directOverlayAddr{network: "tcp", addr: ln.addr}
}

func (ln *directNetstackListener) Close() error {
	ln.stack.mu.Lock()
	defer ln.stack.mu.Unlock()
	return ln.closeLocked()
}

func (ln *directNetstackListener) closeLocked() error {
	if ln.closed {
		return net.ErrClosed
	}
	if cur, ok := ln.stack.listeners[ln.port]; ok && cur == ln {
		delete(ln.stack.listeners, ln.port)
	}
	close(ln.closedc)
	ln.closed = true
	return nil
}

func (ln *directNetstackListener) handle(c net.Conn) {
	select {
	case ln.connCh <- c:
		return
	case <-ln.closedc:
	case <-ln.stack.shutdownCtx.Done():
	case <-time.After(time.Second):
	}
	_ = c.Close()
}

type directOverlayAddr struct {
	network string
	addr    string
}

func (a directOverlayAddr) Network() string { return a.network }
func (a directOverlayAddr) String() string  { return a.addr }
