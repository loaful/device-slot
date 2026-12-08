# `tests/screen-browser` — Reference Browser Consumer & Chromium E2E Gate

Test-only TypeScript implementation of the [`device-slot-screen/1`](../../docs/screen-wire.md) wire codec, shared Go/TypeScript wire conformance tests, a WebCodecs reference browser consumer built on `@yume-chan/scrcpy-decoder-webcodecs`, a loopback HTTP/WebSocket bridge for `screen.sock`, and a headless Playwright Chromium end-to-end gate.

Nothing in this directory is compiled into or reachable from the shipped `bin/device-slot` binary. In v0.5.0, the platform WebUI backend owns the production browser leg (`spec.md` §1, §5 S1, H1).

## Architecture

```text
Chromium (<video> + requestVideoFrameCallback + pixel marker probe)
  │  @yume-chan/scrcpy-decoder-webcodecs (WebCodecsVideoDecoder + InsertableStreamVideoFrameRenderer)
  │  device-slot-screen/1 binary frames over ws://127.0.0.1:<port>/ws
  ▼
tests/screen-browser/src/bridge.ts (test-only loopback HTTP + WS bridge, 127.0.0.1 only)
  │  device-slot-screen/1 framed stream over AF_UNIX screen.sock (0600)
  ▼
device-slot screen.sock
  ├── Hermetic E2E (Goal 03): Go test harness (internal/screen/browser_harness_test.go)
  │     real internal/screen.Session + SocketServer -> fake upstream ADB + fake scrcpy-server v5.0.1
  └── Real device (Goal 05): `device-slot screen serve --serial <serial>` or `borrow --hold`
```

### Files

- `src/wire.ts`: Pure TypeScript `device-slot-screen/1` codec (all 6 record types, big-endian framing, size caps, strict unknown-field JSON rejection, lossless `BigInt` 64-bit integers for `seq`/`pts_us`/`id`/`credit_seq`/`nonce`/`echo_nonce`/`pointer_id`, Annex-B SPS/PPS splitter, and `<= 4/s` `CreditPacer`). Zero Node built-ins; runs identically in browsers and Node.
- `src/consumer.ts`: Reference browser consumer bundled into `dist/consumer.js`. Decodes H.264 Annex-B video via `@yume-chan/scrcpy-decoder-webcodecs` (not `@yume-chan/scrcpy`, whose protocol ends at scrcpy 3.3.3), splits prepended SPS/PPS from keyframes, ignores redundant same-epoch repeat SPS/PPS mid-GOP, renders to `<video>` via `InsertableStreamVideoFrameRenderer` (with `BitmapVideoFrameRenderer` fallback), observes frames via `requestVideoFrameCallback`, samples rendered pixels, paces credits, maps pointer events to active-epoch `touch` input records, and exposes `window.__dsScreen` for automated latency measurement.
- `src/bridge.ts`: Test-only loopback (`127.0.0.1`) HTTP + WebSocket bridge attaching to any `screen.sock` path via `--socket` or `DEVICE_SLOT_SCREEN_SOCKET`. Enforces exact `Host`, exact `Origin`, and a per-instance 256-bit random session token on `/ws` upgrades; `/healthz` returns `{"ok":true}` without exposing host paths.
- `test/wire_conformance.test.ts`: Verifies every positive and negative vector in `internal/screen/testdata/wire_vectors.json` byte-for-byte.
- `test/chromium_e2e.test.ts`: Spawns the real Go `screen.sock` harness (`TestScreenBrowserHarness`), opens headless Chromium against the loopback bridge, proves WebCodecs H.264 decode & display, dispatches real mouse clicks that traverse WS -> `screen.sock` -> `Session` -> `ControlWriter` -> fake `scrcpy-server`, measures pointer-to-displayed-marker latency using `requestVideoFrameCallback` + pixel color transitions (red <-> green), and asserts zero leaked child processes.

## Running Tests

```sh
cd tests/screen-browser
npm ci
npx playwright install chromium
npm test
```

Individual test scripts:

- `npm run typecheck`: strict TypeScript checks for both Node (`tsconfig.json`) and browser (`tsconfig.browser.json`) targets.
- `npm run build`: compiles Node TypeScript (`dist/`) and bundles `src/consumer.ts` -> `dist/consumer.js` with `esbuild`.
- `npm run build && npm run test:conformance`: runs only the shared wire conformance vector suite against `internal/screen/testdata/wire_vectors.json` (`test:conformance` runs compiled `dist/`).
- `npm run build && npm run test:e2e`: runs only the Playwright headless Chromium E2E tests against the real Go `screen.sock` harness (`test:e2e` runs compiled `dist/`).

## Conformance Vectors

The single source of truth for cross-language wire conformance is [`internal/screen/testdata/wire_vectors.json`](../../internal/screen/testdata/wire_vectors.json). Run both sides:

```sh
# Go side
go test -race -count=1 ./internal/screen/...

# TypeScript side
cd tests/screen-browser && npm run build && npm run test:conformance
```

## Reusing Against a Real Device `screen.sock` (Goal 05 Direction B)

To measure real-device browser pointer-to-displayed-marker latency on a booted Android emulator or physical USB phone:

1. Start a local screen session with `device-slot` and capture its `socket` path:

   ```sh
   device-slot screen serve --serial <serial> --json
   ```

2. Attach the test-only loopback bridge to that `screen.sock` (via `--socket` or `DEVICE_SLOT_SCREEN_SOCKET`):

   ```sh
   cd tests/screen-browser
   npm run build
   node dist/src/bridge.js --socket /path/to/screen.sock --port 0
   ```

   The bridge prints one JSON line to stdout (carrying the per-instance `#token=` fragment URL):

   ```json
   {"url":"http://127.0.0.1:54321/#token=<64-hex-token>","origin":"http://127.0.0.1:54321","ws_url":"ws://127.0.0.1:54321/ws?token=<64-hex-token>","token":"<64-hex-token>","port":54321}
   ```

3. Open `url` in Chromium (interactively or via Playwright) and drive/measure using `window.__dsScreen`:
   - `window.__dsScreen.getState()` — connection state, active `HelloMessage`, `rendererKind`, `echoRttMs`, `videoFrameCallbacks`, `lastInputAck`, `errors`.
   - `window.__dsScreen.measureEcho()` — fresh authenticated echo RTT sample.
   - `window.__dsScreen.samplePixel(nx, ny)` — `[r, g, b]` pixel value at normalized `(nx, ny)` coordinates.
   - `window.__dsScreen.waitForPixelMarker(filter, timeoutMs)` / `window.__dsScreen.waitForNextMarkerAfterPointerDown(filter, timeoutMs)` — resolves on the next `requestVideoFrameCallback` matching the pixel marker predicate and returns `pointerToDisplayedMs`.

Send `SIGINT` or `SIGTERM` to stop the bridge cleanly.
