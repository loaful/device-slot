import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { runInNewContext } from "node:vm";
import { describe, expect, it } from "vitest";
import { OPEN_PAGE_HTML } from "../src/openpage";

interface Vector {
  name: string;
  hash: string;
  search: string;
  link: string;
}

const VECTORS: Vector[] = JSON.parse(
  readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../../../internal/broker/testdata/openpage_vectors.json"), "utf8"),
).vectors;

const V2_VECTORS: Vector[] = JSON.parse(
  readFileSync(resolve(dirname(fileURLToPath(import.meta.url)), "../../../internal/broker/testdata/openpage_v2_vectors.json"), "utf8"),
).vectors;

const SCRIPT = (() => {
  const m = [...OPEN_PAGE_HTML.matchAll(/<script>([\s\S]*?)<\/script>/g)];
  if (m.length !== 1) throw new Error(`page has ${m.length} inline scripts`);
  return m[0]![1]!;
})();

interface FakeElement {
  hidden: boolean;
  href: string;
  disabled: boolean;
  tabIndex: number;
  className: string;
  textContent: string;
  attrs: Record<string, string>;
  listeners: Record<string, Array<(ev?: { preventDefault?: () => void }) => void>>;
  setAttribute(name: string, val: string): void;
  getAttribute(name: string): string | null;
  addEventListener(ev: string, fn: (ev?: { preventDefault?: () => void }) => void): void;
  click(): { prevented: boolean };
}

function makeEl(initial?: Partial<Pick<FakeElement, "hidden" | "href">>): FakeElement {
  const el: FakeElement = {
    hidden: initial?.hidden ?? false,
    href: initial?.href ?? "",
    disabled: false,
    tabIndex: 0,
    className: "",
    textContent: "",
    attrs: {},
    listeners: {},
    setAttribute(name: string, val: string) {
      this.attrs[name] = String(val);
    },
    getAttribute(name: string) {
      return Object.prototype.hasOwnProperty.call(this.attrs, name) ? this.attrs[name]! : null;
    },
    addEventListener(ev: string, fn: (ev?: { preventDefault?: () => void }) => void) {
      (this.listeners[ev] = this.listeners[ev] || []).push(fn);
    },
    click() {
      let prevented = false;
      const ev = { preventDefault: () => { prevented = true; } };
      for (const fn of this.listeners.click ?? []) fn(ev);
      return { prevented };
    },
  };
  return el;
}

interface LoadOptions {
  pathname?: string;
  href?: string;
  language?: string;
  languages?: string[];
}

/** Runs the page's script as a browser would load it at `hash` + `search`. */
function load(hash: string, search: string, opts?: LoadOptions) {
  const elements: Record<string, FakeElement> = {
    "lang-switch": makeEl(),
    "lang-zh": makeEl(),
    "lang-en": makeEl(),
    ready: makeEl({ hidden: true }),
    "progress-track": makeEl({ hidden: true }),
    "status-row": makeEl(),
    spinner: makeEl({ hidden: true }),
    "status-text": makeEl(),
    "lead-text": makeEl(),
    open: makeEl({ hidden: false, href: "#" }),
    "hint-p1": makeEl(),
    "hint-p2": makeEl(),
    "hint-p3": makeEl(),
    invalid: makeEl({ hidden: true }),
    "invalid-heading": makeEl(),
    "invalid-text": makeEl(),
  };
  const replaced: string[] = [];
  const navigations: string[] = [];
  const docListeners: Record<string, Array<() => void>> = {};
  const winListeners: Record<string, Array<() => void>> = {};
  const timers = new Map<number, { fn: () => void; ms: number }>();
  let nextTimerId = 1;

  const pathname = opts?.pathname ?? "/slot/open";
  let curHref = opts?.href ?? `https://broker.test${pathname}${search}${hash}`;
  const location = {
    hash,
    search,
    pathname,
    get href() {
      return curHref;
    },
    set href(v: string) {
      curHref = v;
      navigations.push(v);
    },
  };
  const navigator = {
    language: opts?.language ?? "en-US",
    languages: opts?.languages ?? (opts?.language ? [opts.language] : ["en-US"]),
  };
  const window = {
    location,
    navigator,
    history: { replaceState: (_s: unknown, _t: string, url: string) => replaced.push(url) },
    addEventListener(ev: string, fn: () => void) {
      (winListeners[ev] = winListeners[ev] || []).push(fn);
    },
  };
  const document = {
    documentElement: { lang: "en" },
    hidden: false,
    visibilityState: "visible",
    getElementById: (id: string) => {
      const el = elements[id];
      if (!el) throw new Error(`no element ${id}`);
      return el;
    },
    addEventListener(ev: string, fn: () => void) {
      (docListeners[ev] = docListeners[ev] || []).push(fn);
    },
  };
  const setTimeoutFn = (fn: () => void, ms = 0) => {
    const id = nextTimerId++;
    timers.set(id, { fn, ms });
    return id;
  };
  const clearTimeoutFn = (id: number) => {
    timers.delete(id);
  };
  const ctx: Record<string, unknown> = {
    window,
    document,
    navigator,
    setTimeout: setTimeoutFn,
    clearTimeout: clearTimeoutFn,
  };
  runInNewContext(SCRIPT, ctx);
  return {
    elements,
    location,
    replaced,
    navigations,
    document,
    timers,
    flushTimers() {
      const entries = [...timers.entries()];
      timers.clear();
      for (const [, t] of entries) t.fn();
    },
    triggerVisibilityHidden() {
      document.hidden = true;
      document.visibilityState = "hidden";
      for (const fn of docListeners.visibilitychange ?? []) fn();
    },
    triggerBlur() {
      for (const fn of winListeners.blur ?? []) fn();
    },
    approvalLink: ctx.approvalLink as (h: string, s: string) => string,
  };
}

describe("/open page script", () => {
  it("uses no unsafe DOM sinks, enforces light-only theme, and omits em-dashes", () => {
    for (const sink of ["innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval("]) {
      expect(SCRIPT).not.toContain(sink);
    }
    expect(OPEN_PAGE_HTML).toContain("color-scheme:light");
    expect(OPEN_PAGE_HTML).not.toContain("prefers-color-scheme:dark");
    expect(OPEN_PAGE_HTML).not.toContain("prefers-color-scheme: dark");
    expect(OPEN_PAGE_HTML).not.toContain("—");
  });

  it("opens exactly the link the provider builds, and refuses what the provider refuses", () => {
    expect(VECTORS.length).toBeGreaterThanOrEqual(20);
    const { approvalLink } = load("", "");
    for (const v of VECTORS) expect(approvalLink(v.hash, v.search), v.name).toBe(v.link);
  });

  it("opens a valid link at once, offers it on the button, and drops the fragment from history", () => {
    const v = VECTORS.find((x) => x.name === "canonical")!;
    const page = load(v.hash, v.search);
    expect(page.location.href).toBe(v.link);
    expect(page.navigations).toEqual([v.link]);
    expect(page.elements.open!.href).toBe(v.link);
    expect(page.elements.ready!.hidden).toBe(false);
    expect(page.elements.invalid!.hidden).toBe(true);
    expect(page.replaced).toEqual(["/slot/open"]);
  });

  it("opens nothing for a refused fragment", () => {
    for (const v of VECTORS.filter((x) => x.link === "")) {
      const page = load(v.hash, v.search);
      expect(page.location.href, v.name).toBe(`https://broker.test/slot/open${v.search}${v.hash}`);
      expect(page.navigations, v.name).toEqual([]);
      expect(page.elements.open!.href, v.name).toBe("#");
      expect(page.elements.ready!.hidden, v.name).toBe(true);
      expect(page.elements.invalid!.hidden, v.name).toBe(false);
      expect(page.replaced, v.name).toEqual(["/slot/open"]);
    }
  });

  it("maps valid v2 lend fragments to device-slot://lend and refuses invalid ones", () => {
    expect(V2_VECTORS.length).toBeGreaterThanOrEqual(30);
    const { approvalLink } = load("", "");
    for (const v of V2_VECTORS) expect(approvalLink(v.hash, v.search), v.name).toBe(v.link);

    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, ok.search);
    expect(page.location.href).toBe(ok.link);
    expect(page.elements.open!.href).toBe(ok.link);
    expect(page.elements.ready!.hidden).toBe(false);
    expect(page.elements.invalid!.hidden).toBe(true);
    expect(page.replaced).toEqual(["/slot/open"]);

    for (const bad of V2_VECTORS.filter((x) => x.link === "")) {
      const bp = load(bad.hash, bad.search);
      expect(bp.location.href, bad.name).toBe(`https://broker.test/slot/open${bad.search}${bad.hash}`);
      expect(bp.elements.open!.href, bad.name).toBe("#");
      expect(bp.elements.ready!.hidden, bad.name).toBe(true);
      expect(bp.elements.invalid!.hidden, bad.name).toBe(false);
      expect(bp.replaced, bad.name).toEqual(["/slot/open"]);
    }

    // S1-2: DOM entry point refuses >512-byte web URLs, percent-encoded paths,
    // and bare '?' query delimiters (where location.search === ""), while still
    // accepting an independent open_origin within 512 bytes.
    const indep = load(ok.hash, "", { pathname: "/open", href: `https://open.pages.example/open${ok.hash}` });
    expect(indep.location.href).toBe(ok.link);
    expect(indep.elements.ready!.hidden).toBe(false);

    const loopbackHTTP = load(ok.hash, "", { pathname: "/slot/open", href: `http://127.0.0.1:9000/slot/open${ok.hash}` });
    expect(loopbackHTTP.location.href).toBe(ok.link);
    expect(loopbackHTTP.elements.ready!.hidden).toBe(false);

    const longPath = "/" + "a".repeat(320) + "/open";
    for (const tc of [
      { name: "over 512-byte web URL", pathname: longPath, href: `https://broker.test${longPath}${ok.hash}` },
      { name: "percent-encoded path", pathname: "/slot/%6fpen", href: `https://broker.test/slot/%6fpen${ok.hash}` },
      { name: "bare query delimiter", pathname: "/slot/open", href: `https://open.pages.example/slot/open?${ok.hash}` },
      { name: "userinfo in page URL", pathname: "/slot/open", href: `https://u:p@broker.test/slot/open${ok.hash}` },
      { name: "cleartext non-loopback http page", pathname: "/slot/open", href: `http://independent.example/slot/open${ok.hash}` },
    ]) {
      const p = load(ok.hash, "", { pathname: tc.pathname, href: tc.href });
      expect(p.location.href, tc.name).toBe(tc.href);
      expect(p.elements.open!.href, tc.name).toBe("#");
      expect(p.elements.ready!.hidden, tc.name).toBe(true);
      expect(p.elements.invalid!.hidden, tc.name).toBe(false);
    }
  });

  it("defaults to Simplified Chinese and toggles live between zh and en", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;

    // Defaults to zh-CN even when browser navigator reports en-US
    const page = load(ok.hash, "", { languages: ["en-US"], language: "en-US" });
    expect(page.document.documentElement.lang).toBe("zh-CN");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("true");
    expect(page.elements["lang-en"]!.getAttribute("aria-pressed")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toContain("正在本机打开 device-slot");
    expect(page.elements.open!.textContent).toContain("正在打开 device-slot");

    // Live toggle to EN preserves launching lock, progress bar & spinner
    page.elements["lang-en"]!.click();
    expect(page.document.documentElement.lang).toBe("en");
    expect(page.elements["lang-en"]!.getAttribute("aria-pressed")).toBe("true");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toContain("Opening device-slot");
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["progress-track"]!.hidden).toBe(false);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");
    expect(page.navigations).toHaveLength(1);

    // Toggle back to zh cleanly
    page.elements["lang-zh"]!.click();
    expect(page.document.documentElement.lang).toBe("zh-CN");
    expect(page.elements["status-text"]!.textContent).toContain("正在本机打开 device-slot");

    // Invalid link also defaults to Chinese and toggles to English
    const invPage = load("", "", { languages: ["en-US"], language: "en-US" });
    expect(invPage.document.documentElement.lang).toBe("zh-CN");
    expect(invPage.elements["invalid-heading"]!.textContent).toBe("链接无效");
    expect(invPage.elements["invalid-text"]!.textContent).toContain("链接不完整或格式无效");
    invPage.elements["lang-en"]!.click();
    expect(invPage.document.documentElement.lang).toBe("en");
    expect(invPage.elements["invalid-heading"]!.textContent).toBe("Invalid link");
    expect(invPage.elements["invalid-text"]!.textContent).toContain("incomplete or malformed");
  });

  it("locks the launch control across the full cooldown (including after handoff), ignores stale blur after timeout, and uses accurate v1/v2 handoff copy", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, "");

    // Auto-launch starts in locked launching state with progress bar, spinner, and aria-busy
    expect(page.navigations).toEqual([ok.link]);
    expect(page.elements["progress-track"]!.hidden).toBe(false);
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["status-row"]!.getAttribute("aria-busy")).toBe("true");
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");

    // Rapid duplicate clicks during cooldown are blocked and trigger zero extra navigations
    const c1 = page.elements.open!.click();
    const c2 = page.elements.open!.click();
    expect(c1.prevented).toBe(true);
    expect(c2.prevented).toBe(true);
    expect(page.navigations).toEqual([ok.link]);

    // After cooldown expires with no handoff, retry control unlocks to ready state
    page.flushTimers();
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["status-row"]!.getAttribute("aria-busy")).toBe("false");
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("准备打开 device-slot");

    // S2 regression: late blur or visibilitychange after a no-handoff timeout must NOT flip ready -> opened
    page.triggerBlur();
    page.triggerVisibilityHidden();
    expect(page.elements["status-text"]!.textContent).toBe("准备打开 device-slot");
    expect(page.elements.open!.textContent).toBe("打开 device-slot");
    expect(page.elements.open!.disabled).toBe(false);

    // Manual retry triggers exactly one launch and re-locks during cooldown
    page.elements.open!.click();
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["progress-track"]!.hidden).toBe(false);

    // S1 regression (visibilitychange path): handoff updates copy to opened while keeping cooldown lock active until timer expires
    page.triggerVisibilityHidden();
    expect(page.timers.size).toBe(1);
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["status-text"]!.textContent).toBe("已在本地页面打开 device-slot");
    expect(page.elements["lead-text"]!.textContent).toContain("安全关闭此标签页");
    expect(page.elements.open!.textContent).toBe("重新打开 device-slot");
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");
    // Click BEFORE timer expiry is still blocked
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);
    // After timer expiry, retry button unlocks while opened copy stays intact
    page.flushTimers();
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("已在本地页面打开 device-slot");
    // Toggling to EN in opened state updates v2 opened copy cleanly
    page.elements["lang-en"]!.click();
    expect(page.elements["status-text"]!.textContent).toBe("Opened in the local device-slot page");
    expect(page.elements["lead-text"]!.textContent).toContain("safely close this tab");
    expect(page.elements.open!.textContent).toBe("Open device-slot again");
    // Click AFTER timer expiry triggers one fresh launch and re-locks
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link, ok.link]);
    expect(page.elements.open!.disabled).toBe(true);

    // S1 regression (blur path): blur keeps retry disabled until cooldown expires, then allows retry
    const blurPage = load(ok.hash, "");
    expect(blurPage.navigations).toEqual([ok.link]);
    expect(blurPage.elements.spinner!.hidden).toBe(false);
    blurPage.triggerBlur();
    expect(blurPage.elements.spinner!.hidden).toBe(true);
    expect(blurPage.elements["progress-track"]!.hidden).toBe(true);
    expect(blurPage.elements["status-text"]!.textContent).toBe("已在本地页面打开 device-slot");
    expect(blurPage.elements.open!.disabled).toBe(true);
    blurPage.elements.open!.click();
    expect(blurPage.navigations).toEqual([ok.link]);
    blurPage.flushTimers();
    expect(blurPage.elements.open!.disabled).toBe(false);
    blurPage.elements.open!.click();
    expect(blurPage.navigations).toEqual([ok.link, ok.link]);

    // S3 regression: v1 approve handoff copy names the native macOS dialog (not a browser page) in both zh and en
    const v1 = VECTORS.find((x) => x.name === "canonical")!;
    const v1Page = load(v1.hash, v1.search);
    expect(v1Page.navigations).toEqual([v1.link]);
    v1Page.triggerBlur();
    expect(v1Page.elements["status-text"]!.textContent).toBe("已在 Mac 上打开 device-slot");
    expect(v1Page.elements["lead-text"]!.textContent).toContain("原生授权对话框");
    expect(v1Page.elements["lead-text"]!.textContent).not.toContain("浏览器");
    v1Page.elements["lang-en"]!.click();
    expect(v1Page.elements["status-text"]!.textContent).toBe("Opened device-slot on your Mac");
    expect(v1Page.elements["lead-text"]!.textContent).toContain("native approval dialog");
    expect(v1Page.elements["lead-text"]!.textContent).not.toContain("browser");
  });
});
