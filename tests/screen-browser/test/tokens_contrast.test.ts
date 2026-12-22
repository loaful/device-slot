import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const PKG_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..", "..");
const TOKENS_PATH = path.join(PKG_DIR, "src", "ui", "tokens.css");

interface RGB {
  r: number;
  g: number;
  b: number;
}

function parseHex(hex: string): RGB {
  const clean = hex.trim();
  assert.match(clean, /^#[0-9a-fA-F]{6}$/, `expected 6-digit hex color, got ${hex}`);
  const n = Number.parseInt(clean.slice(1), 16);
  return { r: (n >> 16) & 255, g: (n >> 8) & 255, b: n & 255 };
}

function relativeLuminance({ r, g, b }: RGB): number {
  const channel = (v: number): number => {
    const s = v / 255;
    return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
  };
  return 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b);
}

function contrastRatio(fgHex: string, bgHex: string): number {
  const l1 = relativeLuminance(parseHex(fgHex));
  const l2 = relativeLuminance(parseHex(bgHex));
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

function extractVars(cssBlock: string): Map<string, string> {
  const out = new Map<string, string>();
  const re = /(--[a-z0-9-]+)\s*:\s*([^;]+);/gi;
  let m: RegExpExecArray | null;
  while ((m = re.exec(cssBlock)) !== null) {
    out.set(m[1]!, m[2]!.trim());
  }
  return out;
}

const DARK_ROOT = ':root:not([data-theme="light"])';

function parseTokenThemes(css: string): { light: Map<string, string>; dark: Map<string, string> } {
  const clean = css.replace(/\/\*[\s\S]*?\*\//g, "");
  const darkMatch = /@media\s*\(\s*prefers-color-scheme\s*:\s*dark\s*\)\s*\{([\s\S]*?)\n\}/.exec(clean);
  assert.ok(darkMatch, "tokens.css must declare @media (prefers-color-scheme: dark)");
  assert.ok(darkMatch[1]!.trim().startsWith(DARK_ROOT), "dark values must not reach a page pinned to light");
  const light = extractVars(clean.replace(/@media[\s\S]*?\n\}/g, ""));
  const dark = new Map(light);
  for (const [k, v] of extractVars(darkMatch[1]!)) {
    assert.ok(light.has(k), `${k} exists only in dark`);
    dark.set(k, v);
  }
  return { light, dark };
}

test("tokens.css declares the shared tokens with zero external URLs or em-dashes", () => {
  const css = fs.readFileSync(TOKENS_PATH, "utf8");
  assert.ok(css.includes("color-scheme: light dark;"), "missing color-scheme: light dark");
  assert.ok(!css.includes("—"), "tokens.css must not contain em-dash");
  assert.ok(!/(url\(|@import|https?:|src\s*=|action\s*=)/i.test(css), "tokens.css must not reference external resources");
  assert.ok(!/transition\s*:\s*all/i.test(css), "tokens.css must not declare transition: all");

  const { light, dark } = parseTokenThemes(css);
  const required = [
    "--surface-bg",
    "--surface-card",
    "--surface-inset",
    "--text-primary",
    "--text-secondary",
    "--text-muted",
    "--border-hairline",
    "--accent",
    "--status-ok",
    "--status-warn",
    "--status-danger",
    "--font-sans",
    "--font-mono",
    "--space-8",
    "--radius-outer",
    "--radius-inner",
    "--radius-control",
    "--shadow-card",
    "--shadow-device",
    "--border-control",
    "--focus-ring",
    "--ease-out",
  ];
  for (const tok of required) {
    assert.ok(light.has(tok), `light theme missing ${tok}`);
    assert.ok(dark.has(tok), `dark theme missing ${tok}`);
  }
});

test("every text/surface pair in tokens.css meets WCAG AA (4.5:1 body, 3:1 UI)", () => {
  const css = fs.readFileSync(TOKENS_PATH, "utf8");
  const { light, dark } = parseTokenThemes(css);

  const checkTheme = (name: string, vars: Map<string, string>) => {
    const get = (k: string): string => {
      const v = vars.get(k);
      assert.ok(v, `${name} missing ${k}`);
      return v;
    };

    const bodyPairs: Array<[string, string]> = [
      // Core text on all neutral surfaces
      ["--text-primary", "--surface-bg"],
      ["--text-primary", "--surface-card"],
      ["--text-primary", "--surface-inset"],
      ["--text-primary", "--surface-hover"],
      ["--text-secondary", "--surface-bg"],
      ["--text-secondary", "--surface-card"],
      ["--text-secondary", "--surface-inset"],
      ["--text-secondary", "--surface-disabled"],
      ["--text-muted", "--surface-bg"],
      ["--text-muted", "--surface-card"],
      ["--text-muted", "--surface-inset"],
      // Primary & destructive buttons
      ["--accent-ink", "--accent-fill"],
      ["--accent-ink", "--accent-hover"],
      ["--status-danger-ink", "--status-danger-fill"],
      ["--status-danger-ink", "--status-danger-hover"],
      // Accent & status text on neutral + tinted surfaces
      ["--accent-text", "--surface-bg"],
      ["--accent-text", "--surface-card"],
      ["--accent-text", "--surface-inset"],
      ["--accent-text", "--accent-surface"],
      ["--status-ok-text", "--surface-bg"],
      ["--status-ok-text", "--surface-card"],
      ["--status-ok-text", "--surface-inset"],
      ["--status-warn-text", "--surface-bg"],
      ["--status-warn-text", "--surface-card"],
      ["--status-warn-text", "--surface-inset"],
      ["--status-warn-text", "--status-warn-surface"],
      ["--status-danger-text", "--surface-bg"],
      ["--status-danger-text", "--surface-card"],
      ["--status-danger-text", "--surface-inset"],
      ["--status-danger-text", "--status-danger-surface"],
      ["--text-primary", "--accent-surface"],
      ["--text-secondary", "--accent-surface"],
    ];

    for (const [fg, bg] of bodyPairs) {
      const ratio = contrastRatio(get(fg), get(bg));
      assert.ok(
        ratio >= 4.5,
        `${name} body contrast FAIL: ${fg}(${get(fg)}) on ${bg}(${get(bg)}) = ${ratio.toFixed(2)}:1 (need >= 4.5:1)`,
      );
    }

    // UI / non-text focus & status indicators against primary surfaces (>= 3.0:1)
    const uiPairs: Array<[string, string]> = [
      ["--accent", "--surface-bg"],
      ["--accent", "--surface-card"],
      ["--accent", "--surface-inset"],
      ["--border-control", "--surface-card"],
      ["--status-ok", "--surface-bg"],
      ["--status-ok", "--surface-card"],
      ["--status-warn", "--surface-card"],
      ["--status-danger", "--surface-card"],
    ];
    for (const [fg, bg] of uiPairs) {
      const ratio = contrastRatio(get(fg), get(bg));
      assert.ok(
        ratio >= 3.0,
        `${name} UI contrast FAIL: ${fg}(${get(fg)}) on ${bg}(${get(bg)}) = ${ratio.toFixed(2)}:1 (need >= 3.0:1)`,
      );
    }
  };

  checkTheme("light", light);
  checkTheme("dark", dark);

});

test("every page takes its palette from the shared tokens, uses only declared ones, and animates only transform/opacity", () => {
  const screenCSS = fs.readFileSync(path.join(PKG_DIR, "src", "ui", "app.css"), "utf8");
  const lendCSS = fs.readFileSync(path.join(PKG_DIR, "src", "lend", "app.css"), "utf8");
  const openHTML = fs.readFileSync(path.join(PKG_DIR, "..", "..", "internal", "broker", "openpage.html"), "utf8");

  // S1-1: a page's own CSS must never shadow a palette token, nor use one that does not exist.
  const tokensCSS = fs.readFileSync(TOKENS_PATH, "utf8");
  const pageHTML = fs.readFileSync(path.join(PKG_DIR, "src", "ui", "index.html"), "utf8");
  assert.match(pageHTML, /<html[^>]*\sdata-theme="light"/, "the preview page must stay light in a dark OS");
  const openOwn = openHTML.replace(tokensCSS, "");
  assert.notEqual(openOwn, openHTML, "openpage.html must carry tokens.css verbatim");
  for (const [label, css] of [
    ["screenui/app.css", screenCSS],
    ["lendui/app.css", lendCSS],
    ["broker/openpage.html", openOwn],
  ] as const) {
    assert.doesNotMatch(css, /--(?:surface|text|border|accent|status)-[a-z-]+\s*:/i, `${label}: must not redeclare a palette token`);
    const declared = new Set([...(tokensCSS + css).matchAll(/(--[a-z0-9-]+)\s*:/gi)].map((m) => m[1]!));
    const runtime = new Set(["--frame-w", "--frame-h"]);
    const missing = [...css.matchAll(/var\((--[a-z0-9-]+)/gi)].map((m) => m[1]!).filter((v) => !declared.has(v) && !runtime.has(v));
    assert.deepEqual([...new Set(missing)], [], `${label}: uses tokens nobody declares`);
  }

  // Anti-slop guard: never use inset left-border vertical accent stripes on rounded cards.
  for (const [label, css] of [
    ["screenui/app.css", screenCSS],
    ["lendui/app.css", lendCSS],
    ["broker/openpage.html", openHTML],
  ] as const) {
    assert.doesNotMatch(
      css,
      /inset\s+[1-9]\d*px\s+0\s+0/i,
      `${label}: must not use left-border vertical accent stripes`,
    );
  }

  // S1-9: every CSS transition across all three surfaces may animate only transform or opacity.
  for (const [label, css] of [
    ["screenui/app.css", screenCSS],
    ["lendui/app.css", lendCSS],
    ["broker/openpage.html", openHTML],
  ] as const) {
    for (const m of css.matchAll(/transition\s*:\s*([^;{}]+)/gi)) {
      const raw = m[1]!.trim();
      for (const part of raw.split(",")) {
        const prop = part.trim().split(/\s+/)[0]?.toLowerCase() ?? "";
        assert.ok(
          prop === "transform" || prop === "opacity" || prop === "none",
          `${label}: transition property "${prop}" violates §9.2 transform/opacity-only rule (${raw})`,
        );
      }
    }
  }
});
