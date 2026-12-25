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

// span is a time between two events of a lease, and what it may be.
type span struct{ from, to, most time.Duration }

func (s span) long() time.Duration { return s.to - s.from }

// stood is how much of s something else kept the process from running: at least
// that much, as far as the clock can tell.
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
		// Something else had the processors for certain only while the clock was
		// due and the process used none of them. What it did use it may have used
		// in this part of the stall.
		sum += max(min(x.at, s.to)-max(x.at-x.late, s.from)-x.used, 0)
	}
	return sum
}

// missed is one time over its bound, and how much of it the process was kept
// from running.
type missed struct {
	MS    int64 `json:"ms"`
	Stood int64 `json:"stood_ms"`
}

// excused reports whether every one of the times over their bounds is within it
// without what something else kept the process from running. What was measured is
// then no result, neither a good nor a bad one, and has to be measured again. A
// time that is still over its bound is the lease's own, whatever happened beside
// it.
func excused(over []span) bool { return excusedBy(stallsSeen(), over) }

func excusedBy(seen []stall, over []span) bool {
	return !slices.ContainsFunc(over, func(s span) bool { return s.long()-stoodIn(seen, s) > s.most })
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
	seen := []stall{{10 * ms, 1 * ms, 0}, {100 * ms, 80 * ms, 0}, {110 * ms, 0, 0}, {200 * ms, 60 * ms, 0},
		{400 * ms, 100 * ms, 90 * ms}, {600 * ms, 100 * ms, 300 * ms}} // of its own making
	for _, c := range []struct{ from, to, want time.Duration }{
		{0, 15 * ms, 1 * ms},
		{0, 300 * ms, 141 * ms},
		{50 * ms, 120 * ms, 50 * ms}, // the first part of a stall was before it
		{120 * ms, 150 * ms, 10 * ms},
		{101 * ms, 139 * ms, 0},
		{250 * ms, 500 * ms, 10 * ms},
		{450 * ms, 700 * ms, 0},
		// The process may have used all of its 90 ms in the part that counts.
		{350 * ms, 500 * ms, 0},
		{305 * ms, 500 * ms, 5 * ms},
	} {
		if got := stoodIn(seen, span{from: c.from, to: c.to}); got != c.want {
			t.Errorf("%v to %v: stood still for %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

// Only what something else took is taken off a time, and each has its own bound.
func TestOneCleanMissCounts(t *testing.T) {
	ms := time.Millisecond
	base := labNow() + time.Hour // no lease runs then
	at := []time.Duration{base, base + 490*ms, base + 500*ms, base + 700*ms, base + 710*ms}
	over := gapsOver(at, base, base+710*ms, 150*ms)
	if want := []span{{base, base + 490*ms, 150 * ms}, {base + 500*ms, base + 700*ms, 150 * ms}}; !slices.Equal(over, want) {
		t.Fatalf("over the bound: %v, want %v", over, want)
	}
	for _, c := range []struct {
		what       string
		late, used time.Duration
		over       []span
		want       bool
	}{
		{"all but 140 ms of 490 taken away", 350 * ms, 0, over[:1], true},
		{"the same beside a gap of 200 ms that nothing disturbed", 350 * ms, 0, over, false},
		{"240 ms of 490 are left", 250 * ms, 0, over[:1], false},
		{"half of it was the process's own", 350 * ms, 124 * ms, over[:1], false},
	} {
		if got := excusedBy([]stall{{base + 400*ms, c.late, c.used}}, c.over); got != c.want {
			t.Errorf("%s: excused: %v", c.what, got)
		}
	}
}
