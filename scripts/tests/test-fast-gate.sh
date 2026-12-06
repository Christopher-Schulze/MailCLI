#!/usr/bin/env bash
set -euo pipefail

ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
source "${ROOT}/scripts/utils/check-go-toolchain.sh"
source "${ROOT}/scripts/utils/manage-full-proof.sh"
check_go_toolchain "${ROOT}"
# -vet=off: golangci-lint runs govet for this package in the gate's lint step.
go test -mod=readonly -vet=off -count=1 "${ROOT}/scripts/utils/select-gate-packages"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-fast-gate-test.XXXXXX")"
cleanup() {
  local STATUS="$?"
  if [[ "${STATUS}" != 0 ]]; then
    for LOG in "${TEST_ROOT}/"*.log; do
      [[ ! -f "${LOG}" ]] || { printf 'Failed fixture evidence: %s\n' "${LOG}" >&2; tail -n 30 "${LOG}" >&2; }
    done
  fi
  rm -rf -- "${TEST_ROOT}"
}
trap cleanup EXIT
REPOSITORY="${TEST_ROOT}/repository"
mkdir -p "${REPOSITORY}/scripts/utils" "${REPOSITORY}/scripts/tests" \
  "${REPOSITORY}/leaf" "${REPOSITORY}/consumer" "${REPOSITORY}/unrelated"
cp -R "${ROOT}/scripts/utils/select-gate-packages" "${REPOSITORY}/scripts/utils/"
cp "${ROOT}/.golangci.yml" "${REPOSITORY}/.golangci.yml"
cp "${ROOT}/scripts/tests/"test*.sh "${REPOSITORY}/scripts/tests/"
for NAME in run-fast-gate.sh run-staged-gate.sh manage-full-proof.sh manage-write-lease.sh check-go-toolchain.sh run-vulnerability-check.sh golangci-lint-version; do
  cp "${ROOT}/scripts/utils/${NAME}" "${REPOSITORY}/scripts/utils/${NAME}"
done
printf 'module gatefixture\n\ngo %s\n' "${GOTOOLCHAIN#go}" >"${REPOSITORY}/go.mod"
printf 'package leaf\n\nfunc Value() int { return 1 }\n' >"${REPOSITORY}/leaf/value.go"
printf 'package unrelated\n\nfunc Value() int { return 1 }\n' >"${REPOSITORY}/unrelated/value.go"
printf 'package consumer\n\nimport "gatefixture/leaf"\n\nfunc Value() int { return leaf.Value() }\n' >"${REPOSITORY}/consumer/value.go"
printf 'package consumer\n\nimport "testing"\n\nfunc TestLeaf(t *testing.T) { if Value() != 1 { t.Fatal("changed leaf reached unchanged consumer") } }\n' \
  >"${REPOSITORY}/consumer/value_test.go"
gofmt -w "${REPOSITORY}/consumer/value_test.go"
git -C "${REPOSITORY}" init -q -b main
git -C "${REPOSITORY}" config user.name 'MailCLI Test'
git -C "${REPOSITORY}" config user.email 'mailcli-test@example.invalid'

stage_path() {
  local PATH_NAME="$1"
  local MODE=100644
  [[ ! -x "${REPOSITORY}/${PATH_NAME}" ]] || MODE=100755
  local BLOB
  BLOB="$(git -C "${REPOSITORY}" hash-object -w "${REPOSITORY}/${PATH_NAME}")"
  git -C "${REPOSITORY}" update-index --add --cacheinfo "${MODE},${BLOB},${PATH_NAME}"
}
while IFS= read -r -d '' PATH_NAME; do stage_path "${PATH_NAME}"; done \
  < <(git -C "${REPOSITORY}" ls-files --others --exclude-standard -z)
BASELINE_TREE="$(git -C "${REPOSITORY}" write-tree)"
BASELINE_HEAD="$(printf 'fast gate fixture\n' | git -C "${REPOSITORY}" commit-tree "${BASELINE_TREE}")"
git -C "${REPOSITORY}" checkout -q --detach "${BASELINE_HEAD}"
ACQUIRE="$(MAILCLI_WRITE_ROOT="${REPOSITORY}" "${REPOSITORY}/scripts/utils/manage-write-lease.sh" acquire 506 fixture leaf/value.go)"
TOKEN="$(printf '%s\n' "${ACQUIRE}" | sed -n 's/^write_lease_token=//p')"
RECEIPT="${REPOSITORY}/.git/mailcli-write-lease/lint_identity"

printf 'package leaf\n\nfunc Value() int { return 2 }\n' >"${REPOSITORY}/leaf/value.go"
stage_path leaf/value.go
STATUS=0
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --fast "${RECEIPT}" >"${TEST_ROOT}/dependency.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 ]]
grep -q 'changed leaf reached unchanged consumer' "${TEST_ROOT}/dependency.log"
grep -qx 'selected_package=gatefixture/consumer' "${TEST_ROOT}/dependency.log"
! grep -qx 'selected_package=gatefixture/unrelated' "${TEST_ROOT}/dependency.log" || exit 1

printf 'package leaf\n\nimport "io"\n\nfunc Value() int { return 1 }\nfunc Close(c io.Closer) { c.Close() }\n' >"${REPOSITORY}/leaf/value.go"
gofmt -w "${REPOSITORY}/leaf/value.go"
stage_path leaf/value.go
STATUS=0
MAILCLI_WRITE_ROOT="${REPOSITORY}" "${REPOSITORY}/scripts/utils/manage-write-lease.sh" review "${TOKEN}" \
  >"${TEST_ROOT}/review.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 && ! -e "${REPOSITORY}/.git/mailcli-write-lease/reviewed_patch_sha256" ]]
grep -q '(errcheck)' "${TEST_ROOT}/review.log"

printf 'package leaf\n\nimport "io"\n\nfunc Value() int { return 1 }\nfunc Close(c io.Closer) error { return c.Close() }\n' >"${REPOSITORY}/leaf/value.go"
gofmt -w "${REPOSITORY}/leaf/value.go"
STATUS=0
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --lint-only "${RECEIPT}" >"${TEST_ROOT}/divergence.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 ]]
grep -q '(errcheck)' "${TEST_ROOT}/divergence.log"
stage_path leaf/value.go
REVIEW_STARTED="${SECONDS}"
MAILCLI_WRITE_ROOT="${REPOSITORY}" "${REPOSITORY}/scripts/utils/manage-write-lease.sh" review "${TOKEN}" >"${TEST_ROOT}/valid-review.log"
REVIEW_SECONDS=$((SECONDS - REVIEW_STARTED))
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --fast "${RECEIPT}" >"${TEST_ROOT}/valid-gate.log"
grep -qx 'lint_reused=true' "${TEST_ROOT}/valid-gate.log"
grep -qx 'gate_tier=fast' "${TEST_ROOT}/valid-gate.log"
grep -qx 'full_gate=deferred' "${TEST_ROOT}/valid-gate.log"
! grep -q 'vulnerability_check=passed' "${TEST_ROOT}/valid-gate.log" || exit 1

# A staged pin change must be enforced from the candidate, not the baseline harness.
printf 'v9.9.9\n' >"${REPOSITORY}/scripts/utils/golangci-lint-version"
stage_path scripts/utils/golangci-lint-version
STATUS=0
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --lint-only "${TEST_ROOT}/pin-receipt" >"${TEST_ROOT}/pin.log" 2>&1 || STATUS=$?
[[ "${STATUS}" == 2 ]]
grep -q 'golangci-lint v9.9.9 is required' "${TEST_ROOT}/pin.log"
git -C "${REPOSITORY}" read-tree --reset -u "${BASELINE_TREE}"
MAILCLI_WRITE_ROOT="${REPOSITORY}" "${REPOSITORY}/scripts/utils/manage-write-lease.sh" abort "${TOKEN}" >/dev/null

# A changed shell script must pass shellcheck; an unquoted expansion fails lint.
# shellcheck disable=SC2016 # The fixture script text is written literally.
printf '#!/usr/bin/env bash\nset -euo pipefail\nrm -f -- $1\n' >"${REPOSITORY}/scripts/utils/remove-file.sh"
chmod 0755 "${REPOSITORY}/scripts/utils/remove-file.sh"
stage_path scripts/utils/remove-file.sh
STATUS=0
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --lint-only >"${TEST_ROOT}/shellcheck.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 ]]
grep -q 'SC2086' "${TEST_ROOT}/shellcheck.log"
# shellcheck disable=SC2016 # The fixture script text is written literally.
printf '#!/usr/bin/env bash\nset -euo pipefail\nrm -f -- "$1"\n' >"${REPOSITORY}/scripts/utils/remove-file.sh"
stage_path scripts/utils/remove-file.sh
"${ROOT}/scripts/utils/run-fast-gate.sh" "${REPOSITORY}" "${BASELINE_HEAD}" \
  "$(git -C "${REPOSITORY}" write-tree)" --lint-only >"${TEST_ROOT}/shellcheck-clean.log" 2>&1
git -C "${REPOSITORY}" read-tree --reset -u "${BASELINE_TREE}"
rm -f -- "${REPOSITORY}/scripts/utils/remove-file.sh"

# A stub scanner stands in for govulncheck: `-version` reports the database
# state from MAILCLI_TEST_VULNERABILITY_DB, and a scan finds nothing.
VULNERABILITY_STUB="${TEST_ROOT}/vulnerability-stub"
mkdir -p "${VULNERABILITY_STUB}"
cat >"${VULNERABILITY_STUB}/govulncheck" <<'STUB'
#!/bin/bash
if [[ "$1" == -version ]]; then
  [[ -n "${MAILCLI_TEST_VULNERABILITY_DB}" ]] || { printf 'Scanner: govulncheck@stub\n'; exit 0; }
  printf 'Scanner: govulncheck@stub\nDB: https://vuln.go.dev\nDB updated: %s\n' "${MAILCLI_TEST_VULNERABILITY_DB}"
  exit 0
fi
printf 'No vulnerabilities found.\n'
STUB
chmod 0755 "${VULNERABILITY_STUB}/govulncheck"
export PATH="${VULNERABILITY_STUB}:${PATH}"
export MAILCLI_TEST_VULNERABILITY_DB='2026-11-24 15:56:00 +0000 UTC'

for STATE in missing offline schema1; do
  if [[ "${STATE}" != missing ]]; then
    printf 'old full verification\n' >"${REPOSITORY}/.git/mailcli-full-proof.log"
    LOG_HASH="$(shasum -a 256 "${REPOSITORY}/.git/mailcli-full-proof.log" | awk '{print $1}')"
    SCAN=passed
    [[ "${STATE}" != offline ]] || SCAN=skipped_offline
    jq -n --arg receipt "${LOG_HASH}" --arg scan "${SCAN}" \
      '{schema:1,identity:"obsolete",full_gate:"passed",vulnerability_check:$scan,receipt_sha256:$receipt}' \
      >"${REPOSITORY}/.git/mailcli-full-proof.json"
  fi
  STATUS=0
  "${ROOT}/scripts/utils/manage-full-proof.sh" check "${REPOSITORY}" >"${TEST_ROOT}/proof.log" 2>&1 || STATUS=$?
  [[ "${STATUS}" != 0 ]]
  grep -q 'Full proof is missing, incomplete or stale' "${TEST_ROOT}/proof.log"
done

# Receipt-policy unit inputs do not execute or certify a real full scan.
UNIT_LOG="${TEST_ROOT}/receipt-unit.log"
UNIT_VULNERABILITY_LOG="${TEST_ROOT}/receipt-unit-vulnerability.log"
UNIT_PROOF="${TEST_ROOT}/receipt-unit.json"
CORE_HASH="$(shasum -a 256 "${ROOT}/scripts/tests/test.sh" | awk '{print $1}')"
UNIT_IDENTITY="${CORE_HASH}"
UNIT_VULNERABILITY_IDENTITY="vulnerability-${CORE_HASH}"
write_unit_proof() {
  local SCHEMA="$1"
  printf 'gate_tier=full\nvulnerability_check=passed\nshell_test_receipt=%s\tcore-checks\n' "${CORE_HASH}" >"${UNIT_LOG}"
  cp "${UNIT_LOG}" "${UNIT_VULNERABILITY_LOG}"
  local LOG_HASH
  LOG_HASH="$(shasum -a 256 "${UNIT_LOG}" | awk '{print $1}')"
  jq -n --argjson schema "${SCHEMA}" --arg build "${UNIT_IDENTITY}" --arg vulnerability "${UNIT_VULNERABILITY_IDENTITY}" \
    --arg receipt "${LOG_HASH}" --arg head "${BASELINE_HEAD}" --arg tree "${BASELINE_TREE}" \
    '{schema:$schema,build_identity:$build,vulnerability_identity:$vulnerability,head:$head,tree:$tree,full_gate:"passed",vulnerability_check:"passed",receipt_sha256:$receipt,vulnerability_receipt_sha256:$receipt}' \
    >"${UNIT_PROOF}"
}
write_unit_proof 1
if validate_full_receipt "${UNIT_PROOF}" "${UNIT_LOG}" "${UNIT_IDENTITY}" "${BASELINE_HEAD}" "${BASELINE_TREE}" ||
  validate_vulnerability_receipt "${UNIT_PROOF}" "${UNIT_VULNERABILITY_LOG}" "${UNIT_VULNERABILITY_IDENTITY}"; then
  printf 'Receipt validator accepted a schema-1 receipt\n' >&2; exit 1
fi
write_unit_proof 2
validate_full_receipt "${UNIT_PROOF}" "${UNIT_LOG}" "${UNIT_IDENTITY}" "${BASELINE_HEAD}" "${BASELINE_TREE}"
validate_vulnerability_receipt "${UNIT_PROOF}" "${UNIT_VULNERABILITY_LOG}" "${UNIT_VULNERABILITY_IDENTITY}"
for MISMATCH in identity head tree; do
  EXPECTED_IDENTITY="${UNIT_IDENTITY}" EXPECTED_HEAD="${BASELINE_HEAD}" EXPECTED_TREE="${BASELINE_TREE}"
  case "${MISMATCH}" in
    identity) EXPECTED_IDENTITY=stale ;;
    head) EXPECTED_HEAD=stale ;;
    tree) EXPECTED_TREE=stale ;;
  esac
  if validate_full_receipt "${UNIT_PROOF}" "${UNIT_LOG}" "${EXPECTED_IDENTITY}" "${EXPECTED_HEAD}" "${EXPECTED_TREE}"; then
    printf 'Receipt validator accepted changed %s\n' "${MISMATCH}" >&2; exit 1
  fi
done
for EXPECTED_IDENTITY in stale ""; do
  if validate_vulnerability_receipt "${UNIT_PROOF}" "${UNIT_VULNERABILITY_LOG}" "${EXPECTED_IDENTITY}"; then
    printf 'Vulnerability validator accepted identity %q\n' "${EXPECTED_IDENTITY}" >&2; exit 1
  fi
done
printf 'tampered log\n' >>"${UNIT_LOG}"
if validate_full_receipt "${UNIT_PROOF}" "${UNIT_LOG}" "${UNIT_IDENTITY}" "${BASELINE_HEAD}" "${BASELINE_TREE}"; then
  printf 'Receipt validator accepted tampered log bytes\n' >&2; exit 1
fi
printf 'tampered log\n' >>"${UNIT_VULNERABILITY_LOG}"
if validate_vulnerability_receipt "${UNIT_PROOF}" "${UNIT_VULNERABILITY_LOG}" "${UNIT_VULNERABILITY_IDENTITY}"; then
  printf 'Vulnerability validator accepted tampered log bytes\n' >&2; exit 1
fi

# Each effective build input changes the build identity; only the scanner and
# its database state change the vulnerability identity.
identity_in_fixture() { (cd "${REPOSITORY}" && export GOWORK=off && "$@"); }
COMPILER_STUB="${TEST_ROOT}/compiler-stub"
mkdir -p "${COMPILER_STUB}"
# shellcheck disable=SC2016 # The stub expands its variable when it runs.
printf '#!/bin/bash\nprintf "stub clang %%s\\n" "${MAILCLI_TEST_CC_VERSION}"\n' >"${COMPILER_STUB}/cc"
chmod 0755 "${COMPILER_STUB}/cc"
BUILD_BASE="$(CC="${COMPILER_STUB}/cc" MAILCLI_TEST_CC_VERSION=1 identity_in_fixture build_identity)"
[[ "$(CC="${COMPILER_STUB}/cc" MAILCLI_TEST_CC_VERSION=1 identity_in_fixture build_identity)" == "${BUILD_BASE}" ]]
for VARIANT in 'MAILCLI_TEST_CC_VERSION=2' 'GOEXPERIMENT=jsonv2' 'GOFLAGS=-tags=sqlite_fts5' 'GOARM64=v8.1' 'GOAMD64=v2'; do
  # A failing identity computation stops the test instead of hashing partial input.
  VARIANT_IDENTITY="$(env CC="${COMPILER_STUB}/cc" MAILCLI_TEST_CC_VERSION=1 "${VARIANT}" bash -c \
    'source "$1/scripts/utils/manage-full-proof.sh"; cd "$2" && export GOWORK=off && build_identity' _ "${ROOT}" "${REPOSITORY}")"
  [[ "${VARIANT_IDENTITY}" != "${BUILD_BASE}" ]] || { printf 'Build identity ignored %s\n' "${VARIANT}" >&2; exit 1; }
done
VULNERABILITY_BASE="$(identity_in_fixture vulnerability_identity)"
[[ "$(CC="${COMPILER_STUB}/cc" MAILCLI_TEST_CC_VERSION=2 identity_in_fixture vulnerability_identity)" == "${VULNERABILITY_BASE}" ]]
[[ "$(MAILCLI_TEST_VULNERABILITY_DB='2026-11-25 00:00:00 +0000 UTC' identity_in_fixture vulnerability_identity)" != "${VULNERABILITY_BASE}" ]]
if MAILCLI_TEST_VULNERABILITY_DB='' identity_in_fixture vulnerability_identity >/dev/null; then
  printf 'Vulnerability identity accepted a scanner without database state\n' >&2; exit 1
fi
# A compiler without a version line or a missing linter fails the build
# identity instead of hashing an empty value.
printf '#!/bin/bash\nexit 0\n' >"${COMPILER_STUB}/silent-cc"
chmod 0755 "${COMPILER_STUB}/silent-cc"
if CC="${COMPILER_STUB}/silent-cc" identity_in_fixture build_identity >/dev/null 2>&1; then
  printf 'Build identity accepted a compiler without a version\n' >&2; exit 1
fi
GO_ONLY="${TEST_ROOT}/go-only"
mkdir -p "${GO_ONLY}" "${TEST_ROOT}/empty-gopath"
ln -s "$(command -v go)" "${GO_ONLY}/go"
if PATH="${GO_ONLY}:/usr/bin:/bin" GOPATH="${TEST_ROOT}/empty-gopath" CC="${COMPILER_STUB}/cc" MAILCLI_TEST_CC_VERSION=1 \
  identity_in_fixture build_identity >/dev/null 2>&1; then
  printf 'Build identity accepted a missing golangci-lint\n' >&2; exit 1
fi
# The vulnerability receipt must be a regular file, not a symbolic link.
printf 'vulnerability_check=passed\n' >"${TEST_ROOT}/vulnerability.log"
jq -n --arg receipt "$(shasum -a 256 "${TEST_ROOT}/vulnerability.log" | awk '{print $1}')" \
  '{schema: 2, vulnerability_identity: "fixture", vulnerability_check: "passed", vulnerability_receipt_sha256: $receipt}' \
  >"${TEST_ROOT}/vulnerability-proof.json"
ln -s "${TEST_ROOT}/vulnerability-proof.json" "${TEST_ROOT}/vulnerability-proof-link.json"
validate_vulnerability_receipt "${TEST_ROOT}/vulnerability-proof.json" "${TEST_ROOT}/vulnerability.log" fixture ||
  { printf 'Vulnerability receipt fixture was rejected\n' >&2; exit 1; }
if validate_vulnerability_receipt "${TEST_ROOT}/vulnerability-proof-link.json" "${TEST_ROOT}/vulnerability.log" fixture; then
  printf 'Vulnerability receipt accepted a symbolic link\n' >&2; exit 1
fi

# A newer vulnerability database invalidates only the vulnerability verdict:
# check names it, and run repeats only the scan while keeping the full log.
printf 'gate_tier=full\nvulnerability_check=passed\nshell_test_receipt=%s\tcore-checks\n' "${CORE_HASH}" >"${REPOSITORY}/.git/mailcli-full-proof.log"
cp "${REPOSITORY}/.git/mailcli-full-proof.log" "${REPOSITORY}/.git/mailcli-full-proof-vulnerability.log"
FIXTURE_LOG_HASH="$(shasum -a 256 "${REPOSITORY}/.git/mailcli-full-proof.log" | awk '{print $1}')"
jq -n --arg build "$(identity_in_fixture build_identity)" --arg vulnerability "${VULNERABILITY_BASE}" \
  --arg head "$(git -C "${REPOSITORY}" rev-parse HEAD)" --arg tree "$(git -C "${REPOSITORY}" write-tree)" --arg receipt "${FIXTURE_LOG_HASH}" \
  '{schema:2,build_identity:$build,vulnerability_identity:$vulnerability,head:$head,tree:$tree,receipt_sha256:$receipt,vulnerability_receipt_sha256:$receipt,full_gate:"passed",vulnerability_check:"passed"}' \
  >"${REPOSITORY}/.git/mailcli-full-proof.json"
"${ROOT}/scripts/utils/manage-full-proof.sh" check "${REPOSITORY}" >"${TEST_ROOT}/proof-valid.log"
grep -qx 'full_proof=valid' "${TEST_ROOT}/proof-valid.log"
export MAILCLI_TEST_VULNERABILITY_DB='2026-11-25 00:00:00 +0000 UTC'
STATUS=0
"${ROOT}/scripts/utils/manage-full-proof.sh" check "${REPOSITORY}" >"${TEST_ROOT}/proof-vulnerability.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 ]]
grep -q 'vulnerability verdict is stale' "${TEST_ROOT}/proof-vulnerability.log"
"${ROOT}/scripts/utils/manage-full-proof.sh" run "${REPOSITORY}" >"${TEST_ROOT}/proof-rescan.log" 2>&1
grep -qx 'full_proof_scope=vulnerability' "${TEST_ROOT}/proof-rescan.log"
[[ "$(shasum -a 256 "${REPOSITORY}/.git/mailcli-full-proof.log" | awk '{print $1}')" == "${FIXTURE_LOG_HASH}" ]]
grep -qx 'No vulnerabilities found.' "${REPOSITORY}/.git/mailcli-full-proof-vulnerability.log"
"${ROOT}/scripts/utils/manage-full-proof.sh" check "${REPOSITORY}" >"${TEST_ROOT}/proof-revalidated.log"
grep -qx 'full_proof=valid' "${TEST_ROOT}/proof-revalidated.log"
printf '\n// dirty source\n' >>"${REPOSITORY}/leaf/value.go"
STATUS=0
"${ROOT}/scripts/utils/manage-full-proof.sh" check "${REPOSITORY}" >"${TEST_ROOT}/dirty.log" 2>&1 || STATUS=$?
[[ "${STATUS}" != 0 ]]
grep -q 'requires a clean HEAD' "${TEST_ROOT}/dirty.log"
printf 'Fast gate passed: real reverse consumer failure, staged lint refusal, reusable exact-tree lint, and stale/dirty/incomplete full-proof refusal\n'
printf 'review_fixture_seconds=%s\n' "${REVIEW_SECONDS}"
