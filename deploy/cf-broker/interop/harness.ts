// Interop harness: the real Go `device-slot` CLI against this Worker running
// under a local `wrangler dev`. Everything is hermetic: temp state dirs and
// HOMEs, a fake `adb` (ADB_PATH) for discovery, a fake ADB smart-socket server
// on an ephemeral DEVICE_SLOT_ADB_PORT, and ephemeral wrangler ports with a
// temp --persist-to. Nothing touches ~/.device-slot, port 5037, or a device.

import { ChildProcess, spawn, spawnSync } from "node:child_process";
import { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, Server, Socket } from "node:net";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

export const PKG_DIR = resolve(dirname(fileURLToPath(import.meta.url)), "..");
export const REPO_ROOT = resolve(PKG_DIR, "../..");

const scratch: string[] = [];

/** Short /tmp dirs: provider unix sockets must fit in sun_path. */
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

/** Builds the CLI from this checkout so the interop always tests the tree it sits in. */
export function buildCLI(): string {
  const out = join(tempDir("ds-bin-"), "device-slot");
  const r = spawnSync("go", ["build", "-o", out, "./cmd/device-slot"], { cwd: REPO_ROOT, encoding: "utf8" });
  if (r.status !== 0) throw new Error(`go build failed: ${r.stderr}`);
  return out;
}

// ---------------------------------------------------------------- wrangler ----

export interface Wrangler {
  url: string;
  proc: ChildProcess;
  logs: () => string;
  stop: () => Promise<void>;
}

function killTree(p: ChildProcess, signal: NodeJS.Signals): void {
  if (p.pid === undefined || p.exitCode !== null) return;
  try {
    process.kill(-p.pid, signal);
  } catch {
    // already gone
  }
}

async function waitExit(p: ChildProcess, ms: number): Promise<boolean> {
  if (p.pid === undefined || p.exitCode !== null || p.signalCode !== null) return true;
  return new Promise((res) => {
    const t = setTimeout(() => res(false), ms);
    p.once("exit", () => {
      clearTimeout(t);
      res(true);
    });
  });
}

export async function startWrangler(vars: Record<string, string> = {}): Promise<Wrangler> {
  const port = await freePort();
  const inspector = await freePort();
  const persist = tempDir("cfb-persist-");
  const args = [
    "wrangler",
    "dev",
    "--ip",
    "127.0.0.1",
    "--port",
    String(port),
    "--inspector-port",
    String(inspector),
    "--persist-to",
    persist,
    "--show-interactive-dev-session=false",
    "--log-level",
    "warn",
  ];
  for (const [k, v] of Object.entries(vars)) args.push("--var", `${k}:${v}`);
  const proc = spawn("npx", args, {
    cwd: PKG_DIR,
    detached: true,
    stdio: ["ignore", "pipe", "pipe"],
    env: { ...process.env, WRANGLER_SEND_METRICS: "false", CI: "1", NO_COLOR: "1" },
  });
  let log = "";
  proc.stdout!.on("data", (d) => (log += d));
  proc.stderr!.on("data", (d) => (log += d));
  const url = `http://127.0.0.1:${port}/slot`;
  const deadline = Date.now() + 120_000;
  for (;;) {
    if (proc.exitCode !== null) throw new Error(`wrangler dev exited early:\n${log}`);
    try {
      const r = await fetch(`${url}/healthz`);
      if (r.status === 200) {
        await r.text();
        break;
      }
      await r.text();
    } catch {
      // not up yet
    }
    if (Date.now() > deadline) {
      killTree(proc, "SIGKILL");
      throw new Error(`wrangler dev did not become healthy:\n${log}`);
    }
    await new Promise((r) => setTimeout(r, 250));
  }
  return {
    url,
    proc,
    logs: () => log,
    stop: async () => {
      killTree(proc, "SIGTERM");
      if (!(await waitExit(proc, 10_000))) killTree(proc, "SIGKILL");
    },
  };
}

// ------------------------------------------------------------ fake adb ----

/** A fake `adb` binary that only answers `adb -P <port> devices -l`. */
export function fakeADBBinary(serials: string[]): string {
  const dir = tempDir("ds-fakeadb-");
  const path = join(dir, "adb");
  const lines = serials.map((s) => `${s}          device product:interop model:Pixel_Interop device:interop transport_id:1`);
  writeFileSync(
    path,
    `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "devices" ]; then
    printf 'List of devices attached\\n'
    ${lines.map((l) => `printf '%s\\n' '${l}'`).join("\n    ")}
    exit 0
  fi
done
echo "fake adb: unsupported: $*" >&2
exit 1
`,
  );
  chmodSync(path, 0o755);
  return path;
}

function hex4(n: number): string {
  return n.toString(16).padStart(4, "0");
}

/**
 * A fake upstream ADB server speaking the smart-socket subset the device-slot
 * bridge uses (port of cliFakeADBUpstream in internal/cli/remote_test.go).
 * `shell:echo <text>` echoes text back, so a byte round trip through the
 * encrypted tunnel can be asserted end to end. `services` records every
 * service request it saw.
 */
export class FakeADBUpstream {
  readonly services: string[] = [];
  private server!: Server;
  port = 0;

  async start(): Promise<void> {
    this.server = createServer((c) => this.handle(c));
    await new Promise<void>((res) => this.server.listen(0, "127.0.0.1", () => res()));
    this.port = (this.server.address() as { port: number }).port;
  }

  stop(): Promise<void> {
    return new Promise((res) => this.server.close(() => res()));
  }

  private handle(c: Socket): void {
    let buf = Buffer.alloc(0);
    c.on("error", () => {});
    c.on("data", (d) => {
      buf = Buffer.concat([buf, d]);
      for (;;) {
        if (buf.length < 4) return;
        const n = parseInt(buf.subarray(0, 4).toString("ascii"), 16);
        if (!Number.isFinite(n) || buf.length < 4 + n) return;
        const req = buf.subarray(4, 4 + n).toString("utf8");
        buf = buf.subarray(4 + n);
        this.services.push(req);
        if (!this.respond(c, req)) {
          c.end();
          return;
        }
      }
    });
  }

  /** Returns true when the connection stays open for another request. */
  private respond(c: Socket, req: string): boolean {
    if (req.startsWith("host:tport:serial:")) {
      const b = Buffer.alloc(12);
      b.write("OKAY", 0, "ascii");
      b.writeBigUInt64LE(1n, 4);
      c.write(b);
      return true;
    }
    if (req.startsWith("host:transport:")) {
      c.write("OKAY");
      return true;
    }
    if (req === "host:features" || (req.startsWith("host-serial:") && req.endsWith(":features"))) {
      const data = "cmd,stat_v2,abb_exec";
      c.write("OKAY" + hex4(data.length) + data);
      return false;
    }
    if (req.startsWith("shell:echo ")) {
      c.write("OKAY" + req.slice("shell:echo ".length) + "\n");
      return false;
    }
    if (req === "reverse:list-forward") {
      c.write("OKAY" + hex4(0));
      return false;
    }
    const msg = "unsupported service: " + req;
    c.write("FAIL" + hex4(Buffer.byteLength(msg)) + msg);
    return false;
  }
}

// ------------------------------------------------------------------ CLI ----

export interface Actor {
  state: string;
  home: string;
  env: Record<string, string>;
}

export function newActor(prefix: string, extraEnv: Record<string, string> = {}): Actor {
  return {
    state: tempDir(`ds-${prefix}-st-`),
    home: tempDir(`ds-${prefix}-h-`),
    env: extraEnv,
  };
}

function actorEnv(a: Actor): NodeJS.ProcessEnv {
  return {
    PATH: process.env.PATH ?? "/usr/bin:/bin",
    HOME: a.home,
    DEVICE_SLOT_STATE_DIR: a.state,
    TMPDIR: "/tmp",
    ...a.env,
  };
}

export interface CLIResult {
  code: number;
  stdout: string;
  stderr: string;
  json: any;
}

export function runCLI(bin: string, a: Actor, args: string[], timeoutMs = 60_000): Promise<CLIResult> {
  return new Promise((res, rej) => {
    const p = spawn(bin, args, { cwd: a.home, env: actorEnv(a), stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    p.stdout.on("data", (d) => (stdout += d));
    p.stderr.on("data", (d) => (stderr += d));
    const t = setTimeout(() => p.kill("SIGKILL"), timeoutMs);
    p.on("error", rej);
    p.on("close", (code) => {
      clearTimeout(t);
      let json: any = null;
      try {
        json = JSON.parse(stdout);
      } catch {
        // not JSON (e.g. exec child output)
      }
      res({ code: code ?? -1, stdout, stderr, json });
    });
  });
}

export interface Provider {
  proc: ChildProcess;
  info: any;
  output: () => string;
  stop: () => Promise<void>;
}

/** Starts `device-slot provider serve` and waits for its first JSON envelope. */
export async function startProvider(bin: string, a: Actor, args: string[]): Promise<Provider> {
  const proc = spawn(bin, ["provider", "serve", ...args], {
    cwd: a.home,
    env: actorEnv(a),
    stdio: ["ignore", "pipe", "pipe"],
    detached: true,
  });
  let out = "";
  let err = "";
  proc.stderr!.on("data", (d) => (err += d));
  const stop = async () => {
    killTree(proc, "SIGTERM");
    if (await waitExit(proc, 10_000)) return;
    killTree(proc, "SIGKILL");
    await waitExit(proc, 10_000);
  };
  const started = new Promise<any>((res, rej) => {
    const t = setTimeout(() => rej(new Error(`provider serve printed nothing:\n${out}\n${err}`)), 30_000);
    proc.stdout!.on("data", (d) => {
      out += d;
      const nl = out.indexOf("\n");
      if (nl >= 0) {
        clearTimeout(t);
        try {
          res(JSON.parse(out.slice(0, nl)));
        } catch (e) {
          rej(new Error(`provider serve printed non-JSON: ${out}`));
        }
      }
    });
    proc.on("exit", (code) => {
      clearTimeout(t);
      rej(new Error(`provider serve exited ${code}:\n${out}\n${err}`));
    });
    proc.on("error", (e) => {
      clearTimeout(t);
      rej(new Error(`provider serve failed to start: ${e.message}`));
    });
  });
  let info: any;
  try {
    info = await started;
  } catch (e) {
    // No handle reaches the caller, so reap the process here before its
    // state dir is removed.
    await stop();
    throw e;
  }
  return { proc, info, output: () => out + err, stop };
}

export function readSession(a: Actor): { token: string; broker_url: string; principal: string } {
  return JSON.parse(readFileSync(join(a.state, "auth", "session.json"), "utf8"));
}

export async function poll<T>(fn: () => Promise<T | null | undefined | false>, timeoutMs = 15_000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() > deadline) throw new Error("poll timed out");
    await new Promise((r) => setTimeout(r, 100));
  }
}
