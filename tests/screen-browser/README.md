# `tests/screen-browser`: WebUI Frontend Source, Conformance & Chromium E2E Gate

The single TypeScript source of the `device-slot screen ui` browser frontend: the [`device-slot-screen/2`](../../docs/screen-wire.md) dual-codec wire codec, the lazy-mounted WebCodecs H.264 consumer (`@yume-chan/scrcpy-decoder-webcodecs`) and Canvas2D MJPEG consumer (`src/mjpeg_decoder.ts`), and its page. `src/lend/` holds the owner's lend page the same way. `npm run build` bundles them with `esbuild` into `internal/screenui/assets/` and `internal/lendui/assets/`, which `go:embed` compiles into `bin/device-slot`, and writes the shared `src/ui/tokens.css` into `internal/broker/openpage.html`. The same sources also drive the shared Go/TypeScript wire conformance tests and a headless Playwright Chromium end-to-end gate against the real binary.

## Architecture

```text
Chromium (lazy mount: WebCodecs <video> for h264 | Canvas2D createImageBitmap for mjpeg)
  │  internal/screenui/assets/app.js  <- esbuild(src/ui/main.ts)
  │  device-slot-screen/2 binary records over ws://127.0.0.1:<port>/ws (subprotocol device-slot-screen.v2)
  ▼
device-slot screen ui  (internal/screenui: Go loopback HTTP + WebSocket bridge, tcp4 127.0.0.1:0 only)
  │  device-slot-screen/2 framed stream over AF_UNIX screen.sock (0600)
  ▼
device-slot screen.sock
  ├── Hermetic E2E: Go test harness (internal/screen/browser_harness_test.go) & fake MJPEG fixture
  └── Real device: `device-slot screen serve --serial <serial>` or `borrow --hold` / `borrow --ui`
```

### Files

- `src/wire.ts`: Pure TypeScript `device-slot-screen/2` codec (record types `0x01`..`0x07`, big-endian framing, size caps, strict unknown-field JSON rejection, closed `codec`/`platform`/`device_kind`/`input`/`boot_phase` validation, lossless `BigInt` 64-bit integers, Annex-B SPS/PPS splitter, `<= 4/s` `CreditPacer`, and `ConsumedWatermark`). Zero Node built-ins; runs identically in browsers and Node.
- `src/mjpeg_decoder.ts`: Persistent single-scheduler Canvas2D MJPEG renderer (`getContext("2d", {alpha: false, desynchronized: true})`, <= 1 `createImageBitmap` in flight globally across carrier generations + 1 latest-pending slot, `bitmap.close()` in `finally`, stale epoch/generation discard, zero pixel readback).
- `src/consumer.ts`: Transport, decoding and input of the preview page, with no page text or layout. Exchanges the single-use `#boot=` fragment for a tab-scoped session token (`POST /api/session`), opens the WebSocket with subprotocols `device-slot-screen.v2` + `auth.<token>`, mounts the H.264 or MJPEG renderer lazily from `Hello.codec` (never instantiating `VideoDecoder` for MJPEG), reports what happened to the page as state, maps pointer/wheel/keyboard events to platform-appropriate allowlisted inputs (Android vs iOS hardware buttons), and exposes `window.__dsScreen` for automated latency measurement.
- `src/shell.ts`: DOM-free helpers shared by the shell and Node tests: screen fitting and orientation, browser key to Android keycode/meta mapping, wheel pixels to clamped scroll axes, UTF-8 splitting at the 300-byte `text` limit, and the countdown format.
- `src/ui/main.ts`, `src/ui/model.ts`, `src/ui/copy.ts`, `src/ui/page.ts`, `src/ui/session.ts`: The preview page: its state, the words for each state in Chinese and English, the view that draws them, and the calls to the session API.
- `src/ui/tokens.css`: The colours, type and spacing of all three pages. Light is the base and a page follows the OS into dark, except the preview page, which pins `data-theme="light"`.
- `src/lang.ts`: The language rule of every page: the first of Chinese or English in the browser's preferences, else English.
- `src/lend/`: The lend page (`app.ts` view and actions, `api.ts` session API, `copy.ts` words, `format.ts` what a grant allows and what stands in a device's way).
- `src/ui/index.html`, `src/ui/app.css`: The preview page's markup and styles, served as `/` and `/app.css` under a strict CSP (`script-src 'self'`, `style-src 'self'`, `connect-src 'self' ws://127.0.0.1:<port>`, `frame-ancestors 'none'`).
- `scripts/build-embed.mjs`: Deterministic `esbuild` bundle (minified, no sourcemap) into `internal/{screenui,lendui}/assets/{app.js,index.html,app.css,tokens.css}` plus `sources.json`, the SHA-256 manifest of every repository-owned input and output.
- `test/wire_conformance.test.ts`: Verifies every positive and negative vector in `internal/screen/testdata/wire_vectors.json` byte-for-byte.
- `test/shell.test.ts`: Unit tests for `src/shell.ts` (run with the conformance suite).
- `test/lend_format.test.ts`, `test/tokens_contrast.test.ts`: The lend page's rules and words; contrast of every token pair, and no undeclared token on any page.
- `test/webui_surfaces.test.ts`, `test/pass3_cls_break.test.ts`: All three pages in Chromium across viewports and colour schemes: overflow, tap targets, keyboard, layout shift, long content, 200% text.
- `test/chromium_e2e.test.ts`: Builds `device-slot` and the Go `screen.sock` harness (`TestScreenBrowserHarness`), runs the real `device-slot screen ui --no-open`, opens headless Chromium on its single-use URL, proves WebCodecs H.264 decode & display, dispatches real mouse clicks that traverse WS -> Go bridge -> `screen.sock` -> `Session` -> `ControlWriter` -> fake `scrcpy-server`, measures pointer-to-displayed-marker latency, checks the bridge's boot/Host/Origin/session-token refusals and view-rights input refusal, and asserts clean exits on SIGTERM and session end. The shell tests drive every control through the page (navigation buttons, text box, keyboard, wheel) and assert the exact scrcpy control messages the fake device decoded, rotate the fake device (`DEVICE_SLOT_SCREEN_HARNESS_ROTATE_FILE`) and assert the portrait relayout and post-rotation touch geometry, check that a `view` page shows no controls and sends nothing, and exercise the countdown and confirm-then-release flow against `TestScreenUIPageHarness` (a real `internal/screenui` server with a fake lease).

## Drift guard

The embedded assets must always be built from these sources:

- `npm run build` rewrites both asset directories byte-identically from unchanged sources, so `npm run build && git diff --exit-code` proves zero drift.
- `go test ./internal/screenui ./internal/lendui ./internal/broker` (part of `make gate`, no Node needed) checks `sources.json` against the current sources, the committed assets, and the bytes compiled into the binary.

After editing anything under `src/` (or `package.json`, `package-lock.json`, `scripts/build-embed.mjs`), run `npm run build` and commit both asset directories. After a change to `src/ui/tokens.css` or `internal/broker/openpage.html`, also run `go test ./internal/broker -run TestWorkerOpenPageDoesNotDrift -update`.

## Running Tests

```sh
cd tests/screen-browser
npm ci
npx playwright install chromium
npm test
```

Individual test scripts:

- `npm run typecheck`: strict TypeScript checks for both Node (`tsconfig.json`) and browser (`tsconfig.browser.json`) targets.
- `npm run build`: compiles Node TypeScript (`dist/`) and rebuilds the embedded WebUI assets.
- `npm run build && npm run test:conformance`: runs only the shared wire conformance vector suite against `internal/screen/testdata/wire_vectors.json`.
- `npm run build && npm run test:e2e`: runs only the Playwright headless Chromium E2E tests against the real binary and Go `screen.sock` harness.

## Conformance Vectors

The single source of truth for cross-language wire conformance is [`internal/screen/testdata/wire_vectors.json`](../../internal/screen/testdata/wire_vectors.json). Run both sides:

```sh
# Go side
go test -race -count=1 ./internal/screen/...

# TypeScript side
cd tests/screen-browser && npm run build && npm run test:conformance
```

## Using the WebUI against a real device

```sh
device-slot screen serve --serial <serial> --json   # or: device-slot borrow --hold
device-slot screen ui --serial <serial>             # opens the default browser (macOS)
device-slot screen ui --socket "$DEVICE_SLOT_SCREEN_SOCKET" --no-open   # prints the single-use URL
```

The page shows a lease countdown and a release button only when `screen ui` proves which lease serves the socket: a local lease's own `<state>/leases/<lease-id>/screen.sock` held by the same owner (pass `--owner` if `screen serve` used one; `--socket` at that path alone is enough to find the lease), or the `borrow --hold` session whose control socket reports this screen.sock (`--lease <borrow id>` alone finds its socket that way). Tab and Shift+Tab always move focus off the screen; they are not sent to the device. Any other socket gets the screen and controls without lease actions.

In the page, `window.__dsScreen` exposes `getState()`, `measureEcho()`, `samplePixel(nx, ny)`, `waitForPixelMarker(filter, timeoutMs)`, and `waitForNextMarkerAfterPointerDown(filter, timeoutMs)` for latency measurements. The pixel probes (the last three, and the pixel fields of `getState()`) read decoded pixels back only when a test sets `window.__dsScreenProbes = true` before the page loads; a production page never reads pixels back (`test/chromium_e2e.test.ts` counts readbacks through Playwright instrumentation).
