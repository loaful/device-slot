// Remote `exec --transport relay` through the Worker: the caller and the
// provider each dial `/v1/data`, the DataChannel object splices their
// encrypted tunnel frames, and an ADB `shell:echo` issued by the exec child
// reaches the host's (fake) ADB server and comes back.

import { writeFileSync } from "node:fs";
import { join } from "node:path";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
  Actor,
  buildCLI,
  FakeADBUpstream,
  fakeADBBinary,
  newActor,
  PKG_DIR,
  poll,
  Provider,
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
let caller: Actor;
let provider: Provider;
let hostPub: string;

const HOST = "mac-relay-01";

beforeAll(async () => {
  bin = buildCLI();
  adb = new FakeADBUpstream();
  await adb.start();
  wr = await startWrangler();
  host = newActor("rhost", { ADB_PATH: fakeADBBinary(["SER1"]), DEVICE_SLOT_ADB_PORT: String(adb.port) });
  caller = newActor("rcall");

  provider = await startProvider(bin, host, ["--broker", wr.url, "--host", HOST]);
  expect(provider.info.data.connected, provider.output()).toBe(true);
  hostPub = provider.info.data.host_pub;

  // Caller identity, enrolled on the host, then a broker session.
  const id = await runCLI(bin, caller, ["auth", "login", "--principal", "alice"]);
  expect(id.code, id.stdout + id.stderr).toBe(0);
  const enroll = await runCLI(bin, host, ["provider", "principal", "alice", "--pubkey", id.json.data.pub_key]);
  expect(enroll.code, enroll.stdout + enroll.stderr).toBe(0);
  const report = join(host.home, "probe-report.json");
  writeFileSync(
    report,
    JSON.stringify({
      executor: "exec-iso",
      tested_at: "2026-12-06T12:00:00Z",
      tested_by: "interop",
      inbound_socket_isolated: true,
      inbound_loopback_isolated: true,
      outbound_reverse_isolated: true,
    }),
  );
  const ex = await runCLI(bin, host, ["provider", "enroll", "exec-iso", "--trust", "isolated_network", "--isolation-report", report]);
  expect(ex.code, ex.stdout + ex.stderr).toBe(0);
  const login = await runCLI(bin, caller, ["auth", "login", "--principal", "alice", "--broker", wr.url]);
  expect(login.code, login.stdout + login.stderr).toBe(0);

  await poll(async () => {
    const r = await fetch(`${wr.url}/v1/status`);
    const st = (await r.json()) as any;
    return st.data.hosts.some((h: any) => h.host_id === HOST && h.slots?.length);
  });
});

afterAll(async () => {
  await provider?.stop();
  await wr?.stop();
  await adb?.stop();
  removeTempDirs();
});

describe("remote exec over the Worker's encrypted data splice", () => {
  it("runs an exec child whose ADB traffic crosses /v1/data", async () => {
    const nonce = `relay-${Date.now().toString(36)}`;
    const r = await runCLI(bin, caller, [
      "exec",
      "--broker",
      wr.url,
      "--host",
      HOST,
      "--host-pub",
      hostPub,
      "--slot",
      "SER1",
      "--executor",
      "exec-iso",
      "--transport",
      "relay",
      "--ttl",
      "2m",
      "--",
      process.execPath,
      join(PKG_DIR, "interop/fixtures/adb-echo.mjs"),
      nonce,
    ]);
    expect(r.code, `stdout=${r.stdout}\nstderr=${r.stderr}\nwrangler=${wr.logs().slice(-2000)}`).toBe(0);
    expect(r.stdout.trim()).toBe(nonce);
    // The request reached the host's ADB server only through the tunnel.
    expect(adb.services).toContain(`shell:echo ${nonce}`);

    // The data channel is released afterwards.
    await poll(async () => {
      const st = (await (await fetch(`${wr.url}/v1/status`)).json()) as any;
      return st.data.active_channels === 0;
    });
  });
});
