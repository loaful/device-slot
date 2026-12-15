package cli

// Teardown of the harness's own fakes must return with a silent or stuck
// peer (review S1-6): the fake device closes a connection accepted after
// shutdown took its snapshot, and the TCP impairment proxy stops waiting on
// a blackhole or a delivery time once closed.

import (
	"net"
	"testing"
	"time"
)

func hxReturnsWithin(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %s", what, d)
	}
}

func TestHXDeviceShutdownClosesConnAcceptedDuringShutdown(t *testing.T) {
	accepted, proceed := make(chan struct{}), make(chan struct{})
	dev := startHXDevice(t, "USB-HX-T", 33*time.Millisecond)
	hook := func() {
		close(accepted)
		<-proceed
	}
	dev.afterAccept.Store(&hook)
	c, err := net.Dial("tcp4", dev.addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close() // a silent peer: never sends a request
	<-accepted
	shut := make(chan struct{})
	go func() {
		defer close(shut)
		dev.shutdown()
	}()
	<-dev.closing // shutdown took its connection snapshot
	close(proceed)
	select {
	case <-shut:
	case <-time.After(3 * time.Second):
		t.Fatal("fake device shutdown hung on a connection accepted during shutdown")
	}
}

func TestHXTCPProxyCloseWithBlackholedSilentPeer(t *testing.T) {
	up, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	go func() {
		for {
			c, err := up.Accept()
			if err != nil {
				return
			}
			defer c.Close() // never reads or writes
		}
	}()
	px, err := startHXTCPProxy(up.Addr().String(), hxProfile{OneWay: 50 * time.Millisecond}, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp4", px.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	px.blackhole.Store(true)
	if _, err := c.Write([]byte("held by the blackhole")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond) // the chunk is queued behind the blackhole
	hxReturnsWithin(t, 3*time.Second, "TCP proxy Close under blackhole", px.Close)
}
