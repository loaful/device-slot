package cli

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/screen"
)

// relayPicture is what is measured on simulated leases: the picture under the
// relay's ceilings, from a phone that makes its pictures as it was asked to
// (labEncoder). Times are in milliseconds.
type relayPicture struct {
	mu sync.Mutex

	Relay    relayDrags    `json:"relay"`
	TURN     relayDrags    `json:"turn"`
	Slow     relaySlow     `json:"slow_link"`
	Slower   relaySlow     `json:"slower_link"`
	Jitter   relayJitter   `json:"jitter"`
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

// relayJitter is a relay that stands still again and again, and catches up.
type relayJitter struct {
	RTT       int64     `json:"rtt_ms"`
	Runs      int       `json:"runs"`
	FPS       []float64 `json:"fps"`
	Median    float64   `json:"fps_median"`
	Restarts  int64     `json:"encoder_restarts"` // over all runs, like the two below
	Falls     int64     `json:"tier_falls"`
	Overflows int64     `json:"overflows"` // keyframes after the first: the picture before each was dropped
	Age       float64   `json:"picture_age_ms_median"`
	Tap       float64   `json:"tap_ack_ms_median"`
	Stood     int64     `json:"stood_ms"` // the most that something else kept a run from running

	ages, taps []float64
}

type relayMessages struct {
	Runs   int                `json:"runs"`
	Size   int                `json:"max_size"` // these three as the phone was asked
	FPS    int                `json:"max_fps"`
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
	return math.Round(all*100) / 100, lanes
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
	tap, age := medianMS(v.latencies(from, from+span)), medianMS(v.ages(from))
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	s.Rate, s.Runs = rate, s.Runs+1
	s.FPS, s.Taps, s.ages = append(s.FPS, fps), append(s.Taps, tap), append(s.ages, age)
	s.Restarts = max(s.Restarts, l.dev.encoders.Load()-1)
}

// The relay stands still for a time from stallShort to stallLong once every
// stallEvery, for both sides and both ways. What waits goes on afterwards.
const (
	stallEvery = 2 * time.Second
	stallShort = 200 * time.Millisecond
	stallLong  = 800 * time.Millisecond
)

// stalling makes the relay stand still again and again until the returned
// function is called. The same seed gives the same times.
func (l *lab) stalling(seed uint64) (stop func()) {
	end := make(chan struct{})
	var wg sync.WaitGroup
	hold := func(on bool) {
		for _, link := range l.relay.Links() {
			link.Stall.Store(on)
		}
	}
	wg.Go(func() {
		defer hold(false)
		long := rand.New(rand.NewPCG(seed, 0))
		for at := labNow(); ; at += stallEvery {
			for i, d := range []time.Duration{0, stallShort + time.Duration(long.Int64N(int64(stallLong-stallShort)))} {
				select {
				case <-end:
					return
				case <-time.After(at + d - labNow()):
					hold(i == 0)
				}
			}
			select {
			case <-end:
				return
			case <-time.After(at + stallEvery - labNow()):
			}
		}
	})
	return func() { close(end); wg.Wait() }
}

// jitter: everything on the screen moves, over a relay that stands still again
// and again.
func (m *relayPicture) jitter(t *testing.T, j *relayJitter, seed uint64) {
	const settle, long = 4 * time.Second, 20 * time.Second
	cfg := smooth(labConfig{Transport: lend.TransportRelay, Encoder: labAlways})
	l := startLab(t, cfg)
	v := l.watch()
	calm := l.stalling(seed)
	stop := v.pressing(100 * time.Millisecond)
	time.Sleep(settle)
	from := labNow()
	time.Sleep(long)
	to := labNow()
	stop()
	asked := l.dev.asked()
	calm()
	fps, tap, age := tenth(v.rate(from, to)), medianMS(v.latencies(from, to)), medianMS(v.ages(from))
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	j.RTT, j.Runs, j.Stood = millis(l.cfg.RelayRTT), j.Runs+1, max(j.Stood, millis(span{from: from, to: to}.stood()))
	j.FPS, j.taps, j.ages = append(j.FPS, fps), append(j.taps, tap), append(j.ages, age)
	j.Restarts += l.dev.encoders.Load() - 1
	j.Overflows += int64(v.keys - 1)
	if asked.MaxFPS < screen.RelayMaxFPS {
		j.Falls++
	}
}

func medianMS(ds []time.Duration) float64 {
	return tenth(float64(percentile(ds, 50)) / float64(time.Millisecond))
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
	// Eight a second or so: over 8 s, one more or less already shows. The record
	// compares two versions, and needs a minute to tell them from the machine.
	quiet := 5 * span
	if os.Getenv("DEVICE_SLOT_EVIDENCE_DIR") != "" {
		quiet = time.Minute
	}
	still, _ := count.during(func() { time.Sleep(quiet) })
	l.unwatch(v)
	m.mu.Lock()
	defer m.mu.Unlock()
	c.Runs++
	c.Size, c.FPS, c.Rate, c.Shown = asked.MaxSize, asked.MaxFPS, asked.VideoBitRate, append(c.Shown, shown)
	c.Moving, c.Still, c.Lanes = append(c.Moving, moving), append(c.Still, still), lanes
}

// TestRelayPicture checks the picture under the relay's ceilings, also on a
// relay that stands still at times, and what a lease costs that does not ask for
// them. With DEVICE_SLOT_EVIDENCE_DIR it only writes what it measured there,
// for scripts/record-relay-picture.sh, which runs it again and again with
// another DEVICE_SLOT_EVIDENCE_RUN and judges all runs together.
func TestRelayPicture(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	const swipes, span = 3, 4 * time.Second
	m := &relayPicture{}
	dir := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR")
	seed, _ := strconv.ParseUint(os.Getenv("DEVICE_SLOT_EVIDENCE_RUN"), 10, 64)
	const turnRTT = 100 * time.Millisecond
	t.Run("all", func(t *testing.T) {
		row := func(name string, f func(t *testing.T)) {
			t.Run(name, func(t *testing.T) { t.Parallel(); f(t) })
		}
		row("relay", func(t *testing.T) {
			m.drags(t, &m.Relay, labConfig{Transport: lend.TransportRelay}, 400*time.Millisecond, swipes)
		})
		row("turn", func(t *testing.T) {
			m.drags(t, &m.TURN, labConfig{TURN: true, RTT: turnRTT, Mbps: 20}, turnRTT, swipes)
		})
		row("slow", func(t *testing.T) { m.slow(t, &m.Slow, 400_000) })
		row("slower", func(t *testing.T) { m.slow(t, &m.Slower, 200_000) })
		row("jitter", func(t *testing.T) { m.jitter(t, &m.Jitter, seed) })
		row("messages", func(t *testing.T) { m.messages(t, &m.Messages, smooth(labConfig{}), span) })
		row("default", func(t *testing.T) { m.messages(t, &m.Default, labConfig{}, span) })
	})
	for _, r := range []*relayDrags{&m.Relay, &m.TURN} {
		r.Median, r.Unshifted = median(r.FPS), median(r.unshifted)
	}
	for _, s := range []*relaySlow{&m.Slow, &m.Slower} {
		s.Median, s.Tap, s.Age = median(s.FPS), median(s.Taps), median(s.ages)
	}
	j := &m.Jitter
	j.Median, j.Tap, j.Age = median(j.FPS), median(j.taps), median(j.ages)
	for _, c := range []*relayMessages{&m.Messages, &m.Default} {
		c.Median, c.StillM, c.ShownM = median(c.Moving), median(c.Still), median(c.Shown)
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	if dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "relay-picture.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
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
	if j.Median < 30 || j.Restarts > 0 || j.Falls > 0 {
		timed(t, "a relay that stands still at times shows %.1f pictures a second, with %d encoder restarts and %d falls to the slow tier, want 30 and none",
			j.Median, j.Restarts, j.Falls)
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
}
