import type { LendCopy } from "./copy.js";
import type {
  ActiveView,
  CandidateFamilyCounts,
  CloseReport,
  DeviceView,
  LinkStatus,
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

export function formatPathSummary(
  pathVal?: string,
  fallbackVal?: string,
  attr?: PathAttribution | null,
): string {
  const p = safeEnum(pathVal, VALID_PATHS);
  let fb = safeEnum(fallbackVal, VALID_FALLBACK_REASONS);
  if (!fb && attr && typeof attr === "object") {
    fb = safeEnum(attr.fallback_reason, VALID_FALLBACK_REASONS);
  }
  let pairPart = "";
  if (attr && attr.selected_pair && typeof attr.selected_pair === "object") {
    const lt = safeEnum(attr.selected_pair.local_type, VALID_CAND_TYPES) || "unknown";
    const rt = safeEnum(attr.selected_pair.remote_type, VALID_CAND_TYPES) || "unknown";
    const fam = safeEnum(attr.selected_pair.family, VALID_FAMILIES) || "unknown";
    if (lt !== "unknown" || rt !== "unknown" || fam !== "unknown") {
      pairPart = lt + "/" + rt + " (" + fam + ")";
    }
  }
  if (!p && !fb && !pairPart) return "";
  let out = p || "unknown";
  if (fb) {
    out += " (" + fb + ")";
  } else if (pairPart) {
    out += " (" + pairPart + ")";
  }
  return out;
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

export function formatLinkSummary(c: LendCopy, link?: LinkStatus | null): string {
  if (!link || typeof link !== "object") return "";
  const state = safeEnum(link.state, VALID_LINK_STATES);
  if (!state) return "";
  const parts: string[] = [
    state === "live" ? c.linkLive : state === "reconnecting" ? c.linkReconnecting : c.linkEnded,
  ];
  const p = safeEnum(link.path, VALID_PATHS);
  if (p) parts.push(p);
  const epoch = safePosInt(link.epoch);
  if (epoch) parts.push(c.linkEpoch(epoch));
  const rtt = safePosInt(link.rtt_ms);
  if (rtt) parts.push(rtt + " ms");
  const rc = typeof link.reconnects === "number" && link.reconnects >= 0 ? Math.floor(link.reconnects) : 0;
  const sw = typeof link.switches === "number" && link.switches >= 0 ? Math.floor(link.switches) : 0;
  parts.push(c.linkReconnects(rc));
  parts.push(c.linkSwitches(sw));
  return parts.join(" · ");
}

export function formatLocalHHMM(unixSec: number): string {
  const d = new Date(unixSec * 1000);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return hh + ":" + mm;
}

export function formatLocalHHMMSS(unixSec: number): string {
  const d = new Date(unixSec * 1000);
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  const ss = String(d.getSeconds()).padStart(2, "0");
  return hh + ":" + mm + ":" + ss;
}

export function formatLocalDateTime(isoStr: string, localSuffix: string): string {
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
  return yyyy + "-" + mo + "-" + dd + " " + hh + ":" + mm + ":" + ss + localSuffix;
}

export function formatDuration(sec: number): string {
  const clamped = sec < 0 ? 0 : sec;
  const h = Math.floor(clamped / 3600);
  const m = Math.floor((clamped % 3600) / 60);
  const s = Math.floor(clamped % 60);
  if (h > 0) {
    return h + "h " + String(m).padStart(2, "0") + "m " + String(s).padStart(2, "0") + "s";
  }
  return String(m).padStart(2, "0") + ":" + String(s).padStart(2, "0");
}

export function isIOSContext(
  st?: StateSnapshot | null,
  dev?: DeviceView | ActiveView | null,
): boolean {
  if (dev && dev.platform) return dev.platform === "ios";
  if (st && st.active && st.active.platform) return st.active.platform === "ios";
  if (st && st.platform_filter === "ios") return true;
  return false;
}

export function formatRightsFull(
  c: LendCopy,
  r: Rights | undefined,
  st?: StateSnapshot | null,
  dev?: DeviceView | null,
): string {
  if (r === "debug") {
    if (isIOSContext(st, dev)) {
      return dev && dev.wda_eligibility === "eligible" ? c.rightsDebugIOSScreen : c.rightsDebugIOS;
    }
    return c.rightsDebug;
  }
  if (r === "interact") return c.rightsInteract;
  if (r === "view") return c.rightsView;
  if (r === "info") return c.rightsInfo;
  return r || "";
}

export function formatRightsShort(
  c: LendCopy,
  r: Rights | undefined,
  st?: StateSnapshot | null,
  dev?: DeviceView | ActiveView | null,
): string {
  if (r === "debug") {
    if (isIOSContext(st, dev)) {
      const hasScreen = dev && "wda_eligibility" in dev
        ? dev.wda_eligibility === "eligible"
        : Boolean(dev && "wda_status" in dev && dev.wda_status === "ready");
      return hasScreen ? c.rightsDebugShortIOSScreen : c.rightsDebugShortIOS;
    }
    return c.rightsDebugShort;
  }
  if (r === "interact") return c.rightsInteractShort;
  if (r === "view") return c.rightsViewShort;
  if (r === "info") return c.rightsInfoShort;
  return r || "";
}

export function formatConsent(
  c: LendCopy,
  r: Rights | undefined,
  hhmm: string,
  st?: StateSnapshot | null,
  dev?: DeviceView | null,
): string {
  if (r === "debug") {
    if (isIOSContext(st, dev)) {
      return dev && dev.wda_eligibility === "eligible"
        ? c.consentDebugIOSScreen(hhmm)
        : c.consentDebugIOSCLI(hhmm);
    }
    return c.consentDebug(hhmm);
  }
  if (r === "interact") return c.consentInteract(hhmm);
  if (r === "view") return c.consentView(hhmm);
  return c.consentInfo(hhmm);
}

export function formatVirtualDebugNotice(
  c: LendCopy,
  dev: DeviceView | null,
  rights?: Rights,
): string {
  if (!dev || rights !== "debug") return "";
  if (dev.kind === "simulator") return c.virtualDebugNoticeSimulator;
  if (dev.kind === "emulator") return c.virtualDebugNoticeEmulator;
  return "";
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

export function deviceGroupLabel(c: LendCopy, key: DeviceGroupKey): string {
  switch (key) {
    case "android-physical":
      return c.groupAndroidPhysical;
    case "android-emulator":
      return c.groupAndroidEmulator;
    case "ios-physical":
      return c.groupIOSPhysical;
    case "ios-simulator":
      return c.groupIOSSimulator;
  }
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

export function formatFilterChip(c: LendCopy, st: StateSnapshot): string {
  const parts: string[] = [];
  if (st.platform_filter === "android") parts.push(c.filterAndroid);
  else if (st.platform_filter === "ios") parts.push(c.filterIOS);
  if (st.kind_filter === "physical") parts.push(c.filterPhysical);
  else if (st.kind_filter === "simulator") parts.push(c.filterSimulator);
  if (st.require_screen) parts.push(c.filterScreenRequired);
  return parts.length > 0 ? parts.join(" · ") : c.filterAllDevices;
}

export function hasRestrictiveFilter(st: StateSnapshot): boolean {
  return Boolean(
    (st.platform_filter && st.platform_filter !== "all") ||
      (st.kind_filter && st.kind_filter !== "any") ||
      st.require_screen,
  );
}

export function activeCapabilityChips(
  c: LendCopy,
  rights: Rights,
  act: ActiveView,
  st: StateSnapshot,
): string[] {
  const isIOS = isIOSContext(st, act);
  if (isIOS) {
    const wdaReady = act.wda_status === "ready";
    if (rights === "debug") {
      return wdaReady ? [c.capIOSCLI, c.capLiveScreen, c.capTouch] : [c.capIOSCLI];
    }
    if (rights === "interact") {
      return wdaReady ? [c.capLiveScreen, c.capTouch] : [];
    }
    if (rights === "view") {
      return wdaReady ? [c.capLiveScreen, c.capViewOnly] : [];
    }
    return [c.capInfoOnly];
  }
  if (rights === "debug") return [c.capADB, c.capLiveScreen, c.capTouch];
  if (rights === "interact") return [c.capLiveScreen, c.capTouch];
  if (rights === "view") return [c.capLiveScreen, c.capViewOnly];
  return [c.capInfoOnly];
}
