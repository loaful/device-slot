import { evictDurableObject, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { BASE, controlStub, login, loginToken, newKey } from "./helpers";

async function post(path: string, body: unknown): Promise<Response> {
  return SELF.fetch(`${BASE}${path}`, { method: "POST", body: typeof body === "string" ? body : JSON.stringify(body) });
}

describe("HTTP endpoints", () => {
  it("serves healthz and status with the Go broker's shapes", async () => {
    const h = await SELF.fetch(`${BASE}/healthz`);
    expect(h.status).toBe(200);
    expect(h.headers.get("content-type")).toBe("application/json");
    expect(h.headers.get("cache-control")).toBe("no-store");
    const text = await h.text();
    expect(text).toMatch(/^\{"broker_id":"brk-[0-9a-f]{12}","ok":true\}\n$/);

    const s = await SELF.fetch(`${BASE}/v1/status`);
    const st = await s.text();
    expect(st).toMatch(
      /^\{"data":\{"broker_id":"brk-[0-9a-f]{12}","path_prefix":"\/slot","connected_hosts":0,"active_channels":0,"active_auth_sessions":0,"hosts":\[\]\},"ok":true\}\n$/,
    );
  });

  it("keeps the broker id stable across eviction", async () => {
    const a = (await (await SELF.fetch(`${BASE}/healthz`)).json()) as { broker_id: string };
    await evictDurableObject(controlStub());
    const b = (await (await SELF.fetch(`${BASE}/healthz`)).json()) as { broker_id: string };
    expect(b.broker_id).toBe(a.broker_id);
  });

  it("answers wrong methods and unknown paths like Go", async () => {
    const h = await SELF.fetch(`${BASE}/healthz`, { method: "POST" });
    expect(h.status).toBe(405);
    expect(await h.text()).toBe('{"error":"method not allowed","ok":false}\n');
    const l = await SELF.fetch(`${BASE}/v1/auth/login`);
    expect(l.status).toBe(405);
    expect(await l.text()).toBe('{"code":"usage_error","error":"method not allowed","ok":false}\n');
    for (const p of ["/nope", "/v1/status/", "/../healthz"]) {
      const r = await SELF.fetch(`${BASE}${p}`);
      expect(r.status, p).toBe(404);
      expect(await r.text()).toBe("404 page not found\n");
    }
    const outside = await SELF.fetch("http://broker.test/healthz");
    expect(outside.status).toBe(404);
    await outside.text();
    const plain = await SELF.fetch(`${BASE}/v1/control`);
    expect(plain.status).toBe(426);
    expect(await plain.text()).toBe('WebSocket protocol violation: Connection header "" does not contain Upgrade\n');
  });
});

describe("auth login/status/logout", () => {
  it("issues an Ed25519-bound revocable session that survives eviction", async () => {
    const k = await newKey();
    const r = await login(k, "alice");
    expect(r.status).toBe(200);
    const body = (await r.json()) as Record<string, any>;
    expect(Object.keys(body)).toEqual(["broker_id", "expires_at", "issued_at", "ok", "principal", "pub_key", "token"]);
    expect(body.token).toMatch(/^dst_[0-9a-f]{64}$/);
    expect(body.principal).toBe("alice");
    expect(body.pub_key).toBe(k.pubB64);
    expect(body.expires_at - body.issued_at).toBe(24 * 3600);

    // Only the token's SHA-256 is stored.
    const stored = await runInDurableObject(controlStub(), (_i, state) =>
      state.storage.sql.exec("SELECT * FROM auth_sessions").toArray(),
    );
    const digest = [...new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(body.token)))]
      .map((b) => b.toString(16).padStart(2, "0"))
      .join("");
    expect(stored).toEqual([
      { token_hash: digest, principal: "alice", pub_key: k.pubB64, issued_at: body.issued_at, expires_at: body.expires_at },
    ]);
    expect(JSON.stringify(stored)).not.toContain(body.token.slice(4));

    await evictDurableObject(controlStub());
    const st = await post("/v1/auth/status", { token: body.token, principal: "alice" });
    expect(await st.json()).toEqual({
      ok: true,
      active: true,
      principal: "alice",
      pub_key: k.pubB64,
      expires_at: body.expires_at,
    });
    expect(await (await post("/v1/auth/status", { token: body.token, principal: "bob" })).json()).toEqual({
      ok: true,
      active: false,
    });

    expect(await (await post("/v1/auth/logout", { token: body.token })).text()).toBe('{"ok":true,"revoked":true}\n');
    expect(await (await post("/v1/auth/logout", { token: body.token })).json()).toEqual({ ok: true, revoked: false });
    expect(await (await post("/v1/auth/status", { token: body.token })).json()).toEqual({ ok: true, active: false });
  });

  it("clamps the session ttl to the Go bounds", async () => {
    const k = await newKey();
    const long = (await (await login(k, "alice", { ttl_sec: 30 * 24 * 3600 })).json()) as Record<string, number>;
    expect(long.expires_at! - long.issued_at!).toBe(7 * 24 * 3600);
    const short = (await (await login(k, "alice", { ttl_sec: 60 })).json()) as Record<string, number>;
    expect(short.expires_at! - short.issued_at!).toBe(60);
  });

  it("refuses bad logins with Go's codes and statuses", async () => {
    const k = await newKey();
    const other = await newKey();
    const cases: [Record<string, unknown>, number, string, string][] = [
      [{ principal: "bad/name" }, 401, "invalid_input", 'invalid principal "bad/name"'],
      [{ pub_key: "not-base64" }, 401, "invalid_input", "invalid ed25519 public key"],
      [{ sig: "AAAA" }, 401, "ticket_invalid", "invalid login signature"],
      [{ timestamp: Math.floor(Date.now() / 1000) - 301 }, 401, "ticket_invalid", "login timestamp outside allowed clock skew"],
      [{ pub_key: other.pubB64 }, 401, "ticket_invalid", "login ed25519 signature verification failed"],
      [{ timestamp: "now" }, 400, "invalid_input", "invalid login json"],
      [{ timestamp: 1.5 }, 400, "invalid_input", "invalid login json"],
    ];
    for (const [extra, code, errCode, error] of cases) {
      const r = await login(k, "alice", extra);
      expect(r.status, JSON.stringify(extra)).toBe(code);
      expect(await r.json()).toEqual({ ok: false, code: errCode, error });
    }
    const garbage = await post("/v1/auth/login", "{not json");
    expect(garbage.status).toBe(400);
    expect(await garbage.json()).toEqual({ ok: false, code: "invalid_input", error: "invalid login json" });
    const logoutGarbage = await post("/v1/auth/logout", "[");
    expect(await logoutGarbage.json()).toEqual({ ok: false, code: "invalid_input", error: "invalid logout json" });
  });

  it("decodes auth bodies with Go's duplicate-key and null rules", async () => {
    const k = await newKey();
    const token = await loginToken(k, "alice");
    const st = await post("/v1/auth/status", `{"token":${JSON.stringify(token)},"token":null}`);
    expect(await st.json()).toMatchObject({ ok: true, active: true });
    const bad = await post("/v1/auth/status", `{"token":123,"token":${JSON.stringify(token)}}`);
    expect(bad.status).toBe(400);
    expect(await bad.json()).toEqual({ ok: false, code: "invalid_input", error: "invalid auth status json" });
    expect(await (await post("/v1/auth/status", "null")).json()).toEqual({ ok: true, active: false });
  });

  it("reads at most 16 KiB of an auth body and does not wait for the rest", async () => {
    const k = await newKey();
    const token = await loginToken(k, "alice");
    const json = JSON.stringify({ token, principal: "alice" });
    const body = new TextEncoder().encode(json + " ".repeat(16 * 1024 - json.length) + "more");
    const ts = new TransformStream<Uint8Array, Uint8Array>();
    const w = ts.writable.getWriter();
    void w.write(body).catch(() => {});
    // The stream is never closed.
    const pending = SELF.fetch(`${BASE}/v1/auth/status`, { method: "POST", body: ts.readable, duplex: "half" } as RequestInit);
    const r = await Promise.race([pending, new Promise<null>((res) => setTimeout(() => res(null), 2000))]);
    expect(r, "auth/status waited for the end of the body").not.toBeNull();
    expect(await r!.json()).toMatchObject({ ok: true, active: true });
    await w.abort().catch(() => {});
  });

  it("answers as soon as the first JSON value is complete, while the body stays open", async () => {
    const k = await newKey();
    const token = await loginToken(k, "alice");
    const send = async (chunks: string[]) => {
      const ts = new TransformStream<Uint8Array, Uint8Array>();
      const w = ts.writable.getWriter();
      const pending = SELF.fetch(`${BASE}/v1/auth/status`, { method: "POST", body: ts.readable, duplex: "half" } as RequestInit);
      for (const c of chunks) {
        void w.write(new TextEncoder().encode(c)).catch(() => {});
        await new Promise((r) => setTimeout(r, 20));
      }
      const r = await Promise.race([pending, new Promise<null>((res) => setTimeout(() => res(null), 1500))]);
      await w.close().catch(() => {});
      if (r === null) {
        // Let the abandoned request finish before the next test resets.
        await pending.then((x) => x.text()).catch(() => {});
        return null;
      }
      return await r.json();
    };
    // A complete object, split mid-token, with the stream left open.
    const body = JSON.stringify({ token, principal: "alice" });
    expect(await send([body.slice(0, 7), body.slice(7, 40), body.slice(40)])).toMatchObject({ ok: true, active: true });
    expect(await send(["{}"])).toEqual({ ok: true, active: false });
    // Malformed input fails without waiting for the end.
    expect(await send(['{"token":x'])).toEqual({ ok: false, code: "invalid_input", error: "invalid auth status json" });
    // Incomplete values keep waiting, as json.Decoder does.
    expect(await send(['{"token":"\ud83d'])).toBeNull();
    expect(await send(['{"ttl":1.'])).toBeNull();
    expect(await send(["tru"])).toBeNull();
  });

  it("caps live sessions at MAX_AUTH_SESSIONS with 429 resource_locked", async () => {
    const k = await newKey();
    await loginToken(k, "alice");
    const max = 4096;
    await runInDurableObject(controlStub(), (_i, state) => {
      const far = Math.floor(Date.now() / 1000) + 3600;
      for (let i = 0; i < max; i++) {
        state.storage.sql.exec(
          "INSERT OR IGNORE INTO auth_sessions VALUES (?, 'x', 'x', 0, ?)",
          `fill-${i.toString().padStart(5, "0")}`,
          far,
        );
      }
    });
    const r = await login(k, "alice");
    expect(r.status).toBe(429);
    expect(await r.json()).toEqual({
      ok: false,
      code: "resource_locked",
      error: `broker auth session capacity reached (${max})`,
    });
    // Expired sessions are pruned before the capacity check.
    await runInDurableObject(controlStub(), (_i, state) => {
      state.storage.sql.exec("UPDATE auth_sessions SET expires_at = 1 WHERE token_hash LIKE 'fill-%'");
    });
    expect((await login(k, "alice")).status).toBe(200);
  });
});
