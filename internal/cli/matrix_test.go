package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// matrix is docs/evidence/v230-02-matrix.json without its schedules, which
// internal/route adds. Times are in milliseconds.
type matrix struct {
	mu sync.Mutex

	Rows  []*matrixRow `json:"rows"`
	Cold  matrixCold   `json:"cold"`
	Idle  []matrixIdle `json:"idle"`
	Still matrixStill  `json:"still"`
	Relay []matrixLink `json:"relay"`
	Stop  matrixStop   `json:"owner_stop"`
	// Forced relay, over every run of the matrix that forced it.
	Forced struct {
		Runs         int   `json:"runs"`
		NetworkCalls int64 `json:"network_calls"` // interfaces read, sockets opened, names resolved
		Datagrams    int64 `json:"datagrams"`
	} `json:"forced_relay"`
}

type matrixRow struct {
	ID           string  `json:"id"`
	Side         string  `json:"side"`
	Case         string  `json:"case"`
	HighMotion   bool    `json:"high_motion,omitempty"`
	Runs         int     `json:"runs"`
	PictureMax   int64   `json:"picture_ms_max"`
	InputMax     int64   `json:"input_ms_max"`
	Pictures     []int64 `json:"picture_ms"`
	Inputs       []int64 `json:"input_ms"`
	Commands     int     `json:"commands"`
	Broken       int     `json:"broken_streams"`
	Hashes       int     `json:"hash_errors"`
	LateFailures int     `json:"late_command_failures"`
	Repeated     int     `json:"repeated_input"`
	Refused      int     `json:"refused_input"`
	// Longest gaps of runs that were made again because the machine stood still.
	Disturbed []missed `json:"disturbed,omitempty"`

	picture, input int64 // the gates
}

type matrixCold struct {
	SamplesWhileDirect int     `json:"samples_while_direct"`
	SocketsWhileDirect int64   `json:"relay_sockets_while_direct"`
	EpisodesSec        []int   `json:"relay_episodes_s"`
	ClosedAfter        []int64 `json:"closed_after_direct_back_ms"`
	ClosedAfterMax     int64   `json:"closed_after_direct_back_ms_max"`
	StallsMS           []int   `json:"stalls_ms"`
	StallCarriersEnded int     `json:"stall_carriers_ended"`
}

type matrixIdle struct {
	RTT        int64 `json:"rtt_ms"`
	Leases     int   `json:"leases"`
	Commands   int   `json:"commands"`
	Failures   int   `json:"command_failures"`
	RelayDials int64 `json:"relay_dials"`
	MaxIdle    int64 `json:"idle_ms_max"`
}

type matrixStill struct {
	Minutes         float64 `json:"minutes"`
	Loss            float64 `json:"loss"`
	RelayDials      int64   `json:"relay_dials"`
	DeadPathRuns    int     `json:"dead_path_runs"`
	DeadPathPicture int64   `json:"dead_path_picture_ms_max"`
}

type matrixLink struct {
	BytesPerSec  int64   `json:"bytes_per_s"`
	Stalls       bool    `json:"stalls"`
	GoodputShare float64 `json:"goodput_share"`
	WireRatio    float64 `json:"wire_ratio"`
	InputIdle    int64   `json:"input_median_idle_ms"`
	InputBusy    int64   `json:"input_median_busy_ms"`
	InputAdded   int64   `json:"input_median_added_ms"`
	InputP95     int64   `json:"input_p95_added_ms"`
	Dials        int     `json:"dials_started"`
	GivenUp      int     `json:"dials_given_up"`
	Replaced     int     `json:"sockets_replaced"`
}

type matrixStop struct {
	Runs         int      `json:"runs"`
	Max          int64    `json:"max_ms"`
	RelayStall   int64    `json:"relay_stall_ms_max"`
	AfterBarrier int      `json:"after_barrier"`
	Cases        []string `json:"cases"`
}

func millis(d time.Duration) int64 { return d.Milliseconds() }

// matrixCase is one row of spec section 9. side is the side whose network
// changes; odd runs of a case that has no side by nature lose one direction
// only, what that side sends.
type matrixCase struct {
	id, name       string
	picture, input int64
	high           bool
	cfg            labConfig
	watch          time.Duration
	event          func(l *lab, w *labLoad, side labSide, run int)
}

func (l *lab) newAddress(s labSide) {
	l.link(s).Move()
	l.nets[s].move(fmt.Sprintf("10.90.0.%d/24", 31+s))
}

// silence drops datagrams, both sides' or only what side s sends.
func (l *lab) silence(s labSide, run int, on bool) {
	if run%2 == 0 {
		l.router.blocked.Store(on)
	} else {
		l.router.mute[s].Store(on)
	}
}

func matrixCases() []matrixCase {
	relay := labConfig{Transport: lend.TransportRelay}
	stall := func(d time.Duration) func(*lab, *labLoad, labSide, int) {
		return func(l *lab, _ *labLoad, s labSide, run int) {
			l.silence(s, run, true)
			time.AfterFunc(d, func() { l.silence(s, run, false) })
		}
	}
	cut := func(d time.Duration) func(*lab, *labLoad, labSide, int) {
		return func(l *lab, _ *labLoad, s labSide, _ int) {
			l.link(s).Move() // what was open does not come back
			l.link(s).Stall.Store(true)
			time.AfterFunc(d, func() { l.link(s).Stall.Store(false) })
		}
	}
	lose := func(p float64) func(*lab, *labLoad, labSide, int) {
		return func(l *lab, _ *labLoad, _ labSide, _ int) { l.router.setLoss(p) }
	}
	dead := func(l *lab, _ *labLoad, s labSide, run int) { l.silence(s, run, true) }
	moveBlocked := func(l *lab, _ *labLoad, s labSide, _ int) {
		l.router.blocked.Store(true)
		l.newAddress(s)
	}
	move := func(l *lab, _ *labLoad, s labSide, _ int) { l.newAddress(s) }
	return []matrixCase{
		{id: "1", name: "direct, new address", picture: 300, input: 300, watch: 5 * time.Second, event: move},
		{id: "2", name: "direct, no address for 4 s", picture: 4500, input: 4500, watch: 9 * time.Second,
			event: func(l *lab, _ *labLoad, s labSide, _ int) {
				l.link(s).Down.Store(true)
				l.link(s).Move()
				l.nets[s].move("")
				time.AfterFunc(4*time.Second, func() {
					l.link(s).Down.Store(false)
					l.newAddress(s)
				})
			}},
		{id: "3", name: "relay only, new address", picture: 1800, input: 1800, cfg: relay, watch: 5 * time.Second, event: move},
		{id: "4", name: "auto on the relay, new address", picture: 1300, input: 1500, cfg: labConfig{NoUDP: true}, watch: 5 * time.Second, event: move},
		{id: "5", name: "direct, new address, UDP blocked", picture: 1400, input: 1600, watch: 5 * time.Second, event: moveBlocked},
		{id: "6", name: "direct, UDP silently blocked", picture: 1400, input: 1600, watch: 5 * time.Second, event: dead},
		{id: "7", name: "relay cut for 5 s", picture: 6500, input: 6500, cfg: relay, watch: 9 * time.Second, event: cut(5 * time.Second)},
		{id: "8", name: "relay cut for 60 s", picture: 61500, input: 61500, cfg: relay, watch: 65 * time.Second, event: cut(60 * time.Second)},
		{id: "11", name: "upgrade from the relay to direct", picture: 150, input: 150, cfg: labConfig{NoUDP: true}, watch: 25 * time.Second,
			event: func(l *lab, _ *labLoad, _ labSide, _ int) { l.router.blocked.Store(false) }},
		{id: "12a", name: "direct silent for 0.5 s", picture: 700, input: 700, watch: 3 * time.Second, event: stall(500 * time.Millisecond)},
		{id: "12b", name: "direct silent for 1 s", picture: 1400, input: 1200, watch: 4 * time.Second, event: stall(time.Second)},
		{id: "12c", name: "direct silent for 2 s", picture: 1400, input: 1600, watch: 6 * time.Second, event: stall(2 * time.Second)},
		{id: "14a", name: "direct loses 10%", picture: 600, input: 600, watch: 30 * time.Second, event: lose(0.10)},
		{id: "14b", name: "direct loses 20%", picture: 1200, input: 1200, watch: 30 * time.Second, event: lose(0.20)},
		{id: "14c", name: "direct loses 30%", picture: 800, input: 800, watch: 30 * time.Second, event: lose(0.30)},
		// A picture above the relay's tier has no number of its own yet: spec
		// 2.2 gives the formula, and Goal 04 its terms.
		{id: "5h", name: "row 5 with high motion", high: true, watch: 6 * time.Second, event: moveBlocked},
		{id: "6h", name: "row 6 with high motion", high: true, watch: 6 * time.Second, event: dead},
		{id: "12h", name: "row 12b with high motion", high: true, watch: 6 * time.Second, event: stall(time.Second)},
	}
}

var matrixRuns, stillMinutes = 5, 10

func init() {
	if raceDetector {
		matrixRuns, stillMinutes = 1, 1
	}
}

// timed reports a bound on time. Under the race detector the leases starve
// each other of the processor, so times say nothing there: what is broken,
// lost, repeated or raced still fails, and `make gate` measures the times in a
// run of their own.
func timed(t *testing.T, format string, args ...any) {
	t.Helper()
	if raceDetector {
		t.Logf(format, args...)
	} else {
		t.Errorf(format, args...)
	}
}

// guard is how long a test waits for something that is to come within d. Under
// the race detector it only has to come.
func guard(d time.Duration) time.Duration {
	if raceDetector {
		return max(d, time.Minute)
	}
	return d
}

// TestMatrix is the acceptance matrix of the lease transport (spec section 9
// and the DONE WHEN lines of its Goal), on whole leases. With
// DEVICE_SLOT_EVIDENCE_DIR it also writes what it measured there; the
// published record is made by scripts/record-matrix.sh.
func TestMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("takes minutes")
	}
	m := &matrix{}
	for _, c := range matrixCases() {
		for _, s := range labSides {
			m.Rows = append(m.Rows, &matrixRow{ID: c.id, Side: s.String(), Case: c.name, HighMotion: c.high, picture: c.picture, input: c.input})
		}
	}
	t.Run("all", func(t *testing.T) {
		for _, c := range matrixCases() {
			for _, s := range labSides {
				for run := range matrixRuns {
					t.Run(fmt.Sprintf("row%s/%s/%d", c.id, s, run), func(t *testing.T) {
						t.Parallel()
						m.row(t, c, s, run)
					})
				}
			}
		}
		for _, sec := range []int{3, 8, 14} {
			t.Run(fmt.Sprintf("cold/%ds", sec), func(t *testing.T) { t.Parallel(); m.cold(t, sec) })
		}
		for _, rtt := range []time.Duration{2 * time.Millisecond, 100 * time.Millisecond, 400 * time.Millisecond} {
			for lease := range 8 {
				t.Run(fmt.Sprintf("idle/%v/%d", rtt, lease), func(t *testing.T) { t.Parallel(); m.idle(t, rtt) })
			}
		}
		t.Run("still", func(t *testing.T) { t.Parallel(); m.still(t) })
		for run := range matrixRuns {
			t.Run(fmt.Sprintf("still/dead/%d", run), func(t *testing.T) { t.Parallel(); m.stillDead(t) })
		}
		for _, rate := range []int64{400_000, 1_000_000, 2_500_000} {
			for _, stalls := range []bool{false, true} {
				t.Run(fmt.Sprintf("relay/%d/%v", rate, stalls), func(t *testing.T) { t.Parallel(); m.relay(t, rate, stalls) })
			}
		}
		for _, name := range slices.Sorted(maps.Keys(stopCases)) {
			t.Run("stop/"+name, func(t *testing.T) { t.Parallel(); m.ownerStop(t, name) })
		}
	})
	m.finish(t)
}

// forced adds what a lease under forced relay did beside the relay.
func (m *matrix) forced(l *lab) {
	if l.cfg.Transport != lend.TransportRelay {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Forced.Runs++
	for _, s := range labSides {
		m.Forced.NetworkCalls += l.nets[s].uses.Load()
		m.Forced.Datagrams += l.router.sent[s].Load()
	}
}

func (m *matrix) row(t *testing.T, c matrixCase, side labSide, run int) {
	for try := 1; !m.tryRow(t, c, side, run, try == stallRetries); try++ {
	}
}

// tryRow makes one run and reports whether it counts, which the last one does.
func (m *matrix) tryRow(t *testing.T, c matrixCase, side labSide, run int, last bool) bool {
	cfg := c.cfg
	cfg.HighMotion = c.high
	l := startLab(t, cfg)
	w := l.load(labLoadConfig{})
	time.Sleep(3 * time.Second)
	from := labNow()
	c.event(l, w, side, run)
	every := 250 * time.Millisecond
	if c.id == "8" {
		// A command waits 15 s for a route, then it fails by itself; and a
		// lease has 32 streams.
		time.Sleep(46 * time.Second)
		every = 600 * time.Millisecond
	}
	w.commands(every, c.watch-(labNow()-from))
	to := labNow()
	picture, input := w.v.gaps(from, to)
	p, i := picture.long(), input.long()
	// As the record counts, in whole milliseconds.
	bound := func(ms int64) time.Duration { return time.Duration(ms+1)*time.Millisecond - 1 }
	over := w.v.missed(from, to, bound(c.picture), bound(c.input))
	out := w.finish()
	l.release()
	m.forced(l)
	bad := len(out.Broken)+len(out.Hashes)+len(out.Late)+out.Repeated > 0
	slowPicture := c.picture > 0 && millis(p) > c.picture
	slowInput := c.picture > 0 && millis(i) > c.input
	again := !raceDetector && !bad && !last && (slowPicture || slowInput) && excused(over)

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.Rows {
		if r.ID != c.id || r.Side != side.String() {
			continue
		}
		if again {
			t.Logf("measured again: picture %v, input %v, over the bound and of that kept from running: %+v", p, i, missedOf(over))
			r.Disturbed = append(r.Disturbed, missedOf(over)...)
			return false
		}
		r.Runs++
		r.Pictures, r.Inputs = append(r.Pictures, millis(p)), append(r.Inputs, millis(i))
		r.PictureMax, r.InputMax = max(r.PictureMax, millis(p)), max(r.InputMax, millis(i))
		r.Commands += out.Commands
		r.Broken += len(out.Broken)
		r.Hashes += len(out.Hashes)
		r.LateFailures += len(out.Late)
		r.Repeated += out.Repeated
		r.Refused += out.Refused
	}
	report := timed
	if bad {
		report = (*testing.T).Errorf
	}
	if bad || slowPicture || slowInput {
		report(t, "picture %v (gate %d ms), input %v (gate %d ms), %+v\n%s", p, c.picture, i, c.input, out, l.trace(from))
	}
	return true
}

// trace is what each side's selector decided, for a failure.
func (l *lab) trace(from time.Duration) string {
	var b strings.Builder
	l.mu.Lock()
	defer l.mu.Unlock()
	for s, events := range l.events {
		for _, e := range events {
			fmt.Fprintf(&b, "%6d %v %s %s peer=%v\n", millis(e.At-from), labSide(s), e.What, e.Slot, e.Peer)
		}
	}
	return b.String()
}

// count is how often either side did what on slot since from.
func (l *lab) count(what, slot string, from time.Duration) (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, events := range l.events {
		for _, e := range events {
			if e.At >= from && e.What == what && strings.HasPrefix(e.Slot, slot) {
				n++
			}
		}
	}
	return n
}

// cold: no socket to the broker while direct serves, whatever happened before.
func (m *matrix) cold(t *testing.T, episode int) {
	l := startLab(t, labConfig{})
	w := l.load(labLoadConfig{})
	time.Sleep(time.Second)
	sample := func(d time.Duration) {
		t.Helper()
		for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			n := l.open()
			if n != 0 { // a dial given up may only now reach the broker's side, closed
				time.Sleep(50 * time.Millisecond)
				n = min(n, l.open())
			}
			m.mu.Lock()
			m.Cold.SamplesWhileDirect++
			m.Cold.SocketsWhileDirect = max(m.Cold.SocketsWhileDirect, n)
			m.mu.Unlock()
			if n != 0 {
				t.Errorf("%d connections to the broker while direct serves\n%s", n, l.trace(0))
				return
			}
		}
		if n := l.unwanted(); n != 0 { // however short they were
			t.Errorf("%d connections to the broker after their dials were given up\n%s", n, l.trace(0))
		}
	}
	// gone waits until a stall is over for both sides, and returns how long that
	// took. A side that has not suspected the route by the end of the stall still
	// may, until its 300 ms of silence are up, and a dial has no connection yet.
	gone := func() time.Duration {
		began := time.Now()
		busy := began
		for time.Since(busy) < 350*time.Millisecond && time.Since(began) < 10*time.Second {
			if l.open() != 0 || l.inRoom(labCaller) || l.inRoom(labHost) {
				busy = time.Now()
			}
			time.Sleep(2 * time.Millisecond)
		}
		return busy.Sub(began)
	}
	began := labNow()
	sample(3 * time.Second)
	for _, stall := range []int{500, 1000, 2000} {
		l.router.blocked.Store(true)
		time.Sleep(time.Duration(stall) * time.Millisecond)
		l.router.blocked.Store(false)
		took := gone()
		m.mu.Lock()
		m.Cold.StallsMS = append(m.Cold.StallsMS, stall)
		m.Cold.ClosedAfterMax = max(m.Cold.ClosedAfterMax, millis(took))
		m.mu.Unlock()
		if took > 1500*time.Millisecond {
			timed(t, "the room was left %v after a stall of %d ms\n%s", took, stall, l.trace(0))
		}
		sample(2 * time.Second)
	}
	// A new direct route in place of the one that stalled.
	ended := l.count("opened", "direct", began)
	from := labNow()
	l.router.blocked.Store(true)
	time.Sleep(time.Duration(episode) * time.Second)
	l.router.blocked.Store(false)
	took := gone()
	if took > 1500*time.Millisecond {
		timed(t, "the room was left %v after an episode of %d s\n%s", took, episode, l.trace(from))
	}
	sample(2 * time.Second)
	if out := w.finish(); len(out.Broken) > 0 {
		ended += len(out.Broken)
		t.Errorf("%+v", out)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Cold.EpisodesSec = append(m.Cold.EpisodesSec, episode)
	m.Cold.ClosedAfter = append(m.Cold.ClosedAfter, millis(took))
	m.Cold.ClosedAfterMax = max(m.Cold.ClosedAfterMax, millis(took))
	m.Cold.StallCarriersEnded += ended
}

// idle: commands after random idle times suspect no healthy path.
func (m *matrix) idle(t *testing.T, rtt time.Duration) {
	const commands, maxIdle = 26, 4 * time.Second
	l := startLab(t, labConfig{RTT: rtt})
	time.Sleep(time.Second)
	before := l.dials()
	failed := 0
	for n := range int64(commands) {
		time.Sleep(rand.N(maxIdle))
		if err := l.command(n); err != nil {
			failed++
			t.Error(err)
		}
	}
	dials := l.dials() - before
	if dials != 0 {
		timed(t, "%d dials on a healthy path\n%s", dials, l.trace(0))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.Idle, func(e matrixIdle) bool { return e.RTT == millis(rtt) })
	if i < 0 {
		i, m.Idle = len(m.Idle), append(m.Idle, matrixIdle{RTT: millis(rtt), MaxIdle: millis(maxIdle)})
	}
	e := &m.Idle[i]
	e.Leases++
	e.Commands += commands
	e.Failures += failed
	e.RelayDials += dials
}

// still: a viewer on a picture that does not move, at 2% loss.
func (m *matrix) still(t *testing.T) {
	const loss = 0.02
	l := startLab(t, labConfig{Loss: loss})
	w := l.load(labLoadConfig{NoTransfers: true, TapEvery: -1})
	l.dev.still.Store(true)
	time.Sleep(time.Second)
	before, from := l.dials(), labNow()
	time.Sleep(time.Duration(stillMinutes) * time.Minute)
	dials := l.dials() - before
	if dials != 0 {
		timed(t, "%d dials under a still picture\n%s", dials, l.trace(from))
	}
	if out := w.finish(); len(out.Broken) > 0 {
		t.Errorf("%+v", out)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Still.Minutes, m.Still.Loss, m.Still.RelayDials = float64(stillMinutes), loss, dials
}

// stillDead: direct dies under a still picture as the picture moves again.
func (m *matrix) stillDead(t *testing.T) {
	l := startLab(t, labConfig{})
	w := l.load(labLoadConfig{NoTransfers: true, TapEvery: -1})
	l.dev.still.Store(true)
	time.Sleep(2*time.Second + rand.N(2*time.Second))
	from := labNow()
	l.router.blocked.Store(true)
	l.dev.still.Store(false)
	took := time.Duration(0)
	for took == 0 && labNow()-from < 10*time.Second {
		time.Sleep(2 * time.Millisecond)
		w.v.mu.Lock()
		if n := len(w.v.made); n > 0 && w.v.made[n-1] > from {
			took = w.v.shown[n-1] - from
		}
		w.v.mu.Unlock()
	}
	if took == 0 {
		t.Fatalf("the next movement never showed\n%s", l.trace(from))
	}
	if took > 1400*time.Millisecond {
		timed(t, "the next movement showed after %v\n%s", took, l.trace(from))
	}
	if out := w.finish(); len(out.Broken) > 0 {
		t.Errorf("%+v", out)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Still.DeadPathRuns++
	m.Still.DeadPathPicture = max(m.Still.DeadPathPicture, millis(took))
}

// relay: an upload at full speed beside input, on a link of a given rate.
func (m *matrix) relay(t *testing.T, rate int64, stalls bool) {
	const idleFor, busyFor = 6 * time.Second, 20 * time.Second
	l := startLab(t, labConfig{Transport: lend.TransportRelay, RelayRate: rate})
	w := l.load(labLoadConfig{NoTransfers: true})
	time.Sleep(3 * time.Second)
	since := labNow()
	time.Sleep(idleFor)
	idle := w.v.latencies(since, labNow())

	link := l.link(labCaller)
	up, err := l.startUpload()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second) // past the start of the connection
	since = labNow()
	got, wire := l.dev.pushed.Load(), link.Sent.Load()
	for labNow()-since < busyFor {
		if stalls {
			// What the link carries waits, and passes in order afterwards.
			l.relay.Caller.Stall.Store(true)
			l.relay.Host.Stall.Store(true)
		}
		time.Sleep(600 * time.Millisecond)
		l.relay.Caller.Stall.Store(false)
		l.relay.Host.Stall.Store(false)
		time.Sleep(1400 * time.Millisecond)
	}
	to := labNow()
	got, wire = l.dev.pushed.Load()-got, link.Sent.Load()-wire
	busy := w.v.latencies(since, to)
	r := matrixLink{
		BytesPerSec: rate, Stalls: stalls,
		GoodputShare: float64(got) / (float64(rate) * (to - since).Seconds()), WireRatio: float64(wire) / float64(got),
		InputIdle: millis(percentile(idle, 50)), InputBusy: millis(percentile(busy, 50)),
		InputP95: millis(percentile(busy, 95) - percentile(idle, 95)),
		Dials:    l.count("dial", "relay", since), GivenUp: l.count("dial_given_up", "relay", since), Replaced: l.count("opened", "relay", since),
	}
	r.InputAdded = r.InputBusy - r.InputIdle
	up.Close()
	out := w.finish()
	l.release()
	m.forced(l)
	if len(out.Broken) > 0 {
		t.Errorf("%+v\n%s", out, l.trace(since))
	}
	if r.GoodputShare < 0.85 || r.WireRatio > 1.10 || !stalls && r.InputAdded > 60 {
		timed(t, "%+v\n%s", r, l.trace(since))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Relay = append(m.Relay, r)
}

func percentile(ds []time.Duration, p int) time.Duration {
	if len(ds) == 0 {
		return time.Hour
	}
	ds = slices.Sorted(slices.Values(ds))
	return ds[(len(ds)-1)*p/100]
}

// stopCases are the moments of an Owner Stop: what happened just before the
// click.
var stopCases = map[string]struct {
	cfg    labConfig
	before func(l *lab)
	stall  bool // of the relay, for 3 s
}{
	"direct": {},
	"turn":   {cfg: labConfig{TURN: true}},
	"relay":  {cfg: labConfig{Transport: lend.TransportRelay}},
	"direct silent": {before: func(l *lab) {
		l.router.blocked.Store(true)
		time.Sleep(100 * time.Millisecond)
	}},
	"while the relay is dialed": {before: func(l *lab) {
		l.router.blocked.Store(true)
		time.Sleep(600 * time.Millisecond)
	}},
	"after the change to the relay": {before: func(l *lab) {
		l.router.blocked.Store(true)
		l.waitServing("relay", 5*time.Second)
	}},
	"during the change to direct": {cfg: labConfig{NoUDP: true}, before: func(l *lab) {
		l.router.blocked.Store(false)
		l.waitServing("direct", 30*time.Second)
	}},
	"during an address change": {before: func(l *lab) {
		l.newAddress(labHost)
		time.Sleep(200 * time.Millisecond)
	}},
	"without any route": {before: func(l *lab) {
		l.router.blocked.Store(true)
		for _, k := range l.relay.Links() {
			k.Stall.Store(true)
		}
		time.Sleep(time.Second)
	}},
	"relay stalled": {cfg: labConfig{Transport: lend.TransportRelay}, stall: true, before: func(l *lab) {
		stallRelay(l)
		time.Sleep(50 * time.Millisecond)
	}},
	"relay stalled for a while": {cfg: labConfig{Transport: lend.TransportRelay}, stall: true, before: func(l *lab) {
		stallRelay(l)
		time.Sleep(1500 * time.Millisecond)
	}},
}

func stallRelay(l *lab) {
	for _, k := range l.relay.Links() {
		k.Stall.Store(true)
		time.AfterFunc(3*time.Second, func() { k.Stall.Store(false) })
	}
}

// ownerStop: the access has ended within half a second of the click, and
// nothing reaches the phone or the Caller afterwards.
func (m *matrix) ownerStop(t *testing.T, name string) {
	c := stopCases[name]
	l := startLab(t, c.cfg)
	w := l.load(labLoadConfig{})
	up, err := l.startUpload() // a full queue
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	w.wg.Go(func() { w.commands(25*time.Millisecond, 8*time.Second) })
	time.Sleep(2 * time.Second)
	if c.before != nil {
		c.before(l)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	click, barrier, err := l.stop(ctx)
	if err != nil {
		t.Errorf("stop: %v", err)
	}
	time.Sleep(time.Second) // what follows the barrier has its chance
	before, after := l.sinks.around(barrier)
	late := w.deliveredAfter(barrier)
	w.abandon()
	l.release()
	m.forced(l)
	took := barrier - click
	h := l.history()
	if after+late != 0 {
		t.Errorf("%d device actions and %d deliveries after the stop\n%s", after, late, l.trace(click))
	}
	if before == 0 || took > 500*time.Millisecond || h.Cause != lend.CauseOwnerRevoked {
		t.Errorf("stop took %v; %d device actions before; cause %q\n%s", took, before, h.Cause, l.trace(click))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Stop.Runs++
	m.Stop.Max = max(m.Stop.Max, millis(took))
	if c.stall {
		m.Stop.RelayStall = max(m.Stop.RelayStall, millis(took))
	}
	m.Stop.AfterBarrier += after + late
	m.Stop.Cases = append(m.Stop.Cases, name)
}

// finish checks what no single run can, and writes the record.
func (m *matrix) finish(t *testing.T) {
	for _, r := range m.Rows {
		if r.Runs != matrixRuns {
			t.Errorf("row %s %s: %d runs", r.ID, r.Side, r.Runs)
		}
	}
	for _, e := range m.Idle {
		if e.Commands < 200 {
			t.Errorf("%d commands at %d ms", e.Commands, e.RTT)
		}
	}
	if m.Forced.Runs == 0 || m.Forced.NetworkCalls+m.Forced.Datagrams != 0 {
		t.Errorf("forced relay: %+v", m.Forced)
	}
	if m.Cold.SamplesWhileDirect == 0 || m.Cold.StallCarriersEnded != 0 {
		t.Errorf("cold: %+v", m.Cold)
	}
	slices.SortFunc(m.Relay, func(a, b matrixLink) int { return int(a.BytesPerSec-b.BytesPerSec)*2 + btoi(a.Stalls) - btoi(b.Stalls) })
	slices.SortFunc(m.Idle, func(a, b matrixIdle) int { return int(a.RTT - b.RTT) })
	slices.Sort(m.Stop.Cases)
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range m.Rows {
		t.Logf("row %-3s %-6s picture %5d input %5d (gates %d, %d) %+v %+v refused %d", r.ID, r.Side, r.PictureMax, r.InputMax, r.picture, r.input, r.Pictures, r.Inputs, r.Refused)
	}
	t.Logf("cold %+v\nidle %+v\nstill %+v\nrelay %+v\nstop %+v\nforced %+v", m.Cold, m.Idle, m.Still, m.Relay, m.Stop, m.Forced)
	if dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR"); dir != "" && !raceDetector {
		if err := os.WriteFile(filepath.Join(dir, "matrix.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
