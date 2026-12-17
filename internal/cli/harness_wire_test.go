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
	// hxCreditFPS is the relay credit issuer's standalone cadence (250 ms,
	// spec §12/§14: <= 4/s), and hxScreenTxFPS the Host's screen_tx notes
	// confirming sent video to the media-stall clock (<= 4 Hz, spec §9; a
	// ctl note, not charged to ScreenBudget and not in the §14 arithmetic).
	hxCreditFPS   = 4
	hxScreenTxFPS = 4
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

// hxWireDirs is class cl's messages per second per direction.
func hxWireDirs(r hxResult, cl string) string {
	sec := r.WireWindowDur.Seconds()
	if sec <= 0 {
		return "-"
	}
	per := map[string]float64{}
	for k, v := range r.WireWindow {
		ch, dir, _ := strings.Cut(k, "|")
		if hxWireClass(ch) == cl {
			per[dir] += float64(v.Msgs) / sec
		}
	}
	var parts []string
	for dir, m := range per {
		parts = append(parts, fmt.Sprintf("%s %.2f", dir, m))
	}
	sort.Strings(parts)
	return orDash(strings.Join(parts, ", "))
}

func hxWireLine(r hxResult) string {
	msgs, bytes := hxWireRates(r)
	g := hxGrant.Seconds()
	c, v, d := msgs["c"], msgs["v"], msgs["d"]
	// ScreenBudget charges video records, screen credits and input/acks:
	// v plus c without the liveness frames and the screen_tx notes (an
	// estimate; c's classes are end-to-end encrypted, so they are not told
	// apart on the wire, and screen_tx runs at its 4 Hz cap while video
	// flows at 20 fps).
	sb := v + max(c-hxLivenessFPS-hxScreenTxFPS, 0)
	other := []string{}
	for cl, m := range msgs {
		if cl != "c" && cl != "v" && cl != "d" && m > 0 {
			other = append(other, fmt.Sprintf("%s %.2f", cl, m))
		}
	}
	sort.Strings(other)
	return fmt.Sprintf("| %s | %s | %.1f | %d | %.2f (%s) | %.2f | %.2f | %s | %.0f (%.0f%%) | %.0f (%.0f%%) | %.1f | %.0f (%.0f%%) | %s | %s |",
		r.Scenario, orDash(r.Path), r.WireWindowDur.Seconds(), r.Moves,
		c, hxWireDirs(r, "c"), v, d, orDash(strings.Join(other, ", ")),
		c*g, 100*c*g/hxChannelCap, v*g, 100*v*g/hxChannelCap,
		bytes["v"]*g/(1<<20), sb*g, 100*sb*g/float64(tunnel.DefaultRelayScreenMaxFrames),
		hxWireCapMinutes(c), hxWireLasts(sb, float64(tunnel.DefaultRelayScreenMaxFrames)))
}

// hxWireCapMinutes is how long a channel at msgs/s lasts before the
// 200,000-frame channel cap ("2 h" when it outlasts the grant).
func hxWireCapMinutes(perSec float64) string { return hxWireLasts(perSec, hxChannelCap) }

// hxWireLasts is how long a budget of capFrames lasts at perSec ("2 h
// (grant)" when it outlasts the grant).
func hxWireLasts(perSec, capFrames float64) string {
	if perSec <= 0 || perSec*hxGrant.Seconds() <= capFrames {
		return "2 h (grant)"
	}
	return fmt.Sprintf("%.0f min", capFrames/perSec/60)
}

// hxWireProblems gates a wire meter row against spec §14's structure:
// steady relay uses only the c, d and v channels; video runs at the frame
// rate; and c carries at most liveness, the credit cadence, screen_tx and
// the row's input with its acks (a tap is DOWN+UP and an ack each; a drag
// is <= 20 Hz MOVEs plus <= one cumulative ack per credit tick), within 10%.
func hxWireProblems(row string, r hxResult) []string {
	var out []string
	msgs, _ := hxWireRates(r)
	for cl, m := range msgs {
		if cl != "c" && cl != "d" && cl != "v" && m > 0 {
			out = append(out, fmt.Sprintf("%s: channel class %s carried %.2f msgs/s on a steady relay lease (want only c, d, v)", row, cl, m))
		}
	}
	if v := msgs["v"]; v > 20*1.05 {
		out = append(out, fmt.Sprintf("%s: v %.2f msgs/s over 20 fps", row, v))
	}
	input := map[string]float64{"W1view": 0, "W1tap": 4, "W1drag": 20 + hxCreditFPS}[row]
	if want := (hxLivenessFPS + hxCreditFPS + hxScreenTxFPS + input) * 1.1; msgs["c"] > want {
		out = append(out, fmt.Sprintf("%s: c %.2f msgs/s over the spec §14 structure (%.2f)", row, msgs["c"], want))
	}
	return out
}

const hxWireHeader = "| row | path | window_s | moves | c msgs/s (per direction) | v msgs/s | d msgs/s | other msgs/s | c per 2 h (% cap) | v per 2 h (% cap) | v MiB per 2 h | ScreenBudget per 2 h (% of 200k) | c lasts | ScreenBudget lasts |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"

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
				for _, p := range hxWireProblems(row, r) {
					t.Error(p)
				}
			}
		})
	}
}

// The wire gate fails a drag that is not paced and acked cumulatively
// (30 Hz MOVEs with one ack each) and a steady lease that opens a fourth
// channel class.
func TestHarnessWireGateFailsAnUnpacedDragAndAStrayChannel(t *testing.T) {
	win := func(c, extra int64) hxResult {
		r := hxResult{WireWindowDur: 10 * time.Second, WireWindow: map[string]hxWireCount{
			"c1|c2h": {Msgs: c / 2}, "c1|h2c": {Msgs: c / 2}, "v1-1|h2c": {Msgs: 200},
		}}
		if extra > 0 {
			r.WireWindow["gv-1-1-1|c2h"] = hxWireCount{Msgs: extra}
		}
		return r
	}
	if p := hxWireProblems("W1drag", win(370, 0)); len(p) != 0 {
		t.Fatalf("a paced drag (37 msgs/s on c) fails: %v", p)
	}
	if p := hxWireProblems("W1drag", win(720, 0)); len(p) == 0 {
		t.Fatal("an unpaced drag (72 msgs/s on c) passes")
	}
	if p := hxWireProblems("W1view", win(120, 5)); len(p) == 0 {
		t.Fatal("a fourth channel class on a steady relay lease passes")
	}
}
