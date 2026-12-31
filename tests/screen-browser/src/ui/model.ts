/**
 * The preview page's state as one value. Every flag the stream and the
 * loopback API report folds into a single ScreenPhase here, so the page never
 * renders a combination that cannot happen. No DOM access.
 */
import type { LinkStateView } from "../shell.js";
import type { StatusMessage } from "../wire.js";

export interface LeaseStateView {
  lease_id: string;
  serial: string;
  expires_unix?: number;
  release: boolean;
  note?: string;
  link?: LinkStateView;
}

export interface PendingStateView {
  stage: string;
  caller_fingerprint?: string;
  rights?: string;
  offer_expires_unix?: number;
  lend_web_url?: string;
}

export interface EndStateView {
  code: string;
  message?: string;
}

/** GET /api/state. */
export interface UIStateView {
  now_unix: number;
  released: boolean;
  pending?: PendingStateView;
  lease?: LeaseStateView;
  end?: EndStateView;
}

/** The loopback API: answering, done because the device was returned or ended, or gone. */
export type ApiState = "open" | "released" | "ended" | "gone";

/** Why the page never got a session. */
export type FatalKind = "already_used" | "released" | "unreachable" | "exchange_failed";

export type EndReason =
  | { by: "released" }
  | { by: "host"; code: string; message?: string }
  | { by: "waiting" }
  | { by: "disconnected" }
  | { by: "fatal"; fatal: FatalKind };

export type ScreenPhase =
  | { kind: "connecting" }
  | { kind: "waiting" }
  | { kind: "booting" }
  | { kind: "live" }
  | { kind: "switching" }
  | { kind: "reconnecting" }
  | { kind: "ended"; reason: EndReason };

export interface PhaseInputs {
  api: ApiState;
  /** Whether /api/state ever answered. */
  stateKnown: boolean;
  /** An offer the owner has not answered yet. */
  offerOpen: boolean;
  /** Whether this page ever showed an open offer. */
  offerSeen: boolean;
  connected: boolean;
  reconnecting: boolean;
  transportClosed: boolean;
  hasHello: boolean;
  end: { code: string; message?: string } | null;
  carrier: StatusMessage | null;
}

export function derivePhase(i: PhaseInputs): ScreenPhase {
  if (i.api === "released") return { kind: "ended", reason: { by: "released" } };
  if (i.end) return { kind: "ended", reason: { by: "host", ...i.end } };

  const closedBeforePicture =
    !i.hasHello && (i.api === "gone" || (i.transportClosed && !i.offerOpen && i.stateKnown));
  if (closedBeforePicture) {
    return { kind: "ended", reason: { by: i.offerSeen ? "waiting" : "disconnected" } };
  }
  if (i.api === "gone" || (i.transportClosed && i.hasHello)) {
    return { kind: "ended", reason: { by: "disconnected" } };
  }

  const carrier = i.carrier?.state;
  if (carrier === "booting") return { kind: "booting" };
  if (!i.hasHello) return { kind: i.offerOpen ? "waiting" : "connecting" };
  if (!i.connected || i.reconnecting || carrier === "reconnecting") return { kind: "reconnecting" };
  if (carrier === "switching") return { kind: "switching" };
  return { kind: "live" };
}

/** Phases that keep the last picture on the glass. */
export function keepsPicture(phase: ScreenPhase): boolean {
  return phase.kind === "live" || phase.kind === "switching" || phase.kind === "reconnecting";
}
