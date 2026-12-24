#!/usr/bin/env bash
# Runs the picture under the relay's ceilings, and what a lease costs without
# asking for them, on simulated leases (about two minutes) and writes what it
# measured to docs/evidence/relay-picture.json.
# With `before` it records today's figures, which later runs are compared with.
# What was measured on a phone and through the deployed broker stays as it is.
set -euo pipefail
cd "$(dirname "$0")/.."

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }

out=docs/evidence/relay-picture.json
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
export DEVICE_SLOT_EVIDENCE_DIR=$dir

go test -count=1 -timeout 10m -parallel 8 -run '^TestRelayPicture$' ./internal/cli

[ -f "$out" ] || echo '{}' >"$out"
# The free plan takes 100,000 requests a day, and 20 messages are one request.
jq --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --arg mode "${1:-after}" --slurpfile new "$dir/relay-picture.json" '
	def hours: 100000 * 20 / 3600 / . * 10 | round / 10;
	$new[0] as $n | if $mode == "before" then
		.lab_before = {recorded_at: $at, commit: $commit} + $n
	else
		.lab = {recorded_at: $at, commit: $commit}
		| .relay_simulated = $n.relay | .turn = $n.turn
		| .slow_link = $n.slow_link + {before_fps_median: .lab_before.slow_link.fps_median, before_tap_ack_ms_median: .lab_before.slow_link.tap_ack_ms_median, before_picture_age_ms_median: .lab_before.slow_link.picture_age_ms_median}
		| .slower_link = $n.slower_link + {before_fps_median: .lab_before.slower_link.fps_median, before_tap_ack_ms_median: .lab_before.slower_link.tap_ack_ms_median, before_picture_age_ms_median: .lab_before.slower_link.picture_age_ms_median}
		| .relay_default = $n.relay_default + {free_plan_hours_per_day: ($n.relay_default.moving_per_s | hours)}
		| .messages = $n.messages + {before_moving_per_s: .lab_before.messages.moving_per_s, before_still_per_s: .lab_before.messages.still_per_s,
			free_plan_hours_per_day: ($n.messages.moving_per_s | hours), before_free_plan_hours_per_day: (.lab_before.messages.moving_per_s | hours)}
	end' "$out" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
