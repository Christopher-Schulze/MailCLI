#!/bin/sh
set -eu
umask 077
export LC_ALL=C

PACKAGE="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
PREFIX="${HOME}/.local"
SKILL="${MAILCLI_SKILL_DESTINATION:-${HOME}/.agents/skills/mailcli}"
INSTALL_BINARY=1
INSTALL_SKILL=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --prefix) [ "$#" -ge 2 ] || exit 2; PREFIX="$2"; shift ;;
    --with-skill) INSTALL_SKILL=1 ;;
    --skill-only) INSTALL_SKILL=1; INSTALL_BINARY=0 ;;
    *) printf 'Usage: install.sh [--prefix ABSOLUTE_PATH] [--with-skill|--skill-only]\n' >&2; exit 2 ;;
  esac
  shift
done

MACHINE="$(uname -m)"
case "${MACHINE}" in
  x86_64) ARCH=amd64; ELF_MACHINE=62 ;;
  aarch64) ARCH=arm64; ELF_MACHINE=183 ;;
  *) printf 'Unsupported Linux CPU: %s\n' "${MACHINE}" >&2; exit 2 ;;
esac
PACKAGE_NAME="${PACKAGE##*/}"
VERSION="${PACKAGE_NAME#mailcli_}"
VERSION="${VERSION%_linux_$ARCH}"
if [ "$(uname -s)" != Linux ] || [ "${PACKAGE_NAME}" != "mailcli_${VERSION}_linux_${ARCH}" ] ||
  ! printf '%s\n' "${VERSION}" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
  printf 'Extract the verified package for the current Linux architecture before installation\n' >&2
  exit 2
fi
BINARY="${MAILCLI_BINARY_DESTINATION:-${PREFIX}/bin/mailcli}"
OWNER="$(id -u)"

prepare_destination() {
  target="$1"
  case "$target" in
    /*) ;;
    *) return 1 ;;
  esac
  case "$target" in
    *[[:cntrl:]]*|*//*|*/./*|*/../*|*/.|*/..|*/) return 1 ;;
  esac
  name="${target##*/}"
  parent="${target%/*}"
  remaining="${parent#/}"
  current=''
  writable=0
  protected=0
  followed=0
  mode=755
  owner=0
  while [ -n "$remaining" ]; do
    part="${remaining%%/*}"
    case "$remaining" in
      */*) remaining="${remaining#*/}" ;;
      *) remaining='' ;;
    esac
    case "$part" in
      '') return 1 ;;
      .) continue ;;
      ..)
        remaining="${current%/*}${remaining:+/$remaining}"
        remaining="${remaining#/}"
        current=''; writable=0; protected=0; mode=755; owner=0
        continue
        ;;
    esac
    next="$current/$part"
    if [ -L "$next" ]; then
      link_owner="$(stat -c '%u' -- "$next")" || return 1
      [ "$link_owner" = 0 ] || [ "$link_owner" = "$OWNER" ] || return 1
      followed=$((followed + 1))
      [ "$followed" -le 40 ] || return 1
      link="$(readlink -- "$next")" || return 1
      case "$link" in ''|*[[:cntrl:]]*|*//*) return 1 ;; esac
      case "$link" in
        /*) current=''; writable=0; protected=0; mode=755; owner=0; link="${link#/}" ;;
        ./*) link="${link#./}" ;;
      esac
      remaining="${link%/}${remaining:+/$remaining}"
      remaining="${remaining#/}"
      continue
    fi
    if [ ! -e "$next" ]; then
      case "/$remaining/" in */../*) return 1 ;; esac
      [ "$writable" -eq 0 ] || [ "$protected" -eq 1 ] || return 1
      if [ "$2" = create ]; then
        mkdir -m 0700 -- "$next" || return 1
      fi
      mode=700
      owner="$OWNER"
    else
      [ -d "$next" ] || return 1
      metadata="$(stat -c '%u:%a' -- "$next")" || return 1
      owner="${metadata%:*}"
      mode="${metadata#*:}"
    fi
    [ "$owner" = 0 ] || [ "$owner" = "$OWNER" ] || return 1
    writable=$((0$mode & 022))
    if [ "$writable" -ne 0 ] && [ "$protected" -eq 0 ] && [ $((0$mode & 01000)) -eq 0 ]; then
      return 1
    fi
    if [ "$owner" = "$OWNER" ] && [ $((0$mode & 077)) -eq 0 ]; then
      protected=1
    fi
    current="$next"
  done
  [ "$owner" = "$OWNER" ] && [ "$writable" -eq 0 ] || return 1
  [ -n "$current" ] || return 1
  resolved="$current/$name"
  [ ! -e "$resolved" ] && [ ! -L "$resolved" ]
}

destination() {
  if ! prepare_destination "$1" "$2"; then
    printf 'Choose a new path under a private directory (for example %s/.local): %s\n' "$HOME" "$1" >&2
    return 1
  fi
  printf '%s\n' "$resolved"
}

BINARY_STAGE=''
SKILL_STAGE=''
RECEIPT_STAGE=''
RECEIPT=''
SKILL_PUBLISHED=0
COMPLETE=0
cleanup() {
  if [ "$COMPLETE" -eq 0 ]; then
    if [ -n "$BINARY_STAGE" ] && [ "$BINARY" -ef "$BINARY_STAGE/mailcli" ]; then
      rm -- "$BINARY"
    fi
    if [ "$SKILL_PUBLISHED" -eq 1 ] && [ ! -L "$SKILL" ] &&
      [ "$(stat -c '%d:%i' -- "$SKILL")" = "$SKILL_ID" ]; then
      rm -rf -- "$SKILL"
    fi
    if [ -n "$RECEIPT_STAGE" ] && [ "$RECEIPT" -ef "$RECEIPT_STAGE/receipt" ]; then
      rm -- "$RECEIPT"
    fi
  fi
  [ -z "$BINARY_STAGE" ] || rm -rf -- "$BINARY_STAGE"
  [ -z "$SKILL_STAGE" ] || rm -rf -- "$SKILL_STAGE"
  [ -z "$RECEIPT_STAGE" ] || rm -rf -- "$RECEIPT_STAGE"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

[ "$INSTALL_BINARY" -eq 0 ] || BINARY="$(destination "$BINARY" check)"
if [ "$INSTALL_SKILL" -eq 1 ]; then
  SKILL="$(destination "$SKILL" check)"
  case "${XDG_STATE_HOME:-}" in
    /*) state_base="$XDG_STATE_HOME" ;;
    *) state_base="$HOME/.local/state" ;;
  esac
  RECEIPT="$(destination "$state_base/mailcli/linux-update-skill" check)"
fi
source="$PACKAGE/bin/mailcli"
if [ ! -f "$source" ] || [ -L "$source" ] ||
  [ "$(od -An -tu1 -N20 "$source" | awk '{for (i=1; i<=NF; i++) b[++n]=$i} END {print b[1],b[2],b[3],b[4],b[5],b[6],b[7],b[17],b[18],b[19],b[20]}')" != "127 69 76 70 2 1 1 2 0 $ELF_MACHINE 0" ] ||
  [ "$(MAILCLI_OUTPUT=human "$source" version)" != "mailcli $VERSION" ]; then
  printf 'The verified package must contain a native MailCLI %s executable for %s\n' "$VERSION" "$ARCH" >&2
  exit 1
fi
if [ "$INSTALL_BINARY" -eq 1 ]; then
  BINARY="$(destination "$BINARY" create)"
  BINARY_STAGE="$(mktemp -d "${BINARY%/*}/.mailcli-install.XXXXXXXX")"
  install -m 0755 -- "$source" "$BINARY_STAGE/mailcli"
  cmp -s -- "$source" "$BINARY_STAGE/mailcli"
fi
if [ "$INSTALL_SKILL" -eq 1 ]; then
  SKILL="$(destination "$SKILL" create)"
  SKILL_STAGE="$(mktemp -d "${SKILL%/*}/.mailcli-skill.XXXXXXXX")"
  [ -f "$PACKAGE/skills/mailcli/SKILL.md" ]
  cp -R -- "$PACKAGE/skills/mailcli/." "$SKILL_STAGE/"
  RECEIPT="$(destination "$RECEIPT" create)"
  [ "$(stat -c '%a' -- "${RECEIPT%/*}")" = 700 ] || {
    printf 'The MailCLI state directory must have mode 0700: %s\n' "${RECEIPT%/*}" >&2
    exit 1
  }
  RECEIPT_STAGE="$(mktemp -d "${RECEIPT%/*}/.mailcli-skill-receipt.XXXXXXXX")"
  (
    cd "$SKILL_STAGE"
    find . -mindepth 1 -print >"$RECEIPT_STAGE/entries"
    sort "$RECEIPT_STAGE/entries" >"$RECEIPT_STAGE/sorted"
    while IFS= read -r entry; do
      case "$entry" in *[!A-Za-z0-9_./-]*) exit 1 ;; esac
      [ ! -L "$entry" ] || exit 1
      if [ -d "$entry" ]; then
        printf 'd  %s\n' "$entry"
      else
        [ -f "$entry" ] || exit 1
        printf 'f '
        sha256sum "$entry"
      fi
    done <"$RECEIPT_STAGE/sorted"
  ) >"$RECEIPT_STAGE/payload"
  skill_digest="$(sha256sum "$RECEIPT_STAGE/payload")"
  printf '1\n%s\n%s\n' "$SKILL" "${skill_digest%% *}" >"$RECEIPT_STAGE/receipt"
  SKILL_ID="$(stat -c '%d:%i' -- "$SKILL_STAGE")"
  SKILL_PUBLISHED=1
  mv -T -n -- "$SKILL_STAGE" "$SKILL"
  if [ -d "$SKILL_STAGE" ]; then
    printf 'Another installation owns %s\n' "$SKILL" >&2
    exit 1
  fi
  SKILL_STAGE=''
fi
if [ "$INSTALL_BINARY" -eq 1 ]; then
  if ! ln -T -- "$BINARY_STAGE/mailcli" "$BINARY"; then
    printf 'Could not publish to an unused destination: %s\n' "$BINARY" >&2
    exit 1
  fi
fi
[ "$INSTALL_SKILL" -eq 0 ] || ln -T -- "$RECEIPT_STAGE/receipt" "$RECEIPT"
COMPLETE=1
[ "$INSTALL_SKILL" -eq 0 ] || printf 'Installed %s\n' "$SKILL"
if [ "$INSTALL_BINARY" -eq 1 ]; then
  printf 'Installed %s\n' "$BINARY"
  case ":${PATH}:" in
    *":${BINARY%/*}:"*) ;;
    *) printf 'Run %s or add %s to PATH\n' "$BINARY" "${BINARY%/*}" ;;
  esac
fi
