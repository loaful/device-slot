# v0.4.0 Two-Path 200+ MiB Real APK E2E Evidence (Goal 04)

This document records operator acceptance measurements for `device-slot` v0.4.0 installing the same real `225.22 MiB` Android APK from the Caller Mac onto the physical USB Android phone attached to the Provider Mac across three fresh owner-approved grants:

1. Forced relay (`--transport relay --no-stun`)
2. Direct LAN (`--transport direct --direct-timeout 15s`)
3. Auto fallback with UDP blocked (`--transport auto --no-stun --direct-timeout 5s`, converging to `relay`)

All runs used interactive browser approval (`lend accept --gui`) with the owner clicking Grant on the Provider Mac for each session. No hostnames, IP addresses, phone serials, package names, account identifiers, dotted app version strings, or home paths appear in this report.

## 1. Build, Broker, and Test Environment

| Item | Measured Value |
|---|---|
| Base commit SHA | `128b0a76eb5b638018553201dc2ae23f7e588d73` |
| Build version | `0.4.0-rc1` (`go1.27.4`, `CGO_ENABLED=0`, `darwin/arm64`, `-trimpath`) |
| Binary size (identical on both Macs) | `13,569,586` bytes (`12.94 MiB`) |
| Binary SHA-256 (verified on both Macs) | `acf5be9f16d0804944d54ba73286646077d4d400d6300ca9ace036ecb6110165` |
| Cloudflare Worker deployment (`deploy/cf-broker` at base SHA) | Version ID `9f8c0cb2-d639-464a-a446-9551563be454` (`68.95 KiB` upload / `18.65 KiB` gzip) |
| Worker pre-deploy test suite (`npm ci && npm test`) | PASS (`tsc`, config validation, `70/70` unit tests, `5/5` `/open` page tests) |
| Worker live endpoint verification | `/slot/healthz` HTTP `200`; `/slot/v1/status` HTTP `200` v0.4.0 shape (`active_channels: 0`, `active_lend_channels: 0`); `/slot/open` HTTP `200` (`23,572` B, zero retired v1 approval markers) |
| Network topology (Provider Mac <-> Caller Mac) | `lan` (shared private subnet with direct L2 host route on physical NICs; both Macs also run a proxy TUN interface excluded by `FilteredNet`) |
| Real APK payload (identical across all 3 grants) | `236,156,277` bytes (`225.22 MiB`), SHA-256 prefix `d3d0cb4189e9` |
| Target installed app `versionCode` (integer) | `554` (upgraded from `553` on the direct run; reinstalled as `554` on both relay runs) |

## 2. Summary Comparison Across Three Fresh Grants

| Metric | Grant 1: Forced `relay` | Grant 2: `direct` (`direct_lan`) | Grant 3: `auto` (UDP blocked -> `relay`) |
|---|---|---|---|
| Requested flags | `--transport relay --no-stun --ttl 30m` | `--transport direct --direct-timeout 15s --ttl 15m` | `--transport auto --no-stun --direct-timeout 5s --ttl 30m` |
| Committed path | `relay` | `direct_lan` | `relay` |
| `fallback_reason` | `forced_relay` | *(none)* | `ice_timeout` |
| APK size & SHA-256 prefix | `236,156,277` B (`225.22 MiB`), `d3d0cb4189e9` | `236,156,277` B (`225.22 MiB`), `d3d0cb4189e9` | `236,156,277` B (`225.22 MiB`), `d3d0cb4189e9` |
| `adb install -r` exit / output | Exit `0`, `Performing Streamed Install` -> `Success` | Exit `0`, `Performing Streamed Install` -> `Success` | Exit `0`, `Performing Streamed Install` -> `Success` |
| Installed `versionCode` | `554` | `554` | `554` |
| Install elapsed time | `521.891 s` (`8m 41.9s`) | `26.464 s` | `592.229 s` (`9m 52.2s`) |
| Install goodput | `0.432 MiB/s` (`441.9 KiB/s`) | `8.510 MiB/s` (`8,714.6 KiB/s`) | `0.380 MiB/s` (`389.4 KiB/s`) |
| Concurrent `adb shell echo` verified | `324/324` (`0` failures) | `44/44` (`0` failures) | `338/338` (`0` failures) |
| Concurrent `shell` latency (p50 / p95 / max) | `1,014.03 ms` / `1,645.34 ms` / `4,368.27 ms` | `99.14 ms` / `138.97 ms` / `280.61 ms` | `1,042.68 ms` / `2,184.95 ms` / `4,545.75 ms` |
| Stall check (max <= `5,000 ms`) | PASS (`4,368.27 ms`) | PASS (`280.61 ms`) | PASS (`4,545.75 ms`) |
| Concurrent `adb logcat` lines (active 5 s buckets) | `8,269` lines (`105/105` buckets) | `1,318` lines (`6/6` buckets) | `8,822` lines (`119/119` buckets) |
| Worker `/v1/status` `active_channels` during transfer | `2` (`50/50` polls: `min=2`, `max=2`) | `0` (before, during, and after) | `2` (`57/57` polls: `min=2`, `max=2`) |
| ICE UDP sockets (`lsof -i UDP`) | `0` local (2 checks), `0` remote (pre-transfer + `7/7` mid-transfer polls) | Active QUIC/ICE pair on LAN | `0` local (2 checks), `0` remote post-fallback (pre-transfer + `7/7` polls) |
| `CloseReport` `cause` / `release_confirmed` | `caller_released` / `true` | `caller_released` / `true` | `caller_released` / `true` |

Compared against the v0.3.1 baseline (where a ~232 MiB APK failed twice mid-transfer with `65544-byte write failed` / `borrow_ended disconnected`), v0.4.0 completed all three `225.22 MiB` installs with zero disconnects, exact caller/provider byte symmetry, clean `caller_released` teardown, and a `19.7x` speedup on `direct_lan` (`26.464 s` vs `521.891 s`).

## 3. Detailed Run Records and `CloseReport`s

### 3.1 Grant 1 — Forced Relay (`--transport relay --no-stun --ttl 30m`)

- **Pre-transfer and mid-transfer socket hygiene**: `lsof -nP -a -p <pid> -i UDP` returned zero sockets on the Provider Mac (pre-transfer and pre-release) and zero sockets on the Caller Mac (pre-transfer and across `7/7` periodic mid-transfer polls), confirming ICE was never constructed under forced relay.
- **Worker channel accounting**: live `/slot/v1/status` polling returned `active_channels = 2` (`data` and `ctl` lanes) and `active_lend_channels = 0` across all `50/50` polls during transfer, then `active_channels = 0` immediately after `borrow release`.
- **Concurrent shell latency note**: measured HTTPS TTFB to the deployed Cloudflare Worker through the local proxies on both Macs was `483 ms` (Caller Mac) and `603 ms` (Provider Mac), giving a `~500–650 ms` end-to-end RTT. Because each `adb shell echo` invocation performs two sequential ADB smart-socket round-trips (`host:transport` + `shell:echo`), its idle baseline over this proxied WAN relay is *inferred* from Worker TTFB to be `~1,000 ms` (not directly measured via an idle `adb shell` sample). Under full `225.22 MiB` bulk saturation, `p50` was `1,014.03 ms` and `p95` was `1,645.34 ms` (exceeding the nominal `1,000 ms` `p95` target on this proxied WAN link), with zero failures (`324/324`) and zero stalls over `5 s` (`max = 4,368.27 ms`).
- **Concurrent logcat**: `8,269` lines flowed across all `105/105` 5-second buckets spanning the `521.891 s` install window.
- **`CloseReport` (redacted)**:
  - **Caller**: `cause=caller_released`, `phase=teardown`, `path=relay`, `fallback_reason=forced_relay`, `ws_close_code=1000`, `tx_bytes=236,489,945`, `rx_bytes=1,331,613`, `streams_opened=655`, `setup_ms=1,984`, `duration_ms=558,360`, `last_auth_rx_age_ms=0`, `release_confirmed=true`.
  - **Provider**: `cause=caller_released`, `phase=active`, `path=relay`, `fallback_reason=forced_relay`, `tx_bytes=1,331,613`, `rx_bytes=236,489,945`, `streams_opened=655`, `setup_ms=1,951`, `duration_ms=558,004`, `last_auth_rx_age_ms=1`.
- **Spec §9 C3 WebSocket frame accounting**:
  - *Directly measured*: byte-symmetric encrypted payload counters (`236,489,945` B caller->provider, `1,331,613` B provider->caller), `streams_opened=655`, `ws_close_code=1000`, and Worker `active_channels=2` throughout transfer. The shipped CLI `CloseReport` schema does not expose raw per-direction WebSocket frame counts.
  - *Derived estimate (not directly measured on the live Worker)*: applying the Goal 02 measured framing ratios (`~32.1` c2h data frames/MiB and `40.22–54.1` total frames/MiB from `docs/evidence/v040-relay-session-stack.md`), a `225.22 MiB` upload corresponds to approximately `~7,230` c2h data frames and `~9,100–12,200` total frames across both directions (`~4.5%–6.1%` of `DATA_MAX_FRAMES = 200,000` and `~22.0%` of `DATA_MAX_BYTES = 1 GiB`).

### 3.2 Grant 2 — Direct LAN (`--transport direct --direct-timeout 15s --ttl 15m`)

- **Path and broker isolation**: committed `path = direct_lan` in `549 ms` (Caller) / `383 ms` (Provider). Live `/slot/v1/status` returned `active_channels = 0` and `active_lend_channels = 0` before transfer, while the direct session was active, and after release, confirming zero `/v1/data` relay traffic.
- **Install and concurrency**: `adb install -r` completed in `26.464 s` (`8.510 MiB/s` / `8,714.6 KiB/s`, including on-device APK verification and package installation), upgrading the installed package `versionCode` from `553` to `554`. No separate local USB `adb install -r` baseline was measured, so under Spec §9 C4 whether `8.510 MiB/s` is bounded by USB/on-device package install or QUIC transport remains unverified rather than triggered. Concurrent `adb shell echo` verified `44/44` tokens with `p50 = 99.14 ms`, `p95 = 138.97 ms` (well under the `1 s` target), and `max = 280.61 ms`. Concurrent `adb logcat` received `1,318` lines across all `6/6` 5-second buckets.
- **`CloseReport` (redacted)**:
  - **Caller**: `cause=caller_released`, `phase=teardown`, `path=direct_lan`, `tx_bytes=236,163,013`, `rx_bytes=247,678`, `streams_opened=95`, `setup_ms=549`, `duration_ms=59,915`, `last_auth_rx_age_ms=102`, `release_confirmed=true`.
  - **Provider**: `cause=caller_released`, `phase=active`, `path=direct_lan`, `tx_bytes=247,678`, `rx_bytes=236,163,013`, `streams_opened=95`, `setup_ms=383`, `duration_ms=59,907`, `last_auth_rx_age_ms=100`.

### 3.3 Grant 3 — Auto Fallback with UDP Blocked (`--transport auto --no-stun --direct-timeout 5s --ttl 30m`)

- **Reversible UDP-blocking mechanism**: the Caller Mac ran `borrow` in a detached SSH background session (`nohup`) whose parent SSH session exited before Grant, combined with `--no-stun`. Under macOS 15 Local Network Privacy, detaching from `sshd` causes the kernel to reject every outbound LAN UDP `sendto` with `EHOSTUNREACH`, blocking direct ICE without modifying any firewall, VPN, or proxy settings on either Mac.
- **Convergence and socket cleanup**: Caller attempted direct ICE, hit the `5 s` direct budget (`fallback_reason = ice_timeout`), closed all ICE sockets, signaled `path_choose{relay}`, and committed `path = relay`. Post-fallback `lsof -i UDP` verified `0` lingering UDP sockets on the Provider Mac (pre-transfer and pre-release) and `0` on the Caller Mac (pre-transfer and across `7/7` mid-transfer polls).
- **Install and concurrency**: `adb install -r` exited `0` (`Success`) in `592.229 s` (`0.380 MiB/s` / `389.4 KiB/s`), `versionCode = 554`. Concurrent `adb shell echo` verified `338/338` tokens (`0` failures) with `p50 = 1,042.68 ms`, `p95 = 2,184.95 ms` (same inferred `~1,000 ms` proxied WAN 2-RTT baseline as Grant 1, exceeding the nominal `1,000 ms` `p95` target), and `max = 4,545.75 ms` (zero stalls `> 5 s`). Concurrent `adb logcat` delivered `8,822` lines across all `119/119` 5-second buckets. Live `/slot/v1/status` reported `active_channels = 2` across all `57/57` polls during transfer and `0` after release.
- **`CloseReport` (redacted)** *(note: `setup_ms` measures only the committed relay-dial phase after `path_choose{relay}` per `internal/tunnel/mux.go`, excluding the preceding `5 s` direct ICE attempt)*:
  - **Caller**: `cause=caller_released`, `phase=teardown`, `path=relay`, `fallback_reason=ice_timeout`, `tx_bytes=236,498,051`, `rx_bytes=1,410,803`, `streams_opened=683`, `setup_ms=3,371`, `duration_ms=639,389`, `last_auth_rx_age_ms=0`, `release_confirmed=true`.
  - **Provider**: `cause=caller_released`, `phase=active`, `path=relay`, `fallback_reason=ice_timeout`, `tx_bytes=1,410,803`, `rx_bytes=236,498,051`, `streams_opened=683`, `setup_ms=3,382`, `duration_ms=639,002`, `last_auth_rx_age_ms=4`.

## 4. Operational Notes Observed During Acceptance

1. **Initial forced-relay harness timeout (`600 s`)**: the first forced-relay attempt used a `15m` lease and a `600 s` `subprocess.run` timeout in the operator measurement harness. At `~371 KiB/s` (near the `256 KiB` smux window BDP ceiling over `~650 ms` proxied RTT), the harness timed out before install completion (`tx_bytes = 224,081,906` total across the session, including ~93% of the APK plus a `5 MiB` follow-up `adb push` probe and framing, `streams_opened = 605`, zero tunnel errors, clean `caller_released` with `ws_close_code = 1000`). Raising the harness timeout to `1500 s` and requesting `--ttl 30m` resolved this cleanly in Grant 1 and Grant 3.
2. **macOS 15 Local Network Privacy on orphaned SSH children**: launching `device-slot borrow --transport direct` on the Caller Mac (macOS 15) detached via `nohup` and closing the parent SSH session caused the OS kernel to return `EHOSTUNREACH` on all outbound LAN UDP sends (verified with a minimal standalone `net.ListenUDP` + `WriteToUDP` A/B check). Running `borrow` inside a live persistent SSH session preserved `sshd` Local Network attribution and connected `direct_lan` in `~549 ms`.
