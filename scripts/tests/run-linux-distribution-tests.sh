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

for cmd in sh uname mktemp rm mkfifo head wc base64 cat openssl awk sha256sum gzip tar mkdir grep cp chmod ln mv dirname basename id stat readlink find tr sed expr od cmp install sort true false; do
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

# Local source fixture bare repo with deterministic HEAD commit and controllable install-local.sh.
cat >"${VERIFIER_TEST}/fixture-install-local.sh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${MAILCLI_TEST_FAIL_INSTALL:-0}" == 1 ]]; then
  printf 'simulated build failure\n' >&2
  exit 1
fi
mkdir -p "${HOME}/.local/bin"
dest="${HOME}/.local/bin/mailcli"
if [[ -e "${dest}" ]]; then
  printf 'occupied destination: %s\n' "${dest}" >&2
  exit 1
fi
printf '#!/bin/sh\necho mailcli-fixture\n' >"${dest}"
chmod 0755 "${dest}"
EOF
git init --quiet --bare -b main "${VERIFIER_TEST}/fixture.git"
BLOB_SHA="$(git --git-dir="${VERIFIER_TEST}/fixture.git" hash-object -w "${VERIFIER_TEST}/fixture-install-local.sh")"
BUILD_TREE="$(printf '100755 blob %s\tinstall-local.sh\n' "${BLOB_SHA}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
SCRIPTS_TREE="$(printf '040000 tree %s\tbuild\n' "${BUILD_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
ROOT_TREE="$(printf '040000 tree %s\tscripts\n' "${SCRIPTS_TREE}" | git --git-dir="${VERIFIER_TEST}/fixture.git" mktree)"
FIXTURE_COMMIT="$(GIT_AUTHOR_NAME=Test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=Test GIT_COMMITTER_EMAIL=test@example.com \
  git --git-dir="${VERIFIER_TEST}/fixture.git" commit-tree "${ROOT_TREE}" -m "Fixture source commit")"
git --git-dir="${VERIFIER_TEST}/fixture.git" update-ref refs/heads/main "${FIXTURE_COMMIT}"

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
if [ "\${1:-}" = clone ]; then
  dest=''
  for arg in "\$@"; do dest="\$arg"; done
  exec "${real_git}" clone --quiet --depth 1 --branch main --single-branch --no-tags -- "${VERIFIER_TEST}/fixture.git" "\$dest"
fi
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
grep -Fq "Building source commit ${FIXTURE_COMMIT} (main branch; release tag v${VERSION} has no signed Linux ${ARCH} archive)." "${VERIFIER_TEST}/out-wrapper.log"
grep -Fq "Installed MailCLI from source commit ${FIXTURE_COMMIT} (main branch via GitHub HTTPS; not authenticated by the v${VERSION} release signature)." "${VERIFIER_TEST}/out-wrapper.log"
test -x "${VERIFIER_TEST}/home-wrapper/.local/bin/mailcli"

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
