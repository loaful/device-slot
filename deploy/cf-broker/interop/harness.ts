// Shared scratch-directory, ephemeral-port, and bare-workerd helpers for
// interop tests.

import { ChildProcess, spawn, spawnSync } from "node:child_process";
import { mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { createServer } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

export const PKG_DIR = resolve(dirname(fileURLToPath(import.meta.url)), "..");

const scratch: string[] = [];

export function tempDir(prefix: string): string {
  const d = mkdtempSync(join(tmpdir().length > 40 ? "/tmp" : tmpdir(), prefix));
  scratch.push(d);
  return d;
}

export function removeTempDirs(): void {
  for (const d of scratch.splice(0)) rmSync(d, { recursive: true, force: true });
}

export async function freePort(): Promise<number> {
  return new Promise((res, rej) => {
    const s = createServer();
    s.once("error", rej);
    s.listen(0, "127.0.0.1", () => {
      const port = (s.address() as { port: number }).port;
      s.close(() => res(port));
    });
  });
}

const toml = readFileSync(join(PKG_DIR, "wrangler.toml"), "utf8");
export const compatDate = /^compatibility_date\s*=\s*"([^"]+)"/m.exec(toml)![1]!;
export const compatFlags = JSON.parse(/^compatibility_flags\s*=\s*(\[.*\])/m.exec(toml)![1]!) as string[];

function workerdBinary(): string {
  const req = createRequire(join(PKG_DIR, "package.json"));
  const wranglerPkg = req.resolve("wrangler/package.json");
  return createRequire(wranglerPkg).resolve("workerd/package.json").replace(/package\.json$/, "bin/workerd");
}

const workerProcs: ChildProcess[] = [];

/** Bundles the Worker the way `wrangler deploy` would, into a fresh dir. */
export function bundleWorker(): string {
  const dir = tempDir("cfb-workerd-");
  const r = spawnSync("npx", ["wrangler", "deploy", "--dry-run", "--outdir", join(dir, "out")], {
    cwd: PKG_DIR,
    encoding: "utf8",
    env: { ...process.env, WRANGLER_SEND_METRICS: "false" },
  });
  if (r.status !== 0) throw new Error(`bundle failed: ${r.stdout}${r.stderr}`);
  return dir;
}

export interface ServeOptions {
  /** `[vars]` beside PATH_PREFIX. */
  vars?: Record<string, string>;
  /** File that takes everything workerd prints; dropped when unset. */
  log?: string;
  /** Directory of the Durable Objects' SQLite files; a fresh one when unset. */
  storage?: string;
}

/** Serves the bundled Worker on the bare workerd runtime with the given flags. */
export async function serveWorker(dir: string, flags: string[], opts: ServeOptions = {}): Promise<number> {
  const port = await freePort();
  const name = `cfg-${port}`;
  const storage = opts.storage ?? tempDir("cfb-do-");
  const vars = Object.entries({ PATH_PREFIX: "/slot", ...opts.vars })
    .map(([k, v]) => `(name = ${JSON.stringify(k)}, text = ${JSON.stringify(v)})`)
    .join(",\n    ");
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
  bindings = [
    (name = "LEDGER", durableObjectNamespace = "ChannelLedger"),
    (name = "DATA", durableObjectNamespace = "DataChannel"),
    (name = "ROOM", durableObjectNamespace = "LeaseRoom"),
    ${vars}
  ],
  durableObjectNamespaces = [
    (className = "ChannelLedger", uniqueKey = "cfb-ledger", enableSql = true),
    (className = "DataChannel", uniqueKey = "cfb-data", enableSql = true),
    (className = "LeaseRoom", uniqueKey = "cfb-room", enableSql = true)
  ],
  durableObjectStorage = (localDisk = "dodisk"),
);
`,
  );
  const p = spawn(workerdBinary(), ["serve", join(dir, `${name}.capnp`), "--experimental", ...(opts.log ? ["--verbose"] : [])], {
    stdio: opts.log ? ["ignore", openSync(opts.log, "a"), openSync(opts.log, "a")] : "ignore",
  });
  workerProcs.push(p);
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

/** Kills every workerd serveWorker started. */
export function stopWorkers(): void {
  for (const p of workerProcs.splice(0)) p.kill("SIGKILL");
}
