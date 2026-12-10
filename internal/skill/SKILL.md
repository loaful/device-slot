---
name: device-slot
description: Lease and release shared Android and local iOS device, emulator, and simulator slots with per-slot fencing, generation-named takeover, and one-shot exec, or borrow a remote host's physical Android phone through click-to-lend (`borrow` / `lend setup`).
---

# device-slot

Coordinates exclusive Android and local iOS device leases across concurrent agents and terminal sessions using non-blocking file locks (`flock`), persisted per-slot monotonic fences, TTL expiry, and dead-PID auto-reaping. It also lends a host's physical Android phone to a remote Caller through a routing-only relay via click-to-lend (`borrow` + `lend setup`, no host daemon required).

## Which role are you?

- **Remote Caller** (you run on a cloud executor and need a human owner's physical Android phone): follow the 5-step Remote Caller playbook (`borrow`) below. Never run `lease`, `lend setup` (including `--dry-run`), or `lend accept`, and never scan local host config files to guess a broker URL.
- **Local agent** (the device or simulator is attached to the machine you run on): run `lease`, `exec`, `release`, and `unpark` locally (see Local iOS selectors and Commands below).
- **Device-host helper** (you run on the owner's Mac that lends its phone): help the owner with the Host quickstart (`lend setup` for click-to-lend). Only the owner grants, approves, denies, or confirms on the device host, so an agent never clicks Grant, approves, denies, or confirms on the owner's behalf.

## Remote Caller playbook (cloud executor agent)

Use click-to-lend (`borrow`) whenever you work with a human who has an Android phone on their Mac. No host daemon, share card, or executor enrollment is needed.

1. **Get the broker URL.** Prefer a broker URL given in the user's current turn, else `$DEVICE_SLOT_BROKER`. If neither is present, ask the user once immediately. Never probe host commands or scan local host config files to guess a broker URL. Always bind the chosen URL to `DEVICE_SLOT_BROKER` in the same shell invocation (or pass it directly to `--broker`) so a user-supplied URL overrides any inherited shell variable.
2. **Start one background holder directly.** Skip `device-slot version`, `adb version`, and network checks on the happy path (check them only after an error). Start one background or resumable job with `--json` before `borrow` so the `lend_link` event stays one JSON line on stderr even under a PTY:
   - Interactive or multi-step work (when the user asks to open a link or borrow a device):
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --hold
     ```
   - One bounded, self-contained command already given by the user:

     <!-- playbook-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl <ttl> \
       -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
     ```

   Request minimum-privilege `--rights` for the task: `--rights view` for watch-only screen preview, `--rights interact` for screen preview plus touch/key/text input, `--rights debug` (default) when you also need ADB, or `--rights info` for read-only device state and fixed properties (`info` has no screen preview):
   - Watch-only screen preview (`view` hold):

     <!-- playbook-view-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --rights view --hold
     ```
   - Read-only device info (`info` command):

     <!-- playbook-info-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --rights info --ttl <ttl> \
       -- adb shell getprop ro.product.model
     ```
3. **Send `lend_link` 1:1 immediately.** Read stderr until the first JSON line with `"event":"lend_link"` (opening the rendezvous can take a few seconds). **Send the link 1:1** to the phone owner, never in a shared channel (anyone who reads the link first can race the single-use rendezvous and offer a fake device). Include ONLY three items in the first message so it stays clean for humans:
   - The clickable `web_url` Markdown link: `[Lend an Android phone](<web_url>)`
   - `caller_fingerprint` (so the owner can compare it on their local lend page before clicking Grant)
   - `offer_expires_at`

   Send `direct_url` (`device-slot://lend?v=2&...`) or the terminal fallback (`device-slot lend accept`, pasting the link on stdin) only if the owner says the web link did not open.

   **Two links, two people.** Never mix the lend link (for the phone owner) with the screen preview link (for the Caller only):

   | Link | Recipient | Rule |
   |---|---|---|
   | `lend_link.web_url` (`https://.../open#...`) | Phone owner, 1:1 private chat | Send only to the phone owner. The Caller (human or agent) must NOT click the owner launch button to start the native approver: only a native host connection occupies the single-use rendezvous route (viewing, previewing, or curling the passive page itself does not). |
   | `lend_link.direct_url` (`device-slot://lend?...`) | Phone owner | Send only if the phone owner says the web page did not launch the native app. |
   | `screen ui` (`http://127.0.0.1:<port>/#boot=...`) | Caller ONLY, own browser on the same machine | Single-use loopback URL; never share or log it. On a remote executor, `127.0.0.1` is the executor host. |
4. **Wait automatically on the same holder.** Keep reading the same process's output; the owner does not need to reply after clicking Grant. For `borrow --hold`, readiness depends on the granted rights:
   - Under `debug` or `info`, stdout emits `data.adb_server_socket`, `data.android_serial`, and `data.device_slot_lease` (with `data.expires_at`; `debug` also emits `data.device_slot_screen_socket`). Confirm the lease and its expiry time to the user and proceed with your `adb` commands using those exact values (`ADB_SERVER_SOCKET`, `ANDROID_SERIAL`) under the same `DEVICE_SLOT_STATE_DIR` and `HOME`.
   - Under `view` or `interact`, readiness uses `data.device_slot_screen_socket` (with `data.android_serial`, `data.device_slot_lease`, and `data.expires_at`) and does NOT require `data.adb_server_socket`.
   - To open the browser screen preview after Grant (`view`, `interact`, or `debug`), read `data.device_slot_lease` and `data.device_slot_screen_socket` from the SAME holder's stdout under the same `DEVICE_SLOT_STATE_DIR` and `HOME`, and run:

     <!-- playbook-screen-ui-example -->
     ```sh
     device-slot --json screen ui --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --no-open
     ```

     Local callers may omit `--no-open` to open their default browser directly; otherwise open `data.url` only in the Caller's own browser on the same machine (never share or log it).
   - When done, bind `DEVICE_SLOT_LEASE` to this holder's `data.device_slot_lease` in the release shell (or pass that exact ID to `--lease`) and run `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`. For `borrow -- <cmd>`, the command runs automatically after Grant and releases on exit. Lends are never renewed (default 15m; owner max defaults to 30m, hard cap 2h).
5. **Recover only after explicit exit.** Reuse the same holder while waiting and never start a second `borrow` while the first is still running (`borrow` reconnects across transient broker drops until `offer_expires_at`, and Owner Cancel or closing/reloading the lend page keeps the invitation waiting on the same link). Decide whether to retry only after the process exits with a concrete error. On `device_code_expired`, stop and wait for the user to ask to reopen before starting one fresh `borrow`.

### Rules

- **Two links, two people.** `lend_link.web_url` (`https://.../open#...`) and fallback `lend_link.direct_url` (`device-slot://lend?...`) go ONLY to the phone owner in 1:1 private chat; the Caller must NOT click the owner launch button to start the native approver (only a native host connection occupies the single-use rendezvous route, whereas viewing/previewing/curling the passive page does not). The `screen ui` URL (`http://127.0.0.1:<port>/#boot=...`) is for the Caller ONLY in their own browser on the same machine — single-use loopback, never share or log it (on a remote executor, `127.0.0.1` is the executor host).
- **Bounded logs.** Never run an unbounded `adb logcat` or `adb shell logcat` over a remote session: an open stream keeps the metered relay data path busy and holds the lease until its TTL. Take snapshots (`adb logcat -d -t 200`, or `adb logcat -c` before the repro and `adb logcat -d -t 500` after it), or where `timeout` exists, follow a stream for a fixed time (`timeout 15s adb logcat --pid="$PID"`). Bound retry loops too.
- **Scoped ADB socket.** Rely on `ANDROID_SERIAL` and `ADB_SERVER_SOCKET` (injected for `borrow -- <cmd>`, or passed explicitly from `data.android_serial` and `data.adb_server_socket` for `--hold` under `debug`/`info`; `view`/`interact` expose only `data.device_slot_screen_socket`). `borrow` always serves stock `adb` through a per-lease `0500` scoped adapter socket, so never unset or override `ADB_SERVER_SOCKET`. Never run `adb kill-server`, `adb connect`, `adb root`, or `adb -H`/`-P`. Under `debug` rights, `adb forward`, `adb reverse`, and DevTools are refused.
- **Secrets and consent.** Never post a lend link in a shared channel, write a ticket or invitation seed to disk, pass `--yes` as consent, or grant/approve on the host's behalf. If stderr must go to a file, use owner-private scratch (mode 0600) and delete it afterwards.

### Troubleshooting and errors

- **Preflight and connectivity diagnostics (run only after an error).** Only when `borrow` or an in-lease `adb` command fails, check `device-slot version`, `adb version`, and reachability of the broker URL from the executor before retrying.
- **On-device prompts (`INSTALL_FAILED_USER_RESTRICTED`).** `adb install` failing with `INSTALL_FAILED_USER_RESTRICTED` is the phone refusing the install, not the lend grant: often an unanswered USB-install confirmation on its screen, sometimes a device policy that forbids installs. Do not retry in a loop. Ask the owner to check the phone (allow the install on its screen, or turn on its "Install via USB" developer option). Once your `borrow -- <cmd>` child has exited (or you called `borrow release`), the lend is gone: a retry is one fresh `borrow` that the owner grants again.
- **Active-lend termination (`borrow_ended`).** Once a lend is active, `borrow --hold` always reports termination with a typed cause (`owner_revoked` from Stop / `lend stop`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`, `interrupted`, or `caller_released`) and a zero-secret `close_report` on stderr as one JSON `{"event":"borrow_ended","cause":"...","close_report":{...}}` line and exits `0`. `borrow -- <cmd>` emits `borrow_ended` on stderr only on abnormal termination (`owner_revoked`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`) or an unconfirmed release (`release_confirmed: false`) and otherwise exits with the child's exit status without emitting `borrow_ended`.

**Errors.** Pre-grant and CLI failures return a JSON error envelope; branch on `error.code`:
- `lease_not_approved` (exit 3): the owner explicitly denied the request (or local caller interrupt cancelled `borrow` before Grant). Stop and ask.
- `device_code_expired` (exit 3): the invitation expired before Grant (including after Cancel or tab close). Wait for the user to ask to reopen, then start one fresh `borrow` and say it replaces the old link.
- `approval_binding_failed` / `ticket_invalid` (exit 3): cryptographic verification failed; stop and verify the broker URL and fingerprint with the owner.
- `capability_unsupported` (exit 5): remote emulators, remote iOS, or unsupported rights/platform modes fail closed; a physical Android phone is required.
- `service_not_allowed` (exit 6): forward, reverse, DevTools, or a disallowed ADB service was attempted under the granted rights.
- `broker_unreachable` (exit 1): relay could not be reached; verify the broker URL or retry after the holder exits.
- `held_by_other` / `cleanup_pending` / `slot_offline` (exit 5): the slot is leased by another owner, parked pending `device-slot unpark <slot>`, or offline.

## Local iOS selectors and exports

`device-slot` discovers local iOS slots with strictly two read-only commands — `xcrun simctl --set <dir> list -j` and `xcrun devicectl list devices --json-output - --timeout 5` — and never boots, installs, launches, or erases devices on a caller's behalf.

- **Selectors** (shared by `lease` and `exec`; `ls` also accepts `--platform` and `--device-set`):
  - `--platform ios` (narrows `ls`, `lease`, `exec` to iOS; combines with `--simulator`, `--physical`, `--phone`, `--tablet`, or `--slot <id>`).
  - `--simulator` (iOS simulator), `--tablet` (e.g. iPad simulator), `--physical` (combine with `--platform ios` for physical iOS devices).
  - `--device-set <dir>` pins `ls`, `lease`, and `exec` strictly to iOS simulators in `<dir>` (`DEVICE_SLOT_SIMULATOR_SET` overrides the default `~/Library/Developer/CoreSimulator/Devices` set without filtering out other platforms/kinds).
  - `--slot <udid|devicectl-id>` / `--serial <id>` selects one explicit device or simulator.
- **Explicit exports** (emitted by `lease --export-env`, JSON `data.exports`, and `exec` child env; never relies on the nondeterministic `booted` selector):
  - **iOS simulator**: `SIMULATOR_UDID`, `SIMULATOR_DEVICE_SET`, `DEVICE_SLOT_LEASE` — invoke `xcrun simctl --set "$SIMULATOR_DEVICE_SET" <verb> "$SIMULATOR_UDID" ...`.
  - **Physical iOS device**: `IOS_DEVICE_ID` (CoreDevice identifier for `xcrun devicectl ... --device "$IOS_DEVICE_ID"`), `IOS_DEVICE_UDID` (when reported), `DEVICE_SLOT_LEASE`.
  - **Android**: `ANDROID_SERIAL`, `ADB_SLOT_LEASE`.
- **Remote iOS refusal**: remote iOS is unsupported and fails closed with `capability_unsupported` (exit 5); click-to-lend only lists physical Android phones.
- **Local `cleanup_pending` recovery**: if reverse-mapping cleanup could not be confirmed on a local Android slot, the slot stays parked (`cleanup_pending`) until verified clean with `device-slot unpark <slot>`.

## Host quickstart (device-host owner)

### Click-to-lend on macOS (no daemon)

1. **One-line setup** (set `DEVICE_SLOT_BROKER` to your team's relay broker URL first):
   ```sh
   export DEVICE_SLOT_BROKER="https://relay.example.com/slot"
   brew install loaful/tap/device-slot && device-slot lend setup --broker "$DEVICE_SLOT_BROKER"
   ```
   `lend setup` saves the exact trusted broker URL in `<stateDir>/lend/config.json`, installs or repairs `~/Applications/device-slot Approver.app` bound to the stable CLI path and state root, checks `adb` as a GUI-launched process sees it (recording a non-standard `adb_path` when needed), and sets the default keep-awake checkbox (`--keep-awake on` by default; pass `--keep-awake off` to opt out, or `--dry-run` to preview without writing). Off macOS, the cross-platform config part still works and the macOS applet step reports `capability_unsupported`.
2. **Accept a 1:1 link:** when a Caller sends you a link in your 1:1 chat, click it (`web_url` or `direct_url`; or paste it into a browser address bar, or run `device-slot lend accept` in a terminal). Links pointing at any broker not configured via `lend setup` fail closed with zero DNS or network dial. Dismiss any link you did not expect.
3. **Verify and Grant:** the local lend page (`127.0.0.1`, single-use `#boot=` fragment, no cookies) displays `[UNVERIFIED REMOTE CALLER]`, the Caller's `caller_fingerprint` (compare it with chat), requested rights (`debug` or `info`), absolute local deadline, unverified advisory command, attached physical Android phones (`device` / `unauthorized` / `offline`, with live hot-plug refresh and Check Again), and the bounded keep-awake checkbox (`/usr/bin/caffeinate -i -t <sec> -w <pid>`, never re-armed). Cancel is default; closing or reloading the tab never approves, denies, or revokes. Click **Grant full ADB debugging on `<model>`** (or **Grant read-only device info on `<model>`**) to start lending.
4. **Countdown, reopen, and Stop:** after Grant, the page shows the live countdown, the "Caller released" state when the Caller finishes, and a **Stop** button. If you close the tab while a lend is active, double-click `device-slot Approver.app` in Finder (or run `device-slot lend status --open`) to mint and open a fresh page URL over the live lend's `0600` control socket; you can also stop from a terminal with `device-slot lend stop`.

### Opt-in remote share issuer (`device-slot share`)

On executor hosts without interactive `lend setup`, set `"share_enabled": true` in `<stateDir>/lend/config.json` to enable single-lease, outbound-only `device-slot share` (otherwise it fails closed with `share_disabled`). Pass per-job JSON grant parameters (`serial`, `transport_id`, `rights` in `view`/`interact`/`debug`, `ttl_sec`, `caller_pub_key`, `caller_data_pub_key`, `broker`) on stdin, forward the emitted signed grant JSON privately to `device-slot borrow --grant-stdin`, and close `share` stdin (EOF) to revoke. When `lend setup` state exists on a host, `share` permits `emulator-*` serials only.

## Version and upgrade

`device-slot version` never touches the network. `device-slot version --check` and `device-slot upgrade --check` look up the latest `loaful/device-slot` GitHub Release and say whether this binary is Homebrew-managed or standalone; neither changes anything, and `upgrade --dry-run` prints the full plan. `device-slot upgrade` runs `brew upgrade loaful/tap/device-slot` for a Homebrew install (exit 1 `package_manager_unavailable` with that command as `next_action` when `brew` is missing or fails) and otherwise replaces the standalone binary only after `SHA256SUMS`, archive, and smoke-version checks (`release_verification_failed` means nothing was replaced). Network failures are `release_unreachable` (exit 1, retryable); a concurrent upgrade of the same install is `resource_locked` (exit 5, retryable).

## Commands

Run `device-slot` with no command for root help: text at a terminal (or with `--pretty`), the full `schema` JSON off a terminal (or with `--json`), exit 0 either way. `device-slot <group> --help` lists a group's commands.

<!-- BEGIN GENERATED: commands -->
- `device-slot ls [--platform <platform>] [--device-set <path>] [--fields <fields>] [--limit <n>]` — list Android and iOS device slots, live states, active leases, and persisted fences (read-only)
  - `--platform`: filter slots by platform: android or ios
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--fields`: comma-separated item fields to include in JSON output
  - `--limit`: maximum number of slot items to return
- `device-slot lease [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--profile <profile>] [--owner <id>] [--bind-pid <n>] [--ttl <duration>] [--wait <duration>] [--export-env] [--takeover] [--replace-lease <id>] [--replace-fence <n>] [--dry-run]` — acquire an idle Android or iOS slot, idempotently re-enter your lease, or take over a named generation (mutating, --dry-run)
  - `--platform`: select a slot platform: android or ios
  - `--phone`: select a phone role slot
  - `--fold`: select a foldable/resizable role slot (Android)
  - `--tablet`: select a tablet role slot (e.g. iPad simulator)
  - `--emulator`: select an Android emulator slot
  - `--simulator`: select an iOS simulator slot
  - `--physical`: select a physical device slot (Android USB or iOS devicectl)
  - `--serial`: select an explicit slot serial, simulator UDID, or devicectl identifier
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--profile`: lease capability profile: full or h5
  - `--owner`: explicit lease owner/principal identifier
  - `--bind-pid`: bind lease liveness to an active local PID
  - `--ttl`: lease time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--export-env`: print shell export lines for eval (fail-fast stderr on error)
  - `--takeover`: explicitly replace an incumbent lease owned by the same principal
  - `--replace-lease`: incumbent lease_id expected by --takeover
  - `--replace-fence`: incumbent fence generation expected by --takeover
  - `--dry-run`: resolve and preview without creating lock or lease files
- `device-slot renew [serial] [--owner <id>] [--lease <id>] [--fence <n>] [--ttl <duration>] [--dry-run]` — extend TTL on an active lease without advancing its fence generation (mutating, --dry-run)
  - `<serial>` (id): optional slot id/serial; defaults to the caller's active lease
  - `--owner`: explicit lease owner identifier
  - `--lease`: require active lease_id to match before renewing
  - `--fence`: require active fence generation to match before renewing
  - `--ttl`: new lease time-to-live (1s..4h)
  - `--dry-run`: preview renewal without mutating state
- `device-slot release [serial] [--owner <id>] [--device-set <path>] [--lease <id>] [--fence <n>] [--force] [--confirm <id>] [--dry-run]` — release an active lease while keeping the persisted per-slot fence intact (mutating, --dry-run, needs --confirm)
  - `<serial>` (id): optional slot id/serial; required with --force
  - `--owner`: explicit lease owner identifier
  - `--device-set`: CoreSimulator device set directory for verifying an unleased simulator serial
  - `--lease`: scope release to this lease_id (stale generations are ignored)
  - `--fence`: scope release to this fence generation (stale generations are ignored)
  - `--force`: release another owner's lease (requires --confirm <serial>; refused when unattended)
  - `--confirm`: must repeat <serial> to authorize --force (-y/--yes never counts)
  - `--dry-run`: preview release without mutating state
- `device-slot doctor [--device-set <path>]` — inspect local adb and xcrun discovery, config validity, active leases, fences, and stale socket directories (read-only)
  - `--device-set`: CoreSimulator device set directory to inspect
- `device-slot unpark <slot> [--dry-run]` — verify zero lingering adb reverse mappings on a parked Android slot and clear cleanup_pending (mutating, --dry-run)
  - `<slot>` (id): parked Android slot serial to verify and unpark
  - `--dry-run`: verify reverse cleanup and preview unpark without mutating state
- `device-slot exec [--platform <platform>] [--phone] [--fold] [--tablet] [--emulator] [--simulator] [--physical] [--serial <id>] [--slot <id>] [--device-set <path>] [--profile <profile>] [--scoped] [--enrolled-pkg <packages>] [--chrome-devtools] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--dry-run] -- <cmd...>` — acquire a dedicated one-shot lease, run a command with lease env injected into that child only, and release on exit (mutating, --dry-run)
  - `--platform`: select a slot platform: android or ios
  - `--phone`: select a phone role slot
  - `--fold`: select a foldable/resizable role slot (Android)
  - `--tablet`: select a tablet role slot (e.g. iPad simulator)
  - `--emulator`: select an Android emulator slot
  - `--simulator`: select an iOS simulator slot
  - `--physical`: select a physical device slot (Android USB or iOS devicectl)
  - `--serial`: select an explicit slot serial, simulator UDID, or devicectl identifier
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--device-set`: CoreSimulator device set directory passed to xcrun simctl --set <dir>
  - `--profile`: lease capability profile: full or h5 (h5 requires --scoped)
  - `--scoped`: run Android child against a per-lease scoped ADB adapter socket (sets ADB_SERVER_SOCKET, enforces allowlist and lease deadline)
  - `--enrolled-pkg`: comma-separated Android package names authorized for --profile h5 WebView DevTools (requires --scoped)
  - `--chrome-devtools`: allow Chrome DevTools socket under --profile h5 (requires --scoped)
  - `--owner`: explicit lease owner/principal identifier
  - `--ttl`: lease deadline time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--dry-run`: resolve command and preview slot selection without acquiring a lease or running the command
- `device-slot devtools [--phone] [--fold] [--tablet] [--emulator] [--physical] [--serial <id>] [--slot <id>] [--app <id>] [--pid <n>] [--chrome] [--profile <profile>] [--enrolled-pkg <packages>] [--chrome-devtools] [--listen-port <n>] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--dry-run]` — expose Android WebView or Chrome DevTools (CDP) on a caller-side loopback endpoint under an exclusive lease; closes with the lease (mutating, --dry-run)
  - `--phone`: select an Android phone role slot
  - `--fold`: select an Android foldable/resizable role slot
  - `--tablet`: select an Android tablet role slot
  - `--emulator`: select an Android emulator slot
  - `--physical`: select a physical Android USB device slot
  - `--serial`: select an explicit Android slot serial
  - `--slot`: select an explicit slot id (alias for --serial)
  - `--app`: Android package name whose debuggable WebView DevTools socket to expose
  - `--pid`: explicit debuggable WebView PID whose DevTools socket to expose
  - `--chrome`: expose Chrome DevTools (localabstract:chrome_devtools_remote)
  - `--profile`: lease capability profile: full or h5
  - `--enrolled-pkg`: comma-separated enrolled Android package names authorized under --profile h5
  - `--chrome-devtools`: allow Chrome DevTools socket under --profile h5
  - `--listen-port`: caller-side 127.0.0.1 TCP port for CDP proxy (0 picks an ephemeral port)
  - `--owner`: explicit lease owner/principal identifier
  - `--ttl`: lease deadline time-to-live (1s..4h)
  - `--wait`: bounded wait for a free slot (0s..10m)
  - `--dry-run`: preview slot and DevTools policy resolution without acquiring a lease or opening a socket
- `device-slot screen serve [--phone] [--fold] [--emulator] [--physical] [--serial <id>] [--slot <id>] [--owner <id>] [--ttl <duration>] [--wait <duration>] [--rights <name>] [--max-size <n>] [--max-fps <n>] [--bit-rate <n>] [--dry-run]` — lease an Android slot, run pinned scrcpy-server v5.0.1, and serve screen.sock (mutating, --dry-run)
  - `--phone`: select Android phone role slot
  - `--fold`: select Android fold role slot
  - `--emulator`: select Android emulator slot
  - `--physical`: select physical Android slot
  - `--serial`: explicit Android slot serial
  - `--slot`: alias for --serial
  - `--owner`: lease owner identifier
  - `--ttl`: lease TTL (1s..4h)
  - `--wait`: bounded wait for a free slot
  - `--rights`: rights: view, interact, or debug
  - `--max-size`: max video dimension (<= 1920)
  - `--max-fps`: max video FPS (<= 60)
  - `--bit-rate`: video bit rate bps (<= 8000000)
  - `--dry-run`: preview slot and encoder bounds without mutating
- `device-slot screen tap <x> <y> [--hold-ms <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject a touch tap at (x, y) over screen.sock (mutating, --dry-run)
  - `<x>` (id): X pixel coordinate
  - `<y>` (id): Y pixel coordinate
  - `--hold-ms`: down-to-up dwell ms
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen swipe <x1> <y1> <x2> <y2> [--ms <n>] [--steps <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject a touch swipe from (x1, y1) to (x2, y2) over screen.sock (mutating, --dry-run)
  - `<x1>` (id): start X
  - `<y1>` (id): start Y
  - `<x2>` (id): end X
  - `<y2>` (id): end Y
  - `--ms`: swipe duration ms
  - `--steps`: move steps
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen key <code> [--meta <n>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject an Android keycode down+up over screen.sock (mutating, --dry-run)
  - `<code>` (id): Android keycode integer or name (e.g. BACK, HOME, ENTER)
  - `--meta`: Android KeyEvent metastate
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen text <text> [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — inject UTF-8 text (1..300 bytes) over screen.sock (mutating, --dry-run)
  - `<text>` (single_line): UTF-8 text to inject
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen shot [--out <path>] [--format <name>] [--fresh] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — capture the cached current-epoch GOP (or --fresh epoch) as PNG or raw H.264 (mutating, --dry-run)
  - `-o`, `--out`: output file path (required)
  - `--format`: output format: png (via ffmpeg) or h264
  - `--fresh`: force a fresh encoder epoch via RESET_VIDEO first
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen watch [--out <path>] [--format <name>] [--frames <n>] [--duration <duration>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — stream device-slot-screen/1 framed records (or raw H.264) to stdout or a file (read-only, --dry-run)
  - `-o`, `--out`: output file path (omit for stdout)
  - `--format`: stream format: wire or h264
  - `--frames`: stop after N video frames (0 = unbounded)
  - `--duration`: optional max duration
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot screen ui [--no-open] [--owner <id>] [--socket <path>] [--serial <id>] [--slot <id>] [--lease <id>] [--dry-run]` — open an embedded loopback WebUI to watch and control a screen.sock in the browser (mutating, --dry-run)
  - `--no-open`: print the single-use launch URL instead of opening the default browser
  - `--owner`: lease owner identifier for the page's release button (default: the same owner resolution as release)
  - `--socket`: explicit screen.sock path (or DEVICE_SLOT_SCREEN_SOCKET)
  - `--serial`: resolve screen.sock from the active lease for this serial
  - `--slot`: alias for --serial
  - `--lease`: resolve screen.sock from lease id (or DEVICE_SLOT_LEASE)
  - `--dry-run`: validate arguments and target socket without I/O
- `device-slot broker serve [--listen <addr>] [--path-prefix <path>] [--broker-id <id>] [--dry-run]` — run the routing-only WebSocket relay broker on a single HTTP path prefix (zero lease authority) (read-only, --dry-run)
  - `--listen`: TCP listen address (e.g. 127.0.0.1:8080)
  - `--path-prefix`: URL path prefix served behind a reverse proxy (e.g. /slot)
  - `--broker-id`: optional broker instance identifier
  - `--dry-run`: preview listen address and path prefix without binding a socket
- `device-slot broker status [--broker <url>]` — inspect active data and lend channels on a broker (read-only)
  - `--broker`: broker base URL (or set DEVICE_SLOT_BROKER)
- `device-slot lend setup [--broker <single_line>] [--remove-broker <single_line>] [--adb-path <path>] [--clear-adb-path] [--max-ttl <duration>] [--transport <name>] [--stun <single_line>] [--no-stun] [--turn-uri <single_line>] [--turn-secret-stdin] [--clear-turn] [--keep-awake <name>] [--uninstall] [--dry-run]` — configure trusted click-to-lend brokers, adb path, keep-awake default, and macOS URL-handler applet (mutating, --dry-run)
  - `--broker`: add and trust an exact broker URL (https/wss; loopback http/ws for tests)
  - `--remove-broker`: remove a previously configured broker URL
  - `--adb-path`: record an explicit absolute path to the adb binary for lend discovery
  - `--clear-adb-path`: clear a previously recorded adb_path
  - `--max-ttl`: maximum duration this host will grant per lend (default 30m, hard cap 2h)
  - `--transport`: default owner transport policy persisted in lend/config.json: auto (default), direct, or relay
  - `--stun`: local STUN server URI (stun:host[:port]) persisted in lend/config.json and enabling STUN; never accepted from peer
  - `--no-stun`: disable STUN gathering on this host (persisted in lend/config.json; cannot be combined with --stun)
  - `--turn-uri`: owner-only TURN/UDP server URI (turn:host[:port]) persisted in lend/config.json (UDP only; requires --turn-secret-stdin unless a secret is already saved; never echoed or sent to peer)
  - `--turn-secret-stdin`: read owner-scoped TURN REST shared secret on stdin (never argv) for local short-lived HMAC-SHA1 credential derivation
  - `--clear-turn`: clear configured TURN URI and shared secret from lend/config.json
  - `--keep-awake`: default keep-awake checkbox state on the macOS lend page: on (default) or off
  - `--uninstall`: macOS: unregister and remove ~/Applications/device-slot Approver.app without modifying lend/config.json
  - `--dry-run`: validate and preview config, applet install/uninstall, and adb health without writing
- `device-slot lend accept [--gui]` — accept a click-to-lend invitation link on stdin and serve one ephemeral phone lend (mutating)
  - `--gui`: macOS only: open the ephemeral loopback lend page in the default browser instead of prompting on a TTY (used by the URL-handler applet)
- `device-slot lend status [--open] [--gui]` — list active click-to-lend leases from pool lease files and recent ended lends, or reopen live lend pages on macOS (read-only)
  - `--open`: macOS: ask each live lend over its LeaseControlSocket for a fresh lend page URL and open it
  - `--gui`: macOS (with --open): show a native dialog if nothing is currently lent (used by the Finder applet)
- `device-slot lend stop [slot] [--slot <id>] [--lease <id>] [--fence <n>] [--dry-run]` — stop a live click-to-lend worker via its generation-bound control socket (mutating, --dry-run)
  - `<slot>` (id): device serial of the live lend to stop (optional when only one lend is active)
  - `--slot`: device serial of the live lend to stop
  - `--lease`: require exact matching lease id
  - `--fence`: require exact matching generation fence
  - `--dry-run`: resolve and preview the live lend generation that would be stopped without revoking
- `device-slot borrow run [--broker <single_line>] [--open-origin <single_line>] [--rights <name>] [--ttl <duration>] [--offer-ttl <duration>] [--transport <name>] [--direct-timeout <duration>] [--stun <single_line>] [--no-stun] [--hold] [--grant-stdin] [--dry-run] -- <cmd...>` — emit a single-use click-to-lend link, wait for owner consent, and run one command or hold a scoped ADB session (mutating, --dry-run)
  - `--broker`: relay broker URL (https/wss; loopback http/ws for tests; or DEVICE_SLOT_BROKER)
  - `--open-origin`: origin for the clickable /open# web link (default: broker origin; or DEVICE_SLOT_OPEN_ORIGIN)
  - `--rights`: explicit lend rights to request: info, view, interact, or debug (default)
  - `--ttl`: requested lend duration (10s..2h, default 15m; never renewed)
  - `--offer-ttl`: how long the invitation waits for owner consent (10s..10m, default 10m)
  - `--transport`: data-plane path mode after owner Accept: auto (default, ICE/QUIC direct with relay fallback), direct (fail closed if direct unreachable), or relay (never constructs ICE)
  - `--direct-timeout`: budget for post-Accept ICE/QUIC direct setup before auto fallback or direct failure (1s..30s, default 5s)
  - `--stun`: local STUN server URI (stun:host[:port]) for bounded post-Accept srflx gathering; never sent to or accepted from peer
  - `--no-stun`: disable STUN gathering and use host candidates only (cannot be combined with --stun)
  - `--hold`: task mode: print lease endpoints (ADB_SERVER_SOCKET and/or DEVICE_SLOT_SCREEN_SOCKET, ANDROID_SERIAL, DEVICE_SLOT_LEASE) after Grant and hold until borrow release, Ctrl-C, deadline, or owner stop
  - `--grant-stdin`: connect to a `device-slot share` grant: emit caller public keys on stderr, read signed grant JSON on stdin, and run without owner prompt
  - `--dry-run`: validate flags, broker URL, open origin, and command without contacting the broker or creating files
- `device-slot borrow release [--lease <id>] [--dry-run]` — release an active `borrow --hold` task session by explicit lease id (mutating, --dry-run)
  - `--lease`: exact lease id of the active borrow --hold session (or DEVICE_SLOT_LEASE; never attaches to latest)
  - `--dry-run`: check whether the named borrow --hold control socket exists without releasing
- `device-slot share [--dry-run]` — issue one single-lease, outbound-only remote share grant from stdin JSON (opt-in) (mutating, --dry-run)
  - `--dry-run`: validate host config, lend-setup guard, stdin grant JSON, and device attachment without leasing or dialing
- `device-slot version [--check]` — print the build version; --check also looks up the latest release (read-only)
  - `--check`: also look up the latest published release and how this install upgrades (network)
- `device-slot upgrade [--check] [--dry-run]` — upgrade to the latest release: via brew for a Homebrew install, else a checksum-verified atomic replace (mutating, --dry-run)
  - `--check`: only report the latest release and the upgrade plan; change nothing
  - `--dry-run`: print the upgrade plan (brew command or download, checksum, and target path); change nothing
- `device-slot schema [target]` — describe every command, flag, input kind, and exit code as JSON (read-only)
  - `<target>` (name): a command id such as skill.install, a group name, or errors
- `device-slot skill show` — print the embedded SKILL.md (read-only)
- `device-slot skill install [--dir <path>] [--dry-run]` — write SKILL.md to <dir>/device-slot, skills-switch's catalog, or ~/.agents/skills/device-slot (mutating, --dry-run)
  - `--dir`: skills directory: write only <dir>/device-slot/SKILL.md
  - `--dry-run`: list the targets and whether each would change; write nothing
<!-- END GENERATED: commands -->

## Global flags

<!-- BEGIN GENERATED: global-flags -->
- `--json`: print one JSON envelope on stdout even at a terminal
- `--pretty`: print human text: data on stdout, diagnostics on stderr, even off a terminal
- `--no-input`: never prompt; fail with exit 2 instead
- `-h`, `--help`: show help for the command
- `-v`, `--version`: print build version
- `-y`, `--yes`: accepted and ignored; it never confirms a destructive action (use --confirm)
<!-- END GENERATED: global-flags -->

## Exit codes and errors

<!-- BEGIN GENERATED: exit-codes -->
| exit | class | meaning |
|---|---|---|
| 0 | ok | success, dry-run preview, or idempotent no-op (changed: false) |
| 1 | runtime | runtime or upstream (adb, broker) failure |
| 2 | usage | usage error, invalid input/config/duration, or missing --confirm |
| 3 | auth | authentication or approval failure |
| 4 | not_found | slot serial, lease, or target does not exist |
| 5 | conflict | pool locked, no free slot, slot offline, already leased, held by other, or superseded |
| 6 | guard | unattended guard or security policy refusal |
| 130 | interrupted | interrupted by SIGINT after cleanup |
| 143 | terminated | terminated by SIGTERM after cleanup |

| code | exit | retryable | meaning |
|---|---|---|---|
| `adb_unavailable` | 1 | true | adb binary is missing, not executable, timed out, or exited non-zero |
| `broker_rate_limited` | 1 | true | the relay broker is at capacity or rate-limiting connections; retry after bounded backoff |
| `broker_unreachable` | 1 | true | remote broker could not be reached |
| `dependency_missing` | 1 | false | a required local helper binary (such as ffmpeg) is missing from PATH; check hint for fallback |
| `internal` | 1 | false | unexpected failure inside device-slot; details or a crash dump say where |
| `package_manager_unavailable` | 1 | false | the package manager that owns this install (brew) is missing or exited non-zero; next_action is the command to run yourself |
| `release_unreachable` | 1 | true | the release feed or a release asset could not be fetched, or returned an unusable response |
| `release_verification_failed` | 1 | false | a downloaded release failed its SHA256SUMS, archive, or smoke check; nothing was replaced |
| `upgrade_failed` | 1 | false | replacing the standalone binary failed; the previous binary was kept or restored unless the message says otherwise |
| `ambiguous_slot` | 2 | false | selector matches multiple candidate slots where one explicit slot is required |
| `confirmation_required` | 2 | false | a destructive verb ran without a matching --confirm <target>; -y/--yes never counts |
| `deadline_too_short` | 2 | false | requested lease deadline is too short for the operation |
| `device_verb_unsafe` | 2 | false | requested device verb is outside the allowed typed verb set |
| `invalid_input` | 2 | false | a value failed its input kind or config validation; details say which field and why |
| `usage_error` | 2 | false | unknown command or flag, missing argument, or conflicting flags; next_action names the help page |
| `approval_binding_failed` | 3 | false | approval key or grant-tuple binding check failed |
| `device_code_expired` | 3 | true | device-code approval window expired before approval completed |
| `lease_not_approved` | 3 | false | host owner denied or did not approve the lease request |
| `ticket_invalid` | 3 | false | lease ticket is malformed, expired, or fails cryptographic verification |
| `not_found` | 4 | false | the named slot serial, lease, schema topic, or directory does not exist |
| `slot_not_enrolled` | 4 | false | the named slot is not enrolled for remote or shared-UID access |
| `already_leased` | 5 | false | this owner already holds a different or offline slot; release it first |
| `capability_unsupported` | 5 | false | the requested capability or platform mode is not supported |
| `cleanup_pending` | 5 | false | reverse-mapping cleanup could not be confirmed; slot is parked until verified clean |
| `fence_mismatch` | 5 | false | the presented lease id or fence does not match the active generation |
| `held_by_other` | 5 | false | the slot is leased by another owner or principal; nothing was changed |
| `lease_expired` | 5 | false | the lease expired before the operation completed |
| `lend_route_occupied` | 5 | true | another connection is already handling this lend invitation route; cancel the other approval window and retry while unexpired |
| `no_free_slot` | 5 | true | all online matching slots are currently leased; retry or pass --wait |
| `preempted` | 5 | false | the lease was preempted by the host owner |
| `resource_locked` | 5 | true | another device-slot process holds the pool lock; retry after details.retry_after_ms |
| `reverse_unsupported` | 5 | false | reverse port forwarding is not supported on this platform or trust mode |
| `screen_budget_exhausted` | 5 | false | the screen session reached its channel byte or message budget ceiling and ended; the lease remains active |
| `slot_offline` | 5 | false | no matching slot is online; hint lists how to bring one online |
| `superseded` | 5 | false | a concurrent or prior transition already replaced the expected lease generation |
| `capability_not_trusted` | 6 | false | requested capability is disallowed under the executor's trust mode |
| `executor_isolation_unverified` | 6 | false | executor tenant isolation is unverified and the profile is not enrolled |
| `guard_refused` | 6 | false | an unattended-run marker refused --force release |
| `lend_own_invitation` | 6 | false | the lend invitation belongs to a running borrow in this state root; send the link to the phone owner instead |
| `service_not_allowed` | 6 | false | the ADB service string is refused under the active lease profile |
| `share_disabled` | 6 | false | host config has not opted in to device-slot share |
<!-- END GENERATED: exit-codes -->
