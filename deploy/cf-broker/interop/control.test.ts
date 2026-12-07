// The real Go CLI against the Worker under `wrangler dev`: broker status,
// Ed25519 auth login/status/logout, and provider serve inventory announcement.

import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
  Actor,
  buildCLI,
  FakeADBUpstream,
  fakeADBBinary,
  newActor,
  poll,
  Provider,
  readSession,
  removeTempDirs,
  runCLI,
  startProvider,
  startWrangler,
  Wrangler,
} from "./harness";

let bin: string;
let wr: Wrangler;
let adb: FakeADBUpstream;
let host: Actor;
let provider: Provider | null = null;

beforeAll(async () => {
  bin = buildCLI();
  adb = new FakeADBUpstream();
  await adb.start();
  wr = await startWrangler();
  host = newActor("host", { ADB_PATH: fakeADBBinary(["SER1"]), DEVICE_SLOT_ADB_PORT: String(adb.port) });
});

afterAll(async () => {
  await provider?.stop();
  await wr?.stop();
  await adb?.stop();
  removeTempDirs();
});

async function authStatus(token: string, principal = ""): Promise<any> {
  const r = await fetch(`${wr.url}/v1/auth/status`, { method: "POST", body: JSON.stringify({ token, principal }) });
  return r.json();
}

describe("Go CLI against the Cloudflare Worker broker", () => {
  it("broker status reads the Worker's /v1/status", async () => {
    const caller = newActor("st");
    const r = await runCLI(bin, caller, ["broker", "status", "--broker", wr.url]);
    expect(r.code, r.stdout + r.stderr).toBe(0);
    expect(r.json.ok).toBe(true);
    const data = JSON.stringify(r.json.data);
    expect(data).toMatch(/"broker_id":"brk-[0-9a-f]{12}"/);
    expect(data).toContain('"path_prefix":"/slot"');
  });

  it("auth login/status/logout round-trips an Ed25519 broker session", async () => {
    const caller = newActor("auth");
    let r = await runCLI(bin, caller, ["auth", "login", "--principal", "alice"]);
    expect(r.code, r.stdout + r.stderr).toBe(0);
    expect(r.json.data.logged_in).toBe(false);

    r = await runCLI(bin, caller, ["auth", "login", "--principal", "alice", "--broker", wr.url]);
    expect(r.code, r.stdout + r.stderr).toBe(0);
    expect(r.json.data.logged_in).toBe(true);
    expect(r.stdout).not.toContain("dst_");
    const sess = readSession(caller);
    expect(sess.token).toMatch(/^dst_[0-9a-f]{64}$/);
    expect(await authStatus(sess.token, "alice")).toMatchObject({ ok: true, active: true, principal: "alice" });

    r = await runCLI(bin, caller, ["auth", "status"]);
    expect(r.code).toBe(0);
    expect(r.json.data).toMatchObject({ initialized: true, logged_in: true, broker_url: wr.url });

    const status = await runCLI(bin, caller, ["broker", "status", "--broker", wr.url]);
    expect(status.json.data.data.active_auth_sessions).toBeGreaterThanOrEqual(1);

    r = await runCLI(bin, caller, ["auth", "logout"]);
    expect(r.code, r.stdout + r.stderr).toBe(0);
    expect(r.json.data.logged_out).toBe(true);
    expect(await authStatus(sess.token, "alice")).toEqual({ ok: true, active: false });
  });

  it("provider serve announces its inventory through the Worker", async () => {
    provider = await startProvider(bin, host, ["--broker", wr.url, "--host", "mac-int-01"]);
    expect(provider.info.ok, provider.output()).toBe(true);
    expect(provider.info.data.connected).toBe(true);

    const caller = newActor("ls");
    const st = await poll(async () => {
      const r = await runCLI(bin, caller, ["broker", "status", "--broker", wr.url]);
      const hosts = r.json?.data?.data?.hosts ?? [];
      return hosts.find((h: any) => h.host_id === "mac-int-01" && h.slots?.length) ? r.json.data.data : null;
    });
    expect(st.connected_hosts).toBe(1);
    const h = st.hosts[0];
    expect(h.host_pub).toBe(provider.info.data.host_pub);
    expect(h.slots.map((s: any) => [s.host_id, s.serial, s.platform])).toEqual([["mac-int-01", "SER1", "android"]]);

    // A named caller lists the announced slot over the control WebSocket.
    expect((await runCLI(bin, caller, ["auth", "login", "--principal", "alice", "--broker", wr.url])).code).toBe(0);
    const ls = await runCLI(bin, caller, ["ls", "--broker", wr.url]);
    expect(ls.code, ls.stdout + ls.stderr).toBe(0);
    expect(JSON.stringify(ls.json.data)).toContain('"serial":"SER1"');
  });
});
