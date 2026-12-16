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
| Chromium with probes | `tests/screen-browser` (`npm ci` once). The pixel probes run only when `window.__dsScreenProbes = true` is set before the page loads; a normal page never reads pixels back |
| Optional | macOS Network Link Conditioner on the Caller Mac for the loss and RTT rows (D1); a 32 MiB file for the busy row (B1) |

## 2. Start a borrow with the probe page

On the Caller Mac:

```sh
export DEVICE_SLOT_BROKER=<broker URL>
bin/device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ui --no-open --rights debug --ttl 30m
```

- Send `lend_link.web_url` and `caller_fingerprint` to the Provider Mac 1:1. Grant there.
- Note `lend_link.screen_ui_url`, a single-use loopback URL. It is for this Mac only; never share or log it.
- Choose the path with `--transport direct|relay|auto` (default `auto`). `borrow_connected` names the committed path.

Open the page with probes on (from `tests/screen-browser`; `URL` is the `screen_ui_url`):

```sh
cd tests/screen-browser
URL='<screen_ui_url>' node --input-type=module -e '
import { chromium } from "playwright";
const browser = await chromium.launch({ headless: false });
const page = await browser.newPage();
await page.addInitScript(() => { window.__dsScreenProbes = true; });
await page.goto(process.env.URL);
globalThis.page = page;
await new Promise(() => {}); // keep the window open; drive it from the REPL or DevTools
'
```

In the page console, `window.__dsScreen` gives:
- `getState()`: decoder, queue and frame statistics.
- `measureEcho()`: the authenticated echo RTT.
- `waitForNextMarkerAfterPointerDown(filter, timeoutMs)`: tap-to-visible. It returns when the marker region changes after a pointer down on the canvas.

Tap the marker app's touch area through the page canvas, not on the phone.

## 3. Rows

Run each row in its own borrow unless the row says otherwise. Record n, p50,
p95 and max for every latency, and count each timeout as a miss.

| Row | How | Record | Spec §13 target |
|---|---|---|---|
| L0 | Both Macs on the same LAN, `--transport auto` (expect `direct_lan`). 60 s idle, then 30 taps 1 s apart | TTFF (Grant click to first picture), tap-to-visible, longest gap between presented frames (`getState()`), freezes over 1 s | TTFF ≤1.5 s; p95 ≤120 ms; gap p95 ≤100 ms; 0 freezes |
| X1 | Caller on another network, `--transport auto` (expect `direct_p2p`, or `turn_udp` if the owner configured TURN). 30 taps | committed path, TTFF, tap-to-visible | direct commit; TTFF ≤3.5 s; p95 ≤250 ms |
| X2 | Same networks, `--transport relay` | TTFF, tap-to-visible, echo RTT | relay; TTFF ≤4.5 s; p95 ≤450 ms |
| B1 | L0 setup, then 30 taps 1 s apart while `adb push <32 MiB file> /data/local/tmp/` runs over the lease's `ADB_SERVER_SOCKET` | tap-to-visible during the upload, upload time, freezes | p95 ≤120 ms (LAN) / ≤450 ms (relay); 0 freezes |
| D1 | X1 setup. In Network Link Conditioner on the Caller Mac, add 25% loss, or +250 ms RTT, for 10 s, then remove it | `borrow_path` events on stderr (`refused`/`deferred`/`switched`, reason), picture continuity | degrade decision ≤5 s; the shipped cross-tier gate is closed, so expect one `refused` `cross_tier` with the current path still serving |
| F1 | X1 setup with a streaming `adb logcat` running. Turn the Caller's Wi-Fi off for 5 s, then 15 s, then on | time from Wi-Fi on to a fresh picture and a working tap; `RecordStatus` on the page (`reconnecting` → `live`); `adb shell true` right after | lease alive; Live ≤3 s (direct) / ≤4 s (relay); the running `logcat` ends with EOF (no replay) and the next `adb shell` works |
| R1 | Any row. Click Stop on the Provider's lend page while tapping | Caller `borrow_ended` cause `owner_revoked`; on the device, no touches after the Stop (the marker app's counter) | access ends ≤500 ms after the click; 0 later device writes |
| W1 | X2 (relay) held 30 min with the marker app animating and a tap every few seconds, then `borrow release` | `borrow_ended.close_report` on both sides: `screen_tx_frames`, `screen_rx_frames`, `tx_bytes`, `rx_bytes`, `duration_ms` | project frames onto a 2 h grant against ScreenBudget 200,000 frames / 1 GiB (see the matrix's wire meter section) |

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
- the W1 frame arithmetic;
- the §4 telemetry observations;
- every miss listed. Accepting a miss as a known exception is est9's call.
