package cli

// Spec §14 wire meter: the messages the broker actually relays per channel
// on a 20 fps relay lease, measured over the streaming window and projected
// onto a 2 h relay grant. The projection is arithmetic on the measured
// rate; the caps are the deployed broker's per-channel defaults
// (deploy/cf-broker/src/config.ts dataLimitsFrom: 200,000 frames, 1 GiB)
// and the per-lease ScreenBudget (internal/tunnel/screen_lane.go: 200,000
// frames, 1 GiB).

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

const (
	hxGrant          = 2 * time.Hour
	hxChannelCap     = 200_000 // cf-broker DATA_MAX_FRAMES default, both peers summed
	hxChannelByteCap = 1 << 30
	// hxLivenessFPS is the symmetric 1 s ctl liveness: a challenge and its
	// ack from each side (spec §14: 4 frames/s).
	hxLivenessFPS = 4
)

func hxWireScenario(row string, seed int64) hxScenario {
	sc := hxScenario{
		Name:          row,
		Broker:        hxProfileRelay,
		UDP:           hxProfileRelay,
		Transport:     lend.TransportRelay,
		Rights:        lend.RightsInteract,
		Seed:          seed,
		FrameInterval: time.Second / 20,
		Window:        30 * time.Second,
	}
	switch row {
	case "W1view": // watch only: video, credits, liveness
		sc.Rights = lend.RightsView
	case "W1tap": // a tap every second
		sc.TapEvery = time.Second
	case "W1drag": // a continuous 30 Hz drag (spec §14: agy-10's heavy-input case)
		sc.DragHz = 30
	default:
		panic("unknown row " + row)
	}
	if d, err := time.ParseDuration(os.Getenv("DEVICE_SLOT_HARNESS_WINDOW")); err == nil && d > 0 {
		sc.Window = d
	}
	return sc
}

// hxWireRates sums the window's counts per channel class (both
// directions): messages per second and bytes per second.
func hxWireRates(r hxResult) (msgs, bytes map[string]float64) {
	msgs, bytes = map[string]float64{}, map[string]float64{}
	sec := r.WireWindowDur.Seconds()
	if sec <= 0 {
		return msgs, bytes
	}
	for k, v := range r.WireWindow {
		ch, _, _ := strings.Cut(k, "|")
		cl := hxWireClass(ch)
		msgs[cl] += float64(v.Msgs) / sec
		bytes[cl] += float64(v.Bytes) / sec
	}
	return msgs, bytes
}

func hxWireLine(r hxResult) string {
	msgs, bytes := hxWireRates(r)
	g := hxGrant.Seconds()
	c, v, d := msgs["c"], msgs["v"], msgs["d"]
	// ScreenBudget charges video records, screen credits and input/acks:
	// v plus c without the liveness frames (an estimate; c's classes are
	// end-to-end encrypted, so they are not told apart on the wire).
	sb := v + max(c-hxLivenessFPS, 0)
	other := []string{}
	for cl, m := range msgs {
		if cl != "c" && cl != "v" && cl != "d" && m > 0 {
			other = append(other, fmt.Sprintf("%s %.2f", cl, m))
		}
	}
	sort.Strings(other)
	return fmt.Sprintf("| %s | %s | %.1f | %d | %.2f | %.2f | %.2f | %s | %.0f (%.0f%%) | %.0f (%.0f%%) | %.1f | %.0f (%.0f%%) | %s |",
		r.Scenario, orDash(r.Path), r.WireWindowDur.Seconds(), r.Moves,
		c, v, d, orDash(strings.Join(other, ", ")),
		c*g, 100*c*g/hxChannelCap, v*g, 100*v*g/hxChannelCap,
		bytes["v"]*g/(1<<20), sb*g, 100*sb*g/float64(tunnel.DefaultRelayScreenMaxFrames),
		hxWireCapMinutes(c))
}

// hxWireCapMinutes is how long a channel at msgs/s lasts before the
// 200,000-frame channel cap ("2 h" when it outlasts the grant).
func hxWireCapMinutes(perSec float64) string {
	if perSec <= 0 || perSec*hxGrant.Seconds() <= hxChannelCap {
		return "2 h (grant)"
	}
	return fmt.Sprintf("%.0f min", hxChannelCap/perSec/60)
}

const hxWireHeader = "| row | path | window_s | moves | c msgs/s | v msgs/s | d msgs/s | other msgs/s | c per 2 h (% cap) | v per 2 h (% cap) | v MiB per 2 h | ScreenBudget per 2 h (% of 200k) | c lasts |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|"

// TestHarnessWireMeterRows measures the relay wire per channel (spec §14).
func TestHarnessWireMeterRows(t *testing.T) {
	hxReport(t, "\n### Wire meter rows, relay 20 fps ("+time.Now().UTC().Format(time.RFC3339)+")\n\n"+hxWireHeader)
	for _, row := range []string{"W1view", "W1tap", "W1drag"} {
		t.Run(row, func(t *testing.T) {
			for i := 0; i < hxRuns(1, 3); i++ {
				r := runHX(t, hxWireScenario(row, hxSeed(i)))
				hxReport(t, hxWireLine(r))
				if !r.Committed || r.Path != string(tunnel.PathRelay) {
					t.Errorf("%s: committed %t on %q, want relay", row, r.Committed, r.Path)
				}
			}
		})
	}
}
