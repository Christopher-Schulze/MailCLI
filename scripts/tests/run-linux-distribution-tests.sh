#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
if [[ "$#" == 0 ]]; then
  exec bash "${MAILCLI_ROOT}/scripts/utils/run-linux-test-fixture.sh" distribution bash "${BASH_SOURCE[0]}" --fixture-worker
fi
[[ "$#" == 1 && "$1" == --fixture-worker && -n "${MAILCLI_TEST_FIXTURE_ROOT:-}" && "${MAILCLI_TEST_FIXTURE_ROOT}" == "${TMPDIR:-}" ]]
cd "${MAILCLI_ROOT}"
source scripts/utils/check-go-toolchain.sh
check_go_toolchain "${MAILCLI_ROOT}"
unset DISPLAY WAYLAND_DISPLAY DBUS_SESSION_BUS_ADDRESS

ARCH="$(go env GOHOSTARCH)"
MACHINE="$(uname -m)"
VERSION="$(sed -nE 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*"([0-9]+\.[0-9]+\.[0-9]+)".*/\1/p' internal/cli/run.go)"
WORK="$(mktemp -d "${TMPDIR:?fixture root is required}/distribution.XXXXXXXX")"
mkdir -m 0700 "${WORK}/home" "${WORK}/home-with-skill" "${WORK}/unpacked" "${WORK}/empty-path"
PUBLIC_KEY="$(go run -mod=readonly ./cmd/mailcli-release-sign keygen --private "${WORK}/test-signing-key")"
MAILCLI_RELEASE_DIRECTORY="${WORK}/assets" MAILCLI_RELEASE_SIGNING_KEY="${WORK}/test-signing-key" \
  MAILCLI_RELEASE_EXPECTED_PUBLIC_KEY="${PUBLIC_KEY}" scripts/release/build-linux-release.sh "${VERSION}" "${ARCH}"
PACKAGE_NAME="mailcli_${VERSION}_linux_${ARCH}"
ARCHIVE="${WORK}/assets/${PACKAGE_NAME}.tar.gz"
go run -mod=readonly ./cmd/mailcli-release-sign verify --public "${PUBLIC_KEY}" \
  --input "${WORK}/assets/SHA256SUMS" --signature "${WORK}/assets/SHA256SUMS.sig"
(cd "${WORK}/assets" && sha256sum --check SHA256SUMS)
if tar -tzf "${ARCHIVE}" | grep -E '(^|/)(tasks([/.].*)?|AGENTS\.md|\.env|[^/]*signing-key)$'; then
  printf 'Non-product data found in the Linux release archive\n' >&2
  exit 1
fi
tar -xzf "${ARCHIVE}" -C "${WORK}/unpacked"
PACKAGE="${WORK}/unpacked/${PACKAGE_NAME}"
BIN="${WORK}/home/.local/bin/mailcli"
HOME="${WORK}/home" "${PACKAGE}/install.sh"
test ! -e "${WORK}/home/.agents/skills/mailcli"
HOME="${WORK}/home-with-skill" "${PACKAGE}/install.sh" --prefix "${WORK}/home-with-skill/local" --with-skill
INSTALLED_SKILL="${WORK}/home-with-skill/.agents/skills/mailcli"
INSTALLED_SKILL_BINARY="${WORK}/home-with-skill/local/bin/mailcli"
test -f "${INSTALLED_SKILL}/SKILL.md"
diff -qr "${MAILCLI_ROOT}/skills/mailcli-linux" "${PACKAGE}/skills/mailcli"
diff -qr "${PACKAGE}/skills/mailcli" "${INSTALLED_SKILL}"
cmp "${PACKAGE}/bin/mailcli" "${BIN}"
cmp "${PACKAGE}/bin/mailcli" "${INSTALLED_SKILL_BINARY}"
if HOME="${WORK}/home" "${PACKAGE}/install.sh"; then
  printf 'A second installation was allowed to replace an existing executable\n' >&2
  exit 1
fi

PATH="${WORK}/empty-path" "${BIN}" version --json | jq -e --arg version "${VERSION}" '.ok and .data.version == $version'
PATH="${WORK}/empty-path" "${BIN}" capabilities --json |
  jq -e --arg arch "${ARCH}" '.ok and .data.capabilities.limits.architecture == $arch and any(.data.capabilities.commands[]; .id == "update")'
STATUS=0
HOME="${WORK}/home" XDG_CONFIG_HOME="${WORK}/home/config" XDG_DATA_HOME="${WORK}/home/data" \
  XDG_STATE_HOME="${WORK}/home/state" XDG_CACHE_HOME="${WORK}/home/cache" PATH="${WORK}/empty-path" \
  "${BIN}" doctor --json >"${WORK}/doctor.json" || STATUS=$?
[[ "${STATUS}" == 1 ]]
jq -er '.data.checks[] | select(.name == "sqlite_runtime" and .status == "pass") | .detail' "${WORK}/doctor.json"

CGO_ENABLED=1 MAILCLI_TEST_MIRROR_BINARY="${BIN}" MAILCLI_TEST_LINUX_ARTIFACT="${ARCHIVE}" \
  MAILCLI_TEST_SKILL_DIRECTORY="${INSTALLED_SKILL}" MAILCLI_TEST_SKILL_BINARY="${INSTALLED_SKILL_BINARY}" \
  go test -mod=readonly -tags sqlite_fts5 -count=1 -v ./internal/cli \
  -run '^Test(Linux(Distribution|Mirror(Restore|ReadsWithoutNetworkOrCredentials))|Skill(DocumentationSelfContained|RouterMatchesCapabilityInventory))'

if [[ "${MAILCLI_TEST_ALPINE_ROOTFS:-0}" == 1 ]]; then
  ALPINE_VERSION=3.24.4
  case "${MACHINE}" in
    aarch64) ROOT_SHA=4b14c18f7e90a063b61462ea1462a5732c154bf6adad594974fe6487cd98a8de ;;
    x86_64) ROOT_SHA=cdaa38cb8de3537967ee5b6c9b6cd00cc962da2b018e6eea48696bb274923012 ;;
    *) printf 'Unexpected Alpine test machine: %s\n' "${MACHINE}" >&2; exit 1 ;;
  esac
  ROOT_NAME="alpine-minirootfs-${ALPINE_VERSION}-${MACHINE}.tar.gz"
  curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --max-time 120 \
    --max-filesize 10000000 --output "${WORK}/${ROOT_NAME}" "https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/${MACHINE}/${ROOT_NAME}"
  printf '%s  %s\n' "${ROOT_SHA}" "${WORK}/${ROOT_NAME}" | sha256sum --check
  ROOTFS="${WORK}/alpine"
  mkdir -m 0755 "${ROOTFS}"
  tar -xzf "${WORK}/${ROOT_NAME}" --no-same-owner -C "${ROOTFS}"
  install -m 0755 "${BIN}" "${ROOTFS}/mailcli"
  cmp "${BIN}" "${ROOTFS}/mailcli"
  mkdir -m 0700 "${ROOTFS}/home/operator"
  HOST_USER="$(id -u):$(id -g)"
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -ec '
    test ! -d /proc/1 && test ! -d /run/systemd/system
    test ! -e /usr/bin/sqlite3 && test ! -e /usr/bin/go
    cat /etc/alpine-release
    uname -smr
    HOME=/home/operator PATH=/absent /mailcli version --human
    HOME=/home/operator PATH=/absent /mailcli capabilities --json
  ' >"${WORK}/alpine-version.out"
  head -n 3 "${WORK}/alpine-version.out"
  tail -n 1 "${WORK}/alpine-version.out" | jq -e --arg arch "${ARCH}" '.ok and .data.capabilities.limits.architecture == $arch'
  STATUS=0
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -c \
    'HOME=/home/operator PATH=/absent /mailcli doctor --json' >"${WORK}/alpine-doctor.json" || STATUS=$?
  [[ "${STATUS}" == 1 ]]
  jq -er '.data.checks[] | select(.name == "sqlite_runtime" and .status == "pass") | .detail' "${WORK}/alpine-doctor.json"
fi

uname -smr
sha256sum "${ARCHIVE}" "${BIN}"
