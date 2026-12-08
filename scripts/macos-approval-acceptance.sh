#!/bin/bash
# macOS one-click approval acceptance (Goal 02, spec section 9: U1-U4).
#
# The device-host owner runs this on a logged-in Mac. It walks through each
# GUI check, asks what happened, and writes the answers to
# docs/evidence/macos-approval-acceptance.md. It installs the link handler
# only when you agree, and removes it at the end. Nothing here approves a
# request: every decision is your own click in the dialog.
#
# Usage: scripts/macos-approval-acceptance.sh [path/to/device-slot]
#   default binary: the device-slot on PATH (a Homebrew install binds the
#   handler to its opt link, which the upgrade step needs).
set -euo pipefail

[ "$(uname -s)" = Darwin ] || { echo "run this on macOS" >&2; exit 2; }
[ -t 0 ] || { echo "run this at an interactive terminal" >&2; exit 2; }

DS=${1:-$(command -v device-slot || true)}
[ -n "$DS" ] && [ -x "$DS" ] || { echo "device-slot binary not found; pass its path" >&2; exit 2; }
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT="$ROOT/docs/evidence/macos-approval-acceptance.md"
REC=$(mktemp -t ds-acceptance)
trap 'rm -f "$REC"' EXIT

# scrub keeps the home path and the account name out of the evidence.
scrub() { sed -e "s#$HOME#~#g" -e "s#/Users/${USER}#~#g" -e "s#[[:<:]]${USER}[[:>:]]#<user>#g"; }

say() { printf '\n\033[1m%s\033[0m\n' "$*"; }

# pending prints the request_id of each row of data.live.pending_approvals
# in one `provider status` snapshot (text status omits them), space-separated.
pending() {
	local st n i ids=()
	st=$("$DS" --json provider status 2>/dev/null) || true
	n=$(printf '%s' "$st" | /usr/bin/plutil -extract data.live.pending_approvals raw -o - - 2>/dev/null) || n=0
	for ((i = 0; i < n; i++)); do
		ids+=("$(printf '%s' "$st" | /usr/bin/plutil -extract "data.live.pending_approvals.$i.request_id" raw -o - - 2>/dev/null)")
	done
	printf '%s' "${ids[*]:-none}"
}

# ask <id> <question>: records "- <id>: PASS|FAIL|SKIP - <note>".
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

run_json() { # run_json <title> <cmd...>: show and record a command's output
	local title=$1
	shift
	say "\$ device-slot ${*:2}"
	local out
	out=$("$@" 2>&1 || true)
	printf '%s\n' "$out"
	{ printf '\n%s\n\n```console\n$ device-slot %s\n' "$title" "${*:2}"; printf '%s\n' "$out" | scrub; printf '```\n'; } >> "$REC"
}

say "device-slot macOS approval acceptance"
echo "Binary: $DS"
"$DS" version || true
echo
echo "Before you start, have ready:"
echo "  1. this Mac running 'device-slot provider serve' (your usual host setup), and"
echo "  2. a way to create requests: on the caller, the exec line from 'device-slot provider share'."
echo "You will create several requests; each one waits up to the approval TTL."
read -r -p "Ready? [y/N] " go
[ "$go" = y ] || exit 1

{
	echo "# macOS one-click approval acceptance"
	echo
	echo "Recorded by \`scripts/macos-approval-acceptance.sh\` on $(date -u +%Y-%m-%dT%H:%MZ)."
	echo
	echo "- macOS: $(sw_vers -productVersion) ($(uname -m))"
	echo "- device-slot: $("$DS" version 2>/dev/null | head -1)"
	echo "- binary: $DS" | scrub
	echo
	echo "## Results"
	echo
} >> "$REC"

say "U1. Install the link handler"
run_json "Install" "$DS" provider url-handler install
run_json "Status after install" "$DS" provider url-handler status
ask "U1 install" "Did install report installed with no drift, and does status show device-slot:// opening 'device-slot Approver.app'?"

say "U1/U4. Open a link from a browser"
echo "Create a request from the caller. Click its approve_web_url (https://<broker>/slot/open#...) in the caller's chat;"
echo "if the notice has none, open its approve_url, or paste it into Chrome's address bar and press Enter."
ask "U4 chat link" "Was the approve_web_url clickable in the caller's chat, and did its page open device-slot? (fail = you had to paste it)"
ask "U1 browser dispatch" "Did the browser hand the link to macOS and did the device-slot dialog appear?"

say "U2. Dialog completeness"
echo "In the dialog, check each field against 'device-slot provider approve <request-id> --show-prompt' on this Mac:"
echo "  request id, caller ([UNVERIFIED DISKLESS CALLER] or principal), host / slot, executor and trust,"
echo "  audience (the shared_uid warning), profile, effective and refused rights, lease deadline and"
echo "  non-renewable, incumbent, request expiry, and the advisory command (whole, after the divider)."
ask "U2 fields" "Were all of them visible and legible?"

say "U2. No confirmation without a deliberate click"
echo "Create a request. With its dialog open (re-open the same link after each), try each of:"
echo "  Return, Escape, Space, Tab then Space or Return, a double-click on the dialog body."
echo "After each one, press Enter here to list the requests still pending on this host."
for g in Return Escape Space Tab double-click; do
	read -r -p "  after $g, press Enter: " _
	seen=$(pending)
	echo "  pending: $seen"
	printf -- '  - after %s, pending: %s\n' "$g" "$seen" >> "$REC"
done
ask "U2 no accidental approve" "Was the request listed as pending after every gesture (nothing approved, nothing denied)?"
echo "Timeout: the dialog gives up when the request itself expires, so it cannot stay pending afterwards."
echo "Create a request, open its link, and leave the dialog alone until it closes by itself."
ask "U2 timeout" "Did the caller end with device_code_expired (not approved, not lease_not_approved)?"
ask "U2 single dialog" "Opening the link twice quickly: was there only one dialog (the second gave a notification)?"

say "U2. Deny and Approve"
echo "Create a request and click Deny."
ask "U2 deny" "Did the caller end with lease_not_approved?"
echo "Create a request (a shared_uid executor shows 'Grant shared full access to every user of executor <X>') and click Approve."
ask "U2 approve" "Did the caller's command run, and did an 'approved' notification appear?"

say "U3. Arrival notification"
echo "Arrival notifications are off by default: restart 'device-slot provider serve' with '--notify auto'."
echo "Create one more request while watching the top right of the screen."
ask "U3 notification" "Did a notification appear when the request arrived? (note: which app it is attributed to, any permission prompt, Focus)"

say "Upgrade"
echo "This step needs a newer published release: 'brew upgrade loaful/tap/device-slot' (Homebrew install)."
echo "After upgrading, run 'device-slot provider url-handler status' and approve one request through a link."
ask "Upgrade" "After the upgrade, did status show no drift and did a link still open the dialog and approve? (skip if no newer release exists)"

say "Removal"
run_json "Uninstall" "$DS" provider url-handler uninstall
run_json "Status after uninstall" "$DS" provider url-handler status
echo "Open an approve_url once more."
ask "Removal" "Is the handler gone (status: not_installed) and does the link no longer open the device-slot dialog?"

mkdir -p "$(dirname "$OUT")"
cp "$REC" "$OUT"
say "Wrote $OUT"
echo "Review it for anything private before committing it."
