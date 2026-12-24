// Page probe of the iOS picture measurement (scripts/record-ios-picture.sh).
// It opens the Caller's screen page in headless Chromium, watches the scene for
// WATCH_MS and then taps the scene's band TAPS times while the scene goes on
// moving. The page's own counters say what arrived and what was painted: the
// pixel probes stay off, and one pixel is read back only while a tap waits to
// be seen.
//
// It prints one JSON object a line: {"event":"watch"} when the watch begins,
// {"event":"watched"} when it ends, each at the instant its counters were read,
// and {"event":"done", ...} with the result.
//
// Environment: URL (single use, loopback), WATCH_MS, SETTLE_MS, TAPS.
import { chromium } from "playwright";

const env = process.env;
const watchMs = Number(env.WATCH_MS ?? 10000);
const settleMs = Number(env.SETTLE_MS ?? 3000);
const taps = Number(env.TAPS ?? 6);
const say = (o) => console.log(JSON.stringify(o));
// Where the band is, as shares of the screen.
const bandX = 0.5;
const bandY = 0.92;

const browser = await chromium.launch({ headless: true });
try {
  const page = await browser.newPage({ viewport: { width: 1280, height: 900 } });
  await page.goto(env.URL);
  await page.waitForFunction(() => (window.__dsScreen?.getState().decodedFrames ?? 0) > 0, null, { timeout: 60000 });
  await page.waitForTimeout(settleMs);

  const counters = () =>
    page.evaluate(() => {
      const s = window.__dsScreen.getState();
      return { at: performance.now(), arrived: s.videoPackets, drawn: s.decodedFrames, rtt: s.echoRttMs, width: s.hello.width, height: s.hello.height, errors: s.errors };
    });
  // A picture counts as drawn when an animation frame shows it: of two that
  // arrive together and are painted within one, nobody sees the first.
  await page.evaluate(() => {
    window.__shown = [];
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

  const box = await page.locator("#screen-display").boundingBox();
  const tapMs = [];
  let misses = 0;
  for (let i = 0; i < taps; i++) {
    await page.waitForTimeout(400 + ((i * 137) % 300));
    await page.evaluate(
      ([x, y]) => {
        const c = document.querySelector("#screen-display");
        const ctx = c.getContext("2d");
        const red = () => {
          const p = ctx.getImageData(Math.floor(c.width * x), Math.floor(c.height * y), 1, 1).data;
          return p[0] > p[2];
        };
        const was = red();
        window.__seen = new Promise((resolve) => {
          addEventListener(
            "pointerdown",
            () => {
              const from = performance.now();
              const look = () => {
                if (red() !== was) resolve(performance.now() - from);
                else if (performance.now() - from > 10000) resolve(null);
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
    const ms = await page.evaluate(() => window.__seen);
    if (ms === null) misses++;
    else tapMs.push(Math.round(ms));
  }

  const s = (b.at - a.at) / 1000;
  say({
    event: "done",
    seconds: s,
    arrived: b.arrived - a.arrived,
    drawn: gaps.shown,
    painted: b.drawn - a.drawn,
    gap_p95_ms: gaps.p95 === null ? null : Math.round(gaps.p95),
    gap_max_ms: gaps.max === null ? null : Math.round(gaps.max),
    echo_ms: b.rtt === null ? null : Math.round(b.rtt),
    width: b.width,
    height: b.height,
    tap_ms: tapMs,
    tap_misses: misses,
    errors: b.errors,
  });
} finally {
  await browser.close();
}
