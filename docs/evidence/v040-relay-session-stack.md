# v0.4.0 Relay Session Stack Measurement Note (Goal 02)

This note records fresh measurements for the v0.4.0 relay session stack (`xtaci/smux` v2 over 128 KiB grant-bound `EncryptedConn` records on `channel=data`, independent encrypted `channel=ctl` lane, monotonic liveness watchdog, 20 s unified dial/rendezvous budget, zero-secret `CloseReport`, and eviction-safe Worker Durable Object accounting).

All measurements were executed locally on loopback with zero live Cloudflare traffic, zero real phone connections, and zero addresses, hostnames, serials, tokens, or personal identifiers. Live deployed-Worker measurements over WAN (spec C3) belong to Goal 04 after the operator deploys from `main` (spec H3).

## Stack parameters measured

- Multiplexer: `github.com/xtaci/smux` v1.5.62 (protocol v2, `KeepAliveDisabled = true`, `MaxFrameSize = 65535`, relay `MaxStreamBuffer = 256 KiB`, relay `MaxConcurrentStreams = 8` — lowered from 32 per spec C9 multi-bulk saturation math below, parameterized so Goal 03 direct uses `4 MiB` / `32` streams — `MaxReceiveBuffer >= MaxConcurrentStreams * MaxStreamBuffer + 2 * MaxFrameSize`, plus per-stream unread-window guard `smuxWindowGuard` and caller-side `OpenStream` concurrency cap).
- Record layer: AES-256-GCM `EncryptedConn`, `maxFramePayload = 128 KiB` (enforced on both TX and RX), `maxWireMessageSize = 512 KiB`, pre-`AEAD.Open` and pre-delivery fence + split wall/monotonic deadline checks, strict consecutive counters.
- Control lane: second fixed `/v1/data` WebSocket (`channel=ctl`) with generation-only fence check, duplicate-JSON-key rejection, `RequireCommit` host admission gate (single immutable `(path, epoch)` commit), synchronous pre-`terminal_ack` `EndAdmission`, and bounded post-expiry terminal grace (5 s), carrying `challenge`/`ack`, `commit`/`commit_ack`, `owner_revoked`/`caller_released` + `terminal_ack`, `progress`, and coalesced `data_rx_ack`.
- Watchdog: monotonic 10 s `ctl` idle -> `challenge`, 19.5 s `ack` timeout (<= 30 s total), 29.5 s unacknowledged transmitted data-record timeout (<= 30 s total); unsent bytes behind smux flow control are excluded.
- Dial/rendezvous budget: unified 20 s context on Go endpoints and `RENDEZVOUS_TIMEOUT_SEC = 20` on Go broker and Cloudflare Worker.

## 1. Emulated slow, stalling relay (hermetic, zero backpressure)

Commands:

```sh
# Default hermetic suite (all subtests, -race):
go test -race -count=1 -v -run 'TestR1AuditContracts|TestEmulatedSlowStallingRelaySessionStack|TestSessionUnitContracts|TestWatchdogFiresAndCancelsWhileCtlWriteBlocked|TestCtlWrongGenerationTerminalMessagesIgnored' ./internal/tunnel/...

# Literal 64 MiB @ 270 KiB/s with two 9 s mid-transfer full-link stalls (~4m22s):
DEVICE_SLOT_EMULATED_270K_64M=1 go test -v -count=1 -timeout 10m -run '^TestEmulatedSlowStallingRelaySessionStack/64MiB_upload_digest_halfclose_reply$' ./internal/tunnel
```

Relay model: unbackpressured ingress readers into unbounded per-direction FIFO queues (modeling Durable Object `peer.send()`), 40 ms one-way propagation delay (80 ms RTT), 270 KiB/s egress cap where noted, plus programmable 9 s stalls, silent blackhole, one-way drops, and `data`-only WebSocket drops.

| Scenario | Payload / Shape | Goodput | Frames / MiB | Shell Latency (p50 / p95 / max) | Teardown / Ack Time | Result |
|---|---|---:|---:|---|---|---|
| Literal 64 MiB upload @ 270 KiB/s + two 9 s stalls (`DEVICE_SLOT_EMULATED_270K_64M=1`) | 64 MiB in 65,544 B adb-sync chunks, two 9 s full-link stalls, SHA-256 + idempotent `CloseWrite()` + `OKAY` | 250.1 KiB/s (4m22.022s; 99.5% of 260.7 s theoretical floor incl. 18 s stalls) | 54.1 total (data: 2,053 c2h / 516 h2c; ctl: 445 c2h / 451 h2c) | — | 0 false teardowns | PASS |
| 64 MiB upload + half-close + reply (default CI run, 80 ms RTT, BDP-limited) | 64 MiB in 65,544 B adb-sync chunks, SHA-256 + idempotent `CloseWrite()` + `OKAY` | 1,559.6 KiB/s (42.022 s) | 42.7 total (data: 2,053 c2h / 516 h2c; ctl: 82 c2h / 82 h2c) | — | — | PASS |
| Saturated 270 KiB/s upload + concurrent shell (all 20 samples strictly during active upload) | 6 MiB bulk (24x stream window) + 20 concurrent `shell:echo` streams | 267.1 KiB/s (98.9% of 270 KiB/s cap) | 82.8 total (incl. 20 shell streams) | 756 ms / 761 ms (idx 18/20) / 761 ms | — | PASS (p95 <= 1 s) |
| C9 multi-bulk saturation @ 270 KiB/s + relay stream cap (`8` streams) | 4 concurrent 512 KiB bulk uploads + concurrent `shell:echo`, then 8/8 open streams + 9th stream cap check | 2 MiB across 4 streams in 7.95 s | — | 2.983 s / — / 2.983 s (2 samples during 4-bulk saturation) | 0 false `liveness_lost`; 9th stream `resource_locked` | PASS |
| Two 9 s stalls during 270 KiB/s upload | 2 MiB + two 9 s full-link stalls + post-stall shell | 25.488 s total wall | — | — | 0 false teardowns | PASS |
| Healthy reader paused > 30 s | 512 KiB write (> 256 KiB stream window), receiver paused 32 s, then resumed | SHA-256 verified | — | — | 0 teardowns during 32 s pause | PASS |
| Silent blackhole (default watchdog) | All `data` and `ctl` frames silently dropped in both directions | — | — | — | Caller 29.477 s, Host 29.517 s (`cause=liveness_lost`) | PASS (<= 30 s) |
| One-way data loss (`ctl` healthy) | `channel=data` c2h silently dropped while `channel=ctl` stays live | — | — | — | 29.478 s (`cause=liveness_lost`) | PASS (<= 30 s) |
| `data`-only WebSocket close (`ctl` healthy) | Relay closes only `channel=data` while `channel=ctl` keeps answering challenges | — | — | — | Caller + Host both torn down in 1.002 s (`cause=transport_error`) | PASS |
| Terminal + ack under 270 KiB/s saturation & post-barrier | `RevokeDataBarrier` (bridge + data lane closed) -> `owner_revoked` + `terminal_ack` on `ctl` | — | — | — | `owner_revoked` ack 82 ms; `caller_released` ack 82 ms | PASS |
| Malicious smux SYN/PSH flood above stream cap | 4 held streams + 40 excess SYN+16 KiB PSH flood streams | — | — | — | Data lane killed; `ctl` delivered `owner_revoked` + `terminal_ack` | PASS |
| Malicious single-stream over-window PSH flood | 1 stream (below cap) blasting 192 KiB > `MaxStreamBuffer + MaxFrameSize` without `cmdUPD` | — | — | — | Data lane killed; `ctl` delivered `owner_revoked` + `terminal_ack` | PASS |

Notes on emulated relay figures and C9 stream cap decision:
- In both 64 MiB runs, 2,053 c2h data records for 64 MiB (32.1 c2h frames/MiB; 42.7 total frames/MiB in fast mode and 54.1 total frames/MiB over 4m22s at 270 KiB/s including coalesced `data_rx_ack` and watchdog traffic) confirms elimination of the v0.3.1 `halfCloseStream` frame amplification.
- At 270 KiB/s with 80 ms RTT and 256 KiB stream window, single-bulk concurrent shell latency over 20 samples taken strictly during active upload settled at p50 = 756 ms, p95 = 761 ms, max = 761 ms (under the 1 s ceiling) because smux v2 window updates cap queued bulk data ahead of shell frames to at most one stream window.
- **Spec C9 multi-bulk saturation decision**: with `MaxStreamBuffer = 256 KiB` at 270 KiB/s egress, 32 concurrent bulk streams could queue `32 * 256 KiB / 270 KiB/s = 30.34 s` of FIFO data ahead of the tail record (exceeding both the 20 s grace window and the 29.5 s `DataAckTimeout`). Lowering the relay `DefaultMaxConcurrentStreams` from `32` to `8` (while preserving `DefaultDirectMaxConcurrentStreams = 32` for Goal 03) caps worst-case 8/8 concurrent bulk queuing at `8 * 256 KiB / 270 KiB/s = 7.59 s`, well below both 20 s and 29.5 s. Under 4 simultaneous bulk uploads at 270 KiB/s, concurrent shell probes completed in `2.983 s` with zero false `liveness_lost` teardowns.

## 2. Local `wrangler dev` Cloudflare Worker (Go <-> Worker interop)

This run executes the Go `tunnel.Session` stack (`DialHostTransport`, `DialCallerTransport`, `SendCommit`, `HostSession`, `RemoteSession`) over loopback against `deploy/cf-broker` running locally in `wrangler dev --local` (SQLite-backed `DataChannel` + `ChannelLedger` Durable Objects, `no_web_socket_compression` active). Loopback throughput is an upper bound on local serialization/DO framing and does not represent WAN throughput.

Command:

```sh
# Terminal 1 (local loopback only, throwaway state dir):
cd deploy/cf-broker && npx wrangler dev --local --ip <loopback-host> --port <loopback-port> --persist-to <scratch-dir> --show-interactive-dev-session=false

# Terminal 2:
DEVICE_SLOT_WRANGLER_BROKER_URL="http://<loopback-host>:<loopback-port>/slot" \
  go test -v -count=1 -timeout 120s -run TestWranglerDevRelayMeasurement ./internal/tunnel
```

| Scenario | Payload / Shape | Goodput | Frames / MiB | Shell Latency (p50 / p95 / max) | Teardown / Ack Time | CloseReport Summary |
|---|---|---:|---:|---|---|---|
| 64 MiB upload + half-close + reply + post-barrier revoke | 64 MiB in 65,544 B adb-sync chunks, SHA-256 + `CloseWrite()` + `OKAY` + `RevokeDataBarrier` + `owner_revoked` | 103.38 MiB/s (619 ms) | 40.22 total (data: 2,051 tx / 515 rx; ctl: 4 tx / 4 rx) | — | `owner_revoked` + ack: 6 ms | `cause=owner_revoked`, `path=relay`, `ws_close_code=1000`, `streams_opened=1` |
| Saturated upload + concurrent shell | 32 MiB bulk + 20 concurrent `shell:echo` streams | 99.62 MiB/s (321 ms) | — | 2 ms / 5 ms / 6 ms | — | PASS |
| Teardown: `caller_released` + ack | `SendCommit` -> `NotifyCallerReleased` -> `terminal_ack` | — | — | — | 1 ms | PASS |
| Teardown: abrupt peer close | Host `Revoke` without terminal notice | — | — | — | 2 ms | `cause=broker_closed`, `path=relay`, `ws_close_code=1000` |

Projection against Worker hard caps:
- At 40.22 total frames/MiB (and 54.1 total frames/MiB over 4m22s at 270 KiB/s including watchdog/ack traffic), a 200 MiB APK upload consumes ~8,044–10,820 WebSocket frames (~4.0%–5.4% of `DATA_MAX_FRAMES = 200,000`) and ~210 MiB of encrypted wire bytes (~20.5% of `DATA_MAX_BYTES = 1 GiB`).

## 3. Verification gates

- `make gate`: PASS (`gofmt`, `go vet`, `go test -race -count=1 ./...`, `verify-cli-contract.sh` 316 checks).
- `cd deploy/cf-broker && npm ci --no-audit --no-fund && npm test`: PASS (`tsc --noEmit`, `wrangler deploy --dry-run` config validation, 65 unit tests including repeated-eviction reservation cap tests, 5 `/open` page tests).
- `cd deploy/cf-broker && npm run test:interop`: PASS (3 bare-`workerd` WebSocket compression tests).
- Binary & package closure checks:
  - `github.com/hashicorp/yamux` absent from `go list -deps ./cmd/device-slot` and `go.mod`.
  - `github.com/xtaci/smux` present in `go list -deps ./internal/tunnel`.
  - `os/exec` unreachable from `internal/tunnel` and `internal/lend` on both `GOOS=darwin` and `GOOS=linux`.
