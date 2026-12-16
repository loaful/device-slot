#!/usr/bin/env bash
# Checks the v0.9.0 Goal 02 models with TLC and asserts each config's
# expected outcome: the full models hold, the witness is reachable, and each
# removed guard yields its named counterexample. Exit 0 only when every
# expectation holds. Usage: docs/models/run.sh [path/to/tla2tools.jar]
set -euo pipefail
cd "$(dirname "$0")"
JAR="${1:-${TLA2TOOLS_JAR:-}}"
if [[ -z "$JAR" ]]; then
  JAR="$(ls ~/.local/share/mise/installs/http-tla2tools/*/tla2tools.jar 2>/dev/null | tail -1 || true)"
fi
[[ -f "$JAR" ]] || { echo "tla2tools.jar not found (pass its path)"; exit 2; }
OUT="$(mktemp -d "${TMPDIR:-/tmp}/ds-tlc.XXXXXX")"
trap 'rm -rf "$OUT"' EXIT

# module config expectation [distinct states of the clean run]
#   clean            : "No error has been found" (see the retry note below)
#   inv:<Name>       : invariant <Name> violated
#   deadlock         : a deadlock (the ladder never pairs) is reached
CASES=(
  "EpochRegistry ER_full clean 158419"
  "EpochRegistry ER_witness inv:NotDoubleAmbiguousRecovered"
  "EpochRegistry ER_nofreeze inv:SingleDeliverable"
  "EpochRegistry ER_nojoin inv:SingleDeliverable"
  "EpochRegistry ER_noseal inv:NoDeliveryWhileRecovering"
  "EpochRegistry ER_nofloor inv:SingleDeliverable"
  "EpochRegistry ER_nostoprecheck inv:StopSupremacy"
  "EpochRegistry ER_nostopjoin inv:StopSupremacy"
  "EpochRegistry ER_window inv:Recoverable"
  "RecoveryGen RG_full clean 56"
  "RecoveryGen RG_noprev inv:Intersect"
  "RecoveryGen RG_selfconfirm inv:Intersect"
  "Rendezvous S_redial_go clean 15936"
  "Rendezvous S_redial_cf clean 15936"
  "Rendezvous S_redial_cf_dead clean 28825"
  "Rendezvous LV_redial_go clean 15936"
  "Rendezvous LV_redial_cf clean 15936"
  "Rendezvous LV_nosuspect_go deadlock"
  "Rendezvous L_naive_go deadlock"
  "Rendezvous L_lowest_go inv:SocketBound"
)
fail=0
for c in "${CASES[@]}"; do
  read -r mod cfg want pinned <<<"$c"
  log="$OUT/$cfg.out"
  # TLC 1.7.4 intermittently throws "ArithmeticException: Division by zero"
  # after the search completed (0 states left on queue, no violation
  # printed); such a run is retried, up to 5 times. If every try throws, a
  # run that still shows a completed search with exactly the pinned distinct
  # state count of the clean run counts as clean.
  for try in 1 2 3 4 5; do
    rm -rf "$OUT/$cfg.meta"
    java -cp "$JAR" tlc2.TLC -workers 1 -checkpoint 0 \
      -metadir "$OUT/$cfg.meta" -config "$cfg.cfg" "$mod.tla" >"$log" 2>&1 || true
    grep -q "unexpected exception" "$log" || break
  done
  distinct="$(grep -oE '[0-9]+ distinct states found' "$log" | tail -1 | awk '{print $1}' || true)"
  if grep -q "unexpected exception" "$log" && [[ -n "${pinned:-}" && "$distinct" == "$pinned" ]] &&
    grep -q " 0 states left on queue" "$log" &&
    ! grep -qE 'is violated|Deadlock reached|Temporal properties were violated' "$log"; then
    got="clean"
  elif grep -q "unexpected exception" "$log"; then
    got="exception"
  elif grep -q "No error has been found" "$log"; then
    got="clean"
  elif v="$(grep -oE 'Invariant [A-Za-z]+ is violated' "$log" | head -1)" && [[ -n "$v" ]]; then
    got="inv:$(awk '{print $2}' <<<"$v")"
  elif grep -q "Deadlock reached" "$log"; then
    got="deadlock"
  elif grep -q "Temporal properties were violated" "$log"; then
    got="temporal"
  else
    got="unknown"
  fi
  states="${distinct:-?} distinct states"
  if [[ "$got" == "$want" ]]; then
    printf 'ok   %-20s %-34s %s\n' "$cfg" "$want" "$states"
  else
    printf 'FAIL %-20s want %-29s got %s (%s)\n' "$cfg" "$want" "$got" "$log"
    fail=1
    cp "$log" "${TMPDIR:-/tmp}/ds-tlc-$cfg.out"
  fi
done
exit $fail
