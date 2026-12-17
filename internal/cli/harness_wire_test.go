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
	other := []string{}
	for cl, m := range msgs {
		if cl != "c" && cl != "v" && cl != "d" && m > 0 {
			other = append(other, fmt.Sprintf("%s %.2f", cl, m))
		}
	}
	sort.Strings(other)
	proj := func(cl string) string {
		return fmt.Sprintf("%.0f (%.0f%%) / %.0f MiB (%.0f%%)", msgs[cl]*g, 100*msgs[cl]*g/hxChannelCap,
			bytes[cl]*g/(1<<20), 100*bytes[cl]*g/hxChannelByteCap)
	}
	return fmt.Sprintf("| %s | %s | %.1f | %d / %d | %.2f (%s) | %.2f | %.2f | %s | %s | %s | %s | %s | %s | %s |",
		r.Scenario, orDash(r.Path), r.WireWindowDur.Seconds(), r.TapsSent, r.Moves,
		msgs["c"], hxWireDirs(r, "c"), msgs["v"], msgs["d"], orDash(strings.Join(other, ", ")),
		proj("c"), proj("d"), proj("v"),
		hxWireLasts(msgs["c"], hxChannelCap, bytes["c"], hxChannelByteCap)+" / "+hxWireLasts(msgs["v"], hxChannelCap, bytes["v"], hxChannelByteCap),
		hxScreenBudgetBound(r), r.Channels)
}

// hxScreenBudgetBound projects the lease's ScreenBudget use onto a 2 h
// grant from the Owner's close_report screen counters. Those count the Host
// ScreenLane's authenticated frames and payload bytes; the budget also
// charges the relay handshake, the record framing and AEAD overhead, and
// keeps a 2-frame / 4 KiB reserve, so the projection is a lower bound on
// the charge and the lifetime an upper bound ("n/a" without the counters).
func hxScreenBudgetBound(r hxResult) string {
	d := r.OwnerScreen.Dur.Seconds()
	if d <= 0 || r.OwnerScreen.Frames == 0 {
		return "n/a (no Owner close_report screen counters)"
	}
	g := hxGrant.Seconds()
	maxF, maxB := float64(tunnel.DefaultRelayScreenMaxFrames), float64(tunnel.DefaultRelayScreenMaxBytes)
	// The fixed charges a single screen open adds over the grant.
	fixF := float64(tunnel.MinRelayHandshakeFrames + 2)
	fixB := float64(tunnel.MinRelayHandshakeBytes + 4096)
	f := float64(r.OwnerScreen.Frames)/d*g + fixF
	b := float64(r.OwnerScreen.Bytes)/d*g + fixB
	return fmt.Sprintf(">= %.0f (%.0f%%) / >= %.0f MiB (%.0f%%); lasts <= %s",
		f, 100*f/maxF, b/(1<<20), 100*b/maxB, hxWireLasts(f/g, maxF, b/g, maxB))
}

// hxChannelProblems gates a run's broker channel lifecycle on spec §14:
// at most maxPaired paired splices per lease (3 steady relay, 6 during a
// make-before-break overlap), at most maxPending reserved-but-unpaired
// sockets (3 in a recovery, 6 nested), none pending past the 20 s
// rendezvous bound, and no 429/1013 refusals (the harness broker's limits
// are far above one lease, so a refusal is a leak). A 1008 is the ladder
// telling a refusal from a closed pairing and is reported, not gated.
func hxChannelProblems(row string, l hxChannelLife, maxPending, maxPaired int) []string {
	var out []string
	if l.PairedPeak > maxPaired {
		out = append(out, fmt.Sprintf("%s: %d paired broker channels at once, want <= %d", row, l.PairedPeak, maxPaired))
	}
	if l.PendingPeak > maxPending {
		out = append(out, fmt.Sprintf("%s: %d pending broker channels at once, want <= %d", row, l.PendingPeak, maxPending))
	}
	if l.PendingMax > 20*time.Second+time.Second {
		out = append(out, fmt.Sprintf("%s: a broker channel pending %s, want <= 20 s", row, hxMS(l.PendingMax)))
	}
	if l.R429+l.R1013 > 0 {
		out = append(out, fmt.Sprintf("%s: broker refused %d (429) / %d (1013) channels", row, l.R429, l.R1013))
	}
	return out
}

// hxWireLasts is how long a budget of capFrames and capBytes lasts at
// perSec frames and bytesPerSec, whichever runs out first ("2 h (grant)"
// when both outlast the grant).
func hxWireLasts(perSec, capFrames, bytesPerSec, capBytes float64) string {
	g := hxGrant.Seconds()
	until := g
	if perSec > 0 {
		until = min(until, capFrames/perSec)
	}
	if bytesPerSec > 0 {
		until = min(until, capBytes/bytesPerSec)
	}
	if until >= g {
		return "2 h (grant)"
	}
	return fmt.Sprintf("%.0f min", until/60)
}

// hxWireChannels counts the distinct relay channel IDs of class cl that
// carried messages in the window.
func hxWireChannels(r hxResult, cl string) int {
	ids := map[string]bool{}
	for k, v := range r.WireWindow {
		ch, _, _ := strings.Cut(k, "|")
		if hxWireClass(ch) == cl && v.Msgs > 0 {
			ids[ch] = true
		}
	}
	return len(ids)
}

// hxWireProblems gates a wire meter row against spec §14's structure:
// the full window was observed under the row's offered load (taps every
// second, a 30 Hz drag) with video at the frame rate; a steady relay lease
// uses one c, at most one d and one v channel and nothing else; and c
// carries at most liveness, the credit cadence, screen_tx and the row's
// input with its acks (a tap is DOWN+UP and an ack each; a drag is <= 20 Hz
// MOVEs plus <= one cumulative ack per credit tick), within 10%.
func hxWireProblems(row string, r hxResult, window time.Duration) []string {
	var out []string
	errf := func(f string, a ...any) { out = append(out, fmt.Sprintf(row+": "+f, a...)) }
	if r.WireWindowDur < window*9/10 {
		errf("wire window %s of %s observed", hxMS(r.WireWindowDur), hxMS(window))
		return out
	}
	if r.OwnerScreen.Dur <= 0 || r.OwnerScreen.Frames == 0 {
		errf("no Owner close_report screen counters: the ScreenBudget projection has no input")
	}
	msgs, _ := hxWireRates(r)
	if v := msgs["v"]; v < 20*0.95 || v > 20*1.05 {
		errf("v %.2f msgs/s, want the 20 fps stream", v)
	}
	sec := r.WireWindowDur.Seconds()
	switch row {
	case "W1tap":
		if float64(r.TapsSent) < 0.9*sec {
			errf("%d taps sent in %.0f s, want one per second", r.TapsSent, sec)
		}
	case "W1drag":
		if float64(r.Moves) < 0.8*30*sec {
			errf("%d moves sent in %.0f s, want a 30 Hz drag", r.Moves, sec)
		}
	}
	for cl, m := range msgs {
		if cl != "c" && cl != "d" && cl != "v" && m > 0 {
			errf("channel class %s carried %.2f msgs/s on a steady relay lease (want only c, d, v)", cl, m)
		}
	}
	for cl, want := range map[string][2]int{"c": {1, 1}, "d": {0, 1}, "v": {1, 1}} {
		if n := hxWireChannels(r, cl); n < want[0] || n > want[1] {
			errf("%d distinct %s channels in the window, want %d..%d", n, cl, want[0], want[1])
		}
	}
	input := map[string]float64{"W1view": 0, "W1tap": 4, "W1drag": 20 + hxCreditFPS}[row]
	if want := (hxLivenessFPS + hxCreditFPS + hxScreenTxFPS + input) * 1.1; msgs["c"] > want {
		errf("c %.2f msgs/s over the spec §14 structure (%.2f)", msgs["c"], want)
	}
	return out
}

const hxWireHeader = "| row | path | window_s | taps / moves sent | c msgs/s (per direction) | v msgs/s | d msgs/s | other msgs/s | c per 2 h: frames (% of 200k) / MiB (% of 1 GiB) | d per 2 h | v per 2 h | c / v channel lasts | ScreenBudget per 2 h (lower bound: Host screen lane counters + handshake + reserve) | broker channels: peak pending (longest) / paired; 429/1013/1008 |\n|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"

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
				for _, p := range append(hxWireProblems(row, r, hxWireScenario(row, 0).Window), hxChannelProblems(row, r.Channels, 3, 3)...) {
					t.Error(p)
				}
			}
		})
	}
}

// The ScreenBudget column is a bound, and says n/a without the Owner's
// counters rather than projecting zero use as lasting the grant.
func TestHarnessScreenBudgetBoundIsALowerBoundOrNA(t *testing.T) {
	if got := hxScreenBudgetBound(hxResult{}); !strings.HasPrefix(got, "n/a") {
		t.Fatalf("absent counters print %q, want n/a", got)
	}
	var r hxResult
	r.OwnerScreen.Frames, r.OwnerScreen.Bytes, r.OwnerScreen.Dur = 300, 300<<10, 10*time.Second
	got := hxScreenBudgetBound(r)
	// 30 frames/s over 2 h is 216,000 frames plus the handshake and the
	// reserve: over the 200k cap in about 111 min.
	if !strings.HasPrefix(got, ">= 216005 (108%)") || !strings.Contains(got, "lasts <= 111 min") {
		t.Fatalf("bound = %q", got)
	}
}

// The wire gate fails an unmeasured or short window, a lease whose screen
// never streamed, an absent offered load, a drag that is not paced and
// acked cumulatively (30 Hz MOVEs with one ack each), a fourth channel
// class, and a second channel of one class (two v1-<gen> lanes at 10 fps
// each add up to 20 fps).
func TestHarnessWireGateFailsWhatTheSpecStructureForbids(t *testing.T) {
	const win = 10 * time.Second
	mk := func(c int64, mut func(*hxResult)) hxResult {
		r := hxResult{WireWindowDur: win, TapsSent: 10, Moves: 300, WireWindow: map[string]hxWireCount{
			"c1|c2h": {Msgs: c / 2}, "c1|h2c": {Msgs: c / 2}, "v1-1|h2c": {Msgs: 200},
		}}
		r.OwnerScreen.Frames, r.OwnerScreen.Bytes, r.OwnerScreen.Dur = 250, 250<<10, win
		if mut != nil {
			mut(&r)
		}
		return r
	}
	if p := hxWireProblems("W1drag", mk(370, nil), win); len(p) != 0 {
		t.Fatalf("a paced drag (37 msgs/s on c) fails: %v", p)
	}
	if p := hxWireProblems("W1tap", mk(160, nil), win); len(p) != 0 {
		t.Fatalf("a tap row (16 msgs/s on c) fails: %v", p)
	}
	for name, tc := range map[string]struct {
		row string
		r   hxResult
	}{
		"empty window":             {"W1drag", hxResult{}},
		"short window":             {"W1view", mk(120, func(r *hxResult) { r.WireWindowDur = win / 2 })},
		"no video":                 {"W1view", mk(120, func(r *hxResult) { delete(r.WireWindow, "v1-1|h2c") })},
		"no Owner screen counters": {"W1view", mk(120, func(r *hxResult) { r.OwnerScreen = hxResult{}.OwnerScreen })},
		"no drag":                  {"W1drag", mk(120, func(r *hxResult) { r.Moves = 0 })},
		"no taps":                  {"W1tap", mk(120, func(r *hxResult) { r.TapsSent = 0 })},
		"unpaced drag":             {"W1drag", mk(720, nil)},
		"fourth class":             {"W1view", mk(120, func(r *hxResult) { r.WireWindow["gv-1-1-1|c2h"] = hxWireCount{Msgs: 5} })},
		"second v channel": {"W1view", mk(120, func(r *hxResult) {
			r.WireWindow["v1-1|h2c"] = hxWireCount{Msgs: 100}
			r.WireWindow["v1-2|h2c"] = hxWireCount{Msgs: 100}
		})},
		"second c channel": {"W1view", mk(120, func(r *hxResult) { r.WireWindow["c2|h2c"] = hxWireCount{Msgs: 1} })},
	} {
		if p := hxWireProblems(tc.row, tc.r, win); len(p) == 0 {
			t.Errorf("%s passes the wire gate", name)
		}
	}
}

// The lifetime column is whichever cap runs out first: 20 video
// records/s at 1 MiB/s stays under 200,000 frames for the grant but
// spends the 1 GiB byte cap in about 17 min.
func TestHarnessWireLastsTakesTheEarlierCap(t *testing.T) {
	if got := hxWireLasts(20, 200_000, 1<<20, 1<<30); got != "17 min" {
		t.Fatalf("20 msgs/s at 1 MiB/s lasts %q, want 17 min (the byte cap)", got)
	}
	if got := hxWireLasts(37.6, 200_000, 1024, 1<<30); got != "89 min" {
		t.Fatalf("37.6 msgs/s lasts %q, want 89 min (the frame cap)", got)
	}
	if got := hxWireLasts(10, 200_000, 1024, 1<<30); got != "2 h (grant)" {
		t.Fatalf("10 msgs/s lasts %q, want the grant", got)
	}
}
