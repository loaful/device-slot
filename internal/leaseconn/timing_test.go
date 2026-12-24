package leaseconn

import (
	"context"
	"encoding/binary"
	"io"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// gaps records when something arrived and finds the longest pause.
type gaps struct {
	mu sync.Mutex
	at []time.Time
}

func (g *gaps) hit() { g.mu.Lock(); g.at = append(g.at, time.Now()); g.mu.Unlock() }

func (g *gaps) longest(from, to time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	at := append([]time.Time{from}, g.at...)
	at = append(at, to)
	sort.Slice(at, func(i, j int) bool { return at[i].Before(at[j]) })
	var most time.Duration
	for i := 1; i < len(at); i++ {
		if at[i-1].Before(from) || at[i].After(to) {
			continue
		}
		most = max(most, at[i].Sub(at[i-1]))
	}
	return most
}

// traffic runs a picture the room can carry (30 frames a second, 1 Mbit/s, a
// keyframe and so a new group every second) and an input answered 25 times a
// second, and records what arrives at the Caller.
func traffic(t *testing.T, p pair) (picture, input *gaps) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	picture, input = &gaps{}, &gaps{}
	t.Cleanup(p.caller.Busy())
	t.Cleanup(p.host.Busy())
	go func() {
		tk := time.NewTicker(33 * time.Millisecond)
		defer tk.Stop()
		var g tunnel.Group
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
			}
			size := 3 << 10
			if i%30 == 0 {
				if g != nil {
					_ = g.Finish()
				}
				var err error
				if g, err = p.host.OpenGroup(ctx); err != nil {
					return
				}
				size = 24 << 10
			}
			b := make([]byte, 4+size)
			binary.BigEndian.PutUint32(b, uint32(size))
			if _, err := g.Write(b); err != nil {
				return
			}
		}
	}()
	go func() {
		for {
			g, err := p.caller.AcceptGroup(ctx)
			if err != nil {
				return
			}
			go func() {
				defer g.Close()
				var hdr [4]byte
				for {
					if _, err := io.ReadFull(g, hdr[:]); err != nil {
						return
					}
					if _, err := io.CopyN(io.Discard, g, int64(binary.BigEndian.Uint32(hdr[:]))); err != nil {
						return
					}
					picture.hit()
				}
			}()
		}
	}()
	go echo(p.host)
	st, err := p.caller.OpenStream(ctx, route.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		tk := time.NewTicker(40 * time.Millisecond)
		defer tk.Stop()
		for range tk.C {
			if _, err := st.Write([]byte("tap!")); err != nil || ctx.Err() != nil {
				return
			}
		}
	}()
	go func() {
		b := make([]byte, 4)
		for {
			if _, err := io.ReadFull(st, b); err != nil {
				return
			}
			input.hit()
		}
	}()
	return picture, input
}

// The transport alone meets the gates of the acceptance matrix, with a relay
// of 400 ms round trip and 0.56 s to dial.
func TestGapsAtTheTransport(t *testing.T) {
	stall := func(d time.Duration) func(*testing.T, pair, *wire) {
		return func(_ *testing.T, _ pair, w *wire) {
			w.cut.Store(true)
			time.AfterFunc(d, func() { w.cut.Store(false) })
		}
	}
	lose := func(percent int64) func(*testing.T, pair, *wire) {
		return func(_ *testing.T, _ pair, w *wire) { w.loss.Store(percent) }
	}
	runs := 1
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	if n, _ := strconv.Atoi(os.Getenv("DEVICE_SLOT_GAP_RUNS")); n > 0 {
		runs = n
	}
	for _, tc := range []struct {
		name           string
		relayFirst     bool
		event          func(t *testing.T, p pair, w *wire)
		watch          int // seconds
		picture, input int // ms
	}{
		{"6 direct dies", false, func(_ *testing.T, _ pair, w *wire) { w.cut.Store(true) }, 5, 1400, 1600},
		{"6 to the caller only", false, func(_ *testing.T, _ pair, w *wire) { w.ends[1].cut.Store(true) }, 5, 1400, 1600},
		{"6 to the host only", false, func(_ *testing.T, _ pair, w *wire) { w.ends[0].cut.Store(true) }, 5, 1400, 1600},
		{"7 the relay is cut for 5 s", true, func(_ *testing.T, p pair, _ *wire) {
			p.net.cut.Store(true)
			time.AfterFunc(5*time.Second, func() { p.net.cut.Store(false) })
		}, 10, 6500, 6500},
		{"11 direct found", true, func(t *testing.T, p pair, w *wire) { p.add(t, w) }, 5, 150, 150},
		{"12a direct stalls 0.5 s", false, stall(500 * time.Millisecond), 4, 700, 700},
		{"12b direct stalls 1 s", false, stall(time.Second), 6, 1400, 1200},
		{"12c direct stalls 2 s", false, stall(2 * time.Second), 7, 1400, 1600},
		{"14a direct loses 10%", false, lose(10), 10, 600, 600},
		{"14b direct loses 20%", false, lose(20), 10, 1200, 1200},
		{"14c direct loses 30%", false, lose(30), 10, 800, 800},
	} {
		for range runs {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				p := newPair(t, lend.TransportAuto, nil)
				p.net.delay.Store(int64(100 * time.Millisecond))   // each way of each side
				p.net.connect.Store(int64(360 * time.Millisecond)) // with one round trip to the broker: 0.56 s
				w := newWire(tunnel.PathDirectLAN)
				if tc.relayFirst {
					p.caller.UseRoom()
					p.host.UseRoom()
				} else {
					p.add(t, w)
				}
				p.connect(t)
				picture, input := traffic(t, p)
				time.Sleep(3 * time.Second)
				from := time.Now()
				tc.event(t, p, w)
				time.Sleep(time.Duration(tc.watch) * time.Second)
				pg, ig := picture.longest(from, time.Now()).Milliseconds(), input.longest(from, time.Now()).Milliseconds()
				t.Logf("picture %d ms, input %d ms, %+v", pg, ig, p.caller.LinkStatus())
				// The race detector slows it: `make gate` measures without.
				if !raceDetector && (pg > int64(tc.picture) || ig > int64(tc.input)) {
					t.Errorf("picture %d ms (gate %d), input %d ms (gate %d)", pg, tc.picture, ig, tc.input)
				}
			})
		}
	}
}
