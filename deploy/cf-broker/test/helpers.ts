import { abortAllDurableObjects, env, runInDurableObject, SELF } from "cloudflare:test";
import { beforeEach } from "vitest";
import { LEDGER_OBJECT_NAME } from "../src/config";

// Every test starts from an empty broker: no sockets or channel reservations.
// reset() leaves Durable Object SQLite in place, so the ledger object's storage
// is wiped and every object restarted instead.
beforeEach(async () => {
  await runInDurableObject(ledgerStub(), (_i, state) => state.storage.deleteAll());
  await abortAllDurableObjects();
});

export const BASE = "http://broker.test/slot";

export function ledgerStub(): DurableObjectStub {
  return env.LEDGER.get(env.LEDGER.idFromName(LEDGER_OBJECT_NAME));
}

/** A test-side WebSocket with an awaitable inbox. */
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

  static async open(path: string, headers: Record<string, string> = {}): Promise<Peer> {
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

export const UPGRADE = { Upgrade: "websocket", Connection: "Upgrade" };

export function rid(n: number): string {
  return n.toString(16).padStart(32, "0");
}

export function lendPath(id: string, role: string, exp?: number): string {
  let p = `/v1/lend?id=${id}&role=${role}`;
  if (exp !== undefined) p += `&exp=${exp}`;
  return p;
}

export function lendStub(id: string): DurableObjectStub {
  return env.DATA.get(env.DATA.idFromName(`/lend/${id}`));
}

export type ChannelRow = {
  key: string;
  gen: number;
  active: number;
  expires_ms: number;
};

export async function channelRows(): Promise<ChannelRow[]> {
  return runInDurableObject(ledgerStub(), (_i, state) => state.storage.sql.exec<ChannelRow>("SELECT * FROM channels").toArray());
}

export function bin(...bytes: number[]): ArrayBuffer {
  return new Uint8Array(bytes).buffer;
}

export async function nextRaw(p: Peer): Promise<string | ArrayBuffer | null> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("timed out")), 3000);
    p.ws.addEventListener(
      "message",
      (ev) => {
        clearTimeout(t);
        resolve(ev.data as string | ArrayBuffer);
      },
      { once: true },
    );
  });
}
