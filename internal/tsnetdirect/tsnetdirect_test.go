package tsnetdirect_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tailscale.com/derp/derpserver"
	"tailscale.com/net/netns"
	"tailscale.com/net/packet"
	"tailscale.com/net/stun/stuntest"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/ipproto"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
	"tailscale.com/types/nettype"
	"tailscale.com/wgengine/filter"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/cli"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/isolation"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/tsnetdirect"
	"github.com/loaful/device-slot/internal/tunnel"
)

type derpTrafficStats struct {
	PacketsSent     int64 `json:"packets_sent"`
	PacketsReceived int64 `json:"packets_received"`
	BytesSent       int64 `json:"bytes_sent"`
	BytesReceived   int64 `json:"bytes_received"`
	RecvByKind      struct {
		Disco int64 `json:"disco"`
		Other int64 `json:"other"`
	} `json:"counter_packets_received_kind"`
}

func readDERPTrafficStats(t *testing.T, d *derpserver.Server) derpTrafficStats {
	t.Helper()
	var st derpTrafficStats
	if err := json.Unmarshal([]byte(d.ExpVar(false).String()), &st); err != nil {
		t.Fatalf("parse derpserver ExpVar: %v", err)
	}
	return st
}

// udpCutProxy sits at the real kernel UDP socket layer between callerNode and
// hostNode so tests can prove active WireGuard UDP data flows through the proxy
// and then hard-drop 100% of sendUDPBatch + DISCO UDP packets on the wire while
// keeping the local DERP server (TCP/TLS) 100% reachable.
type udpCutProxy struct {
	callerSide *net.UDPConn // Caller sends to this addr; proxy forwards to hostUDP
	hostSide   *net.UDPConn // Host sends to this addr; proxy forwards to learned callerAddr
	hostUDP    *net.UDPAddr

	callerMu   sync.Mutex
	callerAddr *net.UDPAddr

	capMu        sync.Mutex
	capturedInit []byte
	capturedData []byte
	drop         atomic.Bool
	forwarded    atomic.Uint64
	dropped      atomic.Uint64
	closed       atomic.Bool
	wg           sync.WaitGroup
}

func startUDPCutProxy(t *testing.T, hostUDPPort uint16) *udpCutProxy {
	t.Helper()
	callerSide, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	hostSide, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		_ = callerSide.Close()
		t.Fatal(err)
	}
	p := &udpCutProxy{
		callerSide: callerSide,
		hostSide:   hostSide,
		hostUDP:    &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hostUDPPort)},
	}
	p.wg.Add(2)
	go func() {
		defer p.wg.Done()
		buf := make([]byte, 65536)
		for {
			n, src, rerr := callerSide.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			p.callerMu.Lock()
			p.callerAddr = &net.UDPAddr{IP: append(net.IP(nil), src.IP...), Port: src.Port}
			p.callerMu.Unlock()
			if n >= 4 {
				msgType := binary.LittleEndian.Uint32(buf[:4]) &^ uint32(1<<31)
				p.capMu.Lock()
				if msgType == 1 && len(p.capturedInit) == 0 && n >= 148 {
					p.capturedInit = append([]byte(nil), buf[:n]...)
				} else if msgType == 4 && len(p.capturedData) == 0 && n >= 32 {
					p.capturedData = append([]byte(nil), buf[:n]...)
				}
				p.capMu.Unlock()
			}
			if p.drop.Load() {
				p.dropped.Add(1)
				continue
			}
			p.forwarded.Add(1)
			_, _ = hostSide.WriteToUDP(buf[:n], p.hostUDP)
		}
	}()
	go func() {
		defer p.wg.Done()
		buf := make([]byte, 65536)
		for {
			n, _, rerr := hostSide.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			if p.drop.Load() {
				p.dropped.Add(1)
				continue
			}
			p.callerMu.Lock()
			dst := p.callerAddr
			p.callerMu.Unlock()
			if dst == nil {
				continue
			}
			p.forwarded.Add(1)
			_, _ = callerSide.WriteToUDP(buf[:n], dst)
		}
	}()
	t.Cleanup(func() {
		if p.closed.CompareAndSwap(false, true) {
			_ = p.callerSide.Close()
			_ = p.hostSide.Close()
			p.wg.Wait()
		}
	})
	return p
}

func (p *udpCutProxy) HostEndpoint() netip.AddrPort {
	return p.callerSide.LocalAddr().(*net.UDPAddr).AddrPort()
}

func (p *udpCutProxy) CallerEndpoint() netip.AddrPort {
	return p.hostSide.LocalAddr().(*net.UDPAddr).AddrPort()
}

func (p *udpCutProxy) SetDrop(v bool)           { p.drop.Store(v) }
func (p *udpCutProxy) ForwardedPackets() uint64 { return p.forwarded.Load() }
func (p *udpCutProxy) DroppedPackets() uint64   { return p.dropped.Load() }

func (p *udpCutProxy) CapturedPackets() (initPkt, dataPkt []byte) {
	p.capMu.Lock()
	defer p.capMu.Unlock()
	return append([]byte(nil), p.capturedInit...), append([]byte(nil), p.capturedData...)
}

func startLocalTailnet(t *testing.T) (string, *testcontrol.Server, *derpserver.Server, *tailcfg.DERPMap) {
	t.Helper()
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })

	derpSrv := derpserver.New(key.NewNode(), logger.Discard)
	t.Cleanup(func() { _ = derpSrv.Close() })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handler := derpserver.AddWebSocketSupport(derpSrv, derpserver.Handler(derpSrv))
	httpsrv := httptest.NewUnstartedServer(handler)
	httpsrv.Listener.Close()
	httpsrv.Listener = ln
	httpsrv.Config.ErrorLog = logger.StdLogger(logger.Discard)
	httpsrv.Config.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler))
	httpsrv.StartTLS()
	t.Cleanup(httpsrv.Close)

	stunAddr, stunCleanup := stuntest.ServeWithPacketListener(t, nettype.Std{})
	t.Cleanup(stunCleanup)

	derpMap := &tailcfg.DERPMap{
		Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{
			1: {
				RegionID:   1,
				RegionCode: "test",
				Nodes: []*tailcfg.DERPNode{
					{
						Name:             "t1",
						RegionID:         1,
						HostName:         "127.0.0.1",
						IPv4:             "127.0.0.1",
						IPv6:             "none",
						STUNPort:         stunAddr.Port,
						DERPPort:         httpsrv.Listener.Addr().(*net.TCPAddr).Port,
						InsecureForTests: true,
						STUNTestIP:       "127.0.0.1",
					},
				},
			},
		},
	}

	control := &testcontrol.Server{
		DERPMap: derpMap,
		DNSConfig: &tailcfg.DNSConfig{
			Proxied: true,
		},
		MagicDNSDomain: "tail-scale.ts.net",
		Logf:           logger.Discard,
	}
	control.HTTPTestServer = httptest.NewUnstartedServer(control)
	control.HTTPTestServer.Start()
	t.Cleanup(control.HTTPTestServer.Close)
	return control.HTTPTestServer.URL, control, derpSrv, derpMap
}

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

type fakeUpstreamADB struct {
	addr              string
	installCalls      atomic.Int32
	totalInstallBytes atomic.Int64
	midUploadCh       chan struct{}
	releaseDrop       chan struct{}
	midOnce           sync.Once
	closeFn           func()
}

func startFakeUpstreamADB(t *testing.T, blockInstallMidUpload bool) *fakeUpstreamADB {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeUpstreamADB{
		addr:        ln.Addr().String(),
		midUploadCh: make(chan struct{}),
		releaseDrop: make(chan struct{}),
		closeFn:     func() { _ = ln.Close() },
	}
	t.Cleanup(f.closeFn)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				// Expect host:tport:serial:<serial>
				if _, err := adbproto.ReadMessage(conn); err != nil {
					return
				}
				_ = adbproto.WriteOKAYTransport(conn, 1)
				svc, err := adbproto.ReadMessage(conn)
				if err != nil {
					return
				}
				_ = adbproto.WriteOKAY(conn)
				switch {
				case strings.HasPrefix(svc, "shell:echo "):
					_, _ = conn.Write([]byte(strings.TrimPrefix(svc, "shell:echo ") + "\n"))
				case strings.HasPrefix(svc, "abb_exec:package\x00install"):
					f.installCalls.Add(1)
					if blockInstallMidUpload {
						buf := make([]byte, 4096)
						if n, rerr := io.ReadFull(conn, buf); rerr == nil {
							f.totalInstallBytes.Add(int64(n))
							f.midOnce.Do(func() { close(f.midUploadCh) })
							<-f.releaseDrop
							// Drain any remaining bytes that actually arrive on the socket.
							rem, _ := io.Copy(io.Discard, conn)
							f.totalInstallBytes.Add(rem)
						}
					} else {
						n, _ := io.Copy(io.Discard, conn)
						f.totalInstallBytes.Add(n)
						_, _ = conn.Write([]byte("Success\n"))
					}
				default:
					_, _ = conn.Write([]byte("ok:" + svc + "\n"))
				}
			}(c)
		}
	}()
	return f
}

type fakeDevToolsInspector struct {
	sockets []string
}

func (f fakeDevToolsInspector) ListRawSockets(context.Context) ([]string, error) {
	return append([]string(nil), f.sockets...), nil
}

func (f fakeDevToolsInspector) PackageForPID(_ context.Context, pid int) (string, error) {
	return fmt.Sprintf("com.example.pid%d", pid), nil
}

type controlledNetEnv struct {
	controlURL string
	control    *testcontrol.Server
	derpSrv    *derpserver.Server
	derpMap    *tailcfg.DERPMap
	brokerSrv  *broker.Server
	brokerURL  string
	hostNode   *tsnetdirect.HostNode
	daemon     *provider.Daemon
	upstream   *fakeUpstreamADB
	callerPub  ed25519.PublicKey
	callerPriv ed25519.PrivateKey
	stateDir   string
}

func setupControlledNetEnv(t *testing.T, blockInstallMidUpload bool) *controlledNetEnv {
	t.Helper()
	controlURL, control, derpSrv, derpMap := startLocalTailnet(t)

	brokerState := shortTempDir(t, "ds-ts-brk-")
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-1",
		PathPrefix:        "/slot",
		StateDir:          brokerState,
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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hostNode, err := tsnetdirect.StartHostNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-host",
		ControlURL: controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartHostNode: %v", err)
	}
	t.Cleanup(func() { _ = hostNode.Close() })

	upstream := startFakeUpstreamADB(t, blockInstallMidUpload)
	stateDir := shortTempDir(t, "ds-ts-host-")
	daemon, err := provider.NewDaemon(provider.DaemonConfig{
		StateDir:   stateDir,
		HostID:     "host-1",
		BrokerURL:  brokerURL,
		DirectHost: hostNode,
		DevToolsInspector: fakeDevToolsInspector{
			sockets: []string{"chrome_devtools_remote", "webview_devtools_remote_4242"},
		},
		DialUpstream: func(ctx context.Context) (net.Conn, error) {
			return net.Dial("tcp", upstream.addr)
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
	wCtx, wCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wCancel()
	if err := daemon.WaitBrokerConnected(wCtx); err != nil {
		t.Fatalf("WaitBrokerConnected: %v", err)
	}

	return &controlledNetEnv{
		controlURL: controlURL,
		control:    control,
		derpSrv:    derpSrv,
		derpMap:    derpMap,
		brokerSrv:  bs,
		brokerURL:  brokerURL,
		hostNode:   hostNode,
		daemon:     daemon,
		upstream:   upstream,
		callerPub:  callerPub,
		callerPriv: callerPriv,
		stateDir:   stateDir,
	}
}

func (e *controlledNetEnv) newRemoteClient(t *testing.T) *provider.RemoteClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rc, err := provider.DialRemoteClient(ctx, provider.RemoteClientConfig{
		BrokerURL:       e.brokerURL,
		Principal:       "alice",
		PrivKey:         e.callerPriv,
		ExpectedHostPub: e.daemon.HostPubKey(),
	})
	if err != nil {
		t.Fatalf("DialRemoteClient: %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return rc
}

func runShellEcho(t *testing.T, sess *tunnel.RemoteSession, word string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := sess.OpenService(ctx, "shell:echo "+word)
	if err != nil {
		t.Fatalf("OpenService(shell:echo %s): %v", word, err)
	}
	defer st.Close()
	got, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("ReadAll shell: %v", err)
	}
	return strings.TrimSpace(string(got))
}

func TestDirectTsnetEndToEndAndUnderlayEvidence(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-direct",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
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
	tk := grant.Ticket
	if tk.DirectAddr != env.hostNode.OverlayAddr() || tk.DirectNodeKey != env.hostNode.NodeKey() {
		t.Fatalf("ticket missing host direct metadata: addr=%q key=%q", tk.DirectAddr, tk.DirectNodeKey)
	}

	sess, rep, err := rc.ConnectAutoTunnel(ctx, tk, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportAuto,
		Direct:         callerNode,
		DiscoveryBound: 10 * time.Second,
		SampleInterval: 80 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel auto direct: %v", err)
	}
	defer sess.Close()

	if rep.Selected != tunnel.TransportP2P {
		t.Fatalf("Selected = %q, want p2p (fallback=%q, underlay=%+v)", rep.Selected, rep.FallbackReason, rep.Underlay)
	}
	if !rep.HasUnderlay || !rep.Underlay.IsDirect() || rep.Underlay.CurAddr == "" || rep.Underlay.PeerRelay != "" {
		t.Fatalf("underlay did not prove direct UDP path: %+v", rep.Underlay)
	}

	if got := runShellEcho(t, sess, "direct-ok"); got != "direct-ok" {
		t.Fatalf("shell output = %q, want direct-ok", got)
	}

	// Let PathObserver record additional samples so unknown_between_samples is populated.
	time.Sleep(220 * time.Millisecond)
	sess.SampleTransportNow(ctx)
	finalRep := sess.TransportReport()
	meta := finalRep.ToEnvelopeMeta()
	if meta == nil || meta.Selected != "p2p" || meta.Underlay == nil || !meta.Underlay.Direct || meta.Underlay.CurAddr == "" || meta.Underlay.PeerRelay != "" {
		t.Fatalf("unexpected envelope TransportMeta: %+v", meta)
	}
	if meta.SampleCount < 2 || meta.UnknownIntervals < 1 {
		t.Fatalf("expected observer samples and unknown_between_samples intervals, got samples=%d unknown=%d intervals=%+v", meta.SampleCount, meta.UnknownIntervals, meta.Intervals)
	}
	if len(meta.UDPSockets) == 0 {
		t.Fatalf("expected non-empty UDP sockets in TransportMeta")
	}

	// Confirm the Goal 04 broker data relay carried zero streams.
	if st := env.brokerSrv.StatusSnapshot(); st.ActiveChannels != 0 {
		t.Fatalf("expected 0 active broker data relays on direct path, got %d", st.ActiveChannels)
	}
}

func TestDirectTsnetUDPBlockedFallsBackToGoal04RelayNeverDERP(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-noudp",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	// Block all UDP/STUN on the caller while keeping local DERP reachable over TCP.
	callerNode.Server().Sys().MagicSock.Get().SetOnlyTCP443(true)

	// POSITIVE CONTROL: prove local Tailscale DERP IS reachable for DISCO
	// signaling when UDP is blocked (PingDisco succeeds through derpserver
	// with DERPRegionID != 0 && Endpoint == "" and increments independent
	// server-side Disco counters), AND ProbeUnderlay classifies the peer as
	// tailscale_relay (CurAddr == "" && HomeDERP != "").
	// NEGATIVE CONTROL: WireGuard data (both PingTSMP and port-7631 TCP dial)
	// MUST be structurally refused over DERP with ZERO non-disco WireGuard
	// packets reaching derpserver.
	hostIP4, _ := env.hostNode.Server().TailscaleIPs()
	lc, err := callerNode.Server().LocalClient()
	if err != nil {
		t.Fatalf("caller LocalClient: %v", err)
	}
	derpBefore := readDERPTrafficStats(t, env.derpSrv)
	pcCtx, pcCancel := context.WithTimeout(ctx, 8*time.Second)
	pingRes, pingErr := lc.Ping(pcCtx, hostIP4, tailcfg.PingDisco)
	pcCancel()
	if pingErr != nil || pingRes == nil || pingRes.Err != "" {
		t.Fatalf("positive control failed: PingDisco over local DERP should succeed when UDP is blocked: err=%v res=%+v", pingErr, pingRes)
	}
	if pingRes.DERPRegionID == 0 || pingRes.Endpoint != "" || pingRes.PeerRelay != "" {
		t.Fatalf("positive control expected DERP-only disco reply, got %+v", pingRes)
	}
	derpAfterDisco := readDERPTrafficStats(t, env.derpSrv)
	if derpAfterDisco.RecvByKind.Disco <= derpBefore.RecvByKind.Disco {
		t.Fatalf("positive control failed: expected independent derpserver disco packets to increase (before=%d after=%d)", derpBefore.RecvByKind.Disco, derpAfterDisco.RecvByKind.Disco)
	}

	tsmpCtx, tsmpCancel := context.WithTimeout(ctx, 900*time.Millisecond)
	tsmpRes, tsmpErr := lc.Ping(tsmpCtx, hostIP4, tailcfg.PingTSMP)
	tsmpCancel()
	if tsmpErr == nil && tsmpRes != nil && tsmpRes.Err == "" {
		t.Fatalf("WireGuard PingTSMP over DERP MUST be structurally refused, got %+v", tsmpRes)
	}

	rawCtx, rawCancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	rawConn, rawErr := callerNode.Server().Dial(rawCtx, "tcp", env.hostNode.OverlayAddr())
	rawCancel()
	if rawErr == nil {
		_ = rawConn.Close()
		t.Fatal("port-7631 TCP dial over DERP MUST be structurally refused by DirectBind")
	}
	derpAfterNeg := readDERPTrafficStats(t, env.derpSrv)
	if deltaOther := derpAfterNeg.RecvByKind.Other - derpBefore.RecvByKind.Other; deltaOther != 0 {
		t.Fatalf("expected ZERO non-disco WireGuard packets on derpserver when UDP is blocked, got %d (before=%+v after=%+v)", deltaOther, derpBefore, derpAfterNeg)
	}
	if blocked := callerNode.Server().DirectBind().BlockedEgress(); blocked == 0 {
		t.Fatal("expected DirectBind.BlockedEgress() > 0 during blocked-UDP WireGuard attempts")
	}

	pcSnap, err := callerNode.ProbeUnderlay(ctx, env.hostNode.NodeKey())
	if err != nil {
		t.Fatalf("positive control ProbeUnderlay: %v", err)
	}
	if pcSnap.CurAddr != "" || pcSnap.HomeDERP == "" || tunnel.ClassifyUnderlay(pcSnap) != tunnel.PathTailscaleRelay {
		t.Fatalf("positive control expected DERP underlay (CurAddr==\"\", HomeDERP!=\"\"), got %+v (class=%s)", pcSnap, tunnel.ClassifyUnderlay(pcSnap))
	}

	// S5: Parent cancellation during EnsureDirectUnderlay MUST return context.Canceled
	// promptly without extending with a background probe.
	cancelCtx, cancelDisc := context.WithCancel(ctx)
	go func() {
		time.Sleep(120 * time.Millisecond)
		cancelDisc()
	}()
	cStart := time.Now()
	_, cErr := callerNode.EnsureDirectUnderlay(cancelCtx, env.hostNode.OverlayAddr(), env.hostNode.NodeKey(), 5*time.Second)
	cElapsed := time.Since(cStart)
	if !errors.Is(cErr, context.Canceled) {
		t.Fatalf("EnsureDirectUnderlay on cancelled parent = %v, want context.Canceled", cErr)
	}
	if cElapsed > 1200*time.Millisecond {
		t.Fatalf("EnsureDirectUnderlay took too long after parent cancellation: %s", cElapsed)
	}

	rc := env.newRemoteClient(t)

	// 1. --transport p2p MUST fail explicitly within discovery bound (never riding DERP!).
	grantP2P, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("Acquire p2p: %v", err)
	}
	startP2P := time.Now()
	_, _, p2pErr := rc.ConnectAutoTunnel(ctx, grantP2P.Ticket, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportP2P,
		Direct:         callerNode,
		DiscoveryBound: 1200 * time.Millisecond,
	})
	elapsedP2P := time.Since(startP2P)
	_, _ = rc.Release(ctx, "host-1", "SER1", grantP2P.Ticket.LeaseID, grantP2P.Ticket.Fence)
	if p2pErr == nil {
		t.Fatal("expected p2p to fail explicitly when UDP is blocked and only DERP is available")
	}
	ae := envelope.As(p2pErr)
	if ae.Code != envelope.CodeBrokerUnreachable {
		t.Fatalf("expected CodeBrokerUnreachable for p2p DERP rejection, got %s (%v)", ae.Code, p2pErr)
	}
	details, _ := ae.Details.(map[string]any)
	if reason, _ := details["reason"].(string); reason != "tailscale_relayed_path_rejected" {
		t.Fatalf("p2p failure reason = %q, want tailscale_relayed_path_rejected (details=%v)", reason, ae.Details)
	}
	if elapsedP2P < 900*time.Millisecond || elapsedP2P > 3500*time.Millisecond {
		t.Fatalf("p2p discovery bound outside expected window [0.9s, 3.5s]: %s", elapsedP2P)
	}

	// 2. --transport auto MUST reject DERP and fall back cleanly to Goal 04 wss relay!
	grantAuto, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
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
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grantAuto.Ticket, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportAuto,
		Direct:         callerNode,
		DiscoveryBound: 1200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel auto fallback to Goal 04 relay failed: %v", err)
	}
	defer sess.Close()

	if rep.Selected != tunnel.TransportRelay {
		t.Fatalf("auto Selected = %q, want relay", rep.Selected)
	}
	if rep.FallbackReason != "tailscale_relayed_path_rejected" {
		t.Fatalf("auto FallbackReason = %q, want tailscale_relayed_path_rejected", rep.FallbackReason)
	}
	meta := rep.ToEnvelopeMeta()
	if meta.Underlay == nil || meta.Underlay.Path != "relay" || meta.Underlay.Direct {
		t.Fatalf("auto fallback meta.Underlay must report selected WSS relay, got %+v", meta.Underlay)
	}
	if meta.RejectedDirectUnderlay == nil || meta.RejectedDirectUnderlay.Path != "tailscale_relay" {
		t.Fatalf("auto fallback meta.RejectedDirectUnderlay must report rejected DERP probe, got %+v", meta.RejectedDirectUnderlay)
	}
	if got := runShellEcho(t, sess, "relay-fallback-ok"); got != "relay-fallback-ok" {
		t.Fatalf("shell over fallback relay = %q, want relay-fallback-ok", got)
	}
	if st := env.brokerSrv.StatusSnapshot(); st.ActiveChannels < 1 {
		t.Fatalf("expected Goal 04 broker active relay >= 1 during fallback session, got %d", st.ActiveChannels)
	}
}

// TestDirectTsnetMidUploadInstallNeverReplays proves S1 + non-replay with a
// real packet-layer kernel UDP cut and independent DERP server observation:
//   - All direct WireGuard UDP packets between callerNode and hostNode flow
//     through a real kernel loopback UDP proxy (CurAddr == proxy.HostEndpoint()).
//   - Mid-upload, we push a live netmap update (proving CallerNode keeps DERP
//     disabled across netmap refreshes) and then flip proxy.SetDrop(true) to
//     hard-drop 100% of sendUDPBatch WireGuard + DISCO UDP packets on the wire
//     while keeping BOTH hostNode and the local DERP server 100% alive.
//   - DirectKeepAlive (30s) exceeds magicsock's 6.5s trustUDPAddrDuration so
//     magicsock actively attempts DERP fallback during the upload.
//   - Independent derpserver.ExpVar counters prove ZERO non-disco upload data
//     traverses DERP; the pre-send/pre-delivery tstun packet gate aborts the
//     upload without completion and without replay on direct or WSS relay.
//   - Post-teardown positive control (with UDP proxy STILL dropping 100% of
//     packets) proves local DERP remained WireGuard-routable (PingTSMP
//     succeeds and increments derpserver counters), while a raw port-7631 TCP
//     dial over DERP is still refused by hostNode's direct-only packet gate.
func TestDirectTsnetMidUploadInstallNeverReplays(t *testing.T) {
	env := setupControlledNetEnv(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Start the real kernel UDP socket proxy and pin hostNode + callerNode
	// endpoints BEFORE callerNode boots, so neither peer ever learns the
	// other's unproxied LAN/loopback UDP port!
	hostUDPPort := env.hostNode.Server().Sys().MagicSock.Get().LocalPort()
	proxy := startUDPCutProxy(t, hostUDPPort)

	var hostNK key.NodePublic
	if err := hostNK.UnmarshalText([]byte(env.hostNode.NodeKey())); err != nil {
		t.Fatalf("parse hostNode key: %v", err)
	}
	pinEndpoints := func(nk key.NodePublic, ep netip.AddrPort) {
		if n := env.control.Node(nk); n != nil {
			cp := n.Clone()
			cp.Endpoints = []netip.AddrPort{ep}
			env.control.UpdateNode(cp)
		}
	}
	env.control.HoldMapRequest = func(req *tailcfg.MapRequest) func() {
		if req.NodeKey == hostNK {
			req.Endpoints = []netip.AddrPort{proxy.HostEndpoint()}
		} else {
			req.Endpoints = []netip.AddrPort{proxy.CallerEndpoint()}
		}
		return nil
	}
	pinEndpoints(hostNK, proxy.HostEndpoint())

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-drop",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	var callerNK key.NodePublic
	if err := callerNK.UnmarshalText([]byte(callerNode.NodeKey())); err != nil {
		t.Fatalf("parse callerNode key: %v", err)
	}
	pinEndpoints(callerNK, proxy.CallerEndpoint())

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	// Suppress hostNode CallMeMaybe over DERP ONLY during initial endpoint
	// discovery so callerNode learns hostNode exclusively via proxy.HostEndpoint()
	// (from testcontrol) instead of hostNode's unproxied loopback port. We
	// immediately restore hostNode's DERP map and confirm it reconnects to
	// local DERP BEFORE starting the upload and cutting UDP.
	hostMS := env.hostNode.Server().Sys().MagicSock.Get()
	hostMS.SetDERPMapWithoutReSTUN(nil)

	// Use a 30s yamux keepalive (> magicsock's 6.5s trustUDPAddrDuration) so
	// magicsock crosses the UDP trust cliff and actively attempts DERP fallback
	// while the upload is running.
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:            tunnel.TransportAuto,
		Direct:          callerNode,
		DiscoveryBound:  10 * time.Second,
		DirectKeepAlive: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel: %v", err)
	}
	defer sess.Close()
	if rep.Selected != tunnel.TransportP2P || !rep.Underlay.IsDirect() {
		t.Fatalf("expected direct p2p selection, got %+v", rep)
	}
	if rep.Underlay.CurAddr != proxy.HostEndpoint().String() {
		t.Fatalf("expected direct UDP traffic routed exclusively via proxy %s, got CurAddr=%q", proxy.HostEndpoint(), rep.Underlay.CurAddr)
	}

	// Restore hostNode's local DERP connection BEFORE starting the upload and
	// verify BOTH hostNode AND callerNode are actively connected to local DERP!
	hostMS.SetDERPMap(env.derpMap)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if env.derpSrv.IsClientConnectedForTest(hostNK) && env.derpSrv.IsClientConnectedForTest(callerNK) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !env.derpSrv.IsClientConnectedForTest(hostNK) || !env.derpSrv.IsClientConnectedForTest(callerNK) {
		t.Fatalf("expected BOTH hostNode (%v) and callerNode (%v) connected to local DERP before mid-upload cut",
			env.derpSrv.IsClientConnectedForTest(hostNK), env.derpSrv.IsClientConnectedForTest(callerNK))
	}

	// Push a fresh netmap update from testcontrol during the active direct
	// session to verify synchronous DERPMap installation never enables DERP
	// WireGuard data (DirectBind + OnDERPRecv structurally forbid it).
	pinEndpoints(hostNK, proxy.HostEndpoint())
	time.Sleep(100 * time.Millisecond)

	const totalPayload = 2 * 1024 * 1024
	stream, err := sess.OpenService(ctx, fmt.Sprintf("abb_exec:package\x00install\x00-S\x00%d", totalPayload))
	if err != nil {
		t.Fatalf("OpenService install: %v", err)
	}

	type installOutcome struct {
		out string
		err error
	}
	resCh := make(chan installOutcome, 1)
	go func() {
		chunk := bytes.Repeat([]byte("P"), 16*1024)
		if _, werr := stream.Write(chunk); werr != nil {
			resCh <- installOutcome{err: werr}
			return
		}
		<-env.upstream.releaseDrop
		for written := len(chunk); written < totalPayload; written += len(chunk) {
			if _, werr := stream.Write(chunk); werr != nil {
				resCh <- installOutcome{err: werr}
				return
			}
		}
		out, rerr := io.ReadAll(stream)
		resCh <- installOutcome{out: string(out), err: rerr}
	}()

	select {
	case <-env.upstream.midUploadCh:
	case <-time.After(10 * time.Second):
		t.Fatal("install upload never reached upstream")
	}
	if fwd := proxy.ForwardedPackets(); fwd == 0 {
		t.Fatalf("expected active direct WireGuard UDP packets through proxy before cut, got 0")
	}

	// Snapshot independent server-side DERP counters BEFORE cutting UDP.
	derpBeforeCut := readDERPTrafficStats(t, env.derpSrv)
	upstreamBeforeCut := env.upstream.totalInstallBytes.Load()

	// REAL PACKET-LAYER UDP CUT: drop 100% of sendUDPBatch WireGuard + DISCO
	// UDP datagrams at the kernel socket proxy in BOTH directions, and prevent
	// CallMeMaybe out-of-band loopback re-discovery, while keeping hostNode and
	// local DERP server 100% alive!
	proxy.SetDrop(true)
	callerNode.Server().Sys().MagicSock.Get().SetOnlyTCP443(true)
	env.hostNode.Server().Sys().MagicSock.Get().SetOnlyTCP443(true)
	close(env.upstream.releaseDrop)

	select {
	case outcome := <-resCh:
		if strings.Contains(outcome.out, "Success") {
			t.Fatalf("install MUST NOT succeed over DERP after direct UDP cut: out=%q err=%v", outcome.out, outcome.err)
		}
		if outcome.err == nil && outcome.out != "" {
			t.Fatalf("unexpected non-empty install output after direct UDP cut: out=%q", outcome.out)
		}
	case <-time.After(18 * time.Second):
		t.Fatal("install did not abort after crossing trustUDPAddrDuration cliff under packet-layer UDP cut")
	}
	_ = stream.Close()

	select {
	case <-sess.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("remote session did not close after direct UDP cut")
	}
	_ = sess.Close()

	// Independent proof that real WireGuard sendUDPBatch packets hit the cut!
	if dropped := proxy.DroppedPackets(); dropped == 0 {
		t.Fatalf("expected real UDP packets dropped at packet-layer proxy, got 0")
	}

	// Independent server-side DERP proof: ZERO non-disco WireGuard packets
	// traversed the local DERP server during the cut window!
	derpAfterCut := readDERPTrafficStats(t, env.derpSrv)
	if deltaOther := derpAfterCut.RecvByKind.Other - derpBeforeCut.RecvByKind.Other; deltaOther != 0 {
		t.Fatalf("local DERP server observed %d non-disco WireGuard packet(s) during direct UDP cut (before=%+v after=%+v)", deltaOther, derpBeforeCut, derpAfterCut)
	}
	if got := env.upstream.installCalls.Load(); got != 1 {
		t.Fatalf("installCalls = %d, want 1", got)
	}
	// No post-cut upload data could reach upstream (only the initial 16 KiB
	// chunk written over direct UDP BEFORE the cut).
	if recv := env.upstream.totalInstallBytes.Load(); recv > upstreamBeforeCut+16*1024 {
		t.Fatalf("upstream received post-cut bytes (before=%d after=%d) — upload MUST NOT progress after UDP cut!", upstreamBeforeCut, recv)
	}

	// Host MUST refuse OpenRelay / WSS replay for the same lease after direct traffic.
	if _, rerr := rc.OpenRelay(ctx, "host-1", "SER1", grant.Ticket.LeaseID, grant.Ticket.Fence); rerr == nil {
		t.Fatal("expected OpenRelay on the same lease after direct install traffic to be refused")
	}
	if got := env.upstream.installCalls.Load(); got != 1 {
		t.Fatalf("installCalls after refused relay attempt = %d, want 1", got)
	}

	// POSITIVE CONTROL (with UDP proxy STILL dropping 100% of UDP packets!):
	// 1. Local DERP remains 100% live and reachable for DISCO signaling
	//    (PingDisco returns DERPRegionID != 0 && Endpoint == "" and increments
	//    independent derpserver Disco counters).
	// 2. WireGuard data (both PingTSMP and port-7631 TCP dial) remains
	//    structurally refused over DERP with ZERO non-disco WireGuard packets
	//    ever reaching derpserver.
	hostIP4, _ := env.hostNode.Server().TailscaleIPs()
	lc, err := callerNode.Server().LocalClient()
	if err != nil {
		t.Fatalf("caller LocalClient: %v", err)
	}
	var discoOK bool
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		pCtx, pCancel := context.WithTimeout(ctx, 1*time.Second)
		res, perr := lc.Ping(pCtx, hostIP4, tailcfg.PingDisco)
		pCancel()
		if perr == nil && res != nil && res.Err == "" && res.DERPRegionID != 0 && res.Endpoint == "" {
			discoOK = true
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !discoOK {
		t.Fatal("positive control: local DERP should remain DISCO-reachable via PingDisco while UDP is cut")
	}
	derpAfterPC := readDERPTrafficStats(t, env.derpSrv)
	if derpAfterPC.RecvByKind.Disco <= derpAfterCut.RecvByKind.Disco {
		t.Fatalf("positive control: expected independent derpserver disco packets to increase during DERP PingDisco (before=%d after=%d)", derpAfterCut.RecvByKind.Disco, derpAfterPC.RecvByKind.Disco)
	}
	tsmpCtx, tsmpCancel := context.WithTimeout(ctx, 900*time.Millisecond)
	tsmpRes, tsmpErr := lc.Ping(tsmpCtx, hostIP4, tailcfg.PingTSMP)
	tsmpCancel()
	if tsmpErr == nil && tsmpRes != nil && tsmpRes.Err == "" {
		t.Fatalf("positive control: WireGuard PingTSMP over DERP MUST remain structurally refused, got %+v", tsmpRes)
	}
	rawCtx, rawCancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	rawConn, rawErr := callerNode.Server().Dial(rawCtx, "tcp", env.hostNode.OverlayAddr())
	rawCancel()
	if rawErr == nil {
		_ = rawConn.Close()
		t.Fatal("positive control: port-7631 TCP dial over DERP MUST remain structurally refused by DirectBind")
	}
	derpFinal := readDERPTrafficStats(t, env.derpSrv)
	if deltaOther := derpFinal.RecvByKind.Other - derpAfterCut.RecvByKind.Other; deltaOther != 0 {
		t.Fatalf("positive control: expected ZERO non-disco WireGuard packets on derpserver during post-cut attempts, got %d", deltaOther)
	}
}

// TestDirectBindDropsPacketAdmittedBeforeRouteInvalidation deterministically
// proves the exact S1 post-admission / pre-send race window: a real TCP write
// is admitted through netstack, tstun, and wireguard-go staging/encryption/
// sender queues BEFORE route invalidation; DirectBind.Send pauses that exact
// encrypted WireGuard packet right at the actual send seam, holds the direct
// UDP cut at the packet-layer proxy while BOTH nodes remain connected to local
// DERP, invalidates the direct route, releases Send, and asserts that exact
// paused Send call returns an error without transmitting over UDP or DERP,
// active session teardown occurs, and post-cut CurAddr stays cleared.
func TestDirectBindDropsPacketAdmittedBeforeRouteInvalidation(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	hostUDPPort := env.hostNode.Server().Sys().MagicSock.Get().LocalPort()
	if hostUDPPort == 0 {
		t.Fatal("hostNode UDP port is 0")
	}
	proxy := startUDPCutProxy(t, hostUDPPort)

	var hostNK key.NodePublic
	if err := hostNK.UnmarshalText([]byte(env.hostNode.NodeKey())); err != nil {
		t.Fatalf("parse hostNode key: %v", err)
	}
	pinEndpoints := func(nk key.NodePublic, ep netip.AddrPort) {
		if n := env.control.Node(nk); n != nil {
			cp := n.Clone()
			cp.Endpoints = []netip.AddrPort{ep}
			env.control.UpdateNode(cp)
		}
	}
	env.control.HoldMapRequest = func(req *tailcfg.MapRequest) func() {
		if req.NodeKey == hostNK {
			req.Endpoints = []netip.AddrPort{proxy.HostEndpoint()}
		} else {
			req.Endpoints = []netip.AddrPort{proxy.CallerEndpoint()}
		}
		return nil
	}
	pinEndpoints(hostNK, proxy.HostEndpoint())

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-send-race",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	var callerNK key.NodePublic
	if err := callerNK.UnmarshalText([]byte(callerNode.NodeKey())); err != nil {
		t.Fatalf("parse callerNode key: %v", err)
	}
	pinEndpoints(callerNK, proxy.CallerEndpoint())

	// Suppress hostNode CallMeMaybe only during initial discovery so all direct
	// UDP routes through proxy; immediately reconnect hostNode to local DERP
	// before pausing the queued send.
	hostMS := env.hostNode.Server().Sys().MagicSock.Get()
	hostMS.SetDERPMapWithoutReSTUN(nil)

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:            tunnel.TransportP2P,
		Direct:          callerNode,
		DiscoveryBound:  10 * time.Second,
		DirectKeepAlive: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel: %v", err)
	}
	defer sess.Close()
	if rep.Selected != tunnel.TransportP2P || !rep.Underlay.IsDirect() {
		t.Fatalf("expected direct p2p selection, got %+v", rep)
	}
	if rep.Underlay.CurAddr != proxy.HostEndpoint().String() {
		t.Fatalf("expected direct route through proxy %s, got %+v", proxy.HostEndpoint(), rep.Underlay)
	}
	if got := runShellEcho(t, sess, "before-send-race"); got != "before-send-race" {
		t.Fatalf("initial echo = %q, want before-send-race", got)
	}

	// Reconnect hostNode to local DERP and verify BOTH nodes are actively
	// connected to local DERP so any fallback bug immediately increments
	// independent derpserver counters.
	hostMS.SetDERPMap(env.derpMap)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if env.derpSrv.IsClientConnectedForTest(hostNK) && env.derpSrv.IsClientConnectedForTest(callerNK) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !env.derpSrv.IsClientConnectedForTest(hostNK) || !env.derpSrv.IsClientConnectedForTest(callerNK) {
		t.Fatalf("expected both peers connected to local DERP (host=%v caller=%v)",
			env.derpSrv.IsClientConnectedForTest(hostNK), env.derpSrv.IsClientConnectedForTest(callerNK))
	}

	bind := callerNode.Server().DirectBind()
	type sendOutcome struct {
		sent bool
		err  error
	}
	enteredSend := make(chan struct{})
	releaseSend := make(chan struct{})
	pausedOutcome := make(chan sendOutcome, 1)
	var (
		pauseOnce   sync.Once
		releaseOnce sync.Once
	)
	release := func() { releaseOnce.Do(func() { close(releaseSend) }) }
	t.Cleanup(func() {
		bind.SetSendHook(nil)
		release()
	})

	bind.SetSendHook(func(pk key.NodePublic) func(sent bool, err error) {
		if pk != hostNK {
			return nil
		}
		var captured bool
		pauseOnce.Do(func() {
			captured = true
			close(enteredSend)
			<-releaseSend
		})
		if !captured {
			return nil
		}
		return func(sent bool, err error) {
			pausedOutcome <- sendOutcome{sent: sent, err: err}
		}
	})

	// Trigger real application data on the direct tunnel; this traverses
	// netstack -> tstun -> wireguard-go encryption -> sender queue -> DirectBind.Send.
	errCh := make(chan error, 1)
	go func() {
		st, serr := sess.OpenService(ctx, "shell:echo after-route-loss")
		if serr != nil {
			errCh <- serr
			return
		}
		defer st.Close()
		_, rerr := io.ReadAll(st)
		errCh <- rerr
	}()

	select {
	case <-enteredSend:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for encrypted WireGuard packet to enter DirectBind.Send")
	}

	// Hold the direct UDP cut at the real packet-layer proxy AND suppress UDP
	// DISCO rediscovery, drain any already-in-flight authenticated UDP packet,
	// then invalidate the direct route while the queued packet is paused right
	// before DirectBind.Send's route decision.
	proxy.SetDrop(true)
	callerNode.Server().Sys().MagicSock.Get().SetOnlyTCP443(true)
	hostMS.SetOnlyTCP443(true)
	time.Sleep(80 * time.Millisecond)

	derpBefore := readDERPTrafficStats(t, env.derpSrv)
	sentBefore := bind.SentDirect()
	blockedBefore := bind.BlockedEgress()
	fwdBefore := proxy.ForwardedPackets()

	bind.InvalidatePeerRoute(hostNK, "test_mid_queue_route_loss")
	release()

	// Assert that the EXACT paused Send call was refused (not merely a later retry).
	select {
	case out := <-pausedOutcome:
		if out.sent || out.err == nil {
			t.Fatalf("paused DirectBind.Send must drop without sending; got sent=%v err=%v", out.sent, out.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for paused DirectBind.Send outcome")
	}

	select {
	case <-sess.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("active direct session did not abort after mid-queue route invalidation")
	}
	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
	}

	if got := bind.SentDirect(); got != sentBefore {
		t.Fatalf("expected ZERO direct sends after invalidation (before=%d after=%d)", sentBefore, got)
	}
	if got := proxy.ForwardedPackets(); got != fwdBefore {
		t.Fatalf("expected ZERO forwarded UDP packets after held cut (before=%d after=%d)", fwdBefore, got)
	}
	if got := bind.BlockedEgress(); got <= blockedBefore {
		t.Fatalf("expected DirectBind.BlockedEgress() to increment for paused packet (before=%d after=%d)", blockedBefore, got)
	}
	derpAfter := readDERPTrafficStats(t, env.derpSrv)
	if deltaOther := derpAfter.RecvByKind.Other - derpBefore.RecvByKind.Other; deltaOther != 0 {
		t.Fatalf("paused WireGuard packet leaked %d non-disco packet(s) to DERP after route invalidation (before=%+v after=%+v)", deltaOther, derpBefore, derpAfter)
	}
	snap, err := callerNode.ProbeUnderlay(ctx, env.hostNode.NodeKey())
	if err != nil {
		t.Fatalf("ProbeUnderlay after invalidation: %v", err)
	}
	if snap.CurAddr != "" || snap.IsDirect() {
		t.Fatalf("expected CurAddr cleared after invalidation under held UDP cut, got %+v", snap)
	}
}

// TestDirectUDPConnDropsGenevePeerRelayWithDirectReversePath proves that even
// when a peer has an active direct UDP reverse path (CurAddr != ""), any
// Tailscale Geneve PeerRelay datagram (both WireGuard and Disco ethertypes)
// arriving on the host's real OS UDP socket is structurally dropped BEFORE
// magicsock strips VNI or delivers to wireguard-go, AND outbound Geneve writes
// on the socket wrapper are structurally refused.
func TestDirectUDPConnDropsGenevePeerRelayWithDirectReversePath(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-geneve",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportP2P,
		Direct:         callerNode,
		DiscoveryBound: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel: %v", err)
	}
	defer sess.Close()
	if !rep.Underlay.IsDirect() {
		t.Fatalf("expected direct p2p session, got %+v", rep)
	}
	if got := runShellEcho(t, sess, "geneve-pre-check"); got != "geneve-pre-check" {
		t.Fatalf("pre-check echo = %q", got)
	}

	// Confirm the host's reverse path to callerNode IS direct right now.
	var callerNK key.NodePublic
	if err := callerNK.UnmarshalText([]byte(callerNode.NodeKey())); err != nil {
		t.Fatalf("parse caller key: %v", err)
	}
	if _, direct := env.hostNode.Server().DirectBind().ActiveDirectRoute(callerNK); !direct {
		t.Fatal("expected hostNode reverse path to callerNode to be direct")
	}

	hostUDPPort := env.hostNode.Server().Sys().MagicSock.Get().LocalPort()
	if hostUDPPort == 0 {
		t.Fatal("hostNode UDP port is 0")
	}
	udpListener := env.hostNode.Server().UDPListener()
	rxBefore := udpListener.BlockedPeerRelayRx()
	txBefore := udpListener.BlockedPeerRelayTx()

	// Encode real RFC8926 Tailscale Geneve PeerRelay packets (both WireGuard
	// and Disco ethertypes) and send them over real OS loopback UDP directly
	// to hostNode's bound kernel UDP socket.
	var vni packet.VirtualNetworkID
	vni.Set(42)
	buildGeneve := func(proto uint16, payload []byte) []byte {
		buf := make([]byte, packet.GeneveFixedHeaderLength+len(payload))
		gh := packet.GeneveHeader{
			Version:  0,
			Protocol: proto,
			VNI:      vni,
		}
		if err := gh.Encode(buf); err != nil {
			t.Fatalf("encode Geneve header: %v", err)
		}
		copy(buf[packet.GeneveFixedHeaderLength:], payload)
		return buf
	}
	wgGeneve := buildGeneve(packet.GeneveProtocolWireGuard, append([]byte{4, 0, 0, 0}, bytes.Repeat([]byte("W"), 32)...))
	discoGeneve := buildGeneve(packet.GeneveProtocolDisco, []byte("TS\xf0\x9f\x92\xac"+strings.Repeat("D", 32)))

	sender, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hostUDPPort)}
	if _, err := sender.WriteToUDP(wgGeneve, dst); err != nil {
		t.Fatalf("inject Geneve WireGuard packet: %v", err)
	}
	if _, err := sender.WriteToUDP(discoGeneve, dst); err != nil {
		t.Fatalf("inject Geneve Disco packet: %v", err)
	}

	// Wait for hostNode's directOnlyUDPConn reader loop to drop both Geneve datagrams.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if udpListener.BlockedPeerRelayRx() >= rxBefore+2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := udpListener.BlockedPeerRelayRx(); got < rxBefore+2 {
		t.Fatalf("expected DirectUDPListener.BlockedPeerRelayRx >= %d, got %d", rxBefore+2, got)
	}

	// Verify outbound Geneve PeerRelay write is ALSO structurally refused at the
	// OS UDP socket wrapper.
	pconn := udpListener.ActiveConn(false)
	if pconn == nil {
		t.Fatal("hostNode has no active udp4 directOnlyUDPConn")
	}
	if _, werr := pconn.WriteToUDPAddrPort(wgGeneve, sender.LocalAddr().(*net.UDPAddr).AddrPort()); werr == nil {
		t.Fatal("expected outbound Geneve PeerRelay WriteToUDPAddrPort to be structurally refused")
	}
	if got := udpListener.BlockedPeerRelayTx(); got <= txBefore {
		t.Fatalf("expected DirectUDPListener.BlockedPeerRelayTx > %d, got %d", txBefore, got)
	}

	// Direct non-Geneve session continues working unaffected.
	if got := runShellEcho(t, sess, "geneve-post-check"); got != "geneve-post-check" {
		t.Fatalf("post-check echo = %q, want geneve-post-check", got)
	}
}

// TestDirectBindIgnoresUnauthenticatedAndReplayedUDPPackets proves that
// unauthenticated, corrupted, or replayed WireGuard UDP packets (both
// MessageInitiation reaching InitiationMessagePublicKey and MessageTransport
// failing AEAD or replayFilter) NEVER hijack a live peer's direct destination,
// NEVER refresh trustUntil freshness, and NEVER fabricate CurAddr direct
// evidence when no authenticated direct route exists.
func TestDirectBindIgnoresUnauthenticatedAndReplayedUDPPackets(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	hostUDPPort := env.hostNode.Server().Sys().MagicSock.Get().LocalPort()
	if hostUDPPort == 0 {
		t.Fatal("hostNode UDP port is 0")
	}
	proxy := startUDPCutProxy(t, hostUDPPort)

	var hostNK key.NodePublic
	if err := hostNK.UnmarshalText([]byte(env.hostNode.NodeKey())); err != nil {
		t.Fatalf("parse hostNode key: %v", err)
	}
	pinEndpoints := func(nk key.NodePublic, ep netip.AddrPort) {
		if n := env.control.Node(nk); n != nil {
			cp := n.Clone()
			cp.Endpoints = []netip.AddrPort{ep}
			env.control.UpdateNode(cp)
		}
	}
	env.control.HoldMapRequest = func(req *tailcfg.MapRequest) func() {
		if req.NodeKey == hostNK {
			req.Endpoints = []netip.AddrPort{proxy.HostEndpoint()}
		} else {
			req.Endpoints = []netip.AddrPort{proxy.CallerEndpoint()}
		}
		return nil
	}
	pinEndpoints(hostNK, proxy.HostEndpoint())

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname:   "ds-caller-auth-route",
		ControlURL: env.controlURL,
		Ephemeral:  true,
		Diskless:   true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	var callerNK key.NodePublic
	if err := callerNK.UnmarshalText([]byte(callerNode.NodeKey())); err != nil {
		t.Fatalf("parse callerNode key: %v", err)
	}
	pinEndpoints(callerNK, proxy.CallerEndpoint())

	hostMS := env.hostNode.Server().Sys().MagicSock.Get()
	hostMS.SetDERPMapWithoutReSTUN(nil)

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	sess, rep, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:            tunnel.TransportP2P,
		Direct:          callerNode,
		DiscoveryBound:  10 * time.Second,
		DirectKeepAlive: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel: %v", err)
	}
	defer sess.Close()
	if !rep.Underlay.IsDirect() || rep.Underlay.CurAddr != proxy.HostEndpoint().String() {
		t.Fatalf("expected direct route through proxy %s, got %+v", proxy.HostEndpoint(), rep.Underlay)
	}
	if got := runShellEcho(t, sess, "auth-route-live"); got != "auth-route-live" {
		t.Fatalf("initial echo = %q, want auth-route-live", got)
	}

	initPkt, dataPkt := proxy.CapturedPackets()
	if len(initPkt) < 148 || len(dataPkt) < 32 {
		t.Fatalf("expected captured real WireGuard initiation (%d B) and transport (%d B) packets", len(initPkt), len(dataPkt))
	}

	// Pause legitimate caller->host traffic at the proxy so only our spoofed /
	// corrupted / replayed datagrams from evilConn reach hostNode's UDP socket.
	proxy.SetDrop(true)
	time.Sleep(80 * time.Millisecond)

	hostBind := env.hostNode.Server().DirectBind()
	addrBefore, trustBefore, okBefore := hostBind.DirectRouteState(callerNK)
	if !okBefore || addrBefore != proxy.CallerEndpoint() {
		t.Fatalf("host DirectRouteState before spoof = (%v, %v, %v), want (%s, _, true)", addrBefore, trustBefore, okBefore, proxy.CallerEndpoint())
	}

	evilConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer evilConn.Close()
	hostDst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(hostUDPPort)}

	// 1. Corrupt AEAD ciphertext on a real WireGuard transport packet (valid
	//    Receiver index, bad Poly1305 tag) sent from an attacker UDP socket.
	corruptedData := append([]byte(nil), dataPkt...)
	corruptedData[len(corruptedData)-1] ^= 0xFF
	if _, err := evilConn.WriteToUDP(corruptedData, hostDst); err != nil {
		t.Fatalf("send corrupted transport packet: %v", err)
	}

	// 2. Replay the verbatim valid transport packet from the attacker socket
	//    (passes index lookup & AEAD, fails WireGuard replayFilter).
	if _, err := evilConn.WriteToUDP(dataPkt, hostDst); err != nil {
		t.Fatalf("send replayed transport packet: %v", err)
	}

	// 3. Replay the verbatim real handshake initiation from the attacker socket
	//    (passes MAC1, decrypts Static and invokes InitiationMessagePublicKey
	//    for callerNK, then fails TAI64N timestamp replay rejection).
	if _, err := evilConn.WriteToUDP(initPkt, hostDst); err != nil {
		t.Fatalf("send replayed handshake initiation: %v", err)
	}

	time.Sleep(150 * time.Millisecond)

	addrAfter, trustAfter, okAfter := hostBind.DirectRouteState(callerNK)
	if !okAfter || addrAfter != addrBefore || !trustAfter.Equal(trustBefore) {
		t.Fatalf("unauthenticated/replayed packets mutated live direct route! before=(%s, %v) after=(%s, %v, ok=%v)",
			addrBefore, trustBefore, addrAfter, trustAfter, okAfter)
	}

	// Verify host LocalClient.Status still reports ONLY the authentic proxy address.
	hostLC, err := env.hostNode.Server().LocalClient()
	if err != nil {
		t.Fatalf("host LocalClient: %v", err)
	}
	st, err := hostLC.Status(ctx)
	if err != nil {
		t.Fatalf("host Status: %v", err)
	}
	ps := st.Peer[callerNK]
	if ps == nil || ps.CurAddr != proxy.CallerEndpoint().String() {
		t.Fatalf("host Status CurAddr = %+v, want %s", ps, proxy.CallerEndpoint())
	}

	// 4. Now invalidate hostNode's route to callerNK and replay BOTH the real
	//    initiation and the real transport packet from evilConn: neither may
	//    re-establish a live route or fabricate direct CurAddr evidence!
	hostBind.InvalidatePeerRoute(callerNK, "test_clear_for_replay_check")
	if _, _, ok := hostBind.DirectRouteState(callerNK); ok {
		t.Fatal("expected callerNK route cleared after InvalidatePeerRoute")
	}
	if _, err := evilConn.WriteToUDP(initPkt, hostDst); err != nil {
		t.Fatalf("replay init after clear: %v", err)
	}
	if _, err := evilConn.WriteToUDP(dataPkt, hostDst); err != nil {
		t.Fatalf("replay data after clear: %v", err)
	}
	if _, err := evilConn.WriteToUDP(corruptedData, hostDst); err != nil {
		t.Fatalf("send corrupted data after clear: %v", err)
	}
	time.Sleep(150 * time.Millisecond)

	if badAddr, _, ok := hostBind.DirectRouteState(callerNK); ok {
		t.Fatalf("replayed/unauthenticated packets resurrected direct route to %s!", badAddr)
	}
	stAfter, err := hostLC.Status(ctx)
	if err != nil {
		t.Fatalf("host Status after clear: %v", err)
	}
	if psAfter := stAfter.Peer[callerNK]; psAfter != nil && psAfter.CurAddr != "" {
		t.Fatalf("replayed/unauthenticated packets fabricated false CurAddr=%q in host Status!", psAfter.CurAddr)
	}
}

type hermeticFakeADB struct{}

func (hermeticFakeADB) FindBinary(func(string) string, string) (string, error) {
	return "/fake/adb", nil
}
func (hermeticFakeADB) Devices(context.Context, string, string) (map[string]adb.DeviceInfo, error) {
	return map[string]adb.DeviceInfo{"SER1": {Serial: "SER1", State: "device"}}, nil
}
func (hermeticFakeADB) QueryEmulatorAVD(context.Context, string, string, string) string { return "" }

type hermeticFakeIOS struct{}

func (hermeticFakeIOS) FindXcrun(func(string) string) (string, error) { return "/fake/xcrun", nil }
func (hermeticFakeIOS) ListSimulators(context.Context, string, string) (map[string]ios.SimulatorInfo, error) {
	return map[string]ios.SimulatorInfo{}, nil
}
func (hermeticFakeIOS) ListPhysicalDevices(context.Context, string) (map[string]ios.PhysicalDeviceInfo, error) {
	return map[string]ios.PhysicalDeviceInfo{}, nil
}

// parseLsofProcessSockets extracts every TCP LISTEN line and every bound
// (non-connected) UDP socket normalized as "udp4:<host>:<port>" or
// "udp6:<host>:<port>" from `lsof -a -p <pid> -i -nP`.
func parseLsofProcessSockets(lsofOut string) (tcpListeners []string, udpSockets []string) {
	seenUDP := map[string]bool{}
	for _, line := range strings.Split(lsofOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 || fields[0] == "COMMAND" {
			continue
		}
		ipVer := fields[4] // IPv4 or IPv6
		proto := fields[7] // TCP or UDP
		name := fields[8]
		if proto == "TCP" && strings.Contains(line, "(LISTEN)") {
			tcpListeners = append(tcpListeners, line)
			continue
		}
		if proto == "UDP" && !strings.Contains(name, "->") {
			fam := ""
			switch ipVer {
			case "IPv4":
				fam = "udp4"
			case "IPv6":
				fam = "udp6"
			default:
				continue
			}
			label := fam + ":" + name
			if !seenUDP[label] {
				seenUDP[label] = true
				udpSockets = append(udpSockets, label)
			}
		}
	}
	sort.Strings(udpSockets)
	return tcpListeners, udpSockets
}

// TestDirectTsnetHostNoTCPListenersAndDoctorUDPSockets proves S8/S9:
// hermetically runs the real hardened `device-slot provider serve --direct`
// binary (fake adb/xcrun, stripped ambient env, unused ADB port), audits its
// kernel socket table with mandatory lsof for 0 TCP listeners and exact UDP
// socket set equality (including address family), and verifies `doctor`.
func TestDirectTsnetHostNoTCPListenersAndDoctorUDPSockets(t *testing.T) {
	lsofPath, err := exec.LookPath("lsof")
	if err != nil {
		t.Fatalf("lsof is required to verify zero host TCP listeners and exact UDP socket set: %v", err)
	}

	controlURL, _, _, _ := startLocalTailnet(t)
	brokerState := shortTempDir(t, "ds-audit-brk-")
	bs, err := broker.NewServer(broker.Config{
		BrokerID:          "brk-audit",
		PathPrefix:        "/slot",
		StateDir:          brokerState,
		RequireCallerAuth: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	brokerHTTP := httptest.NewServer(bs.Handler())
	t.Cleanup(func() {
		_ = bs.Close(context.Background())
		brokerHTTP.Close()
	})
	brokerURL := strings.Replace(brokerHTTP.URL, "http://", "ws://", 1) + "/slot"

	stateDir := shortTempDir(t, "ds-audit-state-")
	homeDir := shortTempDir(t, "ds-audit-home-")
	simSetDir := shortTempDir(t, "ds-audit-simset-")
	fakeBinDir := shortTempDir(t, "ds-audit-fakebin-")
	binDir := shortTempDir(t, "ds-audit-bin-")
	hardenedBin := filepath.Join(binDir, "device-slot")

	// Hermetic fake adb and xcrun scripts on PATH so the subprocess NEVER
	// touches host ADB port 5037, real CoreSimulator, or paired iPhones (S8).
	fakeADBScript := "#!/bin/sh\nprintf 'List of devices attached\\nSER1\\tdevice product:test model:Test device:test transport_id:1\\n'\n"
	if err := os.WriteFile(filepath.Join(fakeBinDir, "adb"), []byte(fakeADBScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeXcrunScript := "#!/bin/sh\nif [ \"$1\" = \"simctl\" ]; then printf '{\"devices\":{}}\\n'; else printf '{\"result\":{\"devices\":[]}}\\n'; fi\n"
	if err := os.WriteFile(filepath.Join(fakeBinDir, "xcrun"), []byte(fakeXcrunScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build the REAL shipping device-slot binary with tsnetdirect.SelectedBuildTags.
	buildCmd := exec.Command("go", "build", "-tags", tsnetdirect.SelectedBuildTags, "-o", hardenedBin, "../../cmd/device-slot")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("compile hardened device-slot binary: %v\n%s", err, string(out))
	}

	cmd := exec.Command(hardenedBin,
		"provider", "serve",
		"--broker", brokerURL,
		"--host", "audit-host",
		"--direct",
		"--tsnet-control-url", controlURL,
		"--tsnet-ephemeral",
		"--json",
	)
	// Clean minimal hermetic environment: no ambient TS_AUTHKEY, no ambient
	// DEVICE_SLOT_TSNET_*, fake adb first on PATH, non-default ADB port.
	cmd.Env = []string{
		"PATH=" + fakeBinDir + ":/usr/bin:/bin",
		"HOME=" + homeDir,
		"TMPDIR=/tmp",
		"DEVICE_SLOT_STATE_DIR=" + stateDir,
		"DEVICE_SLOT_ADB_PORT=59997",
		"ANDROID_ADB_SERVER_PORT=59997",
		"TS_DISABLE_NETNS=1",
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start hardened provider serve --direct: %v", err)
	}
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	var serveEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			HostID          string                     `json:"host_id"`
			DirectEnabled   bool                       `json:"direct_enabled"`
			DirectTransport *provider.DirectHostStatus `json:"direct_transport"`
		} `json:"data"`
	}
	readyCh := make(chan error, 1)
	go func() {
		dec := json.NewDecoder(bufio.NewReader(stdoutPipe))
		readyCh <- dec.Decode(&serveEnv)
	}()
	select {
	case derr := <-readyCh:
		if derr != nil || !serveEnv.OK || !serveEnv.Data.DirectEnabled || serveEnv.Data.DirectTransport == nil {
			t.Fatalf("provider serve --direct failed to start: err=%v env=%+v stderr=%s", derr, serveEnv, stderrBuf.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for hardened provider serve --direct; stderr=%s", stderrBuf.String())
	}

	dt := serveEnv.Data.DirectTransport
	if !dt.Enabled || !dt.HardenedBuild || !dt.PortMapperDisabled || !dt.RoutingDisabled || dt.HostTCPListeners != 0 {
		t.Fatalf("unexpected DirectHostStatus invariants: %+v", dt)
	}
	if len(dt.UDPSockets) == 0 {
		t.Fatalf("expected non-empty UDPSockets from hardened provider serve --direct, got %+v", dt)
	}

	// Audit the REAL host OS socket table for ONLY the hardened device-slot PID.
	hostPID := cmd.Process.Pid
	lsofOut, err := exec.Command(lsofPath, "-a", "-p", fmt.Sprintf("%d", hostPID), "-i", "-nP").CombinedOutput()
	if err != nil && len(lsofOut) == 0 {
		t.Fatalf("lsof failed on pid %d: %v", hostPID, err)
	}
	tcpListeners, actualUDP := parseLsofProcessSockets(string(lsofOut))
	if len(tcpListeners) > 0 {
		t.Fatalf("hardened device-slot provider serve --direct MUST open ZERO TCP listeners on host interfaces, found:\n%s", strings.Join(tcpListeners, "\n"))
	}
	if len(actualUDP) == 0 {
		t.Fatalf("expected WireGuard UDP underlay sockets in lsof output:\n%s", string(lsofOut))
	}
	reportedUDP := append([]string(nil), dt.UDPSockets...)
	sort.Strings(reportedUDP)
	if !reflect.DeepEqual(reportedUDP, actualUDP) {
		t.Fatalf("reported UDPSockets %v != actual kernel lsof UDP sockets %v\nfull lsof:\n%s", reportedUDP, actualUDP, string(lsofOut))
	}

	// Verify hermetic `device-slot doctor` (injected fake ADB/IOS + temp device-set)
	// reports `provider_direct_transport` with hardened_build=true, 0 TCP listeners,
	// and EVERY actual UDP socket!
	var docOut, docErr bytes.Buffer
	exitCode := cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args:  []string{"doctor", "--device-set", simSetDir, "--json"},
		Home:  homeDir,
		Cwd:   homeDir,
		Getenv: func(k string) string {
			switch k {
			case "DEVICE_SLOT_STATE_DIR":
				return stateDir
			case "DEVICE_SLOT_ADB_PORT", "ANDROID_ADB_SERVER_PORT":
				return "59997"
			case "PATH":
				return fakeBinDir + ":/usr/bin:/bin"
			}
			return ""
		},
		ADB:     hermeticFakeADB{},
		IOS:     hermeticFakeIOS{},
		Streams: envelope.Streams{Out: &docOut, Err: &docErr},
	})
	if exitCode != 0 {
		t.Fatalf("doctor exit=%d out=%s err=%s", exitCode, docOut.String(), docErr.String())
	}
	var docEnv struct {
		OK   bool `json:"ok"`
		Data struct {
			Checks []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
				Detail string `json:"detail"`
			} `json:"checks"`
		} `json:"data"`
	}
	if err := json.Unmarshal(docOut.Bytes(), &docEnv); err != nil || !docEnv.OK {
		t.Fatalf("decode doctor output: err=%v raw=%s", err, docOut.String())
	}
	foundDirectCheck := false
	for _, ch := range docEnv.Data.Checks {
		if ch.Name == "provider_direct_transport" {
			foundDirectCheck = true
			if ch.Status != "ok" {
				t.Fatalf("provider_direct_transport status = %q, want ok (detail=%s)", ch.Status, ch.Detail)
			}
			for _, sub := range []string{"hardened_build=true", "host_tcp_listeners=0", "portmapper=off", "routing=off"} {
				if !strings.Contains(ch.Detail, sub) {
					t.Fatalf("doctor check missing %q in %q", sub, ch.Detail)
				}
			}
			for _, sock := range actualUDP {
				if !strings.Contains(ch.Detail, sock) {
					t.Fatalf("doctor check missing actual UDP socket %q in %q", sock, ch.Detail)
				}
			}
		}
	}
	if !foundDirectCheck {
		t.Fatalf("doctor did not report provider_direct_transport check; checks=%+v", docEnv.Data.Checks)
	}
}

func TestDirectTsnetACLAndLeaseTicketRefusal(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	authCaller, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-auth-caller", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("start authCaller: %v", err)
	}
	defer authCaller.Close()

	noTicketPeer, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-noticket-peer", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("start noTicketPeer: %v", err)
	}
	defer noTicketPeer.Close()

	outsiderPeer, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-outsider-peer", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("start outsiderPeer: %v", err)
	}
	defer outsiderPeer.Close()

	hostIP4, hostIP6 := env.hostNode.Server().TailscaleIPs()
	authIP4, authIP6 := authCaller.Server().TailscaleIPs()
	noTkIP4, noTkIP6 := noTicketPeer.Server().TailscaleIPs()
	outIP4, _ := outsiderPeer.Server().TailscaleIPs()

	var hostNK key.NodePublic
	if err := hostNK.UnmarshalText([]byte(env.hostNode.NodeKey())); err != nil {
		t.Fatalf("parse host node key: %v", err)
	}

	var srcIPs []string
	for _, ip := range []string{authIP4.String(), authIP6.String(), noTkIP4.String(), noTkIP6.String()} {
		if ip != "" && ip != "invalid IP" {
			srcIPs = append(srcIPs, ip)
		}
	}
	var dstPorts []tailcfg.NetPortRange
	if hostIP4.IsValid() {
		dstPorts = append(dstPorts, tailcfg.NetPortRange{
			IP:    hostIP4.String(),
			Ports: tailcfg.PortRange{First: tsnetdirect.FixedDirectPort, Last: tsnetdirect.FixedDirectPort},
		})
	}
	if hostIP6.IsValid() {
		dstPorts = append(dstPorts, tailcfg.NetPortRange{
			IP:    hostIP6.String(),
			Ports: tailcfg.PortRange{First: tsnetdirect.FixedDirectPort, Last: tsnetdirect.FixedDirectPort},
		})
	}
	rules := []tailcfg.FilterRule{{
		SrcIPs:   srcIPs,
		DstPorts: dstPorts,
		IPProto:  []int{int(ipproto.TCP)},
	}}
	if !env.control.AddRawMapResponse(hostNK, &tailcfg.MapResponse{PacketFilter: rules}) {
		t.Fatal("AddRawMapResponse(host, PacketFilter) failed")
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		f := env.hostNode.Server().Sys().Engine.Get().GetFilter()
		if f != nil &&
			f.Check(outIP4, hostIP4, tsnetdirect.FixedDirectPort, ipproto.TCP) == filter.Drop &&
			f.Check(authIP4, hostIP4, tsnetdirect.FixedDirectPort, ipproto.TCP) == filter.Accept {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for restrictive PacketFilter on host")
		}
		time.Sleep(50 * time.Millisecond)
	}

	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot:        "SER1",
		Executor:    "ci-box",
		Profile:     adbproto.ProfileFull,
		TTLSec:      300,
		OneShotExec: true,
		Transport:   tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("Acquire p2p: %v", err)
	}
	tk := grant.Ticket

	// 1. Peer OUTSIDE the tailnet ACL is refused even with a valid ticket & key.
	outDialCtx, outCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	outConn, outErr := outsiderPeer.Server().Dial(outDialCtx, "tcp", tk.DirectAddr)
	outCancel()
	if outErr == nil {
		_ = outConn.Close()
		t.Fatal("outsider peer outside tailnet ACL MUST be refused at tailnet layer")
	}

	// Establish direct UDP path on noTicketPeer first so host accepts it into
	// lease-ticket admission (positive control proving ACL admitted it!).
	snapNoTk, err := noTicketPeer.EnsureDirectUnderlay(ctx, tk.DirectAddr, tk.DirectNodeKey, 8*time.Second)
	if err != nil || !snapNoTk.IsDirect() {
		t.Fatalf("noTicketPeer direct discovery failed: snap=%+v err=%v", snapNoTk, err)
	}

	// 2. Peer INSIDE the tailnet ACL WITHOUT a valid lease ticket is refused above tsnet:
	cBadAdm, err := noTicketPeer.DialDirect(ctx, tk.DirectAddr)
	if err != nil {
		t.Fatalf("positive control: ACL-admitted peer should reach netstack port 7631: %v", err)
	}
	_ = tunnel.WriteDirectAdmission(ctx, cBadAdm, tunnel.DirectAdmissionHeader{
		Version: 1, LeaseID: "sl-nonexistent", Fence: 99, Channel: "mux-0", StreamID: 0,
	})
	_ = cBadAdm.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 16)
	if n, rerr := cBadAdm.Read(buf); rerr == nil && n > 0 {
		t.Fatalf("expected host to close connection with unknown lease_id, read %d bytes", n)
	}
	_ = cBadAdm.Close()

	_, wrongPriv, err := tunnel.GenerateEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	cWrongKey, err := noTicketPeer.DialDirect(ctx, tk.DirectAddr)
	if err != nil {
		t.Fatalf("dial noTicketPeer wrong-key: %v", err)
	}
	_ = tunnel.WriteDirectAdmission(ctx, cWrongKey, tunnel.DirectAdmissionHeader{
		Version: 1, LeaseID: tk.LeaseID, Fence: tk.Fence, Channel: "mux-0", StreamID: 0,
	})
	hsCtx, hsCancel := context.WithTimeout(ctx, 4*time.Second)
	_, hsErr := tunnel.HandshakeCallerConn(hsCtx, cWrongKey, tk, tunnel.CallerAuth{
		Ed25519Priv:     wrongPriv,
		ExpectedHostPub: env.daemon.HostPubKey(),
	}, "mux-0", 0, time.Now())
	hsCancel()
	_ = cWrongKey.Close()
	if hsErr == nil {
		t.Fatal("expected peer without matching lease ticket private key to be refused")
	}

	// 3. Authorized peer WITH the valid lease ticket STILL connects and works cleanly!
	sess, rep, err := rc.ConnectAutoTunnel(ctx, tk, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportP2P,
		Direct:         authCaller,
		DiscoveryBound: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("authorized caller with valid lease ticket failed after unauthorized probes: %v", err)
	}
	defer sess.Close()
	if rep.Selected != tunnel.TransportP2P || !rep.Underlay.IsDirect() {
		t.Fatalf("expected confirmed direct path for authorized caller, got %+v", rep)
	}
	if got := runShellEcho(t, sess, "acl-ticket-ok"); got != "acl-ticket-ok" {
		t.Fatalf("shell output = %q, want acl-ticket-ok", got)
	}
}

func TestDirectTsnetDisklessCallerZeroStateOrRelayConfined(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	// Subtest A (S6): Unenrolled diskless device-code callers are confined to
	// Goal 04 WSS relay at BOTH host grant and host direct admission:
	//   1. TransportP2P is refused at grant time with capability_unsupported.
	//   2. TransportAuto is confined to relay (empty DirectAddr/DirectNodeKey).
	//   3. Even a direct overlay dial presenting the diskless (lease_id, fence)
	//      is refused by host admission.
	if _, perr := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       env.brokerURL,
		TargetHost:      "host-1",
		ExpectedHostPub: env.daemon.HostPubKey(),
		Slot:            "SER1",
		Executor:        "ci-box",
		Profile:         adbproto.ProfileFull,
		TTLSec:          180,
		OneShotExec:     true,
		Transport:       tunnel.TransportP2P,
	}); perr == nil || envelope.As(perr).Code != envelope.CodeCapabilityUnsupported {
		t.Fatalf("expected diskless p2p device-code init to fail with capability_unsupported, got %v", perr)
	}

	ch1, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       env.brokerURL,
		TargetHost:      "host-1",
		ExpectedHostPub: env.daemon.HostPubKey(),
		Slot:            "SER1",
		Executor:        "ci-box",
		Profile:         adbproto.ProfileFull,
		TTLSec:          180,
		OneShotExec:     true,
		Transport:       tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode 1: %v", err)
	}
	defer ch1.Close()
	pa1, _, err := env.daemon.Approvals().IssuePrompt(ch1.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.daemon.Approve(provider.ApprovalOptions{
		RequestID:        ch1.RequestID,
		Code:             ch1.Code,
		PromptToken:      pa1.PromptToken,
		RequirePromptAck: true,
		Approver:         "owner",
	}); err != nil {
		t.Fatalf("Approve 1: %v", err)
	}
	tk1, err := ch1.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait 1: %v", err)
	}
	if !tk1.Diskless || tk1.DirectAddr != "" || tk1.DirectNodeKey != "" {
		t.Fatalf("host MUST confine diskless auto ticket to relay (empty direct fields), got Diskless=%v DirectAddr=%q DirectNodeKey=%q", tk1.Diskless, tk1.DirectAddr, tk1.DirectNodeKey)
	}

	// Attempt to bypass host confinement by dialing hostNode directly with the
	// live diskless (lease_id, fence): host admission MUST close/refuse it!
	probeNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-diskless-probe", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode probe: %v", err)
	}
	if snap, derr := probeNode.EnsureDirectUnderlay(ctx, env.hostNode.OverlayAddr(), env.hostNode.NodeKey(), 10*time.Second); derr != nil || !snap.IsDirect() {
		t.Fatalf("probe EnsureDirectUnderlay: snap=%+v err=%v", snap, derr)
	}
	rawProbe, err := probeNode.DialDirect(ctx, env.hostNode.OverlayAddr())
	if err != nil {
		t.Fatalf("probe DialDirect: %v", err)
	}
	_ = tunnel.WriteDirectAdmission(ctx, rawProbe, tunnel.DirectAdmissionHeader{
		Version: 1, LeaseID: tk1.LeaseID, Fence: tk1.Fence, Channel: "mux-0", StreamID: 0,
	})
	_ = rawProbe.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	if n, rerr := rawProbe.Read(b[:]); rerr == nil || n > 0 {
		_ = rawProbe.Close()
		t.Fatalf("host admission MUST refuse direct overlay dial for diskless lease, got n=%d err=%v", n, rerr)
	}
	_ = rawProbe.Close()
	_ = probeNode.Close()

	// Meanwhile, Goal 04 WSS relay works cleanly for the diskless lease!
	sessRelay, repRelay, err := ch1.ConnectAutoTunnel(ctx, tk1, tunnel.AutoTransportConfig{
		Mode:                tunnel.TransportAuto,
		AllowDisklessDirect: false,
	})
	if err != nil {
		t.Fatalf("diskless relay fallback failed: %v", err)
	}
	if repRelay.Selected != tunnel.TransportRelay || repRelay.FallbackReason != "diskless_caller_confined_to_relay" {
		t.Fatalf("unexpected diskless relay report: %+v", repRelay)
	}
	if got := runShellEcho(t, sessRelay, "diskless-relay"); got != "diskless-relay" {
		t.Fatalf("diskless relay shell = %q", got)
	}
	_ = sessRelay.Close()
	_, _ = ch1.Release(ctx, tk1)

	// Subtest B: An enrolled principal running an ephemeral/diskless tsnet
	// CallerNode (mem.Store + Ephemeral=true) succeeds over direct UDP, leaves
	// ZERO node state on disk after Close, and restarts with a brand-new NodeKey.
	rc := env.newRemoteClient(t)
	grant, err := rc.Acquire(ctx, "host-1", provider.SignedControlRequest{
		Slot: "SER1", Executor: "ci-box", Profile: adbproto.ProfileFull, TTLSec: 180, OneShotExec: true, Transport: tunnel.TransportAuto,
	})
	if err != nil {
		t.Fatalf("Acquire enrolled ephemeral: %v", err)
	}

	node1, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-ephemeral-enrolled", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode ephemeral 1: %v", err)
	}
	tempDir1 := node1.TempDir()
	nodeKey1 := node1.NodeKey()
	if tempDir1 == "" || nodeKey1 == "" {
		t.Fatalf("expected non-empty tempDir and nodeKey for ephemeral node")
	}

	sessDirect, repDirect, err := rc.ConnectAutoTunnel(ctx, grant.Ticket, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportAuto,
		Direct:         node1,
		DiscoveryBound: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ephemeral enrolled direct connect failed: %v", err)
	}
	if repDirect.Selected != tunnel.TransportP2P || !repDirect.Underlay.IsDirect() {
		t.Fatalf("expected direct path for enrolled ephemeral caller, got %+v", repDirect)
	}
	if got := runShellEcho(t, sessDirect, "ephemeral-direct"); got != "ephemeral-direct" {
		t.Fatalf("ephemeral direct shell = %q", got)
	}
	_ = sessDirect.Close()
	_, _ = rc.Release(ctx, "host-1", "SER1", grant.Ticket.LeaseID, grant.Ticket.Fence)
	if err := node1.Close(); err != nil {
		t.Fatalf("close node1: %v", err)
	}

	if _, err := os.Stat(tempDir1); !os.IsNotExist(err) {
		t.Fatalf("ephemeral tsnet dir %s still exists after Close: err=%v", tempDir1, err)
	}

	node2, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-ephemeral-enrolled", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode ephemeral 2: %v", err)
	}
	tempDir2 := node2.TempDir()
	nodeKey2 := node2.NodeKey()
	_ = node2.Close()
	if nodeKey2 == nodeKey1 {
		t.Fatalf("restarted ephemeral node reused previous NodeKey %s", nodeKey1)
	}
	if _, err := os.Stat(tempDir2); !os.IsNotExist(err) {
		t.Fatalf("restarted ephemeral tsnet dir %s still exists after Close: err=%v", tempDir2, err)
	}
}

func TestDirectTsnetSharedUIDRefusesBothDevToolsServices(t *testing.T) {
	env := setupControlledNetEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	if _, err := env.daemon.Store().EnrollExecutor(provider.ExecutorProfile{
		Name:      "shared-box",
		Trust:     isolation.TrustSharedUID,
		Slots:     []string{"SER1"},
		MaxTTLSec: 300,
		SharedUIDAck: &provider.SharedUIDAcknowledgement{
			AcknowledgedBy: "owner",
			AcknowledgedAt: time.Now().UTC().Format(time.RFC3339),
			Executor:       "shared-box",
			Slots:          []string{"SER1"},
			Audience:       isolation.SharedUIDAudience("shared-box"),
			Statement:      "Owner acknowledged shared_uid exposure.",
		},
	}); err != nil {
		t.Fatalf("EnrollExecutor shared-box: %v", err)
	}

	callerNode, err := tsnetdirect.StartCallerNode(ctx, tsnetdirect.NodeConfig{
		Hostname: "ds-shared-caller", ControlURL: env.controlURL, Ephemeral: true, Diskless: true,
	})
	if err != nil {
		t.Fatalf("StartCallerNode: %v", err)
	}
	defer callerNode.Close()

	// Enrolled principal requesting host-approved device-code grant on shared_uid
	// with TransportP2P (trust: shared_uid requires host approval even for enrolled principals).
	ch, err := provider.StartDeviceCode(ctx, provider.DeviceCodeRequest{
		BrokerURL:       env.brokerURL,
		TargetHost:      "host-1",
		ExpectedHostPub: env.daemon.HostPubKey(),
		Principal:       "alice",
		PrivKey:         env.callerPriv,
		Slot:            "SER1",
		Executor:        "shared-box",
		Profile:         adbproto.ProfileFull,
		TTLSec:          180,
		OneShotExec:     true,
		Transport:       tunnel.TransportP2P,
	})
	if err != nil {
		t.Fatalf("StartDeviceCode shared_uid: %v", err)
	}
	defer ch.Close()

	pa, _, err := env.daemon.Approvals().IssuePrompt(ch.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.daemon.Approve(provider.ApprovalOptions{
		RequestID:         ch.RequestID,
		Code:              ch.Code,
		PromptToken:       pa.PromptToken,
		RequirePromptAck:  true,
		Approver:          "owner",
		ConfirmFullRights: true,
	}); err != nil {
		t.Fatalf("Approve shared_uid: %v", err)
	}
	tk, err := ch.Wait(ctx)
	if err != nil {
		t.Fatalf("Wait shared_uid: %v", err)
	}
	if !tk.Capabilities.DenyDevTools || tk.Capabilities.AllowForward || tk.Capabilities.AllowReverse {
		t.Fatalf("shared_uid ticket capabilities must deny DevTools/forward/reverse: %+v", tk.Capabilities)
	}

	sess, rep, err := ch.ConnectAutoTunnel(ctx, tk, tunnel.AutoTransportConfig{
		Mode:           tunnel.TransportP2P,
		Direct:         callerNode,
		DiscoveryBound: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("ConnectAutoTunnel shared_uid p2p: %v", err)
	}
	defer func() {
		_ = sess.Close()
		_, _ = ch.Release(ctx, tk)
	}()

	if rep.Selected != tunnel.TransportP2P || !rep.Underlay.IsDirect() {
		t.Fatalf("expected direct UDP path for shared_uid test, got %+v", rep)
	}

	if got := runShellEcho(t, sess, "shared-direct-ok"); got != "shared-direct-ok" {
		t.Fatalf("positive control shell on shared_uid direct path = %q", got)
	}

	for _, svc := range []string{
		"localabstract:chrome_devtools_remote",
		"localabstract:webview_devtools_remote_4242",
	} {
		st, err := sess.OpenService(ctx, svc)
		if err == nil {
			_ = st.Close()
			t.Fatalf("service %q MUST be refused under shared_uid on direct path", svc)
		}
		if _, isDenied := adbproto.IsServiceNotAllowed(err); !isDenied && envelope.As(err).Code != envelope.CodeServiceNotAllowed {
			t.Fatalf("service %q expected service_not_allowed, got %v", svc, err)
		}
	}

	targets, err := sess.ListDevToolsTargets(ctx)
	if err == nil && len(targets) != 0 {
		t.Fatalf("ListDevToolsTargets MUST expose 0 targets under shared_uid on direct path, got %+v", targets)
	}
}

// TestDirectTsnetCLIE2ETransportReportAndEnvStrip proves S3 + S6 end-to-end
// through the real CLI `device-slot exec`:
//   - direct UDP path emits final sampled meta.transport via --transport-report <file>,
//     preserves pure child stdout and non-zero child exit code, and strips
//     TS_AUTHKEY / DEVICE_SLOT_TSNET_AUTH_KEY from the child environment;
//   - WSS fallback emits JSON report via --transport-report - on stderr with
//     selected="relay" and underlay.path="relay" without polluting child stdout.
func TestDirectTsnetCLIE2ETransportReportAndEnvStrip(t *testing.T) {
	env := setupControlledNetEnv(t, false)

	callerState := shortTempDir(t, "ds-cli-st-")
	callerHome := shortTempDir(t, "ds-cli-hm-")
	reportFile := filepath.Join(callerHome, "direct-report.json")
	hostPubB64 := base64.StdEncoding.EncodeToString(env.daemon.HostPubKey())

	// Enroll a caller identity via real CLI `auth login`.
	var loginOut, loginErr bytes.Buffer
	code := cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args:  []string{"auth", "login", "--principal", "cli-direct-user", "--json"},
		Home:  callerHome,
		Cwd:   callerHome,
		Getenv: func(k string) string {
			if k == "DEVICE_SLOT_STATE_DIR" {
				return callerState
			}
			return ""
		},
		Streams: envelope.Streams{Out: &loginOut, Err: &loginErr},
	})
	if code != 0 {
		t.Fatalf("auth login failed: code=%d out=%s err=%s", code, loginOut.String(), loginErr.String())
	}
	var loginEnv struct {
		Data struct {
			PubKey string `json:"pub_key"`
		} `json:"data"`
	}
	_ = json.Unmarshal(loginOut.Bytes(), &loginEnv)
	pubBytes, _ := base64.StdEncoding.DecodeString(loginEnv.Data.PubKey)
	if _, err := env.daemon.Store().EnrollPrincipal("cli-direct-user", ed25519.PublicKey(pubBytes), "owner"); err != nil {
		t.Fatal(err)
	}

	// 1. Real CLI `exec --transport auto --transport-report <file>` over direct UDP:
	//    child verifies TS_AUTHKEY & DEVICE_SLOT_TSNET_AUTH_KEY are stripped,
	//    prints clean stdout, and exits with status 7.
	var execOut, execErr bytes.Buffer
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + callerHome,
		"TS_AUTHKEY=secret-must-not-leak-1",
		"DEVICE_SLOT_TSNET_AUTH_KEY=secret-must-not-leak-2",
	}
	exitCode := cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args: []string{
			"exec",
			"--transport", "auto",
			"--broker", env.brokerURL,
			"--host", "host-1",
			"--host-pub", hostPubB64,
			"--slot", "SER1",
			"--executor", "ci-box",
			"--tsnet-control-url", env.controlURL,
			"--tsnet-ephemeral",
			"--direct-discovery-timeout", "10s",
			"--transport-report", reportFile,
			"--",
			"/bin/sh", "-c",
			`if [ -n "$TS_AUTHKEY" ] || [ -n "$DEVICE_SLOT_TSNET_AUTH_KEY" ]; then echo "LEAKED"; exit 99; fi; printf "pure-child-stdout:%s\n" "$ANDROID_SERIAL"; exit 7`,
		},
		Home:    callerHome,
		Cwd:     callerHome,
		Environ: func() []string { return append([]string(nil), baseEnv...) },
		Getenv: func(k string) string {
			switch k {
			case "PATH":
				return "/usr/bin:/bin"
			case "HOME":
				return callerHome
			case "DEVICE_SLOT_STATE_DIR":
				return callerState
			}
			return ""
		},
		Streams: envelope.Streams{Out: &execOut, Err: &execErr},
	})
	if exitCode != 7 {
		t.Fatalf("expected exact child exit 7, got %d (stdout=%q stderr=%q)", exitCode, execOut.String(), execErr.String())
	}
	if execOut.String() != "pure-child-stdout:SER1\n" {
		t.Fatalf("child stdout polluted: got %q", execOut.String())
	}
	rawRep, err := os.ReadFile(reportFile)
	if err != nil {
		t.Fatalf("read --transport-report file: %v", err)
	}
	var directMeta envelope.TransportMeta
	if err := json.Unmarshal(rawRep, &directMeta); err != nil {
		t.Fatalf("decode transport report: %v\n%s", err, string(rawRep))
	}
	if directMeta.Requested != "auto" || directMeta.Selected != "p2p" {
		t.Fatalf("unexpected direct report requested/selected: %+v", directMeta)
	}
	if directMeta.Underlay == nil || !directMeta.Underlay.Direct || directMeta.Underlay.CurAddr == "" || directMeta.Underlay.PeerRelay != "" {
		t.Fatalf("direct report missing underlay evidence: %+v", directMeta.Underlay)
	}
	if directMeta.SampleCount < 1 {
		t.Fatalf("direct report missing samples: %+v", directMeta)
	}

	// 2. Real CLI `exec --transport auto --transport-report -` falling back to
	//    Goal 04 WSS relay (no tsnet control URL configured): stdout stays pure,
	//    stderr receives one JSON transport_report event with selected="relay".
	var fbOut, fbErr bytes.Buffer
	exitCode = cli.Execute(cli.Build(), cli.Process{
		Argv0: "device-slot",
		Args: []string{
			"exec",
			"--transport", "auto",
			"--broker", env.brokerURL,
			"--host", "host-1",
			"--host-pub", hostPubB64,
			"--slot", "SER1",
			"--executor", "ci-box",
			"--transport-report", "-",
			"--",
			"/bin/sh", "-c", `printf "fallback-stdout:%s\n" "$ANDROID_SERIAL"`,
		},
		Home:    callerHome,
		Cwd:     callerHome,
		Environ: func() []string { return []string{"PATH=/usr/bin:/bin", "HOME=" + callerHome} },
		Getenv: func(k string) string {
			switch k {
			case "PATH":
				return "/usr/bin:/bin"
			case "HOME":
				return callerHome
			case "DEVICE_SLOT_STATE_DIR":
				return callerState
			}
			return ""
		},
		Streams: envelope.Streams{Out: &fbOut, Err: &fbErr},
	})
	if exitCode != 0 {
		t.Fatalf("fallback exec failed: exit=%d stdout=%q stderr=%q", exitCode, fbOut.String(), fbErr.String())
	}
	if fbOut.String() != "fallback-stdout:SER1\n" {
		t.Fatalf("fallback child stdout polluted: %q", fbOut.String())
	}
	var stderrEvent struct {
		Event     string                 `json:"event"`
		Transport envelope.TransportMeta `json:"transport"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(fbErr.Bytes()), &stderrEvent); err != nil {
		t.Fatalf("decode stderr transport_report: %v (raw=%q)", err, fbErr.String())
	}
	if stderrEvent.Event != "transport_report" || stderrEvent.Transport.Selected != "relay" || stderrEvent.Transport.Underlay == nil || stderrEvent.Transport.Underlay.Path != "relay" {
		t.Fatalf("unexpected fallback stderr report: %+v", stderrEvent)
	}
}

var _ = http.StatusOK
