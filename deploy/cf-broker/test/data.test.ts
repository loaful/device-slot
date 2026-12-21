import { env, evictDurableObject, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import {
  dataLimitsFrom,
  DEFAULT_LEND_PAIRED_GRACE_SEC,
  DEFAULT_RENDEZVOUS_TIMEOUT_SEC,
  type Env,
  lendPairedGraceMsFrom,
  MAX_LEND_PAIRED_GRACE_SEC,
} from "../src/config";
import {
  type ChannelBudget,
  MAX_RESERVE_BYTES,
  MAX_RESERVE_FRAMES,
  planForwardReservation,
  reserveChunkSize,
} from "../src/data";
import { BASE, eventually, ledgerStub, Peer, status } from "./helpers";

// vitest.config.ts runs this suite with small caps: MAX_ACTIVE_CHANNELS=4,
// MAX_PENDING_RENDEZVOUS=2, RENDEZVOUS_TIMEOUT_SEC=1, DATA_MAX_FRAMES=64,
// DATA_MAX_BYTES=1048576.

const UPGRADE = { Upgrade: "websocket", Connection: "Upgrade" };

/** Opens a data socket directly on its DataChannel, past the Worker's admission check. */
async function openDirect(lease: string, channel: string, role: string): Promise<Peer> {
  const key = encodeURIComponent(`${lease}/${channel}`);
  const r = await dataStub(lease, channel).fetch(`https://data.internal/v1/data?key=${key}&role=${role}`, { headers: UPGRADE });
  return new Peer(r.webSocket!);
}

type ChannelRow = {
  key: string;
  gen: number;
  active: number;
  expires_ms: number;
};

async function channelRows(): Promise<ChannelRow[]> {
  return runInDurableObject(ledgerStub(), (_i, state) => state.storage.sql.exec<ChannelRow>("SELECT * FROM channels").toArray());
}

interface LedgerRPC {
  reserveChannel(k: string, g: number, e: number): boolean;
  activateChannel(k: string, g: number, e: number): boolean;
  renewChannel(k: string, g: number, e: number): boolean;
  releaseChannel(k: string, g: number): void;
}

async function fillActive(n: number): Promise<void> {
  await runInDurableObject(ledgerStub(), (_i, state) => {
    for (let i = 0; i < n; i++) {
      state.storage.sql.exec("INSERT INTO channels VALUES (?, 1, 1, ?)", `fill-${i}/c0`, Date.now() + 3600_000);
    }
  });
}

function dataPath(lease: string, channel: string, role: string): string {
  return `/v1/data?lease_id=${encodeURIComponent(lease)}&channel=${encodeURIComponent(channel)}&role=${role}`;
}

function dataStub(lease: string, channel: string): DurableObjectStub {
  return env.DATA.get(env.DATA.idFromName(`${lease}/${channel}`));
}

async function pair(lease: string, channel = "c0"): Promise<{ host: Peer; caller: Peer }> {
  const host = await Peer.open(dataPath(lease, channel, "host"));
  const caller = await Peer.open(dataPath(lease, channel, "caller"));
  return { host, caller };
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

describe("/v1/data admission", () => {
  it("rejects invalid queries with the Go broker's 400", async () => {
    for (const q of ["lease_id=a&channel=b&role=admin", "lease_id=a/b&channel=b&role=host", "channel=b&role=host"]) {
      const r = await SELF.fetch(`${BASE}/v1/data?${q}`, { headers: { Upgrade: "websocket", Connection: "Upgrade" } });
      expect(r.status, q).toBe(400);
      expect(await r.text()).toBe('{"code":"invalid_input","error":"invalid lease_id, channel, or role","ok":false}\n');
    }
  });

  it("caps active channels with a pre-upgrade 429", async () => {
    const pairs = [];
    for (let i = 0; i < 4; i++) pairs.push(await pair(`sl-cap-${i}`));
    await eventually(async () => (await status()).active_channels === 4);
    const r = await SELF.fetch(`${BASE}${dataPath("sl-cap-x", "c0", "host")}`, {
      headers: { Upgrade: "websocket", Connection: "Upgrade" },
    });
    expect(r.status).toBe(429);
    expect(await r.json()).toEqual({ ok: false, code: "resource_locked", error: "broker active data channel limit reached" });
    pairs[0]!.host.close();
    await eventually(async () => (await status()).active_channels === 3);
  });

  it("refuses a first socket beyond MAX_PENDING_RENDEZVOUS after the upgrade", async () => {
    const a = await Peer.open(dataPath("sl-pend-a", "c0", "host"));
    const b = await Peer.open(dataPath("sl-pend-b", "c0", "host"));
    const c = await Peer.open(dataPath("sl-pend-c", "c0", "host"));
    await c.waitClosed();
    expect([c.closeCode, c.closeReason]).toEqual([1013, "broker pending rendezvous limit reached"]);
    expect(a.closed || b.closed).toBe(false);
  });

  it("forwards nothing until the active slot is granted", async () => {
    const caller = await Peer.open(dataPath("sl-grant", "c0", "caller"));
    caller.ws.send("held before pairing");
    // The cap fills after this pair passed the Worker's pre-upgrade check.
    await fillActive(4);
    const host = await openDirect("sl-grant", "c0", "host");
    await host.waitClosed();
    await caller.waitClosed();
    expect(host.received).toBe(0);
    expect([host.closeCode, host.closeReason]).toEqual([1013, "broker active data channel limit reached"]);
    expect((await status()).active_channels).toBe(4);
    expect((await channelRows()).filter((r) => r.key === "sl-grant/c0")).toEqual([]);
  });

  it("ignores reservation calls from an ended pairing attempt", async () => {
    await runInDurableObject(ledgerStub(), (inst, state) => {
      const ledger = inst as unknown as LedgerRPC;
      const rows = () => state.storage.sql.exec("SELECT key, gen, active FROM channels").toArray();
      const far = Date.now() + 60_000;
      expect(ledger.reserveChannel("k/c", 1, far)).toBe(true);
      ledger.releaseChannel("k/c", 1);
      // An activation that arrives after the attempt's release cannot revive it.
      expect(ledger.activateChannel("k/c", 1, far)).toBe(false);
      expect(rows()).toEqual([]);

      // A newer attempt holds the key: stale calls from the older one change nothing.
      expect(ledger.reserveChannel("k/c", 3, far)).toBe(true);
      expect(ledger.activateChannel("k/c", 3, far)).toBe(true);
      expect(ledger.reserveChannel("k/c", 2, far)).toBe(false);
      ledger.releaseChannel("k/c", 2);
      expect(ledger.renewChannel("k/c", 2, far)).toBe(false);
      expect(ledger.activateChannel("k/c", 2, far)).toBe(false);
      expect(rows()).toEqual([{ key: "k/c", gen: 3, active: 1 }]);

      // A newer attempt replaces a row an ended attempt failed to release.
      expect(ledger.reserveChannel("k/c", 4, far)).toBe(true);
      expect(rows()).toEqual([{ key: "k/c", gen: 4, active: 0 }]);

      // An expired pending reservation cannot be activated.
      expect(ledger.reserveChannel("k/x", 1, Date.now() - 1)).toBe(true);
      expect(ledger.activateChannel("k/x", 1, far)).toBe(false);
    });
  });

  it("renews only a live, unexpired reservation of the same attempt", async () => {
    await runInDurableObject(ledgerStub(), (inst, state) => {
      const ledger = inst as unknown as LedgerRPC;
      const far = Date.now() + 60_000;
      expect(ledger.reserveChannel("r/c", 1, far)).toBe(true);
      expect(ledger.renewChannel("r/c", 1, far)).toBe(false); // still pending
      expect(ledger.activateChannel("r/c", 1, far)).toBe(true);
      expect(ledger.renewChannel("r/c", 1, far + 1)).toBe(true);
      state.storage.sql.exec("UPDATE channels SET expires_ms = ?", Date.now() - 1);
      expect(ledger.renewChannel("r/c", 1, far)).toBe(false); // lapsed: its slot may be someone else's
      ledger.releaseChannel("r/c", 1);
      expect(ledger.renewChannel("r/c", 1, far)).toBe(false); // released: never re-created
      expect(state.storage.sql.exec("SELECT * FROM channels").toArray()).toEqual([]);
    });
  });

  it("numbers each pairing attempt on a key above the previous one", async () => {
    const first = await pair("sl-gen");
    await eventually(async () => (await channelRows()).some((r) => r.key === "sl-gen/c0" && r.active === 1));
    const g1 = (await channelRows()).find((r) => r.key === "sl-gen/c0")!.gen;
    first.caller.close();
    await first.host.waitClosed();
    await pair("sl-gen");
    await eventually(async () => (await channelRows()).some((r) => r.key === "sl-gen/c0" && r.active === 1));
    expect((await channelRows()).find((r) => r.key === "sl-gen/c0")!.gen).toBeGreaterThan(g1);
  });
});

describe("/v1/data splice", () => {
  it("forwards binary and text frames both ways, byte-for-byte", async () => {
    const { host, caller } = await pair("sl-1");
    const got = nextRaw(host);
    caller.ws.send(bin(0, 1, 2, 255));
    expect(new Uint8Array((await got) as ArrayBuffer)).toEqual(new Uint8Array([0, 1, 2, 255]));
    const got2 = nextRaw(caller);
    host.ws.send("text-frame");
    expect(await got2).toBe("text-frame");
  });

  it("delivers frames sent before the partner connected", async () => {
    const caller = await Peer.open(dataPath("sl-early", "c0", "caller"));
    caller.ws.send(bin(9, 9));
    caller.ws.send("hello");
    const r = await SELF.fetch(`${BASE}${dataPath("sl-early", "c0", "host")}`, {
      headers: { Upgrade: "websocket", Connection: "Upgrade" },
    });
    const ws = r.webSocket!;
    ws.binaryType = "arraybuffer";
    const seen: (string | ArrayBuffer)[] = [];
    ws.addEventListener("message", (ev) => seen.push(ev.data as string | ArrayBuffer));
    ws.accept();
    await eventually(async () => seen.length === 2);
    expect(new Uint8Array(seen[0] as ArrayBuffer)).toEqual(new Uint8Array([9, 9]));
    expect(seen[1]).toBe("hello");
  });

  it("refuses a second socket of the same role and a third socket", async () => {
    const host = await Peer.open(dataPath("sl-dup", "c0", "host"));
    const dup = await Peer.open(dataPath("sl-dup", "c0", "host"));
    await dup.waitClosed();
    const caller = await Peer.open(dataPath("sl-dup", "c0", "caller"));
    const third = await Peer.open(dataPath("sl-dup", "c0", "caller"));
    await third.waitClosed();
    const got = nextRaw(host);
    caller.ws.send("still paired");
    expect(await got).toBe("still paired");
  });

  it("closes both sides when either side leaves, and releases the channel", async () => {
    const { host, caller } = await pair("sl-bye");
    await eventually(async () => (await status()).active_channels === 1);
    caller.close();
    await host.waitClosed();
    await eventually(async () => (await status()).active_channels === 0);
  });

  it("drops an unpaired socket after the rendezvous timeout", async () => {
    const lonely = await Peer.open(dataPath("sl-lonely", "c0", "host"));
    await lonely.waitClosed(4000);
    await eventually(async () => (await status()).active_channels === 0);
  });

  it("keeps splicing across hibernation", async () => {
    const { host, caller } = await pair("sl-hib");
    await evictDurableObject(dataStub("sl-hib", "c0"), { webSockets: "hibernate" });
    const got = nextRaw(host);
    caller.ws.send("after hibernation");
    expect(await got).toBe("after hibernation");
  });

  it("closes both sides on an oversized frame", async () => {
    const { host, caller } = await pair("sl-big");
    caller.ws.send(new Uint8Array(512 * 1024 + 1).buffer);
    await host.waitClosed();
    await caller.waitClosed();
    expect(caller.closeCode).toBe(1009);
  });
});

describe("Free-tier guardrails", () => {
  it("cuts a runaway stream at DATA_MAX_FRAMES", async () => {
    const { host, caller } = await pair("sl-frames");
    for (let i = 0; i < 70; i++) caller.ws.send(bin(i));
    await host.waitClosed();
    expect(host.received).toBe(64);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel frame cap reached"]);
  });

  it("counts frames held before pairing against DATA_MAX_FRAMES", async () => {
    const caller = await Peer.open(dataPath("sl-early-cap", "c0", "caller"));
    for (let i = 0; i < 65; i++) caller.ws.send(bin(i));
    await new Promise((r) => setTimeout(r, 100));
    const host = await Peer.open(dataPath("sl-early-cap", "c0", "host"));
    await host.waitClosed();
    expect(host.received).toBe(64);
    expect(host.closeReason).toBe("data channel frame cap reached");
  });

  it("cuts a stream at DATA_MAX_BYTES", async () => {
    const { host, caller } = await pair("sl-bytes");
    const chunk = new Uint8Array(64 * 1024).buffer;
    for (let i = 0; i < 20; i++) caller.ws.send(chunk);
    await host.waitClosed();
    expect(host.received).toBe(16);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel byte cap reached"]);
  });

  it("checks the lifetime and idle limits on every frame, not only in the alarm", async () => {
    for (const [lease, field, reason] of [
      ["sl-late-life", "deadline", "data channel lifetime reached"],
      ["sl-late-idle", "last", "data channel idle timeout"],
    ] as const) {
      const { host, caller } = await pair(lease);
      await runInDurableObject(dataStub(lease, "c0"), (_i, state) => {
        for (const ws of state.getWebSockets()) {
          const a = ws.deserializeAttachment() as Record<string, number>;
          ws.serializeAttachment({ ...a, [field]: field === "deadline" ? Date.now() - 1 : Date.now() - 2 * 3600_000 });
        }
      });
      caller.ws.send("after the limit");
      await host.waitClosed();
      expect(host.received, lease).toBe(0);
      expect(host.closeReason).toBe(reason);
    }
  });

  it("releases the active slot from the alarm when the object lost its sockets", async () => {
    const { host, caller } = await pair("sl-evicted");
    await eventually(async () => (await status()).active_channels === 1);
    const stub = dataStub("sl-evicted", "c0");
    await evictDurableObject(stub, { webSockets: "close" });
    await host.waitClosed();
    await caller.waitClosed();
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    await eventually(async () => (await status()).active_channels === 0);
  });

  it("closes a pair whose reservation lapsed, from the alarm or on its next frame", async () => {
    const a = await pair("sl-lapse-a");
    await eventually(async () => (await status()).active_channels === 1);
    await runInDurableObject(ledgerStub(), (_i, state) => {
      state.storage.sql.exec("UPDATE channels SET expires_ms = ?", Date.now() - 1);
    });
    expect(await runDurableObjectAlarm(dataStub("sl-lapse-a", "c0"))).toBe(true);
    await a.host.waitClosed();
    expect(a.host.closeReason).toBe("data channel reservation lapsed");

    const b = await pair("sl-lapse-b");
    await runInDurableObject(dataStub("sl-lapse-b", "c0"), (_i, state) => {
      for (const ws of state.getWebSockets()) {
        ws.serializeAttachment({ ...(ws.deserializeAttachment() as object), reservedUntil: Date.now() - 1 });
      }
    });
    b.caller.ws.send("uncounted");
    await b.host.waitClosed();
    expect(b.host.received).toBe(0);
    expect(b.host.closeReason).toBe("data channel reservation lapsed");
  });

  it("renews a live channel's reservation from the alarm", async () => {
    const { host, caller } = await pair("sl-renew");
    await eventually(async () => (await channelRows()).some((r) => r.active === 1));
    await runInDurableObject(ledgerStub(), (_i, state) => {
      state.storage.sql.exec("UPDATE channels SET expires_ms = ?", Date.now() + 1000);
    });
    expect(await runDurableObjectAlarm(dataStub("sl-renew", "c0"))).toBe(true);
    expect((await channelRows())[0]!.expires_ms).toBeGreaterThan(Date.now() + 3600_000);
    const got = nextRaw(host);
    caller.ws.send("still spliced");
    expect(await got).toBe("still spliced");
  });

  it("closes an idle channel from its alarm", async () => {
    const { host } = await pair("sl-idle");
    const stub = dataStub("sl-idle", "c0");
    await runInDurableObject(stub, (_i, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as { last: number };
        ws.serializeAttachment({ ...a, last: Date.now() - 2 * 3600_000 });
      }
    });
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    await host.waitClosed();
    expect(host.closeReason).toBe("data channel idle timeout");
  });

  it("closes a channel at its lifetime deadline even while busy", async () => {
    const { host, caller } = await pair("sl-life");
    const stub = dataStub("sl-life", "c0");
    caller.ws.send("busy");
    await nextRaw(host);
    await runInDurableObject(stub, (_i, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as { deadline: number };
        ws.serializeAttachment({ ...a, deadline: Date.now() - 1 });
      }
    });
    expect(await runDurableObjectAlarm(stub)).toBe(true);
    await host.waitClosed();
    expect(host.closeReason).toBe("data channel lifetime reached");
  });
});

async function persistedTotals(lease: string, channel: string): Promise<{ bytes: number; frames: number; last: number; phases: string[] }> {
  return runInDurableObject(dataStub(lease, channel), (_i, state) => {
    let bytes = 0;
    let frames = 0;
    let last = 0;
    const phases: string[] = [];
    for (const ws of state.getWebSockets()) {
      const a = ws.deserializeAttachment() as { bytes: number; frames: number; last: number; phase: string } | null;
      if (!a) continue;
      bytes += a.bytes;
      frames += a.frames;
      if (a.last > last) last = a.last;
      phases.push(a.phase);
    }
    return { bytes, frames, last, phases };
  });
}

describe("config defaults", () => {
  it("defaults RENDEZVOUS_TIMEOUT_SEC to 20 s and honors valid overrides", () => {
    expect(DEFAULT_RENDEZVOUS_TIMEOUT_SEC).toBe(20);
    expect(dataLimitsFrom({} as Env).rendezvousMs).toBe(20_000);
    expect(dataLimitsFrom({ RENDEZVOUS_TIMEOUT_SEC: "7" } as Env).rendezvousMs).toBe(7_000);
    expect(dataLimitsFrom({ RENDEZVOUS_TIMEOUT_SEC: "0" } as Env).rendezvousMs).toBe(20_000);
    expect(dataLimitsFrom({ RENDEZVOUS_TIMEOUT_SEC: "-5" } as Env).rendezvousMs).toBe(20_000);
    expect(dataLimitsFrom({ RENDEZVOUS_TIMEOUT_SEC: "not-a-number" } as Env).rendezvousMs).toBe(20_000);
  });

  it("defaults LEND_PAIRED_GRACE_SEC to 35 s, validates positive integers, and clamps to upper bound", () => {
    expect(DEFAULT_LEND_PAIRED_GRACE_SEC).toBe(35);
    expect(MAX_LEND_PAIRED_GRACE_SEC).toBe(300);
    expect(lendPairedGraceMsFrom({} as Env)).toBe(35_000);
    expect(dataLimitsFrom({} as Env).lendPairedGraceMs).toBe(35_000);

    // Valid positive overrides within bound.
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: "1" } as Env).lendPairedGraceMs).toBe(1_000);
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: "15" } as Env).lendPairedGraceMs).toBe(15_000);
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: " 60 " } as Env).lendPairedGraceMs).toBe(60_000);
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: String(MAX_LEND_PAIRED_GRACE_SEC) } as Env).lendPairedGraceMs).toBe(
      MAX_LEND_PAIRED_GRACE_SEC * 1000,
    );

    // Non-positive, empty, fractional, or non-numeric values fall back to default 35 s.
    for (const bad of ["", "   ", "0", "-1", "-35", "3.5", "not-a-number", "Infinity"]) {
      expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: bad } as Env).lendPairedGraceMs, bad).toBe(35_000);
    }

    // Oversized values clamp to MAX_LEND_PAIRED_GRACE_SEC.
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: String(MAX_LEND_PAIRED_GRACE_SEC + 1) } as Env).lendPairedGraceMs).toBe(
      MAX_LEND_PAIRED_GRACE_SEC * 1000,
    );
    expect(dataLimitsFrom({ LEND_PAIRED_GRACE_SEC: "999999" } as Env).lendPairedGraceMs).toBe(
      MAX_LEND_PAIRED_GRACE_SEC * 1000,
    );
  });
});

describe("dual-channel relay (channel=data and channel=ctl)", () => {
  it("supports concurrent data and ctl channels per lease with independent lifecycles and caps", async () => {
    const lease = "sl-dual-1";
    // Both channels can wait concurrently in rendezvous (MAX_PENDING_RENDEZVOUS=2).
    const dataHost = await Peer.open(dataPath(lease, "data", "host"));
    const ctlHost = await Peer.open(dataPath(lease, "ctl", "host"));
    await eventually(
      async () =>
        (await channelRows()).filter((r) => (r.key === `${lease}/data` || r.key === `${lease}/ctl`) && r.active === 0)
          .length === 2,
    );

    const dataCaller = await Peer.open(dataPath(lease, "data", "caller"));
    const ctlCaller = await Peer.open(dataPath(lease, "ctl", "caller"));
    await eventually(async () => (await status()).active_channels === 2);

    const rows = await channelRows();
    expect(rows.map((r) => `${r.key}:${r.active}`).sort()).toEqual([`${lease}/ctl:1`, `${lease}/data:1`]);

    // Both channels splice independently in both directions.
    const gotData = nextRaw(dataHost);
    const gotCtl = nextRaw(ctlCaller);
    dataCaller.ws.send(bin(1, 2, 3));
    ctlHost.ws.send(bin(9, 8, 7));
    expect(new Uint8Array((await gotData) as ArrayBuffer)).toEqual(new Uint8Array([1, 2, 3]));
    expect(new Uint8Array((await gotCtl) as ArrayBuffer)).toEqual(new Uint8Array([9, 8, 7]));

    // Exhausting the frame cap on channel=data closes only data; ctl stays open and delivers terminal messages.
    for (let i = 0; i < 65; i++) dataCaller.ws.send(bin(i & 0xff));
    await dataHost.waitClosed();
    await dataCaller.waitClosed();
    expect([dataHost.closeCode, dataHost.closeReason]).toEqual([1008, "data channel frame cap reached"]);
    await eventually(async () => (await status()).active_channels === 1);

    const gotTerm = nextRaw(ctlCaller);
    ctlHost.ws.send("owner_revoked");
    expect(await gotTerm).toBe("owner_revoked");
    const gotAck = nextRaw(ctlHost);
    ctlCaller.ws.send("ack");
    expect(await gotAck).toBe("ack");

    ctlCaller.close();
    await ctlHost.waitClosed();
    await eventually(async () => (await status()).active_channels === 0);
  });
});

describe("eviction-safe reservation planner (unit)", () => {
  it("delivers up to exact tiny caps without eviction and reserves only remaining headroom near the cap", () => {
    for (const maxFrames of [1, 2, 3, 5, 7, 15, 16, 17, 35, 50, 65]) {
      const budget: ChannelBudget = { usedBytes: 0, reservedBytes: 0, usedFrames: 0, reservedFrames: 0 };
      for (let i = 0; i < maxFrames; i++) {
        const plan = planForwardReservation(budget, 1, 0, maxFrames);
        expect(plan.ok, `maxFrames=${maxFrames} i=${i}`).toBe(true);
        if (!plan.ok) break;
        budget.reservedBytes += plan.addBytes;
        budget.reservedFrames += plan.addFrames;
        budget.usedBytes += 1;
        budget.usedFrames += 1;
        expect(budget.reservedFrames).toBeLessThanOrEqual(maxFrames);
        expect(budget.usedFrames).toBeLessThanOrEqual(budget.reservedFrames);
      }
      expect(budget.usedFrames).toBe(maxFrames);
      expect(budget.reservedFrames).toBe(maxFrames);
      expect(planForwardReservation(budget, 1, 0, maxFrames)).toEqual({ ok: false, exceeded: "frames" });
    }

    for (const maxBytes of [1, 2, 5, 10, 17, 35, 50, 100]) {
      const budget: ChannelBudget = { usedBytes: 0, reservedBytes: 0, usedFrames: 0, reservedFrames: 0 };
      const step = Math.max(1, Math.floor(maxBytes / 3));
      let sent = 0;
      while (sent < maxBytes) {
        const size = Math.min(step, maxBytes - sent);
        const plan = planForwardReservation(budget, size, maxBytes, 0);
        expect(plan.ok, `maxBytes=${maxBytes} sent=${sent} size=${size}`).toBe(true);
        if (!plan.ok) break;
        budget.reservedBytes += plan.addBytes;
        budget.reservedFrames += plan.addFrames;
        budget.usedBytes += size;
        budget.usedFrames += 1;
        sent += size;
        expect(budget.reservedBytes).toBeLessThanOrEqual(maxBytes);
        expect(budget.usedBytes).toBeLessThanOrEqual(budget.reservedBytes);
      }
      expect(budget.usedBytes).toBe(maxBytes);
      expect(budget.reservedBytes).toBe(maxBytes);
      expect(planForwardReservation(budget, 1, maxBytes, 0)).toEqual({ ok: false, exceeded: "bytes" });
    }
  });

  it("never exceeds caps under eviction one frame before every checkpoint or repeated evictions", () => {
    const cases = [
      { maxBytes: 100, maxFrames: 50, frameSize: 3 },
      { maxBytes: 512, maxFrames: 35, frameSize: 17 },
      { maxBytes: 10, maxFrames: 5, frameSize: 3 },
      { maxBytes: 1024, maxFrames: 64, frameSize: 64 },
    ];
    for (const { maxBytes, maxFrames, frameSize } of cases) {
      for (const evictMode of ["before-checkpoint", "every-frame", "irregular"] as const) {
        const frameChunk = reserveChunkSize(maxFrames, MAX_RESERVE_FRAMES);
        const byteChunk = reserveChunkSize(maxBytes, MAX_RESERVE_BYTES);
        const budget: ChannelBudget = { usedBytes: 0, reservedBytes: 0, usedFrames: 0, reservedFrames: 0 };
        let actualBytes = 0;
        let actualFrames = 0;

        for (let step = 0; step < maxFrames + 5; step++) {
          const plan = planForwardReservation(budget, frameSize, maxBytes, maxFrames);
          if (!plan.ok) {
            break;
          }
          budget.reservedBytes += plan.addBytes;
          budget.reservedFrames += plan.addFrames;
          budget.usedBytes += frameSize;
          budget.usedFrames += 1;
          actualBytes += frameSize;
          actualFrames += 1;

          expect(actualBytes).toBeLessThanOrEqual(budget.reservedBytes);
          expect(actualFrames).toBeLessThanOrEqual(budget.reservedFrames);
          expect(budget.reservedBytes).toBeLessThanOrEqual(maxBytes);
          expect(budget.reservedFrames).toBeLessThanOrEqual(maxFrames);

          const remainingFramesInChunk = budget.reservedFrames - budget.usedFrames;
          const remainingBytesInChunk = budget.reservedBytes - budget.usedBytes;
          const shouldEvict =
            evictMode === "every-frame" ||
            (evictMode === "before-checkpoint" &&
              ((frameChunk > 1 && remainingFramesInChunk === 1) ||
                (byteChunk > frameSize && remainingBytesInChunk > 0 && remainingBytesInChunk < frameSize))) ||
            (evictMode === "irregular" && step % 3 === 1);

          if (shouldEvict) {
            // Cold start / eviction wake: unspent reservation is treated as spent.
            budget.usedBytes = budget.reservedBytes;
            budget.usedFrames = budget.reservedFrames;
          }
        }
        expect(actualBytes).toBeLessThanOrEqual(maxBytes);
        expect(actualFrames).toBeLessThanOrEqual(maxFrames);
      }
    }
  });

  it("handles 0-byte frames, frames larger than chunk size, and disabled caps", () => {
    // 0-byte frames allowed even at exact byte cap as long as frame cap permits.
    const atByteCap: ChannelBudget = { usedBytes: 10, reservedBytes: 10, usedFrames: 2, reservedFrames: 2 };
    expect(planForwardReservation(atByteCap, 0, 10, 5)).toEqual({ ok: true, addBytes: 0, addFrames: 1 });

    // Frame larger than byte chunk reserves exact frame size without exceeding cap.
    const empty: ChannelBudget = { usedBytes: 0, reservedBytes: 0, usedFrames: 0, reservedFrames: 0 };
    const bigPlan = planForwardReservation(empty, 50, 100, 100);
    expect(bigPlan).toEqual({ ok: true, addBytes: 50, addFrames: 6 });

    // Disabled caps (0) still plan bounded reservations without rejecting:
    // small frames scale to bytes * frameChunk; large frames clamp to MAX_RESERVE_BYTES.
    expect(planForwardReservation(empty, 128, 0, 0)).toEqual({
      ok: true,
      addBytes: 128 * MAX_RESERVE_FRAMES,
      addFrames: MAX_RESERVE_FRAMES,
    });
    expect(planForwardReservation(empty, 128 * 1024, 0, 0)).toEqual({
      ok: true,
      addBytes: MAX_RESERVE_BYTES,
      addFrames: MAX_RESERVE_FRAMES,
    });
  });

  it("keeps a hibernating ctl channel within default production byte and frame caps over 4 hours", () => {
    // Production defaults: 1 GiB bytes, 200,000 frames. Simulate 100 B challenge +
    // 100 B ack every 10 s for 4 h (1,440 cycles) with a DO eviction every cycle.
    const maxBytes = 1024 * 1024 * 1024;
    const maxFrames = 200_000;
    const budget: ChannelBudget = { usedBytes: 0, reservedBytes: 0, usedFrames: 0, reservedFrames: 0 };
    for (let cycle = 0; cycle < 1440; cycle++) {
      for (let f = 0; f < 2; f++) {
        const plan = planForwardReservation(budget, 100, maxBytes, maxFrames);
        expect(plan.ok, `cycle=${cycle} f=${f}`).toBe(true);
        if (!plan.ok) break;
        budget.reservedBytes += plan.addBytes;
        budget.reservedFrames += plan.addFrames;
        budget.usedBytes += 100;
        budget.usedFrames += 1;
      }
      // Evict after each 10 s challenge/ack pair.
      budget.usedBytes = budget.reservedBytes;
      budget.usedFrames = budget.reservedFrames;
    }
    expect(budget.reservedFrames).toBe(1440 * MAX_RESERVE_FRAMES);
    expect(budget.reservedFrames).toBeLessThan(maxFrames);
    expect(budget.reservedBytes).toBeLessThan(16 * 1024 * 1024);
  });
});

describe("eviction-safe attachment persistence on DataChannel DO", () => {
  it("enforces DATA_MAX_FRAMES across eviction one frame before every checkpoint", async () => {
    // DATA_MAX_FRAMES=64 -> frameChunk=4. Evicting after 3 frames (1 frame before
    // each 4-frame checkpoint) burns 1 unspent frame per chunk: 16 * 3 = 48 frames
    // delivered, persisted reaches 64, and frame 49 closes with frame cap reached.
    const lease = "sl-evict-fchk";
    const { host, caller } = await pair(lease);
    const stub = dataStub(lease, "c0");

    let sent = 0;
    for (let round = 0; round < 16; round++) {
      for (let j = 0; j < 3; j++) {
        const got = nextRaw(host);
        caller.ws.send(bin(round, j));
        await got;
        sent++;
      }
      const totals = await persistedTotals(lease, "c0");
      expect(totals.frames).toBe((round + 1) * 4);
      expect(totals.frames).toBeLessThanOrEqual(64);
      await evictDurableObject(stub, { webSockets: "hibernate" });
    }

    caller.ws.send(bin(99));
    await host.waitClosed();
    await caller.waitClosed();
    expect(sent).toBe(48);
    expect(host.received).toBe(48);
    expect(host.received).toBeLessThanOrEqual(64);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel frame cap reached"]);
  });

  it("enforces DATA_MAX_BYTES across eviction one frame before every byte checkpoint", async () => {
    // DATA_MAX_BYTES=1 MiB -> byteChunk=64 KiB. Sending 3 * 16 KiB = 48 KiB
    // (1 frame before the 64 KiB checkpoint) and evicting burns 16 KiB per round:
    // 16 rounds * 48 KiB = 768 KiB actual delivered, persisted = 1 MiB, next rejected.
    const lease = "sl-evict-bchk";
    const { host, caller } = await pair(lease);
    const stub = dataStub(lease, "c0");
    const chunk = new Uint8Array(16 * 1024).buffer;

    let actualBytes = 0;
    for (let round = 0; round < 16; round++) {
      for (let j = 0; j < 3; j++) {
        const got = nextRaw(host);
        caller.ws.send(chunk);
        await got;
        actualBytes += chunk.byteLength;
      }
      const totals = await persistedTotals(lease, "c0");
      expect(totals.bytes).toBe((round + 1) * 64 * 1024);
      expect(totals.bytes).toBeLessThanOrEqual(1024 * 1024);
      await evictDurableObject(stub, { webSockets: "hibernate" });
    }

    caller.ws.send(chunk);
    await host.waitClosed();
    await caller.waitClosed();
    expect(actualBytes).toBe(16 * 48 * 1024);
    expect(actualBytes).toBeLessThanOrEqual(1024 * 1024);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel byte cap reached"]);
  });

  it("holds caps under repeated evictions after every frame and across irregular bursts", async () => {
    // 1) Evicting after every single frame burns 3 unspent frames per 4-frame chunk:
    //    16 frames delivered (persisted = 64), 17th rejected.
    const lease = "sl-evict-each";
    const { host, caller } = await pair(lease);
    const stub = dataStub(lease, "c0");

    for (let i = 0; i < 16; i++) {
      const got = nextRaw(host);
      caller.ws.send(bin(i));
      await got;
      await evictDurableObject(stub, { webSockets: "hibernate" });
    }

    caller.ws.send(bin(255));
    await host.waitClosed();
    expect(host.received).toBe(16);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel frame cap reached"]);

    // 2) Irregular burst sizes across repeated evictions: actual <= persisted <= 64 always holds.
    const lease2 = "sl-evict-irreg";
    const p2 = await pair(lease2);
    const stub2 = dataStub(lease2, "c0");
    const bursts = [1, 4, 2, 5, 3, 1, 6, 2, 3, 4, 2, 5, 3, 4];
    let sent = 0;
    let closed = false;
    for (const burst of bursts) {
      for (let j = 0; j < burst; j++) {
        p2.caller.ws.send(bin(sent & 0xff));
        const res = await p2.host.next(1000);
        if (res === null) {
          closed = true;
          break;
        }
        sent++;
      }
      if (closed) break;
      const totals = await persistedTotals(lease2, "c0");
      expect(sent).toBeLessThanOrEqual(totals.frames);
      expect(totals.frames).toBeLessThanOrEqual(64);
      await evictDurableObject(stub2, { webSockets: "hibernate" });
    }
    if (!closed) {
      for (let i = 0; i < 64 && !p2.host.closed; i++) {
        p2.caller.ws.send(bin(i));
        const res = await p2.host.next(1000);
        if (res === null) break;
        sent++;
      }
    }
    await p2.host.waitClosed();
    expect(sent).toBe(p2.host.received);
    expect(p2.host.received).toBeLessThanOrEqual(64);
    expect([p2.host.closeCode, p2.host.closeReason]).toEqual([1008, "data channel frame cap reached"]);
  });

  it("reserves only remaining headroom near DATA_MAX_BYTES and DATA_MAX_FRAMES without false rejections", async () => {
    // 1) Non-chunk-multiple transfer on an untouched DO: 70,000 B + 14 * 65,536 B + 61,072 B = 1,048,576 B exact.
    const lease1 = "sl-headroom-bytes";
    const p1 = await pair(lease1);
    const first = new Uint8Array(70_000).buffer;
    const mid = new Uint8Array(65_536).buffer;
    const tail = new Uint8Array(1024 * 1024 - 70_000 - 14 * 65_536).buffer; // 61,072 B (< 64 KiB chunk)
    expect(tail.byteLength).toBe(61_072);

    const gotFirst = nextRaw(p1.host);
    p1.caller.ws.send(first);
    await gotFirst;
    for (let i = 0; i < 14; i++) {
      const got = nextRaw(p1.host);
      p1.caller.ws.send(mid);
      await got;
    }
    const gotTail = nextRaw(p1.host);
    p1.caller.ws.send(tail);
    await gotTail;

    expect((await persistedTotals(lease1, "c0")).bytes).toBe(1024 * 1024);
    expect(p1.host.received).toBe(16);

    p1.caller.ws.send(bin(1));
    await p1.host.waitClosed();
    expect([p1.host.closeCode, p1.host.closeReason]).toEqual([1008, "data channel byte cap reached"]);

    // 2) Tiny remaining headroom (3 frames, 10 bytes) across eviction and alternating directions.
    const lease2 = "sl-headroom-tiny";
    const p2 = await pair(lease2);
    const stub2 = dataStub(lease2, "c0");
    await runInDurableObject(stub2, (_i, state) => {
      const ws = state.getWebSockets()[0]!;
      const a = ws.deserializeAttachment() as Record<string, unknown>;
      ws.serializeAttachment({ ...a, frames: 61, bytes: 1024 * 1024 - 10 });
    });
    await evictDurableObject(stub2, { webSockets: "hibernate" });

    const g1 = nextRaw(p2.host);
    p2.caller.ws.send(new Uint8Array(3).buffer);
    expect(((await g1) as ArrayBuffer).byteLength).toBe(3);

    const g2 = nextRaw(p2.caller);
    p2.host.ws.send(new Uint8Array(3).buffer);
    expect(((await g2) as ArrayBuffer).byteLength).toBe(3);

    const g3 = nextRaw(p2.host);
    p2.caller.ws.send(new Uint8Array(4).buffer);
    expect(((await g3) as ArrayBuffer).byteLength).toBe(4);

    const totals = await persistedTotals(lease2, "c0");
    expect(totals.bytes).toBe(1024 * 1024);
    expect(totals.frames).toBe(64);

    p2.host.ws.send(bin(0));
    await p2.caller.waitClosed();
    await p2.host.waitClosed();
    expect([p2.caller.closeCode, p2.caller.closeReason]).toEqual([1008, "data channel byte cap reached"]);
  });

  it("enforces paired bidirectional caps across alternating directions with and without evictions", async () => {
    // 1) Without eviction: alternating caller->host and host->caller reaches exact 64 frames (32 each).
    const p1 = await pair("sl-alt-exact");
    for (let i = 0; i < 64; i++) {
      if (i % 2 === 0) {
        const got = nextRaw(p1.host);
        p1.caller.ws.send(bin(i));
        await got;
      } else {
        const got = nextRaw(p1.caller);
        p1.host.ws.send(bin(i));
        await got;
      }
    }
    expect(p1.host.received).toBe(32);
    expect(p1.caller.received).toBe(32);
    p1.caller.ws.send(bin(99));
    await p1.host.waitClosed();
    await p1.caller.waitClosed();
    expect([p1.host.closeCode, p1.host.closeReason]).toEqual([1008, "data channel frame cap reached"]);

    // 2) Without eviction: alternating 64 KiB frames reaches exact 1 MiB (8 each direction).
    const p2 = await pair("sl-alt-bytes");
    const big = new Uint8Array(64 * 1024).buffer;
    for (let i = 0; i < 16; i++) {
      if (i % 2 === 0) {
        const got = nextRaw(p2.host);
        p2.caller.ws.send(big);
        await got;
      } else {
        const got = nextRaw(p2.caller);
        p2.host.ws.send(big);
        await got;
      }
    }
    expect(p2.host.received).toBe(8);
    expect(p2.caller.received).toBe(8);
    p2.host.ws.send(bin(1));
    await p2.caller.waitClosed();
    expect([p2.caller.closeCode, p2.caller.closeReason]).toEqual([1008, "data channel byte cap reached"]);

    // 3) Alternating directions WITH eviction one frame before every checkpoint.
    const lease3 = "sl-alt-evict";
    const p3 = await pair(lease3);
    const stub3 = dataStub(lease3, "c0");
    let seq = 0;
    for (let round = 0; round < 16; round++) {
      for (let j = 0; j < 3; j++) {
        if (seq % 2 === 0) {
          const got = nextRaw(p3.host);
          p3.caller.ws.send(bin(seq));
          await got;
        } else {
          const got = nextRaw(p3.caller);
          p3.host.ws.send(bin(seq));
          await got;
        }
        seq++;
      }
      await evictDurableObject(stub3, { webSockets: "hibernate" });
    }
    p3.host.ws.send(bin(250));
    await p3.caller.waitClosed();
    await p3.host.waitClosed();
    expect(p3.host.received + p3.caller.received).toBe(48);
    expect(p3.host.received).toBe(24);
    expect(p3.caller.received).toBe(24);
    expect([p3.caller.closeCode, p3.caller.closeReason]).toEqual([1008, "data channel frame cap reached"]);
  });

  it("quantizes persisted last-activity updates to <= 1 s and persists phase transitions immediately", async () => {
    const lease = "sl-quant-last";
    const { host, caller } = await pair(lease);

    // Frame 1 triggers initial reservation and persists `last`.
    const g1 = nextRaw(host);
    caller.ws.send("f1");
    await g1;
    const t1 = (await persistedTotals(lease, "c0")).last;

    // Frame 2 arrives within < 1 s and within reserved allowance; persisted `last` does not need to advance yet.
    const g2 = nextRaw(host);
    caller.ws.send("f2");
    await g2;
    const t2 = (await persistedTotals(lease, "c0")).last;
    expect(t2).toBe(t1);

    // After > 1 s, frame 3 still fits in the 4-frame reservation but advances persisted `last`.
    await new Promise((r) => setTimeout(r, 1050));
    const g3 = nextRaw(host);
    caller.ws.send("f3");
    await g3;
    const t3 = (await persistedTotals(lease, "c0")).last;
    expect(t3 - t1).toBeGreaterThanOrEqual(1000);

    // Closing persists phase="closed" immediately before eviction.
    caller.close();
    await host.waitClosed();
    const afterClose = await persistedTotals(lease, "c0");
    expect(afterClose.phases.every((p) => p === "closed")).toBe(true);
  });
});

describe("paired socket/attachment cache, batched storage writes, and pipelined firstData", () => {
  it("avoids per-frame deserializeAttachment in steady state and rehydrates cleanly across hibernation/eviction", async () => {
    // DATA_MAX_FRAMES=64 -> frameChunk=4.
    const lease = "sl-cache-hib";
    const { host, caller } = await pair(lease);
    const stub = dataStub(lease, "c0");

    // Frame 1 hydrates the paired cache and reserves the first 4-frame chunk.
    const g1 = nextRaw(host);
    caller.ws.send(bin(1));
    expect(new Uint8Array((await g1) as ArrayBuffer)).toEqual(new Uint8Array([1]));

    // Spy on DataChannel.att (deserializeAttachment) and DataChannel.setAtt (serializeAttachment).
    await runInDurableObject(stub, (inst) => {
      const dc = inst as unknown as {
        att: (ws: WebSocket) => unknown;
        setAtt: (ws: WebSocket, a: unknown) => void;
        __attCalls: number;
        __setAttCalls: number;
      };
      dc.__attCalls = 0;
      dc.__setAttCalls = 0;
      const origAtt = dc.att.bind(dc);
      const origSetAtt = dc.setAtt.bind(dc);
      dc.att = (ws: WebSocket) => {
        dc.__attCalls++;
        return origAtt(ws);
      };
      dc.setAtt = (ws: WebSocket, a: unknown) => {
        dc.__setAttCalls++;
        origSetAtt(ws, a);
      };
    });

    // Frames 2, 3, 4 (bidirectional within the 4-frame chunk): zero deserializeAttachment and zero serializeAttachment.
    const g2 = nextRaw(caller);
    host.ws.send(bin(2));
    expect(new Uint8Array((await g2) as ArrayBuffer)).toEqual(new Uint8Array([2]));

    const g3 = nextRaw(host);
    caller.ws.send(bin(3));
    expect(new Uint8Array((await g3) as ArrayBuffer)).toEqual(new Uint8Array([3]));

    const g4 = nextRaw(caller);
    host.ws.send(bin(4));
    expect(new Uint8Array((await g4) as ArrayBuffer)).toEqual(new Uint8Array([4]));

    const midCounts = await runInDurableObject(stub, (inst) => {
      const dc = inst as unknown as { __attCalls: number; __setAttCalls: number };
      return { attCalls: dc.__attCalls, setAttCalls: dc.__setAttCalls };
    });
    expect(midCounts).toEqual({ attCalls: 0, setAttCalls: 0 });

    // Frame 5 crosses the 4-frame boundary: still zero deserializeAttachment, exactly 1 chunk serializeAttachment.
    const g5 = nextRaw(host);
    caller.ws.send(bin(5));
    expect(new Uint8Array((await g5) as ArrayBuffer)).toEqual(new Uint8Array([5]));

    const chunkCounts = await runInDurableObject(stub, (inst) => {
      const dc = inst as unknown as { __attCalls: number; __setAttCalls: number };
      return { attCalls: dc.__attCalls, setAttCalls: dc.__setAttCalls };
    });
    expect(chunkCounts).toEqual({ attCalls: 0, setAttCalls: 1 });
    expect((await persistedTotals(lease, "c0")).frames).toBe(8);

    // Evict with hibernate after 5 delivered frames (3 unspent frames in the second chunk are treated as spent).
    await evictDurableObject(stub, { webSockets: "hibernate" });

    // First post-wake frame rehydrates on a fresh DataChannel instance and reserves frames 9..12 (persisted = 12).
    const g6 = nextRaw(caller);
    host.ws.send(bin(6));
    expect(new Uint8Array((await g6) as ArrayBuffer)).toEqual(new Uint8Array([6]));
    expect((await persistedTotals(lease, "c0")).frames).toBe(12);

    // Attach spy on the reconstructed instance and verify steady-state cache hits again post-wake.
    await runInDurableObject(stub, (inst) => {
      const dc = inst as unknown as {
        att: (ws: WebSocket) => unknown;
        __postWakeAttCalls: number;
      };
      dc.__postWakeAttCalls = 0;
      const origAtt = dc.att.bind(dc);
      dc.att = (ws: WebSocket) => {
        dc.__postWakeAttCalls++;
        return origAtt(ws);
      };
    });
    const g7 = nextRaw(host);
    caller.ws.send(bin(7));
    expect(new Uint8Array((await g7) as ArrayBuffer)).toEqual(new Uint8Array([7]));
    const postWakeAttCalls = await runInDurableObject(
      stub,
      (inst) => (inst as unknown as { __postWakeAttCalls: number }).__postWakeAttCalls,
    );
    expect(postWakeAttCalls).toBe(0);

    // Exhaust the remaining budget (8 consumed at eviction + 56 post-wake frames = 64 cap; 57th closes with 1008).
    // Two post-wake frames (g6, g7) already flowed; 54 more reach exact persisted cap 64.
    for (let i = 0; i < 54; i++) {
      if (i % 2 === 0) {
        const got = nextRaw(caller);
        host.ws.send(bin(i & 0xff));
        await got;
      } else {
        const got = nextRaw(host);
        caller.ws.send(bin(i & 0xff));
        await got;
      }
    }
    expect((await persistedTotals(lease, "c0")).frames).toBe(64);
    caller.ws.send(bin(255));
    await host.waitClosed();
    await caller.waitClosed();
    expect(host.received + caller.received).toBe(61); // 5 pre-eviction + 56 post-eviction
    expect([host.closeCode, host.closeReason]).toEqual([1008, "data channel frame cap reached"]);
  });

  it("invalidates paired cache across alarm renewal and across generation replacement on the same DO", async () => {
    const lease = "sl-cache-gen";
    const stub = dataStub(lease, "c0");
    const first = await pair(lease);
    await eventually(async () => (await channelRows()).some((r) => r.key === `${lease}/c0` && r.active === 1));
    const gen1 = (await channelRows()).find((r) => r.key === `${lease}/c0`)!.gen;

    // Hydrate paired cache on gen1.
    const g1 = nextRaw(first.host);
    first.caller.ws.send("gen1-msg1");
    expect(await g1).toBe("gen1-msg1");

    // Set socket attachments' reservedUntil into the past, then run alarm() to renew it in Ledger + attachments.
    // If alarm() failed to invalidate/update the paired cache, the next frame would falsely close 1013!
    await runInDurableObject(stub, (_inst, state) => {
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, reservedUntil: Date.now() - 1 });
      }
    });
    expect(await runDurableObjectAlarm(stub)).toBe(true);

    const g2 = nextRaw(first.caller);
    first.host.ws.send("gen1-after-renew");
    expect(await g2).toBe("gen1-after-renew");
    expect(first.host.closed || first.caller.closed).toBe(false);

    // Close gen1 and immediately open gen2 on the same warm DO (no eviction); paired cache must switch to gen2.
    first.caller.close();
    await first.host.waitClosed();
    await eventually(async () => (await status()).active_channels === 0);

    const secondPair = await pair(lease);
    await eventually(async () => (await channelRows()).some((r) => r.key === `${lease}/c0` && r.active === 1));
    const gen2 = (await channelRows()).find((r) => r.key === `${lease}/c0`)!.gen;
    expect(gen2).toBeGreaterThan(gen1);

    const g3 = nextRaw(secondPair.host);
    secondPair.caller.ws.send("gen2-msg");
    expect(await g3).toBe("gen2-msg");
    const g4 = nextRaw(secondPair.caller);
    secondPair.host.ws.send("gen2-reply");
    expect(await g4).toBe("gen2-reply");

    secondPair.host.close();
    await secondPair.caller.waitClosed();
  });

  it("batches LAST_GEN and CURRENT into a single atomic storage.put alongside setAlarm on data and lend pairing", async () => {
    // 1) /v1/data second() pairing: record storage.put calls when the second peer pairs.
    const lease = "sl-batch-put";
    const stub = dataStub(lease, "c0");
    const host = await Peer.open(dataPath(lease, "c0", "host"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `${lease}/c0` && r.active === 0));

    await runInDurableObject(stub, (inst, state) => {
      const dc = inst as unknown as { __putArgs: unknown[][] };
      dc.__putArgs = [];
      const origPut = state.storage.put.bind(state.storage) as (...args: unknown[]) => Promise<void>;
      (state.storage as unknown as { put: (...args: unknown[]) => Promise<void> }).put = (...args: unknown[]) => {
        dc.__putArgs.push(args);
        return origPut(...args);
      };
    });

    const caller = await Peer.open(dataPath(lease, "c0", "caller"));
    const recorded = await runInDurableObject(stub, async (inst, state) => {
      const dc = inst as unknown as { __putArgs: unknown[][] };
      return {
        putArgs: dc.__putArgs,
        lastGen: await state.storage.get<number>("last_gen"),
        current: await state.storage.get<{ key: string; gen: number; mode: string; deadline: number }>("current"),
        alarm: await state.storage.getAlarm(),
      };
    });

    // Exactly one batched multi-key storage.put({ last_gen, current }) during second().
    expect(recorded.putArgs).toHaveLength(1);
    expect(recorded.putArgs[0]).toHaveLength(1);
    expect(typeof recorded.putArgs[0]![0]).toBe("object");
    expect(recorded.current).toBeDefined();
    expect(recorded.lastGen).toBe(recorded.current!.gen);
    expect(recorded.current!.key).toBe(`${lease}/c0`);
    expect(recorded.current!.mode).toBe("data");
    expect(recorded.alarm).not.toBeNull();
    expect(recorded.alarm!).toBeGreaterThan(Date.now());

    host.close();
    await caller.waitClosed();

    // 2) /v1/lend firstLend() and pairLendHost(): verify batched persistence of last_gen, current, and alarm.
    const lendID = "a".repeat(32);
    const lendDO = env.DATA.get(env.DATA.idFromName(`/lend/${lendID}`));
    const exp = Math.floor(Date.now() / 1000) + 120;
    await runInDurableObject(lendDO, (inst, state) => {
      const dc = inst as unknown as { __lendPuts: unknown[][] };
      dc.__lendPuts = [];
      const origPut = state.storage.put.bind(state.storage) as (...args: unknown[]) => Promise<void>;
      (state.storage as unknown as { put: (...args: unknown[]) => Promise<void> }).put = (...args: unknown[]) => {
        dc.__lendPuts.push(args);
        return origPut(...args);
      };
    });

    const lendCaller = await Peer.open(`/v1/lend?id=${lendID}&role=caller&exp=${exp}`);
    const afterFirstLend = await runInDurableObject(lendDO, async (inst, state) => ({
      puts: (inst as unknown as { __lendPuts: unknown[][] }).__lendPuts.splice(0),
      lastGen: await state.storage.get<number>("last_gen"),
      current: await state.storage.get<{ key: string; gen: number; mode: string; deadline: number }>("current"),
      alarm: await state.storage.getAlarm(),
    }));
    expect(afterFirstLend.puts).toHaveLength(1);
    expect(afterFirstLend.puts[0]).toHaveLength(1);
    expect(afterFirstLend.lastGen).toBe(afterFirstLend.current?.gen);
    expect(afterFirstLend.current?.deadline).toBe(exp * 1000);
    expect(afterFirstLend.alarm).toBe(exp * 1000);

    const lendHost = await Peer.open(`/v1/lend?id=${lendID}&role=host`);
    const afterPairLend = await runInDurableObject(lendDO, async (inst, state) => ({
      puts: (inst as unknown as { __lendPuts: unknown[][] }).__lendPuts.splice(0),
      lastGen: await state.storage.get<number>("last_gen"),
      current: await state.storage.get<{ key: string; gen: number; mode: string; deadline: number }>("current"),
      alarm: await state.storage.getAlarm(),
    }));
    // pairLendHost performs 1 pre-activate CURRENT put + 1 final batched { last_gen, current } put.
    expect(afterPairLend.puts).toHaveLength(2);
    expect(afterPairLend.puts[1]).toHaveLength(1);
    expect(afterPairLend.lastGen).toBe(afterPairLend.current?.gen);
    expect(afterPairLend.current?.deadline).toBe(exp * 1000 + 3_000);
    expect(afterPairLend.alarm).toBe(exp * 1000 + 3_000);

    lendCaller.close();
    await lendHost.waitClosed();
  });

  it("pipelines firstData 101 upgrade and early frames ahead of slow reserveChannel", async () => {
    const lease1 = "sl-pipe-ok";
    const stub1 = dataStub(lease1, "c0");
    await runInDurableObject(stub1, (inst) => {
      const dc = inst as unknown as {
        reserve: (k: string, g: number, e: number) => Promise<boolean>;
        __reserveSettled: boolean;
      };
      dc.__reserveSettled = false;
      const origReserve = dc.reserve.bind(dc);
      dc.reserve = async (k: string, g: number, e: number) => {
        await new Promise((r) => setTimeout(r, 120));
        const res = await origReserve(k, g, e);
        dc.__reserveSettled = true;
        return res;
      };
    });

    const caller1 = await openDirect(lease1, "c0", "caller");
    const settledAtUpgrade = await runInDurableObject(
      stub1,
      (inst) => (inst as unknown as { __reserveSettled: boolean }).__reserveSettled,
    );
    expect(settledAtUpgrade).toBe(false);

    // Pipeline early frames while reserveChannel is still in flight, and connect host concurrently.
    caller1.ws.send("client-hello-1");
    caller1.ws.send(bin(7, 8, 9));
    const host1 = await openDirect(lease1, "c0", "host");
    expect(await host1.next()).toBe("client-hello-1");
    expect(await host1.next()).toBe("\x07\x08\x09");
    caller1.close();
    await host1.waitClosed();
    await eventually(async () => (await channelRows()).filter((r) => r.key === `${lease1}/c0`).length === 0);
  });

  it("releases late pending reservation when firstData peer disconnects while reserveChannel is in flight", async () => {
    const lease2 = "sl-pipe-drop";
    const stub2 = dataStub(lease2, "c0");
    await runInDurableObject(stub2, (inst) => {
      const dc = inst as unknown as { reserve: (k: string, g: number, e: number) => Promise<boolean> };
      const origReserve = dc.reserve.bind(dc);
      dc.reserve = async (k: string, g: number, e: number) => {
        await new Promise((r) => setTimeout(r, 90));
        return origReserve(k, g, e);
      };
    });
    const lonely = await openDirect(lease2, "c0", "caller");
    lonely.close();
    await eventually(async () => (await persistedTotals(lease2, "c0")).phases.every((p) => p === "closed"));
    await new Promise((r) => setTimeout(r, 130));
    expect((await channelRows()).filter((r) => r.key === `${lease2}/c0`)).toEqual([]);
  });

  it("enforces 1013 pending cap with zero leaked early frames when partner races an in-flight rejected reserveChannel", async () => {
    const pA = await Peer.open(dataPath("sl-pipe-cap-a", "c0", "host"));
    const pB = await Peer.open(dataPath("sl-pipe-cap-b", "c0", "host"));
    await eventually(async () => (await channelRows()).filter((r) => r.active === 0).length === 2);

    const lease3 = "sl-pipe-cap-c";
    const stub3 = dataStub(lease3, "c0");
    await runInDurableObject(stub3, (inst) => {
      const dc = inst as unknown as { reserve: (k: string, g: number, e: number) => Promise<boolean> };
      const origReserve = dc.reserve.bind(dc);
      dc.reserve = async (k: string, g: number, e: number) => {
        await new Promise((r) => setTimeout(r, 80));
        return origReserve(k, g, e);
      };
    });

    const overCaller = await openDirect(lease3, "c0", "caller");
    overCaller.ws.send("must-not-deliver");
    const overHost = await openDirect(lease3, "c0", "host");
    await overCaller.waitClosed();
    await overHost.waitClosed();
    expect(overHost.received).toBe(0);
    expect([overCaller.closeCode, overCaller.closeReason]).toEqual([1013, "broker pending rendezvous limit reached"]);
    expect([overHost.closeCode, overHost.closeReason]).toEqual([1013, "broker pending rendezvous limit reached"]);

    pA.close();
    pB.close();
    await eventually(async () => (await channelRows()).length === 0);
  });

  it("recovers or enforces 1013 cleanly if DO evicts mid-flight before settleFirstData completes", async () => {
    // Simulate a pre-confirmation eviction: firstData's reserve RPC never reached ChannelLedger
    // and the hibernated waiting attachment still has reservedUntil === 0.
    // 1) Capacity available: second() recovers the interrupted pending reservation after hibernate eviction.
    const lease4 = "sl-pipe-evict-recover";
    const stub4 = dataStub(lease4, "c0");
    await runInDurableObject(stub4, (inst) => {
      const dc = inst as unknown as { reserve: () => Promise<boolean> };
      dc.reserve = async () => true;
    });
    const evCaller = await openDirect(lease4, "c0", "caller");
    await runInDurableObject(stub4, (inst, state) => {
      const dc = inst as unknown as { rendezvousTimer?: ReturnType<typeof setTimeout> };
      if (dc.rendezvousTimer !== undefined) clearTimeout(dc.rendezvousTimer);
      dc.rendezvousTimer = undefined;
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, reservedUntil: 0 });
      }
    });
    await evictDurableObject(stub4, { webSockets: "hibernate" });
    const evHost = await openDirect(lease4, "c0", "host");
    const gotRecovered = nextRaw(evHost);
    evCaller.ws.send("recovered-after-evict");
    expect(await gotRecovered).toBe("recovered-after-evict");
    evCaller.close();
    await evHost.waitClosed();
    await eventually(async () => (await channelRows()).filter((r) => r.key === `${lease4}/c0`).length === 0);

    // 2) Pending cap full across mid-flight eviction: second() surfaces 1013 pending rendezvous limit reached.
    const pA = await Peer.open(dataPath("sl-pipe-evcap-a", "c0", "host"));
    const pB = await Peer.open(dataPath("sl-pipe-evcap-b", "c0", "host"));
    await eventually(async () => (await channelRows()).filter((r) => r.active === 0).length === 2);

    const lease5 = "sl-pipe-evcap-c";
    const stub5 = dataStub(lease5, "c0");
    await runInDurableObject(stub5, (inst) => {
      const dc = inst as unknown as { reserve: () => Promise<boolean> };
      dc.reserve = async () => true;
    });
    const capCaller = await openDirect(lease5, "c0", "caller");
    await runInDurableObject(stub5, (inst, state) => {
      const dc = inst as unknown as { rendezvousTimer?: ReturnType<typeof setTimeout> };
      if (dc.rendezvousTimer !== undefined) clearTimeout(dc.rendezvousTimer);
      dc.rendezvousTimer = undefined;
      for (const ws of state.getWebSockets()) {
        const a = ws.deserializeAttachment() as Record<string, unknown>;
        ws.serializeAttachment({ ...a, reservedUntil: 0 });
      }
    });
    await evictDurableObject(stub5, { webSockets: "hibernate" });
    const capHost = await openDirect(lease5, "c0", "host");
    await capCaller.waitClosed();
    await capHost.waitClosed();
    expect([capHost.closeCode, capHost.closeReason]).toEqual([1013, "broker pending rendezvous limit reached"]);
    pA.close();
    pB.close();
    await eventually(async () => (await channelRows()).length === 0);
  });

  it("preserves replacement generation's rendezvousTimer and early frames when a superseded socket's webSocketClose arrives late", async () => {
    // 1) Late webSocketClose(ws1) after gen2 entered firstData and buffered early frames:
    //    gen2's early frames and rendezvousTimer must survive intact and deliver on pairing.
    const lease1 = "sl-late-close-early";
    const stub1 = dataStub(lease1, "c0");
    const caller1 = await Peer.open(dataPath(lease1, "c0", "caller"));
    await eventually(async () => (await channelRows()).some((r) => r.key === `${lease1}/c0` && r.active === 0));

    await runInDurableObject(stub1, (inst, state) => {
      const ws1 = state.getWebSockets()[0]!;
      const dc = inst as unknown as {
        webSocketClose: (ws: WebSocket) => Promise<void>;
        webSocketMessage: (ws: WebSocket, m: string | ArrayBuffer) => Promise<void>;
        __ws1: WebSocket;
        __deferredClose?: () => Promise<void>;
      };
      dc.__ws1 = ws1;
      const origClose = dc.webSocketClose.bind(dc);
      dc.webSocketClose = async (ws: WebSocket) => {
        if (ws === ws1 && !dc.__deferredClose) {
          dc.__deferredClose = () => origClose(ws1);
          return;
        }
        return origClose(ws);
      };
    });

    caller1.close();
    await eventually(async () =>
      runInDurableObject(stub1, (inst, state) => {
        const dc = inst as unknown as { __deferredClose?: () => Promise<void> };
        return Boolean(dc.__deferredClose) && state.getWebSockets().length === 0;
      }),
    );

    // Replacement caller2 (gen2 > gen1) enters firstData and buffers early frames before ws1's close handler runs.
    const caller2 = await Peer.open(dataPath(lease1, "c0", "caller"));
    caller2.ws.send("gen2-hello");
    caller2.ws.send(bin(42, 43));
    await eventually(async () =>
      runInDurableObject(stub1, (inst) => (inst as unknown as { early: unknown[] }).early.length === 2),
    );

    // Deliver a stale message and the deferred webSocketClose(ws1) for gen1.
    const afterLateClose = await runInDurableObject(stub1, async (inst) => {
      const dc = inst as unknown as {
        __ws1: WebSocket;
        __deferredClose?: () => Promise<void>;
        webSocketMessage: (ws: WebSocket, m: string | ArrayBuffer) => Promise<void>;
        rendezvousTimer?: ReturnType<typeof setTimeout>;
        early: unknown[];
      };
      await dc.webSocketMessage(dc.__ws1, "stale-gen1-frame");
      await dc.__deferredClose!();
      return { hasTimer: dc.rendezvousTimer !== undefined, earlyLen: dc.early.length };
    });
    expect(afterLateClose).toEqual({ hasTimer: true, earlyLen: 2 });

    // Partner arrives for gen2 and receives both buffered early frames in order.
    const host2 = await Peer.open(dataPath(lease1, "c0", "host"));
    expect(await host2.next()).toBe("gen2-hello");
    expect(await host2.next()).toBe("*+");
    caller2.close();
    await host2.waitClosed();
    await eventually(async () => (await channelRows()).filter((r) => r.key === `${lease1}/c0`).length === 0);

    // 2) Unpaired gen2 still times out via its preserved rendezvousTimer after late webSocketClose(ws1).
    const lease2 = "sl-late-close-timer";
    const stub2 = dataStub(lease2, "c0");
    const oldLonely = await Peer.open(dataPath(lease2, "c0", "host"));
    await runInDurableObject(stub2, (inst, state) => {
      const ws1 = state.getWebSockets()[0]!;
      const dc = inst as unknown as {
        webSocketClose: (ws: WebSocket) => Promise<void>;
        __deferredClose?: () => Promise<void>;
      };
      const origClose = dc.webSocketClose.bind(dc);
      dc.webSocketClose = async (ws: WebSocket) => {
        if (ws === ws1 && !dc.__deferredClose) {
          dc.__deferredClose = () => origClose(ws1);
          return;
        }
        return origClose(ws);
      };
    });
    oldLonely.close();
    await eventually(async () =>
      runInDurableObject(stub2, (inst) => Boolean((inst as unknown as { __deferredClose?: () => Promise<void> }).__deferredClose)),
    );

    const newLonely = await Peer.open(dataPath(lease2, "c0", "host"));
    await runInDurableObject(stub2, async (inst) => {
      await (inst as unknown as { __deferredClose?: () => Promise<void> }).__deferredClose!();
    });

    // If gen1's close had cleared gen2's rendezvousTimer, newLonely would never time out in 2.5s!
    await newLonely.waitClosed(2500);
    expect([newLonely.closeCode, newLonely.closeReason]).toEqual([1000, "rendezvous timed out"]);
    await eventually(async () => (await channelRows()).filter((r) => r.key === `${lease2}/c0`).length === 0);
  });
});
