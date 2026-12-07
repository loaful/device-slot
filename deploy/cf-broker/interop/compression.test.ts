// permessage-deflate must never be negotiated (spec §7, H12). `wrangler dev`
// cannot show this: Miniflare's own entry worker sits in front of ours with
// compression on and accepts a client's offer itself. So this test runs the
// bundled Worker on the bare workerd binary, the runtime Cloudflare deploys,
// once with the tracked wrangler.toml flags and once with the
// no_web_socket_compression flag removed, to prove the probe can see a
// negotiation when one happens.

import { ChildProcess, spawn, spawnSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
import WebSocket from "ws";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { freePort, PKG_DIR, removeTempDirs, tempDir } from "./harness";

const toml = readFileSync(join(PKG_DIR, "wrangler.toml"), "utf8");
const compatDate = /^compatibility_date\s*=\s*"([^"]+)"/m.exec(toml)![1]!;
const compatFlags = JSON.parse(/^compatibility_flags\s*=\s*(\[.*\])/m.exec(toml)![1]!) as string[];

function workerdBinary(): string {
  const req = createRequire(join(PKG_DIR, "package.json"));
  const wranglerPkg = req.resolve("wrangler/package.json");
  return createRequire(wranglerPkg).resolve("workerd/package.json").replace(/package\.json$/, "bin/workerd");
}

let dir: string;
const procs: ChildProcess[] = [];

beforeAll(() => {
  dir = tempDir("cfb-workerd-");
  const r = spawnSync("npx", ["wrangler", "deploy", "--dry-run", "--outdir", join(dir, "out")], {
    cwd: PKG_DIR,
    encoding: "utf8",
    env: { ...process.env, WRANGLER_SEND_METRICS: "false" },
  });
  if (r.status !== 0) throw new Error(`bundle failed: ${r.stdout}${r.stderr}`);
});

afterAll(() => {
  for (const p of procs) p.kill("SIGKILL");
  removeTempDirs();
});

async function serve(flags: string[]): Promise<number> {
  const port = await freePort();
  const name = `cfg-${port}`;
  const storage = tempDir("cfb-do-");
  writeFileSync(
    join(dir, `${name}.capnp`),
    `using Workerd = import "/workerd/workerd.capnp";
const config :Workerd.Config = (
  services = [ (name = "main", worker = .w), (name = "dodisk", disk = (path = ${JSON.stringify(storage)}, writable = true)) ],
  sockets = [ (name = "http", address = "127.0.0.1:${port}", http = (), service = "main") ],
);
const w :Workerd.Worker = (
  modules = [ (name = "index.js", esModule = embed "out/index.js") ],
  compatibilityDate = ${JSON.stringify(compatDate)},
  compatibilityFlags = [${flags.map((f) => JSON.stringify(f)).join(", ")}],
  bindings = [ (name = "CONTROL", durableObjectNamespace = "ControlBroker"), (name = "PATH_PREFIX", text = "/slot") ],
  durableObjectNamespaces = [ (className = "ControlBroker", uniqueKey = "cfb-control", enableSql = true) ],
  durableObjectStorage = (localDisk = "dodisk"),
);
`,
  );
  const p = spawn(workerdBinary(), ["serve", join(dir, `${name}.capnp`), "--experimental"], { stdio: "ignore" });
  procs.push(p);
  const deadline = Date.now() + 15_000;
  for (;;) {
    try {
      const r = await fetch(`http://127.0.0.1:${port}/slot/healthz`);
      await r.text();
      if (r.status === 200) return port;
    } catch {
      // starting
    }
    if (Date.now() > deadline) throw new Error("workerd did not start");
    await new Promise((r) => setTimeout(r, 100));
  }
}

async function probe(port: number): Promise<{ extensions: string | undefined; first: string }> {
  const ws = new WebSocket(`ws://127.0.0.1:${port}/slot/v1/control`, { perMessageDeflate: true });
  const first = new Promise<string>((res) => ws.once("message", (d) => res(String(d))));
  const upgrade = await new Promise<{ headers: Record<string, string> }>((res, rej) => {
    ws.once("upgrade", res);
    ws.once("error", rej);
  });
  const out = { extensions: upgrade.headers["sec-websocket-extensions"], first: await first };
  ws.close();
  return out;
}

describe("WebSocket compression on the production runtime", () => {
  it("declares no_web_socket_compression in wrangler.toml", () => {
    expect(compatFlags).toContain("no_web_socket_compression");
  });

  it("never negotiates permessage-deflate with the tracked flags, even when offered", async () => {
    const r = await probe(await serve(compatFlags));
    expect(r.extensions).toBeUndefined();
    expect(JSON.parse(r.first).type).toBe("challenge");
  });

  it("would negotiate it without the flag (the probe can see a negotiation)", async () => {
    const r = await probe(await serve(compatFlags.filter((f) => f !== "no_web_socket_compression")));
    expect(r.extensions).toMatch(/^permessage-deflate/);
  });
});
