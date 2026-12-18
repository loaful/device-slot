// Builds the embedded WebUI assets for internal/screenui and internal/lendui
// from the single TypeScript/HTML/CSS sources under tests/screen-browser/src/,
// copies the shared tokens.css into both bundles, records sources.json
// manifests checked by pure-Go drift tests without Node, and splices the exact
// shared tokens.css block into internal/broker/openpage.html.
// Output is deterministic: same sources + same lockfile -> same bytes.
import { build } from "esbuild";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const pkgDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const repoRoot = path.resolve(pkgDir, "..", "..");
const tokensPath = path.join(pkgDir, "src", "ui", "tokens.css");
const tokensBytes = fs.readFileSync(tokensPath);

const rel = (abs) => path.relative(repoRoot, abs).split(path.sep).join("/");
const sha256 = (buf) => crypto.createHash("sha256").update(buf).digest("hex");

async function buildBundle({
  label,
  entryPoint,
  format,
  minify,
  outDir,
  htmlSource,
  cssSource,
  extraInputs = [],
}) {
  const result = await build({
    absWorkingDir: pkgDir,
    entryPoints: [entryPoint],
    bundle: true,
    format,
    target: "es2022",
    platform: "browser",
    minify,
    sourcemap: false,
    charset: "utf8",
    write: false,
    metafile: true,
    logLevel: "warning",
    // Pin the TypeScript options esbuild honours here instead of discovering
    // tsconfig.json, so every input that shapes app.js is in this hashed
    // script or in the manifest below.
    tsconfigRaw: { compilerOptions: { useDefineForClassFields: true } },
  });
  if (result.outputFiles.length !== 1) {
    throw new Error(`${label}: expected exactly one esbuild output, got ${result.outputFiles.length}`);
  }

  const outputs = new Map([
    ["app.js", Buffer.from(result.outputFiles[0].contents)],
    ["index.html", fs.readFileSync(path.join(pkgDir, htmlSource))],
    ["app.css", fs.readFileSync(path.join(pkgDir, cssSource))],
    ["tokens.css", tokensBytes],
  ]);

  const inputPaths = new Set(
    Object.keys(result.metafile.inputs)
      .filter((p) => !p.split("/").includes("node_modules"))
      .map((p) => rel(path.resolve(pkgDir, p))),
  );
  for (const p of [
    htmlSource,
    cssSource,
    "src/ui/tokens.css",
    ...extraInputs,
    "package.json",
    "package-lock.json",
    "scripts/build-embed.mjs",
  ]) {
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
  console.log(`${label} assets: app.js ${outputs.get("app.js").length} bytes -> ${rel(outDir)}`);
}

function syncOpenPageTokens() {
  const openPagePath = path.join(repoRoot, "internal", "broker", "openpage.html");
  const beginMarker = "/* BEGIN SHARED TOKENS */";
  const endMarker = "/* END SHARED TOKENS */";
  const html = fs.readFileSync(openPagePath, "utf8");
  const startIdx = html.indexOf(beginMarker);
  const endIdx = html.indexOf(endMarker);
  if (startIdx < 0 || endIdx < 0 || endIdx < startIdx) {
    throw new Error(`internal/broker/openpage.html is missing ${beginMarker} .. ${endMarker} markers`);
  }
  const tokensText = tokensBytes.toString("utf8").replace(/\r?\n$/, "");
  const updated =
    html.slice(0, startIdx + beginMarker.length) +
    "\n" +
    tokensText +
    "\n" +
    html.slice(endIdx);
  if (updated !== html) {
    fs.writeFileSync(openPagePath, updated, "utf8");
    console.log(`broker openpage: inlined shared tokens.css (${tokensBytes.length} bytes) -> ${rel(openPagePath)}`);
  }
}

await buildBundle({
  label: "screenui",
  entryPoint: "src/consumer.ts",
  format: "esm",
  minify: true,
  outDir: path.join(repoRoot, "internal", "screenui", "assets"),
  htmlSource: "src/ui/index.html",
  cssSource: "src/ui/app.css",
  extraInputs: ["src/types.ts"],
});

await buildBundle({
  label: "lendui",
  entryPoint: "src/lend/app.ts",
  format: "iife",
  minify: false,
  outDir: path.join(repoRoot, "internal", "lendui", "assets"),
  htmlSource: "src/lend/index.html",
  cssSource: "src/lend/app.css",
  extraInputs: ["src/lend/types.ts"],
});

syncOpenPageTokens();
