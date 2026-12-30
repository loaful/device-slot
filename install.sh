#!/bin/sh
# One-line installer for device-slot (macOS, Linux, and Windows WSL2).
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- --version v2.3.0
#
# At a terminal it asks whether to install the agent skill, and for the URL of
# your team's relay broker. Without a terminal, or with --no-input, it asks
# nothing and installs the binary only (skipping ~/.agents/skills and
# ~/.claude/skills) unless --install-skill or --skill-dir is passed.
#
# Environment overrides:
#   DEVICE_SLOT_VERSION        Release tag to install (e.g. v2.3.0); default: latest
#   DEVICE_SLOT_INSTALL_DIR    Install directory; default: $HOME/.local/bin
#   DEVICE_SLOT_SKILL_DIR      Optional custom directory passed to `device-slot skill install --dir`
#   DEVICE_SLOT_INSTALL_SKILL  Set to 1 to install the agent skill without prompting (including with --no-input)
#   DEVICE_SLOT_NO_SKILL       Set to 1 to skip `device-slot skill install`
#   DEVICE_SLOT_NO_MODIFY_PATH Set to 1 to skip updating shell rc files
#   DEVICE_SLOT_REPO           GitHub owner/repo; default: loaful/device-slot
#   DEVICE_SLOT_RELEASES_BASE  Releases origin; default: https://github.com

set -eu

DEFAULT_REPO="loaful/device-slot"
DEFAULT_RELEASES_BASE="https://github.com"
INSTALLER_MARKER="# Added by device-slot installer"

TMP_DIR=""
STAGED_BIN=""

say() {
  printf '%s\n' "$*"
}

warn() {
  printf 'warning: %s\n' "$*" >&2
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

cleanup() {
  if [ -n "${STAGED_BIN:-}" ] && [ -e "$STAGED_BIN" ]; then
    rm -f "$STAGED_BIN"
  fi
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}

trap cleanup EXIT
trap 'cleanup; exit 129' HUP
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

usage() {
  cat <<'EOF'
Install device-slot from GitHub Releases and add it to PATH. At a terminal it also asks
whether to install the agent skill and save your team's relay broker URL; without a
terminal or with --no-input it installs the binary only unless --install-skill,
--skill-dir, or --broker is passed.

Usage:
  install.sh [options]
  curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh
  curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh -s -- [options]

Options:
  --version <vX.Y.Z>   Install a specific release tag (default: latest)
  --dir <path>         Install directory for device-slot (default: ~/.local/bin)
  --install-skill      Install the agent skill (even with --no-input or without a terminal)
  --skill-dir <path>   Custom skills directory for `device-slot skill install --dir`
  --no-skill           Skip running `device-slot skill install`
  --broker <url>       Save this relay broker URL with `device-slot lend setup --broker`
  --no-input           Ask nothing, even at a terminal (binary-only unless --install-skill or --skill-dir is set)
  --no-modify-path     Do not edit shell profile files to add the install directory to PATH
  -h, --help           Show this help and exit

Environment variables:
  DEVICE_SLOT_VERSION, DEVICE_SLOT_INSTALL_DIR, DEVICE_SLOT_SKILL_DIR,
  DEVICE_SLOT_INSTALL_SKILL, DEVICE_SLOT_NO_SKILL, DEVICE_SLOT_NO_MODIFY_PATH,
  DEVICE_SLOT_REPO, DEVICE_SLOT_RELEASES_BASE

Windows note:
  device-slot currently ships binaries for Linux (including WSL2) and macOS.
  On Windows, run this installer inside WSL2, or from PowerShell:
    wsl -- sh -c "curl -fsSL https://raw.githubusercontent.com/loaful/device-slot/main/install.sh | sh"
EOF
}

is_truthy() {
  case "${1:-}" in
    1|true|TRUE|yes|YES|on|ON) return 0 ;;
    *) return 1 ;;
  esac
}

# can_ask succeeds when a person can answer. Under `curl | sh` stdin is this
# script, so questions use /dev/tty; when stdout and stderr both go elsewhere
# (an agent, a CI job) nobody would see them.
can_ask() {
  [ "$NO_INPUT" = "0" ] || return 1
  [ -t 1 ] || [ -t 2 ] || return 1
  (: </dev/tty >/dev/tty) 2>/dev/null
}

tell() {
  printf '%s\n' "$*" >/dev/tty
}

# ask <question> puts the typed line in ANSWER. It fails when the person ends
# the input (Ctrl-D) or interrupts it. An interrupt kills only the subshell
# when the caller has a trap for it, so the subshell drops that trap before the
# question appears.
ask() {
  if ! ANSWER="$(
    trap - INT
    printf '%s' "$1" >/dev/tty
    read -r _line </dev/tty && printf '%s' "$_line"
  )"; then
    ANSWER=""
    tell ""
    return 1
  fi
}

# json_strings <json> <key> prints each string value of key on its own line.
json_strings() {
  printf '%s\n' "$1" | awk -v key="$2" '
    {
      s = $0
      while (match(s, "\"" key "\":\"([^\"\\\\]|\\\\.)*\"")) {
        v = substr(s, RSTART + length(key) + 4, RLENGTH - length(key) - 5)
        gsub(/\\"/, "\"", v)
        print v
        s = substr(s, RSTART + RLENGTH)
      }
    }
  '
}

require_no_ctrl() {
  _val="$1"
  _label="$2"
  if [ -z "$_val" ]; then
    die "$_label must not be empty"
  fi
  if printf '%s' "$_val" | LC_ALL=C grep -q '[[:cntrl:]]'; then
    die "$_label contains control characters"
  fi
}

validate_repo() {
  require_no_ctrl "$1" "DEVICE_SLOT_REPO"
  if ! printf '%s\n' "$1" | LC_ALL=C grep -Eq '^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$'; then
    die "invalid repository '$1' (expected owner/repo)"
  fi
}

normalize_version() {
  _raw="$1"
  require_no_ctrl "$_raw" "version"
  if printf '%s\n' "$_raw" | LC_ALL=C grep -Eq '^[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}$'; then
    _raw="v$_raw"
  fi
  if ! printf '%s\n' "$_raw" | LC_ALL=C grep -Eq '^v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}$'; then
    die "invalid version '$1' (expected vX.Y.Z, e.g. v2.3.0)"
  fi
  VERSION="$_raw"
}

validate_releases_base() {
  _base="$1"
  require_no_ctrl "$_base" "DEVICE_SLOT_RELEASES_BASE"
  case "$_base" in
    https://*)
      HTTPS_ONLY=1
      ;;
    http://*)
      HTTPS_ONLY=0
      ;;
    *)
      die "DEVICE_SLOT_RELEASES_BASE must start with https:// or http://"
      ;;
  esac
  if printf '%s' "$_base" | LC_ALL=C grep -q '[[:space:]]'; then
    die "DEVICE_SLOT_RELEASES_BASE must not contain whitespace"
  fi
  RELEASES_BASE="${_base%/}"
}

detect_platform() {
  UNAME_S="$(uname -s 2>/dev/null || printf 'unknown')"
  UNAME_M="$(uname -m 2>/dev/null || printf 'unknown')"
  IS_WSL=0

  case "$UNAME_S" in
    Linux)
      OS="linux"
      if [ -n "${WSL_DISTRO_NAME:-}" ] || [ -n "${WSL_INTEROP:-}" ]; then
        IS_WSL=1
      elif [ -r /proc/version ] && grep -qiE '(microsoft|wsl)' /proc/version 2>/dev/null; then
        IS_WSL=1
      fi
      ;;
    Darwin)
      OS="darwin"
      ;;
    MINGW*|MSYS*|CYGWIN*|Windows_NT)
      cat >&2 <<EOF
error: native Windows ($UNAME_S) is not supported yet; device-slot releases binaries for Linux (including WSL2) and macOS only.

On Windows, install inside WSL2 instead:
  1. If WSL2 is not installed yet, run in PowerShell (as Administrator):
       wsl --install
  2. Open your WSL terminal (for example Ubuntu) and run:
       curl -fsSL https://raw.githubusercontent.com/$REPO/main/install.sh | sh
     Or run directly from PowerShell:
       wsl -- sh -c "curl -fsSL https://raw.githubusercontent.com/$REPO/main/install.sh | sh"
EOF
      exit 1
      ;;
    *)
      die "unsupported operating system '$UNAME_S' (supported: Linux/WSL2, macOS)"
      ;;
  esac

  case "$UNAME_M" in
    x86_64|amd64)
      ARCH="amd64"
      if [ "$OS" = "darwin" ] && command -v sysctl >/dev/null 2>&1; then
        if [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || printf '0')" = "1" ]; then
          ARCH="arm64"
        fi
      fi
      ;;
    aarch64|arm64)
      ARCH="arm64"
      ;;
    *)
      die "unsupported CPU architecture '$UNAME_M' (supported: amd64/x86_64, arm64/aarch64)"
      ;;
  esac
}

detect_tools() {
  if command -v curl >/dev/null 2>&1; then
    DOWNLOADER="curl"
  elif command -v wget >/dev/null 2>&1; then
    DOWNLOADER="wget"
    WGET_HTTPS_ONLY=0
    if wget --help 2>&1 | grep -q -- '--https-only'; then
      WGET_HTTPS_ONLY=1
    fi
  else
    die "curl or wget is required to download device-slot"
  fi

  if ! command -v tar >/dev/null 2>&1; then
    die "tar is required to extract device-slot"
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    SHA256_TOOL="sha256sum"
  elif command -v shasum >/dev/null 2>&1; then
    SHA256_TOOL="shasum"
  elif command -v openssl >/dev/null 2>&1; then
    SHA256_TOOL="openssl"
  else
    die "sha256sum, shasum, or openssl is required to verify SHA256SUMS"
  fi
}

compute_sha256() {
  _file="$1"
  case "$SHA256_TOOL" in
    sha256sum)
      sha256sum "$_file" | awk '{print tolower($1)}'
      ;;
    shasum)
      shasum -a 256 "$_file" | awk '{print tolower($1)}'
      ;;
    openssl)
      openssl dgst -sha256 "$_file" | awk '{print tolower($NF)}'
      ;;
    *)
      die "no SHA-256 tool available"
      ;;
  esac
}

download_file() {
  _url="$1"
  _dst="$2"
  if [ "$DOWNLOADER" = "curl" ]; then
    if [ "$HTTPS_ONLY" = "1" ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' --tlsv1.2 --connect-timeout 30 -o "$_dst" "$_url" \
        || die "failed to download $_url"
    else
      curl -fsSL --connect-timeout 30 -o "$_dst" "$_url" \
        || die "failed to download $_url"
    fi
  else
    if [ "$HTTPS_ONLY" = "1" ] && [ "$WGET_HTTPS_ONLY" = "1" ]; then
      wget -q --https-only -T 30 -O "$_dst" "$_url" \
        || die "failed to download $_url"
    else
      wget -q -T 30 -O "$_dst" "$_url" \
        || die "failed to download $_url"
    fi
  fi
}

resolve_latest_version() {
  _latest_url="${RELEASES_URL}/latest"
  _headers_file="${TMP_DIR}/latest.headers"

  if [ "$DOWNLOADER" = "curl" ]; then
    if [ "$HTTPS_ONLY" = "1" ]; then
      curl -sS --proto '=https' --tlsv1.2 --connect-timeout 30 -D "$_headers_file" -o /dev/null "$_latest_url" \
        || die "failed to query latest release at $_latest_url"
    else
      curl -sS --connect-timeout 30 -D "$_headers_file" -o /dev/null "$_latest_url" \
        || die "failed to query latest release at $_latest_url"
    fi
  else
    if [ "$HTTPS_ONLY" = "1" ] && [ "$WGET_HTTPS_ONLY" = "1" ]; then
      wget --https-only -T 30 --max-redirect=0 --server-response -O /dev/null "$_latest_url" >"$_headers_file" 2>&1 || true
    else
      wget -T 30 --max-redirect=0 --server-response -O /dev/null "$_latest_url" >"$_headers_file" 2>&1 || true
    fi
  fi

  _loc="$(awk '
    {
      line = $0
      sub(/\r$/, "", line)
      if (tolower(line) ~ /^[ \t]*location:[ \t]*/) {
        sub(/^[ \t]*[Ll][Oo][Cc][Aa][Tt][Ii][Oo][Nn]:[ \t]*/, "", line)
        sub(/[ \t]+$/, "", line)
        loc = line
      }
    }
    END { print loc }
  ' "$_headers_file")"

  if [ -z "$_loc" ]; then
    _status="$(awk '/^HTTP\// { sub(/\r$/, ""); s = $0 } END { print s }' "$_headers_file")"
    if [ -n "$_status" ]; then
      die "GET $_latest_url returned '$_status' without a Location redirect to the latest release tag"
    fi
    die "GET $_latest_url did not return a Location redirect to the latest release tag"
  fi
  if [ "$HTTPS_ONLY" = "1" ]; then
    case "$_loc" in
      http://*)
        die "refusing redirect from https to insecure URL: $_loc"
        ;;
    esac
  fi

  _prefix="/${REPO}/releases/tag/"
  case "$_loc" in
    *"${_prefix}"*)
      _tag="${_loc#*"${_prefix}"}"
      ;;
    *)
      die "GET $_latest_url redirected to unexpected location '$_loc'"
      ;;
  esac

  if ! printf '%s\n' "$_tag" | LC_ALL=C grep -Eq '^v[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}$'; then
    die "latest release redirect yielded unexpected tag '$_tag'"
  fi
  VERSION="$_tag"
}

verify_sha256() {
  _sums="$1"
  _asset="$2"
  _tarball="$3"

  _expected="$(awk -v asset="$_asset" '
    NF == 2 {
      name = $2
      sub(/^\*/, "", name)
      if (name == asset) {
        d = tolower($1)
        if (length(d) != 64 || d !~ /^[0-9a-f]+$/) {
          print "MALFORMED"
          exit 0
        }
        if (found != "" && found != d) {
          print "CONFLICT"
          exit 0
        }
        found = d
      }
    }
    END { print found }
  ' "$_sums")"

  case "$_expected" in
    "")
      die "SHA256SUMS has no entry for $_asset (no published build for ${OS}/${ARCH}?)"
      ;;
    MALFORMED)
      die "SHA256SUMS lists a malformed digest for $_asset"
      ;;
    CONFLICT)
      die "SHA256SUMS lists conflicting digests for $_asset"
      ;;
  esac

  _actual="$(compute_sha256 "$_tarball")"
  if [ "$_actual" != "$_expected" ]; then
    die "SHA-256 mismatch for $_asset (got $_actual, want $_expected); nothing was installed"
  fi
}

verify_tarball() {
  _tarball="$1"
  _pkg="$2"
  _listing="${TMP_DIR}/tar.list"

  tar -tzf "$_tarball" >"$_listing" 2>/dev/null \
    || die "failed to inspect release archive $_tarball"

  _check="$(awk -v pkg="$_pkg" '
    {
      entry = $0
      sub(/\r$/, "", entry)
      if (entry == "" || substr(entry, 1, 1) == "/" || index(entry, "\\") > 0) {
        print "UNSAFE:" entry
        exit 0
      }
      n = split(entry, parts, "/")
      for (i = 1; i <= n; i++) {
        if (parts[i] == "..") {
          print "UNSAFE:" entry
          exit 0
        }
      }
      clean = entry
      sub(/\/+$/, "", clean)
      if (clean != pkg && index(entry, pkg "/") != 1) {
        print "UNSAFE:" entry
        exit 0
      }
      if (entry == pkg "/device-slot") {
        found++
      }
    }
    END {
      if (found == 1) {
        print "OK"
      } else if (found > 1) {
        print "DUP"
      } else {
        print "MISSING"
      }
    }
  ' "$_listing")"

  case "$_check" in
    OK) ;;
    MISSING)
      die "release archive does not contain ${_pkg}/device-slot"
      ;;
    DUP)
      die "release archive contains ${_pkg}/device-slot more than once"
      ;;
    UNSAFE:*)
      die "refusing unsafe archive entry '${_check#UNSAFE:}'"
      ;;
    *)
      die "failed to validate release archive entries"
      ;;
  esac
}

install_binary() {
  _tarball="$1"
  _pkg="$2"
  _extract_dir="${TMP_DIR}/extract"
  mkdir -p "$_extract_dir"

  tar -xzf "$_tarball" -C "$_extract_dir" "${_pkg}/device-slot" \
    || die "failed to extract ${_pkg}/device-slot"

  _extracted="${_extract_dir}/${_pkg}/device-slot"
  if [ -L "${_extract_dir}/${_pkg}" ] || [ ! -f "$_extracted" ] || [ -L "$_extracted" ] || [ ! -s "$_extracted" ]; then
    die "extracted ${_pkg}/device-slot is missing, empty, or not a regular file"
  fi

  if [ -e "$INSTALL_DIR" ] && [ ! -d "$INSTALL_DIR" ]; then
    die "install path '$INSTALL_DIR' exists and is not a directory"
  fi
  mkdir -p "$INSTALL_DIR" || die "failed to create install directory '$INSTALL_DIR'"
  INSTALL_DIR="$(cd "$INSTALL_DIR" && pwd)"

  TARGET_BIN="${INSTALL_DIR}/device-slot"
  if [ -d "$TARGET_BIN" ]; then
    die "refusing to overwrite directory '$TARGET_BIN'"
  fi
  if [ ! -w "$INSTALL_DIR" ]; then
    die "install directory '$INSTALL_DIR' is not writable (pass --dir <path> to pick another directory)"
  fi

  STAGED_BIN="${INSTALL_DIR}/.device-slot.tmp.$$"
  cp "$_extracted" "$STAGED_BIN" || die "failed to stage binary in '$INSTALL_DIR'"
  chmod 0755 "$STAGED_BIN" || die "failed to mark '$STAGED_BIN' executable"

  if ! VER_JSON="$("$STAGED_BIN" version --json 2>&1)"; then
    die "downloaded binary failed smoke check ($VER_JSON); existing binary was not modified"
  fi

  mv -f "$STAGED_BIN" "$TARGET_BIN" || die "failed to move '$STAGED_BIN' into '$TARGET_BIN'"
  STAGED_BIN=""
}

in_path() {
  case ":${PATH:-}:" in
    *":$1:"*) return 0 ;;
    *) return 1 ;;
  esac
}

shell_quote_single() {
  printf '%s' "$1" | sed "s/'/'\\\\''/g"
}

rc_has_path_entry() {
  _rc="$1"
  _raw="$2"
  _home_expr="$3"
  _kind="$4"

  if [ ! -f "$_rc" ]; then
    return 1
  fi

  _quoted="$(shell_quote_single "$_raw")"

  if [ "$_kind" = "fish" ]; then
    awk -v raw="$_raw" -v quoted="$_quoted" -v home_expr="$_home_expr" '
      /^[ \t]*#/ { next }
      (/fish_add_path/ || /PATH/) && (index($0, raw) > 0 || index($0, quoted) > 0 || (home_expr != "" && index($0, home_expr) > 0)) {
        found = 1
        exit 0
      }
      END { exit (found ? 0 : 1) }
    ' "$_rc"
  else
    awk -v raw="$_raw" -v quoted="$_quoted" -v home_expr="$_home_expr" '
      /^[ \t]*#/ { next }
      /PATH/ && (index($0, raw) > 0 || index($0, quoted) > 0 || (home_expr != "" && index($0, home_expr) > 0)) {
        found = 1
        exit 0
      }
      END { exit (found ? 0 : 1) }
    ' "$_rc"
  fi
}

append_posix_path_block() {
  _rc="$1"
  _dir="$2"
  _home_expr="$3"

  if rc_has_path_entry "$_rc" "$_dir" "$_home_expr" "posix"; then
    return 1
  fi

  mkdir -p "$(dirname "$_rc")"
  if [ -s "$_rc" ] && [ -n "$(tail -c 1 "$_rc" 2>/dev/null)" ]; then
    printf '\n' >>"$_rc"
  fi

  if [ -n "$_home_expr" ]; then
    cat >>"$_rc" <<EOF

$INSTALLER_MARKER
case ":\$PATH:" in
  *:"$_home_expr":*) ;;
  *) export PATH="$_home_expr:\$PATH" ;;
esac
EOF
  else
    _q="$(shell_quote_single "$_dir")"
    cat >>"$_rc" <<EOF

$INSTALLER_MARKER
case ":\$PATH:" in
  *:'$_q':*) ;;
  *) export PATH='$_q':"\$PATH" ;;
esac
EOF
  fi
  return 0
}

append_fish_path_block() {
  _rc="$1"
  _dir="$2"
  _home_expr="$3"

  if rc_has_path_entry "$_rc" "$_dir" "$_home_expr" "fish"; then
    return 1
  fi

  mkdir -p "$(dirname "$_rc")"
  if [ -s "$_rc" ] && [ -n "$(tail -c 1 "$_rc" 2>/dev/null)" ]; then
    printf '\n' >>"$_rc"
  fi

  if [ -n "$_home_expr" ]; then
    cat >>"$_rc" <<EOF

$INSTALLER_MARKER
fish_add_path -m "$_home_expr"
EOF
  else
    _q="$(shell_quote_single "$_dir")"
    cat >>"$_rc" <<EOF

$INSTALLER_MARKER
fish_add_path -m '$_q'
EOF
  fi
  return 0
}

add_rc_candidate() {
  _cand="$1"
  case "
$RC_CANDIDATES
" in
    *"
$_cand
"*) return 0 ;;
  esac
  if [ -z "$RC_CANDIDATES" ]; then
    RC_CANDIDATES="$_cand"
  else
    RC_CANDIDATES="${RC_CANDIDATES}
${_cand}"
  fi
}

configure_path() {
  PATH_ALREADY_SET=0
  MODIFIED_RCS=""
  SHELL_NAME="$(basename "${SHELL:-sh}")"

  HOME_EXPR=""
  if [ -n "${HOME:-}" ]; then
    _home_clean="${HOME%/}"
    if [ "$INSTALL_DIR" = "${_home_clean}/.local/bin" ]; then
      HOME_EXPR="\$HOME/.local/bin"
    fi
  fi

  if in_path "$INSTALL_DIR"; then
    PATH_ALREADY_SET=1
    return 0
  fi

  if [ "$NO_MODIFY_PATH" = "1" ]; then
    return 0
  fi

  if [ -z "${HOME:-}" ]; then
    warn "HOME is unset; skipping shell profile updates"
    return 0
  fi

  RC_CANDIDATES=""
  if [ "$SHELL_NAME" = "zsh" ] || [ -f "${HOME}/.zshrc" ]; then
    add_rc_candidate "${HOME}/.zshrc"
  fi
  if [ "$SHELL_NAME" = "bash" ] || [ -f "${HOME}/.bashrc" ]; then
    add_rc_candidate "${HOME}/.bashrc"
  fi
  if [ "$SHELL_NAME" = "bash" ] && [ "$OS" = "darwin" ]; then
    add_rc_candidate "${HOME}/.bash_profile"
  fi
  if [ -f "${HOME}/.profile" ] && [ "$SHELL_NAME" != "zsh" ] && [ "$SHELL_NAME" != "fish" ]; then
    add_rc_candidate "${HOME}/.profile"
  fi
  if [ -z "$RC_CANDIDATES" ] && [ "$SHELL_NAME" != "fish" ]; then
    add_rc_candidate "${HOME}/.profile"
  fi

  if [ -n "$RC_CANDIDATES" ]; then
    _old_ifs="$IFS"
    IFS='
'
    for _rc in $RC_CANDIDATES; do
      [ -n "$_rc" ] || continue
      if append_posix_path_block "$_rc" "$INSTALL_DIR" "$HOME_EXPR"; then
        if [ -z "$MODIFIED_RCS" ]; then
          MODIFIED_RCS="$_rc"
        else
          MODIFIED_RCS="${MODIFIED_RCS}, ${_rc}"
        fi
      fi
    done
    IFS="$_old_ifs"
  fi

  _fish_rc="${HOME}/.config/fish/config.fish"
  if [ "$SHELL_NAME" = "fish" ] || [ -f "$_fish_rc" ]; then
    if append_fish_path_block "$_fish_rc" "$INSTALL_DIR" "$HOME_EXPR"; then
      if [ -z "$MODIFIED_RCS" ]; then
        MODIFIED_RCS="$_fish_rc"
      else
        MODIFIED_RCS="${MODIFIED_RCS}, ${_fish_rc}"
      fi
    fi
  fi
}

skill_present() {
  _paths="$(json_strings "$("$TARGET_BIN" skill install --dry-run --json 2>/dev/null </dev/null)" path)"
  while IFS= read -r _path; do
    if [ -n "$_path" ] && [ -f "$_path" ]; then
      return 0
    fi
  done <<EOF
$_paths
EOF
  return 1
}

# want_skill decides whether to install the skill:
# - --no-skill always skips.
# - --install-skill or --skill-dir always installs without prompting.
# - Non-interactive runs (no terminal or --no-input) default to binary-only so
#   automated installs never touch ~/.agents/skills or ~/.claude/skills
#   unexpectedly.
# - At an interactive terminal, an already-installed skill is updated without
#   asking so it keeps matching the binary; otherwise prompt [Y/n].
want_skill() {
  if [ "$NO_SKILL" = "1" ]; then
    SKILL_SUMMARY="skipped (--no-skill)"
    return 1
  fi
  if [ "$INSTALL_SKILL" = "1" ] || [ -n "$SKILL_DIR" ]; then
    return 0
  fi
  if ! can_ask; then
    if [ "$NO_INPUT" = "1" ]; then
      SKILL_SUMMARY="skipped (--no-input binary-only default; pass --install-skill or run: device-slot skill install)"
    else
      SKILL_SUMMARY="skipped (non-interactive binary-only default; pass --install-skill or run: device-slot skill install)"
    fi
    return 1
  fi
  if skill_present; then
    return 0
  fi
  while ask "Install the device-slot skill for coding agents? [Y/n] "; do
    case "$ANSWER" in
      ""|[Yy]|[Yy][Ee][Ss]) return 0 ;;
      [Nn]|[Nn][Oo])
        SKILL_SUMMARY="skipped (to install it later, run: device-slot skill install)"
        return 1
        ;;
    esac
    tell "Please answer y or n."
  done
  return 0
}

install_skill() {
  SKILL_SUMMARY=""
  SKILL_NEXT_ACTION=""

  want_skill || return 0

  _skill_err_file="${TMP_DIR}/skill.err"
  if [ -n "$SKILL_DIR" ]; then
    if ! _skill_json="$("$TARGET_BIN" skill install --dir "$SKILL_DIR" --json 2>"$_skill_err_file")"; then
      _skill_err="$(cat "$_skill_err_file" 2>/dev/null || true)"
      die "device-slot was installed to $TARGET_BIN, but 'device-slot skill install --dir $SKILL_DIR' failed: ${_skill_err:-$_skill_json}"
    fi
  else
    if ! _skill_json="$("$TARGET_BIN" skill install --json 2>"$_skill_err_file")"; then
      _skill_err="$(cat "$_skill_err_file" 2>/dev/null || true)"
      die "device-slot was installed to $TARGET_BIN, but 'device-slot skill install' failed: ${_skill_err:-$_skill_json}"
    fi
  fi

  SKILL_SUMMARY="$(printf '%s\n' "$_skill_json" | awk '
    {
      s = $0
      out = ""
      while (match(s, /"path":"[^"]*"/)) {
        p = substr(s, RSTART + 8, RLENGTH - 9)
        rest = substr(s, RSTART + RLENGTH)
        st = ""
        if (match(rest, /"status":"[^"]*"/)) {
          st = substr(rest, RSTART + 10, RLENGTH - 11)
        }
        entry = (st != "" ? p " (" st ")" : p)
        out = (out == "" ? entry : out ", " entry)
        s = rest
      }
      print out
    }
  ')"

  SKILL_NEXT_ACTION="$(json_strings "$_skill_json" next_action)"

  if [ -z "$SKILL_SUMMARY" ]; then
    SKILL_SUMMARY="installed"
  fi
}

broker_saved() {
  _config="${DEVICE_SLOT_STATE_DIR:-${HOME:-}/.device-slot}/lend/config.json"
  [ -f "$_config" ] && tr -d '[:space:]' <"$_config" | grep -q '"brokers":\["'
}

# save_broker <url> has device-slot check and save the URL. On failure
# BROKER_ERROR says why, and status 2 means the URL itself was refused.
save_broker() {
  _rc=0
  _err_file="${TMP_DIR}/broker.err"
  _json="$("$TARGET_BIN" lend setup --broker "$1" --json 2>"$_err_file" </dev/null)" || _rc=$?
  if [ "$_rc" = "0" ]; then
    return 0
  fi
  BROKER_ERROR="$(json_strings "$_json" message)"
  if [ -z "$BROKER_ERROR" ]; then
    BROKER_ERROR="$(cat "$_err_file" 2>/dev/null || true)"
  fi
  case "$_json" in
    *'"changed":true'*)
      # The URL is saved before the macOS app that opens lend links is built.
      warn "the broker is saved, but 'device-slot lend setup' did not finish: ${BROKER_ERROR}"
      return 0
      ;;
  esac
  return "$_rc"
}

# ask_broker asks until a URL is saved or the person gives up: an empty line,
# Ctrl-D, or Ctrl-C, none of which fails the install.
ask_broker() {
  tell ""
  tell "device-slot reaches remote devices through your team's relay broker."
  if [ "$OS" = "darwin" ]; then
    tell "Saving its URL also installs ~/Applications/device-slot Approver.app, which opens lend links."
  fi
  while ask "Broker URL (press Enter to skip): " && [ -n "$ANSWER" ]; do
    _status=0
    save_broker "$ANSWER" || _status=$?
    case "$_status" in
      0) return 0 ;;
      2) tell "Not saved: ${BROKER_ERROR}" ;;
      *)
        warn "the broker was not saved: ${BROKER_ERROR:-interrupted}"
        return 1
        ;;
    esac
  done
  return 1
}

# setup_broker is the last step, so that giving up on it leaves a finished
# install.
setup_broker() {
  _command="device-slot lend setup --broker <url>"
  if [ -n "$BROKER" ]; then
    save_broker "$BROKER" \
      || die "device-slot was installed to $TARGET_BIN, but the broker was not saved: ${BROKER_ERROR}"
    say "Broker: saved"
    return 0
  fi
  if broker_saved; then
    say "Broker: already saved (to add another, run: ${_command})"
    return 0
  fi
  if can_ask; then
    _saved=1
    trap : INT
    ask_broker || _saved=0
    trap 'cleanup; exit 130' INT
    if [ "$_saved" = "1" ]; then
      say "Broker: saved"
      return 0
    fi
  fi
  say "Broker: none saved. To save your team's relay broker, run: ${_command}"
}

main() {
  REPO="${DEVICE_SLOT_REPO:-$DEFAULT_REPO}"
  RELEASES_BASE="${DEVICE_SLOT_RELEASES_BASE:-$DEFAULT_RELEASES_BASE}"
  VERSION="${DEVICE_SLOT_VERSION:-}"
  INSTALL_DIR="${DEVICE_SLOT_INSTALL_DIR:-}"
  SKILL_DIR="${DEVICE_SLOT_SKILL_DIR:-}"
  BROKER=""
  INSTALL_SKILL=0
  NO_SKILL=0
  NO_MODIFY_PATH=0
  NO_INPUT=0

  if is_truthy "${DEVICE_SLOT_INSTALL_SKILL:-0}"; then
    INSTALL_SKILL=1
  fi
  if is_truthy "${DEVICE_SLOT_NO_SKILL:-0}"; then
    NO_SKILL=1
  fi
  if is_truthy "${DEVICE_SLOT_NO_MODIFY_PATH:-0}"; then
    NO_MODIFY_PATH=1
  fi

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --version)
        [ "$#" -ge 2 ] || die "--version requires a value"
        VERSION="$2"
        shift 2
        ;;
      --version=*)
        VERSION="${1#--version=}"
        shift
        ;;
      --dir)
        [ "$#" -ge 2 ] || die "--dir requires a value"
        INSTALL_DIR="$2"
        shift 2
        ;;
      --dir=*)
        INSTALL_DIR="${1#--dir=}"
        shift
        ;;
      --install-skill)
        INSTALL_SKILL=1
        shift
        ;;
      --skill-dir)
        [ "$#" -ge 2 ] || die "--skill-dir requires a value"
        SKILL_DIR="$2"
        shift 2
        ;;
      --skill-dir=*)
        SKILL_DIR="${1#--skill-dir=}"
        shift
        ;;
      --no-skill)
        NO_SKILL=1
        shift
        ;;
      --broker)
        [ "$#" -ge 2 ] || die "--broker requires a value"
        BROKER="$2"
        require_no_ctrl "$BROKER" "broker URL"
        shift 2
        ;;
      --broker=*)
        BROKER="${1#--broker=}"
        require_no_ctrl "$BROKER" "broker URL"
        shift
        ;;
      --no-input)
        NO_INPUT=1
        shift
        ;;
      --no-modify-path)
        NO_MODIFY_PATH=1
        shift
        ;;
      -h|--help)
        usage
        exit 0
        ;;
      *)
        die "unknown option '$1' (run with --help for usage)"
        ;;
    esac
  done

  validate_repo "$REPO"
  validate_releases_base "$RELEASES_BASE"
  RELEASES_URL="${RELEASES_BASE}/${REPO}/releases"

  if [ "$NO_SKILL" = "1" ] && [ "$INSTALL_SKILL" = "1" ]; then
    die "--no-skill and --install-skill cannot be used together"
  fi

  if [ -z "$INSTALL_DIR" ]; then
    if [ -z "${HOME:-}" ]; then
      die "HOME is unset; pass --dir <path> or set DEVICE_SLOT_INSTALL_DIR"
    fi
    INSTALL_DIR="${HOME%/}/.local/bin"
  fi
  require_no_ctrl "$INSTALL_DIR" "install directory"
  if [ "$INSTALL_DIR" = "/" ]; then
    die "refusing unsafe install directory '/'"
  fi
  if [ -n "$SKILL_DIR" ]; then
    require_no_ctrl "$SKILL_DIR" "skill directory"
  fi
  if [ -n "$VERSION" ]; then
    normalize_version "$VERSION"
  fi

  detect_platform
  detect_tools

  _tmp_base="${TMPDIR:-/tmp}"
  _tmp_base="${_tmp_base%/}"
  TMP_DIR="$(mktemp -d "${_tmp_base}/device-slot-install.XXXXXX")"
  chmod 0700 "$TMP_DIR"

  if [ -z "$VERSION" ]; then
    say "Resolving latest device-slot release..."
    resolve_latest_version
  fi

  PKG="device-slot_${VERSION}_${OS}_${ARCH}"
  ASSET="${PKG}.tar.gz"
  SUMS_FILE="${TMP_DIR}/SHA256SUMS"
  TARBALL="${TMP_DIR}/${ASSET}"

  if [ "$IS_WSL" = "1" ]; then
    say "Installing device-slot ${VERSION} for WSL (${OS}/${ARCH})..."
  else
    say "Installing device-slot ${VERSION} for ${OS}/${ARCH}..."
  fi

  download_file "${RELEASES_URL}/download/${VERSION}/SHA256SUMS" "$SUMS_FILE"
  download_file "${RELEASES_URL}/download/${VERSION}/${ASSET}" "$TARBALL"

  verify_sha256 "$SUMS_FILE" "$ASSET" "$TARBALL"
  verify_tarball "$TARBALL" "$PKG"
  install_binary "$TARBALL" "$PKG"
  configure_path
  install_skill

  say ""
  say "Installed device-slot ${VERSION} to ${TARGET_BIN}"
  say "Skill: ${SKILL_SUMMARY}"
  if [ -n "$SKILL_NEXT_ACTION" ]; then
    say "Next step to enable skill: ${SKILL_NEXT_ACTION}"
  fi

  if [ "$PATH_ALREADY_SET" = "1" ]; then
    say "PATH: ${INSTALL_DIR} is already on PATH"
  elif [ -n "$MODIFIED_RCS" ]; then
    say "PATH: added ${INSTALL_DIR} to ${MODIFIED_RCS}"
  elif [ "$NO_MODIFY_PATH" = "1" ]; then
    say "PATH: skipped (--no-modify-path)"
  else
    say "PATH: ${INSTALL_DIR} is already configured in your shell profile"
  fi

  if [ "$PATH_ALREADY_SET" = "0" ]; then
    if [ "$SHELL_NAME" = "fish" ]; then
      if [ -n "$HOME_EXPR" ]; then
        say "To use device-slot in this shell now, run: fish_add_path -m \"$HOME_EXPR\" (or open a new terminal)"
      else
        say "To use device-slot in this shell now, run: fish_add_path -m '$(shell_quote_single "$INSTALL_DIR")' (or open a new terminal)"
      fi
    elif [ -n "$HOME_EXPR" ]; then
      say "To use device-slot in this shell now, run: export PATH=\"$HOME_EXPR:\$PATH\" (or open a new terminal)"
    else
      say "To use device-slot in this shell now, run: export PATH='$(shell_quote_single "$INSTALL_DIR")':\"\$PATH\" (or open a new terminal)"
    fi
  else
    EXISTING_BIN="$(command -v device-slot 2>/dev/null || true)"
    if [ -n "$EXISTING_BIN" ] && [ "$EXISTING_BIN" != "$TARGET_BIN" ]; then
      warn "another device-slot appears earlier on PATH (${EXISTING_BIN}); adjust PATH or remove the older copy if you want ${TARGET_BIN} to take precedence"
    fi
  fi

  if [ "$IS_WSL" = "1" ]; then
    say "WSL tip: run 'device-slot doctor' to verify your environment (for remote browser preview from headless WSL, pass --no-open if no browser opens automatically)."
  fi

  setup_broker
}

main "$@"
