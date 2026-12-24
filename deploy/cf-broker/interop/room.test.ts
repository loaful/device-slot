// The room contract against both real brokers: every case of
// internal/broker/testdata/room_cases.json, a search for tokens and payloads in
// all either broker stored or printed, and the traffic of a two-hour relay
// lease under the limits that ship. The Worker runs bundled on bare workerd,
// the Go broker as its own process. The result is docs/evidence/
// v230-room-conformance.json: `npm run evidence:room` writes it, a plain run
// compares with it.

import { ChildProcess, spawn, spawnSync } from "node:child_process";
import { mkdirSync, openSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { join, resolve } from "node:path";
import WebSocket from "ws";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
  Inbox, joinHeaders, joinPath, newRoomKeys, type RoomCase, type RoomDialer, type RoomKeys, type RoomSocket, runRoomCase, table, waitActive,
} from "../test/roomtable";
import { bundleWorker, compatFlags, PKG_DIR, removeTempDirs, serveWorker, stopWorkers, tempDir } from "./harness";

const REPO = resolve(PKG_DIR, "../..");
const EVIDENCE = join(REPO, "docs/evidence/v230-room-conformance.json");
const NAMES = ["go", "worker"] as const;
type Name = (typeof NAMES)[number];

/** 70 messages a second for two hours: picture, input, and QUIC's acknowledgements (spec section 6). */
const LEASE_MESSAGES = 70 * 7200;

interface Broker {
  dialer: RoomDialer;
  /** Where the broker prints and stores. */
  root: string;
}

const children: ChildProcess[] = [];
/** The brokers under the table's small limits, and under the limits that ship. */
let small: Record<Name, Broker>;
let shipped: Record<Name, Broker>;
let goDefaults: { max_messages: number; max_bytes: number; max_lifetime_sec: number; max_unpaired_sec: number };

function dialerFor(base: string): RoomDialer {
  return {
    async join(path, headers, upgrade) {
      if (!upgrade) {
        const r = await fetch(base + path, { headers });
        await r.text();
        return { status: r.status };
      }
      const ws = new WebSocket(base.replace("http", "ws") + path, {
        headers,
        perMessageDeflate: false,
        // workerd leaves the TCP connection of a socket it closed from another
        // socket's event to the client, and `ws` reports the close only after that.
        closeTimeout: 50,
      } as WebSocket.ClientOptions);
      const inbox = new Inbox();
      ws.on("message", (data: Buffer, binary) => inbox.push({ data: binary ? new Uint8Array(data) : data.toString() }));
      ws.on("close", (code, reason) => inbox.push({ code, reason: reason.toString() }));
      return new Promise((res, rej) => {
        ws.once("open", () => {
          ws.on("error", () => {}); // a broken socket reports its close as well
          res({ status: 101, socket: { inbox, send: (d) => ws.send(d, () => {}), close: () => ws.close(1000) } });
        });
        ws.once("unexpected-response", (_req, r) => {
          r.resume();
          ws.on("error", () => {});
          ws.terminate();
          res({ status: r.statusCode ?? 0 });
        });
        ws.once("error", rej);
      });
    },
    async active() {
      const r = await fetch(`${base}/v1/status`);
      return ((await r.json()) as { data: { active_channels: number } }).data.active_channels;
    },
  };
}

/** Starts a Go broker process and returns the first line it prints that `pick` accepts. */
async function startGo(root: string, bin: string, args: string[], env: Record<string, string>): Promise<string> {
  const log = join(root, "log");
  const fd = openSync(log, "a");
  children.push(spawn(bin, args, { cwd: root, stdio: ["ignore", fd, fd], env: { PATH: "/usr/bin:/bin", HOME: root, TMPDIR: root, ...env } }));
  const deadline = Date.now() + 15_000;
  for (;;) {
    const line = readFileSync(log, "utf8").split("\n").slice(0, -1).find((l) => l.startsWith("{"));
    if (line) return line;
    if (Date.now() > deadline) throw new Error(`the Go broker did not start: ${readFileSync(log, "utf8")}`);
    await new Promise((r) => setTimeout(r, 20));
  }
}

function goBuild(args: string[]): void {
  const r = spawnSync("go", args, { cwd: REPO, encoding: "utf8" });
  if (r.status !== 0) throw new Error(`go ${args.join(" ")}: ${r.stdout}${r.stderr}`);
}

async function startWorker(bundle: string, vars: Record<string, string>): Promise<Broker> {
  const root = tempDir("cfb-room-w-");
  mkdirSync(join(root, "do"));
  const port = await serveWorker(bundle, compatFlags, { vars, log: join(root, "log"), storage: join(root, "do") });
  return { root, dialer: dialerFor(`http://127.0.0.1:${port}/slot`) };
}

const toml = readFileSync(join(PKG_DIR, "wrangler.toml"), "utf8");
const roomVar = (name: string): string => new RegExp(`^${name} = "(\\d+)"`, "m").exec(toml)![1]!;
const shippedVars = Object.fromEntries(["ROOM_MAX_MESSAGES", "ROOM_MAX_BYTES", "ROOM_MAX_LIFETIME_SEC", "ROOM_MAX_UNPAIRED_SEC"].map((n) => [n, roomVar(n)]));

beforeAll(async () => {
  const bin = tempDir("cfb-room-bin-");
  const bundle = bundleWorker();
  goBuild(["test", "-c", "-o", join(bin, "broker.test"), "./internal/broker"]);
  goBuild(["build", "-o", join(bin, "device-slot"), "./cmd/device-slot"]);
  const [smallRoot, shippedRoot] = [tempDir("cfb-room-g-"), tempDir("cfb-room-g-")];
  const l = table.limits;
  const [smallWorker, shippedWorker, helper, serve] = await Promise.all([
    startWorker(bundle, {
      MAX_ACTIVE_CHANNELS: String(l.max_active),
      ROOM_MAX_MESSAGES: String(l.max_messages),
      ROOM_MAX_BYTES: String(l.max_bytes),
      ROOM_MAX_LIFETIME_SEC: String(l.max_lifetime_sec),
      ROOM_MAX_UNPAIRED_SEC: String(l.max_unpaired_sec),
    }),
    startWorker(bundle, shippedVars),
    // The table's limits are no flags of `broker serve`: the test binary serves them.
    startGo(smallRoot, join(bin, "broker.test"), ["-test.run=^TestRoomBrokerProcess$"], {
      DEVICE_SLOT_ROOM_TABLE: join(REPO, "internal/broker/testdata/room_cases.json"),
    }),
    startGo(shippedRoot, join(bin, "device-slot"), ["--json", "broker", "serve", "--listen", "127.0.0.1:0"], {}),
  ]);
  const ready = JSON.parse(helper) as { http_url: string; defaults: typeof goDefaults };
  goDefaults = ready.defaults;
  small = { go: { root: smallRoot, dialer: dialerFor(ready.http_url) }, worker: smallWorker };
  const url = (JSON.parse(serve) as { data: { http_url: string } }).data.http_url;
  shipped = { go: { root: shippedRoot, dialer: dialerFor(url) }, worker: shippedWorker };
});

afterAll(() => {
  for (const c of children) c.kill("SIGKILL");
  stopWorkers();
  removeTempDirs();
});

const perBroker = async <T>(f: (n: Name) => Promise<T>): Promise<Record<Name, T>> => {
  const [go, worker] = await Promise.all([f("go"), f("worker")]);
  return { go, worker };
};

/** Every way a secret could be spelled in a file. */
function spellings(raw: Uint8Array): Buffer[] {
  const b = Buffer.from(raw);
  const hex = b.toString("hex");
  return [b, Buffer.from(hex), Buffer.from(hex.toUpperCase()), Buffer.from(b.toString("base64").replace(/=+$/, "")), Buffer.from(b.toString("base64url"))];
}

const secretsOf = (k: RoomKeys): Buffer[] => Object.values(k.token).flatMap((t) => spellings(Buffer.from(t, "hex")));

/** How many of `needles` stand in any file under `root`. */
function found(root: string, needles: Buffer[]): number {
  const files = readdirSync(root, { recursive: true, withFileTypes: true }).filter((e) => e.isFile());
  const bytes = files.map((e) => readFileSync(join(e.parentPath, e.name)));
  return needles.filter((n) => bytes.some((b) => b.includes(n))).length;
}

async function mustJoin(d: RoomDialer, k: RoomKeys, role: string, lane: string): Promise<RoomSocket> {
  const r = await d.join(joinPath(k, role, lane), joinHeaders(k, role), true);
  if (!r.socket) throw new Error(`join ${role}/${lane}: ${r.status}`);
  return r.socket;
}

/** Fills all three lanes of one room with canary payloads and searches the broker while the room is in use. */
async function searchDuringStay(b: Broker, n: Name): Promise<number> {
  const k = await newRoomKeys();
  const needles = secretsOf(k);
  const socks: RoomSocket[] = [];
  for (const lane of ["interactive", "picture", "bulk"]) {
    const caller = await mustJoin(b.dialer, k, "caller", lane);
    const host = await mustJoin(b.dialer, k, "host", lane);
    socks.push(caller, host);
    for (let i = 0; i < 100; i++) {
      // Only the start of each payload is searched for; it is unique.
      const payload = crypto.getRandomValues(new Uint8Array(1024));
      if (i % 20 === 0) needles.push(...spellings(payload.subarray(0, 24)));
      caller.send(payload);
      const got = await host.inbox.next();
      if (!got || !("data" in got) || Buffer.compare(Buffer.from(got.data), Buffer.from(payload)) !== 0) throw new Error("payload changed");
    }
  }
  const hits = found(b.root, needles);
  // The search reads the right files: the room's name is in the Worker's ledger, the ready line in the Go broker's log.
  expect(found(b.root, [Buffer.from(n === "worker" ? k.name : "http_url")]), `${n}: control`).toBe(1);
  for (const s of socks) s.close();
  await waitActive(b.dialer, 0);
  return hits + found(b.root, needles);
}

/** Sends a two-hour lease's messages through one room; returns what arrived. */
async function wholeLease(d: RoomDialer): Promise<{ messages: number; bytes: number; closed: boolean }> {
  const k = await newRoomKeys();
  // Shares of a relayed picture with input: pictures down, acknowledgements and input up.
  const flows = [
    { from: "host", lane: "picture", share: 0.4, size: 12_000 },
    { from: "caller", lane: "picture", share: 0.3, size: 60 },
    { from: "caller", lane: "interactive", share: 0.15, size: 120 },
    { from: "host", lane: "interactive", share: 0.15, size: 120 },
  ];
  const seats = new Map<string, RoomSocket>();
  for (const role of ["caller", "host"]) for (const lane of ["picture", "interactive"]) seats.set(`${role}/${lane}`, await mustJoin(d, k, role, lane));
  let messages = 0;
  let bytes = 0;
  let closed = false;
  await Promise.all(
    flows.map(async (f) => {
      const total = Math.round(LEASE_MESSAGES * f.share);
      const tx = seats.get(`${f.from}/${f.lane}`)!;
      const rx = seats.get(`${f.from === "host" ? "caller" : "host"}/${f.lane}`)!;
      const payload = new Uint8Array(f.size);
      for (let sent = 0, got = 0; got < total && !closed; ) {
        for (; sent < total && sent - got < 200; sent++) tx.send(payload);
        const ev = await rx.inbox.next();
        if (!ev || !("data" in ev)) closed = true;
        else {
          got++;
          messages++;
          bytes += ev.data.length;
        }
      }
    }),
  );
  for (const s of seats.values()) s.close();
  await waitActive(d, 0);
  return { messages, bytes, closed };
}

describe("one room contract, two brokers", () => {
  it("gives the recorded evidence", async () => {
    const used: Record<Name, RoomKeys[]> = { go: [], worker: [] };
    const outcomes = perBroker(async (n) => {
      const out = new Map<string, string>();
      for (const c of table.cases as RoomCase[]) out.set(c.id, (await runRoomCase(small[n].dialer, c, (k) => used[n].push(k))).join("; "));
      return out;
    });
    const lease = perBroker((n) => wholeLease(shipped[n].dialer));
    const got = await outcomes;
    const carried = await lease;
    const during = await perBroker((n) => searchDuringStay(shipped[n], n));
    const secrets = NAMES.map((n) => during[n] + found(small[n].root, used[n].flatMap(secretsOf)));

    const evidence = {
      about: "Written by `npm run evidence:room` in deploy/cf-broker (interop/room.test.ts) from two real broker processes; a plain `npm run test:interop` compares with it.",
      cases: (table.cases as RoomCase[]).map((c) => ({ id: c.id, want: c.want.join("; "), go: got.go.get(c.id), worker: got.worker.get(c.id) })),
      secrets_found: secrets[0]! + secrets[1]!,
      secrets_searched: "role tokens and payloads, as raw bytes, hex and base64, in everything either broker stored or printed, during a stay and after it",
      limits: {
        max_messages: Math.min(goDefaults.max_messages, Number(shippedVars.ROOM_MAX_MESSAGES)),
        max_bytes: Math.min(goDefaults.max_bytes, Number(shippedVars.ROOM_MAX_BYTES)),
        max_lifetime_sec: Math.min(goDefaults.max_lifetime_sec, Number(shippedVars.ROOM_MAX_LIFETIME_SEC)),
        max_unpaired_sec: Math.min(goDefaults.max_unpaired_sec, Number(shippedVars.ROOM_MAX_UNPAIRED_SEC)),
      },
      two_hour_lease: { sent: LEASE_MESSAGES, go: carried.go, worker: carried.worker },
    };
    for (const n of NAMES) expect(carried[n]).toMatchObject({ messages: LEASE_MESSAGES, closed: false });
    for (const c of evidence.cases) expect(c).toEqual({ ...c, go: c.want, worker: c.want });
    expect(evidence.secrets_found).toBe(0);
    if (process.env.ROOM_EVIDENCE === "write") writeFileSync(EVIDENCE, JSON.stringify(evidence, null, 2) + "\n");
    expect(evidence).toEqual(JSON.parse(readFileSync(EVIDENCE, "utf8")));
  });
});
