package tunnel_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"github.com/loaful/device-slot/internal/adbcap"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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
	"github.com/loaful/device-slot/internal/session"
	"github.com/loaful/device-slot/internal/tunnel"
)

type lendTestUpstream struct {
	ln     net.Listener
	serial string
	props  map[string]string
}

func startLendTestUpstream(t *testing.T, serial string, props map[string]string) *lendTestUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	u := &lendTestUpstream{ln: ln, serial: serial, props: props}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				selected := false
				for {
					req, err := adbproto.ReadMessage(conn)
					if err != nil {
						return
					}
					if !selected {
						switch req {
						case "host-serial:" + u.serial + ":get-state":
							_ = adbproto.WriteOKAYData(conn, "device")
							return
						case "host-serial:" + u.serial + ":features":
							_ = adbproto.WriteOKAYData(conn, "shell_v2,cmd")
							return
						case "host:tport:serial:" + u.serial:
							_ = adbproto.WriteOKAYTransport(conn, 1)
							selected = true
							continue
						default:
							_ = adbproto.WriteFAIL(conn, "unexpected host req: "+req)
							return
						}
					}
					if key, ok := strings.CutPrefix(req, "shell:getprop "); ok {
						_ = adbproto.WriteOKAY(conn)
						if v, exists := u.props[key]; exists {
							_, _ = conn.Write([]byte(v + "\n"))
						}
						return
					}
					if text, ok := strings.CutPrefix(req, "shell:echo "); ok {
						_ = adbproto.WriteOKAY(conn)
						_, _ = conn.Write([]byte(text + "\n"))
						return
					}
					_ = adbproto.WriteFAIL(conn, "unexpected svc: "+req)
					return
				}
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return u
}

func (u *lendTestUpstream) dialer() adbbridge.UpstreamDialer {
	addr := u.ln.Addr().String()
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	}
}

func buildLendTunnelPair(
	t *testing.T,
	rights string,
	brokerURL string,
	upstream adbbridge.UpstreamDialer,
	hostCfg, callerCfg tunnel.MuxConfig,
	hostOpts adbcap.HostSessionOptions,
	callerOpts adbcap.RemoteSessionOptions,
	hostNow func() time.Time,
	hostMono func() time.Duration,
	ttl time.Duration,
) (*adbbridge.HostBridge, *adbcap.HostSession, *adbcap.RemoteSession, *tunnel.Ticket) {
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
	if hostNow != nil {
		now = hostNow().UTC()
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	prof := adbproto.ProfileFull
	allowScreen, allowScreenInput := true, true
	switch rights {
	case tunnel.LendRightsInfo:
		prof = adbproto.ProfileInfo
		allowScreen, allowScreenInput = false, false
	case tunnel.LendRightsView:
		prof = adbproto.ProfileScreen
		allowScreen, allowScreenInput = true, false
	case tunnel.LendRightsInteract:
		prof = adbproto.ProfileScreen
		allowScreen, allowScreenInput = true, true
	}
	digest := sha256.Sum256([]byte("lend-test-" + rights))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		CallerIDPub: make([]byte, 32), PathPolicy: "relay",
		LeaseID:       "sl-lendtest01",
		HostID:        "lend-host-01",
		Slot:          "USB-LEND-1",
		Serial:        "USB-LEND-1",
		Fence:         9,
		Diskless:      true,
		CallerLabel:   tunnel.UnverifiedRemoteCallerLabel,
		Executor:      "lend-remote",
		TrustMode:     "shared_uid",
		RightsVersion: tunnel.LendRightsVersion,
		Rights:        rights,
		Capabilities: tunnel.Capabilities{
			Profile:          tunnel.Profile(prof),
			DenyDevTools:     true,
			NonRenewable:     true,
			AllowScreen:      allowScreen,
			AllowScreenInput: allowScreenInput,
		},
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		GrantDigest:   digest[:],
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(ttl).Unix(),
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
			Profile:     prof,
			ExpiresAt:   time.Unix(tk.ExpiresAtUnix, 0).UTC(),
			TransportID: 1,
		},
		Policy:             adbcap.PolicyFor(tk.Capabilities),
		DialUpstream:       upstream,
		RevSocketRoot:      t.TempDir(),
		DisableExpiryTimer: true,
		Now:                hostNow,
		NowMono:            hostMono,
	})
	if err != nil {
		t.Fatalf("adbbridge.New: %v", err)
	}
	dialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	hostCfg.DialData = dialer
	callerCfg.DialData = dialer
	if hostCfg.Now == nil {
		hostCfg.Now = hostNow
	}
	if callerCfg.Now == nil {
		callerCfg.Now = hostNow
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	type res struct {
		tr  tunnel.StreamTransport
		err error
	}
	hCh := make(chan res, 1)
	cCh := make(chan res, 1)
	go func() {
		tr, err := tunnel.DialHostTransport(ctx, tunnel.HostAuth{
			Ticket:      tk,
			HostPriv:    hostPriv,
			HostEphPriv: hostEph,
			CheckFence: func(lid string, fence uint64) error {
				if lid != tk.LeaseID || fence != tk.Fence {
					return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
				}
				return bridge.CheckActive()
			},
		}, hostCfg)
		hCh <- res{tr, err}
	}()
	go func() {
		tr, err := tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
			DisklessX25519Priv: callerEph,
			ExpectedHostPub:    hostPub,
		}, callerCfg)
		cCh <- res{tr, err}
	}()
	hr, cr := <-hCh, <-cCh
	if hr.err != nil || cr.err != nil {
		if hr.tr != nil {
			_ = hr.tr.Close()
		}
		if cr.tr != nil {
			_ = cr.tr.Close()
		}
		_ = bridge.Close()
		t.Fatalf("dial transports: host=%v caller=%v", hr.err, cr.err)
	}

	hs := adbcap.ServeHostSessionWithOptions(bridge, hr.tr, hostOpts)
	rs := adbcap.NewRemoteSessionWithOptions(tk, cr.tr, callerOpts)
	t.Cleanup(func() {
		_ = rs.Close()
		_ = hs.Revoke(envelope.CodeLeaseExpired)
	})
	return bridge, hs, rs, tk
}

func TestCapabilitiesToPolicyDoesNotDefaultEmptyToFull(t *testing.T) {
	pol := adbcap.PolicyFor(tunnel.Capabilities{})
	if pol.Profile != "" {
		t.Fatalf("empty adbcap.PolicyFor(Capabilities{}).Profile = %q, want empty", pol.Profile)
	}
	if err := pol.AuthorizeDeviceService(context.Background(), "shell:id"); err == nil {
		t.Fatalf("empty adbcap.PolicyFor(Capabilities{}) allowed shell:id")
	}
}

func TestHostEnforcesInfoAndDebugRightsAgainstCustomCaller(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		ts.Close()
	}()
	brokerURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/slot"
	upstream := startLendTestUpstream(t, "USB-LEND-1", map[string]string{
		"ro.product.model":         "Pixel_Info",
		"ro.build.version.sdk":     "35",
		"ro.build.version.release": "15",
		"ro.serialno":              "DO_NOT_EXPOSE",
	})

	t.Run("info_rights", func(t *testing.T) {
		_, _, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsInfo, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		ctx := context.Background()
		info, err := rs.DeviceInfo(ctx)
		if err != nil {
			t.Fatalf("RemoteSession.DeviceInfo: %v", err)
		}
		if info.State != "device" || info.Props["ro.product.model"] != "Pixel_Info" || info.Props["ro.build.version.sdk"] != "35" {
			t.Fatalf("unexpected DeviceInfo: %+v", info)
		}
		if _, leaked := info.Props["ro.serialno"]; leaked {
			t.Fatalf("leaked non-allowlisted property: %+v", info.Props)
		}

		// Allowed fixed prop works read-only over tunnel.
		st, err := rs.OpenService(ctx, "shell:getprop ro.product.model")
		if err != nil {
			t.Fatalf("OpenService(allowed info prop): %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "Pixel_Info\n" {
			t.Fatalf("got %q, want %q", string(out), "Pixel_Info\n")
		}

		// Custom caller escalating directly over tunnel MUST be refused at host.
		for _, svc := range []string{
			"shell:echo pwned",
			"shell:getprop ro.serialno",
			"shell:getprop ro.product.model; id",
			"sync:",
			"localabstract:chrome_devtools_remote",
		} {
			if _, err := rs.OpenService(ctx, svc); err == nil {
				t.Errorf("host allowed escalated service %q under info rights", svc)
			} else if _, ok := adbproto.IsServiceNotAllowed(err); !ok {
				t.Errorf("service %q err = %v, want ServiceNotAllowedError", svc, err)
			}
		}
		if err := rs.OpenReverse(ctx, 8080, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
			t.Fatalf("info OpenReverse = %v, want reverse_unsupported", err)
		}
		if targets, err := rs.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
			t.Fatalf("info ListDevToolsTargets = (%+v, %v), want empty", targets, err)
		}
	})

	t.Run("debug_rights_ceiling", func(t *testing.T) {
		_, _, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		ctx := context.Background()
		st, err := rs.OpenService(ctx, "shell:echo ok-debug")
		if err != nil {
			t.Fatalf("debug OpenService(shell): %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if string(out) != "ok-debug\n" {
			t.Fatalf("debug shell got %q, want %q", string(out), "ok-debug\n")
		}
		// Shared_uid ceiling: reverse and DevTools MUST be refused at host.
		if err := rs.OpenReverse(ctx, 8081, func(io.ReadWriteCloser) {}); err == nil || envelope.As(err).Code != envelope.CodeReverseUnsupported {
			t.Fatalf("debug OpenReverse = %v, want reverse_unsupported", err)
		}
		if _, err := rs.OpenService(ctx, "localabstract:chrome_devtools_remote"); err == nil {
			t.Fatalf("debug allowed chrome_devtools_remote")
		}
		if _, err := rs.OpenService(ctx, "localabstract:webview_devtools_remote_4242"); err == nil {
			t.Fatalf("debug allowed webview_devtools_remote")
		}
		if targets, err := rs.ListDevToolsTargets(ctx); err != nil || len(targets) != 0 {
			t.Fatalf("debug ListDevToolsTargets = (%+v, %v), want empty", targets, err)
		}
	})
}

func TestEncryptedConnPerFrameSplitWallAndMonotonicDeadlines(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		ts.Close()
	}()
	brokerURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/slot"
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)

	for _, mode := range []string{"wall_jump_mono_frozen", "mono_advance_wall_backward"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			wall := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)
			mono := time.Duration(0)
			nowWall := func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return wall
			}
			nowMono := func() time.Duration {
				mu.Lock()
				defer mu.Unlock()
				return mono
			}
			ttl := 30 * time.Second
			callerDL := tunnel.NewDualDeadline("sl-lendtest01", wall.Add(ttl), ttl, nowWall, nowMono)
			hostDL := tunnel.NewDualDeadline("sl-lendtest01", wall.Add(ttl), ttl, nowWall, nowMono)

			_, _, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
				tunnel.MuxConfig{Now: nowWall, CheckDeadline: hostDL.Check},
				tunnel.MuxConfig{Now: nowWall, CheckDeadline: callerDL.Check},
				adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
				nowWall, nowMono, ttl,
			)
			// Frame 1 succeeds while alive on both clocks.
			st, err := rs.OpenService(context.Background(), "shell:echo before")
			if err != nil {
				t.Fatalf("before expiry: %v", err)
			}
			out, _ := io.ReadAll(st)
			_ = st.Close()
			if string(out) != "before\n" {
				t.Fatalf("got %q, want before\\n", string(out))
			}

			mu.Lock()
			if mode == "wall_jump_mono_frozen" {
				wall = wall.Add(31 * time.Second)
			} else {
				wall = wall.Add(-10 * time.Minute)
				mono = 31 * time.Second
			}
			mu.Unlock()

			// Frame 2 MUST fail closed before transmitting/decrypting.
			if _, err := rs.OpenService(context.Background(), "shell:echo after"); err == nil {
				t.Fatalf("%s: expected frame after deadline expiry to fail closed", mode)
			}
		})
	}
}

func TestDataWebSocketPingDetectsHalfOpenDeadLink(t *testing.T) {
	// Blackhole WS server: accepts WebSocket upgrade, then reads/ignores
	// nothing so protocol Ping receives no Pong (simulating a half-open TCP link).
	blackhole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode:    websocket.CompressionDisabled,
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		// Wait until client disconnects WITHOUT reading so coder/websocket
		// cannot auto-reply to Ping frames.
		<-r.Context().Done()
	}))
	defer blackhole.Close()

	// Part 1: Verify healthy broker splice stays alive across multiple pings.
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		ts.Close()
	}()
	brokerURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/slot"
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)
	_, _, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
		tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 30 * time.Millisecond, CtlAckTimeout: 120 * time.Millisecond, DataAckTimeout: 200 * time.Millisecond}},
		tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 30 * time.Millisecond, CtlAckTimeout: 120 * time.Millisecond, DataAckTimeout: 200 * time.Millisecond}},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		nil, nil, 2*time.Minute,
	)
	time.Sleep(110 * time.Millisecond)
	st, err := rs.OpenService(context.Background(), "shell:echo alive-after-pings")
	if err != nil {
		t.Fatalf("healthy tunnel closed during pings: %v", err)
	}
	out, _ := io.ReadAll(st)
	_ = st.Close()
	if string(out) != "alive-after-pings\n" {
		t.Fatalf("got %q", string(out))
	}

	// Part 2: Build a live pair through a custom proxy that completes the E2EE
	// handshake, then stops reading/replying to Ping frames (half-open link).
	var (
		freezePeer = make(chan struct{})
		release    = make(chan struct{})
	)
	defer close(release)
	freezeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode:    websocket.CompressionDisabled,
			InsecureSkipVerify: true,
		})
		if err != nil {
			return
		}
		defer ws.CloseNow()
		// Hand over to the real broker until frozen; simplest direct proof:
		// dial backend broker WS, splice until freezePeer closes, then park
		// without calling ws.Read so Pong never returns!
		backendURL := "ws" + strings.TrimPrefix(ts.URL, "http") + r.URL.RequestURI()
		back, _, derr := websocket.Dial(r.Context(), backendURL, &websocket.DialOptions{CompressionMode: websocket.CompressionDisabled})
		if derr != nil {
			return
		}
		defer back.CloseNow()
		spliceCtx, spliceCancel := context.WithCancel(r.Context())
		defer spliceCancel()
		go func() {
			select {
			case <-freezePeer:
				spliceCancel()
			case <-r.Context().Done():
			}
		}()
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for {
				mt, data, err := ws.Read(spliceCtx)
				if err != nil {
					return
				}
				if err := back.Write(spliceCtx, mt, data); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			for {
				mt, data, err := back.Read(spliceCtx)
				if err != nil {
					return
				}
				if err := ws.Write(spliceCtx, mt, data); err != nil {
					return
				}
			}
		}()
		wg.Wait()
		// Keep TCP open without reading -> half-open blackhole.
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer freezeServer.Close()

	freezeBrokerURL := "ws" + strings.TrimPrefix(freezeServer.URL, "http") + "/slot"
	_, _, rsFrozen, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, freezeBrokerURL, upstream.dialer(),
		tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 40 * time.Millisecond, CtlAckTimeout: 80 * time.Millisecond, DataAckTimeout: 150 * time.Millisecond}},
		tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 40 * time.Millisecond, CtlAckTimeout: 80 * time.Millisecond, DataAckTimeout: 150 * time.Millisecond}},
		adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
		nil, nil, 2*time.Minute,
	)
	// Confirm tunnel works before half-open freeze.
	st2, err := rsFrozen.OpenService(context.Background(), "shell:echo pre-freeze")
	if err != nil {
		t.Fatalf("pre-freeze OpenService: %v", err)
	}
	_, _ = io.ReadAll(st2)
	_ = st2.Close()

	// Freeze proxy (half-open TCP: neither EOF nor Pong).
	start := time.Now()
	close(freezePeer)
	select {
	case <-rsFrozen.Done():
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("ping detection took too long: %v", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("half-open WebSocket link did not terminate after PingInterval+PingGrace")
	}

	// Part 3 (S1): Independent failure domain — broker partition where the local
	// broker-facing WebSocket reader stays alive (answering WS protocol Ping),
	// while forwarded application frames are dropped. End-to-end encrypted yamux
	// keepalive MUST still terminate the session within bounded grace.
	t.Run("broker_partition_detected_by_encrypted_keepalive", func(t *testing.T) {
		pbs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		pts := httptest.NewServer(pbs.Handler())
		defer func() {
			_ = pbs.Close(context.Background())
			pts.Close()
		}()
		pBrokerURL := "ws" + strings.TrimPrefix(pts.URL, "http") + "/slot"
		_, _, rsPart, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, pBrokerURL, upstream.dialer(),
			tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 30 * time.Millisecond, CtlAckTimeout: 80 * time.Millisecond, DataAckTimeout: 150 * time.Millisecond}},
			tunnel.MuxConfig{Watchdog: tunnel.WatchdogConfig{CtlIdleTimeout: 30 * time.Millisecond, CtlAckTimeout: 80 * time.Millisecond, DataAckTimeout: 150 * time.Millisecond}},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		stPart, err := rsPart.OpenService(context.Background(), "shell:echo pre-partition")
		if err != nil {
			t.Fatalf("pre-partition OpenService: %v", err)
		}
		_, _ = io.ReadAll(stPart)
		_ = stPart.Close()

		partStart := time.Now()
		pbs.SetPartition(true)
		select {
		case <-rsPart.Done():
			if elapsed := time.Since(partStart); elapsed > 2*time.Second {
				t.Fatalf("partition detection took too long: %v", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller stayed alive despite broker partition (end-to-end encrypted keepalive did not fire)")
		}
	})
}

func TestBidirectionalTerminalRPCsAndLostFrame(t *testing.T) {
	bs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		ts.Close()
	}()
	brokerURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/slot"
	upstream := startLendTestUpstream(t, "USB-LEND-1", nil)

	// 1. Caller sends caller_released on still-open tunnel; host invokes Revoke
	// from OnCallerReleased without self-join deadlock.
	t.Run("caller_released_no_deadlock", func(t *testing.T) {
		relCh := make(chan tunnel.TerminalNotice, 1)
		revokedCh := make(chan struct{})
		var hs *adbcap.HostSession
		_, hs, rs, tk := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{
				OnCallerReleased: func(n tunnel.TerminalNotice) {
					relCh <- n
					_ = hs.Revoke(envelope.CodeLeaseExpired)
					close(revokedCh)
				},
			},
			adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		// Host runs Revoke() immediately upon callback before/concurrently with
		// writing ACK, so NotifyCallerReleased may return nil (ACK arrived first)
		// or EOF (teardown closed first); assert host callback & deadlock-free
		// Revoke independently (S6+S11).
		_ = rs.NotifyCallerReleased(ctx, "command_complete")
		select {
		case got := <-relCh:
			if got.Op != "caller_released" || got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != "caller_released" {
				t.Fatalf("unexpected caller_released notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("host did not receive caller_released")
		}
		select {
		case <-revokedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("HostSession.Revoke deadlocked from OnCallerReleased")
		}
	})

	// 1b. When the host remains open long enough to send its ACK before closing,
	// NotifyCallerReleased returns nil (confirmed receipt).
	t.Run("caller_released_confirmed_ack", func(t *testing.T) {
		relCh := make(chan tunnel.TerminalNotice, 1)
		_, hs, rs, tk := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{
				OnCallerReleased: func(n tunnel.TerminalNotice) {
					relCh <- n
				},
			},
			adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		defer hs.Revoke(envelope.CodeLeaseExpired)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rs.NotifyCallerReleased(ctx, "confirmed"); err != nil {
			t.Fatalf("NotifyCallerReleased confirmed ACK: %v", err)
		}
		select {
		case got := <-relCh:
			if got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != string(tunnel.CauseCallerReleased) {
				t.Fatalf("unexpected notice: %+v", got)
			}
			if got.Reason != "" {
				t.Fatalf("ctl terminal notice must not carry peer free text, got reason=%q", got.Reason)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("missing host callback")
		}
	})

	// 2. Host ends admission, sends owner_revoked on still-open tunnel, then Revokes.
	t.Run("owner_revoked_order", func(t *testing.T) {
		revCh := make(chan tunnel.TerminalNotice, 1)
		_, hs, rs, tk := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{},
			adbcap.RemoteSessionOptions{
				OnOwnerRevoked: func(n tunnel.TerminalNotice) {
					revCh <- n
				},
			},
			nil, nil, 2*time.Minute,
		)
		hs.EndAdmission()
		if _, err := rs.OpenService(context.Background(), "shell:echo late"); err == nil || envelope.As(err).Code != envelope.CodePreempted {
			t.Fatalf("OpenService after EndAdmission = %v, want preempted", err)
		}
		nctx, ncancel := context.WithTimeout(context.Background(), time.Second)
		err := hs.NotifyOwnerRevoked(nctx, "owner_revoked", "stopped by owner")
		ncancel()
		if err != nil {
			t.Fatalf("NotifyOwnerRevoked: %v", err)
		}
		if err := hs.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke: %v", err)
		}
		select {
		case got := <-revCh:
			if got.Op != "owner_revoked" || got.LeaseID != tk.LeaseID || got.Fence != tk.Fence || got.Cause != "owner_revoked" {
				t.Fatalf("unexpected owner_revoked notice: %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("caller did not receive owner_revoked")
		}
		stored, ok := rs.TerminalNotice()
		if !ok || stored.Cause != "owner_revoked" || stored.Fence != tk.Fence {
			t.Fatalf("RemoteSession.TerminalNotice = (%+v, %v)", stored, ok)
		}
	})

	// 3. Lost terminal frame (peer closed before NotifyOwnerRevoked): bounded, never hangs.
	t.Run("lost_terminal_frame_never_holds_slot", func(t *testing.T) {
		_, hs, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		_ = rs.Close()
		hs.EndAdmission()
		start := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_ = hs.NotifyOwnerRevoked(nctx, "owner_revoked", "stop")
		ncancel()
		if err := hs.Revoke(envelope.CodePreempted); err != nil {
			t.Fatalf("Revoke after lost peer: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("lost terminal frame delayed cleanup by %v", elapsed)
		}
		if _, ok := rs.TerminalNotice(); ok {
			t.Fatalf("closed caller should not have recorded a terminal notice")
		}
	})

	// 4 (spec §5.3): Connected silent peer (broker partitioned while outer sockets
	// stay alive): Host runs RevokeDataBarrier FIRST (device access closed), then
	// NotifyOwnerRevoked waits bounded by ctx for terminal_ack and returns
	// unconfirmed (context.DeadlineExceeded) without exceeding ctx.
	t.Run("silent_connected_peer_bounded_unconfirmed_after_barrier", func(t *testing.T) {
		sbs, err := broker.NewServer(broker.Config{PathPrefix: "/slot"})
		if err != nil {
			t.Fatal(err)
		}
		sts := httptest.NewServer(sbs.Handler())
		defer func() {
			_ = sbs.Close(context.Background())
			sts.Close()
		}()
		sBrokerURL := "ws" + strings.TrimPrefix(sts.URL, "http") + "/slot"
		bridge, hs, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, sBrokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{}, adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		defer rs.Close()

		// Partition broker so outer sockets remain connected, but peer never sees
		// or ACKs owner_revoked.
		sbs.SetPartition(true)
		hs.EndAdmission()
		if err := hs.RevokeDataBarrier(envelope.CodePreempted); err != nil {
			t.Fatalf("RevokeDataBarrier: %v", err)
		}
		if !bridge.IsRevoked() {
			t.Fatalf("bridge must already be revoked before NotifyOwnerRevoked runs")
		}
		start := time.Now()
		nctx, ncancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		nerr := hs.NotifyOwnerRevoked(nctx, "owner_revoked", "stopped")
		ncancel()
		elapsed := time.Since(start)
		if nerr == nil {
			t.Fatalf("NotifyOwnerRevoked returned nil on partitioned silent peer (want unconfirmed error)")
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("NotifyOwnerRevoked exceeded ctx bound: %v", elapsed)
		}
		if err := hs.Close(); err != nil {
			// Close may surface already-closed ctl error; ignore.
			_ = err
		}
	})

	// 5 (S6): Repeated generation-matching caller_released RPCs deliver at most
	// one callback per generation.
	t.Run("duplicate_caller_released_emits_once", func(t *testing.T) {
		var count atomic.Int32
		firstCh := make(chan struct{}, 2)
		_, hs, rs, _ := buildLendTunnelPair(t, tunnel.LendRightsDebug, brokerURL, upstream.dialer(),
			tunnel.MuxConfig{}, tunnel.MuxConfig{},
			adbcap.HostSessionOptions{
				OnCallerReleased: func(tunnel.TerminalNotice) {
					count.Add(1)
					firstCh <- struct{}{}
				},
			},
			adbcap.RemoteSessionOptions{},
			nil, nil, 2*time.Minute,
		)
		defer hs.Revoke(envelope.CodeLeaseExpired)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := rs.NotifyCallerReleased(ctx, "first"); err != nil {
			t.Fatalf("first NotifyCallerReleased: %v", err)
		}
		if err := rs.NotifyCallerReleased(ctx, "second"); err != nil {
			t.Fatalf("second NotifyCallerReleased: %v", err)
		}
		select {
		case <-firstCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("missing first OnCallerReleased callback")
		}
		time.Sleep(50 * time.Millisecond)
		if got := count.Load(); got != 1 {
			t.Fatalf("OnCallerReleased invoked %d times for duplicate caller_released, want 1", got)
		}
	})

	// 6: Wrong-generation caller_released and owner_revoked frames (mismatched
	// lease_id or fence) are rejected with fence_mismatch and never trigger
	// terminal callbacks or TerminalNotice.
	t.Run("wrong_generation_terminal_rpcs_rejected", func(t *testing.T) {
		writeRawRPC := func(w io.Writer, payload map[string]any) error {
			raw, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
			if _, err := w.Write(hdr[:]); err != nil {
				return err
			}
			_, err = w.Write(raw)
			return err
		}
		readRawRPC := func(r io.Reader) map[string]any {
			var hdr [4]byte
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				t.Fatalf("read rpc hdr: %v", err)
			}
			buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(r, buf); err != nil {
				t.Fatalf("read rpc body: %v", err)
			}
			var resp map[string]any
			if err := json.Unmarshal(buf, &resp); err != nil {
				t.Fatalf("unmarshal rpc resp: %v", err)
			}
			return resp
		}

		// Build raw connected transports so we can send malformed generation RPCs
		// directly in both directions.
		hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		callerEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		hostEph, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		sum := sha256.Sum256([]byte("wrong-gen-rpc"))
		tk := &tunnel.Ticket{
			Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
			Version:       1,
			LeaseID:       "sl-wronggen-1",
			Slot:          "USB-LEND-1",
			Serial:        "USB-LEND-1",
			Fence:         11,
			HostID:        "mac-wg",
			Executor:      "lend",
			TrustMode:     "lend",
			HostPubKey:    hostPub,
			HostEphPubKey: hostEph.PublicKey().Bytes(),
			CallerPubKey:  callerEph.PublicKey().Bytes(),
			CallerLabel:   tunnel.UnverifiedDisklessLabel,
			Diskless:      true,
			GrantDigest:   sum[:],
			Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
			IssuedAtUnix:  now.Unix(),
			ExpiresAtUnix: now.Add(2 * time.Minute).Unix(),
		}
		if err := tunnel.SignTicket(tk, hostPriv); err != nil {
			t.Fatal(err)
		}
		dialData, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var hostTr, callerTr tunnel.StreamTransport
		var hErr, cErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			hostTr, hErr = tunnel.DialHostTransport(ctx, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    hostPriv,
				HostEphPriv: hostEph,
			}, tunnel.MuxConfig{DialData: dialData})
		}()
		go func() {
			defer wg.Done()
			callerTr, cErr = tunnel.DialCallerTransport(ctx, tk, tunnel.CallerAuth{
				ExpectedHostPub:    hostPub,
				DisklessX25519Priv: callerEph,
			}, tunnel.MuxConfig{DialData: dialData})
		}()
		wg.Wait()
		if hErr != nil || cErr != nil {
			t.Fatalf("dial transports: host=%v caller=%v", hErr, cErr)
		}
		defer hostTr.Close()
		defer callerTr.Close()

		bridge, err := adbbridge.New(adbbridge.Config{
			Meta: adbbridge.LeaseMeta{
				LeaseID:   tk.LeaseID,
				Slot:      tk.Slot,
				Serial:    tk.Serial,
				Fence:     tk.Fence,
				Profile:   adbproto.ProfileFull,
				ExpiresAt: now.Add(2 * time.Minute),
			},
			Policy:             adbproto.FullPolicy(),
			DialUpstream:       upstream.dialer(),
			RevSocketRoot:      t.TempDir(),
			DisableExpiryTimer: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer bridge.Close()

		var hostCB, callerCB atomic.Int32
		hs := adbcap.ServeHostSessionWithOptions(bridge, hostTr, adbcap.HostSessionOptions{
			OnCallerReleased: func(tunnel.TerminalNotice) { hostCB.Add(1) },
		})
		defer hs.Revoke(envelope.CodeLeaseExpired)
		rs := adbcap.NewRemoteSessionWithOptions(tk, callerTr, adbcap.RemoteSessionOptions{
			OnOwnerRevoked: func(tunnel.TerminalNotice) { callerCB.Add(1) },
		})
		defer rs.Close()

		// Data-lane smux streams must NEVER accept terminal ops (terminal RPCs
		// live exclusively on the independent ctl lane, spec §5.3).
		for _, bad := range []map[string]any{
			{"op": "caller_released", "lease_id": "sl-other", "fence": tk.Fence},
			{"op": "caller_released", "lease_id": tk.LeaseID, "fence": tk.Fence + 1},
		} {
			// v0.9.0: every data-lane stream opens with its typed header.
			st, err := session.OpenStream(ctx, callerTr, tunnel.DirCallerToHost, tunnel.CapADB, tunnel.StreamData)
			if err != nil {
				t.Fatalf("caller OpenStream: %v", err)
			}
			if err := writeRawRPC(st, bad); err != nil {
				t.Fatalf("write bad caller_released: %v", err)
			}
			resp := readRawRPC(st)
			_ = st.Close()
			if ok, _ := resp["ok"].(bool); ok {
				t.Fatalf("data-lane caller_released %v unexpectedly succeeded: %v", bad, resp)
			}
		}

		for _, bad := range []map[string]any{
			{"op": "owner_revoked", "lease_id": "sl-other", "fence": tk.Fence},
			{"op": "owner_revoked", "lease_id": tk.LeaseID, "fence": tk.Fence + 1},
		} {
			st, err := session.OpenStream(ctx, hostTr, tunnel.DirHostToCaller, tunnel.CapADB, tunnel.StreamData)
			if err != nil {
				t.Fatalf("host OpenStream: %v", err)
			}
			if err := writeRawRPC(st, bad); err != nil {
				t.Fatalf("write bad owner_revoked: %v", err)
			}
			resp := readRawRPC(st)
			_ = st.Close()
			if ok, _ := resp["ok"].(bool); ok {
				t.Fatalf("data-lane owner_revoked %v unexpectedly succeeded: %v", bad, resp)
			}
		}

		time.Sleep(40 * time.Millisecond)
		if hostCB.Load() != 0 || callerCB.Load() != 0 {
			t.Fatalf("wrong-generation RPCs triggered callbacks: host=%d caller=%d", hostCB.Load(), callerCB.Load())
		}
		if _, ok := rs.TerminalNotice(); ok {
			t.Fatalf("wrong-generation owner_revoked stored TerminalNotice")
		}
	})
}

func TestHandshakeEnforcesSplitDeadlineMidFlight(t *testing.T) {
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	callerEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	baseWall := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	sum := sha256.Sum256([]byte("handshake-midflight-deadline"))
	tk := &tunnel.Ticket{
		Platform: tunnel.PlatformAndroid, DeviceKind: tunnel.DeviceKindPhysical,
		Version:       1,
		LeaseID:       "sl-hs-dl-1",
		Slot:          "USB-LEND-1",
		Serial:        "USB-LEND-1",
		Fence:         1,
		HostID:        "mac-hs",
		Executor:      "lend",
		TrustMode:     "lend",
		HostPubKey:    hostPub,
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerEph.PublicKey().Bytes(),
		CallerLabel:   tunnel.UnverifiedDisklessLabel,
		Diskless:      true,
		GrantDigest:   sum[:],
		Capabilities:  tunnel.Capabilities{Profile: tunnel.ProfileFull, AllowForward: true, AllowReverse: true, NonRenewable: true},
		IssuedAtUnix:  baseWall.Unix(),
		ExpiresAtUnix: baseWall.Add(60 * time.Second).Unix(),
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}

	// 1. Host clock jumps past deadline while ClientHello arrives.
	t.Run("host_expires_after_client_hello", func(t *testing.T) {
		cConn, hConn := net.Pipe()
		defer cConn.Close()
		defer hConn.Close()

		var (
			clkMu    sync.Mutex
			curWall  = baseWall
			curMono  = time.Duration(0)
			jumped   atomic.Bool
			helloOut = make(chan struct{})
		)
		nowWall := func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curWall
		}
		nowMono := func() time.Duration {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curMono
		}
		hostDL := tunnel.NewDualDeadline(tk.LeaseID, baseWall.Add(60*time.Second), 60*time.Second, nowWall, nowMono)
		wrappedHost := &hookedConn{
			Conn: hConn,
			onFirstRead: func() {
				if jumped.CompareAndSwap(false, true) {
					clkMu.Lock()
					curWall = baseWall.Add(61 * time.Second)
					clkMu.Unlock()
					close(helloOut)
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		var cErr, hErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cEnc, err := tunnel.HandshakeCallerConn(ctx, cConn, tk, tunnel.CallerAuth{
				ExpectedHostPub:    hostPub,
				DisklessX25519Priv: callerEph,
			}, "mux-0", 0, baseWall)
			cErr = err
			if cEnc != nil {
				_ = cEnc.Close()
			}
			_ = cConn.Close()
		}()
		go func() {
			defer wg.Done()
			hEnc, err := tunnel.HandshakeHostConn(ctx, wrappedHost, tunnel.HostAuth{
				Ticket:        tk,
				HostPriv:      hostPriv,
				HostEphPriv:   hostEph,
				CheckDeadline: hostDL.Check,
			}, "mux-0", 0)
			hErr = err
			if hEnc != nil {
				_ = hEnc.Close()
			}
			_ = hConn.Close()
		}()
		wg.Wait()

		<-helloOut
		if hErr == nil || envelope.As(hErr).Code != envelope.CodeLeaseExpired {
			t.Fatalf("host mid-handshake expiry = %v, want lease_expired", hErr)
		}
		if cErr == nil {
			t.Fatalf("caller handshake unexpectedly succeeded after host expired")
		}
	})

	// 2. Caller monotonic clock advances past TTL while waiting for ServerHello
	// (host stays valid and sends ServerHello; caller MUST refuse it before
	// sending ClientConfirm).
	t.Run("caller_expires_while_waiting_for_server_hello", func(t *testing.T) {
		cConn, hConn := net.Pipe()
		defer cConn.Close()
		defer hConn.Close()

		var (
			clkMu     sync.Mutex
			curWall   = baseWall
			curMono   = time.Duration(0)
			jumped    atomic.Bool
			srvArrivd = make(chan struct{})
		)
		nowWall := func() time.Time {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curWall
		}
		nowMono := func() time.Duration {
			clkMu.Lock()
			defer clkMu.Unlock()
			return curMono
		}
		callerDL := tunnel.NewDualDeadline(tk.LeaseID, baseWall.Add(60*time.Second), 60*time.Second, nowWall, nowMono)
		wrappedCaller := &hookedConn{
			Conn: cConn,
			onFirstRead: func() {
				if jumped.CompareAndSwap(false, true) {
					clkMu.Lock()
					curWall = baseWall.Add(-5 * time.Minute) // wall stepped back!
					curMono = 61 * time.Second               // monotonic crossed TTL!
					clkMu.Unlock()
					close(srvArrivd)
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		var cErr, hErr error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			cEnc, err := tunnel.HandshakeCallerConn(ctx, wrappedCaller, tk, tunnel.CallerAuth{
				ExpectedHostPub:    hostPub,
				DisklessX25519Priv: callerEph,
				CheckDeadline:      callerDL.Check,
			}, "mux-0", 0, baseWall)
			cErr = err
			if cEnc != nil {
				_ = cEnc.Close()
			}
			_ = cConn.Close()
		}()
		go func() {
			defer wg.Done()
			hEnc, err := tunnel.HandshakeHostConn(ctx, hConn, tunnel.HostAuth{
				Ticket:      tk,
				HostPriv:    hostPriv,
				HostEphPriv: hostEph,
			}, "mux-0", 0)
			hErr = err
			if hEnc != nil {
				_ = hEnc.Close()
			}
			_ = hConn.Close()
		}()
		wg.Wait()

		<-srvArrivd
		if cErr == nil || envelope.As(cErr).Code != envelope.CodeLeaseExpired {
			t.Fatalf("caller mid-handshake monotonic expiry = %v, want lease_expired", cErr)
		}
		if hErr == nil {
			t.Fatalf("host handshake unexpectedly succeeded after caller expired before ClientConfirm")
		}
	})
}

type hookedConn struct {
	net.Conn
	once        sync.Once
	onFirstRead func()
}

func (h *hookedConn) Read(p []byte) (int, error) {
	n, err := h.Conn.Read(p)
	if n > 0 && h.onFirstRead != nil {
		h.once.Do(h.onFirstRead)
	}
	return n, err
}
