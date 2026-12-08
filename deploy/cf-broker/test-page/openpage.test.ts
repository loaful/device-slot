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
}

/** Runs the page's script as a browser would load it at `hash` + `search`. */
function load(hash: string, search: string, opts?: { pathname?: string; href?: string }) {
  const elements: Record<string, FakeElement> = {
    ready: { hidden: true, href: "" },
    open: { hidden: false, href: "#" },
    invalid: { hidden: true, href: "" },
  };
  const replaced: string[] = [];
  const pathname = opts?.pathname ?? "/slot/open";
  const href = opts?.href ?? `https://broker.test${pathname}${search}${hash}`;
  const location = { hash, search, pathname, href };
  const window = { location, history: { replaceState: (_s: unknown, _t: string, url: string) => replaced.push(url) } };
  const document = {
    getElementById: (id: string) => {
      const el = elements[id];
      if (!el) throw new Error(`no element ${id}`);
      return el;
    },
  };
  const ctx: Record<string, unknown> = { window, document };
  runInNewContext(SCRIPT, ctx);
  return { elements, location, replaced, approvalLink: ctx.approvalLink as (h: string, s: string) => string };
}

describe("/open page script", () => {
  it("opens exactly the link the provider builds, and refuses what the provider refuses", () => {
    expect(VECTORS.length).toBeGreaterThanOrEqual(20);
    const { approvalLink } = load("", "");
    for (const v of VECTORS) expect(approvalLink(v.hash, v.search), v.name).toBe(v.link);
  });

  it("opens a valid link at once, offers it on the button, and drops the fragment from history", () => {
    const v = VECTORS.find((x) => x.name === "canonical")!;
    const page = load(v.hash, v.search);
    expect(page.location.href).toBe(v.link);
    expect(page.elements.open!.href).toBe(v.link);
    expect(page.elements.ready!.hidden).toBe(false);
    expect(page.elements.invalid!.hidden).toBe(true);
    expect(page.replaced).toEqual(["/slot/open"]);
  });

  it("opens nothing for a refused fragment", () => {
    for (const v of VECTORS.filter((x) => x.link === "")) {
      const page = load(v.hash, v.search);
      expect(page.location.href, v.name).toBe(`https://broker.test/slot/open${v.search}${v.hash}`);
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
});
