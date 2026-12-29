# CodeFly headless pre-auth: acceptance evidence (OWL-68)

Spec: `~/me/epics/2026-12-20-device-slot-codefly-preauth/spec.md` §9.
Branch `feat/owl-68-codefly-preauth`, base `e8aebe3`. Every witness below is a hermetic test (fake `adb`/`xcrun`, loopback Go broker or bare `workerd`, `t.TempDir()` or short `/tmp/ds-*` state dirs). None touches `~/.device-slot`, `~/Applications`, LaunchServices, port 5037, a real device, or the default CoreSimulator set.

Evidence kinds follow the resident rules: **executed** (a run that fails when the claim is wrong), **located** (`file:line`), **mutation** (the witness was run against a deliberately broken build and went red).

## §9 criteria

| # | Criterion | Witness | Kind |
|---|---|---|---|
| 1 | One command, Provider side, all four kinds | `TestLendOfferOneCommandEveryDeviceKind` (`internal/cli/lend_offer_test.go`): Android physical, Android emulator, iOS simulator, and iOS physical fakes, with `CLAUDECODE=1` set (an agent session). Each exits 0 in < 2 s and prints one envelope whose only URL is `claim_url`. The lease's `PID` is the live worker, with `phase: offered`. `TestLendOfferHoldsNoCallerDescriptor` times both capture shapes through `captureDetached` (timings below). | executed |
| 2 | No hang | `TestLendOfferHoldsNoCallerDescriptor`: the launcher's stdout, stderr, and an unrelated fd 3 are pipes, and each reaches EOF while the worker lives. Mutation: making `execrun.SpawnDetached` pass the launcher's `os.Stderr` to the worker hangs `TestScreenServeDetachWithUI` at its first pipe-captured launch (`screen_detach_test.go:102`, `panic: test timed out`). | executed, mutation |
| 3 | Single use | Go broker `TestClaimOfferReadyPairSpliceAndSingleUse` (a second claimer is refused). CF `test/claim.test.ts` "acks the offer waiter … refuses a second claimer". `TestClaimBootstrapWrongSeedOrPinNeverConsumes` and `TestClaimBootstrapMismatchedRequestIsDeniedWithoutConsuming` (a wrong seed or pin leaves the offer claimable). `TestOfferWorkerConcurrentClaimantsGrantOnce`. `TestBorrowClaimEndToEnd`: a duplicate open gets `already_leased`, and a claim from a second state root fails. | executed |
| 4 | Expiry and stop | `TestLendOfferStopExpiryAndStaleFence`: an unclaimed offer releases at claim expiry and the fence never decreases. A stale `--fence` gets `fence_mismatch` and touches nothing. `stop_argv` works while `offered`. `TestLendOfferStopAndTerminateWhileActive`: `stop_argv` and SIGTERM each end an `active` lease, keep the fence, and write history. `TestOfferWorkerExpiresUnclaimed`, `TestOfferWorkerClaimWindowSurvivesClockJumps`. | executed |
| 5 | Mac trust | `TestBorrowClaimRefusesBeforeAnyIO` covers five cases: a broker not in `cfg.Brokers`, an expired link, `--gui` on an `info` offer, and two malformed links. The injected dialer and resolver record zero DNS lookups and zero dials, and `recordingMac` sees zero browser opens. Positive control: `TestBorrowClaimRecordingDialerSeesTheClaimDial` (the same recorder sees `relay.example.com:443` on a trusted link). Mutation: removing the broker gate fails the refusal test with `opens = 1`. | executed, mutation |
| 6 | Secrets | Offer side: `assertNoClaimSecret`, called from `TestLendOfferOneCommandEveryDeviceKind` (all four kinds, right after the offer) and `TestLendOfferStopAndTerminateWhileActive` (after an active claim ends, when audit and history have rows). It scans every regular file under the state dir (leases, fences, `audit.jsonl`, `history.jsonl`, config), the worker's argv (`ps -o command=`), and `lend status` for the link, its fragment, `r`, and `i`. A planted seed is its positive control. Claim side: `TestBorrowClaimDetach` (the worker argv carries no link, and no secret is on disk). Direction 2: `borrow_detach_test.go:221` (`assertNoSecretsUnderDir` with the rid, the seed, and `web_url`). Codec: `TestClaimOfferRoundTripAndSecretHygiene`, whose mutation check is noted in the next row. Broker requests carry only `id=<rid>`, `role`, and `exp` (`internal/lend/claim.go:657`, `:703`); the seed lives only in the fragment. Worker env: the worker gets the launcher's environment, copied before the link exists (`internal/cli/detach.go:128`). Raw iOS UDIDs: `TestLendOfferOneCommandEveryDeviceKind` checks the envelope and status, and `TestLendOfferPolicyRulings` checks dry-run (`lend_offer_test.go:383`). | executed, located |
| 6a | Stringer redaction (found while writing this doc) | `ClaimOffer.String` printed the rid. Nothing formatted it, but it was the one path by which the rid could reach error text. Commit `7c9565f` redacts it. `TestClaimOfferRoundTripAndSecretHygiene` now fails on a formatted rid; with the rid restored it fails (`claim_test.go:122`). | executed, mutation |
| 7 | Broker | Go: `TestClaimAndLendKeySpacesAreDisjoint` (a cross-direction join gets 404 before upgrade), `TestLendCallerNeverReceivesReadyFrame`, `TestClaimReadyFrameAlwaysPrecedesSplicedFrames`, `TestWorkerSendsTheSameReadyFrame`, `TestClaimOfferReWaitsAfterABogusClaim`. CF `test/claim.test.ts`: 9 cases, including 429 before upgrade on a failed reservation (never 101 then 1013) and the cross-direction 404. Ready only after ack: `TestDialClaimOfferFailsClosedAgainstAnOldBroker`. The existing `caller|host` tests are unchanged: no pre-existing `internal/broker/*_test.go` or `deploy/cf-broker/test/*.ts` file is modified (manifest below). | executed, located |
| 8 | Direction 2 | `TestBorrowDetachLifecycle`: `borrow --detach` exits 0 with `web_url` and `request_id`. `borrow wait --request` returns `lease_pending` (exit 5, retryable) before Grant, then the endpoints envelope after a fake owner Grant. `release` while live. `TestBorrowDetachPendingOutcomes`: release while pending gives `cancelled`; deny gives `lease_not_approved` (exit 3); SIGKILL gives `worker_lost`; an unknown id gives exit 4; SIGTERM gives `cancelled`; `--detach -- true` is exit 2; `--pretty` prints text. `TestBorrowRequestReleaseWhileConnecting` covers release while connecting, but only as a unit test (see Uncovered). `TestBorrowDetachUnpublished`. | executed |
| 9 | Deletion | `TestShareIsRetiredWithoutShims`. On this branch's binary: `schema share` gives 4; `schema lend.offer`, `schema borrow.claim`, `schema borrow.wait`, `schema borrow.status`, and `schema borrow.run` give 0; `schema lend setup` gives 2; `borrow --grant-stdin` gives 2. `grep -rn 'Executor == "share"' internal` prints nothing. `schema errors` lists `share_disabled` as `retired: device-slot share was removed and no command emits this code`. | executed |
| 10 | Skill | `TestSkillRoutesRolesFirst`, `TestCallerPlaybook*`, `TestSkillDoesNotDrift` (without `-update`). `bin/device-slot --json skill show` contains the routing table (`\| Situation \| Do this \|`), "When to open the WebUI proactively", `lend offer`, `borrow claim`, `borrow --detach`, and `screen serve --ui --detach`, and the frontmatter names iOS. The cold-agent suite is below. | executed |
| 11 | Direction 2 wire compatibility | `TestCallerSigRuleFollowsBootstrapPurpose`: a v1.0.0-shaped Caller with no `CallerSig` is still admitted on a lend bootstrap. `TestClaimHostRequiresCallerSigOnTheDataLane` and `TestClaimBootstrapGrantsTheFrozenOfferAndRequiresCallerSig`: a claim hello without a valid `CallerSig` is rejected. `TestClaimAndLendALPNsNeverCrossWire` and `TestClaimAndLendGrantsNeverCrossVerify`. The existing Direction 2 relay tests (`borrow_e2e_test.go`, `internal/tunnel/*_test.go`) are unmodified. | executed, located |
| 12 | Crash recovery record | `TestLendOfferCrashLeavesARecoveryRecord`: SIGKILL of an `offered` worker and of an `active` worker. The next mutating operation removes the lease, keeps the fence, and appends `lend_reaped` / `worker_lost` to audit and history. `TestReaperRecordsADeadLendWorker`, `TestReaperLeavesNonLendLeasesUnrecorded`. | executed |
| 13 | Policy rulings | `TestLendOfferPolicyRulings`: no gate flag and no env succeeds; the claim window defaults to 5 m (`claim_ttl_sec: 300`); `--claim-ttl 11m` is refused; `--rights` defaults to `interact`; `--rights info` without `--no-screen` and `--no-screen` with `interact` are usage errors. `borrow claim --gui` on an `info` offer refuses before network I/O (`TestBorrowClaimRefusesBeforeAnyIO`). `CLAUDECODE=1` is set in every row of `TestLendOfferOneCommandEveryDeviceKind`, so an offer works inside an agent session. The only reader of a harness session variable in the tree is the `release --force` guard (`internal/slot/manager.go`); no other verb reads one. `TestLendConfigRetiredShareKeysFailLoudly`: a config with `share_enabled` fails loading with a hint naming the key. | executed, located |
| 14 | Local detach (P6) | `TestScreenServeDetachWithUI`: `screen serve --serial emulator-5554 --ui --no-open --detach` exits 0 in < 2 s under both capture shapes. `BindPID` is the worker. The envelope keeps `socket` and adds `owner` and `stop_argv`. UI Release is enabled with `--owner` omitted under `interact`. Running `stop_argv` as printed ends the worker and keeps the fence. `TestScreenServeDetachViewRightsAndShot`: a `view` page has no Release button, and `--detach` without `--ui` serves `screen.sock` for `screen shot`. `TestScreenServeDetachHonorsWait`: `--wait 30s` against a busy slot is honored past 20 s. `TestScreenServeForegroundEnvelopeUnchanged`. `TestScreenServeDetachUIReleaseAndUnpublished`: POST `/api/release` ends the worker and keeps the fence, and a closed-stdout launcher leaves no lease and no worker. `TestScreenServeUIForeground`: the browser opens exactly once. | executed |
| 15 | Gate | See Gates. | executed |

### Capture timings (§9.1, §9.14)

`captureDetached` (`internal/cli/lend_offer_test.go`) runs each launch through `python3 -I` with `subprocess.run(capture_output=True, timeout=10)` and through `/bin/sh -c 'out=$("$@") && printf "%s" "$out"'`. It fails on a non-zero exit or on more than 2 s. A non-race run on this branch (`go test -v`, Apple Silicon, other sessions' test load on the host) measured:

| Command | `subprocess.run(capture_output=True)` | `$(...)` |
|---|---|---|
| `device-slot --json lend offer --platform android --kind physical` | 1.136 s | 1.13 s |
| `device-slot --json borrow --broker <loopback> --detach --transport relay` | 716 ms (the first launch in the test) | 38 ms |
| `device-slot --json screen serve --serial emulator-5554 --ui --no-open --detach` | 98 ms | 597 ms (the first launch in the test) |

The first launch in each test pays cold-start costs (page cache, process startup). `lend offer` waits for the broker's ready ack before it reports `ready`, which is why it is the slowest.

### Audit review fixes (agy-17)

| Finding | Fix | Witness (fails without the fix) |
|---|---|---|
| [blocker] A claim with no transport intersection consumed the offer and recorded the rejected claimer's fingerprint (spec §4.3) | `085e5e4`: a picker Deny before the seal is Fresh, so the worker re-enters its wait; `callerFP` is set only after the seal | `TestOfferWorkerTransportDenyNeverConsumes`: a compatible retry on the same link is granted, and an expiry after the Deny records an empty `caller_fp`. `TestClaimBootstrapPickerDenyNeverSeals` replaces `TestClaimBootstrapMatchedRequestSealsEvenOnDeny`, which asserted the defect. |
| [should] `borrow claim --gui` with a failed browser open used the link and held an invisible lease (spec §4.5); text-mode hold output dropped the fallback URL | `8895c6e`: fail before any broker dial, with a native dialog naming the Terminal fallback; `textBorrowHold` prints `# screen ui: open <url>` as an eval-safe comment | `TestBorrowClaimGUIBrowserFailureLeavesNoInvisibleLease` (zero dials, one dialog, no `#boot=` and no link anywhere, no lease file). `TestBorrowHoldTextShowsTheUIFallback` (the fallback line is there, and `eval` of the output still sets `DEVICE_SLOT_LEASE`). |
| [should] `lend offer --dry-run` skipped the readiness and WDA capability checks | `192a221`: `PreviewOfferDevice` runs `verifyDeviceIdentity` and `Rights.CapabilitiesFor` the way the reservation does | `TestLendOfferDryRunAgreesWithLive`: dry run and live offer both refuse an iOS simulator with no WDA under `interact`, with `capability_unsupported` and `lend setup --ios`. |

## Cold-agent suite (§10)

There were 12 cases. Two fresh same-family subagents (general-purpose, no repository context) got only the shipped skill text. That text was extracted from `bin/device-slot --json skill show` (SKILL.md plus `provider`, `local-slots`, `troubleshooting`, and `commands`) into a scratch dir. Each subagent answered six cases with the commands it would run, its message to the human, and what it would avoid. Every extracted command was then run against the branch binary in an empty hermetic state dir with `DEVICE_SLOT_BROKER` set. Every one parsed: none produced `usage_error`. Each ended either `ok` or with the expected `not_found`, `invalid_input` (a synthetic claim link), or `ambiguous_slot`, because no device exists there. The full flows those commands start are covered end to end by the §9 witnesses above.

| Case | Routed to | Verdict |
|---|---|---|
| C1 executor provider | `lend offer --platform android --kind simulator`, `claim_url` 1:1, report `stop_argv`, end turn; avoids `screen ui` on the executor | pass |
| C2 Mac login, OTP mid-task | `screen serve --serial R5CT123 --ui --detach --rights interact`, ask the human to type the code, release by `stop_argv` | pass |
| C3 CI-only adb | `exec --scoped --emulator -- ./gradlew connectedDebugAndroidTest`, no UI | pass |
| C4 headless reverse borrow | `borrow --detach`, `web_url` 1:1, repeated `borrow wait --request --timeout 2m`, `borrow release --request`; no `nohup`, `&`, or redirects | pass |
| C5 remote iOS sim | `borrow --platform ios --kind simulator --rights interact --ui` | pass |
| C6 Mac claim | `printf '%s\n' "$URL" \| device-slot --json borrow claim --ui` (stdin, never argv) | pass |
| C7 multi-device ambiguity | asks which emulator, then `lend offer --device <serial>` | pass |
| C8 missing WDA | falls back to `ios install/launch/logs` over `ios.sock` | pass (doc gap below) |
| C9 no browser (`Background`) | `exec --scoped --serial R5CT999 -- adb shell dumpsys battery`, no UI | pass |
| C10 mid-task prompt | `screen ui --socket … --lease …` on the live hold, asks the human to answer | pass |
| C11 expired link | asks the sender for a fresh link | pass |
| C12 stale stop | reads `lend status`, does not stop the newer lend | pass |

Three gaps the cold agents named were closed in `67126ea`: `claim_expires_at` in the offer instructions, what a `fence_mismatch` from `lend stop` means, and the expired-claim action pointing to a fresh `lend offer`. The remaining gaps predate this change and are listed under Found: what `wda_unavailable` ends, the iOS `interact` readiness fields, and `screen serve` against a slot the agent already holds.

## Uncovered faults

- **`lend offer` stopped during boot.** A stop before the worker publishes `ready` is witnessed only in-process (`TestOfferWorkerStopBeforeClaim`, `TestOfferWorkerRollsBackWithoutPublish`). There is no process-level test that kills the worker between spawn and `ready`.
- **Release while connecting.** The connecting phase lasts milliseconds against loopback fakes, so `TestBorrowRequestReleaseWhileConnecting` drives the request state machine directly rather than catching a real worker in that phase.
- **§9.14 headline without `--no-open`.** The detached path with a real browser open is witnessed in two halves: the foreground in-process open (`TestScreenServeUIForeground`, `recordingMac` opens = 1) and the detached `--no-open` worker. A detached worker opening a browser cannot be tested hermetically: it would launch the host's real browser.
- **Reserved, not run here:** the real-executor smoke on CodeFly and the browser click-path measurement on a preconfigured Mac.

## Gates

Run on `cb2610b` (this doc's own commit changes only this section).

| Gate | Result |
|---|---|
| `make gate` (build, gofmt, vet, `go test -race -count=1 -timeout 30m ./...`, contract verifier) | exit 0 in 22m36s; `internal/cli` 1342.7 s of the 1800 s timeout; `verify-cli-contract: PASS (424 checks)` |
| `deploy/cf-broker`: `npm ci && npm test && npm run test:interop` | pass: 87 + 10 tests, interop 2 files / 4 tests |
| `npm --prefix tests/screen-browser test` | pass |
| `make dist` from a clean tree | exit 0: four tarballs plus `SHA256SUMS` |
| Schema and deletion probes (§9.9) and `skill show` greps (§10) | as listed in the table above |

After the audit fixes (tip `f9c8fe9`): `make gate` failed once. Every package passed except `internal/lend`, where `TestRIDLifecycleReentryReplayAndDeny` got a 409 instead of a 404 on a re-dial right after a Deny. That test and its Direction 2 path are unchanged on the branch, and it did not reproduce in a base-vs-tip run (0/50 on each). On the same tip, a rerun of `go test -race -count=1 ./internal/lend` passed, the contract verifier passed (424 checks), gofmt is clean, `TestSkillDoesNotDrift` passed without `-update`, and `make dist` exited 0.

Earlier `make gate` runs on this branch failed only in tests that did not reproduce in base-vs-tip comparison runs:
- `TestHarnessPipelineRows` (`B1relay` p95 drift under load);
- `TestScreenLaneRelayRevokeDataBarrier` (0/30 on the base and on every bisected commit);
- `TestPhysicalXcodebuildRunnerStopKillsProcessGroupAndTerminatesPostBarrier` (0/30 on both).

None of their packages changes on the branch. One earlier run also caught a real data race in `TestBorrowClaimEndToEnd`, a test this branch adds; `2485f37` fixed it.
