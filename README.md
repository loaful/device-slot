# device-slot

Standalone Go dual-audience CLI for exclusive Android and local iOS device, emulator, and simulator slot leasing with persisted per-slot fences, generation-named takeover, one-shot `exec`, and click-to-lend remote device sharing (`borrow` / `lend`).

## Click-to-lend (lending a phone to a remote agent)

Lend a physical Android phone attached to your Mac to a remote cloud agent with zero host daemon, zero share card, and one setup line:

1. **Owner setup (macOS, once)** — set `DEVICE_SLOT_BROKER` to your team's broker URL, then run:
   ```sh
   export DEVICE_SLOT_BROKER="https://relay.example.com/slot"
   brew install loaful/tap/device-slot && device-slot lend setup --broker "$DEVICE_SLOT_BROKER"
   ```
   `lend setup` saves the trusted broker URL in `<stateDir>/lend/config.json`, installs or repairs `~/Applications/device-slot Approver.app` bound to the stable CLI path and state root, checks `adb` as a GUI-launched process sees it (recording a non-standard `adb_path` when needed), configures default transport and STUN policy (`--transport auto|direct|relay`, `--stun <uri>`, `--no-stun`; default `auto` with `stun:stun.cloudflare.com:3478`), and sets the default keep-awake checkbox (`--keep-awake on` by default; pass `--keep-awake off` to opt out, or `--dry-run` to preview without writing). Off macOS, the cross-platform config step still works and the macOS applet step reports `capability_unsupported`.
2. **Remote Caller:**
   ```sh
   # Default interactive flow (1 command: opens the local phone preview UI immediately
   # in waiting state, prints lend_link on stderr, and goes Live automatically on Grant):
   device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ui

   # One-shot command (sends caller_released when the command exits):
   device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 15m \
     -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'

   # Headless task mode without preview UI:
   device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 15m --hold

   # In a second caller shell (same state dir), pass those printed values:
   ADB_SERVER_SOCKET="$ADB_SERVER_SOCKET" ANDROID_SERIAL="$ANDROID_SERIAL" \
     adb shell getprop ro.product.model
   device-slot borrow release --lease "$DEVICE_SLOT_LEASE"
   ```
   `borrow` prints one JSON `lend_link` event on stderr containing `web_url` (`https://<broker>/slot/open#v=2&...`, secrets strictly in `#`), `direct_url` (`device-slot://lend?v=2&...`), `caller_fingerprint`, and `offer_expires_at`. **Send the link 1:1** to the phone owner (never in a shared channel) together with `caller_fingerprint`, and always keep `adb logcat` bounded (`adb logcat -d -t 200` or `timeout 15s adb logcat ...`). Only after the owner clicks Grant and the Caller sends Accept does post-Grant negotiation run (`--transport auto|direct|relay`, default `auto`; `--direct-timeout`, default `5s`, 1s–30s; `--stun <uri>`, default `stun:stun.cloudflare.com:3478`; `--no-stun`). Once the Caller commits the chosen path (`direct_lan`, `direct_p2p`, or `relay`) and receives `CommitAck`, `borrow` emits a `borrow_connected` JSON line on stderr with the committed `path` (never raw candidates, IPs, or STUN URLs). Once active, `borrow --hold` reports `data.path` on stdout and always emits a `borrow_ended` JSON line on stderr with `path`, a typed `cause` (`caller_released`, `owner_revoked`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`, `interrupted`), and a zero-secret `close_report` before exiting `0`; `borrow -- <cmd>` emits `borrow_ended` only on abnormal termination or an unconfirmed release (`release_confirmed: false`) and returns the child's exit status.
3. **Owner click, verify, Grant, reopen, Stop:**
   - Click the 1:1 link (or paste `direct_url` into a browser, or run `device-slot lend accept` on a terminal). Any broker not configured via `lend setup` is refused with zero DNS or network dial.
   - The ephemeral loopback lend page (`internal/lendui`, `127.0.0.1:0`, single-use 256-bit `#boot=` fragment exchanged for an in-memory session token, no cookies, exact `Host`/`Origin`/`Sec-Fetch-Site`, strict CSP `frame-ancestors 'none'`) shows `[UNVERIFIED REMOTE CALLER]`, `caller_fingerprint` to compare with chat, explicit `info`/`view`/`interact`/`debug` rights, absolute local deadline, unverified advisory command, live hot-plug device picker across Android physical phones, Android emulators, iOS simulators (including shutdown simulators marked ready-on-boot), and paired physical iOS devices (with platform-specific virtual-device Debug notices and `Check Again`), and the keep-awake checkbox (`/usr/bin/caffeinate -i -t <sec> -w <pid>`, never re-armed). Cancel is default; closing or reloading the tab never approves, denies, or revokes.
   - After Grant, the page shows the committed path (`direct_lan`, `direct_p2p`, or `relay`), live countdown, keep-awake state, "Caller released" when the Caller finishes, and a **Stop** button. If you close the tab mid-lend, double-click `device-slot Approver.app` in Finder (or run `device-slot lend status --open`) to open a fresh page URL over the live lend's `0600` control socket, or stop from a terminal with `device-slot lend stop`.
   - All four device kinds (Android physical/emulator, iOS simulator/physical) are admitted under the symmetric host-wide virtual-device mutex (`resource_locked` / `virtual_device_exclusive` while any virtual lease occupies the host, or when granting a virtual device while another remote lease is active). Remote iOS grants expose `DEVICE_SLOT_IOS_SOCKET` (`0600` `ios.sock`, never raw UDID) for `device-slot ios info|apps|install|uninstall|launch|terminate|logs|screenshot|pull|push`. `adb forward`, `adb reverse`, DevTools, and lease renewal remain refused in click-to-lend mode (`debug` allows shell/install/logcat/screencap + screen view/input on Android or `cap/ios` operations on iOS; `info` is read-only device info).

## Commands

Run `device-slot` with no command for root help (text at a terminal, the full `schema` JSON off a terminal; exit 0).

- `device-slot ls` (`status`) — list Android and local iOS slots, live states, active leases, and persisted fences (`--platform`, `--device-set`, `--fields`, `--limit`). Strictly read-only.
- `device-slot lease` — acquire an idle matching Android or local iOS slot (`--platform`, `--phone`, `--fold`, `--tablet`, `--emulator`, `--simulator`, `--physical`, `--serial`, `--slot`, `--device-set`, `--profile`, `--owner`, `--bind-pid`, `--ttl`, `--wait`, `--export-env`, `--dry-run`) or explicitly replace an incumbent generation (`--takeover --slot <id> --replace-lease <id> --replace-fence <n>`).
- `device-slot renew [<serial>]` — extend TTL on an active lease without changing its generation (`--owner`, `--lease`, `--fence`, `--ttl`, `--dry-run`).
- `device-slot release [<serial>]` — release an active lease while keeping the persisted per-slot fence intact (`--owner`, `--device-set`, `--lease`, `--fence`, `--force --confirm <serial>`, `--dry-run`).
- `device-slot unpark <slot>` — verify zero lingering `adb reverse` mappings on a parked local Android slot and clear `cleanup_pending` (`--dry-run`).
- `device-slot exec [flags] -- <cmd...>` — acquire a dedicated one-shot lease, inject platform-specific identifiers into that child only (stripping cross-platform lease env), stream caller stdio, return the child exit status, and clean up its own lease generation and socket directory on orderly exit while keeping the persisted fence. Pass `--scoped` on Android to bind a per-lease `0600` AF_UNIX ADB smart socket inside a `0500` directory before the child starts (`ADB_SERVER_SOCKET`, `--profile full|h5`, `--enrolled-pkg`, `--chrome-devtools`, deadline revocation).
- `device-slot devtools [flags]` — acquire a dedicated Android lease, resolve a debuggable WebView (`--app <pkg>` or `--pid <n>`) or Chrome (`--chrome`) DevTools abstract socket directly over the scoped bridge with zero host `adb forward`, expose CDP on caller loopback (`--listen-port`), print its endpoint, and tear down on signal or lease expiry.
- `device-slot borrow [run|release]` — click-to-lend Caller verbs: emit a single-use 1:1 invitation link (`web_url`, `direct_url`, `caller_fingerprint`), filter by `--platform all|android|ios` and `--kind any|physical|simulator`, wait for owner consent across Android physical/emulator and iOS simulator/physical devices (subject to the host-wide virtual-device mutex), negotiate direct ICE/QUIC (`direct_lan`/`direct_p2p`) or relay (`--transport auto|direct|relay`, `--direct-timeout`, `--stun`, `--no-stun`), and run a one-shot command (`borrow -- <cmd>`) or hold a bounded non-renewable task session (`borrow --hold`, released via `borrow release --lease <id>`).
- `device-slot ios [info|apps|install|uninstall|launch|terminate|logs|screenshot|pull|push]` — run remote iOS operations strictly over a borrowed lease's `0600` AF_UNIX `ios.sock` (`DEVICE_SLOT_IOS_SOCKET` or `--socket`), with zero local `xcrun` calls and zero raw UDID export.
- `device-slot lend [setup|accept|status|stop]` — click-to-lend Host verbs: configure trusted brokers, default transport/STUN policy (`--transport`, `--stun`, `--no-stun`), GUI `adb_path`, `--keep-awake on|off`, and install/uninstall (`--uninstall`) the macOS URL-handler applet (`setup`), accept an invitation on stdin (`accept [--gui]`), inspect active/recent lends or reopen live lend pages (`status [--open] [--gui]`), and stop a live lend (`stop`).
- `device-slot broker [serve|status]` — run the routing-only WebSocket relay broker on a shared reverse-proxy path prefix (e.g. `/slot`, serving `/v1/lend`, `/v1/data`, `/v1/status`, `/healthz`, and `/open`) or inspect active relay channels.
- `device-slot doctor` — read-only diagnostics for `adb` and `xcrun` (`simctl`/`devicectl`) discovery, config validity, leases, persisted fences, and stale socket directories (`--device-set`).
- `device-slot schema [target|errors]` — machine-readable CLI and error-code schema (zero I/O: needs no state dir, config, `HOME`, `PATH`, or network).
- `device-slot skill [show [topic]|install]` — print or atomically install the embedded `SKILL.md` and `references/*.md` progressive-disclosure guides.
- `device-slot version [--check]` — print build version and capability flags with zero network or config I/O; `--check` also looks up the latest `loaful/device-slot` GitHub Release and reports whether this install is Homebrew-managed (`loaful/tap/device-slot`) or a standalone binary.
- `device-slot upgrade [--check] [--dry-run]` — move to the latest `loaful/device-slot` release. A Homebrew-managed binary (resolved path inside a Homebrew `Cellar/device-slot` keg) is upgraded only by running `brew upgrade loaful/tap/device-slot`; without `brew` it fails with that command as `next_action`. A standalone binary is replaced by an atomic rename only after the release tarball matches `SHA256SUMS`, the archive holds no entry outside its package directory, and the new binary reports the release version; a failed or interrupted (SIGINT/SIGTERM) post-swap check restores the previous binary, and one upgrade at a time holds the install directory (`resource_locked` otherwise). After `brew upgrade`, the installed version is read through `<prefix>/opt/device-slot` or `<prefix>/bin/device-slot` (never the old keg); a standalone upgrade refuses to act if the binary changed while it was planning. `--check` and `--dry-run` print the plan and change nothing.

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
- **Android**: `ANDROID_SERIAL`, `DEVICE_SLOT_LEASE`

Configured local-pool `"transport": "remote"` iOS slots (`slot.Manager`) fail closed with `capability_unsupported` (exit 5); remote iOS lending runs exclusively through click-to-lend (`borrow --platform ios` / `lend accept`) exposing `DEVICE_SLOT_IOS_SOCKET` (`0600` `ios.sock`) to `device-slot ios` verbs.

## Scoped ADB adapter and DevTools (`exec --scoped`, `devtools`)

On Android slots, `device-slot exec --scoped` runs an in-process host bridge (`internal/adbbridge`) and caller-side scoped ADB smart-socket adapter (`internal/adbadapter`):
- Exposes only the leased serial via a `0600` AF_UNIX socket inside a `0500` per-lease directory bound before the child starts (`ADB_SERVER_SOCKET=localfilesystem:<state>/leases/<lease>/adb.sock`). No listener or upstream socket FD is inherited by the child, and killing the wrapper leaves stock `adb` failing closed rather than autostarting an unscoped server.
- Enforces the `full` and `h5` service allowlists independently in both adapter and host bridge (`service_not_allowed` in `< 1s` with exact service string); serves `adb forward` strictly on caller loopback (zero host TCP listeners); rewrites `adb reverse` to host-chosen `0600` AF_UNIX sockets (`reverse:forward:norebind:`) and parks any slot whose reverse cleanup cannot be confirmed via `reverse:list-forward` as `cleanup_pending`.
- At lease expiry or preemption, the revocation barrier synchronously closes every active stream and reverse relay (delivering 0 bytes after acknowledgement), cutting off stopped children, surviving descendants, and already-accepted connections.
- `device-slot devtools [--app <pkg> | --pid <n> | --chrome]` exposes CDP on caller loopback without creating any host `adb forward` and closes with the lease.

## Outbound relay tunnel and routing-only broker

- **Outbound-only relay**: both the ephemeral host lend worker (`lend accept`) and remote caller (`borrow`) dial out to a routing-only broker (`broker serve`, serving `wss://<domain>/slot/...` behind a shared-443 reverse proxy with response buffering off and WebSocket compression disabled). The broker pairs `/v1/lend` rendezvous channels and `/v1/data` streams and relays AEAD ciphertext only; it holds zero lease-minting authority and cannot substitute endpoint keys.
- **Zero-trust host authority**: every lend grant is authorized interactively on the device host via the local lend page (`lend accept --gui`) or TTY (`lend accept`), pinned mutually over TLS 1.3 with the invitation seed and signed with an ephemeral host Ed25519 key kept strictly in process memory. Active lends share `<stateDir>/pool.lock`, monotonic per-slot fences, lease files, and `<stateDir>/audit.jsonl` with local slots (any pre-v0.4.0 entries under `<stateDir>/provider/audit.jsonl` are left untouched).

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

## Migrating from pre-v1.0.0 `adb-slot`

`device-slot` v1.0.0 retires `adb-slot` compatibility mode and automatic lookup of `ADB_SLOT_*` environment variables, `~/.adb-slot`, and `${XDG_CONFIG_HOME:-~/.config}/adb-slot`. Local Android leases export `DEVICE_SLOT_LEASE` instead of `ADB_SLOT_LEASE`.

The CLI uses `DEVICE_SLOT_STATE_DIR` when set, or `~/.device-slot` by default, and never looks up `~/.adb-slot` automatically. Before removing any obsolete alias, stop older `adb-slot` writers and wait for active leases to drain, then check whether `~/.device-slot` (or `DEVICE_SLOT_STATE_DIR`) symlinks to `~/.adb-slot`: preserve the canonical state directory and its persisted `fences/` intact—either keep pointing `DEVICE_SLOT_STATE_DIR` at it, or remove the symlink and move the canonical directory to `~/.device-slot`—before deleting any leftover `adb-slot` binary symlink or unused `~/.adb-slot` / `~/.config/adb-slot` path.

## Development and verification

```sh
make build
make test
make gate
make dist
```

`make gate` requires Go 1.27+, Bash 4.2+ (the Makefile auto-detects `/opt/homebrew/bin/bash` and `/usr/local/bin/bash` ahead of macOS `/bin/bash` 3.2, or pass `BASH=/path/to/bash` / place Bash 4.2+ first on `PATH`), `perl`, `python3`, and a real `adb` binary on `PATH` / standard SDK paths for the real-`adb` adapter suite. All tests are hermetic using a fake ADB server on an ephemeral loopback port, fake `adb`/`xcrun` scripts for CLI discovery tests, and temporary state/device-set directories; they never touch `~/.device-slot`, `~/.adb-slot`, TCP port 5037, the default CoreSimulator device set, or a paired iPhone.

On macOS the suite also compiles the embedded AppleScripts, verifies applet v2 stdin dispatch and Finder reopen (`on run`) in a temporary directory under a test-only URL scheme, and exercises the `internal/lendui` loopback page with fake-browser security and lifecycle tests; it never runs `lsregister`, writes `~/Applications`, or shows a dialog. The real macOS GUI flow is accepted by the device-host owner on a logged-in Mac (Gatekeeper on):
- Click-to-lend: run `scripts/macos-lend-acceptance.sh`, which records the results in `docs/evidence/macos-lend-acceptance.md`.
