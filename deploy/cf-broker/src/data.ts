// DataChannel: one SQLite-backed Durable Object per `<lease_id>/<channel>`
// (`/v1/data`) or `/lend/<rid>` (`/v1/lend`) that pairs the host's and the
// caller's WebSockets and splices their frames opaquely, matching
// handleDataWS/handleLendWS in internal/broker/server.go and lend.go.
//
// The broker never sees plaintext: frames are end-to-end encrypted tunnel or
// mutually pinned TLS 1.3 bootstrap frames and are forwarded byte-for-byte
// with their text/binary type intact.
//
// `/v1/data` pairing moves through waiting -> pairing -> paired using a 20 s
// rendezvous timer (configurable via RENDEZVOUS_TIMEOUT_SEC) and bounded
// early-frame buffering. Each v0.4.0 relay lease opens two concurrent channels
// (`channel=data` and `channel=ctl`) as separate DataChannel objects.
//
// `/v1/lend` pairing is strictly caller-first:
//   - A host arriving with no live waiting caller is refused immediately (404)
//     without upgrading a WebSocket or waiting.
//   - A waiting caller holds a hibernatable WebSocket attachment
//     {rid, role, generation, deadline} and uses a Durable Object alarm (never
//     setTimeout) capped at 10 minutes, so waiting callers hibernate cleanly.
//   - Unpaired offers expire strictly at `offerExpiry` (`exp`), and no new
//     pairing is accepted after `offerExpiry`. Once paired before `offerExpiry`,
//     the channel survives until `offerExpiry + LEND_PAIRED_GRACE_SEC` (default
//     35 s) so post-Grant ICE/QUIC or relay path negotiation completes cleanly
//     within the existing byte/frame caps (spec §3).
//   - No frame is accepted before pairing completes (1008 policy violation).
//   - All Free-tier caps apply (pending, active, bytes, frames, and rate), with
//     lend reservations isolated from `/v1/data` quotas and bounded by the
//     active phase deadline.
//
// Each attempt carries a strictly increasing generation persisted in both
// socket attachments and DO storage, so a late RPC from an ended attempt can
// never grant, renew, or release another's reservation or wipe a replacement
// generation's local alarm/CURRENT state.

import { DurableObject } from "cloudflare:workers";
import { DataLimits, dataLimitsFrom, Env, LEDGER_OBJECT_NAME, MAX_DATA_MESSAGE_BYTES } from "./config";
import { Code, frameBytes, jsonResponse, rejectNonWebSocket } from "./http";

type Role = "host" | "caller" | "offer" | "claim";

/**
 * Broker ready acknowledgment sent once on a `role=offer` waiter, strictly
 * after its pending reservation and registration and before any spliced
 * frame. It is a text frame, so it can never be confused with the binary
 * TLS records that follow; `role=caller` waiters never receive it.
 */
export const LEND_READY_FRAME = "device-slot-lend-ready/1";
type ChannelMode = "data" | "lend";

interface DataAttachment {
  mode: ChannelMode;
  key: string;
  rid: string;
  /** Pairing attempt generation; 0 for a refused socket. */
  gen: number;
  /** Spec-aligned generation field on hibernatable attachments. */
  generation: number;
  role: Role;
  phase: "waiting" | "pairing" | "paired" | "closed";
  /**
   * Active phase deadline epoch ms:
   * - `/v1/lend` waiting/pairing: `offerExpiry` (<= 10 min wait)
   * - `/v1/lend` paired: `offerExpiry + lendPairedGraceMs` (capped by DATA_MAX_LIFETIME_SEC)
   * - `/v1/data`: DATA_MAX_LIFETIME_SEC, 0 = none
   */
  deadline: number;
  /** Original `/v1/lend` offer expiry epoch ms (strictly bounds pairing admission). */
  offerDeadline?: number;
  /** End of the active reservation last granted or renewed, epoch ms. */
  reservedUntil: number;
  last: number;
  bytes: number;
  frames: number;
}

/** The active or hibernating-wait attempt, kept in storage so the alarm can clean up after eviction. */
interface Current {
  key: string;
  gen: number;
  mode?: ChannelMode;
  deadline?: number;
}

/** Frames held for a `/v1/data` partner that has not connected yet. */
const MAX_EARLY_FRAMES = 256;
const MAX_EARLY_BYTES = 4 * 1024 * 1024;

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
export const LAST_ACTIVITY_QUANTUM_MS = 1_000;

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
 * configured cap so tight or tiny caps (such as /v1/lend or test guardrails)
 * never burn an entire cap on a single eviction.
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
  persistedLast: number;
  liveLast: number;
}

interface PairedSockets {
  gen: number;
  sockA: WebSocket;
  attA: DataAttachment;
  sockB: WebSocket;
  attB: DataAttachment;
}

/**
 * An active `/v1/data` channel's reservation in ChannelLedger lasts this long
 * and the alarm renews it at least every half of it. `/v1/lend` active
 * reservations are additionally bounded by the invitation's effective deadline
 * (+5 s grace) so a transient release failure cannot pin quota for 2 hours.
 */
const RESERVATION_MS = 2 * 3600_000;
const RENEW_MS = RESERVATION_MS / 2;
const LEND_RESERVATION_GRACE_MS = 5_000;
const CURRENT = "current";
const LAST_GEN = "last_gen";

export class DataChannel extends DurableObject<Env> {
  private readonly limits: DataLimits;
  private rendezvousTimer: ReturnType<typeof setTimeout> | undefined;
  private earlyGen = 0;
  private early: { from: WebSocket; m: string | ArrayBuffer }[] = [];
  private earlyBytes = 0;
  /** In-flight pending reservations by generation. */
  private readonly reserving = new Map<number, Promise<boolean>>();
  private lastGen = 0;
  /** True while a `/v1/lend` waiter reserves its pending slot before its 101. */
  private lendWaiterReserving = false;
  /** In-memory paired reservation accounting for the active generation; lost on eviction. */
  private accounting: ChannelAccounting | null = null;
  /** In-memory paired socket + attachment cache for the active generation; lost on eviction. */
  private paired: PairedSockets | null = null;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.limits = dataLimitsFrom(env);
    void this.ctx.blockConcurrencyWhile(async () => {
      const saved = await this.ctx.storage.get<number>(LAST_GEN);
      if (typeof saved === "number" && saved > this.lastGen) this.lastGen = saved;
      for (const ws of this.ctx.getWebSockets()) {
        const a = this.att(ws);
        if (!a) continue;
        if (a.gen > this.lastGen) this.lastGen = a.gen;
        if (a.mode === "data" && (a.phase === "waiting" || a.phase === "pairing") && a.gen > this.earlyGen) {
          this.earlyGen = a.gen;
        }
      }
    });
  }

  private ledger() {
    return this.env.LEDGER.get(this.env.LEDGER.idFromName(LEDGER_OBJECT_NAME));
  }

  private att(ws: WebSocket): DataAttachment | null {
    return (ws.deserializeAttachment() as DataAttachment | null) ?? null;
  }

  private cachedAtt(ws: WebSocket): DataAttachment | null {
    const p = this.paired;
    if (p) {
      if (ws === p.sockA) return p.attA;
      if (ws === p.sockB) return p.attB;
    }
    return this.att(ws);
  }

  private setAtt(ws: WebSocket, att: DataAttachment): void {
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

  /** Active reservation expiry: 2 h for /v1/data, bounded by deadline+5s for /v1/lend. */
  private reservationUntil(mode: ChannelMode, now: number, deadline: number): number {
    if (mode !== "lend") return now + RESERVATION_MS;
    const bound = deadline > 0 ? deadline : now + this.limits.lendMaxWaitMs + this.limits.lendPairedGraceMs;
    return Math.min(now + RESERVATION_MS, bound + LEND_RESERVATION_GRACE_MS);
  }

  /**
   * Computes the paired `/v1/lend` deadline: `offerExpiry + lendPairedGraceMs`
   * (spec §3), bounded by `DATA_MAX_LIFETIME_SEC` when enabled. Applied only
   * once pairing succeeds before `offerExpiry`; unpaired offers expire strictly
   * at `offerExpiry`.
   */
  private pairedLendDeadline(offerDeadline: number, now: number): number {
    const raw = offerDeadline > 0 ? offerDeadline + this.limits.lendPairedGraceMs : 0;
    const cap = this.limits.maxLifetimeMs > 0 ? now + this.limits.maxLifetimeMs : 0;
    if (raw > 0 && cap > 0) return Math.min(raw, cap);
    return raw || cap;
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
    const url = new URL(request.url);
    if (url.pathname === "/v1/lend") {
      return this.fetchLend(request, url);
    }
    return this.fetchData(request, url);
  }

  private async fetchData(request: Request, url: URL): Promise<Response> {
    const bad = rejectNonWebSocket(request);
    if (bad) return bad;
    const key = url.searchParams.get("key") ?? "";
    const role = url.searchParams.get("role") as Role;

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [role]);
    const now = Date.now();
    const base: DataAttachment = {
      mode: "data",
      key,
      rid: "",
      gen: 0,
      generation: 0,
      role,
      phase: "waiting",
      deadline: 0,
      reservedUntil: 0,
      last: now,
      bytes: 0,
      frames: 0,
    };
    const upgraded = new Response(null, { status: 101, webSocket: client });

    // Decide synchronously (no await) so two peers arriving together cannot
    // both believe they are first.
    const others = this.live().filter((ws) => ws !== server);
    if (others.length === 0) {
      this.firstData(server, base);
      return upgraded;
    }
    const peer = others[0]!;
    const pa = this.att(peer)!;
    if (others.length > 1 || pa.mode !== "data" || pa.role === role || pa.phase !== "waiting") {
      // Duplicate role or a third socket: refused like the Go broker's
      // second-peer checks (accept, then close).
      this.setAtt(server, { ...base, phase: "closed" });
      server.close(1008, "data channel already has this peer");
      return upgraded;
    }
    await this.second(server, peer, { ...base, gen: pa.gen, generation: pa.gen });
    return upgraded;
  }

  /**
   * `/v1/lend` handler: caller-first hibernatable wait with alarm cleanup and
   * immediate pre-upgrade refusal for hosts arriving with no waiting caller.
   */
  private async fetchLend(request: Request, url: URL): Promise<Response> {
    const bad = rejectNonWebSocket(request);
    if (bad) return bad;
    const key = url.searchParams.get("key") ?? "";
    const rid = url.searchParams.get("rid") ?? "";
    const role = url.searchParams.get("role") as Role;
    const now = Date.now();
    const joiner = role === "host" || role === "claim";
    const waiterRole: Role = role === "claim" || role === "offer" ? "offer" : "caller";

    // Evict any lend socket whose active phase deadline already passed before
    // deciding whether a host can pair or a caller can re-enter:
    //   - waiting offers expire strictly at offerExpiry (no late pairing);
    //   - paired channels expire at offerExpiry + pairedGrace.
    for (const ws of this.live()) {
      const a = this.att(ws)!;
      if (a.mode !== "lend" || a.deadline <= 0 || now < a.deadline) continue;
      if (a.phase === "waiting") {
        this.closeAttempt(a.gen, 1000, "lend wait timed out");
      } else if (a.phase === "paired") {
        this.closeAttempt(a.gen, 1008, "lend channel lifetime reached");
      }
    }

    const others = this.live();
    if (joiner) {
      if (others.length === 0) {
        if (this.lendWaiterReserving) {
          // A waiter is still reserving its pending slot (before its 101), as
          // the Go broker holds the route in activeLend during the upgrade.
          return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
        }
        return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
      }
      const peer = others[0]!;
      const pa = this.att(peer)!;
      if (others.length > 1 || pa.mode !== "lend" || pa.role !== waiterRole || pa.phase !== "waiting") {
        return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
      }
      return this.pairLendHost(peer, pa, key, rid, role);
    }

    // role === "caller" | "offer": require a valid future deadline computed by
    // the Worker ingress (never turn an expired-in-transit deadline into a
    // fresh 10-min wait).
    if (others.length > 0 || this.lendWaiterReserving) {
      return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
    }
    const rawDlStr = url.searchParams.get("deadline") ?? "";
    const rawDl = Number(rawDlStr);
    if (!/^[1-9][0-9]*$/.test(rawDlStr) || !Number.isSafeInteger(rawDl) || rawDl <= now) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    const deadline = Math.min(rawDl, now + this.limits.lendMaxWaitMs);

    // Complete the pending reservation BEFORE the 101, so a pending-cap race
    // is refused with 429 before upgrade (never 101 then 1013). While it is in
    // flight, lendWaiterReserving refuses a duplicate waiter or an early
    // joiner on this key with 409.
    const gen = this.nextGen();
    this.lendWaiterReserving = true;
    let reserved: boolean;
    try {
      reserved = await this.reserve(key, gen, deadline + LEND_RESERVATION_GRACE_MS);
    } finally {
      this.lendWaiterReserving = false;
    }
    if (!reserved) {
      return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker pending lend rendezvous limit reached" });
    }
    if (this.live().length > 0) {
      void this.release(key, gen);
      return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [waiterRole]);
    const att: DataAttachment = {
      mode: "lend",
      key,
      rid,
      gen,
      generation: gen,
      role: waiterRole,
      phase: "waiting",
      deadline,
      offerDeadline: deadline,
      reservedUntil: 0,
      last: now,
      bytes: 0,
      frames: 0,
    };
    this.setAtt(server, att);
    if (waiterRole === "offer") {
      // Registered: acknowledge before any await, so a joiner that pairs at
      // the next await point can only splice frames after this one.
      server.send(LEND_READY_FRAME);
    }
    await this.firstLend(server, att);
    return new Response(null, { status: 101, webSocket: client });
  }

  /**
   * First `/v1/data` peer: synchronously assigns the generation, arms the
   * rendezvous timer, and starts `reserveChannel` (recorded in `this.reserving`
   * so a racing partner awaits it), then settles `1013` pending-cap refusal or
   * `LAST_GEN` persistence in `ctx.waitUntil` so `101` returns without waiting
   * on the cross-DO ledger RTT.
   */
  private firstData(server: WebSocket, base: DataAttachment): void {
    const gen = this.nextGen();
    this.paired = null;
    this.setAtt(server, { ...base, gen, generation: gen });
    this.earlyGen = gen;
    this.early = [];
    this.earlyBytes = 0;
    if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
    this.rendezvousTimer = setTimeout(() => this.rendezvousExpired(gen), this.limits.rendezvousMs);
    const pendingUntil = base.last + this.limits.rendezvousMs + 5_000;
    const reserved = this.reserve(base.key, gen, pendingUntil);
    this.reserving.set(gen, reserved);
    this.ctx.waitUntil(this.settleFirstData(server, base.key, gen, pendingUntil, reserved));
  }

  private async settleFirstData(
    server: WebSocket,
    key: string,
    gen: number,
    pendingUntil: number,
    reserved: Promise<boolean>,
  ): Promise<void> {
    const ok = await reserved;
    this.reserving.delete(gen);
    if (!ok) {
      // Pending-rendezvous capacity reached (the Go broker accepts and drops
      // the socket), or a newer attempt already holds the key.
      this.closeAttempt(gen, 1013, "broker pending rendezvous limit reached");
      return;
    }
    if (this.live(gen).length === 0) {
      // Closed while the reservation was in flight; its own release may
      // have reached ChannelLedger first.
      await this.release(key, gen);
      return;
    }
    const cur = this.att(server);
    if (cur && cur.gen === gen && cur.phase === "waiting") {
      this.setAtt(server, { ...cur, reservedUntil: pendingUntil });
    }
    try {
      await this.ctx.storage.put<number>(LAST_GEN, Math.max(gen, this.lastGen));
    } catch {
      // Evicted after reservation; constructor recovers gen from live socket attachments.
    }
  }

  /**
   * First `/v1/lend` peer (the waiter: `caller` or `offer`), whose pending
   * slot fetchLend already reserved before the 101: stores the attempt and
   * monotonic generation, and arms a DO alarm at `deadline` with zero
   * setTimeout timers so the object hibernates cleanly while waiting.
   */
  private async firstLend(server: WebSocket, att: DataAttachment): Promise<void> {
    const { key, gen, deadline } = att;
    if (this.live(gen).length === 0) {
      void this.release(key, gen);
      return;
    }
    // If a host already started pairing while reserveChannel was in flight,
    // pairLendHost() owns CURRENT and the alarm; never overwrite it.
    const curAtt = this.att(server);
    if (!curAtt || curAtt.phase !== "waiting" || curAtt.gen !== gen) {
      await this.ctx.storage.put<number>(LAST_GEN, Math.max(gen, this.lastGen));
      return;
    }
    await Promise.all([
      this.ctx.storage.put<number | Current>({
        [LAST_GEN]: Math.max(gen, this.lastGen),
        [CURRENT]: { key, gen, mode: "lend", deadline },
      }),
      this.ctx.storage.setAlarm(deadline),
    ]);
  }

  /**
   * Pairs an arriving `/v1/lend` host with the waiting caller `peer`. Marks
   * `peer` as `pairing` synchronously (preventing a second host from racing)
   * and completes activation BEFORE creating/accepting the host's WebSocketPair,
   * so an expiry alarm firing mid-activation closes `peer` cleanly and the late
   * host receives an immediate HTTP refusal without an orphaned WebSocketPair.
   *
   * Pairing admission is checked strictly against `offerExpiry` (`pa.deadline`)
   * both before and after activation; only once paired does the deadline extend
   * to `offerExpiry + lendPairedGraceMs` (spec §3).
   */
  private async pairLendHost(peer: WebSocket, pa: DataAttachment, key: string, rid: string, joinRole: Role): Promise<Response> {
    const gen = pa.gen;
    const offerDeadline = pa.deadline;
    this.setAtt(peer, { ...pa, phase: "pairing" });
    if (offerDeadline > 0) {
      await Promise.all([
        this.ctx.storage.put<Current>(CURRENT, { key, gen, mode: "lend", deadline: offerDeadline }),
        this.ctx.storage.setAlarm(offerDeadline),
      ]);
    }

    const reserved = await (this.reserving.get(gen) ?? Promise.resolve(true));
    if (!reserved || this.live(gen).length === 0) {
      this.closeAttempt(gen, 1000, "peer closed");
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }
    const nowBeforeActivate = Date.now();
    const peerBefore = this.att(peer);
    const activeOfferDeadline = peerBefore?.deadline ?? offerDeadline;
    if (
      !peerBefore ||
      peerBefore.phase === "closed" ||
      (activeOfferDeadline > 0 && nowBeforeActivate >= activeOfferDeadline)
    ) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }
    const pairedDeadline = this.pairedLendDeadline(activeOfferDeadline, nowBeforeActivate);
    if (pairedDeadline > 0 && nowBeforeActivate >= pairedDeadline) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }

    const reservedUntil = this.reservationUntil("lend", nowBeforeActivate, pairedDeadline);
    const granted = await this.activate(key, gen, reservedUntil);
    if (!granted) {
      await this.closeAttemptAndRelease(gen, 1013, "broker active lend channel limit reached");
      return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker active lend channel limit reached" });
    }

    const now = Date.now();
    const curPeer = this.att(peer);
    const curOfferDeadline = curPeer?.deadline ?? activeOfferDeadline;
    let finalPairedDeadline = this.pairedLendDeadline(curOfferDeadline, now);
    if (pairedDeadline > 0 && (finalPairedDeadline === 0 || finalPairedDeadline > pairedDeadline)) {
      finalPairedDeadline = pairedDeadline;
    }
    if (
      !curPeer ||
      curPeer.phase === "closed" ||
      this.live(gen).length === 0 ||
      (curOfferDeadline > 0 && now >= curOfferDeadline) ||
      (finalPairedDeadline > 0 && now >= finalPairedDeadline)
    ) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      await this.release(key, gen);
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [joinRole]);
    this.setAtt(peer, {
      ...curPeer,
      phase: "paired",
      offerDeadline: curOfferDeadline,
      deadline: finalPairedDeadline,
      reservedUntil,
      last: now,
    });
    this.setAtt(server, {
      mode: "lend",
      key,
      rid,
      gen,
      generation: gen,
      role: joinRole,
      phase: "paired",
      offerDeadline: curOfferDeadline,
      deadline: finalPairedDeadline,
      reservedUntil,
      last: now,
      bytes: 0,
      frames: 0,
    });
    this.paired = null;

    await Promise.all([
      this.ctx.storage.put<number | Current>({
        [LAST_GEN]: Math.max(gen, this.lastGen),
        [CURRENT]: { key, gen, mode: "lend", deadline: finalPairedDeadline },
      }),
      this.armAlarm(now, finalPairedDeadline, now),
    ]);
    return new Response(null, { status: 101, webSocket: client });
  }

  /** The partner arrived (`/v1/data`): take an active slot, then start forwarding. */
  private async second(server: WebSocket, peer: WebSocket, base: DataAttachment): Promise<void> {
    const { key, gen } = base;
    const peerPrev = this.att(peer)!;
    const unconfirmedAfterEvict = peerPrev.reservedUntil === 0 && !this.reserving.has(gen);
    this.setAtt(server, { ...base, phase: "pairing" });
    this.setAtt(peer, { ...peerPrev, phase: "pairing" });

    const reserved = await (this.reserving.get(gen) ?? Promise.resolve(true));
    if (!reserved) {
      this.closeAttempt(gen, 1013, "broker pending rendezvous limit reached");
      return;
    }
    if (this.live(gen).length < 2) {
      this.closeAttempt(gen, 1000, "peer closed");
      return;
    }
    const nowBeforeActivate = Date.now();
    const reservedUntil = this.reservationUntil("data", nowBeforeActivate, 0);
    let granted = await this.activate(key, gen, reservedUntil);
    if (!granted && unconfirmedAfterEvict) {
      // DO was evicted before settleFirstData confirmed reserveChannel: recover
      // if pending capacity allows, or surface the pending-cap 1013 refusal.
      const lateReserved = await this.reserve(key, gen, nowBeforeActivate + this.limits.rendezvousMs + 5_000);
      if (!lateReserved) {
        this.closeAttempt(gen, 1013, "broker pending rendezvous limit reached");
        return;
      }
      granted = await this.activate(key, gen, reservedUntil);
    }
    if (!granted) {
      this.closeAttempt(gen, 1013, "broker active data channel limit reached");
      return;
    }
    if (this.live(gen).length < 2) {
      // Closed while activation was in flight; release again in case the
      // close's own release reached ChannelLedger first.
      this.closeAttempt(gen, 1000, "peer closed");
      void this.release(key, gen);
      return;
    }

    // Committed: mark both paired and flush what was held (for /v1/data), all
    // before the next await so no live frame can overtake a held one.
    const now = Date.now();
    const deadline = this.limits.maxLifetimeMs > 0 ? now + this.limits.maxLifetimeMs : 0;
    for (const ws of this.live(gen)) {
      this.setAtt(ws, { ...this.att(ws)!, phase: "paired", deadline, reservedUntil, last: now });
    }
    let held: { from: WebSocket; m: string | ArrayBuffer }[] = [];
    if (this.earlyGen === gen) {
      if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
      this.rendezvousTimer = undefined;
      held = this.early.splice(0);
      this.earlyBytes = 0;
      this.earlyGen = 0;
    }
    for (const { from, m } of held) {
      if (!this.relay(from, m, now)) return;
    }
    this.paired = null;
    await Promise.all([
      this.ctx.storage.put<number | Current>({
        [LAST_GEN]: Math.max(gen, this.lastGen),
        [CURRENT]: { key, gen, mode: "data", deadline },
      }),
      this.armAlarm(now, deadline, now),
    ]);
  }

  private rendezvousExpired(gen: number): void {
    if (this.earlyGen !== gen) return;
    this.rendezvousTimer = undefined;
    this.earlyGen = 0;
    const socks = this.live(gen);
    if (socks.length > 0 && socks.every((ws) => this.att(ws)!.phase !== "paired")) {
      this.closeAttempt(gen, 1000, "rendezvous timed out");
    }
  }

  /** Next wake: lifetime deadline, idle deadline, or reservation renewal. */
  private async armAlarm(now: number, deadline: number, last: number): Promise<void> {
    const idleAt = this.limits.idleTimeoutMs > 0 ? last + this.limits.idleTimeoutMs : 0;
    const next = [deadline, idleAt, now + RENEW_MS].filter((t) => t > 0);
    await this.ctx.storage.setAlarm(Math.min(...next));
  }

  override async alarm(): Promise<void> {
    this.paired = null;
    const allLive = this.live();
    const cur = await this.ctx.storage.get<Current>(CURRENT);
    if (cur && !allLive.some((ws) => this.att(ws)!.gen === cur.gen)) {
      // The sockets are gone without a close event (the object was evicted).
      // Clear local state BEFORE awaiting remote release so a replacement
      // generation arriving during the RPC is never wiped.
      await this.clearLocalStateIfGen(cur.gen);
      await this.release(cur.key, cur.gen);
    }

    const liveAfterOrphan = this.live();
    const pendingLend = liveAfterOrphan.filter((ws) => {
      const a = this.att(ws)!;
      return a.mode === "lend" && (a.phase === "waiting" || a.phase === "pairing");
    });
    if (pendingLend.length > 0) {
      const w = this.att(pendingLend[0]!)!;
      const now = Date.now();
      if (w.deadline > 0 && now >= w.deadline) {
        await this.closeAttemptAndRelease(w.gen, 1000, "lend wait timed out");
      } else if (w.deadline > 0) {
        await this.ctx.storage.setAlarm(w.deadline);
      }
      return;
    }

    const paired = liveAfterOrphan.filter((ws) => this.att(ws)!.phase === "paired");
    if (paired.length === 0) return;
    const a = this.att(paired[0]!)!;
    const label = a.mode === "lend" ? "lend channel" : "data channel";
    const now = Date.now();
    if (a.deadline > 0 && now >= a.deadline) {
      await this.closeAttemptAndRelease(a.gen, 1008, `${label} lifetime reached`);
      return;
    }
    const attLast = Math.max(...paired.map((ws) => this.att(ws)!.last));
    const last = this.effectiveLast(a.gen, attLast);
    if (this.limits.idleTimeoutMs > 0 && now - last >= this.limits.idleTimeoutMs) {
      await this.closeAttemptAndRelease(a.gen, 1008, `${label} idle timeout`);
      return;
    }
    const reservedUntil = this.reservationUntil(a.mode, now, a.deadline);
    // A failed call leaves the current reservation for the next alarm to renew.
    const renewed = await this.ledger()
      .renewChannel(a.key, a.gen, reservedUntil)
      .catch(() => null);
    if (renewed === false) {
      // The reservation lapsed or was taken over: this pair is no longer
      // counted, so it may not keep running.
      await this.closeAttemptAndRelease(a.gen, 1013, `${label} reservation lapsed`);
      return;
    }
    const socks = this.live(a.gen);
    if (socks.length === 0) {
      // Closed while the renewal was in flight.
      await this.release(a.key, a.gen);
      return;
    }
    if (renewed) {
      for (const ws of socks) {
        const cur = this.att(ws)!;
        this.setAtt(ws, { ...cur, reservedUntil, last: Math.max(cur.last, last) });
      }
      if (this.accounting && this.accounting.gen === a.gen) {
        this.accounting.persistedLast = Math.max(this.accounting.persistedLast, last);
      }
    } else {
      const curAttLast = Math.max(...socks.map((ws) => this.att(ws)!.last));
      if (last > curAttLast) {
        const first = socks[0]!;
        const cur = this.att(first)!;
        this.setAtt(first, { ...cur, last });
        if (this.accounting && this.accounting.gen === a.gen) {
          this.accounting.persistedLast = Math.max(this.accounting.persistedLast, last);
        }
      }
    }
    await this.armAlarm(now, a.deadline, last);
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const a = this.cachedAtt(ws);
    if (!a || a.phase === "closed") return;
    const n = frameBytes(message);
    if (n > MAX_DATA_MESSAGE_BYTES) {
      this.closeAttempt(a.gen, 1009, "message too big");
      return;
    }
    if (a.phase !== "paired") {
      if (a.mode === "lend") {
        // Spec §4: no frame is accepted on /v1/lend before pairing completes.
        this.closeAttempt(a.gen, 1008, "no frames allowed before pairing");
        return;
      }
      if (this.earlyGen !== a.gen) return;
      if (this.early.length >= MAX_EARLY_FRAMES || this.earlyBytes + n > MAX_EARLY_BYTES) {
        this.closeAttempt(a.gen, 1008, "too much data before the peer connected");
        return;
      }
      this.early.push({ from: ws, m: message });
      this.earlyBytes += n;
      return;
    }
    this.relay(ws, message, Date.now(), n);
  }

  /** Quantization interval for persisted `last` activity timestamps (at most 1 s). */
  private lastActivityQuantumMs(): number {
    if (this.limits.idleTimeoutMs > 0) {
      return Math.max(1, Math.min(LAST_ACTIVITY_QUANTUM_MS, Math.floor(this.limits.idleTimeoutMs / 2)));
    }
    return LAST_ACTIVITY_QUANTUM_MS;
  }

  /**
   * Synchronizes in-memory paired accounting against durable socket attachments.
   * On cold start / eviction wake (or any external attachment change), unspent
   * reserved allowance is treated as spent so caps remain strictly eviction-safe.
   */
  private syncAccounting(gen: number, attBytes: number, attFrames: number, attLast: number): ChannelAccounting {
    if (
      !this.accounting ||
      this.accounting.gen !== gen ||
      this.accounting.reservedBytes !== attBytes ||
      this.accounting.reservedFrames !== attFrames
    ) {
      this.accounting = {
        gen,
        usedBytes: attBytes,
        reservedBytes: attBytes,
        usedFrames: attFrames,
        reservedFrames: attFrames,
        persistedLast: attLast,
        liveLast: attLast,
      };
      return this.accounting;
    }
    if (this.accounting.persistedLast !== attLast) {
      this.accounting.persistedLast = attLast;
      this.accounting.liveLast = attLast;
    }
    return this.accounting;
  }

  private effectiveLast(gen: number, attLast: number): number {
    if (!this.accounting || this.accounting.gen !== gen) return attLast;
    if (this.accounting.persistedLast !== attLast) {
      this.accounting.persistedLast = attLast;
      this.accounting.liveLast = attLast;
      return attLast;
    }
    return Math.max(attLast, this.accounting.liveLast);
  }

  /**
   * Resolves and caches the active paired sockets and attachments on cold start,
   * hibernation wake, or cache invalidation so steady-state frames avoid
   * per-frame `getWebSockets()` and JSON `deserializeAttachment()` calls.
   */
  private hydratePaired(from: WebSocket): PairedSockets | null {
    const a = this.att(from);
    if (!a || a.phase !== "paired") return null;
    let peer: WebSocket | undefined;
    let pa: DataAttachment | null = null;
    for (const ws of this.ctx.getWebSockets()) {
      if (ws === from) continue;
      const cand = this.att(ws);
      if (cand !== null && cand.phase !== "closed" && cand.gen === a.gen) {
        peer = ws;
        pa = cand;
        break;
      }
    }
    if (!peer || !pa) {
      this.closeAttempt(a.gen, 1000, "peer closed");
      return null;
    }
    const entry: PairedSockets = { gen: a.gen, sockA: from, attA: a, sockB: peer, attB: pa };
    if (pa.phase === "paired") {
      this.paired = entry;
    }
    return entry;
  }

  /**
   * Forwards one frame from `from` to its partner after the lifetime,
   * reservation, idle, and paired bidirectional byte/frame cap checks.
   * Persists a bounded reservation chunk before forwarding whenever the
   * in-memory allowance is exhausted or `last` quantization expires.
   * Returns false once the channel is closed.
   */
  private relay(from: WebSocket, message: string | ArrayBuffer, now: number, precomputedBytes?: number): boolean {
    let p = this.paired;
    let isA = false;
    if (p && from === p.sockA) {
      isA = true;
    } else if (!p || from !== p.sockB) {
      p = this.hydratePaired(from);
      if (!p) return false;
      isA = from === p.sockA;
    }
    const a = isA ? p.attA : p.attB;
    const peer = isA ? p.sockB : p.sockA;
    const pa = isA ? p.attB : p.attA;
    if (a.phase !== "paired") return false;
    const label = a.mode === "lend" ? "lend channel" : "data channel";
    if (a.deadline > 0 && now >= a.deadline) {
      this.closeAttempt(a.gen, 1008, `${label} lifetime reached`);
      return false;
    }
    if (now >= Math.min(a.reservedUntil, pa.reservedUntil)) {
      // The alarm did not renew in time; uncounted traffic must not flow.
      this.closeAttempt(a.gen, 1013, `${label} reservation lapsed`);
      return false;
    }

    const attBytes = a.bytes + pa.bytes;
    const attFrames = a.frames + pa.frames;
    const attLast = Math.max(a.last, pa.last);
    const acc = this.syncAccounting(a.gen, attBytes, attFrames, attLast);

    if (this.limits.idleTimeoutMs > 0 && now - acc.liveLast >= this.limits.idleTimeoutMs) {
      this.closeAttempt(a.gen, 1008, `${label} idle timeout`);
      return false;
    }

    const n = precomputedBytes ?? frameBytes(message);
    const maxBytes = a.mode === "lend" ? this.limits.lendMaxBytes : this.limits.maxBytes;
    const maxFrames = a.mode === "lend" ? this.limits.lendMaxFrames : this.limits.maxFrames;
    const plan = planForwardReservation(acc, n, maxBytes, maxFrames);
    if (!plan.ok) {
      const kind = plan.exceeded === "bytes" ? "byte" : "frame";
      this.closeAttempt(a.gen, 1008, `${label} ${kind} cap reached`);
      return false;
    }

    const persistLast = now - acc.persistedLast >= this.lastActivityQuantumMs();
    if (plan.addBytes > 0 || plan.addFrames > 0 || persistLast) {
      const nextLast = Math.max(a.last, now);
      this.setAtt(from, {
        ...a,
        last: nextLast,
        bytes: a.bytes + plan.addBytes,
        frames: a.frames + plan.addFrames,
      });
      acc.reservedBytes += plan.addBytes;
      acc.reservedFrames += plan.addFrames;
      acc.persistedLast = Math.max(attLast, nextLast);
    }

    acc.usedBytes += n;
    acc.usedFrames += 1;
    acc.liveLast = Math.max(acc.liveLast, now);

    try {
      peer.send(message);
    } catch {
      this.closeAttempt(a.gen, 1011, "peer write failed");
      return false;
    }
    return true;
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    this.endFrom(ws);
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    this.endFrom(ws);
  }

  /** Either side ending ends the splice for both, as in spliceDataPair. */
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
    if (this.earlyGen === gen) {
      if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
      this.rendezvousTimer = undefined;
      this.early = [];
      this.earlyBytes = 0;
      this.earlyGen = 0;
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
        if (gen !== 0) await this.release(key, gen);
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
    if (gen !== 0) await this.release(key, gen);
  }
}
