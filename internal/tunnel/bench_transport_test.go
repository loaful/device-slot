package tunnel_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Pipelined propagation-delay TCP shaper (preserves BDP at 40 ms RTT) ---

type delayedChunk struct {
	data      []byte
	deliverAt time.Time
}

type shapedTCPProxy struct {
	ln     net.Listener
	target string
	oneWay time.Duration
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

func startShapedTCPProxy(t *testing.T, target string, oneWay time.Duration) *shapedTCPProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen shaped proxy: %v", err)
	}
	p := &shapedTCPProxy{
		ln:     ln,
		target: target,
		oneWay: oneWay,
		conns:  map[net.Conn]struct{}{},
	}
	p.wg.Add(1)
	go p.acceptLoop()
	t.Cleanup(func() { p.Close() })
	return p
}

func (p *shapedTCPProxy) Addr() string { return p.ln.Addr().String() }

func (p *shapedTCPProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	_ = p.ln.Close()
	for c := range p.conns {
		_ = c.Close()
	}
	p.mu.Unlock()
	p.wg.Wait()
}

func (p *shapedTCPProxy) track(c net.Conn) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = c.Close()
		return
	}
	p.conns[c] = struct{}{}
	p.mu.Unlock()
}

func (p *shapedTCPProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *shapedTCPProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.wg.Add(1)
		go p.handleConn(client)
	}
}

func (p *shapedTCPProxy) handleConn(client net.Conn) {
	defer p.wg.Done()
	p.track(client)
	defer func() {
		p.untrack(client)
		_ = client.Close()
	}()

	upstream, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		return
	}
	p.track(upstream)
	defer func() {
		p.untrack(upstream)
		_ = upstream.Close()
	}()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		delayedPipe(upstream, client, p.oneWay)
	}()
	go func() {
		defer wg.Done()
		delayedPipe(client, upstream, p.oneWay)
	}()
	wg.Wait()
}

// delayedPipe forwards bytes from src to dst with a pipelined propagation delay
// of oneWay per direction. Unlike a blocking Read/Write sleep, chunks stream
// concurrently into a timestamped FIFO queue so bandwidth-delay product (BDP)
// and TCP/yamux window scaling behave authentically.
func delayedPipe(dst, src net.Conn, oneWay time.Duration) {
	var (
		mu     sync.Mutex
		cond   = sync.NewCond(&mu)
		queue  []delayedChunk
		eof    bool
		closed bool
	)

	// Writer goroutine pops timestamped chunks in FIFO order and delivers each
	// at its scheduled arrival instant.
	doneW := make(chan struct{})
	go func() {
		defer close(doneW)
		var timer *time.Timer
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		for {
			mu.Lock()
			for len(queue) == 0 && !eof && !closed {
				cond.Wait()
			}
			if len(queue) == 0 {
				mu.Unlock()
				if tc, ok := dst.(*net.TCPConn); ok {
					_ = tc.CloseWrite()
				}
				return
			}
			chunk := queue[0]
			queue[0] = delayedChunk{}
			queue = queue[1:]
			if len(queue) == 0 {
				queue = nil
			}
			mu.Unlock()

			if wait := time.Until(chunk.deliverAt); wait > 0 {
				if timer == nil {
					timer = time.NewTimer(wait)
				} else {
					timer.Reset(wait)
				}
				<-timer.C
			}
			if _, err := dst.Write(chunk.data); err != nil {
				mu.Lock()
				closed = true
				cond.Broadcast()
				mu.Unlock()
				_ = src.Close()
				return
			}
		}
	}()

	buf := make([]byte, 64*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			cp := make([]byte, n)
			copy(cp, buf[:n])
			now := time.Now()
			mu.Lock()
			if closed {
				mu.Unlock()
				break
			}
			queue = append(queue, delayedChunk{
				data:      cp,
				deliverAt: now.Add(oneWay),
			})
			cond.Signal()
			mu.Unlock()
		}
		if err != nil {
			break
		}
	}

	mu.Lock()
	eof = true
	cond.Broadcast()
	mu.Unlock()
	<-doneW
}

func shapedHTTPClient(proxyAddr string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", proxyAddr)
			},
			DisableCompression: true,
		},
	}
}

// --- Deterministic APK-entropy payload generator ---

// buildAPKEntropyUnit builds a deterministic 1 MiB unit matching APK byte
// entropy: 84% incompressible ChaCha/SHA-256 stream bytes (compressed DEX/SO/PNG)
// plus 16% structured ZIP/manifest-like metadata.
func buildAPKEntropyUnit(unitSize int) []byte {
	out := make([]byte, unitSize)
	incomp := (unitSize * 84) / 100
	var seed [32]byte
	copy(seed[:], []byte("device-slot-goal04-apk-entropy-v1"))
	off := 0
	var counter uint64
	for off < incomp {
		var blk [40]byte
		copy(blk[:32], seed[:])
		blk[32] = byte(counter)
		blk[33] = byte(counter >> 8)
		blk[34] = byte(counter >> 16)
		blk[35] = byte(counter >> 24)
		blk[36] = byte(counter >> 32)
		blk[37] = byte(counter >> 40)
		blk[38] = byte(counter >> 48)
		blk[39] = byte(counter >> 56)
		h := sha256.Sum256(blk[:])
		n := copy(out[off:incomp], h[:])
		off += n
		counter++
	}
	meta := []byte("PK\x03\x04AndroidManifest.xml/classes.dex/resources.arsc/META-INF/MANIFEST.MF\n")
	for off < unitSize {
		n := copy(out[off:], meta)
		off += n
	}
	return out
}

func expectedPayloadSHA256(unit []byte, totalBytes int64) string {
	h := sha256.New()
	rem := totalBytes
	for rem > 0 {
		chunk := unit
		if int64(len(chunk)) > rem {
			chunk = unit[:rem]
		}
		_, _ = h.Write(chunk)
		rem -= int64(len(chunk))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// --- Fake upstream ADB server with streaming abb_exec SHA-256 sink + shell echo ---

type benchADBSink struct {
	ln           net.Listener
	bulkReceived atomic.Int64
	shellCount   atomic.Int64
}

func startBenchADBSink(t *testing.T) *benchADBSink {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen bench adb sink: %v", err)
	}
	s := &benchADBSink{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleConn(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *benchADBSink) dialer() adbbridge.UpstreamDialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", s.ln.Addr().String())
	}
}

func (s *benchADBSink) handleConn(c net.Conn) {
	defer c.Close()
	for {
		req, err := adbproto.ReadMessage(c)
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(req, "host:tport:serial:"):
			_ = adbproto.WriteOKAYTransport(c, 1)
		case strings.HasPrefix(req, "host:transport:"):
			_ = adbproto.WriteOKAY(c)
		case req == "host:features" || (strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features")):
			_ = adbproto.WriteOKAYData(c, "shell_v2,cmd,stat_v2,abb,abb_exec")
			return
		case strings.HasPrefix(req, "shell:echo "):
			s.shellCount.Add(1)
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, strings.TrimPrefix(req, "shell:echo ")+"\n")
			return
		case strings.HasPrefix(req, "abb_exec:package\x00install\x00"):
			_ = adbproto.WriteOKAY(c)
			h := sha256.New()
			buf := make([]byte, 64*1024)
			var total int64
			for {
				n, rerr := c.Read(buf)
				if n > 0 {
					_, _ = h.Write(buf[:n])
					total += int64(n)
				}
				if rerr != nil {
					break
				}
			}
			s.bulkReceived.Add(total)
			_, _ = fmt.Fprintf(c, "Success bytes=%d sha256=%s\n", total, hex.EncodeToString(h.Sum(nil)))
			return
		default:
			_ = adbproto.WriteFAIL(c, "unsupported bench adb service: "+req)
			return
		}
	}
}

// --- Isolated host daemon subprocess for per-run Host Daemon RSS/heap (S3-07) ---

type hostBenchHelperConfig struct {
	BrokerURL       string         `json:"broker_url"`
	ProxyAddr       string         `json:"proxy_addr"`
	UpstreamADBAddr string         `json:"upstream_adb_addr"`
	Ticket          *tunnel.Ticket `json:"ticket"`
	HostPrivB64     string         `json:"host_priv_b64"`
	HostEphPrivB64  string         `json:"host_eph_priv_b64"`
	MuxMode         tunnel.MuxMode `json:"mux_mode"`
	YamuxWindow     uint32         `json:"yamux_window_bytes"`
	RevSocketRoot   string         `json:"rev_socket_root"`
}

type hostBenchMetrics struct {
	MaxRSSMiB          float64 `json:"max_rss_mib"`
	PeakHeapInuseMiB   float64 `json:"peak_heap_inuse_mib"`
	PeakHeapAllocMiB   float64 `json:"peak_heap_alloc_mib"`
	BeforeHeapAllocMiB float64 `json:"before_heap_alloc_mib"`
	TotalAllocDeltaMiB float64 `json:"total_alloc_delta_mib"`
	GoroutinesBefore   int     `json:"goroutines_before"`
	GoroutinesAfter    int     `json:"goroutines_after"`
}

// TestTransportBenchHostHelper runs the host daemon half (adbbridge.HostBridge
// + tunnel.DialHostTransport + tunnel.ServeHostSession) in its own isolated OS
// process so each benchmark configuration and round reports true per-config
// Host Daemon Max RSS via syscall.Getrusage(RUSAGE_SELF) (S3-07).
func TestTransportBenchHostHelper(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_BENCH_HOST_HELPER") != "1" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	cfgLine, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read helper config: %v", err)
	}
	var cfg hostBenchHelperConfig
	if err := json.Unmarshal(bytes.TrimSpace(cfgLine), &cfg); err != nil {
		t.Fatalf("decode helper config: %v", err)
	}
	hostPrivRaw, err := base64.StdEncoding.DecodeString(cfg.HostPrivB64)
	if err != nil || len(hostPrivRaw) != ed25519.PrivateKeySize {
		t.Fatalf("invalid host_priv_b64")
	}
	hostEphRaw, err := base64.StdEncoding.DecodeString(cfg.HostEphPrivB64)
	if err != nil {
		t.Fatalf("invalid host_eph_priv_b64: %v", err)
	}
	hostEphPriv, err := ecdh.X25519().NewPrivateKey(hostEphRaw)
	if err != nil {
		t.Fatalf("parse host_eph_priv: %v", err)
	}

	dialUpstream := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", cfg.UpstreamADBAddr)
	}
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     cfg.Ticket.LeaseID,
			Slot:        cfg.Ticket.Slot,
			Serial:      cfg.Ticket.Serial,
			Fence:       cfg.Ticket.Fence,
			TransportID: cfg.Ticket.TransportID,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   time.Unix(cfg.Ticket.ExpiresAtUnix, 0).UTC(),
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       dialUpstream,
		RevSocketRoot:      cfg.RevSocketRoot,
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatalf("new host bridge: %v", err)
	}
	defer func() { _ = bridge.Close() }()

	hostDialer, err := tunnel.NewBrokerDataDialer(cfg.BrokerURL, shapedHTTPClient(cfg.ProxyAddr))
	if err != nil {
		t.Fatalf("new host dialer: %v", err)
	}

	runtime.GC()
	var msBefore runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	goroutinesBefore := runtime.NumGoroutine()
	var peakHeapInuse atomic.Uint64
	var peakHeapAlloc atomic.Uint64
	peakHeapInuse.Store(msBefore.HeapInuse)
	peakHeapAlloc.Store(msBefore.HeapAlloc)

	memStop := make(chan struct{})
	var memWG sync.WaitGroup
	memWG.Add(1)
	go func() {
		defer memWG.Done()
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		var ms runtime.MemStats
		for {
			select {
			case <-memStop:
				return
			case <-tk.C:
				runtime.ReadMemStats(&ms)
				for {
					cur := peakHeapInuse.Load()
					if ms.HeapInuse <= cur || peakHeapInuse.CompareAndSwap(cur, ms.HeapInuse) {
						break
					}
				}
				for {
					cur := peakHeapAlloc.Load()
					if ms.HeapAlloc <= cur || peakHeapAlloc.CompareAndSwap(cur, ms.HeapAlloc) {
						break
					}
				}
			}
		}
	}()

	// Signal parent that host subprocess booted and is dialing the broker.
	_, _ = fmt.Fprintln(os.Stdout, "HOST_READY")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	ht, err := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
		Ticket:      cfg.Ticket,
		HostPriv:    ed25519.PrivateKey(hostPrivRaw),
		HostEphPriv: hostEphPriv,
		CheckFence: func(lid string, fence uint64) error {
			if lid != cfg.Ticket.LeaseID || fence != cfg.Ticket.Fence {
				return fmt.Errorf("stale fence")
			}
			return nil
		},
	}, tunnel.MuxConfig{
		Mode:            cfg.MuxMode,
		YamuxWindowSize: cfg.YamuxWindow,
		DialData:        hostDialer,
	})
	if err != nil {
		close(memStop)
		memWG.Wait()
		t.Fatalf("DialHostTransport: %v", err)
	}
	hs := tunnel.ServeHostSession(bridge, ht)

	// Wait for parent to close stdin after completing the transfer.
	_, _ = io.Copy(io.Discard, reader)
	_ = hs.Close()
	_ = bridge.Close()

	close(memStop)
	memWG.Wait()

	var msAfter runtime.MemStats
	runtime.ReadMemStats(&msAfter)
	if msAfter.HeapInuse > peakHeapInuse.Load() {
		peakHeapInuse.Store(msAfter.HeapInuse)
	}
	if msAfter.HeapAlloc > peakHeapAlloc.Load() {
		peakHeapAlloc.Store(msAfter.HeapAlloc)
	}
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	maxRSSMiB := float64(ru.Maxrss) / (1024 * 1024)
	if runtime.GOOS == "linux" {
		maxRSSMiB = float64(ru.Maxrss) / 1024
	}
	var allocDelta float64
	if msAfter.TotalAlloc >= msBefore.TotalAlloc {
		allocDelta = float64(msAfter.TotalAlloc-msBefore.TotalAlloc) / (1024 * 1024)
	}
	metrics := hostBenchMetrics{
		MaxRSSMiB:          maxRSSMiB,
		PeakHeapInuseMiB:   float64(peakHeapInuse.Load()) / (1024 * 1024),
		PeakHeapAllocMiB:   float64(peakHeapAlloc.Load()) / (1024 * 1024),
		BeforeHeapAllocMiB: float64(msBefore.HeapAlloc) / (1024 * 1024),
		TotalAllocDeltaMiB: allocDelta,
		GoroutinesBefore:   goroutinesBefore,
		GoroutinesAfter:    runtime.NumGoroutine(),
	}
	rawMetrics, _ := json.Marshal(metrics)
	_, _ = fmt.Fprintf(os.Stdout, "HOST_METRICS:%s\n", rawMetrics)
}

// --- Benchmark measurement runner ---

type benchConfigSpec struct {
	Name        string         `json:"name"`
	Mode        tunnel.MuxMode `json:"mode"`
	YamuxWindow uint32         `json:"yamux_window_bytes,omitempty"`
}

type benchRunResult struct {
	Config                 string    `json:"config"`
	Round                  int       `json:"round"`
	PayloadBytes           int64     `json:"payload_bytes"`
	VerifiedSHA256         string    `json:"verified_sha256"`
	SharedProxyOtherSiteOK bool      `json:"shared_proxy_other_site_ok"`
	BaselineRTTMs          float64   `json:"baseline_rtt_ms"`
	WallSec                float64   `json:"wall_sec"`
	ThroughputMBs          float64   `json:"throughput_mb_s"`  // decimal MB/s (10^6 B/s)
	ThroughputMiBs         float64   `json:"throughput_mib_s"` // binary MiB/s (2^20 B/s)
	HostMaxRSSMiB          float64   `json:"host_max_rss_mib"`
	HostPeakHeapInuseMiB   float64   `json:"host_peak_heap_inuse_mib"`
	HostPeakHeapAllocMiB   float64   `json:"host_peak_heap_alloc_mib"`
	HostBeforeHeapAllocMiB float64   `json:"host_before_heap_alloc_mib"`
	HostTotalAllocDeltaMiB float64   `json:"host_total_alloc_delta_mib"`
	HostGoroutinesBefore   int       `json:"host_goroutines_before"`
	HostGoroutinesAfter    int       `json:"host_goroutines_after"`
	SmallCmdCount          int       `json:"small_cmd_count"`
	SmallCmdFailures       int       `json:"small_cmd_failures"`
	SmallCmdMedianMs       float64   `json:"small_cmd_median_ms"`
	SmallCmdP95Ms          float64   `json:"small_cmd_p95_ms"`
	SmallCmdMaxMs          float64   `json:"small_cmd_max_ms"`
	SmallCmdLatenciesMs    []float64 `json:"-"`
}

func runSingleTransportBench(
	t *testing.T,
	spec benchConfigSpec,
	round int,
	unit []byte,
	payloadBytes int64,
	wantSHA string,
	oneWayPerLeg time.Duration,
	smallCmdPause time.Duration,
) benchRunResult {
	t.Helper()

	sink := startBenchADBSink(t)
	defer sink.ln.Close()
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	brokerSrv := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		brokerSrv.Close()
	}()

	// Mount a real shared-port reverse proxy serving BOTH `/slot/` -> broker
	// (with streaming FlushInterval=-1) AND `/` -> co-hosted site (S3-07).
	targetURL, err := url.Parse(brokerSrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	rp.FlushInterval = -1
	sharedMux := http.NewServeMux()
	sharedMux.Handle("/slot/", rp)
	sharedMux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "other-site-ok")
	})
	sharedProxySrv := httptest.NewServer(sharedMux)
	defer sharedProxySrv.Close()

	// Verify the co-hosted `/` site and `/slot/v1/healthz` coexist on the single shared port.
	otherResp, err := http.Get(sharedProxySrv.URL + "/")
	if err != nil {
		t.Fatalf("shared proxy co-hosted / probe failed: %v", err)
	}
	otherBody, _ := io.ReadAll(otherResp.Body)
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusOK || string(otherBody) != "other-site-ok" {
		t.Fatalf("shared proxy / unexpected response: status=%d body=%q", otherResp.StatusCode, string(otherBody))
	}

	proxyHostPort := strings.TrimPrefix(sharedProxySrv.URL, "http://")

	// Two separate shaped proxies: host <-> shared-port proxy (oneWayPerLeg each way) and
	// caller <-> shared-port proxy (oneWayPerLeg each way) => end-to-end RTT = 4 * oneWayPerLeg.
	// With oneWayPerLeg = 10 ms -> 20 ms one-way -> 40 ms end-to-end RTT!
	hostProxy := startShapedTCPProxy(t, proxyHostPort, oneWayPerLeg)
	callerProxy := startShapedTCPProxy(t, proxyHostPort, oneWayPerLeg)
	defer hostProxy.Close()
	defer callerProxy.Close()

	brokerURL := "ws://" + proxyHostPort + "/slot"
	callerDialer, err := tunnel.NewBrokerDataDialer(brokerURL, shapedHTTPClient(callerProxy.Addr()))
	if err != nil {
		t.Fatal(err)
	}

	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	callerPub, callerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostEphPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	expiresAt := now.Add(15 * time.Minute)
	leaseID := fmt.Sprintf("sl-b-%s-r%d", spec.Name, round)
	tk := &tunnel.Ticket{
		Version:     1,
		LeaseID:     leaseID,
		HostID:      "bench-host",
		Slot:        "BENCH01",
		Serial:      "BENCH01",
		Fence:       uint64(round + 1),
		Executor:    "bench-exec",
		TrustMode:   "isolated_network",
		Principal:   "bench-caller",
		CallerLabel: "bench-caller",
		Capabilities: tunnel.Capabilities{
			Profile:             adbproto.ProfileFull,
			AllowForward:        true,
			AllowReverse:        true,
			AllowChromeDevTools: true,
		},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEphPriv.PublicKey().Bytes(),
		CallerPubKey:  callerPub,
		GrantDigest:   make([]byte, 32),
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: expiresAt.Unix(),
		TransportID:   1,
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Launch isolated host daemon OS process for true per-run Host Daemon RSS & heap (S3-07).
	helperCmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTransportBenchHostHelper$")
	helperEnv := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "DEVICE_SLOT_RUN_BENCH=") {
			continue
		}
		helperEnv = append(helperEnv, kv)
	}
	helperEnv = append(helperEnv, "DEVICE_SLOT_BENCH_HOST_HELPER=1")
	helperCmd.Env = helperEnv

	helperIn, err := helperCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	helperOut, err := helperCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var helperErr bytes.Buffer
	helperCmd.Stderr = &helperErr
	if err := helperCmd.Start(); err != nil {
		t.Fatalf("start host helper subprocess: %v", err)
	}
	helperClosed := false
	closeHelper := func() {
		if !helperClosed {
			helperClosed = true
			_ = helperIn.Close()
		}
	}
	defer func() {
		closeHelper()
		_ = helperCmd.Wait()
	}()

	cfgLine, err := json.Marshal(hostBenchHelperConfig{
		BrokerURL:       brokerURL,
		ProxyAddr:       hostProxy.Addr(),
		UpstreamADBAddr: sink.ln.Addr().String(),
		Ticket:          tk,
		HostPrivB64:     base64.StdEncoding.EncodeToString(hostPriv),
		HostEphPrivB64:  base64.StdEncoding.EncodeToString(hostEphPriv.Bytes()),
		MuxMode:         spec.Mode,
		YamuxWindow:     spec.YamuxWindow,
		RevSocketRoot:   t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgLine = append(cfgLine, '\n')
	if _, err := helperIn.Write(cfgLine); err != nil {
		t.Fatalf("write helper config: %v", err)
	}

	readyCh := make(chan bool, 1)
	metricsCh := make(chan hostBenchMetrics, 1)
	var helperOutLines bytes.Buffer
	go func() {
		sc := bufio.NewScanner(helperOut)
		readySent := false
		for sc.Scan() {
			line := sc.Text()
			helperOutLines.WriteString(line)
			helperOutLines.WriteByte('\n')
			if line == "HOST_READY" && !readySent {
				readySent = true
				readyCh <- true
			} else if strings.HasPrefix(line, "HOST_METRICS:") {
				var m hostBenchMetrics
				if jerr := json.Unmarshal([]byte(strings.TrimPrefix(line, "HOST_METRICS:")), &m); jerr == nil {
					metricsCh <- m
				}
			}
		}
		if !readySent {
			readyCh <- false
		}
		close(metricsCh)
	}()

	if ok := <-readyCh; !ok {
		_ = helperCmd.Wait()
		t.Fatalf("host helper subprocess exited before ready (%s r%d): stdout=%q stderr=%q", spec.Name, round, helperOutLines.String(), helperErr.String())
	}

	ct, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
		Ed25519Priv:     callerPriv,
		ExpectedHostPub: hostPub,
	}, tunnel.MuxConfig{
		Mode:            spec.Mode,
		YamuxWindowSize: spec.YamuxWindow,
		DialData:        callerDialer,
	})
	if err != nil {
		t.Fatalf("DialCallerTransport (%s r%d): %v", spec.Name, round, err)
	}
	remoteSess := tunnel.NewRemoteSession(tk, ct)
	defer func() { _ = remoteSess.Close() }()

	// Measure baseline idle RTT with 3 sequential small shell commands BEFORE bulk transfer.
	var rttSamples []float64
	for i := 0; i < 3; i++ {
		t0 := time.Now()
		st, serr := remoteSess.OpenService(ctx, fmt.Sprintf("shell:echo rtt-%d", i))
		if serr != nil {
			t.Fatalf("baseline rtt OpenService (%s): %v", spec.Name, serr)
		}
		out, rerr := io.ReadAll(st)
		_ = st.Close()
		if rerr != nil || strings.TrimSpace(string(out)) != fmt.Sprintf("rtt-%d", i) {
			t.Fatalf("baseline rtt reply mismatch: out=%q err=%v", string(out), rerr)
		}
		rttSamples = append(rttSamples, float64(time.Since(t0).Microseconds())/1000.0)
	}
	baselineRTT := percentile(rttSamples, 50)

	// Launch 2 concurrent small-command latency probe workers running uniformly
	// across ALL configs while the bulk payload is in flight so even fast
	// ~0.4s conn-per-stream runs gather >= 40 concurrent samples across 7 rounds (S3-07).
	cmdStop := make(chan struct{})
	var (
		cmdWG       sync.WaitGroup
		cmdMu       sync.Mutex
		cmdSeq      atomic.Int64
		cmdLatsMs   []float64
		cmdFailures int
	)
	const probeWorkers = 2
	for w := 0; w < probeWorkers; w++ {
		cmdWG.Add(1)
		go func(workerID int) {
			defer cmdWG.Done()
			// Stagger worker 1 slightly so the two probes interleave across the transfer.
			if workerID > 0 && smallCmdPause > 0 {
				select {
				case <-cmdStop:
					return
				case <-time.After(smallCmdPause / 2):
				}
			}
			for {
				select {
				case <-cmdStop:
					return
				default:
				}
				seq := cmdSeq.Add(1)
				want := fmt.Sprintf("ping-%d", seq)
				t0 := time.Now()
				st, oerr := remoteSess.OpenService(ctx, "shell:echo "+want)
				if oerr != nil {
					select {
					case <-cmdStop:
						return
					default:
					}
					cmdMu.Lock()
					cmdFailures++
					cmdMu.Unlock()
					continue
				}
				got, rerr := io.ReadAll(st)
				_ = st.Close()
				latMs := float64(time.Since(t0).Microseconds()) / 1000.0
				cmdMu.Lock()
				if rerr != nil || strings.TrimSpace(string(got)) != want {
					cmdFailures++
				} else {
					cmdLatsMs = append(cmdLatsMs, latMs)
				}
				cmdMu.Unlock()
				if smallCmdPause > 0 {
					select {
					case <-cmdStop:
						return
					case <-time.After(smallCmdPause):
					}
				}
			}
		}(w)
	}

	// Timed 150 MB streaming abb_exec install payload with SHA-256 verification.
	svc := fmt.Sprintf("abb_exec:package\x00install\x00-r\x00-t\x00-S\x00%d", payloadBytes)
	tStart := time.Now()
	bulkStream, err := remoteSess.OpenService(ctx, svc)
	if err != nil {
		close(cmdStop)
		cmdWG.Wait()
		t.Fatalf("OpenService(%s) failed: %v", svc, err)
	}

	rem := payloadBytes
	for rem > 0 {
		chunk := unit
		if int64(len(chunk)) > rem {
			chunk = unit[:rem]
		}
		if _, werr := bulkStream.Write(chunk); werr != nil {
			_ = bulkStream.Close()
			close(cmdStop)
			cmdWG.Wait()
			t.Fatalf("bulk write (%s r%d, rem=%d): %v", spec.Name, round, rem, werr)
		}
		rem -= int64(len(chunk))
	}
	// Half-close write direction so the fake abb_exec sink flushes its byte-count + SHA-256 verdict.
	if cw, ok := bulkStream.(interface{ CloseWrite() error }); ok {
		if cerr := cw.CloseWrite(); cerr != nil {
			_ = bulkStream.Close()
			close(cmdStop)
			cmdWG.Wait()
			t.Fatalf("bulk CloseWrite (%s r%d): %v", spec.Name, round, cerr)
		}
	}
	replyRaw, rerr := io.ReadAll(bulkStream)
	_ = bulkStream.Close()
	wall := time.Since(tStart)

	close(cmdStop)
	cmdWG.Wait()

	// Shut down remote session and collect isolated host daemon RSS/heap metrics.
	_ = remoteSess.Close()
	closeHelper()
	hostMetrics, okMetrics := <-metricsCh
	if werr := helperCmd.Wait(); werr != nil || !okMetrics {
		t.Fatalf("host helper subprocess failed (%s r%d): err=%v okMetrics=%v stdout=%q stderr=%q",
			spec.Name, round, werr, okMetrics, helperOutLines.String(), helperErr.String())
	}

	if rerr != nil {
		t.Fatalf("bulk read reply (%s r%d): %v", spec.Name, round, rerr)
	}
	wantReply := fmt.Sprintf("Success bytes=%d sha256=%s", payloadBytes, wantSHA)
	gotReply := strings.TrimSpace(string(replyRaw))
	if gotReply != wantReply {
		t.Fatalf("bulk verification mismatch (%s r%d):\n  got:  %q\n  want: %q", spec.Name, round, gotReply, wantReply)
	}

	wallSec := wall.Seconds()
	cmdMu.Lock()
	lats := append([]float64(nil), cmdLatsMs...)
	fails := cmdFailures
	cmdMu.Unlock()

	return benchRunResult{
		Config:                 spec.Name,
		Round:                  round + 1,
		PayloadBytes:           payloadBytes,
		VerifiedSHA256:         wantSHA,
		SharedProxyOtherSiteOK: true,
		BaselineRTTMs:          baselineRTT,
		WallSec:                wallSec,
		ThroughputMBs:          (float64(payloadBytes) / 1e6) / wallSec,
		ThroughputMiBs:         (float64(payloadBytes) / (1024 * 1024)) / wallSec,
		HostMaxRSSMiB:          hostMetrics.MaxRSSMiB,
		HostPeakHeapInuseMiB:   hostMetrics.PeakHeapInuseMiB,
		HostPeakHeapAllocMiB:   hostMetrics.PeakHeapAllocMiB,
		HostBeforeHeapAllocMiB: hostMetrics.BeforeHeapAllocMiB,
		HostTotalAllocDeltaMiB: hostMetrics.TotalAllocDeltaMiB,
		HostGoroutinesBefore:   hostMetrics.GoroutinesBefore,
		HostGoroutinesAfter:    hostMetrics.GoroutinesAfter,
		SmallCmdCount:          len(lats),
		SmallCmdFailures:       fails,
		SmallCmdMedianMs:       percentile(lats, 50),
		SmallCmdP95Ms:          percentile(lats, 95),
		SmallCmdMaxMs:          maxFloat(lats),
		SmallCmdLatenciesMs:    lats,
	}
}

func percentile(vals []float64, pct float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	if len(cp) == 1 {
		return cp[0]
	}
	idx := (pct / 100.0) * float64(len(cp)-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	if lo == hi {
		return cp[lo]
	}
	frac := idx - float64(lo)
	return cp[lo] + frac*(cp[hi]-cp[lo])
}

func minFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func maxFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	m := vals[0]
	for _, v := range vals[1:] {
		if v > m {
			m = v
		}
	}
	return m
}

// TestTransportBenchmarkSmoke always runs inside `go test -race ./...` to prove
// the 40 ms pipelined shaper, fake abb_exec SHA-256 sink, and concurrent small
// command harness stay functional on both multiplexers without taking minutes.
func TestTransportBenchmarkSmoke(t *testing.T) {
	const smokeBytes int64 = 2 * 1024 * 1024 // 2 MiB
	unit := buildAPKEntropyUnit(512 * 1024)
	wantSHA := expectedPayloadSHA256(unit, smokeBytes)

	configs := []benchConfigSpec{
		{Name: "yamux-4m", Mode: tunnel.MuxYamux, YamuxWindow: 4 * 1024 * 1024},
		{Name: "conn-per-stream", Mode: tunnel.MuxConnPerStream},
	}
	for _, spec := range configs {
		t.Run(spec.Name, func(t *testing.T) {
			res := runSingleTransportBench(t, spec, 0, unit, smokeBytes, wantSHA, 10*time.Millisecond, 25*time.Millisecond)
			if res.BaselineRTTMs < 30.0 {
				t.Fatalf("shaped 40ms RTT shaper did not apply expected propagation delay: baseline RTT = %.2f ms", res.BaselineRTTMs)
			}
			if !res.SharedProxyOtherSiteOK {
				t.Fatalf("shared reverse proxy co-hosted site check failed")
			}
			if res.HostMaxRSSMiB <= 0 {
				t.Fatalf("isolated host daemon MaxRSS must be > 0, got %.2f MiB", res.HostMaxRSSMiB)
			}
			if res.SmallCmdFailures != 0 {
				t.Fatalf("concurrent small-command failures = %d (want 0)", res.SmallCmdFailures)
			}
			if res.VerifiedSHA256 != wantSHA {
				t.Fatalf("sha256 mismatch: got %s want %s", res.VerifiedSHA256, wantSHA)
			}
			t.Logf("%s: %.2f MB/s (wall=%.3fs, baseline_rtt=%.1fms, small_cmds=%d, p50=%.1fms, host_rss=%.2fMiB, host_heap_peak=%.2fMiB, g=%d->%d)",
				spec.Name, res.ThroughputMBs, res.WallSec, res.BaselineRTTMs, res.SmallCmdCount, res.SmallCmdMedianMs,
				res.HostMaxRSSMiB, res.HostPeakHeapAllocMiB, res.HostGoroutinesBefore, res.HostGoroutinesAfter)
		})
	}
}

// TestTransportBenchmarkTierA executes the full spec §7 / Goal 04 Tier A
// benchmark: 150,000,000-byte APK-entropy payload through fake abb_exec over the
// real E2EE WebSocket tunnel + routing-only broker at a shaped 40 ms RTT,
// 7 interleaved rounds comparing yamux across windows (256 KiB, 1 MiB, 4 MiB,
// 8 MiB) against conn-per-stream, with byte count and SHA-256 verified on every run.
//
// Invoke directly via:
//
//	DEVICE_SLOT_RUN_BENCH=1 go test -v -timeout 15m -run TestTransportBenchmarkTierA ./internal/tunnel
func TestTransportBenchmarkTierA(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_BENCH=1 to execute the full 7x150MB 40ms Tier A transport benchmark")
	}

	const (
		payloadBytes int64 = 150_000_000
		rounds       int   = 7
	)
	unit := buildAPKEntropyUnit(1024 * 1024)
	wantSHA := expectedPayloadSHA256(unit, payloadBytes)

	configs := []benchConfigSpec{
		{Name: "yamux-256k", Mode: tunnel.MuxYamux, YamuxWindow: 256 * 1024},
		{Name: "yamux-1m", Mode: tunnel.MuxYamux, YamuxWindow: 1 * 1024 * 1024},
		{Name: "yamux-4m", Mode: tunnel.MuxYamux, YamuxWindow: 4 * 1024 * 1024},
		{Name: "yamux-8m", Mode: tunnel.MuxYamux, YamuxWindow: 8 * 1024 * 1024},
		{Name: "conn-per-stream", Mode: tunnel.MuxConnPerStream},
	}

	var allRuns []benchRunResult
	byConfig := map[string][]benchRunResult{}

	// 7 interleaved rounds, rotating start offset each round so warmup/drift/GC
	// favor no single configuration (benchmark-checklist Q5).
	for r := 0; r < rounds; r++ {
		for i := 0; i < len(configs); i++ {
			spec := configs[(r+i)%len(configs)]
			res := runSingleTransportBench(t, spec, r, unit, payloadBytes, wantSHA, 10*time.Millisecond, 25*time.Millisecond)
			if res.SmallCmdFailures != 0 {
				t.Fatalf("%s round %d had %d concurrent small-command failures", spec.Name, r+1, res.SmallCmdFailures)
			}
			allRuns = append(allRuns, res)
			byConfig[spec.Name] = append(byConfig[spec.Name], res)
			t.Logf("[round %d/%d] %-16s wall=%.3fs throughput=%.2f MB/s (%.2f MiB/s) baseline_rtt=%.1fms host_rss=%.1fMiB host_heap=%.1fMiB cmds=%d p50=%.1fms p95=%.1fms max=%.1fms",
				r+1, rounds, spec.Name, res.WallSec, res.ThroughputMBs, res.ThroughputMiBs,
				res.BaselineRTTMs, res.HostMaxRSSMiB, res.HostPeakHeapInuseMiB,
				res.SmallCmdCount, res.SmallCmdMedianMs, res.SmallCmdP95Ms, res.SmallCmdMaxMs)
		}
	}

	type configSummary struct {
		Config                 string  `json:"config"`
		Mode                   string  `json:"mode"`
		YamuxWindowBytes       uint32  `json:"yamux_window_bytes,omitempty"`
		Runs                   int     `json:"runs"`
		Failures               int     `json:"failures"`
		BaselineRTTMedMs       float64 `json:"baseline_rtt_median_ms"`
		ThroughputMedMBs       float64 `json:"throughput_median_mb_s"`
		ThroughputMinMBs       float64 `json:"throughput_min_mb_s"`
		ThroughputMaxMBs       float64 `json:"throughput_max_mb_s"`
		ThroughputMedMiBs      float64 `json:"throughput_median_mib_s"`
		WallMedSec             float64 `json:"wall_median_sec"`
		WallMinSec             float64 `json:"wall_min_sec"`
		WallMaxSec             float64 `json:"wall_max_sec"`
		HostMaxRSSMedMiB       float64 `json:"host_max_rss_median_mib"`
		HostMaxRSSMinMiB       float64 `json:"host_max_rss_min_mib"`
		HostMaxRSSMaxMiB       float64 `json:"host_max_rss_max_mib"`
		HostPeakHeapInuseMedMB float64 `json:"host_peak_heap_inuse_median_mib"`
		HostPeakHeapInuseMaxMB float64 `json:"host_peak_heap_inuse_max_mib"`
		HostPeakHeapAllocMedMB float64 `json:"host_peak_heap_alloc_median_mib"`
		HostAllocDeltaMedMiB   float64 `json:"host_alloc_delta_median_mib"`
		SmallCmdSamples        int     `json:"small_cmd_total_samples"`
		SmallCmdP50Ms          float64 `json:"small_cmd_p50_ms"`
		SmallCmdP95Ms          float64 `json:"small_cmd_p95_ms"`
		SmallCmdMaxMs          float64 `json:"small_cmd_max_ms"`
	}

	summaries := make([]configSummary, 0, len(configs))
	for _, spec := range configs {
		runs := byConfig[spec.Name]
		var tMBs, tMiBs, walls, rtts, hostRSS, hostHeapInuse, hostHeapAlloc, hostAllocs, allCmdLats []float64
		fails := 0
		for _, r := range runs {
			tMBs = append(tMBs, r.ThroughputMBs)
			tMiBs = append(tMiBs, r.ThroughputMiBs)
			walls = append(walls, r.WallSec)
			rtts = append(rtts, r.BaselineRTTMs)
			hostRSS = append(hostRSS, r.HostMaxRSSMiB)
			hostHeapInuse = append(hostHeapInuse, r.HostPeakHeapInuseMiB)
			hostHeapAlloc = append(hostHeapAlloc, r.HostPeakHeapAllocMiB)
			hostAllocs = append(hostAllocs, r.HostTotalAllocDeltaMiB)
			allCmdLats = append(allCmdLats, r.SmallCmdLatenciesMs...)
			fails += r.SmallCmdFailures
		}
		summaries = append(summaries, configSummary{
			Config:                 spec.Name,
			Mode:                   string(spec.Mode),
			YamuxWindowBytes:       spec.YamuxWindow,
			Runs:                   len(runs),
			Failures:               fails,
			BaselineRTTMedMs:       percentile(rtts, 50),
			ThroughputMedMBs:       percentile(tMBs, 50),
			ThroughputMinMBs:       minFloat(tMBs),
			ThroughputMaxMBs:       maxFloat(tMBs),
			ThroughputMedMiBs:      percentile(tMiBs, 50),
			WallMedSec:             percentile(walls, 50),
			WallMinSec:             minFloat(walls),
			WallMaxSec:             maxFloat(walls),
			HostMaxRSSMedMiB:       percentile(hostRSS, 50),
			HostMaxRSSMinMiB:       minFloat(hostRSS),
			HostMaxRSSMaxMiB:       maxFloat(hostRSS),
			HostPeakHeapInuseMedMB: percentile(hostHeapInuse, 50),
			HostPeakHeapInuseMaxMB: maxFloat(hostHeapInuse),
			HostPeakHeapAllocMedMB: percentile(hostHeapAlloc, 50),
			HostAllocDeltaMedMiB:   percentile(hostAllocs, 50),
			SmallCmdSamples:        len(allCmdLats),
			SmallCmdP50Ms:          percentile(allCmdLats, 50),
			SmallCmdP95Ms:          percentile(allCmdLats, 95),
			SmallCmdMaxMs:          maxFloat(allCmdLats),
		})
	}

	report := struct {
		GoVersion    string           `json:"go_version"`
		GOOS         string           `json:"goos"`
		GOARCH       string           `json:"goarch"`
		NumCPU       int              `json:"num_cpu"`
		Topology     string           `json:"topology"`
		PayloadBytes int64            `json:"payload_bytes"`
		PayloadSHA   string           `json:"payload_sha256"`
		ShapedRTTMs  int              `json:"shaped_rtt_ms"`
		Rounds       int              `json:"rounds"`
		Summaries    []configSummary  `json:"summaries"`
		Runs         []benchRunResult `json:"runs"`
	}{
		GoVersion:    runtime.Version(),
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		NumCPU:       runtime.NumCPU(),
		Topology:     "cleartext HTTP/WS through shared-port httputil.ReverseProxy (FlushInterval=-1, co-hosted / + /slot/) over shaped 40ms loopback link with isolated host daemon OS process per run",
		PayloadBytes: payloadBytes,
		PayloadSHA:   wantSHA,
		ShapedRTTMs:  40,
		Rounds:       rounds,
		Summaries:    summaries,
		Runs:         allRuns,
	}

	var outBuf bytes.Buffer
	enc := json.NewEncoder(&outBuf)
	enc.SetIndent("", "  ")
	_ = enc.Encode(report)
	if outPath := os.Getenv("DEVICE_SLOT_BENCH_OUT"); outPath != "" {
		if err := os.WriteFile(outPath, outBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write DEVICE_SLOT_BENCH_OUT %s: %v", outPath, err)
		}
	}
	t.Logf("\n=== TIER A SUMMARY (150,000,000 bytes, SHA-256=%s, 40ms shaped RTT, %d interleaved rounds, isolated host daemon process) ===\n%s",
		wantSHA, rounds, outBuf.String())
}
