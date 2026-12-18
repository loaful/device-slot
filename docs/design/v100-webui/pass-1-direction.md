# Pass 1: Product Direction & Visual Grammar

- **Skills loaded**:
  - `interface-design` (`~/.agents/resources/skills/vendor/shared/Dammyjay93/interface-design/.claude/skills/interface-design/SKILL.md`)
  - `apple-design` (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/apple-design/SKILL.md`)
- **Surfaces**: `lendui`, `screenui`, `/open`

## Domain Exploration

`device-slot` is an engineering hardware bench for sharing physical and virtual Android and iOS devices over mutually authenticated, revocable sessions. Every browser surface serves a short, high-consequence operator moment rather than marketing or browsing:

- **`lendui`** is a hardware security approval sheet and live revocation panel. The owner compares an out-of-band key fingerprint (`C`), verifies which physical phone or simulator they are about to expose, confirms requested rights and deadline, and during an active lease needs one unambiguous emergency stop (`#btn-stop`) reachable within `<= 2` Tab stops without modal confirmation.
- **`screenui`** is a calibrated darkroom hardware monitor for a live Android or iOS display. The device framebuffer is the primary object; chrome must stay dark, quiet, fixed-height, and out of the video frame so color, motion, and touch/click coordinates stay faithful regardless of host OS appearance.
- **`/open`** is a zero-secret pre-flight role gate. It must stop callers from accidentally launching the owner's local app, confirm cross-platform Android/iOS support, preserve the exact `device-slot://lend/v2` URI launch path, and give owners a one-click non-secret CLI fallback (`device-slot lend accept`).

## Aesthetic Direction

- **Material & surface architecture**: Neutral aluminum light/dark surfaces for `lendui` and `/open` (`color-scheme: light dark`, single-source dark base on `:root` with forced `<html data-theme="dark">` for `screenui` and `@media (prefers-color-scheme: light)` for non-darkroom surfaces). Zero nested bordered cards and zero left-border vertical accent stripes (`inset Npx 0 0` banned by conformance test). Always-dark darkroom stage for `screenui` (`--stage-bg: #0b0c0e`, `--stage-chrome: #16171b`, frosted translucent header with `prefers-reduced-transparency` fallback).
- **Concentric geometry**: Outer sheets at `16px`, nested wells and plates at `10px`, controls at `8px`, status indicators as pills (`999px`).
- **Color discipline**: One interactive accent (`--accent` / `--accent-fill`). Semantic colors (`ok`, `warn`, `danger`) appear exclusively on live status dots, subtle translucent badges, safety warnings, lock indicators, and destructive Stop/Release controls.
- **Zero-secret & cross-platform copy**: All three surfaces use platform-neutral device wording (Android and iOS physical devices, emulators, and simulators) and never render secrets, raw iOS UDIDs beyond the owner's local picker, or external network assets.

## Structural Decisions Implemented

### 1. `lendui` Ground-Up Split-Pane Hardware Workbench & TypeScript Migration
- Migrated `internal/lendui` from hand-edited JS and a pre-compressed `bundle.gz` to strict TypeScript under `tests/screen-browser/src/lend/` (`types.ts`, `copy.ts`, `format.ts`, `app.ts`, `index.html`, `app.css`), bundled via `tests/screen-browser/scripts/build-embed.mjs` with a SHA-256 `sources.json` manifest enforced by `internal/lendui/assets_test.go`.
- **Unified header & quiet phase rail**: Replaced the dual white topbar + 4-circle wizard banner with a single integrated header pairing brand mark, quiet inline dot-and-label phase rail (`连接中 / 核对并选设备 / 借出中 / 已结束`), and segmented language switch.
- **Pending view**: Full split-pane macOS hardware workbench inside one elevated frame — recessed matte aluminum dossier pane on the left (`--surface-inset`) anchoring an elevated pure-surface fingerprint serial plate (`code.fp`) and hairline `<dl>` spec table; pure elevated device bench on the right (`--surface-card`) with live ready count (`4/5 台就绪`), filter chip, ghost refresh action with inline SVG icon, and flat macOS Settings-style selectable rows grouped in four deterministic buckets (`Android · physical`, `Android · emulator`, `iOS · physical`, `iOS · simulator`). Each row pairs a `32×32` machined hardware icon tile with an inline `6px` status dot (Ready, Boots on Grant, CLI only, Locked), zero nested card borders, and zero left vertical stripes. The bottom decision dock puts the primary Grant CTA first above quiet Cancel / subtle Deny actions, with initial focus on `#view-pending` (`tabindex="-1"`) so Cancel never steals visual salience.
- **Active view**: Centered precision live console (`max-width: 46rem`) pairing live status dot, deduplicated device title, and WDA-gated capability chips opposite `#btn-stop` (`立即停止借出`, reachable within `<= 2` Tab stops, zero modal). Below: machined `2.25rem` tabular countdown deck with `transform: scaleX()` progress rail, concise glanceable telemetry pills, and full hairline audit table.

### 2. `screenui` Calibrated Darkroom Monitor & Tactile Hardware Deck
- Rebuilt `tests/screen-browser/src/ui/index.html` and `app.css` around `<html data-theme="dark">` (zero palette shadowing) and a `100dvh` safe-area-aware grid: `48px` fixed frosted status bar (`#status-bar`) with subtle dot-lit `Live` badge and soft-danger `Release lease` control, darkroom canvas stage (`#stage`) with subtle framed bezel rim, and `200px` right tactile hardware deck (`>= 768px`, bottom dock `< 768px`) grouping uniform `1.5px`-stroke inline SVG keycaps (`Navigation` 3-key bar, `Hardware` 2-column volume rocker + wide Power key, `Text Input` + `Send`, and `Diagnostics` disclosure with rotating SVG chevron and reserved narrow-viewport `Rights`/`Link` rows).
- Moved `#notice` to an in-stage floating HUD pill (`.stage-hud`) so transient messages never shift `#stage`, and placed `#view-only-panel` inside `#rail` so switching between `interact` and `view` rights preserves `#stage` dimensions.

### 3. `/open` Minimalist Editorial Role Gate
- Inlined shared light/dark tokens into `internal/broker/openpage.html` and regenerated `deploy/cf-broker/src/openpage.ts` while keeping `validV2PageLocation` and `approvalLink` byte-identical to `main`.
- Replaced the legacy heavy topbar and two bordered stripe cards with a transparent floating header, centered architectural card, machined phone emblem, single unified 2-column split role plate (soft accent wash for `Device owner` vs. quiet neutral for `Caller`), full-width primary CTA, and a recessed `$ device-slot lend accept` terminal bar with fixed-width async-safe `#copy-cmd` (updates to Copied only after `navigator.clipboard.writeText` resolves; zero unhandled rejections).

## Pass 1 Captures

| Surface | Light (`1440x900`) | Dark (`1440x900`) |
| --- | --- | --- |
| `lendui` pending | ![lendui pending light](./screenshots/pass1-2/lendui-pending-light-1440x900.png) | ![lendui pending dark](./screenshots/pass1-2/lendui-pending-dark-1440x900.png) |
| `lendui` active | ![lendui active light](./screenshots/pass1-2/lendui-active-light-1440x900.png) | ![lendui active dark](./screenshots/pass1-2/lendui-active-dark-1440x900.png) |
| `/open` ready | ![open ready light](./screenshots/pass1-2/open-ready-light-1440x900.png) | ![open ready dark](./screenshots/pass1-2/open-ready-dark-1440x900.png) |
| `screenui` live | ![screenui live 1440x900](./screenshots/pass1-2/screenui-live-1440x900.png) | *(Always-dark darkroom stage)* |
