import { env, runInDurableObject, SELF } from "cloudflare:test";
import { describe, expect, it } from "vitest";
import { LEND_READY_FRAME } from "../src/data";
import { BASE, eventually, ledgerStub, Peer } from "./helpers";

// Pre-authorized claim rendezvous (`role=offer|claim`, spec §4.1): its own
// key space `/lend/claim/<rid>`, a ready text frame on the offer waiter, and
// pre-101 pending reservation for every waiter role.

const UPGRADE = { Upgrade: "websocket", Connection: "Upgrade" };

function rid(n: number): string {
  return (0xc1a10000 + n).toString(16).padStart(32, "0");
}

function lendPath(id: string, role: string, exp?: number): string {
  let p = `/v1/lend?id=${id}&role=${role}`;
  if (exp !== undefined) p += `&exp=${exp}`;
  return p;
}

function futureExp(sec = 120): number {
  return Math.floor(Date.now() / 1000) + sec;
}

function bin(...bytes: number[]): ArrayBuffer {
  return new Uint8Array(bytes).buffer;
}

/** Opens a socket and records every message with its type, from the first one. */
async function openRaw(path: string): Promise<{ ws: WebSocket; msgs: (string | ArrayBuffer)[]; closed: () => boolean }> {
  const r = await SELF.fetch(`${BASE}${path}`, { headers: UPGRADE });
  if (r.status !== 101 || !r.webSocket) throw new Error(`upgrade failed: ${r.status} ${await r.text()}`);
  const ws = r.webSocket;
  ws.binaryType = "arraybuffer";
  const msgs: (string | ArrayBuffer)[] = [];
  let closed = false;
  ws.addEventListener("message", (ev) => {
    msgs.push(ev.data as string | ArrayBuffer);
  });
  ws.addEventListener("close", () => {
    closed = true;
  });
  ws.accept();
  return { ws, msgs, closed: () => closed };
}

type LedgerRPC = { reserveChannel(k: string, g: number, e: number): boolean };

/** Fills a pending lend slot directly in the ledger, bypassing Worker ingress admission. */
async function fillPending(key: string, expiresMs: number): Promise<void> {
  await runInDurableObject(ledgerStub(), (inst) => {
    expect((inst as unknown as LedgerRPC).reserveChannel(key, 1, expiresMs)).toBe(true);
  });
}

async function channelKeys(): Promise<{ key: string; active: number }[]> {
  return runInDurableObject(ledgerStub(), (_i, state) =>
    state.storage.sql.exec<{ key: string; active: number }>("SELECT key, active FROM channels").toArray(),
  );
}

describe("/v1/lend role=offer|claim", () => {
  it("validates the offer/claim grammar: offer requires exp, claim forbids it", async () => {
    const r0 = rid(1);
    for (const q of [lendPath(r0, "offer"), lendPath(r0, "claim", futureExp()), lendPath(r0, "offerer", futureExp())]) {
      const resp = await SELF.fetch(`${BASE}${q}`, { headers: UPGRADE });
      expect(resp.status, q).toBe(400);
      expect(await resp.json()).toEqual({ ok: false, code: "invalid_input", error: "invalid lend id, role, or exp" });
    }
    // A claim with no waiting offer is refused before upgrade.
    const lone = await SELF.fetch(`${BASE}${lendPath(r0, "claim")}`, { headers: UPGRADE });
    expect(lone.status).toBe(404);
    await lone.text();
  });

  it("acks the offer waiter with a text ready frame before any spliced frame, pairs only a claim, and refuses a second claimer", async () => {
    const r0 = rid(2);
    const offer = await openRaw(lendPath(r0, "offer", futureExp()));
    await eventually(async () => offer.msgs.length === 1);
    expect(offer.msgs[0]).toBe(LEND_READY_FRAME);
    expect(await channelKeys()).toEqual([{ key: `/lend/claim/${r0}`, active: 0 }]);

    // A duplicate offer on the same rid is refused.
    const dup = await SELF.fetch(`${BASE}${lendPath(r0, "offer", futureExp())}`, { headers: UPGRADE });
    expect(dup.status).toBe(409);
    await dup.text();

    const claim = await Peer.open(lendPath(r0, "claim"));
    await eventually(async () => (await channelKeys()).some((r) => r.active === 1));
    // Single use: a second claimer on the paired route gets 409.
    const second = await SELF.fetch(`${BASE}${lendPath(r0, "claim")}`, { headers: UPGRADE });
    expect(second.status).toBe(409);
    await second.text();

    claim.ws.send(bin(22, 3, 1));
    await eventually(async () => offer.msgs.length === 2);
    expect(new Uint8Array(offer.msgs[1] as ArrayBuffer)).toEqual(new Uint8Array([22, 3, 1]));
    const back = claim.next();
    offer.ws.send(bin(23, 3, 3));
    expect(await back).toBe(String.fromCharCode(23, 3, 3));
    // The joiner never receives a ready frame.
    expect(claim.received).toBe(1);
    claim.close();
    await eventually(async () => offer.closed());
  });

  it("keeps the two directions in separate key spaces: a cross-direction join gets 404 before upgrade", async () => {
    const r0 = rid(3);
    const caller = await Peer.open(lendPath(r0, "caller", futureExp()));
    const claimOnLend = await SELF.fetch(`${BASE}${lendPath(r0, "claim")}`, { headers: UPGRADE });
    expect(claimOnLend.status).toBe(404);
    await claimOnLend.text();

    const offer = await openRaw(lendPath(r0, "offer", futureExp()));
    await eventually(async () => offer.msgs.length === 1);
    caller.close();
    await caller.waitClosed();
    const hostOnClaim = await SELF.fetch(`${BASE}${lendPath(r0, "host")}`, { headers: UPGRADE });
    expect(hostOnClaim.status).toBe(404);
    await hostOnClaim.text();
    offer.ws.close(1000, "bye");
  });

  it("never sends a ready frame on a role=caller wait", async () => {
    const r0 = rid(4);
    const caller = await openRaw(lendPath(r0, "caller", futureExp()));
    const host = await Peer.open(lendPath(r0, "host"));
    host.ws.send(bin(7, 7));
    await eventually(async () => caller.msgs.length === 1);
    expect(typeof caller.msgs[0]).not.toBe("string");
    expect(new Uint8Array(caller.msgs[0] as ArrayBuffer)).toEqual(new Uint8Array([7, 7]));
    host.close();
  });

  it("refuses a waiter with 429 before upgrade when its pending reservation fails (never 101 then 1013)", async () => {
    // Fill LEND_MAX_PENDING=2 directly in the ledger, so the Worker ingress
    // admission is bypassed and only the DataChannel reservation can refuse.
    const far = Date.now() + 60_000;
    await fillPending("/lend/fill-a", far);
    await fillPending("/lend/fill-b", far);
    for (const role of ["caller", "offer"]) {
      const r0 = rid(role === "caller" ? 5 : 6);
      const key = role === "offer" ? `/lend/claim/${r0}` : `/lend/${r0}`;
      const stub = env.DATA.get(env.DATA.idFromName(key));
      const resp = await stub.fetch(
        `https://data.internal/v1/lend?key=${encodeURIComponent(key)}&rid=${r0}&role=${role}&deadline=${Date.now() + 30_000}`,
        { headers: UPGRADE },
      );
      expect(resp.status, role).toBe(429);
      expect(resp.webSocket).toBeNull();
      expect(await resp.json()).toEqual({ ok: false, code: "resource_locked", error: "broker pending lend rendezvous limit reached" });
      const live = await runInDurableObject(stub, (_i, state) => state.getWebSockets().length);
      expect(live).toBe(0);
    }
  });

  it("admits the waiter under cap after the reservation completes, then pairs normally", async () => {
    const far = Date.now() + 60_000;
    await fillPending("/lend/fill-c", far);
    const r0 = rid(7);
    const offer = await openRaw(lendPath(r0, "offer", futureExp()));
    await eventually(async () => offer.msgs.length === 1);
    const claim = await Peer.open(lendPath(r0, "claim"));
    offer.ws.send(bin(1));
    expect(await claim.next()).toBe(String.fromCharCode(1));
    claim.close();
  });

  it("refuses a concurrent duplicate waiter while the first one reserves its pending slot", async () => {
    const r0 = rid(8);
    const exp = futureExp();
    const [a, b] = await Promise.all([
      SELF.fetch(`${BASE}${lendPath(r0, "offer", exp)}`, { headers: UPGRADE }),
      SELF.fetch(`${BASE}${lendPath(r0, "offer", exp)}`, { headers: UPGRADE }),
    ]);
    const statuses = [a.status, b.status].sort();
    expect(statuses).toEqual([101, 409]);
    for (const r of [a, b]) {
      if (r.webSocket) {
        r.webSocket.accept();
        r.webSocket.close(1000, "bye");
      } else {
        await r.text();
      }
    }
    await eventually(async () => (await channelKeys()).filter((k) => k.key === `/lend/claim/${r0}`).length === 0);
  });

  it("never lets a claim racing the offer's reservation upgrade before the offer is registered and acknowledged", async () => {
    for (let n = 0; n < 6; n++) {
      const r0 = rid(0x100 + n);
      const [offerResp, claimResp] = await Promise.all([
        SELF.fetch(`${BASE}${lendPath(r0, "offer", futureExp())}`, { headers: UPGRADE }),
        SELF.fetch(`${BASE}${lendPath(r0, "claim")}`, { headers: UPGRADE }),
      ]);
      expect(offerResp.status).toBe(101);
      const ows = offerResp.webSocket!;
      ows.binaryType = "arraybuffer";
      const msgs: (string | ArrayBuffer)[] = [];
      ows.addEventListener("message", (ev) => {
        msgs.push(ev.data as string | ArrayBuffer);
      });
      ows.accept();
      expect([101, 404, 409]).toContain(claimResp.status);
      if (claimResp.status === 101) {
        const cws = claimResp.webSocket!;
        cws.accept();
        cws.send(bin(5));
        await eventually(async () => msgs.length === 2);
        cws.close(1000, "bye");
      } else {
        await claimResp.text();
        await eventually(async () => msgs.length === 1);
      }
      expect(msgs[0]).toBe(LEND_READY_FRAME);
      ows.close(1000, "bye");
    }
  });
  it("lets the offer wait again on the same rid after a bogus claim pairs and the offer drops it", async () => {
    const r0 = rid(20);
    const exp = futureExp();
    const offer = await openRaw(lendPath(r0, "offer", exp));
    await eventually(async () => offer.msgs.length === 1);
    const bogus = await Peer.open(lendPath(r0, "claim"));
    bogus.ws.send(bin(22, 3, 1));
    await eventually(async () => offer.msgs.length === 2);
    // The worker refuses the pins and drops this pairing.
    offer.ws.close(1000, "bad claim");
    await eventually(async () => bogus.closed);

    // The route frees once the old pairing has torn down (a brief 409 before).
    let again: Awaited<ReturnType<typeof openRaw>> | undefined;
    await eventually(async () => {
      try {
        again = await openRaw(lendPath(r0, "offer", exp));
        return true;
      } catch (e) {
        expect(String(e)).toContain("upgrade failed: 409");
        return false;
      }
    });
    await eventually(async () => again!.msgs.length === 1);
    expect(again!.msgs[0]).toBe(LEND_READY_FRAME);
    const real = await Peer.open(lendPath(r0, "claim"));
    real.ws.send(bin(9));
    await eventually(async () => again!.msgs.length === 2);
    expect(new Uint8Array(again!.msgs[1] as ArrayBuffer)).toEqual(new Uint8Array([9]));
    real.close();
  });
});
