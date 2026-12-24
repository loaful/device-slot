package cli

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
)

// relayPicture is what docs/evidence/relay-picture.json holds of simulated
// leases: the picture under the relay's ceilings, from a phone that makes its
// pictures as it was asked to (labEncoder). Times are in milliseconds.
type relayPicture struct {
	mu sync.Mutex

	Relay    relayDrags    `json:"relay"`
	TURN     relayDrags    `json:"turn"`
	Slow     relaySlow     `json:"slow_link"`
	Slower   relaySlow     `json:"slower_link"`
	Messages relayMessages `json:"messages"`
	Default  relayMessages `json:"relay_default"` // of a borrower that asks for nothing; the others ask for the ceilings
}

type relayDrags struct {
	RTT    int64     `json:"rtt_ms"`
	Runs   int       `json:"runs"`
	FPS    []float64 `json:"swipe_fps"`
	Median float64   `json:"swipe_fps_median"`
	// Unshifted counts from the finger's own times, as
	// v230-02-compare-p20.json did: for the first round trip that is the
	// picture from before the drag.
	Unshifted float64 `json:"swipe_fps_median_not_shifted"`

	unshifted []float64
}

type relaySlow struct {
	Rate     int64     `json:"relay_bytes_per_s"`
	Runs     int       `json:"runs"`
	FPS      []float64 `json:"fps"`
	Median   float64   `json:"fps_median"`
	Taps     []float64 `json:"tap_ack_ms"`
	Tap      float64   `json:"tap_ack_ms_median"`
	Restarts int64     `json:"encoder_restarts"`
	Age      float64   `json:"picture_age_ms_median"` // from the phone to the viewer

	ages []float64
}

type relayMessages struct {
	Runs   int                `json:"runs"`
	FPS    int                `json:"max_fps"` // these two as the phone was asked
	Rate   int                `json:"video_bit_rate"`
	Shown  []float64          `json:"swipe_fps"`
	ShownM float64            `json:"swipe_fps_median"`
	Moving []float64          `json:"moving_per_s_each"`
	Median float64            `json:"moving_per_s"`
	Still  []float64          `json:"still_per_s_each"`
	StillM float64            `json:"still_per_s"`
	Lanes  map[string]float64 `json:"moving_per_s_by_lane"`
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	v = slices.Sorted(slices.Values(v))
	return tenth((v[(len(v)-1)/2] + v[len(v)/2]) / 2)
}

func mean(v []float64) (m float64) {
	for _, f := range v {
		m += f / float64(len(v))
	}
	return tenth(m)
}

func tenth(f float64) float64 { return math.Round(f*10) / 10 }

// roomCount counts the messages that both sides send into the lease's room.
type roomCount struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *roomCount) OnDataFrame(kind, lane, direction string, _ []byte) ([]byte, bool) {
	if kind == "room" {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.n == nil {
			c.n = map[string]int{}
		}
		c.n[lane+" "+direction]++
	}
	return nil, false
}

// during returns the messages a second while f runs.
func (c *roomCount) during(f func()) (all float64, lanes map[string]float64) {
	read := func() map[string]int {
		c.mu.Lock()
		defer c.mu.Unlock()
		n := map[string]int{}
		for k, v := range c.n {
			n[k] = v
		}
		return n
	}
	before, from := read(), time.Now()
	f()
	s := time.Since(from).Seconds()
	lanes = map[string]float64{}
	for k, v := range read() {
		d := float64(v-before[k]) / s
		all += d
		lanes[k] = tenth(d)
	}
	return tenth(all), lanes
}

// drag moves a finger over the screen for d, as a browser reports it: a move
// every 8 ms. It returns when the finger went down and when it stopped.
func (v *labViewer) drag(d time.Duration, n uint64) (down, stop time.Duration, err error) {
	touch := func(action string, i int) error {
		v.mu.Lock()
		h := v.hello
		v.mu.Unlock()
		return v.write(func(gen string) (screen.RecordType, any) {
			in := screen.InputMessage{
				ID: 1<<32 + n*1000 + uint64(i), Epoch: h.Epoch, Op: "touch", Action: action, X: int32(h.Width / 2), Y: int32(h.Height/4) + int32(i),
				Width: uint16(h.Width), Height: uint16(h.Height), StreamGen: gen,
			}
			if action != "up" {
				in.Pressure = 1
			}
			return screen.RecordInput, in
		})
	}
	const every = 8 * time.Millisecond
	down = labNow()
	if err := touch("down", 0); err != nil {
		return 0, 0, err
	}
	moves := int(d / every)
	for i := 1; i <= moves; i++ {
		time.Sleep(down + time.Duration(i)*every - labNow())
		if err := touch("move", i); err != nil {
			return 0, 0, err
		}
	}
	stop = labNow()
	return down, stop, touch("up", moves+1)
}

// rate is the pictures a second shown after from and up to to.
func (v *labViewer) rate(from, to time.Duration) float64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, t := range v.shown {
		if t > from && t <= to {
			n++
		}
	}
	return float64(n) / (to - from).Seconds()
}

// smooth asks for the most that the relay gives.
func smooth(cfg labConfig) labConfig {
	cfg.RelayFPS, cfg.RelayBitRate = screen.RelayMaxFPS, screen.RelayMaxVideoBitRate
	return cfg
}

// drags measures the picture of a screen that follows the finger, over a
// route with the round trip rtt.
func (m *relayPicture) drags(t *testing.T, r *relayDrags, cfg labConfig, rtt time.Duration, swipes int) {
	const long, skip, late = 500 * time.Millisecond, 150 * time.Millisecond, 100 * time.Millisecond // skip is until the drag has settled
	cfg = smooth(cfg)
	cfg.Encoder = labOnDrag
	l := startLab(t, cfg)
	v := l.watch()
	var fps, unshifted []float64
	for n := range swipes {
		down, stop, err := v.drag(long, uint64(n))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(rtt + 400*time.Millisecond)
		fps = append(fps, v.rate(down+rtt+skip, stop+rtt))
		unshifted = append(unshifted, v.rate(down+skip, stop+late))
	}
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	r.RTT, r.Runs = millis(rtt), r.Runs+1
	r.FPS, r.unshifted = append(r.FPS, mean(fps)), append(r.unshifted, mean(unshifted))
}

// watch opens the screen and waits for its first picture.
func (l *lab) watch() *labViewer {
	l.t.Helper()
	v, err := l.view()
	if err != nil {
		l.t.Fatal(err)
	}
	select {
	case <-v.first:
	case <-time.After(15 * time.Second):
		l.t.Fatal("no picture within 15 s")
	}
	return v
}

// unwatch ends the screen and the lease, neither of which may have broken.
func (l *lab) unwatch(v *labViewer) {
	l.t.Helper()
	v.mu.Lock()
	end := v.end
	v.mu.Unlock()
	select {
	case <-v.done:
		l.t.Errorf("the screen ended by itself: %s", end)
	default:
	}
	_ = v.conn.Close()
	<-v.done
	l.release()
}

// slow: everything on the screen moves, over a relay of the given rate.
func (m *relayPicture) slow(t *testing.T, s *relaySlow, rate int64) {
	// A path that falls behind the picture may take a while to say so.
	const settle, span = 12 * time.Second, 10 * time.Second
	l := startLab(t, smooth(labConfig{Transport: lend.TransportRelay, RelayRate: rate, Encoder: labAlways}))
	v := l.watch()
	stop := v.pressing(100 * time.Millisecond)
	time.Sleep(settle)
	from := labNow()
	time.Sleep(span)
	stop()
	fps := tenth(v.rate(from, from+span))
	ms := func(ds []time.Duration) float64 {
		return tenth(float64(percentile(ds, 50)) / float64(time.Millisecond))
	}
	tap, age := ms(v.latencies(from, from+span)), ms(v.ages(from))
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	s.Rate, s.Runs = rate, s.Runs+1
	s.FPS, s.Taps, s.ages = append(s.FPS, fps), append(s.Taps, tap), append(s.ages, age)
	s.Restarts = max(s.Restarts, l.dev.encoders.Load()-1)
}

// pressing taps on the screen all the time until the returned function is
// called.
func (v *labViewer) pressing(every time.Duration) (stop func()) {
	end := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-end:
				return
			case <-time.After(every):
				if v.press() != nil {
					return
				}
			}
		}
	})
	return func() { close(end); wg.Wait() }
}

// ages is how old each picture shown after from was.
func (v *labViewer) ages(from time.Duration) (ds []time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for i, at := range v.shown {
		if at > from {
			ds = append(ds, at-v.made[i])
		}
	}
	return ds
}

// messages: what a lease costs at the broker, with everything on the screen in
// motion under a finger that never rests, and with a still screen.
func (m *relayPicture) messages(t *testing.T, c *relayMessages, cfg labConfig, span time.Duration) {
	var count roomCount
	cfg.Transport, cfg.Encoder, cfg.Broker = lend.TransportRelay, labAlways, &count
	l := startLab(t, cfg)
	v := l.watch()
	time.Sleep(time.Second)
	var shown float64
	moving, lanes := count.during(func() {
		down, stop, err := v.drag(span, 1)
		if err != nil {
			t.Error(err)
		}
		shown = tenth(v.rate(down, stop))
	})
	asked := l.dev.asked()
	l.dev.still.Store(true)
	time.Sleep(3 * time.Second)
	// Eight a second or so: over 8 s, one more or less already shows.
	still, _ := count.during(func() { time.Sleep(5 * span) })
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	c.Runs++
	c.FPS, c.Rate, c.Shown = asked.MaxFPS, asked.VideoBitRate, append(c.Shown, shown)
	c.Moving, c.Still, c.Lanes = append(c.Moving, moving), append(c.Still, still), lanes
}

// TestRelayPicture checks the picture under the relay's ceilings, and what a
// lease costs that does not ask for them. With
// DEVICE_SLOT_EVIDENCE_DIR it measures five times as often and writes the
// result there; the published record is made by
// scripts/record-relay-picture.sh.
func TestRelayPicture(t *testing.T) {
	m := &relayPicture{}
	dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR")
	runs, swipes, span := 1, 3, 4*time.Second
	if dir != "" {
		runs, swipes, span = 5, 6, 8*time.Second
	}
	const turnRTT = 100 * time.Millisecond
	t.Run("all", func(t *testing.T) {
		for run := range runs {
			t.Run(fmt.Sprintf("relay/%d", run), func(t *testing.T) {
				t.Parallel()
				m.drags(t, &m.Relay, labConfig{Transport: lend.TransportRelay}, 400*time.Millisecond, swipes)
			})
			t.Run(fmt.Sprintf("turn/%d", run), func(t *testing.T) {
				t.Parallel()
				m.drags(t, &m.TURN, labConfig{TURN: true, RTT: turnRTT, Mbps: 20}, turnRTT, swipes)
			})
			t.Run(fmt.Sprintf("slow/%d", run), func(t *testing.T) { t.Parallel(); m.slow(t, &m.Slow, 400_000) })
			t.Run(fmt.Sprintf("slower/%d", run), func(t *testing.T) { t.Parallel(); m.slow(t, &m.Slower, 200_000) })
			t.Run(fmt.Sprintf("messages/%d", run), func(t *testing.T) { t.Parallel(); m.messages(t, &m.Messages, smooth(labConfig{}), span) })
			t.Run(fmt.Sprintf("default/%d", run), func(t *testing.T) { t.Parallel(); m.messages(t, &m.Default, labConfig{}, span) })
		}
	})
	for _, r := range []*relayDrags{&m.Relay, &m.TURN} {
		r.Median, r.Unshifted = median(r.FPS), median(r.unshifted)
	}
	for _, s := range []*relaySlow{&m.Slow, &m.Slower} {
		s.Median, s.Tap, s.Age = median(s.FPS), median(s.Taps), median(s.ages)
	}
	for _, c := range []*relayMessages{&m.Messages, &m.Default} {
		c.Median, c.StillM, c.ShownM = median(c.Moving), median(c.Still), median(c.Shown)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	// The record has to show 30; one run on a busy machine may miss that. The
	// old ceilings gave 20 at most.
	if m.Relay.Median < 25 || m.TURN.Median < 25 {
		timed(t, "a drag shows %.1f pictures a second over the relay and %.1f over TURN, want 25", m.Relay.Median, m.TURN.Median)
	}
	// What a slow link carried before the ceilings went up.
	if m.Slow.Median < 19 || m.Slower.Median < 19 {
		timed(t, "a slow relay shows %.1f and %.1f pictures a second, want 20", m.Slow.Median, m.Slower.Median)
	}
	if m.Slow.Age > 400 || m.Slower.Age > 400 {
		timed(t, "the picture is %.0f and %.0f ms old on a slow relay, want 400 at most", m.Slow.Age, m.Slower.Age)
	}
	if m.Slow.Restarts > 1 || m.Slower.Restarts > 1 {
		t.Errorf("the encoder restarted %d and %d times on a slow relay, want once at most", m.Slow.Restarts, m.Slower.Restarts)
	}
	if d := m.Default; d.FPS != 20 || d.Rate != 1_000_000 {
		t.Errorf("a borrower who asks for nothing gets %d pictures a second and %d bit/s over the relay, want 20 and 1000000", d.FPS, d.Rate)
	}
	// About 94 before the relay could do more: 20 pictures and 20 moves a
	// second, and what answers them.
	if m.Default.Median > 100 {
		timed(t, "%.1f messages a second by default, want 100 at most", m.Default.Median)
	}
	if m.Messages.Median > 200 {
		timed(t, "%.1f messages a second, want 200 at most", m.Messages.Median)
	}
	if dir != "" && !raceDetector {
		if err := os.WriteFile(filepath.Join(dir, "relay-picture.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
