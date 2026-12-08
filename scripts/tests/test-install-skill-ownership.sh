#!/usr/bin/env bash
set -euo pipefail

# The macOS installer replaces an existing skill destination only when it is
# MailCLI-managed: recorded by its receipt or an unmodified published tree.
MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)}"
INSTALLER="${MAILCLI_ROOT}/scripts/release/install.sh"
PUBLISHED_FIXTURE="${MAILCLI_ROOT}/scripts/tests/fixtures/published-skill-v1.0.2"
DIGEST_FIXTURE="${MAILCLI_ROOT}/internal/cli/testdata/managed-skill-digest"
EXPECTED_FIXTURE_DIGEST="$(<"${MAILCLI_ROOT}/internal/cli/testdata/managed-skill-digest.sha256")"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-skill-ownership-test.XXXXXX")"
TEST_HOME="${TEST_ROOT}/home"
PACKAGE_ROOT="${TEST_ROOT}/package"
BINARY_DESTINATION="${TEST_ROOT}/install/bin/mailcli"
SKILL_DESTINATION="${TEST_ROOT}/install/skills/mailcli"
SKILL_RECEIPT="${TEST_HOME}/Library/Application Support/MailCLI/skill-receipt-$(printf '%s' "${SKILL_DESTINATION}" | shasum -a 256 | awk '{print $1}')"

cleanup() {
  if [[ "${TEST_ROOT}" == *"/mailcli-skill-ownership-test."* && -d "${TEST_ROOT}" ]]; then
    rm -rf "${TEST_ROOT}"
  fi
}
trap cleanup EXIT

fail() {
  printf '%s\n' "$1" >&2
  exit 1
}

mkdir -p "${TEST_HOME}" "${PACKAGE_ROOT}/bin" "${PACKAGE_ROOT}/skills/mailcli/agents" "$(dirname "${SKILL_DESTINATION}")"
cp "${INSTALLER}" "${PACKAGE_ROOT}/install.sh"
printf '#!/bin/sh\nprintf "mailcli 9.9.9\\n"\n' >"${PACKAGE_ROOT}/bin/mailcli"
chmod 0755 "${PACKAGE_ROOT}/bin/mailcli"
printf 'release skill\n' >"${PACKAGE_ROOT}/skills/mailcli/SKILL.md"
printf 'release agent\n' >"${PACKAGE_ROOT}/skills/mailcli/agents/openai.yaml"

run_installer() {
  HOME="${TEST_HOME}" MAILCLI_BINARY_DESTINATION="${BINARY_DESTINATION}" \
    MAILCLI_SKILL_DESTINATION="${SKILL_DESTINATION}" "${PACKAGE_ROOT}/install.sh"
}

# expect_refusal ENTRY: the installer stops before any change and names the
# first unrecognized entry; destination tree and binary stay byte-identical.
expect_refusal() {
  local entry="$1"
  local output
  rm -rf "${TEST_ROOT}/before"
  cp -Rp "${SKILL_DESTINATION}" "${TEST_ROOT}/before"
  local binary_before="absent"
  [[ ! -e "${BINARY_DESTINATION}" ]] || binary_before="$(shasum -a 256 <"${BINARY_DESTINATION}")"
  if output="$(run_installer 2>&1)"; then
    fail "Installer replaced an unmanaged skill destination (${entry})"
  fi
  grep -Fq "Skill destination is not a MailCLI-managed skill: ${SKILL_DESTINATION} (first unrecognized entry: ${entry})" <<<"${output}" ||
    fail "Unexpected refusal output: ${output}"
  diff -r "${TEST_ROOT}/before" "${SKILL_DESTINATION}" >/dev/null || fail "Refused installation changed the skill destination"
  local binary_after="absent"
  [[ ! -e "${BINARY_DESTINATION}" ]] || binary_after="$(shasum -a 256 <"${BINARY_DESTINATION}")"
  [[ "${binary_after}" == "${binary_before}" ]] || fail "Refused installation changed the binary"
  [[ ! -e "${SKILL_DESTINATION}.mailcli-backup" ]] || fail "Refused installation left a skill backup"
}

expect_installed() {
  diff -r "${PACKAGE_ROOT}/skills/mailcli" "${SKILL_DESTINATION}" >/dev/null || fail "Installed skill differs from the release skill"
  [[ -f "${SKILL_RECEIPT}" && "$(stat -f '%Lp' "${SKILL_RECEIPT}")" == 600 ]] || fail "Skill receipt missing or not mode 0600"
  [[ "$(sed -n '1p;2p;4p' "${SKILL_RECEIPT}")" == $'2\nmanaged\n'"${SKILL_DESTINATION}" ]] || fail "Skill receipt header is wrong"
  [[ "$(sed -n 3p "${SKILL_RECEIPT}")" == "${BINARY_DESTINATION}" ]] || fail "Skill receipt binary path is wrong"
}

# Canonical digest parity with managedSkillDigest under both locales and with
# both digest programs (a failing program selects the shasum fallback).
DIGEST_FUNCTIONS="$(sed -n '/^# SHA-256 comes from/,/^# Canonical skill digests/p;/^skill_entries() {/,/^}/p;/^skill_digest() {/,/^}/p' "${INSTALLER}")"
for digest_program in /usr/bin/openssl /usr/bin/false; do
  for locale in C en_US.UTF-8; do
    actual="$(MAILCLI_INSTALL_OPENSSL="${digest_program}" LC_ALL="${locale}" \
      bash -c 'set -euo pipefail; eval "$1"; skill_digest "$2"' _ "${DIGEST_FUNCTIONS}" "${DIGEST_FIXTURE}")"
    [[ "${actual}" == "${EXPECTED_FIXTURE_DIGEST}" ]] ||
      fail "Installer skill digest with ${digest_program} under ${locale} = ${actual}; want ${EXPECTED_FIXTURE_DIGEST}"
  done
done

# A published tree with one foreign file is not replaced.
cp -R "${PUBLISHED_FIXTURE}" "${SKILL_DESTINATION}"
printf 'user notes\n' >"${SKILL_DESTINATION}/notes.txt"
expect_refusal "./notes.txt"
[[ ! -e "${SKILL_RECEIPT}" ]] || fail "Refused installation wrote a receipt"

# A published tree with one changed byte is not replaced. Without the original
# tree the message can only name the first entry that differs from the release.
rm -f "${SKILL_DESTINATION}/notes.txt"
printf 'x' >>"${SKILL_DESTINATION}/agents/openai.yaml"
expect_refusal "./SKILL.md, which differs from this release"

# An unmodified published tree without a receipt is replaced; a receipt follows.
rm -rf "${SKILL_DESTINATION}"
cp -R "${PUBLISHED_FIXTURE}" "${SKILL_DESTINATION}"
run_installer >/dev/null
expect_installed

# The receipt makes a tree that no published archive contains replaceable.
printf 'next release skill\n' >"${PACKAGE_ROOT}/skills/mailcli/SKILL.md"
run_installer >/dev/null
expect_installed

# A receipt does not cover content added after the installation.
printf 'user notes\n' >"${SKILL_DESTINATION}/notes.txt"
expect_refusal "./notes.txt"
rm -f "${SKILL_DESTINATION}/notes.txt"

# An unreadable file in the destination is named; the tree is not reported as
# unmanaged and stays unchanged.
chmod 0000 "${SKILL_DESTINATION}/SKILL.md"
if output="$(run_installer 2>&1)"; then
  chmod 0600 "${SKILL_DESTINATION}/SKILL.md"
  fail "Installer replaced a skill destination with an unreadable file"
fi
chmod 0600 "${SKILL_DESTINATION}/SKILL.md"
grep -Fq "Could not read ${SKILL_DESTINATION}/SKILL.md" <<<"${output}" || fail "Unreadable entry was not named: ${output}"
! grep -Fq 'is not a MailCLI-managed skill' <<<"${output}" || fail "Unreadable destination was reported as unmanaged: ${output}"
expect_installed

# Durability boundaries: a sync shim counts the installer's global syncs and
# SIGKILLs the installer right after the Nth one. Every boundary of an update
# and of a first installation must resume to the complete release on rerun.
# Process loss needs no device flush, so the shim does not call /bin/sync.
SYNC_SHIM="${TEST_ROOT}/sync-shim"
mkdir -p "${SYNC_SHIM}"
cat >"${SYNC_SHIM}/sync" <<'SHIM'
#!/bin/bash
count=$(( $(cat "${MAILCLI_TEST_SYNC_COUNT}" 2>/dev/null || printf 0) + 1 ))
printf '%s\n' "${count}" >"${MAILCLI_TEST_SYNC_COUNT}"
if [[ "${count}" == "${MAILCLI_TEST_SYNC_KILL_AT:-0}" ]]; then
  kill -KILL "${PPID}"
fi
SHIM
chmod 0755 "${SYNC_SHIM}/sync"

counted_installer() {
  local kill_at="$1"
  rm -f "${TEST_ROOT}/sync-count"
  PATH="${SYNC_SHIM}:${PATH}" MAILCLI_TEST_SYNC_COUNT="${TEST_ROOT}/sync-count" MAILCLI_TEST_SYNC_KILL_AT="${kill_at}" \
    run_installer >/dev/null 2>&1
}

expect_clean_release() {
  expect_installed
  [[ "$(MAILCLI_OUTPUT=human "${BINARY_DESTINATION}")" == "mailcli 9.9.9" ]] || fail "Installed binary differs from the release"
  [[ ! -e "${BINARY_DESTINATION}.mailcli-backup" && ! -e "${SKILL_DESTINATION}.mailcli-backup" ]] ||
    fail "Resumed installation left a backup"
  [[ -z "$(find "${TEST_HOME}/Library/Application Support/MailCLI/install-transactions" -mindepth 1 -print -quit 2>/dev/null)" ]] ||
    fail "Resumed installation left a transaction"
}

for scenario in update first; do
  if [[ "${scenario}" == first ]]; then
    rm -rf "${SKILL_DESTINATION}" "${BINARY_DESTINATION}" "${SKILL_RECEIPT}"
  fi
  counted_installer 0 || fail "Counted ${scenario} installation failed"
  total="$(<"${TEST_ROOT}/sync-count")"
  printf 'installer_global_syncs.%s=%s\n' "${scenario}" "${total}"
  expect_clean_release
  for boundary in $(seq 1 "${total}"); do
    if [[ "${scenario}" == first ]]; then
      rm -rf "${SKILL_DESTINATION}" "${BINARY_DESTINATION}" "${SKILL_RECEIPT}"
    fi
    if counted_installer "${boundary}"; then
      fail "Installer survived the kill at ${scenario} sync ${boundary}"
    fi
    counted_installer 0 || fail "Rerun after the kill at ${scenario} sync ${boundary} failed"
    expect_clean_release
  done
done

printf 'Skill ownership installer tests passed\n'
