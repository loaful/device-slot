import type { Access } from "./copy.js";
import type {
  CandidateFamilyCounts,
  CloseReport,
  DeviceView,
  PathAttribution,
  Rights,
  StateSnapshot,
} from "./types.js";

export const DEFAULT_CALLER_LABEL = "[UNVERIFIED REMOTE CALLER]";

// Keep property names literal so Go contract tests checking allowlisted enum keys
// in the bundled app.js see exact keys (e.g. turn_udp: true, turn_unreachable: true).
export const VALID_PATHS: Record<string, boolean> = {
  relay: true,
  direct_lan: true,
  direct_p2p: true,
  turn_udp: true,
};

export const VALID_FALLBACK_REASONS: Record<string, boolean> = {
  forced_relay: true,
  no_candidates: true,
  stun_unreachable: true,
  turn_unreachable: true,
  ice_timeout: true,
  ice_pair_aborted: true,
  quic_handshake_timeout: true,
  quic_failed: true,
  lane_handshake_failed: true,
  udp_blocked: true,
};

export const VALID_CAND_TYPES: Record<string, boolean> = {
  unknown: true,
  host: true,
  srflx: true,
  prflx: true,
  relay: true,
};

export const VALID_FAMILIES: Record<string, boolean> = {
  unknown: true,
  ipv4: true,
  ipv6: true,
};

export const VALID_LINK_STATES: Record<string, boolean> = {
  live: true,
  reconnecting: true,
  ended: true,
};

export const ERROR_CAUSES: Record<string, boolean> = {
  broker_unreachable: true,
  caller_gone: true,
  offer_expired: true,
  tls_pin_failed: true,
  superseded: true,
  lend_route_occupied: true,
  broker_rate_limited: true,
  local_duplicate: true,
  own_invitation: true,
  resource_locked: true,
  cleanup_pending: true,
  liveness_lost: true,
  path_negotiation_lost: true,
  transport_error: true,
  broker_closed: true,
  disconnected: true,
  failed: true,
};

export function safeEnum(val: unknown, allow: Record<string, boolean>): string {
  return typeof val === "string" && allow[val] === true ? val : "";
}

export function safePosInt(val: unknown): number {
  return typeof val === "number" && Number.isFinite(val) && val > 0 ? Math.floor(val) : 0;
}

export function countFamilyTotal(fc?: CandidateFamilyCounts): number {
  if (!fc || typeof fc !== "object") return 0;
  let sum = 0;
  const fams: Array<keyof CandidateFamilyCounts> = ["ipv4", "ipv6"];
  const types = ["host", "srflx", "prflx", "relay"] as const;
  for (const fam of fams) {
    const bucket = fc[fam];
    if (!bucket || typeof bucket !== "object") continue;
    for (const ty of types) {
      sum += safePosInt(bucket[ty]);
    }
  }
  return sum;
}

/** The path in plain words, with the closed-enum reason it fell back for. */
export function formatPath(
  names: Record<string, string>,
  path?: string,
  fallback?: string,
  attr?: PathAttribution | null,
): string {
  const p = safeEnum(path, VALID_PATHS);
  const reason =
    safeEnum(fallback, VALID_FALLBACK_REASONS) || safeEnum(attr?.fallback_reason, VALID_FALLBACK_REASONS);
  return [p && names[p], reason && `(${reason})`].filter(Boolean).join(" ");
}

export function formatTimingSummary(
  rep?: CloseReport | null,
  ownerAttr?: PathAttribution | null,
): string {
  const parts: string[] = [];
  const neg = safePosInt(rep?.negotiate_ms) || safePosInt(ownerAttr?.negotiate_ms);
  const dir = safePosInt(rep?.direct_attempt_ms) || safePosInt(ownerAttr?.direct_attempt_ms);
  const setup = safePosInt(rep?.setup_ms);
  if (neg > 0) parts.push("negotiate=" + neg + "ms");
  if (dir > 0) parts.push("direct=" + dir + "ms");
  if (setup > 0) parts.push("setup=" + setup + "ms");
  return parts.join(" ");
}

export function formatAttributionSummary(attr?: PathAttribution | null): string {
  if (!attr || typeof attr !== "object") return "";
  const parts: string[] = [];
  const neg = safePosInt(attr.negotiate_ms);
  const dir = safePosInt(attr.direct_attempt_ms);
  if (neg > 0) parts.push("neg=" + neg + "ms");
  if (dir > 0) parts.push("dir=" + dir + "ms");
  const ph = attr.phases;
  if (ph && typeof ph === "object") {
    const phaseMap: Array<[keyof typeof ph, string]> = [
      ["gather_ms", "gather"],
      ["first_remote_wave_ms", "wave"],
      ["ice_selected_ms", "ice"],
      ["quic_ms", "quic"],
      ["lane_auth_ms", "lane"],
      ["ws_setup_ms", "ws"],
      ["commit_ms", "commit"],
    ];
    for (const [key, label] of phaseMap) {
      const v = safePosInt(ph[key]);
      if (v > 0) parts.push(label + "=" + v + "ms");
    }
  }
  const cands = attr.candidates;
  if (cands && typeof cands === "object") {
    const cTot = countFamilyTotal(cands.collected);
    const sTot = countFamilyTotal(cands.sent);
    const aTot = countFamilyTotal(cands.accepted);
    if (cTot > 0 || sTot > 0 || aTot > 0) {
      parts.push("cand=" + cTot + "/" + sTot + "/" + aTot);
    }
  }
  const sp = attr.selected_pair;
  if (sp && typeof sp === "object") {
    const lt = safeEnum(sp.local_type, VALID_CAND_TYPES) || "unknown";
    const rt = safeEnum(sp.remote_type, VALID_CAND_TYPES) || "unknown";
    const fam = safeEnum(sp.family, VALID_FAMILIES) || "unknown";
    parts.push("pair=" + lt + "/" + rt + "/" + fam);
  }
  const fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
  if (fb) parts.push("fb=" + fb);
  return parts.join(" ");
}

export function formatLocalHHMM(unixSec: number): string {
  const d = new Date(unixSec * 1000);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return hh + ":" + mm;
}

export function formatLocalDateTime(isoStr: string): string {
  if (!isoStr) return "";
  const ms = Date.parse(isoStr);
  if (Number.isNaN(ms)) return isoStr;
  const d = new Date(ms);
  const yyyy = String(d.getFullYear());
  const mo = String(d.getMonth() + 1).padStart(2, "0");
  const dd = String(d.getDate()).padStart(2, "0");
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  return yyyy + "-" + mo + "-" + dd + " " + hh + ":" + mm + ":" + ss;
}

export function formatCountdown(sec: number): string {
  const left = Math.max(0, Math.floor(sec));
  const h = Math.floor(left / 3600);
  const m = Math.floor((left % 3600) / 60);
  const ss = String(left % 60).padStart(2, "0");
  return h > 0 ? `${h}:${String(m).padStart(2, "0")}:${ss}` : `${m}:${ss}`;
}

/** adb reports models as `Pixel_9_Pro`. */
export function deviceName(model?: string, serial?: string): string {
  return (model || serial || "").replace(/_/g, " ").trim();
}

export function isVirtual(d: DeviceView): boolean {
  return d.kind === "emulator" || d.kind === "simulator";
}

/** What `rights` open on a device of this platform, with or without its screen. */
export function accessFor(rights: Rights | undefined, ios: boolean, hasScreen: boolean): Access {
  switch (rights) {
    case "debug":
      return { screen: ios && !hasScreen ? "none" : "use", apps: ios ? "ios" : "android", shell: !ios };
    case "interact":
      return { screen: ios && !hasScreen ? "none" : "use", apps: "none", shell: false };
    case "view":
      return { screen: ios && !hasScreen ? "none" : "watch", apps: "none", shell: false };
    default:
      return { screen: "none", apps: "none", shell: false };
  }
}

export function needsScreen(st: StateSnapshot): boolean {
  return Boolean(st.require_screen || st.requested_rights === "view" || st.requested_rights === "interact");
}

/** What the picker says about a device beyond its system and kind. */
export type DeviceStatus =
  | "noScreen"
  | "screenRequired"
  | "boots"
  | "virtualBusy"
  | "busy"
  | "unauthorized"
  | "offline"
  | "unavailable";

export function deviceStatus(d: DeviceView, screenNeeded: boolean): DeviceStatus[] {
  if (d.busy) return [d.busy_reason === "virtual_device_exclusive" ? "virtualBusy" : "busy"];
  if (d.state === "offline") return ["offline"];
  if (lacksScreen(d) && screenNeeded) return ["screenRequired"];
  if (!d.ready) return [d.state === "unauthorized" ? "unauthorized" : "unavailable"];
  const out: DeviceStatus[] = [];
  if (lacksScreen(d)) out.push("noScreen");
  if (d.state === "shutdown" && d.requires_boot) out.push("boots");
  return out;
}

export function lacksScreen(d: DeviceView): boolean {
  return Boolean(d.platform === "ios" && d.wda_eligibility && d.wda_eligibility !== "eligible");
}

export type DeviceGroupKey =
  | "android-physical"
  | "android-emulator"
  | "ios-physical"
  | "ios-simulator";

const GROUP_RANK: Record<DeviceGroupKey, number> = {
  "android-physical": 0,
  "android-emulator": 1,
  "ios-physical": 2,
  "ios-simulator": 3,
};

export function deviceGroupKey(d: DeviceView): DeviceGroupKey {
  const plat = d.platform === "ios" ? "ios" : "android";
  if (plat === "ios") {
    return d.kind === "simulator" ? "ios-simulator" : "ios-physical";
  }
  return d.kind === "emulator" ? "android-emulator" : "android-physical";
}

/**
 * Stable-sorts devices into platform/kind groups (Android physical, Android
 * emulator, iOS physical, iOS simulator) while preserving discovery order
 * within each group (e.g. booted simulators first).
 */
export function groupOrderDevices(devices: DeviceView[]): DeviceView[] {
  return devices
    .map((d, idx) => ({ d, idx, rank: GROUP_RANK[deviceGroupKey(d)] }))
    .sort((a, b) => (a.rank !== b.rank ? a.rank - b.rank : a.idx - b.idx))
    .map((x) => x.d);
}

export function hasRestrictiveFilter(st: StateSnapshot): boolean {
  return Boolean(
    (st.platform_filter && st.platform_filter !== "all") ||
      (st.kind_filter && st.kind_filter !== "any") ||
      st.require_screen,
  );
}

