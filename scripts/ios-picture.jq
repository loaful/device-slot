# Sums up the runs of scripts/record-ios-picture.sh. Every number is a median
# over runs, whose raw values stay in .runs.
def median: sort | if length == 0 then null elif length % 2 == 1 then .[length / 2 | floor] else (.[length / 2 - 1] + .[length / 2]) / 2 end;
def round1: if . == null then null else . * 10 | round / 10 end;
def cap: {lan: 30, p2p: 20, relay: 8, slow: 8};
# What holds a path back: the first stage that loses a tenth of the pictures,
# or the rate asked of WebDriverAgent when it delivers that.
def limit($path): cap[$path] as $cap
	| if .wda_fps >= 0.9 * $cap and .arrived_fps >= 0.9 * .wda_fps and .drawn_fps >= 0.9 * .arrived_fps then "the cap of \($cap) a second"
	  elif .arrived_fps < 0.9 * .wda_fps then "the link"
	  elif .drawn_fps < 0.9 * .arrived_fps then "the page"
	  else "the screenshots of the device" end;
def sum($path): map(select(.path == $path)) | {
	path: $path, runs: length, rtt_ms: .[0].rtt_ms, link_bytes_per_s: .[0].link_bytes_per_s,
	wda_fps: map(.wda_fps) | median | round1, arrived_fps: map(.arrived_fps) | median | round1, drawn_fps: map(.drawn_fps) | median | round1,
	wda_kib: map(.wda_kib) | median | round1, link_kb_per_s: map(.link_kb_per_s) | median | round1,
	messages_per_s: map(.messages_per_s) | median | round1, gap_p95_ms: map(.gap_p95_ms) | median,
	tap_ms: map(.tap_ms[]) | median, taps: map(.tap_ms | length) | add, tap_misses: map(.tap_misses) | add,
	page_size: .[0].page_size};
def group($label): map(select(.label == $label)) as $r | ["lan", "p2p", "relay", "slow"] | map(. as $p | $r | sum($p));
def at($path): map(select(.path == $path))[0];

map(select(.label == "device")) as $device
| (if $before == "" then "after" else "before" end) as $old
| group($old) as $b | group("after") as $a
| {recorded_at: $at, runtime: $runtime, device_type: "iPhone 17 simulator", commit: $after}
+ (if $before == "" then {} else {before_commit: $before} end)
+ {device: ($device | map(del(.label) | .fps |= round1 | .kib |= round1)),
	today: ($b | map(.path as $p | . + {limited_by: limit($p)}))}
+ (if $before == "" then {} else {
	after: $a,
	lan: ($a | at("lan") | {runs, rtt_ms, drawn_fps_median: .drawn_fps, wda_fps_median: .wda_fps, before_fps_median: ($b | at("lan").drawn_fps)}),
	relay: ($a | at("relay") | {runs, rtt_ms, link_bytes_per_s, drawn_fps_median: .drawn_fps, before_fps_median: ($b | at("relay").drawn_fps), messages_per_s, before_messages_per_s: ($b | at("relay").messages_per_s)}),
	slow_link: ($a | at("slow") | {runs, rtt_ms, link_bytes_per_s, drawn_fps_median: .drawn_fps, before_fps_median: ($b | at("slow").drawn_fps), tap_ms_median: .tap_ms, before_tap_ms_median: ($b | at("slow").tap_ms), messages_per_s}),
} end)
+ {not_shown: ["iphone"], runs: map(select(.label != "device"))}
