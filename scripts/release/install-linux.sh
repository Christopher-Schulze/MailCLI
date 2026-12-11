#!/bin/sh
set -eu
umask 077
export LC_ALL=C

PACKAGE="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd -P)"
PREFIX="${HOME}/.local"
PREFIX_SET=0
SKILL="${MAILCLI_SKILL_DESTINATION:-${HOME}/.agents/skills/mailcli}"
INSTALL_BINARY=1
INSTALL_SKILL=1
OPT_OUT_SKILL=0
EXPLICIT_WITH_SKILL=0
EXPLICIT_SKILL_ONLY=0
usage() {
  printf 'Usage: install.sh [--prefix ABSOLUTE_PATH] [--with-skill|--no-skill|--skill-only]\n' >&2
  exit 2
}
while [ "$#" -gt 0 ]; do
  case "$1" in
    --prefix) [ "$#" -ge 2 ] || usage; PREFIX="$2"; PREFIX_SET=1; shift ;;
    --with-skill) EXPLICIT_WITH_SKILL=1 ;;
    --no-skill) OPT_OUT_SKILL=1; INSTALL_SKILL=0 ;;
    --skill-only) EXPLICIT_SKILL_ONLY=1; INSTALL_SKILL=1; INSTALL_BINARY=0 ;;
    *) usage ;;
  esac
  shift
done
if [ "$OPT_OUT_SKILL" -eq 1 ] && { [ "$EXPLICIT_WITH_SKILL" -eq 1 ] || [ "$EXPLICIT_SKILL_ONLY" -eq 1 ]; }; then
  printf 'Cannot combine --no-skill with --with-skill or --skill-only\n' >&2
  exit 2
fi
if [ "$EXPLICIT_WITH_SKILL" -eq 1 ] && [ "$EXPLICIT_SKILL_ONLY" -eq 1 ]; then
  printf 'Cannot combine --with-skill and --skill-only\n' >&2
  exit 2
fi
if [ "$PREFIX_SET" -eq 1 ] && [ -n "${MAILCLI_BINARY_DESTINATION:-}" ] && [ "$MAILCLI_BINARY_DESTINATION" != "${PREFIX}/bin/mailcli" ]; then
  printf 'Cannot combine --prefix with a different MAILCLI_BINARY_DESTINATION\n' >&2
  exit 2
fi

MACHINE="$(uname -m)"
case "${MACHINE}" in
  x86_64) ARCH=amd64; ELF_MACHINE=62 ;;
  aarch64) ARCH=arm64; ELF_MACHINE=183 ;;
  *) printf 'Unsupported Linux CPU: %s\n' "${MACHINE}" >&2; exit 2 ;;
esac
PACKAGE_NAME="${PACKAGE##*/}"
VERSION="${PACKAGE_NAME#mailcli_}"
VERSION="${VERSION%_linux_"$ARCH"}"
if [ "$(uname -s)" != Linux ] || [ "${PACKAGE_NAME}" != "mailcli_${VERSION}_linux_${ARCH}" ] ||
  ! printf '%s\n' "${VERSION}" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$'; then
  printf 'Extract the verified package for the current Linux architecture before installation\n' >&2
  exit 2
fi
BINARY="${MAILCLI_BINARY_DESTINATION:-${PREFIX}/bin/mailcli}"
OWNER="$(id -u)"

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

prepare_destination() {
  walk_private_parent "$1" "$2" || return 1
  resolved="$walk_dir/$walk_name"
  case "${3:-absent}" in
    absent)
      [ ! -e "$resolved" ] && [ ! -L "$resolved" ]
      ;;
    allow_existing_file)
      if [ -L "$resolved" ]; then
        return 1
      fi
      if [ -e "$resolved" ]; then
        [ -f "$resolved" ] || return 1
        _meta="$(stat -c '%u:%a' -- "$resolved")" || return 1
        [ "${_meta%:*}" = "$OWNER" ] && [ $((0${_meta#*:} & 022)) -eq 0 ] || return 1
      fi
      ;;
    allow_any)
      ;;
    *)
      return 1
      ;;
  esac
}

destination() {
  if ! prepare_destination "$1" "$2" "${3:-absent}"; then
    printf 'Choose a new path under a private directory (for example %s/.local): %s\n' "$HOME" "$1" >&2
    return 1
  fi
  printf '%s\n' "$resolved"
}

sha256_string() {
  digest="$(printf '%s' "$1" | sha256sum)" || return 1
  digest="${digest%% *}"
  case "$digest" in *[!0-9a-f]*) return 1 ;; esac
  [ "${#digest}" -eq 64 ] || return 1
  printf '%s\n' "$digest"
}

# absent PATH succeeds when nothing is at PATH, not even a dangling link.
absent() {
  [ ! -e "$1" ] && [ ! -L "$1" ]
}

# inspect_receipt PATH sets receipt_mode, receipt_binary and receipt_skill from
# a valid receipt of the caller that is stored under the key of its binary.
inspect_receipt() {
  [ -f "$1" ] && [ ! -L "$1" ] || return 1
  _meta="$(stat -c '%u:%a:%h:%s' -- "$1")" || return 1
  [ "${_meta%:*}" = "$OWNER:600:1" ] && [ "${_meta##*:}" -le 16384 ] || return 1
  {
    IFS= read -r receipt_version && IFS= read -r receipt_mode && IFS= read -r receipt_binary &&
      IFS= read -r receipt_skill && IFS= read -r _ && ! IFS= read -r _
  } <"$1" || return 1
  [ "$receipt_version" = 2 ] && [ "${1##*/}" = "linux-update-skill-$(sha256_string "$receipt_binary")" ]
}

# stale_receipt PATH succeeds when everything the receipt names is gone and no
# skill update is pending. An installation publishes its receipt last, so a
# running one never looks stale.
stale_receipt() {
  inspect_receipt "$1" && absent "$1-pending" && absent "$receipt_binary" || return 1
  case "$receipt_mode" in
    opt_out) ;;
    managed) absent "$receipt_skill" ;;
    *) return 1 ;;
  esac
}

# stale_claim PATH succeeds when the installation that published the owner
# claim is gone. A running or interrupted one still has its receipt stage.
stale_claim() {
  [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c '%u:%a' -- "$1")" = "$OWNER:700" ] || return 1
  [ -f "$1/journal" ] && [ ! -L "$1/journal" ] || return 1
  {
    IFS= read -r claim_version && IFS= read -r claim_binary && IFS= read -r _ && IFS= read -r claim_skill &&
      IFS= read -r _ && IFS= read -r _ && IFS= read -r _ && IFS= read -r _ && IFS= read -r claim_stage
  } <"$1/journal" || return 1
  [ "$claim_version" = 1 ] && [ "${1##*/}" = "linux-update-skill-owner-$(sha256_string "$claim_skill")" ] || return 1
  absent "$claim_binary" && absent "$claim_skill" && absent "$claim_stage"
}

# discard_stale CHECK PATH moves PATH into the private receipt stage, which the
# exit cleanup deletes, if CHECK finds it stale. Keeping it there until then
# keeps its inode in use: an object that a parallel run publishes at PATH
# meanwhile has another one, goes back and stops this run.
discard_stale() {
  _stale_id="$(stat -c '%d:%i' -- "$2" 2>/dev/null)" || return 0
  "$1" "$2" || return 0
  _discarded="$RECEIPT_STAGE/stale/${2##*/}"
  mv -T -- "$2" "$_discarded" 2>/dev/null || return 0
  [ "$(stat -c '%d:%i' -- "$_discarded")" != "$_stale_id" ] || return 0
  mv -T -n -- "$_discarded" "$2"
  printf 'Another MailCLI installation is running and just published %s; run the installer again after it has finished\n' "$2" >&2
  exit 1
}

# refuse_half_deleted BINARY stops when only the binary or only the skill of
# the managed installation at the resolved BINARY is left.
refuse_half_deleted() {
  _own="$state_base/mailcli/linux-update-skill-$(sha256_string "$1")"
  inspect_receipt "$_own" && [ "$receipt_mode" = managed ] && absent "$_own-pending" || return 0
  if absent "$1" && ! absent "$receipt_skill"; then
    printf 'MailCLI is missing at %s, but its skill %s is still there; delete or move the skill, then run the installer again; accounts, mail and drafts stay\n' "$1" "$receipt_skill" >&2
    exit 1
  fi
  if ! absent "$1" && absent "$receipt_skill"; then
    printf 'MailCLI is installed at %s, but its skill %s is missing; delete %s and run the installer again; accounts, mail and drafts stay\n' "$1" "$receipt_skill" "$1" >&2
    exit 1
  fi
}

# check_conflicting_skill_owner ignores the receipt of a deleted installation.
check_conflicting_skill_owner() {
  _state_dir="$1"
  _own_receipt="$2"
  _skill_target="$3"
  [ -d "$_state_dir" ] || return 0
  for _cand in "$_state_dir"/linux-update-skill-*; do
    [ -e "$_cand" ] || continue
    _base="${_cand##*/}"
    case "$_base" in
      *-pending|linux-update-skill-owner-*|"$_own_receipt") continue ;;
    esac
    [ -f "$_cand" ] && [ ! -L "$_cand" ] || continue
    ! stale_receipt "$_cand" || continue
    if MAILCLI_WANT="$_skill_target" awk '
      NR == 1 { v = $0 }
      NR == 2 { m = $0 }
      NR == 4 { s = $0 }
      END { exit !(NR == 5 && v == "2" && m == "managed" && s == ENVIRON["MAILCLI_WANT"]) }
    ' "$_cand"; then
      printf 'Another MailCLI installation already manages %s (receipt %s); pass --no-skill or set MAILCLI_SKILL_DESTINATION to a different private path\n' "$_skill_target" "$_cand" >&2
      return 1
    fi
  done
  return 0
}

is_matching_opt_out_receipt() {
  _path="$1"
  _want_bin="$2"
  _want_skill="$3"
  [ -f "$_path" ] && [ ! -L "$_path" ] || return 1
  _meta="$(stat -c '%u:%a:%h:%s' -- "$_path")" || return 1
  [ "${_meta%:*}" = "$OWNER:600:1" ] && [ "${_meta##*:}" -le 16384 ] || return 1
  MAILCLI_BINARY="$_want_bin" MAILCLI_SKILL="$_want_skill" awk '
    NR == 1 { v = $0 }
    NR == 2 { m = $0 }
    NR == 3 { b = $0 }
    NR == 4 { s = $0 }
    NR == 5 { d = $0 }
    END { exit !(NR == 5 && v == "2" && m == "opt_out" &&
      b == ENVIRON["MAILCLI_BINARY"] && s == ENVIRON["MAILCLI_SKILL"] && d == "") }
  ' "$_path"
}

# matches_identity PATH KIND ID succeeds when PATH is the unlinked file (f) or
# directory (d) whose device:inode is ID.
matches_identity() {
  [ ! -L "$1" ] || return 1
  case "$2" in
    f) [ -f "$1" ] ;;
    *) [ -d "$1" ] ;;
  esac || return 1
  [ "$(stat -c '%d:%i' -- "$1")" = "$3" ]
}

# recover_interrupted_install removes what a hard-stopped earlier attempt
# published for this skill path, after proving every object against the
# journal in its owner claim. The attempt's receipt stage still exists only
# when its exit cleanup never ran. Anything unproven is left for the checks
# that follow.
recover_interrupted_install() {
  [ "$INSTALL_SKILL" -eq 1 ] || return 0
  prepare_destination "$SKILL" check allow_any || return 0
  _skill="$resolved"
  prepare_destination "$state_base/mailcli/journal" check allow_any || return 0
  _state="${resolved%/*}"
  _key="$(sha256_string "$_skill")" || return 0
  _claim="$_state/linux-update-skill-owner-$_key"
  [ -d "$_claim" ] && [ ! -L "$_claim" ] && [ "$(stat -c '%u:%a' -- "$_claim")" = "$OWNER:700" ] || return 0
  if [ ! -e "$_claim/journal" ] && [ ! -L "$_claim/journal" ]; then
    # A claim without a journal published nothing of an attempt by this
    # installer; it is removed only while no receipt manages the skill path.
    if check_conflicting_skill_owner "$_state" '' "$_skill" 2>/dev/null && rmdir -- "$_claim" 2>/dev/null; then
      printf 'Removed the empty owner claim %s of an interrupted MailCLI installation\n' "$_claim" >&2
    fi
    return 0
  fi
  [ -f "$_claim/journal" ] && [ ! -L "$_claim/journal" ] || return 0
  {
    IFS= read -r _version && IFS= read -r _binary && IFS= read -r _binary_id && IFS= read -r _journal_skill &&
      IFS= read -r _skill_id && IFS= read -r _receipt && IFS= read -r _binary_stage &&
      IFS= read -r _skill_stage && IFS= read -r _receipt_stage
  } <"$_claim/journal" || return 0
  [ "$_version" = 1 ] && [ "$_journal_skill" = "$_skill" ] || return 0
  case "$_skill_id" in ''|*[!0-9:]*) return 0 ;; esac
  case "$_binary_id" in *[!0-9:]*) return 0 ;; esac
  case "$_receipt" in "$_state"/linux-update-skill-*) ;; *) return 0 ;; esac
  case "$_receipt_stage" in "$_state"/.mailcli-skill-receipt.????????) ;; *) return 0 ;; esac
  case "$_skill_stage" in "${_skill%/*}"/.mailcli-skill.????????) ;; *) return 0 ;; esac
  if [ -n "$_binary_id" ]; then
    case "$_binary" in /*) ;; *) return 0 ;; esac
    case "$_binary_stage" in "${_binary%/*}"/.mailcli-install.????????) ;; *) return 0 ;; esac
  fi
  [ -d "$_receipt_stage" ] && [ ! -L "$_receipt_stage" ] || return 0
  # A --skill-only attempt, which records no binary, over an opt_out receipt
  # stops before it swaps that receipt, which therefore still matches this
  # binary and skill path. After any other attempt such a receipt belongs to a
  # later installation without the skill, which the normal checks report.
  { [ ! -e "$_receipt" ] && [ ! -L "$_receipt" ]; } ||
    { [ -z "$_binary_id" ] && is_matching_opt_out_receipt "$_receipt" "$_binary" "$_skill"; } || return 0
  if { [ -e "$_skill" ] || [ -L "$_skill" ]; } && ! matches_identity "$_skill" d "$_skill_id"; then
    printf 'An interrupted MailCLI installation (claim %s) left %s occupied by an object it did not publish; inspect it and remove only verified leftovers before retrying\n' "$_claim" "$_skill" >&2
    exit 1
  fi
  if [ -n "$_binary_id" ] && { [ -e "$_binary" ] || [ -L "$_binary" ]; } && ! matches_identity "$_binary" f "$_binary_id"; then
    printf 'An interrupted MailCLI installation (claim %s) left %s occupied by an object it did not publish; inspect it and remove only verified leftovers before retrying\n' "$_claim" "$_binary" >&2
    exit 1
  fi
  if [ -n "$_binary_id" ] && [ -e "$_binary" ]; then
    rm -- "$_binary"
  fi
  [ ! -e "$_skill" ] || rm -rf -- "$_skill"
  for _stage in "$_binary_stage" "$_skill_stage" "$_receipt_stage"; do
    if [ -n "$_stage" ] && [ -d "$_stage" ] && [ ! -L "$_stage" ]; then
      rm -rf -- "$_stage"
    fi
  done
  rm -f -- "$_claim/journal"
  rmdir -- "$_claim"
  printf 'Removed the leftovers of an interrupted MailCLI installation (claim %s)\n' "$_claim" >&2
}

# installed_version BINARY prints the version of a complete earlier
# installation at the resolved BINARY: its receipt names BINARY, no skill
# update is pending, and the executable reports a MailCLI release version.
# The caller counts it as this package's installation only when the bytes
# match, so a newer local build is never skipped.
# It prints "VERSION POLICY", POLICY being the receipt's skill policy
# (managed or opt_out).
installed_version() {
  _installed="$1"
  prepare_destination "$state_base/mailcli/journal" check allow_any || return 1
  _state="${resolved%/*}"
  _key="$(sha256_string "$_installed")" || return 1
  _receipt="$_state/linux-update-skill-$_key"
  [ ! -e "$_receipt-pending" ] && [ ! -L "$_receipt-pending" ] || return 1
  [ -f "$_receipt" ] && [ ! -L "$_receipt" ] || return 1
  _meta="$(stat -c '%u:%a:%h:%s' -- "$_receipt")" || return 1
  [ "${_meta%:*}" = "$OWNER:600:1" ] && [ "${_meta##*:}" -le 16384 ] || return 1
  _policy="$(MAILCLI_BINARY="$_installed" awk '
    NR == 1 { v = $0 }
    NR == 2 { m = $0 }
    NR == 3 { b = $0 }
    END { if (NR == 5 && v == "2" && (m == "managed" || m == "opt_out") && b == ENVIRON["MAILCLI_BINARY"]) print m; else exit 1 }
  ' "$_receipt")" || return 1
  _reported="$(MAILCLI_OUTPUT=human "$_installed" version 2>/dev/null)" || return 1
  printf '%s\n' "$_reported" | grep -Eqx 'mailcli [0-9]+\.[0-9]+\.[0-9]+' || return 1
  printf '%s %s\n' "${_reported#mailcli }" "$_policy"
}

BINARY_STAGE=''
SKILL_STAGE=''
RECEIPT_STAGE=''
RECEIPT=''
RECEIPT_ID=''
OWNER_CLAIM=''
OWNER_CLAIM_ID=''
OWNER_CLAIM_PUBLISHED=0
SKILL_PUBLISHED=0
REPLACE_OPT_OUT_RECEIPT=0
COMPLETE=0
cleanup() {
  if [ -n "$RECEIPT_ID" ] && [ -f "$RECEIPT" ] && [ ! -L "$RECEIPT" ] &&
    [ "$(stat -c '%d:%i' -- "$RECEIPT")" = "$RECEIPT_ID" ]; then
    COMPLETE=1
  fi
  if [ "$COMPLETE" -eq 0 ]; then
    if [ -n "$BINARY_STAGE" ] && [ "$BINARY" -ef "$BINARY_STAGE/mailcli" ]; then
      rm -- "$BINARY"
    fi
    if [ "$SKILL_PUBLISHED" -eq 1 ] && [ ! -L "$SKILL" ] &&
      [ "$(stat -c '%d:%i' -- "$SKILL")" = "$SKILL_ID" ]; then
      rm -rf -- "$SKILL"
    fi
    if [ "$OWNER_CLAIM_PUBLISHED" -eq 1 ] && [ ! -L "$OWNER_CLAIM" ] &&
      [ "$(stat -c '%d:%i' -- "$OWNER_CLAIM")" = "$OWNER_CLAIM_ID" ]; then
      rm -f -- "$OWNER_CLAIM/journal"
      rmdir -- "$OWNER_CLAIM"
    fi
  fi
  [ -z "$BINARY_STAGE" ] || rm -rf -- "$BINARY_STAGE"
  [ -z "$SKILL_STAGE" ] || rm -rf -- "$SKILL_STAGE"
  [ -z "$RECEIPT_STAGE" ] || rm -rf -- "$RECEIPT_STAGE"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

case "${XDG_STATE_HOME:-}" in
  /*) state_base="$XDG_STATE_HOME" ;;
  *) state_base="$HOME/.local/state" ;;
esac
STATE_HINT="$state_base/mailcli"
recover_interrupted_install
if [ "$INSTALL_BINARY" -eq 1 ]; then
  if ! prepare_destination "$BINARY" check absent; then
    if [ -e "$BINARY" ] || [ -L "$BINARY" ]; then
      if prepare_destination "$BINARY" check allow_existing_file &&
        installed="$resolved" && existing="$(installed_version "$installed")"; then
        if ! cmp -s -- "$PACKAGE/bin/mailcli" "$installed"; then
          printf 'MailCLI %s is installed at %s; run mailcli update to replace it\n' "${existing% *}" "$installed" >&2
          exit 1
        fi
        if [ "$INSTALL_SKILL" -eq 1 ] && [ "${existing#* }" = opt_out ]; then
          printf 'MailCLI %s is already installed at %s without the skill; add the skill with --skill-only\n' "${existing% *}" "$installed" >&2
          exit 1
        fi
        [ "$INSTALL_SKILL" -eq 0 ] || refuse_half_deleted "$installed"
        # The requested end state exists: report it and succeed.
        printf 'MailCLI %s is already installed at %s; run mailcli update to update it\n' "${existing% *}" "$installed"
        exit 0
      fi
      if prepare_destination "$BINARY" check allow_existing_file; then
        printf 'Binary destination is occupied (%s); choose a different destination, or if no installer is running and this is leftover from an interrupted MailCLI installation, inspect the file and %s, remove only verified leftovers, then retry\n' "$BINARY" "$STATE_HINT" >&2
      else
        printf 'Binary destination is occupied and fails the installer safety checks (%s); choose a different destination under a private directory, or if no installer is running and this is leftover from an interrupted MailCLI installation, inspect the file, its directory and %s, remove only verified leftovers, then retry\n' "$BINARY" "$STATE_HINT" >&2
      fi
    else
      printf 'Choose a new path under a private directory (for example %s/.local): %s\n' "$HOME" "$BINARY" >&2
    fi
    exit 1
  fi
  BINARY="$resolved"
else
  BINARY="$(destination "$BINARY" check allow_existing_file)"
fi
refuse_half_deleted "$BINARY"
if [ "$INSTALL_SKILL" -eq 1 ]; then
  if ! prepare_destination "$SKILL" check absent; then
    printf 'Skill destination is occupied or unsafe (%s); pass --no-skill or set MAILCLI_SKILL_DESTINATION to a different private path, or if no installer is running and this is leftover from an interrupted attempt, inspect the destination and the claims in %s and remove only verified leftovers before retrying\n' "$SKILL" "$STATE_HINT" >&2
    exit 1
  fi
  SKILL="$resolved"
else
  SKILL="$(destination "$SKILL" check allow_any)"
fi
BINARY_KEY="$(sha256_string "$BINARY")"
SKILL_KEY="$(sha256_string "$SKILL")"
RECEIPT_NAME="linux-update-skill-$BINARY_KEY"
PENDING_NAME="linux-update-skill-$BINARY_KEY-pending"
OWNER_CLAIM_NAME="linux-update-skill-owner-$SKILL_KEY"
STATE_CHECK="$(destination "$state_base/mailcli/$RECEIPT_NAME" check allow_any)"
STATE_DIR="${STATE_CHECK%/*}"
RECEIPT="$STATE_DIR/$RECEIPT_NAME"
PENDING="$STATE_DIR/$PENDING_NAME"
OWNER_CLAIM="$STATE_DIR/$OWNER_CLAIM_NAME"
if [ -e "$PENDING" ] || [ -L "$PENDING" ]; then
  printf 'An earlier MailCLI skill update for %s requires recovery; preserving %s\n' "$BINARY" "$PENDING" >&2
  exit 1
fi
if [ "$EXPLICIT_SKILL_ONLY" -eq 1 ] && is_matching_opt_out_receipt "$RECEIPT" "$BINARY" "$SKILL"; then
  REPLACE_OPT_OUT_RECEIPT=1
elif ! absent "$RECEIPT" && ! stale_receipt "$RECEIPT"; then
  if [ "$EXPLICIT_SKILL_ONLY" -eq 1 ]; then
    printf 'Existing skill policy at %s cannot be replaced by --skill-only\n' "$RECEIPT" >&2
  else
    printf 'Existing skill policy already occupies %s\n' "$RECEIPT" >&2
  fi
  exit 1
fi
if [ "$INSTALL_SKILL" -eq 1 ]; then
  check_conflicting_skill_owner "$STATE_DIR" "$RECEIPT_NAME" "$SKILL"
  if ! absent "$OWNER_CLAIM" && ! stale_claim "$OWNER_CLAIM"; then
    printf 'Another MailCLI installation already manages %s (claim %s); pass --no-skill or set MAILCLI_SKILL_DESTINATION to a different private path, or if no installer is running and this is leftover from an interrupted attempt, inspect the claim and skill path and remove only verified leftovers before retrying\n' "$SKILL" "$OWNER_CLAIM" >&2
    exit 1
  fi
fi

source="$PACKAGE/bin/mailcli"
if [ ! -f "$source" ] || [ -L "$source" ] ||
  [ "$(od -An -tu1 -N20 "$source" | awk '{for (i=1; i<=NF; i++) b[++n]=$i} END {print b[1],b[2],b[3],b[4],b[5],b[6],b[7],b[17],b[18],b[19],b[20]}')" != "127 69 76 70 2 1 1 2 0 $ELF_MACHINE 0" ] ||
  [ "$(MAILCLI_OUTPUT=human "$source" version)" != "mailcli $VERSION" ]; then
  printf 'The verified package must contain a native MailCLI %s executable for %s\n' "$VERSION" "$ARCH" >&2
  exit 1
fi
if [ "$INSTALL_BINARY" -eq 1 ]; then
  BINARY="$(destination "$BINARY" create absent)"
  BINARY_STAGE="$(mktemp -d "${BINARY%/*}/.mailcli-install.XXXXXXXX")"
  install -m 0755 -- "$source" "$BINARY_STAGE/mailcli"
  cmp -s -- "$source" "$BINARY_STAGE/mailcli"
fi
STATE_CREATED="$(destination "$STATE_DIR/$RECEIPT_NAME" create allow_any)"
STATE_DIR="${STATE_CREATED%/*}"
RECEIPT="$STATE_DIR/$RECEIPT_NAME"
OWNER_CLAIM="$STATE_DIR/$OWNER_CLAIM_NAME"
[ "$(stat -c '%a' -- "$STATE_DIR")" = 700 ] || {
  printf 'The MailCLI state directory must have mode 0700: %s\n' "$STATE_DIR" >&2
  exit 1
}
RECEIPT_STAGE="$(mktemp -d "$STATE_DIR/.mailcli-skill-receipt.XXXXXXXX")"
# The package is verified: discard what a deleted installation at this binary
# or skill path left. The claim goes before its receipt, so that a hard stop in
# between leaves a receipt that the next run discards.
mkdir -m 0700 -- "$RECEIPT_STAGE/stale"
for stale in "$STATE_DIR"/linux-update-skill-*; do
  case "${stale##*/}" in *-pending|linux-update-skill-owner-*) continue ;; esac
  stale_receipt "$stale" || continue
  if [ "$stale" = "$RECEIPT" ]; then
    [ "$REPLACE_OPT_OUT_RECEIPT" -eq 0 ] || continue
  elif [ "$INSTALL_SKILL" -eq 0 ] || [ "$receipt_mode" != managed ] || [ "$receipt_skill" != "$SKILL" ]; then
    continue
  fi
  [ "$receipt_mode" != managed ] || discard_stale stale_claim "$STATE_DIR/linux-update-skill-owner-$(sha256_string "$receipt_skill")"
  discard_stale stale_receipt "$stale"
  # Report the receipt only if this run moved it, not one that a parallel run
  # removed or replaced first.
  [ ! -e "$RECEIPT_STAGE/stale/${stale##*/}" ] ||
    printf 'Removed the receipt %s of a deleted MailCLI installation\n' "$stale" >&2
done
[ "$INSTALL_SKILL" -eq 0 ] || discard_stale stale_claim "$OWNER_CLAIM"
if [ "$INSTALL_SKILL" -eq 1 ]; then
  SKILL="$(destination "$SKILL" create absent)"
  SKILL_STAGE="$(mktemp -d "${SKILL%/*}/.mailcli-skill.XXXXXXXX")"
  [ -f "$PACKAGE/skills/mailcli/SKILL.md" ]
  cp -R -- "$PACKAGE/skills/mailcli/." "$SKILL_STAGE/"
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
  printf '2\nmanaged\n%s\n%s\n%s\n' "$BINARY" "$SKILL" "${skill_digest%% *}" >"$RECEIPT_STAGE/receipt"
  chmod 0600 -- "$RECEIPT_STAGE/receipt"
  mkdir -m 0700 -- "$RECEIPT_STAGE/owner"
  # The journal names every object this attempt publishes, so a rerun after a
  # hard stop can prove which leftovers are its own.
  journal_binary_id=''
  [ "$INSTALL_BINARY" -eq 0 ] || journal_binary_id="$(stat -c '%d:%i' -- "$BINARY_STAGE/mailcli")"
  printf '1\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n%s\n' "$BINARY" "$journal_binary_id" "$SKILL" \
    "$(stat -c '%d:%i' -- "$SKILL_STAGE")" "$RECEIPT" "$BINARY_STAGE" "$SKILL_STAGE" "$RECEIPT_STAGE" \
    >"$RECEIPT_STAGE/owner/journal"
  OWNER_CLAIM_ID="$(stat -c '%d:%i' -- "$RECEIPT_STAGE/owner")"
  OWNER_CLAIM_PUBLISHED=1
  mv -T -n -- "$RECEIPT_STAGE/owner" "$OWNER_CLAIM"
  if [ -d "$RECEIPT_STAGE/owner" ]; then
    printf 'Another MailCLI installation already manages %s (claim %s); pass --no-skill or set MAILCLI_SKILL_DESTINATION to a different private path, or if no installer is running and this is leftover from an interrupted attempt, inspect the claim and skill path and remove only verified leftovers before retrying\n' "$SKILL" "$OWNER_CLAIM" >&2
    exit 1
  fi
  check_conflicting_skill_owner "$STATE_DIR" "$RECEIPT_NAME" "$SKILL"
  SKILL_ID="$(stat -c '%d:%i' -- "$SKILL_STAGE")"
  SKILL_PUBLISHED=1
  mv -T -n -- "$SKILL_STAGE" "$SKILL"
  if [ -d "$SKILL_STAGE" ]; then
    printf 'Another installation owns %s; pass --no-skill or set MAILCLI_SKILL_DESTINATION to a different private path\n' "$SKILL" >&2
    exit 1
  fi
  SKILL_STAGE=''
else
  printf '2\nopt_out\n%s\n%s\n\n' "$BINARY" "$SKILL" >"$RECEIPT_STAGE/receipt"
  chmod 0600 -- "$RECEIPT_STAGE/receipt"
fi
if [ "$INSTALL_BINARY" -eq 1 ]; then
  if ! ln -T -- "$BINARY_STAGE/mailcli" "$BINARY"; then
    printf 'Could not publish to an unused destination: %s\n' "$BINARY" >&2
    exit 1
  fi
fi
RECEIPT_ID="$(stat -c '%d:%i' -- "$RECEIPT_STAGE/receipt")"
if [ "$REPLACE_OPT_OUT_RECEIPT" -eq 1 ]; then
  is_matching_opt_out_receipt "$RECEIPT" "$BINARY" "$SKILL"
  mv -T -- "$RECEIPT_STAGE/receipt" "$RECEIPT"
else
  ln -T -- "$RECEIPT_STAGE/receipt" "$RECEIPT"
fi
COMPLETE=1
[ "$INSTALL_SKILL" -eq 0 ] || printf 'Installed %s\n' "$SKILL"
if [ "$INSTALL_BINARY" -eq 1 ]; then
  printf 'Installed %s\n' "$BINARY"
  case ":${PATH}:" in
    *":${BINARY%/*}:"*) ;;
    *) printf 'Run %s or add %s to PATH\n' "$BINARY" "${BINARY%/*}" ;;
  esac
fi
