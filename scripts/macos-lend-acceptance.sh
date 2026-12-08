#!/bin/bash
# macOS click-to-lend GUI acceptance (Goal 03, spec sections 6-9: U1, U3, U5).
#
# The device-host owner (Operator) runs this on a stock logged-in Mac with
# Gatekeeper on. It walks through each GUI and accessibility check, records
# what happened (scrubbing $HOME and $USER), and writes the report to
# docs/evidence/macos-lend-acceptance.md. Nothing here grants, denies, or stops
# a lend automatically: every decision is your own interaction in the browser
# or Finder.
#
# Usage: scripts/macos-lend-acceptance.sh [path/to/device-slot]
#   default binary: the device-slot on PATH (prefer a Homebrew install so
#   one-line install and stable opt-symlink binding are exercised).
set -euo pipefail

[ "$(uname -s)" = Darwin ] || { echo "run this on macOS" >&2; exit 2; }
[ -t 0 ] || { echo "run this at an interactive terminal" >&2; exit 2; }

DS=${1:-$(command -v device-slot || true)}
[ -n "$DS" ] && [ -x "$DS" ] || { echo "device-slot binary not found; pass its path" >&2; exit 2; }
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT="$ROOT/docs/evidence/macos-lend-acceptance.md"
REC=$(mktemp -t ds-lend-acceptance)
trap 'rm -f "$REC"' EXIT

# scrub keeps the home path and account name out of the recorded evidence.
scrub() { sed -e "s#$HOME#~#g" -e "s#/Users/${USER}#~#g" -e "s#[[:<:]]${USER}[[:>:]]#<user>#g"; }

say() { printf '\n\033[1m%s\033[0m\n' "$*"; }

# ask <id> <question>: records "- **<id>**: PASS|FAIL|SKIP - <note>".
ask() {
	local id=$1 q=$2 ans why
	while :; do
		read -r -p "$q [p]ass / [f]ail / [s]kip: " ans
		case $ans in p | f | s) break ;; esac
	done
	read -r -p "  note (what you saw; Enter for none): " why
	case $ans in p) ans=PASS ;; f) ans=FAIL ;; s) ans=SKIP ;; esac
	printf -- '- **%s**: %s%s\n' "$id" "$ans" "${why:+ - $why}" | scrub >> "$REC"
}

run_cmd() { # run_cmd <title> <cmd...>
	local title=$1
	shift
	say "\$ $*"
	local out
	out=$("$@" 2>&1 || true)
	printf '%s\n' "$out"
	{
		printf '\n%s\n\n```console\n$ %s\n' "$title" "$*" | scrub
		printf '%s\n' "$out" | scrub
		printf '```\n'
	} >> "$REC"
}

say "device-slot macOS click-to-lend GUI acceptance"
echo "Binary: $DS"
"$DS" version || true
echo
echo "Before you start, have ready:"
echo "  1. a stock macOS session with Gatekeeper enabled (spctl --status),"
echo "  2. one physical Android phone and a USB cable (ideally able to toggle USB debugging for the unauthorized check),"
echo "  3. your team's relay broker URL, and"
echo '  4. a remote Caller (or second terminal) that can run `device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" ...` and send links in your real 1:1 chat.'
read -r -p "Ready? [y/N] " go
[ "$go" = y ] || exit 1

read -r -p "Team relay broker URL (e.g. https://relay.example.com/slot): " BROKER
[ -n "$BROKER" ] || { echo "broker URL is required" >&2; exit 2; }

{
	echo "# macOS click-to-lend GUI acceptance"
	echo
	echo "Recorded by \`scripts/macos-lend-acceptance.sh\` on $(date -u +%Y-%m-%dT%H:%MZ)."
	echo
	echo "- macOS: $(sw_vers -productVersion) ($(uname -m))"
	echo "- Gatekeeper: $(/usr/sbin/spctl --status 2>&1 || true)"
	echo "- device-slot: $("$DS" version 2>/dev/null | head -1)"
	echo "- binary: $DS" | scrub
	echo
	echo "## Results"
	echo
} >> "$REC"

say "1. One-line install and lend setup (Gatekeeper on)"
echo "If testing a fresh Homebrew install, set DEVICE_SLOT_BROKER to your team's broker URL and run:"
echo '  export DEVICE_SLOT_BROKER="https://relay.example.com/slot" # replace with your team broker URL'
echo '  brew install loaful/tap/device-slot && device-slot lend setup --broker "$DEVICE_SLOT_BROKER"'
ask "One-line install" "Did the one-line install + lend setup succeed on a stock Mac with Gatekeeper enabled (no unexpected Gatekeeper block)?"
run_cmd "lend setup --dry-run" "$DS" --json lend setup --broker "$BROKER" --dry-run
run_cmd "lend setup" "$DS" --json lend setup --broker "$BROKER"
run_cmd "lend setup --dry-run (post-setup idempotency)" "$DS" --json lend setup --broker "$BROKER" --dry-run
ask "lend setup & applet" "Did lend setup install/verify ~/Applications/device-slot Approver.app, report GUI adb health, and record keep_awake=true?"

say "2. Chat click on the web link (web_url) and direct link (direct_url)"
echo "On the Caller, set DEVICE_SLOT_BROKER to the team broker URL and start a borrow:"
echo "  export DEVICE_SLOT_BROKER=\"$BROKER\""
echo '  device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 5m -- sh -c '\''adb shell getprop ro.product.model && adb logcat -d -t 200'\'''
echo "Send its web_url and caller_fingerprint in your real 1:1 chat, then click the web link."
ask "Chat click (web link)" "Did clicking web_url in chat open the /open#v=2 bridge page, launch device-slot Approver.app, and open the local 127.0.0.1 lend page (without leaving #boot= in the URL bar)?"
echo "Click Cancel on the lend page (the invitation remains unconsumed)."
echo "Now test the direct link (direct_url, device-slot://lend?v=2&...) by clicking it in chat or pasting it into your browser address bar."
ask "Chat click (direct link)" "Did direct_url launch device-slot Approver.app (passing the URL on stdin, not argv) and open the local lend page?"

say "3. Fingerprint match and consent prompt"
echo "On the lend page, verify every field:"
echo "  - [UNVERIFIED REMOTE CALLER] badge"
echo "  - caller_fingerprint matches the Caller's 1:1 chat message"
echo "  - advisory command is clearly labeled advisory / unverified"
echo "  - explicit rights (debug or info), absolute local deadline, consent text"
echo "  - positive button reads 'Grant full ADB debugging on <model>' and Cancel is the default"
ask "Fingerprint match & consent" "Did caller_fingerprint match chat and were all required consent fields and warnings clear?"

say "4. Hot-plug refresh and unauthorized phone guidance"
echo "With the lend page open:"
echo "  a) Unplug the phone (or revoke USB debugging authorizations on the phone so adb shows 'unauthorized')."
echo "  b) Watch the live refresh or click Check Again."
echo "  c) Tap 'Allow USB debugging' on the phone and click Check Again (or wait ~2.5s)."
ask "Unauthorized phone guidance" "Did an unauthorized phone display clear guidance to accept the USB debugging prompt and remain un-grantable until authorized?"
ask "Hot-plug refresh" "Did unplugging/replugging or authorizing update the picker live without stale auto-selection, and enable Grant once ready?"

say "5. Keyboard navigation and VoiceOver focus (spec §7 / U3)"
echo "With the lend page open:"
echo "  - Verify initial focus lands on Cancel (pressing Return/Escape does not Grant)."
echo "  - Tab through phone radios, Check Again, keep-awake checkbox, Deny, Cancel, and Grant."
echo "  - Turn on VoiceOver (Cmd+F5) and verify heading, [UNVERIFIED REMOTE CALLER], fingerprint, phone status, consent text, and buttons read cleanly."
ask "Keyboard & VoiceOver focus" "Did keyboard focus order, Cancel default, and VoiceOver reading work cleanly on the loopback lend page? (Note any issue that would motivate the native picker fallback.)"

say "6. Grant, countdown, tab close, and Finder reopen"
echo "In Caller terminal 1 (with DEVICE_SLOT_BROKER=\"$BROKER\" exported), start a long-lived task-mode holder (leave it running in that terminal):"
echo '  device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 5m --hold'
echo "Click its link, verify fingerprint, leave Keep Mac awake checked, and click Grant."
echo "After Grant, Caller terminal 1 prints one JSON envelope on stdout with data.adb_server_socket,"
echo "data.android_serial, and data.device_slot_lease, and keeps running to serve the scoped socket."
ask "Grant & countdown" "Did Caller terminal 1 print data.adb_server_socket/data.android_serial/data.device_slot_lease and stay running, and did the lend page show the live ticking countdown?"
echo "Close the browser tab while the lend is still active."
echo "In Caller terminal 2 (same DEVICE_SLOT_STATE_DIR/HOME), export those three fields from terminal 1's JSON output:"
echo '  export ADB_SERVER_SOCKET="<data.adb_server_socket>" ANDROID_SERIAL="<data.android_serial>" DEVICE_SLOT_LEASE="<data.device_slot_lease>"'
echo '  adb shell getprop ro.product.model'
echo "Verify that command reads the borrowed phone over the scoped socket (closing the tab did not revoke)."
echo "Now double-click 'device-slot Approver.app' in ~/Applications from Finder."
ask "Tab close & Finder reopen" "Did closing the tab keep the lend active (Caller terminal 2 adb succeeded), and did double-clicking device-slot Approver.app in Finder reopen a fresh lend page showing the live countdown and Stop?"

say "7. Keep-awake (caffeinate) while active"
run_cmd "Active caffeinate check" sh -c 'pgrep -fl caffeinate || echo "(no caffeinate running)"'
ask "Keep-awake active" "Did pgrep show '/usr/bin/caffeinate -i -t <seconds> -w <worker pid>' bounded to the lend deadline, and did the lend page show keep-awake Active?"

say "8. Caller release"
echo "In Caller terminal 2 (with DEVICE_SLOT_LEASE exported from terminal 1's JSON output, same state dir), run:"
echo '  device-slot borrow release --lease "$DEVICE_SLOT_LEASE"'
echo "Confirm Caller terminal 1 prints {\"event\":\"borrow_ended\",\"cause\":\"caller_released\",...} on stderr and exits 0."
echo "Watch the open lend page and re-check caffeinate and Finder reopen."
run_cmd "Post-release caffeinate check" sh -c 'pgrep -fl caffeinate || echo "(no caffeinate running)"'
run_cmd "lend status after caller release" "$DS" --json lend status
ask "Caller release" "Did the lend page transition live to 'Caller released', did Caller terminal 1 log borrow_ended(caller_released) and exit 0, did caffeinate exit immediately (never re-armed), and did Finder reopen report nothing currently lent?"

say "9. Stop from the lend page"
echo "In Caller terminal 1 (with DEVICE_SLOT_BROKER=\"$BROKER\" exported), start a second holder:"
echo '  device-slot --json borrow --broker "$DEVICE_SLOT_BROKER" --ttl 5m --hold'
echo "Click its link, uncheck Keep Mac awake (or test after 'lend setup --keep-awake off'), and click Grant."
echo "In Caller terminal 2 (same DEVICE_SLOT_STATE_DIR/HOME), replace the previous session's env vars with holder 2's printed JSON fields and verify one scoped read succeeds BEFORE clicking Stop:"
echo '  export ADB_SERVER_SOCKET="<holder2 data.adb_server_socket>" ANDROID_SERIAL="<holder2 data.android_serial>" DEVICE_SLOT_LEASE="<holder2 data.device_slot_lease>"'
echo '  adb shell getprop ro.product.model'
echo "Now click Stop on the lend page, then repeat 'adb shell getprop ro.product.model' in Caller terminal 2 (it must now fail closed)."
run_cmd "lend status after Stop" "$DS" --json lend status
ask "Stop" "Did scoped adb succeed before Stop, then fail closed after Stop while Caller terminal 1 logged borrow_ended with cause 'owner_revoked' and exited 0, the lend page showed 'Stopped by owner', and 'lend status' reported data.active as []?"
ask "Keep-awake opt-out" "When Keep Mac awake was unchecked (or after 'lend setup --keep-awake off'), was zero caffeinate started and did the page show Off?"

mkdir -p "$(dirname "$OUT")"
cp "$REC" "$OUT"
say "Wrote $OUT"
echo "Review $OUT for any personal/company identifiers before committing."
