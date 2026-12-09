import assert from "node:assert/strict";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import test, { after, before } from "node:test";
import { fileURLToPath } from "node:url";
import { chromium, type Browser } from "playwright";
import { WebSocket } from "ws";
import type { ConsumerState, MarkerObservation, VectorDecodeResult } from "../src/types.js";
import {
  WIRE_PROTOCOL,
  decodeRawRecord,
  decodeRecord,
  encodeControlRecord,
  encodeInputRecord,
} from "../src/wire.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// dist/test/chromium_e2e.test.js -> repo root
const REPO_ROOT = path.resolve(__dirname, "..", "..", "..", "..");
const WS_SUBPROTOCOL = "device-slot-screen.v1";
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

before(() => {
  harnessBinDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-harness-"));
  harnessBinPath = path.join(harnessBinDir, "screen.test");
  deviceSlotBin = path.join(harnessBinDir, "device-slot");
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

interface HarnessTouchEvent {
  event: string;
  action: number;
  pointer_id: number;
  x: number;
  y: number;
  width: number;
  height: number;
  marker: string;
}

interface RunningHarness {
  ready: HarnessReady;
  events: HarnessTouchEvent[];
  child: ChildProcess;
  stop: () => Promise<number | null>;
}

async function startScreenHarness(rights = "interact"): Promise<RunningHarness> {
  // Scrub harness socket/rights env vars so a pre-set host variable can never
  // cause the harness to touch or unlink an unrelated live screen.sock.
  const childEnv: NodeJS.ProcessEnv = { ...process.env };
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_SOCKET;
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_RIGHTS;
  childEnv.DEVICE_SLOT_SCREEN_BROWSER_HARNESS = "1";
  childEnv.DEVICE_SLOT_SCREEN_HARNESS_RIGHTS = rights;
  childEnv.DEVICE_SLOT_SCREEN_HARNESS_PPID = String(process.pid);

  const child = spawn(
    harnessBinPath,
    ["-test.run", "^TestScreenBrowserHarness$", "-test.v"],
    {
      cwd: REPO_ROOT,
      env: childEnv,
      stdio: ["ignore", "pipe", "pipe"],
    },
  );

  const events: HarnessTouchEvent[] = [];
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

  return { ready, events, child, stop };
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

      const page = await browser.newPage({ viewport: { width: 640, height: 480 } });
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

      const greenPromise = page.evaluate(() =>
        window.__dsScreen!.waitForPixelMarker(
          { nx: 0.5, ny: 0.5, maxR: 90, minG: 160, maxB: 90, afterNextPointerDown: true },
          15_000,
        ),
      ) as Promise<MarkerObservation>;

      await page.mouse.click(targetX, targetY);
      const greenObs = await greenPromise;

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
      const redAgainPromise = page.evaluate(() =>
        window.__dsScreen!.waitForPixelMarker(
          { nx: 0.5, ny: 0.5, minR: 160, maxG: 90, maxB: 90, afterNextPointerDown: true },
          15_000,
        ),
      ) as Promise<MarkerObservation>;
      await page.mouse.click(displayBox.x + displayBox.width * 0.25, displayBox.y + displayBox.height * 0.75);
      const redAgainObs = await redAgainPromise;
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
      const page = await browser.newPage({ viewport: { width: 640, height: 480 } });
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
