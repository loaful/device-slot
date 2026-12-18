# Pass 2: Typography, Layout, Color & Seven-Viewport Audit

- **Skills loaded**:
  - `better-typography` (`~/.agents/resources/skills/vendor/shared/jakubkrehel/skills/skills/better-typography/SKILL.md`)
  - `better-layout` (`~/.agents/resources/skills/vendor/shared/jakubkrehel/skills/skills/better-layout/SKILL.md`)
  - `better-colors` (`~/.agents/resources/skills/vendor/shared/jakubkrehel/skills/skills/better-colors/SKILL.md`)
  - `viewport-audit` (`~/.agents/resources/skills/vendor/shared/jakubkrehel/skills/skills/viewport-audit/SKILL.md`)
- **Surfaces**: `lendui`, `screenui`, `/open`

## Color System & WCAG AA Contrast Audit

Shared tokens live in `tests/screen-browser/src/ui/tokens.css` and are enforced automatically by `tests/screen-browser/test/tokens_contrast.test.ts` (part of `npm --prefix tests/screen-browser test`).

Programmatic WCAG 2.1 contrast calculation caught three spec §9.2 token pairings that fell below 4.5:1 AA for normal text, which were resolved with minimal lightness adjustments and dedicated button-fill tokens while preserving the spec's accent/status hue tokens:

| Pairing | Original Token(s) | Original Ratio | Shipped Token(s) | Shipped Ratio | Status |
| --- | --- | --- | --- | --- | --- |
| Light muted text on inset surface | `#68707e` / `#eef0f4` | `4.37:1` | `--text-muted: #626a78` / `#eef0f4` | `4.78:1` | Pass AA |
| Dark primary button white ink | `#ffffff` / `#0a84ff` | `3.65:1` | `--accent-ink: #ffffff` / `--accent-fill: #0066cc` | `5.57:1` | Pass AA |
| Dark danger button white ink | `#ffffff` / `#ff453a` | `3.41:1` | `--status-danger-ink: #ffffff` / `--status-danger-fill: #cf222e` | `5.36:1` | Pass AA |
| Light primary text on bg / card | `#111318` / `#f5f6f8`, `#ffffff` | `17.18:1`, `18.58:1` | Unchanged | `17.18:1`, `18.58:1` | Pass AAA |
| Dark primary text on bg | `#f3f4f6` / `#0b0c0e` | `17.78:1` | Unchanged | `17.78:1` | Pass AAA |
| Light / Dark secondary on inset | `#4a505c` / `#eef0f4`, `#a2a8b4` / `#1d2027` | `7.10:1`, `6.83:1` | Unchanged | `7.10:1`, `6.83:1` | Pass AA |
| Light / Dark warn badge text on surface | `#855800` / `#fdf6e7`, `#ffd60a` / `#29220a` | `5.75:1`, `11.21:1` | Dedicated `--status-warn-text` | `5.75:1`, `11.21:1` | Pass AA |
| Dark Live pill (`ok-ink` on `ok`) | `#0b0c0e` / `#30d158` | `9.68:1` | `--status-ok-ink: #0b0c0e` | `9.68:1` | Pass AAA |

`--accent: #0a84ff` and `--status-danger: #ff453a` remain intact in dark mode for focus rings, icons, and accents (`>= 3:1` UI contrast).

## Typography & Layout Discipline

- **Root `1rem` preserved at `16px`**: `html` never lowers `font-size`; body text uses `--text-body: 0.9375rem` (15px) on `body` only, and all mobile inputs (`<= 768px`) set `font-size: 1rem` (16px) to prevent Safari auto-zoom.
- **Numeric & code precision**: Every countdown, RTT, epoch, reconnect count, lease ID, and key fingerprint uses `font-variant-numeric: tabular-nums` and `--font-mono`. Fingerprints render at `1.375rem` with `0.08em` tracking inside `.fp-plate` for visual verification.
- **Line length & wrapping**: Headings use `text-wrap: balance`; descriptions use `text-wrap: pretty` and `max-width: 60ch`; long broker URLs, serials, and advisory commands use `overflow-wrap: anywhere` inside `min-width: 0` grid/flex cells.
- **Spacing & hit targets**: Strict 4 px spacing grid (`--space-1` through `--space-8`), `--target-min: 36px` for fine pointers and `44px` under `@media (pointer: coarse)`. Hover states are gated under `@media (hover: hover) and (pointer: fine)`.

## Seven-Viewport Audit & Real Defects Caught

Automated Playwright verification (`tests/screen-browser/test/webui_surfaces.test.ts`) plus visual inspection of Chromium captures across all 7 spec §9.4 viewports (`320x568`, `390x844`, `768x1024`, `1024x768`, `1440x900`, `1920x1080`, `844x390`) caught and resolved six real layout/rendering bugs:

1. **`screenui` mobile input font size (`15px < 16px`)**: Setting `font-size: 0.9375rem` on `html, body` shrank root `1rem` to `15px`, breaking the `16px` mobile input floor. Moved `font-size` to `body` only (`tests/screen-browser/src/ui/app.css`).
2. **`lendui` `#device-list` flex-shrink text collision**: `.device-option` lacked `flex: 0 0 auto` inside the `max-height` flex-column `.device-list`, causing cards to squash vertically and spill `Lab iPhone 17 Pro`'s CLI-only hint over the `iOS · 模拟器` group label. Fixed with `flex: 0 0 auto` and added an automated bounding-box non-overlap & non-overflow check in `webui_surfaces.test.ts`.
3. **`lendui` Grant CTA pushed below the `1440x900` fold**: Tightened desktop topbar/rail/sheet vertical rhythm and set `.device-list` `max-height: 16.25rem` so three full cards sit cleanly above the scroll fold with zero clipped text and `#btn-grant` + footnote fit inside `900px` height (asserted in Playwright).
4. **`lendui` narrow stepper truncation (`390x844` / `320x568`)**: Single-row flex stepper squeezed labels to `连…`, `核对…`, `借…`. Switched `<= 600px` to a 4-column grid with centered dot over wrapped label and connecting hairlines between dots so all four steps read in full at `320px` and `390px`.
5. **`lendui` `#lang-switch` stacking isolation**: Added `isolation: isolate` on `.lang-switch`, `z-index: 0` on `.lang-thumb`, and `document.fonts.ready` + 2 rAF paint settlement before capture; verified crisp `中文`/`EN` rendering across light and dark captures.
6. **`screenui` `#status-bar` pill collision at `844x390` and `390x844`**: `.status-right` (`flex: 0 1 auto; justify-content: flex-end`) shrank smaller than its non-shrinking children and spilled `Lease 4:59` leftward over `#rights-badge` (`interact`). Set `.status-left { flex: 1 1 0; overflow: hidden; }`, `.status-right { flex: 0 0 auto; }`, bounded `#link-state` at `768px–960px` with block ellipsis, hid `#rights-badge:not(.view)` below `768px`, and added an automated left-to-right non-overlap assertion on `#status-bar` across all 7 viewports.

## Mobile & Landscape Captures

| Surface | Capture |
| --- | --- |
| `lendui` pending (`390x844` light) | ![lendui pending 390x844](./screenshots/pass1-2/lendui-pending-light-390x844.png) |
| `lendui` active (`390x844` dark) | ![lendui active 390x844 dark](./screenshots/pass1-2/lendui-active-dark-390x844.png) |
| `/open` ready (`390x844` light) | ![open ready 390x844](./screenshots/pass1-2/open-ready-light-390x844.png) |
| `screenui` live (`390x844` portrait) | ![screenui live 390x844](./screenshots/pass1-2/screenui-live-390x844.png) |
| `screenui` live (`844x390` landscape) | ![screenui live 844x390](./screenshots/pass1-2/screenui-live-844x390.png) |
