// DataChannel: one SQLite-backed Durable Object per `<lease_id>/<channel>`
// (`/v1/data`) or `/lend/<rid>` (`/v1/lend`) that pairs the host's and the
// caller's WebSockets and splices their frames opaquely, matching
// handleDataWS/handleLendWS in internal/broker/server.go and lend.go.
//
// The broker never sees plaintext: frames are end-to-end encrypted tunnel or
// mutually pinned TLS 1.3 bootstrap frames and are forwarded byte-for-byte
// with their text/binary type intact.
//
// `/v1/data` pairing moves through waiting -> pairing -> paired using a 15 s
// rendezvous timer and bounded early-frame buffering.
//
// `/v1/lend` pairing is strictly caller-first:
//   - A host arriving with no live waiting caller is refused immediately (404)
//     without upgrading a WebSocket or waiting.
//   - A waiting caller holds a hibernatable WebSocket attachment
//     {rid, role, generation, deadline} and uses a Durable Object alarm (never
//     setTimeout) capped at 10 minutes, so waiting callers hibernate cleanly.
//   - No frame is accepted before pairing completes (1008 policy violation).
//   - All Free-tier caps apply (pending, active, bytes, frames, and rate), with
//     lend reservations isolated from `/v1/data` quotas and bounded by the
//     effective bootstrap deadline.
//
// Each attempt carries a strictly increasing generation persisted in both
// socket attachments and DO storage, so a late RPC from an ended attempt can
// never grant, renew, or release another's reservation or wipe a replacement
// generation's local alarm/CURRENT state.

import { DurableObject } from "cloudflare:workers";
import { CONTROL_OBJECT_NAME, DataLimits, dataLimitsFrom, Env, MAX_DATA_MESSAGE_BYTES } from "./config";
import { frameBytes, jsonResponse, rejectNonWebSocket } from "./control";
import { Code } from "./wire";

type Role = "host" | "caller";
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
  /** Absolute deadline epoch ms (for /v1/lend: <= 10 min wait/bootstrap; for /v1/data: DATA_MAX_LIFETIME_SEC, 0 = none). */
  deadline: number;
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
 * An active `/v1/data` channel's reservation in ControlBroker lasts this long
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
  private early: { from: WebSocket; m: string | ArrayBuffer }[] = [];
  private earlyBytes = 0;
  /** In-flight pending reservations by generation. */
  private readonly reserving = new Map<number, Promise<boolean>>();
  private lastGen = 0;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.limits = dataLimitsFrom(env);
    void this.ctx.blockConcurrencyWhile(async () => {
      const saved = await this.ctx.storage.get<number>(LAST_GEN);
      if (typeof saved === "number" && saved > this.lastGen) this.lastGen = saved;
      for (const ws of this.ctx.getWebSockets()) {
        const a = this.att(ws);
        if (a && a.gen > this.lastGen) this.lastGen = a.gen;
      }
    });
  }

  private control() {
    return this.env.CONTROL.get(this.env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
  }

  private att(ws: WebSocket): DataAttachment | null {
    return (ws.deserializeAttachment() as DataAttachment | null) ?? null;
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

  private release(key: string, gen: number): Promise<void> {
    return this.control()
      .releaseChannel(key, gen)
      .catch(() => {});
  }

  private activate(key: string, gen: number, expiresMs: number): Promise<boolean> {
    return this.control()
      .activateChannel(key, gen, expiresMs)
      .catch(() => false);
  }

  /** Active reservation expiry: 2 h for /v1/data, bounded by deadline+5s for /v1/lend. */
  private reservationUntil(mode: ChannelMode, now: number, deadline: number): number {
    if (mode !== "lend") return now + RESERVATION_MS;
    const bound = deadline > 0 ? deadline : now + this.limits.lendMaxWaitMs;
    return Math.min(now + RESERVATION_MS, bound + LEND_RESERVATION_GRACE_MS);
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
    await this.ctx.storage.delete(CURRENT);
    await this.ctx.storage.deleteAlarm();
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
      await this.firstData(server, base);
      return upgraded;
    }
    const peer = others[0]!;
    const pa = this.att(peer)!;
    if (others.length > 1 || pa.mode !== "data" || pa.role === role || pa.phase !== "waiting") {
      // Duplicate role or a third socket: refused like the Go broker's
      // second-peer checks (accept, then close).
      server.serializeAttachment({ ...base, phase: "closed" } satisfies DataAttachment);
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

    // Evict any waiting lend caller whose deadline already passed before
    // deciding whether a host can pair or a caller can re-enter.
    for (const ws of this.live()) {
      const a = this.att(ws)!;
      if (a.mode === "lend" && a.phase === "waiting" && a.deadline > 0 && now >= a.deadline) {
        this.closeAttempt(a.gen, 1000, "lend wait timed out");
      }
    }

    const others = this.live();
    if (role === "host") {
      if (others.length === 0) {
        return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
      }
      const peer = others[0]!;
      const pa = this.att(peer)!;
      if (others.length > 1 || pa.mode !== "lend" || pa.role !== "caller" || pa.phase !== "waiting") {
        return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
      }
      return this.pairLendHost(peer, pa, key, rid);
    }

    // role === "caller": require a valid future deadline computed by the Worker
    // ingress (never turn an expired-in-transit deadline into a fresh 10-min wait).
    if (others.length > 0) {
      return jsonResponse(409, { ok: false, code: Code.ResourceLocked, error: "lend route already occupied" });
    }
    const rawDlStr = url.searchParams.get("deadline") ?? "";
    const rawDl = Number(rawDlStr);
    if (!/^[1-9][0-9]*$/.test(rawDlStr) || !Number.isSafeInteger(rawDl) || rawDl <= now) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    const deadline = Math.min(rawDl, now + this.limits.lendMaxWaitMs);

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [role]);
    const gen = this.nextGen();
    const att: DataAttachment = {
      mode: "lend",
      key,
      rid,
      gen,
      generation: gen,
      role: "caller",
      phase: "waiting",
      deadline,
      reservedUntil: 0,
      last: now,
      bytes: 0,
      frames: 0,
    };
    server.serializeAttachment(att);
    await this.firstLend(server, att);
    return new Response(null, { status: 101, webSocket: client });
  }

  /** First `/v1/data` peer: reserve a pending rendezvous slot with a 15 s timer. */
  private async firstData(server: WebSocket, base: DataAttachment): Promise<void> {
    const gen = this.nextGen();
    server.serializeAttachment({ ...base, gen, generation: gen } satisfies DataAttachment);
    this.early = [];
    this.earlyBytes = 0;
    if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
    this.rendezvousTimer = setTimeout(() => this.rendezvousExpired(gen), this.limits.rendezvousMs);
    const reserved = this.control()
      .reserveChannel(base.key, gen, base.last + this.limits.rendezvousMs + 5_000)
      .catch(() => false);
    this.reserving.set(gen, reserved);
    const ok = await reserved;
    this.reserving.delete(gen);
    if (!ok) {
      // Pending-rendezvous capacity reached (the Go broker accepts and drops
      // the socket), or a newer attempt already holds the key.
      this.closeAttempt(gen, 1013, "broker pending rendezvous limit reached");
    } else if (this.live(gen).length === 0) {
      // Closed while the reservation was in flight; its own release may
      // have reached ControlBroker first.
      void this.release(base.key, gen);
    } else {
      await this.ctx.storage.put<number>(LAST_GEN, gen);
    }
  }

  /**
   * First `/v1/lend` peer (always the Caller): reserves a pending slot, stores
   * the attempt and monotonic generation, and arms a DO alarm at `deadline`
   * with zero setTimeout timers so the object hibernates cleanly while waiting.
   */
  private async firstLend(server: WebSocket, att: DataAttachment): Promise<void> {
    const { key, gen, deadline } = att;
    const reserved = this.control()
      .reserveChannel(key, gen, deadline + LEND_RESERVATION_GRACE_MS)
      .catch(() => false);
    this.reserving.set(gen, reserved);
    const ok = await reserved;
    this.reserving.delete(gen);
    if (!ok) {
      this.closeAttempt(gen, 1013, "broker pending lend rendezvous limit reached");
      return;
    }
    if (this.live(gen).length === 0) {
      void this.release(key, gen);
      return;
    }
    await this.ctx.storage.put<number>(LAST_GEN, gen);
    // If a host already started pairing while reserveChannel was in flight,
    // second() owns CURRENT and the alarm; never overwrite it.
    const curAtt = this.att(server);
    if (!curAtt || curAtt.phase !== "waiting" || curAtt.gen !== gen) {
      return;
    }
    await this.ctx.storage.put<Current>(CURRENT, { key, gen, mode: "lend", deadline });
    await this.ctx.storage.setAlarm(deadline);
  }

  /**
   * Pairs an arriving `/v1/lend` host with the waiting caller `peer`. Marks
   * `peer` as `pairing` synchronously (preventing a second host from racing)
   * and completes activation BEFORE creating/accepting the host's WebSocketPair,
   * so an expiry alarm firing mid-activation closes `peer` cleanly and the late
   * host receives an immediate HTTP refusal without an orphaned WebSocketPair.
   */
  private async pairLendHost(peer: WebSocket, pa: DataAttachment, key: string, rid: string): Promise<Response> {
    const gen = pa.gen;
    peer.serializeAttachment({ ...pa, phase: "pairing" } satisfies DataAttachment);
    if (pa.deadline > 0) {
      await this.ctx.storage.put<Current>(CURRENT, { key, gen, mode: "lend", deadline: pa.deadline });
      await this.ctx.storage.setAlarm(pa.deadline);
    }

    const reserved = await (this.reserving.get(gen) ?? Promise.resolve(true));
    if (!reserved || this.live(gen).length === 0) {
      this.closeAttempt(gen, 1000, "peer closed");
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }
    const nowBeforeActivate = Date.now();
    const capDeadline = this.limits.maxLifetimeMs > 0 ? nowBeforeActivate + this.limits.maxLifetimeMs : pa.deadline;
    const effectiveDeadline = pa.deadline > 0 ? Math.min(pa.deadline, capDeadline) : capDeadline;
    if (effectiveDeadline > 0 && nowBeforeActivate >= effectiveDeadline) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }

    const reservedUntil = this.reservationUntil("lend", nowBeforeActivate, effectiveDeadline);
    const granted = await this.activate(key, gen, reservedUntil);
    if (!granted) {
      await this.closeAttemptAndRelease(gen, 1013, "broker active lend channel limit reached");
      return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker active lend channel limit reached" });
    }

    const now = Date.now();
    const curPeer = this.att(peer);
    if (!curPeer || curPeer.phase === "closed" || this.live(gen).length === 0 || (effectiveDeadline > 0 && now >= effectiveDeadline)) {
      await this.closeAttemptAndRelease(gen, 1000, "lend wait timed out");
      await this.release(key, gen);
      return jsonResponse(404, { ok: false, code: Code.NotFound, error: "no caller waiting for lend invitation" });
    }

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, ["host"]);
    peer.serializeAttachment({ ...curPeer, phase: "paired", deadline: effectiveDeadline, reservedUntil, last: now } satisfies DataAttachment);
    server.serializeAttachment({
      mode: "lend",
      key,
      rid,
      gen,
      generation: gen,
      role: "host",
      phase: "paired",
      deadline: effectiveDeadline,
      reservedUntil,
      last: now,
      bytes: 0,
      frames: 0,
    } satisfies DataAttachment);

    await this.ctx.storage.put<number>(LAST_GEN, gen);
    await this.ctx.storage.put<Current>(CURRENT, { key, gen, mode: "lend", deadline: effectiveDeadline });
    await this.armAlarm(now, effectiveDeadline, now);
    return new Response(null, { status: 101, webSocket: client });
  }

  /** The partner arrived (`/v1/data`): take an active slot, then start forwarding. */
  private async second(server: WebSocket, peer: WebSocket, base: DataAttachment): Promise<void> {
    const { key, gen, mode } = base;
    server.serializeAttachment({ ...base, phase: "pairing" } satisfies DataAttachment);
    peer.serializeAttachment({ ...this.att(peer)!, phase: "pairing" } satisfies DataAttachment);

    const reserved = await (this.reserving.get(gen) ?? Promise.resolve(true));
    if (!reserved || this.live(gen).length < 2) {
      this.closeAttempt(gen, 1000, "peer closed");
      return;
    }
    const nowBeforeActivate = Date.now();
    let effectiveDeadline = 0;
    if (mode === "lend") {
      const capDeadline = this.limits.maxLifetimeMs > 0 ? nowBeforeActivate + this.limits.maxLifetimeMs : base.deadline;
      effectiveDeadline = base.deadline > 0 ? Math.min(base.deadline, capDeadline) : capDeadline;
      if (effectiveDeadline > 0 && nowBeforeActivate >= effectiveDeadline) {
        this.closeAttempt(gen, 1000, "lend wait timed out");
        return;
      }
    }
    const reservedUntil = this.reservationUntil(mode, nowBeforeActivate, effectiveDeadline);
    const granted = await this.activate(key, gen, reservedUntil);
    if (!granted) {
      const reason = mode === "lend" ? "broker active lend channel limit reached" : "broker active data channel limit reached";
      this.closeAttempt(gen, 1013, reason);
      return;
    }
    if (this.live(gen).length < 2) {
      // Closed while activation was in flight; release again in case the
      // close's own release reached ControlBroker first.
      this.closeAttempt(gen, 1000, "peer closed");
      void this.release(key, gen);
      return;
    }

    // Committed: mark both paired and flush what was held (for /v1/data), all
    // before the next await so no live frame can overtake a held one.
    const now = Date.now();
    let deadline: number;
    if (mode === "lend") {
      deadline = effectiveDeadline;
      if (deadline > 0 && now >= deadline) {
        this.closeAttempt(gen, 1000, "lend wait timed out");
        return;
      }
    } else {
      deadline = this.limits.maxLifetimeMs > 0 ? now + this.limits.maxLifetimeMs : 0;
    }
    for (const ws of this.live(gen)) {
      ws.serializeAttachment({ ...this.att(ws)!, phase: "paired", deadline, reservedUntil, last: now } satisfies DataAttachment);
    }
    if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
    this.rendezvousTimer = undefined;
    if (mode === "data") {
      const held = this.early.splice(0);
      this.earlyBytes = 0;
      for (const { from, m } of held) {
        if (!this.relay(from, m, now)) return;
      }
    }
    await this.ctx.storage.put<number>(LAST_GEN, gen);
    await this.ctx.storage.put<Current>(CURRENT, { key, gen, mode, deadline });
    await this.armAlarm(now, deadline, now);
  }

  private rendezvousExpired(gen: number): void {
    this.rendezvousTimer = undefined;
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
    const last = Math.max(...paired.map((ws) => this.att(ws)!.last));
    if (this.limits.idleTimeoutMs > 0 && now - last >= this.limits.idleTimeoutMs) {
      await this.closeAttemptAndRelease(a.gen, 1008, `${label} idle timeout`);
      return;
    }
    const reservedUntil = this.reservationUntil(a.mode, now, a.deadline);
    // A failed call leaves the current reservation for the next alarm to renew.
    const renewed = await this.control()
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
    if (renewed) for (const ws of socks) ws.serializeAttachment({ ...this.att(ws)!, reservedUntil } satisfies DataAttachment);
    await this.armAlarm(now, a.deadline, last);
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const a = this.att(ws);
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
      if (this.early.length >= MAX_EARLY_FRAMES || this.earlyBytes + n > MAX_EARLY_BYTES) {
        this.closeAttempt(a.gen, 1008, "too much data before the peer connected");
        return;
      }
      this.early.push({ from: ws, m: message });
      this.earlyBytes += n;
      return;
    }
    this.relay(ws, message, Date.now());
  }

  /**
   * Forwards one frame from `from` to its partner after the lifetime, idle,
   * byte, and frame checks. Returns false once the channel is closed.
   */
  private relay(from: WebSocket, message: string | ArrayBuffer, now: number): boolean {
    const a = this.att(from);
    if (!a || a.phase !== "paired") return false;
    const label = a.mode === "lend" ? "lend channel" : "data channel";
    const peer = this.live(a.gen).find((p) => p !== from);
    if (!peer) {
      this.closeAttempt(a.gen, 1000, "peer closed");
      return false;
    }
    const pa = this.att(peer)!;
    if (a.deadline > 0 && now >= a.deadline) {
      this.closeAttempt(a.gen, 1008, `${label} lifetime reached`);
      return false;
    }
    if (now >= Math.min(a.reservedUntil, pa.reservedUntil)) {
      // The alarm did not renew in time; uncounted traffic must not flow.
      this.closeAttempt(a.gen, 1013, `${label} reservation lapsed`);
      return false;
    }
    if (this.limits.idleTimeoutMs > 0 && now - Math.max(a.last, pa.last) >= this.limits.idleTimeoutMs) {
      this.closeAttempt(a.gen, 1008, `${label} idle timeout`);
      return false;
    }
    const next = { ...a, last: now, bytes: a.bytes + frameBytes(message), frames: a.frames + 1 };
    const maxBytes = a.mode === "lend" ? this.limits.lendMaxBytes : this.limits.maxBytes;
    const maxFrames = a.mode === "lend" ? this.limits.lendMaxFrames : this.limits.maxFrames;
    if (maxBytes > 0 && next.bytes + pa.bytes > maxBytes) {
      this.closeAttempt(a.gen, 1008, `${label} byte cap reached`);
      return false;
    }
    if (maxFrames > 0 && next.frames + pa.frames > maxFrames) {
      this.closeAttempt(a.gen, 1008, `${label} frame cap reached`);
      return false;
    }
    from.serializeAttachment(next);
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
    const a = this.att(ws);
    if (!a || a.phase === "closed") return;
    this.closeAttempt(a.gen, 1000, "peer closed");
  }

  /** Synchronously marks and closes every live socket of attempt `gen`; returns its key or null. */
  private closeAttemptSockets(gen: number, code: number, reason: string): string | null {
    const socks = this.live(gen);
    if (socks.length === 0) return null;
    const key = this.att(socks[0]!)!.key;
    for (const ws of socks) {
      ws.serializeAttachment({ ...this.att(ws)!, phase: "closed" } satisfies DataAttachment);
      try {
        ws.close(code, reason);
      } catch {
        // already closing
      }
    }
    if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
    this.rendezvousTimer = undefined;
    this.early = [];
    this.earlyBytes = 0;
    return key;
  }

  /**
   * Closes every live socket of attempt `gen`, clears local state only if it
   * still belongs to `gen`, and releases its reservation in ControlBroker.
   */
  private closeAttempt(gen: number, code: number, reason: string): void {
    const key = this.closeAttemptSockets(gen, code, reason);
    if (key === null) return;
    void this.clearLocalStateIfGen(gen).catch(() => {});
    if (gen !== 0) void this.release(key, gen);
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
