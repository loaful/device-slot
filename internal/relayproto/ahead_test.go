package relayproto

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// aheadServer answers every request and counts its connections and those that
// a request used.
func aheadServer(t *testing.T) (url string, live, opened *atomic.Int32) {
	live, opened = new(atomic.Int32), new(atomic.Int32)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	ts.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateNew:
			opened.Add(1)
			live.Add(1)
		case http.StateClosed:
			live.Add(-1)
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.URL, live, opened
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal(what)
		}
	}
}

func get(t *testing.T, tr http.RoundTripper, url string) {
	t.Helper()
	resp, err := (&http.Client{Transport: tr, Timeout: 5 * time.Second}).Get(url)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestConnectAheadServesTheFirstRequests(t *testing.T) {
	url, live, opened := aheadServer(t)
	tr, drop := ConnectAhead(NewRoomTransport(nil, nil), url+"/slot", 3)
	defer drop()
	eventually(t, "no 3 connections ahead of a request", func() bool { return live.Load() == 3 })
	get(t, tr, url)
	get(t, tr, url)
	if n := opened.Load(); n != 3 {
		t.Fatalf("%d connections after two requests, want the 3 made ahead", n)
	}
	get(t, tr, url)
	eventually(t, "no other connection after the last was taken", func() bool { return opened.Load() == 4 })
	drop()
	eventually(t, "a dropped connection stayed open", func() bool { return live.Load() == 0 })
	get(t, tr, url) // still a transport
	if n := opened.Load(); n != 5 {
		t.Fatalf("%d connections, want none ahead any more", n)
	}
}

// A connection that failed, or that the broker may have given up, costs its
// request nothing but a new one.
func TestConnectAheadReplacesWhatIsNoUse(t *testing.T) {
	t.Parallel()
	url, live, _ := aheadServer(t)
	var dials atomic.Int32
	base := NewRoomTransport(nil, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) == 1 {
			return nil, net.ErrClosed
		}
		return dialTCP(ctx, network, addr)
	})
	tr, drop := ConnectAhead(base, url, 1)
	defer drop()
	get(t, tr, url)
	if n := dials.Load(); n != 2 {
		t.Fatalf("%d dials, want the failed one and its replacement", n)
	}

	tr, drop = ConnectAhead(NewRoomTransport(nil, nil), url, 1)
	defer drop()
	eventually(t, "no connection ahead", func() bool { return live.Load() == 1 })
	time.Sleep(aheadFor + 100*time.Millisecond)
	get(t, tr, url)
	eventually(t, "the old connection stayed open", func() bool { return live.Load() == 0 })
}
