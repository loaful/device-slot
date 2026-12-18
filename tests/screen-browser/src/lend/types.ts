/**
 * Wire/JSON types mirrored from internal/lendui/server.go StateSnapshot.
 * Zero DOM dependencies; shared by the lendui browser bundle and unit tests.
 */

export type Lang = "zh" | "en";

export type LendPhase = "connecting" | "pending" | "granting" | "active" | "ended";

export type Rights = "debug" | "interact" | "view" | "info" | string;

export type Platform = "android" | "ios" | "";

export type DeviceKind = "physical" | "emulator" | "simulator" | "";

export type WDAEligibility =
  | ""
  | "eligible"
  | "not_built"
  | "unsigned"
  | "device_locked"
  | "developer_mode_off";

export type WDAStatus =
  | ""
  | "ready"
  | "runner_failed"
  | "not_loopback"
  | "udid_mismatch"
  | "port_in_use";

export interface CandidateTypeCounts {
  host?: number;
  srflx?: number;
  prflx?: number;
  relay?: number;
}

export interface CandidateFamilyCounts {
  ipv4?: CandidateTypeCounts;
  ipv6?: CandidateTypeCounts;
}

export interface CandidateCounts {
  collected?: CandidateFamilyCounts;
  sent?: CandidateFamilyCounts;
  accepted?: CandidateFamilyCounts;
}

export interface SelectedPairAttribution {
  local_type?: string;
  remote_type?: string;
  family?: string;
}

export interface PhaseMilestones {
  gather_ms?: number;
  first_remote_wave_ms?: number;
  ice_selected_ms?: number;
  quic_ms?: number;
  lane_auth_ms?: number;
  ws_setup_ms?: number;
  commit_ms?: number;
}

export interface PathAttribution {
  negotiate_ms?: number;
  direct_attempt_ms?: number;
  phases?: PhaseMilestones;
  candidates?: CandidateCounts;
  selected_pair?: SelectedPairAttribution;
  fallback_reason?: string;
}

export interface LinkStatus {
  state?: string;
  path?: string;
  epoch?: number;
  rtt_ms?: number;
  reconnects?: number;
  switches?: number;
}

export interface CloseReport {
  cause?: string;
  phase?: string;
  path?: string;
  fallback_reason?: string;
  setup_ms?: number;
  negotiate_ms?: number;
  direct_attempt_ms?: number;
  attribution?: PathAttribution;
  peer_attribution?: PathAttribution;
}

export interface DeviceView {
  platform?: Platform;
  kind?: DeviceKind;
  serial: string;
  state: string;
  model?: string;
  os_version?: string;
  wda_eligibility?: WDAEligibility;
  requires_boot?: boolean;
  display_name: string;
  transport_id?: number;
  selection_token?: string;
  busy?: boolean;
  busy_reason?: string;
  ready: boolean;
}

export interface ActiveView {
  lease_id?: string;
  platform?: Platform;
  device_kind?: DeviceKind;
  serial?: string;
  model?: string;
  fence?: number;
  rights?: Rights;
  path?: string;
  fallback_reason?: string;
  owner_attribution?: PathAttribution;
  link?: LinkStatus;
  wda_status?: WDAStatus;
  started_at?: string;
  expires_at?: string;
  expires_unix?: number;
  ttl_sec?: number;
}

export interface StateSnapshot {
  version: number;
  phase: LendPhase;
  now_unix: number;
  caller_label?: string;
  caller_fingerprint?: string;
  broker?: string;
  requested_rights?: Rights;
  platform_filter?: string;
  kind_filter?: string;
  require_screen?: boolean;
  requested_ttl_sec?: number;
  max_grant_ttl_sec?: number;
  effective_ttl_sec?: number;
  advisory_command?: string;
  offer_expires_at?: string;
  offer_expires_unix?: number;
  keep_awake_default?: boolean;
  keep_awake_active?: boolean;
  keep_awake_status?: string;
  devices?: DeviceView[];
  discovery_error?: string;
  active?: ActiveView;
  terminal_cause?: string;
  terminal_detail?: string;
  close_report?: CloseReport;
  owner_attribution?: PathAttribution;
  caller_attribution?: PathAttribution;
  ended_at?: string;
}

export type BusyAction =
  | ""
  | "cancel-connecting"
  | "refresh"
  | "grant"
  | "deny"
  | "cancel"
  | "stop";

export interface ApiError extends Error {
  status?: number;
  state?: StateSnapshot;
}
