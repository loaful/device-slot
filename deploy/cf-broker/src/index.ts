// Worker entry point: mounts the routing-only device-slot broker under
// PATH_PREFIX (default /slot) and forwards each route to its Durable Object.
// TLS terminates at Cloudflare's edge; authentication happens inside the
// WebSocket (Ed25519 challenge-response) exactly as with the Go broker.

import { CONTROL_OBJECT_NAME, Env, normalizePrefix } from "./config";
import { jsonResponse, textError } from "./control";
import { Code, isValidID } from "./wire";

export { ControlBroker } from "./control";
export { DataChannel } from "./data";

const CONTROL_ROUTES = new Set(["/healthz", "/v1/status", "/v1/auth/login", "/v1/auth/logout", "/v1/auth/status", "/v1/control"]);


export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    const prefix = normalizePrefix(env.PATH_PREFIX);
    if (!url.pathname.startsWith(prefix + "/")) return textError(404, "404 page not found");
    const route = url.pathname.slice(prefix.length);
    if (CONTROL_ROUTES.has(route)) {
      const stub = env.CONTROL.get(env.CONTROL.idFromName(CONTROL_OBJECT_NAME));
      return stub.fetch(new Request(`https://control.internal${route}${url.search}`, request));
    }
    if (route === "/v1/data") return handleData(request, env, url);
    return textError(404, "404 page not found");
  },
} satisfies ExportedHandler<Env>;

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
