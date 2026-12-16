package p2p_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"github.com/loaful/device-slot/internal/adbcap"
	"github.com/loaful/device-slot/internal/androidhost"
	"io"
	"net"
	"net/http/httptest"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/turn/v5"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- Disposable in-process pion/turn/v5 server over pion/vnet ---

type inspectingTURNServerConn struct {
	net.PacketConn
	allocateRequests   atomic.Int64
	createPermRequests atomic.Int64
	privatePermSeen    atomic.Int64
	dropCreatePerm     atomic.Bool
}

func (c *inspectingTURNServerConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err == nil && n >= 20 && (p[0]&0xC0) == 0 && binary.BigEndian.Uint32(p[4:8]) == 0x2112A442 {
			var msg stun.Message
			msg.Raw = append([]byte(nil), p[:n]...)
			if msg.Decode() == nil {
				if msg.Type.Method == stun.MethodAllocate && msg.Type.Class == stun.ClassRequest {
					c.allocateRequests.Add(1)
				}
				if msg.Type.Method == stun.MethodCreatePermission || msg.Type.Method == stun.MethodChannelBind || msg.Type.Method == stun.MethodSend {
					if msg.Type.Method == stun.MethodCreatePermission && msg.Type.Class == stun.ClassRequest {
						c.createPermRequests.Add(1)
						if c.dropCreatePerm.Load() {
							continue
						}
					}
					for _, a := range msg.Attributes {
						if a.Type == stun.AttrXORPeerAddress && len(a.Value) == 8 && a.Value[1] == 0x01 {
							ipBits := binary.BigEndian.Uint32(a.Value[4:8]) ^ 0x2112A442
							var ipBytes [4]byte
							binary.BigEndian.PutUint32(ipBytes[:], ipBits)
							peerIP := netip.AddrFrom4(ipBytes)
							if !p2p.IsPublicRoutableIPv4(peerIP) {
								c.privatePermSeen.Add(1)
							}
						}
					}
				}
			}
		}
		return n, addr, err
	}
}

type inProcessTURNServer struct {
	server             *turn.Server
	conn               *inspectingTURNServerConn
	activeAllocations  atomic.Int64
	allocationsCreated atomic.Int64
	allocationsDeleted atomic.Int64
}

func startInProcessVNetTURNServer(t *testing.T, turnNet transport.Net, turnIP string, turnPort int, secret string) *inProcessTURNServer {
	t.Helper()
	rawConn, err := turnNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(turnIP), Port: turnPort})
	if err != nil {
		t.Fatalf("listen in-process TURN %s:%d: %v", turnIP, turnPort, err)
	}
	insp := &inspectingTURNServerConn{PacketConn: rawConn}
	inst := &inProcessTURNServer{conn: insp}

	srv, err := turn.NewServer(turn.ServerConfig{
		Realm:         "device-slot.test",
		AuthHandler:   turn.LongTermTURNRESTAuthHandler(secret, testNoopLoggerFactory{}.NewLogger("turn")),
		LoggerFactory: testNoopLoggerFactory{},
		EventHandler: turn.EventHandler{
			OnAllocationCreated: func(_, _ net.Addr, _, _, _ string, _ net.Addr, _ int) {
				inst.allocationsCreated.Add(1)
				inst.activeAllocations.Add(1)
			},
			OnAllocationDeleted: func(_, _ net.Addr, _, _, _ string) {
				inst.allocationsDeleted.Add(1)
				inst.activeAllocations.Add(-1)
			},
		},
		PacketConnConfigs: []turn.PacketConnConfig{
			{
				PacketConn: insp,
				RelayAddressGenerator: &turn.RelayAddressGeneratorPortRange{
					RelayAddress: net.ParseIP(turnIP),
					Address:      turnIP,
					MinPort:      50000,
					MaxPort:      59999,
					Net:          turnNet,
				},
			},
		},
	})
	if err != nil {
		_ = rawConn.Close()
		t.Fatalf("turn.NewServer: %v", err)
	}
	inst.server = srv
	t.Cleanup(func() {
		_ = srv.Close()
		_ = rawConn.Close()
	})
	return inst
}

func (s *inProcessTURNServer) WaitActiveAllocationsZero(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.activeAllocations.Load() == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("TURN server leaked active allocations: active=%d created=%d deleted=%d",
		s.activeAllocations.Load(), s.allocationsCreated.Load(), s.allocationsDeleted.Load())
}

// buildVNetTURNTopology creates a realistic cross-network vnet topology:
//   - WAN router: 198.51.100.0/24
//   - Owner behind EIM/APDF NAT (10.20.0.0/24 -> WAN 198.51.100.20), host 10.20.0.2
//   - Caller behind Symmetric (ADPM/APDF) NAT (10.10.0.0/24 -> WAN 198.51.100.10), host 10.10.0.2
//     (or on WAN 198.51.100.11 when callerOnWAN=true)
//   - STUN server on WAN 198.51.100.30
//   - TURN server on WAN 198.51.100.50
type vnetTURNTopology struct {
	callerNet transport.Net
	hostNet   transport.Net
	stunNet   transport.Net
	turnNet   transport.Net
	wan       *vnet.Router
}

func buildVNetTURNTopology(
	t *testing.T,
	oneWayDelay time.Duration,
	callerOnWAN bool,
	wanFilter vnet.ChunkFilter,
) vnetTURNTopology {
	t.Helper()
	wan, err := vnet.NewRouter(&vnet.RouterConfig{
		CIDR:          "198.51.100.0/24",
		MinDelay:      oneWayDelay,
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if wanFilter != nil {
		wan.AddChunkFilter(wanFilter)
	}

	// Owner NAT: Endpoint-Independent Mapping, Address-and-Port-Dependent Filtering (spec F2/F8).
	ownerNAT, err := vnet.NewRouter(&vnet.RouterConfig{
		CIDR:      "10.20.0.0/24",
		StaticIPs: []string{"198.51.100.20"},
		NATType: &vnet.NATType{
			MappingBehavior:   vnet.EndpointIndependent,
			FilteringBehavior: vnet.EndpointAddrPortDependent,
		},
		LoggerFactory: testNoopLoggerFactory{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddRouter(ownerNAT); err != nil {
		t.Fatal(err)
	}
	rawHostNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.20.0.2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerNAT.AddNet(rawHostNet); err != nil {
		t.Fatal(err)
	}

	var rawCallerNet *vnet.Net
	if callerOnWAN {
		rawCallerNet, err = vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.11"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddNet(rawCallerNet); err != nil {
			t.Fatal(err)
		}
	} else {
		// Caller NAT: Symmetric (ADPM/APDF) — blocks every direct pair against Owner EIM/APDF (spec F8).
		callerNAT, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:      "10.10.0.0/24",
			StaticIPs: []string{"198.51.100.10"},
			NATType: &vnet.NATType{
				MappingBehavior:   vnet.EndpointAddrPortDependent,
				FilteringBehavior: vnet.EndpointAddrPortDependent,
			},
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddRouter(callerNAT); err != nil {
			t.Fatal(err)
		}
		rawCallerNet, err = vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.10.0.2"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := callerNAT.AddNet(rawCallerNet); err != nil {
			t.Fatal(err)
		}
	}

	rawStunNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawStunNet); err != nil {
		t.Fatal(err)
	}

	rawTurnNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.50"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(rawTurnNet); err != nil {
		t.Fatal(err)
	}

	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })

	return vnetTURNTopology{
		callerNet: wrapEphemeralVNet(rawCallerNet),
		hostNet:   wrapEphemeralVNet(rawHostNet),
		stunNet:   wrapEphemeralVNet(rawStunNet),
		turnNet:   wrapEphemeralVNet(rawTurnNet),
		wan:       wan,
	}
}

// pipeADBUpsDialer serves minimal ADB + shell:echo over in-memory net.Pipe.
func pipeADBUpsDialer(serial string) adbbridge.UpstreamDialer {
	return func(_ context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			selected := false
			for {
				req, err := adbproto.ReadMessage(server)
				if err != nil {
					return
				}
				if !selected {
					switch req {
					case "host:tport:serial:" + serial:
						_ = adbproto.WriteOKAYTransport(server, 1)
						selected = true
						continue
					case "host-serial:" + serial + ":get-state":
						_ = adbproto.WriteOKAYData(server, "device")
						return
					case "host-serial:" + serial + ":features":
						_ = adbproto.WriteOKAYData(server, "cmd,shell_v2")
						return
					default:
						_ = adbproto.WriteFAIL(server, "unexpected: "+req)
						return
					}
				}
				if cmd, ok := strings.CutPrefix(req, "shell:"); ok {
					_ = adbproto.WriteOKAY(server)
					_, _ = server.Write([]byte("turn-adb:" + cmd + "\n"))
					return
				}
				_ = adbproto.WriteFAIL(server, "unsupported: "+req)
				return
			}
		}()
		return client, nil
	}
}

func startVNetSTUNResponder(t *testing.T, stunNet transport.Net, stunIP string, stunPort int) {
	t.Helper()
	conn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(stunIP), Port: stunPort})
	if err != nil {
		t.Fatalf("listen fake STUN %s:%d: %v", stunIP, stunPort, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	startFakeSTUNServer(t, conn, 0, nil)
}

func makeVNetProvider(base transport.Net, lookupIP func(context.Context, string, string) ([]net.IP, error)) *p2p.Provider {
	return &p2p.Provider{
		NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
			cfg.BaseNet = base
			cfg.LookupIP = lookupIP
			return p2p.NewFilteredNet(cfg)
		},
	}
}

// --- Test 1 (DONE WHEN): turn_udp E2E + screen bytes + ADB round trip + confirmed release + freed allocation ---

// turnE2EHEDelay is the Caller's Happy Eyeballs delay in
// TestTurnUDPE2EScreenADBAndAllocationFreed: off for the machinery test,
// the production default (0) for the X5 row.
var turnE2EHEDelay time.Duration = -1

// turnE2EWantRelay runs the race with the fast loopback relay, which is
// Host-confirmed before TURN.
var turnE2EWantRelay bool

// A relay that wins the Happy Eyeballs race frees the TURN allocation the
// owner made for it.
func TestTurnUDPAllocationFreedWhenRelayWins(t *testing.T) {
	turnE2EHEDelay, turnE2EWantRelay = 0, true
	defer func() { turnE2EHEDelay, turnE2EWantRelay = -1, false }()
	TestTurnUDPE2EScreenADBAndAllocationFreed(t)
}

// x5RelaySetup is the X5 profile's relay WS setup time: slower than the
// vnet TURN path (about 2.1 s), so TURN is Host-confirmed first.
const x5RelaySetup = 2 * time.Second

// x5CommitMax is the spec §13 X5 bound (TTFF <= 3.5 s with turn_udp first),
// applied to the commit and to the first screen frame.
const x5CommitMax = 3500 * time.Millisecond

// X5 (spec §13): direct UDP pairs blocked, owner TURN/UDP configured, auto
// mode, production Happy Eyeballs, and a relay slower than TURN: turn_udp is
// the first committed path within 3.5 s (the relay attempt started at
// 700 ms is dropped), and the allocation is freed. Zero TURN
// allocations under forced direct is
// TestTurnUDPZeroAllocationsAndZeroCredReadsUnderForcedModes.
func TestX5TurnUDPFirstUnderHappyEyeballs(t *testing.T) {
	turnE2EHEDelay = 0
	defer func() { turnE2EHEDelay = -1 }()
	TestTurnUDPE2EScreenADBAndAllocationFreed(t)
}

func TestTurnUDPE2EScreenADBAndAllocationFreed(t *testing.T) {
	const (
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		turnSecret = "test-turn-secret-e2e-1"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
		serial     = "R3CT-TURN-01"
	)

	// Block any direct Owner WAN <-> Caller WAN UDP so every direct pair fails
	// and traffic MUST traverse the in-process TURN server.
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, func(c vnet.Chunk) bool {
		src := c.SourceAddr().String()
		dst := c.DestinationAddr().String()
		if (strings.HasPrefix(src, "198.51.100.10:") && strings.HasPrefix(dst, "198.51.100.20:")) ||
			(strings.HasPrefix(src, "198.51.100.20:") && strings.HasPrefix(dst, "198.51.100.10:")) {
			return false
		}
		return true
	})
	startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
	turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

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
	stateDir := shortP2PDir(t, "ds-turn-e2e-")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo turn-ok", lend.CallerOfferOptions{
		Transport: lend.TransportAuto,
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
		bootCh <- bootOut{res: br, err: berr}
	}()
	select {
	case <-waiting:
	case <-ctx.Done():
		t.Fatal("timed out waiting for offer")
	}

	var (
		relayDials        atomic.Int64
		screenCapObserved atomic.Value
		screenBytesMoved  atomic.Int64
		ownerFNet         atomic.Pointer[p2p.FilteredNet]
	)
	callerProv := makeVNetProvider(topo.callerNet, nil)
	hostProv := makeVNetProvider(topo.hostNet, nil)
	hostProv.OnFilteredNetCreated = func(role string, fn *p2p.FilteredNet) {
		if role == "host" {
			ownerFNet.Store(fn)
		}
	}

	type workerOut struct {
		res lend.WorkerResult
		err error
	}
	workerCh := make(chan workerOut, 1)
	ownerSTUN := true
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			Transport:         lend.TransportAuto,
			STUN:              &ownerSTUN,
			STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
			},
			Direct: hostProv,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Serial:      serial,
					State:       "device",
					Model:       "Pixel_TURN",
					TransportID: 1,
					Props:       map[string]string{"model": "Pixel_TURN", "transport_id": "1"},
				}}, nil
			},
			DialUpstream: pipeADBUpsDialer(serial),
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopLendControl{}, nil
			},
			Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:      lend.ActionGrant,
					Serial:      serial,
					TransportID: 1,
					Rights:      lend.RightsDebug,
					TTL:         2 * time.Minute,
				}, nil
			}),
			ScreenHandler: func(_ context.Context, lane *tunnel.ScreenLane, _ *tunnel.ScreenBudget) error {
				screenCapObserved.Store([3]int{lane.MaxSize, lane.MaxFPS, lane.VideoBitRate})
				// Send encrypted screen payload across the dedicated QUIC screen video stream,
				// and echo an encrypted input frame back.
				payload := bytes.Repeat([]byte("H264-TURN-FRAME-"), 256)
				if _, werr := lane.Video.Write(payload); werr != nil {
					return werr
				}
				screenBytesMoved.Add(int64(len(payload)))
				buf := make([]byte, 64)
				n, rerr := lane.Input.Read(buf)
				if rerr != nil {
					return rerr
				}
				_, _ = lane.Input.Write(buf[:n])
				return nil
			},
			OwnerName: "owner",
		})
		workerCh <- workerOut{res: res, err: werr}
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("caller bootstrap: %v", bo.err)
	}
	tk := bo.res.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC()), time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)
	rawDialer, err := lend.NewLendDataDialer(brokerURL, bo.res.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	countingDialer := tunnel.DataChannelDialer(func(dctx context.Context, leaseID, channel, role string) (*websocket.Conn, error) {
		relayDials.Add(1)
		if turnE2EHEDelay >= 0 && !turnE2EWantRelay {
			// X5 profile: the relay WS setup is slower than TURN (spec §13).
			select {
			case <-time.After(x5RelaySetup):
			case <-dctx.Done():
				return nil, dctx.Err()
			}
		}
		return rawDialer(dctx, leaseID, channel, role)
	})

	negStart := time.Now()
	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay:     turnE2EHEDelay, // off: the direct/TURN machinery; X5 runs the race
		Boot:                   bo.res,
		Secret:                 sec,
		DataDialer:             countingDialer,
		Direct:                 callerProv,
		STUNURI:                fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
		DirectTimeout:          6 * time.Second,
		DirectHandshakeTimeout: 3 * time.Second,
		LeaseDL:                leaseDL,
		CtlDL:                  ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession over TURN failed: %v", err)
	}
	if turnE2EWantRelay {
		// The Happy Eyeballs relay was Host-confirmed first: the TURN
		// allocation the owner made for the race is freed with it.
		if sess.Path() != tunnel.PathRelay {
			_ = sess.Close()
			t.Fatalf("caller committed path = %q, want relay (fast relay profile)", sess.Path())
		}
		rs := adbcap.NewRemoteSessionWithOptions(tk, sess, adbcap.RemoteSessionOptions{})
		relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
		if err := rs.NotifyCallerReleased(relCtx, "done"); err != nil {
			relCancel()
			t.Fatalf("NotifyCallerReleased over relay: %v", err)
		}
		relCancel()
		_ = rs.Close()
		if wo := <-workerCh; wo.err != nil {
			t.Fatalf("RunWorker: %v", wo.err)
		}
		turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
		if turnSrv.allocationsCreated.Load() < 1 || turnSrv.allocationsDeleted.Load() != turnSrv.allocationsCreated.Load() {
			t.Fatalf("relay won: TURN allocations created=%d deleted=%d, want >=1 and all freed",
				turnSrv.allocationsCreated.Load(), turnSrv.allocationsDeleted.Load())
		}
		t.Logf("relay won the race; %d TURN allocation(s) freed", turnSrv.allocationsDeleted.Load())
		return
	}
	if sess.Path() != tunnel.PathTurnUDP {
		_ = sess.Close()
		t.Fatalf("caller committed path = %q, want %q", sess.Path(), tunnel.PathTurnUDP)
	}
	if relayDials.Load() != 0 && turnE2EHEDelay < 0 {
		_ = sess.Close()
		t.Fatalf("expected 0 WS relay dials on turn_udp commit, got %d", relayDials.Load())
	}
	if d := time.Since(negStart); turnE2EHEDelay >= 0 {
		// X5: TURN Host-confirmed before the Happy Eyeballs relay.
		if d > x5CommitMax {
			_ = sess.Close()
			t.Fatalf("X5: turn_udp committed %v after Accept, want <= %v", d, x5CommitMax)
		}
		t.Logf("X5: turn_udp committed %v after Accept (production Happy Eyeballs %v)", d, lend.DefaultHappyEyeballsDelay)
	}

	rs := adbcap.NewRemoteSessionWithOptions(tk, sess, adbcap.RemoteSessionOptions{
		RelayScreen: tunnel.NewCallerRelayScreenAttacher(countingDialer, tk, &tunnel.CallerAuth{
			ExpectedHostPub:    bo.res.Grant.HostPubKey,
			DisklessX25519Priv: sec.CallerDataPriv,
			CheckDeadline:      leaseDL.Check,
		}),
	})

	// 1. Move encrypted screen bytes over the dedicated QUIC screen lane AND
	// verify turn_udp clamps encoder to the relay ceiling (1024/20/1Mbps), NOT direct (1920/60/8Mbps)!
	screenLane, err := rs.OpenScreen(ctx, tunnel.ScreenOpenRequest{
		MaxSize:      1920,
		MaxFPS:       60,
		VideoBitRate: 8_000_000,
	})
	if err != nil {
		t.Fatalf("OpenScreen over turn_udp: %v", err)
	}
	if screenLane.MaxSize != 1024 || screenLane.MaxFPS != 20 || screenLane.VideoBitRate != 1_000_000 {
		t.Fatalf("turn_udp screen encoder cap = (%d,%d,%d), want relay cap (1024,20,1000000)",
			screenLane.MaxSize, screenLane.MaxFPS, screenLane.VideoBitRate)
	}
	if !screenLane.UsesRelayEncoderCap() || screenLane.IsRelay() {
		t.Fatalf("turn_udp ScreenLane flags unexpected: IsRelay=%v UsesRelayEncoderCap=%v Path=%q",
			screenLane.IsRelay(), screenLane.UsesRelayEncoderCap(), screenLane.Path)
	}
	wantPayload := bytes.Repeat([]byte("H264-TURN-FRAME-"), 256)
	gotPayload := make([]byte, len(wantPayload))
	if _, err := io.ReadFull(screenLane.Video, gotPayload); err != nil {
		t.Fatalf("read encrypted screen bytes over turn_udp: %v", err)
	}
	if !bytes.Equal(gotPayload, wantPayload) {
		t.Fatalf("screen payload corrupted over turn_udp")
	}
	if ttff := time.Since(negStart); turnE2EHEDelay >= 0 {
		// X5 gates TTFF (codex S2-14): Accept to the first screen frame over
		// turn_udp, the first committed path; ADB work follows the frame.
		if ttff > x5CommitMax {
			t.Fatalf("X5: first screen frame %v after Accept over turn_udp, want <= %v", ttff, x5CommitMax)
		}
		t.Logf("X5: first screen frame %v after Accept over turn_udp", ttff)
	}
	if _, err := screenLane.Input.Write([]byte("tap:500,500")); err != nil {
		t.Fatalf("write encrypted screen input over turn_udp: %v", err)
	}
	ackBuf := make([]byte, len("tap:500,500"))
	if _, err := io.ReadFull(screenLane.Input, ackBuf); err != nil {
		t.Fatalf("read encrypted screen input echo over turn_udp: %v", err)
	}
	_ = screenLane.Close()

	// 2. Move an ADB round trip end to end through the TURN/UDP QUIC tunnel.
	adbSt, err := rs.OpenService(ctx, "shell:echo turn-adb-ok")
	if err != nil {
		t.Fatalf("ADB OpenService over turn_udp: %v", err)
	}
	adbOut, err := io.ReadAll(adbSt)
	_ = adbSt.Close()
	if err != nil {
		t.Fatalf("read ADB response over turn_udp: %v", err)
	}
	if string(adbOut) != "turn-adb:echo turn-adb-ok\n" {
		t.Fatalf("ADB output over turn_udp = %q, want %q", string(adbOut), "turn-adb:echo turn-adb-ok\n")
	}

	// 3. Confirmed release + clean teardown.
	relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
	if err := rs.NotifyCallerReleased(relCtx, "done"); err != nil {
		relCancel()
		t.Fatalf("NotifyCallerReleased unconfirmed over turn_udp: %v", err)
	}
	relCancel()
	_ = rs.Close()
	callerRep := rs.CloseReport()

	wo := <-workerCh
	if wo.err != nil {
		t.Fatalf("RunWorker over turn_udp: %v", wo.err)
	}

	// 4. Verify TURN allocation is cleanly freed back to 0!
	turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
	if turnSrv.allocationsCreated.Load() < 1 || turnSrv.allocationsDeleted.Load() < 1 {
		t.Fatalf("expected >=1 TURN allocation created and deleted, got created=%d deleted=%d",
			turnSrv.allocationsCreated.Load(), turnSrv.allocationsDeleted.Load())
	}
	if turnSrv.conn.privatePermSeen.Load() != 0 {
		t.Fatalf("TURN server saw %d private-peer permissions/indications, want 0", turnSrv.conn.privatePermSeen.Load())
	}

	// 5. Verify path, screen cap, attribution, and history.
	if wo.res.Path != string(tunnel.PathTurnUDP) || callerRep.Path != tunnel.PathTurnUDP {
		t.Fatalf("paths = (owner=%q, caller=%q), want turn_udp", wo.res.Path, callerRep.Path)
	}
	if wo.res.TerminalCause != lend.CauseCallerReleased || callerRep.Cause != tunnel.CauseCallerReleased {
		t.Fatalf("causes = (owner=%q, caller=%q), want caller_released", wo.res.TerminalCause, callerRep.Cause)
	}
	if obs, ok := screenCapObserved.Load().([3]int); !ok || obs != [3]int{1024, 20, 1_000_000} {
		t.Fatalf("host ScreenHandler observed cap %v, want [1024 20 1000000]", obs)
	}
	if wo.res.OwnerAttribution == nil || wo.res.OwnerAttribution.SelectedPair.LocalType != tunnel.CandidateTypeRelay {
		t.Fatalf("owner attribution missing local_type=relay: %+v", wo.res.OwnerAttribution)
	}
	if wo.res.OwnerAttribution.Candidates.Collected.IPv4.Relay < 1 || wo.res.OwnerAttribution.Candidates.Sent.IPv4.Relay < 1 {
		t.Fatalf("owner attribution missing relay candidate counts: %+v", wo.res.OwnerAttribution.Candidates)
	}
	if callerRep.Attribution == nil || callerRep.Attribution.SelectedPair.RemoteType != tunnel.CandidateTypeRelay {
		t.Fatalf("caller attribution missing remote_type=relay: %+v", callerRep.Attribution)
	}
	if fn := ownerFNet.Load(); fn != nil {
		// Owner attempted to pair local relay with Caller's private 10.10.0.2 host -> blocked!
		t.Logf("owner TURN stats: alloc_reqs=%d private_peers_blocked=%d", fn.TURNAllocRequests(), fn.TURNPrivatePeersBlocked())
	}
	_ = screen.PathTurnUDP
}

// --- Test 2 (DONE WHEN): WS fallbacks (host-only NAT Caller, all UDP blocked) + public-host --no-stun Caller STILL commits turn_udp + private/CGNAT guard ---

func TestTurnUDPWSFallbacksAndPublicHostNoSTUN(t *testing.T) {
	const (
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		turnSecret = "test-turn-secret-fb-2"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
	)

	t.Run("private_and_cgnat_remote_guard_unit", func(t *testing.T) {
		blocked := []string{
			"10.0.0.1", "10.255.255.254",
			"172.16.0.1", "172.31.255.254",
			"192.168.0.1", "192.168.1.42",
			"100.64.0.1", "100.100.100.200", "100.127.255.254",
			"127.0.0.1", "169.254.169.254", "198.18.0.1", "0.0.0.0", "224.0.0.1",
		}
		for _, ip := range blocked {
			if p2p.IsPublicRoutableIPv4(netip.MustParseAddr(ip)) {
				t.Errorf("IsPublicRoutableIPv4(%q) = true, want false", ip)
			}
		}
		allowed := []string{"198.51.100.10", "203.0.113.7", "1.1.1.1", "8.8.8.8"}
		for _, ip := range allowed {
			if !p2p.IsPublicRoutableIPv4(netip.MustParseAddr(ip)) {
				t.Errorf("IsPublicRoutableIPv4(%q) = false, want true", ip)
			}
		}
	})

	runScenario := func(t *testing.T, callerOnWAN, disableCallerSTUN, blockAllUDP bool) (tunnel.PathKind, tunnel.PathKind, tunnel.FallbackReason, *inProcessTURNServer, int64) {
		t.Helper()
		topo := buildVNetTURNTopology(t, 5*time.Millisecond, callerOnWAN, func(c vnet.Chunk) bool {
			if blockAllUDP {
				return false
			}
			src := c.SourceAddr().String()
			dst := c.DestinationAddr().String()
			// Block direct Caller <-> Owner UDP so only TURN or WS relay can connect.
			if (strings.HasPrefix(src, "198.51.100.10:") || strings.HasPrefix(src, "198.51.100.11:")) &&
				strings.HasPrefix(dst, "198.51.100.20:") {
				return false
			}
			if strings.HasPrefix(src, "198.51.100.20:") &&
				(strings.HasPrefix(dst, "198.51.100.10:") || strings.HasPrefix(dst, "198.51.100.11:")) {
				return false
			}
			return true
		})
		startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
		turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, !disableCallerSTUN, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		callerProv := makeVNetProvider(topo.callerNet, nil)
		hostProv := makeVNetProvider(topo.hostNet, nil)

		type hRes struct {
			res lend.HostNegotiateResult
			err error
		}
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
				STUNGatherTimeout: 400 * time.Millisecond,
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				DirectWaitCap: 12 * time.Second,
				LeaseDL:       bp.leaseDL,
				CtlDL:         bp.ctlDL,
			})
			hCh <- hRes{res: r, err: err}
		}()

		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			STUNGatherTimeout:  400 * time.Millisecond,
			DisableSTUN:        disableCallerSTUN,
			DirectTimeout:      3500 * time.Millisecond,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession: %v", err)
		}
		ho := <-hCh
		if ho.err != nil {
			_ = cSess.Close()
			t.Fatalf("NegotiateHostSession: %v", ho.err)
		}
		cPath := cSess.Path()
		hPath := ho.res.Session.Path()
		fb := ho.res.FallbackReason
		_ = cSess.Close()
		_ = ho.res.Session.Close()
		turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
		return cPath, hPath, fb, turnSrv, bp.relayDials.Load()
	}

	// (a) Host-only (--no-stun) Caller behind NAT (only private 10.10.0.2 host) -> commits WS relay with 0 private perms at TURN!
	t.Run("nat_caller_no_stun_falls_back_to_ws_relay", func(t *testing.T) {
		cPath, hPath, fb, turnSrv, relayDials := runScenario(t, false, true, false)
		if cPath != tunnel.PathRelay || hPath != tunnel.PathRelay {
			t.Fatalf("paths = (%q,%q), want (relay,relay)", cPath, hPath)
		}
		if relayDials == 0 {
			t.Fatal("expected WS relay dials on fallback")
		}
		if turnSrv.conn.privatePermSeen.Load() != 0 {
			t.Fatalf("TURN server saw %d private-peer permissions, want 0", turnSrv.conn.privatePermSeen.Load())
		}
		t.Logf("NAT caller --no-stun fallback: path=%s fb=%s allocs=%d", cPath, fb, turnSrv.allocationsCreated.Load())
	})

	// (b) Public-host Caller with --no-stun -> STILL commits turn_udp (--no-stun alone does NOT force WS)!
	t.Run("public_host_caller_no_stun_commits_turn_udp", func(t *testing.T) {
		cPath, hPath, _, turnSrv, relayDials := runScenario(t, true, true, false)
		if cPath != tunnel.PathTurnUDP || hPath != tunnel.PathTurnUDP {
			t.Fatalf("public-host --no-stun paths = (%q,%q), want (turn_udp,turn_udp)", cPath, hPath)
		}
		if relayDials != 0 {
			t.Fatalf("expected 0 WS relay dials for public-host --no-stun turn_udp, got %d", relayDials)
		}
		if turnSrv.conn.privatePermSeen.Load() != 0 {
			t.Fatalf("TURN server saw %d private-peer permissions, want 0", turnSrv.conn.privatePermSeen.Load())
		}
	})

	// (c) All UDP blocked -> commits WS relay cleanly.
	t.Run("all_udp_blocked_falls_back_to_ws_relay", func(t *testing.T) {
		cPath, hPath, fb, turnSrv, relayDials := runScenario(t, false, false, true)
		if cPath != tunnel.PathRelay || hPath != tunnel.PathRelay {
			t.Fatalf("all-UDP-blocked paths = (%q,%q), want (relay,relay)", cPath, hPath)
		}
		if relayDials == 0 {
			t.Fatal("expected WS relay dials when all UDP blocked")
		}
		if turnSrv.allocationsCreated.Load() != 0 {
			t.Fatalf("expected 0 allocations created when all UDP blocked, got %d", turnSrv.allocationsCreated.Load())
		}
		t.Logf("all UDP blocked fallback: path=%s fb=%s", cPath, fb)
	})
}

// --- Test 3 (DONE WHEN): Zero TURN allocations under forced relay & forced direct, zero credential reads under forced relay ---

func TestTurnUDPZeroAllocationsAndZeroCredReadsUnderForcedModes(t *testing.T) {
	const (
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		turnSecret = "test-turn-secret-forced-3"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
	)

	// Subtest A: forced relay -> 0 ICE, 0 credential reads, 0 allocations.
	t.Run("forced_relay", func(t *testing.T) {
		topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
		startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
		turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportRelay, lend.TransportRelay, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var credReads, fnetCreated atomic.Int64
		callerProv := makeVNetProvider(topo.callerNet, nil)
		hostProv := makeVNetProvider(topo.hostNet, nil)
		hostProv.OnFilteredNetCreated = func(string, *p2p.FilteredNet) { fnetCreated.Add(1) }

		type hRes struct {
			sess *tunnel.Session
			err  error
		}
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					credReads.Add(1)
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				LeaseDL: bp.leaseDL,
				CtlDL:   bp.ctlDL,
			})
			hCh <- hRes{sess: r.Session, err: err}
		}()
		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			hr := <-hCh
			if hr.sess != nil {
				_ = hr.sess.Close()
			}
			t.Fatalf("caller forced relay: %v", err)
		}
		if cSess.Path() != tunnel.PathRelay {
			_ = cSess.Close()
			hr := <-hCh
			if hr.sess != nil {
				_ = hr.sess.Close()
			}
			t.Fatalf("forced relay path = %q, want relay", cSess.Path())
		}
		_ = cSess.Close()
		hr := <-hCh
		if hr.sess != nil {
			_ = hr.sess.Close()
		}
		if hr.err != nil {
			t.Fatalf("host forced relay: %v", hr.err)
		}
		if credReads.Load() != 0 {
			t.Fatalf("forced relay performed %d TURN credential reads, want 0", credReads.Load())
		}
		if fnetCreated.Load() != 0 {
			t.Fatalf("forced relay constructed %d FilteredNets, want 0", fnetCreated.Load())
		}
		if turnSrv.allocationsCreated.Load() != 0 || turnSrv.conn.allocateRequests.Load() != 0 {
			t.Fatalf("forced relay sent TURN Allocate: created=%d reqs=%d, want 0",
				turnSrv.allocationsCreated.Load(), turnSrv.conn.allocateRequests.Load())
		}
	})

	// Subtest B: forced direct -> 0 TURN allocations & 0 credential reads!
	t.Run("forced_direct", func(t *testing.T) {
		topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
		startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
		turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		var credReads atomic.Int64
		callerProv := makeVNetProvider(topo.callerNet, nil)
		hostProv := makeVNetProvider(topo.hostNet, nil)

		type hRes struct {
			sess *tunnel.Session
			err  error
		}
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					credReads.Add(1)
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				LeaseDL: bp.leaseDL,
				CtlDL:   bp.ctlDL,
			})
			hCh <- hRes{sess: r.Session, err: err}
		}()
		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			DirectTimeout:      4 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			hr := <-hCh
			if hr.sess != nil {
				_ = hr.sess.Close()
			}
			t.Fatalf("caller forced direct: %v", err)
		}
		if cSess.Path() != tunnel.PathDirectP2P {
			_ = cSess.Close()
			hr := <-hCh
			if hr.sess != nil {
				_ = hr.sess.Close()
			}
			t.Fatalf("forced direct path = %q, want direct_p2p", cSess.Path())
		}
		_ = cSess.Close()
		hr := <-hCh
		if hr.sess != nil {
			_ = hr.sess.Close()
		}
		if hr.err != nil {
			t.Fatalf("host forced direct: %v", hr.err)
		}
		if credReads.Load() != 0 {
			t.Fatalf("forced direct performed %d TURN credential reads, want 0", credReads.Load())
		}
		if turnSrv.allocationsCreated.Load() != 0 || turnSrv.conn.allocateRequests.Load() != 0 {
			t.Fatalf("forced direct made TURN allocations: created=%d reqs=%d, want 0",
				turnSrv.allocationsCreated.Load(), turnSrv.conn.allocateRequests.Load())
		}
	})
}

// --- Test 4 (DONE WHEN): Invalid peer pin over TURN path aborts with CodeApprovalBindingFailed and NEVER downgrades ---

func TestTurnUDPInvalidPeerPinAbortsNeverDowngrades(t *testing.T) {
	const (
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		turnSecret = "test-turn-secret-pin-4"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
	)

	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, func(c vnet.Chunk) bool {
		src := c.SourceAddr().String()
		dst := c.DestinationAddr().String()
		if (strings.HasPrefix(src, "198.51.100.10:") && strings.HasPrefix(dst, "198.51.100.20:")) ||
			(strings.HasPrefix(src, "198.51.100.20:") && strings.HasPrefix(dst, "198.51.100.10:")) {
			return false
		}
		return true
	})
	startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
	turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Replace Caller's expected Host Ed25519 pin with a wrong key so QUIC TLS 1.3
	// fails pin verification right over the selected TURN/UDP relay pair.
	wrongPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	bp.callerBoot.Grant.HostPubKey = wrongPub

	callerProv := makeVNetProvider(topo.callerNet, nil)
	hostProv := makeVNetProvider(topo.hostNet, nil)

	type hOut struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hOut, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
			},
			DirectWaitCap: 10 * time.Second,
			LeaseDL:       bp.leaseDL,
			CtlDL:         bp.ctlDL,
		})
		if r.Session != nil {
			_ = r.Session.Close()
		}
		hCh <- hOut{res: r, err: err}
	}()

	cSess, cerr := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay:     -1, // direct/TURN machinery under test; the race has its own rows
		Boot:                   bp.callerBoot,
		Secret:                 bp.callerSecret,
		DataDialer:             bp.dataDialer,
		Direct:                 callerProv,
		STUNURI:                fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
		DirectTimeout:          6 * time.Second,
		DirectHandshakeTimeout: 3 * time.Second,
		LeaseDL:                bp.leaseDL,
		CtlDL:                  bp.ctlDL,
	})
	if cSess != nil {
		_ = cSess.Close()
	}
	if cerr == nil {
		t.Fatal("expected invalid peer pin over TURN to abort, got nil error")
	}
	if got := envelope.As(cerr).Code; got != envelope.CodeApprovalBindingFailed {
		t.Fatalf("caller error code = %q (err=%v), want %q", got, cerr, envelope.CodeApprovalBindingFailed)
	}

	ho := <-hCh
	if ho.err == nil {
		t.Fatal("expected host to abort on peer pin failure over TURN, got nil")
	}
	if bp.relayDials.Load() != 0 {
		t.Fatalf("invalid peer pin over TURN downgraded to WS relay (%d dials), want 0", bp.relayDials.Load())
	}
	turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
}

// --- Test 5 (DONE WHEN): S2 evidence — LAN Allocate count + late-direct race past RelayAcceptanceMinWait (2 s) ---

func TestTurnUDPS2EvidenceLANAllocCountAndLateDirectRace(t *testing.T) {
	const (
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		turnSecret = "test-turn-secret-s2-5"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
	)

	// (a) LAN direct setup with TURN configured (S2 single-pass):
	// Owner (10.20.0.2) and Caller (10.20.0.3) on the SAME LAN 10.20.0.0/24
	// behind Owner NAT -> WAN TURN server at 198.51.100.50:3478.
	t.Run("s2_lan_direct_allocate_count", func(t *testing.T) {
		wan, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:          "198.51.100.0/24",
			MinDelay:      2 * time.Millisecond,
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		lan, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:      "10.20.0.0/24",
			StaticIPs: []string{"198.51.100.20"},
			NATType: &vnet.NATType{
				MappingBehavior:   vnet.EndpointIndependent,
				FilteringBehavior: vnet.EndpointIndependent,
			},
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddRouter(lan); err != nil {
			t.Fatal(err)
		}
		rawHost, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.20.0.2"}})
		if err != nil {
			t.Fatal(err)
		}
		rawCaller, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.20.0.3"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := lan.AddNet(rawHost); err != nil {
			t.Fatal(err)
		}
		if err := lan.AddNet(rawCaller); err != nil {
			t.Fatal(err)
		}
		rawTurn, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"198.51.100.50"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddNet(rawTurn); err != nil {
			t.Fatal(err)
		}
		if err := wan.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wan.Stop() })

		turnSrv := startInProcessVNetTURNServer(t, wrapEphemeralVNet(rawTurn), turnIP, turnPort, turnSecret)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, false, false)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		callerProv := makeVNetProvider(wrapEphemeralVNet(rawCaller), nil)
		hostProv := makeVNetProvider(wrapEphemeralVNet(rawHost), nil)

		start := time.Now()
		type hRes struct {
			res lend.HostNegotiateResult
			err error
		}
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				LeaseDL: bp.leaseDL,
				CtlDL:   bp.ctlDL,
			})
			hCh <- hRes{res: r, err: err}
		}()
		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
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
			t.Fatalf("LAN negotiate: %v", err)
		}
		ho := <-hCh
		if ho.err != nil {
			_ = cSess.Close()
			t.Fatalf("LAN host negotiate: %v", ho.err)
		}
		elapsed := time.Since(start)
		if cSess.Path() != tunnel.PathDirectLAN || ho.res.Session.Path() != tunnel.PathDirectLAN {
			t.Fatalf("LAN paths = (%q,%q), want (direct_lan,direct_lan)", cSess.Path(), ho.res.Session.Path())
		}
		// Give any in-flight gather goroutine a short beat before sampling counts.
		time.Sleep(50 * time.Millisecond)
		allocReqs := turnSrv.conn.allocateRequests.Load()
		allocsCreated := turnSrv.allocationsCreated.Load()

		_ = cSess.Close()
		_ = ho.res.Session.Close()
		turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)

		t.Logf("S2_EVIDENCE_LAN: path=%s elapsed_ms=%d turn_allocate_requests=%d turn_allocations_created=%d",
			cSess.Path(), elapsed.Milliseconds(), allocReqs, allocsCreated)
	})

	// (b) Late-direct race: direct UDP between Caller (198.51.100.11) and Owner
	// (198.51.100.20) is blocked for the first 2.6 s (past RelayAcceptanceMinWait = 2 s)
	// while TURN is immediately reachable -> record which path wins & timing!
	t.Run("s2_late_direct_race_past_2s_vs_under_2s", func(t *testing.T) {
		runDelayedDirect := func(t *testing.T, directBlockDur time.Duration) (tunnel.PathKind, time.Duration) {
			t.Helper()
			var allowDirectAfter atomic.Int64
			allowDirectAfter.Store(time.Now().Add(directBlockDur).UnixNano())
			topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, func(c vnet.Chunk) bool {
				src := c.SourceAddr().String()
				dst := c.DestinationAddr().String()
				isDirect := (strings.HasPrefix(src, "198.51.100.11:") && strings.HasPrefix(dst, "198.51.100.20:")) ||
					(strings.HasPrefix(src, "198.51.100.20:") && strings.HasPrefix(dst, "198.51.100.11:"))
				if isDirect && time.Now().UnixNano() < allowDirectAfter.Load() {
					return false
				}
				return true
			})
			startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
			turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

			bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
			if cerr != nil || herr != nil {
				t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			callerProv := makeVNetProvider(topo.callerNet, nil)
			hostProv := makeVNetProvider(topo.hostNet, nil)

			start := time.Now()
			type hRes struct {
				res lend.HostNegotiateResult
				err error
			}
			hCh := make(chan hRes, 1)
			go func() {
				r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
					Boot:              bp.hostBoot,
					HostPriv:          bp.hostPriv,
					HostEphPriv:       bp.hostEphPriv,
					ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
					DataDialer:        bp.dataDialer,
					Direct:            hostProv,
					STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
					TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
					TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
						return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
					},
					LeaseDL: bp.leaseDL,
					CtlDL:   bp.ctlDL,
				})
				hCh <- hRes{res: r, err: err}
			}()
			cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
				HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
				Boot:               bp.callerBoot,
				Secret:             bp.callerSecret,
				DataDialer:         bp.dataDialer,
				Direct:             callerProv,
				STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
				DirectTimeout:      6 * time.Second,
				LeaseDL:            bp.leaseDL,
				CtlDL:              bp.ctlDL,
			})
			if err != nil {
				t.Fatalf("late-direct negotiate (block=%s): %v", directBlockDur, err)
			}
			ho := <-hCh
			if ho.err != nil {
				_ = cSess.Close()
				t.Fatalf("late-direct host negotiate: %v", ho.err)
			}
			elapsed := time.Since(start)
			gotPath := cSess.Path()
			_ = cSess.Close()
			_ = ho.res.Session.Close()
			turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
			return gotPath, elapsed
		}

		// Control: direct opens at 500 ms (< 2 s RelayAcceptanceMinWait) -> direct_p2p wins!
		fastPath, fastElapsed := runDelayedDirect(t, 500*time.Millisecond)
		t.Logf("S2_EVIDENCE_DIRECT_500MS: winner=%s elapsed_ms=%d", fastPath, fastElapsed.Milliseconds())
		if fastPath != tunnel.PathDirectP2P {
			t.Fatalf("500ms direct delay winner = %q, want direct_p2p (RelayAcceptanceMinWait=2s should hold TURN back)", fastPath)
		}

		// Late-direct race: direct delayed 2.6 s (> 2 s RelayAcceptanceMinWait) -> turn_udp wins at ~2.1s!
		latePath, lateElapsed := runDelayedDirect(t, 2600*time.Millisecond)
		t.Logf("S2_EVIDENCE_LATE_DIRECT_2600MS: winner=%s elapsed_ms=%d", latePath, lateElapsed.Milliseconds())
		if latePath != tunnel.PathTurnUDP {
			t.Fatalf("2600ms late-direct race winner = %q, want turn_udp", latePath)
		}
	})
}

// --- Test 6 (DONE WHEN): Zero-secret audit across CloseReport, history.jsonl, and CLI events with sentinel TURN URI, username, secret, and IPs/ports ---

func TestTurnUDPZeroSecretAuditAllOutputs(t *testing.T) {
	const (
		turnHostSentinel   = "turn-sentinel-9f8e7d.example.test"
		turnIP             = "198.51.100.50"
		turnPort           = 45678
		turnSecretSentinel = "turn-shared-secret-sentinel-7a6b5c4d"
		stunIP             = "198.51.100.30"
		stunPort           = 3478
		serial             = "R3CT-AUDIT-06"
	)

	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, func(c vnet.Chunk) bool {
		src := c.SourceAddr().String()
		dst := c.DestinationAddr().String()
		if (strings.HasPrefix(src, "198.51.100.10:") && strings.HasPrefix(dst, "198.51.100.20:")) ||
			(strings.HasPrefix(src, "198.51.100.20:") && strings.HasPrefix(dst, "198.51.100.10:")) {
			return false
		}
		return true
	})
	startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
	turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecretSentinel)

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
	stateDir := shortP2PDir(t, "ds-turn-audit-")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell echo audit", lend.CallerOfferOptions{
		Transport: lend.TransportAuto,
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
		bootCh <- bootOut{res: br, err: berr}
	}()
	<-waiting

	var (
		credMu      sync.Mutex
		derivedCred lend.TURNCredential
		activeMu    sync.Mutex
		activeInfo  lend.ActiveLendInfo
	)
	lookupTURN := func(_ context.Context, _, host string) ([]net.IP, error) {
		if strings.EqualFold(host, turnHostSentinel) {
			return []net.IP{net.ParseIP(turnIP)}, nil
		}
		return nil, fmt.Errorf("unexpected lookup %q", host)
	}
	callerProv := makeVNetProvider(topo.callerNet, nil)
	hostProv := makeVNetProvider(topo.hostNet, lookupTURN)

	type workerOut struct {
		res lend.WorkerResult
		err error
	}
	workerCh := make(chan workerOut, 1)
	ownerSTUN := true
	go func() {
		res, werr := lend.RunWorker(ctx, sec.Invitation(), lend.WorkerConfig{
			HostDriver:        androidhost.Driver{},
			StateDir:          stateDir,
			ConfiguredBrokers: []string{brokerURL},
			Transport:         lend.TransportAuto,
			STUN:              &ownerSTUN,
			STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			TURNURI:           fmt.Sprintf("turn:%s:%d", turnHostSentinel, turnPort),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				c, cerr := lend.DeriveTURNRESTCredential(turnSecretSentinel, now, ttl)
				if cerr == nil {
					credMu.Lock()
					derivedCred = c
					credMu.Unlock()
				}
				return c, cerr
			},
			Direct: hostProv,
			DiscoverDevices: func(context.Context) ([]lend.DeviceOption, error) {
				return []lend.DeviceOption{{
					Serial:      serial,
					State:       "device",
					Model:       "Pixel_Audit",
					TransportID: 1,
					Props:       map[string]string{"model": "Pixel_Audit", "transport_id": "1"},
				}}, nil
			},
			DialUpstream: pipeADBUpsDialer(serial),
			StartControl: func(string, string, uint64, func(envelope.Code) error) (lend.ControlHandle, error) {
				return noopLendControl{}, nil
			},
			Presenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action:      lend.ActionGrant,
					Serial:      serial,
					TransportID: 1,
					Rights:      lend.RightsDebug,
					TTL:         2 * time.Minute,
				}, nil
			}),
			OnGrantActivated: func(info lend.ActiveLendInfo) {
				activeMu.Lock()
				activeInfo = info
				activeMu.Unlock()
			},
			OwnerName: "owner",
		})
		workerCh <- workerOut{res: res, err: werr}
	}()

	bo := <-bootCh
	if bo.err != nil {
		t.Fatalf("bootstrap: %v", bo.err)
	}
	tk := bo.res.Grant.Ticket
	expWall := time.Unix(tk.ExpiresAtUnix, 0).UTC()
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, expWall, expWall.Sub(time.Unix(tk.IssuedAtUnix, 0).UTC()), time.Now, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)
	dataDialer, err := lend.NewLendDataDialer(brokerURL, bo.res.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}

	sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bo.res,
		Secret:             sec,
		DataDialer:         dataDialer,
		Direct:             callerProv,
		STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
		DirectTimeout:      6 * time.Second,
		LeaseDL:            leaseDL,
		CtlDL:              ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession: %v", err)
	}
	if sess.Path() != tunnel.PathTurnUDP {
		t.Fatalf("path = %q, want turn_udp", sess.Path())
	}
	time.Sleep(40 * time.Millisecond) // let post-Commit ctl attribution arrive
	relCtx, relCancel := context.WithTimeout(ctx, 2*time.Second)
	_ = sess.SendTerminal(relCtx, tunnel.CtlTypeCallerReleased, tunnel.CauseCallerReleased)
	relCancel()
	_ = sess.Close()
	callerRep := sess.CloseReport()

	wo := <-workerCh
	if wo.err != nil {
		t.Fatalf("RunWorker: %v", wo.err)
	}
	turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)

	histBytes, err := os.ReadFile(lend.HistoryPath(stateDir))
	if err != nil {
		t.Fatalf("read history.jsonl: %v", err)
	}

	// Build exact serialized artifacts (scrubbing only the test's own local
	// httptest broker URL field where broker URL is legitimately persisted so
	// IPv4/port regex scans every single diagnostic/attribution/report field!).
	callerRepJSON, _ := json.Marshal(callerRep)
	ownerRepJSON, _ := json.Marshal(wo.res.CloseReport)
	ownerAttrJSON, _ := json.Marshal(wo.res.OwnerAttribution)
	callerAttrJSON, _ := json.Marshal(wo.res.CallerAttribution)

	activeMu.Lock()
	actCopy := activeInfo
	activeMu.Unlock()
	actCopy.Broker = "https://broker.redacted.example/slot"
	lendActiveJSON, _ := json.Marshal(actCopy)

	borrowConnJSON, _ := json.Marshal(map[string]any{
		"event":       "borrow_connected",
		"path":        callerRep.Path,
		"attribution": callerRep.Attribution,
	})
	borrowEndedJSON, _ := json.Marshal(map[string]any{
		"event":        "borrow_ended",
		"close_report": callerRep,
	})
	histScrubbed := strings.ReplaceAll(string(histBytes), brokerURL, "https://broker.redacted.example/slot")

	credMu.Lock()
	cred := derivedCred
	credMu.Unlock()
	if cred.Username == "" || cred.Password == "" {
		t.Fatal("expected TURN credential to have been derived during turn_udp run")
	}
	opaquePart := ""
	if parts := strings.Split(cred.Username, ":"); len(parts) == 2 {
		opaquePart = parts[1]
	}

	blobs := map[string]string{
		"caller_close_report": string(callerRepJSON),
		"owner_close_report":  string(ownerRepJSON),
		"owner_attribution":   string(ownerAttrJSON),
		"caller_attribution":  string(callerAttrJSON),
		"history.jsonl":       histScrubbed,
		"lend_active_event":   string(lendActiveJSON),
		"borrow_connected":    string(borrowConnJSON),
		"borrow_ended":        string(borrowEndedJSON),
	}

	ipv4Re := regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	sentinels := []string{
		turnHostSentinel,
		fmt.Sprintf("turn:%s:%d", turnHostSentinel, turnPort),
		"45678",
		turnSecretSentinel,
		cred.Username,
		cred.Password,
		opaquePart,
		turnIP,
		stunIP,
		"198.51.100.10",
		"198.51.100.20",
		"10.10.0.2",
		"10.20.0.2",
	}

	for name, body := range blobs {
		for _, tok := range sentinels {
			if tok != "" && strings.Contains(body, tok) {
				t.Errorf("%s leaked sentinel %q:\n%s", name, tok, body)
			}
		}
		if m := ipv4Re.FindString(body); m != "" {
			t.Errorf("%s leaked IPv4 address %q:\n%s", name, m, body)
		}
	}
}

// --- Regression tests for Goal 04 Codex review findings (G4S1-F3, F4, F8, F9, F10) ---

func blockDirectWANFilter(c vnet.Chunk) bool {
	src := c.SourceAddr().String()
	dst := c.DestinationAddr().String()
	if (strings.HasPrefix(src, "198.51.100.10:") || strings.HasPrefix(src, "198.51.100.11:")) &&
		strings.HasPrefix(dst, "198.51.100.20:") {
		return false
	}
	if strings.HasPrefix(src, "198.51.100.20:") &&
		(strings.HasPrefix(dst, "198.51.100.10:") || strings.HasPrefix(dst, "198.51.100.11:")) {
		return false
	}
	return true
}

func TestTurnUDPCreatePermissionDroppedNeverStallsLANOrCancel(t *testing.T) {
	// G4S1-F3: When TURN Allocate succeeds but the TURN server drops all
	// CreatePermission requests, pion/turn's synchronous CreatePermission loop
	// must NOT stall LAN ICE or hang agent.Close() for 25 s, and Refresh(0)
	// must still free the allocation cleanly.
	const (
		turnSecret = "g4s1-f3-perm-drop-secret"
		turnIP     = "198.51.100.50"
		turnPort   = 3478
		stunIP     = "198.51.100.30"
		stunPort   = 3478
	)

	t.Run("lan_direct_not_stalled", func(t *testing.T) {
		wan, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:          "198.51.100.0/24",
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		lanRouter, err := vnet.NewRouter(&vnet.RouterConfig{
			CIDR:          "10.55.0.0/24",
			StaticIPs:     []string{"198.51.100.20"},
			NATType:       &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointIndependent},
			LoggerFactory: testNoopLoggerFactory{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddRouter(lanRouter); err != nil {
			t.Fatal(err)
		}
		rawCaller, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.55.0.2"}})
		if err != nil {
			t.Fatal(err)
		}
		rawHost, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.55.0.3"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := lanRouter.AddNet(rawCaller); err != nil {
			t.Fatal(err)
		}
		if err := lanRouter.AddNet(rawHost); err != nil {
			t.Fatal(err)
		}
		rawTurn, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{turnIP}})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddNet(rawTurn); err != nil {
			t.Fatal(err)
		}
		if err := wan.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wan.Stop() })

		turnSrv := startInProcessVNetTURNServer(t, wrapEphemeralVNet(rawTurn), turnIP, turnPort, turnSecret)
		turnSrv.conn.dropCreatePerm.Store(true)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()

		callerProv := makeVNetProvider(wrapEphemeralVNet(rawCaller), nil)
		hostProv := makeVNetProvider(wrapEphemeralVNet(rawHost), nil)

		type hRes struct {
			res lend.HostNegotiateResult
			err error
		}
		start := time.Now()
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				DirectWaitCap: 5 * time.Second,
				LeaseDL:       bp.leaseDL,
				CtlDL:         bp.ctlDL,
			})
			hCh <- hRes{res: r, err: err}
		}()

		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			DirectTimeout:      4 * time.Second,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("LAN NegotiateCallerSession with dropped TURN CreatePermission failed: %v", err)
		}
		if cSess.Path() != tunnel.PathDirectLAN {
			t.Fatalf("path = %q, want direct_lan", cSess.Path())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("LAN direct stalled by dropped TURN CreatePermission: elapsed=%v", elapsed)
		}
		_ = cSess.Close()
		ho := <-hCh
		if ho.err != nil {
			t.Fatalf("Host negotiate failed: %v", ho.err)
		}
		if ho.res.Session != nil {
			_ = ho.res.Session.Close()
		}
		turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
	})

	t.Run("cancel_and_close_within_budget", func(t *testing.T) {
		topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
		startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
		turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
		turnSrv.conn.dropCreatePerm.Store(true)

		bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
		if cerr != nil || herr != nil {
			t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()

		callerProv := makeVNetProvider(topo.callerNet, nil)
		hostProv := makeVNetProvider(topo.hostNet, nil)

		type hRes struct {
			res lend.HostNegotiateResult
			err error
		}
		start := time.Now()
		hCh := make(chan hRes, 1)
		go func() {
			r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
				Boot:              bp.hostBoot,
				HostPriv:          bp.hostPriv,
				HostEphPriv:       bp.hostEphPriv,
				ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
				DataDialer:        bp.dataDialer,
				Direct:            hostProv,
				STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
				STUNGatherTimeout: 400 * time.Millisecond,
				TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
				TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
				},
				DirectWaitCap: 6 * time.Second,
				LeaseDL:       bp.leaseDL,
				CtlDL:         bp.ctlDL,
			})
			hCh <- hRes{res: r, err: err}
		}()

		cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
			HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
			Boot:               bp.callerBoot,
			Secret:             bp.callerSecret,
			DataDialer:         bp.dataDialer,
			Direct:             callerProv,
			STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			STUNGatherTimeout:  400 * time.Millisecond,
			DirectTimeout:      1500 * time.Millisecond,
			LeaseDL:            bp.leaseDL,
			CtlDL:              bp.ctlDL,
		})
		if err != nil {
			t.Fatalf("NegotiateCallerSession fallback failed: %v", err)
		}
		if cSess.Path() != tunnel.PathRelay {
			t.Fatalf("path = %q, want relay", cSess.Path())
		}
		ho := <-hCh
		elapsed := time.Since(start)
		_ = cSess.Close()
		if ho.res.Session != nil {
			_ = ho.res.Session.Close()
		}
		if ho.err != nil {
			t.Fatalf("NegotiateHostSession fallback failed: %v", ho.err)
		}
		if elapsed > 5*time.Second {
			t.Fatalf("teardown/fallback stalled under dropped CreatePermission: elapsed=%v", elapsed)
		}
		if turnSrv.conn.createPermRequests.Load() == 0 {
			t.Fatal("expected at least 1 CreatePermission request to hit the dropping TURN server")
		}
		turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
	})
}

func TestTurnUDPSharedSTUNAndTURNHostPort(t *testing.T) {
	// G4S1-F8: Standard coturn deployment where STUN and TURN share the exact
	// same hostname and port (coturn.example.test:3478).
	const (
		turnSecret = "g4s1-f8-shared-coturn-secret"
		coturnHost = "coturn.example.test"
		coturnIP   = "198.51.100.50"
		coturnPort = 3478
	)
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	// pion/turn/v5 serves both STUN Binding and TURN Allocate on the same UDP port.
	turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, coturnIP, coturnPort, turnSecret)

	lookup := func(_ context.Context, _ string, host string) ([]net.IP, error) {
		if host == coturnHost {
			return []net.IP{net.ParseIP(coturnIP)}, nil
		}
		return nil, fmt.Errorf("unexpected host %q", host)
	}

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	callerProv := makeVNetProvider(topo.callerNet, lookup)
	hostProv := makeVNetProvider(topo.hostNet, lookup)

	type hRes struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hRes, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			STUNURI:           fmt.Sprintf("stun:%s:%d", coturnHost, coturnPort),
			TURNURI:           fmt.Sprintf("turn:%s:%d", coturnHost, coturnPort),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
			},
			DirectWaitCap: 10 * time.Second,
			LeaseDL:       bp.leaseDL,
			CtlDL:         bp.ctlDL,
		})
		hCh <- hRes{res: r, err: err}
	}()

	cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		STUNURI:            fmt.Sprintf("stun:%s:%d", coturnHost, coturnPort),
		DirectTimeout:      6 * time.Second,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession with shared STUN+TURN host:port failed: %v", err)
	}
	if cSess.Path() != tunnel.PathTurnUDP {
		t.Fatalf("path = %q, want turn_udp", cSess.Path())
	}
	_ = cSess.Close()
	ho := <-hCh
	if ho.err != nil {
		t.Fatalf("NegotiateHostSession failed: %v", ho.err)
	}
	if ho.res.Session != nil {
		_ = ho.res.Session.Close()
	}
	turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
}

func TestTurnUDPForcedDirectCallerRejectsRemoteRelay(t *testing.T) {
	// G4S1-F9: Under forced TransportDirect, Caller MUST reject any remote
	// `typ relay` candidate advertised by the peer and never commit turn_udp.
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, blockDirectWANFilter)
	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportDirect, lend.TransportDirect, false, false)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	var callerMetrics p2p.DirectAttemptMetrics
	callerProv := makeVNetProvider(topo.callerNet, nil)
	callerProv.OnAttemptMetrics = func(_ string, m p2p.DirectAttemptMetrics) {
		callerMetrics = m
	}

	// Peer injects a valid public typ relay candidate directly on /v1/lend.
	go func() {
		_ = bp.hostBoot.Signaling.SendCandidates(ctx, lend.PathCandidates{
			Attempt: 1,
			Ufrag:   "hostufrag1234",
			Pwd:     "hostpassword1234567890abcd",
			Candidates: []string{
				"candidate:1 1 udp 16777215 198.51.100.50 50123 typ relay raddr 0.0.0.0 rport 9",
			},
			Complete: true,
		})
	}()

	res, err := callerProv.EstablishCaller(ctx, lend.DirectAttemptParams{
		Token:           bp.callerBoot.Token,
		Signaling:       bp.callerBoot.Signaling,
		SignalingCtx:    ctx,
		Ticket:          bp.callerBoot.Grant.Ticket,
		ExpectedHostPub: bp.callerBoot.Grant.HostPubKey,
		CallerPriv:      bp.callerSecret.CallerPriv,
		CallerDataPriv:  bp.callerSecret.CallerDataPriv,
		DirectTimeout:   2 * time.Second,
		Epoch:           1,
	})
	if res != nil && res.Session != nil {
		_ = res.Session.Close()
		t.Fatalf("forced direct Caller unexpectedly established session on path %q", res.Session.Path())
	}
	if err == nil {
		t.Fatal("expected forced direct Caller to fail when peer only offers typ relay")
	}
	if callerMetrics.Accepted.IPv4Relay != 0 {
		t.Fatalf("forced direct Caller accepted %d relay candidates, want 0", callerMetrics.Accepted.IPv4Relay)
	}
	if fb, ok := lend.AsDirectFallbackError(err); !ok || fb.Reason != tunnel.FallbackNoCandidates {
		t.Fatalf("expected no_candidates after rejecting relay under forced direct, got err=%v", err)
	}
}

type delayWave2PipeConn struct {
	net.Conn
	delayActive atomic.Bool
	delay       time.Duration
}

func (c *delayWave2PipeConn) Read(p []byte) (int, error) {
	if c.delayActive.Load() {
		time.Sleep(c.delay)
	}
	return c.Conn.Read(p)
}

func TestTurnUDPUDPBeforeWave2WSOrderingStillCommitsTurnUDP(t *testing.T) {
	// G4S1-F4: Even when Host's TURN UDP STUN check arrives at Caller BEFORE
	// Host's Wave 2 WS candidate arrives (so Caller initially observes prflx),
	// Caller's post-QUIC recheckPath MUST classify turn_udp so Commit matches Host.
	const (
		turnSecret = "g4s1-f4-udp-before-ws-secret"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
		turnIP     = "198.51.100.50"
		turnPort   = 3478
	)
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)
	turnSrv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)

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

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	now := time.Now().UTC()
	sec, err := lend.NewCallerSecret(brokerURL, 5*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	offer, err := lend.NewCallerOffer(sec, lend.RightsDebug, 2*time.Minute, "adb shell true", lend.CallerOfferOptions{
		Transport: lend.TransportAuto,
	})
	if err != nil {
		t.Fatal(err)
	}

	rawC1, c2 := newBufferedTestPipe()
	c1 := &delayWave2PipeConn{Conn: rawC1, delay: 120 * time.Millisecond}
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
	oSTUN := true
	hBoot, err := lend.RunProviderBootstrapWithSignaling(ctx, c2, sec.Invitation(), lend.ProviderBootstrapOptions{}, func(_ context.Context, req lend.Request) (lend.ProviderDecision, error) {
		g, hp, hep, gerr := lend.BuildSignedGrant(req, lend.GrantSpec{
			Slot:           "R3CT-G4F4",
			Serial:         "R3CT-G4F4",
			Executor:       "lend",
			LeaseID:        "sl-g4f4-01",
			Fence:          7,
			Rights:         lend.RightsDebug,
			TTL:            2 * time.Minute,
			IssuedAt:       now,
			OwnerTransport: lend.TransportAuto,
			OwnerSTUN:      &oSTUN,
		})
		if gerr != nil {
			return lend.ProviderDecision{}, gerr
		}
		hostPriv = hp
		hostEphPriv = hep
		return lend.ProviderDecision{Grant: g}, nil
	})
	if err != nil {
		t.Fatalf("RunProviderBootstrapWithSignaling: %v", err)
	}
	defer hBoot.Signaling.Close()
	cr := <-cCh
	if cr.err != nil {
		t.Fatalf("ServeBootstrapConnWithSignaling: %v", cr.err)
	}
	defer cr.boot.Signaling.Close()

	// Enable read delay on Caller's signaling pipe AFTER bootstrap completes so
	// Host's TURN UDP STUN checks race ahead of Host's Wave 2 WS frame.
	c1.delayActive.Store(true)

	dataDialer, err := lend.NewLendDataDialer(brokerURL, hBoot.Grant.DataRouteID, nil)
	if err != nil {
		t.Fatal(err)
	}
	tk := cr.boot.Grant.Ticket
	leaseDL := tunnel.NewDualDeadline(tk.LeaseID, time.Unix(tk.ExpiresAtUnix, 0).UTC(), 2*time.Minute, nil, nil)
	ctlDL := leaseDL.WithGrace(tunnel.DefaultCtlTerminalGrace)

	callerProv := makeVNetProvider(topo.callerNet, nil)
	callerProv.RelayAcceptanceMinWaitOverride = 50 * time.Millisecond
	hostProv := makeVNetProvider(topo.hostNet, nil)
	hostProv.RelayAcceptanceMinWaitOverride = 50 * time.Millisecond

	type hRes struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hRes, 1)
	go func() {
		r, herr := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              hBoot,
			HostPriv:          hostPriv,
			HostEphPriv:       hostEphPriv,
			ExpectedCallerPub: sec.CallerPriv.Public().(ed25519.PublicKey),
			DataDialer:        dataDialer,
			Direct:            hostProv,
			STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			TURNURI:           fmt.Sprintf("turn:%s:%d", turnIP, turnPort),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
			},
			DirectWaitCap: 10 * time.Second,
			LeaseDL:       leaseDL,
			CtlDL:         ctlDL,
		})
		hCh <- hRes{res: r, err: herr}
	}()

	cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               cr.boot,
		Secret:             sec,
		DataDialer:         dataDialer,
		Direct:             callerProv,
		STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
		DirectTimeout:      6 * time.Second,
		LeaseDL:            leaseDL,
		CtlDL:              ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession under delayed Wave 2 failed: %v", err)
	}
	if cSess.Path() != tunnel.PathTurnUDP {
		t.Fatalf("caller path = %q, want turn_udp", cSess.Path())
	}
	_ = cSess.Close()
	ho := <-hCh
	if ho.err != nil {
		t.Fatalf("NegotiateHostSession under delayed Wave 2 failed: %v", ho.err)
	}
	if ho.res.Session != nil {
		if ho.res.Session.Path() != tunnel.PathTurnUDP {
			t.Fatalf("host path = %q, want turn_udp", ho.res.Session.Path())
		}
		_ = ho.res.Session.Close()
	}
	turnSrv.WaitActiveAllocationsZero(t, 3*time.Second)
}

func TestTurnUDPOwnerRecordsTurnUnreachableWhenCancelledByCaller(t *testing.T) {
	// G4S1-F10: When Owner's TURN DNS/allocation fails and Caller times out
	// direct and sends path_choose{relay} (cancelling Owner's EstablishHost),
	// OwnerAttribution MUST still record FallbackTURNUnreachable.
	const (
		turnSecret = "g4s1-f10-denied-turn-secret"
		stunIP     = "198.51.100.30"
		stunPort   = 3478
		turnHost   = "turn-denied.example.test"
	)
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	startVNetSTUNResponder(t, topo.stunNet, stunIP, stunPort)

	lookup := func(_ context.Context, _ string, host string) ([]net.IP, error) {
		if host == turnHost {
			// Denied Fake-IP range -> TURN DNS refusal.
			return []net.IP{net.IPv4(198, 18, 0, 5)}, nil
		}
		return nil, fmt.Errorf("unexpected host %q", host)
	}

	bp, cerr, herr := runTestBootstrapBuffered(t, lend.TransportAuto, lend.TransportAuto, true, true)
	if cerr != nil || herr != nil {
		t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	callerProv := makeVNetProvider(topo.callerNet, nil)
	hostProv := makeVNetProvider(topo.hostNet, lookup)

	type hRes struct {
		res lend.HostNegotiateResult
		err error
	}
	hCh := make(chan hRes, 1)
	go func() {
		r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
			Boot:              bp.hostBoot,
			HostPriv:          bp.hostPriv,
			HostEphPriv:       bp.hostEphPriv,
			ExpectedCallerPub: bp.callerSecret.CallerPriv.Public().(ed25519.PublicKey),
			DataDialer:        bp.dataDialer,
			Direct:            hostProv,
			STUNURI:           fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
			STUNGatherTimeout: 400 * time.Millisecond,
			TURNURI:           fmt.Sprintf("turn:%s:3478", turnHost),
			TURNCredential: func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
				return lend.DeriveTURNRESTCredential(turnSecret, now, ttl)
			},
			DirectWaitCap: 8 * time.Second,
			LeaseDL:       bp.leaseDL,
			CtlDL:         bp.ctlDL,
		})
		hCh <- hRes{res: r, err: err}
	}()

	cSess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
		HappyEyeballsDelay: -1, // direct/TURN machinery under test; the race has its own rows
		Boot:               bp.callerBoot,
		Secret:             bp.callerSecret,
		DataDialer:         bp.dataDialer,
		Direct:             callerProv,
		STUNURI:            fmt.Sprintf("stun:%s:%d", stunIP, stunPort),
		STUNGatherTimeout:  400 * time.Millisecond,
		DirectTimeout:      1200 * time.Millisecond,
		LeaseDL:            bp.leaseDL,
		CtlDL:              bp.ctlDL,
	})
	if err != nil {
		t.Fatalf("NegotiateCallerSession fallback failed: %v", err)
	}
	if cSess.Path() != tunnel.PathRelay {
		t.Fatalf("path = %q, want relay", cSess.Path())
	}
	ho := <-hCh
	_ = cSess.Close()
	if ho.res.Session != nil {
		_ = ho.res.Session.Close()
	}
	if ho.err != nil {
		t.Fatalf("NegotiateHostSession fallback failed: %v", ho.err)
	}
	if ho.res.OwnerAttribution == nil {
		t.Fatal("expected non-nil OwnerAttribution on relay fallback")
	}
	if ho.res.OwnerAttribution.FallbackReason != tunnel.FallbackTURNUnreachable {
		t.Fatalf("OwnerAttribution.FallbackReason = %q, want turn_unreachable", ho.res.OwnerAttribution.FallbackReason)
	}
}
