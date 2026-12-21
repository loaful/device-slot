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
                lend_web_url: "https://relay.example.test/slot/open#v=2&r=testcopy123",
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
      // Waiting state exposes one-click copy of lend link (strictly in memory; zero <a href> or storage leak).
      assert.equal(await page.locator("#btn-copy-lend-link").isVisible(), true, "waiting overlay must show #btn-copy-lend-link");
      assert.equal(
        await page.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).display),
        "none",
        "waiting overlay must hide spinner in favor of static icon",
      );
      await page.evaluate(() => {
        const w = window as unknown as { __dsCopied?: string[] };
        w.__dsCopied = [];
        Object.defineProperty(navigator, "clipboard", {
          configurable: true,
          value: {
            writeText: (t: string) => {
              w.__dsCopied!.push(t);
              return Promise.resolve();
            },
          },
        });
      });
      await page.click("#btn-copy-lend-link");
      await page.waitForFunction(() => document.getElementById("copy-lend-label")?.textContent === "Link copied");
      const copiedLend = await page.evaluate(() => ({
        copied: (window as unknown as { __dsCopied?: string[] }).__dsCopied ?? [],
        anchors: Array.from(document.querySelectorAll("a[href]")).map((a) => a.getAttribute("href")),
        localKeys: Object.keys(window.localStorage),
        sessionVals: Object.values(window.sessionStorage),
      }));
      assert.deepEqual(copiedLend.copied, ["https://relay.example.test/slot/open#v=2&r=testcopy123"]);
      assert.equal(copiedLend.anchors.some((h) => h?.includes("testcopy123")), false, "lend_web_url must never appear in <a href>");
      assert.equal(copiedLend.sessionVals.some((v) => v.includes("testcopy123")), false, "lend_web_url must never be stored in sessionStorage");
      assert.equal(copiedLend.localKeys.length, 0, "screenui must not write localStorage");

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
      assert.equal(await page.locator("#insp-device").textContent(), "Pixel 9 Pro");
      assert.match((await page.locator("#insp-resolution").textContent()) ?? "", /320×240/);
      assert.match((await page.locator("#insp-codec").textContent()) ?? "", /H\.264/);
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "view-only");
      await maybeShot(page, "screenui-view-only.png");

      // 7. Ended overlay: real production wire RecordEnd codes (preempted, lease_expired, slot_offline,
      // screen_budget_exhausted, capability_unsupported/wda_unavailable) render plain-language EN & ZH titles
      // & details (with conditional WDA CLI wording), hide the spinner, show the static 1.5px icon, and preserve raw endCode!
      const realEndCases: Array<{
        code: string;
        message: string;
        titleEN: string;
        detailMatchEN: RegExp;
        titleZH: string;
        detailMatchZH: RegExp;
      }> = [
        {
          code: "preempted",
          message: "access revoked",
          titleEN: "Session stopped",
          detailMatchEN: /revoked or replaced/,
          titleZH: "会话已停止",
          detailMatchZH: /撤销.*接管/,
        },
        {
          code: "lease_expired",
          message: "lease expired",
          titleEN: "Lease expired",
          detailMatchEN: /lease duration ended/i,
          titleZH: "租约已到期",
          detailMatchZH: /借用时长/,
        },
        {
          code: "slot_offline",
          message: "device disconnected",
          titleEN: "Device disconnected",
          detailMatchEN: /offline|stopped/i,
          titleZH: "设备已断开连接",
          detailMatchZH: /离线|中断/,
        },
        {
          code: "screen_budget_exhausted",
          message: "budget reached",
          titleEN: "Stream limit reached",
          detailMatchEN: /may stay active/i,
          titleZH: "画面传输已达上限",
          detailMatchZH: /可能仍保持在线/,
        },
        {
          code: "capability_unsupported",
          message: "wda_unavailable(runner_failed)",
          titleEN: "Screen stream unavailable",
          detailMatchEN: /may still be active/i,
          titleZH: "屏幕画面不可用",
          detailMatchZH: /可能仍保持在线/,
        },
      ];
      for (const ec of realEndCases) {
        client.write(encodeEndRecord({ code: ec.code, message: ec.message }));
        await page.waitForFunction(
          (wantCode) => (document.getElementById("screen-status")?.textContent ?? "").includes(`"endCode":"${wantCode}"`),
          ec.code,
          { timeout: 5000 },
        );
        assert.equal(await page.locator("#stage-overlay").getAttribute("data-overlay"), "ended");
        assert.equal(await page.locator("#conn-state").textContent(), "Ended");
        assert.equal(await page.locator("#overlay-title").textContent(), ec.titleEN, `EN title for ${ec.code}`);
        assert.match((await page.locator("#overlay-detail").textContent()) ?? "", ec.detailMatchEN, `EN detail for ${ec.code}`);
        assert.equal(
          await page.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).display),
          "none",
          "ended overlay must hide spinner rather than showing a frozen ring",
        );
        assert.equal(await page.locator("#overlay-icon-ended").isVisible(), true, "ended overlay must show static error icon");
        assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), `ended ${ec.code}`);
      }
      await maybeShot(page, "screenui-ended.png");

      // Verify CLS === 0 across the entire scripted state machine!
      const cls = await readCLS(page, true);
      assert.equal(
        cls.total,
        0,
        `expected CLS === 0 on screenui state transitions, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
      );

      // Verify bilingual ZH/EN switch on screenui ended & view-only states (and restore EN for subsequent checks).
      await page.click("#lang-zh");
      assert.equal(await page.locator("#conn-state").textContent(), "已结束");
      assert.equal(await page.locator("#overlay-title").textContent(), "屏幕画面不可用");
      assert.match((await page.locator("#overlay-detail").textContent()) ?? "", /可能仍保持在线/);
      assert.equal(await page.locator("#view-only-badge").textContent(), "仅查看");
      await page.click("#lang-en");
      assert.equal(await page.locator("#conn-state").textContent(), "Ended");

      // S3-1 & S3-4 regression:
      // (1) At 320x568 coarse pointer, delaying initial pending /api/state by 700ms AND letting Copy lend link's
      //     natural 2.2s confirmation timer expire MUST record CLS === 0 (hadRecentInput=false).
      // (2) At 320x568 with 200% text zoom (root fontSize=32px), delayed Connecting->Waiting MUST record CLS === 0
      //     AND #btn-copy-lend-link MUST be reachable and clickable inside #stage without being clipped off.
      // (3) Closing the screen transport + invalidating /api/state before Hello AND failing initial /ws handshake
      //     (HTTP 429) while /api/state is healthy MUST exit Connecting into plain-language Ended!
      const waitSock = await startScriptedScreenSocket("ds-p3-s31-");
      const waitUI = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: waitSock.sockPath,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      try {
        const waitCtx = await browser.newContext({
          viewport: { width: 320, height: 568 },
          hasTouch: true,
          isMobile: true,
        });
        try {
          const waitPage = await waitCtx.newPage();
          const waitObs = await installPass3Observers(waitPage);
          let failAPI = false;
          let delayedFirstPending = false;
          await waitPage.route(
            (url) => url.pathname === "/api/state",
            async (route) => {
              if (failAPI) {
                await route.fulfill({ status: 401, contentType: "application/json", body: '{"error":"unauthorized"}' });
                return;
              }
              if (!delayedFirstPending) {
                delayedFirstPending = true;
                await new Promise((r) => setTimeout(r, 700));
              }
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
                    lend_web_url: "https://relay.example.test/slot/open#v=2&r=s31check",
                  },
                }),
              });
            },
          );

          await waitPage.goto(waitUI.ready, { waitUntil: "domcontentloaded" });
          await waitPage.evaluate(() => {
            Object.defineProperty(navigator, "clipboard", {
              configurable: true,
              value: { writeText: () => Promise.resolve() },
            });
          });
          await waitPage.waitForSelector('#stage-overlay[data-overlay="connecting"]');
          await resetCLS(waitPage);
          await waitPage.waitForSelector('#stage-overlay[data-overlay="waiting"]', { timeout: 5000 });
          assert.equal(delayedFirstPending, true, "S3-1: expected delayed pending /api/state branch to run");

          // Click Copy lend link and wait past the natural 2.2s confirmation reset (outside 500ms hadRecentInput).
          await waitPage.click("#btn-copy-lend-link");
          await waitPage.waitForFunction(() => document.getElementById("copy-lend-label")?.textContent === "Link copied");
          await waitPage.waitForFunction(
            () => document.getElementById("copy-lend-label")?.textContent === "Copy lend link",
            null,
            { timeout: 5000 },
          );
          const waitCLS = await readCLS(waitPage, false);
          assert.equal(
            waitCLS.total,
            0,
            `S3-1: expected CLS === 0 on 320x568 delayed Connecting->Waiting + 2.2s copy reset, got ${waitCLS.total}: ${JSON.stringify(waitCLS.entries)}`,
          );
          await assertClean(waitPage, waitObs, "screenui S3-1 320x568 delayed Connecting->Waiting + copy reset");

          // S3-4a: Close the open WS before Hello AND invalidate /api/state -> must exit cleanly to Ended overlay.
          const waitClient = await waitSock.waitClient();
          failAPI = true;
          waitClient.destroy();
          await waitPage.waitForSelector('#screen-app[data-phase="ended"]', { timeout: 5000 });
          assert.equal(await waitPage.locator("#stage-overlay").getAttribute("data-overlay"), "ended");
          assert.equal(await waitPage.locator("#conn-state").textContent(), "Ended");
          assert.equal(await waitPage.locator("#overlay-title").textContent(), "Session ended");
          assert.equal(
            await waitPage.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).display),
            "none",
            "S3-4: waiting session termination before Hello must hide spinner",
          );
          await waitPage.unrouteAll({ behavior: "ignoreErrors" });
          assert.deepEqual(waitObs.pageErrors, [], "S3-4: unexpected pageerror");
          const waitCSP = await waitPage.evaluate(
            () => (window as unknown as { __dsCSPViolations?: string[] }).__dsCSPViolations ?? [],
          );
          assert.deepEqual(waitCSP, [], "S3-4: unexpected CSP violation");
        } finally {
          await waitCtx.close();
        }
      } finally {
        await waitUI.stop();
        await waitSock.close();
      }

      // S3-1 (320x568@200% zoom): delayed Connecting->Waiting must keep CLS === 0 and #btn-copy-lend-link clickable!
      const zoomWaitSock = await startScriptedScreenSocket("ds-p3-s31z-");
      const zoomWaitUI = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: zoomWaitSock.sockPath,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      try {
        const zCtx = await browser.newContext({ viewport: { width: 320, height: 568 } });
        try {
          const zPage = await zCtx.newPage();
          const zObs = await installPass3Observers(zPage);
          let delayedZoomPending = false;
          await zPage.route(
            (url) => url.pathname === "/api/state",
            async (route) => {
              if (!delayedZoomPending) {
                delayedZoomPending = true;
                await new Promise((r) => setTimeout(r, 700));
              }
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
                    lend_web_url: "https://relay.example.test/slot/open#v=2&r=zoomcopy",
                  },
                }),
              });
            },
          );
          await zPage.goto(zoomWaitUI.ready, { waitUntil: "domcontentloaded" });
          await zPage.evaluate(() => {
            document.documentElement.style.fontSize = "32px";
            Object.defineProperty(navigator, "clipboard", {
              configurable: true,
              value: { writeText: () => Promise.resolve() },
            });
          });
          await zPage.waitForSelector('#stage-overlay[data-overlay="connecting"]');
          await resetCLS(zPage);
          await zPage.waitForSelector('#stage-overlay[data-overlay="waiting"]', { timeout: 5000 });
          const zCLS = await readCLS(zPage, false);
          assert.equal(
            zCLS.total,
            0,
            `S3-1 (320x568@200%): expected CLS === 0 on delayed Connecting->Waiting, got ${zCLS.total}: ${JSON.stringify(zCLS.entries)}`,
          );
          // Clicking #btn-copy-lend-link must succeed (not clipped unreachable below #stage).
          await zPage.locator("#btn-copy-lend-link").click({ timeout: 3000 });
          await zPage.waitForFunction(() => document.getElementById("copy-lend-label")?.textContent === "Link copied");
          await zPage.unrouteAll({ behavior: "ignoreErrors" });
          await assertClean(zPage, zObs, "screenui S3-1 320x568@200% waiting zoom");
        } finally {
          await zCtx.close();
        }
      } finally {
        await zoomWaitUI.stop();
        await zoomWaitSock.close();
      }

      // S3-4b: Initial /ws upgrade failure (e.g., HTTP 429 maxActiveStreams) with healthy /api/state (no pending offer)
      // must exit Connecting into plain-language Ended rather than spinning forever.
      const failWSSock = await startScriptedScreenSocket("ds-p3-s34ws-");
      const failWSUI = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: failWSSock.sockPath,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      try {
        const wsCtx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
        try {
          const wsPage = await wsCtx.newPage();
          const wsObs = await installPass3Observers(wsPage);
          await wsPage.route(
            (url) => url.pathname === "/api/state",
            async (route) => {
              await route.fulfill({
                status: 200,
                contentType: "application/json",
                body: JSON.stringify({
                  now_unix: Math.floor(Date.now() / 1000),
                  released: false,
                }),
              });
            },
          );
          // Reject the initial WebSocket handshake immediately (simulating HTTP 429 maxActiveStreams).
          await wsPage.routeWebSocket(/\/ws$/, (ws) => {
            ws.close({ code: 1008, reason: "too many streams" });
          });
          await wsPage.goto(failWSUI.ready, { waitUntil: "domcontentloaded" });
          await wsPage.waitForSelector('#screen-app[data-phase="ended"]', { timeout: 5000 });
          assert.equal(await wsPage.locator("#stage-overlay").getAttribute("data-overlay"), "ended");
          assert.equal(await wsPage.locator("#overlay-title").textContent(), "Stream disconnected");
          assert.equal(
            await wsPage.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).display),
            "none",
            "S3-4b: initial WS handshake failure must hide spinner",
          );
          await wsPage.unrouteAll({ behavior: "ignoreErrors" });
          assert.deepEqual(wsObs.pageErrors, [], "S3-4b: unexpected pageerror");
        } finally {
          await wsCtx.close();
        }
      } finally {
        await failWSUI.stop();
        await failWSSock.close();
      }

      // Verify showFatal on reused/missing boot link exits Connecting… into plain-language ended overlay (both EN & ZH).
      const fatalCtx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      try {
        const fatalPage = await fatalCtx.newPage();
        const fatalObs = await installPass3Observers(fatalPage);
        await fatalPage.goto(new URL(uiProc.ready).origin + "/", { waitUntil: "domcontentloaded" });
        await fatalPage.waitForSelector('#screen-app[data-phase="ended"]');
        assert.equal(await fatalPage.locator("#conn-state").textContent(), "Unavailable");
        assert.equal(await fatalPage.locator("#stage-overlay").getAttribute("data-overlay"), "ended");
        assert.equal(await fatalPage.locator("#overlay-title").textContent(), "Link already used");
        assert.equal(
          await fatalPage.evaluate(() => getComputedStyle(document.getElementById("overlay-spinner")!).display),
          "none",
          "fatal state must stop and hide Connecting spinner",
        );
        assert.equal(await fatalPage.locator("#overlay-icon-ended").isVisible(), true);
        assert.ok(((await fatalPage.locator("#screen-status").textContent()) ?? "").includes("already used"));
        await fatalPage.click("#lang-zh");
        assert.equal(await fatalPage.locator("#conn-state").textContent(), "不可用");
        assert.equal(await fatalPage.locator("#overlay-title").textContent(), "会话链接已失效");
        await assertClean(fatalPage, fatalObs, "screenui showFatal state");
      } finally {
        await fatalCtx.close();
      }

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

      // S2-4: Pressing Escape on focused #screen-mount under iOS Hello (no "key" op) MUST stay
      // unconsumed (defaultPrevented === false) and send zero Android "key" records!
      const beforeEscCount = sock.inputs.length;
      const escPrevented = await page.evaluate(() => {
        const mount = document.getElementById("screen-mount")!;
        mount.focus();
        const ev = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
        mount.dispatchEvent(ev);
        return ev.defaultPrevented;
      });
      await page.waitForTimeout(50);
      assert.equal(escPrevented, false, "unsupported iOS Escape key must not call preventDefault()");
      assert.equal(
        sock.inputs.slice(beforeEscCount).filter((i) => i.op === "key").length,
        0,
        `iOS Escape emitted unsupported Android key record: ${JSON.stringify(sock.inputs.slice(beforeEscCount).map((i) => i.op))}`,
      );

      // iOS text drawer starts collapsed ("Keyboard", never duplicate "Send text"), expands without shifting #stage, and sends text!
      const baseStage = (await page.locator("#stage").boundingBox())!;
      assert.equal(await page.locator("#text-drawer-toggle").isVisible(), true);
      assert.equal(await page.locator("#text-drawer-label").textContent(), "Keyboard");
      assert.equal(await page.locator("#text-form").isVisible(), false);
      await resetCLS(page);

      await page.click("#text-drawer-toggle");
      assert.equal(await page.locator("#text-drawer-label").textContent(), "Hide keyboard");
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

      // S4-3: Steady 30 fps MJPEG zero-frame-drop measurement over 60 consecutive realistic frames
      // (2.0 s @ 33.3 ms cadence, alternating realistic bright-white & dark mobile frames, zero pixel readback).
      const realisticJpegs = await page.evaluate(() => {
        const make = (light: boolean) => {
          const c = document.createElement("canvas");
          c.width = 320;
          c.height = 480;
          const g = c.getContext("2d")!;
          g.fillStyle = light ? "#f2f2f7" : "#0b0c10";
          g.fillRect(0, 0, 320, 480);
          g.fillStyle = light ? "#ffffff" : "#181a20";
          g.fillRect(16, 64, 288, 120);
          g.fillStyle = light ? "#111318" : "#f3f5f8";
          g.font = "600 18px sans-serif";
          g.fillText(light ? "Account & Security" : "Live Inspector", 28, 106);
          g.fillStyle = "#0a84ff";
          g.fillRect(28, 220, 264, 44);
          return c.toDataURL("image/jpeg", 0.85).split(",")[1]!;
        };
        return [make(true), make(false)];
      });
      const steadyLightJpeg = new Uint8Array(Buffer.from(realisticJpegs[0]!, "base64"));
      const steadyDarkJpeg = new Uint8Array(Buffer.from(realisticJpegs[1]!, "base64"));

      // Let epoch 3's initial burst finish drawing before recording baseline counters.
      await page.waitForTimeout(100);
      const steadyBefore = await page.evaluate(() => window.__dsScreen!.getState());
      const STEADY_FRAMES = 60;
      const steadyStartMs = performance.now();
      for (let i = 0; i < STEADY_FRAMES; i++) {
        client.write(
          encodeVideoRecord({
            epoch: 3,
            seq: seq++,
            ptsUs: BigInt(Number(seq) * 33_333),
            flags: FlagVideoKeyFrame,
            captureAgeMs: 4,
            annexb: i % 2 === 0 ? steadyLightJpeg : steadyDarkJpeg,
          }),
        );
        const targetMs = steadyStartMs + (i + 1) * (1000 / 30);
        const sleepMs = Math.max(0, targetMs - performance.now());
        if (sleepMs > 0) await new Promise((r) => setTimeout(r, sleepMs));
      }
      await page.waitForFunction(
        (wantDecoded) => (window.__dsScreen?.getState().decodedFrames ?? 0) >= wantDecoded,
        steadyBefore.decodedFrames + STEADY_FRAMES,
        { timeout: 5000 },
      );
      const steadyElapsedS = (performance.now() - steadyStartMs) / 1000;
      const st = await page.evaluate(() => window.__dsScreen!.getState());
      const steadyDecoded = st.decodedFrames - steadyBefore.decodedFrames;
      const steadyDropped = st.framesDropped - steadyBefore.framesDropped;
      const steadyStale = st.mjpegStaleDropped - steadyBefore.mjpegStaleDropped;
      const steadyClosed = st.mjpegBitmapsClosed - steadyBefore.mjpegBitmapsClosed;
      console.log(
        JSON.stringify({
          e2e: "steady-30fps-mjpeg",
          sent_frames: STEADY_FRAMES,
          decoded_frames: steadyDecoded,
          fps: Number((steadyDecoded / steadyElapsedS).toFixed(1)),
          frames_dropped: steadyDropped,
          stale_dropped: steadyStale,
          bitmaps_closed: steadyClosed,
          max_in_flight: st.mjpegMaxInFlight,
          pixel_probes: st.pixelProbes,
        }),
      );
      assert.equal(st.rendererKind, "mjpeg-canvas");
      assert.equal(st.pixelProbes, false, "30fps MJPEG playback must run with zero production pixel readback");
      assert.ok(st.mjpegMaxInFlight <= 1, `mjpegMaxInFlight ${st.mjpegMaxInFlight} > 1`);
      assert.equal(steadyDropped, 0, `expected 0 dropped MJPEG frames at steady 30fps, got ${steadyDropped}`);
      assert.equal(steadyStale, 0, `expected 0 stale dropped MJPEG frames at steady 30fps, got ${steadyStale}`);
      assert.equal(steadyDecoded, STEADY_FRAMES, `expected all ${STEADY_FRAMES} steady 30fps MJPEG frames decoded, got ${steadyDecoded}`);
      assert.equal(steadyClosed, STEADY_FRAMES, `expected all ${STEADY_FRAMES} ImageBitmaps closed, got ${steadyClosed}`);
      assertStageDeltaZero(baseStage, await page.locator("#stage").boundingBox(), "steady 30fps MJPEG");

      const cls = await readCLS(page, false);
      assert.equal(
        cls.total,
        0,
        `expected CLS === 0 during 30 fps MJPEG rotation across geometry epochs, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
      );

      // S2-4: Android key-only Hello (no "back_or_screen_on" in input) shows Back and emits op:"key" (keycode 4), not back_or_screen_on!
      const beforeAndroidBack = sock.inputs.length;
      client.write(
        encodeHelloRecord({
          protocol: WIRE_PROTOCOL,
          rights: "interact",
          codec: "mjpeg",
          platform: "android",
          device_kind: "physical",
          input: ["touch", "key"],
          epoch: 4,
          width: 320,
          height: 480,
          device_name: "Pixel KeyOnly",
          initial_credits: 16,
          stream_gen: "1",
        }),
      );
      await page.waitForSelector('#screen-app[data-platform="android"]');
      assert.equal(await page.locator('button[data-keycode="4"]').isVisible(), true, "Back button must stay visible for key-only Android Hello");
      await page.click('button[data-keycode="4"]');
      await page.waitForTimeout(50);
      const backInputs = sock.inputs.slice(beforeAndroidBack);
      const backSummary = backInputs.map((i) => ({ op: i.op, keycode: i.keycode }));
      assert.ok(
        backInputs.some((i) => i.op === "key" && i.keycode === 4),
        `expected Android key-only Back click to emit op:'key' keycode 4, got ${JSON.stringify(backSummary)}`,
      );
      assert.equal(
        backInputs.some((i) => i.op === "back_or_screen_on"),
        false,
        `Android key-only Back click must NOT emit back_or_screen_on: ${JSON.stringify(backSummary)}`,
      );

      // S2-1: Mobile viewports (390x844 and 320x568) MUST keep strictly 0px #stage delta
      // across live <-> view-only, iOS text drawer toggle, and Diagnostics open with link telemetry toggling!
      let mobileLinkState: { state: string; path: string; epoch: number; rtt_ms: number } | null = null;
      await page.route("**/api/state", async (route) => {
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({
            now_unix: Math.floor(Date.now() / 1000),
            released: false,
            lease: {
              lease_id: "sl-mobile-s2-1",
              serial: "SIM-MOBILE",
              expires_unix: Math.floor(Date.now() / 1000) + 300,
              release: true,
              link: mobileLinkState ?? undefined,
            },
          }),
        });
      });

      for (const vp of [
        { width: 390, height: 844 },
        { width: 320, height: 568 },
      ]) {
        await page.setViewportSize(vp);
        // Restore iOS interact Hello with text drawer closed.
        client.write(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "interact",
            codec: "mjpeg",
            platform: "ios",
            device_kind: "simulator",
            input: ["tap", "swipe", "home", "volume_up", "volume_down", "lock", "text"],
            epoch: vp.width === 390 ? 5 : 7,
            width: 320,
            height: 480,
            device_name: "iPhone Mobile Check",
            initial_credits: 16,
            stream_gen: "1",
          }),
        );
        await page.waitForSelector('#screen-app[data-platform="ios"][data-rights="interact"]');
        if (await page.locator("#text-form").isVisible()) {
          await page.click("#text-drawer-toggle");
        }
        await page.evaluate(() => {
          const d = document.getElementById("diagnostics") as HTMLDetailsElement | null;
          if (d) d.open = false;
        });
        await resetCLS(page);
        const mobileStageBase = (await page.locator("#stage").boundingBox())!;
        assert.ok(mobileStageBase && mobileStageBase.width >= 240 && mobileStageBase.height >= 200);

        // 1. Open and close iOS text drawer.
        await page.click("#text-drawer-toggle");
        assert.equal(await page.locator("#text-form").isVisible(), true);
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} iOS drawer open`);
        await page.click("#text-drawer-toggle");
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} iOS drawer close`);

        // 2. Open Diagnostics and toggle optional link telemetry.
        await page.click("#diagnostics summary");
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} diagnostics open`);
        mobileLinkState = { state: "live", path: "relay", epoch: 3, rtt_ms: 88 };
        await page.waitForFunction(() => (document.getElementById("diag-link")?.textContent ?? "").includes("relay"), { timeout: 5000 });
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} diagnostics link populated`);
        mobileLinkState = null;
        await page.waitForFunction(() => (document.getElementById("diag-link")?.textContent ?? "") === "", { timeout: 5000 });
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} diagnostics link cleared`);

        // 3. Swap live -> view-only (replaces #controls with #view-only-panel).
        client.write(
          encodeHelloRecord({
            protocol: WIRE_PROTOCOL,
            rights: "view",
            codec: "mjpeg",
            platform: "ios",
            device_kind: "simulator",
            epoch: vp.width === 390 ? 6 : 8,
            width: 320,
            height: 480,
            device_name: "iPhone Mobile Check",
            initial_credits: 16,
            stream_gen: "1",
          }),
        );
        await page.waitForSelector('#screen-app[data-rights="view"]');
        assertStageDeltaZero(mobileStageBase, await page.locator("#stage").boundingBox(), `${vp.width}x${vp.height} live->view-only`);
        const mobileCLS = await readCLS(page, false);
        assert.equal(
          mobileCLS.total,
          0,
          `expected CLS === 0 on ${vp.width}x${vp.height} mobile transitions, got ${mobileCLS.total}: ${JSON.stringify(mobileCLS.entries)}`,
        );
      }

      // 320px at 200% text zoom check on screenui (S2-5): zero overflow, Release strictly inside
      // 320x568 viewport (not clipped by status-bar overflow:hidden), and keyboard-activatable!
      await page.setViewportSize({ width: 320, height: 568 });
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
      });
      const zoomOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(zoomOverflow, false, "screenui 320px at 200% text zoom overflowed horizontally");

      const zoomReleaseBox = (await page.locator("#release-btn").boundingBox())!;
      assert.ok(zoomReleaseBox, "screenui #release-btn missing at 320px 200% zoom");
      assert.ok(
        zoomReleaseBox.x >= 0 &&
          zoomReleaseBox.x + zoomReleaseBox.width <= 320 &&
          zoomReleaseBox.y >= 0 &&
          zoomReleaseBox.y + zoomReleaseBox.height <= 568 &&
          zoomReleaseBox.width >= 36 &&
          zoomReleaseBox.height >= 36,
        `screenui #release-btn clipped outside 320x568 at 200% zoom: ${JSON.stringify(zoomReleaseBox)}`,
      );
      let zoomReleasePosts = 0;
      await page.route("**/api/release", async (route) => {
        zoomReleasePosts++;
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ now_unix: Math.floor(Date.now() / 1000), released: true }),
        });
      });
      page.on("dialog", (d) => void d.accept());
      await page.locator("#release-btn").focus();
      await page.keyboard.press("Enter");
      await page.waitForFunction(() => document.getElementById("release-label")?.textContent === "Released", { timeout: 5000 });
      assert.equal(zoomReleasePosts, 1, `expected keyboard Enter on #release-btn at 320px@200% zoom to POST /api/release once, got ${zoomReleasePosts}`);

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

      // S3-2: Switching between physical phone and emulator (virtual-device notice) must NOT shift
      // #btn-grant at desktop 1440x900 OR mobile 390x844 and 320x568!
      const docGrantY = () =>
        page.evaluate(() => {
          const r = document.getElementById("btn-grant")!.getBoundingClientRect();
          return r.y + window.scrollY;
        });
      for (const vp of [
        { width: 390, height: 844 },
        { width: 320, height: 568 },
        { width: 1440, height: 900 },
      ]) {
        await page.setViewportSize(vp);
        await resetCLS(page);
        await page.click("#device-list input[value='R3CT100001']");
        const grantPhysY = await docGrantY();
        await page.click("#device-list input[value='emulator-5554']");
        const grantEmuY = await docGrantY();
        assert.equal(
          Math.round(grantEmuY),
          Math.round(grantPhysY),
          `S3-2: #btn-grant shifted on virtual emulator notice at ${vp.width}x${vp.height} (${grantEmuY} vs ${grantPhysY})`,
        );
        const vpCLS = await readCLS(page, false);
        assert.equal(
          vpCLS.total,
          0,
          `S3-2: expected CLS === 0 on device switch at ${vp.width}x${vp.height}, got ${vpCLS.total}: ${JSON.stringify(vpCLS.entries)}`,
        );
      }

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

      // S2-1 & S2-2 regression: delayed (>1s, outside hadRecentInput window) active iOS link+WDA
      // degradation at 320x568 (ZH & EN) and 390x844 (EN) — covering BOTH omitted-initial-WDA arrival
      // and already-visible ready->degraded — MUST record CLS === 0 with #btn-stop fixed, AND EN
      // granting-panel painted text Range bounds ("Caller key fingerprint (C)") MUST NOT overlap its dd value!
      for (const scenario of [
        { vp: { width: 320, height: 568 }, lang: "zh" as const, omitInitialWDA: false, checkGrantingOverlap: false },
        { vp: { width: 320, height: 568 }, lang: "en" as const, omitInitialWDA: false, checkGrantingOverlap: false },
        { vp: { width: 390, height: 844 }, lang: "en" as const, omitInitialWDA: true, checkGrantingOverlap: false },
        { vp: { width: 1440, height: 900 }, lang: "en" as const, omitInitialWDA: true, checkGrantingOverlap: true },
      ]) {
        const iosProc = await startTestProc(
          lendHarnessBin,
          "TestLendUIPageHarness",
          {
            DEVICE_SLOT_LENDUI_HARNESS: "1",
            DEVICE_SLOT_LENDUI_HARNESS_MODE: "scripted",
          },
          "DS_LEND_READY=",
        );
        try {
          const iosCtx = await browser.newContext({ viewport: scenario.vp });
          const iosPage = await iosCtx.newPage();
          const iosObs = await installPass3Observers(iosPage);
          let delayedReconnectingCount = 0;
          let omittedInitialWDA = false;
          let holdGrantingState = scenario.checkGrantingOverlap;
          let releaseGrantingState!: () => void;
          const grantingGate = new Promise<void>((resolve) => {
            releaseGrantingState = resolve;
          });
          let holdInitialActiveState = true;
          let releaseDelayedTelemetry!: () => void;
          const delayedTelemetryGate = new Promise<void>((resolve) => {
            releaseDelayedTelemetry = resolve;
          });
          let closing = false;
          try {
            // Match by URL pathname so versioned long-polls (/api/state?wait_version=...) are intercepted too.
            await iosPage.route(
              (url) => url.pathname === "/api/state",
              async (route) => {
                if (closing) {
                  await route.abort().catch(() => {});
                  return;
                }
                let resp;
                try {
                  resp = await route.fetch();
                } catch {
                  return;
                }
                const text = await resp.text();
                if (closing) return;
                let parsed: {
                  phase?: string;
                  active?: { wda_status?: string; link?: { state?: string } };
                } | null = null;
                try {
                  parsed = JSON.parse(text) as {
                    phase?: string;
                    active?: { wda_status?: string; link?: { state?: string } };
                  };
                } catch {
                  // pass through raw response
                }
                if (holdGrantingState && parsed?.phase === "active") {
                  holdGrantingState = false;
                  await grantingGate;
                  if (closing) return;
                }
                let outBody = text;
                if (
                  scenario.omitInitialWDA &&
                  holdInitialActiveState &&
                  parsed?.phase === "active" &&
                  parsed.active &&
                  parsed.active.link?.state === "live"
                ) {
                  omittedInitialWDA = true;
                  delete parsed.active.wda_status;
                  outBody = JSON.stringify(parsed);
                } else if (delayedReconnectingCount === 0 && parsed?.active?.link?.state === "reconnecting") {
                  delayedReconnectingCount++;
                  await delayedTelemetryGate;
                  if (closing) return;
                  await new Promise((r) => setTimeout(r, 600));
                  if (closing) return;
                }
                await route.fulfill({ response: resp, body: outBody }).catch(() => {});
              },
            );

            await iosPage.goto(iosProc.ready, { waitUntil: "domcontentloaded" });
            await iosPage.waitForSelector("#view-pending:not([hidden])");
            if (scenario.lang === "en") {
              await iosPage.click("#btn-lang-en");
            }
            await iosPage.click("#device-list input[value='589C0CBE-9DBE-4537-8961-C899FAAAF66C']");
            await iosPage.click("#btn-grant");

            if (scenario.checkGrantingOverlap) {
              await iosPage.waitForSelector("#view-granting:not([hidden])");
              await iosPage.waitForSelector("#granting-meta:not([hidden])");
              // Compare painted text Range rectangles (not grid-track element boxes) so overflow into dd is caught.
              const overlap = await iosPage.evaluate(() => {
                const textRect = (el: HTMLElement) => {
                  const range = document.createRange();
                  range.selectNodeContents(el);
                  return range.getBoundingClientRect();
                };
                const r1 = textRect(document.getElementById("dt-granting-fp")!);
                const r2 = textRect(document.getElementById("granting-fp")!);
                const horizOverlap = Math.min(r1.right, r2.right) - Math.max(r1.left, r2.left);
                const vertOverlap = Math.min(r1.bottom, r2.bottom) - Math.max(r1.top, r2.top);
                return { dtRight: r1.right, ddLeft: r2.left, horizOverlap, vertOverlap };
              });
              assert.ok(
                overlap.horizOverlap <= 0.5 || overlap.vertOverlap <= 0.5,
                `S2-2: EN #dt-granting-fp text Range overlaps #granting-fp at 1440x900: ${JSON.stringify(overlap)}`,
              );
              releaseGrantingState();
            }

            await iosPage.waitForSelector("#view-active:not([hidden])");
            await iosPage.waitForSelector('#active-link-pill[data-link-state="live"]');
            if (scenario.omitInitialWDA) {
              assert.equal(omittedInitialWDA, true, "expected initial active iOS snapshot to omit wda_status");
              assert.equal(
                await iosPage.locator("#active-wda-pill").isVisible(),
                false,
                "initial active iOS snapshot without wda_status should keep #active-wda-pill hidden",
              );
            }
            await iosPage.evaluate(async () => {
              const el = document.getElementById("view-active");
              if (el) await Promise.all(el.getAnimations().map((a) => a.finished.catch(() => {})));
            });
            await resetCLS(iosPage);
            const stopBeforeY = await iosPage.evaluate(() => {
              const r = document.getElementById("btn-stop")!.getBoundingClientRect();
              return r.y + window.scrollY;
            });
            const stripBeforeH = await iosPage.evaluate(
              () => document.querySelector(".telemetry-strip")!.getBoundingClientRect().height,
            );
            holdInitialActiveState = false;
            releaseDelayedTelemetry();

            await iosPage.waitForSelector('#active-link-pill[data-link-state="reconnecting"]', { timeout: 6000 });
            await iosPage.waitForSelector('#active-wda-pill[data-wda-state="degraded"]', { timeout: 6000 });
            assert.ok(
              delayedReconnectingCount >= 1,
              `S2-1 (${scenario.vp.width}x${scenario.vp.height} ${scenario.lang}): expected delayed /api/state?wait_version= branch to run`,
            );
            const stopAfterY = await iosPage.evaluate(() => {
              const r = document.getElementById("btn-stop")!.getBoundingClientRect();
              return r.y + window.scrollY;
            });
            const stripAfterH = await iosPage.evaluate(
              () => document.querySelector(".telemetry-strip")!.getBoundingClientRect().height,
            );
            assert.equal(
              Math.round(stopAfterY),
              Math.round(stopBeforeY),
              `S2-1 (${scenario.vp.width}x${scenario.vp.height} ${scenario.lang}): #btn-stop shifted on delayed iOS telemetry`,
            );
            assert.equal(
              Math.round(stripAfterH),
              Math.round(stripBeforeH),
              `S2-1 (${scenario.vp.width}x${scenario.vp.height} ${scenario.lang}): .telemetry-strip grew (${stripBeforeH} -> ${stripAfterH})`,
            );
            const iosCLS = await readCLS(iosPage, false);
            assert.equal(
              iosCLS.total,
              0,
              `S2-1 (${scenario.vp.width}x${scenario.vp.height} ${scenario.lang}): expected CLS === 0 on delayed iOS telemetry update, got ${iosCLS.total}: ${JSON.stringify(iosCLS.entries)}`,
            );

            await assertClean(iosPage, iosObs, `lendui iOS delayed telemetry ${scenario.vp.width}x${scenario.vp.height} ${scenario.lang}`);
          } finally {
            closing = true;
            releaseGrantingState();
            releaseDelayedTelemetry();
            await iosPage.unrouteAll({ behavior: "ignoreErrors" }).catch(() => {});
            await iosCtx.close().catch(() => {});
          }
        } finally {
          await iosProc.stop();
        }
      }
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

    // Part C (S2-2): Interruptible Stop while POST /api/grant is in flight — BOTH request orders!
    // Order 1: /api/grant held BEFORE reaching Go server; owner clicks reachable #btn-stop-pending ->
    // /api/stop arrives while pending, cancels offer cleanly, and delayed /api/grant gets 409 Conflict.
    for (const order of ["stop_before_grant", "grant_before_stop"] as const) {
      const raceProc = await startTestProc(
        lendHarnessBin,
        "TestLendUIPageHarness",
        { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "scripted" },
        "DS_LEND_READY=",
      );
      try {
        const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
        const page = await ctx.newPage();
        const obs = await installPass3Observers(page);

        let releaseGrant!: () => void;
        const grantGate = new Promise<void>((resolve) => {
          releaseGrant = resolve;
        });
        let grantEntered!: () => void;
        const grantIntercepted = new Promise<void>((resolve) => {
          grantEntered = resolve;
        });
        let grantStatus = 0;
        let grantRespDone!: () => void;
        const grantResponded = new Promise<void>((resolve) => {
          grantRespDone = resolve;
        });

        page.on("response", (resp) => {
          if (resp.url().endsWith("/api/grant")) {
            grantStatus = resp.status();
            grantRespDone();
          }
        });

        let holdStatePolls = order === "grant_before_stop";
        let releaseStatePolls!: () => void;
        const statePollGate = new Promise<void>((resolve) => {
          releaseStatePolls = resolve;
        });

        await page.route("**/api/state*", async (route) => {
          if (holdStatePolls && route.request().url().includes("wait_version=")) {
            await statePollGate;
          }
          await route.continue();
        });

        await page.route("**/api/grant", async (route) => {
          if (order === "stop_before_grant") {
            grantEntered();
            await grantGate;
            // route.continue() preserves browser Sec-Fetch-Site/Origin headers cleanly!
            await route.continue();
          } else {
            // Long-poll is held so client stays on #view-pending even after server enters PhaseGranting,
            // proving #btn-stop-pending interrupts an already-admitted Grant directly!
            const origHeaders = route.request().headers();
            const resp = await route.fetch({
              headers: {
                ...origHeaders,
                "sec-fetch-site": origHeaders["sec-fetch-site"] ?? "same-origin",
              },
            });
            grantStatus = resp.status();
            grantEntered();
            await grantGate;
            await route.fulfill({ response: resp });
          }
        });

        await page.goto(raceProc.ready, { waitUntil: "domcontentloaded" });
        await page.waitForSelector("#view-pending:not([hidden])");
        await resetCLS(page);
        await page.click("#device-list input[value='R3CT100001']");
        const grantYBefore = (await page.locator("#btn-grant").boundingBox())!.y;

        // Click Grant; while POST /api/grant is held, #view-pending stays up AND #btn-stop-pending is IMMEDIATELY reachable!
        await page.click("#btn-grant");
        await grantIntercepted;
        assert.equal(await page.locator("#view-pending").isVisible(), true);
        assert.equal(await page.locator("#btn-stop-pending").isVisible(), true, `${order}: #btn-stop-pending must be visible while Grant is in flight`);
        assert.equal(await page.locator("#btn-stop-pending").isDisabled(), false, `${order}: #btn-stop-pending must be enabled while Grant is in flight`);
        const grantYDuring = (await page.locator("#btn-grant").boundingBox())!.y;
        assert.equal(Math.round(grantYDuring), Math.round(grantYBefore), `${order}: showing #btn-stop-pending shifted #btn-grant`);

        // Click reachable Stop while Grant is still in flight -> must transition cleanly to #view-ended!
        await page.click("#btn-stop-pending");
        await page.waitForSelector("#view-ended:not([hidden])", { timeout: 5000 });

        // Release the deferred Grant request/response and long-poll, and verify page stays cleanly on #view-ended!
        holdStatePolls = false;
        releaseStatePolls();
        releaseGrant();
        await grantResponded;
        await page.waitForTimeout(100);
        assert.equal(await page.locator("#view-ended").isVisible(), true, `${order}: stale grant reverted #view-ended`);
        if (order === "stop_before_grant") {
          assert.equal(grantStatus, 409, `stop_before_grant: delayed /api/grant must be rejected with 409, got ${grantStatus}`);
          // Chromium automatically logs 4xx fetch responses as console.error; strip only that expected 409 log.
          const idx = obs.consoleErrors.findIndex((m) => m.includes("409 (Conflict)"));
          if (idx >= 0) obs.consoleErrors.splice(idx, 1);
        } else {
          assert.equal(grantStatus, 200, `grant_before_stop: admitted /api/grant expected 200, got ${grantStatus}`);
        }

        await assertClean(page, obs, `lendui interruptible stop (${order})`);
        await ctx.close();
      } finally {
        await raceProc.stop();
      }
    }

    // Part D (S2-2): Failed /api/stop (connection reset) while /api/grant is still outstanding MUST:
    // 1) Keep #btn-grant disabled (never allow a duplicate Grant POST while the first is in flight),
    // 2) Keep #btn-stop-pending visible & retryable so a second click completes Stop cleanly,
    // 3) Reconcile cleanly when the original delayed Grant eventually settles with 409.
    const failStopProc = await startTestProc(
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
      let stopAttempts = 0;
      let grantStatus = 0;
      let releaseGrant!: () => void;
      const grantGate = new Promise<void>((resolve) => {
        releaseGrant = resolve;
      });
      let grantEntered!: () => void;
      const grantIntercepted = new Promise<void>((resolve) => {
        grantEntered = resolve;
      });
      let grantRespDone!: () => void;
      const grantResponded = new Promise<void>((resolve) => {
        grantRespDone = resolve;
      });

      page.on("response", (resp) => {
        if (resp.url().endsWith("/api/grant")) {
          grantStatus = resp.status();
          grantRespDone();
        }
      });

      await page.route("**/api/grant", async (route) => {
        grantPosts++;
        grantEntered();
        await grantGate;
        await route.continue();
      });
      await page.route("**/api/stop", async (route) => {
        stopAttempts++;
        if (stopAttempts === 1) {
          await route.abort("connectionreset");
          return;
        }
        await route.continue();
      });

      await page.goto(failStopProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#view-pending:not([hidden])");
      await page.click("#device-list input[value='R3CT100001']");
      await page.click("#btn-grant");
      await grantIntercepted;

      // Attempt 1: Stop fails with connection reset while Grant is STILL held in flight.
      await page.click("#btn-stop-pending");
      await page.waitForSelector("#action-error:not([hidden])", { timeout: 5000 });
      assert.equal(await page.locator("#btn-grant").isDisabled(), true, "S2-2: #btn-grant MUST remain disabled after failed Stop while Grant is still in flight");
      assert.equal(await page.locator("#btn-stop-pending").isVisible(), true, "S2-2: #btn-stop-pending MUST stay visible for retry after failed Stop");
      assert.equal(await page.locator("#btn-stop-pending").isDisabled(), false, "S2-2: #btn-stop-pending MUST be re-enabled for retry after failed Stop");
      // Attempting to invoke Grant again must NOT queue a duplicate POST /api/grant.
      await page.evaluate(() => (document.getElementById("btn-grant") as HTMLButtonElement).click());
      assert.equal(grantPosts, 1, `S2-2: duplicate Grant POST sent while first Grant still in flight (${grantPosts})`);

      // Attempt 2: Retry Stop succeeds -> cancels pending offer -> delayed Grant fails closed with 409.
      await page.click("#btn-stop-pending");
      await page.waitForSelector("#view-ended:not([hidden])", { timeout: 5000 });
      releaseGrant();
      await grantResponded;
      await page.waitForTimeout(100);
      assert.equal(grantStatus, 409, `S2-2: delayed Grant after retried Stop must return 409, got ${grantStatus}`);
      assert.equal(grantPosts, 1, `S2-2: expected exactly 1 Grant POST across Stop failure + retry, got ${grantPosts}`);
      assert.equal(await page.locator("#view-ended").isVisible(), true, "S2-2: delayed Grant reverted #view-ended");

      // Filter only the two intentionally injected network logs (ERR_CONNECTION_RESET + 409 Conflict).
      obs.consoleErrors.splice(
        0,
        obs.consoleErrors.length,
        ...obs.consoleErrors.filter((m) => !m.includes("ERR_CONNECTION_RESET") && !m.includes("409 (Conflict)")),
      );
      await assertClean(page, obs, "lendui failed stop while grant in flight");
      await ctx.close();
    } finally {
      await failStopProc.stop();
    }

    // S3-4: Live-region RTT noise guard — verify polling link.rtt_ms 19 -> 20 -> 21 causes ZERO
    // mutations in #active-status-announce (polite live region), while a semantic state transition
    // (live -> reconnecting) updates it once!
    const liveRegProc = await startTestProc(
      lendHarnessBin,
      "TestLendUIPageHarness",
      { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "active" },
      "DS_LEND_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);

      let pollVer = 10;
      const rttSeq = [19, 20, 21];
      let rttIdx = 0;
      let emitSemanticChange = false;
      let baseSnap: Record<string, unknown> | null = null;
      let triggerSemantic!: () => void;
      const semanticReady = new Promise<void>((resolve) => {
        triggerSemantic = resolve;
      });
      let closing = false;
      let releaseFinalPoll!: () => void;
      const finalPollGate = new Promise<void>((resolve) => {
        releaseFinalPoll = resolve;
      });

      await page.route("**/api/state*", async (route) => {
        const url = route.request().url();
        if (!url.includes("wait_version=")) {
          const resp = await route.fetch();
          baseSnap = (await resp.json()) as Record<string, unknown>;
          await route.fulfill({ response: resp });
          return;
        }
        await new Promise((r) => setTimeout(r, 35));
        if (!baseSnap || closing) {
          await route.abort().catch(() => {});
          return;
        }
        const active = { ...(baseSnap.active as Record<string, unknown>) };
        const link = { ...(active.link as Record<string, unknown>) };
        if (rttIdx < rttSeq.length) {
          link.rtt_ms = rttSeq[rttIdx++]!;
        } else if (!emitSemanticChange) {
          await semanticReady;
          if (closing) {
            await route.abort().catch(() => {});
            return;
          }
          emitSemanticChange = false;
          link.state = "reconnecting";
          link.path = "relay";
          link.rtt_ms = 88;
        } else {
          await finalPollGate;
          await route.abort().catch(() => {});
          return;
        }
        active.link = link;
        if (link.state === "reconnecting") {
          emitSemanticChange = true;
        }
        await route.fulfill({
          status: 200,
          contentType: "application/json",
          body: JSON.stringify({ ...baseSnap, version: ++pollVer, active }),
        });
      });

      await page.goto(liveRegProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#view-active:not([hidden])");

      const stripLive = await page.locator(".telemetry-strip").getAttribute("aria-live");
      assert.equal(stripLive, null, "S3-4: .telemetry-strip must not carry aria-live");

      await page.evaluate(() => {
        const w = window as unknown as { __dsAnnounceMutations?: string[] };
        w.__dsAnnounceMutations = [];
        const el = document.getElementById("active-status-announce")!;
        new MutationObserver(() => {
          w.__dsAnnounceMutations!.push(el.textContent ?? "");
        }).observe(el, { childList: true, characterData: true, subtree: true });
      });

      // Wait until all 3 RTT-only ticks (19 -> 20 -> 21 ms) have rendered into #active-link-pill!
      await page.waitForFunction(() => (document.getElementById("active-link-pill")?.textContent ?? "").includes("21 ms"), { timeout: 5000 });
      const rttMutations = await page.evaluate(
        () => (window as unknown as { __dsAnnounceMutations?: string[] }).__dsAnnounceMutations ?? [],
      );
      assert.deepEqual(rttMutations, [], `S3-4: RTT polling must not mutate polite live region: ${JSON.stringify(rttMutations)}`);

      // Now deliver a genuine semantic transition (live -> reconnecting) and confirm 1 announcement!
      triggerSemantic();
      await page.waitForSelector('#active-link-pill[data-link-state="reconnecting"]', { timeout: 5000 });
      const semanticMutations = await page.evaluate(
        () => (window as unknown as { __dsAnnounceMutations?: string[] }).__dsAnnounceMutations ?? [],
      );
      assert.equal(
        semanticMutations.length,
        1,
        `S3-4: semantic link transition should announce exactly once, got ${JSON.stringify(semanticMutations)}`,
      );

      closing = true;
      releaseFinalPoll();
      await assertClean(page, obs, "lendui semantic live region (S3-4)");
      await ctx.close();
    } finally {
      await liveRegProc.stop();
    }
  },
);

test(
  "Pass 3 /open: CLS === 0 and constant geometry across ready/lang/copy/launching/opened/retry/invalid at 1440px and 390px, 320px@200% zoom, reduced motion",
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
      // S2-3: Verify full panel & CTA rectangles across ALL states & locales at 1440x900, 390x844, AND 320x568!
      type Box = { x: number; y: number; width: number; height: number };
      type Pair = { panel: Box; open: Box };
      for (const vp of [
        { width: 1440, height: 900 },
        { width: 390, height: 844 },
        { width: 320, height: 568 },
      ]) {
        const vpCtx = await browser.newContext({ viewport: vp });
        const vpPage: Page = await vpCtx.newPage();
        const vpObs = await installPass3Observers(vpPage);

        await vpPage.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
        await vpPage.waitForSelector("#ready:not([hidden])");
        await vpPage.evaluate(() => {
          Object.defineProperty(navigator, "clipboard", {
            configurable: true,
            value: { writeText: () => Promise.resolve() },
          });
        });
        await resetCLS(vpPage);

        const snapRects = async (): Promise<Pair> =>
          vpPage.evaluate(() => {
            const docBox = (id: string) => {
              const r = document.getElementById(id)!.getBoundingClientRect();
              return { x: r.x + window.scrollX, y: r.y + window.scrollY, width: r.width, height: r.height };
            };
            return { panel: docBox("ready"), open: docBox("open") };
          });
        const assertSame = (label: string, base: Pair, cur: Pair) => {
          assert.equal(Math.round(cur.panel.width), Math.round(base.panel.width), `${vp.width}x${vp.height} ${label}: panel width shifted (${cur.panel.width} vs ${base.panel.width})`);
          assert.equal(Math.round(cur.panel.height), Math.round(base.panel.height), `${vp.width}x${vp.height} ${label}: panel height shifted (${cur.panel.height} vs ${base.panel.height})`);
          assert.equal(Math.round(cur.open.x), Math.round(base.open.x), `${vp.width}x${vp.height} ${label}: #open x shifted (${cur.open.x} vs ${base.open.x})`);
          assert.equal(Math.round(cur.open.y), Math.round(base.open.y), `${vp.width}x${vp.height} ${label}: #open y shifted (${cur.open.y} vs ${base.open.y})`);
        };

        const zhReady = await snapRects();

        // 1. ZH -> EN ready
        await vpPage.click("#lang-en");
        assertSame("EN ready", zhReady, await snapRects());

        // 2. Copy command in EN
        await vpPage.click("#copy-cmd");
        await vpPage.waitForFunction(() => document.getElementById("copy-cmd")?.textContent === "Copied");
        assertSame("EN copied", zhReady, await snapRects());

        // 3. Click #open -> launching state (stays on page in headless Chromium)
        await vpPage.click("#open");
        await vpPage.waitForSelector("#ready.is-launching");
        assertSame("EN launching", zhReady, await snapRects());

        // 4. Dispatch blur -> opened state
        await vpPage.evaluate(() => window.dispatchEvent(new Event("blur")));
        await vpPage.waitForSelector("#ready.is-opened");
        assertSame("EN opened", zhReady, await snapRects());

        // 5. Toggle back to ZH in opened state
        await vpPage.click("#lang-zh");
        assertSame("ZH opened", zhReady, await snapRects());

        // 6. Verify W3C CLS === 0 across all state transitions (plus 0px panel/CTA rect checks above)!
        const cls = await readCLS(vpPage, false);
        assert.equal(
          cls.total,
          0,
          `expected CLS === 0 on /open at ${vp.width}x${vp.height}, got ${cls.total}: ${JSON.stringify(cls.entries)}`,
        );

        // 7. Invalid state preserves identical panel width and height!
        await vpPage.goto(proc.ready, { waitUntil: "domcontentloaded" });
        await vpPage.waitForSelector("#invalid:not([hidden])");
        const invBox = (await vpPage.locator("#invalid").boundingBox())!;
        assert.equal(Math.round(invBox.width), Math.round(zhReady.panel.width), `${vp.width}x${vp.height} invalid width (${invBox.width}) != ready (${zhReady.panel.width})`);
        assert.equal(Math.round(invBox.height), Math.round(zhReady.panel.height), `${vp.width}x${vp.height} invalid height (${invBox.height}) != ready (${zhReady.panel.height})`);

        await assertClean(vpPage, vpObs, `/open pass3 ${vp.width}x${vp.height}`);
        await vpCtx.close();
      }

      // S3-3: 320x568 at 200% text zoom (root font-size 32px): zero horizontal overflow,
      // reduced motion, AND constant panel / #open CTA geometry across ZH/EN/copy/launching/opened/invalid!
      const ctx = await browser.newContext({ viewport: { width: 320, height: 568 } });
      const page = await ctx.newPage();
      const obs = await installPass3Observers(page);
      await page.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#ready:not([hidden])");
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
        Object.defineProperty(navigator, "clipboard", {
          configurable: true,
          value: { writeText: () => Promise.resolve() },
        });
      });
      await resetCLS(page);

      const zoomOverflow = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth);
      assert.equal(zoomOverflow, false, "/open overflowed horizontally at 320px 200% text zoom");
      const cmdOverflow = await page.evaluate(() => {
        const el = document.querySelector<HTMLElement>(".cmd-code");
        return el ? { scrollWidth: el.scrollWidth, clientWidth: el.clientWidth } : null;
      });
      assert.ok(
        cmdOverflow && cmdOverflow.scrollWidth <= cmdOverflow.clientWidth + 1,
        `S1-2: /open .cmd-code clipped horizontally at 320px 200% zoom: ${JSON.stringify(cmdOverflow)}`,
      );

      const snapZoom = async (): Promise<Pair> =>
        page.evaluate(() => {
          const docBox = (id: string) => {
            const r = document.getElementById(id)!.getBoundingClientRect();
            return { x: r.x + window.scrollX, y: r.y + window.scrollY, width: r.width, height: r.height };
          };
          return { panel: docBox("ready"), open: docBox("open") };
        });
      const assertZoomSame = (label: string, base: Pair, cur: Pair) => {
        assert.equal(Math.round(cur.panel.width), Math.round(base.panel.width), `320x568@200% ${label}: panel width shifted (${cur.panel.width} vs ${base.panel.width})`);
        assert.equal(Math.round(cur.panel.height), Math.round(base.panel.height), `320x568@200% ${label}: panel height shifted (${cur.panel.height} vs ${base.panel.height})`);
        assert.equal(Math.round(cur.open.x), Math.round(base.open.x), `320x568@200% ${label}: #open x shifted (${cur.open.x} vs ${base.open.x})`);
        assert.equal(Math.round(cur.open.y), Math.round(base.open.y), `320x568@200% ${label}: #open y shifted (${cur.open.y} vs ${base.open.y})`);
      };

      const zoomBase = await snapZoom();
      await page.click("#lang-en");
      assertZoomSame("EN ready", zoomBase, await snapZoom());
      await page.click("#copy-cmd");
      await page.waitForFunction(() => document.getElementById("copy-cmd")?.textContent === "Copied");
      assertZoomSame("EN copied", zoomBase, await snapZoom());
      await page.click("#open");
      await page.waitForSelector("#ready.is-launching");
      assertZoomSame("EN launching", zoomBase, await snapZoom());
      await page.evaluate(() => window.dispatchEvent(new Event("blur")));
      await page.waitForSelector("#ready.is-opened");
      assertZoomSame("EN opened", zoomBase, await snapZoom());
      await page.click("#lang-zh");
      assertZoomSame("ZH opened", zoomBase, await snapZoom());

      const zoomCLS = await readCLS(page, false);
      assert.equal(zoomCLS.total, 0, `expected CLS === 0 on /open at 320px@200% zoom, got ${zoomCLS.total}`);

      await page.emulateMedia({ reducedMotion: "reduce" });
      const spinAnim = await page.evaluate(() => getComputedStyle(document.getElementById("spinner")!).animationName);
      assert.equal(spinAnim, "none", `expected /open #spinner animationName=none under reduced motion, got ${spinAnim}`);

      await page.goto(proc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#invalid:not([hidden])");
      await page.evaluate(() => {
        document.documentElement.style.fontSize = "32px";
      });
      const invZoomBox = (await page.locator("#invalid").boundingBox())!;
      assert.equal(Math.round(invZoomBox.width), Math.round(zoomBase.panel.width), `320x568@200% invalid width (${invZoomBox.width}) != ready (${zoomBase.panel.width})`);
      assert.equal(Math.round(invZoomBox.height), Math.round(zoomBase.panel.height), `320x568@200% invalid height (${invZoomBox.height}) != ready (${zoomBase.panel.height})`);

      await assertClean(page, obs, "/open pass3 320px zoom");
      await ctx.close();

      // S1-1 regression: async post-click state transitions outside the 500ms hadRecentInput window
      // must keep W3C CLS === 0 and CTA Y constant across 390x844 (natural 3s cooldown expiry),
      // 361x844 (just above the 360px breakpoint, delayed 700ms blur), and 320x568@200% (delayed blur).
      {
        // 1) Natural 3s launch cooldown expiry at 390x844 touch context (EN)
        const cdCtx = await browser.newContext({
          viewport: { width: 390, height: 844 },
          hasTouch: true,
          isMobile: true,
        });
        const cdPage = await cdCtx.newPage();
        const cdObs = await installPass3Observers(cdPage);
        await cdPage.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
        await cdPage.waitForSelector("#ready:not([hidden])");
        await cdPage.click("#lang-en");
        await resetCLS(cdPage);
        const ctaBefore = (await cdPage.locator("#open").boundingBox())!;
        await cdPage.click("#open");
        await cdPage.waitForSelector("#ready.is-launching");
        // Wait for the natural 3000ms launch cooldown timer to expire back to ready (outside hadRecentInput).
        await cdPage.waitForSelector("#ready:not(.is-launching)", { timeout: 6000 });
        const ctaAfter = (await cdPage.locator("#open").boundingBox())!;
        assert.equal(Math.round(ctaAfter.y), Math.round(ctaBefore.y), "S1-1 390x844 cooldown: #open y shifted");
        const cdCLS = await readCLS(cdPage, false);
        assert.equal(
          cdCLS.total,
          0,
          `S1-1 390x844 natural cooldown expiry recorded CLS ${cdCLS.total}: ${JSON.stringify(cdCLS.entries)}`,
        );
        await assertClean(cdPage, cdObs, "/open S1-1 390x844 cooldown");
        await cdCtx.close();
      }

      for (const cfg of [
        { label: "361x844", width: 361, height: 844, rootFontPx: 16 },
        { label: "320x568@200%", width: 320, height: 568, rootFontPx: 32 },
      ]) {
        const dbCtx = await browser.newContext({
          viewport: { width: cfg.width, height: cfg.height },
          hasTouch: true,
          isMobile: true,
        });
        const dbPage = await dbCtx.newPage();
        const dbObs = await installPass3Observers(dbPage);
        await dbPage.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
        await dbPage.waitForSelector("#ready:not([hidden])");
        if (cfg.rootFontPx !== 16) {
          await dbPage.evaluate((px) => {
            document.documentElement.style.fontSize = `${px}px`;
          }, cfg.rootFontPx);
        }
        await dbPage.click("#lang-en");
        await resetCLS(dbPage);
        const ctaBefore = await dbPage.evaluate(() => {
          const r = document.getElementById("open")!.getBoundingClientRect();
          return r.y + window.scrollY;
        });
        await dbPage.click("#open");
        await dbPage.waitForSelector("#ready.is-launching");
        // Wait 700ms (>500ms W3C hadRecentInput window) before dispatching blur -> opened state.
        await dbPage.waitForTimeout(700);
        await dbPage.evaluate(() => window.dispatchEvent(new Event("blur")));
        await dbPage.waitForSelector("#ready.is-opened");
        const ctaAfter = await dbPage.evaluate(() => {
          const r = document.getElementById("open")!.getBoundingClientRect();
          return r.y + window.scrollY;
        });
        assert.equal(
          Math.round(ctaAfter),
          Math.round(ctaBefore),
          `S1-1 ${cfg.label} delayed blur: #open document Y shifted (${ctaAfter} vs ${ctaBefore})`,
        );
        const dbCLS = await readCLS(dbPage, false);
        assert.equal(
          dbCLS.total,
          0,
          `S1-1 ${cfg.label} delayed blur recorded CLS ${dbCLS.total}: ${JSON.stringify(dbCLS.entries)}`,
        );
        await assertClean(dbPage, dbObs, `/open S1-1 ${cfg.label} delayed blur`);
        await dbCtx.close();
      }
    } finally {
      await proc.stop();
    }
  },
);
