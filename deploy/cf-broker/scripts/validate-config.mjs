// Validates wrangler.toml by bundling the Worker exactly as `wrangler deploy`
// would, without credentials or network (`--dry-run`), into a temp dir.
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const outdir = mkdtempSync(join(tmpdir(), "cf-broker-dryrun-"));
try {
  const r = spawnSync("npx", ["wrangler", "deploy", "--dry-run", "--outdir", outdir], {
    stdio: "inherit",
    env: { ...process.env, WRANGLER_SEND_METRICS: "false" },
  });
  process.exitCode = r.status ?? 1;
} finally {
  rmSync(outdir, { recursive: true, force: true });
}
