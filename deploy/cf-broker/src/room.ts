// The lease room (`/v1/room`): the wire is in internal/relayproto/room.go, the
// Go twin in internal/broker/room.go, and internal/broker/testdata/room_cases.json
// drives both.
//
// The Worker proves a join before it addresses any object. Neither the token
// nor the peer hash goes further than handleRoom.
//
// One LeaseRoom object holds the room of one lease. A stay begins with the
// first join and ends when the last seat empties or a limit is reached; the
// object then deletes everything it stored. While a stay runs, the socket
// attachments carry its state across hibernation, and storage holds only what
// the alarm needs to clean up after sockets that vanished without an event.
// Anybody can invent a room, and each one takes a place from the leases, so a
// stay that only one role ever joined ends early.

import { DurableObject } from "cloudflare:workers";
import { Env, LEDGER_OBJECT_NAME, MAX_MESSAGE_BYTES, RoomLimits, roomLimitsFrom } from "./config";
import { Code, jsonResponse, rejectNonWebSocket } from "./http";

/** Close code of a socket whose role joined the same lane again. */
const CLOSE_REPLACED = 4001;

const HEX32_RE = /^[0-9a-f]{64}$/;
const LANES = new Set(["interactive", "picture", "bulk"]);

function unhex(s: string): Uint8Array {
  return Uint8Array.from(s.match(/../g)!, (b) => parseInt(b, 16));
}

async function sha256(b: Uint8Array): Promise<Uint8Array> {
  return new Uint8Array(await crypto.subtle.digest("SHA-256", b));
}

/** The room name bound to both role tokens' hashes. */
async function roomName(callerHash: Uint8Array, hostHash: Uint8Array): Promise<string> {
  const both = new Uint8Array(64);
  both.set(callerHash);
  both.set(hostHash, 32);
  return Array.from(await sha256(both), (b) => b.toString(16).padStart(2, "0")).join("");
}

/** `/v1/room`: checks the join and hands the bare upgrade to the room's object. */
export async function handleRoom(request: Request, env: Env, url: URL): Promise<Response> {
  const q = new Map<string, string>();
  const items = url.search.slice(1).split("&");
  for (const item of items) {
    const eq = item.indexOf("=");
    q.set(eq < 0 ? item : item.slice(0, eq), eq < 0 ? "" : item.slice(eq + 1));
  }
  const name = q.get("name") ?? "";
  const role = q.get("role") ?? "";
  const lane = q.get("lane") ?? "";
  const bearer = /^Bearer ([0-9a-f]{64})$/.exec(request.headers.get("Authorization") ?? "");
  const peer = request.headers.get("Device-Slot-Peer") ?? "";
  if (
    items.length !== 3 ||
    q.size !== 3 ||
    !HEX32_RE.test(name) ||
    (role !== "caller" && role !== "host") ||
    !LANES.has(lane) ||
    !bearer ||
    !HEX32_RE.test(peer)
  ) {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid room join" });
  }
  // The caller supplies every input of this comparison, so it reveals nothing
  // and needs no constant time.
  const own = await sha256(unhex(bearer[1]!));
  const other = unhex(peer);
  if ((role === "caller" ? await roomName(own, other) : await roomName(other, own)) !== name) {
    return jsonResponse(403, { ok: false, code: Code.TicketInvalid, error: "room name does not match the tokens" });
  }
  const bad = rejectNonWebSocket(request);
  if (bad) return bad;
  return env.ROOM.get(env.ROOM.idFromName(name)).fetch(`https://room.internal/?name=${name}&role=${role}&lane=${lane}`, {
    headers: { Upgrade: "websocket" },
  });
}

/** A stay's place in the ledger, stored so that the alarm can give it back. */
interface Place {
  key: string;
  gen: number;
}

interface Stay extends Place {
  deadline: number;
  /** When the stay ends unless the other role joins; null once both roles have been in it. */
  pairBy: number | null;
}

/** What a seated socket carries across hibernation; null once it lost its seat. */
interface Attachment extends Stay {
  seat: string;
  /** Allowance of the stay reserved so far, the same on every seat. */
  messages: number;
  bytes: number;
}

const STAY = "stay";
/** A ledger row outlives its stay's deadline by this much. */
const LEDGER_GRACE_MS = 60_000;
/** How often the alarm looks for a stay whose sockets vanished without an event. */
const ORPHAN_CHECK_MS = 5 * 60_000;
/**
 * Allowance is written to the attachments in steps this large before it is
 * used. What an eviction left unused counts as used, so a stay never passes
 * its caps; only a room silent for about ten seconds is evicted at all.
 */
const RESERVE_MESSAGES = 64;
const RESERVE_BYTES = 256 * 1024;

const seatOf = (role: string, lane: string): string => `${role}/${lane}`;

function peerSeat(seat: string): string {
  return seat.startsWith("host/") ? `caller/${seat.slice(5)}` : `host/${seat.slice(7)}`;
}

export class LeaseRoom extends DurableObject<Env> {
  private readonly limits: RoomLimits;
  private stay: Stay | null = null;
  /** The first join's ledger call, shared by every join that arrives meanwhile. */
  private opening: Promise<"open" | "full" | "failed"> | null = null;
  private readonly sockets = new Map<string, WebSocket>();
  private readonly seats = new Map<WebSocket, string>();
  private messages = 0;
  private bytes = 0;
  private reservedMessages = 0;
  private reservedBytes = 0;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.limits = roomLimitsFrom(env);
    for (const ws of ctx.getWebSockets()) {
      const a = ws.deserializeAttachment() as Attachment | null;
      if (!a) continue;
      this.sockets.set(a.seat, ws);
      this.seats.set(ws, a.seat);
      this.stay = { key: a.key, gen: a.gen, deadline: a.deadline, pairBy: a.pairBy };
      this.messages = this.reservedMessages = Math.max(this.messages, a.messages);
      this.bytes = this.reservedBytes = Math.max(this.bytes, a.bytes);
    }
  }

  private ledger() {
    return this.env.LEDGER.get(this.env.LEDGER.idFromName(LEDGER_OBJECT_NAME));
  }

  override async fetch(request: Request): Promise<Response> {
    const q = new URL(request.url).searchParams;
    while (this.stay === null) {
      const r = await (this.opening ??= this.open(`/room/${q.get("name")}`));
      if (r === "full") {
        return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker active data channel limit reached" });
      }
      if (r === "failed") {
        return jsonResponse(503, { ok: false, code: Code.BrokerUnreachable, error: "broker ledger unavailable" });
      }
    }
    // No await from here on: the socket is seated before anyone sees the 101.
    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server);
    const role = q.get("role")!;
    const seat = seatOf(role, q.get("lane")!);
    // A stay always has a seat taken, so until the second role joins, every
    // seat is the first role's.
    const pairs = this.stay.pairBy !== null && [...this.sockets.keys()].some((s) => !s.startsWith(`${role}/`));
    const old = this.sockets.get(seat);
    this.sockets.set(seat, server);
    this.seats.set(server, seat);
    if (pairs) {
      this.stay.pairBy = null;
      this.saveAll(this.stay);
    } else {
      this.save(server, seat, this.stay);
    }
    if (old) this.unseat(old, CLOSE_REPLACED, "replaced by a newer join");
    return new Response(null, { status: 101, webSocket: client });
  }

  /** Begins a stay: the ledger counts the room and numbers the stay. */
  private async open(key: string): Promise<"open" | "full" | "failed"> {
    const began = Date.now();
    const deadline = began + this.limits.maxLifetimeMs;
    try {
      const gen = await this.ledger().openRoom(key, deadline + LEDGER_GRACE_MS);
      if (gen === null) return "full";
      this.stay = { key, gen, deadline, pairBy: began + this.limits.maxUnpairedMs };
      this.messages = this.reservedMessages = 0;
      this.bytes = this.reservedBytes = 0;
      void this.ctx.storage.put<Place>(STAY, { key, gen });
      this.armAlarm(this.stay);
      return "open";
    } catch {
      return "failed";
    } finally {
      this.opening = null;
    }
  }

  private armAlarm(stay: Stay): void {
    void this.ctx.storage.setAlarm(Math.min(stay.deadline, stay.pairBy ?? Infinity, Date.now() + ORPHAN_CHECK_MS));
  }

  private save(ws: WebSocket, seat: string, stay: Stay): void {
    const a: Attachment = { ...stay, seat, messages: this.reservedMessages, bytes: this.reservedBytes };
    ws.serializeAttachment(a);
  }

  /** Every seat carries the stay's state, so whichever socket remains keeps it. */
  private saveAll(stay: Stay): void {
    for (const [ws, seat] of this.seats) this.save(ws, seat, stay);
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const seat = this.seats.get(ws);
    if (seat === undefined || this.stay === null) return; // replaced or ended
    if (typeof message === "string") return this.leave(ws, 1003, "room messages are binary");
    const n = message.byteLength;
    if (n > MAX_MESSAGE_BYTES) return this.leave(ws, 1009, "message too big");
    if (this.messages + 1 > this.limits.maxMessages) return this.endStay(this.stay, "room message cap reached");
    if (this.bytes + n > this.limits.maxBytes) return this.endStay(this.stay, "room byte cap reached");
    this.messages++;
    this.bytes += n;
    if (this.messages > this.reservedMessages || this.bytes > this.reservedBytes) {
      this.reservedMessages = Math.min(this.limits.maxMessages, this.messages - 1 + RESERVE_MESSAGES);
      this.reservedBytes = Math.min(this.limits.maxBytes, this.bytes + RESERVE_BYTES);
      this.saveAll(this.stay);
    }
    try {
      this.sockets.get(peerSeat(seat))?.send(message);
    } catch {
      // The peer is closing; its own event gives up its seat.
    }
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    return this.leave(ws, 1000, "");
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    return this.leave(ws, 1011, "");
  }

  /** Takes ws's seat away and closes it. */
  private unseat(ws: WebSocket, code: number, reason: string): void {
    const seat = this.seats.get(ws);
    this.seats.delete(ws);
    // A replaced socket's seat already belongs to its successor.
    if (seat !== undefined && this.sockets.get(seat) === ws) this.sockets.delete(seat);
    ws.serializeAttachment(null);
    try {
      ws.close(code, reason);
    } catch {
      // already closing
    }
  }

  /** ws leaves the room; the last seat to empty ends the stay. */
  private async leave(ws: WebSocket, code: number, reason: string): Promise<void> {
    const seated = this.seats.has(ws);
    this.unseat(ws, code, reason);
    if (seated && this.seats.size === 0 && this.stay) await this.forget(this.stay);
  }

  /** Ends the stay at a limit: every socket is closed, the next join begins a new stay. */
  private async endStay(stay: Stay, reason: string): Promise<void> {
    for (const ws of [...this.seats.keys()]) this.unseat(ws, 1008, reason);
    await this.forget(stay);
  }

  /**
   * Deletes everything the object stored and gives the room's place in the
   * ledger back. Storage goes before the first await, so a stay that begins
   * meanwhile keeps what it stores; its generation keeps its ledger row.
   */
  private async forget(place: Place): Promise<void> {
    this.stay = null;
    void this.ctx.storage.deleteAlarm();
    void this.ctx.storage.deleteAll();
    await this.ledger()
      .releaseChannel(place.key, place.gen)
      .catch(() => {}); // the row expires on its own
  }

  override async alarm(): Promise<void> {
    if (this.stay === null || this.seats.size === 0) {
      // The sockets vanished without an event (a deploy, a crash).
      const left = this.stay ?? (await this.ctx.storage.get<Place>(STAY));
      if (left && this.seats.size === 0) await this.forget(left);
      return;
    }
    const now = Date.now();
    if (now >= this.stay.deadline) return this.endStay(this.stay, "room lifetime reached");
    if (this.stay.pairBy !== null && now >= this.stay.pairBy) return this.endStay(this.stay, "peer did not join in time");
    this.armAlarm(this.stay);
  }
}
