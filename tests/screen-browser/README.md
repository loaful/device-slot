# `tests/screen-browser` — Screen WebUI Frontend Source, Conformance & Chromium E2E Gate

The single TypeScript source of the `device-slot screen ui` browser frontend: the [`device-slot-screen/1`](../../docs/screen-wire.md) wire codec, the WebCodecs consumer built on `@yume-chan/scrcpy-decoder-webcodecs`, and its HTML/CSS shell. `npm run build` bundles it with `esbuild` into `internal/screenui/assets/`, which `go:embed` compiles into `bin/device-slot`. The same sources also drive the shared Go/TypeScript wire conformance tests and a headless Playwright Chromium end-to-end gate against the real binary.

## Architecture

```text
Chromium (<video> + requestVideoFrameCallback + pixel marker probe)
  │  internal/screenui/assets/app.js  <- esbuild(src/consumer.ts + src/wire.ts)
  │  @yume-chan/scrcpy-decoder-webcodecs (WebCodecsVideoDecoder + InsertableStreamVideoFrameRenderer)
  │  device-slot-screen/1 binary records over ws://127.0.0.1:<port>/ws
  ▼
device-slot screen ui  (internal/screenui: Go loopback HTTP + WebSocket bridge, tcp4 127.0.0.1:0 only)
  │  device-slot-screen/1 framed stream over AF_UNIX screen.sock (0600)
  ▼
device-slot screen.sock
  ├── Hermetic E2E: Go test harness (internal/screen/browser_harness_test.go)
  │     real internal/screen.Session + SocketServer -> fake upstream ADB + fake scrcpy-server v5.0.1
  └── Real device: `device-slot screen serve --serial <serial>` or `borrow --hold`
```

### Files

- `src/wire.ts`: Pure TypeScript `device-slot-screen/1` codec (all 6 record types, big-endian framing, size caps, strict unknown-field JSON rejection, lossless `BigInt` 64-bit integers for `seq`/`pts_us`/`id`/`credit_seq`/`nonce`/`echo_nonce`/`pointer_id`, Annex-B SPS/PPS splitter, `<= 4/s` `CreditPacer`, and the `ConsumedWatermark` credit cadence). Zero Node built-ins; runs identically in browsers and Node.
- `src/consumer.ts`: The browser consumer embedded as `app.js`. Exchanges the single-use `#boot=` fragment for an in-memory session token (`POST /api/session`), opens the WebSocket with subprotocols `device-slot-screen.v1` + `auth.<token>`, decodes H.264 Annex-B video through its own WebCodecs `VideoDecoder` loop (`src/decoder.ts`: decode queue <= 2, <= 4 outstanding, a bounded ingress in front, keyframe jump on overflow, generation-tagged outputs), splits prepended SPS/PPS from keyframes, ignores redundant same-epoch repeat SPS/PPS mid-GOP, renders to `<video>` via `InsertableStreamVideoFrameRenderer` (with `BitmapVideoFrameRenderer` fallback), observes frames via `requestVideoFrameCallback`, credits consumed frames every 2 frames or 40 ms, asks for a fresh keyframe on a visibility resume, maps pointer and wheel events to active-epoch `touch`/`scroll` input records, and exposes `window.__dsScreen` for automated latency measurement. Its `ScreenShell` is the human control surface: status bar (connection, device, rights, lease countdown from `GET /api/state`, release button via `POST /api/release` after a confirm dialog), navigation buttons (Back via `back_or_screen_on`, Home, Recents, volume, power), a text box, keyboard routing while the screen has focus, and orientation-aware layout that refits on every hello (rotation bumps the epoch). A `view` session gets no controls and sends no input.
- `src/shell.ts`: DOM-free helpers shared by the shell and Node tests: screen fitting and orientation, browser key to Android keycode/meta mapping, wheel pixels to clamped scroll axes, UTF-8 splitting at the 300-byte `text` limit, and the countdown format.
- `src/ui/index.html`, `src/ui/app.css`: The page shell, served as `/` and `/app.css` under a strict CSP (`script-src 'self'`, `style-src 'self'`, `connect-src 'self' ws://127.0.0.1:<port>`, `frame-ancestors 'none'`).
- `scripts/build-embed.mjs`: Deterministic `esbuild` bundle (minified, no sourcemap) into `internal/screenui/assets/{app.js,index.html,app.css}` plus `sources.json`, the SHA-256 manifest of every repository-owned input and output.
- `test/wire_conformance.test.ts`: Verifies every positive and negative vector in `internal/screen/testdata/wire_vectors.json` byte-for-byte.
- `test/shell.test.ts`: Unit tests for `src/shell.ts` (run with the conformance suite).
- `test/chromium_e2e.test.ts`: Builds `device-slot` and the Go `screen.sock` harness (`TestScreenBrowserHarness`), runs the real `device-slot screen ui --no-open`, opens headless Chromium on its single-use URL, proves WebCodecs H.264 decode & display, dispatches real mouse clicks that traverse WS -> Go bridge -> `screen.sock` -> `Session` -> `ControlWriter` -> fake `scrcpy-server`, measures pointer-to-displayed-marker latency, checks the bridge's boot/Host/Origin/session-token refusals and view-rights input refusal, and asserts clean exits on SIGTERM and session end. The shell tests drive every control through the page (navigation buttons, text box, keyboard, wheel) and assert the exact scrcpy control messages the fake device decoded, rotate the fake device (`DEVICE_SLOT_SCREEN_HARNESS_ROTATE_FILE`) and assert the portrait relayout and post-rotation touch geometry, check that a `view` page shows no controls and sends nothing, and exercise the countdown and confirm-then-release flow against `TestScreenUIPageHarness` (a real `internal/screenui` server with a fake lease).

## Drift guard

The embedded assets must always be built from these sources:

- `npm run build` rewrites `internal/screenui/assets/` byte-identically from unchanged sources, so `npm run build && git diff --exit-code` proves zero drift.
- `go test ./internal/screenui` (part of `make gate`, no Node needed) checks `sources.json` against the current sources, the committed assets, and the bytes compiled into the binary.

After editing anything under `src/` (or `package.json`, `package-lock.json`, `scripts/build-embed.mjs`), run `npm run build` and commit `internal/screenui/assets/`.

## Running Tests

```sh
cd tests/screen-browser
npm ci
npx playwright install chromium
npm test
```

Individual test scripts:

- `npm run typecheck`: strict TypeScript checks for both Node (`tsconfig.json`) and browser (`tsconfig.browser.json`) targets.
- `npm run build`: compiles Node TypeScript (`dist/`) and rebuilds the embedded WebUI assets (`internal/screenui/assets/`).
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
