import type { ApiError, StateSnapshot } from "./types.js";

/** The tab's session with the lend worker on this Mac, and the calls it allows. */

const STORAGE_KEY = "device-slot-lend-session";

let token = "";

function storage(): Storage | null {
  try {
    return window.sessionStorage ?? null;
  } catch {
    return null; // Restricted storage: the session lives in memory only.
  }
}

function remember(tok: string): void {
  try {
    storage()?.setItem(STORAGE_KEY, tok);
  } catch {
    // Same: memory only.
  }
}

export function forgetStoredSession(): void {
  try {
    storage()?.removeItem(STORAGE_KEY);
  } catch {
    // Nothing was stored.
  }
}

export function dropSession(): void {
  token = "";
  forgetStoredSession();
}

/** Takes the one-use token out of the address bar before anything can read it. */
function takeBootToken(): string {
  const hash = window.location.hash || "";
  try {
    window.history.replaceState(null, "", window.location.pathname || "/");
  } catch {
    // Some sandboxes refuse history changes.
  }
  return /^#boot=([A-Za-z0-9_-]{32,128})$/.exec(hash)?.[1] ?? "";
}

async function call<T>(path: string, init: RequestInit): Promise<T> {
  const resp = await fetch(path, { credentials: "omit", cache: "no-store", ...init });
  const raw: unknown = await resp.json().catch(() => ({}));
  if (resp.ok) return raw as T;
  const body = (raw && typeof raw === "object" ? raw : {}) as { error?: string; state?: StateSnapshot };
  const err: ApiError = new Error(body.error || `HTTP ${resp.status}`);
  err.status = resp.status;
  if (body.state) err.state = body.state;
  throw err;
}

function headers(): Record<string, string> {
  return token ? { "X-Device-Slot-Token": token } : {};
}

export function post<T>(path: string, payload: Record<string, unknown> = {}): Promise<T> {
  return call<T>(path, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers() },
    body: JSON.stringify(payload),
  });
}

/** With a version, waits until the worker has something newer. */
export function getState(afterVersion = 0, signal?: AbortSignal): Promise<StateSnapshot> {
  const query = afterVersion > 0 ? `?wait_version=${encodeURIComponent(String(afterVersion))}` : "";
  return call<StateSnapshot>(`/api/state${query}`, { method: "GET", headers: headers(), signal });
}

/** Opens the session from the launch link, or resumes this tab's after a reload. */
export async function openSession(): Promise<boolean> {
  const boot = takeBootToken();
  if (boot) {
    const res = await post<{ token?: string }>("/api/session", { boot });
    token = res?.token ?? "";
    if (token) remember(token);
  } else {
    token = storage()?.getItem(STORAGE_KEY) ?? "";
  }
  return token !== "";
}

export function isAuthFailure(err: ApiError): boolean {
  return err?.status === 401 || err?.status === 403;
}
