package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// tiers is docs/evidence/v230-04-tiers.json: what the picture does while its
// quality changes, on whole leases with a phone whose encoder takes a given
// time to start. Times are in milliseconds.
type tiers struct {
	mu sync.Mutex

	Up struct {
		Runs         int     `json:"runs"`
		Gaps         []int64 `json:"gap_ms"`
		Max          int64   `json:"gap_ms_max"`
		SharpenRuns  int     `json:"sharpen_still_runs"`
		Sharpen      []int64 `json:"sharpen_still_gap_ms"`
		SharpenMax   int64   `json:"sharpen_still_gap_ms_max"`
		OneEncoder   []int64 `json:"one_encoder_gap_ms"`
		OneRestart   int64   `json:"one_encoder_restart_ms"`
		LaunchMillis int64   `json:"launch_ms"`
		EncodeMillis int64   `json:"encoder_start_ms"`
	} `json:"up"`
	Down []*tierFall `json:"down"`
	// Killed are falls whose waiting server Android killed as the route died,
	// so that a new one is launched. Its journal entry, the jar's read-back and
	// the try at the dead server come on top of what the formula counts.
	Killed      []*tierFall `json:"down_waiting_server_killed"`
	ShortStalls struct {
		Runs     int     `json:"runs"`
		Mbit     int     `json:"picture_mbit_s"`
		Stalls   []int64 `json:"stalls_ms"`
		Restarts int64   `json:"encoder_restarts"`
		Extra    []int64 `json:"input_extra_ms"`
		ExtraMax int64   `json:"input_extra_ms_max"`
	} `json:"short_stalls"`
	Leases    int   `json:"leases"`
	JarPushes int64 `json:"jar_pushes_per_lease"`
}

// tierFall is one case of a high-motion picture that loses its direct route.
// Its bound is spec 2.2: max(hold + restart, 0.3 s + dial) + one way +
// keyframe + 0.1 s, all of it from what the case is given.
type tierFall struct {
	Rate    int64   `json:"relay_bytes_per_s"`
	Launch  int64   `json:"launch_ms"`
	Encode  int64   `json:"encoder_start_ms"`
	Parked  bool    `json:"server_ready"`
	Hold    int64   `json:"hold_ms"`
	Restart int64   `json:"restart_ms"`
	Dial    int64   `json:"dial_ms"`
	OneWay  int64   `json:"one_way_ms"`
	Key     int64   `json:"keyframe_ms"`
	Formula int64   `json:"formula_ms"`
	Runs    int     `json:"runs"`
	Gaps    []int64 `json:"gap_ms"`
	Max     int64   `json:"gap_ms_max"`
	Input   int64   `json:"input_ms_max"`
}

const (
	tierHoldMillis = 800
	tierKeyBytes   = 24 << 10
	tierKilledMore = 100 // what a launch may cost beyond the formula
)

func tierFalls(parked bool) (cases []*tierFall) {
	add := func(rate, launch, encode int64) {
		c := &tierFall{Rate: rate, Launch: launch, Encode: encode, Parked: parked, Hold: tierHoldMillis, Dial: 560, OneWay: 200}
		c.Restart = encode
		if !parked {
			c.Restart += launch
		}
		c.Key = tierKeyBytes * 1000 / rate
		c.Formula = max(c.Hold+c.Restart, 300+c.Dial) + c.OneWay + c.Key + 100
		cases = append(cases, c)
	}
	for _, rate := range []int64{400_000, 2_000_000} {
		add(rate, 600, 100) // as on a Pixel 9
		if parked {
			add(rate, 1200, 500)
		}
	}
	return cases
}

// tierLab has an 8 Mbit/s picture on direct and 1 Mbit/s on the relay.
func tierLab(launch, encode int64) labConfig {
	return labConfig{
		HighMotion: true, HighKeyBytes: 120 << 10, HighDeltaBytes: 32 << 10,
		KeyBytes: tierKeyBytes, DeltaBytes: 4 << 10,
		Launch: time.Duration(launch) * time.Millisecond, Encode: time.Duration(encode) * time.Millisecond,
	}
}

// pictureGap is the longest time without a new picture between from and to,
// on a screen that moves since from.
func (v *labViewer) pictureGap(from, to time.Duration) (gap time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	last := from
	for _, t := range v.shown {
		if t > from && last < to {
			gap, last = max(gap, t-last), t
		}
	}
	return max(gap, to-last)
}

// done ends a run and counts what its lease did to the phone.
func (m *tiers) done(t *testing.T, l *lab, w *labLoad, from time.Duration) {
	t.Helper()
	out := w.finish()
	l.release()
	m.mu.Lock()
	m.Leases++
	m.JarPushes = max(m.JarPushes, l.dev.jars.Load())
	m.mu.Unlock()
	if n := l.dev.jars.Load(); n != 1 {
		t.Errorf("the lease pushed the screen's server %d times", n)
	}
	l.dev.mu.Lock()
	left := len(l.dev.procs)
	for name := range l.dev.files {
		if filepath.Ext(name) == ".jar" {
			left++
		}
	}
	l.dev.mu.Unlock()
	if left != 0 {
		t.Errorf("%d servers and jars left on the phone", left)
	}
	if len(out.Broken)+len(out.Hashes)+len(out.Late)+out.Repeated > 0 {
		t.Errorf("%+v\n%s", out, l.trace(from))
	}
}

// up: the picture moves all the time while direct opens, the lease moves to
// it, and the picture gets sharper.
func (m *tiers) up(t *testing.T) {
	cfg := tierLab(600, 100)
	cfg.NoUDP = true
	l := startLab(t, cfg)
	w := l.load(labLoadConfig{})
	time.Sleep(2 * time.Second)
	from := labNow()
	l.router.blocked.Store(false)
	for l.dev.encoders.Load() < 2 && labNow()-from < 32*time.Second {
		time.Sleep(10 * time.Millisecond)
	}
	if l.dev.encoders.Load() < 2 {
		t.Errorf("the picture never got sharper\n%s", l.trace(from))
	}
	time.Sleep(1500 * time.Millisecond)
	gap := millis(w.v.pictureGap(from, labNow()))
	m.done(t, l, w, from)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Up.Runs++
	m.Up.Gaps, m.Up.Max = append(m.Up.Gaps, gap), max(m.Up.Max, gap)
	if gap > 150 {
		timed(t, "picture %d ms (gate 150)\n%s", gap, l.trace(from))
	}
}

// sharpen: the screen is still when the picture gets sharper, and moves again
// just as the phone begins with that: the worst moment.
func (m *tiers) sharpen(t *testing.T, one bool) {
	const launch, encode = 600, 300
	cfg := tierLab(launch, encode)
	cfg.NoUDP, cfg.OneEncoder = true, one
	l := startLab(t, cfg)
	w := l.load(labLoadConfig{TapEvery: -1})
	time.Sleep(2 * time.Second)
	moves := make(chan time.Duration, 1)
	l.router.blocked.Store(false)
	l.waitServing("direct", 30*time.Second)
	l.dev.still.Store(true)
	next := func(string) {
		if l.dev.still.CompareAndSwap(true, false) {
			moves <- labNow()
		}
	}
	l.dev.atServer.Store(&next)
	var from time.Duration
	select {
	case from = <-moves:
	case <-time.After(5 * time.Second):
		t.Fatalf("the picture never got sharper\n%s", l.trace(0))
	}
	time.Sleep(3 * time.Second)
	gap := millis(w.v.pictureGap(from, labNow()))
	sharp := w.v.sharp()
	m.done(t, l, w, from)
	if !sharp {
		t.Errorf("the picture never got sharper\n%s", l.trace(from))
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Up.LaunchMillis, m.Up.EncodeMillis = launch, encode
	gate := int64(150)
	if one {
		gate = launch + 2*encode + 150
		m.Up.OneEncoder, m.Up.OneRestart = append(m.Up.OneEncoder, gap), launch+encode
	} else {
		m.Up.SharpenRuns++
		m.Up.Sharpen, m.Up.SharpenMax = append(m.Up.Sharpen, gap), max(m.Up.SharpenMax, gap)
	}
	if gap > gate {
		timed(t, "picture %d ms (gate %d)\n%s", gap, gate, l.trace(from))
	}
}

// sharp reports whether the last frame is of the direct tier.
func (v *labViewer) sharp() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.lastBytes > 16<<10
}

func (m *tiers) down(t *testing.T, c *tierFall, run int) {
	cfg := tierLab(c.Launch, c.Encode)
	cfg.RelayRate = c.Rate
	l := startLab(t, cfg)
	w := l.load(labLoadConfig{NoTransfers: true})
	time.Sleep(4 * time.Second)
	if !c.Parked {
		l.dev.killParked()
	}
	from := labNow()
	l.silence(labSides[run%2], run/2, true)
	time.Sleep(5 * time.Second)
	picture, taps := w.v.gaps(from, labNow())
	gap, input := picture.long(), taps.long()
	m.done(t, l, w, from)
	m.mu.Lock()
	defer m.mu.Unlock()
	c.Runs++
	c.Gaps, c.Max, c.Input = append(c.Gaps, millis(gap)), max(c.Max, millis(gap)), max(c.Input, millis(input))
	bound := c.Formula
	if !c.Parked {
		bound += tierKilledMore
	}
	if millis(gap) > bound {
		timed(t, "picture %v (bound %d ms), input %v\n%s", gap, bound, input, l.trace(from))
	}
}

func (m *tiers) shortStalls(t *testing.T, run int) {
	l := startLab(t, tierLab(600, 100))
	w := l.load(labLoadConfig{NoTransfers: true, TapEvery: 20 * time.Millisecond})
	time.Sleep(3 * time.Second)
	began, before := labNow(), l.dev.encoders.Load()
	var worst int64
	for _, stall := range []int64{250, 500, 650} {
		from := labNow()
		l.silence(labSides[run%2], run/2, true)
		time.Sleep(time.Duration(stall)*time.Millisecond - (labNow() - from))
		l.silence(labSides[run%2], run/2, false)
		took := labNow() - from
		time.Sleep(2500 * time.Millisecond)
		_, input := w.v.gaps(from, labNow())
		worst = max(worst, millis(input.long()-took))
	}
	restarts := l.dev.encoders.Load() - before
	m.done(t, l, w, began)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ShortStalls.Runs++
	m.ShortStalls.Restarts += restarts
	m.ShortStalls.Extra, m.ShortStalls.ExtraMax = append(m.ShortStalls.Extra, worst), max(m.ShortStalls.ExtraMax, worst)
	if restarts != 0 || worst > 100 {
		timed(t, "%d encoder restarts, input %d ms longer than the stall\n%s", restarts, worst, l.trace(began))
	}
}

// TestPictureTiers holds the DONE WHEN lines of the picture's Goal. With
// DEVICE_SLOT_EVIDENCE_DIR it also writes what it measured there; the
// published record is made by scripts/record-tiers.sh.
func TestPictureTiers(t *testing.T) {
	if testing.Short() {
		t.Skip("takes a minute")
	}
	m := &tiers{Down: tierFalls(true), Killed: tierFalls(false)}
	m.ShortStalls.Mbit, m.ShortStalls.Stalls = 8, []int64{250, 500, 650}
	runs := 6
	if raceDetector {
		runs = 1
	}
	t.Run("all", func(t *testing.T) {
		for run := range runs {
			t.Run(fmt.Sprintf("up/%d", run), func(t *testing.T) { t.Parallel(); m.up(t) })
			t.Run(fmt.Sprintf("sharpen/%d", run), func(t *testing.T) { t.Parallel(); m.sharpen(t, false) })
			t.Run(fmt.Sprintf("one-encoder/%d", run), func(t *testing.T) { t.Parallel(); m.sharpen(t, true) })
			t.Run(fmt.Sprintf("stalls/%d", run), func(t *testing.T) { t.Parallel(); m.shortStalls(t, run) })
			for _, c := range slices.Concat(m.Down, m.Killed) {
				t.Run(fmt.Sprintf("down/%d/%d/%v/%d", c.Rate, c.Encode, c.Parked, run), func(t *testing.T) { t.Parallel(); m.down(t, c, run) })
			}
		}
	})
	for _, s := range [][]int64{m.Up.Gaps, m.Up.Sharpen, m.Up.OneEncoder, m.ShortStalls.Extra} {
		slices.Sort(s)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	if dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR"); dir != "" && !raceDetector {
		if err := os.WriteFile(filepath.Join(dir, "tiers.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
