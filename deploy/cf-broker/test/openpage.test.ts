import { SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import type { Env } from "../src/config";
import worker from "../src/index";
import { OPEN_PAGE_HEADERS, OPEN_PAGE_HTML, OPEN_PAGE_QUERY_ERROR } from "../src/openpage";
import { BASE } from "./helpers";

async function sha256B64(text: string): Promise<string> {
  const d = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text)));
  return btoa(String.fromCharCode(...d));
}

/** An env whose Durable Object namespaces throw on any use. */
function envWithoutDurableObjects(): Env {
  const trap = (name: string) =>
    new Proxy({}, {
      get(_t, prop) {
        throw new Error(`Durable Object namespace ${name}.${String(prop)} touched`);
      },
    });
  return { CONTROL: trap("CONTROL"), DATA: trap("DATA"), PATH_PREFIX: "/slot" } as unknown as Env;
}

describe("/open approval page", () => {
  it("serves the static page with the Go broker's headers and a hash-pinned CSP", async () => {
    const r = await SELF.fetch(`${BASE}/open`);
    expect(r.status).toBe(200);
    for (const [k, v] of Object.entries(OPEN_PAGE_HEADERS)) expect(r.headers.get(k), k).toBe(v);
    const body = await r.text();
    expect(body).toBe(OPEN_PAGE_HTML);

    const csp = r.headers.get("content-security-policy") ?? "";
    for (const tag of ["script", "style"]) {
      const m = [...body.matchAll(new RegExp(`<${tag}>([\\s\\S]*?)</${tag}>`, "g"))];
      expect(m.length, tag).toBe(1);
      expect(csp).toContain(`${tag}-src 'sha256-${await sha256B64(m[0]![1]!)}';`);
    }
    expect(csp).toMatch(/^default-src 'none'; /);

    const h = await SELF.fetch(`${BASE}/open`, { method: "HEAD" });
    expect(h.status).toBe(200);
    expect(h.headers.get("content-security-policy")).toBe(csp);
    expect(await h.text()).toBe("");
  });

  it("refuses any query with a fixed message that echoes nothing", async () => {
    for (const q of ["code=ABCD-EFGH-JKMN-PQRS", "x=%3Cscript%3Ealert(1)%3C/script%3E", "v=1&host=h&req=apr-0123456789ab", ""]) {
      const r = await SELF.fetch(`${BASE}/open?${q}`);
      expect(r.status, q).toBe(400);
      expect(r.headers.get("content-type")).toBe("application/json");
      expect(await r.text()).toBe(`{"code":"invalid_input","error":${JSON.stringify(OPEN_PAGE_QUERY_ERROR)},"ok":false}\n`);
    }
  });

  it("never echoes a query on another spelling of the path", async () => {
    for (const path of ["//open", "/./open", "/x/../open", "/open/"]) {
      const r = await SELF.fetch(`${BASE}${path}?code=FIXTURE`, { redirect: "manual" });
      expect([400, 404], path).toContain(r.status);
      expect(r.headers.get("location"), path).toBeNull();
      expect(await r.text(), path).not.toContain("FIXTURE");
    }
  });

  it("answers other methods and paths like Go", async () => {
    const p = await SELF.fetch(`${BASE}/open`, { method: "POST", body: "x" });
    expect(p.status).toBe(405);
    expect(await p.text()).toBe('{"error":"method not allowed","ok":false}\n');
    for (const path of ["/open/", "/open.html"]) {
      const r = await SELF.fetch(`${BASE}${path}`);
      expect(r.status, path).toBe(404);
      expect(await r.text()).toBe("404 page not found\n");
    }
    const outside = await SELF.fetch("http://broker.test/open");
    expect(outside.status).toBe(404);
    await outside.text();
  });

  it("never touches a Durable Object", async () => {
    const env = envWithoutDurableObjects();
    const ok = await worker.fetch(new Request(`${BASE}/open`), env);
    expect(ok.status).toBe(200);
    expect(await ok.text()).toBe(OPEN_PAGE_HTML);
    const q = await worker.fetch(new Request(`${BASE}/open?code=X`), env);
    expect(q.status).toBe(400);
    await q.text();
    const m = await worker.fetch(new Request(`${BASE}/open`, { method: "DELETE" }), env);
    expect(m.status).toBe(405);
    await m.text();
    // The trap is live: a control route does reach for the namespace.
    await expect(worker.fetch(new Request(`${BASE}/healthz`), env)).rejects.toThrow(/CONTROL/);
  });
});
