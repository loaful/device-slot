package session

import (
	"context"
	"errors"
	"time"
)

// DefaultRaceDelay is the Happy Eyeballs delay of a recovery race (v0.9.0
// spec §7, §8: an auto lease races again at 0/700 ms).
const DefaultRaceDelay = 700 * time.Millisecond

// RaceRecover is the recovery of an auto lease: the direct path at t=0 and
// the relay path at delay. On the Caller the relay starts at delay, or at
// once when the direct path fails first; the first carrier ready is
// returned for the Commit, the other attempt is cancelled, and a carrier it
// still produces is closed. On the Host both start at once (no Host timer),
// and each returns only a carrier the Caller committed on, so the first one
// is the Caller's choice.
func RaceRecover(direct, relay RecoverFunc, delay time.Duration, caller bool) RecoverFunc {
	if delay <= 0 {
		delay = DefaultRaceDelay
	}
	return func(ctx context.Context, r Round) (Carrier, error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		type out struct {
			c   Carrier
			err error
		}
		results := make(chan out, 2)
		run := func(f RecoverFunc) {
			go func() {
				c, err := f(ctx, r)
				results <- out{c, err}
			}()
		}
		run(direct)
		started, pending := 1, 1
		var timer <-chan time.Time
		if caller {
			t := time.NewTimer(delay)
			defer t.Stop()
			timer = t.C
		} else {
			run(relay)
			started, pending = 2, 2
		}
		var errs []error
		for pending > 0 || started < 2 {
			select {
			case <-timer:
				timer = nil
				run(relay)
				started++
				pending++
			case o := <-results:
				pending--
				if o.err == nil && o.c != nil {
					cancel()
					// Close whatever the other attempt still produces.
					go func(n int) {
						for ; n > 0; n-- {
							if late := <-results; late.c != nil {
								_ = late.c.Close()
							}
						}
					}(pending)
					return o.c, nil
				}
				errs = append(errs, o.err)
				if timer != nil {
					// The direct path failed before the delay: dial relay now.
					timer = nil
					run(relay)
					started++
					pending++
				}
			}
		}
		return nil, errors.Join(errs...)
	}
}
