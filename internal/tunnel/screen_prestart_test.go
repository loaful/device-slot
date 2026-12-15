package tunnel_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"github.com/loaful/device-slot/internal/adbcap"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// prestartPair is one relay lease with screen capability whose host screen
// options and host-side screen-channel dialer are supplied by the test.
type prestartPair struct {
	hs *adbcap.HostSession
	rs *adbcap.RemoteSession
}

func startPrestartPair(
	t *testing.T,
	screenOpts func(o *adbcap.HostSessionOptions),
	hostScreenDialWrap func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer,
) prestartPair {
	t.Helper()
	relay := startEmulatedSlowRelay(t, 0, 0)
	up := startRelayTestUpstream(t, "USB-RELAY-1")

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
	digest := sha256.Sum256([]byte("screen-prestart-" + t.Name()))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		LeaseID:       "sl-prestart",
		HostID:        "lend-host-prestart",
		Slot:          "USB-RELAY-1",
		Serial:        "USB-RELAY-1",
		Fence:         1,
		Diskless:      true,
		CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
		Executor:      "lend",
		TrustMode:     "shared_uid",
		RightsVersion: tunnel.LendRightsVersion,
		Rights:        tunnel.LendRightsDebug,
		Capabilities: tunnel.Capabilities{
			Profile:          tunnel.ProfileFull,
			DenyDevTools:     true,
			NonRenewable:     true,
			AllowScreen:      true,
			AllowScreenInput: true,
		},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		GrantDigest:   digest[:],
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(15 * time.Minute).Unix(),
		TransportID:   1,
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     tk.LeaseID,
			Slot:        tk.Slot,
			Serial:      tk.Serial,
			Fence:       tk.Fence,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   now.Add(15 * time.Minute),
			TransportID: 1,
		},
		Policy:             adbcap.PolicyFor(tk.Capabilities),
		DialUpstream:       up.dialer(),
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	dialer, err := tunnel.NewBrokerDataDialer(relay.BrokerURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkFence := func(lid string, fence uint64) error {
		if lid != tk.LeaseID || fence != tk.Fence {
			return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
		}
		return bridge.CheckActive()
	}
	hostAuth := tunnel.HostAuth{
		Ticket:      tk,
		HostPriv:    hostPriv,
		HostEphPriv: hostEph,
		CheckFence:  checkFence,
		CtlCheckFence: func(lid string, fence uint64) error {
			if lid != tk.LeaseID || fence != tk.Fence {
				return envelope.New(envelope.CodeFenceMismatch, "ctl fence mismatch")
			}
			return nil
		},
	}
	callerAuth := tunnel.CallerAuth{DisklessX25519Priv: callerEph, ExpectedHostPub: hostPub}

	ctx, cancel := context.WithTimeout(context.Background(), tunnel.DefaultRelayDialTimeout)
	defer cancel()
	type res struct {
		sess *tunnel.Session
		err  error
	}
	hCh, cCh := make(chan res, 1), make(chan res, 1)
	go func() {
		s, err := tunnel.DialHostTransport(ctx, hostAuth, tunnel.MuxConfig{DialData: dialer})
		hCh <- res{s, err}
	}()
	go func() {
		s, err := tunnel.DialCallerTransport(ctx, tk, callerAuth, tunnel.MuxConfig{DialData: dialer})
		cCh <- res{s, err}
	}()
	hr, cr := <-hCh, <-cCh
	if hr.err != nil || cr.err != nil {
		t.Fatalf("dial relay pair: host=%v caller=%v", hr.err, cr.err)
	}

	hostScreenDialer := tunnel.DataChannelDialer(dialer)
	if hostScreenDialWrap != nil {
		hostScreenDialer = hostScreenDialWrap(dialer)
	}
	opts := adbcap.HostSessionOptions{
		AllowScreen:     true,
		ScreenRights:    tk.Rights,
		HostAuth:        &hostAuth,
		RelayDataDialer: hostScreenDialer,
	}
	screenOpts(&opts)
	hs := adbcap.ServeHostSessionWithOptions(bridge, hr.sess, opts)
	rs := adbcap.NewRemoteSessionWithOptions(tk, cr.sess, adbcap.RemoteSessionOptions{
		CallerAuth:      &callerAuth,
		RelayDataDialer: dialer,
	})
	t.Cleanup(func() {
		_ = rs.Close()
		_ = hs.Revoke(envelope.CodeLeaseExpired)
		_ = bridge.Close()
	})
	return prestartPair{hs: hs, rs: rs}
}

// delayHostScreenDial delays (or blocks, when d < 0) the host's dial of every
// relay screen channel, standing in for TLS+WS setup over a WAN path.
func delayHostScreenDial(d time.Duration) func(tunnel.DataChannelDialer) tunnel.DataChannelDialer {
	return func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
			if strings.HasPrefix(channel, tunnel.ChannelScreen) {
				var wait <-chan time.Time
				if d >= 0 {
					wait = time.After(d)
				}
				select {
				case <-wait:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return base(ctx, leaseID, channel, role)
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const readyMarker = "ready"

// serveReady writes readyMarker on the lane and holds it until the caller
// closes it, like a screen handler streaming until the viewer leaves.
func serveReady(lane *tunnel.ScreenLane) {
	if _, err := lane.Video.Write([]byte(readyMarker)); err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, lane.Input)
}

// openUntilReady returns the caller-observed time from open_screen to the
// first host byte on the screen lane.
func openUntilReady(t *testing.T, rs *adbcap.RemoteSession) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	lane, err := rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
	if err != nil {
		t.Fatalf("OpenScreen: %v", err)
	}
	defer lane.Close()
	buf := make([]byte, len(readyMarker))
	if _, err := io.ReadFull(lane.Video, buf); err != nil || string(buf) != readyMarker {
		t.Fatalf("read ready marker: %q %v", buf, err)
	}
	return time.Since(start)
}

func medianDuration(d []time.Duration) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[len(s)/2]
}

// TestScreenPrepareOverlapsLaneDial is the A/B for open_screen readiness:
// a 300 ms host screen-lane dial plus 300 ms of device preparation costs
// ~600 ms through ScreenHandler (sequential) and ~300 ms through
// ScreenPrepare + ScreenPreparedHandler (overlapped). Runs alternate A/B.
func TestScreenPrepareOverlapsLaneDial(t *testing.T) {
	const (
		dialDelay = 300 * time.Millisecond
		prepDelay = 300 * time.Millisecond
		runs      = 5
	)
	legacy := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
		o.ScreenHandler = func(ctx context.Context, lane *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
			if err := sleepCtx(ctx, prepDelay); err != nil {
				return err
			}
			serveReady(lane)
			return nil
		}
	}, delayHostScreenDial(dialDelay))

	var handled atomic.Int32
	overlapped := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
		o.ScreenPrepare = func(ctx context.Context, info tunnel.ScreenOpenInfo) (any, func(), error) {
			if !info.IsRelay() || info.Gen == 0 || info.MaxFPS == 0 {
				return nil, nil, errors.New("ScreenOpenInfo missing admitted generation fields")
			}
			if err := sleepCtx(ctx, prepDelay); err != nil {
				return nil, nil, err
			}
			return info.Gen, nil, nil
		}
		o.ScreenPreparedHandler = func(_ context.Context, lane *tunnel.ScreenLane, _ *tunnel.ScreenBudget, prepared any, prepErr error) error {
			if prepErr != nil || prepared != lane.Gen {
				t.Errorf("prepared handler got (%v, %v) for gen %d", prepared, prepErr, lane.Gen)
				return prepErr
			}
			handled.Add(1)
			serveReady(lane)
			return nil
		}
	}, delayHostScreenDial(dialDelay))

	var a, b []time.Duration
	for range runs {
		a = append(a, openUntilReady(t, legacy.rs))
		b = append(b, openUntilReady(t, overlapped.rs))
	}
	ma, mb := medianDuration(a), medianDuration(b)
	t.Logf("open_screen->first byte, %d runs each: ScreenHandler median %v %v; ScreenPrepare median %v %v", runs, ma, a, mb, b)
	if ma < dialDelay+prepDelay {
		t.Fatalf("sequential baseline median %v < dial+prepare %v: the A side did not run its work", ma, dialDelay+prepDelay)
	}
	if mb >= dialDelay+prepDelay*2/3 {
		t.Fatalf("overlapped median %v: preparation did not overlap the %v lane dial", mb, dialDelay)
	}
	if got := handled.Load(); got != runs {
		t.Fatalf("prepared handler served %d lanes, want %d", got, runs)
	}
}

// prepareProbe records every ScreenPrepare/abort/handler outcome per gen.
type prepareProbe struct {
	mu        sync.Mutex
	started   map[uint32]time.Time
	aborts    map[uint32]int
	handled   map[uint32]error
	ctxErr    map[uint32]error
	succeeded chan uint32
}

func newPrepareProbe() *prepareProbe {
	return &prepareProbe{
		started:   map[uint32]time.Time{},
		aborts:    map[uint32]int{},
		handled:   map[uint32]error{},
		ctxErr:    map[uint32]error{},
		succeeded: make(chan uint32, 16),
	}
}

func (p *prepareProbe) snapshot(gen uint32) (started bool, aborts int, handled bool, handledErr, ctxErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, started = p.started[gen]
	handledErr, handled = p.handled[gen]
	return started, p.aborts[gen], handled, handledErr, p.ctxErr[gen]
}

// install wires the probe into opts. prepare decides each gen's outcome;
// abortGate, when non-nil, holds every abort until it is closed.
func (p *prepareProbe) install(o *adbcap.HostSessionOptions, prepare func(ctx context.Context, gen uint32) error, abortGate <-chan struct{}) {
	o.ScreenPrepare = func(ctx context.Context, info tunnel.ScreenOpenInfo) (any, func(), error) {
		p.mu.Lock()
		p.started[info.Gen] = time.Now()
		p.mu.Unlock()
		if err := prepare(ctx, info.Gen); err != nil {
			p.mu.Lock()
			p.ctxErr[info.Gen] = ctx.Err()
			p.mu.Unlock()
			return nil, nil, err
		}
		p.succeeded <- info.Gen
		abort := func() {
			if abortGate != nil {
				<-abortGate
			}
			p.mu.Lock()
			p.aborts[info.Gen]++
			p.mu.Unlock()
		}
		return info.Gen, abort, nil
	}
	o.ScreenPreparedHandler = func(_ context.Context, lane *tunnel.ScreenLane, _ *tunnel.ScreenBudget, prepared any, prepErr error) error {
		p.mu.Lock()
		p.handled[lane.Gen] = prepErr
		p.mu.Unlock()
		if prepErr != nil {
			_, _ = lane.Video.Write([]byte("end:" + prepErr.Error()))
			_, _ = io.Copy(io.Discard, lane.Input)
			return prepErr
		}
		if prepared != lane.Gen {
			return errors.New("prepared value does not belong to this generation")
		}
		serveReady(lane)
		return nil
	}
}

// TestScreenPrepareLifecycle proves the ownership rule of ScreenPrepare: abort
// runs exactly once, before the generation's slot is released, whenever the
// lane is not handed to ScreenPreparedHandler; a prepare failure reaches the
// caller through the handler; Revoke cancels an in-flight prepare.
func TestScreenPrepareLifecycle(t *testing.T) {
	t.Run("dial_failure_aborts_before_slot_release", func(t *testing.T) {
		probe := newPrepareProbe()
		gate := make(chan struct{})
		var failDial atomic.Bool
		failDial.Store(true)
		pair := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
			probe.install(o, func(context.Context, uint32) error { return nil }, gate)
		}, func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer {
			return func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
				if strings.HasPrefix(channel, tunnel.ChannelScreen) && failDial.Load() {
					time.Sleep(50 * time.Millisecond)
					return nil, errors.New("simulated host screen dial failure")
				}
				return base(ctx, leaseID, channel, role)
			}
		})

		ctx1, cancel1 := context.WithTimeout(context.Background(), 400*time.Millisecond)
		_, err := pair.rs.OpenScreen(ctx1, tunnel.ScreenOpenRequest{})
		cancel1()
		if err == nil {
			t.Fatal("gen 1 OpenScreen succeeded although the host lane dial failed")
		}
		failDial.Store(false)

		type openRes struct {
			lane *tunnel.ScreenLane
			err  error
		}
		second := make(chan openRes, 1)
		go func() {
			ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			l, err := pair.rs.OpenScreen(ctx2, tunnel.ScreenOpenRequest{})
			second <- openRes{l, err}
		}()
		time.Sleep(300 * time.Millisecond)
		if started, _, _, _, _ := probe.snapshot(2); started {
			t.Fatal("gen 2 preparation started while gen 1 abort was still running: slot released before abort")
		}
		if _, aborts, handled, _, _ := probe.snapshot(1); aborts != 0 || handled {
			t.Fatalf("gen 1 before gate: aborts=%d handled=%v, want abort blocked and no handler", aborts, handled)
		}
		close(gate)

		r := <-second
		if r.err != nil {
			t.Fatalf("gen 2 OpenScreen after abort: %v", r.err)
		}
		defer r.lane.Close()
		buf := make([]byte, len(readyMarker))
		if _, err := io.ReadFull(r.lane.Video, buf); err != nil || string(buf) != readyMarker {
			t.Fatalf("gen 2 ready marker: %q %v", buf, err)
		}
		if _, aborts, handled, _, _ := probe.snapshot(1); aborts != 1 || handled {
			t.Fatalf("gen 1: aborts=%d handled=%v, want exactly one abort and no handler", aborts, handled)
		}
		if _, aborts, handled, herr, _ := probe.snapshot(2); aborts != 0 || !handled || herr != nil {
			t.Fatalf("gen 2: aborts=%d handled=%v err=%v, want handler ownership without abort", aborts, handled, herr)
		}
	})

	t.Run("prepare_failure_reported_through_handler", func(t *testing.T) {
		probe := newPrepareProbe()
		pair := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
			probe.install(o, func(context.Context, uint32) error {
				return envelope.New(envelope.CodeSlotOffline, "simulated scrcpy-server launch failure")
			}, nil)
		}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lane, err := pair.rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		if err != nil {
			t.Fatalf("OpenScreen: %v", err)
		}
		defer lane.Close()
		buf := make([]byte, 256)
		n, err := lane.Video.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), "simulated scrcpy-server launch failure") {
			t.Fatalf("caller did not receive the prepare error: %q %v", buf[:n], err)
		}
		if _, aborts, handled, herr, _ := probe.snapshot(1); aborts != 0 || !handled || envelope.As(herr).Code != envelope.CodeSlotOffline {
			t.Fatalf("aborts=%d handled=%v err=%v, want handler with slot_offline and no abort", aborts, handled, herr)
		}
	})

	t.Run("revoke_after_prepare_aborts_before_barrier_returns", func(t *testing.T) {
		probe := newPrepareProbe()
		pair := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
			probe.install(o, func(context.Context, uint32) error { return nil }, nil)
		}, delayHostScreenDial(-1))
		openDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, err := pair.rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
			openDone <- err
		}()
		select {
		case <-probe.succeeded:
		case <-time.After(5 * time.Second):
			t.Fatal("ScreenPrepare never ran")
		}
		start := time.Now()
		if err := pair.hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		if _, aborts, handled, _, _ := probe.snapshot(1); aborts != 1 || handled {
			t.Fatalf("after barrier: aborts=%d handled=%v, want one abort and no handler", aborts, handled)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("RevokeDataBarrier took %v with a pending screen dial", d)
		}
		if err := <-openDone; err == nil {
			t.Fatal("caller OpenScreen succeeded although the lease was revoked mid-open")
		}
	})

	t.Run("revoke_cancels_inflight_prepare", func(t *testing.T) {
		probe := newPrepareProbe()
		pair := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
			probe.install(o, func(ctx context.Context, _ uint32) error {
				<-ctx.Done()
				return ctx.Err()
			}, nil)
		}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		lane, err := pair.rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		if err != nil {
			t.Fatalf("OpenScreen: %v", err)
		}
		defer lane.Close()
		waitFor := time.Now().Add(5 * time.Second)
		for {
			// The host lane must be registered before Revoke so this case
			// exercises "lane up, prepare still running".
			started, _, _, _, _ := probe.snapshot(1)
			if started && pair.hs.CloseReport().ScreenSessions >= 1 {
				break
			}
			if time.Now().After(waitFor) {
				t.Fatal("host screen lane or ScreenPrepare never started")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := pair.hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		_, aborts, handled, herr, ctxErr := probe.snapshot(1)
		if ctxErr == nil {
			t.Fatal("in-flight ScreenPrepare context was not cancelled by RevokeDataBarrier")
		}
		if aborts != 0 || !handled || herr == nil {
			t.Fatalf("aborts=%d handled=%v err=%v, want the prepare error handed to the handler and no abort", aborts, handled, herr)
		}
	})

	t.Run("prepare_without_handler_keeps_screen_handler", func(t *testing.T) {
		var legacyServed atomic.Bool
		pair := startPrestartPair(t, func(o *adbcap.HostSessionOptions) {
			o.ScreenPrepare = func(context.Context, tunnel.ScreenOpenInfo) (any, func(), error) {
				t.Error("ScreenPrepare must stay unused without ScreenPreparedHandler")
				return nil, nil, nil
			}
			o.ScreenHandler = func(_ context.Context, lane *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
				legacyServed.Store(true)
				serveReady(lane)
				return nil
			}
		}, nil)
		openUntilReady(t, pair.rs)
		if !legacyServed.Load() {
			t.Fatal("ScreenHandler did not serve the lane")
		}
	})
}
