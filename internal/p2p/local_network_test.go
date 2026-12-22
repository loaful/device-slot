package p2p_test

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/tunnel"
)

// deniedLANNet is an endpoint whose OS refuses LAN sends with EHOSTUNREACH
// once denied is set, as macOS Local Network Privacy does to a worker whose
// SSH session closed. Sockets still open and still receive.
type deniedLANNet struct {
	*simEndpointNet
	denied *atomic.Bool
}

func (n *deniedLANNet) ListenUDP(network string, addr *net.UDPAddr) (transport.UDPConn, error) {
	c, err := n.simEndpointNet.ListenUDP(network, addr)
	if err != nil {
		return nil, err
	}
	return &deniedLANConn{UDPConn: c, denied: n.denied}, nil
}

type deniedLANConn struct {
	transport.UDPConn
	denied *atomic.Bool
}

func (c *deniedLANConn) refuse(addr net.Addr) error {
	if !c.denied.Load() {
		return nil
	}
	return &net.OpError{Op: "write", Net: "udp4", Source: c.LocalAddr(), Addr: addr, Err: os.NewSyscallError("sendto", syscall.EHOSTUNREACH)}
}

func (c *deniedLANConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if err := c.refuse(addr); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteTo(b, addr)
}

func (c *deniedLANConn) WriteToUDP(b []byte, addr *net.UDPAddr) (int, error) {
	if err := c.refuse(addr); err != nil {
		return 0, err
	}
	return c.UDPConn.WriteToUDP(b, addr)
}

func (c *deniedLANConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if err := c.refuse(addr); err != nil {
		return 0, 0, err
	}
	return c.UDPConn.WriteMsgUDP(b, oob, addr)
}

// A Host whose OS refuses LAN sends reports udp_blocked, not a timeout that
// reads like packet loss, whether the refusal starts before ICE selects a
// pair or right after it. The lease still falls back to relay.
func TestHostLocalNetworkDenialIsReportedAsUDPBlocked(t *testing.T) {
	for _, tc := range []struct {
		name           string
		afterSelection bool
	}{
		{"denied_during_ice", false},
		{"denied_after_pair_selected", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			bp, cerr, herr := runTestBootstrap(t, lend.TransportAuto, lend.TransportAuto, false, false)
			if cerr != nil || herr != nil {
				t.Fatalf("bootstrap: caller=%v host=%v", cerr, herr)
			}
			router := newSimRouter(0)
			defer router.Close()
			var denied atomic.Bool
			denied.Store(!tc.afterSelection)
			cNet := newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.20.0.1/24"))
			hNet := &deniedLANNet{
				simEndpointNet: newSimEndpointNet(router, makeSimIface(1, "en0", net.FlagUp, "10.20.0.2/24")),
				denied:         &denied,
			}
			metrics := make(chan p2p.DirectAttemptMetrics, 1)
			callerProv := &p2p.Provider{NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
				cfg.BaseNet = cNet
				return p2p.NewFilteredNet(cfg)
			}}
			hostProv := &p2p.Provider{
				NetFactory: func(cfg p2p.FilteredNetConfig) *p2p.FilteredNet {
					cfg.BaseNet = hNet
					return p2p.NewFilteredNet(cfg)
				},
				OnPairSelected:   func(string, *ice.Agent, *ice.CandidatePair) { denied.Store(true) },
				OnAttemptMetrics: func(_ string, m p2p.DirectAttemptMetrics) { metrics <- m },
			}

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			hCh := make(chan lend.HostNegotiateResult, 1)
			go func() {
				r, err := lend.NegotiateHostSession(ctx, lend.HostNegotiateParams{
					Boot: bp.hostBoot, HostPriv: bp.hostPriv, HostEphPriv: bp.hostEphPriv,
					ExpectedCallerPub: bp.callerSecret.CallerPub, DataDialer: bp.dataDialer,
					Direct: hostProv, DirectWaitCap: 5 * time.Second, LeaseDL: bp.leaseDL, CtlDL: bp.ctlDL,
				})
				if err != nil {
					t.Errorf("host negotiate: %v", err)
				}
				hCh <- r
			}()
			sess, err := lend.NegotiateCallerSession(ctx, lend.CallerNegotiateParams{
				HappyEyeballsDelay: -1,
				Boot:               bp.callerBoot, Secret: bp.callerSecret, DataDialer: bp.dataDialer,
				Direct: callerProv, DirectTimeout: 900 * time.Millisecond, LeaseDL: bp.leaseDL, CtlDL: bp.ctlDL,
			})
			if err != nil {
				t.Fatalf("caller negotiate: %v", err)
			}
			defer sess.Close()
			if hr := <-hCh; hr.Session != nil {
				defer hr.Session.Close()
			}
			if sess.Path() != tunnel.PathRelay {
				t.Fatalf("path = %q, want relay", sess.Path())
			}
			if m := <-metrics; m.FailureKind != p2p.FailureUDPBlocked {
				t.Fatalf("host failure = %q, want %q", m.FailureKind, p2p.FailureUDPBlocked)
			}
		})
	}
}
