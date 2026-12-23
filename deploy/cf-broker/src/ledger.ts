// ChannelLedger: singleton SQLite-backed Durable Object that serves the
// broker's status endpoints (/healthz, /v1/status) and enforces broker-wide
// pending, active, and rate quotas across DataChannel objects for /v1/data
// and /v1/lend and LeaseRoom objects for /v1/room.

import { DurableObject } from "cloudflare:workers";
import { Env, Limits, limitsFrom, normalizePrefix } from "./config";
import { jsonResponse, ObjWriter, randomHex, RawJSON, textError } from "./http";

export class ChannelLedger extends DurableObject<Env> {
  private readonly sql: SqlStorage;
  private readonly limits: Limits;
  private readonly prefix: string;
  private readonly brokerID: string;

  constructor(ctx: DurableObjectState, env: Env) {
    super(ctx, env);
    this.sql = ctx.storage.sql;
    this.limits = limitsFrom(env);
    this.prefix = normalizePrefix(env.PATH_PREFIX);
    this.sql.exec(`CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL)`);
    // Data-channel and lend-channel accounting across per-channel DataChannel
    // objects. Rows expire on their own so a channel object that dies without
    // releasing cannot leak capacity.
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS channels (
         key TEXT PRIMARY KEY, gen INTEGER NOT NULL, active INTEGER NOT NULL, expires_ms INTEGER NOT NULL)`,
    );
    this.sql.exec(
      `CREATE TABLE IF NOT EXISTS lend_rate (
         id INTEGER PRIMARY KEY CHECK (id = 1), window_start_ms INTEGER NOT NULL, count INTEGER NOT NULL)`,
    );
    this.brokerID = this.loadBrokerID(env.BROKER_ID);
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

  override async fetch(request: Request): Promise<Response> {
    const route = new URL(request.url).pathname;
    switch (route) {
      case "/healthz":
        return this.handleHealthz(request);
      case "/v1/status":
        return this.handleStatus(request);
      default:
        return textError(404, "404 page not found");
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
    return new ObjWriter()
      .str("broker_id", this.brokerID)
      .str("path_prefix", this.prefix)
      .num("active_channels", this.activeChannels())
      .num("active_lend_channels", this.activeLendChannels())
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

  private activeLendChannels(): number {
    return this.channelCount(1, "lend");
  }

  // ---- channel accounting (RPC from the Worker and DataChannel) ----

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

  /**
   * Counts an occupied lease room as one active `/v1/data` channel, and
   * returns the generation of this stay, or null at MAX_ACTIVE_CHANNELS. The
   * room deletes its own storage whenever it empties, so the ledger numbers
   * the stays: a late release of an ended stay never names the next one.
   */
  openRoom(key: string, expiresMs: number): number | null {
    this.sql.exec(`DELETE FROM channels WHERE expires_ms <= ?`, Date.now());
    if (this.channelCount(1, "data", key) >= this.limits.maxActiveChannels) return null;
    const { gen } = this.sql
      .exec<{ gen: number }>(
        `INSERT INTO meta (k, v) VALUES ('room_gen', '1')
         ON CONFLICT(k) DO UPDATE SET v = CAST(CAST(v AS INTEGER) + 1 AS TEXT)
         RETURNING CAST(v AS INTEGER) AS gen`,
      )
      .one();
    this.sql.exec(
      `INSERT INTO channels (key, gen, active, expires_ms) VALUES (?, ?, 1, ?)
       ON CONFLICT(key) DO UPDATE SET gen = excluded.gen, active = 1, expires_ms = excluded.expires_ms`,
      key,
      gen,
      expiresMs,
    );
    return gen;
  }

  releaseChannel(key: string, gen: number): void {
    this.sql.exec(`DELETE FROM channels WHERE key = ? AND gen = ?`, key, gen);
  }
}
