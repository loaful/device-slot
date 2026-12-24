package p2p_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/stun/v4"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/turn/v5"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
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

func startVNetSTUNResponder(t *testing.T, stunNet transport.Net, stunIP string, stunPort int) {
	t.Helper()
	conn, err := stunNet.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(stunIP), Port: stunPort})
	if err != nil {
		t.Fatalf("listen fake STUN %s:%d: %v", stunIP, stunPort, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	startFakeSTUNServer(t, conn, 0, nil)
}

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

const (
	stunAt     = "stun:198.51.100.30:3478"
	turnIP     = "198.51.100.50"
	turnPort   = 3478
	turnSecret = "a-shared-secret-of-the-owner"
)

// The owner's TURN server carries what no direct pair can: a caller behind a
// symmetric NAT.
func TestTURNRoundCarriesFramesAndFreesItsAllocation(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	startVNetSTUNResponder(t, topo.stunNet, "198.51.100.30", 3478)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	c, h := mustRound(t, granted(t, lend.TransportAuto, true), providerOn(topo.callerNet), providerOn(topo.hostNet), tunnel.PathTurnUDP,
		edits(withSTUN(stunAt), ownerTURN(turnSecret, turnIP, turnPort)))
	if c.took > 3500*time.Millisecond || h.took > 3500*time.Millisecond {
		t.Errorf("a TURN round took %v and %v", c.took, h.took)
	}
	exchange(t, c.r, h.r)
	if h.attr.SelectedPair.LocalType != tunnel.CandidateTypeRelay || c.attr.SelectedPair.RemoteType != tunnel.CandidateTypeRelay {
		t.Errorf("pairs: caller %+v, host %+v", c.attr.SelectedPair, h.attr.SelectedPair)
	}
	if h.attr.Candidates.Collected.IPv4.Relay == 0 || h.attr.Candidates.Sent.IPv4.Relay == 0 || c.attr.Candidates.Accepted.IPv4.Relay == 0 || c.attr.Candidates.Sent.IPv4.Relay != 0 {
		t.Errorf("relay candidates: caller %+v, host %+v", c.attr.Candidates, h.attr.Candidates)
	}
	if n := srv.conn.privatePermSeen.Load(); n != 0 {
		t.Errorf("the TURN server was asked for %d private peers", n)
	}
	if srv.activeAllocations.Load() == 0 {
		t.Fatal("no allocation under a TURN route")
	}
	_, _ = c.r.Close(), h.r.Close()
	srv.WaitActiveAllocationsZero(t, 3*time.Second)
}

// A lease that goes on over the relay, or ends, ends the round.
func TestACancelledRoundFreesItsAllocation(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, blockDirectWANFilter)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		// A permission shows that the host knows its allocation; pion cannot
		// free one whose answer never came.
		for srv.conn.createPermRequests.Load() == 0 && ctx.Err() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	c, h := runRound(t, ctx, granted(t, lend.TransportAuto, false), providerOn(topo.callerNet), providerOn(topo.hostNet), ownerTURN(turnSecret, turnIP, turnPort))
	if !errors.Is(c.err, context.Canceled) || !errors.Is(h.err, context.Canceled) || c.took > 1500*time.Millisecond || h.took > 1500*time.Millisecond {
		t.Fatalf("caller %v after %v, host %v after %v", c.err, c.took, h.err, h.took)
	}
	if srv.allocationsCreated.Load() == 0 {
		t.Fatal("cancelled before the allocation")
	}
	srv.WaitActiveAllocationsZero(t, 3*time.Second)
}

func TestTURNReachesOnlyPublicPeers(t *testing.T) {
	for ip, public := range map[string]bool{
		"10.0.0.1": false, "10.255.255.254": false, "172.16.0.1": false, "172.31.255.254": false,
		"192.168.0.1": false, "192.168.1.42": false, "100.64.0.1": false, "100.100.100.200": false, "100.127.255.254": false,
		"127.0.0.1": false, "169.254.169.254": false, "198.18.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
		"198.51.100.10": true, "203.0.113.7": true, "1.1.1.1": true, "8.8.8.8": true,
	} {
		if p2p.IsPublicRoutableIPv4(netip.MustParseAddr(ip)) != public {
			t.Errorf("IsPublicRoutableIPv4(%q) = %v", ip, !public)
		}
	}
	for _, tc := range []struct {
		name        string
		callerOnWAN bool
		filter      vnet.ChunkFilter
		found       bool
	}{
		// Without STUN a caller behind a NAT has only a private address.
		{"private caller", false, blockDirectWANFilter, false},
		{"public caller", true, blockDirectWANFilter, true},
		{"no UDP at all", true, func(vnet.Chunk) bool { return false }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			topo := buildVNetTURNTopology(t, 5*time.Millisecond, tc.callerOnWAN, tc.filter)
			srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
			c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), providerOn(topo.callerNet), providerOn(topo.hostNet),
				edits(ownerTURN(turnSecret, turnIP, turnPort), func(_ string, p *lend.RoundParams) { p.Timeout = 3500 * time.Millisecond }))
			if tc.found {
				if c.err != nil || h.err != nil || c.r.Path() != tunnel.PathTurnUDP || h.r.Path() != tunnel.PathTurnUDP {
					t.Fatalf("caller %v, host %v, want a TURN route", c.err, h.err)
				}
				exchange(t, c.r, h.r)
				_, _ = c.r.Close(), h.r.Close()
			} else if c.fallback() == "" || h.fallback() == "" {
				t.Fatalf("caller %v, host %v, want failures of reachability", c.err, h.err)
			}
			if n := srv.conn.privatePermSeen.Load(); n != 0 {
				t.Errorf("the TURN server was asked for %d private peers", n)
			}
			srv.WaitActiveAllocationsZero(t, 3*time.Second)
		})
	}
}

// TURN belongs to the owner of an auto lease. Nobody else reads a credential
// or asks the server for anything.
func TestTURNOnlyByTheOwnerInAutoMode(t *testing.T) {
	for _, tc := range []struct {
		name, holder string
		mode         lend.TransportMode
		class        lend.PathClass
	}{
		{"forced direct", "host", lend.TransportDirect, lend.ClassAny},
		{"direct round", "host", lend.TransportAuto, lend.ClassDirect},
		{"caller", "caller", lend.TransportAuto, lend.ClassAny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
			srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
			var reads atomic.Int64
			c, h := mustRound(t, granted(t, tc.mode, false), providerOn(topo.callerNet), providerOn(topo.hostNet), tunnel.PathDirectP2P, func(role string, p *lend.RoundParams) {
				p.Class = tc.class
				if role == tc.holder {
					ownerTURN(turnSecret, turnIP, turnPort)("host", p)
					derive := p.TURNCredential
					p.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
						reads.Add(1)
						return derive(now, ttl)
					}
				}
			})
			exchange(t, c.r, h.r)
			if reads.Load() != 0 || srv.conn.allocateRequests.Load() != 0 {
				t.Fatalf("%d credentials read, %d allocations asked for", reads.Load(), srv.conn.allocateRequests.Load())
			}
		})
	}
}

// Under forced direct a relay candidate of the peer is refused.
func TestForcedDirectCallerRejectsRemoteRelay(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	remote := make(chan lend.PathCandidates, 1)
	remote <- lend.PathCandidates{Attempt: 1, Ufrag: "hostufrag1234", Pwd: "hostpassword1234567890abcd", Complete: true,
		Candidates: []string{"candidate:1 1 udp 16777215 198.51.100.50 50123 typ relay raddr 0.0.0.0 rport 9"}}
	r, attr, err := providerOn(router.host("198.51.100.11/24")).Round(t.Context(), lend.RoundParams{
		Token: granted(t, lend.TransportDirect, false).caller.Token,
		RoundRequest: lend.RoundRequest{Timeout: 2 * time.Second, Remote: remote,
			Send: func(context.Context, lend.PathCandidates) error { return nil }},
	})
	if fb, ok := lend.AsDirectFallbackError(err); r != nil || !ok || fb.Reason != tunnel.FallbackNoCandidates {
		t.Fatalf("the round ended with %v, want no_candidates", err)
	}
	if n := attr.Candidates.Accepted.IPv4.Relay; n != 0 {
		t.Fatalf("%d relay candidates accepted", n)
	}
}

// oneLink puts both sides and the servers on one public link.
func oneLink(t *testing.T) (caller, host *p2p.Provider, srv *inProcessTURNServer) {
	t.Helper()
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "198.51.100.0/24", MinDelay: 2 * time.Millisecond, LoggerFactory: testNoopLoggerFactory{}})
	if err != nil {
		t.Fatal(err)
	}
	var nets []transport.Net
	for _, ip := range []string{"198.51.100.11", "198.51.100.12", turnIP} {
		n, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{ip}})
		if err != nil {
			t.Fatal(err)
		}
		if err := wan.AddNet(n); err != nil {
			t.Fatal(err)
		}
		nets = append(nets, wrapEphemeralVNet(n))
	}
	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wan.Stop() })
	return providerOn(nets[0]), providerOn(nets[1]), startInProcessVNetTURNServer(t, nets[2], turnIP, turnPort, turnSecret)
}

// A TURN server that is there, or that does not answer, does not delay a
// direct route, and the direct route keeps no allocation.
func TestTURNNeverDelaysADirectRoute(t *testing.T) {
	for _, silent := range []bool{false, true} {
		t.Run(fmt.Sprintf("permissions lost %v", silent), func(t *testing.T) {
			caller, host, srv := oneLink(t)
			srv.conn.dropCreatePerm.Store(silent)
			c, h := mustRound(t, granted(t, lend.TransportAuto, false), caller, host, tunnel.PathDirectLAN, ownerTURN(turnSecret, turnIP, turnPort))
			if c.took > 1500*time.Millisecond || h.took > 1500*time.Millisecond {
				t.Fatalf("a LAN round took %v and %v", c.took, h.took)
			}
			exchange(t, c.r, h.r)
			_, _ = c.r.Close(), h.r.Close()
			srv.WaitActiveAllocationsZero(t, 5*time.Second)
		})
	}
}

// Without an answer to its permissions the TURN pair never works; the rounds
// end in their time and leave no allocation.
func TestLostPermissionsDoNotHoldARound(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, blockDirectWANFilter)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	srv.conn.dropCreatePerm.Store(true)
	c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), providerOn(topo.callerNet), providerOn(topo.hostNet),
		edits(ownerTURN(turnSecret, turnIP, turnPort), func(_ string, p *lend.RoundParams) { p.Timeout = 1500 * time.Millisecond }))
	if c.fallback() == "" || h.fallback() == "" || c.took > 3*time.Second || h.took > 3*time.Second {
		t.Fatalf("caller %v after %v, host %v after %v", c.err, c.took, h.err, h.took)
	}
	if srv.conn.createPermRequests.Load() == 0 {
		t.Fatal("no permission was asked for")
	}
	srv.WaitActiveAllocationsZero(t, 5*time.Second)
}

// A direct pair that works within 2 s wins over TURN; one that comes later
// does not hold the lease up.
func TestALateDirectPairAgainstTURN(t *testing.T) {
	for blocked, want := range map[time.Duration]tunnel.PathKind{
		500 * time.Millisecond:  tunnel.PathDirectP2P,
		2600 * time.Millisecond: tunnel.PathTurnUDP,
	} {
		t.Run(blocked.String(), func(t *testing.T) {
			var open atomic.Int64
			open.Store(time.Now().Add(time.Hour).UnixNano())
			topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, func(c vnet.Chunk) bool {
				return time.Now().UnixNano() >= open.Load() || blockDirectWANFilter(c)
			})
			startVNetSTUNResponder(t, topo.stunNet, "198.51.100.30", 3478)
			srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
			g := granted(t, lend.TransportAuto, true)
			open.Store(time.Now().Add(blocked).UnixNano())
			c, h := mustRound(t, g, providerOn(topo.callerNet), providerOn(topo.hostNet), want, edits(withSTUN(stunAt), ownerTURN(turnSecret, turnIP, turnPort)))
			exchange(t, c.r, h.r)
			_, _ = c.r.Close(), h.r.Close()
			srv.WaitActiveAllocationsZero(t, 3*time.Second)
		})
	}
}

// One server address may serve both STUN and TURN.
func TestSharedSTUNAndTURNHostPort(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	c, h := mustRound(t, granted(t, lend.TransportAuto, true), providerOn(topo.callerNet), providerOn(topo.hostNet), tunnel.PathTurnUDP,
		edits(withSTUN(fmt.Sprintf("stun:%s:%d", turnIP, turnPort)), ownerTURN(turnSecret, turnIP, turnPort)))
	exchange(t, c.r, h.r)
	_, _ = c.r.Close(), h.r.Close()
	srv.WaitActiveAllocationsZero(t, 3*time.Second)
}

// The host's check over TURN may arrive, and win, before the wave that names
// its relay address. Both sides still call the route by one kind, without
// which a lease cannot use it.
func TestTURNCheckBeforeItsCandidate(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, blockDirectWANFilter)
	startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	caller := providerOn(topo.callerNet)
	selected := make(chan ice.CandidateType, 1)
	caller.OnPairSelected = func(_ string, _ *ice.Agent, pair *ice.CandidatePair) { selected <- pair.Remote.Type() }
	c, h := mustRound(t, granted(t, lend.TransportAuto, false), caller, providerOn(topo.hostNet), tunnel.PathTurnUDP, edits(ownerTURN(turnSecret, turnIP, turnPort), func(role string, p *lend.RoundParams) {
		if role == "caller" {
			p.Remote = beforeWave2(t, p.Remote, func(lend.PathCandidates) {
				select {
				case kind := <-selected:
					if kind != ice.CandidateTypePeerReflexive {
						t.Errorf("the caller selected a %s candidate, want one it had not been told of", kind)
					}
					time.Sleep(100 * time.Millisecond)
				case <-t.Context().Done():
				}
			})
		}
	}))
	exchange(t, c.r, h.r)
}

// An owner whose TURN server cannot be reached learns that, also when the
// caller goes on without the round.
func TestAnUnreachableTURNServerIsNamed(t *testing.T) {
	topo := buildVNetTURNTopology(t, 5*time.Millisecond, false, blockDirectWANFilter)
	startVNetSTUNResponder(t, topo.stunNet, "198.51.100.30", 3478)
	host := makeVNetProvider(topo.hostNet, func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.IPv4(198, 18, 0, 5)}, nil // a Fake-IP, which is refused
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	time.AfterFunc(1200*time.Millisecond, cancel)
	_, h := runRound(t, ctx, granted(t, lend.TransportAuto, true), providerOn(topo.callerNet), host,
		edits(withSTUN(stunAt), ownerTURN(turnSecret, "turn-denied.example.test", 3478), func(_ string, p *lend.RoundParams) { p.STUNGatherTimeout = 400 * time.Millisecond }))
	if !errors.Is(h.err, context.Canceled) || h.attr == nil || h.attr.FallbackReason != tunnel.FallbackTURNUnreachable {
		t.Fatalf("host %v, attribution %+v, want turn_unreachable", h.err, h.attr)
	}
}

// Neither the attribution, the metrics nor an error names the TURN server,
// its credential, an address or a port.
func TestARoundReportsNoSecret(t *testing.T) {
	const name, port, secret = "turn-sentinel.example.test", 45678, "sentinel-turn-secret"
	lookup := func(context.Context, string, string) ([]net.IP, error) { return []net.IP{net.ParseIP(turnIP)}, nil }
	for _, found := range []bool{true, false} {
		topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, blockDirectWANFilter)
		srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, port, secret)
		srv.conn.dropCreatePerm.Store(!found)
		caller, host := providerOn(topo.callerNet), makeVNetProvider(topo.hostNet, lookup)
		var mu sync.Mutex
		var report strings.Builder
		add := func(v any) {
			b, _ := json.Marshal(v)
			mu.Lock()
			defer mu.Unlock()
			fmt.Fprintf(&report, "%s %+v\n", b, v)
		}
		observe := func(_ string, m p2p.DirectAttemptMetrics) { add(m) }
		caller.OnAttemptMetrics, host.OnAttemptMetrics = observe, observe
		var cred lend.TURNCredential
		c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), caller, host, func(role string, p *lend.RoundParams) {
			p.Timeout = 3500 * time.Millisecond
			ownerTURN(secret, name, port)(role, p)
			if role == "host" {
				derive := p.TURNCredential
				p.TURNCredential = func(now time.Time, ttl time.Duration) (lend.TURNCredential, error) {
					var err error
					cred, err = derive(now, ttl)
					return cred, err
				}
			}
		})
		if (c.err == nil) != found || (h.err == nil) != found {
			t.Fatalf("caller %v, host %v", c.err, h.err)
		}
		if cred.Password == "" {
			t.Fatal("the credential was never read")
		}
		for _, o := range []roundOut{c, h} {
			add(*o.attr)
			for err := o.err; err != nil; err = errors.Unwrap(err) {
				add(err.Error())
			}
		}
		for _, s := range []string{name, "sentinel", secret, cred.Username, cred.Password, turnIP, "198.51.100.", "10.20.0.", strconv.Itoa(port)} {
			if strings.Contains(report.String(), s) {
				t.Errorf("found %v: %q is in what the round reports:\n%s", found, s, report.String())
			}
		}
	}
}

// A TURN round goes over TURN even where a direct pair works; a direct round
// does not, with TURN configured.
func TestPathClassTURNPairsOnlyThroughTheOwnerRelay(t *testing.T) {
	for class, want := range map[lend.PathClass]tunnel.PathKind{lend.ClassTURN: tunnel.PathTurnUDP, lend.ClassDirect: tunnel.PathDirectP2P} {
		t.Run(string(class), func(t *testing.T) {
			topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
			srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
			c, h := mustRound(t, granted(t, lend.TransportAuto, false), providerOn(topo.callerNet), providerOn(topo.hostNet), want,
				edits(ownerTURN(turnSecret, turnIP, turnPort), func(_ string, p *lend.RoundParams) { p.Class = class }))
			exchange(t, c.r, h.r)
			_, _ = c.r.Close(), h.r.Close()
			srv.WaitActiveAllocationsZero(t, 3*time.Second)
		})
	}
}

// A TURN round of an owner without TURN ends at once, as a failure of
// reachability, and opens nothing.
func TestPathClassTURNWithoutOwnerTURNFailsFast(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	begin := time.Now()
	_, _, err := providerOn(router.host("10.20.0.2/24")).Round(t.Context(), lend.RoundParams{
		Token: granted(t, lend.TransportAuto, false).host.Token,
		RoundRequest: lend.RoundRequest{Class: lend.ClassTURN, Timeout: 5 * time.Second, Remote: make(chan lend.PathCandidates),
			Send: func(context.Context, lend.PathCandidates) error { return nil }},
	})
	if fb, ok := lend.AsDirectFallbackError(err); !ok || fb.Reason != tunnel.FallbackTURNUnreachable {
		t.Fatalf("the round ended with %v, want turn_unreachable", err)
	}
	if d := time.Since(begin); d > 500*time.Millisecond || router.open() != 0 {
		t.Fatalf("it took %v and left %d sockets", d, router.open())
	}
}

// pion logs to the process's own streams unless it is given a logger, and a
// command's streams are a contract. Tracing makes any logger of its own speak.
func TestARoundPrintsNothing(t *testing.T) {
	for _, scope := range []string{"ERROR", "WARN", "INFO", "DEBUG", "TRACE"} {
		t.Setenv("PION_LOG_"+scope, "all")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	printed := make(chan []byte, 1)
	go func() { b, _ := io.ReadAll(r); printed <- b }()

	topo := buildVNetTURNTopology(t, 2*time.Millisecond, true, nil)
	srv := startInProcessVNetTURNServer(t, topo.turnNet, turnIP, turnPort, turnSecret)
	c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), providerOn(topo.callerNet), providerOn(topo.hostNet),
		edits(ownerTURN(turnSecret, turnIP, turnPort), func(_ string, p *lend.RoundParams) { p.Class = lend.ClassTURN }))
	if c.err == nil && h.err == nil {
		_, _ = c.r.Close(), h.r.Close()
		srv.WaitActiveAllocationsZero(t, 3*time.Second)
	}
	os.Stdout, os.Stderr = stdout, stderr
	_ = w.Close()
	if b := <-printed; len(b) != 0 {
		t.Fatalf("a round printed %d bytes: %.300s", len(b), b)
	}
	if c.err != nil || h.err != nil {
		t.Fatalf("caller %v, host %v", c.err, h.err)
	}
}

// Whether a peer the caller met through its check is the owner's relay, only
// the owner's last wave tells. The caller of an auto lease waits for it, and
// no longer than its round; a direct round has nothing to ask.
func TestTheLastWaveNamesAnUnknownPeer(t *testing.T) {
	const limit = 2500 * time.Millisecond
	for _, tc := range []struct {
		name  string
		class lend.PathClass
		late  time.Duration // from the pair to the wave
		wait  [2]time.Duration
	}{
		{"it comes", lend.ClassAny, 200 * time.Millisecond, [2]time.Duration{200 * time.Millisecond, 500 * time.Millisecond}},
		{"it never comes", lend.ClassAny, time.Hour, [2]time.Duration{500 * time.Millisecond, limit}},
		{"direct round", lend.ClassDirect, time.Hour, [2]time.Duration{0, 150 * time.Millisecond}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			topo := buildVNetTURNTopology(t, 5*time.Millisecond, true, nil)
			startVNetSTUNResponder(t, topo.stunNet, "198.51.100.30", 3478)
			caller := providerOn(topo.callerNet)
			var pair time.Time
			selected := make(chan struct{})
			caller.OnPairSelected = func(_ string, _ *ice.Agent, p *ice.CandidatePair) {
				if p.Remote.Type() != ice.CandidateTypePeerReflexive {
					t.Errorf("the caller selected a %s candidate", p.Remote.Type())
				}
				pair = time.Now()
				close(selected)
			}
			var waited time.Duration
			g := granted(t, lend.TransportAuto, true)
			begin := time.Now()
			c, h := mustRound(t, g, caller, providerOn(topo.hostNet), tunnel.PathDirectP2P, edits(withSTUN(stunAt), func(role string, p *lend.RoundParams) {
				p.Class, p.Timeout = tc.class, limit
				if role == "caller" {
					p.Remote = beforeWave2(t, p.Remote, func(lend.PathCandidates) {
						<-selected
						select {
						case <-time.After(tc.late):
						case <-t.Context().Done():
						}
					})
				}
			}))
			// c.took began a moment after begin.
			waited = max(0, begin.Add(c.took).Sub(pair))
			if waited < tc.wait[0] || waited > tc.wait[1] || c.took > limit+300*time.Millisecond {
				t.Fatalf("the round took %v, %v of it after the pair, want %v", c.took, waited, tc.wait)
			}
			exchange(t, c.r, h.r)
		})
	}
}

// A lease that ends just as its round finds a pair gets no route.
func TestARoundCancelledAtItsPairGivesNoRoute(t *testing.T) {
	router := newSimRouter(2 * time.Millisecond)
	defer router.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	caller := providerOn(router.host("10.94.0.1/24"))
	caller.OnPairSelected = func(string, *ice.Agent, *ice.CandidatePair) { cancel() }
	c, h := runRound(t, ctx, granted(t, lend.TransportDirect, false), caller, providerOn(router.host("10.94.0.2/24")), nil)
	if !errors.Is(c.err, context.Canceled) {
		t.Fatalf("the round ended with %v", c.err)
	}
	if h.r != nil {
		_ = h.r.Close()
	}
	waitFor(t, "the sockets of a cancelled round", func() bool { return router.open() == 0 })
}
