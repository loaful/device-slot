// Offer-to-Claim against the Worker on the bare workerd runtime with the real
// Go CLI: `lend offer` waits on role=offer until the ready frame, `borrow
// claim --hold` pairs on role=claim, the session runs over the Worker's
// /v1/data relay, and a second claim of the spent link fails. Devices are
// fakes (a scripted adb and xcrun); nothing touches a real device, the
// default CoreSimulator set, LaunchServices, or ~/Applications.

import { ChildProcessWithoutNullStreams, spawn, spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { bundleWorker, compatFlags, PKG_DIR, removeTempDirs, serveWorker, stopWorkers, tempDir } from "./harness";

let cli: string;
let broker: string;
const children: ChildProcessWithoutNullStreams[] = [];

beforeAll(async () => {
  const bin = tempDir("cfb-cli-");
  cli = join(bin, "device-slot");
  const r = spawnSync("go", ["build", "-o", cli, "./cmd/device-slot"], { cwd: join(PKG_DIR, "..", ".."), encoding: "utf8" });
  if (r.status !== 0) throw new Error(`go build failed: ${r.stdout}${r.stderr}`);
  const port = await serveWorker(bundleWorker(), compatFlags);
  broker = `http://127.0.0.1:${port}/slot`;
});

afterAll(() => {
  for (const c of children) c.kill("SIGKILL");
  stopWorkers();
  removeTempDirs();
});

/** A state root trusting the Worker, with fake adb/xcrun on PATH. */
function sandbox(prefix: string): Record<string, string> {
  const root = tempDir(prefix);
  const state = join(root, "s");
  const fbin = join(root, "bin");
  mkdirSync(join(state, "lend"), { recursive: true, mode: 0o700 });
  mkdirSync(fbin);
  mkdirSync(join(root, "sims"));
  writeFileSync(join(state, "lend", "config.json"), JSON.stringify({ version: 1, brokers: [broker], transport: "relay" }), { mode: 0o600 });
  const adb = join(fbin, "adb");
  writeFileSync(
    adb,
    `#!/bin/sh
for a in "$@"; do
  if [ "$a" = devices ]; then
    printf 'List of devices attached\\nemulator-5554 device product:sdk model:Emu device:emu transport_id:3\\n'
    exit 0
  fi
done
exit 1
`,
  );
  writeFileSync(join(fbin, "xcrun"), "#!/bin/sh\nexit 1\n");
  chmodSync(adb, 0o755);
  chmodSync(join(fbin, "xcrun"), 0o755);
  return {
    PATH: `${fbin}:/usr/bin:/bin`,
    HOME: root,
    DEVICE_SLOT_STATE_DIR: state,
    DEVICE_SLOT_SIMULATOR_SET: join(root, "sims"),
    DEVICE_SLOT_ADB_PORT: "1",
    ADB_PATH: adb,
  };
}

function run(env: Record<string, string>, args: string[], input?: string) {
  return spawnSync(cli, args, { env, input, encoding: "utf8", timeout: 30_000 });
}

describe("Offer-to-Claim through the Worker", () => {
  it("claims a lend offer once and releases it", async () => {
    const provider = sandbox("cfb-prv-");
    const offer = run(provider, ["--json", "lend", "offer", "--platform", "android", "--kind", "simulator", "--rights", "info", "--no-screen"]);
    expect(offer.status, offer.stdout + offer.stderr).toBe(0);
    const data = JSON.parse(offer.stdout).data as { claim_url: string; lease_id: string; stop_argv: string[] };
    expect(data.claim_url.startsWith(`${broker}/open#v=1&`)).toBe(true);

    const caller = sandbox("cfb-clr-");
    const claim = spawn(cli, ["--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun"], { env: caller });
    children.push(claim);
    claim.stdin.end(`${data.claim_url}\n`);
    let stderr = "";
    claim.stderr.on("data", (b: Buffer) => (stderr += b.toString()));
    const line = await new Promise<string>((res, rej) => {
      let buf = "";
      const timer = setTimeout(() => rej(new Error(`no hold envelope; stderr: ${stderr}`)), 30_000);
      claim.stdout.on("data", (b: Buffer) => {
        buf += b.toString();
        const nl = buf.indexOf("\n");
        if (nl >= 0) {
          clearTimeout(timer);
          res(buf.slice(0, nl));
        }
      });
    });
    const hold = JSON.parse(line) as { ok: boolean; data: Record<string, unknown>; meta: { command: string } };
    expect(hold.ok).toBe(true);
    expect(hold.meta.command).toBe("borrow.claim");
    expect(hold.data.lease_id).toBe(data.lease_id);
    expect(hold.data.path).toBe("relay");
    expect(typeof hold.data.adb_server_socket).toBe("string");

    const second = run(sandbox("cfb-clr2-"), ["--json", "borrow", "claim", "--hold", "--transport", "relay", "--no-stun"], `${data.claim_url}\n`);
    expect(second.status).not.toBe(0);

    const exited = new Promise<number | null>((res) => claim.once("exit", (code) => res(code)));
    const rel = run(caller, ["--json", "borrow", "release", "--lease", data.lease_id]);
    expect(rel.status, rel.stdout + rel.stderr).toBe(0);
    expect(await exited).toBe(0);

    const status = run(provider, ["--json", "lend", "status"]);
    expect(status.status).toBe(0);
    const st = JSON.parse(status.stdout).data as { active: unknown[]; recent: { lease_id: string; cause: string }[] };
    expect(st.active).toHaveLength(0);
    expect(st.recent[0]).toMatchObject({ lease_id: data.lease_id, cause: "caller_released" });
  });
});
