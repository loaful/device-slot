// DataChannel: one SQLite-backed Durable Object per `<lease_id>/<channel>`
// that pairs the host's and the caller's `/v1/data` WebSockets and splices
// their frames opaquely, ported from handleDataWS/spliceDataPair in
// internal/broker/server.go.
//
// The broker never sees plaintext: frames are end-to-end encrypted tunnel
// frames and are forwarded byte-for-byte with their text/binary type intact.
//
// A pairing attempt moves through three phases:
//   waiting  the first socket is accepted and holds a pending reservation in
//            ControlBroker (MAX_PENDING_RENDEZVOUS);
//   pairing  its partner arrived; ControlBroker is asked for an active slot
//            (MAX_ACTIVE_CHANNELS) and nothing is forwarded yet;
//   paired   the slot is granted; frames held so far are flushed and every
//            frame is forwarded.
// Each attempt carries a generation, strictly increasing per channel, kept in
// both socket attachments and in ControlBroker's reservation row: a late RPC
// from one attempt can never grant, renew, or release another's reservation,
// and a late reserve from an older attempt never displaces a newer one.
//
// Free-tier guardrails (all `[vars]`, 0 disables one):
//   DATA_MAX_LIFETIME_SEC  hard cap on a paired channel's life;
//   DATA_IDLE_TIMEOUT_SEC  closes a paired channel with no frames for this long;
//   DATA_MAX_BYTES / DATA_MAX_FRAMES  cut off runaway streams, counting frames
//   held before pairing too.
// Lifetime and idleness are checked on every frame and by a Durable Object
// alarm for silent channels. A channel that hits one is closed on both sides,
// as the Go broker does when either side of a splice ends.
//
// Hibernation: sockets are accepted with ctx.acceptWebSocket and carry their
// phase, generation, and counters in their attachments, so a paired channel
// hibernates. Frames that arrive before pairing completes are held in memory;
// the rendezvous timer keeps the object resident until then. The alarm also
// renews the active reservation and, if the sockets are gone (an evicted
// object never sees their close events), releases it.

import { DurableObject } from "cloudflare:workers";
import { CONTROL_OBJECT_NAME, DataLimits, dataLimitsFrom, Env, MAX_DATA_MESSAGE_BYTES } from "./config";
import { frameBytes, rejectNonWebSocket } from "./control";

type Role = "host" | "caller";

interface DataAttachment {
  key: string;
  /** Pairing attempt generation; 0 for a refused socket. */
  gen: number;
  role: Role;
  phase: "waiting" | "pairing" | "paired" | "closed";
  /** Paired-channel deadline from DATA_MAX_LIFETIME_SEC, epoch ms (0: none). */
  deadline: number;
  /** End of the active reservation last granted or renewed, epoch ms. */
  reservedUntil: number;
  last: number;
  bytes: number;
  frames: number;
}

/** The activated attempt, kept in storage so the alarm can release it. */
interface Current {
  key: string;
  gen: number;
}

/** Frames held for a partner that has not connected yet. */
const MAX_EARLY_FRAMES = 256;
const MAX_EARLY_BYTES = 4 * 1024 * 1024;

/**
 * An active channel's reservation in ControlBroker lasts this long and the
 * alarm renews it at least every half of it, so a live channel stays counted
 * however long it runs and a dead one stops counting soon after.
 */
const RESERVATION_MS = 2 * 3600_000;
const RENEW_MS = RESERVATION_MS / 2;
const CURRENT = "current";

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
  }

  private control() {
    return this.env.CONTROL.get(this.env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
  }

  private att(ws: WebSocket): DataAttachment | null {
    return (ws.deserializeAttachment() as DataAttachment | null) ?? null;
  }

  /**
   * A generation above every earlier one of this channel: wall-clock
   * microseconds, bumped past the previous value within this instance.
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

  private release(key: string, gen: number): void {
    this.control()
      .releaseChannel(key, gen)
      .catch(() => {});
  }

  override async fetch(request: Request): Promise<Response> {
    const bad = rejectNonWebSocket(request);
    if (bad) return bad;
    const url = new URL(request.url);
    const key = url.searchParams.get("key") ?? "";
    const role = url.searchParams.get("role") as Role;

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [role]);
    const now = Date.now();
    const base: DataAttachment = {
      key,
      gen: 0,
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
      await this.first(server, base);
      return upgraded;
    }
    const peer = others[0]!;
    const pa = this.att(peer)!;
    if (others.length > 1 || pa.role === role || pa.phase !== "waiting") {
      // Duplicate role or a third socket: refused like the Go broker's
      // second-peer checks (accept, then close).
      server.serializeAttachment({ ...base, phase: "closed" } satisfies DataAttachment);
      server.close(1008, "data channel already has this peer");
      return upgraded;
    }
    await this.second(server, peer, { ...base, gen: pa.gen });
    return upgraded;
  }

  /** The first socket of an attempt: reserve a pending rendezvous slot. */
  private async first(server: WebSocket, base: DataAttachment): Promise<void> {
    const gen = this.nextGen();
    server.serializeAttachment({ ...base, gen } satisfies DataAttachment);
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
      this.release(base.key, gen);
    }
  }

  /** The partner arrived: take an active slot, then start forwarding. */
  private async second(server: WebSocket, peer: WebSocket, base: DataAttachment): Promise<void> {
    const { key, gen } = base;
    server.serializeAttachment({ ...base, phase: "pairing" } satisfies DataAttachment);
    peer.serializeAttachment({ ...this.att(peer)!, phase: "pairing" } satisfies DataAttachment);

    const reserved = await (this.reserving.get(gen) ?? Promise.resolve(true));
    if (!reserved || this.live(gen).length < 2) {
      this.closeAttempt(gen, 1000, "peer closed");
      return;
    }
    const reservedUntil = Date.now() + RESERVATION_MS;
    const granted = await this.control()
      .activateChannel(key, gen, reservedUntil)
      .catch(() => false);
    if (!granted) {
      this.closeAttempt(gen, 1013, "broker active data channel limit reached");
      return;
    }
    if (this.live(gen).length < 2) {
      // Closed while activation was in flight; release again in case the
      // close's own release reached ControlBroker first.
      this.closeAttempt(gen, 1000, "peer closed");
      this.release(key, gen);
      return;
    }

    // Committed: mark both paired and flush what was held, all before the
    // next await so no live frame can overtake a held one.
    const now = Date.now();
    const deadline = this.limits.maxLifetimeMs > 0 ? now + this.limits.maxLifetimeMs : 0;
    for (const ws of this.live(gen)) {
      ws.serializeAttachment({ ...this.att(ws)!, phase: "paired", deadline, reservedUntil, last: now } satisfies DataAttachment);
    }
    if (this.rendezvousTimer !== undefined) clearTimeout(this.rendezvousTimer);
    this.rendezvousTimer = undefined;
    const held = this.early.splice(0);
    this.earlyBytes = 0;
    for (const { from, m } of held) {
      if (!this.relay(from, m, now)) return;
    }
    await this.ctx.storage.put<Current>(CURRENT, { key, gen });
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
    const paired = this.live().filter((ws) => this.att(ws)!.phase === "paired");
    const cur = await this.ctx.storage.get<Current>(CURRENT);
    if (cur && !paired.some((ws) => this.att(ws)!.gen === cur.gen)) {
      // The sockets are gone without a close event (the object was evicted).
      this.release(cur.key, cur.gen);
      await this.ctx.storage.delete(CURRENT);
    }
    if (paired.length === 0) return;
    const a = this.att(paired[0]!)!;
    const now = Date.now();
    if (a.deadline > 0 && now >= a.deadline) {
      this.closeAttempt(a.gen, 1008, "data channel lifetime reached");
      return;
    }
    const last = Math.max(...paired.map((ws) => this.att(ws)!.last));
    if (this.limits.idleTimeoutMs > 0 && now - last >= this.limits.idleTimeoutMs) {
      this.closeAttempt(a.gen, 1008, "data channel idle timeout");
      return;
    }
    const reservedUntil = now + RESERVATION_MS;
    // A failed call leaves the current reservation (still an hour long) for
    // the next alarm to renew.
    const renewed = await this.control()
      .renewChannel(a.key, a.gen, reservedUntil)
      .catch(() => null);
    if (renewed === false) {
      // The reservation lapsed or was taken over: this pair is no longer
      // counted, so it may not keep running.
      this.closeAttempt(a.gen, 1013, "data channel reservation lapsed");
      return;
    }
    const socks = this.live(a.gen);
    if (socks.length === 0) {
      // Closed while the renewal was in flight.
      this.release(a.key, a.gen);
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
    const peer = this.live(a.gen).find((p) => p !== from);
    if (!peer) {
      this.closeAttempt(a.gen, 1000, "peer closed");
      return false;
    }
    const pa = this.att(peer)!;
    if (a.deadline > 0 && now >= a.deadline) {
      this.closeAttempt(a.gen, 1008, "data channel lifetime reached");
      return false;
    }
    if (now >= Math.min(a.reservedUntil, pa.reservedUntil)) {
      // The alarm did not renew in time; uncounted traffic must not flow.
      this.closeAttempt(a.gen, 1013, "data channel reservation lapsed");
      return false;
    }
    if (this.limits.idleTimeoutMs > 0 && now - Math.max(a.last, pa.last) >= this.limits.idleTimeoutMs) {
      this.closeAttempt(a.gen, 1008, "data channel idle timeout");
      return false;
    }
    const next = { ...a, last: now, bytes: a.bytes + frameBytes(message), frames: a.frames + 1 };
    const { maxBytes, maxFrames } = this.limits;
    if (maxBytes > 0 && next.bytes + pa.bytes > maxBytes) {
      this.closeAttempt(a.gen, 1008, "data channel byte cap reached");
      return false;
    }
    if (maxFrames > 0 && next.frames + pa.frames > maxFrames) {
      this.closeAttempt(a.gen, 1008, "data channel frame cap reached");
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

  /**
   * Closes every live socket of attempt `gen` and releases its reservation
   * (ControlBroker ignores a release for a generation it does not hold).
   */
  private closeAttempt(gen: number, code: number, reason: string): void {
    const socks = this.live(gen);
    if (socks.length === 0) return;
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
    void this.ctx.storage.deleteAlarm().catch(() => {});
    void this.ctx.storage.delete(CURRENT).catch(() => {});
    if (gen !== 0) this.release(key, gen);
  }
}
