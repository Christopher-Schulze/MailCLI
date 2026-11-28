#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [[ "$(uname -s)" != Linux ]]; then
  printf 'The Linux platform checks require a Linux host\n' >&2
  exit 2
fi

cd "${MAILCLI_ROOT}"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
unset DISPLAY WAYLAND_DISPLAY DBUS_SESSION_BUS_ADDRESS
GOARCH="$(go env GOHOSTARCH)"
export CGO_ENABLED=0 GOOS=linux GOARCH

go build -mod=readonly ./...
go test -mod=readonly -count=1 ./internal/compose ./internal/accounts ./internal/privatefile ./internal/statepaths
go test -mod=readonly -count=1 ./internal/cli -run '^Test(Linux|DraftEditor(TerminalIOAndRestoration|CancellationCleansOwnedDescendants))'

TEST_ROOT="$(mktemp -d)"
trap 'rm -rf -- "${TEST_ROOT}"' EXIT
MAILCLI_BUILD_OUTPUT="${TEST_ROOT}/mailcli" scripts/build/build.sh
"$TEST_ROOT/mailcli" help | grep -F 'capabilities:'
MANIFEST="$("$TEST_ROOT/mailcli" capabilities --json)"
DIGEST="$(jq -er '.data.capabilities.contract_sha256' <<<"${MANIFEST}")"
jq -e --arg arch "${GOARCH}" '.ok and .data.capabilities.limits.platform == "linux" and
  .data.capabilities.limits.architecture == $arch' >/dev/null <<<"${MANIFEST}"
"$TEST_ROOT/mailcli" version --json |
  jq -e --arg digest "${DIGEST}" '.ok and .data.contract_sha256 == $digest' >/dev/null

STATUS=0
REJECTED="$("$TEST_ROOT/mailcli" drafts handoff --json)" || STATUS=$?
[[ "${STATUS}" == 1 ]]
jq -e '.ok == false and .command == "drafts.handoff" and .error.code == "unsupported_platform"' \
  >/dev/null <<<"${REJECTED}"
printf 'Linux platform checks passed on %s\n' "${GOARCH}"
