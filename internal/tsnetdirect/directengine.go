package tsnetdirect

import (
	"context"
	crand "crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gaissmai/bart"
	"github.com/tailscale/wireguard-go/device"
	"github.com/tailscale/wireguard-go/tun"
	"go4.org/mem"
	"tailscale.com/control/controlknobs"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/health"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/dns"
	"tailscale.com/net/dns/resolver"
	"tailscale.com/net/netmon"
	"tailscale.com/net/packet"
	"tailscale.com/net/routemanager"
	"tailscale.com/net/sockstats"
	"tailscale.com/net/tsdial"
	"tailscale.com/net/tstun"
	"tailscale.com/syncs"
	"tailscale.com/tailcfg"
	"tailscale.com/types/events"
	"tailscale.com/types/ipproto"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
	"tailscale.com/util/checkchange"
	"tailscale.com/util/eventbus"
	"tailscale.com/util/execqueue"
	"tailscale.com/util/usermetric"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/filter"
	"tailscale.com/wgengine/magicsock"
	"tailscale.com/wgengine/router"
	"tailscale.com/wgengine/wgcfg"
	"tailscale.com/wgengine/wgint"
	"tailscale.com/wgengine/wglog"
)

type directEngineConfig struct {
	EventBus      *eventbus.Bus
	NetMon        *netmon.Monitor
	Dialer        *tsdial.Dialer
	HealthTracker *health.Tracker
	ControlKnobs  *controlknobs.Knobs
	ExtraRootCAs  *x509.CertPool
	Metrics       *usermetric.Registry
	ListenPort    uint16
	SetSubsystem  func(any)
	Now           func() time.Time
}

// directEngine implements wgengine.Engine with structural direct-only WireGuard
// data enforcement on BOTH host and caller nodes:
//  1. magicsock.Options.OnDERPRecv drops 100% of non-disco packets arriving over
//     DERP before peer lookup or wireguard-go decryption while keeping DISCO
//     CallMeMaybe/Ping/Pong signaling live over DERP.
//  2. magicsock.Options.TestOnlyPacketListener binds real OS udp4/udp6 sockets
//     wrapped in DirectUDPListener, dropping 100% of Geneve PeerRelay datagrams
//     on BOTH ingress and egress before magicsock or wireguard-go sees them.
//  3. wgcfg.NewDevice uses DirectBind wrapping magicConn.Bind() so WireGuard's
//     actual post-encryption Send() writes strictly via DirectUDPListener and
//     never calls magicsock's DERP or PeerRelay send codepaths.
//  4. UpdateStatus overlays DirectBind's live direct routes onto PeerStatus so
//     LocalClient.Status always reflects truthful direct CurAddr evidence.
type directEngine struct {
	eventBus    *eventbus.Bus
	eventClient *eventbus.Client

	linkChangeQueue execqueue.ExecQueue

	logf           logger.Logf
	wgLogger       *wglog.Logger
	reqCh          chan struct{}
	waitCh         chan struct{}
	stopHeartbeat  chan struct{}
	heartbeatDone  chan struct{}
	tundev         *tstun.Wrapper
	wgdev          *device.Device
	router         router.Router
	dialer         *tsdial.Dialer
	confListenPort uint16
	dns            *dns.Manager
	magicConn      *magicsock.Conn
	udpListener    *DirectUDPListener
	directBind     *DirectBind
	netMon         *netmon.Monitor
	health         *health.Tracker
	controlKnobs   *controlknobs.Knobs
	nowFn          func() time.Time

	wgLock sync.Mutex

	peerForIPFn  atomic.Pointer[func(netip.Addr) (wgengine.PeerForIP, bool)]
	peerConfigFn atomic.Pointer[func(key.NodePublic) (wgcfg.PeerConfig, bool)]

	lastCfg       wgcfg.Config
	lastRouter    *router.Config
	lastDNSConfig dns.ConfigView

	mu                       sync.Mutex
	selfNode                 tailcfg.NodeView
	closing                  bool
	statusCallback           wgengine.StatusCallback
	endpoints                []tailcfg.Endpoint
	lastStatusAsOf           time.Time
	pongCallback             map[[8]byte]func(packet.TSMPPongReply)
	icmpEchoResponseCallback map[uint32]func()
	derpHeartbeatMisses      map[key.NodePublic]int

	wgPeerLookup syncs.AtomicValue[func(wgString string) (tsString string, ok bool)]
}

var _ wgengine.Engine = (*directEngine)(nil)

func newDirectEngine(logf logger.Logf, conf directEngineConfig) (_ *directEngine, reterr error) {
	if logf == nil {
		logf = logger.Discard
	}
	if conf.Metrics == nil {
		return nil, errors.New("directEngine: Metrics is required")
	}
	if conf.NetMon == nil {
		return nil, errors.New("directEngine: NetMon is required")
	}
	if conf.Dialer == nil {
		return nil, errors.New("directEngine: Dialer is required")
	}
	if conf.Now == nil {
		conf.Now = time.Now
	}

	var closers []func()
	defer func() {
		if reterr != nil {
			for i := len(closers) - 1; i >= 0; i-- {
				closers[i]()
			}
		}
	}()

	fakeTun := tstun.NewFake()
	tsTUNDev := tstun.Wrap(logf, fakeTun, conf.Metrics, conf.EventBus)
	closers = append(closers, func() { _ = tsTUNDev.Close() })

	rtr := router.NewFake(logf)
	noopDNS, err := dns.NewNoopManager()
	if err != nil {
		return nil, err
	}

	e := &directEngine{
		eventBus:            conf.EventBus,
		logf:                logf,
		reqCh:               make(chan struct{}, 1),
		waitCh:              make(chan struct{}),
		stopHeartbeat:       make(chan struct{}),
		heartbeatDone:       make(chan struct{}),
		tundev:              tsTUNDev,
		router:              rtr,
		dialer:              conf.Dialer,
		confListenPort:      conf.ListenPort,
		netMon:              conf.NetMon,
		health:              conf.HealthTracker,
		controlKnobs:        conf.ControlKnobs,
		nowFn:               conf.Now,
		derpHeartbeatMisses: make(map[key.NodePublic]int),
	}

	tunName, _ := fakeTun.Name()
	conf.Dialer.SetTUNName(tunName)
	conf.Dialer.SetNetMon(e.netMon)
	conf.Dialer.SetBus(e.eventBus)
	e.dns = dns.NewManager(logf, noopDNS, e.health, conf.Dialer, noopDNSLinkSelector{}, conf.ControlKnobs, runtime.GOOS, e.eventBus)
	sockstats.SetNetMon(e.netMon)

	e.udpListener = newDirectUDPListener(logf, e.netMon)

	endpointsFn := func(endpoints []tailcfg.Endpoint) {
		e.mu.Lock()
		e.endpoints = append(e.endpoints[:0], endpoints...)
		e.mu.Unlock()
		e.RequestStatus()
	}

	// Wall 1 & Wall 2: OnDERPRecv structurally drops every non-disco WireGuard
	// packet arriving over DERP (while keeping DISCO CallMeMaybe/Ping/Pong live),
	// and TestOnlyPacketListener wraps the real OS udp4/udp6 sockets in
	// DirectUDPListener to drop every Geneve PeerRelay datagram on RX and TX.
	var bindRef atomic.Pointer[DirectBind]
	mc, err := magicsock.NewConn(magicsock.Options{
		EventBus:               e.eventBus,
		Logf:                   logf,
		Port:                   conf.ListenPort,
		UDPSockets:             1,
		EndpointsFunc:          endpointsFn,
		DERPActiveFunc:         e.RequestStatus,
		IdleFunc:               e.tundev.IdleDuration,
		TestOnlyPacketListener: e.udpListener,
		OnDERPRecv: func(_ tailcfg.DERPRegionID, src key.NodePublic, _ []byte) bool {
			if db := bindRef.Load(); db != nil {
				db.NoteBlockedDERPRx(src)
			}
			return true
		},
		NetMon:        e.netMon,
		HealthTracker: e.health,
		ExtraRootCAs:  conf.ExtraRootCAs,
		Metrics:       conf.Metrics,
		ControlKnobs:  conf.ControlKnobs,
		PeerByKeyFunc: e.PeerByKey,
	})
	if err != nil {
		return nil, fmt.Errorf("directEngine magicsock.NewConn: %w", err)
	}
	e.magicConn = mc
	closers = append(closers, func() { _ = e.magicConn.Close() })
	e.magicConn.SetNetworkUp(e.netMon.InterfaceState().AnyInterfaceUp())

	// Wall 3: wrap magicConn.Bind() in DirectBind at wireguard-go's exact
	// Send/Receive seam.
	e.directBind = newDirectBind(e.magicConn.Bind(), e.udpListener, e.nowFn)
	bindRef.Store(e.directBind)

	tsTUNDev.SetDiscoKey(e.magicConn.DiscoPublicKey())

	e.wgLogger = wglog.NewLogger(logf, func(wgString string) (string, bool) {
		fn, ok := e.wgPeerLookup.LoadOk()
		if !ok || fn == nil {
			return "", false
		}
		return fn(wgString)
	})
	e.tundev.OnTSMPPongReceived = func(pong packet.TSMPPongReply) {
		e.mu.Lock()
		cb := e.pongCallback[pong.Data]
		if cb != nil {
			delete(e.pongCallback, pong.Data)
		}
		e.mu.Unlock()
		if cb != nil {
			go cb(pong)
		}
	}
	e.tundev.OnICMPEchoResponseReceived = func(p *packet.Parsed) bool {
		idSeq := p.EchoIDSeq()
		e.mu.Lock()
		cb := e.icmpEchoResponseCallback[idSeq]
		if cb != nil {
			delete(e.icmpEchoResponseCallback, idSeq)
		}
		e.mu.Unlock()
		if cb == nil {
			return false
		}
		go cb()
		return true
	}

	e.wgdev = wgcfg.NewDevice(e.tundev, e.directBind, e.wgLogger.DeviceLogger)
	closers = append(closers, e.wgdev.Close)

	go func() {
		up := false
		for event := range e.tundev.EventsUpDown() {
			if event&tun.EventUp != 0 && !up {
				e.RequestStatus()
				up = true
			}
			if event&tun.EventDown != 0 && up {
				e.RequestStatus()
				up = false
			}
		}
	}()

	go func() {
		select {
		case <-e.wgdev.Wait():
			e.mu.Lock()
			closing := e.closing
			e.mu.Unlock()
			if !closing {
				e.Close()
			}
		case <-e.waitCh:
		}
	}()

	if err := e.wgdev.Up(); err != nil {
		return nil, fmt.Errorf("directEngine wgdev.Up: %w", err)
	}
	if err := e.router.Up(); err != nil {
		return nil, fmt.Errorf("directEngine router.Up: %w", err)
	}
	tsTUNDev.SetLinkFeaturesPostUp(e.controlKnobs)
	if err := e.router.Set(nil); err != nil {
		return nil, fmt.Errorf("directEngine router.Set(nil): %w", err)
	}

	ec := e.eventBus.Client("directEngine")
	eventbus.SubscribeFunc(ec, func(cd netmon.ChangeDelta) {
		e.linkChangeQueue.Add(func() { e.linkChange(&cd) })
	})
	eventbus.SubscribeFunc(ec, func(update events.DiscoKeyAdvertisement) {
		if e.magicConn == nil {
			return
		}
		peer, ok := e.peerForIP(update.Src)
		if !ok {
			return
		}
		e.magicConn.HandleDiscoKeyAdvertisement(peer.Node, packet.TSMPDiscoKeyAdvertisement{Key: update.Key})
	})
	e.eventClient = ec

	e.netMon.Start()

	if conf.SetSubsystem != nil {
		conf.SetSubsystem(e.tundev)
		conf.SetSubsystem(e.magicConn)
		conf.SetSubsystem(e.dns)
		conf.SetSubsystem(e.router)
		conf.SetSubsystem(conf.Dialer)
		conf.SetSubsystem(e.netMon)
	}

	go e.directHeartbeatLoop()
	return e, nil
}

func (e *directEngine) DirectBind() *DirectBind         { return e.directBind }
func (e *directEngine) UDPListener() *DirectUDPListener { return e.udpListener }

func (e *directEngine) directHeartbeatLoop() {
	defer close(e.heartbeatDone)
	ticker := time.NewTicker(directHeartbeatIdleAfter)
	defer ticker.Stop()
	for {
		select {
		case <-e.stopHeartbeat:
			return
		case <-ticker.C:
			targets := e.directBind.peersNeedingHeartbeat(e.nowFn())
			for _, tgt := range targets {
				pip, ok := e.peerForIP(tgt.peerIP)
				if !ok || pip.IsSelf {
					continue
				}
				res := &ipnstate.PingResult{IP: tgt.peerIP.String()}
				peerKey := tgt.peerKey
				e.magicConn.Ping(pip.Node, res, 0, func(r *ipnstate.PingResult) {
					if r == nil || r.Err != "" {
						return
					}
					if r.Endpoint != "" && r.PeerRelay == "" && r.DERPRegionID == 0 {
						if ap, err := netip.ParseAddrPort(r.Endpoint); err == nil {
							e.directBind.SeedDirectRoute(peerKey, ap)
							e.mu.Lock()
							delete(e.derpHeartbeatMisses, peerKey)
							e.mu.Unlock()
						}
						return
					}
					if r.DERPRegionID != 0 || r.PeerRelay != "" {
						// Require two consecutive DERP/PeerRelay-only heartbeat
						// replies without direct UDP recovery so a single
						// loopback DERP-vs-UDP race cannot drop a healthy path,
						// while a real mid-session UDP cut aborts within ~3s.
						e.mu.Lock()
						e.derpHeartbeatMisses[peerKey]++
						misses := e.derpHeartbeatMisses[peerKey]
						if misses >= 2 {
							delete(e.derpHeartbeatMisses, peerKey)
						}
						e.mu.Unlock()
						if misses >= 2 {
							reason := "tailscale_relayed_data_blocked"
							if r.PeerRelay != "" {
								reason = "tailscale_peer_relay_blocked"
							}
							e.directBind.InvalidatePeerRoute(peerKey, reason)
						}
					}
				})
			}
		}
	}
}

func (e *directEngine) Reconfig(cfg *wgcfg.Config, routerCfg *router.Config, dnsCfg *dns.Config) error {
	if routerCfg == nil {
		panic("routerCfg must not be nil")
	}
	if dnsCfg == nil {
		panic("dnsCfg must not be nil")
	}

	e.wgLock.Lock()
	defer e.wgLock.Unlock()
	e.tundev.SetWGConfig(cfg)

	listenPort := e.confListenPort
	if e.controlKnobs != nil && e.controlKnobs.RandomizeClientPort.Load() {
		listenPort = 0
	}
	peerMTUEnable := e.magicConn.ShouldPMTUD()

	engineChanged := !e.lastCfg.Equal(cfg)
	routerChanged := checkchange.Update(&e.lastRouter, routerCfg)
	dnsChanged := buildfeatures.HasDNS && !e.lastDNSConfig.Equal(dnsCfg.View())
	if dnsChanged {
		e.lastDNSConfig = dnsCfg.View()
	}
	listenPortChanged := listenPort != e.magicConn.LocalPort()
	peerMTUChanged := peerMTUEnable != e.magicConn.PeerMTUEnabled()

	if !engineChanged && !routerChanged && !dnsChanged && !listenPortChanged && !peerMTUChanged {
		return wgengine.ErrNoChanges
	}

	if !e.lastCfg.PrivateKey.Equal(cfg.PrivateKey) {
		if err := e.magicConn.SetPrivateKey(cfg.PrivateKey); err != nil {
			e.logf("directEngine: SetPrivateKey: %v", err)
		}
		if err := e.wgdev.SetPrivateKey(key.NodePrivateAs[device.NoisePrivateKey](cfg.PrivateKey)); err != nil {
			e.logf("directEngine: wgdev.SetPrivateKey: %v", err)
		}
	}
	e.lastCfg = *cfg.Clone()

	e.magicConn.SetPreferredPort(listenPort)
	e.magicConn.UpdatePMTUD()

	var routerErr, dnsErr error
	if routerChanged {
		routerErr = e.router.Set(routerCfg)
		if e.health != nil {
			e.health.SetRouterHealth(routerErr)
		}
	}
	if buildfeatures.HasDNS && (routerChanged || dnsChanged) {
		e.dialer.SetRoutes(nil, nil)
		dnsErr = e.dns.Set(*dnsCfg)
		if e.health != nil {
			e.health.SetDNSHealth(dnsErr)
		}
	}
	return errors.Join(routerErr, dnsErr)
}

func (e *directEngine) ResetAndStop() (*wgengine.Status, error) {
	if err := e.Reconfig(&wgcfg.Config{}, &router.Config{}, &dns.Config{}); err != nil && !errors.Is(err, wgengine.ErrNoChanges) {
		return nil, err
	}
	return e.getStatus()
}

func (e *directEngine) SetPeerForIPFunc(fn func(netip.Addr) (wgengine.PeerForIP, bool)) {
	if fn == nil {
		e.peerForIPFn.Store(nil)
		return
	}
	e.peerForIPFn.Store(&fn)
}

func (e *directEngine) peerForIP(ip netip.Addr) (ret wgengine.PeerForIP, ok bool) {
	if !ip.IsValid() {
		return ret, false
	}
	if fn := e.peerForIPFn.Load(); fn != nil {
		return (*fn)(ip)
	}
	return ret, false
}

func (e *directEngine) GetFilter() *filter.Filter           { return e.tundev.GetFilter() }
func (e *directEngine) SetFilter(filt *filter.Filter)       { e.tundev.SetFilter(filt) }
func (e *directEngine) GetJailedFilter() *filter.Filter     { return e.tundev.GetJailedFilter() }
func (e *directEngine) SetJailedFilter(filt *filter.Filter) { e.tundev.SetJailedFilter(filt) }
func (e *directEngine) SetPeerRoutes(native4, native6 netip.Addr, routes *bart.Table[*routemanager.PeerRoute]) {
	e.tundev.SetPeerRoutes(native4, native6, routes)
}

func (e *directEngine) SetStatusCallback(cb wgengine.StatusCallback) {
	e.mu.Lock()
	e.statusCallback = cb
	e.mu.Unlock()
}

func (e *directEngine) getStatusCallback() wgengine.StatusCallback {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.statusCallback
}

func (e *directEngine) PeerByKey(pubKey key.NodePublic) (_ wgint.Peer, ok bool) {
	e.wgLock.Lock()
	dev := e.wgdev
	e.wgLock.Unlock()
	if dev == nil {
		return wgint.Peer{}, false
	}
	peer, ok := dev.LookupActivePeer(pubKey.Raw32())
	if !ok {
		return wgint.Peer{}, false
	}
	return wgint.PeerOf(peer), true
}

func (e *directEngine) getStatus() (*wgengine.Status, error) {
	derpConns := e.magicConn.DERPs()
	e.mu.Lock()
	closing := e.closing
	localAddrs := slices.Clone(e.endpoints)
	asOf := time.Now()
	if !asOf.After(e.lastStatusAsOf) {
		asOf = e.lastStatusAsOf.Add(1)
	}
	e.lastStatusAsOf = asOf
	e.mu.Unlock()
	if closing {
		return nil, wgengine.ErrEngineClosing
	}

	var peerKeys []key.NodePublic
	e.wgdev.RemoveMatchingPeers(func(pk device.NoisePublicKey) bool {
		peerKeys = append(peerKeys, key.NodePublicFromRaw32(mem.B(pk[:])))
		return false
	})

	peers := make([]ipnstate.PeerStatusLite, 0, len(peerKeys))
	for _, k := range peerKeys {
		if peer, ok := e.PeerByKey(k); ok {
			peers = append(peers, ipnstate.PeerStatusLite{
				NodeKey:       k,
				RxBytes:       int64(peer.RxBytes()),
				TxBytes:       int64(peer.TxBytes()),
				LastHandshake: peer.LastHandshake(),
			})
		}
	}
	return &wgengine.Status{
		AsOf:       asOf,
		LocalAddrs: localAddrs,
		Peers:      peers,
		DERPs:      derpConns,
	}, nil
}

func (e *directEngine) RequestStatus() {
	select {
	case e.reqCh <- struct{}{}:
	default:
	}
	select {
	case <-e.reqCh:
		s, err := e.getStatus()
		if s == nil && err == nil {
			return
		}
		if cb := e.getStatusCallback(); cb != nil {
			cb(s, err)
		}
	default:
	}
}

func (e *directEngine) Close() {
	if e.eventClient != nil {
		e.eventClient.Close()
	}
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer drainCancel()
	e.linkChangeQueue.ShutdownAndWait(drainCtx)

	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return
	}
	e.closing = true
	e.mu.Unlock()

	close(e.stopHeartbeat)
	<-e.heartbeatDone

	_ = e.magicConn.Close()
	e.dns.Down()
	_ = e.router.Close()
	e.wgdev.Close()
	_ = e.tundev.Close()
	close(e.waitCh)
}

func (e *directEngine) Done() <-chan struct{} { return e.waitCh }

func (e *directEngine) SetSelfNode(self tailcfg.NodeView) {
	e.mu.Lock()
	e.selfNode = self
	e.mu.Unlock()
}

// UpdateStatus populates WireGuard peer stats, magicsock's DERP home and local
// endpoints, and then overlays DirectBind's authoritative direct UDP routes
// (explicitly clearing CurAddr/Active whenever no fresh direct route exists).
func (e *directEngine) UpdateStatus(sb *ipnstate.StatusBuilder) {
	st, err := e.getStatus()
	if err != nil {
		return
	}
	if sb.WantPeers {
		for _, ps := range st.Peers {
			sb.AddPeer(ps.NodeKey, &ipnstate.PeerStatus{
				RxBytes:       ps.RxBytes,
				TxBytes:       ps.TxBytes,
				LastHandshake: ps.LastHandshake,
				InEngine:      true,
			})
		}
	}
	e.magicConn.UpdateStatus(sb)

	if sb.WantPeers && e.directBind != nil {
		snaps := e.directBind.PeerSnapshots()
		sb.MutateStatus(func(s *ipnstate.Status) {
			for pk, ps := range s.Peer {
				if ps == nil {
					continue
				}
				ps.PeerRelay = ""
				if snap, ok := snaps[pk]; ok && snap.CurAddr != "" {
					ps.CurAddr = snap.CurAddr
					ps.Active = snap.Active
					if !snap.LastWrite.IsZero() {
						ps.LastWrite = snap.LastWrite
					}
				} else {
					ps.CurAddr = ""
					ps.Active = false
				}
			}
		})
	}
}

func (e *directEngine) Ping(ip netip.Addr, pingType tailcfg.PingType, size int, cb func(*ipnstate.PingResult)) {
	res := &ipnstate.PingResult{IP: ip.String()}
	pip, ok := e.peerForIP(ip)
	if !ok {
		res.Err = "no matching peer"
		cb(res)
		return
	}
	if pip.IsSelf {
		res.Err = fmt.Sprintf("%v is local Tailscale IP", ip)
		res.IsLocalIP = true
		cb(res)
		return
	}
	peer := pip.Node
	e.directBind.SeedPeerIP(peer.Key(), ip)

	switch pingType {
	case "disco":
		e.magicConn.Ping(peer, res, size, func(r *ipnstate.PingResult) {
			if r != nil && r.Err == "" && r.Endpoint != "" && r.PeerRelay == "" && r.DERPRegionID == 0 {
				if ap, err := netip.ParseAddrPort(r.Endpoint); err == nil {
					e.directBind.SeedDirectRoute(peer.Key(), ap)
				}
			}
			cb(r)
		})
	case "TSMP":
		e.sendTSMPPing(ip, peer, res, cb)
	case "ICMP":
		e.sendICMPEchoRequest(ip, peer, res, cb)
	default:
		res.Err = fmt.Sprintf("unsupported ping type %q", pingType)
		cb(res)
	}
}

func (e *directEngine) mySelfIPMatchingFamily(dst netip.Addr) (netip.Addr, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.selfNode.Valid() {
		return netip.Addr{}, errors.New("no self node")
	}
	addrs := e.selfNode.Addresses()
	for _, p := range addrs.All() {
		if p.IsSingleIP() && p.Addr().BitLen() == dst.BitLen() {
			return p.Addr(), nil
		}
	}
	return netip.Addr{}, errors.New("no self address matching address family")
}

func (e *directEngine) sendTSMPPing(ip netip.Addr, peer tailcfg.NodeView, res *ipnstate.PingResult, cb func(*ipnstate.PingResult)) {
	srcIP, err := e.mySelfIPMatchingFamily(ip)
	if err != nil {
		res.Err = err.Error()
		cb(res)
		return
	}
	var iph packet.Header
	if srcIP.Is4() {
		iph = packet.IP4Header{IPProto: ipproto.TSMP, Src: srcIP, Dst: ip}
	} else {
		iph = packet.IP6Header{IPProto: ipproto.TSMP, Src: srcIP, Dst: ip}
	}
	var data [8]byte
	_, _ = crand.Read(data[:])

	expireTimer := time.AfterFunc(10*time.Second, func() {
		e.setTSMPPongCallback(data, nil)
	})
	t0 := time.Now()
	e.setTSMPPongCallback(data, func(pong packet.TSMPPongReply) {
		expireTimer.Stop()
		res.LatencySeconds = time.Since(t0).Seconds()
		res.NodeIP = ip.String()
		res.NodeName = peer.ComputedName()
		res.PeerAPIPort = pong.PeerAPIPort
		cb(res)
	})

	var tsmpPayload [9]byte
	tsmpPayload[0] = byte(packet.TSMPTypePing)
	copy(tsmpPayload[1:], data[:])
	e.tundev.InjectOutbound(packet.Generate(iph, tsmpPayload[:]))
}

func (e *directEngine) sendICMPEchoRequest(destIP netip.Addr, peer tailcfg.NodeView, res *ipnstate.PingResult, cb func(*ipnstate.PingResult)) {
	srcIP, err := e.mySelfIPMatchingFamily(destIP)
	if err != nil {
		res.Err = err.Error()
		cb(res)
		return
	}
	var icmph packet.Header
	if srcIP.Is4() {
		icmph = packet.ICMP4Header{
			IP4Header: packet.IP4Header{IPProto: ipproto.ICMPv4, Src: srcIP, Dst: destIP},
			Type:      packet.ICMP4EchoRequest,
			Code:      packet.ICMP4NoCode,
		}
	} else {
		icmph = packet.ICMP6Header{
			IP6Header: packet.IP6Header{IPProto: ipproto.ICMPv6, Src: srcIP, Dst: destIP},
			Type:      packet.ICMP6EchoRequest,
			Code:      packet.ICMP6NoCode,
		}
	}
	idSeq, payload := packet.ICMPEchoPayload(nil)
	expireTimer := time.AfterFunc(10*time.Second, func() {
		e.setICMPEchoResponseCallback(idSeq, nil)
	})
	t0 := time.Now()
	e.setICMPEchoResponseCallback(idSeq, func() {
		expireTimer.Stop()
		res.LatencySeconds = time.Since(t0).Seconds()
		res.NodeIP = destIP.String()
		res.NodeName = peer.ComputedName()
		cb(res)
	})
	e.tundev.InjectOutbound(packet.Generate(icmph, payload))
}

func (e *directEngine) setTSMPPongCallback(data [8]byte, cb func(packet.TSMPPongReply)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pongCallback == nil {
		e.pongCallback = make(map[[8]byte]func(packet.TSMPPongReply))
	}
	if cb == nil {
		delete(e.pongCallback, data)
	} else {
		e.pongCallback[data] = cb
	}
}

func (e *directEngine) setICMPEchoResponseCallback(idSeq uint32, cb func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.icmpEchoResponseCallback == nil {
		e.icmpEchoResponseCallback = make(map[uint32]func())
	}
	if cb == nil {
		delete(e.icmpEchoResponseCallback, idSeq)
	} else {
		e.icmpEchoResponseCallback[idSeq] = cb
	}
}

func (e *directEngine) InstallCaptureHook(cb packet.CaptureCallback) {
	if !buildfeatures.HasCapture {
		return
	}
	e.tundev.InstallCaptureHook(cb)
	e.magicConn.InstallCaptureHook(cb)
}

func (e *directEngine) SetPeerByIPPacketFunc(fn func(netip.Addr) (key.NodePublic, bool)) {
	if fn == nil {
		e.wgdev.SetPeerByIPPacketFunc(nil)
		return
	}
	e.wgdev.SetPeerByIPPacketFunc(func(_, dst netip.Addr, _ []byte) (device.NoisePublicKey, bool) {
		if pk, ok := fn(dst); ok {
			return pk.Raw32(), true
		}
		return device.NoisePublicKey{}, false
	})
}

func (e *directEngine) SetPeerConfigFunc(fn func(key.NodePublic) (wgcfg.PeerConfig, bool)) {
	if fn == nil {
		panic("SetPeerConfigFunc: nil fn")
	}
	e.peerConfigFn.Store(&fn)
	e.wgdev.SetPeerLookupFunc(wgcfg.NewPeerLookupFunc(e.wgdev.Bind(), e.logf, func(pubk device.NoisePublicKey) (wgcfg.PeerConfig, bool) {
		return fn(key.NodePublicFromRaw32(mem.B(pubk[:])))
	}))
}

func (e *directEngine) SyncDevicePeer(k key.NodePublic) {
	fn := e.peerConfigFn.Load()
	if fn == nil {
		return
	}
	e.wgLock.Lock()
	defer e.wgLock.Unlock()
	e.wgLogger.Invalidate()
	conf, ok := (*fn)(k)
	if !ok {
		e.wgdev.RemovePeer(k.Raw32())
		return
	}
	if peer, ok := e.wgdev.LookupActivePeer(k.Raw32()); ok {
		peer.SetPresharedKey(conf.PresharedKey)
		peer.SetAllowedIPs(conf.AllowedIPs)
		peer.SetHybridHandshake(conf.Hybrid)
	}
}

func (e *directEngine) MarkDevicePeerForHandshake(k key.NodePublic) {
	e.wgLock.Lock()
	defer e.wgLock.Unlock()
	e.wgLogger.Invalidate()
	e.wgdev.ScheduleHandshakeOnUserSend(k.Raw32())
}

func (e *directEngine) SetNetLogSource(wgengine.NetLogSource) {}

func (e *directEngine) SetWGPeerLookup(fn func(wgString string) (string, bool)) {
	e.wgPeerLookup.Store(fn)
}

func (e *directEngine) SetPeerSessionStateFunc(fn func(key.NodePublic, device.PeerSessionInfo)) {
	e.wgdev.SetSessionStateFunc(func(pk device.NoisePublicKey, si device.PeerSessionInfo) {
		if fn != nil {
			fn(key.NodePublicFromRaw32(mem.B(pk[:])), si)
		}
	})
}

func (e *directEngine) SetPeerPriorityMessageOnEstablishmentFunc(fn func(key.NodePublic) []byte) {
	if fn != nil {
		e.wgdev.SetPriorityMessageOnEstablishmentFunc(func(pk device.NoisePublicKey) []byte {
			return fn(key.NodePublicFromRaw32(mem.B(pk[:])))
		})
	} else {
		e.wgdev.SetPriorityMessageOnEstablishmentFunc(nil)
	}
}

func (e *directEngine) ProbeLocks() {
	e.mu.Lock()
	e.mu.Unlock()
	e.wgLock.Lock()
	e.wgLock.Unlock()
}

func (e *directEngine) linkChange(delta *netmon.ChangeDelta) {
	up := delta.AnyInterfaceUp()
	if e.health != nil {
		e.health.SetAnyInterfaceUp(up)
	}
	e.magicConn.SetNetworkUp(up)
	if up {
		if delta.RebindLikelyRequired {
			e.magicConn.Rebind()
			e.magicConn.ReSTUN("link-change-major")
		} else {
			e.magicConn.ReSTUN("link-change-minor")
		}
	}
}

type noopDNSLinkSelector struct{}

var _ resolver.ForwardLinkSelector = noopDNSLinkSelector{}

func (noopDNSLinkSelector) PickLink(netip.Addr) string { return "" }
