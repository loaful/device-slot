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

- **Material & surface architecture**: Neutral aluminum light/dark surfaces for `lendui` and `/open` (`color-scheme: light dark`, `--surface-bg` -> `--surface-card` -> `--surface-inset`, separated by 1 px hairlines rather than heavy drop shadows). Always-dark darkroom stage for `screenui` (`--stage-bg: #0b0c0e`, `--stage-chrome: #16171b`, translucent frosted status bar with `prefers-reduced-transparency` fallback).
- **Concentric geometry**: Outer sheets at `16px`, nested wells and cards at `10px`, controls at `8px`, status badges as pills (`999px`).
- **Color discipline**: One interactive accent (`--accent` / `--accent-fill`). Semantic colors (`ok`, `warn`, `danger`) appear exclusively on live status, safety warnings, lock badges, and destructive Stop/Release controls.
- **Zero-secret & cross-platform copy**: All three surfaces use platform-neutral wording (Android and iOS physical devices, emulators, and simulators) and never render secrets, raw iOS UDIDs beyond the owner's local picker, or external network assets.

## Structural Decisions Implemented

### 1. `lendui` TypeScript Migration & Workbench Architecture
- Migrated `internal/lendui` from hand-edited JS and a pre-compressed `bundle.gz` to strict TypeScript under `tests/screen-browser/src/lend/` (`types.ts`, `copy.ts`, `format.ts`, `app.ts`, `index.html`, `app.css`), bundled via `tests/screen-browser/scripts/build-embed.mjs` with a SHA-256 `sources.json` manifest enforced by `internal/lendui/assets_test.go`.
- **Pending view**: Two-column hardware approval workbench (`minmax(0, 1.02fr) minmax(0, 1fr)` with hairline vertical divider; single column `<= 900px`). Left column anchors the request dossier with an inset fingerprint plate (`code.fp`) and hairline `<dl>` metadata; right column holds the device picker grouped in four deterministic buckets (`Android · physical`, `Android · emulator`, `iOS · physical`, `iOS · simulator`), inline vector silhouettes (phone vs. simulator frame), filter chip (`All devices` vs. `Filtered: ...`), per-device status badges (`Ready`, `Boots on Grant`, `CLI only` with setup hint, `Locked (virtual_device_exclusive)`), reserved consent/virtual-loopback notice container, and action bar with primary Grant button above the `1440x900` fold.
- **Active view**: Header row places live status + device identity opposite `#btn-stop` (`立即停止借出` / `Stop lending now`). Roving `tabindex` on `#lang-switch` makes `#btn-stop` reachable in 2 Tab stops from the top of the document with zero confirmation dialog. Below the header: tabular countdown card with `transform: scaleX()` progress rail, live zero-secret telemetry pills (link path/epoch/RTT, keep-awake state, WDA state when applicable), and granted capability chips (`ADB` / `iOS CLI`, `Live screen`, `Touch & keys`, `Read-only info`).

### 2. `screenui` Darkroom Stage Architecture
- Rebuilt `tests/screen-browser/src/ui/index.html` and `app.css` around a `100dvh` safe-area-aware grid: `48px` fixed frosted status bar (`#status-bar`), darkroom canvas stage (`#stage`), and `200px` right hardware rail (`>= 768px`) that folds into an auto-height bottom dock (`< 768px`) while keeping `#stage >= 240x200` on every viewport including `844x390` landscape phones.
- Moved `#notice` to an in-stage floating HUD pill (`.stage-hud`) so transient messages never shift `#stage`, and placed `#view-only-panel` inside `#rail` so switching between `interact` and `view` rights preserves `#stage` dimensions.

### 3. `/open` Cross-Platform Role Gate
- Inlined shared light/dark tokens into `internal/broker/openpage.html` and regenerated `deploy/cf-broker/src/openpage.ts` while keeping `validV2PageLocation` and `approvalLink` byte-identical to `main`.
- Updated owner/caller role cards to cover Android and iOS devices/simulators, added a non-secret `#copy-cmd` button that copies only `device-slot lend accept` (never the invitation URL or `#v=2` fragment), and kept zero external URLs or em-dashes.

## Pass 1 Captures

| Surface | Light (`1440x900`) | Dark (`1440x900`) |
| --- | --- | --- |
| `lendui` pending | ![lendui pending light](./screenshots/pass1-2/lendui-pending-light-1440x900.png) | ![lendui pending dark](./screenshots/pass1-2/lendui-pending-dark-1440x900.png) |
| `lendui` active | ![lendui active light](./screenshots/pass1-2/lendui-active-light-1440x900.png) | ![lendui active dark](./screenshots/pass1-2/lendui-active-dark-1440x900.png) |
| `/open` ready | ![open ready light](./screenshots/pass1-2/open-ready-light-1440x900.png) | ![open ready dark](./screenshots/pass1-2/open-ready-dark-1440x900.png) |
| `screenui` live | ![screenui live 1440x900](./screenshots/pass1-2/screenui-live-1440x900.png) | *(Always-dark darkroom stage)* |
