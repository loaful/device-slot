package tunnel_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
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
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestClassifyUnderlayEvidence(t *testing.T) {
	cases := []struct {
		name string
		snap tunnel.UnderlaySnapshot
		want tunnel.PathKind
	}{
		{
			name: "direct_with_home_derp_still_populated",
			snap: tunnel.UnderlaySnapshot{
				CurAddr:  "192.0.2.10:41641",
				HomeDERP: "sin",
				Active:   true,
			},
			want: tunnel.PathDirect,
		},
		{
			name: "peer_relay_not_direct_even_with_cur_addr",
			snap: tunnel.UnderlaySnapshot{
				CurAddr:   "192.0.2.10:41641",
				PeerRelay: "198.51.100.1:40000:vni:1",
				HomeDERP:  "sin",
				Active:    true,
			},
			want: tunnel.PathTailscaleRelay,
		},
		{
			name: "derp_relay_only",
			snap: tunnel.UnderlaySnapshot{
				CurAddr:  "",
				HomeDERP: "sin",
				Active:   true,
			},
			want: tunnel.PathTailscaleRelay,
		},
		{
			name: "unknown_empty",
			snap: tunnel.UnderlaySnapshot{},
			want: tunnel.PathUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tunnel.ClassifyUnderlay(tc.snap); got != tc.want {
				t.Fatalf("ClassifyUnderlay(%+v) = %q, want %q", tc.snap, got, tc.want)
			}
			if gotDirect := tc.snap.IsDirect(); gotDirect != (tc.want == tunnel.PathDirect) {
				t.Fatalf("IsDirect() = %v, want %v", gotDirect, tc.want == tunnel.PathDirect)
			}
		})
	}
}

func TestPathObserverSwitchesAndIntervals(t *testing.T) {
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	obs := tunnel.NewPathObserver(&tunnel.UnderlaySnapshot{
		CurAddr:    "10.0.0.1:41641",
		HomeDERP:   "sin",
		Active:     true,
		ObservedAt: t0,
	}, nil, 250*time.Millisecond, func() time.Time { return t0 })

	// Same path kind across gap -> unknown_between_samples.
	obs.Record(tunnel.UnderlaySnapshot{
		CurAddr:    "10.0.0.1:41641",
		HomeDERP:   "sin",
		Active:     true,
		ObservedAt: t0.Add(250 * time.Millisecond),
	})
	// Switch to DERP -> observed switch + mixed interval.
	obs.Record(tunnel.UnderlaySnapshot{
		CurAddr:    "",
		HomeDERP:   "sin",
		Active:     true,
		ObservedAt: t0.Add(500 * time.Millisecond),
	})
	// Switch back to direct on new UDP endpoint -> observed switch + mixed interval.
	obs.Record(tunnel.UnderlaySnapshot{
		CurAddr:    "10.0.0.2:51820",
		HomeDERP:   "sin",
		Active:     true,
		ObservedAt: t0.Add(750 * time.Millisecond),
	})

	rep := &tunnel.TransportReport{
		Requested:  tunnel.TransportAuto,
		Selected:   tunnel.TransportP2P,
		UDPSockets: []string{"udp4:*:41641"},
	}
	obs.ApplyToReport(rep)

	if rep.SampleCount != 4 {
		t.Fatalf("SampleCount = %d, want 4", rep.SampleCount)
	}
	if rep.UnknownIntervals != 1 {
		t.Fatalf("UnknownIntervals = %d, want 1", rep.UnknownIntervals)
	}
	if rep.MixedIntervals != 2 {
		t.Fatalf("MixedIntervals = %d, want 2", rep.MixedIntervals)
	}
	if len(rep.ObservedSwitches) != 2 {
		t.Fatalf("ObservedSwitches len = %d, want 2: %+v", len(rep.ObservedSwitches), rep.ObservedSwitches)
	}
	if rep.ObservedSwitches[0].From != tunnel.PathDirect || rep.ObservedSwitches[0].To != tunnel.PathTailscaleRelay {
		t.Fatalf("switch[0] = %+v, want direct -> tailscale_relay", rep.ObservedSwitches[0])
	}
	if rep.ObservedSwitches[1].From != tunnel.PathTailscaleRelay || rep.ObservedSwitches[1].To != tunnel.PathDirect || rep.ObservedSwitches[1].CurAddr != "10.0.0.2:51820" {
		t.Fatalf("switch[1] = %+v, want tailscale_relay -> direct (10.0.0.2:51820)", rep.ObservedSwitches[1])
	}

	meta := rep.ToEnvelopeMeta()
	if meta == nil || meta.Underlay == nil || !meta.Underlay.Direct || meta.Underlay.Path != "direct" {
		t.Fatalf("unexpected TransportMeta: %+v", meta)
	}
	if meta.UnknownIntervals != 1 || meta.MixedIntervals != 2 || len(meta.ObservedSwitches) != 2 {
		t.Fatalf("TransportMeta did not carry switches/intervals: %+v", meta)
	}
	// Verify JSON serialization inside envelope.Meta.
	em := envelope.MetaFor("exec", t0, true)
	em.Transport = meta
	raw, err := json.Marshal(em)
	if err != nil {
		t.Fatalf("marshal envelope.Meta: %v", err)
	}
	var decoded envelope.Meta
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal envelope.Meta: %v", err)
	}
	if decoded.Transport == nil || decoded.Transport.Selected != "p2p" || decoded.Transport.Underlay == nil || decoded.Transport.Underlay.CurAddr != "10.0.0.2:51820" {
		t.Fatalf("round-trip envelope.Meta.Transport mismatch: %+v", decoded.Transport)
	}
}

type fakeDirectDialer struct {
	mu          sync.Mutex
	ensureSnap  tunnel.UnderlaySnapshot
	ensureErr   error
	probeSnaps  []tunnel.UnderlaySnapshot
	probeIdx    int
	dialFn      func(ctx context.Context, targetAddr string) (net.Conn, error)
	udpSockets  []string
	dialCalls   atomic.Int32
	ensureCalls atomic.Int32
}

func (f *fakeDirectDialer) EnsureDirectUnderlay(ctx context.Context, targetAddr, hostNodeKey string, bound time.Duration) (tunnel.UnderlaySnapshot, error) {
	f.ensureCalls.Add(1)
	if f.ensureErr != nil {
		return f.ensureSnap, f.ensureErr
	}
	return f.ensureSnap, nil
}

func (f *fakeDirectDialer) DialDirect(ctx context.Context, targetAddr string) (net.Conn, error) {
	f.dialCalls.Add(1)
	if f.dialFn == nil {
		return nil, envelope.New(envelope.CodeBrokerUnreachable, "fake direct dial disabled")
	}
	return f.dialFn(ctx, targetAddr)
}

func (f *fakeDirectDialer) ProbeUnderlay(ctx context.Context, hostNodeKey string) (tunnel.UnderlaySnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.probeSnaps) == 0 {
		return f.ensureSnap, nil
	}
	idx := f.probeIdx
	if idx >= len(f.probeSnaps) {
		idx = len(f.probeSnaps) - 1
	} else {
		f.probeIdx++
	}
	return f.probeSnaps[idx], nil
}

func (f *fakeDirectDialer) UDPSockets() []string {
	return append([]string(nil), f.udpSockets...)
}

func newDirectTestTicket(
	t *testing.T,
	now time.Time,
	diskless bool,
	directAddr, directNodeKey string,
) (*tunnel.Ticket, ed25519.PrivateKey, ed25519.PublicKey, ed25519.PrivateKey, *tunnel.CallerAuth, tunnel.HostAuth) {
	t.Helper()
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEphPriv, err := tunnel.GenerateX25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	var (
		callerPriv ed25519.PrivateKey
		callerPub  []byte
		auth       tunnel.CallerAuth
	)
	auth.ExpectedHostPub = hostPub
	if diskless {
		xPriv, err := tunnel.GenerateX25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		callerPub = xPriv.PublicKey().Bytes()
		auth.DisklessX25519Priv = xPriv
	} else {
		var pub ed25519.PublicKey
		pub, callerPriv, err = tunnel.GenerateEd25519Keypair()
		if err != nil {
			t.Fatal(err)
		}
		callerPub = pub
		auth.Ed25519Priv = callerPriv
	}
	tk := &tunnel.Ticket{
		Version:       tunnel.TicketVersion,
		LeaseID:       "sl-direct-01",
		HostID:        "host-1",
		Slot:          "SER1",
		Serial:        "SER1",
		Fence:         1,
		Principal:     "alice",
		Diskless:      diskless,
		CallerLabel:   "alice",
		Executor:      "ci-box",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull, AllowForward: true, AllowReverse: true},
		HostEphPubKey: hostEphPriv.PublicKey().Bytes(),
		CallerPubKey:  callerPub,
		GrantDigest:   []byte("grant-digest-32-bytes-0000000000"),
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
		TransportID:   1,
		DirectAddr:    directAddr,
		DirectNodeKey: directNodeKey,
	}
	if diskless {
		tk.Principal = ""
		tk.CallerLabel = tunnel.UnverifiedDisklessLabel
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	hostAuth := tunnel.HostAuth{
		Ticket:      tk,
		HostPriv:    hostPriv,
		HostEphPriv: hostEphPriv,
		CheckFence: func(lid string, f uint64) error {
			if lid != tk.LeaseID || f != tk.Fence {
				return envelope.New(envelope.CodeFenceMismatch, "fence mismatch")
			}
			return nil
		},
	}
	return tk, hostPriv, hostPub, callerPriv, &auth, hostAuth
}

func TestDialAutoTransportP2PFailsExplicitly(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, _ := newDirectTestTicket(t, now, false, "100.64.0.10:7631", "nodekey:host")

	var relayDialed atomic.Bool
	relayDialer := func(ctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		relayDialed.Store(true)
		return nil, envelope.New(envelope.CodeInternal, "relay must not be dialed in p2p mode")
	}

	for _, tc := range []struct {
		name       string
		snap       tunnel.UnderlaySnapshot
		wantReason string
	}{
		{
			name:       "discovery_timeout_unknown",
			snap:       tunnel.UnderlaySnapshot{ObservedAt: now},
			wantReason: "direct_discovery_timeout",
		},
		{
			name:       "derp_relay_rejected",
			snap:       tunnel.UnderlaySnapshot{HomeDERP: "sin", Active: true, ObservedAt: now},
			wantReason: "tailscale_relayed_path_rejected",
		},
		{
			name:       "peer_relay_rejected",
			snap:       tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", PeerRelay: "198.51.100.2:40000:vni:1", HomeDERP: "sin", ObservedAt: now},
			wantReason: "tailscale_relayed_path_rejected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relayDialed.Store(false)
			fd := &fakeDirectDialer{ensureSnap: tc.snap}
			_, _, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
				Mode:           tunnel.TransportP2P,
				Direct:         fd,
				Relay:          tunnel.MuxConfig{DialData: relayDialer, Now: func() time.Time { return now }},
				DiscoveryBound: 150 * time.Millisecond,
				Now:            func() time.Time { return now },
			})
			if err == nil {
				t.Fatalf("expected p2p failure for %s", tc.name)
			}
			ae := envelope.As(err)
			if ae.Code != envelope.CodeBrokerUnreachable {
				t.Fatalf("expected CodeBrokerUnreachable, got %s (%v)", ae.Code, err)
			}
			details, _ := ae.Details.(map[string]any)
			if gotReason, _ := details["reason"].(string); gotReason != tc.wantReason {
				t.Fatalf("details.reason = %q, want %q (details=%v)", gotReason, tc.wantReason, ae.Details)
			}
			if relayDialed.Load() {
				t.Fatalf("p2p mode must never dial the relay")
			}
			if fd.dialCalls.Load() != 0 {
				t.Fatalf("p2p mode must not dial overlay when underlay is not confirmed direct")
			}
		})
	}
}

func TestDialAutoTransportFallsBackToGoal04RelayNeverTailscaleRelay(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, false, "100.64.0.10:7631", "nodekey:host")

	for _, tc := range []struct {
		name               string
		ensureSnap         tunnel.UnderlaySnapshot
		postHandshakeSnap  *tunnel.UnderlaySnapshot
		wantFallbackReason string
	}{
		{
			name:               "derp_rejected_falls_back_to_goal04_relay",
			ensureSnap:         tunnel.UnderlaySnapshot{HomeDERP: "sin", Active: true, ObservedAt: now},
			wantFallbackReason: "tailscale_relayed_path_rejected",
		},
		{
			name:               "peer_relay_rejected_falls_back_to_goal04_relay",
			ensureSnap:         tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", PeerRelay: "198.51.100.2:40000:vni:1", HomeDERP: "sin", ObservedAt: now},
			wantFallbackReason: "tailscale_relayed_path_rejected",
		},
		{
			name:               "post_handshake_downgrade_to_derp_rejected_falls_back_to_goal04_relay",
			ensureSnap:         tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: now},
			postHandshakeSnap:  &tunnel.UnderlaySnapshot{CurAddr: "", HomeDERP: "sin", Active: true, ObservedAt: now.Add(50 * time.Millisecond)},
			wantFallbackReason: "tailscale_relayed_path_rejected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			// Real Goal 04 wss relay broker for fallback verification.
			bs, err := broker.NewServer(broker.Config{
				BrokerID:          "brk-direct-test",
				PathPrefix:        "/slot",
				StateDir:          shortTmpDir(t, "ds-tun-brk-"),
				RequireCallerAuth: false,
			})
			if err != nil {
				t.Fatal(err)
			}
			httpSrv := httptest.NewServer(bs.Handler())
			defer func() {
				_ = bs.Close(context.Background())
				httpSrv.Close()
			}()
			brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"
			relayDialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
			if err != nil {
				t.Fatal(err)
			}

			// Start host relay dialer waiting for fallback.
			hostErrCh := make(chan error, 1)
			hostTrCh := make(chan tunnel.StreamTransport, 1)
			go func() {
				htr, err := tunnel.DialHostTransport(ctx, hostAuth, tunnel.MuxConfig{
					Mode:     tunnel.MuxYamux,
					DialData: relayDialer,
					Now:      func() time.Time { return now },
				})
				if err != nil {
					hostErrCh <- err
					return
				}
				hostTrCh <- htr
			}()

			fd := &fakeDirectDialer{ensureSnap: tc.ensureSnap}
			if tc.postHandshakeSnap != nil {
				fd.probeSnaps = []tunnel.UnderlaySnapshot{*tc.postHandshakeSnap}
				fd.dialFn = func(_ context.Context, targetAddr string) (net.Conn, error) {
					c1, c2 := net.Pipe()
					go func() {
						adm, err := tunnel.ReadDirectAdmission(ctx, c2)
						if err != nil {
							_ = c2.Close()
							return
						}
						htr, err := tunnel.AcceptHostDirectTransport(ctx, c2, adm, hostAuth, 0)
						if err != nil {
							_ = c2.Close()
							return
						}
						<-htr.Done()
						_ = htr.Close()
					}()
					return c1, nil
				}
			}

			tr, rep, obs, err := tunnel.DialAutoTransport(ctx, tk, *callerAuth, tunnel.AutoTransportConfig{
				Mode:           tunnel.TransportAuto,
				Direct:         fd,
				Relay:          tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: relayDialer, Now: func() time.Time { return now }},
				DiscoveryBound: 200 * time.Millisecond,
				Now:            func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("auto transport fallback failed: %v", err)
			}
			defer tr.Close()
			if obs != nil {
				t.Fatalf("expected nil PathObserver after falling back to relay")
			}
			if rep.Selected != tunnel.TransportRelay {
				t.Fatalf("rep.Selected = %q, want relay", rep.Selected)
			}
			if rep.FallbackReason != tc.wantFallbackReason {
				t.Fatalf("rep.FallbackReason = %q, want %q", rep.FallbackReason, tc.wantFallbackReason)
			}
			// S3: On WSS fallback, Selected underlay is "relay" while rejected
			// direct probe is cleanly separated under RejectedDirectUnderlay.
			meta := rep.ToEnvelopeMeta()
			if meta.Selected != "relay" || meta.Underlay == nil || meta.Underlay.Path != "relay" || meta.Underlay.Direct {
				t.Fatalf("fallback meta.Underlay must describe selected WSS relay: %+v", meta)
			}
			if meta.RejectedDirectUnderlay == nil || meta.RejectedDirectUnderlay.Path != "tailscale_relay" {
				t.Fatalf("fallback meta.RejectedDirectUnderlay must carry rejected direct probe: %+v", meta)
			}
			select {
			case htr := <-hostTrCh:
				defer htr.Close()
			case herr := <-hostErrCh:
				t.Fatalf("host relay accept failed: %v", herr)
			case <-ctx.Done():
				t.Fatal("timed out waiting for host relay transport")
			}
		})
	}
}

func TestDialAutoTransportDisklessConfinedToRelay(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, true, "100.64.0.10:7631", "nodekey:host")

	fd := &fakeDirectDialer{
		ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: now},
	}

	// 1. p2p fails closed with capability_unsupported when diskless direct is not allowed.
	_, _, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:                tunnel.TransportP2P,
		Direct:              fd,
		AllowDisklessDirect: false,
		Now:                 func() time.Time { return now },
	})
	if err == nil || envelope.As(err).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("expected capability_unsupported for diskless p2p without ephemeral direct, got %v", err)
	}
	if fd.ensureCalls.Load() != 0 {
		t.Fatalf("diskless caller confined to relay must not even probe direct underlay")
	}

	// 2. auto confines diskless caller directly to Goal 04 wss relay.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-diskless-test",
		PathPrefix:        "/slot",
		StateDir:          shortTmpDir(t, "ds-tun-dl-"),
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	defer func() {
		_ = bs.Close(context.Background())
		httpSrv.Close()
	}()
	brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"
	relayDialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		htr, herr := tunnel.DialHostTransport(ctx, hostAuth, tunnel.MuxConfig{
			Mode:     tunnel.MuxYamux,
			DialData: relayDialer,
			Now:      func() time.Time { return now },
		})
		if herr == nil {
			<-ctx.Done()
			_ = htr.Close()
		}
	}()
	tr, rep, _, err := tunnel.DialAutoTransport(ctx, tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:                tunnel.TransportAuto,
		Direct:              fd,
		Relay:               tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: relayDialer, Now: func() time.Time { return now }},
		AllowDisklessDirect: false,
		Now:                 func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("diskless auto relay fallback failed: %v", err)
	}
	defer tr.Close()
	if rep.Selected != tunnel.TransportRelay || rep.FallbackReason != "diskless_caller_confined_to_relay" {
		t.Fatalf("unexpected diskless report: %+v", rep)
	}
	if fd.ensureCalls.Load() != 0 || fd.dialCalls.Load() != 0 {
		t.Fatalf("diskless caller confined to relay touched direct dialer")
	}
}

func TestDirectPathNeverReplaysInstallAfterDrop(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, false, "100.64.0.10:7631", "nodekey:host")

	var installCalls atomic.Int32
	midUploadReached := make(chan struct{})
	dropPipe := make(chan struct{})

	// Fake upstream ADB server handling host:transport-id + abb_exec:package install.
	upstreamLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamLn.Close()
	go func() {
		for {
			c, err := upstreamLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				// Read host:tport:serial:<serial>
				if _, err := adbproto.ReadMessage(conn); err != nil {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 1)
				svc, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				if strings.HasPrefix(svc, "abb_exec:package\x00install") {
					if installCalls.Add(1) == 1 {
						// Read initial chunk to prove upload is mid-flight, then signal drop.
						buf := make([]byte, 4096)
						if _, rerr := io.ReadFull(conn, buf); rerr == nil {
							close(midUploadReached)
							<-dropPipe
						}
					}
				}
			}(c)
		}
	}()

	bridge, err := adbbridge.New(adbbridge.Config{
		Meta: adbbridge.LeaseMeta{
			LeaseID:     tk.LeaseID,
			Slot:        tk.Slot,
			Serial:      tk.Serial,
			Fence:       tk.Fence,
			Profile:     adbproto.ProfileFull,
			ExpiresAt:   now.Add(5 * time.Minute),
			TransportID: 1,
		},
		Policy: adbproto.FullPolicy(),
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", upstreamLn.Addr().String())
		},
		RevSocketRoot:      t.TempDir(),
		Now:                func() time.Time { return now },
		DisableExpiryTimer: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	hostCtx, hostCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer hostCancel()
	var (
		directServerConn net.Conn
		connMu           sync.Mutex
		hostSess         *tunnel.HostSession
	)
	fd := &fakeDirectDialer{
		ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", HomeDERP: "sin", Active: true, ObservedAt: now},
		udpSockets: []string{"udp4:*:41641"},
		dialFn: func(dialCtx context.Context, targetAddr string) (net.Conn, error) {
			c1, c2 := net.Pipe()
			connMu.Lock()
			directServerConn = c2
			connMu.Unlock()
			go func() {
				adm, err := tunnel.ReadDirectAdmission(hostCtx, c2)
				if err != nil {
					_ = c2.Close()
					return
				}
				htr, err := tunnel.AcceptHostDirectTransport(hostCtx, c2, adm, hostAuth, 0)
				if err != nil {
					_ = c2.Close()
					return
				}
				hs := tunnel.ServeHostSession(bridge, htr)
				connMu.Lock()
				hostSess = hs
				connMu.Unlock()
			}()
			return c1, nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tr, rep, obs, err := tunnel.DialAutoTransport(ctx, tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportAuto,
		Direct:         fd,
		DiscoveryBound: 500 * time.Millisecond,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("DialAutoTransport direct failed: %v", err)
	}
	sess := tunnel.NewRemoteSessionWithTransport(tk, tr, rep, obs)
	defer func() {
		_ = sess.Close()
		connMu.Lock()
		hs := hostSess
		connMu.Unlock()
		if hs != nil {
			_ = hs.Close()
		}
	}()

	// Open abb_exec install stream and write a large payload; sever path mid-upload.
	stream, err := sess.OpenService(ctx, "abb_exec:package\x00install\x00-S\x001048576")
	if err != nil {
		t.Fatalf("OpenService install: %v", err)
	}
	payload := bytes.Repeat([]byte("A"), 256*1024)
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := stream.Write(payload)
		if werr == nil {
			// Wait for read failure after mid-upload path drop.
			_, werr = io.ReadAll(stream)
		}
		writeErrCh <- werr
	}()

	select {
	case <-midUploadReached:
	case <-time.After(3 * time.Second):
		t.Fatal("install upload never reached upstream")
	}

	// Cut the direct path mid-upload!
	connMu.Lock()
	if directServerConn != nil {
		_ = directServerConn.Close()
	}
	connMu.Unlock()
	close(dropPipe)

	select {
	case werr := <-writeErrCh:
		if werr == nil {
			t.Fatal("expected mid-upload install error after path drop, got nil")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("install stream did not fail promptly after direct path drop")
	}
	_ = stream.Close()

	// Verify install was NEVER replayed and session does not silently reconnect.
	if got := installCalls.Load(); got != 1 {
		t.Fatalf("installCalls = %d, want 1 (must never replay after lost path)", got)
	}
	if _, err := sess.OpenService(ctx, "abb_exec:package\x00install\x00-S\x001024"); err == nil {
		t.Fatal("expected subsequent OpenService on dropped direct session to fail")
	}
	if got := installCalls.Load(); got != 1 {
		t.Fatalf("installCalls after failed retry = %d, want 1", got)
	}
}

func TestPathObserverEnforcesNonDirectCallback(t *testing.T) {
	t0 := time.Now().UTC()
	obs := tunnel.NewPathObserver(&tunnel.UnderlaySnapshot{
		CurAddr: "10.0.0.1:41641", HomeDERP: "sin", Active: true, ObservedAt: t0,
	}, nil, 100*time.Millisecond, func() time.Time { return t0 })

	var tripped atomic.Bool
	obs.SetOnNonDirect(func(s tunnel.UnderlaySnapshot) {
		tripped.Store(true)
	})
	obs.Record(tunnel.UnderlaySnapshot{
		CurAddr: "", HomeDERP: "sin", Active: true, ObservedAt: t0.Add(100 * time.Millisecond),
	})
	if !tripped.Load() {
		t.Fatal("expected PathObserver onNonDirect callback to fire on tailscale_relay sample")
	}
	rep := &tunnel.TransportReport{Requested: tunnel.TransportAuto, Selected: tunnel.TransportP2P}
	obs.ApplyToReport(rep)
	if !strings.Contains(rep.DirectPolicyBlocked, "tailscale_relay") {
		t.Fatalf("expected DirectPolicyBlocked to record tailscale_relay, got %q", rep.DirectPolicyBlocked)
	}
}

func TestReadDirectAdmissionCancelDoesNotPoisonConn(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancelRead()
	}()
	start := time.Now()
	_, rerr := tunnel.ReadDirectAdmission(readCtx, c1)
	elapsed := time.Since(start)
	if rerr == nil {
		t.Fatal("expected ReadDirectAdmission to fail on cancellation")
	}
	if elapsed > time.Second {
		t.Fatalf("ReadDirectAdmission cancellation took too long: %s", elapsed)
	}

	// Subsequent admission frame on the SAME net.Conn MUST succeed (no poisoned deadline).
	want := tunnel.DirectAdmissionHeader{Version: 1, LeaseID: "lease-1", Fence: 7, Channel: "mux-0", StreamID: 0}
	errCh := make(chan error, 1)
	go func() {
		errCh <- tunnel.WriteDirectAdmission(context.Background(), c2, want)
	}()
	got, err := tunnel.ReadDirectAdmission(context.Background(), c1)
	if err != nil {
		t.Fatalf("ReadDirectAdmission after cancel failed (possible poisoned deadline): %v", err)
	}
	if werr := <-errCh; werr != nil {
		t.Fatalf("WriteDirectAdmission: %v", werr)
	}
	if got.LeaseID != want.LeaseID || got.Fence != want.Fence || got.Channel != want.Channel || got.StreamID != want.StreamID {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	_ = errors.New("")
}

// TestTicketCanonicalGoal04WireCompatibility proves Goal 05 preserves exact
// Goal 04 v1 canonical signing bytes for relay-only tickets (empty DirectAddr
// and DirectNodeKey), while cryptographically binding direct fields when set.
func TestTicketCanonicalGoal04WireCompatibility(t *testing.T) {
	now := time.Now().UTC()
	hostPub, hostPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	hostEph, _ := tunnel.GenerateX25519Keypair()
	callerPub, _, _ := tunnel.GenerateEd25519Keypair()

	tk := &tunnel.Ticket{
		Version:       tunnel.TicketVersion,
		LeaseID:       "sl-compat-1",
		HostID:        "host-g04",
		Slot:          "SER1",
		Serial:        "SER1",
		Fence:         7,
		Principal:     "alice",
		CallerLabel:   "alice",
		Executor:      "ci-box",
		TrustMode:     "isolated_network",
		Capabilities:  tunnel.Capabilities{Profile: adbproto.ProfileFull, AllowForward: true},
		HostEphPubKey: hostEph.PublicKey().Bytes(),
		CallerPubKey:  callerPub,
		GrantDigest:   bytes.Repeat([]byte{0x42}, 32),
		IssuedAtUnix:  now.Unix(),
		ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
		TransportID:   1,
		DeviceProps:   map[string]string{"model": "Pixel"},
	}

	// Build exact Goal 04 v1 canonical bytes independently and sign with hostPriv.
	appendStr := func(b []byte, s string) []byte {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(s)))
		b = append(b, l[:]...)
		return append(b, s...)
	}
	appendBytes := func(b, p []byte) []byte {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(p)))
		b = append(b, l[:]...)
		return append(b, p...)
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
	var g04 []byte
	g04 = append(g04, "device-slot-ticket-v1\x00"...)
	g04 = appendU32(g04, uint32(tk.Version))
	g04 = appendStr(g04, tk.LeaseID)
	g04 = appendStr(g04, tk.HostID)
	g04 = appendStr(g04, tk.Slot)
	g04 = appendStr(g04, tk.Serial)
	g04 = appendU64(g04, tk.Fence)
	g04 = appendStr(g04, tk.Principal)
	g04 = appendBool(g04, tk.Diskless)
	g04 = appendStr(g04, tk.CallerLabel)
	g04 = appendStr(g04, tk.Executor)
	g04 = appendStr(g04, tk.TrustMode)
	g04 = appendStr(g04, string(tk.Capabilities.Profile))
	g04 = appendBool(g04, tk.Capabilities.AllowForward)
	g04 = appendBool(g04, tk.Capabilities.AllowReverse)
	g04 = appendBool(g04, tk.Capabilities.AllowChromeDevTools)
	g04 = appendBool(g04, tk.Capabilities.DenyDevTools)
	g04 = appendBool(g04, tk.Capabilities.NonRenewable)
	g04 = appendU32(g04, 0) // enrolled packages
	g04 = appendBytes(g04, hostPub)
	g04 = appendBytes(g04, tk.HostEphPubKey)
	g04 = appendBytes(g04, tk.CallerPubKey)
	g04 = appendBytes(g04, tk.GrantDigest)
	g04 = appendU64(g04, uint64(tk.IssuedAtUnix))
	g04 = appendU64(g04, uint64(tk.ExpiresAtUnix))
	g04 = appendU64(g04, tk.TransportID)
	keys := []string{"model"}
	sort.Strings(keys)
	g04 = appendU32(g04, uint32(len(keys)))
	for _, k := range keys {
		g04 = appendStr(g04, k)
		g04 = appendStr(g04, tk.DeviceProps[k])
	}

	tk.HostPubKey = hostPub
	tk.HostSignature = ed25519.Sign(hostPriv, g04)
	if err := tunnel.VerifyTicket(tk, hostPub, now); err != nil {
		t.Fatalf("Goal 04 v1 relay ticket signature failed Goal 05 VerifyTicket: %v", err)
	}

	// Tampering DirectAddr onto a relay ticket MUST fail verification.
	tk.DirectAddr = "100.64.0.9:7631"
	if err := tunnel.VerifyTicket(tk, hostPub, now); err == nil {
		t.Fatal("expected tampering DirectAddr onto signed relay ticket to fail verification")
	}
	if err := tunnel.SignTicket(tk, hostPriv); err != nil {
		t.Fatal(err)
	}
	if err := tunnel.VerifyTicket(tk, hostPub, now); err != nil {
		t.Fatalf("signed direct ticket failed verification: %v", err)
	}
}

func setupGoal04RelayDialer(t *testing.T, hostAuth tunnel.HostAuth, now time.Time) tunnel.DataChannelDialer {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-direct-rework",
		PathPrefix:        "/slot",
		StateDir:          shortTmpDir(t, "ds-tun-rwrk-"),
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		cancel()
		_ = bs.Close(context.Background())
		httpSrv.Close()
	})
	brokerURL := strings.Replace(httpSrv.URL, "http://", "ws://", 1) + "/slot"
	relayDialer, err := tunnel.NewBrokerDataDialer(brokerURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		htr, err := tunnel.DialHostTransport(ctx, hostAuth, tunnel.MuxConfig{
			Mode:     tunnel.MuxYamux,
			DialData: relayDialer,
			Now:      func() time.Time { return now },
		})
		if err == nil && htr != nil {
			<-ctx.Done()
			_ = htr.Close()
		}
	}()
	return relayDialer
}

// TestDialAutoTransportMidHandshakeIOLossFallsBackToWSS proves S2:
// if UDP/overlay breaks AFTER DirectAdmissionHeader + wsClientHello and BEFORE
// wsServerHello (EOF / reset / timeout), TransportAuto treats it as transport
// loss, invokes PrepareRelay, and falls back to Goal 04 WSS relay. Conversely,
// an authentic policy/signature/malformed-frame failure still fails closed
// without invoking PrepareRelay.
func TestDialAutoTransportMidHandshakeIOLossFallsBackToWSS(t *testing.T) {
	t.Run("mid_handshake_eof_falls_back_to_wss", func(t *testing.T) {
		now := time.Now().UTC()
		tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, false, "100.64.0.9:7631", "nodekey:host")
		relayDialer := setupGoal04RelayDialer(t, hostAuth, now)

		prepareCalled := atomic.Bool{}
		direct := &fakeDirectDialer{
			ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", Active: true, ObservedAt: now},
			dialFn: func(context.Context, string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					_, _ = tunnel.ReadDirectAdmission(context.Background(), c2)
					var hdr [4]byte
					if _, err := io.ReadFull(c2, hdr[:]); err == nil {
						sz := binary.BigEndian.Uint32(hdr[:])
						_, _ = io.CopyN(io.Discard, c2, int64(sz))
					}
					// Simulate sudden UDP path death before server hello.
				}()
				return c1, nil
			},
		}

		tr, rep, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
			Mode:   tunnel.TransportAuto,
			Direct: direct,
			Relay:  tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: relayDialer, Now: func() time.Time { return now }},
			PrepareRelay: func(context.Context) error {
				prepareCalled.Store(true)
				return nil
			},
			Now: func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("expected clean WSS fallback on mid-handshake EOF, got err=%v rep=%+v", err, rep)
		}
		defer tr.Close()
		if !prepareCalled.Load() {
			t.Fatal("expected PrepareRelay to be invoked on mid-handshake I/O loss")
		}
		if rep.Selected != tunnel.TransportRelay || rep.FallbackReason != "direct_handshake_failed" {
			t.Fatalf("unexpected fallback report: %+v", rep)
		}
	})

	t.Run("mid_handshake_malformed_server_hello_fails_closed", func(t *testing.T) {
		now := time.Now().UTC()
		tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, false, "100.64.0.9:7631", "nodekey:host")
		relayDialer := setupGoal04RelayDialer(t, hostAuth, now)

		prepareCalled := atomic.Bool{}
		direct := &fakeDirectDialer{
			ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "192.0.2.1:41641", Active: true, ObservedAt: now},
			dialFn: func(context.Context, string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				go func() {
					defer c2.Close()
					_, _ = tunnel.ReadDirectAdmission(context.Background(), c2)
					var hdr [4]byte
					if _, err := io.ReadFull(c2, hdr[:]); err == nil {
						sz := binary.BigEndian.Uint32(hdr[:])
						_, _ = io.CopyN(io.Discard, c2, int64(sz))
					}
					bad := []byte(`{"v":1,"lease_id":"wrong"}`)
					var outHdr [4]byte
					binary.BigEndian.PutUint32(outHdr[:], uint32(len(bad)))
					_, _ = c2.Write(outHdr[:])
					_, _ = c2.Write(bad)
				}()
				return c1, nil
			},
		}

		_, _, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
			Mode:   tunnel.TransportAuto,
			Direct: direct,
			Relay:  tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: relayDialer, Now: func() time.Time { return now }},
			PrepareRelay: func(context.Context) error {
				prepareCalled.Store(true)
				return nil
			},
			Now: func() time.Time { return now },
		})
		if err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
			t.Fatalf("expected ticket_invalid on malformed server hello, got %v", err)
		}
		if prepareCalled.Load() {
			t.Fatal("PrepareRelay MUST NOT be invoked on malformed/invalid handshake proof")
		}
	})
}

// TestDialAutoTransportFallbackFailurePreservesReport proves S3:
// if direct is rejected AND the subsequent WSS fallback fails, DialAutoTransport
// still returns the populated TransportReport retaining RejectedDirectUnderlay
// and FallbackReason.
func TestDialAutoTransportFallbackFailurePreservesReport(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, _ := newDirectTestTicket(t, now, false, "100.64.0.9:7631", "nodekey:host")

	direct := &fakeDirectDialer{
		ensureSnap: tunnel.UnderlaySnapshot{CurAddr: "", HomeDERP: "sin", Active: true, ObservedAt: now},
	}

	_, rep, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:   tunnel.TransportAuto,
		Direct: direct,
		PrepareRelay: func(context.Context) error {
			return envelope.New(envelope.CodeBrokerUnreachable, "simulated relay open failure")
		},
		Now: func() time.Time { return now },
	})
	if err == nil {
		t.Fatal("expected fallback failure")
	}
	if rep == nil {
		t.Fatal("expected non-nil TransportReport on WSS fallback failure")
	}
	if rep.FallbackReason != "tailscale_relayed_path_rejected" {
		t.Fatalf("FallbackReason = %q, want tailscale_relayed_path_rejected", rep.FallbackReason)
	}
	if rep.RejectedDirectUnderlay == nil || rep.RejectedDirectUnderlay.HomeDERP != "sin" {
		t.Fatalf("expected RejectedDirectUnderlay preserved on fallback failure, got %+v", rep.RejectedDirectUnderlay)
	}
}

// TestDialAutoTransportStaleDirectStatusFailedRoundTrip proves S5:
// when EnsureDirectUnderlay returns a stale direct-looking snapshot (CurAddr != "")
// paired with a timeout/verification error, p2p fails immediately without calling
// DialDirect, and auto falls back cleanly while retaining the stale snapshot as
// RejectedDirectUnderlay.
func TestDialAutoTransportStaleDirectStatusFailedRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	tk, _, _, _, callerAuth, hostAuth := newDirectTestTicket(t, now, false, "100.64.0.9:7631", "nodekey:host")
	relayDialer := setupGoal04RelayDialer(t, hostAuth, now)

	dialCalled := atomic.Bool{}
	staleSnap := tunnel.UnderlaySnapshot{CurAddr: "192.0.2.55:41641", HomeDERP: "sin", Active: true, ObservedAt: now}
	direct := &fakeDirectDialer{
		ensureSnap: staleSnap,
		ensureErr:  envelope.New(envelope.CodeBrokerUnreachable, "direct UDP underlay discovery timed out before bidirectional confirmation"),
		dialFn: func(context.Context, string) (net.Conn, error) {
			dialCalled.Store(true)
			return nil, errors.New("must not dial unverified stale direct status")
		},
	}

	if _, _, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:   tunnel.TransportP2P,
		Direct: direct,
		Now:    func() time.Time { return now },
	}); err == nil {
		t.Fatal("expected p2p to fail on unverified stale direct status")
	}
	if dialCalled.Load() {
		t.Fatal("p2p MUST NOT call DialDirect when EnsureDirectUnderlay returned an error")
	}

	tr, rep, _, err := tunnel.DialAutoTransport(context.Background(), tk, *callerAuth, tunnel.AutoTransportConfig{
		Mode:   tunnel.TransportAuto,
		Direct: direct,
		Relay:  tunnel.MuxConfig{Mode: tunnel.MuxYamux, DialData: relayDialer, Now: func() time.Time { return now }},
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("auto fallback on stale direct status failed: %v", err)
	}
	defer tr.Close()
	if dialCalled.Load() {
		t.Fatal("auto MUST NOT call DialDirect when EnsureDirectUnderlay returned an error")
	}
	if rep.Selected != tunnel.TransportRelay || rep.RejectedDirectUnderlay == nil || rep.RejectedDirectUnderlay.CurAddr != staleSnap.CurAddr {
		t.Fatalf("unexpected fallback report for stale direct status: %+v", rep)
	}
}
