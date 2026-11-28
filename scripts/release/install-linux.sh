#!/usr/bin/env bash
set -euo pipefail

PACKAGE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
PREFIX="${HOME}/.local"
SKILL="${MAILCLI_SKILL_DESTINATION:-${HOME}/.agents/skills/mailcli}"
INSTALL_BINARY=1
INSTALL_SKILL=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix) [[ $# -ge 2 ]]; PREFIX="$2"; shift ;;
    --with-skill) INSTALL_SKILL=1 ;;
    --skill-only) INSTALL_SKILL=1; INSTALL_BINARY=0 ;;
    *) printf 'Usage: install.sh [--prefix ABSOLUTE_PATH] [--with-skill|--skill-only]\n' >&2; exit 2 ;;
  esac
  shift
done

ARCH="$(uname -m)"
case "${ARCH}" in
  x86_64) ARCH=amd64 ;;
  aarch64) ARCH=arm64 ;;
  *) printf 'Unsupported Linux CPU: %s\n' "${ARCH}" >&2; exit 2 ;;
esac
PACKAGE_NAME="$(basename "${PACKAGE}")"
if [[ "$(uname -s)" != Linux || ! "${PACKAGE_NAME}" =~ ^mailcli_([0-9]+\.[0-9]+\.[0-9]+)_linux_${ARCH}$ ]]; then
  printf 'Extract the verified package for the current Linux architecture before installation\n' >&2
  exit 2
fi
VERSION="${BASH_REMATCH[1]}"
BINARY="${PREFIX}/bin/mailcli"
if [[ ! -f "${PACKAGE}/bin/mailcli" || -L "${PACKAGE}/bin/mailcli" ||
  "$(MAILCLI_OUTPUT=human "${PACKAGE}/bin/mailcli" version)" != "mailcli ${VERSION}" ]]; then
  printf 'The package binary failed the native version check\n' >&2
  exit 1
fi

prepare_destination() {
  local target="$1" parent owner mode
  if [[ "${target}" != /* || "${target}" == *$'\n'* || "${target}" == *$'\r'* || "${target}" == *$'\t'* ]]; then
    printf 'Installation paths must be safe absolute paths\n' >&2
    return 1
  fi
  if [[ -e "${target}" || -L "${target}" ]]; then
    printf 'Destination already exists: %s\n' "${target}" >&2
    return 1
  fi
  parent="$(dirname "${target}")"
  # Check each existing prefix before creating directories. Do not follow a
  # user-controlled symbolic link to an unrelated installation.
  local current="/" part
  local -a components
  IFS=/ read -r -a components <<<"${parent#/}"
  for part in "${components[@]}"; do
    if [[ -z "${part}" || "${part}" == . || "${part}" == .. ]]; then
      printf 'Use a canonical installation path: %s\n' "${target}" >&2
      return 1
    fi
    current="${current%/}/${part}"
    if [[ -L "${current}" ]]; then
      printf 'Installation path contains a symbolic link: %s\n' "${current}" >&2
      return 1
    fi
    if [[ ! -d "${current}" ]]; then
      mkdir -m 0755 -- "${current}"
    fi
  done
  IFS=: read -r owner mode < <(stat -c '%u:%a' -- "${parent}")
  if [[ "${owner}" != "$(id -u)" ]] || (( (8#${mode} & 022) != 0 )); then
    printf 'The destination directory must be owned by this user and protected from other writers: %s\n' "${parent}" >&2
    return 1
  fi
}

BINARY_STAGE=''
SKILL_STAGE=''
cleanup() {
  [[ -z "${BINARY_STAGE}" ]] || rm -rf -- "${BINARY_STAGE}"
  [[ -z "${SKILL_STAGE}" ]] || rm -rf -- "${SKILL_STAGE}"
}
trap cleanup EXIT

if (( INSTALL_BINARY )); then
  prepare_destination "${BINARY}"
  BINARY_STAGE="$(mktemp -d "$(dirname "${BINARY}")/.mailcli-install.XXXXXXXX")"
  install -m 0755 -- "${PACKAGE}/bin/mailcli" "${BINARY_STAGE}/mailcli"
  cmp -s -- "${PACKAGE}/bin/mailcli" "${BINARY_STAGE}/mailcli"
fi
if (( INSTALL_SKILL )); then
  prepare_destination "${SKILL}"
  SKILL_STAGE="$(mktemp -d "$(dirname "${SKILL}")/.mailcli-skill.XXXXXXXX")"
  [[ -f "${PACKAGE}/skills/mailcli/SKILL.md" ]]
  cp -R -- "${PACKAGE}/skills/mailcli/." "${SKILL_STAGE}/"
fi
if (( INSTALL_BINARY )); then
  mv -T --no-clobber -- "${BINARY_STAGE}/mailcli" "${BINARY}"
  if [[ -e "${BINARY_STAGE}/mailcli" ]]; then
    printf 'Another installation owns %s\n' "${BINARY}" >&2
    exit 1
  fi
  printf 'Installed %s\n' "${BINARY}"
fi
if (( INSTALL_SKILL )); then
  mv -T --no-clobber -- "${SKILL_STAGE}" "${SKILL}"
  if [[ -d "${SKILL_STAGE}" ]]; then
    printf 'Another installation owns %s\n' "${SKILL}" >&2
    exit 1
  fi
  SKILL_STAGE=''
  printf 'Installed %s\n' "${SKILL}"
fi
if (( INSTALL_BINARY )) && [[ ":${PATH}:" != *":${PREFIX}/bin:"* ]]; then
  printf 'Run %s or add %s/bin to PATH\n' "${BINARY}" "${PREFIX}"
fi
