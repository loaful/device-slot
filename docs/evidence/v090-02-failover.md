# v0.9.0 Goal 02 failover evidence

This file records the spec §13 rows of Goal 02 on the hermetic harness: the
TTFF rows X2/X3, late ICE X4, TURN-first X5, the outage rows F1-F4, and the
governor rows D1-D3, U1, P1a and P1b. Each row is an ordinary `go test`
case, so `make gate` fails when a gated row misses.

## How it was measured

- Machine: Apple M5 Pro, 15 cores, macOS (Darwin 27.3), Go 1.27.5, with
  other test runs active, so the CPU was contended.
- Each figure below comes from one `-race` run on the Slice tip named in its
  section. `DEVICE_SLOT_HARNESS_RUNS=<n>` repeats every row n times, and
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
| X2 | every UDP datagram dropped | relay | relay_dial | 1640.1 |
| X3a | the Caller's QUIC answer dropped after the server flight | relay | relay_dial | 1637.7 |
| X3b | every datagram dropped after ICE | relay | relay_dial | 1642.5 |

`TestHarnessX3PinFailureNeverFallsBack` passes: a Caller presenting the wrong
client key aborts and never falls back to relay. The production-default race
keeps the security contracts:
`TestE2EWrongCallerPinAbortsUnderHappyEyeballs` and
`TestE2ECtlLaneSecurityErrorAbortsUnderHappyEyeballs` abort without relay,
and `TestNegotiateCallerRelayWinStillAbortsOnDirectSecurityError` aborts when
the direct attempt reports a pin failure after relay was ready (codex S2-3).

## X4: late ICE (gate: epoch 1 = first Host-confirmed carrier, ≤2 commits)

UDP is dropped until 0.71, 2 or 5 s after the first datagram, then passes.

| row | ICE reachable at | epoch 1 path | reason | TTFF | commits |
|---|---|---|---|---|---|
| X4a | 0.71 s | relay | relay_dial | 1651.6 | 1 |
| X4b | 2 s | relay | relay_dial | 1650.0 | 1 |
| X4c | 5 s | relay | relay_dial | 1650.3 | 1 |

On this fabric, ICE reachable at 0.71 s still loses to the relay: pion's
check pacing completes the pair after the relay is Host-confirmed. The spec
allows either carrier for X4a. The upgrade after qualification is the S3
governor (row U1).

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
| F1relay0.5 | 500 | - | - | - | 920.0 (865.0/920.0) | 0 | 1 | survived | 10/10 | caller_released |
| F1relay2 | 2000 | - | - | - | 102.3 (32.2/102.3) | 0 | 1 | survived | 10/10 | caller_released |
| F1relay5 | 5000 | relay | 3851.0 | 3822.9 | 970.5 (896.8/970.5) | 1 | 2 | EOF +3850.9 | 10/10 | caller_released |
| F1relay15 | 15000 | relay | 3852.7 | 3874.7 | 1956.0 (1901.1/1956.0) | 1 | 2 | EOF +3852.5 | 10/10 | caller_released |
| F1auto5 | 5000 | relay | 3083.5 | 4078.5 | 1094.2 (1028.7/1094.2) | 1 | 2 | EOF +2982.9 | 10/10 | caller_released |
| F1direct5 | 5000 | direct_lan | 4117.7 | 3114.9 | 933.2 (898.9/933.2) | 1 | 2 | EOF +4017.0 | 10/10 | caller_released |

A blip of 2 s or less is never declared. Nothing changes: no crossing, one
stream generation, and the ADB stream open across it keeps its lines. A
declared outage ends the ADB stream open across it with EOF, and that stream
carries no line after the restore, so nothing is replayed. The next 10
`adb shell` calls all succeed. In auto mode the recovery races direct at 0
and relay at 700 ms. Across six repeated runs it recovered onto relay five
times and onto direct_lan once. Forced direct recovers only over ICE that
is signaled on the encrypted `rs-<rgen>-<s>` ladder, and a recovery onto
relay is a test error.

## F2: grace (gate: heals inside 30 s; ≥36 s ends liveness_lost at declaration + 30 s)

| row | outage | detect caller | detect host | end caller | end host | crossings | MTTR | shells after | owner cause |
|---|---|---|---|---|---|---|---|---|---|
| F2relay31 | 31000 | 3847.2 | 3819.4 | - | - | 1 | 899.8 | 10/10 | caller_released |
| F2relay36 | 36000 | 3856.8 | 3877.6 | 30000.4 liveness_lost | 30000.2 liveness_lost | 0 | - | - | liveness_lost |

`borrow --hold` exits 0 for every end cause and reports the cause in
`borrow_ended` (Goal 01 contract), so the row checks the owner's cause.
`TestLinkUnconfirmedCarrierKeepsTheFirstGraceWindow` covers a Host carrier
the Caller never confirmed: it no longer restarts the window. The Host ends
at declaration + 6.0 s with a 6 s grace. With the old restart it ended at
9.0 s (codex S2-7).

## F3: partial and ambiguous failures (gate: detection and recovery per §8, §9)

| row | held | detect caller | detect host | MTTR (frame/input) | crossings | shells after | owner cause |
|---|---|---|---|---|---|---|---|
| F3screen | relay screen video `v1-*` only | 4645.5 | 4642.2 | 215.9 (143.3/215.9) | 1 | 10/10 | caller_released |
| F3ctl | activation ctl `c1` only | 3801.8 | 4802.3 | 104.2 (39.5/104.2) | 1 | 10/10 | caller_released |
| F3data | activation data `d1` only | 4376.5 | 4375.8 | 99.1 (32.5/99.1) | 1 | 10/10 | caller_released |
| F3oneway | every channel, broker to Host only (Host -> Caller asserted flowing) | 3803.5 | 3874.3 | 931.3 (855.0/931.3) | 1 | 10/10 | caller_released |

F3screen relies on the busy video direction (codex S2-6). When the Host's
credit window has been full and uncredited for 4 s, the Host declares the
carrier lost. A static screen never fills the window
(`TestCreditWindowStalledForCountsOnlyAFullWindow`). Without the rule
neither side ever declares the loss.

The other F3 cases are covered by models and unit tests, not harness rows:

| case | witness |
|---|---|
| stale pending WS, ghost paired DO, one peer losing `rv` sockets s=0..2 | `docs/models/Rendezvous.tla` (configs `S_redial_*`, `LV_redial_*`, `LV_nosuspect_go`, `L_naive_go`, `L_lowest_go`); `internal/tunnel` ladder tests |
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

Pending in Slice S3.

## Repeatability and the gate

- `TestHarnessMatrixRows|TestHarnessLateICERows` with `DEVICE_SLOT_HARNESS_RUNS=20`
  under `-race` on `343b4ed`: 120 relay rows, 0 aborts (no direct attempt
  cancelled by the race was classified as a security failure; codex S2-3).
- `make gate` on `4cd5f78`: exit 0, `internal/cli` 626 s (the gate runs
  `go test -timeout 30m`; the 10 min default no longer fits the F rows).
  An earlier gate run on the same tip failed once in
  `TestS3_1_UnsentAcceptWriteFailurePreservesRIDAndSingleAccept`
  (`internal/lend`, untouched by this Slice; 8/8 passes alone): a load flake.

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
- F3 rows run on relay only. A screen-only or one-direction hold on the
  direct QUIC path, an address or interface change, and clock skew have no
  hermetic harness row.
