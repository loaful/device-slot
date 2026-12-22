package cli

// Hermetic network-impairment harness, WS/TCP half (v0.9.0 spec §13): an
// in-process routing-only broker behind a bidirectional TCP impairment proxy
// (per-connection one-way delay, jitter, bandwidth, seeded segment loss
// modelled as a retransmission delay, and a blackhole switch), plus request
// counters for every /v1/data and /v1/lend upgrade and a Host egress meter
// on relay payload channels.

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/broker"
)

type hxBroker struct {
	URL string // what both peers dial: the impaired proxy in front of the broker

	dataUpgrades atomic.Int64 // /v1/data requests (relay carrier channels)
	lendUpgrades atomic.Int64 // /v1/lend requests (bootstrap + signaling)

	proxy *hxTCPProxy
	// wire counts every WebSocket message the broker splices, per relay
	// channel and direction (spec §14 wire meter).
	wire *hxWireMeter
}

// hxWireCount is one channel direction's spliced messages and bytes.
type hxWireCount struct{ Msgs, Bytes int64 }

// hxWireMeter is the broker Observer behind the spec §14 wire meter: it
// counts the messages the broker actually relays, at the same boundary the
// deployed broker's per-channel frame cap counts (cf-broker DATA_MAX_FRAMES,
// incoming frames of both peers).
type hxWireMeter struct {
	mu     sync.Mutex
	counts map[string]hxWireCount // channel + "|" + direction
	life   hxChannelLife
	since  map[string]time.Time // lease/channel -> when its first peer reserved it
}

// hxChannelLife is the broker's /v1/data channel lifecycle over a run (spec
// §14 meter): the peaks of reserved-but-unpaired channels (stale sockets
// included) and of paired splices, the longest a channel stayed pending,
// and the refusals by code.
type hxChannelLife struct {
	Pending, Paired         int
	PendingPeak, PairedPeak int
	PendingMax              time.Duration
	R429, R1013, R1008      int
	// Refused1008 counts the 1008 refusals per channel class (hxWireClass).
	Refused1008 map[string]int
	// PendingBy is the pending count per channel class at the overall
	// pending peak.
	PendingBy  map[string]int
	pendingNow map[string]int
}

func (l hxChannelLife) String() string {
	return fmt.Sprintf("pending %d (max %s) / paired %d; 429/1013/1008 %d/%d/%d%s%s",
		l.PendingPeak, hxMS(l.PendingMax), l.PairedPeak, l.R429, l.R1013, l.R1008,
		hxByClass(" (pending at peak:", l.PendingBy), hxByClass(" (1008 by class:", l.Refused1008))
}

// hxByClass formats a per-class count map in class order ("" when empty).
func hxByClass(label string, m map[string]int) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := label
	for _, k := range keys {
		out += fmt.Sprintf(" %s:%d", k, m[k])
	}
	return out + ")"
}

func (m *hxWireMeter) OnDataChannel(lease, channel string, ev broker.ChannelEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := &m.life
	k := lease + "/" + channel
	switch ev {
	case broker.ChannelPending:
		l.Pending++
		if l.pendingNow == nil {
			l.pendingNow = map[string]int{}
		}
		l.pendingNow[hxWireClass(channel)]++
		if l.Pending > l.PendingPeak {
			l.PendingPeak = l.Pending
			l.PendingBy = maps.Clone(l.pendingNow)
		}
		m.since[k] = time.Now()
	case broker.ChannelPendingGone:
		l.Pending--
		l.pendingNow[hxWireClass(channel)]--
		if at, ok := m.since[k]; ok {
			l.PendingMax = max(l.PendingMax, time.Since(at))
			delete(m.since, k)
		}
	case broker.ChannelPaired:
		l.Paired++
		l.PairedPeak = max(l.PairedPeak, l.Paired)
	case broker.ChannelClosed:
		l.Paired--
	case broker.ChannelRejected429:
		l.R429++
	case broker.ChannelRejected1013:
		l.R1013++
	case broker.ChannelRejected1008:
		l.R1008++
		if l.Refused1008 == nil {
			l.Refused1008 = map[string]int{}
		}
		l.Refused1008[hxWireClass(channel)]++
		if os.Getenv("HX_DEBUG_CHAN") != "" && l.R1008 <= 20 {
			fmt.Fprintf(os.Stderr, "DEBUG chan 1008 %s %s at %d ms\n", lease, channel, hxNow()/1e6)
		}
	}
}

// lifecycle copies the channel lifecycle so far.
func (m *hxWireMeter) lifecycle() hxChannelLife {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.life
	l.Refused1008, l.PendingBy, l.pendingNow = maps.Clone(l.Refused1008), maps.Clone(l.PendingBy), nil
	return l
}

func (m *hxWireMeter) OnDataFrame(lease, channel, direction string, raw []byte) ([]byte, bool) {
	if lease == "lend" {
		channel = "lend" // /v1/lend signaling (the channel is its rendezvous id)
	}
	m.mu.Lock()
	k := channel + "|" + direction
	c := m.counts[k]
	c.Msgs++
	c.Bytes += int64(len(raw))
	m.counts[k] = c
	m.mu.Unlock()
	return nil, false
}

// snapshot copies the counts so far.
func (m *hxWireMeter) snapshot() map[string]hxWireCount {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]hxWireCount, len(m.counts))
	for k, v := range m.counts {
		out[k] = v
	}
	return out
}

// hxWireClass groups a relay channel name into the spec §14 classes: c
// (c1: liveness, credits, screen input and acks), d (d1: ADB), v (v1-<gen>:
// screen video), rv (rendezvous ladder), g (governor candidate lanes), or
// the name itself.
func hxWireClass(channel string) string {
	switch {
	case channel == "c1":
		return "c"
	case channel == "d1":
		return "d"
	case strings.HasPrefix(channel, "v1-"):
		return "v"
	case strings.HasPrefix(channel, "rv-"):
		return "rv"
	case strings.HasPrefix(channel, "gv-"), strings.HasPrefix(channel, "gd-"), strings.HasPrefix(channel, "gs-"):
		return "g"
	}
	return channel
}

// startHXBroker starts the broker and an impairment proxy whose per-leg
// one-way delay is a quarter RTT, so Caller<->Host through the broker sees
// the profile's full RTT. Path loss applies on each leg at half the
// profile's rate, so end to end it matches the profile.
func startHXBroker(t *testing.T, prof hxPathProfile, seed int64) *hxBroker {
	t.Helper()
	wire := &hxWireMeter{counts: map[string]hxWireCount{}, since: map[string]time.Time{}}
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Observer: wire})
	if err != nil {
		t.Fatal(err)
	}
	hb := &hxBroker{wire: wire}
	inner := bs.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/data"):
			hb.dataUpgrades.Add(1)
		case strings.HasSuffix(r.URL.Path, "/v1/lend"):
			hb.lendUpgrades.Add(1)
		}
		inner.ServeHTTP(w, r)
	}))
	leg := hxProfile{OneWay: prof.RTT / 4, Jitter: prof.Jit / 2, Mbps: prof.Mbps, Loss: prof.Loss / 2}
	px, err := startHXTCPProxy(ts.Listener.Addr().String(), leg, seed, prof.RTT)
	if err != nil {
		ts.Close()
		t.Fatal(err)
	}
	hb.proxy = px
	hb.URL = "http://" + px.ln.Addr().String() + "/slot"
	t.Cleanup(func() {
		px.Close()
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(cctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	return hb
}

// hxTCPSegment is the loss granularity of the TCP model (one MSS).
const hxTCPSegment = 1460

type hxTCPProxy struct {
	ln       net.Listener
	upstream string
	prof     hxProfile
	rto      time.Duration // delay a lost segment (and everything behind it) incurs
	seed     atomic.Int64

	blackhole atomic.Bool // hold every byte (TCP blackhole) while set
	// hold, when set, holds the bytes of the relay channels it selects
	// only (F3 partial blackholes).
	hold  atomic.Pointer[hxHold]
	moved atomic.Pointer[hxMoved]
	// toPeer counts bytes delivered toward each role's peer socket
	// (broker -> client), F3oneway's witness of the open direction.
	toCaller, toHost atomic.Int64

	// chans logs every relay channel a peer opened, with its hxNow.
	chanMu sync.Mutex
	chans  []hxChanOpen

	// Host egress on relay payload channels (/v1/data with role=host and a
	// channel other than ctl): hxNow times of every chunk read from the Host
	// after its upgrade request, the relay twin of hxRouter.largeH2C.
	egressMu  sync.Mutex
	hostEgrNS []int64

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed chan struct{} // closed by Close; every wait in the proxy watches it
	wg     sync.WaitGroup
}

func startHXTCPProxy(upstream string, prof hxProfile, seed int64, rtt time.Duration) (*hxTCPProxy, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	// Linux's minimum RTO (200 ms), or 1.5 RTT when larger: a lost segment
	// costs at least one retransmission timeout.
	rto := 200 * time.Millisecond
	if r := rtt * 3 / 2; r > rto {
		rto = r
	}
	p := &hxTCPProxy{ln: ln, upstream: upstream, prof: prof, rto: rto, conns: map[net.Conn]struct{}{}, closed: make(chan struct{})}
	p.seed.Store(seed)
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				p.serve(c)
			}()
		}
	}()
	return p, nil
}

// hostEgressBetween counts Host payload-channel chunks sent in (lo, hi].
func (p *hxTCPProxy) hostEgressBetween(lo, hi int64) (n int) {
	p.egressMu.Lock()
	defer p.egressMu.Unlock()
	for _, v := range p.hostEgrNS {
		if v > lo && v <= hi {
			n++
		}
	}
	return
}

// track registers or removes c. Registration after Close took its snapshot
// is refused and closes c, so no connection outlives the proxy.
func (p *hxTCPProxy) track(c net.Conn, add bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !add {
		delete(p.conns, c)
		return true
	}
	select {
	case <-p.closed:
		_ = c.Close()
		return false
	default:
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *hxTCPProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	select {
	case <-p.closed:
	default:
		close(p.closed)
	}
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

// hxIsHostPayloadUpgrade reports whether an HTTP upgrade request opens a
// Host-side relay payload channel (/v1/data, role=host, channel != ctl).
func hxIsHostPayloadUpgrade(head []byte) bool {
	line, _, _ := bytes.Cut(head, []byte("\r\n"))
	parts := strings.Fields(string(line))
	if len(parts) < 2 {
		return false
	}
	u, err := url.Parse(parts[1])
	if err != nil || !strings.HasSuffix(u.Path, "/v1/data") {
		return false
	}
	q := u.Query()
	return q.Get("role") == "host" && q.Get("channel") != "" && !strings.HasPrefix(q.Get("channel"), "c")
}

// hxUpgradeChannel returns the relay channel an HTTP upgrade request opens
// (/v1/data?channel=...), or "".
func hxUpgradeChannel(head []byte) string {
	line, _, _ := bytes.Cut(head, []byte("\r\n"))
	parts := strings.Fields(string(line))
	if len(parts) < 2 {
		return ""
	}
	u, err := url.Parse(parts[1])
	if err != nil || !strings.HasSuffix(u.Path, "/v1/data") {
		return ""
	}
	return u.Query().Get("channel")
}

// hxUpgradeRole returns the role an HTTP upgrade request names, or "".
func hxUpgradeRole(head []byte) string {
	line, _, _ := bytes.Cut(head, []byte("\r\n"))
	parts := strings.Fields(string(line))
	if len(parts) < 2 {
		return ""
	}
	u, err := url.Parse(parts[1])
	if err != nil {
		return ""
	}
	return u.Query().Get("role")
}

type hxChanOpen struct {
	ns int64
	ch string
}

// channelsAfter lists the relay channels opened after ns.
func (p *hxTCPProxy) channelsAfter(ns int64) []string {
	p.chanMu.Lock()
	defer p.chanMu.Unlock()
	var out []string
	for _, c := range p.chans {
		if c.ns > ns {
			out = append(out, c.ch)
		}
	}
	return out
}

// hxHold selects the relay conns a partial blackhole holds: channels with
// one of Prefixes ("" = every channel), in both directions or only toward
// the peers (ToPeerOnly: broker -> client).
type hxHold struct {
	Prefixes   []string
	ToPeerOnly bool
	// Role, when set, holds only that role's conns ("caller" or "host"):
	// with ToPeerOnly one end-to-end direction alone is lost.
	Role string
}

func (h *hxHold) holds(channel, role *string, fromClient bool) bool {
	if h == nil || channel == nil || (h.ToPeerOnly && fromClient) {
		return false
	}
	if h.Role != "" && (role == nil || *role != h.Role) {
		return false
	}
	for _, p := range h.Prefixes {
		if p == "" || strings.HasPrefix(*channel, p) {
			return true
		}
	}
	return false
}

// hxMoved: a side ("" = both) that changed address at ns.
type hxMoved struct {
	role string
	ns   int64
}

func (m *hxMoved) kills(role *string, born int64) bool {
	return m != nil && role != nil && *role != "" && born < m.ns && (m.role == "" || m.role == *role)
}

func (p *hxTCPProxy) serve(client net.Conn) {
	born := hxNow()
	up, err := net.Dial("tcp4", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	if !p.track(client, true) || !p.track(up, true) {
		_ = client.Close()
		_ = up.Close()
		return
	}
	defer func() {
		p.track(client, false)
		p.track(up, false)
	}()
	var wg sync.WaitGroup
	var channel, role atomic.Pointer[string] // the relay channel and role this conn opened
	wg.Add(2)
	go func() { defer wg.Done(); p.pipe(up, client, p.seed.Add(1), true, &channel, &role, born) }()
	go func() { defer wg.Done(); p.pipe(client, up, p.seed.Add(1), false, &channel, &role, born) }()
	wg.Wait()
	_ = client.Close()
	_ = up.Close()
}

type hxChunk struct {
	at   time.Time
	data []byte
	eof  bool
}

// pipe copies src->dst through a timestamped FIFO, preserving byte order
// (TCP) while adding propagation delay, jitter, serialization delay, and a
// retransmission delay for each lost segment that also holds back every byte
// behind it (head-of-line blocking). fromClient marks the client->broker
// direction, where the Host egress meter applies.
func (p *hxTCPProxy) pipe(dst, src net.Conn, seed int64, fromClient bool, channel, role *atomic.Pointer[string], born int64) {
	rng := rand.New(rand.NewSource(seed))
	q := make(chan hxChunk, 4096)
	go func() {
		defer close(q)
		var linkFree, lastAt time.Time
		first, meter := true, false
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			now := time.Now()
			if n > 0 {
				if fromClient && first {
					meter = hxIsHostPayloadUpgrade(buf[:n])
					ch, rl := hxUpgradeChannel(buf[:n]), hxUpgradeRole(buf[:n])
					role.Store(&rl)
					channel.Store(&ch)
					if ch != "" {
						p.chanMu.Lock()
						p.chans = append(p.chans, hxChanOpen{ns: hxNow(), ch: ch})
						p.chanMu.Unlock()
					}
				} else if meter && n >= hxPayloadDatagramMin {
					p.egressMu.Lock()
					p.hostEgrNS = append(p.hostEgrNS, hxNow())
					p.egressMu.Unlock()
				}
				first = false
				start := now
				if p.prof.Mbps > 0 {
					if linkFree.After(start) {
						start = linkFree
					}
					start = start.Add(time.Duration(float64(n*8) / (p.prof.Mbps * 1e6) * float64(time.Second)))
					linkFree = start
				}
				at := start.Add(p.prof.OneWay)
				if p.prof.Jitter > 0 {
					at = at.Add(time.Duration(rng.Int63n(int64(2*p.prof.Jitter))) - p.prof.Jitter)
				}
				if p.prof.Loss > 0 {
					for seg := 0; seg < n; seg += hxTCPSegment {
						if rng.Float64() < p.prof.Loss {
							at = at.Add(p.rto)
						}
					}
				}
				if at.Before(lastAt) {
					at = lastAt // TCP never reorders
				}
				lastAt = at
				select {
				case q <- hxChunk{at: at, data: append([]byte(nil), buf[:n]...)}:
				case <-p.closed:
					return
				}
			}
			if err != nil {
				select {
				case q <- hxChunk{at: lastAt, eof: true}:
				case <-p.closed:
				}
				return
			}
		}
	}()
	wait := func(d time.Duration) bool {
		if d <= 0 {
			return true
		}
		tm := time.NewTimer(d)
		defer tm.Stop()
		select {
		case <-tm.C:
			return true
		case <-p.closed:
			return false
		}
	}
	for ch := range q {
		for p.blackhole.Load() || p.hold.Load().holds(channel.Load(), role.Load(), fromClient) || p.moved.Load().kills(role.Load(), born) {
			if !wait(2 * time.Millisecond) {
				_ = dst.Close()
				_ = src.Close()
				return
			}
		}
		if !wait(time.Until(ch.at)) {
			_ = dst.Close()
			_ = src.Close()
			return
		}
		if ch.eof {
			if tc, ok := dst.(*net.TCPConn); ok {
				_ = tc.CloseWrite()
			}
			continue
		}
		if _, err := dst.Write(ch.data); err != nil {
			_ = dst.Close()
			_ = src.Close()
		} else if !fromClient {
			if r := role.Load(); r != nil && *r == "caller" {
				p.toCaller.Add(int64(len(ch.data)))
			} else if r != nil && *r == "host" {
				p.toHost.Add(int64(len(ch.data)))
			}
		}
	}
}
