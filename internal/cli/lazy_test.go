package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
)

// lazyRuns is what became of what a lease did not begin with. The times are of
// the first picture and of the first byte of a file at the phone.
type lazyRuns struct {
	mu sync.Mutex

	What         string    `json:"what"`
	ScreenRuns   int       `json:"screen_runs"`
	ScreenFailed int       `json:"screen_failed"`
	ScreenMS     float64   `json:"screen_first_picture_ms_median"`
	BulkRuns     int       `json:"bulk_runs"`
	BulkFailed   int       `json:"bulk_failed"`
	BulkMS       float64   `json:"bulk_first_byte_ms_median"`
	Screens      []float64 `json:"screen_first_picture_ms"`
	Bulks        []float64 `json:"bulk_first_byte_ms"`
}

// A lease over the relay begins with one socket on each side and runs commands
// on it. Whoever then opens the screen, or pushes a file, gets that on the same
// lease, with one more socket on each side. With DEVICE_SLOT_EVIDENCE_DIR it
// runs ten of each and writes the result there.
func TestLazyConnections(t *testing.T) {
	dir, runs := os.Getenv("DEVICE_SLOT_EVIDENCE_DIR"), 2
	if dir != "" {
		runs = 10
	}
	got := &lazyRuns{What: "a held lease on a relay of 400 ms opens its screen, or pushes a file, after a command"}
	lease := func(t *testing.T, failed *int, all *int, ms *[]float64, use func(l *lab) (took time.Duration)) {
		t.Parallel()
		defer func() {
			got.mu.Lock()
			defer got.mu.Unlock()
			if *all++; t.Failed() {
				*failed++
			}
		}()
		l := startLab(t, labConfig{Transport: lend.TransportRelay})
		if err := l.command(64); err != nil {
			t.Fatal(err)
		}
		if n := l.dials(); n != 2 {
			t.Errorf("%d room sockets for a command, want one on each side", n)
		}
		took := use(l)
		if n := l.dials(); n != 4 {
			t.Errorf("%d room sockets, want two on each side", n)
		}
		got.mu.Lock()
		*ms = append(*ms, float64(took.Milliseconds()))
		got.mu.Unlock()
		if err := l.command(64); err != nil {
			t.Error(err)
		}
		if n := l.count("suspect", "", 0); n != 0 {
			t.Errorf("a socket was suspected %d times\n%s", n, l.trace(0))
		}
	}
	t.Run("all", func(t *testing.T) {
		for run := range runs {
			t.Run(fmt.Sprintf("screen/%d", run), func(t *testing.T) {
				lease(t, &got.ScreenFailed, &got.ScreenRuns, &got.Screens, func(l *lab) time.Duration {
					start := time.Now()
					v := l.watch()
					took := time.Since(start)
					time.Sleep(time.Second)
					_ = v.conn.Close()
					<-v.done
					return took
				})
			})
			t.Run(fmt.Sprintf("bulk/%d", run), func(t *testing.T) {
				lease(t, &got.BulkFailed, &got.BulkRuns, &got.Bulks, func(l *lab) time.Duration {
					start := time.Now()
					up, err := l.startUpload()
					if err != nil {
						l.t.Fatal(err)
					}
					defer up.Close()
					for l.dev.pushed.Load() == 0 {
						if time.Since(start) > 15*time.Second {
							l.t.Fatal("no byte of the file within 15 s")
						}
						time.Sleep(time.Millisecond)
					}
					took := time.Since(start)
					time.Sleep(2 * time.Second) // it moves to its own socket meanwhile
					if n := l.dev.pushed.Load(); n < 1<<20 {
						l.t.Errorf("%d bytes in two seconds, want a megabyte", n)
					}
					return took
				})
			})
		}
	})
	got.ScreenMS, got.BulkMS = median(got.Screens), median(got.Bulks)
	b, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", b)
	if dir != "" && !raceDetector {
		if err := os.WriteFile(filepath.Join(dir, "lazy.json"), append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
