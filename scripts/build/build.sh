#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
MAILCLI_BINARY_OUTPUT="${MAILCLI_BUILD_OUTPUT:-${MAILCLI_ROOT}/bin/mailcli}"
MAILCLI_BUILD_OS="${GOOS:-$(go env GOHOSTOS)}"

case "${MAILCLI_BUILD_OS}" in
  linux)
    LINUX_CGO=0
    LINUX_TAGS=()
    if [[ "$(go env GOHOSTOS)" == linux && "$(go env GOARCH)" == "$(go env GOHOSTARCH)" ]]; then
      LINUX_CGO=1
      LINUX_TAGS=(-tags sqlite_fts5)
    fi
    CGO_ENABLED="${LINUX_CGO}" GOOS=linux go -C "${MAILCLI_ROOT}" build -mod=readonly "${LINUX_TAGS[@]}" \
      -buildvcs=false -trimpath -ldflags='-s -w' -o "${MAILCLI_BINARY_OUTPUT}" ./cmd/mailcli
    file "${MAILCLI_BINARY_OUTPUT}"
    exit 0
    ;;
  darwin)
    ;;
  *)
    printf 'Unsupported build target: %s\n' "${MAILCLI_BUILD_OS}" >&2
    exit 2
    ;;
esac

mkdir -p "$(dirname "${MAILCLI_BINARY_OUTPUT}")"
# go build leaves an up-to-date output untouched, which would keep a binary
# that was re-signed after the last build; always link a fresh one.
rm -f "${MAILCLI_BINARY_OUTPUT}"
# Retain compiler inlining for hot paths; stripping and native dead-code removal
# keep the executable small.
CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go -C "${MAILCLI_ROOT}" build \
  -buildvcs=false \
  -ldflags='-s -w -extldflags=-dead_strip' \
  -mod=readonly \
  -trimpath \
  -o "${MAILCLI_BINARY_OUTPUT}" \
  ./cmd/mailcli

# Keep the Go-derived UUID: macOS 26 requires LC_UUID to launch the binary.
strip "${MAILCLI_BINARY_OUTPUT}"
file "${MAILCLI_BINARY_OUTPUT}"
