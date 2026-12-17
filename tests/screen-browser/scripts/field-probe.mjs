// Field probe for the consented physical-device run
// (docs/evidence/v090-field-runbook.md). It opens the Caller's screen page
// with the test-only pixel probes on BEFORE the Provider grants, records the
// wall-clock time of every presented frame, taps the marker app through the
// page canvas with each tap's marker waiter armed before its click, and
// prints one JSON summary on stdout. It never runs in CI.
//
// Environment:
//   URL       the borrow's screen_ui_url (single-use, loopback; never log it)
//   MARKER    JSON: {"tapX":0.5,"tapY":0.5,"filters":[{...},{...}]}; the
//             filters are PixelFilter objects (nx, ny, min/max R/G/B) the
//             marker region matches after successive taps, used in turn
//   IDLE_S    seconds to watch before tapping (default 60)
//   TAPS      number of taps (default 30)
//   TAP_MS    milliseconds between taps (default 1000)
//   TIMEOUT_MS  per-tap marker timeout; a timeout is a miss (default 5000)
//   FIRST_FRAME_TIMEOUT_MS  how long to wait for the first picture after
//             the page opens; no picture by then prints a miss and exits 1
//             (default 60000)
//   HOLD      1 waits for Enter on stdin after the idle watch and before the
//             first tap (B1: start the upload, then press Enter); the JSON
//             carries the tap window's wall-clock bounds
//   ECHOES    number of measureEcho() round trips after the taps (X2;
//             default 0)
//   HEADLESS  1 runs Chromium headless (the smoke check; a field run watches)
import { chromium } from "playwright";
import { createInterface } from "node:readline";

const env = process.env;
if (!env.URL || !env.MARKER) {
  console.error("set URL and MARKER");
  process.exit(2);
}
const marker = JSON.parse(env.MARKER);
const idleS = Number(env.IDLE_S ?? 60);
const taps = Number(env.TAPS ?? 30);
const tapMs = Number(env.TAP_MS ?? 1000);
const timeoutMs = Number(env.TIMEOUT_MS ?? 5000);
const firstFrameTimeoutMs = Number(env.FIRST_FRAME_TIMEOUT_MS ?? 60000);
const echoes = Number(env.ECHOES ?? 0);

const browser = await chromium.launch({ headless: env.HEADLESS === "1" });
const page = await browser.newPage();
await page.addInitScript(() => {
  window.__dsScreenProbes = true;
  // One wall-clock timestamp per distinct presented frame, polled every
  // animation frame (lastFramePresentedAt changes at most once per vsync).
  window.__fieldFrames = [];
  let last = null;
  const poll = () => {
    const t = window.__dsScreen?.getState().lastFramePresentedAt ?? null;
    if (t !== null && t !== last) {
      last = t;
      window.__fieldFrames.push(performance.timeOrigin + t);
    }
    requestAnimationFrame(poll);
  };
  requestAnimationFrame(poll);
});
await page.goto(env.URL);
const openedAt = Date.now();
console.error(`page open at ${new Date(openedAt).toISOString()}: grant now on the Provider`);

const frames = () => page.evaluate(() => window.__fieldFrames);
let first = null;
while (first === null) {
  const f = await frames();
  if (f.length > 0) first = f[0];
  else if (Date.now() - openedAt > firstFrameTimeoutMs) break;
  else await page.waitForTimeout(20);
}
if (first === null) {
  console.log(JSON.stringify({ first_frame_at_ms: null, miss: `no picture within ${firstFrameTimeoutMs} ms of the page opening` }, null, 2));
  await browser.close();
  process.exit(1);
}
console.error(`first presented frame at ${new Date(first).toISOString()}; watching ${idleS} s`);
await page.waitForTimeout(idleS * 1000);
if (env.HOLD === "1") {
  console.error("armed: start the load now, then press Enter to begin tapping");
  const rl = createInterface({ input: process.stdin });
  await new Promise((resolve) => rl.once("line", resolve));
  rl.close();
}

const box = await page.locator("#screen-display").boundingBox();
const lat = [];
let timeouts = 0;
const tapStart = Date.now();
for (let i = 0; i < taps; i++) {
  const due = tapStart + i * tapMs;
  await page.waitForTimeout(Math.max(0, due - Date.now()));
  const filter = marker.filters[i % marker.filters.length];
  // Arm first and only then click: an unawaited evaluate can run after the
  // click's pointerdown (chromium_e2e.test.ts armPostClickMarker).
  await page.evaluate(
    ({ filter, timeoutMs }) => {
      const p = window.__dsScreen.waitForPixelMarker({ ...filter, afterNextPointerDown: true }, timeoutMs);
      p.catch(() => {});
      window.__fieldArmed = p;
    },
    { filter, timeoutMs },
  );
  await page.mouse.click(box.x + box.width * marker.tapX, box.y + box.height * marker.tapY);
  try {
    const obs = await page.evaluate(() => window.__fieldArmed);
    lat.push(obs.pointerToDisplayedMs);
  } catch {
    timeouts++;
  }
}
const tapEnd = Date.now();

const echoRtt = [];
let echoErrors = 0;
for (let i = 0; i < echoes; i++) {
  try {
    echoRtt.push(await page.evaluate(async () => (await window.__dsScreen.measureEcho()).rttMs));
  } catch {
    echoErrors++;
  }
}

const all = await frames();
const win = all.filter((t) => t >= first);
const gaps = win.slice(1).map((t, i) => t - win[i]);
const q = (xs, p) => {
  if (xs.length === 0) return null;
  const s = [...xs].sort((a, b) => a - b);
  return s[Math.min(s.length - 1, Math.ceil(p * s.length) - 1)];
};
const ms = (x) => (x === null ? null : Math.round(x * 10) / 10);
const tapGaps = all.filter((t) => t >= tapStart && t <= tapEnd);
const tapWindowGaps = tapGaps.slice(1).map((t, i) => t - tapGaps[i]);
console.log(
  JSON.stringify(
    {
      first_frame_at_ms: Math.round(first),
      frames: win.length,
      taps: { sent: taps, measured: lat.length, timeouts, p50: ms(q(lat, 0.5)), p95: ms(q(lat, 0.95)), max: ms(q(lat, 1)) },
      gaps: { p95: ms(q(gaps, 0.95)), max: ms(q(gaps, 1)), freezes_over_1s: gaps.filter((g) => g > 1000).length },
      tap_window: { start_ms: tapStart, end_ms: tapEnd },
      gaps_during_taps: {
        p95: ms(q(tapWindowGaps, 0.95)),
        max: ms(q(tapWindowGaps, 1)),
        freezes_over_1s: tapWindowGaps.filter((g) => g > 1000).length,
      },
      echo: { sent: echoes, errors: echoErrors, p50: ms(q(echoRtt, 0.5)), p95: ms(q(echoRtt, 0.95)), max: ms(q(echoRtt, 1)) },
    },
    null,
    2,
  ),
);
await browser.close();
