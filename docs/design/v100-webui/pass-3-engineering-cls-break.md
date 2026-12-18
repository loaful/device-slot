# Pass 3 — Design Engineering, Zero-CLS, and `break-ui` Hardening

## Skills Applied

- **`emil-design-eng`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/emil-design-eng/SKILL.md`): interruptible animations and actions, pure opacity entrance transitions (no moving buttons on frame 1), `transform`/`opacity`-only transitions, `prefers-reduced-motion: reduce`, idempotent action guards.
- **`fix-layout-shift`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/fix-layout-shift/SKILL.md`): fixed CSS Grid tracks on status chrome, reserved geometry across every phase and language toggle, absolute-positioned media mount and in-stage overlays, zero CLS measured via Chromium's `PerformanceObserver({ type: "layout-shift" })`.
- **`break-ui`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/break-ui/SKILL.md`): hostile-input stress testing — 24 devices across 4 platform/kind groups, 96-character unbroken device names, every status/eligibility/mutex badge simultaneously, rapid triple-click race conditions, 30 fps MJPEG rotation across geometry epochs, and `320px` viewports at 200% text zoom (`html { font-size: 32px }`).

## Engineering Changes

### 1. `screenui`: Zero-CLS Fixed Grid, In-Stage Overlays, and Platform-Adaptive Hardware Deck

- **Fixed-track `#status-bar`** (`tests/screen-browser/src/ui/index.html`, `tests/screen-browser/src/ui/app.css`): Flattened the 48 px bar into 6 deterministic CSS Grid tracks (`#conn-state`, `#device-label`, `#rights-badge`, `#countdown`, `#link-state`, `.release-slot`). Toggling `#link-state` or `#release-btn` keeps their grid slots reserved via `visibility: hidden` (`display: block`/`inline-flex`) so Playwright `.isVisible()` stays `false` while horizontal shift stays `0 px`.
- **Pinned media stage & overlays** (`tests/screen-browser/src/ui/app.css`, `tests/screen-browser/src/consumer.ts`):
  - `#screen-mount` is pinned with `position: absolute; inset: var(--space-3)` (`var(--space-2)` below `768px`), and `#screen-display` centers via `position: absolute; top: 50%; left: 50%; transform: translate(-50%, -50%)`. Mounting the decoder and rotating at 30 fps across portrait/landscape epochs move neither `#stage` nor neighboring layout boxes.
  - `#stage-overlay` renders `waiting`, `connecting`, `booting` (with `boot_phase`), `switching` (with target `path`), `reconnecting` (with `reason`, keeping the last decoded frame visible at `opacity: 0.78`), and `ended` (with end code/message, dimmed to `opacity: 0.45`) strictly inside `#stage`.
  - `.overlay-card` uses a fixed width (`width: min(22rem, calc(100% - 24px)); min-height: 4.5rem`), `.overlay-spinner` stays a constant `1rem × 1rem` slot (becoming a static danger ring on `ended` instead of `display: none`), `.overlay-detail` reserves `min-height: 1.15rem`, and `.stage-hud:empty` keeps padding with `visibility: hidden`.
- **Platform-adaptive hardware bar** (`tests/screen-browser/src/ui/index.html`, `tests/screen-browser/src/ui/app.css`, `tests/screen-browser/src/consumer.ts`):
  - `#screen-app[data-platform]` filters buttons by `Hello.platform` and `Hello.input`.
  - Android shows `Back`, `Home`, `Recents`, `Vol −`, `Vol +`, `Power`, and inline text input.
  - iOS hides `Back` and `Recents`, expands `Home` cleanly across the navigation slot, swaps `Power` (icon + label + title) to `Lock` (`op: "lock"`), and gates text input behind the collapsible `#text-drawer-toggle` (`Send text`) drawer.
  - View-only leases swap `#controls` for `#view-only-panel` inside the same `200px` `#rail` with `0 px` `#stage` delta.

### 2. `lendui`: Reserved Geometry & Interruptible, Idempotent Actions

- **Zero-shift reservations** (`tests/screen-browser/src/lend/app.css`): Reserved `#meta-rights` (`min-height: 3.25rem`), `#picker-status` (`min-height: 1.5rem`, single-line ellipsis), `#consent-box` (`min-height: 6.75rem`, absorbing the virtual-device loopback notice without pushing `#btn-grant`), `.telemetry-strip` (`min-height: 2rem`), and `min-width: min(..., 100%)` on `.btn-compact` and `.btn-stop-hero`. Switched `.stage-enter` from `translateY(4px)` to pure opacity fade so `#btn-grant` and `#btn-stop` never move on frame 1.
- **Interruptible Stop & idempotent actions** (`tests/screen-browser/src/lend/app.ts`): `doStop()` stays callable even while `/api/grant` is in flight (`busyAction === "grant"`), ignores stale grant resolutions once Stop takes over, and blocks duplicate `POST /api/stop` / `POST /api/grant` clicks while a request is already in flight.

### 3. `/open`: Constant Panel Geometry & 200% Zoom Reflow

- **Constant panel geometry** (`internal/broker/openpage.html`, synced to `deploy/cf-broker/src/openpage.ts`): Reserved `.panel` (`min-height: 31.5rem`), `.heading-row` (`2rem`), `.lead` (`4.5rem`), `.roles` (`7.5rem`), and `.hint` (`7.5rem`) so toggling `中文` / `EN`, copying the fallback command, and switching between `ready`, `launching`, `opened`, `retry`, and `invalid` never shift `#open` or resize the card. Switched `.panel` entrance animation to pure opacity.
- **320 px @ 200% zoom reflow**: Added `flex-wrap: wrap` to `.topbar-inner` and `.cmd-bar`, `min-width: min(6.25rem, 100%)` to `.btn-copy`, and `overflow-wrap: anywhere` to `.inline-code`.

## Defects Caught & Fixed by Pass 3 Harness

Every defect below was reproduced by `tests/screen-browser/test/pass3_cls_break.test.ts` or `tests/screen-browser/test/chromium_e2e.test.ts` before being fixed:

| Surface | Symptom Caught in Chromium | Root Cause | Fix & Verified Result |
| --- | --- | --- | --- |
| `screenui` | `CLS = 0.00187` on `div` during state transitions | Shrink-to-fit `.overlay-card` shifted horizontally when overlay title length changed; `switching` changed `align-items`; `ended` set `.overlay-spinner { display: none }` | Fixed `.overlay-card` width/min-height, constant `1rem` spinner slot, centered overlay across all states -> **`CLS === 0`** |
| `screenui` | `640×480` display height `235px` (`< 240px`) in `chromium_e2e` | `#stage` kept `12px` vertical padding below `768px`, squeezing `#screen-mount` by `5px` | Reduced `#stage` / `#screen-mount` inset to `var(--space-2)` (`8px`) below `768px` -> **`chromium_e2e` PASS** |
| `screenui` | Duplicate waiting/ended banner below overlay in `booting` and `ended` screenshots | `#notice` still emitted `waitingNote` during `booting` and repeated `endNote` while `#stage-overlay` displayed it | Gated `waitingNote` on `phase !== "booting"`, updated copy to "device owner", omitted duplicate `endNote` when `#stage-overlay` is mounted |
| `lendui` | `#btn-grant` shifted `1px` on device click; `#btn-stop` shifted `3px` after entering active view | `stage-enter` `translateY(4px)` animation moved buttons during initial `200ms`; `.decision-dock` `margin-block-start: auto` coupled right dock to left dossier height | Pure-opacity `stage-enter`, reserved `#meta-rights` & `#consent-box`, fixed `margin-block-start: var(--space-4)` on `.decision-dock` -> **`0 px` shift, `CLS === 0`** |
| `/open` | `#open` shifted `2px` on `中文 <-> EN` toggle | `.roles` and `.hint` changed vertical height between languages inside vertically centered `.shell` | Reserved `.panel`, `.roles`, `.lead`, `.heading-row`, `.hint` min-heights + pure-opacity entrance -> **`0 px` shift, `CLS === 0`** |
| `/open` | Horizontal overflow at `320px` with `200%` text zoom (`font-size: 32px`) | `.topbar-inner` and `.cmd-bar` did not wrap; `.inline-code` used `white-space: nowrap`; `.btn-copy` forced `6.25rem` (`200px`) | Wrapped `.topbar-inner` / `.cmd-bar`, `min(6.25rem, 100%)` on `.btn-copy`, `overflow-wrap: anywhere` on `.inline-code` -> **`scrollWidth <= innerWidth`** |

## Measured Verification (`tests/screen-browser/test/pass3_cls_break.test.ts`)

| Check | Measured Result |
| --- | --- |
| `screenui` transitions (`waiting -> booting -> live -> switching -> reconnecting (0.78) -> live -> view-only -> ended`) | `CLS === 0`, `#stage` rect delta `0 px` on every state, triple-click Release `POST /api/release === 1` |
| `screenui` iOS MJPEG adaptive bar + 96-char unbroken name + 30 fps rotation across 3 epochs (`320×480 -> 480×320 -> 320×480`) | `CLS === 0`, `#stage` rect delta `0 px`, `Back`/`Recents` hidden, `Lock` emits `op:"lock"`, text drawer opens & submits, `320px @ 200%` overflow `false` |
| `lendui` scripted (`physical -> emulator virtual notice -> triple-click Grant -> granting -> active -> degraded reconnecting -> triple-click Stop -> ended`) | `CLS === 0`, `#btn-grant` delta `0 px`, `#btn-stop` delta `0 px`, `POST /api/grant === 1`, `POST /api/stop === 1` |
| `lendui` `break-ui` (24 devices across 4 groups, 96-char unbroken name, all badges, `1440×900` / `390×844` / `320×568`, `320px @ 200%` zoom, reduced motion) | `0` horizontal overflow, `0` squished cards, `.progress-bar` `animationName === "none"` under reduced motion |
| `/open` (`ready -> EN -> copy -> ZH`, `invalid` geometry parity, `320px @ 200%` zoom, reduced motion) | `CLS === 0`, `#open` delta `0 px`, identical card width vs `invalid`, `0` horizontal overflow at `320px @ 200%` zoom |

## Screenshots (`screenshots/pass3/`)

- `screenshots/pass3/screenui-booting.png` — in-stage `Booting device… (Phase: migration)` overlay
- `screenshots/pass3/screenui-reconnecting.png` — last decoded frame held at `opacity: 0.78` with `Reconnecting…` overlay
- `screenshots/pass3/screenui-view-only.png` — view-only right rail swap with `0 px` stage delta
- `screenshots/pass3/screenui-ended.png` — ended overlay with dimmed frame and static danger ring
- `screenshots/pass3/screenui-ios-mjpeg-drawer.png` — iOS MJPEG adaptive bar (`Home`, `Vol −/+`, `Lock`, open `Send text` drawer) with 96-char ellipsized name
- `screenshots/pass3/lendui-break-ui-24dev-1440x900.png` — 24-device 4-group fixture with 96-char unbroken model name
- `screenshots/pass3/lendui-320-zoom200.png` — `lendui` at `320px` width and `200%` text zoom (`32px` root font)
