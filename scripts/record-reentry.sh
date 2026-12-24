#!/usr/bin/env bash
# Measures on whole leases over a simulated network how a direct path is found
# again (rows 1, 2 and 11 of the lease matrix, late paths, idle moves) and what
# an attacker can do about it (about three minutes), and writes the result to
# docs/evidence/v230-03-matrix.json. `make gate` checks the same bounds and
# writes nothing. Run it on a quiet machine: its bounds are wall-clock times.
set -euo pipefail
cd "$(dirname "$0")/.."

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }

out=docs/evidence/v230-03-matrix.json
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
export DEVICE_SLOT_EVIDENCE_DIR=$dir

go test -count=1 -timeout 15m -run '^TestReentry$' ./internal/cli

jq --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
	'{recorded_at: $at, commit: $commit} + .' "$dir/reentry.json" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
