package provider_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

// Lease-expiry ownership (Goal 03): the provider daemon tears down exactly one
// expired lease generation on its own, with no further request, and a late
// callback of an old generation never touches its successor.

// routeObserver counts caller→host routed control requests at the broker, so a
// test can prove that no request reached the host after a grant.
type routeObserver struct{ c2h atomic.Int64 }

func (o *routeObserver) OnDataFrame(string, string, string, []byte) ([]byte, bool) {
	return nil, false
}

func (o *routeObserver) OnControlRoute(direction string, _ *relayproto.ControlMessage) {
	if direction == "c2h" {
		o.c2h.Add(1)
	}
}

type expiryRig struct {
	now       func() time.Time
	clock     *fakeClock // nil when the rig runs on the real clock
	adb       *fakeADBUpstream
	broker    *broker.Server
	brokerURL string
	daemon    *provider.Daemon
	stateDir  string
	routes    *routeObserver
	// controlDials counts WebSocket dials of the broker control endpoint, by
	// the host and by callers; a dropped and re-dialed control connection
	// shows up as an extra dial.
	controlDials *atomic.Int64
	keys         map[string]ed25519.PrivateKey
}

// newExpiryRig starts a mock broker and a provider daemon whose expiry
// machinery is enabled (DisableExpiryTimer false), unlike newTestRig. clock nil
// runs everything on the real clock.
func newExpiryRig(t *testing.T, clock *fakeClock, serials ...string) *expiryRig {
	t.Helper()
	now := time.Now
	if clock != nil {
		now = clock.Now
	}
	fakeADB := startFakeADBUpstream(t)
	routes := &routeObserver{}
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", Now: now, Observer: routes})
	if err != nil {
		t.Fatalf("broker.NewServer: %v", err)
	}
	controlDials := &atomic.Int64{}
	mux := http.NewServeMux()
	mux.Handle("/slot/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/slot/v1/control" {
			controlDials.Add(1)
		}
		bs.Handler().ServeHTTP(w, req)
	}))
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})

	slots := make([]provider.HostSlot, 0, len(serials))
	for _, s := range serials {
		slots = append(slots, provider.HostSlot{Serial: s, Platform: "android", Kind: "physical", Online: true})
	}
	stateDir := shortTempDir(t, "ds-exp-")
	d, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:         stateDir,
		HostID:           "mac-mini-01",
		BrokerURL:        ts.URL + "/slot",
		DialUpstream:     fakeADB.Dialer(),
		Slots:            slots,
		Now:              now,
		ReconnectBackoff: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewDaemon: %v", err)
	}
	keys := map[string]ed25519.PrivateKey{}
	for _, principal := range []string{"alice", "bob"} {
		pub, priv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Store().EnrollPrincipal(principal, pub, "owner-alice"); err != nil {
			t.Fatal(err)
		}
		keys[principal] = priv
	}
	if _, err := d.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:            "exec-iso",
		Trust:           isolation.TrustIsolatedNetwork,
		IsolationReport: provenReport("exec-iso", isolation.TrustIsolatedNetwork),
	}); err != nil {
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
	return &expiryRig{
		now: now, clock: clock, adb: fakeADB, broker: bs, brokerURL: ts.URL + "/slot",
		daemon: d, stateDir: stateDir, routes: routes, controlDials: controlDials, keys: keys,
	}
}

func (r *expiryRig) dial(t *testing.T, principal string) *provider.RemoteClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       r.brokerURL,
		Principal:       principal,
		PrivKey:         r.keys[principal],
		ExpectedHostPub: r.daemon.HostPubKey(),
		Now:             r.now,
	})
	if err != nil {
		t.Fatalf("DialRemoteClient(%s): %v", principal, err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return rc
}

// grantAttached acquires serial for rc and attaches a relay tunnel session.
func (r *expiryRig) grantAttached(t *testing.T, ctx context.Context, rc *provider.RemoteClient, serial string, ttlSec int) (*provider.LeaseGrantResponse, *tunnel.RemoteSession) {
	t.Helper()
	g, err := rc.Acquire(ctx, r.daemon.HostID(), provider.SignedControlRequest{
		Slot: serial, Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: ttlSec,
	})
	if err != nil {
		t.Fatalf("acquire %s: %v", serial, err)
	}
	sess, err := rc.ConnectTunnel(ctx, g.Ticket, tunnel.MuxConfig{Now: r.now})
	if err != nil {
		t.Fatalf("connect %s: %v", serial, err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return g, sess
}

// brokerSlotState is the slot state the host last announced to the broker,
// read from the broker's own table (no request reaches the host).
func (r *expiryRig) brokerSlotState(serial string) string {
	for _, h := range r.broker.StatusSnapshot().Hosts {
		for _, s := range h.Slots {
			if s.Serial == serial {
				return s.State
			}
		}
	}
	return ""
}

func (r *expiryRig) leaseFile(t *testing.T, serial string) (store.LeaseRecord, bool) {
	t.Helper()
	rec, ok, err := store.ReadLeaseRaw(r.stateDir, serial)
	if err != nil {
		t.Fatalf("read lease file %s: %v", serial, err)
	}
	return rec, ok
}

func (r *expiryRig) leaseFileBytes(t *testing.T, serial string) []byte {
	t.Helper()
	raw, err := os.ReadFile(store.LeaseFile(r.stateDir, serial))
	if err != nil {
		t.Fatalf("read lease file %s: %v", serial, err)
	}
	return raw
}

func (r *expiryRig) marker(t *testing.T, serial string) bool {
	t.Helper()
	pending, err := store.ReadCleanupPending(r.stateDir)
	if err != nil {
		t.Fatalf("read cleanup_pending: %v", err)
	}
	_, ok := pending[serial]
	return ok
}

func (r *expiryRig) fence(t *testing.T, serial string) uint64 {
	t.Helper()
	f, err := store.ReadFence(r.stateDir, serial)
	if err != nil {
		t.Fatalf("read fence %s: %v", serial, err)
	}
	return f
}

// codeOf is the envelope code of err, or "" when err is nil.
func codeOf(err error) envelope.Code {
	if err == nil {
		return ""
	}
	return envelope.As(err).Code
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// waitUntil polls cond every 10ms until it holds or timeout elapses, and
// returns how long it took.
func waitUntil(timeout time.Duration, cond func() bool) (time.Duration, bool) {
	start := time.Now()
	for {
		if cond() {
			return time.Since(start), true
		}
		if time.Since(start) >= timeout {
			return time.Since(start), false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// catRoundTrip writes msg on a long-lived shell:cat stream and reads it back.
func catRoundTrip(st io.ReadWriter, msg string) error {
	if _, err := io.WriteString(st, msg); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(st, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return envelope.New(envelope.CodeInternal, "cat echoed %q, want %q", buf, msg)
	}
	return nil
}

// expiryScenario holds two leases on distinct slots: A (short, alice) expires,
// B (long, bob) must survive A's teardown untouched.
type expiryScenario struct {
	alice        *provider.RemoteClient
	a, b         *provider.LeaseGrantResponse
	sessA, sessB *tunnel.RemoteSession
	catB         io.ReadWriteCloser
	fileB        []byte
	routesAfter  int64
	dialsAfter   int64
}

// startTwoLeases grants B then A, attaches both, opens a long-lived stream on
// B, and makes every control request before A's deadline. After it returns, no
// request is sent to the host until A has been observed torn down.
func (r *expiryRig) startTwoLeases(t *testing.T, ctx context.Context, ttlA, ttlB int) *expiryScenario {
	t.Helper()
	bob := r.dial(t, "bob")
	alice := r.dial(t, "alice")
	b, sessB := r.grantAttached(t, ctx, bob, "SER-B", ttlB)
	catB, err := sessB.OpenService(ctx, "shell:cat")
	if err != nil {
		t.Fatalf("open shell:cat on B: %v", err)
	}
	t.Cleanup(func() { _ = catB.Close() })
	if err := catRoundTrip(catB, "b-before"); err != nil {
		t.Fatalf("B stream before A expiry: %v", err)
	}
	a, sessA := r.grantAttached(t, ctx, alice, "SER-A", ttlA)
	if _, ok := waitUntil(2*time.Second, func() bool {
		return r.brokerSlotState("SER-A") == "leased" && r.brokerSlotState("SER-B") == "leased"
	}); !ok {
		t.Fatalf("broker never saw both slots leased: A=%q B=%q", r.brokerSlotState("SER-A"), r.brokerSlotState("SER-B"))
	}
	return &expiryScenario{
		alice: alice,
		a:     a, b: b, sessA: sessA, sessB: sessB, catB: catB,
		fileB:       r.leaseFileBytes(t, "SER-B"),
		routesAfter: r.routes.c2h.Load(),
		dialsAfter:  r.controlDials.Load(),
	}
}

// assertATornDownAlone waits up to timeout for A's generation to be torn down
// with no request, then checks every observable of A and of B.
func (r *expiryRig) assertATornDownAlone(t *testing.T, ctx context.Context, sc *expiryScenario, timeout time.Duration) time.Duration {
	t.Helper()
	took, ok := waitUntil(timeout, func() bool {
		_, hasFile := r.leaseFile(t, "SER-A")
		return isClosed(sc.sessA.Done()) && !hasFile && r.brokerSlotState("SER-A") == "free"
	})
	_, hasFileA := r.leaseFile(t, "SER-A")
	if !ok {
		t.Errorf("lease A not torn down %v after its deadline with no request: socket_eof=%v lease_file_present=%v broker_state=%q",
			took, isClosed(sc.sessA.Done()), hasFileA, r.brokerSlotState("SER-A"))
	} else {
		t.Logf("lease A torn down %v after observation began", took.Round(time.Millisecond))
	}
	if got := r.routes.c2h.Load(); got != sc.routesAfter {
		t.Errorf("caller→host control requests after the grant = %d, want 0", got-sc.routesAfter)
	}
	if got := r.fence(t, "SER-A"); got != sc.a.Ticket.Fence {
		t.Errorf("fence A after teardown = %d, want kept at %d", got, sc.a.Ticket.Fence)
	}
	if r.marker(t, "SER-A") {
		t.Errorf("clean expiry of A parked SER-A as cleanup_pending")
	}

	// B: same file, same fence, same socket; the existing stream and a new stream work.
	if got := r.leaseFileBytes(t, "SER-B"); !bytes.Equal(got, sc.fileB) {
		t.Errorf("lease file B changed during A's teardown:\nbefore %s\nafter  %s", sc.fileB, got)
	}
	if got := r.fence(t, "SER-B"); got != sc.b.Ticket.Fence {
		t.Errorf("fence B = %d, want %d", got, sc.b.Ticket.Fence)
	}
	if isClosed(sc.sessB.Done()) {
		t.Errorf("B's data socket closed during A's teardown")
	}
	if err := catRoundTrip(sc.catB, "b-after"); err != nil {
		t.Errorf("B's existing stream after A's teardown: %v", err)
	}
	if out, err := runShellEcho(ctx, sc.sessB, "b-new"); err != nil || out != "b-new" {
		t.Errorf("B's new stream after A's teardown: out=%q err=%v", out, err)
	}
	if st := r.brokerSlotState("SER-B"); st != "leased" {
		t.Errorf("broker state of B = %q, want leased", st)
	}
	if !r.daemon.ConnectedToBroker() {
		t.Errorf("broker control connection dropped during A's teardown")
	}
	if got := r.controlDials.Load(); got != sc.dialsAfter {
		t.Errorf("broker control WebSocket dialed %d more time(s) during A's teardown, want the original connection kept", got-sc.dialsAfter)
	}
	return took
}

// TestExpiryNormalClockTearsDownOnlyExpiredLease: real clock, two leases on
// distinct slots, no request after the grant. A's socket reaches EOF, its lease
// file goes, its fence stays, and the host announces SER-A free on its own,
// while B keeps working.
func TestExpiryNormalClockTearsDownOnlyExpiredLease(t *testing.T) {
	r := newExpiryRig(t, nil, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 3, 300)
	deadline := time.Unix(sc.a.Ticket.ExpiresAtUnix, 0)
	r.assertATornDownAlone(t, ctx, sc, time.Until(deadline)+5*time.Second)
	t.Logf("A's wall deadline %s; teardown observed %v after it", deadline.Format(time.RFC3339), time.Since(deadline).Round(time.Millisecond))
}

// dirtyPredecessor grants gen1 on SER1 with a live reverse mapping, fails its
// reverse cleanup on release so the slot parks, clears the slot by device
// read-back, and grants gen2. It returns gen1's handle for replaying its late
// callbacks.
func dirtyPredecessor(t *testing.T, ctx context.Context, r *expiryRig, alice *provider.RemoteClient) (*provider.LeaseGrantResponse, provider.LeaseHandle) {
	t.Helper()
	g1, s1 := r.grantAttached(t, ctx, alice, "SER1", 300)
	if err := s1.OpenReverse(ctx, 8093, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
		t.Fatalf("OpenReverse on gen1: %v", err)
	}
	h1 := provider.ActiveLeaseForTest(r.daemon, "SER1")
	if !h1.Valid() {
		t.Fatalf("gen1 not active")
	}
	r.adb.failReverseKill.Store(true)
	if _, err := alice.Release(ctx, r.daemon.HostID(), "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence); codeOf(err) != envelope.CodeCleanupPending {
		t.Fatalf("release with failed reverse cleanup: want cleanup_pending, got %v", err)
	}
	if !r.marker(t, "SER1") {
		t.Fatalf("unproved reverse cleanup did not park SER1")
	}
	r.adb.failReverseKill.Store(false)
	r.adb.ClearReverses()
	if err := r.daemon.ClearCleanupPending(ctx, "SER1"); err != nil {
		t.Fatalf("ClearCleanupPending: %v", err)
	}
	return g1, h1
}

// assertSuccessorUntouched checks gen2's lease file bytes, the absence of a
// marker, gen2's socket and a new stream, and that gen2 stays the active
// generation and can still renew.
func assertSuccessorUntouched(t *testing.T, ctx context.Context, r *expiryRig, rc *provider.RemoteClient, g2 *provider.LeaseGrantResponse, s2 *tunnel.RemoteSession, fileBefore []byte, h2 provider.LeaseHandle) {
	t.Helper()
	if got := r.leaseFileBytes(t, "SER1"); !bytes.Equal(got, fileBefore) {
		t.Errorf("successor lease file changed by a stale callback:\nbefore %s\nafter  %s", fileBefore, got)
	}
	if r.marker(t, "SER1") {
		t.Errorf("stale callback of a superseded generation parked the successor's slot as cleanup_pending")
	}
	if isClosed(s2.Done()) {
		t.Errorf("successor's data socket closed by a stale callback")
	}
	if out, err := runShellEcho(ctx, s2, "successor-alive"); err != nil || out != "successor-alive" {
		t.Errorf("successor stream after stale callbacks: out=%q err=%v", out, err)
	}
	if cur := provider.ActiveLeaseForTest(r.daemon, "SER1"); cur != h2 {
		t.Errorf("successor is no longer the active generation after stale callbacks")
	}
	if _, err := rc.Renew(ctx, r.daemon.HostID(), "SER1", g2.Ticket.LeaseID, g2.Ticket.Fence, 300); err != nil {
		t.Errorf("successor renew after stale callbacks: %v", err)
	}
	if got := r.fence(t, "SER1"); got != g2.Ticket.Fence {
		t.Errorf("fence after stale callbacks = %d, want %d", got, g2.Ticket.Fence)
	}
}

// TestExpiryStaleCallbacksAfterDirtyReplacementLeaveSuccessor (G-b): gen1's
// reverse cleanup could not be proved, the slot was parked, cleared by device
// read-back, and re-leased as gen2. gen1's queued callbacks then fire. They
// must leave gen2's lease file, marker state, and socket untouched.
func TestExpiryStaleCallbacksAfterDirtyReplacementLeaveSuccessor(t *testing.T) {
	r := newExpiryRig(t, newFakeClock(), "SER1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	alice := r.dial(t, "alice")
	g1, h1 := dirtyPredecessor(t, ctx, r, alice)

	// With SER1 cleared and no lease file on disk, gen1's late lease-ended
	// callback and expiry fire must not re-park the slot: gen1 is no longer the
	// active generation, so neither has any effect at all.
	provider.FireLeaseEndedForTest(r.daemon, "SER1", h1)
	if r.marker(t, "SER1") {
		t.Fatalf("gen1's late lease-ended callback re-parked the cleared slot SER1")
	}
	provider.FireExpiryForTest(r.daemon, "SER1", h1)
	if r.marker(t, "SER1") {
		t.Fatalf("gen1's late expiry fire re-parked the cleared slot SER1")
	}

	g2, s2 := r.grantAttached(t, ctx, alice, "SER1", 300)
	if g2.Ticket.Fence <= g1.Ticket.Fence {
		t.Fatalf("successor fence %d not above predecessor %d", g2.Ticket.Fence, g1.Ticket.Fence)
	}
	h2 := provider.ActiveLeaseForTest(r.daemon, "SER1")
	fileBefore := r.leaseFileBytes(t, "SER1")

	provider.FireExpiryForTest(r.daemon, "SER1", h1)
	provider.FireLeaseEndedForTest(r.daemon, "SER1", h1)
	_ = provider.MarkCleanupPendingForTest(r.daemon, "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence, "late gen1 reverse cleanup callback")

	assertSuccessorUntouched(t, ctx, r, alice, g2, s2, fileBefore, h2)
}

// TestExpiryStaleCallbacksAfterCleanTakeoverLeaveSuccessor: a clean
// generation-named takeover replaced gen1 with gen2; gen1's late callbacks must
// not touch gen2.
func TestExpiryStaleCallbacksAfterCleanTakeoverLeaveSuccessor(t *testing.T) {
	r := newExpiryRig(t, newFakeClock(), "SER1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	alice := r.dial(t, "alice")
	g1, _ := r.grantAttached(t, ctx, alice, "SER1", 300)
	h1 := provider.ActiveLeaseForTest(r.daemon, "SER1")
	g2, err := alice.Takeover(ctx, r.daemon.HostID(), provider.SignedControlRequest{
		Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull,
		ReplaceLeaseID: g1.Ticket.LeaseID, ReplaceFence: g1.Ticket.Fence, TTLSec: 300,
	})
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	s2, err := alice.ConnectTunnel(ctx, g2.Ticket, tunnel.MuxConfig{Now: r.now})
	if err != nil {
		t.Fatalf("connect gen2: %v", err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	h2 := provider.ActiveLeaseForTest(r.daemon, "SER1")
	fileBefore := r.leaseFileBytes(t, "SER1")

	provider.FireExpiryForTest(r.daemon, "SER1", h1)
	provider.FireLeaseEndedForTest(r.daemon, "SER1", h1)
	_ = provider.MarkCleanupPendingForTest(r.daemon, "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence, "late gen1 reverse cleanup callback")

	assertSuccessorUntouched(t, ctx, r, alice, g2, s2, fileBefore, h2)
}

// TestExpirySimulatedWakeTearsDownOnlyExpiredLease (G-a, simulated): the wall
// clock jumps past A's deadline in one step, as after a Mac sleeps through it,
// while the timer clock has barely moved. A must still be torn down soon after
// the "wake", with no request, and B must keep working.
func TestExpirySimulatedWakeTearsDownOnlyExpiredLease(t *testing.T) {
	clock := newFakeClock()
	r := newExpiryRig(t, clock, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 300, 3600)

	clock.Advance(301 * time.Second) // simulated sleep across A's 300s deadline
	took := r.assertATornDownAlone(t, ctx, sc, 5*time.Second)
	t.Logf("simulated wake (wall +301s, timer clock held): teardown %v after resume", took.Round(time.Millisecond))
}

// assertAStillActive checks that A's generation survived: lease file present
// with the renewed deadline, socket open, slot leased, and no marker. With
// probeStream it also opens a new stream on A; a test that later relies on the
// scheduler alone leaves it off, because host-side I/O on an expired stream
// revokes the bridge by itself (adbbridge per-frame checks).
func (r *expiryRig) assertAStillActive(t *testing.T, ctx context.Context, sc *expiryScenario, wantExpiresUnix int64, probeStream bool) {
	t.Helper()
	rec, ok := r.leaseFile(t, "SER-A")
	if !ok || rec.LeaseID != sc.a.Ticket.LeaseID || rec.Fence != sc.a.Ticket.Fence || rec.ExpiresEpoch != wantExpiresUnix {
		t.Fatalf("A's lease file = %+v (present=%v), want lease %s fence %d expiring %d", rec, ok, sc.a.Ticket.LeaseID, sc.a.Ticket.Fence, wantExpiresUnix)
	}
	if isClosed(sc.sessA.Done()) {
		t.Fatalf("A's data socket closed before its renewed deadline")
	}
	if st := r.brokerSlotState("SER-A"); st != "leased" {
		t.Fatalf("broker state of A = %q before its renewed deadline, want leased", st)
	}
	if r.marker(t, "SER-A") {
		t.Fatalf("SER-A parked as cleanup_pending before its renewed deadline")
	}
	if !probeStream {
		return
	}
	if out, err := runShellEcho(ctx, sc.sessA, "a-alive"); err != nil || out != "a-alive" {
		t.Fatalf("A's new stream before its renewed deadline: out=%q err=%v", out, err)
	}
}

// TestExpiryRenewRearmsAfterSimulatedSleep (renew re-arm, G-d): the host
// "sleeps" 200s, A renews to 600s, the wall clock then sits past A's original
// deadline but before the renewed one while the scheduler wakes early several
// times. A must survive, then be torn down on its own once the renewed
// deadline passes.
func TestExpiryRenewRearmsAfterSimulatedSleep(t *testing.T) {
	clock := newFakeClock()
	r := newExpiryRig(t, clock, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 300, 3600)

	clock.Advance(200 * time.Second) // simulated sleep shorter than the TTL
	ren, err := sc.alice.RenewSession(ctx, sc.sessA, r.daemon.HostID(), 600)
	if err != nil {
		t.Fatalf("renew A: %v", err)
	}
	if ren.ExpiresAtUnix <= sc.a.Ticket.ExpiresAtUnix {
		t.Fatalf("renew did not extend A: old %d new %d", sc.a.Ticket.ExpiresAtUnix, ren.ExpiresAtUnix)
	}

	clock.Advance(200 * time.Second)    // past the original deadline, before the renewed one
	time.Sleep(2500 * time.Millisecond) // the scheduler wakes early at least twice
	r.assertAStillActive(t, ctx, sc, ren.ExpiresAtUnix, false)

	sc.routesAfter = r.routes.c2h.Load()
	clock.Advance(time.Unix(ren.ExpiresAtUnix, 0).Sub(clock.Now()) + time.Second)
	took := r.assertATornDownAlone(t, ctx, sc, 5*time.Second)
	t.Logf("renewed deadline passed: teardown %v later", took.Round(time.Millisecond))
}

// TestExpiryStaleFireAfterRenewLeavesLease: a scheduler fire queued for A's
// original deadline runs after a renew, once the original deadline has passed.
// It must revalidate the latest deadline and leave A untouched.
func TestExpiryStaleFireAfterRenewLeavesLease(t *testing.T) {
	clock := newFakeClock()
	r := newExpiryRig(t, clock, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 300, 3600)
	h := provider.ActiveLeaseForTest(r.daemon, "SER-A")

	ren, err := sc.alice.RenewSession(ctx, sc.sessA, r.daemon.HostID(), 600)
	if err != nil {
		t.Fatalf("renew A: %v", err)
	}
	clock.Advance(400 * time.Second) // past the original deadline, before the renewed one
	fileBefore := r.leaseFileBytes(t, "SER-A")

	provider.FireExpiryForTest(r.daemon, "SER-A", h)

	if got := r.leaseFileBytes(t, "SER-A"); !bytes.Equal(got, fileBefore) {
		t.Errorf("stale expiry fire changed A's lease file:\nbefore %s\nafter  %s", fileBefore, got)
	}
	if cur := provider.ActiveLeaseForTest(r.daemon, "SER-A"); cur != h {
		t.Errorf("stale expiry fire replaced or removed A's active generation")
	}
	r.assertAStillActive(t, ctx, sc, ren.ExpiresAtUnix, true)
}

// TestExpiryEarlyWakeBeforeWallDeadlineRearms (G-d): A renews to a 2s TTL and
// the wall clock is then held, so every timer wake finds the wall deadline not
// yet reached. Once the wall clock passes the deadline, A must still be torn
// down on its own; an early wake must wait again, not give up.
func TestExpiryEarlyWakeBeforeWallDeadlineRearms(t *testing.T) {
	clock := newFakeClock()
	r := newExpiryRig(t, clock, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 300, 3600)

	ren, err := sc.alice.RenewSession(ctx, sc.sessA, r.daemon.HostID(), 2)
	if err != nil {
		t.Fatalf("renew A to 2s: %v", err)
	}
	time.Sleep(3 * time.Second) // timers due at the 2s deadline fire while the wall clock is held
	r.assertAStillActive(t, ctx, sc, ren.ExpiresAtUnix, false)

	sc.routesAfter = r.routes.c2h.Load()
	clock.Advance(3 * time.Second)
	took := r.assertATornDownAlone(t, ctx, sc, 5*time.Second)
	t.Logf("wall deadline passed after early wakes: teardown %v later", took.Round(time.Millisecond))
}

// TestExpiryUnprovenPoolRecordStillParks: the stale-generation guard skips the
// cleanup_pending marker only for a pool record that proves a successor: a
// well-formed lease id with a fence above the expiring generation's. Any other
// record proves nothing, so an unproved reverse cleanup must still park the
// slot and refuse the next grant.
func TestExpiryUnprovenPoolRecordStillParks(t *testing.T) {
	cases := []struct {
		name string
		rec  func(g *provider.LeaseGrantResponse) store.LeaseRecord
	}{
		{"serial_only", func(*provider.LeaseGrantResponse) store.LeaseRecord {
			return store.LeaseRecord{Serial: "SER1"}
		}},
		{"malformed_lease_id", func(g *provider.LeaseGrantResponse) store.LeaseRecord {
			return store.LeaseRecord{Serial: "SER1", LeaseID: "sl-bad id", Fence: g.Ticket.Fence + 1}
		}},
		{"other_id_same_fence", func(g *provider.LeaseGrantResponse) store.LeaseRecord {
			return store.LeaseRecord{Serial: "SER1", LeaseID: "sl-0000000000000001", Fence: g.Ticket.Fence}
		}},
		{"other_id_older_fence", func(g *provider.LeaseGrantResponse) store.LeaseRecord {
			return store.LeaseRecord{Serial: "SER1", LeaseID: "sl-0000000000000001", Fence: g.Ticket.Fence - 1}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newExpiryRig(t, newFakeClock(), "SER1")
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			alice := r.dial(t, "alice")
			// A first clean lease and release lifts SER1's fence to 2, so an
			// "older" fence below g1's is still a complete record.
			g0, _ := r.grantAttached(t, ctx, alice, "SER1", 300)
			if _, err := alice.Release(ctx, r.daemon.HostID(), "SER1", g0.Ticket.LeaseID, g0.Ticket.Fence); err != nil {
				t.Fatalf("release g0: %v", err)
			}
			g1, s1 := r.grantAttached(t, ctx, alice, "SER1", 300)
			if g1.Ticket.Fence < 2 {
				t.Fatalf("g1 fence = %d, want >= 2", g1.Ticket.Fence)
			}
			if err := s1.OpenReverse(ctx, 8093, func(c io.ReadWriteCloser) { _ = c.Close() }); err != nil {
				t.Fatalf("OpenReverse: %v", err)
			}
			if err := store.WriteLeaseAtomic(r.stateDir, "SER1", tc.rec(g1)); err != nil {
				t.Fatalf("write unproven pool record: %v", err)
			}
			r.adb.failReverseKill.Store(true)
			if _, err := alice.Release(ctx, r.daemon.HostID(), "SER1", g1.Ticket.LeaseID, g1.Ticket.Fence); codeOf(err) != envelope.CodeCleanupPending {
				t.Fatalf("release with failed reverse cleanup: want cleanup_pending, got %v", err)
			}
			if !r.marker(t, "SER1") {
				t.Errorf("unproved reverse cleanup over an unproven pool record did not park SER1")
			}
			if _, err := alice.Acquire(ctx, r.daemon.HostID(), provider.SignedControlRequest{
				Slot: "SER1", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 300,
			}); codeOf(err) != envelope.CodeCleanupPending {
				t.Errorf("acquire on a slot with an unproved reverse cleanup: want cleanup_pending, got %v", err)
			}
		})
	}
}

// TestExpiryPoolLockContentionRetriesRelease: A expires while another process
// holds pool.lock longer than the lock timeout, so the first delete of A's
// lease file fails. The slot must not be announced free while A's record still
// blocks it, and the daemon must finish the delete on its own once the lock is
// free, leaving the slot acquirable and B untouched.
func TestExpiryPoolLockContentionRetriesRelease(t *testing.T) {
	clock := newFakeClock()
	r := newExpiryRig(t, clock, "SER-A", "SER-B")
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	sc := r.startTwoLeases(t, ctx, 300, 3600)

	held, err := lock.Acquire(ctx, r.stateDir, lock.DefaultTimeout)
	if err != nil {
		t.Fatalf("hold pool.lock: %v", err)
	}
	clock.Advance(301 * time.Second)
	if _, ok := waitUntil(5*time.Second, func() bool { return isClosed(sc.sessA.Done()) }); !ok {
		_ = held.Release()
		t.Fatalf("A's session was not revoked after its deadline")
	}
	time.Sleep(lock.DefaultTimeout + 1500*time.Millisecond) // the first delete times out on pool.lock
	if _, ok := r.leaseFile(t, "SER-A"); !ok {
		_ = held.Release()
		t.Fatalf("A's lease file was deleted while pool.lock was held")
	}
	if st := r.brokerSlotState("SER-A"); st == "free" {
		t.Errorf("SER-A announced free while its expired lease record still blocks it")
	}
	_ = held.Release()

	took := r.assertATornDownAlone(t, ctx, sc, 10*time.Second)
	t.Logf("after pool.lock was released: A's record settled %v later", took.Round(time.Millisecond))
	g, err := sc.alice.Acquire(ctx, r.daemon.HostID(), provider.SignedControlRequest{
		Slot: "SER-A", Executor: "exec-iso", Profile: adbproto.ProfileFull, TTLSec: 300,
	})
	if err != nil {
		t.Fatalf("acquire SER-A after its record settled: %v", err)
	}
	if g.Ticket.Fence <= sc.a.Ticket.Fence {
		t.Errorf("fence after re-acquire = %d, want above %d", g.Ticket.Fence, sc.a.Ticket.Fence)
	}
}
