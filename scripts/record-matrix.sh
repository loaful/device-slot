#!/usr/bin/env bash
# Runs the lease matrix (whole leases over a simulated network, about 15
# minutes) and the random schedules of the route selector, and writes what they
# measured to docs/evidence/v230-02-matrix.json. Both tests check the same
# bounds in `make gate`, which writes nothing.
set -euo pipefail
cd "$(dirname "$0")/.."

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }

out=docs/evidence/v230-02-matrix.json
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
export DEVICE_SLOT_EVIDENCE_DIR=$dir

go test -count=1 -run '^TestRandomSchedules$' ./internal/route
go test -count=1 -timeout 30m -run '^TestMatrix$' ./internal/cli

jq -n --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
	--slurpfile m "$dir/matrix.json" --slurpfile s "$dir/schedules.json" \
	'{recorded_at: $at, commit: $commit} + $m[0] + {schedules: $s[0]}' >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
