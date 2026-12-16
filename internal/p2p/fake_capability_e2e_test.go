package p2p_test

import (
	"context"
	"io"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/transport/v5/vnet"

	"github.com/loaful/device-slot/internal/androidhost"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/hostcap"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

// fakeCapDriver opens real (pipe-backed) Android device access but serves
// a fake capability through Layer 2's dispatcher only: an echo handler on
// cap/info, and a handler on cap/adb that must never run on an info grant.
type fakeCapDriver struct {
	androidhost.Driver
	echoes    atomic.Int32
	forbidden atomic.Int32
	disp      atomic.Pointer[session.Dispatcher]
}

type fakeCapSession struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s *fakeCapSession) Close() error {
	s.cancel()
	<-s.done
	return nil
}

func (d *fakeCapDriver) Serve(_ hostcap.Device, transport tunnel.LeaseLink, spec hostcap.ServeSpec) (hostcap.Session, error) {
	disp := session.NewDispatcher(spec.Gate, spec.Ticket.Grants, tunnel.DirCallerToHost)
	if err := disp.Handle(tunnel.CapInfo, func(_ context.Context, _ tunnel.StreamHeader, st tunnel.Stream) {
		d.echoes.Add(1)
		_, _ = io.Copy(st, st)
	}); err != nil {
		return nil, err
	}
	if err := disp.Handle(tunnel.CapADB, func(_ context.Context, _ tunnel.StreamHeader, st tunnel.Stream) {
		d.forbidden.Add(1)
		_, _ = st.Write([]byte("forbidden"))
	}); err != nil {
		return nil, err
	}
	d.disp.Store(disp)
	ctx, cancel := context.WithCancel(context.Background())
	s := &fakeCapSession{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		disp.Serve(ctx, transport)
	}()
	return s, nil
}

// TestFakeCapabilityRoundTripsOverBothCarriers (v0.9.0 spec §4, Goal 01
// DONE WHEN 5): a fake capability served by a fake driver through
// internal/session's dispatcher round-trips over the relay carrier and the
// direct QUIC carrier with no Layer 2 change, and a stream naming a
// capability the ticket does not grant (cap/adb on an info grant) is
// refused before the driver's handler runs.
func TestFakeCapabilityRoundTripsOverBothCarriers(t *testing.T) {
	for _, mode := range []lend.TransportMode{lend.TransportRelay, lend.TransportDirect} {
		t.Run(string(mode), func(t *testing.T) {
			runFakeCapability(t, mode)
		})
	}
}

func runFakeCapability(t *testing.T, mode lend.TransportMode) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(cctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	brokerURL := ts.URL + "/slot"
	stateDir := shortP2PDir(t, "ds-p2p-cap-")

	var callerProv, hostProv lend.DirectProvider
	if mode == lend.TransportDirect {
		callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(vnet.Chunk) bool { return true })
		callerProv = &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		}}
		hostProv = &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		}}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsInfo, 2*time.Minute, "", lend.CallerOfferOptions{
		Transport: mode, STUNDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{}, 2)
	offer.OnWaiting = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	type bootOut struct {
		res *lend.BootstrapResult
		err error
	}
	bootCh := make(chan bootOut, 1)
	go func() {
		br, berr := offer.WaitForGrantWithSignaling(ctx, nil)
		bootCh <- bootOut{br, berr}
	}()
	<-waiting

	drv := &fakeCapDriver{}
	noSTUN := false
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        drv,
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			MaxTTL:            10 * time.Minute,
			Transport:         mode,
			STUN:              &noSTUN,
			Direct:            hostProv,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{Serial: "USB-P2P-E2E", State: "device", Model: "Pixel_9", TransportID: 11}}, nil
			},
			DialUpstream: pipeUpstreamDialer("USB-P2P-E2E"),
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopLendControl{}, nil
			},
			Presenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: lend.ActionGrant, Serial: "USB-P2P-E2E", Rights: lend.RightsInfo, TTL: 2 * time.Minute}, nil
			}),
		})
	}()
	defer wg.Wait()
	defer cancel()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("WaitForGrantWithSignaling: %v", bo.err)
	}
	defer bo.res.Signaling.Close()
	dataDialer, err := lend.NewLendDataDialer(brokerURL, bo.res.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	tk := bo.res.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, expWall.Sub(time.Unix(tk.IssuedAtUnix, 0)), time.Now, nil)
	callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bo.res, Secret: sec, DataDialer: dataDialer, Direct: callerProv, DisableSTUN: true,
		LeaseDL: leaseDL, CtlDL: leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace),
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession: %v", err)
	}
	defer callerSess.Close()
	wantPath := tunnel.PathRelay
	if mode == lend.TransportDirect {
		wantPath = tunnel.PathDirectLAN
	}
	if p := callerSess.Path(); p != wantPath && !(mode == lend.TransportDirect && p == tunnel.PathDirectP2P) {
		t.Fatalf("committed path %q, want %q", p, wantPath)
	}

	// Granted fake capability: bytes round-trip through the fake handler.
	st, err := session.OpenStream(ctx, callerSess, tunnel.DirCallerToHost, tunnel.CapInfo, tunnel.StreamData)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := st.Write([]byte("ping-fake-cap")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("ping-fake-cap"))
	if _, err := io.ReadFull(st, got); err != nil || string(got) != "ping-fake-cap" {
		t.Fatalf("fake capability echo = %q, %v", got, err)
	}
	_ = st.Close()

	// Forbidden grant: the ticket grants only cap/info.
	if tk.Grants(tunnel.CapADB) {
		t.Fatalf("info ticket grants cap/adb: %v", tk.Caps)
	}
	fst, err := session.OpenStream(ctx, callerSess, tunnel.DirCallerToHost, tunnel.CapADB, tunnel.StreamData)
	if err != nil {
		t.Fatal(err)
	}
	_ = fst.SetDeadline(time.Now().Add(10 * time.Second))
	n, rerr := io.ReadFull(fst, make([]byte, 1))
	_ = fst.Close()
	if n != 0 || rerr == nil {
		t.Fatalf("forbidden capability stream read %d byte(s), err %v: want a refusal with nothing written", n, rerr)
	}
	if c := drv.forbidden.Load(); c != 0 {
		t.Fatalf("handler of an ungranted capability ran %d time(s)", c)
	}
	if c := drv.echoes.Load(); c != 1 {
		t.Fatalf("granted handler ran %d time(s), want 1", c)
	}
	if d := drv.disp.Load(); d == nil || d.Refused() != 1 {
		t.Fatalf("dispatcher refused %v stream(s), want 1", d.Refused())
	}
}
