# Tiered CI and the way to a release: what was run

Measured on 2026-12-27 on commit `3a1bc54`, before the merge. The full suite ran on GitHub from the temporary branch `ci-probe/tiered-ci`, whose `full.yml` starts on a push and takes the push for the candidate `v3.0.1-rc.1`. No tag was made or pushed, nothing was published, and no phone was leased.

## In short

| Question | Answer |
| --- | --- |
| How long is `make check`, all that a land waits for? | 111 s on a Mac with 15 cores; 209 to 291 s in 17 green runs on GitHub's Linux machines |
| Is the full suite green on GitHub? | yes, twice in a row: [run 52080398808](https://github.com/loaful/device-slot/actions/runs/52080398808), and [run 52081765810](https://github.com/loaful/device-slot/actions/runs/52081765810) on the final code, 18 minutes from push to end |
| Which version does a candidate's file report? | the final one, `v3.0.1`, not `v3.0.1-rc.1` |
| Does the promotion check tell commits apart? | 1 eligible case allowed, 8 ineligible ones refused, each for its own reason |

Not shown here: `release.yml` on a real tag, and `make hil` on a real phone. Both need a tag or a device that is the owner's to give.

## The candidate's files

The job `candidate` of run 52081765810 built them. Downloaded and checked on a Mac:

```console
$ gh run download 52081765810 -R loaful/device-slot -n candidate -D files && cd files
$ shasum -a 256 -c SHA256SUMS
device-slot_v3.0.1_darwin_amd64.tar.gz: OK
device-slot_v3.0.1_darwin_arm64.tar.gz: OK
device-slot_v3.0.1_linux_amd64.tar.gz: OK
device-slot_v3.0.1_linux_arm64.tar.gz: OK
$ tar -xzf device-slot_v3.0.1_darwin_arm64.tar.gz
$ device-slot_v3.0.1_darwin_arm64/device-slot version | jq -c '.data | {version, commit}'
{"version":"v3.0.1","commit":"a796e603b388cd0e173f6071fb46c41745b672e1"}
```

`a796e60` is the commit of the temporary branch. It differs from `3a1bc54` in `full.yml` alone:

```console
$ git diff --name-only a796e60 3a1bc54
.github/workflows/full.yml
```

These files are from a trial and were never published. For a real version, `release.yml` builds nothing: it publishes the files that the green `full.yml` run of the highest candidate uploaded. It names that upload by its id and then sees that the run was not started again since it was checked. So files that are replaced during the release make it fail. It also refuses files other than those that the `hil` status names by the checksum of their `SHA256SUMS`.

## The promotion check

`scripts/verify-promote.sh v3.0.1` ran in a throwaway clone with an `origin` of its own and a `gh` that answers from files, so the tags, the runs and the `hil` status below are made up; the script, the workflows and the commits are the real ones. `3a1bc54` is the candidate, `29a5872` is v3.0.0, from before these workflows.

| Case | Exit | What it said |
| --- | --- | --- |
| `rc.1` is green, its files are there, `hil` succeeded | 0 | `ok: v3.0.1 may publish the files of v3.0.1-rc.1 (run 7)` |
| no `hil` status | 1 | `refused: 3a1bc544… needs a successful hil status and has: none` |
| `hil` failed | 1 | `refused: 3a1bc544… needs a successful hil status and has: failure rc.1, a phone: 6 of 6 leases` |
| `full.yml` was red | 1 | `refused: full.yml run 7 for v3.0.1-rc.1 is failure` |
| the files have expired | 1 | `refused: run 7 has no candidate artifact left; tag the same commit as the next rc` |
| the tag has no release notes | 1 | `refused: the message of v3.0.1 has no body to use as release notes` |
| the tag is on another commit than `rc.1` | 1 | `refused: v3.0.1-rc.1, the highest candidate, is on 3a1bc544ca8e, but v3.0.1 is on 9bacc9add493` |
| `rc.2` and `rc.10` exist, `rc.10` on another commit | 1 | `refused: v3.0.1-rc.10, the highest candidate, is on 29a5872877ae, but v3.0.1 is on 3a1bc544ca8e` |
| a commit from before these workflows, all else green | 1 | `refused: pushing v3.0.1-rc.10 would not start full.yml at 29a5872877ae` |

The eligible case in full:

```console
$ scripts/verify-promote.sh v3.0.1
hil: success rc.1, a phone: 6 of 6 leases
ok: v3.0.1 may publish the files of v3.0.1-rc.1 (run 7)
rc=v3.0.1-rc.1
run_id=7
$ echo $?
0
```

## The full suite on GitHub

Each part of `make gate` is a job of its own. Green runs of all runs, and the seconds the green ones took:

| Part | Run 52077697764 | Run 52079123259 | Run 52080398808 | Run 52081765810 |
| --- | --- | --- | --- | --- |
| `static` | 1/1, 44 | 1/1, 47 | 1/1, 49 | 1/1, 50 |
| `contract` | 1/1, 25 | 1/1, 22 | 1/1, 33 | 1/1, 27 |
| `gate-packages` | 4/5, 233 to 313 | 4/5, 209 to 291 | 9/9, 197 to 314 | 1/1, 232 |
| `gate-cli` | 5/5, 1053 to 1106 | 5/5, 1023 to 1118 | 1/1, 1122 | 1/1, 1053 |
| `gate-matrix` | 5/5, 713 to 858 | 5/5, 692 to 1175 | 1/1, 854 | 1/1, 846 |
| `gate-reentry` | 5/5, 195 to 216 | 5/5, 197 to 214 | 1/1, 200 | 1/1, 206 |
| `gate-timing` | 5/5, 193 to 223 | 5/5, 193 to 224 | 1/1, 208 | 1/1, 219 |
| `make check` | 3/5, 213 to 259 | 4/5, 209 to 269 | 9/9, 212 to 291 | 1/1, 230 |
| candidate | built | built | built | built |

Three earlier runs shaped the parts: with 4 processors `TestMatrix` took 27 minutes and `TestReentry` more than 30, so each is a part of its own that runs 10 leases at a time (`LEASES`).

No timing test was moved to `make hil`, and no bound on the product was raised: `gate-timing` was green in 12 of these 12 runs.

### What the repeated runs found

Five runs of a part failed. The cause of each was found and fixed:

| Test | Cause | Where |
| --- | --- | --- |
| `TestScreenLaneRelayCapabilityMatrix/view`, `TestBorrowHoldInteractScreenSockEndToEnd`, `TestRegressionS2_1EndedLaneInputCancelledAndDropped` | the first shot or tap on a screen that had just opened could be refused, because its capture was registered after its hello was sent | product |
| `TestIOSHostEndToEndCapIOSAndOwnerStop/info_only` | a refusal that an iOS Host sent before it had the whole request reached the user as a canceled stream. Of 40 refused uploads of 8 MiB, 40 said `internal` before and 40 say `guard_refused` now | product |
| `TestWaitForGrantIdlePingDetectsDeadSocketAndStopsOnPairing` | the test took the HTTP request for WebSocket frames when the answer came early | test |
| `TestRoomReplacedPeerReleasesTheSender` | the test timed the 5 MiB behind the message it waits for; the wait itself is 60 to 100 ms, its bound is still 1 s | test |

The same stress in a container showed that one more case of the ping test gave its peer only 35 ms to connect. It now gives 400 ms and holds the ping for 1.1 s instead of 0.1 s, so the proportion that the case is about stays.

A test also showed a gap in the product. A borrower that takes shots and does not stream was not told of a new geometry epoch, though `docs/screen-wire.md` says that a hello announces it: in `TestScreenLaneRelayCapabilityMatrix/debug` its text input was refused as `superseded` for 15 s, until the next shot. v3.0.0 and v3.0.1 behave so, and the test took that shot to go on. Since then the hello comes to every connection, before the refusal, and the test sends its text again without a shot (`internal/screen/geometry_test.go` has the cases).

A stress run in a Linux container found the race of `lend stop` with the commit of a lease in the same way: 14 of 120 borrowers heard `transport_error` before, none of 180 after.

### Why no job runs on macOS

The first run asked for macOS machines. Three of those jobs were cancelled after 15 minutes in the queue, and two waited 13 and 15 minutes for a machine:

```text
The job was not acquired by Runner of type hosted even after multiple attempts
Due to capacity constraints, jobs targeting macOS arm64 runners may experience longer queue times.
```

The 11 tests that only a Mac can run are `make test-macos` (8 s), which `make hil` runs first, so a release still needs them.

## `make hil`

Rehearsed with the fake phone of the test suite and an earlier commit of this branch: 6 leases of 6, exit 0. The run on a real phone, on the candidate's files, belongs to the release:

```console
$ make hil BIN=<the unpacked candidate>/device-slot
```
