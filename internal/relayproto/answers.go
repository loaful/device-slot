package relayproto

import (
	"context"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// A request to the broker, or its answer, may get lost, and then nothing ever
// comes. Whoever waits for one makes another beside it, and never ends the
// first: that may only be slow, and what the broker does about a request it
// has got, it does although nobody waits for it any more. How soon the other
// one follows is decided by what is known of the broker at that moment:
//
//   - It answered a request that was made at about the same time or later: this
//     one is lost once it takes much longer than that one, and the next follows.
//   - It answered none: either this one is lost or the broker is slow. One
//     asker for all, the lead, tries it a few more times, and the rest wait for
//     what comes of it, so that a broker that takes 11 s is not asked for
//     everything over and over.
const (
	// leadAgain is well above what an answer takes, also from a broker far away.
	leadAgain = time.Second
	// slowAgain is the distance of the next ones, above the slowest broker that
	// still gets a lease through.
	slowAgain = 12 * time.Second
	// answersFor is how much older than a request an answered one may be and
	// still tell that the broker answers.
	answersFor = 5 * time.Second
	// overdueAtLeast and overdueFactor make up OverdueAfter.
	overdueAtLeast = 500 * time.Millisecond
	overdueFactor  = 3
)

// LeadTries is how many requests a lead makes a second apart, all without any
// answer, that asks for nothing but its own.
const LeadTries = 3

// Answers is what some requests to one broker know of each other.
type Answers struct {
	mu    sync.Mutex
	asked time.Time     // the last request that was answered
	took  time.Duration // the slowest answer to those within answersFor of it
	news  chan struct{}
}

// Answered records that the request made at asked has its answer now.
func (a *Answers) Answered(asked time.Time) { a.answered(asked, time.Since(asked)) }

func (a *Answers) answered(asked time.Time, took time.Duration) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.asked.IsZero() || asked.Sub(a.asked) > answersFor {
		a.took = 0
	}
	a.took = max(a.took, took)
	if asked.After(a.asked) {
		a.asked = asked
	}
	if a.news != nil {
		close(a.news)
		a.news = nil
	}
}

// Again is when a request made at asked, the last of so many tries, is made
// once more if it still has no answer. lead is how many the asker may make a
// second apart while nothing is answered, 0 if another one leads. The time may
// change with every answer to another request, which news tells.
func (a *Answers) Again(asked time.Time, tries, lead int) (at time.Time, news <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.news == nil {
		a.news = make(chan struct{})
	}
	wait := slowAgain
	switch {
	case !a.asked.IsZero() && asked.Sub(a.asked) <= answersFor:
		wait = OverdueAfter(a.took)
	case tries < lead:
		wait = leadAgain
	}
	return asked.Add(wait), a.news
}

// OverdueAfter is how long the broker may take for one round trip, when it took
// this long for another: an answer to a request, or to a ping on a new socket.
// What is not there by then is lost.
func OverdueAfter(took time.Duration) time.Duration {
	return max(overdueAtLeast, overdueFactor*took)
}

// Prove pings ws, which somebody must read, and calls proven once the broker's
// end answers. It returns pingAlone later. By then the ping has gone out, unless
// this machine is very busy, and shares no packet with what is written next:
// that may be a large one, which gets lost and says nothing about the socket
// (LargePacket). Where they do share one, the socket may be replaced for nothing.
func Prove(ctx context.Context, ws *websocket.Conn, proven func()) {
	began := make(chan struct{})
	go func() {
		close(began)
		if ws.Ping(ctx) == nil {
			proven()
		}
	}()
	<-began
	time.Sleep(pingAlone)
}

// pingAlone is enough for whoever passes the ping on to take it by itself.
const pingAlone = 3 * time.Millisecond

// LargePacket is more than one TCP segment carries. Some ways to the broker lose
// every full segment without a word (a tunnel with a smaller MTU). TCP finds
// out after it has sent the first one again three times, 1.4 s, and sends
// smaller ones on that connection from then on. So a side that knows that it
// will have to send much on a connection sends this much of nothing as soon as
// it can, while it has nothing else to wait for.
const LargePacket = 1500

// WithAsked returns a context whose request calls asked when it goes out on its
// connection: from then on the broker may have it.
func WithAsked(ctx context.Context, asked func()) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { asked() }})
}
