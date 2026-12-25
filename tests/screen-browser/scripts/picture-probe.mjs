// Page probe of the iOS picture measurement (scripts/record-ios-picture.sh).
// It opens the Caller's screen page in headless Chromium, watches the scene for
// WATCH_MS and then taps the scene's band TAPS times while the scene goes on
// moving. The page's own counters say what arrived and what was painted: the
// pixel probes stay off, and one pixel is read back only while a tap waits to
// be seen. With CHECKS it then turns the scene and back, tapping it each time,
// and holds it still.
//
// It prints one JSON object a line. "picture" (the first one is there),
// "rotate" and "still" ask the test to do that to the scene; "watch" and
// "watched", "still_from" and "still_to" mark the instants between which it
// counts too; "done" carries the result.
//
// Environment: URL (single use, loopback), WATCH_MS, SETTLE_MS, TAPS, CHECKS.
import { chromium } from "playwright";

const env = process.env;
const watchMs = Number(env.WATCH_MS ?? 10000);
const settleMs = Number(env.SETTLE_MS ?? 3000);
const taps = Number(env.TAPS ?? 6);
const checks = env.CHECKS === "true";
const say = (o) => console.log(JSON.stringify(o));
// Where the band is, as shares of the screen.
const bandX = 0.5;
const bandY = 0.92;

const browser = await chromium.launch({ headless: true });
try {
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  // What the screen's socket brings, in bytes.
  await page.addInitScript(() => {
    window.__bytes = 0;
    window.WebSocket = class extends WebSocket {
      constructor(...args) {
        super(...args);
        this.addEventListener("message", (e) => (window.__bytes += e.data.byteLength ?? 0));
      }
    };
  });
  await page.goto(env.URL);
  await page.waitForFunction(() => (window.__dsScreen?.getState().decodedFrames ?? 0) > 0, null, { timeout: 60000 });
  say({ event: "picture" });
  await page.waitForTimeout(settleMs);

  const counters = () =>
    page.evaluate(() => {
      const s = window.__dsScreen.getState();
      return { at: performance.now(), bytes: window.__bytes, arrived: s.videoPackets, rtt: s.echoRttMs, hello: s.hello, errors: s.errors };
    });
  // A picture counts as drawn when an animation frame shows it: of two that
  // arrive together and are painted within one, nobody sees the first. A video
  // element says so itself, a canvas is as new as what was last painted on it.
  await page.evaluate(() => {
    window.__shown = [];
    const video = document.querySelector("video#screen-display");
    if (video) {
      const shown = (now) => {
        window.__shown.push(now);
        video.requestVideoFrameCallback(shown);
      };
      video.requestVideoFrameCallback(shown);
      return;
    }
    let painted = window.__dsScreen.getState().decodedFrames;
    const poll = (now) => {
      const n = window.__dsScreen.getState().decodedFrames;
      if (n !== painted) {
        painted = n;
        window.__shown.push(now);
      }
      requestAnimationFrame(poll);
    };
    requestAnimationFrame(poll);
  });
  const a = await counters();
  say({ event: "watch" });
  await page.waitForTimeout(watchMs);
  const b = await counters();
  say({ event: "watched" });
  const gaps = await page.evaluate(
    ([from, to]) => {
      const shown = window.__shown.filter((t) => t > from && t <= to);
      const g = shown.slice(1).map((t, i) => t - shown[i]).sort((x, y) => x - y);
      return { shown: shown.length, p95: g[Math.ceil(g.length * 0.95) - 1] ?? null, max: g.at(-1) ?? null };
    },
    [a.at, b.at],
  );

  const tapMs = [];
  let misses = 0;
  let red = false;
  const tap = async () => {
    const box = await page.locator("#screen-display").boundingBox();
    await page.evaluate(
      ([x, y]) => {
        const pixel = new OffscreenCanvas(1, 1).getContext("2d", { willReadFrequently: true });
        const red = () => {
          const c = document.querySelector("#screen-display");
          const [w, h] = c.videoWidth ? [c.videoWidth, c.videoHeight] : [c.width, c.height];
          pixel.drawImage(c, Math.floor(w * x), Math.floor(h * y), 1, 1, 0, 0, 1, 1);
          const p = pixel.getImageData(0, 0, 1, 1).data;
          return p[0] > p[2];
        };
        const was = red();
        window.__seen = new Promise((resolve) => {
          addEventListener(
            "pointerdown",
            () => {
              const from = performance.now();
              const look = () => {
                if (red() !== was) resolve({ ms: performance.now() - from, red: !was });
                else if (performance.now() - from > 10000) resolve({ ms: null, red: was });
                else requestAnimationFrame(look);
              };
              requestAnimationFrame(look);
            },
            { capture: true, once: true },
          );
        });
      },
      [bandX, bandY],
    );
    await page.mouse.click(box.x + box.width * bandX, box.y + box.height * bandY);
    const seen = await page.evaluate(() => window.__seen);
    red = seen.red;
    if (seen.ms === null) misses++;
    else tapMs.push(Math.round(seen.ms));
  };
  for (let i = 0; i < taps; i++) {
    await page.waitForTimeout(400 + ((i * 137) % 300));
    await tap();
  }

  const more = {};
  if (checks) {
    const size = (h) => `${h.width}x${h.height}`;
    const turn = async (landscape) => {
      say({ event: "rotate" });
      const from = await page.evaluate(() => window.__dsScreen.getState().decodedFrames);
      await page.waitForFunction(
        ([landscape]) => {
          const c = document.querySelector("#screen-display");
          const h = window.__dsScreen.getState().hello;
          return h.width > h.height === landscape && (c.videoWidth ?? c.width) > (c.videoHeight ?? c.height) === landscape;
        },
        [landscape],
        { timeout: 20000 },
      );
      await page.waitForFunction((n) => window.__dsScreen.getState().decodedFrames > n + 20, from, { timeout: 20000 });
      await page.waitForTimeout(1000); // the system's own turn
      await tap();
      await tap();
    };
    await turn(true);
    more.turned_size = size((await counters()).hello);
    await turn(false);

    say({ event: "still" });
    await page.waitForTimeout(3000);
    const c = await counters();
    say({ event: "still_from" });
    await page.waitForTimeout(5000);
    const d = await counters();
    say({ event: "still_to" });
    more.still_frames = d.arrived - c.arrived;
    await tap();
  }

  const s = (b.at - a.at) / 1000;
  const errors = (await counters()).errors;
  say({
    event: "done",
    codec: b.hello.codec,
    fallback: b.hello.fallback ?? "",
    arrived_fps: (b.arrived - a.arrived) / s,
    drawn_fps: gaps.shown / s,
    mbit_per_s: ((b.bytes - a.bytes) * 8) / 1e6 / s,
    page_size: `${b.hello.width}x${b.hello.height}`,
    gap_p95_ms: gaps.p95 === null ? 0 : Math.round(gaps.p95),
    gap_max_ms: gaps.max === null ? 0 : Math.round(gaps.max),
    echo_ms: b.rtt === null ? 0 : Math.round(b.rtt),
    tap_ms: tapMs,
    tap_misses: misses,
    decode_errors: errors,
    red,
    ...more,
  });
} finally {
  await browser.close();
}
