package provider_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbadapter"
	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/proc"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/slot"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Hermetic test helpers ---

type fakeClock struct {
	mu  sync.Mutex
	cur time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{cur: time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cur
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.cur = c.cur.Add(d)
	c.mu.Unlock()
}

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type fakeADBUpstream struct {
	ln              net.Listener
	mu              sync.Mutex
	reverses        map[string]string // "tcp:<port>" -> dest
	onReverseKill   func()
	failReverseKill atomic.Bool
	devtoolsHits    atomic.Int64
}

func startFakeADBUpstream(t *testing.T) *fakeADBUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake adb: %v", err)
	}
	srv := &fakeADBUpstream{
		ln:       ln,
		reverses: map[string]string{},
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.handleConn(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return srv
}

func (f *fakeADBUpstream) Dialer() adbbridge.UpstreamDialer {
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", f.ln.Addr().String())
	}
}

func (f *fakeADBUpstream) ClearReverses() {
	f.mu.Lock()
	f.reverses = map[string]string{}
	f.mu.Unlock()
}

func (f *fakeADBUpstream) handleConn(c net.Conn) {
	defer c.Close()
	selected := ""
	for {
		req, err := adbproto.ReadMessage(c)
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(req, "host:tport:serial:"):
			selected = strings.TrimPrefix(req, "host:tport:serial:")
			_ = adbproto.WriteOKAYTransport(c, 1)
		case strings.HasPrefix(req, "host:transport:"):
			selected = strings.TrimPrefix(req, "host:transport:")
			_ = adbproto.WriteOKAY(c)
		case req == "host:features" || strings.HasPrefix(req, "host-serial:") && strings.HasSuffix(req, ":features"):
			_ = adbproto.WriteOKAYData(c, "shell_v2,cmd,stat_v2,abb_exec")
			return
		case strings.HasPrefix(req, "shell:echo "):
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, strings.TrimPrefix(req, "shell:echo ")+"\n")
			return
		case req == "shell:cat":
			// Long-lived stream: echoes every byte until the peer closes, so a
			// test can keep one stream open across another lease's teardown.
			_ = adbproto.WriteOKAY(c)
			_, _ = io.Copy(c, c)
			return
		case req == "localabstract:chrome_devtools_remote" || strings.HasPrefix(req, "localabstract:webview_devtools_remote_"):
			f.devtoolsHits.Add(1)
			_ = adbproto.WriteOKAY(c)
			_, _ = io.WriteString(c, "devtools-ok")
			return
		case strings.HasPrefix(req, "reverse:forward:norebind:"):
			spec := strings.TrimPrefix(req, "reverse:forward:norebind:")
			remote, local, ok := strings.Cut(spec, ";")
			if !ok {
				_ = adbproto.WriteFAIL(c, "bad reverse spec")
				return
			}
			f.mu.Lock()
			f.reverses[remote] = local
			f.mu.Unlock()
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteOKAY(c)
			return
		case strings.HasPrefix(req, "reverse:killforward:"):
			remote := strings.TrimPrefix(req, "reverse:killforward:")
			f.mu.Lock()
			hook := f.onReverseKill
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			if f.failReverseKill.Load() {
				_ = adbproto.WriteFAIL(c, "simulated reverse kill failure")
				return
			}
			f.mu.Lock()
			delete(f.reverses, remote)
			f.mu.Unlock()
			_ = adbproto.WriteOKAY(c)
			_ = adbproto.WriteOKAY(c)
			return
		case req == "reverse:list-forward":
			f.mu.Lock()
			lines := make([]string, 0, len(f.reverses))
			for remote, local := range f.reverses {
				lines = append(lines, fmt.Sprintf("%s %s %s", selected, remote, local))
			}
			f.mu.Unlock()
			sort.Strings(lines)
			_ = adbproto.WriteOKAY(c)
			body := ""
			if len(lines) > 0 {
				body = strings.Join(lines, "\n") + "\n"
			}
			_ = adbproto.WriteMessage(c, body)
			return
		default:
			_ = adbproto.WriteFAIL(c, "unsupported fake adb service: "+req)
			return
		}
	}
}

func runShellEcho(ctx context.Context, sess adbbridge.LeaseSession, text string) (string, error) {
	st, err := sess.OpenService(ctx, "shell:echo "+text)
	if err != nil {
		return "", err
	}
	defer st.Close()
	raw, err := io.ReadAll(st)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func provenReport(executor string, trust isolation.TrustLevel) *isolation.ProbeReport {
	return &isolation.ProbeReport{
		Executor:                executor,
		TestedAt:                "2026-12-06T12:00:00Z",
		TestedBy:                "owner-alice",
		InboundSocketIsolated:   true,
		InboundLoopbackIsolated: trust == isolation.TrustIsolatedNetwork,
		OutboundReverseIsolated: trust == isolation.TrustIsolatedNetwork,
	}
}

func validSharedUIDAck(executor string, slots []string) *provider.SharedUIDAcknowledgement {
	return &provider.SharedUIDAcknowledgement{
		AcknowledgedBy: "owner-alice",
		AcknowledgedAt: "2026-12-06T12:00:00Z",
		Executor:       executor,
		Slots:          append([]string(nil), slots...),
		Audience:       isolation.SharedUIDAudience(executor),
		Statement:      "I understand every same-UID user on this executor shares the leased device socket.",
	}
}

type testRig struct {
	clock     *fakeClock
	adb       *fakeADBUpstream
	brokerSrv *broker.Server
	httpSrv   *httptest.Server
	brokerURL string
	daemon    *provider.Daemon
	stateDir  string
	alicePub  ed25519.PublicKey
	alicePriv ed25519.PrivateKey
	bobPub    ed25519.PublicKey
	bobPriv   ed25519.PrivateKey
}

func newTestRig(t *testing.T, slots []provider.HostSlot) *testRig {
	t.Helper()
	clock := newFakeClock()
	fakeADB := startFakeADBUpstream(t)

	bs, err := broker.NewServer(broker.Config{
		PathPrefix: "/slot",
		Now:        clock.Now,
	})
	if err != nil {
		t.Fatalf("broker.New: %v", err)
	}
	mux := http.NewServeMux()
	mux.Handle("/slot/", bs.Handler())
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "other-site")
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})

	stateDir := shortTempDir(t, "ds-host-")
	d, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:           stateDir,
		HostID:             "mac-mini-01",
		BrokerURL:          ts.URL + "/slot",
		DialUpstream:       fakeADB.Dialer(),
		Slots:              slots,
		Now:                clock.Now,
		DisableExpiryTimer: true,
		ReconnectBackoff:   25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}

	alicePub, alicePriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	bobPub, bobPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Store().EnrollPrincipal("alice", alicePub, "owner-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Store().EnrollPrincipal("bob", bobPub, "owner-alice"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := d.Start(ctx); err != nil {
		t.Fatalf("daemon.Start: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	waitCtx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := d.WaitBrokerConnected(waitCtx); err != nil {
		t.Fatalf("WaitBrokerConnected: %v", err)
	}

	return &testRig{
		clock:     clock,
		adb:       fakeADB,
		brokerSrv: bs,
		httpSrv:   ts,
		brokerURL: ts.URL + "/slot",
		daemon:    d,
		stateDir:  stateDir,
		alicePub:  alicePub,
		alicePriv: alicePriv,
		bobPub:    bobPub,
		bobPriv:   bobPriv,
	}
}

func (r *testRig) dialEnrolled(t *testing.T, principal string, priv ed25519.PrivateKey) *provider.RemoteClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       r.brokerURL,
		Principal:       principal,
		PrivKey:         priv,
		ExpectedHostPub: r.daemon.HostPubKey(),
		Now:             r.clock.Now,
	})
	if err != nil {
		t.Fatalf("DialRemoteClient(%s): %v", principal, err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return rc
}

// --- DONE WHEN (b): Remote takeover, barrier, cleanup_pending, weaker executor ---

func TestRemoteTakeoverBarrierAndWeakerExecutor(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
	})

	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-distinct",
		Trust:           isolation.TrustDistinctUID,
		IsolationReport: provenReport("exec-distinct", isolation.TrustDistinctUID),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "exec-shared",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"SER1"},
		MaxTTLSec:    600,
		SharedUIDAck: validSharedUIDAck("exec-shared", []string{"SER1"}),
	}); err != nil {
		t.Fatal(err)
	}

	alice := rig.dialEnrolled(t, "alice", rig.alicePriv)
	bob := rig.dialEnrolled(t, "bob", rig.bobPriv)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Alice acquires SER1 on isolated_network (full, forward+reverse enabled).
	g1, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:     "SER1",
		Executor: "exec-iso",
		Profile:  adbproto.ProfileFull,
		TTLSec:   600,
	})
	if err != nil {
		t.Fatalf("alice acquire: %v", err)
	}
	if !g1.Ticket.Capabilities.AllowForward || !g1.Ticket.Capabilities.AllowReverse {
		t.Fatalf("expected isolated_network full caps with forward+reverse, got %+v", g1.Ticket.Capabilities)
	}
	sess1, err := alice.ConnectTunnel(ctx, g1.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect sess1: %v", err)
	}
	defer sess1.Close()

	if out, err := runShellEcho(ctx, sess1, "gen1"); err != nil || out != "gen1" {
		t.Fatalf("sess1 echo failed: out=%q err=%v", out, err)
	}

	// 2. Bob attempts remote takeover naming Alice's exact (leaseID, fence):
	//    MUST return held_by_other (exit 5) AND leave Alice's incumbent usable.
	if _, err := bob.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-iso",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: g1.Ticket.LeaseID,
		ReplaceFence:   g1.Ticket.Fence,
		TTLSec:         600,
	}); envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("bob takeover expected held_by_other, got %v", err)
	}
	if out, err := runShellEcho(ctx, sess1, "still-alice"); err != nil || out != "still-alice" {
		t.Fatalf("incumbent damaged by bob takeover: out=%q err=%v", out, err)
	}

	// 3. Alice attempts takeover with stale generation -> superseded, incumbent usable.
	if _, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-iso",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: g1.Ticket.LeaseID,
		ReplaceFence:   g1.Ticket.Fence + 99,
		TTLSec:         600,
	}); envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("stale takeover expected superseded, got %v", err)
	}
	if out, err := runShellEcho(ctx, sess1, "still-alice-2"); err != nil || out != "still-alice-2" {
		t.Fatalf("incumbent damaged by stale takeover: out=%q err=%v", out, err)
	}

	// 4. Alice attempts takeover onto weaker distinct_uid requesting H5 or onto shared_uid:
	//    MUST fail with capability_not_trusted AND leave incumbent usable.
	if _, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-distinct",
		Profile:        adbproto.ProfileH5,
		ReplaceLeaseID: g1.Ticket.LeaseID,
		ReplaceFence:   g1.Ticket.Fence,
		TTLSec:         600,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("takeover distinct_uid+h5 expected capability_not_trusted, got %v", err)
	}
	if _, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-shared",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: g1.Ticket.LeaseID,
		ReplaceFence:   g1.Ticket.Fence,
		TTLSec:         300,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("takeover onto shared_uid expected capability_not_trusted, got %v", err)
	}

	// 5. Concurrent same-principal takeover race onto weaker distinct_uid (full):
	//    Exactly 1 succeeds, the other gets superseded; winner strictly downgrades
	//    capabilities (AllowForward=false, AllowReverse=false) and never inherits
	//    isolated_network rights from incumbent.
	alice2 := rig.dialEnrolled(t, "alice", rig.alicePriv)
	type toRes struct {
		resp *provider.LeaseGrantResponse
		err  error
	}
	resCh := make(chan toRes, 2)
	for _, cl := range []*provider.RemoteClient{alice, alice2} {
		cl := cl
		go func() {
			resp, err := cl.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
				Slot:           "SER1",
				Executor:       "exec-distinct",
				Profile:        adbproto.ProfileFull,
				ReplaceLeaseID: g1.Ticket.LeaseID,
				ReplaceFence:   g1.Ticket.Fence,
				TTLSec:         600,
			})
			resCh <- toRes{resp: resp, err: err}
		}()
	}
	r1, r2 := <-resCh, <-resCh
	var winner *provider.LeaseGrantResponse
	var loserErr error
	switch {
	case r1.err == nil && r2.err != nil:
		winner, loserErr = r1.resp, r2.err
	case r2.err == nil && r1.err != nil:
		winner, loserErr = r2.resp, r1.err
	default:
		t.Fatalf("concurrent takeover must produce 1 winner and 1 loser; got r1=%v r2=%v", r1.err, r2.err)
	}
	if envelope.As(loserErr).Code != envelope.CodeSuperseded {
		t.Fatalf("concurrent takeover loser expected superseded, got %v", loserErr)
	}
	if winner.Ticket.Fence <= g1.Ticket.Fence {
		t.Fatalf("takeover fence must strictly increase: old=%d new=%d", g1.Ticket.Fence, winner.Ticket.Fence)
	}
	if winner.Ticket.Capabilities.AllowForward || winner.Ticket.Capabilities.AllowReverse {
		t.Fatalf("takeover onto weaker distinct_uid raised/inherited rights: %+v", winner.Ticket.Capabilities)
	}

	// Old session MUST be severed immediately and deliver zero further bytes.
	if out, err := runShellEcho(ctx, sess1, "zombie"); err == nil || out != "" {
		t.Fatalf("revoked sess1 still delivered bytes: out=%q err=%v", out, err)
	}

	// New session works for shell, refuses reverse.
	sess2, err := alice.ConnectTunnel(ctx, winner.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect sess2: %v", err)
	}
	defer sess2.Close()
	if out, err := runShellEcho(ctx, sess2, "gen2"); err != nil || out != "gen2" {
		t.Fatalf("sess2 echo failed: out=%q err=%v", out, err)
	}
	if err := sess2.OpenReverse(ctx, 8081, func(c io.ReadWriteCloser) { _ = c.Close() }); err == nil {
		t.Fatalf("expected distinct_uid session to refuse OpenReverse")
	}

	// Late release of old generation MUST be ignored without disturbing gen2.
	relOld, err := alice.Release(ctx, rig.daemon.HostID(), "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence)
	if err != nil || !relOld.Ignored || relOld.Released {
		t.Fatalf("late old release expected ignored=true, got %+v err=%v", relOld, err)
	}
	if out, err := runShellEcho(ctx, sess2, "gen2-intact"); err != nil || out != "gen2-intact" {
		t.Fatalf("late old release disturbed gen2: out=%q err=%v", out, err)
	}

	// 6. Takeover when incumbent reverse cleanup cannot be confirmed MUST park
	//    cleanup_pending and issue NO new ticket.
	g3, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-iso",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: winner.Ticket.LeaseID,
		ReplaceFence:   winner.Ticket.Fence,
		TTLSec:         600,
	})
	if err != nil {
		t.Fatalf("takeover back to exec-iso: %v", err)
	}
	sess3, err := alice.ConnectTunnel(ctx, g3.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect sess3: %v", err)
	}
	defer sess3.Close()
	if err := sess3.OpenReverse(ctx, 8082, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
		t.Fatalf("sess3 OpenReverse: %v", err)
	}

	// Simulate unconfirmable reverse cleanup on device.
	rig.adb.failReverseKill.Store(true)
	g4, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-iso",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: g3.Ticket.LeaseID,
		ReplaceFence:   g3.Ticket.Fence,
		TTLSec:         600,
	})
	if envelope.As(err).Code != envelope.CodeCleanupPending || g4 != nil {
		t.Fatalf("takeover with failed reverse cleanup must return cleanup_pending and nil ticket; got g4=%+v err=%v", g4, err)
	}
	// Subsequent acquire MUST remain blocked by cleanup_pending.
	if _, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:     "SER1",
		Executor: "exec-iso",
		Profile:  adbproto.ProfileFull,
		TTLSec:   600,
	}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("acquire on parked slot expected cleanup_pending, got %v", err)
	}

	// Verify Clean & ClearCleanupPending unparks SER1 cleanly.
	rig.adb.failReverseKill.Store(false)
	rig.adb.ClearReverses()
	if err := rig.daemon.ClearCleanupPending(ctx, "SER1"); err != nil {
		t.Fatalf("ClearCleanupPending: %v", err)
	}
	g5, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:     "SER1",
		Executor: "exec-iso",
		Profile:  adbproto.ProfileFull,
		TTLSec:   600,
	})
	if err != nil {
		t.Fatalf("acquire after ClearCleanupPending: %v", err)
	}
	if g5.Ticket.Fence <= g3.Ticket.Fence {
		t.Fatalf("fence after unpark must stay strictly monotonic: g3=%d g5=%d", g3.Ticket.Fence, g5.Ticket.Fence)
	}

	// Test Renew extending an enrolled lease past its initial deadline and expiring past the new one.
	renResp, err := alice.Renew(ctx, rig.daemon.HostID(), "SER1", g5.Ticket.LeaseID, g5.Ticket.Fence, 900)
	if err != nil || renResp.Ticket == nil || renResp.ExpiresAtUnix <= g5.Ticket.ExpiresAtUnix {
		t.Fatalf("alice renew failed: resp=%+v err=%v", renResp, err)
	}
	sess5, err := alice.ConnectTunnel(ctx, renResp.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect sess5: %v", err)
	}
	defer sess5.Close()
	// Advance past initial 600s TTL -> MUST still work because renewed to 900s!
	rig.clock.Advance(650 * time.Second)
	if out, err := runShellEcho(ctx, sess5, "renewed-ok"); err != nil || out != "renewed-ok" {
		t.Fatalf("renewed session failed past original TTL: out=%q err=%v", out, err)
	}
	// Advance past renewed 900s TTL -> MUST fail closed!
	rig.clock.Advance(300 * time.Second)
	if out, err := runShellEcho(ctx, sess5, "expired-now"); err == nil || out != "" {
		t.Fatalf("expired renewed session still delivered bytes: out=%q err=%v", out, err)
	}
}

func TestHostPartitionPreemptRestartAndReannounce(t *testing.T) {
	clock := newFakeClock()
	fakeADB := startFakeADBUpstream(t)

	// Start broker on an explicit loopback TCP listener so we can restart a
	// second broker on the EXACT same host:port to test <1s re-announcement!
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln1.Addr().String()
	bs1, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv1 := &http.Server{Handler: bs1.Handler()}
	go func() { _ = httpSrv1.Serve(ln1) }()
	brokerURL := "http://" + addr + "/slot"

	stateDir := shortTempDir(t, "ds-reann-")
	slots := []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		{Serial: "emulator-5554", Platform: "android", Kind: "emulator", Online: true},
		{Serial: "SIM-UDID-1", Platform: "ios", Kind: "simulator", Online: true},
	}

	d1, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:           stateDir,
		HostID:             "mac-reann",
		BrokerURL:          brokerURL,
		DialUpstream:       fakeADB.Dialer(),
		Slots:              slots,
		Now:                clock.Now,
		DisableExpiryTimer: true,
		ReconnectBackoff:   25 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	alicePub, alicePriv, _ := tunnel.GenerateEd25519Keypair()
	if _, err := d1.Store().EnrollPrincipal("alice", alicePub, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := d1.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}
	if err := d1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d1.WaitBrokerConnected(ctx); err != nil {
		t.Fatalf("d1 WaitBrokerConnected: %v", err)
	}

	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       "alice",
		PrivKey:         alicePriv,
		ExpectedHostPub: d1.HostPubKey(),
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify emulator and iOS slots are NEVER announced and fail with capability_unsupported.
	_, announced, err := rc.ListSlots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(announced) != 1 || announced[0].Serial != "SER1" {
		t.Fatalf("expected only physical android SER1 announced, got %+v", announced)
	}
	if _, err := rc.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "emulator-5554", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 60,
	}); envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("remote emulator expected capability_unsupported, got %v", err)
	}
	if _, err := rc.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SIM-UDID-1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 60,
	}); envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("remote iOS expected capability_unsupported, got %v", err)
	}

	// Acquire SER1 -> fence F1.
	g1, err := rc.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	sess1, err := rc.ConnectTunnel(ctx, g1.Ticket, tunnel.MuxConfig{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := runShellEcho(ctx, sess1, "pre-part"); err != nil || out != "pre-part" {
		t.Fatalf("pre-partition echo failed: out=%q err=%v", out, err)
	}

	// Verify owner-private 0600 permissions on host.sock.
	fi, err := os.Stat(d1.ControlSocketPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("host.sock must be 0600, got perm=%o err=%v", fi.Mode().Perm(), err)
	}

	// Partition broker, then preempt LOCALLY over owner-private 0600 host.sock!
	bs1.SetPartition(true)
	resp, err := provider.CallHostControl(ctx, d1.ControlSocketPath(), provider.HostControlReq{
		Op: "preempt", Slot: "SER1", Approver: "owner", Reason: "need local phone",
	})
	if err != nil || !resp.OK {
		t.Fatalf("local preempt during broker partition failed: resp=%+v err=%v", resp, err)
	}
	var pr provider.PreemptResult
	if err := json.Unmarshal(resp.Data, &pr); err != nil || !pr.Preempted || pr.LeaseID != g1.Ticket.LeaseID {
		t.Fatalf("unexpected preempt result: %+v err=%v", pr, err)
	}

	// Even after partition heals, old session delivers ZERO bytes.
	bs1.SetPartition(false)
	if out, err := runShellEcho(ctx, sess1, "after-preempt"); err == nil || out != "" {
		t.Fatalf("preempted session delivered bytes after heal: out=%q err=%v", out, err)
	}
	_ = sess1.Close()

	// Verify Drain refuses new grants and Undrain resumes.
	if _, err := provider.CallHostControl(ctx, d1.ControlSocketPath(), provider.HostControlReq{
		Op: "drain", GraceSec: 0, Approver: "owner",
	}); err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	if _, err := rc.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 60,
	}); envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("acquire during drain expected slot_offline, got %v", err)
	}
	if _, err := provider.CallHostControl(ctx, d1.ControlSocketPath(), provider.HostControlReq{
		Op: "undrain", Approver: "owner",
	}); err != nil {
		t.Fatalf("undrain failed: %v", err)
	}
	_ = rc.Close()

	// Test broker restart -> daemon automatically re-announces within <1s!
	_ = bs1.Close(context.Background())
	_ = httpSrv1.Close()

	ln2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("re-listen broker addr %s: %v", addr, err)
	}
	bs2, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv2 := &http.Server{Handler: bs2.Handler()}
	go func() { _ = httpSrv2.Serve(ln2) }()
	t.Cleanup(func() {
		_ = bs2.Close(context.Background())
		_ = httpSrv2.Close()
	})

	start := time.Now()
	reannounced := false
	for time.Since(start) < time.Second {
		st := bs2.StatusSnapshot()
		if st.ConnectedHosts == 1 && len(st.Hosts) == 1 && len(st.Hosts[0].Slots) == 1 && st.Hosts[0].Slots[0].Fence == g1.Ticket.Fence {
			reannounced = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !reannounced {
		t.Fatalf("host daemon did not re-announce within 1s after broker restart (status=%+v)", bs2.StatusSnapshot())
	}

	// Test host restart on same stateDir: identity persists, fence strictly > F1.
	hostPubBefore := d1.HostPubKey()
	_ = d1.Close()

	d2, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:           stateDir,
		HostID:             "mac-reann",
		BrokerURL:          brokerURL,
		DialUpstream:       fakeADB.Dialer(),
		Slots:              slots,
		Now:                clock.Now,
		DisableExpiryTimer: true,
		ReconnectBackoff:   25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("restart daemon: %v", err)
	}
	if !d2.HostPubKey().Equal(hostPubBefore) {
		t.Fatalf("host identity key changed across restart")
	}
	if err := d2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d2.Close() })
	if err := d2.WaitBrokerConnected(ctx); err != nil {
		t.Fatal(err)
	}

	rc2, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       "alice",
		PrivKey:         alicePriv,
		ExpectedHostPub: hostPubBefore,
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc2.Close()

	g2, err := rc2.Acquire(ctx, d2.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 600,
	})
	if err != nil {
		t.Fatalf("acquire after host restart: %v", err)
	}
	if g2.Ticket.Fence <= g1.Ticket.Fence {
		t.Fatalf("fence after host restart did not strictly increase: before=%d after=%d", g1.Ticket.Fence, g2.Ticket.Fence)
	}
}

// --- DONE WHEN (d): Device-code approval + active broker tampering resistance ---

func TestDeviceCode(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		{Serial: "SER2", Platform: "android", Kind: "physical", Online: true},
	})
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Happy path: pure diskless caller (zero caller disk writes!), 80-bit SAS,
	//    approval info returned BEFORE polling starts, live ADB through tunnel.
	callerEmptyDir := t.TempDir()
	ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       rig.brokerURL,
		TargetHost:      rig.daemon.HostID(),
		Slot:            "SER1",
		Executor:        "exec-iso",
		Profile:         adbproto.ProfileFull,
		TTLSec:          300,
		OneShotExec:     true,
		AdvisoryCommand: "adb shell echo hi",
		Now:             rig.clock.Now,
		PollInterval:    20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode: %v", err)
	}
	defer ch.Close()

	// Verify 80-bit SAS format (16 Crockford Base32 chars = 80 bits >= 64 bits).
	normSAS := provider.NormalizeSAS(ch.Code)
	if len(normSAS) != 16 {
		t.Fatalf("expected 16-char (80-bit) SAS code, got %q (len=%d)", ch.Code, len(normSAS))
	}

	// Polling before host approval returns pending (not an error, no ticket).
	if tk, ready, err := ch.PollOnce(ctx); err != nil || ready || tk != nil {
		t.Fatalf("expected pending before approval, got tk=%v ready=%v err=%v", tk, ready, err)
	}

	// Host approve WITHOUT first inspecting the mandatory prompt MUST fail closed (S3-01).
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "approve", RequestID: ch.RequestID, Code: ch.Code, Approver: "owner-alice",
	}); envelope.As(err).Code != envelope.CodeConfirmationRequired {
		t.Fatalf("direct host.sock approve without prompt expected confirmation_required, got %v", err)
	}
	// Step 1: Retrieve mandatory prompt + prompt_token via host.sock.
	promptResp, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "prompt", RequestID: ch.RequestID,
	})
	if err != nil {
		t.Fatalf("host prompt failed: %v", err)
	}
	var paPrompt provider.PendingApproval
	if err := json.Unmarshal(promptResp.Data, &paPrompt); err != nil || paPrompt.PromptToken == "" {
		t.Fatalf("expected non-empty PromptToken from prompt RPC, got %+v err=%v", paPrompt, err)
	}
	// Step 2: Approve via local 0600 host.sock using the prompt_token + out-of-band SAS.
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "approve", RequestID: ch.RequestID, Code: ch.Code, PromptToken: paPrompt.PromptToken, Approver: "owner-alice",
	}); err != nil {
		t.Fatalf("host approve failed: %v", err)
	}

	// Concurrent redemption race: fetch fresh post-approval RedeemNonce, then
	// race 8 goroutines calling RedeemWithNonce simultaneously -> AT MOST 1 (exact 1) granted!
	readySt, err := ch.PollStatus(ctx)
	if err != nil || readySt.Status != "ready" || len(readySt.RedeemNonce) != 16 {
		t.Fatalf("expected ready+RedeemNonce after approval, got %+v err=%v", readySt, err)
	}
	type redeemRes struct {
		tk  *tunnel.Ticket
		err error
	}
	const racers = 8
	pollCh := make(chan redeemRes, racers)
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			tk, err := ch.RedeemWithNonce(ctx, readySt.RedeemNonce)
			pollCh <- redeemRes{tk: tk, err: err}
		}()
	}
	close(startGate)
	wg.Wait()
	close(pollCh)

	var grantedTicket *tunnel.Ticket
	grants := 0
	for r := range pollCh {
		if r.err == nil && r.tk != nil {
			grants++
			grantedTicket = r.tk
		}
	}
	if grants != 1 {
		t.Fatalf("concurrent redemptions must grant at most 1 (exact 1); got %d", grants)
	}

	// Replay redemption MUST be refused (device_code_expired).
	if _, err := ch.RedeemWithNonce(ctx, readySt.RedeemNonce); envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("replayed RedeemWithNonce expected device_code_expired, got %v", err)
	}
	if _, _, err := ch.PollOnce(ctx); envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("replayed PollOnce expected device_code_expired, got %v", err)
	}

	// Connect E2EE tunnel using in-memory ticket & run real ADB command.
	sess, err := ch.ConnectTunnel(ctx, grantedTicket, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("diskless ConnectTunnel: %v", err)
	}
	if out, err := runShellEcho(ctx, sess, "diskless-ok"); err != nil || out != "diskless-ok" {
		t.Fatalf("diskless echo failed: out=%q err=%v", out, err)
	}
	_ = sess.Close()
	if _, err := ch.Release(ctx, grantedTicket); err != nil {
		t.Fatalf("diskless release: %v", err)
	}

	// Confirm ZERO files touched on caller disk.
	entries, err := os.ReadDir(callerEmptyDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected zero caller disk writes, found %d entries", len(entries))
	}

	// 2. Bounded attempts: 3 wrong SAS codes lock the request permanently even if
	//    the correct SAS is supplied on attempt 4.
	ch2, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode #2: %v", err)
	}
	defer ch2.Close()

	for attempt := 1; attempt <= provider.MaxApprovalAttempts; attempt++ {
		_, err := rig.daemon.Approve(provider.ApprovalOptions{
			RequestID: ch2.RequestID,
			Code:      "0000-0000-0000-0000",
			Approver:  "owner-alice",
		})
		if envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
			t.Fatalf("wrong SAS attempt %d expected approval_binding_failed, got %v", attempt, err)
		}
	}
	// Now even the CORRECT SAS MUST fail because request is locked!
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: ch2.RequestID,
		Code:      ch2.Code,
		Approver:  "owner-alice",
	}); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("locked request expected approval_binding_failed on correct SAS, got %v", err)
	}

	// 3. Expired device-code window -> device_code_expired on both approve and poll.
	ch3, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode #3: %v", err)
	}
	defer ch3.Close()
	rig.clock.Advance(provider.DefaultApprovalTTL + 5*time.Second)

	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: ch3.RequestID,
		Code:      ch3.Code,
		Approver:  "owner-alice",
	}); envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("expired approve expected device_code_expired, got %v", err)
	}
	if _, _, err := ch3.PollOnce(ctx); envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("expired poll expected device_code_expired, got %v", err)
	}

	// 4. Active malicious broker MITM attacks:
	//    (a) broker substitutes caller_eph_pub
	//    (b) broker substitutes host key (forged offer signed by rogue host)
	//    (c) broker modifies requested scope (h5 -> full, or slot SER1 -> SER2)
	//    (d) broker swaps two concurrent approval requests
	t.Run("ActiveBrokerTampering", func(t *testing.T) {
		testActiveBrokerTampering(t, rig)
	})
}

// mitmControlProxy sits between a caller and the real broker's /v1/control WS
// and lets a test mutate routed request/response messages in flight.
func startMITMControlProxy(
	t *testing.T,
	upstreamBrokerURL string,
	onClientMsg func(msg *relayproto.ControlMessage) *relayproto.ControlMessage, // return non-nil to short-circuit response
	onServerMsg func(msg *relayproto.ControlMessage),
) string {
	t.Helper()
	upWSBase, err := relayproto.NormalizeWSURL(upstreamBrokerURL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/control") {
			http.NotFound(w, r)
			return
		}
		clientWS, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		defer clientWS.CloseNow()

		upWS, _, err := websocket.Dial(r.Context(), upWSBase+"/v1/control", &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		defer upWS.CloseNow()

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		var cWriteMu sync.Mutex
		go func() {
			defer cancel()
			for {
				mt, raw, err := upWS.Read(ctx)
				if err != nil {
					return
				}
				var msg relayproto.ControlMessage
				if json.Unmarshal(raw, &msg) == nil && onServerMsg != nil {
					onServerMsg(&msg)
					raw, _ = json.Marshal(msg)
				}
				cWriteMu.Lock()
				werr := clientWS.Write(ctx, mt, raw)
				cWriteMu.Unlock()
				if werr != nil {
					return
				}
			}
		}()

		for {
			mt, raw, err := clientWS.Read(ctx)
			if err != nil {
				return
			}
			var msg relayproto.ControlMessage
			if json.Unmarshal(raw, &msg) == nil && onClientMsg != nil {
				if shortResp := onClientMsg(&msg); shortResp != nil {
					shortRaw, _ := json.Marshal(shortResp)
					cWriteMu.Lock()
					_ = clientWS.Write(ctx, websocket.MessageText, shortRaw)
					cWriteMu.Unlock()
					continue
				}
				raw, _ = json.Marshal(msg)
			}
			if err := upWS.Write(ctx, mt, raw); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/slot"
}

func testActiveBrokerTampering(t *testing.T, rig *testRig) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Attack (a): Broker substitutes caller_eph_pub on device_code_init.
	rogueCallerPriv, _ := tunnel.GenerateX25519Keypair()
	proxySubCaller := startMITMControlProxy(t, rig.brokerURL, func(msg *relayproto.ControlMessage) *relayproto.ControlMessage {
		if msg.Type == relayproto.TypeRouteReq && msg.Kind == provider.KindDeviceCodeInit {
			var req provider.DeviceCodeInitReq
			if json.Unmarshal(msg.Payload, &req) == nil {
				req.CallerEphPub = rogueCallerPriv.PublicKey().Bytes()
				msg.Payload, _ = json.Marshal(req)
			}
		}
		return nil
	}, nil)
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxySubCaller,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("broker caller-key substitution expected approval_binding_failed, got %v", err)
	}

	// Attack (b): Broker substitutes host key with a rogue host keypair and
	// forges DeviceCodeOffer -> caller computes SAS from rogue DH; when human
	// enters caller's SAS on the REAL host, REAL host refuses with approval_binding_failed!
	_, rogueHostPriv, _ := tunnel.GenerateEd25519Keypair()
	rogueHostEph, _ := tunnel.GenerateX25519Keypair()
	var realReqID string
	var realReqMu sync.Mutex
	proxySubHost := startMITMControlProxy(t, rig.brokerURL, nil, func(msg *relayproto.ControlMessage) {
		if msg.Type == relayproto.TypeRouteResp && msg.OK {
			var offer provider.DeviceCodeOffer
			if json.Unmarshal(msg.Payload, &offer) == nil && offer.RequestID != "" {
				realReqMu.Lock()
				realReqID = offer.RequestID
				realReqMu.Unlock()
				// Broker replaces host identity + host ephemeral key with rogue keys and re-signs!
				offer.HostEphPub = rogueHostEph.PublicKey().Bytes()
				_ = provider.SignOffer(&offer, rogueHostPriv)
				msg.Payload, _ = json.Marshal(offer)
			}
		}
	})
	chRogue, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxySubHost,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		// Unpinned diskless caller doesn't know host_pub ahead of time, so StartDeviceCode
		// succeeds with the rogue SAS — the 80-bit out-of-band SAS check on the REAL host
		// is what defeats active host-key substitution!
		t.Fatalf("expected StartDeviceCode to produce rogue SAS for host check, got err: %v", err)
	}
	defer chRogue.Close()
	realReqMu.Lock()
	rid := realReqID
	realReqMu.Unlock()
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: rid,
		Code:      chRogue.Code, // SAS computed against broker's rogue host key!
		Approver:  "owner-alice",
	}); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("broker host-key substitution MUST fail SAS verification on real host, got %v", err)
	}

	// Attack (c): Broker escalates requested scope from h5 -> full (and SER1 -> SER2) in flight.
	proxyScope := startMITMControlProxy(t, rig.brokerURL, func(msg *relayproto.ControlMessage) *relayproto.ControlMessage {
		if msg.Type == relayproto.TypeRouteReq && msg.Kind == provider.KindDeviceCodeInit {
			var req provider.DeviceCodeInitReq
			if json.Unmarshal(msg.Payload, &req) == nil {
				req.Profile = adbproto.ProfileFull
				req.Slot = "SER2"
				msg.Payload, _ = json.Marshal(req)
			}
		}
		return nil
	}, nil)
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:        proxyScope,
		TargetHost:       rig.daemon.HostID(),
		Slot:             "SER1",
		Executor:         "exec-iso",
		Profile:          adbproto.ProfileH5,
		EnrolledPackages: []string{"com.example.app"},
		TTLSec:           300,
		OneShotExec:      true,
		Now:              rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("broker scope escalation expected approval_binding_failed, got %v", err)
	}

	// Attack (d): Broker swaps two concurrent approval requests (returns Offer A to Caller B
	// and also tries returning WrappedTicket A to Caller B on poll).
	chA, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode A: %v", err)
	}
	defer chA.Close()

	// Broker replays Offer A in response to Caller B's init -> Caller B detects caller_eph_pub mismatch!
	proxySwapOffer := startMITMControlProxy(t, rig.brokerURL, nil, func(msg *relayproto.ControlMessage) {
		if msg.Type == relayproto.TypeRouteResp && msg.OK {
			msg.Payload, _ = json.Marshal(chA.Offer)
		}
	})
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxySwapOffer,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER2",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("broker offer swap expected approval_binding_failed, got %v", err)
	}

	// S2-08: Verify neither a replayed pending poll NOR a broker-withheld pending
	// poll NOR a forged redeem proof can consume A's single-use ticket!
	var capturedPendingPoll provider.DeviceCodePollReq
	var pendingMu sync.Mutex
	proxyObsPending := startMITMControlProxy(t, rig.brokerURL, func(msg *relayproto.ControlMessage) *relayproto.ControlMessage {
		if msg.Type == relayproto.TypeRouteReq && msg.Kind == provider.KindDeviceCodePoll {
			var p provider.DeviceCodePollReq
			if json.Unmarshal(msg.Payload, &p) == nil {
				pendingMu.Lock()
				capturedPendingPoll = p
				pendingMu.Unlock()
			}
		}
		return nil
	}, nil)
	chA3, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxyObsPending,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode A3: %v", err)
	}
	defer chA3.Close()
	// Legitimate pending poll #1 (broker records PollSeq=1 + PollProof).
	if st, err := chA3.PollStatus(ctx); err != nil || st.Status != "pending" {
		t.Fatalf("expected pending poll #1, got %+v err=%v", st, err)
	}
	pendingMu.Lock()
	observedPoll1 := capturedPendingPoll
	pendingMu.Unlock()

	// Now host approves A3.
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: chA3.RequestID,
		Code:      chA3.Code,
		Approver:  "owner-alice",
	}); err != nil {
		t.Fatalf("approve A3: %v", err)
	}
	// 1. Replaying observed pending poll #1 MUST be rejected (non-monotonic seq).
	if _, err := rig.daemon.Approvals().Poll(observedPoll1.RequestID, observedPoll1.CallerEphPub, observedPoll1.PollSeq, observedPoll1.PollProof); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("replayed pending poll expected approval_binding_failed, got %v", err)
	}
	// 2. Even if broker somehow gets the RedeemNonce (e.g., via a withheld pending poll),
	//    attempting Redeem with a forged proof MUST fail WITHOUT burning A3's single-use ticket!
	if _, err := rig.daemon.Approvals().Redeem(chA3.RequestID, chA3.Offer.CallerEphPub, make([]byte, 16), []byte("forged-by-broker")); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("forged redeem expected approval_binding_failed, got %v", err)
	}
	// 3. Real caller A3 STILL redeems cleanly!
	if tkA3, ready, err := chA3.PollOnce(ctx); err != nil || !ready || tkA3 == nil {
		t.Fatalf("chA3 PollOnce after broker replay/forged-redeem attempts failed: tk=%v ready=%v err=%v", tkA3, ready, err)
	}
	_, _ = rig.daemon.Preempt("SER1", "owner-alice", "test cleanup")

	// Even if Broker swaps wrapped tickets at redeem time (delivers A2's wrapped
	// ticket to B), Caller B's AES-GCM UnwrapTicket fails with approval_binding_failed!
	var capturedA provider.RedeemStatus
	var capMu sync.Mutex
	proxyCapA := startMITMControlProxy(t, rig.brokerURL, nil, func(msg *relayproto.ControlMessage) {
		if msg.Type == relayproto.TypeRouteResp && msg.OK {
			var rs provider.RedeemStatus
			if json.Unmarshal(msg.Payload, &rs) == nil && len(rs.WrappedTicket) > 0 {
				capMu.Lock()
				capturedA = rs
				capMu.Unlock()
			}
		}
	})
	chA2, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxyCapA,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER2",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode A2: %v", err)
	}
	defer chA2.Close()
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: chA2.RequestID,
		Code:      chA2.Code,
		Approver:  "owner-alice",
	}); err != nil {
		t.Fatalf("approve A2: %v", err)
	}
	if tkA2, ready, err := chA2.PollOnce(ctx); err != nil || !ready || tkA2 == nil {
		t.Fatalf("legitimate PollOnce A2 failed: tk=%v ready=%v err=%v", tkA2, ready, err)
	}
	capMu.Lock()
	redeemedA := capturedA
	capMu.Unlock()
	if len(redeemedA.WrappedTicket) == 0 {
		t.Fatalf("failed to capture wrapped ticket on wire")
	}
	_, _ = rig.daemon.Preempt("SER2", "owner-alice", "test cleanup")

	fakeNonce := []byte("0123456789abcdef")
	proxySwapPoll := startMITMControlProxy(t, rig.brokerURL, func(msg *relayproto.ControlMessage) *relayproto.ControlMessage {
		if msg.Type == relayproto.TypeRouteReq && msg.Kind == provider.KindDeviceCodePoll {
			raw, _ := json.Marshal(provider.RedeemStatus{Status: "ready", RedeemNonce: fakeNonce})
			return &relayproto.ControlMessage{
				Type:      relayproto.TypeRouteResp,
				RequestID: msg.RequestID,
				HostID:    rig.daemon.HostID(),
				OK:        true,
				Payload:   raw,
			}
		}
		if msg.Type == relayproto.TypeRouteReq && msg.Kind == provider.KindDeviceCodeRedeem {
			raw, _ := json.Marshal(redeemedA)
			return &relayproto.ControlMessage{
				Type:      relayproto.TypeRouteResp,
				RequestID: msg.RequestID,
				HostID:    rig.daemon.HostID(),
				OK:        true,
				Payload:   raw,
			}
		}
		return nil
	}, nil)
	chB, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   proxySwapPoll,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER2",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode B: %v", err)
	}
	defer chB.Close()
	if _, _, err := chB.PollOnce(ctx); envelope.As(err).Code != envelope.CodeApprovalBindingFailed {
		t.Fatalf("broker ticket swap at poll expected approval_binding_failed, got %v", err)
	}
}

// --- DONE WHEN (e): trust: shared_uid enrollment, confinement, refusals, audit ---

func TestSharedUID(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		{Serial: "SER2", Platform: "android", Kind: "physical", Online: true},
	})

	// 1. Enrollment WITHOUT explicit risk acknowledgement MUST fail closed.
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:      "exec-shared",
		Trust:     isolation.TrustSharedUID,
		Slots:     []string{"SER1"},
		MaxTTLSec: 600,
	}); envelope.As(err).Code != envelope.CodeConfirmationRequired {
		t.Fatalf("unacknowledged shared_uid enrollment expected confirmation_required, got %v", err)
	}
	if _, exists := rig.daemon.Store().LookupExecutor("exec-shared"); exists {
		t.Fatalf("rejected shared_uid enrollment must not persist")
	}

	// Wrong audience or mismatched slot list in ack MUST fail closed.
	badAck := validSharedUIDAck("exec-shared", []string{"SER1"})
	badAck.Audience = "shared_uid" // bare enum is insufficient!
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "exec-shared",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"SER1"},
		MaxTTLSec:    600,
		SharedUIDAck: badAck,
	}); envelope.As(err).Code != envelope.CodeConfirmationRequired {
		t.Fatalf("shared_uid enrollment with bare enum audience expected confirmation_required, got %v", err)
	}

	// Enrolling an emulator slot MUST fail closed with capability_unsupported.
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "exec-emu",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"emulator-5554"},
		MaxTTLSec:    600,
		SharedUIDAck: validSharedUIDAck("exec-emu", []string{"emulator-5554"}),
	}); envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("enrolling emulator slot expected capability_unsupported, got %v", err)
	}

	// Valid acknowledged enrollment exposing ONLY SER1.
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "exec-shared",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"SER1"},
		MaxTTLSec:    600,
		SharedUIDAck: validSharedUIDAck("exec-shared", []string{"SER1"}),
	}); err != nil {
		t.Fatalf("valid shared_uid enrollment failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	alice := rig.dialEnrolled(t, "alice", rig.alicePriv)

	// 2. Unenrolled executor MUST be refused regardless of caller input (including trust_override).
	if _, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:              "SER1",
		Executor:          "exec-unknown",
		Profile:           adbproto.ProfileFull,
		TTLSec:            300,
		IgnoredTrustClaim: "isolated_network",
	}); envelope.As(err).Code != envelope.CodeExecutorIsolationUnverified {
		t.Fatalf("unenrolled executor direct acquire expected executor_isolation_unverified, got %v", err)
	}
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:         rig.brokerURL,
		TargetHost:        rig.daemon.HostID(),
		Slot:              "SER1",
		Executor:          "exec-unknown",
		Profile:           adbproto.ProfileFull,
		TTLSec:            300,
		OneShotExec:       true,
		IgnoredTrustClaim: "isolated_network",
		Now:               rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeExecutorIsolationUnverified {
		t.Fatalf("unenrolled executor device-code expected executor_isolation_unverified, got %v", err)
	}

	// 3. Slot confinement: requesting SER2 (not enrolled on exec-shared) returns slot_not_enrolled!
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER2",
		Executor:    "exec-shared",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeSlotNotEnrolled {
		t.Fatalf("non-enrolled slot expected slot_not_enrolled, got %v", err)
	}

	// 4. Refused requests on shared_uid (even when caller tries smuggling trust_override):
	//    - direct acquire
	//    - non-one-shot long-lived lease
	//    - TTL exceeding MaxTTLSec
	//    - H5 profile
	if _, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:              "SER1",
		Executor:          "exec-shared",
		Profile:           adbproto.ProfileFull,
		TTLSec:            300,
		IgnoredTrustClaim: "isolated_network",
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid direct acquire expected capability_not_trusted, got %v", err)
	}
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-shared",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: false,
		Now:         rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid long-lived lease expected capability_not_trusted, got %v", err)
	}
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-shared",
		Profile:     adbproto.ProfileFull,
		TTLSec:      3600, // exceeds 600s cap
		OneShotExec: true,
		Now:         rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid TTL>cap expected capability_not_trusted, got %v", err)
	}
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:        rig.brokerURL,
		TargetHost:       rig.daemon.HostID(),
		Slot:             "SER1",
		Executor:         "exec-shared",
		Profile:          adbproto.ProfileH5,
		EnrolledPackages: []string{"com.example.app"},
		TTLSec:           300,
		OneShotExec:      true,
		Now:              rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid H5 profile expected capability_not_trusted, got %v", err)
	}

	// 5. Start valid bounded one-shot exec on shared_uid (full):
	//    Approval WITHOUT explicit ConfirmFullRights MUST fail with confirmation_required.
	ch1, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-shared",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode shared_uid: %v", err)
	}
	defer ch1.Close()

	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID:         ch1.RequestID,
		Code:              ch1.Code,
		Approver:          "owner-alice",
		ConfirmFullRights: false,
	}); envelope.As(err).Code != envelope.CodeConfirmationRequired {
		t.Fatalf("shared_uid full approval without consent expected confirmation_required, got %v", err)
	}

	// Approve WITH explicit full-rights consent.
	app1, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID:         ch1.RequestID,
		Code:              ch1.Code,
		Approver:          "owner-alice",
		ConfirmFullRights: true,
	})
	if err != nil {
		t.Fatalf("shared_uid full approval with consent failed: %v", err)
	}
	tk1, err := ch1.Wait(ctx)
	if err != nil {
		t.Fatalf("wait shared_uid ticket: %v", err)
	}
	sess1, err := ch1.ConnectTunnel(ctx, tk1, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect shared_uid tunnel: %v", err)
	}
	defer sess1.Close()

	// Normal shell works on shared_uid full lease.
	if out, err := runShellEcho(ctx, sess1, "shared-ok"); err != nil || out != "shared-ok" {
		t.Fatalf("shared_uid shell echo failed: out=%q err=%v", out, err)
	}

	// 6. Verify ALL forbidden rights on live shared_uid session:
	//    - renew refused (capability_not_trusted)
	//    - caller self-service takeover refused (capability_not_trusted) AND incumbent usable
	//    - TCP forward refused by adbadapter
	//    - reverse refused by HostBridge
	//    - BOTH DevTools services (chrome_devtools_remote & webview_devtools_remote_<pid>) refused!
	if _, err := alice.Renew(ctx, rig.daemon.HostID(), "SER1", tk1.LeaseID, tk1.Fence, 300); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid renew expected capability_not_trusted, got %v", err)
	}
	if _, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot:           "SER1",
		Executor:       "exec-shared",
		Profile:        adbproto.ProfileFull,
		ReplaceLeaseID: tk1.LeaseID,
		ReplaceFence:   tk1.Fence,
		TTLSec:         300,
	}); envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid caller takeover expected capability_not_trusted, got %v", err)
	}

	// Test TCP forward through real adbadapter.Server bound to tk1.Capabilities.ToPolicy().
	adapterDir := shortTempDir(t, "ds-adp-")
	adp, err := adbadapter.Start(adbadapter.Config{
		Session:  sess1,
		Policy:   tk1.Capabilities.ToPolicy(),
		StateDir: adapterDir,
	})
	if err != nil {
		t.Fatalf("start adbadapter: %v", err)
	}
	defer adp.Close()

	// Send host-serial:SER1:forward:tcp:0;tcp:8080 directly to adapter unix socket -> MUST fail!
	c, err := net.Dial("unix", adp.SocketPath())
	if err != nil {
		t.Fatalf("dial adapter: %v", err)
	}
	if err := adbproto.WriteMessage(c, "host-serial:SER1:forward:tcp:0;tcp:8080"); err != nil {
		t.Fatal(err)
	}
	err = adbproto.ReadStatus(c)
	_ = c.Close()
	if err == nil || !strings.Contains(err.Error(), string(envelope.CodeServiceNotAllowed)) {
		t.Fatalf("shared_uid TCP forward expected FAIL service_not_allowed, got err=%v", err)
	}

	// Reverse refused on HostBridge.
	if err := sess1.OpenReverse(ctx, 8081, func(rc io.ReadWriteCloser) { _ = rc.Close() }); err == nil {
		t.Fatalf("shared_uid reverse must be refused")
	}

	// BOTH DevTools services refused on HostBridge (and zero hits reach fake ADB).
	if _, err := sess1.OpenService(ctx, "localabstract:chrome_devtools_remote"); err == nil {
		t.Fatalf("shared_uid chrome_devtools_remote must be refused")
	}
	if _, err := sess1.OpenService(ctx, "localabstract:webview_devtools_remote_4321"); err == nil {
		t.Fatalf("shared_uid webview_devtools_remote_<pid> must be refused")
	}
	if rig.adb.devtoolsHits.Load() != 0 {
		t.Fatalf("shared_uid DevTools requests leaked to upstream device (%d hits)", rig.adb.devtoolsHits.Load())
	}
	if targets, err := sess1.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
		t.Fatalf("shared_uid ListDevToolsTargets must return empty, got %+v err=%v", targets, err)
	}

	// 7. Stale replacement naming wrong fence MUST fail (superseded) leaving incumbent usable.
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:      rig.brokerURL,
		TargetHost:     rig.daemon.HostID(),
		Slot:           "SER1",
		Executor:       "exec-shared",
		Profile:        adbproto.ProfileFull,
		TTLSec:         300,
		OneShotExec:    true,
		ReplaceLeaseID: tk1.LeaseID,
		ReplaceFence:   tk1.Fence + 7,
		Now:            rig.clock.Now,
	}); envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("stale replacement expected superseded, got %v", err)
	}
	if out, err := runShellEcho(ctx, sess1, "still-incumbent"); err != nil || out != "still-incumbent" {
		t.Fatalf("stale replacement disturbed incumbent: out=%q err=%v", out, err)
	}

	// 8. Owner-approved replacement naming active incumbent (tk1.LeaseID, tk1.Fence) SUCCEEDS!
	ch2, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:      rig.brokerURL,
		TargetHost:     rig.daemon.HostID(),
		Slot:           "SER1",
		Executor:       "exec-shared",
		Profile:        adbproto.ProfileFull,
		TTLSec:         300,
		OneShotExec:    true,
		ReplaceLeaseID: tk1.LeaseID,
		ReplaceFence:   tk1.Fence,
		Now:            rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode replacement: %v", err)
	}
	defer ch2.Close()

	app2, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID:         ch2.RequestID,
		Code:              ch2.Code,
		Approver:          "owner-alice",
		ConfirmFullRights: true,
	})
	if err != nil {
		t.Fatalf("owner-approved replacement failed: %v", err)
	}
	if app2.ReplacedLeaseID != app1.LeaseID || app2.ReplacedFence != app1.Fence {
		t.Fatalf("replacement metadata mismatch: got (%s,%d) want (%s,%d)", app2.ReplacedLeaseID, app2.ReplacedFence, app1.LeaseID, app1.Fence)
	}

	// Old incumbent MUST be severed immediately.
	if out, err := runShellEcho(ctx, sess1, "old-dead"); err == nil || out != "" {
		t.Fatalf("displaced shared_uid incumbent still worked: out=%q err=%v", out, err)
	}

	// New replacement lease works cleanly.
	tk2, err := ch2.Wait(ctx)
	if err != nil {
		t.Fatalf("wait replacement ticket: %v", err)
	}
	sess2, err := ch2.ConnectTunnel(ctx, tk2, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect replacement tunnel: %v", err)
	}
	defer sess2.Close()
	if out, err := runShellEcho(ctx, sess2, "replaced-ok"); err != nil || out != "replaced-ok" {
		t.Fatalf("replacement echo failed: out=%q err=%v", out, err)
	}

	// 9. Verify audit log records approver, executor-wide audience, replaced
	//    incumbent, and device_action_attribution="none" (never per-action attribution).
	entries, err := rig.daemon.Store().ReadAudit()
	if err != nil {
		t.Fatalf("ReadAudit: %v", err)
	}
	wantAud := isolation.SharedUIDAudience("exec-shared")
	foundApprove := 0
	foundReplacement := false
	for _, e := range entries {
		if e.DeviceActionAttribution != "none" {
			t.Fatalf("audit entry %+v must record device_action_attribution=none", e)
		}
		if e.Event == "approve_device_code" && e.Executor == "exec-shared" {
			foundApprove++
			if e.Approver != "owner-alice" {
				t.Fatalf("audit entry missing approver: %+v", e)
			}
			if e.Audience != wantAud {
				t.Fatalf("audit entry audience=%q want %q", e.Audience, wantAud)
			}
			if e.ReplacedLeaseID == tk1.LeaseID && e.ReplacedFence == tk1.Fence {
				foundReplacement = true
			}
		}
	}
	if foundApprove != 2 || !foundReplacement {
		t.Fatalf("expected 2 shared_uid approve audit entries (1 replacement), got count=%d replacement=%v", foundApprove, foundReplacement)
	}

	// 10. Tampered executors.json on disk (missing shared_uid_ack) MUST fail closed on OpenStore!
	tamperDir := t.TempDir()
	tamperProvDir := provider.ProviderDir(tamperDir)
	if err := os.MkdirAll(tamperProvDir, 0o700); err != nil {
		t.Fatal(err)
	}
	badJSON := `[{"name":"exec-tampered","trust":"shared_uid","slots":["SER1"],"max_ttl_sec":300}]`
	if err := os.WriteFile(tamperProvDir+"/executors.json", []byte(badJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.OpenStore(tamperDir, rig.clock.Now); envelope.As(err).Code != envelope.CodeInvalidInput {
		t.Fatalf("OpenStore with tampered unacknowledged shared_uid executors.json expected invalid_input, got %v", err)
	}
}

// --- DONE WHEN (f): Mandatory approval prompt fields & structural enforcement ---

func TestApprovalPrompt(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
	})
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "shared-ci",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"SER1"},
		MaxTTLSec:    600,
		SharedUIDAck: validSharedUIDAck("shared-ci", []string{"SER1"}),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Diskless caller prompt on shared_uid -> MUST show [UNVERIFIED DISKLESS CALLER]
	//    and "every user of executor shared-ci" + advisory command label.
	chDiskless, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       rig.brokerURL,
		TargetHost:      rig.daemon.HostID(),
		Slot:            "SER1",
		Executor:        "shared-ci",
		Profile:         adbproto.ProfileFull,
		TTLSec:          300,
		OneShotExec:     true,
		AdvisoryCommand: "adb install app-debug.apk",
		Now:             rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode diskless: %v", err)
	}
	defer chDiskless.Close()

	resp, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "prompt", RequestID: chDiskless.RequestID,
	})
	if err != nil {
		t.Fatalf("host prompt RPC: %v", err)
	}
	var pa provider.PendingApproval
	if err := json.Unmarshal(resp.Data, &pa); err != nil {
		t.Fatal(err)
	}
	p := pa.Prompt
	if p.CallerVerified || p.CallerLabel != tunnel.UnverifiedDisklessLabel {
		t.Fatalf("diskless prompt must show %s, got verified=%v label=%q", tunnel.UnverifiedDisklessLabel, p.CallerVerified, p.CallerLabel)
	}
	for _, wantSub := range []string{
		tunnel.UnverifiedDisklessLabel,
		rig.daemon.HostID(),
		"SER1",
		"shared-ci",
		"every user of executor shared-ci",
		"full",
		"shell",
		"non-renewable",
		"advisory",
		"adb install app-debug.apk",
	} {
		if !strings.Contains(resp.Rendered, wantSub) {
			t.Fatalf("rendered diskless prompt missing %q:\n%s", wantSub, resp.Rendered)
		}
	}

	// 2. Structural impossibility: omitting or corrupting ANY mandatory field
	//    in ApprovalPrompt causes daemon.Approve() to fail closed with zero grants!
	cases := []struct {
		name   string
		mutate func(*provider.ApprovalPrompt)
	}{
		{"missing_request_id", func(x *provider.ApprovalPrompt) { x.RequestID = "" }},
		{"missing_caller_label", func(x *provider.ApprovalPrompt) { x.CallerLabel = "" }},
		{"spoofed_unverified_caller", func(x *provider.ApprovalPrompt) { x.CallerVerified = false; x.CallerLabel = "alice" }},
		{"missing_host_id", func(x *provider.ApprovalPrompt) { x.HostID = "" }},
		{"missing_slot", func(x *provider.ApprovalPrompt) { x.Slot = "" }},
		{"missing_executor", func(x *provider.ApprovalPrompt) { x.Executor = "" }},
		{"missing_trust_mode", func(x *provider.ApprovalPrompt) { x.TrustMode = "" }},
		{"missing_audience", func(x *provider.ApprovalPrompt) { x.Audience = "" }},
		{"shared_uid_bare_enum_audience", func(x *provider.ApprovalPrompt) { x.Audience = "shared_uid" }},
		{"missing_profile", func(x *provider.ApprovalPrompt) { x.Profile = "" }},
		{"missing_effective_rights", func(x *provider.ApprovalPrompt) { x.EffectiveRights = nil }},
		{"missing_deadline", func(x *provider.ApprovalPrompt) { x.Deadline = "" }},
		{"missing_ttl", func(x *provider.ApprovalPrompt) { x.TTLSec = 0 }},
		{"displaces_without_incumbent_id", func(x *provider.ApprovalPrompt) {
			x.DisplacesIncumbent = true
			x.IncumbentLeaseID = ""
			x.IncumbentFence = 0
		}},
		{"advisory_command_not_marked_advisory", func(x *provider.ApprovalPrompt) {
			x.AdvisoryCommand = "rm -rf /"
			x.AdvisoryMarked = false
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mut := p
			tc.mutate(&mut)
			if _, err := rig.daemon.Approve(provider.ApprovalOptions{
				RequestID:         chDiskless.RequestID,
				Code:              chDiskless.Code,
				Approver:          "owner-alice",
				ConfirmFullRights: true,
				PromptOverride:    &mut,
			}); envelope.As(err).Code != envelope.CodeInvalidInput {
				t.Fatalf("case %s expected invalid_input refusal, got %v", tc.name, err)
			}
		})
	}

	// Approve diskless request cleanly so it becomes the incumbent on SER1.
	app1, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID:         chDiskless.RequestID,
		Code:              chDiskless.Code,
		Approver:          "owner-alice",
		ConfirmFullRights: true,
	})
	if err != nil {
		t.Fatalf("approve valid diskless prompt: %v", err)
	}

	// 3. Verified enrolled principal (alice) requesting owner approval displacing
	//    the incumbent -> prompt shows verified principal "alice", host & slot,
	//    executor & "every user of executor shared-ci", incumbent displaced,
	//    and advisory command label!
	chVerified, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       rig.brokerURL,
		TargetHost:      rig.daemon.HostID(),
		ExpectedHostPub: rig.daemon.HostPubKey(),
		Principal:       "alice",
		PrivKey:         rig.alicePriv,
		Slot:            "SER1",
		Executor:        "shared-ci",
		Profile:         adbproto.ProfileFull,
		TTLSec:          300,
		OneShotExec:     true,
		ReplaceLeaseID:  app1.LeaseID,
		ReplaceFence:    app1.Fence,
		AdvisoryCommand: "./gradlew connectedDebugAndroidTest",
		Now:             rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode verified principal: %v", err)
	}
	defer chVerified.Close()

	resp2, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "prompt", RequestID: chVerified.RequestID,
	})
	if err != nil {
		t.Fatalf("host prompt RPC #2: %v", err)
	}
	var pa2 provider.PendingApproval
	if err := json.Unmarshal(resp2.Data, &pa2); err != nil {
		t.Fatal(err)
	}
	p2 := pa2.Prompt
	if !p2.CallerVerified || p2.CallerLabel != "alice" {
		t.Fatalf("verified prompt must show principal alice, got verified=%v label=%q", p2.CallerVerified, p2.CallerLabel)
	}
	if !p2.DisplacesIncumbent || p2.IncumbentLeaseID != app1.LeaseID || p2.IncumbentFence != app1.Fence {
		t.Fatalf("verified prompt must name displaced incumbent (%s,%d), got %+v", app1.LeaseID, app1.Fence, p2)
	}
	for _, wantSub := range []string{
		"alice (verified principal)",
		"every user of executor shared-ci",
		"DISPLACES lease " + app1.LeaseID,
		"advisory",
		"./gradlew connectedDebugAndroidTest",
	} {
		if !strings.Contains(resp2.Rendered, wantSub) {
			t.Fatalf("rendered verified prompt missing %q:\n%s", wantSub, resp2.Rendered)
		}
	}

	// Verify the verified-principal approved grant works end-to-end over E2EE tunnel!
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID:         chVerified.RequestID,
		Code:              chVerified.Code,
		Approver:          "owner-alice",
		ConfirmFullRights: true,
	}); err != nil {
		t.Fatalf("approve verified principal: %v", err)
	}
	tk2, err := chVerified.Wait(ctx)
	if err != nil {
		t.Fatalf("wait verified ticket: %v", err)
	}
	sess2, err := chVerified.ConnectTunnel(ctx, tk2, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect verified tunnel: %v", err)
	}
	defer sess2.Close()
	if out, err := runShellEcho(ctx, sess2, "verified-ok"); err != nil || out != "verified-ok" {
		t.Fatalf("verified tunnel echo failed: out=%q err=%v", out, err)
	}
}

// --- S2-01..S2-08 regression tests ---

type fakeLocalADBClient struct {
	serials []string
}

func (f fakeLocalADBClient) FindBinary(getenv func(string) string, home string) (string, error) {
	return "/usr/bin/fake-adb", nil
}

func (f fakeLocalADBClient) Devices(ctx context.Context, adbPath, port string) (map[string]adb.DeviceInfo, error) {
	out := make(map[string]adb.DeviceInfo, len(f.serials))
	for _, s := range f.serials {
		out[s] = adb.DeviceInfo{
			Serial: s,
			State:  "device",
			Props:  map[string]string{"model": "Pixel_SharedPool"},
		}
	}
	return out, nil
}

func (f fakeLocalADBClient) QueryEmulatorAVD(ctx context.Context, adbPath, port, serial string) string {
	return ""
}

type fakeProcInspector struct {
	mu    sync.Mutex
	alive map[int]bool
	self  int
}

func newFakeProcInspector(self int, pids ...int) *fakeProcInspector {
	m := map[int]bool{self: true}
	for _, p := range pids {
		m[p] = true
	}
	return &fakeProcInspector{alive: m, self: self}
}

func (f *fakeProcInspector) SetAlive(pid int, ok bool) {
	f.mu.Lock()
	f.alive[pid] = ok
	f.mu.Unlock()
}

func (f *fakeProcInspector) Alive(pid int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.alive[pid]
}

func (f *fakeProcInspector) AncestorPID() int { return f.self }
func (f *fakeProcInspector) SelfPID() int     { return f.self }

var _ adb.Client = fakeLocalADBClient{}
var _ proc.Inspector = (*fakeProcInspector)(nil)

func TestSharedPoolLocalRemoteExclusionAndCrashRecovery(t *testing.T) {
	clock := newFakeClock()
	fakeADB := startFakeADBUpstream(t)
	stateDir := shortTempDir(t, "ds-s201-")

	const (
		localOwnerPID = 888801
		daemon1PID    = 999991
		daemon2PID    = 999992
	)
	procInsp := newFakeProcInspector(localOwnerPID, daemon1PID, daemon2PID)

	bs1, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv1 := httptest.NewServer(bs1.Handler())
	t.Cleanup(func() {
		_ = bs1.Close(context.Background())
		httpSrv1.Close()
	})
	brokerURL1 := "ws" + strings.TrimPrefix(httpSrv1.URL, "http") + "/slot"

	slots := []provider.HostSlot{{Serial: "SER1", Platform: "android", Kind: "physical", Online: true}}
	d1, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:           stateDir,
		HostID:             "mac-shared-pool",
		BrokerURL:          brokerURL1,
		DialUpstream:       fakeADB.Dialer(),
		Slots:              slots,
		Now:                clock.Now,
		DisableExpiryTimer: true,
		ReconnectBackoff:   25 * time.Millisecond,
		DaemonPID:          daemon1PID,
		PIDAlive:           procInsp.Alive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d1.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := d1.WaitBrokerConnected(ctx); err != nil {
		t.Fatal(err)
	}

	alicePub, alicePriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d1.Store().EnrollPrincipal("alice", alicePub, "owner-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := d1.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}

	localMgr := &slot.Manager{
		ADB:  fakeLocalADBClient{serials: []string{"SER1"}},
		Proc: procInsp,
		Now:  clock.Now,
	}
	localEnv := slot.RuntimeEnv{
		Program:  "device-slot",
		StateDir: stateDir,
		Home:     stateDir,
		Cwd:      stateDir,
		Getenv:   func(string) string { return "" },
	}
	bindPID := localOwnerPID

	rc1, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL1,
		Principal:       "alice",
		PrivKey:         alicePriv,
		ExpectedHostPub: d1.HostPubKey(),
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc1.Close()

	// (a) Local acquires SER1 first -> remote Acquire MUST fail with held_by_other
	//     and MUST NOT advance the shared fence until local releases.
	localLease, err := localMgr.Acquire(ctx, localEnv, slot.AcquireOptions{
		Platform: slot.PlatformAndroid,
		Serial:   "SER1",
		Owner:    "local-dev",
		BindPID:  &bindPID,
		TTL:      5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("local Acquire: %v", err)
	}
	if localLease.Fence == 0 {
		t.Fatalf("expected non-zero local fence")
	}

	if _, err := rc1.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	}); envelope.As(err).Code != envelope.CodeHeldByOther {
		t.Fatalf("remote Acquire while local holds slot expected held_by_other, got %v", err)
	}
	if fNow, err := store.ReadFence(stateDir, "SER1"); err != nil || fNow != localLease.Fence {
		t.Fatalf("refused remote Acquire must not bump fence: want %d got %d (err=%v)", localLease.Fence, fNow, err)
	}

	// Local releases -> remote Acquire now succeeds with strictly higher fence.
	if _, err := localMgr.Release(ctx, localEnv, slot.ReleaseOptions{
		Serial:  "SER1",
		Owner:   "local-dev",
		LeaseID: localLease.LeaseID,
		Fence:   localLease.Fence,
	}); err != nil {
		t.Fatalf("local Release: %v", err)
	}

	remoteGrant, err := rc1.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	})
	if err != nil {
		t.Fatalf("remote Acquire after local release: %v", err)
	}
	if remoteGrant.Ticket.Fence <= localLease.Fence {
		t.Fatalf("remote fence %d must strictly exceed local fence %d", remoteGrant.Ticket.Fence, localLease.Fence)
	}

	// (b) While remote holds SER1, local Acquire MUST be refused (no double grant).
	if _, err := localMgr.Acquire(ctx, localEnv, slot.AcquireOptions{
		Platform: slot.PlatformAndroid,
		Serial:   "SER1",
		Owner:    "local-dev",
		BindPID:  &bindPID,
		TTL:      5 * time.Minute,
	}); err == nil {
		t.Fatalf("local Acquire succeeded while remote held SER1")
	} else {
		code := envelope.As(err).Code
		if code != envelope.CodeHeldByOther && code != envelope.CodeNoFreeSlot {
			t.Fatalf("local Acquire while remote holds slot expected held_by_other/no_free_slot, got %v", err)
		}
	}

	// Release remote cleanly so SER1 is free for simultaneous race.
	if _, err := rc1.Release(ctx, d1.HostID(), "SER1", remoteGrant.Ticket.LeaseID, remoteGrant.Ticket.Fence); err != nil {
		t.Fatalf("remote Release: %v", err)
	}

	// (c) Simultaneous local + remote Acquire race on free SER1 -> EXACTLY 1 succeeds!
	startGate := make(chan struct{})
	var (
		raceWG      sync.WaitGroup
		localWon    atomic.Bool
		remoteWon   atomic.Bool
		raceLocal   slot.LeaseResult
		raceRemote  *provider.LeaseGrantResponse
		raceLocalE  error
		raceRemoteE error
	)
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		<-startGate
		raceLocal, raceLocalE = localMgr.Acquire(ctx, localEnv, slot.AcquireOptions{
			Platform: slot.PlatformAndroid,
			Serial:   "SER1",
			Owner:    "local-racer",
			BindPID:  &bindPID,
			TTL:      2 * time.Minute,
		})
		if raceLocalE == nil {
			localWon.Store(true)
		}
	}()
	go func() {
		defer raceWG.Done()
		<-startGate
		raceRemote, raceRemoteE = rc1.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
			Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
		})
		if raceRemoteE == nil {
			remoteWon.Store(true)
		}
	}()
	close(startGate)
	raceWG.Wait()

	winners := 0
	if localWon.Load() {
		winners++
	}
	if remoteWon.Load() {
		winners++
	}
	if winners != 1 {
		t.Fatalf("simultaneous local+remote race must yield exact 1 winner; got localWon=%v (err=%v) remoteWon=%v (err=%v)",
			localWon.Load(), raceLocalE, remoteWon.Load(), raceRemoteE)
	}
	if localWon.Load() {
		if _, err := localMgr.Release(ctx, localEnv, slot.ReleaseOptions{
			Serial: "SER1", Owner: "local-racer", LeaseID: raceLocal.LeaseID, Fence: raceLocal.Fence,
		}); err != nil {
			t.Fatalf("release local race winner: %v", err)
		}
	} else {
		if _, err := rc1.Release(ctx, d1.HostID(), "SER1", raceRemote.Ticket.LeaseID, raceRemote.Ticket.Fence); err != nil {
			t.Fatalf("release remote race winner: %v", err)
		}
	}

	// (d) Crash recovery with live reverse port:
	//     1. Remote acquires lease and registers reverse port 8085.
	//     2. Verify persisted leases/SER1.json records Scoped=true, PID=daemon1PID, ReverseTargets=[8085].
	//     3. Simulate hard SIGKILL crash of daemon #1 (mark daemon1PID dead without calling d1.Close,
	//        stop broker #1 so d1 goes silent, start daemon #2 on the same stateDir + fresh broker #2).
	//     4. Verify BOTH daemon #2 remote Acquire AND local slot.Manager.Acquire fail closed with cleanup_pending!
	//     5. Clear device reverse and call d2.ClearCleanupPending -> both remote and local work again with higher fence.
	gCrash, err := rc1.Acquire(ctx, d1.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	})
	if err != nil {
		t.Fatalf("acquire before crash: %v", err)
	}
	sessCrash, err := rc1.ConnectTunnel(ctx, gCrash.Ticket, tunnel.MuxConfig{Now: clock.Now})
	if err != nil {
		t.Fatalf("connect before crash: %v", err)
	}
	t.Cleanup(func() { _ = sessCrash.Close() })
	if err := sessCrash.OpenReverse(ctx, 8085, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
		t.Fatalf("OpenReverse 8085: %v", err)
	}

	rawRec, exists, err := store.ReadLeaseRaw(stateDir, "SER1")
	if err != nil || !exists {
		t.Fatalf("expected persisted lease record for remote lease: exists=%v err=%v", exists, err)
	}
	if !rawRec.Scoped || rawRec.PID == nil || *rawRec.PID != daemon1PID {
		t.Fatalf("unexpected persisted remote lease record: %+v", rawRec)
	}
	if len(rawRec.ReverseTargets) != 1 || rawRec.ReverseTargets[0].Port != 8085 {
		t.Fatalf("expected ReverseTargets=[8085] in persisted lease record, got %+v", rawRec.ReverseTargets)
	}

	// Simulate hard crash of daemon #1: PID dies in kernel table, kernel closes
	// daemon #1's host.sock listener and serve.lock FD, broker #1 goes away,
	// leases/SER1.json + device reverse mapping remain orphaned on disk/device.
	provider.SimulateCrashForTest(d1)
	procInsp.SetAlive(daemon1PID, false)
	_ = bs1.Close(context.Background())
	httpSrv1.Close()

	bs2, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv2 := httptest.NewServer(bs2.Handler())
	t.Cleanup(func() {
		_ = bs2.Close(context.Background())
		httpSrv2.Close()
	})
	brokerURL2 := "ws" + strings.TrimPrefix(httpSrv2.URL, "http") + "/slot"

	d2, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:           stateDir,
		HostID:             "mac-shared-pool",
		BrokerURL:          brokerURL2,
		DialUpstream:       fakeADB.Dialer(),
		Slots:              slots,
		Now:                clock.Now,
		DisableExpiryTimer: true,
		ReconnectBackoff:   25 * time.Millisecond,
		DaemonPID:          daemon2PID,
		PIDAlive:           procInsp.Alive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d2.Close() })
	if err := d2.WaitBrokerConnected(ctx); err != nil {
		t.Fatal(err)
	}

	rc2, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL2,
		Principal:       "alice",
		PrivKey:         alicePriv,
		ExpectedHostPub: d2.HostPubKey(),
		Now:             clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc2.Close()

	// Both remote (d2) and local (slot.Manager) MUST fail closed with cleanup_pending!
	if _, err := rc2.Acquire(ctx, d2.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("remote Acquire after daemon crash with live reverse expected cleanup_pending, got %v", err)
	}
	if _, err := localMgr.Acquire(ctx, localEnv, slot.AcquireOptions{
		Platform: slot.PlatformAndroid,
		Serial:   "SER1",
		Owner:    "local-dev",
		BindPID:  &bindPID,
		TTL:      5 * time.Minute,
	}); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("local Acquire after daemon crash with live reverse expected cleanup_pending, got %v", err)
	}

	// Clearing cleanup_pending while device still has port 8085 MUST fail closed.
	if err := d2.ClearCleanupPending(ctx, "SER1"); envelope.As(err).Code != envelope.CodeCleanupPending {
		t.Fatalf("ClearCleanupPending with live device reverse expected cleanup_pending, got %v", err)
	}

	// Remove orphaned reverse on device -> ClearCleanupPending succeeds -> new remote grant succeeds with fence > gCrash.
	fakeADB.ClearReverses()
	if err := d2.ClearCleanupPending(ctx, "SER1"); err != nil {
		t.Fatalf("ClearCleanupPending after device cleanup: %v", err)
	}
	gAfter, err := rc2.Acquire(ctx, d2.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	})
	if err != nil {
		t.Fatalf("remote Acquire after ClearCleanupPending: %v", err)
	}
	if gAfter.Ticket.Fence <= gCrash.Ticket.Fence {
		t.Fatalf("post-crash fence %d must strictly exceed crashed lease fence %d", gAfter.Ticket.Fence, gCrash.Ticket.Fence)
	}
}

func TestApprovalRevalidatesPolicyAndAbsoluteDeadline(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
	})
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-dyn",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-dyn", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. S2-02 (executor downgrade between offer and approve):
	//    Start two device-code offers while exec-dyn is isolated_network (240s TTL, full rights).
	chDowngradeNoConfirm, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-dyn",
		Profile:     adbproto.ProfileFull,
		TTLSec:      240,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode downgrade #1: %v", err)
	}
	defer chDowngradeNoConfirm.Close()
	chDowngradeWithConfirm, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-dyn",
		Profile:     adbproto.ProfileFull,
		TTLSec:      240,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode downgrade #2: %v", err)
	}
	defer chDowngradeWithConfirm.Close()

	// Before owner approves, operator downgrades exec-dyn to shared_uid (MaxTTLSec=30).
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:         "exec-dyn",
		Trust:        isolation.TrustSharedUID,
		Slots:        []string{"SER1"},
		MaxTTLSec:    30,
		SharedUIDAck: validSharedUIDAck("exec-dyn", []string{"SER1"}),
	}); err != nil {
		t.Fatalf("downgrade exec-dyn: %v", err)
	}

	// Approving either stale offer MUST fail closed (superseded) both without AND with ConfirmFullRights=true!
	for _, tc := range []struct {
		ch          *provider.DeviceCodeChallenge
		confirmFull bool
	}{
		{chDowngradeNoConfirm, false},
		{chDowngradeWithConfirm, true},
	} {
		if _, err := rig.daemon.Approve(provider.ApprovalOptions{
			RequestID:         tc.ch.RequestID,
			Code:              tc.ch.Code,
			Approver:          "owner-alice",
			ConfirmFullRights: tc.confirmFull,
		}); envelope.As(err).Code != envelope.CodeSuperseded {
			t.Fatalf("approve after executor downgrade (confirmFull=%v) expected superseded, got %v", tc.confirmFull, err)
		}
		if _, _, err := tc.ch.PollOnce(ctx); err == nil {
			t.Fatalf("caller poll after superseded offer (confirmFull=%v) must not succeed", tc.confirmFull)
		}
	}

	// 2. S2-02 (principal key rotation between offer and approve):
	//    Re-enroll exec-dyn as isolated_network, start verified principal offer as alice,
	//    rotate alice's public key on the host store -> Approve MUST fail closed with superseded!
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-dyn",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-dyn", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}
	chRotated, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       rig.brokerURL,
		TargetHost:      rig.daemon.HostID(),
		ExpectedHostPub: rig.daemon.HostPubKey(),
		Principal:       "alice",
		PrivKey:         rig.alicePriv,
		Slot:            "SER1",
		Executor:        "exec-dyn",
		Profile:         adbproto.ProfileFull,
		TTLSec:          240,
		OneShotExec:     true,
		Now:             rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode principal rotation: %v", err)
	}
	defer chRotated.Close()

	newAlicePub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rig.daemon.Store().EnrollPrincipal("alice", newAlicePub, "owner-alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: chRotated.RequestID,
		Code:      chRotated.Code,
		Approver:  "owner-alice",
	}); envelope.As(err).Code != envelope.CodeSuperseded {
		t.Fatalf("approve after principal key rotation expected superseded, got %v", err)
	}
	// Restore alice's original key for subsequent steps.
	if _, err := rig.daemon.Store().EnrollPrincipal("alice", rig.alicePub, "owner-alice"); err != nil {
		t.Fatal(err)
	}

	// 3. S2-03 (authoritative absolute deadline):
	//    Offer starts at T0 with 240s TTL -> Deadline = T0 + 240s.
	//    Clock advances 60s before approval -> minted ticket ExpiresAtUnix MUST equal T0 + 240s (NOT T0 + 300s!).
	t0 := rig.clock.Now()
	wantDeadline := t0.Add(240 * time.Second).Unix()
	chDeadline, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-dyn",
		Profile:     adbproto.ProfileFull,
		TTLSec:      240,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode deadline: %v", err)
	}
	defer chDeadline.Close()

	rig.clock.Advance(60 * time.Second)
	appDeadline, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: chDeadline.RequestID,
		Code:      chDeadline.Code,
		Approver:  "owner-alice",
	})
	if err != nil {
		t.Fatalf("approve delayed offer: %v", err)
	}
	tkDeadline, err := chDeadline.Wait(ctx)
	if err != nil {
		t.Fatalf("wait delayed ticket: %v", err)
	}
	if tkDeadline.ExpiresAtUnix != wantDeadline {
		t.Fatalf("ticket ExpiresAtUnix drifted past approved deadline: want %d got %d", wantDeadline, tkDeadline.ExpiresAtUnix)
	}

	// Open a reverse port on this incumbent so replacing it triggers the reverse kill hook!
	sessInc, err := chDeadline.ConnectTunnel(ctx, tkDeadline, tunnel.MuxConfig{Now: rig.clock.Now})
	if err != nil {
		t.Fatalf("connect incumbent: %v", err)
	}
	defer sessInc.Close()
	if err := sessInc.OpenReverse(ctx, 8086, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
		t.Fatalf("OpenReverse 8086: %v", err)
	}

	// 4. S2-03 (expiry while incumbent revocation barrier runs):
	//    Start replacement offer with 120s TTL; during incumbent reverse kill, advance clock by 150s.
	//    Approve MUST fail closed with device_code_expired and issue ZERO new ticket!
	chExpireBarrier, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:      rig.brokerURL,
		TargetHost:     rig.daemon.HostID(),
		Slot:           "SER1",
		Executor:       "exec-dyn",
		Profile:        adbproto.ProfileFull,
		TTLSec:         120,
		OneShotExec:    true,
		ReplaceLeaseID: appDeadline.LeaseID,
		ReplaceFence:   appDeadline.Fence,
		Now:            rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode barrier expiry: %v", err)
	}
	defer chExpireBarrier.Close()

	var advanced atomic.Bool
	rig.adb.mu.Lock()
	rig.adb.onReverseKill = func() {
		if advanced.CompareAndSwap(false, true) {
			rig.clock.Advance(150 * time.Second)
		}
	}
	rig.adb.mu.Unlock()
	t.Cleanup(func() {
		rig.adb.mu.Lock()
		rig.adb.onReverseKill = nil
		rig.adb.mu.Unlock()
	})

	if _, err := rig.daemon.Approve(provider.ApprovalOptions{
		RequestID: chExpireBarrier.RequestID,
		Code:      chExpireBarrier.Code,
		Approver:  "owner-alice",
	}); envelope.As(err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("approve expiring during barrier expected device_code_expired, got %v", err)
	}
	if _, _, err := chExpireBarrier.PollOnce(ctx); err == nil {
		t.Fatalf("caller poll must fail after barrier-expired approval")
	}
	if st := rig.daemon.Status(ctx); len(st.ActiveLeases) != 0 {
		t.Fatalf("expected zero active leases after barrier expiry refusal, got %+v", st.ActiveLeases)
	}
}

func TestMandatoryAuditFailureRollsBackGrantAndEnrollment(t *testing.T) {
	rig := newTestRig(t, []provider.HostSlot{
		{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
	})
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Start a valid device-code request BEFORE sabotaging audit.jsonl.
	ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:   rig.brokerURL,
		TargetHost:  rig.daemon.HostID(),
		Slot:        "SER1",
		Executor:    "exec-iso",
		Profile:     adbproto.ProfileFull,
		TTLSec:      180,
		OneShotExec: true,
		Now:         rig.clock.Now,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode: %v", err)
	}
	defer ch.Close()

	// Replace audit.jsonl with a directory so every audit append fails deterministically.
	auditPath := provider.AuditLogPath(rig.stateDir)
	_ = os.Remove(auditPath)
	if err := os.Mkdir(auditPath, 0o700); err != nil {
		t.Fatalf("replace audit.jsonl with dir: %v", err)
	}

	// 1. EnrollExecutor MUST fail closed and MUST NOT persist the new executor!
	if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-unlogged",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-unlogged", isolation.TrustIsolatedNetwork),
	}); envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("EnrollExecutor with unwritable audit log expected internal error, got %v", err)
	}
	if _, ok := rig.daemon.Store().LookupExecutor("exec-unlogged"); ok {
		t.Fatalf("failed EnrollExecutor persisted exec-unlogged despite audit log failure")
	}

	// 2. Host approve via control socket MUST fail closed, roll back active lease & disk lease,
	//    and leave zero usable grant for caller!
	pResp, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "prompt", RequestID: ch.RequestID,
	})
	if err != nil {
		t.Fatalf("prompt before audit failure test: %v", err)
	}
	var pAudit provider.PendingApproval
	if err := json.Unmarshal(pResp.Data, &pAudit); err != nil || pAudit.PromptToken == "" {
		t.Fatalf("decode prompt token: %+v err=%v", pAudit, err)
	}
	if _, err := provider.CallHostControl(ctx, rig.daemon.ControlSocketPath(), provider.HostControlReq{
		Op: "approve", RequestID: ch.RequestID, Code: ch.Code, PromptToken: pAudit.PromptToken, Approver: "owner-alice",
	}); envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("Approve with unwritable audit log expected internal error, got %v", err)
	}
	if st := rig.daemon.Status(ctx); len(st.ActiveLeases) != 0 {
		t.Fatalf("expected rollback to leave 0 active leases, got %+v", st.ActiveLeases)
	}
	if _, exists, err := store.ReadLeaseRaw(rig.stateDir, "SER1"); err != nil || exists {
		t.Fatalf("expected rollback to delete persisted lease record: exists=%v err=%v", exists, err)
	}
	if tk, ready, err := ch.PollOnce(ctx); err == nil && (ready || tk != nil) {
		t.Fatalf("caller must not receive a ticket after audit-failed approve: tk=%v ready=%v", tk, ready)
	}

	// 3. Authenticated Acquire MUST also fail closed and roll back cleanly!
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       rig.brokerURL,
		Principal:       "alice",
		PrivKey:         rig.alicePriv,
		ExpectedHostPub: rig.daemon.HostPubKey(),
		Now:             rig.clock.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	if _, err := rc.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 120,
	}); envelope.As(err).Code != envelope.CodeInternal {
		t.Fatalf("Acquire with unwritable audit log expected internal error, got %v", err)
	}
	if st := rig.daemon.Status(ctx); len(st.ActiveLeases) != 0 {
		t.Fatalf("expected rollback after audit-failed Acquire to leave 0 active leases, got %+v", st.ActiveLeases)
	}
	if _, exists, err := store.ReadLeaseRaw(rig.stateDir, "SER1"); err != nil || exists {
		t.Fatalf("expected rollback after audit-failed Acquire to delete persisted lease record: exists=%v err=%v", exists, err)
	}
}

func TestConcurrentRenewRaceAndConnPerStreamAcrossExpiry(t *testing.T) {
	modes := []struct {
		name string
		mode tunnel.MuxMode
	}{
		{"yamux", tunnel.MuxYamux},
		{"conn_per_stream", tunnel.MuxConnPerStream},
	}
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTestRig(t, []provider.HostSlot{
				{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
			})
			if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
				Name:            "exec-iso",
				Trust:           isolation.TrustIsolatedNetwork,
				IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
			}); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			alice, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
				BrokerURL:       rig.brokerURL,
				Principal:       "alice",
				PrivKey:         rig.alicePriv,
				ExpectedHostPub: rig.daemon.HostPubKey(),
				Now:             rig.clock.Now,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer alice.Close()

			// Acquire a short 30s lease and connect using tc.mode.
			g, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
				Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 30, MuxMode: tc.mode,
			})
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			sess, err := alice.ConnectTunnel(ctx, g.Ticket, tunnel.MuxConfig{
				Mode: tc.mode,
				Now:  rig.clock.Now,
			})
			if err != nil {
				t.Fatalf("ConnectTunnel(%s): %v", tc.name, err)
			}
			defer sess.Close()

			if out, err := runShellEcho(ctx, sess, "before-renew"); err != nil || out != "before-renew" {
				t.Fatalf("initial echo (%s): out=%q err=%v", tc.name, out, err)
			}

			// Hammer Status, ListSlots, live stream I/O, and RenewSession concurrently under -race (S2-06).
			var wg sync.WaitGroup
			stopHammer := make(chan struct{})
			errCh := make(chan error, 8)
			wg.Add(3)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopHammer:
						return
					default:
						_ = rig.daemon.Status(ctx)
					}
				}
			}()
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopHammer:
						return
					default:
						_, _, _ = alice.ListSlots(ctx)
					}
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < 6; i++ {
					if out, err := runShellEcho(ctx, sess, "during-renew"); err != nil || out != "during-renew" {
						errCh <- fmt.Errorf("concurrent echo #%d: out=%q err=%v", i, out, err)
						return
					}
				}
			}()

			// Renew to 120s TTL (new expiry = T0 + 120s) while Status/ListSlots/I/O run!
			ren, err := alice.RenewSession(ctx, sess, rig.daemon.HostID(), 120)
			if err != nil {
				close(stopHammer)
				wg.Wait()
				t.Fatalf("RenewSession (%s): %v", tc.name, err)
			}
			if ren.Ticket.ExpiresAtUnix <= g.Ticket.ExpiresAtUnix {
				t.Fatalf("renewed expiry did not advance: old=%d new=%d", g.Ticket.ExpiresAtUnix, ren.Ticket.ExpiresAtUnix)
			}
			close(stopHammer)
			wg.Wait()
			close(errCh)
			for e := range errCh {
				t.Fatal(e)
			}

			// Advance fake clock by 60s (PAST the original 30s ticket expiry, BEFORE renewed 120s expiry).
			// New streams MUST succeed on BOTH yamux AND conn-per-stream (S2-07)!
			rig.clock.Advance(60 * time.Second)
			if out, err := runShellEcho(ctx, sess, "past-original-expiry"); err != nil || out != "past-original-expiry" {
				t.Fatalf("echo past original expiry (%s) failed: out=%q err=%v", tc.name, out, err)
			}

			// Advance fake clock another 90s (T0 + 150s > renewed 120s expiry).
			// New streams MUST fail closed on BOTH yamux AND conn-per-stream!
			rig.clock.Advance(90 * time.Second)
			if out, err := runShellEcho(ctx, sess, "past-renewed-expiry"); err == nil {
				t.Fatalf("echo past renewed expiry (%s) unexpectedly succeeded: out=%q", tc.name, out)
			}
		})
	}
}

func TestCleanRevocationWithActiveReverseRetiresJournalAndAllowsReuse(t *testing.T) {
	t.Run("CleanReleaseWithActiveReverse", func(t *testing.T) {
		rig := newTestRig(t, []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		})
		if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
			Name:            "exec-iso",
			Trust:           isolation.TrustIsolatedNetwork,
			IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
		}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		alice, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
			BrokerURL:       rig.brokerURL,
			Principal:       "alice",
			PrivKey:         rig.alicePriv,
			ExpectedHostPub: rig.daemon.HostPubKey(),
			Now:             rig.clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()

		// Acquire lease, connect tunnel, and leave an ACTIVE reverse port open.
		g1, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
			Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 300,
		})
		if err != nil {
			t.Fatalf("acquire g1: %v", err)
		}
		sess1, err := alice.ConnectTunnel(ctx, g1.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
		if err != nil {
			t.Fatalf("connect g1: %v", err)
		}
		defer sess1.Close()
		if err := sess1.OpenReverse(ctx, 8091, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
			t.Fatalf("OpenReverse 8091: %v", err)
		}

		// Confirm write-ahead journal recorded tcp:8091 on disk.
		recBefore, exists, err := store.ReadLeaseRaw(rig.stateDir, "SER1")
		if err != nil || !exists || len(recBefore.ReverseTargets) != 1 || recBefore.ReverseTargets[0].Port != 8091 {
			t.Fatalf("expected persisted ReverseTargets=[8091] before release, got exists=%v rec=%+v err=%v", exists, recBefore, err)
		}

		// Release directly WITHOUT calling CloseReverse first: Revoke must kill
		// tcp:8091, confirm via reverse:list-forward, retire the journal entry,
		// and delete leases/SER1.json so the slot is immediately reusable!
		relResp, err := alice.Release(ctx, rig.daemon.HostID(), "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence)
		if err != nil || !relResp.Released {
			t.Fatalf("release with active reverse failed: resp=%+v err=%v", relResp, err)
		}

		// 1. Device read-back MUST be clean.
		if err := adbbridge.VerifyDeviceReverseClean(ctx, rig.adb.Dialer(), "SER1"); err != nil {
			t.Fatalf("device reverse read-back not clean after release: %v", err)
		}
		// 2. Journal record MUST be deleted and cleanup_pending MUST be empty.
		if recAfter, existsAfter, err := store.ReadLeaseRaw(rig.stateDir, "SER1"); err != nil || existsAfter {
			t.Fatalf("expected lease record deleted after clean release, got exists=%v rec=%+v err=%v", existsAfter, recAfter, err)
		}
		if pend, err := store.ReadEffectiveCleanupPending(rig.stateDir, rig.clock.Now(), nil); err != nil || len(pend) != 0 {
			t.Fatalf("expected zero cleanup_pending after clean release, got pend=%+v err=%v", pend, err)
		}

		// 3. Subsequent remote Acquire MUST succeed immediately with strictly higher fence.
		g2, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
			Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 300,
		})
		if err != nil {
			t.Fatalf("reuse acquire after clean release with active reverse failed: %v", err)
		}
		if g2.Ticket.Fence <= g1.Ticket.Fence {
			t.Fatalf("fence did not strictly advance: g1=%d g2=%d", g1.Ticket.Fence, g2.Ticket.Fence)
		}
		sess2, err := alice.ConnectTunnel(ctx, g2.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
		if err != nil {
			t.Fatalf("connect g2: %v", err)
		}
		defer sess2.Close()
		if out, err := runShellEcho(ctx, sess2, "reuse-after-release"); err != nil || out != "reuse-after-release" {
			t.Fatalf("g2 shell echo failed: out=%q err=%v", out, err)
		}
	})

	t.Run("CleanTakeoverWithActiveReverse", func(t *testing.T) {
		rig := newTestRig(t, []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true},
		})
		if _, err := rig.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
			Name:            "exec-iso",
			Trust:           isolation.TrustIsolatedNetwork,
			IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
		}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		alice, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
			BrokerURL:       rig.brokerURL,
			Principal:       "alice",
			PrivKey:         rig.alicePriv,
			ExpectedHostPub: rig.daemon.HostPubKey(),
			Now:             rig.clock.Now,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer alice.Close()

		// Acquire g1 and open active reverse port 8092 (leaving it active!).
		g1, err := alice.Acquire(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
			Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 300,
		})
		if err != nil {
			t.Fatalf("acquire g1: %v", err)
		}
		sess1, err := alice.ConnectTunnel(ctx, g1.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
		if err != nil {
			t.Fatalf("connect g1: %v", err)
		}
		defer sess1.Close()
		if err := sess1.OpenReverse(ctx, 8092, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
			t.Fatalf("OpenReverse 8092: %v", err)
		}

		rec1, exists, err := store.ReadLeaseRaw(rig.stateDir, "SER1")
		if err != nil || !exists || len(rec1.ReverseTargets) != 1 || rec1.ReverseTargets[0].Port != 8092 {
			t.Fatalf("expected persisted ReverseTargets=[8092] before takeover, got exists=%v rec=%+v err=%v", exists, rec1, err)
		}

		// Clean generation-named Takeover while g1 still has active reverse port 8092!
		g2, err := alice.Takeover(ctx, rig.daemon.HostID(), provider.SignedControlRequest{
			Slot:           "SER1",
			Executor:       "exec-iso",
			Profile:        adbproto.ProfileFull,
			ReplaceLeaseID: g1.Ticket.LeaseID,
			ReplaceFence:   g1.Ticket.Fence,
			TTLSec:         300,
		})
		if err != nil {
			t.Fatalf("clean takeover with active reverse failed: %v", err)
		}
		if g2.Ticket.Fence <= g1.Ticket.Fence {
			t.Fatalf("takeover fence did not advance: g1=%d g2=%d", g1.Ticket.Fence, g2.Ticket.Fence)
		}

		// 1. Device read-back MUST confirm g1's tcp:8092 was removed.
		if err := adbbridge.VerifyDeviceReverseClean(ctx, rig.adb.Dialer(), "SER1"); err != nil {
			t.Fatalf("device reverse read-back not clean after takeover: %v", err)
		}
		// 2. Persisted pool record MUST belong to g2 with zero stale reverse targets or cleanup_pending.
		rec2, exists2, err := store.ReadLeaseRaw(rig.stateDir, "SER1")
		if err != nil || !exists2 {
			t.Fatalf("expected persisted g2 lease record, got exists=%v err=%v", exists2, err)
		}
		if rec2.LeaseID != g2.Ticket.LeaseID || rec2.Fence != g2.Ticket.Fence || len(rec2.ReverseTargets) != 0 || rec2.CleanupPending {
			t.Fatalf("unexpected persisted record after clean takeover: %+v", rec2)
		}
		// 3. Incumbent sess1 MUST be dead while g2 runs shell + can even re-open port 8092!
		if _, err := runShellEcho(ctx, sess1, "incumbent-dead"); err == nil {
			t.Fatalf("incumbent sess1 unexpectedly survived takeover")
		}
		sess2, err := alice.ConnectTunnel(ctx, g2.Ticket, tunnel.MuxConfig{Now: rig.clock.Now})
		if err != nil {
			t.Fatalf("connect g2: %v", err)
		}
		defer sess2.Close()
		if out, err := runShellEcho(ctx, sess2, "takeover-ok"); err != nil || out != "takeover-ok" {
			t.Fatalf("g2 shell echo failed: out=%q err=%v", out, err)
		}
		if err := sess2.OpenReverse(ctx, 8092, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
			t.Fatalf("g2 re-OpenReverse 8092 failed: %v", err)
		}
		// Cleanly release g2 (which also has active port 8092!) and confirm complete retirement.
		if _, err := alice.Release(ctx, rig.daemon.HostID(), "SER1", g2.Ticket.LeaseID, g2.Ticket.Fence); err != nil {
			t.Fatalf("release g2 with active reverse 8092 failed: %v", err)
		}
		if err := adbbridge.VerifyDeviceReverseClean(ctx, rig.adb.Dialer(), "SER1"); err != nil {
			t.Fatalf("device reverse read-back after g2 release: %v", err)
		}
		if _, existsAfter, err := store.ReadLeaseRaw(rig.stateDir, "SER1"); err != nil || existsAfter {
			t.Fatalf("expected lease record deleted after g2 release, got exists=%v err=%v", existsAfter, err)
		}
	})
}
