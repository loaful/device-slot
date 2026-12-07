import { abortAllDurableObjects, env, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach } from "vitest";

// Every test starts from an empty broker: no sockets, sessions, routes, or
// channel reservations. reset() leaves Durable Object SQLite in place, so the
// control object's storage is wiped and every object restarted instead.
beforeEach(async () => {
  await runInDurableObject(controlStub(), (_i, state) => state.storage.deleteAll());
  await abortAllDurableObjects();
});
import { encodeStdBase64, helloSigningPayload, loginSigningPayload, randomHex } from "../src/crypto";

export const BASE = "http://broker.test/slot";

export interface KeyPair {
  pub: Uint8Array;
  pubB64: string;
  priv: CryptoKey;
}

export async function newKey(): Promise<KeyPair> {
  const kp = (await crypto.subtle.generateKey({ name: "Ed25519" }, true, ["sign", "verify"])) as CryptoKeyPair;
  const pub = new Uint8Array((await crypto.subtle.exportKey("raw", kp.publicKey)) as ArrayBuffer);
  return { pub, pubB64: encodeStdBase64(pub), priv: kp.privateKey };
}

export async function sign(k: KeyPair, data: Uint8Array): Promise<string> {
  return encodeStdBase64(new Uint8Array(await crypto.subtle.sign({ name: "Ed25519" }, k.priv, data)));
}

export function controlStub(): DurableObjectStub {
  return env.CONTROL.get(env.CONTROL.idFromName("control"));
}

export async function login(k: KeyPair, principal: string, extra: Record<string, unknown> = {}): Promise<Response> {
  const ts = Math.floor(Date.now() / 1000);
  const nonce = randomHex(12);
  const sig = await sign(k, loginSigningPayload(principal, BigInt(ts), nonce));
  return SELF.fetch(`${BASE}/v1/auth/login`, {
    method: "POST",
    body: JSON.stringify({ principal, pub_key: k.pubB64, timestamp: ts, nonce, sig, ttl_sec: 0, ...extra }),
  });
}

export async function loginToken(k: KeyPair, principal: string): Promise<string> {
  const r = await login(k, principal);
  if (r.status !== 200) throw new Error(`login failed: ${r.status} ${await r.text()}`);
  return ((await r.json()) as { token: string }).token;
}

/** A test-side control WebSocket with an awaitable inbox. */
export class Peer {
  private inbox: string[] = [];
  private waiters: ((m: string | null) => void)[] = [];
  closed = false;
  closeCode = 0;
  closeReason = "";
  /** Messages received so far, consumed or not. */
  received = 0;

  constructor(readonly ws: WebSocket) {
    // Standard WebSocket binaryType defaults to "blob" at this compatibility date.
    ws.binaryType = "arraybuffer";
    ws.accept();
    ws.addEventListener("message", (ev) => {
      this.received++;
      const data = typeof ev.data === "string" ? ev.data : new TextDecoder().decode(ev.data as ArrayBuffer);
      const w = this.waiters.shift();
      if (w) w(data);
      else this.inbox.push(data);
    });
    ws.addEventListener("close", (ev) => {
      this.closed = true;
      this.closeCode = ev.code;
      this.closeReason = ev.reason;
      for (const w of this.waiters.splice(0)) w(null);
    });
  }

  static async open(path = "/v1/control", headers: Record<string, string> = {}): Promise<Peer> {
    const r = await SELF.fetch(`${BASE}${path}`, { headers: { Upgrade: "websocket", Connection: "Upgrade", ...headers } });
    if (r.status !== 101 || !r.webSocket) throw new Error(`upgrade failed: ${r.status} ${await r.text()}`);
    return new Peer(r.webSocket);
  }

  /** Next message as raw text, or null once the socket closed. */
  next(timeoutMs = 3000): Promise<string | null> {
    const m = this.inbox.shift();
    if (m !== undefined) return Promise.resolve(m);
    if (this.closed) return Promise.resolve(null);
    return new Promise((resolve, reject) => {
      const w = (v: string | null) => {
        clearTimeout(t);
        resolve(v);
      };
      // A timed-out wait gives up its place, so the next message is not lost.
      const t = setTimeout(() => {
        this.waiters.splice(this.waiters.indexOf(w) >>> 0, 1);
        reject(new Error("timed out waiting for a message"));
      }, timeoutMs);
      this.waiters.push(w);
    });
  }

  async nextJSON(timeoutMs?: number): Promise<Record<string, any>> {
    const m = await this.next(timeoutMs);
    if (m === null) throw new Error("socket closed");
    return JSON.parse(m);
  }

  send(v: unknown): void {
    this.ws.send(typeof v === "string" ? v : JSON.stringify(v));
  }

  async waitClosed(timeoutMs = 3000): Promise<void> {
    const deadline = Date.now() + timeoutMs;
    while (!this.closed) {
      if (Date.now() > deadline) throw new Error("socket did not close");
      await this.next(Math.max(1, deadline - Date.now())).catch(() => null);
    }
  }

  close(): void {
    try {
      this.ws.close(1000, "bye");
    } catch {
      // ignore
    }
  }
}

/** Opens a control socket and completes the hello for `role`. */
export async function connect(
  role: "host" | "caller" | "diskless_caller",
  id: string,
  key: KeyPair | null,
  token = "",
): Promise<{ peer: Peer; welcome: Record<string, any>; brokerID: string }> {
  const peer = await Peer.open();
  const ch = await peer.nextJSON();
  if (ch.type !== "challenge") throw new Error("expected challenge, got " + JSON.stringify(ch));
  const hello: Record<string, unknown> = { type: "hello", role };
  if (id) hello.id = id;
  if (token) hello.token = token;
  if (key) {
    hello.pub_key = key.pubB64;
    hello.sig = await sign(key, helloSigningPayload(ch.broker_id, ch.nonce, role, id));
  }
  peer.send(hello);
  const welcome = await peer.nextJSON();
  return { peer, welcome, brokerID: ch.broker_id };
}

export async function status(): Promise<Record<string, any>> {
  const r = await SELF.fetch(`${BASE}/v1/status`);
  return ((await r.json()) as { data: Record<string, any> }).data;
}

export async function eventually(check: () => Promise<boolean>, timeoutMs = 3000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!(await check())) {
    if (Date.now() > deadline) throw new Error("condition not met in time");
    await new Promise((r) => setTimeout(r, 20));
  }
}
