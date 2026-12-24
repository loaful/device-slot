#!/usr/bin/env bash
# Runs the picture's tier changes on whole leases with injected encoder start
# times (about 4 minutes on a quiet machine) and writes what they measured to
# docs/evidence/v230-04-tiers.json. A busy machine makes them fail: the times
# are real ones.
set -euo pipefail
cd "$(dirname "$0")/.."

[ -z "$(git status --porcelain -- cmd internal go.mod go.sum third_party)" ] ||
	{ echo "commit the code first: the record names its commit" >&2; exit 2; }

out=docs/evidence/v230-04-tiers.json
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
export DEVICE_SLOT_EVIDENCE_DIR=$dir

go test -count=1 -timeout 10m -parallel 4 -run '^TestPictureTiers$' ./internal/cli

# What a person wrote about the hold stays.
jq --arg commit "$(git rev-parse HEAD)" --arg at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" --slurpfile old "$out" \
	'{recorded_at: $at, commit: $commit} + ($old[0] | {hold_ms, hold_why, hold_sweep}) + .' "$dir/tiers.json" >"$dir/out.json"
mv "$dir/out.json" "$out"
echo "wrote $out"
