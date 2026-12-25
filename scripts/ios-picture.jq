# Sums up the runs of scripts/record-ios-picture.sh into $whole[0]. A number is a
# median over runs unless its name says otherwise; the runs stay in .picture_runs.
def median: sort | if length == 0 then null elif length % 2 == 1 then .[length / 2 | floor] else (.[length / 2 - 1] + .[length / 2]) / 2 end;
def p95: sort | .[(length * 0.95 | ceil) - 1];
def r($n): if . == null then null else . * $n | round / $n end;
def one: unique | if length == 1 then .[0] else join(" and ") end;
def sum($picture; $path): map(select(.picture == $picture and .path == $path)) | {
	runs: length, codec: map(.codec) | one, page_size: map(.page_size) | one, rtt_ms: .[0].rtt_ms, link_bytes_per_s: .[0].link_bytes_per_s,
	arrived_fps_median: map(.arrived_fps) | median | r(10), drawn_fps_median: map(.drawn_fps) | median | r(10), drawn_fps_min: map(.drawn_fps) | min | r(10),
	gap_p95_ms_median: map(.gap_p95_ms) | median, gap_ms_max: map(.gap_max_ms) | max,
	mbit_per_s_median: map(.mbit_per_s) | median | r(100), link_mbit_per_s_median: map(.link_mbit_per_s) | median | r(100),
	messages_per_s: map(.messages_per_s) | median | r(10), messages_per_s_max: map(.messages_per_s) | max | r(10),
	decode_errors: map(.decode_errors | length) | add,
	taps: map(.tap_ms | length) | add, tap_misses: map(.tap_misses) | add, tap_ms_median: map(.tap_ms[]) | median};
# Every run with checks has to pass one, and there has to be such a run.
def checks($picture): map(select(.picture == $picture)) as $all | ($all | map(.checks // empty)) as $c
	| def every(f): ($c | length) > 0 and ($c | all(f));
	{runs: ($c | length), turned_sizes: ($c | map(.turned_size) | unique), rotation_ok: every(.rotation_ok), still_screen_ok: every(.still_screen_ok),
	still_frames_in_5_s_max: ($c | map(.still_frames) | max),
	still_messages_per_s_on_relay: ($all | map(select(.path == "relay_400ms") | .checks.still_messages_per_s // empty) | median | r(10)),
	fresh_shot_ok: every(.fresh_shot_ok), fresh_shot_ms: ($c | map(.fresh_shot_ms) | median),
	encoders_watched: ($all | map(.encoders) | min), leaked_procs: ($all | map(.leaked_procs) | max), tcp_listeners: ($all | map(.tcp_listeners) | max)};

. as $runs | map(select(.path == "live_latency")) as $live
| ($runs | map(select(.picture == "mjpeg"))) as $mjpeg
| ($runs | map(select(.codec == "h264"))) as $h264 | ($h264 | map(.checks // empty)) as $c
| def every(f): ($c | length) > 0 and ($c | all(f));
$whole[0] + {
	recorder: "scripts/record-ios-picture.sh", recorded_at: $at, commit: $commit, runtime: $runtime, device_type: "iPhone 17 simulator",
	definitions: ("drawn_fps: animation frames of the page that showed a new picture. mbit_per_s: the records of the screen that reached the page, so the picture and 5% of framing at most; link_mbit_per_s: all that the Host sent to the broker, in WebSocket, QUIC and record framing. "
		+ "messages_per_s: what the broker forwarded, both ways. tap_ms: from the press on the page until the page shows its effect. fresh_shot_ok: screen shot after a tap on a still screen shows the screen after the tap. tcp_listeners: any network socket of the encoder. leaked_procs: encoders and WebDriverAgent after the lease. relay_400ms asks for 60 fps and 2 Mbit/s."),
	sim_video: {lan: ($runs | sum("sim_video"; "lan")), relay_400ms: ($runs | sum("sim_video"; "relay_400ms")), checks: ($runs | checks("sim_video"))},
	host_videotoolbox: {
		fed_by: "WebDriverAgent on a simulator; no iPhone took part",
		live_latency: {runs: ($live | length), frames: ($live | map(.encode_ms | length) | add), fps_median: ($live | map(.fps) | median | r(10)),
			encode_ms_p50: ($live | map(.encode_ms[]) | median | r(10)), encode_ms_p95: ($live | map(.encode_ms[]) | p95 | r(10)),
			keyframe_ms_median: ($live | map(.keyframe_ms[]) | median | r(10)), keyframe_ms_max: ($live | map(.keyframe_ms[]) | max), first_ms_median: ($live | map(.first_ms) | median)},
		relay_400ms: ($runs | sum("videotoolbox"; "relay_400ms")),
		checks: (($runs | checks("videotoolbox")) + {
			mjpeg_fallback_ok: (($mjpeg | length) > 0 and ($mjpeg | all(.codec == "mjpeg" and .fallback == "video_encoder_missing" and .drawn_fps > 5 and .tap_misses == 0 and .checks.shot_png_ok and .checks.fresh_shot_ok and .checks.watch_wire_ok)))})},
	mjpeg_relay_400ms: (($runs | sum("mjpeg"; "relay_400ms")) + {checks: ($runs | checks("mjpeg"))}),
	input_and_cli: {taps: ($h264 | map((.tap_ms | length) + .tap_misses) | add), tap_misses: ($h264 | map(.tap_misses) | add),
		shot_png_ok: every(.shot_png_ok), shot_h264_ok: every(.shot_h264_ok), watch_wire_ok: every(.watch_wire_ok), watch_h264_ok: every(.watch_h264_ok)},
	picture_runs: ($runs | map(del(.encode_ms)))}
