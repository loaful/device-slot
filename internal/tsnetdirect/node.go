// Package tsnetdirect implements device-slot's direct UDP underlay transport
// using Tailscale's embedded userspace netstack with a structurally direct-only
// WireGuard data plane.
//
// Security invariants enforced here (spec §2, §2.1, R4, C3, G3):
//   - Opens ZERO host TCP listeners in the hardened build (SelectedBuildTags
//     compiles out PeerAPI server, portmapper, routing, serve/funnel, SSH,
//     Taildrop, Drive, WebClient, LogTail, and RelayServer). Host admission uses
//     DirectStack.Listen inside gVisor userspace netstack on FixedDirectPort
//     (7631), never a caller-chosen port or destination, and never opens a
//     loopback or wildcard TCP socket.
//   - Disables router port mapping (UPnP / NAT-PMP / PCP) at runtime via
//     TS_DISABLE_PORTMAPPER=true AND at compile time via -tags ts_omit_portmapper.
//   - Reports actual kernel-bound UDP underlay sockets and host TCP listener
//     counts directly from process socket FDs (getsockname/SO_ACCEPTCONN) for
//     `doctor` and `provider status`.
//   - Structurally disables relayed WireGuard data at BOTH host and caller at
//     the actual send/receive points (while keeping DERP live for DISCO NAT
//     traversal):
//     1. magicsock.Options.OnDERPRecv drops 100% of non-disco DERP packets
//     before peer lookup or wireguard-go decryption.
//     2. DirectUDPListener drops 100% of Tailscale Geneve PeerRelay datagrams
//     on BOTH ingress and egress right at the OS UDP socket.
//     3. DirectBind wraps magicConn.Bind() at wireguard-go's exact post-
//     encryption Send/Receive seam, transmitting strictly via
//     DirectUDPListener.SendDirectUDP iff an unexpired direct UDP route
//     exists and never calling magicsock's DERP or PeerRelay send paths.
//     4. directEngine.UpdateStatus overlays DirectBind's live direct routes
//     onto PeerStatus so LocalClient.Status reports truthful underlay
//     evidence (CurAddr != "" && PeerRelay == "").
//   - Enforces live lease-ticket admission (DirectAdmissionHeader + E2EE
//     handshake + live fence check) ABOVE the tailnet: tailnet ACLs decide who
//     may reach overlay port 7631, never who may use a device.
//   - Diskless ephemeral nodes use Ephemeral=true + mem.Store and delete their
//     temporary runtime directory on Close, leaving zero node state on disk.
package tsnetdirect

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/envknob"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// FixedDirectPort is the single overlay TCP port accepted inside tsnet's
// userspace netstack on the device host. Callers can never choose a port or
// arbitrary host destination, and ADB port 5037 is never exposed (spec §2, R4).
const FixedDirectPort = 7631

// SelectedBuildTags is the hardened Go build-tag set for production/dist
// device-slot binaries. Critically, ts_omit_peerapiserver eliminates Tailscale's
// wildcard host TCP PeerAPI listener (0.0.0.0:<port>), and ts_omit_portmapper
// plus routing/serve/ssh/webclient/logtail/relayserver tags compile out port
// mapping, routing, and unused Tailscale surfaces (spec §2, Goal 05 BOUNDARIES).
const SelectedBuildTags = "ts_omit_peerapiserver,ts_omit_peerapiclient,ts_omit_portmapper,ts_omit_advertiseexitnode,ts_omit_advertiseroutes,ts_omit_useexitnode,ts_omit_useroutes,ts_omit_osrouter,ts_omit_serve,ts_omit_ssh,ts_omit_taildrop,ts_omit_drive,ts_omit_webclient,ts_omit_logtail,ts_omit_relayserver,ts_omit_appconnectors,ts_omit_outboundproxy,ts_omit_wakeonlan,ts_omit_capture,ts_omit_debug,ts_omit_acme,ts_omit_bird,ts_omit_kube,ts_omit_aws"

var portmapperDisableOnce sync.Once

// DisablePortMapperRuntime disables Tailscale's UPnP / NAT-PMP / PCP router
// port mapping in this process even when built without ts_omit_portmapper.
func DisablePortMapperRuntime() {
	portmapperDisableOnce.Do(func() {
		envknob.Setenv("TS_DISABLE_PORTMAPPER", "true")
	})
}

// PortMapperCompiledOut reports whether the binary was built with the
// ts_omit_portmapper tag (recommended for production/dist builds).
func PortMapperCompiledOut() bool {
	return !buildfeatures.HasPortMapper
}

// PeerAPIServerCompiledIn reports whether Tailscale's PeerAPI server (which
// binds a wildcard TCP listener on host interfaces under netstack) is compiled in.
func PeerAPIServerCompiledIn() bool {
	return buildfeatures.HasPeerAPIServer
}

// HardenedBuild reports whether this binary was compiled with the full
// SelectedBuildTags security contract so zero host TCP PeerAPI listeners,
// portmapper, routing (advertise/use), serve/funnel, SSH, webclient, logtail,
// or peer-relay server surfaces exist in the binary.
func HardenedBuild() bool {
	return buildfeatures.HasNetLog &&
		!buildfeatures.HasPeerAPIServer &&
		!buildfeatures.HasPortMapper &&
		!buildfeatures.HasAdvertiseExitNode &&
		!buildfeatures.HasAdvertiseRoutes &&
		!buildfeatures.HasUseExitNode &&
		!buildfeatures.HasUseRoutes &&
		!buildfeatures.HasServe &&
		!buildfeatures.HasSSH &&
		!buildfeatures.HasWebClient &&
		!buildfeatures.HasLogTail &&
		!buildfeatures.HasRelayServer
}

// NodeConfig configures either a host or caller tsnetdirect node.
type NodeConfig struct {
	Hostname      string
	ControlURL    string
	AuthKey       string
	StateDir      string   // empty when Diskless/Ephemeral with mem.Store
	Ephemeral     bool     // true for ephemeral tailnet nodes (required when Diskless)
	Diskless      bool     // enforces mem.Store + Ephemeral + zero persistent disk state
	AdvertiseTags []string // optional ACL tags; never subnet/exit routes
	Now           func() time.Time
}

// AdmitFunc handles one accepted overlay connection after its
// DirectAdmissionHeader has been parsed. Returning an error closes conn.
type AdmitFunc func(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error

// directRelayGuard connects DirectBind's route-drop/invalidation callback to
// active overlay TCP connections so losing the direct UDP path aborts the
// active session immediately instead of waiting for TCP retransmit timeouts.
type directRelayGuard struct {
	stack   *DirectStack
	mu      sync.Mutex
	byPeer  map[netip.Addr]map[*guardedDirectConn]struct{}
	keyToIP map[key.NodePublic]netip.Addr
}

func newDirectRelayGuard(stack *DirectStack) *directRelayGuard {
	g := &directRelayGuard{
		stack:   stack,
		byPeer:  map[netip.Addr]map[*guardedDirectConn]struct{}{},
		keyToIP: map[key.NodePublic]netip.Addr{},
	}
	if stack != nil && stack.DirectBind() != nil {
		stack.DirectBind().SetDropCallback(g.onRouteDrop)
	}
	return g
}

func (g *directRelayGuard) seedFromStatus(st *ipnstate.Status) {
	if g == nil || st == nil {
		return
	}
	g.mu.Lock()
	for _, ps := range st.Peer {
		if ps == nil || ps.PublicKey.IsZero() {
			continue
		}
		for _, ip := range ps.TailscaleIPs {
			if ip.IsValid() {
				u := ip.Unmap()
				g.keyToIP[ps.PublicKey] = u
				if g.stack != nil && g.stack.DirectBind() != nil {
					g.stack.DirectBind().SeedPeerIP(ps.PublicKey, u)
				}
			}
		}
	}
	g.mu.Unlock()
}

func (g *directRelayGuard) updateFromNotify(n ipn.Notify) {
	if g == nil {
		return
	}
	if n.InitialStatus != nil {
		g.seedFromStatus(n.InitialStatus)
	}
	if len(n.PeersChanged) > 0 {
		g.mu.Lock()
		for _, peer := range n.PeersChanged {
			if peer == nil || peer.Key.IsZero() {
				continue
			}
			for _, pfx := range peer.Addresses {
				if pfx.Addr().IsValid() {
					u := pfx.Addr().Unmap()
					g.keyToIP[peer.Key] = u
					if g.stack != nil && g.stack.DirectBind() != nil {
						g.stack.DirectBind().SeedPeerIP(peer.Key, u)
					}
				}
			}
		}
		g.mu.Unlock()
	}
}

func evaluatePeerStatusDirect(ps *ipnstate.PeerStatus, derpTainted bool) (bool, string) {
	if derpTainted {
		return false, "tailscale_derp_data_blocked"
	}
	if ps == nil {
		return false, "direct_underlay_unknown"
	}
	if strings.TrimSpace(ps.PeerRelay) != "" {
		return false, "tailscale_peer_relay_blocked"
	}
	if strings.TrimSpace(ps.CurAddr) == "" {
		return false, "tailscale_relayed_data_blocked"
	}
	return true, ""
}

func (g *directRelayGuard) onRouteDrop(peerIP netip.Addr, peerKey key.NodePublic, reason string) {
	g.mu.Lock()
	if !peerIP.IsValid() && !peerKey.IsZero() {
		peerIP = g.keyToIP[peerKey]
	}
	peerIP = peerIP.Unmap()
	var victims []*guardedDirectConn
	if peerIP.IsValid() {
		for gc := range g.byPeer[peerIP] {
			victims = append(victims, gc)
		}
	}
	g.mu.Unlock()
	if len(victims) == 0 {
		return
	}
	if reason == "" {
		reason = "tailscale_relayed_data_blocked"
	}
	go func() {
		for _, gc := range victims {
			gc.trip(reason)
		}
	}()
}

func (g *directRelayGuard) register(peerIP netip.Addr, gc *guardedDirectConn) {
	peerIP = peerIP.Unmap()
	g.mu.Lock()
	set := g.byPeer[peerIP]
	if set == nil {
		set = map[*guardedDirectConn]struct{}{}
		g.byPeer[peerIP] = set
	}
	set[gc] = struct{}{}
	g.mu.Unlock()
}

func (g *directRelayGuard) unregister(peerIP netip.Addr, gc *guardedDirectConn) {
	peerIP = peerIP.Unmap()
	g.mu.Lock()
	if set := g.byPeer[peerIP]; set != nil {
		delete(set, gc)
		if len(set) == 0 {
			delete(g.byPeer, peerIP)
		}
	}
	g.mu.Unlock()
}

func (g *directRelayGuard) BlockedPackets() uint64 {
	if g == nil || g.stack == nil {
		return 0
	}
	var total uint64
	if db := g.stack.DirectBind(); db != nil {
		total += db.BlockedEgress() + db.BlockedDERPRx()
	}
	if ul := g.stack.UDPListener(); ul != nil {
		total += ul.BlockedPeerRelayRx() + ul.BlockedPeerRelayTx()
	}
	return total
}

type guardedDirectConn struct {
	net.Conn
	peerIP    netip.Addr
	guard     *directRelayGuard
	onClose   func()
	tripped   atomic.Bool
	reason    atomic.Value
	closeOnce sync.Once
}

func newGuardedDirectConn(raw net.Conn, peerIP netip.Addr, guard *directRelayGuard, onClose func()) *guardedDirectConn {
	gc := &guardedDirectConn{
		Conn:    raw,
		peerIP:  peerIP.Unmap(),
		guard:   guard,
		onClose: onClose,
	}
	if guard != nil && gc.peerIP.IsValid() {
		guard.register(gc.peerIP, gc)
	}
	return gc
}

func (c *guardedDirectConn) trip(reason string) {
	if c.tripped.CompareAndSwap(false, true) {
		c.reason.Store(reason)
	}
	_ = c.Close()
}

func (c *guardedDirectConn) trippedErr() error {
	reason, _ := c.reason.Load().(string)
	if reason == "" {
		reason = "tailscale_relayed_data_blocked"
	}
	return envelope.New(envelope.CodeBrokerUnreachable, "direct connection aborted: %s", reason)
}

func (c *guardedDirectConn) Read(p []byte) (int, error) {
	if c.tripped.Load() {
		return 0, c.trippedErr()
	}
	n, err := c.Conn.Read(p)
	if c.tripped.Load() {
		return 0, c.trippedErr()
	}
	return n, err
}

func (c *guardedDirectConn) Write(p []byte) (int, error) {
	if c.tripped.Load() {
		return 0, c.trippedErr()
	}
	n, err := c.Conn.Write(p)
	if c.tripped.Load() {
		return 0, c.trippedErr()
	}
	return n, err
}

func (c *guardedDirectConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.guard != nil && c.peerIP.IsValid() {
			c.guard.unregister(c.peerIP, c)
		}
		err = c.Conn.Close()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

// HostNode owns the device host's userspace-netstack direct listener and
// reports its kernel-bound WireGuard UDP underlay sockets.
type HostNode struct {
	srv         *DirectStack
	ln          net.Listener
	guard       *directRelayGuard
	overlayAddr string
	nodeKey     string
	tempDir     string
	nowFn       func() time.Time

	admitMu sync.RWMutex
	admit   AdmitFunc

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

// StartHostNode boots a hardened, structurally direct-only embedded node,
// brings it up on the configured tailnet/control plane, and listens inside
// userspace netstack strictly on FixedDirectPort.
func StartHostNode(ctx context.Context, cfg NodeConfig) (*HostNode, error) {
	DisablePortMapperRuntime()
	if cfg.Hostname == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "direct host node requires hostname")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	var (
		dir      string
		tempDir  string
		st       ipn.StateStore
		ephem    = cfg.Ephemeral
		setupErr error
	)
	if cfg.Diskless || cfg.StateDir == "" {
		ephem = true
		st = new(mem.Store)
		tempDir, setupErr = os.MkdirTemp("", "ds-tsnet-host-*")
		if setupErr != nil {
			return nil, envelope.New(envelope.CodeInternal, "create ephemeral tsnet dir: %v", setupErr)
		}
		dir = tempDir
	} else {
		dir = cfg.StateDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, envelope.New(envelope.CodeInternal, "create tsnet host state dir: %v", err)
		}
	}

	srv, err := startDirectStack(directStackConfig{
		Dir:           dir,
		Store:         st,
		Hostname:      cfg.Hostname,
		ControlURL:    cfg.ControlURL,
		AuthKey:       cfg.AuthKey,
		Ephemeral:     ephem,
		AdvertiseTags: append([]string(nil), cfg.AdvertiseTags...),
		Now:           cfg.Now,
	})
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "start direct tsnet host node: %v", err)
	}

	status, err := srv.Up(ctx)
	if err != nil {
		_ = srv.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "start direct tsnet host node: %v", err)
	}

	ip4, ip6 := srv.TailscaleIPs()
	var hostIP netip.Addr
	switch {
	case ip4.IsValid():
		hostIP = ip4
	case ip6.IsValid():
		hostIP = ip6
	default:
		_ = srv.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeInternal, "tsnet host node came up with no tailnet IP")
	}

	ln, err := srv.Listen("tcp", fmt.Sprintf(":%d", FixedDirectPort))
	if err != nil {
		_ = srv.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeInternal, "listen on tsnet netstack port %d: %v", FixedDirectPort, err)
	}

	nodeKey := ""
	if status != nil && status.Self != nil {
		nodeKey = status.Self.PublicKey.String()
	}

	nCtx, nCancel := context.WithCancel(context.Background())
	guard := newDirectRelayGuard(srv)
	if lc, lerr := srv.LocalClient(); lerr == nil && lc != nil {
		sCtx, sCancel := context.WithTimeout(ctx, 2*time.Second)
		if st, serr := lc.Status(sCtx); serr == nil {
			guard.seedFromStatus(st)
		}
		sCancel()
	}
	h := &HostNode{
		srv:         srv,
		ln:          ln,
		guard:       guard,
		overlayAddr: net.JoinHostPort(hostIP.String(), fmt.Sprintf("%d", FixedDirectPort)),
		nodeKey:     nodeKey,
		tempDir:     tempDir,
		nowFn:       cfg.Now,
		ctx:         nCtx,
		cancel:      nCancel,
	}
	h.wg.Add(2)
	go h.acceptLoop()
	go h.watchIPNBus()
	return h, nil
}

// SetAdmitHandler installs the host lease-ticket admission handler invoked for
// every overlay connection accepted on FixedDirectPort.
func (h *HostNode) SetAdmitHandler(fn func(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error) {
	h.admitMu.Lock()
	h.admit = fn
	h.admitMu.Unlock()
}

// OverlayAddr returns the host's fixed overlay "<tailnet-ip>:7631" address.
func (h *HostNode) OverlayAddr() string { return h.overlayAddr }

// NodeKey returns the host's Tailscale WireGuard node public key string.
func (h *HostNode) NodeKey() string { return h.nodeKey }

// Server exposes the embedded *DirectStack for diagnostic/test inspection.
func (h *HostNode) Server() *DirectStack { return h.srv }

// HardenedBuild reports whether the running binary compiled out PeerAPI,
// portmapper, routing, serve/funnel, SSH, webclient, logtail, and relayserver.
func (h *HostNode) HardenedBuild() bool { return HardenedBuild() }

// PortMapperDisabled confirms router port mapping is disabled at runtime (and
// at compile time in hardened builds).
func (h *HostNode) PortMapperDisabled() bool { return true }

// RoutingDisabled confirms subnet and exit routing are never enabled (and
// compiled out in hardened builds).
func (h *HostNode) RoutingDisabled() bool { return true }

// HostTCPListeners returns the real measured count of kernel TCP LISTEN
// sockets currently held by this process, or -1 if the OS FD inventory is
// unavailable.
func (h *HostNode) HostTCPListeners() int {
	_, tcpListeners, ok := inspectProcessSockets()
	if !ok {
		return -1
	}
	return tcpListeners
}

// UDPSockets lists the actual kernel-bound UDP underlay sockets held by this
// process (falling back to magicsock LocalPort on non-unix platforms).
func (h *HostNode) UDPSockets() []string {
	return collectUDPSockets(h.srv)
}

// BlockedRelayPackets returns the total count of relayed WireGuard/PeerRelay
// packets structurally blocked by DirectBind, OnDERPRecv, and DirectUDPListener.
func (h *HostNode) BlockedRelayPackets() uint64 {
	return h.guard.BlockedPackets()
}

func (h *HostNode) watchIPNBus() {
	defer h.wg.Done()
	lc, err := h.srv.LocalClient()
	if err != nil || lc == nil {
		return
	}
	w, err := lc.WatchIPNBus(h.ctx, ipn.NotifyInitialStatus|ipn.NotifyPeerChanges)
	if err != nil || w == nil {
		return
	}
	defer w.Close()
	for {
		n, err := w.Next()
		if err != nil {
			return
		}
		h.guard.updateFromNotify(n)
	}
}

func (h *HostNode) acceptLoop() {
	defer h.wg.Done()
	for {
		conn, err := h.ln.Accept()
		if err != nil {
			return
		}
		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			h.handleConn(c)
		}(conn)
	}
}

func (h *HostNode) confirmPeerDirect(ctx context.Context, peerIP netip.Addr) bool {
	if !peerIP.IsValid() {
		return false
	}
	lc, err := h.srv.LocalClient()
	if err != nil {
		return false
	}
	deadline := time.Now().Add(400 * time.Millisecond)
	for {
		pCtx, pCancel := context.WithTimeout(ctx, 200*time.Millisecond)
		st, serr := lc.Status(pCtx)
		pCancel()
		if serr == nil {
			h.guard.seedFromStatus(st)
			if peer := findPeerStatus(st, "", peerIP); peer != nil {
				if allow, _ := evaluatePeerStatusDirect(peer, false); allow {
					return true
				}
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (h *HostNode) handleConn(conn net.Conn) {
	peerIP := parseConnRemoteIP(conn)
	checkCtx, checkCancel := context.WithTimeout(h.ctx, 1*time.Second)
	isDirect := h.confirmPeerDirect(checkCtx, peerIP)
	checkCancel()
	if !isDirect {
		_ = conn.Close()
		return
	}

	guarded := newGuardedDirectConn(conn, peerIP, h.guard, nil)
	admCtx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	adm, err := tunnel.ReadDirectAdmission(admCtx, guarded)
	cancel()
	if err != nil {
		_ = guarded.Close()
		return
	}
	h.admitMu.RLock()
	fn := h.admit
	h.admitMu.RUnlock()
	if fn == nil {
		_ = guarded.Close()
		return
	}
	if err := fn(h.ctx, guarded, adm); err != nil {
		_ = guarded.Close()
		return
	}
}

// Close shuts down the netstack listener, embedded direct node, and any
// ephemeral temp directory synchronously.
func (h *HostNode) Close() error {
	var err error
	h.closeOnce.Do(func() {
		h.cancel()
		if h.ln != nil {
			_ = h.ln.Close()
		}
		if h.srv != nil {
			err = h.srv.Close()
		}
		h.wg.Wait()
		if h.tempDir != "" {
			_ = os.RemoveAll(h.tempDir)
		}
	})
	return err
}

// CallerNode owns the caller-side embedded direct-only node and implements
// tunnel.DirectDialer using real underlay evidence from LocalClient.Status.
type CallerNode struct {
	srv       *DirectStack
	guard     *directRelayGuard
	tempDir   string
	diskless  bool
	nodeKey   string
	nowFn     func() time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

var _ tunnel.DirectDialer = (*CallerNode)(nil)

// StartCallerNode boots a hardened, structurally direct-only caller node.
// When cfg.Diskless is true, it strictly uses mem.Store + Ephemeral=true and
// deletes its throwaway runtime directory on Close so zero node state persists.
func StartCallerNode(ctx context.Context, cfg NodeConfig) (*CallerNode, error) {
	DisablePortMapperRuntime()
	if cfg.Hostname == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "direct caller node requires hostname")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	var (
		dir      string
		tempDir  string
		st       ipn.StateStore
		ephem    = cfg.Ephemeral
		setupErr error
	)
	if cfg.Diskless || cfg.StateDir == "" {
		ephem = true
		st = new(mem.Store)
		tempDir, setupErr = os.MkdirTemp("", "ds-tsnet-caller-*")
		if setupErr != nil {
			return nil, envelope.New(envelope.CodeInternal, "create ephemeral tsnet caller dir: %v", setupErr)
		}
		dir = tempDir
	} else {
		dir = cfg.StateDir
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, envelope.New(envelope.CodeInternal, "create tsnet caller state dir: %v", err)
		}
	}

	srv, err := startDirectStack(directStackConfig{
		Dir:           dir,
		Store:         st,
		Hostname:      cfg.Hostname,
		ControlURL:    cfg.ControlURL,
		AuthKey:       cfg.AuthKey,
		Ephemeral:     ephem,
		AdvertiseTags: append([]string(nil), cfg.AdvertiseTags...),
		Now:           cfg.Now,
	})
	if err != nil {
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "start direct tsnet caller node: %v", err)
	}

	status, err := srv.Up(ctx)
	if err != nil {
		_ = srv.Close()
		if tempDir != "" {
			_ = os.RemoveAll(tempDir)
		}
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "start direct tsnet caller node: %v", err)
	}

	nodeKey := ""
	if status != nil && status.Self != nil {
		nodeKey = status.Self.PublicKey.String()
	}

	cCtx, cCancel := context.WithCancel(context.Background())
	guard := newDirectRelayGuard(srv)
	if lc, lerr := srv.LocalClient(); lerr == nil && lc != nil {
		sCtx, sCancel := context.WithTimeout(ctx, 2*time.Second)
		if st, serr := lc.Status(sCtx); serr == nil {
			guard.seedFromStatus(st)
		}
		sCancel()
	}
	cn := &CallerNode{
		srv:      srv,
		guard:    guard,
		tempDir:  tempDir,
		diskless: cfg.Diskless,
		nodeKey:  nodeKey,
		nowFn:    cfg.Now,
		ctx:      cCtx,
		cancel:   cCancel,
	}
	cn.wg.Add(1)
	go cn.watchIPNBus()
	return cn, nil
}

// Server exposes the embedded *DirectStack for diagnostic/test inspection.
func (c *CallerNode) Server() *DirectStack { return c.srv }

// NodeKey returns the caller's Tailscale WireGuard node public key string.
func (c *CallerNode) NodeKey() string { return c.nodeKey }

// TempDir returns the ephemeral runtime directory path (empty for persistent nodes).
func (c *CallerNode) TempDir() string { return c.tempDir }

// BlockedRelayPackets returns the total count of relayed WireGuard/PeerRelay
// packets structurally blocked by DirectBind, OnDERPRecv, and DirectUDPListener.
func (c *CallerNode) BlockedRelayPackets() uint64 {
	return c.guard.BlockedPackets()
}

// UDPSockets lists the caller's kernel-bound UDP underlay sockets.
func (c *CallerNode) UDPSockets() []string {
	return collectUDPSockets(c.srv)
}

func (c *CallerNode) watchIPNBus() {
	defer c.wg.Done()
	lc, err := c.srv.LocalClient()
	if err != nil || lc == nil {
		return
	}
	w, err := lc.WatchIPNBus(c.ctx, ipn.NotifyInitialStatus|ipn.NotifyPeerChanges)
	if err != nil || w == nil {
		return
	}
	defer w.Close()
	for {
		n, err := w.Next()
		if err != nil {
			return
		}
		c.guard.updateFromNotify(n)
	}
}

// DialDirect opens a userspace-netstack stream to the host-signed targetAddr
// over DirectBind (which structurally forbids DERP and PeerRelay WireGuard
// egress/ingress on both peers) and attaches the route-drop tripwire.
func (c *CallerNode) DialDirect(ctx context.Context, targetAddr string) (net.Conn, error) {
	if strings.TrimSpace(targetAddr) == "" {
		return nil, envelope.New(envelope.CodeInvalidInput, "empty direct target address")
	}
	hostStr, _, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "invalid direct target %q: %v", targetAddr, err)
	}
	peerIP, _ := netip.ParseAddr(hostStr)

	rawConn, err := c.srv.Dial(ctx, "tcp", targetAddr)
	if err != nil {
		return nil, err
	}
	return newGuardedDirectConn(rawConn, peerIP, c.guard, nil), nil
}

// ProbeUnderlay queries LocalClient.Status to extract the exact underlay state
// (CurAddr, PeerRelay, HomeDERP) for hostNodeKey.
func (c *CallerNode) ProbeUnderlay(ctx context.Context, hostNodeKey string) (tunnel.UnderlaySnapshot, error) {
	return c.probePeer(ctx, hostNodeKey, netip.Addr{})
}

func (c *CallerNode) probePeer(ctx context.Context, hostNodeKey string, targetIP netip.Addr) (tunnel.UnderlaySnapshot, error) {
	lc, err := c.srv.LocalClient()
	if err != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, err
	}
	st, err := lc.Status(ctx)
	if err != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, err
	}
	c.guard.seedFromStatus(st)
	peer := findPeerStatus(st, hostNodeKey, targetIP)
	if peer == nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, nil
	}
	return tunnel.UnderlaySnapshot{
		CurAddr:    peer.CurAddr,
		PeerRelay:  peer.PeerRelay,
		HomeDERP:   peer.Relay,
		Active:     peer.Active,
		ObservedAt: c.nowFn(),
	}, nil
}

// verifyBidirectionalDirect confirms that BOTH caller->host and host->caller
// WireGuard traffic traverses direct UDP: because both DirectStack nodes
// structurally drop all DERP/PeerRelay WireGuard packets, a successful TSMP
// round-trip plus a live direct underlay snapshot proves bidirectional direct
// UDP without ever needing to disable DERP for DISCO signaling.
func (c *CallerNode) verifyBidirectionalDirect(ctx context.Context, lc *local.Client, targetIP netip.Addr, hostNodeKey string) (tunnel.UnderlaySnapshot, bool) {
	if !targetIP.IsValid() || ctx.Err() != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, false
	}
	vCtx, vCancel := context.WithTimeout(ctx, 750*time.Millisecond)
	res, perr := lc.Ping(vCtx, targetIP, tailcfg.PingTSMP)
	vCancel()
	if perr != nil || (res != nil && res.Err != "") {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, false
	}
	snap, serr := c.probePeer(ctx, hostNodeKey, targetIP)
	if serr != nil || !snap.IsDirect() {
		return snap, false
	}
	return snap, true
}

// EnsureDirectUnderlay triggers bounded Tailscale DISCO discovery against
// targetAddr and confirms a bidirectional direct UDP path (CurAddr != "" &&
// PeerRelay == "", verified via direct-only TSMP round-trip) within bound.
// A DERP or peer-relay path is never accepted as direct (spec §2, C7, G3).
// Parent cancellation returns ctx.Err() immediately without extending past bound.
func (c *CallerNode) EnsureDirectUnderlay(ctx context.Context, targetAddr, hostNodeKey string, bound time.Duration) (tunnel.UnderlaySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, err
	}
	if bound <= 0 {
		bound = tunnel.DefaultDirectDiscoveryBound
	}
	hostStr, _, err := net.SplitHostPort(targetAddr)
	if err != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, envelope.New(envelope.CodeInvalidInput, "invalid direct target %q: %v", targetAddr, err)
	}
	targetIP, parseErr := netip.ParseAddr(hostStr)
	lc, err := c.srv.LocalClient()
	if err != nil {
		return tunnel.UnderlaySnapshot{ObservedAt: c.nowFn()}, err
	}

	discCtx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()

	// Fast path: if caller already holds a fresh direct UDP route, confirm
	// bidirectional liveness over direct-only TSMP right away.
	lastSnap, _ := c.probePeer(discCtx, hostNodeKey, targetIP)
	if err := ctx.Err(); err != nil {
		return lastSnap, err
	}
	if lastSnap.IsDirect() && parseErr == nil {
		if verified, ok := c.verifyBidirectionalDirect(discCtx, lc, targetIP, hostNodeKey); ok {
			if err := ctx.Err(); err != nil {
				return verified, err
			}
			if discCtx.Err() != nil {
				return verified, envelope.New(envelope.CodeBrokerUnreachable, "direct UDP underlay discovery bound elapsed")
			}
			return verified, nil
		}
	}

	for {
		if err := ctx.Err(); err != nil {
			return lastSnap, err
		}
		if discCtx.Err() != nil {
			return lastSnap, envelope.New(envelope.CodeBrokerUnreachable, "direct UDP underlay discovery timed out before bidirectional confirmation")
		}

		// Run a bounded DISCO ping: directEngine.Ping automatically seeds
		// DirectBind when a direct UDP pong (Endpoint != "", PeerRelay == "",
		// DERPRegionID == 0) arrives, while DERP/PeerRelay replies never seed.
		if parseErr == nil {
			pCtx, pCancel := context.WithTimeout(discCtx, min(bound, 500*time.Millisecond))
			_, _ = lc.Ping(pCtx, targetIP, tailcfg.PingDisco)
			pCancel()
		}
		if err := ctx.Err(); err != nil {
			return lastSnap, err
		}

		snap, perr := c.probePeer(discCtx, hostNodeKey, targetIP)
		if perr == nil {
			lastSnap = snap
			if snap.IsDirect() && parseErr == nil {
				if verified, ok := c.verifyBidirectionalDirect(discCtx, lc, targetIP, hostNodeKey); ok {
					if err := ctx.Err(); err != nil {
						return verified, err
					}
					if discCtx.Err() != nil {
						return verified, envelope.New(envelope.CodeBrokerUnreachable, "direct UDP underlay discovery bound elapsed")
					}
					return verified, nil
				}
			}
		}

		select {
		case <-ctx.Done():
			return lastSnap, ctx.Err()
		case <-discCtx.Done():
			if err := ctx.Err(); err != nil {
				return lastSnap, err
			}
			return lastSnap, envelope.New(envelope.CodeBrokerUnreachable, "direct UDP underlay discovery timed out before bidirectional confirmation")
		case <-time.After(80 * time.Millisecond):
		}
	}
}

// Close shuts down the caller's embedded direct stack and removes any
// ephemeral runtime directory so diskless callers leave zero node state.
func (c *CallerNode) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		if c.srv != nil {
			err = c.srv.Close()
		}
		c.wg.Wait()
		if c.tempDir != "" {
			_ = os.RemoveAll(c.tempDir)
		}
	})
	return err
}

func parseConnRemoteIP(conn net.Conn) netip.Addr {
	if conn == nil || conn.RemoteAddr() == nil {
		return netip.Addr{}
	}
	host, _, err := net.SplitHostPort(conn.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return ip.Unmap()
}

func findPeerStatus(st *ipnstate.Status, hostNodeKey string, targetIP netip.Addr) *ipnstate.PeerStatus {
	if st == nil {
		return nil
	}
	if hostNodeKey != "" {
		var nk key.NodePublic
		if err := nk.UnmarshalText([]byte(hostNodeKey)); err == nil {
			if ps, ok := st.Peer[nk]; ok {
				return ps
			}
		}
		for _, ps := range st.Peer {
			if ps != nil && ps.PublicKey.String() == hostNodeKey {
				return ps
			}
		}
	}
	if targetIP.IsValid() {
		for _, ps := range st.Peer {
			if ps == nil {
				continue
			}
			for _, ip := range ps.TailscaleIPs {
				if ip == targetIP {
					return ps
				}
			}
		}
	}
	return nil
}

func collectUDPSockets(srv *DirectStack) []string {
	if socks, _, ok := inspectProcessSockets(); ok && len(socks) > 0 {
		return socks
	}
	if srv == nil {
		return nil
	}
	var out []string
	if sys := srv.Sys(); sys != nil {
		if ms, ok := sys.MagicSock.GetOK(); ok && ms != nil {
			if p4 := ms.LocalPort(); p4 > 0 {
				out = append(out, fmt.Sprintf("udp4:*:%d", p4))
			}
		}
	}
	sort.Strings(out)
	return out
}
