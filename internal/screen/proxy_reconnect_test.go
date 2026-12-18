package screen

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

// carrierSwapSession is a RemoteScreenSession whose carrier is replaced
// while the proxy's first reopen is failing on the old one.
type carrierSwapSession struct {
	mu      sync.Mutex
	changed chan struct{}
	opens   []time.Time
	fails   []time.Time
	stop    context.CancelFunc
	done    chan struct{}
}

func (s *carrierSwapSession) CarrierChanged() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.changed
}

func (s *carrierSwapSession) OpenScreen(ctx context.Context, _ tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opens = append(s.opens, time.Now())
	if len(s.opens) == 1 {
		// The first open runs on the carrier the Host already closed; the
		// Caller publishes the replacement while it fails.
		close(s.changed)
		s.changed = make(chan struct{})
		s.fails = append(s.fails, time.Now())
		return nil, envelope.New(envelope.CodeSlotOffline, "read/write on closed pipe")
	}
	s.stop() // the second open is the one under test: end the loop
	return nil, envelope.New(envelope.CodeSlotOffline, "stop")
}

func (s *carrierSwapSession) Done() <-chan struct{} { return s.done }
func (s *carrierSwapSession) MarkScreenBudgetHit()  {}

// A carrier published while a reopen fails on the carrier it replaced is
// retried at once, not after the backoff: when the Host publishes and
// closes the old carrier before the Caller's Commit returns, the first
// reopen lands on the old carrier, and waiting out the 100 ms backoff added
// that much to every such cut (spec §12 glitch budget; D1loss25open).
func TestProxyReconnectSkipsBackoffWhenTheCarrierChangesDuringAFailedOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &carrierSwapSession{changed: make(chan struct{}), stop: cancel, done: make(chan struct{})}
	p := &RemoteProxy{
		unixConnServer: &unixConnServer{ctx: ctx, cancel: cancel},
		cfg:            RemoteProxyConfig{Session: sess, ReconnectBudget: 5 * time.Second},
		nowFn:          time.Now,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
	}
	p.wg.Add(1)
	go runProxyReconnect(p)
	p.wg.Wait()

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.opens) != 2 {
		t.Fatalf("opens = %d, want 2", len(sess.opens))
	}
	if d := sess.opens[1].Sub(sess.fails[0]); d >= proxyBackoff[1]/2 {
		t.Fatalf("the retry on the new carrier waited %v (backoff %v), want at once", d, proxyBackoff[1])
	}
}

type eofScreenConn struct {
	net.Conn
}

func (eofScreenConn) TxBytes() uint64     { return 0 }
func (eofScreenConn) RxBytes() uint64     { return 0 }
func (eofScreenConn) TxFrames() uint64    { return 0 }
func (eofScreenConn) RxFrames() uint64    { return 0 }
func (eofScreenConn) RxWireBytes() uint64 { return 0 }
func (eofScreenConn) WireCostForPayload(n int) (uint64, uint64) {
	return 1, uint64(n)
}

type eofScreenSession struct {
	done chan struct{}
}

func (s *eofScreenSession) OpenScreen(context.Context, tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	c1, c2 := net.Pipe()
	_ = c2.Close() // immediate EOF before helloCtx expires
	i1, i2 := net.Pipe()
	_ = i2.Close()
	return &tunnel.ScreenLane{Video: eofScreenConn{c1}, Input: eofScreenConn{i1}, Gen: 1}, nil
}
func (s *eofScreenSession) Done() <-chan struct{} { return s.done }
func (s *eofScreenSession) MarkScreenBudgetHit()  {}

// TestRegressionS3_1OpenProxyRemoteLaneDoesNotTurnEOFIntoCancellation verifies
// that openProxyRemoteLane captures helloCtx.Err() BEFORE calling helloCancel()
// so an immediate read/EOF error reports CodeSlotOffline rather than
// context.Canceled (S3-1).
func TestRegressionS3_1OpenProxyRemoteLaneDoesNotTurnEOFIntoCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &eofScreenSession{done: make(chan struct{})}
	p := &RemoteProxy{
		unixConnServer: &unixConnServer{ctx: ctx, cancel: cancel},
		cfg:            RemoteProxyConfig{Session: sess, InitialHelloTimeout: 5 * time.Second},
		nowFn:          time.Now,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
	}
	p.openMu.Lock()
	_, _, err := openProxyRemoteLane(p, ctx)
	p.openMu.Unlock()
	if err == nil {
		t.Fatalf("expected EOF error from closed remote screen lane")
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("openProxyRemoteLane misclassified immediate EOF as context.Canceled: %v", err)
	}
	if envelope.As(err).Code != envelope.CodeSlotOffline {
		t.Fatalf("expected CodeSlotOffline on remote hello EOF, got %v", err)
	}
}
