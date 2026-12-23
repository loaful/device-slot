// Plays internal/broker/testdata/room_cases.json (its "about" describes the
// steps and outcomes). Free of any runtime's own API, so the same driver runs
// inside workerd (test/room.test.ts) and from Node against both brokers
// (interop/room.test.ts). The Go twin is internal/broker/room_table_test.go.

import table from "../../../internal/broker/testdata/room_cases.json";

export { table };

type RoomEvent = { data: string | Uint8Array } | { code: number; reason: string };

/** A client socket as the driver needs it; the runtime's adapter feeds `inbox`. */
export interface RoomSocket {
  inbox: Inbox;
  send(data: string | Uint8Array): void;
  close(): void;
}

export interface RoomDialer {
  /** GET `path` (below the prefix) with `headers`, as a WebSocket upgrade or plainly. */
  join(path: string, headers: Record<string, string>, upgrade: boolean): Promise<{ status: number; socket?: RoomSocket }>;
  active(): Promise<number>;
}

export class Inbox {
  private readonly events: RoomEvent[] = [];
  private wake: () => void = () => {};

  push(ev: RoomEvent): void {
    this.events.push(ev);
    this.wake();
  }

  /** The next event; the close event stays last and repeats. */
  async next(timeoutMs = 15_000): Promise<RoomEvent | null> {
    if (this.events.length === 0) {
      await new Promise<void>((res) => {
        const timer = setTimeout(res, timeoutMs);
        this.wake = () => {
          clearTimeout(timer);
          res();
        };
      });
    }
    const ev = this.events[0];
    if (ev === undefined) return null;
    if ("data" in ev) this.events.shift();
    return ev;
  }
}

const enc = new TextEncoder();
const dec = new TextDecoder();
const hex = (b: Uint8Array): string => Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
const sha256 = async (b: Uint8Array<ArrayBuffer>): Promise<Uint8Array> => new Uint8Array(await crypto.subtle.digest("SHA-256", b));

export interface RoomKeys {
  name: string;
  token: Record<string, string>;
  hash: Record<string, string>;
}

export async function newRoomKeys(): Promise<RoomKeys> {
  const caller = crypto.getRandomValues(new Uint8Array(32));
  const host = crypto.getRandomValues(new Uint8Array(32));
  const [ch, hh] = [await sha256(caller), await sha256(host)];
  const both = new Uint8Array(64);
  both.set(ch);
  both.set(hh, 32);
  return {
    name: hex(await sha256(both)),
    token: { caller: hex(caller), host: hex(host) },
    hash: { caller: hex(ch), host: hex(hh) },
  };
}

const otherRole = (role: string): string => (role === "caller" ? "host" : "caller");

export function joinPath(k: RoomKeys, role: string, lane: string): string {
  return `/v1/room?name=${k.name}&role=${role}&lane=${lane}`;
}

export function joinHeaders(k: RoomKeys, role: string): Record<string, string> {
  return { Authorization: `Bearer ${k.token[role]}`, "Device-Slot-Peer": k.hash[otherRole(role)]! };
}

interface Step {
  do: string;
  as?: string;
  role?: string;
  lane?: string;
  room?: string;
  token?: string;
  peer?: string;
  name?: string;
  query?: string;
  upgrade?: boolean;
  data?: string;
  count?: number;
  size?: number;
}

export interface RoomCase {
  id: string;
  steps: Step[];
  want: string[];
}

async function join(d: RoomDialer, k: RoomKeys, st: Step) {
  const role = st.role!;
  // An unknown role still shows a caller's token, so only the role is wrong.
  const as = role === "host" ? "host" : "caller";
  const h = joinHeaders(k, as);
  const variants: Record<string, Record<string, string>> = {
    other: joinHeaders(await newRoomKeys(), as),
    peer: joinHeaders(k, otherRole(as)),
    own: joinHeaders(k, otherRole(as)),
  };
  for (const [how, header] of [[st.token, "Authorization"], [st.peer, "Device-Slot-Peer"]] as const) {
    if (how === "none") delete h[header];
    else if (how === "short") h[header] = h[header]!.slice(0, 20);
    else if (how) h[header] = variants[how]![header]!;
  }
  let path = joinPath(k, role, st.lane!);
  if (st.name === "other") path = path.replace(k.name, (await newRoomKeys()).name);
  if (st.name === "short") path = path.replace(k.name, k.name.slice(0, 20));
  return d.join(path + (st.query ?? ""), h, st.upgrade !== false);
}

function numbered(i: number, size: number): Uint8Array {
  const head = enc.encode(`${i};`);
  const out = new Uint8Array(Math.max(size, head.length)).fill(46);
  out.set(head);
  return out;
}

const show = (as: string, ev: RoomEvent | null): string => {
  if (ev === null) return `${as}!timed out`;
  if ("code" in ev) return `${as}!${ev.code} ${ev.reason}`;
  return `${as}<${typeof ev.data === "string" ? ev.data : dec.decode(ev.data)}`;
};

export async function waitActive(d: RoomDialer, want: number, timeoutMs = 5000): Promise<number> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const n = await d.active();
    if (n === want || Date.now() > deadline) return n;
    await new Promise((r) => setTimeout(r, 10));
  }
}

/** Plays one case and returns its outcomes. `onKeys` sees every token pair in use. */
export async function runRoomCase(d: RoomDialer, c: RoomCase, onKeys: (k: RoomKeys) => void = () => {}): Promise<string[]> {
  const rooms = new Map<string, RoomKeys>();
  const socks = new Map<string, RoomSocket>();
  const out: string[] = [];
  for (const st of c.steps) {
    const as = st.as ?? "";
    const s = socks.get(as);
    const count = st.count ?? 0;
    switch (st.do) {
      case "join": {
        let k = rooms.get(st.room ?? "");
        if (!k) {
          k = await newRoomKeys();
          rooms.set(st.room ?? "", k);
          onKeys(k);
        }
        const r = await join(d, k, st);
        if (r.socket) socks.set(as, r.socket);
        out.push(`${as}=${r.status}`);
        break;
      }
      case "send":
        s!.send(enc.encode(st.data!));
        break;
      case "send_text":
        s!.send(st.data!);
        break;
      case "send_many":
        for (let i = 0; i < count; i++) s!.send(numbered(i, st.size ?? 0));
        break;
      case "recv":
      case "closed":
        out.push(show(as, await s!.inbox.next()));
        break;
      case "recv_many": {
        let n = 0;
        for (; n < count; n++) {
          const ev = await s!.inbox.next();
          if (ev === null || !("data" in ev)) {
            out.push(show(as, ev));
            break;
          }
          if (typeof ev.data === "string" || !dec.decode(ev.data.subarray(0, 12)).startsWith(`${n};`)) break;
        }
        out.push(n === count ? `${as}<${n} in order` : `${as}<out of order after ${n}`);
        break;
      }
      case "leave":
        s!.close();
        for (let ev = await s!.inbox.next(); ev !== null && "data" in ev; ) ev = await s!.inbox.next();
        break;
      case "active":
        out.push(`active=${await waitActive(d, count)}`);
        break;
      default:
        throw new Error(`unknown step ${st.do}`);
    }
  }
  for (const s of socks.values()) s.close();
  const left = await waitActive(d, 0);
  if (left !== 0) out.push(`left behind: active=${left}`);
  return out;
}
