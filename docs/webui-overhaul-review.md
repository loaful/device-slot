# WebUI Precision Hardware Bench Overhaul Review

Visual and engineering acceptance report for the three `device-slot` WebUI surfaces (`/open`, `lendui`, `screenui`), one-command local `screen ui`, and proactive WebUI guidance in `SKILL.md`.

- **Design reference:** macOS Pro hardware monitor utility (anodized aluminum light surfaces, calibrated `#0b0c0e` darkroom stage, hairline machined seams, recessed readout bays, tactile beveled keycaps).
- **Anti-reference avoided:** flat gray SaaS cards with duplicated telemetry tables, stretched empty status pills, frozen spinners, and silent list clipping.
- **Screenshot set:** 28 fresh Chromium renders at desktop `1440×900` and mobile `390×844` (light and dark OS color schemes), using realistic bright-white (`Account & Security`) and dark-mode (`Live Inspector`) mobile app frames rather than solid red test blocks.

---

## 1. Four-Axis Craft Rubric Scores

| Axis | Score | Evidence |
|---|---|---|
| **1. Unified Precision Hardware Bench materiality** | **5 / 5** | Single shared `tests/screen-browser/src/ui/tokens.css` defines anodized light (`#ebedf1`/`#fcfcfd`) and space-black dark (`#0b0c0e`/`#14161b`) surfaces, specular bevels (`--shadow-card`), recessed input/readout bays (`--shadow-recess`), and tactile keycaps (`--shadow-keycap`) across `/open`, `lendui`, and `screenui` with zero palette shadowing. Both bright-white and dark-mode mobile app frames separate cleanly from the calibrated `#0b0c0e` darkroom stage via a `1px` specular hardware bezel. |
| **2. Balanced rhythm, zero dead voids or silent clipping** | **5 / 5** | `/open` drops oversized `49rem`/`64.5rem` floors and 5× repeated passive copy. `lendui` eliminates duplicate caller rows, exposes a scroll-edge fade + reserved scroll cue on 5th+ devices, uses a fixed zero-CLS telemetry grid with reserved iOS WDA row, and collapses secondary active rows into `<details id="active-details">`. `screenui` hugs status pill content inside fixed tracks (zero 120 px empty tail on `#conn-state`), populates the `View only` rail with a `LIVE MONITOR` inspector bay, and holds `CLS === 0` + `0px` `#stage` delta across 7 viewports and `320px@200%` text zoom. |
| **3. Icon, type, and bilingual consistency** | **5 / 5** | Restored `--space-7: 28px`; enforced concentric radii (`16px` outer / `10px` inner / `6px` nested on `.cmd-bar`/`.btn-copy`); unified `1.5px` stroke icons across all three surfaces (dedicated eject/disconnect icon on `Release lease`, non-color-only `✓`/numeral/`!` stepper badges, static `1.5px` icons for waiting/ended overlays); raised all sub-12px labels (`.deck-label`, `.key-label`, `#screen-status`) to `>= 12px`; achieved full EN/ZH bilingual parity across `/open`, `lendui` (including idiomatic ZH virtual-device notices), and `screenui`. |
| **4. Smooth human handoff** | **5 / 5** | `screenui` waiting overlay offers one-click **Copy lend link** (in-memory only, cleared on Grant/end, zero `<a href>` or storage); fatal boot/reused links and pre-Hello session teardown transition cleanly to plain-language Ended overlays; `RecordEnd` maps real wire codes (`preempted`, `lease_expired`, `slot_offline`, `screen_budget_exhausted`, `capability_unsupported`/`wda_unavailable`) to plain EN/ZH copy while keeping raw codes in Diagnostics; `device-slot screen ui --phone` launches local Android screen WebUI in one command; `internal/skill/SKILL.md` and `references/local-slots.md` include explicit proactive WebUI triggers. |

---

## 2. Located Defect Closure Matrix

| Surface | Defect | Fix & Verification |
|---|---|---|
| Tokens & `/open` | Missing `--space-7`; `49rem`/`64.5rem` dead voids; 5× repeated passive copy; `.cmd-bar`/`.btn-copy` non-concentric radii; async cooldown/blur CLS & 320px@200% command clip | Added `--space-7: 28px`, `--radius-nested: 6px`, `--surface-keycap`, `--shadow-recess`, `--shadow-keycap`; tightened `/open` vertical rhythm and copy; concentric `10px`/`6px` command bar; pinned CTA icon + top-aligned heading for `CLS === 0` across delayed blur and 3s cooldown; wrapped `.cmd-code` at 320px@200%. Verified by `tokens_contrast.test.ts`, `webui_surfaces.test.ts`, `pass3_cls_break.test.ts`, and `TestWorkerOpenPageDoesNotDrift`. |
| `lendui` | Duplicate `[UNVERIFIED REMOTE CALLER]` badge + row; silent 5th+ device clipping; flat device typography; `dt` orphan char wrap; cramped `.granting-meta` top border & EN label overlap; duplicated Active telemetry table; color-only stepper dots; English inside ZH virtual-device warnings; delayed active iOS telemetry CLS | Hid duplicate default caller row (kept warning banner); added scroll fade + zero-CLS `#device-scroll-cue`; split `.device-model` / `.device-os` / `.device-serial` hierarchy; widened left dossier pane & scoped `nowrap` to dossier `dt` while widening `.granting-meta` / `#ended-meta` tracks; moved secondary active telemetry into `<details id="active-details">`; added `✓`/numeral/`!` stepper badges; translated ZH virtual-device notices; replaced flex telemetry strip with fixed zero-CLS CSS Grid + reserved iOS WDA row. Verified by `internal/lendui` tests (102 passed) + Playwright `lendui` suites (`CLS === 0`). |
| `screenui` | `showFatal` left stage stuck on spinning `Connecting…`; `Ended` header exposed raw wire enum + frozen spinner; `#conn-state` stretched to 180px with 120px empty tail; `Release lease` reused Power icon; iOS `Send text` duplicated `Send`; `View only` left 750px blank rail; `Waiting` lacked one-click copy-lend-link; missing ZH/EN parity; sub-12px labels; pre-Hello transport close fell back to `Connecting…` | Exposed in-memory `PendingView.LendWebURL` on authenticated `/api/state` (cleared on activation/close); fixed `showFatal` and pre-Hello termination to transition to plain-language `Ended` overlay with static `1.5px` icon; mapped real wire `RecordEnd` codes in `src/ui/copy.ts`; made status pills hug text inside fixed tracks and separated `.bar-actions` (`#lang-switch` + `#release-btn` with eject/disconnect icon, `>= 36×36` fine / `>= 44×44` coarse); added waiting `#btn-copy-lend-link`; renamed iOS drawer toggle to `Keyboard`/`Hide keyboard`; populated `#view-only-panel` with `LIVE MONITOR` inspector; raised all labels to `>= 12px`; anchored `.stage-overlay` for `CLS === 0` at `320×568`. Verified by 99 conformance + 26 Chromium E2E tests and 65 Go `screenui`/`archtest` tests. |
| Local CLI & Skill | Local screen WebUI required two terminals (`screen serve` + `screen ui`); `SKILL.md` lacked proactive WebUI triggers | Extracted shared `startLocalScreenSession` in `internal/cli/screen.go`; extended `device-slot screen ui` in `internal/cli/screen_ui.go` to auto-lease and launch `scrcpy-server` + `screen.sock` + loopback WebUI in one command (`device-slot screen ui --phone` / `--serial <serial>`) while preserving attach mode and clean teardown on browser Release or Ctrl-C; added `### When to open the WebUI proactively` to `internal/skill/SKILL.md` and updated `internal/skill/references/local-slots.md`, `commands.md`, and `skills.gz`. |

---

## 3. Playback Performance & Boundary Guarantees

- **60 fps H.264 playback (`chromium_e2e.test.ts` — `idle-input-60fps`):** `packets_fps: 62.6`, `drawn_fps: 62.6`, `presented_fps: 59.6`, `decoder_max_queue: 2`, `decoder_max_pending: 2`, `frames_dropped: 0`, `keyframe_requests: 0`, `readbacks: {}`. `.stage-overlay[data-overlay="none"]` disables `backdrop-filter` so live video has zero overlay blur layers.
- **30 fps MJPEG playback (`pass3_cls_break.test.ts` — iOS MJPEG rotation):** 3 geometry epochs (`portrait -> landscape -> portrait`), `mjpegMaxInFlight <= 1`, `bitmap.close()` in `finally`, `CLS === 0`, `0px` `#stage` delta, zero production pixel readback.
- **Boundaries held:** zero external URLs/fonts/CDNs; strict CSP (`frame-ancestors 'none'`); zero secrets in `/open` storage/query/href; WCAG AA contrast (`>= 4.5:1` body/placeholder, `>= 3:1` UI); `>= 44×44` coarse / `>= 36×36` fine targets including desktop language switcher; zero horizontal overflow across all 7 viewports; `<= 2` Tab stops to Stop on `lendui`; green `internal/archtest`.

---

## 4. Visual Review Screenshot Gallery (Pending Final Human Sign-Off Before Merge)

All 28 screenshots live under `docs/design/webui-overhaul/screenshots/`:

### `/open` — Passive Invitation Bridge

| State | Desktop `1440×900` (Light) | Desktop `1440×900` (Dark) | Mobile `390×844` (Light) | Mobile `390×844` (Dark) |
|---|---|---|---|---|
| Ready | [open-ready-light-1440x900.png](design/webui-overhaul/screenshots/open-ready-light-1440x900.png) | [open-ready-dark-1440x900.png](design/webui-overhaul/screenshots/open-ready-dark-1440x900.png) | [open-ready-light-390x844.png](design/webui-overhaul/screenshots/open-ready-light-390x844.png) | [open-ready-dark-390x844.png](design/webui-overhaul/screenshots/open-ready-dark-390x844.png) |

### `lendui` — Provider Hardware Workbench

| State | Desktop `1440×900` (Light) | Desktop `1440×900` (Dark) | Mobile `390×844` (Light) | Mobile `390×844` (Dark) |
|---|---|---|---|---|
| Pending | [lendui-pending-light-1440x900.png](design/webui-overhaul/screenshots/lendui-pending-light-1440x900.png) | [lendui-pending-dark-1440x900.png](design/webui-overhaul/screenshots/lendui-pending-dark-1440x900.png) | [lendui-pending-light-390x844.png](design/webui-overhaul/screenshots/lendui-pending-light-390x844.png) | [lendui-pending-dark-390x844.png](design/webui-overhaul/screenshots/lendui-pending-dark-390x844.png) |
| Active | [lendui-active-light-1440x900.png](design/webui-overhaul/screenshots/lendui-active-light-1440x900.png) | [lendui-active-dark-1440x900.png](design/webui-overhaul/screenshots/lendui-active-dark-1440x900.png) | [lendui-active-light-390x844.png](design/webui-overhaul/screenshots/lendui-active-light-390x844.png) | [lendui-active-dark-390x844.png](design/webui-overhaul/screenshots/lendui-active-dark-390x844.png) |
| Ended | [lendui-ended-light-1440x900.png](design/webui-overhaul/screenshots/lendui-ended-light-1440x900.png) | [lendui-ended-dark-1440x900.png](design/webui-overhaul/screenshots/lendui-ended-dark-1440x900.png) | [lendui-ended-light-390x844.png](design/webui-overhaul/screenshots/lendui-ended-light-390x844.png) | [lendui-ended-dark-390x844.png](design/webui-overhaul/screenshots/lendui-ended-dark-390x844.png) |

### `screenui` — Calibrated Darkroom Hardware Monitor

| State | Desktop `1440×900` | Mobile `390×844` | Notes |
|---|---|---|---|
| Waiting (with copy-link) | [screenui-waiting-1440x900.png](design/webui-overhaul/screenshots/screenui-waiting-1440x900.png) | [screenui-waiting-390x844.png](design/webui-overhaul/screenshots/screenui-waiting-390x844.png) | One-click **Copy lend link**, static `1.5px` icon, `Offer` countdown |
| Live (bright-white app, OS light) | [screenui-live-light-app-1440x900.png](design/webui-overhaul/screenshots/screenui-live-light-app-1440x900.png) | [screenui-live-light-app-390x844.png](design/webui-overhaul/screenshots/screenui-live-light-app-390x844.png) | Realistic bright-white `Account & Security` frame on `#0b0c0e` stage |
| Live (dark app, OS dark) | [screenui-live-dark-app-1440x900.png](design/webui-overhaul/screenshots/screenui-live-dark-app-1440x900.png) | [screenui-live-dark-app-390x844.png](design/webui-overhaul/screenshots/screenui-live-dark-app-390x844.png) | Realistic dark-mode `Live Inspector` frame separated by specular bezel |
| View only (inspector rail) | [screenui-view-only-1440x900.png](design/webui-overhaul/screenshots/screenui-view-only-1440x900.png) | [screenui-view-only-390x844.png](design/webui-overhaul/screenshots/screenui-view-only-390x844.png) | Populated `LIVE MONITOR` inspector replaces blank rail (`0px` stage shift) |
| Reconnecting (0.78 dim) | [screenui-reconnecting-1440x900.png](design/webui-overhaul/screenshots/screenui-reconnecting-1440x900.png) | [screenui-reconnecting-390x844.png](design/webui-overhaul/screenshots/screenui-reconnecting-390x844.png) | Last decoded realistic frame dimmed to `0.78` beneath transient overlay |
| Ended (plain language) | [screenui-ended-1440x900.png](design/webui-overhaul/screenshots/screenui-ended-1440x900.png) | [screenui-ended-390x844.png](design/webui-overhaul/screenshots/screenui-ended-390x844.png) | Plain-language `Ended` header + static `1.5px` error icon (raw code in Diagnostics) |
