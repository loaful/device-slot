// Worker bindings and limits. Defaults mirror internal/broker/server.go;
// every limit can be overridden with a [vars] entry.

import type { DataChannel } from "./data";
import type { ChannelLedger } from "./ledger";
import type { LeaseRoom } from "./room";

export interface Env {
  LEDGER: DurableObjectNamespace<ChannelLedger>;
  DATA: DurableObjectNamespace<DataChannel>;
  ROOM: DurableObjectNamespace<LeaseRoom>;
  /** HTTP path prefix the broker mounts under (Go default "/slot"). */
  PATH_PREFIX?: string;
  /** Fixed broker id; when unset a random id is minted once and kept in SQLite. */
  BROKER_ID?: string;
  MAX_ACTIVE_CHANNELS?: string;
  LEND_MAX_WAIT_SEC?: string;
  LEND_PAIRED_GRACE_SEC?: string;
  LEND_MAX_PENDING?: string;
  LEND_MAX_ACTIVE?: string;
  LEND_MAX_BYTES?: string;
  LEND_MAX_FRAMES?: string;
  LEND_RATE_PER_MIN?: string;
  ROOM_MAX_LIFETIME_SEC?: string;
  ROOM_MAX_UNPAIRED_SEC?: string;
  ROOM_MAX_MESSAGES?: string;
  ROOM_MAX_BYTES?: string;
}

/** Broker-wide caps the ledger enforces. */
export interface Limits {
  /** Occupied rooms. */
  maxActiveChannels: number;
  lendMaxPending: number;
  lendMaxActive: number;
  lendRatePerMin: number;
}

/** What one `/v1/lend` channel may use. */
export interface LendLimits {
  maxWaitMs: number;
  pairedGraceMs: number;
  /** Both directions together; 0 disables the cap. */
  maxBytes: number;
  maxFrames: number;
}

/** What one stay of a lease room may use, all lanes and both directions; always on. */
export interface RoomLimits {
  maxLifetimeMs: number;
  /** Of a stay that only one role ever joined. */
  maxUnpairedMs: number;
  maxMessages: number;
  maxBytes: number;
}

/** The singleton ChannelLedger instance holding broker id and channel accounting. */
export const LEDGER_OBJECT_NAME = "ledger";

export const MAX_MESSAGE_BYTES = 512 * 1024;
export const MAX_LEND_WAIT_SEC = 600;
export const DEFAULT_LEND_PAIRED_GRACE_SEC = 35;
export const MAX_LEND_PAIRED_GRACE_SEC = 300;
export const DEFAULT_LEND_MAX_PENDING = 512;
export const DEFAULT_LEND_MAX_ACTIVE = 256;
export const DEFAULT_LEND_MAX_BYTES = 256 * 1024;
export const DEFAULT_LEND_MAX_FRAMES = 256;
export const DEFAULT_LEND_RATE_PER_MIN = 120;

function positiveInt(raw: string | undefined, dflt: number): number {
  if (raw === undefined || raw.trim() === "") return dflt;
  const n = Number(raw.trim());
  return Number.isSafeInteger(n) && n > 0 ? n : dflt;
}

function nonNegativeInt(raw: string | undefined, dflt: number): number {
  if (raw === undefined || raw.trim() === "") return dflt;
  const n = Number(raw.trim());
  return Number.isSafeInteger(n) && n >= 0 ? n : dflt;
}

export function limitsFrom(env: Env): Limits {
  return {
    maxActiveChannels: positiveInt(env.MAX_ACTIVE_CHANNELS, 512),
    lendMaxPending: positiveInt(env.LEND_MAX_PENDING, DEFAULT_LEND_MAX_PENDING),
    lendMaxActive: positiveInt(env.LEND_MAX_ACTIVE, DEFAULT_LEND_MAX_ACTIVE),
    lendRatePerMin: nonNegativeInt(env.LEND_RATE_PER_MIN, DEFAULT_LEND_RATE_PER_MIN),
  };
}

/** Hard-capped at 10 minutes (spec §3, §4). */
export function lendMaxWaitMsFrom(env: Env): number {
  const sec = Math.min(positiveInt(env.LEND_MAX_WAIT_SEC, MAX_LEND_WAIT_SEC), MAX_LEND_WAIT_SEC);
  return sec * 1000;
}

/**
 * Post-expiry grace for an already-paired `/v1/lend` signaling channel
 * (spec §3): default 35 s, positive and hard-capped at MAX_LEND_PAIRED_GRACE_SEC
 * so misconfiguration cannot pin active lend quota indefinitely.
 */
export function lendPairedGraceMsFrom(env: Env): number {
  const sec = Math.min(positiveInt(env.LEND_PAIRED_GRACE_SEC, DEFAULT_LEND_PAIRED_GRACE_SEC), MAX_LEND_PAIRED_GRACE_SEC);
  return sec * 1000;
}

/**
 * A bootstrap needs a few dozen frames, so the byte and frame caps are tight;
 * the wait and the grace bound a channel's life to 15 minutes.
 */
export function lendLimitsFrom(env: Env): LendLimits {
  return {
    maxWaitMs: lendMaxWaitMsFrom(env),
    pairedGraceMs: lendPairedGraceMsFrom(env),
    maxBytes: positiveInt(env.LEND_MAX_BYTES, DEFAULT_LEND_MAX_BYTES),
    maxFrames: positiveInt(env.LEND_MAX_FRAMES, DEFAULT_LEND_MAX_FRAMES),
  };
}

/**
 * Defaults mirror internal/broker/room.go. A two-hour relay lease with picture
 * and input is about 504,000 messages (70 a second).
 */
export function roomLimitsFrom(env: Env): RoomLimits {
  return {
    maxLifetimeMs: positiveInt(env.ROOM_MAX_LIFETIME_SEC, 4 * 3600) * 1000,
    maxUnpairedMs: positiveInt(env.ROOM_MAX_UNPAIRED_SEC, 60) * 1000,
    maxMessages: positiveInt(env.ROOM_MAX_MESSAGES, 1_500_000),
    maxBytes: positiveInt(env.ROOM_MAX_BYTES, 4 * 1024 * 1024 * 1024),
  };
}

/** Normalize like broker.NewServer: default "/slot", leading "/", no trailing "/". */
export function normalizePrefix(raw: string | undefined): string {
  let p = (raw ?? "").trim();
  if (p === "") p = "/slot";
  if (!p.startsWith("/")) p = "/" + p;
  return p.replace(/\/+$/, "");
}
