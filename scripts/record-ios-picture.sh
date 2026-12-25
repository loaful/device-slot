#!/usr/bin/env bash
# Measures the picture of a borrowed iPhone and writes `sim_video`,
# `host_videotoolbox` and `input_and_cli` of docs/evidence/ios-h264.json: a real
# simulator in a throwaway device set, what `lend setup --ios` brings, whole
# leases over a simulated network, and the screen page in Chromium (internal/cli
# TestIOSPicture, internal/ioshost TestVideoHelperLatency).
#
#   scripts/record-ios-picture.sh
#
# sim_video is the picture of idb's sim-video. host_videotoolbox is that of the
# video helper, which works on WebDriverAgent's screenshots: on a simulator, by
# taking sim-video away, because no iPhone takes part. mjpeg is the one without
# either. ROUNDS (default 5) is how often each is measured, in turns, so that all
# meet the same Mac. A loaded Mac encodes late: it waits until the CPU is MIN_IDLE
# percent idle (default 60). The load average does not say that, for a simulator's
# own 200 processes raise it. Needs Xcode with an iOS runtime, `npm ci` and
# Chromium in tests/screen-browser, ffmpeg, and ports 8100 and 9100; setup
# downloads the two pinned archives. About 15 minutes.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
rounds=${ROUNDS:-5}
minidle=${MIN_IDLE:-60}

[ -z "$(git status --porcelain -- . ':!docs')" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }
command -v ffmpeg >/dev/null && command -v ffprobe >/dev/null || { echo "needs ffmpeg" >&2; exit 2; }
if command -v sim-video >/dev/null; then echo "a sim-video on PATH would stand in for the one taken away" >&2; exit 2; fi

dir=$(mktemp -d /tmp/ds-sim-XXXXXX)
set_dir=$dir/set
udid=
cleanup() {
	if [ -n "$udid" ]; then
		xcrun simctl --set "$set_dir" shutdown "$udid" >/dev/null 2>&1 || true
		xcrun simctl --set "$set_dir" delete "$udid" >/dev/null 2>&1 || true
	fi
	rm -rf "$dir"
}
trap cleanup EXIT

go test -c -o "$dir/cli.test" ./internal/cli
go test -c -o "$dir/ioshost.test" ./internal/ioshost
app=$dir/Scene.app
mkdir -p "$app" "$set_dir" "$dir/sim_video"
xcrun --sdk iphonesimulator swiftc -O -parse-as-library -target arm64-apple-ios17.0-simulator \
	-sdk "$(xcrun --sdk iphonesimulator --show-sdk-path)" tests/ios-picture/Scene.swift -o "$app/Scene"
cp tests/ios-picture/Info.plist "$app/"
codesign -s - "$app"

run() { # binary test variable job
	(cd "$root/internal/${1%.test}" && env "$3=$4" "$dir/$1" -test.run "^$2\$" -test.v -test.timeout 30m) >"$dir/log" 2>&1 ||
		{ cat "$dir/log" >&2; exit 1; }
}
measure() { # state runs
	run cli.test TestIOSPicture DEVICE_SLOT_IOS_PICTURE "$(jq -nc --arg set "$set_dir" --arg udid "$udid" --arg state "$dir/$1" --arg out "$dir/runs" \
		--arg probe "$root/tests/screen-browser/scripts/picture-probe.mjs" --argjson runs "$2" \
		'{device_set: $set, udid: $udid, state_dir: $state, probe: $probe, out: $out, runs: $runs, watch_ms: 6000, taps: 4}')"
}
# The Owner's state as setup leaves it, and without one encoder and without both.
measure sim_video '[]'
cp -cR "$dir/sim_video" "$dir/videotoolbox"
rm -r "$dir/videotoolbox/ios/sim-video"
cp -cR "$dir/videotoolbox" "$dir/mjpeg"
rm "$dir"/mjpeg/ios/video-helper-*

quiet() {
	until [ "$(top -l 2 -s 3 -n 0 | awk '/CPU usage/ {idle = int($7)} END {print idle + 0}')" -ge "$minidle" ]; do sleep 5; done
}
quiet # a booted simulator takes memory that a busy Mac needs
runtime=$(xcrun simctl list runtimes -j | jq -r '[.runtimes[] | select(.isAvailable and .platform == "iOS")] | last | .identifier')
udid=$(xcrun simctl --set "$set_dir" create scene "iPhone 17" "$runtime")
xcrun simctl --set "$set_dir" bootstatus "$udid" -b >/dev/null
xcrun simctl --set "$set_dir" install "$udid" "$app"

quiet
run ioshost.test TestVideoHelperLatency DEVICE_SLOT_IOS_LATENCY "$(jq -nc --arg set "$set_dir" --arg udid "$udid" --arg state "$dir/videotoolbox" --arg out "$dir/runs" \
	--arg gen "$(jq -r '.ios_wda.generation // ""' "$dir/videotoolbox/lend/config.json")" '{device_set: $set, udid: $udid, state_dir: $state, generation: $gen, out: $out}')"
for ((i = 0; i < rounds; i++)); do
	echo "round $((i + 1)) of $rounds" >&2
	checks=$([ $i = 0 ] && echo true || echo false)
	quiet
	measure sim_video '[{"picture": "sim_video", "path": "lan", "checks": '"$checks"'}, {"picture": "sim_video", "path": "relay_400ms", "checks": '"$checks"'}]'
	measure videotoolbox '[{"picture": "videotoolbox", "path": "relay_400ms", "checks": '"$checks"'}]'
	if [ $i = 0 ]; then measure mjpeg '[{"picture": "mjpeg", "path": "relay_400ms", "checks": true}]'; fi
done

out=docs/evidence/ios-h264.json
[ -f "$out" ] || echo '{}' >"$out"
jq -s --slurpfile whole "$out" --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
	--arg runtime "$runtime" -f scripts/ios-picture.jq "$dir/runs" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
