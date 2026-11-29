#!/bin/sh
# Run this file from a trusted MailCLI source checkout.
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
[ "$#" -ge 2 ] || fail 'Usage: sh verify-install-linux.sh [--public-key BASE64] DOWNLOAD_DIRECTORY ARCHIVE_NAME [install.sh options]'
DOWNLOADS="$1"
ARCHIVE="$2"
shift 2
[ "$(uname -s)" = Linux ] || fail 'Run the native Linux installer on a Linux host'
case "$(uname -m)" in
  x86_64) ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  *) fail 'Supported Linux architectures are x86-64 and AArch64' ;;
esac
ROOT="${ARCHIVE%.tar.gz}"
VERSION="${ROOT#mailcli_}"
VERSION="${VERSION%_linux_$ARCH}"
case "$VERSION" in ''|*[!0-9.]*) fail 'Choose the exact archive for this Linux CPU' ;; esac
[ "$ARCHIVE" = "mailcli_${VERSION}_linux_${ARCH}.tar.gz" ] &&
  printf '%s\n' "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' ||
  fail 'Choose the exact archive for this Linux CPU'
case "$(openssl version 2>/dev/null)" in
  'OpenSSL 3.'*) ;;
  *) fail 'OpenSSL 3 is required for local signature verification. Verify on a trusted workstation and transfer the verified package or executable.' ;;
esac

WORK="$(mktemp -d /tmp/mailcli-first-install.XXXXXXXX)"
trap 'rm -rf -- "$WORK"' 0
trap 'exit 1' HUP INT TERM

copy_bounded() {
  source="$DOWNLOADS/$1"
  [ -f "$source" ] && [ ! -L "$source" ] || fail "Missing regular release file: $1"
  head -c "$(($2 + 1))" -- "$source" >"$WORK/$1"
  size="$(wc -c <"$WORK/$1")"
  [ "$size" -gt 0 ] && [ "$size" -le "$2" ] || fail "Release file exceeds its bounds: $1"
}

copy_bounded SHA256SUMS 1048576
copy_bounded SHA256SUMS.sig 1024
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
  END { if (invalid || digest == "") exit 1; print digest }
' "$WORK/SHA256SUMS")" || fail 'Invalid signed manifest or missing native archive'
copy_bounded "$ARCHIVE" 67108864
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
