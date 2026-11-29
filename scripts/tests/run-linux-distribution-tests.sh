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
MAILCLI_RELEASE_DIRECTORY="${WORK}/assets" scripts/release/build-linux-release.sh "${VERSION}" "${ARCH}"
test ! -e "${WORK}/assets/SHA256SUMS.sig"
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${WORK}/assets/SHA256SUMS" --output "${WORK}/assets/SHA256SUMS.sig"
PACKAGE_NAME="mailcli_${VERSION}_linux_${ARCH}"
ARCHIVE="${WORK}/assets/${PACKAGE_NAME}.tar.gz"
go run -mod=readonly ./cmd/mailcli-release-sign verify --public "${PUBLIC_KEY}" \
  --input "${WORK}/assets/SHA256SUMS" --signature "${WORK}/assets/SHA256SUMS.sig"
(cd "${WORK}/assets" && sha256sum --check SHA256SUMS)
PINNED_KEY="$(sed -n 's/^const PublicKeyBase64 = "\(.*\)"$/\1/p' internal/releaseauth/key.go)"
grep -Fxq "PUBLIC_KEY='${PINNED_KEY}'" scripts/release/verify-install-linux.sh
if tar -tzf "${ARCHIVE}" | grep -E '(^|/)(tasks([/.].*)?|AGENTS\.md|\.env|[^/]*signing-key)$'; then
  printf 'Non-product data found in the Linux release archive\n' >&2
  exit 1
fi
tar -xzf "${ARCHIVE}" -C "${WORK}/unpacked"
PACKAGE="${WORK}/unpacked/${PACKAGE_NAME}"
BIN="${WORK}/home/.local/bin/mailcli"
HOME="${WORK}/home" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
test ! -e "${WORK}/home/.agents/skills/mailcli"
HOME="${WORK}/home-with-skill" XDG_STATE_HOME="${WORK}/home-with-skill/.local/state" \
  sh "${PACKAGE}/install.sh" --prefix "${WORK}/home-with-skill/local" --with-skill
INSTALLED_SKILL="${WORK}/home-with-skill/.agents/skills/mailcli"
INSTALLED_SKILL_BINARY="${WORK}/home-with-skill/local/bin/mailcli"
test -f "${INSTALLED_SKILL}/SKILL.md"
diff -qr "${MAILCLI_ROOT}/skills/mailcli-linux" "${PACKAGE}/skills/mailcli"
diff -qr "${PACKAGE}/skills/mailcli" "${INSTALLED_SKILL}"
cmp "${PACKAGE}/bin/mailcli" "${BIN}"
cmp "${PACKAGE}/bin/mailcli" "${INSTALLED_SKILL_BINARY}"
NOTES="$(readelf -nW "${BIN}")"
grep -Eq 'Build ID: [0-9a-f]{40}$' <<<"${NOTES}"
if grep -Fq '.note.go.buildid' <<<"${NOTES}"; then
  printf 'Linux package contains a producer-specific Go build ID\n' >&2
  exit 1
fi
mkdir -m 0700 "${WORK}/rejected" "${WORK}/bad-signature" "${WORK}/bad-archive"
cp "${WORK}/assets/SHA256SUMS" "${WORK}/bad-signature/"
printf 'unsigned\n' >"${WORK}/bad-signature/SHA256SUMS.sig"
cp "${WORK}/assets/SHA256SUMS" "${WORK}/assets/SHA256SUMS.sig" "${WORK}/bad-archive/"
printf 'wrong archive bytes\n' >"${WORK}/bad-archive/${PACKAGE_NAME}.tar.gz"
for rejected in bad-signature bad-archive; do
  if HOME="${WORK}/rejected" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" \
    "${WORK}/${rejected}" "${PACKAGE_NAME}.tar.gz" --with-skill; then
    printf 'Rejected first-install release unexpectedly reached installation: %s\n' "${rejected}" >&2
    exit 1
  fi
  [[ -z "$(find "${WORK}/rejected" -mindepth 1 -print -quit)" ]]
done
mkdir -m 0700 "${WORK}/bad-links" "${WORK}/bad-links/${PACKAGE_NAME}" \
  "${WORK}/bad-links/${PACKAGE_NAME}/bin"
cp "${PACKAGE}/install.sh" "${WORK}/bad-links/${PACKAGE_NAME}/install.sh"
ln -s ../../../../unrelated "${WORK}/bad-links/${PACKAGE_NAME}/bin/mailcli"
tar -czf "${WORK}/bad-links/${PACKAGE_NAME}.tar.gz" -C "${WORK}/bad-links" "${PACKAGE_NAME}"
(cd "${WORK}/bad-links" && sha256sum "${PACKAGE_NAME}.tar.gz" >SHA256SUMS)
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${WORK}/bad-links/SHA256SUMS" --output "${WORK}/bad-links/SHA256SUMS.sig"
if HOME="${WORK}/rejected" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" \
  "${WORK}/bad-links" "${PACKAGE_NAME}.tar.gz"; then
  printf 'First install accepted an unsupported archive member type\n' >&2
  exit 1
fi
[[ -z "$(find "${WORK}/rejected" -mindepth 1 -print -quit)" ]]
WRONG_ARCH=arm64
[[ "${ARCH}" != arm64 ]] || WRONG_ARCH=amd64
if HOME="${WORK}/rejected" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" \
  "${WORK}/assets" "mailcli_${VERSION}_linux_${WRONG_ARCH}.tar.gz"; then
  printf 'First install accepted the wrong architecture\n' >&2
  exit 1
fi
ln -s "${WORK}/home" "${WORK}/aliased-home"
HOME="${WORK}/aliased-home" sh "${PACKAGE}/install.sh" --prefix "${WORK}/aliased-home/alias-install"
cmp "${BIN}" "${WORK}/home/alias-install/bin/mailcli"
mkdir -m 0700 "${WORK}/relative-alias"
ln -s ../home "${WORK}/relative-alias/home"
HOME="${WORK}/relative-alias/home" sh "${PACKAGE}/install.sh" --prefix "${WORK}/relative-alias/home/relative-install"
cmp "${BIN}" "${WORK}/home/relative-install/bin/mailcli"
if HOME="${WORK}/home" "${PACKAGE}/install.sh"; then
  printf 'A second installation was allowed to replace an existing executable\n' >&2
  exit 1
fi
if [[ "${MAILCLI_TEST_MIRROR_SYSCALLS:-0}" == 1 ]]; then
  mkdir -m 0700 "${WORK}/interrupted"
  printf 'unrelated fixture bytes\n' >"${WORK}/interrupted/keep"
  if HOME="${WORK}/interrupted" XDG_STATE_HOME="${WORK}/interrupted/state" \
    strace -f -qq -e trace=link,linkat -e 'inject=link,linkat:signal=SIGKILL:when=1' \
    sh "${PACKAGE}/install.sh" --with-skill >"${WORK}/interruption.log" 2>&1; then
    printf 'Interrupting publication unexpectedly reported a complete installation\n' >&2
    exit 1
  fi
  grep -Fq 'Could not publish to an unused destination' "${WORK}/interruption.log"
  [[ "$(cat "${WORK}/interrupted/keep")" == 'unrelated fixture bytes' ]]
  [[ ! -e "${WORK}/interrupted/.local/bin/mailcli" && ! -e "${WORK}/interrupted/.agents/skills/mailcli" ]]
fi

PATH="${WORK}/empty-path" "${BIN}" version --json | jq -e --arg version "${VERSION}" '.ok and .data.version == $version'
PATH="${WORK}/empty-path" "${BIN}" capabilities --json |
  jq -e --arg arch "${ARCH}" '.ok and .data.capabilities.limits.architecture == $arch and any(.data.capabilities.commands[]; .id == "update")'
PATH="${WORK}/empty-path" "${BIN}" capabilities --for update --output-schema --json |
  jq -e 'any(.. | objects; .name? == "skill_status")'
MAILCLI_DIST_DIRECTORY="${WORK}/assets" MAILCLI_BINARY_DESTINATION="${BIN}" MAILCLI_SKILL_DESTINATION="${INSTALLED_SKILL}" \
  scripts/tests/report-release-state.sh >"${WORK}/release-state"
grep -E "^[[:space:]]*dist_archive[[:space:]]+present[[:space:]].*/${PACKAGE_NAME}[.]tar[.]gz " "${WORK}/release-state"
STATUS=0
HOME="${WORK}/home" XDG_CONFIG_HOME="${WORK}/home/config" XDG_DATA_HOME="${WORK}/home/data" \
  XDG_STATE_HOME="${WORK}/home/state" XDG_CACHE_HOME="${WORK}/home/cache" PATH="${WORK}/empty-path" \
  "${BIN}" doctor --json >"${WORK}/doctor.json" || STATUS=$?
[[ "${STATUS}" == 1 ]]
jq -er '.data.checks[] | select(.name == "sqlite_runtime" and .status == "pass") | .detail' "${WORK}/doctor.json"

CGO_ENABLED=1 MAILCLI_TEST_MIRROR_BINARY="${BIN}" MAILCLI_TEST_LINUX_ARTIFACT="${ARCHIVE}" \
  MAILCLI_TEST_SKILL_DIRECTORY="${INSTALLED_SKILL}" MAILCLI_TEST_SKILL_BINARY="${INSTALLED_SKILL_BINARY}" \
  MAILCLI_TEST_MANAGED_SKILL_STATE="${WORK}/home-with-skill/.local/state/mailcli" \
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
  curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --tlsv1.2 \
    --connect-timeout 10 --max-time 120 --max-redirs 10 \
    --max-filesize 10000000 --output "${WORK}/${ROOT_NAME}" "https://dl-cdn.alpinelinux.org/alpine/v3.24/releases/${MACHINE}/${ROOT_NAME}"
  printf '%s  %s\n' "${ROOT_SHA}" "${WORK}/${ROOT_NAME}" | sha256sum --check
  ROOTFS="${WORK}/alpine"
  mkdir -m 0755 "${ROOTFS}"
  tar -xzf "${WORK}/${ROOT_NAME}" --no-same-owner -C "${ROOTFS}"
  cp -R "${PACKAGE}" "${ROOTFS}/${PACKAGE_NAME}"
  cmp "${BIN}" "${ROOTFS}/${PACKAGE_NAME}/bin/mailcli"
  mkdir -m 0700 "${ROOTFS}/home/operator"
  mkdir -m 0777 "${ROOTFS}/home/shared"
  printf 'protected fixture\n' >"${ROOTFS}/home/shared/keep"
  HOST_USER="$(id -u):$(id -g)"
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -ec '
    test ! -d /proc/1 && test ! -d /run/systemd/system
    test ! -e /usr/bin/sqlite3 && test ! -e /usr/bin/go && test ! -e /bin/bash && test ! -e /usr/bin/openssl
    HOME=/home/operator XDG_STATE_HOME=/home/operator/.local/state /bin/sh "/$1/install.sh" --with-skill >&2
    test -f /home/operator/.agents/skills/mailcli/SKILL.md
    cmp "/$1/bin/mailcli" /home/operator/.local/bin/mailcli
    if HOME=/home/operator /bin/sh "/$1/install.sh" --prefix /home/shared/unsafe; then exit 1; fi
    test ! -e /home/shared/unsafe && test "$(cat /home/shared/keep)" = "protected fixture"
    cat /etc/alpine-release
    uname -smr
    HOME=/home/operator PATH=/absent /home/operator/.local/bin/mailcli version --human
    HOME=/home/operator PATH=/absent /home/operator/.local/bin/mailcli capabilities --json
  ' sh "${PACKAGE_NAME}" >"${WORK}/alpine-version.out"
  head -n 3 "${WORK}/alpine-version.out"
  tail -n 1 "${WORK}/alpine-version.out" | jq -e --arg arch "${ARCH}" '.ok and .data.capabilities.limits.architecture == $arch'
  STATUS=0
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -c \
    'HOME=/home/operator PATH=/absent /home/operator/.local/bin/mailcli doctor --json' >"${WORK}/alpine-doctor.json" || STATUS=$?
  [[ "${STATUS}" == 1 ]]
  jq -er '.data.checks[] | select(.name == "sqlite_runtime" and .status == "pass") | .detail' "${WORK}/alpine-doctor.json"
fi

uname -smr
sha256sum "${ARCHIVE}" "${BIN}"

EVIDENCE="${MAILCLI_TEST_LINUX_BUILD_EVIDENCE:-}"
if [[ -n "${EVIDENCE}" ]]; then
  if [[ "${EVIDENCE}" != /* || -e "${EVIDENCE}" || -L "${EVIDENCE}" ]]; then
    printf 'Linux build evidence requires a new absolute directory.\n' >&2
    exit 2
  fi
  mkdir -m 0700 -- "${EVIDENCE}"
  cp -- "${BIN}" "${WORK}/assets/BUILD-INPUTS" "${WORK}/assets/SHA256SUMS" "${EVIDENCE}/"
fi
