#!/usr/bin/env bash
set -euo pipefail
umask 022

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
if [[ $# -ne 4 ]]; then
  printf 'Usage: assemble-release.sh VERSION MACOS_RELEASE_DIRECTORY LINUX_RELEASE_INPUTS LINUX_RELEASE_INPUTS\n' >&2
  exit 2
fi
VERSION="$1"
MACOS_DIRECTORY="$2"
LINUX_DIRECTORIES=("$3" "$4")
OUTPUT="${MAILCLI_RELEASE_DIRECTORY:-}"
SIGNING_KEY="${MAILCLI_RELEASE_SIGNING_KEY:-${HOME}/Library/Application Support/MailCLI/release-signing-key}"
EXPECTED_PUBLIC_KEY="${MAILCLI_RELEASE_EXPECTED_PUBLIC_KEY:-}"
DARWIN_NAME="mailcli_${VERSION}_darwin_arm64.tar.gz"
LINUX_NAMES=("mailcli_${VERSION}_linux_amd64.tar.gz" "mailcli_${VERSION}_linux_arm64.tar.gz")
OUTPUT_CREATED=0

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

CHECKOUT_VERSION="$(sed -nE 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*"([0-9]+\.[0-9]+\.[0-9]+)".*/\1/p' "${MAILCLI_ROOT}/internal/cli/run.go")"
if [[ ! "${VERSION}" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ || "${VERSION}" != "${CHECKOUT_VERSION}" ]]; then
  printf 'Release version must be the checkout version %s: %s\n' "${CHECKOUT_VERSION}" "${VERSION}" >&2
  exit 2
fi
for DIRECTORY in "${MACOS_DIRECTORY}" "${LINUX_DIRECTORIES[@]}"; do
  if [[ "${DIRECTORY}" != /* || ! -d "${DIRECTORY}" || -L "${DIRECTORY}" ]]; then
    printf 'Expected an absolute input directory: %s\n' "${DIRECTORY}" >&2
    exit 2
  fi
done
if [[ "${OUTPUT}" != /* || "${OUTPUT}" == / || -e "${OUTPUT}" || -L "${OUTPUT}" ]]; then
  printf 'Set MAILCLI_RELEASE_DIRECTORY to a new absolute directory\n' >&2
  exit 2
fi
if [[ -n "$(git -C "${MAILCLI_ROOT}" status --porcelain=v1 --untracked-files=all)" ]]; then
  printf 'Assemble the release from a clean MailCLI checkout.\n' >&2
  exit 2
fi
SOURCE_COMMIT="$(git -C "${MAILCLI_ROOT}" rev-parse --verify HEAD)"

release_sign() {
  go -C "${MAILCLI_ROOT}" run -mod=readonly ./cmd/mailcli-release-sign "$@"
}

verify_manifest_signature() {
  local ARGUMENTS=(verify --input "$1/SHA256SUMS" --signature "$1/SHA256SUMS.sig")
  [[ -z "${EXPECTED_PUBLIC_KEY}" ]] || ARGUMENTS+=(--public "${EXPECTED_PUBLIC_KEY}")
  release_sign "${ARGUMENTS[@]}"
}

require_files() {
  local DIRECTORY="$1"
  shift
  local NAME
  for NAME in "$@"; do
    if [[ ! -f "${DIRECTORY}/${NAME}" || -L "${DIRECTORY}/${NAME}" ]]; then
      fail "Missing regular release file: ${DIRECTORY}/${NAME}"
    fi
  done
}

# require_manifest FILE NAME... accepts exactly these checksum entries, in this order.
require_manifest() {
  local MANIFEST="$1"
  shift
  awk -v names="$*" '
    BEGIN { count = split(names, expected, " ") }
    NF != 2 || length($1) != 64 || $1 !~ /^[0-9a-f]+$/ || $2 != expected[NR] { valid = 0; exit }
    { valid = 1 }
    END { exit !(valid && NR == count) }
  ' "${MANIFEST}"
}

require_files "${MACOS_DIRECTORY}" "${DARWIN_NAME}" SHA256SUMS SHA256SUMS.sig
require_manifest "${MACOS_DIRECTORY}/SHA256SUMS" "${DARWIN_NAME}" ||
  fail "The macOS SHA256SUMS must list only ${DARWIN_NAME}"
verify_manifest_signature "${MACOS_DIRECTORY}" || fail 'The macOS SHA256SUMS signature does not verify'
(cd "${MACOS_DIRECTORY}" && shasum -a 256 -c SHA256SUMS) || fail 'The macOS archive does not match its signed checksum'

# Each Linux producer built both archives; matching manifests from two producer
# platforms are the reproducibility comparison.
PRODUCERS=()
for DIRECTORY in "${LINUX_DIRECTORIES[@]}"; do
  require_files "${DIRECTORY}" "${LINUX_NAMES[@]}" SHA256SUMS BUILD-INPUTS
  require_manifest "${DIRECTORY}/SHA256SUMS" "${LINUX_NAMES[@]}" ||
    fail "The Linux SHA256SUMS must list exactly the two Linux archives: ${DIRECTORY}"
  (cd "${DIRECTORY}" && shasum -a 256 -c SHA256SUMS) || fail "The Linux archives do not match their checksums: ${DIRECTORY}"
  grep -Fxq "source_commit=${SOURCE_COMMIT}" "${DIRECTORY}/BUILD-INPUTS" ||
    fail "The Linux release inputs were not built from ${SOURCE_COMMIT}: ${DIRECTORY}"
  PRODUCERS+=("$(sed -n 's/^producer_platform=//p' "${DIRECTORY}/BUILD-INPUTS")")
done
if [[ -z "${PRODUCERS[0]}" || -z "${PRODUCERS[1]}" || "${PRODUCERS[0]}" == "${PRODUCERS[1]}" ]]; then
  fail 'Compare Linux release inputs from two different producer platforms'
fi
cmp -s "${LINUX_DIRECTORIES[0]}/SHA256SUMS" "${LINUX_DIRECTORIES[1]}/SHA256SUMS" ||
  fail 'The two Linux producers built different archives'

cleanup_output() {
  local STATUS=$?
  if [[ "${STATUS}" -ne 0 && "${OUTPUT_CREATED}" -eq 1 ]]; then
    rm -rf -- "${OUTPUT}"
  fi
}
trap cleanup_output EXIT
mkdir -- "${OUTPUT}"
OUTPUT_CREATED=1
cp -- "${LINUX_DIRECTORIES[0]}/${LINUX_NAMES[0]}" "${LINUX_DIRECTORIES[0]}/${LINUX_NAMES[1]}" \
  "${MACOS_DIRECTORY}/${DARWIN_NAME}" "${OUTPUT}/"
# The release manifest is the verified Linux manifest followed by the signed macOS entry.
cat "${LINUX_DIRECTORIES[0]}/SHA256SUMS" "${MACOS_DIRECTORY}/SHA256SUMS" >"${OUTPUT}/SHA256SUMS"
require_manifest "${OUTPUT}/SHA256SUMS" "${LINUX_NAMES[@]}" "${DARWIN_NAME}" ||
  fail 'The assembled SHA256SUMS has unexpected contents'
(cd "${OUTPUT}" && shasum -a 256 -c SHA256SUMS) || fail 'The assembled archives do not match SHA256SUMS'
SIGN_ARGUMENTS=(sign --private "${SIGNING_KEY}" --input "${OUTPUT}/SHA256SUMS" --output "${OUTPUT}/SHA256SUMS.sig")
[[ -z "${EXPECTED_PUBLIC_KEY}" ]] || SIGN_ARGUMENTS+=(--expected-public "${EXPECTED_PUBLIC_KEY}")
release_sign "${SIGN_ARGUMENTS[@]}"
verify_manifest_signature "${OUTPUT}" || fail 'The assembled SHA256SUMS signature does not verify'
chmod 0644 "${OUTPUT}"/*
printf 'Signed release assets written to %s\n' "${OUTPUT}"
