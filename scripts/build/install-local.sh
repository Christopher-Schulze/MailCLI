#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
INSTALL_HOME="${MAILCLI_INSTALL_HOME:-${HOME}}"
INSTALL_OS="$(uname -s)"
if [[ "${INSTALL_OS}" == Linux ]]; then
  LINUX_WITH_SKILL=0
  LINUX_NO_SKILL=0
  LINUX_PREFIX=''
  LINUX_PREFIX_SET=0
  LINUX_POS_DEST=''
  LINUX_POS_DEST_SET=0
  while [[ "$#" -gt 0 ]]; do
    case "$1" in
      --with-skill) LINUX_WITH_SKILL=1; shift ;;
      --no-skill) LINUX_NO_SKILL=1; shift ;;
      --prefix)
        if [[ "$#" -lt 2 ]]; then
          printf 'Usage: %s [--with-skill|--no-skill] [--prefix ABSOLUTE_PATH] [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
          exit 2
        fi
        LINUX_PREFIX="$2"
        LINUX_PREFIX_SET=1
        shift 2
        ;;
      -*)
        printf 'Usage: %s [--with-skill|--no-skill] [--prefix ABSOLUTE_PATH] [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
        exit 2
        ;;
      *)
        if [[ "${LINUX_POS_DEST_SET}" -eq 1 ]]; then
          printf 'Usage: %s [--with-skill|--no-skill] [--prefix ABSOLUTE_PATH] [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
          exit 2
        fi
        LINUX_POS_DEST="$1"
        LINUX_POS_DEST_SET=1
        shift
        ;;
    esac
  done
  if [[ "${LINUX_NO_SKILL}" -eq 1 && "${LINUX_WITH_SKILL}" -eq 1 ]]; then
    printf 'Cannot combine --no-skill and --with-skill\n' >&2
    exit 2
  fi
  if [[ "${LINUX_PREFIX_SET}" -eq 1 && "${LINUX_POS_DEST_SET}" -eq 1 && "${LINUX_PREFIX}/bin/mailcli" != "${LINUX_POS_DEST}" ]]; then
    printf 'Cannot combine --prefix with a different binary destination\n' >&2
    exit 2
  fi
  if [[ -n "${MAILCLI_BINARY_DESTINATION:-}" ]]; then
    if [[ "${LINUX_PREFIX_SET}" -eq 1 && "${MAILCLI_BINARY_DESTINATION}" != "${LINUX_PREFIX}/bin/mailcli" ]] ||
      [[ "${LINUX_POS_DEST_SET}" -eq 1 && "${MAILCLI_BINARY_DESTINATION}" != "${LINUX_POS_DEST}" ]]; then
      printf 'Cannot combine conflicting explicit binary destinations\n' >&2
      exit 2
    fi
  fi
  if [[ "${LINUX_POS_DEST_SET}" -eq 1 ]]; then
    MAILCLI_DESTINATION="${LINUX_POS_DEST}"
  elif [[ "${LINUX_PREFIX_SET}" -eq 1 ]]; then
    MAILCLI_DESTINATION="${LINUX_PREFIX}/bin/mailcli"
  elif [[ -n "${MAILCLI_BINARY_DESTINATION:-}" ]]; then
    MAILCLI_DESTINATION="${MAILCLI_BINARY_DESTINATION}"
  else
    MAILCLI_DESTINATION="${INSTALL_HOME}/.local/bin/mailcli"
  fi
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
  LINUX_SKILL_ARGS=()
  if [[ "${LINUX_NO_SKILL}" -eq 1 ]]; then
    LINUX_SKILL_ARGS=(--no-skill)
  else
    cp -R "${MAILCLI_ROOT}/skills/mailcli-linux" "${INSTALL_PACKAGE_ROOT}/skills/mailcli"
    if [[ "${LINUX_WITH_SKILL}" -eq 1 ]]; then
      LINUX_SKILL_ARGS=(--with-skill)
    fi
  fi
  HOME="${INSTALL_HOME}" MAILCLI_BINARY_DESTINATION="${MAILCLI_DESTINATION}" \
    "${INSTALL_PACKAGE_ROOT}/install.sh" "${LINUX_SKILL_ARGS[@]}"
  exit
fi

MAILCLI_DESTINATION="${1:-${INSTALL_HOME}/.local/bin/mailcli}"
if [[ "$#" -gt 1 ]]; then
  printf 'Usage: %s [BINARY_DESTINATION]\n' "$(basename "${BASH_SOURCE[0]}")" >&2
  exit 2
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
