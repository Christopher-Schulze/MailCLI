#!/usr/bin/env bash
set -euo pipefail

# A schema-2 receipt binds two identities: the build identity (source, Go and C
# toolchain, build environment, lint tool, parallelism) and the vulnerability
# identity (govulncheck scanner and database state). Earlier schemas are stale.

# validate_full_receipt accepts the full run: its log and build identity.
validate_full_receipt() {
  local PROOF_PATH="$1" LOG_PATH="$2" BUILD_IDENTITY="$3" EXPECTED_HEAD="$4" EXPECTED_TREE="$5"
  [[ -f "${PROOF_PATH}" && ! -L "${PROOF_PATH}" && -f "${LOG_PATH}" && ! -L "${LOG_PATH}" ]] || return 1
  grep -qx 'gate_tier=full' "${LOG_PATH}" || return 1
  grep -Eq $'^shell_test_receipt=[0-9a-f]{64}\tcore-checks$' "${LOG_PATH}" || return 1
  local RECEIPT_HASH
  RECEIPT_HASH="$(shasum -a 256 "${LOG_PATH}" | awk '{print $1}')" || return 1
  jq -e --arg identity "${BUILD_IDENTITY}" --arg head "${EXPECTED_HEAD}" --arg tree "${EXPECTED_TREE}" --arg receipt "${RECEIPT_HASH}" \
    '.schema == 2 and .build_identity == $identity and .head == $head and .tree == $tree and .full_gate == "passed" and .receipt_sha256 == $receipt' \
    "${PROOF_PATH}" >/dev/null
}

# validate_vulnerability_receipt accepts the vulnerability verdict recorded for
# the current scanner and database state.
validate_vulnerability_receipt() {
  local PROOF_PATH="$1" LOG_PATH="$2" VULNERABILITY_IDENTITY="$3"
  [[ -n "${VULNERABILITY_IDENTITY}" && -f "${PROOF_PATH}" && ! -L "${PROOF_PATH}" && -f "${LOG_PATH}" && ! -L "${LOG_PATH}" ]] || return 1
  grep -qx 'vulnerability_check=passed' "${LOG_PATH}" || return 1
  local RECEIPT_HASH
  RECEIPT_HASH="$(shasum -a 256 "${LOG_PATH}" | awk '{print $1}')" || return 1
  jq -e --arg identity "${VULNERABILITY_IDENTITY}" --arg receipt "${RECEIPT_HASH}" \
    '.schema == 2 and .vulnerability_identity == $identity and .vulnerability_check == "passed" and .vulnerability_receipt_sha256 == $receipt' \
    "${PROOF_PATH}" >/dev/null
}

proof_tool_path() {
  local TOOL_PATH
  TOOL_PATH="$(command -v "$1" || true)"
  [[ -n "${TOOL_PATH}" ]] || TOOL_PATH="$(go env GOPATH)/bin/$1"
  [[ -x "${TOOL_PATH}" ]] || { printf 'Full proof requires %s\n' "$1" >&2; return 1; }
  printf '%s\n' "${TOOL_PATH}"
}

# build_identity hashes every effective build input of the full run. Build
# tags reach the run only through GOFLAGS, which is part of the hashed env.
build_identity() {
  {
    git rev-parse HEAD 'HEAD^{tree}' || return 1
    git write-tree || return 1
    go version || return 1
    go env -json GOVERSION GOTOOLCHAIN GOOS GOARCH GOARM64 GOAMD64 GOEXPERIMENT CGO_ENABLED GOFLAGS GOWORK \
      CC CXX CGO_CFLAGS CGO_CPPFLAGS CGO_CXXFLAGS CGO_LDFLAGS || return 1
    local COMPILER COMPILER_VERSION LINTER LINTER_DIGEST
    COMPILER="$(go env CC)" || return 1
    COMPILER_VERSION="$("${COMPILER}" --version 2>/dev/null || true)"
    COMPILER_VERSION="${COMPILER_VERSION%%$'\n'*}"
    [[ -n "${COMPILER_VERSION}" ]] || { printf 'Full proof requires a C compiler that reports its version: %s\n' "${COMPILER}" >&2; return 1; }
    printf 'cc_version=%s\n' "${COMPILER_VERSION}"
    LINTER="$(proof_tool_path golangci-lint)" || return 1
    LINTER_DIGEST="$(shasum -a 256 "${LINTER}" | awk '{print $1}')"
    [[ -n "${LINTER_DIGEST}" ]] || { printf 'Full proof could not hash %s\n' "${LINTER}" >&2; return 1; }
    printf '%s\n' "${LINTER_DIGEST}"
    printf 'cpus=%s\npackages=%s\n' "${MAILCLI_TEST_CPUS:-4}" "${MAILCLI_TEST_PACKAGES:-4}"
  } | shasum -a 256 | awk '{print $1}'
}

# vulnerability_identity hashes the scanner binary and the database state that
# `govulncheck -version` reports (database URL and last update time).
vulnerability_identity() {
  local SCANNER VERSION
  SCANNER="$(proof_tool_path govulncheck)" || return 1
  VERSION="$("${SCANNER}" -version 2>/dev/null)" || return 1
  grep -q '^DB updated: ' <<<"${VERSION}" || return 1
  {
    shasum -a 256 "${SCANNER}" | awk '{print $1}'
    printf '%s\n' "${VERSION}"
  } | shasum -a 256 | awk '{print $1}'
}

[[ "${BASH_SOURCE[0]}" == "$0" ]] || return 0

[[ "$#" == 2 && ( "$1" == run || "$1" == check ) ]] || {
  printf 'Usage: manage-full-proof.sh run|check ROOT\n' >&2
  exit 2
}
MODE="$1"
for FLAG in MAILCLI_LIVE_TESTS MAILCLI_KEYCHAIN_LIVE MAILCLI_LIVE_RESPONSIVENESS; do
  [[ "${!FLAG:-}" != 1 ]] || { printf 'Full push proof is non-live; use --full-checks for explicitly requested live stages\n' >&2; exit 2; }
done
ROOT="$(cd "$2" && pwd -P)"
cd "${ROOT}"
export GOWORK=off
GIT_DIRECTORY="$(git rev-parse --absolute-git-dir)"
PROOF="${GIT_DIRECTORY}/mailcli-full-proof.json"
PROOF_LOG="${GIT_DIRECTORY}/mailcli-full-proof.log"
VULNERABILITY_LOG="${GIT_DIRECTORY}/mailcli-full-proof-vulnerability.log"

require_clean_integrated_state() {
  [[ -z "$(git status --porcelain=v1 --untracked-files=all)" ]] || {
    printf 'Full proof requires a clean HEAD, index and worktree\n' >&2
    return 1
  }
  [[ ! -d "${GIT_DIRECTORY}/mailcli-write-lease" ]] || {
    printf 'Full proof requires the integrated queue with no active writer\n' >&2
    return 1
  }
  [[ -z "$(git ls-files -v | grep -E '^[a-zS] ' || true)" ]] || {
    printf 'Full proof refuses hidden tracked index flags\n' >&2
    return 1
  }
  source "${ROOT}/scripts/utils/check-go-toolchain.sh"
  check_go_toolchain "${ROOT}" >&2 || return "$?"
}

require_clean_integrated_state
HEAD="$(git rev-parse HEAD)"
TREE="$(git write-tree)"
BUILD_IDENTITY="$(build_identity)"
# Empty when the scanner cannot report its database state (for example offline).
VULNERABILITY_IDENTITY="$(vulnerability_identity || true)"
BUILD_VALID=false
VULNERABILITY_VALID=false
! validate_full_receipt "${PROOF}" "${PROOF_LOG}" "${BUILD_IDENTITY}" "${HEAD}" "${TREE}" || BUILD_VALID=true
! validate_vulnerability_receipt "${PROOF}" "${VULNERABILITY_LOG}" "${VULNERABILITY_IDENTITY}" || VULNERABILITY_VALID=true
if [[ "${BUILD_VALID}" == true && "${VULNERABILITY_VALID}" == true ]]; then
  printf 'full_proof=valid\nfull_proof_reused=true\nhead=%s\n' "${HEAD}"
  exit 0
fi
if [[ "${MODE}" != run ]]; then
  if [[ "${BUILD_VALID}" == true ]]; then
    printf 'Full proof vulnerability verdict is stale: the scanner or its database changed\n' >&2
  else
    printf 'Full proof is missing, incomplete or stale\n' >&2
  fi
  exit 1
fi
for PROOF_PATH in "${PROOF}" "${PROOF_LOG}" "${VULNERABILITY_LOG}"; do
  [[ ! -L "${PROOF_PATH}" ]] || { printf 'Full proof file must not be a symlink: %s\n' "${PROOF_PATH}" >&2; exit 1; }
  [[ ! -e "${PROOF_PATH}" || -f "${PROOF_PATH}" ]] || { printf 'Full proof file must be regular: %s\n' "${PROOF_PATH}" >&2; exit 1; }
done
umask 077
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-full-proof.XXXXXX")"
trap 'rm -rf -- "${TEST_ROOT}"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
if [[ "${BUILD_VALID}" == true ]]; then
  # Only the vulnerability identity changed: rerun only the scan.
  SCOPE=vulnerability
  cp "${PROOF_LOG}" "${TEST_ROOT}/output"
  source "${ROOT}/scripts/utils/run-vulnerability-check.sh"
  run_vulnerability_check "${ROOT}" | tee "${TEST_ROOT}/vulnerability"
else
  SCOPE=full
  "${ROOT}/scripts/utils/run-staged-gate.sh" "${ROOT}" "${HEAD}" "${TREE}" --full | tee "${TEST_ROOT}/output"
  grep -qx 'gate_tier=full' "${TEST_ROOT}/output"
  [[ "$(build_identity)" == "${BUILD_IDENTITY}" ]] || { printf 'Full verification source/environment changed\n' >&2; exit 1; }
  # The full run's log carries its vulnerability verdict.
  cp "${TEST_ROOT}/output" "${TEST_ROOT}/vulnerability"
fi
grep -qx 'vulnerability_check=passed' "${TEST_ROOT}/vulnerability"
[[ -n "${VULNERABILITY_IDENTITY}" && "$(vulnerability_identity)" == "${VULNERABILITY_IDENTITY}" ]] || {
  printf 'Vulnerability scanner or database changed during verification\n' >&2
  exit 1
}
RECEIPT_HASH="$(shasum -a 256 "${TEST_ROOT}/output" | awk '{print $1}')"
VULNERABILITY_RECEIPT_HASH="$(shasum -a 256 "${TEST_ROOT}/vulnerability" | awk '{print $1}')"
jq -n --arg build "${BUILD_IDENTITY}" --arg vulnerability "${VULNERABILITY_IDENTITY}" --arg head "${HEAD}" --arg tree "${TREE}" \
  --arg receipt "${RECEIPT_HASH}" --arg vulnerability_receipt "${VULNERABILITY_RECEIPT_HASH}" \
  '{schema:2,build_identity:$build,vulnerability_identity:$vulnerability,head:$head,tree:$tree,receipt_sha256:$receipt,vulnerability_receipt_sha256:$vulnerability_receipt,full_gate:"passed",vulnerability_check:"passed"}' \
  >"${TEST_ROOT}/proof"
validate_full_receipt "${TEST_ROOT}/proof" "${TEST_ROOT}/output" "${BUILD_IDENTITY}" "${HEAD}" "${TREE}"
validate_vulnerability_receipt "${TEST_ROOT}/proof" "${TEST_ROOT}/vulnerability" "${VULNERABILITY_IDENTITY}"
for PROOF_PATH in "${PROOF}" "${PROOF_LOG}" "${VULNERABILITY_LOG}"; do
  [[ ! -e "${PROOF_PATH}" ]] || mv "${PROOF_PATH}" "${TEST_ROOT}/previous-$(basename "${PROOF_PATH}")"
done
mv "${TEST_ROOT}/output" "${PROOF_LOG}"
mv "${TEST_ROOT}/vulnerability" "${VULNERABILITY_LOG}"
mv "${TEST_ROOT}/proof" "${PROOF}"
printf 'full_proof=recorded\nfull_proof_scope=%s\nfull_gate=passed\nhead=%s\ntree=%s\n' "${SCOPE}" "${HEAD}" "${TREE}"
