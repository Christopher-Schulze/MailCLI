#!/usr/bin/env bash
set -euo pipefail

# The Linux verifier answers --json with exactly one JSON object on every exit
# path, validates target paths before network access, and prints --help as
# text. PATH shims stand in for the Linux host, OpenSSL 3 and GitHub.
MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)}"
VERIFIER="${MAILCLI_ROOT}/scripts/release/verify-install-linux.sh"
TEST_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-installer-json-test.XXXXXX")"
cleanup() {
  if [[ "${TEST_ROOT}" == *"/mailcli-installer-json-test."* && -d "${TEST_ROOT}" ]]; then
    rm -rf "${TEST_ROOT}"
  fi
}
trap cleanup EXIT

fail() {
  printf 'test-linux-installer-json: %s\n' "$1" >&2
  exit 1
}

# make_shims DIR CURL_DOWNLOAD MKFIFO: CURL_DOWNLOAD is the shell body for a
# release download; MKFIFO is "fail" or "real".
make_shims() {
  local dir="$1"
  mkdir -p "${dir}"
  # shellcheck disable=SC2016 # The shims expand their arguments when they run.
  printf '#!/bin/sh\ncase "$1" in -s) echo Linux ;; -m) echo aarch64 ;; *) exec /usr/bin/uname "$@" ;; esac\n' >"${dir}/uname"
  # shellcheck disable=SC2016 # The shims expand their arguments when they run.
  printf '#!/bin/sh\n[ "$1" = version ] && echo "OpenSSL 3.0.13 30 Jan 2024" && exit 0\nexit 1\n' >"${dir}/openssl"
  cat >"${dir}/curl" <<EOF
#!/bin/sh
printf '%s\n' "\$*" >>"${dir}/curl.log"
case "\$*" in
  *url_effective*) printf 'https://github.com/Christopher-Schulze/MailCLI/releases/tag/v1.2.3'; exit 0 ;;
esac
$2
EOF
  if [[ "$3" == fail ]]; then
    printf '#!/bin/sh\nexit 1\n' >"${dir}/mkfifo"
  fi
  chmod 0755 "${dir}"/*
}

# require_one_object FILE CODE: FILE holds exactly one JSON object, a failure
# with error code CODE.
require_one_object() {
  [[ "$(jq -s 'length' "$1")" == 1 ]] || fail "expected exactly one JSON object in $1: $(cat "$1")"
  jq -e --arg code "$2" '.ok == false and .command == "install" and .error.code == $code' "$1" >/dev/null ||
    fail "unexpected answer in $1: $(cat "$1")"
}

run_verifier() {
  local shims="$1"
  shift
  env -i HOME="${TEST_ROOT}/home" PATH="${shims}:/usr/bin:/bin" sh "${VERIFIER}" "$@"
}
mkdir -m 0700 "${TEST_ROOT}/home"

# An operating error that only set -e catches still answers with one object.
make_shims "${TEST_ROOT}/fifo" 'exit 22' fail
status=0
run_verifier "${TEST_ROOT}/fifo" --latest --json >"${TEST_ROOT}/fifo.out" 2>"${TEST_ROOT}/fifo.err" || status=$?
[[ "${status}" != 0 ]] || fail 'a failed pipe creation succeeded'
require_one_object "${TEST_ROOT}/fifo.out" operation_failed

# A relative prefix fails as an argument error before any network access.
make_shims "${TEST_ROOT}/prefix" 'exit 22' real
status=0
run_verifier "${TEST_ROOT}/prefix" --latest --json --prefix relative/dir >"${TEST_ROOT}/prefix.out" 2>/dev/null || status=$?
[[ "${status}" == 2 ]] || fail "relative prefix exit ${status}"
require_one_object "${TEST_ROOT}/prefix.out" invalid_arguments
[[ ! -e "${TEST_ROOT}/prefix/curl.log" ]] || fail "relative prefix reached the network: $(cat "${TEST_ROOT}/prefix/curl.log")"

# --binary-only is accepted with --latest: the same relative prefix still fails
# as the only argument error, and the --latest usage names the option.
status=0
run_verifier "${TEST_ROOT}/prefix" --latest --json --binary-only --prefix relative/dir >"${TEST_ROOT}/binary-only.out" 2>/dev/null || status=$?
[[ "${status}" == 2 ]] || fail "binary-only relative prefix exit ${status}"
require_one_object "${TEST_ROOT}/binary-only.out" invalid_arguments
jq -e '.error.message | contains("--prefix")' "${TEST_ROOT}/binary-only.out" >/dev/null ||
  fail "binary-only was not accepted: $(cat "${TEST_ROOT}/binary-only.out")"
status=0
run_verifier "${TEST_ROOT}/prefix" --latest --json --binary-only extra >"${TEST_ROOT}/binary-only-usage.out" 2>/dev/null || status=$?
[[ "${status}" == 2 ]] || fail "latest usage exit ${status}"
require_one_object "${TEST_ROOT}/binary-only-usage.out" invalid_arguments
jq -e '.error.message | contains("[--binary-only]")' "${TEST_ROOT}/binary-only-usage.out" >/dev/null ||
  fail "latest usage omits --binary-only: $(cat "${TEST_ROOT}/binary-only-usage.out")"
[[ ! -e "${TEST_ROOT}/prefix/curl.log" ]] || fail "binary-only argument errors reached the network: $(cat "${TEST_ROOT}/prefix/curl.log")"

# SIGTERM during a download answers with one canceled object.
make_shims "${TEST_ROOT}/term" 'sleep 3; exit 28' real
run_verifier "${TEST_ROOT}/term" --latest --json >"${TEST_ROOT}/term.out" 2>/dev/null &
verifier=$!
for _ in $(seq 100); do
  [[ "$(grep -c -v url_effective "${TEST_ROOT}/term/curl.log" 2>/dev/null || true)" -ge 1 ]] && break
  sleep 0.1
done
grep -qv url_effective "${TEST_ROOT}/term/curl.log" || fail 'the download never started'
kill -TERM "${verifier}"
status=0
wait "${verifier}" || status=$?
[[ "${status}" == 143 ]] || fail "terminated verifier exit ${status}"
require_one_object "${TEST_ROOT}/term.out" operation_canceled

# --help prints usage text and exits 0, also with --json.
help="$(run_verifier "${TEST_ROOT}/prefix" --json --help)" || fail '--help failed'
[[ "${help}" == Usage:* ]] || fail "unexpected help output: ${help}"

# The verifier and the package installer each embed the path-safety walk;
# both copies, comment included, must stay byte-identical.
path_walk() {
  awk '/^# walk_private_parent PATH MODE/ { copy = 1 } copy { print } copy && /^}$/ { exit }' "$1"
}
installer_walk="$(path_walk "${MAILCLI_ROOT}/scripts/release/install-linux.sh")"
[[ "${installer_walk}" == *"walk_private_parent() {"*"walk_dir=\"\$walk_next\""* ]] ||
  fail 'the package installer lost its path-safety walk'
[[ "${installer_walk}" == "$(path_walk "${VERIFIER}")" ]] ||
  fail 'the path-safety walk differs between install-linux.sh and verify-install-linux.sh'
