#!/bin/sh
# Run a trusted copy of this installer.
set -eu
umask 077
export LC_ALL=C

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

PUBLIC_KEY='VjVSufeZlmmMshZYeMB9u1xKoMvRavstpFqByv8Vzqg='
if [ "${1:-}" = --public-key ]; then
  [ "$#" -ge 2 ] || fail 'An independently trusted base64 Ed25519 public key is required'
  PUBLIC_KEY="$2"
  shift 2
fi
LATEST=0
if [ "${1:-}" = --latest ]; then
  [ "$#" -eq 1 ] || fail 'Usage: sh verify-install-linux.sh [--public-key BASE64] --latest'
  LATEST=1
  shift
else
  [ "$#" -ge 2 ] || fail 'Usage: sh verify-install-linux.sh [--public-key BASE64] DOWNLOAD_DIRECTORY ARCHIVE_NAME [install.sh options]'
  DOWNLOADS="$1"
  ARCHIVE="$2"
  shift 2
fi
[ "$(uname -s)" = Linux ] || fail 'Run the native Linux installer on a Linux host'
case "$(uname -m)" in
  x86_64) ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  *) fail 'Supported Linux architectures are x86-64 and AArch64' ;;
esac

github_curl() {
  curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
    --tlsv1.2 --connect-timeout 10 --max-redirs 10 "$@"
}

if [ "$LATEST" -eq 1 ]; then
  REPOSITORY=https://github.com/Christopher-Schulze/MailCLI
  TAG_PREFIX="$REPOSITORY/releases/tag/v"
  PAGE="$(github_curl --head --max-time 30 --output /dev/null --write-out '%{url_effective}' -- "$REPOSITORY/releases/latest")" ||
    fail 'Could not resolve the latest MailCLI release'
  VERSION="${PAGE#"$TAG_PREFIX"}"
  [ "$PAGE" = "$TAG_PREFIX$VERSION" ] || fail 'Latest release did not resolve to a MailCLI tag'
  RELEASE_BASE="$REPOSITORY/releases/download/v$VERSION"
  ARCHIVE="mailcli_${VERSION}_linux_${ARCH}.tar.gz"
fi
ROOT="${ARCHIVE%.tar.gz}"
VERSION="${ROOT#mailcli_}"
VERSION="${VERSION%"_linux_$ARCH"}"
case "$VERSION" in ''|*[!0-9.]*) fail 'Choose the exact archive for this Linux CPU' ;; esac
[ "$ARCHIVE" = "mailcli_${VERSION}_linux_${ARCH}.tar.gz" ] || fail 'Choose the exact archive for this Linux CPU'
printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || fail 'Choose the exact archive for this Linux CPU'
case "$(openssl version 2>/dev/null)" in
  'OpenSSL 3.'*) ;;
  *) fail 'OpenSSL 3 is required for local signature verification. Verify on a trusted workstation and transfer the verified package or executable.' ;;
esac

WORK="$(mktemp -d /tmp/mailcli-first-install.XXXXXXXX)"
trap 'rm -rf -- "$WORK"' 0
trap 'exit 1' HUP INT TERM

if [ "$LATEST" -eq 1 ]; then
  mkfifo "$WORK/download"
fi

stage_bounded() {
  if [ "$LATEST" -eq 1 ]; then
    github_curl --max-time "$3" --max-filesize "$2" -- "$RELEASE_BASE/$1" >"$WORK/download" &
    downloader=$!
    head -c "$(($2 + 1))" "$WORK/download" >"$WORK/$1"
    wait "$downloader" || fail "Download failed or exceeded its bounds: $1"
  else
    source="$DOWNLOADS/$1"
    [ -f "$source" ] && [ ! -L "$source" ] || fail "Missing regular release file: $1"
    head -c "$(($2 + 1))" -- "$source" >"$WORK/$1"
  fi
  size="$(wc -c <"$WORK/$1")"
  [ "$size" -gt 0 ] && [ "$size" -le "$2" ] || fail "Release file exceeds its bounds: $1"
}

stage_bounded SHA256SUMS 1048576 30
stage_bounded SHA256SUMS.sig 1024 30
printf '%s' "$PUBLIC_KEY" | base64 -d >"$WORK/key.raw"
[ "$(wc -c <"$WORK/key.raw")" -eq 32 ] || fail 'Invalid Ed25519 public key'
# RFC 8410 SubjectPublicKeyInfo prefix for the 32-byte Ed25519 key.
printf '\060\052\060\005\006\003\053\145\160\003\041\000' >"$WORK/key.der"
cat "$WORK/key.raw" >>"$WORK/key.der"
base64 -d "$WORK/SHA256SUMS.sig" >"$WORK/signature" || fail 'Invalid base64 release signature'
[ "$(wc -c <"$WORK/signature")" -eq 64 ] || fail 'Invalid Ed25519 release signature'
openssl pkeyutl -verify -pubin -inkey "$WORK/key.der" -keyform DER -rawin \
  -in "$WORK/SHA256SUMS" -sigfile "$WORK/signature" >/dev/null ||
  fail 'SHA256SUMS signature does not match the trusted Ed25519 key'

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
' "$WORK/SHA256SUMS")" || fail 'Invalid signed manifest'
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
    fail "Release v$VERSION has no signed Linux $ARCH archive, and the GitHub main source fallback cannot start before cloning; missing or unavailable: $missing"
  fi
}

if [ -z "$DIGEST" ]; then
  [ "$LATEST" -eq 1 ] || fail 'The signed manifest does not list the native archive'
  preflight_source_build
  printf 'Release v%s has no signed Linux %s archive in its Ed25519-verified manifest.\n' "$VERSION" "$ARCH" >&2
  printf 'Building MailCLI from GitHub main over GitHub HTTPS (the v%s release signature verifies the manifest only, not the source checkout or build output).\n' "$VERSION" >&2
  git clone --quiet --depth 1 --branch main --single-branch --no-tags -- "$REPOSITORY.git" "$WORK/source" ||
    fail 'Could not clone the MailCLI main branch over GitHub HTTPS'
  SOURCE_COMMIT="$(git -C "$WORK/source" rev-parse --verify HEAD 2>/dev/null)" ||
    fail 'Could not resolve the exact source commit of the cloned checkout'
  case "$SOURCE_COMMIT" in
    ''|*[!0-9a-f]*) fail 'Cloned checkout returned an invalid source commit identifier' ;;
  esac
  [ "${#SOURCE_COMMIT}" -eq 40 ] || [ "${#SOURCE_COMMIT}" -eq 64 ] ||
    fail 'Cloned checkout returned an unexpected source commit length'
  git -C "$WORK/source" diff --quiet HEAD -- ||
    fail 'Cloned checkout tracked files do not match HEAD'
  [ -z "$(git -C "$WORK/source" status --porcelain --untracked-files=no 2>/dev/null)" ] ||
    fail 'Cloned checkout tracked files are not clean at HEAD'
  printf 'Building source commit %s (main branch; release tag v%s has no signed Linux %s archive).\n' \
    "$SOURCE_COMMIT" "$VERSION" "$ARCH" >&2
  MAILCLI_BUILD_OUTPUT="$WORK/source-mailcli" bash "$WORK/source/scripts/build/install-local.sh"
  printf 'Installed MailCLI from source commit %s (main branch via GitHub HTTPS; not authenticated by the v%s release signature).\n' \
    "$SOURCE_COMMIT" "$VERSION" >&2
  exit 0
fi
stage_bounded "$ARCHIVE" 67108864 120
printf '%s  %s\n' "$DIGEST" "$ARCHIVE" >"$WORK/archive.sha256"
(cd "$WORK" && sha256sum -c archive.sha256) || fail 'Archive checksum mismatch'

# Use a private pipe so that a decompression failure cannot be masked by head.
mkfifo "$WORK/compressed"
gzip -dc "$WORK/$ARCHIVE" >"$WORK/compressed" &
decoder=$!
head -c 201326593 "$WORK/compressed" >"$WORK/package.tar"
wait "$decoder" || fail 'Invalid or oversized release archive'
[ "$(wc -c <"$WORK/package.tar")" -le 201326592 ] || fail 'Release archive exceeds the extraction limit'
tar -tf "$WORK/package.tar" >"$WORK/members"
tar -tvf "$WORK/package.tar" >"$WORK/types"
awk -v root="$ROOT" '
  {
    name=$0
    sub(/\/$/, "", name)
    if (name !~ /^[A-Za-z0-9_.\/-]+$/ || name ~ /(^|\/)\.\.?($|\/)|\/\// ||
        (name != root && index(name, root "/") != 1) || seen[name]++ || ++count > 256) exit 1
  }
  END { if (!seen[root "/install.sh"] || !seen[root "/bin/mailcli"]) exit 1 }
' "$WORK/members" || fail 'The archive contains missing, duplicate or unsafe package paths'
awk '
  $1 !~ /^[-d][rwxstST-]{9}$/ { exit 1 }
' "$WORK/types" || fail 'The archive contains unsupported entries'
mkdir "$WORK/package"
tar -xf "$WORK/package.tar" -C "$WORK/package"
sh "$WORK/package/$ROOT/install.sh" "$@"
