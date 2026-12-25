#!/usr/bin/env bash
# Records the picture over a relay that stands still at times, with a host queue
# of 16 frames (before) and with one of 800 ms (after), on simulated leases, as key "relay_picture" of docs/evidence/perf-five.json, and
# then checks it. It takes about 15 minutes: one process of 75 s for each
# side, in turns, five times over, because the machine is rarely quiet for long.
#
# "before" is the base commit in a git worktree of its own, with the test of this
# commit. The cause is shown there too: one limit at a time is raised in the
# base, and only the one that is the cause stops the encoder restarts. The queue
# is raised to 96 frames for that, twice the longest standstill. At 48 frames,
# what "after" holds, it is only as long as that standstill, and the base still
# falls now and then: that row is recorded beside the others and proves nothing.
set -euo pipefail
cd "$(dirname "$0")/.."

base=4b666399c9db3d6a60510664013140e80c94aea7
runs=${RUNS:-5}
out=docs/evidence/perf-five.json
test=internal/cli/relay_picture_test.go

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }
[ "$runs" -ge 5 ] || { echo "a row needs 5 runs" >&2; exit 2; }

dir=$(mktemp -d)
trap 'git worktree remove --force "$dir/base" 2>/dev/null || true; rm -rf "$dir"' EXIT
git worktree add --quiet --detach "$dir/base" "$base"
cp "$test" "$dir/base/$test"

# build NAME: the base's test program with one limit raised, and nothing else.
# A pattern that no longer fits must not pass for an experiment.
build() {
	local name=$1 file=$2 from=$3 to=$4
	[ "$(grep -cF -- "$from" "$dir/base/$file")" = 1 ] || { echo "$name: \"$from\" is not in $file once" >&2; exit 1; }
	FROM=$from TO=$to perl -pi -e 's/\Q$ENV{FROM}\E/$ENV{TO}/' "$dir/base/$file"
	(cd "$dir/base" && go test -c -o "$dir/$name.test" ./internal/cli)
	git -C "$dir/base" checkout --quiet -- "$file"
}
go test -c -o "$dir/after.test" ./internal/cli
(cd "$dir/base" && go test -c -o "$dir/before.test" ./internal/cli)
build host_queue_96_frames internal/screen/flow.go 'HostQueueFrames = 16' 'HostQueueFrames = 96'
build host_queue_48_frames internal/screen/flow.go 'HostQueueFrames = 16' 'HostQueueFrames = 48'
build credit_window_60_frames internal/screen/flow.go 'float64(targetFPS))) + 2' 'float64(targetFPS))) + 18'
build quic_window_256_kib internal/route/route.go 'Picture: 192 << 10' 'Picture: 256 << 10'
build no_ack_linger internal/route/selector.go 'ackLinger = 75 * time.Millisecond' 'ackLinger = 0'

# measure NAME RUN ROWS runs the program where its own package is, as go test does.
measure() {
	local tree=$PWD
	[ "$1" = after ] || tree=$dir/base
	mkdir -p "$dir/$1.$2"
	(cd "$tree/internal/cli" && DEVICE_SLOT_EVIDENCE_DIR="$dir/$1.$2" DEVICE_SLOT_EVIDENCE_RUN=$2 \
		"$dir/$1.test" -test.run "^TestRelayPicture\$/^all\$/$3" -test.parallel 8 -test.timeout 5m) >"$dir/$1.$2/log" 2>&1 ||
		{ echo "$1, run $2:" >&2; tail -20 "$dir/$1.$2/log" >&2; exit 1; }
}
for run in $(seq "$runs"); do
	order="before after"
	[ $((run % 2)) = 1 ] || order="after before"
	for side in $order; do
		echo "run $run of $runs: $side"
		measure "$side" "$run" '^(slow|jitter|messages|default)$'
	done
done
echo "one limit at a time"
limits=(host_queue_96_frames host_queue_48_frames credit_window_60_frames quic_window_256_kib no_ack_linger)
for run in $(seq "$runs"); do
	pids=()
	for limit in "${limits[@]}"; do
		measure "$limit" "$run" '^jitter$' &
		pids+=($!)
	done
	for pid in "${pids[@]}"; do wait "$pid"; done
done

all() { jq -s . "$dir/$1".*/relay-picture.json; }
for limit in "${limits[@]}"; do all "$limit" | jq --arg k "$limit" '{($k): .}'; done | jq -s add >"$dir/limits.json"
[ -f "$out" ] || echo '{}' >"$out"
jq --arg base "$base" --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
	--slurpfile before <(all before) --slurpfile after <(all after) --slurpfile limits "$dir/limits.json" '
	def median: sort | (.[(length - 1) / 2 | floor] + .[length / 2 | floor]) / 2 * 10 | round / 10;
	def jitter: map(.jitter) | {
		fps: map(.fps[0]), fps_median: map(.fps_median) | median,
		encoder_restarts: map(.encoder_restarts) | add, tier_falls: map(.tier_falls) | add, overflows: map(.overflows) | add,
		picture_age_ms_median: map(.picture_age_ms_median) | median, tap_ack_ms_median: map(.tap_ack_ms_median) | median,
		stood_ms: map(.stood_ms)};
	def slow: map(.slow_link) | {
		fps_median: map(.fps_median) | median, encoder_restarts: map(.encoder_restarts) | add,
		tap_ack_ms_median: map(.tap_ack_ms_median) | median, picture_age_ms_median: map(.picture_age_ms_median) | median};
	def moving: map(.messages.moving_per_s) | median;
	def still: map(.messages.still_per_s_each[0]) | add / length * 10 | round / 10;
	$before[0] as $b | $after[0] as $a | ($limits[0] | map_values(jitter + {runs: length})) as $l |
	.relay_picture = {
		cause_verified: ($l.host_queue_96_frames.encoder_restarts == 0 and all($l | del(.host_queue_96_frames, .host_queue_48_frames)[]; .encoder_restarts > 0) and ($b | jitter).encoder_restarts > 0),
		cause: "In the base the host queue holds 16 frames, 266 ms at 60 pictures a second. While the relay stands still the queue overflows and the picture is dropped, and the base takes three overflows within 10 s for a relay that is too slow: the lease falls to the slow tier (20 pictures a second) for good, with an encoder restart. Raising the queue alone in the base to 96 frames, 1.6 s, ends that; raising the credit window, raising the QUIC window or sending acknowledgements at once does not. A queue of 48 frames, 800 ms, is as long as the longest standstill here: alone in the base it prevents most falls and not all. The version after therefore holds 48 frames and has another rule, without the 10 s: a relay is too slow when it falls 800 ms behind the picture, or when the queue overflows three times in turn, with credit from the viewer between them and no frame that left within 100 ms.",
		cause_counters: $l,
		jitter_400ms: {runs: ($a | length), before: ($b | jitter), after: ($a | jitter)},
		default_relay: ($a | map(.relay_default) | {max_size: .[0].max_size, max_fps: .[0].max_fps, video_bit_rate: .[0].video_bit_rate,
			fps: map(.swipe_fps_median) | median, moving_per_s: map(.moving_per_s) | median}),
		messages: {runs: ($a | length), moving_per_s: ($a | moving), before_moving_per_s: ($b | moving), still_per_s: ($a | still), before_still_per_s: ($b | still),
			still_per_s_each: ($a | map(.messages.still_per_s_each[0])), before_still_per_s_each: ($b | map(.messages.still_per_s_each[0]))},
		slow_link: {runs: ($a | length), relay_bytes_per_s: $a[0].slow_link.relay_bytes_per_s, before: ($b | slow), after: ($a | slow)},
		commits: {before: $base, after: $commit},
		recorded_at: $at,
		definitions: {
			setup: "Whole leases over a simulated broker with a round trip of 400 ms, asked for 60 pictures a second and 2 Mbit/s; the phone is simulated and everything on its screen moves. default_relay asks for nothing.",
			jitter_400ms: "Once every 2 s the relay stands still for 0.2 to 0.8 s, both ways and for both sides; what waits goes on afterwards. The first 4 s are not counted, the next 20 s are. Run n has the same stalls before and after.",
			fps: "pictures that reached the viewer per second; the medians are over the runs",
			encoder_restarts: "over all runs of the row, like tier_falls and overflows",
			tier_falls: "leases that ended at the slow tier",
			overflows: "keyframes after the first, that of a restarted encoder included: each time the picture before it was dropped",
			picture_age_ms_median: "from the phone to the viewer", tap_ack_ms_median: "from a tap to its answer",
			stood_ms: "how long something else kept a run from running at all",
			messages: "messages at the broker per second, of both sides together, with a finger that drags all the time and with a still screen. Each still run is counted for a minute, and still_per_s is what all runs together sent",
			cause_counters: "the jitter row of the base with this one limit raised, and the same stalls. host_queue_48_frames is there for comparison and is no part of cause_verified"}
	}' "$out" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"

missed=$(jq -r '.relay_picture as $r | {
	"the cause is shown": $r.cause_verified,
	"30 pictures a second at the median": ($r.jitter_400ms.after.fps_median >= 30),
	"no encoder restart and no fall": ($r.jitter_400ms.after | .encoder_restarts == 0 and .tier_falls == 0),
	"the default is 1024 px, 20 fps, 1 Mbit/s": ($r.default_relay | [.max_size, .max_fps, .video_bit_rate] == [1024, 20, 1000000]),
	"200 messages a second at most": ($r.messages.moving_per_s <= 200),
	"a still picture costs no more": ($r.messages | .still_per_s <= .before_still_per_s),
	"a slow link restarts the encoder once at most": ($r.slow_link.after.encoder_restarts <= 1),
	"a slow link answers a tap as fast": ($r.slow_link | .after.tap_ack_ms_median <= 1.05 * .before.tap_ack_ms_median)
} | to_entries | .[] | select(.value | not) | "missed: " + .key' "$out")
[ -z "$missed" ] || { echo "$missed" >&2; exit 1; }
echo "every check holds"
