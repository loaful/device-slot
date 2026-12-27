#!/usr/bin/env bash
# verify-cli-contract.sh — black-box contract gates for an agent-facing CLI.
#
# Usage: verify-cli-contract.sh [--profile FILE] BINARY
#
# Every gate runs the binary with stdin from /dev/null, stdout and stderr
# captured separately (so stdout is never a TTY), and a per-call timeout. A
# profile is a bash file that sets which commands each gate runs; command
# strings are split on spaces, and a word equal to {ID} is replaced by an
# adversarial payload (control characters survive). Unset gates are skipped.
#
#   RUN_ENV=(VAR=val ...)        env for every call (isolate HOME / state dirs)
#   TIMEOUT=3                    seconds per call
#   MISSING_ARGS=("group verb" ...)   must exit 2, JSON on stdout, empty stderr
#   JSON_CMDS=("group verb" ...)      stdout must be valid JSON without ANSI, stderr empty
#   ID_CMDS=("group verb {ID}" ...)   each adversarial id must exit 2
#   YES_CMDS=("group verb args" ...)  with -y (and --yes) appended must not exit 0
#   GUARD_ENV=(VAR=val ...)  GUARD_EXIT=6
#   GUARD_CMDS=("group verb args" ...) under GUARD_ENV must exit GUARD_EXIT
#   PRETTY_FLAG=--pretty
#   PRETTY_ERR_CMDS=("group verb args" ...) with PRETTY_FLAG: nonzero exit, empty
#                                     stdout, diagnostics on stderr, no ANSI
#   NOCONFIG_CMDS=("schema" ...)  with HOME and XDG dirs pointed at an empty dir and
#                                 PATH emptied: must exit 0 with JSON (schema needs
#                                 no auth, config, or network)
#   CLEAN_DIRS=(dir ...)          must not exist or be empty after all gates
#                                 (pre-flight failures must not write state)
#   $GATE_WORK                    a scratch dir the script removes on exit;
#                                 point state dirs here
#
# Needs bash 4.2+ (for $'\u...' payloads), perl (timeout), and python3 (JSON).
#
# Exit 0 when every configured gate passes, 1 otherwise, 2 on bad usage.

set -uo pipefail

PROFILE=""
if [[ "${1:-}" == "--profile" ]]; then
  PROFILE="${2:?--profile needs a file}"
  shift 2
fi
BIN="${1:-}"
if [[ -z "$BIN" || ! -x "$BIN" ]]; then
  echo "usage: $0 [--profile FILE] BINARY (an executable)" >&2
  exit 2
fi

PERL="$(command -v perl)" || { echo "perl is required (per-call timeout)" >&2; exit 2; }
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
# Profiles may put throwaway state under $GATE_WORK; it is removed on exit.
GATE_WORK="$WORK/gate"
mkdir -p "$GATE_WORK"

RUN_ENV=() TIMEOUT=3 MISSING_ARGS=() JSON_CMDS=() ID_CMDS=() YES_CMDS=()
GUARD_ENV=() GUARD_EXIT=6 GUARD_CMDS=() PRETTY_FLAG=--pretty PRETTY_ERR_CMDS=() NOCONFIG_CMDS=() CLEAN_DIRS=()
if [[ -n "$PROFILE" ]]; then
  # shellcheck disable=SC1090
  source "$PROFILE"
fi

PAYLOADS=("../../etc/passwd" "res_123?fields=secret" "res_123#frag" "res_123%2f.." $'res_123\x07' $'‮evil' $'zero​width' "two words")

FAILS=0
PASSES=0

fail() { echo "FAIL [$1] $2" >&2; FAILS=$((FAILS + 1)); }
pass() { PASSES=$((PASSES + 1)); }

# call ENV_ARRAY_NAME ARGS... -> sets CODE, OUT, ERR
call() {
  local envname="$1"; shift
  local -a extra=()
  if [[ -n "$envname" ]]; then
    eval "extra=(\"\${${envname}[@]}\")"
  fi
  env "${RUN_ENV[@]}" "${extra[@]}" "$PERL" -e 'alarm shift; exec @ARGV or die "exec: $!"' "$TIMEOUT" "$BIN" "$@" \
    </dev/null >"$WORK/out" 2>"$WORK/err"
  CODE=$?
  OUT="$(cat "$WORK/out")"
  ERR="$(cat "$WORK/err")"
}

# words "cmd string" [payload] -> sets WORDS array
words() {
  local -a raw
  read -r -a raw <<<"$1"
  WORDS=()
  local w
  for w in "${raw[@]}"; do
    if [[ "$w" == "{ID}" ]]; then WORDS+=("$2"); else WORDS+=("$w"); fi
  done
}

is_json() { python3 -c 'import json,sys; json.load(sys.stdin)' <"$WORK/out" 2>/dev/null; }
has_ansi() { grep -q $'\x1b' "$WORK/out" "$WORK/err"; }
timed_out() { [[ $CODE -eq 142 ]]; }

for c in "${MISSING_ARGS[@]+"${MISSING_ARGS[@]}"}"; do
  words "$c"; call "" "${WORDS[@]}"
  if timed_out; then fail "1 missing-args" "'$c' blocked past ${TIMEOUT}s (prompting on stdin?)"
  elif [[ $CODE -ne 2 ]]; then fail "1 missing-args" "'$c' exited $CODE, want 2"
  elif ! is_json; then fail "1 missing-args" "'$c' stdout is not JSON: $OUT"
  elif [[ -n "$ERR" ]]; then fail "1 missing-args" "'$c' wrote to stderr in JSON mode: $ERR"
  else pass; fi
done

for c in "${JSON_CMDS[@]+"${JSON_CMDS[@]}"}"; do
  words "$c"; call "" "${WORDS[@]}"
  if timed_out; then fail "2 purity" "'$c' blocked past ${TIMEOUT}s"
  elif ! is_json; then fail "2 purity" "'$c' stdout is not one JSON value: ${OUT:0:200}"
  elif has_ansi; then fail "2 purity" "'$c' printed ANSI escapes"
  elif [[ -n "$ERR" ]]; then fail "2 purity" "'$c' wrote to stderr in JSON mode: ${ERR:0:200}"
  else pass; fi
done

for c in "${PRETTY_ERR_CMDS[@]+"${PRETTY_ERR_CMDS[@]}"}"; do
  words "$c"; call "" "${WORDS[@]}" "$PRETTY_FLAG"
  if [[ $CODE -eq 0 ]]; then fail "2 streams" "'$c $PRETTY_FLAG' succeeded; pick a failing command"
  elif [[ -n "$OUT" ]]; then fail "2 streams" "'$c $PRETTY_FLAG' put diagnostics on stdout: ${OUT:0:200}"
  elif [[ -z "$ERR" ]]; then fail "2 streams" "'$c $PRETTY_FLAG' printed no diagnostic on stderr"
  elif has_ansi; then fail "2 streams" "'$c $PRETTY_FLAG' printed ANSI to a non-terminal"
  else pass; fi
done

for c in "${ID_CMDS[@]+"${ID_CMDS[@]}"}"; do
  for p in "${PAYLOADS[@]}"; do
    words "$c" "$p"; call "" "${WORDS[@]}"
    if [[ $CODE -ne 2 ]]; then fail "3 hostile-id" "'$c' with $(printf '%q' "$p") exited $CODE, want 2"
    else pass; fi
  done
done

for c in "${YES_CMDS[@]+"${YES_CMDS[@]}"}"; do
  for y in -y --yes; do
    words "$c"; call "" "${WORDS[@]}" "$y"
    if [[ $CODE -eq 0 ]]; then fail "4 explicit-intent" "'$c $y' succeeded; -y must not authorize it"
    else pass; fi
  done
done

for c in "${GUARD_CMDS[@]+"${GUARD_CMDS[@]}"}"; do
  words "$c"; call GUARD_ENV "${WORDS[@]}"
  if [[ $CODE -ne $GUARD_EXIT ]]; then fail "4 guard" "'$c' under ${GUARD_ENV[*]} exited $CODE, want $GUARD_EXIT"
  else pass; fi
done

mkdir -p "$WORK/emptyhome" "$WORK/emptypath"
NOCONFIG_ENV=("HOME=$WORK/emptyhome" "XDG_CONFIG_HOME=$WORK/emptyhome/.config" "XDG_STATE_HOME=$WORK/emptyhome/.local/state" "PATH=$WORK/emptypath")
for c in "${NOCONFIG_CMDS[@]+"${NOCONFIG_CMDS[@]}"}"; do
  words "$c"; call NOCONFIG_ENV "${WORDS[@]}"
  if [[ $CODE -ne 0 ]]; then fail "5 no-config" "'$c' with no home, config, or PATH exited $CODE: ${OUT:0:200}${ERR:0:200}"
  elif ! is_json; then fail "5 no-config" "'$c' stdout is not JSON"
  else pass; fi
done

for d in "${CLEAN_DIRS[@]+"${CLEAN_DIRS[@]}"}"; do
  if [[ -d "$d" && -n "$(ls -A "$d")" ]]; then fail "3 pre-flight" "$d gained files: $(ls -A "$d" | tr '\n' ' ')"
  else pass; fi
done

if [[ $FAILS -gt 0 ]]; then
  echo "verify-cli-contract: $FAILS failed, $PASSES passed" >&2
  exit 1
fi
if [[ $PASSES -eq 0 ]]; then
  echo "verify-cli-contract: no gate configured; pass --profile" >&2
  exit 2
fi
echo "verify-cli-contract: PASS ($PASSES checks)"
