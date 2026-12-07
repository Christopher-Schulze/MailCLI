#!/usr/bin/env bash
set -euo pipefail
umask 022

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
VERSION="${1:-}"
TARGET="${2:-all}"
OUTPUT="${MAILCLI_RELEASE_DIRECTORY:-}"
ZIG="${MAILCLI_ZIG:-zig}"
ZIG_VERSION=0.17.1
export LC_ALL=C TZ=UTC SOURCE_DATE_EPOCH=0

if [[ $# -lt 1 || $# -gt 2 || "${VERSION}" != "$(sed -nE 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*"([0-9]+\.[0-9]+\.[0-9]+)".*/\1/p' "${MAILCLI_ROOT}/internal/cli/run.go")" ]]; then
  printf 'Usage: build-linux-release.sh CURRENT_PRODUCT_VERSION [all|amd64|arm64]\n' >&2
  exit 2
fi
case "${TARGET}" in
  all) ARCHITECTURES=(amd64 arm64) ;;
  amd64|arm64) ARCHITECTURES=("${TARGET}") ;;
  *) printf 'Unknown Linux architecture: %s\n' "${TARGET}" >&2; exit 2 ;;
esac
if [[ "$(uname -s)" != Linux ]] || ! ZIG_BINARY="$(command -v "${ZIG}")" || [[ "$("${ZIG_BINARY}" version)" != "${ZIG_VERSION}" ]]; then
  printf 'Linux release production requires Linux with Zig %s and the pinned Go toolchain\n' "${ZIG_VERSION}" >&2
  exit 2
fi
if [[ "${ZIG_BINARY}" != /* ]]; then
  ZIG_BINARY="$(cd "$(dirname "${ZIG_BINARY}")" && pwd -P)/$(basename "${ZIG_BINARY}")"
fi
if [[ "${OUTPUT}" != /* || "${OUTPUT}" == / || -e "${OUTPUT}" || -L "${OUTPUT}" ]]; then
  printf 'Set MAILCLI_RELEASE_DIRECTORY to a new absolute directory\n' >&2
  exit 2
fi
if [[ -n "${MAILCLI_RELEASE_SIGNING_KEY:-}" ]]; then
  printf 'The Linux producer writes unsigned release inputs. Sign the verified manifest on the owner signer.\n' >&2
  exit 2
fi
SOURCE_STATUS="$(git -C "${MAILCLI_ROOT}" status --porcelain=v1 --untracked-files=all)"
if [[ -n "${SOURCE_STATUS}" ]]; then
  printf 'Use a clean MailCLI checkout to produce release inputs.\n' >&2
  exit 2
fi
SOURCE_COMMIT="$(git -C "${MAILCLI_ROOT}" rev-parse --verify HEAD)"
SOURCE_TREE="$(git -C "${MAILCLI_ROOT}" rev-parse "${SOURCE_COMMIT}^{tree}")"
GO_BINARY="$(go env GOROOT)/bin/go"
GO_EXPERIMENT="$(go env GOEXPERIMENT)"

# Go's action ID depends on the producer. Let the external linker derive its ID from the ELF.
LINK_FLAGS="-s -w -buildid= -linkmode external -extldflags '-static -s -Wl,--build-id=sha1'"
for SETTING in linuxGoogleOAuthClientID linuxMicrosoftOAuthClientID linuxMicrosoftOAuthDirectory; do
  case "${SETTING}" in
    linuxGoogleOAuthClientID) VALUE="${MAILCLI_PUBLIC_GOOGLE_CLIENT_ID:-}" ;;
    linuxMicrosoftOAuthClientID) VALUE="${MAILCLI_PUBLIC_MICROSOFT_CLIENT_ID:-}" ;;
    linuxMicrosoftOAuthDirectory) VALUE="${MAILCLI_PUBLIC_MICROSOFT_DIRECTORY:-}" ;;
  esac
  [[ -n "${VALUE}" ]] || continue
  if [[ ! "${VALUE}" =~ ^[A-Za-z0-9_.-]{1,256}$ ]]; then
    printf 'Invalid public registration value for %s\n' "${SETTING}" >&2
    exit 2
  fi
  LINK_FLAGS+=" -X mailcli/internal/cli.${SETTING}=${VALUE}"
done

PARENT="$(cd "$(dirname "${OUTPUT}")" && pwd -P)"
if [[ "${PARENT}/$(basename "${OUTPUT}")" != "${OUTPUT}" ]]; then
  printf 'Release output requires a canonical path under an existing directory\n' >&2
  exit 2
fi
STAGING="$(mktemp -d "${PARENT}/.mailcli-linux-release.XXXXXXXX")"
trap 'rm -rf -- "${STAGING}"' EXIT
mkdir "${STAGING}/assets"
mkdir "${STAGING}/source"
git -C "${MAILCLI_ROOT}" archive --format=tar "${SOURCE_COMMIT}" | tar -xf - -C "${STAGING}/source"
PRODUCT_ROOT="${STAGING}/source"
CC_WRAPPER="${STAGING}/linux-release-cc"
# shellcheck disable=SC2016 # The wrapper expands its variables when it runs.
printf '%s\n' '#!/bin/sh' \
  'exec "$MAILCLI_PRODUCER_ZIG" cc -target "$MAILCLI_PRODUCER_TARGET" -mcpu=baseline "-ffile-prefix-map=$MAILCLI_PRODUCER_SOURCE=mailcli" "$@"' >"${CC_WRAPPER}"
chmod 0755 "${CC_WRAPPER}"
{
  printf 'source_commit=%s\nsource_tree=%s\ngo_version=%s\nzig_version=%s\n' \
    "${SOURCE_COMMIT}" "${SOURCE_TREE}" "$(go env GOVERSION)" "${ZIG_VERSION}"
  printf 'go_binary_sha256=%s\ngo_experiment=%s\n' "$(sha256sum "${GO_BINARY}" | cut -d ' ' -f 1)" "${GO_EXPERIMENT}"
  printf 'zig_binary_sha256=%s\n' "$(sha256sum "${ZIG_BINARY}" | cut -d ' ' -f 1)"
  printf 'compiler_wrapper_sha256=%s\n' "$(sha256sum "${CC_WRAPPER}" | cut -d ' ' -f 1)"
  printf 'producer_platform=%s\ncgo=1\ntags=sqlite_fts5\narchive=sorted-ustar-gzip-n\nsource_date_epoch=0\n' "$(uname -sm)"
  printf 'go_link_flags=%s\ncgo_cflags=-O2 -g\ncgo_ldflags=-O2 -g\n' "${LINK_FLAGS}"
} >"${STAGING}/assets/BUILD-INPUTS"
ASSETS=()
for ARCH in "${ARCHITECTURES[@]}"; do
  case "${ARCH}" in
    amd64) MACHINE=x86_64; ELF_MACHINE='Advanced Micro Devices X86-64' ;;
    arm64) MACHINE=aarch64; ELF_MACHINE=AArch64 ;;
  esac
  ARCHIVE_ROOT="mailcli_${VERSION}_linux_${ARCH}"
  PACKAGE="${STAGING}/${ARCHIVE_ROOT}"
  mkdir -p "${PACKAGE}/bin" "${PACKAGE}/docs" "${PACKAGE}/skills/mailcli"
  MAILCLI_PRODUCER_ZIG="${ZIG_BINARY}" MAILCLI_PRODUCER_TARGET="${MACHINE}-linux-musl" MAILCLI_PRODUCER_SOURCE="${PRODUCT_ROOT}" \
    GOWORK=off GOFLAGS=' ' GOEXPERIMENT="${GO_EXPERIMENT}" CGO_ENABLED=1 GOOS=linux GOARCH="${ARCH}" GOAMD64=v1 GOARM64=v8.0 CC="\"${CC_WRAPPER}\"" \
    CGO_CPPFLAGS=' ' CGO_CFLAGS='-O2 -g' CGO_LDFLAGS='-O2 -g' CGO_CXXFLAGS='-O2 -g' CGO_FFLAGS='-O2 -g' \
    go -C "${PRODUCT_ROOT}" build -mod=readonly -tags sqlite_fts5 -buildvcs=false -trimpath -ldflags="${LINK_FLAGS}" -o "${PACKAGE}/bin/mailcli" ./cmd/mailcli
  ELF_HEADERS="$(readelf -hW "${PACKAGE}/bin/mailcli")"
  ELF_SEGMENTS="$(readelf -lW "${PACKAGE}/bin/mailcli")"
  if [[ "${ELF_HEADERS}" != *"ELF64"* || "${ELF_HEADERS}" != *"${ELF_MACHINE}"* ]] ||
    grep -Eq '^[[:space:]]+(INTERP|DYNAMIC)[[:space:]]+' <<<"${ELF_SEGMENTS}"; then
    printf 'Invalid static Linux %s ELF\n' "${ARCH}" >&2
    exit 1
  fi
  if [[ "$(uname -m)" == "${MACHINE}" && "$(MAILCLI_OUTPUT=human "${PACKAGE}/bin/mailcli" version)" != "mailcli ${VERSION}" ]]; then
    printf 'Native release binary version differs from %s\n' "${VERSION}" >&2
    exit 1
  fi
  cp "${PRODUCT_ROOT}/README.md" "${PRODUCT_ROOT}/LICENSE" "${PACKAGE}/"
  cp "${PRODUCT_ROOT}/docs/documentation.md" "${PACKAGE}/docs/"
  cp "${PRODUCT_ROOT}/scripts/release/install-linux.sh" "${PACKAGE}/install.sh"
  SKILL_SOURCE="${PRODUCT_ROOT}/skills/mailcli-linux"
  SKILL_DESTINATION="${PACKAGE}/skills/mailcli"
  for SKILL_FILE in SKILL.md agents/openai.yaml \
    references/{drafts,mutations,output-and-recovery,reading,sending,setup}.md; do
    if [[ ! -f "${SKILL_SOURCE}/${SKILL_FILE}" || -L "${SKILL_SOURCE}/${SKILL_FILE}" ]]; then
      printf 'Invalid skill release entry: %s\n' "${SKILL_FILE}" >&2
      exit 1
    fi
    mkdir -p "${SKILL_DESTINATION}/$(dirname "${SKILL_FILE}")"
    cp "${SKILL_SOURCE}/${SKILL_FILE}" "${SKILL_DESTINATION}/${SKILL_FILE}"
  done
  # The link check covers the complete package, including the copied skill.
  "${PRODUCT_ROOT}/scripts/release/check-package-links.sh" "${PACKAGE}"
  chmod 0755 "${PACKAGE}/bin/mailcli" "${PACKAGE}/install.sh"
  ASSETS+=("${ARCHIVE_ROOT}.tar.gz")
  tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner --format=ustar \
    -C "${STAGING}" -cf - "${ARCHIVE_ROOT}" | gzip -n >"${STAGING}/assets/${ARCHIVE_ROOT}.tar.gz"
  sha256sum "${PACKAGE}/bin/mailcli"
  printf 'target=%s-linux-musl goarch=%s goamd64=v1 goarm64=v8.0 cpu=baseline executable_sha256=%s\n' \
    "${MACHINE}" "${ARCH}" "$(sha256sum "${PACKAGE}/bin/mailcli" | cut -d ' ' -f 1)" >>"${STAGING}/assets/BUILD-INPUTS"
done

if [[ -n "${MAILCLI_DARWIN_RELEASE_ARCHIVE:-}" ]]; then
  DARWIN_NAME="mailcli_${VERSION}_darwin_arm64.tar.gz"
  if [[ "${MAILCLI_DARWIN_RELEASE_ARCHIVE}" != /* || "${MAILCLI_DARWIN_RELEASE_ARCHIVE##*/}" != "${DARWIN_NAME}" ||
    ! -f "${MAILCLI_DARWIN_RELEASE_ARCHIVE}" || -L "${MAILCLI_DARWIN_RELEASE_ARCHIVE}" ]]; then
    printf 'Expected an independently built Darwin archive named %s\n' "${DARWIN_NAME}" >&2
    exit 2
  fi
  cp "${MAILCLI_DARWIN_RELEASE_ARCHIVE}" "${STAGING}/assets/${DARWIN_NAME}"
  ASSETS+=("${DARWIN_NAME}")
fi
(
  cd "${STAGING}/assets"
  sha256sum "${ASSETS[@]}" >SHA256SUMS
  sha256sum --check SHA256SUMS
)
mv -T --no-clobber -- "${STAGING}/assets" "${OUTPUT}"
if [[ -d "${STAGING}/assets" ]]; then
  printf 'Release destination already exists: %s\n' "${OUTPUT}" >&2
  exit 1
fi
printf 'Unsigned Linux release inputs written to %s\n' "${OUTPUT}"
