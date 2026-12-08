#!/usr/bin/env bash
set -euo pipefail

# A patch on the release path also runs the signed distribution tests.
touches_release_path() {
  local CHANGED
  while IFS= read -r -d '' CHANGED; do
    case "${CHANGED}" in
      scripts/release/* | scripts/build/* | scripts/tests/run-linux-distribution-tests.sh | \
        scripts/utils/run-linux-test-fixture.sh | scripts/utils/run-native-gate.sh | \
        cmd/mailcli-release-sign/* | internal/releaseauth/* | skills/mailcli-linux/*)
        return 0
        ;;
    esac
  done <"$1"
  return 1
}

if [[ "${1:-}" == --worker ]]; then
  [[ "$#" == 5 && "$(uname -s)" == Linux ]]
  WORKSPACE="$2"
  INDEX_TREE="$3"
  GO_BIN="$4"
  ZIG="$5"
  if [[ -n "${GO_BIN}" ]]; then
    [[ "${GO_BIN}" == /* && -x "${GO_BIN}/go" ]]
    export PATH="${GO_BIN}:${PATH}"
  fi
  if [[ -n "${ZIG}" ]]; then
    [[ "${ZIG}" == /* && -f "${ZIG}" && -x "${ZIG}" ]]
  fi
  GOARCH="$(go env GOHOSTARCH)"
  export GOOS=linux GOARCH GOWORK=off
  unset MAILCLI_LIVE_TESTS MAILCLI_KEYCHAIN_LIVE
  cd "${WORKSPACE}"
  PRODUCT="${WORKSPACE}/product"
  mkdir "${PRODUCT}"
  cd "${PRODUCT}"
  tar -xf "${WORKSPACE}/baseline.tar"
  (
    unset GOTOOLCHAIN
    source scripts/utils/check-go-toolchain.sh
    check_go_toolchain "${PRODUCT}" >&2
    CGO_ENABLED=1 go list -mod=readonly -tags sqlite_fts5 -deps -test -json ./...
  ) >"${WORKSPACE}/baseline-packages"
  cd "${WORKSPACE}"
  mv "${PRODUCT}" "${WORKSPACE}/baseline"
  mkdir "${PRODUCT}"
  cd "${PRODUCT}"
  tar -xf "${WORKSPACE}/staged.tar"
  source scripts/utils/check-go-toolchain.sh
  check_go_toolchain "${PRODUCT}"
  PLATFORM="$(go env GOHOSTOS)/$(go env GOHOSTARCH)"
  case "$(uname -m):${PLATFORM}" in
    x86_64:linux/amd64 | aarch64:linux/arm64) ;;
    *) printf 'Unsupported native gate platform: %s\n' "${PLATFORM}" >&2; exit 2 ;;
  esac
  bash scripts/tests/run-linux-platform-tests.sh --lint
  printf 'native_lint=passed\n'
  CGO_ENABLED=1 go list -mod=readonly -tags sqlite_fts5 -deps -test -json ./... >"${WORKSPACE}/staged-packages"
  go run -mod=readonly ./scripts/utils/select-gate-packages "${PRODUCT}" \
    "${WORKSPACE}/baseline-packages" "${WORKSPACE}/staged-packages" "${WORKSPACE}/changed-paths" >"${WORKSPACE}/plan"
  jq -r '.Packages | if type == "array" then .[] else error("missing native package selection") end' \
    "${WORKSPACE}/plan" >"${WORKSPACE}/packages"
  PACKAGES=()
  while IFS= read -r PACKAGE; do PACKAGES+=("${PACKAGE}"); done <"${WORKSPACE}/packages"
  PLATFORM_STATUS=0
  bash scripts/tests/run-linux-platform-tests.sh >"${WORKSPACE}/platform.log" 2>&1 || PLATFORM_STATUS=$?
  if [[ "${PLATFORM_STATUS}" != 0 ]]; then
    tail -n 100 "${WORKSPACE}/platform.log" >&2
    exit "${PLATFORM_STATUS}"
  fi
  printf 'native_platform_checks=passed\nnative_contract_checks=passed\n'
  # The distribution tests build the release with the pinned Zig from a clean
  # checkout of the staged tree.
  if ! touches_release_path "${WORKSPACE}/changed-paths"; then
    printf 'native_distribution_checks=skipped reason=release-path-untouched\n'
  else
    ZIG_VERSION="$(sed -n 's/^ZIG_VERSION=//p' scripts/release/build-linux-release.sh)"
    if [[ -z "${ZIG}" || "$("${ZIG}" version 2>/dev/null)" != "${ZIG_VERSION}" ]]; then
      printf 'The staged patch touches the release path. Set MAILCLI_NATIVE_GATE_ZIG to the absolute path of Zig %s on the gate host.\n' \
        "${ZIG_VERSION}" >&2
      exit 1
    fi
    DISTRIBUTION="${WORKSPACE}/distribution"
    mkdir "${DISTRIBUTION}"
    tar -xf "${WORKSPACE}/staged.tar" -C "${DISTRIBUTION}"
    (
      cd "${DISTRIBUTION}"
      export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
      export GIT_AUTHOR_DATE=2000-01-01T00:00:00Z GIT_COMMITTER_DATE=2000-01-01T00:00:00Z
      export GIT_AUTHOR_NAME=mailcli-native-gate GIT_AUTHOR_EMAIL=native-gate@invalid
      export GIT_COMMITTER_NAME=mailcli-native-gate GIT_COMMITTER_EMAIL=native-gate@invalid
      git init --quiet
      # Index every extracted file, ignore rules included, through plumbing.
      git ls-files -z --others | git update-index -z --add --stdin
      DISTRIBUTION_TREE="$(git write-tree)"
      if [[ "${DISTRIBUTION_TREE}" != "${INDEX_TREE}" ]]; then
        printf 'Distribution checkout tree %s differs from the staged tree %s\n' "${DISTRIBUTION_TREE}" "${INDEX_TREE}" >&2
        exit 1
      fi
      # A detached checkout of the identical tree changes no file and no branch.
      git checkout --quiet --detach "$(git commit-tree "${DISTRIBUTION_TREE}" -m "Staged tree ${INDEX_TREE}")"
      [[ -z "$(git status --porcelain)" ]]
    )
    MIRROR_SYSCALLS=0
    if command -v strace >/dev/null 2>&1; then
      MIRROR_SYSCALLS=1
    else
      printf 'native_distribution_mirror_syscalls=skipped reason=strace-missing\n'
    fi
    DISTRIBUTION_STATUS=0
    (
      # The distribution tests create their fixture directories with the
      # hosted runner's umask; a group-writable umask makes the installer
      # rightly reject them as unsafe destinations.
      umask 022
      unset MAILCLI_TEST_LINUX_BUILD_EVIDENCE
      export MAILCLI_ZIG="${ZIG}" ZIG_GLOBAL_CACHE_DIR="${WORKSPACE}/zig-cache"
      export MAILCLI_TEST_ALPINE_ROOTFS=1 MAILCLI_TEST_MIRROR_SYSCALLS="${MIRROR_SYSCALLS}"
      cd "${DISTRIBUTION}"
      bash scripts/tests/run-linux-distribution-tests.sh
    ) >"${WORKSPACE}/distribution.log" 2>&1 || DISTRIBUTION_STATUS=$?
    if [[ "${DISTRIBUTION_STATUS}" != 0 ]]; then
      tail -n 100 "${WORKSPACE}/distribution.log" >&2
      exit "${DISTRIBUTION_STATUS}"
    fi
    printf 'native_distribution_checks=passed\n'
  fi
  if [[ "${#PACKAGES[@]}" -gt 0 ]]; then
    printf 'native_gate_package=%s\n' "${PACKAGES[@]}"
    bash scripts/tests/run-linux-platform-tests.sh --packages "${PACKAGES[@]}"
  fi
  printf 'native_gate_tree=%s\nnative_gate_platform=%s\nnative_gate_go=%s\nnative_gate=passed\n' \
    "${INDEX_TREE}" "${PLATFORM}" "$(go env GOVERSION)"
  exit
fi

if [[ "$#" != 3 ]]; then
  printf 'Usage: %s ROOT BASELINE INDEX_TREE\n' "${BASH_SOURCE[0]}" >&2
  exit 2
fi
ROOT="$1"
BASELINE="$(git -C "${ROOT}" rev-parse --verify "$2^{commit}")"
INDEX_TREE="$(git -C "${ROOT}" rev-parse --verify "$3^{tree}")"
HOST="${MAILCLI_NATIVE_GATE_HOST:-}"
GO_BIN="${MAILCLI_NATIVE_GATE_GO_BIN:-}"
ZIG="${MAILCLI_NATIVE_GATE_ZIG:-}"
if [[ -z "${HOST}" && "$(uname -s)" != Linux ]]; then
  printf 'The staged patch requires native Linux verification. Set MAILCLI_NATIVE_GATE_HOST to an authorized Linux SSH host.\n' >&2
  exit 2
fi
if [[ "${HOST}" == -* || "${HOST}" == *[[:space:]]* ]]; then
  printf 'Invalid native gate SSH host\n' >&2
  exit 2
fi
TRANSFER="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-native-transfer.XXXXXXXX")"
trap 'rm -rf -- "${TRANSFER}"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
git -C "${ROOT}" archive "${BASELINE}" >"${TRANSFER}/baseline.tar"
git -C "${ROOT}" archive "${INDEX_TREE}" >"${TRANSFER}/staged.tar"
git -C "${ROOT}" diff --name-only --no-renames -z "${BASELINE}" "${INDEX_TREE}" -- >"${TRANSFER}/changed-paths"
cp "${BASH_SOURCE[0]}" "${TRANSFER}/worker.sh"
cp "${ROOT}/scripts/utils/run-linux-test-fixture.sh" "${TRANSFER}/supervisor.sh"
(
  cd "${TRANSFER}"
  shasum -a 256 baseline.tar staged.tar changed-paths worker.sh supervisor.sh >archive.sha256
)
# The distribution tests add about six minutes to a release-path gate.
FIXTURE_TIMEOUT=15m
if touches_release_path "${TRANSFER}/changed-paths"; then
  FIXTURE_TIMEOUT=30m
fi

# shellcheck disable=SC2016 # The remote shell expands this script.
RECEIVE='
set -euo pipefail
[[ "$(uname -s)" == Linux ]]
WORKSPACE="$(mktemp -d /tmp/mailcli-native-gate.XXXXXXXX)"
trap "rm -rf -- \"\${WORKSPACE}\"" EXIT
trap "exit 130" INT
trap "exit 143" TERM
trap "exit 129" HUP
tar -xf - -C "${WORKSPACE}"
(
  cd "${WORKSPACE}"
  sha256sum --check --quiet archive.sha256
)
FIXTURE_TIMEOUT="$1"
shift
MAILCLI_TEST_FIXTURE_TIMEOUT="${FIXTURE_TIMEOUT}" \
  bash "${WORKSPACE}/supervisor.sh" native-gate bash "${WORKSPACE}/worker.sh" --worker "${WORKSPACE}" "$@"
'
pack_transfer() {
  tar --no-xattrs -C "${TRANSFER}" -cf - baseline.tar staged.tar changed-paths worker.sh supervisor.sh archive.sha256
}
if [[ -n "${HOST}" ]]; then
  quote_ssh_argument() {
    printf "'%s'" "${1//\'/\'\\\'\'}"
  }
  pack_transfer | ssh -o BatchMode=yes -o ConnectTimeout=8 "${HOST}" \
    "bash -c $(quote_ssh_argument "${RECEIVE}") -- ${FIXTURE_TIMEOUT} $(quote_ssh_argument "${INDEX_TREE}") $(quote_ssh_argument "${GO_BIN}") $(quote_ssh_argument "${ZIG}")"
else
  pack_transfer | bash -c "${RECEIVE}" -- "${FIXTURE_TIMEOUT}" "${INDEX_TREE}" "${GO_BIN}" "${ZIG}"
fi
