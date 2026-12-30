# Install, Troubleshooting, Error Codes, and Upgrades

Consult this reference when `device-slot` is not installed yet, **after a command fails**, or when checking/upgrading the binary.

## Install

- **One-line binary install (macOS, Linux, WSL2, and cloud executors — skips global skill install):**
  ```sh
  curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --no-input --no-skill
  ```
  Downloads the latest release tarball, verifies `SHA256SUMS`, and installs the `device-slot` binary into `~/.local/bin` without writing to global `~/.agents/skills` or `~/.claude/skills`. Pass `--broker <url>` when the broker URL is known, or `--skill-dir <path>` only when explicitly installing a project-local skill copy.
- **Homebrew (macOS and Linux, binary only):**
  ```sh
  brew install loaful/tap/device-slot
  ```
  Never run bare `device-slot skill install` on a shared host (it writes to global skills directories); pass `--dir <path>` only when updating a project-local skill copy.
- Verify with `device-slot version`. If no broker URL was passed during install, ask the user once for it and save it with `device-slot --json lend setup --broker <broker-url>`.

## Post-error diagnostics

1. **Preflight and connectivity diagnostics (run only after an error).** Only when `borrow` or an in-lease `adb` command fails, check `device-slot version`, `adb version`, and reachability of the broker URL from the executor before retrying.
2. **On-device prompts (`INSTALL_FAILED_USER_RESTRICTED`).** `adb install` failing with `INSTALL_FAILED_USER_RESTRICTED` is the phone refusing the install, not the lend grant: usually an unanswered USB-install prompt on the phone screen or a developer-options restriction ("Install via USB" off). Ask the phone owner to check the phone screen rather than retrying in a loop. If a `borrow -- <cmd>` child already exited (or `borrow release` ran), that lend has ended and a retry requires a fresh `borrow` grant.
3. **Active-lend termination (`borrow_ended`).** Once a lend is active, `borrow --ui` / `borrow --hold` reports termination on stderr as one JSON line `{"event":"borrow_ended","cause":"...","close_report":{...}}` (`owner_revoked`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`, `interrupted`, or `caller_released`) and exits `0`. `borrow -- <cmd>` emits `borrow_ended` on stderr only on abnormal termination (`owner_revoked`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`) or unconfirmed release (`release_confirmed: false`) and otherwise exits with the child's exit status.
4. **Path changes during a lend (`borrow_path`).** While a lend is active, `borrow` reports each change of path made by choice on stderr as one JSON line `{"event":"borrow_path","action":"switched","switch":"upgrade"|"severe","path":"..."}`: `severe` when the old path lost too many packets, `upgrade` when a better one took over (an outage is counted in `link.reconnects` instead). Commands, transfers and the screen go on across a change; do not retry anything because of one. `borrow_ended` carries the lease's totals under `governor`.
5. **Slow remote UI (`path: "relay"` / `fallback_reason: "ice_timeout"`).** Inspect `borrow_connected` on stderr (or `device-slot lend status` on the Provider). If `path` fell back to `relay` with `ice_timeout` and either side runs Clash / Surge TUN (`198.18.0.0/15`), add `+.cloudflare.com` and the broker domain to `fake-ip-filter` and `DIRECT` rules (or configure an owner TURN/UDP server via `lend setup --turn-uri`; see [`provider.md`](provider.md)). If the lease has to stay on `relay` or `turn_udp` and swiping should be smoother than the default 20 fps, borrow again with `--relay-max-fps 60 --relay-bit-rate 2000000` (costs the broker about 1.7 times the messages).
6. **`fallback_reason: "udp_blocked"` on a same-LAN lend.** The OS on that side refused LAN sends. On macOS this is a detached worker (`lend offer`, `borrow --detach`, `borrow claim --detach`) whose SSH session has closed: macOS allows local-network traffic only while that session is open. Start the worker again from an SSH session that stays open until the lend ends, or accept `relay`. The launch envelope carries a `warnings` entry in this situation.
7. **The remote screen ended or restarted on its own.** On the Provider, `~/.device-slot/audit.jsonl` has a `screen_capture_ended` entry with the read error and the last scrcpy-server output, and `cleanup_pending/<serial>.json` keeps the original cleanup failure in `detail`.

## Closed error-code actions

**Errors.** Pre-grant and CLI failures return a JSON error envelope; branch on `error.code`:
- `lease_not_approved` (exit 3): the owner explicitly denied the request (or local caller interrupt cancelled `borrow` before Grant). Stop and ask.
- `device_code_expired` (exit 3): the invitation expired before Grant (including after the owner closed the page). Wait for the user to ask to reopen, then start one fresh `borrow` and say it replaces the old link. From `borrow claim`, the claim link expired: ask the Provider for a fresh `lend offer` link instead.
- `approval_binding_failed` / `ticket_invalid` (exit 3): cryptographic verification failed; stop and verify the broker URL and fingerprint with the owner.
- `lease_pending` (exit 5, retryable): a `borrow --detach` request is not live yet (the owner has not answered, or the path is connecting). Call `borrow wait --request <id>` again; it never cancels the request.
- `capability_unsupported` (exit 5): no offered device matches the requested platform, kind, rights, or screen (an `info` offer has no screen for `--ui` or `--gui`).
- `service_not_allowed` (exit 6): forward, reverse, DevTools, or a disallowed ADB/screen input operation was attempted under the granted rights.
- `broker_unreachable` (exit 1): relay could not be reached; verify the broker URL or retry after the holder exits.
- `held_by_other` / `cleanup_pending` / `slot_offline` (exit 5): the slot is leased by another owner, parked pending `device-slot unpark <slot>`, or offline.
- `screen_budget_exhausted` (exit 5): the relay screen channel reached its per-lease frame/byte cap while the lease itself remains active.

## Version and upgrade

`device-slot version` never touches the network. `device-slot version --check` and `device-slot upgrade --check` query the latest `loaful/device-slot` GitHub Release redirect and report whether this binary is Homebrew-managed or standalone without modifying disk (`upgrade --dry-run` prints the full plan). `device-slot upgrade` delegates to `brew upgrade loaful/tap/device-slot` for Homebrew installs (`package_manager_unavailable` exit 1 if `brew` fails) and performs a `SHA256SUMS`-verified, smoke-checked atomic replacement with rollback for standalone installs (`release_verification_failed` leaves the existing binary untouched; `release_unreachable` exit 1 is retryable; concurrent upgrades return `resource_locked` exit 5).
