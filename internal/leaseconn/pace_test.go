package leaseconn

import (
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// A writer that always has more, on links of many rates and lengths: the queue
// it keeps in front of the link is short, and the link stays full.
func TestBulkKeepsAShortQueue(t *testing.T) {
	t.Parallel()
	const maxWindow = 8 << 20
	for _, rate := range []int{300_000, 2_500_000, 6_250_000, 60_000_000} {
		for _, least := range []time.Duration{2 * time.Millisecond, 40 * time.Millisecond, 200 * time.Millisecond} {
			var p pace
			start := time.Unix(1000, 0)
			now, free, srtt := start, start, least
			type ack struct {
				at  time.Time
				rtt time.Duration
			}
			var acks []ack           // of what is in flight
			cwnd := bulkChunk        // QUIC's: here it only ever grows
			var queued time.Duration // the longest an input waits once settled
			sent := 0
			const run, settled = 20 * time.Second, 5 * time.Second
			for now.Sub(start) < run {
				for len(acks) > 0 && !acks[0].at.After(now) {
					srtt = acks[0].rtt                // the mean of a chunk's many packets
					if len(acks)*bulkChunk > cwnd/2 { // as in QUIC, only a window in use grows
						cwnd = min(cwnd+bulkChunk, maxWindow)
					}
					acks = acks[1:]
				}
				if (len(acks)+1)*bulkChunk > cwnd {
					now = acks[0].at
					continue
				}
				wait, _ := p.admit(now, bulkChunk, srtt, least)
				now = now.Add(wait)
				if free.Before(now) {
					free = now
				}
				free = free.Add(bulkChunk * time.Second / time.Duration(rate))
				rtt := free.Sub(now) + least
				acks = append(acks, ack{now.Add(rtt), rtt})
				if now.Sub(start) > settled {
					sent += bulkChunk
					queued = max(queued, free.Sub(now))
				}
				now = now.Add(100 * time.Microsecond) // the writer's own speed
			}
			most := min(float64(rate), maxWindow/least.Seconds()) // what fits
			share := float64(sent) / (most * (run - settled).Seconds())
			limit := 2*bulkQueue*time.Second/time.Duration(rate) + 60*time.Millisecond // and what it overshoots by
			if queued > limit || share < 0.9 {
				t.Errorf("%d bytes/s, %v long: queue up to %v (limit %v), %.2f of what fits", rate, least, queued, limit, share)
			}
		}
	}
}

// Several bulk streams wait their turn beside a watched screen. When a writer
// finds that nobody watches any more, none of them waits on, also when somebody
// watches again at once; those that come then wait as before.
func TestNoWriterWaitsForAScreenNobodyWatches(t *testing.T) {
	t.Parallel()
	var p pace
	now, far := time.Unix(1000, 0), 200*time.Millisecond
	closed := func(c <-chan struct{}) bool {
		select {
		case <-c:
			return true
		default:
			return false
		}
	}
	var before []<-chan struct{}
	for range 32 {
		_, freed := p.admit(now, bulkChunk, far, far)
		before = append(before, freed)
	}
	p.forgive()
	first, _ := p.admit(now, bulkChunk, far, far)
	second, after := p.admit(now, bulkChunk, far, far)
	for _, freed := range before {
		if !closed(freed) {
			t.Fatal("a writer admitted before still waits")
		}
	}
	if first != 0 || second <= 0 || closed(after) {
		t.Errorf("afterwards the first waits %v, the second %v, freed %v", first, second, closed(after))
	}
}

// However long bulk is held back, whoever ends the stream, its deadline or the
// lease's access does not wait for that.
func TestAHeldBackWriterIsLetGo(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*Conn, tunnel.Stream){
		"deadline": func(_ *Conn, st tunnel.Stream) { _ = st.SetDeadline(time.Now()) },
		"close":    func(_ *Conn, st tunnel.Stream) { _ = st.Close() },
		"access":   func(c *Conn, _ tunnel.Stream) { _ = c.CloseDataLane() },
		"no route": func(c *Conn, _ tunnel.Stream) { c.pace.forgive() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newPair(t, lend.TransportDirect, nil)
			p.add(t, newWire(tunnel.PathDirectLAN))
			p.connect(t)
			st, err := p.caller.OpenStream(t.Context(), route.Bulk)
			if err != nil {
				t.Fatal(err)
			}
			_ = st.SetDeadline(time.Now().Add(time.Hour))
			pace := &p.caller.pace
			pace.shown(1)
			pace.mu.Lock()
			pace.free = time.Now().Add(time.Hour)
			pace.mu.Unlock()
			wrote := make(chan error, 1)
			go func() {
				_, err := st.Write([]byte("x"))
				wrote <- err
			}()
			select {
			case err := <-wrote:
				t.Fatalf("the writer was not held back: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			end(p.caller, st)
			select {
			case err := <-wrote:
				if (err == nil) != (name == "no route") {
					t.Errorf("the write ended with %v", err)
				}
			case <-time.After(hang): // it is held back for an hour
				t.Error("the writer still waits")
			}
		})
	}
}

// A peer that acknowledges after minutes slows bulk to a floor, not to nothing.
func TestALateAcknowledgementHoldsBulkBackABit(t *testing.T) {
	t.Parallel()
	var p pace
	now := time.Unix(1000, 0)
	const chunks = 400
	start := now
	for range chunks {
		wait, _ := p.admit(now, bulkChunk, 10*time.Minute, time.Millisecond)
		now = now.Add(wait)
	}
	if took, most := now.Sub(start), 110*chunks*bulkChunk*longestTurn/bulkQueue/100; took > most {
		t.Errorf("%d bytes took %v, want at most %v", chunks*bulkChunk, took, most)
	}
}

// Only a picture makes a screen watched, not any stream the peer opens on the
// picture's connection.
func TestOnlyAPictureIsWatched(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	st, err := p.caller.OpenStream(t.Context(), route.Picture)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	peer, err := p.host.AcceptStream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = peer.Close(), st.Close()
	for _, c := range []*Conn{p.caller, p.host} {
		if n := c.pace.groups.Load(); n != 0 || c.pace.watched(time.Now()) {
			t.Errorf("%d groups, watched %v", n, c.pace.watched(time.Now()))
		}
	}
	g, err := p.host.OpenGroup(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !p.host.pace.watched(time.Now()) {
		t.Error("an open picture group is not watched")
	}
	g.Cancel()
	if n := p.host.pace.groups.Load(); n != 0 {
		t.Errorf("%d groups after the only one ended", n)
	}
}
