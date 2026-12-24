// DataChannel: one SQLite-backed Durable Object per `/v1/lend` rendezvous
// (`/lend/<rid>` or `/lend/claim/<rid>`). It pairs a waiter (`caller`, `offer`)
// with a joiner (`host`, `claim`) and splices their frames, matching
// handleLendWS in internal/broker/lend.go. The class keeps its first name
// because renaming a Durable Object class needs a migration.
//
// The broker never sees plaintext: the frames are mutually pinned TLS 1.3
// records, forwarded byte-for-byte with their text/binary type intact.
//
//   - The waiter comes first. A joiner that finds none is refused (404) before
//     any upgrade.
//   - A waiting socket hibernates: its state is in its attachment, and a
//     Durable Object alarm (never setTimeout) ends the wait at `exp`, at most
//     10 minutes away. No joiner pairs after that.
//   - A paired channel lives until `exp + LEND_PAIRED_GRACE_SEC`, so the path
//     negotiation after the Grant can finish.
//   - No frame is accepted before pairing completes (1008).
//
// Each attempt carries a strictly increasing generation, persisted in the
// socket attachments and in storage, so a late call from an ended attempt can
// never grant or release another's reservation, nor wipe its alarm or CURRENT.

import { DurableObject } from "cloudflare:workers";
import { Env, LEDGER_OBJECT_NAME, LendLimits, lendLimitsFrom, MAX_MESSAGE_BYTES } from "./config";
import { Code, frameBytes, jsonResponse, rejectNonWebSocket } from "./http";

type Role = "host" | "caller" | "offer" | "claim";

/**
 * Broker ready acknowledgment sent once on a `role=offer` waiter, strictly
 * after its pending reservation and registration and before any spliced
 * frame. It is a text frame, so it can never be confused with the binary
 * TLS records that follow; `role=caller` waiters never receive it.
 */
export const LEND_READY_FRAME = "device-slot-lend-ready/1";

interface Attachment {
  key: string;
  rid: string;
  /** Pairing attempt generation. */
  gen: number;
  /** Spec-aligned generation field on hibernatable attachments. */
  generation: number;
  role: Role;
  phase: "waiting" | "pairing" | "paired" | "closed";
  /** When the current phase ends, epoch ms: `offerDeadline`, plus the grace once paired. */
  deadline: number;
  /** Offer expiry, epoch ms; nothing pairs after it. */
  offerDeadline: number;
  bytes: number;
  frames: number;
}

/** The running attempt, kept in storage so the alarm can clean up after eviction. */
interface Current {
  key: string;
  gen: number;
  deadline: number;
}

/**
 * Eviction-safe attachment reservation batching (spec §5.5).
 *
 * Before forwarding traffic beyond the currently persisted paired reservation,
 * DataChannel persists a bounded chunk of bytes/frames into the sender's
 * hibernatable WebSocket attachment and deducts exact usage in memory. On DO
 * eviction/hibernation wake, in-memory state resets and any unspent reserved
 * allowance is treated as spent, so paired bidirectional hard caps can never
 * be exceeded even across arbitrary evictions.
 */
export const MAX_RESERVE_FRAMES = 64;
export const MAX_RESERVE_BYTES = 4 * 1024 * 1024;
const RESERVE_CAP_DIVISOR = 16;

export interface ChannelBudget {
  usedBytes: number;
  reservedBytes: number;
  usedFrames: number;
  reservedFrames: number;
}

export type ForwardReservationPlan =
  | { ok: true; addBytes: number; addFrames: number }
  | { ok: false; exceeded: "bytes" | "frames" };

/**
 * Reservation chunk size bounded by both a fixed ceiling and 1/16th of the
 * configured cap, so a tight cap is never burnt whole by a single eviction.
 */
export function reserveChunkSize(cap: number, maxChunk: number): number {
  if (cap <= 0) return maxChunk;
  return Math.max(1, Math.min(maxChunk, Math.floor(cap / RESERVE_CAP_DIVISOR)));
}

/**
 * Plans the paired bidirectional reservation increment required before
 * forwarding a frame of `bytes` bytes (1 frame). Enforces hard caps before
 * reserving, reserves only remaining headroom near a cap, and guarantees
 * `used + delta <= reserved + add <= cap` (when `cap > 0`).
 */
export function planForwardReservation(
  budget: ChannelBudget,
  bytes: number,
  maxBytes: number,
  maxFrames: number,
): ForwardReservationPlan {
  const nextUsedBytes = budget.usedBytes + bytes;
  const nextUsedFrames = budget.usedFrames + 1;
  if (maxBytes > 0 && nextUsedBytes > maxBytes) {
    return { ok: false, exceeded: "bytes" };
  }
  if (maxFrames > 0 && nextUsedFrames > maxFrames) {
    return { ok: false, exceeded: "frames" };
  }

  const frameChunk = reserveChunkSize(maxFrames, MAX_RESERVE_FRAMES);

  let addBytes = 0;
  if (nextUsedBytes > budget.reservedBytes) {
    const maxByteChunk = reserveChunkSize(maxBytes, MAX_RESERVE_BYTES);
    // Scale the byte chunk to ~frameChunk frames of this size (capped by
    // maxByteChunk) so small control frames that hibernate frequently never
    // burn megabytes of byte-cap headroom per eviction.
    const byteChunk = Math.max(1, Math.min(maxByteChunk, bytes * frameChunk));
    let target = Math.max(nextUsedBytes, budget.reservedBytes + byteChunk);
    if (maxBytes > 0 && target > maxBytes) target = maxBytes;
    addBytes = target - budget.reservedBytes;
  }

  let addFrames = 0;
  if (nextUsedFrames > budget.reservedFrames) {
    let target = Math.max(nextUsedFrames, budget.reservedFrames + frameChunk);
    if (maxFrames > 0 && target > maxFrames) target = maxFrames;
    addFrames = target - budget.reservedFrames;
  }

  return { ok: true, addBytes, addFrames };
}

interface ChannelAccounting extends ChannelBudget {
  gen: number;
}

interface PairedSockets {
  gen: number;
  sockA: WebSocket;
  attA: Attachment;
  sockB: WebSocket;
  attB: Attachment;
}

/** A ledger row outlives its attempt's deadline by this much, so a failed release frees itself. */
const RESERVATION_GRACE_MS = 5_000;
const CURRENT = "current";
const LAST_GEN = "last_gen";

export class DataChannel extends DurableObject<Env> {
  private readonly limits: LendLimits;
  private lastGen = 0;
  /** True while a waiter reserves its pending slot before its 101. */
  private waiterReserving = false;
  /** In-memory paired reservation accounting for the active generation; lost on eviction. */
  private accounting: ChannelAccounting | null = null;
  /** In-memory paired socket + attachment cache for the active generation; lost on eviction. */
  private paired: PairedSockets | null = null;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.limits = lendLimitsFrom(env);
    void this.ctx.blockConcurrencyWhile(async () => {
      const saved = await this.ctx.storage.get<number>(LAST_GEN);
      if (typeof saved === "number" && saved > this.lastGen) this.lastGen = saved;
      for (const ws of this.ctx.getWebSockets()) {
        const a = this.att(ws);
        if (a && a.gen > this.lastGen) this.lastGen = a.gen;
      }
    });
  }

  private ledger() {
    return this.env.LEDGER.get(this.env.LEDGER.idFromName(LEDGER_OBJECT_NAME));
  }

  private att(ws: WebSocket): Attachment | null {
    return (ws.deserializeAttachment() as Attachment | null) ?? null;
  }

  private cachedAtt(ws: WebSocket): Attachment | null {
    const p = this.paired;
    if (p) {
      if (ws === p.sockA) return p.attA;
      if (ws === p.sockB) return p.attB;
    }
    return this.att(ws);
  }

  private setAtt(ws: WebSocket, att: Attachment): void {
    ws.serializeAttachment(att);
    const p = this.paired;
    if (!p) return;
    if (ws === p.sockA) {
      if (att.phase !== "paired" || att.gen !== p.gen) this.paired = null;
      else p.attA = att;
    } else if (ws === p.sockB) {
      if (att.phase !== "paired" || att.gen !== p.gen) this.paired = null;
      else p.attB = att;
    } else if (att.phase === "paired") {
      this.paired = null;
    }
  }

  /**
   * A generation above every earlier one of this channel: wall-clock
   * microseconds, bumped past the previous value persisted across eviction.
   */
  private nextGen(): number {
    this.lastGen = Math.max(this.lastGen + 1, Date.now() * 1000);
    return this.lastGen;
  }

  private live(gen?: number): WebSocket[] {
    return this.ctx.getWebSockets().filter((ws) => {
      const a = this.att(ws);
      return a !== null && a.phase !== "closed" && (gen === undefined || a.gen === gen);
    });
  }

  private reserve(key: string, gen: number, expiresMs: number): Promise<boolean> {
    return this.ledger()
      .reserveChannel(key, gen, expiresMs)
      .catch(() => false);
  }

  private release(key: string, gen: number): Promise<void> {
    return this.ledger()
      .releaseChannel(key, gen)
      .catch(() => {});
  }

  private activate(key: string, gen: number, expiresMs: number): Promise<boolean> {
    return this.ledger()
      .activateChannel(key, gen, expiresMs)
      .catch(() => false);
  }

  /**
   * Clears CURRENT and the DO alarm only if they still belong to `gen` and no
   * newer generation is live. Always awaited BEFORE any remote release RPC so a
   * replacement generation that arrives while release is in flight is never wiped.
   */
  private async clearLocalStateIfGen(gen: number): Promise<void> {
    const cur = await this.ctx.storage.get<Current>(CURRENT);
    if (!cur || cur.gen !== gen) return;
    if (this.live().some((ws) => this.att(ws)!.gen !== gen)) return;
    await Promise.all([this.ctx.storage.delete(CURRENT), this.ctx.storage.deleteAlarm()]);
  }

  override async fetch(request: Request): Promise<Response> {
    const bad = rejectNonWebSocket(request);
    if (bad) return bad;
    const q = new URL(request.url).searchParams;
    const key = q.get("key") ?? "";
    const rid = q.get("rid") ?? "";
    const role = q.get("role") as Role;
    const now = Date.now();
    const joiner = role === "host" || role === "claim";
    const waiterRole: Role = role === "claim" || role === "offer" ? "offer" : "caller";

    // The alarm may be late: end what already passed its deadline before
    // deciding whether a joiner can pair or a waiter can enter again.
    for (const ws of this.live()) {
      const a = this.att(ws)!;
      if (now < a.deadline) continue;
      if (a.phase === "waiting") {
        this.closeAttempt(a.gen, 1000, "lend wait timed out");
      } else if (a.phase === "paired") {
        this.closeAttempt(a.gen, 1008, "lend channel lifetime reached");
      }
    }

    const others = this.live();
    if (joiner) {
      if (others.length === 0) {
        if (this.waiterReserving) {
          // A waiter is still reserving its pending slot (before its 101), as
          // the Go broker holds the route in activeLend during the upgrade.
          return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
        }
        return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
      }
      const peer = others[0]!;
      const pa = this.att(peer)!;
      if (others.length > 1 || pa.role !== waiterRole || pa.phase !== "waiting") {
        return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
      }
      return this.pair(peer, pa, key, rid, role);
    }

    if (others.length > 0 || this.waiterReserving) {
      return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
    }
    // The Worker computed the deadline; one that expired in transit is refused,
    // never turned into a fresh wait.
    const rawDlStr = q.get("deadline") ?? "";
    const rawDl = Number(rawDlStr);
    if (!/^[1-9][0-9]*$/.test(rawDlStr) || !Number.isSafeInteger(rawDl) || rawDl <= now) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    return this.wait(key, rid, waiterRole, Math.min(rawDl, now + this.limits.maxWaitMs));
  }

  /** Seats the waiter and arms the alarm that ends its wait. */
  private async wait(key: string, rid: string, role: Role, deadline: number): Promise<Response> {
    // Complete the pending reservation BEFORE the 101, so a pending-cap race
    // is refused with 429 before upgrade (never 101 then 1013). While it is in
    // flight, waiterReserving refuses a duplicate waiter or an early joiner on
    // this key with 409.
    const gen = this.nextGen();
    this.waiterReserving = true;
    let reserved: boolean;
    try {
      reserved = await this.reserve(key, gen, deadline + RESERVATION_GRACE_MS);
    } finally {
      this.waiterReserving = false;
    }
    if (!reserved) {
      return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker pending lend rendezvous limit reached" });
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [role]);
    this.setAtt(server, {
      key,
      rid,
      gen,
      generation: gen,
      role,
      phase: "waiting",
      deadline,
      offerDeadline: deadline,
      bytes: 0,
      frames: 0,
    });
    if (role === "offer") {
      // Registered: acknowledge before any await, so a joiner that pairs at
      // the next await point can only splice frames after this one.
      server.send(LEND_READY_FRAME);
    }
    await Promise.all([
      this.ctx.storage.put<number | Current>({ [LAST_GEN]: this.lastGen, [CURRENT]: { key, gen, deadline } }),
      this.ctx.storage.setAlarm(deadline),
    ]);
    return new Response(null, { status: 101, webSocket: client });
  }

  /**
   * Pairs an arriving joiner with the waiting `peer`. Marks `peer` as `pairing`
   * synchronously (preventing a second joiner from racing) and completes
   * activation BEFORE accepting the joiner's socket, so an expiry alarm firing
   * mid-activation closes `peer` cleanly and the late joiner gets an immediate
   * HTTP refusal. The offer's own expiry is checked before and after
   * activation; only a paired channel gets the grace.
   */
  private async pair(peer: WebSocket, pa: Attachment, key: string, rid: string, role: Role): Promise<Response> {
    const { gen, deadline: offerDeadline } = pa;
    const deadline = offerDeadline + this.limits.pairedGraceMs;
    this.setAtt(peer, { ...pa, phase: "pairing" });

    if (!(await this.activate(key, gen, deadline + RESERVATION_GRACE_MS))) {
      await this.closeAttemptAndRelease(gen, 1013, "broker active lend channel limit reached");
      return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker active lend channel limit reached" });
    }
    const cur = this.att(peer);
    if (!cur || cur.phase === "closed" || Date.now() >= offerDeadline) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      // The waiter's own close may have released before the activation arrived.
      await this.release(key, gen);
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [role]);
    const paired: Attachment = { ...cur, phase: "paired", deadline };
    this.setAtt(peer, paired);
    this.setAtt(server, { ...paired, rid, role, bytes: 0, frames: 0 });

    await Promise.all([
      this.ctx.storage.put<number | Current>({ [LAST_GEN]: this.lastGen, [CURRENT]: { key, gen, deadline } }),
      this.ctx.storage.setAlarm(deadline),
    ]);
    return new Response(null, { status: 101, webSocket: client });
  }

  override async alarm(): Promise<void> {
    const cur = await this.ctx.storage.get<Current>(CURRENT);
    if (cur && this.live(cur.gen).length === 0) {
      // The sockets are gone without a close event (the object was evicted).
      // Clear local state BEFORE awaiting remote release so a replacement
      // generation arriving during the RPC is never wiped.
      await this.clearLocalStateIfGen(cur.gen);
      await this.release(cur.key, cur.gen);
    }
    const ws = this.live()[0];
    if (!ws) return;
    const a = this.att(ws)!;
    if (Date.now() < a.deadline) {
      await this.ctx.storage.setAlarm(a.deadline);
    } else if (a.phase === "paired") {
      await this.closeAttemptAndRelease(a.gen, 1008, "lend channel lifetime reached");
    } else {
      await this.closeAttemptAndRelease(a.gen, 1000, "lend wait timed out");
    }
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const a = this.cachedAtt(ws);
    if (!a || a.phase === "closed") return;
    const n = frameBytes(message);
    if (n > MAX_MESSAGE_BYTES) {
      this.closeAttempt(a.gen, 1009, "message too big");
      return;
    }
    if (a.phase !== "paired") {
      this.closeAttempt(a.gen, 1008, "no frames allowed before pairing");
      return;
    }
    this.relay(ws, message, n);
  }

  /**
   * Synchronizes in-memory paired accounting against durable socket attachments.
   * On cold start / eviction wake (or any external attachment change), unspent
   * reserved allowance is treated as spent so caps remain strictly eviction-safe.
   */
  private syncAccounting(gen: number, attBytes: number, attFrames: number): ChannelAccounting {
    if (
      !this.accounting ||
      this.accounting.gen !== gen ||
      this.accounting.reservedBytes !== attBytes ||
      this.accounting.reservedFrames !== attFrames
    ) {
      this.accounting = { gen, usedBytes: attBytes, reservedBytes: attBytes, usedFrames: attFrames, reservedFrames: attFrames };
    }
    return this.accounting;
  }

  /**
   * Resolves and caches the active paired sockets and attachments on cold start,
   * hibernation wake, or cache invalidation so steady-state frames avoid
   * per-frame `getWebSockets()` and JSON `deserializeAttachment()` calls.
   */
  private hydratePaired(from: WebSocket): PairedSockets | null {
    const a = this.att(from);
    if (!a || a.phase !== "paired") return null;
    const peer = this.live(a.gen).find((ws) => ws !== from);
    if (!peer) {
      this.closeAttempt(a.gen, 1000, "peer closed");
      return null;
    }
    this.paired = { gen: a.gen, sockA: from, attA: a, sockB: peer, attB: this.att(peer)! };
    return this.paired;
  }

  /**
   * Forwards one frame of `n` bytes from `from` to its partner after the
   * lifetime and the paired bidirectional byte/frame cap checks. Persists a
   * bounded reservation chunk before forwarding whenever the in-memory
   * allowance is exhausted.
   */
  private relay(from: WebSocket, message: string | ArrayBuffer, n: number): void {
    let p = this.paired;
    if (!p || (from !== p.sockA && from !== p.sockB)) {
      p = this.hydratePaired(from);
      if (!p) return;
    }
    const isA = from === p.sockA;
    const a = isA ? p.attA : p.attB;
    const peer = isA ? p.sockB : p.sockA;
    const pa = isA ? p.attB : p.attA;
    if (Date.now() >= a.deadline) {
      this.closeAttempt(a.gen, 1008, "lend channel lifetime reached");
      return;
    }

    const acc = this.syncAccounting(a.gen, a.bytes + pa.bytes, a.frames + pa.frames);
    const plan = planForwardReservation(acc, n, this.limits.maxBytes, this.limits.maxFrames);
    if (!plan.ok) {
      const kind = plan.exceeded === "bytes" ? "byte" : "frame";
      this.closeAttempt(a.gen, 1008, `lend channel ${kind} cap reached`);
      return;
    }
    if (plan.addBytes > 0 || plan.addFrames > 0) {
      this.setAtt(from, { ...a, bytes: a.bytes + plan.addBytes, frames: a.frames + plan.addFrames });
      acc.reservedBytes += plan.addBytes;
      acc.reservedFrames += plan.addFrames;
    }
    acc.usedBytes += n;
    acc.usedFrames += 1;

    try {
      peer.send(message);
    } catch {
      this.closeAttempt(a.gen, 1011, "peer write failed");
    }
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    this.endFrom(ws);
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    this.endFrom(ws);
  }

  /** Either side ending ends the splice for both. */
  private endFrom(ws: WebSocket): void {
    const a = this.cachedAtt(ws);
    if (!a || a.phase === "closed") return;
    this.setAtt(ws, { ...a, phase: "closed" });
    try {
      ws.close(1000, "peer closed");
    } catch {
      // already closing
    }
    this.closeAttempt(a.gen, 1000, "peer closed", a.key);
  }

  /** Synchronously marks and closes every live socket of attempt `gen`; returns its key or null. */
  private closeAttemptSockets(gen: number, code: number, reason: string, fallbackKey?: string): string | null {
    const socks = this.live(gen);
    if (socks.length === 0 && fallbackKey === undefined) return null;
    const key = socks.length > 0 ? this.att(socks[0]!)!.key : fallbackKey!;
    for (const ws of socks) {
      this.setAtt(ws, { ...this.att(ws)!, phase: "closed" });
      try {
        ws.close(code, reason);
      } catch {
        // already closing
      }
    }
    if (this.paired?.gen === gen) this.paired = null;
    if (this.accounting?.gen === gen) this.accounting = null;
    return key;
  }

  /**
   * Closes every live socket of attempt `gen`, clears local state only if it
   * still belongs to `gen`, and releases its reservation in ChannelLedger.
   */
  private closeAttempt(gen: number, code: number, reason: string, fallbackKey?: string): void {
    const key = this.closeAttemptSockets(gen, code, reason, fallbackKey);
    if (key === null) return;
    this.ctx.waitUntil(
      (async () => {
        await this.clearLocalStateIfGen(gen).catch(() => {});
        await this.release(key, gen);
      })(),
    );
  }

  /**
   * Async alarm-path variant: clears local state for `gen` BEFORE awaiting the
   * remote release RPC so a replacement generation arriving while the RPC is in
   * flight never has its alarm or CURRENT erased.
   */
  private async closeAttemptAndRelease(gen: number, code: number, reason: string): Promise<void> {
    const key = this.closeAttemptSockets(gen, code, reason);
    if (key === null) return;
    await this.clearLocalStateIfGen(gen).catch(() => {});
    await this.release(key, gen);
  }
}
