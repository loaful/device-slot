package tunnel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http/httptrace"
	"net/netip"
	"slices"
	"sync/atomic"

	"github.com/coder/websocket"
)

// AddressToken is the opaque name of a local address in a network digest.
func AddressToken(a netip.Addr) string {
	sum := sha256.Sum256([]byte(a.Unmap().WithZone("").String()))
	return hex.EncodeToString(sum[:8])
}

// LocalIP is the IP of a, the zero Addr when a is not an IP endpoint.
func LocalIP(a net.Addr) netip.Addr {
	if a == nil {
		return netip.Addr{}
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap().WithZone("")
}

// dialLane is dial that also reports the local IP of the lane's socket. That
// IP is the machine's own unless a local proxy carries the connection.
func dialLane(ctx context.Context, dial DataChannelDialer, leaseID, channel, role string) (*websocket.Conn, netip.Addr, error) {
	var local atomic.Pointer[netip.Addr]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) {
		a := LocalIP(i.Conn.LocalAddr())
		local.Store(&a)
	}})
	ws, err := dial(ctx, leaseID, channel, role)
	if a := local.Load(); a != nil {
		return ws, *a, err
	}
	return ws, netip.Addr{}, err
}

// laneAddrs lists the known local IPs of a carrier's sockets.
func (l *LanePair) laneAddrs() []netip.Addr {
	addrs := []netip.Addr{l.LocalAddr}
	if l.Data != nil {
		addrs = append(addrs, l.Data.localAddr)
	}
	if ctl, ok := l.Ctl.(*EncryptedConn); ok && ctl != nil {
		addrs = append(addrs, ctl.localAddr)
	}
	return slices.DeleteFunc(addrs, func(a netip.Addr) bool { return !a.IsValid() })
}

// LocalAddrs lists the local IPs the carrier's sockets are bound to, as far
// as they are known. It never leaves the process.
func (s *Session) LocalAddrs() []netip.Addr {
	if s == nil {
		return nil
	}
	return s.localAddrs
}
