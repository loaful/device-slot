// Builds the embedded screen WebUI assets for internal/screenui from the single
// TypeScript frontend source in src/ and records a source manifest that the
// pure-Go drift test (internal/screenui TestEmbeddedAssetsMatchSources) checks
// without Node. Output is deterministic: same sources + same lockfile -> same
// bytes, so `npm run build && git diff --exit-code` proves zero drift.
import { build } from "esbuild";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const pkgDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const repoRoot = path.resolve(pkgDir, "..", "..");
const outDir = path.join(repoRoot, "internal", "screenui", "assets");

const rel = (abs) => path.relative(repoRoot, abs).split(path.sep).join("/");
const sha256 = (buf) => crypto.createHash("sha256").update(buf).digest("hex");

const result = await build({
  absWorkingDir: pkgDir,
  entryPoints: ["src/consumer.ts"],
  bundle: true,
  format: "esm",
  target: "es2022",
  platform: "browser",
  minify: true,
  sourcemap: false,
  charset: "utf8",
  write: false,
  metafile: true,
  logLevel: "warning",
  // Pin the TypeScript options esbuild honours here instead of discovering
  // tsconfig.json, so every input that shapes app.js is in this hashed
  // script or in the manifest below (paths/baseUrl in a tsconfig would
  // otherwise change resolution without changing any hashed file).
  tsconfigRaw: { compilerOptions: { useDefineForClassFields: true } },
});
if (result.outputFiles.length !== 1) {
  throw new Error(`expected exactly one esbuild output, got ${result.outputFiles.length}`);
}

const outputs = new Map([
  ["app.js", Buffer.from(result.outputFiles[0].contents)],
  ["index.html", fs.readFileSync(path.join(pkgDir, "src", "ui", "index.html"))],
  ["app.css", fs.readFileSync(path.join(pkgDir, "src", "ui", "app.css"))],
]);

// Repository-owned inputs: every bundled file outside node_modules, the HTML
// and CSS shell, the package manifest and lockfile (resolution fields and the
// pinned esbuild/decoder versions), and this script.
const inputPaths = new Set(
  Object.keys(result.metafile.inputs)
    .filter((p) => !p.split("/").includes("node_modules"))
    .map((p) => rel(path.resolve(pkgDir, p))),
);
for (const p of ["src/ui/index.html", "src/ui/app.css", "package.json", "package-lock.json", "scripts/build-embed.mjs"]) {
  inputPaths.add(rel(path.join(pkgDir, p)));
}

const manifest = { generator: rel(fileURLToPath(import.meta.url)), inputs: {}, outputs: {} };
for (const p of [...inputPaths].sort()) {
  manifest.inputs[p] = sha256(fs.readFileSync(path.join(repoRoot, p)));
}
fs.mkdirSync(outDir, { recursive: true });
for (const name of [...outputs.keys()].sort()) {
  const buf = outputs.get(name);
  fs.writeFileSync(path.join(outDir, name), buf);
  manifest.outputs[rel(path.join(outDir, name))] = sha256(buf);
}
fs.writeFileSync(path.join(outDir, "sources.json"), JSON.stringify(manifest, null, 2) + "\n");
console.log(`screenui assets: app.js ${outputs.get("app.js").length} bytes -> ${rel(outDir)}`);
