# MailCLI Documentation

This manual is the complete reference for MailCLI.
The first chapters cover installation and daily use; the later chapters specify each subsystem's contract.
`mailcli capabilities` is the machine-readable authority. `--json` alone lists commands and limits, `--for ID --schemas` adds parameters, and `--errors all` returns every error code.

- [Overview](#overview)
- [For agents](#for-agents)
- [Install and update](#install-and-update)
- [Setup](#setup)
- [Commands](#commands)
- [Workflows](#workflows)
- [Output contract](#output-contract)
- [Errors and recovery](#errors-and-recovery)
- [Limits](#limits)
- [Reading and search](#reading-and-search)
- [Drafts and composition](#drafts-and-composition)
- [Sending](#sending)
- [Visible handoff](#visible-handoff)
- [Mailbox mutations and batch](#mailbox-mutations-and-batch)
- [Accounts and bindings](#accounts-and-bindings)
- [Mail.app integration](#mailapp-integration)
- [Security](#security)
- [Linux](#linux)
  - [Installation and updates](#linux-installation-and-updates)
  - [Account setup](#linux-account-setup)
  - [OAuth authorization](#linux-oauth-authorization)
  - [Mail storage](#linux-mail-storage)
  - [Backup and recovery](#linux-backup-and-recovery)
  - [Synchronization](#linux-synchronization)
  - [Foreground synchronization and diagnostics](#linux-foreground-synchronization-and-diagnostics)
  - [Offline reading](#linux-offline-reading)
  - [Search](#linux-search)
- [Platform and compatibility](#platform-and-compatibility)
- [Release and distribution](#release-and-distribution)
- [Architecture](#architecture)
- [Development](#development)

## Overview

MailCLI reads accounts configured in Apple Mail on macOS. On Linux, it connects directly to an IMAP account and maintains a local mirror. Both platforms support local review drafts, SMTP sending and IMAP mailbox changes.

- On macOS, reads, searches, raw source and attachments come from Mail's Envelope Index and `.emlx` sources without Apple Events.
  Complete local reads need no Mail.app process, no network and no provider credentials.
- On macOS, Mail.app can stay closed: reading, finding new mail, changing, drafting and sending mail work without it. Only the `sync` refresh, `doctor --live`, the fallback listing and the visible handoff use it (see [Mail.app integration](#mailapp-integration)).
- Missing content can require targeted IMAP hydration; local inbox coverage does not prove remote freshness.
- Mark, move, copy and delete run over IMAP and return typed server evidence.
- Reviewed drafts are sent over SMTP with a Sent copy over IMAP; an accepted submission is never repeated.
- On macOS, MailCLI has no mail index of its own. It caches excerpts fetched over IMAP, at most 1,000 runes each. On Linux, it keeps its own SQLite mirror, and `sync --watch` updates it in the foreground.
- Every data-bearing command returns one versioned JSON envelope with typed errors; `next` is present when a follow-up step exists (every failure and the successful states listed under [Next action and guidance](#next-action-and-guidance)).

JSON is the default for pipes and files, human text for terminals.
Explicit `--json` or `--human` overrides `MAILCLI_OUTPUT=json|human`.
Help remains human text; machines discover the contract through `capabilities`.

## For agents

1. `mailcli capabilities --for <id> --json` returns the effects, confirmations, dependencies, result states and limits of the commands a workflow needs.
2. `mailcli capabilities --for <id> --output-schema --json` adds full parameter schemas, `schema.output` trees and their reachable definitions for parsing the data of a successful command. Use `--outputs` for the additional failure-only data fields, envelope/error definitions and command error catalog.
3. The error catalog `data.capabilities.error_codes` (published with `--for ID --outputs`, or complete with `--errors all`) gives each code's meaning, emitting commands and guidance: `phase`, `effect_certainty`, `retryability`, `replay_allowed` and the recommended `next` action.
   A live envelope's `error.guidance` and `next` stay authoritative.
4. Cache the contract per `data.capabilities.contract_sha256`.
   `mailcli version --json` returns the same digest without the contract, so a cache check costs one small read; reread the contract when it differs.
   `mailcli capabilities --outputs --json` exports the output contract of every command. The error catalog comes separately from `--errors all`.
5. Reply matching: `mailcli messages search --after 2026-09-01 --with-threading --json`, follow `data.page.next_cursor`, and match each sent Message-ID against `summary.in_reply_to[]` and `summary.references[]`. Add `--with-excerpt` only when the IDs leave a relation open or content is requested.
   The sender domain is only a candidate; `threading_complete:false` means unknown.
6. On macOS, never open Mail.app yourself and never call it a requirement for sending. List new mail with `mailcli messages new --json`; its server refs serve reading, replying, forwarding and mailbox changes. Only the `sync` refresh, `doctor --live` and the fallback listing report `mail_not_running`; ask the user before opening Mail.app for one of them.

Never invent refs, attachment IDs, cursors or reviewed revisions; obtain them from MailCLI output.
Follow `schema_ref.resolve` with the same executable for exact parameter contracts, or add `--schemas` to inline them.
The companion skills route intents to platform-specific commands and guides. See [Agent skill](#agent-skill).

## Install and update

On macOS, install the latest release with the HTTPS bootstrap in the repository README, or build a verified source checkout with `./scripts/build/install-local.sh`.
Both paths install the matching binary and companion skill together; the binary defaults to `~/.local/bin/mailcli` and the skill to `~/.agents/skills/mailcli`.
An agent host must discover that skill directory or a supported link to it.
`mailcli update` verifies and installs the latest signed release with rollback. The macOS updater also refreshes the canonical skill installation.
`mailcli update --check` fetches only the release metadata and reports `update_available`; it never downloads, locks, installs or changes the contract identity.
Check an installation with `mailcli version --json` and `mailcli doctor --json`.
[Release and distribution](#release-and-distribution) specifies signing, verification, rollback and destination rules.
See [Linux installation and updates](#linux-installation-and-updates) for standalone Linux binaries, verification and skill installation.

### Agent skill

The macOS skill source is `skills/mailcli`. The standalone Linux skill source is `skills/mailcli-linux`. Each package has a `SKILL.md` entrypoint, platform-specific agent metadata and local operational guides.
Agents read the guide for the current action and request `capabilities --for COMMAND_ID --json` for one command or `capabilities --for ID,ID,... --json` for a known multi-command workflow; family discovery is for an unknown command set.
Both installers put the matching skill in `~/.agents/skills/mailcli` by default. On Linux, `--no-skill` skips it (see [Linux installation and updates](#linux-installation-and-updates)). Start a new agent session after installation. Hosts that discover this directory, including Codex, can use the installed skill directly.

For Claude Code, create a link to the installed skill in its personal skill directory. This command checks that the target skill exists and the Claude entry is unused.

```sh
test -f "$HOME/.agents/skills/mailcli/SKILL.md" &&
  mkdir -p "$HOME/.claude/skills" &&
  test ! -e "$HOME/.claude/skills/mailcli" &&
  test ! -L "$HOME/.claude/skills/mailcli" &&
  ln -s "$HOME/.agents/skills/mailcli" "$HOME/.claude/skills/mailcli"
```

The link follows updates to the installed skill. macOS self-update refreshes the canonical skill when MailCLI manages it; a locally edited skill stops the update before any change (see [Installer](#installer)). Linux self-update refreshes an unchanged managed skill and preserves a binary-only installation or a locally edited skill. See [Linux installation and updates](#linux-installation-and-updates) for custom paths and recovery.
`./scripts/tests/report-skill-drift.sh` compares the default installation with the checkout's skill for the current host. Use `--repository PATH --installed PATH` for a specific package or installation. The comparison reports match, missing, mismatch or unstable state.

### Uninstall

Keep this order. MailCLI's data records which credentials belong to which account, so delete the credentials first. On Linux, stop any `sync --watch` process or service before you start.

1. Delete the stored credentials.
   On macOS, run `mailcli send setup --account ACCOUNT_REF --from ADDRESS --remove` for each stored password.
   On Linux, run `mailcli accounts remove --account ACCOUNT_REF --confirm` for each account. If it reports `account_credential_retirement_pending`, finish that cleanup as described in [Linux account setup](#linux-account-setup) before you continue.
2. Delete MailCLI's data. This also deletes drafts you haven't sent.
   On macOS, delete `~/Library/Application Support/MailCLI` and `~/Library/Caches/MailCLI`.
   On Linux, delete `~/.config/mailcli`, `~/.local/share/mailcli`, `~/.local/state/mailcli` and `~/.cache/mailcli`, or the `mailcli` folders in your own XDG directories. The local mail copy can hold messages that no longer exist at your provider.
3. Delete the program and the skill: `~/.local/bin/mailcli`, `~/.agents/skills/mailcli` and any link to the skill, such as `~/.claude/skills/mailcli`.
4. Revoke the app-specific password or the OAuth access at your provider, if nothing else uses it. MailCLI deletes credentials only on your computer.

To keep your accounts, mail and drafts for a later installation, do only step 3.

## Setup

The steps in this section require macOS 15 or later on Apple silicon, `/System/Applications/Mail.app`, `/usr/bin/osascript` and at least one account already configured in Mail.app. For native Linux profiles, see [Linux account setup](#linux-account-setup).

The installer creates missing binary and skill directories, including `~/.agents/skills`; it installs no SQL database and does not configure Mail accounts or grant permissions. On first use, the bundled skill directs the agent to its setup guide and `mailcli doctor --json`. An absent Mail directory or a readable directory without a generation returns `mail_store_not_initialized` with `next.do:ask_user`: ask the user to open Mail.app, configure the intended account and finish its initial download, then rerun doctor. Inaccessible directories, incomplete stores and unsupported generations keep their distinct failure evidence. Let the user choose among discovered accounts when their intent is ambiguous; never create Apple's store or guess account settings. Existing working installations need no setup rerun.

1. Grant Full Disk Access to the process hosting MailCLI (Terminal, an IDE or an agent host) so it can read `~/Library/Mail`.
   This one permission enables all zero-Apple-Events reads; IMAP mutations and `sync --check` also need it for local identity and comparison data.
2. Run `mailcli accounts list --json`, then `mailcli mailboxes list --account ACCOUNT_REF --json` to discover opaque refs.
3. For direct sending, IMAP mutations and hydration, run `mailcli send setup --from me@example.com` locally once.
   It stores an app-specific password in the macOS Keychain at a no-echo prompt; MailCLI never asks for passwords in chat.
   It also binds the one account whose sender identity is that address; no or several matches fail before the prompt with `account_identity_missing` or `account_binding_ambiguous`, and `--account ACCOUNT_REF` selects the account explicitly.
   For an alias use `--account ACCOUNT_REF --from ALIAS` and, when needed, `--credential-account LOGIN`.
   Gmail and iCloud domains have built-in endpoints; other domains need an account binding with validated explicit SMTP and IMAP endpoints (see [Accounts and bindings](#accounts-and-bindings)).
   Unsupported providers fail before network access or credential storage.
4. Automation permission (control Mail in System Settings) is needed only for `doctor --live`, targeted fallback listing when the store cannot open, and `sync` without `--check`.
   macOS may show a one-time consent prompt when one of them first sends an Apple Event.
5. Visible handoff needs Mail.app as the default email application and a human check of the resulting compose window; it never sends.

Sending and direct transport-claim reconciliation need no Mail-store or Automation permission; the first Keychain read of each installed binary, so again after an update or rebuild, shows a macOS consent prompt, and Always Allow keeps the approval for that binary. A command waiting on the prompt ends with `operation_canceled` or `operation_timeout` on Ctrl-C, SIGTERM or its deadline.
Accessibility and Screen Recording are never required.
When a permission is missing, `doctor` returns the exact System Settings remediation.

## Commands

Examples use discovered refs and absolute paths chosen by the caller.
They illustrate syntax, not authorization to send, delete, install or change mail.
Each listed output key is under `data`; conditional evidence can also appear on a failed envelope.
All commands share the [Output contract](#output-contract); the selected capability schema lists every flag, field registry and incompatible combination.

### Discovery and maintenance

- `capabilities`: discover contracts; main flags `--for`, `--schemas`, `--output-schema`, `--outputs`, `--errors`, `--limits`.
  `--output-schema` requires `--for` and returns inline parameters, output/field variants and only the definitions that success data reaches; it excludes `--outputs`, `--errors` and `--limits`.
  `--outputs` adds every selected command's `schema.output` tree and shared `$defs`. With `--for`, it also adds the error catalog of those commands.
  `--errors CODE[,CODE]` returns only the catalog entries of those codes (about 1 KB per code instead of the 8 to 55 KB of `--outputs` for one command); `--for` restricts the commands inside each entry, and an unknown code, or one the selected commands cannot emit, is an `invalid_argument` error naming it.
  Example: `mailcli capabilities --for messages.get --json`.
  Output: `capabilities`.
- `version`: inspect installed identity; main flag `--json`.
  Example: `mailcli version --json`. Output: `name`, `version`, `contract_sha256`.
- `doctor`: inspect local setup and readiness. On macOS it checks the Mail store, permissions and optional Mail.app access. On Linux it checks the mirror, trust bundle, storage and configured credentials. The main flags are `--live` and `--diagnostics`. Linux accepts `--account` and can authenticate the selected endpoints in live mode. See [Linux diagnostics](#linux-foreground-synchronization-and-diagnostics).
  Example: `mailcli doctor --json`. Output: `checks`, `timings`.
- `update`: verifies the Ed25519 signature and checksum, then installs the binary with rollback. On macOS it also refreshes the canonical skill and stops before any change when that skill is not MailCLI-managed. The main flags are `--check` and `--json`. A check reports `update_available` and leaves `updated` false.
  Example: `mailcli update --check --json`. Output: `update_result`.
- `sync`: ask Mail.app to synchronize on macOS or advance the standalone mirror on Linux. On macOS this refresh needs the running Mail.app; `messages new` lists new mail without it. The `--check` mode compares local and server observations over IMAP. The main flags are `--account`, `--check` and `--require-complete`. See [Linux synchronization](#linux-synchronization) for inventory evidence and index-only work.
  Example: `mailcli sync --check --account ACCOUNT_REF --json`.
  Output: `sync_check` or `sync_result`.
- `restore.begin`: initialize a new reference epoch in a verified Linux cold copy. The main flags are `--data-root`, `--expected-store-id` and `--confirm`. See [Linux backup and recovery](#linux-backup-and-recovery).
  Example: `mailcli restore begin --data-root /home/USER/recovery/data/mailcli --expected-store-id STORE_ID --confirm --json`. Output: `restore_begin`.
- `send.setup`: store or remove the password for the bound account. The shared main flags are `--from`, `--account` and `--remove`. On macOS, use `--credential-account` and the host and port flags for explicit bindings. On Linux, the command uses the saved profile endpoints and credential backend.
  Example: `mailcli send setup --from me@example.com`.
  Output: `send_setup`, conditional `partial_effects` and Linux `account_change`.

### Account and mailbox discovery

- `accounts.list`: list accounts and sender identities with `identity_coverage`, `direct_ops_supported` and `direct_ops_reason`. macOS can derive identities from a bounded Sent-history scan. Linux reports configured identities, enabled state, current revision and the saved per-protocol readiness observation. The main flags are `--limit`, `--cursor` and `--max-bytes`.
  Example: `mailcli accounts list --json`.
  Output: `accounts`, `complete`, `identity_coverage_complete`, `page`.
- `accounts.setup`: preview provider settings or configure a standalone Linux account. The main flags are `--discover`, `--input` and the dedicated credential descriptors. Updates require `--account` and `--expected-revision`. See [Linux account setup](#linux-account-setup) for endpoint confirmation, SMTP-only changes and credential delivery.
  Example: `mailcli accounts setup --input /absolute/path/account.json --credential-store vault --vault-mode interactive`.
  Output: `account_change` or a read-only `provider_discovery` result.
- `accounts.authorize`: configure or renew OAuth for a standalone Linux profile when the binary has a qualified Google or Microsoft registration. The main flags are `--provider`, `--address`, `--account`, `--expected-revision` and `--protocol`. JSON mode needs explicit consent through `--show-challenge` to display short-lived instructions on stderr. See [Linux OAuth authorization](#linux-oauth-authorization).
  Example: `mailcli accounts authorize --provider google --address me@example.com`.
  Output: `account_change` with separate IMAP and SMTP readiness.
- `accounts.remove`: disable a standalone Linux account and retire its owned credentials. The main flags are `--account` and `--confirm`. See [Linux account setup](#linux-account-setup) for retained local data and recovery evidence.
  Example: `mailcli accounts remove --account ACCOUNT_REF --confirm --json`.
  Output: `account_change`.
- `vault.unlock`: unlock a Linux interactive vault from the protected terminal. The main flags are `--account`, `--scope` and `--ttl`. See [Linux account setup](#linux-account-setup) for the session and user lifetimes.
  Example: `mailcli vault unlock --account ACCOUNT_REF --ttl 15m --json`.
  Output: `vault` with the account reference, scope and TTL.
- `vault.lock`: remove a cached Linux vault identity from the selected keyring. The main flags are `--account` and `--scope`.
  Example: `mailcli vault lock --account ACCOUNT_REF --scope user --json`.
  Output: `vault` with the account reference and locked scope.
- `vault.generate-service-key`: create a private Linux service-vault identity in a new file. The main flag `--output` selects the new path inside an owner-private directory.
  Example: `mailcli vault generate-service-key --output /absolute/private/mailcli.age --json`.
  Output: `vault` with the public recipient and private file path.
- `mailboxes.list`: recursively list mailboxes with stable account-relative paths in account-reference then path order; main flags `--account`, `--limit`, `--cursor`, `--max-bytes`.
  Example: `mailcli mailboxes list --account ACCOUNT_REF --json`.
  Output: `mailboxes`, `page`.
- `mailboxes.resolve`: resolve an exact account-relative path, one `--path` per hierarchy level; main flags `--account`, `--path`.
  Example: `mailcli mailboxes resolve --account ACCOUNT_REF --path Projects --json`.
  Output: `mailbox`.

### Message reading and search

- `messages.list`: page the unified inbox or a selected mailbox without loading bodies; main flags `--account`, `--mailbox`, `--limit`, `--cursor`, `--fields`.
  Example: `mailcli messages list --limit 20 --json`. Output: `page`.
- `messages.filter`: apply typed metadata filters and bounded attachment scans through the local store; main flags `--mailbox`, `--sender`, `--recipient`, `--subject`, `--read`, `--attachment`, `--max-messages`, `--max-scan-bytes`, `--exact-count`, `--cursor`.
  Example: `mailcli messages filter --subject invoice --json`. Output: `page`.
- `messages.search`: search metadata and bounded local bodies across the selected scope; main flags `--query`, `--recipient`, `--max-messages`, `--max-scan-bytes`, `--exact-count`, `--cursor`.
  Example: `mailcli messages search --query invoice --json`. Output: `page`.
- Reply metadata on list, filter and search pages is opt-in and read-only.
  `--with-threading` fills `summary.in_reply_to[]`, `summary.references[]`, `summary.from{name,address}` and `summary.threading_complete`. Message IDs keep their brackets and header order. The values come from the bounded header block, read locally or with IMAP `BODY.PEEK[HEADER]`.
  `--with-excerpt` fills `summary.excerpt`, `summary.excerpt_complete` and `summary.excerpt_source` (`local`, `imap-partial`, `unavailable`).
  `--excerpt-length` defaults to 240 runes (1 to 1000). It takes effect only when an excerpt is requested: with `--with-excerpt` on pages and `--fields excerpt` on `messages get`. Alone it is accepted and changes nothing. Search recovery arguments name it only together with `--with-excerpt`.
  The reply-metadata and excerpt keys appear only when their flag asked for them. Without the flag they are absent, not empty. `message_id` is omitted while unknown.
  Naming such a key in page `--fields` without its flag fails with `invalid_argument`: `in_reply_to`, `references`, `from` and `threading_complete` need `--with-threading`, the excerpt keys need `--with-excerpt`. `--fields all` stays valid without either flag.
  Human output shows the same data. With either flag, list, filter and search print one tab-separated row per message instead of a table. Indented lines follow: `excerpt:` (one paragraph, with `source=` and `incomplete` qualifiers), `thread:` (`in_reply_to` and the `references` count) and `enrichment_error:`. Without the flags the output is unchanged.
- Excerpts prefer text/plain over HTML text. They drop `>` quote lines and a signature after an exact `-- ` line, collapse whitespace and cut at a rune boundary.
  HTML-only excerpts use the context-aware incoming HTML limits with at most 256 KiB of rendered text. A conversion failure sets `excerpt_complete:false` and `enrichment_error`, keeps the source provenance and is never cached. Valid empty HTML remains distinguishable. Existing plain alternatives keep precedence, and separate inline parts keep a text boundary.
  Each excerpt reads 256 KiB of local RFC source or less. Larger sources report `excerpt_complete:false`. Only when the local source is partial or missing does MailCLI fetch over IMAP, and never the full body: it fetches the `MIME-Version`, `Content-Type` and `Content-Transfer-Encoding` header fields plus a 64 KiB `BODY.PEEK[TEXT]` prefix.
  A page loads the account's mailbox list once, selects each account mailbox once and fetches all of its IMAP excerpts with one `UID FETCH`. A message the server does not return gets `enrichment_error:"imap_message_not_found"`.
  Excerpts use the server UID from the local Mail store without a server search. When the local mailbox has no UIDVALIDITY, the fetched `Message-ID` must equal the local one. Otherwise the row keeps its local result with `enrichment_error:"imap_message_uid_mismatch"`.
  A successful IMAP excerpt is cached for 30 days under `~/Library/Caches/MailCLI/excerpts`, in owner-only versioned files of at most 1,000 runes. The key is the local store identity, the server UID and, when known, the UIDVALIDITY. Later pages serve the entry with `excerpt_source:"imap-partial"` without contacting the server. MailCLI asks the cache as soon as it knows that the local source is partial, before it reads any of its bytes. A complete local source never uses the cache.
  A cache read accepts only a bounded regular file with one complete JSON document in the current version; trailing whitespace is allowed. Entries without the current version or the typed excerpt and complete fields, entries over the rune bound and entries from older text-decoding or completeness policies are ignored and overwritten. Symlinks, FIFOs, expired and corrupt entries are cache misses, and opening a FIFO never waits for a writer.
  Requested keys that stay empty or false mean unknown, not absence.
- A malformed `In-Reply-To` or `References` value keeps every valid msg-id in source order but sets `threading_complete:false`. Discarded text before, between or after IDs, malformed brackets or comments and invalid tokens cannot establish completeness. Whitespace, comma separators and balanced escaped or nested comments remain supported.
  A malformed present From, multiple senders or incompatible duplicate From fields also set it to false and keep the valid sender evidence. Absent optional fields do not imply malformed input. An empty or whitespace-only `In-Reply-To` or `References` field counts as absent, because applicant-tracking systems send them. A comment-only value stays incomplete.
  When a requested read or IMAP fetch fails, the row names the first failure code in `summary.enrichment_error`, for example `imap_timeout` or `raw_source_partial`, and the page still succeeds. The page counts those rows in `page.enrichment_missing`, also with `--fields`, and `next` (`check_state`) points to `messages get` or a smaller `--limit`.
  The optional enrichment can reach its operation deadline after the base page succeeded, while the caller remains live. The page then keeps its refs, order, coverage, cursor and completed metadata. Unfinished requests carry `operation_timeout`, incomplete evidence and, when no source exists, an unavailable excerpt source. After expiry no later chunk, credential lookup, remote call or cache publication starts, and in-flight work is drained.
  Parent cancellation or deadline, a base-read failure and an invalid partial result mapping still fail the operation. A deadline partial names every requested ref in order and returns the canonical deadline sentinel; unrelated or combined errors do not count as deadline-only evidence.
  A page enriches at most four messages at a time, in row order. It may read 8 MiB for excerpts, plus one last chunk. Every local byte counts, even if the row then fails or goes to IMAP. A planned IMAP fetch counts as 64 KiB. A cache hit without a local read costs nothing. When the budget is used up, later rows keep their reply metadata and report `enrichment_error:"enrichment_page_budget_exhausted"`. Fetch those excerpts with a smaller page.
- `messages.get`: read projected metadata, recipients, body and attachment metadata; main flags `--ref`, `--view`, `--fields`, `--export`, `--max-bytes`, `--excerpt-length`.
  Its summary carries the threading fields (`get` always reads the header block); `--fields excerpt` and `--fields header_fields` (ordered, unfolded `[{name, value}]`) are opt-in, and `--view full` returns `headers` but not `header_fields`.
  Example: `mailcli messages get --ref MESSAGE_REF --view plain --json`.
  Output: `message`, conditional `content_export`.
- `messages.raw`: return or exclusively export the exact original message, from Apple Mail's store on macOS or the local mirror on Linux; main flags `--ref`, `--export`, `--max-bytes`.
  Example: `mailcli messages raw --ref MESSAGE_REF --json`.
  Output: `raw_source`, conditional `content_export`.
  In human mode a complete local `.emlx` source streams directly to stdout without a second in-memory copy.
- `messages.state`: read server flags over IMAP `UID FETCH` and compare them with the local index; main flag `--ref`.
  Example: `mailcli messages state --ref MESSAGE_REF --json`. Output: `state`.
- `messages.effect`: inspect an exact Linux mailbox effect; main flags `--account`, `--operation-id` and optional `--observe`. See [Linux mailbox mutations](#linux-mailbox-mutations).
  Example: `mailcli messages effect --account ACCOUNT_REF --operation-id OPERATION_ID --json`. Output: `mailbox_effect`.
- `messages.thread`: list a message's conversation members chronologically from the local grouping; main flags `--ref`, `--limit`, `--cursor`, `--fields`, `--max-bytes`.
  Example: `mailcli messages thread --ref MESSAGE_REF --json`. Output: `thread`.
- `messages.new`: compare the newest server messages of a mailbox with the local store over IMAP and list the ones the store lacks; main flags `--account`, `--mailbox` (default `inbox`), `--limit` (1 to 50, default 20), `--require-complete` (exit 3 for incomplete comparison coverage).
  Example: `mailcli messages new --account ACCOUNT_REF --json`. Output: `new_messages`.
- `attachments.list`: inspect received attachment metadata; main flags `--ref`, `--limit`, `--cursor`, `--fields`, `--max-bytes`.
  Example: `mailcli attachments list --ref MESSAGE_REF --json`.
  Output: `attachments`, `content_complete`, `content_source`, `missing_parts`, `page`.
- `attachments.save`: export one decoded received attachment to a new absolute path; main flags `--ref`, `--attachment`, `--output`.
  Example: `mailcli attachments save --ref MESSAGE_REF --attachment ATTACHMENT_ID --output /absolute/new/file.pdf --json`.
  Output: `saved_attachment` (`attachment_id`, `path`, `size`, `sha256`).
  Attachment IDs are deterministic MIME-part paths, also during targeted hydration; saved files hold the decoded part bytes, and `attachments.list` reports media types.

### Local drafts and review

- `drafts.create`: create a local plain, Markdown or safe-HTML review draft; main flags `--input`, `--from`, `--to`, `--cc`, `--bcc`, `--body-file`, `--format`, `--attach`.
  Example: `mailcli drafts create --to recipient@example.com --body-file /absolute/message.txt --json`.
  Output: `draft`.
- `drafts.list`: page local draft summaries; main flags `--limit`, `--cursor`, `--fields`, `--max-bytes`.
  Example: `mailcli drafts list --json`. Output: `drafts`, `page`.
- `drafts.inspect`: read a local draft; main flags `--ref`, `--view`, `--fields`, `--export`, `--max-bytes`.
  Example: `mailcli drafts inspect --ref DRAFT_REF --view full --json`.
  Output: `draft`, conditional `content_export`.
- `drafts.preview`: render the reviewed composition without fetching remote resources; main flags `--ref`, `--preview-format`, `--export`, `--max-bytes`.
  Example: `mailcli drafts preview --ref DRAFT_REF --json`. Output: `draft_preview`, conditional `content_export`.
  `--export /absolute/new/path` writes exactly the bytes of the selected `--preview-format` view and the response then omits `body`; an oversized preview names this export command with the same view. `drafts inspect --ref DRAFT_REF --export PATH` always writes the plain body.
- `drafts.update`: patch a reviewed local draft; main flags `--ref`, `--expected-revision`, `--input`, `--to`, `--cc`, `--bcc`, `--body-file`.
  Example: `mailcli drafts update --ref DRAFT_REF --expected-revision REVIEWED_REVISION --body-file /absolute/message.txt --json`.
  Output: `draft`.
- `drafts.edit`: open a local draft in a human terminal editor; main flags `--ref`, `--editor`, `--editor-arg`.
  Agents use inspect and update instead.
  Example: `mailcli drafts edit --ref DRAFT_REF`. Output: `draft` in JSON mode.
- `drafts.open`: read a stored message or a draft from your mailbox through the same retrieval and hydration path as `messages get`, not a local `draft_*` ref; main flags `--ref`, `--view`, `--fields`, `--max-bytes`.
  Example: `mailcli drafts open --ref MESSAGE_REF --view plain --json`.
  Output: `message`.
- `drafts.adopt`: copy a draft from Apple Mail on macOS or the synchronized Drafts mailbox on Linux into a new local review draft; main flags `--ref`, `--view`, `--fields`, `--max-bytes`.
  Example: `mailcli drafts adopt --ref MESSAGE_REF --json`. Output: `draft`.
- `drafts.discard`: remove only the selected local draft and its claims after confirmation; main flags `--ref`, `--confirm`.
  Example: `mailcli drafts discard --ref DRAFT_REF --confirm --json`.
  Output: no command-specific data field.
- `drafts.prune`: list stale never-sent drafts, expired send receipts and orphaned claim, spool and snapshot artifacts, then optionally delete them; main flags `--older-than`, `--confirm`.
  Example: `mailcli drafts prune --older-than 30 --json`. Output: `prune`.
- `signatures.set`: create or replace one per-account, per-sender draft signature in `signatures.json`; main flags `--input`, `--account`, `--from`, `--format`, `--body`, `--body-file`, `--fields`.
  Example: `mailcli signatures set --account ACCOUNT_REF --from sender@example.com --format plain --body-file /absolute/signature.txt --json`.
  Output: `signature`.
- `signatures.show`: inspect configured per-sender draft signatures, optionally filtered by account or sender; main flags `--account`, `--from`, `--fields`.
  Example: `mailcli signatures show --account ACCOUNT_REF --fields account_id --json`. Output: `signatures`.
  `--fields` (signature list target, `output_projection.signature_list_fields`) on show, set and remove always keeps `account_id`, `from` and `format` and adds `body` only when named; `all` or no `--fields` returns every field.
- `signatures.remove`: remove one normalized per-account, per-sender signature entry from `signatures.json`; main flags `--account`, `--from`, `--fields`.
  Example: `mailcli signatures remove --account ACCOUNT_REF --from sender@example.com --json`.
  Output: `signature`.

### Delivery and visible handoff

- `drafts.send`: submit the exact reviewed revision over SMTP and mirror it to Sent over IMAP; main flags `--ref`, `--expected-revision`, `--confirm`.
  Example: `mailcli drafts send --ref DRAFT_REF --expected-revision REVIEWED_REVISION --confirm --json`.
  Output: `send_receipt`, `send_result`; both name the proven Sent copy in `sent_ref` (see [Sent mirror and evidence](#sent-mirror-and-evidence)).
- `drafts.reconcile`: recover retained transport claims over IMAP, recheck legacy send claims against Sent, or observe a historical native save claim, never sending again; main flag `--ref`.
  Example: `mailcli drafts reconcile --ref DRAFT_REF --json`.
  Output: `send_receipt`, `send_result`, or `saved_draft`.
- `drafts.handoff`: open a visible new-message compose window without sending; main flag `--ref`.
  Example: `mailcli drafts handoff --ref DRAFT_REF --json`. Output: `draft_handoff`.
- `drafts.handoff-reconcile`: record the human-observed outcome of a retained handoff attempt; main flags `--ref`, `--attempt`, `--outcome`, `--confirm`.
  Example: `mailcli drafts handoff-reconcile --ref DRAFT_REF --attempt ATTEMPT_ID --outcome opened --confirm --json`.
  Output: `handoff_reconcile`.

### Reply, organization and batching

- `messages.reply`: create a local reply or reply-all draft bound to the source message; main flags `--ref`, `--input`, `--all`, `--cc`, `--bcc`, `--body-file`.
  Example: `mailcli messages reply --ref MESSAGE_REF --body-file /absolute/reply.txt --json`.
  Output: `draft`.
- `messages.forward`: create a local forward draft bound to the source message; main flags `--ref`, `--input`, `--to`, `--cc`, `--bcc`, `--body-file`, `--include-original`, `--include-attachments`, `--as-attachment`.
  Example: `mailcli messages forward --ref MESSAGE_REF --to recipient@example.com --body "FYI" --include-original --include-attachments --json`.
  Output: `draft`.
- `messages.mark`: change read, flagged or junk state over IMAP and read back the result; main flags `--ref`, `--read`, `--flagged`, `--junk`, `--allow-draft`.
  Example: `mailcli messages mark --ref MESSAGE_REF --read true --json`.
  Output: `message_state`.
- `messages.move`: move to a resolved destination over IMAP; main flags `--ref`, `--mailbox`, `--allow-draft`.
  Example: `mailcli messages move --ref MESSAGE_REF --mailbox MAILBOX_REF --json`.
  Output: `message_state`.
- `messages.copy`: copy to a resolved destination over IMAP; main flags `--ref`, `--mailbox`.
  Example: `mailcli messages copy --ref MESSAGE_REF --mailbox MAILBOX_REF --json`.
  Output: `message_state`.
- `messages.delete`: move to Trash over IMAP after authorization; main flags `--ref`, `--confirm`, `--allow-draft`.
  Example: `mailcli messages delete --ref MESSAGE_REF --confirm --json`.
  Output: `delete_result`.
- `batch`: run an explicit bounded read, attachment-save, mark, move, copy or delete request with ordered item outcomes; main flags `--input`, `--concurrency`, `--max-bytes`, `--confirm`.
  Example: `mailcli batch --input /absolute/request.json --json`.
  Output: `batch_result`. Delete batches also require `--confirm`.

## Workflows

Discover refs before every workflow.
Evaluate only the selected command's conditional dependencies, keep page scope unchanged, and inspect completeness and recovery evidence before assuming success.

1. Triage: list inbox metadata, follow `data.page.next_cursor`, then get `--view plain` for selected refs.
   Do not load every body to select a message; `messages filter --read false` without `--mailbox` lists unread mail across the local store.
2. Conversation: thread around a discovered seed, follow either thread cursor, then read only members needed for the answer.
   The initial page contains the seed.
3. Attachment: list attachments, select a returned ID, save to a new absolute path, and retain byte and hash proof.
   Incomplete discovery is not complete content.
4. Reply: create a reply draft, inspect the full result and its revision, apply authorized updates, then send that reviewed revision only after approval.
5. Send: set up credentials locally, create and fully review a draft, retain `data.draft.revision`, then send with `--expected-revision` and `--confirm`.
   Reconcile uncertain outcomes instead of submitting again.
   To keep the sent message as evidence, pass `data.send_result.sent_ref` to `mailcli messages raw --ref SENT_REF --export /absolute/new/sent.eml --json`. This needs neither Mail.app nor `sync`.
6. Replies: search `--after DATE --with-threading`, follow `data.page.next_cursor`, and match each stored sent Message-ID against both `summary.in_reply_to[]` and `summary.references[]`. IDs decide most cases; `--with-excerpt` reads up to 256 KiB of local source or a 64 KiB IMAP prefix per message, so add it only when IDs leave the relation open or content is requested.
   Treat the domain of `summary.from.address` only as a candidate and `threading_complete:false` as unknown.
   All steps are read-only.

The packaged skill's guides provide the same workflows for agent hosts.

## Output contract

### Envelope and exit codes

Every data-bearing command returns one envelope:

```json
{
  "schema_version": 1,
  "ok": true,
  "command": "accounts.list",
  "data": {"accounts": [], "complete": true, "identity_coverage_complete": true},
  "error": null
}
```

`data` is one flat field union with a stable emitted key order. Most fields belong to one command; shared fields such as `page`, `content_export`, `draft`, `message` and `account_change` keep one meaning in every command that emits them, and envelope-level fields (`finalization`, `store_profile`, `required_bytes`, `limit_bytes`, `measured`) and `projection` can accompany any command.
Times are RFC 3339 with an offset; sizes are bytes.
Envelope Index summaries keep received and sent date presence independently: non-NULL Unix zero is `1970-01-01T00:00:00Z`, negative and positive timestamps render in UTC, and SQL NULL remains an empty string in list, filter, search, detail and observation results.

| Exit | Meaning |
| --- | --- |
| `0` | Success. |
| `1` | Runtime, configuration, Mail.app or operation failure; also missing `--confirm`, failures whose recovery asks for correction, and partial or uncertain effects. |
| `2` | Invalid invocation or caller input rejected during validation, including malformed references and cursors. |
| `3` | An otherwise successful `sync --check --require-complete` or `messages new --require-complete` whose comparison `complete` is false; its JSON keeps `ok:true`, `error:null` and normal result evidence. |

A partial batch returns `ok:false`, `error.code:"batch_partial"` and exit `1` while preserving every item's evidence.

### Output mode and arguments

Output mode is resolved before initialization: explicit global `--json` or `--human` overrides `MAILCLI_OUTPUT=json|human`; otherwise pipes and files receive JSON and terminals receive human text.
Global flags work before or after command words and options; option values and operands after `--` remain data.
Boolean `=false` selects the opposite mode, repeated matching modes are accepted, and conflicting modes or a nonempty invalid environment value return `invalid_argument` with exit `2` (conflicts in a JSON envelope, other mode errors in the selected mode).
Each invocation runs the Go garbage collector at `GOGC=200`, which made one-shot body search measurably faster for a few MiB more peak memory; a `GOGC` environment variable, including `off`, replaces that default.
Help (`help`, `-h`, `--help`) stays human text with aligned long options, semantic placeholders and readable defaults.

Each single-reference command accepts canonical `--ref REF` or one positional `REF` before or after options.
Repeated `--ref` flags and a positional ref must be identical; missing, empty, conflicting or excess references return `invalid_argument` before dispatch, and `--` ends option parsing.
Message and local-draft references keep their distinct semantics; `messages.search` keeps its separate query operand.
Standard input accepts structured JSON payloads for long bodies and recipient lists, avoiding shell quoting problems.
Draft JSON, draft body files and batch input honor caller cancellation before dispatch. Standard input waits without an added input timeout; cancellation is checked while polling readiness, without closing stdin, changing its descriptor flags or leaving a background reader. Explicit input paths must resolve to regular files, including regular-file symlinks; use `-` for piped streams. Local reads check cancellation between bounded chunks.
Draft and batch JSON require one object of at most 16 MiB with unique, exact-case schema keys.
Duplicate keys (also escaped duplicates, even with identical values), case aliases, unknown fields, invalid value shapes and trailing documents return `invalid_input` (exit `2`) before draft mutation or batch dispatch; diagnostics name the field or container and byte location without echoing values.
The same boundary validates create, update, reply, forward and editor output. Each command defines the effect of omitted and empty fields in [Drafts and composition](#drafts-and-composition). Draft attachment entries are path strings.

In JSON mode a missing subcommand for `accounts`, `mailboxes`, `messages`, `attachments`, `drafts` or `send` returns `invalid_argument`, and an unknown subcommand returns `unknown_command`.
Both use exit `2`, keep usage text off stderr and include `error.valid_subcommands` in stable command order; unknown subcommands name the family in the envelope `command` and add `error.data` with `requested` and the same `choices`.
A command also runs in its published dot form: `mailcli messages.raw --ref REF --json` is `mailcli messages raw --ref REF --json`. Only the first argument that is not `--json` or `--human` is expanded, and only when its first segment is a command family. An unknown top-level command returns `unknown_command` with the available first command words in `error.valid_subcommands` and `error.data.choices`. An unknown `capabilities --for` selector returns `invalid_argument` with `error.data.choices`: the IDs of the named family, or every top-level command and `FAMILY.*` selector.

Human output is concise; bodies and raw MIME appear only when requested.
`messages get` and `drafts open` replace terminal controls (C0/C1, DEL, ESC, BEL, CR) and Unicode line and paragraph separators with spaces in every human detail field and diagnostic; body text keeps LF and TAB.
This presentation policy never modifies stored mail, JSON values, normalized exports or exact raw output.

### Projections and output budget

On Linux, empty local list and search pages can include a coverage `reason` and `suggested_command`. Setup is suggested when no profile exists, and sync when a receiving account has no observed inventory. A verified empty inventory needs no setup or sync. The read itself stays local.

`messages get` defaults to the `metadata` view, which returns `summary` (with `attachment_count`), `to`, `cc`, `bcc` and `reply_to` from the header block only.
Attachments and content state (`attachments`, `content_source`, `content_complete`, `missing_parts`, `hydration`) come with `--view plain`, `--view full` or `--fields`.
`--links full|host|none` (batch read items and `defaults` accept `links` too) reduces the URLs in the returned `content`: `host` replaces every HTTP or HTTPS URL of 40 or more characters by `<host>`, `none` removes all HTTP and HTTPS URLs (the scheme in any letter case; `mailto:`, `ftp:` and bare `www.` addresses stay) together with the ` (url)` suffix of a link label, and both collapse runs of blank lines; the default `full` and every `--export` keep the complete body.
`drafts inspect` defaults to its `metadata` view, which keeps identity and operation-state evidence while omitting bodies.
`drafts create`, `drafts update`, `drafts edit`, `messages reply` and `messages forward` default to the canonical plain draft body; `--view plain` omits draft source and HTML variants, and `--view full` includes every stored representation.
`attachments list` defaults to attachment metadata; `messages raw` has only its `full` view.
Raw JSON strings require valid UTF-8 and round-trip the exact RFC source bytes, including literal U+FFFD. Invalid encoding returns `raw_source_invalid_utf8` without repaired source data; stream arbitrary bytes with `mailcli messages raw --ref REF --human` or save them with `mailcli messages raw --ref REF --export /absolute/new/path --json`. Local and server refs follow the same rule.
`--fields` selects exact JSON field names; `all` selects the complete target registry and stands alone.
Combining `--fields` with `--view`, an unknown field, or a view unsupported by the target fails with `invalid_argument` before retrieval or mutation.
Hydration recovery for `messages get` and `drafts open` retains the validated invocation arguments, including projection, link, excerpt, budget and export options; recovery guidance never executes the retry itself.
Nine target-specific field registries drive validation, embedded schemas and `data.capabilities.limits.output_projection`, including `draft_list_fields`, `list_page_fields`, `search_page_fields`, `thread_page_fields` and `signature_list_fields`; batch read input uses the message registry.

Linux summaries qualify `attachment_count` with `attachment_count_state`. Only `verified` establishes an exact count. An `unknown` zero can mean that the MIME structure has not been fully observed. A Mail.app fallback row whose attachment read failed also reports `unknown`.

`messages.list`, `messages.thread`, `messages.filter` and `messages.search` accept `--fields` for `sender`, `subject`, `date_received`, `date_sent`, `message_id`, `read`, `flagged`, `junk`, `deleted`, `flags_state`, `size` and `attachment_count`; filter and search also accept `snippet`, and pages can select `conversation_id`, `server_truth`, `staleness_note`, `mailbox_ref`, `account` and, with their flag, the reply-metadata and excerpt keys. `account` appears only when the store knows the message's account: on Linux for every list, thread, filter and search row, on macOS for unified inbox rows.
Every projected message keeps `ref` and the named fields (`mailbox_ref` and `account` only when named; reply metadata and excerpts also when `--with-threading` or `--with-excerpt` was given). A nonempty `enrichment_error` remains an evidence peer in narrowed pages. A nonempty `flags_state` accompanies selected `read`, `flagged` or `deleted` as their evidence peer; local-only summaries omit it, except Mail.app fallback rows whose flag read failed (`unverified`). Filter and search keep the complete coverage object, and `next_cursor` appears only when continuation is available.
Thread projection selects fields within `data.thread.messages` while retaining the seed `ref`, `conversation_id`, `truncated` and both available cursors. For example, `messages thread --ref MSG_REF --fields ref,subject --json` returns compact members; omitting `--fields` or selecting `all` keeps complete summaries. Thread field selection adds no header reads, excerpts or RFC threading enrichment, so `thread_page_fields` omits the reply-metadata and excerpt keys; `messages get` reads them for one message.
Draft JSON lists (`content_diagnostics`, recipients, attachments) and `missing_parts` are `[]` when empty, never `null`.
Draft-list `--fields` accepts combinations of `age_days`, `created_at` and `updated_at`; the fixed core stays in every healthy summary, `state_error` appears only for corrupt summaries (such a row carries only `ref` and `state_error`, in default and projected JSON alike; human output leaves type, update time and age empty), and capabilities list `draft_list_core_fields` and `draft_list_optional_fields`.

For `messages get --ref MESSAGE_REF --json` and `drafts open --ref MESSAGE_REF --json`, an explicit `--fields` request with only `summary` and header fields reads Envelope Index values plus only the bounded RFC header block; a missing local source with IMAP configured fetches only `BODY.PEEK[HEADER]`.
The default `metadata` view reads only the header block, one bounded `UID FETCH BODY.PEEK[HEADER]` for a message that is not downloaded; `--fields attachments`, `content_source`, `content_complete`, `missing_parts` or `hydration` use the MIME metadata parser without retaining body text or HTML; `content` keeps the full body path.
Human draft opening keeps the full read, and every draft-open projection continues to reject server references before remote reads.

`--max-bytes` defaults to 1 MiB and accepts values through the 64 MiB maximum published in capability JSON.
MailCLI measures the complete encoded envelope before writing it; an oversized response returns exit `1` with `error.code:"output_too_large"` and never truncates content.
The same budget applies to list pages, `drafts list`, `drafts preview` and to `batch --input FILE --json` as a whole envelope.
Every `output_too_large` envelope carries `data.required_bytes`, `data.limit_bytes` and `data.measured`: `exact` is the complete requested envelope length including its newline, while early batch-read overflow reports `lower_bound`. Message list, search, filter and thread pages whose encoded row refs alone exceed the limit, and draft previews whose encoded body alone exceeds it, fail before the response is encoded and also report `lower_bound`.
An oversized list page returns byte evidence and correction guidance without rows or a continuation cursor; an oversized draft list offers a page at half the requested limit that keeps the cursor, fields and any explicit byte budget (at limit 1 no smaller page is offered); an oversized preview offers `drafts preview --ref REF --preview-format VIEW --export /absolute/new/path --json` for its selected view.
JSON output uses one encoder with HTML escaping disabled; JSON control characters stay escaped.
The budget applies to JSON only, not human summaries, and is not a whole-process memory limit.

`messages get`, `messages raw`, `drafts inspect` and `drafts preview` accept `--export /absolute/new/path`.
The exporter creates a mode-0600 hidden file `.mailcli-export-<random>.partial` exclusively in the destination directory, writes the complete normalized body or raw RFC 5322 bytes, verifies path identity, size and SHA-256, and reports only `data.content_export` metadata.
Only then is the file published under the requested name with a hard link that never replaces an existing file (a file that appeared meanwhile fails as an existing destination), and the temporary name is removed; the destination filesystem must support hard links, as for `attachments save`. The requested name therefore never shows partial content; a killed export can leave only the hidden temporary file, which does not block a new export. A later save or export into the same directory removes such stage files of ended processes: only MailCLI's exact stage names, private regular files of the calling user, unchanged for 60 seconds and not locked by a living writer; a filesystem without advisory locks keeps them.
Publication syncs the file and pinned containing directory; copying and digest verification observe caller cancellation between IO steps. A completed export keeps its metadata and `effect_certainty:complete`, `observe_required`, `replay_allowed:false` when output or finalization fails. Failed cleanup that cannot prove removal reports an unknown effect and forbids replay; inspect the destination without deleting a replacement.
A relative, existing or symlinked destination or a non-directory parent fails before retrieval, incomplete normalized content fails without creating an export, and failed hydration keeps `data.message.hydration` while retaining recovered content only when it was not redirected to an export.

### Capability discovery

`mailcli capabilities --json` is the authoritative discovery contract and opens neither the Mail store nor Mail.app.
The outer envelope stays at schema version 1; the nested manifest has `data.capabilities.schema_version:3`.
It reports release identity and, per command, `audience` (`human` for `drafts.edit`, `agent` otherwise), effect class, confirmation requirement, local `store_dependency`, typed `dependencies`, result states and, outside the unfiltered index, `limit_refs` (omitted when empty).
The unfiltered `mailcli capabilities --json` is the discovery index: per command the fields above with `schema_ref` instead of inline schemas and without `limit_refs`, plus the full `limits`; load a command's parameters with `--for ID --schemas`.
Each `dependencies` entry is `{kind,target,condition}`; every published value is listed here, and an empty array means no external dependency.

| Dependency value | Field | Meaning |
|---|---|---|
| `network` | kind | Contacts a remote endpoint. |
| `credential` | kind | Reads or writes a stored account secret. |
| `app` | kind | Starts or drives a local application or system service. |
| `imap` | target | The account's IMAP server. |
| `smtp` | target | The account's SMTP submission server. |
| `github-release` | target | The MailCLI GitHub release feed and its assets. |
| `keychain` | target | The macOS Keychain item of a send binding. |
| `account-credentials` | target | The Linux profile's credential backend: Secret Service collection or encrypted file vault. |
| `oauth-provider` | target | The Google or Microsoft OAuth token endpoint. |
| `provider-discovery` | target | Provider configuration lookup for an address (built-in table, DNS and the optional Thunderbird lookup). |
| `mail-app` | target | Mail.app through Apple Events. |
| `editor` | target | The external editor named by `VISUAL` or `EDITOR`. |
| `system-compose-service` | target | The visible macOS compose window. |
| `always` | condition | Every successful invocation. |
| `if-online` | condition | A Linux mailbox mutation or `messages.state` reaches the server (not a local-only result). |
| `if-online-and-local-source-incomplete` | condition | A Linux read needs content the local mirror does not hold yet. |
| `if-local-source-incomplete` | condition | The local message source is incomplete, or a server ref has none, and targeted IMAP hydration runs. |
| `if-enrichment-source-incomplete` | condition | List, filter and search with `--with-threading` or `--with-excerpt` hydrate missing local sources. |
| `if-local-attachment-bytes-unavailable` | condition | Attachment bytes are missing locally and are fetched over IMAP. |
| `if-local-store-unavailable` | condition | The Mail store cannot answer and Mail.app supplies the data. |
| `if-batch-item-requires-imap` | condition | At least one batch item needs IMAP. |
| `if-sync-check` | condition | `sync --check` compares with the server. |
| `if-sync-default` | condition | A default `sync` asks Mail.app to synchronize. |
| `if-sync-remote` | condition | A Linux `sync` without `--index-only` contacts the server. |
| `if-oauth-online` | condition | An OAuth profile goes online and refreshes its access token. |
| `if-doctor-live` | condition | `doctor --live` runs its live checks. |
| `if-imap-configured` | condition | The profile has an IMAP endpoint to verify. |
| `if-smtp-configured` | condition | The profile has an SMTP endpoint to verify. |
| `if-discovering-provider` | condition | `accounts setup --discover` or an address without explicit endpoints looks up the provider. |
| `if-configuring-account` | condition | Setup stores credentials for a configured profile (not a discovery preview). |
| `if-writing-imap-credential` | condition | Linux `send setup` writes a credential that IMAP also uses and verifies it. |
| `if-writing-smtp-credential` | condition | Linux `send setup` writes the SMTP credential and verifies it. |
| `if-send` | condition | `drafts send` submits the message. |
| `if-smtp-accepted` | condition | SMTP accepted the message and the Sent copy is appended or verified. |
| `if-transport-claim-needs-imap-reconciliation` | condition | A retained transport claim needs the server's Sent mailbox to settle. |

Each `commands[].schema` publishes a stable ID and version (`@v1` except `batch@v2`) with flags, value types, defaults, bounds, enums, required markers, positional arguments and incompatible-input constraints; draft and batch schemas also describe their JSON input and item fields, and the batch schema publishes request-level `defaults` with `view` and `fields`.
Discovery uses one `--for` selector: an exact command ID, comma-separated IDs or a family wildcard such as `--for 'messages.*'`, expanded in canonical order; empty, unknown, repeated and overlapping entries return `invalid_argument`.
`--limits` returns the complete limit set without commands and excludes `--for`.
Scoped output keeps effects, dependencies, confirmations and result states, includes `sync_check_policy` only with `sync` and `draft_save_policy` only with `drafts.*`, and limits `limits` to the keys in the selected commands' `limit_refs`; only a single-command selection returns `data.capabilities.scope`.
Scoped discovery and the unfiltered index publish `schema_ref.resolve` argv instead of inline parameter schemas; run it with the same binary, or request `--for IDS --schemas` to inline them (`--schemas` requires `--for`).
`--outputs`, with or without `--for`, adds each command's `schema.output` tree with `$ref` pointers into `data.capabilities.$defs` (including `$defs.error` and `$defs.envelope`); with `--for` it also adds the selected commands' error catalog. The whole catalog is `capabilities --errors all --json`.
Output nodes omit default values: `data.capabilities.output_defaults` declares them once (`nullable:false`, `always_present:false` and the serialization rule for a node without `description`), and a description appears only where it adds information.
`--for IDS --output-schema` includes the same inline parameter contracts, data output trees and projection variants with only their transitively reachable `$defs`. It describes success data: it omits the command error catalog, the shared envelope/error roots and the shared data fields that any command's failed envelope can carry (`finalization`, `required_bytes`, `limit_bytes`, `measured`) with the error types only they reference; `--outputs` publishes all of them. A command's own failure field remains, such as `partial_effects` of `send.setup`. Evidence types that a command's own data references remain. `--for` is required; `--outputs`, `--errors` and `--limits` are incompatible, while `--schemas` is redundant. Recursive output types remain supported, and the full-contract digest is the same as in every other view.

The error catalog `data.capabilities.error_codes` has one entry per code with `code`, `meaning`, `commands` and `guidance` groups (`commands`, `phase`, `effect_certainty`, `retryability`, `replay_allowed`, `next`); with `--for` it is restricted to the selected commands. `--errors CODE[,CODE...]` looks up single codes and `--errors all` returns every code.
Each platform's catalog lists only codes its runtime can return: the Linux catalogs omit the Mail.app, Keychain, Mail store and macOS send-binding codes.
Catalog guidance is the runtime classification of the bare code; a live envelope's `error.guidance` and `next` stay authoritative because retained evidence can refine them.
Every capabilities view carries the same `data.capabilities.contract_sha256`: SHA-256 over MailCLI's canonical JSON of the complete contract (all commands with parameter and output schemas, shared `$defs`, error catalog and limits; version and digest cleared); `mailcli version --json` reports the same value.
Shared `$defs` keys are snake_case names of the published types, such as `message_summary`.
Agents discover support from capabilities, never by parsing help text.

### Next action and guidance

The schema-1 `next` object appears on every failure and on a successful result with an outstanding claim, incomplete content, degraded account catalog, submitted synchronization, pending local index work, incomplete synchronization coverage or differing synchronization counts; completed results and normal pagination omit it.
A successful Linux `sync --index-only` never routes to a network check: with an account report `gap:"index_pending"` it returns `check_state` with `sync --index-only --json` (without `--rebuild-index`), narrowed to `--account REF` only when exactly one account is pending, and without a pending gap it omits `next`.
Its fields are `do`, `why` (one sentence of 120 Unicode characters or fewer; for `ask_user` it names the concrete user action), optional `command` (a published command ID), optional `args` and optional `wait_seconds`.
Commands and arguments come only from supported recovery builders; absent arguments mean the caller keeps the original invocation or inspects the evidence, never invents a command.

| Evidence, in precedence order | `next.do` |
| --- | --- |
| Cleanup failure, or complete/partial/unknown operation effects | `check_state` |
| Caller cancellation with proven no effect | `stop` |
| Terminal failure with proven no effect | `stop` |
| Environment, credentials, account configuration or permission repair with no effect | `ask_user` |
| `confirmation_required` (the action waits for the user's authorization; exit `1`) | `ask_user` |
| Observation required, missing guidance or an unclassified failure | `check_state` |
| Safe and replay allowed, with no effect | `retry` |
| Input correction required, with no effect | `fix_input` |

Transient or busy safe retries carry `wait_seconds:1`; `search_index_changed` can retry immediately.
Cancellation never produces an automatic retry, and unknown or partial writes always require observation before repair or replay.
A pending send uses the retained `drafts.reconcile` route; a native handoff first uses `drafts.inspect` because its reconciliation needs a human-observed outcome; interactive update recovery needs reviewed stdin and is never emitted as an executable command.
Cleanup failure with a retained draft ref recommends read-only `drafts.inspect`; absent identity keeps generic observation guidance and never permits replay.
A batch's next action never permits replaying successful or uncertain siblings.

Failed envelopes add `error.guidance` with `phase`, `effect_certainty`, `retryability`, `replay_allowed` and `recovery`.
`retryability` is `safe`, `observe_required`, `user_input_required` or `terminal`; `observe_required` and `replay_allowed:false` forbid replay until the retained evidence is checked.
`recovery.action` is `retry`, `observe`, `reconcile`, `correct`, `inspect` or `none`; a recovery `command` and `args` appear only for a supported command schema, and `operation_id` carries durable mutation or send identity.
Detailed guidance, item outcomes, operation IDs and partial-effect evidence stay authoritative beside `next`.

### Finalization

JSON invocations finalize initialization, execution and resource teardown before writing stdout.
A configuration failure before service creation emits one `ok:false` envelope with `error.code:"initialization_failed"` (or a preserved typed initialization code) and exit `1`.
Each invocation owns its direct transport graph; the IMAP pool closes after execution and before the local store.
If teardown fails, `data.finalization` reports `state:"failed"` with `finalization_failed`: a successful command becomes `ok:false` with exit `1`, while an existing command failure stays the top-level error and operation evidence stays in `data`.
Finalization retains every original data value and projection omission; it adds cleanup evidence without rebuilding projected messages, drafts, batches or lists. Typed payload validation still runs before finalization.
Human mode writes cleanup failures to stderr.
`messages raw --ref REF --json` with a source above 64 KiB is the one exception: the source is read once while its UTF-8 validity and encoded length are checked, so reference, read, `raw_source_invalid_utf8` and `--max-bytes` failures still produce a normal failure envelope; the success envelope then streams to stdout before teardown. Up to the smaller of `--max-bytes` and 1 MiB the source stays in memory; a larger source that still fits `--max-bytes` goes to a private, already unlinked temporary file, and a source whose encoded length passes `--max-bytes` is only counted, never stored. A teardown failure after it, or a write or cancellation failure while it streams, writes the error to stderr and exits `1`; output that stopped mid-stream is not a valid JSON document.
stdout write failures stay exit `1` and never fabricate success; an invalid payload is replaced with `serialization_failed`.

## Errors and recovery

Inspect `ok`, `error.code`, `error.guidance`, retained `data` and every batch item.
Follow `next`: a completed, partial or unknown effect requires checking state and never permits blind replay; only explicitly transient no-effect failures permit unchanged replay.
Codes surface verbatim in `error.code`; follow their specific remediation rather than retrying with different flags.
Typed store and transport codes such as `mail_store_unavailable`, `unsupported_mail_store_schema`, `unsafe_message_source`, `local_only_mailbox` and `message_already_trashed` name their condition precisely.
The error catalog lists every code with its meaning and guidance; a group's `recovery` names the observation command the runtime always has for it (`REF` marks the draft reference it fills in), and `mail_access_gate_failed`, `mail_automation_unavailable`, `bridge_cleanup_failed`, `account_binding_changed` and `special_use_mailbox_unresolved` report `ask_user` because only the user can repair them.
Codes that stay `check_state` without a command are generic or evidence-only: `operation_failed`, `store_profile_unverified`, an untyped `hydration_failed` whose origin stays unknown, and `draft_busy` on commands without a draft reference.

Generic codes: `unknown_command` (unrecognized command), `invalid_argument` (wrong flag or operand, exit `2`), `invalid_input` (malformed structured input, exit `2`), `missing_required` (omitted required flag, exit `2`), `confirmation_required` (the action needs `--confirm` after explicit user authorization) and `operation_failed` (runtime failure in store, IMAP, SMTP or Mail.app, exit `1`).
`draft_operation_canceled` means the caller canceled a draft command before completion; `draft_operation_timeout` means its operation deadline expired. Both preserve their context cause, and specific transport or outcome errors keep their original classification. A timeout never claims that the caller canceled, and uncertain writes still require observation before replay.

Pre-effect failures:
identity, binding, store, credential, editor and precondition failures that stop before any external effect (for example `account_disabled`, `keychain_load_failed`, `draft_mutation_confirmation_required`, `message_already_trashed`, `account_binding_stale`) report `effect_certainty:"none"` with `correct` or `inspect` recovery for every command, writes included.
Outcome-uncertain codes keep observation-first guidance.
Transient contention and network failures before any effect (`account_binding_busy`, `prune_state_changed`, `update_busy`, `update_check_failed`, `update_download_failed`, `update_rate_limited`) permit an unchanged retry.
Deterministic refusals before any effect (untrusted or invalid release artifacts, unsupported platforms or capabilities, and state files that fail an integrity check) are terminal: `next.do` is `stop`.
`check_state` with no effect is reserved for cases that need evidence first, such as a revision conflict or a busy draft.

Reads:
read failures are replayable only for explicitly classified transient errors; unknown read failures use `retryability:"observe_required"` with `recovery.action:"inspect"`.
Known Mail-store, account and Mail.app permission or readiness failures set `recovery.action:"correct"` and name the action in `recovery.instruction` (Full Disk Access, account or binding correction, Automation permission, safe Mail.app recovery); no instruction ever directs deleting or replacing the MailCLI access-gate or account-binding file.
A command that fails because the Mail store did not open reports the same error code as `doctor`, with two exceptions: without access to the store, mailbox listing/resolution, selector-based message listing, search and filter answer with their `safe_*_unavailable` code; message changes, `messages raw`, `messages reply`, `messages forward`, `messages new`, `attachments save` and `sync --check` answer `safe_write_unavailable` instead of `store_changed` or `unsafe_message_source`.
The next step follows the cause: missing access asks the user for Full Disk Access or to open Mail once; `mail_store_version_unsupported` asks the user to run `mailcli update` and stops if no newer release exists; `ambiguous_mail_store_generation` asks the user to open Mail and let it finish loading; `unsupported_mail_store_schema` (a damaged store or an unexpected structure) sets `next.do:"stop"`.
Draft-state and mailbox-cache permission causes require correcting file access with no replay; malformed state is terminal.
IMAP certificate and hostname failures keep `imap_connect_failed` but require correcting TLS configuration, never disabling verification; connection refusal, disconnect and timeout stay transient.
`imap_fetch_failed` permits replay only with a preserved network or truncated-connection cause.
`mail_busy`, `mail_automation_timeout` and `mail_process_changed` prove a read was not dispatched or was a read-only probe, so retry is safe.
Origin-ambiguous read errors such as `imap_mutation_failed`, `imap_sent_mailbox_not_found`, `mail_error`, `bridge_cleanup_failed`, `mail_automation_failed`, other doctor or probe failures and internal `invalid_request` require inspection without replay.
`mail_store_path_mismatch` and `content_export_changed` require terminal inspection of the store or export identity.
Retained submission, mutation, APPEND or partial-effect evidence always takes precedence over read classifications.

References and cursors:
`invalid_reference` means a malformed opaque ref, or a server ref for a command that needs a local one; obtain a current ref from the matching listing and never edit tokens.
`stale_reference` means that the ref no longer names its message: the local store changed or, for a change through a server ref, the server moved, deleted or renumbered the message. Nothing was changed; resolve a fresh ref, for server mail with `messages new`. On macOS, reads of an outdated server ref report `imap_message_not_found`, `mailbox_uidvalidity_changed` or `imap_mailbox_not_found` instead.
Message reads decode the ref before reporting an unavailable store, so a malformed ref returns `invalid_reference` with exit `2` and `fix_input`, not a Full Disk Access request.
`next.why` for `fix_input` names a flag only when the error identifies exactly that flag as the one to change (`Fix --ref; error.message has the detail.`), never by reading `error.message`, and otherwise says `Fix the input.`; `error.message` retains the detailed diagnostic. An invalid or stale cursor (`invalid_cursor`, `search_cursor_stale`) on a listing adds that listing as `next.command`, to rerun with its original filters and without `--cursor`; a stale or invalid draft ref on a draft command adds `drafts.list`. A stale message ref gets no command, because its mailbox is not known. Default `stop` quotes `error.message`, selected terminal codes name their outcome (for example `message_already_trashed`: nothing to do), and `check_state` with a recovery command says `Do not replay. Inspect the state with next.command and next.args.`
Unknown flags name the flag as written and list the command's valid flags; canceled and timed-out operations without a more specific code are `operation_canceled` and `operation_timeout`, and validation failures carry no `data.store_profile`. The first SIGINT or SIGTERM cancels the running command, which then finishes its cleanup and reports `operation_canceled`; MailCLI stops capturing signals at that point, so a second SIGINT or SIGTERM ends the process at once.
`ambiguous_reference` means an account or mailbox path did not resolve uniquely; refresh the listing first.
`stale_cursor` means a Mail.app page boundary changed; restart that listing without the cursor.
`account_reference_version_unsupported` needs a compatible MailCLI build; `account_reference_corrupt` and mixed `account_reference_invalid` are terminal catalog-integrity failures.
`imap_message_uid_unknown` requires refreshing the local catalog or a fresh Message-ID-backed ref; `imap_ambiguous_message_id` can stop read hydration before FETCH until one verified UID and UIDVALIDITY resolve.
`raw_source_partial` means no complete raw source was available; finish the download in Mail.app or use targeted IMAP, then retry with a verified complete source.
Definite `messages.get` `not_found` requires a fresh valid ref and supplies no guessed lookup command.
`search_cursor_stale` requires a fresh search without guessed filters or cursor repair; `search_index_changed` is safe to retry; neither retains the original filters for a complete command.
Never treat a missing page or cursor as a successful empty result.

Output size:
`output_too_large` can follow `messages.get`, `messages.raw`, `attachments.list`, `drafts.open`, `drafts.inspect`, a projected draft response or `batch`.
Narrow fields, export complete content, or raise the budget as the guidance says.
When create, update, edit, reply or forward succeeded but the JSON response is too large, the failure reports `effect_certainty:"complete"`, `replay_allowed:false` and `recovery.action:"inspect"` with the saved ref and revision; run the supplied `drafts.inspect` instead of repeating the mutation.
Read-only output limits and rejected writes never gain completion merely from a known ref, and export is suggested only where supported.

Drafts:
a completed draft mutation with a known ref emits `drafts.inspect --ref REF --view full --json`, and `draft_revision_conflict` from `drafts.update`, `drafts.send` or `drafts.reconcile` uses that full view when the ref is retained.
State-only draft recovery uses the default metadata view with `--ref REF --json`.
`draft_busy` proves this invocation made no change and forbids replay; with a retained ref it pairs `retryability:observe_required` with `recovery.action:inspect` and a runnable `drafts.inspect --ref REF --json` that reads without taking the competing lease, otherwise it keeps `recovery.action:observe` without a command.
Revision conflicts require reviewing and merging the competing versions, never copying a revision from an error.

Accounts and Mail.app:
`account_binding_stale` requires inspecting `accounts.list --json` and correcting the binding to an enabled account through `send setup` before retry.
`mail_not_running` comes only from the `sync` refresh, `doctor --live` and the fallback listing. Nothing was started; ask the user before opening Mail.app, then retry the same operation. For new mail use `messages new` instead, and send, read and change mail without Mail.app.
`mail_recovery_required` from Mail.app-gated operations such as default `sync` requires the user to quit and reopen Mail.app; MailCLI has no restart command.

Delivery:
after SMTP acceptance use `drafts reconcile` and never resend to repair Sent.
An unknown handoff requires inspecting Mail.app and explicitly reconciling its attempt.
MailCLI cannot guarantee recipient delivery or close an external window.
[Sending](#sending), [Mailbox mutations and batch](#mailbox-mutations-and-batch) and [Visible handoff](#visible-handoff) specify their phase-aware codes.

## Limits

`mailcli capabilities --limits --json` returns the current machine contract.

| Area | Bound |
| --- | --- |
| Pages | List commands default to 20 items and accept `--limit` values from 1 through 200; JSON responses default to a 1 MiB envelope, `--max-bytes` up to 64 MiB. |
| Search and filter | `--max-messages` defaults to 50,000 candidates, `--max-scan-bytes` to 4 GiB; see [Search](#search) for caps. |
| Drafts | 64 KiB subject, 4 MiB reviewed body, 200 recipients, 100 attachments, 512 MiB attachment bytes. |
| Structured input | Draft and batch JSON one object of 16 MiB or less; batch 100 items. |
| Raw source | 64 MiB per message, local or hydrated. |
| Recovery spool | 1 GiB per accepted message. |
| Sender identity scan | 2,000 Sent messages. |

Wire, discovery, state, transfer and cleanup bounds are specified in their chapters; timeouts are collected in [Timeouts and budgets](#timeouts-and-budgets).

## Reading and search

### Store access

This section describes macOS. On Linux, see [Linux mail storage](#linux-mail-storage).

Mail's local SQLite Envelope Index is the source of truth for reads; MailCLI owns no mail index, copied corpus, refresh state or process-global mailbox cache.
Before SQLite is opened, numeric Mail generation directories are inventoried.
A sole supported `V10` generation is selected; beside a newer generation, `V10` is accepted only when `PersistenceInfo.plist` identifies it as active.
Newer layouts fail with `mail_store_version_unsupported`. Run `mailcli update`; a newer release may support them.
Ambiguous layouts fail with `ambiguous_mail_store_generation`. Open Mail.app, let it finish loading and run `mailcli doctor` again. Never delete folders in `~/Library/Mail`.

The Envelope Index is opened with SQLite `mode=ro`, a private connection cache, `query_only=1` and WAL participation; `immutable`, `nolock`, journal-mode changes and every SQL write are forbidden.
The parent directory is pinned through a descriptor-backed root; parent and database identities are recorded before connecting and compared with `PRAGMA database_list` and device/inode identities after opening.
One verified Mail-store directory descriptor anchors message, mailbox-cache and external-attachment opens, and macOS `O_NOFOLLOW_ANY` rejects a symlink in any descendant component. Nonblocking opens reject FIFOs before reading, without waiting for a writer.
Supported non-Darwin builds validate every component and report root replacement as `store_changed`; `js/wasm` and Plan 9 reject secure Mail-store opens with `unsupported_platform`.

Mailbox catalogs are parsed in-process from bounded, descriptor-opened XML property lists and serve identity matching only while message membership stays live in SQL.
The per-client mailbox catalog cache is bounded to five minutes, clones returned values, and is invalidated on close or configuration changes; malformed or oversized cache files keep typed diagnostics.
EMLX frames require a bounded XML plist trailer with one `plist` root, one `dict`, strict nesting at most 16 levels deep and no trailing content; root version `1.0` is checked when present.
Mail's binary or XML account-ordering preference is read in process through CoreFoundation, bounded to 16 MiB, 4,096 entries and 16 KiB per account URL; non-string entries are skipped and an unreadable entry is refused; the whole store open runs under a deadline of 15 seconds.
The store opens on a command's first store read, not at startup: an argument or flag error, and a command that never reads the store, return without generation discovery, the preference read, the SQLite open or the schema check, and a store failure cannot mask an argument error.
The Envelope Index schema check reads the columns of every required table and the key columns of their indexes in one statement each through the table-valued pragma functions, plus one properties query.
Directory enumeration is never authoritative because Mail can keep stale or partial files: store rows select candidates, safe mailbox mapping resolves sources, and every result reports whether its local content is complete.
Spotlight is not required.

The verified Envelope Index profile is store version `4`, minor version `74003`, WAL journal mode and a valid store UUID, with `3826.700.81` as the verified `last_write_framework_version`.
Required schema properties must be unique and readable, and every required table column and index is capability-checked before the profile is accepted. Damaged files and duplicate, malformed or missing property values fail closed with `unsupported_mail_store_schema` before message queries; another store version and a missing or mistyped column or index fail closed with `mail_store_version_unsupported`. Unknown property keys are ignored.
Index checks follow [SQLite's index metadata contract](https://www.sqlite.org/pragma.html#pragma_index_info): required named-column prefixes must belong to full-table indexes. Additional expression indexes do not block a supported schema, and an expression after the required prefix is allowed. Expression/rowid keys retain their positions and cannot stand in for required columns; partial indexes do not satisfy a full-table requirement.
Required indexes include `server_messages(message)`, which list, search, thread, source and send queries correlate on.
Any other minor version or framework stamp of store version `4` degrades instead of failing once every required column and index verifies: reads continue with the profile marked `unverified`, so a Mail update that only changes the generation keeps MailCLI working until a release verifies it. Still refused, naming the failed check: another store version and any missing or mistyped required column or index (`mail_store_version_unsupported`); a malformed store or minor version (1 to 10 digits) or framework stamp (digits and dots, at most 32 characters) and an invalid store UUID (`unsupported_mail_store_schema`). Generated SQLite/EMLX adapter tests cover this admission; matching schema capabilities alone does not certify unchanged data semantics.
Whenever the invocation has opened the store, every JSON envelope carries `data.store_profile` with `state`, `minor_version`, `supported_minor_version`, `framework_version` and `supported_framework_version`; the unverified state adds `code:"store_profile_unverified"`, human output prints one warning after the command's output, and `doctor` reports the `mail-store-profile` check with the observed and verified profile and advises `mailcli update`.
The degraded state grants no write access, no mutation relaxation and no trust in unverified layout details.

A user reported in [issue #2](https://github.com/Christopher-Schulze/MailCLI/issues/2#issuecomment-6811600561) that listing, filtering, searching and reading work on macOS 27.2.1. Saving attachments was not tested there.

Capability discovery, `version`, `update`, help, unknown commands and subcommands, local draft create/list/inspect/preview/edit/update/discard/prune, sending, credential setup with `--account` or `--remove`, direct transport-claim reconciliation and visible handoff bypass Mail-store configuration, SQLite, the preference read and Mail.app initialization.
Reply and forward creation read the source header block from the Mail store, or over IMAP for a server ref, and write only local draft files; `drafts open` and `drafts adopt` use the local store with targeted IMAP hydration and no Mail Automation; legacy baseline reconciliation uses the Mail store while direct claims do not.

### References and cursors

Account, mailbox, message, recipient, attachment, draft and cursor are typed values.
Message references are opaque and bind the Envelope Index UUID, row identity, message and global identifiers, account, mailbox identity, mailbox path and a short subject fingerprint; the subject text is not part of the ref.
The store revalidates physical identity and mailbox membership before every read or write translation; a changed store, moved message, reused row or mismatched subject returns a typed stale-reference error instead of touching a different message.
The `acct_`, `mbx_`, `msg_` and `cur_` reference prefixes and the `lcur_` store list-cursor prefix are stable; new `acct_`, `mbx_` and `msg_` refs use a short bounded binary payload, refs issued by earlier versions still decode, and malformed or noncanonical payloads return typed reference-validation errors.
`messages new --account` and `sync --check --account` select by decoded account ID across supported legacy, compact and binary encodings, with case-insensitive account matching; returned catalog refs remain canonical. Corrupt or unsupported account encodings retain `account_reference_corrupt` or `account_reference_version_unsupported` before credentials or network access.

Mailbox paths are account-relative arrays internally and escaped display strings externally, which keeps Gmail labels, iCloud folders and identically named nested mailboxes apart.

Message-list cursors remain store/mailbox-bound, filter and search cursors remain store/query-bound, draft cursors remain bound to the draft directory's identity, and thread cursors retain their conversation binding under `data.thread`.
The account, mailbox, and attachment catalog cursors are versioned and bind the command, scope, and ordered stable identities.
Human account and mailbox lists show available continuation as `Next cursor:` in terminal tables or a `next_cursor` tab-separated line in pipes; use its exact value with `--cursor`. Terminal pages omit it.
List and search cursors bind the store UUID, query or mailbox fingerprint, sort anchor, row ID and nullable received-date state; page size is excluded, so a continuation may use a different `--limit`.
Cursors cannot be reused after a store replacement or with different filters.
Pagination is best-effort keyset pagination across invocations, not a persistent snapshot.

### Listing

`messages list --json` defaults to the unified inbox across active accounts.
One SQL statement selects physical and label membership, deduplicates rows and orders received dates descending with row ID as tie breaker; NULL dates come last. Every label path (list, search, unified inbox, sent observation, new-mail comparison, membership checks and account summaries) admits a labeled message only when its physical mailbox URL has the same account authority as the label mailbox; a label row crossing accounts is inconsistent Envelope Index data and is excluded, never projected.
Each item carries its account ref as `account` and its resolved `mailbox_ref`, also under projections.
`sender`, like `reply_to` in message detail, is an exact, parseable address: a name without control characters stays readable UTF-8 in a quoted string (`"Jörg Müller" <j@example.com>`, RFC 6532), a name with control characters keeps RFC 2047 words, and a sender without a name is the bare address.
`--account REF` narrows the inbox or mailbox selection.
`--mailbox` accepts an opaque ref, a case-insensitive role (`inbox`, `sent`, `drafts`, `trash`, `junk`, `archive`) or an exact slash-separated path; roles use proven Sent/Drafts cache attributes and localized role names, never guessed attribute bits, and ambiguity returns `ambiguous_mailbox` with candidate refs.
`messages filter` and `messages search` accept the same selectors; without `--account` a role or path covers the matching mailbox of every account (`filter --mailbox inbox --read false` is the unread inbox of all accounts), with `--account` it covers that account, and two matches inside one account stay ambiguous.
Inbox cursors bind the store UUID, account scope, resolved inbox set and date/row boundary.
Unified inbox and role/path selection require the supported local store and never trigger a global Apple Events scan; an explicit ref keeps the legacy fallback.

### Message detail

Message detail distinguishes normalized plain content, raw source, headers, attachment metadata, `content_source`, `content_complete` and `missing_parts`.
Large bodies, raw MIME and attachment bytes are never included in list responses.
MIME parsing selects one representation from each `multipart/alternative`, keeps mixed-part order, and marks malformed recipient or decoding data incomplete.
Explicit `text/plain; format=flowed` is decoded according to [RFC 3676](https://www.rfc-editor.org/rfc/rfc3676.html): soft line breaks join only within one quote depth, `delsp=yes` removes the soft-break space, space-stuffing is removed and signature separators end a paragraph. Fixed text retains its existing whitespace policy; raw source and attachment bytes are unchanged. Full reads, body search and excerpts use the same flowed-text decoding.
Text in legacy charsets (ISO-8859-x, Windows-125x, Shift_JIS, GB18030, EUC-KR, Big5 and the other encodings known to `golang.org/x/text`) is decoded to UTF-8 for reads, excerpts and body search; an unknown charset keeps its raw bytes and adds `mime-decoding` to `missing_parts`.
Invalid UTF-8 after charset decoding also adds `mime-decoding` and sets `content_complete:false`; JSON or HTML replacement characters never establish complete text. Excerpts retain useful text with `excerpt_complete:false`. Use a raw-source export when the exact source bytes are required.
Attachment transfer-decoding errors and declared `X-Apple-Content-Length` shortfalls mark the message incomplete and list the MIME part path in `missing_parts`; recovered bytes and healthy attachment size and hash evidence remain available.

Parsing uses one aggregate budget per message: 32 MiB of decoded text, 4,096 visited entities, 64 nesting levels, 8 MiB of retained part and header metadata, and 128 MiB of source bytes.
A budget stop keeps validated content, sets `content_complete:false` and records `mime:budget:<resource>` in `missing_parts` (`text_bytes`, `parts`, `depth`, `metadata_bytes` or `raw_bytes`).
Cancellation returns the validated document with `mime:canceled` and preserves the cancellation error.
Raw headers are bounded to 1 MiB.

Received HTML has a 16 MiB source limit, a 262,144-token lexical preflight for dense input, and a post-parse limit of 262,144 nodes and 512 levels.
These are not an exact process-memory cap.
A failed conversion returns no truncated HTML text and adds `mime:html:<stage>` (`source`, `tokens`, `parse`, `tree` or `render`) to `missing_parts`; other valid parts, including a later plain alternative, remain available.
An HTML part is converted only when its text is used: a `multipart/alternative` with a nonempty plain alternative returns that plain text and never converts its HTML alternatives, so their conversion cannot mark the message incomplete.
Incoming `text/html` uses the same semantic conversion as drafts and keeps image `alt` text.

Embedded `message/rfc822` and `message/global` bodies appear in the attachment list even without a filename or disposition; the MIME type and opaque part ID identify them, and `multipart/digest` children without Content-Type use `message/rfc822` ([RFC 2046 section 5.1.5](https://www.rfc-editor.org/rfc/rfc2046#section-5.1.5), [RFC 6532 section 3.7](https://www.rfc-editor.org/rfc/rfc6532#section-3.7)).
Saving such a part keeps the complete encapsulated message after decoding only its enclosing transfer encoding; nested headers and text never merge into the outer identity, body, attachment count or search text.
Embedded structure is validated recursively within the shared budgets, including during search; malformed or missing embedded headers, unsupported nested subtypes, externalized bytes and truncation mark the containing part and message incomplete.
A saved part's size and SHA-256 prove the extracted bytes, not structural completeness; inspect `content_complete` and `missing_parts`.
Multipart containers are never selected in place of leaf part `1`.

### Hydration

Complete local reads never contact Gmail, iCloud, IMAP, SMTP, OAuth or account-login endpoints.
Incomplete content is hydrated with bounded IMAP `FETCH BODY.PEEK[]` over the account's transport without launching Mail.app.
The shared 64 MiB message cap binds local raw-source reads and full-message hydration for reads and attachment saving: oversized local sources and remote literals fail with `raw_source_too_large` before buffering. Sent reconciliation uses the separate composed-message limits described below.
FETCH parses complete logical responses across literal boundaries, accepts UID and BODY in either order, ignores unrelated flag updates, and fails closed on duplicate or contradictory BODY values; an authoritative UIDVALIDITY change during FETCH invalidates the result.
The returned BODY section must match the requested full source, headers or header fields after case and PEEK normalization; unexpected partial offsets fail closed. Excerpts require the requested header fields and one non-NIL text prefix at offset zero, rejecting conflicting or duplicate sections.
FETCH, flag verification and UTF8 ENABLE share case-insensitive OK/NO/BAD completion parsing. Missing or unknown status atoms invalidate the session with `imap_response_malformed`; definite FETCH rejections retain `imap_fetch_failed` and their typed server rejection evidence. Optional UTF8 refusal retains modified UTF-7 fallback; UTF8=ONLY requires confirmed UTF8 enablement.
Source/excerpt FETCH, SEARCH, STATUS and ENABLE allow at most 1,024 logical responses and 4 MiB of aggregate protocol metadata per command, including ignored responses and literal framing. FETCH literal payloads have a separate aggregate allowance: the source cap or twice the excerpt prefix cap per requested UID. STATUS literals count as metadata. Exhaustion returns `imap_resource_limit_exceeded` and discards the session; post-dispatch APPEND uncertainty remains intact.
Large literals spill to private unlinked temporary files instead of the heap, which can add disk I/O latency.

A missing source is recovered through the reference's catalog-to-server UID mapping when it can be checked against the live row and mailbox-local `Info.plist` UIDVALIDITY.
Without that evidence, resolution requires an independent source-derived or reference-bound Message-ID and uses the exact mailbox-scoped search below; subject and sender never establish identity, even for a unique candidate.
Absent both supported identities, `imap_message_uid_unknown` stops before remote dispatch and asks for Mail.app synchronization and a fresh reference. Ambiguity returns `imap_ambiguous_message_id`, stale evidence `stale_reference`, and a renamed server mailbox stays `imap_mailbox_not_found`.
Successful hydration updates the returned reference with the verified UID and UIDVALIDITY.

Message-ID resolution treats UID SEARCH as candidate discovery, then fetches each candidate's `BODY.PEEK[HEADER.FIELDS (MESSAGE-ID)]`, up to 32 candidates per `UID FETCH`, and counts only exact normalized headers; every requested UID must answer exactly once with exactly that section, otherwise the whole verification fails.
Substring candidates are discarded; missing, duplicate or malformed Message-ID headers fail closed, and duplicate matches return `imap_ambiguous_message_id` before any UID becomes a target.
Malformed, zero, overflowing or duplicate UIDs, or more than one SEARCH response, return `imap_response_malformed` and discard the session; a tagged OK without a SEARCH response is an empty result.
Message-ID inputs are normalized once: a bare identifier receives angle brackets, while partially bracketed, empty, whitespace-containing, control-containing or unbalanced input returns `invalid_imap_value` before connecting.

When hydration fails, reads keep parseable local content.
`messages.get` and `drafts.open` return `ok:false`, exit `1`, a typed remote error and the retained partial `data.message`, whose `hydration` object carries `state` (`failed` or `canceled`), `attempted_source`, separate sanitized `local` and `remote` causes and `remediation`.
Human mode prints the retained content and the same diagnostics before exiting `1`.
A canceled hydration stays an error and is never a complete read; `hydration` is omitted after a complete read or successful fallback.

### Attachments

Attachment saving first copies a matching locally materialized external file; only a missing local attachment falls back to full-message IMAP hydration under the same 64 MiB cap.
External attachment discovery is bounded per directory to 10,000 entries, 128 hashed ambiguity candidates, and 1 GiB cumulative hash input.
A limit returns `attachment_resource_limit`; no partial scan reports an attachment as complete or downloaded.
External files take precedence over complete inline MIME data because they can change reported metadata and saved bytes.

The writer pins the destination parent directory, rejects symlinked or replaced parents, creates the output exclusively and publishes it with mode `0600`.
A parent swapped mid-write fails as `store_changed` and the owned file is removed; cleanup removes a name only while it still has the identity this operation created, and `attachment_changed` preserves replacements.
Verified size, SHA-256 and file identity from the authoritative copy pass are returned without a second content scan.
If an error follows verified publication, the error keeps `saved_attachment`, reports `effect_certainty:"complete"` and requires inspection before replay; if identity, size, mode or modification time no longer match, the evidence is omitted and the effect is unknown.
The final identity check does not rehash the file or prove immunity to same-user content changes.

Replay of an attachment save is allowed only when the output is proven absent and the cause is explicitly transient: cancellation or deadline, a Mail readiness failure proven before dispatch, or IMAP connection, cancellation, disconnect, timeout and FETCH failures with a preserved network or truncation cause.
TLS verification, input or configuration errors, missing or ambiguous attachments and attachments not yet downloaded require correction; resource-limit, integrity and deterministic-source failures require inspection without replay; unknown causes use `observe_required` with `recovery.action:inspect`.
Complete, partial or unknown publication outcomes always forbid replay while keeping verified `saved_attachment` evidence.

### State and threads

`mailcli messages state --ref MSG_REF` closes the verify-after-write gap without mutating anything.
It resolves the reference through the same identity, credential, mailbox and UIDVALIDITY path as mutations, then issues one bounded `UID FETCH <uid> (UID FLAGS)` on a shared read session.
`data.state` separates `server_flags` and `server_state` (`observed` or `missing`) from `local_index_flags` (which may lag until Mail.app syncs) and reports `flags_agree` plus a `staleness_note`.
A missing target is `server_state:"missing"` without an error; stale references, unsupported providers without binding endpoints and transports lacking flag reads fail before network access.
On macOS a server ref also reads the message headers to find its local copy. Without one, `staleness_note` says so, `local_index_flags` carry no information and `flags_agree` stays false.

`mailcli messages thread --ref MSG_REF` lists local conversation members without network access.
`conversation_id` is Mail.app's opaque grouping key, not RFC References threading; `data.thread` includes the seed `ref`, `conversation_id` (zero when ungrouped), `messages`, `truncated` and available `next_cursor`/`prev_cursor`.
Without `--cursor`, the chronological page contains the seed, balanced around it where possible; NULL dates precede non-NULL dates and ROWID breaks ties.
`--limit` accepts 1 through 200.
Pass either cursor with the same `--ref`: next continues toward newer members, previous toward older members; `truncated` means more visible members exist in either direction.
Deleted and deactivated-account members are excluded.
Thread cursors bind the Mail store, seed and conversation identity and the ordering keyset, not the write generation, so paging continues while Mail syncs; legacy v1 cursors continue forward.
Inserts behind an already traversed boundary may need a new traversal; ungrouped messages return the seed alone without cursors.

### Search

On Linux, see [Linux search](#linux-search). The Envelope Index and `.emlx` behavior below applies to macOS.

MailCLI never executes Mail.app `whose` searches, which can trigger unbounded mailbox work that is not reliably cancelled.
`messages filter` and `messages search` without `--query` plan candidates through one parameterized Envelope Index query that resolves account, mailbox, sender, recipient, subject, date, read and flagged constraints.
`--attachment` also inspects each candidate's MIME source because Mail's attachment catalog can lag; a positive catalog count proves `--attachment true` and disproves `--attachment false` without I/O (reported as catalog-proven coverage), while catalog-zero candidates keep the MIME scan.
Partial or missing sources are excluded as unknown and make coverage incomplete.
Results use deterministic received-date and row-ID ordering.

Matching uses NFC normalization followed by Unicode simple lowercasing for queries, MIME text, attachment names, snippets and metadata SQL candidates; SQLite applies the same policy through the registered `mailcli_search_fold` function, and full case-fold expansions are excluded.
When a metadata term folds to ASCII, a plain SQLite `LIKE` on the unfolded column first rejects rows that cannot match, with the characters `i`, `k`, `;` and the backtick widened to a single-character wildcard because exactly U+0130, U+212A, U+037E and U+1FEF fold to them; the registered fold stays the exact filter, so results are identical.
Date filters compare received timestamps in whole Unix seconds: `--after` is inclusive and `--before` exclusive.
Omitted bounds are unbounded; `1970-01-01T00:00:00Z` is a real boundary and negative timestamps work.
RFC 3339 offsets select that instant; `YYYY-MM-DD` selects local midnight.
With both bounds, after must be strictly earlier than before; NULL received dates match only without date bounds.
Keep the same date strings when continuing with a cursor. A cursor for a query with a `YYYY-MM-DD` bound also binds the instants that bound resolved to, so continuing under another local time zone fails with `invalid_cursor`; start over without `--cursor`. RFC 3339 bounds resolve identically in every time zone. Cursors issued before this binding stay valid without a `YYYY-MM-DD` bound and are rejected with `invalid_cursor` with one.

`messages search --query TEXT` runs an on-demand, stateless MIME scan over the metadata candidates in scope and keeps no corpus after exit.
Four bounded workers each resolve, open and validate a candidate's `.emlx` source on their own read-only Envelope Index connection, decode text/plain or text/html, and skip decoding non-text bodies so attachment names stay searchable.
Byte-budget reservations follow candidate order, so results, cursors and coverage do not depend on worker scheduling; every pooled connection is configured and verified as query-only, WAL and bound to the pinned database file when it opens.
The first scan window matches the requested page, doubles only after a window without a match, and never exceeds 64 candidates.
A full result page stops loading candidates; the cursor stays anchored at the last classified candidate.
Both search and filter accept these scan budgets; `--max-bytes` independently bounds JSON output.
`--max-messages` defaults to 50,000 and is capped at 100,000; it bounds scan candidates and the exact-count probe for metadata filters.
`--max-scan-bytes` defaults to 4 GiB and is capped at 8 GiB for body or attachment scanning.
These limits bound work rather than pretending that full-text search is instant; narrow account, mailbox, sender, date or subject scope for large stores.

Metadata-only pages fetch the requested page plus one continuation candidate and run no count query by default: `candidate_messages` is that observed lower bound and `candidate_messages_exact` is true only when no continuation remains.
`--exact-count` adds one bounded count probe after the current cursor (body probes cover `max-messages + 1` rows); a larger set fails with `search_count_limit_exceeded` before body scanning.

Every search page includes `data.page.coverage` with backend, candidate messages, candidate-count exactness, scanned messages and bytes, `verified_bytes`, full, partial and missing sources, `catalog_proven_messages`, `sources_complete` and `complete`.
On Linux, `verified_bytes` counts source bytes read only to re-verify a stored original's hash beyond the scanned prefix: a source larger than the 128 MiB search prefix whose file stamp changed since its last verification is hashed completely. Those bytes count against `--max-scan-bytes` like scanned bytes; a source whose verification does not fit returns `search_budget_too_small` on a first page or ends the page with a cursor. A missing or unreadable original costs only its prefix attempt and leaves a coverage gap instead of demanding its full size. Search is read-only and cannot record the renewed stamp, so it verifies such a source again until the next `sync` audit renews it. A renewed stamp re-proves unchanged content and does not invalidate search cursors. macOS always reports 0.
`sources_complete` is page-local: every processed candidate had conclusive source or catalog evidence for the requested query. Missing, partial or unparseable relevant source makes it false, including incomplete MIME parsing of full RFC bytes; `full_sources` alone is not proof. Empty and metadata SQL pages are true, as are attachment-only candidates conclusively decided by catalog evidence, except when a subject or sender filter is active and the query scope holds a message whose Envelope Index subject or sender reference points to no row: that message can neither match nor be ruled out, so every page of that query reports `sources_complete:false` and `complete:false`. Such a message still appears unfiltered with an empty `subject` or `sender`; on macOS an empty value can therefore mean either an empty or an unknown value. An unprocessed continuation candidate or a result/message/byte bound alone does not make it false.
Body page `complete` still requires an exact candidate total, every candidate classified and no source loss; reaching a result, message or byte bound keeps it incomplete and continuation resumable. Complete search coverage requires a terminal `complete:true` page and the retained AND of `sources_complete` from every page of the same query/scan. A clean final page cannot erase earlier source loss. Following `next_cursor` continues the chain, including budget changes; restart or a changed query/index revision starts a new chain. This evidence retains best-effort consistency and does not promise a cross-process snapshot.
Known source problems (`message_source_missing`, invalid EMLX framing, an `ENOENT`-class open error) degrade only that candidate; unexpected open failures abort the search.
Pagination over body hits reports page-level incompleteness until the final page, so a page is never mistaken for an exhaustive result.
No refresh command exists because MailCLI maintains no index.

An incomplete body search returns `next_cursor` after the last fully classified candidate when later candidates remain; a candidate blocked after earlier progress gets an inclusive cursor and is retried with the next page's byte budget.
If no candidate was classified and the next source cannot fit, the search returns `search_budget_too_small` with `error.required_bytes` (rounded up to a binary MiB) and no cursor.
Recovery keeps the original search/filter command, query, filters including explicit false values, projection, incoming cursor, exact-count setting, candidate limit, requested threading/excerpt and excerpt length, output mode and `--max-bytes`. Only `--max-scan-bytes` increases.
If the required budget is invalid, unavailable or above 8 GiB, terminal guidance supplies no retry command; narrow the query or inspect the source before a new search.
Page size, `--max-scan-bytes` and `--max-messages` may change between pages; filters and `--exact-count` stay bound to the cursor.

Search pagination is best-effort because a SQLite snapshot cannot survive separate processes.
Every page exposes `coverage.consistency:"best_effort"` and a compact `coverage.index_revision` from Mail's `WriteTransactionGeneration` or a bounded Envelope Index/WAL metadata token.
Cursor v4 binds the query, store UUID, keyset position and that revision; supported v3 cursors still decode.
Insert, delete, move or store replacement invalidates continuation with `search_cursor_stale` or `invalid_cursor`, and a revision change during one page returns `search_index_changed`; restart without a cursor after either.
`.emlx` replacement is outside the revision, but framing and identity revalidation mark the candidate missing or incomplete.
This is detectable invalidation, not snapshot isolation.

### Sync check

`sync --check` compares the complete union of local and server mailbox identities over IMAP STATUS without Mail.app.
Each STATUS response must identify the requested mailbox and provide exactly one valid `MESSAGES`, `UNSEEN`, `UIDNEXT` and `UIDVALIDITY`; anything else is a per-mailbox `imap_response_malformed` failure.
Each mailbox result reports `state` (`matched`, `local_only`, `server_only`, `inaccessible` or `unresolved`), local and server count availability and the exact `server_name` when known.
Matched entries carry both counts only when the local count is available; a zero local count never stands in for a missing local mailbox.
A failed server LIST or an empty selectable server catalog makes coverage incomplete; `complete:false` and typed `failures` identify every uncovered identity.
Failure entries distinguish caller cancellation (`operation_canceled`) from elapsed comparison deadlines (`sync_check_timeout`); the caller's cause takes precedence over a stale server error. On Linux, a caller cancellation ends the whole check with `operation_canceled` and exit 1 before the next account starts; rows compared before it stay in `data.sync_check`.
Nothing to compare is not a failure: a local account without an address (`local_account`) and a mailbox with no local count that is empty on the server (`empty_without_local_count`) are listed under `skipped` and keep `complete:true`; a mailbox with no local count but server messages stays an `unresolved` failure.
`counts_match` is true when the check is complete and every compared mailbox has equal local and server counts, and `mismatched_mailboxes` counts the others (equal counts do not prove equal mail); differing counts do not establish their cause. A complete check with differences recommends read-only `sync --check --json`, retaining the selected `--account` scope when present.
`sync_check_policy` reports that incomplete checks are successful results with exit `0` by default; automation that requires exhaustive coverage uses `--require-complete` (complete exit `0`, incomplete exit `3` with the same `ok:true` payload, runtime failure exit `1`, invalid flags exit `2`).
`--require-complete` without `--check` is invalid.
The check reports counts without downloading content or refreshing Mail's index.

### New mail on the server

On Linux, see [Linux offline reading](#linux-offline-reading); the comparison below describes macOS.
`messages new` answers "is there mail the local store does not have yet?" without waiting for Mail.app.
It is opt-in and read-only: no other read command contacts IMAP for this, and nothing on the server changes (`BODY.PEEK` header fields only, no flag is set).
For each selected account (all with stored credentials, or `--account`) and mailbox (`--mailbox`, default the inbox), one `SELECT` and one sequence-number `FETCH` read the newest 100 server messages (`UID`, `\Seen` and the `From`, `Subject`, `Date` and `Message-ID` header fields); verified mailbox-local UIDs or local message headers decide which of them are new. Up to three accounts are observed at once (Linux human mode one at a time, because a credential store may prompt on the terminal); results keep the catalog order, a failing account is listed under that account only, and a caller cancellation starts no further account.
SELECT must establish the mailbox count; an explicitly empty mailbox needs no FETCH. Every requested sequence must return exactly one nonzero unique UID, explicit FLAGS (an empty list is valid), and the exact non-NIL requested header section before tagged OK can establish coverage. Omitted/duplicate/out-of-window rows, missing FLAGS, wrong sections, EXPUNGE or changed UIDVALIDITY invalidate the comparison instead of implying zero new messages.
Recent FETCH bounds each header to 16 KiB and each logical response to 1 MiB plus twice that header limit; the aggregate wire limit is the actual requested message count times that per-response limit plus 1 MiB of protocol overhead. At most 1024 ignored unsolicited responses, including FLAGS-only updates, are accepted; they never fill a requested row. Coverage and limit failures discard the session and appear under `failures` with `complete:false`.
A mailbox the local store keeps as physical rows (`matched_by:"uid"`) is compared by server UID only when local and server UIDVALIDITY match. A mailbox it keeps as labels of other rows (Gmail: every message lives once in All Mail and the local rows carry All Mail UIDs, so INBOX UIDs are not comparable) narrows local candidates by sender address and sent time, then verifies their RFC Message-ID from the local source and their subject (`matched_by:"headers"`). Subjects are compared in lower case with single spaces and without reply and forward prefixes such as `Re:`, `AW:` and `Fwd:`, also around leading list tags. Mail drops more than that from the subjects it indexes, such as the prefix `Antw.:` and zero-width spaces, so a subject that agrees in the local source is enough. A list copy with the same Message-ID and another subject stays a message of its own. A server message without a sender or `Date` counts as new because it cannot match. If the indexed subject agrees but a Message-ID or the local source is missing, the comparison is incomplete instead of silently equating different messages; a candidate with another indexed subject is then left out.
Local membership includes only non-deleted physical rows or label links to non-deleted rows; deleted and dangling label links cannot hide new mail or select a comparison mode. Visible physical candidates require matching local UIDVALIDITY, including mixed physical/label membership. With no visible members, every verified recent server row is missing locally: `matched_by:"uid"` denotes the empty-set comparison and asserts no local UID or generation equality. No local UIDVALIDITY is needed in that case, and local-reference lookup returns no counterpart; a positive label match still requires the exact RFC Message-ID.
Subjects and sender names are decoded from RFC 2047 words in every charset MailCLI reads (for example Windows-1252 and ISO-8859-15), so a row shows the text a mail client shows.
Each mailbox result carries `matched_by`, `server_messages`, `scanned_messages` (validated recent rows, at most 100), `window_limited` (server count exceeds scanned rows), `new_count` (missing only within that scanned window), `truncated` (missing scanned rows exceed `--limit`, or all scanned rows are missing while older server messages remain outside the window) and `state`: `checked`, `unresolved` (no local mailbox record, no server UIDVALIDITY or no local UIDVALIDITY for visible physical candidates, with `reason`) or `uidvalidity_changed` (local and server UIDVALIDITY differ for physical candidates, so no row is returned). Either unverified state makes the overall `complete` false. Validated window evidence remains available even when local comparison is unresolved; a failed FETCH appears only as a failure, not as a successfully scanned empty mailbox.
`window_limited:true` alone does not make account/mailbox coverage incomplete, and `new_count` never counts historical missing mail outside the window. The default returns exit 0 for partial comparison results; `--require-complete` returns exit 3 for `complete:false` with the same `ok:true` result and discovered rows. Runtime and invalid-input failures retain exits 1 and 2. Human output includes `scanned_messages` and `window_limited` beside the server count.
Caller cancellation, including a wrapped cancellation cause, stops discovery with `operation_canceled`, exit 1 and `next.do:stop`; no later account, credential lookup or mailbox read starts. Mailboxes already compared before the cancellation stay in the failure response's `data.new_messages` with `complete:false` and their summed `new_count`. These partial results appear only in JSON; human output prints the failure lines and the error. An elapsed comparison deadline remains a partial result with `operation_timeout` failure entries, preserving unrelated typed server failures when the caller remains live.
Rows are newest first and carry `server_ref`, decoded single-line `subject` and `sender`, `date_sent` (UTC), `message_id` and `unseen`.
They are server evidence, not local messages: a `server_ref` (`srv_` prefix) is opaque and binds account, mailbox path, UIDVALIDITY and UID.
`messages get` (`metadata`, `plain` and `full` views, `--links`, `--fields` and `--export` as for local refs), `messages raw`, `attachments list` and `attachments save` accept it and read the message over IMAP with `BODY.PEEK`, so nothing is marked as read; the same size limits, `content_complete`, `missing_parts` and typed IMAP failures (UIDVALIDITY changed, message not found, credentials, timeout) apply.
A full-source read requests FLAGS in the same `UID FETCH` as `BODY.PEEK[]`, so it needs one round trip; a header-only read fetches FLAGS separately.
The result qualifies `summary.read`, `summary.flagged` and `summary.deleted` with `summary.flags_state`: `observed` means FLAGS was fetched in the referenced UID generation (an empty FLAGS list verifies false); `missing` means the UID was absent; `unverified` means optional flag access, identity resolution or transport failed. Missing and unverified retain useful content, but their default false booleans do not prove unset flags. The existing `staleness_note` remains; this evidence does not verify `junk`, and local-only summaries omit `flags_state`. Detail and batch-read summaries retain the qualification under every projection. Detail subject/sender values use the complete bounded decoded headers with safe single-line presentation; discovery triage keeps its 200-rune limit.
Caller cancellation or deadline expiry during a separate optional flag observation returns an error with the already-read message evidence. An optional flag timeout while the caller remains live still yields useful content with unverified flags.
`summary.local_ref` appears once the local counterpart is verified; `messages thread`, `drafts open` and `drafts adopt` need that local ref. A local ref shown through a label resolves its IMAP UID in that label's mailbox by Message-ID, never by the physical All Mail UID.
The server ref also serves `messages reply`, `messages forward`, `messages state`, `messages mark`, `messages move`, `messages copy` and `messages delete`, so a message can be answered or changed before Mail.app has loaded it (see [Server refs on macOS](#server-refs-on-macos)). Batch items accept it like the commands they mirror. `messages thread`, `drafts open` and `drafts adopt` reject it with `invalid_reference` on both platforms. On Linux, `reply` and `forward` reject it too, and mailbox changes need a server ref bound to the Linux store (see [Linux mailbox mutations](#linux-mailbox-mutations)). Nothing converts a server ref into a local one.
`drafts send` and `drafts reconcile` return the same kind of ref for the Sent copy as `sent_ref` (see [Sent mirror and evidence](#sent-mirror-and-evidence)).
An account without credentials, without network or in a degraded state is listed under `failures` and keeps the call successful with `complete:false`; local accounts are listed under `skipped`.
Incomplete comparison takes precedence in `next`: `ask_user` points to failures and unresolved mailbox reasons even when valid new messages were found. On a complete comparison with new messages, `next` is `check_state` without a command and points to the returned server refs for reading and changing the mail. The optional `sync` only asks the running Mail.app to load it into the local store for local refs and does not repair inaccessible accounts.

### Mailbox resolution

The supported scope is every active account and every mailbox represented consistently by the Envelope Index and mailbox catalog, including Inbox, Sent, Drafts, Archive, Junk, Trash, custom folders and nested Gmail labels.
`mailboxes resolve` accepts one `--path` segment per server-provided hierarchy level, so localized folders such as `Gesendet` and `Entwürfe` need no guessed identifier.
IMAP LIST keeps each exact wire name separately from its decoded display name, display path, hierarchy delimiter, special-use flags and negotiated Modified UTF-7 or UTF-8 encoding; NIL delimiters stay flat.
Resolution prefers byte-identical display paths, then compares each segment under NFC canonical equivalence without compatibility folding; ambiguous normalized matches fail closed, and the case-insensitive INBOX identity is unchanged.
Multiple special-use candidates fail with `imap_ambiguous_mailbox` and list their exact wire names; correct the colliding names or special-use assignments, refresh the list, and rerun only once the mailbox resolves uniquely.
Per-client LIST results are cached by host, port, username and account identity without password material, and entries expire after five minutes.

LIST uses a 32 MiB cumulative wire-response limit, 10,000 untagged logical response lines (including ignored untagged replies), and 10,000 mailboxes per LIST operation.
The 1 MiB physical-line, 8 MiB logical-response, 1 MiB per-literal and 128-literal ceilings also apply.
Exceeding an aggregate ceiling returns `imap_resource_limit_exceeded` with `limit:{name,value}` and `observed_at_least`, a proven lower bound (at least `limit.value + 1` bytes when the exact size is unavailable), and discards the session.
Standalone overflow is terminal with no effect; existing partial-effect or outcome-uncertain guidance takes precedence.

## Drafts and composition

Local structured drafts are the review boundary.
Drafts are private JSON files under `~/Library/Application Support/MailCLI/drafts` on macOS and `$XDG_DATA_HOME/mailcli/drafts` on Linux (see [Sending on Linux](#sending-on-linux)), not fragile unsaved Mail compose objects; creating, editing or updating one never sends mail.
Creation and updates write a temporary file and atomically rename it into place, so a crash never leaves a partial `draft_*.json`.
Scripted Mail compose is disabled on Mail 16 (see [Native compose boundary](#native-compose-boundary)); delivery uses direct SMTP and IMAP, and visible handoff is the only native compose path.
On macOS, direct transport covers Gmail and iCloud domains; other domains fail with `transport_unsupported_provider` unless an account binding pins explicit endpoints.

### Create and update

Draft creation accepts either a typed JSON document or terminal-native `--from`, repeatable recipient and attachment flags, subject, `--body`/`--body-file` and `--format plain|markdown|html`.
JSON and native modes are mutually exclusive; the JSON `body` key is mandatory even when intentionally empty.
Draft and batch JSON must use valid UTF-8, with every escaped high Unicode surrogate immediately paired with a low surrogate and no isolated low surrogate. Invalid encoding returns `invalid_input` before publication or dispatch; valid pairs, literal U+FFFD and escaped literal backslash-u text keep their decoded meaning. Editor JSON uses the same boundary, and diagnostics never echo rejected values.
Recipient fields are arrays of `{name, address}` objects, and the same normalized address cannot occur more than once across To, CC and BCC.
`address` values must be valid mailbox syntax, including required local-part quoting such as `"A B"@example.com`; `name` affects presentation only.
Mailbox identity and case survive composition, SMTP envelopes, reply targets, sender identities and bindings; malformed unquoted values are rejected rather than repaired, and every role, including BCC, rejects prohibited controls and invalid UTF-8 before SMTP.
Attachment paths must be absolute regular files; MailCLI rejects an oversized file before hashing and records accepted sizes and SHA-256 digests in the draft.
With an omitted or empty `account_ref` (`--account`), `drafts create` leaves the new draft unbound.

Every created, inspected, previewed, edited or updated draft exposes an opaque `revision` computed from its validated canonical send state.
It covers reference and kind, account and sender, ordered To/CC/BCC names and addresses, subject, body format, source, plain and HTML, source and thread identity, and ordered attachment path, size and SHA-256.
Timestamps, attachment mtime, diagnostics and operational claims do not change it, and stored revision text is never trusted.
Review the complete create or update result requested with `--view full`, or fetch it with `drafts inspect --ref REF --view full --json`, before sending, and retain `data.draft.revision`.
A metadata-only response, truncated output or a returned revision alone does not prove the content was reviewed; list summaries are discovery, not review snapshots.

`drafts update` applies patch semantics: omitted editable fields keep their values, while explicitly supplied fields, including intentional empty strings or arrays, replace them.
Omitting `account_ref` keeps the saved account binding. An empty value clears it.
Omitted attachments keep their paths; clearing them requires an explicit empty `attachments` JSON array.
Changing `body_format` requires a new `body`; repeating the stored format keeps the body.
`drafts update` and `drafts send` require `--expected-revision REVISION`, also with `--input FILE|-`; the revision is never an editable JSON field and omission never selects the current draft.
Both compare it under the draft lease before replacing content, consuming send evidence, creating a claim or contacting transport.
A mismatch returns exit `1` with `draft_revision_conflict` and `error.draft_revision_conflict` (`ref`, `expected_revision`, `current_revision`); review the current full content before an explicit retry.
New send claims and receipts retain `draft_revision`; legacy claims or receipts without it return `draft_revision_unavailable` from send and remain readable through `drafts inspect` and `drafts reconcile`.

### Rich content

Markdown is rendered with Goldmark, including GFM tables, strikethrough and autolinks; task-list markers stay literal.
The plain-text part separates paragraphs, headings, quotes, top-level lists and tables by one blank line.
Drafts stored by an earlier version keep their original rendering and stay valid.
HTML is parsed in-process, reduced to a strict element and link allowlist with all active and remote content removed, and stored with a canonical plain-text representation.

| Scope | Supported contract |
| --- | --- |
| Elements | `a`, `b`, `blockquote`, `br`, `code`, `del`, `em`, `h1`-`h6`, `hr`, `i`, `li`, `ol`, `p`, `pre`, `s`, `strong`, `table`, `tbody`, `td`, `tfoot`, `th`, `thead`, `tr`, `u`, `ul`; other wrappers are unwrapped when their children are safe. |
| Attributes | `a[href]` accepts absolute `http`, `https` or `mailto` URLs; `a[title]` is kept. Every other attribute is removed and every link receives `rel="nofollow noreferrer"`. |
| Presentation | Semantic typography, headings, lists, preformatted and code whitespace, and table rows and cells. CSS and `style` attributes are never kept. |
| Resources | Images, forms, media, frames, scripts, SVG, MathML, templates and remote resources are removed. An image `alt` value becomes plain text; images are not embedded from local paths or `cid:` references. |
| Diagnostics | Deduplicated first-seen records with codes `removed_element`, `removed_attribute`, `unsafe_attribute_removed`, `unsafe_url_removed`, `unsafe_style_removed` or `remote_resource_removed`, holding only the element and optional attribute name. |

The plain alternative keeps non-redundant absolute link targets as `(URL)`, preserves `<pre>` and `<code>` whitespace, emits indented list markers and pipe-delimited table rows, and omits unsafe links and active subtrees.
Create, update, reply and forward return and persist value-free `content_diagnostics` with the canonical body. The output is `[]` when nothing was removed. Only the stored draft file of a plain-text draft contains `null`.
Mutation gates (update, send, handoff and historical save reconciliation) re-render the stored source and require stored diagnostics to match exactly, otherwise they fail with `draft_state_error`.
Inspection reads (`drafts inspect`, `drafts preview`) validate structure without re-rendering; omitted or null legacy diagnostics are reconstructed without rewriting the file or changing its revision.

Source, rendered Markdown, serialized HTML and plaintext are each bounded at 4 MiB.
The parsed tree is checked for at most 65,536 nodes and 512 levels, and link-label capture is limited to 16 MiB across a rich rendering.
Limit failures return `invalid_argument`, never truncated content.
Structures that need HTML5 repair after filtering, such as removed table captions or nested anchors, keep a bounded normalization tree so canonical plaintext keeps its meaning.

### Replies and forwards

Reply and forward drafts derive from the source message's stored header block without a body scan. A safely missing local source uses the existing targeted IMAP header fetch with verified UID and UIDVALIDITY; a bound Message-ID must match. Unsafe or stale sources fail closed, and an operator without header-only fetching never falls back to a full-body fetch for derivation. On macOS a server ref reads the same header block over IMAP; a failed read creates no draft.
The subject becomes `Re: <subject>` or `Fwd: <subject>` with stacked common localized and numbered prefixes collapsed; leading list tags and display case are preserved.
For automatic reply targets, every valid Reply-To address becomes a recipient in header order, and From is used only when Reply-To is absent; a malformed, empty, repeated or partially parsed Reply-To fails with `invalid_message_source`. Explicit To recipients and forwards do not require unused From or Reply-To fields to be valid. Automatic reply-all CC still requires complete source To/CC evidence and excludes final To recipients and verified own identities.
Reply-all moves the other To and CC recipients into CC, excluding reply targets, any final To address and the usable source account's email addresses, configured aliases and discovered sender identities. Own identities are excluded only from automatic CC, never from explicit recipient input. Malformed source To or CC fails automatic reply-all with `invalid_message_source` before a draft is created; ordinary reply and an explicit CC override remain usable.
Explicit input fields win over derived values, including an intentionally empty `subject`, `to`, `cc` or `from`; native recipient flags accept an empty value for that case. In both replies and forwards a supplied sender, even an empty value, is always preserved exactly, with or without an explicit account; only an absent sender is derived.
When `from` is omitted and `account_ref` is omitted or empty, MailCLI infers the sender from the usable source account: exactly one distinct own identity matching source To or CC, otherwise its only identity when no match exists. Multiple matches, malformed To or CC, and an unavailable, disabled or degraded account leave the sender empty and report `from_missing`.
When both inputs are omitted or empty, a verified, usable source account binds `account_ref` even if `from` is explicitly empty or the sender cannot be inferred. An unavailable, disabled or degraded account yields no automatic binding. A nonempty sender without a nonempty account leaves the draft unbound.
A nonempty account selection is retained. With that selection and an omitted sender, reply uses the same sender inference if the decoded account ID matches the verified source account. Forward leaves the omitted sender empty. The same rules apply to `--from` and `--account`.
`drafts create`, `inspect`, `preview` and the reply and forward responses carry `from` (empty when unset) and `send_blockers` (`from_missing`, `recipients_missing`); the blockers are review evidence and never part of the revision.
`send_blockers` covers only these two content checks, which need no contact with any server: an empty list does not mean the draft can be sent, because `drafts send` still validates stored limits, claims, the thread source, addresses, sender identity and transport, and its errors are authoritative.
Reply-all CC is deduplicated against final To before validation. Recipient comparison parses mailbox syntax and folds only domain case; local-part case and required quoting are preserved, so `User@example.com` and `user@example.com` remain distinct.
Automatic reply targeting requires a single unambiguous From author when no Reply-To list is available. Multiple authors, malformed From fields and incompatible duplicate From fields fail source validation; a valid Reply-To list or explicit To recipients remain authoritative.
The draft stores a canonical source Message-ID and thread chain: valid entries in first-seen order without duplicates, the direct parent once at the end, capped at the newest 20 entries. Empty References and In-Reply-To headers count as absent (applicant-tracking systems send them). When References is absent and the source has exactly one valid In-Reply-To ID, that ancestor precedes the direct parent. Nonempty References take precedence; multiple In-Reply-To IDs supply no fallback chain, and a malformed nonempty relevant header fails source validation.
Sending emits that `In-Reply-To` and `References` chain; metadata and composition share the same msg-id parser, including comments, adjacent IDs, legacy comma separators and UTF-8 IDs. Malformed atoms/domains, incomplete chains and raw CR/LF are rejected before a draft is created ([RFC 5322 section 3.6.4](https://www.rfc-editor.org/rfc/rfc5322.html#section-3.6.4), [RFC 6532 section 3.2](https://www.rfc-editor.org/rfc/rfc6532.html#section-3.2)).
Both commands require the Mail store and a fresh message ref: a store-bound one or, on macOS, a server ref of `messages new`.
Sending a forward needs at least one explicit recipient, and SMTP success does not guarantee conversation grouping.

`messages forward` accepts `--include-original` (`"include_original": true` in JSON input) to append a frozen quote of the source message and `--include-attachments` (`"include_attachments": true`) to copy verified source attachments into draft-owned storage. Both flags work separately or together, preserve an empty preface (`--body ''` or `"body": ""`), reject contradictory flag and JSON values, and keep legacy forward behavior unchanged when both are absent.
For example, forwarding both body and attachments with a short preface produces a local draft that must be reviewed before a separate `drafts send`:

```sh
mailcli messages forward --ref MESSAGE_REF --to recipient@example.com --body "See attached." --include-original --include-attachments --json
mailcli drafts preview --ref DRAFT_REF --json
```

Only the requested portions are fetched; unrequested missing parts do not fail the request. When targeted hydration is allowed and needed, MailCLI performs at most one full hydration per forward operation and reuses it across quote rendering and attachment extraction; a server ref always takes that hydration. On Linux, `--offline` reads only complete local mirror sources without network, keyring or OAuth access and returns `offline_source_unavailable` when a requested source is missing; incomplete requested content fails with `forward_source_incomplete` without publishing a draft.

The quote snapshot copies decoded `From`, `Date`, `Subject`, `To` and optional `Cc` headers (never `Bcc` or private transport headers) in fixed order: plain drafts emit `---------- Forwarded message ----------` followed by those header lines, one blank line and normalized source text; rich drafts emit the same escaped header block in `<p>` with `<br>` separators followed by one `<blockquote>` containing sanitized source HTML or escaped text. Inline `cid:` `<img>` elements are replaced before sanitization with a single `[image: NAME]` text node when the verified source identifies a safe filename or `[image]` otherwise, dropping `alt` text and leaving remote URLs to the generic sanitizer allowlist. Updates, edits, previews and sends reuse the frozen quote snapshot without re-fetching the original.

Forwarded attachments are copied through private staging into the flat `<draft_ref>.attachments/<index>-<safe>` layout and appended after explicit `--attach` paths in stable attachment-ID order. Caller-supplied `--attach` files stay caller-owned; combined limits remain 100 attachments and 512 MiB total. Each forwarded attachment stores its validated visible `filename` independently of its unique managed disk path, so equal visible names preserve distinct files even on case-insensitive filesystems. Previews, deterministic outbound MIME typing, MIME headers and review revisions use the effective filename (`filename` when present, else `filepath.Base(path)`). `drafts update` and `drafts edit` preserve `filename` only for unchanged verified draft-owned attachments; changing or replacing a file never inherits a previous visible name.

To forward the exact original RFC message rather than a structured quote and extracted parts, pass `--as-attachment` (`"as_attachment": true` in JSON input). It streams the verified raw RFC source bytes (the same verified path as `messages raw`, without EMLX framing or reserialization) directly into a bounded private draft-owned `.eml` file, appended after any explicit `--attach` files, and fails before fetching if combined with `--include-original` or `--include-attachments`:

```sh
mailcli messages forward --ref MESSAGE_REF --to recipient@example.com --body "Original message attached." --as-attachment --json
mailcli drafts preview --ref DRAFT_REF --json
```

For an original-only draft, pass `--body ''` or send `"body": ""` in the input object. If a forward returns uncertain publication evidence, follow the read-only command in `error.guidance.recovery` and preserve any reported staging.

The visible `.eml` filename is derived from the decoded source subject with NFC normalization, hyphen replacement for path separators and filesystem-reserved characters, whitespace collapse and UTF-8 boundary truncation (for example `Angebot / März` becomes `Angebot - März.eml`), falling back to `forwarded-message.eml` when no usable basename remains. Outbound sending emits the `.eml` deterministically as `application/octet-stream` with Base64 encoding and binds its effective filename to both the review revision and send evidence. Existing 64 MiB raw-source, 100-attachment, 512 MiB combined, offline and completeness rules apply; partial or missing sources fail without creating a draft.

### Per-sender signatures

MailCLI supports one optional automatic signature per account (`account_id`, decoded from `ACCOUNT_REF`) and normalized sender address (`from`) on both macOS and Linux.
Signatures are stored in `signatures.json` inside the platform's owner-private MailCLI configuration directory: `~/Library/Application Support/MailCLI/signatures.json` on macOS (`os.UserConfigDir()/MailCLI`) and `$XDG_CONFIG_HOME/mailcli/signatures.json` (default `~/.config/mailcli/signatures.json`) on Linux.
The directory must be an owner-owned mode `0700` real directory without symlink components, and `signatures.json` must be an owner-owned mode `0600` regular file with a single link.
Manage entries with `mailcli signatures set|show|remove`, or hand-edit the same schema-version-1 file:

```json
{
  "schema_version": 1,
  "signatures": [
    {
      "account_id": "ACCOUNT_ID",
      "from": "alice@example.com",
      "format": "markdown",
      "body": "Best regards,\nAlice"
    }
  ]
}
```

Supported signature formats are `plain`, `markdown` and `html`.
When creating a new draft, reply or forward (`drafts create`, `messages reply`, `messages forward`), MailCLI inserts the matching signature once as a frozen snapshot inside the draft.
Pass `--no-signature` (or `"no_signature": true` in JSON input) to create an unsigned draft; an absent `signatures.json`, an unresolved account/sender identity or an absent match also creates an unsigned draft without contacting providers, Keychain or Mail.app.
Plain drafts remain plain (no HTML alternative); markdown and HTML drafts sanitize each fragment independently and emit the signature inside the single final MailCLI-generated `<div class="mailcli-signature">` block, while plain representations separate the signature with the RFC 3676 `-- ` delimiter line ([RFC 3676 section 4.3](https://www.rfc-editor.org/rfc/rfc3676#section-4.3)).
In both formats, a forwarded quote precedes the signature.
Existing drafts keep their frozen signature snapshot across edits, previews, reloads, handoff, sends and later changes to `signatures.json`.
To apply or remove a signature on an existing draft, run `mailcli drafts update --ref DRAFT_REF --expected-revision REV --apply-signature` or `--remove-signature`, which produces a new reviewed revision.
`mailcli doctor` reports malformed or unsafe `signatures.json` files without printing signature contents.

### Editor

`drafts edit` is human-facing (`audience:human`) and needs stdin and the selected output (stderr in JSON mode) on the same foreground terminal; otherwise it returns `editor_terminal_unavailable` before launch.
Nonterminal stdin returns `interactive_required` with `drafts.update` recovery carrying the real ref and revision with `--input -`.
It writes a mode-0600 temporary JSON file in a mode-0700 private directory, runs the editor directly without a shell in its own foreground process group, validates the complete result, and replaces the draft only if the revision captured before launch still matches under the draft lock.
The editor JSON is the complete document for editable fields. Removing `account_ref` or setting it to an empty string clears the account binding.
`drafts edit --ref DRAFT_REF --json` reserves stdout for one envelope; editor output goes to stderr.
Terminal settings and the prior foreground group are restored after exit, failure or cancellation.
On Linux, a stopped editor returns the terminal to the launching shell. Resume the job in the foreground to continue with the editor's terminal settings. Cancellation cleans up the editor's owned process group. A known restore quarantine is reported before creating an edit candidate.
Editor failure returns `editor_failed`; cancellation or SIGINT/SIGTERM returns `editor_canceled`.
Unsuccessful candidates stay in their private directory, and errors carry `error.draft_editor` with `ref`, `expected_revision`, `candidate_path` and, when available, `exit_code` and terminating `signal`.
A concurrent change keeps the newer stored draft and reports `candidate_path` with the conflict; merge explicitly and save with `drafts update --ref REF --expected-revision REVIEWED_REVISION --input CANDIDATE_PATH --json`.
Successful updates remove the temporary directory; never blindly replay the editor.

### Listing and preview

`drafts list --limit N [--cursor CURSOR]` defaults to 20 summaries and accepts 1 through 200.
JSON keeps summaries at `data.drafts` and exposes `limit`, `revision` and optional `next_cursor` at `data.page`; records use ascending reference order, and `--limit 0` is invalid.
Summaries hold ref, subject, recipients, timestamps, format, attachment count, age in days, whether a send attempt was recorded, and redacted send, save and handoff attempt metadata, never bodies, HTML, raw MIME or attachment bytes.
A corrupt draft appears as a minimal `state_error` entry; each file is bounded to 128 MiB and retained summary metadata to 1 MiB; a valid draft whose metadata exceeds that summary budget (for example a very large display name) is listed from its full bounded record instead. Draft JSON is written without HTML escaping (`&`, `<`, `>` stay one byte); the bound is derived from the product limits (five body representations at 4 MiB, at most 6x JSON expansion, plus 8 MiB metadata), so every draft that passes input validation can be stored. Older escaped files read unchanged.
The listing revision binds the root path and the directory's device and inode; a cursor resumes strictly after the last returned ref, so drafts created, updated or discarded during paging keep it valid: a draft created meanwhile may or may not appear, a draft removed meanwhile is skipped, and no draft is returned twice. A replaced or different draft directory, or a cursor of the earlier format, returns `invalid_cursor`, requiring a restart without `--cursor`.
It is change detection, not a content copy, and it never authorizes update or send.
`drafts inspect` fails closed on structurally invalid state with the file and remediation, and `drafts preview` renders plain, source or sanitized HTML without fetching remote resources or truncating bodies.

### Open and adopt

`drafts open --ref` reads a stored message or a draft from your mailbox through the same retrieval and targeted hydration path as `messages get` without opening a compose window.
Local `draft_*` refs are not message refs; review them with `drafts inspect` or `drafts preview`.
Mail 16 exposes no reliable headless editor for a persisted draft.

`drafts adopt --ref MSG_REF` copies a draft from Apple Mail on macOS or the synchronized Drafts mailbox on Linux into a new local draft; the original draft is never modified.
Sender, recipients, subject and plain body map onto draft fields, and attachment bytes are saved into a draft-owned `<REF>.attachments` directory so the draft pins them by path and fingerprint.
On Linux, opening or adopting a server draft requires a unique observed Drafts mailbox or a matching explicit Drafts override. Adoption preserves supported plain and sanitized HTML alternatives and verified attachment bytes. A metadata-only edit keeps the adopted alternatives.
Limits match `drafts create`; a draft without recipients is adopted as-is, but sending still requires a recipient.
Attachments download into an owned mode-0700 sibling staging directory `.mailcli-adopt-<REF>` on the same filesystem without holding a draft lease during network I/O, then publish under the preassigned ref lease. As for forward, each staged file gets an index-prefixed safe disk name while the draft attachment keeps the normalized original name as `filename`, which the sent MIME part uses. Each attachment write receives the remaining 512 MiB total budget: the store and Linux writers stop at it and remove the partial file, and the staged files are rolled back with `draft attachments exceed 512 MiB total`.
An incompletely materialized source fails with `adopt_source_incomplete`; per-attachment failures keep codes such as `attachment_not_downloaded`.
Once publication has started or staging remains, the result is unknown and replay is forbidden: inspect `drafts list --json`, then the new ref if it exists.
`drafts discard` removes the adopted attachment directory with the draft.

### Discard and prune

`drafts discard --ref DRAFT_REF --confirm` removes only the named local draft and its claims.
`drafts prune` is a dry run by default.
It lists never-sent drafts older than 30 days (`--older-than` accepts 1 through 106,751 days), expired terminal send receipts with fixed 30-day retention, draft refs whose claim, spool or handoff snapshot survives without its draft file, and eligible unpublished temporaries.
With `--confirm` it deletes exactly those drafts with their claims and lock files, re-verifying age and claim state under each draft lease, removes only receipts without a draft or unresolved claim, and sweeps verified inactive temporaries and orphan claims and spools.
Drafts with a send or save attempt are reconcilable state and are never pruned; busy refs are skipped.
Handoff snapshots and their claim are swept only when a matching prepared claim proves dispatch never started; dispatched, ambiguous, changed or non-empty unclaimed evidence is kept and reported as a prune failure, while verified empty private snapshot parents can be removed.
Temporaries matching `.<REF>.<suffix>.mailcli-<24 lowercase hex>` for the known `json`, `send-spool`, `send-claim`, `save-claim` and `handoff-claim` writers are eligible only when older than ten minutes; unknown suffixes are kept and counted with up to 20 diagnostic names.
Prune classifies the root in one bounded streaming pass without decoding bodies; a 64 MiB classification bound returns `prune_candidate_limit_exceeded` before any deletion.
Dry-run JSON reports the captured `revision` and whether the directory stayed unchanged (`stable`); unrelated modification-time drift returns `stable:false`, while a vanished or replaced directory is an error; confirmed prune rechecks that revision before cleanup and returns `prune_state_changed` without deleting when it changed.
Human output lists `would sweep artifacts` and `swept_artifacts`; partial failures keep completed effects and per-ref failure rows with a nonzero exit, matching JSON.
These checks protect supported operations but are not an atomic compare-and-unlink against another same-user process.

### Draft locks

Every lock-owning draft command takes a two-second BSD `flock` on a per-draft lock opened relative to the pinned private draft directory; the command keeps its own deadline.
A busy lock's own two-second budget returns `draft_busy`; caller cancellation returns `draft_operation_canceled`, while expiry of the outer operation deadline returns `draft_operation_timeout`. A waiting command never unlocks another process's lease.
Draft state reads follow the caller's cancellation. Claim updates, receipts and terminal cleanup under a held lease detach from caller cancellation and run under a fixed 30-second cleanup budget; the budget bounds waiting between steps and never skips a sync, and a replace that runs out of budget keeps the previous file and removes its temporary file.
Pure lookups (draft inspection, preview, send observation and receipt reads) never create the draft directory or a lock file: an observation of a ref with neither a draft nor a send claim answers from its retained receipt without a lease, and an observation that loses its draft to a concurrent discard removes the lock it took.
Each operation keeps a descriptor-backed root tied to the lock's parent identity and performs every draft, claim, spool, receipt, temporary and cleanup operation through it, so renaming or replacing the configured root cannot redirect the operation; a changed identity fails as `draft_lock_unsafe` or `draft_lock_changed`.
Draft JSON publication holds the exclusive ref lease from before temporary creation until publication or verified cleanup.
Mark, move and delete reject messages identified as drafts unless `--allow-draft` is explicit; close any Mail editor for that draft first, because Mail can recreate it when the editor later saves.
For a server ref on macOS, the server's `\Draft` flag, its Drafts mailbox or Mail's mailbox catalog identifies the draft.
Copy leaves the source draft unchanged and needs no draft flag.

### Native compose boundary

Live verification against Mail 16.0 build `3826.700.81` showed that scripted compose setters can report success while body and recipients are later missing, attachment insertion can fail with Apple Event `-10000`, automatic save can persist only a signature, and `close saving no` can leave an invisible outgoing backend.
These are data-integrity failures.
Scripted native composition remains disabled before baseline capture, claim creation, gate acquisition, or any Apple Event.
Capabilities report `compose_write:false`, `compose_attachment_write:false`, `raw_mime_send:true` and `send_transport:"smtp"`.
The unsupported `drafts save` command is absent from dispatch, schemas and capabilities; invoking it returns the normal drafts unknown-command error.

Historical send and save claims stay readable through reconciliation.
Historical draft-save recovery uses `mailcli drafts reconcile --ref <DRAFT_REF> --json`: it revalidates the claim under the exclusive draft lease and never starts a new save.
Exact observation returns `data.saved_draft` and permits verified cleanup; an unknown result returns `draft_save_outcome_unknown` and keeps the claim and draft.
Store observation requires exact final native headers, recipient roles and attachment count plus a body matching the materialized snapshot after canonicalization (line separators fold to LF, Mail placeholders and `> ` prefixes unquote, whitespace collapses, and bounded send-time signature and quoted-reply tails strip).
Signatures without a delimiter, re-wrapped text and HTML differences can remain `send_outcome_unverifiable` and need manual reconciliation.

## Sending

`drafts send --ref REF --expected-revision REVISION --confirm` bypasses Mail.app entirely.
On macOS it needs no Full Disk Access or Automation permission; the first Keychain read of each installed binary shows a macOS consent prompt (see [Setup](#setup)).

On macOS the direct transport follows these steps.

1. Before provider or credential resolution, composition, claim creation or any network contact, a historical `save_attempt` returns `draft_save_retry_blocked`; the draft and save claim stay byte-identical for `drafts reconcile` or explicit discard.
2. Endpoints resolve from the sender's account binding first: explicit binding hosts take precedence over the provider table for Gmail (`gmail.com`, `googlemail.com`) and iCloud (`icloud.com`, `me.com`, `mac.com`).
   Other domains fail with `transport_unsupported_provider` before Keychain access or network connection unless both legs resolve to explicit binding hosts.
3. The app-specific password loads from the Keychain; only a missing item or an empty successfully loaded password returns `smtp_credentials_missing` naming `mailcli send setup`. Other credential read failures retain their code and cause and stop before submission or mirroring.
4. MailCLI builds the RFC 5322 message with a locally generated Message-ID directly into a private mode-0600 temporary file of the draft directory, hashing it while writing, and after `fsync` links that same file as `<REF>.send-spool` (one copy on disk, no second read); the send claim records the Message-ID, the versioned envelope and MIME fingerprints and the spool's size and SHA-256. The `envelope-v2` fingerprint frames every field and the To, Cc and Bcc lists separately, so moving a recipient between roles invalidates the claim; claims stored before it keep their legacy encoding.
   Before SMTP submission, `send_attempt.recovery_identity` pins the resolved IMAP account ID (when bound), host, port and credential username; it contains no password.
   Each attachment is read once through SHA-256 during composition; a fingerprint mismatch names the attachment and aborts before SMTP.
5. The bytes are submitted to the configured SMTP endpoint over verified TLS. The Sent mirror uses the bound implicit-TLS IMAP endpoint on macOS and the selected implicit-TLS or STARTTLS profile on Linux. Each consumer reads an independent view pinned to the spool's identity, so path replacement cannot redirect bytes or cleanup.

Cancellation stops new hashing, spooling and transport work and releases the draft lease; a send claim is kept whenever SMTP or its final outcome is unknown, so cancellation never causes an automatic resend.
External attachment discovery, copy and output verification, plus recovery-spool copy and verification, observe cancellation between bounded reads. Canceled verification preserves the cancellation cause and retained evidence; terminal cleanup still completes under its owning draft lease. Native filesystem Sync calls retain their existing semantics.
Each accepted-message recovery spool is bounded to 1 GiB and is removed after durable terminal send evidence; unresolved or corrupt evidence stays for explicit recovery.

### Sending on Linux

Create or derive a local draft, review it with `drafts inspect --ref REF --view full --json`, and pass the reviewed revision to `drafts send` with `--confirm`. `drafts edit` uses the controlling terminal, including over SSH. `drafts update` accepts reviewed JSON changes. Both persist a new revision. Drafts, adopted attachments and unresolved send spools live under `$XDG_DATA_HOME/mailcli/drafts`. Adoption of a complete synchronized Drafts message copies its verified attachments, retains its account and leaves the remote message in place.

Linux resolves the reviewed From address against the enabled account profiles. Set the draft's account explicitly when multiple profiles authorize the same address. Submission and Sent recovery use the profile's separate SMTP and IMAP credentials through the configured Secret Service or vault. A service vault can use its supervisor identity file or `--unlock-fd FD`. Each leg uses its configured verified TLS mode. The send claim pins the installation, IMAP profile, endpoint, authentication method, exact Sent mailbox and UIDVALIDITY before SMTP. The CLI checks the profile revision before dispatch.

Linux checks Sent for the claimed Message-ID after SMTP acceptance. It verifies the complete MIME identity before publishing a receipt, including an auto-filed copy. When a confirmed search finds no copy, the durable APPEND marker precedes the literal. The IMAP command checks the pinned generation again. The stored spool supplies exactly the approved bytes even if the original attachment files change. A partial, mismatched or uncertain result keeps the draft and the operation evidence.

`drafts reconcile --ref REF` uses the recorded receiving target and performs no SMTP submission. It can observe an exact Sent copy after an unknown SMTP reply, while the receipt still distinguishes that observation from a definitive SMTP acknowledgement. An ambiguous APPEND is observation-only. A definitive pre-dispatch refusal permits a new reconciliation attempt under the retained claim. A terminal receipt can be reread locally. Run `sync --account ACCOUNT` to include the observed Sent message in the offline mailbox projection.
For a bound Linux Sent mailbox, a tagged `APPENDUID` can settle the exact submitted literal after a fresh UID generation and Message-ID check. Search-based recovery verifies the complete reviewed MIME identity. A Bcc-only message carries its blind recipients in the SMTP envelope and omits both the `To` and `Bcc` MIME fields.

### SMTP rules

SMTP DATA reads the declared size plus one probe byte.
A short, oversized or unreadable source returns `smtp_source_invalid` before the terminator with `effect_certainty:none`, `retryability:observe_required`, `replay_allowed:false` and recovery `drafts inspect --ref REF --json`.
Write, deadline and transfer failures before the `.\r\n` terminator is attempted return `smtp_data_incomplete`; the transient claim is cleared and an explicit send retry is safe.
Once the terminator write starts, a failed write or unreadable final reply is `smtp_submission_unknown`: keep the claim, reconcile, and never replay while acceptance is unknown.
Final SMTP replies are bounded to 128 lines and 64 KiB including CRLF. Multiline overflow is a protocol failure after DATA and remains `smtp_submission_unknown`, including replies that begin with a negative status; it never proves acceptance or rejection.
EHLO names the RFC 5321 address literal `[127.0.0.1]`, never a local interface address or host name, so no private network detail reaches the server's `Received` header.
Greeting, EHLO/HELO, AUTH, MAIL, each RCPT and DATA acceptance additionally cap received wire bytes at 128 KiB per command; STARTTLS, its verified TLS handshake and automatic post-TLS EHLO share a 1 MiB inbound budget. TLS framing is counted, ordinary fragmented replies work, and overflowing early replies stop before message data or its terminator is sent. Existing TLS message limits and final-reply limits remain enforced.
After DATA, a complete SMTP 4xx or 5xx final reply is a definitive `smtp_rejected` whose `error.message` keeps the full reply and enhanced status; 4xx may be retried by a later explicit send once the server condition is resolved, 5xx needs corrected content or recipients.
If SMTP accepted the message but closing the composed reader fails, MailCLI keeps the acceptance evidence and diagnostic and never submits again.

SMTPUTF8 is decided from actual envelope addresses and raw headers at every MIME level; encoded display names with ASCII addresses and UTF-8 bodies alone do not need it. A message composed in the same invocation carries the composer's record of non-ASCII header text, so its source is not scanned again; a retained recovery spool is scanned.
When the envelope does not already require it, the client inspects the replayable source before MAIL with bounded MIME traversal (8 MiB aggregate header accounting, 4096 entities, nesting depth 64) without rewriting bytes; an unclassifiable structure fails with `smtp_rejected`.
Internationalized envelopes or headers require SMTPUTF8 and 8BITMIME after STARTTLS; otherwise `smtp_utf8_unsupported` stops before AUTH, MAIL, RCPT or DATA, clears the transient claim and keeps the unchanged draft.
Address identity and case are preserved with SMTP quoting restored; there is no transliteration ([RFC 6531](https://www.rfc-editor.org/rfc/rfc6531#section-3.2), [RFC 6532](https://www.rfc-editor.org/rfc/rfc6532#section-3.7)).

MIME composition keeps decoded subjects and display names using bounded UTF-8 encoded words only when needed.
Every generated header line is 998 bytes or shorter excluding CRLF; fields with encoded words use a 76-byte limit and each word stays within 75 bytes without splitting a UTF-8 character.
Message-ID, thread identifiers, address specifications and MIME parameters keep their structured syntax and are never encoded words.
Invalid UTF-8, prohibited controls or a structured token that cannot fit a legal line fail before SMTP with a header-specific `invalid_argument` and no send claim; thread-source validation keeps `invalid_message_source` ([RFC 5322](https://www.rfc-editor.org/rfc/rfc5322#section-2.1.1), [RFC 2047](https://www.rfc-editor.org/rfc/rfc2047#section-2)).
Encoded bodies and attachments stream into the private spool; no complete encoded body is accumulated in memory.

### Sent mirror and evidence

A confirmed result keeps compatibility outcome `sent` and exposes `submission_accepted:true` only for the final SMTP 2yz reply after DATA, plus `sent_copy_observed:true` only for exact Sent persistence; neither confirms recipient delivery.

| Compatibility outcome | `submission_accepted` | `sent_copy_observed` | Meaning |
| --- | --- | --- | --- |
| `sent` | `true` | `true` | Final SMTP 2yz response and exact Sent persistence are observed; recipient delivery is unconfirmed. |
| `sent_mirror_pending` | `true` | `false` | SMTP submission is accepted, Sent persistence is incomplete, and recipient delivery is unverified; do not resubmit. |
| `outcome_unknown` | `false` | `false` | Submission or recording ended before a deterministic boundary; the retained claim blocks replay. |
| explicit SMTP rejection | `false` | `false` | The server rejected the submission; no Sent-copy or recipient-delivery claim is made. |

If SMTP accepted the message but the Sent mirror failed, the outcome is `sent_mirror_pending`; MailCLI never resubmits, and `drafts reconcile` searches and verifies Sent before retrying a known failed APPEND from the retained exact bytes, even when the original attachment paths changed or vanished.
The error keeps the mirror failure's code and cause (for example `error.imap_rejection`), and its guidance stays `phase:mirror`, `effect_certainty:partial` with `recovery.action:reconcile`. An `imap_auth_unavailable` or `imap_protocol_unsupported` failure after SMTP, which carries no tagged rejection, gets the same guidance with an instruction ending "run drafts.reconcile; never repeat SMTP"; before SMTP, `drafts send` keeps its pre-submission guidance for these codes and for tagged rejections, such as a refused LIST or STATUS while resolving the Sent mailbox.
Every Sent APPEND is preceded by a durable mirror-attempt marker with a unique attempt ID; a known pre-APPEND failure may retry only after a fresh Sent search and a new marker.
Each Sent check issues one `UID SEARCH HEADER Message-ID` (a case-insensitive substring match) and verifies every candidate's exact Message-ID header: no exact match appends, one is existing evidence, more than one returns `imap_ambiguous_message_id`, and an incomplete verification aborts without APPEND.
Only one complete SEARCH response with unique positive 32-bit message identities, or a tagged OK without any SEARCH response (iCloud omits an empty one), proves absence or candidates; repeated or malformed SEARCH evidence blocks APPEND. Malformed post-APPEND evidence retains `imap_append_outcome_unknown` and its underlying cause, never authorization to repeat the write.
A literal copy, source-length, deadline or flush failure before the terminating CRLF returns `imap_append_incomplete` and discards the session; reconcile searches Sent, then retries only that APPEND.
Some servers show a stored message a moment later. After a completed APPEND, a search without a match is therefore repeated after 1, 2 and 4 seconds; the APPEND itself is never repeated, and a copy that is visible at once costs no wait. A copy that stays invisible returns `imap_append_outcome_unknown`.
After the terminating CRLF, a failed write or unreadable reply returns `imap_append_outcome_unknown`; reconciliation searches and verifies Sent but never retries automatically, and a duplicate or unprovable result stays `send_mirror_outcome_unknown`.
Missing or changed recovery-spool bytes block APPEND and keep the draft.
Recovery compares the current target with the retained original identity before credential lookup or IMAP contact. Account, endpoint or username changes return `send_identity_unverifiable`, retaining the claim and spool; inspect `send_attempt.recovery_identity` and restore the original target before reconciliation. Password rotation for an unchanged target remains supported.
After SMTP acceptance every mirror rejection requires `drafts.reconcile`; never rerun `drafts.send`.

After terminal evidence, MailCLI writes a private `<REF>.send-receipt` before removing the draft, claim and spool.
The receipt keeps the reviewed `draft_revision`, attempt and completion times, final outcome, `submission_accepted`, `sent_copy_observed`, SMTP response, Message-ID, Sent mailbox, optional UIDVALIDITY, UID and `sent_ref`, and append state.
`sent_ref` in `data.send_result` and `data.send_receipt` is the server ref of the proven Sent copy. `messages raw --ref SENT_REF --export /absolute/new/path --json` saves its exact bytes as evidence at once, without Mail.app and without a `sync`; the other commands that take a server ref accept it too. The field is absent while no Sent copy is proven, when the sender has no bound account, and in results recorded by earlier versions. The retained claim holds the same value as `send_attempt.transport.mirror_ref`.
Repeating `drafts send` with the same revision, or `drafts reconcile`, on a consumed ref returns that receipt without network writes, and `drafts inspect` shows it under `data.send_receipt`.

Crash recovery closes the submit-to-record window.
If the process dies after SMTP acceptance but before the claim update, `drafts reconcile` finds `outcome_unknown` with a Message-ID and verifies it against Sent: exactly one match is fetched and checked against Message-ID, sender, To and Cc roles (local part exact, domain case-insensitive), subject, body and complete MIME fingerprint before the claim becomes `sent`, proving a Sent copy, not delivery.
Sent verification uses an owned streaming FETCH source bounded by the 1 GiB composed spool limit, hashes decoded attachments incrementally within the 512 MiB aggregate and 100-attachment limits, and keeps the existing 16 MiB text-part and 64 MiB header bounds. The source must match its declared length and close successfully before adoption. Legacy byte-only fetchers retain the 64 MiB source cap and fail closed for larger candidates.
Duplicate matches, an identity mismatch or an unreadable candidate fail closed; absence returns `send_outcome_unverifiable` with manual remediation and never triggers an automatic retry, and a fingerprint mismatch returns `send_fingerprint_mismatch`.
Legacy claims without a Message-ID stay blocked with `send_reconcile_unavailable`, and claims without a versioned MIME fingerprint or original IMAP recovery identity with `send_identity_unverifiable`. The original target is never guessed from current configuration; unresolved legacy claims need manual Sent verification. Historical terminal receipts and store-baseline reconciliation remain readable.

If the process stopped after publishing a spool but before creating its claim, the next send holds the exclusive draft lease, verifies that no claim exists and that the exact spool is a bounded regular mode-0600 file with unchanged identity, removes it and composes afresh.
An ambiguous or foreign spool is kept and `drafts send` refuses before SMTP with `send_recovery_spool_changed` (`effect_certainty:none`, `retryability:user_input_required`, recovery `drafts.inspect --ref REF --json`).
Its `error.unclaimed_spool` reports only no-follow metadata (absolute path, object type, owner UID, four-digit octal mode) after the lease confirms no claim exists.
Manual removal is safe only after confirming no retained claim, a free draft lock and unchanged metadata; remove only that object, and for a symlink only the link.
The same code from accepted-send reconciliation carries no spool evidence, keeps `partial`/`observe_required` guidance and never recommends deletion or SMTP replay.

An SMTP AUTH reply in the 4xx range (RFC 4954 `454`) returns the transient `smtp_auth_unavailable` with safe-retry guidance, since AUTH precedes `MAIL FROM`; `535` and other 5xx replies keep `smtp_auth_failed`.
A failed TCP connection to the SMTP server returns `smtp_connect_failed` with safe-retry guidance: no SMTP command was sent. A canceled or expired caller context during the dial keeps `smtp_timeout`.
Typed transport codes surface verbatim: `smtp_auth_failed`, `smtp_auth_unavailable`, `smtp_connect_failed`, `smtp_rejected`, `smtp_tls_failed`, `smtp_timeout`, `smtp_transfer_timeout`, `smtp_data_incomplete`, `smtp_source_invalid`, `smtp_submission_unknown`, `imap_connect_failed`, `imap_auth_failed`, `imap_auth_unavailable`, `imap_protocol_unsupported`, `imap_sent_mailbox_not_found`, `imap_ambiguous_mailbox`, `imap_append_failed`, `imap_append_incomplete`, `imap_append_outcome_unknown`, `imap_ambiguous_message_id` and `imap_timeout`.
Lookup traverses wrapped and joined causes, and an outcome-uncertain code stays public even when cleanup failures are joined.
Never infer recipient failure from an empty local search right after SMTP acceptance; verify the recipient side with the exact Message-ID once available.

## Visible handoff

`drafts handoff` opens a visible new-message compose window through the macOS Compose Email sharing service, linked into the binary without Apple Events, a helper executable or UI coordinates, and never sends.
It requires Mail.app as the current `mailto:` application and supports new drafts with To recipients only; explicit From, CC, BCC, reply and forward semantics are rejected because AppKit exposes one role-less recipient array.
Every attachment is rechecked against its recorded size and SHA-256 and copied into a mode-0700 private staging directory with one subdirectory per attachment and mode-0400 files; only those snapshots reach the sharing service.
Same-size replacements, symlinks, deletions, inode changes and fingerprint mismatches fail closed with `handoff_attachment_missing`, `handoff_attachment_unreadable` or `handoff_attachment_changed` before dispatch.
The command waits for the sharing-service delegate instead of treating invocation as success; the dispatch phase has a fixed 10-second deadline.

`data.draft_handoff.outcome` is `handed_off`, `not_handed_off` or `unknown`.
`handed_off` proves only native delegate acceptance, never saving, sending, delivery or window closure.
Before native dispatch, cancellation returns error code `handoff_canceled_before_dispatch` with public outcome `not_handed_off` and cleans the attempt and staged evidence.
After dispatch, cancellation, timeout, an untyped failure or an unparseable native result returns `handoff_outcome_unknown`, suppresses a late success, keeps the attempt ID and snapshots, and blocks retry with `handoff_retry_blocked`.
Inspect Mail.app and run `drafts handoff-reconcile --ref DRAFT_REF --attempt ATTEMPT_ID --outcome opened|failed --confirm --json` to record the observed outcome and remove the claim and snapshots.
The attempt lifecycle uses `prepared`, `dispatched`, `outcome_unknown`, `confirmed_opened`, `confirmed_failed` and `canceled_before_dispatch`; the confirmed states describe only the sharing-service delegate result.
Confirmed and canceled outcomes are durably recorded before snapshot deletion. Interrupted cleanup resumes with the same outcome through `handoff-reconcile`; use `--outcome failed` for canceled attempts. A conflicting outcome is rejected. Snapshot retention clears after verified root removal, before claim removal; missing roots are accepted only with terminal cleanup evidence or a partial prepared claim. Prepared cleanup removes the staged suffix first so a restart still sees a valid prefix. Unknown dispatch stays protected. A new handoff may recover canceled pre-dispatch cleanup, but never automatically clears a confirmed or unknown dispatch; confirmed orphan cleanup remains guarded against draft reappearance.
AppKit has no supported compose-window close operation, so MailCLI never claims a window was closed.
Cleanup failures return `handoff_attachment_cleanup_failed` or `handoff_claim_cleanup_failed`.

Retained attempts appear as `handoff_attempt` recovery metadata in every draft detail view, field selection, output-size fallback and export response: attempt ID, timestamps, outcome, dispatch state, snapshot retention, count and byte total, without names, paths or contents.
A prepared retry rechecks the exact attempt ID and requires `prepared` state with dispatch not started before cleaning staging.

## Mailbox mutations and batch

Mutations (`messages mark`, `messages move`, `messages copy`, `messages delete`) execute over IMAP directly and return typed server-truth evidence.
On macOS they take a store-bound ref, whose identity includes the locally verified RFC Message-ID when present, or a [server ref](#server-refs-on-macos). Mail's local index reflects those server changes after Mail synchronizes.
On macOS, mutation identity resolution loads the referenced active account with the same bounded Sent-history evidence as account listing, falls back to the complete catalog for inactive-account errors, shares one binding snapshot per invocation and reloads credentials per attempt.
Resolution errors are `account_reference_corrupt`, `account_reference_version_unsupported`, mixed `account_reference_invalid`, `account_disabled`, `account_identity_missing` and `account_degraded`; messages expose only short SHA-256 fingerprints of invalid references.

### Server refs on macOS

`messages mark`, `messages move`, `messages copy` and `messages delete` accept the server ref of `messages new` or `sent_ref`, so a message can be changed before Mail.app has loaded it.
The server ref replaces the local index row. Before the change MailCLI reads the message's flags and header block over IMAP: they prove that the ref still names a message, protect drafts and supply the Message-ID that guards the destination of COPY, MOVE and DELETE.
An outdated server ref fails with `stale_reference` before any change; take a current ref from `messages new`.
MOVE ends the source UID. When the destination UID is known, `data.message_state.ref` is the server ref of the moved message; otherwise it stays the source ref.
The result's summary comes from the server headers and flags, and Mail's local copy follows with its next synchronization.

### Mark

`messages.mark` keeps `data.message_state.server_truth` on success and post-dispatch errors: operation ID, UID, mailbox, UIDVALIDITY, `flags_source` (`STORE` or `FETCH`), `flags_state` (`observed`, `missing` or `unverified`) and nonempty `actual_flags`.
Observed empty flags are a confirmed empty set, and summary booleans derive from that observation; missing or unverified state keeps labeled local cached booleans.
`UID STORE` responses are consumed through tagged completion by UID attribute; each performed phase is verified, and insufficient proof triggers one targeted `UID FETCH <uid> (UID FLAGS)` on the same exclusive session, because tagged OK alone ignores nonexistent UIDs ([RFC 3501 section 6.4.8](https://www.rfc-editor.org/rfc/rfc3501.html#section-6.4.8)).
Each response sequence is bounded to 1,024 logical responses and 4 MiB; a UIDVALIDITY change after dispatch invalidates the evidence without replaying STORE.
Contradictory flags return `imap_flags_mismatch`, a vanished target `imap_message_not_found`, and unavailable verification `imap_flags_outcome_unknown`, all `ok:false` with exit `1` and no blind replay.

`--junk true` removes `$NotJunk` and adds `$Junk`; `--junk false` does the reverse.
A preflight FLAGS read drops no-op changes and checks every needed change against the mailbox's PERMANENTFLAGS before any write; removals precede additions and unrelated flags are kept.
`\*` permits keywords but never unlisted system flags, and missing PERMANENTFLAGS permits permanent changes ([RFC 9051 section 6.3.2](https://www.rfc-editor.org/rfc/rfc9051#section-6.3.2)); a verified no-op succeeds without STORE.
Both standardized junk keywords present means no classification and `junk:false` ([RFC 9051 section 2.3.2](https://www.rfc-editor.org/rfc/rfc9051#section-2.3.2)); unprefixed `Junk` and `NotJunk` are deprecated ([IANA keyword registrations](https://www.iana.org/assignments/imap-keywords/imap-keywords.xhtml)) and kept as unrelated keywords.
Unsupported required changes return `imap_flags_unsupported` with the observation and no STORE; a rejected later phase returns `imap_flags_partial` with `outcome:partial`, and a permission withdrawal during a STORE can leave `outcome:unknown`.
Guidance reports `effect_certainty:none` before STORE or after a first definitive rejection, `partial` after a verified phase, and `unknown` when the outcome is unavailable; every failure requires inspecting state and permissions before another mutation.
A successful observation describes the state at completion, not a guarantee against later changes by other clients.

### Copy, move and delete on macOS

Transfers supplement a verified local UID with the Message-ID from the bounded local header block even when the reference omits it. If that source is unavailable, a supported bounded IMAP header read can supply it without fetching the body. Flag-only mutations retain their direct UID path. A genuinely absent Message-ID still cannot guard COPY or the MOVE fallback; native MOVE without one continues to require verified COPYUID evidence.

COPY records a deterministic operation identity before dispatch with the source account, source and destination UIDVALIDITY and UID, and any strict single-UID `COPYUID` mapping.
The destination is searched by exact Message-ID on the mutation session while the account's cross-process mutation lock is held. MailCLI peers serialize this check and dispatch; a verified matching destination prevents another COPY and returns `imap_copy_outcome_unknown` with the destination UID, and a failed check also stops dispatch.
A source without a Message-ID cannot be checked and is refused; with `MAILCLI_IMAP_MUTATION_LOCK=off` only process-local ordering remains.
A lost or incomplete final response returns `imap_copy_outcome_unknown` with the evidence so far and `replay_allowed:false`; observe the destination by exact Message-ID instead of repeating the write. Unresolved `copyAttempts` live only in one Client's memory; a subsequent process cannot inherit them. Destination observation can be delayed, unavailable or ambiguous, and an absent immediate match does not prove no COPY occurred. The destination guard provides no cross-process exactly-once guarantee.
Before a COPY or MOVE is written, validation, cancellation or deadline failures keep `not_started` evidence with the source UIDVALIDITY and stop without destination reconciliation.
Proven no-effect cancellation and transient failures permit safe replay (`retryability:safe`, `replay_allowed:true`, `recovery.action:retry`); validation and configuration failures require correction (`user_input_required`, `recovery.action:correct`).
A partial command write or missing final response stays `unknown`, and retained partial effects always forbid safe replay.

MOVE and DELETE keep source observation, exact Message-ID destination guard, dispatch and verification inside the existing account mutation lock. An existing or ambiguous destination stops without transferring or deleting the source; the lock orders MailCLI peers, not unrelated mail clients.
Authenticated capabilities choose native MOVE or the COPY fallback; capabilities are validated once per session, and a greeting alone never establishes support. Unknown or rejected discovery stops without mutation; NO/BAD from supported MOVE never authorizes COPY.
The source UID must exist in the selected UIDVALIDITY before dispatch. Native completion requires source absence plus a verified destination UID/generation from strict COPYUID or one exact independent Message-ID; tagged OK alone is insufficient. Generation-bound native operations without Message-ID require usable COPYUID and verified effects. Rejected or unprovable outcomes return `imap_move_outcome_unknown` with retained mapping and proven effects, without replay.
Fallback requires an independent Message-ID and checks every needed source deletion flag before COPY; unsupported changes stop with zero COPY, and an already-set flag needs no unsupported STORE. Missing COPYUID requires a unique destination observation before source STORE. Successful UID EXPUNGE must also prove source absence.
The fallback records `source_flag` only after bounded STORE/FETCH observation proves `\Deleted` for the selected source UID and UIDVALIDITY, and dispatches `UID EXPUNGE` only after that proof; without UID EXPUNGE it defers cleanup and counts foreign deleted UIDs without a plain EXPUNGE.
`server_truth.expunge_branch`, `foreign_deleted_count` and `completed_effects` keep the proven MOVE phases (`copy`, `source_flag`, `uid_expunge`, `cleanup_deferred`).
A later flag failure returns `imap_move_outcome_unknown` with partial COPY evidence and actual flag state under `data.message_state` or `data.delete_result`; neither COPY nor STORE is replayed automatically.
`messages delete` moves to the account's Trash after `--confirm` and returns `delete_result`; a message already in Trash returns `message_already_trashed`.
Permanent irreversible deletion is not offered.

### Linux mailbox mutations

Linux uses the account's local IMAP credentials and a synchronized source membership bound to the installation, profile, mailbox generation and UID. Both local references and Linux-scoped server references can identify that membership. Run `sync --account ACCOUNT` before mutating a source absent from the mirror. A destination must be a mailbox ref from the same account. The current server catalog and destination generation must agree with the synchronized identity. Trash requires a unique selectable IMAP `\Trash` or an explicit profile role override. Deleting requires `--confirm`. Any mark, move or delete of a draft requires `--allow-draft`.

The account's synchronization lock serializes MailCLI mutations and sync across processes. Accounts use independent locks. Linux opens configured credentials before waiting for that lock and verifies the profile again before dispatch. A service vault can use the configured supervisor credential directory. Individual commands also accept `--unlock-fd` for the vault identity descriptor. Mailbox changes require online access.

Before a change, SQLite records its stable operation ID, bound source, requested flags or destination, and preflight observations. After the server responds, a separate commit records the evidence before a local projection transaction. A restarted command can finish a pending projection using that evidence. An indeterminate dispatch remains in the journal with its operation ID and independently proved phases. Repeating the same transfer observes or returns its recorded outcome without another transfer. A preflight refusal or a proven no-effect response leaves the command eligible for another attempt. A completed mark checks current flags again.

Inspect a recorded change with `mailcli messages effect --account ACCOUNT_REF --operation-id OPERATION_ID --json`. The `mailbox_effect` result contains the durable journal phase, certainty and available source and destination proof. Inspection works offline and retains historical entries after a restore. Add `--observe` to verify the exact current-epoch operation through bound UID and UIDVALIDITY reads and finish its local projection when the evidence is sufficient. An observation leaves missing mappings and contradictory flags unresolved and retains the underlying classification. Inspecting and observing the journal never dispatch COPY, MOVE, STORE or EXPUNGE.

Linux projects exact observed flags, verified source removals and destinations identified by a single-source `COPYUID` in the expected generation. A new destination enters the local list when its flags and membership are proved or when sync observes it. A newer local observation takes precedence over an older pending projection. A Message-ID alone never proves a transferred membership. A tagged COPY acknowledgement without a destination UID mapping leaves the effect unresolved. When MOVE falls back to COPY, a verified destination `COPYUID` is required before changing source flags. If UID EXPUNGE is unsupported, the result reports partial completion and retains the source flag evidence and unrelated deleted messages. The command never uses mailbox-wide expunge.

Mailboxes with modification sequences use CONDSTORE for flag changes. Each STORE uses the exact previously observed revision via `UNCHANGEDSINCE`. A concurrent change can reject that phase without overwriting the other client's flags. Any earlier proved effects remain in the journal. See [RFC 7162](https://www.rfc-editor.org/rfc/rfc7162#section-3.1.3).

### Batch

`mailcli batch --input FILE|-` accepts one JSON object with an `operation` (`read`, `attachment_save`, `mark`, `move`, `copy` or `delete`) and an ordered `items` array.
Each item has a unique trimmed `id` and a message `ref`, either store-bound or a server ref; attachment saves also need `attachment_id` and an absolute `output_path`, marks at least one of `read`, `flagged` or `junk`, and moves and copies a `mailbox` ref.
`move` and `delete` items accept `allow_draft_mutation`; `copy` rejects it.
A `delete` batch requires the invocation's `--confirm`, which every other operation rejects, and `--concurrency` overrides the request's worker limit.
The request is capped at 16 MiB, 100 items, and eight workers (default two).
Capabilities publish these bounds as `limits.batch_operations`, `default_batch_concurrency`, `maximum_batch_concurrency`, `maximum_batch_items` and `maximum_batch_input_bytes`.
Before dispatch, every item, duplicate ID, attachment destination and operation-specific ref is validated. Mark, move and delete need unique sources. macOS compares decoded store identity, and for server refs the account, mailbox path, UIDVALIDITY and UID. If a batch contains local refs and server refs of one account, it also reads the header block of each of these server refs, looks for the local copy and rejects a local ref and a server ref of the same message. A message that cannot be read does not stop the batch; its item reports the failure. After a failed connection or login the other server refs of that account are not checked. Linux compares the account, store epoch, exact mailbox path, UIDVALIDITY and UID. Copy may repeat a source across distinct destinations compared by account and NFC-normalized path. Conflict errors name item IDs without ref values.
Items then run on the invocation's single store and transport graph through the same single-operation paths.
On Linux, `--offline` applies to read and attachment-save batches. Online items share credential resolution for the same account revision and use the same account lock and journal as their single-command equivalents.
Compatible Linux batch items share the writable mirror handle and authenticated IMAP pool for the invocation. Each item still validates the live profile revision, store and restore epoch, and the source and target UID generations before dispatch.
Linux sync, mailbox effects and Sent settlement wait up to five seconds for the account lock, or until the command is canceled or its deadline expires. An expired lock wait reports `imap_account_busy` before any mailbox effect starts. If SMTP already accepted a message, the draft retains that result and `drafts reconcile` can finish the pending Sent copy.

Results keep input order under `data.batch_result`; each item has `state` (`completed`, `failed`, `skipped`, `skipped_budget` or `uncertain`) and, when applicable, `error.code`, `error.message`, `retryable` and `error.guidance`. A failed item carries the complete guidance of its single command, with the step the user must take in `recovery.instruction`. Mutation items carry the same `message_state` or `delete_result` evidence as single commands.
`batch_canceled` marks an item that never started; its message says whether the batch was canceled or its time limit ended. An active canceled mutation is `failed` when transport evidence proves `not_started` or `rejected` with no completed effects; missing, partial or unknown dispatch evidence remains `uncertain` and must not be replayed. Mutation aliases use the same effect guidance as their single-command counterparts.
There is no automatic retry: submit again only failed or skipped items whose error says `retryable:true`, never successful or uncertain mutations. After the user canceled the batch, submit items again only when the user asks for it.
The `retryable` value of every item follows `error.guidance.replay_allowed`. A failed attachment save keeps verified `saved_attachment` evidence.

Read items default to the `metadata` projection like `messages get`; request-level `defaults.view` or `defaults.fields` is valid only for `operation:"read"`, item-level selectors override them, and `view` and `fields` are mutually exclusive at each level.
Concurrent reads account for requested bodies and headers before retaining results, and completed items pass exact projected-envelope admission.
Read overflow stops new reads, cancels and joins in-flight reads, keeps completed outcomes and marks never-started items `skipped_budget`.
It returns one bounded `output_too_large` envelope with at most the first 10 item IDs and states plus full counts, proves `effect_certainty:none`, and sets `retryability:user_input_required` and `replay_allowed:true` so the caller can narrow `view` or `fields` or raise `--max-bytes` and replay the same read batch.
Mutation batches do not use this cancellation policy; their overflow keeps effect-aware, non-replayable guidance and completed-effect evidence.

## Accounts and bindings

This chapter describes macOS. On Linux, see [Linux account setup](#linux-account-setup).

### Account catalog

The account catalog separates the transport `type`, stable `display_name`, `discovered_sender_identities` and `configured_sender_aliases`; `email_addresses` remains their compatibility union.
Account identity resolution is local-store-only.
Sender identities come from the newest bounded Sent-history window, defaulting to 2,000 messages. This limit can't be changed from the command line. The capability manifest also publishes the built-in maximum of 10,000.
Each account carries `identity_coverage` with `source`, `state`, `observed_messages`, `limit` and `more_available`.
States are `complete`, `bounded` (usable identities, more Sent history outside the bound), `not_observed` (no sender inside the bound), `no_valid_sender` (history exhausted without a valid sender), `no_sent_mailbox`, `unavailable`, `not_applicable`, and `configured` with `source:"account_binding"` for a bound account without Sent history.

Account listing may return a partial catalog with `data.complete:false`; `data.identity_coverage_complete:false` separately reports bounded or unavailable sender history.
Account-local cache, special-use or sender-data failures keep the account listed with `state:"degraded"`, a stable `degraded_reason` and `degraded_remediation`; unreadable or malformed mailbox caches use `degraded_reason:"mailbox_cache_unreadable"`, while parser-level `mailbox_cache_malformed` stays an internal diagnostic.
A mutation targeting a degraded account returns `account_degraded`, while a global SQL or schema failure returns `account_catalog_incomplete` with `mailcli doctor` remediation instead of invoking Apple Events.
A disabled account returns `account_disabled`; an account without a provable credential-backed sender returns `account_identity_missing`.
`accounts list` reports per account `direct_ops_supported` and `direct_ops_reason` (`provider_supported`, `binding_hosts` or `unsupported_provider`) from the same endpoint resolution that sends and mutations use; the manifest publishes the vocabulary under `limits.direct_ops_support_reasons`.

### Bindings and send setup

Explicit bindings live in a private versioned JSON file in the MailCLI application-support directory and hold only the stable account ID, permitted sender aliases, the credential lookup identity and optional explicit SMTP and IMAP host-port endpoints; passwords stay in the Keychain.

Configure a supported account with `mailcli send setup --account ACCOUNT_REF --from ALIAS [--credential-account LOGIN]`.
Without `--account` (and without `--remove`), setup reads the account catalog like `accounts list` and binds the single account whose sender identities contain `--from`; a missing catalog returns `account_catalog_incomplete`, no owner `account_identity_missing` and several owners `account_binding_ambiguous`, all before the password prompt. A single owner is bound only when the catalog is complete and every other account's `identity_coverage.state` is `complete` or `configured`; otherwise another account might also own the address, and setup returns `account_catalog_incomplete` naming the accounts with incomplete coverage, so pass `--account`. Every stored password therefore has the binding that reply and account-scoped drafts need, which otherwise fail with `account_binding_missing`.
The command checks that all aliases and the credential identity resolve to the same supported provider, stores the password under the credential identity, and atomically upserts the alias binding.
Accounts on other domains add `--smtp-host HOST --smtp-port PORT --imap-host HOST --imap-port PORT` together with `--account`.
Each host-port pair must be complete, ports must be in 1–65535, and hosts must be fully qualified public DNS names or public IP literals; loopback, private, link-local, multicast, unspecified addresses and reserved names (`localhost`, `.localhost`, `.local`, `.internal`, `.home.arpa`, `.lan`, `.corp`) fail with `account_binding_host_invalid` before the password prompt.
Explicit endpoints skip the provider check per leg: a fully explicit binding covers both SMTP and IMAP, while a single explicit leg falls back to the provider table for the other.
Rerunning setup for a binding keeps its endpoints and credential identity unless host flags or `--credential-account` are supplied again; any host flag replaces all four fields together, and host flags without `--account` are rejected.
`--remove` deletes the selected Keychain credential and keeps the binding for reconfiguration.
Before prompting or storing a password, setup validates the complete planned binding against the observed document, including provider-family, alias and binding-count limits. The final locked merge still checks concurrent changes. Password input is one line bounded to 4096 bytes including CRLF; EOF with data is allowed, other read failures abort without exposing or storing partial input. SIGINT/SIGTERM and caller cancellation stop input waits and prevent new Keychain writes; terminal settings are restored on controlled exits and restoration failures are reported. Native Keychain calls keep their synchronous behavior once started.
Send-time validation skips the Sent-history scan for bound accounts because permitted senders come from the configured aliases.
An alias shared by several bindings returns `account_binding_ambiguous` until an explicit account ref is supplied; a binding whose account is no longer enabled returns `account_binding_stale`.

Updates serialize read, merge and atomic publication under cross-process locks in stable order: the legacy binding lock first, then `account-bindings.lock` for the standard `account-bindings.json` (custom basenames use `account-bindings-<full lowercase SHA256 of basename>.lock`).
Lock inodes are never unlinked; contention returns `account_binding_busy` after two seconds or earlier on cancellation.
Publication uses a pinned parent directory, verifies the written file after rename and directory sync, and sweeps only its own basename-hashed temporaries older than ten minutes; ordinary reads never repair permissions.
Credential caches are invalidated right after a successful Keychain write.
A later failure returns `data.partial_effects` in order: `keychain_store:complete`, then `binding_publish:none|unknown|complete`, then `lock_release:failed` when a lock release fails.
`none` means the rename did not happen, `unknown` that the rename completed but directory sync or identity verification failed, and `complete` that publication succeeded even if a lock release failed later.
The locked merge compares implicit credential and endpoint fields with the pre-prompt snapshot; divergence returns `account_binding_changed` with `binding_publish:none` and no replay.
Recovery is read-only `mailcli accounts list --json` followed by an explicit setup decision; MailCLI never retries or rolls back the Keychain credential automatically.

## Mail.app integration

Mail.app is involved only in `sync` without `--check`, `doctor --live`, targeted fallback listing when the store cannot open, and visible handoff.
Everything else works while Mail.app is closed: reading and searching local mail, `messages new`, replying, forwarding, mailbox changes, sending and Sent reconciliation.
Every Apple Events caller acquires one BSD advisory lock at `~/Library/Application Support/MailCLI/mail-access.lock`; acquisition is capped at two seconds and concurrent callers return `mail_busy` before contacting Mail.
The gate requires an already-running Mail process with bundle identity `com.apple.mail` and binds the bridge to that exact PID. Without one the command returns `mail_not_running`, and nothing is dispatched.
MailCLI never starts, activates, quits, kills or restarts Mail.
Before a potentially mutating Apple Event, the gate writes and synchronizes an exact-PID recovery marker under the lock; a failed write prevents the event, a definite completion clears it, and an incomplete call leaves it so later live operations fail with `mail_recovery_required` until that Mail process has been replaced. The bridge checks for cancellation immediately before dispatching `synchronize` or `checkForNewMail`: a cancellation seen there returns `operation_canceled` or `operation_timeout` and clears the marker, while a bridge failure after the dispatch counts as incomplete.
Each bridge call owns one private `osascript` process group, terminates remaining members and verifies group absence before releasing the gate; large requests pass through a private temporary file rather than process arguments.
A failed Mail.app property read is reported, never presented as a value. An account whose `enabled`, `name` or `email_addresses` read failed is listed with `state:"degraded"`, `degraded_reason:"mail_app_property_unreadable"` and unavailable identity coverage; an account whose identifier read failed cannot be listed, and resolving an account reference that matches no readable identifier then fails with `mail_error` instead of `not_found`. Either makes the fallback account catalog `complete:false`. A fallback message row with a failed flag read reports `flags_state:"unverified"`, and one with a failed attachment read reports `attachment_count_state:"unknown"`; their `false` and `0` are placeholders. Selecting `read`, `flagged`, `junk` or `deleted` keeps the `flags_state` peer. A fallback row's `size: 0` means unknown, not empty. A failed subject, sender, Message-ID or date read leaves the empty value, so on this path an empty value can also mean unknown. A mailbox name that cannot be read fails path resolution with `mail_error` instead of `not_found`.
SIGINT, SIGTERM and cancellation write a private bridge marker that the script checks before mutation; a retained compose backend returns `compose_cleanup_failed`, and only a bridge exceeding the 15-second cleanup grace is force-stopped.
Incomplete reads, live probes, sync triggers and Automation denial never create false recovery state.

Gate state is opened relative to pinned no-follow directory descriptors; the lock must be a current-user-owned regular file with one link.
Symlinks, hardlinks, foreign owners, non-regular files or identity replacements fail before dispatch with `mail_access_gate_unsafe`, which requires inspection and a verified recovery plan.
A corrupt marker stays untouched while Mail runs and returns `mail_access_gate_corrupt` (`mail_busy` when process lookup times out); quit Mail.app and retry, and only a verified stopped-process check lets MailCLI clear the file contents and return `mail_not_running`.
Never remove or replace `mail-access.lock`.

The bridge resolves accounts at most once per invocation, validates the fallback listing page limit of `1..25` before contacting Mail, and resolves one account, mailbox path and message ID per direct operation; Mail `whose` queries and mailbox-wide `messages()` reads are forbidden.
The fallback gateway is read-only (account listing, message listing, probing and sync).
Production clients reject scripted draft save and outbound attachment insertion with `compose_automation_unsupported` before acquiring the gate.
`sync` without `--check` triggers Mail's refresh; it does not prove completion.
`doctor` checks the read store without Apple Events and adds a `send-bindings` check: `warn` lists every IMAP account without a send binding with its `send setup --from ADDRESS --account ACCOUNT_REF` command, `pass` counts bound accounts, and neither makes doctor unhealthy. `doctor --live` verifies the Mail process identity and asks for the Mail version through one read-only Apple Event and never creates, saves or sends a message.
`doctor --diagnostics` reports only named phase durations in milliseconds, without message content, addresses, attachment data or paths.

## Security

Complete local reads use the platform's local mail data without provider credentials. Linux stores its configured secrets in Secret Service or an encrypted age vault. The XDG data directories hold mail, drafts and retained effect evidence. See [Linux backup and recovery](#linux-backup-and-recovery) for the protection and restore boundaries.

### Network connections

MailCLI has no telemetry. It contacts only these servers:

| Server | When |
| --- | --- |
| Your mail provider's IMAP and SMTP servers | Reading from the server, mailbox changes, synchronization on Linux and sending. |
| GitHub | Installing, `mailcli update` and `mailcli update --check`. A build from source also downloads Go modules from the Go module proxy. |
| Google or Microsoft sign-in | OAuth authorization and token renewal on Linux. |
| DNS and your mail domain | `mailcli accounts setup` on Linux, when MailCLI doesn't know the domain. It looks up the domain's mail server records and, if they are incomplete, reads `autoconfig.DOMAIN` and the domain's `.well-known/autoconfig` address over HTTPS. |
| `autoconfig.thunderbird.net` | Only after you agree, when your mail domain names no servers. It receives a mail domain, never your address or password. |

On macOS, Apple Mail makes its own connections. MailCLI can ask it to check for mail with `sync`.

### macOS account and filesystem protection

MailCLI uses the accounts and local files configured in Mail.app. Direct SMTP and IMAP use separately provisioned app-specific credentials. MailCLI never extracts Mail.app's passwords, OAuth tokens or cookies.
The one stored secret is the per-account app-specific password that `mailcli send setup` writes to the macOS Keychain (`mailcli-smtp` service) at a no-echo prompt; it never appears in output, logs, chat, argv or state files and goes only to the provider's SMTP and IMAP endpoints.
Keychain bridge buffers are zeroed before release and the IMAP LOGIN command is wiped after writing; platform boundaries (a Go string password, CoreFoundation-owned `CFData`, garbage-collected copies) mean wiping bounds exposure time rather than guaranteeing erasure.
Account identifiers with an embedded NUL byte fail with `keychain_invalid_identifier` before any Keychain call.
A Keychain read still blocked after 2 seconds writes one stderr line naming the account and asking for Always Allow; stdout and JSON envelopes stay unchanged.
When stderr is a terminal, an IMAP operation, SMTP session or Linux OAuth token refresh still running after 2 seconds writes one line such as `mailcli: still waiting for the IMAP server at imap.gmail.com` to stderr, at most once per phase and server or account ID per invocation; pipes and agents see no such line, and stdout is unchanged.
A Keychain read that waits for the macOS approval prompt ends with the command: Ctrl-C, SIGTERM or the command deadline return `operation_canceled` or `operation_timeout` before any SMTP or IMAP contact, send and reconcile errors name the pending approval, and send claims stay unchanged.
Targeted IMAP, discovery and sync-check resolution validate endpoints before credential access and carry the selected password directly into the configuration, with one Load for a successful identity. Only a missing Keychain item or empty stored password permits another eligible alias; exhausted/missing credentials use `imap_credentials_missing` and `send setup` guidance. Other Keychain read failures retain their typed cause and stop alias/network work; unlock or permit Keychain access for `keychain_load_failed` instead of replacing the password. Direct send, delivery and Sent reconciliation likewise preserve credential read failures; only actual missing/empty passwords use `smtp_credentials_missing`. Reconciliation retains its existing send claim and never resubmits SMTP after a credential failure. Credentials are not cached by this resolution path.

Keychain items carry no MailCLI-defined access control: `kSecAttrAccessControl` needs entitlements an ad-hoc signed binary lacks (`errSecMissingEntitlement`), and the deprecated `SecAccess` API cannot express a stronger identity.
macOS adds its own partition list: code without an Apple-issued Team ID is recorded by cdhash, so each new binary, including every rebuild and update of MailCLI, needs one consent ("Always Allow" adds that cdhash); measured on 2026-10-08 with the `mailcli-smtp` items, whose list held one `cdhash:` entry per approved build.
The residual risk is that a same-user process the user approves, or the approved MailCLI binary itself, can read the app-specific passwords; effective mitigations are the credential's narrow, revocable scope, optional Keychain auto-lock, and removal through `send setup --from ADDRESS --remove`.
A per-binary ACL becomes feasible only with a Developer-ID signing identity with Keychain entitlements.

On macOS, MailCLI-owned review drafts, historical send and save claims, terminal send receipts, accepted-message recovery spools, account bindings and cross-process locks default to `~/Library/Application Support/MailCLI` (`os.UserConfigDir()`). The IMAP excerpt cache stores readable mail text under `~/Library/Caches/MailCLI/excerpts`; its 30-day limit governs reuse, and expired files can remain on disk until a later cache write triggers daily pruning. Temporary FETCH spools, outbound MIME spools other than `drafts send` (which composes in the draft directory) and interactive draft editor files use the process temporary directory (`TMPDIR`). Apple Mail owns its local mail store and search index.
State directories use mode `0700`; drafts, claims, receipts and spools use mode `0600`. Only draft-writing operations create the draft directory; `drafts list`, `inspect`, `preview`, the edit read, send-receipt reads, reconciliation and `drafts prune` without `--confirm` leave a missing directory absent (empty list or dry run, `not_found` for a valid ref, `invalid_argument` for a malformed one).
With FileVault enabled, those default storage locations receive encryption at rest when they reside on the protected macOS Data volume. Check the actual storage protection for relocated paths, external attachments, exports, temporary locations outside that volume and backup destinations. While the volume is unlocked, authorized processes running as that user can still read files according to filesystem permissions. [Apple FileVault documentation](https://support.apple.com/guide/security/volume-encryption-with-filevault-sec4c6dc1b6e/web)
To remove all local state, see [Uninstall](#uninstall). The excerpt cache is safe to delete at any time.
Structured output excludes body content unless requested, and diagnostics avoid subjects, bodies, headers, recipient lists and attachment bytes unless needed to identify the failed operation.
Received attachment and content exports require new absolute destinations and refuse overwrites and unsafe path substitution.
Mutations require explicit intent; send and destructive operations require confirmation and reviewed-state checks; handoff opens UI without sending.
HTML keeps a bounded semantic allowlist, removes active and remote resources and reports value-free diagnostics (see [Rich content](#rich-content)).

## Linux

On Linux, MailCLI sets up accounts, synchronizes and searches mail, saves attachments, creates and sends drafts, changes mailboxes and runs batches. `sync --watch` keeps the local copy current.
Run `mailcli capabilities --json` for the commands of your build. Known unavailable commands return `unsupported_platform` before opening the store, contacting a provider or launching an editor or compose process. The two visible Apple compose handoff commands are specific to macOS.
Two Linux topics have their place in other chapters: [Sending on Linux](#sending-on-linux) and [Linux mailbox mutations](#linux-mailbox-mutations).

Linux storage resolves a `mailcli` subdirectory under each absolute XDG root. Defaults are `~/.config`, `~/.local/share`, `~/.local/state` and `~/.cache`. MailCLI accepts trusted home and explicitly configured XDG aliases after checking their ownership and ancestry. The application subtree uses pinned directories and refuses symlink components. Private directories require mode 0700, with mode 2700 accepted for Linux setgid inheritance. Private files require mode 0600 and a single hard link.

An unsafe account directory ancestor returns `linux_private_path_unsafe`. The error and `doctor` identify the directory, its mode and the reason. On a directory intended for private use, remove unintended group write access with `chmod g-w` or correct the reported ownership or other write permissions. For an intentionally shared directory, use a private XDG base outside the shared tree. For an existing account catalog, keep its binding to the original data root when moving configuration.

The account catalog is a versioned `accounts.json` under the config root, bound to the data root's persistent `store-id`. Account entries contain endpoint settings and opaque credential references. Catalog updates require the expected account revision, owner-private files and directories, and local filesystem locking. Discovery does not create these roots.
The Linux Secret Service adapter uses an existing user session bus owned by the invoking OS user. It accepts an explicit local Unix address in `DBUS_SESSION_BUS_ADDRESS`, then uses the bus socket in an owner-private `XDG_RUNTIME_DIR` when no address is supplied. With neither configured it checks `/run/user/<uid>/bus`. The linked Go client pins the same-user service owner and requires an encrypted session for secret transfer. Lookups use opaque account and slot IDs, and new item labels identify those IDs. Each stored record binds authentication to the configured mail endpoints. A missing bus, inactive provider, missing default collection, locked collection, denied access and missing slot have distinct diagnostics. Batch use cannot open an unlock prompt. After a connection failure, a read and the part of a change before its slot lock are retried once on a new connection; a change is never repeated after its slot lock, and a change that may have written reports that it must be checked before another write. Run the optional integration fixture with `MAILCLI_TEST_SECRET_SERVICE=1 bash scripts/tests/run-linux-platform-tests.sh`, using GNOME Keyring, D-Bus and gdbus as test dependencies.
The Linux file vault keeps age-encrypted records in the user-private data root. Interactive unlock reads a passphrase on a protected terminal. A service can receive a distinct X25519 identity through a dedicated inherited descriptor or a named supervisor credential under `CREDENTIALS_DIRECTORY`. The configured public recipient binds that identity to the expected key. Keep the identity or passphrase separately from ciphertext and from backups of the mail data. Recovery without the unlock material requires entering the account credential again or authorizing the provider again. The vault implementation is linked into the binary.

### Linux installation and updates

The Linux package names are `mailcli_VERSION_linux_amd64.tar.gz` for x86-64 and `mailcli_VERSION_linux_arm64.tar.gz` for AArch64. Install the archive for your CPU when a signed release provides it. The native binary includes its own SQLite and FTS5, and runs as an unprivileged user with the system CA bundle, DNS, `/proc` and writable private local storage. Its normal runtime needs the executable. A desktop keyring, editor or service manager participates only when you choose a workflow that uses one.

The [Linux quick install](../README.md#install-for-linux) fetches the installer from GitHub over HTTPS. The installer uses `curl` and OpenSSL 3. It resolves the latest tag, verifies its signed manifest with the pinned Ed25519 key and picks the archive for the running CPU. Before it runs or places the binary, it checks the native ELF header and the reported version. This needs no source toolchain.

If the signed manifest lists no archive for the running CPU, and only then, the installer builds from source:

1. Before cloning, it checks for `git`, `bash`, `go`, `file` and a working native C compiler with cgo.
2. It clones exactly the release tag `v<version>` into a private work directory over GitHub HTTPS. A missing tag stops the installation; it never falls back to `main`.
3. It verifies that the checkout's `HEAD` is the tag's commit and builds with the pinned Go toolchain and the SQLite FTS5 probe.
4. It prints the installed source commit separately from the release tag.

The pinned Ed25519 key authenticates only the release manifest, not the separately fetched GitHub checkout or its build output. A failed download, manifest, signature, candidate validation or advertised archive checksum stops the installation at once and never starts the source build.

Put installer options after `--latest`, inside the closing quote of the quick-install command:

- `--binary-only` accepts only the signed archive. If the manifest lists none for the running CPU, the installer fails with `verification_failed` (exit 1) before any source preflight or clone.
- `--no-skill` installs the binary without the agent skill. `scripts/build/install-local.sh` accepts it too.

On an interactive terminal, the installer shows the same animated step progress and `NO_COLOR` behavior as `mailcli update`. With redirected stdout, with `TERM=dumb` or where `sleep` supports only whole seconds, it prints plain step lines.

Install `curl` before using the quick-install command. The verifier checks for OpenSSL 3 before it reads the signed manifest. Package extraction uses `tar`, `gzip` and `sha256sum`; the source route also uses `sha256sum` for the scoped skill receipt. Run the installer as the user who will use MailCLI.

On Ubuntu 24.04 and Alpine 3.24, the verifier can offer a system package command when the configured repositories supply OpenSSL 3. It displays the command and requires an explicit Yes on a terminal with both input and output attached. Only the displayed package command uses `sudo`. Ubuntu requires a compatible candidate in the existing APT index. If that index lacks a candidate, ask an administrator to run `apt-get update` and rerun the installer. Without a verified package mapping or interactive approval, install OpenSSL 3 manually or use the workstation verification route below. The installer reports source-build tools for manual installation. Applying updates through `mailcli update` uses built-in signature verification.

Check for your archive on [GitHub Releases](https://github.com/Christopher-Schulze/MailCLI/releases/latest). A native source build is available independently of published assets. On Linux amd64 or arm64 with the pinned Go toolchain and a C compiler, run `bash scripts/build/build.sh`. The build requires native cgo, compiles SQLite FTS5 and exercises it before publishing the executable. Run `scripts/build/install-local.sh` to build and install the binary and the Linux skill locally. A signed distribution build also uses the pinned Zig producer.
The product build checks the linked Linux SQLite FTS5 runtime before publishing the executable. Build the supported Linux product on a matching native host, or use the pinned release build for cross-compilation. A plain Go compile remains available for internal no-cgo checks. On Linux, `scripts/build/install-local.sh [--no-skill] [BINARY_DESTINATION]` accepts a custom binary path. Alternatively, `--prefix /absolute/user/path` selects that prefix's `bin/mailcli`.

Download the matching archive, `SHA256SUMS` and `SHA256SUMS.sig` from the same tagged GitHub release. On Linux with OpenSSL 3, run the verification and installation command from an independently trusted MailCLI checkout. Set `downloads` to the download directory and `archive` to the exact filename for the target CPU.

```sh
sh scripts/release/verify-install-linux.sh "$downloads" "$archive"
```

For machine-readable output, pass `--json` to either `sh scripts/release/verify-install-linux.sh --latest --json` or the offline command `sh scripts/release/verify-install-linux.sh --json "$downloads" "$archive"`. Machine mode emits one JSON object on stdout with `schema_version: 1`, `command: "install"`, boolean `ok`, `data` (carrying established fields among `arch`, `route`, `release_version`, `version`, `source_commit`, `binary_path`, `skill_path`, `skill_status`, and `install_status`, omitting unestablished values), and `error` (`null` on success, or `{code, message}` on failure). Exit codes in machine mode are `0` on success, `1` for `verification_failed` or `install_failed`, `2` for `invalid_arguments`, and `4` for `needs_dependencies`. Any other operating failure answers `operation_failed` with its nonzero status and the interrupted step. `INT`, `TERM` and `HUP` answer `operation_canceled` with status `130`, `143` or `129`. Every exit path emits exactly one object. `--prefix`, `MAILCLI_BINARY_DESTINATION` and `MAILCLI_SKILL_DESTINATION` must be absolute paths. A relative one is rejected as `invalid_arguments` before any network access. `--help` prints usage text and exits `0`. Machine mode never prompts. A dependency failure adds the string array `data.missing_tools` and, when available, the argument array `data.suggested_command`. The suggested command is informational.

The verifier authenticates the manifest with the pinned Ed25519 public key and checks the archive and candidate executable before running its installer. The defaults are `~/.local/bin/mailcli` and `~/.agents/skills/mailcli`. Use `--prefix /absolute/user/path` for a different binary prefix and `MAILCLI_SKILL_DESTINATION` for a different private skill path. Pass `--no-skill` to the verifier or current package's `sh install.sh` to opt out. The verifier adapts these choices to the supported options of verified older packages.

Running the installer again over a complete installation (a receipt for that binary path, no pending skill update, and an executable byte-identical to the package's) changes nothing, prints `MailCLI <version> is already installed at <path>; run mailcli update to update it` and exits `0`; JSON mode answers `ok: true` with `data.install_status: "already_installed"` and the installed `version` and `binary_path`. A recognized installation of different bytes is left in place and the run fails (`install_failed`, exit `1`) with `MailCLI <version> is installed at <path>; run mailcli update to replace it`. A binary-only installation fails the same way when the run would also install the skill and names `--skill-only`. An occupied destination without such a receipt keeps the occupied-destination message. After the program and its skill were deleted, the next run discards the receipt and the owner claim they left and installs normally, also at another prefix; accounts, mail and drafts stay. If only the program or only its skill was deleted, the run fails and names what to delete first; with `--no-skill`, a missing skill is no error. An open skill update and every other installation stay untouched. `sh install.sh --prefix` without a value prints the usage line and exits `2`. Use the verified package's `sh install.sh --skill-only` to add the skill without replacing the binary. Supply the same prefix and skill destination that the installation selected. An occupied or unsafe skill path is preserved. Choose a different private destination for a fresh installation or use `--no-skill`. An installation with the skill records its planned objects in the skill's owner claim before publishing them. If the installer was stopped hard between publication steps, the next run that installs the skill at the same path removes the skill, the binary and the working folders that the claim proves, then installs normally. An object it did not publish stops the run untouched. An empty claim without that record is removed when no receipt manages the skill path. A hard stop before the claim exists, right after the final receipt, or during a `--no-skill` run can leave hidden working folders that no later run removes: `.mailcli-install.*` beside the binary, `.mailcli-skill.*` beside the skill and `.mailcli-skill-receipt.*` in `~/.local/state/mailcli`. After a hard stop of a run with the skill, first run the installer again with the skill at the same path. The folders block nothing, except after a hard stop once the binary or the final receipt was published: until you delete all of them, the installer can refuse to run again or to install anew after a deletion, and an update to a newer release can fail with `the existing Linux binary is not an owned executable regular file`. A hard stop of a `--no-skill` run between the binary and its receipt also leaves the binary without a receipt, which a new installer run reports as an occupied destination. Delete the folders only while no installer is running. Agents that discover skills in `~/.agents/skills` can load the default path in a fresh session. Configure other agents to read the installed skill location.

On a target without OpenSSL 3, verify on a trusted workstation with the previously trusted `cmd/mailcli-release-sign verify` tool or equivalent Ed25519 verifier. Check the exact archive SHA-256 against the authenticated manifest on that workstation. Transfer the verified archive and compare its SHA-256 on the target before extracting into a private directory and running `sh install.sh`. For binary-only use you can transfer just the verified `bin/mailcli` and check that file's SHA-256 against the verified source file before making it executable. The offline installer runs on POSIX sh and the standard BusyBox applets. Run `~/.local/bin/mailcli version --json` directly when that directory is absent from `PATH`. The Darwin HTTPS bootstrap follows the macOS procedure in [Installer](#installer).

`mailcli update --check --json` reads release metadata and checks for the matching Linux asset. `mailcli update` verifies the signed checksum manifest, exact native archive and staged executable before activating it on the same filesystem as the installed binary. Additional safe manifest names for the same version are allowed. The binary remains either the previous installation or the complete candidate through atomic activation. If persistence or verification fails, the installer attempts an atomic rollback. A hard interruption can leave a private `.mailcli-update-*` directory beside the executable with `previous` holding the original binary.

The Linux installer records the skill path and digest or the explicit opt-out in private state scoped to the installed binary path. `mailcli update` refreshes an unchanged managed skill and reports `skill_status` in JSON. It preserves edited and independently installed skills and respects binary-only installations. After an interrupted activation, the next update uses the selected installation's recorded binary and skill fingerprints to settle the pair under the installation lock. Keep the diagnostic paths if local changes prevent automatic settlement. Mail, drafts and credentials stay in their XDG data locations.

`doctor --json` reports the SQLite version and source ID and runs an in-memory FTS5 insert and query even on a fresh installation. [Release steps](#release-steps) describes how the Linux archives are built and signed. See [Linux backup and recovery](#linux-backup-and-recovery) for data retention and [Uninstall](#uninstall) to remove MailCLI.

### Linux account setup

Gmail and iCloud need an app-specific password, not your normal one. Gmail can use [OAuth](#linux-oauth-authorization) instead.
Run `mailcli accounts setup` from a terminal for first setup. MailCLI checks built-in presets, IMAP and submission SRV records and the domain's HTTPS autoconfiguration. It shows the host, port, login, TLS and authentication mode before asking you to confirm the candidate. Manual setup accepts custom values and either protocol may be omitted. Port 143 for IMAP and port 587 for SMTP default to STARTTLS. Port 993 for IMAP and port 465 for SMTP default to implicit TLS. You can choose either verified TLS mode explicitly. Server certificates must match the configured host and the Linux host's CA trust. IMAP and SMTP passwords are provisioned separately unless you opt to share them.

IMAP credentials are sent over verified TLS. A UTF-8 IMAP username or password requires the server to advertise `AUTH=PLAIN`.
MailCLI speaks IMAP4rev1: when the greeting carries no capabilities it sends one `CAPABILITY` before any credential, and a server that advertises `IMAP4rev2` without `IMAP4rev1` (before or after authentication) fails with the terminal `imap_protocol_unsupported` before any mailbox command; MailCLI never sends `ENABLE IMAP4rev2`, so servers that advertise both keep rev1 responses. MailCLI negotiates mailbox capabilities using the authenticated session's capabilities.

An unresolved domain can be queried through Thunderbird's ISPDB. Confirm the terminal prompt to send the email domain and, if needed, a domain derived from its MX record to `autoconfig.thunderbird.net`. Pressing Enter at the displayed yes-default prompt confirms the query. A decline or closed terminal does not send it. The lookup sends no full address, username or credential. MX only supplies a lookup hint. Review the candidate before using it to authenticate. For Google and Microsoft endpoints that accept only OAuth, the candidate names the provider and the protocols it covers (`both`, or `imap` or `smtp` when the provider offers OAuth for one protocol only). Accepting it continues in the same invocation with the `accounts authorize` flow for that provider, address and protocol set, and the new profile keeps exactly the hosts, ports and TLS modes of the confirmed candidate. That flow needs a supported registration, and `--credential-store`, `--vault-*` and `--unlock-fd` apply to it. Provider password descriptors, `--previous-unlock-fd`, `--rekey-vault` and `--recover-vault` are rejected there.

To preview settings without authentication or profile changes, run `mailcli accounts setup --discover me@example.com --json`. Add `--provider-lookup thunderbird` to permit the optional third-party lookup. The `provider_discovery` result reports the candidate, source and authentication mode, or the `unknown_provider` state. An OAuth candidate adds `oauth_provider` and `oauth_protocol`, and its `next` is the complete `accounts.authorize` command with `--provider`, `--address` and `--protocol` for the user to run. Review the returned endpoints before copying them into the explicit setup document.

For scripted setup, `accounts setup --input FILE --json` reads one nonsecret JSON document. Use `--input -` for JSON on stdin. The document contains `schema_version: 1`, `primary_sender`, and an `imap` or `smtp` object with `host` and optional `port`, `tls_mode` and `username`. Optional `display_name`, `sender_aliases`, `shared_credential` and `mailbox_policy` control local profile metadata. The embedded schema describes the full input. Pass the password through `--credential-fd` or pass separate passwords through `--imap-credential-fd` and `--smtp-credential-fd`, using distinct inherited private descriptors. Each descriptor contains one password with an optional final line ending. The service vault's `--unlock-fd` carries only its private age identity. Alternatively configure a named supervisor credential with `--vault-credential` and set `--vault-recipient` to the corresponding public recipient. JSON invocations do not ask for terminal input.

MailCLI accepts an inherited readable private regular file, a dedicated read end of a pipe, or a private anonymous regular file sealed against writes and size changes. Pass descriptor numbers of at least 3. Inputs are bounded to 4096 bytes including line endings. MailCLI validates the inherited inputs before opening account or mail resources and uses close-on-exec duplicates for the invocation.

`--credential-store auto` chooses an available desktop Secret Service at first setup. If Secret Service is absent, a human terminal setup offers the encrypted vault and defaults to No. An affirmative answer continues with the local vault passphrase prompt. A new or changed vault passphrase needs at least 12 characters; an existing vault still unlocks with its current passphrase. JSON and headless setup return `vault_selection_required` before asking for credentials or saving an account. Use `--credential-store vault` to select the vault explicitly, or `--credential-store secret-service` to require the desktop store. The saved backend governs later invocations. `accounts list --json` opens no connection or credential. It returns the profile revision, enabled state, sender ambiguity and each protocol's readiness. A protocol's `observed_at` records its own latest check when available. Older records may carry only the aggregate timestamp.

The account catalog holds at most 128 profiles, and disabled profiles count toward that limit because `accounts remove` disables a profile without deleting it. A new profile through `accounts setup`, `accounts authorize --address` or `send setup` on a full catalog fails with `account_limit_reached` (exit 1, terminal, `next.do: "ask_user"`) before discovery, OAuth, network probes or credential writes; the message names the limit and the number of disabled profiles. Reconfigure a disabled profile instead. Publication checks the limit again, so a concurrent setup that fills the last slot returns the same code.

Reconfigure through `accounts setup --account REF --expected-revision REV`. An input document describes the full desired endpoint set. Without an input document, setup uses the saved endpoints. Editing metadata keeps each unchanged endpoint's credential and readiness. A protocol descriptor supplies a replacement password for that protocol, and a shared descriptor replaces both configured passwords together. An endpoint change for an OAuth leg requires an explicit replacement password. SMTP setup authenticates over verified TLS and closes the session without submitting a message.

Use `accounts setup --account REF --expected-revision REV --smtp-only` to configure or replace an SMTP password. With `--input`, supply `schema_version`, the saved `primary_sender` and the `smtp` object. Without input, reuse the saved SMTP endpoint. Use `--smtp-credential-fd` for a script. Use `--remove-smtp` to remove the SMTP endpoint and retire its credential from an account with IMAP. Both operations keep the existing backend and IMAP configuration. To disable an account that only has SMTP, use `accounts remove`.

Explicit backend selection migrates the saved credentials after verification. `--rekey-vault` tests access to the old vault before it asks for the new unlock. Supply `--previous-unlock-fd` when the previous service identity comes from a descriptor. This operation preserves the credential values and per-protocol observations. If the old unlock is unavailable, explicitly select `--recover-vault` and supply fresh passwords for every selected endpoint. An OAuth account can instead use `accounts authorize --recover-vault` to authenticate all its configured protocols. The old encrypted credentials remain listed for retirement if they cannot be opened.

Before an account change writes new credential slots, it records them in a private receipt under the state directory (`account-setup/`), held by the running process until the profile commits or the slots are deleted again. If the process dies in between, the next setup, authorization or SMTP setup for that account first deletes the recorded slots that the current profile does not reference, keeping any slot whose revision changed since. A receipt for another credential backend or vault identity stays until a change with that backend runs. Changes of one account to the same backend run one at a time and reuse one receipt name and one owner lock file; a change that waits longer than 30 seconds for another one fails with `account_configuration_failed`. A committed change is reported as successful even if its receipt could not be removed; the next change removes it. A damaged receipt fails with `account_configuration_failed` and names the file to inspect and remove.

New interactive vaults use one passphrase-protected age identity per account. Normal unlock derives the passphrase key once and uses the unlocked X25519 identity for credential slots. A passphrase change atomically replaces the identity envelope and keeps the credential files, slot revisions and account revision. Existing directly passphrase-encrypted slots remain readable. Run `accounts setup --account REF --expected-revision REV --rekey-vault` to migrate them. MailCLI stages and verifies a new namespace, preserves the credential bindings and generations, and publishes the new vault at one account revision. An interrupted migration before that publication leaves the previous vault in use.

Keep the entire private `credentials` directory when backing up an identity vault. Its identity envelope and encrypted credential slots belong together. MailCLI clears the owned terminal input and plaintext codec buffers. The age library uses temporary passphrase strings and private key objects in process memory.

Use `mailcli vault unlock --account REF` to unlock an interactive identity vault for the current Linux login. The command reads the passphrase from the protected terminal and caches the identity for 15 minutes by default. Set `--ttl` to a positive duration in whole seconds. Later commands in the same private session can use the cache with `--json`. `vault lock --account REF` drops the session's cached identity. A passphrase change invalidates access through the previous envelope generation.

For a process that needs to outlive the login, explicitly run `vault unlock --account REF --scope user` and set `MAILCLI_VAULT_SCOPE=user` for that process. Other processes running as that UID can opt into the same cached identity until it expires or you run `vault lock --account REF --scope user`. Linux hosts can prevent keyring access or attach a shared default session ring. The protected terminal prompt and supervised service vault remain available on those hosts. A command that already opened the vault retains its in-process authority until its operation ends. [Linux kernel key retention service](https://docs.kernel.org/security/keys/core.html)

Run `vault generate-service-key --output FILE --json` to create a service identity in a new owner-private file. Use the reported public recipient with `accounts setup --vault-mode service --vault-recipient RECIPIENT`. Deliver the private identity through the supervisor or a dedicated `--unlock-fd`. The command emits only the public recipient and protected file path.

Password setup saves the profile before trying its first read-only preview of up to 20 inbox headers for a newly configured IMAP leg. `initial_sync:"previewed"` means the header observation committed, including a valid empty inbox. `initial_sync:"pending"` means `sync` can begin or continue the observation. First IMAP authorization also reports `pending` for an explicit subsequent sync. Setup reads header bytes only. A canceled preview preserves the configured profile.

`send setup --from ADDRESS --account REF --remove` remains available for existing callers. It forgets the SMTP credential and retains the configured SMTP endpoint. A shared slot is split to keep IMAP access valid. `accounts remove --account REF --confirm` disables online use and retires that profile's credentials. The profile identity, local data and draft/effect evidence stay available. `account_credential_retirement_pending` reports a committed profile revision with outstanding cleanup. Read `retirement_revisions` from `data.account_change` or `accounts list --json`. Run `accounts setup --account REF --expected-revision CURRENT --retire-credentials OLD_REV` with the old backend's unlock input if needed. This retries the selected cleanup without republishing the profile.

### Linux OAuth authorization

`mailcli accounts authorize --address EMAIL --provider google` starts Google authorization, and `--provider microsoft` starts Microsoft authorization. MailCLI infers the provider from common account domains and known configured TLS endpoints. Use `--account REF --expected-revision REV` for an existing profile. `--protocol imap`, `smtp`, or `both` chooses which legs to authenticate. Single-protocol authorization preserves the other leg's credential and observation. If the saved credential covered both legs, MailCLI stages a separately bound credential for the retained leg. The command evaluates IMAP and SMTP separately and publishes the account when a selected leg succeeds. Vault recovery requires all configured legs to succeed. An SMTP probe authenticates and quits without sending an email.

Google uses authorization code with PKCE S256 and a short-lived listener bound to `127.0.0.1` on Linux. Microsoft starts with device authorization by default. Where the tenant requires browser authorization, select `--flow loopback` and register `http://localhost/oauth/callback` for the public mobile and desktop application. MailCLI chooses an ephemeral port, binds only the Linux loopback and requests query-mode authorization with PKCE S256. On a desktop, MailCLI can open the printed URL with the available default browser. From an SSH shell, forward the printed loopback port with `ssh -L 127.0.0.1:PORT:127.0.0.1:PORT LINUX_HOST`, then open the printed URL in the local browser. `--callback-port PORT` lets you arrange the forward before starting. The callback and token exchange run on Linux. JSON mode requires `--show-challenge` to display short-lived instructions on stderr. The final JSON describes account readiness and omits the challenge and tokens. [Microsoft desktop redirect registration](https://learn.microsoft.com/en-us/entra/identity-platform/reply-url)

OAuth refresh grants use the selected Secret Service collection or encrypted vault. Linux serializes refresh for each credential and records the in-flight exchange before contacting the provider. A refresh ends in one of these ways:

- A proven pre-dispatch failure returns the same grant to ready and reports `oauth_refresh_unsent` after the journal update is durable. The same grant can be refreshed after connectivity returns.
- An uncertain outcome leaves the grant pending and reports `oauth_refresh_uncertain`: the request may have reached the provider, or the returned grant could not be committed. Read commands can simply be retried; for a mutation, inspect its effect first. The next attempt repeats the exchange with the saved refresh token, which Google and Microsoft keep valid after use.
- Only a definitive provider rejection (`invalid_grant`, denial or policy) marks the grant invalid and requires `accounts authorize` again.
- A successful provider response has a separate three-second budget to commit the returned grant even if the caller cancels.

The access token of a successful refresh is stored in the same credential item as its grant, with its expiry, its issued scopes and the profile revision. Later invocations verify the saved profile, credential generation, authority and mail scopes, then reuse the token without contacting the provider or writing the credential store. Reuse stops one minute before token expiry. Any refresh, `accounts authorize` (a new grant) and `accounts remove` replace or delete the stored token. When IMAP or SMTP rejects a reused token, MailCLI drops it, refreshes once and authenticates once more. A second rejection is reported without another attempt.

Renewal reuses a vault that the invocation already unlocked through `--unlock-fd`, the supervisor's credentials directory, the cached key or a typed passphrase. It never prompts and never reads a descriptor twice. Any other backend is opened non-interactively for the renewal. Access tokens never appear in output, logs, errors or the mirror. A MailCLI build that doesn't store access tokens rejects a record that holds one as invalid and then needs `accounts authorize`.

Local mail and drafts remain available during reauthorization. For online OAuth capabilities, the token service appears under `oauth-provider` with condition `if-oauth-online`. Generic password and app-password accounts continue to use `accounts setup`.

Provider availability depends on a registered public client and the provider's consent policy. Release archives contain no packaged registration. Place a mode-0600 `oauth-registrations.json` in the MailCLI configuration directory, normally `~/.config/mailcli` or `$XDG_CONFIG_HOME/mailcli`, with mode 0700. Set `schema_version` to `1` and supply `google.client_id`, `microsoft.client_id` or both. Use a Google Desktop app client ID or a Microsoft public application ID. The optional `microsoft.directory` accepts `common`, `consumers`, `organizations` or a tenant UUID. A configured provider entry takes precedence over its packaged ID. The file carries registration metadata only. It is read for authorization and later refreshes. Changing the effective client ID or tenant requires a fresh grant. For Microsoft refresh, valid client and tenant UUIDs that differ only in ASCII hex case identify the same registration. Refresh preserves the saved spelling, and the authority and tenant aliases must still match exactly. A missing or invalid registration reports `oauth_registration_unavailable` before any request to the provider. A custom Linux build can embed a packaged registration through the [public registration build settings](#release-steps).

Gmail IMAP and SMTP require the full mail scope and the associated Google verification for a public application. A deployment that accesses restricted data on or through a third-party server must also meet Google's security-assessment requirements. Microsoft uses delegated IMAP or SMTP submission scopes with offline access. Tenant policy may permit IMAP and block SMTP AUTH for the same profile. [Google mail OAuth](https://developers.google.com/workspace/gmail/imap/xoauth2-protocol) · [Google restricted-scope requirements](https://developers.google.com/identity/protocols/oauth2/production-readiness/restricted-scope-verification) · [Microsoft mail OAuth](https://learn.microsoft.com/en-us/exchange/client-developer/legacy-protocols/how-to-authenticate-an-imap-pop-smtp-application-by-using-oauth)

### Linux mail storage

The Linux store library keeps its authoritative database in `$XDG_DATA_HOME/mailcli/mirror/mail.sqlite3` and original RFC message bytes in `mirror/objects/ACCOUNT_ID/HASH_PREFIX/SHA256` under the same data root. It checks the linked SQLite core for the WAL-reset fix and FTS5. Native tests link the existing cgo SQLite driver with the `sqlite_fts5` build tag. The database requires a local filesystem with working SQLite locks and rejects recognized network filesystems. Files and directories use owner-only permissions.

The XDG data root's store identity and the database's reference epoch bind local mail references to an installation. A message has one membership per account, mailbox, UIDVALIDITY and UID. Accounts have separate object namespaces. Identical bytes within an account can share a verified source file while retaining separate memberships. The store commits the size and SHA-256 reference only after syncing the source and its directory entries. Inventory checkpoints, source availability, parse state and index generation describe independent progress.

Source publication accepts at most 1 GiB streamed and can apply an account byte ceiling. At the ceiling, a new membership can reference an existing verified original within the same account. If the account has an object of the declared size, MailCLI hashes the incoming stream and checks the matching original before attaching it. This adds no original bytes and uses no staging file. A source with no same-size candidate is deferred without fetching its body. Each sync retries up to 64 deferred sources per mailbox in (declared size, UID) rotation: the pass resumes after the position the previous pass reached, wraps to the start once and stops there, and the position survives restarts, caller timeouts and cancellations until the mailbox's UIDVALIDITY changes. It moves only past sources that were stored or deferred again; a source that failed with another error is retried first. A deferred source whose size and UID stay unchanged is therefore retried within ceil((candidates ahead + candidates inserted before it + 1) / 64) syncs; a changed declared size counts as a new insertion, so a continuously growing queue has no fixed bound. The disk reserve still applies to synchronization. New object publication uses a no-replace rename or, where that operation is unavailable, the first link to a synced unnamed inode. Filesystems must support one of these no-clobber operations. A source over the interactive 64 MiB read limit stays available in the durable store. An interrupted publication may leave temporary data or an unreferenced object in its private account directory. Preserve these objects when investigating an interrupted operation.

A copied or restored original with a different inode or file stamp is checked against its full stored SHA-256 and byte length before MailCLI returns a bounded prefix. Successful index updates and source audits can record the verified replacement stamp. If verification fails, the original remains unavailable to reads and indexing.

### Linux backup and recovery

Before taking a cold backup, stop each `sync --watch` process and its supervisor unit. Let other MailCLI writers finish, and keep them stopped until copying and verification complete. Copy the MailCLI config, data and state roots together to owner-private storage. Include `accounts.json`, `store-id`, the SQLite database and any matching SQLite sidecars, original message objects, encrypted vault, drafts and adopted attachments, send claims, receipts, spools, and mailbox effect records. Keep any existing `restore.pending` marker and account clearance records as part of that backup. Cache contents and process lock files are disposable. Back up original external attachment files separately when reviewed drafts still refer to them.

Use ordinary host backup tools with owner-private permissions and checksums. Check the source and copy while writers are still stopped. For an independently verifiable copy, run `(cd BACKUP_ROOT && find config data state -type f -exec sha256sum '{}' +) > BACKUP_ROOT.sha256` on the snapshot and later run `(cd BACKUP_ROOT && sha256sum --check ../BACKUP_ROOT.sha256)` on the same layout. Include the SQLite sidecars from the same copy. An individual live database file omits both the matching WAL state and external source and draft files. Keep the original backup intact through recovery.

The Linux credential backend protects account credentials only: the age vault under `$XDG_DATA_HOME/mailcli/credentials` encrypts configured credentials, and Secret Service delegates credential storage to the desktop keyring. Mail data and operational artifacts remain readable plaintext on disk under the authoritative XDG roots (`$XDG_CONFIG_HOME/mailcli`, `$XDG_DATA_HOME/mailcli`, `$XDG_STATE_HOME/mailcli` and `$XDG_CACHE_HOME/mailcli`, defaulting to `~/.config/mailcli`, `~/.local/share/mailcli`, `~/.local/state/mailcli` and `~/.cache/mailcli`) and any custom paths chosen for interactive use or service deployments. That includes configuration (`accounts.json`), the SQLite database (`mirror/mail.sqlite3`) with its derived FTS5 index and WAL/SHM sidecars, original messages (`mirror/objects`), drafts, managed/adopted and external attachments, accepted-message recovery spools, temporary files in `TMPDIR` or `/tmp` (including unlinked FETCH spools `mailcli-fetch-*`, outbound MIME spools `mailcli-message-*` outside `drafts send`, and interactive draft editor directories), received exports and backup destinations.

For encryption at rest on Linux, LUKS covers the block volume on which those paths reside, and fscrypt is an option for encrypting selected directories on a compatible filesystem. Encrypting only a home or data volume can still leave separate unencrypted filesystems unprotected, such as `/tmp`, swap, custom service directories, external attachment paths, export targets or external backup media; place temporary files on encrypted storage or RAM-backed `tmpfs` (with encrypted swap if enabled) and verify the underlying storage for every relocated path. Volume and directory encryption protect data at rest while storage is locked; on a running host with the volume or directory unlocked, authorized processes running as that OS user (or privileged host processes) can read files normally within their `0700`/`0600` permissions. Copying readable files from an encrypted volume or unlocked directory to another disk, archive or remote host does not protect the copy, so encrypt the backup archive or destination independently. [Linux kernel fscrypt documentation](https://www.kernel.org/doc/html/latest/filesystems/fscrypt.html)

Store the age vault passphrase or private service identity separately from the copied data. Secret Service items can be restored through the desktop keyring's own protected backup, or provisioned again with `accounts setup` or `accounts authorize`. Restored OAuth grants may require fresh consent.

Restore into fresh owned XDG roots with unattended synchronization stopped and network disabled for inspection. If the cold copy contains a prior `restore.pending`, first preserve it under a separate unused name. Run `mailcli restore begin --data-root PATH --expected-store-id STORE_ID --confirm --json` with the configured MailCLI data directory and the store ID verified against the backup. The command verifies that root and publishes the new marker atomically. Repeating it for the same active marker returns the same epoch. Keep that marker with the restored roots.

Verify the snapshot checksums, private ownership, `mailcli doctor --json`, local mailbox coverage, raw source hashes, draft revisions and recorded effect IDs. `mailcli sync --index-only --rebuild-index --json` rebuilds the derived index from verified originals without contacting providers. Original messages can be inspected using fresh refs from offline listings. Pre-restore message refs and cursors require a fresh listing. Local mail and drafts remain inspectable without recovering access to the credential backend.

After checking a selected historical account and allowing its network access, run `mailcli accounts setup --account REF --resume-restored --confirm --json`. For a service vault, supply its supervised identity or add `--unlock-fd FD`. If necessary, first provision replacement credentials with `accounts setup` or `accounts authorize`. Resume authenticates each configured protocol and clears only the selected account. Accounts created in the active recovery epoch can operate after ordinary setup. Other historical profiles remain quarantined. Keep the marker and account clearance files when moving or backing up the recovered installation.

Recovered drafts stay available for inspection. An old unsent revision may have been delivered after the backup was taken. `mailcli drafts reconcile REF --observe-only --json` can show a retained terminal receipt locally or verify the exact Sent copy for a retained claim after account clearance. This operation preserves the claim, draft and spool, so a confirmed copy reports `reconciled:false` with `sent_copy_observed:true`; `next` then asks the user before `drafts reconcile --ref REF --json` finalizes the claim and draft as sent without resubmitting SMTP or appending to Sent. That finalization verifies the exact Sent copy again and writes the receipt in the active recovery epoch; without that proof the draft keeps `restore_quarantine` and no file changes. A send result that is already recorded as sent while its claim and draft are retained gets the same `next`. When no match is provable, the outcome stays uncertain and recovery keeps `--observe-only`. Compose and review a new draft for an intended new submission. Historical unresolved mailbox operations fence their affected source membership. `drafts prune` in a restored store selects stale unclaimed drafts and expired receipts of the current epoch. Historical documents and unscoped artifacts remain preserved.

To remove MailCLI from Linux, see [Uninstall](#uninstall).

### Linux synchronization

Run `mailcli sync --account REF --json` to advance the selected account. Omit `--account` to synchronize enabled IMAP accounts; JSON mode synchronizes up to three accounts at once and human mode one at a time, and the report keeps the catalog order. The profile's `mailbox_policy.include` and `exclude` accept exact server names or decoded paths. The default selects all selectable mailboxes, with the inbox first and Sent next. Each invocation bounds its inventory and raw-source work and retains separate checkpoints for new UIDs and historical mail. An interrupted invocation can be resumed by running the same command; a caller cancellation reports `operation_canceled` and an elapsed deadline `operation_timeout`, both keeping committed progress. `--max-seconds N` (1 to 600) starts further bounded rounds for an account while its inventory, source or index work is pending, each round made progress and the budget is not spent; a started round always finishes within its own bound. The report's `complete` is true only when every selected account and mailbox ended without a gap. An incomplete result that another run can advance sets `next.do` to `retry` with the same account and budget; a gap that needs disk space, a server change or the user keeps the coverage check. For a headless service vault, use the configured supervisor credential or pass `--unlock-fd FD` with one explicit `--account`.

Synchronization authenticates over TLS, selects mailboxes with IMAP EXAMINE, and requests headers and original message bytes with BODY.PEEK.

Original bytes are fetched in verified chunks no larger than 8 MiB. Up to 32 consecutive originals share one UID FETCH when they fit 8 MiB together and stay within the disk reserve and the account's source budget. A batch also stays within 16 MiB when each of its originals is counted at the largest size of the batch plus one byte. Each object is synced, their directories once, and one transaction attaches the batch. An interrupted batch therefore leaves either none or all of its originals attached, and the next sync repeats it without duplicates.

The size a server advertises only plans the fetch; an original is stored with the bytes the server delivers. Every request asks for a bounded cut of bytes, and these answers decide how it continues:

- An answer shorter than the cut ends the message.
- An empty or `NIL` first answer of an original that advertises bytes stores nothing. The original is recorded as unavailable, and the next sync fetches it again.
- An original that fills its cut in a batch is fetched again in chunks in the same sync, until a chunk is shorter than requested, empty or `NIL`.
- An empty or `NIL` chunk ends the original only when `UID SEARCH` still finds its UID after a `NOOP`, because a server answers an expunged message the same way. Otherwise the original is recorded as unavailable and nothing is stored.

An original that advertises more than 1 GiB is recorded as `oversize` without a download. One that delivers more than 1 GiB also ends as `oversize`. The free-space reserve and the account's source budget apply to the delivered bytes and defer an original that crosses them. An original over the budget is still attached when an identical stored original exists. If it already advertises more than the remaining budget, it is downloaded for that comparison only when a stored original has the advertised size.

A complete catalog can retire a missing mailbox from active coverage. A partial catalog leaves earlier mailbox evidence in place. Negotiated CONDSTORE and QRESYNC reduce repeated inventory work when the last complete identity is still qualified. With a server that advertises ESEARCH, one `UID SEARCH RETURN (COUNT)` locates each inventory UID bound instead of a binary search of single-message FETCH commands. If the server rejects that form, MailCLI uses the binary search for the rest of the session.

When a complete delta is unavailable, synchronization verifies existing UIDs, flags and deletions in bounded windows. It reuses a selected mailbox for up to two windows and carries the observed sequence boundary into the next adjacent window. It fetches headers for new UIDs, unfinished initial history and a verification window where a local header is missing. Historical verification resumes from its own saved cursor and captures the starting modification sequence when the server supplies one. The completed sweep retains that sequence so a later delta can still pick up changes made between windows. With baseline IMAP, each window describes its own observation and recurring sync picks up changes made after that window.

`sync --check --require-complete` compares account, mailbox, UIDVALIDITY, counts and a bounded set of UIDs, using zero raw body reads. It closes the SQLite read snapshot before fetching server UIDs and verifies the local revision before publishing the comparison. Compare `counts_match` and per-mailbox `identity_matches` independently. An incomplete check with `--require-complete` returns exit 3 with its comparison evidence.

One invocation compares at most 64 windows of 256 UIDs (16,384 UIDs) per mailbox, newest first. Every selected mailbox row reports two bounds:

- `linux.compared_upper_uid` is UIDNEXT - 1 of the first call.
- `linux.compared_through_uid` is the lowest confirmed UID. The UIDs from there through `compared_upper_uid` were confirmed identical. 0 means none was.

A comparison is complete only at `compared_through_uid` 1. A mailbox empty on both sides compares completely with that value; at UIDNEXT 1 its `compared_upper_uid` is 0, an empty interval. Two cases report `compared_through_uid` 0: a mailbox that changes before the final confirmation at the base, and a `server_only` mailbox (gap `local_inventory_empty`), where nothing local was compared.

A row stopped only by the window limit fails with `uid_comparison_incomplete` and carries `linux.resume_cursor`. `next` then names `sync --check --mailbox MAILBOX_REF --cursor RESUME_CURSOR --json`. `--mailbox` takes a mailbox ref, role or exact path like `messages new`. A role or path needs `--account` when several accounts are enabled, and a mailbox ref must agree with `--account`. `--mailbox` requires `--check`, and `--cursor` requires `--mailbox`.

A continuation compares exactly the UIDs below the cursor's position, still checks the total counts and keeps the first call's upper bound. Mail that arrives above that bound needs a new check without `--cursor`. The cursor is a fixed 70-byte value bound to its version, the account, mailbox, UIDVALIDITY and the account and mailbox check revision. A cursor that no longer matches fails with a plain `invalid_argument` without `data.sync_check`; restart the check without `--cursor`. An undecodable cursor or one for another account fails before any IMAP command. One for another local mailbox identity fails before that mailbox's STATUS. Inaccessible, unresolved, count-mismatched or changed mailboxes and an incomplete catalog never carry a cursor; a new check succeeds once the cause is resolved.

`messages new --account REF` compares the newest 100 server headers with local membership and returns server references for the missing UIDs in that window.

The Linux sync report exposes inventory completion, raw-source states and indexed counts separately. It tracks local missing, inaccessible and corrupt objects when checked, and reports the bounded number of source objects inspected during the invocation. A disk-space reserve defaults to 256 MiB and can be set through `mailbox_policy.free_space_reserve_bytes`. The optional `maximum_stored_bytes` account budget counts unique retained bytes. A source that exceeds the current budget is deferred before reading its body. The same pass can still fetch eligible smaller messages. Later passes give deferred sources a bounded retry budget.

A refresh can reclaim verified raw content after all its memberships are confirmed absent in their current listed mailbox generations. Collection preserves historical and active memberships, unresolved effects, sources referenced by retained effects or drafts, attachment digests and unverified objects. An interrupted collection can reconcile the physical absence and account byte count on the next refresh. Draft dependencies are read completely in keyset pages of 512 drafts. When retained drafts cannot be read (`draft_store_unreadable`) or the draft directory changes during the read (`draft_dependencies_incomplete`), the refresh keeps every candidate, still succeeds, and reports `collection: {"state": "deferred", "reason": ...}` on that account; human output adds one `source collection deferred: REASON` line.

### Linux foreground synchronization and diagnostics

Run `mailcli sync --watch --account REF --json` to keep one account synchronized in the foreground. Omit `--account` to watch the enabled IMAP accounts present at startup. Restart the process to include new profiles. The watcher learns changes to existing profiles while running. `--imap-connections` accepts 1 through 8 and defaults to 2 pooled sessions per account in an invocation. A watcher advances up to two accounts concurrently and holds one cross-process watch lock per account. A one-shot sync can advance an account between watch passes. `--watch` is incompatible with `--check` and `--index-only`.

Watch uses IMAP IDLE on a selected, successfully observed mailbox. It prefers INBOX when included by the account policy. Pending inventory, source or index work gets another bounded pass while checkpoints advance. A received mailbox-change notification schedules a new inventory even if closing IDLE fails. When IDLE ends early without a notification, the wait changes to polling (`idle_ended`). A quiet IDLE period whose connection died ends without a failure or backoff; the session is discarded and the next inventory reconnects. When IDLE is unavailable, drops without a notification or sees no hint, normal inventory resumes at the five-minute fallback plus the time spent in the scheduled work queue. Transient failures back off from one second up to five minutes, subject to a longer valid provider retry delay. Definitive authentication failures pause that account until its profile is updated. SIGINT and SIGTERM stop the foreground process. Progress and retry classes stream to stderr. In JSON mode stdout contains a single final report with per-account status and completed pass counts. Once a wait has been established, `wait_mode` records the most recent `idle` or `poll` wait, `wait_reason` identifies its cause, and `fallback_seconds` gives the periodic inventory interval. With more than two accounts selected at startup, all accounts poll. Selecting an individual IDLE-capable account allows prompt notifications for that account.

Watch retires obsolete IMAP sessions after a profile or credential change. A rejected credential (`imap_auth_failed`) or an OAuth reauthorization, uncertainty or denial blocks the account until its profile revision changes; a temporary `imap_auth_unavailable` reports `backoff` and retries. A recoverable account failure leaves other accounts running. A fatal native-store failure returns a nonzero result. Shutdown closes authenticated sessions within one two-second cleanup budget after their work stops.

Headless watch can use a service vault and a dedicated inherited `--unlock-fd` with an explicit account. A supervisor can deliver the same kind of identity through the configured `--vault-credential` name. On a host that already runs a systemd user manager, the following optional unit assumes that the account uses a service vault configured with the credential name `mailcli-vault`:

```ini
[Unit]
Description=Watch the selected MailCLI account

[Service]
ExecStart=%h/.local/bin/mailcli sync --watch --account REF --json
LoadCredential=mailcli-vault:%h/.config/mailcli-service/identity
Restart=on-failure
TimeoutStopSec=5s

[Install]
WantedBy=default.target
```

Replace `REF` and the binary and identity paths with the current account and private files. Install the optional unit as `~/.config/systemd/user/mailcli-watch.service` and explicitly start it with `systemctl --user enable --now mailcli-watch.service`. Run setup and the service as the same OS user with the same absolute XDG roots. Keep the identity source owner-private and separate from the ciphertext and mail backup. For startup at boot without a desktop login, check that the user manager starts then, for example with `loginctl show-user USER -p Linger` on a host configured for lingering. A dedicated system unit can also use an existing unprivileged user and protected credential delivery. A service vault supports operation without a session keyring. [systemd credentials](https://systemd.io/CREDENTIALS/) · [User manager lifecycle](https://www.freedesktop.org/software/systemd/man/latest/loginctl.html)

Run `mailcli doctor --json` or add `--account REF` to inspect local setup, CA trust, SQLite integrity, coverage, capacity, configured credential availability and pending effects. This check needs no network and opens no credential values or message bodies. Check names use the same `acct_` refs as `accounts list`. Local Secret Service diagnostics inspect the socket metadata without connecting to D-Bus. Add `--live` to inspect the default keyring and authenticate the selected IMAP and SMTP endpoints separately. The collection diagnostic uses metadata and can report a locked or missing default independently of the per-protocol credential checks. The SMTP probe authenticates and closes without submitting mail. Each account's live probe has its own 30-second budget, so an unreachable server reports a timeout for its account only. JSON mode probes up to three accounts at once and human mode one at a time, because a credential store may prompt on the terminal. Results keep catalog order. Use `--unlock-fd` only with `--live` and one explicit service-vault account. `--diagnostics` includes phase timings. An invalid restore marker stops the live probe and reports `restore_quarantine`.

If a local vault, draft, signature or restore check reports `operation_canceled` or `operation_timeout`, rerun doctor to finish the inspection. Every check that an interruption leaves incomplete reports `fail`, so doctor never reports an unfinished inspection as healthy. Live IMAP probes report `imap_canceled` or `imap_timeout`. SMTP uses `smtp_timeout` for both a cancellation and a timeout. The check detail identifies which occurred.

### Linux offline reading

After setup or synchronization, `mailcli messages list --offline --json` reads the local inbox metadata. `--account REF` narrows the listing. `--mailbox` selects an exact mailbox ref, server path or configured role. `mailboxes list --offline` reports the remembered catalog and local membership counts, including hierarchy entries that cannot hold messages. Pass exact path segments to `mailboxes resolve --account REF --path PARENT --path CHILD`. Unscoped inbox listing includes enabled accounts. Explicitly selecting a disabled account can still read its retained mail.

Metadata listing opens no original RFC source or provider connection. Pages default to 20 rows and accept 1 through 200. Continuations descend by received time, mailbox identity and UID, with unknown dates last. An insertion ahead of an existing continuation appears after restarting from the first page. A changed mailbox generation invalidates its continuation. Optional excerpts and threading evidence report their own completeness.

Linux list pages include `local_coverage` even with `--fields`. The counts describe scoped, observed and complete local inventories. When observations exist, `oldest_observed_at` and `age_seconds` give the age of the oldest one. States are `unobserved`, `partial`, `stale` after 24 hours for complete recorded inventories, and `fresh` for younger complete recorded inventories. To compare local coverage with the server, use `sync --check`.

Use the `msg_` ref from a listing with `messages get`, `messages raw`, `messages state`, `messages thread` or the received attachment commands. Compatible commands accept `--offline` to suppress provider connections and credential access. `messages state --ref MESSAGE_REF --offline` reports cached flags and marks live server state `unverified`. Unavailable bytes report `offline_source_unavailable` with any available partial read evidence. `drafts open`, `drafts adopt`, reply and forward accept local references and the same offline flag. Draft adoption and derivation persist local drafts under `$XDG_DATA_HOME/mailcli/drafts`. `batch --offline --input FILE` supports `read` and `attachment_save`.

`messages raw --ref MESSAGE_REF --human` streams the verified original bytes from an opened file or provider source. Use `--export` with a new absolute path for a file and SHA-256 evidence. Exact non-UTF-8 raw bytes require streaming or export. Compatible live excerpts share a bounded IMAP FETCH in the same mailbox and UID generation. A COPY or MOVE mapping establishes the target membership. Reusing the source hash requires separate proof of content identity.

`attachments save --ref MESSAGE_REF --attachment ID --output PATH` publishes decoded attachment bytes to a new absolute path and reports their SHA-256. Listing and saving use the same MIME identity and decoding rules. Saving checks the selected part and its size before opening the exclusive destination, then decodes the selected part into it. A local message is read once: the parse that finds the selected part and proves it complete decodes it into a hidden temporary file in the output directory, which is published under the requested name with a hard link that never replaces an existing file; a missing, incomplete or oversized part removes the temporary file and leaves no output. A save killed before its cleanup can leave the hidden file; the next save or export into that directory removes it as described for content exports. MIME decoding can report partial content even when the complete original is retained. Offline thread membership follows explicit, unambiguous RFC ancestry within one account. Missing ancestors, ambiguous IDs and cycles cannot merge conversations.

Copies with identical complete headers and shared verified original hashes or IMAP EMAILIDs can join one logical thread. Each current mailbox membership keeps its own reference. The conversation ID is scoped to the store, restore epoch, account and complete root headers, so a confirmed folder move of the same root preserves it. Conflicting original hashes or unproven duplicate Message-IDs keep the affected ancestry ambiguous. New and migrated mirrors use indexed thread lookups. An older mirror can still list threads offline before its next writable open.

On Linux, `messages new` examines the mailbox read-only, reads the newest 100 server messages with their UID, flags and headers, and compares only their UIDs with the mirror membership, so `matched_by` is always `uid`. A mailbox the mirror does not hold yet counts every scanned message as new with `state:checked`; a different UIDVALIDITY reports `uidvalidity_changed` and also lists the scanned window as new. A mirror bound to another receiving identity is not compared: the mailbox reports `unresolved` with its reason, lists the scanned window as new and adds `account_binding_changed` under `failures`.
A `srv_` ref from `messages new` can fetch its exact server message before it appears in the mirror. The ref binds the installation, epoch, receiving endpoint, exact server mailbox, UIDVALIDITY and UID. Reply, forward and thread require a local `msg_` ref: a `srv_` ref fails with `invalid_reference`, so use the disclosed `local_ref` after synchronization. For mailbox mutations the mailbox and UIDVALIDITY must already match the current mirror, and the server must confirm the exact target. Once synchronized, the same ref can use the local bytes and disclose the corresponding `local_ref`. A service vault can use `--unlock-fd FD` for a single-reference online read. Mailbox and thread listing stay local. A mirror remains attached to its original receiving identity when its profile changes endpoints. Use a separate profile to synchronize a different provider or IMAP principal.

### Linux search

`mailcli messages search --query TEXT --json` and `mailcli messages filter --json` read only the Linux mirror, including optional excerpts and threading fields. The default scope includes every selected mailbox of enabled IMAP accounts. `--account` narrows the account, and `--mailbox` accepts a mailbox reference, exact path or role. Received timestamps, flags, names and addresses use the same filters as on macOS. Identical originals can share a derived document while physically distinct deliveries keep their own references.

Search applies NFC and simple Unicode lowercase to literal AND-substrings across the subject, sender, recipients, decoded body and attachment names. Complete local documents use the SQLite FTS5 trigram index for a bounded conjunction of folded terms of at least three code points, including non-ASCII letters and punctuation, and verify every term with the shared matcher. A term of one or two code points uses the vocabulary of the same index while it is rare enough; a more frequent one and incomplete index evidence keep the literal scan. Attachment-only queries can use a verified attachment count without reading the RFC source. Binary attachment contents are excluded.

Search reads the newest messages first and stops when the page is full. Rare words come from the index, so searching for them doesn't read every message. Results, order, cursors and coverage are the same either way. [Linux search planning](#linux-search-planning) describes how a search chooses.

The private database has an 8 MiB canonical text limit per document. Documents that overflow, lack current postings or have incomplete MIME evidence use the bounded original-source matcher. The per-document source read limit is 128 MiB. Search counts those bytes toward `--max-scan-bytes` and reports unknown coverage if it cannot finish classifying the source. An indexed match uses zero original-source bytes. `--max-messages`, `--exact-count`, the output byte bound, page sizes and budget retry follow the search contract. A page whose candidates the index narrowed, by terms of at least three code points or by a term of one or two, names the `backend` `linux_fts5`; any other page names `linux_mirror`. Without `--exact-count`, a page from `linux_fts5` reports an observed lower bound for the pre-search metadata candidates, even when the terminal page has conclusive search evidence.

Coverage describes the last materialized local observation. `sources_complete` covers the current page and its mailbox inventory. `complete` on a terminal body-search page requires conclusive evidence on every page of the continuation. An incomplete earlier page stays recorded in the cursor. Continuations bind the query and the SQLite search revision. Changes to the observed inventory, source health or index invalidate them. Use `sync --check` for an explicit live comparison of the mirror with the provider.

Normal `sync` keeps the index current. It advances up to 64 previously unclassified documents per selected mailbox. `mailcli sync --index-only --json` continues pending index work without contacting the provider or reading credentials: it advances up to 64 documents per enabled account from retained originals. A gap of `index_pending` means another bounded pass can make progress.

`--rebuild-index` with `--index-only` rebuilds the index from the stored originals. It resets the derived postings across the installation, invalidates older generations atomically and starts a new pass. Continue with `--index-only` to finish the rebuild; `next` names that continuation, scoped to the account only when exactly one account reports `index_pending`. Original mail, the profile catalog and drafts are retained.

`indexed_documents` counts complete documents refreshed by that invocation. An original that already has a current complete document is linked to its new mailbox membership without reading or parsing it again. Missing or corrupt originals become eligible again after successful verification. The `sync` capability reports IMAP and credential dependencies under `if-sync-remote` for normal sync and `--check`.

## Platform and compatibility

MailCLI has a macOS Apple silicon (`darwin/arm64`) backend and a standalone [Linux](#linux) backend.
The macOS binary runs on macOS 15 or later. `scripts/build/build.sh` fixes that version, so it doesn't depend on the build host.
The verified development host is macOS 15.6.1 with Mail 16.0 build 3826.700.81 and the exact Go version pinned in `go.mod`.
The Linux development entry point starts without an account, graphical session or session keyring. Build it on Linux with the pinned Go toolchain and a C compiler using `scripts/build/build.sh`, then run `bin/mailcli help` and `bin/mailcli capabilities --json`. The native build links SQLite and FTS5. A cross-build selected with `GOOS=linux GOARCH=amd64` or `GOOS=linux GOARCH=arm64` provides the Go-only discovery and account setup surface.
Run `bash scripts/tests/run-linux-platform-tests.sh` with Go, a C compiler, Bash, jq and a terminal editor on a native Linux development host. Set `MAILCLI_TEST_MIRROR_SYSCALLS=1` with strace for the store's process-loss and syscall-failure tests. The manually dispatched [linux-platform workflow](../.github/workflows/linux-platform.yml) tests native Ubuntu amd64 and arm64, enables the Secret Service fixtures and exercises signed packages on Ubuntu and Alpine userspace. Its Go and Zig producers and its desktop test dependencies are development requirements. Run a signed release executable with the CA bundle, DNS, `/proc` and owner-private local storage.

### macOS compatibility

The Keychain requires Darwin with CGO; other builds return `keychain_unsupported` for credential operations.

| Operation | Mail.app process required | Remaining platform/data dependency |
| --- | --- | --- |
| List/search and complete local message or attachment reads | No | Supported Apple Mail Envelope Index, .emlx sources and Full Disk Access; results reflect the local store |
| New-message discovery in local list/search | No | Mail.app must update its local store; complete local coverage does not certify server freshness |
| `messages new` server view | No | Keychain credentials and IMAP; compares the newest 100 server headers without updating the local store |
| Local drafts and direct SMTP send/Sent reconciliation | No | Local draft state plus macOS Keychain for direct SMTP/IMAP credentials; no Mail-store startup for the direct path |
| Reply and forward drafts | No | The Mail store and a local or server ref; a server ref also needs Keychain credentials and IMAP |
| IMAP mark/move/copy/delete, messages state and sync --check | No | Keychain credentials, the Mail store's account identity, and a local or server ref (local counts for sync --check); server writes do not update the local read index |
| Targeted IMAP hydration | No | A local or server message reference and Keychain credentials; fetches missing content rather than discovering an unindexed inbox |
| sync without --check, doctor --live, supported read fallback | Yes | Exact already-running Mail process and Automation permission; sync triggers refresh, it does not prove completion |
| Visible new-compose handoff | Native Mail UI | AppKit and Mail.app as the default email application; acceptance never proves sending, saving or closing |

If Mail.app is closed, complete downloaded content stays readable and `messages new` lists newer mail with server refs, but MailCLI does not advance the local index itself.
A new macOS or Mail release may need an adapter update; unsupported store versions fail closed instead of guessing.

### Providers and authentication

On macOS, direct SMTP and IMAP support Gmail (`gmail.com`, `googlemail.com`) and iCloud (`icloud.com`, `me.com`, `mac.com`) by default. Other domains need an account binding with explicit validated endpoints.
The capability manifest reports `supported_providers` and `unsupported_provider_code:"transport_unsupported_provider"`, and a new provider needs one entry in the closed exact-domain table so capabilities, help and validation change together.
The macOS backend uses separately provisioned app-specific passwords and IMAP `LOGIN`. Both platforms send SMTP password credentials over verified TLS. SMTP prefers advertised `AUTH PLAIN`, selects `AUTH LOGIN` when it is the only supported password mechanism advertised, and tries `AUTH PLAIN` when neither is advertised. The Linux backend also supports separately configured OAuth for qualified Google and Microsoft registrations. See [Linux OAuth authorization](#linux-oauth-authorization) for registration and protocol requirements.

Provider policy is distinct from that path.
Google ended username-and-password-only access from third-party apps for Google Workspace accounts beginning in January 2025, not app passwords for every Google Account; app passwords need 2-Step Verification and may be unavailable for organization-managed or Advanced Protection accounts ([Google less-secure app guidance](https://support.google.com/accounts/answer/6010255), [Google app-password guidance](https://support.google.com/mail/answer/185833)).
Apple documents Apple Account authorization for supported third-party apps and app-specific passwords otherwise ([Apple Account authorization](https://support.apple.com/en-us/121539), [Apple app-specific passwords](https://support.apple.com/en-us/102654)).

### Scope

Both platforms can list and search mail, read RFC originals, save attachments, compose and review drafts, reply, forward, send over SMTP, reconcile the Sent copy over IMAP and organize messages. Neither backend creates accounts at an email provider or permanently empties Trash.

On macOS, MailCLI reads Apple Mail's local store and uses Keychain credentials for direct server operations. Apple Mail owns the index. Visible new-draft handoff requires the native application. See [macOS compatibility](#macos-compatibility).

On Linux, [account setup](#linux-account-setup) configures access to an existing mailbox using Secret Service or a selected encrypted vault. MailCLI owns the [local mirror and search index](#linux-search) and can advance it through [foreground synchronization](#linux-foreground-synchronization-and-diagnostics).

## Release and distribution

### Release artifacts

Each release `vX.Y.Z` publishes one archive each for macOS arm64, Linux amd64 and Linux arm64, one `SHA256SUMS` that lists all three, and `SHA256SUMS.sig`.
The archives are named `mailcli_X.Y.Z_darwin_arm64.tar.gz`, `mailcli_X.Y.Z_linux_amd64.tar.gz` and `mailcli_X.Y.Z_linux_arm64.tar.gz`. [Release steps](#release-steps) describes the order.
The signature covers the exact checksum-manifest bytes with Ed25519; the public key is pinned in source and the updater, and the mode-0600 private key stays outside the repository.
`mailcli-release-sign` opens that key through a pinned parent descriptor, rejects symlinks, replacements, non-regular files and group- or world-readable permissions, and keeps decoded key material only for the signing operation.
The archive contains `bin/mailcli`, the complete `skills/mailcli` package, `install.sh`, `README.md`, `LICENSE` and this manual as `docs/documentation.md`. Both release builders run `scripts/release/check-package-links.sh` on the staged package and fail when a relative `README.md` link does not resolve inside it.
`scripts/release/pack-release-archive.sh` packs the macOS archive reproducibly with the system bsdtar and `gzip -n`. It uses name-sorted ustar entries, sets every time to 1980-01-01 UTC and owner and group to 0 without names, and normalizes modes (0755 for directories, `bin/mailcli` and `install.sh`, 0644 otherwise), so the published checksum depends only on content.
The version requested from `build-release.sh`, the embedded CLI version, archive root, Git tag and GitHub release title must agree.

Builds disable Go VCS stamping, use read-only module resolution, keep `-trimpath`, strip symbols and DWARF with `-s -w`, and dead-strip native stubs with `-extldflags=-dead_strip`, so identical source and toolchain produce byte-identical binaries; `build.sh` links into a new private stage and replaces the output only after the candidate is verified, so a binary re-signed after an earlier build never enters a release package and a failed build keeps the previous binary, and `build-release.sh` refuses a binary without the ad-hoc signature before staging.
Stripping keeps the Go-derived Mach-O `LC_UUID` that macOS 26 needs to launch the binary.
Normal compiler inlining stays enabled for hot paths; the release gate reports `release_binary_bytes` without a cap.
Dynamic SQLite linking, executable packing, more aggressive C optimization and delegating HTTPS to external tools are deliberately excluded because the size gain does not justify weaker diagnostics, host-dependent behaviour or less reliable updates.
The binary is ad-hoc signed but not notarized, because the release host has no Developer ID identity; browser downloads may need an explicit user-approved Gatekeeper step after SHA-256 verification, and quarantine is never cleared automatically.
If Gatekeeper blocks the verified binary at its default installation path, you can remove its quarantine attribute with `xattr -d com.apple.quarantine ~/.local/bin/mailcli`.

`build-release.sh` builds and verifies archive, checksum, signature and a signed staging manifest inside mode-0700 staging on the destination filesystem, then publishes each final path by a no-overwrite hard link.
The staging manifest records the full source commit, actual Go version, binary SHA-256 and asset digests; resuming requires the same clean checkout and toolchain, and legacy manifests without source binding are refused.
An interrupted publication keeps the authenticated staging and reports matching, missing and divergent final paths; a rerun verifies staged bytes, byte-compares existing final assets and publishes only missing paths.
The three final paths do not form one filesystem-atomic transaction.
`--discard-stale-staging` rebuilds only verified owner-only staging when no final assets exist; conflicting final assets need a different empty absolute `MAILCLI_RELEASE_DIRECTORY`, and all three final paths are checked before building.

Releases are published only on an explicit owner instruction naming the exact version and action.
Committing, building, packaging into an isolated directory, installing into an isolated home and reading release state never authorize a version change, push, tag, GitHub release or asset upload.
The repository has no publication script or publishing workflow; the Linux workflow builds only unsigned release inputs.

### Release steps

1. On the Mac, run `scripts/release/build-release.sh VERSION`. It writes the macOS archive with its own signed `SHA256SUMS`. `MAILCLI_RELEASE_SIGNING_KEY` selects the signing key; the default is `~/Library/Application Support/MailCLI/release-signing-key`. Keep a copy of the key outside that folder, because [Uninstall](#uninstall) deletes the folder.
2. Push the release commit and start the Linux workflow on it with `gh workflow run linux-platform.yml --ref main -f release_version=VERSION`. The Ubuntu amd64 and arm64 runners each run the Linux checks and package tests on their own CPU. Each then builds both Linux archives, checks that the archive for its CPU is the one its package tests installed, and uploads `linux-release-x86_64` or `linux-release-aarch64`. Every Linux archive is thus built twice, on different CPUs. The signing key stays on the Mac.
3. When both jobs are green, download both uploads and assemble the release from the clean release checkout on the Mac. The macOS directory is the output of step 1, `dist` by default:

   ```sh
   gh run download RUN_ID --name linux-release-x86_64 --dir /absolute/path/linux-x86_64
   gh run download RUN_ID --name linux-release-aarch64 --dir /absolute/path/linux-aarch64
   MAILCLI_RELEASE_DIRECTORY=/absolute/new/directory \
     scripts/release/assemble-release.sh VERSION /absolute/path/dist /absolute/path/linux-x86_64 /absolute/path/linux-aarch64
   ```

   `assemble-release.sh` verifies the signed macOS build. It accepts the Linux uploads only if both were built from the checked-out commit on different platforms and list identical archives. It then writes the three archives, one `SHA256SUMS` for all three and its signature with the key of step 1, and verifies them. A failed run leaves no output directory.
4. Publish the three archives, this `SHA256SUMS` and its signature. Never publish the `SHA256SUMS` of the macOS build. It lists only the macOS archive, so the Linux installer would build from source and `mailcli update` would fail on Linux.
5. Check the public Linux install with `gh workflow run linux-platform.yml --ref main -f published_release=VERSION`. The amd64 and arm64 runners each run the Linux install command from the README in an empty home directory. That command installs the latest release, so VERSION must be the latest. Each runner checks the reported version, downloads `SHA256SUMS` and the archive for its CPU from the release, and requires the installed binary and skill to be identical to the archive's. This input runs only that check and fails when another input is set.

The workflow builds the Linux archives with `scripts/release/build-linux-release.sh VERSION all`, which writes them unsigned with their `SHA256SUMS` and `BUILD-INPUTS` into the new absolute `MAILCLI_RELEASE_DIRECTORY`. The script needs Linux, a clean Git checkout, the Go toolchain pinned by `go.mod`, Zig 0.17.1 (`MAILCLI_ZIG`), GNU tar and binutils, and refuses to run while `MAILCLI_RELEASE_SIGNING_KEY` is set. It uses `CGO_ENABLED=1`, SQLite FTS5, conservative CPU targets and a static musl external link. The packaged ELF uses the external linker's content-derived GNU build ID. `amd64` or `arm64` in place of `all` builds one target. `BUILD-INPUTS` records the source, compiler, architecture and output identities. [Zig toolchain downloads and checksums](https://ziglang.org/download/index.json)
`MAILCLI_PUBLIC_GOOGLE_CLIENT_ID`, `MAILCLI_PUBLIC_MICROSOFT_CLIENT_ID` and `MAILCLI_PUBLIC_MICROSOFT_DIRECTORY` can embed public OAuth registration values in a custom Linux build. The workflow sets none, so release archives contain no packaged registration.

Run `scripts/tests/run-linux-distribution-tests.sh` on each supported CPU to verify the packaged ELF, signature, clean installation, linked SQLite FTS5, real local TLS mail flows and update preservation. The manual GitHub Linux workflow runs those package checks on native Ubuntu amd64 and arm64 and runs the installer with BusyBox inside an Alpine musl userspace.

### Installer

The documented [Linux bootstrap](#linux-installation-and-updates) verifies the signed manifest with the pinned Ed25519 key, checks the selected archive checksum, and then runs the packaged installer or transfers the verified binary. The following installer and transaction details apply to macOS.

The macOS first-install bootstrap in the README uses system tools and trusts GitHub HTTPS for the script, manifest and archive. It checks the matching `SHA256SUMS` entry, safe layout and embedded binary version before running `install.sh`. Subsequent `mailcli update` calls verify the Ed25519 signature in Go.

To check the release signature yourself before the first run, download `mailcli_VERSION_darwin_arm64.tar.gz`, `SHA256SUMS` and `SHA256SUMS.sig` from the release into one directory and run these steps there with OpenSSL 3 (the macOS `/usr/bin/openssl` is LibreSSL and cannot load the key). They are the steps the Linux bootstrap runs, with the pinned release key:

```sh
VERSION=2.0.0
OPENSSL=/opt/homebrew/opt/openssl@3/bin/openssl
printf '%s' 'VjVSufeZlmmMshZYeMB9u1xKoMvRavstpFqByv8Vzqg=' | base64 -d > key.raw
printf '\060\052\060\005\006\003\053\145\160\003\041\000' > key.der
cat key.raw >> key.der
base64 -d < SHA256SUMS.sig > signature
"$OPENSSL" pkeyutl -verify -pubin -inkey key.der -keyform DER -rawin -in SHA256SUMS -sigfile signature
grep " \*\{0,1\}mailcli_${VERSION}_darwin_arm64.tar.gz\$" SHA256SUMS | shasum -a 256 -c
```

Set `VERSION` to the downloaded release and `OPENSSL` to your OpenSSL 3 binary. `Signature Verified Successfully` followed by `mailcli_VERSION_darwin_arm64.tar.gz: OK` means the archive is the one the release key signed; any other output means do not install it. Install exactly that verified archive with its packaged installer, as the bootstrap does, instead of running the README one-liner, which downloads again:

```sh
tar -xzf "mailcli_${VERSION}_darwin_arm64.tar.gz"
"./mailcli_${VERSION}_darwin_arm64/install.sh"
```

Latest-release resolution uses HEAD, at most 10 HTTPS redirects, a 10-second connection deadline and a 30-second transfer deadline. Checksums are bounded to 1 MiB and 30 seconds, the archive to 64 MiB and 120 seconds; curl configuration files are disabled. Before extraction, a bounded decompression stream and regular-file/directory listing enforce 192 MiB of expanded data and at most 256 entries, with unambiguous package paths. These checks also bound downloads without Content-Length on older system curl.

The packaged installer defaults to `~/.local/bin/mailcli` and `~/.agents/skills/mailcli`; `MAILCLI_BINARY_DESTINATION` and `MAILCLI_SKILL_DESTINATION` select other safe absolute paths.
It rejects unsafe parent or destination symlinks and pre-existing backup paths.
An existing skill destination is replaced only when MailCLI manages it: its tree matches the ownership receipt of an earlier installation to that path, or it is an unmodified skill tree of a published macOS release (v1.0.0 through v1.5.8). Otherwise the installer changes nothing, names the destination and its first unrecognized entry, and exits 1; move that directory aside or choose another `MAILCLI_SKILL_DESTINATION`. Editing or adding files in an installed skill therefore makes it unmanaged. The receipt (`~/Library/Application Support/MailCLI/skill-receipt-<SHA-256 of the destination path>`, mode 0600) records binary path, skill path and the tree digest in the format the Linux installer uses; the committed transaction writes it before cleanup, so recovery completes it. `mailcli update` always installs the skill to `~/.agents/skills/mailcli`.
Both payloads are staged in their target parents, snapshotted, byte-compared and recorded in a mode-0600 transaction manifest before any live rename.
A restart rolls back an incomplete transaction through snapshot- and identity-checked paths; a committed transaction removes only its own backups after both artifacts verify, and replaced artifacts are preserved.
Stage identities are journaled immediately after allocation, before copying. If a prepared transaction was interrupted before an identity was recorded, recovery preserves and reports the unverified stage instead of adopting or deleting it; original destinations are still checked and restored. Terminal cleanup is journaled before snapshot removal and resumes without repeating live effects; an owned empty transaction directory left after the final manifest unlink is removed only with `rmdir`. Ambiguous nonempty or unsafe transaction paths remain refused.
The installer never executes staged content, never deletes unrelated paths and never changes Full Disk Access, Automation consent, quarantine attributes or Gatekeeper settings.

Self-update, release installation and local source installation share the mode-0600 lock file `~/Library/Application Support/MailCLI/update.lock`.
Every installer holds it from transaction scanning through verification, rollback and cleanup, and a live transaction is never treated as abandoned by age or PID.
Direct installers use the macOS `lockf` interface and wait at most 30 seconds; the updater waits within its command context and passes its owned descriptor to the installer child.
Lock files are never unlinked or stolen; invalid types, symlinks, extra hard links and replaced identities fail closed with recovery evidence kept.
Ctrl-C targets the foreground process group; automation should signal the whole installer group.

`scripts/build/install-local.sh [BINARY_DESTINATION]` builds the checkout and runs the same installer with that checkout as package root, publishing binary and skill together with the same lock, identity checks, rollback and recovery.
The optional argument changes only the binary destination; `MAILCLI_SKILL_DESTINATION` redirects the skill.
Source and release builds are ad-hoc signed, so macOS asks again for Keychain access after every rebuild or update (see [Security](#security)). A self-signed local identity does not avoid this: without an Apple-issued Team ID the Keychain partition list still records each binary by cdhash.

### Self-update

`mailcli update` queries the public latest-release endpoint, compares strict `MAJOR.MINOR.PATCH` versions, requires the exact `darwin/arm64` archive plus `SHA256SUMS` and `SHA256SUMS.sig`, and verifies the signature before downloading or trusting the archive.
Version components contain only ASCII decimal digits, with no signs or leading zeros except `0`; the optional `v` prefix and surrounding-whitespace normalization remain supported.
Malformed or incomplete release metadata, invalid installed/release versions and oversized resources return terminal `update_package_invalid` rather than an unchanged retry. Transient pre-install metadata/download failures retain `update_check_failed`/`update_download_failed`; sanitized errors preserve cancellation/deadline causes without exposing request URLs or tokens. Caller cancellation stops automatic retry, while an attempted installation still requires observing `version --json`.
The metadata request ends after 20 seconds. Asset downloads have no short total limit: they fail with `update_download_failed` only when the body makes no progress for 30 seconds, within the 5-minute operation limit. Connection setup and the wait for response headers are bounded separately (15 and 30 seconds).
HTTP 429, and HTTP 403 with `Retry-After` or `X-RateLimit-Remaining: 0`, return `update_rate_limited` with `next.do` `retry` and `next.wait_seconds` from `Retry-After` or `X-RateLimit-Reset` (default 60, at most 900); any other 403 keeps `update_check_failed` or `update_download_failed`.
Metadata, asset and redirect URLs must use exact trusted GitHub hosts (`api.github.com`, `github.com`, `objects.githubusercontent.com`, `release-assets.githubusercontent.com`), HTTPS on the default port and at most 10 redirects.
Credentials, fragments, malformed URLs, untrusted hosts, alternate ports and HTTP downgrades fail with `update_host_untrusted`, `update_url_invalid`, `update_url_invalid_port`, `update_url_insecure`, `update_redirect_invalid` or `update_redirect_limit`, which never echo rejected URLs, credentials or paths.
The archive is authenticated in memory before the shared lock; after acquiring it, the updater reads the installed version and reports an equal or newer installation without reinstalling, and no network request happens while the lock is held.
Extraction rejects traversal, links, unexpected roots, oversized expansion and excess entries, and validates Mach-O architecture, code signature and embedded version.
`codesign --verify --strict` only proves a kernel-acceptable arm64 signature; byte authenticity comes from the Ed25519 and `SHA256SUMS` chain.
The installer pins the binary's SHA-256 and the skill tree digest once and compares every staged and installed artifact against them.
Its subprocess strips shell startup and function-injection variables and ambient `MAILCLI_INSTALL_PACKAGE_ROOT`, runs in a private process group, and on cancellation receives `SIGTERM` with a five-second grace before descendants are force-cleaned.
Interactive human output shows a compact MailCLI heading, indented progress and a version outcome with restrained status colors. `NO_COLOR` disables color; `TERM=dumb` disables animation and styling. Redirected text retains plain progress/outcome lines; `--json` emits exactly one envelope without presentation text.

After an installation attempt, errors keep `data.update_result` with `binary_path`, `latest_version`, `updated` and `failed_phase` (`installer`, `installed_binary_verification`, `package_cleanup`, `update_lock_validation` or `update_lock_close`).
`updated:true` and `effect_certainty:"complete"` require a verified installed version; an installer or verification error without it reports `unknown`, while cleanup or lock errors after verification report `complete`.
Recovery inspects `mailcli version --json` and never reruns the installer or assumes rollback.

Installer, updater and release-state version probes set `MAILCLI_OUTPUT=human` locally, so plain `mailcli MAJOR.MINOR.PATCH` checks work across old and new binaries.
To upgrade through an older updater or installer, run `MAILCLI_OUTPUT=human mailcli update` or `MAILCLI_OUTPUT=human /absolute/path/install.sh`; an old updater without that setting may reject the new piped JSON version output.

A shared version string does not establish artifact identity: HEAD, `origin/main`, local `dist/`, the checkout binary, the installed binary and both skills can differ.
`scripts/tests/report-release-state.sh` compares the source version, HEAD, local and optional origin tag, current-version `dist/` assets, checkout and installed binary, installed skill and optional GitHub release independently and read-only; `--strict` makes drift fail and `--remote-required` includes the live GitHub release. It verifies `SHA256SUMS.sig` with `mailcli-release-sign verify` against the pinned release key (`MAILCLI_RELEASE_PUBLIC_KEY` names another key). It compares the installed binary with `bin/mailcli` of the dist archive whose digest the verified manifest lists, and otherwise reports `reference_unavailable`. It follows the installation receipt for the skill: an opt-out receipt expects no skill, and a managed receipt must match the installed tree digest. `MAILCLI_INSTALL_HOME` selects the inspected installation home.

## Architecture

### Data flow

On macOS, MailCLI reads Apple Mail's Envelope Index and the original `.emlx` files. These reads don't involve the Mail.app process. MailCLI uses Apple Events only for `sync` without `--check`, `doctor --live` and a fallback listing when the mail store can't be opened, and AppKit only to open a draft in a compose window. It fetches a missing body or attachment directly over IMAP with credentials from the Keychain.

On Linux, `sync` copies messages and attachments into a local mirror and saves its progress as it downloads. Offline search uses the mirror's SQLite database with an FTS5 index. Identical originals can share one file per account. `sync --watch` keeps the mirror current in the foreground. When you are online, a read can fetch content the mirror doesn't hold yet over IMAP. Credentials live in Secret Service or the encrypted vault.

Both platforms connect directly to the server. `messages new` checks for new mail, and `sync --check` compares local and server mailboxes. Marking, moving, copying and deleting messages use IMAP. Sending a reviewed draft requires confirmation. SMTP submits it, then MailCLI checks Sent over IMAP and files a copy if needed.

### Package boundaries

1. `cmd/mailcli` owns process startup, resource finalization and process-level output routing.
   It creates one invocation-owned direct transport graph, injects it into the mail service and local store client, and closes the IMAP pool before the local store.
2. `internal/cli` owns command parsing, validation, output selection, exit codes and confirmation policy.
   Its platform contract selects command availability, parameter overlays, output fields and recovery publication from the OS, CPU and compiled mirror capability. The embedded parameter schemas are canonical. The same publication methods produce both platform manifests for contract verification.
3. `internal/mail` owns typed use cases, filters, drafts, send claims, outcome semantics, and local filesystem I/O for drafts, claims, attachments, account bindings and advisory locks.
   Mail-store access and SMTP/IMAP operations go through the injected `Gateway` and `SendTransport` dependencies, whose adapters stay in `internal/mailstore` and `internal/transport`.
   It consumes the failure-classification predicates in `internal/transport/classification.go` and the transport-neutral `ServerMutationOutcome` vocabulary on `ServerMutationEvidence` instead of comparing transport codes; `internal/mailstore` maps wire results to that vocabulary.
4. `internal/mailstore` owns local message access. The macOS adapter reads the Envelope Index and `.emlx` files. The Linux adapter owns the SQLite mirror, FTS5 search, synchronized source access and scoped IMAP observation.
5. `internal/mailapp` owns the optional Mail.app integration: `doctor --live` and Mail's local sync; its fallback gateway is read-only.
6. `internal/compose` owns the visible AppKit handoff without Apple Events or sending.
7. `internal/transport` owns endpoint resolution, SMTP submission, IMAP Sent mirroring, mailbox mutations, bounded hydration, STATUS checks and LIST discovery. TLS modes come from the platform's endpoint policy.
8. `internal/mailref` owns opaque store-bound references and cursors; `internal/keychain` stores the per-account password under the `mailcli-smtp` service.
9. `internal/accounts` owns Linux profiles, endpoint and sender validation, revisions and credential bindings. `internal/credentials` owns the Secret Service and age vault adapters. `internal/mailoauth` owns provider authorization and token exchanges.
10. `internal/statepaths` resolves Linux XDG roots, store identity and restore evidence. `internal/privatefile` enforces private file ownership, bounded reads and atomic publication. `internal/releaseauth` holds the trusted Ed25519 release key.

Within `internal/mail`, draft use cases own service-level create, read, update, discard and handoff operations.
Their supporting responsibilities are bounded reference-ordered pagination and directory revision checks; streaming metadata reads and skipped-string validation; pure input, content, address, and resource validation; bounded JSON state files and atomic publication; references, leases, and mutation cleanup; send/save claim encoding, validation, and transitions; attachment fingerprints and snapshot checks; envelope and Sent-message identity fingerprints; replayable MIME spools and transport adapters; direct SMTP/IMAP delivery helpers and recipient normalization; send and reconciliation orchestration; retained historical native-save reconciliation; stale-draft, orphan-lock, and orphan-claim/spool/snapshot cleanup; and shared cancellation and lock-wait classification.
Service entrypoints depend on these helpers, and those helpers do not call back into CLI, store, or one another through new package cycles; each responsibility has one implementation.

Main libraries are `github.com/emersion/go-message` for streaming MIME, Goldmark for Markdown, `golang.org/x/net/html` for sanitization and text extraction, and `github.com/mattn/go-sqlite3` for the macOS read-only adapter and Linux mirror.
No service, daemon, process-global cache, watcher, child process or goroutine survives an invocation; `osascript`, the update installer and an external editor each run in a private process group that is reaped and checked, and a process-start failure never becomes a send claim.

### IMAP transport

IMAP sessions use a bounded pool keyed by exact host, port and username: the CLI default is two authenticated TLS connections per account, while `imapclient.NewWithOptions` accepts one through eight; only Linux `sync` changes it per invocation with `--imap-connections` (1 to 8).
Reads may overlap on separate sessions; APPEND and every mutation take the full account gate and exclude reads and each other.
Repeated selected-state reads can reuse SELECT on an idle session, while mutations and FETCH re-SELECT and verify UIDVALIDITY; I/O failures discard the session, and waits observe cancellation.
`Close` waits for owned operations, makes every waiting borrower return `imap_canceled` ("interrupted by client Close"), then logs out and closes every session; a later operation opens a fresh pool.
Linux mirror observation (inventory and `sync --check`) borrows a pooled read session under the shared account gate; an observation that confirms a mutation outcome takes the full account gate. An IDLE wait holds one shared read session for its interval and never takes the account gate exclusively or the cross-process mutation lock.
Credential changes use `InvalidateCredentials`: idle sessions close, in-flight operations drain, and the next operation authenticates with current credentials; passwords never enter session identity, logs or state.
`imapclient.OperationContracts` is the package source of truth, and `mailcli capabilities --json` publishes the same contract. Operation names denote command families, not wire commands: `FETCH` includes the sequence and UID forms, and `SEARCH` is sent only as `UID SEARCH`. `required_match_if_mapped` means APPEND requires the mapped Sent UIDVALIDITY before APPEND and in `APPENDUID` when the profile maps a Sent mailbox (Linux), and otherwise records the observed value in its evidence.

| IMAP operation | Class | Concurrency | Session ownership | Mailbox selection | UIDVALIDITY |
|---|---|---|---|---|---|
| LIST | read | shared_account | pooled | none | not_used |
| STATUS | status | shared_account | pooled | none | observed |
| SEARCH | read | shared_account | pooled | reuse_or_select | observed |
| FETCH | fetch | shared_account | pooled | fresh_select | required_match |
| APPEND | mutation | exclusive_account | dedicated | fresh_select | required_match_if_mapped |
| IDLE | read | shared_account | pooled | fresh_select | observed |
| STORE, COPY, MOVE, DELETE | mutation | exclusive_account | pooled | fresh_select | required_match |
| CLOSE | close | exclusive_client | all_pooled | none | not_used |

The CLI requires a cross-process mutation lock per credential-free host, port and username identity (`imap-mutations-<hash>.lock` in the MailCLI state directory).
A mutation waits up to 30 seconds under contention and reports `imap_account_busy` (transient, no effect, retry allowed) only when that bound expires.
Directory, lock-client or lock-file setup failures return `imap_mutation_lock_unavailable` before dispatch with `phase:validation`, `retryability:user_input_required` and `recovery.action:correct`, naming the directory when known; read-only commands stay usable.
`drafts send` preflights lock setup before SMTP with one nonblocking attempt that counts a current holder as valid and reserves nothing.
Reads and hydration never take the mutation lock.
`MAILCLI_IMAP_MUTATION_LOCK=off` (or `0`, `false`, `no`) is the explicit process-local opt-out; library callers opt in through `imapclient.ClientOptions.MutationLockDir`, and platforms without advisory `flock` return the same unavailable error.

Tagged `NO` or `BAD` replies from LOGIN, CAPABILITY, LIST, SELECT, EXAMINE, STATUS, UID SEARCH, FETCH, APPEND and IDLE expose `error.imap_rejection` with the command, status, leading response-code atom and the server text (512 UTF-8 bytes or less after control-character removal); response codes later in prose are not interpreted.
FETCH rejections during message reads report `imap_fetch_failed` with the same evidence; the sync inventory FETCH reports `imap_command_rejected`.
`imap_command_rejected` is the default; LOGIN and AUTHENTICATE `NO [UNAVAILABLE]` (RFC 5530) map to the transient `imap_auth_unavailable` (safe retry), any other LOGIN or AUTHENTICATE `NO` keeps `imap_auth_failed`, and only `NO [NONEXISTENT]` on a target-mailbox command and `NO [OVERQUOTA]` on APPEND map to `imap_mailbox_not_found` and `imap_quota_exceeded`.
Only `NO [UNAVAILABLE]` permits retry for reads, and `BAD` is never automatically retryable.
Cancellation, timeout, connection loss and malformed tagged status use `imap_canceled`, `imap_timeout`, `imap_disconnected` and `imap_response_malformed`; reads may retry these, while a possibly dispatched mutation stays observation-required.
Dial, pool and command failures preserve both the I/O cause and the caller's cancellation/deadline sentinel. A canceled caller with proven no effect receives `next.do:stop`; an unknown write outcome still requires observation before replay. Client Close interrupts pending acquisition as cancellation, not timeout.
APPEND consumes 100 untagged responses or fewer before continuation within a cumulative 64 KiB wire budget; exceeding either returns `imap_resource_limit_exceeded` without sending message data.
Generic tagged-completion readers share the flag-response limits: at most 1,024 physical lines and 4 MiB including ignored responses and CRLF. Exhaustion returns `imap_resource_limit_exceeded` and discards the session; retained COPYUID evidence stays bounded and comes only from a leading response code on an untagged status or the matching completion tag, never prose or FETCH text. An invalid tagged status is rejected before completion is reported; APPEND after its terminator and dispatched COPY/MOVE without a valid final reply remain outcome-unknown.
Local command-line validation writes no bytes; interrupted I/O discards the session.

### Linux search planning

A search on the Linux mirror either walks the messages of its scope newest first, or it starts from the documents that the index names. Results, order, cursors and coverage are the same on both paths.

The search starts from the index when all of these are true:

- Every complete document has its index row.
- Fewer than 2,048 documents of the searched mailboxes match the indexed terms, counted among at most 2,560 matching documents of the mirror.
- Fewer than 8,192 messages of the searched mailboxes lack a current index entry, counted among at most 32,768 such messages of the searched accounts. The search reads these messages too.

A term of one or two code points is answered from the index trigrams that start with it and from the last two folded code points stored with each document. It counts as rare when it occurs fewer than 2,560 times in the mirror. Up to eight rare short terms narrow the documents, and the longer terms narrow them further when fewer than 2,048 documents match them.

When the longer terms match at least 2,560 documents, or when all terms are short and frequent, the walk first reads only the newest messages: at most 256, or 1 MiB of indexed text. With short terms in the query, it reads on to at most 768 messages or 3 MiB if the matches so far forecast that the page fills. Only when the page is still not full does it collect the index matches. The short terms then share 50,000 occurrences equally, and the documents that hold every term below its share decide the rest of the page.

Each membership stores its folded sender, subject and recipient values and its `\Seen`, `\Flagged` and `\Deleted` bits, so filters and unread counts parse no headers. A change of an original's file stamp or health clears the index mark of its messages in the same statement, so a message without a current document is never skipped.

### Timeouts and budgets

| Operation | Budget |
| --- | --- |
| Local message, raw-source and attachment reads | 60-second read budget, plus a separate 60 seconds for reference resolution |
| IMAP hydration | 30-second setup budget plus the transfer budget; at the 64 MiB raw-source bound and a 1 MiB/s floor the maximum computes to a 94-second FETCH budget, 124 seconds with setup |
| CLI hydration window | The outer CLI hydration command window is 254 seconds: 60 local read, 60 resolution, 124 hydration and a 10-second parse margin |
| SMTP and IMAP commands | Short protocol commands and final replies use a 30-second budget |
| SMTP DATA and IMAP APPEND | 30 seconds plus one second per MiB at a 1 MiB/s throughput floor, capped at 15 minutes |
| Mailbox changes | 60 seconds for `messages mark`, `messages move`, `messages copy` and `messages delete` |
| Server checks | 30 seconds for `messages new` and `sync --check` |
| `sync` | 30 seconds on macOS; two minutes plus `--max-seconds` on Linux. `sync --watch` runs until you stop it |
| `batch` | 15 minutes for the whole batch |
| `doctor` | 15 seconds on macOS; 30 seconds on Linux, with `--live` another 30 seconds per account |
| `update` | five minutes for the whole update |
| Draft commands | 15 minutes for `drafts send` and `drafts reconcile`, two minutes for `drafts prune`, 15 seconds for `drafts discard`, `drafts handoff-reconcile` and saving after `drafts edit`. The editor itself has no limit |
| Draft update and handoff staging | 30 seconds plus one second per attachment MiB at the same floor, with the same 15-minute cap |
| Handoff dispatch | fixed 10-second deadline |
| Draft lock | two-second BSD `flock` per command and per prune candidate |
| Mail.app access gate | acquisition capped at two seconds; 15-second cleanup grace before force-stop |
| IMAP mutation lock | waits up to 30 seconds |
| Installer lock | 30 seconds for direct installers |
| Account-binding lock | two seconds |
| Body search | 60-second command deadline |
| Caches | mailbox catalog and IMAP LIST results for five minutes |

Caller cancellation and earlier parent deadlines always take precedence, and timeout and cancellation errors state that no external mutation was attempted where that is proven.

## Development

Both native Linux test runners use GNU Coreutils `timeout`. Each invocation prints its own temporary root and process group and reports one final status after cleanup. The runner requests termination at 15 minutes and allows five seconds for shutdown. A controlled interrupt terminates the owned process group and removes the private fixture root. Concurrent runs get independent, short paths under `/tmp` so Unix socket paths fit within the kernel limit. The root holds compilation temporaries and test scratch while Go reuses the configured build cache.

The signed distribution runner can also execute the verified binary in a disposable Alpine userspace with `MAILCLI_TEST_ALPINE_ROOTFS=1`. This opt-in step uses `sudo -n chroot` on the extracted fixture and mounts no filesystems. Use a separately provisioned disposable host for reboot, systemd-user-session and NFS acceptance cases. The manual Linux workflow retains the tested executable, `BUILD-INPUTS` and `SHA256SUMS` as a three-day Actions artifact per architecture for independent build comparison. It collects these three files after the signed installation checks pass.

On native Linux, `scripts/tests/run-linux-platform-tests.sh --contracts` runs the shared CLI contract tests with cgo and FTS5. The default mode also checks the Go-only build with `go vet` and exercises the focused platform fixtures. `--lint` runs golangci-lint across all native cgo/FTS5 packages with uncapped diagnostics. `--full` runs the complete native Go suite, lint and vulnerability scan. `--special-cases` runs the cases that need host facilities: process loss during an account switch (strace fault injection on the profile directory), watch without an IDLE hint, systemd supervisor credentials (a reachable `systemctl --user` manager) and the native session keyring (`keyctl`). Each case runs with its own flag where the host provides the facility, and the lane prints a table that marks every case executed, skipped with its reason (including "not available on this runner") or failed. The manual Linux workflow exercises both supported CPU architectures, starts the runner user's systemd manager, and adds the table to the job summary. Its `performance` input also sets `MAILCLI_TEST_SECRET_SERVICE_BENCH=1`, which times credential reads through one Secret Service backend and through three backends opened one after another and concurrently, in a fresh disposable keyring fixture. Its `coverage` input, independent of `performance`, sets `MAILCLI_LINUX_COVERAGE=1` and uploads per architecture `coverage-linux-<arch>.out.gz`, the merged profile of the core run and the keyring fixture, with a JSON file that records the commit, architecture, Go version, build tags and keyring inclusion. The CLI test executable sets its own private HOME and XDG directories and passes explicit fixture overrides to its child processes. Compilation and analysis use the host's configured Go cache.

Linux-relevant changes require native lint, platform checks and complete tests for affected packages and their callers before publication. The maintainer's gate tests the exact staged Git tree and reports the native architecture, Go version and selected packages. It runs on a Linux development host directly, or connects to an authorized Linux test host named by `MAILCLI_NATIVE_GATE_HOST`. `scripts/utils/golangci-lint-version` pins the linter for both workflows, the macOS gates and the native gate. The native lint step uses `golangci-lint` from PATH or the Go bin directory when it reports the pinned version, and otherwise builds that version into its fixture directory, which is removed after the run. Set `MAILCLI_NATIVE_GATE_GO_BIN` to an absolute Go binary directory on that host when its usual PATH cannot find the pinned toolchain. When the staged patch touches the release path (`scripts/release/`, `scripts/build/`, `scripts/tests/run-linux-distribution-tests.sh`, `scripts/utils/run-linux-test-fixture.sh`, `scripts/utils/run-native-gate.sh`, `cmd/mailcli-release-sign/`, `internal/releaseauth/` or `skills/mailcli-linux/`), the native gate also runs the signed distribution tests with the Alpine fixture on a throwaway Git checkout whose tree must equal the staged tree; `MAILCLI_NATIVE_GATE_ZIG` must then name the absolute path of the pinned Zig on that host, or the gate fails. Such a gate runs the distribution tests with umask 022, as on the hosted runners, and has a 30-minute limit instead of 15. Other patches report `native_distribution_checks=skipped`. The wider architecture and package matrix is available through the manual Linux workflow.

Build with `./scripts/build/build.sh`; it writes `bin/mailcli` unless `MAILCLI_BUILD_OUTPUT` names another destination.
Run `./cleanup.sh` from the checkout to remove generated artifacts in `bin/`, `dist/`, `graphify-out/`, `.coverage/` and root-level `coverage*.out`, `*.test`, `*.prof`, `*.pprof` and `*.trace` files. It reports the targets and disk space reclaimed, refuses tracked paths, symlinks and active write leases, and removes untracked contents in those output directories. Retained release staging (`dist/.mailcli-release-staging-*`) is the recovery basis of an interrupted publication, so cleanup refuses while it exists. Rerun the release build to resume, or discard it with `--discard-stale-staging`. For its whole run, cleanup holds the write lease directory, so no writer can start until it finishes.
`./scripts/tests/test.sh` checks the exact staged change: changed-source formatting, shell syntax and `shellcheck` for changed shell scripts (the gate fails with an install hint when `shellcheck` is missing), configured lint, changed Go packages and their transitive reverse dependencies, applicable documentation contracts, and registered shell checks; it omits vulnerability scanning.
`./scripts/tests/test.sh --full` is the integrated non-live suite: shell script checks, `gofmt`, module verification, one configured `golangci-lint` pass (errcheck, govet, ineffassign, modernize, staticcheck and unused; `go test` runs with `-vet=off` because lint owns vet), blocking `govulncheck`, Go tests (`--full --cover` adds coverage instrumentation, which the default run omits for speed), forbidden-path architecture checks, commit and release authority checks, and isolated release, source-installation and skill-validation tests.
`--push-check` validates a matching full proof without publishing.
A full proof binds two identities. The build identity covers HEAD, the staged tree, the Go version and `GOTOOLCHAIN`, `GOOS`, `GOARCH`, `GOARM64`, `GOAMD64`, `GOEXPERIMENT`, the cgo settings and C compiler version, `GOFLAGS` (which carries any build tags), the linter binary and the parallelism. The vulnerability identity covers the `govulncheck` binary and the database URL and update time it reports. When only the vulnerability database changed, `--push-check` names the stale verdict and `--full` repeats only the scan.
It runs four Go packages concurrently with `GOMAXPROCS=4` and runs the shell regressions in one ordered lane beside the Go checks; `MAILCLI_TEST_CPUS` and `MAILCLI_TEST_PACKAGES` accept positive-integer overrides.
No gate, CI run or full proof uses the race detector; run `scripts/tests/run-race-tests.sh [PACKAGE...]` manually when a race check is wanted.
`scripts/tests/report-merged-coverage.sh --output DIRECTORY --linux-host HOST [--linux-go-bin DIRECTORY]` reports statement coverage of both platforms together. It runs every package's tests with `-coverpkg=./...` on this Mac and, over SSH, in a temporary `git archive` of HEAD on a native Linux host under the Linux test fixture (60-minute limit, private XDG directories), then merges the two set-mode profiles: a block counts as covered when either platform covers it. `--merge PROFILE PROFILE...` merges existing profiles instead. The output directory receives `coverage-merged.out`, `coverage-func.txt`, `zero-functions.txt` and, from a collecting run, both platform profiles and the skipped tests of each platform; the command prints the merged total and the number of functions at 0 percent. The Linux run starts no Secret Service, so the tests that need `gnome-keyring-daemon` skip there; their coverage comes from `run-linux-platform-tests.sh --full` with `MAILCLI_NATIVE_COVERAGE`.
Install the tools with `go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(<scripts/utils/golangci-lint-version)"` from the repository root and `go install golang.org/x/vuln/cmd/govulncheck@v1.7.0`; binaries in `$(go env GOPATH)/bin` are accepted.
`go.mod` is the version source of truth: entry points select its exact version with invocation-scoped `GOTOOLCHAIN`, check `GOVERSION` and reject conflicting overrides.
Vulnerability findings fail, and offline or unavailable scanning is incomplete, never a successful full proof.

Live stages run only with `--full-checks` and explicit flags: `MAILCLI_LIVE_TESTS=1` (live Mail-store tests), `MAILCLI_KEYCHAIN_LIVE=1` (live Keychain round trip) and `MAILCLI_LIVE_RESPONSIVENESS=1` (a fresh temporary binary passed as `MAILCLI_BINARY` to `test-live-responsiveness.sh` against the running Mail process with Automation permission); each unset flag prints a skip line. The background shell-regression lane clears these flags without changing the parent's selected live stages.
Ordinary verification contacts no user Keychain, native compose UI, Mail store or installed skill directory, and does not verify live provider authentication, delivery, Mail.app scripting or visible AppKit handoff.
Keychain tests run the real SecItem calls against an isolated temporary keychain, and handoff is tested through a native seam without AppKit.
The `mailcli_compose_test` build tag compiles a native test switch (`MAILCLI_COMPOSE_TEST_OUTCOME`) that forces bridge outcomes without UI. `TestBridgeProtocolUnderTestSwitch` runs those protocol tests in a tagged build, and `TestProductionBridgeHasNoTestSwitch` proves that untagged builds omit the switch.
The real AppKit handoff stays a manual integration check: with Mail.app as the default email reader, create a new draft with one To recipient and run `mailcli drafts handoff --ref DRAFT_REF --json`, then confirm the compose window and the reported outcome.
The documentation contract test pins every shared operational bound (page limits, search caps, byte budgets, timeouts, pool sizes) to one value wherever `README.md`, this document, the skill guides and the implementing scripts or constants state it.

`scripts/tests/test-release.sh` is the repeatable `darwin/arm64` release harness: exact Go pin, required tools, module integrity, native packaging, generated-key signing, checksum verification, archive contents, installation and SIGKILL rollback recovery in a temporary directory and home; `--staging-only` runs the staging regressions alone.
`scripts/tests/test-install-local.sh` checks the source wrapper against isolated destinations, `scripts/tests/test-skill-drift.sh` checks skill packaging without the user's skill directory, and `scripts/tests/test-bootstrap.sh` checks generated release-signature fixtures, archive rejection and the HTTPS bootstrap's required guards.
`scripts/tests/test-release-authority.sh` rejects publication commands in normal scripts and workflows, `scripts/tests/test-commit-authority.sh` rejects staging and commit commands outside its fixtures, and the full suite snapshots branch, remote-tracking and tag refs around release verification.
The CI workflow (`.github/workflows/ci.yml`) is optional and starts only through manual `workflow_dispatch`, with no automatic push or pull-request runs.
Its one ARM64 job on `macos-26` asserts Darwin/arm64, runs `go build ./...`, and invokes the shared full gate `scripts/tests/test.sh --full`.
Actions use immutable commit SHAs, the exact `go.mod` toolchain is restored and verified, and the job holds only `contents: read` with no push, tag, release or GitHub API step.
Use focused checks during development; the final integrated local full proof runs when the owner requests it, and online CI is requested explicitly for an independent environment check.

Query the contract directly and scoped: `mailcli capabilities --for ID,ID --json` (add `--schemas` for parameters) answers in milliseconds and always matches the installed binary, so MailCLI ships no capabilities or doctor cache. Run `mailcli doctor --json` directly when a check is needed; `doctor --live` runs immediately before an Apple Events operation. A `mailcli/preflight` directory under `XDG_CACHE_HOME` or `~/Library/Caches`, left by an earlier helper script, is unused and can be deleted manually.

`scripts/benchmarks/run-performance-evidence.sh` runs the reproducible performance matrix: MIME composition, attachment verification and streaming, search parsing, generated-store list, filter, search and lifecycle, mailbox-list query plans, rich-content preparation, draft pagination, raw-source building, mutation-account resolution and loopback IMAP STATUS/FETCH concurrency. On Linux it adds the mirror sync, FTS detail, mirror read and mirror access path groups; the access path group times the one-mailbox list, catalog refresh, unchanged index work, quota size probe and raw source queues against 100,000 generated memberships. The large-mirror measurements `BenchmarkLinuxMirrorScale` (search with and without a usable FTS term, and storage per component with the `sqlite_dbstat` build tag), `BenchmarkLinuxMirrorScaleMetadata` (inventory write time, header and flag filters and unread totals), `BenchmarkLinuxMirrorHitThresholds` (the hit-driven start against the date walk) and `BenchmarkLinuxMirrorShortTerms` (short terms) in `internal/mailstore` build a generated mirror of `MAILCLI_BENCH_MIRROR_MESSAGES` messages (default 512, at most 1,000,000). With `BenchmarkLinuxMirrorProfileVerifications` (two unchanged index passes against catalogs of 1, 3 and 10 accounts) they form the Linux group `linux-mirror-extended`.
It fixes `GOMAXPROCS=4`, input shapes and repetitions, prints the environment and raw `ns/op`, `B/op` and `allocs/op`, and reports p50 and p95; medians of custom metrics use numeric order that understands exponent notation.
The default run is the everyday matrix. `--complete` adds every remaining benchmark in the groups `cli-dispatch`, `mail-text`, `draft-maintenance`, `reference-encoding`, `imap-wire`, `private-state`, `cli-inputs`, `store-parsing`, `generated-store-reads`, `sender-identities`, `store-reads`, `mirror-source` and `mailbox-resolution`, on Linux also `linux-mirror-extended`, `--group NAME` runs one group of either mode, and `--list` prints each group with its package and regex; `scripts/tests/test-benchmark-summary.sh` fails when a benchmark function belongs to no group or to more than one. The exception is `BenchmarkSecretServiceNativeReads`, which needs a disposable Secret Service session and therefore runs only in `scripts/tests/run-linux-platform-tests.sh` with `MAILCLI_TEST_SECRET_SERVICE_BENCH=1`.
Every path uses generated fixtures or loopback fake servers and never opens Mail.app, reads the user's store, loads credentials or contacts a provider. The store-read benchmarks use the generated 600-message two-account store; only `MAILCLI_BENCH_PERSONAL_STORE=1` points them at the local Mail store read-only, and the run then labels its results as machine-dependent.
Release acceptance targets isolated process-inclusive metadata-list p95 below 50 ms and metadata-search p95 below 100 ms on the supported host, with no measurable Mail process CPU increase from direct-store operations.
