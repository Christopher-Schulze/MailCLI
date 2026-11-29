#!/usr/bin/env bash
set -euo pipefail
umask 022

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
VERSION="${1:-}"
TARGET="${2:-all}"
OUTPUT="${MAILCLI_RELEASE_DIRECTORY:-}"
SIGNING_KEY="${MAILCLI_RELEASE_SIGNING_KEY:-}"
ZIG="${MAILCLI_ZIG:-zig}"
ZIG_VERSION=0.17.1
export LC_ALL=C

if [[ $# -lt 1 || $# -gt 2 || "${VERSION}" != "$(sed -nE 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*"([0-9]+\.[0-9]+\.[0-9]+)".*/\1/p' "${MAILCLI_ROOT}/internal/cli/run.go")" ]]; then
  printf 'Usage: build-linux-release.sh CURRENT_PRODUCT_VERSION [all|amd64|arm64]\n' >&2
  exit 2
fi
case "${TARGET}" in
  all) ARCHITECTURES=(amd64 arm64) ;;
  amd64|arm64) ARCHITECTURES=("${TARGET}") ;;
  *) printf 'Unknown Linux architecture: %s\n' "${TARGET}" >&2; exit 2 ;;
esac
if [[ "$(uname -s)" != Linux || "$("${ZIG}" version)" != "${ZIG_VERSION}" ]]; then
  printf 'Linux release production requires Linux with Zig %s and the pinned Go toolchain\n' "${ZIG_VERSION}" >&2
  exit 2
fi
if [[ "${OUTPUT}" != /* || "${OUTPUT}" == / || -e "${OUTPUT}" || -L "${OUTPUT}" || "${SIGNING_KEY}" != /* || ! -f "${SIGNING_KEY}" || -L "${SIGNING_KEY}" ]]; then
  printf 'Set MAILCLI_RELEASE_DIRECTORY to a new absolute directory and MAILCLI_RELEASE_SIGNING_KEY to an owned private key file\n' >&2
  exit 2
fi

LINK_FLAGS="-s -w -linkmode external -extldflags '-static -s'"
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
ASSETS=()
for ARCH in "${ARCHITECTURES[@]}"; do
  case "${ARCH}" in
    amd64) MACHINE=x86_64; ELF_MACHINE='Advanced Micro Devices X86-64' ;;
    arm64) MACHINE=aarch64; ELF_MACHINE=AArch64 ;;
  esac
  ARCHIVE_ROOT="mailcli_${VERSION}_linux_${ARCH}"
  PACKAGE="${STAGING}/${ARCHIVE_ROOT}"
  mkdir -p "${PACKAGE}/bin" "${PACKAGE}/docs" "${PACKAGE}/skills/mailcli"
  CGO_ENABLED=1 GOOS=linux GOARCH="${ARCH}" GOAMD64=v1 GOARM64=v8.0 CC="\"${ZIG}\" cc -target ${MACHINE}-linux-musl -mcpu=baseline" \
    go -C "${MAILCLI_ROOT}" build -mod=readonly -tags sqlite_fts5 -buildvcs=false -trimpath -ldflags="${LINK_FLAGS}" -o "${PACKAGE}/bin/mailcli" ./cmd/mailcli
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
  cp "${MAILCLI_ROOT}/README.md" "${MAILCLI_ROOT}/LICENSE" "${PACKAGE}/"
  cp "${MAILCLI_ROOT}/docs/documentation.md" "${PACKAGE}/docs/"
  cp "${MAILCLI_ROOT}/scripts/release/install-linux.sh" "${PACKAGE}/install.sh"
  SKILL_SOURCE="${MAILCLI_ROOT}/skills/mailcli-linux"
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
  chmod 0755 "${PACKAGE}/bin/mailcli" "${PACKAGE}/install.sh"
  ASSETS+=("${ARCHIVE_ROOT}.tar.gz")
  tar --sort=name --mtime='@0' --owner=0 --group=0 --numeric-owner --format=ustar \
    -C "${STAGING}" -cf - "${ARCHIVE_ROOT}" | gzip -n >"${STAGING}/assets/${ARCHIVE_ROOT}.tar.gz"
  sha256sum "${PACKAGE}/bin/mailcli"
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
SIGN_OPTIONS=()
VERIFY_OPTIONS=()
if [[ -n "${MAILCLI_RELEASE_EXPECTED_PUBLIC_KEY:-}" ]]; then
  SIGN_OPTIONS=(--expected-public "${MAILCLI_RELEASE_EXPECTED_PUBLIC_KEY}")
  VERIFY_OPTIONS=(--public "${MAILCLI_RELEASE_EXPECTED_PUBLIC_KEY}")
fi
go -C "${MAILCLI_ROOT}" run -mod=readonly ./cmd/mailcli-release-sign sign "${SIGN_OPTIONS[@]}" \
  --private "${SIGNING_KEY}" --input "${STAGING}/assets/SHA256SUMS" --output "${STAGING}/assets/SHA256SUMS.sig"
go -C "${MAILCLI_ROOT}" run -mod=readonly ./cmd/mailcli-release-sign verify "${VERIFY_OPTIONS[@]}" \
  --input "${STAGING}/assets/SHA256SUMS" --signature "${STAGING}/assets/SHA256SUMS.sig"
mv -T --no-clobber -- "${STAGING}/assets" "${OUTPUT}"
if [[ -d "${STAGING}/assets" ]]; then
  printf 'Release destination already exists: %s\n' "${OUTPUT}" >&2
  exit 1
fi
printf 'Verified Linux release inputs written to %s\n' "${OUTPUT}"
