// Presses the marker app through the preview page and writes down what the
// browser sees of each press. One JSON object on stdout.
//
//   CDP_PORT    an already running Chrome that shows the page (README.md)
//   CHROME_PID  its browser process
//   PROBE       the built display_probe
//   URL         the single-use page URL of `borrow claim --ui --no-open`
//   PRESSES     default 20; SWIPE_S seconds of swiping afterwards, default 0
//
// The pages of a run are the real ones. Pixels are read only outside of the
// page (display_probe.swift) and, after the last press, from a second decoder
// that finds out which picture was the first with the new colour.
import { spawn } from "node:child_process";
import fs from "node:fs";
import { createInterface } from "node:readline";

const env = process.env;
const presses = Number(env.PRESSES ?? 20);
const swipeS = Number(env.SWIPE_S ?? 0);
const hooks = fs.readFileSync(new URL("page_hooks.js", import.meta.url), "utf8");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const PRESS_MS = Number(env.PRESS_MS || 1400);
const targets = await (await fetch(`http://127.0.0.1:${env.CDP_PORT}/json`)).json();
const target = targets.find((t) => t.type === "page");
if (!target) throw new Error("the browser has no window");
const ws = new WebSocket(target.webSocketDebuggerUrl);
await new Promise((ok, no) => { ws.onopen = ok; ws.onerror = no; });
let nextId = 0;
const waiting = new Map();
ws.onclose = () => {
  for (const w of waiting.values()) w.no(new Error(`${w.method}: the window is gone`));
};
let worker = null;
ws.onmessage = async ({ data }) => {
  const m = JSON.parse(data);
  if (m.id) {
    const w = waiting.get(m.id);
    waiting.delete(m.id);
    if (m.error) w.no(new Error(`${w.method}: ${m.error.message}`));
    else w.ok(m.result);
  } else if (m.method === "Target.attachedToTarget") {
    if (m.params.targetInfo.type === "worker") worker = m.params.sessionId;
  } else if (m.method === "Fetch.requestPaused") {
    // A script of a worker gets the hooks in front. The page's own has them already.
    const { requestId, request, responseHeaders } = m.params;
    if (new URL(request.url).pathname === "/app.js") {
      await send("Fetch.continueRequest", { requestId });
      return;
    }
    const r = await send("Fetch.getResponseBody", { requestId });
    const body = Buffer.concat([Buffer.from(hooks), Buffer.from(r.body, r.base64Encoded ? "base64" : "utf8")]);
    await send("Fetch.fulfillRequest", {
      requestId, responseCode: 200, body: body.toString("base64"),
      responseHeaders: responseHeaders.filter((h) => h.name.toLowerCase() !== "content-length"),
    });
  }
};
function send(method, params = {}, sessionId) {
  return new Promise((ok, no) => {
    const id = ++nextId;
    waiting.set(id, { ok, no, method });
    ws.send(JSON.stringify({ id, method, params, sessionId }));
  });
}
async function evaluate(expression, session) {
  const r = await send("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true }, session);
  if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description ?? r.exceptionDetails.text);
  return r.result.value;
}
/** Runs f(log) where the decoder lives: in the page, or in its worker. */
const atDecoder = (f) => evaluate(`(${f})(globalThis.__c2p)`, worker ?? undefined);
const inPage = (f) => evaluate(`(${f})(globalThis.__c2p)`);

/** Milliseconds to add to a page time to get this Mac's clock. */
const pageClock = () => inPage(() => {
  let best = -Infinity;
  for (let i = 0; i < 8; i++) {
    const from = Date.now();
    let tick = from;
    while (tick === from) tick = Date.now();
    best = Math.max(best, tick - (performance.timeOrigin + performance.now()));
  }
  return best;
});

await send("Page.enable");
await send("Runtime.enable");
const hookId = await send("Page.addScriptToEvaluateOnNewDocument", { source: hooks });
await send("Fetch.enable", { patterns: [{ urlPattern: "*.js", requestStage: "Response" }] });
await send("Target.setAutoAttach", { autoAttach: true, waitForDebuggerOnStart: false, flatten: true });
await send("Page.navigate", { url: env.URL });
const out = { press_ms: PRESS_MS, browser: (await send("Browser.getVersion")).product, asked: presses };
let probe = null;
try {
  for (const end = Date.now() + 30_000; ; await sleep(100)) {
    if (await evaluate("(window.__dsScreen?.getState().decodedFrames ?? 0) > 0")) break;
    if (Date.now() > end) throw new Error("no picture within 30 s");
  }
  await sleep(2500); // the picture settles, and the phone stops repeating it
  const box = await evaluate(`(() => {
    const r = document.getElementById("screen-display").getBoundingClientRect();
    return { x: r.x, y: r.y, w: r.width, h: r.height, left: (outerWidth - innerWidth) / 2, top: outerHeight - innerHeight };
  })()`);
  out.hello = await evaluate("(({width, height, rights}) => ({width, height, rights}))(window.__dsScreen.getState().hello)");
  out.renderer = await evaluate("window.__dsScreen.getState().rendererKind");
  out.shown_px = await evaluate(`[${box.w}, ${box.h}].map((v) => Math.round(v * devicePixelRatio))`);
  out.frame_ms = await evaluate(`new Promise((done) => {
    const t = [];
    const f = (n) => (t.push(n), t.length < 91 ? requestAnimationFrame(f) : done((t[90] - t[0]) / 90));
    requestAnimationFrame(f);
  })`);

  probe = spawn(env.PROBE, [env.CHROME_PID, String(box.left + box.x + box.w / 2), String(box.top + box.y + box.h * 0.2)]);
  out.shown = [];
  createInterface({ input: probe.stdout }).on("line", (l) => out.shown.push(JSON.parse(l)));
  let said = "";
  probe.stderr.on("data", (d) => (said += d));
  for (let i = 0; i < 400 && out.shown.length === 0; i++) await sleep(50);
  if (out.shown.length === 0) throw new Error(`the display probe sees nothing: ${said}`);
  const rgb = out.shown[0].rgb;
  if (Math.max(...rgb) - Math.min(...rgb) < 80) throw new Error(`the marker's block is not to be seen, but ${rgb}`);

  out.clock = [await pageClock()];
  const mouse = (type, x, y, buttons) =>
    send("Input.dispatchMouseEvent", { type, x, y, button: type === "mouseMoved" && !buttons ? "none" : "left", buttons, clickCount: type === "mouseMoved" ? 0 : 1 });
  const x = box.x + box.w / 2, y = box.y + box.h * 0.6;
  for (let i = 0; i < presses; i++) {
    await mouse("mousePressed", x, y, 1);
    await sleep(60);
    await mouse("mouseReleased", x, y, 0);
    await sleep(PRESS_MS + Math.random() * 100); // the phone repeats a still picture for 1 s; the rest avoids a beat
  }
  out.clock.push(await pageClock());
  probe.kill();
  out.down = await inPage((l) => l.down.splice(0));
  if (swipeS > 0) {
    // Down and up at a steady speed, a move every 8 ms.
    await atDecoder((l) => { l.kept = l.chunks; l.chunks = null; });
    await mouse("mousePressed", x, y, 1);
    const drawn = "window.__dsScreen.getState().decodedFrames";
    const from = await evaluate(`[${drawn}, performance.now()]`);
    for (const t0 = performance.now(); ;) {
      const t = performance.now() - t0;
      if (t > swipeS * 1000) break;
      const phase = (t / 1000) % 1;
      await mouse("mouseMoved", x, box.y + box.h * (0.4 + 0.5 * (phase < 0.5 ? 2 * phase : 2 - 2 * phase)), 1);
      await sleep(Math.max(0, 8 - ((performance.now() - t0) % 8)));
    }
    const to = await evaluate(`[${drawn}, performance.now()]`);
    await mouse("mouseReleased", x, y, 0);
    out.swipe_fps = ((to[0] - from[0]) * 1000) / (to[1] - from[1]);
    await atDecoder((l) => { l.chunks = l.kept; });
  }
  // Which picture shows which colour.
  out.colours = await atDecoder(async (l) => {
    const seen = [];
    const c = new OffscreenCanvas(1, 1).getContext("2d", { willReadFrequently: true });
    const VD = Object.getPrototypeOf(VideoDecoder), Chunk = Object.getPrototypeOf(EncodedVideoChunk);
    const d = new VD({
      output: (f) => {
        c.drawImage(f, f.displayWidth / 2, f.displayHeight * 0.2, 1, 1, 0, 0, 1, 1);
        seen.push({ ts: f.timestamp, rgb: [...c.getImageData(0, 0, 1, 1).data].slice(0, 3) });
        f.close();
      },
      error: (e) => seen.push({ error: String(e) }),
    });
    d.configure(l.config);
    const first = l.chunks.findIndex((k) => k.type === "key");
    for (const k of l.chunks.slice(first)) d.decode(new Chunk({ type: k.type, timestamp: k.ts, data: k.data }));
    await d.flush();
    d.close();
    return seen;
  });
  Object.assign(out, await atDecoder(({ feed, out }) => ({ feed, out })));
  out.ws = (await atDecoder((l) => l.ws)).concat(worker ? await inPage((l) => l.ws) : []);
  out.config = await atDecoder((l) => ({ codec: l.config.codec, latency: l.config.optimizeForLatency }));
  out.in_worker = worker !== null;
  out.errors = await evaluate("window.__dsScreen.getState(false).errors");
} catch (e) {
  out.error = String(e.stack ?? e);
} finally {
  probe?.kill();
  await send("Page.removeScriptToEvaluateOnNewDocument", hookId).catch(() => {});
  await send("Page.navigate", { url: "about:blank" }).catch(() => {});
  ws.close();
}
console.log(JSON.stringify(out));
