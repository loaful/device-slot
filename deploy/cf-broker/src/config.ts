// Worker bindings and limits. Defaults mirror internal/broker/server.go and
// internal/broker/auth.go; every limit can be overridden with a [vars] entry.

import type { ControlBroker } from "./control";
import type { DataChannel } from "./data";

export interface Env {
  CONTROL: DurableObjectNamespace<ControlBroker>;
  DATA: DurableObjectNamespace<DataChannel>;
  /** HTTP path prefix the broker mounts under (Go default "/slot"). */
  PATH_PREFIX?: string;
  /** Fixed broker id; when unset a random id is minted once and kept in SQLite. */
  BROKER_ID?: string;
  /** "false" admits named callers without a broker auth session (Go `broker serve` defaults to true). */
  REQUIRE_CALLER_AUTH?: string;
  MAX_CONTROL_CONNS?: string;
  MAX_AUTH_SESSIONS?: string;
  MAX_HOST_OWNERS?: string;
  HOST_OWNER_TTL_SEC?: string;
  MAX_ACTIVE_CHANNELS?: string;
  MAX_PENDING_RENDEZVOUS?: string;
  RENDEZVOUS_TIMEOUT_SEC?: string;
  DATA_MAX_LIFETIME_SEC?: string;
  DATA_IDLE_TIMEOUT_SEC?: string;
  DATA_MAX_BYTES?: string;
  DATA_MAX_FRAMES?: string;
  LEND_MAX_WAIT_SEC?: string;
  LEND_MAX_PENDING?: string;
  LEND_MAX_ACTIVE?: string;
  LEND_MAX_BYTES?: string;
  LEND_MAX_FRAMES?: string;
  LEND_RATE_PER_MIN?: string;
}

export interface Limits {
  maxControlConns: number;
  maxAuthSessions: number;
  maxHostOwners: number;
  hostOwnerTTLMs: number;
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
  lendMaxBytes: number;
  lendMaxFrames: number;
}

/** The one ControlBroker instance holding auth sessions, host routes, and channel accounting. */
export const CONTROL_OBJECT_NAME = "control";

export const MAX_CONTROL_MESSAGE_BYTES = 512 * 1024;
export const HELLO_TIMEOUT_MS = 10_000;
export const ROUTE_TIMEOUT_MS = 30_000;
export const DEFAULT_AUTH_TTL_SEC = 24 * 3600;
export const MAX_AUTH_TTL_SEC = 7 * 24 * 3600;
export const LOGIN_MAX_SKEW_SEC = 300;
export const HTTP_BODY_LIMIT = 16 * 1024;
export const MAX_DATA_MESSAGE_BYTES = 512 * 1024;
export const MAX_LEND_WAIT_SEC = 600;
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
    maxControlConns: positiveInt(env.MAX_CONTROL_CONNS, 512),
    maxAuthSessions: positiveInt(env.MAX_AUTH_SESSIONS, 4096),
    maxHostOwners: positiveInt(env.MAX_HOST_OWNERS, 1024),
    hostOwnerTTLMs: positiveInt(env.HOST_OWNER_TTL_SEC, 3600) * 1000,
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
 * Defaults: a channel lives at most 4 h (the longest lease TTL), closes after
 * 1 h without a frame, and carries at most 1 GiB or 200,000 frames. A 150 MB
 * APK install is about 2,300 tunnel frames of 64 KiB; 200,000 incoming frames
 * bill as 10,000 Durable Object requests (the Free plan allows 100,000 a day).
 * Lend bootstrap channels are bounded more tightly (default 256 KiB / 256 frames
 * and <= 10 min wait).
 */
export function dataLimitsFrom(env: Env): DataLimits {
  const maxBytes = nonNegativeInt(env.DATA_MAX_BYTES, 1024 * 1024 * 1024);
  const maxFrames = nonNegativeInt(env.DATA_MAX_FRAMES, 200_000);
  let lendMaxBytes = nonNegativeInt(env.LEND_MAX_BYTES, DEFAULT_LEND_MAX_BYTES);
  if (maxBytes > 0 && (lendMaxBytes === 0 || lendMaxBytes > maxBytes)) lendMaxBytes = maxBytes;
  let lendMaxFrames = nonNegativeInt(env.LEND_MAX_FRAMES, DEFAULT_LEND_MAX_FRAMES);
  if (maxFrames > 0 && (lendMaxFrames === 0 || lendMaxFrames > maxFrames)) lendMaxFrames = maxFrames;
  return {
    rendezvousMs: positiveInt(env.RENDEZVOUS_TIMEOUT_SEC, 15) * 1000,
    maxLifetimeMs: nonNegativeInt(env.DATA_MAX_LIFETIME_SEC, 4 * 3600) * 1000,
    idleTimeoutMs: nonNegativeInt(env.DATA_IDLE_TIMEOUT_SEC, 3600) * 1000,
    maxBytes,
    maxFrames,
    lendMaxWaitMs: lendMaxWaitMsFrom(env),
    lendMaxBytes,
    lendMaxFrames,
  };
}

export function requireCallerAuth(env: Env): boolean {
  return (env.REQUIRE_CALLER_AUTH ?? "").trim().toLowerCase() !== "false";
}

/** Normalize like broker.NewServer: default "/slot", leading "/", no trailing "/". */
export function normalizePrefix(raw: string | undefined): string {
  let p = (raw ?? "").trim();
  if (p === "") p = "/slot";
  if (!p.startsWith("/")) p = "/" + p;
  return p.replace(/\/+$/, "");
}
