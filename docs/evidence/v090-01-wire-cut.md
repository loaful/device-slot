# v0.9.0 Goal 01: the clean wire cut on the hermetic impairment harness

This file records the v0.9.0 wire dialect (Ticket v2, `device-slot-lend/6`,
ALPN `device-slot-data/7`, relay lanes `c1`/`d1`/`v1-<gen>`, single-layer
mutually pinned QUIC with an exporter-bound EpochHello/Ack and FenceGuard)
over the Slice 2 layer split, on the same harness that recorded the v0.8.2
baseline in `v090-01-baseline.md`. Gating results are marked **gate**; the
rest are recorded only.

## How it was measured

- Product code `956014b` on `epic/device-slot-v090-g1/s3-wire-cut`. `f57035c`
  changes only a harness diagnostic (it prints the body of a screen End record
  that arrives instead of the hello).
- Machine: the same Apple M5 Pro, 15 cores, macOS (Darwin 27.3), Go 1.27.5.
  The CPU was shared: the rows and the first ~35 minutes of the 1000-run R1 set
  ran at the same time, and test suites from another agent session on the same
  machine ran during parts of every run below (load average about 10).
- Scripts, run in `internal/cli` with `cli.test` / `cli-race.test` built from
  the worktree:

  ```bash
  DEVICE_SLOT_HARNESS_LONG=1 DEVICE_SLOT_HARNESS_REPORT=rows.md cli.test \
    -test.run 'TestHarnessMatrixRows|TestHarnessX3PinFailureNeverFallsBack' -test.count=1
  DEVICE_SLOT_HARNESS_RUNS=1000 DEVICE_SLOT_HARNESS_REPORT=r1.md cli-race.test \
    -test.run 'TestHarnessR1OwnerStop' -test.count=1
  DEVICE_SLOT_RUN_BENCH=1 DEVICE_SLOT_HARNESS_REPORT=bench.md cli.test \
    -test.run 'TestHarnessTransportBenchmark' -test.count=1
  DEVICE_SLOT_RUN_MUTATION=1 go test -count=1 -run TestGateMutationsAreKilled ./internal/archtest
  ```

The network model, the row definitions, and the TTFF definition are the ones
in `v090-01-baseline.md` ("Network model").

## Rows L0, X1, X2, X3 (30 cold starts each, 10 s window)

| row | committed | path (fallback) | TTFF p50 / p95 / max ms | v0.8.2 TTFF p50 / p95 / max ms | tap RTT p50 / p95 ms (median of runs) | taps seen | frame gap p95 / max ms | freezes > 1 s | relay data channels per run |
|---|---|---|---|---|---|---|---|---|---|
| L0 | 30/30 | direct_lan | 353.4 / 375.9 / 408.5 | 355.9 / 384.3 / 405.0 | 27.9 / 42.1 | 1980/1980 | 35.3 / 85.2 | 0 | 0 |
| X1 | 30/30 | direct_p2p | 839.0 / 948.8 / 1143.1 | 850.2 / 998.0 / 1081.5 | 92.1 / 109.5 | 1905/1914 | 39.3 / 157.0 | 0 | 0 |
| X2 | 30/30 | relay (`ice_timeout`) | 5919.3 / 6136.1 / 6161.5 | 5921.3 / 6123.7 / 6146.8 | 133.3 / 150.7 | 1945/1980 | 41.6 / 244.2 | 0 | 6 |
| X3a | 30/30 | relay (`quic_handshake_timeout`) | 4315.3 / 4773.8 / 4800.3 | 4188.5 / 4382.0 / 4423.1 | 133.7 / 150.7 | 1937/1976 | 41.6 / 1097.4 | 1 | 6 |
| X3b | 30/30 | relay (`quic_handshake_timeout`) | 4259.7 / 5343.3 / 5517.1 | 4183.6 / 4374.2 / 4414.5 | 134.7 / 152.9 | 1942/1980 | 42.1 / 250.9 | 0 | 6 |

- **gate L0 LAN TTFF**: max 408.5 ms against the 1.5 s bound
  (`hxL0TTFFMax`, `internal/cli/harness_rows_test.go`).
- **gate X1 direct commit**: 30/30 committed `direct_p2p`.
- **gate X3 pin never misclassified** (X3pin, the Caller presents a Csk that
  differs from the ticket's pin): not committed; Caller error
  `approval_binding_failed`; no fallback recorded; 0 relay data channels.
  The Owner's recorded cause is still `path_negotiation_lost`, as on v0.8.2.
- X3a and X3b take 70 to 130 ms longer at p50 and up to 1.1 s longer at the
  tail than v0.8.2. Both rows wait out the QUIC handshake timeout before the
  relay fallback; the rows ran under heavier contention than the baseline, and
  this file does not separate the two causes.
- The rows run exited 1. One X1 cold start of 30 committed `direct_p2p` but
  its Caller received a screen End record instead of the hello, so it shows no
  video (the 9 missing taps and the 1914 sent). 150 further X1 cold starts on
  `f57035c` (5 x 30, under the same contention) all passed. See "Screen start
  failures" below.

## R1 Owner Stop (1000 runs, `-race`)

Entries cycle Stop during the Caller's QUIC handshake, at Commit, while active
on direct, while active on forced relay, and while the Host's screen is still
starting; each runs at 0 % loss and with both the direct UDP and the broker
traffic frozen (100 %) from the click until the Stop returns. Device screen
cleanup takes 750 ms and the Owner's `lend_active` event 1 s in every run, so
neither may sit on the access barrier. click-to-access is the time from the
Stop click until the Host's access barrier closed (`hxR1AccessBound` = 500 ms).

| entry | loss | runs | click-to-access p50 / p95 / max ms |
|---|---|---|---|
| handshake | 0 % | 100 | 0.3 / 0.6 / 0.9 |
| handshake | 100 % | 100 | 0.4 / 0.9 / 2.3 |
| commit | 0 % | 100 | 0.4 / 0.8 / 2.6 |
| commit | 100 % | 100 | 0.3 / 0.9 / 1.5 |
| active | 0 % | 100 | 7.3 / 10.7 / 21.5 |
| active | 100 % | 100 | 7.0 / 11.7 / 22.9 |
| relay-active | 0 % | 100 | 7.6 / 25.5 / 27.6 |
| relay-active | 100 % | 100 | 8.4 / 17.9 / 26.1 |
| screen_startup | 0 % | 100 | 7.8 / 15.4 / 44.4 |
| screen_startup | 100 % | 100 | 8.1 / 16.2 / 30.2 |

- **gate R1 click-to-access**: max 44.4 ms over 1000 runs against the 500 ms bound (v0.8.2
  answered its Stop in 151.8 ms at 0 % and 1139.9 ms at 100 % loss, after its
  `terminal_ack` wait; that figure is the Stop reply, not the access barrier).
- **gate R1 zero after the barrier**: 0 post-barrier admissions, device writes or reads,
  Host payload sends, or Caller deliveries in all 1000 runs; every
  (entry, loss) pair hit its boundary 100 times out of 100.
- What "post-barrier" counts: at the Host, upstream ADB admissions, device
  writes and reads, and the Host's application-level payload sends on data
  and screen lanes (`tunnel.ObserveHostPayloadWrites`); at the Caller, frames
  and lines delivered after the barrier, plus the held pre-Stop line. Relay
  screen input, credits, and acks now ride the ctl lane as a screen class,
  which that send meter does not count; their post-barrier gates are
  witnessed by `TestCtlScreen*` in `internal/tunnel` and the mutants C1 to C3
  below.
- The `egress` column of the report counts Host payload-size datagrams on the
  wire. It is diagnostic only: after a Stop at 100 % loss QUIC retransmits
  bytes it accepted before the barrier, so it is non-zero in some 100 % runs
  and is not a delivery boundary.

The table is the run on `f57035c` (product code identical to `956014b`), which
passed: `--- PASS: TestHarnessR1OwnerStop (7994.31s)`. An earlier 1000-run set
on `956014b` also recorded 0 post-barrier events and a click-to-access max of
227.8 ms, but it failed: in 5 runs (57, 159, 200, 208, 213, all inside the
window when the rows matrix shared the CPU) the run's setup never reached its
Stop anchor, so no Stop was issued. In 4 of them the Caller's screen socket
returned an End record instead of the hello. See "Screen start failures".

## S1 security cases (gate)

Each case fails closed, and none falls back to relay on a pin, binding, or
version failure. They are ordinary tests under `go test ./...`.

| case | direct QUIC (`device-slot-data/7`) | relay (`c1`/`d1`/`v1-<gen>`) |
|---|---|---|
| wrong pins | `TestE2EWrongCallerEd25519PinAbortsBothSidesWithoutFallback`, `TestRefusedPinOrFenceMismatchNeverFallsBackToRelay`, `TestEpochBindingRejectionReachesCallerAsBindingFailure`, `TestEpochStreamEndedWithoutAckFailsClosedEvenIfTheCloseIsLate` (`internal/p2p`); harness `TestHarnessX3PinFailureNeverFallsBack` | `TestTunnelMissingHostPinRefused`, `TestRunShareTransportIDMismatchAndWrongCallerKeyRejected` |
| tampered transcript | `TestEpochHandshakeBindsTicketFenceAndAttempt` (other ticket, fence, attempt) | `TestRelayHandshakeBindsTicketRouteLaneAndAttempt/tampered_ticket` (a validly re-signed other ticket), `/other_route` |
| replay / reorder | `TestEpochHelloFromAnotherConnectionIsRejected` (Hello replayed onto another connection); QUIC itself rejects packet replay | `TestRelayHandshakeReplayFailsClosed`; `TestTunnelBarrier/StaleFrameReplayRejected`; `TestTunnelDroppedFrameRejectedBeforeEOF` (strict consecutive counters) |
| cross-attempt splice | `TestEpochHandshakeBindsTicketFenceAndAttempt` (attempt), `TestEpochHandshakeRefusesDataStreamFirst` | `TestRelayHandshakeBindsTicketRouteLaneAndAttempt/other_attempt`, `/other_lane`, `/other_screen_generation` |
| mixed protocol versions | `TestPreviousALPNsRejectedCleanly` (`device-slot-data/6`) | `TestPreviousALPNsRejectedCleanly` (`device-slot-lend/5`), `TestRelayHandshakeRefusesPreviousFrameVersion`, `TestTicketV2BindingsFailClosed` |

## Removed gates (mutation tests)

`TestGateMutationsAreKilled` (`internal/archtest/mutation_test.go`) removes one
gate at a time through a `go test -overlay` copy of its source file and runs
that gate's named counterexample. A mutant counts as killed only when the
named (sub)test prints its own `--- FAIL:` line and, where it names one, its
witness line; a compile error or an unrelated failure does not count.

Run on `f57035c`: 37 of 37 mutants killed (`ok ... internal/archtest
108.776s`, exit 0).

| family | gate removed | source | mutants |
|---|---|---|---|
| G | `EncryptedConn` deadline and fence checks before seal, before `AEAD.Open`, at the top of `ReadRecord`/`Read`, and after decrypt; one mutant per check | `internal/tunnel/crypto.go` | G1 to G6, each `/deadline` and `/fence` (12) |
| F | FenceGuard on each direct QUIC stream: pre-read, post-read, post-read clear of the bytes read, pre-write | `internal/tunnel/fenceguard.go` | F1, F2, F2_clear, F3 (4) |
| B | relay transcript binding of the broker route and the ticket digest | `internal/tunnel/crypto.go` | B1, B2 (2) |
| C | relay screen records on ctl: pre-delivery check, pre-write check, the data barrier joining a record already in the writer | `internal/tunnel/ctl_screen.go` | C1, C2, C3 (3) |
| S | session gate: Stop tombstone, acquire recheck, permit join, sink and carrier registration after Stop, carrier abort, sink abort | `internal/session/gate.go` | S_gate_* (7) |
| R1 | Stop reply before the barrier, barrier skipped, Stop waiting on the supervisor, device screen cleanup or startup rollback back on the barrier | `internal/lend/worker.go`, `internal/session/gate.go`, `internal/screen` | R1_* (5), killed by `TestHarnessR1OwnerStop` (`R1-WITNESS` or the 500 ms bound) |
| L | `lend stop` releasing the slot before verified cleanup; the Stop's cause not recorded when it wins | `internal/lend/worker.go` | L_* (2) |
| O | an open whose requester left before OKAY reaching the device, on the Caller adapter and on the Host | `internal/adbadapter/server.go`, `internal/adbcap/session.go` | O_* (2) |

## Transport benchmark, before and after

`TestHarnessTransportBenchmark`: one 32 MiB bulk transfer each way through the
Caller's scoped ADB socket over a 2 ms RTT path, 3 repetitions per run, median
reported. The three tips were built from their own worktrees and run in two
interleaved rounds (S1, S2, S3, then again), back to back on the same machine,
while another session's test suites kept the load average between 7 and 10.

| tip | wire | direct_lan upload / download MiB/s (round 1; round 2) | relay upload / download MiB/s (round 1; round 2) |
|---|---|---|---|
| S1 `3eca30e` (v0.8.2 transport) | data/6, two-layer QUIC | 273.8 / 268.3; 248.4 / 287.4 | 83.3 / 87.7; 84.1 / 88.2 |
| S2 `9999049` (layer split) | data/6, two-layer QUIC | 292.2 / 295.3; 292.3 / 294.8 | 81.5 / 86.4; 84.4 / 87.6 |
| S3 `956014b` (wire cut) | data/7, single-layer QUIC | 295.1 / 306.5; 306.9 / 304.6 | 85.3 / 86.3; 82.5 / 87.5 |

- No regression on either path. Relay is unchanged within 3 %: its throughput
  is bounded by the WebSocket relay leg, which the cut does not change.
- On direct, S3 is 1 to 5 % above S2. Single-layer QUIC removes the inner
  per-stream AEAD, so a small gain is expected, but the difference is about the
  size of the run-to-run spread and is not established by these runs. The S1
  runs spread more (two repetitions at 101.4 and 162.4 MiB/s), so S1 vs S3 is
  not a clean comparison either.
- The provisional v0.8.2 figures in `v090-01-baseline.md` (289.4 / 292.9 and
  76.2 / 86.5) were taken on another day under different load; compare the
  pairs in this table.

## Screen start failures

Not explained. Across the runs above, a screen open that no Stop interrupted
ended before its hello 5 times: 1 of 180 X1 cold starts and 4 of the first
~215 R1 runs on `956014b`, all while the rows matrix, the R1 set, and another
session's test suites shared the CPU. The End body was not recorded on that
binary. With `f57035c`, which records it, 150 X1 cold starts and 1000 R1 runs
produced none. The harness now prints the body (`harness_run_test.go`, "screen
hello: type=%d err=%v body=%.200q"), so a recurrence names its code.
