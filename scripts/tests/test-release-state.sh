#!/usr/bin/env bash
set -euo pipefail

# report-release-state.sh verifies the signature cryptographically, compares
# the installed binary with the verified archive, and expects the skill as the
# installation receipt records it.
MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)}"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-release-state-test.XXXXXX")"
TEST_ROOT="$(cd -P "${TEST_ROOT}" && pwd)"
trap 'rm -rf -- "${TEST_ROOT}"' EXIT
fail() { printf 'test-release-state: %s\n' "$1" >&2; exit 1; }

case "$(uname -s):$(uname -m)" in
  Darwin:arm64) TARGET=darwin_arm64; SKILL_SOURCE=mailcli; sha256() { shasum -a 256 | awk '{print $1}'; } ;;
  Linux:x86_64) TARGET=linux_amd64; SKILL_SOURCE=mailcli-linux; sha256() { sha256sum | awk '{print $1}'; } ;;
  Linux:aarch64) TARGET=linux_arm64; SKILL_SOURCE=mailcli-linux; sha256() { sha256sum | awk '{print $1}'; } ;;
  *) printf 'test-release-state: unsupported platform, skipped\n'; exit 0 ;;
esac
VERSION="$(awk -F'"' '$1 ~ /^[[:space:]]*version[[:space:]]*=/ {print $2; exit}' "${MAILCLI_ROOT}/internal/cli/run.go")"
ARCHIVE_ROOT="mailcli_${VERSION}_${TARGET}"
DIST="${TEST_ROOT}/dist"
INSTALL_HOME="${TEST_ROOT}/home"
BINARY="${INSTALL_HOME}/.local/bin/mailcli"
SKILL="${INSTALL_HOME}/.agents/skills/mailcli"
mkdir -p "${DIST}" "${TEST_ROOT}/package/${ARCHIVE_ROOT}/bin" "${TEST_ROOT}/keys" "$(dirname "${BINARY}")" "$(dirname "${SKILL}")"
chmod 0700 "${TEST_ROOT}/keys"

signer() { go -C "${MAILCLI_ROOT}" run -mod=readonly ./cmd/mailcli-release-sign "$@"; }
PUBLIC_KEY="$(signer keygen --private "${TEST_ROOT}/keys/release.key")"
printf '#!/bin/sh\nprintf "mailcli %s\\n"\n' "${VERSION}" >"${TEST_ROOT}/package/${ARCHIVE_ROOT}/bin/mailcli"
chmod 0755 "${TEST_ROOT}/package/${ARCHIVE_ROOT}/bin/mailcli"
tar -czf "${DIST}/${ARCHIVE_ROOT}.tar.gz" -C "${TEST_ROOT}/package" "${ARCHIVE_ROOT}"
printf '%s  %s\n' "$(sha256 <"${DIST}/${ARCHIVE_ROOT}.tar.gz")" "${ARCHIVE_ROOT}.tar.gz" >"${DIST}/SHA256SUMS"
signer sign --private "${TEST_ROOT}/keys/release.key" --input "${DIST}/SHA256SUMS" \
  --output "${DIST}/SHA256SUMS.sig" --expected-public "${PUBLIC_KEY}"
cp "${TEST_ROOT}/package/${ARCHIVE_ROOT}/bin/mailcli" "${BINARY}"
cp -R "${MAILCLI_ROOT}/skills/${SKILL_SOURCE}" "${SKILL}"

skill_digest() {
  (
    cd "$1"
    find . -mindepth 1 -print | LC_ALL=C sort | while IFS= read -r entry; do
      if [[ -d "${entry}" ]]; then
        printf 'd  %s\n' "${entry}"
      else
        printf 'f %s  %s\n' "$(sha256 <"${entry}")" "${entry}"
      fi
    done
  ) | sha256
}
receipt_path() {
  if [[ "${TARGET}" == darwin_arm64 ]]; then
    printf '%s/Library/Application Support/MailCLI/skill-receipt-%s\n' "${INSTALL_HOME}" "$(printf '%s' "${SKILL}" | sha256)"
  else
    printf '%s/.local/state/mailcli/linux-update-skill-%s\n' "${INSTALL_HOME}" "$(printf '%s' "${BINARY}" | sha256)"
  fi
}
RECEIPT="$(receipt_path)"
mkdir -p "$(dirname "${RECEIPT}")"
write_receipt() {
  printf '2\n%s\n%s\n%s\n%s\n' "$1" "${3:-${BINARY}}" "${SKILL}" "$2" >"${RECEIPT}"
  chmod 0600 "${RECEIPT}"
}

run_report() {
  env -u XDG_STATE_HOME MAILCLI_DIST_DIRECTORY="${DIST}" MAILCLI_INSTALL_HOME="${INSTALL_HOME}" \
    MAILCLI_RELEASE_PUBLIC_KEY="${PUBLIC_KEY}" "${MAILCLI_ROOT}/scripts/tests/report-release-state.sh" \
    >"${TEST_ROOT}/report.log" 2>&1 || fail "report failed: $(cat "${TEST_ROOT}/report.log")"
}
expect_line() {
  grep -Eq "^$1[[:space:]]+$2([[:space:]]|$)" "${TEST_ROOT}/report.log" ||
    fail "expected '$1 $2' in: $(cat "${TEST_ROOT}/report.log")"
}
refuse_line() {
  if grep -Eq "^$1[[:space:]]+$2([[:space:]]|$)" "${TEST_ROOT}/report.log"; then
    fail "unexpected '$1 $2' in: $(cat "${TEST_ROOT}/report.log")"
  fi
}

write_receipt managed "$(skill_digest "${SKILL}")"
run_report
expect_line dist_signature_check pass
expect_line installed_binary match
expect_line skill_receipt present
expect_line skill_receipt_binary match
expect_line installed_skill_receipt match
expect_line installed_skill match

write_receipt managed "$(skill_digest "${SKILL}")" "${INSTALL_HOME}/other/mailcli"
run_report
expect_line skill_receipt_binary mismatch
write_receipt managed "$(skill_digest "${SKILL}")"

printf 'drift\n' >"${SKILL}/drift.md"
run_report
expect_line installed_skill_receipt mismatch
rm "${SKILL}/drift.md"

printf 'local build\n' >>"${BINARY}"
run_report
expect_line installed_binary mismatch
cp "${TEST_ROOT}/package/${ARCHIVE_ROOT}/bin/mailcli" "${BINARY}"

printf 'other manifest\n' >"${TEST_ROOT}/other"
rm "${DIST}/SHA256SUMS.sig"
signer sign --private "${TEST_ROOT}/keys/release.key" --input "${TEST_ROOT}/other" \
  --output "${DIST}/SHA256SUMS.sig" --expected-public "${PUBLIC_KEY}"
run_report
expect_line dist_signature_check mismatch
expect_line installed_binary reference_unavailable
refuse_line installed_binary match

write_receipt opt_out ''
rm -rf "${SKILL}"
run_report
expect_line installed_skill not_expected
refuse_line installed_skill mismatch
printf 'release_state_test=passed\n'
