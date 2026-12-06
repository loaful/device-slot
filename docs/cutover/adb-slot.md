# `adb-slot` to `device-slot` Cutover Runbook

Two lease writers targeting the same device cannot be made mutually exclusive across separate state roots. Cutover is therefore a quiesced drain of all legacy lease writers followed by one atomic switch to a single shared state root (`~/.device-slot`, with `~/.adb-slot -> ~/.device-slot`, or one explicitly unified override root) and the Go `device-slot` binary invoked both directly and through an `adb-slot` symlink.

All 16 cases from the legacy Python `tools/tests/test_adb_slot.py` suite plus drained-root, unified-symlink, and shared-override mutual-exclusion checks are ported to Go in [`internal/cli/adb_slot_parity_test.go`](../../internal/cli/adb_slot_parity_test.go) (`TestAdbSlotParityAgainstDrainedLegacyStateRoot`).

> **Reserved to operator:** Installing binaries into `~/.local/bin`, swapping the `~/.local/bin/adb-slot` symlink, removing the bundled Python implementation and editing caller repositories are reserved operator actions. Verification of the cutover used a temporary state root.

---

## 0. Preconditions

Run from a clean `device-slot` checkout:

```bash
make gate
make dist
```

Confirm:

- `make gate` passes (builds hardened `bin/device-slot`, runs `gofmt`, `go vet`, `go test -race -count=1 ./...` including `internal/cli/adb_slot_parity_test.go`, and passes all black-box CLI contract checks).
- `make dist` publishes `dist/device-slot_<version>_<os>_<arch>.tar.gz` and verifies `dist/SHA256SUMS`.

---

## 1. Quiesce and Drain Check (Must Hold Throughout Steps 1–2)

Before inspecting or switching state roots:

1. **Quiesce all callers** — pause/stop every agent session, terminal loop, CI/cron scheduler, and `device-slot provider serve` daemon that may call `adb-slot` or `device-slot`. **Keep all callers quiesced until Step 2's mandatory mutual-exclusion verification passes.**
2. **Audit override environment variables** — legacy Python `adb-slot` honors `ADB_SLOT_STATE_DIR` ahead of `~/.adb-slot`, whereas Go `device-slot` checks `DEVICE_SLOT_STATE_DIR` before `ADB_SLOT_STATE_DIR` and Go `adb-slot` checks `ADB_SLOT_STATE_DIR` before `DEVICE_SLOT_STATE_DIR`. If a caller sets both variables to different paths, both binaries can acquire the same device independently even after `~/.adb-slot -> ~/.device-slot` is created. Unset both overrides or set both to the exact same path across caller shells and launch configs.

Run the drain check (keep callers quiesced):

```bash
set -euo pipefail

# Lexical normalization matching internal/cli/run.go expandHome (handles "~",
# "~/...", trailing slashes, and "." / ".." segments) while canonicalizing
# ancestor symlinks (e.g. /tmp -> /private/tmp) without following a symlink at
# the final path component itself.
normalize_state_path() {
  python3 - "$1" <<'PY'
import os, sys
raw = sys.argv[1]
home = os.environ["HOME"]
if raw == "~":
    p = home
elif raw.startswith("~/"):
    p = os.path.join(home, raw[2:])
else:
    p = raw
norm = os.path.normpath(os.path.abspath(p))
parent, base = os.path.split(norm)
print(os.path.join(os.path.realpath(parent), base) if base else os.path.realpath(norm))
PY
}

# 1. Refuse split override state roots in the current environment
legacy_override="${ADB_SLOT_STATE_DIR:+$(normalize_state_path "$ADB_SLOT_STATE_DIR")}"
native_override="${DEVICE_SLOT_STATE_DIR:+$(normalize_state_path "$DEVICE_SLOT_STATE_DIR")}"
if [[ -n "$legacy_override" && -n "$native_override" && "$legacy_override" != "$native_override" ]]; then
  printf 'STOP: conflicting overrides ADB_SLOT_STATE_DIR=%s vs DEVICE_SLOT_STATE_DIR=%s\n' \
    "$legacy_override" "$native_override" >&2
  exit 1
fi

# Also inspect shell startup files for conflicting overrides used by other callers
grep -rnE 'ADB_SLOT_STATE_DIR|DEVICE_SLOT_STATE_DIR' \
  "${HOME}/.zshenv" "${HOME}/.zshrc" "${HOME}/.bashrc" "${HOME}/.profile" 2>/dev/null || true

# 2. Confirm current symlink target and binary identity
ls -la "${HOME}/.local/bin/adb-slot" 2>/dev/null || true
if command -v adb-slot >/dev/null 2>&1; then
  adb-slot ls --pretty || true
fi

# 3. Confirm zero active leases in every candidate state root (override + defaults)
for root in "$legacy_override" "$native_override" "${HOME}/.adb-slot" "${HOME}/.device-slot"; do
  [[ -z "$root" ]] && continue
  if [[ -d "${root}/leases" ]]; then
    leases="$(find "${root}/leases" -mindepth 1 -maxdepth 1 2>/dev/null)"
    if [[ -n "$leases" ]]; then
      printf 'STOP: %s/leases is not drained:\n%s\n' "$root" "$leases" >&2
      exit 1
    fi
  fi
done

# 4. Confirm zero running legacy Python or Go slot writers (anchored on argv[0]/argv[1])
writers="$(ps -eo pid=,args= | awk '
  ($2 ~ /(^|\/)adb-slot$/) ||
  ($2 ~ /(^|\/)python[0-9.]*$/ && $3 ~ /(^|\/)adb-slot$/) ||
  ($2 ~ /(^|\/)device-slot$/ && $3 ~ /^(provider|exec|devtools)$/)
')"
if [[ -n "$writers" ]]; then
  printf 'STOP: active slot writer process is still running; quiesce all callers first:\n%s\n' "$writers" >&2
  exit 1
fi

echo 'OK: all candidate state roots are drained and no slot writer is running'
```

If any lease remains active, wait for its owner to call `adb-slot release` (or explicitly confirm force-release with `adb-slot release <serial> --force --confirm <serial>`). Never proceed to Step 2 while any lease or writer is live.

---

## 2. One-Step Switch and Mandatory Verification

Keep all callers quiesced throughout this step. The switch resolves canonical aliases first, commits the complete write-ahead rollback manifest outside both state directories (`~/.local/state/device-slot-cutover/rollback.env`) **before the first rename or install**, and then applies the planned moves and symlinks. Even if the switch is interrupted mid-way, Step 3 can roll back cleanly from the recorded manifest.

```bash
set -euo pipefail

normalize_state_path() {
  python3 - "$1" <<'PY'
import os, sys
raw = sys.argv[1]
home = os.environ["HOME"]
if raw == "~":
    p = home
elif raw.startswith("~/"):
    p = os.path.join(home, raw[2:])
else:
    p = raw
norm = os.path.normpath(os.path.abspath(p))
parent, base = os.path.split(norm)
print(os.path.join(os.path.realpath(parent), base) if base else os.path.realpath(norm))
PY
}

resolve_canonical_path() {
  python3 - "$1" <<'PY'
import os, sys
print(os.path.realpath(sys.argv[1]))
PY
}

legacy_override="${ADB_SLOT_STATE_DIR:+$(normalize_state_path "$ADB_SLOT_STATE_DIR")}"
native_override="${DEVICE_SLOT_STATE_DIR:+$(normalize_state_path "$DEVICE_SLOT_STATE_DIR")}"
if [[ -n "$legacy_override" && -n "$native_override" && "$legacy_override" != "$native_override" ]]; then
  printf 'STOP: conflicting overrides ADB_SLOT_STATE_DIR=%s vs DEVICE_SLOT_STATE_DIR=%s\n' \
    "$legacy_override" "$native_override" >&2
  exit 1
fi

DEFAULT_LEGACY_ROOT="$(normalize_state_path "${HOME}/.adb-slot")"
DEFAULT_NATIVE_ROOT="$(normalize_state_path "${HOME}/.device-slot")"
RAW_UNIFIED_ROOT="${native_override:-${legacy_override:-${DEFAULT_NATIVE_ROOT}}}"

# Refuse dangling symlink at the chosen root; if it is a live symlink (e.g. an
# existing ~/.adb-slot -> ~/.device-slot alias), resolve to its stable canonical
# target BEFORE planning any directory move so the target is never moved away.
if [[ -L "$RAW_UNIFIED_ROOT" && ! -e "$RAW_UNIFIED_ROOT" ]]; then
  printf 'STOP: chosen state root %s is a dangling symlink; fix or remove it first\n' "$RAW_UNIFIED_ROOT" >&2
  exit 1
fi
if [[ -e "$RAW_UNIFIED_ROOT" && ! -d "$RAW_UNIFIED_ROOT" ]]; then
  printf 'STOP: chosen state root %s exists and is not a directory\n' "$RAW_UNIFIED_ROOT" >&2
  exit 1
fi
if [[ -L "$RAW_UNIFIED_ROOT" ]]; then
  UNIFIED_ROOT="$(resolve_canonical_path "$RAW_UNIFIED_ROOT")"
else
  UNIFIED_ROOT="$RAW_UNIFIED_ROOT"
fi

# Refuse a root nested beneath (or an ancestor of) either default alias that
# Step 2 would move or replace with a symlink, and refuse non-directory files
# at either alias path.
if [[ "$UNIFIED_ROOT" == "/" \
   || "$UNIFIED_ROOT" == "${DEFAULT_LEGACY_ROOT}/"* \
   || "$RAW_UNIFIED_ROOT" == "${DEFAULT_LEGACY_ROOT}/"* \
   || "$UNIFIED_ROOT" == "${DEFAULT_NATIVE_ROOT}/"* \
   || "$RAW_UNIFIED_ROOT" == "${DEFAULT_NATIVE_ROOT}/"* \
   || "$DEFAULT_LEGACY_ROOT" == "${UNIFIED_ROOT}/"* \
   || "$DEFAULT_NATIVE_ROOT" == "${UNIFIED_ROOT}/"* ]]; then
  printf 'STOP: chosen state root %s overlaps default alias %s or %s\n' \
    "$UNIFIED_ROOT" "$DEFAULT_LEGACY_ROOT" "$DEFAULT_NATIVE_ROOT" >&2
  exit 1
fi
for alias_root in "$DEFAULT_LEGACY_ROOT" "$DEFAULT_NATIVE_ROOT"; do
  if [[ "$UNIFIED_ROOT" != "$alias_root" && -e "$alias_root" && ! -L "$alias_root" && ! -d "$alias_root" ]]; then
    printf 'STOP: default state path %s exists and is not a directory or symlink\n' "$alias_root" >&2
    exit 1
  fi
done

TS="$(date -u +%Y%m%dT%H%M%SZ)"
BINDIR="${HOME}/.local/bin"
MANIFEST_DIR="${HOME}/.local/state/device-slot-cutover"
MANIFEST="${MANIFEST_DIR}/rollback.env"
tmp_manifest=""
tmp_bin_bak=""
cleanup_temps() { rm -f "${tmp_manifest:-}" "${tmp_bin_bak:-}"; }
trap cleanup_temps EXIT
mkdir -p "$BINDIR" "$MANIFEST_DIR"
chmod 0700 "$MANIFEST_DIR"

# Re-check drain immediately before mutating any directory or symlink
for root in "$UNIFIED_ROOT" "$RAW_UNIFIED_ROOT" "$DEFAULT_LEGACY_ROOT" "$DEFAULT_NATIVE_ROOT"; do
  if [[ -d "${root}/leases" ]] && [[ -n "$(find "${root}/leases" -mindepth 1 -maxdepth 1 2>/dev/null)" ]]; then
    printf 'STOP: %s/leases became non-empty; callers are not quiesced\n' "$root" >&2
    exit 1
  fi
done

# Plan AND commit the write-ahead rollback manifest BEFORE performing any move,
# copy, install, or symlink mutation.
if [[ ! -f "$MANIFEST" ]]; then
  PRE_ADB_SLOT_BIN_KIND="absent"
  PRE_ADB_SLOT_BIN_TARGET=""
  if [[ -L "${BINDIR}/adb-slot" ]]; then
    PRE_ADB_SLOT_BIN_KIND="symlink"
    PRE_ADB_SLOT_BIN_TARGET="$(readlink "${BINDIR}/adb-slot")"
  elif [[ -f "${BINDIR}/adb-slot" ]]; then
    PRE_ADB_SLOT_BIN_KIND="file"
    PRE_ADB_SLOT_BIN_TARGET="${BINDIR}/adb-slot.bak-${TS}"
  elif [[ -e "${BINDIR}/adb-slot" ]]; then
    printf 'STOP: %s/adb-slot exists and is not a regular file or symlink\n' "$BINDIR" >&2
    exit 1
  fi

  PRE_LEGACY_ROOT_KIND="absent"
  PRE_LEGACY_ROOT_BACKUP=""
  PRE_LEGACY_ROOT_SYMLINK_TARGET=""
  if [[ "$UNIFIED_ROOT" == "$DEFAULT_LEGACY_ROOT" ]]; then
    PRE_LEGACY_ROOT_KIND="in_place"
  elif [[ -L "$DEFAULT_LEGACY_ROOT" ]]; then
    PRE_LEGACY_ROOT_KIND="symlink"
    PRE_LEGACY_ROOT_SYMLINK_TARGET="$(readlink "$DEFAULT_LEGACY_ROOT")"
  elif [[ -d "$DEFAULT_LEGACY_ROOT" ]]; then
    PRE_LEGACY_ROOT_KIND="dir"
    PRE_LEGACY_ROOT_BACKUP="${DEFAULT_LEGACY_ROOT}.bak-${TS}"
  fi

  PRE_NATIVE_ROOT_KIND="unchanged"
  PRE_NATIVE_ROOT_BACKUP=""
  PRE_NATIVE_ROOT_SYMLINK_TARGET=""
  if [[ "$UNIFIED_ROOT" != "$DEFAULT_NATIVE_ROOT" ]]; then
    if [[ -L "$DEFAULT_NATIVE_ROOT" ]]; then
      PRE_NATIVE_ROOT_KIND="symlink"
      PRE_NATIVE_ROOT_SYMLINK_TARGET="$(readlink "$DEFAULT_NATIVE_ROOT")"
    elif [[ -d "$DEFAULT_NATIVE_ROOT" ]]; then
      PRE_NATIVE_ROOT_KIND="dir"
      PRE_NATIVE_ROOT_BACKUP="${DEFAULT_NATIVE_ROOT}.bak-${TS}"
    else
      PRE_NATIVE_ROOT_KIND="absent"
    fi
  fi

  tmp_manifest="${MANIFEST}.tmp.$$"
  {
    printf 'UNIFIED_STATE_ROOT=%q\n' "$UNIFIED_ROOT"
    printf 'PRE_ADB_SLOT_BIN_KIND=%q\n' "$PRE_ADB_SLOT_BIN_KIND"
    printf 'PRE_ADB_SLOT_BIN_TARGET=%q\n' "$PRE_ADB_SLOT_BIN_TARGET"
    printf 'PRE_LEGACY_ROOT_KIND=%q\n' "$PRE_LEGACY_ROOT_KIND"
    printf 'PRE_LEGACY_ROOT_BACKUP=%q\n' "$PRE_LEGACY_ROOT_BACKUP"
    printf 'PRE_LEGACY_ROOT_SYMLINK_TARGET=%q\n' "$PRE_LEGACY_ROOT_SYMLINK_TARGET"
    printf 'PRE_NATIVE_ROOT_KIND=%q\n' "$PRE_NATIVE_ROOT_KIND"
    printf 'PRE_NATIVE_ROOT_BACKUP=%q\n' "$PRE_NATIVE_ROOT_BACKUP"
    printf 'PRE_NATIVE_ROOT_SYMLINK_TARGET=%q\n' "$PRE_NATIVE_ROOT_SYMLINK_TARGET"
  } > "$tmp_manifest"
  chmod 0600 "$tmp_manifest"
  mv -f "$tmp_manifest" "$MANIFEST"
  tmp_manifest=""
else
  # shellcheck disable=SC1090
  source "$MANIFEST"
  if [[ "$UNIFIED_STATE_ROOT" != "$UNIFIED_ROOT" ]]; then
    printf 'STOP: existing rollback manifest targets %s, not %s; roll back first or finish with the same root\n' \
      "$UNIFIED_STATE_ROOT" "$UNIFIED_ROOT" >&2
    exit 1
  fi
fi

# Execute planned backups/moves only AFTER the rollback manifest is on disk.
# Stage regular-file binary backups to a same-directory temporary name and
# publish PRE_ADB_SLOT_BIN_TARGET only after cp + byte verification succeed.
if [[ "$PRE_ADB_SLOT_BIN_KIND" == "file" && ! -e "$PRE_ADB_SLOT_BIN_TARGET" && -f "${BINDIR}/adb-slot" && ! -L "${BINDIR}/adb-slot" ]]; then
  tmp_bin_bak="${PRE_ADB_SLOT_BIN_TARGET}.tmp.$$"
  cp -p "${BINDIR}/adb-slot" "$tmp_bin_bak"
  cmp -s "${BINDIR}/adb-slot" "$tmp_bin_bak"
  mv -f "$tmp_bin_bak" "$PRE_ADB_SLOT_BIN_TARGET"
  tmp_bin_bak=""
fi
if [[ "$PRE_LEGACY_ROOT_KIND" == "dir" && ! -e "$PRE_LEGACY_ROOT_BACKUP" && -d "$DEFAULT_LEGACY_ROOT" && ! -L "$DEFAULT_LEGACY_ROOT" ]]; then
  mv "$DEFAULT_LEGACY_ROOT" "$PRE_LEGACY_ROOT_BACKUP"
fi
if [[ "$PRE_NATIVE_ROOT_KIND" == "dir" && ! -e "$PRE_NATIVE_ROOT_BACKUP" && -d "$DEFAULT_NATIVE_ROOT" && ! -L "$DEFAULT_NATIVE_ROOT" ]]; then
  mv "$DEFAULT_NATIVE_ROOT" "$PRE_NATIVE_ROOT_BACKUP"
fi

# Ensure the canonical shared state root exists (0700)
mkdir -p "$UNIFIED_ROOT"
chmod 0700 "$UNIFIED_ROOT"

# Install the hardened Go binary:
#   Option A (from verified dist tarball):
#     tar -xzf dist/device-slot_<version>_<os>_<arch>.tar.gz -C /tmp
#     install -m 0755 /tmp/device-slot_<version>_<os>_<arch>/device-slot "${BINDIR}/device-slot"
#   Option B (directly from this checkout):
make install PREFIX="${HOME}/.local"

# Unify both default state aliases onto the single canonical shared state root
if [[ "$UNIFIED_ROOT" != "$DEFAULT_LEGACY_ROOT" ]]; then
  if [[ -e "$DEFAULT_LEGACY_ROOT" && ! -L "$DEFAULT_LEGACY_ROOT" ]]; then
    printf 'STOP: unexpected non-symlink entry at %s before aliasing to %s\n' "$DEFAULT_LEGACY_ROOT" "$UNIFIED_ROOT" >&2
    exit 1
  fi
  ln -sfn "$UNIFIED_ROOT" "$DEFAULT_LEGACY_ROOT"
fi
if [[ "$UNIFIED_ROOT" != "$DEFAULT_NATIVE_ROOT" ]]; then
  if [[ -e "$DEFAULT_NATIVE_ROOT" && ! -L "$DEFAULT_NATIVE_ROOT" ]]; then
    printf 'STOP: unexpected non-symlink entry at %s before aliasing to %s\n' "$DEFAULT_NATIVE_ROOT" "$UNIFIED_ROOT" >&2
    exit 1
  fi
  ln -sfn "$UNIFIED_ROOT" "$DEFAULT_NATIVE_ROOT"
fi

# Swap ~/.local/bin/adb-slot atomically onto the Go binary
ln -sfn "${BINDIR}/device-slot" "${BINDIR}/adb-slot"
```

### Mandatory Post-Switch Mutual-Exclusion Verification

Run this **before** resuming quiesced callers. A status listing alone is insufficient: both directions must prove that holding a slot through one entry point causes the other entry point to fail with exit `5` (`no_free_slot`) on the effective shared state root.

```bash
set -euo pipefail

# 1. Confirm both entry points resolve to the Go binary
ls -la "${HOME}/.local/bin/device-slot" "${HOME}/.local/bin/adb-slot" "${HOME}/.adb-slot" "${HOME}/.device-slot"
device-slot version --json
adb-slot version --json
device-slot doctor --pretty

# 2. Direction A: acquire via adb-slot, prove device-slot refuses the same serial (exit 5)
slot_env="$(adb-slot lease --export-env --owner cutover-verify-a)" || exit "$?"
eval "$slot_env" || exit "$?"
trap 'adb-slot release "$ANDROID_SERIAL" --owner cutover-verify-a >/dev/null 2>&1 || true' EXIT

set +e
conflict_out="$(device-slot lease --platform android --serial "$ANDROID_SERIAL" --owner cutover-verify-b --json 2>&1)"
conflict_code=$?
set -e
if [[ "$conflict_code" -ne 5 || "$conflict_out" != *'"no_free_slot"'* ]]; then
  printf 'FAIL: device-slot did not enforce mutual exclusion against adb-slot (exit=%d out=%s)\n' \
    "$conflict_code" "$conflict_out" >&2
  exit 1
fi
adb-slot release "$ANDROID_SERIAL" --owner cutover-verify-a >/dev/null
trap - EXIT

# 3. Direction B: acquire via device-slot, prove adb-slot refuses the same serial (exit 5)
slot_env="$(device-slot lease --platform android --export-env --owner cutover-verify-b)" || exit "$?"
eval "$slot_env" || exit "$?"
trap 'device-slot release "$ANDROID_SERIAL" --owner cutover-verify-b >/dev/null 2>&1 || true' EXIT

set +e
conflict_out="$(adb-slot lease --serial "$ANDROID_SERIAL" --owner cutover-verify-a --json 2>&1)"
conflict_code=$?
set -e
if [[ "$conflict_code" -ne 5 || "$conflict_out" != *'"no_free_slot"'* ]]; then
  printf 'FAIL: adb-slot did not enforce mutual exclusion against device-slot (exit=%d out=%s)\n' \
    "$conflict_code" "$conflict_out" >&2
  exit 1
fi
device-slot release "$ANDROID_SERIAL" --owner cutover-verify-b >/dev/null
trap - EXIT

echo 'OK: bidirectional mutual exclusion verified on the shared state root; callers may now resume'
```

Only after this verification prints `OK` may you resume quiesced agents, schedulers, and `device-slot provider serve`.

---

## 3. Rollback

Keep **all** callers, schedulers, agent sessions, and `device-slot provider serve` processes quiesced throughout rollback so native/remote writers cannot acquire leases while restoring the legacy root. Automatic rollback requires the recorded manifest from Step 2 (refusing to guess if missing), handles both completed and interrupted mid-switch moves cleanly, and validates the entire restore plan **before** mutating any alias.

```bash
set -euo pipefail

normalize_state_path() {
  python3 - "$1" <<'PY'
import os, sys
raw = sys.argv[1]
home = os.environ["HOME"]
if raw == "~":
    p = home
elif raw.startswith("~/"):
    p = os.path.join(home, raw[2:])
else:
    p = raw
norm = os.path.normpath(os.path.abspath(p))
parent, base = os.path.split(norm)
print(os.path.join(os.path.realpath(parent), base) if base else os.path.realpath(norm))
PY
}

legacy_override="${ADB_SLOT_STATE_DIR:+$(normalize_state_path "$ADB_SLOT_STATE_DIR")}"
native_override="${DEVICE_SLOT_STATE_DIR:+$(normalize_state_path "$DEVICE_SLOT_STATE_DIR")}"
if [[ -n "$legacy_override" && -n "$native_override" && "$legacy_override" != "$native_override" ]]; then
  printf 'STOP: conflicting overrides ADB_SLOT_STATE_DIR=%s vs DEVICE_SLOT_STATE_DIR=%s\n' \
    "$legacy_override" "$native_override" >&2
  exit 1
fi

DEFAULT_LEGACY_ROOT="$(normalize_state_path "${HOME}/.adb-slot")"
DEFAULT_NATIVE_ROOT="$(normalize_state_path "${HOME}/.device-slot")"
BINDIR="${HOME}/.local/bin"
MANIFEST="${HOME}/.local/state/device-slot-cutover/rollback.env"

# 1. Require recorded pre-cutover manifest (never guess defaults on missing manifest)
if [[ ! -f "$MANIFEST" ]]; then
  printf 'STOP: rollback manifest %s is missing; inspect ~/.adb-slot*, ~/.device-slot*, and ~/.local/bin/adb-slot manually\n' "$MANIFEST" >&2
  exit 1
fi
# shellcheck disable=SC1090
source "$MANIFEST"

# 2. Confirm all writers are quiesced and every candidate state root is drained
writers="$(ps -eo pid=,args= | awk '
  ($2 ~ /(^|\/)adb-slot$/) ||
  ($2 ~ /(^|\/)python[0-9.]*$/ && $3 ~ /(^|\/)adb-slot$/) ||
  ($2 ~ /(^|\/)device-slot$/ && $3 ~ /^(provider|exec|devtools)$/)
')"
if [[ -n "$writers" ]]; then
  printf 'STOP: stop all device-slot and adb-slot processes before rolling back:\n%s\n' "$writers" >&2
  exit 1
fi
for root in "${UNIFIED_STATE_ROOT:-}" "$legacy_override" "$native_override" "$DEFAULT_NATIVE_ROOT" "$DEFAULT_LEGACY_ROOT"; do
  [[ -z "$root" ]] && continue
  if [[ -d "${root}/leases" ]] && [[ -n "$(find "${root}/leases" -mindepth 1 -maxdepth 1 2>/dev/null)" ]]; then
    printf 'STOP: drain active leases in %s/leases before rolling back\n' "$root" >&2
    exit 1
  fi
done

# 3. Validate the ENTIRE restore plan BEFORE mutating any symlink or directory
#    (handles both completed and interrupted/pending moves idempotently, and
#    refuses conflicts such as an unexpected real directory at a destination).
case "$PRE_LEGACY_ROOT_KIND" in
  dir)
    if [[ -n "$PRE_LEGACY_ROOT_BACKUP" && -d "$PRE_LEGACY_ROOT_BACKUP" ]]; then
      if [[ -e "$DEFAULT_LEGACY_ROOT" && ! -L "$DEFAULT_LEGACY_ROOT" ]]; then
        printf 'STOP: unexpected non-symlink entry at %s conflicts with backup %s; inspect manually\n' \
          "$DEFAULT_LEGACY_ROOT" "$PRE_LEGACY_ROOT_BACKUP" >&2
        exit 1
      fi
    elif [[ -d "$DEFAULT_LEGACY_ROOT" && ! -L "$DEFAULT_LEGACY_ROOT" ]]; then
      : # switch interrupted before legacy move; original dir still in place
    else
      printf 'STOP: recorded legacy backup %q is missing and %s is not a real directory\n' \
        "$PRE_LEGACY_ROOT_BACKUP" "$DEFAULT_LEGACY_ROOT" >&2
      exit 1
    fi
    ;;
  symlink|absent)
    if [[ -e "$DEFAULT_LEGACY_ROOT" && ! -L "$DEFAULT_LEGACY_ROOT" ]]; then
      printf 'STOP: unexpected non-symlink entry at %s prevents restoring %s state; inspect manually\n' \
        "$DEFAULT_LEGACY_ROOT" "$PRE_LEGACY_ROOT_KIND" >&2
      exit 1
    fi
    ;;
  in_place) ;;
  *)
    printf 'STOP: unrecognized PRE_LEGACY_ROOT_KIND=%q\n' "$PRE_LEGACY_ROOT_KIND" >&2
    exit 1
    ;;
esac

case "$PRE_NATIVE_ROOT_KIND" in
  dir)
    if [[ -n "$PRE_NATIVE_ROOT_BACKUP" && -d "$PRE_NATIVE_ROOT_BACKUP" ]]; then
      if [[ -e "$DEFAULT_NATIVE_ROOT" && ! -L "$DEFAULT_NATIVE_ROOT" ]]; then
        printf 'STOP: unexpected non-symlink entry at %s conflicts with backup %s; inspect manually\n' \
          "$DEFAULT_NATIVE_ROOT" "$PRE_NATIVE_ROOT_BACKUP" >&2
        exit 1
      fi
    elif [[ -d "$DEFAULT_NATIVE_ROOT" && ! -L "$DEFAULT_NATIVE_ROOT" ]]; then
      : # switch interrupted before native move; original dir still in place
    else
      printf 'STOP: recorded native backup %q is missing and %s is not a real directory\n' \
        "$PRE_NATIVE_ROOT_BACKUP" "$DEFAULT_NATIVE_ROOT" >&2
      exit 1
    fi
    ;;
  symlink|absent)
    if [[ -e "$DEFAULT_NATIVE_ROOT" && ! -L "$DEFAULT_NATIVE_ROOT" ]]; then
      printf 'STOP: unexpected non-symlink entry at %s prevents restoring %s state; inspect manually\n' \
        "$DEFAULT_NATIVE_ROOT" "$PRE_NATIVE_ROOT_KIND" >&2
      exit 1
    fi
    ;;
  unchanged) ;;
  *)
    printf 'STOP: unrecognized PRE_NATIVE_ROOT_KIND=%q\n' "$PRE_NATIVE_ROOT_KIND" >&2
    exit 1
    ;;
esac

if [[ -d "${BINDIR}/adb-slot" && ! -L "${BINDIR}/adb-slot" ]]; then
  printf 'STOP: unexpected directory at %s/adb-slot; inspect manually\n' "$BINDIR" >&2
  exit 1
fi

case "$PRE_ADB_SLOT_BIN_KIND" in
  symlink)
    check_bin_target="$PRE_ADB_SLOT_BIN_TARGET"
    if [[ "$check_bin_target" != /* ]]; then
      check_bin_target="${BINDIR}/${check_bin_target}"
    fi
    if [[ ! -e "$check_bin_target" ]]; then
      printf 'STOP: rollback target %q (resolved: %q) does not exist; restore the legacy caller first\n' \
        "$PRE_ADB_SLOT_BIN_TARGET" "$check_bin_target" >&2
      exit 1
    fi
    ;;
  file)
    if [[ -n "$PRE_ADB_SLOT_BIN_TARGET" && -f "$PRE_ADB_SLOT_BIN_TARGET" && ! -L "$PRE_ADB_SLOT_BIN_TARGET" ]]; then
      : # published complete backup exists
    elif [[ -f "${BINDIR}/adb-slot" && ! -L "${BINDIR}/adb-slot" ]]; then
      : # switch interrupted before backup publish or swap; original file still intact
    else
      printf 'STOP: recorded binary backup %q is missing\n' "$PRE_ADB_SLOT_BIN_TARGET" >&2
      exit 1
    fi
    ;;
  absent) ;;
  *)
    printf 'STOP: unrecognized PRE_ADB_SLOT_BIN_KIND=%q\n' "$PRE_ADB_SLOT_BIN_KIND" >&2
    exit 1
    ;;
esac

# 4. Apply validated restore plan
case "$PRE_LEGACY_ROOT_KIND" in
  dir)
    if [[ -n "$PRE_LEGACY_ROOT_BACKUP" && -d "$PRE_LEGACY_ROOT_BACKUP" ]]; then
      [[ -L "$DEFAULT_LEGACY_ROOT" ]] && rm "$DEFAULT_LEGACY_ROOT"
      mv "$PRE_LEGACY_ROOT_BACKUP" "$DEFAULT_LEGACY_ROOT"
    fi
    ;;
  symlink)
    ln -sfn "$PRE_LEGACY_ROOT_SYMLINK_TARGET" "$DEFAULT_LEGACY_ROOT"
    ;;
  absent)
    [[ -L "$DEFAULT_LEGACY_ROOT" ]] && rm "$DEFAULT_LEGACY_ROOT"
    ;;
  in_place) ;;
esac

case "$PRE_NATIVE_ROOT_KIND" in
  dir)
    if [[ -n "$PRE_NATIVE_ROOT_BACKUP" && -d "$PRE_NATIVE_ROOT_BACKUP" ]]; then
      [[ -L "$DEFAULT_NATIVE_ROOT" ]] && rm "$DEFAULT_NATIVE_ROOT"
      mv "$PRE_NATIVE_ROOT_BACKUP" "$DEFAULT_NATIVE_ROOT"
    fi
    ;;
  symlink)
    ln -sfn "$PRE_NATIVE_ROOT_SYMLINK_TARGET" "$DEFAULT_NATIVE_ROOT"
    ;;
  absent)
    [[ -L "$DEFAULT_NATIVE_ROOT" ]] && rm "$DEFAULT_NATIVE_ROOT"
    ;;
  unchanged) ;;
esac

case "$PRE_ADB_SLOT_BIN_KIND" in
  symlink)
    # Restore exact literal target (preserving relative symlinks cleanly)
    ln -sfn "$PRE_ADB_SLOT_BIN_TARGET" "${BINDIR}/adb-slot"
    ;;
  file)
    if [[ -n "$PRE_ADB_SLOT_BIN_TARGET" && -f "$PRE_ADB_SLOT_BIN_TARGET" && ! -L "$PRE_ADB_SLOT_BIN_TARGET" ]]; then
      mv -f "$PRE_ADB_SLOT_BIN_TARGET" "${BINDIR}/adb-slot"
    fi
    if [[ -n "$PRE_ADB_SLOT_BIN_TARGET" ]]; then
      rm -f "${PRE_ADB_SLOT_BIN_TARGET}".tmp.*
    fi
    ;;
  absent)
    rm -f "${BINDIR}/adb-slot"
    ;;
esac

rm -f "$MANIFEST"

# 5. Verify legacy CLI responds cleanly before resuming legacy callers only
ls -la "${BINDIR}/adb-slot" 2>/dev/null || true
if command -v adb-slot >/dev/null 2>&1; then
  adb-slot version
fi
```

After rolling back, do **not** run `device-slot` concurrently with legacy Python `adb-slot` on the same devices (two separate writers cannot share mutual exclusion). If you committed the caller edits from Section 4, revert the cutover commit in each caller repository before running the rollback script above.

---

## 4. Update callers

Apply these edits after Step 2's mutual-exclusion check passes. Identify all scripts, documentation, skills, and shell permissions that refer to the bundled Python `tools/adb-slot`.

### 4.1 Legacy plugin or script repository

Replace references to the bundled `tools/adb-slot` with `adb-slot` on `PATH`, including both acquisition and cleanup. Check that `command -v adb-slot` resolves to the compatibility symlink from Step 2. Once callers have migrated, the operator can remove the superseded script and its tests. The Go parity tests cover the legacy contract.

Limit shell auto-approval to the exact `adb-slot` subcommands `ls`, `lease`, `renew`, `release`, `schema`, and `version`. Require separate approval for `adb-slot exec`, `device-slot exec`, `device-slot provider`, `device-slot broker`, `device-slot auth`, and destructive ADB operations such as uninstalling, clearing app data, and deleting files.

```bash
slot_env="$(adb-slot lease --export-env)" || exit "$?"
eval "$slot_env" || exit "$?"
trap 'adb-slot release' EXIT
# Pass -s "$ANDROID_SERIAL" to device commands during the lease.
```

Run the caller repository's normal checks, including shell syntax checks for edited scripts.

### 4.2 Application build and test repository

Update the repository's device-test instructions to call `device-slot`. After retrieving the APK from your build system, use a one-shot lease for the install:

```bash
device-slot ls --platform android
device-slot exec --platform android -- adb install -r ./downloads/example-app.apk
```

For multiple calls that use the same device, acquire `device-slot lease --platform android --export-env`, evaluate its shell exports, and pass `-s "$ANDROID_SERIAL"` to each ADB call. Release the lease using `device-slot release` in the shell that holds the lease environment. Pass the selected serial explicitly between tools because lease state survives across shells while shell exports do not.

Use an APK signed with the same key as the installed app for in-place updates. If ADB returns `INSTALL_FAILED_UPDATE_INCOMPATIBLE`, retrieve a build with matching signing credentials or coordinate with the device owner before removing the installed package.
