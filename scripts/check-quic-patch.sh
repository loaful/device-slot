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
# each, TestHTTPClientTrace failed once with it and once without. One failure
# therefore proves nothing in either direction, and neither does one pass. A
# test that failed in either copy runs REPEAT times in both: it must fail as
# often without the patch as with it, give or take one. Every such test is
# shown, and a package that failed without naming a test fails the check.
REPEAT=100
again=$(cat "$work/plain.txt" "$work/patched.txt" | awk '$2 == "FAIL" { print $1 }' | sort -u)
for pkg in $again; do
  tests=$(cat "$work/plain.log" "$work/patched.log" | awk -v pkg="$pkg" '
    /^--- FAIL: / { failed[$3] = 1 }
    ($1 == "FAIL" || $1 == "ok") && NF > 1 { if ($2 == pkg) for (t in failed) print t; delete failed }' | sort -u)
  [ -n "$tests" ] || { cat "$work/plain.log" "$work/patched.log" >&2; die "$pkg failed outside its tests"; }
  only="^($(echo "$tests" | paste -sd '|' -))\$"
  for copy in plain patched; do
    (cd "$work/$copy" && go test -count="$REPEAT" -run "$only" "$pkg") >"$work/$copy.again" 2>&1 || true
    grep -q "^ok\|^FAIL	$pkg	" "$work/$copy.again" || { cat "$work/$copy.again" >&2; die "$pkg did not finish its repeats"; }
    grep -c '^--- FAIL: ' "$work/$copy.again" >"$work/$copy.fails" || true
    # The rest of the package must pass by itself.
    (cd "$work/$copy" && go test -count=1 -skip "$only" "$pkg") >>"$work/$copy.log" 2>&1 ||
      die "$pkg fails again in the $copy copy, beside $only"
  done
  plain=$(cat "$work/plain.fails") patched=$(cat "$work/patched.fails")
  echo "unsteady: $(echo $tests) in $pkg failed $plain of $REPEAT times without the patch, $patched with it"
  result=ok
  [ "$patched" -le $((plain + 1)) ] || result=FAIL
  sed -i.bak "s|^$pkg [A-Za-z]*\$|$pkg ok|" "$work/plain.txt"
  sed -i.bak "s|^$pkg [A-Za-z]*\$|$pkg $result|" "$work/patched.txt"
done

count=$(grep -c ' ok$' "$work/plain.txt" || true)
[ "$count" -ge 25 ] || { cat "$work/plain.log" >&2; die "only $count upstream test packages passed without the patch"; }
diff "$work/plain.txt" "$work/patched.txt" || {
  grep -h -A20 -- '--- FAIL' "$work/plain.log" "$work/patched.log" >&2 || true
  die "test results differ with the patch"
}
echo "tests: $count packages pass with the patch and without it"
