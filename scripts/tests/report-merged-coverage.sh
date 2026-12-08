#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="${MAILCLI_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"

usage() {
  cat <<'EOF'
Usage: report-merged-coverage.sh --output DIRECTORY --linux-host HOST [--linux-go-bin DIRECTORY]
       report-merged-coverage.sh --output DIRECTORY --merge PROFILE PROFILE...

Report statement coverage of macOS and Linux together. The first form runs every
package's tests with -coverpkg=./... on this Mac and, through SSH, on a native
Linux host (a git archive of HEAD in a new temporary directory there, removed
afterwards), then merges both profiles. The second form merges existing
profiles. A block counts as covered when any profile covers it.

Writes coverage-merged.out, coverage-func.txt and zero-functions.txt to the
output directory (and the per-platform profiles and skipped tests in the first
form), then prints the merged total and the count of functions at 0 percent.
EOF
}

OUTPUT=''
LINUX_HOST=''
LINUX_GO_BIN=''
PROFILES=()
MERGE_ONLY=0
while (($# > 0)); do
  case "$1" in
    --output)
      [[ "$#" -ge 2 && "$2" == /* ]] || { printf 'Option --output requires an absolute directory\n' >&2; exit 2; }
      OUTPUT="$2"
      shift 2
      ;;
    --linux-host)
      [[ "$#" -ge 2 && -n "$2" && "$2" != -* && "$2" != *[[:space:]]* ]] ||
        { printf 'Option --linux-host requires an SSH host\n' >&2; exit 2; }
      LINUX_HOST="$2"
      shift 2
      ;;
    --linux-go-bin)
      [[ "$#" -ge 2 && "$2" == /* ]] || { printf 'Option --linux-go-bin requires an absolute directory\n' >&2; exit 2; }
      LINUX_GO_BIN="$2"
      shift 2
      ;;
    --merge)
      shift
      MERGE_ONLY=1
      PROFILES=("$@")
      break
      ;;
    --help | -h)
      usage
      exit 0
      ;;
    *)
      printf 'Unknown option: %s\n' "$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done
if [[ -z "${OUTPUT}" ]] || { [[ "${MERGE_ONLY}" == 1 ]] && [[ "${#PROFILES[@]}" -lt 2 || -n "${LINUX_HOST}" ]]; } ||
  { [[ "${MERGE_ONLY}" == 0 ]] && [[ -z "${LINUX_HOST}" ]]; }; then
  usage >&2
  exit 2
fi
mkdir -p "${OUTPUT}"

collect_macos() {
  printf 'Collecting the macOS profile\n' >&2
  (
    cd "${MAILCLI_ROOT}"
    MAILCLI_LIVE_TESTS='' MAILCLI_KEYCHAIN_LIVE='' go test -vet=off -count=1 -covermode=set -coverpkg=./... \
      -coverprofile="${OUTPUT}/coverage-macos.out" -v ./... >"${OUTPUT}/macos.log" 2>&1
  ) || { tail -n 40 "${OUTPUT}/macos.log" >&2; return 1; }
  grep -E -- '--- SKIP:' "${OUTPUT}/macos.log" | sed 's/^[[:space:]]*//' >"${OUTPUT}/skipped-macos.txt" || true
}

# The Linux run uses the repository's fixture supervisor with a 60-minute limit
# and private XDG directories; the profile and the skipped tests come back as
# a tar stream on standard output.
# shellcheck disable=SC2016 # The remote shell expands this script.
LINUX_COLLECT='
set -euo pipefail
[[ "$(uname -s)" == Linux ]]
WORKSPACE="$(mktemp -d /tmp/mailcli-coverage.XXXXXXXX)"
trap "rm -rf -- \"\${WORKSPACE}\"" EXIT
mkdir "${WORKSPACE}/source" "${WORKSPACE}/result"
tar -xf - -C "${WORKSPACE}/source"
if [[ -n "$1" ]]; then export PATH="$1:${PATH}"; fi
export GOWORK=off CGO_ENABLED=1
unset GOTOOLCHAIN MAILCLI_LIVE_TESTS MAILCLI_KEYCHAIN_LIVE
cd "${WORKSPACE}/source"
STATUS=0
MAILCLI_TEST_FIXTURE_TIMEOUT=60m bash scripts/utils/run-linux-test-fixture.sh coverage bash -c '"'"'
  export XDG_CONFIG_HOME="${TMPDIR}/config" XDG_DATA_HOME="${TMPDIR}/data" XDG_STATE_HOME="${TMPDIR}/state"
  exec go test -mod=readonly -tags sqlite_fts5 -count=1 -covermode=set -coverpkg=./... -coverprofile="$1" -v ./...
'"'"' bash "${WORKSPACE}/result/coverage-linux.out" >"${WORKSPACE}/result/linux.log" 2>&1 || STATUS=$?
grep -E -- "--- SKIP:" "${WORKSPACE}/result/linux.log" | sed "s/^[[:space:]]*//" >"${WORKSPACE}/result/skipped-linux.txt" || true
printf "%s\n" "${STATUS}" >"${WORKSPACE}/result/status"
tar -C "${WORKSPACE}/result" -cf - .
'

collect_linux() {
  printf 'Collecting the Linux profile on %s\n' "${LINUX_HOST}" >&2
  local quoted_script quoted_bin
  quoted_script="'${LINUX_COLLECT//\'/\'\\\'\'}'"
  quoted_bin="'${LINUX_GO_BIN//\'/\'\\\'\'}'"
  git -C "${MAILCLI_ROOT}" archive HEAD |
    ssh -o BatchMode=yes -o ConnectTimeout=8 "${LINUX_HOST}" "bash -c ${quoted_script} -- ${quoted_bin}" |
    tar -xf - -C "${OUTPUT}"
  [[ "$(<"${OUTPUT}/status")" == 0 ]] || { tail -n 40 "${OUTPUT}/linux.log" >&2; return 1; }
}

# merge_profiles writes the union of set-mode profiles: a block is covered when
# any profile covers it. Platform-specific files appear in one profile only; a
# block that two profiles list must have the same statement count.
merge_profiles() {
  awk -v merged="${OUTPUT}/coverage-merged.out" '
    FNR == 1 { if ($0 != "mode: set") { printf "%s is not a set-mode profile\n", FILENAME > "/dev/stderr"; bad = 1; exit 2 }; next }
    NF != 3 || $1 !~ /:[0-9]+\.[0-9]+,[0-9]+\.[0-9]+$/ || $2 !~ /^[0-9]+$/ || $3 !~ /^[0-9]+$/ {
      printf "%s:%d: invalid profile line\n", FILENAME, FNR > "/dev/stderr"; bad = 1; exit 2
    }
    {
      if (($1 in size) && size[$1] != $2) { printf "%s: statement count differs for %s\n", FILENAME, $1 > "/dev/stderr"; bad = 1; exit 2 }
      size[$1] = $2
      if ($3 > 0) hit[$1] = 1
    }
    END {
      if (bad) exit 2
      print "mode: set" > merged
      for (block in size) print block, size[block], (block in hit ? 1 : 0) > merged
    }' "${PROFILES[@]}"
  (cd "${MAILCLI_ROOT}" && go tool cover -func="${OUTPUT}/coverage-merged.out") >"${OUTPUT}/coverage-func.txt"
  awk '$1 != "total:" && $NF == "0.0%" { print $1, $2 }' "${OUTPUT}/coverage-func.txt" >"${OUTPUT}/zero-functions.txt"
  printf 'coverage_total=%s zero_functions=%d\n' \
    "$(awk '$1 == "total:" { print $NF }' "${OUTPUT}/coverage-func.txt")" "$(wc -l <"${OUTPUT}/zero-functions.txt")"
}

if [[ "${MERGE_ONLY}" == 0 ]]; then
  collect_macos
  collect_linux
  PROFILES=("${OUTPUT}/coverage-macos.out" "${OUTPUT}/coverage-linux.out")
  printf 'skipped_macos=%d skipped_linux=%d\n' "$(wc -l <"${OUTPUT}/skipped-macos.txt")" "$(wc -l <"${OUTPUT}/skipped-linux.txt")"
fi
merge_profiles
