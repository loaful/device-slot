package cli

// Hermetic network-impairment harness, WS/TCP half (v0.9.0 spec §13): an
// in-process routing-only broker behind a bidirectional TCP impairment proxy
// (per-connection one-way delay, jitter, bandwidth, and a blackhole switch),
// plus a request counter that sees every /v1/data and /v1/lend upgrade.

import (
	"context"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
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
}

// startHXBroker starts the broker and an impairment proxy whose per-leg
// one-way delay is prof.OneWay/2, so Caller<->Host through the broker sees
// prof's full one-way delay.
func startHXBroker(t *testing.T, prof hxPathProfile, seed int64) *hxBroker {
	t.Helper()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	hb := &hxBroker{}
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
	leg := hxProfile{OneWay: prof.RTT / 4, Jitter: prof.Jit / 2, Mbps: prof.Mbps}
	px, err := startHXTCPProxy(ts.Listener.Addr().String(), leg, seed)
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

type hxTCPProxy struct {
	ln       net.Listener
	upstream string
	prof     hxProfile
	seed     atomic.Int64

	blackhole atomic.Bool // hold every byte (TCP blackhole) while set

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	wg    sync.WaitGroup
}

func startHXTCPProxy(upstream string, prof hxProfile, seed int64) (*hxTCPProxy, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &hxTCPProxy{ln: ln, upstream: upstream, prof: prof, conns: map[net.Conn]struct{}{}}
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

func (p *hxTCPProxy) track(c net.Conn, add bool) {
	p.mu.Lock()
	if add {
		p.conns[c] = struct{}{}
	} else {
		delete(p.conns, c)
	}
	p.mu.Unlock()
}

func (p *hxTCPProxy) Close() {
	_ = p.ln.Close()
	p.mu.Lock()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *hxTCPProxy) serve(client net.Conn) {
	up, err := net.Dial("tcp4", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	p.track(client, true)
	p.track(up, true)
	defer func() {
		p.track(client, false)
		p.track(up, false)
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); p.pipe(up, client, p.seed.Add(1)) }()
	go func() { defer wg.Done(); p.pipe(client, up, p.seed.Add(1)) }()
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
// (TCP) while adding propagation delay, jitter, and serialization delay.
func (p *hxTCPProxy) pipe(dst, src net.Conn, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	q := make(chan hxChunk, 4096)
	go func() {
		defer close(q)
		var linkFree, lastAt time.Time
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			now := time.Now()
			if n > 0 {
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
				if at.Before(lastAt) {
					at = lastAt // TCP never reorders
				}
				lastAt = at
				q <- hxChunk{at: at, data: append([]byte(nil), buf[:n]...)}
			}
			if err != nil {
				q <- hxChunk{at: lastAt, eof: true}
				return
			}
		}
	}()
	for ch := range q {
		for p.blackhole.Load() {
			time.Sleep(5 * time.Millisecond)
		}
		if d := time.Until(ch.at); d > 0 {
			time.Sleep(d)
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
		}
	}
}
