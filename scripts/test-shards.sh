#!/usr/bin/env bash
# Runs the tests of one package in several processes at once, for a package
# whose tests run one after the other and mostly wait. Every top-level test, Example and
# Fuzz target of the package runs in exactly one process, a new one included.
#
#   scripts/test-shards.sh SHARDS PACKAGE [go test flags]
#
# Prints the output of a process when it ends, and exits 1 when one failed.
# Works with the Bash 3.2 of macOS.
set -euo pipefail

[ $# -ge 2 ] || { sed -n '2,9s/^# \{0,1\}//p' "$0" >&2; exit 2; }
shards=$1 package=$2
shift 2

work=$(mktemp -d "${TMPDIR:-/tmp}/test-shards.XXXXXX")
trap 'rm -rf "$work"' EXIT

go test "$@" -list . "$package" > "$work/list"
grep -E '^(Test|Example|Fuzz)' "$work/list" > "$work/names" || { echo "test-shards: $package has no tests" >&2; exit 1; }
total=$(wc -l < "$work/names" | tr -d ' ')

pids=()
for ((i = 0; i < shards; i++)); do
  names=$(awk -v n="$shards" -v i="$i" 'NR % n == i' "$work/names" | paste -sd '|' -)
  [ -n "$names" ] || continue
  go test "$@" -run "^($names)\$" "$package" > "$work/$i.log" 2>&1 &
  pids+=("$i:$!")
done

failed=0
for entry in "${pids[@]}"; do
  code=0
  wait "${entry#*:}" || code=$?
  cat "$work/${entry%%:*}.log"
  [ "$code" -eq 0 ] || failed=1
done
echo "test-shards: $total tests of $package in ${#pids[@]} processes"
exit "$failed"
