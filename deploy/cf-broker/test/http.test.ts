import { evictDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { goMapJSON, goString, isValidID } from "../src/http";
import { BASE, ledgerStub } from "./helpers";

describe("HTTP endpoints", () => {
  it("serves healthz and status with the Go broker's shapes", async () => {
    const h = await SELF.fetch(`${BASE}/healthz`);
    expect(h.status).toBe(200);
    expect(h.headers.get("content-type")).toBe("application/json");
    expect(h.headers.get("cache-control")).toBe("no-store");
    const text = await h.text();
    expect(text).toMatch(/^\{"broker_id":"brk-[0-9a-f]{12}","ok":true\}\n$/);

    const s = await SELF.fetch(`${BASE}/v1/status`);
    expect(s.status).toBe(200);
    expect(s.headers.get("content-type")).toBe("application/json");
    expect(s.headers.get("cache-control")).toBe("no-store");
    const st = await s.text();
    expect(st).toMatch(
      /^\{"data":\{"broker_id":"brk-[0-9a-f]{12}","path_prefix":"\/slot","active_channels":0,"active_lend_channels":0\},"ok":true\}\n$/,
    );
  });

  it("keeps the broker id stable across eviction", async () => {
    const a = (await (await SELF.fetch(`${BASE}/healthz`)).json()) as { broker_id: string };
    await evictDurableObject(ledgerStub());
    const b = (await (await SELF.fetch(`${BASE}/healthz`)).json()) as { broker_id: string };
    expect(b.broker_id).toBe(a.broker_id);
  });

  it("answers wrong methods and unknown paths like Go", async () => {
    for (const p of ["/healthz", "/v1/status"]) {
      const h = await SELF.fetch(`${BASE}${p}`, { method: "POST" });
      expect(h.status, p).toBe(405);
      expect(await h.text()).toBe('{"error":"method not allowed","ok":false}\n');
    }
    for (const p of ["/nope", "/v1/status/", "/../healthz"]) {
      const r = await SELF.fetch(`${BASE}${p}`);
      expect(r.status, p).toBe(404);
      expect(await r.text()).toBe("404 page not found\n");
    }
    const outside = await SELF.fetch("http://broker.test/healthz");
    expect(outside.status).toBe(404);
    await outside.text();
  });

  it("returns 404 for retired Pool control and auth routes (zero shims)", async () => {
    const retired: [string, RequestInit?][] = [
      ["/v1/control", undefined],
      ["/v1/control", { headers: { Upgrade: "websocket", Connection: "Upgrade" } }],
      ["/v1/auth/login", { method: "POST", body: "{}" }],
      ["/v1/auth/logout", { method: "POST", body: "{}" }],
      ["/v1/auth/status", { method: "POST", body: "{}" }],
    ];
    for (const [path, init] of retired) {
      const r = await SELF.fetch(`${BASE}${path}`, init);
      expect(r.status, path).toBe(404);
      expect(await r.text()).toBe("404 page not found\n");
    }
  });
});

describe("HTTP helpers", () => {
  it("escapes JSON strings and sorts map keys like Go", () => {
    expect(goString("<x>&\u2028\n\u0001")).toBe('"\\u003cx\\u003e\\u0026\\u2028\\n\\u0001"');
    expect(goMapJSON({ ok: true, error: "a", code: "b" })).toBe('{"code":"b","error":"a","ok":true}');
  });

  it("ports sanitize.ID", () => {
    for (const ok of ["mac-01", "SER1", "a.b", "_x", "user@host", "a:b+c"]) expect(isValidID(ok), ok).toBe(true);
    for (const bad of ["", "-x", ".x", "a..b", "a/b", "a b", "a%b", "a?b", "é", "x".repeat(129)]) {
      expect(isValidID(bad), bad).toBe(false);
    }
  });
});
