import { env, evictDurableObject, listDurableObjectIds, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { roomLimitsFrom, type Env } from "../src/config";
import worker from "../src/index";
import { BASE, eventually, ledgerStub, Peer, status } from "./helpers";
import { Inbox, joinHeaders, joinPath, newRoomKeys, type RoomCase, type RoomDialer, type RoomKeys, runRoomCase, table } from "./roomtable";

// vitest.config.ts gives the Worker the limits of the table.

const UPGRADE = { Upgrade: "websocket", Connection: "Upgrade" };

const dialer: RoomDialer = {
  async join(path, headers, upgrade) {
    const r = await SELF.fetch(`${BASE}${path}`, { headers: { ...headers, ...(upgrade ? UPGRADE : {}) } });
    const ws = r.webSocket;
    if (!ws) {
      await r.text();
      return { status: r.status };
    }
    const inbox = new Inbox();
    ws.binaryType = "arraybuffer";
    ws.addEventListener("message", (ev) => {
      inbox.push({ data: typeof ev.data === "string" ? ev.data : new Uint8Array(ev.data as ArrayBuffer) });
    });
    ws.addEventListener("close", (ev) => inbox.push({ code: ev.code, reason: ev.reason }));
    ws.accept();
    return {
      status: r.status,
      socket: {
        inbox,
        send: (d) => {
          try {
            ws.send(d);
          } catch {
            // the broker ended the socket; a later step reads why
          }
        },
        close: () => {
          try {
            ws.close(1000, "");
          } catch {
            // already closed
          }
        },
      },
    };
  },
  active: async () => (await status()).active_channels,
};

function open(k: RoomKeys, role: "caller" | "host", lane = "interactive"): Promise<Peer> {
  return Peer.open(joinPath(k, role, lane), joinHeaders(k, role));
}

const roomStub = (k: RoomKeys) => env.ROOM.get(env.ROOM.idFromName(k.name));

function roomState(k: RoomKeys): Promise<{ stored: string[]; alarm: number | null; attachments: string }> {
  return runInDurableObject(roomStub(k), async (_i, state) => ({
    stored: [...(await state.storage.list()).keys()],
    alarm: await state.storage.getAlarm(),
    attachments: JSON.stringify(state.getWebSockets().map((ws) => [ws.deserializeAttachment(), state.getTags(ws)])),
  }));
}

type Row = { key: string; gen: number; active: number };
const ledgerRows = (): Promise<Row[]> =>
  runInDurableObject(ledgerStub(), (_i, s) => s.storage.sql.exec<Row>("SELECT key, gen, active FROM channels").toArray());

describe("room contract (internal/broker/testdata/room_cases.json)", () => {
  for (const c of table.cases as RoomCase[]) {
    it(c.id, async () => {
      expect(await runRoomCase(dialer, c)).toEqual(c.want);
    }, 20_000);
  }
});

describe("a join that proves nothing", () => {
  it("reaches no Durable Object, the ledger included", async () => {
    const untouchable = new Proxy({}, { get: () => { throw new Error("addressed a Durable Object"); } });
    const fenced = { ...env, ROOM: untouchable, LEDGER: untouchable, DATA: untouchable } as unknown as Env;
    const k = await newRoomKeys();
    const x = await newRoomKeys();
    const ask = (path: string, headers: Record<string, string>) =>
      worker.fetch(new Request(`${BASE}${path}`, { headers: { ...headers, ...UPGRADE } }) as never, fenced);
    const good = joinHeaders(k, "caller");
    expect((await ask(joinPath(k, "caller", "bulk"), { ...good, Authorization: joinHeaders(x, "caller").Authorization! })).status).toBe(403);
    expect((await ask(joinPath(k, "caller", "bulk"), { ...good, "Device-Slot-Peer": x.hash.host! })).status).toBe(403);
    expect((await ask(joinPath(x, "caller", "bulk"), good)).status).toBe(403);
    expect((await ask(joinPath(k, "host", "bulk"), good)).status).toBe(403);
    expect((await ask(joinPath(k, "caller", "video"), good)).status).toBe(400);
    // The fence works: a proven join does address its object.
    await expect(ask(joinPath(k, "caller", "bulk"), good)).rejects.toThrow("addressed a Durable Object");
    const id = env.ROOM.idFromName(k.name).toString();
    expect((await listDurableObjectIds(env.ROOM)).map(String)).not.toContain(id);
  });
});

describe("what a room keeps", () => {
  it("is its own counters and alarm, never a token, a hash or a payload", async () => {
    const k = await newRoomKeys();
    const caller = await open(k, "caller");
    const host = await open(k, "host");
    caller.ws.send(new TextEncoder().encode("canary-payload").buffer as ArrayBuffer);
    expect(await host.next()).toBe("canary-payload");
    const st = await roomState(k);
    expect(st.stored).toEqual(["stay"]);
    expect(st.alarm).not.toBeNull();
    const kept = await runInDurableObject(roomStub(k), async (_i, s) => JSON.stringify([...(await s.storage.list())]));
    const ledger = await runInDurableObject(ledgerStub(), (_i, s) =>
      JSON.stringify(["meta", "channels", "lend_rate"].map((t) => s.storage.sql.exec(`SELECT * FROM ${t}`).toArray())),
    );
    for (const secret of ["canary-payload", ...Object.values(k.token), ...Object.values(k.hash)]) {
      expect(st.attachments + kept + ledger).not.toContain(secret);
    }
    expect(ledger).toContain(k.name); // the scan looks at the right place
  });

  it("is deleted with its alarm when the room empties, and not when a new stay begins at once", async () => {
    const k = await newRoomKeys();
    const c1 = await open(k, "caller");
    c1.close();
    await c1.waitClosed();
    await eventually(async () => (await status()).active_channels === 0);
    expect(await roomState(k)).toEqual({ stored: [], alarm: null, attachments: "[]" });

    for (let i = 0; i < 10; i++) {
      const c = await open(k, "caller");
      c.close(); // no wait: the next join races the end of this stay
    }
    const c2 = await open(k, "caller");
    const st = await roomState(k);
    expect([st.stored, st.alarm !== null]).toEqual([["stay"], true]);
    expect((await ledgerRows()).map((r) => [r.key, r.active])).toEqual([[`/room/${k.name}`, 1]]);
    c2.close();
  });
});

describe("the ledger's generation", () => {
  it("keeps a late release of an ended stay off the next one", async () => {
    const k = await newRoomKeys();
    const c1 = await open(k, "caller");
    const first = (await ledgerRows())[0]!;
    c1.close();
    await eventually(async () => (await ledgerRows()).length === 0);
    // The object is gone from memory too: nothing of the first stay is left.
    await evictDurableObject(roomStub(k));
    await open(k, "caller");
    const second = (await ledgerRows())[0]!;
    expect(second.gen).toBeGreaterThan(first.gen);
    await runInDurableObject(ledgerStub(), (inst) => {
      (inst as unknown as { releaseChannel(k: string, g: number): void }).releaseChannel(first.key, first.gen);
    });
    expect(await ledgerRows()).toEqual([second]);
    expect((await status()).active_channels).toBe(1);
  });
});

describe("hibernation and lost sockets", () => {
  it("keeps the seats, the stay and its counters", async () => {
    const k = await newRoomKeys();
    const caller = await open(k, "caller");
    const host = await open(k, "host");
    const cap = table.limits.max_messages;
    const send = (n: number) => {
      for (let i = 0; i < n; i++) caller.ws.send(new Uint8Array([i]).buffer);
    };
    send(256); // four whole reservations, so the eviction spends nothing more
    await eventually(async () => host.received === 256);
    const gen = (await ledgerRows())[0]!.gen;
    await evictDurableObject(roomStub(k), { webSockets: "hibernate" });
    send(cap - 256);
    await eventually(async () => host.received === cap);
    expect((await ledgerRows())[0]!.gen).toBe(gen);
    expect(host.closed).toBe(false);
    send(1);
    await host.waitClosed();
    expect([host.received, host.closeCode, host.closeReason]).toEqual([cap, 1008, "room message cap reached"]);
  });

  it("never passes the cap when the sender left before an eviction", async () => {
    const k = await newRoomKeys();
    const host = await open(k, "host");
    const c1 = await open(k, "caller");
    for (let i = 0; i < 200; i++) c1.ws.send(new Uint8Array([1]).buffer);
    await eventually(async () => host.received === 200);
    c1.close();
    await c1.waitClosed();
    await evictDurableObject(roomStub(k), { webSockets: "hibernate" });
    const c2 = await open(k, "caller");
    for (let i = 0; i < 101; i++) c2.ws.send(new Uint8Array([1]).buffer);
    await c2.waitClosed();
    await host.waitClosed();
    expect([c2.closeReason, host.closeReason]).toEqual(["room message cap reached", "room message cap reached"]);
    // 256 were reserved for the 200; the eviction spent the other 56.
    expect(host.received).toBe(table.limits.max_messages - 56);
  });

  it("cleans up from the alarm after sockets that vanished without an event", async () => {
    const k = await newRoomKeys();
    const caller = await open(k, "caller");
    await evictDurableObject(roomStub(k), { webSockets: "close" });
    await caller.waitClosed();
    expect((await status()).active_channels).toBe(1);
    expect(await runDurableObjectAlarm(roomStub(k))).toBe(true);
    expect((await status()).active_channels).toBe(0);
    expect(await roomState(k)).toEqual({ stored: [], alarm: null, attachments: "[]" });
  });

  it("goes on past an alarm that finds the room in use", async () => {
    const k = await newRoomKeys();
    const caller = await open(k, "caller");
    expect(await runDurableObjectAlarm(roomStub(k))).toBe(true);
    expect((await roomState(k)).alarm).not.toBeNull();
    expect(caller.closed).toBe(false);
  });
});

describe("a stay only one role ever joined", () => {
  const UNPAIRED = [1008, "peer did not join in time"];

  it("ends after an eviction too, and leaves nothing behind", async () => {
    const k = await newRoomKeys();
    const seats = [await open(k, "host"), await open(k, "host", "bulk")];
    await evictDurableObject(roomStub(k), { webSockets: "hibernate" });
    // The object's own alarm wakes it.
    for (const p of seats) {
      await p.waitClosed(table.limits.max_unpaired_sec * 1000 + 3000);
      expect([p.closeCode, p.closeReason]).toEqual(UNPAIRED);
    }
    await eventually(async () => (await ledgerRows()).length === 0);
    expect(await roomState(k)).toEqual({ stored: [], alarm: null, attachments: "[]" });
  });

  it("does not start its time over when the role joins again", async () => {
    const k = await newRoomKeys();
    const began = Date.now();
    await open(k, "caller");
    await new Promise((r) => setTimeout(r, 1500));
    const again = await open(k, "caller");
    await again.waitClosed(table.limits.max_unpaired_sec * 1000);
    expect([again.closeCode, again.closeReason]).toEqual(UNPAIRED);
    expect(Date.now() - began).toBeLessThan(table.limits.max_unpaired_sec * 1000 + 1400);
  });

  it("is not a stay whose other role left, also after an eviction", async () => {
    const k = await newRoomKeys();
    const began = Date.now();
    const caller = await open(k, "caller");
    const host = await open(k, "host", "bulk");
    host.close();
    await host.waitClosed();
    await evictDurableObject(roomStub(k), { webSockets: "hibernate" });
    await caller.waitClosed(table.limits.max_lifetime_sec * 1000 + 3000);
    expect([caller.closeCode, caller.closeReason]).toEqual([1008, "room lifetime reached"]);
    expect(Date.now() - began).toBeGreaterThanOrEqual(table.limits.max_lifetime_sec * 1000 - 100);
  }, 15_000);
});

describe("configured limits", () => {
  it("default to the Go broker's", () => {
    expect(roomLimitsFrom({} as Env)).toEqual({ maxLifetimeMs: 4 * 3600_000, maxUnpairedMs: 60_000, maxMessages: 1_500_000, maxBytes: 4 * 1024 ** 3 });
  });
});
