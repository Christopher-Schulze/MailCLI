#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
MAILCLI_BINARY_OUTPUT="${MAILCLI_BUILD_OUTPUT:-${MAILCLI_ROOT}/bin/mailcli}"
MAILCLI_BUILD_OS="${GOOS:-$(go env GOHOSTOS)}"

case "${MAILCLI_BUILD_OS}" in
  linux)
    LINUX_ARCH="$(go env GOARCH)"
    case "${LINUX_ARCH}" in
      amd64|arm64) ;;
      *) printf 'Unsupported Linux MailCLI CPU: %s\n' "${LINUX_ARCH}" >&2; exit 2 ;;
    esac
    if [[ "$(go env GOHOSTOS)" != linux || "${LINUX_ARCH}" != "$(go env GOHOSTARCH)" ]]; then
      printf 'A Linux product build requires a native Linux compiler. Use scripts/release/build-linux-release.sh for the pinned Linux cross-build.\n' >&2
      exit 2
    fi
    if [[ "$(go env CGO_ENABLED)" != 1 ]]; then
      printf 'A Linux product build requires cgo and a C compiler for its linked SQLite and FTS5.\n' >&2
      exit 2
    fi
    if [[ -L "${MAILCLI_BINARY_OUTPUT}" || -e "${MAILCLI_BINARY_OUTPUT}" && ! -f "${MAILCLI_BINARY_OUTPUT}" ]]; then
      printf 'Build output must be a regular file destination: %s\n' "${MAILCLI_BINARY_OUTPUT}" >&2
      exit 2
    fi
    mkdir -p "$(dirname "${MAILCLI_BINARY_OUTPUT}")"
    LINUX_STAGE="$(mktemp -d "$(dirname "${MAILCLI_BINARY_OUTPUT}")/.mailcli-build.XXXXXXXX")"
    trap 'rm -rf -- "${LINUX_STAGE}"' EXIT
    GOFLAGS=' ' CGO_ENABLED=1 GOOS=linux go -C "${MAILCLI_ROOT}" build -mod=readonly -tags sqlite_fts5 \
      -buildvcs=false -trimpath -ldflags='-s -w' -o "${LINUX_STAGE}/mailcli" ./cmd/mailcli
    PROBE_STATUS=0
    PROBE="$(XDG_CONFIG_HOME="${LINUX_STAGE}/config" XDG_DATA_HOME="${LINUX_STAGE}/data" \
      XDG_STATE_HOME="${LINUX_STAGE}/state" XDG_CACHE_HOME="${LINUX_STAGE}/cache" \
      "${LINUX_STAGE}/mailcli" doctor --json)" || PROBE_STATUS=$?
    if [[ "${PROBE_STATUS}" -gt 1 || "${PROBE}" != *'"name":"platform","status":"pass"'* ||
      "${PROBE}" != *'"name":"sqlite_runtime","status":"pass"'* ]]; then
      printf 'The candidate did not pass the native Linux SQLite FTS5 probe.\n' >&2
      exit 1
    fi
    mv -fT -- "${LINUX_STAGE}/mailcli" "${MAILCLI_BINARY_OUTPUT}"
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

if [[ -L "${MAILCLI_BINARY_OUTPUT}" || -e "${MAILCLI_BINARY_OUTPUT}" && ! -f "${MAILCLI_BINARY_OUTPUT}" ]]; then
  printf 'Build output must be a regular file destination: %s\n' "${MAILCLI_BINARY_OUTPUT}" >&2
  exit 2
fi
mkdir -p "$(dirname "${MAILCLI_BINARY_OUTPUT}")"
# A new private stage always links a fresh binary (go build would keep an
# up-to-date output that was re-signed after the last build) and keeps the
# previous binary usable until the candidate is verified.
MACOS_STAGE="$(mktemp -d "$(dirname "${MAILCLI_BINARY_OUTPUT}")/.mailcli-build.XXXXXXXX")"
trap 'rm -rf -- "${MACOS_STAGE}"' EXIT
# The oldest supported macOS is fixed here; otherwise it follows the build host.
# Setting the cgo flags replaces Go's default -O2 -g, so both are repeated.
MACOS_MINIMUM_VERSION=15.0
MACOS_CGO_FLAGS="-O2 -g -mmacosx-version-min=${MACOS_MINIMUM_VERSION}"
# Retain compiler inlining for hot paths; stripping and native dead-code removal
# keep the executable small.
GOFLAGS=' ' CGO_ENABLED=1 CGO_CFLAGS="${MACOS_CGO_FLAGS}" CGO_LDFLAGS="${MACOS_CGO_FLAGS}" \
  GOOS=darwin GOARCH=arm64 go -C "${MAILCLI_ROOT}" build \
  -buildvcs=false \
  -ldflags='-s -w -extldflags=-dead_strip' \
  -mod=readonly \
  -trimpath \
  -o "${MACOS_STAGE}/mailcli" \
  ./cmd/mailcli

# Keep the Go-derived UUID: macOS 26 requires LC_UUID to launch the binary.
strip "${MACOS_STAGE}/mailcli"
if [[ "$(file -b "${MACOS_STAGE}/mailcli")" != *'Mach-O 64-bit executable arm64'* ]] ||
  ! MAILCLI_OUTPUT=human "${MACOS_STAGE}/mailcli" version >/dev/null; then
  printf 'The candidate is not a launchable macOS arm64 MailCLI executable.\n' >&2
  exit 1
fi
if [[ "$(otool -l "${MACOS_STAGE}/mailcli" | awk '$1 == "minos" { print $2 }')" != "${MACOS_MINIMUM_VERSION}" ]]; then
  printf 'The candidate does not support macOS %s as its oldest version.\n' "${MACOS_MINIMUM_VERSION}" >&2
  exit 1
fi
mv -f -- "${MACOS_STAGE}/mailcli" "${MAILCLI_BINARY_OUTPUT}"
file "${MAILCLI_BINARY_OUTPUT}"
