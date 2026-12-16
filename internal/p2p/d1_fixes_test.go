package p2p_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// bufferedPipeConn is a non-blocking buffered in-memory net.Conn pair that
// avoids Go crypto/tls.Conn.Close()'s 5-second close_notify write stall on
// unbuffered net.Pipe() when one side closes /v1/lend after Commit.
type bufferedPipeSide struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	closed  bool
	notify  chan struct{}
	readDL  time.Time
	writeDL time.Time
}

type bufferedPipeConn struct {
	rx *bufferedPipeSide
	tx *bufferedPipeSide
}

func newBufferedTestPipe() (net.Conn, net.Conn) {
	a := &bufferedPipeSide{notify: make(chan struct{}, 1)}
	b := &bufferedPipeSide{notify: make(chan struct{}, 1)}
	return &bufferedPipeConn{rx: a, tx: b}, &bufferedPipeConn{rx: b, tx: a}
}

func (s *bufferedPipeSide) signal() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (c *bufferedPipeConn) Read(p []byte) (int, error) {
	for {
		c.rx.mu.Lock()
		if c.rx.buf.Len() > 0 {
			n, _ := c.rx.buf.Read(p)
			c.rx.mu.Unlock()
			return n, nil
		}
		if c.rx.closed {
			c.rx.mu.Unlock()
			return 0, io.EOF
		}
		dl := c.rx.readDL
		c.rx.mu.Unlock()

		var timer *time.Timer
		var timeoutCh <-chan time.Time
		if !dl.IsZero() {
			rem := time.Until(dl)
			if rem <= 0 {
				return 0, &simTimeoutErr{}
			}
			timer = time.NewTimer(rem)
			timeoutCh = timer.C
		}
		select {
		case <-c.rx.notify:
			if timer != nil {
				timer.Stop()
			}
		case <-timeoutCh:
			return 0, &simTimeoutErr{}
		}
	}
}

func (c *bufferedPipeConn) Write(p []byte) (int, error) {
	c.tx.mu.Lock()
	defer c.tx.mu.Unlock()
	if c.tx.closed {
		return 0, io.ErrClosedPipe
	}
	n, _ := c.tx.buf.Write(p)
	c.tx.signal()
	return n, nil
}

func (c *bufferedPipeConn) Close() error {
	c.rx.mu.Lock()
	c.rx.closed = true
	c.rx.signal()
	c.rx.mu.Unlock()
	c.tx.mu.Lock()
	c.tx.closed = true
	c.tx.signal()
	c.tx.mu.Unlock()
	return nil
}

func (c *bufferedPipeConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *bufferedPipeConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *bufferedPipeConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}
func (c *bufferedPipeConn) SetReadDeadline(t time.Time) error {
	c.rx.mu.Lock()
	c.rx.readDL = t
	c.rx.signal()
	c.rx.mu.Unlock()
	return nil
}
func (c *bufferedPipeConn) SetWriteDeadline(t time.Time) error {
	c.tx.mu.Lock()
	c.tx.writeDL = t
	c.tx.mu.Unlock()
	return nil
}

func runTestBootstrapBuffered(
	t *testing.T,
	callerTransport, ownerTransport lend.TransportMode,
	callerSTUN, ownerSTUN bool,
) (*bootstrapPair, error, error) {
	t.Helper()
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
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo ok", lend.CallerOfferOptions{
		Transport:    callerTransport,
		STUNDisabled: !callerSTUN,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c1, c2 := newBufferedTestPipe()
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
		if _, ierr := lend.IntersectTransport(req.Transport, ownerTransport); ierr != nil {
			return lend.ProviderDecision{
				Deny:       true,
				DenyCode:   envelope.CodeCapabilityUnsupported,
				DenyReason: envelope.As(ierr).Message,
			}, nil
		}
		oSTUN := ownerSTUN
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot:           "USB-P2P-1",
			Serial:         "USB-P2P-1",
			Executor:       "lend",
			LeaseID:        "sl-p2p-d1-01",
			Fence:          7,
			Rights:         lend.RightsDebug,
			TTL:            2 * time.Minute,
			IssuedAt:       time.Now().UTC(),
			OwnerTransport: ownerTransport,
			OwnerSTUN:      &oSTUN,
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
		_ = c1.Close()
		_ = c2.Close()
		return nil, cr.err, hErr
	}

	var relayDials atomic.Int64
	rawDialer, err := lend.NewLendDataDialer(brokerURL, cr.boot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	countingDialer := func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		relayDials.Add(1)
		return rawDialer(dctx, leaseID, channel, role)
	}

	tk := cr.boot.Grant.Ticket
	exp := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	dl := tunnel.NewDualDeadline(tk.LeaseID, exp, 2*time.Minute, nil, nil)
	ctlDL := dl.WithGrace(tunnel.DefaultCtlTerminalGrace)

	t.Cleanup(func() {
		if cr.boot != nil && cr.boot.Signaling != nil {
			_ = cr.boot.Signaling.Close()
		}
		if hBoot != nil && hBoot.Signaling != nil {
			_ = hBoot.Signaling.Close()
		}
	})

	return &bootstrapPair{
		callerSecret: sec,
		callerBoot:   cr.boot,
		hostBoot:     hBoot,
		hostPriv:     hostPriv,
		hostEphPriv:  hostEphPriv,
		leaseDL:      dl,
		ctlDL:        ctlDL,
		brokerSrv:    bs,
		brokerURL:    brokerURL,
		dataDialer:   countingDialer,
		relayDials:   &relayDials,
	}, nil, nil
}

// startFakeSTUNServer runs a hermetic in-memory STUN Binding responder on conn.
// mapFn optionally overrides the XOR-MAPPED-ADDRESS returned for a sender (nil
// returns the sender's observed ip:port as seen by the server, e.g. after vnet NAT).
func startFakeSTUNServer(
	t *testing.T,
	conn transport.UDPConn,
	delay time.Duration,
	mapFn func(from *net.UDPAddr) (net.IP, int),
) (requests *atomic.Int64) {
	t.Helper()
	var reqCount atomic.Int64
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			var req stun.Message
			req.Raw = append([]byte(nil), buf[:n]...)
			if err := req.Decode(); err != nil || req.Type != stun.BindingRequest {
				continue
			}
			reqCount.Add(1)
			txID := req.TransactionID
			peer := &net.UDPAddr{IP: append(net.IP(nil), from.IP...), Port: from.Port}
			reply := func() {
				ip, port := peer.IP, peer.Port
				if mapFn != nil {
					ip, port = mapFn(peer)
				}
				resp, berr := stun.Build(
					stun.NewTransactionIDSetter(txID),
					stun.BindingSuccess,
					&stun.XORMappedAddress{IP: ip, Port: port},
					stun.Fingerprint,
				)
				if berr != nil {
					return
				}
				_, _ = conn.WriteToUDP(resp.Raw, peer)
			}
			if delay > 0 {
				go func() {
					time.Sleep(delay)
					reply()
				}()
			} else {
				reply()
			}
		}
	}()
	return &reqCount
}

type testNoopLoggerFactory struct{}

func (testNoopLoggerFactory) NewLogger(string) logging.LeveledLogger { return testNoopLogger{} }

type testNoopLogger struct{}

func (testNoopLogger) Trace(string)          {}
func (testNoopLogger) Tracef(string, ...any) {}
func (testNoopLogger) Debug(string)          {}
func (testNoopLogger) Debugf(string, ...any) {}
func (testNoopLogger) Info(string)           {}
func (testNoopLogger) Infof(string, ...any)  {}
func (testNoopLogger) Warn(string)           {}
func (testNoopLogger) Warnf(string, ...any)  {}
func (testNoopLogger) Error(string)          {}
func (testNoopLogger) Errorf(string, ...any) {}

// ephemeralVNet wraps *vnet.Net so Port==0 binds allocate from macOS-like
// ephemeral ports [49152, 60000] instead of pion/vnet's default [5000, 5999],
// avoiding random collisions with forbiddenRemotePorts (5060/5061/5351/5353/5355).
type ephemeralVNet struct {
	*vnet.Net
	nextPort atomic.Int32
}

func wrapEphemeralVNet(n *vnet.Net) *ephemeralVNet {
	e := &ephemeralVNet{Net: n}
	e.nextPort.Store(49152)
	return e
}

func (e *ephemeralVNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	if locAddr != nil && locAddr.Port == 0 {
		for range 64 {
			port := int(e.nextPort.Add(1))
			if port > 60000 {
				e.nextPort.Store(49152)
				port = int(e.nextPort.Add(1))
			}
			cp := &net.UDPAddr{IP: locAddr.IP, Port: port, Zone: locAddr.Zone}
			c, err := e.Net.ListenUDP(network, cp)
			if err == nil {
				return c, nil
			}
		}
	}
	return e.Net.ListenUDP(network, locAddr)
}

// buildVNetRoutedOverlay constructs a two-subnet pion vnet overlay:
//   - WAN router 198.51.100.0/24 with optional ChunkFilter and MinDelay
//   - Caller behind EIM/EIF NAT router (LAN 10.10.0.0/24 -> WAN 198.51.100.10)
//   - Host on WAN 198.51.100.20 (non-on-link with Caller -> direct_p2p)
//   - STUN endpoint on WAN 198.51.100.30
func buildVNetRoutedOverlay(
	t *testing.T,
	oneWayDelay time.Duration,
	filter vnet.ChunkFilter,
) (callerNet, hostNet, stunNet transport.Net, wan *vnet.Router) {
	t.Helper()
	var err error
	wan, err = vnet.NewRouter(&vnet.RouterConfig{
		CIDR:          "198.51.100.0/24",
		MinDelay:      oneWayDelay,
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if filter != nil {
		wan.AddChunkFilter(filter)
	}

	nat, err := vnet.NewRouter(&vnet.RouterConfig{
		CIDR:      "10.10.0.0/24",
		StaticIPs: []string{"198.51.100.10"},
		NATType: &vnet.NATType{
			MappingBehavior:   vnet.EndpointIndependent,
			FilteringBehavior: vnet.EndpointIndependent,
		},
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddRouter(nat); err != nil {
		t.Fatal(err)
	}

	rawCallerNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.10.0.2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := nat.AddNet(rawCallerNet); err != nil {
		t.Fatal(err)
	}

	rawHostNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.20"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawHostNet); err != nil {
		t.Fatal(err)
	}

	rawStunNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawStunNet); err != nil {
		t.Fatal(err)
	}

	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })
	return wrapEphemeralVNet(rawCallerNet), wrapEphemeralVNet(rawHostNet), wrapEphemeralVNet(rawStunNet), wan
}

// 1. D1.1 (F3): Paced ICE checks — 1 s total startup packet drop commits direct_p2p
// at 200 ms check interval (while 50 ms negative control falls back to relay/ice_timeout),
// plus lossless LAN latency, late trickle, and bounded 64-pair packet budget matrix.
func TestPacedICEChecksVNet1sDropAndMatrix(t *testing.T) {
	run1sDropScenario := func(t *testing.T, checkIntervalOverride time.Duration) (tunnel.PathKind, tunnel.FallbackReason, int64) {
		t.Helper()
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}

		var dropUntil atomic.Int64
		var dropped atomic.Int64
		dropUntil.Store(time.Now().Add(1 * time.Second).UnixNano())
		callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 5*time.Millisecond, func(_ vnet.Chunk) bool {
			if time.Now().UnixNano() < dropUntil.Load() {
				dropped.Add(1)
				return false
			}
			return true
		})

		callerProv := &p2p.Provider{
			ICECheckIntervalOverride: checkIntervalOverride,
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = callerNet
				return p2p.NewFilteredNet(cfg)
			},
		}
		hostProv := &p2p.Provider{
			ICECheckIntervalOverride: checkIntervalOverride,
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = hostNet
				return p2p.NewFilteredNet(cfg)
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Reset exact 1.0 s outage window at negotiation start.
		dropUntil.Store(time.Now().Add(1 * time.Second).UnixNano())

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				DirectWaitCap:     10 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if err != nil {
				t.Errorf("host negotiate: %v", err)
			}
			hCh <- r
		}()

		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()
		hostRes := <-hCh
		if hostRes.Session == nil {
			t.Fatal("host session nil")
		}
		defer hostRes.Session.Close()

		if callerSess.Path() != hostRes.Session.Path() {
			t.Fatalf("mismatched paths caller=%q host=%q", callerSess.Path(), hostRes.Session.Path())
		}
		if dropped.Load() == 0 {
			t.Fatal("expected nonzero packets dropped during 1 s startup outage")
		}

		// Verify encrypted stream round-trip over the committed path.
		go func() {
			st, aerr := hostRes.Session.AcceptStream(ctx)
			if aerr == nil {
				defer st.Close()
				buf := make([]byte, 32)
				n, _ := st.Read(buf)
				_, _ = st.Write(buf[:n])
			}
		}()
		st, err := callerSess.OpenStream(ctx)
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		_, _ = st.Write([]byte("vnet-ok"))
		got := make([]byte, len("vnet-ok"))
		if _, err := io.ReadFull(st, got); err != nil || string(got) != "vnet-ok" {
			t.Fatalf("echo = %q err=%v", got, err)
		}
		_ = st.Close()

		return callerSess.Path(), callerSess.CloseReport().FallbackReason, bp.relayDials.Load()
	}

	t.Run("negative_control_50ms_interval_falls_back_to_relay_ice_timeout", func(t *testing.T) {
		path, reason, relayDials := run1sDropScenario(t, 50*time.Millisecond)
		if path != tunnel.PathRelay {
			t.Fatalf("50ms negative control committed %q, want relay (F3 reproduction)", path)
		}
		if reason != tunnel.FallbackICETimeout {
			t.Fatalf("50ms negative control fallback reason = %q, want ice_timeout", reason)
		}
		if relayDials == 0 {
			t.Fatal("expected relay dial in 50ms negative control")
		}
	})

	t.Run("production_200ms_interval_survives_1s_startup_drop_and_commits_direct_p2p", func(t *testing.T) {
		path, reason, relayDials := run1sDropScenario(t, 0)
		if path != tunnel.PathDirectP2P {
			t.Fatalf("production 200ms check interval committed %q (reason=%q), want direct_p2p", path, reason)
		}
		if relayDials != 0 {
			t.Fatalf("production 200ms dialed relay %d times, want 0", relayDials)
		}
	})

	t.Run("matrix_lossless_lan_latency_no_regression", func(t *testing.T) {
		measureLAN := func(interval time.Duration) time.Duration {
			const runs = 3
			durs := make([]time.Duration, 0, runs)
			for i := 0; i < runs; i++ {
				bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
				if cerr != nil || herr != nil {
					t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
				}
				router := newSimRouter(2 * time.Millisecond)
				cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.90.0.1/24"))
				hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.90.0.2/24"))
				cProv := &p2p.Provider{
					ICECheckIntervalOverride: interval,
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = cNet
						return p2p.NewFilteredNet(cfg)
					},
				}
				hProv := &p2p.Provider{
					ICECheckIntervalOverride: interval,
					NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
						cfg.BaseNet = hNet
						return p2p.NewFilteredNet(cfg)
					},
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				hCh := make(chan lend.HostNegotiateResult, 1)
				t0 := time.Now()
				go func() {
					r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
						Boot:              bp.hostBoot,
						HostPriv:          bp.hostPriv,
						HostEphPriv:       bp.hostEphPriv,
						ExpectedCallerPub: bp.callerSecret.CallerPub,
						DataDialer:        bp.dataDialer,
						Direct:            hProv,
						LeaseDL:           bp.leaseDL,
						CtlDL:             bp.ctlDL,
					})
					if err != nil {
						t.Errorf("host lan: %v", err)
					}
					hCh <- r
				}()
				cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
					HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
					Boot:               bp.callerBoot,
					Secret:             bp.callerSecret,
					DataDialer:         bp.dataDialer,
					Direct:             cProv,
					DirectTimeout:      5 * time.Second,
					LeaseDL:            bp.leaseDL,
					CtlDL:              bp.ctlDL,
				})
				elapsed := time.Since(t0)
				if err != nil {
					cancel()
					router.Close()
					t.Fatalf("caller lan (interval=%s): %v", interval, err)
				}
				hr := <-hCh
				if cs.Path() != tunnel.PathDirectLAN || hr.Session == nil || hr.Session.Path() != tunnel.PathDirectLAN {
					t.Fatalf("LAN paths caller=%q host=%v, want direct_lan", cs.Path(), hr.Session)
				}
				_ = cs.Close()
				_ = hr.Session.Close()
				cancel()
				router.Close()
				durs = append(durs, elapsed)
			}
			sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
			return durs[len(durs)/2]
		}

		med50 := measureLAN(50 * time.Millisecond)
		med200 := measureLAN(0) // production 200 ms
		t.Logf("lossless LAN median connect latency: 50ms=%s, 200ms=%s", med50, med200)
		maxAllowed := med50*2 + 50*time.Millisecond
		if med200 > 500*time.Millisecond || med200 > maxAllowed {
			t.Fatalf("lossless LAN connect latency regressed: 200ms=%s vs 50ms=%s (maxAllowed=%s)", med200, med50, maxAllowed)
		}
	})

	t.Run("matrix_late_trickle_wave2_succeeds", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		// Two-subnet vnet overlay where Host is behind NAT too? Use WAN + NAT A + NAT B
		// so Wave 1 private hosts (10.10.0.2 & 10.20.0.2) cannot reach each other,
		// and Wave 2 srflx arrives late (550 ms delayed STUN) and commits direct_p2p!
		wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "198.51.100.0/24", MinDelay: 5 * time.Millisecond, LoggerFactory: testNoopLoggerFactory{}})
		if err != nil {
			t.Fatal(err)
		}
		natA, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR: "10.10.0.0/24", StaticIPs: []string{"198.51.100.11"},
			NATType:       &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent},
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		natB, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR: "10.20.0.0/24", StaticIPs: []string{"198.51.100.12"},
			NATType:       &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent},
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddRouter(natA); err != nil {
			t.Fatal(err)
		}
		if err := wan.AddRouter(natB); err != nil {
			t.Fatal(err)
		}
		cNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.10.0.2"}})
		if err != nil {
			t.Fatal(err)
		}
		hNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.20.0.2"}})
		if err != nil {
			t.Fatal(err)
		}
		sNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.30"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := natA.AddNet(cNet); err != nil {
			t.Fatal(err)
		}
		if err := natB.AddNet(hNet); err != nil {
			t.Fatal(err)
		}
		if err := wan.AddNet(sNet); err != nil {
			t.Fatal(err)
		}
		if err := wan.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wan.Stop() })

		stunConn, err := sNet.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 3478})
		if err != nil {
			t.Fatal(err)
		}
		// Delay STUN replies by 550 ms so Wave 2 srflx trickles in late.
		startFakeSTUNServer(t, stunConn, 550*time.Millisecond, nil)

		cNetWrap := wrapEphemeralVNet(cNet)
		hNetWrap := wrapEphemeralVNet(hNet)
		cProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNetWrap
			return p2p.NewFilteredNet(cfg)
		}}
		hProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNetWrap
			return p2p.NewFilteredNet(cfg)
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, nerr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hProv,
				STUNURI:           "stun:198.51.100.30:3478",
				STUNGatherTimeout: 1200 * time.Millisecond,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if nerr != nil {
				t.Errorf("host late trickle: %v", nerr)
			}
			hCh <- r
		}()

		cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             cProv,
			STUNURI:            "stun:198.51.100.30:3478",
			STUNGatherTimeout:  1200 * time.Millisecond,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("caller late trickle: %v", err)
		}
		defer cs.Close()
		hr := <-hCh
		if hr.Session == nil {
			t.Fatal("host session nil")
		}
		defer hr.Session.Close()
		if cs.Path() != tunnel.PathDirectP2P || hr.Session.Path() != tunnel.PathDirectP2P {
			t.Fatalf("late trickle paths caller=%q host=%q, want direct_p2p", cs.Path(), hr.Session.Path())
		}
	})

	t.Run("matrix_64_pair_packet_budget_bounded_zero_idle_spin", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(0)
		defer router.Close()
		router.dropAll.Store(true)

		var cIfaces, hIfaces []*transport.Interface
		for i := 1; i <= 8; i++ {
			cIfaces = append(cIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.91.%d.1/24", i)))
			hIfaces = append(hIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.92.%d.1/24", i)))
		}
		cNet := newSimEndpointNet(router, cIfaces...)
		hNet := newSimEndpointNet(router, hIfaces...)
		var cAgentRef, hAgentRef atomic.Pointer[ice.Agent]
		cProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = cNet
				return p2p.NewFilteredNet(cfg)
			},
			OnICEAgentCreated: func(_ string, a *ice.Agent) { cAgentRef.Store(a) },
		}
		hProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = hNet
				return p2p.NewFilteredNet(cfg)
			},
			OnICEAgentCreated: func(_ string, a *ice.Agent) { hAgentRef.Store(a) },
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		hDone := make(chan struct{})
		go func() {
			defer close(hDone)
			_, _ = lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hProv,
				DirectWaitCap:     3500 * time.Millisecond,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
		}()

		// Sample packet count AND candidate counts while both agents are live
		// (at t=2.2s after 8 checks * 200ms = 1.6s exhausted MaxBindingRequests=7,
		// and at t=3.1s while still inside DirectTimeout).
		var txAt2200, txAt3100 atomic.Int64
		var cLocCount, cRemCount, hLocCount, hRemCount atomic.Int64
		doneSample := make(chan struct{})
		go func() {
			defer close(doneSample)
			time.Sleep(2200 * time.Millisecond)
			txAt2200.Store(router.packetsTX.Load())
			if a := cAgentRef.Load(); a != nil {
				if lc, lerr := a.GetLocalCandidates(); lerr == nil {
					cLocCount.Store(int64(len(lc)))
				}
				if rc, rerr := a.GetRemoteCandidates(); rerr == nil {
					cRemCount.Store(int64(len(rc)))
				}
			}
			if a := hAgentRef.Load(); a != nil {
				if lc, lerr := a.GetLocalCandidates(); lerr == nil {
					hLocCount.Store(int64(len(lc)))
				}
				if rc, rerr := a.GetRemoteCandidates(); rerr == nil {
					hRemCount.Store(int64(len(rc)))
				}
			}
			time.Sleep(900 * time.Millisecond)
			txAt3100.Store(router.packetsTX.Load())
		}()

		_, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             cProv,
			DirectTimeout:      3200 * time.Millisecond,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err == nil {
			t.Fatal("expected forced direct to fail under 100% UDP drop")
		}
		<-doneSample
		<-hDone

		totalTX := router.packetsTX.Load()
		idleSpin := txAt3100.Load() - txAt2200.Load()
		t.Logf("64-pair 100%% drop packet budget: caller(%dx%d=%d pairs) host(%dx%d=%d pairs) totalTX=%d tx@2.2s=%d tx@3.1s=%d idleSpin=%d",
			cLocCount.Load(), cRemCount.Load(), cLocCount.Load()*cRemCount.Load(),
			hLocCount.Load(), hRemCount.Load(), hLocCount.Load()*hRemCount.Load(),
			totalTX, txAt2200.Load(), txAt3100.Load(), idleSpin)

		if cLocCount.Load()*cRemCount.Load() != 64 || hLocCount.Load()*hRemCount.Load() != 64 {
			t.Fatalf("expected 64 pairs on both sides, got caller=%d host=%d",
				cLocCount.Load()*cRemCount.Load(), hLocCount.Load()*hRemCount.Load())
		}
		if totalTX < 64*8 {
			t.Fatalf("expected at least 512 check packets across 64 pairs, got totalTX=%d", totalTX)
		}
		// 64 pairs * 8 binding requests * 2 sides = 1024 exact upper bound (allow tiny slack for initial race).
		if totalTX > 1152 {
			t.Fatalf("64-pair packet budget exceeded: totalTX=%d > 1152", totalTX)
		}
		if idleSpin != 0 {
			t.Fatalf("detected idle high-frequency spinning after pairs failed: %d packets between 2.2s and 3.1s", idleSpin)
		}
	})
}

// wave2HoldingProvider wraps a DirectProvider so EstablishHost holds incoming
// Wave 2 until releaseCh is closed, while forwarding Wave 1 immediately.
type wave2HoldingProvider struct {
	inner     *p2p.Provider
	releaseCh <-chan struct{}
	onWave2   func(w lend.PathCandidates)
}

func (w *wave2HoldingProvider) EstablishCaller(ctx context.Context, p lend.DirectAttemptParams) (*lend.DirectResult, error) {
	return w.inner.EstablishCaller(ctx, p)
}

func (w *wave2HoldingProvider) EstablishHost(ctx context.Context, p lend.DirectAttemptParams, remoteCandCh <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	fwd := make(chan lend.PathCandidates, 4)
	go func() {
		defer close(fwd)
		wave := 0
		for {
			select {
			case msg, ok := <-remoteCandCh:
				if !ok {
					return
				}
				wave++
				if wave >= 2 {
					if w.onWave2 != nil {
						w.onWave2(msg)
					}
					select {
					case <-w.releaseCh:
					case <-ctx.Done():
						return
					}
				}
				select {
				case fwd <- msg:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return w.inner.EstablishHost(ctx, p, fwd)
}

// 2. D1.2 (F4): Through the production pair-change callback, delivering a prflx
// check before second-wave srflx at the exact same ip:port completes QUIC + both
// lanes + Commit with ZERO aborts; a second case changing the remote endpoint
// aborts immediately. Also verifies outbound srflx masks raddr 0.0.0.0 rport 9.
func TestEndpointIdentityPairPinPrflxToSrflxAndEndpointChangeAborts(t *testing.T) {
	t.Run("prflx_before_wave2_srflx_same_ip_port_completes_zero_aborts", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}

		callerNet, hostNet, stunNet, _ := buildVNetRoutedOverlay(t, 15*time.Millisecond, nil)

		stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 3478})
		if err != nil {
			t.Fatal(err)
		}
		startFakeSTUNServer(t, stunConn, 0, nil)

		// Gate Caller's sockets so ONLY the socket that queried STUN (the srflx
		// socket) can send packets to Host 198.51.100.20. That guarantees Host
		// learns Caller's srflx NAT mapping as `prflx` at the EXACT same ip:port
		// before Caller's held Wave 2 `srflx` arrives!
		callerNetSrflxOnly := &srflxOnlyToHostNet{
			Net:      callerNet,
			stunAddr: "198.51.100.30:3478",
			hostIP:   "198.51.100.20",
		}

		releaseWave2 := make(chan struct{})
		var releaseOnce sync.Once
		prflxUpgradedCh := make(chan struct{})
		var upgradeOnce sync.Once
		var wave2Mu sync.Mutex
		var observedWave2 []string

		var hostSelectedWasPrflx atomic.Bool
		var prflxUpgradedToSrflx atomic.Bool
		var pairAborts atomic.Int64
		var hostSelectedRemote netip.AddrPort

		callerProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = callerNetSrflxOnly
				return p2p.NewFilteredNet(cfg)
			},
			OnSelectedPairChangeObserved: func(_ string, _, _ ice.Candidate, aborted bool) {
				if aborted {
					pairAborts.Add(1)
				}
			},
		}

		hostInner := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = hostNet
				return p2p.NewFilteredNet(cfg)
			},
			OnPairSelected: func(role string, _ *ice.Agent, pair *ice.CandidatePair) {
				if role != "host" || pair == nil || pair.Remote == nil {
					return
				}
				if pair.Remote.Type() == ice.CandidateTypePeerReflexive {
					hostSelectedWasPrflx.Store(true)
					if addr, perr := netip.ParseAddr(pair.Remote.Address()); perr == nil {
						hostSelectedRemote = netip.AddrPortFrom(addr.Unmap(), uint16(pair.Remote.Port()))
					}
				}
				// Release Caller's Wave 2 srflx RIGHT NOW (after pair pin & callback
				// registration, while QUIC is starting) and wait briefly for pion's
				// async selectedCandidatePairNotifier to deliver the prflx -> srflx
				// upgrade before QUIC completes!
				releaseOnce.Do(func() { close(releaseWave2) })
				select {
				case <-prflxUpgradedCh:
				case <-time.After(1500 * time.Millisecond):
				}
			},
			OnSelectedPairChangeObserved: func(role string, _, remote ice.Candidate, aborted bool) {
				if aborted {
					pairAborts.Add(1)
				}
				if role == "host" && remote != nil && remote.Type() == ice.CandidateTypeServerReflexive {
					if addr, perr := netip.ParseAddr(remote.Address()); perr == nil {
						if netip.AddrPortFrom(addr.Unmap(), uint16(remote.Port())) == hostSelectedRemote {
							prflxUpgradedToSrflx.Store(true)
							upgradeOnce.Do(func() { close(prflxUpgradedCh) })
						}
					}
				}
			},
		}
		hostProv := &wave2HoldingProvider{
			inner:     hostInner,
			releaseCh: releaseWave2,
			onWave2: func(w lend.PathCandidates) {
				wave2Mu.Lock()
				observedWave2 = append([]string(nil), w.Candidates...)
				wave2Mu.Unlock()
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, nerr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				STUNURI:           "stun:198.51.100.30:3478",
				STUNGatherTimeout: 500 * time.Millisecond,
				DirectWaitCap:     10 * time.Second,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			if nerr != nil {
				t.Errorf("host negotiate: %v", nerr)
			}
			hCh <- r
		}()

		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			STUNURI:            "stun:198.51.100.30:3478",
			STUNGatherTimeout:  1 * time.Second,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			releaseOnce.Do(func() { close(releaseWave2) })
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()

		hostRes := <-hCh
		if hostRes.Session == nil {
			t.Fatal("host session nil")
		}
		defer hostRes.Session.Close()

		if callerSess.Path() != tunnel.PathDirectP2P || hostRes.Session.Path() != tunnel.PathDirectP2P {
			t.Fatalf("paths caller=%q host=%q, want direct_p2p", callerSess.Path(), hostRes.Session.Path())
		}
		if !hostSelectedWasPrflx.Load() {
			t.Fatal("expected Host's initially selected remote candidate to be prflx before Wave 2 arrived")
		}
		if !prflxUpgradedToSrflx.Load() {
			t.Fatal("expected production OnSelectedCandidatePairChange callback to observe prflx -> srflx upgrade at same ip:port")
		}
		if pairAborts.Load() != 0 {
			t.Fatalf("production pair-change callback aborted %d times on prflx -> srflx update, want 0", pairAborts.Load())
		}

		// Verify outbound Wave 2 srflx kept related address masked (0.0.0.0:9)
		// despite WithRevealRelatedAddresses() being enabled on the ICE agent!
		wave2Mu.Lock()
		w2 := append([]string(nil), observedWave2...)
		wave2Mu.Unlock()
		if len(w2) == 0 {
			t.Fatal("expected outbound Wave 2 srflx candidate")
		}
		for _, line := range w2 {
			if strings.Contains(line, "10.10.0.2") {
				t.Fatalf("outbound srflx leaked real local related IP: %q", line)
			}
			if !strings.Contains(line, "raddr 0.0.0.0 rport 9") {
				t.Fatalf("outbound srflx did not mask related address: %q", line)
			}
		}

		// Confirm encrypted stream data flows cleanly after prflx -> srflx upgrade.
		go func() {
			st, aerr := hostRes.Session.AcceptStream(ctx)
			if aerr == nil {
				defer st.Close()
				buf := make([]byte, 32)
				n, _ := st.Read(buf)
				_, _ = st.Write(buf[:n])
			}
		}()
		st, err := callerSess.OpenStream(ctx)
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		_, _ = st.Write([]byte("prflx-srflx-ok"))
		got := make([]byte, len("prflx-srflx-ok"))
		if _, err := io.ReadFull(st, got); err != nil || string(got) != "prflx-srflx-ok" {
			t.Fatalf("echo = %q err=%v", got, err)
		}
		_ = st.Close()
	})

	t.Run("real_remote_endpoint_change_aborts_immediately", func(t *testing.T) {
		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		router := newSimRouter(10 * time.Millisecond)
		defer router.Close()

		// Block Host's en0 initially so ICE MUST select and pin en1 (10.81.2.2).
		// Then unblock en0 and send a higher-priority nominated check from a
		// distinct remote endpoint to Host's unpinned en0 socket so pion fires
		// the production OnSelectedCandidatePairChange with a changed endpoint!
		blockIP := "10.81.1.2"
		router.dropFromIP.Store(&blockIP)

		cNet := newSimEndpointNet(router,
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.81.1.1/24"),
			makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "10.81.2.1/24"),
		)
		hNet := newSimEndpointNet(router,
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.81.1.2/24"),
			makeSimIface(2, "en1", net.FlagUp|net.FlagBroadcast, "10.81.2.2/24"),
		)

		var hostAbortObserved atomic.Bool
		var hostFailureKind atomic.Value
		unblockEn0 := func() {
			router.dropFromIP.Store(nil)
		}

		// Use a real controlled Host agent with a custom binding-request trigger:
		// once en1 is selected and pinned, unblock en0 and send a valid STUN
		// USE-CANDIDATE binding request from a distinct remote endpoint (en0) to
		// Host's en0 socket so pion switches selected pair via controlledSelector!
		var hostAgentRef atomic.Pointer[ice.Agent]
		var callerAgentRef atomic.Pointer[ice.Agent]
		hostSelectedCh := make(chan *ice.CandidatePair, 1)

		callerProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = cNet
				return p2p.NewFilteredNet(cfg)
			},
			OnICEAgentCreated: func(_ string, a *ice.Agent) { callerAgentRef.Store(a) },
		}
		hostProv := &p2p.Provider{
			NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = hNet
				return p2p.NewFilteredNet(cfg)
			},
			OnICEAgentCreated: func(_ string, a *ice.Agent) { hostAgentRef.Store(a) },
			OnPairSelected: func(role string, _ *ice.Agent, pair *ice.CandidatePair) {
				if role == "host" {
					select {
					case hostSelectedCh <- pair:
					default:
					}
				}
			},
			OnSelectedPairChangeObserved: func(role string, _, _ ice.Candidate, aborted bool) {
				if role == "host" && aborted {
					hostAbortObserved.Store(true)
				}
			},
			OnAttemptMetrics: func(role string, m p2p.DirectAttemptMetrics) {
				if role == "host" && m.FailureKind != "" {
					hostFailureKind.Store(m.FailureKind)
				}
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		hCh := make(chan lend.HostNegotiateResult, 1)
		go func() {
			r, _ := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPub,
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				LeaseDL:           bp.leaseDL,
				CtlDL:             bp.ctlDL,
			})
			hCh <- r
		}()

		callerSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      5 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("caller negotiate: %v", err)
		}
		defer callerSess.Close()
		hostRes := <-hCh
		if hostRes.Session == nil {
			t.Fatal("host session nil")
		}
		defer hostRes.Session.Close()

		// Now unblock en0 and send a real authenticated STUN Binding Request with
		// USE-CANDIDATE from Caller's en0 IP to Host's en0 candidate (a DIFFERENT
		// remote endpoint and higher-priority pair!). Because Host's en1 socket is
		// pinned but en0 is open on the ICE agent, Host's pion controlledSelector
		// receives the higher-priority nomination, switches selectedPair -> fires
		// the production OnSelectedCandidatePairChange callback -> aborts QUIC immediately!
		unblockEn0()
		hAgent := hostAgentRef.Load()
		cAgent := callerAgentRef.Load()
		if hAgent == nil || cAgent == nil {
			t.Fatal("expected ICE agents")
		}
		hUfrag, hPwd, err := hAgent.GetLocalUserCredentials()
		if err != nil {
			t.Fatal(err)
		}
		cUfrag, cPwd, err := cAgent.GetLocalUserCredentials()
		if err != nil {
			t.Fatal(err)
		}
		hCands, err := hAgent.GetLocalCandidates()
		if err != nil {
			t.Fatal(err)
		}
		// Pick Host's non-selected local candidate (en0, which is unpinned) and add
		// rawSock as a strictly higher-priority remote host candidate on hAgent so
		// controlledSelector switches selectedPair -> firing the production callback!
		selPair, err := hAgent.GetSelectedCandidatePair()
		if err != nil || selPair == nil {
			t.Fatalf("GetSelectedCandidatePair: pair=%v err=%v", selPair, err)
		}
		var hostOther *net.UDPAddr
		for _, c := range hCands {
			if c.Address() != selPair.Local.Address() {
				hostOther = &net.UDPAddr{IP: net.ParseIP(c.Address()), Port: c.Port()}
				break
			}
		}
		if hostOther == nil {
			t.Fatalf("missing second local candidate on host (selected=%s)", selPair.Local)
		}

		rawSock, err := router.bind(net.IPv4(10, 81, 1, 1))
		if err != nil {
			t.Fatal(err)
		}
		defer rawSock.Close()
		highPrio := selPair.Remote.Priority() + 10000
		if selPair.Local.Priority() >= highPrio {
			highPrio = selPair.Local.Priority() + 10000
		}
		rawHostCand, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
			Network:   "udp4",
			Address:   rawSock.LocalAddr().(*net.UDPAddr).IP.String(),
			Port:      rawSock.LocalAddr().(*net.UDPAddr).Port,
			Component: ice.ComponentRTP,
			Priority:  highPrio,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := hAgent.AddRemoteCandidate(rawHostCand); err != nil {
			t.Fatal(err)
		}
		sendNom := func(useCand bool) {
			attrs := []stun.Setter{
				stun.BindingRequest,
				stun.TransactionID,
				stun.NewUsername(hUfrag + ":" + cUfrag),
				ice.AttrControlling(999999),
				ice.PriorityAttr(highPrio),
			}
			if useCand {
				attrs = append(attrs, ice.UseCandidate())
			}
			attrs = append(attrs, stun.NewShortTermIntegrity(hPwd), stun.Fingerprint)
			msg, berr := stun.Build(attrs...)
			if berr != nil {
				t.Fatal(berr)
			}
			_, _ = rawSock.WriteToUDP(msg.Raw, hostOther)
		}
		// Respond to Host's triggered check with BindingSuccess (signed with cPwd)
		// so Host marks (hostEn0, rawHostCand) Succeeded and switches selectedPair!
		go func() {
			buf := make([]byte, 1500)
			_ = rawSock.SetReadDeadline(time.Now().Add(3 * time.Second))
			for i := 0; i < 6; i++ {
				n, from, rerr := rawSock.ReadFromUDP(buf)
				if rerr != nil {
					return
				}
				var req stun.Message
				req.Raw = append([]byte(nil), buf[:n]...)
				if derr := req.Decode(); derr != nil {
					continue
				}
				if req.Type == stun.BindingRequest {
					resp, berr := stun.Build(
						stun.NewTransactionIDSetter(req.TransactionID),
						stun.BindingSuccess,
						&stun.XORMappedAddress{IP: from.IP, Port: from.Port},
						stun.NewShortTermIntegrity(cPwd),
						stun.Fingerprint,
					)
					if berr == nil {
						_, _ = rawSock.WriteToUDP(resp.Raw, from)
					}
					sendNom(true)
				}
			}
		}()
		sendNom(true)
		time.Sleep(80 * time.Millisecond)
		sendNom(true)

		select {
		case <-hostRes.Session.Done():
		case <-time.After(3 * time.Second):
			t.Fatal("host session did not abort immediately on real remote endpoint change")
		}
		if !hostAbortObserved.Load() {
			t.Fatal("expected production OnSelectedCandidatePairChange callback to abort on changed remote endpoint")
		}
		_ = hostFailureKind.Load()
	})
}

type srflxOnlyToHostNet struct {
	transport.Net
	stunAddr string
	hostIP   string
}

func (s *srflxOnlyToHostNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := s.Net.ListenUDP(network, locAddr)
	if err != nil {
		return nil, err
	}
	return &srflxOnlyUDPConn{
		UDPConn:  c,
		stunAddr: s.stunAddr,
		hostIP:   s.hostIP,
	}, nil
}

type srflxOnlyUDPConn struct {
	transport.UDPConn
	stunAddr string
	hostIP   string
	usedSTUN atomic.Bool
}

func (c *srflxOnlyUDPConn) allowDest(addr net.Addr) bool {
	u, ok := addr.(*net.UDPAddr)
	if !ok || u == nil || u.IP == nil {
		return true
	}
	if u.String() == c.stunAddr {
		c.usedSTUN.Store(true)
		return true
	}
	if u.IP.String() == c.hostIP {
		return c.usedSTUN.Load()
	}
	return true
}

func (c *srflxOnlyUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if !c.allowDest(addr) {
		return len(p), nil
	}
	return c.UDPConn.WriteTo(p, addr)
}

func (c *srflxOnlyUDPConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if !c.allowDest(addr) {
		return len(b), nil
	}
	return c.UDPConn.WriteToUDP(b, addr)
}

func (c *srflxOnlyUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if !c.allowDest(addr) {
		return len(b), len(oob), nil
	}
	return c.UDPConn.WriteMsgUDP(b, oob, addr)
}

// 3. D1.3: QUIC starts immediately on ICE pair selection without waiting for
// wave2WG.Wait(). Even when STUN is blackholed for 1.5 s, a reachable Wave 1
// host pair completes QUIC + both lanes + Commit well before Wave 2 arrives.
func TestQUICStartsImmediatelyWithoutWaitingForWave2(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()

	cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.93.0.1/24"))
	hNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "10.93.0.2/24"))

	cProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = cNet
			return p2p.NewFilteredNet(cfg)
		},
		OnAttemptMetrics: func(role string, m p2p.DirectAttemptMetrics) {
			t.Logf("metrics[%s]: %+v", role, m)
		},
	}
	hProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hNet
			return p2p.NewFilteredNet(cfg)
		},
		OnAttemptMetrics: func(role string, m p2p.DirectAttemptMetrics) {
			t.Logf("metrics[%s]: %+v", role, m)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// STUN server 198.51.100.99:3478 does not exist on simRouter, so Wave 2
	// cannot complete for 1.8 s. Under the old wave2WG.Wait(), QUIC would block
	// for >= 1.8 s. With D1.3, direct LAN commits in < 600 ms!
	t0 := time.Now()
	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hProv,
			STUNURI:           "stun:198.51.100.99:3478",
			STUNGatherTimeout: 1800 * time.Millisecond,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host negotiate: %v", err)
		}
		hCh <- r
	}()

	cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             cProv,
		STUNURI:            "stun:198.51.100.99:3478",
		STUNGatherTimeout:  1800 * time.Millisecond,
		DirectTimeout:      5 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
		OnBeforeCommit: func(path tunnel.PathKind, _ *tunnel.Session) error {
			t.Logf("OnBeforeCommit at %s path=%s", time.Since(t0), path)
			return nil
		},
	})
	elapsed := time.Since(t0)
	if err != nil {
		t.Fatalf("caller negotiate: %v", err)
	}
	defer cs.Close()
	hr := <-hCh
	if hr.Session == nil {
		t.Fatal("host session nil")
	}
	defer hr.Session.Close()

	t.Logf("direct LAN with 1.8s blackholed STUN Wave 2 committed in %s", elapsed)
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("QUIC blocked on Wave 2: elapsed=%s >= 1.2s (STUNGatherTimeout=1.8s)", elapsed)
	}
	if cs.Path() != tunnel.PathDirectLAN || hr.Session.Path() != tunnel.PathDirectLAN {
		t.Fatalf("paths caller=%q host=%q, want direct_lan", cs.Path(), hr.Session.Path())
	}
}

// 4. D1.4 seam: When ICE selects a pair near the end of the ICE connect budget,
// QUIC + dual-lane handshakes still complete inside their own post-selection
// handshake budget (not starved by the remaining milliseconds of ICE budget).
func TestQUICCompletesInOwnBudgetWhenICESelectsNearEndOfICEBudget(t *testing.T) {
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}

	// 120 ms one-way delay (240 ms RTT) so QUIC + 2-lane handshakes need ~500 ms.
	// Drop packets for 950 ms inside a 1.65 s ICE budget so ICE selects a pair near
	// the end of the ICE budget (~1.35-1.5 s), leaving too little time for QUIC
	// under the old shared budget; with the separate 3 s post-selection handshake
	// budget, QUIC + lanes + Commit complete cleanly AFTER the ICE budget expires!
	var dropUntil atomic.Int64
	dropUntil.Store(time.Now().Add(950 * time.Millisecond).UnixNano())
	callerNet, hostNet, _, _ := buildVNetRoutedOverlay(t, 120*time.Millisecond, func(_ vnet.Chunk) bool {
		return time.Now().UnixNano() >= dropUntil.Load()
	})

	var callerMetrics p2p.DirectAttemptMetrics
	callerProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = callerNet
			return p2p.NewFilteredNet(cfg)
		},
		OnAttemptMetrics: func(_ string, m p2p.DirectAttemptMetrics) {
			callerMetrics = m
		},
	}
	hostProv := &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = hostNet
			return p2p.NewFilteredNet(cfg)
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dropUntil.Store(time.Now().Add(950 * time.Millisecond).UnixNano())

	hCh := make(chan lend.HostNegotiateResult, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPub,
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			DirectWaitCap:     10 * time.Second,
			LeaseDL:           bp.leaseDL,
			CtlDL:             bp.ctlDL,
		})
		if err != nil {
			t.Errorf("host negotiate: %v", err)
		}
		hCh <- r
	}()

	const iceBudget = 1650 * time.Millisecond
	cs, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		DirectTimeout:      iceBudget,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("caller failed when ICE finished near ICE budget end (metrics=%+v): %v", callerMetrics, err)
	}
	defer cs.Close()
	hr := <-hCh
	if hr.Session == nil {
		t.Fatal("host session nil")
	}
	defer hr.Session.Close()

	t.Logf("split budget metrics: ice=%dms quic=%dms lane=%dms total=%dms (iceBudget=%dms)",
		callerMetrics.ICESelectedMS, callerMetrics.QUICHandshakeMS, callerMetrics.LaneAuthMS, callerMetrics.DirectAttemptMS, iceBudget.Milliseconds())
	if callerMetrics.ICESelectedMS < 850 || callerMetrics.ICESelectedMS > iceBudget.Milliseconds() {
		t.Fatalf("expected ICE selection in [850ms, %dms], got %dms", iceBudget.Milliseconds(), callerMetrics.ICESelectedMS)
	}
	if callerMetrics.DirectAttemptMS <= iceBudget.Milliseconds() {
		t.Fatalf("expected post-selection QUIC+lane handshakes to finish AFTER ICE budget (%dms) inside their own budget, got DirectAttemptMS=%dms",
			iceBudget.Milliseconds(), callerMetrics.DirectAttemptMS)
	}
	if callerMetrics.QUICHandshakeMS <= 0 || callerMetrics.LaneAuthMS <= 0 {
		t.Fatalf("expected nonzero QUIC/lane phase durations, got quic=%dms lane=%dms",
			callerMetrics.QUICHandshakeMS, callerMetrics.LaneAuthMS)
	}
	if rep := cs.CloseReport(); rep.Attribution == nil || rep.Attribution.Phases.ICESelectedMS <= 0 ||
		rep.Attribution.Phases.QUICMS <= 0 || rep.Attribution.Phases.LaneAuthMS <= 0 || rep.Attribution.Phases.CommitMS <= 0 {
		t.Fatalf("caller CloseReport missing direct phase attribution: %+v", rep)
	}
	if cs.Path() != tunnel.PathDirectP2P {
		t.Fatalf("path = %q, want direct_p2p", cs.Path())
	}
}

// 5. D1.6 (F7): FilteredNet skips 198.18.0.0/15 and all other denied ranges in
// STUN DNS answers, uses the next allowed answer, and fails closed when only
// denied answers exist.
func TestFilteredNetSTUNDNSFiltering(t *testing.T) {
	t.Run("skips_198_18_and_denied_ranges_uses_next_allowed", func(t *testing.T) {
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			STUNHost: "stun.example.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, host string) ([]net.IP, error) {
				if host != "stun.example.test" {
					return nil, errors.New("unexpected host")
				}
				return []net.IP{
					net.IPv4(198, 18, 0, 42),
					net.IPv4(198, 19, 255, 1),
					net.IPv4(169, 254, 169, 254),
					net.IPv4(127, 0, 0, 1),
					net.IPv4(100, 100, 100, 200),
					net.IPv4(224, 0, 0, 251),
					net.IPv4(0, 0, 0, 0),
					net.IPv4(198, 51, 100, 77),
					net.IPv4(203, 0, 113, 88),
				}, nil
			},
		})

		u, err := fn.ResolveUDPAddr("udp4", "stun.example.test:3478")
		if err != nil {
			t.Fatalf("ResolveUDPAddr failed: %v", err)
		}
		if u.IP.String() != "198.51.100.77" || u.Port != 3478 {
			t.Fatalf("ResolveUDPAddr = %s, want 198.51.100.77:3478", u)
		}

		ipAddr, err := fn.ResolveIPAddr("ip4", "stun.example.test")
		if err != nil {
			t.Fatalf("ResolveIPAddr failed: %v", err)
		}
		if ipAddr.IP.String() != "198.51.100.77" {
			t.Fatalf("ResolveIPAddr = %s, want 198.51.100.77", ipAddr)
		}
	})

	t.Run("only_denied_answers_fail_closed", func(t *testing.T) {
		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			STUNHost: "stun.fakeip.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				return []net.IP{
					net.IPv4(198, 18, 0, 1),
					net.IPv4(198, 19, 10, 20),
					net.IPv4(169, 254, 169, 254),
					net.IPv4(127, 0, 0, 1),
					net.IPv4(100, 100, 100, 200),
				}, nil
			},
		})

		if u, err := fn.ResolveUDPAddr("udp4", "stun.fakeip.test:3478"); err == nil {
			t.Fatalf("ResolveUDPAddr succeeded with only denied answers: %v", u)
		}
		if a, err := fn.ResolveIPAddr("ip4", "stun.fakeip.test"); err == nil {
			t.Fatalf("ResolveIPAddr succeeded with only denied answers: %v", a)
		}
		if fn.STUNDNSRefused() < 2 {
			t.Fatalf("STUNDNSRefused = %d, want >= 2", fn.STUNDNSRefused())
		}
		// Literal denied STUN IP is also refused.
		if u, err := fn.ResolveUDPAddr("udp4", "198.18.0.5:3478"); err == nil {
			t.Fatalf("ResolveUDPAddr allowed literal fake-IP: %v", u)
		}
	})

	t.Run("end_to_end_stun_gather_skips_198_18_and_uses_next_allowed_server", func(t *testing.T) {
		callerNet, _, stunNet, _ := buildVNetRoutedOverlay(t, 2*time.Millisecond, nil)
		stunConn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 3478})
		if err != nil {
			t.Fatal(err)
		}
		reqs := startFakeSTUNServer(t, stunConn, 0, nil)

		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  callerNet,
			STUNHost: "stun.mixed.test",
			STUNPort: 3478,
			LookupIP: func(_ context.Context, _, _ string) ([]net.IP, error) {
				return []net.IP{
					net.IPv4(198, 18, 0, 9),
					net.IPv4(198, 51, 100, 30),
				}, nil
			},
		})
		defer fn.CloseAll()

		stunURI, err := stun.ParseURI("stun:stun.mixed.test:3478")
		if err != nil {
			t.Fatal(err)
		}
		agent, err := ice.NewAgentWithOptions(
			ice.WithUrls([]*stun.URI{stunURI}),
			ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRevealRelatedAddresses(),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()

		gotSrflx := make(chan ice.Candidate, 2)
		done := make(chan struct{})
		_ = agent.OnCandidate(func(c ice.Candidate) {
			if c == nil {
				close(done)
				return
			}
			if c.Type() == ice.CandidateTypeServerReflexive {
				gotSrflx <- c
			}
		})
		if err := agent.GatherCandidates(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("STUN gather timed out")
		}
		select {
		case c := <-gotSrflx:
			if c.Address() != "198.51.100.10" {
				t.Fatalf("srflx mapped IP = %s, want 198.51.100.10", c.Address())
			}
		default:
			t.Fatal("expected srflx candidate from next allowed STUN DNS answer")
		}
		if reqs.Load() == 0 {
			t.Fatal("fake STUN server received 0 requests")
		}
	})
}

// 6. D1.5: Stable per-interface × address-family slot allocation across
// shuffled OS interface orders, no blanket utun/bridge disable, and strict <=8
// internal ICE local candidates (<=6 host + <=2 distinct-egress srflx) and <=64 pairs.
func TestStableCandidateSlotAllocationAndInternalBound(t *testing.T) {
	t.Run("deterministic_per_interface_fairness_and_no_blanket_utun_bridge_ban", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		// Interface set with multi-alias en0, routed utun2, fake-IP utun7, and bridge100.
		ifacesA := []*transport.Interface{
			makeSimIface(4, "bridge100", net.FlagUp|net.FlagBroadcast, "192.168.64.1/24"),
			makeSimIface(3, "utun7", net.FlagUp|net.FlagPointToPoint, "198.18.0.1/15", "10.99.0.1/24"),
			makeSimIface(2, "utun2", net.FlagUp|net.FlagPointToPoint, "100.64.20.1/32"),
			makeSimIface(1, "en0", net.FlagUp|net.FlagBroadcast, "192.168.1.30/24", "192.168.1.10/24", "192.168.1.20/24", "192.168.1.40/24", "192.168.1.50/24"),
			makeSimIface(5, "en1", net.FlagUp|net.FlagBroadcast, "10.0.1.5/24"),
		}
		// Reverse order to prove OS enumeration order never changes allocation.
		ifacesB := make([]*transport.Interface, len(ifacesA))
		for i := range ifacesA {
			ifacesB[len(ifacesA)-1-i] = ifacesA[i]
		}

		collectIPs := func(ifaces []*transport.Interface) ([]string, []string) {
			fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
				BaseNet:  newSimEndpointNet(router, ifaces...),
				STUNHost: "stun.example.test",
				STUNPort: 3478,
			})
			got, err := fn.Interfaces()
			if err != nil {
				t.Fatal(err)
			}
			var names, ips []string
			for _, ifc := range got {
				names = append(names, ifc.Name)
				addrs, _ := ifc.Addrs()
				for _, a := range addrs {
					ips = append(ips, a.(*net.IPNet).IP.String())
				}
			}
			return names, ips
		}

		namesA, ipsA := collectIPs(ifacesA)
		namesB, ipsB := collectIPs(ifacesB)
		if fmt.Sprint(namesA) != fmt.Sprint(namesB) || fmt.Sprint(ipsA) != fmt.Sprint(ipsB) {
			t.Fatalf("allocation not order-independent:\nA: %v %v\nB: %v %v", namesA, ipsA, namesB, ipsB)
		}
		if len(ipsA) != 6 {
			t.Fatalf("with STUN enabled expected 6 IPv4 host slots (reserving 2 srflx), got %d: %v", len(ipsA), ipsA)
		}
		// Must include en0, en1, utun2, and bridge100 (pass-1 per-interface fairness,
		// no blanket utun/bridge disable) while excluding fake-IP utun7!
		wantNames := []string{"en0", "en1", "utun2", "bridge100"}
		if fmt.Sprint(namesA) != fmt.Sprint(wantNames) {
			t.Fatalf("selected interfaces = %v, want %v", namesA, wantNames)
		}
	})

	t.Run("internal_ice_local_candidates_bounded_to_8_with_distinct_egress_srflx", func(t *testing.T) {
		router := newSimRouter(0)
		defer router.Close()

		// 10 local interfaces + fake STUN server that maps:
		//   en1, en2 -> egress 203.0.113.1 (duplicate egress!)
		//   en3, en4 -> egress 203.0.113.2 (distinct egress #2!)
		//   en5, en6 -> egress 203.0.113.3 (3rd distinct egress -> over <=2 cap!)
		//   en7..en10 -> excluded by 6-host cap.
		var simIfaces []*transport.Interface
		for i := 1; i <= 10; i++ {
			simIfaces = append(simIfaces, makeSimIface(i, fmt.Sprintf("en%d", i), net.FlagUp|net.FlagBroadcast, fmt.Sprintf("10.95.%d.1/24", i)))
		}
		stunIface := makeSimIface(99, "en99", net.FlagUp|net.FlagBroadcast, "198.51.100.55/24")
		stunBase := newSimEndpointNet(router, stunIface)
		stunSock, err := stunBase.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 55), Port: 0})
		if err != nil {
			t.Fatal(err)
		}
		stunPort := stunSock.LocalAddr().(*net.UDPAddr).Port
		startFakeSTUNServer(t, stunSock, 0, func(from *net.UDPAddr) (net.IP, int) {
			ip4 := from.IP.To4()
			if ip4 != nil {
				switch ip4[2] {
				case 1, 2:
					return net.IPv4(203, 0, 113, 1), from.Port
				case 3, 4:
					return net.IPv4(203, 0, 113, 2), from.Port
				default:
					return net.IPv4(203, 0, 113, 3), from.Port
				}
			}
			return from.IP, from.Port
		})

		fn := p2p.NewFilteredNet(p2p.FilteredNetConfig{
			BaseNet:  newSimEndpointNet(router, simIfaces...),
			STUNHost: "198.51.100.55",
			STUNPort: stunPort,
		})
		defer fn.CloseAll()

		stunURI, err := stun.ParseURI(fmt.Sprintf("stun:198.51.100.55:%d", stunPort))
		if err != nil {
			t.Fatal(err)
		}
		agent, err := ice.NewAgentWithOptions(
			ice.WithUrls([]*stun.URI{stunURI}),
			ice.WithMulticastDNSMode(ice.MulticastDNSModeDisabled),
			ice.WithNetworkTypes([]ice.NetworkType{ice.NetworkTypeUDP4}),
			ice.WithCandidateTypes([]ice.CandidateType{ice.CandidateTypeHost, ice.CandidateTypeServerReflexive}),
			ice.WithNet(fn),
			ice.WithInterfaceFilter(func(string) bool { return true }),
			ice.WithIPFilter(func(net.IP) bool { return true }),
			ice.WithRevealRelatedAddresses(),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer agent.Close()

		done := make(chan struct{})
		_ = agent.OnCandidate(func(c ice.Candidate) {
			if c == nil {
				close(done)
			}
		})
		if err := agent.GatherCandidates(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("gather timed out")
		}

		locals, err := agent.GetLocalCandidates()
		if err != nil {
			t.Fatal(err)
		}
		hostCount := 0
		srflxCount := 0
		egressSet := map[string]bool{}
		for _, c := range locals {
			switch c.Type() {
			case ice.CandidateTypeHost:
				hostCount++
			case ice.CandidateTypeServerReflexive:
				srflxCount++
				egressSet[c.Address()] = true
			}
		}
		t.Logf("internal ICE local candidates: total=%d host=%d srflx=%d distinctEgress=%d", len(locals), hostCount, srflxCount, len(egressSet))
		if len(locals) > lend.MaxCandidatesPerSide {
			t.Fatalf("internal ICE local candidates = %d, exceeds cap %d", len(locals), lend.MaxCandidatesPerSide)
		}
		if hostCount != 6 {
			t.Fatalf("hostCount = %d, want 6", hostCount)
		}
		if srflxCount != 2 || len(egressSet) != 2 {
			t.Fatalf("srflxCount=%d distinctEgress=%d, want 2 distinct-egress srflx candidates", srflxCount, len(egressSet))
		}
	})
}
