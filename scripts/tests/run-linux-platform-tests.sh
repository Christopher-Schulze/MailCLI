#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [[ "${1:-}" != --fixture-worker ]]; then
  if [[ "${1:-}" == --packages ]]; then
    [[ "$#" -ge 2 ]] || { printf '%s\n' '--packages requires at least one Go package' >&2; exit 2; }
    for PACKAGE in "${@:2}"; do
      [[ "${PACKAGE}" =~ ^mailcli(/[a-zA-Z0-9_][a-zA-Z0-9_.-]*)*$ ]] ||
        { printf 'Invalid MailCLI package: %s\n' "${PACKAGE}" >&2; exit 2; }
    done
  elif [[ "$#" -gt 1 || ( "$#" == 1 && "$1" != --contracts && "$1" != --lint && "$1" != --full && "$1" != --special-cases ) ]]; then
    printf 'Usage: %s [--contracts|--lint|--full|--special-cases|--packages PACKAGE...]\n' "${BASH_SOURCE[0]}" >&2
    exit 2
  fi
  exec bash "${MAILCLI_ROOT}/scripts/utils/run-linux-test-fixture.sh" platform bash "${BASH_SOURCE[0]}" --fixture-worker "$@"
fi
[[ -n "${MAILCLI_TEST_FIXTURE_ROOT:-}" && "${MAILCLI_TEST_FIXTURE_ROOT}" == "${TMPDIR:-}" ]]
shift

cd "${MAILCLI_ROOT}"
source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
check_go_toolchain "${MAILCLI_ROOT}"
unset DISPLAY WAYLAND_DISPLAY DBUS_SESSION_BUS_ADDRESS
GOARCH="$(go env GOHOSTARCH)"
export CGO_ENABLED=0 GOOS=linux GOARCH
TEST_ROOT="$(mktemp -d "${TMPDIR:?fixture root is required}/platform.XXXXXXXX")"
HOST_GO_ENV="$(go env GOENV)"
TEST_RUNTIME="env XDG_CONFIG_HOME=${TEST_ROOT}/config XDG_DATA_HOME=${TEST_ROOT}/data XDG_STATE_HOME=${TEST_ROOT}/state"

coverage_run() {
  local revision compiler
  revision="$(git rev-parse HEAD)" && compiler="$(go version)" || return
  printf '%s %s %s %s %s\n' "$revision" "$GOARCH" "$compiler" "${GITHUB_RUN_ID:-local}" "${GITHUB_RUN_ATTEMPT:-1}"
}

run_go_tests() {
  # A test executable and any nested build use the host's Go settings.
  GOENV="${HOST_GO_ENV}" go test -exec "${TEST_RUNTIME}" "$@"
}

run_contract_checks() {
  local CONTRACTS='ErrorCatalog(IsPublishedWithOutputs|LeavesOnlyNamedResidueWithoutRecovery|RecoveryMatchesRuntime)'
  CONTRACTS+='|PublishedCommandSchemasAreComplete|CanonicalCommandSchemasMatchRuntimePayload|PartialUpdateSchemaRejectionsMatchParser'
  CONTRACTS+='|Linux(DiscoveryContract|CapabilityPlatformPolicy)|PlatformRecoveryAndWatchOutputContract'
  CONTRACTS+='|CapabilitiesJSONContract|CapabilityDependenciesMatchAuditedInventory|ContractSHA256IdentifiesTheFullContract|PlatformContractGoldens'
  CONTRACTS+='|CapabilityOutputSchemaViewPreservesReachableContracts|ReferenceRouteSchemasPublishCanonicalFlagAndOperand'
  CONTRACTS+='|SkillRouterMatchesCapabilityInventory|Manual(DocumentationStructure|CommandExamplesMatchPublishedSchemas)'
  CONTRACTS+='|PlatformHelpGoldens|PlatformUnavailableCommands|AttemptedCommandPlatformFamilies'
  CGO_ENABLED=1 run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 ./internal/cli \
    -run "^Test(${CONTRACTS})$"
}

run_linux_lint() {
  local PINNED LINTER
  PINNED="$(<"${MAILCLI_ROOT}/scripts/utils/golangci-lint-version")"
  if [[ ! "${PINNED}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    printf 'Invalid pinned golangci-lint version: %s\n' "${PINNED}" >&2
    return 2
  fi
  LINTER="$(command -v golangci-lint || true)"
  [[ -n "${LINTER}" ]] || LINTER="$(go env GOPATH)/bin/golangci-lint"
  if [[ ! -x "${LINTER}" || "v$("${LINTER}" version --short 2>/dev/null || true)" != "${PINNED}" ]]; then
    # Build the pinned linter inside the fixture root, which the fixture removes on exit.
    GOENV="${HOST_GO_ENV}" GOBIN="${TEST_ROOT}/bin" \
      go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${PINNED}"
    LINTER="${TEST_ROOT}/bin/golangci-lint"
  fi
  printf 'native_lint_version=%s\n' "$("${LINTER}" version --short)"
  CGO_ENABLED=1 "${LINTER}" run --modules-download-mode readonly --build-tags sqlite_fts5 \
    --max-issues-per-linter 0 --max-same-issues 0 ./...
}

# run_special_cases runs the native cases that need host facilities, each with
# its own flag where the runner provides the facility, and prints one table row
# per case: executed, skipped (reason) or failed. A failure or a case without a
# result fails the lane.
run_special_cases() {
  local strace_reason="" systemd_reason="" keyring_reason=""
  command -v strace >/dev/null || strace_reason="strace is not installed"
  if ! command -v systemd-run >/dev/null; then
    systemd_reason="systemd-run is not installed"
  elif ! systemctl --user show-environment >/dev/null 2>&1; then
    systemd_reason="no systemd user manager is reachable"
  fi
  if ! command -v keyctl >/dev/null; then
    keyring_reason="keyctl is not installed"
  elif ! keyctl show @s >/dev/null 2>&1; then
    keyring_reason="no session keyring is available"
  fi
  # test|label|flag|reason the facility is unavailable
  local -a cases=(
    "TestLinuxAccountProfileSwitchSurvivesProcessLoss|process loss during account switch|MAILCLI_TEST_ACCOUNT_CRASH|${strace_reason}"
    "TestLinuxMirrorWatchReconcilesWithoutAnIdleHint|watch without an IDLE hint||"
    "TestLinuxMirrorWatchUsesSystemdSupervisorCredentials|systemd supervisor credentials|MAILCLI_TEST_SYSTEMD_WATCH|${systemd_reason}"
    "TestLinuxVaultScopedUnlockAndExpiry|native session keyring|MAILCLI_TEST_VAULT_KEYRING|${keyring_reason}"
  )
  local -a environment=() names=()
  local entry name label flag reason
  for entry in "${cases[@]}"; do
    IFS='|' read -r name label flag reason <<<"${entry}"
    names+=("${name}")
    [[ -z "${flag}" || -n "${reason}" ]] || environment+=("${flag}=1")
  done
  local events="${TEST_ROOT}/special-cases.json"
  local status=0
  (
    for entry in "${environment[@]}"; do export "${entry?}"; done
    CGO_ENABLED=1 run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 -json ./internal/cli \
      -run "^($(IFS='|'; printf '%s' "${names[*]}"))$"
  ) >"${events}" 2>&1 || status=$?
  local result detail failed=0
  printf 'special_case\tstatus\tdetail\n'
  for entry in "${cases[@]}"; do
    IFS='|' read -r name label flag reason <<<"${entry}"
    # The events file also holds stderr lines; parse each line on its own so a
    # non-JSON line never hides the events after it.
    result="$(jq -rR --arg test "${name}" 'fromjson? | select(.Test == $test and (.Action == "pass" or .Action == "fail" or .Action == "skip")) | .Action' "${events}" | tail -n 1)"
    detail=""
    case "${result}" in
      pass) result=executed ;;
      skip)
        result=skipped
        if [[ -n "${reason}" ]]; then
          detail="not available on this runner: ${reason}"
        else
          detail="$(jq -rR --arg test "${name}" 'fromjson? | select(.Test == $test and .Action == "output") | .Output' "${events}" |
            sed -n 's/^ *[A-Za-z0-9_]*_test\.go:[0-9]*: //p' | head -n 1)"
        fi
        ;;
      fail)
        result=failed
        failed=1
        jq -rR --arg test "${name}" 'fromjson? | select((.Test // "" | startswith($test)) and .Action == "output") | .Output' "${events}" >&2
        ;;
      *)
        result=failed
        detail="no test result"
        failed=1
        ;;
    esac
    printf '%s\t%s\t%s\n' "${label}" "${result}" "${detail}"
  done
  if [[ "${status}" != 0 || "${failed}" != 0 ]]; then
    grep -v '^{' "${events}" >&2 || true
    return 1
  fi
}

case "${1:-}" in
  --contracts) run_contract_checks; exit ;;
  --special-cases) run_special_cases; exit ;;
  --lint) run_linux_lint; exit ;;
  --packages)
    shift
    CGO_ENABLED=1 run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 "$@"
    exit
    ;;
  --full)
    export CGO_ENABLED=1
    if [[ -n "${MAILCLI_NATIVE_COVERAGE:-}" ]]; then
      profiles_root="${MAILCLI_NATIVE_COVERAGE}/keyring"
      current_run="$(coverage_run)"
      [[ -d "$profiles_root" && -f "$profiles_root/run" && "$(<"$profiles_root/run")" == "$current_run" ]] || { printf 'Missing matching keyring run\n' >&2; exit 1; }
      mkdir -m 700 "${MAILCLI_NATIVE_COVERAGE}/merge-started"
      local_profile="${MAILCLI_NATIVE_COVERAGE}/core.cover"
      log="${TEST_ROOT}/coverage.log"
      if ! run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 -coverpkg=./... -coverprofile="${local_profile}" -v ./... >"${log}" 2>&1; then
        tail -n 120 "${log}" >&2
        exit 1
      fi
      awk '/^ok[[:space:]]|^\?[[:space:]]|--- SKIP:/{print}' "${log}"
      shopt -s nullglob
      expected=("$profiles_root"/keyring-*.expected)
      profiles=("$profiles_root"/keyring-*.cover)
      (( ${#expected[@]} > 0 && ${#expected[@]} == ${#profiles[@]} )) || { printf 'Incomplete native keyring profiles\n' >&2; exit 1; }
      for marker in "${expected[@]}"; do
        [[ -d "$marker" && -s "${marker%.expected}.cover" ]] || { printf 'Missing native keyring profile\n' >&2; exit 1; }
      done
      # The merged profile (core run plus keyring fixture hits) is the
      # per-file and per-function evidence the workflow uploads.
      awk -v merged_profile="${MAILCLI_NATIVE_COVERAGE}/coverage-linux.out" 'FNR==1 {if ($0 != "mode: set") {bad=1; exit 2}; next}
        NF != 3 || $1 !~ /:[0-9]+\.[0-9]+,[0-9]+\.[0-9]+$/ || $2 !~ /^[0-9]+$/ || $3 !~ /^[01]$/ {bad=1; exit 2}
        {key=$1; if ((key in size && size[key]!=$2) || (FILENAME!=ARGV[1] && !(key in size))) {bad=1; exit 2}
         size[key]=$2; blocks[FILENAME]++; if ($3) {hit[key]=1; if (FILENAME==ARGV[1]) core[key]=1}}
        END {if (bad) exit 2; for (i=1;i<ARGC;i++) if (!blocks[ARGV[i]]) exit 2; print "mode: set" > merged_profile; for (key in size) {
          print key, size[key], (hit[key] ? 1 : 0) > merged_profile
          total+=size[key]; base+=size[key]*core[key]; merged+=size[key]*hit[key]
          if (key ~ /\/secret_service_linux\.go:/) {adapter+=size[key]; ab+=size[key]*core[key]; am+=size[key]*hit[key]}
        }
        printf "coverage_core=%d/%d coverage_with_keyring=%d/%d adapter_core=%d/%d adapter_with_keyring=%d/%d\n",base,total,merged,total,ab,adapter,am,adapter
        if (!adapter || am<=ab) exit 1}' "${local_profile}" "${profiles[@]}"
    else
      run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 ./...
    fi
    run_linux_lint
    GOFLAGS='-mod=readonly -tags=sqlite_fts5' scripts/utils/run-vulnerability-check.sh
    exit
    ;;
esac
go build -mod=readonly ./...
go vet -mod=readonly ./...
run_go_tests -mod=readonly -count=1 ./internal/compose ./internal/accounts ./internal/privatefile ./internal/statepaths ./internal/credentials ./internal/mailoauth
run_go_tests -mod=readonly -count=1 ./internal/cli \
  -run '^Test(Linux|Vault|ContractSHA256IdentifiesTheFullContract$|PlatformContractGoldens$|DraftEditor(TerminalIOAndRestoration|CancellationCleansOwnedDescendants))'
run_go_tests -mod=readonly -count=1 ./internal/transport/imapclient ./internal/transport/smtpclient -run '^TestProbe'
run_go_tests -mod=readonly -count=1 ./internal/transport/imapclient -run '^TestMirrorIMAP'
run_contract_checks
CGO_ENABLED=1 MAILCLI_BUILD_OUTPUT="${TEST_ROOT}/mailcli" scripts/build/build.sh
CGO_ENABLED=1 MAILCLI_TEST_MIRROR_BINARY="${TEST_ROOT}/mailcli" \
  run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 ./internal/mailstore -run '^TestLinuxMirror' -v
CGO_ENABLED=1 MAILCLI_TEST_MIRROR_BINARY="${TEST_ROOT}/mailcli" \
  run_go_tests -mod=readonly -tags sqlite_fts5 -count=1 ./internal/cli -run '^TestLinux(Mirror|Discovery|RejectsUnavailable)'

run_secret_service_fixture() {
  local FIXTURE_ROOT="${TEST_ROOT}/$1"
  local TEST_BINARY="${FIXTURE_ROOT}/suite.test"
  mkdir -m 700 "${FIXTURE_ROOT}" &&
    mkdir -m 700 "${FIXTURE_ROOT}/runtime" "${FIXTURE_ROOT}/keyrings" "${FIXTURE_ROOT}/profiles" || return
  local PROFILE_DIR=''
  if [[ -n "${MAILCLI_NATIVE_COVERAGE:-}" && "$1" == adapter ]]; then
    PROFILE_DIR="${MAILCLI_NATIVE_COVERAGE}/keyring"
    mkdir -m 700 "${PROFILE_DIR}" || return
    coverage_run >"${PROFILE_DIR}/run" || return
    CGO_ENABLED=1 go test -mod=readonly -tags sqlite_fts5 -coverpkg=./... -c -o "${TEST_BINARY}" "$2" || return
  else
    go test -mod=readonly -c -o "${TEST_BINARY}" "$2" || return
  fi
  XDG_RUNTIME_DIR="${FIXTURE_ROOT}/runtime" XDG_DATA_HOME="${FIXTURE_ROOT}/keyrings" \
    MAILCLI_KEYRING_PROFILE_DIR="${PROFILE_DIR}" MAILCLI_TEST_KEYRING_DATA="${FIXTURE_ROOT}/profiles" dbus-run-session -- bash -c '
      set -euo pipefail
      gnome-keyring-daemon --foreground --unlock --components=secrets <<< "fixture keyring unlock phrase" &
      daemon=$!
      trap "kill ${daemon} 2>/dev/null || true; wait ${daemon} 2>/dev/null || true" EXIT
      gdbus wait --session --timeout 8 org.freedesktop.secrets
      cd "$1"
      "$2" -test.count=1 -test.run "$3" "${@:4}"
    ' bash "$2" "${TEST_BINARY}" "$3" "${@:4}"
}

if [[ "${MAILCLI_TEST_SECRET_SERVICE:-0}" == 1 ]]; then
  # The adapter tests intentionally leave their disposable collection locked.
  KEYRING_STATUS=0
  KEYRING_RESULT="$(
    run_secret_service_fixture adapter ./internal/credentials '^TestSecretServiceNative' 2>&1 &&
      run_secret_service_fixture migration ./internal/cli '^TestLinuxAccountNativeBackendSwitch$' 2>&1
  )" || KEYRING_STATUS=$?
  if grep -Fq -e 'fixture mail password' -e 'fixture private password moved between backends' <<<"${KEYRING_RESULT}"; then
    printf 'The Secret Service fixture exposed a credential in output\n' >&2
    exit 1
  fi
  printf '%s\n' "${KEYRING_RESULT}"
  [[ "${KEYRING_STATUS}" == 0 ]]
  # MAILCLI_TEST_SECRET_SERVICE_BENCH=1 (the workflow's performance input)
  # times reads through one and through three backends in a fresh fixture.
  if [[ "${MAILCLI_TEST_SECRET_SERVICE_BENCH:-0}" == 1 ]]; then
    BENCH_STATUS=0
    BENCH_RESULT="$(run_secret_service_fixture benchmark ./internal/credentials '^$' \
      -test.bench '^BenchmarkSecretServiceNativeReads$' -test.benchtime 200x -test.count 5 -test.benchmem 2>&1)" ||
      BENCH_STATUS=$?
    printf '%s\n' "${BENCH_RESULT}"
    # A failed repetition can end with PASS, so the output decides as well.
    if [[ "${BENCH_STATUS}" != 0 ]] || grep -q -e '--- FAIL' -e '^FAIL' <<<"${BENCH_RESULT}"; then
      printf 'The Secret Service benchmark failed\n' >&2
      exit 1
    fi
  fi
fi
"$TEST_ROOT/mailcli" help | grep -F 'capabilities:'
MANIFEST="$("$TEST_ROOT/mailcli" capabilities --json)"
DIGEST="$(jq -er '.data.capabilities.contract_sha256' <<<"${MANIFEST}")"
jq -e --arg arch "${GOARCH}" '.ok and .data.capabilities.limits.platform == "linux" and
  .data.capabilities.limits.architecture == $arch' >/dev/null <<<"${MANIFEST}"
"$TEST_ROOT/mailcli" version --json |
  jq -e --arg digest "${DIGEST}" '.ok and .data.contract_sha256 == $digest' >/dev/null

STATUS=0
REJECTED="$("$TEST_ROOT/mailcli" drafts handoff --json)" || STATUS=$?
[[ "${STATUS}" == 1 ]]
jq -e '.ok == false and .command == "drafts.handoff" and .error.code == "unsupported_platform"' \
  >/dev/null <<<"${REJECTED}"
