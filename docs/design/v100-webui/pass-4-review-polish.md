# Pass 4 — Craft Review & Final Polish (`impeccable` + `interface-review`)

## Skills Applied

- **`impeccable`** (`~/.agents/resources/skills/vendor/shared/pbakaus/impeccable/.agents/skills/impeccable/SKILL.md`, `reference/craft-floor.md`, `reference/polish.md`): craft-floor audit across contrast, depth, spacing, typography, motion, browser surface theming, and anti-slop bans.
- **`interface-review`** (`~/.agents/resources/skills/vendor/shared/jakubkrehel/skills/skills/interface-review/SKILL.md`, `removed-signals.md`): deleted-line accessibility/layout/typography signal audit across the full diff from base `71bc817`, plus surface-by-surface inspection at desktop and mobile viewports.

## `interface-review` Removed-Signals Audit (`71bc817..HEAD`)

Executed the exact removed-signals scan across `tests/screen-browser/src/ui`, `internal/broker/openpage.html`, and `internal/lendui/assets/index.html` (`git diff -U0 71bc817 HEAD -- ... | grep '^-'`):

- **`screenui`**: Preserved `<html lang="en" data-theme="dark">`, `aria-live="off"` and `title` on `#countdown` and `#link-state`, `role="status" aria-live="polite"` on `#conn-state`, `#stage-overlay`, and `#notice`, `<nav id="controls" aria-label="Device controls">`, `tabindex="0"` + `aria-label="Device screen"` on `#screen-mount`, and `:focus-visible` outline via `var(--focus-ring)`.
- **`/open`**: Preserved `lang`, `aria-pressed` on `#lang-zh`/`#lang-en`, `role="status" aria-live="polite"` on `#status-row`, `role="alert"` on `#invalid`, `:focus-visible` outlines, `prefers-reduced-motion: reduce`, and byte-identical `<script>` (`validV2PageLocation` & `approvalLink` untouched).
- **`lendui`**: Preserved `<nav>` stepper `aria-current="step"`, `role="alert"` on errors, `aria-labelledby`/`aria-busy` on every phase view, `<fieldset>`/`<legend>` on `#device-list`, and keyboard-visible `:focus-visible` rings.
- **Finding surfaced & fixed (`lendui` 1-Hz timer & RTT poll announcement noise)**: `.countdown-deck` previously carried `role="status" aria-live="polite"` around the 1-Hz `#active-countdown` ticker, and moving `aria-live="polite"` onto `.telemetry-strip` still wrapped poll-updated RTT badges. Moved `aria-live="off"` onto `.countdown-deck` (matching `screenui` `#countdown`), kept `.telemetry-strip` visual-only, and added a dedicated `sr-only` `#active-status-announce` (`role="status" aria-live="polite"`) updated only on semantic link/path/WDA/keep-awake state transitions (verified via Chromium `MutationObserver` across `19 -> 20 -> 21 ms` RTT polls).

## `impeccable` Craft-Floor & Polish Refinements

| Check | Audit Result across `lendui`, `screenui`, `/open` | Pass 4 Action |
| --- | --- | --- |
| **Browser surfaces (`craft-floor.md`)** | Text selection, input caret, and scrollbar thumb still used unstyled browser defaults across all 3 surfaces | Added `::selection`, `input, textarea { caret-color: var(--accent); }`, and `:root { scrollbar-color: var(--border-strong) transparent; }` once in `tests/screen-browser/src/ui/tokens.css`, propagating to `screenui`, `lendui`, and `/open` |
| **High-contrast preference (`prefers-contrast: more`)** | Hairline and strong borders stayed at `0.10`/`0.11` alpha under OS Increase Contrast | Added `@media (prefers-contrast: more)` border strengthening (`0.28`/`0.48` alpha) for both dark and light roots in `tokens.css` without altering base WCAG AA token pairs |
| **Anti-slop bans (`craft-floor.md`)** | Zero left-border accent stripes (`inset Npx 0 0`, enforced in `tokens_contrast.test.ts`), zero nested card borders, zero em-dashes in UI chrome, zero gradient text, zero unicode-emoji icon stand-ins (all icons authored as `1.5px`-stroke inline SVG), zero `transition: all` | Confirmed clean across all 3 surfaces and dead-CSS scan (`0` leftover pre-redesign classes) |
| **Elevation & typography** | Primary cards declare elevation once (`--shadow-card`); monospace restricted to fingerprints, commands, countdowns, epochs, and diagnostics with `tabular-nums`; headings use `-0.025em` tracking and `text-wrap: balance` | Confirmed clean across light & dark renders |
| **Cross-platform copy** | All 3 surfaces consistently refer to "device owner" / "设备持有人" across Android physical, Android emulator, iOS physical, and iOS simulator | Confirmed clean |

## Final Visual Verification (`screenshots/pass4/`)

Captured and inspected 15 Chromium renders across all three surfaces (`1440×900`, `390×844`, `844×390`, light & dark themes) after propagating the Pass 4 `tokens.css` and `lendui` changes:

- `screenshots/pass4/lendui-pending-{light,dark}-{1440x900,390x844}.png` — macOS split-pane workbench, recessed left dossier + pure fingerprint serial plate, flat device bench, `4/5 台就绪`, zero vertical stripes.
- `screenshots/pass4/lendui-active-{light,dark}-{1440x900,390x844}.png` — centered active console, top-right red `立即停止借出` hero button, tabular countdown bar, visual telemetry pills + dedicated semantic `#active-status-announce` live region.
- `screenshots/pass4/open-ready-{light,dark}-{1440x900,390x844}.png` — centered architectural invitation card, unified 2-column split role plate, recessed terminal command bar, zero panel/CTA geometry shift across locales and states.
- `screenshots/pass4/screenui-live-{1440x900,390x844,844x390}.png` — calibrated darkroom stage with fixed 48 px status bar, 200 px right hardware deck (`>= 768px`), and fixed bottom dock (`< 768px`).
