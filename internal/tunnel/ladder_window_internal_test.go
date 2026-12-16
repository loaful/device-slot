package tunnel

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// codex S3-10: slots 0..2 are genuinely refused for both roles (the CF
// Worker's 1008 for previously paired channels), and the Host's first
// connect on slot 0 ran out its bound, so slot 0 is suspect and retried
// until the pending TTL. The window must still reach slot 3, where both
// sides pair, instead of waiting out the 20 s TTL with slot 0 as its only
// member (past the 30 s grace when the timeout fell near the restore).
func TestLadderWindowSkipsExcludedSlotsPastASuspectBase(t *testing.T) {
	dead := map[string]bool{LadderChannel(1, 0): true, LadderChannel(1, 1): true, LadderChannel(1, 2): true}
	var mu sync.Mutex
	waiting := map[string]chan struct{}{}
	bounded := false
	try := func(role string) LadderTry {
		return func(ctx context.Context, ch string) (*EncryptedConn, bool, error) {
			mu.Lock()
			if role == "host" && ch == LadderChannel(1, 0) && !bounded {
				bounded = true
				mu.Unlock()
				// The connect bound ran out: the broker may hold this socket.
				return nil, true, envelope.New(envelope.CodeBrokerUnreachable, "dial broker data channel %s: timed out", ch)
			}
			if dead[ch] {
				mu.Unlock()
				return nil, true, &closeCodeError{code: 1008, err: envelope.New(envelope.CodeBrokerUnreachable, "websocket closed (code 1008)")}
			}
			if w, ok := waiting[ch]; ok {
				delete(waiting, ch)
				mu.Unlock()
				close(w)
				return nil, true, nil
			}
			w := make(chan struct{})
			waiting[ch] = w
			mu.Unlock()
			select {
			case <-w:
				return nil, true, nil
			case <-ctx.Done():
				mu.Lock()
				if waiting[ch] == w {
					delete(waiting, ch)
				}
				mu.Unlock()
				return nil, true, ctx.Err()
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	type out struct {
		res LadderResult
		err error
		at  time.Duration
	}
	start := time.Now()
	run := func(role string) <-chan out {
		ch := make(chan out, 1)
		go func() {
			res, err := DialLadder(ctx, LadderConfig{RGens: []uint64{1}, Try: try(role)})
			ch <- out{res, err, time.Since(start)}
		}()
		return ch
	}
	h, c := run("host"), run("caller")
	ho, co := <-h, <-c
	if ho.err != nil || co.err != nil {
		t.Fatalf("host %v at %v, caller %v at %v: the Host's window never left its suspect slot 0", ho.err, ho.at, co.err, co.at)
	}
	if ho.res.Slot != 3 || co.res.Slot != 3 {
		t.Fatalf("paired on host %d caller %d, want slot 3", ho.res.Slot, co.res.Slot)
	}
	if ho.at > 3*time.Second {
		t.Fatalf("paired at %v, want within the window widening (<= 3 s)", ho.at)
	}
}
