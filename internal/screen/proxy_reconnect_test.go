package screen

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/tunnel"
)

type eofScreenSession struct {
	done chan struct{}
}

func (s *eofScreenSession) OpenScreen(context.Context, tunnel.ScreenOpenRequest) (*tunnel.ScreenLane, error) {
	lane, peer, _ := NewPipeLaneForTest(tunnel.PathRelay)
	_ = peer.Close() // immediate EOF before the hello timeout
	return lane, nil
}
func (s *eofScreenSession) Done() <-chan struct{} { return s.done }

// newBareProxy is a proxy without a socket or a lane.
func newBareProxy(ctx context.Context, cancel context.CancelFunc, cfg RemoteProxyConfig) *RemoteProxy {
	return &RemoteProxy{
		unixConnServer: &unixConnServer{ctx: ctx, cancel: cancel},
		cfg:            cfg,
		nowFn:          time.Now,
		waits:          map[uint64]proxyWait{},
		streamSubs:     map[*proxyLocal]struct{}{},
		locals:         map[*proxyLocal]struct{}{},
		creditKick:     make(chan struct{}, 1),
		changed:        make(chan struct{}),
	}
}

// A lane that ends before its hello is reported as slot_offline, worth a
// retry, not as a cancellation (S3-1).
func TestRegressionS3_1OpenProxyRemoteLaneDoesNotTurnEOFIntoCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newBareProxy(ctx, cancel, RemoteProxyConfig{Session: &eofScreenSession{done: make(chan struct{})}, InitialHelloTimeout: 5 * time.Second})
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
