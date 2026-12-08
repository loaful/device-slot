# device-slot

Standalone Go dual-audience CLI for exclusive Android and local iOS device, emulator, and simulator slot leasing with persisted per-slot fences, generation-named takeover, one-shot `exec`, click-to-lend remote Android phone sharing (`borrow` / `lend`), Pool mode remote relay, and full `adb-slot` CLI parity.

## Click-to-lend (recommended for lending a phone to a remote agent)

Lend a physical Android phone attached to your Mac to a remote cloud agent with zero host daemon, zero share card, and one setup line:

1. **Owner setup (macOS, once)** — set `DEVICE_SLOT_BROKER` to your team's broker URL, then run:
   ```sh
   export DEVICE_SLOT_BROKER="https://relay.example.com/slot"
   brew install loaful/tap/device-slot && device-slot lend setup --broker "$DEVICE_SLOT_BROKER"
   ```
   `lend setup` saves the trusted broker URL in `<stateDir>/lend/config.json`, installs or repairs `~/Applications/device-slot Approver.app` bound to the stable CLI path and state root, checks `adb` as a GUI-launched process sees it (recording a non-standard `adb_path` when needed), and sets the default keep-awake checkbox (`--keep-awake on` by default; pass `--keep-awake off` to opt out, or `--dry-run` to preview without writing). Off macOS, the cross-platform config step still works and the macOS applet step reports `capability_unsupported`.
2. **Remote Caller (cloud executor):**
   ```sh
   # One-shot command (sends caller_released when the command exits)
   device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 15m \
     -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'

   # Task mode (run the holder in its own terminal/job; after Grant it prints JSON
   # with data.adb_server_socket, data.android_serial, and data.device_slot_lease
   # and stays running until released, stopped, or expired):
   device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 15m --hold

   # In a second caller shell (same state dir), pass those printed values:
   ADB_SERVER_SOCKET="$ADB_SERVER_SOCKET" ANDROID_SERIAL="$ANDROID_SERIAL" \
     adb shell getprop ro.product.model
   device-slot borrow release --lease "$DEVICE_SLOT_LEASE"
   ```
   `borrow` prints one JSON `lend_link` event on stderr containing `web_url` (`https://<broker>/slot/open#v=2&...`, secrets strictly in `#`), `direct_url` (`device-slot://lend?v=2&...`), `caller_fingerprint`, and `offer_expires_at`. **Send the link 1:1** to the phone owner (never in a shared channel) together with `caller_fingerprint`, and always keep `adb logcat` bounded (`adb logcat -d -t 200` or `timeout 15s adb logcat ...`). Once active, `borrow --hold` always reports termination (`caller_released`, `owner_revoked`, `expired`, `disconnected`) via a `borrow_ended` JSON line on stderr and exits `0`; `borrow -- <cmd>` emits `borrow_ended` only on abnormal termination or an unconfirmed release (`release_confirmed: false`) and returns the child's exit status.
3. **Owner click, verify, Grant, reopen, Stop:**
   - Click the 1:1 link (or paste `direct_url` into a browser, or run `device-slot lend accept` on a terminal). Any broker not configured via `lend setup` is refused with zero DNS or network dial.
   - The ephemeral loopback lend page (`internal/lendui`, `127.0.0.1:0`, single-use 256-bit `#boot=` fragment exchanged for an in-memory session token, no cookies, exact `Host`/`Origin`/`Sec-Fetch-Site`, strict CSP `frame-ancestors 'none'`) shows `[UNVERIFIED REMOTE CALLER]`, `caller_fingerprint` to compare with chat, explicit `debug` or `info` rights, absolute local deadline, unverified advisory command, live hot-plug physical Android phone picker (`device` / `unauthorized` / `offline`, `Check Again`), and the keep-awake checkbox (`/usr/bin/caffeinate -i -t <sec> -w <pid>`, never re-armed). Cancel is default; closing or reloading the tab never approves, denies, or revokes.
   - After Grant, the page shows the live countdown, keep-awake state, "Caller released" when the Caller finishes, and a **Stop** button. If you close the tab mid-lend, double-click `device-slot Approver.app` in Finder (or run `device-slot lend status --open`) to open a fresh page URL over the live lend's `0600` control socket, or stop from a terminal with `device-slot lend stop`.
   - Remote emulators (`emulator-*`), remote iOS, `adb forward`, `adb reverse`, DevTools, and lease renewal are refused in click-to-lend mode (`debug` allows shell/install/logcat/screencap on the chosen physical Android phone; `info` is read-only device state and fixed properties).

## Commands

Run `device-slot` with no command for root help (text at a terminal, the full `schema` JSON off a terminal; exit 0).

- `device-slot ls` (`status`) — list Android and local iOS slots, live states, active leases, and persisted fences (`--platform`, `--device-set`, `--fields`, `--limit`). Strictly read-only.
- `device-slot lease` — acquire an idle matching Android or local iOS slot (`--platform`, `--phone`, `--fold`, `--tablet`, `--emulator`, `--simulator`, `--physical`, `--serial`, `--slot`, `--device-set`, `--transport`, `--profile`, `--owner`, `--bind-pid`, `--ttl`, `--wait`, `--export-env`, `--dry-run`) or explicitly replace an incumbent generation (`--takeover --slot <id> --replace-lease <id> --replace-fence <n>`).
- `device-slot renew [<serial>]` — extend TTL on an active lease without changing its generation (`--owner`, `--lease`, `--fence`, `--ttl`, `--dry-run`).
- `device-slot release [<serial>]` — release an active lease while keeping the persisted per-slot fence intact (`--owner`, `--device-set`, `--lease`, `--fence`, `--force --confirm <serial>`, `--dry-run`).
- `device-slot exec [flags] -- <cmd...>` — acquire a dedicated one-shot lease, inject platform-specific identifiers into that child only (stripping cross-platform lease env), stream caller stdio, return the child exit status, and clean up its own lease generation and socket directory on orderly exit while keeping the persisted fence. Pass `--scoped` on Android to bind a per-lease `0600` AF_UNIX ADB smart socket inside a `0500` directory before the child starts (`ADB_SERVER_SOCKET`, `--profile full|h5`, `--enrolled-pkg`, `--chrome-devtools`, deadline revocation).
- `device-slot devtools [flags]` — acquire a dedicated Android lease, resolve a debuggable WebView (`--app <pkg>` or `--pid <n>`) or Chrome (`--chrome`) DevTools abstract socket directly over the scoped bridge with zero host `adb forward`, expose CDP on caller loopback (`--listen-port`), print its endpoint, and tear down on signal or lease expiry.
- `device-slot borrow [run|release]` — click-to-lend Caller verbs: emit a single-use 1:1 invitation link (`web_url`, `direct_url`, `caller_fingerprint`), wait for owner consent on a physical Android phone, and run a one-shot command (`borrow -- <cmd>`) or hold a bounded non-renewable task session (`borrow --hold`, released via `borrow release --lease <id>`).
- `device-slot lend [setup|accept|status|stop]` — click-to-lend Host verbs: configure trusted brokers, GUI `adb_path`, `--keep-awake on|off`, and the macOS URL-handler applet (`setup`), accept an invitation on stdin (`accept [--gui]`), inspect active/recent lends or reopen live lend pages (`status [--open] [--gui]`), and stop a live lend (`stop`).
- `device-slot broker [serve|status]` — run the routing-only WebSocket relay broker on a shared reverse-proxy path prefix (e.g. `/slot`, serving `/v1/lend`, `/v1/data`, and `/open#v=1|2`) or inspect connected hosts and announced slots.
- `device-slot provider [status|setup|serve|share|enroll|unenroll|principal|approve|deny|preempt|drain|undrain|unpark]` — save host defaults (`setup`), run the outbound-only device-host lease authority, print the Caller share card (`share`), manage executor trust profiles and caller principals, approve/deny device-code requests over local `0600` `host.sock` (one step at a terminal, or `--url` with the caller's `device-slot://approve` link), preempt/drain active leases, and unpark verified `cleanup_pending` slots.
- `device-slot auth [status|login|logout]` — manage persistent `0600` caller Ed25519 identity keys and revocable broker login sessions.
- `device-slot doctor` — read-only diagnostics for `adb` and `xcrun` (`simctl`/`devicectl`) discovery, config validity, leases, persisted fences, stale socket directories, and host-enrolled `trust: shared_uid` executor audiences (`--device-set`).
- `device-slot schema [target|errors]` — machine-readable CLI and error-code schema (zero I/O: needs no state dir, config, `HOME`, `PATH`, or network).
- `device-slot skill [show|install]` — print or atomically install the embedded `SKILL.md`.
- `device-slot version [--check]` — print build version and capability flags with zero network or config I/O; `--check` also looks up the latest `loaful/device-slot` GitHub Release and reports whether this install is Homebrew-managed (`loaful/tap/device-slot`) or a standalone binary.
- `device-slot upgrade [--check] [--dry-run]` — move to the latest `loaful/device-slot` release. A Homebrew-managed binary (resolved path inside a Homebrew `Cellar/device-slot` keg) is upgraded only by running `brew upgrade loaful/tap/device-slot`; without `brew` it fails with that command as `next_action`. A standalone binary is replaced by an atomic rename only after the release tarball matches `SHA256SUMS`, the archive holds no entry outside its package directory, and the new binary reports the release version; a failed or interrupted (SIGINT/SIGTERM) post-swap check restores the previous binary, and one upgrade at a time holds the install directory (`resource_locked` otherwise). After `brew upgrade`, the installed version is read through `<prefix>/opt/device-slot` or `<prefix>/bin/device-slot` (never the old keg); a standalone upgrade refuses to act if the binary changed while it was planning. `--check` and `--dry-run` print the plan and change nothing. Not available as `adb-slot`.

## Local iOS slots, selectors, and exports

`device-slot` discovers local iOS slots strictly through read-only list commands on the host that owns the devices:
- Simulators: `xcrun simctl --set <dir> list -j` (defaulting `<dir>` to `DEVICE_SLOT_SIMULATOR_SET` or `~/Library/Developer/CoreSimulator/Devices`, overridable with `--device-set <dir>` or per-slot `device_set` in `config.json`).
- Physical devices: `xcrun devicectl list devices --json-output - --timeout 5`.

`device-slot` only discovers and leases local iOS slots: it never boots, installs, launches, or erases on a caller's behalf, and never relies on CoreSimulator's nondeterministic `booted` selector.

Selectors:
- `--platform ios` (composes with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`).
- `--simulator` selects a booted iOS simulator (`role`: `phone` or `tablet`; shutdown/booting simulators appear as `state: "absent"` with `absent: "shutdown"`/`"booting"`).
- `--platform ios --physical` selects a paired, reachable physical iOS device (`devicectl` `connected` or wired/localNetwork `available`; unpaired/disconnected/disabled-developer-mode devices appear as `absent`).
- `--device-set <dir>` pins `ls`, `lease`, and `exec` strictly to iOS simulators in `<dir>` (whereas `DEVICE_SLOT_SIMULATOR_SET` sets the default simulator set without filtering out Android or physical iOS slots).

Exported environment variables (`lease --export-env`, JSON `data.exports`, and `exec` child env; native `--export-env` unsets inactive managed lease variables before exporting so platform switches never leave stale identifiers behind):
- **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE`
  ```sh
  slot_env="$(device-slot lease --simulator --device-set ~/Library/Developer/CoreSimulator/Devices --export-env)" \
    && eval "$slot_env" \
    && xcrun simctl --set "$SIMULATOR_DEVICE_SET" get_app_container "$SIMULATOR_UDID" com.example.app
  ```
- **Physical iOS device**: `IOS_DEVICE_ID` (CoreDevice identifier), `IOS_DEVICE_UDID` (hardware UDID when reported), `DEVICE_SLOT_LEASE`
  ```sh
  slot_env="$(device-slot lease --platform ios --physical --export-env)" \
    && eval "$slot_env" \
    && xcrun devicectl device info details --device "$IOS_DEVICE_ID"
  ```
- **Android**: `ANDROID_SERIAL`, `ADB_SLOT_LEASE`

Remote iOS capabilities are not supported in local-only mode: any remote lease request for an iOS slot (`--transport remote|auto|p2p|relay` or a configured `"transport": "remote"` iOS slot) fails closed with `capability_unsupported` (exit 5).

## Scoped ADB adapter and DevTools (`exec --scoped`, `devtools`)

On Android slots, `device-slot exec --scoped` runs an in-process host bridge (`internal/adbbridge`) and caller-side scoped ADB smart-socket adapter (`internal/adbadapter`):
- Exposes only the leased serial via a `0600` AF_UNIX socket inside a `0500` per-lease directory bound before the child starts (`ADB_SERVER_SOCKET=localfilesystem:<state>/leases/<lease>/adb.sock`). No listener or upstream socket FD is inherited by the child, and killing the wrapper leaves stock `adb` failing closed rather than autostarting an unscoped server.
- Enforces the `full` and `h5` service allowlists independently in both adapter and host bridge (`service_not_allowed` in `< 1s` with exact service string); serves `adb forward` strictly on caller loopback (zero host TCP listeners); rewrites `adb reverse` to host-chosen `0600` AF_UNIX sockets (`reverse:forward:norebind:`) and parks any slot whose reverse cleanup cannot be confirmed via `reverse:list-forward` as `cleanup_pending`.
- At lease expiry or preemption, the revocation barrier synchronously closes every active stream and reverse relay (delivering 0 bytes after acknowledgement), cutting off stopped children, surviving descendants, and already-accepted connections.
- `device-slot devtools [--app <pkg> | --pid <n> | --chrome]` exposes CDP on caller loopback without creating any host `adb forward` and closes with the lease.

## Outbound relay tunnel, routing-only broker, and executor trust gate

- **Outbound-only relay**: the device host (`provider serve`) and remote callers dial out to a routing-only broker (`broker serve`, serving `wss://<domain>/slot/...` behind a shared-443 reverse proxy with response buffering off and WebSocket compression disabled). The broker relays AEAD ciphertext only and cannot mint tickets or substitute endpoint keys.
- **Host-only authority & device-code approval**: every grant is authorized on the device host via either a verified enrolled Ed25519 principal or an owner-approved device-code request bound by an 80-bit out-of-band SAS authenticator. `exec --device-code` exits 2 off a TTY without `--wait`, prints approval instructions before polling (a clickable `approve_web_url`, `https://<broker-host>/slot/open#v=1&host=...&req=...&code=...`, whose fields stay in the fragment the broker never receives, plus the `device-slot://approve` `approve_url`), holds the ticket strictly in caller memory, and discloses unverified callers as `[UNVERIFIED DISKLESS CALLER]`. A denied request ends with `lease_not_approved` (exit 3).
- **macOS one-click approval**: `device-slot provider url-handler install` generates a small applet under `~/Applications` that opens `device-slot://approve` links in a native dialog (`provider approve --gui`) showing every prompt field from the host's `host.sock`; Cancel (also Escape, Return, and the timeout) sends nothing, and only a click on Deny or Approve decides. `provider serve` logs each arriving request and, with `--notify auto` (or `provider setup --notify auto`), also posts a passive notification; the default is `off`. `url-handler status` reports drift after a move or upgrade; `url-handler uninstall` removes the applet. Dismiss any request you did not start.
- **Executor trust gate**: remote leasing is refused by default (`executor_isolation_unverified`). Hosts explicitly enroll executors as `isolated_network` or `distinct_uid` (backed by a recorded two-direction second-tenant isolation probe report) or `shared_uid` (explicit owner risk acknowledgement, slot confinement, host-approved non-renewable `exec` only, no forward/reverse/DevTools, mandatory `"every user of executor <X>"` audience disclosure).
- **Direct transport with relay fallback (`--transport auto|p2p|relay`)**: `provider serve --direct` starts a structurally direct-only embedded Tailscale userspace netstack (`internal/tsnetdirect`) compiled with hardened `TSNET_BUILD_TAGS` (zero host TCP listeners, portmapper/routing off, no adb exposed to tailnet; UDP underlay sockets reported by `doctor`). WireGuard data packets can never traverse DERP or Tailscale PeerRelay: `--transport p2p` fails explicitly if no direct UDP path forms within `--direct-discovery-timeout`, and `--transport auto` falls back strictly to the Goal 04 WSS relay. Mid-upload path drops never replay an install.
- **Benchmarks**: see [docs/bench/transport.md](docs/bench/transport.md) (Tier A 150 MB @ 40 ms RTT multiplexer comparison) and [docs/bench/apk-150mb.md](docs/bench/apk-150mb.md) (Tier B real-hardware 142.08 MB APK delivery benchmark).

## Output and exit codes

Off a terminal (or with `--json`), standard commands write one JSON envelope `{ok, v: 1, data|error, meta, warnings}` to stdout and keep stderr empty. At a terminal (or with `--pretty` or `lease --export-env`), human or shell text goes to stdout and diagnostics go to stderr with stdout empty. `exec` declares `output: "passthrough"`: once the child starts, it streams the child's stdout/stderr verbatim and returns the child's exit status (even when `--json` is passed); `--dry-run` previews and pre-launch failures use the standard JSON envelope or text diagnostics.

Exit classes (`device-slot schema errors`):
- `0` ok (success, `--dry-run` preview, or idempotent no-op)
- `1` runtime (`adb_unavailable`, `internal`, `broker_unreachable`)
- `2` usage (`usage_error`, `invalid_input`, `confirmation_required`, ...)
- `3` auth (`ticket_invalid`, `lease_not_approved`, ...)
- `4` not found (`not_found`, `slot_not_enrolled`)
- `5` conflict (`no_free_slot`, `slot_offline`, `already_leased`, `held_by_other`, `resource_locked`, `fence_mismatch`, `superseded`, `capability_unsupported`, ...)
- `6` guard refusal (`guard_refused`, `service_not_allowed`, ...)
- `130` / `143` interrupted / terminated after cleanup

## `adb-slot` compatibility

When invoked with `argv[0] == "adb-slot"`, the binary enables legacy Android-only compatibility mode:
- Reads `ADB_SLOT_*` environment variables (`ADB_SLOT_STATE_DIR`, `ADB_SLOT_CONFIG`, `ADB_SLOT_ADB_PORT`, `ADB_SLOT_OWNER`, `ADB_SLOT_LEASE`, `ADB_SLOT_TRACE_ID`) with `${XDG_CONFIG_HOME:-~/.config}/adb-slot/config.json` and `~/.adb-slot` defaults.
- Preserves the legacy `{0,1,2,4,5,6}` `schema errors` shape, `status` alias, `--export-env` two-line shell output, `--force --confirm <serial>` / unattended guard (`ME_UNATTENDED`, `AGY_UNATTENDED`, `OWL_DISPATCH_RUN`, `OWL_DISPATCH_RUN_ID`), and legacy `skill` output; never queries `xcrun` or exposes iOS slots.
- See [docs/cutover/adb-slot.md](docs/cutover/adb-slot.md) for the quiesced drain check, one-step switch, rollback procedure, and caller repository patches.

## Development and verification

```sh
make build
make test
make gate
make dist
```

`make gate` requires Go 1.27+, Bash 4.2+ (the Makefile auto-detects `/opt/homebrew/bin/bash` and `/usr/local/bin/bash` ahead of macOS `/bin/bash` 3.2, or pass `BASH=/path/to/bash` / place Bash 4.2+ first on `PATH`), `perl`, `python3`, and a real `adb` binary on `PATH` / standard SDK paths for the real-`adb` adapter suite. All tests are hermetic using a fake ADB server on an ephemeral loopback port, fake `adb`/`xcrun` scripts for CLI discovery tests, and temporary state/device-set directories; they never touch `~/.device-slot`, `~/.adb-slot`, TCP port 5037, the default CoreSimulator device set, or a paired iPhone.

On macOS the suite also compiles the embedded AppleScripts, verifies applet v2 stdin dispatch and Finder reopen (`on run`) plus v1 `approve` dispatch in a temporary directory under a test-only URL scheme, and exercises the `internal/lendui` loopback page with fake-browser security and lifecycle tests; it never runs `lsregister`, writes `~/Applications`, or shows a dialog. The real macOS GUI flows are accepted by the device-host owner on a logged-in Mac (Gatekeeper on):
- Click-to-lend (v0.3): run `scripts/macos-lend-acceptance.sh`, which records the results in `docs/evidence/macos-lend-acceptance.md`.
- Pool mode one-click approval (v0.2): run `scripts/macos-approval-acceptance.sh`, which records the results in `docs/evidence/macos-approval-acceptance.md`.
