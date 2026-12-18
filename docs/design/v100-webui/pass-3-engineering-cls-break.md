# Pass 3 — Design Engineering, Zero-CLS, and `break-ui` Hardening

## Skills Applied

- **`emil-design-eng`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/emil-design-eng/SKILL.md`): interruptible animations and actions, pure opacity entrance transitions (no moving buttons on frame 1), `transform`/`opacity`-only transitions, `prefers-reduced-motion: reduce`, idempotent action guards.
- **`fix-layout-shift`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/fix-layout-shift/SKILL.md`): fixed CSS Grid tracks on status chrome, reserved geometry across every phase and language toggle, absolute-positioned media mount and in-stage overlays, zero CLS measured via Chromium's `PerformanceObserver({ type: "layout-shift" })`.
- **`break-ui`** (`~/.agents/resources/skills/vendor/shared/emilkowalski/skills/skills/break-ui/SKILL.md`): hostile-input stress testing — 24 devices across 4 platform/kind groups, 96-character unbroken device names, every status/eligibility/mutex badge simultaneously, rapid triple-click race conditions, 30 fps MJPEG rotation across geometry epochs, and `320px` viewports at 200% text zoom (`html { font-size: 32px }`).

## Engineering Changes

### 1. `screenui`: Zero-CLS Fixed Grid, In-Stage Overlays, and Platform-Adaptive Hardware Deck

- **Fixed-track `#status-bar` & mobile bottom dock** (`tests/screen-browser/src/ui/index.html`, `tests/screen-browser/src/ui/app.css`): Flattened the 48 px bar into 6 deterministic CSS Grid tracks (`#conn-state`, `#device-label`, `#rights-badge`, `#countdown`, `#link-state`, `.release-slot`) bounded with percentage caps (`minmax(0, min(...rem, ...%))`) so `#release-btn` stays strictly inside `320×568` even at 200% text zoom (`32px` root font) without clipping under `overflow: hidden`. Toggling `#link-state` or `#release-btn` keeps their grid slots reserved via `visibility: hidden` (`display: block`/`inline-flex`) so Playwright `.isVisible()` stays `false` while horizontal shift stays `0 px`. Below `768px`, the bottom `#rail` uses a fixed track (`min(220px, 39dvh)`, or `min(164px, 34dvh)` on short viewports `<= 500px`) with matching `min-height: 8.75rem` on `#controls` and `#view-only-panel` and full-width `.diag-val`, so swapping `live <-> view-only`, toggling the iOS text drawer, and opening `#diagnostics` with optional link telemetry keep `0 px` `#stage` delta and `CLS === 0` at `390×844` and `320×568`.
- **Pinned media stage & overlays** (`tests/screen-browser/src/ui/app.css`, `tests/screen-browser/src/consumer.ts`):
  - `#screen-mount` is pinned with `position: absolute; inset: var(--space-3)` (`var(--space-2)` below `768px`), and `#screen-display` centers via `position: absolute; top: 50%; left: 50%; transform: translate(-50%, -50%)`. Mounting the decoder and rotating at 30 fps across portrait/landscape epochs move neither `#stage` nor neighboring layout boxes.
  - `#stage-overlay` renders `waiting`, `connecting`, `booting` (with `boot_phase`), `switching` (with target `path`), `reconnecting` (with `reason`, keeping the last decoded frame visible at `opacity: 0.78`), and `ended` (with end code/message, dimmed to `opacity: 0.45`) strictly inside `#stage`.
  - `.overlay-card` uses a fixed width (`width: min(22rem, calc(100% - 24px)); min-height: 4.5rem`), `.overlay-spinner` stays a constant `1rem × 1rem` slot (becoming a static danger ring on `ended` instead of `display: none`), `.overlay-detail` reserves `min-height: 1.15rem`, and `.stage-hud:empty` keeps padding with `visibility: hidden`.
- **Platform-adaptive hardware bar & unified input-op dispatch** (`tests/screen-browser/src/ui/index.html`, `tests/screen-browser/src/ui/app.css`, `tests/screen-browser/src/consumer.ts`):
  - One `#supportsOp` + `#resolveButtonAction` helper drives button visibility, button click dispatch, text form submission, and `#onKey` keyboard handling from `Hello.platform`, `Hello.rights`, and `Hello.input`.
  - Android shows `Back`, `Home`, `Recents`, `Vol −`, `Vol +`, `Power`, and inline text input; when Android advertises `key` without `back_or_screen_on`, Back stays visible and emits `op: "key"` (`keycode: 4`) instead of `back_or_screen_on`.
  - iOS hides `Back` and `Recents`, expands `Home` cleanly across the navigation slot, swaps `Power` (icon + label + title) to `Lock` (`op: "lock"`), gates text input behind the collapsible `#text-drawer-toggle` (`Send text`) drawer, and leaves unsupported keys (such as `Escape` when `"key"` is not advertised) unconsumed (`defaultPrevented === false`, zero Android `key` records emitted).
  - View-only leases swap `#controls` for `#view-only-panel` inside the same `200px` `#rail` (desktop) or fixed mobile dock with `0 px` `#stage` delta.

### 2. `lendui`: Reserved Geometry & Interruptible, Idempotent Actions

- **Zero-shift reservations** (`tests/screen-browser/src/lend/app.css`): Reserved `#meta-rights` (`min-height: 3.25rem`), `#picker-status` (`min-height: 1.5rem`, single-line ellipsis), `#consent-box` (`min-height: 6.75rem`, absorbing the virtual-device loopback notice without pushing `#btn-grant`), `.telemetry-strip` (`min-height: 2rem`), and `min-width: min(..., 100%)` on `.btn-compact` and `.btn-stop-hero`. Switched `.stage-enter` from `translateY(4px)` to pure opacity fade so `#btn-grant` and `#btn-stop` never move on frame 1.
- **Interruptible Stop during in-flight Grant & idempotent actions** (`tests/screen-browser/src/lend/index.html`, `app.css`, `app.ts`, `internal/lendui/server.go`):
  - Clicking Grant immediately reveals `#btn-stop-pending` overlaid over the disabled secondary action row (`position: absolute; inset: 0`, `0 px` layout shift), wired to `doStop()`, while tracking `grantInFlight` independently from `busyAction` (`stop`). If `/api/stop` fails (e.g., transient connection reset) while the original Grant is still outstanding, `#btn-grant` stays disabled (preventing duplicate Grant POSTs) and `#btn-stop-pending` stays visible and retryable until the Grant settles or the server reaches a terminal phase.
  - On the Go server (`internal/lendui/server.go`), an authenticated `POST /api/stop` arriving while `PhasePending` (before a delayed `/api/grant` is admitted) serializes under `s.mu`, transitions atomically to `PhaseEnded` (`cancelled`), emits a single `ActionCancel` on `s.decisionCh`, and causes the delayed `/api/grant` to fail closed with `409 Conflict`. If `/api/grant` was admitted first (`PhaseGranting`), `POST /api/stop` runs the existing Owner Stop revocation barrier (`owner_revoked`). `PhaseConnecting` still rejects `/api/stop` with `409 Conflict`.
  - Rapid double-/triple-clicks on Grant and Stop remain strictly idempotent (`1` POST).

### 3. `/open`: Constant Responsive Panel Geometry & 200% Zoom Reflow

- **Constant responsive panel geometry** (`internal/broker/openpage.html`, synced to `deploy/cf-broker/src/openpage.ts`, `<script>` untouched): Reserved `.panel`, `.heading-row`, `.lead`, `.roles`, `.cta-row`, `.hint`, and `.hint-line` heights across desktop (`> 600px`), mobile (`<= 600px`), and `<= 360px` so switching `中文 <-> EN`, copying the command, clicking Open (`launching -> opened`), and comparing against `invalid` preserve identical panel and `#open` CTA rectangles at both `1440×900` and `390×844` with `CLS === 0`. Switched `.panel` entrance animation to pure opacity.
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
| `screenui` iOS MJPEG adaptive bar + 96-char unbroken name + 30 fps rotation across 3 epochs (`320×480 -> 480×320 -> 320×480`) + mobile `390×844` & `320×568` dock/drawer/diagnostics checks + unified input-op dispatch + `320px @ 200%` Release containment | `CLS === 0`, `#stage` rect delta `0 px` on desktop & mobile, `Back`/`Recents` hidden, `Lock` emits `op:"lock"`, iOS `Escape` unconsumed (`0` Android keys), Android key-only `Back` emits `op:"key"` (`4`), `#release-btn` unclipped inside `320×568` at 200% zoom and keyboard-activatable (`POST /api/release === 1`) |
| `lendui` scripted + both deferred Grant/Stop request orders + failed Stop retry while Grant remains in flight | `CLS === 0`, `#btn-grant` / `#btn-stop` delta `0 px`, `#btn-stop-pending` reachable immediately on Grant click and retryable after connection reset without re-enabling Grant (`POST /api/grant === 1`), `POST /api/stop === 1` on happy path, pre-admission Stop cancels cleanly & rejects late Grant (`409`), post-admission Stop invokes revocation barrier (`owner_revoked`) |
| `lendui` `break-ui` (24 devices across 4 groups, 96-char unbroken name, all badges, `1440×900` / `390×844` / `320×568`, `320px @ 200%` zoom, reduced motion) | `0` horizontal overflow, `0` squished cards, `.progress-bar` `animationName === "none"` under reduced motion |
| `/open` (`ZH ready -> EN ready -> EN copied -> EN launching -> EN opened -> ZH opened -> invalid` at `1440×900`, `390×844`, and `320×568`; `320px @ 200%` zoom, reduced motion) | `CLS === 0`, identical panel width/height and `#open` `(x, y)` across every state, locale, and `invalid` at all three widths, `0` horizontal overflow at `320px @ 200%` zoom |

## Screenshots (`screenshots/pass3/`)

- `screenshots/pass3/screenui-booting.png` — in-stage `Booting device… (Phase: migration)` overlay
- `screenshots/pass3/screenui-reconnecting.png` — last decoded frame held at `opacity: 0.78` with `Reconnecting…` overlay
- `screenshots/pass3/screenui-view-only.png` — view-only right rail swap with `0 px` stage delta
- `screenshots/pass3/screenui-ended.png` — ended overlay with dimmed frame and static danger ring
- `screenshots/pass3/screenui-ios-mjpeg-drawer.png` — iOS MJPEG adaptive bar (`Home`, `Vol −/+`, `Lock`, open `Send text` drawer) with 96-char ellipsized name
- `screenshots/pass3/lendui-break-ui-24dev-1440x900.png` — 24-device 4-group fixture with 96-char unbroken model name
- `screenshots/pass3/lendui-320-zoom200.png` — `lendui` at `320px` width and `200%` text zoom (`32px` root font)
