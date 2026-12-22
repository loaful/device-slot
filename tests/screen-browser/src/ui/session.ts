/** The page's session: a single-use link exchanged for a tab-scoped token. */
import type { UIStateView } from "./model.js";

export const SESSION_HEADER = "X-Device-Slot-Token";

/** Tab- and origin-scoped key keeping the token across same-tab reloads. */
const SESSION_STORAGE_KEY = "device-slot-screen-session";

export function readStoredSession(): string {
  try {
    return window.sessionStorage.getItem(SESSION_STORAGE_KEY) ?? "";
  } catch {
    return "";
  }
}

export function writeStoredSession(token: string): void {
  try {
    window.sessionStorage.setItem(SESSION_STORAGE_KEY, token);
  } catch {
    // Restricted storage falls back to in-memory only.
  }
}

export function clearStoredSession(): void {
  try {
    window.sessionStorage.removeItem(SESSION_STORAGE_KEY);
  } catch {
    // Ignore storage errors on cleanup.
  }
}

/**
 * Reads the single-use `#boot=` fragment and scrubs it from the address bar
 * before any network request, so a reload or history entry never replays it.
 */
export function extractBootToken(): string {
  const boot = new URLSearchParams(window.location.hash.slice(1)).get("boot") ?? "";
  if (window.location.hash !== "") {
    window.history.replaceState(null, "", window.location.pathname + window.location.search);
  }
  return boot;
}

/** Exchanges the single-use boot token for a session token. */
export async function exchangeBootToken(boot: string): Promise<string> {
  const res = await fetch("/api/session", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ boot }),
    credentials: "omit",
    cache: "no-store",
  });
  const body = (await res.json().catch(() => ({}))) as { token?: unknown; error?: unknown };
  if (!res.ok || typeof body.token !== "string" || body.token === "") {
    throw new Error(
      typeof body.error === "string" ? body.error : `session exchange failed (HTTP ${res.status})`,
    );
  }
  return body.token;
}

/** Checks a tab-stored token against GET /api/state after a same-tab reload. */
export async function verifyStoredSession(
  session: string,
): Promise<"active" | "released" | "invalid" | "unreachable"> {
  try {
    const res = await fetch("/api/state", {
      headers: { [SESSION_HEADER]: session },
      credentials: "omit",
      cache: "no-store",
    });
    if (!res.ok) return "invalid";
    const st = (await res.json().catch(() => null)) as UIStateView | null;
    return st?.released ? "released" : "active";
  } catch {
    return "unreachable";
  }
}
