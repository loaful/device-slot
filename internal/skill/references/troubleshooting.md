# Install, Lifecycle Events, and Upgrades

Consult this reference when `device-slot` is not installed yet, **after a command fails**, or when checking/upgrading the binary.

## Install

- **One-line binary install (macOS, Linux, WSL2, and cloud executors — binary-only by default in non-interactive runs):**
  ```sh
  curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --no-input
  ```
  Downloads the latest release tarball, verifies `SHA256SUMS`, and installs the `device-slot` binary into `~/.local/bin` without writing to global `~/.agents/skills` or `~/.claude/skills`. Pass `--install-skill` or `--skill-dir <path>` only to opt in to installing a skill copy, or `--broker <url>` when the broker URL is known.
- **Homebrew (macOS and Linux, binary only):**
  ```sh
  brew install loaful/tap/device-slot
  ```
- Verify with `device-slot version`. If no broker URL was saved yet, save it once with `device-slot --json lend setup --broker <broker-url>`.

## Post-error diagnostics & lifecycle events

1. **Preflight (run only after an error).** Only when `borrow` or an in-lease `adb` command fails, check `device-slot version`, `adb version`, and broker reachability before retrying.
2. **Self-describing errors and fallback warnings.** Every CLI JSON error carries `error.code`, `error.retryable`, `error.hint`, and `error.next_action` (complete code table in [`commands.md`](commands.md) / `device-slot schema errors`). Remote fallback causes (`ice_timeout`, `udp_blocked`), on-device install prompts (`device_prompt_required`, `retryable=false`), and local screen/cleanup diagnostic paths (`audit.jsonl`, `cleanup_pending/<serial>.json`) are emitted directly in `error.hint`, `error.next_action`, or stderr events. When a remote screen ends or restarts unexpectedly (where the remote Caller sees only a closed end code), inspect `screen_capture_ended` in the Provider's `<stateDir>/audit.jsonl`.
3. **Active-lend termination (`borrow_ended`).** `borrow --ui` / `borrow --hold` emits one stderr JSON line `{"event":"borrow_ended","cause":"...","close_report":{...}}` (`owner_revoked`, `expired`, `liveness_lost`, `broker_closed`, `transport_error`, `interrupted`, or `caller_released`) and exits `0`. `borrow -- <cmd>` emits `borrow_ended` on stderr only on abnormal termination or unconfirmed release (`release_confirmed: false`) and otherwise exits with the child's exit status.
4. **Path changes during a lend (`borrow_path`).** `borrow` emits `{"event":"borrow_path","action":"switched","switch":"upgrade"|"severe","path":"..."}` on planned switches (`upgrade` or `severe`); commands, transfers, and the screen continue across switches without retrying (outages count under `link.reconnects` and totals appear under `borrow_ended.governor`).

## Version and upgrade

`device-slot version` never touches the network. `device-slot version --check` and `device-slot upgrade --check` query the latest `loaful/device-slot` GitHub Release redirect and report whether this binary is Homebrew-managed or standalone without modifying disk (`upgrade --dry-run` prints the full plan). `device-slot upgrade` delegates to `brew upgrade loaful/tap/device-slot` for Homebrew installs and performs a `SHA256SUMS`-verified, smoke-checked atomic replacement with rollback for standalone installs.
