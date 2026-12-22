package tunnel

import (
	"context"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// WakePeer tells the peer, which may still take its carrier for alive, that
// this side is recovering. It returns once the peer heard it, or when ctx
// ends. The wake lane is authenticated like a recovery ctl lane and carries
// nothing: the finished handshake is the message.
func (r RelayRecovery) WakePeer(ctx context.Context, rgens []uint64) error {
	return r.wakeLane(ctx, rgens, r.Caller != nil)
}

// AwaitWake returns nil once the peer said on its wake lane that it lost the
// carrier, or an error when ctx ends.
func (r RelayRecovery) AwaitWake(ctx context.Context, rgens []uint64) error {
	return r.wakeLane(ctx, rgens, r.Caller == nil)
}

func (r RelayRecovery) wakeLane(ctx context.Context, rgens []uint64, fromCaller bool) error {
	if len(rgens) == 0 || (r.Caller == nil) == (r.Host == nil) {
		return envelope.New(envelope.CodeInternal, "wake lane requires a generation and exactly one of caller or host auth")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	met := make(chan struct{}, len(rgens))
	for _, rgen := range rgens {
		go func() {
			for n := 0; ; n++ {
				if d := ladderBackoff(n); d > 0 {
					t := time.NewTimer(d)
					select {
					case <-t.C:
					case <-ctx.Done():
						t.Stop()
						return
					}
				}
				conn, _, err := r.handshake(ctx, WakeChannel(rgen, fromCaller), true, n)
				if err == nil {
					_ = conn.Close()
					met <- struct{}{}
					return
				}
				if ctx.Err() != nil {
					return
				}
			}
		}()
	}
	select {
	case <-met:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
