package cli

import (
	"encoding/binary"
	"fmt"
	"io"
	"testing"
	"time"
)

// An upload at full speed shares the direct way with the inputs. It must fill
// the link and still keep them short of a long queue, however long it lasts.
func TestInputBesideAnUploadOnDirect(t *testing.T) {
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
