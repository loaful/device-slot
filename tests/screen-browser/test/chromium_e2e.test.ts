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
import { startLoopbackBridge, type RunningBridge } from "../src/bridge.js";
import type { ConsumerState, MarkerObservation, VectorDecodeResult } from "../src/types.js";
import {
  WIRE_PROTOCOL,
  decodeRawRecord,
  decodeRecord,
  encodeControlRecord,
} from "../src/wire.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// dist/test/chromium_e2e.test.js -> repo root
const REPO_ROOT = path.resolve(__dirname, "..", "..", "..", "..");
const BRIDGE_SCRIPT = path.resolve(__dirname, "..", "src", "bridge.js");
const VECTORS_PATH = path.resolve(
  REPO_ROOT,
  "internal",
  "screen",
  "testdata",
  "wire_vectors.json",
);

let harnessBinDir = "";
let harnessBinPath = "";

before(() => {
  harnessBinDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-sb-harness-"));
  harnessBinPath = path.join(harnessBinDir, "screen.test");
  execFileSync("go", ["test", "-c", "-o", harnessBinPath, "./internal/screen"], {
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

async function startScreenHarness(): Promise<RunningHarness> {
  // Scrub harness socket/rights env vars so a pre-set host variable can never
  // cause the harness to touch or unlink an unrelated live screen.sock.
  const childEnv: NodeJS.ProcessEnv = { ...process.env };
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_SOCKET;
  delete childEnv.DEVICE_SLOT_SCREEN_HARNESS_RIGHTS;
  childEnv.DEVICE_SLOT_SCREEN_BROWSER_HARNESS = "1";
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
  "Chromium WebCodecs decodes conformance vectors and real screen.sock stream, and measures post-click rVFC marker latency",
  { timeout: 60_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let bridge: RunningBridge | null = null;
    let browser: Browser | null = null;

    try {
      harness = await startScreenHarness();
      bridge = await startLoopbackBridge({ socketPath: harness.ready.socket });
      browser = await chromium.launch({ headless: true });

      const page = await browser.newPage({ viewport: { width: 640, height: 480 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      await page.goto(bridge.url, { waitUntil: "domcontentloaded" });

      // Verify URL hash token was scrubbed from the address bar.
      assert.equal(new URL(page.url()).hash, "");

      // 1. Wait for initial RED frame rendered via WebCodecs + requestVideoFrameCallback.
      const redObs = (await page.evaluate(async () => {
        const deadline = Date.now() + 15_000;
        while (!window.__dsScreen) {
          if (Date.now() > deadline) throw new Error("window.__dsScreen did not initialize");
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
        bridge ? bridge.close() : Promise.resolve(),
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
  "standalone bridge CLI enforces Host/Origin/token, bridges live UDS screen.sock, and exits cleanly on SIGTERM",
  { timeout: 30_000 },
  async () => {
    let harness: RunningHarness | null = null;
    let bridgeProc: ChildProcess | null = null;
    let rl: readline.Interface | null = null;
    let liveWs: WebSocket | null = null;

    try {
      harness = await startScreenHarness();
      bridgeProc = spawn(
        process.execPath,
        [BRIDGE_SCRIPT, "--socket", harness.ready.socket, "--port", "0"],
        { stdio: ["ignore", "pipe", "pipe"] },
      );
      rl = readline.createInterface({ input: bridgeProc.stdout! });

      const readyLine = await new Promise<string>((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error("bridge CLI startup timeout")), 10_000);
        rl!.once("line", (line) => {
          clearTimeout(timer);
          resolve(line);
        });
        bridgeProc!.once("exit", (code) => {
          clearTimeout(timer);
          reject(new Error(`bridge CLI exited early with code ${code}`));
        });
      });

      const info = JSON.parse(readyLine) as {
        url: string;
        origin: string;
        ws_url: string;
        token: string;
        port: number;
      };
      assert.match(info.url, /^http:\/\/127\.0\.0\.1:\d+\/#token=[0-9a-f]{64}$/);
      assert.match(info.ws_url, /^ws:\/\/127\.0\.0\.1:\d+\/ws\?token=[0-9a-f]{64}$/);

      // /healthz returns strictly { ok: true } without leaking host socket path.
      const healthRes = await fetch(`${info.origin}/healthz`);
      assert.equal(healthRes.status, 200);
      const health = (await healthRes.json()) as Record<string, unknown>;
      assert.deepEqual(health, { ok: true });

      // Unauthorized / cross-origin / DNS-rebinding upgrades MUST be refused before dialing screen.sock.
      assert.equal(
        await httpUpgradeStatus(info.port, "/ws", { Host: `127.0.0.1:${info.port}`, Origin: info.origin }),
        401,
        "missing token must be 401",
      );
      assert.equal(
        await httpUpgradeStatus(info.port, "/ws?token=deadbeef", {
          Host: `127.0.0.1:${info.port}`,
          Origin: info.origin,
        }),
        401,
        "wrong token must be 401",
      );
      assert.equal(
        await httpUpgradeStatus(info.port, `/ws?token=${info.token}`, {
          Host: `127.0.0.1:${info.port}`,
          Origin: "http://evil.example",
        }),
        403,
        "wrong Origin must be 403",
      );
      assert.equal(
        await httpUpgradeStatus(info.port, `/ws?token=${info.token}`, {
          Host: "evil.example",
          Origin: info.origin,
        }),
        403,
        "wrong Host must be 403",
      );

      // Authenticated WS connects over live UDS screen.sock, receives RecordHello, and echoes a >2^53 uint64 nonce!
      liveWs = new WebSocket(info.ws_url, { headers: { Origin: info.origin } });
      const ws = liveWs;

      const nextRecord = () =>
        new Promise<ReturnType<typeof decodeRecord>>((resolve, reject) => {
          const timer = setTimeout(() => reject(new Error("timed out reading WS wire record")), 5000);
          ws.once("message", (data) => {
            clearTimeout(timer);
            const buf = Buffer.isBuffer(data) ? data : Buffer.from(data as ArrayBuffer);
            const { record } = decodeRawRecord(new Uint8Array(buf.buffer, buf.byteOffset, buf.byteLength), 0);
            resolve(decodeRecord(record));
          });
          ws.once("error", (err) => {
            clearTimeout(timer);
            reject(err);
          });
        });

      const helloRec = await nextRecord();
      assert.equal(helloRec.kind, "hello");
      assert.equal(helloRec.value.protocol, WIRE_PROTOCOL);
      assert.equal(helloRec.value.width, 320);
      assert.equal(helloRec.value.height, 240);

      const largeNonce = 9007199254740995n;
      const echoPromise = nextRecord();
      ws.send(encodeControlRecord({ op: "echo", nonce: largeNonce }));
      const ackRec = await echoPromise;
      assert.equal(ackRec.kind, "ack");
      assert.equal(ackRec.value.ok, true);
      assert.equal(ackRec.value.echo_nonce, largeNonce);

      // SIGTERM while the WS + UDS connection is still live must terminate cleanly with exit code 0!
      const wsClosed = new Promise<void>((resolve) => ws.once("close", () => resolve()));
      const exitCode = await new Promise<number | null>((resolve) => {
        bridgeProc!.once("exit", (code) => resolve(code));
        bridgeProc!.kill("SIGTERM");
      });
      await wsClosed;
      assert.equal(exitCode, 0);
    } finally {
      if (liveWs && liveWs.readyState === WebSocket.OPEN) {
        liveWs.terminate();
      }
      rl?.close();
      if (bridgeProc && bridgeProc.exitCode === null) {
        bridgeProc.kill("SIGKILL");
      }
      if (harness) {
        const harnessCode = await harness.stop();
        assert.equal(harnessCode, 0);
      }
    }
  },
);
