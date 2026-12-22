# v0.9.0 carrier epochs: TLC models

These models check the lease-scoped carrier protocol of v0.9.0 Goal 02 (spec
§6 epochs, §8 recovery ladder): the epoch registry and its Commit guard, the
delivery gate, Owner Stop, the rendezvous ladder, and recovery from two
successive ambiguous cuts. Each guard the code relies on is a model constant.
The full model holds, and turning off any one guard produces a counterexample.

Run every config and assert its expected outcome:

```sh
docs/models/run.sh [path/to/tla2tools.jar]   # TLC 1.7.4; exit 0 when every row matches
```

Last run (TLC 1.7.4, `-workers 1 -checkpoint 0`):

| Config | Expected | Distinct states |
| --- | --- | --- |
| `ER_full` | clean | 158,419 |
| `ER_witness` | `NotDoubleAmbiguousRecovered` violated (the trace exists) | 4,377 |
| `ER_nofreeze` | `SingleDeliverable` violated | 15 |
| `ER_nojoin` | `SingleDeliverable` violated | 15 |
| `ER_noseal` | `NoDeliveryWhileRecovering` violated | 11 |
| `ER_nofloor` | `SingleDeliverable` violated | 3,141 |
| `ER_nostoprecheck` | `StopSupremacy` violated | 44 |
| `ER_nostopjoin` | `StopSupremacy` violated | 3 |
| `ER_window` | `Recoverable` violated | 1,061 |
| `RG_full` | clean | 56 |
| `RG_noprev` | `Intersect` violated | 5 |
| `RG_selfconfirm` | `Intersect` violated | 10 |
| `S_redial_go`, `S_redial_cf` | clean | 15,936 |
| `S_redial_cf_dead` | clean | 28,825 |
| `LV_redial_go`, `LV_redial_cf` | clean (`EventuallyPaired` holds) | 15,936 |
| `LV_nosuspect_go` | deadlock (never pairs) | 453,503 |
| `LV_bound_go`, `LV_bound_cf` | clean (`EventuallyPaired` holds) | 15,936 |
| `LV_boundunmarked_go` | deadlock (never pairs) | 231,368 |
| `LV_deadbound_cf` | clean (`EventuallyPaired` holds without the suspicion clearing) | 51,003 |
| `LV_deadbound_cf_noskip` | `EventuallyPaired` violated | 16,867 |
| `L_naive_go` | deadlock (never pairs) | 268,469 |
| `L_lowest_go` | `SocketBound` violated | 23,076 |

On this machine TLC 1.7.4 threw `ArithmeticException: Division by zero` on
most clean runs (`ER_full`: 0 of 4 printed "No error has been found", with or
without `-checkpoint 0`). The JVM exception log
(`-Xlog:exceptions=info`) shows the throw inside
`AbstractChecker.reportSuccess` (`BigDecimal.divide`). `javap -c` on
`ModelChecker.modelCheckImpl` shows that method is called only after the
search finished and the final liveness check returned success (`finalCheck`
at bci 647, `reportSuccess` at bci 772). `run.sh` therefore counts a run as
clean when it prints no violation and the exception log shows the throw in
`reportSuccess`. Any other exception fails the row.

## EpochRegistry.tla: registry, gate, Stop, two ambiguous cuts

The model has one Caller and one Host. The Caller issues epochs `i` and never
rolls `i` back. Every `Commit(e)` carries `base = e - 1`, the Caller's
previous `i`. The Host keeps a floor `h`, the highest epoch it has committed
or burned. It accepts `Commit(e)` on a live carrier only when `e > h`, and
then sets `h = e`. Reconciliation is folded into the Commit, so there is no
separate RecoveryHello. Accepting `e` burns every epoch the Caller gave up
below it.

The network loses and reorders messages. A `Cut` kills the live carrier, and
the next carrier is a fresh one (the recovery ctl). `MaxCuts = 3` covers two
successive ambiguous cuts as well as a cut during recovery. `MaxEpoch = 5`.

Invariants:

- `SingleDeliverable`: at most one epoch's payload is deliverable across both
  sides.
- `StopSupremacy`: after Owner Stop, the Host delivers nothing.
- `NoDeliveryWhileRecovering`: a recovering Host delivers nothing.
- `AgreedEpoch`: when both sides deliver, they deliver the same epoch.
- `FloorBelowIssued`: `h <= i`.
- `Recoverable`: a Caller committing on a carrier both sides treat as live is
  either accepted or already served.
- `MonotoneStep` (temporal property): neither `h` nor `i` ever rolls back.

| Guard (constant) | Code | Removed: counterexample (actions) |
| --- | --- | --- |
| `GFreeze`: the Caller freezes old delivery before sending Commit | pending: the voluntary switch is the S3 governor. In recovery the old carrier is already dead, so there is nothing to freeze | `CallerBeginSwitch, HostValidateCommit, HostPublish`: the Caller still delivers epoch 1 while the Host serves epoch 2 |
| `GJoin`: the Host joins old-epoch writers before it publishes | `Link.retireWork` resets a lost carrier's streams and cancels their context, and `Link.joinLost` joins every handler before each Host recovery round, so no Commit for the next epoch is accepted while one runs (`internal/session/epochwork.go`, `internal/session/link.go`); typed stream headers carry the carrier's epoch and the dispatcher checks it; only accepted streams (whose handler runs on the Host) are joined; Host-opened streams are reset with their carrier, and a retired carrier keeps an ended tracker so a stream it still hands out is closed at once; witnesses `TestLinkHostJoinsLostCarrierHandlersBeforeTheNextEpoch`, `TestLinkRetiredCarrierStreamsAreClosedAndOpenedStreamsDoNotHoldTheJoin` | same three steps: an old-epoch writer is still in flight when epoch 2 is published |
| `GRecoverySeal`: the Host seals active data when it enters recovery | a dead carrier ends its own data mux; `Link.OpenStream` refuses with retryable `reconnecting` until a carrier is installed (`internal/session/link.go`); witness `TestLinkOpenDuringRecoveryFailsPromptlyRetryable` | `Cut, HostDetectLoss`: a recovering Host still admits payload |
| `GFloor`: accept `Commit(e)` only for `e > h` | `Link.guardCommit` (`internal/session/link.go`) | `CallerBeginSwitch, HostValidateCommit, CallerResendCommit, HostPublish, CallerAck, CallerBeginSwitch, HostValidateCommit, HostPublish, CallerAck, HostValidateCommit, HostPublish`: a late retransmit of `Commit(2)` reinstalls a burned epoch |
| `GStopRecheck`: the Host rechecks Stop under the gate before it publishes | `Admit` (`gate.Stopped`) in `guardCommit` and again in `install`; witness `TestLinkStopBetweenGuardAndPublish` | `CallerBeginSwitch, HostValidateCommit, OwnerStop, HostPublishAfterStop`: an epoch validated before Stop is published after it |
| `GStopJoin`: Owner Stop joins every in-flight writer (the barrier) | `Gate.Revoke` (`internal/session/gate.go`) | `OwnerStop`: an in-flight writer on the served epoch outlives Stop |
| `GWindow` (added, not shipped): the Host also requires `h` in `{e-2, e-1}` | removed from `guardCommit`; witness `TestGuardCommitFolded` (`internal/session/link_guard_test.go`) | `CallerBeginSwitch, Cut, CallerDetectLoss, CallerRecoverCommit, Cut, CallerDetectLoss, CallerRecoverCommit, HostDetectLoss`: after two lost Commits `h = 1`, and `Commit(4)` is refused forever |

`GJoin` covers different work on the two crossings (v2.2.0). After a loss
the Host joins every handler of the lost carrier, as modelled. On a governed
switch the replaced carrier still works, and the Host joins only its exclusive
work: the screen attachment and its device writer (`HoldStreamWork`,
`carrierWork.drain`). The model's writer `hOld` stands for that work. The other
streams are ADB streams of one lease and one fence: they run beside each other
on a single carrier too, so their order against the next epoch's streams means
nothing. They finish on the replaced carrier. `GStopJoin` still covers them:
`Link.CloseDataLane` aborts every draining carrier with the serving one, and
each stream holds a gate permit. Witnesses:
`TestLinkGovernedSwitchIsMakeBeforeBreak`,
`TestLinkStopEndsTheDrainingCarrierToo`, `TestHarnessOwnerStopWhileDraining`.
Draining is not modelled in TLA+.

The `GWindow` row is why the shipped guard has no window. An earlier draft of
`guardCommit` rejected a Commit unless `h` was `base` or `base - 1`. TLC found
that two Commits lost in a row leave `h` two or more behind `base`, so the
lease could never recover. `TestGuardCommitFolded` fails with the window
restored: it reports `guardCommit(base 3, epoch 4) err=commit at or below the
recovery floor, want ok=true`.

`ER_witness` checks that two successive ambiguous cuts recover. It negates the
target state, so a violation is the witness trace. In that state Ack(2) and
Commit(3) were both lost, and both sides then serve epoch 4: `CallerBeginSwitch,
Cut, CallerDetectLoss, CallerRecoverCommit, Cut, CallerDetectLoss,
CallerRecoverCommit, HostDetectLoss, HostValidateCommit, HostPublish,
CallerAck`.

## RecoveryGen.tla: the recovery generation both sides dial

A side moves to `r + 1`, where `r` is the rgen the pair was found on, only
after a recovery Commit/CommitAck succeeded on the paired ctl (the model's
`hR = paired.r + 1`). The Host's Ack stays unconfirmed until the Caller's
`commit_confirm` arrives, and while it is unconfirmed the Host dials both
`rgen - 1` and `rgen`. Code: the carrier records its paired rgen
(`Session.SetPairedRGen`, set by `RelayRecovery` and `DirectRecovery`),
`Link.install` sets `rgen = paired + 1`, and `Round.RGens` plus the
`CommitConfirmed` wait are in `internal/session/link.go`; `commit_confirm`
is in `internal/tunnel/mux.go`. The invariant `Intersect` says the two dial
sets always share an rgen.

An earlier build incremented `rgen` on every accept regardless of the pair.
codex-02 (S2-1) executed the split the model rules out: two lost acks in a
row left the Host two generations ahead. `TestLinkRecoversAfterTwoLostAcks`
fails with that increment and passes with the paired rgen.

| Config | Guard removed | Counterexample |
| --- | --- | --- |
| `RG_noprev` | the unconfirmed Host also dials `rgen - 1` | `Pair, HostRecvHello, Cut`: the Ack is lost, the Host dials only `r + 1`, and the Caller dials `r` |
| `RG_selfconfirm` | the Host clears "unconfirmed" only on `commit_confirm` | `Pair, HostRecvHello, HostSelfConfirm, Cut`: the same split |

## Rendezvous.tla: the ladder inside one rgen

This model covers the clock-free ladder `rv-<rgen>-<s>` against both brokers. The same windowed ladder runs on `rs-<rgen>-<s>` (direct signaling) under
forced direct and under auto recovery; an auto recovery pairs once on `rs-`
and dials the relay `rv-`/`rd-` lanes by name from the paired rgen and slot
(`lend.AutoRecovery`), so a side runs one windowed ladder per rgen and
`SocketBound` applies to the lease as a whole, not per path (codex S2-13).
`*_go` is the Go broker: a duplicate role is refused with 1008 and the
pending socket closes. `*_cf` is the CF Worker, which adds a dead paired
Durable Object (`InitDead`). Stale state is included: a ghost waiting socket
whose TCP died unnoticed lasts until the pending timeout, and peer B may
arrive after A has lost sockets alone.

The shipped rule is `redial` (`internal/tunnel/rendezvous.go`):

- Only a broker 1008 excludes a slot and advances `s_base`.
- After a side's own connect failure or a failed pairing, it re-dials the
  same slot.
- A 1008 on a slot where this side lost a socket within the pending TTL may
  be its own ghost, so the side retries it.
- A connect that ran out its 1 s bound counts as such a lost socket: the
  upgrade may still have been in flight and land later as this side's own
  ghost (`BoundGhost`; `RelayRecovery.handshake` reports the bound as
  `connected`). Only an immediate failure is this side's own connect
  failure.
- The window is the `opened+1` lowest slots from `s_base` that no 1008
  excluded (`Skip`): an excluded slot gives its place to the next one, so
  a suspect slot retried until the pending TTL never keeps the window from
  a slot that can pair (codex S3-10). `ClearFair = FALSE` checks pairing
  without relying on the suspicion ever clearing, which is the 20 s TTL
  that would overrun the 30 s grace.

| Config | Rule | Result |
| --- | --- | --- |
| `S_redial_go`, `S_redial_cf`, `S_redial_cf_dead` | `redial` | `TypeOK` and `SocketBound` (at most 3 waiting sockets per side) hold |
| `LV_redial_go`, `LV_redial_cf` | `redial` | `EventuallyPaired` holds under fairness |
| `LV_nosuspect_go` | `remedy` (a refusal is always trusted) | deadlock: its own ghost excludes the slot the peer waits on |
| `LV_bound_go`, `LV_bound_cf` | `redial`, `BoundGhost = "suspect"` | `EventuallyPaired` holds |
| `LV_boundunmarked_go` | `redial`, `BoundGhost = "unmarked"` (the code before f2aecf8) | deadlock: a side's bound ghost draws a 1008 it trusts, it excludes the slot the peer waits on, and the two windows end up disjoint, both full, never paired |
| `LV_deadbound_cf` | `redial` + `Skip`, CF, slots 0..2 dead, `BoundGhost = "suspect"`, no suspicion clearing | `EventuallyPaired` holds: the window reaches slot 3 past the suspect slot 0 |
| `LV_deadbound_cf_noskip` | the same without `Skip` (the code before the S3-10 fix) | `EventuallyPaired` violated: slot 0 is suspect, 1 and 2 are excluded, and the window `{0}` never reaches 3 until the TTL clears 0 |
| `L_naive_go` | `naive` (advance on any close) | deadlock: the peers drift apart and never pair |
| `L_lowest_go` | `lowest` (window = lowest unrefused slots) | `SocketBound` violated |

Code witnesses: `TestLadder*` in `internal/tunnel/rendezvous_test.go`. With the
naive rule the ladder never pairs, and `TestLadderHostRedialsAfterFailedPairs`
covers the Host that re-dials after failed pairs.
`TestLadderWindowSkipsExcludedSlotsPastASuspectBase` (codex S3-10) runs
`DialLadder` with slots 0..2 refused for both roles and the Host's first
connect on slot 0 out of its bound: both pair on slot 3 in 0.6 s; with
the old window the Host never leaves slot 0 (6 s deadline, the TTL is
20 s).
`TestLadderConnectBoundGhostsKeepTheLaddersTogether` replays the bound ghost
through the real `RelayRecovery.CtlLadder` and broker: the Host's first
connect on each of rv-1-0..2 runs out its bound and its upgrade lands
afterwards. With the fix both pair (5.1 s, 4/4); with the bound reported as an
own connect failure the Host excludes 0..2 and both ladders run out their
15 s (4/4). This is the F1relay15 gate failure (2 of 40 runs on S2 and on S3
before the fix): the harness proxy holds every byte during the blackhole and
delivers the held upgrades when it heals.

## Candidate.tla: a governed candidate prepared while the carrier serves

The S3 governor prepares a make-before-break candidate (`gv-`/`gd-`/`gs-`
lanes) while the current carrier serves, then commits it through the same
Commit/Ack (`internal/session/candidate.go`). The Host retires the replaced
carrier's work, joins it within 2 s, and only then acks. A Cut can kill the
serving carrier at any point. Recovery then installs a fresh carrier with
only its own work; EpochRegistry already checks the sealing and joining
behind that step. The invariants:

- `SingleDeliverable`: only the serving carrier has admitted, unjoined
  work.
- `NoZombieServe`: a carrier whose work tracker was ended never keeps
  serving.

| Config | Guard removed | Counterexample | Code witness |
| --- | --- | --- | --- |
| `C_full` | none | clean (129 states) | |
| `C_noseal` | the candidate admits no payload before its Commit | `Prepare`: the candidate and the serving carrier both deliver | the dispatcher's commit admission gate; `TestLinkGovernedSwitchIsMakeBeforeBreak` |
| `C_nostale` | `Link.Switch` refuses a candidate prepared against a carrier that no longer serves | `Prepare, Cut, Recover, SwitchJoined`: the Host retires the dead carrier, not the serving one, whose writer outlives the crossing | `TestLinkGovernedSwitchRefusesAStaleCandidate` |
| `C_nojoinloss` | a failed join declares the replaced carrier lost (`guardCandidate`) | `Prepare, SwitchJoinFails`: the reset carrier keeps serving and closes every new stream | `TestLinkFailedSwitchJoinLeavesAWorkingLease` (fails with the guard removed: epoch 2 is never reached in 15 s) |

The model has no notion of time or concurrent rounds. Two timing rules
around the candidate are therefore tested only in Go, each with a mutant
that fails:

- `TestLinkStaleRecoveryEndsOnceACandidateReplacedItsCarrier`: a stale
  recovery round returns once a candidate replaced its carrier, even
  while that candidate is lost in turn.
- `TestLinkDroppedCandidateEndsTheHostRound`: a dropped candidate ends
  the Host's round (prepare `stop`).
- `TestLinkHostCandidateFailureEndsTheCallerDialAtOnce`: a Host candidate
  attempt that fails sends prepare `stop`, so the Caller's dial ends at once
  (without it the Caller waited out its 20 s budget).

## JoinLost.tla: two Commits joining retired work at once

Before the Host acks a Commit it joins the work of every carrier retired so
far (`Link.joinLost`). A governed switch and a recovery may join at the same
time. In codex S3-1 the two joiners shared one lost-work list and the first
to finish cleared it: the second's iteration panicked, and work retired
after the first joiner took its snapshot was never joined. The invariant:

- `NoUnjoinedDrop`: a retired carrier's work leaves the lost list only after
  a joiner joined it.

| Config | Guard removed | Counterexample | Code witness |
| --- | --- | --- | --- |
| `J_full` | none | clean (645 states) | |
| `J_noidentity` | a joiner removes exactly the works it joined, by identity | `JoinStart(switch), Retire(1), JoinEnd(switch)`: carrier 1 retired after the switch's snapshot and was dropped unjoined | `TestJoinLostConcurrentJoinersRemoveOnlyWhatTheyJoined` (fails with the identity removal reverted) |

## What the models leave out

- Time. Liveness detection (1 s challenge, three misses, the 4 s busy rule),
  grace windows, and the ladder's 0/100/250/500 ms retries are timers. They
  are checked by the hermetic tests in `internal/tunnel/liveness_test.go` and
  by the F rows in `docs/evidence/v090-02-failover.md`, not here.
- Cryptography and authentication. A message in the model is authentic. The
  ticket-bound handshake that gives the code this property is covered by
  `internal/tunnel` tests.
- Several streams. One writer per epoch stands for all ADB, RPC, and screen
  streams. Crossings reset in-flight streams (spec §11), and the model's
  `hOld` writer is the one that must be joined before publication.
- Direct and TURN carriers. A carrier is an abstract live/dead link, and the
  path choice (Happy Eyeballs, spec §7) is outside the model.
