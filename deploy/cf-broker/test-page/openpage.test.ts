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

const TESTDATA = resolve(dirname(fileURLToPath(import.meta.url)), "../../../internal/broker/testdata");

const V2_VECTORS: Vector[] = JSON.parse(readFileSync(resolve(TESTDATA, "openpage_v2_vectors.json"), "utf8")).vectors;

interface ClaimVector extends Vector {
  href: string;
  rights?: string;
  platform?: string;
  kind?: string;
  screen?: boolean;
  ttl?: number;
  expiry?: number;
}

const CLAIM_VECTORS: ClaimVector[] = JSON.parse(readFileSync(resolve(TESTDATA, "openpage_claim_vectors.json"), "utf8")).vectors;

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
  clipboardMode?: "resolve" | "reject" | "unavailable";
}

/** Runs the page's script as a browser would load it at `hash` + `search`. */
function load(hash: string, search: string, opts?: LoadOptions) {
  // One fake per id in the served markup, starting hidden exactly when the
  // markup says so, so the fake DOM cannot drift from openpage.html.
  const elements: Record<string, FakeElement> = {};
  for (const m of OPEN_PAGE_HTML.matchAll(/<[a-z0-9]+\b([^>]*)\bid="([^"]+)"([^>]*)>/g)) {
    const attrs = `${m[1]} ${m[3]}`;
    elements[m[2]!] = makeEl({ hidden: /\bhidden\b/.test(attrs) });
  }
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
  const forbiddenStorage = (name: string) =>
    new Proxy({}, {
      get(_t, prop) {
        throw new Error(`${name}.${String(prop)} must not be touched`);
      },
      set(_t, prop) {
        throw new Error(`${name}.${String(prop)} must not be touched`);
      },
    });
  const copiedTexts: string[] = [];
  const clipboardMode = opts?.clipboardMode ?? "resolve";
  const navigator = {
    language: opts?.language ?? "en-US",
    languages: opts?.languages ?? (opts?.language ? [opts.language] : ["en-US"]),
    clipboard:
      clipboardMode === "unavailable"
        ? undefined
        : {
            writeText(text: string) {
              copiedTexts.push(text);
              if (clipboardMode === "reject") {
                return Promise.reject(new Error("NotAllowedError"));
              }
              return Promise.resolve();
            },
          },
    sendBeacon() {
      throw new Error("navigator.sendBeacon must not be called");
    },
  };
  const window = {
    location,
    navigator,
    localStorage: forbiddenStorage("localStorage"),
    sessionStorage: forbiddenStorage("sessionStorage"),
    indexedDB: forbiddenStorage("indexedDB"),
    history: { replaceState: (_s: unknown, _t: string, url: string) => replaced.push(url) },
    addEventListener(ev: string, fn: () => void) {
      (winListeners[ev] = winListeners[ev] || []).push(fn);
    },
  };
  const document = {
    documentElement: { lang: "en" },
    hidden: false,
    visibilityState: "visible",
    get cookie(): string {
      throw new Error("document.cookie must not be read");
    },
    set cookie(_v: string) {
      throw new Error("document.cookie must not be written");
    },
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
  const forbiddenCall = (name: string) => () => {
    throw new Error(`${name} must not be called`);
  };
  const ctx: Record<string, unknown> = {
    window,
    document,
    navigator,
    fetch: forbiddenCall("fetch"),
    XMLHttpRequest: forbiddenCall("XMLHttpRequest"),
    WebSocket: forbiddenCall("WebSocket"),
    EventSource: forbiddenCall("EventSource"),
    localStorage: window.localStorage,
    sessionStorage: window.sessionStorage,
    indexedDB: window.indexedDB,
    setTimeout: setTimeoutFn,
    clearTimeout: clearTimeoutFn,
  };
  runInNewContext(SCRIPT, ctx);
  return {
    elements,
    location,
    replaced,
    navigations,
    copiedTexts,
    document,
    timers,
    flushTimers() {
      const entries = [...timers.entries()];
      timers.clear();
      for (const [, t] of entries) t.fn();
    },
    triggerLoad() {
      for (const fn of docListeners.DOMContentLoaded ?? []) fn();
      for (const fn of winListeners.load ?? []) fn();
    },
    triggerVisibilityHidden() {
      document.hidden = true;
      document.visibilityState = "hidden";
      for (const fn of docListeners.visibilitychange ?? []) fn();
    },
    triggerVisibilityVisible() {
      document.hidden = false;
      document.visibilityState = "visible";
      for (const fn of docListeners.visibilitychange ?? []) fn();
    },
    triggerBlur() {
      for (const fn of winListeners.blur ?? []) fn();
    },
    approvalLink: ctx.approvalLink as (h: string, s: string) => string,
    claimOffer: ctx.claimOffer as (h: string, s: string, href: string) => Record<string, unknown> | null,
  };
}

describe("/open page script", () => {
  it("uses no unsafe DOM sinks, no network/storage APIs, supports light/dark shared tokens, omits em-dashes, and matches HTML IDs", () => {
    for (const sink of [
      "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(",
      "fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon",
      "localStorage", "sessionStorage", "indexedDB", "document.cookie",
    ]) {
      expect(SCRIPT).not.toContain(sink);
    }
    expect(OPEN_PAGE_HTML).toContain("color-scheme: light dark;");
    expect(OPEN_PAGE_HTML).toContain("prefers-color-scheme: light");
    expect(OPEN_PAGE_HTML).toContain('data-theme="dark"');
    expect(OPEN_PAGE_HTML).not.toContain("transition: all");
    expect(OPEN_PAGE_HTML).not.toMatch(/transition\s*:[^;{}]*\bcolor\b/);
    expect(OPEN_PAGE_HTML).not.toContain("—");
    expect(OPEN_PAGE_HTML).not.toContain("Android 手机");
    expect(OPEN_PAGE_HTML).not.toContain("Android phone");
    expect(OPEN_PAGE_HTML).not.toContain("provider url-handler");
    expect(OPEN_PAGE_HTML).not.toContain("device-slot://approve");
    expect(OPEN_PAGE_HTML.toLowerCase()).not.toContain("http-equiv=\"refresh\"");
    expect(OPEN_PAGE_HTML).toContain('<button type="button" id="open" class="btn">');
    expect(OPEN_PAGE_HTML).not.toContain('<a id="open"');
    expect(OPEN_PAGE_HTML).not.toContain("href=");
    expect(SCRIPT).not.toContain("openEl.href");

    // Every byId("...") call in the script must reference an id present in the HTML markup.
    const htmlIds = new Set([...OPEN_PAGE_HTML.matchAll(/\bid="([^"]+)"/g)].map((m) => m[1]!));
    const scriptIds = [...SCRIPT.matchAll(/\bbyId\("([^"]+)"\)/g)].map((m) => m[1]!);
    expect(scriptIds.length).toBeGreaterThan(0);
    for (const id of scriptIds) {
      expect(htmlIds.has(id), `HTML missing id="${id}"`).toBe(true);
    }

    // Fallback copy preserves setup, TTY accept, and direct_url guidance.
    expect(OPEN_PAGE_HTML).toContain("device-slot lend setup");
    expect(OPEN_PAGE_HTML).toContain("device-slot lend accept");
    expect(OPEN_PAGE_HTML).toContain("direct_url");
  });

  it("refuses retired v1 approve fragments without opening anything", () => {
    const v1Hash = "#v=1&host=mac-01&req=apr-0123456789ab&code=ABCD-EFGH-JKMN-PQRS";
    const { approvalLink } = load("", "");
    expect(approvalLink(v1Hash, "")).toBe("");
    const page = load(v1Hash, "");
    expect(page.navigations).toEqual([]);
    expect(page.elements.open!.href).toBe("");
    expect(page.elements.open!.getAttribute("href")).toBeNull();
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.ready!.hidden).toBe(true);
    expect(page.elements.invalid!.hidden).toBe(false);
    expect(page.replaced).toEqual(["/slot/open"]);
    // Clicking the hidden button in invalid state never navigates.
    page.elements.open!.click();
    expect(page.navigations).toEqual([]);
  });

  it("maps valid v2 lend fragments to device-slot://lend passively without exposing href in the DOM and refuses invalid ones", () => {
    expect(V2_VECTORS.length).toBeGreaterThanOrEqual(30);
    const { approvalLink } = load("", "");
    for (const v of V2_VECTORS) expect(approvalLink(v.hash, v.search), v.name).toBe(v.link);

    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, ok.search);
    expect(page.navigations).toEqual([]);
    expect(page.location.href).toBe(`https://broker.test/slot/open${ok.search}${ok.hash}`);
    expect(page.elements.open!.href).toBe("");
    expect(page.elements.open!.getAttribute("href")).toBeNull();
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements.ready!.hidden).toBe(false);
    expect(page.elements.invalid!.hidden).toBe(true);
    expect(page.replaced).toEqual(["/slot/open"]);

    for (const bad of V2_VECTORS.filter((x) => x.link === "")) {
      const bp = load(bad.hash, bad.search);
      expect(bp.navigations, bad.name).toEqual([]);
      expect(bp.location.href, bad.name).toBe(`https://broker.test/slot/open${bad.search}${bad.hash}`);
      expect(bp.elements.open!.href, bad.name).toBe("");
      expect(bp.elements.open!.disabled, bad.name).toBe(true);
      expect(bp.elements.ready!.hidden, bad.name).toBe(true);
      expect(bp.elements.invalid!.hidden, bad.name).toBe(false);
      expect(bp.replaced, bad.name).toEqual(["/slot/open"]);
    }

    // S1-2: DOM entry point refuses >512-byte web URLs, percent-encoded paths,
    // and bare '?' query delimiters (where location.search === ""), while still
    // accepting an independent open_origin within 512 bytes (passively until click).
    const indep = load(ok.hash, "", { pathname: "/open", href: `https://open.pages.example/open${ok.hash}` });
    expect(indep.navigations).toEqual([]);
    expect(indep.elements.open!.href).toBe("");
    expect(indep.elements.ready!.hidden).toBe(false);
    indep.elements.open!.click();
    expect(indep.navigations).toEqual([ok.link]);

    const loopbackHTTP = load(ok.hash, "", { pathname: "/slot/open", href: `http://127.0.0.1:9000/slot/open${ok.hash}` });
    expect(loopbackHTTP.navigations).toEqual([]);
    expect(loopbackHTTP.elements.open!.href).toBe("");
    expect(loopbackHTTP.elements.ready!.hidden).toBe(false);
    loopbackHTTP.elements.open!.click();
    expect(loopbackHTTP.navigations).toEqual([ok.link]);

    const longPath = "/" + "a".repeat(320) + "/open";
    for (const tc of [
      { name: "over 512-byte web URL", pathname: longPath, href: `https://broker.test${longPath}${ok.hash}` },
      { name: "percent-encoded path", pathname: "/slot/%6fpen", href: `https://broker.test/slot/%6fpen${ok.hash}` },
      { name: "bare query delimiter", pathname: "/slot/open", href: `https://open.pages.example/slot/open?${ok.hash}` },
      { name: "userinfo in page URL", pathname: "/slot/open", href: `https://u:p@broker.test/slot/open${ok.hash}` },
      { name: "cleartext non-loopback http page", pathname: "/slot/open", href: `http://independent.example/slot/open${ok.hash}` },
    ]) {
      const p = load(ok.hash, "", { pathname: tc.pathname, href: tc.href });
      expect(p.navigations, tc.name).toEqual([]);
      expect(p.location.href, tc.name).toBe(tc.href);
      expect(p.elements.open!.href, tc.name).toBe("");
      expect(p.elements.open!.disabled, tc.name).toBe(true);
      expect(p.elements.ready!.hidden, tc.name).toBe(true);
      expect(p.elements.invalid!.hidden, tc.name).toBe(false);
    }
  });

  it("stays passive across load, blur, visibilitychange, and language switch until the explicit owner button is clicked", async () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, "");

    // Immediate fragment stripping with zero navigations and zero timers.
    expect(page.replaced).toEqual(["/slot/open"]);
    expect(page.navigations).toEqual([]);
    expect(page.timers.size).toBe(0);
    expect(page.elements.ready!.hidden).toBe(false);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.open!.disabled).toBe(false);

    // Both roles are clearly explained above the fold and the CTA explicitly names the device owner.
    expect(page.elements["role-owner-title"]!.textContent).toBe("设备持有人");
    expect(page.elements["role-caller-title"]!.textContent).toBe("发起借用的一方");
    expect(page.elements["role-caller-desc"]!.textContent).toContain("无需点击下方按钮");
    expect(page.elements["open-label"]!.textContent).toContain("我是设备持有人");

    // Firing load, blur, visibilitychange (hidden + visible), and language switches causes ZERO navigations.
    page.triggerLoad();
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.triggerVisibilityVisible();
    page.elements["lang-en"]!.click();
    expect(page.elements["role-owner-title"]!.textContent).toBe("Device owner");
    expect(page.elements["role-caller-title"]!.textContent).toBe("Caller");
    expect(page.elements["role-caller-desc"]!.textContent).toContain("do not click below");
    expect(page.elements["open-label"]!.textContent).toContain("I am the device owner");
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.elements["lang-zh"]!.click();

    expect(page.navigations).toEqual([]);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements["status-text"]!.textContent).toBe("device-slot 设备借用邀请");

    // Clicking copy-cmd copies ONLY the non-secret CLI fallback command and updates only after resolve.
    page.elements["copy-cmd"]!.click();
    expect(page.copiedTexts).toEqual(["device-slot lend accept"]);
    await Promise.resolve();
    expect(page.elements["copy-cmd"]!.textContent).toBe("已复制");
    expect(page.navigations).toEqual([]);
    page.flushTimers();
    expect(page.elements["copy-cmd"]!.textContent).toBe("复制命令");

    // Rejected or unavailable clipboard must NOT report Copied and must NOT leak an unhandled rejection.
    const rejPage = load(ok.hash, "", { clipboardMode: "reject" });
    rejPage.elements["copy-cmd"]!.click();
    await Promise.resolve();
    await Promise.resolve();
    expect(rejPage.elements["copy-cmd"]!.textContent).toBe("复制命令");

    const noClipPage = load(ok.hash, "", { clipboardMode: "unavailable" });
    noClipPage.elements["copy-cmd"]!.click();
    expect(noClipPage.elements["copy-cmd"]!.textContent).toBe("复制命令");

    // Clicking the explicit owner button triggers EXACTLY ONE device-slot:// navigation.
    const clickRes = page.elements.open!.click();
    expect(clickRes.prevented).toBe(true);
    expect(page.navigations).toEqual([ok.link]);
    expect(page.navigations).toHaveLength(1);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(false);
  });

  it("defaults to Simplified Chinese and toggles live between zh and en in ready, launching, and invalid states", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;

    // Defaults to zh-CN even when browser navigator reports en-US, starting passively in ready state.
    const page = load(ok.hash, "", { languages: ["en-US"], language: "en-US" });
    expect(page.navigations).toEqual([]);
    expect(page.document.documentElement.lang).toBe("zh-CN");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("true");
    expect(page.elements["lang-en"]!.getAttribute("aria-pressed")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("device-slot 设备借用邀请");
    expect(page.elements["open-label"]!.textContent).toBe("我是设备持有人，打开 device-slot 授权");
    expect(page.elements["hint-p2-post"]!.textContent).toContain("direct_url");

    // Live toggle to EN in ready state updates all copy with zero navigations.
    page.elements["lang-en"]!.click();
    expect(page.document.documentElement.lang).toBe("en");
    expect(page.elements["lang-en"]!.getAttribute("aria-pressed")).toBe("true");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("device-slot device-lend invitation");
    expect(page.elements["open-label"]!.textContent).toBe("I am the device owner, open device-slot to approve");
    expect(page.elements["hint-p2-post"]!.textContent).toContain("direct_url");
    expect(page.navigations).toEqual([]);

    // Toggle back to zh cleanly, then click owner button to enter launching state.
    page.elements["lang-zh"]!.click();
    expect(page.document.documentElement.lang).toBe("zh-CN");
    expect(page.navigations).toEqual([]);

    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link]);
    expect(page.elements["status-text"]!.textContent).toBe("正在唤起本机 device-slot…");
    expect(page.elements["open-label"]!.textContent).toContain("正在请求打开 device-slot");

    // Live toggle to EN preserves launching lock, progress bar & spinner without extra navigation.
    page.elements["lang-en"]!.click();
    expect(page.document.documentElement.lang).toBe("en");
    expect(page.elements["status-text"]!.textContent).toBe("Launching local device-slot…");
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["progress-track"]!.hidden).toBe(false);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");
    expect(page.navigations).toHaveLength(1);

    // Live toggle back to ZH in launching state preserves zh launching copy, lock, and 1 navigation.
    page.elements["lang-zh"]!.click();
    expect(page.document.documentElement.lang).toBe("zh-CN");
    expect(page.elements["status-text"]!.textContent).toBe("正在唤起本机 device-slot…");
    expect(page.elements["open-label"]!.textContent).toContain("正在请求打开 device-slot");
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["progress-track"]!.hidden).toBe(false);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");
    expect(page.navigations).toHaveLength(1);

    // Invalid link also defaults to Chinese and toggles to English with zero navigations.
    const invPage = load("", "", { languages: ["en-US"], language: "en-US" });
    expect(invPage.navigations).toEqual([]);
    expect(invPage.document.documentElement.lang).toBe("zh-CN");
    expect(invPage.elements["invalid-heading"]!.textContent).toBe("链接无效");
    expect(invPage.elements["invalid-text"]!.textContent).toContain("链接不完整或格式无效");
    invPage.elements["lang-en"]!.click();
    expect(invPage.document.documentElement.lang).toBe("en");
    expect(invPage.elements["invalid-heading"]!.textContent).toBe("Invalid link");
    expect(invPage.elements["invalid-text"]!.textContent).toContain("incomplete or malformed");
  });

  it("locks the launch control across the full cooldown (including after handoff), ignores stale blur after timeout, and states launch was requested rather than granted", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, "");

    // Passive before explicit owner click.
    expect(page.navigations).toEqual([]);
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["status-row"]!.getAttribute("aria-busy")).toBe("false");
    expect(page.elements.open!.disabled).toBe(false);

    // Explicit click starts locked launching state with progress bar, spinner, and aria-busy.
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link]);
    expect(page.elements["progress-track"]!.hidden).toBe(false);
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["status-row"]!.getAttribute("aria-busy")).toBe("true");
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");

    // Rapid duplicate clicks during cooldown are blocked and trigger zero extra navigations.
    const c1 = page.elements.open!.click();
    const c2 = page.elements.open!.click();
    expect(c1.prevented).toBe(true);
    expect(c2.prevented).toBe(true);
    expect(page.navigations).toEqual([ok.link]);

    // After cooldown expires with no handoff, retry control unlocks to ready state.
    page.flushTimers();
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["status-row"]!.getAttribute("aria-busy")).toBe("false");
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("device-slot 设备借用邀请");

    // S2 regression: late blur or visibilitychange after a no-handoff timeout must NOT flip ready -> opened.
    page.triggerBlur();
    page.triggerVisibilityHidden();
    expect(page.elements["status-text"]!.textContent).toBe("device-slot 设备借用邀请");
    expect(page.elements["open-label"]!.textContent).toBe("我是设备持有人，打开 device-slot 授权");
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.navigations).toEqual([ok.link]);

    // Manual retry triggers exactly one launch and re-locks during cooldown.
    page.elements.open!.click();
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(false);
    expect(page.elements["progress-track"]!.hidden).toBe(false);

    // S1 regression (visibilitychange path): handoff copy states only that launch was requested
    // and that this page itself never grants access (never stale after local approval),
    // while keeping cooldown lock active until timer expires.
    page.triggerVisibilityHidden();
    expect(page.timers.size).toBe(1);
    expect(page.elements["progress-track"]!.hidden).toBe(true);
    expect(page.elements.spinner!.hidden).toBe(true);
    expect(page.elements["status-text"]!.textContent).toBe("已请求打开本机 device-slot");
    expect(page.elements["lead-text"]!.textContent).toContain("已发送唤起请求");
    expect(page.elements["lead-text"]!.textContent).not.toContain("已在本地页面打开");
    expect(page.elements["lead-text"]!.textContent).not.toContain("授予");
    expect(page.elements["open-label"]!.textContent).toBe("我是设备持有人，重新打开 device-slot");
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("true");

    // Click BEFORE timer expiry is still blocked.
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);

    // After timer expiry, retry button unlocks while launch-requested copy stays intact.
    page.flushTimers();
    expect(page.elements.open!.disabled).toBe(false);
    expect(page.elements.open!.getAttribute("aria-disabled")).toBe("false");
    expect(page.elements["status-text"]!.textContent).toBe("已请求打开本机 device-slot");

    // Toggling to EN in handoff state updates truthful launch-requested copy cleanly.
    page.elements["lang-en"]!.click();
    expect(page.elements["status-text"]!.textContent).toBe("Launch request sent to this Mac");
    expect(page.elements["lead-text"]!.textContent).toContain("Launch request sent");
    expect(page.elements["lead-text"]!.textContent).not.toContain("granted");
    expect(page.elements["open-label"]!.textContent).toBe("I am the device owner, open device-slot again");

    // Click AFTER timer expiry triggers one fresh launch and re-locks.
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link, ok.link]);
    expect(page.elements.open!.disabled).toBe(true);

    // S1 regression (blur path): blur keeps retry disabled until cooldown expires, then allows retry.
    const blurPage = load(ok.hash, "");
    expect(blurPage.navigations).toEqual([]);
    blurPage.elements.open!.click();
    expect(blurPage.navigations).toEqual([ok.link]);
    expect(blurPage.elements.spinner!.hidden).toBe(false);
    blurPage.triggerBlur();
    expect(blurPage.elements.spinner!.hidden).toBe(true);
    expect(blurPage.elements["progress-track"]!.hidden).toBe(true);
    expect(blurPage.elements["status-text"]!.textContent).toBe("已请求打开本机 device-slot");
    expect(blurPage.elements.open!.disabled).toBe(true);
    blurPage.elements.open!.click();
    expect(blurPage.navigations).toEqual([ok.link]);
    blurPage.flushTimers();
    expect(blurPage.elements.open!.disabled).toBe(false);
    blurPage.elements.open!.click();
    expect(blurPage.navigations).toEqual([ok.link, ok.link]);
  });

  it("maps v1 claim fragments served at their own broker to device-slot://claim and refuses everything else (shared vectors)", () => {
    expect(CLAIM_VECTORS.length).toBeGreaterThanOrEqual(40);
    const { claimOffer, approvalLink } = load("", "");
    for (const v of CLAIM_VECTORS) {
      // A claim fragment is never a lend link, whatever it holds.
      expect(approvalLink(v.hash, v.search), v.name).toBe("");
      const got = claimOffer(v.hash, v.search, v.href);
      if (v.link === "") {
        expect(got, v.name).toBeNull();
        continue;
      }
      expect(got, v.name).toEqual({
        link: v.link, rights: v.rights, platform: v.platform, kind: v.kind, screen: v.screen, ttl: v.ttl, expiry: v.expiry,
      });
    }
    // And a lend fragment is never a claim offer.
    for (const v of V2_VECTORS) {
      expect(claimOffer(v.hash, v.search, `https://relay.example.com/slot/open${v.hash}`), v.name).toBeNull();
    }
  });

  it("renders the claim card passively with the frozen offer, scrubs the hash, and dispatches device-slot://claim only from the button", async () => {
    const ok = CLAIM_VECTORS.find((x) => x.name === "canonical android physical interact")!;
    const page = load(ok.hash, "", { pathname: "/slot/open", href: ok.href });
    expect(page.replaced).toEqual(["/slot/open"]);
    expect(page.navigations).toEqual([]);
    expect(page.timers.size).toBe(0);
    expect(page.elements.claim!.hidden).toBe(false);
    expect(page.elements.ready!.hidden).toBe(true);
    expect(page.elements.invalid!.hidden).toBe(true);
    expect(page.elements["claim-status-text"]!.textContent).toBe("远程设备已为你准备好");
    expect(page.elements["claim-lead"]!.textContent).toContain("本机不会借出任何设备");
    expect(page.elements["claim-device"]!.textContent).toBe("Android · 真机");
    expect(page.elements["claim-rights"]!.textContent).toBe("查看并操作屏幕");
    expect(page.elements["claim-ttl"]!.textContent).toBe("30 分钟");
    expect(page.elements["claim-expiry"]!.textContent).toMatch(/^约 \d+ 分钟后过期$/);
    expect(page.elements["claim-cta"]!.hidden).toBe(false);
    expect(page.elements["claim-open"]!.disabled).toBe(false);

    page.triggerLoad();
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.triggerVisibilityVisible();
    page.elements["lang-en"]!.click();
    expect(page.elements["claim-status-text"]!.textContent).toBe("A remote device is ready for you");
    expect(page.elements["claim-lead"]!.textContent).toContain("Nothing on this Mac is lent");
    expect(page.elements["claim-device"]!.textContent).toBe("Android · physical device");
    expect(page.elements["claim-rights"]!.textContent).toBe("View and control the screen");
    expect(page.navigations).toEqual([]);

    // The copy button copies only the CLI command, never the link.
    page.elements["claim-copy-cmd"]!.click();
    expect(page.copiedTexts).toEqual(["device-slot borrow claim"]);
    await Promise.resolve();
    expect(page.elements["claim-copy-cmd"]!.textContent).toBe("Copied");
    page.flushTimers();

    const res = page.elements["claim-open"]!.click();
    expect(res.prevented).toBe(true);
    expect(page.navigations).toEqual([ok.link]);
    expect(page.elements["claim-open"]!.disabled).toBe(true);
    expect(page.elements["claim-spinner"]!.hidden).toBe(false);
    expect(page.elements["claim-status-text"]!.textContent).toBe("Launching local device-slot…");
    page.elements["claim-open"]!.click();
    expect(page.navigations).toHaveLength(1);
    page.triggerBlur();
    expect(page.elements["claim-status-text"]!.textContent).toBe("Launch request sent to this Mac");
    expect(page.elements["claim-open"]!.disabled).toBe(true);
    page.flushTimers();
    expect(page.elements["claim-open"]!.disabled).toBe(false);
    expect(page.elements["claim-open-label"]!.textContent).toBe("Open the remote device screen again");
    page.elements["claim-open"]!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);
  });

  it("shows only the CLI command for a no-screen (info) claim offer, with no launch control", () => {
    const info = CLAIM_VECTORS.find((x) => x.name === "info no screen")!;
    const page = load(info.hash, "", { href: info.href });
    expect(page.elements.claim!.hidden).toBe(false);
    expect(page.elements["claim-cta"]!.hidden).toBe(true);
    expect(page.elements["claim-open"]!.disabled).toBe(true);
    expect(page.elements["claim-rights"]!.textContent).toBe("仅设备信息（无屏幕）");
    expect(page.elements["claim-lead"]!.textContent).toContain("没有可打开的屏幕");
    page.elements["claim-open"]!.click();
    page.elements.open!.click();
    expect(page.navigations).toEqual([]);
    page.elements["claim-copy-cmd"]!.click();
    expect(page.copiedTexts).toEqual(["device-slot borrow claim"]);
  });

  it("refuses a claim fragment served from a page other than its broker, and reports an expired claim without a launch control", () => {
    const ok = CLAIM_VECTORS.find((x) => x.name === "canonical android physical interact")!;
    for (const href of [
      `https://open.pages.example/slot/open${ok.hash}`,
      `https://relay.example.com/other/open${ok.hash}`,
      `http://relay.example.com/slot/open${ok.hash}`,
    ]) {
      const p = load(ok.hash, "", { href });
      expect(p.elements.claim!.hidden, href).toBe(true);
      expect(p.elements.invalid!.hidden, href).toBe(false);
      expect(p.replaced, href).toEqual(["/slot/open"]);
      p.elements["claim-open"]!.click();
      expect(p.navigations, href).toEqual([]);
    }

    const pastHash = ok.hash.replace("x=4102444800", "x=1000000000");
    const expired = load(pastHash, "", { href: `https://relay.example.com/slot/open${pastHash}` });
    expect(expired.elements.claim!.hidden).toBe(true);
    expect(expired.elements.invalid!.hidden).toBe(false);
    expect(expired.elements["invalid-heading"]!.textContent).toBe("链接已过期");
    expect(expired.elements["invalid-text"]!.textContent).toContain("设备提供方");
    expired.elements["claim-open"]!.click();
    expect(expired.navigations).toEqual([]);
    expect(expired.replaced).toEqual(["/slot/open"]);
  });
});
