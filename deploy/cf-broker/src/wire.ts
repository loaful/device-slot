// Wire types mirrored from internal/relayproto/protocol.go and the error codes
// of internal/envelope. Field order and `omitempty` follow the Go structs so a
// message re-encoded here is byte-identical to the Go broker's re-encoding.

import { compactRaw, dBool, Dec, dSlice, dString, dStruct, dUint64, ObjWriter, parseJSON } from "./gojson";

export const TypeChallenge = "challenge";
export const TypeHello = "hello";
export const TypeWelcome = "welcome";
export const TypeHostAnnounce = "host_announce";
export const TypeListSlotsReq = "list_slots";
export const TypeListSlotsResp = "list_slots_resp";
export const TypeRouteReq = "route_req";
export const TypeRouteResp = "route_resp";
export const TypePreemptNotice = "preempt_notice";

export const RoleHost = "host";
export const RoleCaller = "caller";
export const RoleDisklessCaller = "diskless_caller";

/** Error codes from internal/envelope used on the broker wire. */
export const Code = {
  Internal: "internal",
  BrokerUnreachable: "broker_unreachable",
  UsageError: "usage_error",
  InvalidInput: "invalid_input",
  AmbiguousSlot: "ambiguous_slot",
  TicketInvalid: "ticket_invalid",
  NotFound: "not_found",
  SlotOffline: "slot_offline",
  HeldByOther: "held_by_other",
  ResourceLocked: "resource_locked",
} as const;

export interface AnnouncedSlot {
  host_id: string;
  id: string;
  serial: string;
  platform: string;
  kind: string;
  role: string;
  label: string;
  state: string;
  absent: string;
  fence: bigint;
  capabilities: string[] | null;
}

export interface HostSummary {
  host_id: string;
  host_pub: string;
  slots: AnnouncedSlot[] | null;
  updated_at: string;
}

export interface ControlMessage {
  type: string;
  broker_id: string;
  nonce: string;
  ok: boolean;
  code: string;
  error: string;
  role: string;
  id: string;
  pub_key: string;
  sig: string;
  token: string;
  host_id: string;
  slots: AnnouncedSlot[] | null;
  hosts: HostSummary[] | null;
  request_id: string;
  target_host: string;
  kind: string;
  sender_role: string;
  sender_id: string;
  /** Compacted raw JSON text of a json.RawMessage, or "" when absent. */
  payload: string;
  lease_id: string;
  fence: bigint;
  reason: string;
}

export function emptyMessage(type: string): ControlMessage {
  return {
    type,
    broker_id: "",
    nonce: "",
    ok: false,
    code: "",
    error: "",
    role: "",
    id: "",
    pub_key: "",
    sig: "",
    token: "",
    host_id: "",
    slots: null,
    hosts: null,
    request_id: "",
    target_host: "",
    kind: "",
    sender_role: "",
    sender_id: "",
    payload: "",
    lease_id: "",
    fence: 0n,
    reason: "",
  };
}

export function msg(type: string, fields: Partial<ControlMessage>): ControlMessage {
  return { ...emptyMessage(type), ...fields };
}

function emptySlot(): AnnouncedSlot {
  return {
    host_id: "",
    id: "",
    serial: "",
    platform: "",
    kind: "",
    role: "",
    label: "",
    state: "",
    absent: "",
    fence: 0n,
    capabilities: null,
  };
}

function emptyHost(): HostSummary {
  return { host_id: "", host_pub: "", slots: null, updated_at: "" };
}

const decodeSlot = dStruct<AnnouncedSlot>({
  host_id: dString,
  id: dString,
  serial: dString,
  platform: dString,
  kind: dString,
  role: dString,
  label: dString,
  state: dString,
  absent: dString,
  fence: dUint64,
  capabilities: dSlice(dString, () => ""),
});

const decodeHost = dStruct<HostSummary>({
  host_id: dString,
  host_pub: dString,
  slots: dSlice(decodeSlot, emptySlot),
  updated_at: dString,
});

function messageDecoder(text: string): Dec<ControlMessage> {
  return dStruct<ControlMessage>({
    type: dString,
    broker_id: dString,
    nonce: dString,
    ok: dBool,
    code: dString,
    error: dString,
    role: dString,
    id: dString,
    pub_key: dString,
    sig: dString,
    token: dString,
    host_id: dString,
    slots: dSlice(decodeSlot, emptySlot),
    hosts: dSlice(decodeHost, emptyHost),
    request_id: dString,
    target_host: dString,
    kind: dString,
    sender_role: dString,
    sender_id: dString,
    // json.RawMessage keeps any value, null included, as its compacted text.
    payload: (n) => compactRaw(text.slice(n.s, n.e)),
    lease_id: dString,
    fence: dUint64,
    reason: dString,
  });
}

/**
 * Decode one control frame like Go's json.Unmarshal into
 * relayproto.ControlMessage. Throws on a syntax or type error; the Go broker
 * ends the connection on either.
 */
export function decodeControlMessage(text: string): ControlMessage {
  return messageDecoder(text)(parseJSON(text), emptyMessage(""));
}

export function encodeSlot(s: AnnouncedSlot): string {
  const w = new ObjWriter()
    .str("host_id", s.host_id)
    .str("id", s.id)
    .str("serial", s.serial)
    .str("platform", s.platform)
    .str("kind", s.kind)
    .str("role", s.role)
    .str("label", s.label, true)
    .str("state", s.state)
    .str("absent", s.absent, true)
    .num("fence", s.fence);
  if (s.capabilities !== null && s.capabilities.length > 0) {
    w.raw("capabilities", `[${s.capabilities.map((c) => new ObjWriter().str("x", c).done().slice(5, -1)).join(",")}]`);
  }
  return w.done();
}

/** Encode a slice the way Go does: nil -> null, otherwise an array. */
export function encodeSlots(slots: AnnouncedSlot[] | null): string {
  return slots === null ? "null" : `[${slots.map(encodeSlot).join(",")}]`;
}

export function encodeHost(h: HostSummary): string {
  return new ObjWriter()
    .str("host_id", h.host_id)
    .str("host_pub", h.host_pub)
    .raw("slots", encodeSlots(h.slots))
    .str("updated_at", h.updated_at)
    .done();
}

export function encodeHosts(hosts: HostSummary[] | null): string {
  return hosts === null ? "null" : `[${hosts.map(encodeHost).join(",")}]`;
}

/** Encode like Go's json.Marshal(relayproto.ControlMessage). */
export function encodeControlMessage(m: ControlMessage): string {
  const w = new ObjWriter()
    .str("type", m.type)
    .str("broker_id", m.broker_id, true)
    .str("nonce", m.nonce, true)
    .bool("ok", m.ok, true)
    .str("code", m.code, true)
    .str("error", m.error, true)
    .str("role", m.role, true)
    .str("id", m.id, true)
    .str("pub_key", m.pub_key, true)
    .str("sig", m.sig, true)
    .str("token", m.token, true)
    .str("host_id", m.host_id, true);
  if (m.slots !== null && m.slots.length > 0) w.raw("slots", encodeSlots(m.slots));
  if (m.hosts !== null && m.hosts.length > 0) w.raw("hosts", encodeHosts(m.hosts));
  w.str("request_id", m.request_id, true)
    .str("target_host", m.target_host, true)
    .str("kind", m.kind, true)
    .str("sender_role", m.sender_role, true)
    .str("sender_id", m.sender_id, true);
  if (m.payload !== "") w.raw("payload", m.payload);
  w.str("lease_id", m.lease_id, true).num("fence", m.fence, true).str("reason", m.reason, true);
  return w.done();
}

// ---- internal/sanitize.ID ----

const ID_RE = /^[A-Za-z0-9_:@+][A-Za-z0-9._:@+-]*$/;

/**
 * Port of sanitize.Check(sanitize.ID, v): 1..128 characters
 * [A-Za-z0-9._:@+-] starting with [A-Za-z0-9_:@+], and no "..".
 * Returns true when v is a valid ID.
 */
export function isValidID(v: string): boolean {
  if (v.length < 1 || v.length > 128) return false;
  if (v.includes("..")) return false;
  return ID_RE.test(v);
}
