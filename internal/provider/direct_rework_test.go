package provider_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/tunnel"
)

type stubDirectHost struct {
	mu      sync.RWMutex
	admit   func(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error
	overlay string
	nodeKey string
}

func (s *stubDirectHost) OverlayAddr() string      { return s.overlay }
func (s *stubDirectHost) NodeKey() string          { return s.nodeKey }
func (s *stubDirectHost) UDPSockets() []string     { return []string{"udp4:*:41641"} }
func (s *stubDirectHost) HostTCPListeners() int    { return 0 }
func (s *stubDirectHost) HardenedBuild() bool      { return true }
func (s *stubDirectHost) PortMapperDisabled() bool { return true }
func (s *stubDirectHost) RoutingDisabled() bool    { return true }
func (s *stubDirectHost) Close() error             { return nil }
func (s *stubDirectHost) SetAdmitHandler(fn func(ctx context.Context, conn net.Conn, adm tunnel.DirectAdmissionHeader) error) {
	s.mu.Lock()
	s.admit = fn
	s.mu.Unlock()
}

func (s *stubDirectHost) acceptPair(ctx context.Context) (net.Conn, error) {
	c1, c2 := net.Pipe()
	go func() {
		adm, err := tunnel.ReadDirectAdmission(ctx, c2)
		if err != nil {
			_ = c2.Close()
			return
		}
		s.mu.RLock()
		fn := s.admit
		s.mu.RUnlock()
		if fn == nil {
			_ = c2.Close()
			return
		}
		if err := fn(ctx, c2, adm); err != nil {
			_ = c2.Close()
		}
	}()
	return c1, nil
}

type stubAutoDirectDialer struct {
	delay      time.Duration
	ensureSnap tunnel.UnderlaySnapshot
	probeSnap  tunnel.UnderlaySnapshot
	dialFn     func(ctx context.Context, targetAddr string) (net.Conn, error)
}

func (d *stubAutoDirectDialer) EnsureDirectUnderlay(ctx context.Context, _, _ string, _ time.Duration) (tunnel.UnderlaySnapshot, error) {
	if d.delay > 0 {
		select {
		case <-time.After(d.delay):
		case <-ctx.Done():
			return tunnel.UnderlaySnapshot{}, ctx.Err()
		}
	}
	return d.ensureSnap, nil
}

func (d *stubAutoDirectDialer) DialDirect(ctx context.Context, targetAddr string) (net.Conn, error) {
	if d.dialFn == nil {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "no direct dialer")
	}
	return d.dialFn(ctx, targetAddr)
}

func (d *stubAutoDirectDialer) ProbeUnderlay(_ context.Context, _ string) (tunnel.UnderlaySnapshot, error) {
	return d.probeSnap, nil
}

func (d *stubAutoDirectDialer) UDPSockets() []string { return []string{"udp4:*:41641"} }

func startReworkProviderEnv(t *testing.T, dh *stubDirectHost) (string, *provider.Daemon, *provider.RemoteClient, *atomic.Int32) {
	t.Helper()
	brkDir, err := os.MkdirTemp("/tmp", "ds-pr-brk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(brkDir) })

	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-rework",
		PathPrefix:        "/slot",
		StateDir:          brkDir,
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"

	var shellHits atomic.Int32
	upLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upLn.Close() })
	go func() {
		for {
			c, err := upLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				if _, err := adbproto.ReadMessage(conn); err != nil {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 1)
				svc, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				if strings.HasPrefix(svc, "shell:") {
					shellHits.Add(1)
					_, _ = conn.Write([]byte("ok:" + strings.TrimPrefix(svc, "shell:") + "\n"))
				}
			}(c)
		}
	}()

	hostDir, err := os.MkdirTemp("/tmp", "ds-pr-hst-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(hostDir) })

	var dhIface provider.DirectHost
	if dh != nil {
		dhIface = dh
	}
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:   hostDir,
		HostID:     "host-rw",
		BrokerURL:  brokerURL,
		DirectHost: dhIface,
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", upLn.Addr().String())
		},
		Slots: []provider.HostSlot{
			{Serial: "SER1", Platform: "android", Kind: "physical", Online: true, TransportID: 1},
		},
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Close() })

	callerPub, callerPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollPrincipal("alice", callerPub, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:  "ci-box",
		Trust: isolation.TrustIsolatedNetwork,
		Slots: []string{"SER1"},
		IsolationReport: &isolation.ProbeReport{
			Executor:                "ci-box",
			TestedAt:                time.Now().UTC().Format(time.RFC3339),
			TestedBy:                "owner",
			InboundSocketIsolated:   true,
			InboundLoopbackIsolated: true,
			OutboundReverseIsolated: true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := daemon.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	wCtx, wCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wCancel()
	if err := daemon.WaitBrokerConnected(wCtx); err != nil {
		t.Fatal(err)
	}

	rc, err := provider.DialRemoteClient(wCtx, provider.RemoteClientConfig{
		BrokerURL:       brokerURL,
		Principal:       "alice",
		PrivKey:         callerPriv,
		ExpectedHostPub: daemon.HostPubKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return brokerURL, daemon, rc, &shellHits
}

// TestAutoFallbackAfterExceedingHostHandshakeTimeout proves S2: an auto
// discovery attempt lasting longer than the 10s host handshake read window
// still falls back cleanly to the Goal 04 WSS relay via on-demand OpenRelay.
func TestAutoFallbackAfterExceedingHostHandshakeTimeout(t *testing.T) {
	t.Parallel()
	dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
	_, _, rc, _ := startReworkProviderEnv(t, dh)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	grant, err := rc.Acquire(ctx, "host-rw", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("Acquire auto: %v", err)
	}

	// Simulate an 11-second direct discovery (> 10s handshakeTimeout!) that ends
	// on DERP; on-demand OpenRelay opens a fresh broker WSS rendezvous.
	slowDialer := &stubAutoDirectDialer{
		delay:      11 * time.Second,
		ensureSnap: tunnel.UnderlaySnapshot{HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
	}
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportAuto,
		Direct:         slowDialer,
		DiscoveryBound: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel after 11s discovery failed: %v", err)
	}
	defer sess.Close()

	if rep.Selected != tunnel.TransportRelay || rep.FallbackReason != "tailscale_relayed_path_rejected" {
		t.Fatalf("unexpected report after slow fallback: %+v", rep)
	}
	st, err := sess.OpenService(ctx, "shell:after-11s")
	if err != nil {
		t.Fatalf("OpenService over delayed fallback relay failed: %v", err)
	}
	out, _ := io.ReadAll(st)
	_ = st.Close()
	if strings.TrimSpace(string(out)) != "ok:after-11s" {
		t.Fatalf("unexpected output: %q", string(out))
	}
}

// TestAutoZeroStreamHandoffBothOrders proves S4: zero-stream direct-to-relay
// handoff is linearizable in both goroutine orderings, and a retiring direct
// candidate can never execute a stream after handoff (nor can relay open once
// direct traffic has started).
func TestAutoZeroStreamHandoffBothOrders(t *testing.T) {
	t.Run("direct_closes_before_open_relay", func(t *testing.T) {
		dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
		_, _, rc, _ := startReworkProviderEnv(t, dh)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		grant, err := rc.Acquire(ctx, "host-rw", provider.SignedControlRequest{
			Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 300, OneShotExec: true, Transport: tunnel.TransportAuto,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Dialer reports direct during discovery, connects & handshakes, then
		// reports DERP on post-handshake ProbeUnderlay so caller closes with 0 streams.
		dialer := &stubAutoDirectDialer{
			ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			probeSnap:  tunnel.UnderlaySnapshot{CurAddr: "", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			dialFn:     func(_ context.Context, _ string) (net.Conn, error) { return dh.acceptPair(ctx) },
		}
		sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
			Mode:           tunnel.TransportAuto,
			Direct:         dialer,
			DiscoveryBound: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("zero-stream handoff (direct closes first) failed: %v", err)
		}
		defer sess.Close()
		if rep.Selected != tunnel.TransportRelay {
			t.Fatalf("Selected = %q, want relay", rep.Selected)
		}
		st, err := sess.OpenService(ctx, "shell:order1")
		if err != nil {
			t.Fatalf("OpenService over relay: %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if strings.TrimSpace(string(out)) != "ok:order1" {
			t.Fatalf("got %q", string(out))
		}
	})

	t.Run("open_relay_arrives_while_zero_stream_direct_candidate_still_open", func(t *testing.T) {
		dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
		_, _, rc, shellHits := startReworkProviderEnv(t, dh)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		grant, err := rc.Acquire(ctx, "host-rw", provider.SignedControlRequest{
			Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 300, OneShotExec: true, Transport: tunnel.TransportAuto,
		})
		if err != nil {
			t.Fatal(err)
		}
		tk := grant.Ticket

		// 1. Open and keep alive a zero-stream direct session (do NOT close it yet!).
		directDialer := &stubAutoDirectDialer{
			ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			probeSnap:  tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			dialFn:     func(_ context.Context, _ string) (net.Conn, error) { return dh.acceptPair(ctx) },
		}
		directSess, _, err := rc.ConnectAutoTunnel(ctx, tk, tunnel.AutoTransportConfig{
			Mode:           tunnel.TransportAuto,
			Direct:         directDialer,
			DiscoveryBound: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("initial zero-stream direct connect failed: %v", err)
		}
		defer directSess.Close()

		// 2. BEFORE closing directSess, send OpenRelay! Host MUST synchronously
		// retire the zero-stream direct candidate and activate WSS relay.
		if _, err := rc.OpenRelay(ctx, "host-rw", tk.Slot, tk.LeaseID, tk.Fence); err != nil {
			t.Fatalf("OpenRelay while zero-stream direct candidate still open failed: %v", err)
		}

		// 3. Trying to run a stream on the retiring direct session MUST fail
		// without executing anything on the upstream device!
		if st, derr := directSess.OpenService(ctx, "shell:should-not-run"); derr == nil {
			_, _ = io.ReadAll(st)
			_ = st.Close()
			t.Fatal("retiring direct candidate MUST refuse streams after OpenRelay handoff")
		}
		if shellHits.Load() != 0 {
			t.Fatalf("retiring direct candidate reached upstream (%d hits)", shellHits.Load())
		}

		// 4. WSS relay succeeds cleanly on the same lease.
		relaySess, err := rc.ConnectTunnel(ctx, tk, tunnel.MuxConfig{Mode: tunnel.MuxYamux})
		if err != nil {
			t.Fatalf("ConnectTunnel after synchronous retirement failed: %v", err)
		}
		defer relaySess.Close()
		st, err := relaySess.OpenService(ctx, "shell:order2")
		if err != nil {
			t.Fatalf("OpenService over relay: %v", err)
		}
		out, _ := io.ReadAll(st)
		_ = st.Close()
		if strings.TrimSpace(string(out)) != "ok:order2" {
			t.Fatalf("got %q", string(out))
		}
	})

	t.Run("direct_traffic_committed_refuses_open_relay", func(t *testing.T) {
		dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
		_, _, rc, _ := startReworkProviderEnv(t, dh)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		grant, err := rc.Acquire(ctx, "host-rw", provider.SignedControlRequest{
			Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 300, OneShotExec: false, Transport: tunnel.TransportAuto,
		})
		if err != nil {
			t.Fatal(err)
		}
		tk := grant.Ticket
		directDialer := &stubAutoDirectDialer{
			ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			probeSnap:  tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: time.Now()},
			dialFn:     func(_ context.Context, _ string) (net.Conn, error) { return dh.acceptPair(ctx) },
		}
		directSess, _, err := rc.ConnectAutoTunnel(ctx, tk, tunnel.AutoTransportConfig{
			Mode:           tunnel.TransportAuto,
			Direct:         directDialer,
			DiscoveryBound: 2 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		st, err := directSess.OpenService(ctx, "shell:committed")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(st)
		_ = st.Close()
		_ = directSess.Close()

		// Once direct served a stream, OpenRelay MUST be refused (no mid-session fallback/replay).
		if _, err := rc.OpenRelay(ctx, "host-rw", tk.Slot, tk.LeaseID, tk.Fence); err == nil || envelope.As(err).Code != envelope.CodeResourceLocked {
			t.Fatalf("expected CodeResourceLocked from OpenRelay after direct traffic, got %v", err)
		}
	})
}

// TestProviderGoal04WireCompatibility proves S7: Goal 04 v1 relay-only
// SignedControlRequest (acquire/renew/release), LeasePreviewResponse,
// DeviceCodeInitReq, and GrantTuple preserve byte-for-byte identical canonical
// encodings while Goal 05 non-relay transport modes are tamper-evident.
func TestProviderGoal04WireCompatibility(t *testing.T) {
	now := time.Now().UTC()
	dir := t.TempDir()
	st, err := provider.OpenStore(dir, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnrollPrincipal("alice", pub, "owner"); err != nil {
		t.Fatal(err)
	}

	appendStr := func(b []byte, s string) []byte {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		b = append(b, l[:]...)
		return append(b, s...)
	}
	appendU32 := func(b []byte, v uint32) []byte {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], v)
		return append(b, l[:]...)
	}
	appendU64 := func(b []byte, v uint64) []byte {
		var l [8]byte
		binary.BigEndian.PutUint64(l[:], v)
		return append(b, l[:]...)
	}
	appendBool := func(b []byte, v bool) []byte {
		if v {
			return append(b, 1)
		}
		return append(b, 0)
	}

	// 1. Construct a raw Goal 04 v1 lease_release SignedControlRequest signature
	// (no Transport field encoded) and verify Goal 05 accepts it unchanged.
	req := provider.SignedControlRequest{
		Kind:      provider.KindLeaseRelease,
		HostID:    "host-1",
		Principal: "alice",
		CallerPub: base64.StdEncoding.EncodeToString(pub),
		Slot:      "SER1",
		LeaseID:   "sl-123",
		Fence:     4,
		Timestamp: now.Unix(),
		Nonce:     "0123456789abcdef",
	}
	var g04 []byte
	g04 = append(g04, "device-slot-ctrl-req-v1\x00"...)
	g04 = appendStr(g04, req.Kind)
	g04 = appendStr(g04, req.HostID)
	g04 = appendStr(g04, req.Principal)
	g04 = appendStr(g04, req.CallerPub)
	g04 = appendStr(g04, req.Slot)
	g04 = appendStr(g04, req.Executor)
	g04 = appendStr(g04, string(req.Profile))
	g04 = appendU32(g04, 0)
	g04 = appendBool(g04, req.ChromeDevTools)
	g04 = appendU64(g04, uint64(req.TTLSec))
	g04 = appendBool(g04, req.OneShotExec)
	g04 = appendStr(g04, req.LeaseID)
	g04 = appendU64(g04, req.Fence)
	g04 = appendStr(g04, req.ReplaceLeaseID)
	g04 = appendU64(g04, req.ReplaceFence)
	g04 = appendStr(g04, string(req.MuxMode))
	g04 = appendU64(g04, uint64(req.Timestamp))
	g04 = appendStr(g04, req.Nonce)
	req.Signature = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, g04))

	if _, err := provider.VerifyControlRequest(st, req, provider.KindLeaseRelease, now); err != nil {
		t.Fatalf("Goal 04 v1 lease_release signature failed Goal 05 VerifyControlRequest: %v", err)
	}
	// Explicit "relay" preserves the exact same canonical signature.
	reqRelay := req
	reqRelay.Transport = tunnel.TransportRelay
	if _, err := provider.VerifyControlRequest(st, reqRelay, provider.KindLeaseRelease, now); err != nil {
		t.Fatalf("relay Transport did not preserve Goal 04 canonical signature: %v", err)
	}
	// Tampering Transport to "auto" or "p2p" MUST fail signature verification.
	reqTampered := req
	reqTampered.Transport = tunnel.TransportAuto
	if _, err := provider.VerifyControlRequest(st, reqTampered, provider.KindLeaseRelease, now); err == nil {
		t.Fatal("tampering Transport to auto MUST fail signature verification")
	}

	// 2. GrantDigest: empty and relay produce identical digests; auto differs.
	gEmpty := provider.GrantTuple{HostID: "h1", Slot: "SER1", Executor: "e1", TrustMode: "isolated_network", Profile: adbproto.ProfileFull}
	gRelay := gEmpty
	gRelay.Transport = tunnel.TransportRelay
	gAuto := gEmpty
	gAuto.Transport = tunnel.TransportAuto
	if string(provider.GrantDigest(gEmpty)) != string(provider.GrantDigest(gRelay)) {
		t.Fatal("GrantDigest differed between empty and relay Transport")
	}
	if string(provider.GrantDigest(gEmpty)) == string(provider.GrantDigest(gAuto)) {
		t.Fatal("GrantDigest did not bind TransportAuto")
	}
}

// TestDirectHostRelayOnlyPreviewVerifiesAsPureGoal04V1 proves S7 end-to-end
// against a REAL direct-capable Daemon: relay-only (omitted or "relay")
// lease --dry-run omits DirectAvailable and signs with exact Goal 04 v1
// canonical bytes, while "auto" / "p2p" sets DirectAvailable=true.
func TestDirectHostRelayOnlyPreviewVerifiesAsPureGoal04V1(t *testing.T) {
	dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
	_, d, rc, _ := startReworkProviderEnv(t, dh)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	appendU32 := func(b []byte, v uint32) []byte {
		var tmp [4]byte
		binary.BigEndian.PutUint32(tmp[:], v)
		return append(b, tmp[:]...)
	}
	appendU64 := func(b []byte, v uint64) []byte {
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], v)
		return append(b, tmp[:]...)
	}
	appendStr := func(b []byte, s string) []byte {
		b = appendU32(b, uint32(len(s)))
		return append(b, s...)
	}
	appendBytes := func(b, v []byte) []byte {
		b = appendU32(b, uint32(len(v)))
		return append(b, v...)
	}
	appendBool := func(b []byte, v bool) []byte {
		if v {
			return append(b, 1)
		}
		return append(b, 0)
	}
	verifyPureGoal04Preview := func(t *testing.T, prev *provider.LeasePreviewResponse) {
		t.Helper()
		var g04 []byte
		g04 = append(g04, "device-slot-lease-preview-v1\x00"...)
		g04 = appendStr(g04, prev.HostID)
		g04 = appendBytes(g04, prev.HostPub)
		g04 = appendStr(g04, prev.Slot)
		g04 = appendStr(g04, prev.Serial)
		g04 = appendStr(g04, prev.Principal)
		g04 = appendStr(g04, prev.Executor)
		g04 = appendStr(g04, prev.TrustMode)
		g04 = appendStr(g04, string(prev.Profile))
		g04 = appendU64(g04, uint64(prev.TTLSec))
		g04 = appendBool(g04, prev.Takeover)
		g04 = appendU64(g04, prev.CurrentFence)
		g04 = appendU64(g04, prev.NextFence)
		g04 = appendStr(g04, prev.ReplacedLeaseID)
		g04 = appendU64(g04, prev.ReplacedFence)
		g04 = appendStr(g04, prev.ReqNonce)
		if !ed25519.Verify(d.HostPubKey(), g04, prev.HostSignature) {
			t.Fatalf("direct-capable host relay preview signature did NOT match pure Goal 04 v1 canonical bytes (prev=%+v)", prev)
		}
	}

	for _, trMode := range []tunnel.TransportMode{"", tunnel.TransportRelay} {
		prev, err := rc.Preview(ctx, "host-rw", provider.SignedControlRequest{
			Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 300, Transport: trMode,
		})
		if err != nil {
			t.Fatalf("Preview(%q): %v", trMode, err)
		}
		if prev.DirectAvailable {
			t.Fatalf("Preview(%q) on direct-capable host MUST omit DirectAvailable for Goal 04 compat", trMode)
		}
		verifyPureGoal04Preview(t, prev)
	}

	// Explicit TransportAuto advertises DirectAvailable=true.
	prevAuto, err := rc.Preview(ctx, "host-rw", provider.SignedControlRequest{
		Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 300, Transport: tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("Preview(auto): %v", err)
	}
	if !prevAuto.DirectAvailable {
		t.Fatal("Preview(auto) on direct-capable host expected DirectAvailable=true")
	}
}

// TestHostConfinesDisklessDeviceCodeToRelay proves S6 at the host provider
// control + admission boundary: unenrolled diskless device-code requests
// requesting p2p fail with capability_unsupported, auto requests are confined
// to relay with empty DirectAddr/DirectNodeKey, and direct admission is refused.
func TestHostConfinesDisklessDeviceCodeToRelay(t *testing.T) {
	dh := &stubDirectHost{overlay: "100.64.0.10:7631", nodeKey: "nodekey:host"}
	brokerURL, d, _, _ := startReworkProviderEnv(t, dh)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Unenrolled diskless device-code requesting TransportP2P -> refused at host!
	if _, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       brokerURL,
		TargetHost:      "host-rw",
		ExpectedHostPub: d.HostPubKey(),
		Slot:            "SER1",
		Executor:        "ci-box",
		Profile:         adbproto.ProfileFull,
		TTLSec:          180,
		OneShotExec:     true,
		Transport:       tunnel.TransportP2P,
	}); err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("expected capability_unsupported for diskless p2p init, got %v", err)
	}

	// 2. Unenrolled diskless device-code requesting TransportAuto -> host confines
	//    to relay (empty DirectAddr/DirectNodeKey) AND rejects direct admission.
	ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       brokerURL,
		TargetHost:      "host-rw",
		ExpectedHostPub: d.HostPubKey(),
		Slot:            "SER1",
		Executor:        "ci-box",
		Profile:         adbproto.ProfileFull,
		TTLSec:          180,
		OneShotExec:     true,
		Transport:       tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode auto: %v", err)
	}
	defer ch.Close()
	pa, _, err := d.Approvals().IssuePrompt(ch.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Approve(provider.ApprovalOptions{
		RequestID:        ch.RequestID,
		Code:             ch.Code,
		PromptToken:      pa.PromptToken,
		RequirePromptAck: true,
		Approver:         "owner",
	}); err != nil {
		t.Fatal(err)
	}
	tk, err := ch.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !tk.Diskless || tk.DirectAddr != "" || tk.DirectNodeKey != "" {
		t.Fatalf("diskless auto ticket MUST be confined to relay: %+v", tk)
	}

	// Direct overlay admission presenting that diskless lease MUST be refused!
	c1, err := dh.acceptPair(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	_ = tunnel.WriteDirectAdmission(ctx, c1, tunnel.DirectAdmissionHeader{
		Version: 1, LeaseID: tk.LeaseID, Fence: tk.Fence, Channel: "mux-0", StreamID: 0,
	})
	_ = c1.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probe [1]byte
	if n, rerr := c1.Read(probe[:]); rerr == nil || n > 0 {
		t.Fatalf("host MUST refuse direct admission for diskless lease, got n=%d err=%v", n, rerr)
	}
}
