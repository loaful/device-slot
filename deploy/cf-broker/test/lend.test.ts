import { env, evictDurableObject, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { BASE, controlStub, eventually, Peer, status } from "./helpers";

// vitest.config.ts caps: MAX_ACTIVE_CHANNELS=4, MAX_PENDING_RENDEZVOUS=2,
// LEND_MAX_PENDING=2, LEND_MAX_ACTIVE=4, LEND_MAX_FRAMES=16,
// LEND_MAX_BYTES=32768, LEND_RATE_PER_MIN=40.

const UPGRADE = { Upgrade: "websocket", Connection: "Upgrade" };

function rid(n: number): string {
  return n.toString(16).padStart(32, "0");
}

function lendPath(id: string, role: string, exp?: number): string {
  let p = `/v1/lend?id=${id}&role=${role}`;
  if (exp !== undefined) p += `&exp=${exp}`;
  return p;
}

function lendStub(id: string): DurableObjectStub {
  return env.DATA.get(env.DATA.idFromName(`/lend/${id}`));
}

type ChannelRow = {
  key: string;
  gen: number;
  active: number;
  expires_ms: number;
};

async function channelRows(): Promise<ChannelRow[]> {
  return runInDurableObject(controlStub(), (_i, state) => state.storage.sql.exec<ChannelRow>("SELECT * FROM channels").toArray());
}

async function activeLendCount(): Promise<number> {
  const rows = await channelRows();
  return rows.filter((r) => r.key.startsWith("/lend/") && r.active === 1).length;
}

function bin(...bytes: number[]): ArrayBuffer {
  return new Uint8Array(bytes).buffer;
}

async function nextRaw(p: Peer): Promise<string | ArrayBuffer | null> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("timed out")), 3000);
    p.ws.addEventListener(
      "message",
      (ev) => {
        clearTimeout(t);
        resolve(ev.data as string | ArrayBuffer);
      },
      { once: true },
    );
  });
}

describe("/v1/lend admission & caller-first semantics", () => {
  it("refuses invalid queries and unknown/secret query parameters with 400", async () => {
    const r0 = rid(0xabcdef);
    const past = Math.floor(Date.now() / 1000) - 5;
    const future = Math.floor(Date.now() / 1000) + 120;
    for (const q of [
      `id=not-hex&role=caller`,
      `id=${r0.toUpperCase()}&role=caller`,
      `id=${r0.slice(0, 30)}&role=caller`,
      `id=${r0}&role=admin`,
      `role=caller`,
      `id=${r0}&role=caller&i=secret_leak`,
      `id=${r0}&role=caller&id=${r0}`,
      `id=${r0}&role=caller&`,
      `id=${r0}&&role=caller`,
      `id=${r0}&role=host&exp=${future}`,
      `id=${r0}&role=caller&exp=${past}`,
      `id=${r0}&role=caller&exp=0`,
      `id=${r0}&role=caller&exp=abc`,
    ]) {
      const r = await SELF.fetch(`${BASE}/v1/lend?${q}`, { headers: UPGRADE });
      expect(r.status, q).toBe(400);
      expect(await r.text()).toBe('{"code":"invalid_input","error":"invalid lend id, role, or exp","ok":false}\n');
    }
  });

  it("refuses expired or missing internal deadline on DataChannel without falling back to 10m (S2-2)", async () => {
    const r0 = rid(0x202);
    const key = encodeURIComponent(`/lend/${r0}`);
    for (const q of [
      `key=${key}&rid=${r0}&role=caller&deadline=${Date.now() - 1000}`,
      `key=${key}&rid=${r0}&role=caller&deadline=0`,
      `key=${key}&rid=${r0}&role=caller&deadline=notanumber`,
      `key=${key}&rid=${r0}&role=caller`,
    ]) {
      const resp = await lendStub(r0).fetch(`https://data.internal/v1/lend?${q}`, { headers: UPGRADE });
      expect(resp.status, q).toBe(400);
      expect(await resp.json()).toEqual({ ok: false, code: "invalid_input", error: "invalid lend id, role, or exp" });
    }
  });

  it("refuses non-WebSocket requests with 405/426", async () => {
    const r0 = rid(2);
    const plain = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`);
    expect(plain.status).toBe(426);
    await plain.text();
    const post = await SELF.fetch(`${BASE}${lendPath(r0, "caller")}`, { method: "POST" });
    expect(post.status).toBe(405);
    await post.text();
  });

  it("refuses a host arriving with no waiting caller immediately (404, no hang)", async () => {
    const r0 = rid(3);
    const start = Date.now();
    const resp = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    const elapsed = Date.now() - start;
    expect(resp.status).toBe(404);
    expect(elapsed).toBeLessThan(1000);
    expect(await resp.json()).toEqual({ ok: false, code: "not_found", error: "no caller waiting for lend invitation" });
    expect(await channelRows()).toEqual([]);
  });

  it("pairs caller-first, refuses duplicate caller or second host with 409, and splices binary frames", async () => {
    const r0 = rid(4);
    const exp = Math.floor(Date.now() / 1000) + 120;
    const caller = await Peer.open(lendPath(r0, "caller", exp));

    // Attachment holds {rid, role, generation, deadline} <= 10 min and alarm is armed.
    const meta = await runInDurableObject(lendStub(r0), async (_i, state) => {
      const socks = state.getWebSockets();
      const att = socks[0]?.deserializeAttachment() as Record<string, unknown> | null;
      const alarm = await state.storage.getAlarm();
      return { count: socks.length, att, alarm };
    });
    expect(meta.count).toBe(1);
    expect(meta.att?.rid).toBe(r0);
    expect(meta.att?.role).toBe("caller");
    expect(typeof meta.att?.generation).toBe("number");
    expect(meta.att?.generation as number).toBeGreaterThan(0);
    expect(meta.att?.deadline).toBe(exp * 1000);
    expect(meta.alarm).toBe(exp * 1000);

    // Duplicate caller refused immediately with 409.
    const dupCaller = await SELF.fetch(`${BASE}${lendPath(r0, "caller")}`, { headers: UPGRADE });
    expect(dupCaller.status).toBe(409);
    await dupCaller.text();

    // Host arrives second and pairs.
    const host = await Peer.open(lendPath(r0, "host"));
    await eventually(async () => (await activeLendCount()) === 1);

    // Third peer (second host) refused immediately with 409.
    const secondHost = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    expect(secondHost.status).toBe(409);
    await secondHost.text();

    // Opaque bidirectional binary splice.
    const gotCaller = nextRaw(caller);
    host.ws.send(bin(22, 3, 1, 0, 5));
    expect(new Uint8Array((await gotCaller) as ArrayBuffer)).toEqual(new Uint8Array([22, 3, 1, 0, 5]));
    const gotHost = nextRaw(host);
    caller.ws.send(bin(23, 3, 3, 0, 1));
    expect(new Uint8Array((await gotHost) as ArrayBuffer)).toEqual(new Uint8Array([23, 3, 3, 0, 1]));

    // Closing either side closes both and lets the caller re-enter with the same rid.
    host.close();
    await caller.waitClosed();
    await eventually(async () => (await activeLendCount()) === 0);

    const caller2 = await Peer.open(lendPath(r0, "caller", exp));
    const host2 = await Peer.open(lendPath(r0, "host"));
    const got2 = nextRaw(caller2);
    host2.ws.send(bin(9, 8, 7));
    expect(new Uint8Array((await got2) as ArrayBuffer)).toEqual(new Uint8Array([9, 8, 7]));
    caller2.close();
    await host2.waitClosed();
  });

  it("refuses any frame sent by a waiting caller before pairing", async () => {
    const r0 = rid(5);
    const caller = await Peer.open(lendPath(r0, "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));

    caller.ws.send(bin(1, 2, 3));
    await caller.waitClosed();
    expect([caller.closeCode, caller.closeReason]).toEqual([1008, "no frames allowed before pairing"]);
    await eventually(async () => (await channelRows()).filter((r) => r.key === `/lend/${r0}`).length === 0);

    // Subsequent host sees no waiting caller.
    const host = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    expect(host.status).toBe(404);
    await host.text();
  });

  it("clamps caller exp beyond 10 minutes to <= 10 minutes", async () => {
    const r0 = rid(6);
    const farExp = Math.floor(Date.now() / 1000) + 3600;
    const before = Date.now();
    const caller = await Peer.open(lendPath(r0, "caller", farExp));
    const after = Date.now();
    const dl = await runInDurableObject(lendStub(r0), (_i, state) => {
      return (state.getWebSockets()[0]?.deserializeAttachment() as { deadline: number }).deadline;
    });
    expect(dl).toBeGreaterThanOrEqual(before + 600_000 - 1000);
    expect(dl).toBeLessThanOrEqual(after + 600_000 + 1000);
    caller.close();
  });

  it("keeps /v1/lend keys and quotas completely isolated from /v1/data (S2-5)", async () => {
    // Fill LEND_MAX_PENDING=2 completely with lend callers.
    const l1 = await Peer.open(lendPath(rid(70), "caller"));
    const l2 = await Peer.open(lendPath(rid(71), "caller"));
    await eventually(async () => (await channelRows()).filter((r) => r.key.startsWith("/lend/") && r.active === 0).length === 2);

    // /v1/data must STILL get its full configured MAX_PENDING_RENDEZVOUS=2!
    const d1 = await Peer.open(`/v1/data?lease_id=lend&channel=${rid(70)}&role=host`);
    const d2 = await Peer.open(`/v1/data?lease_id=lend&channel=${rid(71)}&role=host`);
    await eventually(async () => (await channelRows()).filter((r) => !r.key.startsWith("/lend/") && r.active === 0).length === 2);
    expect(d1.closed || d2.closed).toBe(false);

    // Fill LEND_MAX_ACTIVE=4 completely with paired lend channels.
    const lh1 = await Peer.open(lendPath(rid(70), "host"));
    const lh2 = await Peer.open(lendPath(rid(71), "host"));
    const l3 = await Peer.open(lendPath(rid(72), "caller"));
    const lh3 = await Peer.open(lendPath(rid(72), "host"));
    const l4 = await Peer.open(lendPath(rid(73), "caller"));
    const lh4 = await Peer.open(lendPath(rid(73), "host"));
    await eventually(async () => (await activeLendCount()) === 4);

    // /v1/data active count is still 0 and /v1/data can pair cleanly.
    expect((await status()).active_channels).toBe(0);
    const dc1 = await Peer.open(`/v1/data?lease_id=lend&channel=${rid(70)}&role=caller`);
    await eventually(async () => (await status()).active_channels === 1);
    const gotData = nextRaw(d1);
    dc1.ws.send(bin(55));
    expect(new Uint8Array((await gotData) as ArrayBuffer)).toEqual(new Uint8Array([55]));

    for (const p of [l1, lh1, l2, lh2, l3, lh3, l4, lh4, d1, d2, dc1]) p.close();
  });
});

describe("/v1/lend hibernation and alarm cleanup on reconstructed DataChannel", () => {
  it("pairs a hibernated waiting caller after DO eviction and keeps generation monotonic", async () => {
    const r0 = rid(10);
    const caller = await Peer.open(lendPath(r0, "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));
    const g1 = (await channelRows()).find((r) => r.key === `/lend/${r0}`)!.gen;

    // Evict DO while caller socket stays hibernated.
    await evictDurableObject(lendStub(r0), { webSockets: "hibernate" });

    // Host arrives on the reconstructed DO and pairs immediately.
    const host = await Peer.open(lendPath(r0, "host"));
    await eventually(async () => (await activeLendCount()) === 1);
    const got = nextRaw(caller);
    host.ws.send(bin(77, 88));
    expect(new Uint8Array((await got) as ArrayBuffer)).toEqual(new Uint8Array([77, 88]));

    host.close();
    await caller.waitClosed();
    await eventually(async () => (await activeLendCount()) === 0);

    // Re-entering after eviction produces a strictly higher generation.
    await evictDurableObject(lendStub(r0), { webSockets: "close" });
    const caller2 = await Peer.open(lendPath(r0, "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));
    const g2 = (await channelRows()).find((r) => r.key === `/lend/${r0}`)!.gen;
    expect(g2).toBeGreaterThan(g1);
    caller2.close();
  });

  it("closes an expired hibernated waiting caller and releases its pending slot from the alarm", async () => {
    const r0 = rid(11);
    const caller = await Peer.open(lendPath(r0, "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));

    // Expire deadline in the hibernated attachment, then evict DO to force reconstruction.
    await runInDurableObject(lendStub(r0), (_i, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, deadline: Date.now() - 1 });
      }
    });
    await evictDurableObject(lendStub(r0), { webSockets: "hibernate" });

    expect(await runDurableObjectAlarm(lendStub(r0))).toBe(true);
    await caller.waitClosed();
    expect([caller.closeCode, caller.closeReason]).toEqual([1000, "lend wait timed out"]);
    expect((await channelRows()).filter((r) => r.key === `/lend/${r0}`)).toEqual([]);
  });

  it("releases an orphaned pending lend reservation from the alarm when the DO lost its sockets", async () => {
    const r0 = rid(12);
    const caller = await Peer.open(lendPath(r0, "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));

    // Evict with sockets closed (simulating DO crash without close events).
    await evictDurableObject(lendStub(r0), { webSockets: "close" });
    await caller.waitClosed();
    expect(await runDurableObjectAlarm(lendStub(r0))).toBe(true);
    expect((await channelRows()).filter((r) => r.key === `/lend/${r0}`)).toEqual([]);
  });

  it("never erases a replacement generation's alarm or CURRENT while an old alarm release is in flight (S2-1)", async () => {
    const r0 = rid(13);
    const exp = Math.floor(Date.now() / 1000) + 120;
    const oldCaller = await Peer.open(lendPath(r0, "caller", exp));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));
    const oldGen = (await channelRows()).find((r) => r.key === `/lend/${r0}`)!.gen;

    const stub = lendStub(r0);
    await runInDurableObject(stub, (inst, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, deadline: Date.now() - 1 });
      }
      const dc = inst as unknown as {
        release: (k: string, g: number) => Promise<void>;
        __releaseInFlight?: boolean;
      };
      const origRelease = dc.release.bind(dc);
      dc.release = async (k: string, g: number) => {
        if (g === oldGen) {
          dc.__releaseInFlight = true;
          await new Promise((r) => setTimeout(r, 120));
        }
        return origRelease(k, g);
      };
    });

    // Fire the alarm on the expired old generation; release stays in flight for 120ms.
    const alarmPromise = runDurableObjectAlarm(stub);
    await eventually(async () =>
      runInDurableObject(stub, (inst) => Boolean((inst as unknown as { __releaseInFlight?: boolean }).__releaseInFlight)),
    );
    await oldCaller.waitClosed();

    // While the old release RPC is in flight, a replacement caller enters the same rid!
    const replacement = await Peer.open(lendPath(r0, "caller", exp));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.gen > oldGen));

    // Wait for the old alarm's deferred release RPC to complete.
    await alarmPromise;

    // The replacement generation's alarm, CURRENT, and ControlBroker row MUST remain intact!
    const after = await runInDurableObject(stub, async (_i, state) => ({
      cur: await state.storage.get<{ key: string; gen: number }>("current"),
      alarm: await state.storage.getAlarm(),
    }));
    expect(after.cur).toBeDefined();
    expect(after.cur!.gen).toBeGreaterThan(oldGen);
    expect(after.alarm).toBe(exp * 1000);
    expect((await channelRows()).some((r) => r.key === `/lend/${r0}` && r.gen === after.cur!.gen)).toBe(true);
    replacement.close();
  });

  it("bounds active lend reservation expiry by the bootstrap deadline, not 2 hours (S2-6)", async () => {
    const r0 = rid(14);
    const exp = Math.floor(Date.now() / 1000) + 90;
    const caller = await Peer.open(lendPath(r0, "caller", exp));
    const host = await Peer.open(lendPath(r0, "host"));
    await eventually(async () => (await activeLendCount()) === 1);

    // Check active row expiry is bounded by exp*1000 + 5000 (far below +2 hours).
    const activeRow = (await channelRows()).find((r) => r.key === `/lend/${r0}` && r.active === 1)!;
    expect(activeRow.expires_ms).toBeLessThanOrEqual(exp * 1000 + 5_000);

    // Even if releaseChannel fails on close, the retained row cannot hold quota past exp + 5s.
    await runInDurableObject(lendStub(r0), (inst) => {
      const dc = inst as unknown as { release: (k: string, g: number) => Promise<void> };
      dc.release = async () => {};
    });
    host.close();
    await caller.waitClosed();
    const leaked = (await channelRows()).find((r) => r.key === `/lend/${r0}`);
    expect(leaked).toBeDefined();
    expect(leaked!.expires_ms).toBeLessThanOrEqual(exp * 1000 + 5_000);
  });

  it("expires pairing lend sockets when the alarm fires while activateChannel is in flight (S2-7)", async () => {
    const r0 = rid(15);
    const exp = Math.floor(Date.now() / 1000) + 120;
    const caller = await Peer.open(lendPath(r0, "caller", exp));
    await eventually(async () => (await channelRows()).some((r) => r.key === `/lend/${r0}` && r.active === 0));

    const stub = lendStub(r0);
    await runInDurableObject(stub, (inst) => {
      const dc = inst as unknown as {
        activate: (k: string, g: number, e: number) => Promise<boolean>;
        __activateInFlight?: boolean;
      };
      const origActivate = dc.activate.bind(dc);
      dc.activate = async (k: string, g: number, e: number) => {
        dc.__activateInFlight = true;
        await new Promise((r) => setTimeout(r, 150));
        return origActivate(k, g, e);
      };
    });

    // Start host pairing; it delays inside activateChannel with the caller in phase="pairing".
    const hostPromise = SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    await eventually(async () =>
      runInDurableObject(stub, (inst) => Boolean((inst as unknown as { __activateInFlight?: boolean }).__activateInFlight)),
    );

    // Expire the pairing attachment and fire the DO alarm while activateChannel is still in flight.
    await runInDurableObject(stub, (_i, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, deadline: Date.now() - 1 });
      }
    });
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    await caller.waitClosed();
    expect([caller.closeCode, caller.closeReason]).toEqual([1000, "lend wait timed out"]);

    // Once the deferred activateChannel finishes, the late host is refused and no row remains.
    const hostResp = await hostPromise;
    expect([404, 429]).toContain(hostResp.status);
    await hostResp.text();
    await eventually(async () => (await channelRows()).filter((r) => r.key === `/lend/${r0}`).length === 0);
  });
});

describe("/v1/lend Free-tier caps (pending, active, bytes, frames, rate)", () => {
  it("enforces LEND_MAX_PENDING across waiting lend callers", async () => {
    const c1 = await Peer.open(lendPath(rid(20), "caller"));
    const c2 = await Peer.open(lendPath(rid(21), "caller"));
    await eventually(async () => (await channelRows()).filter((r) => r.key.startsWith("/lend/") && r.active === 0).length === 2);

    const c3 = await SELF.fetch(`${BASE}${lendPath(rid(22), "caller")}`, { headers: UPGRADE });
    expect(c3.status).toBe(429);
    expect(await c3.json()).toEqual({ ok: false, code: "resource_locked", error: "broker pending lend rendezvous limit reached" });
    c1.close();
    c2.close();
  });

  it("enforces LEND_MAX_ACTIVE across paired lend channels", async () => {
    const pairs: { caller: Peer; host: Peer }[] = [];
    for (let i = 0; i < 4; i++) {
      const id = rid(30 + i);
      const caller = await Peer.open(lendPath(id, "caller"));
      const host = await Peer.open(lendPath(id, "host"));
      pairs.push({ caller, host });
    }
    await eventually(async () => (await activeLendCount()) === 4);

    const extra = await SELF.fetch(`${BASE}${lendPath(rid(39), "caller")}`, { headers: UPGRADE });
    expect(extra.status).toBe(429);
    expect(await extra.json()).toEqual({ ok: false, code: "resource_locked", error: "broker active lend channel limit reached" });

    for (const p of pairs) {
      p.caller.close();
      await p.host.waitClosed();
    }
  });

  it("cuts off a lend channel at LEND_MAX_FRAMES and LEND_MAX_BYTES", async () => {
    // Frame cap (16 in vitest.config.ts).
    const rFrames = rid(40);
    const c1 = await Peer.open(lendPath(rFrames, "caller"));
    const h1 = await Peer.open(lendPath(rFrames, "host"));
    for (let i = 0; i < 20; i++) h1.ws.send(bin(i));
    await c1.waitClosed();
    expect(c1.received).toBe(16);
    expect([c1.closeCode, c1.closeReason]).toEqual([1008, "lend channel frame cap reached"]);

    // Byte cap (32768 in vitest.config.ts).
    const rBytes = rid(41);
    const c2 = await Peer.open(lendPath(rBytes, "caller"));
    const h2 = await Peer.open(lendPath(rBytes, "host"));
    const chunk = new Uint8Array(8192).buffer;
    for (let i = 0; i < 6; i++) h2.ws.send(chunk);
    await c2.waitClosed();
    expect(c2.received).toBe(4);
    expect([c2.closeCode, c2.closeReason]).toEqual([1008, "lend channel byte cap reached"]);
  });

  it("enforces LEND_RATE_PER_MIN across unauthenticated /v1/lend requests", async () => {
    // vitest.config.ts sets LEND_RATE_PER_MIN=40. Fire 40 host probes (404),
    // then confirm the 41st fails with 429 before waking a DataChannel.
    const r0 = rid(50);
    for (let i = 0; i < 40; i++) {
      const r = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
      expect(r.status, `req ${i}`).toBe(404);
      await r.text();
    }
    const over = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    expect(over.status).toBe(429);
    expect(await over.json()).toEqual({ ok: false, code: "resource_locked", error: "broker lend rate limit reached" });
  });
});
