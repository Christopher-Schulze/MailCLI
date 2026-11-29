#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
INSTALL_HOME="${MAILCLI_INSTALL_HOME:-${HOME}}"
INSTALL_OS="$(uname -s)"
LINUX_SKILL=()
if [[ "${INSTALL_OS}" == Linux && "${1:-}" == --with-skill ]]; then
  LINUX_SKILL=(--with-skill)
  shift
fi
MAILCLI_DESTINATION="${1:-${INSTALL_HOME}/.local/bin/mailcli}"

if [[ "$#" -gt 1 ]]; then
  if [[ "${INSTALL_OS}" == Linux ]]; then
    printf 'Usage: %s [--with-skill] [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
  else
    printf 'Usage: %s [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
  fi
  exit 2
fi
if [[ "${INSTALL_OS}" == Linux ]]; then
  case "$(uname -m)" in
    x86_64) LINUX_ARCH=amd64 ;;
    aarch64) LINUX_ARCH=arm64 ;;
    *) printf 'Unsupported native Linux architecture for local install\n' >&2; exit 2 ;;
  esac
  LINUX_INSTALLER="${MAILCLI_ROOT}/scripts/release/install-linux.sh"
  if [[ ! -x "${LINUX_INSTALLER}" ]]; then
    printf 'Linux installer is missing or not executable: %s\n' "${LINUX_INSTALLER}" >&2
    exit 1
  fi
  STAGING_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-install-package.XXXXXXXX")"
  trap 'rm -rf -- "${STAGING_ROOT}"' EXIT
  BUILD_OUTPUT="${MAILCLI_BUILD_OUTPUT:-${STAGING_ROOT}/mailcli}"
  MAILCLI_BUILD_OUTPUT="${BUILD_OUTPUT}" "${MAILCLI_ROOT}/scripts/build/build.sh"
  VERSION="$(MAILCLI_OUTPUT=human "${BUILD_OUTPUT}" version)"
  if [[ ! "${VERSION}" =~ ^mailcli\ ([0-9]+\.[0-9]+\.[0-9]+)$ ]]; then
    printf 'The Linux local build did not report a product version\n' >&2
    exit 1
  fi
  INSTALL_PACKAGE_ROOT="${STAGING_ROOT}/mailcli_${BASH_REMATCH[1]}_linux_${LINUX_ARCH}"
  mkdir -p "${INSTALL_PACKAGE_ROOT}/bin" "${INSTALL_PACKAGE_ROOT}/skills"
  cp "${BUILD_OUTPUT}" "${INSTALL_PACKAGE_ROOT}/bin/mailcli"
  cp "${LINUX_INSTALLER}" "${INSTALL_PACKAGE_ROOT}/install.sh"
  if (( ${#LINUX_SKILL[@]} )); then
    cp -R "${MAILCLI_ROOT}/skills/mailcli-linux" "${INSTALL_PACKAGE_ROOT}/skills/mailcli"
  fi
  HOME="${INSTALL_HOME}" MAILCLI_BINARY_DESTINATION="${MAILCLI_DESTINATION}" \
    "${INSTALL_PACKAGE_ROOT}/install.sh" "${LINUX_SKILL[@]}"
  exit
fi
if [[ ! -x "${MAILCLI_ROOT}/scripts/release/install.sh" ]]; then
  printf 'Shared installer is missing or not executable: %s\n' "${MAILCLI_ROOT}/scripts/release/install.sh" >&2
  exit 1
fi

"${MAILCLI_ROOT}/scripts/build/build.sh"

# Test builds may redirect the compiled binary away from bin/mailcli. The
# shared installer still consumes a package-shaped source, so stage the
# redirected output privately instead of touching the production binary.
INSTALL_PACKAGE_ROOT="${MAILCLI_ROOT}"
if [[ -n "${MAILCLI_BUILD_OUTPUT:-}" &&
  "${MAILCLI_BUILD_OUTPUT}" != "${MAILCLI_ROOT}/bin/mailcli" ]]; then
  STAGING_ROOT="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-install-package.XXXXXX")"
  trap 'rm -rf -- "${STAGING_ROOT}"' EXIT
  mkdir -p "${STAGING_ROOT}/bin" "${STAGING_ROOT}/skills"
  cp "${MAILCLI_BUILD_OUTPUT}" "${STAGING_ROOT}/bin/mailcli"
  cp -R "${MAILCLI_ROOT}/skills/mailcli" "${STAGING_ROOT}/skills/mailcli"
  chmod 0755 "${STAGING_ROOT}/bin/mailcli"
  INSTALL_PACKAGE_ROOT="${STAGING_ROOT}"
fi

HOME="${INSTALL_HOME}" MAILCLI_INSTALL_PACKAGE_ROOT="${INSTALL_PACKAGE_ROOT}" \
MAILCLI_BINARY_DESTINATION="${MAILCLI_DESTINATION}" \
  "${MAILCLI_ROOT}/scripts/release/install.sh"
