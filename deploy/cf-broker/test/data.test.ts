import { evictDurableObject, runDurableObjectAlarm, runInDurableObject } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import {
  DEFAULT_LEND_PAIRED_GRACE_SEC,
  type Env,
  type LendLimits,
  lendLimitsFrom,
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
import { bin, channelRows, eventually, ledgerStub, lendPath, lendStub, nextRaw, Peer, rid, status, UPGRADE } from "./helpers";

// The machinery under /v1/lend: ledger reservations, the splice, eviction-safe
// caps, the attachment cache, and generations. What a client sees of /v1/lend
// is in lend.test.ts and claim.test.ts.

interface LedgerRPC {
  reserveChannel(k: string, g: number, e: number): boolean;
  activateChannel(k: string, g: number, e: number): boolean;
  releaseChannel(k: string, g: number): void;
}

interface LendPair {
  id: string;
  caller: Peer;
  host: Peer;
}

async function pair(id: string): Promise<LendPair> {
  const caller = await Peer.open(lendPath(id, "caller"));
  const host = await Peer.open(lendPath(id, "host"));
  return { id, caller, host };
}

/**
 * Gives the channel object in memory 64 frames and 1 MiB. Under this suite's
 * LEND_MAX_FRAMES=16 a reservation is one frame, so an eviction never leaves
 * any unspent; under 64 it is four frames, or 64 KiB.
 */
async function raiseCaps(id: string): Promise<void> {
  await runInDurableObject(lendStub(id), (inst) => {
    const dc = inst as unknown as { limits: LendLimits };
    dc.limits = { ...dc.limits, maxFrames: 64, maxBytes: 1024 * 1024 };
  });
}

async function pairRaised(id: string): Promise<LendPair> {
  const p = await pair(id);
  await raiseCaps(id);
  return p;
}

/** Evicts the object with its sockets hibernated; the new one gets the raised caps again. */
async function evictRaised(id: string): Promise<void> {
  await evictDurableObject(lendStub(id), { webSockets: "hibernate" });
  await raiseCaps(id);
}

async function persistedTotals(id: string): Promise<{ bytes: number; frames: number; phases: string[] }> {
  return runInDurableObject(lendStub(id), (_i, state) => {
    let bytes = 0;
    let frames = 0;
    const phases: string[] = [];
    for (const ws of state.getWebSockets()) {
      const a = ws.deserializeAttachment() as { bytes: number; frames: number; phase: string } | null;
      if (!a) continue;
      bytes += a.bytes;
      frames += a.frames;
      phases.push(a.phase);
    }
    return { bytes, frames, phases };
  });
}

describe("ledger reservations", () => {
  it("accepts no joiner until the active slot is granted", async () => {
    const id = rid(0x601);
    const caller = await Peer.open(lendPath(id, "caller"));
    // The cap fills after this joiner passed the Worker's pre-upgrade check.
    await runInDurableObject(ledgerStub(), (_i, state) => {
      for (let i = 0; i < 4; i++) {
        state.storage.sql.exec("INSERT INTO channels VALUES (?, 1, 1, ?)", `/lend/fill-${i}`, Date.now() + 3600_000);
      }
    });
    const key = `/lend/${id}`;
    const r = await lendStub(id).fetch(`https://data.internal/v1/lend?key=${encodeURIComponent(key)}&rid=${id}&role=host`, {
      headers: UPGRADE,
    });
    expect(r.status).toBe(429);
    expect(await r.json()).toEqual({ ok: false, code: "resource_locked", error: "broker active lend channel limit reached" });
    await caller.waitClosed();
    expect([caller.closeCode, caller.closeReason]).toEqual([1013, "broker active lend channel limit reached"]);
    expect((await status()).active_lend_channels).toBe(4);
    expect((await channelRows()).filter((row) => row.key === key)).toEqual([]);
  });

  it("ignores calls from an ended pairing attempt", async () => {
    await runInDurableObject(ledgerStub(), (inst, state) => {
      const ledger = inst as unknown as LedgerRPC;
      const rows = () => state.storage.sql.exec("SELECT key, gen, active FROM channels").toArray();
      const far = Date.now() + 60_000;
      expect(ledger.reserveChannel("/lend/k", 1, far)).toBe(true);
      ledger.releaseChannel("/lend/k", 1);
      // An activation that arrives after the attempt's release cannot revive it.
      expect(ledger.activateChannel("/lend/k", 1, far)).toBe(false);
      expect(rows()).toEqual([]);

      // A newer attempt holds the key: stale calls from the older one change nothing.
      expect(ledger.reserveChannel("/lend/k", 3, far)).toBe(true);
      expect(ledger.activateChannel("/lend/k", 3, far)).toBe(true);
      expect(ledger.reserveChannel("/lend/k", 2, far)).toBe(false);
      ledger.releaseChannel("/lend/k", 2);
      expect(ledger.activateChannel("/lend/k", 2, far)).toBe(false);
      expect(rows()).toEqual([{ key: "/lend/k", gen: 3, active: 1 }]);

      // A newer attempt replaces a row an ended attempt failed to release.
      expect(ledger.reserveChannel("/lend/k", 4, far)).toBe(true);
      expect(rows()).toEqual([{ key: "/lend/k", gen: 4, active: 0 }]);

      // An expired pending reservation cannot be activated.
      expect(ledger.reserveChannel("/lend/x", 1, Date.now() - 1)).toBe(true);
      expect(ledger.activateChannel("/lend/x", 1, far)).toBe(false);
    });
  });

  it("gives the active slot back from the alarm when the object lost its sockets", async () => {
    const { id, host, caller } = await pair(rid(0x602));
    expect((await status()).active_lend_channels).toBe(1);
    await evictDurableObject(lendStub(id), { webSockets: "close" });
    await host.waitClosed();
    await caller.waitClosed();
    expect(await runDurableObjectAlarm(lendStub(id))).toBe(true);
    expect((await status()).active_lend_channels).toBe(0);
  });
});

describe("splice", () => {
  it("keeps a frame's type and bytes both ways", async () => {
    const { host, caller } = await pair(rid(0x603));
    const got = nextRaw(host);
    caller.ws.send(bin(0, 1, 2, 255));
    expect(new Uint8Array((await got) as ArrayBuffer)).toEqual(new Uint8Array([0, 1, 2, 255]));
    const got2 = nextRaw(caller);
    host.ws.send("text-frame");
    expect(await got2).toBe("text-frame");
  });

  it("closes both sides on an oversized frame", async () => {
    const { host, caller } = await pair(rid(0x604));
    caller.ws.send(new Uint8Array(512 * 1024 + 1).buffer);
    await host.waitClosed();
    await caller.waitClosed();
    expect([caller.closeCode, caller.closeReason]).toEqual([1009, "message too big"]);
    expect(host.received).toBe(0);
  });
});

describe("configured limits", () => {
  it("default to the Go broker's, and 0 lifts no cap", () => {
    expect(lendLimitsFrom({} as Env)).toEqual({ maxWaitMs: 600_000, pairedGraceMs: 35_000, maxBytes: 256 * 1024, maxFrames: 256 });
    expect(lendLimitsFrom({ LEND_MAX_BYTES: "0", LEND_MAX_FRAMES: "0" } as unknown as Env)).toEqual(lendLimitsFrom({} as Env));
  });

  it("LEND_PAIRED_GRACE_SEC takes positive integers and is clamped", () => {
    const grace = (raw: string) => lendPairedGraceMsFrom({ LEND_PAIRED_GRACE_SEC: raw } as unknown as Env);
    expect(DEFAULT_LEND_PAIRED_GRACE_SEC).toBe(35);
    expect(MAX_LEND_PAIRED_GRACE_SEC).toBe(300);
    expect([grace("1"), grace("15"), grace(" 60 "), grace("300")]).toEqual([1_000, 15_000, 60_000, 300_000]);
    for (const bad of ["", "   ", "0", "-1", "-35", "3.5", "not-a-number", "Infinity"]) expect(grace(bad), bad).toBe(35_000);
    expect([grace("301"), grace("999999")]).toEqual([300_000, 300_000]);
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
});

describe("eviction-safe attachment persistence on DataChannel DO", () => {
  it("enforces the frame cap across eviction one frame before every checkpoint", async () => {
    // 64 frames -> frameChunk=4. Evicting after 3 frames (1 frame before
    // each 4-frame checkpoint) burns 1 unspent frame per chunk: 16 * 3 = 48 frames
    // delivered, persisted reaches 64, and frame 49 closes with frame cap reached.
    const { id, host, caller } = await pairRaised(rid(0x701));

    let sent = 0;
    for (let round = 0; round < 16; round++) {
      for (let j = 0; j < 3; j++) {
        const got = nextRaw(host);
        caller.ws.send(bin(round, j));
        await got;
        sent++;
      }
      const totals = await persistedTotals(id);
      expect(totals.frames).toBe((round + 1) * 4);
      expect(totals.frames).toBeLessThanOrEqual(64);
      await evictRaised(id);
    }

    caller.ws.send(bin(99));
    await host.waitClosed();
    await caller.waitClosed();
    expect(sent).toBe(48);
    expect(host.received).toBe(48);
    expect(host.received).toBeLessThanOrEqual(64);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "lend channel frame cap reached"]);
  });

  it("enforces the byte cap across eviction one frame before every byte checkpoint", async () => {
    // 1 MiB -> byteChunk=64 KiB. Sending 3 * 16 KiB = 48 KiB
    // (1 frame before the 64 KiB checkpoint) and evicting burns 16 KiB per round:
    // 16 rounds * 48 KiB = 768 KiB actual delivered, persisted = 1 MiB, next rejected.
    const { id, host, caller } = await pairRaised(rid(0x702));
    const chunk = new Uint8Array(16 * 1024).buffer;

    let actualBytes = 0;
    for (let round = 0; round < 16; round++) {
      for (let j = 0; j < 3; j++) {
        const got = nextRaw(host);
        caller.ws.send(chunk);
        await got;
        actualBytes += chunk.byteLength;
      }
      const totals = await persistedTotals(id);
      expect(totals.bytes).toBe((round + 1) * 64 * 1024);
      expect(totals.bytes).toBeLessThanOrEqual(1024 * 1024);
      await evictRaised(id);
    }

    caller.ws.send(chunk);
    await host.waitClosed();
    await caller.waitClosed();
    expect(actualBytes).toBe(16 * 48 * 1024);
    expect(actualBytes).toBeLessThanOrEqual(1024 * 1024);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "lend channel byte cap reached"]);
  });

  it("holds caps under repeated evictions after every frame and across irregular bursts", async () => {
    // 1) Evicting after every single frame burns 3 unspent frames per 4-frame chunk:
    //    16 frames delivered (persisted = 64), 17th rejected.
    const { id, host, caller } = await pairRaised(rid(0x703));

    for (let i = 0; i < 16; i++) {
      const got = nextRaw(host);
      caller.ws.send(bin(i));
      await got;
      await evictRaised(id);
    }

    caller.ws.send(bin(255));
    await host.waitClosed();
    expect(host.received).toBe(16);
    expect([host.closeCode, host.closeReason]).toEqual([1008, "lend channel frame cap reached"]);

    // 2) Irregular burst sizes across repeated evictions: actual <= persisted <= 64 always holds.
    const p2 = await pairRaised(rid(0x704));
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
      const totals = await persistedTotals(p2.id);
      expect(sent).toBeLessThanOrEqual(totals.frames);
      expect(totals.frames).toBeLessThanOrEqual(64);
      await evictRaised(p2.id);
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
    expect([p2.host.closeCode, p2.host.closeReason]).toEqual([1008, "lend channel frame cap reached"]);
  });

  it("reserves only remaining headroom near both caps without false rejections", async () => {
    // 1) Non-chunk-multiple transfer on an untouched DO: 70,000 B + 14 * 65,536 B + 61,072 B = 1,048,576 B exact.
    const p1 = await pairRaised(rid(0x705));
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

    expect((await persistedTotals(p1.id)).bytes).toBe(1024 * 1024);
    expect(p1.host.received).toBe(16);

    p1.caller.ws.send(bin(1));
    await p1.host.waitClosed();
    expect([p1.host.closeCode, p1.host.closeReason]).toEqual([1008, "lend channel byte cap reached"]);

    // 2) Tiny remaining headroom (3 frames, 10 bytes) across eviction and alternating directions.
    const p2 = await pairRaised(rid(0x706));
    await runInDurableObject(lendStub(p2.id), (_i, state) => {
      const ws = state.getWebSockets()[0]!;
      const a = ws.deserializeAttachment() as Record<string, unknown>;
      ws.serializeAttachment({ ...a, frames: 61, bytes: 1024 * 1024 - 10 });
    });
    await evictRaised(p2.id);

    const g1 = nextRaw(p2.host);
    p2.caller.ws.send(new Uint8Array(3).buffer);
    expect(((await g1) as ArrayBuffer).byteLength).toBe(3);

    const g2 = nextRaw(p2.caller);
    p2.host.ws.send(new Uint8Array(3).buffer);
    expect(((await g2) as ArrayBuffer).byteLength).toBe(3);

    const g3 = nextRaw(p2.host);
    p2.caller.ws.send(new Uint8Array(4).buffer);
    expect(((await g3) as ArrayBuffer).byteLength).toBe(4);

    const totals = await persistedTotals(p2.id);
    expect(totals.bytes).toBe(1024 * 1024);
    expect(totals.frames).toBe(64);

    p2.host.ws.send(bin(0));
    await p2.caller.waitClosed();
    await p2.host.waitClosed();
    expect([p2.caller.closeCode, p2.caller.closeReason]).toEqual([1008, "lend channel byte cap reached"]);
  });

  it("enforces paired bidirectional caps across alternating directions with and without evictions", async () => {
    // 1) Without eviction: alternating caller->host and host->caller reaches exact 64 frames (32 each).
    const p1 = await pairRaised(rid(0x708));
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
    expect([p1.host.closeCode, p1.host.closeReason]).toEqual([1008, "lend channel frame cap reached"]);

    // 2) Without eviction: alternating 64 KiB frames reaches exact 1 MiB (8 each direction).
    const p2 = await pairRaised(rid(0x709));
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
    expect([p2.caller.closeCode, p2.caller.closeReason]).toEqual([1008, "lend channel byte cap reached"]);

    // 3) Alternating directions WITH eviction one frame before every checkpoint.
    const p3 = await pairRaised(rid(0x707));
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
      await evictRaised(p3.id);
    }
    p3.host.ws.send(bin(250));
    await p3.caller.waitClosed();
    await p3.host.waitClosed();
    expect(p3.host.received + p3.caller.received).toBe(48);
    expect(p3.host.received).toBe(24);
    expect(p3.caller.received).toBe(24);
    expect([p3.caller.closeCode, p3.caller.closeReason]).toEqual([1008, "lend channel frame cap reached"]);
  });
});

describe("paired socket and attachment cache", () => {
  it("avoids per-frame deserializeAttachment in steady state and rehydrates cleanly across hibernation/eviction", async () => {
    // 64 frames -> frameChunk=4.
    const { id, host, caller } = await pairRaised(rid(0x70a));

    // Frame 1 hydrates the paired cache and reserves the first 4-frame chunk.
    const g1 = nextRaw(host);
    caller.ws.send(bin(1));
    expect(new Uint8Array((await g1) as ArrayBuffer)).toEqual(new Uint8Array([1]));

    // Spy on DataChannel.att (deserializeAttachment) and DataChannel.setAtt (serializeAttachment).
    await runInDurableObject(lendStub(id), (inst) => {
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

    const midCounts = await runInDurableObject(lendStub(id), (inst) => {
      const dc = inst as unknown as { __attCalls: number; __setAttCalls: number };
      return { attCalls: dc.__attCalls, setAttCalls: dc.__setAttCalls };
    });
    expect(midCounts).toEqual({ attCalls: 0, setAttCalls: 0 });

    // Frame 5 crosses the 4-frame boundary: still zero deserializeAttachment, exactly 1 chunk serializeAttachment.
    const g5 = nextRaw(host);
    caller.ws.send(bin(5));
    expect(new Uint8Array((await g5) as ArrayBuffer)).toEqual(new Uint8Array([5]));

    const chunkCounts = await runInDurableObject(lendStub(id), (inst) => {
      const dc = inst as unknown as { __attCalls: number; __setAttCalls: number };
      return { attCalls: dc.__attCalls, setAttCalls: dc.__setAttCalls };
    });
    expect(chunkCounts).toEqual({ attCalls: 0, setAttCalls: 1 });
    expect((await persistedTotals(id)).frames).toBe(8);

    // Evict with hibernate after 5 delivered frames (3 unspent frames in the second chunk are treated as spent).
    await evictRaised(id);

    // First post-wake frame rehydrates on a fresh DataChannel instance and reserves frames 9..12 (persisted = 12).
    const g6 = nextRaw(caller);
    host.ws.send(bin(6));
    expect(new Uint8Array((await g6) as ArrayBuffer)).toEqual(new Uint8Array([6]));
    expect((await persistedTotals(id)).frames).toBe(12);

    // Attach spy on the reconstructed instance and verify steady-state cache hits again post-wake.
    await runInDurableObject(lendStub(id), (inst) => {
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
      lendStub(id),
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
    expect((await persistedTotals(id)).frames).toBe(64);
    caller.ws.send(bin(255));
    await host.waitClosed();
    await caller.waitClosed();
    expect(host.received + caller.received).toBe(61); // 5 pre-eviction + 56 post-eviction
    expect([host.closeCode, host.closeReason]).toEqual([1008, "lend channel frame cap reached"]);
  });

  it("drops the cache when a new attempt pairs on the same object", async () => {
    const id = rid(0x7a0);
    const first = await pair(id);
    const gen1 = (await channelRows())[0]!.gen;
    const g1 = nextRaw(first.host);
    first.caller.ws.send("gen1-msg");
    expect(await g1).toBe("gen1-msg");
    first.caller.close();
    await first.host.waitClosed();
    await eventually(async () => (await status()).active_lend_channels === 0);
    expect((await persistedTotals(id)).phases.every((p) => p === "closed")).toBe(true);

    const second = await pair(id);
    expect((await channelRows())[0]!.gen).toBeGreaterThan(gen1);
    const g2 = nextRaw(second.host);
    second.caller.ws.send("gen2-msg");
    expect(await g2).toBe("gen2-msg");
    const g3 = nextRaw(second.caller);
    second.host.ws.send("gen2-reply");
    expect(await g3).toBe("gen2-reply");
  });
});

describe("attempt state in storage", () => {
  it("is written with the generation in one put, beside the alarm", async () => {
    const id = rid(0x7a1);
    const stub = lendStub(id);
    await runInDurableObject(stub, (inst, state) => {
      const puts: unknown[][] = [];
      (inst as unknown as { __puts: unknown[][] }).__puts = puts;
      const put = state.storage.put.bind(state.storage) as (...args: unknown[]) => Promise<void>;
      (state.storage as unknown as { put: typeof put }).put = (...args) => {
        puts.push(args);
        return put(...args);
      };
    });
    const recorded = () =>
      runInDurableObject(stub, async (inst, state) => ({
        puts: (inst as unknown as { __puts: unknown[][] }).__puts.splice(0),
        lastGen: await state.storage.get<number>("last_gen"),
        current: await state.storage.get<{ key: string; gen: number; deadline: number }>("current"),
        alarm: await state.storage.getAlarm(),
      }));
    const gen = async () => (await channelRows())[0]!.gen;

    const exp = Math.floor(Date.now() / 1000) + 120;
    await Peer.open(lendPath(id, "caller", exp));
    const waiting = { last_gen: await gen(), current: { key: `/lend/${id}`, gen: await gen(), deadline: exp * 1000 } };
    expect(await recorded()).toEqual({ puts: [[waiting]], lastGen: waiting.last_gen, current: waiting.current, alarm: exp * 1000 });

    await Peer.open(lendPath(id, "host"));
    const paired = { ...waiting, current: { ...waiting.current, deadline: exp * 1000 + 3_000 } };
    expect(await recorded()).toEqual({ puts: [[paired]], lastGen: paired.last_gen, current: paired.current, alarm: exp * 1000 + 3_000 });
  });

  it("survives a late close and a late frame from the socket of an ended attempt", async () => {
    const id = rid(0x7a2);
    const stub = lendStub(id);
    const old = await Peer.open(lendPath(id, "caller"));
    type Held = {
      webSocketClose(ws: WebSocket): Promise<void>;
      webSocketMessage(ws: WebSocket, m: string): Promise<void>;
      __late?: () => Promise<void>;
    };
    await runInDurableObject(stub, (inst, state) => {
      const dc = inst as unknown as Held;
      const ws1 = state.getWebSockets()[0]!;
      const close = dc.webSocketClose.bind(dc);
      dc.webSocketClose = async (ws) => {
        if (ws !== ws1 || dc.__late) return close(ws);
        dc.__late = async () => {
          await dc.webSocketMessage(ws1, "stale");
          await close(ws1);
        };
      };
    });
    old.close();
    await eventually(async () =>
      runInDurableObject(stub, (inst, state) => Boolean((inst as unknown as Held).__late) && state.getWebSockets().length === 0),
    );
    // The old attempt never released its slot; a newer one takes the key over.
    const exp = Math.floor(Date.now() / 1000) + 120;
    const caller = await Peer.open(lendPath(id, "caller", exp));
    const row = (await channelRows())[0]!;
    await runInDurableObject(stub, (inst) => (inst as unknown as Held).__late!());

    const kept = await runInDurableObject(stub, async (_i, state) => ({
      gen: (await state.storage.get<{ gen: number }>("current"))?.gen,
      alarm: await state.storage.getAlarm(),
    }));
    expect(kept).toEqual({ gen: row.gen, alarm: exp * 1000 });
    expect(await channelRows()).toEqual([row]);
    const host = await Peer.open(lendPath(id, "host"));
    caller.ws.send("still here");
    expect(await host.next()).toBe("still here");
  });
});
