#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
DIST_DIRECTORY="${MAILCLI_DIST_DIRECTORY:-${MAILCLI_ROOT}/dist}"
INSTALL_HOME="${MAILCLI_INSTALL_HOME:-${HOME}}"
BINARY_DESTINATION="${MAILCLI_BINARY_DESTINATION:-${INSTALL_HOME}/.local/bin/mailcli}"
SKILL_DESTINATION="${MAILCLI_SKILL_DESTINATION:-${INSTALL_HOME}/.agents/skills/mailcli}"
# The pinned release key of mailcli-release-sign unless a test key is named.
RELEASE_PUBLIC_KEY="${MAILCLI_RELEASE_PUBLIC_KEY:-}"
STRICT=0
REMOTE_REQUIRED=0
MISMATCH_COUNT=0
UNAVAILABLE_COUNT=0

usage() {
  cat <<'EOF'
Usage: report-release-state.sh [--strict] [--remote-required]

Compare the current source, tag, local release assets, installed artifacts, and,
when requested, the GitHub release object. This command is read-only.

The signature is verified with mailcli-release-sign against the pinned release
key (MAILCLI_RELEASE_PUBLIC_KEY names another base64 key). The installed binary
is compared with bin/mailcli of the verified dist archive, and the installed
skill is expected as the installation receipt records it. MAILCLI_INSTALL_HOME
names the home of the inspected installation (default: HOME).

  --strict           exit 1 when any comparison is missing or mismatched
  --remote-required  require and verify the GitHub tag and release object
EOF
}

while (($# > 0)); do
  case "$1" in
    --strict)
      STRICT=1
      ;;
    --remote-required)
      REMOTE_REQUIRED=1
      ;;
    --help|-h)
      usage
      exit 0
      ;;
    *)
      printf 'Unknown option: %s\n' "$1" >&2
      usage >&2
      exit 2
      ;;
  esac
  shift
done

require_command() {
  if ! command -v "$1" >/dev/null 2>&1; then
    printf 'Release state report requires command: %s\n' "$1" >&2
    exit 2
  fi
}

PLATFORM="$(uname -s):$(uname -m)"
case "${PLATFORM}" in
  Darwin:arm64) ARTIFACT_TARGET=darwin_arm64; REPOSITORY_SKILL=mailcli; CHECKSUM=shasum ;;
  Linux:x86_64) ARTIFACT_TARGET=linux_amd64; REPOSITORY_SKILL=mailcli-linux; CHECKSUM=sha256sum ;;
  Linux:aarch64) ARTIFACT_TARGET=linux_arm64; REPOSITORY_SKILL=mailcli-linux; CHECKSUM=sha256sum ;;
  *) printf 'Unsupported release platform: %s\n' "${PLATFORM}" >&2; exit 2 ;;
esac
for command_name in git "${CHECKSUM}" diff wc awk grep cmp tar sed mktemp; do
  require_command "${command_name}"
done
if ((REMOTE_REQUIRED)); then
  require_command gh
  require_command jq
fi

report() {
  printf '%-24s %-12s %s\n' "$1" "$2" "$3"
}

mismatch() {
  MISMATCH_COUNT=$((MISMATCH_COUNT + 1))
  report "$1" mismatch "$2"
}

unavailable() {
  UNAVAILABLE_COUNT=$((UNAVAILABLE_COUNT + 1))
  report "$1" unavailable "$2"
}

file_sha256() {
  local path="$1"
  local digest_line
  if [[ "${CHECKSUM}" == shasum ]]; then
    digest_line="$(shasum -a 256 "${path}")"
  else
    digest_line="$(sha256sum "${path}")"
  fi
  printf '%s\n' "${digest_line%% *}"
}

file_size() {
  local path="$1"
  local size
  size="$(wc -c <"${path}")"
  size="${size//[[:space:]]/}"
  printf '%s\n' "${size}"
}

inspect_file() {
  local label="$1"
  local path="$2"
  if [[ ! -f "${path}" ]]; then
    mismatch "${label}" "missing: ${path}"
    return
  fi
  report "${label}" present "${path} bytes=$(file_size "${path}") sha256=$(file_sha256 "${path}")"
}

SOURCE_VERSION=""
if SOURCE_VERSION="$(awk -F'"' '$1 ~ /^[[:space:]]*version[[:space:]]*=/ {print $2; exit}' \
  "${MAILCLI_ROOT}/internal/cli/run.go")" && [[ "${SOURCE_VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  report source_version present "${SOURCE_VERSION}"
else
  mismatch source_version "could not read a MAJOR.MINOR.PATCH version from internal/cli/run.go"
  exit 1
fi

SOURCE_TAG="v${SOURCE_VERSION}"
HEAD_COMMIT="$(git -C "${MAILCLI_ROOT}" rev-parse HEAD)"
report git_head present "${HEAD_COMMIT}"

if [[ -n "$(git -C "${MAILCLI_ROOT}" status --porcelain)" ]]; then
  mismatch worktree "uncommitted changes are present"
else
  report worktree clean "no uncommitted changes"
fi

LOCAL_TAG_COMMIT="$(git -C "${MAILCLI_ROOT}" rev-parse --verify "refs/tags/${SOURCE_TAG}^{commit}" 2>/dev/null || true)"
if [[ -z "${LOCAL_TAG_COMMIT}" ]]; then
  mismatch local_tag "${SOURCE_TAG} is missing"
elif [[ "${LOCAL_TAG_COMMIT}" == "${HEAD_COMMIT}" ]]; then
  report local_tag match "${SOURCE_TAG} -> ${LOCAL_TAG_COMMIT}"
else
  mismatch local_tag "${SOURCE_TAG} -> ${LOCAL_TAG_COMMIT}; HEAD -> ${HEAD_COMMIT}"
fi

ARCHIVE_NAME="mailcli_${SOURCE_VERSION}_${ARTIFACT_TARGET}.tar.gz"
CHECKSUMS_NAME="SHA256SUMS"
SIGNATURE_NAME="SHA256SUMS.sig"
ARCHIVE_PATH="${DIST_DIRECTORY}/${ARCHIVE_NAME}"
CHECKSUMS_PATH="${DIST_DIRECTORY}/${CHECKSUMS_NAME}"
SIGNATURE_PATH="${DIST_DIRECTORY}/${SIGNATURE_NAME}"
inspect_file dist_archive "${ARCHIVE_PATH}"
inspect_file dist_checksums "${CHECKSUMS_PATH}"
inspect_file dist_signature "${SIGNATURE_PATH}"

if [[ -f "${CHECKSUMS_PATH}" ]]; then
  CHECKSUM_OUTPUT=""
  CHECKSUM_STATUS=0
  if [[ "${CHECKSUM}" == shasum ]]; then
    CHECKSUM_OUTPUT="$(cd "${DIST_DIRECTORY}" && shasum -a 256 -c "${CHECKSUMS_NAME}" 2>&1)" || CHECKSUM_STATUS=$?
  else
    CHECKSUM_OUTPUT="$(cd "${DIST_DIRECTORY}" && sha256sum -c "${CHECKSUMS_NAME}" 2>&1)" || CHECKSUM_STATUS=$?
  fi
  if [[ "${CHECKSUM_STATUS}" == 0 ]]; then
    report dist_checksum_check pass "${CHECKSUM_OUTPUT//$'\n'/; }"
  else
    mismatch dist_checksum_check "${CHECKSUM_OUTPUT//$'\n'/; }"
  fi
fi

ARCHIVE_IN_MANIFEST=0
if [[ -f "${ARCHIVE_PATH}" && -f "${CHECKSUMS_PATH}" ]]; then
  ARCHIVE_DIGEST="$(file_sha256 "${ARCHIVE_PATH}")"
  EXPECTED_CHECKSUM_LINE="${ARCHIVE_DIGEST}  ${ARCHIVE_NAME}"
  if grep -Fxq "${EXPECTED_CHECKSUM_LINE}" "${CHECKSUMS_PATH}"; then
    report dist_manifest_entry match "${ARCHIVE_NAME}"
    ARCHIVE_IN_MANIFEST=1
  else
    mismatch dist_manifest_entry "${ARCHIVE_NAME} does not have its current SHA-256 in ${CHECKSUMS_NAME}"
  fi
fi

SIGNATURE_VERIFIED=0
if [[ -f "${CHECKSUMS_PATH}" && -f "${SIGNATURE_PATH}" ]]; then
  VERIFY_ARGUMENTS=(verify --input "$(cd "${DIST_DIRECTORY}" && pwd -P)/${CHECKSUMS_NAME}"
    --signature "$(cd "${DIST_DIRECTORY}" && pwd -P)/${SIGNATURE_NAME}")
  [[ -z "${RELEASE_PUBLIC_KEY}" ]] || VERIFY_ARGUMENTS+=(--public "${RELEASE_PUBLIC_KEY}")
  if ! command -v go >/dev/null 2>&1; then
    unavailable dist_signature_check "go is required to run cmd/mailcli-release-sign verify"
  elif VERIFY_OUTPUT="$(go -C "${MAILCLI_ROOT}" run -mod=readonly ./cmd/mailcli-release-sign \
    "${VERIFY_ARGUMENTS[@]}" 2>&1)"; then
    SIGNATURE_VERIFIED=1
    KEY_LABEL='the pinned release key'
    [[ -z "${RELEASE_PUBLIC_KEY}" ]] || KEY_LABEL='MAILCLI_RELEASE_PUBLIC_KEY'
    report dist_signature_check pass "Ed25519 signature over ${CHECKSUMS_NAME} matches ${KEY_LABEL}"
  else
    mismatch dist_signature_check "${VERIFY_OUTPUT//$'\n'/; }"
  fi
fi

CHECKOUT_BINARY="${MAILCLI_ROOT}/bin/mailcli"
inspect_file checkout_binary "${CHECKOUT_BINARY}"
if [[ -f "${CHECKOUT_BINARY}" ]]; then
  if [[ ! -x "${CHECKOUT_BINARY}" ]]; then
    mismatch checkout_binary_mode "${CHECKOUT_BINARY} is not executable"
  else
    report checkout_binary_mode executable "${CHECKOUT_BINARY}"
  fi
  CHECKOUT_VERSION=""
  if CHECKOUT_VERSION="$(MAILCLI_OUTPUT=human "${CHECKOUT_BINARY}" version 2>/dev/null)"; then
    if [[ "${CHECKOUT_VERSION}" == "mailcli ${SOURCE_VERSION}" ]]; then
      report checkout_binary_version match "${CHECKOUT_VERSION}"
    else
      mismatch checkout_binary_version "${CHECKOUT_VERSION}; expected mailcli ${SOURCE_VERSION}"
    fi
  else
    mismatch checkout_binary_version "version command failed: ${CHECKOUT_BINARY}"
  fi
fi

inspect_file installed_binary "${BINARY_DESTINATION}"
if [[ -f "${BINARY_DESTINATION}" ]]; then
  if [[ ! -x "${BINARY_DESTINATION}" ]]; then
    mismatch installed_binary_mode "${BINARY_DESTINATION} is not executable"
  else
    report installed_binary_mode executable "${BINARY_DESTINATION}"
  fi
  INSTALLED_VERSION=""
  if INSTALLED_VERSION="$(MAILCLI_OUTPUT=human "${BINARY_DESTINATION}" version 2>/dev/null)"; then
    if [[ "${INSTALLED_VERSION}" == "mailcli ${SOURCE_VERSION}" ]]; then
      report installed_binary_version match "${INSTALLED_VERSION}"
    else
      mismatch installed_binary_version "${INSTALLED_VERSION}; expected mailcli ${SOURCE_VERSION}"
    fi
  else
    mismatch installed_binary_version "version command failed: ${BINARY_DESTINATION}"
  fi
fi

# The reference binary is the one in the archive whose digest the verified
# signed manifest lists; a checkout build is unrelated to a release install.
if [[ -f "${BINARY_DESTINATION}" ]]; then
  if ((ARCHIVE_IN_MANIFEST && SIGNATURE_VERIFIED)); then
    REFERENCE_DIRECTORY="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-release-state.XXXXXX")"
    trap 'rm -rf -- "${REFERENCE_DIRECTORY}"' EXIT
    REFERENCE_ENTRY="${ARCHIVE_NAME%.tar.gz}/bin/mailcli"
    if ! tar -xOzf "${ARCHIVE_PATH}" "${REFERENCE_ENTRY}" >"${REFERENCE_DIRECTORY}/mailcli" 2>/dev/null; then
      mismatch installed_binary "${ARCHIVE_NAME} has no ${REFERENCE_ENTRY}"
    elif cmp -s "${REFERENCE_DIRECTORY}/mailcli" "${BINARY_DESTINATION}"; then
      report installed_binary match "byte-identical to ${REFERENCE_ENTRY} of the verified ${ARCHIVE_NAME}"
    else
      mismatch installed_binary "not byte-identical to ${REFERENCE_ENTRY} of the verified ${ARCHIVE_NAME}"
    fi
  else
    UNAVAILABLE_COUNT=$((UNAVAILABLE_COUNT + 1))
    report installed_binary reference_unavailable "no ${ARCHIVE_NAME} with a verified signed manifest entry in ${DIST_DIRECTORY}"
  fi
fi

canonical_path() {
  local parent
  parent="$(cd -P "$(dirname "$1")" 2>/dev/null && pwd)" || { printf '%s\n' "$1"; return; }
  printf '%s/%s\n' "${parent%/}" "$(basename "$1")"
}

string_sha256() {
  local digest_line
  if [[ "${CHECKSUM}" == shasum ]]; then
    digest_line="$(printf '%s' "$1" | shasum -a 256)"
  else
    digest_line="$(printf '%s' "$1" | sha256sum)"
  fi
  printf '%s\n' "${digest_line%% *}"
}

# skill_tree_digest repeats the installers' receipt digest: SHA-256 over the
# sorted "d  ./path" and "f SHA256  ./path" lines of the tree.
skill_tree_digest() {
  local entries
  entries="$(
    cd "$1" || exit 1
    find . -mindepth 1 -print | LC_ALL=C sort | while IFS= read -r entry; do
      if [[ -L "${entry}" ]]; then
        exit 1
      elif [[ -d "${entry}" ]]; then
        printf 'd  %s\n' "${entry}"
      elif [[ -f "${entry}" ]]; then
        printf 'f %s  %s\n' "$(file_sha256 "${entry}")" "${entry}"
      else
        exit 1
      fi
    done
  )" || return 1
  [[ -n "${entries}" ]] || return 1
  string_sha256 "${entries}"$'\n'
}

# Receipts: macOS keys them by the skill path under Application Support, Linux
# by the canonical binary path under the XDG state directory.
if [[ "${CHECKSUM}" == shasum ]]; then
  SKILL_RECEIPT="${INSTALL_HOME}/Library/Application Support/MailCLI/skill-receipt-$(string_sha256 "${SKILL_DESTINATION}")"
else
  case "${XDG_STATE_HOME:-}" in
    /*) STATE_BASE="${XDG_STATE_HOME}" ;;
    *) STATE_BASE="${INSTALL_HOME}/.local/state" ;;
  esac
  SKILL_RECEIPT="${STATE_BASE}/mailcli/linux-update-skill-$(string_sha256 "$(canonical_path "${BINARY_DESTINATION}")")"
fi
RECEIPT_MODE=""
RECEIPT_BINARY=""
RECEIPT_SKILL=""
RECEIPT_DIGEST=""
if [[ -f "${SKILL_RECEIPT}" && ! -L "${SKILL_RECEIPT}" ]]; then
  RECEIPT_LINES="$(awk 'NR <= 5' "${SKILL_RECEIPT}")"
  if [[ "$(awk 'END { print NR }' "${SKILL_RECEIPT}")" == 5 && "$(sed -n 1p <<<"${RECEIPT_LINES}")" == 2 ]]; then
    RECEIPT_MODE="$(sed -n 2p <<<"${RECEIPT_LINES}")"
    RECEIPT_BINARY="$(sed -n 3p <<<"${RECEIPT_LINES}")"
    RECEIPT_SKILL="$(sed -n 4p <<<"${RECEIPT_LINES}")"
    RECEIPT_DIGEST="$(sed -n 5p <<<"${RECEIPT_LINES}")"
  fi
  case "${RECEIPT_MODE}" in
    managed | opt_out)
      report skill_receipt present "${RECEIPT_MODE}: ${SKILL_RECEIPT}"
      if [[ "$(canonical_path "${RECEIPT_BINARY}")" == "$(canonical_path "${BINARY_DESTINATION}")" ]]; then
        report skill_receipt_binary match "${RECEIPT_BINARY}"
      else
        mismatch skill_receipt_binary "receipt records ${RECEIPT_BINARY:-no binary}, not ${BINARY_DESTINATION}"
      fi
      ;;
    *) mismatch skill_receipt "unreadable version-2 receipt: ${SKILL_RECEIPT}" ;;
  esac
else
  unavailable skill_receipt "missing: ${SKILL_RECEIPT}"
fi

if [[ "${RECEIPT_MODE}" == opt_out ]]; then
  report installed_skill not_expected "the installation opted out of the skill"
elif [[ ! -d "${MAILCLI_ROOT}/skills/${REPOSITORY_SKILL}" ]]; then
  mismatch repository_skill "missing repository skill"
elif [[ ! -d "${SKILL_DESTINATION}" ]]; then
  mismatch installed_skill "missing: ${SKILL_DESTINATION}"
else
  if [[ "${RECEIPT_MODE}" == managed ]]; then
    INSTALLED_SKILL_DIGEST="$(skill_tree_digest "${SKILL_DESTINATION}" || true)"
    if [[ "$(canonical_path "${RECEIPT_SKILL}")" != "$(canonical_path "${SKILL_DESTINATION}")" ]]; then
      mismatch installed_skill_receipt "receipt manages ${RECEIPT_SKILL}, not ${SKILL_DESTINATION}"
    elif [[ -n "${INSTALLED_SKILL_DIGEST}" && "${INSTALLED_SKILL_DIGEST}" == "${RECEIPT_DIGEST}" ]]; then
      report installed_skill_receipt match "tree digest ${RECEIPT_DIGEST}"
    else
      mismatch installed_skill_receipt "tree digest ${INSTALLED_SKILL_DIGEST:-unreadable}; receipt records ${RECEIPT_DIGEST}"
    fi
  fi
  if diff -qr "${MAILCLI_ROOT}/skills/${REPOSITORY_SKILL}" "${SKILL_DESTINATION}" >/dev/null; then
    report installed_skill match "byte-tree identical to repository skill"
  else
    mismatch installed_skill "drifted from ${MAILCLI_ROOT}/skills/${REPOSITORY_SKILL}"
  fi
fi

REMOTE_REPO=""
REMOTE_URL="$(git -C "${MAILCLI_ROOT}" config --get remote.origin.url || true)"
case "${REMOTE_URL}" in
  https://github.com/*.git)
    REMOTE_REPO="${REMOTE_URL#https://github.com/}"
    REMOTE_REPO="${REMOTE_REPO%.git}"
    ;;
  https://github.com/*)
    REMOTE_REPO="${REMOTE_URL#https://github.com/}"
    ;;
  git@github.com:*.git)
    REMOTE_REPO="${REMOTE_URL#git@github.com:}"
    REMOTE_REPO="${REMOTE_REPO%.git}"
    ;;
  git@github.com:*)
    REMOTE_REPO="${REMOTE_URL#git@github.com:}"
    ;;
esac

if ((REMOTE_REQUIRED)); then
  if [[ -z "${REMOTE_REPO}" ]]; then
    mismatch remote_repository "origin is not a GitHub repository: ${REMOTE_URL:-missing}"
  else
    REMOTE_TAG_LINES=""
    if REMOTE_TAG_LINES="$(git -C "${MAILCLI_ROOT}" ls-remote --tags origin \
      "refs/tags/${SOURCE_TAG}" "refs/tags/${SOURCE_TAG}^{}" 2>/dev/null)"; then
      REMOTE_TAG_COMMIT="$(awk -v peeled="refs/tags/${SOURCE_TAG}^{}" -v direct="refs/tags/${SOURCE_TAG}" \
        '$2 == peeled {peeled_commit=$1} $2 == direct {direct_commit=$1} END {if (peeled_commit != "") print peeled_commit; else if (direct_commit != "") print direct_commit}' \
        <<<"${REMOTE_TAG_LINES}")"
      if [[ -z "${REMOTE_TAG_COMMIT}" ]]; then
        mismatch remote_tag "${SOURCE_TAG} is missing from origin"
      elif [[ "${REMOTE_TAG_COMMIT}" == "${HEAD_COMMIT}" ]]; then
        report remote_tag match "${SOURCE_TAG} -> ${REMOTE_TAG_COMMIT}"
      else
        mismatch remote_tag "${SOURCE_TAG} -> ${REMOTE_TAG_COMMIT}; HEAD -> ${HEAD_COMMIT}"
      fi
    else
      unavailable remote_tag "git ls-remote failed for origin"
    fi

    REMOTE_RELEASE_JSON=""
    if ! REMOTE_RELEASE_JSON="$(gh release view "${SOURCE_TAG}" --repo "${REMOTE_REPO}" \
      --json tagName,name,isDraft,isPrerelease,publishedAt,assets,url 2>/dev/null)"; then
      unavailable remote_release "gh could not read ${REMOTE_REPO} release ${SOURCE_TAG}"
    else
      REMOTE_RELEASE_TAG="$(jq -r '.tagName // empty' <<<"${REMOTE_RELEASE_JSON}")"
      REMOTE_RELEASE_NAME="$(jq -r '.name // empty' <<<"${REMOTE_RELEASE_JSON}")"
      REMOTE_RELEASE_DRAFT="$(jq -r 'if .isDraft == null then true else .isDraft end' <<<"${REMOTE_RELEASE_JSON}")"
      REMOTE_RELEASE_PRERELEASE="$(jq -r 'if .isPrerelease == null then true else .isPrerelease end' <<<"${REMOTE_RELEASE_JSON}")"
      if [[ "${REMOTE_RELEASE_TAG}" != "${SOURCE_TAG}" ]]; then
        mismatch remote_release_tag "${REMOTE_RELEASE_TAG:-missing}; expected ${SOURCE_TAG}"
      else
        report remote_release_tag match "${REMOTE_RELEASE_TAG}"
      fi
      if [[ "${REMOTE_RELEASE_NAME}" != "MailCLI ${SOURCE_TAG}" ]]; then
        mismatch remote_release_name "${REMOTE_RELEASE_NAME:-missing}; expected MailCLI ${SOURCE_TAG}"
      else
        report remote_release_name match "${REMOTE_RELEASE_NAME}"
      fi
      if [[ "${REMOTE_RELEASE_DRAFT}" == true || "${REMOTE_RELEASE_PRERELEASE}" == true ]]; then
        mismatch remote_release_state "draft=${REMOTE_RELEASE_DRAFT} prerelease=${REMOTE_RELEASE_PRERELEASE}"
      else
        report remote_release_state published "draft=false prerelease=false"
      fi

      for asset_name in "${ARCHIVE_NAME}" "${CHECKSUMS_NAME}" "${SIGNATURE_NAME}"; do
        REMOTE_ASSET_DIGEST="$(jq -r --arg name "${asset_name}" \
          '[.assets[] | select(.name == $name) | (.digest // "")][0] // empty' \
          <<<"${REMOTE_RELEASE_JSON}")"
        REMOTE_ASSET_SIZE="$(jq -r --arg name "${asset_name}" \
          '[.assets[] | select(.name == $name) | (.size // 0)][0] // 0' \
          <<<"${REMOTE_RELEASE_JSON}")"
        if [[ -z "${REMOTE_ASSET_DIGEST}" ]]; then
          mismatch "remote_asset_${asset_name}" "missing from ${SOURCE_TAG}"
          continue
        fi
        report "remote_asset_${asset_name}" present "${REMOTE_ASSET_DIGEST} bytes=${REMOTE_ASSET_SIZE}"
        LOCAL_ASSET_PATH="${DIST_DIRECTORY}/${asset_name}"
        if [[ -f "${LOCAL_ASSET_PATH}" ]]; then
          LOCAL_ASSET_DIGEST="sha256:$(file_sha256 "${LOCAL_ASSET_PATH}")"
          if [[ "${LOCAL_ASSET_DIGEST}" == "${REMOTE_ASSET_DIGEST}" ]]; then
            report "remote_asset_${asset_name}" match "local dist bytes and digest"
          else
            mismatch "remote_asset_${asset_name}" "local=${LOCAL_ASSET_DIGEST}; remote=${REMOTE_ASSET_DIGEST}"
          fi
        else
          unavailable "remote_asset_${asset_name}" "local comparison unavailable: ${LOCAL_ASSET_PATH}"
        fi
      done
    fi
  fi
else
  report remote_release skipped "pass --remote-required for origin tag and GitHub release comparison"
fi

printf '\nRelease state summary: mismatches=%d unavailable=%d\n' \
  "${MISMATCH_COUNT}" "${UNAVAILABLE_COUNT}"
if ((STRICT && (MISMATCH_COUNT > 0 || UNAVAILABLE_COUNT > 0))); then
  exit 1
fi
