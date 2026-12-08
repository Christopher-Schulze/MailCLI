#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != Linux || "$#" -lt 2 ]]; then
  printf 'Usage on Linux: run-linux-test-fixture.sh NAME COMMAND [ARG ...]\n' >&2
  exit 2
fi
FIXTURE_NAME="$1"
shift
if [[ ! "${FIXTURE_NAME}" =~ ^[a-z][a-z0-9-]*$ ]]; then
  printf 'Invalid Linux test fixture name\n' >&2
  exit 2
fi
# A caller may extend the limit for one fixture; nested fixtures keep 15m.
FIXTURE_TIMEOUT="${MAILCLI_TEST_FIXTURE_TIMEOUT:-15m}"
unset MAILCLI_TEST_FIXTURE_TIMEOUT
if [[ ! "${FIXTURE_TIMEOUT}" =~ ^[1-9][0-9]?m$ ]]; then
  printf 'Invalid Linux test fixture timeout\n' >&2
  exit 2
fi

FIXTURE_ROOT=''
FIXTURE_PID=''
finish_fixture() {
  local STATUS=$?
  trap - EXIT
  trap '' HUP INT TERM
  if [[ -n "${FIXTURE_PID}" ]] && kill -0 -- "-${FIXTURE_PID}" 2>/dev/null; then
    kill -TERM -- "-${FIXTURE_PID}" 2>/dev/null || true
    local DEADLINE=$((SECONDS + 5))
    while kill -0 -- "-${FIXTURE_PID}" 2>/dev/null && ((SECONDS < DEADLINE)); do
      sleep 0.1
    done
    kill -KILL -- "-${FIXTURE_PID}" 2>/dev/null || true
    wait "${FIXTURE_PID}" 2>/dev/null || true
  fi
  if [[ "${STATUS}" == 124 || "${STATUS}" == 137 || "${STATUS}" == 143 ]]; then
    for log in "${FIXTURE_ROOT}"/platform.*/coverage.log; do
      if [[ -f "$log" ]]; then tail -n 40 -- "$log" >&2; fi
    done
  fi
  if [[ -n "${FIXTURE_ROOT}" ]] && ! rm -rf --one-file-system -- "${FIXTURE_ROOT}"; then
    printf 'Could not remove Linux fixture root %s\n' "${FIXTURE_ROOT}" >&2
    [[ "${STATUS}" != 0 ]] || STATUS=1
  fi
  printf 'linux_fixture=%s status=%s\n' "${FIXTURE_NAME}" "${STATUS}"
  exit "${STATUS}"
}
trap finish_fixture EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

# Unix socket fixtures need room for the test-specific path beneath TMPDIR.
FIXTURE_ROOT="$(mktemp -d /tmp/mailcli-test.XXXXXXXX)"
printf 'linux_fixture_root=%s\n' "${FIXTURE_ROOT}"
# Own a process group from launch so cancellation can reach the Go test
# driver, its test executables and their same-group fixture processes.
set -m
TMPDIR="${FIXTURE_ROOT}" MAILCLI_TEST_FIXTURE_ROOT="${FIXTURE_ROOT}" timeout --kill-after=5s "${FIXTURE_TIMEOUT}" "$@" </dev/null &
FIXTURE_PID=$!
set +m
printf 'linux_fixture_group=%s\n' "${FIXTURE_PID}"
wait "${FIXTURE_PID}" 2>/dev/null
