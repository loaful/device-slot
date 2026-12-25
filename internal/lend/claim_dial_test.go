package lend_test

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/leaseconn/leasetest"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/relayproto"
)

// What may become of one request to the broker.
const (
	lineFine       = ""
	lineLost       = "lost"        // it never arrives
	lineAnswerLost = "answer lost" // it arrives, and nothing comes back
	lineQuiet      = "quiet"       // the socket opens and carries nothing
	lineCut        = "cut"         // the connection ends without an answer
	lineSlow       = "slow"        // it arrives 11 s late
)

// badLine disturbs the requests of each role, one after the other; those beyond
// the list are fine.
type badLine struct {
	mu     sync.Mutex
	faults map[string][]string
	claims int // requests there were for the offer
}

func (l *badLine) requests() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.claims
}

func (l *badLine) serve(w http.ResponseWriter, r *http.Request, next http.Handler) {
	fault, role := lineFine, r.URL.Query().Get("role")
	l.mu.Lock()
	if role == relayproto.RoleClaim {
		l.claims++
	}
	if f := l.faults[role]; len(f) > 0 {
		fault, l.faults[role] = f[0], f[1:]
	}
	l.mu.Unlock()
	switch fault {
	case lineLost:
		<-r.Context().Done()
		return
	case lineCut:
		panic(http.ErrAbortHandler)
	case lineSlow:
		select {
		case <-time.After(11 * time.Second):
		case <-r.Context().Done():
			return
		}
	case lineAnswerLost, lineQuiet:
		w = deafWriter{w, fault == lineAnswerLost}
	}
	next.ServeHTTP(w, r)
}

// deafWriter gives the broker a connection that carries nothing either way,
// the answer to the upgrade included if mute.
type deafWriter struct {
	http.ResponseWriter
	mute bool
}

func (w deafWriter) WriteHeader(code int) {
	if !w.mute {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w deafWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, _, err := w.ResponseWriter.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	d := deafConn{c}
	return d, bufio.NewReadWriter(bufio.NewReader(d), bufio.NewWriter(d)), nil
}

type deafConn struct{ net.Conn }

func (c deafConn) Write(b []byte) (int, error) { return len(b), nil }

func (c deafConn) Read(b []byte) (int, error) {
	for {
		if _, err := c.Conn.Read(b); err != nil {
			return 0, err
		}
	}
}

// claimAgainst claims with a key of its own, as `borrow claim` does each time.
func claimAgainst(t *testing.T, ctx context.Context, h *offerHarness, o lend.ClaimOffer) (*lend.BootstrapResult, error) {
	t.Helper()
	cr, sec, err := lend.NewClaimRequest(o, lend.TransportRelay, false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Every claim has connections of its own, as every process has.
	client := &http.Client{Transport: relayproto.NewBrokerTransport(nil)}
	return lend.Claim(ctx, o, cr, []string{h.brokerURL}, lend.ClaimBootstrapOptions{HTTPClient: client, OpenLease: leasetest.Open, Key: sec.CallerPriv})
}

// A request that is lost, on the way or on the way back, or whose socket
// carries nothing, costs the claim about a second, and the link makes its one
// lease all the same: no request burns it, and none makes a second lease.
func TestAClaimSurvivesABadLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		claims []string // the claimer's requests
		offers []string // the offerer's from the claim on
		within time.Duration
		atMost int
	}{
		// After a socket that the broker paired, one request may come before the
		// offer is back.
		{"fine", nil, nil, time.Second, 1},
		{"request lost", []string{lineLost}, nil, 1800 * time.Millisecond, 2},
		{"answer lost", []string{lineAnswerLost}, nil, 2500 * time.Millisecond, 4},
		{"quiet socket", []string{lineQuiet}, nil, 1500 * time.Millisecond, 3},
		{"cut", []string{lineCut}, nil, time.Second, 2},
		{"two lost", []string{lineLost, lineLost}, nil, 2800 * time.Millisecond, 3},
		{"quiet twice", []string{lineQuiet, lineQuiet}, nil, 2500 * time.Millisecond, 5},
		{"quiet, and the offer's next request is lost", []string{lineQuiet}, []string{lineLost}, 4 * time.Second, 12},
		{"slow", []string{lineSlow, lineSlow, lineSlow}, nil, 12 * time.Second, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newOfferHarness(t)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
			ready := run.waitReady(t)
			o, err := lend.ParseClaimURL(ready.ClaimURL)
			if err != nil {
				t.Fatal(err)
			}
			line := &badLine{faults: map[string][]string{relayproto.RoleClaim: tc.claims, relayproto.RoleOffer: tc.offers}}
			h.line.Store(line)
			start := time.Now()
			res, err := claimAgainst(t, ctx, h, o)
			took := time.Since(start)
			if err != nil {
				t.Fatalf("no lease after %v: %v", took, err)
			}
			defer res.Close()
			if res.Grant.Ticket.LeaseID != ready.LeaseID {
				t.Errorf("the lease is %s, offered was %s", res.Grant.Ticket.LeaseID, ready.LeaseID)
			}
			if took > tc.within {
				t.Errorf("it took %v, want at most %v", took, tc.within)
			}
			if n := line.requests(); n > tc.atMost {
				t.Errorf("%d requests, want at most %d", n, tc.atMost)
			}
			if again, err := claimAgainst(t, ctx, h, o); err == nil {
				_ = again.Close()
				t.Error("the link made a second lease")
			}
			if n := strings.Count(auditText(t, h.stateDir), `"event":"lend_granted"`); n > 1 {
				t.Errorf("%d leases were granted", n)
			}
			cancel()
			run.wait(t)
		})
	}
}

// An offer that is not there, or that somebody else has, is refused by the
// first answer: nothing was lost, so nobody asks again.
func TestAClaimTakesACleanRefusal(t *testing.T) {
	t.Parallel()
	h := newOfferHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := h.start(ctx, h.config(androidDebugOffer, time.Minute), true)
	defer func() { cancel(); run.wait(t) }()
	o, err := lend.ParseClaimURL(run.waitReady(t).ClaimURL)
	if err != nil {
		t.Fatal(err)
	}
	other, err := lend.DialClaim(ctx, o, []string{h.brokerURL}, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer other.CloseNow()
	unknown := o
	unknown.RID = strings.Repeat("0", len(o.RID))
	for name, tc := range map[string]struct {
		offer lend.ClaimOffer
		code  envelope.Code
	}{"occupied": {o, envelope.CodeLendRouteOccupied}, "unknown": {unknown, envelope.CodeNotFound}} {
		line := &badLine{}
		h.line.Store(line)
		start := time.Now()
		_, err := claimAgainst(t, ctx, h, tc.offer)
		if envelope.As(err).Code != tc.code || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: %v, want %s", name, err, tc.code)
		}
		if n, took := line.requests(), time.Since(start); n != 1 || took > time.Second {
			t.Errorf("%s: %d requests in %v, want one", name, n, took)
		}
	}
}
