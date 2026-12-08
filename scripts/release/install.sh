#!/usr/bin/env bash
set -euo pipefail

DEFAULT_PACKAGE_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
PACKAGE_ROOT="${MAILCLI_INSTALL_PACKAGE_ROOT:-${DEFAULT_PACKAGE_ROOT}}"
if [[ "${PACKAGE_ROOT}" != /* || "${PACKAGE_ROOT}" == "/" ||
  "${PACKAGE_ROOT}" == *$'\t'* || "${PACKAGE_ROOT}" == *$'\n'* || "${PACKAGE_ROOT}" == *$'\r'* ||
  ! -d "${PACKAGE_ROOT}" || -L "${PACKAGE_ROOT}" ]]; then
  printf 'Install package root must be a safe absolute directory: %s\n' "${PACKAGE_ROOT}" >&2
  exit 1
fi
PACKAGE_ROOT="$(cd "${PACKAGE_ROOT}" && pwd -P)"
SOURCE_BINARY="${PACKAGE_ROOT}/bin/mailcli"
SOURCE_SKILL="${PACKAGE_ROOT}/skills/mailcli"
BINARY_DESTINATION="${MAILCLI_BINARY_DESTINATION:-${HOME}/.local/bin/mailcli}"
SKILL_DESTINATION="${MAILCLI_SKILL_DESTINATION:-${HOME}/.agents/skills/mailcli}"
BINARY_BACKUP="${BINARY_DESTINATION}.mailcli-backup"
SKILL_BACKUP="${SKILL_DESTINATION}.mailcli-backup"
INSTALL_LOCK_ROOT="${HOME}/Library/Application Support/MailCLI"
INSTALL_LOCK_PATH="${INSTALL_LOCK_ROOT}/update.lock"
INSTALL_STATE_ROOT="${INSTALL_LOCK_ROOT}/install-transactions"
INSTALL_LOCK_ROOT_IDENTITY=""
INSTALL_STATE_ROOT_IDENTITY=""

TRANSACTION_DIRECTORY=""
TRANSACTION_MANIFEST=""
BINARY_STAGE=""
SKILL_STAGE=""
BINARY_SNAPSHOT=""
SKILL_SNAPSHOT=""
BINARY_STAGE_IDENTITY=""
SKILL_STAGE_IDENTITY=""
BINARY_HAD_DESTINATION=0
SKILL_HAD_DESTINATION=0
BINARY_ORIGINAL_IDENTITY=""
SKILL_ORIGINAL_IDENTITY=""
TRANSACTION_STATE=""

validate_destination() {
  local label="$1"
  local path="$2"
  if [[ "${path}" != /* || "${path}" == "/" || "${path}" == "${HOME}" ||
    "${path}" == *$'\t'* || "${path}" == *$'\n'* || "${path}" == *$'\r'* ]]; then
    printf '%s destination must be a safe absolute path: %s\n' "${label}" "${path}" >&2
    exit 1
  fi
}

path_present() {
  [[ -e "$1" || -L "$1" ]]
}

trusted_system_symlink() {
  case "$1" in
    /tmp) [[ "$(readlink "$1" 2>/dev/null)" == "private/tmp" ]] ;;
    /var) [[ "$(readlink "$1" 2>/dev/null)" == "private/var" ]] ;;
    *) return 1 ;;
  esac
}

directory_is_safe() {
  [[ -d "$1" ]] || return 1
  if [[ -L "$1" ]] && ! trusted_system_symlink "$1"; then
    return 1
  fi
}

ensure_directory_chain() {
  local path="$1"
  local current="/"
  local component
  local -a components
  if [[ "${path}" != /* || "${path}" == "/" ]]; then
    printf 'Directory path must be a safe absolute path: %s\n' "${path}" >&2
    return 1
  fi
  IFS='/' read -r -a components <<< "${path#/}"
  for component in "${components[@]}"; do
    [[ -z "${component}" ]] && continue
    current="${current%/}/${component}"
    if [[ -L "${current}" ]] && ! trusted_system_symlink "${current}"; then
      printf 'Directory path contains a symbolic link: %s\n' "${current}" >&2
      return 1
    fi
    if [[ -e "${current}" ]]; then
      if [[ ! -d "${current}" ]]; then
        printf 'Directory path is not a directory: %s\n' "${current}" >&2
        return 1
      fi
    elif ! mkdir "${current}"; then
      printf 'Create directory failed: %s\n' "${current}" >&2
      return 1
    fi
    if ! directory_is_safe "${current}"; then
      printf 'Directory changed unsafely: %s\n' "${current}" >&2
      return 1
    fi
  done
}

validate_existing_directory_chain() {
  local path="$1"
  local current="/"
  local component
  local -a components
  if [[ "${path}" != /* || "${path}" == "/" ]]; then
    return 1
  fi
  IFS='/' read -r -a components <<< "${path#/}"
  for component in "${components[@]}"; do
    [[ -z "${component}" ]] && continue
    current="${current%/}/${component}"
    if ! directory_is_safe "${current}"; then
      return 1
    fi
  done
}

sync_filesystem() {
  sync
}

path_identity() {
  stat -f '%d:%i' "$1"
}

# SHA-256 comes from the base system's LibreSSL when it proves itself on a
# known input at start, and from shasum otherwise, for the whole run; both
# print the same digest. MAILCLI_INSTALL_OPENSSL exists for the installer
# tests; the updater drops it from the environment.
DIGEST_OPENSSL="${MAILCLI_INSTALL_OPENSSL:-/usr/bin/openssl}"
DIGEST_TOOL=shasum
if [[ "${DIGEST_OPENSSL}" == /* && -x "${DIGEST_OPENSSL}" ]] &&
  [[ "$(printf abc | "${DIGEST_OPENSSL}" dgst -sha256 -r 2>/dev/null)" == \
    'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad *stdin' ]]; then
  DIGEST_TOOL=openssl
fi

# sha256_digest prints the SHA-256 of the named file, or of stdin without an
# argument, and fails unless the tool printed exactly one digest.
sha256_digest() {
  local line
  if [[ "${DIGEST_TOOL}" == openssl ]]; then
    line="$("${DIGEST_OPENSSL}" dgst -sha256 -r "$@")" || return 1
  else
    line="$(shasum -a 256 "$@")" || return 1
  fi
  line="${line%% *}"
  [[ "${#line}" == 64 && "${line}" != *[!0-9a-f]* ]] || return 1
  printf '%s\n' "${line}"
}

file_digest() {
  sha256_digest "$1"
}

# tree_listing prints shasum's "<hex>  ./NAME" line per regular file, the
# text every stored tree digest was computed from. LibreSSL prints
# "<hex> *./NAME"; its lines are rewritten only when every name is plain, so
# no escaping rule of either tool can make the listings differ.
tree_listing() {
  local listing line rewritten=""
  if [[ "${DIGEST_TOOL}" == openssl ]]; then
    listing="$(cd "$1" && find . -type f -exec "${DIGEST_OPENSSL}" dgst -sha256 -r {} +)" || return 1
    while IFS= read -r line; do
      [[ -n "${line}" ]] || continue
      if [[ "${#line}" -lt 68 || "${line:64:4}" != ' *./' || "${line:0:64}" == *[!0-9a-f]* ||
        "${line:66}" == *[!A-Za-z0-9_./-]* ]]; then
        rewritten=""
        break
      fi
      rewritten+="${line:0:64}  ${line:66}"$'\n'
    done <<<"${listing}"
    if [[ -n "${rewritten}" || -z "${listing}" ]]; then
      printf '%s' "${rewritten}"
      return
    fi
  fi
  (cd "$1" && find . -type f -exec shasum -a 256 {} +)
}

tree_digest() {
  local listing
  listing="$(tree_listing "$1")" || return 1
  printf '%s' "${listing:+${listing}$'\n'}" | LC_ALL=C sort | sha256_digest
}

# Canonical skill digests of skills/mailcli in every published macOS archive,
# v1.0.0 through v1.5.8 (18 tags, 14 distinct trees). A destination without
# an ownership receipt is replaceable only when it is one of these trees.
PUBLISHED_SKILL_DIGESTS=(
  6d036693756470cd74a72e1ab37f1c94e57856bbfde620e1f8eaff3e4482d828
  9c31a19e21e6bf75eefc78f7d16a8fa1637ec87011e0a056c013be33be503527
  521e5d701eb17fb29f3703ac8606ba7c2d4b50716c903147b953c28143823541
  47794f2b30bf47c1912b942b50c309f24752c69923655e6ffdc5c48c22b60185
  d43f45b7200eb52d8fa738801b53a1df20d3edee00074b7ca4496cd6fc669474
  e7fa5271c12638dd539ee8865690d97c3220d1faf8488bb206b0ebce083848b3
  55958841077ca6d740770a4e330a8e973c451d97d07dc506ceb5258e346a7d5f
  b2bb577629f6fdaf6125b420140d9ac49b30a3565cff2d4c8088df45d703bd77
  7e3b096cc1d5528f99cd0cf21b70d2dc1971564c1eaca438dcd76e2d3f7fd50a
  e4255b45808fb097fe2ba121e949e500971ccd750bf112c5e04bfe86b050ab8e
  302c6065fd21670edb4f617a4c18ffa18ac55fb1c300702a3b90c3392fadd198
  e173ba64fa0ae03f2f36162ce925c6b7795ed2522f309cf72772ca9e1ce2f77d
  13ff031f1e98ae49b748cf31b19a070f1c92f5c0e97d3a2947c120ed9f3ff586
  9420b64db8bbb469dfa1e3236a4a6fb90fb4edc430b6e786813a4f917cc18ebb
)

# skill_entries prints the canonical skill listing that managedSkillDigest and
# the Linux installer hash: "d  ./NAME" per directory and "f SHA256  ./NAME" per
# regular file, in bytewise name order. Any other entry type or name fails; an
# unreadable file is named on stderr and fails with status 3.
#
# All file digests come from one shasum process; its output follows the sorted
# argument order and omits a file it cannot read, which the walk below names.
skill_entries() {
  (
    cd "$1" || exit 1
    listing="$(find . -mindepth 1 -print | LC_ALL=C sort)" || exit 1
    [[ -n "${listing}" ]] || exit 0
    entries=()
    files=()
    while IFS= read -r entry; do
      case "${entry}" in ./*) ;; *) exit 1 ;; esac
      case "${entry}" in *[!A-Za-z0-9_./-]*) exit 1 ;; esac
      if [[ -L "${entry}" ]]; then
        exit 1
      elif [[ -d "${entry}" ]]; then
        entries+=("d ${entry}")
      elif [[ -f "${entry}" ]]; then
        entries+=("f ${entry}")
        files+=("${entry}")
      else
        exit 1
      fi
    done <<<"${listing}"
    digests=()
    if ((${#files[@]} > 0)); then
      if [[ "${DIGEST_TOOL}" == openssl ]]; then
        # Every name passed the plain-name check above, so LibreSSL's
        # "<hex> *./NAME" maps to shasum's "<hex>  ./NAME" without escaping.
        while IFS= read -r line; do
          [[ "${line:64:2}" == ' *' ]] && line="${line:0:64}  ${line:66}"
          digests+=("${line}")
        done < <("${DIGEST_OPENSSL}" dgst -sha256 -r "${files[@]}")
      else
        while IFS= read -r line; do
          digests+=("${line}")
        done < <(shasum -a 256 "${files[@]}")
      fi
    fi
    index=0
    for entry in "${entries[@]}"; do
      name="${entry#? }"
      if [[ "${entry}" == "d "* ]]; then
        printf 'd  %s\n' "${name}"
        continue
      fi
      line="${digests[index]:-}"
      if [[ "${line#*  }" != "${name}" || -z "${line%%  *}" ]]; then
        printf 'Could not read %s/%s\n' "$1" "${name#./}" >&2
        exit 3
      fi
      printf 'f %s  %s\n' "${line%%  *}" "${name}"
      index=$((index + 1))
    done
  )
}

skill_digest() {
  local entries
  entries="$(skill_entries "$1")" || return
  [[ -n "${entries}" ]] || return 1
  printf '%s\n' "${entries}" | sha256_digest
}

skill_receipt_path() {
  printf '%s/skill-receipt-%s' "${INSTALL_LOCK_ROOT}" "$(printf '%s' "$1" | sha256_digest)"
}

skill_receipt_matches() {
  local digest="$1"
  local receipt
  receipt="$(skill_receipt_path "${SKILL_DESTINATION}")"
  [[ -f "${receipt}" && ! -L "${receipt}" && -O "${receipt}" ]] || return 1
  MAILCLI_RECEIPT_SKILL="${SKILL_DESTINATION}" MAILCLI_RECEIPT_DIGEST="${digest}" awk '
    NR == 1 { version = $0 }
    NR == 2 { mode = $0 }
    NR == 4 { skill = $0 }
    NR == 5 { digest = $0 }
    END {
      exit !(NR == 5 && version == "2" && mode == "managed" &&
        skill == ENVIRON["MAILCLI_RECEIPT_SKILL"] && digest == ENVIRON["MAILCLI_RECEIPT_DIGEST"])
    }' "${receipt}"
}

# skill_destination_is_managed accepts the tree a receipt of this installer
# recorded for the destination, or an unmodified published tree.
skill_destination_is_managed() {
  local digest published
  digest="$(skill_digest "${SKILL_DESTINATION}")" || return
  if skill_receipt_matches "${digest}"; then
    return 0
  fi
  for published in "${PUBLISHED_SKILL_DIGESTS[@]}"; do
    [[ "${digest}" != "${published}" ]] || return 0
  done
  return 1
}

# first_unrecognized_skill_entry names the first destination path the release
# skill does not have, else the first entry whose type or content differs.
first_unrecognized_skill_entry() {
  local destination_entries source_entries source_paths line
  if ! destination_entries="$(skill_entries "${SKILL_DESTINATION}")"; then
    printf 'an entry that is not a plain file or directory with a portable name'
    return
  fi
  source_entries="$(skill_entries "${SOURCE_SKILL}")" || source_entries=""
  source_paths="$(while IFS= read -r line; do printf '%s\n' "${line#*  }"; done <<<"${source_entries}")"
  while IFS= read -r line; do
    if [[ -n "${line}" ]] && ! grep -Fxq -- "${line#*  }" <<<"${source_paths}"; then
      printf '%s' "${line#*  }"
      return
    fi
  done <<<"${destination_entries}"
  while IFS= read -r line; do
    if [[ -n "${line}" ]] && ! grep -Fxq -- "${line}" <<<"${source_entries}"; then
      printf '%s, which differs from this release' "${line#*  }"
      return
    fi
  done <<<"${destination_entries}"
  printf 'none; entries of a MailCLI-installed version are missing'
}

# write_skill_receipt records the committed skill tree as MailCLI-managed. A
# committed transaction writes it before cleanup, so recovery repeats it.
write_skill_receipt() {
  local digest temporary
  verify_install_lock || return 1
  digest="$(skill_digest "${SKILL_DESTINATION}")" || return 1
  temporary="$(mktemp "${INSTALL_LOCK_ROOT}/.skill-receipt.XXXXXX")" || return 1
  if ! printf '2\nmanaged\n%s\n%s\n%s\n' "${BINARY_DESTINATION}" "${SKILL_DESTINATION}" "${digest}" >"${temporary}" ||
    ! chmod 0600 "${temporary}" || ! mv -f "${temporary}" "$(skill_receipt_path "${SKILL_DESTINATION}")"; then
    rm -f "${temporary}"
    return 1
  fi
  sync_filesystem
}

verify_install_lock() {
  local paths=("${INSTALL_LOCK_ROOT}" "${INSTALL_LOCK_PATH}") identities="" root_identity="" lock_identity="" state_identity=""
  [[ -z "${INSTALL_STATE_ROOT_IDENTITY}" ]] || paths+=("${INSTALL_STATE_ROOT}")
  # One stat process reads the identities of the installer-chosen roots. A
  # path with a newline, a failed read or a short answer falls back to one
  # read per path, which reports and fails exactly as before.
  if [[ "${paths[*]}" != *$'\n'* ]] && identities="$(stat -f '%d:%i' "${paths[@]}" 2>/dev/null)"; then
    {
      IFS= read -r root_identity || true
      IFS= read -r lock_identity || true
      IFS= read -r state_identity || true
    } <<<"${identities}"
  fi
  if [[ -z "${lock_identity}" || (-n "${INSTALL_STATE_ROOT_IDENTITY}" && -z "${state_identity}") ]]; then
    root_identity="$(path_identity "${INSTALL_LOCK_ROOT}")"
    lock_identity="$(path_identity "${INSTALL_LOCK_PATH}")"
    state_identity=""
    [[ -z "${INSTALL_STATE_ROOT_IDENTITY}" ]] || state_identity="$(path_identity "${INSTALL_STATE_ROOT}")"
  fi
  if ! validate_existing_directory_chain "${INSTALL_LOCK_ROOT}" ||
    [[ "${root_identity}" != "${INSTALL_LOCK_ROOT_IDENTITY}" ||
      ! -f "${INSTALL_LOCK_PATH}" || -L "${INSTALL_LOCK_PATH}" ||
      ! -O "${INSTALL_LOCK_PATH}" ||
      "${lock_identity}:1" != "$(stat -f '%d:%i:%l' <&9)" ]]; then
    printf 'Installer lock identity changed; retaining transaction evidence\n' >&2
    return 1
  fi
  if [[ -n "${INSTALL_STATE_ROOT_IDENTITY}" ]] &&
    { ! directory_is_safe "${INSTALL_STATE_ROOT}" ||
      [[ "${state_identity}" != "${INSTALL_STATE_ROOT_IDENTITY}" ]]; }; then
    printf 'Installer transaction directory identity changed; retaining evidence\n' >&2
    return 1
  fi
}

acquire_install_lock() {
  ensure_directory_chain "${INSTALL_LOCK_ROOT}" || return 1
  [[ -O "${INSTALL_LOCK_ROOT}" ]] || return 1
  chmod 0700 "${INSTALL_LOCK_ROOT}" || return 1
  INSTALL_LOCK_ROOT_IDENTITY="$(path_identity "${INSTALL_LOCK_ROOT}")"
  if [[ -n "${MAILCLI_INSTALL_LOCK_FD:-}" ]]; then
    if [[ "${MAILCLI_INSTALL_LOCK_FD}" != 3 ]] || ! exec 9<&3; then
      printf 'Installer inherited lock descriptor is invalid\n' >&2
      return 1
    fi
  else
    if ! path_present "${INSTALL_LOCK_PATH}"; then
      (umask 077; set -C; : >"${INSTALL_LOCK_PATH}") 2>/dev/null ||
        [[ -f "${INSTALL_LOCK_PATH}" ]] || return 1
    fi
    if [[ ! -f "${INSTALL_LOCK_PATH}" || -L "${INSTALL_LOCK_PATH}" ||
      ! -O "${INSTALL_LOCK_PATH}" ]]; then
      printf 'Installer lock must be an owned regular file\n' >&2
      return 1
    fi
    exec 9<>"${INSTALL_LOCK_PATH}" || return 1
  fi
  verify_install_lock || return 1
  chmod 0600 "${INSTALL_LOCK_PATH}" || return 1
  # Descriptor mode retains the inode and lock until its last owner closes it.
  # An inherited updater descriptor shares the existing flock, avoiding deadlock.
  if ! /usr/bin/lockf -s -t 30 9; then
    printf 'Another MailCLI installation holds the lock; wait exceeded 30 seconds\n' >&2
    return 1
  fi
  verify_install_lock
}

manifest_path_is_safe() {
  local path="$1"
  [[ "${path}" == /* && "${path}" != "/" ]] || return 1
  [[ "${path}" != *$'\t'* && "${path}" != *$'\n'* && "${path}" != *$'\r'* ]] || return 1
  [[ "${path}" != */../* && "${path}" != */.. ]] || return 1
}

manifest_write() {
  local state="$1"
  local temporary="${TRANSACTION_DIRECTORY}/manifest.tmp"
  verify_install_lock || return 1
  {
    printf 'mailcli-install-v1\n'
    printf 'state\t%s\n' "${state}"
    printf 'binary_destination\t%s\n' "${BINARY_DESTINATION}"
    printf 'skill_destination\t%s\n' "${SKILL_DESTINATION}"
    printf 'binary_stage\t%s\n' "${BINARY_STAGE}"
    printf 'skill_stage\t%s\n' "${SKILL_STAGE}"
    printf 'binary_stage_identity\t%s\n' "${BINARY_STAGE_IDENTITY}"
    printf 'skill_stage_identity\t%s\n' "${SKILL_STAGE_IDENTITY}"
    printf 'binary_had_destination\t%s\n' "${BINARY_HAD_DESTINATION}"
    printf 'skill_had_destination\t%s\n' "${SKILL_HAD_DESTINATION}"
    printf 'binary_original_identity\t%s\n' "${BINARY_ORIGINAL_IDENTITY}"
    printf 'skill_original_identity\t%s\n' "${SKILL_ORIGINAL_IDENTITY}"
  } >"${temporary}" || return 1
  chmod 0600 "${temporary}" || return 1
  TRANSACTION_STATE="${state}"
  # An identical journal publishes nothing; the next changed journal syncs
  # everything written since, before any destination is touched.
  if [[ -f "${TRANSACTION_MANIFEST}" && ! -L "${TRANSACTION_MANIFEST}" ]] &&
    cmp -s "${temporary}" "${TRANSACTION_MANIFEST}"; then
    rm -f "${temporary}" || return 1
    return 0
  fi
  mv -f "${temporary}" "${TRANSACTION_MANIFEST}" || return 1
  sync_filesystem
}

read_manifest() {
  local transaction="$1"
  local header key value extra
  local have_state=0
  local have_binary_destination=0
  local have_skill_destination=0
  local have_binary_stage=0
  local have_skill_stage=0
  local have_binary_stage_identity=0
  local have_skill_stage_identity=0
  local have_binary_had=0
  local have_skill_had=0
  local have_binary_original=0
  local have_skill_original=0
  TRANSACTION_DIRECTORY="${transaction}"
  TRANSACTION_MANIFEST="${transaction}/manifest"
  BINARY_STAGE=""
  SKILL_STAGE=""
  BINARY_STAGE_IDENTITY=""
  SKILL_STAGE_IDENTITY=""
  BINARY_HAD_DESTINATION=0
  SKILL_HAD_DESTINATION=0
  BINARY_ORIGINAL_IDENTITY=""
  SKILL_ORIGINAL_IDENTITY=""
  TRANSACTION_STATE=""
  [[ -f "${TRANSACTION_MANIFEST}" && ! -L "${TRANSACTION_MANIFEST}" ]] || return 1
  IFS= read -r header <"${TRANSACTION_MANIFEST}" || return 1
  [[ "${header}" == "mailcli-install-v1" ]] || return 1
  while IFS=$'\t' read -r key value extra; do
    if [[ "${key}" == "mailcli-install-v1" && -z "${value}" && -z "${extra}" ]]; then
      continue
    fi
    [[ -z "${extra}" ]] || return 1
    case "${key}" in
      state)
        [[ "${have_state}" -eq 0 ]] || return 1
        TRANSACTION_STATE="${value}"
        have_state=1
        ;;
      binary_destination)
        [[ "${have_binary_destination}" -eq 0 ]] || return 1
        BINARY_DESTINATION="${value}"
        have_binary_destination=1
        ;;
      skill_destination)
        [[ "${have_skill_destination}" -eq 0 ]] || return 1
        SKILL_DESTINATION="${value}"
        have_skill_destination=1
        ;;
      binary_stage)
        [[ "${have_binary_stage}" -eq 0 ]] || return 1
        BINARY_STAGE="${value}"
        have_binary_stage=1
        ;;
      skill_stage)
        [[ "${have_skill_stage}" -eq 0 ]] || return 1
        SKILL_STAGE="${value}"
        have_skill_stage=1
        ;;
      binary_stage_identity)
        [[ "${have_binary_stage_identity}" -eq 0 ]] || return 1
        BINARY_STAGE_IDENTITY="${value}"
        have_binary_stage_identity=1
        ;;
      skill_stage_identity)
        [[ "${have_skill_stage_identity}" -eq 0 ]] || return 1
        SKILL_STAGE_IDENTITY="${value}"
        have_skill_stage_identity=1
        ;;
      binary_had_destination)
        [[ "${have_binary_had}" -eq 0 ]] || return 1
        BINARY_HAD_DESTINATION="${value}"
        have_binary_had=1
        ;;
      skill_had_destination)
        [[ "${have_skill_had}" -eq 0 ]] || return 1
        SKILL_HAD_DESTINATION="${value}"
        have_skill_had=1
        ;;
      binary_original_identity)
        [[ "${have_binary_original}" -eq 0 ]] || return 1
        BINARY_ORIGINAL_IDENTITY="${value}"
        have_binary_original=1
        ;;
      skill_original_identity)
        [[ "${have_skill_original}" -eq 0 ]] || return 1
        SKILL_ORIGINAL_IDENTITY="${value}"
        have_skill_original=1
        ;;
      *)
        return 1
        ;;
    esac
  done <"${TRANSACTION_MANIFEST}"
  [[ "${have_state}" -eq 1 && "${have_binary_destination}" -eq 1 &&
    "${have_skill_destination}" -eq 1 && "${have_binary_stage}" -eq 1 &&
    "${have_skill_stage}" -eq 1 && "${have_binary_stage_identity}" -eq 1 &&
    "${have_skill_stage_identity}" -eq 1 && "${have_binary_had}" -eq 1 &&
    "${have_skill_had}" -eq 1 ]] || return 1
  BINARY_BACKUP="${BINARY_DESTINATION}.mailcli-backup"
  SKILL_BACKUP="${SKILL_DESTINATION}.mailcli-backup"
  BINARY_SNAPSHOT="${TRANSACTION_DIRECTORY}/binary.snapshot"
  SKILL_SNAPSHOT="${TRANSACTION_DIRECTORY}/skill.snapshot"
}

validate_transaction() {
  local transaction_name
  local binary_parent
  local skill_parent
  transaction_name="$(basename "${TRANSACTION_DIRECTORY}")"
  [[ "${TRANSACTION_DIRECTORY}" == "${INSTALL_STATE_ROOT}"/txn.* ]] || return 1
  [[ -d "${TRANSACTION_DIRECTORY}" && ! -L "${TRANSACTION_DIRECTORY}" ]] || return 1
  [[ "${TRANSACTION_STATE}" == "prepared" ||
    "${TRANSACTION_STATE}" == "binary_backup_pending" ||
    "${TRANSACTION_STATE}" == "binary_backed_up" ||
    "${TRANSACTION_STATE}" == "skill_backup_pending" ||
    "${TRANSACTION_STATE}" == "skill_backed_up" ||
    "${TRANSACTION_STATE}" == "binary_install_pending" ||
    "${TRANSACTION_STATE}" == "binary_installed" ||
    "${TRANSACTION_STATE}" == "skill_install_pending" ||
    "${TRANSACTION_STATE}" == "skill_installed" ||
    "${TRANSACTION_STATE}" == "verified" ||
    "${TRANSACTION_STATE}" == "committed" ||
    "${TRANSACTION_STATE}" == "cleanup_pending" ]] || return 1
  [[ "${BINARY_HAD_DESTINATION}" == 0 || "${BINARY_HAD_DESTINATION}" == 1 ]] || return 1
  [[ "${SKILL_HAD_DESTINATION}" == 0 || "${SKILL_HAD_DESTINATION}" == 1 ]] || return 1
  [[ -z "${BINARY_ORIGINAL_IDENTITY}" || "${BINARY_ORIGINAL_IDENTITY}" =~ ^[0-9]+:[0-9]+$ ]] || return 1
  [[ -z "${SKILL_ORIGINAL_IDENTITY}" || "${SKILL_ORIGINAL_IDENTITY}" =~ ^[0-9]+:[0-9]+$ ]] || return 1
  manifest_path_is_safe "${BINARY_DESTINATION}" || return 1
  manifest_path_is_safe "${SKILL_DESTINATION}" || return 1
  manifest_path_is_safe "${BINARY_STAGE}" || return 1
  manifest_path_is_safe "${SKILL_STAGE}" || return 1
  binary_parent="$(dirname "${BINARY_DESTINATION}")"
  skill_parent="$(dirname "${SKILL_DESTINATION}")"
  validate_existing_directory_chain "${binary_parent}" || return 1
  validate_existing_directory_chain "${skill_parent}" || return 1
  [[ "${BINARY_DESTINATION}" != "${SKILL_DESTINATION}" ]] || return 1
  paths_overlap "${BINARY_DESTINATION}" "${SKILL_DESTINATION}" && return 1
  paths_overlap "${BINARY_DESTINATION}" "${INSTALL_STATE_ROOT}" && return 1
  paths_overlap "${SKILL_DESTINATION}" "${INSTALL_STATE_ROOT}" && return 1
  paths_overlap "${BINARY_DESTINATION}" "${INSTALL_LOCK_PATH}" && return 1
  paths_overlap "${SKILL_DESTINATION}" "${INSTALL_LOCK_PATH}" && return 1
  [[ "${BINARY_STAGE}" == "${binary_parent}/.mailcli-binary-stage.${transaction_name}" ]] || return 1
  [[ "${SKILL_STAGE}" == "${skill_parent}/.mailcli-skill-stage.${transaction_name}" ]] || return 1
  if [[ -z "${BINARY_STAGE_IDENTITY}" ]]; then
    [[ "${TRANSACTION_STATE}" == "prepared" || "${TRANSACTION_STATE}" == "cleanup_pending" ]] || return 1
  else
    [[ "${BINARY_STAGE_IDENTITY}" =~ ^[0-9]+:[0-9]+$ ]] || return 1
  fi
  if [[ -z "${SKILL_STAGE_IDENTITY}" ]]; then
    [[ "${TRANSACTION_STATE}" == "prepared" || "${TRANSACTION_STATE}" == "cleanup_pending" ]] || return 1
  else
    [[ "${SKILL_STAGE_IDENTITY}" =~ ^[0-9]+:[0-9]+$ ]] || return 1
  fi
  [[ "${BINARY_SNAPSHOT}" == "${TRANSACTION_DIRECTORY}/binary.snapshot" ]] || return 1
  [[ "${SKILL_SNAPSHOT}" == "${TRANSACTION_DIRECTORY}/skill.snapshot" ]] || return 1
}

component_matches_snapshot() {
  local component="$1"
  if [[ "${component}" == "binary" ]]; then
    [[ -f "${BINARY_DESTINATION}" && ! -L "${BINARY_DESTINATION}" &&
      -n "${BINARY_STAGE_IDENTITY}" &&
      "$(path_identity "${BINARY_DESTINATION}")" == "${BINARY_STAGE_IDENTITY}" &&
      -x "${BINARY_DESTINATION}" && -f "${BINARY_SNAPSHOT}" &&
      ! -L "${BINARY_SNAPSHOT}" ]] || return 1
    cmp -s "${BINARY_SNAPSHOT}" "${BINARY_DESTINATION}"
    return
  fi
  [[ -d "${SKILL_DESTINATION}" && ! -L "${SKILL_DESTINATION}" &&
    -n "${SKILL_STAGE_IDENTITY}" &&
    "$(path_identity "${SKILL_DESTINATION}")" == "${SKILL_STAGE_IDENTITY}" &&
    -d "${SKILL_SNAPSHOT}" && ! -L "${SKILL_SNAPSHOT}" ]] || return 1
  if [[ -n "$(find "${SKILL_DESTINATION}" -type l -print -quit)" ]]; then
    return 1
  fi
  diff -qr "${SKILL_SNAPSHOT}" "${SKILL_DESTINATION}" >/dev/null
}

component_stage_matches_snapshot() {
  local component="$1"
  if [[ "${component}" == "binary" ]]; then
    [[ -f "${BINARY_STAGE}" && ! -L "${BINARY_STAGE}" &&
      -n "${BINARY_STAGE_IDENTITY}" &&
      "$(path_identity "${BINARY_STAGE}")" == "${BINARY_STAGE_IDENTITY}" &&
      -f "${BINARY_SNAPSHOT}" && ! -L "${BINARY_SNAPSHOT}" ]] || return 1
    cmp -s "${BINARY_SNAPSHOT}" "${BINARY_STAGE}"
    return
  fi
  [[ -d "${SKILL_STAGE}" && ! -L "${SKILL_STAGE}" &&
    -n "${SKILL_STAGE_IDENTITY}" &&
    "$(path_identity "${SKILL_STAGE}")" == "${SKILL_STAGE_IDENTITY}" &&
    -d "${SKILL_SNAPSHOT}" && ! -L "${SKILL_SNAPSHOT}" ]] || return 1
  if [[ -n "$(find "${SKILL_STAGE}" -type l -print -quit)" ]]; then
    return 1
  fi
  diff -qr "${SKILL_SNAPSHOT}" "${SKILL_STAGE}" >/dev/null
}

remove_component_destination() {
  local component="$1"
  verify_install_lock || return 1
  if [[ "${component}" == "binary" ]]; then
    rm -f "${BINARY_DESTINATION}" || return 1
  else
    rm -rf "${SKILL_DESTINATION}" || return 1
  fi
  sync_filesystem
}

remove_component_stage() {
  local component="$1"
  local stage
  verify_install_lock || return 1
  if [[ "${component}" == "binary" ]]; then
    stage="${BINARY_STAGE}"
    if path_present "${stage}"; then
      [[ -f "${stage}" && ! -L "${stage}" ]] || return 1
      if [[ -z "${BINARY_STAGE_IDENTITY}" && "${TRANSACTION_STATE}" == "prepared" ]]; then
        printf 'Retaining unverified binary stage; ownership was not recorded: %s\n' "${stage}" >&2
        return 0
      fi
      [[ -n "${BINARY_STAGE_IDENTITY}" && "$(path_identity "${stage}")" == "${BINARY_STAGE_IDENTITY}" ]] || return 1
      rm -f "${stage}" || return 1
      sync_filesystem
    fi
  else
    stage="${SKILL_STAGE}"
    if path_present "${stage}"; then
      [[ -d "${stage}" && ! -L "${stage}" ]] || return 1
      if [[ -z "${SKILL_STAGE_IDENTITY}" && "${TRANSACTION_STATE}" == "prepared" ]]; then
        printf 'Retaining unverified skill stage; ownership was not recorded: %s\n' "${stage}" >&2
        return 0
      fi
      [[ -n "${SKILL_STAGE_IDENTITY}" && "$(path_identity "${stage}")" == "${SKILL_STAGE_IDENTITY}" ]] || return 1
      if [[ -n "$(find "${stage}" -type l -print -quit)" ]]; then
        return 1
      fi
      rm -rf "${stage}" || return 1
      sync_filesystem
    fi
  fi
}

component_original_matches() {
  local component="$1"
  local path="$2"
  [[ ! -L "${path}" ]] || return 1
  if [[ "${component}" == "binary" ]]; then
    [[ -f "${path}" && -n "${BINARY_ORIGINAL_IDENTITY}" &&
      "$(path_identity "${path}")" == "${BINARY_ORIGINAL_IDENTITY}" ]]
  else
    [[ -d "${path}" && -n "${SKILL_ORIGINAL_IDENTITY}" &&
      "$(path_identity "${path}")" == "${SKILL_ORIGINAL_IDENTITY}" ]]
  fi
}

restore_component_backup() {
  local component="$1"
  local backup
  verify_install_lock || return 1
  if [[ "${component}" == "binary" ]]; then
    backup="${BINARY_BACKUP}"
    component_original_matches binary "${backup}" || return 1
    mv "${backup}" "${BINARY_DESTINATION}" || return 1
    [[ -f "${BINARY_DESTINATION}" && ! -L "${BINARY_DESTINATION}" ]] || return 1
  else
    backup="${SKILL_BACKUP}"
    component_original_matches skill "${backup}" || return 1
    if [[ -n "$(find "${backup}" -type l -print -quit)" ]]; then
      return 1
    fi
    mv "${backup}" "${SKILL_DESTINATION}" || return 1
    [[ -d "${SKILL_DESTINATION}" && ! -L "${SKILL_DESTINATION}" ]] || return 1
  fi
  sync_filesystem
}

rollback_component() {
  local component="$1"
  local destination
  local backup
  local had_destination
  if [[ "${component}" == "binary" ]]; then
    destination="${BINARY_DESTINATION}"
    backup="${BINARY_BACKUP}"
    had_destination="${BINARY_HAD_DESTINATION}"
  else
    destination="${SKILL_DESTINATION}"
    backup="${SKILL_BACKUP}"
    had_destination="${SKILL_HAD_DESTINATION}"
  fi
  if path_present "${backup}"; then
    component_original_matches "${component}" "${backup}" || return 1
    if path_present "${destination}"; then
      component_matches_snapshot "${component}" || return 1
      remove_component_destination "${component}" || return 1
    fi
    restore_component_backup "${component}" || return 1
  elif [[ "${had_destination}" -eq 1 ]]; then
    if path_present "${destination}"; then
      component_original_matches "${component}" "${destination}" || return 1
    else
      return 1
    fi
  elif path_present "${destination}"; then
    component_matches_snapshot "${component}" || return 1
    remove_component_destination "${component}" || return 1
  fi
  remove_component_stage "${component}"
}

cleanup_transaction_directory() {
  verify_install_lock || return 1
  # Effects and component cleanup are final before snapshots may disappear.
  if [[ "${TRANSACTION_STATE}" != "cleanup_pending" ]]; then
    manifest_write cleanup_pending || return 1
  fi
  if path_present "${BINARY_SNAPSHOT}"; then
    [[ -f "${BINARY_SNAPSHOT}" && ! -L "${BINARY_SNAPSHOT}" ]] || return 1
    rm -f "${BINARY_SNAPSHOT}" || return 1
  fi
  if path_present "${SKILL_SNAPSHOT}"; then
    [[ -d "${SKILL_SNAPSHOT}" && ! -L "${SKILL_SNAPSHOT}" ]] || return 1
    if [[ -n "$(find "${SKILL_SNAPSHOT}" -type l -print -quit)" ]]; then
      return 1
    fi
    rm -rf "${SKILL_SNAPSHOT}" || return 1
  fi
  rm -f "${TRANSACTION_DIRECTORY}/manifest.tmp" "${TRANSACTION_DIRECTORY}/manifest" || return 1
  rmdir "${TRANSACTION_DIRECTORY}" || return 1
  sync_filesystem
}

rollback_transaction() {
  local failed=0
  if ! rollback_component binary; then
    failed=1
  fi
  if ! rollback_component skill; then
    failed=1
  fi
  if [[ "${failed}" -ne 0 ]]; then
    return 1
  fi
  cleanup_transaction_directory
}

finalize_committed_transaction() {
  verify_install_lock || return 1
  component_matches_snapshot binary || return 1
  component_matches_snapshot skill || return 1
  write_skill_receipt || return 1
  if path_present "${BINARY_BACKUP}"; then
    component_original_matches binary "${BINARY_BACKUP}" || return 1
  fi
  if path_present "${SKILL_BACKUP}"; then
    component_original_matches skill "${SKILL_BACKUP}" || return 1
  fi
  # Durability work follows only steps that changed something: a first
  # installation has no backup, and committed stages were already moved.
  local removed=0
  if path_present "${BINARY_BACKUP}"; then
    [[ -f "${BINARY_BACKUP}" && ! -L "${BINARY_BACKUP}" ]] || return 1
    rm -f "${BINARY_BACKUP}" || return 1
    removed=1
  fi
  if path_present "${SKILL_BACKUP}"; then
    [[ -d "${SKILL_BACKUP}" && ! -L "${SKILL_BACKUP}" ]] || return 1
    if [[ -n "$(find "${SKILL_BACKUP}" -type l -print -quit)" ]]; then
      return 1
    fi
    rm -rf "${SKILL_BACKUP}" || return 1
    removed=1
  fi
  [[ "${removed}" == 0 ]] || sync_filesystem
  remove_component_stage binary || return 1
  remove_component_stage skill || return 1
  cleanup_transaction_directory
}

recover_transaction() {
  local transaction="$1"
  verify_install_lock || return 1
  # A crash after the final manifest unlink may leave only an owned empty dir.
  # rmdir cannot remove any ambiguous file, temporary journal or other evidence.
  if [[ ! -e "${transaction}/manifest" && ! -L "${transaction}/manifest" && -O "${transaction}" ]] &&
    rmdir "${transaction}" 2>/dev/null; then
    sync_filesystem
    return 0
  fi
  if ! read_manifest "${transaction}" || ! validate_transaction; then
    printf 'Refusing unsafe or invalid installer transaction: %s\n' "${transaction}" >&2
    return 1
  fi
  if [[ "${TRANSACTION_STATE}" == "cleanup_pending" ]]; then
    cleanup_transaction_directory
  elif [[ "${TRANSACTION_STATE}" == "committed" ]]; then
    finalize_committed_transaction
  else
    rollback_transaction
  fi
}

recover_transactions() {
  local transaction
  local requested_binary_destination="${BINARY_DESTINATION}"
  local requested_skill_destination="${SKILL_DESTINATION}"
  local requested_binary_backup="${BINARY_BACKUP}"
  local requested_skill_backup="${SKILL_BACKUP}"
  shopt -s nullglob
  set -- "${INSTALL_STATE_ROOT}"/txn.*
  shopt -u nullglob
  for transaction in "$@"; do
    [[ -d "${transaction}" && ! -L "${transaction}" ]] || {
      printf 'Refusing unsafe installer transaction path: %s\n' "${transaction}" >&2
      return 1
    }
    if ! recover_transaction "${transaction}"; then
      printf 'Could not recover installer transaction: %s\n' "${transaction}" >&2
      return 1
    fi
  done
  BINARY_DESTINATION="${requested_binary_destination}"
  SKILL_DESTINATION="${requested_skill_destination}"
  BINARY_BACKUP="${requested_binary_backup}"
  SKILL_BACKUP="${requested_skill_backup}"
}

validate_destination "Binary" "${BINARY_DESTINATION}"
validate_destination "Skill" "${SKILL_DESTINATION}"
if [[ "${BINARY_DESTINATION}" == */../* || "${BINARY_DESTINATION}" == */.. ||
  "${SKILL_DESTINATION}" == */../* || "${SKILL_DESTINATION}" == */.. ]]; then
  printf 'Install destinations must not contain parent traversal\n' >&2
  exit 1
fi
paths_overlap() {
  local left="$1"
  local right="$2"
  [[ "${left}" == "${right}" || "${left}/" == "${right}/"* || "${right}/" == "${left}/"* ]]
}

validate_destination "Installer state" "${INSTALL_STATE_ROOT}"
if [[ "${INSTALL_STATE_ROOT}" == */../* || "${INSTALL_STATE_ROOT}" == */.. ]]; then
  printf 'Installer state path must not contain parent traversal\n' >&2
  exit 1
fi
SKILL_RECEIPT="$(skill_receipt_path "${SKILL_DESTINATION}")"
INSTALL_PATHS=("${BINARY_DESTINATION}" "${SKILL_DESTINATION}" "${BINARY_BACKUP}" "${SKILL_BACKUP}" "${INSTALL_STATE_ROOT}" "${INSTALL_LOCK_PATH}" "${SKILL_RECEIPT}")
for ((LEFT_INDEX = 0; LEFT_INDEX < ${#INSTALL_PATHS[@]}; LEFT_INDEX++)); do
  for ((RIGHT_INDEX = LEFT_INDEX + 1; RIGHT_INDEX < ${#INSTALL_PATHS[@]}; RIGHT_INDEX++)); do
    if paths_overlap "${INSTALL_PATHS[LEFT_INDEX]}" "${INSTALL_PATHS[RIGHT_INDEX]}"; then
      printf 'Binary, skill, and backup paths must not overlap\n' >&2
      exit 1
    fi
  done
done

trap 'exit 130' INT
trap 'exit 143' TERM
if ! acquire_install_lock || ! ensure_directory_chain "${INSTALL_STATE_ROOT}"; then
  exit 1
fi
INSTALL_STATE_ROOT_IDENTITY="$(path_identity "${INSTALL_STATE_ROOT}")"
if ! recover_transactions; then
  exit 1
fi
BINARY_HAD_DESTINATION=0
SKILL_HAD_DESTINATION=0
BINARY_ORIGINAL_IDENTITY=""
SKILL_ORIGINAL_IDENTITY=""
TRANSACTION_STATE=""

if [[ ! -f "${SOURCE_BINARY}" || -L "${SOURCE_BINARY}" || ! -x "${SOURCE_BINARY}" ]]; then
  printf 'Release binary is missing or not executable: %s\n' "${SOURCE_BINARY}" >&2
  exit 1
fi
SOURCE_BINARY_DIGEST="$(file_digest "${SOURCE_BINARY}")"
if ! SOURCE_VERSION_OUTPUT="$(MAILCLI_OUTPUT=human "${SOURCE_BINARY}" version)" ||
  [[ ! "${SOURCE_VERSION_OUTPUT}" =~ ^mailcli\ [0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  printf 'Release binary version output is invalid\n' >&2
  exit 1
fi
if [[ "$(file_digest "${SOURCE_BINARY}")" != "${SOURCE_BINARY_DIGEST}" ]]; then
  printf 'Release binary changed during verification\n' >&2
  exit 1
fi
if [[ ! -f "${SOURCE_SKILL}/SKILL.md" || ! -f "${SOURCE_SKILL}/agents/openai.yaml" ]]; then
  printf 'Release skill is incomplete: %s\n' "${SOURCE_SKILL}" >&2
  exit 1
fi
if [[ -n "$(find "${SOURCE_SKILL}" -type l -print -quit)" ]]; then
  printf 'Release skill must not contain symbolic links\n' >&2
  exit 1
fi
SOURCE_SKILL_DIGEST="$(tree_digest "${SOURCE_SKILL}")"
if [[ -L "${BINARY_DESTINATION}" || -L "${SKILL_DESTINATION}" ]]; then
  printf 'Refusing to replace a symbolic-link destination\n' >&2
  exit 1
fi
if path_present "${BINARY_BACKUP}" || path_present "${SKILL_BACKUP}"; then
  printf 'Refusing install because a backup path already exists\n' >&2
  exit 1
fi

BINARY_PARENT="$(dirname "${BINARY_DESTINATION}")"
SKILL_PARENT="$(dirname "${SKILL_DESTINATION}")"
if ! ensure_directory_chain "${BINARY_PARENT}" || ! ensure_directory_chain "${SKILL_PARENT}"; then
  exit 1
fi
if path_present "${BINARY_DESTINATION}"; then
  [[ -f "${BINARY_DESTINATION}" && ! -L "${BINARY_DESTINATION}" ]] || {
    printf 'Binary destination must be a regular file: %s\n' "${BINARY_DESTINATION}" >&2
    exit 1
  }
  BINARY_HAD_DESTINATION=1
  BINARY_ORIGINAL_IDENTITY="$(path_identity "${BINARY_DESTINATION}")"
fi
if path_present "${SKILL_DESTINATION}"; then
  [[ -d "${SKILL_DESTINATION}" && ! -L "${SKILL_DESTINATION}" ]] || {
    printf 'Skill destination must be a directory: %s\n' "${SKILL_DESTINATION}" >&2
    exit 1
  }
  if [[ -n "$(find "${SKILL_DESTINATION}" -type l -print -quit)" ]]; then
    printf 'Skill destination must not contain symbolic links: %s\n' "${SKILL_DESTINATION}" >&2
    exit 1
  fi
  MANAGED_STATUS=0
  skill_destination_is_managed || MANAGED_STATUS=$?
  if [[ "${MANAGED_STATUS}" == 3 ]]; then
    printf 'The skill destination could not be read: %s; nothing was changed.\n' "${SKILL_DESTINATION}" >&2
    exit 1
  fi
  if [[ "${MANAGED_STATUS}" != 0 ]]; then
    printf 'Skill destination is not a MailCLI-managed skill: %s (first unrecognized entry: %s); nothing was changed.\n' \
      "${SKILL_DESTINATION}" "$(first_unrecognized_skill_entry)" >&2
    printf 'Move that directory aside or set MAILCLI_SKILL_DESTINATION to another path, then rerun the installer.\n' >&2
    exit 1
  fi
  SKILL_HAD_DESTINATION=1
  SKILL_ORIGINAL_IDENTITY="$(path_identity "${SKILL_DESTINATION}")"
fi

verify_install_parents() {
  verify_install_lock || return 1
  validate_existing_directory_chain "${BINARY_PARENT}" || return 1
  validate_existing_directory_chain "${SKILL_PARENT}" || return 1
}

verify_install_lock
TRANSACTION_DIRECTORY="$(mktemp -d "${INSTALL_STATE_ROOT}/txn.XXXXXX")"
chmod 0700 "${TRANSACTION_DIRECTORY}"
TRANSACTION_MANIFEST="${TRANSACTION_DIRECTORY}/manifest"
BINARY_SNAPSHOT="${TRANSACTION_DIRECTORY}/binary.snapshot"
SKILL_SNAPSHOT="${TRANSACTION_DIRECTORY}/skill.snapshot"
TRANSACTION_NAME="$(basename "${TRANSACTION_DIRECTORY}")"
BINARY_STAGE="${BINARY_PARENT}/.mailcli-binary-stage.${TRANSACTION_NAME}"
SKILL_STAGE="${SKILL_PARENT}/.mailcli-skill-stage.${TRANSACTION_NAME}"
INSTALL_COMPLETE=0

rollback_install() {
  local status=$?
  set +e
  if ! verify_install_lock; then
    exit 1
  fi
  if [[ "${INSTALL_COMPLETE}" -ne 1 && -n "${TRANSACTION_DIRECTORY}" &&
    -f "${TRANSACTION_MANIFEST}" ]]; then
    if [[ "${TRANSACTION_STATE}" == "cleanup_pending" ]]; then
      cleanup_transaction_directory ||
        printf 'Installer terminal cleanup remains pending: %s\n' "${TRANSACTION_DIRECTORY}" >&2
    elif [[ "${TRANSACTION_STATE}" == "committed" ]]; then
      finalize_committed_transaction ||
        printf 'Installer committed state cleanup remains pending: %s\n' "${TRANSACTION_DIRECTORY}" >&2
    else
      rollback_transaction ||
        printf 'Installer rollback remains pending: %s\n' "${TRANSACTION_DIRECTORY}" >&2
    fi
  elif [[ -n "${TRANSACTION_DIRECTORY}" && -d "${TRANSACTION_DIRECTORY}" ]]; then
    rmdir "${TRANSACTION_DIRECTORY}" 2>/dev/null ||
      printf 'Retaining nonempty installer transaction without a manifest: %s\n' "${TRANSACTION_DIRECTORY}" >&2
  fi
  exit "${status}"
}
trap rollback_install EXIT

if ! manifest_write prepared; then
  printf 'Could not create installer transaction manifest\n' >&2
  exit 1
fi
if path_present "${BINARY_STAGE}" || ! (set -C; : >"${BINARY_STAGE}"); then
  printf 'Could not create exclusive binary staging path\n' >&2
  exit 1
fi
BINARY_STAGE_IDENTITY="$(path_identity "${BINARY_STAGE}")"
manifest_write prepared
chmod 0755 "${BINARY_STAGE}"
cp "${SOURCE_BINARY}" "${BINARY_STAGE}"
chmod 0755 "${BINARY_STAGE}"
[[ "$(file_digest "${BINARY_STAGE}")" == "${SOURCE_BINARY_DIGEST}" ]] || {
  printf 'Binary staging content differs from the verified release binary\n' >&2
  exit 1
}
[[ "$(path_identity "${BINARY_STAGE}")" == "${BINARY_STAGE_IDENTITY}" ]] || {
  printf 'Binary staging identity changed\n' >&2
  exit 1
}
if path_present "${SKILL_STAGE}" || ! mkdir -m 0700 "${SKILL_STAGE}"; then
  printf 'Could not create exclusive skill staging path\n' >&2
  exit 1
fi
SKILL_STAGE_IDENTITY="$(path_identity "${SKILL_STAGE}")"
manifest_write prepared
cp -R "${SOURCE_SKILL}/." "${SKILL_STAGE}/"
[[ "$(tree_digest "${SKILL_STAGE}")" == "${SOURCE_SKILL_DIGEST}" ]] || {
  printf 'Skill staging content differs from the verified release skill\n' >&2
  exit 1
}
diff -qr "${SOURCE_SKILL}" "${SKILL_STAGE}" >/dev/null
[[ "$(path_identity "${SKILL_STAGE}")" == "${SKILL_STAGE_IDENTITY}" ]] || {
  printf 'Skill staging identity changed\n' >&2
  exit 1
}
cp "${SOURCE_BINARY}" "${BINARY_SNAPSHOT}"
chmod 0755 "${BINARY_SNAPSHOT}"
mkdir -m 0700 "${SKILL_SNAPSHOT}"
cp -R "${SOURCE_SKILL}/." "${SKILL_SNAPSHOT}/"
[[ "$(file_digest "${BINARY_SNAPSHOT}")" == "${SOURCE_BINARY_DIGEST}" ]] || {
  printf 'Binary snapshot content differs from the verified release binary\n' >&2
  exit 1
}
[[ "$(tree_digest "${SKILL_SNAPSHOT}")" == "${SOURCE_SKILL_DIGEST}" ]] || {
  printf 'Skill snapshot content differs from the verified release skill\n' >&2
  exit 1
}
diff -qr "${SOURCE_SKILL}" "${SKILL_SNAPSHOT}" >/dev/null
manifest_write prepared

manifest_write binary_backup_pending
verify_install_parents
if [[ "${BINARY_HAD_DESTINATION}" -eq 1 ]]; then
  component_original_matches binary "${BINARY_DESTINATION}"
  mv "${BINARY_DESTINATION}" "${BINARY_BACKUP}"
  sync_filesystem
fi
manifest_write binary_backed_up

manifest_write skill_backup_pending
verify_install_parents
if [[ "${SKILL_HAD_DESTINATION}" -eq 1 ]]; then
  component_original_matches skill "${SKILL_DESTINATION}"
  mv "${SKILL_DESTINATION}" "${SKILL_BACKUP}"
  sync_filesystem
fi
manifest_write skill_backed_up

manifest_write binary_install_pending
verify_install_parents
component_stage_matches_snapshot binary
mv "${BINARY_STAGE}" "${BINARY_DESTINATION}"
sync_filesystem
component_matches_snapshot binary
manifest_write binary_installed

manifest_write skill_install_pending
verify_install_parents
component_stage_matches_snapshot skill
mv "${SKILL_STAGE}" "${SKILL_DESTINATION}"
sync_filesystem
component_matches_snapshot skill
manifest_write skill_installed

[[ "$(file_digest "${BINARY_DESTINATION}")" == "${SOURCE_BINARY_DIGEST}" ]] || {
  printf 'Installed binary differs from the verified release binary\n' >&2
  exit 1
}
[[ "$(tree_digest "${SKILL_DESTINATION}")" == "${SOURCE_SKILL_DIGEST}" ]] || {
  printf 'Installed skill differs from the verified release skill\n' >&2
  exit 1
}
diff -qr "${SOURCE_SKILL}" "${SKILL_DESTINATION}" >/dev/null
[[ "$(MAILCLI_OUTPUT=human "${BINARY_DESTINATION}" version)" == "${SOURCE_VERSION_OUTPUT}" ]]

manifest_write verified
manifest_write committed
finalize_committed_transaction
INSTALL_COMPLETE=1

printf 'Installed MailCLI binary at %s\n' "${BINARY_DESTINATION}"
printf 'Installed MailCLI skill at %s\n' "${SKILL_DESTINATION}"
printf 'Start a new agent session to load the installed skill.\n'
printf 'First use: run "%s" doctor --json; configure accounts in Mail.app and grant the calling app Full Disk Access when requested.\n' "${BINARY_DESTINATION}"
