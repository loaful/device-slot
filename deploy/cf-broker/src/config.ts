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
  MAX_PENDING_RENDEZVOUS?: string;
  RENDEZVOUS_TIMEOUT_SEC?: string;
  DATA_MAX_LIFETIME_SEC?: string;
  DATA_IDLE_TIMEOUT_SEC?: string;
  DATA_MAX_BYTES?: string;
  DATA_MAX_FRAMES?: string;
  LEND_MAX_WAIT_SEC?: string;
  LEND_PAIRED_GRACE_SEC?: string;
  LEND_MAX_PENDING?: string;
  LEND_MAX_ACTIVE?: string;
  LEND_MAX_BYTES?: string;
  LEND_MAX_FRAMES?: string;
  LEND_RATE_PER_MIN?: string;
  ROOM_MAX_LIFETIME_SEC?: string;
  ROOM_MAX_MESSAGES?: string;
  ROOM_MAX_BYTES?: string;
}

export interface Limits {
  maxActiveChannels: number;
  maxPendingRendezvous: number;
  lendMaxPending: number;
  lendMaxActive: number;
  lendRatePerMin: number;
}

/** Per-channel data-plane guardrails; 0 disables one. */
export interface DataLimits {
  rendezvousMs: number;
  maxLifetimeMs: number;
  idleTimeoutMs: number;
  maxBytes: number;
  maxFrames: number;
  lendMaxWaitMs: number;
  lendPairedGraceMs: number;
  lendMaxBytes: number;
  lendMaxFrames: number;
}

/** What one stay of a lease room may use, all lanes and both directions; always on. */
export interface RoomLimits {
  maxLifetimeMs: number;
  maxMessages: number;
  maxBytes: number;
}

/** The singleton ChannelLedger instance holding broker id and channel accounting. */
export const LEDGER_OBJECT_NAME = "ledger";

export const MAX_DATA_MESSAGE_BYTES = 512 * 1024;
export const DEFAULT_RENDEZVOUS_TIMEOUT_SEC = 20;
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
    maxPendingRendezvous: positiveInt(env.MAX_PENDING_RENDEZVOUS, 1024),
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
 * Defaults: a channel lives at most 4 h (the longest lease TTL), closes after
 * 1 h without a frame, and carries at most 1 GiB or 200,000 frames. A 150 MB
 * APK install is about 2,300 tunnel frames of 64 KiB; 200,000 incoming frames
 * bill as 10,000 Durable Object requests (the Free plan allows 100,000 a day).
 * Lend bootstrap channels are bounded more tightly (default 256 KiB / 256 frames,
 * <= 10 min unpaired wait, and 35 s post-expiry grace once paired).
 */
export function dataLimitsFrom(env: Env): DataLimits {
  const maxBytes = nonNegativeInt(env.DATA_MAX_BYTES, 1024 * 1024 * 1024);
  const maxFrames = nonNegativeInt(env.DATA_MAX_FRAMES, 200_000);
  let lendMaxBytes = nonNegativeInt(env.LEND_MAX_BYTES, DEFAULT_LEND_MAX_BYTES);
  if (maxBytes > 0 && (lendMaxBytes === 0 || lendMaxBytes > maxBytes)) lendMaxBytes = maxBytes;
  let lendMaxFrames = nonNegativeInt(env.LEND_MAX_FRAMES, DEFAULT_LEND_MAX_FRAMES);
  if (maxFrames > 0 && (lendMaxFrames === 0 || lendMaxFrames > maxFrames)) lendMaxFrames = maxFrames;
  return {
    rendezvousMs: positiveInt(env.RENDEZVOUS_TIMEOUT_SEC, DEFAULT_RENDEZVOUS_TIMEOUT_SEC) * 1000,
    maxLifetimeMs: nonNegativeInt(env.DATA_MAX_LIFETIME_SEC, 4 * 3600) * 1000,
    idleTimeoutMs: nonNegativeInt(env.DATA_IDLE_TIMEOUT_SEC, 3600) * 1000,
    maxBytes,
    maxFrames,
    lendMaxWaitMs: lendMaxWaitMsFrom(env),
    lendPairedGraceMs: lendPairedGraceMsFrom(env),
    lendMaxBytes,
    lendMaxFrames,
  };
}

/**
 * Defaults mirror internal/broker/room.go. A two-hour relay lease with picture
 * and input is about 504,000 messages (70 a second).
 */
export function roomLimitsFrom(env: Env): RoomLimits {
  return {
    maxLifetimeMs: positiveInt(env.ROOM_MAX_LIFETIME_SEC, 4 * 3600) * 1000,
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
