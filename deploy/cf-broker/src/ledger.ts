// ChannelLedger: singleton SQLite-backed Durable Object that serves the
// broker's status endpoints (/healthz, /v1/status) and enforces broker-wide
// quotas across the DataChannel objects of /v1/lend (pending, active, rate)
// and the LeaseRoom objects of /v1/room (occupied rooms). The two never share
// a quota: a row's key names its space, `/lend/` or `/room/`.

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
    // One row per lend rendezvous or occupied room. Rows expire on their own,
    // so an object that dies without releasing cannot leak capacity.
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
      .num("active_channels", this.count("/room/", 1))
      .num("active_lend_channels", this.count("/lend/", 1))
      .done();
  }

  private count(space: "/room/" | "/lend/", active: 0 | 1, exceptKey = ""): number {
    return this.sql
      .exec<{ n: number }>(
        `SELECT COUNT(*) AS n FROM channels WHERE key LIKE ? AND active = ? AND expires_ms > ? AND key != ?`,
        `${space}%`,
        active,
        Date.now(),
        exceptKey,
      )
      .one().n;
  }

  // ---- channel accounting (RPC from the Worker, DataChannel, and LeaseRoom) ----

  /**
   * Pre-upgrade admission for `/v1/lend`: enforces the per-minute rate cap and
   * the active/pending quotas.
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
    if (this.count("/lend/", 1) >= this.limits.lendMaxActive) {
      return { ok: false, error: "broker active lend channel limit reached" };
    }
    if (role === "caller" && this.count("/lend/", 0) >= this.limits.lendMaxPending) {
      return { ok: false, error: "broker pending lend rendezvous limit reached" };
    }
    return { ok: true };
  }

  // Every row names the pairing attempt or stay (`gen`, strictly increasing
  // per key) that holds it, so a late call from an ended one is a no-op.

  /** A `/v1/lend` waiter takes a pending slot (LEND_MAX_PENDING). */
  reserveChannel(key: string, gen: number, expiresMs: number): boolean {
    this.sql.exec(`DELETE FROM channels WHERE expires_ms <= ?`, Date.now());
    const held = this.sql.exec<{ gen: number }>(`SELECT gen FROM channels WHERE key = ?`, key).toArray()[0];
    if (held && held.gen >= gen) return false;
    if (this.count("/lend/", 0, key) >= this.limits.lendMaxPending) return false;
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

  /** Both peers are present: attempt `gen`'s pending slot becomes an active one (LEND_MAX_ACTIVE). */
  activateChannel(key: string, gen: number, expiresMs: number): boolean {
    const held = this.sql
      .exec(`SELECT 1 FROM channels WHERE key = ? AND gen = ? AND active = 0 AND expires_ms > ?`, key, gen, Date.now())
      .toArray().length;
    if (held === 0) return false;
    if (this.count("/lend/", 1, key) >= this.limits.lendMaxActive) {
      this.releaseChannel(key, gen);
      return false;
    }
    this.sql.exec(`UPDATE channels SET active = 1, expires_ms = ? WHERE key = ? AND gen = ?`, expiresMs, key, gen);
    return true;
  }

  /**
   * Counts an occupied lease room as one active channel, and returns the
   * generation of this stay, or null at MAX_ACTIVE_CHANNELS. The room deletes
   * its own storage whenever it empties, so the ledger numbers the stays: a
   * late release of an ended stay never names the next one.
   */
  openRoom(key: string, expiresMs: number): number | null {
    this.sql.exec(`DELETE FROM channels WHERE expires_ms <= ?`, Date.now());
    if (this.count("/room/", 1, key) >= this.limits.maxActiveChannels) return null;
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
