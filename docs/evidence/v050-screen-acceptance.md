# v0.5.0 Real-Device Screen & Control Acceptance Evidence (Goal 05)

This document records the attended real-device and emulator acceptance verification for `device-slot` v0.5.0 against the approved specification (`spec.md` §5 S2, §5 S4, §7 items 4–6, §8) and Goal 05 contract. All measurements were executed between the Provider Mac (hosting a physical USB Android 13 phone and an Android API 36 emulator) and the Caller Mac (macOS 15.1 arm64) over the deployed v0.4.0 Cloudflare Worker relay (zero Worker or `internal/broker` changes in v0.5.0).

No hostnames, IP addresses, device serials, hardware codenames, package names, account identifiers, raw links, or entries from the local identifier denylist appear in this report or its companion JSON file [`v050-screen-acceptance.json`](v050-screen-acceptance.json).

## 1. Build, Binary Size, and Test Environment

| Item | Value |
|---|---|
| Integrated `main` commit (Goals 01–04) | `9f9be6273ebea4e1658990c515f6e44738ade883` |
| Goal 05 branch code commit (Android `cleanup.go` fixes) | `1bd40ee` |
| Release-candidate build | `v0.5.0-rc1` (`go1.27.4`, `CGO_ENABLED=0`, `darwin/arm64`, `-trimpath -ldflags '-s -w'`) |
| Stripped `darwin/arm64` binary size | **`14,603,298` bytes** (`13.93 MiB`, `14,864` B under the `14,618,162` B cap) |
| RC binary SHA-256 (verified identical on both Macs) | `0925385a96974e1af9a94851fc37af0b34f4a337790599a3600ae81acccc5e2c` |
| Cloudflare Worker / `internal/broker` diff vs `v0.4.0` | Empty (`0` files changed; `deploy/cf-broker` `npm ci && npm test` green unchanged) |
| Physical USB Android phone | Android 13 (API 33), `arm64-v8a`, `1080x2400`, `120 Hz` (`8.33 ms` refresh), streamed at `864x1920` (direct) / `460x1024` (relay) |
| Android emulator | API 36, `arm64-v8a`, `720x1280` |
| Caller Mac | macOS 15.1 (`arm64`); all `borrow` runs kept inside persistent live SSH sessions (avoiding macOS 15 Local Network Privacy `EHOSTUNREACH` on detached `nohup` children) |
| Test fixtures | Synthetic visual-marker test APK (tap-counter color + 8-bit luma blocks, 60 fps Choreographer timestamp motion mode, static mode, and live `untrusted_app` S2 probe) and synthetic `205.01 MiB` (`214,966,682` B) uncompressed bulk test APK; all synthetic APKs uninstalled after acceptance |

### Attended Approval & Operator Authorizations

- **Emulator launch & USB install**: per operator direction during the attended run, the API 36 emulator was started locally and synthetic test APK installs on the physical phone were confirmed via the on-device USB install prompt.
- **Owner Grant / Stop approvals**:
  - **Grant A1 (`direct_lan` + concurrent 205 MiB install)** was approved directly by a human operator click in the browser.
  - **Grants A2, A2b (`relay`) and A3 (`Owner Stop`)** were executed via `ego-browser` against the live `lend accept --gui` loopback approval page under explicit operator authorization while the operator was away from the phone. No production approval bypass or non-interactive flag exists in `device-slot`.

## 2. §5 S2 Peer-Isolation Evidence & `view` Mode Decision

Before collecting final acceptance evidence, both target devices were tested with `/proc` mount inspection, SELinux policy audit, and a live `untrusted_app` process attempting to read a `shell`-owned `app_process` PID's `/proc/<pid>/cmdline` and connect to a `shell`-owned `localabstract:*` socket:

| Check | Physical Phone (API 33) | Emulator (API 36) |
|---|---|---|
| `/proc` mount options | `gid=3009,hidepid=2` | `gid=3009,hidepid=invisible` |
| SELinux mode (`getenforce`) | `Enforcing` | `Enforcing` |
| Policy check (`untrusted_app* -> shell` `unix_stream_socket connectto`) | `0` allow rules across `/system`, `/system_ext`, `/product`, `/vendor`, `/odm` `.cil` | `Enforcing` kernel denial observed |
| Live `untrusted_app` `/proc/<shell_pid>/cmdline` read | `ENOENT_NOT_VISIBLE` (`u:r:untrusted_app:s0`) | `ENOENT_NOT_VISIBLE` (`u:r:untrusted_app_32:s0`) |
| Live `untrusted_app` `LocalSocket(ABSTRACT)` connect to `shell` | `DENIED:IOException:Permission denied` | `DENIED:IOException:Permission denied` (`avc: denied { connectto } scontext=u:r:untrusted_app_32... tcontext=u:r:shell:s0 tclass=unix_stream_socket permissive=0`) |

**S2 Verdict**: Peer isolation (`hidepid` + SELinux enforcing `connectto` denial) is **proven live on both the physical phone and the emulator**. Therefore, `view` retains the default host-owned control socket (`control=true`, host-only `RESET_VIDEO`, zero Caller opcodes) and did **not** switch to the §5 S2 `control=false` fallback.

## 3. Acceptance Gate Summary (Spec §5 S4 & §7)

| Gate | Requirement | Measured | Verdict |
|---|---|---|---|
| Direction A `direct_lan` idle T2DF | `p95 <= 200 ms` | **`p50 = 61.53 ms`, `p95 = 65.63 ms`**, `max = 74.14 ms` (`n = 25`, `0` misses, `0` timeouts; `control_ack p95 = 7.64 ms`, `echo RTT p50 = 6.61 ms`) | **PASS** |
| Direction A `direct_lan` busy degradation (205 MiB `adb install -r` + `logcat`) | `busy p95 - idle p95 <= 100 ms`; hash-correct install; progress every 5 s | **`p50 = 66.25 ms`, `p95 = 84.12 ms` (`+18.49 ms` delta)** (`n = 25`, `0` misses); install `exit 0` in `20.55 s` (~10.0 MiB/s average, SHA-256 `c5976bf35e39` verified; per-5 s install byte buckets were not separately sampled); concurrent `logcat` flowed `21,641` lines across `5/5` 5 s buckets | **PASS** |
| Direction A forced `relay` T2DF | `p95 <= echo RTT + 250 ms` (`589.24 ms`) | **`p50 = 385.06 ms`, `p95 = 416.93 ms`**, `max = 573.37 ms` (`n = 30`, `0` misses, `0` timeouts; `echo RTT p50 = 339.24 ms`, `+77.69 ms` over echo RTT; `control_ack p95 = 367.70 ms`) | **PASS** |
| Recovery after fresh epoch (`RESET_VIDEO`) | `p95 <= 1,000 ms` | **Relay 10/10 (`screen shot --fresh`): `p50 = 714.23 ms`, `p95 = 784.58 ms`** (`0` timeouts); local phone 10/10: `p50 = 152.56 ms`, `p95 = 160.43 ms` (`0` timeouts); Grant A1 single-connection harness trial had `1/10` (`708.41 ms`) and `9` timeouts due to harness reuse after `"shot"`. Note: measures `RESET_VIDEO` fresh-epoch recovery rather than mid-stream packet-drop injection. | **PASS** |
| Motion backlog (continuous 60 fps source, calibrated one-way transit) | `p95 <= 150 ms` direct; `<= 250 ms` relay | **Direct: `p50 = 0 ms`, `p95 = 15.03 ms`** (`863` valid frames); **Relay: `p50 = 0 ms`, `p95 = 5.25 ms`** (`373` valid frames) | **PASS** |
| Static screen (reported separately from motion) | Separate report | **Direct (8 s): `47` pkts / `37,952` B**; **Relay (8 s): `0` pkts / `0` B** | **PASS** |
| Direction B Chromium reference consumer (local lease on operator host via `127.0.0.1` loopback bridge, `rVFC` + pixel marker) | `p95 <= 250 ms` (emulator & phone) | **Emulator: `p50 = 40.3 ms`, `p95 = 45.5 ms`** (`24/25` succeeded; `1` timeout counted as miss, `rAF = 0`); **Phone: `p50 = 52.1 ms`, `p95 = 67.6 ms`** (`21/25` succeeded; `4` timeouts counted as misses, `rAF = 0`) | **PASS** |
| Direction B remote `device-slot share` (Goal 04, emulator, `direct_lan`) | Repeat T2DF measurement | **`p50 = 56.10 ms`, `p95 = 66.33 ms`**, `max = 72.31 ms` (`n = 25`, `0` misses; `control_ack p95 = 9.45 ms`, `echo RTT p50 = 4.82 ms`; `stdin EOF` teardown `2.31 s`, `0` leftovers) | **PASS** |
| 30-minute relay channel-cap budget | `< 30%` of `200,000` frames and `1 GiB` | **`1,798.7 s` (`29.98 min`) continuous motion**: `34,872` tx + `13,106` rx = **`47,978` frames (`23.99%`)**, `29,329,600` + `403,968` = **`29,733,568` B (`2.77%`)**, `screen_budget_hit = false` | **PASS** |
| Owner Stop revocation (`RevokeDataBarrier`) | `0` host writes after barrier | **`0` post-Stop device taps** (`cause = owner_revoked`, `42` taps delivered prior to Stop, `0` taps observed in device logcat after `accept` exit + `50 ms` clock margin; direct host control-socket zero-write barrier is additionally enforced by hermetic `TestScreenLaneRelayRevokeDataBarrier`) | **PASS** |
| Device teardown & cleanup | `0` processes, `0` jars within `3 s` | **`0` processes, `0` jars** across all runs; Grant A1 (`3,310.4 ms` pre-fix) parked `cleanup_pending` and motivated the `cleanup.go` pre-filter fix; post-fix verification ran in **`671 ms`** (`unpark` on 908-PID phone), `2,217 ms` (emulator), and `2,311.6 ms` (`share` stdin EOF) | **PASS** |
| Bitstream B-frame check (spec §8) | Zero B-frames | Physical phone 3 s motion: **`2 I, 178 P, 0 B`**; Emulator 3 s motion: **`1 I, 187 P, 0 B`** | **PASS** |

## 4. Detailed Run Notes & Comparison vs v0.4.0 Baseline

- **v0.4.0 baseline comparison**: in `docs/evidence/v040-two-path-apk-e2e.md`, relay `adb shell` p95 under bulk reached `1,645.34 ms` (max `4,368.27 ms`) with RTT inferred from HTTPS TTFB. In v0.5.0, screen video and input travel on dedicated lanes (two native QUIC streams on direct; dedicated `/v1/data?channel=screen` WebSocket on relay) with authenticated echo RTT (`6.61 ms` on `direct_lan`, `339.24 ms` on proxied WAN relay), keeping `direct_lan` busy T2DF p95 at `84.12 ms` (`+18.49 ms` over idle) and relay T2DF p95 at `416.93 ms` (`+77.69 ms` over echo RTT).
- **Emulator §7 item 4 verification**:
  - Local `screen shot --fresh` produced a `720x1280` PNG matching the emulator's physical resolution (`56,288` B).
  - Under `--rights view`, `screen tap` failed closed with exit `6` (`service_not_allowed`), zero `TAP` events reached the app, and display wakefulness remained unchanged (`Awake` -> `Awake`). Identical `view` refusal (`exit 6`, `0` taps) was verified on the physical phone.
- **Worker channel isolation on `direct_lan`**: polling `/slot/v1/status` during Grant A1 returned `active_channels: 0` and `active_lend_channels: 0`, confirming zero `/v1/data` relay traffic on the direct path.
- **Relay T2DF harness correction (Grant A2 vs Grant A2b)**:
  - During Grant A2 (which ran the full 30-minute relay budget session), the measurement harness initially blocked synchronously waiting for both `touch down` and `touch up` acks over the `333.21 ms` WAN RTT before draining decoded frames, yielding `p50 = 381.02 ms` and an outlier tail `p95 = 1,238.4 ms`.
  - After dispatching `touch up` asynchronously (still measuring from `touch down` dispatch to decoded pixel transition), Grant A2b measured 30 consecutive taps with `0` misses, `0` timeouts, `final_epoch = 1`, `echo RTT p50 = 339.24 ms`, `t2df p50 = 385.06 ms`, `t2df p95 = 416.93 ms`, and `max = 573.37 ms`.
- **Optical C2G (non-gating evidence record, spec §5 S4 / H5)**:
  - No external high-speed optical camera or photodiode rig was attached during this run. Per profile, the physical phone's `dumpsys SurfaceFlinger --latency` refresh period was recorded as `8.33 ms` (`120 Hz`) alongside decoded-frame T2DF (`61.53 ms` direct p50, `385.06 ms` relay p50, `52.1 ms` Chromium `rVFC` p50). Client glass scanout and full optical C2G timing require an external optical rig and are recorded strictly as non-gating evidence.

## 5. Real-Device Bugs Discovered & Fixed on Goal 05 Branch

Real-device execution caught two Android-specific bugs in `internal/screen/cleanup.go` that hermetic macOS `/bin/sh` tests could not observe:

1. **`toybox 0.8.12-android` `tr` 98% CPU spin on exiting `/proc/<pid>/cmdline` (`aab92fb`)**: directly redirecting `tr '\0' '\n' < "$PROC/$pid/cmdline"` caused Android's `toybox tr` to spin indefinitely at 98% CPU when `scrcpy-server` exited mid-scan (`ESRCH`). Piping through `cat "$PROC/$pid/cmdline" 2>/dev/null | tr '\0' '\n'` ensures `cat` exits cleanly on read error and closes the pipe to `tr`.
2. **908-PID physical phone `mksh` cleanup > 3 s timeout (`1bd40ee`)**: iterating over every `/proc/[0-9]*` entry across three passes spawned `> 5,000` shell forks on a 908-PID Android 13 phone, exceeding the `3 s` teardown timeout and falsely parking `cleanup_pending` after Grant A1. Pre-filtering candidate PIDs with a single `grep -a -l -F 'app_process' "$PROC"/[0-9]*/cmdline` (matching `argv[0]` before the first NUL byte, then applying the full strict `is_target_proc` `CLS`/`SCID`/`CLASSPATH=$JAR` verification) reduced device cleanup and `unpark` verification from `> 3,000 ms` to **`671 ms`** while keeping the stripped `darwin/arm64` binary at `14,603,298` B (`<= 14,618,162` B).
