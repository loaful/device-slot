package p2p_test

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/transport/v5"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/p2p"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

type arrival struct {
	frame []byte
	way   route.Way
}

// arrivals are the frames that reach r, until it closes.
func arrivals(r lend.UDPRoute) <-chan arrival {
	out := make(chan arrival, 256)
	go func() {
		defer close(out)
		buf := make([]byte, 2048)
		for {
			n, w, err := r.Read(buf)
			if err != nil {
				return
			}
			out <- arrival{bytes.Clone(buf[:n]), w}
		}
	}()
	return out
}

func routeFrame(tag byte) []byte { return append([]byte{0x80, tag}, make([]byte, 61)...) }

// await is the next arrival of a frame with tag.
func await(t *testing.T, in <-chan arrival, tag byte) arrival {
	t.Helper()
	for timeout := time.After(3 * time.Second); ; {
		select {
		case a, ok := <-in:
			if !ok {
				t.Fatal("the route ended")
			}
			if a.frame[1] == tag {
				return a
			}
		case <-timeout:
			t.Fatalf("frame %d did not arrive", tag)
		}
	}
}

func nothing(t *testing.T, in <-chan arrival, why string) {
	t.Helper()
	select {
	case a, ok := <-in:
		if ok {
			t.Fatalf("%s: frame %d arrived", why, a.frame[1])
		}
	case <-time.After(60 * time.Millisecond):
	}
}

// Either side gets another address: the route goes on from it, over sockets of
// its own, and is called what it is there.
func TestARouteGoesOnFromANewAddress(t *testing.T) {
	for name, callerMoves := range map[string]bool{"caller": true, "host": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			router := newSimRouter(2 * time.Millisecond)
			defer router.Close()
			nets := [2]*simEndpointNet{router.host("10.51.1.10/24"), router.host("10.51.1.20/24")}
			c, h := mustRound(t, granted(t, lend.TransportDirect, false), providerOn(nets[0]), providerOn(nets[1]), tunnel.PathDirectLAN, nil)
			exchange(t, c.r, h.r)
			moved, stayed, phone, gone := h.r, c.r, nets[1], "10.51.1.20"
			if callerMoves {
				moved, stayed, phone, gone = c.r, h.r, nets[0], "10.51.1.10"
			}
			atMoved, atStayed := arrivals(moved), arrivals(stayed)

			router.dropFromIP.Store(&gone)
			phone.ifaces = []*transport.Interface{makeSimIface(2, "en1", upBroadcast, "10.52.7.7/24")}
			if !moved.Rebind() {
				t.Fatal("nothing to go on with")
			}
			moved.Seek()
			if err := moved.Send(routeFrame(1)); err != nil {
				t.Fatal(err)
			}
			nothing(t, atStayed, "sent without a settled way")
			_ = moved.Ask(routeFrame(2))
			from := await(t, atStayed, 2)
			if from.way == nil || from.way.Known() {
				t.Fatalf("the new address arrived as %v", from.way)
			}
			_ = stayed.Send(routeFrame(3)) // still where it was
			nothing(t, atMoved, "sent to the old address")
			_ = stayed.Answer(from.way, routeFrame(4))
			back := await(t, atMoved, 4)
			if back.way == nil || !back.way.Known() {
				t.Fatalf("the peer's address arrived as %v", back.way)
			}
			moved.Settle(back.way)
			stayed.Settle(from.way)
			for tag, dir := range map[byte]struct {
				from lend.UDPRoute
				at   <-chan arrival
			}{5: {moved, atStayed}, 6: {stayed, atMoved}} {
				_ = dir.from.Send(routeFrame(tag))
				if a := await(t, dir.at, tag); a.way != nil {
					t.Fatal("a frame on the settled way is not told as such")
				}
			}
			if moved.Path() != tunnel.PathDirectP2P || stayed.Path() != tunnel.PathDirectP2P {
				t.Fatalf("across two networks the route is %q and %q", moved.Path(), stayed.Path())
			}
			_, _ = moved.Close(), stayed.Close()
			waitFor(t, "the sockets of the closed routes", func() bool { return router.open() == 0 })
		})
	}
}

// A source that no candidate could have named is never heard.
func TestAFrameFromAFilteredSourceIsNotHeard(t *testing.T) {
	router := newSimRouter(0)
	defer router.Close()
	c, h := mustRound(t, granted(t, lend.TransportDirect, false), providerOn(router.host("10.53.1.1/24")), providerOn(router.host("10.53.1.2/24")), "", nil)
	exchange(t, c.r, h.r)
	in := arrivals(h.r)
	router.mu.Lock()
	var at []*simUDPConn
	for ap, s := range router.sockets {
		if ap.Addr() == netip.MustParseAddr("10.53.1.2") {
			at = append(at, s)
		}
	}
	router.mu.Unlock()
	say := func(ip string, port int, tag byte) {
		for _, s := range at {
			s.deliver(simPacket{data: routeFrame(tag), from: &net.UDPAddr{IP: net.ParseIP(ip), Port: port}})
		}
	}
	for _, from := range []struct {
		ip   string
		port int
	}{
		{"127.0.0.1", 40000}, {"169.254.169.254", 40000}, {"198.18.0.7", 40000}, {"224.0.0.1", 40000}, {"100.100.100.200", 40000},
		{"10.53.1.9", 53}, {"10.53.1.9", 5353}, {"10.53.1.9", 11211}, {"fd00::9", 40000}, {"2002:a35::9", 40000},
	} {
		say(from.ip, from.port, 9)
		nothing(t, in, from.ip)
	}
	say("10.53.1.9", 40000, 8)
	if a := await(t, in, 8); a.way == nil || a.way.Known() {
		t.Fatalf("an address nobody named arrived as %v", a.way)
	}
}

// No socket is opened for a route that is closed or that the lease no longer
// allows.
func TestNoSocketAfterTheRight(t *testing.T) {
	over := errors.New("the lease is over")
	for name, tc := range map[string]struct {
		end func(r lend.UDPRoute, expired *atomic.Bool)
	}{
		"closed":  {func(r lend.UDPRoute, _ *atomic.Bool) { _ = r.Close() }},
		"expired": {func(_ lend.UDPRoute, e *atomic.Bool) { e.Store(true) }},
	} {
		t.Run(name, func(t *testing.T) {
			router := newSimRouter(0)
			defer router.Close()
			phone := router.host("10.54.1.1/24")
			var opened atomic.Pointer[p2p.FilteredNet]
			caller := providerOn(phone)
			caller.OnFilteredNetCreated = func(_ string, n *p2p.FilteredNet) { opened.Store(n) }
			var expired atomic.Bool
			c, h := mustRound(t, granted(t, lend.TransportDirect, false), caller, providerOn(router.host("10.54.1.2/24")), "", func(role string, p *lend.RoundParams) {
				if role == "caller" {
					p.CheckDeadline = func() error {
						if expired.Load() {
							return over
						}
						return nil
					}
				}
			})
			exchange(t, c.r, h.r)
			tc.end(c.r, &expired)
			before := opened.Load().UDPSocketsOpened()
			phone.ifaces = []*transport.Interface{makeSimIface(1, "en0", upBroadcast, "10.54.1.77/24")}
			time.Sleep(20 * time.Millisecond) // a close ends its sockets in the background
			if c.r.Rebind() || opened.Load().UDPSocketsOpened() != before {
				t.Fatal("the route opened a socket")
			}
		})
	}
}
