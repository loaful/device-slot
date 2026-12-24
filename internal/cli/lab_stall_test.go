package cli

import (
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The lab's times are those of the machine it runs on. A busy one takes the
// processors from the whole process, both sides, the network and the phone, and
// a gap in the picture then tells nothing about the lease. So a clock that does
// nothing but wake up runs beside every lease. It keeps how late it was woken
// and what the process had of the processors meanwhile: a pause of the process's
// own making (its garbage collector, a loop, too many goroutines) uses them, and
// is no excuse.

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
	used time.Duration // the process's processor time since the clock went to sleep
}

// outside reports whether something else had the processors: the process got
// less than half of one, though its clock was due.
func (x stall) outside() bool { return x.used < x.late/2 }

// processorTime is what the process has used of the processors.
func processorTime() time.Duration {
	var u syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &u) != nil {
		return 0
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func watchStalls() {
	stalls.once.Do(func() {
		go func() {
			for {
				from, used := labNow(), processorTime()
				time.Sleep(stallTick)
				now := labNow()
				stalls.mu.Lock()
				stalls.seen = append(stalls.seen, stall{now, now - from - stallTick, processorTime() - used})
				stalls.mu.Unlock()
			}
		}()
	})
}

// span is a time between two events of a lease.
type span struct{ from, to time.Duration }

func (s span) long() time.Duration { return s.to - s.from }

// stood is how much of s something else kept the process from running, as far
// as the clock can tell.
func (s span) stood() time.Duration { return stoodIn(stallsSeen(), s) }

func stallsSeen() []stall {
	stalls.mu.Lock()
	defer stalls.mu.Unlock()
	return stalls.seen[:len(stalls.seen):len(stalls.seen)]
}

func stoodIn(seen []stall, s span) (sum time.Duration) {
	i, _ := slices.BinarySearchFunc(seen, s.from, func(x stall, from time.Duration) int { return int(x.at - from) })
	for _, x := range seen[i:] {
		if x.at-x.late >= s.to {
			break
		}
		if !x.outside() {
			continue
		}
		sum += max(min(x.at, s.to)-max(x.at-x.late, s.from), 0)
	}
	return sum
}

// missed is one time over its bound, and how much of it the process was kept
// from running.
type missed struct {
	MS    int64 `json:"ms"`
	Stood int64 `json:"stood_ms"`
}

// excused reports whether the times over their bounds say more about the machine
// than about the lease: the process was kept from running for more than half of
// every one of them. What was measured is then no result, neither a good nor a
// bad one, and has to be measured again. One time that is not disturbed is the
// lease's own, whatever happened beside it.
func excused(over []span) bool { return excusedBy(stallsSeen(), over) }

func excusedBy(seen []stall, over []span) bool {
	return !slices.ContainsFunc(over, func(s span) bool { return stoodIn(seen, s) <= s.long()/2 })
}

func missedOf(over []span) (ms []missed) {
	for _, s := range over {
		ms = append(ms, missed{millis(s.long()), millis(s.stood())})
	}
	return ms
}

// stallRetries is how often a disturbed measurement is made again. If all are
// disturbed the last one counts: a machine that is busy all the time cannot
// show the times, and the test must not say that it did.
const stallRetries = 3

func TestStoodStill(t *testing.T) {
	ms := time.Millisecond
	seen := []stall{{10 * ms, 1 * ms, 0}, {100 * ms, 80 * ms, 39 * ms}, {110 * ms, 0, 0}, {200 * ms, 60 * ms, 0},
		{400 * ms, 100 * ms, 50 * ms}} // of its own making
	for _, c := range []struct{ from, to, want time.Duration }{
		{0, 15 * ms, 1 * ms},
		{0, 300 * ms, 141 * ms},
		{50 * ms, 120 * ms, 50 * ms}, // the first part of a stall was before it
		{120 * ms, 150 * ms, 10 * ms},
		{101 * ms, 139 * ms, 0},
		{250 * ms, 500 * ms, 0},
	} {
		if got := stoodIn(seen, span{c.from, c.to}); got != c.want {
			t.Errorf("%v to %v: stood still for %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// A disturbed gap does not excuse another one that is not.
func TestOneCleanMissCounts(t *testing.T) {
	ms := time.Millisecond
	base := labNow() + time.Hour // no lease runs then
	at := []time.Duration{base, base + 490*ms, base + 500*ms, base + 700*ms, base + 710*ms}
	over := gapsOver(at, base, base+710*ms, 150*ms)
	if want := []span{{base, base + 490*ms}, {base + 500*ms, base + 700*ms}}; !slices.Equal(over, want) {
		t.Fatalf("over the bound: %v, want %v", over, want)
	}
	seen := []stall{{base + 300*ms, 250 * ms, 0}}
	if !excusedBy(seen, over[:1]) || excusedBy(seen, over) {
		t.Errorf("the disturbed one alone excused: %v, both: %v", excusedBy(seen, over[:1]), excusedBy(seen, over))
	}
	// The process was busy itself all that time.
	if seen[0].used = 250 * ms; excusedBy(seen, over[:1]) {
		t.Error("a pause of the process's own making excused")
	}
}
