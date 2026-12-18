#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

DIST_DIR="${DIST_DIR:-dist}"
DIST_TARGETS="${DIST_TARGETS:-darwin/arm64 darwin/amd64 linux/amd64 linux/arm64}"

if [[ -z "$DIST_DIR" || "$DIST_DIR" == "/" ]]; then
  echo "make dist: refusing unsafe DIST_DIR=${DIST_DIR:?}" >&2
  exit 2
fi

if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  # Strictly enforce a clean git tree while tolerating only the pre-existing
  # untracked .goal/ directory in the main checkout (tracked .goal changes are
  # still flagged as dirty).
  dirty="$(git status --porcelain --untracked-files=normal | awk '$0 != "?? .goal/" && $0 != "?? .goal"')"
  if [[ -n "$dirty" ]]; then
    printf 'make dist requires a clean git tree; dirty paths:\n%s\n' "$dirty" >&2
    exit 1
  fi
fi

if [[ -z "${VERSION:-}" ]]; then
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    VERSION="$(git describe --tags --exact-match 2>/dev/null || echo v0.8.2)"
  else
    VERSION="v0.8.2"
  fi
fi

if command -v shasum >/dev/null 2>&1; then
  sha256_gen() { shasum -a 256 "$@"; }
  sha256_chk() { shasum -a 256 -c "$@"; }
elif command -v sha256sum >/dev/null 2>&1; then
  sha256_gen() { sha256sum "$@"; }
  sha256_chk() { sha256sum -c "$@"; }
else
  echo "make dist requires shasum or sha256sum" >&2
  exit 2
fi

if [[ -z "${SOURCE_DATE_EPOCH:-}" ]]; then
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
    SOURCE_DATE_EPOCH="$(git log -1 --format=%ct HEAD 2>/dev/null || echo 0)"
  else
    SOURCE_DATE_EPOCH="0"
  fi
fi
export SOURCE_DATE_EPOCH

STAGE_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/device-slot-dist.XXXXXX")"
trap 'rm -rf "$STAGE_ROOT"' EXIT

STAGE_OUT="${STAGE_ROOT}/out"
mkdir -p "$STAGE_OUT"

LDFLAGS="-s -w -X github.com/loaful/device-slot/internal/cli.version=${VERSION}"
TARBALLS=()

pack_reproducible_tgz() {
  local stage_root="$1"
  local pkg_name="$2"
  local out_path="$3"
  python3 - "$stage_root" "$pkg_name" "$out_path" "$SOURCE_DATE_EPOCH" <<'PY'
import gzip
import os
import sys
import tarfile

stage_root, pkg_name, out_path, epoch_s = sys.argv[1:5]
mtime = int(epoch_s)
pkg_root = os.path.join(stage_root, pkg_name)

entries = []
for dirpath, dirnames, filenames in os.walk(pkg_root):
    dirnames.sort()
    filenames.sort()
    rel_dir = os.path.relpath(dirpath, stage_root).replace(os.sep, "/")
    entries.append((rel_dir, dirpath, True))
    for fn in filenames:
        full = os.path.join(dirpath, fn)
        rel = os.path.relpath(full, stage_root).replace(os.sep, "/")
        entries.append((rel, full, False))

entries.sort(key=lambda item: item[0])

with open(out_path, "wb") as raw:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw, compresslevel=9, mtime=0) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as tf:
            for arcname, full, is_dir in entries:
                ti = tarfile.TarInfo(name=arcname)
                ti.uid = 0
                ti.gid = 0
                ti.uname = ""
                ti.gname = ""
                ti.mtime = mtime
                if is_dir:
                    ti.type = tarfile.DIRTYPE
                    ti.mode = 0o755
                    ti.size = 0
                    tf.addfile(ti)
                else:
                    ti.type = tarfile.REGTYPE
                    ti.mode = 0o755 if os.access(full, os.X_OK) else 0o644
                    ti.size = os.path.getsize(full)
                    with open(full, "rb") as fh:
                        tf.addfile(ti, fh)
PY
}

has_tar_entry() {
  local listing="$1"
  local want="$2"
  local line
  while IFS= read -r line; do
    if [[ "$line" == "$want" ]]; then
      return 0
    fi
  done <<< "$listing"
  return 1
}

for target in $DIST_TARGETS; do
  goos="${target%/*}"
  goarch="${target#*/}"
  pkg_name="device-slot_${VERSION}_${goos}_${goarch}"
  pkg_dir="${STAGE_ROOT}/${pkg_name}"
  mkdir -p "$pkg_dir"

  echo "building ${pkg_name}..."
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
    go build -trimpath -ldflags "$LDFLAGS" \
    -o "${pkg_dir}/device-slot" ./cmd/device-slot
  chmod 0755 "${pkg_dir}/device-slot"
  cp README.md "${pkg_dir}/README.md"
  cp internal/skill/SKILL.md "${pkg_dir}/SKILL.md"
  if [[ -d internal/skill/references ]]; then
    cp -R internal/skill/references "${pkg_dir}/references"
  fi

  tar_name="${pkg_name}.tar.gz"
  pack_reproducible_tgz "$STAGE_ROOT" "$pkg_name" "${STAGE_OUT}/${tar_name}"

  listing="$(tar -tzf "${STAGE_OUT}/${tar_name}")"
  if [[ "$listing" == *"/._"* ]]; then
    echo "unexpected AppleDouble entry in ${tar_name}" >&2
    exit 1
  fi
  if printf '%s\n' "$listing" | grep -qiE 'adb[-_]slot'; then
    echo "unexpected adb-slot/ADB_SLOT entry in ${tar_name}" >&2
    exit 1
  fi
  for want in device-slot README.md SKILL.md; do
    if ! has_tar_entry "$listing" "${pkg_name}/${want}"; then
      echo "missing ${pkg_name}/${want} in ${tar_name}" >&2
      exit 1
    fi
  done
  TARBALLS+=("$tar_name")
done

IFS=$'\n' read -r -d '' -a SORTED_TARBALLS < <(LC_ALL=C printf '%s\n' "${TARBALLS[@]}" | sort && printf '\0')

(
  cd "$STAGE_OUT"
  sha256_gen "${SORTED_TARBALLS[@]}" > SHA256SUMS
  sha256_chk SHA256SUMS
)

host_os="$(go env GOOS)"
host_arch="$(go env GOARCH)"
host_pkg="device-slot_${VERSION}_${host_os}_${host_arch}"
host_tar="${STAGE_OUT}/${host_pkg}.tar.gz"
if [[ -f "$host_tar" ]]; then
  verify_dir="${STAGE_ROOT}/verify"
  mkdir -p "$verify_dir"
  tar -C "$verify_dir" -xzf "$host_tar"
  ver_json="$("${verify_dir}/${host_pkg}/device-slot" version --json)"
  if [[ "$ver_json" != *"\"version\":\"${VERSION}\""* ]]; then
    echo "packaged device-slot version mismatch: ${ver_json}" >&2
    exit 1
  fi
fi

# Transactional publish into DIST_DIR:
#   1. Preflight DIST_DIR and every destination path (refusing directory targets).
#   2. Copy staged files to same-dir temp names and back up any overwritten files.
#   3. Atomically rename(2) tarballs, verify their published SHA-256 digests,
#      then atomically rename(2) SHA256SUMS last.
#   4. On ANY publish/rename/checksum failure (e.g. immutable SHA256SUMS),
#      restore every overwritten file from its backup, remove newly created
#      files/temps, and exit 2 leaving the previous verified set intact.
python3 - "$STAGE_OUT" "$DIST_DIR" "${SORTED_TARBALLS[@]}" <<'PY'
import hashlib
import os
import shutil
import sys

stage_out = sys.argv[1]
dist_dir = sys.argv[2]
tarballs = sys.argv[3:]
all_names = list(tarballs) + ["SHA256SUMS"]
pid = os.getpid()

if os.path.lexists(dist_dir) and not os.path.isdir(dist_dir):
    print(f"make dist: DIST_DIR {dist_dir} exists and is not a directory", file=sys.stderr)
    sys.exit(2)

if os.path.isdir(dist_dir):
    for name in all_names:
        dest = os.path.join(dist_dir, name)
        if os.path.isdir(dest):
            print(f"make dist: refusing to publish over existing directory {dest}", file=sys.stderr)
            sys.exit(2)

os.makedirs(dist_dir, exist_ok=True)

expected_hashes = {}
with open(os.path.join(stage_out, "SHA256SUMS"), "r", encoding="utf-8") as mf:
    for line in mf:
        line = line.strip()
        if not line:
            continue
        digest, fname = line.split(None, 1)
        expected_hashes[fname.lstrip("*")] = digest

temps = {}
backups = {}
created_new = set()
replaced = []

try:
    for name in all_names:
        src = os.path.join(stage_out, name)
        tmp = os.path.join(dist_dir, f".{name}.tmp.{pid}")
        shutil.copy2(src, tmp)
        temps[name] = tmp

    for name in all_names:
        dest = os.path.join(dist_dir, name)
        if os.path.lexists(dest):
            prev = os.path.join(dist_dir, f".{name}.prev.{pid}")
            if os.path.islink(dest):
                os.symlink(os.readlink(dest), prev)
            else:
                try:
                    os.link(dest, prev)
                except OSError:
                    # Copy content + mode without copying BSD chflags (e.g. UF_IMMUTABLE),
                    # which would make the temporary backup itself unremovable.
                    shutil.copyfile(dest, prev)
                    shutil.copymode(dest, prev)
            backups[name] = prev
        else:
            created_new.add(name)

    for name in tarballs:
        dest = os.path.join(dist_dir, name)
        os.replace(temps[name], dest)
        temps.pop(name, None)
        replaced.append(name)

    for name in tarballs:
        dest = os.path.join(dist_dir, name)
        h = hashlib.sha256()
        with open(dest, "rb") as tf:
            for chunk in iter(lambda: tf.read(1 << 20), b""):
                h.update(chunk)
        if h.hexdigest() != expected_hashes.get(name):
            raise RuntimeError(f"published checksum mismatch for {name}")

    manifest_dest = os.path.join(dist_dir, "SHA256SUMS")
    os.replace(temps["SHA256SUMS"], manifest_dest)
    temps.pop("SHA256SUMS", None)
    replaced.append("SHA256SUMS")
except Exception as exc:
    print(f"make dist: publish failed ({exc}); restoring prior dist state", file=sys.stderr)
    for name in reversed(replaced):
        dest = os.path.join(dist_dir, name)
        if name in backups:
            try:
                os.replace(backups[name], dest)
                backups.pop(name, None)
            except OSError as rexc:
                print(f"make dist: restore {dest} failed: {rexc}", file=sys.stderr)
        elif name in created_new:
            try:
                os.unlink(dest)
            except OSError:
                pass
    for p in list(temps.values()) + list(backups.values()):
        try:
            os.unlink(p)
        except OSError:
            pass
    sys.exit(2)

for prev in backups.values():
    try:
        os.unlink(prev)
    except OSError:
        pass
PY

(
  cd "$DIST_DIR"
  sha256_chk SHA256SUMS
)

echo "dist artifacts published to ${DIST_DIR}/:"
for name in "${SORTED_TARBALLS[@]}" SHA256SUMS; do
  ls -lh "${DIST_DIR}/${name}"
done
