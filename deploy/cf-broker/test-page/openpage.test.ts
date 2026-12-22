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
  open: boolean;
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
    open: false,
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

type Page = ReturnType<typeof load>;
const kind = (p: Page) => p.elements.card!.getAttribute("data-kind");
const step = (p: Page) => p.elements.card!.getAttribute("data-step");
const text = (p: Page, id: string) => p.elements[id]!.textContent;
const ZH = { languages: ["zh-CN", "en"] };

describe("/open page script", () => {
  it("uses no unsafe DOM sinks, no network/storage APIs, follows the OS into dark, omits em-dashes, and matches HTML IDs", () => {
    for (const sink of [
      "innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(",
      "fetch(", "XMLHttpRequest", "WebSocket", "EventSource", "sendBeacon",
      "localStorage", "sessionStorage", "indexedDB", "document.cookie",
    ]) {
      expect(SCRIPT).not.toContain(sink);
    }
    expect(OPEN_PAGE_HTML).toContain("color-scheme: light dark;");
    expect(OPEN_PAGE_HTML).toContain("prefers-color-scheme: dark");
    expect(OPEN_PAGE_HTML).not.toMatch(/<html[^>]*data-theme/);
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

    // The terminal fallback stays on the page.
    expect(OPEN_PAGE_HTML).toContain("device-slot lend setup");
    expect(OPEN_PAGE_HTML).toContain("device-slot lend accept");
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
    expect(kind(page)).toBe("invalid");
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
    expect(kind(page)).toBe("lend");
    expect(page.replaced).toEqual(["/slot/open"]);

    for (const bad of V2_VECTORS.filter((x) => x.link === "")) {
      const bp = load(bad.hash, bad.search);
      expect(bp.navigations, bad.name).toEqual([]);
      expect(bp.location.href, bad.name).toBe(`https://broker.test/slot/open${bad.search}${bad.hash}`);
      expect(bp.elements.open!.href, bad.name).toBe("");
      expect(bp.elements.open!.disabled, bad.name).toBe(true);
      expect(kind(bp), bad.name).toBe("invalid");
      expect(bp.elements.launch!.hidden, bad.name).toBe(true);
      expect(bp.replaced, bad.name).toEqual(["/slot/open"]);
    }

    // S1-2: DOM entry point refuses >512-byte web URLs, percent-encoded paths,
    // and bare '?' query delimiters (where location.search === ""), while still
    // accepting an independent open_origin within 512 bytes (passively until click).
    const indep = load(ok.hash, "", { pathname: "/open", href: `https://open.pages.example/open${ok.hash}` });
    expect(indep.navigations).toEqual([]);
    expect(indep.elements.open!.href).toBe("");
    expect(kind(indep)).toBe("lend");
    indep.elements.open!.click();
    expect(indep.navigations).toEqual([ok.link]);

    const loopbackHTTP = load(ok.hash, "", { pathname: "/slot/open", href: `http://127.0.0.1:9000/slot/open${ok.hash}` });
    expect(loopbackHTTP.navigations).toEqual([]);
    expect(loopbackHTTP.elements.open!.href).toBe("");
    expect(kind(loopbackHTTP)).toBe("lend");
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
      expect(kind(p), tc.name).toBe("invalid");
    }
  });

  it("stays passive across load, blur, visibilitychange, and language switch until the owner's button is clicked", async () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, "", ZH);
    const passive = () => {
      expect(page.navigations).toEqual([]);
      expect(step(page)).toBe("ready");
      expect(page.elements.open!.disabled).toBe(false);
    };
    expect(page.replaced).toEqual(["/slot/open"]);
    expect(page.timers.size).toBe(0);
    passive();
    expect(text(page, "lead")).toContain("现在还没有共享任何东西");
    // Whoever made the link is told not to use the button.
    expect(text(page, "note")).toContain("是你发起的借用？不用点按钮");

    page.triggerLoad();
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.triggerVisibilityVisible();
    page.elements["lang-en"]!.click();
    expect(text(page, "note")).toContain("Leave the button");
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.elements["lang-zh"]!.click();
    passive();

    // Copying takes only the command shown beside it, never the link, and says so only once it worked.
    page.elements["copy-cli"]!.click();
    expect(page.copiedTexts).toEqual(["device-slot lend accept"]);
    await Promise.resolve();
    expect(text(page, "copy-cli")).toBe("已复制");
    expect(text(page, "copy-setup")).toBe("复制");
    page.elements["copy-setup"]!.click();
    await Promise.resolve();
    expect(page.copiedTexts).toEqual(["device-slot lend accept", "device-slot lend setup"]);
    expect([text(page, "copy-cli"), text(page, "copy-setup")]).toEqual(["复制", "已复制"]);
    page.flushTimers();
    expect(text(page, "copy-setup")).toBe("复制");
    passive();

    // A rejected or missing clipboard must not report success nor leak a rejection.
    for (const clipboardMode of ["reject", "unavailable"] as const) {
      const p = load(ok.hash, "", { ...ZH, clipboardMode });
      p.elements["copy-cli"]!.click();
      await Promise.resolve();
      await Promise.resolve();
      expect(text(p, "copy-cli"), clipboardMode).toBe("复制");
    }

    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link]);
  });

  it("speaks the browser's language and switches live without launching or unlocking anything", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    for (const [languages, want] of [
      [["en-US", "zh-CN"], "en"],
      [["zh-TW"], "zh-CN"],
      [["fr-FR", "zh-Hans"], "zh-CN"],
      [["fr-FR"], "en"],
      [[], "en"],
    ] as Array<[string[], string]>) {
      expect(load(ok.hash, "", { languages }).document.documentElement.lang, languages.join()).toBe(want);
    }

    const page = load(ok.hash, "", ZH);
    expect(text(page, "heading")).toBe("有人想借用你的设备");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("true");
    page.elements["lang-en"]!.click();
    expect(page.document.documentElement.lang).toBe("en");
    expect(page.elements["lang-en"]!.getAttribute("aria-pressed")).toBe("true");
    expect(page.elements["lang-zh"]!.getAttribute("aria-pressed")).toBe("false");
    expect(text(page, "heading")).toBe("Someone wants to borrow your device");

    page.elements.open!.click();
    expect(text(page, "open")).toBe("Opening");
    page.elements["lang-zh"]!.click();
    expect(text(page, "open")).toBe("正在打开");
    expect(text(page, "status")).toBe("正在请这台 Mac 打开 device-slot");
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.navigations).toEqual([ok.link]);

    const invalid = load("", "", ZH);
    expect(text(invalid, "heading")).toBe("链接无效");
    invalid.elements["lang-en"]!.click();
    expect(text(invalid, "heading")).toBe("This link does not work");
    expect(invalid.navigations).toEqual([]);
  });

  it("locks the button for the whole cooldown, ignores a late blur, and says a launch was requested, never granted", () => {
    const ok = V2_VECTORS.find((x) => x.name === "canonical https broker")!;
    const page = load(ok.hash, "", ZH);
    page.elements.open!.click();
    expect(step(page)).toBe("launching");
    expect(page.elements.open!.disabled).toBe(true);
    page.elements.open!.click();
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link]);

    // Nothing answered: the button returns and the steps to check open up.
    expect(page.elements.help!.open).toBe(false);
    page.flushTimers();
    expect(step(page)).toBe("unanswered");
    expect(page.elements.help!.open).toBe(true);
    expect(page.elements.open!.disabled).toBe(false);
    expect(text(page, "status")).toContain("没看到 device-slot？");

    // S2 regression: leaving the page after the timeout is not a hand-off.
    page.triggerBlur();
    page.triggerVisibilityHidden();
    expect(step(page)).toBe("unanswered");
    page.triggerVisibilityVisible();

    // S1 regression: both ways of losing the page keep the lock until the timer, then allow one more launch.
    let launches = 1;
    for (const leave of [() => page.triggerVisibilityHidden(), () => page.triggerBlur()]) {
      page.elements.open!.click();
      expect(page.navigations).toHaveLength(++launches);
      leave();
      expect(step(page)).toBe("opened");
      expect(text(page, "status")).toContain("已请求打开");
      expect(text(page, "status")).not.toMatch(/已打开|已授权|授予/);
      expect(page.elements.open!.disabled).toBe(true);
      page.elements.open!.click();
      expect(page.navigations).toHaveLength(launches);
      page.flushTimers();
      expect(step(page)).toBe("opened");
      expect(page.elements.open!.disabled).toBe(false);
      expect(text(page, "open")).toBe("再次打开");
      page.triggerVisibilityVisible();
    }
    page.elements["lang-en"]!.click();
    expect(text(page, "status")).toContain("Request sent");
    expect(text(page, "status")).not.toMatch(/granted|approved/);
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

  it("shows the frozen claim offer, scrubs the hash, and opens device-slot://claim only from the button", async () => {
    const ok = CLAIM_VECTORS.find((x) => x.name === "canonical android physical interact")!;
    const page = load(ok.hash, "", { ...ZH, pathname: "/slot/open", href: ok.href });
    expect(page.replaced).toEqual(["/slot/open"]);
    expect(page.navigations).toEqual([]);
    expect(page.timers.size).toBe(0);
    expect(kind(page)).toBe("claim");
    expect(page.elements.facts!.hidden).toBe(false);
    expect(text(page, "heading")).toBe("有一台远程设备可以用");
    expect(text(page, "lead")).toContain("你自己的设备不会被借出");
    expect(text(page, "note")).toContain("只能用一次");
    expect(text(page, "device")).toBe("Android，真机");
    expect(text(page, "rights")).toBe("查看并操作屏幕");
    expect(text(page, "ttl")).toBe("30 分钟");
    expect(text(page, "expiry")).toMatch(/^还剩约 \d+ 分钟$/);
    expect(page.elements.open!.disabled).toBe(false);

    // The relay address must come from the team, so the page never offers one to copy.
    expect(text(page, "setup-cmd")).toBe("device-slot lend setup --broker <team-broker-url>");
    expect(page.elements["copy-setup"]!.hidden).toBe(true);

    page.triggerLoad();
    page.triggerBlur();
    page.triggerVisibilityHidden();
    page.triggerVisibilityVisible();
    page.elements["lang-en"]!.click();
    expect(text(page, "heading")).toBe("A remote device is ready for you");
    expect(text(page, "lead")).toContain("None of your own devices are lent");
    expect(text(page, "device")).toBe("Android, physical");
    expect(text(page, "rights")).toBe("See and use the screen");
    expect(page.navigations).toEqual([]);

    page.elements["copy-cli"]!.click();
    expect(page.copiedTexts).toEqual(["device-slot borrow claim"]);
    await Promise.resolve();
    expect(text(page, "copy-cli")).toBe("Copied");
    page.flushTimers();

    page.elements.open!.click();
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link]);
    page.triggerBlur();
    page.flushTimers();
    page.elements.open!.click();
    expect(page.navigations).toEqual([ok.link, ok.link]);
  });

  it("shows only the CLI command for a no-screen (info) claim offer, with no launch control", () => {
    const info = CLAIM_VECTORS.find((x) => x.name === "info no screen")!;
    const page = load(info.hash, "", { ...ZH, href: info.href });
    expect(kind(page)).toBe("claim");
    expect(page.elements.launch!.hidden).toBe(true);
    expect(page.elements.open!.disabled).toBe(true);
    expect(page.elements.help!.open).toBe(true);
    expect(text(page, "rights")).toBe("只能查看设备信息");
    expect(text(page, "lead")).toContain("没有屏幕");
    expect(text(page, "cli-text")).toContain("只能用一次");
    page.elements.open!.click();
    expect(page.navigations).toEqual([]);
    page.elements["copy-cli"]!.click();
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
      expect(kind(p), href).toBe("invalid");
      expect(p.replaced, href).toEqual(["/slot/open"]);
      p.elements.open!.click();
      expect(p.navigations, href).toEqual([]);
    }

    const pastHash = ok.hash.replace("x=4102444800", "x=1000000000");
    const expired = load(pastHash, "", { ...ZH, href: `https://relay.example.com/slot/open${pastHash}` });
    expect(kind(expired)).toBe("expired");
    expect(expired.elements.launch!.hidden).toBe(true);
    expect(text(expired, "heading")).toBe("链接已过期");
    expect(text(expired, "lead")).toContain("提供设备的人");
    expired.elements.open!.click();
    expect(expired.navigations).toEqual([]);
    expect(expired.replaced).toEqual(["/slot/open"]);
  });
});
