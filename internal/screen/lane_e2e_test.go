package screen_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"github.com/loaful/device-slot/internal/adbcap"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

type testScreenPair struct {
	upstream   *screen.FakeUpstreamForTest
	bridge     *adbbridge.HostBridge
	hostSess   *adbcap.HostSession
	remoteSess *adbcap.RemoteSession
	proxy      *screen.RemoteProxy
	hostTr     *tunnel.Session
	callerTr   *tunnel.Session
	ticket     *tunnel.Ticket
	stateDir   string
	sockRoot   string
	brokerURL  string
	dialedChs  *sync.Map
	parking    *screen.HostParking
}

// screenPairParking makes the pair's Host hold its capture in a lease-scoped
// HostParking, as the Android driver does (v0.9.0 spec §11). device, when
// set, replaces the fake upstream ADB (the browser harness's fake device).
type screenPairParking struct {
	parking *screen.HostParking
	device  screenPairDevice
}

type screenPairDevice interface {
	Serial() string
	Dialer() adbbridge.UpstreamDialer
	TransportID() uint64
}

func startScreenLendPair(
	t *testing.T,
	rights lend.Rights,
	transport lend.TransportMode,
	upstream *screen.FakeUpstreamForTest,
	maxFrames, maxBytes uint64,
	openReq tunnel.ScreenOpenRequest,
	dialerWrap func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer,
) *testScreenPair {
	return startScreenLendPairWithHandler(t, rights, transport, upstream, maxFrames, maxBytes, openReq, dialerWrap, nil)
}

func startScreenLendPairWithHandler(
	t *testing.T,
	rights lend.Rights,
	transport lend.TransportMode,
	upstream *screen.FakeUpstreamForTest,
	maxFrames, maxBytes uint64,
	openReq tunnel.ScreenOpenRequest,
	dialerWrap func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer,
	customHandler tunnel.ScreenHostHandler,
	opts ...screenPairParking,
) *testScreenPair {
	t.Helper()
	var parking *screen.HostParking
	var dev screenPairDevice
	for _, o := range opts {
		parking, dev = o.parking, o.device
	}
	if parking == nil {
		// The shipped Android driver always holds the capture in a
		// lease-scoped parking; so does every pair by default.
		parking = screen.NewHostParking(0)
	}
	t.Cleanup(func() { parking.Close(envelope.CodeLeaseExpired) })
	if upstream == nil && dev == nil {
		upstream = screen.StartFakeUpstreamForTest(t, "USB-SCR-LANE")
	}
	if dev == nil {
		dev = upstream
	}

	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = bs.Close(ctx)
		ts.CloseClientConnections()
		ts.Close()
	})
	brokerURL := ts.URL + "/slot"

	now := time.Now().UTC()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, rights, 2*time.Minute, "screen test", lend.CallerOfferOptions{
		Transport:    transport,
		STUNDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	c1, c2 := net.Pipe()
	type cRes struct {
		boot *lend.BootstrapResult
		err  error
	}
	cCh := make(chan cRes, 1)
	go func() {
		b, _, berr := offer.ServeBootstrapConnWithSignaling(ctx, c1, func() { _ = c1.Close() })
		cCh <- cRes{boot: b, err: berr}
	}()

	var (
		hostPriv    ed25519.PrivateKey
		hostEphPriv *ecdh.PrivateKey
	)
	inv := sec.Invitation()
	hBoot, hErr := lend.RunProviderBootstrapWithSignaling(ctx, c2, inv, lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		oSTUN := false
		var props map[string]string
		if rights.AllowsADB() {
			props = map[string]string{"ro.product.model": "Fake_Pixel_8"}
		}
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot:           dev.Serial(),
			Serial:         dev.Serial(),
			Executor:       "lend",
			LeaseID:        "sl-scrlane01",
			Fence:          7,
			Rights:         rights,
			TTL:            2 * time.Minute,
			IssuedAt:       now,
			OwnerTransport: transport,
			OwnerSTUN:      &oSTUN,
			DeviceProps:    props,
		})
		if gerr != nil {
			return lend.ProviderDecision{}, gerr
		}
		hostPriv = hp
		hostEphPriv = hep
		return lend.ProviderDecision{Grant: g}, nil
	})
	cr := <-cCh
	if hErr != nil || cr.err != nil {
		t.Fatalf("bootstrap failed: host=%v caller=%v", hErr, cr.err)
	}
	t.Cleanup(func() {
		_ = cr.boot.Signaling.Close()
		_ = hBoot.Signaling.Close()
	})

	tk := cr.boot.Grant.Ticket
	exp := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	dl := tunnel.NewDualDeadline(tk.LeaseID, exp, 2*time.Minute, nil, nil)
	ctlDL := dl.WithGrace(tunnel.DefaultCtlTerminalGrace)

	stateDir := screen.ShortTmpDirForTest(t)
	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     tk.LeaseID,
			Slot:        tk.Slot,
			Serial:      tk.Serial,
			Fence:       tk.Fence,
			Profile:     adbproto.Profile(tk.Capabilities.Profile),
			ExpiresAt:   exp,
			TransportID: dev.TransportID(),
		},
		Policy:             adbcap.PolicyFor(tk.Capabilities),
		DialUpstream:       dev.Dialer(),
		RevSocketRoot:      filepath.Join(stateDir, "rev"),
		CheckDeadline:      dl.Check,
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })

	rawDialer, err := lend.NewLendDataDialer(brokerURL, cr.boot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	dialedChs := &sync.Map{}
	dataDialer := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		dialedChs.Store(channel+":"+role, true)
		return rawDialer(dctx, leaseID, channel, role)
	}
	if dialerWrap != nil {
		dataDialer = dialerWrap(dataDialer)
	}

	var directProv lend.DirectProvider
	if transport != lend.TransportRelay {
		directProv = &p2p.Provider{AllowLoopbackForTest: true}
	}

	ctlGenCheck := func(leaseID string, fence uint64) error {
		if leaseID != tk.LeaseID || fence != tk.Fence {
			return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
		}
		return nil
	}

	var (
		hostRes  lend.HostNegotiateResult
		hostNErr error
		callerTr *tunnel.Session
		callNErr error
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		hostRes, hostNErr = lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              hBoot,
			HostPriv:          hostPriv,
			HostEphPriv:       hostEphPriv,
			ExpectedCallerPub: inv.CallerPub,
			DataDialer:        dataDialer,
			Direct:            directProv,
			LeaseDL:           dl,
			CtlDL:             ctlDL,
			CheckFence: func(leaseID string, fence uint64) error {
				if err := ctlGenCheck(leaseID, fence); err != nil {
					return err
				}
				return bridge.CheckActive()
			},
			CtlCheckFence: ctlGenCheck,
		})
	}()
	go func() {
		defer wg.Done()
		callerTr, callNErr = lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			Boot:       cr.boot,
			Secret:     sec,
			DataDialer: dataDialer,
			Direct:     directProv,
			LeaseDL:    dl,
			CtlDL:      ctlDL,
		})
	}()
	wg.Wait()
	if hostNErr != nil || callNErr != nil {
		t.Fatalf("negotiate failed: host=%v caller=%v", hostNErr, callNErr)
	}
	hostTr := hostRes.Session

	hostAuth := &tunnel.HostAuth{
		Ticket:        tk,
		HostPriv:      hostPriv,
		HostEphPriv:   hostEphPriv,
		CheckDeadline: dl.Check,
		CheckFence: func(leaseID string, fence uint64) error {
			if err := ctlGenCheck(leaseID, fence); err != nil {
				return err
			}
			return bridge.CheckActive()
		},
	}
	var (
		handler         tunnel.ScreenHostHandler
		prepare         tunnel.ScreenPrepareFunc
		preparedHandler tunnel.ScreenPreparedHandler
	)
	if tk.Capabilities.AllowScreen {
		if customHandler != nil {
			handler = customHandler
		} else {
			hcfg := screen.HostScreenHandlerConfig{
				Bridge:   bridge,
				StateDir: stateDir,
				Parking:  parking,
			}
			handler = screen.NewHostScreenHandler(hcfg)
			prepare = screen.NewHostScreenPrepare(hcfg)
			preparedHandler = screen.NewHostScreenPreparedHandler()
		}
	}
	hs := adbcap.ServeHostSessionWithOptions(bridge, hostTr, adbcap.HostSessionOptions{
		RequireCommit:         true,
		AllowScreen:           tk.Capabilities.AllowScreen,
		ScreenRights:          tk.Rights,
		RelayScreen:           tunnel.NewRelayScreenAttacher(dataDialer, hostAuth),
		RelayScreenMaxFrames:  maxFrames,
		RelayScreenMaxBytes:   maxBytes,
		ScreenHandler:         handler,
		ScreenPrepare:         prepare,
		ScreenPreparedHandler: preparedHandler,
	})
	t.Cleanup(func() { _ = hs.Close() })

	callerAuth := &tunnel.CallerAuth{
		ExpectedHostPub:    cr.boot.Grant.HostPubKey,
		DisklessX25519Priv: sec.CallerDataPriv,
		CheckDeadline:      dl.Check,
		CtlCheckDeadline:   ctlDL.Check,
	}
	rs := adbcap.NewRemoteSessionWithOptions(tk, callerTr, adbcap.RemoteSessionOptions{
		RelayScreen: tunnel.NewCallerRelayScreenAttacher(dataDialer, tk, callerAuth),
	})
	t.Cleanup(func() { _ = rs.Close() })

	sockRoot := screen.ShortTmpDirForTest(t)
	var proxy *screen.RemoteProxy
	if tk.Capabilities.AllowScreen {
		proxy, err = screen.StartRemoteProxy(screen.RemoteProxyConfig{
			Session:     rs,
			StateDir:    sockRoot,
			LeaseID:     tk.LeaseID,
			OpenRequest: openReq,
		})
		if err != nil {
			t.Fatalf("StartRemoteProxy: %v", err)
		}
		t.Cleanup(func() { _ = proxy.Close() })
	}

	return &testScreenPair{
		upstream:   upstream,
		bridge:     bridge,
		hostSess:   hs,
		remoteSess: rs,
		proxy:      proxy,
		hostTr:     hostTr,
		callerTr:   callerTr,
		ticket:     tk,
		stateDir:   stateDir,
		sockRoot:   sockRoot,
		brokerURL:  brokerURL,
		dialedChs:  dialedChs,
		parking:    parking,
	}
}

func assertZeroSecretCloseReport(t *testing.T, rep tunnel.CloseReport, forbidden ...string) {
	t.Helper()
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, bad := range forbidden {
		if bad != "" && strings.Contains(s, bad) {
			t.Fatalf("CloseReport leaked forbidden token %q: %s", bad, s)
		}
	}
}

// Proves Goal 02 direct QUIC screen lane: two typed native QUIC streams (video
// h2c + input c2h/acks h2c) with HKDF-derived keys, direct encoder defaults
// (1920/60/8M) and clamping, screen.sock 0600 inside 0500 dir, CloseReport
// screen counters with zero secrets, and RevokeDataBarrier stopping all host
// writes/injections while ctl still delivers owner_revoked.
func TestScreenLaneDirectQUICEndToEndAndBarrier(t *testing.T) {
	// Request values ABOVE direct defaults to prove host clamps down to 1920/60/8M.
	pair := startScreenLendPair(t, lend.RightsInteract, lend.TransportDirect, nil, 0, 0, tunnel.ScreenOpenRequest{
		MaxSize:      4096,
		MaxFPS:       120,
		VideoBitRate: 20_000_000,
	}, nil)

	if pair.callerTr.Path() != tunnel.PathDirectLAN {
		t.Fatalf("expected direct_lan path, got %q", pair.callerTr.Path())
	}
	// Verify zero relay dials occurred on direct path.
	pair.dialedChs.Range(func(k, _ any) bool {
		t.Fatalf("direct path unexpectedly dialed relay channel %v", k)
		return true
	})

	// Check 0600 screen.sock inside 0500 lease directory.
	sockPath := pair.proxy.SocketPath()
	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat screen.sock: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("screen.sock mode = %04o, want 0600", fi.Mode().Perm())
	}
	dirFI, err := os.Stat(filepath.Dir(sockPath))
	if err != nil {
		t.Fatalf("stat lease dir: %v", err)
	}
	if dirFI.Mode().Perm() != 0o500 {
		t.Fatalf("lease dir mode = %04o, want 0500", dirFI.Mode().Perm())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("screen.Dial over direct QUIC: %v", err)
	}
	defer cl.Close()

	if cl.Hello().Rights != screen.RightsInteract {
		t.Fatalf("hello rights = %q, want interact", cl.Hello().Rights)
	}

	// Verify direct encoder clamping (never raised above 1920/60/8M).
	instSCID, instJar, instArgs, ok := pair.upstream.LastInstanceInfo()
	if !ok {
		t.Fatal("expected fake scrcpy-server instance to be launched")
	}
	argsJoined := strings.Join(instArgs, " ")
	for _, want := range []string{"max_size=1920", "max_fps=60", "video_bit_rate=8000000"} {
		if !strings.Contains(argsJoined, want) {
			t.Fatalf("direct scrcpy args %q missing clamped default %q", argsJoined, want)
		}
	}

	// Verify direct uses TWO distinct native QUIC EncryptedConns (Video != Input).
	activeLane := pair.proxy.ActiveLaneForTest()
	if activeLane == nil || activeLane.Video == nil || activeLane.Input == nil || activeLane.Video == activeLane.Input {
		t.Fatalf("direct screen lane must use two distinct native QUIC EncryptedConns, got %+v", activeLane)
	}

	// 1. Shot works over direct QUIC video stream.
	shot, err := cl.Shot(ctx, false)
	if err != nil {
		t.Fatalf("direct Shot: %v", err)
	}
	if len(shot.AnnexB) == 0 || shot.FrameCount == 0 {
		t.Fatalf("direct Shot returned empty video: %+v", shot)
	}

	// 2. Typed input (touch + text) works over dedicated direct QUIC input stream.
	secretText := "top-secret-password-xyz"
	ack, err := cl.SendInput(ctx, screen.InputMessage{
		Op: "text", Epoch: cl.Hello().Epoch, Text: secretText,
	})
	if err != nil || !ack.OK {
		t.Fatalf("direct SendInput text: ack=%+v err=%v", ack, err)
	}

	// 3. Watch receives framed video over direct QUIC.
	var watchBuf bytes.Buffer
	wcl, err := screen.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("Dial watch client: %v", err)
	}
	defer wcl.Close()
	wstats, err := wcl.Watch(ctx, &watchBuf, false, 2)
	if err != nil {
		t.Fatalf("direct Watch: %v", err)
	}
	if wstats.Frames < 2 || watchBuf.Len() == 0 {
		t.Fatalf("direct Watch stats=%+v buf=%d", wstats, watchBuf.Len())
	}

	// 4. RevokeDataBarrier: after barrier returns, zero newly admitted host
	//    control writes can occur, scrcpy-server & jar are cleaned up, AND
	//    owner_revoked still delivers over independent ctl lane.
	var barrierReturned atomic.Bool
	var postBarrierWrites atomic.Int64
	pair.upstream.SetOnControlWrite(func(_ uint8, _ []byte) {
		if barrierReturned.Load() {
			postBarrierWrites.Add(1)
		}
	})

	if err := pair.hostSess.RevokeDataBarrier(envelope.CodePreempted); err != nil {
		t.Fatalf("RevokeDataBarrier: %v", err)
	}
	barrierReturned.Store(true)

	// Attempt post-barrier input injection: must fail and produce zero host writes.
	_, _ = cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4})
	if postBarrierWrites.Load() != 0 {
		t.Fatalf("detected %d host control writes after RevokeDataBarrier", postBarrierWrites.Load())
	}

	// Independent ctl lane is STILL alive after RevokeDataBarrier for owner_revoked.
	nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ncancel()
	if err := pair.hostSess.NotifyOwnerRevoked(nctx, string(tunnel.CauseOwnerRevoked), "owner stopped"); err != nil {
		t.Fatalf("NotifyOwnerRevoked after RevokeDataBarrier: %v", err)
	}
	if _, ok := pair.remoteSess.TerminalNotice(); !ok {
		t.Fatalf("caller did not receive owner_revoked notice over ctl")
	}

	// Verify device cleanup (no alive scrcpy process and no jar left).
	if pair.upstream.HasAliveScrcpy(instSCID) {
		t.Fatalf("scrcpy-server %s still alive after RevokeDataBarrier", instSCID)
	}
	if pair.upstream.HasFile(instJar) {
		t.Fatalf("scrcpy jar %s still on device after RevokeDataBarrier", instJar)
	}

	// Verify CloseReport screen telemetry and zero secrets/IPs/input contents.
	_ = pair.hostSess.Close()
	hRep := pair.hostSess.CloseReport()
	cRep := pair.remoteSess.CloseReport()
	if hRep.ScreenSessions != 1 || hRep.ScreenTxFrames == 0 || hRep.ScreenTxBytes == 0 {
		t.Fatalf("host CloseReport missing screen stats: %+v", hRep)
	}
	if cRep.ScreenSessions != 1 || cRep.ScreenRxFrames == 0 || cRep.ScreenRxBytes == 0 {
		t.Fatalf("caller CloseReport missing screen stats: %+v", cRep)
	}
	assertZeroSecretCloseReport(t, hRep, secretText, "127.0.0.1", "stun:", "USB-SCR-LANE")
	assertZeroSecretCloseReport(t, cRep, secretText, "127.0.0.1", "stun:", "USB-SCR-LANE")
}

// Proves Goal 02 relay `/v1/data?channel=v1-1` (no smux) and the complete
// spec §3.3 capability matrix for info, view, interact, and debug, plus relay
// encoder defaults (1024/20/1M) and clamping.
func TestScreenLaneRelayCapabilityMatrix(t *testing.T) {
	// 1. info: fixed props allowed, shell refused, open_screen refused.
	t.Run("info", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenLendPair(t, lend.RightsInfo, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil)
		info, err := pair.remoteSess.DeviceInfo(ctx)
		if err != nil || info.State != "device" {
			t.Fatalf("info DeviceInfo = (%+v, %v), want state=device", info, err)
		}
		if _, err := pair.remoteSess.OpenService(ctx, "shell:id"); err == nil {
			t.Fatalf("info unexpectedly allowed shell:id")
		}
		if _, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil {
			t.Fatalf("info unexpectedly allowed open_screen")
		} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
			t.Fatalf("info open_screen err = %v, want service_not_allowed", err)
		}
	})

	// 2. view: screen video + host-only RESET_VIDEO allowed; input, fixed props,
	//    state, features, and ADB shell ALL refused; Ticket.DeviceProps empty.
	t.Run("view", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenLendPair(t, lend.RightsView, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{
			MaxSize:      1920, // above relay default 1024 -> must clamp to 1024
			MaxFPS:       60,   // above relay default 20 -> must clamp to 20
			VideoBitRate: 8_000_000,
		}, nil)
		if len(pair.ticket.DeviceProps) != 0 {
			t.Fatalf("view ticket unexpectedly carries DeviceProps: %+v", pair.ticket.DeviceProps)
		}
		// Fixed props, state, features, and shell must fail closed.
		if _, err := pair.remoteSess.DeviceInfo(ctx); err == nil {
			t.Fatalf("view unexpectedly allowed DeviceInfo")
		}
		if _, err := pair.remoteSess.DeviceFeatures(ctx); err == nil {
			t.Fatalf("view unexpectedly allowed DeviceFeatures")
		}
		for _, svc := range []string{"shell:id", "shell:getprop ro.product.model", "sync:", "localabstract:scrcpy_12345678"} {
			if _, err := pair.remoteSess.OpenService(ctx, svc); err == nil {
				t.Fatalf("view unexpectedly allowed ADB service %q", svc)
			}
		}

		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("view screen.Dial: %v", err)
		}
		defer cl.Close()

		// Verify dedicated relay channel=v1-1 WS was dialed (NO smux).
		if _, ok := pair.dialedChs.Load("v1-1:host"); !ok {
			t.Fatalf("expected host to dial /v1/data?channel=v1-1")
		}
		if _, ok := pair.dialedChs.Load("v1-1:caller"); !ok {
			t.Fatalf("expected caller to dial /v1/data?channel=v1-1")
		}

		// Verify relay defaults clamped to 1024/20/1M.
		_, _, instArgs, _ := pair.upstream.LastInstanceInfo()
		argsJoined := strings.Join(instArgs, " ")
		for _, want := range []string{"max_size=1024", "max_fps=20", "video_bit_rate=1000000"} {
			if !strings.Contains(argsJoined, want) {
				t.Fatalf("relay scrcpy args %q missing clamped default %q", argsJoined, want)
			}
		}

		// Shot + --fresh (host-only RESET_VIDEO) succeed.
		if _, err := cl.Shot(ctx, false); err != nil {
			t.Fatalf("view Shot: %v", err)
		}
		if _, err := cl.Shot(ctx, true); err != nil {
			t.Fatalf("view Shot --fresh: %v", err)
		}

		// Input MUST be refused under view.
		if _, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "touch", Epoch: cl.Hello().Epoch, Action: "down", X: 100, Y: 100,
		}); err == nil || envelope.As(err).Code != envelope.CodeServiceNotAllowed {
			t.Fatalf("view input err = %v, want service_not_allowed", err)
		}
	})

	// 3. interact: video + allowlisted input allowed; disallowed opcodes refused;
	//    fixed props, state, and ADB shell refused; caller lowering works.
	t.Run("interact", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenLendPair(t, lend.RightsInteract, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{
			MaxSize:      720,
			MaxFPS:       15,
			VideoBitRate: 500_000,
		}, nil)
		if _, err := pair.remoteSess.DeviceInfo(ctx); err == nil {
			t.Fatalf("interact unexpectedly allowed DeviceInfo")
		}
		if _, err := pair.remoteSess.OpenService(ctx, "shell:id"); err == nil {
			t.Fatalf("interact unexpectedly allowed shell:id")
		}
		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("interact screen.Dial: %v", err)
		}
		defer cl.Close()

		// Verify caller lowering was honored.
		_, _, instArgs, _ := pair.upstream.LastInstanceInfo()
		argsJoined := strings.Join(instArgs, " ")
		for _, want := range []string{"max_size=720", "max_fps=15", "video_bit_rate=500000"} {
			if !strings.Contains(argsJoined, want) {
				t.Fatalf("relay lowered args %q missing %q", argsJoined, want)
			}
		}

		// Allowlisted input succeeds.
		if ack, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4,
		}); err != nil || !ack.OK {
			t.Fatalf("interact allowlisted key: ack=%+v err=%v", ack, err)
		}
		// Disallowed opcode (SET_CLIPBOARD = 9) refused.
		badOp := uint8(9)
		if _, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "key", Epoch: cl.Hello().Epoch, ScrcpyOpcode: &badOp, Action: "down", Keycode: 4,
		}); err == nil || envelope.As(err).Code != envelope.CodeServiceNotAllowed {
			t.Fatalf("interact disallowed opcode err = %v, want service_not_allowed", err)
		}
	})

	// 4. debug: both ADB shell/props AND screen video+input succeed, while
	//    forward/reverse/DevTools/localabstract:scrcpy* stay refused.
	t.Run("debug", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil)
		info, err := pair.remoteSess.DeviceInfo(ctx)
		if err != nil || info.State != "device" {
			t.Fatalf("debug DeviceInfo = (%+v, %v)", info, err)
		}
		st, err := pair.remoteSess.OpenService(ctx, "shell:id")
		if err != nil {
			t.Fatalf("debug shell:id: %v", err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()
		for _, bad := range []string{"localabstract:chrome_devtools_remote", "localabstract:scrcpy_12345678"} {
			if _, err := pair.remoteSess.OpenService(ctx, bad); err == nil {
				t.Fatalf("debug unexpectedly allowed %q", bad)
			}
		}
		if err := pair.remoteSess.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil {
			t.Fatalf("debug unexpectedly allowed reverse")
		}
		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("debug screen.Dial: %v", err)
		}
		defer cl.Close()
		if _, err := cl.Shot(ctx, false); err != nil {
			t.Fatalf("debug Shot: %v", err)
		}
		if ack, err := cl.SendInput(ctx, screen.InputMessage{
			Op: "text", Epoch: cl.Hello().Epoch, Text: "hi",
		}); err != nil || !ack.OK {
			t.Fatalf("debug SendInput: ack=%+v err=%v", ack, err)
		}
	})
}

// Proves per-lease relay ScreenBudget exhaustion: hitting cap ends the screen
// session cleanly with screen_budget_exhausted while the lease & ADB continue,
// device scrcpy-server + jar are cleaned up, and explicit Caller reopening
// NEVER raises the per-lease ceiling. Also proves explicit reopen BEFORE cap
// exhaustion succeeds on screen-2 while preserving cumulative spent budget.
func TestScreenLaneRelayPerLeaseBudgetAndReopen(t *testing.T) {
	// Part A: Explicit reopen BEFORE cap exhaustion works and preserves spent budget.
	t.Run("reopen_preserves_cumulative_budget", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		up := screen.StartFakeUpstreamForTest(t, "USB-REOPEN-1")
		pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, 200, 1<<20, tunnel.ScreenOpenRequest{}, nil)

		cl1, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("Dial gen1: %v", err)
		}
		if _, err := cl1.Shot(ctx, false); err != nil {
			t.Fatalf("Shot gen1: %v", err)
		}
		_ = cl1.Close()

		usedAfterGen1, _, exhausted := pair.hostSess.ScreenBudget().Used()
		if usedAfterGen1 == 0 || exhausted {
			t.Fatalf("expected non-zero unexhausted budget after gen1, got frames=%d exhausted=%v", usedAfterGen1, exhausted)
		}

		// Close remote screen lane and explicitly reopen (channel=v1-2).
		pair.proxy.CloseRemoteLaneForTest(&screen.EndMessage{Code: envelope.CodeSlotOffline, Message: "client reopen test"})
		cl2, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("Dial gen2 reopen: %v", err)
		}
		defer cl2.Close()
		if _, err := cl2.Shot(ctx, false); err != nil {
			t.Fatalf("Shot gen2: %v", err)
		}
		if _, ok := pair.dialedChs.Load("v1-2:caller"); !ok {
			t.Fatalf("expected reopened session to dial channel screen-2")
		}
		usedAfterGen2, _, _ := pair.hostSess.ScreenBudget().Used()
		if usedAfterGen2 <= usedAfterGen1 {
			t.Fatalf("reopen reset budget instead of accumulating: gen1=%d gen2=%d", usedAfterGen1, usedAfterGen2)
		}
	})

	// Part B: Hitting budget ends screen with screen_budget_exhausted, lease continues,
	// hard ceiling is NEVER overspent, and reopen is refused immediately.
	t.Run("exhaustion_ends_screen_keeps_lease_refuses_reopen", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		up := screen.StartFakeUpstreamForTest(t, "USB-BUDGET-1")
		up.SetContinuous(15*time.Millisecond, 0)

		// Tight 14-frame per-lease ceiling (3 handshake + hello + video/ctrl + 2-frame reserve).
		const capFrames = 14
		const capBytes = 1 << 20
		pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, capFrames, capBytes, tunnel.ScreenOpenRequest{}, nil)

		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("Dial: %v", err)
		}
		var buf bytes.Buffer
		_, watchErr := cl.Watch(ctx, &buf, false, 100)
		_ = cl.Close()
		if watchErr == nil || envelope.As(watchErr).Code != envelope.CodeScreenBudgetExhausted {
			t.Fatalf("expected screen_budget_exhausted from Watch, got %v", watchErr)
		}

		// Hard ceiling MUST NEVER be exceeded (even including final RecordEnd).
		usedF, usedB, exhausted := pair.hostSess.ScreenBudget().Used()
		if !exhausted || usedF > capFrames || usedB > capBytes {
			t.Fatalf("budget overspent or not marked exhausted: used=(%d/%d frames, %d/%d bytes) exhausted=%v",
				usedF, capFrames, usedB, capBytes, exhausted)
		}

		// Lease & ADB tunnel MUST still be active!
		st, err := pair.remoteSess.OpenService(ctx, "shell:id")
		if err != nil {
			t.Fatalf("ADB lease died after screen_budget_exhausted: %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if !strings.Contains(string(out), "ok") {
			t.Fatalf("unexpected shell:id output after budget exhaustion: %q", string(out))
		}

		// Explicit Caller reopen MUST be refused with screen_budget_exhausted
		// WITHOUT dialing a new relay WS channel.
		if _, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil || envelope.As(err).Code != envelope.CodeScreenBudgetExhausted {
			t.Fatalf("reopen after budget exhaustion = %v, want screen_budget_exhausted", err)
		}
		if _, dialed := pair.dialedChs.Load("v1-2:host"); dialed {
			t.Fatalf("host unexpectedly dialed screen-2 after budget exhaustion")
		}
		if _, err := screen.Dial(ctx, pair.proxy.SocketPath()); err == nil || envelope.As(err).Code != envelope.CodeScreenBudgetExhausted {
			t.Fatalf("screen.Dial reopen after budget exhaustion = %v, want screen_budget_exhausted", err)
		}

		// CloseReport reflects ScreenBudgetHit == true with zero secrets.
		hRep := pair.hostSess.CloseReport()
		cRep := pair.remoteSess.CloseReport()
		if !hRep.ScreenBudgetHit || !cRep.ScreenBudgetHit {
			t.Fatalf("expected ScreenBudgetHit=true on both CloseReports, got host=%+v caller=%+v", hRep, cRep)
		}
	})

	// Part C (P1-2): Reopen with insufficient remaining budget (< 3 handshake + 2 reserve)
	// fails cleanly on open_screen RPC without dialing a new WS, and a failed handshake
	// is still charged against the per-lease ceiling.
	t.Run("insufficient_reopen_rejected_before_dial_and_failed_handshake_charged", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// 1. Reopen with < 5 remaining frames after gen1 fails cleanly before WS dial.
		up := screen.StartFakeUpstreamForTest(t, "USB-BUDGET-REOPEN")
		// Gen1 handshake (3) + hello (1) + shot req/frames/ack (~6) = ~10 frames, leaving < 5 of 13.
		pair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up, 13, 1<<20, tunnel.ScreenOpenRequest{}, nil)
		cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
		if err != nil {
			t.Fatalf("Dial gen1: %v", err)
		}
		if _, err := cl.Shot(ctx, false); err != nil {
			t.Fatalf("Shot gen1: %v", err)
		}
		_ = cl.Close()
		pair.proxy.CloseRemoteLaneForTest(&screen.EndMessage{Code: envelope.CodeSlotOffline, Message: "reopen"})
		if _, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{}); err == nil || envelope.As(err).Code != envelope.CodeScreenBudgetExhausted {
			t.Fatalf("insufficient reopen = %v, want screen_budget_exhausted", err)
		}
		if _, dialed := pair.dialedChs.Load("v1-2:host"); dialed {
			t.Fatalf("host dialed screen-2 despite insufficient remaining handshake budget")
		}

		// 2. Failed handshake STILL consumes reserved handshake frames (not free).
		var failScreen atomic.Bool
		failScreen.Store(true)
		pair2 := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, nil, 10, 1<<20, tunnel.ScreenOpenRequest{}, func(base tunnel.DataChannelDialer) tunnel.DataChannelDialer {
			return func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
				if failScreen.Load() && role == "host" && strings.HasPrefix(channel, "v") {
					return nil, errors.New("injected relay screen dial failure")
				}
				return base(dctx, leaseID, channel, role)
			}
		})
		shortCtx, shortCancel := context.WithTimeout(ctx, 400*time.Millisecond)
		_, _ = pair2.remoteSess.OpenScreen(shortCtx, tunnel.ScreenOpenRequest{})
		shortCancel()
		usedF, usedB, _ := pair2.hostSess.ScreenBudget().Used()
		if usedF < 3 || usedB < 512 {
			t.Fatalf("failed handshake was free: usedF=%d usedB=%d, want >= (3, 512)", usedF, usedB)
		}
	})
}

// Proves RevokeDataBarrier over Relay `/v1/data?channel=v1-1`: held touches/keys
// flush synthetic UP/CANCEL to the device BEFORE RevokeDataBarrier returns, after
// barrier return there are zero newly admitted host writes/injections, device cleanup
// completes, and owner_revoked still delivers over independent ctl.
func TestScreenLaneRelayRevokeDataBarrier(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-REL-REV")
	pair := startScreenLendPair(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil)

	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer cl.Close()

	// Press and HOLD a key (and a touch pointer) without releasing before Owner Stop!
	if ack, err := cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "down", Keycode: 4}); err != nil || !ack.OK {
		t.Fatalf("pre-revoke key down: ack=%+v err=%v", ack, err)
	}
	if ack, err := cl.SendInput(ctx, screen.InputMessage{
		Op: "touch", Epoch: cl.Hello().Epoch, Action: "down", PointerID: 1,
		X: 100, Y: 200, Width: 1080, Height: 2400, Pressure: 1.0,
	}); err != nil || !ack.OK {
		t.Fatalf("pre-revoke touch down: ack=%+v err=%v", ack, err)
	}
	instSCID, instJar, _, _ := up.LastInstanceInfo()

	var barrierDone atomic.Bool
	var preBarrierKeyUp atomic.Int64
	var preBarrierTouchUp atomic.Int64
	var postWrites atomic.Int64
	up.SetOnControlWrite(func(op uint8, raw []byte) {
		if barrierDone.Load() {
			postWrites.Add(1)
			return
		}
		// scrcpy INJECT_KEYCODE=0 with action UP=1 at raw[1];
		// scrcpy INJECT_TOUCH_EVENT=2 with action UP=1 or CANCEL=3 at raw[1].
		if op == 0 && len(raw) >= 2 && raw[1] == 1 {
			preBarrierKeyUp.Add(1)
		}
		if op == 2 && len(raw) >= 2 && (raw[1] == 1 || raw[1] == 3) {
			preBarrierTouchUp.Add(1)
		}
	})

	if err := pair.hostSess.RevokeDataBarrier(envelope.CodePreempted); err != nil {
		t.Fatalf("RevokeDataBarrier: %v", err)
	}
	// The barrier closed the control socket, so whatever the device reads
	// from now on was written before it returned; give its reader the time.
	for deadline := time.Now().Add(time.Second); (preBarrierKeyUp.Load() == 0 || preBarrierTouchUp.Load() == 0) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	barrierDone.Store(true)

	if preBarrierKeyUp.Load() == 0 || preBarrierTouchUp.Load() == 0 {
		t.Fatalf("expected synthetic UP/CANCEL before RevokeDataBarrier returned, got keyUp=%d touchUp=%d",
			preBarrierKeyUp.Load(), preBarrierTouchUp.Load())
	}

	_, _ = cl.SendInput(ctx, screen.InputMessage{Op: "key", Epoch: cl.Hello().Epoch, Action: "up", Keycode: 4})
	if postWrites.Load() != 0 {
		t.Fatalf("detected %d post-barrier host control writes", postWrites.Load())
	}

	nctx, ncancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ncancel()
	if err := pair.hostSess.NotifyOwnerRevoked(nctx, string(tunnel.CauseOwnerRevoked), "owner stopped"); err != nil {
		t.Fatalf("NotifyOwnerRevoked after relay barrier: %v", err)
	}
	if up.HasAliveScrcpy(instSCID) || up.HasFile(instJar) {
		t.Fatalf("scrcpy cleanup incomplete after relay RevokeDataBarrier")
	}
}

// countingWSRelay wraps an upstream broker WebSocket server and records exact
// encrypted binary WebSocket frame counts and wire bytes in both directions,
// with optional per-direction latency and bandwidth pacing for saturation tests.
type countingWSRelay struct {
	srv        *httptest.Server
	h2cFrames  atomic.Uint64
	h2cBytes   atomic.Uint64
	c2hFrames  atomic.Uint64
	c2hBytes   atomic.Uint64
	dataFrames atomic.Uint64
	dataBytes  atomic.Uint64
	ctlFrames  atomic.Uint64
	ctlBytes   atomic.Uint64
	h2cPaceMu  sync.Mutex
	h2cNext    time.Time
	c2hPaceMu  sync.Mutex
	c2hNext    time.Time
}

func paceDir(mu *sync.Mutex, next *time.Time, n int, bytesPerSec int64) {
	if bytesPerSec <= 0 {
		return
	}
	dur := time.Duration(int64(n) * int64(time.Second) / bytesPerSec)
	mu.Lock()
	now := time.Now()
	if next.Before(now) {
		*next = now
	}
	*next = next.Add(dur)
	target := *next
	mu.Unlock()
	if wait := time.Until(target); wait > 0 {
		time.Sleep(wait)
	}
}

func startCountingWSRelay(t *testing.T, upstreamBrokerURL string, oneWayDelay time.Duration, h2cBytesPerSec int64) *countingWSRelay {
	t.Helper()
	wsBase := strings.Replace(upstreamBrokerURL, "http://", "ws://", 1)
	r := &countingWSRelay{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ch := req.URL.Query().Get("channel")
		role := req.URL.Query().Get("role")
		clientWS, err := websocket.Accept(w, req, &websocket.AcceptOptions{
			CompressionMode:    websocket.CompressionDisabled,
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer clientWS.CloseNow()
		clientWS.SetReadLimit(512 * 1024)

		target := wsBase + "/v1/data?" + req.URL.RawQuery
		upWS, _, err := websocket.Dial(req.Context(), target, &websocket.DialOptions{
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			return
		}
		defer upWS.CloseNow()
		upWS.SetReadLimit(512 * 1024)

		var wg sync.WaitGroup
		wg.Add(2)
		// clientWS -> upWS (this peer's TX) with realistic serialization bandwidth
		// and pipelined one-way propagation delay (in-flight frames overlap in the pipe).
		go func() {
			defer wg.Done()
			type delayedMsg struct {
				mt      websocket.MessageType
				payload []byte
				deliver time.Time
			}
			pipeCh := make(chan delayedMsg, 256)
			pipeDone := make(chan struct{})
			go func() {
				defer close(pipeDone)
				for dm := range pipeCh {
					if wait := time.Until(dm.deliver); wait > 0 {
						select {
						case <-time.After(wait):
						case <-req.Context().Done():
							return
						}
					}
					if err := upWS.Write(req.Context(), dm.mt, dm.payload); err != nil {
						return
					}
				}
			}()
			defer func() {
				close(pipeCh)
				<-pipeDone
			}()

			for {
				mt, msg, err := clientWS.Read(req.Context())
				if err != nil {
					_ = upWS.CloseNow()
					return
				}
				deliverAt := time.Now()
				if strings.HasPrefix(ch, "v") {
					if role == "host" {
						r.h2cFrames.Add(1)
						r.h2cBytes.Add(uint64(len(msg)))
						paceDir(&r.h2cPaceMu, &r.h2cNext, len(msg), h2cBytesPerSec)
						deliverAt = time.Now()
					} else {
						r.c2hFrames.Add(1)
						r.c2hBytes.Add(uint64(len(msg)))
						paceDir(&r.c2hPaceMu, &r.c2hNext, len(msg), h2cBytesPerSec)
						deliverAt = time.Now()
					}
					if oneWayDelay > 0 {
						deliverAt = deliverAt.Add(oneWayDelay)
					}
				} else if ch == tunnel.ChannelData || tunnel.IsRelayCtlChannel(ch) {
					// Relay screen input and acks ride ctl (v0.9.0 spec §12),
					// so ctl shares the link's delay and bandwidth too.
					if ch == tunnel.ChannelData {
						r.dataFrames.Add(1)
						r.dataBytes.Add(uint64(len(msg)))
					} else {
						r.ctlFrames.Add(1)
						r.ctlBytes.Add(uint64(len(msg)))
					}
					// Share each direction's bandwidth bucket between screen and data
					// so bulk ADB contends with screen on the same physical link.
					if role == "host" {
						paceDir(&r.h2cPaceMu, &r.h2cNext, len(msg), h2cBytesPerSec)
					} else {
						paceDir(&r.c2hPaceMu, &r.c2hNext, len(msg), h2cBytesPerSec)
					}
					deliverAt = time.Now()
					if oneWayDelay > 0 {
						deliverAt = deliverAt.Add(oneWayDelay)
					}
				}
				cp := append([]byte(nil), msg...)
				select {
				case pipeCh <- delayedMsg{mt: mt, payload: cp, deliver: deliverAt}:
				case <-req.Context().Done():
					return
				}
			}
		}()
		// upWS -> clientWS (peer's TX, already counted on peer's clientWS -> upWS leg)
		go func() {
			defer wg.Done()
			for {
				mt, msg, err := upWS.Read(req.Context())
				if err != nil {
					_ = clientWS.CloseNow()
					return
				}
				if err := clientWS.Write(req.Context(), mt, msg); err != nil {
					return
				}
			}
		}()
		wg.Wait()
	}))
	t.Cleanup(func() {
		r.srv.CloseClientConnections()
		r.srv.Close()
	})
	return r
}

func (r *countingWSRelay) dialer(routeID string) tunnel.DataChannelDialer {
	d, err := lend.NewLendDataDialer(r.srv.URL, routeID, nil)
	if err != nil {
		panic(err)
	}
	return d
}

// Hermetic relay saturation test (spec §3.4): continuously blasts 20 fps ~6.25 KB
// video (1 Mbps) over the single full-duplex `/v1/data?channel=v1-1` WS under
// 20 ms one-way delay + 1.25 Mbps h2c pacing while concurrently pumping bulk ADB
// on `channel=data`, and proves input->ack latency does NOT stall behind video.
func TestScreenLaneRelaySaturationInputLatency(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	bs2, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts2 := httptest.NewServer(bs2.Handler())
	defer func() {
		cctx, cc := context.WithTimeout(context.Background(), 2*time.Second)
		_ = bs2.Close(cctx)
		cc()
		ts2.CloseClientConnections()
		ts2.Close()
	}()
	paced2 := startCountingWSRelay(t, ts2.URL+"/slot", 15*time.Millisecond, 150_000) // ~1.2 Mbps h2c, ~30 ms RTT

	up2 := screen.StartFakeUpstreamForTest(t, "USB-REL-SAT2")
	up2.SetContinuous(50*time.Millisecond, 6250) // 20 fps, 1 Mbps

	satPair := startScreenLendPair(t, lend.RightsDebug, lend.TransportRelay, up2, 0, 0, tunnel.ScreenOpenRequest{}, func(_ tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return paced2.dialer("sat-route-01")
	})

	// 1. Measure baseline echo RTT before video starts.
	inClient, err := screen.Dial(ctx, satPair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial input client: %v", err)
	}
	defer inClient.Close()

	baseRTT, err := inClient.Echo(ctx, 100)
	if err != nil {
		t.Fatalf("baseline Echo: %v", err)
	}

	// 2. Start continuous 20 fps video watch client.
	watchCtx, watchCancel := context.WithCancel(ctx)
	defer watchCancel()
	wClient, err := screen.Dial(ctx, satPair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial watch client: %v", err)
	}
	defer wClient.Close()
	watchDone := make(chan struct{})
	var watchFrames atomic.Int64
	go func() {
		defer close(watchDone)
		st, _ := wClient.Watch(watchCtx, io.Discard, false, 0)
		watchFrames.Store(int64(st.Frames))
	}()

	// 3. Concurrently push continuous bulk ADB over channel=data for the ENTIRE
	//    duration of the input timing window so video + bulk genuinely overlap.
	bulkCtx, bulkCancel := context.WithCancel(ctx)
	defer bulkCancel()
	bulkDone := make(chan struct{})
	var bulkBytesTotal atomic.Int64
	var bulkBytesDuringInputs atomic.Int64
	var inInputWindow atomic.Bool
	go func() {
		defer close(bulkDone)
		st, err := satPair.remoteSess.OpenService(bulkCtx, "shell:bulk_sink")
		if err != nil {
			return
		}
		defer st.Close()
		chunk := bytes.Repeat([]byte("A"), 8*1024)
		for bulkCtx.Err() == nil {
			n, werr := st.Write(chunk)
			if n > 0 {
				bulkBytesTotal.Add(int64(n))
				if inInputWindow.Load() {
					bulkBytesDuringInputs.Add(int64(n))
				}
			}
			if werr != nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()

	// Wait briefly for video stream to reach steady-state 20 fps saturation,
	// then refresh inClient's Hello epoch via Echo before timing inputs.
	time.Sleep(350 * time.Millisecond)
	if _, err := inClient.Echo(ctx, 101); err != nil {
		t.Fatalf("post-stream Echo: %v", err)
	}

	// 4. Measure 25 typed input -> ack round trips under active video + bulk ADB.
	const samples = 25
	latencies := make([]time.Duration, 0, samples)
	inInputWindow.Store(true)
	for i := 0; i < samples; i++ {
		var (
			t0  time.Time
			ack screen.AckMessage
			err error
		)
		for attempt := 0; attempt < 4; attempt++ {
			t0 = time.Now()
			ack, err = inClient.SendInput(ctx, screen.InputMessage{
				Op: "key", Epoch: inClient.Hello().Epoch, Action: "down", Keycode: 4,
			})
			if err != nil && envelope.As(err).Code == envelope.CodeSuperseded {
				// Epoch rotated due to host RESET_VIDEO under shared-link saturation;
				// inClient.Hello() is already synced from the preceding RecordHello.
				continue
			}
			break
		}
		if err != nil || !ack.OK {
			t.Fatalf("saturated SendInput %d failed: ack=%+v err=%v", i, ack, err)
		}
		latencies = append(latencies, time.Since(t0))
		time.Sleep(30 * time.Millisecond)
	}
	inInputWindow.Store(false)

	bulkCancel()
	watchCancel()
	<-watchDone
	<-bulkDone

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	maxLat := latencies[len(latencies)-1]

	t.Logf("RELAY SATURATION: baseline_echo_rtt=%v input_ack_p50=%v p95=%v max=%v video_frames=%d bulk_overlap_bytes=%d h2c_ws_frames=%d c2h_ws_frames=%d data_ws_bytes=%d",
		baseRTT, p50, p95, maxLat, watchFrames.Load(), bulkBytesDuringInputs.Load(), paced2.h2cFrames.Load(), paced2.c2hFrames.Load(), paced2.dataBytes.Load())

	if watchFrames.Load() < 15 {
		t.Fatalf("expected >= 15 saturated video frames during test, got %d", watchFrames.Load())
	}
	if bulkBytesDuringInputs.Load() < 64*1024 {
		t.Fatalf("expected >= 64 KiB concurrent bulk ADB during input window, got %d bytes", bulkBytesDuringInputs.Load())
	}
	// Spec §3.4: input/ack latency must NOT suffer behind video (stay well within
	// baseRTT + 150 ms under race detector & 1.2 Mbps saturation).
	limit := baseRTT + 150*time.Millisecond
	if p95 > limit {
		t.Fatalf("saturated input/ack p95 %v exceeded %v (baseRTT=%v)", p95, limit, baseRTT)
	}
}

// Hermetic 2-hour relay message envelope verification (spec §3.4):
// Measures ACTUAL encrypted WebSocket binary frames and wire bytes in BOTH
// directions on `/v1/data?channel=v1-1` over a real 3-second continuous-motion
// 20 fps / 1 Mbps session (including 3-frame E2EE handshake, Hello, Stream setup,
// 6,250 B video payloads, <=4/s standalone credits, and interactive inputs), and
// verifies exact per-frame wire overhead and 2-hour (7,200 s) totals against the
// 200,000-frame and 1 GiB Cloudflare Worker channel caps.
func TestScreenLaneRelay2HourMessageEnvelope(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		cctx, cc := context.WithTimeout(context.Background(), 2*time.Second)
		_ = bs.Close(cctx)
		cc()
		ts.CloseClientConnections()
		ts.Close()
	}()
	meter := startCountingWSRelay(t, ts.URL+"/slot", 0, 0)

	up := screen.StartFakeUpstreamForTest(t, "USB-ENV-2H")
	up.SetContinuous(50*time.Millisecond, 6250) // exact 20 fps, 1 Mbps (6,250 B/frame)

	pair := startScreenLendPair(t, lend.RightsInteract, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, func(_ tunnel.DataChannelDialer) tunnel.DataChannelDialer {
		return meter.dialer("env-2h-route")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Run a real 3-second continuous-motion session (60 frames @ 20 fps) with
	// real CreditPacer (<=4/s standalone credits) + 3 interactive input events.
	wcl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial watch: %v", err)
	}
	defer wcl.Close()

	icl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial input: %v", err)
	}
	defer icl.Close()

	const targetFrames = 60 // 3.0 seconds of continuous motion at 20 fps
	t0 := time.Now()
	watchDone := make(chan screen.WatchStats, 1)
	go func() {
		st, werr := wcl.Watch(ctx, io.Discard, false, targetFrames)
		if werr != nil {
			t.Errorf("Watch: %v", werr)
		}
		watchDone <- st
	}()

	// Inject 3 interactive inputs during the 3-second window (1 input/sec).
	for i := 0; i < 3; i++ {
		time.Sleep(750 * time.Millisecond)
		if ack, ierr := icl.SendInput(ctx, screen.InputMessage{
			Op: "key", Epoch: icl.Hello().Epoch, Action: "down", Keycode: 4,
		}); ierr != nil || !ack.OK {
			t.Fatalf("SendInput %d: ack=%+v err=%v", i, ack, ierr)
		}
	}

	wstats := <-watchDone
	elapsed := time.Since(t0)

	h2cF := meter.h2cFrames.Load()
	h2cB := meter.h2cBytes.Load()
	c2hF := meter.c2hFrames.Load()
	c2hB := meter.c2hBytes.Load()
	totF := h2cF + c2hF
	totB := h2cB + c2hB

	// Cross-check host ScreenBudget accounting matches the WebSocket wire meter closely.
	budF, budB, exhausted := pair.hostSess.ScreenBudget().Used()
	if exhausted {
		t.Fatalf("3s session unexpectedly exhausted 2h budget")
	}

	// Verify standalone credit rate stayed <= 4/s + setup messages.
	// Over ~3s: setup (2 hs c2h + echo + stream + credit_rtt + 3 inputs = 8) + <= 4/s * 3.5s (14) <= 24 c2h frames.
	if c2hF > 26 {
		t.Fatalf("c2h encrypted WS frames = %d over %v (exceeds <=4/s standalone credit bound!)", c2hF, elapsed)
	}

	// Exact 2-hour (7,200 s) projection directly from measured per-frame wire sizes:
	// - Video h2c: 20 fps * 7200 s = 144,000 encrypted WS frames
	// - Standalone credits c2h: 4/s * 7200 s = 28,800 encrypted WS frames (worst-case zero piggyback)
	// - Interactive input + ack (e.g. 1 input/s -> 7,200 c2h + 7,200 h2c = 14,400 frames;
	//   actually piggybacks credits, reducing standalone credits!)
	avgH2CWireBytes := float64(h2cB) / float64(h2cF)
	avgC2HWireBytes := float64(c2hB) / float64(c2hF)
	projVideoFrames := uint64(144_000)
	projCreditFrames := uint64(28_800)
	projSetupFrames := uint64(10)
	projTotalFrames := projVideoFrames + projCreditFrames + projSetupFrames
	projTotalBytes := uint64(float64(projVideoFrames)*avgH2CWireBytes + float64(projCreditFrames+projSetupFrames)*avgC2HWireBytes)

	t.Logf("2H RELAY ENVELOPE MEASURED (%v, %d video frames):", elapsed.Round(time.Millisecond), wstats.Frames)
	t.Logf("  actual_ws_h2c_frames=%d actual_ws_h2c_bytes=%d (avg=%.1f B/frame)", h2cF, h2cB, avgH2CWireBytes)
	t.Logf("  actual_ws_c2h_frames=%d actual_ws_c2h_bytes=%d (avg=%.1f B/frame)", c2hF, c2hB, avgC2HWireBytes)
	t.Logf("  actual_ws_total_frames=%d actual_ws_total_bytes=%d host_budget_frames=%d host_budget_bytes=%d", totF, totB, budF, budB)
	t.Logf("  projected_2h_frames=%d / %d (%.1f%%) projected_2h_bytes=%d / %d (%.1f%%)",
		projTotalFrames, tunnel.DefaultRelayScreenMaxFrames,
		100.0*float64(projTotalFrames)/float64(tunnel.DefaultRelayScreenMaxFrames),
		projTotalBytes, tunnel.DefaultRelayScreenMaxBytes,
		100.0*float64(projTotalBytes)/float64(tunnel.DefaultRelayScreenMaxBytes),
	)

	if projTotalFrames >= tunnel.DefaultRelayScreenMaxFrames {
		t.Fatalf("2h projected frames %d >= cap %d", projTotalFrames, tunnel.DefaultRelayScreenMaxFrames)
	}
	if projTotalBytes >= tunnel.DefaultRelayScreenMaxBytes {
		t.Fatalf("2h projected bytes %d >= cap %d", projTotalBytes, tunnel.DefaultRelayScreenMaxBytes)
	}
	// Assert host ScreenBudget tracks actual encrypted WebSocket frames/bytes
	// closely (<= 2 in-flight trailing frames allowed at measurement instant).
	if budF == 0 || budB == 0 {
		t.Fatalf("host ScreenBudget recorded zero: frames=%d bytes=%d", budF, budB)
	}
	// v0.9.0 spec §12: relay screen input and acks ride ctl c1, so the
	// screen's actual traffic is the v1-<gen> meter plus the screen records
	// the host moved over ctl (c1 also carries liveness and terminal
	// records, so its meter bounds the screen bytes from above).
	ctlScreenF := pair.hostTr.CtlScreenFrames()
	ctlF, ctlB := meter.ctlFrames.Load(), meter.ctlBytes.Load()
	t.Logf("  ctl_screen_records=%d ctl_ws_frames=%d ctl_ws_bytes=%d", ctlScreenF, ctlF, ctlB)
	if ctlScreenF == 0 || ctlScreenF > ctlF {
		t.Fatalf("ctl screen records %d not within c1 WS frames %d", ctlScreenF, ctlF)
	}
	diffF := int64(totF+ctlScreenF) - int64(budF)
	if diffF < -2 || diffF > 2 {
		t.Fatalf("host ScreenBudget frame drift vs actual WS meter: budget=%d ws=%d (v=%d ctl_screen=%d)", budF, totF+ctlScreenF, totF, ctlScreenF)
	}
	if budB < totB-16*1024 || budB > totB+ctlB+16*1024 {
		t.Fatalf("host ScreenBudget bytes %d outside [v=%d, v+c1=%d] (+-16 KiB)", budB, totB, totB+ctlB)
	}
}

// Regression test for P1-3: RemoteProxy.Close() MUST return promptly without
// deadlocking on laneMu even when the remote host stalls before sending initial Hello.
func TestScreenLaneCallerCloseUnblocksStalledHello(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	handlerEntered := make(chan struct{}, 1)
	pair := startScreenLendPairWithHandler(t, lend.RightsView, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil,
		func(hctx context.Context, _ *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
			select {
			case handlerEntered <- struct{}{}:
			default:
			}
			// Intentionally stall without writing initial RecordHello until cancelled!
			<-hctx.Done()
			return nil
		},
	)

	dialDone := make(chan error, 1)
	go func() {
		_, derr := screen.Dial(ctx, pair.proxy.SocketPath())
		dialDone <- derr
	}()

	select {
	case <-handlerEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled ScreenHandler was never entered")
	}

	// RemoteProxy.Close() MUST unblock the stalled RecordHello read and return promptly!
	closeDone := make(chan error, 1)
	go func() { closeDone <- pair.proxy.Close() }()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("RemoteProxy.Close() deadlocked while waiting on stalled initial RecordHello")
	}
	select {
	case <-dialDone:
	case <-time.After(2 * time.Second):
		t.Fatal("screen.Dial did not unblock after RemoteProxy.Close()")
	}
}

// Regression test for P1-4: Concurrent open_screen RPCs on the same lease MUST
// serialize so at most one host screen session ever runs at a time.
func TestScreenLaneConcurrentOpenScreenSerialized(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var curActive atomic.Int32
	var maxActive atomic.Int32
	var entered atomic.Int32
	pair := startScreenLendPairWithHandler(t, lend.RightsView, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil,
		func(hctx context.Context, _ *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
			n := curActive.Add(1)
			entered.Add(1)
			for {
				prev := maxActive.Load()
				if n <= prev || maxActive.CompareAndSwap(prev, n) {
					break
				}
			}
			defer curActive.Add(-1)
			<-hctx.Done()
			return nil
		},
	)

	const callers = 4
	var wg sync.WaitGroup
	lanes := make([]*tunnel.ScreenLane, callers)
	errs := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			lanes[idx], errs[idx] = pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		}(i)
	}
	wg.Wait()

	for _, l := range lanes {
		if l != nil {
			_ = l.Close()
		}
	}
	_ = pair.hostSess.RevokeDataBarrier(envelope.CodePreempted)

	if maxActive.Load() > 1 {
		t.Fatalf("concurrent open_screen ran %d overlapping host screen handlers, want <= 1", maxActive.Load())
	}
	if entered.Load() == 0 {
		t.Fatalf("expected at least one serialized screen handler invocation, errs=%v", errs)
	}
}

// Regression test for P1-5: When the last local `watch` client exits, the proxy
// stops remote streaming (`stop_stream`) and stops sending standalone credits so
// idle relay budget stops growing.
func TestScreenLaneLastWatchExitStopsHostStreaming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	up := screen.StartFakeUpstreamForTest(t, "USB-IDLE-STOP")
	up.SetContinuous(25*time.Millisecond, 1024) // 40 fps continuous video
	pair := startScreenLendPair(t, lend.RightsView, lend.TransportRelay, up, 0, 0, tunnel.ScreenOpenRequest{}, nil)

	cl, err := screen.Dial(ctx, pair.proxy.SocketPath())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	wctx, wcancel := context.WithCancel(ctx)
	wDone := make(chan struct{})
	go func() {
		defer close(wDone)
		_, _ = cl.Watch(wctx, io.Discard, false, 6)
	}()
	<-wDone
	wcancel()
	_ = cl.Close()

	// Allow stop_stream to propagate and drain in-flight frames.
	time.Sleep(200 * time.Millisecond)
	f1, _, _ := pair.hostSess.ScreenBudget().Used()
	time.Sleep(400 * time.Millisecond)
	f2, _, _ := pair.hostSess.ScreenBudget().Used()
	if f2-f1 > 1 {
		t.Fatalf("host kept streaming after last watch exited: budget frames grew from %d to %d over 400ms idle", f1, f2)
	}
}

// Regression test for Round 2 P1-4: Owner Stop (RevokeDataBarrier) MUST NOT
// deadlock when a concurrent open_screen reopen is waiting for a stalled old
// screen handler to exit.
func TestScreenLaneRevokeNeverDeadlocksDuringConcurrentReopen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	pair := startScreenLendPairWithHandler(t, lend.RightsView, lend.TransportRelay, nil, 0, 0, tunnel.ScreenOpenRequest{}, nil,
		func(hctx context.Context, _ *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
			select {
			case firstEntered <- struct{}{}:
			default:
			}
			// Simulate a handler that blocks briefly on teardown until released.
			select {
			case <-releaseFirst:
			case <-time.After(600 * time.Millisecond):
			}
			return nil
		},
	)

	lane1, err := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
	if err != nil {
		t.Fatalf("OpenScreen gen1: %v", err)
	}
	defer lane1.Close()

	select {
	case <-firstEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("gen1 ScreenHandler never entered")
	}

	// Start a concurrent reopen (gen2) that waits on gen1's prevDone.
	reopenDone := make(chan error, 1)
	go func() {
		l2, rerr := pair.remoteSess.OpenScreen(ctx, tunnel.ScreenOpenRequest{})
		if l2 != nil {
			_ = l2.Close()
		}
		reopenDone <- rerr
	}()
	time.Sleep(50 * time.Millisecond)

	// Owner Stop MUST NOT deadlock behind reopen; unblocking releaseFirst lets
	// dataWG finish cleanly right after bridge.Revoke.
	revDone := make(chan error, 1)
	go func() {
		revDone <- pair.hostSess.RevokeDataBarrier(envelope.CodePreempted)
	}()
	close(releaseFirst)

	select {
	case err := <-revDone:
		if err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RevokeDataBarrier deadlocked against concurrent open_screen reopen")
	}
	select {
	case <-reopenDone:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent OpenScreen did not unblock after RevokeDataBarrier")
	}
}
