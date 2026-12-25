package lend

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/relayproto"
)

const (
	// ClaimBound is how long a claim tries to reach the offer.
	ClaimBound = 30 * time.Second
	// claimAgain is how soon a request follows one that was cut off.
	claimAgain = 100 * time.Millisecond
	// maxRewait bounds the wait for the offer, which has to wait at the broker
	// again after its claimer went.
	maxRewait = 2 * time.Second
	// claimAhead is one connection for the request and one to ask again on,
	// which then costs no round trips for TCP and TLS.
	claimAhead = 2
)

var errQuiet = errors.New("the claim's socket is quiet")

// Claim makes the lease of o: it finds the offer at the broker and runs
// RunClaimBootstrap with it. Close of the result ends the connection too.
//
// A request to the broker may get lost, its answer as well, and a socket may
// open and carry nothing. Then Claim asks again, as long as it has not sent the
// ClaimRequest on any of them: only that seals the offer, so the link still
// makes one lease at most. What the broker makes of a second request says what
// became of the first. It pairs the offer with one claimer, so a second one
// that gets through means that the first never arrived, and one refused as
// occupied that the first did and only its answer is missing. Claim lets go of
// that one, and the offer, whose claimer went without a word, waits again.
func Claim(ctx context.Context, o ClaimOffer, cr ClaimRequest, configuredBrokers []string, opts ClaimBootstrapOptions) (*BootstrapResult, error) {
	dctx, cancel := context.WithTimeout(ctx, ClaimBound)
	defer cancel()
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if _, err := claimEndpoint(o, configuredBrokers, now()); err != nil {
		return nil, err // before any connection
	}
	client := opts.HTTPClient
	if client == nil {
		tr, drop := relayproto.ConnectAhead(sharedBrokerTransport, o.BrokerURL, claimAhead)
		defer drop()
		client = &http.Client{Transport: tr}
	}
	d := &claimDial{ctx: dctx, outcomes: make(chan claimOutcome), ask: func(ctx context.Context) (*websocket.Conn, error) {
		return DialClaim(ctx, o, configuredBrokers, now(), client)
	}}
	for {
		ws, took, err := d.next()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		res, err := claimOver(ctx, ws, took, o, cr, opts)
		if err == nil {
			return res, nil
		}
		var cbe *ClaimBootstrapError
		if ctx.Err() != nil || !errors.As(err, &cbe) || !cbe.Fresh {
			return nil, err
		}
		d.lose(took)
	}
}

// quietWatch decides once whether the claim's socket is quiet or was met. The
// ClaimRequest goes out only on one that was met, and only a quiet one is given
// up for another, so met waits for a timer that has fired already.
type quietWatch struct {
	once   sync.Once
	timer  *time.Timer
	giveUp func()
	quiet  bool
}

func watchQuiet(within time.Duration, giveUp func()) *quietWatch {
	w := &quietWatch{giveUp: giveUp}
	w.timer = time.AfterFunc(within, w.expire)
	return w
}

func (w *quietWatch) expire() {
	w.once.Do(func() {
		w.quiet = true
		w.giveUp()
	})
}

// met says that something came back. false: too late, it was given up.
func (w *quietWatch) met() bool {
	w.timer.Stop()
	w.once.Do(func() {})
	return !w.quiet
}

// claimOver runs the bootstrap over one socket. It gives the socket up while
// nothing at all came back on it: the pong comes from the broker, so a slow
// offerer is not taken for a dead line.
func claimOver(ctx context.Context, ws *websocket.Conn, took time.Duration, o ClaimOffer, cr ClaimRequest, opts ClaimBootstrapOptions) (*BootstrapResult, error) {
	actx, giveUp := context.WithCancelCause(ctx)
	watch := watchQuiet(relayproto.OverdueAfter(took), func() { giveUp(errQuiet) })
	opts.met = watch.met
	cctx, end := context.WithCancel(ctx)
	conn := WSToNetConn(cctx, ws)
	relayproto.Prove(cctx, ws, func() { watch.met() })
	res, err := RunClaimBootstrap(actx, conn, o, cr, opts)
	if quiet := !watch.met(); err != nil {
		end()
		_ = ws.CloseNow()
		if quiet {
			err = &ClaimBootstrapError{Err: envelope.New(envelope.CodeBrokerUnreachable, "the relay's connection for the claim carries nothing"), Fresh: true}
		}
		giveUp(nil)
		return nil, err
	}
	res.Signaling.cleanup = func() {
		giveUp(nil)
		end()
		_ = ws.CloseNow()
	}
	return res, nil
}

// claimDial makes the requests of one claim.
type claimDial struct {
	ctx      context.Context
	ask      func(context.Context) (*websocket.Conn, error)
	outcomes chan claimOutcome
	answers  relayproto.Answers

	tries   int
	live    []*claimTry
	lost    bool          // the broker may have had a request that is over now
	took    time.Duration // of the last answer
	startAt time.Time     // when the next request is due; zero: when the last one is overdue
	endAt   time.Time     // when the live ones have had their time after an "occupied"
	missed  int           // requests since lost that came before the offer was back
}

type claimTry struct {
	cancel  context.CancelFunc
	askedCh chan struct{}
	asked   time.Time // once askedCh is closed
}

type claimOutcome struct {
	try *claimTry
	ws  *websocket.Conn
	err error
}

// lose says that the socket next returned is gone, unused.
func (d *claimDial) lose(took time.Duration) {
	d.lost, d.missed = true, 0
	// The broker tells the offer, which connects, two round trips, and asks. A
	// request that comes half a round trip after that finds it.
	d.startAt = time.Now().Add(min(7*took/2, maxRewait))
}

func (d *claimDial) start() {
	ctx, cancel := context.WithCancel(d.ctx)
	t := &claimTry{cancel: cancel, askedCh: make(chan struct{})}
	d.live, d.tries, d.startAt = append(d.live, t), d.tries+1, time.Time{}
	go func() {
		ws, err := d.ask(relayproto.WithAsked(ctx, func() {
			t.asked = time.Now()
			close(t.askedCh)
		}))
		select {
		case d.outcomes <- claimOutcome{t, ws, err}:
		case <-ctx.Done():
			if ws != nil {
				_ = ws.CloseNow()
			}
		}
	}()
}

// drop ends every request under way.
func (d *claimDial) drop() {
	for _, t := range d.live {
		t.cancel()
	}
	d.live = nil
}

func (t *claimTry) isAsked() bool {
	select {
	case <-t.askedCh:
		return true
	default:
		return false
	}
}

// next returns the first socket the broker opens for the claim, and how long
// its answer took.
func (d *claimDial) next() (*websocket.Conn, time.Duration, error) {
	defer d.drop()
	if d.startAt.IsZero() {
		d.start()
	}
	var refusal error // the last one that need not be the end
	for {
		var (
			due   time.Time
			asked <-chan struct{}
		)
		switch {
		case !d.endAt.IsZero():
			due = d.endAt
		case !d.startAt.IsZero():
			due = d.startAt
		default:
			if last := d.live[len(d.live)-1]; last.isAsked() {
				due, _ = d.answers.Again(last.asked, d.tries, relayproto.LeadTries)
			} else {
				asked, due = last.askedCh, time.Now().Add(ClaimBound)
			}
		}
		timer := time.NewTimer(time.Until(due))
		select {
		case <-d.ctx.Done():
			timer.Stop()
			if refusal == nil {
				refusal = envelope.New(envelope.CodeBrokerUnreachable, "the broker did not answer the claim in time")
			}
			return nil, 0, refusal
		case <-asked:
		case <-timer.C:
			if !d.endAt.IsZero() {
				d.drop()
				d.lose(d.took)
				d.endAt = time.Time{}
			} else {
				d.start()
			}
		case r := <-d.outcomes:
			i := slices.Index(d.live, r.try)
			if i < 0 { // dropped meanwhile
				if r.ws != nil {
					_ = r.ws.CloseNow()
				}
				break
			}
			d.live = slices.Delete(d.live, i, i+1)
			if r.err == nil {
				d.endAt = time.Time{}
				// The context of a dial does not outlive it.
				took := time.Since(r.try.asked)
				return r.ws, took, nil
			}
			if again := d.failed(r); !again {
				return nil, 0, r.err
			}
			refusal = r.err
		}
		timer.Stop()
	}
}

// failed says whether the claim goes on after r.
func (d *claimDial) failed(r claimOutcome) bool {
	code := envelope.As(r.err).Code
	switch {
	case !r.try.isAsked():
		if len(d.live) == 0 {
			return d.retryAfter(claimAgain, d.lost)
		}
		return true
	case code == envelope.CodeBrokerUnreachable: // cut off; the broker may have paired it
		d.lost = true
		return d.retryAfter(claimAgain, true)
	}
	d.took = time.Since(r.try.asked)
	d.answers.Answered(r.try.asked)
	switch {
	case code == envelope.CodeLendRouteOccupied && len(d.live) > 0:
		// An earlier request has the offer. Its answer is lost, once it takes
		// much longer than this one.
		if d.endAt.IsZero() {
			first := time.Now()
			if d.live[0].isAsked() {
				first = d.live[0].asked
			}
			d.endAt = first.Add(relayproto.OverdueAfter(d.took))
		}
		return true
	case code == envelope.CodeLendRouteOccupied || code == envelope.CodeNotFound:
		d.missed++
		return d.retryAfter(min(max(claimAgain, d.took)<<min(d.missed-1, 5), maxRewait), d.lost)
	}
	return false
}

func (d *claimDial) retryAfter(wait time.Duration, ok bool) bool {
	if ok && d.endAt.IsZero() {
		d.startAt = time.Now().Add(wait)
	}
	return ok
}
