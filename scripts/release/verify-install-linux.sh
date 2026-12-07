#!/bin/sh
# Run a trusted copy of this installer.
set -eu
umask 077
export LC_ALL=C

JSON_MODE=0
_skip=0
for _arg in "$@"; do
  if [ "$_skip" -eq 1 ]; then
    _skip=0
    continue
  fi
  case "$_arg" in
    --public-key|--prefix) _skip=1 ;;
    --json) JSON_MODE=1 ;;
  esac
done

ANIMATED=0
COLORED=0
SPINNER_PID=''
SPINNER_STOP=''
CURRENT_STEP=''
WORK=''
EMITTED_JSON=0

DATA_ARCH=''
DATA_ROUTE=''
DATA_RELEASE_VERSION=''
DATA_VERSION=''
DATA_SOURCE_COMMIT=''
DATA_BINARY_PATH=''
DATA_SKILL_PATH=''
DATA_SKILL_STATUS=''
DATA_INSTALL_STATUS=''
DATA_MISSING_TOOLS=''
DATA_SUGGESTED_COMMAND=''

init_ui() {
  ANIMATED=0
  COLORED=0
  if [ "$JSON_MODE" -eq 0 ] && [ -t 1 ] && [ "${TERM:-}" != dumb ]; then
    if sleep 0.01 >/dev/null 2>&1; then
      ANIMATED=1
      if [ -z "${NO_COLOR+x}" ]; then
        COLORED=1
      fi
    fi
  fi
}

stop_spinner() {
  if [ -n "${SPINNER_PID:-}" ]; then
    if [ -n "${SPINNER_STOP:-}" ]; then
      : >"$SPINNER_STOP" 2>/dev/null || true
    fi
    kill "$SPINNER_PID" 2>/dev/null || true
    wait "$SPINNER_PID" 2>/dev/null || true
    SPINNER_PID=''
  fi
}

# cleanup_all also guarantees the single JSON answer for an exit that no
# handled path reported, such as a command stopped by set -e.
# shellcheck disable=SC2329 # The EXIT trap below invokes it.
cleanup_all() {
  _exit_status=$?
  _failed_step="$CURRENT_STEP"
  stop_spinner
  if [ "$_exit_status" -ne 0 ] && [ "$JSON_MODE" -eq 1 ] && [ "$EMITTED_JSON" -eq 0 ]; then
    emit_json false operation_failed "The installer stopped with status $_exit_status${_failed_step:+ while: $_failed_step}. Inspect the reported step and rerun the installer." || true
  fi
  [ -z "${WORK:-}" ] || rm -rf -- "$WORK"
}
# shellcheck disable=SC2329 # The INT, TERM and HUP traps below invoke it.
on_signal() {
  _signal_step="$CURRENT_STEP"
  step_fail
  if [ "$JSON_MODE" -eq 1 ]; then
    emit_json false operation_canceled "The installation was interrupted${_signal_step:+ while: $_signal_step}. Rerun the installer." || true
  fi
  exit "$1"
}
trap cleanup_all 0
trap 'on_signal 130' INT
trap 'on_signal 143' TERM
trap 'on_signal 129' HUP

step_begin() {
  stop_spinner
  CURRENT_STEP="$1"
  if [ "$JSON_MODE" -eq 1 ]; then
    return 0
  fi
  if [ "$ANIMATED" -eq 1 ] && [ -n "${WORK:-}" ]; then
    SPINNER_STOP="$WORK/spinner.stop"
    rm -f -- "$SPINNER_STOP"
    if [ "$COLORED" -eq 1 ]; then
      printf '\r  \033[36m⠋\033[0m %s...' "$CURRENT_STEP"
    else
      printf '\r  ⠋ %s...' "$CURRENT_STEP"
    fi
    (
      _sp=''
      trap '[ -z "$_sp" ] || kill "$_sp" 2>/dev/null || true; exit 0' HUP INT TERM
      _i=1
      while [ ! -f "$SPINNER_STOP" ]; do
        sleep 0.08 >/dev/null 2>&1 &
        _sp=$!
        wait "$_sp" 2>/dev/null || exit 0
        _sp=''
        [ ! -f "$SPINNER_STOP" ] || exit 0
        case "$_i" in
          0) _f='⠋' ;; 1) _f='⠙' ;; 2) _f='⠹' ;; 3) _f='⠸' ;; 4) _f='⠼' ;;
          5) _f='⠴' ;; 6) _f='⠦' ;; 7) _f='⠧' ;; 8) _f='⠇' ;; *) _f='⠏' ;;
        esac
        if [ "$COLORED" -eq 1 ]; then
          printf '\r  \033[36m%s\033[0m %s...' "$_f" "$CURRENT_STEP"
        else
          printf '\r  %s %s...' "$_f" "$CURRENT_STEP"
        fi
        _i=$(( (_i + 1) % 10 ))
      done
    ) &
    SPINNER_PID=$!
  else
    printf '%s...\n' "$CURRENT_STEP"
  fi
}

step_done() {
  _label="${1:-$CURRENT_STEP}"
  stop_spinner
  if [ "$JSON_MODE" -eq 0 ] && [ "$ANIMATED" -eq 1 ] && [ -n "$_label" ]; then
    if [ "$COLORED" -eq 1 ]; then
      printf '\r\033[2K  \033[32m✓\033[0m %s.\n' "$_label"
    else
      printf '\r\033[2K  ✓ %s.\n' "$_label"
    fi
  fi
  CURRENT_STEP=''
}

step_fail() {
  stop_spinner
  if [ "$JSON_MODE" -eq 0 ] && [ "$ANIMATED" -eq 1 ] && [ -n "$CURRENT_STEP" ]; then
    if [ "$COLORED" -eq 1 ]; then
      printf '\r\033[2K  \033[31m✗\033[0m %s failed.\n' "$CURRENT_STEP"
    else
      printf '\r\033[2K  ✗ %s failed.\n' "$CURRENT_STEP"
    fi
  fi
  CURRENT_STEP=''
}

emit_json() {
  [ "$EMITTED_JSON" -eq 0 ] || return 0
  EMITTED_JSON=1
  MAILCLI_J_OK="$1" \
  MAILCLI_J_ERR_CODE="${2:-}" \
  MAILCLI_J_ERR_MSG="${3:-}" \
  MAILCLI_J_ARCH="$DATA_ARCH" \
  MAILCLI_J_ROUTE="$DATA_ROUTE" \
  MAILCLI_J_REL_VER="$DATA_RELEASE_VERSION" \
  MAILCLI_J_VER="$DATA_VERSION" \
  MAILCLI_J_COMMIT="$DATA_SOURCE_COMMIT" \
  MAILCLI_J_BIN="$DATA_BINARY_PATH" \
  MAILCLI_J_SKILL="$DATA_SKILL_PATH" \
  MAILCLI_J_SKILL_ST="$DATA_SKILL_STATUS" \
  MAILCLI_J_INSTALL_ST="$DATA_INSTALL_STATUS" \
  MAILCLI_J_MISSING="$DATA_MISSING_TOOLS" \
  MAILCLI_J_SUGGESTED="$DATA_SUGGESTED_COMMAND" \
  awk '
    function utf8_size(s, i,    lead, second, n, j, byte) {
      lead = bytes[substr(s, i, 1)]
      second = bytes[substr(s, i+1, 1)]
      if (lead >= 194 && lead <= 223) n = 2
      else if (lead >= 224 && lead <= 239) n = 3
      else if (lead >= 240 && lead <= 244) n = 4
      else return 0
      if (i+n-1 > length(s) ||
          (lead == 224 && second < 160) || (lead == 237 && second > 159) ||
          (lead == 240 && second < 144) || (lead == 244 && second > 143)) return 0
      for (j = 1; j < n; j++) {
        byte = bytes[substr(s, i+j, 1)]
        if (byte < 128 || byte > 191) return 0
      }
      return n
    }
    function esc(s,    out, i, n, c, size) {
      out = ""
      n = length(s)
      for (i = 1; i <= n; i++) {
        c = substr(s, i, 1)
        if (c == "\\") out = out "\\\\"
        else if (c == "\"") out = out "\\\""
        else if (c == "\b") out = out "\\b"
        else if (c == "\f") out = out "\\f"
        else if (c == "\n") out = out "\\n"
        else if (c == "\r") out = out "\\r"
        else if (c == "\t") out = out "\\t"
        else if (bytes[c] < 32) out = out sprintf("\\u%04x", bytes[c])
        else if (bytes[c] < 128) out = out c
        else if ((size = utf8_size(s, i)) > 0) {
          out = out substr(s, i, size)
          i += size-1
        }
        else out = out "\\ufffd"
      }
      return "\"" out "\""
    }
    function add_field(k, v) {
      if (v == "") return
      if (data_fields != "") data_fields = data_fields ","
      data_fields = data_fields "\"" k "\":" esc(v)
    }
    function add_list(k, v,    values, n, i) {
      if (v == "") return
      if (data_fields != "") data_fields = data_fields ","
      data_fields = data_fields "\"" k "\":["
      n = split(v, values, "\n")
      for (i = 1; i <= n; i++) data_fields = data_fields (i == 1 ? "" : ",") esc(values[i])
      data_fields = data_fields "]"
    }
    BEGIN {
      for (ci = 1; ci <= 255; ci++) bytes[sprintf("%c", ci)] = ci
      data_fields = ""
      add_field("arch", ENVIRON["MAILCLI_J_ARCH"])
      add_field("route", ENVIRON["MAILCLI_J_ROUTE"])
      add_field("release_version", ENVIRON["MAILCLI_J_REL_VER"])
      add_field("version", ENVIRON["MAILCLI_J_VER"])
      add_field("source_commit", ENVIRON["MAILCLI_J_COMMIT"])
      add_field("binary_path", ENVIRON["MAILCLI_J_BIN"])
      add_field("skill_path", ENVIRON["MAILCLI_J_SKILL"])
      add_field("skill_status", ENVIRON["MAILCLI_J_SKILL_ST"])
      add_field("install_status", ENVIRON["MAILCLI_J_INSTALL_ST"])
      add_list("missing_tools", ENVIRON["MAILCLI_J_MISSING"])
      add_list("suggested_command", ENVIRON["MAILCLI_J_SUGGESTED"])
      ok = ENVIRON["MAILCLI_J_OK"]
      if (ok == "true") {
        printf "{\"schema_version\":1,\"command\":\"install\",\"ok\":true,\"data\":{%s},\"error\":null}\n", data_fields
      } else {
        printf "{\"schema_version\":1,\"command\":\"install\",\"ok\":false,\"data\":{%s},\"error\":{\"code\":%s,\"message\":%s}}\n", \
          data_fields, esc(ENVIRON["MAILCLI_J_ERR_CODE"]), esc(ENVIRON["MAILCLI_J_ERR_MSG"])
      }
    }
  '
}

fail_with() {
  _code="$1"
  _exit_code="$2"
  _msg="$3"
  step_fail
  if [ "$JSON_MODE" -eq 1 ]; then
    emit_json false "$_code" "$_msg"
    exit "$_exit_code"
  fi
  printf '%s\n' "$_msg" >&2
  exit "$_exit_code"
}

fail_args() {
  if [ "$JSON_MODE" -eq 1 ]; then
    fail_with invalid_arguments 2 "$1"
  fi
  fail_with invalid_arguments 1 "$1"
}

fail_verify() {
  fail_with verification_failed 1 "$1"
}

fail_install() {
  fail_with install_failed 1 "$1"
}

require_tools() {
  for _tool do
    if ! command -v "$_tool" >/dev/null 2>&1; then
      DATA_MISSING_TOOLS="${DATA_MISSING_TOOLS:+$DATA_MISSING_TOOLS
}$_tool"
    fi
  done
  if [ -n "$DATA_MISSING_TOOLS" ]; then
    _missing_list="$(printf '%s' "$DATA_MISSING_TOOLS" | awk 'BEGIN { ORS="" } { printf "%s%s", (NR > 1 ? ", " : ""), $0 }')"
    fail_with needs_dependencies 4 "Missing required tools: $_missing_list. Install them with your distribution's package manager and rerun the installer."
  fi
}

linux_release() {
  _release=/etc/os-release
  if [ ! -e "$_release" ] && [ ! -L "$_release" ]; then
    _release=/usr/lib/os-release
  fi
  [ -r "$_release" ] || return 1
  awk '
    /^(ID|VERSION_ID)=/ {
      key = substr($0, 1, index($0, "=")-1)
      value = substr($0, length(key)+2)
      if (value ~ /^".*"$/ || value ~ /^\047.*\047$/) value = substr(value, 2, length(value)-2)
      fields[key] = value
    }
    END {
      if (fields["ID"] !~ /^[a-z0-9._-]+$/ || fields["VERSION_ID"] !~ /^[0-9]+(\.[0-9]+)*$/) exit 1
      print fields["ID"] ":" fields["VERSION_ID"]
    }
  ' "$_release"
}

openssl3_available() {
  _openssl_version="$(openssl version 2>/dev/null)" || return 1
  case "$_openssl_version" in
    'OpenSSL 3.'*) return 0 ;;
    *) return 1 ;;
  esac
}

approve_openssl_install() (
  printf 'OpenSSL 3 is required to verify the MailCLI release signature.\n\n' >&3
  printf '  sudo' >&3
  printf ' %s' "$@" >&3
  printf '\n\nInstall OpenSSL 3 and continue? [y/N] ' >&3
  IFS= read -r _answer <&3 || exit 1
  case "$_answer" in
    [yY]|[yY][eE][sS]) exit 0 ;;
    *) exit 1 ;;
  esac
)

require_openssl3() {
  openssl3_available && return 0
  DATA_MISSING_TOOLS=openssl
  _manual="OpenSSL 3 is required for local signature verification. Install it using your distribution's package manager, or verify on a trusted workstation and transfer the verified package or executable."
  case "$(linux_release || true)" in
    ubuntu:24.04)
      _policy="$(apt-cache policy openssl 2>/dev/null)" || _policy=''
      if ! printf '%s\n' "$_policy" | awk '
        $1 == "Candidate:" { candidate = $2; next }
        $1 == "***" { selected = ($2 == candidate); next }
        NF == 2 && $2 ~ /^-?[0-9]+$/ { selected = ($1 == candidate); next }
        selected && $NF == "Packages" { from_repository = 1 }
        END { exit !(from_repository && candidate ~ /^([0-9]+:)?3\.[0-9]+\.[0-9]+/) }
      '; then
        fail_with needs_dependencies 4 "OpenSSL 3 is required. No compatible candidate was found in the local APT index. Have an administrator run apt-get update, then rerun the installer."
      fi
      command -v apt-get >/dev/null 2>&1 || fail_with needs_dependencies 4 "$_manual"
      set -- apt-get install openssl
      ;;
    alpine:3.24|alpine:3.24.*)
      _candidate="$(apk search --no-cache --timeout 10 -x openssl 2>/dev/null)" || _candidate=''
      printf '%s\n' "$_candidate" | grep -Eq '^openssl-3\.[0-9]+\.[0-9]+-r[0-9]+$' ||
        fail_with needs_dependencies 4 "$_manual"
      set -- apk add --no-cache openssl
      ;;
    *) fail_with needs_dependencies 4 "$_manual" ;;
  esac

  case "$(id -u 2>/dev/null)" in
    ''|0|*[!0-9]*) fail_with needs_dependencies 4 "$_manual Rerun the MailCLI installer as the target user." ;;
  esac
  command -v sudo >/dev/null 2>&1 || fail_with needs_dependencies 4 "$_manual Ask an administrator to install OpenSSL 3."

  DATA_SUGGESTED_COMMAND="$(printf '%s\n' sudo "$@")"
  if [ "$JSON_MODE" -eq 1 ] || [ ! -t 0 ] || [ ! -t 1 ]; then
    fail_with needs_dependencies 4 "OpenSSL 3 is required. Run sudo $* and rerun the installer."
  fi
  stop_spinner
  if ! approve_openssl_install "$@" 2>/dev/null 3<>/dev/tty; then
    fail_with needs_dependencies 4 "OpenSSL 3 is still required. Run sudo $* and rerun the installer."
  fi
  printf 'Installing OpenSSL 3...\n'
  if ! sudo "$@"; then
    fail_with needs_dependencies 4 'OpenSSL 3 package installation failed. Resolve the package manager error and rerun the installer.'
  fi
  if ! openssl3_available; then
    fail_with needs_dependencies 4 'The OpenSSL command still does not report version 3. Check PATH and the installed package, then rerun the installer.'
  fi
  DATA_MISSING_TOOLS=''
  DATA_SUGGESTED_COMMAND=''
  step_done 'OpenSSL 3 is ready'
}

init_ui

PUBLIC_KEY='VjVSufeZlmmMshZYeMB9u1xKoMvRavstpFqByv8Vzqg='
LATEST=0
DOWNLOADS=''
ARCHIVE=''
OPT_PREFIX=''
OPT_PREFIX_SET=0
OPT_WITH_SKILL=0
OPT_NO_SKILL=0
OPT_SKILL_ONLY=0
OPT_BINARY_ONLY=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --json)
      JSON_MODE=1
      shift
      ;;
    --public-key)
      [ "$#" -ge 2 ] || fail_args 'An independently trusted base64 Ed25519 public key is required'
      PUBLIC_KEY="$2"
      shift 2
      ;;
    --latest)
      [ -z "$DOWNLOADS" ] || fail_args 'Cannot combine --latest with offline download arguments'
      LATEST=1
      shift
      ;;
    --prefix)
      [ "$#" -ge 2 ] || fail_args '--prefix requires an absolute path'
      OPT_PREFIX="$2"
      OPT_PREFIX_SET=1
      shift 2
      ;;
    --with-skill)
      OPT_WITH_SKILL=1
      shift
      ;;
    --no-skill)
      OPT_NO_SKILL=1
      shift
      ;;
    --skill-only)
      OPT_SKILL_ONLY=1
      shift
      ;;
    --binary-only)
      OPT_BINARY_ONLY=1
      shift
      ;;
    -h|--help)
      printf 'Usage: sh verify-install-linux.sh [--public-key BASE64] [--json] --latest [--binary-only] [--prefix ABSOLUTE_PATH] [--with-skill|--no-skill|--skill-only]\n'
      printf '       sh verify-install-linux.sh [--public-key BASE64] [--json] DOWNLOAD_DIRECTORY ARCHIVE_NAME [--prefix ABSOLUTE_PATH] [--with-skill|--no-skill|--skill-only]\n'
      exit 0
      ;;
    -*)
      fail_args "Unknown option: $1"
      ;;
    *)
      if [ "$LATEST" -eq 1 ]; then
        fail_args 'Usage: sh verify-install-linux.sh [--public-key BASE64] --latest [--json] [--binary-only] [--prefix ABSOLUTE_PATH] [--with-skill|--no-skill|--skill-only]'
      elif [ -z "$DOWNLOADS" ]; then
        DOWNLOADS="$1"
        shift
      elif [ -z "$ARCHIVE" ]; then
        ARCHIVE="$1"
        shift
      else
        fail_args 'Usage: sh verify-install-linux.sh [--public-key BASE64] [--json] DOWNLOAD_DIRECTORY ARCHIVE_NAME [install.sh options]'
      fi
      ;;
  esac
done

if [ "$LATEST" -eq 0 ] && { [ -z "$DOWNLOADS" ] || [ -z "$ARCHIVE" ]; }; then
  fail_args 'Usage: sh verify-install-linux.sh [--public-key BASE64] DOWNLOAD_DIRECTORY ARCHIVE_NAME [install.sh options]'
fi
if [ "$OPT_NO_SKILL" -eq 1 ] && { [ "$OPT_WITH_SKILL" -eq 1 ] || [ "$OPT_SKILL_ONLY" -eq 1 ]; }; then
  fail_args 'Cannot combine --no-skill with --with-skill or --skill-only'
fi
if [ "$OPT_WITH_SKILL" -eq 1 ] && [ "$OPT_SKILL_ONLY" -eq 1 ]; then
  fail_args 'Cannot combine --with-skill and --skill-only'
fi
if [ "$OPT_PREFIX_SET" -eq 1 ] && [ -n "${MAILCLI_BINARY_DESTINATION:-}" ] &&
  [ "$MAILCLI_BINARY_DESTINATION" != "$OPT_PREFIX/bin/mailcli" ]; then
  fail_args 'Cannot combine --prefix with a different MAILCLI_BINARY_DESTINATION'
fi
if [ "$OPT_PREFIX_SET" -eq 1 ]; then
  case "$OPT_PREFIX" in /*) ;; *) fail_args '--prefix requires an absolute path' ;; esac
fi
case "${MAILCLI_BINARY_DESTINATION:-/}" in /*) ;; *) fail_args 'MAILCLI_BINARY_DESTINATION must be an absolute path' ;; esac
case "${MAILCLI_SKILL_DESTINATION:-/}" in /*) ;; *) fail_args 'MAILCLI_SKILL_DESTINATION must be an absolute path' ;; esac

[ "$(uname -s)" = Linux ] || fail_install 'Run the native Linux installer on a Linux host'
case "$(uname -m)" in
  x86_64) ARCH=amd64; ELF_MACHINE=62 ;;
  aarch64) ARCH=arm64; ELF_MACHINE=183 ;;
  *) fail_install 'Supported Linux architectures are x86-64 and AArch64' ;;
esac
DATA_ARCH="$ARCH"

WORK="$(mktemp -d /tmp/mailcli-first-install.XXXXXXXX)" || fail_install 'Could not create private installer workspace'

github_curl() {
  curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --tlsv1.2 --connect-timeout 10 --max-redirs 10 "$@"
}

if [ "$LATEST" -eq 1 ]; then
  require_tools curl
  require_openssl3
  step_begin "Checking latest MailCLI release ($ARCH)"
  REPOSITORY=https://github.com/Christopher-Schulze/MailCLI
  TAG_PREFIX="$REPOSITORY/releases/tag/v"
  PAGE="$(github_curl --head --max-time 30 --output /dev/null --write-out '%{url_effective}' -- "$REPOSITORY/releases/latest" 2>"$WORK/step.err")" ||
    fail_install 'Could not resolve the latest MailCLI release'
  VERSION="${PAGE#"$TAG_PREFIX"}"
  [ "$PAGE" = "$TAG_PREFIX$VERSION" ] || fail_verify 'Latest release did not resolve to a MailCLI tag'
  printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || fail_verify 'Latest release did not resolve to a valid MailCLI version'
  RELEASE_BASE="$REPOSITORY/releases/download/v$VERSION"
  ARCHIVE="mailcli_${VERSION}_linux_${ARCH}.tar.gz"
  DATA_RELEASE_VERSION="$VERSION"
  step_done "Resolved MailCLI v$VERSION ($ARCH)"
fi

ROOT="${ARCHIVE%.tar.gz}"
VERSION="${ROOT#mailcli_}"
VERSION="${VERSION%"_linux_$ARCH"}"
case "$VERSION" in ''|*[!0-9.]*) fail_verify 'Choose the exact archive for this Linux CPU' ;; esac
[ "$ARCHIVE" = "mailcli_${VERSION}_linux_${ARCH}.tar.gz" ] || fail_verify 'Choose the exact archive for this Linux CPU'
printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || fail_verify 'Choose the exact archive for this Linux CPU'
DATA_RELEASE_VERSION="$VERSION"

if [ "$LATEST" -eq 0 ]; then
  require_openssl3
fi

if [ "$LATEST" -eq 1 ]; then
  mkfifo "$WORK/download"
fi

stage_bounded() {
  if [ "$LATEST" -eq 1 ]; then
    github_curl --max-time "$3" --max-filesize "$2" -- "$RELEASE_BASE/$1" 2>"$WORK/curl.err" >"$WORK/download" &
    downloader=$!
    head -c "$(($2 + 1))" "$WORK/download" >"$WORK/$1"
    wait "$downloader" || fail_verify "Download failed or exceeded its bounds: $1"
  else
    source="$DOWNLOADS/$1"
    [ -f "$source" ] && [ ! -L "$source" ] || fail_verify "Missing regular release file: $1"
    head -c "$(($2 + 1))" -- "$source" >"$WORK/$1"
  fi
  size="$(wc -c <"$WORK/$1")"
  [ "$size" -gt 0 ] && [ "$size" -le "$2" ] || fail_verify "Release file exceeds its bounds: $1"
}

step_begin "Verifying release manifest for v$VERSION ($ARCH)"
stage_bounded SHA256SUMS 1048576 30
stage_bounded SHA256SUMS.sig 1024 30
printf '%s' "$PUBLIC_KEY" | base64 -d >"$WORK/key.raw" 2>/dev/null || fail_verify 'Invalid Ed25519 public key'
[ "$(wc -c <"$WORK/key.raw")" -eq 32 ] || fail_verify 'Invalid Ed25519 public key'
# RFC 8410 SubjectPublicKeyInfo prefix for the 32-byte Ed25519 key.
printf '\060\052\060\005\006\003\053\145\160\003\041\000' >"$WORK/key.der"
cat "$WORK/key.raw" >>"$WORK/key.der"
base64 -d "$WORK/SHA256SUMS.sig" >"$WORK/signature" 2>/dev/null || fail_verify 'Invalid base64 release signature'
[ "$(wc -c <"$WORK/signature")" -eq 64 ] || fail_verify 'Invalid Ed25519 release signature'
openssl pkeyutl -verify -pubin -inkey "$WORK/key.der" -keyform DER -rawin \
  -in "$WORK/SHA256SUMS" -sigfile "$WORK/signature" >/dev/null 2>&1 ||
  fail_verify 'SHA256SUMS signature does not match the trusted Ed25519 key'

DIGEST="$(awk -v selected="$ARCHIVE" -v prefix="mailcli_${VERSION}_" '
  NF != 2 || length($1) != 64 || $1 ~ /[^[:xdigit:]]/ { invalid=1; exit }
  {
    asset=$2
    sub(/^\*/, "", asset)
    suffix=substr(asset, length(prefix)+1)
    if (index(asset, prefix) != 1 || suffix !~ /^[A-Za-z0-9][A-Za-z0-9_.-]*$/ ||
        length(asset) > 255 || seen[asset]++ || ++count > 256) { invalid=1; exit }
    if (asset == selected) digest=tolower($1)
  }
  END { if (invalid || count == 0) exit 1; print digest }
' "$WORK/SHA256SUMS")" || fail_verify 'Invalid signed manifest'
step_done "Verified Ed25519 release manifest for v$VERSION"

executable_available() {
  case "$1" in
    */*) [ -f "$1" ] && [ -x "$1" ] ;;
    *) command -v "$1" >/dev/null 2>&1 ;;
  esac
}

extract_cc_executable() {
  MAILCLI_CC_CHECK="$1" awk '
    BEGIN {
      s = ENVIRON["MAILCLI_CC_CHECK"]
      n = length(s)
      i = 1
      while (i <= n) {
        c = substr(s, i, 1)
        if (c != " " && c != "\t") break
        i++
      }
      q = ""
      tok = ""
      while (i <= n) {
        c = substr(s, i, 1)
        if (q == "") {
          if (c == " " || c == "\t") break
          if (c == "\047" || c == "\"") { q = c; i++; continue }
          if (c == "\\" && i < n) { i++; tok = tok substr(s, i, 1); i++; continue }
          tok = tok c
          i++
        } else if (q == "\047") {
          if (c == "\047") { q = ""; i++; continue }
          tok = tok c
          i++
        } else {
          if (c == "\"") { q = ""; i++; continue }
          if (c == "\\" && i < n) {
            nc = substr(s, i + 1, 1)
            if (nc == "\"" || nc == "\\" || nc == "$" || nc == "`") { i++; tok = tok nc; i++; continue }
          }
          tok = tok c
          i++
        }
      }
      if (q != "" || tok == "") exit 1
      print tok
    }
  '
}

probe_native_cgo() {
  probe_dir="$WORK/cgo-probe"
  mkdir -p "$probe_dir"
  cat >"$probe_dir/go.mod" <<'EOF'
module mailcli_cgo_probe
EOF
  cat >"$probe_dir/main.go" <<'EOF'
package main

/*
int mailcli_cgo_probe(void) { return 0; }
*/
import "C"

func main() { _ = C.mailcli_cgo_probe() }
EOF
  GOENV="$1" XDG_CONFIG_HOME="$2" \
    go -C "$probe_dir" build -buildvcs=false -o "$probe_dir/probe" . >/dev/null 2>"$probe_dir/probe.err"
}

preflight_source_build() {
  missing=''
  add_missing() {
    if [ -z "$missing" ]; then
      missing="$1"
    else
      missing="$missing, $1"
    fi
  }
  command -v git >/dev/null 2>&1 || add_missing 'git'
  command -v bash >/dev/null 2>&1 || add_missing 'bash'
  command -v file >/dev/null 2>&1 || add_missing 'file'
  has_go=0
  if command -v go >/dev/null 2>&1; then
    has_go=1
  else
    add_missing 'go'
  fi
  if [ "$has_go" -eq 1 ]; then
    probe_xdg="$WORK/go-xdg"
    mkdir -p "$probe_xdg"
    go_env_file="${GOENV:-${XDG_CONFIG_HOME:-$HOME/.config}/go/env}"
    go_os="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env GOOS 2>/dev/null || true)"
    go_host_os="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env GOHOSTOS 2>/dev/null || true)"
    go_arch="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env GOARCH 2>/dev/null || true)"
    go_host_arch="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env GOHOSTARCH 2>/dev/null || true)"
    go_cgo="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env CGO_ENABLED 2>/dev/null || true)"
    go_cc="$(GOENV="$go_env_file" XDG_CONFIG_HOME="$probe_xdg" go env CC 2>/dev/null || true)"
    if [ "$go_os" != linux ] || [ "$go_host_os" != linux ] || [ "$go_arch" != "$go_host_arch" ]; then
      add_missing "native Linux Go target (GOOS=${go_os:-unset} GOARCH=${go_arch:-unset} on ${go_host_os:-unknown}/${go_host_arch:-unknown})"
    elif [ "$go_cgo" != 1 ]; then
      add_missing "native cgo (CGO_ENABLED=${go_cgo:-0})"
    elif [ -z "$go_cc" ] || ! probe_native_cgo "$go_env_file" "$probe_xdg"; then
      add_missing "working native C compiler (${go_cc:-unset})"
    fi
  else
    if [ "${CGO_ENABLED:-1}" = 0 ]; then
      add_missing 'native cgo (CGO_ENABLED=0)'
    elif [ -n "${CC:-}" ]; then
      cc_bin="$(extract_cc_executable "$CC" 2>/dev/null || true)"
      if [ -z "$cc_bin" ] || ! executable_available "$cc_bin"; then
        add_missing "native C compiler ($CC)"
      fi
    elif ! command -v cc >/dev/null 2>&1 && ! command -v gcc >/dev/null 2>&1 && ! command -v clang >/dev/null 2>&1; then
      add_missing 'native C compiler'
    fi
  fi
  if [ -n "$missing" ]; then
    fail_install "Release v$VERSION has no signed Linux $ARCH archive, and the source fallback from tag v$VERSION cannot start before cloning; missing or unavailable: $missing"
  fi
}

parse_install_paths() {
  _out_file="$1"
  _want_bin="$2"
  _want_skill="$3"
  _line1=''
  _line2=''
  while IFS= read -r _line; do
    case "$_line" in
      'Installed '*)
        _p="${_line#'Installed '}"
        if [ -z "$_line1" ]; then
          _line1="$_p"
        elif [ -z "$_line2" ]; then
          _line2="$_p"
        fi
        ;;
    esac
  done <"$_out_file"
  if [ "$_want_skill" -eq 1 ] && [ "$_want_bin" -eq 1 ]; then
    if [ -n "$_line2" ]; then
      DATA_SKILL_PATH="$_line1"
      DATA_BINARY_PATH="$_line2"
      DATA_SKILL_STATUS=installed
    elif [ -n "$_line1" ]; then
      DATA_BINARY_PATH="$_line1"
    fi
  elif [ "$_want_skill" -eq 1 ]; then
    DATA_SKILL_PATH="$_line1"
    [ -z "$DATA_SKILL_PATH" ] || DATA_SKILL_STATUS=installed
  elif [ "$_want_bin" -eq 1 ]; then
    DATA_BINARY_PATH="$_line1"
    DATA_SKILL_STATUS=not_installed
  fi
}

# already_installed_line OUTPUT reads the package installer's report of a
# complete earlier installation and records its version and binary path.
already_installed_line() {
  while IFS= read -r _line; do
    case "$_line" in
      'MailCLI '*' is already installed at '*'; run mailcli update to update it')
        _rest="${_line#'MailCLI '}"
        DATA_VERSION="${_rest%%' '*}"
        _rest="${_rest#*' is already installed at '}"
        DATA_BINARY_PATH="${_rest%'; run mailcli update to update it'}"
        DATA_INSTALL_STATUS=already_installed
        return 0
        ;;
    esac
  done <"$1"
  return 1
}

sha256_string() {
  printf '%s' "$1" | sha256sum | awk '{print $1}'
}

# walk_private_parent PATH MODE resolves the parent directory of the absolute
# PATH through symbolic links owned by root or the caller. Every directory on
# the way must belong to root or the caller and must not be writable by
# others unless a private ancestor or the sticky bit protects it; the final
# one must be the caller's own and not writable by others. MODE create makes
# missing directories with mode 0700. It sets walk_dir and walk_name.
# scripts/release/install-linux.sh and scripts/release/verify-install-linux.sh
# carry byte-identical copies (scripts/tests/test-linux-installer-json.sh).
walk_private_parent() {
  walk_owner="$(id -u)" || return 1
  case "$1" in
    /*) ;;
    *) return 1 ;;
  esac
  case "$1" in
    *[[:cntrl:]]*|*//*|*/./*|*/../*|*/.|*/..|*/) return 1 ;;
  esac
  walk_name="${1##*/}"
  walk_remaining="${1%/*}"
  walk_remaining="${walk_remaining#/}"
  walk_dir=''
  walk_writable=0
  walk_protected=0
  walk_followed=0
  walk_mode=755
  walk_dir_owner=0
  while [ -n "$walk_remaining" ]; do
    walk_part="${walk_remaining%%/*}"
    case "$walk_remaining" in
      */*) walk_remaining="${walk_remaining#*/}" ;;
      *) walk_remaining='' ;;
    esac
    case "$walk_part" in
      '') return 1 ;;
      .) continue ;;
      ..)
        walk_remaining="${walk_dir%/*}${walk_remaining:+/$walk_remaining}"
        walk_remaining="${walk_remaining#/}"
        walk_dir=''; walk_writable=0; walk_protected=0; walk_mode=755; walk_dir_owner=0
        continue
        ;;
    esac
    walk_next="$walk_dir/$walk_part"
    if [ -L "$walk_next" ]; then
      walk_link_owner="$(stat -c '%u' -- "$walk_next")" || return 1
      [ "$walk_link_owner" = 0 ] || [ "$walk_link_owner" = "$walk_owner" ] || return 1
      walk_followed=$((walk_followed + 1))
      [ "$walk_followed" -le 40 ] || return 1
      walk_link="$(readlink -- "$walk_next")" || return 1
      case "$walk_link" in ''|*[[:cntrl:]]*|*//*) return 1 ;; esac
      case "$walk_link" in
        /*) walk_dir=''; walk_writable=0; walk_protected=0; walk_mode=755; walk_dir_owner=0; walk_link="${walk_link#/}" ;;
        ./*) walk_link="${walk_link#./}" ;;
      esac
      walk_remaining="${walk_link%/}${walk_remaining:+/$walk_remaining}"
      walk_remaining="${walk_remaining#/}"
      continue
    fi
    if [ ! -e "$walk_next" ]; then
      case "/$walk_remaining/" in */../*) return 1 ;; esac
      [ "$walk_writable" -eq 0 ] || [ "$walk_protected" -eq 1 ] || return 1
      if [ "$2" = create ]; then
        mkdir -m 0700 -- "$walk_next" || return 1
      fi
      walk_mode=700
      walk_dir_owner="$walk_owner"
    else
      [ -d "$walk_next" ] || return 1
      walk_metadata="$(stat -c '%u:%a' -- "$walk_next")" || return 1
      walk_dir_owner="${walk_metadata%:*}"
      walk_mode="${walk_metadata#*:}"
    fi
    [ "$walk_dir_owner" = 0 ] || [ "$walk_dir_owner" = "$walk_owner" ] || return 1
    walk_writable=$((0$walk_mode & 022))
    if [ "$walk_writable" -ne 0 ] && [ "$walk_protected" -eq 0 ] && [ $((0$walk_mode & 01000)) -eq 0 ]; then
      return 1
    fi
    if [ "$walk_dir_owner" = "$walk_owner" ] && [ $((0$walk_mode & 077)) -eq 0 ]; then
      walk_protected=1
    fi
    walk_dir="$walk_next"
  done
  [ "$walk_dir_owner" = "$walk_owner" ] && [ "$walk_writable" -eq 0 ] || return 1
  [ -n "$walk_dir" ]
}

resolve_trusted_path() {
  walk_private_parent "$1" "$2" || return 1
  RESOLVED_PATH="$walk_dir/$walk_name"
}

legacy_state_dir() {
  case "${XDG_STATE_HOME:-}" in
    /*) _base="$XDG_STATE_HOME" ;;
    *) _base="$HOME/.local/state" ;;
  esac
  resolve_trusted_path "$_base/mailcli/probe" "$1" || return 1
  LEGACY_STATE_DIR="${RESOLVED_PATH%/*}"
}

selected_binary_raw() {
  if [ "$OPT_PREFIX_SET" -eq 1 ]; then
    printf '%s' "$OPT_PREFIX/bin/mailcli"
  elif [ -n "${MAILCLI_BINARY_DESTINATION:-}" ]; then
    printf '%s' "$MAILCLI_BINARY_DESTINATION"
  else
    printf '%s' "$HOME/.local/bin/mailcli"
  fi
}

selected_skill_raw() {
  printf '%s' "${MAILCLI_SKILL_DESTINATION:-$HOME/.agents/skills/mailcli}"
}

bind_legacy_v1_to_v2() {
  _state_dir="$1"
  _v1_file="$2"
  _norm_bin="$3"
  _norm_skill="$4"
  _owner="$(id -u)"
  [ -f "$_v1_file" ] && [ ! -L "$_v1_file" ] || return 0
  _meta="$(stat -c '%u:%a' -- "$_v1_file")" || return 1
  [ "${_meta%:*}" = "$_owner" ] && [ $((0${_meta#*:} & 022)) -eq 0 ] || return 1
  _digest="$(MAILCLI_WANT="$_norm_skill" awk '
    NR == 1 { v = $0 }
    NR == 2 { s = $0 }
    NR == 3 { d = $0 }
    END {
      if (NR == 3 && v == "1" && s == ENVIRON["MAILCLI_WANT"] && length(d) == 64 && d ~ /^[0-9a-f]+$/) {
        print d
      } else {
        exit 1
      }
    }
  ' "$_v1_file")" || return 1
  _bkey="$(sha256_string "$_norm_bin")"
  _skey="$(sha256_string "$_norm_skill")"
  _v2_file="$_state_dir/linux-update-skill-$_bkey"
  _owner_claim="$_state_dir/linux-update-skill-owner-$_skey"
  if [ -e "$_v2_file" ] || [ -L "$_v2_file" ]; then
    return 1
  fi
  for _cand in "$_state_dir"/linux-update-skill-*; do
    [ -e "$_cand" ] || continue
    _base="${_cand##*/}"
    case "$_base" in
      *-pending|linux-update-skill-owner-*|"linux-update-skill-$_bkey") continue ;;
    esac
    [ -f "$_cand" ] && [ ! -L "$_cand" ] || continue
    if MAILCLI_WANT="$_norm_skill" awk '
      NR == 1 { v = $0 }
      NR == 2 { m = $0 }
      NR == 4 { s = $0 }
      END { exit !(NR == 5 && v == "2" && m == "managed" && s == ENVIRON["MAILCLI_WANT"]) }
    ' "$_cand"; then
      return 1
    fi
  done
  _stage="$(mktemp -d "$_state_dir/.mailcli-legacy-bind.XXXXXXXX")" || return 1
  printf '2\nmanaged\n%s\n%s\n%s\n' "$_norm_bin" "$_norm_skill" "$_digest" >"$_stage/receipt"
  chmod 0600 -- "$_stage/receipt"
  if ! mkdir -m 0700 -- "$_owner_claim" 2>/dev/null; then
    rm -rf -- "$_stage"
    return 1
  fi
  if ! ln -T -- "$_stage/receipt" "$_v2_file"; then
    rm -rf -- "$_owner_claim" "$_stage"
    return 1
  fi
  rm -rf -- "$_stage"
  rm -f -- "$_v1_file"
}

write_legacy_opt_out_v2() {
  _norm_bin="$1"
  _norm_skill="$2"
  legacy_state_dir create || return 1
  [ "$(stat -c '%a' -- "$LEGACY_STATE_DIR")" = 700 ] || return 1
  _bkey="$(sha256_string "$_norm_bin")"
  _v2_file="$LEGACY_STATE_DIR/linux-update-skill-$_bkey"
  [ ! -e "$_v2_file" ] && [ ! -L "$_v2_file" ] || return 1
  _stage="$(mktemp -d "$LEGACY_STATE_DIR/.mailcli-legacy-optout.XXXXXXXX")" || return 1
  printf '2\nopt_out\n%s\n%s\n\n' "$_norm_bin" "$_norm_skill" >"$_stage/receipt"
  chmod 0600 -- "$_stage/receipt"
  if ! ln -T -- "$_stage/receipt" "$_v2_file"; then
    rm -rf -- "$_stage"
    return 1
  fi
  rm -rf -- "$_stage"
}

emit_human_summary() {
  _summary="Installed mailcli"
  [ -z "$DATA_VERSION" ] || _summary="$_summary $DATA_VERSION"
  _summary="$_summary ($ARCH)"
  if [ -n "$DATA_BINARY_PATH" ]; then
    _summary="$_summary at $DATA_BINARY_PATH"
  elif [ -n "$DATA_SKILL_PATH" ]; then
    _summary="Installed MailCLI Linux Skill at $DATA_SKILL_PATH"
  fi
  if [ "$ANIMATED" -eq 1 ]; then
    if [ "$COLORED" -eq 1 ]; then
      printf '\n  \033[32m✓\033[0m %s\n' "$_summary"
    else
      printf '\n  ✓ %s\n' "$_summary"
    fi
    if [ -n "$DATA_BINARY_PATH" ] && [ -n "$DATA_SKILL_PATH" ]; then
      printf '    Skill: %s\n' "$DATA_SKILL_PATH"
    elif [ -n "$DATA_BINARY_PATH" ] && [ "$DATA_SKILL_STATUS" = not_installed ]; then
      printf '    Skill: not installed (--no-skill)\n'
    fi
    if [ -n "$DATA_BINARY_PATH" ]; then
      case ":${PATH}:" in
        *":${DATA_BINARY_PATH%/*}:"*) ;;
        *) printf '    Add %s to PATH or run %s directly.\n' "${DATA_BINARY_PATH%/*}" "$DATA_BINARY_PATH" ;;
      esac
    fi
    printf '\n'
  else
    printf '%s.\n' "$_summary"
    if [ -n "$DATA_BINARY_PATH" ] && [ -n "$DATA_SKILL_PATH" ]; then
      printf 'Installed %s\n' "$DATA_SKILL_PATH"
    elif [ -n "$DATA_BINARY_PATH" ] && [ "$DATA_SKILL_STATUS" = not_installed ]; then
      printf 'Skill not installed (--no-skill).\n'
    fi
    if [ -n "$DATA_BINARY_PATH" ]; then
      case ":${PATH}:" in
        *":${DATA_BINARY_PATH%/*}:"*) ;;
        *) printf 'Run %s or add %s to PATH\n' "$DATA_BINARY_PATH" "${DATA_BINARY_PATH%/*}" ;;
      esac
    fi
  fi
}

last_diagnostic_line() {
  if [ -s "$1" ]; then
    awk 'NF { line=$0 } END { print line }' "$1"
  fi
}

if [ -z "$DIGEST" ]; then
  [ "$LATEST" -eq 1 ] || fail_verify 'The signed manifest does not list the native archive'
  [ "$OPT_BINARY_ONLY" -eq 0 ] || fail_verify 'The signed manifest does not list the native archive (--binary-only)'
  [ "$OPT_SKILL_ONLY" -eq 0 ] || fail_args '--skill-only is only supported for verified release packages'
  DATA_ROUTE=source
  step_begin "Checking source build prerequisites ($ARCH)"
  preflight_source_build
  require_tools sha256sum
  step_done "Verified source build prerequisites ($ARCH)"
  if [ "$JSON_MODE" -eq 0 ]; then
    printf 'Release v%s has no signed Linux %s archive in its Ed25519-verified manifest.\n' "$VERSION" "$ARCH" >&2
    printf 'Building MailCLI from release tag v%s over GitHub HTTPS (the release signature verifies the manifest only, not the source checkout or build output).\n' "$VERSION" >&2
  fi
  step_begin "Cloning MailCLI release tag v$VERSION over GitHub HTTPS"
  # VERSION matched ^[0-9]+\.[0-9]+\.[0-9]+$ above; the clone never falls
  # back to another ref.
  git -c advice.detachedHead=false clone --quiet --depth 1 --branch "v$VERSION" --single-branch --no-tags -- "$REPOSITORY.git" "$WORK/source" >/dev/null 2>"$WORK/clone.err" ||
    fail_install "Could not clone the MailCLI release tag v$VERSION over GitHub HTTPS"
  SOURCE_COMMIT="$(git -C "$WORK/source" rev-parse --verify HEAD 2>/dev/null)" ||
    fail_install 'Could not resolve the exact source commit of the cloned checkout'
  TAG_COMMIT="$(git -C "$WORK/source" rev-parse --verify --quiet "refs/tags/v$VERSION^{commit}" 2>/dev/null)" && [ "$TAG_COMMIT" = "$SOURCE_COMMIT" ] ||
    fail_install "The cloned checkout is not the commit of release tag v$VERSION"
  case "$SOURCE_COMMIT" in
    ''|*[!0-9a-f]*) fail_install 'Cloned checkout returned an invalid source commit identifier' ;;
  esac
  [ "${#SOURCE_COMMIT}" -eq 40 ] || [ "${#SOURCE_COMMIT}" -eq 64 ] ||
    fail_install 'Cloned checkout returned an unexpected source commit length'
  git -C "$WORK/source" diff --quiet HEAD -- ||
    fail_install 'Cloned checkout tracked files do not match HEAD'
  [ -z "$(git -C "$WORK/source" status --porcelain --untracked-files=no 2>/dev/null)" ] ||
    fail_install 'Cloned checkout tracked files are not clean at HEAD'
  DATA_SOURCE_COMMIT="$SOURCE_COMMIT"
  step_done "Checked out source commit $SOURCE_COMMIT"
  if [ "$JSON_MODE" -eq 0 ]; then
    printf 'Building source commit %s (release tag v%s has no signed Linux %s archive).\n' \
      "$SOURCE_COMMIT" "$VERSION" "$ARCH" >&2
  fi
  step_begin "Building and installing from source commit $SOURCE_COMMIT"
  set --
  if [ "$OPT_NO_SKILL" -eq 1 ]; then
    set -- "$@" --no-skill
  elif [ "$OPT_WITH_SKILL" -eq 1 ]; then
    set -- "$@" --with-skill
  fi
  if [ "$OPT_PREFIX_SET" -eq 1 ]; then
    set -- "$@" --prefix "$OPT_PREFIX"
  fi
  if ! bash "$WORK/source/scripts/build/install-local.sh" "$@" >"$WORK/source.out" 2>"$WORK/source.err"; then
    _detail="$(last_diagnostic_line "$WORK/source.err")"
    fail_install "${_detail:-Source build or installation failed}"
  fi
  if already_installed_line "$WORK/source.out"; then
    step_done "MailCLI $DATA_VERSION is already installed"
    if [ "$JSON_MODE" -eq 1 ]; then
      emit_json true
      exit 0
    fi
    printf 'MailCLI %s is already installed at %s; run mailcli update to update it\n' "$DATA_VERSION" "$DATA_BINARY_PATH"
    exit 0
  fi
  _want_src_skill=1
  [ "$OPT_NO_SKILL" -eq 0 ] || _want_src_skill=0
  parse_install_paths "$WORK/source.out" 1 "$_want_src_skill"
  if [ -z "$DATA_BINARY_PATH" ]; then
    if [ "$OPT_PREFIX_SET" -eq 1 ]; then
      _fallback_bin="$OPT_PREFIX/bin/mailcli"
    elif [ -n "${MAILCLI_BINARY_DESTINATION:-}" ]; then
      _fallback_bin="$MAILCLI_BINARY_DESTINATION"
    else
      _fallback_bin="$HOME/.local/bin/mailcli"
    fi
    if [ -x "$_fallback_bin" ]; then
      DATA_BINARY_PATH="$_fallback_bin"
    else
      fail_install 'Source installer completed without placing a mailcli executable'
    fi
  fi
  if [ -x "$DATA_BINARY_PATH" ]; then
    _ver_out="$(MAILCLI_OUTPUT=human "$DATA_BINARY_PATH" version 2>/dev/null || true)"
    case "$_ver_out" in
      'mailcli '*)
        _ver_num="${_ver_out#'mailcli '}"
        if printf '%s\n' "$_ver_num" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
          DATA_VERSION="$_ver_num"
        fi
        ;;
    esac
  fi
  step_done "Built and installed source commit $SOURCE_COMMIT"
  if [ "$JSON_MODE" -eq 1 ]; then
    emit_json true
    exit 0
  fi
  printf 'Installed MailCLI from source commit %s (release tag v%s via GitHub HTTPS; not authenticated by the release signature).\n' \
    "$SOURCE_COMMIT" "$VERSION" >&2
  emit_human_summary
  exit 0
fi

DATA_ROUTE=package
require_tools tar gzip sha256sum
step_begin "Downloading and verifying mailcli v$VERSION ($ARCH)"
stage_bounded "$ARCHIVE" 67108864 120
printf '%s  %s\n' "$DIGEST" "$ARCHIVE" >"$WORK/archive.sha256"
(cd "$WORK" && sha256sum -c archive.sha256 >/dev/null 2>&1) || fail_verify 'Archive checksum mismatch'
step_done "Verified archive checksum for v$VERSION ($ARCH)"

step_begin "Inspecting and extracting release package"
# Use a private pipe so that a decompression failure cannot be masked by head.
mkfifo "$WORK/compressed"
gzip -dc "$WORK/$ARCHIVE" 2>"$WORK/gzip.err" >"$WORK/compressed" &
decoder=$!
head -c 201326593 "$WORK/compressed" >"$WORK/package.tar"
wait "$decoder" || fail_verify 'Invalid or oversized release archive'
[ "$(wc -c <"$WORK/package.tar")" -le 201326592 ] || fail_verify 'Release archive exceeds the extraction limit'
tar -tf "$WORK/package.tar" >"$WORK/members" 2>"$WORK/tar.err" || fail_verify 'Could not list release archive members'
tar -tvf "$WORK/package.tar" >"$WORK/types" 2>"$WORK/tar.err" || fail_verify 'Could not inspect release archive entries'
awk -v root="$ROOT" '
  {
    name=$0
    sub(/\/$/, "", name)
    if (name !~ /^[A-Za-z0-9_.\/-]+$/ || name ~ /(^|\/)\.\.?($|\/)|\/\// ||
        (name != root && index(name, root "/") != 1) || seen[name]++ || ++count > 256) exit 1
  }
  END { if (!seen[root "/install.sh"] || !seen[root "/bin/mailcli"]) exit 1 }
' "$WORK/members" || fail_verify 'The archive contains missing, duplicate or unsafe package paths'
awk '
  $1 !~ /^[-d][rwxstST-]{9}$/ { exit 1 }
' "$WORK/types" || fail_verify 'The archive contains unsupported entries'
mkdir "$WORK/package"
tar -xf "$WORK/package.tar" -C "$WORK/package" 2>"$WORK/tar.err" || fail_verify 'Could not extract verified release archive'
step_done "Extracted verified release package"

step_begin "Validating native executable for v$VERSION ($ARCH)"
CANDIDATE="$WORK/package/$ROOT/bin/mailcli"
if [ ! -f "$CANDIDATE" ] || [ -L "$CANDIDATE" ] ||
  [ "$(od -An -tu1 -N20 "$CANDIDATE" | awk '{for (i=1; i<=NF; i++) b[++n]=$i} END {print b[1],b[2],b[3],b[4],b[5],b[6],b[7],b[17],b[18],b[19],b[20]}')" != "127 69 76 70 2 1 1 2 0 $ELF_MACHINE 0" ]; then
  fail_verify "The verified package must contain a native MailCLI $VERSION executable for $ARCH"
fi
CANDIDATE_VERSION="$(MAILCLI_OUTPUT=human "$CANDIDATE" version 2>/dev/null)" ||
  fail_verify "The verified package executable failed its version probe for $VERSION ($ARCH)"
[ "$CANDIDATE_VERSION" = "mailcli $VERSION" ] ||
  fail_verify "The verified package reported unexpected version (${CANDIDATE_VERSION:-empty}); expected mailcli $VERSION"
DATA_VERSION="$VERSION"
step_done "Validated mailcli $VERSION ($ARCH)"

step_begin "Installing mailcli $VERSION ($ARCH)"
PKG_IS_LEGACY=1
if grep -Fq -- '--no-skill)' "$WORK/package/$ROOT/install.sh"; then
  PKG_IS_LEGACY=0
fi
_want_bin=1
[ "$OPT_SKILL_ONLY" -eq 0 ] || _want_bin=0
_want_skill=1
[ "$OPT_NO_SKILL" -eq 0 ] || _want_skill=0
LEGACY_V1_FILE=''
if [ "$PKG_IS_LEGACY" -eq 1 ]; then
  if [ "$_want_skill" -eq 1 ]; then
    if legacy_state_dir check; then
      LEGACY_V1_FILE="$LEGACY_STATE_DIR/linux-update-skill"
      if [ -e "$LEGACY_V1_FILE" ] || [ -L "$LEGACY_V1_FILE" ]; then
        fail_install "An existing legacy Linux skill receipt occupies $LEGACY_V1_FILE; preserving it untouched. Rerun with --no-skill for a binary-only install or use a current MailCLI package."
      fi
    fi
  fi
  set --
  [ "$OPT_PREFIX_SET" -eq 0 ] || set -- "$@" --prefix "$OPT_PREFIX"
  if [ "$OPT_SKILL_ONLY" -eq 1 ]; then
    set -- "$@" --skill-only
  elif [ "$OPT_NO_SKILL" -eq 0 ]; then
    set -- "$@" --with-skill
  fi
else
  set --
  [ "$OPT_PREFIX_SET" -eq 0 ] || set -- "$@" --prefix "$OPT_PREFIX"
  [ "$OPT_NO_SKILL" -eq 0 ] || set -- "$@" --no-skill
  [ "$OPT_WITH_SKILL" -eq 0 ] || set -- "$@" --with-skill
  [ "$OPT_SKILL_ONLY" -eq 0 ] || set -- "$@" --skill-only
fi
if ! sh "$WORK/package/$ROOT/install.sh" "$@" >"$WORK/install.out" 2>"$WORK/install.err"; then
  _detail="$(last_diagnostic_line "$WORK/install.err")"
  fail_install "${_detail:-Installation failed}"
fi
if already_installed_line "$WORK/install.out"; then
  step_done "MailCLI $DATA_VERSION is already installed"
  if [ "$JSON_MODE" -eq 1 ]; then
    emit_json true
    exit 0
  fi
  printf 'MailCLI %s is already installed at %s; run mailcli update to update it\n' "$DATA_VERSION" "$DATA_BINARY_PATH"
  exit 0
fi
parse_install_paths "$WORK/install.out" "$_want_bin" "$_want_skill"
if [ "$_want_bin" -eq 1 ] && [ -z "$DATA_BINARY_PATH" ]; then
  fail_install 'Package installer completed without reporting an installed binary path'
fi
if [ "$_want_skill" -eq 1 ] && [ -z "$DATA_SKILL_PATH" ]; then
  fail_install 'Package installer completed without reporting an installed skill path'
fi
if [ "$PKG_IS_LEGACY" -eq 1 ]; then
  if [ "$_want_skill" -eq 1 ] && [ -n "$LEGACY_V1_FILE" ] && [ -e "$LEGACY_V1_FILE" ]; then
    _bind_bin="$DATA_BINARY_PATH"
    if [ -z "$_bind_bin" ]; then
      resolve_trusted_path "$(selected_binary_raw)" check ||
        fail_install 'Could not normalize selected binary destination for legacy skill receipt binding'
      _bind_bin="$RESOLVED_PATH"
    fi
    bind_legacy_v1_to_v2 "$LEGACY_STATE_DIR" "$LEGACY_V1_FILE" "$_bind_bin" "$DATA_SKILL_PATH" ||
      fail_install 'Could not bind newly created legacy skill receipt to scoped v2 state'
  elif [ "$OPT_NO_SKILL" -eq 1 ]; then
    resolve_trusted_path "$(selected_skill_raw)" check ||
      fail_install 'Could not normalize skill destination for scoped opt-out policy'
    write_legacy_opt_out_v2 "$DATA_BINARY_PATH" "$RESOLVED_PATH" ||
      fail_install 'Could not record scoped --no-skill opt-out policy'
  fi
fi
step_done "Installed mailcli $VERSION ($ARCH)"

if [ "$JSON_MODE" -eq 1 ]; then
  emit_json true
  exit 0
fi
emit_human_summary
exit 0
