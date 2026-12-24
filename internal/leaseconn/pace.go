package leaseconn

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/loaful/device-slot/internal/route"
)

const (
	// bulkQueue is what bulk may keep waiting at the narrowest link of a UDP
	// route while somebody watches the screen. Inputs and the picture have
	// connections of their own but share that link, and wait behind it.
	bulkQueue = 128 << 10
	bulkChunk = 32 << 10
	// queueNoise is a queueing delay that is none. A queue of bulkQueue is not
	// even that long on a fast link, which gets one of twice as much instead.
	queueNoise = 4 * time.Millisecond
	// bulkCredit is how far a writer may fall behind and catch up at once.
	bulkCredit = 5 * time.Millisecond
	// longestTurn bounds the round trip that is believed: a peer that holds its
	// acknowledgements back slows bulk to bulkQueue in that time and no further.
	longestTurn = time.Second
	// watchedFor is how long a screen counts as watched after its last picture
	// group: MJPEG has none open between two frames.
	watchedFor = 2 * time.Second
)

// pace holds bulk writes back so that they build no long queue: window bytes
// are written per round trip, spread over it, and every round trip chooses the
// window again. Of what was written in the last one, the share min/srtt is what
// the way itself holds and the rest is queue. So that share plus bulkQueue
// leaves bulkQueue waiting, whatever the link's rate is and however long the
// way. Without a queue the window grows by half. A round trip in which the
// writer used less than half of it changes nothing: the next transfer starts
// with what the last one found out.
type pace struct {
	groups atomic.Int64 // picture groups open
	last   atomic.Int64 // when the last one closed, in Unix nanoseconds

	mu      sync.Mutex
	window  float64       // bytes
	settled bool          // window has met a queue: from here on it moves by halves
	chosen  time.Time     // when window was
	since   int           // bytes admitted since then
	free    time.Time     // when the last of them is through at this pace
	freed   chan struct{} // closed when what was admitted until then need not wait
}

func (p *pace) shown(n int64) {
	if n < 0 {
		p.last.Store(time.Now().UnixNano())
	}
	p.groups.Add(n)
}

func (p *pace) watched(now time.Time) bool {
	return p.groups.Load() > 0 || now.UnixNano()-p.last.Load() < int64(watchedFor)
}

// admit takes n bytes in at now and returns how long they wait, unless freed
// closes before that.
func (p *pace) admit(now time.Time, n int, srtt, least time.Duration) (wait time.Duration, freed <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	srtt = min(max(srtt, time.Millisecond), longestTurn)
	if d := now.Sub(p.chosen); d >= srtt {
		rate := float64(p.since) / d.Seconds()
		used := rate * srtt.Seconds()
		window := max(bulkQueue, rate*(2*queueNoise).Seconds())
		queued := srtt-least >= queueNoise
		if queued {
			window += rate * least.Seconds()
		} else {
			window += 1.5 * used
		}
		switch {
		case p.window == 0:
			p.window = bulkQueue
		case used < p.window/2: // the writer had less to write: this says nothing
		case !p.settled && !queued:
			p.window = window
		default:
			// The measured queue is a round trip old: go half the way.
			p.window += (window - p.window) / 2
			p.settled = true
		}
		p.chosen, p.since = now, 0
	}
	if from := now.Add(-bulkCredit); p.free.Before(from) {
		p.free = from
	}
	wait = max(p.free.Sub(now), 0)
	p.free = p.free.Add(time.Duration(float64(n) / p.window * float64(srtt)))
	p.since += n
	if p.freed == nil {
		p.freed = make(chan struct{})
	}
	return wait, p.freed
}

// forgive drops what the writers owe, because nobody watches or another kind of
// route serves: those that come do not wait, and those that wait go on.
func (p *pace) forgive() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.free = time.Time{}
	if p.freed != nil {
		close(p.freed)
		p.freed = nil
	}
}

// paced says whether bulk is paced on a route. The room has a window of its own
// (route.Config.PathChanged).
func paced(k route.Kind) bool { return k == route.Direct || k == route.TURN }

// awaitBulk waits until n more bytes of bulk may be written on s. While nobody
// watches the screen it only measures, so that a screen opened beside a
// transfer finds the window that fits.
func (c *Conn) awaitBulk(s *stream, n int) {
	c.mu.Lock()
	serving := c.status.Serving
	c.mu.Unlock()
	if !paced(serving) {
		return
	}
	st := c.lanes[route.Bulk].conn.Load().ConnectionStats()
	now := time.Now()
	d, freed := c.pace.admit(now, n, st.SmoothedRTT, st.MinRTT)
	if !c.pace.watched(now) {
		c.pace.forgive()
		return
	}
	if d > 0 {
		s.pause(d, freed)
	}
}
