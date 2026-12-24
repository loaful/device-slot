#!/usr/bin/env bash
# Measures how many pictures a second a borrowed iPhone shows and writes
# docs/evidence/ios-picture.json: a real simulator with WebDriverAgent in a
# throwaway device set, whole leases over a simulated network, and the screen
# page in Chromium (internal/cli TestIOSPicture).
#
#   scripts/record-ios-picture.sh [<before commit>]
#
# With a commit it measures that one and the working tree in turns, so that both
# meet the same Mac; the commit must have TestIOSPicture. Without one it records
# what the working tree does today. ROUNDS (default 5) is how often each path is
# measured. A loaded Mac cannot take screenshots in time: it waits until the CPU
# is MIN_IDLE percent idle (default 60). The load average does not say that, for
# a simulator's own 200 processes raise it. Needs Xcode with an iOS runtime, `npm ci` and
# Chromium in tests/screen-browser, and ports 8100 and 9100.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
before=${1:-}
rounds=${ROUNDS:-5}
minidle=${MIN_IDLE:-60}

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party tests)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }
after=$(git rev-parse HEAD)

dir=$(mktemp -d /tmp/ds-picture-XXXXXX)
set_dir=$dir/set
udid=
cleanup() {
	if [ -n "$udid" ]; then
		xcrun simctl --set "$set_dir" shutdown "$udid" >/dev/null 2>&1 || true
		xcrun simctl --set "$set_dir" delete "$udid" >/dev/null 2>&1 || true
	fi
	if [ -d "$dir/before" ]; then git worktree remove --force "$dir/before" || true; fi
	rm -rf "$dir"
}
trap cleanup EXIT

go test -c -o "$dir/after.test" ./internal/cli
labels=(after)
if [ -n "$before" ]; then
	before=$(git rev-parse --verify "$before^{commit}")
	git worktree add --quiet --detach "$dir/before" "$before"
	(cd "$dir/before" && go test -c -o "$dir/before.test" ./internal/cli)
	labels=(before after)
fi

app=$dir/Scene.app
mkdir -p "$app" "$set_dir" "$dir/state"
xcrun --sdk iphonesimulator swiftc -O -parse-as-library -target arm64-apple-ios17.0-simulator \
	-sdk "$(xcrun --sdk iphonesimulator --show-sdk-path)" tests/ios-picture/Scene.swift -o "$app/Scene"
cp tests/ios-picture/Info.plist "$app/"
codesign -s - "$app"
quiet() {
	until [ "$(top -l 2 -s 3 -n 0 | awk '/CPU usage/ {idle = int($7)} END {print idle + 0}')" -ge "$minidle" ]; do sleep 5; done
}
quiet # a booted simulator takes memory that a busy Mac needs
runtime=$(xcrun simctl list runtimes -j | jq -r '[.runtimes[] | select(.isAvailable and .platform == "iOS")] | last | .identifier')
udid=$(xcrun simctl --set "$set_dir" create scene "iPhone 17" "$runtime")
xcrun simctl --set "$set_dir" bootstatus "$udid" -b >/dev/null
xcrun simctl --set "$set_dir" install "$udid" "$app"

measure() { # label paths settings
	quiet
	job=$(jq -nc --arg set "$set_dir" --arg udid "$udid" --arg state "$dir/state" --arg out "$dir/runs" \
		--arg probe "$root/tests/screen-browser/scripts/picture-probe.mjs" --arg label "$1" --argjson paths "$2" --argjson device "$3" \
		'{device_set: $set, udid: $udid, state_dir: $state, probe: $probe, out: $out, label: $label, paths: $paths, watch_ms: 8000, taps: 6, device: $device}')
	(cd "$root/internal/cli" && DEVICE_SLOT_IOS_PICTURE=$job "$dir/$1.test" -test.run '^TestIOSPicture$' -test.timeout 30m) >"$dir/log" 2>&1 ||
		{ cat "$dir/log" >&2; exit 1; }
}
# WebDriverAgent alone, at the sizes of the relay and of a direct way, each as
# capped before and as fast as it goes.
measure after '[]' '[
	{"mjpegServerFramerate": 8, "mjpegServerScreenshotQuality": 30, "mjpegScalingFactor": 33},
	{"mjpegServerFramerate": 60, "mjpegServerScreenshotQuality": 30, "mjpegScalingFactor": 33},
	{"mjpegServerFramerate": 30, "mjpegServerScreenshotQuality": 60, "mjpegScalingFactor": 50},
	{"mjpegServerFramerate": 60, "mjpegServerScreenshotQuality": 60, "mjpegScalingFactor": 50}]'
for ((i = 0; i < rounds; i++)); do
	for label in "${labels[@]}"; do
		echo "round $((i + 1)) of $rounds: $label" >&2
		measure "$label" '["lan", "p2p", "relay", "slow"]' '[]'
	done
done

out=docs/evidence/ios-picture.json
jq -s --arg before "$before" --arg after "$after" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
	--arg runtime "$runtime" -f scripts/ios-picture.jq "$dir/runs" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
