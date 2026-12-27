package cli

import (
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"
)

// An upload at full speed shares the direct way with the inputs. It must fill
// the link and still keep them short of a long queue, however long it lasts.
func TestInputBesideAnUploadOnDirect(t *testing.T) {
	if testing.Short() {
		t.Skip("takes half a minute")
	}
	for _, c := range []struct {
		mbps  float64
		added time.Duration
	}{{20, 100 * time.Millisecond}, {50, 45 * time.Millisecond}} {
		t.Run(fmt.Sprintf("%v Mbps", c.mbps), func(t *testing.T) {
			l := startLab(t, labConfig{RTT: 40 * time.Millisecond, Mbps: c.mbps})
			w := l.load(labLoadConfig{NoTransfers: true})
			time.Sleep(2 * time.Second)
			idle := percentile(w.v.latencies(0, labNow()), 50)
			up, err := l.startUpload()
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(4 * time.Second) // past the start of the connection
			since, got := labNow(), l.dev.pushed.Load()
			time.Sleep(8 * time.Second)
			to := labNow()
			share := float64(l.dev.pushed.Load()-got) * 8 / 1e6 / c.mbps / (to - since).Seconds()
			busy := w.v.latencies(since, to)
			up.Close()
			if out := w.finish(); len(out.Broken) > 0 {
				t.Errorf("%+v", out)
			}
			p50, p95 := percentile(busy, 50)-idle, percentile(busy, 95)-idle
			t.Logf("inputs wait %v longer, at the 95th percentile %v; %.2f of the link used", p50, p95, share)
			if p50 > c.added || p95 > 2*c.added || share < 0.85 {
				timed(t, "want at most %v and %v, and 0.85", c.added, 2*c.added)
			}
		})
	}
}

// While the borrower uploads, the lender's side only acknowledges, and its
// round trips measure the queue of the upload. That must not end the slow start
// of the download that follows.
func TestDownloadAfterAnUpload(t *testing.T) {
	const mbps = 50
	l := startLab(t, labConfig{RTT: 40 * time.Millisecond, Mbps: mbps})
	up, err := l.startUpload()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	up.Close()
	time.Sleep(500 * time.Millisecond)

	c, err := l.service("sync:")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(syncRecord("RECV", []byte(labFast))); err != nil {
		t.Fatal(err)
	}
	defer l.dev.endPull(labFast)
	var got int64
	for end, hdr := time.Now().Add(3*time.Second), make([]byte, 8); time.Now().Before(end); {
		if _, err := io.ReadFull(c, hdr); err != nil {
			t.Fatal(err)
		}
		n, err := io.CopyN(io.Discard, c, int64(binary.LittleEndian.Uint32(hdr[4:])))
		if got += n; err != nil {
			t.Fatal(err)
		}
	}
	share := float64(got) * 8 / 1e6 / mbps / 3
	t.Logf("the download used %.2f of the link", share)
	if share < 0.75 {
		timed(t, "want 0.75")
	}
}

// Short transfers on a long way beside a watched screen: each begins with what
// the last one found out about the link and does not feel its way up again.
func TestTransfersInTurnWhileWatched(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 12 s")
	}
	const (
		mbps = 50
		name = "/data/local/tmp/turn"
	)
	l := startLab(t, labConfig{RTT: 200 * time.Millisecond, Mbps: mbps})
	w := l.load(labLoadConfig{NoTransfers: true})
	data := make([]byte, 8_000_000)
	labFill(data)
	least := time.Duration(len(data)) * 8 * time.Second / (mbps * 1e6)
	for i := range 2 {
		c, err := l.service("sync:")
		if err != nil {
			t.Fatal(err)
		}
		start, hdr := time.Now(), make([]byte, 8)
		file := syncRecord("SEND", []byte(name+",33188"))
		for part := range slices.Chunk(data, 64<<10) {
			file = append(file, syncRecord("DATA", part)...)
		}
		if _, err := c.Write(append(file, "DONE\x00\x00\x00\x00"...)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(c, hdr); err != nil || string(hdr[:4]) != "OKAY" {
			t.Fatalf("%q %v", hdr, err)
		}
		up := time.Since(start)
		start = time.Now()
		if _, err := c.Write(syncRecord("RECV", []byte(name))); err != nil {
			t.Fatal(err)
		}
		for got := 0; got < len(data); {
			if _, err := io.ReadFull(c, hdr); err != nil {
				t.Fatal(err)
			}
			n, err := io.CopyN(io.Discard, c, int64(binary.LittleEndian.Uint32(hdr[4:])))
			if got += int(n); err != nil {
				t.Fatal(err)
			}
		}
		down := time.Since(start)
		_ = c.Close()
		t.Logf("turn %d: up %v, down %v; the link alone takes %v", i, up, down, least)
		// The first turn still opens the connection.
		if limit := least + 500*time.Millisecond; i > 0 && (up > limit || down > limit) {
			timed(t, "want at most %v", limit)
		}
	}
	if out := w.finish(); len(out.Broken) > 0 {
		t.Errorf("%+v", out)
	}
}

// Somebody opens the screen while a transfer runs: the transfer lets its queue
// drain and goes on, it does not start again from nothing.
func TestUploadGoesOnWhenTheScreenOpens(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 12 s")
	}
	const mbps = 50
	l := startLab(t, labConfig{RTT: 200 * time.Millisecond, Mbps: mbps})
	up, err := l.startUpload()
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * time.Second)
	w := l.load(labLoadConfig{NoTransfers: true})
	since, got := time.Now(), l.dev.pushed.Load()
	time.Sleep(3 * time.Second)
	share := float64(l.dev.pushed.Load()-got) * 8 / 1e6 / mbps / time.Since(since).Seconds()
	up.Close()
	if out := w.finish(); len(out.Broken) > 0 {
		t.Errorf("%+v", out)
	}
	t.Logf("%.2f of the link used", share)
	if share < 0.8 {
		timed(t, "want 0.8")
	}
}
