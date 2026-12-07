#!/usr/bin/env bash
set -euo pipefail

if [[ "${1:-}" == --worker ]]; then
  [[ "$#" == 4 && "$(uname -s)" == Linux ]]
  WORKSPACE="$2"
  INDEX_TREE="$3"
  GO_BIN="$4"
  if [[ -n "${GO_BIN}" ]]; then
    [[ "${GO_BIN}" == /* && -x "${GO_BIN}/go" ]]
    export PATH="${GO_BIN}:${PATH}"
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
    "bash -c $(quote_ssh_argument "${RECEIVE}") -- $(quote_ssh_argument "${INDEX_TREE}") $(quote_ssh_argument "${GO_BIN}")"
else
  pack_transfer | bash -c "${RECEIVE}" -- "${INDEX_TREE}" "${GO_BIN}"
fi
