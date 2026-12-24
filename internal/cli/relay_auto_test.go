package cli

import (
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/tunnel"
)

// TestRelaySetupAuto counts the leases that begin on direct in auto mode when
// the Host's round begins later from lease to lease, so that direct is found
// before, while and after the relay opens. scripts/record-relay-setup.py runs
// it on the base and here: the times are those of the simulated network, so
// the counts compare.
func TestRelaySetupAuto(t *testing.T) {
	out := os.Getenv("DEVICE_SLOT_RELAY_AUTO")
	if out == "" {
		t.Skip("set DEVICE_SLOT_RELAY_AUTO to a file for the count")
	}
	n, _ := strconv.Atoi(os.Getenv("DEVICE_SLOT_RELAY_AUTO_RUNS"))
	type run struct {
		LateMS int64  `json:"late_ms"`
		Path   string `json:"path"`
		Setup  int64  `json:"setup_ms"`
	}
	runs := make([]run, max(n, 20))
	t.Run("leases", func(t *testing.T) {
		var one sync.Mutex // the leases begin one after another
		for i := range runs {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				late := time.Duration(i) * 2 * time.Second / time.Duration(len(runs))
				one.Lock()
				time.Sleep(150 * time.Millisecond)
				one.Unlock()
				l := startLab(t, labConfig{RTT: 40 * time.Millisecond, HostRound: func() { time.Sleep(late) }})
				runs[i] = run{late.Milliseconds(), l.hold.Path, (labNow() - l.clicked).Milliseconds()}
				if p := tunnel.PathKind(l.hold.Path); !p.Valid() {
					t.Errorf("path %q", l.hold.Path)
				}
			})
		}
	})
	b, err := json.Marshal(runs)
	if err == nil {
		err = os.WriteFile(out, b, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}
