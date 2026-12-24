package cli

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// The lab's times are those of the machine it runs on. A busy one lets the
// whole process stand still, both sides, the network and the phone, and a gap in
// the picture then tells nothing about the lease. So a clock that does nothing
// but wake up runs beside every lease and keeps how late it was woken.

const stallTick = 5 * time.Millisecond

// stalls is that clock, one for the process.
var stalls struct {
	once sync.Once
	mu   sync.Mutex
	seen []stall // in order
}

type stall struct {
	at   time.Duration // when it woke up
	late time.Duration
}

func watchStalls() {
	stalls.once.Do(func() {
		go func() {
			for {
				from := labNow()
				time.Sleep(stallTick)
				now := labNow()
				stalls.mu.Lock()
				stalls.seen = append(stalls.seen, stall{now, now - from - stallTick})
				stalls.mu.Unlock()
			}
		}()
	})
}

// span is a time between two events of a lease.
type span struct{ from, to time.Duration }

func (s span) long() time.Duration { return s.to - s.from }

// stood is how much of s the process did not run in, as far as the clock can
// tell.
func (s span) stood() time.Duration {
	stalls.mu.Lock()
	defer stalls.mu.Unlock()
	return stoodIn(stalls.seen, s)
}

func stoodIn(seen []stall, s span) (sum time.Duration) {
	i, _ := slices.BinarySearchFunc(seen, s.from, func(x stall, from time.Duration) int { return int(x.at - from) })
	for _, x := range seen[i:] {
		if x.at-x.late >= s.to {
			break
		}
		sum += max(min(x.at, s.to)-max(x.at-x.late, s.from), 0)
	}
	return sum
}

// disturbed reports whether s says more about the machine than about the lease:
// the process stood still for more than half of it. What was measured is then
// no result, neither a good nor a bad one, and has to be measured again.
func (s span) disturbed() bool { return s.stood() > s.long()/2 }

// stallRetries is how often a disturbed measurement is made again. If all are
// disturbed the last one counts: a machine that is busy all the time cannot
// show the times, and the test must not say that it did.
const stallRetries = 3

func TestStoodStill(t *testing.T) {
	ms := time.Millisecond
	seen := []stall{{10 * ms, 1 * ms}, {100 * ms, 80 * ms}, {110 * ms, 0}, {200 * ms, 60 * ms}}
	for _, c := range []struct{ from, to, want time.Duration }{
		{0, 15 * ms, 1 * ms},
		{0, 300 * ms, 141 * ms},
		{50 * ms, 120 * ms, 50 * ms}, // the first part of a stall was before it
		{120 * ms, 150 * ms, 10 * ms},
		{101 * ms, 139 * ms, 0},
	} {
		if got := stoodIn(seen, span{c.from, c.to}); got != c.want {
			t.Errorf("%v to %v: stood still for %v, want %v", c.from, c.to, got, c.want)
		}
	}
}
