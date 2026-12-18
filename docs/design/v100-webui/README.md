# device-slot v1.0.0 Web UI Craft Redesign

Design, audit, and acceptance record for the three browser surfaces shipped in `device-slot` v1.0.0:

1. **`lendui`** (`internal/lendui`, built from `tests/screen-browser/src/lend/`) — local owner approval and live lease dashboard.
2. **`screenui`** (`internal/screenui`, built from `tests/screen-browser/src/ui/`) — remote/local screen mirror and input controller.
3. **`/open`** (`internal/broker/openpage.html`, synced to `deploy/cf-broker/src/openpage.ts`) — single-file invitation bridge.

All three surfaces consume a single shared token source (`tests/screen-browser/src/ui/tokens.css`), propagated into `internal/screenui/assets/tokens.css`, `internal/lendui/assets/tokens.css`, and inlined between `/* BEGIN SHARED TOKENS */` and `/* END SHARED TOKENS */` in `internal/broker/openpage.html` by `tests/screen-browser/scripts/build-embed.mjs` and verified by `TestEmbeddedAssetsMatchSources` and `TestWorkerOpenPageDoesNotDrift`.

## Design Passes

| Pass | Skills Applied | Scope | Artifact |
| --- | --- | --- | --- |
| Pass 1 | `interface-design`, `apple-design` | Product direction, hardware-utility visual grammar, cross-surface structure, darkroom stage vs. light/dark utility surfaces | [pass-1-direction.md](./pass-1-direction.md) |
| Pass 2 | `better-typography`, `better-layout`, `better-colors`, `viewport-audit` | Shared token system, WCAG AA contrast audit, tabular numerals & type scale, responsive layout across all 7 spec §9.4 viewports | [pass-2-type-layout-color.md](./pass-2-type-layout-color.md) |
| Pass 3 | `emil-design-eng`, `fix-layout-shift`, `break-ui` | Zero-CLS state transitions, in-stage overlays, platform-adaptive hardware bar, interruptible actions, `break-ui` stress fixtures | [pass-3-engineering-cls-break.md](./pass-3-engineering-cls-break.md) |
| Pass 4 | `impeccable`, `interface-review` | Final craft sweep, removed-signals audit, browser-surface & high-contrast tokens, silent 1-Hz timer / polite telemetry live region | [pass-4-review-polish.md](./pass-4-review-polish.md) |

## Screenshot Sets

- `screenshots/pass1-2/` — 15 Chromium captures covering `lendui` (pending & active, light & dark, `1440x900` & `390x844`), `/open` (ready, light & dark, `1440x900` & `390x844`), and `screenui` (live darkroom at `1440x900`, `390x844`, and `844x390`).
- `screenshots/pass3/` — 7 Chromium captures covering `screenui` (`booting`, `reconnecting` at `0.78` opacity, `view-only`, `ended`, and iOS MJPEG adaptive hardware bar + text drawer with 96-char device name) and `lendui` (`break-ui` 24-device 4-group fixture at `1440x900` and `320px` at 200% text zoom).
- `screenshots/pass4/` — 15 final post-polish Chromium captures across `lendui`, `/open`, and `screenui` (light & dark, `1440x900`, `390x844`, and `844x390`).
