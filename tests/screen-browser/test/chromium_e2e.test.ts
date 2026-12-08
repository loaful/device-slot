import assert from "node:assert/strict";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import test, { after, before } from "node:test";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright";
import { startLoopbackBridge } from "../src/bridge.js";
import type { ConsumerState, MarkerObservation } from "../src/types.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
// dist/test/chromium_e2e.test.js -> repo root
const REPO_ROOT = path.resolve(__dirname, "..", "..", "..", "..");
const BRIDGE_SCRIPT = path.resolve(__dirname, "..", "src", "bridge.js");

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
  const child = spawn(
    harnessBinPath,
    ["-test.run", "^TestScreenBrowserHarness$", "-test.v"],
    {
      cwd: REPO_ROOT,
      env: {
        ...process.env,
        DEVICE_SLOT_SCREEN_BROWSER_HARNESS: "1",
        DEVICE_SLOT_SCREEN_HARNESS_PPID: String(process.pid),
      },
      stdio: ["ignore", "pipe", "pipe"],
    },
  );

  const events: HarnessTouchEvent[] = [];
  const stderrChunks: string[] = [];
  child.stderr?.on("data", (d: Buffer) => stderrChunks.push(d.toString("utf8")));

  const rl = readline.createInterface({ input: child.stdout! });

  const ready = await new Promise<HarnessReady>((resolve, reject) => {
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

  return { ready, events, child, stop };
}

test(
  "Chromium WebCodecs decodes real screen.sock H.264 stream and measures pointer -> displayed marker transition",
  { timeout: 60_000 },
  async () => {
    const harness = await startScreenHarness();
    const bridge = await startLoopbackBridge({ socketPath: harness.ready.socket });
    const browser = await chromium.launch({ headless: true });

    try {
      const page = await browser.newPage({ viewport: { width: 640, height: 480 } });
      const pageErrors: string[] = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));

      await page.goto(bridge.url, { waitUntil: "domcontentloaded" });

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

      assert.ok(redObs.videoFrameCallbacks >= 1, "expected at least one video frame callback");
      assert.ok(redObs.rgb[0] >= 160 && redObs.rgb[1] <= 90 && redObs.rgb[2] <= 90, `expected red pixel, got ${redObs.rgb}`);

      const initialState = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(initialState.connected, true);
      assert.equal(initialState.rendererKind, "insertable-stream-video");
      assert.equal(initialState.hello?.protocol, "device-slot-screen/1");
      assert.equal(initialState.hello?.rights, "interact");
      assert.equal(initialState.hello?.codec, "h264");
      assert.equal(initialState.hello?.width, 320);
      assert.equal(initialState.hello?.height, 240);
      assert.ok(initialState.videoPackets >= 1, "expected video packets received");
      assert.ok(initialState.echoRttMs !== null && initialState.echoRttMs >= 0, "expected echo RTT measurement");
      assert.deepEqual(initialState.errors, []);

      // 2. Dispatch a real Chromium mouse click on the rendered display at (60%, 40%) -> expected ~(192, 96).
      const displayBox = await page.locator("#screen-display").boundingBox();
      assert.ok(displayBox && displayBox.width >= 320 && displayBox.height >= 240, `unexpected display box ${JSON.stringify(displayBox)}`);

      const targetX = displayBox.x + displayBox.width * 0.6;
      const targetY = displayBox.y + displayBox.height * 0.4;

      // Start waiting for GREEN pixel marker transition right before/during click.
      const greenPromise = page.evaluate(() =>
        window.__dsScreen!.waitForPixelMarker(
          { nx: 0.5, ny: 0.5, maxR: 90, minG: 160, maxB: 90 },
          15_000,
        ),
      ) as Promise<MarkerObservation>;

      await page.mouse.click(targetX, targetY);
      const greenObs = await greenPromise;

      assert.ok(greenObs.rgb[1] >= 160 && greenObs.rgb[0] <= 90 && greenObs.rgb[2] <= 90, `expected green pixel, got ${greenObs.rgb}`);
      assert.ok(
        greenObs.pointerToDisplayedMs !== null &&
          greenObs.pointerToDisplayedMs >= 0 &&
          greenObs.pointerToDisplayedMs < 5000,
        `unexpected pointerToDisplayedMs=${greenObs.pointerToDisplayedMs}`,
      );

      // 3. Verify fake scrcpy-server received real touch DOWN + UP at expected device coordinates.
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

      // 4. Verify second tap toggles GREEN -> RED cleanly.
      const redAgainPromise = page.evaluate(() =>
        window.__dsScreen!.waitForPixelMarker(
          { nx: 0.5, ny: 0.5, minR: 160, maxG: 90, maxB: 90 },
          15_000,
        ),
      ) as Promise<MarkerObservation>;
      await page.mouse.click(displayBox.x + displayBox.width * 0.25, displayBox.y + displayBox.height * 0.75);
      const redAgainObs = await redAgainPromise;
      assert.ok(redAgainObs.pointerToDisplayedMs !== null && redAgainObs.pointerToDisplayedMs >= 0);

      const finalState = (await page.evaluate(() => window.__dsScreen!.getState())) as ConsumerState;
      assert.equal(finalState.lastInputAck?.ok, true);
      assert.deepEqual(finalState.errors, []);
      assert.deepEqual(pageErrors, []);

      // Log measured hermetic evidence for inspection.
      console.log(
        JSON.stringify({
          e2e: "chromium-webcodecs-screen-sock",
          renderer: finalState.rendererKind,
          echo_rtt_ms: Number(finalState.echoRttMs?.toFixed(2)),
          red_to_green_pointer_to_displayed_ms: Number(greenObs.pointerToDisplayedMs?.toFixed(2)),
          green_to_red_pointer_to_displayed_ms: Number(redAgainObs.pointerToDisplayedMs?.toFixed(2)),
          video_frame_callbacks: finalState.videoFrameCallbacks,
          touch_events_received: harness.events.length,
        }),
      );
    } finally {
      await browser.close();
      await bridge.close();
      const exitCode = await harness.stop();
      assert.equal(exitCode, 0, `Go screen harness did not exit cleanly (code=${exitCode})`);
      assert.notEqual(harness.child.exitCode, null, "Go screen harness process leaked");
    }
  },
);

test(
  "standalone bridge CLI attaches to an arbitrary screen.sock via --socket and exits cleanly on SIGTERM",
  { timeout: 30_000 },
  async () => {
    const harness = await startScreenHarness();
    const bridgeProc = spawn(process.execPath, [BRIDGE_SCRIPT, "--socket", harness.ready.socket, "--port", "0"], {
      stdio: ["ignore", "pipe", "pipe"],
    });
    const rl = readline.createInterface({ input: bridgeProc.stdout! });

    try {
      const readyLine = await new Promise<string>((resolve, reject) => {
        const timer = setTimeout(() => reject(new Error("bridge CLI startup timeout")), 10_000);
        rl.once("line", (line) => {
          clearTimeout(timer);
          resolve(line);
        });
        bridgeProc.once("exit", (code) => {
          clearTimeout(timer);
          reject(new Error(`bridge CLI exited early with code ${code}`));
        });
      });

      const info = JSON.parse(readyLine) as { url: string; ws_url: string; port: number; socket: string };
      assert.equal(info.socket, harness.ready.socket);
      assert.match(info.url, /^http:\/\/127\.0\.0\.1:\d+\/$/);
      assert.match(info.ws_url, /^ws:\/\/127\.0\.0\.1:\d+\/ws$/);

      const healthRes = await fetch(`${info.url}healthz`);
      assert.equal(healthRes.status, 200);
      const health = (await healthRes.json()) as { ok: boolean; socket: string };
      assert.equal(health.ok, true);
      assert.equal(health.socket, harness.ready.socket);

      const exitCode = await new Promise<number | null>((resolve) => {
        bridgeProc.once("exit", (code) => resolve(code));
        bridgeProc.kill("SIGTERM");
      });
      assert.equal(exitCode, 0);
    } finally {
      rl.close();
      if (bridgeProc.exitCode === null) bridgeProc.kill("SIGKILL");
      const harnessCode = await harness.stop();
      assert.equal(harnessCode, 0);
    }
  },
);
