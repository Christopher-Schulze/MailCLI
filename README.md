# MailCLI

[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)
[![macOS](https://img.shields.io/badge/macOS-Apple%20silicon-000000?logo=apple)](#install-for-macos)
[![Linux](https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-354052?logo=linux&logoColor=white)](#install-for-linux)
[![License](https://img.shields.io/badge/license-MIT-2ea44f)](LICENSE)

Search your mail, save attachments, and draft replies from the command line. On macOS, MailCLI reads the mail already downloaded by Apple Mail. On Linux, it syncs directly with your IMAP server and keeps a local copy.

## Install

### Latest release

#### Install for macOS

```bash
/bin/bash -o pipefail -c 'curl -fsSL --proto-redir =https https://raw.githubusercontent.com/Christopher-Schulze/MailCLI/main/scripts/release/install-latest.sh | bash'
```

#### Install for Linux

```sh
sh -c 'installer=$(curl -q -fsSL --proto =https --proto-redir =https --max-time 30 --max-filesize 65536 https://raw.githubusercontent.com/Christopher-Schulze/MailCLI/main/scripts/release/verify-install-linux.sh) && sh -c "$installer" mailcli-install --latest'
```

The macOS installer installs the CLI and agent skill on Apple silicon using GitHub HTTPS and a checksum. Later `mailcli update` verifies the Ed25519 signature. [macOS installer details](docs/documentation.md#installer)

The Linux installer selects amd64 or arm64 and verifies the signed release manifest with OpenSSL 3 against the pinned Ed25519 key. If that authenticated manifest omits a matching Linux archive, it checks source-build prerequisites (`git`, `bash`, `go`, `file`, and a native C compiler with cgo) before cloning GitHub `main` over GitHub HTTPS and reports the exact built and installed source commit; the release signature verifies the manifest only, not the GitHub checkout or its build output. A failed download, manifest, signature, or archive check stops without falling back to source. [Linux installer details](docs/documentation.md#linux-installation-and-updates)

The Linux command needs `curl`. Run it as your user. On Ubuntu 24.04 and Alpine 3.24, the interactive installer can offer to install OpenSSL 3 from your configured repositories. The default answer is No. You can also install OpenSSL 3 yourself or [verify a package on another machine](docs/documentation.md#linux-installation-and-updates).

### Build from source

Install the exact Go version declared in `go.mod` and the Xcode Command Line Tools on macOS or a native C compiler on Linux.

```bash
git clone https://github.com/Christopher-Schulze/MailCLI.git
cd MailCLI
./scripts/build/install-local.sh
```

The source installer accepts a custom binary path as its first argument. On macOS, `MAILCLI_SKILL_DESTINATION` selects the skill destination. Every new macOS binary asks once for Keychain access. Choose Always Allow. If Gatekeeper blocks the verified ad-hoc signed release binary, remove its quarantine attribute with `xattr -d com.apple.quarantine ~/.local/bin/mailcli`.

Linux source installation includes the agent skill. Pass `--no-skill` for a binary-only installation, or `--prefix /absolute/user/path` to choose a different binary prefix.

## First commands

MailCLI gives the shell and agents a typed interface to local mail. On macOS it reads the store configured by Apple Mail. On Linux it synchronizes its own local mirror. Both use IMAP for mailbox changes and SMTP for reviewed sends.

```bash
mailcli messages search --sender example.com --after 2026-01-01 --json
mailcli messages get --ref MESSAGE_REF --json
mailcli attachments save --ref MESSAGE_REF --attachment ATTACHMENT_ID --output /absolute/path/file.pdf --json
```

## Why MailCLI

On macOS, MailCLI separates local reads, direct IMAP and SMTP operations, and visible Mail.app integration. On Linux, it owns a local mirror and uses the configured provider endpoints directly.

- **Local reads.** Lists, search, messages and attachments use local sources. The macOS backend scans selected `.emlx` sources within explicit limits. The Linux backend maintains a SQLite and FTS5 mirror.
- **Direct mailbox changes.** Mark, move, copy, and delete run over IMAP without launching Mail.app and return typed server evidence. Uncertain COPY results return `imap_copy_outcome_unknown` and require destination observation instead of replay.
- **Reviewed sending.** New drafts, replies, and forwards are local review files. `drafts send` delivers the exact reviewed revision over SMTP and mirrors it into Sent over IMAP; an accepted submission is never sent twice, and `drafts reconcile` finishes an unresolved Sent copy from the retained bytes.
- **Observable freshness.** `sync --check` compares server and local counts. `messages new` provides server refs for recent messages missing locally. Search pages report coverage, and Linux local lists report the age and coverage of the recorded inventory.
- **Agent contract.** One versioned JSON envelope with typed errors, opaque references, explicit pagination, a single recommended `next` action, and a machine-readable command and error catalog.

On macOS, direct reads and mutations add no work to the Mail.app process. The bounded integrations with Mail.app are fallback listing, `sync` without `--check`, `doctor --live` and optional visible handoff. See the [manual](docs/documentation.md) for each platform's command boundaries.

## Capabilities

| Area | Commands | Behavior |
|---|---|---|
| Accounts | `accounts list` | Accounts, sender identities, coverage evidence, and direct-transport support |
| Linux account setup | `accounts setup`, `accounts authorize`, `accounts remove` | Configure credentials, authorize a qualified OAuth provider, and disable a profile |
| Mailboxes | `mailboxes list`, `mailboxes resolve` | Standard roles, custom folders, and nested labels |
| Messages | `messages list`, `filter`, `search`, `get`, `raw`, `state`, `thread` | Metadata pages, typed filters, bounded body search, normalized or RFC 5322 content, IMAP flags, and conversations |
| Attachments | `attachments list`, `attachments save` | Inspects and exports received files without overwriting a destination |
| Responses | `messages reply`, `messages forward` | Local reply, reply-all, and forward review drafts |
| Composition | `drafts create`, `list`, `inspect`, `preview`, `edit`, `update`, `open`, `adopt`, `discard`, `prune`, `reconcile` | Plain, Markdown, or safe HTML drafts and claim reconciliation. macOS also offers visible handoff. |
| Sending | `send setup`, `drafts send` | Uses the platform credential backend and delivers the exact reviewed revision with `--expected-revision REVISION --confirm` |
| Synchronization | `sync` | `--check` compares IMAP observations. The normal command requests Mail.app sync on macOS or advances the local mirror on Linux. |
| Maintenance | `update` | `--check` reports release availability. Updates verify the Ed25519 signature and checksum, replace the executable with rollback, and refresh the macOS skill or an unchanged managed Linux skill. |

Agents request contracts with `mailcli capabilities --for COMMAND_ID --json`, a comma-separated list for a workflow, or `--for 'messages.*'` for a family. The envelope is schema version 1; the nested `data.capabilities.schema_version` is 2 and is authoritative for effects, confirmation, typed `{kind,target,condition}` dependencies, result states, and limits. Scoped output links full parameter schemas through `schema_ref.resolve`; `--schemas` inlines them and `--outputs` adds output schemas and the error catalog with meaning and recovery guidance per code. Cache the contract per `contract_sha256`; `mailcli version --json` reports the same digest for a cheap cache check. Help text is for humans and is never parsed as capability data. See [for agents](docs/documentation.md#for-agents).

## Architecture

### macOS

```mermaid
flowchart LR
    Agent["Agent or shell"] --> CLI["MailCLI"]
    CLI -->|"list, filter, search, get, raw"| Store["Read-only Mail store adapter"]
    Store --> Index["Envelope Index"]
    Store --> EMLX[".emlx message sources"]
    CLI -->|"mark, move, copy, delete"| IMAPMut["IMAP mutations"]
    CLI -->|"missing body or attachment"| IMAPHydrate["IMAP FETCH hydration"]
    CLI -->|"sync --check"| IMAPStatus["IMAP STATUS"]
    IMAPMut --> Server["IMAP server"]
    IMAPHydrate --> Server
    IMAPStatus --> Server
    CLI -->|"drafts send --expected-revision REVISION --confirm"| Transport["SMTP submit + IMAP Sent mirror"]
    CLI -->|"sync without --check, doctor --live"| Gate["Cross-process access gate"]
    Gate --> Bridge["Targeted Apple Events bridge"]
    Bridge --> Mail["Already-running Mail.app"]
    CLI -->|"drafts handoff"| Compose["Visible compose window"]
    CLI -->|"send setup"| Keychain["macOS Keychain credential"]
```

- **Read path.** The store adapter opens Mail's Envelope Index strictly read-only, validates the store generation, version, and schema first, and fails closed on anything it does not support. Message and attachment files are opened through one pinned store directory without following symlinks. A message that is not fully downloaded is completed with one bounded IMAP FETCH instead of Mail scripting.
- **Write path.** Mutations and sending use direct IMAP and SMTP with an app-specific password from the Keychain. Mutations for one account are serialized across processes, carry a stable operation identity, and report exactly which effects were proven.
- **Mail.app path.** The few Apple Events operations go through one cross-process gate, bind to the exact running Mail process, and never launch, quit, or restart Mail. An interrupted operation latches recovery until that Mail process is replaced.
- **No background state.** MailCLI runs no daemon, watcher, copied corpus, or index of its own; it keeps only review drafts, send evidence, bounded recovery bytes for unresolved sends, and a local cache of short IMAP excerpts.

### Linux

The native executable maintains one local SQLite mirror and FTS5 search index. It opens IMAP and SMTP sessions against the configured endpoints and stores credentials in the selected Secret Service collection or encrypted vault. `sync --watch` is an optional foreground worker. The [architecture chapter](docs/documentation.md#architecture) covers package boundaries, protocol operations and timeouts.

## Compatibility

The verified macOS reference host uses the following configuration.

| Requirement | Supported value |
|---|---|
| Operating system | macOS 15.6.1 |
| Architecture | Apple silicon, `darwin/arm64` |
| Mail | Mail 16.0, build `3826.700.81` |
| Envelope Index | Store version `4`, minor version `74003` |
| Go toolchain | Exact Go version declared in `go.mod` for source builds |

The exact newer Envelope Index profile `4/90006/3901.200.71.1.16` is accepted after all required schema checks and reported as `unverified`. This compatibility path has generated adapter-test coverage and a community report of successful core reads on macOS 27.2.1; nonempty attachment metadata and attachment export remain unvalidated on that host. Other newer format generations remain unsupported. See [store access](docs/documentation.md#store-access) for the reported test scope and remaining limitations.

The macOS release uses the Keychain for credentials, Apple's Envelope Index and `.emlx` files for reads, and AppKit or Apple Events for optional native integrations. Downloaded mail stays readable while Mail.app is closed. Local lists and searches show new mail once Mail.app updates its store. `messages new` can inspect the newest 100 server messages immediately. An unsupported store version or schema fails closed. Native Linux builds use a local SQLite mirror and support standalone IMAP and SMTP. See [Linux account setup](docs/documentation.md#linux-account-setup).

## After installation

The macOS installers put the binary at `~/.local/bin/mailcli` and the skill at `~/.agents/skills/mailcli` by default, staged, verified, and committed with rollback. Linux uses the same default paths. Pass `--no-skill` to the [Linux installer](docs/documentation.md#linux-installation-and-updates) to keep that installation binary-only. Add `~/.local/bin` to your `PATH` if needed. Start a new agent session after installing the skill so it is discovered.

### macOS configuration

Missing destination directories, including `~/.agents/skills`, are created automatically. Installation does not configure Mail accounts, change permissions or install a SQL database: MailCLI uses Apple's existing Mail store. For a new user, run `mailcli doctor --json` first. If it reports `mail_store_not_initialized`, open Mail.app, configure the intended account and let the initial download finish. Grant Full Disk Access to the calling app when requested, rerun `doctor`, then discover accounts with `mailcli accounts list --json`. The bundled skill gives the agent these steps; credentials for direct operations are configured separately with the local `mailcli send setup` prompt. Existing working installations need no setup rerun.

`mailcli update --check` only reports whether a newer release exists and installs nothing. Later updates of both components run through `mailcli update` (`--json` for one envelope). The updater verifies the signed `SHA256SUMS` against the pinned key before it downloads the archive, accepts only exact GitHub release hosts over HTTPS, checks the binary's architecture, signature, and version, and installs through the same rollback-safe transaction; concurrent installers are serialized. When updating from an older binary that expects plain version output, use `MAILCLI_OUTPUT=human mailcli update`.

### Grant permissions

MailCLI uses the permissions of the terminal or agent host that launches it (**System Settings > Privacy & Security**). Accessibility and Screen Recording are not required.

| Permission | Required for |
|---|---|
| Full Disk Access | Accounts, mailboxes, messages, searches, raw source, downloaded attachments, and `send setup` without `--account` |
| Automation access to Mail | `doctor --live`, `sync` without `--check`, and fallback listing when the store cannot open |
| No Automation permission | Mutations (`mark`, `move`, `copy`, `delete`) and `sync --check` use IMAP, but still read the local store for account and message identity |
| No Mail-store or Automation permission | `send setup --account`, `drafts send`, and transport-claim reconciliation use Keychain credentials and SMTP/IMAP; macOS asks for Keychain access once per installed binary, so again after an update or rebuild: choose Always Allow |

```bash
mailcli doctor --json        # read path, no Apple Events
mailcli doctor --live --json # running Mail.app, one read-only probe
```

The live probe never launches Mail and never creates, saves, or sends a message; run it only before an operation that needs Apple Events. When a permission is missing, `doctor` names the exact System Settings remediation.

### Linux configuration

Run `mailcli doctor --json` to inspect local setup. Use [Linux account setup](docs/documentation.md#linux-account-setup) for IMAP and SMTP endpoints and run `mailcli accounts list --json` to obtain the account reference. The encrypted service vault supports standalone use from SSH and foreground synchronization.

To authorize Google or Microsoft with OAuth, run `mailcli accounts authorize`. The default Linux source build ships without bundled provider client registrations and reads a user-supplied, project-qualified registration from `oauth-registrations.json`; a build that includes a qualified packaged registration can use that registration unless overridden locally. Outlook.com publishes OAuth2 for IMAP and SMTP, so an Outlook.com user on the default source build needs their own Microsoft public-client registration before authorizing, and Microsoft organizational policies can allow one protocol while blocking another. For Gmail, app passwords are available only where the service and account policy allow them. See [Linux OAuth authorization](docs/documentation.md#linux-oauth-authorization) for the registration file layout, flows, and protocol rules ([Microsoft Outlook.com settings](https://support.microsoft.com/en-us/outlook/pop-imap-and-smtp-settings-for-outlook-com), [Google app passwords](https://support.google.com/accounts/answer/185833)).

## Usage

Pipes and files receive JSON, terminals receive text; `--json`/`--human` or `MAILCLI_OUTPUT=json|human` override that. `mailcli help` lists all commands and `mailcli <command> --help` shows their options.

### Discover accounts and mailboxes

Never guess account, mailbox, message, or attachment identifiers; resolve them through the CLI.

```bash
mailcli accounts list --json
mailcli mailboxes list --account ACCOUNT_REF --json
mailcli mailboxes resolve --account ACCOUNT_REF --path Gesendet --json
mailcli mailboxes resolve --account ACCOUNT_REF --path Projects --path 2026 --json
```

`accounts list` reports each account's sender identities from a bounded Sent-history scan with explicit coverage evidence, and `direct_ops_supported` tells upfront whether sending and IMAP mutations can reach the provider. Mailbox paths are account-relative and exact, so localized folders such as `Gesendet` resolve without guessing, and Gmail labels stay distinct from folders.

### List, filter, and search

```bash
mailcli messages list --json
mailcli messages list --mailbox inbox --account ACCOUNT_REF --limit 50 --json
mailcli messages filter --read false --json
mailcli messages filter --mailbox MAILBOX_REF --read false --attachment true --json
mailcli messages search --sender example.com --after 2026-01-01 --json
mailcli messages search --query "invoice tracking number" --json
mailcli messages search --query "invoice tracking number" --exact-count --max-messages 50000 --json
mailcli messages list --fields sender,subject,date_received --json
```

`messages list` without `--mailbox` pages the unified inbox across active accounts, newest first. `--mailbox` accepts a ref, a role (`inbox`, `sent`, `drafts`, `trash`, `junk`, `archive`), or an exact path; an ambiguous selection returns candidate refs instead of guessing. `messages filter` and `messages search` take the same selectors; without `--account` a role covers the matching mailbox of every account. All list commands default to 20 items and accept `--limit` values from 1 through 200; follow `data.page.next_cursor` until it is absent. `--fields` returns `ref` plus only the named summary fields to save tokens (add `mailbox_ref` or `account` when needed).

Body search scans local `.emlx` sources on demand within message and byte limits and keeps attachment names searchable. Every search page reports `data.page.coverage`: scanned messages and bytes, partial or missing sources, and whether the candidate count is exact. `sources_complete` separately states whether every processed candidate on that page had conclusive source or catalog evidence, including MIME parsing. Claim complete coverage only after a terminal `complete:true` page and `sources_complete:true` on every page of the same scan. Following `next_cursor` continues that chain; restart or a changed query/index revision starts a new chain. Consistency remains `best_effort`. If Mail's index changes between pages, the cursor fails with `search_cursor_stale` instead of silently skipping mail.

### Check replies to sent mail

```bash
mailcli messages search --after 2026-09-01 --with-threading --with-excerpt --json
mailcli messages search --after 2026-09-01 --with-threading --with-excerpt --cursor NEXT_CURSOR --json
mailcli messages get --ref MESSAGE_REF --fields summary,excerpt --json
```

`--with-threading` adds `in_reply_to`, `references`, and the parsed sender from the bounded header block; `--with-excerpt` adds a short text preview that skips quoted lines and signatures. Match the sent Message-ID against both `in_reply_to` and `references`; the sender domain is only a candidate. Empty or false values mean unknown, never proven absence. These reads never change mail.

### Read messages and attachments

```bash
mailcli messages get --ref MESSAGE_REF --json
mailcli messages get --ref MESSAGE_REF --view plain --json
mailcli messages get --ref MESSAGE_REF --view full --export /absolute/new/path/message.txt --json
mailcli messages raw --ref MESSAGE_REF --export /absolute/new/path/message.eml --json
mailcli messages thread --ref MESSAGE_REF --json
mailcli messages new --json
mailcli messages get --ref SERVER_REF --view plain --json
mailcli attachments list --ref MESSAGE_REF --json
mailcli attachments save --ref MESSAGE_REF --attachment ATTACHMENT_ID --output /absolute/new/file.pdf --json
```

`messages get` defaults to metadata read from the header block only (summary, recipients, reply address); `--view plain` adds the normalized body with attachments and completeness evidence, and `--view full` adds headers. `--links host` (or `none`) shortens the long tracking URLs that dominate marketing mail to `<host>`; exports stay complete. `--max-bytes` defaults to 1 MiB (up to 64 MiB); larger JSON fails with `output_too_large` and the exact required size instead of truncating. `--export` writes complete content to a new mode-0600 file and returns its size and SHA-256 instead of embedding it. A message that is not fully downloaded is completed with one targeted IMAP FETCH; if that fails, the local content is returned with `content_complete:false` and a hydration diagnostic. Attachment saves write the decoded part to a new absolute path and never overwrite a file. `messages thread` pages a conversation around the given message in both directions.

`messages new` reports `scanned_messages` and `window_limited` per mailbox; `new_count` covers only the newest scanned window, at most 100 messages. `--require-complete` returns exit 3 with the normal `ok:true` result when account/mailbox comparison is incomplete; without it, partial results exit 0. A bounded window alone is not incomplete coverage. Resolve reported failures and mailbox reasons before relying on completeness, even when new rows were found.

### Create and review a draft

Local structured drafts are the review boundary; creating or editing one never sends mail.

```bash
printf '%s' '{
  "from": "me@example.com",
  "to": [{"name": "Recipient", "address": "recipient@example.com"}],
  "cc": [],
  "bcc": [],
  "subject": "Project update",
  "body": "Hello,\n\nHere is the update.\n\nBest regards\n",
  "attachments": ["/absolute/path/report.pdf"]
}' | mailcli drafts create --input - --json

mailcli drafts create --to "Ann <ann@example.com>" --subject "Update" \
  --body-file /absolute/path/message.md --format markdown --attach /absolute/path/report.pdf --json
mailcli drafts inspect --ref DRAFT_REF --view full --json
mailcli drafts preview --ref DRAFT_REF --preview-format plain
mailcli drafts update --ref DRAFT_REF --expected-revision REVIEWED_REVISION --body-file /absolute/path/v2.md --json
mailcli drafts list --json
```

Every draft carries an opaque `revision` that covers recipients, subject, body, and each attachment's size and SHA-256. Review the full draft, keep `data.draft.revision`, and pass it to `drafts update` and `drafts send`; any change to the sendable content invalidates it and returns `draft_revision_conflict` instead of sending something unreviewed. Markdown is rendered with Goldmark; HTML keeps a strict allowlist of semantic elements and absolute links, removes scripts, styles, and remote resources, and reports what it removed as value-free `content_diagnostics`. Drafts hold at most 200 recipients, 100 attachments, and 512 MiB of attachment bytes.

### Send a reviewed draft

```bash
mailcli drafts send --ref DRAFT_REF --expected-revision REVIEWED_REVISION --confirm --json
mailcli drafts reconcile --ref DRAFT_REF --json
```

On macOS, `mailcli send setup --from me@example.com` prompts for an app-specific password without echo and stores it in the Keychain. Without `--account` it binds the unique Mail account for that sender and stops before prompting if there is no unique match. Aliases and non-Gmail/iCloud domains use `--account ACCOUNT_REF` with explicit, validated SMTP and IMAP hosts. On Linux, [configure the account](docs/documentation.md#linux-account-setup) with its endpoints and a supported credential store.

Both platforms compose and retain the exact message bytes in a private recovery spool, submit over SMTP and append a copy to Sent over IMAP. macOS uses STARTTLS for submission. Linux uses the TLS mode saved for the endpoint.

| Outcome | Meaning |
|---|---|
| `sent` | The SMTP server accepted the message and the exact copy is in Sent; recipient delivery is not claimed. |
| `sent_mirror_pending` | SMTP accepted, the Sent copy is unresolved; `drafts reconcile` finishes it from the retained bytes and never resends. |
| `outcome_unknown` | The run stopped before a provable boundary; the retained claim blocks any resend until reconciliation checks Sent. |
| `smtp_rejected` | The server rejected the message with its full reply; nothing was sent. |

### Hand a draft to Mail.app

```bash
mailcli drafts handoff --ref DRAFT_REF --json
mailcli drafts handoff-reconcile --ref DRAFT_REF --attempt ATTEMPT_ID --outcome opened --confirm --json
```

`drafts handoff` opens the reviewed new draft in a visible Mail.app compose window through the macOS sharing service and never sends. If the outcome after dispatch is uncertain, inspect Mail.app and record what you saw with `drafts handoff-reconcile`.

### Reply, forward, and organize

```bash
printf '%s' '{"body":"Thanks, I will review this.\n"}' | mailcli messages reply --ref MESSAGE_REF --input - --all --json
printf '%s' '{"to":[{"address":"recipient@example.com"}],"body":"For your review.\n"}' | mailcli messages forward --ref MESSAGE_REF --input - --json
mailcli messages mark --ref MESSAGE_REF --read true --flagged false --json
mailcli messages move --ref MESSAGE_REF --mailbox DESTINATION_MAILBOX_REF --json
mailcli messages copy --ref MESSAGE_REF --mailbox DESTINATION_MAILBOX_REF --json
mailcli messages delete --ref MESSAGE_REF --confirm --json
mailcli sync --check --require-complete --account ACCOUNT_REF --json
```

Replies and forwards become local review drafts with correct recipients and `In-Reply-To`/`References` threading. Mark, move, copy, and delete run over IMAP and return `server_truth` evidence of the flags or phases that were actually proven. Marking, moving, or deleting a draft message needs `--allow-draft`, and deletion always needs `--confirm`. IMAP changes reach the local store after Mail.app's next sync; `sync --check` compares server and local counts per mailbox and exits 3 with `--require-complete` when coverage is incomplete.

### Batch

```bash
printf '%s' '{"operation":"read","items":[{"id":"a","ref":"MESSAGE_REF"},{"id":"b","ref":"OTHER_MESSAGE_REF","view":"plain"}]}' \
  | mailcli batch --input - --json
```

`batch` runs up to 100 read, attachment-save, mark, move, copy, or delete items in one invocation with ordered per-item results. Duplicate targets are rejected before anything runs, delete batches need `--confirm`, and failed items are marked `retryable` only when replay is proven safe.

## Limitations

### macOS

- The macOS backend requires Apple silicon. New Mail store layouts can need an adapter update.
- Direct sending and IMAP mutations default to Gmail and iCloud. Other providers need explicit SMTP and IMAP endpoints. This backend authenticates with app-specific passwords.
- IMAP for direct mutations and Sent copies uses implicit TLS, typically on port 993. SMTP submission uses STARTTLS.
- Scripted Mail compose stays disabled because Mail 16 loses reviewed content; visible handoff supports new drafts with To recipients only and needs Mail.app as the default email application.
- Local lists and searches show new mail after Mail.app updates its store; `messages new` is an opt-in view of the newest 100 server messages, not a full remote inbox search.
- Body search is bounded work over local sources, not an instant index; narrow account, mailbox, sender, date, or subject for large stores.

### Linux

- The native mirror release targets Linux amd64 and arm64. OAuth authorization needs a local `oauth-registrations.json` registration or a build with a qualified Google or Microsoft registration.
- IMAP and SMTP use the verified TLS mode configured for each endpoint. Sync and search report the recorded local inventory and source coverage.

SMTP acceptance, recipient delivery and conversation grouping are separate observations on both platforms.

## Local state and removal

On macOS, MailCLI uses the following paths and Keychain service.

| Location | Content | Removal |
|---|---|---|
| `~/Library/Application Support/MailCLI` | review drafts, send claims and receipts, recovery spools, account bindings, locks | Delete the folder; deleting its `drafts` folder discards unsent review drafts |
| `~/Library/Caches/MailCLI/excerpts` | 30-day cache of IMAP excerpt text | Delete the folder; safe at any time |
| Keychain service `mailcli-smtp` | app-specific passwords | `mailcli send setup --account ACCOUNT_REF --from ADDRESS --remove` for each account, or delete the items in Keychain Access |
| `~/.local/bin/mailcli` and `~/.agents/skills/mailcli` | binary, skill and any skill link such as `~/.claude/skills/mailcli` | Delete the binary, the skill directory and the link |

Linux stores configuration, data, state and cache under its [XDG roots](docs/documentation.md#linux-mail-storage). The executable and optional skill can be removed independently of those roots. Before removing account data or credentials, follow the [Linux backup and recovery guide](docs/documentation.md#linux-backup-and-recovery).

## JSON contract

Every data-bearing command returns the same envelope:

```json
{"schema_version": 1, "ok": true, "command": "accounts.list", "data": {"accounts": [], "complete": true}, "error": null}
```

A failure keeps any retained evidence in `data` and adds typed guidance plus one recommended next step:

```json
{
  "schema_version": 1, "ok": false, "command": "messages.get",
  "data": {"projection": {"view": "metadata", "fields": []}},
  "error": {
    "code": "mail_store_unavailable",
    "message": "cannot read ~/Library/Mail; grant Full Disk Access to the agent host",
    "guidance": {"phase": "read", "effect_certainty": "none", "retryability": "user_input_required",
                 "replay_allowed": false, "recovery": {"action": "correct"}}
  },
  "next": {"do": "ask_user", "why": "Ask the user to grant Full Disk Access to the calling app, or open Mail.app once, then retry."}
}
```

`next.do` is one of `retry`, `fix_input`, `check_state`, `ask_user`, or `stop`; a completed, partial, or unknown effect always means `check_state`, never a blind replay. Exit `0` means success, `1` a runtime or operation failure, `2` an invalid invocation or input, and `3` an incomplete `sync --check --require-complete` or `messages new --require-complete` with normal `ok:true` evidence. References and cursors are opaque and bound to the current Mail store; resolve a fresh reference after moving, copying, deleting, or synchronizing a message. The [output contract](docs/documentation.md#output-contract) and [errors and recovery](docs/documentation.md#errors-and-recovery) have the full rules.

## Agent skill

The [macOS skill](skills/mailcli/SKILL.md) covers Apple Mail and Keychain workflows. The [Linux skill](skills/mailcli-linux/SKILL.md) covers the standalone mirror, account setup and reviewed SMTP sending. Both route intents through scoped capabilities and use `next.do` for recovery. The installers use `~/.agents/skills/mailcli` for the matching platform package. Set `MAILCLI_SKILL_DESTINATION` to choose a different private path.

| Local host | Personal skill location | Setup |
|---|---|---|
| [Codex](https://learn.chatgpt.com/docs/build-skills) | `~/.agents/skills/mailcli` | Default installation |
| [Claude Code](https://code.claude.com/docs/en/skills) | `~/.claude/skills/mailcli` | Link to the default installation once |

Create the Claude Code link only when that entry does not exist yet:

```bash
test -f "$HOME/.agents/skills/mailcli/SKILL.md" &&
  mkdir -p "$HOME/.claude/skills" &&
  test ! -e "$HOME/.claude/skills/mailcli" &&
  test ! -L "$HOME/.claude/skills/mailcli" &&
  ln -s "$HOME/.agents/skills/mailcli" "$HOME/.claude/skills/mailcli"
```

The link follows `mailcli update` automatically. `scripts/tests/report-skill-drift.sh --repository PATH --installed PATH` compares an installation read-only; for a Claude Code link, compare the canonical target directory.

## Safety model

| Guarantee | Mechanism |
|---|---|
| Private credential entry | macOS uses the `mailcli-smtp` Keychain service. Linux uses Secret Service or an encrypted vault. Credential input uses a protected prompt or the documented Linux descriptor. |
| Read-only access to Apple's database | On macOS, the Envelope Index is opened read-only and unsupported store layouts fail closed. |
| Platform-owned local data | Apple Mail owns the macOS corpus and index. The Linux executable maintains its own SQLite and FTS5 mirror. |
| No send of unreviewed content | `drafts send` needs the reviewed `revision` and `--confirm`; any change to recipients, subject, body or attachments invalidates the revision. Authorization by the user is a rule of the agent skill, not enforced by the CLI |
| Send replay blocked | Durable send claims block replay until the real outcome is observed |
| COPY destination guard | Exact Message-ID checks under the per-account lock prevent another COPY for an observed matching destination; uncertain effects require observation |
| No Mail.app lifecycle control | MailCLI binds to the exact running Mail process and never launches, quits, or restarts it |
| No phantom compose objects | Scripted compose is disabled; visible handoff opens a window and never sends |
| No overwrite or path substitution | Exports and attachment saves need a new absolute path; store files reject symlinks and replaced identities |
| No silent truncation or incompleteness | Oversized output fails with exact sizes, and every search page and message read reports completeness |

On macOS, state lives under `~/Library/Application Support/MailCLI` with modes `0700`/`0600`. On Linux it uses owner-private XDG paths. Both preserve recovery evidence through uncertain effects. Each accepted-message recovery spool is bounded to 1 GiB and removed after durable send evidence.

## Development

```bash
./scripts/build/build.sh
./scripts/tests/test.sh
./scripts/tests/test.sh --full
./scripts/tests/test-release.sh
./scripts/tests/run-race-tests.sh
./scripts/benchmarks/run-performance-evidence.sh
MAILCLI_LIVE_TESTS=1 ./scripts/tests/test.sh --full-checks
```

`test.sh` checks only the staged change: formatting, lint, the changed packages with their reverse dependencies, and the affected documentation and shell checks. `--full` runs the complete non-live suite with coverage, lint, `govulncheck`, and the isolated release, install, and skill gates; it never touches your Mail store, Keychain, or installed skill. Live Mail, Keychain, and responsiveness checks are opt-in through environment flags, and the race detector runs only manually. `test-release.sh` builds, signs, packages, installs, and rolls back a release in a temporary directory without publishing anything. The benchmark runner uses generated fixtures and loopback servers only. See [development](docs/documentation.md#development).

The [native Linux workflow](.github/workflows/linux-platform.yml) uses Ubuntu AMD64 and ARM64 runners. It exercises standalone account and mail behavior, keyring fixtures, and signed static packages. The test-only producer and integration dependencies are separate from the installed binary's runtime requirements.

Run `./cleanup.sh` after an iteration to remove generated checkout artifacts: `bin/`, `dist/`, `graphify-out/`, `.coverage/`, and root-level `coverage*.out`, `*.test`, `*.prof`, `*.pprof`, `*.trace` files. It lists every removed file and directory, and reports allocated repository size before/after, each removed target's size and net space reclaimed. Cleanup validates every target before deleting anything and refuses tracked content, symlinks and active writer leases. These output locations are disposable: untracked contents are removed, so keep irreplaceable files elsewhere.

## License

MailCLI is available under the [MIT License](LICENSE). Copyright 2026 Christopher Schulze.
