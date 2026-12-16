# v0.9.0 Goal 02 failover evidence

This file records the spec §13 rows of Goal 02 on the hermetic harness: the
TTFF rows X2/X3, late ICE X4, TURN-first X5, the outage rows F1-F4, and the
governor rows D1-D3, U1, P1a and P1b. Each row is an ordinary `go test`
case, so `make gate` fails when a gated row misses.

## How it was measured

- Machine: Apple M5 Pro, 15 cores, macOS (Darwin 27.3), Go 1.27.5, with
  other test runs active, so the CPU was contended.
- Each figure below comes from the `make gate` run (`-race`) on S3 tip
  `f2aecf8` with `DEVICE_SLOT_HARNESS_REPORT` set, unless a section names
  another run. `DEVICE_SLOT_HARNESS_RUNS=<n>` repeats every row n times, and
  `DEVICE_SLOT_HARNESS_REPORT=<file>` appends the tables the tests print.
- Times are milliseconds. "detect" is cut to loss declaration on each side.
  "MTTR" is restore to live, which is the later of two events: the first
  frame the device emitted after the restore under the current stream
  generation, and the frame that executes a post-restore probe tap (codex
  S2-10).

```bash
cd internal/cli
go test -race -count=1 -v -run 'TestHarnessMatrixRows|TestHarnessLateICERows|TestHarnessFailoverRows|TestHarnessGraceRows' .
go test -race -count=1 -v -run 'TestX5TurnUDPFirstUnderHappyEyeballs|TestTurnUDPZeroAllocationsAndZeroCredReadsUnderForcedModes' ../p2p
go test -race -count=1 -v -run 'TestLink' ../session
```

## X2, X3: relay epoch 1 (gate: TTFF ≤4.5 s)

In auto mode ICE starts at t=0. At 700 ms the Caller sends
`path_choose{relay_dial}` and dials the relay, and the first Host-confirmed
carrier is epoch 1.

| row | impairment | path | reason | TTFF |
|---|---|---|---|---|
| X2 | every UDP datagram dropped | relay | relay_dial | 1688.0 |
| X3a | the Caller's QUIC answer dropped after the server flight | relay | relay_dial | 1691.5 |
| X3b | every datagram dropped after ICE | relay | relay_dial | 1641.5 |

`TestHarnessX3PinFailureNeverFallsBack` passes: a Caller presenting the wrong
client key aborts and never falls back to relay. The production-default race
keeps the security contracts:
`TestE2EWrongCallerPinAbortsUnderHappyEyeballs` and
`TestE2ECtlLaneSecurityErrorAbortsUnderHappyEyeballs` abort without relay,
and `TestNegotiateCallerRelayWinStillAbortsOnDirectSecurityError` aborts when
the direct attempt reports a pin failure after relay was ready (codex S2-3).

## X4: late ICE (gate: epoch 1 = first Host-confirmed carrier, ≤2 commits)

UDP is dropped until 0.71, 2 or 5 s after the first datagram, then passes.

| row | ICE reachable at | window | epoch 1 path | reason | TTFF | commits | upgrade refused (`cross_tier`) |
|---|---|---|---|---|---|---|---|
| X4a | 0.71 s | 15 s | relay | relay_dial | 1654.6 | 1 | 1 |
| X4b | 2 s | 15 s | relay | relay_dial | 1646.7 | 1 | 1 |
| X4c | 5 s | 30 s | relay | relay_dial | 1690.4 | 1 | 0 |

On this fabric, ICE reachable at 0.71 s still loses to the relay: pion's
check pacing completes the pair after the relay is Host-confirmed. The spec
allows either carrier for X4a. The upgrade after qualification is the S3
governor: each X4 row requires an upgrade trial toward the late direct path
and zero crossings, and a trial that qualified is refused `cross_tier` and
reported as a `borrow_path` refused event (codex S3-9). Whether the trial
qualifies inside its 10 s bound depends on load: X4c's did not on this run,
which the row accepts (no flap).

## X5: TURN first (gate: TTFF ≤3.5 s with turn_udp first; zero TURN under forced direct)

The X5 test gates both the turn_udp commit and Accept -> first screen frame
over turn_udp at 3.5 s: it opens the screen before any ADB work. One run on
the review-fix tip: commit 2.21 s, first frame 2.27 s.

| check | result |
|---|---|
| auto, direct pairs blocked, owner TURN/UDP, production Happy Eyeballs, relay WS setup 2 s | turn_udp committed 2129-2157 ms after Accept (3 runs); the relay attempt started at 700 ms was dropped; the TURN allocation was created and deleted |
| forced direct | zero TURN allocations and zero credential reads (`TestTurnUDPZeroAllocationsAndZeroCredReadsUnderForcedModes`) |

The relay setup delay is the spec's arranged profile ("TURN RTT below the WS
setup time"). On the vnet fabric TURN takes about 2.1 s, and the loopback
relay without that delay is ready at about 0.78 s. Without the delay the
relay commits first, which is the correct Happy Eyeballs outcome.
`TestTurnUDPAllocationFreedWhenRelayWins` runs that fast-relay profile and
checks that every TURN allocation the owner made for the race is deleted.

## F1: blackhole of every path (gate: detection 3-5 s, Live ≤3 s direct/TURN, ≤4 s relay, lease survives)

| row | outage | recovered path | detect caller | detect host | MTTR (frame/input) | crossings | stream gens | in-flight ADB stream | shells after | owner cause |
|---|---|---|---|---|---|---|---|---|---|---|
| F1relay0.5 | 500 | - | - | - | 909.7 (855.1/909.7) | 0 | 1 | survived | 10/10 | caller_released |
| F1relay2 | 2000 | - | - | - | 100.4 (31.4/100.4) | 0 | 1 | survived | 10/10 | caller_released |
| F1relay5 | 5000 | relay | 3796.0 | 3863.1 | 930.1 (860.1/930.1) | 1 | 2 | EOF +3792.1 | 10/10 | caller_released |
| F1relay15 | 15000 | relay | 3797.1 | 3869.8 | 1919.5 (1853.7/1919.5) | 1 | 2 | EOF +3797.0 | 10/10 | caller_released |
| F1auto5 | 5000 | direct_lan | 3128.0 | 4072.6 | 934.3 (909.1/934.3) | 1 | 2 | EOF +3027.3 | 10/10 | caller_released |
| F1direct5 | 5000 | direct_lan | 4123.0 | 3168.9 | 933.2 (904.7/933.2) | 1 | 2 | EOF +4022.6 | 10/10 | caller_released |

A blip of 2 s or less is never declared. Nothing changes: no crossing, one
stream generation, and the ADB stream open across it keeps its lines. A
declared outage ends the ADB stream open across it with EOF, and that stream
carries no line after the restore, so nothing is replayed. The next 10
`adb shell` calls all succeed. In auto mode the recovery races direct at 0
and relay at 700 ms; it lands on either (relay five times and direct_lan
once across six S2 runs; direct_lan on this gate run). Forced direct recovers only over ICE that
is signaled on the encrypted `rs-<rgen>-<s>` ladder, and a recovery onto
relay is a test error.

## F2: grace (gate: heals inside 30 s; ≥36 s ends liveness_lost at declaration + 30 s)

| row | outage | detect caller | detect host | end caller | end host | crossings | MTTR | shells after | owner cause |
|---|---|---|---|---|---|---|---|---|---|
| F2relay31 | 31000 | 3798.3 | 3821.8 | - | - | 1 | 1926.4 | 10/10 | caller_released |
| F2relay36 | 36000 | 3844.5 | 3866.0 | 30000.2 liveness_lost | 30000.1 liveness_lost | 0 | - | - | liveness_lost |

`borrow --hold` exits 0 for every end cause and reports the cause in
`borrow_ended` (Goal 01 contract), so the row checks the owner's cause.
`TestLinkUnconfirmedCarrierKeepsTheFirstGraceWindow` covers a Host carrier
the Caller never confirmed: it no longer restarts the window. The Host ends
at declaration + 6.0 s with a 6 s grace. With the old restart it ended at
9.0 s (codex S2-7).

## F3: partial and ambiguous failures (gate: detection and recovery per §8, §9)

| row | held | detect caller | detect host | MTTR (frame/input) | crossings | shells after | owner cause |
|---|---|---|---|---|---|---|---|
| F3screen | relay screen video `v1-*` only | 4393.2 | 4392.6 | 227.7 (150.4/227.7) | 1 | 10/10 | caller_released |
| F3ctl | activation ctl `c1` only | 3835.2 | 4835.9 | 98.7 (32.8/98.7) | 1 | 10/10 | caller_released |
| F3data | activation data `d1` only | 4371.1 | 4370.1 | 96.7 (31.2/96.7) | 1 | 10/10 | caller_released |
| F3oneway | every channel, broker to Host only (Host -> Caller asserted flowing) | 3789.5 | 3862.4 | 916.3 (837.6/916.3) | 1 | 10/10 | caller_released |

F3screen relies on the busy video direction (codex S2-6). When the Host's
credit window has been full and uncredited for 4 s, the Host declares the
carrier lost. A static screen never fills the window
(`TestCreditWindowStalledForCountsOnlyAFullWindow`). Without the rule
neither side ever declares the loss.

The other F3 cases are covered by models and unit tests, not harness rows:

| case | witness |
|---|---|
| a connect that ran out its bound leaving this side's own ghost (the F1relay15 gate failure) | `TestLadderConnectBoundGhostsKeepTheLaddersTogether`; `LV_bound_*` hold, `LV_boundunmarked_go` deadlocks |
| stale pending WS, ghost paired DO, one peer losing `rv` sockets s=0..2 | `docs/models/Rendezvous.tla` (configs `S_redial_*`, `LV_redial_*`, `LV_bound_*`, `LV_boundunmarked_go`, `LV_nosuspect_go`, `L_naive_go`, `L_lowest_go`); `internal/tunnel` ladder tests |
| two consecutive lost recovery acks | `TestLinkRecoversAfterTwoLostAcks` (codex S2-1) |

## F4: outage during Commit (gate: never two deliverable epochs)

| case | witness | result |
|---|---|---|
| Ack(2) lost, then Commit(3) lost, then restore | `TestLinkRecoversAfterLostAckThenLostCommit` | both sides serve epoch 4; one Caller recovery round per loss |
| Ack(2) and Ack(3) lost | `TestLinkRecoversAfterTwoLostAcks` | both sides serve epoch 4 |
| Owner Stop between the Host guard and publish | `TestLinkStopBetweenGuardAndPublish` | the Host stays on epoch 1 with 0 crossings |
| a lost carrier's handler still running | `TestLinkHostJoinsLostCarrierHandlersBeforeTheNextEpoch` | the Host does not accept epoch 2 until it returns (codex S2-4) |
| a Commit replay with another base | `TestSessionCommitIdentityIncludesBase` | not acked (codex S2-9) |
| registry, gate, Stop, two ambiguous cuts | `docs/models/EpochRegistry.tla` (`ER_full` clean; each removed guard has a counterexample) | see `docs/models/v090-epoch.md` |

## D1-D3, U1, P1a, P1b: the governor (Slice S3)

The governor (`internal/session/governor.go`, runner `governor_run.go`)
runs on the Caller. It builds 1 s bins from 4 Hz paired echoes and from
QUIC loss in both directions; the Host reports its own sent and lost counts
over ctl as `path_stats` at 4 Hz. It degrades through make-before-break
candidates on `gv-`/`gd-`/`gs-` lanes. The cross-tier gate is closed in the
shipped binary, so every voluntary direct <-> relay switch is refused and
counted (`docs/evidence/v090-02-cross-tier-capture.md`). The `*open` rows
force the gate open to time a real voluntary commit. Harness: auto mode on
`direct_lan` with a relay candidate. Times are ms after the impairment
onset; for U1 they are after direct became reachable again. "Fresh frame"
is the first frame the device emitted after the commit, under a new stream
generation.

```bash
cd internal/cli
go test -race -count=1 -v -run 'TestHarnessGovernorRows' .
DEVICE_SLOT_HARNESS_SOAK=1 go test -race -count=1 -v -timeout 40m -run 'TestHarnessGovernorSoak' .   # opt-in, 2 x 600 s
go test -race -count=1 -v -run 'TestGovernor|TestStallSince' ../session
```

| row | path | candidate after onset | decision after onset | decision | crossings | fresh frame after onset | captures | owner cause |
|---|---|---|---|---|---|---|---|---|
| D1loss10 | direct_lan | - | - | - | 0 | - | 1 | caller_released |
| D1loss15 | direct_lan | - | - | - | 0 | - | 1 | caller_released |
| D1loss20 | direct_lan | 2952.5 | 7950.8 | refused degrade relay (cross_tier) | 0 | - | 1 | caller_released |
| D1loss25 | direct_lan | 1958.0 | 3957.7 | refused degrade relay (cross_tier) | 0 | - | 1 | caller_released |
| D1rtt250 | direct_lan | 1943.8 | 3943.2 | refused degrade relay (cross_tier) | 0 | - | 1 | caller_released |
| D1loss25open | direct_lan | 1947.0 | 4075.7 | switched degrade relay | 1 | 4276.2 | 2 | caller_released |
| D1rtt250open | direct_lan | 1953.3 | 4097.5 | switched degrade relay | 1 | 4208.7 | 2 | caller_released |
| D2 | direct_lan | 1794.7 | 3922.0 | switched stall relay | 1 | 4046.2 | 2 | caller_released |
| D3 | direct_lan | - | - | - | 0 | - | 1 | caller_released |
| U1 | relay | ready before onset | 3794.4 | refused upgrade direct_lan (cross_tier) | 0 | - | 1 | caller_released |
| U1open | relay | ready before onset | 3816.5 | switched upgrade direct_lan | 1 | 3954.3 | 2 | caller_released |

The table above is the `TestHarnessGovernorRows` run on `07a2a1f`
(`-race`, exit 0); the other sections' tables are from `f2aecf8`.

Each refusal and switch above is also a `borrow_path` event on the Caller's
stderr, and `borrow_ended.governor` carries the same counts; the rows
require both, and require frames after a refusal (the backlog is shed to a
fresh keyframe, codex S3-8). No row ended `screen.sock` or returned an
error-coded ack across a governed crossing (codex S3-9).

Gates asserted by the rows:

- D1 below threshold (10%) and D3 (both paths impaired, no better
  candidate): no governor activity.
- D1 near threshold (15%, 20% loss): no commit and no crossing, and at most
  one `cross_tier` refusal; the decision time is recorded, not gated. On
  this fabric 20% wire loss measures 0.13-0.21 per 1 s bin (QUIC never
  declares an ack-only packet lost, and a loss lands in the bin that
  detects it), so one low bin restarts the 4-bin run: over 28 runs on
  `e41cd2c` the D1loss20 decision fell at 3.9-8.0 s, 4 runs past 5 s, and
  one run (the `make gate` on `e41cd2c`) made no decision inside the 8 s
  impairment.
- D1 above threshold (25% loss, measured 0.21-0.25; +250 ms RTT): a candidate is ready by
  about +2 s (2 bad bins), and the decision falls at about +4 s (4 bad
  bins). With the gate closed that decision is a `cross_tier` refusal
  and direct keeps serving; with the gate forced open it is a degrade
  commit, with a fresh frame by +5.5 s.
- D2 (media stall on a carrier whose echoes still answer): the stall
  candidate at +1.8 s and the commit at +3.8 s, exempt from the gate and
  the ledger. Relay serves, the capture restarts under the relay cap
  (2 captures), and a fresh frame arrives by +5.5 s.
- U1: an upgrade trial qualifies on 3 clean bins. With the gate closed
  it is refused once and backs off 120 s; with the gate forced open it
  commits.

### Commit and no-op counts, ledger

The exact `(t-600 s, t]` ledger allows at most 2 non-outage switches.
Unit-level runs of the full 600 s schedules
(`internal/session/governor_test.go`):

| row | schedule | gate | commits | suppressed (`cross_tier`) | trials / fails | no-ops | ledger max |
|---|---|---|---|---|---|---|---|
| P1a | sine RTT 38-95 ms + 2% loss | open | 0 | 0 | 0 | 0 | 0 |
| P1b | 40 s clean / 8 s 20% loss | open | 1 degrade | 0 | 5 / 4 | 0 | 1 |
| P1b | loss 0/30% toggling every 5 s | open | 1 degrade | 0 | 5 / 4 | 0 | 1 |
| P1b | 40 s clean / 8 s 20% loss | closed | 0 | 12 | 0 / 0 | 12 | 0 |

`TestGovernorLedgerAndCooldown` checks a third switch inside 600 s
(refused `ledger`), the 20 s cooldown, and that an outage recovery is
exempt. `TestGovernorPostDegradeRequalification` checks the 60/120/240 s
penalty and the 60 s clean span.

Harness soak, with the gate forced open (`TestHarnessGovernorSoak`,
600 s each):

Run on `07a2a1f` (`DEVICE_SLOT_HARNESS_SOAK=1`, `-race`, 1846.7 s, exit 0).
P1b5s drops 6 of every 20 datagrams per direction while impaired (30%; the
`784a455` run labeled 30% but applied 20%, codex S3-9), and the soak requires
every crossing to be a governed switch (crossings == commits):

| row | schedule | path | commits | ledger max | crossings | candidates | owner cause |
|---|---|---|---|---|---|---|---|
| P1a soak | sine RTT 38-95 ms + 2% loss | direct_lan | 0 | 0 | 0 | 0 | caller_released |
| P1b soak | 40 s clean / 8 s 20% loss | direct_lan | 2 | 2 | 2 | 25 | caller_released |
| P1b5s soak | loss 0/30% toggling every 5 s | direct_lan | 2 | 2 | 2 | 99 | caller_released |

With the gate forced open, the flapping schedules switch twice and then
stay put: P1b degrades to relay at +44.0 s and upgrades back at +165.2 s,
P1b5s at +8.9 s and +132.9 s (each upgrade after the 120 s post-degrade
penalty). The ledger never exceeds 2 in any `(t-600 s, t]` window. Every
later candidate is suppressed by the ledger, the cooldown or the
post-degrade penalty, and counted.

### Detection and MTTR on the governor rows

The governor does not detect outages; that is liveness (F rows). For a
voluntary degrade, "detection" is the decision time and "MTTR" is
decision to fresh frame:

- D1loss25open: decision +4075.7, fresh +4276.2 (201 ms).
- D1rtt250open: decision +4097.5, fresh +4208.7 (111 ms).
- D2: decision +3922.0, fresh +4046.2 (124 ms).
- U1open: decision +3816.5, fresh +3954.3 (138 ms).

The ≤250 ms glitch is recorded only, as the contract says. A forced-open
cross-tier commit includes a capture restart, which is the glitch the
sibling capture would remove.

## Repeatability and the gate

- `TestHarnessMatrixRows|TestHarnessLateICERows` with `DEVICE_SLOT_HARNESS_RUNS=20`
  under `-race` on `343b4ed`: 120 relay rows, 0 aborts (no direct attempt
  cancelled by the race was classified as a security failure; codex S2-3).
- `make gate` on `4cd5f78`: exit 0, `internal/cli` 626 s (the gate runs
  `go test -timeout 30m`; the 10 min default no longer fits the F rows).
  An earlier gate run on the same tip failed once in
  `TestS3_1_UnsentAcceptWriteFailurePreservesRIDAndSingleAccept`
  (`internal/lend`, untouched by this Slice; 8/8 passes alone): a load flake.

- F1relay15 failed 2 of 40 runs on S2 (`804cc5f`) and on S3 before
  `f2aecf8`, and failed the first S3 `make gate`: the lease ended
  `liveness_lost` with no replacement carrier. Broker and ladder traces
  showed the two ladders split after the heal (Host on `rv-0-3..5`, Caller
  on `rv-0-0..1`): connects that ran out their bound during the blackhole
  landed later as each side's own ghosts, and the side trusted the 1008
  there (`docs/models/v090-epoch.md`, `BoundGhost`). After the fix:
  F1relay15 with `DEVICE_SLOT_HARNESS_RUNS=30` in two concurrent processes,
  60/60 recovered, MTTR p50 965 ms, max 1989 ms.
- `make gate` on `f2aecf8`: exit 0, `internal/cli` 931 s,
  `verify-cli-contract` 372 checks.
- `make gate` on `e41cd2c`: failed in `TestHarnessGovernorRows/D1loss20`
  only (no decision inside the 8 s impairment; every other package and
  row passed, `internal/cli` 924 s). The row's timing gate was the cause
  (see "D1 near threshold" above), and `07a2a1f` records it instead. The
  byte-based loss estimate (`BytesLost/BytesSent`) was tried as an overlay
  and rejected: its bins were noisier (D1loss10 reached 0.18, D1loss20 2/5
  past 5 s).

## Review round 3 (codex S2-6, S2-7, S2-9 to S2-15)

| id | change | witness (fails before the fix) |
|---|---|---|
| S2-11 | A completed pin/binding/fence/policy failure of the direct recovery attempt is `session.Fatal`; the race returns it without starting or keeping relay, and Link ends the lease `path_negotiation_lost` | `TestRaceRecoverFatalDirectFailureNeverFallsBackToRelay`, `TestLinkEndsTheLeaseOnAFatalRecoveryFailure`, `TestClassifyRecoveryErrKeepsOnlyReachabilityRecoverable` |
| S2-4 | The screen attachment holds its carrier's join (`session.HoldStreamWork`) until its pump, device writer and lane quiesced; its lane context ends with the carrier | `TestLinkHostJoinWaitsForWorkHeldPastTheHandler` (session seam; the adbcap use is located, no end-to-end held-device-write row) |
| S2-12 | A stall report ends only the carrier its lane was opened on (`Link.DeclareCarrierLostAt`) | `TestLinkLateStallReportOfAnOlderCarrierNeverEndsItsReplacement` |
| S2-7 | An unconfirmed Host carrier is lost at loss + grace | `TestLinkHostUnconfirmedCarrierNeverOutlivesTheWindow` (1.50 s against 3.01 s without the fix, grace 1.5 s) |
| S2-13 | Auto recovery pairs once on the windowed `rs-` ladder; relay `rv-`/`rd-` go by name from the paired slot | `TestAutoRecoveryHoldsOneWindowedLadderPerRGen` (≤3 per rgen, ≤6 nested; 6 for one rgen with the old two-ladder race) |
| S2-6 | Busy direction on outstanding age: video on the Host (oldest uncredited frame), input on the Caller (oldest unanswered request) | `TestCreditWindowStallsOnOutstandingAgeWithoutAFullWindow`, `TestProxyInputStalledForOutstandingRequests` |
| S2-9 | `commit_confirm` matches path, base and epoch | `TestSessionCommitConfirmMatchesTheFullTuple` |
| S2-10 | After a declared loss, a fresh frame and the probe count only under a new generation whose keyframe arrived | harness rows (F1/F3 pass under the stricter rule) |
| S2-14 | X5 gates first-frame TTFF | `TestX5TurnUDPFirstUnderHappyEyeballs` |
| S2-15 | F3oneway loses one end-to-end direction only | `TestHarnessFailoverRows/F3oneway` |

## Misses

- X4a: the direct pair at 0.71 s never beat the relay on this fabric. The
  spec allows either carrier, but no run shows direct first at 0.71 s.
- X5 needs the arranged slow relay profile (2 s WS setup). On the default
  loopback relay, TURN is not first.
- D1 at 20% wire loss is not timed: the 1 s QUIC loss estimate reads
  0.13-0.21 there, so its degrade decision fell past 5 s in 4 of 28 runs
  (see "D1 near threshold"). The timed loss row is 25% (spec D1 is
  15/25%); a smoother loss estimate was not attempted after review closed.
- The governor rows run with impaired direct and a healthy relay. Sustained
  QUIC smoothed RTT of 1 s (the severe arm) has a unit test
  (`TestGovernorSevereRTTReadsTheSmoothedRTT`) but no harness row.
- No Chromium (`screen ui`) run crosses a governed switch: the browser
  suite runs on a fixed carrier, and the harness rows check `screen.sock`
  (no end, no error-coded ack) instead.
- The cross-tier sibling capture is not built (gate closed, see
  `v090-02-cross-tier-capture.md`), and the same-tier warm screen lane
  before a voluntary Commit (spec §11, codex S3-7) is not implemented: a
  same-tier switch keeps the one parked capture but opens its screen lane
  and requests a fresh IDR only after the Commit. No row times a same-tier
  governed switch: the governor rows' decision-to-fresh-frame gaps
  (D1loss25open, D1rtt250open, D2, U1open) are all cross-tier crossings
  with a capture restart. This is held for est9 (Blocked on me).
- F3 rows run on relay only. A screen-only or one-direction hold on the
  direct QUIC path, an address or interface change, and clock skew have no
  hermetic harness row.
