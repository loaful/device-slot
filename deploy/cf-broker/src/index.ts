// Worker entry point: mounts the routing-only device-slot broker under
// PATH_PREFIX (default /slot), serves the static `/open` approval page itself,
// and forwards every other route to its Durable Object.
// TLS terminates at Cloudflare's edge; authentication happens inside the
// WebSocket (Ed25519 challenge-response) exactly as with the Go broker.

import { CONTROL_OBJECT_NAME, Env, lendMaxWaitMsFrom, normalizePrefix } from "./config";
import { jsonResponse, rejectNonWebSocket, textError } from "./control";
import { OPEN_PAGE_HEADERS, OPEN_PAGE_HTML, OPEN_PAGE_QUERY_ERROR } from "./openpage";
import { Code, isValidID } from "./wire";

export { ControlBroker } from "./control";
export { DataChannel } from "./data";

const CONTROL_ROUTES = new Set(["/healthz", "/v1/status", "/v1/auth/login", "/v1/auth/logout", "/v1/auth/status", "/v1/control"]);
const LEND_RID_RE = /^[0-9a-f]{32}$/;
const LEND_EXP_RE = /^[1-9][0-9]{0,18}$/;


export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    const prefix = normalizePrefix(env.PATH_PREFIX);
    if (!url.pathname.startsWith(prefix + "/")) return textError(404, "404 page not found");
    const route = url.pathname.slice(prefix.length);
    if (route === "/open") return openPage(request, url);
    if (CONTROL_ROUTES.has(route)) {
      const stub = env.CONTROL.get(env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
      return stub.fetch(new Request(`https://control.internal${route}${url.search}`, request));
    }
    if (route === "/v1/data") return handleData(request, env, url);
    if (route === "/v1/lend") return handleLend(request, env, url);
    return textError(404, "404 page not found");
  },
} satisfies ExportedHandler<Env>;

/**
 * `/open`: the static approval page (internal/broker/openpage.go). It reads
 * the request only from the URL fragment, which never reaches the Worker, so
 * it is served here without waking either Durable Object, and any query is
 * refused with a fixed message that echoes nothing.
 */
function openPage(request: Request, url: URL): Response {
  if (request.method !== "GET" && request.method !== "HEAD") {
    return jsonResponse(405, { ok: false, error: "method not allowed" });
  }
  // url.search is "" for a bare "?"; the serialized URL still carries it.
  if (url.href.includes("?")) {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: OPEN_PAGE_QUERY_ERROR });
  }
  return new Response(request.method === "HEAD" ? null : OPEN_PAGE_HTML, { status: 200, headers: { ...OPEN_PAGE_HEADERS } });
}

/**
 * `/v1/data`: validates the rendezvous key and role, applies the broker-wide
 * active-channel cap before the upgrade (as handleDataWS does), then hands the
 * socket to the DataChannel object that owns `<lease_id>/<channel>`.
 */
async function handleData(request: Request, env: Env, url: URL): Promise<Response> {
  const q = url.searchParams;
  const leaseID = q.get("lease_id") ?? "";
  const channel = q.get("channel") ?? "";
  const role = q.get("role") ?? "";
  if (!isValidID(leaseID) || !isValidID(channel) || (role !== "host" && role !== "caller")) {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lease_id, channel, or role" });
  }
  const control = env.CONTROL.get(env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
  if (!(await control.admitData())) {
    return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: "broker active data channel limit reached" });
  }
  const key = `${leaseID}/${channel}`;
  const target = `https://data.internal/v1/data?key=${encodeURIComponent(key)}&role=${role}`;
  return env.DATA.get(env.DATA.idFromName(key)).fetch(new Request(target, request));
}

/**
 * `/v1/lend`: caller-first hibernating rendezvous on the existing DataChannel
 * class under disjoint keys `/lend/<rid>`. Enforces strict query validation,
 * WebSocket upgrade, rate/active/pending caps, and an absolute wait deadline
 * capped at 10 minutes before dispatching to DataChannel.
 */
async function handleLend(request: Request, env: Env, url: URL): Promise<Response> {
  const rawQuery = url.search.startsWith("?") ? url.search.slice(1) : "";
  if (rawQuery === "" || rawQuery.includes("%")) {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
  }
  let rid = "";
  let role = "";
  let expRaw = "";
  let seenID = false;
  let seenRole = false;
  let seenExp = false;
  for (const item of rawQuery.split("&")) {
    const eq = item.indexOf("=");
    if (eq <= 0) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    const k = item.slice(0, eq);
    const v = item.slice(eq + 1);
    if (v === "") {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    if (k === "id" && !seenID) {
      seenID = true;
      rid = v;
    } else if (k === "role" && !seenRole) {
      seenRole = true;
      role = v;
    } else if (k === "exp" && !seenExp) {
      seenExp = true;
      expRaw = v;
    } else {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
  }
  if (!LEND_RID_RE.test(rid) || (role !== "caller" && role !== "host")) {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
  }
  if (seenExp && role !== "caller") {
    return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
  }
  const now = Date.now();
  const maxWaitMs = lendMaxWaitMsFrom(env);
  let deadline = now + maxWaitMs;
  if (seenExp) {
    if (!LEND_EXP_RE.test(expRaw) || (expRaw.length === 19 && expRaw > "9223372036854775807")) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    const expMs = BigInt(expRaw) * 1000n;
    if (expMs <= BigInt(now)) {
      return jsonResponse(400, { ok: false, code: Code.InvalidInput, error: "invalid lend id, role, or exp" });
    }
    const maxDl = BigInt(now + maxWaitMs);
    deadline = Number(expMs < maxDl ? expMs : maxDl);
  }
  const bad = rejectNonWebSocket(request);
  if (bad) return bad;

  const control = env.CONTROL.get(env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
  const admit = await control.admitLend(role);
  if (!admit.ok) {
    return jsonResponse(429, { ok: false, code: Code.ResourceLocked, error: admit.error });
  }
  // Leading slash guarantees zero collision with `/v1/data` keys `<lease>/<ch>`
  // because isValidID forbids '/'.
  const key = `/lend/${rid}`;
  const target = `https://data.internal/v1/lend?key=${encodeURIComponent(key)}&rid=${rid}&role=${role}&deadline=${deadline}`;
  return env.DATA.get(env.DATA.idFromName(key)).fetch(new Request(target, request));
}
