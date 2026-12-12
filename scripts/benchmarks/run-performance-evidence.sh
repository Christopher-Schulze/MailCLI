#!/usr/bin/env bash
set -euo pipefail

MAILCLI_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
BENCHMARK_REPETITIONS=20
BENCHMARK_CPUS=4
RESULT_DIRECTORY="$(mktemp -d "${TMPDIR:-/tmp}/mailcli-performance-evidence.XXXXXX")"
SELECTED_GROUP=""
SELECTED_GROUP_FOUND=false
COMPLETE=false
LIST=false
trap 'rm -rf "${RESULT_DIRECTORY}"' EXIT
source "${MAILCLI_ROOT}/scripts/benchmarks/summarize-performance-evidence.sh"

usage() {
  printf '%s\n' \
    'Usage: run-performance-evidence.sh [--complete] [--group NAME]' \
    '       run-performance-evidence.sh --list' \
    '       run-performance-evidence.sh --help' \
    'Run the everyday matrix by default, every deterministic benchmark with --complete,' \
    'or one named group. --list prints each group with its package and regex.' \
    'Store benchmarks read a generated fixture; MAILCLI_BENCH_PERSONAL_STORE=1 reads the local Mail store.'
}

if [[ "${1:-}" == "--help" || "${1:-}" == "-h" ]]; then
  [[ "$#" -eq 1 ]] || { usage >&2; exit 2; }
  usage
  exit 0
fi
if [[ "${1:-}" == "--list" ]]; then
  [[ "$#" -eq 1 ]] || { usage >&2; exit 2; }
  LIST=true
  shift
fi
if [[ "${1:-}" == "--complete" ]]; then
  COMPLETE=true
  shift
fi
if [[ "$#" -gt 0 ]]; then
  [[ "$#" -eq 2 && "$1" == "--group" && -n "$2" ]] || { usage >&2; exit 2; }
  SELECTED_GROUP="$2"
fi

run_group() {
  local NAME="$1"
  local INPUT_SHAPE="$2"
  local PACKAGE="$3"
  local REGEX="$4"
  local BENCHTIME="$5"
  local REPETITIONS="${6:-${BENCHMARK_REPETITIONS}}"
  local RESULT_PATH="${RESULT_DIRECTORY}/${NAME}.txt"

  if [[ "${LIST}" == true ]]; then
    printf '%s\t%s\t%s\n' "${NAME}" "${PACKAGE}" "${REGEX}"
    return 0
  fi
  if [[ -n "${SELECTED_GROUP}" && "${NAME}" != "${SELECTED_GROUP}" ]]; then
    return 0
  fi
  SELECTED_GROUP_FOUND=true

  printf '\ngroup=%s\ninput=%s\npackage=%s\nregex=%s\nbenchtime=%s\nrepetitions=%d\n' \
    "${NAME}" "${INPUT_SHAPE}" "${PACKAGE}" "${REGEX}" "${BENCHTIME}" "${REPETITIONS}"
  local TAGS=()
  local GROUP_CGO
  GROUP_CGO="$(go env CGO_ENABLED)"
  if [[ "${NAME}" == linux-* ]]; then GROUP_CGO=1; fi
  printf 'group.cgo_enabled=%s\n' "${GROUP_CGO}"
  if [[ "$(uname -s)" == Linux ]]; then TAGS=(-tags=sqlite_fts5); fi
  CGO_ENABLED="${GROUP_CGO}" go test ${TAGS[@]+"${TAGS[@]}"} -run '^$' -bench "${REGEX}" -benchmem -benchtime "${BENCHTIME}" \
    -count "${REPETITIONS}" -cpu "${BENCHMARK_CPUS}" -timeout 10m "${PACKAGE}" |
    tee "${RESULT_PATH}"
  summarize_benchmark_results "${RESULT_PATH}" "${REPETITIONS}"
}

print_environment() {
  source "${MAILCLI_ROOT}/scripts/utils/check-go-toolchain.sh"
  check_go_toolchain "${MAILCLI_ROOT}"
  local GIT_WORKTREE_STATE=clean
  if ! git diff --quiet || ! git diff --cached --quiet || [[ -n "$(git ls-files --others --exclude-standard)" ]]; then
    GIT_WORKTREE_STATE=dirty
  fi
  printf 'MailCLI deterministic performance evidence\n'
  printf 'environment.git_head=%s\n' "$(git rev-parse HEAD)"
  printf 'environment.git_worktree=%s\n' "${GIT_WORKTREE_STATE}"
  printf 'environment.go=%s\n' "$(go version)"
  printf 'environment.goflags=%s\n' "$(go env GOFLAGS)"
  printf 'environment.cgo_enabled=%s\n' "$(go env CGO_ENABLED)"
  printf 'environment.os=%s\n' "$(uname -srv)"
  printf 'environment.arch=%s\n' "$(uname -m)"
  local cpu_model
  cpu_model="$(sysctl -n machdep.cpu.brand_string 2>/dev/null || LC_ALL=C lscpu 2>/dev/null | awk -F: '/^Model name:/ && !printed {sub(/^[[:space:]]*/, "", $2); print $2; printed=1}' || true)"
  printf 'environment.cpu=%s\n' "${cpu_model:-unknown}"
  printf 'environment.logical_cpus=%s\n' "$(sysctl -n hw.logicalcpu 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || printf unknown)"
  printf 'benchmark_cpus=%d\n' "${BENCHMARK_CPUS}"
  printf 'p95_definition=nearest-rank p95 across repeated benchmark-run ns/op means\n'
  if [[ "${COMPLETE}" == true ]]; then printf 'mode=complete\n'; else printf 'mode=everyday\n'; fi
  if [[ "${MAILCLI_BENCH_PERSONAL_STORE:-}" == 1 ]]; then
    printf '%s\n' "safety=store benchmarks read the local Mail store read-only (MAILCLI_BENCH_PERSONAL_STORE=1); results depend on this machine's mail"
  else
    printf 'safety=generated fixtures and loopback fake servers only; no Mail.app, credentials, network providers, or user Mail store\n'
  fi
}

cd "${MAILCLI_ROOT}"
[[ "${LIST}" == true ]] || print_environment

if [[ "$(uname -s)" == Linux || "${LIST}" == true ]]; then
  run_group linux-mirror-sync '34 originals on loopback TLS IMAP, first and unchanged sync in fresh CLI processes; B/op measures parent allocations; child CPU and peak RSS cover the measured sync process' \
    ./internal/cli '^BenchmarkLinuxMirrorSync$' 1x 3
  run_group linux-fts-detail 'two 256-message corpora, positional vs positions-free trigrams and exact final IDs' \
    ./internal/mailstore '^BenchmarkLinuxMirrorFTSDetail$' 10x 3
  run_group linux-mirror '64 local originals, ordered FTS and metadata pages, binary thread tree, current index and rebuild; warm filesystem; SQLite/WAL bytes are file-size snapshots, process peak is a lifetime high-water mark' \
    ./internal/mailstore '^BenchmarkLinuxMirror(MailboxCatalog)?$' 1x 3
  run_group linux-mirror-access '100000 memberships in 32 mailboxes plus 992 empty ones, 16000 indexed originals: one-mailbox list page, 1024-folder catalog refresh, unchanged index work for 32 mailboxes, 64 quota size misses, raw and deferred source queues; database_B is the checkpointed file size' \
    ./internal/mailstore '^BenchmarkLinuxMirrorAccessPaths$' 5x 3
fi

run_group \
  mime-small \
  '4 KiB body with no attachment, 64 KiB attachment, 1 MiB attachment, and a 1 MiB UTF-8 text attachment composed for sending' \
  ./internal/mail \
  '^Benchmark(BuildMessage(Plain4KiB|Attachment64KiB|Attachment1MiB)|SendTextAttachment1MiB)$' \
  50x
run_group \
  body-large \
  '4 MiB ASCII and Unicode bodies through real spool composition; Unicode spool buffers at 32/128/256/512 KiB and 1 MiB' \
  ./internal/mail \
  '^Benchmark(LargeBodySpool|BodySpoolBuffer)$' \
  3x
run_group \
  attachment-large \
  '4 KiB body plus one 64 MiB attachment; compatibility, redundant-read baseline, and production streaming paths' \
  ./internal/mail \
  '^Benchmark(BuildMessageAttachment64MiB|SendAttachment(DoubleRead64MiB|Streaming64MiB))$' \
  1x
run_group \
  mime-read \
  '1 MiB attachment skip/full MIME parsing; small/medium/maximum headers; 4 MiB attachment hydration with owned-string and reader paths' \
  ./internal/mailstore \
  '^Benchmark(SkipVsFullAttachment1MiB|ReadRawHeaders|HydratedSource)$' \
  5x
run_group \
  attachment-discovery \
  '1024 external entries with one name match and 128 identical ambiguity candidates' \
  ./internal/mailstore \
  '^BenchmarkExternalAttachmentDiscovery$' \
  5x
run_group \
  search-fixture \
  'generated 603-message store; first 25-result metadata, default body, and explicit exact-count body pages' \
  ./internal/mailstore \
  '^BenchmarkSearchFixture603$' \
  20x
run_group \
  open_warm_cache \
  'first Store.Open after writing a generated 600-message SQLite/EMLX fixture; OS page-cache entries are not evicted' \
  ./internal/mailstore \
  '^BenchmarkGeneratedStoreOpenWarmCache$' \
  1x
run_group \
  generated-store-lifecycle \
  '600 messages, two active accounts and three indexed mailboxes; repeated Open/Close, account/mailbox lists, exact 25-message page and full message read' \
  ./internal/mailstore \
  '^BenchmarkGeneratedStoreLifecycle$' \
  20x
run_group \
  mutation-account-resolution \
  'generated 600-message/two-account store; one or 100 per-item mutation target resolutions with file-backed bindings and a fake IMAP boundary' \
  ./internal/mailstore \
  '^BenchmarkMutationAccountResolution$' \
  500ms
run_group \
  search-fold \
  '1 MiB lowercase and mixed ASCII plus decomposed Unicode; the shared SQL and body search folding policy' \
  ./internal/mailstore \
  '^BenchmarkSearchFold$' \
  5x
run_group \
  catalog-shortcut \
  '256 generated messages with 1 MiB attachments; catalog-proven search versus MIME-scan baseline' \
  ./internal/mailstore \
  '^BenchmarkAttachmentCatalogShortcut$' \
  1x
run_group \
  rich-content \
  '100 KiB repeated tags; rich HTML, plain text, links, captioned tables, Markdown, depth-250 content, and a 1 MB text body under one or 250 removed wrappers' \
  ./internal/mail \
  '^BenchmarkPrepareDraftContent$' \
  10x
run_group \
  plaintext-renderer \
  'ordinary, dense, link-heavy and large-text parsed trees; streaming output versus the frozen token-buffered reference' \
  ./internal/mail \
  '^BenchmarkPlainTextRendering$' \
  5x
run_group \
  content-ownership \
  'ordinary and 2 MiB trimmed plaintext; single, repeated and distinct content diagnostics; retained_B is net process heap after GC' \
  ./internal/mail \
  '^Benchmark(PlainTextOwnership|ContentDiagnosticKeys)$' \
  5x
run_group \
  mime-ownership \
  'ordinary, trimmed, empty and untrimmed 4 MiB plain MIME text; retained_B is net process heap after GC; 1 MiB size-hinted placeholder, complete part and single-text multipart/mixed buffers' \
  ./internal/mailstore \
  '^BenchmarkMIMEText(Ownership|PartBuffers)$' \
  5x
run_group \
  raw-source-builder \
  'generated exact 8, 32 and 64 MiB EMLX sources through Store.GetRawSource; one operation per sample' \
  ./internal/mailstore \
  '^BenchmarkRawSourceBuilder$' \
  1x
run_group \
  list-summary-read \
  'generated 25-message pages with short and 1 MiB summary rows; one operation per sample' \
  ./internal/mailstore \
  '^BenchmarkListSummaryRead$' \
  1x
run_group \
  mailbox-list-plan \
  '16 cases: 10k/100k messages, labels absent/present, first/later 25-item page, forced CTE/production probe; 20 operation samples per case' \
  ./internal/mailstore \
  '^BenchmarkMailboxListPlan$' \
  20x \
  1
run_group \
  incoming-html \
  'ordinary, dense 512 KiB, and excessive-token received HTML; legacy and context-bounded conversion' \
  ./internal/mail \
  '^BenchmarkIncomingHTML$' \
  5x
run_group \
  draft-list \
  '1-byte and 1 MiB draft bodies; full-record baseline, streaming summary, and paginated service; 25-entry pages over 1 and 2049 records; inspect reads of 1-byte and 4 MiB bodies; file bytes and serialized output are separate metrics' \
  ./internal/mail \
  '^BenchmarkDraft(SummaryBodies|SummaryBuffer|ListPage|InspectRead)$' \
  5x
run_group \
  draft-directory \
  '0/32/10000 generated draft names through paginated selection; one-pass prune candidate selection over 10000 names' \
  ./internal/mail \
  '^Benchmark(DraftReferenceSelection|DraftPruneCandidateSelection)$' \
  5x
run_group \
  prune-large-directory \
  '100000 foreign files through one bounded prune inventory stream; fixture creation excluded from per-operation metrics' \
  ./internal/mail \
  '^BenchmarkDraftPruneDirectoryScan100K$' \
  1x \
  1
run_group \
  projected-output \
  'tiny, 128 KiB to 1 MiB and 8 MiB raw JSON under the default and a 64 MiB limit; accepted and oversized output including finalization' \
  ./internal/cli \
  '^BenchmarkProjectedRawOutput$' \
  5x
run_group \
  finalize-json \
  'messages list envelopes of 4 KiB, 256 KiB and 4 MiB from the real success encoder through output finalization; a 2500-message page written by the success writer' \
  ./internal/cli \
  '^Benchmark(FinalizeJSON|WriteMessagePageSuccess)$' \
  20x
run_group \
  schema-validation \
  'generated Envelope Index schema; one capability check on the production read-only connection; statements/op counts prepared SQL statements' \
  ./internal/mailstore \
  '^BenchmarkValidateSchema$' \
  200x
run_group \
  imap-fetch-memory \
  '4 KiB and 4 MiB TLS FETCH responses; owned bytes versus replayable readers, including consumption' \
  ./internal/transport/imapclient \
  '^BenchmarkFetchPayload$' \
  5x
run_group \
  imap-concurrency \
  'two concurrent STATUS or FETCH operations against a loopback fake server with 2 ms command delay and one or two sessions' \
  ./internal/transport/imapclient \
  '^Benchmark(IndependentStatusConcurrency|FetchConcurrency)$' \
  20x

# --complete adds every remaining deterministic benchmark; a named group runs
# without the flag. The benchmark summary test checks that each benchmark
# function belongs to exactly one listed group, or runs in the Secret Service
# fixture of run-linux-platform-tests.sh instead.
if [[ "${COMPLETE}" == true || "${LIST}" == true || -n "${SELECTED_GROUP}" ]]; then
  run_group \
    cli-dispatch \
    'version JSON and help through the real command dispatcher' \
    ./internal/cli \
    '^BenchmarkRun(VersionJSON|Help)$' \
    50x \
    5
  run_group \
    mail-text \
    'plain fragments, bounded thread excerpts, header unfolding, unbalanced link tails and search cursor encoding' \
    ./internal/mail \
    '^Benchmark(PlainFragmentParagraphs|BoundedThreadExcerpt|HeaderUnfolding|SplitLinkTailUnbalancedClosings|SearchCursorEncoding)$' \
    50x \
    5
  run_group \
    draft-maintenance \
    '10000 generated draft names through the legacy multi-scan and one-pass prune inventories; mutation directory sizing; one private draft file replacement' \
    ./internal/mail \
    '^Benchmark(DraftPruneLegacyMultiScan10K|DraftPruneOnePassInventory10K|DraftMutationDirectorySize|ReplacePrivateDraftFile)$' \
    1x \
    5
  run_group \
    reference-encoding \
    'compact versus legacy JSON message reference encoding, and decoding a 64-byte token payload' \
    ./internal/mailref \
    '^Benchmark(ReferenceEncoding|DecodeTokenPayload)$' \
    50x \
    5
  run_group \
    imap-wire \
    'one short IMAP response line without literals' \
    ./internal/transport/imapclient \
    '^BenchmarkLogicalLineShort$' \
    50x \
    5
  run_group \
    private-state \
    'reading a 64 KiB private state document' \
    ./internal/privatefile \
    '^BenchmarkReadPrivateDocument64KiB$' \
    50x \
    5
  run_group \
    cli-inputs \
    'reading a 64 KiB regular invocation input file, paginating a 200-entry catalog that fits one page, rejecting a 150000-item batch input, capabilities for messages.get with schemas or output schema, admitting 100 completed batch read items, and decoding 1 MiB and 15 MiB draft JSON input' \
    ./internal/cli \
    '^Benchmark(ReadInvocationInput64KiB|PaginateCatalogSinglePage|ReadBatchInputOversized|CapabilitiesForCommand|BatchReadAdmission|DraftInputDecode)$' \
    50x \
    5
  run_group \
    store-parsing \
    'mailbox cache XML, mailbox URLs, list cursors, sync worker limits, HTML text, MIME aggregate budget, a large HTML alternative, search text representations, message reference encoding, the binary Mail preferences plist and the header identity comparison of messages new' \
    ./internal/mailstore \
    '^Benchmark(ParseMailboxCacheXML|ParseMailboxURL|ListCursorEncoding|SyncStatusWorkerLimits|HTMLToText|ParseMIMEAggregateBudget|ParseLargeHTMLAlternative|SearchTextRepresentations|MessageReferenceEncoding|LoadActiveAccountURLsBinary|MissingByHeaderIdentityOldDate)$' \
    5x \
    5
  run_group \
    generated-store-reads \
    'generated fixture stores: a 100-message list page, an enriched 25-message page and repeated local state loads' \
    ./internal/mailstore \
    '^Benchmark(ListMessagesGenerated100|EnrichedPage25|RepeatedLocalStateLoads)$' \
    5x \
    5
  run_group \
    sender-identities \
    '50000 generated sender identities; bounded and unbounded account listing and identity loading' \
    ./internal/mailstore \
    '^Benchmark(ListAccountsSenderIdentity50K|LoadSenderIdentities50K)(Unbounded)?$' \
    1x \
    5
  run_group \
    store-reads \
    'generated 600-message two-account store (local Mail store with MAILCLI_BENCH_PERSONAL_STORE=1); account, mailbox and INBOX lists, metadata and body search, a one-result search for an absent term, exact count and retained heap' \
    ./internal/mailstore \
    '^Benchmark(ListAccounts|ListMailboxesGmail|ListMessagesGmailINBOX25|SearchMetadataSubject|SearchBodySmallINBOX|SearchBodySmallINBOXExactCount|SearchBodyLargeStore|SearchBodyRareLimitOne|SearchBodyHeapRebound)$' \
    3x \
    5
  run_group \
    mirror-source \
    '64-byte and 40 MiB mirror source readers over 8 MiB partial fetches, and a 128 KiB whole-message FETCH, on a loopback fake server' \
    ./internal/transport/imapclient \
    '^Benchmark(MirrorSourceReader40MiB|MirrorSourceReaderSmall|FetchMessageUnaffected)$' \
    1x \
    5
  run_group \
    mailbox-resolution \
    'one local path against a 1000-folder IMAP catalog, and every path of a 512-folder account as sync --check resolves them' \
    ./internal/transport \
    '^BenchmarkResolveMailboxPath$' \
    5x \
    5
  if [[ "$(uname -s)" == Linux || "${LIST}" == true ]]; then
    run_group \
      linux-mirror-extended \
      'generated mirrors of MAILCLI_BENCH_MIRROR_MESSAGES messages (default 512): search with and without a usable FTS term, the hit-driven start against the date walk, short terms, header and flag filters, inventory write, unread totals and storage size; two unchanged index passes against catalogs of 1, 3 and 10 accounts' \
      ./internal/mailstore \
      '^BenchmarkLinuxMirror(Scale|ScaleMetadata|HitThresholds|ShortTerms|ProfileVerifications)$' \
      1x \
      3
  fi
fi

if [[ -n "${SELECTED_GROUP}" && "${SELECTED_GROUP_FOUND}" != true ]]; then
  printf 'Unknown performance evidence group: %s\n' "${SELECTED_GROUP}" >&2
  exit 2
fi
