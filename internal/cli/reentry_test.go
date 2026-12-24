package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// reentry is docs/evidence/v230-03-matrix.json: how a lease comes back to the
// direct path. Times are in milliseconds.
type reentry struct {
	matrix `json:"-"`

	Rows     []*matrixRow     `json:"rows"`
	Upgrade  reentryUpgrade   `json:"upgrade"`
	IdleMove reentryIdleMove  `json:"idle_move"`
	Attacks  []*reentryAttack `json:"attacks"`
}

// reentryUpgrade is how long after a path opens, between addresses both sides
// know, it serves both.
type reentryUpgrade struct {
	EarlyMax int64            `json:"early_ms_max"` // it opened in the first 15 s after it was blocked
	LateMax  int64            `json:"late_ms_max"`
	Runs     []reentryOpening `json:"runs"`
}

type reentryOpening struct {
	Before string `json:"before"`
	After  int64  `json:"opened_after_ms"`
	Took   int64  `json:"took_ms"`
	// Runs that were made again because the machine stood still.
	Disturbed []missed `json:"disturbed,omitempty"`
}

type reentryIdleMove struct {
	Runs    int   `json:"runs"`
	Dialed  int64 `json:"relay_sockets_dialed"` // and given up
	Opened  int64 `json:"relay_sockets_opened"` // joins that reached the broker
	Command int64 `json:"command_ms_max"`       // the first one, right after the move
}

// reentryAttack is what somebody on the network got out of a side by frames
// that are not its peer's, or not from its peer.
type reentryAttack struct {
	Name         string `json:"name"`
	Runs         int    `json:"runs"`
	Frames       int    `json:"frames"`
	BytesIn      int    `json:"bytes_in"`
	BytesOut     int    `json:"bytes_out"` // to any address of the attacker
	RouteChanges int    `json:"route_changes"`

	answered bool // the frames are the peer's own, so the first may be answered
}

// reentryAtOnce is how many leases run at a time, and reentryApart is between
// the starts of two: more of them, or all at the same step, would measure each
// other.
const (
	reentryAtOnce = 10
	reentryApart  = 330 * time.Millisecond
)

// TestReentry measures the rows of the matrix about the direct path's return,
// and what else its Goal promises, on whole leases. scripts/record-reentry.sh
// makes the published record of it.
func TestReentry(t *testing.T) {
	if testing.Short() {
		t.Skip("takes minutes")
	}
	r := &reentry{Attacks: []*reentryAttack{
		{Name: "forged ping"},
		{Name: "replayed ping"},
		{Name: "ping of a move, held back", answered: true},
		{Name: "ping of a move, from a filtered address"},
		{Name: "ping of a move, from a filtered port"},
		{Name: "ping of another lease"},
	}}
	cases := slices.DeleteFunc(matrixCases(), func(c matrixCase) bool { return !slices.Contains([]string{"1", "2", "11"}, c.id) })
	for _, c := range cases {
		for _, s := range labSides {
			r.matrix.Rows = append(r.matrix.Rows, &matrixRow{ID: c.id, Side: s.String(), Case: c.name, picture: c.picture, input: c.input})
		}
	}
	turn := make(chan struct{}, reentryAtOnce)
	var next sync.Mutex
	t.Run("all", func(t *testing.T) {
		run := func(name string, f func(t *testing.T)) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				turn <- struct{}{}
				defer func() { <-turn }()
				next.Lock()
				time.Sleep(reentryApart)
				next.Unlock()
				f(t)
			})
		}
		for n := range matrixRuns {
			for _, s := range labSides {
				for _, c := range cases {
					run(fmt.Sprintf("row%s/%s/%d", c.id, s, n), func(t *testing.T) { r.row(t, c, s, n) })
				}
				run(fmt.Sprintf("idle/%s/%d", s, n), func(t *testing.T) { r.idleMove(t, s) })
			}
		}
		for _, before := range reentryBefore {
			for _, after := range []time.Duration{2 * time.Second, 6 * time.Second, 10 * time.Second, 14 * time.Second, 19 * time.Second, 27 * time.Second, 34 * time.Second, 41 * time.Second} {
				if before == "both moved" {
					after += 3 * time.Second // the round that tells them their addresses
				}
				run(fmt.Sprintf("upgrade/%s/%v", before, after), func(t *testing.T) { r.upgrade(t, before, after) })
			}
		}
		for _, a := range r.Attacks {
			for _, s := range labSides {
				run(fmt.Sprintf("attack/%s/%s", a.Name, s), func(t *testing.T) { r.attack(t, a, s) })
			}
		}
	})
	r.Rows = r.matrix.Rows
	slices.SortFunc(r.Upgrade.Runs, func(a, b reentryOpening) int {
		return cmp.Or(slices.Index(reentryBefore, a.Before)-slices.Index(reentryBefore, b.Before), int(a.After-b.After))
	})
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	if dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR"); dir != "" && !raceDetector {
		if err := os.WriteFile(filepath.Join(dir, "reentry.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// reentryBefore is what a lease had before the path opened: never a direct
// route, one that was lost, or one between addresses that neither side has now.
var reentryBefore = []string{"never direct", "lost", "both moved"}

// upgrade: UDP is blocked for a while and passes then.
func (r *reentry) upgrade(t *testing.T, before string, after time.Duration) {
	var disturbed []missed
	for try := 1; ; try++ {
		over := r.tryUpgrade(t, before, after, disturbed, try == stallRetries)
		if over == nil {
			return
		}
		disturbed = append(disturbed, missedOf(over)...)
	}
}

// tryUpgrade makes one run. It returns the time over its bound if the run does
// not count, as the last one does.
func (r *reentry) tryUpgrade(t *testing.T, before string, after time.Duration, disturbed []missed, last bool) []span {
	l := startLab(t, labConfig{NoUDP: before == "never direct"})
	if before != "never direct" {
		l.waitServing("direct", 5*time.Second)
		l.router.blocked.Store(true)
	}
	if before == "both moved" {
		l.newAddress(labCaller)
		l.newAddress(labHost)
	}
	from := labNow()
	l.waitServing("relay", 5*time.Second)
	w := l.load(labLoadConfig{})
	time.Sleep(after - (labNow() - from))
	open := labNow()
	l.router.blocked.Store(false)
	for l.serving(labCaller) != "direct" || l.serving(labHost) != "direct" {
		if labNow()-open > guard(20*time.Second) {
			t.Fatalf("no upgrade\n%s", l.trace(open))
		}
		time.Sleep(2 * time.Millisecond)
	}
	took := labNow() - open
	time.Sleep(500 * time.Millisecond)
	if out := w.finish(); len(out.Broken) > 0 {
		t.Errorf("%+v\n%s", out, l.trace(open))
	}
	opened := open - from // the relay may have taken longer than after
	early := opened <= 15*time.Second
	if early && took > 1500*time.Millisecond || took > 17*time.Second {
		most := 17 * time.Second
		if early {
			most = 1500 * time.Millisecond
		}
		if over := []span{{open, open + took, most}}; !raceDetector && !last && excused(over) {
			t.Logf("measured again: %+v", missedOf(over))
			return over
		}
		timed(t, "direct served %v after it opened\n%s", took, l.trace(open))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Upgrade.Runs = append(r.Upgrade.Runs, reentryOpening{before, millis(opened), millis(took), disturbed})
	if early {
		r.Upgrade.EarlyMax = max(r.Upgrade.EarlyMax, millis(took))
	} else {
		r.Upgrade.LateMax = max(r.Upgrade.LateMax, millis(took))
	}
	return nil
}

// idleMove: a side moves while nobody uses the lease. The room is dialed at the
// same moment, and nobody ever comes into it.
func (r *reentry) idleMove(t *testing.T, side labSide) {
	l := startLab(t, labConfig{})
	time.Sleep(2500 * time.Millisecond) // the rush of the start is over
	dials, opened, from := l.dials(), l.relay.Joins.Load(), labNow()
	l.newAddress(side)
	time.Sleep(150 * time.Millisecond)
	began := labNow()
	if err := l.command(1); err != nil {
		t.Error(err)
	}
	took := labNow() - began
	time.Sleep(2 * time.Second)
	dials, opened = l.dials()-dials, l.relay.Joins.Load()-opened
	if opened != 0 || l.serving(labCaller) != "direct" || l.serving(labHost) != "direct" {
		timed(t, "%d room sockets opened, serving %s and %s\n%s", opened, l.serving(labCaller), l.serving(labHost), l.trace(from))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.IdleMove.Runs++
	r.IdleMove.Dialed += dials
	r.IdleMove.Opened += opened
	r.IdleMove.Command = max(r.IdleMove.Command, millis(took))
}

type labFrame struct {
	dst netip.AddrPort
	b   []byte
}

// pings collects the route pings that side sends for d, and lets none arrive
// when hold is set.
func (l *lab) pings(side labSide, d time.Duration, hold bool) []labFrame {
	var mu sync.Mutex
	var out []labFrame
	tap := func(from labSide, _, dst netip.AddrPort, b []byte) bool {
		if from != side {
			return false
		}
		if len(b) == 63 && b[0]&0xc0 == 0x80 { // no other frame is as short
			mu.Lock()
			out = append(out, labFrame{dst, slices.Clone(b)})
			mu.Unlock()
		}
		return hold
	}
	l.router.tap.Store(&tap)
	time.Sleep(d)
	for end := time.Now().Add(guard(d)); time.Now().Before(end); time.Sleep(time.Millisecond) {
		mu.Lock()
		n := len(out)
		mu.Unlock()
		if n > 0 {
			break
		}
	}
	if !hold {
		l.router.tap.Store(nil)
	}
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(out)
}

// attack sends victim frames from addresses that are not its peer's.
func (r *reentry) attack(t *testing.T, a *reentryAttack, victim labSide) {
	l := startLab(t, labConfig{})
	time.Sleep(2500 * time.Millisecond)
	peer := 1 - victim
	evil := netip.MustParseAddrPort("10.90.0.66:41000")
	var frames []labFrame
	switch a.Name {
	case "forged ping":
		frames = l.pings(peer, 1200*time.Millisecond, false)
		for i := range frames {
			frames[i].b[2]++ // the counter: it would be the newest
		}
	case "replayed ping":
		frames = l.pings(peer, 1200*time.Millisecond, false)
	case "ping of another lease":
		o := startLab(t, labConfig{})
		time.Sleep(time.Second)
		time.AfterFunc(20*time.Millisecond, func() { o.newAddress(peer) })
		frames = o.pings(peer, 500*time.Millisecond, true)
		at := l.pings(peer, 1200*time.Millisecond, false)
		if len(at) == 0 {
			t.Fatal("the peer said nothing")
		}
		for i := range frames {
			frames[i].dst = at[0].dst
		}
	default: // what the peer says from its new address, before it arrives
		time.AfterFunc(20*time.Millisecond, func() { l.newAddress(peer) })
		frames = l.pings(peer, 500*time.Millisecond, true)
		switch a.Name {
		case "ping of a move, from a filtered address":
			evil = netip.MustParseAddrPort("198.18.0.66:41000")
		case "ping of a move, from a filtered port":
			evil = netip.MustParseAddrPort("10.90.0.66:5353")
		}
	}
	if len(frames) == 0 {
		t.Fatal("no frame to send")
	}
	var mu sync.Mutex
	in, out := 0, 0
	held := l.router.tap.Load()
	tap := func(from labSide, src, dst netip.AddrPort, b []byte) bool {
		if from == victim && dst == evil {
			mu.Lock()
			out += len(b)
			mu.Unlock()
		}
		return held != nil && (*held)(from, src, dst, b)
	}
	l.router.tap.Store(&tap)
	from := labNow()
	for range 2 {
		for _, f := range frames {
			in += len(f.b)
			l.router.inject(evil, f.dst, f.b)
			time.Sleep(5 * time.Millisecond)
		}
	}
	time.Sleep(100 * time.Millisecond)
	changes := 0
	l.mu.Lock()
	for _, e := range l.events[victim] {
		if e.At >= from && (e.What == "settled" || e.What == "serve") {
			changes++
		}
	}
	l.mu.Unlock()
	l.router.tap.Store(nil)
	mu.Lock()
	defer mu.Unlock()
	if changes != 0 || out > in || (out > 0) != a.answered {
		t.Errorf("%d route changes, %d bytes out for %d in\n%s", changes, out, in, l.trace(from))
	}
	// The peer itself is still found.
	l.waitServing("direct", 20*time.Second)
	if err := l.command(1); err != nil {
		t.Error(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.Runs++
	a.Frames += 2 * len(frames)
	a.BytesIn += in
	a.BytesOut += out
	a.RouteChanges += changes
}
