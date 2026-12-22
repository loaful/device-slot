import assert from "node:assert/strict";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import test, { after, before } from "node:test";
import { fileURLToPath } from "node:url";
import util from "node:util";
import { chromium, type Browser, type Page } from "playwright";
import { WebSocket, WebSocketServer } from "ws";
import type { ConsumerState, MarkerObservation, VectorDecodeResult } from "../src/types.js";
import {
  FlagVideoKeyFrame,
  RecordFrameReader,
  WIRE_PROTOCOL,
  decodeRawRecord,
  decodeRecord,
  encodeAckRecord,
  encodeControlRecord,
  encodeEndRecord,
  encodeHelloRecord,
  encodeInputRecord,
  encodeStatusRecord,
  encodeVideoRecord,
  type ControlMessage,
  type InputMessage,
} from "../src/wire.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// dist/test/chromium_e2e.test.js -> repo root
const REPO_ROOT = path.resolve(__dirname, "..", "..", "..", "..");
const WS_SUBPROTOCOL = "device-slot-screen.v2";
const VECTORS_PATH = path.resolve(
  REPO_ROOT,
  "internal",
  "screen",
  "testdata",
  "wire_vectors.json",
);

let harnessBinDir = "";
let harnessBinPath = "";
let deviceSlotBin = "";
let pageHarnessBin = "";

before(() => {
  harnessBinDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-harness-"));
  harnessBinPath = path.join(harnessBinDir, "screen.test");
  deviceSlotBin = path.join(harnessBinDir, "device-slot");
  pageHarnessBin = path.join(harnessBinDir, "screenui.test");
  execFileSync("go", ["test", "-c", "-o", harnessBinPath, "./internal/screen"], {
    cwd: REPO_ROOT,
    stdio: "pipe",
  });
  // The shipped binary: its embedded WebUI bundle is built from this package's
  // src/ (internal/screenui/assets), so the E2E exercises exactly that bundle.
  execFileSync("go", ["build", "-o", deviceSlotBin, "./cmd/device-slot"], {
    cwd: REPO_ROOT,
    stdio: "pipe",
  });
  // Page harness for the lease countdown/release half of the UI: a real
  // internal/screenui Server bound to a fake lease (TestScreenUIPageHarness).
  execFileSync("go", ["test", "-c", "-o", pageHarnessBin, "./internal/screenui"], {
    cwd: REPO_ROOT,
    stdio: "pipe",
  });
});

after(() => {
  if (harnessBinDir) {
    fs.rmSync(harnessBinDir, { recursive: true, force: true });
  }
});

interface HarnessReady {
  socket: string;
  serial: string;
  width: number;
  height: number;
  rights: string;
}

/** One decoded scrcpy control message (or rotation) the fake device saw. */
interface HarnessTouchEvent {
  event: string;
  action: number;
  pointer_id: number;
  x: number;
  y: number;
  width: number;
  height: number;
  marker: string;
  keycode?: number;
  meta_state?: number;
  text?: string;
  h_scroll?: number;
  v_scroll?: number;
}

/** Parking counters the lane harness reports after each lane cut. */
interface HarnessCut {
  cut: number;
  starts: number;
  resumes: number;
  instances: number;
  lanes: number;
}

interface RunningHarness {
  ready: HarnessReady;
  events: HarnessTouchEvent[];
  cuts: HarnessCut[];
  child: ChildProcess;
  stop: () => Promise<number | null>;
}

// armPostClickMarker arms a post-pointerdown marker waiter in the page and
// returns only once it is armed, so the caller clicks after it. An unawaited
// page.evaluate and a page.mouse.click are independent CDP commands, and
// Blink runs input ahead of a queued script task while frames stream: the
// click's pointerdown can then land before the waiter is armed, and the waiter
// waits for a pointerdown that never comes (it fails on main too, about 2 in
// 15 runs, as "timed out waiting for pixel marker" with the marker shown).
async function armPostClickMarker(
  page: Page,
  filter: { minR?: number; maxR?: number; minG?: number; maxG?: number; maxB?: number },
  timeoutMs: number,
): Promise<() => Promise<MarkerObservation>> {
  await page.evaluate(
    ({ filter, timeoutMs }) => {
      const p = window.__dsScreen!.waitForPixelMarker(
        { nx: 0.5, ny: 0.5, ...filter, afterNextPointerDown: true },
        timeoutMs,
      );
      p.catch(() => {}); // rejected only on timeout, which the await below reports
      (window as unknown as { __dsArmedMarker: Promise<unknown> }).__dsArmedMarker = p;
    },
    { filter, timeoutMs },
  );
  return () =>
    page.evaluate(
      () => (window as unknown as { __dsArmedMarker: Promise<unknown> }).__dsArmedMarker,
    ) as Promise<MarkerObservation>;
}

/**
 * Test-only pixel probes: the page reads pixels back only when this runs
 * before it loads (spec §12: zero production readback).
 */
function enablePixelProbes(): void {
  window.__dsScreenProbes = true;
}

/** A page with the test-only pixel probes enabled. */
async function newProbePage(browser: Browser, options: Parameters<Browser["newPage"]>[0]): Promise<Page> {
  const page = await browser.newPage(options);
  await page.addInitScript(enablePixelProbes);
  return page;
}

async function startScreenHarness(
  rights = "interact",
  extraEnv: Record<string, string> = {},
  testName = "TestScreenBrowserHarness",
): Promise<RunningHarness> {
  // Scrub harness socket/rights env vars so a pre-set host variable can never
  // cause the harness to touch or unlink an unrelated live screen.sock.
  const childEnv: NodeJS.ProcessEnv = { ...process.env };
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_SOCKET;
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_RIGHTS;
  childEnv.DEVICE_SLOT_SCREEN_BROWSER_HARNESS = "1";
  childEnv.DEVICE_SLOT_SCREEN_HARNESS_RIGHTS = rights;
  childEnv.DEVICE_SLOT_SCREEN_HARNESS_PPID = String(process.pid);
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_ROTATE_FILE;
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS;
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_CUT_FILE;
  Object.assign(childEnv, extraEnv);

  const child = spawn(
    harnessBinPath,
    ["-test.run", `^${testName}$`, "-test.v"],
    {
      cwd: REPO_ROOT,
      env: childEnv,
      stdio: ["ignore", "pipe", "pipe"],
    },
  );

  const events: HarnessTouchEvent[] = [];
  const cuts: HarnessCut[] = [];
  const stderrChunks: string[] = [];
  child.stderr?.on("data", (d: Buffer) => stderrChunks.push(d.toString("utf8")));

  const rl = readline.createInterface({ input: child.stdout! });

  const stop = async (): Promise<number | null> => {
    if (child.exitCode !== null) {
      rl.close();
      return child.exitCode;
    }
    const exitPromise = new Promise<number | null>((resolve) => {
      child.once("exit", (code) => resolve(code));
    });
    child.kill("SIGTERM");
    const exitCode = await Promise.race([
      exitPromise,
      new Promise<number | null>((resolve) =>
        setTimeout(() => {
          if (child.exitCode === null) child.kill("SIGKILL");
          resolve(child.exitCode);
        }, 10_000),
      ),
    ]);
    rl.close();
    return exitCode;
  };

  let ready: HarnessReady;
  try {
    ready = await new Promise<HarnessReady>((resolve, reject) => {
      const timer = setTimeout(() => {
        reject(new Error(`timed out waiting for Go harness ready (stderr: ${stderrChunks.join("")})`));
      }, 30_000);

      let resolved = false;
      rl.on("line", (line) => {
        const readyIdx = line.indexOf("DS_HARNESS_READY=");
        if (readyIdx >= 0 && !resolved) {
          resolved = true;
          clearTimeout(timer);
          resolve(JSON.parse(line.slice(readyIdx + "DS_HARNESS_READY=".length)) as HarnessReady);
          return;
        }
        const evIdx = line.indexOf("DS_HARNESS_EVENT=");
        if (evIdx >= 0) {
          events.push(JSON.parse(line.slice(evIdx + "DS_HARNESS_EVENT=".length)) as HarnessTouchEvent);
        }
        const cutIdx = line.indexOf("DS_HARNESS_CUT=");
        if (cutIdx >= 0) {
          cuts.push(JSON.parse(line.slice(cutIdx + "DS_HARNESS_CUT=".length)) as HarnessCut);
        }
      });

      child.once("exit", (code, sig) => {
        if (!resolved) {
          clearTimeout(timer);
          reject(
            new Error(
              `Go screen harness exited early (code=${code}, sig=${sig}): ${stderrChunks.join("")}`,
            ),
          );
        }
      });
    });
  } catch (err) {
    await stop();
    throw err;
  }

  return { ready, events, cuts, child, stop };
}

interface ScreenUIReady {
  socket: string;
  origin: string;
  url: string;
  opened: boolean;
  rights: string;
  width: number;
  height: number;
}

interface RunningScreenUI {
  info: ScreenUIReady;
  port: number;
  child: ChildProcess;
  stderr: string[];
  /** Resolves with the exit code once the process exits. */
  exited: Promise<number | null>;
  stop: (signal?: NodeJS.Signals) => Promise<number | null>;
}

/**
 * Runs the real `device-slot screen ui --no-open` against a screen.sock and
 * parses its single JSON envelope (stdout carries the single-use #boot= URL;
 * it never appears in argv).
 */
async function startScreenUI(socketPath: string): Promise<RunningScreenUI> {
  const stateDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-ui-"));
  const child = spawn(deviceSlotBin, ["screen", "ui", "--socket", socketPath, "--no-open", "--json"], {
    cwd: stateDir,
    env: {
      PATH: process.env.PATH ?? "/usr/bin:/bin",
      HOME: stateDir,
      DEVICE_SLOT_STATE_DIR: stateDir,
      TMPDIR: process.env.TMPDIR ?? "/tmp",
    },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const stderr: string[] = [];
  child.stderr?.on("data", (d: Buffer) => stderr.push(d.toString("utf8")));
  const exited = new Promise<number | null>((resolve) => child.once("exit", (code) => resolve(code)));
  void exited.then(() => fs.rmSync(stateDir, { recursive: true, force: true }));
  const rl = readline.createInterface({ input: child.stdout! });

  const stop = async (signal: NodeJS.Signals = "SIGTERM"): Promise<number | null> => {
    if (child.exitCode === null && child.signalCode === null) {
      child.kill(signal);
    }
    const timer = setTimeout(() => child.kill("SIGKILL"), 10_000);
    const code = await exited;
    clearTimeout(timer);
    rl.close();
    return code;
  };

  try {
    const line = await new Promise<string>((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error(`screen ui startup timeout (stderr: ${stderr.join("")})`)), 15_000);
      rl.once("line", (l) => {
        clearTimeout(timer);
        resolve(l);
      });
      void exited.then((code) => {
        clearTimeout(timer);
        reject(new Error(`screen ui exited early with code ${code}: ${stderr.join("")}`));
      });
    });
    const doc = JSON.parse(line) as { ok: boolean; data: ScreenUIReady };
    assert.equal(doc.ok, true, `screen ui envelope not ok: ${line}`);
    const port = Number(new URL(doc.data.origin).port);
    return { info: doc.data, port, child, stderr, exited, stop };
  } catch (err) {
    await stop("SIGKILL");
    throw err;
  }
}

function bootOf(ui: RunningScreenUI): string {
  const m = /#boot=([A-Za-z0-9_-]+)$/.exec(ui.info.url);
  assert.ok(m, `launch url lacks #boot=: ${ui.info.url}`);
  return m[1]!;
}

async function exchangeSession(ui: RunningScreenUI, boot: string): Promise<Response> {
  return fetch(`${ui.info.origin}/api/session`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Origin: ui.info.origin,
      "Sec-Fetch-Site": "same-origin",
    },
    body: JSON.stringify({ boot }),
  });
}

function openRawWS(ui: RunningScreenUI, token: string): WebSocket {
  return new WebSocket(`ws://127.0.0.1:${ui.port}/ws`, [WS_SUBPROTOCOL, `auth.${token}`], {
    headers: { Origin: ui.info.origin },
  });
}

function recordReader(ws: WebSocket): () => Promise<ReturnType<typeof decodeRecord>> {
  const queue: Buffer[] = [];
  const waiters: Array<(b: Buffer) => void> = [];
  ws.on("message", (data) => {
    const buf = Buffer.isBuffer(data) ? data : Buffer.from(data as ArrayBuffer);
    const w = waiters.shift();
    if (w) w(buf);
    else queue.push(buf);
  });
  return () =>
    new Promise((resolve, reject) => {
      const deliver = (buf: Buffer) => {
        clearTimeout(timer);
        const { record } = decodeRawRecord(new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength), 0);
        resolve(decodeRecord(record));
      };
      const timer = setTimeout(() => reject(new Error("timed out reading WS wire record")), 5000);
      const queued = queue.shift();
      if (queued) deliver(queued);
      else waiters.push(deliver);
    });
}

function httpUpgradeStatus(
  port: number,
  reqPath: string,
  headers: Record<string, string>,
): Promise<number> {
  return new Promise((resolve, reject) => {
    const req = http.request({
      host: "127.0.0.1",
      port,
      path: reqPath,
      headers: {
        Connection: "Upgrade",
        Upgrade: "websocket",
        "Sec-WebSocket-Version": "13",
        "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ==",
        ...headers,
      },
    });
    req.on("response", (res) => {
      res.resume();
      resolve(res.statusCode ?? 0);
    });
    req.on("upgrade", (_res, socket) => {
      socket.destroy();
      resolve(101);
    });
    req.on("error", reject);
    req.end();
  });
}

test(
  "Chromium WebCodecs via embedded `screen ui` decodes conformance vectors and real screen.sock stream, and measures post-click rVFC marker latency",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness();
      ui = await startScreenUI(harness.ready.socket);
      assert.equal(ui.info.opened, false);
      assert.equal(ui.info.rights, "interact");
      assert.match(ui.info.url, /^http:\/\/127\.0\.0\.1:\d+\/#boot=[A-Za-z0-9_-]{43}$/);
      browser = await chromium.launch({ headless: true });

      const page = await newProbePage(browser, { viewport: { width: 640, height: 480 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      page.on("console", (msg) => {
        if (msg.type() === "error") pageErrors.push(`console: ${msg.text()}`);
      });

      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });

      // Verify the single-use #boot= fragment was scrubbed from the address bar.
      assert.equal(new URL(page.url()).hash, "");

      // 1. Wait for initial RED frame rendered via WebCodecs + requestVideoFrameCallback.
      const redObs = (await page.evaluate(async () => {
        const deadline = Date.now() + 15_000;
        while (!window.__dsScreen) {
          if (Date.now() > deadline) {
            throw new Error(
              `window.__dsScreen did not initialize (status: ${document.getElementById("screen-status")?.textContent ?? "<none>"})`,
            );
          }
          await new Promise((r) => setTimeout(r, 20));
        }
        return window.__dsScreen.waitForPixelMarker(
          { nx: 0.5, ny: 0.5, minR: 160, maxG: 90, maxB: 90 },
          15_000,
        );
      })) as MarkerObservation;

      assert.equal(redObs.usedRequestVideoFrameCallback, true, "expected native requestVideoFrameCallback");
      assert.equal(redObs.rafCallbacks, 0, "rAF fallback should not be active in Chromium");
      assert.ok(redObs.videoFrameCallbacks >= 1, "expected at least one video frame callback");
      assert.ok(
        redObs.rgb[0] >= 160 && redObs.rgb[1] <= 90 && redObs.rgb[2] <= 90,
        `expected red pixel, got ${redObs.rgb}`,
      );

      // 2. Prove `@yume-chan/scrcpy-decoder-webcodecs` decodes the exact shared
      //    conformance vectors from `wire_vectors.json` (including a same-epoch
      //    repeat SPS/PPS config packet before the delta frame!).
      const vectorFile = JSON.parse(fs.readFileSync(VECTORS_PATH, "utf8")) as {
        valid_records: Array<{ name: string; wire_hex: string }>;
      };
      const byName = new Map(vectorFile.valid_records.map((v) => [v.name, v.wire_hex]));
      const vecHexes = [
        byName.get("video_config_sps_pps")!,
        byName.get("video_keyframe_with_prepended_config")!,
        byName.get("video_config_sps_pps")!, // same-epoch repeat SPS/PPS before delta
        byName.get("video_delta_frame")!,
      ];
      const vecRes = (await page.evaluate(
        (hexes) => window.__dsScreen!.decodeConformanceVideoVectors(hexes),
        vecHexes,
      )) as VectorDecodeResult;
      assert.equal(vecRes.width, 320);
      assert.equal(vecRes.height, 240);
      assert.ok(vecRes.decodedFrames >= 2, `expected >= 2 decoded conformance frames, got ${vecRes.decodedFrames}`);
      assert.ok(
        vecRes.rgb && vecRes.rgb[0] >= 160 && vecRes.rgb[1] <= 90 && vecRes.rgb[2] <= 90,
        `expected decoded conformance vector RED pixel, got ${JSON.stringify(vecRes.rgb)}`,
      );
      assert.deepEqual(vecRes.errors, []);

      const initialState = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(initialState.connected, true);
      assert.equal(initialState.rendererKind, "insertable-stream-video");
      assert.equal(initialState.hello?.protocol, WIRE_PROTOCOL);
      assert.equal(initialState.hello?.rights, "interact");
      assert.equal(initialState.hello?.codec, "h264");
      assert.equal(initialState.hello?.width, 320);
      assert.equal(initialState.hello?.height, 240);
      assert.ok(initialState.videoPackets >= 1, "expected video packets received");
      assert.ok(initialState.echoRttMs !== null && initialState.echoRttMs >= 0, "expected echo RTT measurement");
      assert.deepEqual(initialState.errors, []);

      // 3. Arm post-click rVFC marker waiter BEFORE clicking at (60%, 40%) -> ~(192, 96).
      const displayBox = await page.locator("#screen-display").boundingBox();
      assert.ok(
        displayBox && displayBox.width >= 320 && displayBox.height >= 240,
        `unexpected display box ${JSON.stringify(displayBox)}`,
      );

      const targetX = displayBox.x + displayBox.width * 0.6;
      const targetY = displayBox.y + displayBox.height * 0.4;
      const prevCallbacks = initialState.videoFrameCallbacks;

      const greenMarker = await armPostClickMarker(page, { maxR: 90, minG: 160, maxB: 90 }, 15_000);
      await page.mouse.click(targetX, targetY);
      const greenObs = await greenMarker();

      assert.equal(greenObs.usedRequestVideoFrameCallback, true);
      assert.ok(greenObs.videoFrameCallbacks > prevCallbacks, "expected fresh rVFC callback after click");
      assert.ok(greenObs.pointerDownAt !== null && greenObs.presentedAt >= greenObs.pointerDownAt);
      assert.ok(
        greenObs.rgb[1] >= 160 && greenObs.rgb[0] <= 90 && greenObs.rgb[2] <= 90,
        `expected green pixel, got ${greenObs.rgb}`,
      );
      assert.ok(
        greenObs.pointerToDisplayedMs !== null &&
          greenObs.pointerToDisplayedMs >= 0 &&
          greenObs.pointerToDisplayedMs < 5000,
        `unexpected pointerToDisplayedMs=${greenObs.pointerToDisplayedMs}`,
      );

      // 4. Verify fake scrcpy-server received real touch DOWN + UP at expected device coordinates.
      const deadline = Date.now() + 3000;
      while (harness.events.length < 2 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 20));
      }
      const downEv = harness.events.find((e) => e.event === "touch" && e.action === 0);
      const upEv = harness.events.find((e) => e.event === "touch" && e.action === 1);
      assert.ok(downEv, `expected touch DOWN event on fake device, got ${JSON.stringify(harness.events)}`);
      assert.ok(upEv, `expected touch UP event on fake device, got ${JSON.stringify(harness.events)}`);
      assert.ok(Math.abs(downEv.x - 192) <= 3, `expected touch x ~192, got ${downEv.x}`);
      assert.ok(Math.abs(downEv.y - 96) <= 3, `expected touch y ~96, got ${downEv.y}`);
      assert.equal(downEv.width, 320);
      assert.equal(downEv.height, 240);
      assert.equal(downEv.marker, "green");

      // 5. Second tap toggles GREEN -> RED with post-click rVFC measurement.
      const redAgainMarker = await armPostClickMarker(page, { minR: 160, maxG: 90, maxB: 90 }, 15_000);
      await page.mouse.click(displayBox.x + displayBox.width * 0.25, displayBox.y + displayBox.height * 0.75);
      const redAgainObs = await redAgainMarker();
      assert.equal(redAgainObs.usedRequestVideoFrameCallback, true);
      assert.ok(redAgainObs.videoFrameCallbacks > greenObs.videoFrameCallbacks);
      assert.ok(redAgainObs.pointerToDisplayedMs !== null && redAgainObs.pointerToDisplayedMs >= 0);

      const finalState = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(finalState.lastInputAck?.ok, true);
      assert.deepEqual(finalState.errors, []);
      assert.deepEqual(pageErrors, []);

      console.log(
        JSON.stringify({
          e2e: "chromium-webcodecs-screen-sock",
          renderer: finalState.rendererKind,
          conformance_decoded_frames: vecRes.decodedFrames,
          echo_rtt_ms: Number(finalState.echoRttMs?.toFixed(2)),
          red_to_green_pointer_to_displayed_ms: Number(greenObs.pointerToDisplayedMs?.toFixed(2)),
          green_to_red_pointer_to_displayed_ms: Number(redAgainObs.pointerToDisplayedMs?.toFixed(2)),
          video_frame_callbacks: finalState.videoFrameCallbacks,
          touch_events_received: harness.events.length,
        }),
      );
    } finally {
      const cleanups = await Promise.allSettled([
        browser ? browser.close() : Promise.resolve(),
        ui ? ui.stop() : Promise.resolve(null),
        harness ? harness.stop() : Promise.resolve(0),
      ]);
      const harnessCleanup = cleanups[2]!;
      if (harness) {
        assert.equal(harnessCleanup.status, "fulfilled", "Go screen harness stop failed");
        assert.equal(
          harnessCleanup.value,
          0,
          `Go screen harness did not exit cleanly (code=${harnessCleanup.value})`,
        );
        assert.notEqual(harness.child.exitCode, null, "Go screen harness process leaked");
      }
      for (const r of cleanups.slice(0, 2)) {
        if (r.status === "rejected") throw r.reason;
      }
    }
  },
);

test(
  "screen ui Go bridge enforces single-use boot, Host/Origin/session token, bridges live screen.sock, and exits on SIGTERM and on session end",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    const started: RunningScreenUI[] = [];
    let harnessStopped = false;
    let liveWs: WebSocket | null = null;

    try {
      harness = await startScreenHarness();
      const ui = await startScreenUI(harness.ready.socket);
      started.push(ui);
      const { origin } = ui.info;

      // Static page is served with a strict CSP and no cookies.
      const page = await fetch(`${origin}/`);
      assert.equal(page.status, 200);
      const csp = page.headers.get("content-security-policy") ?? "";
      assert.match(csp, /frame-ancestors 'none'/);
      assert.match(csp, new RegExp(`connect-src 'self' ws://127\\.0\\.0\\.1:${ui.port};`));
      assert.equal(page.headers.get("set-cookie"), null);
      assert.equal(page.headers.get("access-control-allow-origin"), null);

      // The single-use boot token becomes a session token exactly once.
      const boot = bootOf(ui);
      const first = await exchangeSession(ui, boot);
      assert.equal(first.status, 200);
      const { token } = (await first.json()) as { token: string };
      assert.match(token, /^[A-Za-z0-9_-]{43}$/);
      assert.equal((await exchangeSession(ui, boot)).status, 401, "boot token reuse must be 401");

      // Unauthorized / cross-origin / DNS-rebinding upgrades are refused before dialing screen.sock.
      const sub = `${WS_SUBPROTOCOL}`;
      assert.equal(
        await httpUpgradeStatus(ui.port, "/ws", { Host: `127.0.0.1:${ui.port}`, Origin: origin, "Sec-WebSocket-Protocol": sub }),
        401,
        "missing session token must be 401",
      );
      assert.equal(
        await httpUpgradeStatus(ui.port, "/ws", {
          Host: `127.0.0.1:${ui.port}`,
          Origin: origin,
          "Sec-WebSocket-Protocol": `${sub}, auth.${boot}`,
        }),
        401,
        "a boot token is not a session token",
      );
      assert.equal(
        await httpUpgradeStatus(ui.port, "/ws", {
          Host: `127.0.0.1:${ui.port}`,
          Origin: "http://evil.example",
          "Sec-WebSocket-Protocol": `${sub}, auth.${token}`,
        }),
        403,
        "wrong Origin must be 403",
      );
      assert.equal(
        await httpUpgradeStatus(ui.port, "/ws", {
          Host: "evil.example",
          Origin: origin,
          "Sec-WebSocket-Protocol": `${sub}, auth.${token}`,
        }),
        403,
        "wrong Host must be 403",
      );

      // Authenticated WS bridges live screen.sock: hello, then a >2^53 uint64 echo nonce.
      liveWs = openRawWS(ui, token);
      const ws = liveWs;
      const nextRecord = recordReader(ws);
      await new Promise<void>((resolve, reject) => {
        ws.once("open", () => resolve());
        ws.once("error", reject);
      });
      assert.equal(ws.protocol, WS_SUBPROTOCOL, "server must select only the screen subprotocol");
      const helloRec = await nextRecord();
      assert.equal(helloRec.kind, "hello");
      assert.equal(helloRec.value.protocol, WIRE_PROTOCOL);
      assert.equal(helloRec.value.width, 320);
      assert.equal(helloRec.value.height, 240);

      const largeNonce = 9007199254740995n;
      ws.send(encodeControlRecord({ op: "echo", nonce: largeNonce }));
      let ackRec = await nextRecord();
      while (ackRec.kind !== "ack") ackRec = await nextRecord();
      assert.equal(ackRec.value.ok, true);
      assert.equal(ackRec.value.echo_nonce, largeNonce);

      // SIGTERM while the WS + UDS connection is live: the stream closes and
      // `screen ui` exits 143 like `screen serve`.
      const wsClosed = new Promise<void>((resolve) => ws.once("close", () => resolve()));
      assert.equal(await ui.stop("SIGTERM"), 143);
      await wsClosed;

      // When the screen session ends (screen.sock removed), `screen ui` exits 0 on its own.
      const ui2 = await startScreenUI(harness.ready.socket);
      started.push(ui2);
      const harnessCode = await harness.stop();
      harnessStopped = true;
      assert.equal(harnessCode, 0);
      const code = await Promise.race([
        ui2.exited,
        new Promise<string>((resolve) => setTimeout(() => resolve("timeout"), 10_000)),
      ]);
      assert.equal(code, 0, `screen ui did not exit 0 after the session ended: ${ui2.stderr.join("")}`);
    } finally {
      if (liveWs && liveWs.readyState === WebSocket.OPEN) {
        liveWs.terminate();
      }
      for (const u of started) await u.stop("SIGKILL");
      if (harness && !harnessStopped) {
        const harnessCode = await harness.stop();
        assert.equal(harnessCode, 0);
      }
    }
  },
);

test(
  "screen ui bridge refuses input records for a view-rights screen.sock before they reach the device",
  { timeout: 30_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let ws: WebSocket | null = null;
    try {
      harness = await startScreenHarness("view");
      ui = await startScreenUI(harness.ready.socket);
      assert.equal(ui.info.rights, "view");
      const res = await exchangeSession(ui, bootOf(ui));
      const { token } = (await res.json()) as { token: string };
      ws = openRawWS(ui, token);
      const sock = ws;
      const nextRecord = recordReader(sock);
      await new Promise<void>((resolve, reject) => {
        sock.once("open", () => resolve());
        sock.once("error", reject);
      });
      const hello = await nextRecord();
      assert.equal(hello.kind, "hello");
      assert.equal(hello.value.rights, "view");

      sock.send(
        encodeInputRecord({
          id: 1n,
          epoch: hello.value.epoch,
          op: "touch",
          action: "down",
          pointer_id: 1n,
          x: 10,
          y: 10,
          width: 320,
          height: 240,
          pressure: 1,
        }),
      );
      let ack = await nextRecord();
      while (ack.kind !== "ack") ack = await nextRecord();
      assert.equal(ack.value.ok, false);
      assert.equal(ack.value.code, "service_not_allowed");
      assert.equal(ack.value.id, 1n);
      await new Promise((r) => setTimeout(r, 300));
      assert.deepEqual(harness.events, [], "view-tier input must never reach the device");
    } finally {
      ws?.terminate();
      if (ui) await ui.stop("SIGKILL");
      if (harness) assert.equal(await harness.stop(), 0);
    }
  },
);

async function waitUntil(what: string, pred: () => boolean, timeoutMs = 10_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!pred()) {
    if (Date.now() > deadline) throw new Error(`timed out waiting for ${what}`);
    await new Promise((r) => setTimeout(r, 25));
  }
}

async function openShellPage(browser: Browser, url: string, viewport = { width: 900, height: 600 }) {
  const page = await newProbePage(browser, { viewport });
  const pageErrors: string[] = [];
  page.on("pageerror", (err) => pageErrors.push(err.message));
  page.on("console", (msg) => {
    if (msg.type() === "error") pageErrors.push(`console: ${msg.text()}`);
  });
  await page.goto(url, { waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live", null, {
    timeout: 15_000,
  });
  return { page, pageErrors };
}

const INPUT_EVENTS = new Set(["touch", "key", "text", "scroll", "back_or_screen_on"]);

test(
  "a lost screen lane keeps the page: new stream generation, transient status, zero page errors, no reload",
  { timeout: 90_000 },
  async () => {
    const cutDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-cut-"));
    const cutFile = path.join(cutDir, "cut");
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness(
        "interact",
        { DEVICE_SLOT_SCREEN_HARNESS_CUT_FILE: cutFile },
        "TestScreenBrowserLaneHarness",
      );
      const h = harness;
      ui = await startScreenUI(h.ready.socket);
      browser = await chromium.launch({ headless: true });
      const { page, pageErrors } = await openShellPage(browser, ui.info.url);
      await page.waitForFunction(() => (window.__dsScreen?.getState().decodedFrames ?? 0) > 0, null, { timeout: 15_000 });
      const first = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(first.streamGen, "1");
      assert.equal(first.carrierStatus, null);

      // The page must survive the cut without a reload: a window marker and
      // a status-bar history prove both.
      await page.evaluate(() => {
        (window as unknown as { __noReload: number }).__noReload = 42;
        const seen: string[] = [];
        (window as unknown as { __connSeen: string[] }).__connSeen = seen;
        const el = document.getElementById("conn-state")!;
        new MutationObserver(() => seen.push(el.textContent ?? "")).observe(el, {
          childList: true,
          characterData: true,
          subtree: true,
        });
      });

      // Hold a touch across the cut.
      const box = (await page.locator("#screen-display").boundingBox())!;
      const touchesSince = (start: number) => h.events.slice(start).filter((e) => e.event === "touch");
      let mark = h.events.length;
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      await page.mouse.down();
      await waitUntil("held touch down", () => touchesSince(mark).length >= 1);
      assert.equal(touchesSince(mark)[0]!.action, 0);
      mark = h.events.length;

      // Withhold every decode of the new generation: input must stay held
      // while its IDR is not on screen, even once the carrier reports live.
      await page.evaluate(() => {
        const w = window as unknown as { __decodeHeld: unknown[][]; __holding: boolean };
        w.__decodeHeld = [];
        w.__holding = true;
        const proto = VideoDecoder.prototype;
        const decode = proto.decode;
        proto.decode = function (this: VideoDecoder, ...args: Parameters<VideoDecoder["decode"]>) {
          if (w.__holding && window.__dsScreen!.getState().streamGen === "2") {
            w.__decodeHeld.push([this, ...args]);
            return;
          }
          return decode.apply(this, args);
        };
        (window as unknown as { __releaseDecode: () => void }).__releaseDecode = () => {
          w.__holding = false;
          for (const [dec, ...args] of w.__decodeHeld) {
            decode.apply(dec as VideoDecoder, args as Parameters<VideoDecoder["decode"]>);
          }
          w.__decodeHeld = [];
        };
        // Withhold every presentation callback of the new generation too: a
        // frame drawn into the track is not yet on screen (review G2 S1-5).
        const p = window as unknown as { __presentHeld: [VideoFrameRequestCallback, VideoFrameCallbackMetadata][]; __holdPresent: boolean; __releasePresent: () => void };
        p.__presentHeld = [];
        p.__holdPresent = true;
        const rvfc = HTMLVideoElement.prototype.requestVideoFrameCallback;
        HTMLVideoElement.prototype.requestVideoFrameCallback = function (this: HTMLVideoElement, cb: VideoFrameRequestCallback) {
          return rvfc.call(this, (now, md) => {
            if (p.__holdPresent && window.__dsScreen!.getState().streamGen === "2") {
              p.__presentHeld.push([cb, md]);
              return;
            }
            cb(now, md);
          });
        };
        p.__releasePresent = () => {
          p.__holdPresent = false;
          for (const [cb, md] of p.__presentHeld) cb(performance.now(), md);
          p.__presentHeld = [];
        };
      });
      // Let the observer's pending callback (registered before the patch)
      // fire on a gen 1 frame, so every later one goes through the patch.
      const cbs0 = ((await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState).videoFrameCallbacks;
      await page.waitForFunction((n) => window.__dsScreen!.getState().videoFrameCallbacks > n + 1, cbs0, { timeout: 10_000 });

      fs.writeFileSync(cutFile, "");
      await waitUntil("lane cut report", () => h.cuts.length >= 1, 15_000);
      assert.deepEqual(h.cuts[0], { cut: 1, starts: 1, resumes: 1, instances: 1, lanes: 2 });
      await page.waitForFunction(
        () => {
          const st = window.__dsScreen!.getState();
          const held = (window as unknown as { __decodeHeld: unknown[] }).__decodeHeld.length;
          return st.streamGen === "2" && st.carrierStatus?.state === "live" && held > 0;
        },
        null,
        { timeout: 15_000 },
      );
      await new Promise((r) => setTimeout(r, 300));
      const live = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(live.inputHeld, true, "input released before the new generation's IDR was on screen");
      await page.evaluate(() => (window as unknown as { __releaseDecode: () => void }).__releaseDecode());
      await page.waitForFunction(() => (window as unknown as { __presentHeld: unknown[] }).__presentHeld.length > 0, null, { timeout: 15_000 });
      await new Promise((r) => setTimeout(r, 300));
      const drawn = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(drawn.inputHeld, true, "input released before a frame of the new generation was presented");
      await page.evaluate(() => (window as unknown as { __releasePresent: () => void }).__releasePresent());
      await page.waitForFunction(
        () => {
          const st = window.__dsScreen!.getState();
          return st.streamGen === "2" && st.carrierStatus?.state === "live" && !st.inputHeld;
        },
        null,
        { timeout: 15_000 },
      );
      // The host released the held touch exactly once; releasing the mouse
      // afterwards sends nothing for a gesture of the old generation.
      await waitUntil("host-side touch release", () => touchesSince(mark).length >= 1);
      await page.mouse.up();
      await new Promise((r) => setTimeout(r, 300));
      const released = touchesSince(mark);
      assert.equal(released.length, 1, `touches after the cut: ${JSON.stringify(released)}`);
      assert.ok(released[0]!.action === 1 || released[0]!.action === 3, `release action ${released[0]!.action}`);

      const decodedBefore = ((await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState).decodedFrames;
      await page.waitForFunction(
        (n) => window.__dsScreen!.getState().decodedFrames > n,
        decodedBefore,
        { timeout: 10_000 },
      );
      const after = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(after.end, null);
      assert.deepEqual(after.errors, []);
      assert.equal(after.streamGenChanges, 1);
      assert.equal(await page.evaluate(() => (window as unknown as { __noReload?: number }).__noReload), 42);
      const connSeen = (await page.evaluate(() => (window as unknown as { __connSeen: string[] }).__connSeen)) as string[];
      assert.ok(connSeen.includes("Reconnecting, picture paused"), `status bar history ${JSON.stringify(connSeen)}`);
      assert.equal(await page.locator("#conn-state").textContent(), "Live");

      // Input works on the new generation.
      mark = h.events.length;
      await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
      await waitUntil("post-switch touch down+up", () => touchesSince(mark).length >= 2);
      assert.deepEqual(touchesSince(mark).map((e) => e.action), [0, 1]);
      assert.equal(await page.locator("#notice").textContent(), "");
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) await harness.stop();
      fs.rmSync(cutDir, { recursive: true, force: true });
    }
  },
);

test(
  "screen ui shell drives navigation keys, keyboard, text, and wheel input, and adapts to rotation",
  { timeout: 60_000 },
  async () => {
    const rotateDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-rot-"));
    const rotateFile = path.join(rotateDir, "rotate");
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact", { DEVICE_SLOT_SCREEN_HARNESS_ROTATE_FILE: rotateFile });
      const h = harness;
      ui = await startScreenUI(h.ready.socket);
      browser = await chromium.launch({ headless: true });
      const { page, pageErrors } = await openShellPage(browser, ui.info.url);

      // Status bar: live, rights, device, and no lease bound to a bare socket.
      assert.equal(await page.locator("#conn-state").textContent(), "Live");
      assert.equal(await page.locator("#rights-badge").isVisible(), false);
      assert.equal(await page.locator("#fact-rights").textContent(), "View and control");
      assert.match((await page.locator("#fact-picture").textContent()) ?? "", /320 × 240 · H\.264/);
      assert.equal(await page.locator("#countdown-value").textContent(), "");
      assert.equal(await page.locator("#release-btn").isVisible(), false);
      assert.equal(await page.locator("#screen-app").getAttribute("data-orientation"), "landscape");
      assert.equal(await page.locator("#controls").isVisible(), true);

      const eventsSince = (start: number, kind: string) => h.events.slice(start).filter((e) => e.event === kind);

      // Navigation buttons: Home/Recents are keycodes; Back is BACK_OR_SCREEN_ON.
      let mark = h.events.length;
      await page.getByRole("button", { name: /Home/ }).click();
      await waitUntil("HOME key down+up", () => eventsSince(mark, "key").length >= 2);
      assert.deepEqual(eventsSince(mark, "key").map((e) => [e.action, e.keycode]), [[0, 3], [1, 3]]);
      mark = h.events.length;
      await page.getByRole("button", { name: "Recent apps" }).click();
      await waitUntil("APP_SWITCH key", () => eventsSince(mark, "key").length >= 2);
      assert.deepEqual(eventsSince(mark, "key").map((e) => e.keycode), [187, 187]);
      mark = h.events.length;
      await page.getByRole("button", { name: /Back/ }).click();
      await waitUntil("BACK_OR_SCREEN_ON", () => eventsSince(mark, "back_or_screen_on").length >= 2);
      assert.deepEqual(eventsSince(mark, "back_or_screen_on").map((e) => e.action), [0, 1]);
      for (const [keycode, label] of [[25, "Vol −"], [24, "Vol +"], [26, "Power"]] as const) {
        mark = h.events.length;
        await page.locator(`button[data-keycode="${keycode}"]`).click();
        await waitUntil(`${label} key`, () => eventsSince(mark, "key").length >= 2);
        assert.deepEqual(eventsSince(mark, "key").map((e) => [e.action, e.keycode]), [[0, keycode], [1, keycode]], label);
      }

      // Text box: one UTF-8 text injection.
      mark = h.events.length;
      assert.equal(await page.locator("#text-form").isVisible(), false);
      await page.click("#type-btn");
      await page.fill("#text-input", "héllo wörld 你好");
      await page.click("#text-send");
      await waitUntil("text injection", () => eventsSince(mark, "text").length >= 1);
      assert.equal(eventsSince(mark, "text")[0]!.text, "héllo wörld 你好");
      assert.equal(await page.inputValue("#text-input"), "");
      // Longer than one 300-byte text record: split on code points, in order.
      const long = "你好".repeat(60) + "!"; // 361 UTF-8 bytes
      mark = h.events.length;
      await page.fill("#text-input", long);
      await page.click("#text-send");
      await waitUntil("chunked text", () => eventsSince(mark, "text").map((e) => e.text).join("") === long);
      const chunks = eventsSince(mark, "text").map((e) => e.text!);
      assert.ok(chunks.length >= 2, `expected >= 2 text records, got ${chunks.length}`);
      for (const c of chunks) assert.ok(Buffer.byteLength(c, "utf8") <= 300, `chunk of ${Buffer.byteLength(c, "utf8")} bytes`);

      // Closing the composer hands the keyboard back to the device.
      await page.press("#text-input", "Escape");
      assert.equal(await page.locator("#text-form").isVisible(), false);
      assert.equal(await page.evaluate(() => document.activeElement?.id), "screen-mount");

      // Clicking the screen focuses it; keys then go to the device.
      const box = (await page.locator("#screen-display").boundingBox())!;
      mark = h.events.length;
      await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
      await waitUntil("touch down+up", () => eventsSince(mark, "touch").length >= 2);
      mark = h.events.length;
      await page.keyboard.press("Enter");
      await page.keyboard.press("Shift+ArrowLeft");
      await page.keyboard.type("a");
      await waitUntil("keyboard input", () => eventsSince(mark, "key").length >= 4 && eventsSince(mark, "text").length >= 1);
      assert.deepEqual(
        eventsSince(mark, "key").map((e) => [e.action, e.keycode, e.meta_state]),
        [[0, 66, 0], [1, 66, 0], [0, 21, 1], [1, 21, 1]],
      );
      assert.equal(eventsSince(mark, "text")[0]!.text, "a");

      // Tab and Shift+Tab leave the screen (keyboard users are never trapped)
      // and send nothing to the device.
      await page.locator("#screen-mount").focus();
      mark = h.events.length;
      await page.keyboard.press("Tab");
      assert.notEqual(await page.evaluate(() => document.activeElement?.id), "screen-mount");
      await page.locator("#screen-mount").focus();
      await page.keyboard.press("Shift+Tab");
      assert.notEqual(await page.evaluate(() => document.activeElement?.id), "screen-mount");
      await new Promise((r) => setTimeout(r, 200));
      assert.deepEqual(h.events.slice(mark).filter((e) => INPUT_EVENTS.has(e.event)), []);

      // Wheel down over the screen scrolls content (negative vertical axis).
      mark = h.events.length;
      await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
      await page.mouse.wheel(0, 200);
      await waitUntil("scroll", () => eventsSince(mark, "scroll").length >= 1);
      const sc = eventsSince(mark, "scroll")[0]!;
      assert.ok(sc.v_scroll! < 0 && sc.h_scroll === 0, `unexpected scroll ${JSON.stringify(sc)}`);
      assert.ok(Math.abs(sc.x - 160) <= 2 && Math.abs(sc.y - 120) <= 2, `scroll at ${sc.x},${sc.y}`);
      assert.equal(await page.locator("#notice").textContent(), "");

      // Rotation: the device swaps to portrait; the page relayouts from the new hello.
      fs.writeFileSync(rotateFile, "");
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.orientation === "portrait", null, {
        timeout: 10_000,
      });
      const rotated = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(rotated.hello?.width, 240);
      assert.equal(rotated.hello?.height, 320);
      const pbox = (await page.locator("#screen-display").boundingBox())!;
      assert.ok(pbox.height > pbox.width, `portrait display box ${pbox.width}x${pbox.height}`);
      assert.ok(Math.abs(pbox.width / pbox.height - 0.75) < 0.02, `aspect ${pbox.width}x${pbox.height}`);
      // Touch after rotation uses the new geometry.
      mark = h.events.length;
      await page.mouse.click(pbox.x + pbox.width / 2, pbox.y + pbox.height / 2);
      await waitUntil("post-rotation touch", () => eventsSince(mark, "touch").length >= 2);
      const t0 = eventsSince(mark, "touch")[0]!;
      assert.deepEqual([t0.width, t0.height], [240, 320]);

      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) await harness.stop();
      fs.rmSync(rotateDir, { recursive: true, force: true });
    }
  },
);

test(
  "screen ui shell shows a view-rights session read-only and sends no input",
  { timeout: 45_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("view");
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      const { page, pageErrors } = await openShellPage(browser, ui.info.url);
      assert.equal(await page.locator("#screen-app").getAttribute("data-rights"), "view");
      assert.equal(await page.locator("#rights-badge").isVisible(), true);
      assert.equal(await page.locator("#rights-text").textContent(), "View only");
      assert.equal(await page.locator("#controls").isVisible(), false);

      const box = (await page.locator("#screen-display").boundingBox())!;
      await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
      await page.keyboard.press("Enter");
      await page.keyboard.type("x");
      await page.mouse.wheel(0, 200);
      await new Promise((r) => setTimeout(r, 500));
      assert.deepEqual(harness.events.filter((e) => INPUT_EVENTS.has(e.event)), []);
      // Nothing was sent, so nothing was refused either.
      const st = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(st.lastInputAck, null);
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) await harness.stop();
    }
  },
);

test(
  "screen ui shell shows the lease countdown and releases the lease after confirmation",
  { timeout: 45_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact");
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: harness.ready.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "90",
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      const rl = readline.createInterface({ input: ph.stdout! });
      rl.on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);

      browser = await chromium.launch({ headless: true });
      const { page, pageErrors } = await openShellPage(browser, url);
      await page.waitForFunction(() => /^1:[0-3]\d$/.test(document.getElementById("countdown-value")?.textContent ?? ""));
      // Under two minutes left: the countdown is flagged.
      assert.equal(await page.locator("#countdown.low").count(), 1);
      // The lease's zero-secret link telemetry from /api/state.
      assert.equal(await page.locator("#link-state").textContent(), "112 ms");
      assert.equal(await page.locator("#link-state").isVisible(), true);
      assert.equal(await page.locator("#fact-path").textContent(), "Through the relay service");
      assert.equal(await page.locator("#fact-history").textContent(), "reconnected 1×");
      const release = page.locator("#release-btn");
      assert.equal(await release.isVisible(), true);
      assert.equal(await release.isEnabled(), true);

      // Dismissing the confirmation releases nothing: the button first, then
      // Escape. Focus opens on the harmless answer.
      const popover = page.locator("#release-pop");
      await release.click();
      assert.equal(await popover.isVisible(), true);
      assert.equal(await page.evaluate(() => document.activeElement?.id), "release-cancel");
      await page.click("#release-cancel");
      assert.equal(await popover.isVisible(), false);
      await release.click();
      await page.keyboard.press("Escape");
      assert.equal(await popover.isVisible(), false);
      await new Promise((r) => setTimeout(r, 300));
      assert.equal(lines.filter((l) => l === "DS_UI_EVENT=release").length, 0);

      await release.click();
      await page.click("#release-confirm");
      await waitUntil("release call", () => lines.includes("DS_UI_EVENT=release"));
      await page.waitForFunction(() => document.getElementById("overlay-title")?.textContent === "Device returned");
      assert.equal(await popover.isVisible(), false);
      assert.equal(await release.isVisible(), false);
      assert.equal(await page.locator("#countdown-value").textContent(), "");
      assert.equal(await page.locator("#link-state").textContent(), "Details");
      assert.equal(await page.locator("#controls").isVisible(), false);
      assert.equal(await page.locator("#controls .ctl").first().isDisabled(), true);
      assert.equal(lines.filter((l) => l === "DS_UI_EVENT=release").length, 1);
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) {
        const exited = new Promise((r) => pageHarness!.once("exit", r));
        pageHarness.kill("SIGTERM");
        await exited;
      }
      if (harness) await harness.stop();
    }
  },
);

test(
  "screen ui shell re-reads the link after a carrier change even when the first read is still cached",
  { timeout: 45_000 },
  async () => {
    // A fake screen.sock that sends a Hello, then the carrier statuses the
    // test pushes; the page harness serves a borrow-like link that flips
    // when flipFile exists and is re-read at most once per second.
    const dir = fs.mkdtempSync(path.join("/tmp", "ds-sb-link-"));
    const sock = path.join(dir, "s.sock");
    const flipFile = path.join(dir, "flip");
    const conns: net.Socket[] = [];
    const server = net.createServer((c) => {
      conns.push(c);
      c.on("error", () => {});
      c.write(
        encodeHelloRecord({ protocol: WIRE_PROTOCOL, rights: "interact", codec: "h264", platform: "android", device_kind: "physical", epoch: 1, width: 320, height: 640, stream_gen: "1" }),
      );
    });
    await new Promise<void>((r) => server.listen(sock, r));
    const status = (state: string) => {
      for (const c of conns) c.write(encodeStatusRecord({ state, path: state === "live" ? "relay" : "direct_lan" }));
    };
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;
    try {
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: sock,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "900",
          DEVICE_SLOT_SCREENUI_HARNESS_LINK_FLIP_FILE: flipFile,
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      readline.createInterface({ input: ph.stdout! }).on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);
      browser = await chromium.launch({ headless: true });
      const { page, pageErrors } = await openShellPage(browser, url);
      await page.waitForFunction(
        () =>
          document.getElementById("link-state")?.textContent === "Paused" &&
          (document.getElementById("fact-path")?.textContent ?? "").startsWith("Direct, same network"),
      );
      await new Promise((r) => setTimeout(r, 1_300)); // the initial read's cache expired
      await waitUntil("a local connection", () => conns.length > 0, 10_000);
      status("reconnecting"); // read now: caches the reconnecting link
      await new Promise((r) => setTimeout(r, 200));
      fs.writeFileSync(flipFile, "");
      status("live"); // read within the cached second: still the old link
      const t0 = Date.now();
      await page.waitForFunction(
        () => (document.getElementById("fact-path")?.textContent ?? "").startsWith("Through the relay service"),
        undefined,
        { timeout: 4_000 },
      );
      assert.ok(Date.now() - t0 < 4_000, `link updated after ${Date.now() - t0} ms`);
      assert.equal(await page.locator("#link-state").textContent(), "112 ms");
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) {
        const exited = new Promise((r) => pageHarness!.once("exit", r));
        pageHarness.kill("SIGTERM");
        await exited;
      }
      for (const c of conns) c.destroy();
      await new Promise((r) => server.close(() => r(undefined)));
      fs.rmSync(dir, { recursive: true, force: true });
    }
  },
);

test(
  "screen ui shell re-reads the link when the carrier changed before its first state answer applied",
  { timeout: 45_000 },
  async () => {
    // codex-02 S2-1 round 2: the first /api/state answer (reconnecting on
    // direct_lan) is held while the link flips to relay and the live
    // status arrives; once that stale answer applies, the shell must still
    // read the new link instead of waiting for the 10 s poll.
    const dir = fs.mkdtempSync(path.join("/tmp", "ds-sb-link2-"));
    const sock = path.join(dir, "s.sock");
    const flipFile = path.join(dir, "flip");
    const conns: net.Socket[] = [];
    const server = net.createServer((c) => {
      conns.push(c);
      c.on("error", () => {});
      c.write(
        encodeHelloRecord({ protocol: WIRE_PROTOCOL, rights: "interact", codec: "h264", platform: "android", device_kind: "physical", epoch: 1, width: 320, height: 640, stream_gen: "1" }),
      );
    });
    await new Promise<void>((r) => server.listen(sock, r));
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;
    try {
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: sock,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "900",
          DEVICE_SLOT_SCREENUI_HARNESS_LINK_FLIP_FILE: flipFile,
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      readline.createInterface({ input: ph.stdout! }).on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);
      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 900, height: 600 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (e) => pageErrors.push(String(e)));
      let release!: () => void;
      const released = new Promise<void>((r) => (release = r));
      let held = false;
      let firstFetched = false;
      await page.route("**/api/state", async (route) => {
        if (held) return route.continue();
        held = true;
        const response = await route.fetch(); // reconnecting on direct_lan, now
        firstFetched = true;
        await released;
        await route.fulfill({ response });
      });
      await page.goto(url);
      await waitUntil("the first state answer fetched", () => firstFetched, 10_000);
      await waitUntil("a local connection", () => conns.length > 0, 10_000);
      fs.writeFileSync(flipFile, "");
      for (const c of conns) c.write(encodeStatusRecord({ state: "live", path: "relay" }));
      await new Promise((r) => setTimeout(r, 300)); // the shell observed the live status
      release();
      await page.waitForFunction(
        () => (document.getElementById("fact-path")?.textContent ?? "").startsWith("Through the relay service"),
        undefined,
        { timeout: 4_000 },
      );
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) {
        const exited = new Promise((r) => pageHarness!.once("exit", r));
        pageHarness.kill("SIGTERM");
        await exited;
      }
      for (const c of conns) c.destroy();
      await new Promise((r) => server.close(() => r(undefined)));
      fs.rmSync(dir, { recursive: true, force: true });
    }
  },
);

test(
  "screen ui page for a view-rights screen.sock sends no input when clicked",
  { timeout: 45_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("view");
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 640, height: 480 } });
      // Count every input record the page puts on the wire.
      let outgoingInputs = 0;
      page.on("websocket", (ws) => {
        ws.on("framesent", (f) => {
          const p = f.payload;
          const bytes = typeof p === "string" ? Buffer.from(p) : p;
          if (bytes.length >= 5 && bytes[4] === 0x03) outgoingInputs++;
        });
      });
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => window.__dsScreen?.getState().hello?.rights === "view", null, { timeout: 15_000 });
      await page.waitForSelector("#screen-display");
      const box = (await page.locator("#screen-display").boundingBox())!;
      await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
      await page.mouse.move(box.x + 10, box.y + 10);
      await new Promise((r) => setTimeout(r, 500));
      assert.equal(outgoingInputs, 0, "a view page must not send input records");
      const st = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(st.lastInputAck, null);
      assert.deepEqual(harness.events, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) await harness.stop();
    }
  },
);

test(
  "screen ui page stops polling and drops lease actions once screen ui exits",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact");
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: harness.ready.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "900",
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      readline.createInterface({ input: ph.stdout! }).on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);

      browser = await chromium.launch({ headless: true });
      const { page } = await openShellPage(browser, url);
      await page.waitForFunction(() => /^\d+:\d\d$/.test(document.getElementById("countdown-value")?.textContent ?? ""));
      assert.equal(await page.locator("#release-btn").isVisible(), true);

      // screen ui exits: the stream drops, the page checks the API once,
      // finds it gone, and stops polling with no stale lease actions left.
      const exited = new Promise((r) => ph.once("exit", r));
      ph.kill("SIGTERM");
      await exited;
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "ended");
      await page.waitForFunction(() => document.getElementById("countdown-value")?.textContent === "");
      assert.equal(await page.locator("#release-btn").isVisible(), false);
      let statePolls = 0;
      page.on("request", (req) => {
        if (new URL(req.url()).pathname === "/api/state") statePolls++;
      });
      await new Promise((r) => setTimeout(r, 11_000)); // longer than one poll interval
      assert.equal(statePolls, 0, "the page kept polling a screen ui that has exited");
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) pageHarness.kill("SIGKILL");
      if (harness) await harness.stop();
    }
  },
);

test(
  "a state poll whose body arrives after screen ui exits does not restore lease actions",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact");
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: harness.ready.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "900",
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      readline.createInterface({ input: ph.stdout! }).on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);

      browser = await chromium.launch({ headless: true });
      const context = await browser.newContext({ viewport: { width: 900, height: 600 } });
      await context.addInitScript(enablePixelProbes);
      // Once armed, the next /api/state response gets its headers at once but
      // its body only when the test releases it (a poll stuck in res.json()).
      await context.addInitScript(() => {
        const realFetch = window.fetch.bind(window);
        const w = window as unknown as { __holdState?: boolean; __releaseStateBody?: () => void };
        window.fetch = async (input: RequestInfo | URL, init?: RequestInit) => {
          const res = await realFetch(input, init);
          const path = new URL(String(input instanceof Request ? input.url : input), location.href).pathname;
          if (path !== "/api/state" || !w.__holdState) return res;
          w.__holdState = false;
          const body = new Uint8Array(await res.arrayBuffer());
          const stream = new ReadableStream<Uint8Array>({
            start(c) {
              w.__releaseStateBody = () => {
                c.enqueue(body);
                c.close();
              };
            },
          });
          return new Response(stream, { status: res.status, headers: res.headers });
        };
      });
      const page = await context.newPage();
      await page.goto(url, { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => /^\d+:\d\d$/.test(document.getElementById("countdown-value")?.textContent ?? ""), null, {
        timeout: 15_000,
      });
      await page.evaluate(() => {
        (window as unknown as { __holdState: boolean }).__holdState = true;
      });
      // The next scheduled poll (<= 10 s) gets stuck in res.json().
      await page.waitForFunction(() => typeof (window as unknown as { __releaseStateBody?: unknown }).__releaseStateBody === "function", null, {
        timeout: 15_000,
      });

      const exited = new Promise((r) => ph.once("exit", r));
      ph.kill("SIGTERM");
      await exited;
      await page.waitForFunction(() => document.getElementById("countdown-value")?.textContent === "");
      assert.equal(await page.locator("#release-btn").isVisible(), false);

      // The stale body now arrives: it must not bring the lease back.
      await page.evaluate(() => (window as unknown as { __releaseStateBody: () => void }).__releaseStateBody());
      await new Promise((r) => setTimeout(r, 500));
      assert.equal(await page.locator("#countdown-value").textContent(), "");
      assert.equal(await page.locator("#release-btn").isVisible(), false);
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) pageHarness.kill("SIGKILL");
      if (harness) await harness.stop();
    }
  },
);

test(
  "ScreenConsumer performs zero GPU->CPU pixel readbacks during normal streaming and lazily samples 1x1 on getState()/samplePixel()",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness("interact");
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      const context = await browser.newContext({ viewport: { width: 640, height: 480 } });
      await context.addInitScript(enablePixelProbes);

      await context.addInitScript(() => {
        const w = window as unknown as {
          __readbackProbe: {
            drawCalls: number;
            getImageDataCalls: number;
            canvasSizes: string[];
            drawArgsLengths: number[];
            imageDataRects: Array<[number, number, number, number]>;
          };
        };
        w.__readbackProbe = {
          drawCalls: 0,
          getImageDataCalls: 0,
          canvasSizes: [],
          drawArgsLengths: [],
          imageDataRects: [],
        };
        const origDraw = CanvasRenderingContext2D.prototype.drawImage;
        CanvasRenderingContext2D.prototype.drawImage = function (...args: unknown[]) {
          w.__readbackProbe.drawCalls++;
          w.__readbackProbe.canvasSizes.push(`${this.canvas.width}x${this.canvas.height}`);
          w.__readbackProbe.drawArgsLengths.push(args.length);
          return (origDraw as (...a: unknown[]) => void).apply(this, args);
        };
        const origGet = CanvasRenderingContext2D.prototype.getImageData;
        CanvasRenderingContext2D.prototype.getImageData = function (
          sx: number,
          sy: number,
          sw: number,
          sh: number,
          settings?: ImageDataSettings,
        ) {
          w.__readbackProbe.getImageDataCalls++;
          w.__readbackProbe.imageDataRects.push([sx, sy, sw, sh]);
          return origGet.call(this, sx, sy, sw, sh, settings);
        };
      });

      const page = await context.newPage();
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });

      // Wait for live stream and >= 10 rendered video frames WITHOUT calling getState() or waitForPixelMarker().
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live", null, {
        timeout: 15_000,
      });
      await page.evaluate(async () => {
        const video = document.querySelector<HTMLVideoElement>("video#screen-display");
        if (!video) throw new Error("expected <video id='screen-display'>");
        await new Promise<void>((resolve, reject) => {
          const timer = window.setTimeout(() => reject(new Error("timed out waiting for 10 rVFC frames")), 10_000);
          let seen = 0;
          const step = () => {
            if (video.readyState >= 2 && video.videoWidth > 0) seen++;
            if (seen >= 10) {
              window.clearTimeout(timer);
              resolve();
              return;
            }
            video.requestVideoFrameCallback(step);
          };
          video.requestVideoFrameCallback(step);
        });
      });

      type ProbeStats = {
        drawCalls: number;
        getImageDataCalls: number;
        canvasSizes: string[];
        drawArgsLengths: number[];
        imageDataRects: Array<[number, number, number, number]>;
      };
      const beforeGetState = (await page.evaluate(
        () => (window as unknown as { __readbackProbe: ProbeStats }).__readbackProbe,
      )) as ProbeStats;

      assert.equal(beforeGetState.drawCalls, 0, "normal human streaming must execute zero drawImage calls");
      assert.equal(beforeGetState.getImageDataCalls, 0, "normal human streaming must execute zero getImageData readbacks");

      // Calling getState() lazily performs a single 1x1 pixel readback and returns accurate RGB.
      const st = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.ok(st.lastFramePresentedAt !== null, "expected lastFramePresentedAt populated while idle");
      assert.ok(
        st.lastPixelRGB && st.lastPixelRGB[0] >= 160 && st.lastPixelRGB[1] <= 90 && st.lastPixelRGB[2] <= 90,
        `expected lazy getState() red pixel, got ${JSON.stringify(st.lastPixelRGB)}`,
      );

      const afterGetState = (await page.evaluate(
        () => (window as unknown as { __readbackProbe: ProbeStats }).__readbackProbe,
      )) as ProbeStats;
      assert.equal(afterGetState.drawCalls, 1, "getState() should trigger exactly 1 lazy drawImage");
      assert.equal(afterGetState.getImageDataCalls, 1, "getState() should trigger exactly 1 lazy getImageData");
      assert.deepEqual(afterGetState.canvasSizes, ["1x1"], "probe canvas must remain permanently 1x1");
      assert.deepEqual(afterGetState.drawArgsLengths, [9], "samplePixel must use 9-arg single-pixel drawImage");
      assert.deepEqual(afterGetState.imageDataRects, [[0, 0, 1, 1]], "samplePixel must read 1x1 at (0,0)");
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) assert.equal(await harness.stop(), 0);
    }
  },
);

test(
  "ScreenConsumer bootstrapStream sends stream immediately without waiting for echo RTT and reports credit rtt_ms once echo replies",
  { timeout: 30_000 },
  async () => {
    const assetsDir = path.join(REPO_ROOT, "internal", "screenui", "assets");
    const indexHtml = fs.readFileSync(path.join(assetsDir, "index.html"));
    const appCss = fs.readFileSync(path.join(assetsDir, "app.css"));
    const appJs = fs.readFileSync(path.join(assetsDir, "app.js"));

    const vectorFile = JSON.parse(fs.readFileSync(VECTORS_PATH, "utf8")) as {
      valid_records: Array<{ name: string; wire_hex: string }>;
    };
    const keyframeWire = Buffer.from(
      vectorFile.valid_records.find((v) => v.name === "video_keyframe_with_prepended_config")!.wire_hex,
      "hex",
    );
    const decodedKeyframe = decodeRecord(decodeRawRecord(new Uint8Array(keyframeWire), 0).record);
    assert.equal(decodedKeyframe.kind, "video");
    const keyframeAnnexB = decodedKeyframe.value.annexb;

    const ONE_WAY_DELAY_MS = 110; // ~220ms simulated WAN RTT
    const expectedBoot = "b".repeat(43);
    const expectedToken = "t".repeat(43);

    const receivedControls: Array<{ atMs: number; msg: ControlMessage }> = [];
    let helloSentAtMs = 0;

    let interruptNextEcho = false;

    const server = http.createServer((req, res) => {
      const url = new URL(req.url ?? "/", "http://127.0.0.1");
      if (req.method === "GET" && url.pathname === "/") {
        res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
        res.end(indexHtml);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.css") {
        res.writeHead(200, { "Content-Type": "text/css; charset=utf-8" });
        res.end(appCss);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.js") {
        res.writeHead(200, { "Content-Type": "text/javascript; charset=utf-8" });
        res.end(appJs);
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/session") {
        let body = "";
        req.on("data", (c) => (body += String(c)));
        req.on("end", () => {
          const parsed = JSON.parse(body || "{}") as { boot?: string };
          if (parsed.boot !== expectedBoot) {
            res.writeHead(401, { "Content-Type": "application/json" });
            res.end(JSON.stringify({ error: "bad boot" }));
            return;
          }
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ token: expectedToken }));
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/api/state") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ now_unix: Math.floor(Date.now() / 1000), released: false }));
        return;
      }
      res.writeHead(404);
      res.end();
    });

    const wss = new WebSocketServer({
      server,
      path: "/ws",
      handleProtocols: (protocols) => (protocols.has(WS_SUBPROTOCOL) ? WS_SUBPROTOCOL : false),
    });

    const timers = new Set<NodeJS.Timeout>();
    const schedule = (ms: number, fn: () => void) => {
      const t = setTimeout(() => {
        timers.delete(t);
        fn();
      }, ms);
      timers.add(t);
    };

    let creditResolved: ((msg: ControlMessage) => void) | null = null;
    const creditPromise = new Promise<ControlMessage>((resolve) => {
      creditResolved = resolve;
    });

    wss.on("connection", (ws) => {
      helloSentAtMs = performance.now();
      schedule(ONE_WAY_DELAY_MS, () => {
        if (ws.readyState !== WebSocket.OPEN) return;
        ws.send(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "interact",
            codec: "h264",
            platform: "android",
            device_kind: "physical",
            epoch: 1,
            width: 320,
            height: 240,
            device_name: "WAN_Sim_Phone",
            initial_credits: 16,
          }),
        );
      });

      ws.on("message", (raw) => {
        const buf = Buffer.isBuffer(raw) ? raw : Buffer.from(raw as ArrayBuffer);
        // Simulate c2h one-way network propagation delay.
        schedule(ONE_WAY_DELAY_MS, () => {
          const rec = decodeRecord(
            decodeRawRecord(new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength), 0).record,
          );
          if (rec.kind !== "control") return;
          receivedControls.push({ atMs: performance.now(), msg: rec.value });

          if (rec.value.op === "stream") {
            schedule(ONE_WAY_DELAY_MS, () => {
              if (ws.readyState !== WebSocket.OPEN) return;
              ws.send(
                encodeVideoRecord({
                  epoch: 1,
                  seq: 1n,
                  ptsUs: 1000n,
                  flags: FlagVideoKeyFrame,
                  captureAgeMs: 0,
                  annexb: keyframeAnnexB,
                }),
              );
            });
          } else if (rec.value.op === "echo" && rec.value.nonce !== undefined) {
            const nonce = rec.value.nonce;
            schedule(ONE_WAY_DELAY_MS, () => {
              if (ws.readyState !== WebSocket.OPEN) return;
              ws.send(encodeAckRecord({ ok: true, echo_nonce: nonce }));
            });
          } else if (rec.value.op === "credit" && rec.value.rtt_ms !== undefined) {
            creditResolved?.(rec.value);
          }
        });
      });
    });

    let browser: Browser | null = null;
    try {
      await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
      const addr = server.address();
      assert.ok(addr && typeof addr === "object");
      const url = `http://127.0.0.1:${addr.port}/#boot=${expectedBoot}`;

      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 640, height: 480 } });
      await page.goto(url, { waitUntil: "domcontentloaded" });

      // Wait for first video packet on the client and time it relative to Hello emission.
      await page.waitForFunction(() => (window.__dsScreen?.getState().videoPackets ?? 0) >= 1, null, {
        timeout: 10_000,
      });
      const firstVideoElapsedMs = performance.now() - helloSentAtMs;

      // Hello -> client (0.5 RTT) -> stream -> host (0.5 RTT) -> video -> client (0.5 RTT) = 1.5 RTT (~330ms).
      // The old 2.5-RTT path (echo first, then stream) took >= 550ms!
      assert.ok(
        firstVideoElapsedMs < ONE_WAY_DELAY_MS * 4.4,
        `expected 1-RTT post-Hello bootstrap (<${ONE_WAY_DELAY_MS * 4.4}ms), took ${firstVideoElapsedMs.toFixed(1)}ms`,
      );

      const creditMsg = await Promise.race([
        creditPromise,
        new Promise<ControlMessage>((_, reject) =>
          setTimeout(() => reject(new Error("timed out waiting for credit rtt_ms")), 5000),
        ),
      ]);

      assert.equal(receivedControls[0]?.msg.op, "stream", "op='stream' must arrive BEFORE echo round-trip");
      assert.equal(receivedControls[1]?.msg.op, "echo", "op='echo' must pipeline right behind op='stream'");
      assert.ok(
        Math.abs(receivedControls[1]!.atMs - receivedControls[0]!.atMs) < 50,
        "stream and echo must be sent in the same turn without 1-RTT serialization",
      );
      assert.ok(
        (creditMsg.rtt_ms ?? 0) >= ONE_WAY_DELAY_MS * 1.6,
        `expected reported credit rtt_ms >= ${ONE_WAY_DELAY_MS * 1.6}, got ${creditMsg.rtt_ms}`,
      );

      const st = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.ok((st.echoRttMs ?? 0) >= ONE_WAY_DELAY_MS * 1.6, `expected echoRttMs populated, got ${st.echoRttMs}`);
      assert.deepEqual(st.errors, []);

      // Verify terminal RecordEnd updates DOM synchronously without waiting on rAF.
      for (const client of wss.clients) {
        if (client.readyState === WebSocket.OPEN) {
          client.send(encodeEndRecord({ code: "preempted", message: "owner revoked" }));
        }
      }
      await waitUntil(
        "terminal preempted status",
        () => true,
      );
      await page.waitForFunction(
        () =>
          document.getElementById("conn-state")?.textContent === "Device taken back" &&
          document.getElementById("overlay-title")?.textContent === "Device taken back" &&
          (document.getElementById("screen-status")?.textContent ?? "").includes('"endCode":"preempted"'),
        null,
        { timeout: 5000 },
      );
    } finally {
      for (const t of timers) clearTimeout(t);
      timers.clear();
      if (browser) await browser.close();
      for (const c of wss.clients) c.terminate();
      await new Promise<void>((resolve) => wss.close(() => resolve()));
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  },
);

test(
  "ScreenConsumer drops sub-pixel click micro-jitter, coalesces 120Hz pointermove and wheel bursts per rAF, splits large wheel flicks within [-16,16], and cancels rAFs on close()",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness("interact");
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 900, height: 600 } });

      const sentInputs: InputMessage[] = [];
      page.on("websocket", (ws) => {
        ws.on("framesent", (f) => {
          const p = f.payload;
          const bytes = typeof p === "string" ? Buffer.from(p) : p;
          if (bytes.length >= 5 && bytes[4] === 0x03) {
            const rec = decodeRecord(
              decodeRawRecord(new Uint8Array(bytes.buffer, bytes.byteOffset, bytes.byteLength), 0).record,
            );
            if (rec.kind === "input") {
              sentInputs.push(rec.value);
            }
          }
        });
      });

      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live", null, {
        timeout: 15_000,
      });

      // 1. Jittered click: 8 sub-device-pixel moves + 1 move matching final pointerup point -> ONLY down + up (0 moves!).
      let mark = sentInputs.length;
      await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        // Display box is ~2x device 320x240, so +/-0.15 CSS px stays on the exact same rounded device pixel.
        const cx = r.left + r.width * 0.5;
        const cy = r.top + r.height * 0.5;
        const fire = (type: string, x: number, y: number, pointerId = 7) =>
          el.dispatchEvent(
            new PointerEvent(type, {
              bubbles: true,
              cancelable: true,
              pointerId,
              clientX: x,
              clientY: y,
              isPrimary: true,
            }),
          );
        fire("pointerdown", cx, cy);
        for (const [dx, dy] of [
          [0.05, -0.04],
          [-0.08, 0.06],
          [0.11, 0.02],
          [-0.03, -0.09],
          [0.07, 0.05],
          [-0.06, -0.02],
          [0.04, -0.05],
          [0.0, 0.0],
        ] as const) {
          fire("pointermove", cx + dx, cy + dy);
        }
        // Queue a pending move to (cx + 12, cy + 8), then release at that exact same point in the same frame:
        // redundant pending move must be dropped!
        fire("pointermove", cx + 12, cy + 8);
        fire("pointerup", cx + 12, cy + 8);
        await new Promise((res) => window.requestAnimationFrame(() => window.requestAnimationFrame(res)));
      });

      const jitterClickInputs = sentInputs.slice(mark);
      assert.deepEqual(
        jitterClickInputs.map((m) => m.action),
        ["down", "up"],
        `expected jittered click to send only [down, up], got ${util.inspect(jitterClickInputs)}`,
      );

      // 2. Pending move differing from pointerup / pointercancel flushes BEFORE up / cancel.
      mark = sentInputs.length;
      await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        const x0 = r.left + r.width * 0.25;
        const y0 = r.top + r.height * 0.25;
        const fire = (type: string, x: number, y: number, pointerId: number) =>
          el.dispatchEvent(
            new PointerEvent(type, {
              bubbles: true,
              cancelable: true,
              pointerId,
              clientX: x,
              clientY: y,
              isPrimary: true,
            }),
          );
        fire("pointerdown", x0, y0, 8);
        fire("pointermove", x0 + 30, y0 + 20, 8);
        fire("pointerup", x0 + 60, y0 + 40, 8);

        fire("pointerdown", x0, y0, 9);
        fire("pointermove", x0 + 25, y0 + 15, 9);
        fire("pointercancel", x0 + 50, y0 + 30, 9);
        await new Promise((res) => window.requestAnimationFrame(() => window.requestAnimationFrame(res)));
      });
      const distinctTailInputs = sentInputs.slice(mark);
      assert.deepEqual(
        distinctTailInputs.map((m) => `${m.pointer_id}:${m.action}`),
        ["8:down", "8:move", "8:up", "9:down", "9:move", "9:cancel"],
        `expected distinct pending move flushed before up/cancel, got ${util.inspect(distinctTailInputs)}`,
      );
      assert.ok(
        distinctTailInputs[1]!.x !== distinctTailInputs[2]!.x,
        "flushed move must carry intermediate point ahead of final up point",
      );

      // 3. 120Hz 60-event drag across 6 animation frames (10 moves per frame) coalesces 60 moves -> 6 moves!
      mark = sentInputs.length;
      await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        const startX = r.left + 20;
        const startY = r.top + 20;
        const stepX = (r.width - 40) / 60;
        const stepY = (r.height - 40) / 60;
        const fire = (type: string, x: number, y: number) =>
          el.dispatchEvent(
            new PointerEvent(type, {
              bubbles: true,
              cancelable: true,
              pointerId: 10,
              clientX: x,
              clientY: y,
              isPrimary: true,
            }),
          );
        fire("pointerdown", startX, startY);
        let idx = 0;
        for (let frame = 0; frame < 6; frame++) {
          for (let sub = 0; sub < 10; sub++) {
            idx++;
            fire("pointermove", startX + stepX * idx, startY + stepY * idx);
          }
          await new Promise((res) => window.requestAnimationFrame(res));
        }
        fire("pointerup", startX + stepX * 60, startY + stepY * 60);
        await new Promise((res) => window.requestAnimationFrame(res));
      });
      const dragInputs = sentInputs.slice(mark);
      const dragMoves = dragInputs.filter((m) => m.action === "move");
      assert.equal(dragInputs[0]?.action, "down");
      assert.equal(dragInputs[dragInputs.length - 1]?.action, "up");
      assert.equal(
        dragMoves.length,
        6,
        `expected 60 high-rate pointermoves over 6 rAFs to coalesce to 6 wire moves, got ${dragMoves.length}`,
      );
      assert.equal(dragInputs.length, 8, `expected 8 total wire records (down + 6 moves + up), got ${dragInputs.length}`);

      // 3b. A raw pointer update leaves at once, not at the next animation frame; a burst inside
      //     one send interval coalesces, and the pointermove that repeats the sent point adds nothing.
      mark = sentInputs.length;
      const rawSentSync = await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        const fire = (type: string, x: number, y: number) =>
          el.dispatchEvent(
            new PointerEvent(type, { bubbles: true, cancelable: true, pointerId: 11, clientX: x, clientY: y, isPrimary: true }),
          );
        const proto = WebSocket.prototype as unknown as { send: (data: unknown) => void };
        const send = proto.send;
        let sends = 0;
        proto.send = function (this: unknown, data: unknown) {
          sends++;
          send.call(this, data);
        };
        try {
          const x = r.left + r.width * 0.3;
          const y = r.top + r.height * 0.3;
          fire("pointerdown", x, y);
          await new Promise((res) => window.setTimeout(res, 30));
          sends = 0;
          fire("pointerrawupdate", x + 20, y + 10);
          const first = sends;
          for (let i = 1; i <= 5; i++) fire("pointerrawupdate", x + 20 + i * 4, y + 10);
          const burst = sends - first;
          fire("pointermove", x + 40, y + 10);
          await new Promise((res) => window.requestAnimationFrame(() => window.requestAnimationFrame(res)));
          fire("pointerup", x + 40, y + 10);
          return { first, burst };
        } finally {
          proto.send = send;
        }
      });
      assert.equal(rawSentSync.first, 1, "a raw pointer update must be sent synchronously");
      assert.equal(rawSentSync.burst, 0, "updates inside one send interval must coalesce");
      await page.waitForTimeout(50);
      assert.deepEqual(
        sentInputs.slice(mark).map((m) => m.action),
        ["down", "move", "move", "up"],
        "expected the immediate move plus one coalesced move",
      );

      // 3c. The same with the browser's own mouse input: Chromium fires pointerrawupdate on this page, a move
      //     leaves before the frame-aligned pointermove of the same input, and no point is sent twice.
      await page.evaluate(() => {
        const el = document.getElementById("screen-display")!;
        const w = window as unknown as { __moves: { raw: number[]; move: number[]; sent: number[] } };
        w.__moves = { raw: [], move: [], sent: [] };
        el.addEventListener("pointerrawupdate", () => w.__moves.raw.push(performance.now()), { capture: true });
        el.addEventListener("pointermove", () => w.__moves.move.push(performance.now()), { capture: true });
        const proto = WebSocket.prototype as unknown as { send: (data: unknown) => void };
        const send = proto.send;
        proto.send = function (this: unknown, data: unknown) {
          const bytes = data instanceof Uint8Array ? data : null;
          if (bytes && bytes[4] === 0x03) w.__moves.sent.push(performance.now());
          send.call(this, data);
        };
      });
      mark = sentInputs.length;
      const box = (await page.locator("#screen-display").boundingBox())!;
      const [mx, my] = [box.x + box.width * 0.3, box.y + box.height * 0.3];
      await page.mouse.move(mx, my);
      await page.mouse.down();
      for (let i = 1; i <= 20; i++) {
        await page.mouse.move(mx + i * 5, my + i * 3);
        await page.waitForTimeout(23);
      }
      await page.mouse.up();
      await page.waitForTimeout(100);
      const real = await page.evaluate(
        () => (window as unknown as { __moves: { raw: number[]; move: number[]; sent: number[] } }).__moves,
      );
      const realInputs = sentInputs.slice(mark);
      const realMoves = realInputs.filter((m) => m.action === "move");
      assert.ok(real.raw.length >= 20, `Chromium fired ${real.raw.length} pointerrawupdate events for 20 moves`);
      assert.equal(realInputs[0]?.action, "down");
      assert.equal(realInputs[realInputs.length - 1]?.action, "up");
      const points = realMoves.map((m) => `${m.x},${m.y}`);
      assert.equal(new Set(points).size, points.length, `a point was sent twice: ${points.join(" ")}`);
      assert.equal(realMoves.length, 20, "every spaced move must reach the wire once");
      // The k-th move record is the k-th input: its raw event sends it, its pointermove comes with the frame.
      const lead = real.move
        .slice(-20)
        .map((at, i) => at - real.sent[i + 1]!)
        .sort((x, y) => x - y);
      console.log(
        `raw move lead over the frame-aligned event: p50 ${lead[10]!.toFixed(1)} ms, p95 ${lead[18]!.toFixed(1)} ms`,
      );
      assert.ok(lead[0]! >= 0, `a move left after its frame-aligned event (${lead[0]} ms)`);

      // 4. Fast trackpad wheel burst: 10 wheel events x 240px = 2400px (-24 scroll units) in 1 frame
      //    coalesces into 2 wire scroll records [-16, -8] within [-16, 16] preserving exact -24 total delta!
      mark = sentInputs.length;
      await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        for (let i = 0; i < 10; i++) {
          el.dispatchEvent(
            new WheelEvent("wheel", {
              bubbles: true,
              cancelable: true,
              clientX: r.left + r.width * 0.5 + i,
              clientY: r.top + r.height * 0.5,
              deltaX: 0,
              deltaY: 240,
              deltaMode: WheelEvent.DOM_DELTA_PIXEL,
            }),
          );
        }
        await new Promise((res) => window.requestAnimationFrame(() => window.requestAnimationFrame(res)));
      });
      const wheelInputs = sentInputs.slice(mark).filter((m) => m.op === "scroll");
      assert.equal(wheelInputs.length, 2, `expected 2400px burst to split into 2 [-16,16] chunks, got ${util.inspect(wheelInputs)}`);
      assert.deepEqual(
        wheelInputs.map((m) => m.v_scroll),
        [-16, -8],
      );
      for (const w of wheelInputs) {
        assert.ok((w.v_scroll ?? 0) >= -16 && (w.v_scroll ?? 0) <= 16);
      }

      // Verify all input IDs sent across the entire session are strictly monotonic (+1).
      for (let i = 1; i < sentInputs.length; i++) {
        assert.equal(sentInputs[i]!.id, sentInputs[i - 1]!.id + 1n, "wire RecordInput.id must stay strictly +1 monotonic");
      }

      // 5. close() cancels pending move, wheel, and status rAFs so zero late frames escape after close().
      mark = sentInputs.length;
      await page.evaluate(async () => {
        const el = document.getElementById("screen-display")!;
        const r = el.getBoundingClientRect();
        el.dispatchEvent(
          new PointerEvent("pointerdown", {
            bubbles: true,
            cancelable: true,
            pointerId: 11,
            clientX: r.left + 10,
            clientY: r.top + 10,
          }),
        );
        el.dispatchEvent(
          new PointerEvent("pointermove", {
            bubbles: true,
            cancelable: true,
            pointerId: 11,
            clientX: r.left + 80,
            clientY: r.top + 80,
          }),
        );
        el.dispatchEvent(
          new WheelEvent("wheel", {
            bubbles: true,
            cancelable: true,
            clientX: r.left + 50,
            clientY: r.top + 50,
            deltaY: 300,
          }),
        );
        window.__dsScreen!.close();
        await new Promise((res) => window.requestAnimationFrame(() => window.requestAnimationFrame(res)));
      });
      const postCloseInputs = sentInputs.slice(mark);
      // Only the synchronous pointerdown before close() was sent; queued move & wheel rAFs were cancelled.
      assert.deepEqual(
        postCloseInputs.map((m) => `${m.op}:${m.action ?? ""}`),
        ["touch:down"],
        `expected queued move/wheel rAFs cancelled on close(), got ${util.inspect(postCloseInputs)}`,
      );
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) assert.equal(await harness.stop(), 0);
    }
  },
);

test(
  "screen ui recovers seamlessly on same-tab reload via sessionStorage while keeping new tabs unauthenticated and clearing stale tokens",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness();
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });

      const context = await browser.newContext({ viewport: { width: 640, height: 480 } });
      await context.addInitScript(enablePixelProbes);
      const page = await context.newPage();
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      // 1. First load exchanges #boot=, scrubs the hash, and streams Live video.
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      assert.equal(new URL(page.url()).hash, "");
      const initialObs = (await page.evaluate(async () => {
        const deadline = Date.now() + 15_000;
        while (!window.__dsScreen) {
          if (Date.now() > deadline) throw new Error("window.__dsScreen did not initialize");
          await new Promise((r) => setTimeout(r, 20));
        }
        return window.__dsScreen.waitForPixelMarker({ nx: 0.5, ny: 0.5, minR: 160, maxG: 90, maxB: 90 }, 15_000);
      })) as MarkerObservation;
      assert.ok(initialObs.rgb[0] >= 160, `expected initial red frame, got ${initialObs.rgb}`);
      assert.deepEqual(await context.cookies(), [], "screen ui must set zero cookies");

      // 2. Same-tab reload (Cmd+R) recovers Live video without re-minting #boot=.
      await page.reload({ waitUntil: "domcontentloaded" });
      assert.equal(new URL(page.url()).hash, "");
      const reloadObs = (await page.evaluate(async () => {
        const deadline = Date.now() + 15_000;
        while (!window.__dsScreen) {
          if (Date.now() > deadline) {
            throw new Error(`reload failed (status: ${document.getElementById("screen-status")?.textContent ?? ""})`);
          }
          await new Promise((r) => setTimeout(r, 20));
        }
        return window.__dsScreen.waitForPixelMarker({ nx: 0.5, ny: 0.5, minR: 160, maxG: 90, maxB: 90 }, 15_000);
      })) as MarkerObservation;
      assert.ok(reloadObs.rgb[0] >= 160, `expected red frame after reload, got ${reloadObs.rgb}`);
      const reloadState = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(reloadState.connected, true);

      // 3. A brand-new tab opening the scrubbed URL has no sessionStorage and stays unauthenticated.
      const otherTab = await context.newPage();
      await otherTab.goto(page.url(), { waitUntil: "domcontentloaded" });
      await otherTab.waitForFunction(
        () => (document.getElementById("screen-status")?.textContent ?? "").includes("already used"),
        { timeout: 10_000 },
      );
      const otherInitialized = await otherTab.evaluate(() => Boolean(window.__dsScreen));
      assert.equal(otherInitialized, false, "new tab must not inherit session from another tab");

      // 4. Stale/tampered sessionStorage token gets cleared on 401 and refuses connection.
      await page.evaluate(() => {
        window.sessionStorage.setItem("device-slot-screen-session", "stale-invalid-token");
      });
      await page.reload({ waitUntil: "domcontentloaded" });
      await page.waitForFunction(
        () => (document.getElementById("screen-status")?.textContent ?? "").includes("already used"),
        { timeout: 10_000 },
      );
      const clearedAfter401 = await page.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session"));
      assert.equal(clearedAfter401, null, "stale sessionStorage token must be cleared after 401");
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (ui) await ui.stop("SIGKILL");
      if (harness) assert.equal(await harness.stop(), 0);
    }
  },
);

/** Waits for the page's consumer and its first drawn frame. */
async function waitForFirstFrame(page: Page): Promise<void> {
  await page.evaluate(async () => {
    const deadline = Date.now() + 15_000;
    while (!window.__dsScreen || window.__dsScreen.getState().decodedFrames < 1) {
      if (Date.now() > deadline) {
        throw new Error(
          `no frame drawn (status: ${document.getElementById("screen-status")?.textContent ?? "<none>"})`,
        );
      }
      await new Promise((r) => setTimeout(r, 20));
    }
  });
}

/**
 * Counts every pixel readback API a page could use: production must make
 * zero calls (spec §12).
 */
function instrumentReadback(): void {
  const w = window as unknown as { __dsReadbacks: Record<string, number> };
  w.__dsReadbacks = {};
  const wrap = (proto: object | undefined, name: string, label: string) => {
    if (!proto) return;
    const orig = (proto as Record<string, unknown>)[name];
    if (typeof orig !== "function") return;
    (proto as Record<string, unknown>)[name] = function (this: unknown, ...args: unknown[]) {
      w.__dsReadbacks[label] = (w.__dsReadbacks[label] ?? 0) + 1;
      return (orig as (...a: unknown[]) => unknown).apply(this, args);
    };
  };
  wrap(globalThis.CanvasRenderingContext2D?.prototype, "getImageData", "2d.getImageData");
  wrap(globalThis.OffscreenCanvasRenderingContext2D?.prototype, "getImageData", "offscreen.getImageData");
  wrap(globalThis.WebGLRenderingContext?.prototype, "readPixels", "webgl.readPixels");
  wrap(globalThis.WebGL2RenderingContext?.prototype, "readPixels", "webgl2.readPixels");
  wrap(globalThis.VideoFrame?.prototype, "copyTo", "VideoFrame.copyTo");
  wrap(globalThis.HTMLCanvasElement?.prototype, "toDataURL", "canvas.toDataURL");
  wrap(globalThis.HTMLCanvasElement?.prototype, "toBlob", "canvas.toBlob");
  wrap(globalThis, "createImageBitmap", "createImageBitmap");
}

test(
  "idle input at 60 fps: the page presents the device cadence with no 250 ms credit floor, <=2 frames outstanding, and zero production readback",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact", { DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS: "16" });
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      // A production page: no pixel probes.
      const page = await browser.newPage({ viewport: { width: 640, height: 480 } });
      await page.addInitScript(instrumentReadback);
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page);
      await new Promise((r) => setTimeout(r, 1000)); // warm-up

      const s0 = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      const t0 = Date.now();
      await new Promise((r) => setTimeout(r, 4000));
      const s1 = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      const secs = (Date.now() - t0) / 1000;
      const packetsFps = (s1.videoPackets - s0.videoPackets) / secs;
      const drawnFps = (s1.decodedFrames - s0.decodedFrames) / secs;
      const presentedFps = (s1.videoFrameCallbacks - s0.videoFrameCallbacks) / secs;
      const readbacks = (await page.evaluate(
        () => (window as unknown as { __dsReadbacks: Record<string, number> }).__dsReadbacks,
      )) as Record<string, number>;
      console.log(
        JSON.stringify({
          e2e: "idle-input-60fps",
          packets_fps: Number(packetsFps.toFixed(1)),
          drawn_fps: Number(drawnFps.toFixed(1)),
          presented_fps: Number(presentedFps.toFixed(1)),
          decoder_max_queue: s1.decoderMaxQueue,
          decoder_max_pending: s1.decoderMaxPending,
          decoder_max_ingress: s1.decoderMaxIngress,
          frames_dropped: s1.framesDropped,
          frames_dropped_before_window: s0.framesDropped,
          keyframe_requests: s1.keyframeRequests,
          readbacks,
        }),
      );
      assert.equal(s1.pixelProbes, false, "a production page must not enable pixel probes");
      assert.deepEqual(readbacks, {}, `production page read pixels back: ${JSON.stringify(readbacks)}`);
      assert.equal(s1.lastPixelRGB, null);
      // The device emits ~60 fps (16 ms ticks). A 250 ms credit floor with a
      // 10..19 frame window caps delivery near 40 fps.
      assert.ok(packetsFps >= 54, `video packets ${packetsFps.toFixed(1)} fps < 54 (credit floor?)`);
      assert.ok(drawnFps >= 54, `drawn ${drawnFps.toFixed(1)} fps < 54`);
      assert.ok(presentedFps >= 45, `presented ${presentedFps.toFixed(1)} fps < 45`);
      assert.ok(
        s1.decoderMaxQueue >= 1 && s1.decoderMaxQueue <= 2,
        `decoder queue max ${s1.decoderMaxQueue}, want 1..2`,
      );
      assert.ok(s1.decoderMaxPending <= 2, `decoder pending max ${s1.decoderMaxPending} > 2 (spec §12: <= 2 outstanding)`);
      assert.ok(s1.decoderMaxIngress <= 120, `ingress max ${s1.decoderMaxIngress} > 120`);
      // From the page load on: an idle stream never drops a frame or asks
      // for a keyframe (the bootstrap replay waits in the bounded ingress).
      assert.equal(s1.framesDropped, 0, "an idle 60 fps stream drops nothing");
      assert.equal(s1.keyframeRequests, 0, "an idle 60 fps stream never asks for a keyframe");
      assert.deepEqual(s1.errors, []);
      assert.deepEqual(pageErrors, []);
    } finally {
      await Promise.allSettled([
        browser ? browser.close() : Promise.resolve(),
        ui ? ui.stop() : Promise.resolve(null),
      ]);
      if (harness) assert.equal(await harness.stop(), 0, "Go screen harness did not exit cleanly");
    }
  },
);


test(
  "a stalled tab applies backpressure (the host never streams the stall into the page) and resumes to live input-to-glass",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      harness = await startScreenHarness("interact", { DEVICE_SLOT_SCREEN_HARNESS_FRAME_MS: "16" });
      ui = await startScreenUI(harness.ready.socket);
      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 640, height: 480 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page);
      await new Promise((r) => setTimeout(r, 500));

      // Stall the tab's main thread for 3 s: it reads nothing and reports no
      // watermark meanwhile. The device keeps producing ~190 frames.
      const stall = (await page.evaluate(() => {
        const before = window.__dsScreen!.getState().videoPackets;
        const end = performance.now() + 3000;
        while (performance.now() < end) {
          // busy: a stalled tab
        }
        return before;
      })) as number;
      const resumedAt = Date.now();
      await new Promise((r) => setTimeout(r, 250));
      const afterBurst = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      const burst = afterBurst.videoPackets - stall;

      // Live again: a tap reaches the glass promptly after the resume.
      const box = await page.locator("#screen-display").boundingBox();
      assert.ok(box);
      const green = await armPostClickMarker(page, { maxR: 90, minG: 160, maxB: 90 }, 10_000);
      await page.mouse.click(box.x + box.width * 0.5, box.y + box.height * 0.5);
      const obs = await green();
      const resumeToGreenMs = Date.now() - resumedAt;
      const st = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      console.log(
        JSON.stringify({
          e2e: "stalled-tab-backpressure",
          stall_ms: 3000,
          packets_in_first_250ms_after_resume: burst,
          pointer_to_displayed_ms: Number(obs.pointerToDisplayedMs?.toFixed(1)),
          resume_to_green_ms: resumeToGreenMs,
          decoder_max_queue: st.decoderMaxQueue,
          decoder_max_pending: st.decoderMaxPending,
          decoder_max_ingress: st.decoderMaxIngress,
          frames_dropped: st.framesDropped,
          keyframe_requests: st.keyframeRequests,
        }),
      );
      // Without backpressure the whole stall (~190 frames) would be queued
      // for the page; the credit window bounds it to about one window plus
      // the live frames of the 250 ms after the resume.
      assert.ok(burst <= 80, `${burst} video packets reached the page right after a 3 s stall (no backpressure?)`);
      assert.ok(st.decoderMaxQueue <= 2, `decoder queue max ${st.decoderMaxQueue} > 2`);
      assert.ok(st.decoderMaxPending <= 4, `decoder pending max ${st.decoderMaxPending} > 4`);
      assert.ok(
        obs.pointerToDisplayedMs !== null && obs.pointerToDisplayedMs < 1000,
        `tap-to-visible after the resume ${obs.pointerToDisplayedMs} ms`,
      );
      assert.deepEqual(st.errors, []);
      assert.deepEqual(pageErrors, []);
    } finally {
      await Promise.allSettled([
        browser ? browser.close() : Promise.resolve(),
        ui ? ui.stop() : Promise.resolve(null),
      ]);
      if (harness) assert.equal(await harness.stop(), 0, "Go screen harness did not exit cleanly");
    }
  },
);

// Real valid 160x120 red and 120x160 green baseline JPEGs for matrix row M4.
const M4_RED_JPEG_HEX =
  "ffd8ffdb0084000a07070807060a0808080b0a0a0b0e18100e0d0d0e1d15161118231f2524221f2221262b372f26293429212230413134393b3e3e3e252e4449433c48373d3e3b010a0b0b0e0d0e1c10101c3b2822283b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3bffc0001108007800a003012200021101031101ffc401a20000010501010101010100000000000000000102030405060708090a0b100002010303020403050504040000017d01020300041105122131410613516107227114328191a1082342b1c11552d1f02433627282090a161718191a25262728292a3435363738393a434445464748494a535455565758595a636465666768696a737475767778797a838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9bac2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae1e2e3e4e5e6e7e8e9eaf1f2f3f4f5f6f7f8f9fa0100030101010101010101010000000000000102030405060708090a0b1100020102040403040705040400010277000102031104052131061241510761711322328108144291a1b1c109233352f0156272d10a162434e125f11718191a262728292a35363738393a434445464748494a535455565758595a636465666768696a737475767778797a82838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9bac2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae2e3e4e5e6e7e8e9eaf2f3f4f5f6f7f8f9faffda000c03010002110311003f00e768a28af0cfd4828a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a0028a28a00fffd9";
const M4_GREEN_JPEG_HEX =
  "ffd8ffdb0084000a07070807060a0808080b0a0a0b0e18100e0d0d0e1d15161118231f2524221f2221262b372f26293429212230413134393b3e3e3e252e4449433c48373d3e3b010a0b0b0e0d0e1c10101c3b2822283b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3b3bffc000110800a0007803012200021101031101ffc401a20000010501010101010100000000000000000102030405060708090a0b100002010303020403050504040000017d01020300041105122131410613516107227114328191a1082342b1c11552d1f02433627282090a161718191a25262728292a3435363738393a434445464748494a535455565758595a636465666768696a737475767778797a838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9bac2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae1e2e3e4e5e6e7e8e9eaf1f2f3f4f5f6f7f8f9fa0100030101010101010101010000000000000102030405060708090a0b1100020102040403040705040400010277000102031104052131061241510761711322328108144291a1b1c109233352f0156272d10a162434e125f11718191a262728292a35363738393a434445464748494a535455565758595a636465666768696a737475767778797a82838485868788898a92939495969798999aa2a3a4a5a6a7a8a9aab2b3b4b5b6b7b8b9bac2c3c4c5c6c7c8c9cad2d3d4d5d6d7d8d9dae2e3e4e5e6e7e8e9eaf2f3f4f5f6f7f8f9faffda000c03010002110311003f00bd451457c49f9d051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451400514514005145140051451401fffd9";

test(
  "matrix row M4: screen/2 MJPEG lazy Canvas2D renderer (<=1 createImageBitmap in flight, bitmap.close(), zero readback, zero CSP violations)",
  { timeout: 45_000 },
  async () => {
    const dir = fs.mkdtempSync(path.join("/tmp", "ds-m4-mjpeg-"));
    const sock = path.join(dir, "screen.sock");
    const redJPEG = Uint8Array.from(Buffer.from(M4_RED_JPEG_HEX, "hex"));
    const greenJPEG = Uint8Array.from(Buffer.from(M4_GREEN_JPEG_HEX, "hex"));
    const receivedInputs: Array<Record<string, unknown>> = [];
    const conns: net.Socket[] = [];
    let sendHelloFn: (() => void) | null = null;
    let sendRotateFn: (() => void) | null = null;
    let sendGenCutFn: (() => void) | null = null;

    let connIdx = 0;
    const mjpegHello1 = encodeHelloRecord({
      protocol: WIRE_PROTOCOL,
      rights: "interact",
      codec: "mjpeg",
      platform: "ios",
      device_kind: "simulator",
      input: ["tap", "swipe", "long_press", "text", "home", "volume_up", "volume_down", "lock"],
      epoch: 1,
      width: 160,
      height: 120,
      device_name: "iPhone 17 Pro",
      initial_credits: 8,
      stream_gen: "1",
    });

    const server = net.createServer((c) => {
      connIdx++;
      conns.push(c);
      c.on("error", () => {});
      // Connection #1 is `device-slot screen ui`'s startup probe (reads Hello and closes).
      if (connIdx === 1) {
        c.write(mjpegHello1);
        return;
      }
      const reader = new RecordFrameReader();
      let seq = 0n;
      let epoch = 1;

      // Send booting status BEFORE initial Hello on the browser's /ws connection
      // so the test witnesses lazy unmounted renderer + booting status display!
      c.write(encodeStatusRecord({ state: "booting", boot_phase: "migration" }));

      sendHelloFn = () => {
        c.write(mjpegHello1);
        c.write(encodeStatusRecord({ state: "live", path: "direct_lan" }));
      };

      sendRotateFn = () => {
        epoch = 2;
        c.write(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "interact",
            codec: "mjpeg",
            platform: "ios",
            device_kind: "simulator",
            input: ["tap", "swipe", "long_press", "text", "home", "volume_up", "volume_down", "lock"],
            epoch: 2,
            width: 120,
            height: 160,
            device_name: "iPhone 17 Pro",
            initial_credits: 8,
            stream_gen: "1",
          }),
        );
        // Send a stale epoch-1 frame followed by valid epoch-2 green frames.
        c.write(
          encodeVideoRecord({
            epoch: 1,
            seq: ++seq,
            ptsUs: seq * 33_000n,
            flags: FlagVideoKeyFrame,
            captureAgeMs: 5,
            annexb: redJPEG,
          }),
        );
        for (let i = 0; i < 3; i++) {
          c.write(
            encodeVideoRecord({
              epoch: 2,
              seq: ++seq,
              ptsUs: seq * 33_000n,
              flags: FlagVideoKeyFrame,
              captureAgeMs: 4,
              annexb: greenJPEG,
            }),
          );
        }
      };

      // S2-3: emit a gen-1 frame (which the page's spy holds in flight), then
      // immediately emit a stream_gen="2" Hello + gen-2 frame before gen-1 settles!
      sendGenCutFn = () => {
        c.write(
          encodeVideoRecord({
            epoch: 2,
            seq: ++seq,
            ptsUs: seq * 33_000n,
            flags: FlagVideoKeyFrame,
            captureAgeMs: 2,
            annexb: redJPEG,
          }),
        );
        c.write(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "interact",
            codec: "mjpeg",
            platform: "ios",
            device_kind: "simulator",
            input: ["tap", "swipe", "long_press", "text", "home", "volume_up", "volume_down", "lock"],
            epoch: 1,
            width: 160,
            height: 120,
            device_name: "iPhone 17 Pro",
            initial_credits: 8,
            stream_gen: "2",
          }),
        );
        c.write(
          encodeVideoRecord({
            epoch: 1,
            seq: 1n,
            ptsUs: 33_000n,
            flags: FlagVideoKeyFrame,
            captureAgeMs: 2,
            annexb: greenJPEG,
          }),
        );
      };

      c.on("data", (chunk) => {
        for (const rec of reader.push(new Uint8Array(chunk))) {
          const decoded = decodeRecord(rec);
          if (decoded.kind === "control") {
            if (decoded.value.op === "echo") {
              c.write(encodeAckRecord({ ok: true, echo_nonce: decoded.value.nonce }));
            } else if (decoded.value.op === "stream") {
              // Burst 6 frames immediately to exercise <=1 createImageBitmap in-flight & latest-pending slot.
              for (let i = 0; i < 6; i++) {
                c.write(
                  encodeVideoRecord({
                    epoch,
                    seq: ++seq,
                    ptsUs: seq * 33_000n,
                    flags: FlagVideoKeyFrame,
                    captureAgeMs: 3,
                    annexb: redJPEG,
                  }),
                );
              }
            }
          } else if (decoded.kind === "input") {
            receivedInputs.push({ op: decoded.value.op, action: decoded.value.action, x: decoded.value.x, y: decoded.value.y });
            c.write(encodeAckRecord({ id: decoded.value.id, ok: true }));
          }
        }
      });
    });
    await new Promise<void>((r) => server.listen(sock, r));

    let ui: RunningScreenUI | null = null;
    let browser: Browser | null = null;
    try {
      ui = await startScreenUI(sock);
      browser = await chromium.launch({ headless: true });
      // Production page (NO __dsScreenProbes) so readback MUST be strictly zero!
      const page = await browser.newPage({ viewport: { width: 800, height: 600 } });
      await page.addInitScript(() => {
        const w = window as unknown as {
          __dsCspViolations: string[];
          __dsVideoDecoderConstructed: number;
          __dsCanvas2dOpts: unknown[];
          __dsBitmapCalls: number;
          __dsBitmapInFlight: number;
          __dsBitmapMaxInFlight: number;
          __dsBitmapCloses: number;
          __dsReadbacks: Record<string, number>;
        };
        w.__dsCspViolations = [];
        w.__dsVideoDecoderConstructed = 0;
        w.__dsCanvas2dOpts = [];
        w.__dsBitmapCalls = 0;
        w.__dsBitmapInFlight = 0;
        w.__dsBitmapMaxInFlight = 0;
        w.__dsBitmapCloses = 0;
        w.__dsReadbacks = {};

        document.addEventListener("securitypolicyviolation", (ev) => {
          w.__dsCspViolations.push(`${ev.violatedDirective}:${ev.blockedURI}`);
        });

        // Spy on VideoDecoder construction: MJPEG must NEVER instantiate WebCodecs!
        if (typeof globalThis.VideoDecoder === "function") {
          const OrigVD = globalThis.VideoDecoder;
          globalThis.VideoDecoder = new Proxy(OrigVD, {
            construct(target, args, newTarget) {
              w.__dsVideoDecoderConstructed++;
              return Reflect.construct(target, args, newTarget);
            },
          });
        }

        // Spy on Canvas getContext("2d", opts) to verify { alpha: false, desynchronized: true }.
        const origGetCtx = HTMLCanvasElement.prototype.getContext;
        HTMLCanvasElement.prototype.getContext = function (this: HTMLCanvasElement, type: string, opts?: unknown) {
          if (type === "2d") {
            w.__dsCanvas2dOpts.push(opts ?? null);
          }
          return origGetCtx.apply(this, [type, opts] as Parameters<typeof origGetCtx>);
        } as typeof HTMLCanvasElement.prototype.getContext;

        // Spy on createImageBitmap concurrency (including an optional hold gate for S2-3)
        // and ImageBitmap.prototype.close().
        const origClose = ImageBitmap.prototype.close;
        ImageBitmap.prototype.close = function (this: ImageBitmap) {
          w.__dsBitmapCloses++;
          return origClose.call(this);
        };
        const gateHost = window as unknown as {
          __dsHoldNextDecode?: boolean;
          __dsHeldDecodeRelease?: (() => void) | null;
          __dsHeldDecodeArrived?: boolean;
        };
        gateHost.__dsHoldNextDecode = false;
        gateHost.__dsHeldDecodeRelease = null;
        gateHost.__dsHeldDecodeArrived = false;
        const origCreate = globalThis.createImageBitmap;
        globalThis.createImageBitmap = (async (...args: Parameters<typeof createImageBitmap>) => {
          w.__dsBitmapCalls++;
          w.__dsBitmapInFlight++;
          if (w.__dsBitmapInFlight > w.__dsBitmapMaxInFlight) {
            w.__dsBitmapMaxInFlight = w.__dsBitmapInFlight;
          }
          try {
            const bm = await origCreate(...args);
            if (gateHost.__dsHoldNextDecode) {
              gateHost.__dsHoldNextDecode = false;
              gateHost.__dsHeldDecodeArrived = true;
              await new Promise<void>((resolve) => {
                gateHost.__dsHeldDecodeRelease = resolve;
              });
              gateHost.__dsHeldDecodeRelease = null;
            }
            return bm;
          } finally {
            w.__dsBitmapInFlight--;
          }
        }) as typeof createImageBitmap;

        // Spy on every pixel-readback API (excluding createImageBitmap which is the MJPEG decode primitive).
        const wrapReadback = (proto: object | undefined, name: string, label: string) => {
          if (!proto) return;
          const orig = (proto as Record<string, unknown>)[name];
          if (typeof orig !== "function") return;
          (proto as Record<string, unknown>)[name] = function (this: unknown, ...args: unknown[]) {
            w.__dsReadbacks[label] = (w.__dsReadbacks[label] ?? 0) + 1;
            return (orig as (...a: unknown[]) => unknown).apply(this, args);
          };
        };
        wrapReadback(globalThis.CanvasRenderingContext2D?.prototype, "getImageData", "2d.getImageData");
        wrapReadback(globalThis.OffscreenCanvasRenderingContext2D?.prototype, "getImageData", "offscreen.getImageData");
        wrapReadback(globalThis.WebGLRenderingContext?.prototype, "readPixels", "webgl.readPixels");
        wrapReadback(globalThis.WebGL2RenderingContext?.prototype, "readPixels", "webgl2.readPixels");
        wrapReadback(globalThis.VideoFrame?.prototype, "copyTo", "VideoFrame.copyTo");
        wrapReadback(globalThis.HTMLCanvasElement?.prototype, "toDataURL", "canvas.toDataURL");
        wrapReadback(globalThis.HTMLCanvasElement?.prototype, "toBlob", "canvas.toBlob");
      });

      const pageErrors: string[] = [];
      const consoleErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      page.on("console", (msg) => {
        if (msg.type() === "error") consoleErrors.push(msg.text());
      });

      await page.goto(ui.info.url, { waitUntil: "domcontentloaded" });
      await waitUntil("MJPEG test server accepted connection", () => sendHelloFn !== null, 10_000);

      // 1. Before Hello arrives: renderer is LAZILY unmounted ("pending") and booting status renders.
      await page.waitForFunction(
        () => document.getElementById("conn-state")?.textContent === "Starting the device",
        { timeout: 10_000 },
      );
      const preHello = await page.evaluate(() => ({
        state: window.__dsScreen?.getState(),
        hasDisplayEl: document.getElementById("screen-display") !== null,
      }));
      assert.equal(preHello.state?.rendererKind, "pending", "renderer must mount lazily on Hello.codec");
      assert.equal(preHello.hasDisplayEl, false, "no display element before Hello");

      // 2. Deliver MJPEG Hello and initial burst -> Canvas2D mounts lazily and draws frames.
      sendHelloFn!();
      await waitForFirstFrame(page);

      // 3. Deliver geometry epoch 2 + stale epoch-1 frame + epoch-2 green frames.
      sendRotateFn!();
      await page.waitForFunction(
        () => {
          const st = window.__dsScreen?.getState();
          return st && st.hello?.epoch === 2 && st.mjpegStaleDropped >= 1 && st.decodedFrames >= 2;
        },
        { timeout: 10_000 },
      );

      // 3b. S2-3 regression witness: hold the next createImageBitmap Promise while
      // a stream_gen="2" Hello + gen-2 frame arrive; global max concurrency MUST remain 1!
      await page.evaluate(() => {
        const g = window as unknown as { __dsHoldNextDecode: boolean; __dsHeldDecodeArrived: boolean };
        g.__dsHeldDecodeArrived = false;
        g.__dsHoldNextDecode = true;
      });
      sendGenCutFn!();
      await page.waitForFunction(
        () => {
          const g = window as unknown as { __dsHeldDecodeArrived: boolean };
          const st = window.__dsScreen?.getState();
          return g.__dsHeldDecodeArrived && st?.hello?.stream_gen === "2";
        },
        { timeout: 10_000 },
      );
      // Give the consumer event loop a chance to (incorrectly) issue a 2nd decode if broken.
      await page.waitForTimeout(50);
      const midCut = await page.evaluate(() => {
        const w = window as unknown as { __dsBitmapInFlight: number; __dsBitmapMaxInFlight: number; __dsHeldDecodeRelease?: (() => void) | null };
        const res = { inFlight: w.__dsBitmapInFlight, maxInFlight: w.__dsBitmapMaxInFlight };
        w.__dsHeldDecodeRelease?.();
        return res;
      });
      assert.equal(midCut.inFlight, 1, `expected exactly 1 in-flight decode across gen cut, got ${midCut.inFlight}`);
      assert.equal(midCut.maxInFlight, 1, `global createImageBitmap concurrency exceeded 1 across gen cut: ${midCut.maxInFlight}`);
      await page.waitForFunction(
        () => {
          const w = window as unknown as { __dsBitmapInFlight: number };
          const st = window.__dsScreen?.getState();
          return w.__dsBitmapInFlight === 0 && st?.hello?.stream_gen === "2" && st?.streamGenChanges >= 1;
        },
        { timeout: 10_000 },
      );

      // 4. Verify iOS hardware bar (Back/Recents hidden) and interactive tap + Home button.
      const backHidden = await page.locator('button[data-keycode="4"]').evaluate((el) => (el as HTMLElement).hidden);
      const recentsHidden = await page.locator('button[data-keycode="187"]').evaluate((el) => (el as HTMLElement).hidden);
      assert.equal(backHidden, true, "Android Back button should be hidden for iOS");
      assert.equal(recentsHidden, true, "Android Recents button should be hidden for iOS");

      await page.locator('button[data-keycode="3"]').click();
      const box = await page.locator("#screen-display").boundingBox();
      assert.ok(box && box.width > 0 && box.height > 0);
      await page.mouse.click(box.x + box.width * 0.5, box.y + box.height * 0.5);
      await waitUntil(
        "received home + touch inputs",
        () => receivedInputs.some((i) => i.op === "home") && receivedInputs.some((i) => i.op === "touch" && i.action === "up"),
        5_000,
      );

      // 5. Collect telemetry and verify EVERY Row M4 assertion.
      const report = await page.evaluate(() => {
        const w = window as unknown as {
          __dsCspViolations: string[];
          __dsVideoDecoderConstructed: number;
          __dsCanvas2dOpts: unknown[];
          __dsBitmapCalls: number;
          __dsBitmapMaxInFlight: number;
          __dsBitmapCloses: number;
          __dsReadbacks: Record<string, number>;
        };
        return {
          state: window.__dsScreen!.getState(),
          cspViolations: w.__dsCspViolations,
          videoDecoderConstructed: w.__dsVideoDecoderConstructed,
          canvas2dOpts: w.__dsCanvas2dOpts,
          bitmapCalls: w.__dsBitmapCalls,
          bitmapMaxInFlight: w.__dsBitmapMaxInFlight,
          bitmapCloses: w.__dsBitmapCloses,
          readbacks: w.__dsReadbacks,
        };
      });

      assert.equal(report.state.rendererKind, "mjpeg-canvas");
      assert.equal(report.videoDecoderConstructed, 0, "WebCodecs VideoDecoder must never be instantiated for MJPEG");
      assert.ok(
        report.canvas2dOpts.some(
          (o) => typeof o === "object" && o !== null && (o as Record<string, unknown>).alpha === false && (o as Record<string, unknown>).desynchronized === true,
        ),
        `expected getContext("2d", {alpha:false, desynchronized:true}), got ${JSON.stringify(report.canvas2dOpts)}`,
      );
      assert.ok(report.bitmapCalls >= 2, `expected >=2 createImageBitmap calls, got ${report.bitmapCalls}`);
      assert.ok(report.bitmapMaxInFlight <= 1, `createImageBitmap max in-flight ${report.bitmapMaxInFlight} > 1`);
      assert.ok(report.state.mjpegMaxInFlight <= 1, `state.mjpegMaxInFlight ${report.state.mjpegMaxInFlight} > 1`);
      assert.equal(report.bitmapCloses, report.bitmapCalls, "every ImageBitmap must be closed via bitmap.close()");
      assert.ok(report.state.mjpegBitmapsClosed >= report.state.decodedFrames);
      assert.ok(report.state.mjpegStaleDropped >= 1, "stale epoch-1 frame must be discarded");
      assert.deepEqual(report.readbacks, {}, `unexpected production readback: ${JSON.stringify(report.readbacks)}`);
      assert.deepEqual(report.cspViolations, [], `unexpected CSP violations: ${JSON.stringify(report.cspViolations)}`);
      assert.deepEqual(consoleErrors, [], `unexpected console errors: ${JSON.stringify(consoleErrors)}`);
      assert.deepEqual(pageErrors, [], `unexpected page errors: ${JSON.stringify(pageErrors)}`);
      assert.deepEqual(report.state.errors, [], `unexpected consumer errors: ${JSON.stringify(report.state.errors)}`);
    } finally {
      await Promise.allSettled([
        browser ? browser.close() : Promise.resolve(),
        ui ? ui.stop() : Promise.resolve(null),
      ]);
      for (const c of conns) c.destroy();
      await new Promise((r) => server.close(() => r(undefined)));
      fs.rmSync(dir, { recursive: true, force: true });
    }
  },
);

test(
  "ScreenConsumer auto-reconnects /ws across transient drops (with equal or omitted stream_gen), re-bootstraps stream+echo, and stops immediately on 401/released/RecordEnd/retrograde stream_gen",
  { timeout: 60_000 },
  async () => {
    const assetsDir = path.join(REPO_ROOT, "internal", "screenui", "assets");
    const indexHtml = fs.readFileSync(path.join(assetsDir, "index.html"));
    const appCss = fs.readFileSync(path.join(assetsDir, "app.css"));
    const tokensCss = fs.readFileSync(path.join(assetsDir, "tokens.css"));
    const appJs = fs.readFileSync(path.join(assetsDir, "app.js"));
    const redJPEG = Uint8Array.from(Buffer.from(M4_RED_JPEG_HEX, "hex"));
    const greenJPEG = Uint8Array.from(Buffer.from(M4_GREEN_JPEG_HEX, "hex"));

    const expectedBoot = "r".repeat(43);
    const expectedToken = "s".repeat(43);

    let apiStatus = 200;
    let apiReleased = false;
    let nextHelloStreamGen: string | undefined = "2";
    let rejectNextWsAttempt = false;

    const wsConnections: Array<{
      idx: number;
      protocols: string[];
      controls: ControlMessage[];
      inputs: InputMessage[];
      ws: WebSocket;
    }> = [];

    let interruptNextEcho = false;

    const server = http.createServer((req, res) => {
      const url = new URL(req.url ?? "/", "http://127.0.0.1");
      if (req.method === "GET" && url.pathname === "/") {
        res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
        res.end(indexHtml);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.css") {
        res.writeHead(200, { "Content-Type": "text/css; charset=utf-8" });
        res.end(appCss);
        return;
      }
      if (req.method === "GET" && url.pathname === "/tokens.css") {
        res.writeHead(200, { "Content-Type": "text/css; charset=utf-8" });
        res.end(tokensCss);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.js") {
        res.writeHead(200, { "Content-Type": "text/javascript; charset=utf-8" });
        res.end(appJs);
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/session") {
        let body = "";
        req.on("data", (c) => (body += String(c)));
        req.on("end", () => {
          const parsed = JSON.parse(body || "{}") as { boot?: string };
          if (parsed.boot !== expectedBoot) {
            res.writeHead(401, { "Content-Type": "application/json" });
            res.end(JSON.stringify({ error: "bad boot" }));
            return;
          }
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ token: expectedToken }));
        });
        return;
      }
      if (req.method === "GET" && url.pathname === "/api/state") {
        if (apiStatus !== 200) {
          res.writeHead(apiStatus, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ error: "unauthorized" }));
          return;
        }
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(
          JSON.stringify({
            now_unix: Math.floor(Date.now() / 1000),
            released: apiReleased,
            lease: {
              lease_id: "sl-ws-reconnect",
              serial: "SIM-RECONNECT",
              expires_unix: Math.floor(Date.now() / 1000) + 600,
              release: !apiReleased,
            },
          }),
        );
        return;
      }
      res.writeHead(404);
      res.end();
    });

    const wss = new WebSocketServer({
      server,
      path: "/ws",
      handleProtocols: (protocols) => (protocols.has(WS_SUBPROTOCOL) ? WS_SUBPROTOCOL : false),
    });

    wss.on("connection", (ws, req) => {
      const offered = (req.headers["sec-websocket-protocol"] ?? "")
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);
      const entry = {
        idx: wsConnections.length + 1,
        protocols: offered,
        controls: [] as ControlMessage[],
        inputs: [] as InputMessage[],
        ws,
      };
      wsConnections.push(entry);

      if (rejectNextWsAttempt) {
        rejectNextWsAttempt = false;
        ws.close(1011, "transient upstream glitch");
        return;
      }

      const gen = nextHelloStreamGen;
      ws.send(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "interact",
          codec: "mjpeg",
          platform: "ios",
          device_kind: "simulator",
          input: ["tap", "home"],
          epoch: 1,
          width: 160,
          height: 120,
          device_name: "Reconnect Sim",
          initial_credits: 8,
          ...(gen !== undefined ? { stream_gen: gen } : {}),
        }),
      );

      let seq = 0n;
      ws.on("message", (raw) => {
        const buf = Buffer.isBuffer(raw) ? raw : Buffer.from(raw as ArrayBuffer);
        const rec = decodeRecord(
          decodeRawRecord(new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength), 0).record,
        );
        if (rec.kind === "control") {
          entry.controls.push(rec.value);
          if (rec.value.op === "stream" && ws.readyState === WebSocket.OPEN) {
            ws.send(
              encodeVideoRecord({
                epoch: 1,
                seq: ++seq,
                ptsUs: seq * 33_000n,
                flags: FlagVideoKeyFrame,
                captureAgeMs: 2,
                annexb: entry.idx % 2 === 1 ? redJPEG : greenJPEG,
              }),
            );
          } else if (rec.value.op === "echo" && rec.value.nonce !== undefined) {
            setTimeout(() => {
              if (ws.readyState === WebSocket.OPEN) {
                ws.send(encodeAckRecord({ ok: true, echo_nonce: rec.value.nonce, stream_gen: rec.value.stream_gen }));
              }
            }, 15);
          }
        } else if (rec.kind === "input") {
          entry.inputs.push(rec.value);
          if (ws.readyState === WebSocket.OPEN) {
            ws.send(encodeAckRecord({ id: rec.value.id, ok: true, stream_gen: rec.value.stream_gen }));
          }
        }
      });
    });

    let browser: Browser | null = null;
    try {
      await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
      const addr = server.address();
      assert.ok(addr && typeof addr === "object");
      const baseOrigin = `http://127.0.0.1:${addr.port}`;

      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 800, height: 600 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      // Record every phase transition to prove transient /ws drop enters "reconnecting", never "ended"!
      await page.goto(`${baseOrigin}/#boot=${expectedBoot}`, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page);
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live");

      await page.evaluate(() => {
        const phases: string[] = [];
        (window as unknown as { __dsPhases: string[] }).__dsPhases = phases;
        const app = document.getElementById("screen-app")!;
        new MutationObserver(() => phases.push(app.dataset.phase ?? "")).observe(app, {
          attributes: true,
          attributeFilter: ["data-phase"],
        });
      });

      assert.equal(wsConnections.length, 1);
      assert.deepEqual(wsConnections[0]!.protocols, [WS_SUBPROTOCOL, `auth.${expectedToken}`]);

      // 1. Drop /ws #1 abruptly without RecordEnd, and fail /ws #2 once so backoff exercises 100ms -> 250ms,
      //    then succeed on /ws #3 with EQUAL stream_gen ("2" -> "2")!
      rejectNextWsAttempt = true;
      wsConnections[0]!.ws.terminate();

      await waitUntil(
        "reconnected on /ws #3 with stream + echo + credit(rtt_ms)",
        () =>
          wsConnections.length >= 3 &&
          wsConnections[2]!.controls.some((c) => c.op === "stream" && c.stream_gen === "2") &&
          wsConnections[2]!.controls.some((c) => c.op === "credit" && (c.rtt_ms ?? 0) >= 1 && c.stream_gen === "2"),
        8_000,
      );

      // Subprotocols preserved on every reconnect attempt.
      assert.deepEqual(wsConnections[1]!.protocols, [WS_SUBPROTOCOL, `auth.${expectedToken}`]);
      assert.deepEqual(wsConnections[2]!.protocols, [WS_SUBPROTOCOL, `auth.${expectedToken}`]);

      await page.waitForFunction(() => {
        const st = window.__dsScreen?.getState();
        return (
          document.getElementById("screen-app")?.dataset.phase === "live" &&
          st?.connected === true &&
          st.reconnecting === false &&
          st.inputHeld === false &&
          st.decodedFrames >= 2
        );
      });

      const phasesSeen = await page.evaluate(() => (window as unknown as { __dsPhases: string[] }).__dsPhases);
      assert.ok(phasesSeen.includes("reconnecting"), `expected phase to visit reconnecting, got ${JSON.stringify(phasesSeen)}`);
      assert.ok(!phasesSeen.includes("ended"), `transient /ws drop must NOT enter ended, got ${JSON.stringify(phasesSeen)}`);

      const afterEqGen = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(afterEqGen.wsReconnects, 2);
      assert.equal(afterEqGen.transportClosed, false);
      assert.equal(afterEqGen.streamGen, "2");
      assert.equal(afterEqGen.streamGenChanges, 0, "equal stream_gen across /ws reconnect must not increment streamGenChanges");
      assert.deepEqual(afterEqGen.errors, [], `equal stream_gen across /ws reconnect must record zero errors: ${JSON.stringify(afterEqGen.errors)}`);

      // Interactive input works cleanly on the reconnected socket.
      await page.locator('button[data-keycode="3"]').click();
      await waitUntil("home button input on /ws #3", () => wsConnections[2]!.inputs.some((i) => i.op === "home"), 5_000);

      // 2. Terminal stop on /api/state 401 while /ws is reconnecting: must stop immediately (<< 15s)!
      rejectNextWsAttempt = true;
      apiStatus = 401;
      const t401 = Date.now();
      wsConnections[2]!.ws.close(1001, "going away");
      await page.waitForFunction(
        () =>
          document.getElementById("screen-app")?.dataset.phase === "ended" &&
          window.__dsScreen?.getState().transportClosed === true &&
          window.__dsScreen?.getState().reconnecting === false,
        null,
        { timeout: 3_000 },
      );
      const elapsed401Ms = Date.now() - t401;
      assert.ok(elapsed401Ms < 2_000, `401 must terminate reconnect promptly (<2s), took ${elapsed401Ms}ms`);
      const countAfter401 = wsConnections.length;
      await new Promise((r) => setTimeout(r, 450));
      assert.equal(wsConnections.length, countAfter401, "no further /ws reconnects after /api/state 401");

      // 3. Local-style session without stream_gen reconnects cleanly, and terminal RecordEnd does NOT reconnect!
      apiStatus = 200;
      apiReleased = false;
      rejectNextWsAttempt = false;
      nextHelloStreamGen = undefined;
      const localBoot = "l".repeat(43);
      // Mint local session by visiting fresh page on a local-style stream_gen-less server configuration.
      const page2 = await newProbePage(browser, { viewport: { width: 800, height: 600 } });
      await page2.route("**/api/session", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ token: expectedToken }),
        });
      });
      const baseCount = wsConnections.length;
      await page2.goto(`${baseOrigin}/#boot=${localBoot}`, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page2);
      assert.equal(wsConnections.length, baseCount + 1);
      const localWs1 = wsConnections[baseCount]!;
      localWs1.ws.close(1000, "screen.sock closed");
      await waitUntil(
        "local stream_gen-less /ws reconnects and sends stream",
        () =>
          wsConnections.length >= baseCount + 2 &&
          wsConnections[baseCount + 1]!.controls.some((c) => c.op === "stream" && c.stream_gen === undefined),
        5_000,
      );
      await page2.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live");

      // Sending RecordEnd followed by WS close must transition to ended immediately with ZERO reconnect attempts.
      const localWs2 = wsConnections[baseCount + 1]!;
      const reconnectsBeforeEnd = ((await page2.evaluate(() => window.__dsScreen!.getState())) as ConsumerState).wsReconnects;
      localWs2.ws.send(encodeEndRecord({ code: "lease_expired", message: "TTL reached" }));
      localWs2.ws.close(1000);
      await page2.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "ended");
      await new Promise((r) => setTimeout(r, 350));
      const endState = (await page2.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(endState.wsReconnects, reconnectsBeforeEnd, "RecordEnd must prevent any /ws auto-reconnect");
      assert.equal(endState.transportClosed, true);
      await page2.close();

      // 4. Strictly smaller stream_gen on a reconnected /ws fails closed immediately.
      nextHelloStreamGen = "5";
      const page3 = await newProbePage(browser, { viewport: { width: 800, height: 600 } });
      await page3.route("**/api/session", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ token: expectedToken }),
        });
      });
      const retroBase = wsConnections.length;
      await page3.goto(`${baseOrigin}/#boot=${"q".repeat(43)}`, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page3);
      nextHelloStreamGen = "4"; // strictly smaller than "5"
      wsConnections[retroBase]!.ws.terminate();
      await page3.waitForFunction(
        () =>
          document.getElementById("screen-app")?.dataset.phase === "ended" &&
          window.__dsScreen?.getState().transportClosed === true,
        null,
        { timeout: 5_000 },
      );
      const retroState = (await page3.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.ok(
        retroState.errors.some((e) => e.includes("retrograde stream_gen 5 -> 4")),
        `expected retrograde stream_gen error on smaller reconnect gen, got ${JSON.stringify(retroState.errors)}`,
      );
      await page3.close();

      // 5. /api/state reporting released:true during reconnect terminates reconnect immediately.
      nextHelloStreamGen = "1";
      apiStatus = 200;
      apiReleased = false;
      const page4 = await newProbePage(browser, { viewport: { width: 800, height: 600 } });
      await page4.route("**/api/session", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ token: expectedToken }),
        });
      });
      const relBase = wsConnections.length;
      await page4.goto(`${baseOrigin}/#boot=${"w".repeat(43)}`, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page4);
      rejectNextWsAttempt = true;
      apiReleased = true;
      const tRel = Date.now();
      wsConnections[relBase]!.ws.terminate();
      await page4.waitForFunction(
        () =>
          document.getElementById("screen-app")?.dataset.phase === "ended" &&
          document.getElementById("conn-state")?.textContent === "Device returned" &&
          window.__dsScreen?.getState().transportClosed === true &&
          window.__dsScreen?.getState().reconnecting === false,
        null,
        { timeout: 3_000 },
      );
      assert.ok(Date.now() - tRel < 2_000, `released:true must stop reconnect promptly (<2s)`);
      await page4.close();

      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      for (const c of wss.clients) c.terminate();
      await new Promise<void>((resolve) => wss.close(() => resolve()));
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  },
);

test(
  "ScreenShell retries transient /api/state network errors (150ms, 300ms) without wiping sessionStorage, resets counter on HTTP response, and ends after 3 consecutive network failures",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let pageHarness: ChildProcess | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness("interact");
      const ph = spawn(pageHarnessBin, ["-test.run", "^TestScreenUIPageHarness$", "-test.v"], {
        cwd: REPO_ROOT,
        env: {
          PATH: process.env.PATH ?? "/usr/bin:/bin",
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: harness.ready.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "600",
        },
        stdio: ["ignore", "pipe", "pipe"],
      });
      pageHarness = ph;
      const lines: string[] = [];
      readline.createInterface({ input: ph.stdout! }).on("line", (l) => lines.push(l));
      await waitUntil("page harness ready", () => lines.some((l) => l.startsWith("DS_UI_READY=")), 30_000);
      const url = lines.find((l) => l.startsWith("DS_UI_READY="))!.slice("DS_UI_READY=".length);

      browser = await chromium.launch({ headless: true });
      const context = await browser.newContext({ viewport: { width: 900, height: 600 } });
      await context.addInitScript(enablePixelProbes);
      const page = await context.newPage();
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      let failRemaining = 0;
      const attemptTimestamps: number[] = [];
      await page.route("**/api/state", async (route) => {
        attemptTimestamps.push(Date.now());
        if (failRemaining > 0) {
          failRemaining--;
          await route.abort("failed");
          return;
        }
        await route.continue();
      });

      await page.goto(url, { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live");
      await page.waitForFunction(() => /^\d+:\d\d$/.test(document.getElementById("countdown-value")?.textContent ?? ""));

      const initialToken = await page.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session"));
      assert.ok(initialToken && initialToken.length >= 40, "expected stored session token");

      // 1. Two consecutive transient network errors followed by HTTP 200 on the 2nd retry:
      //    sessionStorage MUST stay intact, and lease actions stay live!
      attemptTimestamps.length = 0;
      failRemaining = 2;
      // Trigger acarrier status flip to invoke an immediate /api/state poll via #refreshLink,
      // or reload / force a poll via a momentary carrier status. Even simpler: reload uses verifyStoredSession,
      // whereas waiting or triggering a carrier change exercises ScreenShell.#pollState directly!
      // Shorten wait by triggering a page-harness poll via a fast status-triggered refresh:
      // Actually we can intercept the 2s/10s poll or install a faster poll? No need: let's trigger #refreshLink
      // by temporarily dropping and re-establishing or waiting? Even better: in addInitScript before goto,
      // wait — page is already loaded; we can simply trigger a momentary /ws close or wait? No, /ws stays live!
      // Let's check how long STATE_POLL_MS is: 10s, OR if we open a page where initial poll #1 itself fails twice!
      // Testing right on ScreenShell's initial #pollState() runs at t=0ms with ZERO wait!
      const page2 = await context.newPage();
      const page2Attempts: number[] = [];
      let page2Fails = 2;
      let page2ReturnStatus: number | null = null;
      await page2.route("**/api/state", async (route) => {
        page2Attempts.push(Date.now());
        if (page2Fails > 0) {
          page2Fails--;
          await route.abort("failed");
          return;
        }
        if (page2ReturnStatus !== null) {
          const code = page2ReturnStatus;
          await route.fulfill({ status: code, contentType: "application/json", body: '{"error":"denied"}' });
          return;
        }
        await route.continue();
      });

      // Seed page2's sessionStorage via same-origin navigation using initialToken!
      await page2.addInitScript((tok) => {
        if (!window.sessionStorage.getItem("device-slot-screen-session")) {
          window.sessionStorage.setItem("device-slot-screen-session", tok);
        }
      }, initialToken);
      // Allow verifyStoredSession's first fetch in boot() to pass, THEN arm 2 network failures for ScreenShell.#pollState()!
      page2Fails = 0;
      let bootVerified = false;
      await page2.unroute("**/api/state");
      await page2.route("**/api/state", async (route) => {
        if (!bootVerified) {
          bootVerified = true;
          page2Fails = 2; // arm 2 consecutive failures for ScreenShell's very first #pollState()!
          await route.continue();
          return;
        }
        page2Attempts.push(Date.now());
        if (page2Fails > 0) {
          page2Fails--;
          await route.abort("failed");
          return;
        }
        if (page2ReturnStatus !== null) {
          await route.fulfill({
            status: page2ReturnStatus,
            contentType: "application/json",
            body: '{"error":"denied"}',
          });
          return;
        }
        await route.continue();
      });

      const originOnly = new URL(url).origin + "/";
      await page2.goto(originOnly, { waitUntil: "domcontentloaded" });
      await waitUntil("3 /api/state attempts (1 initial + 2 retries)", () => page2Attempts.length >= 3, 5_000);
      await page2.waitForFunction(() => /^\d+:\d\d$/.test(document.getElementById("countdown-value")?.textContent ?? ""));

      const gap1 = page2Attempts[1]! - page2Attempts[0]!;
      const gap2 = page2Attempts[2]! - page2Attempts[1]!;
      assert.ok(gap1 >= 100 && gap1 < 1000, `expected ~150ms first retry backoff, got ${gap1}ms`);
      assert.ok(gap2 >= 220 && gap2 < 1200, `expected ~300ms second retry backoff, got ${gap2}ms`);
      assert.equal(
        await page2.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session")),
        initialToken,
        "sessionStorage token MUST survive 2 transient /api/state network errors",
      );
      assert.equal(await page2.locator("#screen-app").getAttribute("data-phase"), "live");
      assert.equal(await page2.locator("#release-btn").isVisible(), true);

      // 2. Prove failure counter reset on the HTTP 200 response AND survives F5 reload:
      //    arm 2 MORE transient failures after reload, and verify it STILL recovers on the 3rd attempt!
      bootVerified = false;
      page2Attempts.length = 0;
      await page2.reload({ waitUntil: "domcontentloaded" });
      await waitUntil("3 /api/state attempts after reload", () => page2Attempts.length >= 3, 5_000);
      await page2.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "live");
      assert.equal(
        await page2.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session")),
        initialToken,
        "sessionStorage token MUST survive another 2 transient failures after counter reset",
      );

      // 3. Three consecutive network errors (initial + 2 retries exhausted ~450ms) MUST call #endApi(),
      //    clear sessionStorage, and terminate the consumer!
      const page3 = await context.newPage();
      await page3.addInitScript((tok) => {
        if (!window.sessionStorage.getItem("device-slot-screen-session")) {
          window.sessionStorage.setItem("device-slot-screen-session", tok);
        }
      }, initialToken);
      let p3BootDone = false;
      const p3Attempts: number[] = [];
      await page3.route("**/api/state", async (route) => {
        if (!p3BootDone) {
          p3BootDone = true;
          await route.continue();
          return;
        }
        p3Attempts.push(Date.now());
        await route.abort("failed");
      });
      await page3.goto(originOnly, { waitUntil: "domcontentloaded" });
      await page3.waitForFunction(
        () =>
          document.getElementById("screen-app")?.dataset.phase === "ended" &&
          window.__dsScreen?.getState().transportClosed === true,
        null,
        { timeout: 5_000 },
      );
      assert.equal(p3Attempts.length, 3, `expected exactly 3 attempts (initial + 2 retries), got ${p3Attempts.length}`);
      const totalRetrySpan = p3Attempts[2]! - p3Attempts[0]!;
      assert.ok(totalRetrySpan >= 380 && totalRetrySpan < 2000, `expected ~450ms total retry span, got ${totalRetrySpan}ms`);
      assert.equal(
        await page3.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session")),
        null,
        "sessionStorage must be cleared once all /api/state retries fail",
      );

      // 4. HTTP 401 on /api/state ends immediately on the 1st attempt with ZERO retries!
      const page4 = await context.newPage();
      await page4.addInitScript((tok) => {
        if (!window.sessionStorage.getItem("device-slot-screen-session")) {
          window.sessionStorage.setItem("device-slot-screen-session", tok);
        }
      }, initialToken);
      let p4BootDone = false;
      let p4Polls = 0;
      await page4.route("**/api/state", async (route) => {
        if (!p4BootDone) {
          p4BootDone = true;
          await route.continue();
          return;
        }
        p4Polls++;
        await route.fulfill({ status: 401, contentType: "application/json", body: '{"error":"unauthorized"}' });
      });
      await page4.goto(originOnly, { waitUntil: "domcontentloaded" });
      await page4.waitForFunction(() => document.getElementById("screen-app")?.dataset.phase === "ended", null, {
        timeout: 3_000,
      });
      await new Promise((r) => setTimeout(r, 400));
      assert.equal(p4Polls, 1, `401 must end immediately without retries, got ${p4Polls} polls`);
      assert.equal(await page4.evaluate(() => window.sessionStorage.getItem("device-slot-screen-session")), null);

      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      if (pageHarness && pageHarness.exitCode === null) {
        const exited = new Promise((r) => pageHarness!.once("exit", r));
        pageHarness.kill("SIGTERM");
        await exited;
      }
      if (harness) await harness.stop();
    }
  },
);

test(
  "ScreenConsumer re-measures echo RTT and sends credit rtt_ms on every stream_gen advance and periodic 15s tick (skipping in-flight echoes and ignoring InterruptedError)",
  { timeout: 45_000 },
  async () => {
    const assetsDir = path.join(REPO_ROOT, "internal", "screenui", "assets");
    const indexHtml = fs.readFileSync(path.join(assetsDir, "index.html"));
    const appCss = fs.readFileSync(path.join(assetsDir, "app.css"));
    const tokensCss = fs.readFileSync(path.join(assetsDir, "tokens.css"));
    const appJs = fs.readFileSync(path.join(assetsDir, "app.js"));
    const redJPEG = Uint8Array.from(Buffer.from(M4_RED_JPEG_HEX, "hex"));

    const expectedBoot = "e".repeat(43);
    const expectedToken = "k".repeat(43);

    const controls: ControlMessage[] = [];
    let echoDelayMs = 35;
    let holdEchoReply = false;
    const hook: { activeWs: WebSocket | null; heldEchoFlush: (() => void) | null } = {
      activeWs: null,
      heldEchoFlush: null,
    };

    let interruptNextEcho = false;

    const server = http.createServer((req, res) => {
      const url = new URL(req.url ?? "/", "http://127.0.0.1");
      if (req.method === "GET" && url.pathname === "/") {
        res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
        res.end(indexHtml);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.css") {
        res.writeHead(200, { "Content-Type": "text/css; charset=utf-8" });
        res.end(appCss);
        return;
      }
      if (req.method === "GET" && url.pathname === "/tokens.css") {
        res.writeHead(200, { "Content-Type": "text/css; charset=utf-8" });
        res.end(tokensCss);
        return;
      }
      if (req.method === "GET" && url.pathname === "/app.js") {
        res.writeHead(200, { "Content-Type": "text/javascript; charset=utf-8" });
        res.end(appJs);
        return;
      }
      if (req.method === "POST" && url.pathname === "/api/session") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ token: expectedToken }));
        return;
      }
      if (req.method === "GET" && url.pathname === "/api/state") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ now_unix: Math.floor(Date.now() / 1000), released: false }));
        return;
      }
      res.writeHead(404);
      res.end();
    });

    const wss = new WebSocketServer({
      server,
      path: "/ws",
      handleProtocols: (protocols) => (protocols.has(WS_SUBPROTOCOL) ? WS_SUBPROTOCOL : false),
    });

    const sendHello = (ws: WebSocket, streamGen: string, epoch: number, w = 160, h = 120) => {
      ws.send(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "interact",
          codec: "mjpeg",
          platform: "ios",
          device_kind: "simulator",
          input: ["tap", "home"],
          epoch,
          width: w,
          height: h,
          device_name: "RTT Reprobe Sim",
          initial_credits: 8,
          stream_gen: streamGen,
        }),
      );
    };

    wss.on("connection", (ws) => {
      hook.activeWs = ws;
      sendHello(ws, "1", 1);
      ws.on("message", (raw) => {
        const buf = Buffer.isBuffer(raw) ? raw : Buffer.from(raw as ArrayBuffer);
        const rec = decodeRecord(
          decodeRawRecord(new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength), 0).record,
        );
        if (rec.kind !== "control") return;
        controls.push(rec.value);
        if (rec.value.op === "stream") {
          ws.send(
            encodeVideoRecord({
              epoch: 1,
              seq: 1n,
              ptsUs: 33_000n,
              flags: FlagVideoKeyFrame,
              captureAgeMs: 2,
              annexb: redJPEG,
            }),
          );
        } else if (rec.value.op === "echo" && rec.value.nonce !== undefined) {
          const nonce = rec.value.nonce;
          const gen = rec.value.stream_gen;
          if (interruptNextEcho) {
            interruptNextEcho = false;
            ws.send(encodeAckRecord({ ok: false, interrupted: true, echo_nonce: nonce, stream_gen: gen }));
            return;
          }
          const reply = () => {
            if (ws.readyState === WebSocket.OPEN) {
              ws.send(encodeAckRecord({ ok: true, echo_nonce: nonce, stream_gen: gen }));
            }
          };
          if (holdEchoReply) {
            hook.heldEchoFlush = reply;
          } else {
            setTimeout(reply, echoDelayMs);
          }
        }
      });
    });

    let browser: Browser | null = null;
    try {
      await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", () => resolve()));
      const addr = server.address();
      assert.ok(addr && typeof addr === "object");
      const url = `http://127.0.0.1:${addr.port}/#boot=${expectedBoot}`;

      browser = await chromium.launch({ headless: true });
      const page = await newProbePage(browser, { viewport: { width: 800, height: 600 } });
      // Capture the production 15_000ms periodic RTT probe interval callback without modifying production code.
      await page.addInitScript(() => {
        const w = window as unknown as { __dsRttIntervals: Array<() => void> };
        w.__dsRttIntervals = [];
        const origSetInterval = window.setInterval.bind(window);
        window.setInterval = ((handler: TimerHandler, timeout?: number, ...args: unknown[]) => {
          if (timeout === 15_000 && typeof handler === "function") {
            w.__dsRttIntervals.push(handler as () => void);
          }
          return origSetInterval(handler, timeout, ...args);
        }) as typeof window.setInterval;
      });

      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      await page.goto(url, { waitUntil: "domcontentloaded" });
      await waitForFirstFrame(page);

      // 1. Initial stream_gen="1" sends stream + echo + credit{rtt_ms, stream_gen:"1"}.
      await waitUntil(
        "initial credit rtt_ms for stream_gen=1",
        () => controls.some((c) => c.op === "credit" && c.stream_gen === "1" && (c.rtt_ms ?? 0) >= 20),
        5_000,
      );
      const has15sTimer = await page.evaluate(
        () => (window as unknown as { __dsRttIntervals: Array<() => void> }).__dsRttIntervals.length === 1,
      );
      assert.equal(has15sTimer, true, "expected ReferenceScreenConsumer to register a 15_000ms RTT probe interval");

      // 2. Geometry rotation on the SAME stream_gen ("1", epoch 2) must NOT trigger an extra RTT echo.
      const echoesBeforeRotate = controls.filter((c) => c.op === "echo").length;
      const wsConn = hook.activeWs;
      assert.ok(wsConn);
      sendHello(wsConn, "1", 2, 120, 160);
      await page.waitForFunction(() => window.__dsScreen?.getState().hello?.epoch === 2);
      await new Promise((r) => setTimeout(r, 80));
      assert.equal(controls.filter((c) => c.op === "echo").length, echoesBeforeRotate);

      // 3. stream_gen advance ("1" -> "2") with higher simulated RTT (~170ms) MUST re-measure echo
      //    and report RecordControl{op: "credit", rtt_ms, stream_gen: "2"}!
      echoDelayMs = 170;
      sendHello(wsConn, "2", 1, 160, 120);
      wsConn.send(
        encodeVideoRecord({
          epoch: 1,
          seq: 1n,
          ptsUs: 66_000n,
          flags: FlagVideoKeyFrame,
          captureAgeMs: 2,
          annexb: redJPEG,
        }),
      );
      await waitUntil(
        "re-probed credit rtt_ms for stream_gen=2",
        () => controls.some((c) => c.op === "credit" && c.stream_gen === "2" && (c.rtt_ms ?? 0) >= 140),
        5_000,
      );
      const stGen2 = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.ok((stGen2.echoRttMs ?? 0) >= 140, `expected updated echoRttMs >= 140ms on gen 2, got ${stGen2.echoRttMs}`);

      // 4. An interrupted echo on stream_gen="3" is silently ignored (zero errors!), and periodic 15s tick
      //    subsequently probes & reports credit{rtt_ms, stream_gen:"3"} while skipping when an echo is in flight!
      echoDelayMs = 55;
      interruptNextEcho = true;
      sendHello(wsConn, "3", 1, 160, 120);
      wsConn.send(
        encodeVideoRecord({
          epoch: 1,
          seq: 1n,
          ptsUs: 99_000n,
          flags: FlagVideoKeyFrame,
          captureAgeMs: 2,
          annexb: redJPEG,
        }),
      );
      await page.waitForFunction(() => window.__dsScreen?.getState().interruptedAcks === 1);
      const stAfterInterrupt = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.deepEqual(stAfterInterrupt.errors, [], "InterruptedError during RTT probe must be silently ignored");

      // Fire the 15s periodic callback while holding its echo reply in flight, then fire the 15s callback a
      // second time while that echo is STILL in flight: only 1 echo may be sent!
      const echoesBeforePeriodic = controls.filter((c) => c.op === "echo").length;
      holdEchoReply = true;
      await page.evaluate(() => {
        (window as unknown as { __dsRttIntervals: Array<() => void> }).__dsRttIntervals[0]!();
      });
      await waitUntil("periodic echo sent", () => controls.filter((c) => c.op === "echo").length === echoesBeforePeriodic + 1, 3_000);

      // Trigger periodic callback again while the first echo is still pending: must NOT send a duplicate echo!
      await page.evaluate(() => {
        (window as unknown as { __dsRttIntervals: Array<() => void> }).__dsRttIntervals[0]!();
      });
      await new Promise((r) => setTimeout(r, 80));
      assert.equal(
        controls.filter((c) => c.op === "echo").length,
        echoesBeforePeriodic + 1,
        "periodic RTT probe must skip when an echo is already in flight",
      );

      // Release the held echo reply -> credit{rtt_ms, stream_gen:"3"} is reported!
      holdEchoReply = false;
      hook.heldEchoFlush?.();
      await waitUntil(
        "periodic credit rtt_ms for stream_gen=3",
        () => controls.some((c) => c.op === "credit" && c.stream_gen === "3" && (c.rtt_ms ?? 0) >= 1),
        5_000,
      );

      const finalSt = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.deepEqual(finalSt.errors, []);
      assert.deepEqual(pageErrors, []);
    } finally {
      if (browser) await browser.close();
      for (const c of wss.clients) c.terminate();
      await new Promise<void>((resolve) => wss.close(() => resolve()));
      await new Promise<void>((resolve) => server.close(() => resolve()));
    }
  },
);
