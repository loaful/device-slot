package p2p_test

import (
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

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
// reads like packet loss. The lease may still go on over the relay.
func TestHostLocalNetworkDenialIsReportedAsUDPBlocked(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	var denied atomic.Bool
	denied.Store(true)
	host := providerOn(&deniedLANNet{simEndpointNet: router.host("10.20.0.2/24"), denied: &denied})
	var failure p2p.DirectFailureKind
	host.OnAttemptMetrics = func(_ string, m p2p.DirectAttemptMetrics) { failure = m.FailureKind }
	c, h := runRound(t, t.Context(), granted(t, lend.TransportAuto, false), providerOn(router.host("10.20.0.1/24")), host,
		func(_ string, p *lend.RoundParams) { p.Timeout = 900 * time.Millisecond })
	if c.fallback() == "" || h.fallback() == "" {
		t.Fatalf("caller %v, host %v, want failures of reachability", c.err, h.err)
	}
	if failure != p2p.FailureUDPBlocked {
		t.Fatalf("host failure = %q, want %q", failure, p2p.FailureUDPBlocked)
	}
}

// A refusal after the round is silence on the route, as any loss is: the
// selector above judges it by that. The route works again when it is over.
func TestARefusalAfterTheRoundIsSilence(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	var denied atomic.Bool
	host := providerOn(&deniedLANNet{simEndpointNet: router.host("10.20.0.2/24"), denied: &denied})
	c, h := mustRound(t, granted(t, lend.TransportAuto, false), providerOn(router.host("10.20.0.1/24")), host, tunnel.PathDirectLAN, nil)
	exchange(t, c.r, h.r)
	denied.Store(true)
	refused := append([]byte{0x81}, make([]byte, 40)...)
	if err := h.r.Send(refused); err != nil {
		t.Fatalf("a refused frame ended the route: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	denied.Store(false)
	exchange(t, c.r, h.r) // whose first frame to arrive is not the refused one
}
