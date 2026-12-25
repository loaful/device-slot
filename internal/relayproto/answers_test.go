package relayproto

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// When a request without an answer is made again depends on what the broker
// did about the others.
func TestWhenARequestIsMadeAgain(t *testing.T) {
	type answer struct{ asked, took time.Duration } // asked: before the request
	const ms = time.Millisecond
	for _, tc := range []struct {
		name    string
		answers []answer
		tries   int
		lead    int
		want    time.Duration
	}{
		{"nothing known, the lead", nil, 1, LeadTries, leadAgain},
		{"nothing known, the lead's second", nil, 2, LeadTries, leadAgain},
		{"nothing known, the lead has asked enough", nil, LeadTries, LeadTries, slowAgain},
		{"nothing known, another", nil, 1, 0, slowAgain},
		{"a fast broker", []answer{{0, 20 * ms}}, 1, 0, overdueAtLeast},
		{"a broker far away", []answer{{0, 400 * ms}}, 1, 0, 1200 * ms},
		{"the slowest of the answers counts", []answer{{0, 400 * ms}, {-10 * ms, 20 * ms}}, 1, 0, 1200 * ms},
		{"however often it was asked", []answer{{0, 20 * ms}}, 5, 0, overdueAtLeast},
		{"a slow broker", []answer{{0, 11 * time.Second}}, 1, LeadTries, 33 * time.Second},
		{"an answer from long ago", []answer{{answersFor + time.Second, 20 * ms}}, 1, LeadTries, leadAgain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a Answers
			// The answers are in at the time of the test: the requests are as old
			// as the slowest of them.
			var slowest time.Duration
			for _, x := range tc.answers {
				slowest = max(slowest, x.took)
			}
			now := time.Now()
			for _, x := range tc.answers {
				a.answered(now.Add(-slowest-x.asked), x.took)
			}
			at, _ := a.Again(now.Add(-slowest), tc.tries, tc.lead)
			if got := at.Sub(now.Add(-slowest)); got != tc.want {
				t.Errorf("again after %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAnAnswerIsNewsToWhoeverWaits(t *testing.T) {
	var a Answers
	asked := time.Now()
	_, news := a.Again(asked, 1, 0)
	select {
	case <-news:
		t.Fatal("news of nothing")
	default:
	}
	a.Answered(asked)
	select {
	case <-news:
	case <-time.After(time.Second):
		t.Fatal("an answer was no news")
	}
}

type writeTimes struct {
	net.Conn
	last *atomic.Int64
}

func (c writeTimes) Write(b []byte) (int, error) {
	c.last.Store(time.Now().UnixNano())
	return c.Conn.Write(b)
}

// Whoever passes a new socket's ping on must have taken it before the next
// packet comes: a large one that is lost would take the ping with it, and the
// socket would count as quiet.
func TestTheProofGoesAheadByItself(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, _, _ = ws.Read(r.Context())
		_ = ws.CloseNow()
	}))
	defer srv.Close()
	var last atomic.Int64
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := new(net.Dialer).DialContext(ctx, network, addr)
		return writeTimes{c, &last}, err
	}}}
	var ahead time.Duration
	for range 5 { // a busy machine may hold the ping up
		ws, _, err := websocket.Dial(t.Context(), srv.URL, &websocket.DialOptions{HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		last.Store(0)
		Prove(t.Context(), ws, func() {})
		if at := last.Load(); at != 0 {
			ahead = max(ahead, time.Since(time.Unix(0, at)))
		}
		_ = ws.CloseNow()
	}
	if ahead < pingAlone/2 {
		t.Errorf("the ping was %v ahead of what follows, want about %v", ahead, pingAlone)
	}
}
