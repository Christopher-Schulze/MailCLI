#!/usr/bin/env bash
set -euo pipefail

# The macOS build keeps the previous binary until a verified candidate
# replaces it in one rename, and leaves no stage behind. Both build branches
# ignore an ambient GOFLAGS, and the macOS build an ambient deployment target.
MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)}"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-build-output-test.XXXXXX")"
cleanup() {
  if [[ "${TEST_ROOT}" == *"/mailcli-build-output-test."* && -d "${TEST_ROOT}" ]]; then
    rm -rf "${TEST_ROOT}"
  fi
}
trap cleanup EXIT

fail() {
  printf 'test-build-output: %s\n' "$1" >&2
  exit 1
}

case "$(uname -s)" in
  Darwin | Linux) ;;
  *) printf 'test-build-output: macOS and Linux builds only, skipped on %s\n' "$(uname -s)"; exit 0 ;;
esac
SOURCE_ROOT="${TEST_ROOT}/source"
OUTPUT="${TEST_ROOT}/output/mailcli"
mkdir -p "${SOURCE_ROOT}/scripts/build" "${SOURCE_ROOT}/scripts/utils" "${TEST_ROOT}/output"
cp "${MAILCLI_ROOT}/go.mod" "${MAILCLI_ROOT}/go.sum" "${SOURCE_ROOT}/"
cp -R "${MAILCLI_ROOT}/cmd" "${MAILCLI_ROOT}/internal" "${SOURCE_ROOT}/"
cp "${MAILCLI_ROOT}/scripts/build/build.sh" "${SOURCE_ROOT}/scripts/build/"
cp "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh" "${SOURCE_ROOT}/scripts/utils/"
build() { MAILCLI_BUILD_OUTPUT="${OUTPUT}" "${SOURCE_ROOT}/scripts/build/build.sh"; }
require_no_stage() {
  [[ -z "$(find "${TEST_ROOT}/output" -name '.mailcli-build.*' -print -quit)" ]] || fail "a build stage remained after $1"
}
# An ambient GOFLAGS that the build does not neutralize is recorded in the
# binary's build settings.
build_ignoring_ambient_goflags() {
  GOFLAGS='-gcflags=all=-l' build >"${TEST_ROOT}/ambient.log" 2>&1 || { cat "${TEST_ROOT}/ambient.log" >&2; fail 'the build failed under an ambient GOFLAGS'; }
  ! grep -q -- '-gcflags' <<<"$(go version -m "${OUTPUT}")" || fail 'the build applied the ambient GOFLAGS'
}

if [[ "$(uname -s)" == Linux ]]; then
  build_ignoring_ambient_goflags
  [[ "$(MAILCLI_OUTPUT=human "${OUTPUT}" version)" == "mailcli "* ]] || fail 'the built Linux binary does not launch'
  require_no_stage 'a Linux build'
  exit 0
fi

printf 'previous binary\n' >"${OUTPUT}"
PREVIOUS_DIGEST="$(shasum -a 256 "${OUTPUT}" | awk '{print $1}')"
printf 'package main\n\nfunc broken( {\n' >"${SOURCE_ROOT}/cmd/mailcli/broken_build_test_fixture.go"
if build >"${TEST_ROOT}/failed.log" 2>&1; then
  fail 'a build with a compile error succeeded'
fi
[[ -f "${OUTPUT}" && "$(shasum -a 256 "${OUTPUT}" | awk '{print $1}')" == "${PREVIOUS_DIGEST}" ]] ||
  fail 'a failed build changed or removed the previous binary'
require_no_stage 'a failed build'

rm "${SOURCE_ROOT}/cmd/mailcli/broken_build_test_fixture.go"
MACOSX_DEPLOYMENT_TARGET=14.0 build_ignoring_ambient_goflags
[[ "$(otool -l "${OUTPUT}" | awk '$1 == "minos" { print $2 }')" == 15.0 ]] || fail 'the built binary must support macOS 15.0 as its oldest version'
[[ "$(shasum -a 256 "${OUTPUT}" | awk '{print $1}')" != "${PREVIOUS_DIGEST}" ]] || fail 'a successful build kept the previous binary'
otool -l "${OUTPUT}" | awk '$1 == "cmd" && $2 == "LC_UUID" { count++ } END { exit(count != 1) }' ||
  fail 'the built binary must retain exactly one Mach-O LC_UUID'
[[ "$(MAILCLI_OUTPUT=human "${OUTPUT}" version)" == "mailcli "* ]] || fail 'the built binary does not launch'
require_no_stage 'a successful build'
