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
diff -qr "${PACKAGE}/skills/mailcli" "${WORK}/home/.agents/skills/mailcli"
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
HOME="${WORK}/aliased-home" sh "${PACKAGE}/install.sh" --prefix "${WORK}/aliased-home/alias-install" --no-skill
cmp "${BIN}" "${WORK}/home/alias-install/bin/mailcli"
mkdir -m 0700 "${WORK}/relative-alias"
ln -s ../home "${WORK}/relative-alias/home"
HOME="${WORK}/relative-alias/home" sh "${PACKAGE}/install.sh" --prefix "${WORK}/relative-alias/home/relative-install" --no-skill
cmp "${BIN}" "${WORK}/home/relative-install/bin/mailcli"
alias_key="$(printf '%s' "${WORK}/home/relative-install/bin/mailcli" | sha256sum)"
grep -Fxq opt_out "${WORK}/home/.local/state/mailcli/linux-update-skill-${alias_key%% *}"
installed_identity="$(stat -c '%d:%i:%Y' "${BIN}")"
HOME="${WORK}/home" "${PACKAGE}/install.sh" >"${WORK}/second-install.out"
grep -Fxq "MailCLI ${VERSION} is already installed at ${BIN}; run mailcli update to update it" "${WORK}/second-install.out"
[[ "$(stat -c '%d:%i:%Y' "${BIN}")" == "${installed_identity}" ]]
cmp "${PACKAGE}/bin/mailcli" "${BIN}"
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
  cp scripts/release/verify-install-linux.sh "${ROOTFS}/verify-install-linux.sh"
  mkdir -m 0755 "${ROOTFS}/assets"
  cp "${WORK}/assets/SHA256SUMS" "${WORK}/assets/SHA256SUMS.sig" "${ARCHIVE}" "${ROOTFS}/assets/"
  cmp "${BIN}" "${ROOTFS}/${PACKAGE_NAME}/bin/mailcli"
  mkdir -m 0700 "${ROOTFS}/home/operator"
  mkdir -m 0777 "${ROOTFS}/home/shared"
  printf 'protected fixture\n' >"${ROOTFS}/home/shared/keep"
  HOST_USER="$(id -u):$(id -g)"
  ALPINE_MISSING_SSL_STATUS=0
  # shellcheck disable=SC2024 # The calling user writes the captured output; only the chroot runs privileged.
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -c \
    "HOME=/home/operator /bin/sh /verify-install-linux.sh --json /assets '${PACKAGE_NAME}.tar.gz'" \
    >"${WORK}/alpine-verify-missing-ssl.json" || ALPINE_MISSING_SSL_STATUS=$?
  [[ "${ALPINE_MISSING_SSL_STATUS}" == 4 ]]
  jq -e --arg arch "${ARCH}" --arg version "${VERSION}" \
    '.schema_version == 1 and .command == "install" and .ok == false and .data.arch == $arch and .data.release_version == $version and .data.missing_tools == ["openssl"] and (.data | has("binary_path") | not) and .error.code == "needs_dependencies" and (.error.message | contains("OpenSSL 3"))' \
    "${WORK}/alpine-verify-missing-ssl.json"
  ALPINE_BAD_ARGS_STATUS=0
  # shellcheck disable=SC2024 # The calling user writes the captured output; only the chroot runs privileged.
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -c \
    'HOME=/home/operator /bin/sh /verify-install-linux.sh --json --unknown' \
    >"${WORK}/alpine-verify-bad-args.json" || ALPINE_BAD_ARGS_STATUS=$?
  [[ "${ALPINE_BAD_ARGS_STATUS}" == 2 ]]
  jq -e '.schema_version == 1 and .command == "install" and .ok == false and (.data | length == 0) and .error.code == "invalid_arguments"' \
    "${WORK}/alpine-verify-bad-args.json"
  # shellcheck disable=SC2024 # The calling user writes the captured output; only the chroot runs privileged.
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
  # shellcheck disable=SC2024 # The calling user writes the captured output; only the chroot runs privileged.
  sudo -n chroot --userspec="${HOST_USER}" "${ROOTFS}" /bin/sh -c \
    'HOME=/home/operator PATH=/absent /home/operator/.local/bin/mailcli doctor --json' >"${WORK}/alpine-doctor.json" || STATUS=$?
  [[ "${STATUS}" == 1 ]]
  jq -er '.data.checks[] | select(.name == "sqlite_runtime" and .status == "pass") | .detail' "${WORK}/alpine-doctor.json"
fi

# Verify Linux first-installer bounds, signed package path without a source
# toolchain, source-fallback preflight, trust/commit provenance, and terminal
# verification failures.
sh -n scripts/release/verify-install-linux.sh
test "$(wc -c <scripts/release/verify-install-linux.sh)" -le 65536

VERIFIER_TEST="${WORK}/verifier-822"
mkdir -m 0700 "${VERIFIER_TEST}" "${VERIFIER_TEST}/minpath" "${VERIFIER_TEST}/latest-signed" \
  "${VERIFIER_TEST}/latest-missing" "${VERIFIER_TEST}/latest-bad-manifest" \
  "${VERIFIER_TEST}/latest-bad-sig" "${VERIFIER_TEST}/latest-bad-archive" \
  "${VERIFIER_TEST}/latest-dl-fail"

for cmd in sh uname mktemp rm rmdir mkfifo head wc base64 cat openssl awk sha256sum gzip tar mkdir grep cp chmod ln mv dirname basename id stat readlink find tr sed expr od cmp install sort true false; do
  if resolved="$(command -v "${cmd}" 2>/dev/null)"; then
    ln -sf "${resolved}" "${VERIFIER_TEST}/minpath/${cmd}"
  fi
done
cat >"${VERIFIER_TEST}/minpath/curl" <<'EOF'
#!/bin/sh
set -eu
is_head=0
url=''
for arg in "$@"; do
  case "$arg" in
    --head) is_head=1 ;;
    https://*) url="$arg" ;;
  esac
done
if [ "$is_head" -eq 1 ]; then
  printf '%s' "https://github.com/Christopher-Schulze/MailCLI/releases/tag/v${TEST_RELEASE_VERSION}"
  exit 0
fi
asset="${url##*/}"
[ -f "${TEST_ASSET_DIR}/${asset}" ] || exit 22
cat "${TEST_ASSET_DIR}/${asset}"
EOF
chmod 0755 "${VERIFIER_TEST}/minpath/curl"

# Signed package fixtures for --latest (includes native archive) and missing native archive.
cp "${WORK}/assets/SHA256SUMS" "${WORK}/assets/SHA256SUMS.sig" "${ARCHIVE}" "${VERIFIER_TEST}/latest-signed/"
printf '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef  mailcli_%s_darwin_arm64.tar.gz\n' "${VERSION}" \
  >"${VERIFIER_TEST}/latest-missing/SHA256SUMS"
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${VERIFIER_TEST}/latest-missing/SHA256SUMS" \
  --output "${VERIFIER_TEST}/latest-missing/SHA256SUMS.sig"

# Signed package route succeeds with NO git, bash, go, file, or C compiler in PATH.
mkdir -m 0700 "${VERIFIER_TEST}/home-offline-notools" "${VERIFIER_TEST}/home-latest-notools"
env -i HOME="${VERIFIER_TEST}/home-offline-notools" PATH="${VERIFIER_TEST}/minpath" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
cmp "${BIN}" "${VERIFIER_TEST}/home-offline-notools/.local/bin/mailcli"
env -i HOME="${VERIFIER_TEST}/home-latest-notools" PATH="${VERIFIER_TEST}/minpath" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-signed" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest
cmp "${BIN}" "${VERIFIER_TEST}/home-latest-notools/.local/bin/mailcli"
diff -qr "${PACKAGE}/skills/mailcli" "${VERIFIER_TEST}/home-latest-notools/.agents/skills/mailcli"
mkdir -m 0700 "${VERIFIER_TEST}/home-latest-optout"
env -i HOME="${VERIFIER_TEST}/home-latest-optout" PATH="${VERIFIER_TEST}/minpath" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-signed" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --no-skill
cmp "${BIN}" "${VERIFIER_TEST}/home-latest-optout/.local/bin/mailcli"
test ! -e "${VERIFIER_TEST}/home-latest-optout/.agents"

# Local source fixture bare repo with deterministic HEAD commit and controllable install-local.sh.
cat >"${VERIFIER_TEST}/fixture-install-local.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${MAILCLI_TEST_FAIL_INSTALL:-0}" == 1 ]]; then
  printf 'simulated build failure\n' >&2
  exit 1
fi
if [[ "${1:-}" == --with-skill ]]; then
  shift
fi
dest="${1:-${HOME}/.local/bin/mailcli}"
mkdir -p "$(dirname "${dest}")"
if [[ -e "${dest}" ]]; then
  printf 'occupied destination: %s\n' "${dest}" >&2
  exit 1
fi
if [[ -n "${MAILCLI_TEST_SOURCE_VERSION:-}" ]]; then
  printf '#!/bin/sh\nif [ "${1:-}" = version ]; then echo "mailcli %s"; exit 0; fi\necho mailcli-fixture\n' "${MAILCLI_TEST_SOURCE_VERSION}" >"${dest}"
else
  printf '#!/bin/sh\necho mailcli-fixture\n' >"${dest}"
fi
chmod 0755 "${dest}"
printf 'Installed %s\n' "${dest}"
EOF
git init --quiet --bare -b main "${VERIFIER_TEST}/fixture.git"
BLOB_SHA="$(git --git-dir="${VERIFIER_TEST}/fixture.git" hash-object -w "${VERIFIER_TEST}/fixture-install-local.sh")"
BUILD_TREE="$(printf '100755 blob %s\tinstall-local.sh\n' "${BLOB_SHA}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
SCRIPTS_TREE="$(printf '040000 tree %s\tbuild\n' "${BUILD_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
ROOT_TREE="$(printf '040000 tree %s\tscripts\n' "${SCRIPTS_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
FIXTURE_COMMIT="$(GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com \
  git --git-dir="${VERIFIER_TEST}/fixture.git" commit-tree "${ROOT_TREE}" -m "Fixture source commit")"
git --git-dir="${VERIFIER_TEST}/fixture.git" update-ref "refs/tags/v${VERSION}" "${FIXTURE_COMMIT}"
# main moves past the release tag; the source fallback must still build the tag.
printf '#!/bin/sh\nprintf "built unreleased main\\n" >&2\nexit 1\n' >"${VERIFIER_TEST}/main-install-local.sh"
MAIN_BLOB="$(git --git-dir="${VERIFIER_TEST}/fixture.git" hash-object -w "${VERIFIER_TEST}/main-install-local.sh")"
MAIN_BUILD_TREE="$(printf '100755 blob %s\tinstall-local.sh\n' "${MAIN_BLOB}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
MAIN_SCRIPTS_TREE="$(printf '040000 tree %s\tbuild\n' "${MAIN_BUILD_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
MAIN_ROOT_TREE="$(printf '040000 tree %s\tscripts\n' "${MAIN_SCRIPTS_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
MAIN_COMMIT="$(GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com \
  git --git-dir="${VERIFIER_TEST}/fixture.git" commit-tree "${MAIN_ROOT_TREE}" -p "${FIXTURE_COMMIT}" -m "Unreleased main commit")"
git --git-dir="${VERIFIER_TEST}/fixture.git" update-ref refs/heads/main "${MAIN_COMMIT}"
# A repository whose main holds the release commit but has no release tag.
git clone --quiet --bare --no-tags "${VERIFIER_TEST}/fixture.git" "${VERIFIER_TEST}/untagged.git"
git --git-dir="${VERIFIER_TEST}/untagged.git" update-ref refs/heads/main "${FIXTURE_COMMIT}"

# Helper to build a controlled PATH containing selected source tools + recording git stub.
make_verifier_path() {
  local dir="$1"
  shift
  rm -rf "${dir}"
  mkdir -m 0700 "${dir}"
  cp -a "${VERIFIER_TEST}/minpath/." "${dir}/"
  local real_git
  real_git="$(command -v git)"
  for tool in "$@"; do
    case "${tool}" in
      git)
        cat >"${dir}/git" <<EOF
#!/bin/sh
set -eu
printf 'called %s\n' "\$*" >>"\${TEST_GIT_LOG}"
# Pass every argument through and serve the GitHub repository from the
# local fixture (TEST_GIT_REMOTE selects another one).
for arg do
  shift
  case "\$arg" in
    https://github.com/Christopher-Schulze/MailCLI.git) set -- "\$@" "file://\${TEST_GIT_REMOTE:-${VERIFIER_TEST}/fixture.git}" ;;
    *) set -- "\$@" "\$arg" ;;
  esac
done
exec "${real_git}" "\$@"
EOF
        chmod 0755 "${dir}/git"
        ;;
      cc)
        for ctool in cc gcc clang ld as ar; do
          if resolved="$(command -v "${ctool}" 2>/dev/null)"; then
            ln -sf "${resolved}" "${dir}/${ctool}"
          fi
        done
        ;;
      *)
        if resolved="$(command -v "${tool}" 2>/dev/null)"; then
          ln -sf "${resolved}" "${dir}/${tool}"
        fi
        ;;
    esac
  done
}

# Negative preflight cases: every single missing tool, multiple missing tools,
# CGO_ENABLED=0, broken CC, and shell-metacharacter CC must fail BEFORE git clone.
run_preflight_negative() {
  local label="$1"
  local path_dir="$2"
  local want_text="$3"
  shift 3
  local git_log="${VERIFIER_TEST}/git-${label}.log"
  local out_log="${VERIFIER_TEST}/out-${label}.log"
  local home_dir="${VERIFIER_TEST}/home-${label}"
  rm -f "${git_log}" "${out_log}"
  mkdir -m 0700 "${home_dir}"
  if env -i HOME="${home_dir}" PATH="${path_dir}" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
    TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" TEST_GIT_LOG="${git_log}" \
    "$@" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${out_log}" 2>&1; then
    printf 'Preflight negative case unexpectedly succeeded: %s\n' "${label}" >&2
    cat "${out_log}" >&2
    exit 1
  fi
  test ! -e "${git_log}"
  grep -Fq -- "${want_text}" "${out_log}"
  [[ -z "$(find "${home_dir}" -mindepth 1 -print -quit)" ]]
}

make_verifier_path "${VERIFIER_TEST}/p-nogit" bash go file cc
run_preflight_negative nogit "${VERIFIER_TEST}/p-nogit" 'missing or unavailable: git'

make_verifier_path "${VERIFIER_TEST}/p-nobash" git go file cc
run_preflight_negative nobash "${VERIFIER_TEST}/p-nobash" 'missing or unavailable: bash'

make_verifier_path "${VERIFIER_TEST}/p-nogo" git bash file cc
run_preflight_negative nogo "${VERIFIER_TEST}/p-nogo" 'missing or unavailable: go'

make_verifier_path "${VERIFIER_TEST}/p-nofile" git bash go cc
run_preflight_negative nofile "${VERIFIER_TEST}/p-nofile" 'missing or unavailable: file'

make_verifier_path "${VERIFIER_TEST}/p-all" git bash go file cc
run_preflight_negative nocc "${VERIFIER_TEST}/p-all" 'working native C compiler' CC=missing-cc-tool
run_preflight_negative nocgo "${VERIFIER_TEST}/p-all" 'native cgo' CGO_ENABLED=0
run_preflight_negative badcc-shell "${VERIFIER_TEST}/p-all" 'working native C compiler' CC="\$(touch ${VERIFIER_TEST}/cc-pwned)"
test ! -e "${VERIFIER_TEST}/cc-pwned"

make_verifier_path "${VERIFIER_TEST}/p-none"
run_preflight_negative multi "${VERIFIER_TEST}/p-none" 'git, bash, file, go, native C compiler'

# --binary-only refuses the source route before any preflight or clone, with
# every source tool available; JSON mode reports the verification code.
mkdir -m 0700 "${VERIFIER_TEST}/home-binary-only"
BINARY_ONLY_STATUS=0
env -i HOME="${VERIFIER_TEST}/home-binary-only" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" TEST_GIT_LOG="${VERIFIER_TEST}/git-binary-only.log" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --binary-only \
  >"${VERIFIER_TEST}/out-binary-only.log" 2>&1 || BINARY_ONLY_STATUS=$?
[[ "${BINARY_ONLY_STATUS}" == 1 ]]
grep -Fq 'The signed manifest does not list the native archive (--binary-only)' "${VERIFIER_TEST}/out-binary-only.log"
if grep -Fq 'source build prerequisites' "${VERIFIER_TEST}/out-binary-only.log"; then exit 1; fi
test ! -e "${VERIFIER_TEST}/git-binary-only.log"
[[ -z "$(find "${VERIFIER_TEST}/home-binary-only" -mindepth 1 -print -quit)" ]]
BINARY_ONLY_STATUS=0
env -i HOME="${VERIFIER_TEST}/home-binary-only" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" TEST_GIT_LOG="${VERIFIER_TEST}/git-binary-only.log" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --binary-only --json \
  >"${VERIFIER_TEST}/json-binary-only.out" 2>"${VERIFIER_TEST}/json-binary-only.err" || BINARY_ONLY_STATUS=$?
[[ "${BINARY_ONLY_STATUS}" == 1 ]]
test ! -s "${VERIFIER_TEST}/json-binary-only.err"
jq -e '.ok == false and .error.code == "verification_failed" and (.error.message | contains("--binary-only"))' \
  "${VERIFIER_TEST}/json-binary-only.out" >/dev/null
test ! -e "${VERIFIER_TEST}/git-binary-only.log"

# Legitimate CC wrapper and quoted executable path with spaces pass preflight and install.
cat >"${VERIFIER_TEST}/cc-wrapper" <<'EOF'
#!/bin/sh
printf 'wrapped\n' >>"${TEST_CC_LOG}"
exec "$@"
EOF
chmod 0755 "${VERIFIER_TEST}/cc-wrapper"
mkdir -m 0700 "${VERIFIER_TEST}/dir with space"
REAL_CC="$(command -v cc)"
cat >"${VERIFIER_TEST}/dir with space/my cc" <<EOF
#!/bin/sh
printf 'quoted\n' >>"\${TEST_CC_LOG}"
exec "${REAL_CC}" "\$@"
EOF
chmod 0755 "${VERIFIER_TEST}/dir with space/my cc"

mkdir -m 0700 "${VERIFIER_TEST}/home-wrapper" "${VERIFIER_TEST}/home-quoted"
env -i HOME="${VERIFIER_TEST}/home-wrapper" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_TEST}/git-wrapper.log" TEST_CC_LOG="${VERIFIER_TEST}/cc-wrapper.log" \
  CC="${VERIFIER_TEST}/cc-wrapper ${REAL_CC}" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-wrapper.log" 2>&1
test -s "${VERIFIER_TEST}/cc-wrapper.log"
grep -Fq "Building source commit ${FIXTURE_COMMIT} (release tag v${VERSION} has no signed Linux ${ARCH} archive)." "${VERIFIER_TEST}/out-wrapper.log"
grep -Fq "Installed MailCLI from source commit ${FIXTURE_COMMIT} (release tag v${VERSION} via GitHub HTTPS; not authenticated by the release signature)." "${VERIFIER_TEST}/out-wrapper.log"
grep -Fq -- "--branch v${VERSION} " "${VERIFIER_TEST}/git-wrapper.log"
if grep -Fq 'built unreleased main' "${VERIFIER_TEST}/out-wrapper.log"; then exit 1; fi
test -x "${VERIFIER_TEST}/home-wrapper/.local/bin/mailcli"

# A release without its tag in the repository aborts before any build and
# never falls back to main.
mkdir -m 0700 "${VERIFIER_TEST}/home-untagged"
UNTAGGED_STATUS=0
env -i HOME="${VERIFIER_TEST}/home-untagged" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_TEST}/git-untagged.log" TEST_GIT_REMOTE="${VERIFIER_TEST}/untagged.git" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-untagged.log" 2>&1 || UNTAGGED_STATUS=$?
test "${UNTAGGED_STATUS}" = 1
grep -Fq "Could not clone the MailCLI release tag v${VERSION} over GitHub HTTPS" "${VERIFIER_TEST}/out-untagged.log"
test "$(grep -c ' clone ' "${VERIFIER_TEST}/git-untagged.log")" = 1
test ! -e "${VERIFIER_TEST}/home-untagged/.local/bin/mailcli"

# A release version with shell metacharacters is refused before git runs.
mkdir -m 0700 "${VERIFIER_TEST}/home-metachar"
METACHAR_STATUS=0
env -i HOME="${VERIFIER_TEST}/home-metachar" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION};touch\${IFS}${VERIFIER_TEST}/metachar-ran" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_TEST}/git-metachar.log" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-metachar.log" 2>&1 || METACHAR_STATUS=$?
test "${METACHAR_STATUS}" = 1
grep -Fq 'Latest release did not resolve to a valid MailCLI version' "${VERIFIER_TEST}/out-metachar.log"
test ! -e "${VERIFIER_TEST}/git-metachar.log"
test ! -e "${VERIFIER_TEST}/metachar-ran"
test ! -e "${VERIFIER_TEST}/home-metachar/.local/bin/mailcli"

env -i HOME="${VERIFIER_TEST}/home-quoted" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_TEST}/git-quoted.log" TEST_CC_LOG="${VERIFIER_TEST}/cc-quoted.log" \
  CC="\"${VERIFIER_TEST}/dir with space/my cc\"" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-quoted.log" 2>&1
test -s "${VERIFIER_TEST}/cc-quoted.log"
grep -Fq "Installed MailCLI from source commit ${FIXTURE_COMMIT}" "${VERIFIER_TEST}/out-quoted.log"

# Failed source build or occupied destination must NEVER report installed commit.
mkdir -m 0700 "${VERIFIER_TEST}/home-failbuild"
if env -i HOME="${VERIFIER_TEST}/home-failbuild" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_TEST}/git-failbuild.log" MAILCLI_TEST_FAIL_INSTALL=1 \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-failbuild.log" 2>&1; then
  printf 'Failed source build unexpectedly succeeded\n' >&2
  exit 1
fi
if grep -Fq "Installed MailCLI from source commit" "${VERIFIER_TEST}/out-failbuild.log"; then
  printf 'Failed source build falsely reported commit installation\n' >&2
  exit 1
fi

# Bad manifest, bad signature, bad advertised archive, and download failure must NEVER invoke git.
printf 'not-a-valid-manifest-line\n' >"${VERIFIER_TEST}/latest-bad-manifest/SHA256SUMS"
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${VERIFIER_TEST}/latest-bad-manifest/SHA256SUMS" \
  --output "${VERIFIER_TEST}/latest-bad-manifest/SHA256SUMS.sig"
cp "${WORK}/assets/SHA256SUMS" "${VERIFIER_TEST}/latest-bad-sig/"
printf 'invalid-sig\n' >"${VERIFIER_TEST}/latest-bad-sig/SHA256SUMS.sig"
cp "${WORK}/assets/SHA256SUMS" "${WORK}/assets/SHA256SUMS.sig" "${VERIFIER_TEST}/latest-bad-archive/"
printf 'corrupt archive\n' >"${VERIFIER_TEST}/latest-bad-archive/${PACKAGE_NAME}.tar.gz"
cp "${WORK}/assets/SHA256SUMS" "${WORK}/assets/SHA256SUMS.sig" "${VERIFIER_TEST}/latest-dl-fail/"

for bad_case in latest-bad-manifest latest-bad-sig latest-bad-archive latest-dl-fail; do
  git_log="${VERIFIER_TEST}/git-${bad_case}.log"
  home_dir="${VERIFIER_TEST}/home-${bad_case}"
  rm -f "${git_log}"
  mkdir -m 0700 "${home_dir}"
  if env -i HOME="${home_dir}" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
    TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/${bad_case}" TEST_GIT_LOG="${git_log}" \
    sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest >"${VERIFIER_TEST}/out-${bad_case}.log" 2>&1; then
    printf 'Terminal verification failure unexpectedly succeeded: %s\n' "${bad_case}" >&2
    exit 1
  fi
  test ! -e "${git_log}"
  [[ -z "$(find "${home_dir}" -mindepth 1 -print -quit)" ]]
done

# TASK 827: Verify POSIX step UI (PTY, NO_COLOR, TERM=dumb, redirected, whole-second
# sleep fallback, spinner reaping on failure/cancellation), --json envelope & exit
# codes, verification-before-execution, legacy package compatibility, and BusyBox.
VERIFIER_827="${WORK}/verifier-827"
mkdir -m 0700 "${VERIFIER_827}" "${VERIFIER_827}/path-sleep" "${VERIFIER_827}/path-int-sleep" \
  "${VERIFIER_827}/path-no-openssl" "${VERIFIER_827}/path-slow-curl"
cp -a "${VERIFIER_TEST}/minpath/." "${VERIFIER_827}/path-sleep/"
ln -sf "$(command -v sleep)" "${VERIFIER_827}/path-sleep/sleep"

cp -a "${VERIFIER_TEST}/minpath/." "${VERIFIER_827}/path-int-sleep/"
cat >"${VERIFIER_827}/path-int-sleep/sleep" <<'EOF'
#!/bin/sh
case "${1:-}" in
  ''|*[!0-9]*) printf 'sleep: invalid time interval: %s\n' "${1:-}" >&2; exit 1 ;;
esac
exit 0
EOF
chmod 0755 "${VERIFIER_827}/path-int-sleep/sleep"

cp -a "${VERIFIER_827}/path-sleep/." "${VERIFIER_827}/path-no-openssl/"
rm -f "${VERIFIER_827}/path-no-openssl/openssl"

cp -a "${VERIFIER_827}/path-sleep/." "${VERIFIER_827}/path-slow-curl/"
cat >"${VERIFIER_827}/path-slow-curl/curl" <<'EOF'
#!/bin/sh
set -eu
is_head=0
url=''
for arg in "$@"; do
  case "$arg" in
    --head) is_head=1 ;;
    https://*) url="$arg" ;;
  esac
done
if [ "${TEST_CURL_SLEEP:-0}" != 0 ]; then
  sleep "${TEST_CURL_SLEEP}"
fi
if [ "$is_head" -eq 1 ]; then
  printf '%s' "https://github.com/Christopher-Schulze/MailCLI/releases/tag/v${TEST_RELEASE_VERSION}"
  exit 0
fi
asset="${url##*/}"
[ -f "${TEST_ASSET_DIR}/${asset}" ] || exit 22
cat "${TEST_ASSET_DIR}/${asset}"
EOF
chmod 0755 "${VERIFIER_827}/path-slow-curl/curl"

# Redirected stdout produces plain step lines (no ANSI escapes or carriage returns).
mkdir -m 0700 "${VERIFIER_827}/home-piped"
env -i HOME="${VERIFIER_827}/home-piped" PATH="${VERIFIER_827}/path-sleep" TERM=xterm-256color \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/piped.out" 2>"${VERIFIER_827}/piped.err"
cmp "${BIN}" "${VERIFIER_827}/home-piped/.local/bin/mailcli"
grep -Fq "Verifying release manifest for v${VERSION} (${ARCH})..." "${VERIFIER_827}/piped.out"
grep -Fq "Validating native executable for v${VERSION} (${ARCH})..." "${VERIFIER_827}/piped.out"
grep -Fq "Installing mailcli ${VERSION} (${ARCH})..." "${VERIFIER_827}/piped.out"
grep -Fq "Installed mailcli ${VERSION} (${ARCH}) at ${VERIFIER_827}/home-piped/.local/bin/mailcli." "${VERIFIER_827}/piped.out"
python3 -c '
import sys
data = open(sys.argv[1], "rb").read()
assert b"\x1b" not in data, f"unexpected ANSI escape in piped output: {data!r}"
assert b"\r" not in data, f"unexpected CR in piped output: {data!r}"
' "${VERIFIER_827}/piped.out"

# PTY helper for step rendering, cancellation and dependency approval.
cat >"${VERIFIER_827}/run-pty.py" <<'EOF'
import errno, fcntl, os, pty, select, signal, subprocess, sys, termios, time

mode = sys.argv[1]
out_path = sys.argv[2]
cmd = sys.argv[3:]
master, slave = pty.openpty()
def acquire_terminal():
    fcntl.ioctl(0, termios.TIOCSCTTY, 0)

proc = subprocess.Popen(
    cmd,
    stdin=slave,
    stdout=slave,
    stderr=slave,
    start_new_session=True,
    close_fds=True,
    preexec_fn=acquire_terminal if mode.startswith("dependency-") else None,
)
os.close(slave)
buf = bytearray()
sent_sigint = False
answer = {"dependency-yes": b"yes\n", "dependency-no": b"n\n",
          "dependency-empty": b"\n", "dependency-eof": b"\x04"}.get(mode)
deadline = time.monotonic() + 30.0
while True:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError as exc:
            if exc.errno == errno.EIO:
                chunk = b""
            else:
                raise
        if chunk:
            buf.extend(chunk)
            if answer is not None and b"Install OpenSSL 3 and continue? [y/N]" in buf:
                os.write(master, answer)
                answer = None
            if mode == "cancel" and not sent_sigint and ("⠋".encode("utf-8") in buf or b"Checking latest MailCLI release" in buf):
                os.killpg(proc.pid, signal.SIGINT)
                sent_sigint = True
        else:
            break
    if proc.poll() is not None:
        while True:
            r2, _, _ = select.select([master], [], [], 0.05)
            if not r2:
                break
            try:
                chunk = os.read(master, 4096)
            except OSError:
                break
            if not chunk:
                break
            buf.extend(chunk)
        break
    if time.monotonic() > deadline:
        os.killpg(proc.pid, signal.SIGKILL)
        raise SystemExit("PTY test timed out")
os.close(master)
rc = proc.wait()
# Verify no process remains alive in the installer's process group (spinner + sleep reaped).
reaped = False
for _ in range(40):
    try:
        os.killpg(proc.pid, 0)
        time.sleep(0.02)
    except ProcessLookupError:
        reaped = True
        break
assert reaped, f"orphan process remained in installer process group {proc.pid}"
with open(out_path, "wb") as f:
    f.write(buf)
sys.exit(rc)
EOF

# PTY colored animated output.
PYTHON3_BIN="$(command -v python3)"
mkdir -m 0700 "${VERIFIER_827}/home-pty-color"
env -i HOME="${VERIFIER_827}/home-pty-color" PATH="${VERIFIER_827}/path-sleep" TERM=xterm-256color \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" normal "${VERIFIER_827}/pty-color.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
cmp "${BIN}" "${VERIFIER_827}/home-pty-color/.local/bin/mailcli"
python3 -c '
import sys
text = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
assert "\x1b[32m✓\x1b[0m" in text, f"missing green checkmark: {text!r}"
assert "Verified Ed25519 release manifest" in text, f"missing manifest step: {text!r}"
assert "Validated mailcli" in text, f"missing validate step: {text!r}"
assert "Installed mailcli" in text, f"missing install summary: {text!r}"
' "${VERIFIER_827}/pty-color.out"

# PTY with NO_COLOR=1 keeps checkmarks and omits ANSI colors.
mkdir -m 0700 "${VERIFIER_827}/home-pty-nocolor"
env -i HOME="${VERIFIER_827}/home-pty-nocolor" PATH="${VERIFIER_827}/path-sleep" TERM=xterm-256color NO_COLOR=1 \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" normal "${VERIFIER_827}/pty-nocolor.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
cmp "${BIN}" "${VERIFIER_827}/home-pty-nocolor/.local/bin/mailcli"
python3 -c '
import sys
text = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
assert "✓" in text, f"missing checkmark: {text!r}"
assert "\x1b[3" not in text, f"unexpected ANSI color with NO_COLOR=1: {text!r}"
' "${VERIFIER_827}/pty-nocolor.out"

# PTY with TERM=dumb degrades to plain step lines without ANSI escapes.
mkdir -m 0700 "${VERIFIER_827}/home-pty-dumb"
env -i HOME="${VERIFIER_827}/home-pty-dumb" PATH="${VERIFIER_827}/path-sleep" TERM=dumb \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" normal "${VERIFIER_827}/pty-dumb.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
cmp "${BIN}" "${VERIFIER_827}/home-pty-dumb/.local/bin/mailcli"
python3 -c '
import sys
text = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
assert "Verifying release manifest" in text and "\x1b[" not in text, f"unexpected ANSI with TERM=dumb: {text!r}"
' "${VERIFIER_827}/pty-dumb.out"

# PTY with whole-second-only sleep stub degrades cleanly under set -eu without failing.
mkdir -m 0700 "${VERIFIER_827}/home-pty-intsleep"
env -i HOME="${VERIFIER_827}/home-pty-intsleep" PATH="${VERIFIER_827}/path-int-sleep" TERM=xterm-256color \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" normal "${VERIFIER_827}/pty-intsleep.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz"
cmp "${BIN}" "${VERIFIER_827}/home-pty-intsleep/.local/bin/mailcli"
python3 -c '
import sys
text = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
assert "Verifying release manifest" in text and "\x1b[" not in text, f"unexpected ANSI with int-only sleep: {text!r}"
assert "invalid time interval" not in text, f"sleep probe stderr leaked: {text!r}"
' "${VERIFIER_827}/pty-intsleep.out"

# PTY failure reaps spinner cleanly before printing failure mark and diagnostic.
mkdir -m 0700 "${VERIFIER_827}/home-pty-fail"
PTY_FAIL_STATUS=0
env -i HOME="${VERIFIER_827}/home-pty-fail" PATH="${VERIFIER_827}/path-slow-curl" TERM=xterm-256color \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-bad-sig" TEST_CURL_SLEEP=0.25 \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" normal "${VERIFIER_827}/pty-fail.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest || PTY_FAIL_STATUS=$?
[[ "${PTY_FAIL_STATUS}" == 1 ]]
[[ -z "$(find "${VERIFIER_827}/home-pty-fail" -mindepth 1 -print -quit)" ]]
python3 -c '
import sys
text = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
assert "✗" in text and "Invalid base64 release signature" in text, f"missing failure mark/diagnostic: {text!r}"
assert text.index("✗") < text.index("Invalid base64 release signature"), f"diagnostic preceded failure mark: {text!r}"
' "${VERIFIER_827}/pty-fail.out"

# PTY SIGINT cancellation reaps spinner and leaves destination untouched.
mkdir -m 0700 "${VERIFIER_827}/home-pty-cancel"
PTY_CANCEL_STATUS=0
env -i HOME="${VERIFIER_827}/home-pty-cancel" PATH="${VERIFIER_827}/path-slow-curl" TERM=xterm-256color \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-signed" TEST_CURL_SLEEP=5 \
  "${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" cancel "${VERIFIER_827}/pty-cancel.out" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest || PTY_CANCEL_STATUS=$?
[[ "${PTY_CANCEL_STATUS}" -ne 0 ]]
[[ -z "$(find "${VERIFIER_827}/home-pty-cancel" -mindepth 1 -print -quit)" ]]

# JSON mode: package success (binary only, --with-skill, --skill-only).
mkdir -m 0700 "${VERIFIER_827}/home-json-bin" "${VERIFIER_827}/home-json-skill" "${VERIFIER_827}/home-json-skillonly"
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --no-skill \
  >"${VERIFIER_827}/json-bin.out" 2>"${VERIFIER_827}/json-bin.err"
test ! -s "${VERIFIER_827}/json-bin.err"
jq -e --arg arch "${ARCH}" --arg version "${VERSION}" --arg bin "${VERIFIER_827}/home-json-bin/.local/bin/mailcli" \
  '.schema_version == 1 and .command == "install" and .ok == true and .error == null and
   .data.arch == $arch and .data.route == "package" and .data.release_version == $version and
   .data.version == $version and .data.binary_path == $bin and
   (.data | has("source_commit") | not) and (.data | has("skill_path") | not) and .data.skill_status == "not_installed"' \
  "${VERIFIER_827}/json-bin.out"
cmp "${BIN}" "${VERIFIER_827}/home-json-bin/.local/bin/mailcli"
test ! -e "${VERIFIER_827}/home-json-bin/.agents"
OPT_OUT_BINARY="${VERIFIER_827}/home-json-bin/.local/bin/mailcli"
OPT_OUT_KEY="$(printf '%s' "${OPT_OUT_BINARY}" | sha256sum)"
OPT_OUT_RECEIPT="${VERIFIER_827}/home-json-bin/.local/state/mailcli/linux-update-skill-${OPT_OUT_KEY%% *}"
grep -Fxq opt_out "${OPT_OUT_RECEIPT}"
OPT_OUT_STAT="$(stat -c '%d:%i' "${OPT_OUT_BINARY}")"
HOME="${VERIFIER_827}/home-json-bin" sh "${PACKAGE}/install.sh" --skill-only
grep -Fxq managed "${OPT_OUT_RECEIPT}"
test "$(stat -c '%d:%i' "${OPT_OUT_BINARY}")" == "${OPT_OUT_STAT}"
cmp "${BIN}" "${OPT_OUT_BINARY}"
diff -qr "${PACKAGE}/skills/mailcli" "${VERIFIER_827}/home-json-bin/.agents/skills/mailcli"

mkdir -m 0700 "${VERIFIER_827}/home-conflicting-options" "${VERIFIER_827}/home-racing-prefixes"
for first in --no-skill --with-skill; do
  second=--no-skill
  [[ "${first}" != --no-skill ]] || second=--with-skill
  CONFLICT=0
  HOME="${VERIFIER_827}/home-conflicting-options" sh "${PACKAGE}/install.sh" "${first}" "${second}" || CONFLICT=$?
  test "${CONFLICT}" == 2
done
[[ -z "$(find "${VERIFIER_827}/home-conflicting-options" -mindepth 1 -print -quit)" ]]

RACE_HOME="${VERIFIER_827}/home-racing-prefixes"
mkdir -m 0700 "${RACE_HOME}/a" "${RACE_HOME}/b" "${RACE_HOME}/.agents" "${RACE_HOME}/.agents/skills" \
  "${RACE_HOME}/.local" "${RACE_HOME}/.local/state" "${RACE_HOME}/.local/state/mailcli"
HOME="${RACE_HOME}" sh "${PACKAGE}/install.sh" --prefix "${RACE_HOME}/a" >"${VERIFIER_827}/race-a.log" 2>&1 &
RACE_A=$!
HOME="${RACE_HOME}" sh "${PACKAGE}/install.sh" --prefix "${RACE_HOME}/b" >"${VERIFIER_827}/race-b.log" 2>&1 &
RACE_B=$!
RACE_A_STATUS=0
RACE_B_STATUS=0
wait "${RACE_A}" || RACE_A_STATUS=$?
wait "${RACE_B}" || RACE_B_STATUS=$?
if [[ "${RACE_A_STATUS}" == 0 && "${RACE_B_STATUS}" == 1 ]]; then
  RACE_WINNER=a
  RACE_LOSER=b
elif [[ "${RACE_A_STATUS}" == 1 && "${RACE_B_STATUS}" == 0 ]]; then
  RACE_WINNER=b
  RACE_LOSER=a
else
  cat "${VERIFIER_827}/race-a.log" "${VERIFIER_827}/race-b.log" >&2
  printf 'Expected exactly one successful owner of the default skill path\n' >&2
  exit 1
fi
cmp "${BIN}" "${RACE_HOME}/${RACE_WINNER}/bin/mailcli"
test ! -e "${RACE_HOME}/${RACE_LOSER}/bin/mailcli"
diff -qr "${PACKAGE}/skills/mailcli" "${RACE_HOME}/.agents/skills/mailcli"
mv "${RACE_HOME}/.agents/skills/mailcli" "${RACE_HOME}/removed-skill"
if HOME="${RACE_HOME}" sh "${PACKAGE}/install.sh" --prefix "${RACE_HOME}/${RACE_LOSER}"; then
  printf 'A second prefix claimed the removed skill path of the first installation\n' >&2
  exit 1
fi
test ! -e "${RACE_HOME}/${RACE_LOSER}/bin/mailcli"

# A deleted installation leaves its receipt and owner claim. They never block a
# new installation, and whatever still exists stays untouched.
deleted_run() {
  DELETED_STATUS=0
  env -i HOME="${DELETED_HOME}" PATH="${DELETED_PATH}" \
    sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" "$@" \
    >"${DELETED_HOME}.out" 2>"${DELETED_HOME}.err" || DELETED_STATUS=$?
}
deleted_setup() {
  DELETED_HOME="${VERIFIER_827}/home-deleted-$1"
  DELETED_PATH="${VERIFIER_827}/path-sleep"
  DELETED_BIN="${DELETED_HOME}/.local/bin/mailcli"
  DELETED_SKILL="${DELETED_HOME}/.agents/skills/mailcli"
  DELETED_STATE="${DELETED_HOME}/.local/state/mailcli"
  local bin_key skill_key
  bin_key="$(printf '%s' "${DELETED_BIN}" | sha256sum)"
  skill_key="$(printf '%s' "${DELETED_SKILL}" | sha256sum)"
  DELETED_RECEIPT="${DELETED_STATE}/linux-update-skill-${bin_key%% *}"
  DELETED_CLAIM="${DELETED_STATE}/linux-update-skill-owner-${skill_key%% *}"
  shift
  mkdir -m 0700 "${DELETED_HOME}"
  deleted_run "$@"
  test "${DELETED_STATUS}" == 0
  printf 'draft\n' >"${DELETED_STATE}/kept-draft"
}
deleted_snapshot() {
  find "${DELETED_HOME}" -printf '%i %m %s %P\n' | LC_ALL=C sort
}
# deleted_installed BINARY RECEIPTS CLAIMS expects a complete installation.
deleted_installed() {
  jq -e --arg bin "$1" '.ok == true and .data.binary_path == $bin' "${DELETED_HOME}.out" >/dev/null
  test "${DELETED_STATUS}" == 0
  cmp "${BIN}" "$1"
  [[ "$3" == 0 ]] || diff -qr "${PACKAGE}/skills/mailcli" "${DELETED_SKILL}"
  test "$(find "${DELETED_STATE}" -type f -name 'linux-update-skill-*' | wc -l)" == "$2"
  test "$(find "${DELETED_STATE}" -type d -name 'linux-update-skill-owner-*' | wc -l)" == "$3"
  grep -Fxq draft "${DELETED_STATE}/kept-draft"
  test -z "$(find "${DELETED_HOME}" -name '.mailcli-*')"
}
# deleted_refused TEXT ARGS... expects the one-line reason and no change.
deleted_refused() {
  local before text="$1"
  shift
  before="$(deleted_snapshot)"
  deleted_run "$@"
  test "${DELETED_STATUS}" != 0
  jq -e --arg text "${text}" '.ok == false and (.error.message | contains($text))' "${DELETED_HOME}.out" >/dev/null
  diff <(printf '%s\n' "${before}") <(deleted_snapshot)
}

deleted_setup both
rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
deleted_run
deleted_installed "${DELETED_BIN}" 1 1
rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
deleted_run --prefix "${DELETED_HOME}/other"
deleted_installed "${DELETED_HOME}/other/bin/mailcli" 1 1
rm -r "${DELETED_HOME}/other/bin/mailcli" "${DELETED_SKILL}"
deleted_run --no-skill --prefix "${DELETED_HOME}/other"
deleted_installed "${DELETED_HOME}/other/bin/mailcli" 1 0

deleted_setup without-skill --no-skill
rm "${DELETED_BIN}"
deleted_run --no-skill
deleted_installed "${DELETED_BIN}" 1 0
rm "${DELETED_BIN}"
deleted_run
deleted_installed "${DELETED_BIN}" 1 1

deleted_setup without-skill-then-skill-only --no-skill
rm "${DELETED_BIN}"
deleted_run --skill-only
test "${DELETED_STATUS}" == 0
diff -qr "${PACKAGE}/skills/mailcli" "${DELETED_SKILL}"
grep -Fxq managed "${DELETED_RECEIPT}"

deleted_setup binary
rm "${DELETED_BIN}"
for option in --with-skill --no-skill --skill-only; do
  deleted_refused "MailCLI is missing at ${DELETED_BIN}, but its skill ${DELETED_SKILL} is still there; delete or move the skill, then run the installer again; accounts, mail and drafts stay" "${option}"
done
rm -r "${DELETED_SKILL}"
deleted_run
deleted_installed "${DELETED_BIN}" 1 1

deleted_setup skill
rm -r "${DELETED_SKILL}"
for option in --with-skill --skill-only; do
  deleted_refused "MailCLI is installed at ${DELETED_BIN}, but its skill ${DELETED_SKILL} is missing; delete ${DELETED_BIN} and run the installer again; accounts, mail and drafts stay" "${option}"
done
deleted_run --no-skill
jq -e '.ok == true and .data.install_status == "already_installed"' "${DELETED_HOME}.out" >/dev/null
rm "${DELETED_BIN}"
deleted_run
deleted_installed "${DELETED_BIN}" 1 1

# An open skill update keeps the receipt in use.
deleted_setup pending
rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
mkdir -m 0700 "${DELETED_RECEIPT}-pending"
deleted_refused "requires recovery; preserving ${DELETED_RECEIPT}-pending"
deleted_refused "Another MailCLI installation already manages ${DELETED_SKILL} (receipt ${DELETED_RECEIPT})" --prefix "${DELETED_HOME}/other"

# A second installation keeps its binary and receipt, and one that still has
# its binary keeps the skill path.
deleted_setup second
deleted_run --no-skill --prefix "${DELETED_HOME}/other"
deleted_installed "${DELETED_HOME}/other/bin/mailcli" 2 1
SECOND_KEY="$(printf '%s' "${DELETED_HOME}/other/bin/mailcli" | sha256sum)"
SECOND_STAT="$(stat -c '%i %Y' "${DELETED_HOME}/other/bin/mailcli" "${DELETED_STATE}/linux-update-skill-${SECOND_KEY%% *}")"
rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
deleted_run
deleted_installed "${DELETED_BIN}" 2 1
test "$(stat -c '%i %Y' "${DELETED_HOME}/other/bin/mailcli" "${DELETED_STATE}/linux-update-skill-${SECOND_KEY%% *}")" == "${SECOND_STAT}"
rm -r "${DELETED_SKILL}"
deleted_refused "Another MailCLI installation already manages ${DELETED_SKILL} (receipt ${DELETED_RECEIPT})" --prefix "${DELETED_HOME}/third"

# deleted_mv_shim NAME SOURCE ACTION runs ACTION right before the installer
# moves SOURCE away.
deleted_mv_shim() {
  DELETED_PATH="${VERIFIER_827}/path-deleted-$1"
  mkdir -m 0700 "${DELETED_PATH}"
  cp -a "${VERIFIER_827}/path-sleep/." "${DELETED_PATH}/"
  rm "${DELETED_PATH}/mv"
  # shellcheck disable=SC2016 # The stub expands its variables when it runs.
  printf '#!/bin/sh\nif [ "$3" = %s ]; then %s; fi\nexec %s "$@"\n' \
    "'$2'" "$3" "'$(readlink "${VERIFIER_827}/path-sleep/mv")'" >"${DELETED_PATH}/mv"
  chmod 0755 "${DELETED_PATH}/mv"
}

# A hard stop between discarding the claim and its receipt is repeatable.
deleted_setup stopped
rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
# shellcheck disable=SC2016 # The stub expands its variables when it runs.
deleted_mv_shim stopped "${DELETED_RECEIPT}" 'kill -9 "$PPID"; exit 1'
deleted_run
test "${DELETED_STATUS}" != 0
test ! -e "${DELETED_CLAIM}"
test -f "${DELETED_RECEIPT}"
DELETED_PATH="${VERIFIER_827}/path-sleep"
deleted_run
jq -e '.ok == true' "${DELETED_HOME}.out" >/dev/null
cmp "${BIN}" "${DELETED_BIN}"
diff -qr "${PACKAGE}/skills/mailcli" "${DELETED_SKILL}"
test -f "${DELETED_RECEIPT}"
test -f "${DELETED_CLAIM}/journal"

# What a parallel run publishes after this run judged the path goes back.
for replaced in claim receipt; do
  deleted_setup "replaced-${replaced}"
  rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
  if [[ "${replaced}" == claim ]]; then
    REPLACED="${DELETED_CLAIM}"
    REPLACED_FILE="${DELETED_CLAIM}/journal"
    deleted_mv_shim "replaced-${replaced}" "${REPLACED}" \
      "$(command -v mv) '${REPLACED}' '${DELETED_HOME}/earlier'; $(command -v mkdir) -m 0700 '${REPLACED}'; echo parallel >'${REPLACED_FILE}'"
  else
    REPLACED="${DELETED_RECEIPT}"
    REPLACED_FILE="${DELETED_RECEIPT}"
    deleted_mv_shim "replaced-${replaced}" "${REPLACED}" \
      "$(command -v mv) '${REPLACED}' '${DELETED_HOME}/earlier'; echo parallel >'${REPLACED_FILE}'"
  fi
  deleted_run
  test "${DELETED_STATUS}" != 0
  jq -e --arg text "Another MailCLI installation is running and just published ${REPLACED}; run the installer again after it has finished" \
    '.ok == false and (.error.message | contains($text))' "${DELETED_HOME}.out" >/dev/null
  grep -Fxq parallel "${REPLACED_FILE}"
  test ! -e "${DELETED_BIN}"
  test ! -e "${DELETED_SKILL}"
done

# A run reports only the receipt that it removed itself, not one that a
# parallel run removed first.
for removed in here elsewhere; do
  deleted_setup "removed-${removed}"
  rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
  [[ "${removed}" == here ]] ||
    deleted_mv_shim "removed-${removed}" "${DELETED_RECEIPT}" "$(command -v rm) '${DELETED_RECEIPT}'"
  env -i HOME="${DELETED_HOME}" PATH="${DELETED_PATH}" sh "${PACKAGE}/install.sh" \
    >"${DELETED_HOME}.out" 2>"${DELETED_HOME}.err"
  REMOVED_REPORTS="$(grep -Fxc "Removed the receipt ${DELETED_RECEIPT} of a deleted MailCLI installation" "${DELETED_HOME}.err" || true)"
  if [[ "${REMOVED_REPORTS}" != "$([[ "${removed}" == here ]] && echo 1 || echo 0)" ]]; then
    cat "${DELETED_HOME}.err" >&2
    printf 'Expected the removal report only for a receipt this run removed (%s)\n' "${removed}" >&2
    exit 1
  fi
  cmp "${BIN}" "${DELETED_BIN}"
  diff -qr "${PACKAGE}/skills/mailcli" "${DELETED_SKILL}"
  grep -Fxq managed "${DELETED_RECEIPT}"
  test -f "${DELETED_CLAIM}/journal"
  test -z "$(find "${DELETED_HOME}" -name '.mailcli-*')"
done

# Two simultaneous runs after a deletion leave exactly one installation.
for folder in same separate; do
  for round in 1 2 3 4 5; do
    deleted_setup "race-${folder}-${round}"
    rm -r "${DELETED_BIN}" "${DELETED_SKILL}"
    RACE_FIRST="${DELETED_HOME}/.local"
    RACE_SECOND="${DELETED_HOME}/.local"
    [[ "${folder}" == same ]] || RACE_SECOND="${DELETED_HOME}/other"
    HOME="${DELETED_HOME}" sh "${PACKAGE}/install.sh" --prefix "${RACE_FIRST}" >"${DELETED_HOME}.a" 2>&1 &
    RACE_A=$!
    HOME="${DELETED_HOME}" sh "${PACKAGE}/install.sh" --prefix "${RACE_SECOND}" >"${DELETED_HOME}.b" 2>&1 &
    RACE_B=$!
    RACE_A_STATUS=0
    RACE_B_STATUS=0
    wait "${RACE_A}" || RACE_A_STATUS=$?
    wait "${RACE_B}" || RACE_B_STATUS=$?
    # The later run of the same folder may already find the finished installation.
    if [[ "${RACE_A_STATUS}" == "${RACE_B_STATUS}" ]] &&
      ! { [[ "${folder}" == same && "${RACE_A_STATUS}" == 0 ]] && grep -Fq 'is already installed at' "${DELETED_HOME}.a" "${DELETED_HOME}.b"; }; then
      cat "${DELETED_HOME}.a" "${DELETED_HOME}.b" >&2
      printf 'Expected one installation after a deletion (%s folder)\n' "${folder}" >&2
      exit 1
    fi
    mapfile -t RACE_BINARIES < <(find "${DELETED_HOME}" -type f -path '*/bin/mailcli')
    test "${#RACE_BINARIES[@]}" == 1
    cmp "${BIN}" "${RACE_BINARIES[0]}"
    diff -qr "${PACKAGE}/skills/mailcli" "${DELETED_SKILL}"
    test "$(find "${DELETED_STATE}" -type f -name 'linux-update-skill-*' | wc -l)" == 1
    test -f "${DELETED_CLAIM}/journal"
    test -z "$(find "${DELETED_HOME}" -name '.mailcli-*')"
  done
done
printf 'deleted_installation=passed\n'

# Interrupted installation recovery covers all three hard-stop states through
# the public bootstrap: claim, claim plus skill, and claim plus skill plus
# binary. A PATH shim kills the installer with SIGKILL immediately before the
# next publication step, so its exit cleanup never runs; the rerun proves the
# leftovers against the claim's journal and completes the installation.
crash_install() {
  local home="$1" tool="$2" target="$3" path="$4" real
  shift 4
  rm -rf "${path}"
  mkdir -m 0700 "${path}"
  cp -a "${VERIFIER_827}/path-sleep/." "${path}/"
  real="$(readlink "${VERIFIER_827}/path-sleep/${tool}")"
  rm -f "${path}/${tool}"
  # shellcheck disable=SC2016 # The stub expands its variables when it runs.
  printf '#!/bin/sh\nfor last do :; done\nif [ "$last" = %s ]; then kill -9 "$PPID"; exit 1; fi\nexec %s "$@"\n' \
    "'${target}'" "'${real}'" >"${path}/${tool}"
  chmod 0755 "${path}/${tool}"
  env -i HOME="${home}" PATH="${path}" \
    sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" "$@" \
    >"${path}.out" 2>"${path}.err" && return 1
  jq -e '.ok == false' "${path}.out" >/dev/null
}
for crash_state in claim skill binary; do
  CRASH_HOME="${VERIFIER_827}/home-crash-${crash_state}"
  mkdir -m 0700 "${CRASH_HOME}"
  CRASH_SKILL="${CRASH_HOME}/.agents/skills/mailcli"
  CRASH_BIN="${CRASH_HOME}/.local/bin/mailcli"
  CRASH_STATE_DIR="${CRASH_HOME}/.local/state/mailcli"
  CRASH_SKILL_KEY="$(printf '%s' "${CRASH_SKILL}" | sha256sum)"
  CRASH_BIN_KEY="$(printf '%s' "${CRASH_BIN}" | sha256sum)"
  CRASH_CLAIM="${CRASH_STATE_DIR}/linux-update-skill-owner-${CRASH_SKILL_KEY%% *}"
  CRASH_RECEIPT="${CRASH_STATE_DIR}/linux-update-skill-${CRASH_BIN_KEY%% *}"
  case "${crash_state}" in
    claim) crash_install "${CRASH_HOME}" mv "${CRASH_SKILL}" "${VERIFIER_827}/path-crash-${crash_state}" ;;
    skill) crash_install "${CRASH_HOME}" ln "${CRASH_BIN}" "${VERIFIER_827}/path-crash-${crash_state}" ;;
    binary) crash_install "${CRASH_HOME}" ln "${CRASH_RECEIPT}" "${VERIFIER_827}/path-crash-${crash_state}" ;;
  esac
  test -f "${CRASH_CLAIM}/journal"
  test ! -e "${CRASH_RECEIPT}"
  case "${crash_state}" in
    claim) test ! -e "${CRASH_SKILL}"; test ! -e "${CRASH_BIN}" ;;
    skill) test -d "${CRASH_SKILL}"; test ! -e "${CRASH_BIN}" ;;
    binary) test -d "${CRASH_SKILL}"; test -f "${CRASH_BIN}" ;;
  esac
  env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
    sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
    >"${VERIFIER_827}/crash-${crash_state}.out" 2>"${VERIFIER_827}/crash-${crash_state}.err"
  jq -e '.ok == true' "${VERIFIER_827}/crash-${crash_state}.out" >/dev/null
  cmp "${BIN}" "${CRASH_BIN}"
  diff -qr "${PACKAGE}/skills/mailcli" "${CRASH_SKILL}"
  test -f "${CRASH_RECEIPT}"
  test -f "${CRASH_CLAIM}/journal"
  if [[ -n "$(find "${CRASH_HOME}" -name '.mailcli-*')" ]]; then
    printf 'crash_recovery_%s: staging leftovers remain after the rerun\n' "${crash_state}" >&2
    exit 1
  fi
  printf 'crash_recovery_%s=passed\n' "${crash_state}"
done

# A --skill-only attempt over an opt_out receipt killed before the receipt swap
# leaves the claim, the published skill and the unchanged opt_out receipt; the
# --skill-only rerun recovers and replaces the receipt.
CRASH_HOME="${VERIFIER_827}/home-crash-opt-out"
mkdir -m 0700 "${CRASH_HOME}"
CRASH_SKILL="${CRASH_HOME}/.agents/skills/mailcli"
CRASH_BIN="${CRASH_HOME}/.local/bin/mailcli"
CRASH_STATE_DIR="${CRASH_HOME}/.local/state/mailcli"
CRASH_SKILL_KEY="$(printf '%s' "${CRASH_SKILL}" | sha256sum)"
CRASH_BIN_KEY="$(printf '%s' "${CRASH_BIN}" | sha256sum)"
CRASH_CLAIM="${CRASH_STATE_DIR}/linux-update-skill-owner-${CRASH_SKILL_KEY%% *}"
CRASH_RECEIPT="${CRASH_STATE_DIR}/linux-update-skill-${CRASH_BIN_KEY%% *}"
env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --no-skill \
  >"${VERIFIER_827}/crash-opt-out-first.out" 2>"${VERIFIER_827}/crash-opt-out-first.err"
[[ "$(sed -n 2p "${CRASH_RECEIPT}")" == opt_out ]]
crash_install "${CRASH_HOME}" mv "${CRASH_RECEIPT}" "${VERIFIER_827}/path-crash-opt-out" --skill-only
test -f "${CRASH_CLAIM}/journal"
test -d "${CRASH_SKILL}"
[[ "$(sed -n 2p "${CRASH_RECEIPT}")" == opt_out ]]
env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --skill-only \
  >"${VERIFIER_827}/crash-opt-out.out" 2>"${VERIFIER_827}/crash-opt-out.err"
jq -e '.ok == true' "${VERIFIER_827}/crash-opt-out.out" >/dev/null
[[ "$(sed -n 2p "${CRASH_RECEIPT}")" == managed ]]
diff -qr "${PACKAGE}/skills/mailcli" "${CRASH_SKILL}"
cmp "${BIN}" "${CRASH_BIN}"
test -f "${CRASH_CLAIM}/journal"
if [[ -n "$(find "${CRASH_HOME}" -name '.mailcli-*')" ]]; then
  printf 'crash_recovery_opt_out: staging leftovers remain after the rerun\n' >&2
  exit 1
fi
printf 'crash_recovery_opt_out=passed\n'

# A --no-skill installation after a run with the skill was stopped before its
# binary is no leftover of that run: a run with the skill names --skill-only,
# --skill-only names what the stopped run left, and neither changes anything.
for crash_state in claim skill; do
  CRASH_HOME="${VERIFIER_827}/home-crash-later-${crash_state}"
  mkdir -m 0700 "${CRASH_HOME}"
  CRASH_SKILL="${CRASH_HOME}/.agents/skills/mailcli"
  CRASH_BIN="${CRASH_HOME}/.local/bin/mailcli"
  CRASH_SKILL_KEY="$(printf '%s' "${CRASH_SKILL}" | sha256sum)"
  CRASH_CLAIM="${CRASH_HOME}/.local/state/mailcli/linux-update-skill-owner-${CRASH_SKILL_KEY%% *}"
  case "${crash_state}" in
    claim) crash_install "${CRASH_HOME}" mv "${CRASH_SKILL}" "${VERIFIER_827}/path-crash-later-${crash_state}" ;;
    skill) crash_install "${CRASH_HOME}" ln "${CRASH_BIN}" "${VERIFIER_827}/path-crash-later-${crash_state}" ;;
  esac
  test -f "${CRASH_CLAIM}/journal"
  test ! -e "${CRASH_BIN}"
  env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
    sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --no-skill \
    >"${VERIFIER_827}/crash-later-${crash_state}.out" 2>"${VERIFIER_827}/crash-later-${crash_state}.err"
  jq -e '.ok == true' "${VERIFIER_827}/crash-later-${crash_state}.out" >/dev/null
  cmp "${BIN}" "${CRASH_BIN}"
  for crash_option in --with-skill --skill-only; do
    if [[ "${crash_option}" == --with-skill ]]; then
      CRASH_TEXT="is already installed at ${CRASH_BIN} without the skill; add the skill with --skill-only"
    elif [[ "${crash_state}" == claim ]]; then
      CRASH_TEXT="Another MailCLI installation already manages ${CRASH_SKILL} (claim ${CRASH_CLAIM})"
    else
      CRASH_TEXT="Skill destination is occupied or unsafe (${CRASH_SKILL})"
    fi
    CRASH_BEFORE="$(find "${CRASH_HOME}" -printf '%i %m %s %P\n' | LC_ALL=C sort)"
    CRASH_STATUS=0
    env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
      sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" "${crash_option}" \
      >"${VERIFIER_827}/crash-later-${crash_state}${crash_option}.out" 2>"${VERIFIER_827}/crash-later-${crash_state}${crash_option}.err" || CRASH_STATUS=$?
    if [[ "${CRASH_STATUS}" == 0 ]] || ! jq -e --arg text "${CRASH_TEXT}" '.ok == false and (.error.message | contains($text))' \
      "${VERIFIER_827}/crash-later-${crash_state}${crash_option}.out" >/dev/null; then
      cat "${VERIFIER_827}/crash-later-${crash_state}${crash_option}.out" >&2
      printf 'crash_recovery_later_no_skill_%s: expected %s to report: %s\n' "${crash_state}" "${crash_option}" "${CRASH_TEXT}" >&2
      exit 1
    fi
    diff <(printf '%s\n' "${CRASH_BEFORE}") <(find "${CRASH_HOME}" -printf '%i %m %s %P\n' | LC_ALL=C sort)
  done
  printf 'crash_recovery_later_no_skill_%s=passed\n' "${crash_state}"
done

# A leftover claim whose published skill was replaced is never touched: the
# rerun names the foreign object and preserves it and the claim.
CRASH_HOME="${VERIFIER_827}/home-crash-foreign"
mkdir -m 0700 "${CRASH_HOME}"
CRASH_SKILL="${CRASH_HOME}/.agents/skills/mailcli"
CRASH_BIN="${CRASH_HOME}/.local/bin/mailcli"
CRASH_SKILL_KEY="$(printf '%s' "${CRASH_SKILL}" | sha256sum)"
CRASH_CLAIM="${CRASH_HOME}/.local/state/mailcli/linux-update-skill-owner-${CRASH_SKILL_KEY%% *}"
crash_install "${CRASH_HOME}" ln "${CRASH_BIN}" "${VERIFIER_827}/path-crash-foreign"
mv "${CRASH_SKILL}" "${CRASH_HOME}/published-skill"
mkdir -m 0700 "${CRASH_SKILL}"
printf 'foreign\n' >"${CRASH_SKILL}/SKILL.md"
CRASH_STATUS=0
env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/crash-foreign.out" 2>"${VERIFIER_827}/crash-foreign.err" || CRASH_STATUS=$?
test "${CRASH_STATUS}" != 0
jq -e '.ok == false' "${VERIFIER_827}/crash-foreign.out" >/dev/null
grep -Fq "left ${CRASH_SKILL} occupied by an object it did not publish" "${VERIFIER_827}/crash-foreign.out"
grep -Fxq foreign "${CRASH_SKILL}/SKILL.md"
test -f "${CRASH_CLAIM}/journal"
test ! -e "${CRASH_BIN}"
printf 'crash_recovery_foreign=passed\n'

# An empty claim without a journal published nothing; the rerun removes it
# and installs.
CRASH_HOME="${VERIFIER_827}/home-crash-empty-claim"
mkdir -m 0700 "${CRASH_HOME}"
mkdir -p "${CRASH_HOME}/.local/state/mailcli"
chmod 0700 "${CRASH_HOME}/.local" "${CRASH_HOME}/.local/state" "${CRASH_HOME}/.local/state/mailcli"
CRASH_SKILL_KEY="$(printf '%s' "${CRASH_HOME}/.agents/skills/mailcli" | sha256sum)"
mkdir -m 0700 "${CRASH_HOME}/.local/state/mailcli/linux-update-skill-owner-${CRASH_SKILL_KEY%% *}"
env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/crash-empty-claim.out" 2>"${VERIFIER_827}/crash-empty-claim.err"
jq -e '.ok == true' "${VERIFIER_827}/crash-empty-claim.out" >/dev/null
cmp "${BIN}" "${CRASH_HOME}/.local/bin/mailcli"
printf 'crash_recovery_empty_claim=passed\n'

# An occupied binary inside a group-writable directory reports both facts.
CRASH_HOME="${VERIFIER_827}/home-crash-unsafe"
mkdir -m 0700 "${CRASH_HOME}"
mkdir -p "${CRASH_HOME}/.local/bin" "${CRASH_HOME}/.local/state/mailcli"
chmod 0775 "${CRASH_HOME}/.local/bin"
cp "${BIN}" "${CRASH_HOME}/.local/bin/mailcli"
chmod 0755 "${CRASH_HOME}/.local/bin/mailcli"
CRASH_STATUS=0
env -i HOME="${CRASH_HOME}" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/crash-unsafe.out" 2>"${VERIFIER_827}/crash-unsafe.err" || CRASH_STATUS=$?
test "${CRASH_STATUS}" != 0
jq -e '.ok == false' "${VERIFIER_827}/crash-unsafe.out"
grep -Fq 'Binary destination is occupied and fails the installer safety checks' "${VERIFIER_827}/crash-unsafe.out"
cmp -s "${BIN}" "${CRASH_HOME}/.local/bin/mailcli"
printf 'crash_recovery_unsafe=passed\n'

env -i HOME="${VERIFIER_827}/home-json-skill" XDG_STATE_HOME="${VERIFIER_827}/home-json-skill/.local/state" \
  PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --with-skill \
  >"${VERIFIER_827}/json-skill.out" 2>"${VERIFIER_827}/json-skill.err"
test ! -s "${VERIFIER_827}/json-skill.err"
jq -e --arg bin "${VERIFIER_827}/home-json-skill/.local/bin/mailcli" \
  --arg skill "${VERIFIER_827}/home-json-skill/.agents/skills/mailcli" \
  '.ok == true and .data.binary_path == $bin and .data.skill_path == $skill and .data.skill_status == "installed"' \
  "${VERIFIER_827}/json-skill.out"

env -i HOME="${VERIFIER_827}/home-json-skillonly" XDG_STATE_HOME="${VERIFIER_827}/home-json-skillonly/.local/state" \
  PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --skill-only \
  >"${VERIFIER_827}/json-skillonly.out" 2>"${VERIFIER_827}/json-skillonly.err"
test ! -s "${VERIFIER_827}/json-skillonly.err"
jq -e --arg skill "${VERIFIER_827}/home-json-skillonly/.agents/skills/mailcli" \
  '.ok == true and (.data | has("binary_path") | not) and .data.skill_path == $skill and .data.skill_status == "installed"' \
  "${VERIFIER_827}/json-skillonly.out"

# JSON mode: quotes and backslashes in --prefix path (success + occupied destination failure).
QUOTED_PREFIX="${VERIFIER_827}/dir \"q\"\\b"
mkdir -m 0700 "${VERIFIER_827}/home-json-quoted"
env -i HOME="${VERIFIER_827}/home-json-quoted" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --prefix "${QUOTED_PREFIX}" \
  >"${VERIFIER_827}/json-quoted-ok.out" 2>"${VERIFIER_827}/json-quoted-ok.err"
test ! -s "${VERIFIER_827}/json-quoted-ok.err"
jq -e --arg bin "${QUOTED_PREFIX}/bin/mailcli" '.ok == true and .data.binary_path == $bin' "${VERIFIER_827}/json-quoted-ok.out"
cmp "${BIN}" "${QUOTED_PREFIX}/bin/mailcli"

# A second run on the complete installation reports it as installed and
# leaves it untouched.
env -i HOME="${VERIFIER_827}/home-json-quoted" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --prefix "${QUOTED_PREFIX}" \
  >"${VERIFIER_827}/json-quoted-again.out" 2>"${VERIFIER_827}/json-quoted-again.err"
test ! -s "${VERIFIER_827}/json-quoted-again.err"
jq -e --arg bin "${QUOTED_PREFIX}/bin/mailcli" --arg version "${VERSION}" \
  '.ok == true and .error == null and .data.route == "package" and .data.install_status == "already_installed" and .data.binary_path == $bin and .data.version == $version' \
  "${VERIFIER_827}/json-quoted-again.out"
cmp "${BIN}" "${QUOTED_PREFIX}/bin/mailcli"
env -i HOME="${VERIFIER_827}/home-json-quoted" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --prefix "${QUOTED_PREFIX}" \
  >"${VERIFIER_827}/human-quoted-again.out" 2>&1
grep -Fxq "MailCLI ${VERSION} is already installed at ${QUOTED_PREFIX}/bin/mailcli; run mailcli update to update it" "${VERIFIER_827}/human-quoted-again.out"
# An installation of different bytes is recognized but never replaced.
cp "${QUOTED_PREFIX}/bin/mailcli" "${VERIFIER_827}/quoted-installed-binary"
printf '#!/bin/sh\necho "mailcli 0.0.1"\n' >"${QUOTED_PREFIX}/bin/mailcli"
OLDER_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-quoted" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --prefix "${QUOTED_PREFIX}" \
  >"${VERIFIER_827}/json-quoted-older.out" 2>"${VERIFIER_827}/json-quoted-older.err" || OLDER_STATUS=$?
[[ "${OLDER_STATUS}" == 1 ]]
jq -e --arg path "${QUOTED_PREFIX}/bin/mailcli" \
  '.ok == false and .error.code == "install_failed" and (.error.message == "MailCLI 0.0.1 is installed at " + $path + "; run mailcli update to replace it")' \
  "${VERIFIER_827}/json-quoted-older.out"
grep -Fxq 'echo "mailcli 0.0.1"' "${QUOTED_PREFIX}/bin/mailcli"
cp "${VERIFIER_827}/quoted-installed-binary" "${QUOTED_PREFIX}/bin/mailcli"
printf 'installer_rerun_installed=passed\n'

# A binary-only installation does not satisfy a later default run that
# wants the skill.
mkdir -m 0700 "${VERIFIER_827}/home-rerun-optout"
env -i HOME="${VERIFIER_827}/home-rerun-optout" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" --no-skill \
  >/dev/null 2>&1
OPTOUT_STATUS=0
env -i HOME="${VERIFIER_827}/home-rerun-optout" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/rerun-optout.out" 2>"${VERIFIER_827}/rerun-optout.err" || OPTOUT_STATUS=$?
[[ "${OPTOUT_STATUS}" == 1 ]]
jq -e '.ok == false and .error.code == "install_failed" and (.error.message | contains("without the skill; add the skill with --skill-only"))' \
  "${VERIFIER_827}/rerun-optout.out"
test ! -e "${VERIFIER_827}/home-rerun-optout/.agents"

# A foreign file at the destination without a MailCLI receipt keeps the
# cautious occupied message and stays untouched.
mkdir -m 0700 "${VERIFIER_827}/home-rerun-foreign"
mkdir -p "${VERIFIER_827}/home-rerun-foreign/.local/bin"
printf '#!/bin/sh\necho foreign\n' >"${VERIFIER_827}/home-rerun-foreign/.local/bin/mailcli"
chmod 0755 "${VERIFIER_827}/home-rerun-foreign/.local/bin/mailcli"
FOREIGN_STATUS=0
env -i HOME="${VERIFIER_827}/home-rerun-foreign" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" \
  >"${VERIFIER_827}/rerun-foreign.out" 2>"${VERIFIER_827}/rerun-foreign.err" || FOREIGN_STATUS=$?
[[ "${FOREIGN_STATUS}" == 1 ]]
jq -e --arg path "${VERIFIER_827}/home-rerun-foreign/.local/bin/mailcli" \
  '.ok == false and (.data | has("binary_path") | not) and (.data | has("install_status") | not) and .error.code == "install_failed" and (.error.message | contains("Binary destination is occupied (" + $path))' \
  "${VERIFIER_827}/rerun-foreign.out"
grep -Fxq 'echo foreign' "${VERIFIER_827}/home-rerun-foreign/.local/bin/mailcli"

# install.sh --prefix without a value prints the usage line.
PREFIX_USAGE_STATUS=0
sh "${PACKAGE}/install.sh" --prefix >"${VERIFIER_827}/prefix-usage.out" 2>"${VERIFIER_827}/prefix-usage.err" || PREFIX_USAGE_STATUS=$?
[[ "${PREFIX_USAGE_STATUS}" == 2 ]]
test ! -s "${VERIFIER_827}/prefix-usage.out"
grep -Fxq 'Usage: install.sh [--prefix ABSOLUTE_PATH] [--with-skill|--no-skill|--skill-only]' "${VERIFIER_827}/prefix-usage.err"

# JSON mode: source fallback with distinct native version (9.8.7) vs release_version.
mkdir -m 0700 "${VERIFIER_827}/home-json-source"
env -i HOME="${VERIFIER_827}/home-json-source" PATH="${VERIFIER_TEST}/p-all" GOCACHE="$(go env GOCACHE)" GOPATH="$(go env GOPATH)" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  TEST_GIT_LOG="${VERIFIER_827}/git-json-source.log" MAILCLI_TEST_SOURCE_VERSION=9.8.7 \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --json \
  >"${VERIFIER_827}/json-source.out" 2>"${VERIFIER_827}/json-source.err"
test ! -s "${VERIFIER_827}/json-source.err"
jq -e --arg arch "${ARCH}" --arg rel "${VERSION}" --arg commit "${FIXTURE_COMMIT}" \
  --arg bin "${VERIFIER_827}/home-json-source/.local/bin/mailcli" \
  '.schema_version == 1 and .command == "install" and .ok == true and .error == null and
   .data.arch == $arch and .data.route == "source" and .data.release_version == $rel and
   .data.version == "9.8.7" and .data.source_commit == $commit and .data.binary_path == $bin' \
  "${VERIFIER_827}/json-source.out"

# JSON mode: invalid arguments (exit 2), missing OpenSSL 3 (exit 4), missing source tools (exit 1), signature failure (exit 1).
BAD_ARG_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --json --unknown >"${VERIFIER_827}/json-badarg.out" 2>"${VERIFIER_827}/json-badarg.err" || BAD_ARG_STATUS=$?
[[ "${BAD_ARG_STATUS}" == 2 ]]
test ! -s "${VERIFIER_827}/json-badarg.err"
jq -e '.schema_version == 1 and .command == "install" and .ok == false and (.data | length == 0) and .error.code == "invalid_arguments"' \
  "${VERIFIER_827}/json-badarg.out"

"${PYTHON3_BIN}" - "${VERIFIER_827}/path-sleep" <<'EOF'
import json, subprocess, sys

arg = "--München-€-📎".encode() + b"\xff\xc0\xaf\xed\xa0\x80\xf4\x90\x80\x80"
result = subprocess.run(
    [b"sh", b"scripts/release/verify-install-linux.sh", b"--json", arg],
    env={"PATH": sys.argv[1]}, capture_output=True, check=False,
)
assert result.returncode == 2 and result.stderr == b"", result
assert json.loads(result.stdout.decode("utf-8"))["error"]["message"] == (
    "Unknown option: --München-€-📎" + "\ufffd" * 10
)
EOF

CONFLICT_ARG_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --latest --json --with-skill --skill-only >"${VERIFIER_827}/json-conflict.out" 2>&1 || CONFLICT_ARG_STATUS=$?
[[ "${CONFLICT_ARG_STATUS}" == 2 ]]
jq -e '.ok == false and (.data | length == 0) and .error.code == "invalid_arguments"' "${VERIFIER_827}/json-conflict.out"

NOSSL_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_827}/path-no-openssl" \
  sh scripts/release/verify-install-linux.sh --latest --json >"${VERIFIER_827}/json-nossl.out" 2>"${VERIFIER_827}/json-nossl.err" || NOSSL_STATUS=$?
[[ "${NOSSL_STATUS}" == 4 ]]
test ! -s "${VERIFIER_827}/json-nossl.err"
jq -e --arg arch "${ARCH}" \
  '.ok == false and .data == {"arch": $arch, "missing_tools": ["openssl"]} and .error.code == "needs_dependencies" and (.error.message | contains("OpenSSL 3"))' \
  "${VERIFIER_827}/json-nossl.out"

# The APT fixture intercepts elevation. The success path still verifies a real
# signature and installs the real native binary. No machine packages change.
if grep -Eq '^ID="?ubuntu"?$' /etc/os-release && grep -Eq '^VERSION_ID="?24\.04"?$' /etc/os-release; then
  DEP_PATH="${VERIFIER_827}/path-dependencies"
  DEP_BAD_SIGNATURE="${VERIFIER_827}/dependency-signature-mismatch"
  mkdir -m 0700 "${DEP_BAD_SIGNATURE}"
  cp "${WORK}/assets/SHA256SUMS" "${DEP_BAD_SIGNATURE}/"
  head -c 64 /dev/zero | base64 >"${DEP_BAD_SIGNATURE}/SHA256SUMS.sig"
  cp -a "${VERIFIER_827}/path-no-openssl" "${DEP_PATH}"
  test -L "${DEP_PATH}/id"
  rm -- "${DEP_PATH}/id"
  ln -s "$(command -v tee)" "${DEP_PATH}/tee"
  cat >"${DEP_PATH}/apt-cache" <<'EOF'
#!/bin/sh
set -eu
[ "$#" -eq 2 ] && [ "$1" = policy ] && [ "$2" = openssl ] || exit 99
case "$TEST_CANDIDATE" in
  missing) printf 'openssl:\n  Candidate: (none)\n'; exit ;;
  incompatible) version=1.1.1-1 ;;
  *) version=3.0.13-0ubuntu3.16 ;;
esac
printf 'openssl:\n  Candidate: %s\n  Version table:\n     %s 500\n        500 https://mirror.invalid noble/main Packages\n' "$version" "$version"
EOF
  cat >"${DEP_PATH}/apt-get" <<'EOF'
#!/bin/sh
printf 'Unexpected unprivileged apt-get call\n' >&2
exit 99
EOF
  cat >"${DEP_PATH}/id" <<'EOF'
#!/bin/sh
if [ "${TEST_DEP_UID:-}" = 0 ] && [ "$*" = -u ]; then
  printf '0\n'
else
  exec "$TEST_REAL_ID" "$@"
fi
EOF
  cat >"${DEP_PATH}/openssl" <<'EOF'
#!/bin/sh
set -eu
[ -f "$TEST_DEP_LOG" ] || exit 127
if [ "${TEST_DEP_RESULT:-}" = wrong ]; then
  printf 'OpenSSL 1.1.1\n'
else
  exec "$TEST_REAL_OPENSSL" "$@"
fi
EOF
  cat >"${DEP_PATH}/sudo" <<'EOF'
#!/bin/sh
set -eu
printf '%s\n' "$@" >>"$TEST_DEP_LOG"
[ "$#" -eq 3 ] && [ "$1" = apt-get ] && [ "$2" = install ] && [ "$3" = openssl ] || exit 99
[ "${TEST_DEP_RESULT:-}" != fail ]
EOF
  chmod 0755 "${DEP_PATH}/apt-cache" "${DEP_PATH}/apt-get" "${DEP_PATH}/id" "${DEP_PATH}/openssl" "${DEP_PATH}/sudo"
  DEP_INSTALLER="$(<scripts/release/verify-install-linux.sh)"
  for dep_case in yes no empty eof null pipe json json-tty no-sudo root missing incompatible failed wrong bad-signature detached; do
    dep_home="${VERIFIER_827}/home-dep-${dep_case}"
    dep_out="${VERIFIER_827}/dep-${dep_case}.out"
    dep_err="${VERIFIER_827}/dep-${dep_case}.err"
    dep_log="${VERIFIER_827}/dep-${dep_case}.sudo"
    dep_mode=dependency-yes
    dep_result=''
    dep_uid=''
    dep_candidate=compatible
    dep_assets="${VERIFIER_TEST}/latest-signed"
    command=(sh -c "${DEP_INSTALLER}" mailcli-install --public-key "${PUBLIC_KEY}" --latest)
    mkdir -m 0700 "${dep_home}"
    # shellcheck disable=SC2016 # The inner shells expand their arguments.
    case "${dep_case}" in
      no|empty|eof) dep_mode="dependency-${dep_case}" ;;
      json) dep_mode=none; command+=(--json) ;;
      json-tty) dep_mode=dependency-none; command+=(--json) ;;
      null) command=(sh -c 'exec "$@" </dev/null' -- "${command[@]}") ;;
      pipe) command=("${BASH}" -o pipefail -c '"$@" | tee "$TEST_DEP_PIPE"' -- "${command[@]}") ;;
      no-sudo) mv "${DEP_PATH}/sudo" "${DEP_PATH}/sudo-disabled" ;;
      root) dep_uid=0 ;;
      missing|incompatible) dep_candidate="${dep_case}" ;;
      failed) dep_result=fail ;;
      wrong) dep_result=wrong ;;
      bad-signature) dep_assets="${DEP_BAD_SIGNATURE}" ;;
      detached) dep_mode=normal ;;
    esac
    if [[ "${dep_mode}" != none ]]; then
      command=("${PYTHON3_BIN}" "${VERIFIER_827}/run-pty.py" "${dep_mode}" "${dep_out}" "${command[@]}")
    fi
    dep_status=0
    env -i HOME="${dep_home}" PATH="${DEP_PATH}" TERM=xterm-256color \
      TEST_DEP_UID="${dep_uid}" TEST_DEP_LOG="${dep_log}" TEST_DEP_RESULT="${dep_result}" \
      TEST_DEP_PIPE="${VERIFIER_827}/dep-pipe.log" TEST_CANDIDATE="${dep_candidate}" \
      TEST_REAL_ID="$(command -v id)" TEST_REAL_OPENSSL="$(command -v openssl)" \
      TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${dep_assets}" \
      "${command[@]}" >"${dep_out}.stdout" 2>"${dep_err}" || dep_status=$?
    if [[ "${dep_mode}" == none ]]; then mv "${dep_out}.stdout" "${dep_out}"; fi
    test ! -s "${dep_err}"
    case "${dep_case}" in
      yes) test "${dep_status}" = 0; cmp "${BIN}" "${dep_home}/.local/bin/mailcli" ;;
      bad-signature) test "${dep_status}" = 1; grep -Fq 'signature does not match' "${dep_out}" ;;
      *) test "${dep_status}" = 4 ;;
    esac
    case "${dep_case}" in
      yes|failed|wrong|bad-signature) diff -u <(printf '%s\n' apt-get install openssl) "${dep_log}" ;;
      *) test ! -e "${dep_log}" ;;
    esac
    case "${dep_case}" in
      yes|no|empty|eof|failed|wrong|bad-signature)
        grep -Fq '  sudo apt-get install openssl' "${dep_out}"
        grep -Fq 'Install OpenSSL 3 and continue? [y/N]' "${dep_out}" ;;
      *)
        if grep -Fq 'Install OpenSSL 3 and continue? [y/N]' "${dep_out}"; then
          printf 'Unexpected dependency prompt in case %s\n' "${dep_case}" >&2
          exit 1
        fi
        ;;
    esac
    case "${dep_case}" in
      no-sudo) mv "${DEP_PATH}/sudo-disabled" "${DEP_PATH}/sudo" ;;
      json|json-tty)
        test "$(wc -l <"${dep_out}")" = 1
        jq -e '.ok == false and .error.code == "needs_dependencies" and .data.missing_tools == ["openssl"]
          and .data.suggested_command == ["sudo", "apt-get", "install", "openssl"]' "${dep_out}" ;;
      missing|incompatible) grep -Fq 'run apt-get update' "${dep_out}" ;;
      wrong) grep -Fq 'still does not report version 3' "${dep_out}" ;;
      failed) grep -Fq 'package installation failed' "${dep_out}" ;;
    esac
    if [[ "${dep_case}" != yes ]]; then test -z "$(find "${dep_home}" -mindepth 1 -print -quit)"; fi
    printf 'dependency_dialog_%s=passed\n' "${dep_case}"
  done
fi

MISSING_TOOLS_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_TEST}/p-none" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-missing" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --json \
  >"${VERIFIER_827}/json-missing-tools.out" 2>"${VERIFIER_827}/json-missing-tools.err" || MISSING_TOOLS_STATUS=$?
[[ "${MISSING_TOOLS_STATUS}" == 1 ]]
test ! -s "${VERIFIER_827}/json-missing-tools.err"
jq -e --arg arch "${ARCH}" --arg rel "${VERSION}" \
  '.ok == false and .data.arch == $arch and .data.route == "source" and .data.release_version == $rel and
   (.data | has("source_commit") | not) and (.data | has("binary_path") | not) and
   .error.code == "install_failed" and (.error.message | contains("git, bash, file, go"))' \
  "${VERIFIER_827}/json-missing-tools.out"

BAD_SIG_STATUS=0
env -i HOME="${VERIFIER_827}/home-json-bin" PATH="${VERIFIER_827}/path-sleep" \
  TEST_RELEASE_VERSION="${VERSION}" TEST_ASSET_DIR="${VERIFIER_TEST}/latest-bad-sig" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --latest --json \
  >"${VERIFIER_827}/json-badsig.out" 2>"${VERIFIER_827}/json-badsig.err" || BAD_SIG_STATUS=$?
[[ "${BAD_SIG_STATUS}" == 1 ]]
test ! -s "${VERIFIER_827}/json-badsig.err"
jq -e --arg arch "${ARCH}" --arg rel "${VERSION}" \
  '.ok == false and .data.arch == $arch and .data.release_version == $rel and (.data | has("binary_path") | not) and .error.code == "verification_failed"' \
  "${VERIFIER_827}/json-badsig.out"

# Verification-before-execution:
# 1) Signed archive with a non-ELF executable script at bin/mailcli must NEVER execute it.
mkdir -p "${VERIFIER_827}/bad-elf/${PACKAGE_NAME}/bin" "${VERIFIER_827}/home-bad-elf"
chmod 0700 "${VERIFIER_827}/bad-elf" "${VERIFIER_827}/home-bad-elf"
cp "${PACKAGE}/install.sh" "${VERIFIER_827}/bad-elf/${PACKAGE_NAME}/install.sh"
cat >"${VERIFIER_827}/bad-elf/${PACKAGE_NAME}/bin/mailcli" <<EOF
#!/bin/sh
printf 'executed\n' >"${VERIFIER_827}/non-elf-executed"
printf 'mailcli ${VERSION}\n'
EOF
chmod 0755 "${VERIFIER_827}/bad-elf/${PACKAGE_NAME}/bin/mailcli"
tar -czf "${VERIFIER_827}/bad-elf/${PACKAGE_NAME}.tar.gz" -C "${VERIFIER_827}/bad-elf" "${PACKAGE_NAME}"
(cd "${VERIFIER_827}/bad-elf" && sha256sum "${PACKAGE_NAME}.tar.gz" >SHA256SUMS)
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${VERIFIER_827}/bad-elf/SHA256SUMS" \
  --output "${VERIFIER_827}/bad-elf/SHA256SUMS.sig"
BAD_ELF_STATUS=0
env -i HOME="${VERIFIER_827}/home-bad-elf" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json \
  "${VERIFIER_827}/bad-elf" "${PACKAGE_NAME}.tar.gz" >"${VERIFIER_827}/json-badelf.out" 2>"${VERIFIER_827}/json-badelf.err" || BAD_ELF_STATUS=$?
[[ "${BAD_ELF_STATUS}" == 1 ]]
test ! -e "${VERIFIER_827}/non-elf-executed"
[[ -z "$(find "${VERIFIER_827}/home-bad-elf" -mindepth 1 -print -quit)" ]]
jq -e '.ok == false and .error.code == "verification_failed" and (.data | has("version") | not) and (.data | has("binary_path") | not)' \
  "${VERIFIER_827}/json-badelf.out"

# 2) Signed archive with a native ELF binary reporting the wrong version must NOT run install.sh or publish.
mkdir -p "${VERIFIER_827}/wrong-ver/${PACKAGE_NAME}/bin" "${VERIFIER_827}/home-wrong-ver"
chmod 0700 "${VERIFIER_827}/wrong-ver" "${VERIFIER_827}/home-wrong-ver"
cat >"${VERIFIER_827}/wrong-ver/fake.c" <<'EOF'
#include <stdio.h>
int main(void) { puts("mailcli 0.0.1"); return 0; }
EOF
cc -O2 -no-pie -o "${VERIFIER_827}/wrong-ver/${PACKAGE_NAME}/bin/mailcli" "${VERIFIER_827}/wrong-ver/fake.c"
cat >"${VERIFIER_827}/wrong-ver/${PACKAGE_NAME}/install.sh" <<EOF
#!/bin/sh
printf 'published\n' >"${VERIFIER_827}/wrong-ver-install-ran"
exit 0
EOF
chmod 0755 "${VERIFIER_827}/wrong-ver/${PACKAGE_NAME}/install.sh"
tar -czf "${VERIFIER_827}/wrong-ver/${PACKAGE_NAME}.tar.gz" -C "${VERIFIER_827}/wrong-ver" "${PACKAGE_NAME}"
(cd "${VERIFIER_827}/wrong-ver" && sha256sum "${PACKAGE_NAME}.tar.gz" >SHA256SUMS)
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${VERIFIER_827}/wrong-ver/SHA256SUMS" \
  --output "${VERIFIER_827}/wrong-ver/SHA256SUMS.sig"
WRONG_VER_STATUS=0
env -i HOME="${VERIFIER_827}/home-wrong-ver" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json \
  "${VERIFIER_827}/wrong-ver" "${PACKAGE_NAME}.tar.gz" >"${VERIFIER_827}/json-wrongver.out" 2>"${VERIFIER_827}/json-wrongver.err" || WRONG_VER_STATUS=$?
[[ "${WRONG_VER_STATUS}" == 1 ]]
test ! -e "${VERIFIER_827}/wrong-ver-install-ran"
[[ -z "$(find "${VERIFIER_827}/home-wrong-ver" -mindepth 1 -print -quit)" ]]
jq -e '.ok == false and .error.code == "verification_failed" and (.error.message | contains("0.0.1")) and (.data | has("version") | not)' \
  "${VERIFIER_827}/json-wrongver.out"

# Previously signed legacy package compatibility (pre-827 install.sh interface).
mkdir -p "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/bin" \
  "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/skills/mailcli" "${VERIFIER_827}/home-legacy"
chmod 0700 "${VERIFIER_827}/legacy-pkg" "${VERIFIER_827}/home-legacy"
cp "${PACKAGE}/bin/mailcli" "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/bin/mailcli"
cp -R "${PACKAGE}/skills/mailcli/." "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/skills/mailcli/"
cat >"${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/install.sh" <<'EOF'
#!/bin/sh
set -eu
PKG="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
PREFIX="${HOME}/.local"
WITH_SKILL=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --prefix) PREFIX="$2"; shift ;;
    --with-skill) WITH_SKILL=1 ;;
    *) exit 2 ;;
  esac
  shift
done
mkdir -p "${PREFIX}/bin"
cp "${PKG}/bin/mailcli" "${PREFIX}/bin/mailcli"
chmod 0755 "${PREFIX}/bin/mailcli"
if [ "$WITH_SKILL" -eq 1 ]; then
  mkdir -p "${HOME}/.agents/skills/mailcli"
  cp -R "${PKG}/skills/mailcli/." "${HOME}/.agents/skills/mailcli/"
  printf 'Installed %s\n' "${HOME}/.agents/skills/mailcli"
fi
printf 'Installed %s\n' "${PREFIX}/bin/mailcli"
EOF
chmod 0755 "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}/install.sh"
tar -czf "${VERIFIER_827}/legacy-pkg/${PACKAGE_NAME}.tar.gz" -C "${VERIFIER_827}/legacy-pkg" "${PACKAGE_NAME}"
(cd "${VERIFIER_827}/legacy-pkg" && sha256sum "${PACKAGE_NAME}.tar.gz" >SHA256SUMS)
go run -mod=readonly ./cmd/mailcli-release-sign sign --expected-public "${PUBLIC_KEY}" \
  --private "${WORK}/test-signing-key" --input "${VERIFIER_827}/legacy-pkg/SHA256SUMS" \
  --output "${VERIFIER_827}/legacy-pkg/SHA256SUMS.sig"
env -i HOME="${VERIFIER_827}/home-legacy" PATH="${VERIFIER_827}/path-sleep" \
  sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json \
  "${VERIFIER_827}/legacy-pkg" "${PACKAGE_NAME}.tar.gz" --prefix "${VERIFIER_827}/home-legacy/custom" --with-skill \
  >"${VERIFIER_827}/json-legacy.out" 2>"${VERIFIER_827}/json-legacy.err"
test ! -s "${VERIFIER_827}/json-legacy.err"
jq -e --arg bin "${VERIFIER_827}/home-legacy/custom/bin/mailcli" \
  --arg skill "${VERIFIER_827}/home-legacy/.agents/skills/mailcli" \
  '.ok == true and .data.binary_path == $bin and .data.skill_path == $skill and .data.skill_status == "installed"' \
  "${VERIFIER_827}/json-legacy.out"
cmp "${BIN}" "${VERIFIER_827}/home-legacy/custom/bin/mailcli"

# BusyBox sh + BusyBox awk signed-package verification when busybox is available.
if command -v busybox >/dev/null 2>&1; then
  BUSYBOX_BIN="$(command -v busybox)"
  mkdir -m 0700 "${VERIFIER_827}/path-busybox" "${VERIFIER_827}/home-busybox"
  cp -a "${VERIFIER_827}/path-sleep/." "${VERIFIER_827}/path-busybox/"
  ln -sf "${BUSYBOX_BIN}" "${VERIFIER_827}/path-busybox/sh"
  ln -sf "${BUSYBOX_BIN}" "${VERIFIER_827}/path-busybox/awk"
  env -i HOME="${VERIFIER_827}/home-busybox" PATH="${VERIFIER_827}/path-busybox" \
    "${BUSYBOX_BIN}" sh scripts/release/verify-install-linux.sh --public-key "${PUBLIC_KEY}" --json \
    "${WORK}/assets" "${PACKAGE_NAME}.tar.gz" >"${VERIFIER_827}/json-busybox.out" 2>"${VERIFIER_827}/json-busybox.err"
  test ! -s "${VERIFIER_827}/json-busybox.err"
  jq -e --arg bin "${VERIFIER_827}/home-busybox/.local/bin/mailcli" \
    '.ok == true and .data.route == "package" and .data.binary_path == $bin' \
    "${VERIFIER_827}/json-busybox.out"
  cmp "${BIN}" "${VERIFIER_827}/home-busybox/.local/bin/mailcli"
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
