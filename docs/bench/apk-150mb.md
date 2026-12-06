# 150 MB APK Hardware Delivery Benchmark (Tier B)

Device, app, and lease identifiers and non-loopback interface addresses use placeholders. The report gives the CPU family and records the measured results.

## Summary Verdict

| Trial | Status / Verdict | Measured Upload Throughput (Median / Range) | Install Timings (Upload Med / Commit Med / Total Install Med / Full `exec` Med) | vs Local Baseline (`36.50 MB/s`) | Path Switches / Errors | Lease Deadline Fit |
|---|---|---|---:|---:|---:|---|
| **Local USB Baseline** (7 interleaved runs) | Reference baseline | **36.50 MB/s** (`36.17–37.32`, `34.81 MiB/s`) | `3.893 s` / `1.271 s` / **5.132 s** / `5.226 s` | `100.0%` | `—` / `0` | Measured `142.08 MB` finished in `5.23 s` med (`5.54 s` max) inside default `30m` (`1800 s`) lease |
| **Trial 1 — Hermetic Direct (`--transport p2p`)** (7 interleaved runs) | **PASS** (`>= 25 MB/s` and `>= 60%`) | **36.65 MB/s** (`36.26–37.11`, `34.96 MiB/s`) | `3.876 s` / `1.273 s` / **5.179 s** / `5.451 s` | **100.4%** (no measurable upload difference) | `0` switches / `0` errors | Measured `142.08 MB` finished in `5.45 s` med (`5.69 s` max) inside default `30m` (`1800 s`) `isolated_network` lease (linear `150.00 MB` projection: `~5.63 s`); `shared_uid` deadline fit is **`unverified`** (Reserved) |
| **Trial 2 — Confirmed WAN Direct** | **`unverified`** | `unverified` | `unverified` | `unverified` | `unverified` | `unverified` — blocked by Reserved item: **creating or joining a real tailnet and its ACL or keys** |
| **Trial 3 — Bandwidth-Capped Relay** | **`unverified`** | `unverified` | `unverified` | `unverified` | `unverified` | `unverified` — blocked by Reserved items: **deploying the relay on the bandwidth-capped VPS** and **the relay pass ratio and the `shared_uid` deadline** |

- **Primary finding (Trial 1 vs Local USB Baseline):** Over `n = 7` interleaved rounds on physical phone `USB0001`, upload throughput through the hardened direct transport (`DirectStack`/`DirectBind`/`DirectUDPListener` WireGuard UDP + `tunnel` AES-256-GCM + `yamux-8m` + `adbadapter` + `adbbridge`) is **36.65 MB/s** median (`36.26–37.11 MB/s`, SD `0.29 MB/s`, `0` errors) versus **36.50 MB/s** local USB (`36.17–37.32 MB/s`, SD `0.45 MB/s`, `0` errors) — **no measurable upload throughput difference** (`100.4%` of local baseline; the `+0.16 MB/s` gap is `< 0.5×` the run-to-run SD), likely bound by the shared USB 2.0 / on-device flash write ceiling rather than the direct tunnel.
- **Like-for-like `exec` session overhead:** Both local and direct runs execute symmetrically through `device-slot exec` (default `30m` TTL) wrapping the same child helper process. Subtracting inner install time from outer `device-slot exec` wall time (`exec_wall_sec - total_sec`) gives **`0.095 s`** median (`0.092–0.108 s`) on local versus **`0.264 s`** median (`0.259–0.276 s`) on direct — **`+0.169 s`** net direct session setup/teardown overhead (including **`83 ms`** median direct UDP discovery).
- **Symmetric stock `adb install -r` cross-check (`n = 3` interleaved rounds per path):** Inner `adb install -r` wall time is `4.994 s` median (`4.970–5.186 s`, `28.45 MB/s` eff) on local versus `5.131 s` median (`5.090–5.148 s`, `27.69 MB/s` eff) on direct; outer `device-slot exec` overhead matches staged runs identically (`0.094 s` local vs `0.265 s` direct, `+0.171 s` net, `0` errors).
- **Units:** Throughout this report, `MB/s` uses decimal megabytes (`1 MB = 10^6 bytes`) matching spec §7 and [`docs/bench/transport.md`](transport.md); binary `MiB/s` (`1 MiB = 2^20 bytes`) is shown in parentheses. Component medians (`upload`, `commit`) and `total_sec` medians come from separate rows and are reported independently rather than summed.

---

## Test Harness, Exclusivity Protection, Hardware, and Link Conditions

- **Harness:** [`internal/tsnetdirect/bench_apk_hardware_test.go`](../../internal/tsnetdirect/bench_apk_hardware_test.go) (`TestHardwareAPKBenchmarkTierB` + `TestHardwareAPKStagedChildHelper`, both strictly opt-in via `DEVICE_SLOT_RUN_HW_BENCH=1`; default `go test -race ./...` skips both and runs hermetic unit/deadline tests only).
- **Authoritative exclusivity protection (how competing writers were excluded):**
  - Before invoking `go test`, the runner acquired an authoritative live lease in the host's active legacy lease domain (`~/.adb-slot`): `adb-slot lease --serial USB0001 --owner g05-hw-bench --ttl 20m` (`lease_id: sl-00000001`, expires `2026-12-06T16:32:18Z`), released automatically via `EXIT` trap after the run (confirmed `~/.adb-slot/leases` empty afterward; `~/.device-slot` remained absent/untouched).
  - `TestHardwareAPKBenchmarkTierB` resolves active legacy and native host lease domains (including `ADB_SLOT_STATE_DIR` / `DEVICE_SLOT_STATE_DIR` overrides and default `~/.adb-slot` / `~/.device-slot`), verifies read-only that the outer reservation lives in an active domain with remaining lifetime covering the benchmark window (`>= 5m`), revalidates the same outer `lease_id` generation before every run and after Run 20, and confirms zero competing leases in any other candidate domain and `0` competing `adb-slot` or `device-slot provider|exec|devtools` processes. *(The 20-run dataset below was collected under the live `20m` outer reservation `sl-00000001` in `~/.adb-slot` with pre-run and post-run checks and `0` competing writers; the additional active-override, per-run generation revalidation, binary manifest, and child-lease guards were subsequently added to the reusable harness and verified with a 1-round staged + 1-round stock live hardware smoke run on `USB0001` plus hermetic `-race` tests.)*
  - Inside that outer reservation, the Local USB vs Direct comparison ran against isolated temporary state directories under `/tmp/ds-hw-*` so both sides exercised real `device-slot` leases (`pool.lock`, fences, `provider.Daemon`, default `30m` TTL) without mutating `~/.adb-slot` or `~/.device-slot`.
- **Contract boundary enforcement in harness.** The recorded run used an approved `(serial, package, apk_sha256)` tuple compiled into the harness. The current harness requires the operator to supply that tuple through `DEVICE_SLOT_HW_ENROLLMENT_FILE`. It verifies the package in the APK's binary `AndroidManifest.xml`, confirms the target is an online physical USB device (`usb:` transport property present, non-`emulator-*`, `ro.kernel.qemu != 1`), and checks that the enrolled app is installed (`pm path` and non-empty `lastUpdateTime`) so every run is an in-place `-r` update. The child helper independently verifies `DEVICE_SLOT_RUN_HW_BENCH=1`, the approved workload tuple and APK manifest, the active outer reservation generation, the active inner `device-slot` lease matching `ADB_SLOT_LEASE`, and a live `0500`-confined Unix domain socket in direct mode.
- **Reproduction command (hardened production `TSNET_BUILD_TAGS`, non-`-race`).** Set `HW_SERIAL`, `HW_PACKAGE`, `HW_APK_PATH`, and `HW_APK_SHA256` to the approved workload. Set `HW_ENROLLMENT_FILE` to the absolute path of the operator-approved JSON file with `serial`, `package`, and `apk_sha256`.
  ```sh
  TSNET_TAGS="$(awk -F'[?]= ' '/^TSNET_BUILD_TAGS/{print $2}' Makefile)"
  adb-slot lease --serial "$HW_SERIAL" --owner g05-hw-bench --ttl 20m || exit "$?"
  trap 'adb-slot release "$HW_SERIAL" --owner g05-hw-bench' EXIT
  DEVICE_SLOT_RUN_HW_BENCH=1 \
    DEVICE_SLOT_HW_SERIAL="$HW_SERIAL" \
    DEVICE_SLOT_HW_APK="$HW_APK_PATH" \
    DEVICE_SLOT_HW_PACKAGE="$HW_PACKAGE" \
    DEVICE_SLOT_HW_ENROLLMENT_FILE="$HW_ENROLLMENT_FILE" \
    DEVICE_SLOT_HW_EXPECTED_SHA256="$HW_APK_SHA256" \
    DEVICE_SLOT_HW_OUTER_LEASE_ROOT="${HOME}/.adb-slot" \
    DEVICE_SLOT_HW_OUTER_OWNER=g05-hw-bench \
    DEVICE_SLOT_HW_ROUNDS=7 \
    DEVICE_SLOT_HW_STOCK_ROUNDS=3 \
    go test -tags "$TSNET_TAGS" -v -count=1 -timeout 20m \
      -run '^TestHardwareAPKBenchmarkTierB$' ./internal/tsnetdirect
  ```
- **Device under test:** Enrolled physical Android phone `USB0001` (Android `13` / SDK `33`), connected via USB (`ioreg`: `bcdUSB = 0x0200` USB 2.0, `Device Speed = 2` High-Speed, raw signaling rate `480 Mbps`).
- **Host & toolchain:** Apple Silicon host (`darwin/arm64`, 15 logical CPUs, 24 GiB RAM), `go1.27.4`, stock `adb 37.0.1-15733141` (`1.0.41`), host load average `{3.16–6.39}` across the 2m24s run.
- **Measured APK:** An APK for the installed app (`com.example.app`, signed for in-place update `-r`), **`142,076,168` bytes** (`142.08 MB` decimal / `135.49 MiB`). Uninstalled nothing and cleared no data.
- **Upload vs commit separation:** Primary rounds (`Round 1–7`) stream over `abb_exec:package` inside the child process, split into:
  1. `abb_exec:package\0install-create\0-r\0-S\0142076168` (`create_sec`)
  2. `abb_exec:package\0install-write\0-S\0142076168\0<session>\0base.apk\0-` (`upload_sec` — timer stops only after `PackageInstallerService` replies `Success: streamed 142076168 bytes`)
  3. `abb_exec:package\0install-commit\0<session>` (`commit_sec` — on-device `PackageManager` verification and swap)
- **Interleaving:** Rounds alternate starting order (`local → direct` on odd rounds, `direct → local` on even rounds) with a `1.2 s` cooldown between runs so thermal drift, flash caching, and Android's 1-second `lastUpdateTime` granularity favor neither side.
- **Link conditions (Trial 1):** Controlled local `testcontrol` + local DERP + routing-only broker + hardened `DirectStack` host node (`100.64.0.1:7631`) on the same host over real OS UDP sockets (`udp4`/`udp6`, `< 1 ms` RTT, `0%` packet loss). Wire compression is disabled throughout (`permessage-deflate` off; `sendrecv_v2_{brotli,lz4,zstd}` omitted from `adbproto.SupportedFeatures`).

---

## Local Baseline & Trial 1 — Hermetic Direct Path

### Aggregate Statistics (7 Interleaved Staged Rounds + 3 Interleaved Stock `adb install -r` Cross-Check Rounds)

| Metric | Local USB Baseline (`n = 7`) | Trial 1 — Hermetic Direct (`n = 7`) | Direct vs Local |
|---|---:|---:|---:|
| **Upload throughput (decimal MB/s)** | **36.50** (mean `36.64`, SD `0.45`, range `36.17–37.32`) | **36.65** (mean `36.65`, SD `0.29`, range `36.26–37.11`) | **100.4%** |
| **Upload throughput (binary MiB/s)** | **34.81** (range `34.50–35.59`) | **34.96** (range `34.58–35.39`) | **100.4%** |
| **Upload time (`install-write`)** | **3.893 s** (SD `0.048 s`, range `3.807–3.928 s`) | **3.876 s** (SD `0.031 s`, range `3.829–3.918 s`) | `99.6%` |
| **`PackageManager` commit (`install-commit`)** | **1.271 s** (SD `0.149 s`, range `1.127–1.523 s`) | **1.273 s** (SD `0.140 s`, range `1.160–1.570 s`) | `100.2%` |
| **Session create (`install-create`)** | `0.009 s` (range `0.005–0.013 s`) | `0.011 s` (range `0.008–0.017 s`) | — |
| **Total install (`total_sec`, sum of child phases)** | **5.132 s** (SD `0.153 s`, range `5.014–5.444 s`) | **5.179 s** (SD `0.117 s`, range `5.053–5.410 s`) | `+0.047 s` (`+0.9%`) |
| **End-to-end effective throughput (`bytes / total_sec`)** | **27.68 MB/s** (range `26.10–28.34 MB/s`) | **27.43 MB/s** (range `26.26–28.12 MB/s`) | `99.1%` |
| **Full `device-slot exec` wall (`exec_wall_sec`, outer)** | **5.226 s** (range `5.106–5.538 s`) | **5.451 s** (range `5.317–5.686 s`) | `+0.225 s` |
| **Paired `exec` overhead (`exec_wall_sec - total_sec`)** | **0.095 s** (range `0.092–0.108 s`) | **0.264 s** (range `0.259–0.276 s`) | **`+0.169 s`** |
| **Direct discovery latency (`DirectDiscoveryMs`)** | `—` | **83 ms** (range `82–92 ms`) | — |
| **Stock `adb install -r` inner wall (`n = 3`)** | **4.994 s** (`28.45 MB/s` eff, range `4.970–5.186 s`) | **5.131 s** (`27.69 MB/s` eff, range `5.090–5.148 s`) | `+0.137 s` |
| **Stock `adb install -r` outer `exec` wall / overhead (`n = 3`)** | **5.088 s** / `0.094 s` (range `0.092–0.095 s`) | **5.399 s** / `0.265 s` (range `0.262–0.268 s`) | **`+0.171 s`** overhead |
| **Errors / failed runs** | **0 / 7** (`0 / 3` stock) | **0 / 7** (`0 / 3` stock) | — |

### Spec §7 Criterion & Lease Deadline Verdict (Trial 1)

1. **Throughput criterion (`>= 25 MB/s` AND `>= 60%` of local baseline):** **PASS.**
   - Raw upload median **`36.65 MB/s`** exceeds the `25.00 MB/s` floor by `+46.6%` (`min = 36.26 MB/s`, every run `> 25 MB/s`). Even end-to-end effective throughput including `PackageManager` commit (`27.43 MB/s` median, `26.26 MB/s` min) exceeds `25.00 MB/s`.
   - `60%` of the `36.50 MB/s` local USB baseline is `21.90 MB/s`; Trial 1 achieved **`100.4%`** (`36.65 / 36.50`).
2. **Underlay directness & host socket invariants:** **PASS.**
   - All 10 direct runs (`7` staged + `3` stock) reported `selected="p2p"`, direct UDP `CurAddr` (`127.0.0.1:58502`, `192.0.2.3:58502`, `198.51.100.168:58502`, or `203.0.113.61:58502`), `PeerRelay=""`, `22–23` underlay samples per transfer (`250 ms` cadence), **`0` observed path switches**, `0` mixed intervals, and `21–22` explicit inter-sample `unknown_intervals` (polling gaps between consecutive 250 ms samples).
   - Local DERP server counters confirmed **`0` non-disco (`other`) packets** across all 10 direct runs (`derp_other_delta = 0`), confirming alongside `DirectBind`/`DirectUDPListener`/`OnDERPRecv` that zero APK payload packets traversed DERP or PeerRelay between polls.
   - Host `DirectNode` added **`0` host TCP listeners** (`lsof` before/after delta `= 0`), and host `device-slot doctor --json` reported:
     ```text
     provider_direct_transport [ok]: tsnet direct overlay=100.64.0.1:7631 hardened_build=true measured_host_tcp_listeners=0 host_tcp_listeners=0 portmapper=off routing=off udp_sockets=[udp4:*:58502,udp4:*:60786,udp6:*:59769]
     ```
3. **Lease deadline fit (measured `142.08 MB` workload vs `150.00 MB` projection):**
   - **Measured workload (`142,076,168` bytes) under actual CLI default lease (`30m` / `1800 s`, `internal/cli/exec.go:73`, `internal/cli/remote.go:1838–1842`, `trust: isolated_network`):** **Finished well inside the lease** (`5.451 s` median full `exec` wall, `5.686 s` max vs `1800 s`, `> 300×` headroom).
   - **Unmeasured linear projection to exactly `150,000,000` bytes (`150.00 MB`):** Scaling the `3.876 s` median upload by `150,000,000 / 142,076,168` (`1.0558×`) gives `4.092 s` projected upload + `1.273 s` measured commit + `0.264 s` measured `exec` overhead ≈ **`5.63 s`** (projected, not directly measured with a `150,000,000`-byte APK).
   - **`shared_uid` lease deadline fit:** **`unverified`** — the `shared_uid` deadline is Reserved to the operator (Goal 05 BOUNDARIES, spec §5.5.2), and Trial 1 ran under `trust: isolated_network` (auto-approved), not `trust: shared_uid` (which requires per-grant host approval and a host-enforced non-renewable deadline).

### Benchmark Checklist Verification (`benchmark-checklist`)

1. **Limiter ("Why not double?"):** Local USB (`36.50 MB/s`) and hermetic direct (`36.65 MB/s`) produce statistically indistinguishable upload rates, and Tier A ([`docs/bench/transport.md`](transport.md)) already demonstrated `93.95 MB/s` over `yamux-8m` at `40 ms` RTT (`> 2.5×` above this rate). As context, `ioreg` reports a USB 2.0 High-Speed (`480 Mbps` = `60.0 MB/s` raw signaling rate) link to `USB0001`. Taken together, these point to the shared USB 2.0 transport and/or on-device flash write pipeline as the likely shared limiter (inference: no USB bus trace or on-device storage profiler was collected to separate USB bulk overhead from UFS flash write time). `PackageManager` commit (`1.27 s` median) accounts for `~25%` of total install wall time.
2. **Tuning & pre-report profiling:** Executed with hardened production `TSNET_BUILD_TAGS`, non-`-race` compilation, and production `yamux-8m` (`DefaultYamuxWindow = 8 MiB`, `64 KiB` AEAD frames). During the excluded pre-report exploratory run, calling TCP `CloseWrite()` on `abb_exec:package install-write` caused the local `adb` daemon to abort the stream before returning `Success: streamed ...`; matching stock `adb`'s `-S <size>` framing fixed the harness without altering production `device-slot` code.
3. **Physical limits:** `36.65 MB/s` (`293.2 Mbps`) is `61.1%` of USB 2.0's `480 Mbps` raw wire signaling rate and well within host loopback UDP and Apple Silicon AES-GCM throughput. Nothing exceeded physical limits.
4. **Errors:** `0` errors across all 14 primary staged installs and all 6 stock `adb install -r` cross-check installs (`20 / 20` succeeded; stock failures are counted in the harness verdict).
5. **Repeatability:** 7 interleaved rounds (`A/B`, `B/A`, …) with tight spread (`local` SD `0.45 MB/s` / `1.2%` CV; `direct` SD `0.29 MB/s` / `0.8%` CV).
6. **Relevance:** Measures end-to-end delivery of the real `142.08 MB` `com.example.app` APK onto physical hardware, plus stock `adb install -r` cross-check through `device-slot exec --transport p2p` across an OS process boundary.
7. **Work verified ("Did it even happen?"):** On all 14 staged runs (`Run 1–14`), `install-write` confirmed `Success: streamed 142076168 bytes` and `install-commit` returned `Success` (staged `total_sec` is the sum `create_sec + upload_sec + commit_sec`, excluding the sub-millisecond local `os.Open(apkPath)` between `install-create` and `install-write`). On all 6 stock cross-check runs (`Run 15–20`), `adb install -r` returned `Success`. Across all `20 / 20` runs, `dumpsys package com.example.app` confirmed `lastUpdateTime` strictly advanced, and on Round 1 (`Run 1, 2`) and Round 7 (`Run 13, 14`), `sha256sum` on the installed `/data/app/.../base.apk` matched the source APK digest.
8. **Thermal state:** Battery stayed at `100%` (`status: 5`), Android `Thermal Status` remained `0` (`NONE`) throughout, and battery temperature rose smoothly from `29.0°C` (Run 1) to `30.5°C` (Run 20) with zero throttling (battery hot-throttling threshold on this HAL is `80.0°C`).

---

## Trial 2 — Confirmed WAN Direct Path

- **Status:** **`unverified`**
- **Blocking Reserved item:** **`creating or joining a real tailnet and its ACL or keys`** (Goal 05 BOUNDARIES).
- **Required criterion when operator runs Trial 2 (spec §7):** 7 runs over a confirmed direct UDP path across a real tailnet WAN link (`CurAddr != ""`, `PeerRelay == ""`, `0` DERP/PeerRelay payload packets), achieving **`>= 25 MB/s` AND `>= 60%` of the local USB baseline (`>= 21.90 MB/s`)**; measured efficiency against the WAN link ceiling is reported as context only and cannot turn a miss into a pass. Per spec §7 (G5, C7), Trial 1's hermetic loopback/LAN direct result does **not** stand in for Trial 2.

---

## Trial 3 — Bandwidth-Capped Relay

- **Status:** **`unverified`**
- **Blocking Reserved items:** **`deploying the relay on the bandwidth-capped VPS`** and **`the relay pass ratio and the shared_uid deadline`** (Goal 05 BOUNDARIES).
- **Required protocol when operator runs Trial 3 (spec §7):**
  1. Declare the relay pass ratio cutoff, aggregation method (spec §7 proposes median of 7 paired ratios `>= 80%`, subject to operator decision), and intended `shared_uid` lease deadline **before** running the trial.
  2. Deploy `device-slot broker serve` on the bandwidth-capped VPS behind the shared-443 reverse proxy (buffering off, WebSocket compression off).
  3. Collect 7 runs of `device-slot exec --transport relay` paired with an independent same-direction reference transfer over the exact same caller↔bandwidth-capped VPS↔host endpoints around each run, reporting raw MB/s, upload and commit time, paired ratios, observed switches, spread, failures, thermal state, criterion verdict, and whether a complete 150 MB install finishes inside the operator-declared `shared_uid` deadline.
- **Prior link context (spec §5.5.3 / operator measurement, not a Trial 3 run):** The operator previously measured the bandwidth-capped VPS at `8.96 ms` RTT and `~3.5 Mbps` (`0.43 MB/s`), implying `~349 s` for a `150 MB` upload alone (plus `~1.3 s` on-device commit). Whether a complete 150 MB install fits a `shared_uid` lease over this relay depends directly on the `shared_uid` deadline the operator sets; if the deadline is shorter than `~355 s`, 150 MB installs will not fit on that relay path regardless of the paired ratio.

---

## Raw Per-Run Evidence (All 20 Interleaved Runs on `USB0001`)

### Primary Dataset — 7 Interleaved Staged `abb_exec` Rounds (`Run 1–14`)

| Run | Round | Path | Create | Upload (`install-write`) | Upload MB/s (MiB/s) | Commit (`install-commit`) | Total Install (Child) | Full `exec` Wall (Outer) | Effective MB/s | Underlay `CurAddr` (`PeerRelay=""`) | Samples / Switches / Unknown / Mixed | Discovery | DERP `other` Δ | Temp (°C) / Thermal | `lastUpdateTime` Advanced / Device SHA-256 | Host Load Avg | Errors |
|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---|---|---:|---:|---|---|---|---:|
| 1 | 1 | `local` | 0.011 s | 3.910 s | 36.33 (34.65) | 1.523 s | 5.444 s | 5.538 s | 26.10 | `—` | `—` | `—` | 0 | `29.0 → 29.0` / `0` | `23:57:19 → 00:12:28` / `matched` | `3.28 3.59 3.84` | 0 |
| 2 | 1 | `direct` | 0.008 s | 3.897 s | 36.46 (34.77) | 1.247 s | 5.151 s | 5.414 s | 27.58 | `192.0.2.3:58502` | `22 / 0 / 21 / 0` | 83 ms | 0 | `29.0 → 29.2` / `0` | `00:12:28 → 00:12:35` / `matched` | `3.16 3.56 3.82` | 0 |
| 3 | 2 | `direct` | 0.012 s | 3.829 s | 37.11 (35.39) | 1.570 s | 5.410 s | 5.686 s | 26.26 | `198.51.100.168:58502` | `23 / 0 / 22 / 0` | 92 ms | 0 | `29.2 → 29.0` / `0` | `00:12:35 → 00:12:42` / `—` | `3.30 3.58 3.83` | 0 |
| 4 | 2 | `local` | 0.009 s | 3.829 s | 37.11 (35.39) | 1.467 s | 5.305 s | 5.400 s | 26.78 | `—` | `—` | `—` | 0 | `29.0 → 29.0` / `0` | `00:12:42 → 00:12:49` / `—` | `4.07 3.74 3.88` | 0 |
| 5 | 3 | `local` | 0.005 s | 3.856 s | 36.84 (35.14) | 1.271 s | 5.132 s | 5.226 s | 27.68 | `—` | `—` | `—` | 0 | `29.0 → 29.2` / `0` | `00:12:49 → 00:12:56` / `—` | `4.30 3.79 3.90` | 0 |
| 6 | 3 | `direct` | 0.008 s | 3.856 s | 36.84 (35.14) | 1.315 s | 5.179 s | 5.451 s | 27.43 | `127.0.0.1:58502` | `22 / 0 / 21 / 0` | 83 ms | 0 | `29.2 → 29.2` / `0` | `00:12:56 → 00:13:03` / `—` | `4.04 3.75 3.88` | 0 |
| 7 | 4 | `direct` | 0.010 s | 3.858 s | 36.82 (35.12) | 1.357 s | 5.225 s | 5.484 s | 27.19 | `127.0.0.1:58502` | `23 / 0 / 22 / 0` | 82 ms | 0 | `29.2 → 29.2` / `0` | `00:13:03 → 00:13:10` / `—` | `4.02 3.75 3.89` | 0 |
| 8 | 4 | `local` | 0.009 s | 3.923 s | 36.22 (34.54) | 1.295 s | 5.227 s | 5.323 s | 27.18 | `—` | `—` | `—` | 0 | `29.2 → 29.5` / `0` | `00:13:10 → 00:13:17` / `—` | `3.86 3.73 3.87` | 0 |
| 9 | 5 | `local` | 0.007 s | 3.807 s | 37.32 (35.59) | 1.200 s | 5.014 s | 5.106 s | 28.34 | `—` | `—` | `—` | 0 | `29.5 → 29.5` / `0` | `00:13:17 → 00:13:24` / `—` | `4.22 3.80 3.90` | 0 |
| 10 | 5 | `direct` | 0.011 s | 3.918 s | 36.26 (34.58) | 1.273 s | 5.202 s | 5.465 s | 27.31 | `203.0.113.61:58502` | `23 / 0 / 22 / 0` | 83 ms | 0 | `29.5 → 29.7` / `0` | `00:13:24 → 00:13:31` / `—` | `5.64 4.10 4.00` | 0 |
| 11 | 6 | `direct` | 0.017 s | 3.876 s | 36.65 (34.96) | 1.160 s | 5.053 s | 5.317 s | 28.12 | `192.0.2.3:58502` | `22 / 0 / 21 / 0` | 84 ms | 0 | `29.7 → 29.7` / `0` | `00:13:31 → 00:13:38` / `—` | `6.15 4.23 4.05` | 0 |
| 12 | 6 | `local` | 0.009 s | 3.928 s | 36.17 (34.50) | 1.127 s | 5.064 s | 5.164 s | 28.06 | `—` | `—` | `—` | 0 | `29.7 → 29.7` / `0` | `00:13:38 → 00:13:44` / `—` | `6.39 4.36 4.10` | 0 |
| 13 | 7 | `local` | 0.013 s | 3.893 s | 36.50 (34.81) | 1.179 s | 5.085 s | 5.193 s | 27.94 | `—` | `—` | `—` | 0 | `30.0 → 30.0` / `0` | `00:13:44 → 00:13:51` / `matched` | `5.88 4.28 4.07` | 0 |
| 14 | 7 | `direct` | 0.015 s | 3.900 s | 36.43 (34.74) | 1.164 s | 5.079 s | 5.343 s | 27.97 | `203.0.113.61:58502` | `22 / 0 / 21 / 0` | 82 ms | 0 | `30.2 → 30.2` / `0` | `00:13:51 → 00:13:59` / `matched` | `5.65 4.26 4.07` | 0 |

### Stock `adb install -r` Cross-Check — 3 Interleaved Rounds (`Run 15–20`, Symmetric Child Timing)

| Run | Round | Path | `adb install -r` Wall (Child) | Full `exec` Wall (Outer) | `exec` Overhead | Effective MB/s | Underlay `CurAddr` (`PeerRelay=""`) | Samples / Switches / Unknown / Mixed | Discovery | DERP `other` Δ | Temp (°C) / Thermal | `lastUpdateTime` Advanced | Host Load Avg | Errors |
|---:|---:|---|---:|---:|---:|---:|---|---|---:|---:|---|---|---|---:|
| 15 | 1 | `local` | 4.970 s | 5.065 s | 0.095 s | 28.59 | `—` | `—` | `—` | 0 | `30.2 → 30.2` / `0` | `00:13:59 → 00:14:06` | `5.53 4.28 4.08` | 0 |
| 16 | 1 | `direct` | 5.131 s | 5.399 s | 0.268 s | 27.69 | `127.0.0.1:58502` | `22 / 0 / 21 / 0` | 83 ms | 0 | `30.2 → 30.2` / `0` | `00:14:06 → 00:14:13` | `5.33 4.26 4.07` | 0 |
| 17 | 2 | `direct` | 5.090 s | 5.355 s | 0.265 s | 27.91 | `192.0.2.3:58502` | `22 / 0 / 21 / 0` | 84 ms | 0 | `30.2 → 30.2` / `0` | `00:14:13 → 00:14:20` | `5.71 4.38 4.12` | 0 |
| 18 | 2 | `local` | 5.186 s | 5.278 s | 0.092 s | 27.40 | `—` | `—` | `—` | 0 | `30.2 → 30.5` / `0` | `00:14:20 → 00:14:27` | `6.22 4.51 4.16` | 0 |
| 19 | 3 | `local` | 4.994 s | 5.088 s | 0.094 s | 28.45 | `—` | `—` | `—` | 0 | `30.5 → 30.5` / `0` | `00:14:27 → 00:14:34` | `5.88 4.47 4.15` | 0 |
| 20 | 3 | `direct` | 5.148 s | 5.410 s | 0.262 s | 27.60 | `127.0.0.1:58502` | `22 / 0 / 21 / 0` | 82 ms | 0 | `30.5 → 30.5` / `0` | `00:14:34 → 00:14:41` | `5.43 4.42 4.13` | 0 |
