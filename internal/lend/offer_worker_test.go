package lend_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/store"
	"github.com/loaful/device-slot/internal/tunnel"
)

const offerSerial = "USB-OFFER-1"

type offerHarness struct {
	t         *testing.T
	stateDir  string
	brokerURL string
	broker    atomic.Pointer[restartableBroker]
	upstream  *fakeWorkerUpstream
	clockOff  atomic.Int64 // nanoseconds added to the worker's wall clock
	monoOff   atomic.Int64 // nanoseconds added to the worker's monotonic clock
	monoBase  time.Time
	revokeMu  sync.Mutex
	revoke    func(envelope.Code) error
	devices   func() []lend.DeviceOption
	line      atomic.Pointer[badLine] // what is wrong with the way to the broker
}

func newOfferHarness(t *testing.T) *offerHarness {
	t.Helper()
	h := &offerHarness{t: t, stateDir: t.TempDir(), monoBase: time.Now()}
	h.restartBroker()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next := h.broker.Load().h
		if l := h.line.Load(); l != nil {
			l.serve(w, r, next)
			return
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		_ = h.broker.Load().srv.Close(context.Background())
		ts.Close()
	})
	h.brokerURL = ts.URL + "/slot"
	h.upstream = startFakeWorkerUpstream(t, offerSerial, map[string]string{"ro.product.model": "Pixel_9"})
	h.devices = func() []lend.DeviceOption {
		return []lend.DeviceOption{{Serial: offerSerial, State: "device", Model: "Pixel_9", TransportID: 7}}
	}
	return h
}

type restartableBroker struct {
	srv *broker.Server
	h   http.Handler
}

// restartBroker replaces the broker behind the same URL with a fresh one
// (no routes, no waiters) and closes the old one with its connections.
func (h *offerHarness) restartBroker() {
	srv, err := broker.NewServer(broker.Config{BrokerID: "test-lend-broker", PathPrefix: "/slot"})
	if err != nil {
		h.t.Fatal(err)
	}
	if old := h.broker.Swap(&restartableBroker{srv: srv, h: srv.Handler()}); old != nil {
		_ = old.srv.Close(context.Background())
	}
}

func (h *offerHarness) now() time.Time { return time.Now().Add(time.Duration(h.clockOff.Load())) }

func (h *offerHarness) nowMono() time.Duration {
	return time.Since(h.monoBase) + time.Duration(h.monoOff.Load())
}

func (h *offerHarness) config(terms lend.OfferTerms, window time.Duration) lend.OfferWorkerConfig {
	kind := lend.KindFilterPhysical
	if terms.DeviceKind != tunnel.DeviceKindPhysical {
		kind = lend.KindFilterSimulator
	}
	return lend.OfferWorkerConfig{
		WorkerConfig: lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			OpenLease:         leasetest.Open,
			StateDir:          h.stateDir,
			ConfiguredBrokers: []string{h.brokerURL},
			MaxTTL:            time.Hour,
			Transport:         lend.TransportRelay,
			SelfPID:           os.Getpid(),
			Now:               h.now,
			NowMono:           h.nowMono,
			DiscoverDevices: func(context.Context, lend.PlatformFilter) ([]lend.DeviceOption, error) {
				return h.devices(), nil
			},
			DialUpstream: h.upstream.dialer(),
			StartControl: func(stateDir, leaseID string, fence uint64, onRevoke func(envelope.Code) error) (lend.ControlHandle, error) {
				h.revokeMu.Lock()
				h.revoke = onRevoke
				h.revokeMu.Unlock()
				return startTestControl(stateDir, leaseID, fence, onRevoke)
			},
		},
		BrokerURL:     h.brokerURL,
		ClaimWindow:   window,
		Selector:      lend.OfferSelector{Platform: lend.PlatformFilter(terms.Platform), Kind: kind},
		Rights:        terms.Rights,
		RequireScreen: terms.RequireScreen,
		TTL:           terms.TTL,
	}
}

type offerRun struct {
	ready chan lend.OfferReady
	done  chan struct{}
	res   lend.WorkerResult
	err   error
}

// start runs the worker; publishOK decides whether the launcher confirms.
func (h *offerHarness) start(ctx context.Context, cfg lend.OfferWorkerConfig, publishOK bool) *offerRun {
	r := &offerRun{ready: make(chan lend.OfferReady, 1), done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.res, r.err = lend.RunOfferWorker(ctx, cfg, func(ready lend.OfferReady) error {
			r.ready <- ready
			if !publishOK {
				return envelope.New(envelope.CodeInternal, "stdout write failed")
			}
			return nil
		})
	}()
	return r
}

func (r *offerRun) waitReady(t *testing.T) lend.OfferReady {
	t.Helper()
	select {
	case rd := <-r.ready:
		return rd
	case <-r.done:
		t.Fatalf("worker ended before ready: %v", r.err)
	case <-time.After(10 * time.Second):
		t.Fatal("no ready")
	}
	return lend.OfferReady{}
}

func (r *offerRun) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(15 * time.Second):
		t.Fatal("worker did not end")
	}
}

func (h *offerHarness) lease(t *testing.T) (store.LeaseRecord, bool) {
	t.Helper()
	rec, ok, err := store.ReadLeaseRaw(h.stateDir, offerSerial)
	if err != nil {
		t.Fatal(err)
	}
	return rec, ok
}

func (h *offerHarness) history(t *testing.T) []lend.HistoryEntry {
	t.Helper()
	hist, err := lend.ReadRecentHistory(h.stateDir, 10)
	if err != nil {
		t.Fatal(err)
	}
	return hist
}

func auditText(t *testing.T, stateDir string) string {
	t.Helper()
	raw, err := os.ReadFile(store.AuditLogPath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

var androidDebugOffer = lend.OfferTerms{
	Rights: lend.RightsDebug, Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
	RequireScreen: false, TTL: 2 * time.Minute,
}

// TestOfferWorkerServesOneClaimEndToEnd: reserve (phase offered, worker PID,
// bumped fence) before ready; a wrong-seed attempt does not consume; the
// matching claim activates the same lease (phase active, claimer recorded),
// serves a relay session, and the Caller's release ends it with history.
func TestOfferWorkerServesOneClaimEndToEnd(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg := h.config(androidDebugOffer, time.Minute)
	var askedMu sync.Mutex
	var asked []lend.PlatformFilter
	discover := cfg.DiscoverDevices
	cfg.DiscoverDevices = func(ctx context.Context, p lend.PlatformFilter) ([]lend.DeviceOption, error) {
		askedMu.Lock()
		asked = append(asked, p)
		askedMu.Unlock()
		return discover(ctx, p)
	}
	run := h.start(ctx, cfg, true)
	ready := run.waitReady(t)
	askedMu.Lock()
	asked = nil
	askedMu.Unlock()

	rec, ok := h.lease(t)
	if !ok || rec.Transport != "lend" || rec.Lend == nil || rec.Lend.Phase != store.LendPhaseOffered ||
		rec.PID == nil || *rec.PID != os.Getpid() || rec.LeaseID != ready.LeaseID || rec.Fence != ready.Fence || ready.Fence != 1 {
		t.Fatalf("offered lease = %+v (ready %v)", rec, ready)
	}
	if !strings.Contains(auditText(t, h.stateDir), `"event":"lend_offered"`) {
		t.Fatal("lend_offered not audited before ready")
	}
	for _, s := range []string{auditText(t, h.stateDir), mustRead(t, store.LeasesDir(h.stateDir)+"/"+offerSerial+".json")} {
		if strings.Contains(s, ready.ClaimURL) || strings.Contains(s, "#v=1") {
			t.Fatal("the claim link reached disk")
		}
	}

	o, err := lend.ParseClaimURL(ready.ClaimURL)
	if err != nil {
		t.Fatal(err)
	}
	// A wrong-seed claimer pairs, fails the pins, and does not consume.
	bogus := o
	bogus.ClaimSeed = make([]byte, len(o.ClaimSeed))
	bws, err := lend.DialClaim(ctx, bogus, []string{h.brokerURL}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	bcr, _, _ := lend.NewClaimRequest(bogus, lend.TransportRelay, false, time.Now())
	if _, err := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, bws), bogus, bcr, lend.ClaimBootstrapOptions{}); err == nil {
		t.Fatal("wrong seed claimed")
	}
	_ = bws.CloseNow()

	var cws interface{ CloseNow() error }
	var cres *lend.BootstrapResult
	var csec *lend.CallerSecret
	deadline := time.Now().Add(5 * time.Second)
	for {
		ws, err := lend.DialClaim(ctx, o, []string{h.brokerURL}, time.Now(), nil)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("real claim never paired after the bogus one: %v", err)
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}
		cr, s, _ := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
		cres, err = lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, ws), o, cr, lend.ClaimBootstrapOptions{})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		cws, csec = ws, s
		break
	}
	defer cws.CloseNow()
	defer cres.Signaling.Close()

	tk := cres.Grant.Ticket
	if tk.LeaseID != ready.LeaseID || tk.Fence != ready.Fence || lend.Rights(tk.Rights) != lend.RightsDebug {
		t.Fatalf("ticket = lease %s fence %d rights %s", tk.LeaseID, tk.Fence, tk.Rights)
	}
	rec, _ = h.lease(t)
	fp := tunnel.KeyFingerprint(csec.CallerPub)
	if rec.Lend.Phase != store.LendPhaseActive || rec.Lend.CallerFP != fp || rec.Owner != "lend:"+fp || rec.LeaseID != ready.LeaseID {
		t.Fatalf("activated lease = %+v", rec)
	}
	// The Caller waited for the recheck, and the other platform's devices take
	// up to a second to list.
	askedMu.Lock()
	if len(asked) != 1 || asked[0] != lend.PlatformFilterAndroid {
		t.Errorf("the claim listed the devices of %v, want android once", asked)
	}
	askedMu.Unlock()

	rs, sess := connectCallerAfterGrant(t, ctx, h.brokerURL, csec, cres, nil, nil, adbcap.RemoteSessionOptions{})
	if err := rs.NotifyCallerReleased(ctx, "done"); err != nil {
		t.Fatalf("NotifyCallerReleased: %v", err)
	}
	_ = rs.Close()
	_ = sess.Close()
	run.wait(t)
	if run.err != nil || !run.res.Granted {
		t.Fatalf("worker = %+v, %v", run.res, run.err)
	}
	if _, ok := h.lease(t); ok {
		t.Fatal("lease survived the Caller's release")
	}
	hist := h.history(t)
	if len(hist) == 0 || hist[0].Cause != lend.CauseCallerReleased || hist[0].LeaseID != ready.LeaseID || hist[0].CallerFP != fp {
		t.Fatalf("history = %+v", hist)
	}
	if f, _ := store.ReadFence(h.stateDir, offerSerial); f != ready.Fence {
		t.Fatalf("fence = %d, want %d kept", f, ready.Fence)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestOfferWorkerExpiresUnclaimed: the claim window ends the offer, releases
// the lease, keeps the fence, and records `offer_expired`.
func TestOfferWorkerExpiresUnclaimed(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, 10*time.Second), true)
	ready := run.waitReady(t)
	h.clockOff.Store(int64(11 * time.Second)) // the wall clock passes the window
	run.wait(t)
	if envelope.As(run.err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("worker err = %v", run.err)
	}
	if _, ok := h.lease(t); ok {
		t.Fatal("expired offer kept its lease")
	}
	if f, _ := store.ReadFence(h.stateDir, offerSerial); f != ready.Fence {
		t.Fatalf("fence = %d", f)
	}
	hist := h.history(t)
	if len(hist) != 1 || hist[0].Cause != lend.CauseOfferExpired || hist[0].LeaseID != ready.LeaseID {
		t.Fatalf("history = %+v", hist)
	}
	if !strings.Contains(auditText(t, h.stateDir), `"event":"lend_offer_expired"`) {
		t.Fatal("expiry not audited")
	}
	o, _ := lend.ParseClaimURL(ready.ClaimURL)
	if _, err := lend.DialClaim(ctx, o, []string{h.brokerURL}, time.Now(), nil); err == nil {
		t.Fatal("an expired offer still paired a claim")
	}
}

// TestOfferWorkerClaimWindowSurvivesClockJumps: a wall clock set back never
// extends the claim window (the monotonic clock still ends it), and a wall
// clock set forward ends it on its own.
func TestOfferWorkerClaimWindowSurvivesClockJumps(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, 10*time.Second), true)
	ready := run.waitReady(t)
	h.clockOff.Store(int64(-time.Hour)) // wall set back an hour
	h.monoOff.Store(int64(11 * time.Second))
	run.wait(t)
	if envelope.As(run.err).Code != envelope.CodeDeviceCodeExpired {
		t.Fatalf("worker err = %v", run.err)
	}
	if hist := h.history(t); len(hist) != 1 || hist[0].Cause != lend.CauseOfferExpired || hist[0].LeaseID != ready.LeaseID {
		t.Fatalf("history = %+v", hist)
	}
}

// TestOfferWorkerTerminatedBeforeClaim: cancelling the worker (SIGTERM in
// the binary) ends an offer as an owner stop.
func TestOfferWorkerTerminatedBeforeClaim(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	ready := run.waitReady(t)
	cancel()
	run.wait(t)
	if run.err == nil {
		t.Fatal("a terminated offer reported success")
	}
	if _, ok := h.lease(t); ok {
		t.Fatal("a terminated offer kept its lease")
	}
	if hist := h.history(t); len(hist) != 1 || hist[0].Cause != lend.CauseOwnerRevoked || hist[0].LeaseID != ready.LeaseID {
		t.Fatalf("history = %+v", hist)
	}
}

// claimOnce runs one claim attempt against an offer's link.
func claimOnce(ctx context.Context, h *offerHarness, o lend.ClaimOffer) (*lend.BootstrapResult, error) {
	return claimOnceWith(ctx, h, o, lend.TransportRelay)
}

func claimOnceWith(ctx context.Context, h *offerHarness, o lend.ClaimOffer, transport lend.TransportMode) (*lend.BootstrapResult, error) {
	ws, err := lend.DialClaim(ctx, o, []string{h.brokerURL}, time.Now(), nil)
	if err != nil {
		return nil, err
	}
	cr, _, err := lend.NewClaimRequest(o, transport, false, time.Now())
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	res, err := lend.RunClaimBootstrap(ctx, lend.WSToNetConn(ctx, ws), o, cr, lend.ClaimBootstrapOptions{})
	if err != nil {
		_ = ws.CloseNow()
		return nil, err
	}
	return res, nil
}

// TestOfferWorkerConcurrentClaimantsGrantOnce: of two claimants racing on
// one link, exactly one is granted.
func TestOfferWorkerConcurrentClaimantsGrantOnce(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	ready := run.waitReady(t)
	o, err := lend.ParseClaimURL(ready.ClaimURL)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		res *lend.BootstrapResult
		err error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			r, err := claimOnce(ctx, h, o)
			results <- result{r, err}
		}()
	}
	close(start)
	granted := 0
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err == nil {
			granted++
			defer r.res.Signaling.Close()
		}
	}
	// A loser that lost the broker race (409) may retry while the winner's
	// session runs; the offer is sealed, so a late attempt is refused too.
	if late, err := claimOnce(ctx, h, o); err == nil {
		late.Signaling.Close()
		granted++
	}
	if granted != 1 {
		t.Fatalf("granted %d claimants", granted)
	}
	cancel()
	run.wait(t)
}

// TestOfferWorkerBrokerRestart: a broker that drops every connection
// neither re-grants a sealed offer to a replayed link nor leaves an unclaimed
// offer's reservation without an end record.
func TestOfferWorkerBrokerRestart(t *testing.T) {
	t.Run("sealed offer is never replayed", func(t *testing.T) {
		h := newOfferHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
		ready := run.waitReady(t)
		o, _ := lend.ParseClaimURL(ready.ClaimURL)
		res, err := claimOnce(ctx, h, o)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		res.Signaling.Close()
		h.restartBroker()
		if late, err := claimOnce(ctx, h, o); err == nil {
			late.Signaling.Close()
			t.Fatal("a replayed link was granted after a broker restart")
		}
		cancel()
		run.wait(t)
	})
	t.Run("unclaimed offer stays claimable on the new broker", func(t *testing.T) {
		h := newOfferHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
		ready := run.waitReady(t)
		h.restartBroker()
		o, _ := lend.ParseClaimURL(ready.ClaimURL)
		deadline := time.Now().Add(5 * time.Second)
		for {
			res, err := claimOnce(ctx, h, o)
			if err == nil {
				res.Signaling.Close()
				break
			}
			select {
			case <-run.done:
				t.Fatalf("the worker ended on a broker restart: %v (claim: %v)", run.err, err)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("no claim after the restart: %v", err)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if rec, ok := h.lease(t); !ok || rec.Lend.Phase != store.LendPhaseActive || rec.LeaseID != ready.LeaseID {
			t.Fatalf("lease after the claim = %+v", rec)
		}
		cancel()
		run.wait(t)
	})
}

// TestOfferWorkerStopBeforeClaim: `lend stop` on an offered lease releases it.
func TestOfferWorkerStopBeforeClaim(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	ready := run.waitReady(t)
	h.revokeMu.Lock()
	revoke := h.revoke
	h.revokeMu.Unlock()
	if err := revoke(envelope.CodePreempted); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	run.wait(t)
	if run.err == nil {
		t.Fatal("stopped offer reported success")
	}
	if _, ok := h.lease(t); ok {
		t.Fatal("stopped offer kept its lease")
	}
	hist := h.history(t)
	if len(hist) != 1 || hist[0].Cause != lend.CauseOwnerRevoked || hist[0].LeaseID != ready.LeaseID {
		t.Fatalf("history = %+v", hist)
	}
}

// TestOfferWorkerRollsBackWithoutPublish: a launcher that could not print the
// link gets no live offer: the reservation is released and nothing waits.
func TestOfferWorkerRollsBackWithoutPublish(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), false)
	ready := run.waitReady(t)
	run.wait(t)
	if run.err == nil {
		t.Fatal("unpublished offer reported success")
	}
	if _, ok := h.lease(t); ok {
		t.Fatal("unpublished offer kept its lease")
	}
	o, _ := lend.ParseClaimURL(ready.ClaimURL)
	if _, err := lend.DialClaim(ctx, o, []string{h.brokerURL}, time.Now(), nil); err == nil {
		t.Fatal("an unpublished offer still waits on the broker")
	}
}

// TestOfferWorkerSelectsExactlyOneDevice covers the selector rules.
func TestOfferWorkerSelectsExactlyOneDevice(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h.devices = func() []lend.DeviceOption {
		return []lend.DeviceOption{
			{Serial: "10.0.103.82:5555", State: "device", TransportID: 1},
			{Serial: "10.0.103.82:35067", State: "device", TransportID: 2},
		}
	}
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	run.wait(t)
	if e := envelope.As(run.err); e.Code != envelope.CodeAmbiguousSlot {
		t.Fatalf("two phones: %v", run.err)
	} else {
		details, _ := e.Details.(map[string]any)
		cands, _ := details["candidates"].([]string)
		if len(cands) != 2 || cands[0] != "10.0.103.82:5555" || cands[1] != "10.0.103.82:35067" {
			t.Fatalf("ambiguous_slot candidates = %v, want discovery order [10.0.103.82:5555 10.0.103.82:35067]", details["candidates"])
		}
	}
	cfg := h.config(androidDebugOffer, time.Minute)
	cfg.Selector.Device = "USB-C"
	run = h.start(ctx, cfg, true)
	run.wait(t)
	if envelope.As(run.err).Code != envelope.CodeNotFound {
		t.Fatalf("absent device: %v", run.err)
	}
	emu := androidDebugOffer
	emu.DeviceKind = tunnel.DeviceKindEmulator
	run = h.start(ctx, h.config(emu, time.Minute), true)
	run.wait(t)
	if envelope.As(run.err).Code != envelope.CodeNotFound {
		t.Fatalf("no emulator: %v", run.err)
	}
	if _, err := os.Stat(store.LeasesDir(h.stateDir)); err == nil {
		entries, _ := os.ReadDir(store.LeasesDir(h.stateDir))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				t.Fatalf("a refused selection reserved %s", e.Name())
			}
		}
	}
}

// TestOfferWorkerTransportDenyNeverConsumes witnesses spec §4.3: a claim
// whose --transport has no intersection with the owner's policy gets an
// authenticated capability_unsupported Deny, leaves the offer claimable, and
// records no claimer; a compatible retry on the same link is granted.
func TestOfferWorkerTransportDenyNeverConsumes(t *testing.T) {
	t.Run("retry is granted", func(t *testing.T) {
		h := newOfferHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
		ready := run.waitReady(t)
		o, _ := lend.ParseClaimURL(ready.ClaimURL)

		_, err := claimOnceWith(ctx, h, o, lend.TransportDirect)
		if envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("direct claim against a relay-only owner = %v, want capability_unsupported", err)
		}
		if rec, ok := h.lease(t); !ok || rec.Lend == nil || rec.Lend.Phase != store.LendPhaseOffered {
			t.Fatalf("lease after the transport Deny = %+v ok=%v", rec, ok)
		}
		select {
		case <-run.done:
			t.Fatalf("the transport Deny ended the worker: %v", run.err)
		default:
		}

		var res *lend.BootstrapResult
		waitForCond(t, 10*time.Second, func() bool {
			res, err = claimOnce(ctx, h, o)
			return err == nil
		})
		if res == nil || res.Grant == nil {
			t.Fatalf("compatible retry = %v", err)
		}
		waitForCond(t, 5*time.Second, func() bool {
			rec, ok := h.lease(t)
			return ok && rec.Lend != nil && rec.Lend.Phase == store.LendPhaseActive
		})
		cancel()
		run.wait(t)
	})
	t.Run("expiry records no claimer", func(t *testing.T) {
		h := newOfferHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		run := h.start(ctx, h.config(androidDebugOffer, 10*time.Second), true)
		ready := run.waitReady(t)
		o, _ := lend.ParseClaimURL(ready.ClaimURL)
		if _, err := claimOnceWith(ctx, h, o, lend.TransportDirect); envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
			t.Fatalf("direct claim = %v", err)
		}
		h.clockOff.Store(int64(11 * time.Second))
		run.wait(t)
		if envelope.As(run.err).Code != envelope.CodeDeviceCodeExpired {
			t.Fatalf("worker err = %v, want device_code_expired", run.err)
		}
		hist := h.history(t)
		if len(hist) != 1 || hist[0].Cause != lend.CauseOfferExpired || hist[0].CallerFP != "" {
			t.Fatalf("history = %+v, want offer_expired with no caller_fp", hist)
		}
	})
}

func TestOfferWorkerRecordsDetailedSlotOfflineSubReason(t *testing.T) {
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var gone atomic.Bool
	h.devices = func() []lend.DeviceOption {
		if gone.Load() {
			return nil
		}
		return []lend.DeviceOption{{Serial: offerSerial, State: "device", Model: "Pixel_9", TransportID: 7}}
	}

	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	ready := run.waitReady(t)
	gone.Store(true)

	o, err := lend.ParseClaimURL(ready.ClaimURL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = claimOnce(ctx, h, o)
	run.wait(t)
	if envelope.As(run.err).Code != envelope.CodeSlotOffline {
		t.Fatalf("worker err = %v, want slot_offline", run.err)
	}
	hist := h.history(t)
	if len(hist) != 1 || hist[0].Cause != lend.CauseOfferUnserved {
		t.Fatalf("history = %+v, want offer_unserved", hist)
	}
	if !strings.HasPrefix(hist[0].Detail, "slot_offline: ") || !strings.Contains(hist[0].Detail, "no longer attached") {
		t.Fatalf("history detail = %q, want slot_offline sub-reason", hist[0].Detail)
	}
}

func waitForCond(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
}
