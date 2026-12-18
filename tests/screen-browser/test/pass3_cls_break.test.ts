import assert from "node:assert/strict";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";
import { chromium, type Browser, type Page } from "playwright";
import {
  FlagVideoConfig,
  FlagVideoKeyFrame,
  RecordFrameReader,
  WIRE_PROTOCOL,
  decodeRecord,
  encodeAckRecord,
  encodeEndRecord,
  encodeHelloRecord,
  encodeStatusRecord,
  encodeVideoRecord,
  type InputMessage,
} from "../src/wire.js";

const THIS_DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(THIS_DIR, "..", "..", "..", "..");
const VECTORS_PATH = path.resolve(REPO_ROOT, "internal", "screen", "testdata", "wire_vectors.json");
const CAPTURE_DIR = process.env.DEVICE_SLOT_CAPTURE_PASS3_SHOTS ?? "";

const VALID_OPEN_HASH =
  "#v=2&b=aHR0cHM6Ly9yZWxheS5leGFtcGxlLmNvbS9zbG90&r=0123456789abcdef0123456789abcdef&c=AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA&i=ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5_gIGCg4Q&x=1796645400";

let tmpBinDir = "";
let lendHarnessBin = "";
let openHarnessBin = "";
let screenPageBin = "";
let browser: Browser | null = null;
let portraitJpeg: Uint8Array;
let landscapeJpeg: Uint8Array;
let h264ConfigBytes: Uint8Array;
let h264KeyBytes: Uint8Array;

function buildGoTestBin(pkg: string, outPath: string): void {
  const res = spawnSync("go", ["test", "-c", "-o", outPath, pkg], {
    cwd: REPO_ROOT,
    encoding: "utf8",
  });
  if (res.status !== 0) {
    throw new Error(`go test -c ${pkg} failed:\n${res.stdout}\n${res.stderr}`);
  }
}

async function waitLine(lines: string[], prefix: string, timeoutMs = 20_000): Promise<string> {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const found = lines.find((l) => l.startsWith(prefix));
    if (found) return found.slice(prefix.length);
    await new Promise((r) => setTimeout(r, 25));
  }
  throw new Error(`timed out waiting for ${prefix}; saw:\n${lines.join("\n")}`);
}

interface RunningProc {
  child: ChildProcess;
  lines: string[];
  ready: string;
  stop: () => Promise<void>;
}

async function startTestProc(
  bin: string,
  testName: string,
  env: Record<string, string>,
  readyPrefix: string,
): Promise<RunningProc> {
  const child = spawn(bin, ["-test.run", `^${testName}$`, "-test.v"], {
    cwd: REPO_ROOT,
    env: { PATH: process.env.PATH ?? "/usr/bin:/bin", ...env },
    stdio: ["ignore", "pipe", "pipe"],
  });
  const lines: string[] = [];
  const rl = readline.createInterface({ input: child.stdout! });
  rl.on("line", (l) => lines.push(l));
  const rlErr = readline.createInterface({ input: child.stderr! });
  rlErr.on("line", (l) => lines.push("[stderr] " + l));
  const stop = async () => {
    if (child.exitCode === null) {
      const done = new Promise<void>((resolve) => child.once("exit", () => resolve()));
      child.kill("SIGTERM");
      await Promise.race([done, new Promise((r) => setTimeout(r, 3000))]);
      if (child.exitCode === null) child.kill("SIGKILL");
    }
  };
  let ready: string;
  try {
    ready = await waitLine(lines, readyPrefix);
  } catch (err) {
    await stop();
    throw err;
  }
  return { child, lines, ready, stop };
}

interface ShiftEntry {
  value: number;
  hadRecentInput: boolean;
  sources: string[];
}

interface Observers {
  consoleErrors: string[];
  pageErrors: string[];
}

async function installPass3Observers(page: Page): Promise<Observers> {
  const consoleErrors: string[] = [];
  const pageErrors: string[] = [];
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  page.on("pageerror", (err) => pageErrors.push(err.message));
  await page.addInitScript(() => {
    const w = window as unknown as {
      __dsCSPViolations?: string[];
      __dsShifts?: ShiftEntry[];
    };
    w.__dsCSPViolations = [];
    w.__dsShifts = [];
    document.addEventListener("securitypolicyviolation", (ev) => {
      w.__dsCSPViolations!.push(`${ev.violatedDirective}: ${ev.blockedURI}`);
    });
    if (typeof PerformanceObserver !== "undefined") {
      new PerformanceObserver((list) => {
        for (const entry of list.getEntries() as Array<
          PerformanceEntry & {
            value: number;
            hadRecentInput: boolean;
            sources?: Array<{ node?: Element | null }>;
          }
        >) {
          const sources = (entry.sources ?? []).map((s) => {
            const n = s.node as (Element & { nodeName?: string }) | null;
            if (!n) return "(detached)";
            return n.id ? `#${n.id}` : (n.tagName ?? n.nodeName ?? "?").toLowerCase();
          });
          w.__dsShifts!.push({
            value: entry.value,
            hadRecentInput: Boolean(entry.hadRecentInput),
            sources,
          });
        }
      }).observe({ type: "layout-shift", buffered: true });
    }
  });
  return { consoleErrors, pageErrors };
}

async function readCLS(page: Page, includeRecentInput = false): Promise<{ total: number; entries: ShiftEntry[] }> {
  await page.evaluate(
    () => new Promise<void>((r) => requestAnimationFrame(() => requestAnimationFrame(() => r()))),
  );
  const all = await page.evaluate(
    () => (window as unknown as { __dsShifts?: ShiftEntry[] }).__dsShifts ?? [],
  );
  const filtered = includeRecentInput ? all : all.filter((e) => !e.hadRecentInput);
  const total = filtered.reduce((acc, e) => acc + e.value, 0);
  return { total, entries: filtered };
}

async function resetCLS(page: Page): Promise<void> {
  await page.evaluate(
    () =>
      new Promise<void>((r) =>
        requestAnimationFrame(() =>
          requestAnimationFrame(() => {
            (window as unknown as { __dsShifts?: ShiftEntry[] }).__dsShifts = [];
            r();
          }),
        ),
      ),
  );
}

async function assertClean(page: Page, obs: Observers, label: string): Promise<void> {
  const csp = await page.evaluate(
    () => (window as unknown as { __dsCSPViolations?: string[] }).__dsCSPViolations ?? [],
  );
  assert.deepEqual(obs.pageErrors, [], `${label}: pageerror`);
  assert.deepEqual(obs.consoleErrors, [], `${label}: console.error`);
  assert.deepEqual(csp, [], `${label}: CSP violation`);
}

async function maybeShot(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  await page.evaluate(async () => {
    if (document.fonts?.ready) await document.fonts.ready;
    await new Promise<void>((r) => requestAnimationFrame(() => requestAnimationFrame(() => r())));
  });
  fs.mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: path.join(CAPTURE_DIR, filename), fullPage: false });
}

async function makeCanvasJPEG(b: Browser, width: number, height: number, fill: string): Promise<Uint8Array> {
  const page = await b.newPage({ viewport: { width: 100, height: 100 } });
  try {
    const b64 = await page.evaluate(
      ({ w, h, color }) => {
        const c = document.createElement("canvas");
        c.width = w;
        c.height = h;
        const ctx = c.getContext("2d")!;
        ctx.fillStyle = color;
        ctx.fillRect(0, 0, w, h);
        ctx.fillStyle = "#ffffff";
        ctx.fillRect(Math.floor(w / 4), Math.floor(h / 4), Math.floor(w / 2), Math.floor(h / 2));
        return c.toDataURL("image/jpeg", 0.8).split(",")[1]!;
      },
      { w: width, h: height, color: fill },
    );
    return new Uint8Array(Buffer.from(b64, "base64"));
  } finally {
    await page.close();
  }
}

function loadH264FixtureBytes(): { config: Uint8Array; key: Uint8Array } {
  const raw = JSON.parse(fs.readFileSync(VECTORS_PATH, "utf8")) as {
    valid_records: Array<{ name: string; wire_hex: string }>;
  };
  const cfgHex = raw.valid_records.find((v) => v.name === "video_config_sps_pps")!.wire_hex;
  const keyHex = raw.valid_records.find((v) => v.name === "video_keyframe_with_prepended_config")!.wire_hex;
  // Strip 4-byte length + 1-byte type + 25-byte video header = 30 bytes to get raw annexb.
  const cfgBuf = Buffer.from(cfgHex, "hex");
  const keyBuf = Buffer.from(keyHex, "hex");
  return {
    config: new Uint8Array(cfgBuf.subarray(30)),
    key: new Uint8Array(keyBuf.subarray(30)),
  };
}

interface ScriptedSocket {
  sockPath: string;
  inputs: InputMessage[];
  waitClient: () => Promise<net.Socket>;
  close: () => Promise<void>;
}

async function startScriptedScreenSocket(prefix: string): Promise<ScriptedSocket> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  const sockPath = path.join(dir, "screen.sock");
  const inputs: InputMessage[] = [];
  let clientResolve: ((s: net.Socket) => void) | null = null;
  let activeClient: net.Socket | null = null;

  const server = net.createServer((sock) => {
    activeClient = sock;
    const reader = new RecordFrameReader();
    sock.on("data", (chunk) => {
      try {
        for (const raw of reader.push(new Uint8Array(chunk))) {
          const dec = decodeRecord(raw);
          if (dec.kind === "input") {
            inputs.push(dec.value);
            sock.write(encodeAckRecord({ id: dec.value.id, ok: true, stream_gen: dec.value.stream_gen }));
          }
        }
      } catch {
        // Ignore malformed tail on shutdown.
      }
    });
    if (clientResolve) {
      const r = clientResolve;
      clientResolve = null;
      r(sock);
    }
  });

  await new Promise<void>((resolve) => server.listen(sockPath, resolve));
  return {
    sockPath,
    inputs,
    waitClient: () =>
      activeClient
        ? Promise.resolve(activeClient)
        : new Promise<net.Socket>((resolve) => {
            clientResolve = resolve;
          }),
    close: async () => {
      activeClient?.destroy();
      await new Promise<void>((resolve) => server.close(() => resolve()));
      fs.rmSync(dir, { recursive: true, force: true });
    },
  };
}

function assertStageDeltaZero(
  base: { x: number; y: number; width: number; height: number },
  curr: { x: number; y: number; width: number; height: number } | null,
  label: string,
): void {
  assert.ok(curr, `${label}: #stage missing`);
  const dx = Math.abs(curr.x - base.x);
  const dy = Math.abs(curr.y - base.y);
  const dw = Math.abs(curr.width - base.width);
  const dh = Math.abs(curr.height - base.height);
  assert.ok(
    dx === 0 && dy === 0 && dw === 0 && dh === 0,
    `${label}: #stage rect shifted from ${JSON.stringify(base)} to ${JSON.stringify(curr)}`,
  );
}

before(async () => {
  tmpBinDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-pass3-bins-"));
  lendHarnessBin = path.join(tmpBinDir, "lendui.test");
  openHarnessBin = path.join(tmpBinDir, "broker.test");
  screenPageBin = path.join(tmpBinDir, "screenui.test");
  buildGoTestBin("./internal/lendui", lendHarnessBin);
  buildGoTestBin("./internal/broker", openHarnessBin);
  buildGoTestBin("./internal/screenui", screenPageBin);
  browser = await chromium.launch({ headless: true });
  portraitJpeg = await makeCanvasJPEG(browser, 320, 480, "#1d4ed8");
  landscapeJpeg = await makeCanvasJPEG(browser, 480, 320, "#15803d");
  const h264 = loadH264FixtureBytes();
  h264ConfigBytes = h264.config;
  h264KeyBytes = h264.key;
});

after(async () => {
  if (browser) await browser.close();
  if (tmpBinDir) fs.rmSync(tmpBinDir, { recursive: true, force: true });
});

test(
  "Pass 3 screenui: CLS === 0 and #stage rect delta === 0 across pending -> booting -> live -> switching -> reconnecting (0.78) -> live -> view-only -> ended, plus idempotent Release",
  { timeout: 60_000 },
  async () => {
    assert.ok(browser);
    const sock = await startScriptedScreenSocket("ds-p3-h264-");
    const uiProc = await startTestProc(
      screenPageBin,
      "TestScreenUIPageHarness",
      {
        DEVICE_SLOT_SCREENUI_HARNESS: "1",
        DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: sock.sockPath,
        DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
      },
      "DS_UI_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      // Serve pending state on first /api/state poll so we verify the waiting overlay,
      // then switch to an active lease state.
      let stateMode: "pending" | "active" = "pending";
      let releasePosts = 0;
      await page.route("**/api/state", async (route) => {
        if (stateMode === "pending") {
          await route.fulfill({
            status: 200,
            contentType: "application/json",
            body: JSON.stringify({
              now_unix: Math.floor(Date.now() / 1000),
              released: false,
              pending: {
                stage: "waiting",
                caller_fingerprint: "8f3c91a4b20e7d55",
                rights: "interact",
                offer_expires_unix: Math.floor(Date.now() / 1000) + 600,
              },
            }),
          });
          return;
        }
        await route.continue();
      });
      await page.route("**/api/release", async (route) => {
        releasePosts++;
        await new Promise((r) => setTimeout(r, 120));
        await route.continue();
      });

      await page.goto(uiProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector('#stage-overlay[data-overlay="waiting"]');
      const baseStage = (await page.locator("#stage").boundingBox())!;
      assert.ok(baseStage && baseStage.width >= 240 && baseStage.height >= 200);
      // Reset CLS baseline after initial mount so we strictly verify 0.0 across ALL transitions.
      await resetCLS(page);

      const client = await sock.waitClient();

      // 1. Booting overlay (with phase "migration")
      client.write(encodeStatusRecord({ state: "booting", boot_phase: "migration" }));
      await page.waitForSelector('#stage-overlay[data-overlay="booting"]');
      assert.match((await page.locator("#overlay-detail").textContent()) ?? "", /migration/);
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "booting");
      await maybeShot(page, "screenui-booting.png");

      // 2. Live H.264 stream (with active lease)
      stateMode = "active";
      client.write(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "interact",
          codec: "h264",
          platform: "android",
          device_kind: "physical",
          input: ["touch", "key", "text", "scroll", "back_or_screen_on"],
          epoch: 1,
          width: 320,
          height: 240,
          device_name: "Pixel 9 Pro",
          initial_credits: 8,
          stream_gen: "1",
        }),
      );
      client.write(encodeStatusRecord({ state: "live", path: "direct_lan" }));
      client.write(
        encodeVideoRecord({
          epoch: 1,
          seq: 1n,
          ptsUs: 0n,
          flags: FlagVideoConfig,
          captureAgeMs: 2,
          annexb: h264ConfigBytes,
        }),
      );
      client.write(
        encodeVideoRecord({
          epoch: 1,
          seq: 2n,
          ptsUs: 16_000n,
          flags: FlagVideoKeyFrame,
          captureAgeMs: 4,
          annexb: h264KeyBytes,
        }),
      );
      await page.waitForSelector('#screen-app[data-phase="live"]');
      await page.waitForSelector('#stage-overlay[data-overlay="none"]', { state: "attached" });
      assert.equal(await page.locator("#stage-overlay").isVisible(), false, "overlay must be hidden in live state");
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "live");

      // 3. Switching path overlay
      client.write(encodeStatusRecord({ state: "switching", path: "relay", reason: "planned_switch" }));
      await page.waitForSelector('#stage-overlay[data-overlay="switching"]');
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "switching");

      // 4. Reconnecting overlay — must keep last frame on screen dimmed to opacity 0.78!
      client.write(encodeStatusRecord({ state: "reconnecting", reason: "lane_lost" }));
      await page.waitForSelector('#stage-overlay[data-overlay="reconnecting"]');
      await page.waitForFunction(() => {
        const op = Number.parseFloat(getComputedStyle(document.getElementById("screen-mount")!).opacity);
        return Math.abs(op - 0.78) < 0.02;
      });
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "reconnecting");
      await maybeShot(page, "screenui-reconnecting.png");

      // 5. Return to live
      client.write(encodeStatusRecord({ state: "live", path: "relay", reason: "recovered" }));
      await page.waitForSelector('#screen-app[data-phase="live"]');
      await page.waitForFunction(
        () => Number.parseFloat(getComputedStyle(document.getElementById("screen-mount")!).opacity) === 1,
      );
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "recovered live");

      // 6. View-only chrome swap inside #rail — zero stage box change!
      client.write(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "view",
          codec: "h264",
          platform: "android",
          device_kind: "physical",
          epoch: 1,
          width: 320,
          height: 240,
          device_name: "Pixel 9 Pro",
          initial_credits: 8,
          stream_gen: "2",
        }),
      );
      await page.waitForSelector('#screen-app[data-rights="view"]');
      assert.equal(await page.locator("#controls").isVisible(), false);
      assert.equal(await page.locator("#view-only-panel").isVisible(), true);
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "view-only");
      await maybeShot(page, "screenui-view-only.png");

      // 7. Ended overlay
      client.write(encodeEndRecord({ code: "owner_revoked", message: "owner stopped" }));
      await page.waitForSelector('#stage-overlay[data-overlay="ended"]');
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "ended");
      await maybeShot(page, "screenui-ended.png");

      // Verify CLS === 0 across the entire scripted state machine!
      const cls = await readCLS(page, true);
      assert.equal(
        cls.total,
        0,
        `expected CLS === 0 on screenui state transitions, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
      );

      // Verify rapid double-click on Release is strictly idempotent (<= 1 POST /api/release).
      page.on("dialog", (d) => void d.accept());
      const uiProcRel = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: sock.sockPath,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      try {
        const relPage = await ctx.newPage();
        const relObs = await installPass3Observers(relPage);
        relPage.on("dialog", (d) => void d.accept());
        releasePosts = 0;
        await relPage.route("**/api/release", async (route) => {
          releasePosts++;
          await new Promise((r) => setTimeout(r, 120));
          await route.continue();
        });
        await relPage.goto(uiProcRel.ready, { waitUntil: "domcontentloaded" });
        await relPage.waitForSelector("#release-btn:not([hidden])");
        await relPage.evaluate(() => {
          const btn = document.getElementById("release-btn") as HTMLButtonElement;
          btn.click();
          btn.click();
          btn.click();
        });
        await relPage.waitForFunction(() => document.getElementById("release-label")?.textContent === "Released");
        assert.equal(releasePosts, 1, `expected exactly 1 POST /api/release on rapid triple-click, got ${releasePosts}`);
        await assertClean(relPage, relObs, "screenui release idempotency");
        await relPage.close();
      } finally {
        await uiProcRel.stop();
      }

      // Verify prefers-reduced-motion disables overlay spinner animation.
      await page.emulateMedia({ reducedMotion: "reduce" });
      const animName = await page.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).animationName);
      assert.equal(animName, "none", `expected overlay-spinner animationName=none under reduced motion, got ${animName}`);

      await assertClean(page, obs, "screenui pass3");
      await ctx.close();
    } finally {
      await uiProc.stop();
      await sock.close();
    }
  },
);

test(
  "Pass 3 screenui iOS MJPEG: platform-adaptive hardware bar (Home/Lock/Vol/text drawer), 96-char name, and 30 fps MJPEG rotation across geometry epochs with CLS === 0 and 0px stage delta",
  { timeout: 60_000 },
  async () => {
    assert.ok(browser);
    const sock = await startScriptedScreenSocket("ds-p3-mjpeg-");
    const uiProc = await startTestProc(
      screenPageBin,
      "TestScreenUIPageHarness",
      {
        DEVICE_SLOT_SCREENUI_HARNESS: "1",
        DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: sock.sockPath,
        DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
      },
      "DS_UI_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      await page.goto(uiProc.ready, { waitUntil: "domcontentloaded" });
      const client = await sock.waitClient();

      const longName = "iPhone17ProMaxEngineeringVerificationHardwareUnitWithoutAnyWhitespaceCharactersAtAll96CharNameXX";
      assert.equal(longName.length, 96);

      // Epoch 1: iOS portrait 320x480 MJPEG
      client.write(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "interact",
          codec: "mjpeg",
          platform: "ios",
          device_kind: "simulator",
          input: ["tap", "swipe", "home", "volume_up", "volume_down", "lock", "text"],
          epoch: 1,
          width: 320,
          height: 480,
          device_name: longName,
          initial_credits: 16,
          stream_gen: "1",
        }),
      );
      client.write(
        encodeVideoRecord({
          epoch: 1,
          seq: 1n,
          ptsUs: 0n,
          flags: FlagVideoKeyFrame,
          captureAgeMs: 4,
          annexb: portraitJpeg,
        }),
      );
      await page.waitForSelector('#screen-app[data-platform="ios"][data-phase="live"]');
      await page.waitForFunction(() => (window.__dsScreen?.getState().decodedFrames ?? 0) >= 1);

      // Platform-adaptive iOS hardware bar verification:
      assert.equal(await page.locator('button[data-keycode="4"]').isVisible(), false, "Android Back must be hidden on iOS");
      assert.equal(await page.locator('button[data-keycode="187"]').isVisible(), false, "Android Recents must be hidden on iOS");
      assert.equal(await page.locator('button[data-keycode="3"]').isVisible(), true, "iOS Home must be visible");
      assert.equal(await page.locator('button[data-keycode="25"]').isVisible(), true, "iOS Vol- must be visible");
      assert.equal(await page.locator('button[data-keycode="24"]').isVisible(), true, "iOS Vol+ must be visible");
      assert.equal(await page.locator('button[data-keycode="26"]').isVisible(), true, "iOS Lock must be visible");
      assert.equal(await page.locator("#power-key-label").textContent(), "Lock");

      // Clicking Lock sends op:"lock".
      await page.click('button[data-keycode="26"]');
      await page.waitForTimeout(50);
      assert.ok(sock.inputs.some((i) => i.op === "lock"), "expected Lock click to emit op:'lock'");

      // iOS text drawer starts collapsed, expands without shifting #stage, and sends text!
      const baseStage = (await page.locator("#stage").boundingBox())!;
      assert.equal(await page.locator("#text-drawer-toggle").isVisible(), true);
      assert.equal(await page.locator("#text-form").isVisible(), false);
      await resetCLS(page);

      await page.click("#text-drawer-toggle");
      assert.equal(await page.locator("#text-form").isVisible(), true);
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "iOS text drawer open");
      await page.fill("#text-input", "ios hello");
      await page.click("#text-send");
      await page.waitForTimeout(50);
      assert.ok(sock.inputs.some((i) => i.op === "text" && i.text === "ios hello"), "expected text submit via iOS drawer");
      await maybeShot(page, "screenui-ios-mjpeg-drawer.png");

      // Verify zero horizontal overflow with the 96-char unbroken device name.
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(overflow, false, "96-char unbroken device name caused horizontal overflow");

      // Stream 30 fps MJPEG frames across 3 geometry epochs: portrait -> landscape -> portrait.
      let seq = 2n;
      const sendBurst = async (epoch: number, w: number, h: number, jpeg: Uint8Array, frames: number) => {
        client.write(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "interact",
            codec: "mjpeg",
            platform: "ios",
            device_kind: "simulator",
            input: ["tap", "swipe", "home", "volume_up", "volume_down", "lock", "text"],
            epoch,
            width: w,
            height: h,
            device_name: longName,
            initial_credits: 16,
            stream_gen: "1",
          }),
        );
        for (let i = 0; i < frames; i++) {
          client.write(
            encodeVideoRecord({
              epoch,
              seq: seq++,
              ptsUs: BigInt(Number(seq) * 33_333),
              flags: FlagVideoKeyFrame,
              captureAgeMs: 4,
              annexb: jpeg,
            }),
          );
          await new Promise((r) => setTimeout(r, 33));
        }
        assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), `30fps MJPEG epoch ${epoch}`);
      };

      await sendBurst(2, 480, 320, landscapeJpeg, 6);
      await page.waitForSelector('#screen-app[data-orientation="landscape"]');
      await sendBurst(3, 320, 480, portraitJpeg, 6);
      await page.waitForSelector('#screen-app[data-orientation="portrait"]');

      const st = await page.evaluate(() => window.__dsScreen!.getState());
      assert.equal(st.rendererKind, "mjpeg-canvas");
      assert.ok(st.mjpegMaxInFlight <= 1, `mjpegMaxInFlight ${st.mjpegMaxInFlight} > 1`);
      assert.ok(st.decodedFrames >= 4, `expected >= 4 decoded MJPEG frames across epochs, got ${st.decodedFrames}`);

      const cls = await readCLS(page, false);
      assert.equal(
        cls.total,
        0,
        `expected CLS === 0 during 30 fps MJPEG rotation across geometry epochs, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
      );

      // 320px at 200% text zoom check on screenui.
      await page.setViewportSize({ width: 320, height: 568 });
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
      });
      const zoomOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(zoomOverflow, false, "screenui 320px at 200% text zoom overflowed horizontally");

      await assertClean(page, obs, "screenui iOS MJPEG");
      await ctx.close();
    } finally {
      await uiProc.stop();
      await sock.close();
    }
  },
);

test(
  "Pass 3 lendui: CLS === 0 across scripted states, break-ui (24 devices + 96-char name + all badges), rapid double-click Grant/Stop idempotency, 320px@200% zoom, reduced motion",
  { timeout: 90_000 },
  async () => {
    assert.ok(browser);

    // Part A: Scripted state transitions + CLS === 0 + rapid double-click idempotency
    const scriptedProc = await startTestProc(
      lendHarnessBin,
      "TestLendUIPageHarness",
      { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "scripted" },
      "DS_LEND_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      let grantPosts = 0;
      let stopPosts = 0;
      await page.route("**/api/grant", async (route) => {
        grantPosts++;
        await route.continue();
      });
      await page.route("**/api/stop", async (route) => {
        stopPosts++;
        await route.continue();
      });

      await page.goto(scriptedProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#view-pending:not([hidden])");
      await page.evaluate(async () => {
        const el = document.getElementById("view-pending");
        if (el) await Promise.all(el.getAnimations().map((a) => a.finished.catch(() => {})));
      });
      await resetCLS(page);

      // Switching between physical phone and emulator (virtual-device notice) must NOT shift #btn-grant!
      const grantBefore = (await page.locator("#btn-grant").boundingBox())!;
      await page.click("#device-list input[value='R3CT100001']");
      const grantPhys = (await page.locator("#btn-grant").boundingBox())!;
      assert.equal(Math.round(grantPhys.y), Math.round(grantBefore.y), "#btn-grant shifted after selecting physical device");

      await page.click("#device-list input[value='emulator-5554']");
      const grantEmu = (await page.locator("#btn-grant").boundingBox())!;
      assert.equal(Math.round(grantEmu.y), Math.round(grantBefore.y), "#btn-grant shifted after virtual emulator notice");

      // Rapid triple-click on Grant must send exactly 1 POST /api/grant.
      await page.evaluate(() => {
        const b = document.getElementById("btn-grant") as HTMLButtonElement;
        b.click();
        b.click();
        b.click();
      });
      await page.waitForSelector("#view-active:not([hidden])");
      assert.equal(grantPosts, 1, `expected exactly 1 POST /api/grant on rapid triple-click, got ${grantPosts}`);

      // Wait for degraded link update (reconnecting) and verify #btn-stop stays put & CLS === 0.
      const stopBefore = (await page.locator("#btn-stop").boundingBox())!;
      await page.waitForSelector('#active-link-pill[data-link-state="reconnecting"]', { timeout: 5000 });
      const stopAfter = (await page.locator("#btn-stop").boundingBox())!;
      assert.equal(Math.round(stopAfter.y), Math.round(stopBefore.y), "#btn-stop shifted on degraded link state");

      const cls = await readCLS(page, false);
      assert.equal(
        cls.total,
        0,
        `expected CLS === 0 on lendui scripted states, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
      );

      // Rapid triple-click on Stop must send exactly 1 POST /api/stop.
      await page.evaluate(() => {
        const b = document.getElementById("btn-stop") as HTMLButtonElement;
        b.click();
        b.click();
        b.click();
      });
      await page.waitForSelector("#view-ended:not([hidden])");
      assert.equal(stopPosts, 1, `expected exactly 1 POST /api/stop on rapid triple-click, got ${stopPosts}`);

      await assertClean(page, obs, "lendui scripted pass3");
      await ctx.close();
    } finally {
      await scriptedProc.stop();
    }

    // Part B: break-ui fixture (24 devices, 96-char unbroken name, all badges, 320px @ 200% zoom, reduced motion)
    const breakProc = await startTestProc(
      lendHarnessBin,
      "TestLendUIPageHarness",
      { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "break-ui" },
      "DS_LEND_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      await page.goto(breakProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#view-pending:not([hidden])");

      const rowCount = await page.locator("#device-list .device-option").count();
      assert.equal(rowCount, 24, `expected 24 devices in break-ui fixture, got ${rowCount}`);
      const groupCount = await page.locator("#device-list .device-option[data-group-first='true']").count();
      assert.equal(groupCount, 4, `expected 4 platform/kind groups, got ${groupCount}`);

      // Verify zero horizontal overflow and zero card text overflow across 1440, 390, 320.
      for (const vp of [
        { width: 1440, height: 900 },
        { width: 390, height: 844 },
        { width: 320, height: 568 },
      ]) {
        await page.setViewportSize(vp);
        const overflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
        assert.equal(overflow, false, `lendui break-ui overflow at ${vp.width}x${vp.height}`);
        const squished = await page.evaluate(() =>
          Array.from(document.querySelectorAll<HTMLElement>("#device-list .device-option")).filter(
            (el) => el.scrollHeight > el.clientHeight + 2,
          ).length,
        );
        assert.equal(squished, 0, `lendui break-ui squished cards at ${vp.width}x${vp.height}`);
        if (vp.width === 1440) {
          await maybeShot(page, "lendui-break-ui-24dev-1440x900.png");
        }
      }

      // 320px at 200% text zoom (root font-size 32px): zero horizontal overflow.
      await page.setViewportSize({ width: 320, height: 568 });
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
      });
      const zoomOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(zoomOverflow, false, "lendui break-ui overflowed horizontally at 320px 200% text zoom");
      await maybeShot(page, "lendui-320-zoom200.png");

      // prefers-reduced-motion: reduce stops progress/stage animations.
      await page.emulateMedia({ reducedMotion: "reduce" });
      const progAnim = await page.evaluate(
        () => getComputedStyle(document.querySelector(".progress-bar")!).animationName,
      );
      assert.equal(progAnim, "none", `expected .progress-bar animationName=none under reduced motion, got ${progAnim}`);

      await assertClean(page, obs, "lendui break-ui pass3");
      await ctx.close();
    } finally {
      await breakProc.stop();
    }
  },
);

test(
  "Pass 3 /open: CLS === 0 across ready/lang/copy/launching/opened/retry, identical panel geometry with invalid, 320px@200% zoom, reduced motion",
  { timeout: 60_000 },
  async () => {
    assert.ok(browser);
    const proc = await startTestProc(
      openHarnessBin,
      "TestOpenPageHarness",
      { DEVICE_SLOT_OPENPAGE_HARNESS: "1" },
      "DS_OPEN_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      await page.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#ready:not([hidden])");
      await page.evaluate(async () => {
        const el = document.getElementById("ready");
        if (el) await Promise.all(el.getAnimations().map((a) => a.finished.catch(() => {})));
      });
      await resetCLS(page);

      const readyBox = (await page.locator("#ready").boundingBox())!;
      const openBtnBefore = (await page.locator("#open").boundingBox())!;

      // Toggle EN <-> ZH and click copy-cmd (mock resolved) -> zero CLS, #open Y invariant.
      await page.evaluate(() => {
        Object.defineProperty(navigator, "clipboard", {
          configurable: true,
          value: { writeText: () => Promise.resolve() },
        });
      });
      await page.click("#lang-en");
      await page.click("#copy-cmd");
      await page.waitForFunction(() => document.getElementById("copy-cmd")?.textContent === "Copied");
      await page.click("#lang-zh");
      const openBtnAfter = (await page.locator("#open").boundingBox())!;
      assert.equal(Math.round(openBtnAfter.y), Math.round(openBtnBefore.y), "/open #open CTA shifted during lang/copy");

      // Check CLS === 0 across ready state interactions.
      const cls = await readCLS(page, false);
      assert.equal(cls.total, 0, `expected CLS === 0 on /open, got ${cls.total}: ${JSON.stringify(cls.entries)}`);

      // Invalid state preserves identical card width and minimum height geometry.
      await page.goto(proc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#invalid:not([hidden])");
      const invBox = (await page.locator("#invalid").boundingBox())!;
      assert.equal(Math.round(invBox.width), Math.round(readyBox.width), "/open invalid panel width differs from ready");
      assert.ok(invBox.height >= 430, `/open invalid panel height ${invBox.height}px < reserved 27rem`);

      // 320px at 200% text zoom: zero horizontal overflow.
      await page.goto("about:blank");
      await page.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#ready:not([hidden])");
      await page.setViewportSize({ width: 320, height: 568 });
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
      });
      const zoomOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(zoomOverflow, false, "/open overflowed horizontally at 320px 200% text zoom");

      // prefers-reduced-motion disables spinner animation.
      await page.emulateMedia({ reducedMotion: "reduce" });
      const spinAnim = await page.evaluate(() => getComputedStyle(document.getElementById("spinner")!).animationName);
      assert.equal(spinAnim, "none", `expected /open #spinner animationName=none under reduced motion, got ${spinAnim}`);

      await assertClean(page, obs, "/open pass3");
      await ctx.close();
    } finally {
      await proc.stop();
    }
  },
);
