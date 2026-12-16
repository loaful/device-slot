package session

import (
	"context"
	"errors"
	"time"
)

// DefaultRaceDelay is the Happy Eyeballs delay of a recovery race (v0.9.0
// spec §7, §8: an auto lease races again at 0/700 ms).
const DefaultRaceDelay = 700 * time.Millisecond

// FatalRecovery marks a recovery attempt's failure that no other path may
// cure: a completed pin, binding, fence or policy failure (spec §7: only a
// pure reachability failure falls back). RaceRecover returns it without
// starting or keeping the other path, and Link ends the lease on it.
type FatalRecovery struct{ Err error }

func (e *FatalRecovery) Error() string { return e.Err.Error() }
func (e *FatalRecovery) Unwrap() error { return e.Err }

// Fatal wraps err as a FatalRecovery (nil stays nil).
func Fatal(err error) error {
	if err == nil {
		return nil
	}
	return &FatalRecovery{Err: err}
}

// IsFatal reports whether err carries a FatalRecovery.
func IsFatal(err error) bool {
	var f *FatalRecovery
	return errors.As(err, &f)
}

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
		// fatal returns a completed non-reachability failure: the other
		// attempt is cancelled and whatever it still produces is closed.
		fatal := func(err error, n int) (Carrier, error) {
			cancel()
			go func() {
				for ; n > 0; n-- {
					if late := <-results; late.c != nil {
						_ = late.c.Close()
					}
				}
			}()
			return nil, err
		}
		for pending > 0 || started < 2 {
			select {
			case <-timer:
				timer = nil
				run(relay)
				started++
				pending++
			case o := <-results:
				pending--
				if IsFatal(o.err) {
					return fatal(o.err, pending)
				}
				if o.err == nil && o.c != nil {
					// A completed failure that is already queued wins over
					// a ready carrier: its class is not lost by arrival order.
					select {
					case o2 := <-results:
						pending--
						if IsFatal(o2.err) {
							_ = o.c.Close()
							return fatal(o2.err, pending)
						}
						if o2.c != nil {
							_ = o2.c.Close()
						}
					default:
					}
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
