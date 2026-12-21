package tunnel_test

import (
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/tunnel"
)

type ladderFixture struct {
	tk        *tunnel.Ticket
	hostPriv  ed25519.PrivateKey
	hostEph   *ecdh.PrivateKey
	callerEph *ecdh.PrivateKey
	dial      tunnel.DataChannelDialer
	route     string
}

func newLadderFixture(t *testing.T) ladderFixture {
	t.Helper()
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte("ladder"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		LeaseID: "sl-ladder-1", Slot: "USB-LADDER-1", Serial: "USB-LADDER-1", Fence: 4,
		HostID: "mac-ladder", Executor: "lend", TrustMode: "lend",
		HostPubKey: hostPub, HostEphPubKey: hostEph.PublicKey().Bytes(), CallerPubKey: callerEph.PublicKey().Bytes(),
		CallerLabel: tunnel.UnverifiedDisklessLabel, Diskless: true, GrantDigest: sum[:],
		Capabilities: tunnel.Capabilities{Profile: tunnel.ProfileFull, NonRenewable: true},
		IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot", RendezvousTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		ts.Close()
	})
	dial, err := tunnel.NewBrokerDataDialer("ws"+strings.TrimPrefix(ts.URL, "http")+"/slot", nil)
	if err != nil {
		t.Fatal(err)
	}
	return ladderFixture{tk: tk, hostPriv: hostPriv, hostEph: hostEph, callerEph: callerEph, dial: dial, route: tk.LeaseID}
}

// try returns a LadderTry for role; fail, when non-nil, decides per call
// whether this side's own connect fails before the broker.
func (f ladderFixture) try(role string, fail func(channel string) bool) tunnel.LadderTry {
	return func(ctx context.Context, channel string) (*tunnel.EncryptedConn, bool, error) {
		if fail != nil && fail(channel) {
			return nil, false, context.DeadlineExceeded
		}
		cctx, cancel := context.WithTimeout(ctx, time.Second)
		ws, err := f.dial(cctx, f.tk.LeaseID, channel, role)
		cancel()
		if err != nil {
			return nil, false, err
		}
		var enc *tunnel.EncryptedConn
		if role == "caller" {
			enc, err = tunnel.HandshakeCaller(ctx, ws, f.tk, tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route}, channel, 1, time.Now())
		} else {
			enc, err = tunnel.HandshakeHost(ctx, ws, tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route}, channel, 1)
		}
		if err != nil {
			_ = ws.CloseNow()
			return nil, true, err
		}
		return enc, true, nil
	}
}

type ladderOutcome struct {
	res tunnel.LadderResult
	err error
	at  time.Duration
}

func runLadder(ctx context.Context, start time.Time, delay time.Duration, cfg tunnel.LadderConfig) <-chan ladderOutcome {
	out := make(chan ladderOutcome, 1)
	go func() {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				out <- ladderOutcome{err: ctx.Err()}
				return
			}
		}
		res, err := tunnel.DialLadder(ctx, cfg)
		out <- ladderOutcome{res: res, err: err, at: time.Since(start)}
	}()
	return out
}

// pairLadders runs the Caller and Host ladders and requires both to end on
// the same slot within bound of the later arrival.
func pairLadders(t *testing.T, f ladderFixture, callerDelay, hostDelay, bound time.Duration, callerFail, hostFail func(string) bool) (ladderOutcome, ladderOutcome) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	start := time.Now()
	cOut := runLadder(ctx, start, callerDelay, tunnel.LadderConfig{RGens: []uint64{1}, Try: f.try("caller", callerFail)})
	hOut := runLadder(ctx, start, hostDelay, tunnel.LadderConfig{RGens: []uint64{1}, Try: f.try("host", hostFail)})
	c, h := <-cOut, <-hOut
	if c.err != nil || h.err != nil {
		t.Fatalf("ladder: caller err=%v host err=%v", c.err, h.err)
	}
	defer c.res.Conn.Close()
	defer h.res.Conn.Close()
	if c.res.RGen != h.res.RGen || c.res.Slot != h.res.Slot {
		t.Fatalf("sides paired on different slots: caller %d/%d host %d/%d", c.res.RGen, c.res.Slot, h.res.RGen, h.res.Slot)
	}
	later := max(callerDelay, hostDelay)
	if got := max(c.at, h.at) - later; got > bound {
		t.Fatalf("paired %v after the later arrival, want <= %v", got, bound)
	}
	return c, h
}

func TestLadderPairsOnSlotZeroWhenBothArrive(t *testing.T) {
	f := newLadderFixture(t)
	c, _ := pairLadders(t, f, 0, 0, time.Second, nil, nil)
	if c.res.Slot != 0 {
		t.Fatalf("paired on slot %d, want 0", c.res.Slot)
	}
}

func TestLadderPairsAfterRestoreSkew(t *testing.T) {
	for _, skew := range []time.Duration{700 * time.Millisecond, 1800 * time.Millisecond} {
		f := newLadderFixture(t)
		pairLadders(t, f, skew, 0, 1500*time.Millisecond, nil, nil)
		f = newLadderFixture(t)
		pairLadders(t, f, 0, skew, 1500*time.Millisecond, nil, nil)
	}
}

// A stale same-role socket of the Host waits on rv-1-0 (a ghost the broker
// has not noticed): the real Host is refused (1008) there and advances,
// while the Caller pairs with the ghost and widens; both meet on slot 1.
func TestLadderStaleSameRoleSocketRefusesAndAdvances(t *testing.T) {
	f := newLadderFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ghost, err := f.dial(ctx, f.tk.LeaseID, tunnel.LadderChannel(1, 0), "host")
	if err != nil {
		t.Fatal(err)
	}
	defer ghost.CloseNow()
	time.Sleep(50 * time.Millisecond)
	c, _ := pairLadders(t, f, 0, 0, 2*time.Second, nil, nil)
	if c.res.Slot == 0 {
		t.Fatal("paired on the slot the ghost holds")
	}
}

// The codex-02 gap (spec §8): one peer loses s = 0, 1, 2 in sequence (its own
// connects fail) before the other arrives. The redial rule keeps it on the
// same slots, so the late peer still finds it.
func TestLadderOneSideLosesSlotsBeforeTheOtherArrives(t *testing.T) {
	f := newLadderFixture(t)
	var fails atomic.Int32
	var mu sync.Mutex
	failed := map[string]bool{}
	hostFail := func(ch string) bool {
		mu.Lock()
		defer mu.Unlock()
		if !failed[ch] && fails.Load() < 3 {
			failed[ch] = true
			fails.Add(1)
			return true
		}
		return false
	}
	pairLadders(t, f, 2*time.Second, 0, 1500*time.Millisecond, nil, hostFail)
	if n := fails.Load(); n < 1 {
		t.Fatalf("own connect failures injected = %d, want >= 1", n)
	}
}

// Successive outages: a fresh rgen each time, never reusing a pairing.
func TestLadderSuccessiveRGens(t *testing.T) {
	f := newLadderFixture(t)
	for g := uint64(1); g <= 3; g++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		start := time.Now()
		cOut := runLadder(ctx, start, 0, tunnel.LadderConfig{RGens: []uint64{g}, Try: f.try("caller", nil)})
		hOut := runLadder(ctx, start, 0, tunnel.LadderConfig{RGens: []uint64{g}, Try: f.try("host", nil)})
		c, h := <-cOut, <-hOut
		cancel()
		if c.err != nil || h.err != nil || c.res.RGen != g || h.res.RGen != g {
			t.Fatalf("rgen %d: caller %+v err=%v host %+v err=%v", g, c.res, c.err, h.res, h.err)
		}
		_ = c.res.Conn.Close()
		_ = h.res.Conn.Close()
	}
}

// An unconfirmed recovery ack: the Host dials {rgen-1, rgen} and meets a
// Caller still on rgen-1 (spec §8, RecoveryGen model).
func TestLadderUnconfirmedAckDialsBothGenerations(t *testing.T) {
	f := newLadderFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	cOut := runLadder(ctx, start, 0, tunnel.LadderConfig{RGens: []uint64{4}, Try: f.try("caller", nil)})
	hOut := runLadder(ctx, start, 0, tunnel.LadderConfig{RGens: []uint64{4, 5}, Try: f.try("host", nil)})
	c, h := <-cOut, <-hOut
	if c.err != nil || h.err != nil || c.res.RGen != 4 || h.res.RGen != 4 {
		t.Fatalf("caller %+v err=%v host %+v err=%v", c.res, c.err, h.res, h.err)
	}
	_ = c.res.Conn.Close()
	_ = h.res.Conn.Close()
}

// The Go broker refuses a duplicate role with 1008 and ends a pending
// socket's wait with 1000, like the Worker (the ladder's premise).
func TestBrokerCloseCodesMatchTheLadderPremise(t *testing.T) {
	f := newLadderFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	first, err := f.dial(ctx, f.tk.LeaseID, "rv-9-0", "host")
	if err != nil {
		t.Fatal(err)
	}
	defer first.CloseNow()
	time.Sleep(50 * time.Millisecond)
	dup, err := f.dial(ctx, f.tk.LeaseID, "rv-9-0", "host")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = dup.Read(ctx)
	if code := websocket.CloseStatus(err); code != websocket.StatusPolicyViolation {
		t.Fatalf("duplicate role close = %v (%v), want 1008", code, err)
	}
	_, _, err = first.Read(ctx)
	if code := websocket.CloseStatus(err); code != websocket.StatusNormalClosure {
		t.Fatalf("rendezvous timeout close = %v (%v), want 1000", code, err)
	}
}

// The Host keeps a slot after a pair that failed before the Caller
// committed on it: repeated failed pairs inside one outage are re-dialed on
// the same slot instead of burning the window.
func TestLadderHostRedialsAfterFailedPairs(t *testing.T) {
	f := newLadderFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pairs := make(chan int, 16)
	hostDone := make(chan error, 1)
	go func() {
		_, err := tunnel.DialLadder(ctx, tunnel.LadderConfig{
			RGens: []uint64{1},
			Try:   f.try("host", nil),
			OnPaired: func(conn *tunnel.EncryptedConn, _ uint64, s int) <-chan struct{} {
				_ = conn.Close() // the pair fails before any Commit
				pairs <- s
				failed := make(chan struct{})
				close(failed)
				return failed
			},
		})
		hostDone <- err
	}()
	const want = 5
	for i := 0; i < want; i++ {
		res, err := tunnel.DialLadder(ctx, tunnel.LadderConfig{RGens: []uint64{1}, Try: f.try("caller", nil)})
		if err != nil {
			t.Fatalf("caller pair %d: %v", i, err)
		}
		_ = res.Conn.Close()
		select {
		case <-pairs:
		case <-ctx.Done():
			t.Fatalf("host saw %d pairs, want %d", i, want)
		}
	}
	cancel()
	<-hostDone
}

// F1relay15 under load (v0.9.0 spec §8): during a blackhole the Host's
// connect runs out its 1 s bound with the upgrade still in flight, and the
// network delivers it later, so the broker parks the Host's own ghost on
// each of rv-1-0..2. The Host must retry the 1008 it then meets there as
// its own ghost (the slot is suspect), not exclude the slots: excluding
// them moves its window to 3..5, while the Caller, arriving later, pairs
// with the dead ghosts, re-dials 0..2, and the two never meet.
func TestLadderConnectBoundGhostsKeepTheLaddersTogether(t *testing.T) {
	f := newLadderFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var mu sync.Mutex
	var ghosts []*websocket.Conn
	timedOut := map[string]bool{}
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, g := range ghosts {
			_ = g.CloseNow()
		}
	})
	held := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		mu.Lock()
		first := !timedOut[channel]
		timedOut[channel] = true
		mu.Unlock()
		if !first {
			return f.dial(dctx, leaseID, channel, role)
		}
		<-dctx.Done() // the connect bound runs out ...
		// ... and the held upgrade reaches the broker after all.
		g, err := f.dial(context.Background(), leaseID, channel, role)
		if err == nil {
			mu.Lock()
			ghosts = append(ghosts, g)
			mu.Unlock()
		}
		return nil, dctx.Err()
	}
	host := tunnel.RelayRecovery{Ticket: f.tk, Mux: tunnel.MuxConfig{DialData: held},
		ConnectBound: time.Second,
		Host:         &tunnel.HostAuth{Ticket: f.tk, HostPriv: f.hostPriv, HostEphPriv: f.hostEph, Route: f.route}}
	caller := tunnel.RelayRecovery{Ticket: f.tk, Mux: tunnel.MuxConfig{DialData: f.dial},
		Caller: &tunnel.CallerAuth{ExpectedHostPub: f.tk.HostPubKey, DisklessX25519Priv: f.callerEph, Route: f.route}}
	start := time.Now()
	hOut := runLadder(ctx, start, 0, host.CtlLadder([]uint64{1}, tunnel.LadderChannel))
	cOut := runLadder(ctx, start, 2500*time.Millisecond, caller.CtlLadder([]uint64{1}, tunnel.LadderChannel))
	h, c := <-hOut, <-cOut
	if h.err != nil || c.err != nil {
		t.Fatalf("host %v (%v), caller %v (%v): the ladders split after the Host's own ghosts", h.err, h.at, c.err, c.at)
	}
	if h.res.Slot != c.res.Slot {
		t.Fatalf("host slot %d, caller slot %d", h.res.Slot, c.res.Slot)
	}
	_ = h.res.Conn.Close()
	_ = c.res.Conn.Close()
	mu.Lock()
	n := len(ghosts)
	mu.Unlock()
	if n < 3 {
		t.Fatalf("%d Host ghosts reached the broker, want one on each of rv-1-0..2", n)
	}
	t.Logf("paired on slot %d at %v after %d Host ghosts", h.res.Slot, h.at, n)
}
