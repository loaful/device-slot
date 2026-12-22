package screen

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
)

// probeUpstream wraps the fake upstream ADB dialer to (a) delay the bind of
// localabstract:scrcpy_<scid> until bindDelay after the wrapper shell launch,
// answering earlier attempts with FAIL like a real adbd, and (b) count the
// Write calls made on each sync: connection.
type probeUpstream struct {
	inner     adbbridge.UpstreamDialer
	bindDelay time.Duration

	mu          sync.Mutex
	launchAt    time.Time
	connectAt   time.Time
	attempts    int
	syncCounter []*atomic.Int64 // per sync: connection, Write calls after the service request
}

func (p *probeUpstream) dialer() adbbridge.UpstreamDialer {
	return func(ctx context.Context) (net.Conn, error) {
		c, err := p.inner(ctx)
		if err != nil {
			return nil, err
		}
		return &probeConn{Conn: c, p: p}, nil
	}
}

func (p *probeUpstream) syncWriteCounts() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, len(p.syncCounter))
	for i, c := range p.syncCounter {
		out[i] = int(c.Load())
	}
	return out
}

type probeConn struct {
	net.Conn
	p *probeUpstream

	reqBuf    []byte
	routed    bool
	syncCount *atomic.Int64
	fail      []byte
	failMode  bool
}

func (c *probeConn) Write(b []byte) (int, error) {
	if c.syncCount != nil {
		c.syncCount.Add(1)
		return c.Conn.Write(b)
	}
	if c.routed {
		return c.Conn.Write(b)
	}
	c.reqBuf = append(c.reqBuf, b...)
	switch {
	case bytes.Contains(c.reqBuf, []byte("localabstract:scrcpy_")):
		c.routed = true
		c.p.mu.Lock()
		c.p.attempts++
		bound := !c.p.launchAt.IsZero() && time.Since(c.p.launchAt) >= c.p.bindDelay
		if bound && c.p.connectAt.IsZero() {
			c.p.connectAt = time.Now()
		}
		c.p.mu.Unlock()
		if !bound {
			c.failMode = true
			c.fail = []byte("FAIL0004nope")
			return len(b), nil
		}
	case bytes.Contains(c.reqBuf, []byte("com.genymobile.scrcpy.Server")):
		c.routed = true
		c.p.mu.Lock()
		if c.p.launchAt.IsZero() {
			c.p.launchAt = time.Now()
		}
		c.p.mu.Unlock()
	case bytes.Contains(c.reqBuf, []byte("sync:")):
		c.routed = true
		n, err := c.Conn.Write(b)
		ctr := &atomic.Int64{}
		c.p.mu.Lock()
		c.p.syncCounter = append(c.p.syncCounter, ctr)
		c.p.mu.Unlock()
		c.syncCount = ctr
		return n, err
	case bytes.Contains(c.reqBuf, []byte("shell:")):
		c.routed = true
	}
	return c.Conn.Write(b)
}

func (c *probeConn) Read(b []byte) (int, error) {
	if c.failMode {
		if len(c.fail) == 0 {
			return 0, io.EOF
		}
		n := copy(b, c.fail)
		c.fail = c.fail[n:]
		return n, nil
	}
	return c.Conn.Read(b)
}

func newProbeBridge(t *testing.T, serial string, bindDelay time.Duration) (*fakeUpstreamADB, *probeUpstream, *adbbridge.HostBridge) {
	t.Helper()
	fake := startFakeUpstreamADB(t, serial)
	probe := &probeUpstream{inner: fake.dialer(), bindDelay: bindDelay}
	b, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     "sl-startup1",
			Slot:        serial,
			Serial:      serial,
			Fence:       1,
			Profile:     adbproto.FullPolicy().Profile,
			TransportID: 1,
		},
		Policy:             adbproto.FullPolicy(),
		DialUpstream:       probe.dialer(),
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return fake, probe, b
}

// TestScrcpyDialConnectsPromptlyAfterLateBind pins the startup latency
// promise of dialScrcpyWithRetry: once scrcpy-server binds its socket, socket
// #1 connects within ~one capped backoff interval. bindDelay 110 ms falls
// right after a retry slot of the old 15/30/60/120 ms schedule (which then
// idled ~115 ms after the bind); the 5..50 ms schedule must stay under 60 ms.
func TestScrcpyDialConnectsPromptlyAfterLateBind(t *testing.T) {
	const bindDelay = 110 * time.Millisecond
	_, probe, bridge := newProbeBridge(t, "emulator-5554", bindDelay)
	sess, err := StartSession(context.Background(), SessionConfig{
		Bridge:   bridge,
		StateDir: t.TempDir(),
		Rights:   RightsInteract,
	})
	if err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer sess.Close()

	probe.mu.Lock()
	launch, connect, attempts := probe.launchAt, probe.connectAt, probe.attempts
	probe.mu.Unlock()
	if launch.IsZero() || connect.IsZero() {
		t.Fatalf("probe did not observe launch (%v) and connect (%v)", launch, connect)
	}
	idle := connect.Sub(launch) - bindDelay
	t.Logf("bind at +%v, connected at +%v (idle after bind %v, %d attempts)", bindDelay, connect.Sub(launch), idle, attempts)
	if idle > 60*time.Millisecond {
		t.Fatalf("socket #1 connected %v after scrcpy-server bound; want <= 60ms", idle)
	}
	if attempts > 30 {
		t.Fatalf("%d socket #1 attempts in %v; retry rate must stay bounded", attempts, bindDelay)
	}
}

// TestPushJarSyncFramingAndReadBack checks the push still lands the exact
// pinned jar, the read-back still rejects corruption, and SEND uses one
// Write per sync packet (13 for the 12-chunk jar, plus QUIT) instead of
// splitting every header from its payload (28).
func TestPushJarSyncFramingAndReadBack(t *testing.T) {
	jar, err := VerifyEmbeddedJar()
	if err != nil {
		t.Fatal(err)
	}
	fake, probe, bridge := newProbeBridge(t, "emulator-5554", 0)
	jarPath := JarPathFor(1, "0badc0de")
	if mutated, err := pushAndVerifyJar(context.Background(), bridge, jarPath, jar); err != nil || !mutated {
		t.Fatalf("pushAndVerifyJar = (%v, %v), want (true, nil)", mutated, err)
	}
	fake.mu.Lock()
	stored := fake.files[jarPath]
	fake.mu.Unlock()
	if !bytes.Equal(stored, jar) {
		t.Fatalf("device copy differs from embedded jar (%d vs %d bytes)", len(stored), len(jar))
	}
	counts := probe.syncWriteCounts()
	if len(counts) != 2 {
		t.Fatalf("want 2 sync: connections (SEND, RECV), got %d", len(counts))
	}
	chunks := (len(jar) + syncChunkSize - 1) / syncChunkSize
	if want := 1 + chunks + 1; counts[0] > want {
		t.Fatalf("SEND made %d writes; want <= %d (SEND+spec, %d DATA packets with DONE folded into the last, QUIT)", counts[0], want, chunks)
	}

	fake.mu.Lock()
	fake.corruptReadBack = true
	fake.mu.Unlock()
	mutated, err := pushAndVerifyJar(context.Background(), bridge, JarPathFor(1, "0badc0df"), jar)
	if !mutated || err == nil || !bytes.Contains([]byte(err.Error()), []byte("read-back verification failed")) {
		t.Fatalf("corrupted read-back must report mutated=true and fail verification, got (%v, %v)", mutated, err)
	}
}

// TestStartupBenchAB is the opt-in timing harness (DEVICE_SLOT_RUN_BENCH=1).
// It reports median/min/max of pushAndVerifyJar and StartSession against the
// loopback fake ADB server, plus heap bytes allocated per push.
func TestStartupBenchAB(t *testing.T) {
	if os.Getenv("DEVICE_SLOT_RUN_BENCH") != "1" {
		t.Skip("set DEVICE_SLOT_RUN_BENCH=1 to run startup timing harness")
	}
	jar, err := VerifyEmbeddedJar()
	if err != nil {
		t.Fatal(err)
	}
	const runs = 40
	_, _, bridge := newProbeBridge(t, "emulator-5554", 0)

	var pushD []time.Duration
	var allocs []uint64
	for i := range runs {
		var ms0, ms1 runtime.MemStats
		runtime.ReadMemStats(&ms0)
		start := time.Now()
		if _, err := pushAndVerifyJar(context.Background(), bridge, JarPathFor(1, fmt.Sprintf("%08x", i+1)), jar); err != nil {
			t.Fatal(err)
		}
		pushD = append(pushD, time.Since(start))
		runtime.ReadMemStats(&ms1)
		allocs = append(allocs, ms1.TotalAlloc-ms0.TotalAlloc)
	}

	var startD []time.Duration
	for range runs / 4 {
		_, _, sb := newProbeBridge(t, "emulator-5556", 0)
		start := time.Now()
		sess, err := StartSession(context.Background(), SessionConfig{Bridge: sb, StateDir: t.TempDir(), Rights: RightsInteract})
		if err != nil {
			t.Fatal(err)
		}
		startD = append(startD, time.Since(start))
		_ = sess.Close()
	}
	t.Logf("pushAndVerifyJar: %s; heap/push median %d KiB", summarize(pushD), medianU64(allocs)/1024)
	t.Logf("StartSession:     %s", summarize(startD))
}

func summarize(d []time.Duration) string {
	s := slices.Clone(d)
	slices.Sort(s)
	return fmt.Sprintf("n=%d median=%v min=%v max=%v", len(s), s[len(s)/2], s[0], s[len(s)-1])
}

func medianU64(v []uint64) uint64 {
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}
