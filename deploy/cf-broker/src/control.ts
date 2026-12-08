// ControlBroker: the singleton SQLite-backed Durable Object that serves the
// broker's HTTP endpoints (healthz, status, auth login/logout/status) and the
// `<prefix>/v1/control` WebSocket, ported from internal/broker/server.go and
// internal/broker/auth.go.
//
// Invariants kept from the Go broker:
//   - Routing-only. It relays control requests between callers and hosts and
//     never mints, extends, or authorizes a lease; it holds no signing key.
//   - Broker auth sessions are Ed25519 proof-of-possession logins, stored only
//     as SHA-256 token hashes, revocable, and re-checked on every request.
//   - Host routes are bound to the first Ed25519 key that claims them for
//     HOST_OWNER_TTL_SEC after disconnect, bounded by MAX_HOST_OWNERS.
//
// Hibernation: every control socket is accepted with ctx.acceptWebSocket and
// its whole per-connection state lives in its attachment or in SQLite, so an
// idle broker with connected providers is evicted from memory and accrues no
// duration charges. In-memory state is limited to timers and in-flight route
// correlations; a pending setTimeout keeps the object resident, so neither
// can be lost to hibernation.

import { DurableObject } from "cloudflare:workers";
import {
  DEFAULT_AUTH_TTL_SEC,
  Env,
  HELLO_TIMEOUT_MS,
  HTTP_BODY_LIMIT,
  Limits,
  LOGIN_MAX_SKEW_SEC,
  MAX_AUTH_TTL_SEC,
  MAX_CONTROL_MESSAGE_BYTES,
  limitsFrom,
  normalizePrefix,
  requireCallerAuth,
  ROUTE_TIMEOUT_MS,
} from "./config";
import {
  decodeStdBase64,
  ed25519Verify,
  encodeStdBase64,
  loginSigningPayload,
  randomHex,
  sha256Hex,
  verifyHello,
} from "./crypto";
import { dInt64, dString, dStruct, goMapJSON, goString, JNode, JSONIncompleteError, ObjWriter, parseJSON, RawJSON } from "./gojson";
import {
  AnnouncedSlot,
  Code,
  ControlMessage,
  decodeControlMessage,
  encodeControlMessage,
  encodeSlots,
  isValidID,
  msg,
  RoleCaller,
  RoleDisklessCaller,
  RoleHost,
  TypeChallenge,
  TypeHello,
  TypeHostAnnounce,
  TypeListSlotsReq,
  TypeListSlotsResp,
  TypePreemptNotice,
  TypeRouteReq,
  TypeRouteResp,
  TypeWelcome,
} from "./wire";

const CONTROL_TAG = "ctl";

/** Per-socket state, persisted with serializeAttachment so it survives hibernation. */
type Attachment =
  | { st: "hello"; cid: string; nonce: string }
  | { st: "host"; cid: string; id: string; pub: string }
  | { st: "caller"; cid: string; role: string; principal: string; tokenHash: string; hasToken: boolean }
  | { st: "closed"; cid: string };

/** broker.loginRequest */
interface LoginRequest {
  principal: string;
  pub_key: string;
  sig: string;
  nonce: string;
  timestamp: bigint;
  ttl_sec: bigint;
}

const decodeLogin = dStruct<LoginRequest>({
  principal: dString,
  pub_key: dString,
  sig: dString,
  nonce: dString,
  timestamp: dInt64,
  ttl_sec: dInt64,
});

/** The token/principal body of auth/logout and auth/status. */
const decodeTokenRequest = dStruct<{ token: string; principal: string }>({ token: dString, principal: dString });

interface PendingRoute {
  callerCid: string;
  caller: WebSocket;
  hostCid: string;
  requestID: string;
  timer: ReturnType<typeof setTimeout>;
  /** Unblocks the caller's next frame (one route in flight per caller, as in Go). */
  done: () => void;
}

/**
 * Frames a socket may have waiting behind the one being handled. The Go
 * broker reads a caller's next frame only after the previous route finished,
 * so TCP backpressure bounds the backlog; here it is bounded explicitly.
 */
const MAX_QUEUED_CONTROL_FRAMES = 32;

/**
 * Returned by a frame handler whose work outlives the frame (a routed request
 * waiting for the host): the socket's next frame waits for `held`, while the
 * WebSocket event itself completes at once.
 */
interface Hold {
  held: Promise<void>;
}

interface AuthRow {
  token_hash: string;
  principal: string;
  pub_key: string;
  issued_at: number;
  expires_at: number;
  [k: string]: SqlStorageValue;
}

interface HostRow {
  host_id: string;
  cid: string;
  pub_key: string;
  slots: string;
  updated_at: string;
  [k: string]: SqlStorageValue;
}

export class HTTPError {
  constructor(
    readonly status: number,
    readonly body: Record<string, unknown>,
  ) {}
}

export function jsonResponse(status: number, body: unknown): Response {
  return new Response(goMapJSON(body) + "\n", {
    status,
    headers: { "Content-Type": "application/json", "Cache-Control": "no-store" },
  });
}

/** Go's http.Error: text/plain body with a trailing newline. */
export function textError(status: number, text: string, extra: Record<string, string> = {}): Response {
  return new Response(text + "\n", {
    status,
    headers: { "Content-Type": "text/plain; charset=utf-8", "X-Content-Type-Options": "nosniff", ...extra },
  });
}

/** RFC 3339 in UTC at second precision, like Go's time.RFC3339 on a UTC time. */
function rfc3339(ms: number): string {
  return new Date(Math.floor(ms / 1000) * 1000).toISOString().replace(".000Z", "Z");
}

function nowSec(): number {
  return Math.floor(Date.now() / 1000);
}

/** Validates the Upgrade handshake the way coder/websocket's Accept does. */
export function rejectNonWebSocket(request: Request): Response | null {
  if (request.method !== "GET") {
    return textError(405, "WebSocket protocol violation: handshake request method is not GET");
  }
  const conn = request.headers.get("Connection") ?? "";
  if (!conn.toLowerCase().split(",").some((t) => t.trim() === "upgrade")) {
    return textError(426, `WebSocket protocol violation: Connection header ${goString(conn)} does not contain Upgrade`, {
      Connection: "Upgrade",
      Upgrade: "websocket",
    });
  }
  const up = request.headers.get("Upgrade") ?? "";
  if (!up.toLowerCase().split(",").some((t) => t.trim() === "websocket")) {
    return textError(426, `WebSocket protocol violation: Upgrade header ${goString(up)} does not contain websocket`, {
      Connection: "Upgrade",
      Upgrade: "websocket",
    });
  }
  return null;
}

const decoder = new TextDecoder();

export function frameBytes(message: string | ArrayBuffer): number {
  return typeof message === "string" ? new TextEncoder().encode(message).length : message.byteLength;
}

export class ControlBroker extends DurableObject<Env> {
  private readonly sql: SqlStorage;
  private readonly limits: Limits;
  private readonly prefix: string;
  private readonly requireAuth: boolean;
  private readonly brokerID: string;
  private readonly helloTimers = new Map<string, ReturnType<typeof setTimeout>>();
  private readonly pending = new Map<string, PendingRoute>();
  private readonly chains = new Map<string, Promise<void>>();
  private readonly queued = new Map<string, number>();

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    this.limits = limitsFrom(env);
    this.prefix = normalizePrefix(env.PATH_PREFIX);
    this.requireAuth = requireCallerAuth(env);
    this.sql.exec(`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`);
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS auth_sessions (
         token_hash TEXT PRIMARY KEY, principal TEXT NOT NULL, pub_key TEXT NOT NULL,
         issued_at INTEGER NOT NULL, expires_at INTEGER NOT NULL)`,
    );
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS host_owners (
         host_id TEXT PRIMARY KEY, pub_key TEXT NOT NULL, last_seen_ms INTEGER NOT NULL)`,
    );
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS hosts (
         host_id TEXT PRIMARY KEY, cid TEXT NOT NULL, pub_key TEXT NOT NULL,
         slots TEXT NOT NULL, updated_at TEXT NOT NULL)`,
    );
    // Data-channel accounting for MAX_ACTIVE_CHANNELS / MAX_PENDING_RENDEZVOUS
    // across the per-channel DataChannel objects. Rows expire on their own so
    // a channel object that dies without releasing cannot leak capacity.
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS channels (
         key TEXT PRIMARY KEY, gen INTEGER NOT NULL, active INTEGER NOT NULL, expires_ms INTEGER NOT NULL)`,
    );
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS lend_rate (
         id INTEGER PRIMARY KEY CHECK (id = 1), window_start_ms INTEGER NOT NULL, count INTEGER NOT NULL)`,
    );
    this.brokerID = this.loadBrokerID(env.BROKER_ID);
    this.reconcileHosts();
  }

  private loadBrokerID(configured: string | undefined): string {
    const fixed = (configured ?? "").trim();
    if (fixed !== "") return fixed;
    const row = this.sql.exec<{ v: string }>(`SELECT v FROM meta WHERE k = 'broker_id'`).toArray()[0];
    if (row) return row.v;
    const id = "brk-" + randomHex(6);
    this.sql.exec(`INSERT INTO meta (k, v) VALUES ('broker_id', ?)`, id);
    return id;
  }

  /**
   * Drop host rows whose socket is gone. Sockets survive hibernation but not
   * an object restart, so after a restart every stale route is cleared here.
   */
  private reconcileHosts(): void {
    const live = new Set<string>();
    for (const ws of this.ctx.getWebSockets(CONTROL_TAG)) {
      const att = this.att(ws);
      if (att?.st === "host") live.add(att.cid);
    }
    for (const row of this.sql.exec<HostRow>(`SELECT * FROM hosts`).toArray()) {
      if (!live.has(row.cid)) this.removeHostRow(row.host_id, row.cid, row.pub_key);
    }
  }

  // ---------------------------------------------------------------- HTTP ----

  override async fetch(request: Request): Promise<Response> {
    const route = new URL(request.url).pathname;
    try {
      switch (route) {
        case "/healthz":
          return this.handleHealthz(request);
        case "/v1/status":
          return this.handleStatus(request);
        case "/v1/auth/login":
          return await this.handleAuthLogin(request);
        case "/v1/auth/logout":
          return await this.handleAuthLogout(request);
        case "/v1/auth/status":
          return await this.handleAuthStatus(request);
        case "/v1/control":
          return this.handleControlUpgrade(request);
        default:
          return textError(404, "404 page not found");
      }
    } catch (e) {
      if (e instanceof HTTPError) return jsonResponse(e.status, e.body);
      throw e;
    }
  }

  private handleHealthz(request: Request): Response {
    if (request.method !== "GET") return jsonResponse(405, { ok: false, error: "method not allowed" });
    return jsonResponse(200, { ok: true, broker_id: this.brokerID });
  }

  private handleStatus(request: Request): Response {
    if (request.method !== "GET") return jsonResponse(405, { ok: false, error: "method not allowed" });
    return jsonResponse(200, { ok: true, data: new RawJSON(this.statusJSON()) });
  }

  /** Encodes broker.Status in Go struct field order. */
  statusJSON(): string {
    const hosts = this.hostSummariesJSON();
    return new ObjWriter()
      .str("broker_id", this.brokerID)
      .str("path_prefix", this.prefix)
      .num("connected_hosts", hosts.length)
      .num("active_channels", this.activeChannels())
      .num("active_auth_sessions", this.activeAuthCount())
      .raw("hosts", `[${hosts.join(",")}]`)
      .done();
  }

  private isLendKey(key: string): boolean {
    return key.startsWith("/lend/");
  }

  private channelCount(active: 0 | 1, scope: "data" | "lend", exceptKey = ""): number {
    const filter = scope === "lend" ? "key LIKE '/lend/%'" : "key NOT LIKE '/lend/%'";
    return this.sql
      .exec<{ n: number }>(
        `SELECT COUNT(*) AS n FROM channels WHERE active = ? AND expires_ms > ? AND key != ? AND ${filter}`,
        active,
        Date.now(),
        exceptKey,
      )
      .one().n;
  }

  private activeChannels(): number {
    return this.channelCount(1, "data");
  }

  // ---- data-channel accounting (RPC from the Worker and DataChannel) ----

  /** Pre-upgrade admission for `/v1/data`: false once MAX_ACTIVE_CHANNELS are spliced. */
  admitData(): boolean {
    return this.activeChannels() < this.limits.maxActiveChannels;
  }

  /**
   * Pre-upgrade admission for `/v1/lend`: enforces the per-minute lend rate cap
   * and lend's own active/pending quotas without borrowing from `/v1/data`.
   */
  admitLend(role: "caller" | "host"): { ok: true } | { ok: false; error: string } {
    const now = Date.now();
    if (this.limits.lendRatePerMin > 0) {
      const row = this.sql
        .exec<{ window_start_ms: number; count: number }>(`SELECT window_start_ms, count FROM lend_rate WHERE id = 1`)
        .toArray()[0];
      if (!row || now - row.window_start_ms >= 60_000) {
        this.sql.exec(
          `INSERT INTO lend_rate (id, window_start_ms, count) VALUES (1, ?, 1)
           ON CONFLICT(id) DO UPDATE SET window_start_ms = excluded.window_start_ms, count = 1`,
          now,
        );
      } else if (row.count >= this.limits.lendRatePerMin) {
        return { ok: false, error: "broker lend rate limit reached" };
      } else {
        this.sql.exec(`UPDATE lend_rate SET count = count + 1 WHERE id = 1`);
      }
    }
    if (this.channelCount(1, "lend") >= this.limits.lendMaxActive) {
      return { ok: false, error: "broker active lend channel limit reached" };
    }
    if (role === "caller" && this.channelCount(0, "lend") >= this.limits.lendMaxPending) {
      return { ok: false, error: "broker pending lend rendezvous limit reached" };
    }
    return { ok: true };
  }

  // Every reservation row names the DataChannel pairing attempt (`gen`,
  // strictly increasing per key) that holds it, so a late call from an ended
  // attempt is a no-op.

  /**
   * A first peer is waiting for its partner. Enforces the key's own namespace
   * pending cap (`MAX_PENDING_RENDEZVOUS` for `/v1/data`, `LEND_MAX_PENDING`
   * for `/v1/lend`) so `/v1/lend` never shrinks `/v1/data`'s quota.
   */
  reserveChannel(key: string, gen: number, expiresMs: number): boolean {
    this.sql.exec(`DELETE FROM channels WHERE expires_ms <= ?`, Date.now());
    const held = this.sql.exec<{ gen: number }>(`SELECT gen FROM channels WHERE key = ?`, key).toArray()[0];
    if (held && held.gen >= gen) return false;
    const scope = this.isLendKey(key) ? "lend" : "data";
    const cap = scope === "lend" ? this.limits.lendMaxPending : this.limits.maxPendingRendezvous;
    if (this.channelCount(0, scope, key) >= cap) return false;
    // A newer attempt replaces whatever an ended one left behind.
    this.sql.exec(
      `INSERT INTO channels (key, gen, active, expires_ms) VALUES (?, ?, 0, ?)
       ON CONFLICT(key) DO UPDATE SET gen = excluded.gen, active = 0, expires_ms = excluded.expires_ms`,
      key,
      gen,
      expiresMs,
    );
    return true;
  }

  /**
   * Both peers are present: turns attempt `gen`'s pending reservation into an
   * active one under the key's own namespace active cap.
   */
  activateChannel(key: string, gen: number, expiresMs: number): boolean {
    const held = this.sql
      .exec(`SELECT 1 FROM channels WHERE key = ? AND gen = ? AND active = 0 AND expires_ms > ?`, key, gen, Date.now())
      .toArray().length;
    if (held === 0) return false;
    const scope = this.isLendKey(key) ? "lend" : "data";
    const cap = scope === "lend" ? this.limits.lendMaxActive : this.limits.maxActiveChannels;
    if (this.channelCount(1, scope, key) >= cap) {
      this.releaseChannel(key, gen);
      return false;
    }
    this.sql.exec(`UPDATE channels SET active = 1, expires_ms = ? WHERE key = ? AND gen = ?`, expiresMs, key, gen);
    return true;
  }

  /**
   * Extends attempt `gen`'s active reservation. False when it lapsed or is
   * gone: a lapsed slot may have been granted to another pair, so it is
   * never re-created here.
   */
  renewChannel(key: string, gen: number, expiresMs: number): boolean {
    return (
      this.sql.exec(
        `UPDATE channels SET expires_ms = ? WHERE key = ? AND gen = ? AND active = 1 AND expires_ms > ?`,
        expiresMs,
        key,
        gen,
        Date.now(),
      ).rowsWritten > 0
    );
  }

  releaseChannel(key: string, gen: number): void {
    this.sql.exec(`DELETE FROM channels WHERE key = ? AND gen = ?`, key, gen);
  }

  private hostRows(): HostRow[] {
    return this.sql.exec<HostRow>(`SELECT * FROM hosts ORDER BY host_id`).toArray();
  }

  private hostSummariesJSON(): string[] {
    return this.hostRows().map((h) =>
      new ObjWriter()
        .str("host_id", h.host_id)
        .str("host_pub", h.pub_key)
        .raw("slots", h.slots)
        .str("updated_at", h.updated_at)
        .done(),
    );
  }

  private async readBody(request: Request, what: string): Promise<JNode> {
    // io.LimitReader(r.Body, 16 KiB) then json.Decoder.Decode: the first JSON
    // value within the limit wins, and anything after it is ignored.
    try {
      return await decodeFirstValue(request, HTTP_BODY_LIMIT);
    } catch {
      throw new HTTPError(400, { ok: false, code: Code.InvalidInput, error: `invalid ${what} json` });
    }
  }

  private requirePost(request: Request): void {
    if (request.method !== "POST") {
      throw new HTTPError(405, { ok: false, code: Code.UsageError, error: "method not allowed" });
    }
  }

  private async handleAuthLogin(request: Request): Promise<Response> {
    this.requirePost(request);
    const root = await this.readBody(request, "login");
    let req: LoginRequest;
    try {
      req = decodeLogin(root, { principal: "", pub_key: "", sig: "", nonce: "", timestamp: 0n, ttl_sec: 0n });
    } catch {
      throw new HTTPError(400, { ok: false, code: Code.InvalidInput, error: "invalid login json" });
    }
    const { principal, pub_key: pubB64, sig: sigB64, nonce, timestamp: ts, ttl_sec: ttlSec } = req;
    const fail = (code: string, error: string) =>
      new HTTPError(code === Code.ResourceLocked ? 429 : 401, { ok: false, code, error });

    if (!isValidID(principal)) throw fail(Code.InvalidInput, `invalid principal ${goString(principal)}`);
    const pub = decodeStdBase64(pubB64);
    if (!pub || pub.length !== 32) throw fail(Code.InvalidInput, "invalid ed25519 public key");
    const sig = decodeStdBase64(sigB64);
    if (!sig || sig.length !== 64) throw fail(Code.TicketInvalid, "invalid login signature");
    const now = nowSec();
    const skew = BigInt(now) - ts;
    if (skew < -BigInt(LOGIN_MAX_SKEW_SEC) || skew > BigInt(LOGIN_MAX_SKEW_SEC)) {
      throw fail(Code.TicketInvalid, "login timestamp outside allowed clock skew");
    }
    if (!(await ed25519Verify(pub, sig, loginSigningPayload(principal, ts, nonce)))) {
      throw fail(Code.TicketInvalid, "login ed25519 signature verification failed");
    }
    let ttl = Number(ttlSec);
    if (ttlSec <= 0n) ttl = DEFAULT_AUTH_TTL_SEC;
    if (ttlSec > BigInt(MAX_AUTH_TTL_SEC)) ttl = MAX_AUTH_TTL_SEC;
    const token = "dst_" + randomHex(32);
    const tokenHash = await sha256Hex(token);
    const rec = {
      token_hash: tokenHash,
      principal,
      pub_key: encodeStdBase64(pub),
      issued_at: now,
      expires_at: now + ttl,
    };
    // No await from here on: prune, capacity check, and insert are atomic.
    this.sql.exec(`DELETE FROM auth_sessions WHERE expires_at <= ?`, nowSec());
    const live = this.sql.exec<{ n: number }>(`SELECT COUNT(*) AS n FROM auth_sessions`).one().n;
    if (live >= this.limits.maxAuthSessions) {
      throw fail(Code.ResourceLocked, `broker auth session capacity reached (${this.limits.maxAuthSessions})`);
    }
    this.sql.exec(
      `INSERT INTO auth_sessions (token_hash, principal, pub_key, issued_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
      rec.token_hash,
      rec.principal,
      rec.pub_key,
      rec.issued_at,
      rec.expires_at,
    );
    return jsonResponse(200, {
      ok: true,
      token,
      principal: rec.principal,
      pub_key: rec.pub_key,
      issued_at: rec.issued_at,
      expires_at: rec.expires_at,
      broker_id: this.brokerID,
    });
  }

  private async tokenFields(request: Request, what: string): Promise<{ token: string; principal: string }> {
    const root = await this.readBody(request, what);
    try {
      return decodeTokenRequest(root, { token: "", principal: "" });
    } catch {
      throw new HTTPError(400, { ok: false, code: Code.InvalidInput, error: `invalid ${what} json` });
    }
  }

  private async handleAuthLogout(request: Request): Promise<Response> {
    this.requirePost(request);
    const { token } = await this.tokenFields(request, "logout");
    if (token === "") return jsonResponse(200, { ok: true, revoked: false });
    const th = await sha256Hex(token);
    const revoked = this.sql.exec(`DELETE FROM auth_sessions WHERE token_hash = ?`, th).rowsWritten > 0;
    if (revoked) {
      for (const ws of this.ctx.getWebSockets(CONTROL_TAG)) {
        const att = this.att(ws);
        if (att?.st === "caller" && att.tokenHash === th) this.drop(ws, 1008, "broker auth session revoked");
      }
    }
    return jsonResponse(200, { ok: true, revoked });
  }

  private async handleAuthStatus(request: Request): Promise<Response> {
    this.requirePost(request);
    const { token, principal } = await this.tokenFields(request, "auth status");
    const sess = token === "" ? null : this.validateHash(await sha256Hex(token), principal, null);
    if (!sess) return jsonResponse(200, { ok: true, active: false });
    return jsonResponse(200, {
      ok: true,
      active: true,
      principal: sess.principal,
      pub_key: sess.pub_key,
      expires_at: sess.expires_at,
    });
  }

  /** AuthStore.ValidateHash: unexpired, unrevoked, and bound to principal/pub when given. */
  private validateHash(tokenHash: string, principal: string, pub: Uint8Array | null): AuthRow | null {
    if (tokenHash === "") return null;
    const row = this.sql.exec<AuthRow>(`SELECT * FROM auth_sessions WHERE token_hash = ?`, tokenHash).toArray()[0];
    if (!row || nowSec() >= row.expires_at) return null;
    if (principal !== "" && row.principal !== principal) return null;
    if (pub !== null && pub.length > 0) {
      const recPub = decodeStdBase64(row.pub_key);
      if (!recPub || !constantTimeEqual(recPub, pub)) return null;
    }
    return row;
  }

  private activeAuthCount(): number {
    return this.sql.exec<{ n: number }>(`SELECT COUNT(*) AS n FROM auth_sessions WHERE expires_at > ?`, nowSec()).one()
      .n;
  }

  // ---------------------------------------------------- control WebSocket ----

  private openControlSockets(): WebSocket[] {
    return this.ctx.getWebSockets(CONTROL_TAG).filter((ws) => {
      const att = this.att(ws);
      return att !== null && att.st !== "closed";
    });
  }

  private handleControlUpgrade(request: Request): Response {
    if (this.openControlSockets().length >= this.limits.maxControlConns) {
      return jsonResponse(429, {
        ok: false,
        code: Code.ResourceLocked,
        error: "broker control connection limit reached",
      });
    }
    const bad = rejectNonWebSocket(request);
    if (bad) return bad;

    const pair = new WebSocketPair();
    const client = pair[0];
    const server = pair[1];
    this.ctx.acceptWebSocket(server, [CONTROL_TAG]);
    const cid = randomHex(8);
    const nonce = randomHex(32);
    server.serializeAttachment({ st: "hello", cid, nonce } satisfies Attachment);
    this.send(server, msg(TypeChallenge, { broker_id: this.brokerID, nonce }));
    this.helloTimers.set(
      cid,
      setTimeout(() => {
        this.helloTimers.delete(cid);
        const att = this.att(server);
        if (att?.st === "hello" && att.cid === cid) {
          this.welcomeFail(server, Code.TicketInvalid, "expected hello");
        }
      }, HELLO_TIMEOUT_MS),
    );
    // No Sec-WebSocket-Extensions header: permessage-deflate is never
    // negotiated (also pinned off by the no_web_socket_compression flag).
    return new Response(null, { status: 101, webSocket: client });
  }

  override async webSocketMessage(ws: WebSocket, message: string | ArrayBuffer): Promise<void> {
    const att = this.att(ws);
    if (!att || att.st === "closed") return;
    if (frameBytes(message) > MAX_CONTROL_MESSAGE_BYTES) {
      // coder/websocket's read limit: close with StatusMessageTooBig.
      this.drop(ws, 1009, "message too big");
      return;
    }
    if ((this.queued.get(att.cid) ?? 0) >= MAX_QUEUED_CONTROL_FRAMES) {
      this.drop(ws, 1008, "too many queued control messages");
      return;
    }
    const text = typeof message === "string" ? message : decoder.decode(message);
    // One frame at a time per socket, like the Go read loop: a caller's next
    // frame waits until its routed request has been answered.
    await this.serialize(att.cid, () => this.dispatch(ws, text));
  }

  /**
   * Runs `fn` after every earlier frame of `cid` is handled and released.
   * Resolves when `fn` returns; a Hold it returns delays only later frames.
   */
  private serialize(cid: string, fn: () => Promise<Hold | void> | Hold | void): Promise<void> {
    this.queued.set(cid, (this.queued.get(cid) ?? 0) + 1);
    const prev = this.chains.get(cid) ?? Promise.resolve();
    const ran = prev.then(fn, fn);
    const next = ran.then(() => {});
    const tail = ran.then((h) => h?.held, () => {}).catch(() => {});
    this.chains.set(cid, tail);
    void tail.then(() => {
      const n = (this.queued.get(cid) ?? 1) - 1;
      if (n <= 0) this.queued.delete(cid);
      else this.queued.set(cid, n);
      if (this.chains.get(cid) === tail) this.chains.delete(cid);
    });
    return next;
  }

  private async dispatch(ws: WebSocket, text: string): Promise<Hold | void> {
    const att = this.att(ws);
    if (!att) return;
    switch (att.st) {
      case "hello":
        return this.handleHello(ws, att, text);
      case "host":
        return this.handleHostFrame(ws, att, text);
      case "caller":
        return this.handleCallerFrame(ws, att, text);
      case "closed":
        return;
    }
  }

  override async webSocketClose(ws: WebSocket): Promise<void> {
    this.cleanup(ws);
  }

  override async webSocketError(ws: WebSocket): Promise<void> {
    this.cleanup(ws);
  }

  private att(ws: WebSocket): Attachment | null {
    return (ws.deserializeAttachment() as Attachment | null) ?? null;
  }

  private send(ws: WebSocket, m: ControlMessage): boolean {
    return this.sendRaw(ws, encodeControlMessage(m));
  }

  private sendRaw(ws: WebSocket, text: string): boolean {
    try {
      ws.send(text);
      return true;
    } catch {
      return false;
    }
  }

  private welcomeFail(ws: WebSocket, code: string, error: string): void {
    this.send(ws, msg(TypeWelcome, { ok: false, code, error }));
    this.drop(ws, 1008, error);
  }

  /** Close a socket and release everything it held (idempotent). */
  private drop(ws: WebSocket, code: number, reason: string): void {
    this.cleanup(ws);
    try {
      ws.close(code, reason.slice(0, 120));
    } catch {
      // already closed
    }
  }

  private cleanup(ws: WebSocket): void {
    const att = this.att(ws);
    if (!att || att.st === "closed") return;
    ws.serializeAttachment({ st: "closed", cid: att.cid } satisfies Attachment);
    const t = this.helloTimers.get(att.cid);
    if (t !== undefined) {
      clearTimeout(t);
      this.helloTimers.delete(att.cid);
    }
    if (att.st === "host") {
      this.removeHostRow(att.id, att.cid, att.pub);
      for (const [corr, p] of this.pending) {
        if (p.hostCid !== att.cid) continue;
        this.finishRoute(corr, routeFail(p.requestID, Code.BrokerUnreachable, "host disconnected before replying"));
      }
    }
    if (att.st === "caller") {
      for (const [corr, p] of this.pending) {
        if (p.callerCid !== att.cid) continue;
        clearTimeout(p.timer);
        this.pending.delete(corr);
        p.done();
      }
    }
  }

  // ---- hello / admission ----

  private async handleHello(ws: WebSocket, att: Extract<Attachment, { st: "hello" }>, text: string): Promise<void> {
    const t = this.helloTimers.get(att.cid);
    if (t !== undefined) {
      clearTimeout(t);
      this.helloTimers.delete(att.cid);
    }
    let hello: ControlMessage;
    try {
      hello = decodeControlMessage(text);
    } catch {
      return this.welcomeFail(ws, Code.TicketInvalid, "expected hello");
    }
    if (hello.type !== TypeHello) return this.welcomeFail(ws, Code.TicketInvalid, "expected hello");

    switch (hello.role) {
      case RoleHost: {
        if (!isValidID(hello.id)) return this.welcomeFail(ws, Code.InvalidInput, "invalid host id");
        const pub = await verifyHello(hello.pub_key, hello.sig, this.brokerID, att.nonce, RoleHost, hello.id);
        if (!pub) return this.welcomeFail(ws, Code.TicketInvalid, "host challenge signature failed");
        if (this.att(ws)?.st !== "hello") return; // closed while verifying
        const err = this.admitHost(ws, att.cid, hello.id, hello.pub_key);
        if (err !== null) return this.welcomeFail(ws, Code.HeldByOther, err);
        if (!this.send(ws, msg(TypeWelcome, { ok: true, broker_id: this.brokerID }))) this.drop(ws, 1011, "write failed");
        return;
      }
      case RoleCaller: {
        if (!isValidID(hello.id)) return this.welcomeFail(ws, Code.InvalidInput, "invalid caller principal");
        const pub = await verifyHello(hello.pub_key, hello.sig, this.brokerID, att.nonce, RoleCaller, hello.id);
        if (!pub) return this.welcomeFail(ws, Code.TicketInvalid, "caller challenge signature failed");
        const hasToken = this.requireAuth || hello.token !== "";
        const tokenHash = hasToken && hello.token !== "" ? await sha256Hex(hello.token) : "";
        if (this.att(ws)?.st !== "hello") return;
        // Validate and register with no await in between, so a concurrent
        // logout either sees this caller or revoked the token first (S1-04).
        if (hasToken && !this.validateHash(tokenHash, hello.id, pub)) {
          return this.welcomeFail(ws, Code.TicketInvalid, "broker auth session invalid or revoked");
        }
        ws.serializeAttachment({
          st: "caller",
          cid: att.cid,
          role: RoleCaller,
          principal: hello.id,
          tokenHash,
          hasToken,
        } satisfies Attachment);
        if (!this.send(ws, msg(TypeWelcome, { ok: true, broker_id: this.brokerID }))) this.drop(ws, 1011, "write failed");
        return;
      }
      case RoleDisklessCaller: {
        // Diskless callers present no principal and no stored token (spec §2.1).
        if (hello.id !== "" || hello.token !== "") {
          return this.welcomeFail(ws, Code.InvalidInput, "diskless caller must not present principal or token");
        }
        ws.serializeAttachment({
          st: "caller",
          cid: att.cid,
          role: RoleDisklessCaller,
          principal: "",
          tokenHash: "",
          hasToken: false,
        } satisfies Attachment);
        if (!this.send(ws, msg(TypeWelcome, { ok: true, broker_id: this.brokerID }))) this.drop(ws, 1011, "write failed");
        return;
      }
      default:
        return this.welcomeFail(ws, Code.InvalidInput, "unknown control role");
    }
  }

  /**
   * admitHostConn: a host route belongs to the key that holds it while it is
   * connected and for HOST_OWNER_TTL_SEC after; retained owners are bounded.
   * Returns null on success or the refusal message.
   */
  private admitHost(ws: WebSocket, cid: string, hostID: string, pubB64: string): string | null {
    const now = Date.now();
    // Prune disconnected owners past their TTL.
    this.sql.exec(
      `DELETE FROM host_owners WHERE last_seen_ms <= ? AND host_id NOT IN (SELECT host_id FROM hosts)`,
      now - this.limits.hostOwnerTTLMs,
    );
    const owner = this.sql
      .exec<{ pub_key: string }>(`SELECT pub_key FROM host_owners WHERE host_id = ?`, hostID)
      .toArray()[0];
    if (owner && owner.pub_key !== pubB64) return `host route ${hostID} is owned by another key`;
    if (!owner) {
      const n = this.sql.exec<{ n: number }>(`SELECT COUNT(*) AS n FROM host_owners`).one().n;
      if (n >= this.limits.maxHostOwners) {
        const oldest = this.sql
          .exec<{ host_id: string }>(
            `SELECT host_id FROM host_owners WHERE host_id NOT IN (SELECT host_id FROM hosts)
             ORDER BY last_seen_ms ASC LIMIT 1`,
          )
          .toArray()[0];
        if (!oldest) return "broker host route capacity reached";
        this.sql.exec(`DELETE FROM host_owners WHERE host_id = ?`, oldest.host_id);
      }
    }
    this.sql.exec(
      `INSERT INTO host_owners (host_id, pub_key, last_seen_ms) VALUES (?, ?, ?)
       ON CONFLICT(host_id) DO UPDATE SET pub_key = excluded.pub_key, last_seen_ms = excluded.last_seen_ms`,
      hostID,
      pubB64,
      now,
    );
    // A reconnecting host replaces its previous socket.
    const prev = this.sql.exec<HostRow>(`SELECT * FROM hosts WHERE host_id = ?`, hostID).toArray()[0];
    ws.serializeAttachment({ st: "host", cid, id: hostID, pub: pubB64 } satisfies Attachment);
    this.sql.exec(
      `INSERT INTO hosts (host_id, cid, pub_key, slots, updated_at) VALUES (?, ?, ?, 'null', ?)
       ON CONFLICT(host_id) DO UPDATE SET cid = excluded.cid, pub_key = excluded.pub_key,
         slots = 'null', updated_at = excluded.updated_at`,
      hostID,
      cid,
      pubB64,
      rfc3339(now),
    );
    if (prev) {
      const old = this.socketByCid(prev.cid);
      if (old) this.drop(old, 1000, "replaced by a newer host connection");
    }
    return null;
  }

  /** removeHostConn: only the socket that currently owns the route clears it. */
  private removeHostRow(hostID: string, cid: string, pubB64: string): void {
    const res = this.sql.exec(`DELETE FROM hosts WHERE host_id = ? AND cid = ?`, hostID, cid);
    if (res.rowsWritten > 0) {
      this.sql.exec(`UPDATE host_owners SET last_seen_ms = ? WHERE host_id = ? AND pub_key = ?`, Date.now(), hostID, pubB64);
    }
  }

  private socketByCid(cid: string): WebSocket | null {
    for (const ws of this.ctx.getWebSockets(CONTROL_TAG)) {
      if (this.att(ws)?.cid === cid) return ws;
    }
    return null;
  }

  // ---- host frames ----

  private handleHostFrame(ws: WebSocket, att: Extract<Attachment, { st: "host" }>, text: string): void {
    let m: ControlMessage;
    try {
      m = decodeControlMessage(text);
    } catch {
      // The Go read loop ends the connection on a decode error.
      return this.drop(ws, 1007, "invalid control message");
    }
    switch (m.type) {
      case TypeHostAnnounce: {
        const slots: AnnouncedSlot[] = (m.slots ?? []).map((s) => ({ ...s, host_id: att.id }));
        this.sql.exec(
          `UPDATE hosts SET slots = ?, updated_at = ? WHERE host_id = ? AND cid = ?`,
          slots.length === 0 ? "null" : encodeSlots(slots),
          rfc3339(Date.now()),
          att.id,
          att.cid,
        );
        return;
      }
      case TypeRouteResp: {
        const p = this.pending.get(m.request_id);
        if (!p || p.hostCid !== att.cid) return;
        this.finishRoute(m.request_id, { ...m, request_id: p.requestID });
        return;
      }
      case TypePreemptNotice: {
        const raw = encodeControlMessage(m);
        for (const c of this.ctx.getWebSockets(CONTROL_TAG)) {
          if (this.att(c)?.st === "caller") this.sendRaw(c, raw);
        }
        return;
      }
    }
  }

  // ---- caller frames ----

  private handleCallerFrame(ws: WebSocket, att: Extract<Attachment, { st: "caller" }>, text: string): Hold | void {
    let m: ControlMessage;
    try {
      m = decodeControlMessage(text);
    } catch {
      return this.drop(ws, 1007, "invalid control message");
    }
    // Token lifetime and server-side revocation are enforced on every request
    // over an already-open control socket (S1-04).
    if (att.hasToken && !this.validateHash(att.tokenHash, att.principal, null)) {
      this.send(
        ws,
        msg(m.type === TypeListSlotsReq ? TypeListSlotsResp : TypeRouteResp, {
          request_id: m.request_id,
          ok: false,
          code: Code.TicketInvalid,
          error: "broker auth session expired or revoked",
        }),
      );
      return this.drop(ws, 1008, "broker auth session expired or revoked");
    }
    switch (m.type) {
      case TypeListSlotsReq:
        this.sendRaw(ws, this.listSlotsResp(m.request_id));
        return;
      case TypeRouteReq:
        return this.routeToHost(ws, att, m);
    }
  }

  private listSlotsResp(requestID: string): string {
    const rows = this.hostRows();
    const slotParts = rows.filter((r) => r.slots !== "null").map((r) => r.slots.slice(1, -1));
    const w = new ObjWriter().str("type", TypeListSlotsResp).bool("ok", true);
    if (slotParts.length > 0) w.raw("slots", `[${slotParts.join(",")}]`);
    if (rows.length > 0) w.raw("hosts", `[${this.hostSummariesJSON().join(",")}]`);
    return w.str("request_id", requestID, true).done();
  }

  /** Its Hold resolves once the route is answered, failed, or abandoned. */
  private routeToHost(caller: WebSocket, att: Extract<Attachment, { st: "caller" }>, req: ControlMessage): Hold | void {
    const reply = (m: ControlMessage) => this.send(caller, m);
    const rows = req.target_host !== "" ? this.sql.exec<HostRow>(`SELECT * FROM hosts WHERE host_id = ?`, req.target_host).toArray() : this.hostRows();
    if (req.target_host !== "" && rows.length === 0) {
      reply(routeFail(req.request_id, Code.NotFound, `target host ${req.target_host} is not connected`));
      return;
    }
    if (rows.length === 0) {
      reply(routeFail(req.request_id, Code.SlotOffline, "no device host is connected to broker"));
      return;
    }
    if (rows.length > 1) {
      reply(routeFail(req.request_id, Code.AmbiguousSlot, "multiple hosts connected; specify --host"));
      return;
    }
    const host = rows[0]!;
    const hostWS = this.socketByCid(host.cid);
    // A broker-chosen correlation id keeps caller-chosen request ids from
    // colliding across callers or misrouting responses (S1-07).
    const corr = "bcorr-" + randomHex(8);
    const fwd: ControlMessage = { ...req, request_id: corr, sender_role: att.role, sender_id: att.principal };
    if (!hostWS || !this.send(hostWS, fwd)) {
      reply(routeFail(req.request_id, Code.BrokerUnreachable, "failed to forward request to host"));
      return;
    }
    const held = new Promise<void>((done) => {
      this.pending.set(corr, {
        callerCid: att.cid,
        caller,
        hostCid: host.cid,
        requestID: req.request_id,
        done,
        timer: setTimeout(
          () => this.finishRoute(corr, routeFail(req.request_id, Code.BrokerUnreachable, "timed out waiting for host response")),
          ROUTE_TIMEOUT_MS,
        ),
      });
    });
    return { held };
  }

  private finishRoute(corr: string, resp: ControlMessage): void {
    const p = this.pending.get(corr);
    if (!p) return;
    this.pending.delete(corr);
    clearTimeout(p.timer);
    if (this.att(p.caller)?.st === "caller") this.send(p.caller, resp);
    p.done();
  }
}

function routeFail(requestID: string, code: string, error: string): ControlMessage {
  return msg(TypeRouteResp, { request_id: requestID, ok: false, code, error });
}

function constantTimeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  let d = 0;
  for (let i = 0; i < a.length; i++) d |= a[i]! ^ b[i]!;
  return d === 0;
}

/**
 * json.NewDecoder(io.LimitReader(body, limit)).Decode: reads the body only
 * until its first JSON value is complete (an object or array at its closing
 * bracket; a string, number, or literal once the next byte or the end
 * arrives), never past `limit` bytes, then cancels the rest of the stream.
 * Throws on malformed, truncated, or empty input.
 */
async function decodeFirstValue(request: Request, limit: number): Promise<JNode> {
  const reader = request.body?.getReader();
  const utf8 = new TextDecoder();
  let text = "";
  let n = 0;
  try {
    for (;;) {
      let eof = reader === undefined || n >= limit;
      if (!eof) {
        const { done, value } = await reader!.read();
        if (done) eof = true;
        else {
          const take = Math.min(value.byteLength, limit - n);
          text += utf8.decode(value.subarray(0, take), { stream: true });
          n += take;
          eof = n >= limit;
        }
      }
      if (eof) text += utf8.decode();
      let root: JNode;
      try {
        root = parseJSON(text, true);
      } catch (e) {
        if (e instanceof JSONIncompleteError && !eof) continue;
        throw e;
      }
      if (!eof && root.k !== "obj" && root.k !== "arr" && root.e === text.length) continue;
      return root;
    }
  } finally {
    reader?.cancel().catch(() => {});
  }
}
