#!/usr/bin/env bash
set -euo pipefail

SCRIPT_BASE="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
MAILCLI_ROOT="${MAILCLI_ROOT:-${SCRIPT_BASE}}"
REPORT="${MAILCLI_ROOT}/scripts/tests/report-merged-coverage.sh"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-merged-coverage-test.XXXXXX")"

cleanup_test_root() {
  if [[ "${TEST_ROOT}" == *"/mailcli-merged-coverage-test."* && -d "${TEST_ROOT}" ]]; then
    rm -rf "${TEST_ROOT}"
  fi
}
trap cleanup_test_root EXIT

fail() {
  printf 'Merged coverage test failed: %s\n' "$1" >&2
  exit 1
}

[[ -x "${REPORT}" ]] || fail "report script is missing or not executable"

# Argument handling: every malformed call prints the usage and exits 2.
for arguments in '' '--output relative --merge a b' "--output ${TEST_ROOT}/out --merge one" \
  "--output ${TEST_ROOT}/out" "--output ${TEST_ROOT}/out --linux-host host --merge a b" '--unknown' \
  "--output ${TEST_ROOT}/out --linux-host -bad"; do
  STATUS=0
  # shellcheck disable=SC2086 # Each case is a word list.
  "${REPORT}" ${arguments} >/dev/null 2>"${TEST_ROOT}/usage.err" || STATUS=$?
  [[ "${STATUS}" == 2 ]] || fail "arguments '${arguments}' exited ${STATUS}, want 2"
done

# A fixture module: Covered runs in its test, Uncovered and Extra do not.
MODULE="${TEST_ROOT}/module"
mkdir -p "${MODULE}"
printf 'module coverfixture\n\ngo 1.21\n' >"${MODULE}/go.mod"
printf 'package coverfixture\n\nfunc Covered() int {\n\treturn 1\n}\n\nfunc Uncovered() int {\n\treturn 2\n}\n' >"${MODULE}/a.go"
printf 'package coverfixture\n\nfunc Extra() int {\n\treturn 3\n}\n' >"${MODULE}/extra.go"
printf 'package coverfixture\n\nimport "testing"\n\nfunc TestCovered(t *testing.T) {\n\tif Covered() != 1 {\n\t\tt.Fatal("covered")\n\t}\n}\n' >"${MODULE}/a_test.go"
(cd "${MODULE}" && GOWORK=off GOFLAGS='' go test -count=1 -covermode=set -coverprofile="${TEST_ROOT}/full.out" . >/dev/null)
[[ "$(grep -c ' 0$' "${TEST_ROOT}/full.out")" == 2 && "$(grep -c ' 1$' "${TEST_ROOT}/full.out")" == 1 ]] ||
  fail "fixture profile does not hold one covered and two uncovered blocks"

# One platform profile lacks extra.go; the other covers every block.
grep -v '/extra.go:' "${TEST_ROOT}/full.out" >"${TEST_ROOT}/first.out"
awk 'NR > 1 { $3 = 1 } { print }' "${TEST_ROOT}/full.out" >"${TEST_ROOT}/second.out"

run_merge() {
  MAILCLI_ROOT="${MODULE}" "${REPORT}" --output "$1" --merge "${@:2}"
}

SUMMARY="$(run_merge "${TEST_ROOT}/same" "${TEST_ROOT}/first.out" "${TEST_ROOT}/first.out")"
[[ "${SUMMARY}" == 'coverage_total=50.0% zero_functions=1' ]] || fail "same-profile summary: ${SUMMARY}"
grep -q 'a.go:7:[[:space:]]*Uncovered' "${TEST_ROOT}/same/zero-functions.txt" || fail "Uncovered is not listed at 0 percent"

SUMMARY="$(run_merge "${TEST_ROOT}/union" "${TEST_ROOT}/first.out" "${TEST_ROOT}/second.out")"
[[ "${SUMMARY}" == 'coverage_total=100.0% zero_functions=0' ]] || fail "union summary: ${SUMMARY}"
grep -q '/extra.go:' "${TEST_ROOT}/union/coverage-merged.out" || fail "file of one profile is missing from the merge"

# A count-mode profile and a conflicting statement count are refused.
sed '1s/.*/mode: count/' "${TEST_ROOT}/first.out" >"${TEST_ROOT}/count.out"
if run_merge "${TEST_ROOT}/count" "${TEST_ROOT}/first.out" "${TEST_ROOT}/count.out" >/dev/null 2>&1; then
  fail "count-mode profile was merged"
fi
awk 'NR > 1 { $2 = $2 + 1 } { print }' "${TEST_ROOT}/first.out" >"${TEST_ROOT}/conflict.out"
if run_merge "${TEST_ROOT}/conflict" "${TEST_ROOT}/first.out" "${TEST_ROOT}/conflict.out" >/dev/null 2>&1; then
  fail "conflicting statement counts were merged"
fi

printf 'Merged coverage report tests passed\n'
