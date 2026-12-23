#!/usr/bin/env bash
# Proves that third_party/quic-go is the published quic-go module plus
# third_party/quic-go.patch and nothing else, and that every upstream test
# package gives the same result with the patch as without it.
# Needs the module proxy (or a filled module cache). Run it after any change
# below third_party/ and at every quic-go update.
set -euo pipefail

MODULE=github.com/quic-go/quic-go
VERSION=v0.67.0
SUM='h1:Hkbp3hI0oyGE3yAo/+HlqLNnxhoxwdW397waplyrXCQ='

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/quic-patch.XXXXXX")
trap 'chmod -R u+w "$work"; rm -rf "$work"' EXIT
export GOWORK=off GOFLAGS=

die() { echo "check-quic-patch: $*" >&2; exit 1; }

# Outside the repository, so that its replace directive does not apply.
info=$(cd "$work" && go mod download -json "$MODULE@$VERSION")
field() { printf '%s\n' "$info" | sed -n "s/^[[:space:]]*\"$1\": \"\(.*\)\",*$/\1/p"; }
[ "$(field Sum)" = "$SUM" ] || die "$MODULE@$VERSION has sum $(field Sum), want $SUM"

cp -R "$(field Dir)" "$work/plain"
chmod -R u+w "$work/plain"
cp -R "$work/plain" "$work/patched"
patch -s -p1 -d "$work/patched" <"$root/third_party/quic-go.patch"
find "$work/patched" -name '*.orig' -delete
diff -r "$work/patched" "$root/third_party/quic-go" ||
  die "third_party/quic-go is not $VERSION plus the patch"
# A file git ignores would be missing from every other checkout.
hidden=$(git -C "$root" ls-files --others -- third_party/quic-go)
[ -z "$hidden" ] || die "files git does not track: $hidden"
grep -qF "replace $MODULE => ./third_party/quic-go" "$root/go.mod" ||
  die "go.mod does not use the copy"
echo "copy: $VERSION plus $(grep -c '^+[^+]' "$root/third_party/quic-go.patch") patched lines, nothing else"

# results DIR prints "<package> <ok|FAIL|none>" for every package.
results() {
  (cd "$1" && go test -count=1 ./... 2>&1 || true) | tee "$1.log" |
    awk '$1 == "ok" || $1 == "FAIL" && NF > 1 { print $2, $1 }
         $1 == "?" || /\[no test files\]/ { print ($1 == "?" ? $2 : $1), "none" }' | sort -u
}
results "$work/plain" >"$work/plain.txt"
results "$work/patched" >"$work/patched.txt"

# A few upstream tests fail now and then without the patch too: over 1200 runs
# each, TestHTTPClientTrace failed once with it and once without. So a package
# that failed in either copy runs twice more in both, and fails only if it
# never passes. Every such failure is shown.
again=$(cat "$work/plain.txt" "$work/patched.txt" | awk '$2 == "FAIL" { print $1 }' | sort -u)
for pkg in $again; do
  for copy in plain patched; do
    fails=$(grep -cxF "$pkg FAIL" "$work/$copy.txt" || true)
    for _ in 1 2; do
      (cd "$work/$copy" && go test -count=1 "$pkg") >>"$work/$copy.log" 2>&1 || fails=$((fails + 1))
    done
    result=ok
    [ "$fails" -lt 3 ] || result=FAIL
    sed -i.bak "s|^$pkg [A-Za-z]*\$|$pkg $result|" "$work/$copy.txt"
    echo "unsteady: $pkg failed $fails of 3 runs, $copy copy"
  done
done
[ -z "$again" ] || grep -h -- '--- FAIL' "$work/plain.log" "$work/patched.log" | sort | uniq -c

count=$(grep -c ' ok$' "$work/plain.txt" || true)
[ "$count" -ge 25 ] || { cat "$work/plain.log" >&2; die "only $count upstream test packages passed without the patch"; }
diff "$work/plain.txt" "$work/patched.txt" || {
  grep -h -A20 -- '--- FAIL' "$work/plain.log" "$work/patched.log" >&2 || true
  die "test results differ with the patch"
}
echo "tests: $count packages pass with the patch and without it"
