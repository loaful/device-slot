package tsnetdirect

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tailscale/wireguard-go/conn"
	"github.com/tailscale/wireguard-go/device"
	"go4.org/mem"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

const (
	// directTrustDuration matches Tailscale magicsock's trustUDPAddrDuration
	// (6.5s): a peer's direct UDP route remains trusted while authenticated
	// direct UDP packets or direct DISCO pongs arrive within this window.
	directTrustDuration = 6500 * time.Millisecond

	// directPendingInitTTL bounds handshake-local initiation candidates so
	// rejected/spoofed initiations expire quickly without touching live routes.
	directPendingInitTTL = 5 * time.Second

	// maxPendingInits caps bounded handshake-local candidate storage.
	maxPendingInits = 64

	// directHeartbeatIdleAfter is the silence interval after which directEngine
	// probes an active peer with a DISCO ping to refresh a healthy direct route
	// or immediately detect a mid-session UDP blackhole.
	directHeartbeatIdleAfter = 1500 * time.Millisecond

	// directSessionActiveTimeout matches magicsock's sessionActiveTimeout.
	directSessionActiveTimeout = 2 * time.Minute

	// wgHandshakeRetryMask mirrors wireguard-go/device's Tailscale retry bit
	// in the 32-bit WireGuard packet type field.
	wgHandshakeRetryMask = uint32(1 << 31)
)

type directRoute struct {
	addr       netip.AddrPort
	trustUntil time.Time
	lastWrite  time.Time
	lastRecv   time.Time
}

type pendingInitKey struct {
	peerKey   key.NodePublic
	senderIdx uint32
}

type pendingInitEntry struct {
	addr      netip.AddrPort
	expiresAt time.Time
}

// DirectPeerSnapshot is the authoritative direct UDP route state for one peer
// inside DirectBind, used by directEngine.UpdateStatus so LocalClient.Status
// always reports truthful CurAddr/Active/LastWrite evidence.
type DirectPeerSnapshot struct {
	CurAddr   string
	Active    bool
	LastWrite time.Time
}

// DirectBind wraps magicsock.Conn.Bind() at the exact wireguard-go Send/Receive
// seam so ZERO WireGuard data packets can ever be transmitted or delivered over
// Tailscale DERP or Tailscale PeerRelay, and live direct routes are ONLY
// promoted or refreshed after cryptographic authentication:
//   - Open() wraps ReceiveDERP to drop every packet (defense-in-depth on top of
//     magicsock.Options.OnDERPRecv) and wraps ReceiveIPv4/ReceiveIPv6 to attach
//     an immutable per-datagram directRxEndpoint carrying the exact OS UDP
//     source AddrPort WITHOUT mutating live routes.
//   - directRxEndpoint.FromPeer() (invoked by wireguard-go exclusively AFTER
//     ChaCha20-Poly1305 AEAD decryption AND replay-counter validation) promotes
//     or refreshes the peer's live direct UDP route.
//   - directRxEndpoint.InitiationMessagePublicKey() NEVER mutates live routes;
//     it stores only a bounded, handshake-local candidate keyed by
//     (peerKey, initiationSenderIdx) used solely if ConsumeMessageInitiation
//     accepts the initiation and sends MessageResponseType(Receiver=senderIdx).
//   - Send() executes AFTER tstun admission and wireguard-go staging,
//     encryption, and sender queues, right at the actual transmission point. It
//     NEVER calls inner.Send(); it writes strictly to DirectUDPListener.SendDirectUDP.
type DirectBind struct {
	inner conn.Bind
	udp   *DirectUDPListener
	nowFn func() time.Time

	mu           sync.Mutex
	routes       map[key.NodePublic]*directRoute
	pendingInits map[pendingInitKey]pendingInitEntry
	peerIPs      map[key.NodePublic]netip.Addr
	receiveNames []string
	onDrop       func(peerIP netip.Addr, peerKey key.NodePublic, reason string)

	sendHook      atomic.Pointer[func(key.NodePublic) func(sent bool, err error)]
	blockedEgress atomic.Uint64
	blockedDERPRx atomic.Uint64
	sentDirect    atomic.Uint64
}

var (
	_ conn.Bind      = (*DirectBind)(nil)
	_ conn.NamedBind = (*DirectBind)(nil)
)

func newDirectBind(inner conn.Bind, udp *DirectUDPListener, nowFn func() time.Time) *DirectBind {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &DirectBind{
		inner:        inner,
		udp:          udp,
		nowFn:        nowFn,
		routes:       make(map[key.NodePublic]*directRoute),
		pendingInits: make(map[pendingInitKey]pendingInitEntry),
		peerIPs:      make(map[key.NodePublic]netip.Addr),
	}
}

func (b *DirectBind) now() time.Time {
	if b.nowFn != nil {
		return b.nowFn()
	}
	return time.Now()
}

// SetDropCallback installs the callback invoked whenever DirectBind refuses a
// WireGuard send or invalidates a peer's direct route (used by directRelayGuard
// to trip active guardedDirectConn connections immediately).
func (b *DirectBind) SetDropCallback(fn func(peerIP netip.Addr, peerKey key.NodePublic, reason string)) {
	b.mu.Lock()
	b.onDrop = fn
	b.mu.Unlock()
}

// SetSendHook installs a test hook invoked inside DirectBind.Send after
// wireguard-go encryption/queueing and immediately before the direct-route
// decision. The optional returned callback runs when that exact Send call
// returns, reporting whether the packet was sent and its error. Pass nil to
// uninstall.
func (b *DirectBind) SetSendHook(fn func(key.NodePublic) func(sent bool, err error)) {
	if fn == nil {
		b.sendHook.Store(nil)
		return
	}
	b.sendHook.Store(&fn)
}

func (b *DirectBind) notifyDrop(peerIP netip.Addr, peerKey key.NodePublic, reason string) {
	b.mu.Lock()
	fn := b.onDrop
	if !peerIP.IsValid() && !peerKey.IsZero() {
		peerIP = b.peerIPs[peerKey]
	}
	b.mu.Unlock()
	if fn != nil {
		fn(peerIP, peerKey, reason)
	}
}

// SeedPeerIP records the Tailscale overlay IP for peerKey so route invalidation
// and heartbeat probing can identify the peer even before the first Send.
func (b *DirectBind) SeedPeerIP(peerKey key.NodePublic, peerIP netip.Addr) {
	if peerKey.IsZero() || !peerIP.IsValid() {
		return
	}
	b.mu.Lock()
	b.peerIPs[peerKey] = peerIP.Unmap()
	b.mu.Unlock()
}

// SeedDirectRoute records or refreshes a confirmed direct UDP endpoint from a
// cryptographically authenticated DISCO pong (Endpoint != "", PeerRelay == "",
// DERPRegionID == 0).
func (b *DirectBind) SeedDirectRoute(peerKey key.NodePublic, addr netip.AddrPort) {
	if peerKey.IsZero() || !addr.IsValid() || addr.Port() == 0 {
		return
	}
	ip := addr.Addr().Unmap()
	if !ip.IsValid() || ip == tailcfg.DerpMagicIPAddr {
		return
	}
	norm := netip.AddrPortFrom(ip, addr.Port())
	now := b.now()
	b.mu.Lock()
	r := b.routes[peerKey]
	if r == nil {
		r = &directRoute{}
		b.routes[peerKey] = r
	}
	r.addr = norm
	r.trustUntil = now.Add(directTrustDuration)
	r.lastRecv = now
	b.mu.Unlock()
}

// RecordDirectRx promotes or refreshes peerKey's live direct UDP route. It is
// ONLY invoked from directRxEndpoint.FromPeer AFTER wireguard-go has verified
// ChaCha20-Poly1305 AEAD decryption AND replay-counter validation.
func (b *DirectBind) RecordDirectRx(peerKey key.NodePublic, src netip.AddrPort, peerIP netip.Addr) {
	if peerKey.IsZero() || !src.IsValid() || src.Port() == 0 {
		return
	}
	ip := src.Addr().Unmap()
	if !ip.IsValid() || ip == tailcfg.DerpMagicIPAddr {
		return
	}
	norm := netip.AddrPortFrom(ip, src.Port())
	now := b.now()
	b.mu.Lock()
	if peerIP.IsValid() {
		b.peerIPs[peerKey] = peerIP.Unmap()
	}
	r := b.routes[peerKey]
	if r == nil {
		r = &directRoute{}
		b.routes[peerKey] = r
	}
	r.addr = norm
	r.trustUntil = now.Add(directTrustDuration)
	r.lastRecv = now
	b.mu.Unlock()
}

// notePendingInit records an unauthenticated handshake-initiation source
// strictly in an isolated, bounded, short-lived table keyed by
// (peerKey, senderIdx). It NEVER modifies b.routes, PeerSnapshots, or Send for
// transport data; it is consumed ONLY if wireguard-go accepts that exact
// initiation and emits MessageResponseType with matching Receiver == senderIdx.
func (b *DirectBind) notePendingInit(peerKey key.NodePublic, senderIdx uint32, src netip.AddrPort) {
	if peerKey.IsZero() || !src.IsValid() || src.Port() == 0 {
		return
	}
	ip := src.Addr().Unmap()
	if !ip.IsValid() || ip == tailcfg.DerpMagicIPAddr {
		return
	}
	now := b.now()
	k := pendingInitKey{peerKey: peerKey, senderIdx: senderIdx}
	b.mu.Lock()
	defer b.mu.Unlock()
	for ek, ev := range b.pendingInits {
		if !now.Before(ev.expiresAt) {
			delete(b.pendingInits, ek)
		}
	}
	// First-writer wins while unexpired so a concurrent spoof cannot overwrite
	// a pending candidate for the same (peerKey, senderIdx).
	if cur, exists := b.pendingInits[k]; exists && now.Before(cur.expiresAt) {
		return
	}
	if len(b.pendingInits) >= maxPendingInits {
		var oldestKey pendingInitKey
		var oldestTime time.Time
		first := true
		for ek, ev := range b.pendingInits {
			if first || ev.expiresAt.Before(oldestTime) {
				oldestKey = ek
				oldestTime = ev.expiresAt
				first = false
			}
		}
		if !first {
			delete(b.pendingInits, oldestKey)
		}
	}
	b.pendingInits[k] = pendingInitEntry{
		addr:      netip.AddrPortFrom(ip, src.Port()),
		expiresAt: now.Add(directPendingInitTTL),
	}
}

func (b *DirectBind) popPendingInit(peerKey key.NodePublic, receiverIdx uint32, now time.Time) (netip.AddrPort, bool) {
	k := pendingInitKey{peerKey: peerKey, senderIdx: receiverIdx}
	b.mu.Lock()
	defer b.mu.Unlock()
	ent, ok := b.pendingInits[k]
	if !ok {
		return netip.AddrPort{}, false
	}
	delete(b.pendingInits, k)
	if !now.Before(ent.expiresAt) || !ent.addr.IsValid() {
		return netip.AddrPort{}, false
	}
	return ent.addr, true
}

// InvalidatePeerRoute clears peerKey's direct route immediately and notifies
// the drop callback (tripping any active guardedDirectConn for that peer).
func (b *DirectBind) InvalidatePeerRoute(peerKey key.NodePublic, reason string) {
	if peerKey.IsZero() {
		return
	}
	b.mu.Lock()
	delete(b.routes, peerKey)
	for ek := range b.pendingInits {
		if ek.peerKey == peerKey {
			delete(b.pendingInits, ek)
		}
	}
	peerIP := b.peerIPs[peerKey]
	fn := b.onDrop
	b.mu.Unlock()
	if fn != nil {
		if reason == "" {
			reason = "tailscale_relayed_data_blocked"
		}
		fn(peerIP, peerKey, reason)
	}
}

// NoteBlockedDERPRx records a non-disco packet dropped on DERP ingress
// (called from magicsock.Options.OnDERPRecv).
func (b *DirectBind) NoteBlockedDERPRx(peerKey key.NodePublic) {
	b.blockedDERPRx.Add(1)
}

// ActiveDirectRoute returns the peer's currently trusted direct UDP AddrPort
// if and only if a non-expired authenticated/verified direct route exists.
func (b *DirectBind) ActiveDirectRoute(peerKey key.NodePublic) (netip.AddrPort, bool) {
	addr, _, ok := b.DirectRouteState(peerKey)
	return addr, ok
}

// DirectRouteState returns the peer's currently trusted direct UDP AddrPort
// and exact trustUntil timestamp (for tests verifying unauthenticated/replayed
// packets neither hijack addr nor refresh freshness).
func (b *DirectBind) DirectRouteState(peerKey key.NodePublic) (netip.AddrPort, time.Time, bool) {
	if peerKey.IsZero() {
		return netip.AddrPort{}, time.Time{}, false
	}
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.routes[peerKey]
	if r == nil || !r.addr.IsValid() || !now.Before(r.trustUntil) {
		return netip.AddrPort{}, time.Time{}, false
	}
	return r.addr, r.trustUntil, true
}

// PeerSnapshots returns the current truthful direct route snapshot for every
// peer known to DirectBind, clearing CurAddr for expired routes. Handshake-
// local pendingInits are NEVER exposed here.
func (b *DirectBind) PeerSnapshots() map[key.NodePublic]DirectPeerSnapshot {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[key.NodePublic]DirectPeerSnapshot, len(b.routes))
	for pk, r := range b.routes {
		if r == nil {
			continue
		}
		snap := DirectPeerSnapshot{
			LastWrite: r.lastWrite,
		}
		if r.addr.IsValid() && now.Before(r.trustUntil) {
			snap.CurAddr = r.addr.String()
			snap.Active = !r.lastRecv.IsZero() && now.Sub(r.lastRecv) < directSessionActiveTimeout ||
				!r.lastWrite.IsZero() && now.Sub(r.lastWrite) < directSessionActiveTimeout
		}
		out[pk] = snap
	}
	return out
}

type heartbeatTarget struct {
	peerKey key.NodePublic
	peerIP  netip.Addr
}

// peersNeedingHeartbeat returns active peers whose direct route has gone quiet
// for at least directHeartbeatIdleAfter, so directEngine can run a DISCO probe
// to keep healthy idle NAT pinholes warm or detect a mid-session UDP cut early.
func (b *DirectBind) peersNeedingHeartbeat(now time.Time) []heartbeatTarget {
	b.mu.Lock()
	defer b.mu.Unlock()
	var targets []heartbeatTarget
	for pk, r := range b.routes {
		if r == nil || !r.addr.IsValid() {
			continue
		}
		lastAct := r.lastWrite
		if r.lastRecv.After(lastAct) {
			lastAct = r.lastRecv
		}
		if lastAct.IsZero() || now.Sub(lastAct) >= directSessionActiveTimeout {
			continue
		}
		if !r.lastRecv.IsZero() && now.Sub(r.lastRecv) < directHeartbeatIdleAfter {
			continue
		}
		if ip := b.peerIPs[pk]; ip.IsValid() {
			targets = append(targets, heartbeatTarget{peerKey: pk, peerIP: ip})
		}
	}
	return targets
}

// BlockedEgress returns the count of encrypted WireGuard packets refused at
// DirectBind.Send because no trusted direct UDP route was active.
func (b *DirectBind) BlockedEgress() uint64 { return b.blockedEgress.Load() }

// BlockedDERPRx returns the count of non-disco DERP packets dropped before
// reaching wireguard-go.
func (b *DirectBind) BlockedDERPRx() uint64 { return b.blockedDERPRx.Load() }

// SentDirect returns the count of WireGuard packets transmitted directly via
// DirectUDPListener.SendDirectUDP.
func (b *DirectBind) SentDirect() uint64 { return b.sentDirect.Load() }

func (b *DirectBind) BatchSize() int {
	return 1
}

func (b *DirectBind) SetMark(mark uint32) error {
	return b.inner.SetMark(mark)
}

func (b *DirectBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	return b.inner.ParseEndpoint(s)
}

func (b *DirectBind) ReceiveNames() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.receiveNames...)
}

func (b *DirectBind) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	innerFns, actualPort, err := b.inner.Open(port)
	if err != nil {
		return nil, 0, err
	}
	names := conn.NamesOf(b.inner, innerFns)
	wrapped := make([]conn.ReceiveFunc, len(innerFns))
	for i, fn := range innerFns {
		name := ""
		if i < len(names) {
			name = names[i]
		}
		switch {
		case strings.HasPrefix(name, "ReceiveDERP"):
			// Defense-in-depth on top of magicsock.Options.OnDERPRecv:
			// keep draining derpRecvCh so DISCO messages continue processing,
			// but never deliver any WireGuard packet arriving via DERP.
			innerFn := fn
			wrapped[i] = func(slab []byte, packets []conn.ReceivedPacket) (int, error) {
				for {
					n, rerr := innerFn(slab, packets)
					if rerr != nil {
						return 0, rerr
					}
					if n > 0 {
						b.blockedDERPRx.Add(uint64(n))
						for j := range n {
							packets[j].Size = 0
						}
					}
				}
			}
		case strings.HasPrefix(name, "ReceiveIPv6"):
			wrapped[i] = b.wrapUDPReceive(fn, true)
		default:
			wrapped[i] = b.wrapUDPReceive(fn, false)
		}
	}
	b.mu.Lock()
	b.receiveNames = append([]string(nil), names...)
	b.mu.Unlock()
	return wrapped, actualPort, nil
}

func parseWGMessageType(pkt []byte) uint32 {
	if len(pkt) < 4 {
		return 0
	}
	return binary.LittleEndian.Uint32(pkt[:4]) &^ wgHandshakeRetryMask
}

// wrapUDPReceive preserves each datagram's exact OS UDP source AddrPort on a
// per-packet directRxEndpoint wrapper WITHOUT promoting or refreshing any live
// peer route. Route promotion happens strictly later inside
// directRxEndpoint.FromPeer after WireGuard AEAD + replay verification.
func (b *DirectBind) wrapUDPReceive(innerFn conn.ReceiveFunc, isV6 bool) conn.ReceiveFunc {
	return func(slab []byte, packets []conn.ReceivedPacket) (int, error) {
		n, err := innerFn(slab, packets)
		if err != nil || n <= 0 {
			return n, err
		}
		src := b.udp.LastSrc(isV6)
		if !src.IsValid() {
			return n, nil
		}
		now := b.now()
		for i := range n {
			if packets[i].Size <= 0 || packets[i].Endpoint == nil {
				continue
			}
			ep := packets[i].Endpoint
			pkt := packets[i].Bytes(slab)
			var (
				initSender    uint32
				hasInitSender bool
			)
			if len(pkt) >= 8 && parseWGMessageType(pkt) == device.MessageInitiationType {
				initSender = binary.LittleEndian.Uint32(pkt[4:8])
				hasInitSender = true
			}
			var peerIP netip.Addr
			if _, isPeerEP := parseNodePublicHex(ep.DstToString()); isPeerEP {
				peerIP = ep.DstIP().Unmap()
			}
			packets[i].Endpoint = &directRxEndpoint{
				Endpoint:      ep,
				bind:          b,
				src:           src,
				peerIP:        peerIP,
				initSender:    initSender,
				hasInitSender: hasInitSender,
				trustUntil:    now.Add(directPendingInitTTL),
			}
		}
		return n, nil
	}
}

func (b *DirectBind) Close() error {
	return b.inner.Close()
}

// Send is the exact post-encryption WireGuard egress seam. It NEVER delegates
// to magicsock's inner.Send (so zero DERP and zero PeerRelay egress paths
// exist for WireGuard data); every packet is sent strictly over DirectUDPListener.
func (b *DirectBind) Send(bufs [][]byte, ep conn.Endpoint, offset int) (retErr error) {
	if len(bufs) == 0 {
		return nil
	}
	if ep == nil {
		b.blockedEgress.Add(uint64(len(bufs)))
		return errDirectPathRequired
	}

	// Stateless cookie reply sent by wireguard-go's SendHandshakeCookie back
	// to the exact datagram source carried on directRxEndpoint without mutating
	// any live peer route.
	if rxEP, ok := ep.(*directRxEndpoint); ok {
		if len(bufs) == 1 && offset <= len(bufs[0]) && parseWGMessageType(bufs[0][offset:]) == device.MessageCookieReplyType {
			if !b.now().Before(rxEP.trustUntil) || !rxEP.src.IsValid() {
				b.blockedEgress.Add(1)
				return errDirectPathRequired
			}
			if err := b.udp.SendDirectUDP(bufs[0][offset:], rxEP.src); err != nil {
				return err
			}
			b.sentDirect.Add(1)
			return nil
		}
		b.blockedEgress.Add(uint64(len(bufs)))
		return errDirectPathRequired
	}

	peerKey, haveKey := parseNodePublicHex(ep.DstToString())
	peerIP := ep.DstIP().Unmap()
	if !haveKey {
		b.blockedEgress.Add(uint64(len(bufs)))
		b.notifyDrop(peerIP, peerKey, "tailscale_relayed_data_blocked")
		return errDirectPathRequired
	}

	if peerIP.IsValid() {
		b.SeedPeerIP(peerKey, peerIP)
	}

	sent := false
	if hook := b.sendHook.Load(); hook != nil {
		if after := (*hook)(peerKey); after != nil {
			defer func() { after(sent, retErr) }()
		}
	}

	now := b.now()

	// Handshake Response (MessageResponseType = 2): wireguard-go emits this
	// exclusively at device/receive.go:369 AFTER ConsumeMessageInitiation has
	// verified MAC1, peer membership, static-static AEAD, TAI64N anti-replay,
	// and anti-flood. Send the response to the handshake-local candidate for
	// that exact initiation Sender index (echoed in Response.Receiver) WITHOUT
	// mutating b.routes; live route promotion waits for authenticated FromPeer
	// (post-AEAD/replay transport packet) or a verified direct DISCO pong.
	if len(bufs) == 1 && offset+12 <= len(bufs[0]) {
		pkt := bufs[0][offset:]
		if parseWGMessageType(pkt) == device.MessageResponseType {
			receiverIdx := binary.LittleEndian.Uint32(pkt[8:12])
			if candAddr, ok := b.popPendingInit(peerKey, receiverIdx, now); ok {
				if err := b.udp.SendDirectUDP(pkt, candAddr); err != nil {
					return err
				}
				sent = true
				b.sentDirect.Add(1)
				return nil
			}
		}
	}

	b.mu.Lock()
	r := b.routes[peerKey]
	var dst netip.AddrPort
	ok := r != nil && r.addr.IsValid() && now.Before(r.trustUntil)
	if ok {
		dst = r.addr
		r.lastWrite = now
	}
	b.mu.Unlock()

	if !ok {
		b.blockedEgress.Add(uint64(len(bufs)))
		b.notifyDrop(peerIP, peerKey, "tailscale_relayed_data_blocked")
		return errDirectPathRequired
	}

	for _, buf := range bufs {
		if offset > len(buf) {
			continue
		}
		if err := b.udp.SendDirectUDP(buf[offset:], dst); err != nil {
			if isFatalUDPSendErr(err) {
				b.InvalidatePeerRoute(peerKey, "tailscale_relayed_data_blocked")
			}
			return err
		}
	}
	sent = true
	b.sentDirect.Add(uint64(len(bufs)))
	return nil
}

func isFatalUDPSendErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errPeerRelayBlocked) || errors.Is(err, errDirectPathRequired) || errors.Is(err, net.ErrClosed)
}

func parseNodePublicHex(s string) (key.NodePublic, bool) {
	if len(s) != 64 {
		return key.NodePublic{}, false
	}
	var raw [32]byte
	if _, err := hex.Decode(raw[:], []byte(s)); err != nil {
		return key.NodePublic{}, false
	}
	return key.NodePublicFromRaw32(mem.B(raw[:])), true
}

// directRxEndpoint wraps every UDP packet's conn.Endpoint returned by
// DirectBind's receive loop so DirectBind can preserve the exact OS UDP source
// address per datagram and promote/refresh live peer routes ONLY at
// wireguard-go's authenticated post-AEAD/post-replay FromPeer seam.
type directRxEndpoint struct {
	conn.Endpoint
	bind          *DirectBind
	src           netip.AddrPort
	peerIP        netip.Addr
	initSender    uint32
	hasInitSender bool
	trustUntil    time.Time
}

var (
	_ conn.Endpoint                = (*directRxEndpoint)(nil)
	_ conn.InitiationAwareEndpoint = (*directRxEndpoint)(nil)
	_ conn.PeerAwareEndpoint       = (*directRxEndpoint)(nil)
)

// InitiationMessagePublicKey runs BEFORE static-static AEAD and TAI64N replay
// checks (wireguard-go device/noise-protocol.go:518). It MUST NOT promote or
// refresh any live route (and intentionally does not forward pre-auth activity
// to magicsock); it stores only an isolated handshake-local candidate keyed by
// (peerKey, initSender).
func (ep *directRxEndpoint) InitiationMessagePublicKey(peerPublicKey [32]byte) {
	if ep.hasInitSender {
		pk := key.NodePublicFromRaw32(mem.B(peerPublicKey[:]))
		ep.bind.notePendingInit(pk, ep.initSender, ep.src)
	}
}

// FromPeer is called by wireguard-go strictly AFTER ChaCha20-Poly1305 AEAD
// decryption and replay-counter validation succeed (device/receive.go:501).
// Only here do we promote or refresh the peer's live direct UDP route.
func (ep *directRxEndpoint) FromPeer(peerPublicKey [32]byte) {
	pk := key.NodePublicFromRaw32(mem.B(peerPublicKey[:]))
	ep.bind.RecordDirectRx(pk, ep.src, ep.peerIP)
	if pa, ok := ep.Endpoint.(conn.PeerAwareEndpoint); ok {
		pa.FromPeer(peerPublicKey)
	}
}
