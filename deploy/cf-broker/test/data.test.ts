import { env, evictDurableObject, runDurableObjectAlarm, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { BASE, controlStub, eventually, Peer, status } from "./helpers";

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
  return runInDurableObject(controlStub(), (_i, state) => state.storage.sql.exec<ChannelRow>("SELECT * FROM channels").toArray());
}

interface ControlRPC {
  reserveChannel(k: string, g: number, e: number): boolean;
  activateChannel(k: string, g: number, e: number): boolean;
  renewChannel(k: string, g: number, e: number): boolean;
  releaseChannel(k: string, g: number): void;
}

async function fillActive(n: number): Promise<void> {
  await runInDurableObject(controlStub(), (_i, state) => {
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
    await runInDurableObject(controlStub(), (inst, state) => {
      const ctl = inst as unknown as ControlRPC;
      const rows = () => state.storage.sql.exec("SELECT key, gen, active FROM channels").toArray();
      const far = Date.now() + 60_000;
      expect(ctl.reserveChannel("k/c", 1, far)).toBe(true);
      ctl.releaseChannel("k/c", 1);
      // An activation that arrives after the attempt's release cannot revive it.
      expect(ctl.activateChannel("k/c", 1, far)).toBe(false);
      expect(rows()).toEqual([]);

      // A newer attempt holds the key: stale calls from the older one change nothing.
      expect(ctl.reserveChannel("k/c", 3, far)).toBe(true);
      expect(ctl.activateChannel("k/c", 3, far)).toBe(true);
      expect(ctl.reserveChannel("k/c", 2, far)).toBe(false);
      ctl.releaseChannel("k/c", 2);
      expect(ctl.renewChannel("k/c", 2, far)).toBe(false);
      expect(ctl.activateChannel("k/c", 2, far)).toBe(false);
      expect(rows()).toEqual([{ key: "k/c", gen: 3, active: 1 }]);

      // A newer attempt replaces a row an ended attempt failed to release.
      expect(ctl.reserveChannel("k/c", 4, far)).toBe(true);
      expect(rows()).toEqual([{ key: "k/c", gen: 4, active: 0 }]);

      // An expired pending reservation cannot be activated.
      expect(ctl.reserveChannel("k/x", 1, Date.now() - 1)).toBe(true);
      expect(ctl.activateChannel("k/x", 1, far)).toBe(false);
    });
  });

  it("renews only a live, unexpired reservation of the same attempt", async () => {
    await runInDurableObject(controlStub(), (inst, state) => {
      const ctl = inst as unknown as ControlRPC;
      const far = Date.now() + 60_000;
      expect(ctl.reserveChannel("r/c", 1, far)).toBe(true);
      expect(ctl.renewChannel("r/c", 1, far)).toBe(false); // still pending
      expect(ctl.activateChannel("r/c", 1, far)).toBe(true);
      expect(ctl.renewChannel("r/c", 1, far + 1)).toBe(true);
      state.storage.sql.exec("UPDATE channels SET expires_ms = ?", Date.now() - 1);
      expect(ctl.renewChannel("r/c", 1, far)).toBe(false); // lapsed: its slot may be someone else's
      ctl.releaseChannel("r/c", 1);
      expect(ctl.renewChannel("r/c", 1, far)).toBe(false); // released: never re-created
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
    await runInDurableObject(controlStub(), (_i, state) => {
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
    await runInDurableObject(controlStub(), (_i, state) => {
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
