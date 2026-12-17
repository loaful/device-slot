# v0.9.0 field runbook: physical Android across networks

This runbook is for the consented physical-device run of v0.9.0, with est9 as
operator. It produces the device figures that the hermetic harness
(`docs/evidence/v090-03-slo-matrix.md`) never claims: spec §13 requires
synthetic results to be reported separately, and the fake scrcpy device has no
display, encoder or touch latency of its own.

Nothing here runs in CI or under `make gate`. Every Grant, Stop and install
prompt is the owner's own click. No agent clicks Grant on the owner's behalf.

Record the results in a new `docs/evidence/v090-field-run.md`. Leave out
hostnames, IP addresses, serials, hardware codenames, account names and raw
links: report path kinds (`direct_lan`, `direct_p2p`, `turn_udp`, `relay`),
not addresses.

## 1. What you need

| Item | Notes |
|---|---|
| Provider Mac | `lend setup --broker <broker>` done; a USB Android phone with USB debugging on |
| Caller Mac | A second Mac. For the cross-network rows, put it on a different network from the Provider, for example a phone hotspot |
| One build on both Macs | Caller and Provider upgrade together; there is no old-peer compatibility. Build the same commit on both (`make build`) and compare `shasum -a 256 bin/device-slot` |
| Broker | The deployed relay broker, unchanged (spec §14: Worker quota unchanged) |
| Marker app | An app on the phone that changes a known screen region on each touch, such as the Goal 05 synthetic visual-marker APK (tap-counter colour plus luma blocks). The repository does not ship one. Uninstall it afterwards |
| Chromium with probes | `tests/screen-browser` (`npm ci` once) and its `scripts/field-probe.mjs` (§2). The pixel probes run only when `window.__dsScreenProbes = true` is set before the page loads; a normal page never reads pixels back |
| Optional | macOS Network Link Conditioner on the Caller Mac for the loss and RTT rows (D1); a 32 MiB file for the busy row (B1) |

## 2. Clocks, then a borrow with the probe page open before Grant

TTFF starts at the owner's Grant click on the Provider Mac and ends at the
first picture the Caller's page presents, so the two Macs need a shared time
reference. On both Macs, just before each row:

```sh
sntp time.apple.com   # prints this Mac's offset from the server, e.g. "+0.004213 +/- 0.012"
```

Record both offsets and their `+/-` bounds. The Caller-minus-Provider offset
corrects the TTFF; its uncertainty is the sum of the two bounds, and is
reported with every TTFF figure.

On the Caller Mac:

```sh
export DEVICE_SLOT_BROKER=<broker URL>
bin/device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ui --no-open --rights debug --ttl 30m
```

- The `lend_link` event on stderr carries `web_url`, `caller_fingerprint`, and,
  with `--ui --no-open`, `screen_ui_url`: a single-use loopback URL for the
  waiting screen page. It is for this Mac only; never share or log it.
- Open the probe page (below) **before** sending the link, so the page is
  already waiting when the Grant lands.
- Then send `web_url` and `caller_fingerprint` to the Provider Mac 1:1.
- Choose the path with `--transport direct|relay|auto` (default `auto`);
  `borrow_connected` names the committed path.

The probe is `tests/screen-browser/scripts/field-probe.mjs` (`npm ci` in
`tests/screen-browser` once). It turns on the test-only pixel probes before the
page loads (a normal page never reads pixels back), records the wall-clock time
of every presented frame, and taps the marker app through the page canvas. It
arms each tap's marker waiter before the click, so every tap is measured
against its own pointer down. It prints one JSON summary on stdout:

```sh
cd tests/screen-browser
URL='<screen_ui_url>' \
MARKER='{"tapX":0.5,"tapY":0.5,"filters":[{"nx":0.5,"ny":0.2,"minR":160,"maxG":90,"maxB":90},{"nx":0.5,"ny":0.2,"maxR":90,"minG":160,"maxB":90}]}' \
IDLE_S=60 TAPS=30 TAP_MS=1000 node scripts/field-probe.mjs > /tmp/field-row.json
```

- `MARKER.tapX/tapY` is the marker app's touch area on the canvas, normalized
  to [0, 1]. `filters` are the colours its marker region (`nx`, `ny`) shows
  after successive taps, used in turn (here a red/green toggle). Set them to
  the marker app you install.
- The script prints `page open at <time>: grant now on the Provider`. On the
  Provider, before clicking Grant, run this in the lend page's DevTools
  console. It logs the click's wall-clock time:
  `document.addEventListener("click", (e) => console.log("click_at_ms", Math.round(performance.timeOrigin + e.timeStamp)), true)`.
- TTFF = `first_frame_at_ms` (Caller) − `click_at_ms` (Provider) − (Caller
  offset − Provider offset).
- No picture within `FIRST_FRAME_TIMEOUT_MS` (default 60 s) of the page
  opening prints `first_frame_at_ms: null` with a `miss` and exits 1: record
  the row's TTFF as a miss.
- `taps`: n sent, measured, timeouts (each a miss), p50/p95/max
  tap-to-presented in ms. `gaps`: p95 and max between consecutive presented
  frames from the first one on, and freezes over 1 s. `gaps_during_taps`: the
  same plus freezes over the tap window only, whose wall-clock bounds are
  `tap_window`. `echo` (with `ECHOES=n`): screen echo round trips in ms.
- `HOLD=1` waits for Enter after the idle watch, so a load (B1's upload) can
  start before the first tap.

## 3. Rows

Run each row in its own borrow unless the row says otherwise. Record n, p50,
p95 and max for every latency, and count each timeout as a miss.

| Row | How | Record | Spec §13 target |
|---|---|---|---|
| L0 | Both Macs on the same LAN, `--transport auto` (expect `direct_lan`). The probe with `IDLE_S=60 TAPS=30` | TTFF, `taps`, `gaps`, freezes | TTFF ≤1.5 s; p95 ≤120 ms; gap p95 ≤100 ms; 0 freezes |
| X1 | Caller on another network, `--transport auto` (expect `direct_p2p`, or `turn_udp` if the owner configured TURN). The probe with `IDLE_S=10 TAPS=30` | committed path, TTFF, `taps` | direct commit; TTFF ≤3.5 s; p95 ≤250 ms |
| X2 | Same networks, `--transport relay`. The probe with `IDLE_S=10 TAPS=30 ECHOES=10` | TTFF, `taps`, `echo` | relay; TTFF ≤4.5 s; p95 ≤450 ms |
| B1 | L0 setup. The probe with `IDLE_S=10 TAPS=30 HOLD=1`, opened before Grant as usual. When it prints `armed`, start `adb push <32 MiB file> /data/local/tmp/` over the lease's `ADB_SERVER_SOCKET` in another terminal, note its start time, and press Enter in the probe's terminal. If the upload ends before `tap_window.end_ms`, use a larger file and repeat | `taps`, `gaps_during_taps` (p95, max, `freezes_over_1s`), upload start and end against `tap_window` | p95 ≤120 ms (LAN) / ≤450 ms (relay); 0 freezes during the taps |
| D1 | X1 setup. In Network Link Conditioner on the Caller Mac, add 25% loss, or +250 ms RTT, for 10 s, then remove it | `borrow_path` events on stderr (`refused`/`deferred`/`switched`, reason), picture continuity | degrade decision ≤5 s; the shipped cross-tier gate is closed, so expect one `refused` `cross_tier` with the current path still serving |
| F1 | X1 setup with a streaming `adb logcat` running. Turn the Caller's Wi-Fi off for 5 s, then 15 s, then on | time from Wi-Fi on to a fresh picture and a working tap; `RecordStatus` on the page (`reconnecting` → `live`); `adb shell true` right after | lease alive; Live ≤3 s (direct) / ≤4 s (relay); the running `logcat` ends with EOF (no replay) and the next `adb shell` works |
| R1 | Any row. Click Stop on the Provider's lend page while tapping | Caller `borrow_ended` cause `owner_revoked`; on the device, no touches after the Stop (the marker app's counter) | access ends ≤500 ms after the click; 0 later device writes |
| W1 | X2 (relay) held 30 min with the marker app animating and the probe tapping every few seconds (`IDLE_S=0 TAPS=600 TAP_MS=3000`), then `borrow release` | the Provider's last `history.jsonl` line, `close_report`: `screen_tx_frames`, `screen_rx_frames`, `screen_tx_bytes`, `screen_rx_bytes`, `duration_ms` | project onto a 2 h grant against ScreenBudget 200,000 frames / 1 GiB (below) |

**W1 accounting.** ScreenBudget is the Host's per-lease ceiling, so read one
side only: the Provider's `<state>/lend/history.jsonl` (its last line's
`close_report`). Do not add the Caller's figures; they count the same records
from the other end. `screen_tx_frames + screen_rx_frames` (video out, input
and credits in) count the Host screen lane's frames; `screen_tx_bytes +
screen_rx_bytes` its payload bytes. The budget also charges the relay
handshake (at least 3 frames / 1 KiB), the record framing and AEAD overhead,
and frames admitted before a failed write, and it keeps a 2-frame / 4 KiB
reserve, so both projections are lower bounds and the lifetime an upper
bound. Project frames and bytes per 2 h as `value × 7200 / (duration_ms /
1000)` plus 5 frames / 5 KiB, and report whichever cap runs out first, as a
bound. The Caller's own record of the same lease
is the `close_report` inside the `borrow_ended` event on its stderr; keep it
for the cause and path, not for the budget.

## 4. Link telemetry check (spec §11)

During any row:
- The Provider's lend page shows a "链路状态 / Link" line: state, path, epoch, RTT, reconnects and switches.
- The Caller's screen page status bar shows the same link.
- After F1, reconnects is at least 1 and the epoch has grown.

After the lend, the last line of `<state>/lend/history.jsonl` on the Provider has a `link` object (`state: "ended"`, path, epoch, reconnects, switches). Confirm that no address, URL or key appears in it.

## 5. Report

Write `docs/evidence/v090-field-run.md` with:
- the commit and binary SHA-256 on both Macs, the macOS and Android versions, and the phone's refresh rate;
- one table per row from §3, with figures, the target, and PASS or MISS;
- the two `sntp` offsets and bounds for every TTFF;
- the W1 frame and byte arithmetic;
- the §4 telemetry observations;
- every miss listed. Accepting a miss as a known exception is est9's call.
