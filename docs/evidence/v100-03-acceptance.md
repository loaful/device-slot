# device-slot v1.0.0 Goal 03 Acceptance Matrix & Readiness Report (`docs/evidence/v100-03-acceptance.md`)

Records executed verification results for `03-v100-web-ui-craft-redesign-and-acceptance.md` (council spec §§9, 11, 12): the 4-pass Web UI craft redesign (`lendui`, `screenui`, `/open`), the full v1.0.0 verification matrix (`A1`–`A6`, `W1`–`W5`, `M1`–`M5`, `I1`, `C1`, `U1`, `D1`, `O1`), clean-tree `make dist` build checks, every miss observed during acceptance, and the v1.0.0 release readiness verdict.

## Host and Test Environment

- **Date (UTC):** `2026-12-18`
- **Host OS / Go:** macOS arm64, Go 1.27 (`CGO_ENABLED=0` cross-builds verified for `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`)
- **Node / Chromium:** Node.js + Playwright headless Chromium (`tests/screen-browser`), Vitest + Wrangler (`deploy/cf-broker`)
- **Xcode / CoreSimulator:** installed runtime `iOS 27.0 (27.0 - 24A5370g) - com.apple.CoreSimulator.SimRuntime.iOS-27-0` (`xcrun simctl list runtimes`)
- **Goal 03 code delta scope:** Web UI (`tests/screen-browser/src/`, `internal/screenui/assets/`, `internal/lendui/`, `internal/broker/openpage.html`, `deploy/cf-broker/src/openpage.ts`), Playwright/Vitest/Go UI tests, and `docs/design/v100-webui/`. Zero changes to `internal/ios`, `internal/ioscap`, `internal/ioshost`, `internal/wda`, `internal/usbmux`, `internal/tunnel`, `internal/p2p`, or `internal/session`.

## 4-Pass Web UI Craft Pipeline (`docs/design/v100-webui/README.md`)

> The design documents and screenshots named here were removed after the 2.1.0 redesign; read them at tag `v2.0.1`.

| Pass | Skills Loaded | Committed Artifact | Screenshot Set |
| --- | --- | --- | --- |
| Pass 1 | `interface-design`, `apple-design` | `docs/design/v100-webui/pass-1-direction.md` | `docs/design/v100-webui/screenshots/pass1-2/` (15 PNGs) |
| Pass 2 | `better-typography`, `better-layout`, `better-colors`, `viewport-audit` | `docs/design/v100-webui/pass-2-type-layout-color.md` | `docs/design/v100-webui/screenshots/pass1-2/` (15 PNGs) |
| Pass 3 | `emil-design-eng`, `fix-layout-shift`, `break-ui` | `docs/design/v100-webui/pass-3-engineering-cls-break.md` | `docs/design/v100-webui/screenshots/pass3/` (7 PNGs) |
| Pass 4 | `impeccable`, `interface-review` | `docs/design/v100-webui/pass-4-review-polish.md` | `docs/design/v100-webui/screenshots/pass4/` (15 PNGs) |

## Full Spec §11 Verification Matrix

### Hermetic Rows (`A1`–`A6`, `W1`–`W5`, `M1`–`M4`, `C1`, `U1`, `D1`)

| Row | Layer | Status | Fresh Executed Evidence |
| --- | --- | --- | --- |
| **A1** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/tunnel ./internal/lend` (inside `make gate`) — `TestTicketV2ValidityMatrixA1` (53 cells) and `TestV100MatrixA1RightsAndWDAEligibility` passed; field tampering fails Ed25519 verification. |
| **A2** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/lend` — `TestV100MatrixA2Lend7FiltersAndRequireScreen` passed (`device-slot-lend/7` ALPN, platform/kind filters, `require_screen` fail-closed). |
| **A3** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/lend` — `TestV100MatrixA3VirtualDeviceMutex` and picker/reserve lock-agreement tests passed under `-race` (`resource_locked` / `virtual_device_exclusive`). |
| **A4** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/lend ./internal/androidhost` — `TestV100MatrixA4RemoteAndroidEmulatorSession` passed (remote `emulator-*` session, Stop `<= 500 ms`, monotonic fence). |
| **A5** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/ios ./internal/ioscap ./internal/ioshost` and `go test -race -count=1 ./internal/cli -run '^TestBorrowAndIOSVerbsEndToEnd$'` — exact fake-`xcrun` argv, `--set <dir>`, never `booted`, screenshot temp file never `-`, archive confinement, process-group SIGKILL & join inside Stop barrier. |
| **A6** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/cli -run '^TestAdbSlotRetirementA6$'` and `make dist` tarball scan — `argv[0]="adb-slot"` runs as `device-slot`, zero `~/.adb-slot` / `ADB_SLOT_*` reads, Android exports `DEVICE_SLOT_LEASE`, `0` `adb-slot` entries across all 4 release tarballs. |
| **W1** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/usbmux` — binary XML plist framing, `htons` port encoding, USB-only filter, per-dial UDID re-resolution, error propagation to CLI-only. |
| **W2** | hermetic (`-race` + fuzz) | **PASS** | `go test -race -count=1 ./internal/wda` and `go test -race -fuzz=FuzzWDAAllowlistNeverEscapesTemplates -fuzztime=3s ./internal/wda` (**20,130** `-race` fuzz executions, 0 escapes) — fixed template allowlist, session-id regex, response body caps. |
| **W3** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/wda ./internal/ios ./internal/ioshost` — `TestMatrixW3OwnerStop1000Runs` (1,000 `-race` iterations) and startup/verification Stop barrier checks passed (`<= 500 ms`, `0` post-barrier bytes or WDA requests). |
| **W4** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/ios ./internal/ioshost` — zero surviving runner PIDs/listeners after Stop/release/expiry/orphan reap; stale fixed-port runner classifies as `udid_mismatch`/`port_in_use` -> CLI-only. |
| **W5** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/ios` — `TestMatrixW5LoopbackGateKillsWildcardAndEmptyRunner` passed (wildcard/LAN/empty `lsof` kills runner and degrades to `wda_unavailable(not_loopback)`). |
| **M1** | hermetic (`-race` + Node) | **PASS** | `go test -race -count=1 ./internal/screen ./internal/screenui` and `npm --prefix tests/screen-browser test` (99 conformance checks) — `device-slot-screen/2` + `device-slot-screen.v2` round-trip for `h264` and `mjpeg`; `screen/1` and invalid records fail closed. |
| **M2** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/screen` — depth-1 MJPEG mailbox, identical-frame skip with 1 Hz keepalive, input decoupled from blocked video, epoch-cut first JPEG delivery. |
| **M3** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/screen` and `go test -race -count=1 ./internal/cli -run '^TestScreenShotMJPEGPureGoAndCodecMismatch$'` — 2 h relay preset budget math, screen-only `screen_budget_exhausted`, pure-Go `screen shot`. |
| **M4** | hermetic (Chromium) | **PASS** | `npm --prefix tests/screen-browser test` — lazy renderer mount on `Hello.codec`, Canvas2D + `createImageBitmap`, `<= 1` decode in flight, `bitmap.close()` in `finally`, zero production readback, zero CSP violations. |
| **C1** | hermetic (`-race`) | **PASS** | `go test -race -count=1 ./internal/store ./internal/hostcap ./internal/lend ./internal/upgrade ./internal/ios ./internal/lendui ./internal/ioshost` and `go test -race -count=1 ./internal/cli -run '^TestMatrixC1'` — `lend/config.json` v1 with/without `ios_wda`, fail-closed unknown fields, atomic `0600`, `--dry-run` no-op, staged generations, pre-Grant eligibility. |
| **U1** | hermetic (Chromium + Vitest + Go) | **PASS** | `npm --prefix tests/screen-browser test` (99 conformance + 26 Playwright E2E), `npm --prefix deploy/cf-broker test` (70 Worker + 6 `/open` page), and `go test -race -count=1 ./internal/lendui ./internal/screenui ./internal/broker` — all 7 spec §9.4 viewports (`1920×1080`, `1440×900`, `1024×768`, `768×1024`, `844×390`, `390×844`, `320×568`) checked for zero horizontal overflow, WCAG AA contrast computed from `tokens.css`, keyboard-only Grant/Stop/Release (`<= 2` Tab Stop), `>= 44px` coarse targets, and zero CSP/console errors; `CLS === 0` and `0 px` geometry deltas verified at `1440×900`, `390×844`, and `320×568` (`screenui` `#stage` across all overlays/rotation/mobile drawer/diagnostics, `lendui` `#btn-grant` across physical/emulator virtual-device notice & `#btn-stop` on degraded link, `/open` panel & `#open` CTA across `ZH`/`EN`/`copy`/`launching`/`opened`/`invalid` at `1440×900`, `390×844`, `320×568`, AND `320×568 @ 200%` text zoom); `320px @ 200%` text zoom with unclipped keyboard-activatable Release on `screenui`; `prefers-reduced-motion`; interruptible pre-admission & failed-Stop retry; dedicated semantic `#active-status-announce` live region (zero RTT poll mutations); unified `Hello.input` dispatch; unchanged strict CSP & Host/Origin/token boundaries; byte-identical `/open` `<script>`. |
| **D1** | hermetic (`-race`) | **PASS** | `go test -count=1 ./internal/screenui ./internal/lendui ./internal/broker -run 'TestEmbeddedAssetsMatchSources|TestWorkerOpenPageDoesNotDrift'`, `go test -race -count=1 ./internal/cli -run '^TestSkillDoesNotDrift$'`, and `go test -race -count=1 ./internal/archtest` — all asset/worker/skill drift checks and AST ownership/boundary guards (`TestNoRetiredPoolOrTailscaleDeps`, `TestNoHardcodedUserHomePaths`, zero `os/exec` and zero unexpected TCP listeners) passed. |

### Simulator Rows (`I1`, `M5`, `DEVICE_SLOT_RUN_SIMULATOR=1`)

Because `xcrun simctl list runtimes` reported an installed runtime (`iOS 27.0 (27.0 - 24A5370g) - com.apple.CoreSimulator.SimRuntime.iOS-27-0`), both simulator rows were **executed** (not skipped). Both encountered misses during unattended overnight execution while macOS display sleep throttled headless CoreSimulator boot and Metal frame production (zero code in `internal/ios*`, `internal/wda`, or `internal/tunnel` changed in Goal 03):

| Row | Layer | Status | Executed Commands & Exact Observed Results |
| --- | --- | --- | --- |
| **I1** | real simulator (`DEVICE_SLOT_RUN_SIMULATOR=1`, `-race`) | **RAN — MISS (2/2 overnight runs)** | `DEVICE_SLOT_RUN_SIMULATOR=1 go test -v -race -count=1 -timeout 5m ./internal/ioshost -run '^TestV100MatrixI1RealSimulator$'` against `iOS 27.0` (`iPhone 17 Pro`). Both Run 1 (`58.87s`) and Run 2 (`53.73s`) failed at `v100_ios_driver_test.go:793` with `I1 Install: internal: io: read/write on closed pipe` while waiting for cold throwaway simulator boot under throttled headless CoreSimulator (~50s+ cold boot closing the test `smux` pipe before `Install` completed). Previously passed on an awake display in Goal 01 (`docs/evidence/v100-01-drivers-matrix.md`) with zero changes to `internal/ios*` or `internal/tunnel` since. |
| **M5** | real simulator (`DEVICE_SLOT_RUN_SIMULATOR=1`) | **RAN — MISS (2/2 overnight runs; partial progression on Run 2)** | `DEVICE_SLOT_RUN_SIMULATOR=1 go test -v -count=1 -timeout 10m ./internal/ioshost -run '^TestV100MatrixM5RealSimulatorWDA$'` against `iOS 27.0` (`iPhone 11`, WDA `v16.15.3`). **Run 1 (`156.75s`)**: built WDA `v16.15.3` in `21.731s`, booted simulator (`starting -> booting/migration -> ready`), failed at `wda_simulator_m5_test.go:174`: `StartWDARunner failed: wda_unavailable(runner_failed): simulator WDA runner exited before listening`. **Run 2 (`168.47s`)**: built WDA in `14.311s`, booted cleanly, verified `/usr/sbin/lsof` loopback-only on `127.0.0.1:8100` & `127.0.0.1:9100` (pid `29761`), verified `/status` `upgradedAt` & `iOS 27.0`, verified WDA session (`414×896 pt`), initial `screen/2` MJPEG shot (`828×1792`, `61,475 B`), and `screen/2` `home`/`swipe`/`tap`/`text` inputs; measured `direct_lan` (`414×896`, `0.20 fps`, `112,958 B` / `110.3 KiB`) and `direct_p2p` (`414×896`, `1.00 fps`, `97,583 B` / `95.3 KiB`); failed at `wda_simulator_m5_test.go:359` on `relay_turn` (`273×592`, `Epoch: 4`) receiving `0` MJPEG frames over `5.002s` while WDA `/status` stayed `Ready: true` (matching headless display-sleep CoreSimulator frame throttling; awake-host M5 measurements and `FBImageProcessor.m:85` quality-floor analysis remain recorded in `docs/evidence/v100-02-wda-screen-matrix.md`). |

### Operator Row (`O1`)

| Row | Layer | Status | Details |
| --- | --- | --- | --- |
| **O1** | operator (physical unlocked iPhone) | **RESERVED** | Reserved for est9's manual field verification per `BOUNDARIES`. Runbook shipped at `docs/evidence/v100-ios-physical-runbook.md` (`lend setup --apple-team-id`, profile trust, usbmux WDA, zero new Mac TCP listeners via `lsof -iTCP -sTCP:LISTEN`, relay & direct `--ui`, Stop `<= 500 ms`, CLI-only fallback). |

## Release Candidate Build (`make dist` — Reproducible)

Executed two consecutive `make dist` runs separated by `1.1s` from the clean committed tree (`f25cf83`, default `VERSION=v0.8.2` because git tag `v1.0.0` is Reserved), plus `TestDistScriptReproducible` inside `internal/cli` (`make gate`):

- **Bit-for-bit reproducibility (S3-1):** `scripts/dist.sh` normalizes tar member order (`LC_ALL=C` sorted), `uid`/`gid=0`, `uname`/`gname=""`, `mode` (`0755`/`0644`), `mtime=${SOURCE_DATE_EPOCH}` (defaulting to `git log -1 --format=%ct HEAD`), `USTAR` format, and `gzip` header `MTIME=0` (`00000000`). Both consecutive runs produced **byte-for-byte identical** tarballs and `SHA256SUMS` (`diff -u` empty):
  - `e0f8a69e3a6432d4390ec4ad3656a8436b74e58e58fb9bc3c516ce1503090d9b  device-slot_v0.8.2_darwin_amd64.tar.gz` (`7.5M`)
  - `5372127eb863dda9e70cef51fcda6b2a6285ca7a436f6f417ba6ea06baba9b21  device-slot_v0.8.2_darwin_arm64.tar.gz` (`7.0M`)
  - `6d1bd5c31f9f149d29c3d7ff4676439142992d75f27f7d7576651bd497e48bbf  device-slot_v0.8.2_linux_amd64.tar.gz` (`7.4M`)
  - `153595771397ca9a41e0db7f435f29d3453101cdc210d87ff897d9fc4d0d0ba8  device-slot_v0.8.2_linux_arm64.tar.gz` (`6.8M`)
- **Archive contents check (Row A6):** Every tarball contains only `device-slot`, `README.md`, `SKILL.md`, and `references/{commands,local-slots,provider,troubleshooting}.md` — **0** `adb-slot` entries.
- **Release tagging note:** Once est9 tags `v1.0.0` (Reserved), `VERSION=v1.0.0 make dist` produces the tagged v1.0.0 archives using the same verified reproducible script.

## Full Gate Verification (`f25cf83`)

All automated gates executed cleanly in one unbroken pass on `f25cf83` (after resolving `S3-1`–`S3-4`):

- **`make gate`:** **PASS** (exit `0`, `21m30s` — `go build`, `gofmt -l .`, `go vet ./...`, all 31 Go packages under `go test -race -count=1 -timeout 30m ./...` including `internal/cli` `1287.801s` and `TestDistScriptReproducible`, plus `verify-cli-contract.sh` `372/372` checks).
- **`npm --prefix tests/screen-browser test`:** **PASS** (exit `0` — 99 conformance + 26 Playwright E2E).
- **`npm --prefix deploy/cf-broker test`:** **PASS** (exit `0` — 70 Worker unit + 6 `/open` page).
- **Asset & Worker drift:** **PASS** (`TestEmbeddedAssetsMatchSources` in `internal/screenui` & `internal/lendui`, `TestWorkerOpenPageDoesNotDrift` in `internal/broker`).
- **Double `make dist` reproducibility diff:** **PASS** (`diff -u` empty across all 4 targets).

## Misses Observed During Goal 03 Acceptance

1. **Overnight real-simulator runs `I1` (2/2) and `M5` (2/2) under macOS display sleep:** Documented in the Simulator Rows table above. Re-run on an awake desktop before cutting the `v1.0.0` tag:
   ```bash
   DEVICE_SLOT_RUN_SIMULATOR=1 go test -v -race -count=1 -timeout 5m ./internal/ioshost -run '^TestV100MatrixI1RealSimulator$'
   DEVICE_SLOT_RUN_SIMULATOR=1 go test -v -count=1 -timeout 10m ./internal/ioshost -run '^TestV100MatrixM5RealSimulatorWDA$'
   ```
2. **Pre-existing parallel-load timing flakes in `internal/cli` on earlier `d72fe49` gate pass (cleared on `f25cf83`):** The initial `make gate` pass on `d72fe49` passed 30/31 Go packages and hit two real-time harness timing flakes (`TestHarnessGraceRows/F2relay36` and `TestHarnessGovernorRows/D1loss25`). Both passed 4/4 isolated under `-race`, and the subsequent full clean `make gate` pass on `f25cf83` passed all 31/31 packages and 372/372 CLI contract checks with exit `0`.
3. **Non-reproducible tarballs in initial `scripts/dist.sh` (`S3-1`, caught by `codex-02` on `f973e1c`, fixed in `f25cf83`):** Two consecutive `make dist` runs initially produced different tarball SHA-256 digests because `tar -czf` embedded live filesystem mtimes and gzip header timestamps while payload hashes were identical. Fixed `scripts/dist.sh` to normalize tar entries and gzip headers deterministically using `SOURCE_DATE_EPOCH` and added `TestDistScriptReproducible` (`internal/cli/dist_repro_test.go`).
4. **Cross-model review findings caught and resolved across Slices 1, 2, and 3 (`codex-02`):**
   - **Slice 1 (`S1-1`..`S1-9`):** eliminated `screenui` palette shadowing in `tokens.css`, async clipboard settlement on `/open`, iOS capability chip WDA gating (`S1-3`), mobile `#diagnostics` rights/link exposure + reserved row height (`S1-4`), `>= 44px` coarse targets (`S1-5`), AA placeholder contrast (`S1-6`), single-CRLF/bare-CR drift parity (`S1-7`), cross-platform `/open` copy (`S1-8`), and `transform`/`opacity`-only transitions (`S1-9`), followed by the user-approved ground-up visual redesign (`d453741`).
   - **Slice 2 (`S2-1`..`S2-5`):** fixed `< 768px` mobile `#rail` dock track + matching `#controls`/`#view-only-panel` `min-height` + full-width `.diag-val` (`S2-1`), added immediately reachable `#btn-stop-pending` + serialized Go `PhasePending` pre-admission Stop + independent `grantInFlight` retry state (`S2-2`), reserved responsive `/open` geometry across `1440×900`, `390×844`, and `320×568` (`S2-3`), unified advertised-op input dispatch across buttons, text form, and `#onKey` (`S2-4`), and bounded `#status-bar` grid tracks with percentage caps so `#release-btn` stays unclipped and keyboard-activatable at `320px @ 200%` text zoom (`S2-5`).
   - **Slice 3 (`S3-1`..`S3-4`):** reproducible `scripts/dist.sh` tarballs + `TestDistScriptReproducible` (`S3-1`), reserved mobile `#meta-rights` & `.consent-box` geometry on `lendui` at `390×844` and `320×568` (`S3-2`), zoom-aware `max(0px, 20rem - 100vw)` `/open` reserves keeping `0 px` `#open` & panel delta at `320×568 @ 200%` text zoom (`S3-3`), and dedicated `sr-only` `#active-status-announce` polite live region on `lendui` eliminating 1-Hz RTT poll mutations (`S3-4`).

## v1.0.0 Release Readiness Verdict

- **Ready (all automated gates, reproducible builds & Web UI craft criteria met on `f25cf83`):**
  - Full `make gate` (31/31 Go packages under `-race` + 372 CLI contract checks), all 18 hermetic §11 matrix rows (`A1`–`A6`, `W1`–`W5`, `M1`–`M4`, `C1`, `U1`, `D1`), 99 browser conformance checks, 26 Playwright Chromium E2E checks, 76 Cloudflare broker tests, all asset/worker/skill drift gates, and bit-for-bit reproducible 4-target `make dist` builds pass cleanly.
  - All 4 Web UI craft passes (`docs/design/v100-webui/README.md`) and 37 Chromium screenshots (`pass1-2`, `pass3`, `pass4`) are committed in-repo.
- **Pending operator steps before tagging `v1.0.0` (Reserved):**
  1. Re-run real simulator rows `I1` and `M5` with `DEVICE_SLOT_RUN_SIMULATOR=1` on an awake macOS session (to clear the overnight display-sleep CoreSimulator misses recorded above).
  2. Complete physical unlocked iPhone field verification Row `O1` (`docs/evidence/v100-ios-physical-runbook.md`).
  3. Merge stacked PRs to `main`, cut `v1.0.0` git tag, run `VERSION=v1.0.0 make dist`, publish GitHub Release, and update the Homebrew tap formula.
