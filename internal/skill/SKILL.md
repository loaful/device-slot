---
name: device-slot
description: Debug and control a remote physical Android phone in one command (`borrow --ui` opens the interactive screen preview and mints a single-use Provider lend link), configure a Provider host to lend phones (`lend setup` / `lend offer`), or lease local Android and iOS device, emulator, and simulator slots (`lease` / `exec` / `devtools` / `screen`).
---

# device-slot

Coordinates exclusive local Android and iOS device slots via `flock` and monotonic per-slot fences, and connects a **Remote Caller** (developer or coding agent) to a **Provider's** physical Android phone over end-to-end encrypted P2P QUIC or WebSocket relay (`borrow --ui` + `lend setup`, zero host daemon).

## Which role are you?

- **Remote Caller** (you need to view, click, or `adb`-debug a remote physical Android phone owned by a human Provider): follow the **Caller SOP** below (`borrow --ui` opens the preview page and mints the Provider link in **one command**). Never run `lease`, `lend setup` (including `--dry-run`), or `lend accept`, and never scan local host config files to guess a broker URL.
- **Provider helper** (you run on the phone owner's Mac that lends USB Android phones, or a headless executor that pre-authorizes with `lend offer`): read [`references/provider.md`](references/provider.md) (or `device-slot skill show provider`). Only the owner grants, approves, denies, or confirms on the device host; an agent never clicks Grant, approves, denies, or confirms on the owner's behalf.
- **Local agent** (the Android device/emulator or iOS simulator/device is attached to this machine): read [`references/local-slots.md`](references/local-slots.md) (or `device-slot skill show local-slots`) for `ls`, `lease`, `exec`, `devtools`, `screen`, `release`, and `unpark`.

### When to open the WebUI proactively

Open the live browser preview immediately — without waiting for the user to ask for a separate viewer command — whenever a human needs to **see the screen**, **tap / swipe / type** (account login, 2FA, CAPTCHA, system permission dialogs, visual QA, repro walkthroughs), or **monitor progress visually**:

- **Remote physical phone or iOS simulator/device (Caller on a local machine):** run `device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ui` immediately. It opens the local browser preview in waiting state (with a one-click **Copy lend link** button) and switches to Live automatically once the owner clicks **Grant** (use `--rights view --ui` for watch-only).
- **Local attached Android phone or emulator:** run `device-slot screen ui --phone` (or `--serial <serial>` / `--emulator` / `--physical`) in **one command**. It leases the slot, starts pinned `scrcpy-server`, opens the browser UI, and releases the lease cleanly when the human clicks **Release lease** or presses Ctrl-C — never make the user open two terminals (`screen serve` + `screen ui`) just to view or control a local phone.
- **Keep headless (`borrow --hold` / `exec`)** only for pure CLI/ADB/CI automation where no human needs to see or touch the screen, or on remote/SSH/cloud executors without a local browser.

## Caller SOP: remote physical Android phone (1 command)

The default Caller flow matches the 3-step human mental model in **one background command**: **(1)** open your local interactive phone preview UI (`Waiting for provider…`), **(2)** send the single-use `web_url` link to the Provider, **(3)** once the Provider opens that link and clicks **Grant**, your preview UI goes **Live** automatically and stdout prints scoped `ADB_SERVER_SOCKET` + `ANDROID_SERIAL` + `DEVICE_SLOT_LEASE` with zero extra daemons.

1. **Get the broker URL.** Prefer a broker URL given in the user's current turn, else `$DEVICE_SLOT_BROKER`. If neither is present, ask the user once immediately. Bind the chosen URL to `DEVICE_SLOT_BROKER` in the same shell invocation (or pass `--broker`).
2. **Start one background session directly.** Skip `device-slot version`, `adb version`, and network checks on the happy path (run them only after an error). Put `--json` before `borrow` so the `lend_link` event stays one JSON line on stderr, and keep stdout/stderr unfiltered (piping stderr through `jq`/`grep` drops `borrow_connected`, `borrow_ended`, and error envelopes):
   - **Local interactive preview + ADB hold (1 command, local browser opens immediately in waiting state):**

     <!-- playbook-ui-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ui
     ```

     On a remote/SSH/cloud executor without a local browser, prefer headless `--hold` for ADB-only work, or add `--no-open` to `--ui` if you need the loopback preview (`lend_link.screen_ui_url`). Request minimum-privilege `--rights`: `--rights debug` (default: preview + touch/key input + ADB), `--rights interact` (preview + input, no ADB), `--rights view` (watch-only preview), or `--rights info` (read-only props, no screen UI):
     - Watch-only screen preview (`view`):

       <!-- playbook-view-example -->
       ```sh
       device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --rights view --ui
       ```
     - Headless ADB hold (default on remote/SSH executors, no preview UI):
       ```sh
       device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --hold
       ```
   - **One-shot command (no UI, runs automatically after Grant and releases on exit):**

     <!-- playbook-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl <ttl> \
       -- sh -c 'adb shell getprop ro.product.model && adb logcat -d -t 200'
     ```

     Read-only device info (`info` command, no screen stream):

     <!-- playbook-info-example -->
     ```sh
     device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --rights info --ttl <ttl> \
       -- adb shell getprop ro.product.model
     ```
3. **Send `lend_link` 1:1 to the Provider as a mid-turn update, then stay in this turn.** Read stderr until `"event":"lend_link"`. While your background `borrow` process waits for Grant, **send the link 1:1** to the phone owner (never in a shared channel) with ONLY three items:
   - Clickable `web_url` Markdown link: `[Lend an Android phone](<web_url>)`
   - `caller_fingerprint` (for the owner to match on their approval page before clicking Grant)
   - `offer_expires_at`

   Send `direct_url` (`device-slot://lend?v=2&...`) or `device-slot lend accept` (pasting the link on stdin) only if the owner says the web link did not open.

   **Sending the link is a mid-turn progress update, not completion.** Because `--hold` / `--ui` stays alive after Grant instead of exiting, background output cannot wake an idle turn; keep the turn open and continue straight into Step 4.

   **Two links, two people.** Never mix the Provider's lend link with the Caller's loopback preview link:

   | Link | Recipient | Rule |
   |---|---|---|
   | `lend_link.web_url` (`https://.../open#...`) | Phone owner (Provider), 1:1 private chat | Send only to the phone owner. The Caller must NOT click the owner launch button to start the native approver: only a native host connection occupies the single-use rendezvous route (viewing, previewing, or curling the passive page does not). |
   | `lend_link.direct_url` (`device-slot://lend?...`) | Phone owner (Provider) | Send only if the phone owner says the web page did not launch the native app. |
   | `screen ui` (`http://127.0.0.1:<port>/#boot=...`) | Caller ONLY, own browser on the same machine | Single-use loopback URL; never share or log it. On a remote executor, `127.0.0.1` is the executor host. |
4. **Keep waiting on the same process in the same turn until connected or exited.** Immediately after sending the link, keep reading that same background process's stdout and stderr until stdout emits the readiness JSON envelope (and stderr emits `borrow_connected`) or the process exits with an error, then report the connected device (or continue the user's task). The owner does not need to reply after clicking Grant:
   - With `--ui`, the open preview tab switches from `Waiting for provider…` to `Live` automatically.
   - Under `debug` or `info` on Android, stdout prints one JSON envelope with `data.adb_server_socket`, `data.android_serial`, `data.device_slot_lease`, and `data.expires_at` (`debug` also prints `data.device_slot_screen_socket`). Run `adb` commands directly with `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` under the same `DEVICE_SLOT_STATE_DIR` and `HOME`.
   - Under `--platform ios` (`debug` or `info`), stdout prints `data.device_slot_platform`, `data.device_slot_device_kind`, `data.device_slot_ios_socket`, and `data.device_slot_lease` (never raw UDIDs); operate on the borrowed iOS simulator or device via `device-slot ios info|apps|install|uninstall|launch|terminate|logs|screenshot|pull|push` with `DEVICE_SLOT_IOS_SOCKET`.
   - Under `view` or `interact`, readiness uses `data.device_slot_screen_socket` (with `data.android_serial`, `data.device_slot_lease`, `data.expires_at`) and does NOT require `data.adb_server_socket`.
   - Only if you started `--hold` *without* `--ui` and later want the browser preview, attach `screen ui` to the running socket (omit `--no-open` locally to open your default browser):

     <!-- playbook-screen-ui-example -->
     ```sh
     device-slot --json screen ui --socket "$DEVICE_SLOT_SCREEN_SOCKET" --lease "$DEVICE_SLOT_LEASE" --no-open
     ```
5. **Release cleanly (recover only after explicit exit).** Click **Release lease** in the preview UI, or bind `DEVICE_SLOT_LEASE` to `data.device_slot_lease` in the release shell and run `device-slot borrow release --lease "$DEVICE_SLOT_LEASE"`. Lends are never renewed (default 15m; owner max 30m, hard cap 2h). Never start a second `borrow` while the first is still running (Owner Cancel or closing the lend tab keeps the same link waiting); on `device_code_expired`, wait for the user to ask to reopen before starting one fresh `borrow`.

### Guardrails

- **Two links, two people.** `lend_link.web_url` and fallback `lend_link.direct_url` go ONLY to the phone owner in 1:1 chat; `screen ui` (`http://127.0.0.1:<port>/#boot=...`) is for the Caller ONLY on the same machine (on a remote executor, `127.0.0.1` is the executor host).
- **Bounded logs.** Never run unbounded `adb logcat` or `adb shell logcat` over a remote session; take snapshots (`adb logcat -d -t 200`, or `adb logcat -c` before repro and `adb logcat -d -t 500` after) or bound follow time (`timeout 15s adb logcat --pid="$PID"`).
- **Path switches end ADB streams; retry them.** A held lease survives a path switch or reconnect, but every ADB stream in flight at the crossing ends with EOF (no replay): a running `adb install` fails and a streaming `adb logcat` stops. Re-run the command; while nothing is serving, a new `adb` open fails at once with a retryable error instead of waiting. The lease, `ADB_SERVER_SOCKET`, `DEVICE_SLOT_SCREEN_SOCKET`, and the preview tab stay valid.
- **Scoped ADB socket.** Always pass `ADB_SERVER_SOCKET` and `ANDROID_SERIAL` from the active holder. Never run `adb kill-server`, `adb connect`, `adb root`, or `adb -H`/`-P` (`adb forward`, `adb reverse`, and DevTools are refused on remote lends).
- **Secrets and consent.** Keep links out of group channels, never write tickets or seeds to disk, never pass `--yes` as consent, and never approve on the owner's behalf.

## Disclosed references (`references/`)

Load only the file matching your branch (installed alongside `SKILL.md` by `device-slot skill install`, or readable directly via `device-slot skill show <topic>`):

- [`references/provider.md`](references/provider.md) (`device-slot skill show provider`) — **Provider setup & device lending**: one-time `lend setup --broker`, macOS `Approver.app`, P2P/TURN & Clash TUN `fake-ip-filter` / `DIRECT` tuning, `lend accept`, `lend status --open`, `lend stop`, and headless `lend offer`.
- [`references/local-slots.md`](references/local-slots.md) (`device-slot skill show local-slots`) — **Local Android & iOS slot leasing**: `ls`, `lease` / `renew` / `release` / `--takeover`, `exec --scoped`, `devtools` (`--profile h5`), local `screen serve/tap/swipe/key/text/shot/watch/ui`, iOS `SIMULATOR_UDID` / `IOS_DEVICE_ID` exports, `doctor`, and `unpark`.
- [`references/troubleshooting.md`](references/troubleshooting.md) (`device-slot skill show troubleshooting`) — **Error recovery & upgrades**: post-error preflights, `INSTALL_FAILED_USER_RESTRICTED`, `borrow_ended` `close_report` causes, closed `error.code` actions, and `version --check` / `upgrade`.
- [`references/commands.md`](references/commands.md) (`device-slot skill show commands`) — **Generated CLI contract**: full command & flag signatures, global flags, and exit/error code tables (`device-slot schema` offline equivalent).
