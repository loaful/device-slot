import assert from "node:assert/strict";
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { after, before, test } from "node:test";
import { fileURLToPath } from "node:url";
import { chromium, type Browser, type Page } from "playwright";

const THIS_DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO_ROOT = path.resolve(THIS_DIR, "..", "..", "..", "..");

// Spec §9.4: seven required viewports.
const VIEWPORTS: Array<{ name: string; width: number; height: number }> = [
  { name: "320x568", width: 320, height: 568 },
  { name: "390x844", width: 390, height: 844 },
  { name: "768x1024", width: 768, height: 1024 },
  { name: "1024x768", width: 1024, height: 768 },
  { name: "1440x900", width: 1440, height: 900 },
  { name: "1920x1080", width: 1920, height: 1080 },
  { name: "844x390", width: 844, height: 390 },
];

const VALID_OPEN_HASH =
  "#v=2&b=aHR0cHM6Ly9yZWxheS5leGFtcGxlLmNvbS9zbG90&r=0123456789abcdef0123456789abcdef&c=AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA&i=ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5_gIGCg4Q&x=1796645400";

const CAPTURE_DIR = process.env.DEVICE_SLOT_CAPTURE_WEBUI_SHOTS ?? "";

let tmpBinDir = "";
let lendHarnessBin = "";
let openHarnessBin = "";
let screenHarnessBin = "";
let screenPageBin = "";
let browser: Browser | null = null;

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
  const child = spawn(bin, [`-test.run`, `^${testName}$`, "-test.v"], {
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

interface PageCollectors {
  consoleErrors: string[];
  pageErrors: string[];
  cspViolations: string[];
}

async function attachCollectors(page: Page): Promise<PageCollectors> {
  const consoleErrors: string[] = [];
  const pageErrors: string[] = [];
  const cspViolations: string[] = [];
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  page.on("pageerror", (err) => pageErrors.push(err.message));
  await page.addInitScript(() => {
    const w = window as unknown as { __dsCSPViolations?: string[] };
    w.__dsCSPViolations = [];
    document.addEventListener("securitypolicyviolation", (ev) => {
      w.__dsCSPViolations!.push(`${ev.violatedDirective}: ${ev.blockedURI}`);
    });
  });
  return { consoleErrors, pageErrors, cspViolations };
}

async function readCspViolations(page: Page, col: PageCollectors): Promise<string[]> {
  const list = await page.evaluate(() => {
    const w = window as unknown as { __dsCSPViolations?: string[] };
    return w.__dsCSPViolations ?? [];
  });
  return [...col.cspViolations, ...list];
}

async function assertCleanPage(page: Page, col: PageCollectors, label: string): Promise<void> {
  const csp = await readCspViolations(page, col);
  assert.deepEqual(col.pageErrors, [], `${label}: pageerror`);
  assert.deepEqual(col.consoleErrors, [], `${label}: console.error`);
  assert.deepEqual(csp, [], `${label}: securitypolicyviolation`);
}

async function assertNoHorizontalOverflow(page: Page, label: string): Promise<void> {
  const m = await page.evaluate(() => ({
    scrollW: document.documentElement.scrollWidth,
    innerW: window.innerWidth,
  }));
  assert.ok(
    m.scrollW <= m.innerW,
    `${label}: horizontal overflow scrollWidth=${m.scrollW} > innerWidth=${m.innerW}`,
  );
}

async function assertCoarseTargets(page: Page, label: string): Promise<void> {
  const failures = await page.evaluate(() => {
    const out: string[] = [];
    const controls = Array.from(
      document.querySelectorAll<HTMLElement>("button:not([hidden]), summary:not([hidden]), input[type='text']:not([hidden])"),
    );
    for (const el of controls) {
      const st = getComputedStyle(el);
      if (st.display === "none" || st.visibility === "hidden") continue;
      const r = el.getBoundingClientRect();
      if (r.width <= 0 && r.height <= 0) continue;
      const tag = el.id ? `#${el.id}` : el.tagName.toLowerCase();
      if (r.width < 43.5 || r.height < 43.5) {
        out.push(`${tag} is ${r.width.toFixed(1)}x${r.height.toFixed(1)} (< 44x44)`);
      }
    }
    return out;
  });
  assert.deepEqual(failures, [], `${label}: coarse-pointer tap target floor failed`);
}

async function assertPlaceholderContrast(page: Page, selector: string, label: string): Promise<void> {
  const res = await page.evaluate((sel) => {
    const el = document.querySelector<HTMLElement>(sel);
    if (!el) return null;
    const parseRGB = (css: string): [number, number, number] | null => {
      const m = /rgba?\(\s*([0-9.]+)[,\s]+([0-9.]+)[,\s]+([0-9.]+)/.exec(css);
      if (!m) return null;
      return [Number(m[1]), Number(m[2]), Number(m[3])];
    };
    const lum = ([r, g, b]: [number, number, number]): number => {
      const ch = (v: number) => {
        const s = v / 255;
        return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
      };
      return 0.2126 * ch(r) + 0.7152 * ch(g) + 0.0722 * ch(b);
    };
    const fgRaw = getComputedStyle(el, "::placeholder").color;
    const bgRaw = getComputedStyle(el).backgroundColor;
    const fg = parseRGB(fgRaw);
    const bg = parseRGB(bgRaw);
    if (!fg || !bg) return { fgRaw, bgRaw, ratio: 0 };
    const l1 = lum(fg);
    const l2 = lum(bg);
    const ratio = (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
    return { fgRaw, bgRaw, ratio };
  }, selector);
  assert.ok(res, `${label}: missing ${selector}`);
  assert.ok(
    res.ratio >= 4.5,
    `${label}: placeholder contrast ${res.fgRaw} on ${res.bgRaw} = ${res.ratio.toFixed(2)}:1 < 4.5:1`,
  );
}

async function waitSettledPaint(page: Page): Promise<void> {
  await page.evaluate(async () => {
    if (document.fonts && document.fonts.ready) {
      await document.fonts.ready;
    }
    await new Promise<void>((resolve) => requestAnimationFrame(() => requestAnimationFrame(() => resolve())));
  });
}

async function maybeShot(page: Page, filename: string): Promise<void> {
  if (!CAPTURE_DIR) return;
  await waitSettledPaint(page);
  fs.mkdirSync(CAPTURE_DIR, { recursive: true });
  await page.screenshot({ path: path.join(CAPTURE_DIR, filename), fullPage: false });
}

async function assertDeviceListNoOverlap(page: Page, label: string): Promise<void> {
  const issues = await page.evaluate(() => {
    const out: string[] = [];
    const options = Array.from(document.querySelectorAll<HTMLElement>("#device-list .device-option"));
    for (let i = 0; i < options.length; i++) {
      const el = options[i]!;
      if (el.scrollHeight > el.clientHeight + 2) {
        out.push(`option[${i}] text overflows box (scrollHeight=${el.scrollHeight} > clientHeight=${el.clientHeight})`);
      }
      if (i > 0) {
        const prev = options[i - 1]!.getBoundingClientRect();
        const curr = el.getBoundingClientRect();
        const minGap = el.getAttribute("data-group-first") === "true" ? 16 : 2;
        if (curr.top < prev.bottom + minGap - 0.5) {
          out.push(
            `option[${i}] top=${curr.top.toFixed(1)} collides with option[${i - 1}] bottom=${prev.bottom.toFixed(1)} (minGap=${minGap})`,
          );
        }
      }
    }
    return out;
  });
  assert.deepEqual(issues, [], `${label}: #device-list overlap/squish issues`);
}

async function assertStatusBarNoOverlap(page: Page, label: string): Promise<void> {
  const issues = await page.evaluate(() => {
    const out: string[] = [];
    const bar = document.getElementById("status-bar");
    if (!bar) return ["missing #status-bar"];
    const barRect = bar.getBoundingClientRect();
    const ids = ["conn-state", "device-label", "rights-badge", "countdown", "link-state", "release-btn"];
    const visible: Array<{ id: string; rect: DOMRect }> = [];
    for (const id of ids) {
      const el = document.getElementById(id);
      if (!el || el.hidden) continue;
      const st = getComputedStyle(el);
      if (st.display === "none" || st.visibility === "hidden") continue;
      const r = el.getBoundingClientRect();
      if (r.width <= 0.5 || r.height <= 0.5) continue;
      visible.push({ id, rect: r });
      if (r.left < barRect.left - 0.5 || r.right > barRect.right + 0.5) {
        out.push(`#${id} [${r.left.toFixed(1)}, ${r.right.toFixed(1)}] escapes #status-bar [${barRect.left.toFixed(1)}, ${barRect.right.toFixed(1)}]`);
      }
    }
    for (let i = 1; i < visible.length; i++) {
      const prev = visible[i - 1]!;
      const curr = visible[i]!;
      if (prev.rect.right > curr.rect.left + 0.5) {
        out.push(
          `#${prev.id} right=${prev.rect.right.toFixed(1)} overlaps #${curr.id} left=${curr.rect.left.toFixed(1)}`,
        );
      }
    }
    return out;
  });
  assert.deepEqual(issues, [], `${label}: #status-bar overlap issues`);
}

before(async () => {
  tmpBinDir = fs.mkdtempSync(path.join(os.tmpdir(), "ds-webui-bins-"));
  lendHarnessBin = path.join(tmpBinDir, "lendui.test");
  openHarnessBin = path.join(tmpBinDir, "broker.test");
  screenHarnessBin = path.join(tmpBinDir, "screen.test");
  screenPageBin = path.join(tmpBinDir, "screenui.test");
  buildGoTestBin("./internal/lendui", lendHarnessBin);
  buildGoTestBin("./internal/broker", openHarnessBin);
  buildGoTestBin("./internal/screen", screenHarnessBin);
  buildGoTestBin("./internal/screenui", screenPageBin);
  browser = await chromium.launch({ headless: true });
});

after(async () => {
  if (browser) await browser.close();
  if (tmpBinDir) fs.rmSync(tmpBinDir, { recursive: true, force: true });
});

test(
  "lendui passes seven-viewport audit (light & dark), grouping/badges, <=2 Tab Stop, keyboard Grant+Stop, zero CSP/console errors",
  { timeout: 90_000 },
  async () => {
    assert.ok(browser);
    const proc = await startTestProc(
      lendHarnessBin,
      "TestLendUIPageHarness",
      { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "normal" },
      "DS_LEND_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: "light" });
      const page = await ctx.newPage();
      const col = await attachCollectors(page);
      await page.goto(proc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#view-pending:not([hidden])");

      // Verify all 4 platform/kind groups, vector silhouettes, filter chip, and badges render.
      const groups = await page.evaluate(() =>
        Array.from(document.querySelectorAll<HTMLElement>("#device-list .device-option[data-group-first='true']")).map(
          (el) => el.getAttribute("data-group-label"),
        ),
      );
      assert.equal(groups.length, 4, `expected 4 platform/kind groups, got ${JSON.stringify(groups)}`);
      const silhouettes = await page.locator("#device-list .device-silhouette svg").count();
      assert.equal(silhouettes, 5, "expected one SVG silhouette per device row");

      // Sweep all 7 viewports in light and dark modes.
      for (const scheme of ["light", "dark"] as const) {
        await page.emulateMedia({ colorScheme: scheme });
        for (const vp of VIEWPORTS) {
          await page.setViewportSize({ width: vp.width, height: vp.height });
          await assertNoHorizontalOverflow(page, `lendui pending ${scheme} ${vp.name}`);
          await assertDeviceListNoOverlap(page, `lendui pending ${scheme} ${vp.name}`);
          if (vp.name === "1440x900") {
            // Primary Grant CTA must sit above the 900px desktop fold.
            const grantBox = await page.locator("#btn-grant").boundingBox();
            assert.ok(grantBox, "expected #btn-grant bounding box");
            assert.ok(
              grantBox.y + grantBox.height <= 900,
              `lendui pending ${scheme} 1440x900: #btn-grant bottom=${(grantBox.y + grantBox.height).toFixed(1)} > 900`,
            );
            // Language switch buttons must have non-empty visible labels.
            const langLabels = await page.evaluate(() => ({
              zh: document.getElementById("btn-lang-zh")?.textContent?.trim() ?? "",
              en: document.getElementById("btn-lang-en")?.textContent?.trim() ?? "",
            }));
            assert.equal(langLabels.zh, "中文");
            assert.equal(langLabels.en, "EN");
          }
          if (vp.name === "1440x900" || vp.name === "390x844") {
            await maybeShot(page, `lendui-pending-${scheme}-${vp.name}.png`);
          }
        }
      }

      // Verify duplicate [UNVERIFIED REMOTE CALLER] row is hidden when caller is default unverified.
      assert.equal(await page.locator("#caller-banner").isVisible(), true);
      assert.equal(await page.locator("#meta-caller").isVisible(), false, "default unverified caller must not duplicate in meta-grid");

      // Verify scroll cue signals 5th+ devices below the scroll fold and clears when scrolled to bottom.
      await page.setViewportSize({ width: 1440, height: 900 });
      const overflowInfo = await page.evaluate(() => {
        const list = document.getElementById("device-list")!;
        const wrap = document.getElementById("device-list-wrap")!;
        return {
          overflows: list.scrollHeight > list.clientHeight + 4,
          bottomCue: wrap.getAttribute("data-scroll-bottom"),
        };
      });
      if (overflowInfo.overflows) {
        assert.equal(overflowInfo.bottomCue, "true", "overflowing #device-list must show bottom scroll cue");
        await page.evaluate(() => {
          const list = document.getElementById("device-list")!;
          list.scrollTop = list.scrollHeight;
        });
        await page.waitForFunction(
          () => document.getElementById("device-list-wrap")?.getAttribute("data-scroll-bottom") === "false",
          null,
          { timeout: 3000 },
        );
        await page.evaluate(() => {
          const list = document.getElementById("device-list")!;
          list.scrollTop = 0;
        });
      }

      // Keyboard-only Grant flow + <=2 Tab stops to Stop in active view.
      await page.emulateMedia({ colorScheme: "light" });
      await page.setViewportSize({ width: 1440, height: 900 });
      // Select ready Android emulator (shows localized ZH virtual loopback debug notice without English sentence).
      const emuRadio = page.locator("#device-list input[value='emulator-5554']");
      await emuRadio.focus();
      await page.keyboard.press("Space");
      const consentZh = await page.locator("#consent-text").textContent();
      assert.ok(consentZh?.includes("本机回环服务"), `expected pure ZH virtual emulator notice in consent: ${consentZh}`);
      assert.ok(!consentZh?.includes("loopback services"), `ZH consent must not embed English warning: ${consentZh}`);
      await page.click("#btn-lang-en");
      const consentEn = await page.locator("#consent-text").textContent();
      assert.ok(consentEn?.includes("loopback services"), `expected EN virtual emulator notice in consent: ${consentEn}`);
      await page.click("#btn-lang-zh");

      // Verify focus-visible outline >= 2px on primary Grant button via keyboard Tab navigation.
      await page.locator("#keep-awake").focus();
      await page.keyboard.press("Tab");
      const grantFocused = await page.evaluate(() => document.activeElement?.id === "btn-grant");
      assert.equal(grantFocused, true, "expected Tab from #keep-awake to land on #btn-grant");
      const grantOutline = await page.evaluate(() =>
        Number.parseFloat(getComputedStyle(document.getElementById("btn-grant")!).outlineWidth),
      );
      assert.ok(grantOutline >= 2, `expected :focus-visible outline >= 2px on #btn-grant, got ${grantOutline}px`);
      await page.keyboard.press("Enter");
      await page.waitForSelector("#view-active:not([hidden])");
      // Active details disclosure starts collapsed (no duplicated telemetry rows visible by default).
      assert.equal(await page.locator("#active-details").evaluate((el) => (el as HTMLDetailsElement).open), false);

      // Capture active view screenshots in light & dark.
      for (const scheme of ["light", "dark"] as const) {
        await page.emulateMedia({ colorScheme: scheme });
        for (const vp of VIEWPORTS) {
          await page.setViewportSize({ width: vp.width, height: vp.height });
          await assertNoHorizontalOverflow(page, `lendui active ${scheme} ${vp.name}`);
          if (vp.name === "1440x900" || vp.name === "390x844") {
            await maybeShot(page, `lendui-active-${scheme}-${vp.name}.png`);
          }
        }
      }

      // Verify Stop button is <= 2 Tab stops from top of document, visible, and keyboard-actionable with no modal!
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
      let reachedStop = false;
      for (let tabs = 1; tabs <= 2; tabs++) {
        await page.keyboard.press("Tab");
        const activeId = await page.evaluate(() => document.activeElement?.id ?? "");
        if (activeId === "btn-stop") {
          reachedStop = true;
          break;
        }
      }
      assert.equal(reachedStop, true, "#btn-stop must be reachable within <= 2 Tab stops from the top");
      const outlineWidth = await page.evaluate(() => {
        const el = document.getElementById("btn-stop")!;
        return Number.parseFloat(getComputedStyle(el).outlineWidth);
      });
      assert.ok(outlineWidth >= 2, `expected :focus-visible outline >= 2px on #btn-stop, got ${outlineWidth}px`);

      await page.keyboard.press("Enter");
      await page.waitForSelector("#view-ended:not([hidden])");
      await assertNoHorizontalOverflow(page, "lendui ended 1440x900");
      await assertCleanPage(page, col, "lendui");
      await ctx.close();

      // S1-5: coarse-pointer tap target floor (>= 44x44) on lendui including language switch.
      const touchProc = await startTestProc(
        lendHarnessBin,
        "TestLendUIPageHarness",
        { DEVICE_SLOT_LENDUI_HARNESS: "1", DEVICE_SLOT_LENDUI_HARNESS_MODE: "normal" },
        "DS_LEND_READY=",
      );
      const touchCtx = await browser.newContext({
        viewport: { width: 390, height: 844 },
        hasTouch: true,
        isMobile: true,
      });
      try {
        const touchPage = await touchCtx.newPage();
        const touchCol = await attachCollectors(touchPage);
        await touchPage.goto(touchProc.ready, { waitUntil: "domcontentloaded" });
        await touchPage.waitForSelector("#view-pending:not([hidden])");
        await assertCoarseTargets(touchPage, "lendui coarse 390x844");
        await assertCleanPage(touchPage, touchCol, "lendui coarse");
      } finally {
        await touchCtx.close();
        await touchProc.stop();
      }
    } finally {
      await proc.stop();
    }
  },
);

test(
  "/open passes seven-viewport audit (light & dark), cross-platform copy, copy fallback, and zero CSP/console errors",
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
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: "light" });
      const page = await ctx.newPage();
      const col = await attachCollectors(page);
      await page.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#ready:not([hidden])");

      const ownerDescZh = await page.locator("#role-owner-desc").textContent();
      assert.ok(ownerDescZh?.includes("Android 或 iOS"), `expected cross-platform ZH copy, got ${ownerDescZh}`);
      assert.equal(await page.locator("#role-owner-title").textContent(), "设备持有人");
      await page.click("#lang-en");
      const ownerDescEn = await page.locator("#role-owner-desc").textContent();
      assert.ok(ownerDescEn?.includes("Android or iOS"), `expected cross-platform EN copy, got ${ownerDescEn}`);
      assert.equal(await page.locator("#role-owner-title").textContent(), "Device owner");
      await page.click("#lang-zh");

      // Sweep viewports & capture pristine screenshots BEFORE mutating copy button state.
      for (const scheme of ["light", "dark"] as const) {
        await page.emulateMedia({ colorScheme: scheme });
        for (const vp of VIEWPORTS) {
          await page.setViewportSize({ width: vp.width, height: vp.height });
          await assertNoHorizontalOverflow(page, `/open ready ${scheme} ${vp.name}`);
          if (vp.name === "1440x900" || vp.name === "390x844") {
            await maybeShot(page, `open-ready-${scheme}-${vp.name}.png`);
          }
        }
      }

      // S1-2: Copy button rejects gracefully without pageerror or false "已复制", and succeeds on resolve.
      await page.emulateMedia({ colorScheme: "light" });
      await page.setViewportSize({ width: 1440, height: 900 });
      await page.evaluate(() => {
        Object.defineProperty(navigator, "clipboard", {
          configurable: true,
          value: {
            writeText: () => Promise.reject(new DOMException("denied", "NotAllowedError")),
          },
        });
      });
      await page.click("#copy-cmd");
      await page.waitForTimeout(50);
      assert.equal(await page.locator("#copy-cmd").textContent(), "复制命令");
      await assertCleanPage(page, col, "/open rejected clipboard");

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
      await page.click("#copy-cmd");
      await page.waitForFunction(() => document.getElementById("copy-cmd")?.textContent === "已复制");
      const copied = await page.evaluate(() => (window as unknown as { __dsCopied?: string[] }).__dsCopied ?? []);
      assert.deepEqual(copied, ["device-slot lend accept"]);

      // Check invalid state across viewports too.
      await page.goto(proc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForSelector("#invalid:not([hidden])");
      for (const vp of VIEWPORTS) {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await assertNoHorizontalOverflow(page, `/open invalid ${vp.name}`);
      }
      await assertCleanPage(page, col, "/open");
      await ctx.close();

      // S1-5: coarse-pointer tap targets >= 44x44 on /open (including language toggle and copy button).
      const touchCtx = await browser.newContext({
        viewport: { width: 390, height: 844 },
        hasTouch: true,
        isMobile: true,
      });
      try {
        const touchPage = await touchCtx.newPage();
        const touchCol = await attachCollectors(touchPage);
        await touchPage.goto(proc.ready + VALID_OPEN_HASH, { waitUntil: "domcontentloaded" });
        await touchPage.waitForSelector("#ready:not([hidden])");
        await assertCoarseTargets(touchPage, "/open coarse 390x844");
        await assertCleanPage(touchPage, touchCol, "/open coarse");
      } finally {
        await touchCtx.close();
      }
    } finally {
      await proc.stop();
    }
  },
);

test(
  "screenui passes seven-viewport audit (#stage >= 240x200, no overflow, 16px mobile input, zero CSP/console errors)",
  { timeout: 60_000 },
  async () => {
    assert.ok(browser);
    const screenSock = await startTestProc(
      screenHarnessBin,
      "TestScreenBrowserHarness",
      {
        DEVICE_SLOT_SCREEN_BROWSER_HARNESS: "1",
        DEVICE_SLOT_SCREEN_HARNESS_RIGHTS: "interact",
      },
      "DS_HARNESS_READY=",
    );
    const readyJSON = JSON.parse(screenSock.ready) as { socket: string };
    const uiProc = await startTestProc(
      screenPageBin,
      "TestScreenUIPageHarness",
      {
        DEVICE_SLOT_SCREENUI_HARNESS: "1",
        DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: readyJSON.socket,
        DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
      },
      "DS_UI_READY=",
    );
    try {
      const ctx = await browser.newContext({ viewport: { width: 1440, height: 900 }, colorScheme: "light" });
      const page = await ctx.newPage();
      const col = await attachCollectors(page);
      await page.goto(uiProc.ready, { waitUntil: "domcontentloaded" });
      await page.waitForFunction(() => document.getElementById("conn-state")?.textContent === "Live", null, {
        timeout: 15_000,
      });

      // S1-1: screenui consumes shared tokens.css directly (no palette shadowing) under BOTH OS themes.
      const stageBg = await page.evaluate(() => getComputedStyle(document.getElementById("stage")!).backgroundColor);
      assert.equal(stageBg, "rgb(11, 12, 14)", `expected darkroom stage bg rgb(11, 12, 14), got ${stageBg}`);
      // S1-5 & S3-2: fine-pointer desktop controls (including #lang-zh, #lang-en, #release-btn) meet the 36x36 floor.
      const fineFailures = await page.evaluate(() => {
        const out: string[] = [];
        for (const el of Array.from(
          document.querySelectorAll<HTMLElement>("button:not([hidden]), summary:not([hidden]), input[type='text']:not([hidden])"),
        )) {
          const st = getComputedStyle(el);
          if (st.display === "none" || st.visibility === "hidden") continue;
          const r = el.getBoundingClientRect();
          if (r.width <= 0 && r.height <= 0) continue;
          const tag = el.id ? `#${el.id}` : el.tagName.toLowerCase();
          if (r.width < 35.5 || r.height < 35.5) {
            out.push(`${tag} is ${r.width.toFixed(1)}x${r.height.toFixed(1)} (< 36x36)`);
          }
        }
        return out;
      });
      assert.deepEqual(fineFailures, [], "screenui fine-pointer desktop 1440x900 target floor failed");
      // #conn-state hugs its "Live" text cleanly (no 180px stretched empty tail) and all labels stay >= 12px.
      const connBox = await page.locator("#conn-state").boundingBox();
      assert.ok(connBox && connBox.width <= 96, `expected #conn-state to hug "Live" text (<= 96px), got ${connBox?.width}`);
      const sub12 = await page.evaluate(() => {
        const bad: string[] = [];
        for (const el of Array.from(document.querySelectorAll<HTMLElement>(".deck-label, .key-label, #screen-status"))) {
          const px = Number.parseFloat(getComputedStyle(el).fontSize);
          if (px < 11.9) bad.push(`${el.id || el.className}:${px}px`);
        }
        return bad;
      });
      assert.deepEqual(sub12, [], `screenui labels below 12px floor: ${JSON.stringify(sub12)}`);
      // S1-6: rendered #text-input placeholder meets WCAG AA 4.5:1 against input background.
      await assertPlaceholderContrast(page, "#text-input", "screenui live 1440x900");

      for (const vp of VIEWPORTS) {
        await page.setViewportSize({ width: vp.width, height: vp.height });
        await assertNoHorizontalOverflow(page, `screenui live ${vp.name}`);
        await assertStatusBarNoOverlap(page, `screenui live ${vp.name}`);
        const rect = await page.locator("#stage").boundingBox();
        assert.ok(rect, `screenui ${vp.name}: #stage missing`);
        assert.ok(
          rect.width >= 240 && rect.height >= 200,
          `screenui ${vp.name}: #stage ${rect.width.toFixed(1)}x${rect.height.toFixed(1)} < 240x200`,
        );
        if (vp.width <= 768) {
          const inputFontSize = await page.evaluate(() =>
            Number.parseFloat(getComputedStyle(document.getElementById("text-input")!).fontSize),
          );
          assert.ok(inputFontSize >= 16, `screenui ${vp.name}: #text-input fontSize=${inputFontSize}px < 16px`);
        }
        if (vp.name === "320x568" || vp.name === "390x844") {
          // S1-4: narrow viewports expose rights and link telemetry inside #diagnostics,
          // and toggling link row hidden/visible while Diagnostics is open preserves #stage geometry (0px delta).
          await page.locator("#diagnostics summary").click();
          const diagRights = await page.locator("#diag-rights").textContent();
          const diagLink = await page.locator("#diag-link").textContent();
          assert.equal(diagRights, "interact", `screenui ${vp.name}: expected #diag-rights=interact`);
          assert.ok(
            diagLink?.includes("relay") && diagLink.includes("epoch 2"),
            `screenui ${vp.name}: expected #diag-link telemetry, got ${diagLink}`,
          );
          const beforeStage = await page.locator("#stage").boundingBox();
          await page.evaluate(() => {
            const row = document.getElementById("diag-link-row");
            if (row) row.hidden = true;
          });
          const hiddenStage = await page.locator("#stage").boundingBox();
          await page.evaluate(() => {
            const row = document.getElementById("diag-link-row");
            if (row) row.hidden = false;
          });
          const restoredStage = await page.locator("#stage").boundingBox();
          assert.ok(beforeStage && hiddenStage && restoredStage);
          assert.equal(Math.round(hiddenStage.height), Math.round(beforeStage.height), `screenui ${vp.name}: #diag-link-row toggle changed #stage height`);
          assert.equal(Math.round(restoredStage.height), Math.round(beforeStage.height), `screenui ${vp.name}: #diag-link-row restore changed #stage height`);
          await page.locator("#diagnostics summary").click();
        }
        if (vp.name === "1440x900" || vp.name === "390x844" || vp.name === "844x390") {
          await maybeShot(page, `screenui-live-${vp.name}.png`);
        }
      }

      await assertCleanPage(page, col, "screenui");
      await ctx.close();

      // S1-1 live token propagation proof: mutating dark --accent in /tokens.css takes effect
      // on screenui under BOTH OS light and OS dark themes (proving zero palette shadowing).
      const uiProcTok = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: readyJSON.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      const tokCtx = await browser.newContext({ viewport: { width: 1024, height: 768 }, colorScheme: "light" });
      try {
        const tokPage = await tokCtx.newPage();
        await tokPage.route("**/tokens.css", async (route) => {
          const resp = await route.fetch();
          const body = (await resp.text()).replace("--accent: #0a84ff;", "--accent: #77ccff;");
          await route.fulfill({ response: resp, body });
        });
        await tokPage.goto(uiProcTok.ready, { waitUntil: "domcontentloaded" });
        for (const scheme of ["light", "dark"] as const) {
          await tokPage.emulateMedia({ colorScheme: scheme });
          const effAccent = await tokPage.evaluate(() =>
            getComputedStyle(document.documentElement).getPropertyValue("--accent").trim().toLowerCase(),
          );
          assert.equal(effAccent, "#77ccff", `screenui under OS ${scheme} did not reflect /tokens.css --accent`);
        }
      } finally {
        await uiProcTok.stop();
        await tokCtx.close();
      }

      // S1-5: coarse pointer targets >= 44x44 across buttons, input, release, and diagnostics summary.
      const touchCtx = await browser.newContext({
        viewport: { width: 390, height: 844 },
        hasTouch: true,
        isMobile: true,
      });
      const touchPage = await touchCtx.newPage();
      const touchCol = await attachCollectors(touchPage);
      const uiProc2 = await startTestProc(
        screenPageBin,
        "TestScreenUIPageHarness",
        {
          DEVICE_SLOT_SCREENUI_HARNESS: "1",
          DEVICE_SLOT_SCREENUI_HARNESS_SOCKET: readyJSON.socket,
          DEVICE_SLOT_SCREENUI_HARNESS_TTL: "300",
        },
        "DS_UI_READY=",
      );
      try {
        await touchPage.goto(uiProc2.ready, { waitUntil: "domcontentloaded" });
        await touchPage.waitForFunction(() => document.getElementById("conn-state")?.textContent === "Live", null, {
          timeout: 15_000,
        });
        await assertCoarseTargets(touchPage, "screenui coarse 390x844");
        await touchPage.setViewportSize({ width: 320, height: 568 });
        await assertCoarseTargets(touchPage, "screenui coarse 320x568");
        // S3-2: desktop-width coarse pointer (1440x900) must also keep both #lang-zh and #lang-en >= 44x44.
        await touchPage.setViewportSize({ width: 1440, height: 900 });
        await assertCoarseTargets(touchPage, "screenui coarse 1440x900");
        await assertStatusBarNoOverlap(touchPage, "screenui coarse 1440x900");
        await assertCleanPage(touchPage, touchCol, "screenui touch");
      } finally {
        await uiProc2.stop();
        await touchCtx.close();
      }
    } finally {
      await uiProc.stop();
      await screenSock.stop();
    }
  },
);
