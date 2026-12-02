# MailCLI

[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)
[![macOS](https://img.shields.io/badge/macOS-Apple%20silicon-000000?logo=apple)](#install-for-macos)
[![Linux](https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-354052?logo=linux&logoColor=white)](#install-for-linux)
[![License](https://img.shields.io/badge/license-MIT-2ea44f)](LICENSE)
[![Documentation](https://img.shields.io/badge/Documentation-0969da)](docs/documentation.md)

Search your mail, save attachments, and review replies before sending them. Use MailCLI from your terminal or with a coding agent. On macOS, it reads mail already downloaded by Apple Mail. On Linux, it syncs directly with your IMAP server and keeps a local copy for offline access.

**[Read the full documentation](docs/documentation.md)**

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

[macOS installer details](docs/documentation.md#installer) · [Linux install options](docs/documentation.md#linux-installation-and-updates)

### Build from source

Use the Go version in [go.mod](go.mod). Install the Xcode Command Line Tools on macOS or a native C compiler on Linux.

```bash
git clone https://github.com/Christopher-Schulze/MailCLI.git
cd MailCLI
./scripts/build/install-local.sh
```

The installers include the agent skill by default. Linux also supports a CLI-only install with `--no-skill`. Add `~/.local/bin` to your `PATH` if needed. Run `mailcli update --check` to check for an update or `mailcli update` to install it. [Install options and updates](docs/documentation.md#install-and-update)

## First run

**macOS.** Run `mailcli doctor --json`. If you haven't set up Apple Mail yet, add your account there and let it download your mail. If the check reports missing Full Disk Access, grant it to the terminal or app that runs MailCLI, then rerun the check. For sending and mailbox changes, run `mailcli send setup --from you@example.com` with your own address. [macOS setup and permissions](docs/documentation.md#setup)

**Linux.** From a terminal, run the two commands below to connect your account and download mail. MailCLI uses the desktop Secret Service for credentials when available. Otherwise, setup offers a local encrypted vault. You can also use MailCLI on a server without a desktop mail client. [Linux account setup](docs/documentation.md#linux-account-setup)

```sh
mailcli accounts setup
mailcli sync
```

## Using MailCLI

Search for an invoice and show up to five matches.

```sh
mailcli messages search --query "invoice" --limit 5
```

- **Read and organize.** Open a conversation, save its attachments, or mark, move, and copy messages across folders.
- **Compose and review.** Reply, reply all, or forward with attachments. Write in plain text, Markdown, or HTML and use a signature for each sender.
- **Send the reviewed version.** Creating or editing a draft never sends mail. Preview it first. Sending requires the reviewed revision and explicit confirmation. If the server accepts the message but the Sent copy is interrupted, `mailcli drafts reconcile` can finish the copy without sending again.

[Reading and search](docs/documentation.md#reading-and-search) · [Drafts and signatures](docs/documentation.md#drafts-and-composition) · [Sending](docs/documentation.md#sending)

## Agent skill

The installer puts the skill for your platform in `~/.agents/skills/mailcli`. Start a new agent session so your host can discover it. Agents can request JSON with `--json` and look up a command with `mailcli capabilities --for messages.search --json`. [Skill setup for your agent](docs/documentation.md#agent-skill) · [Capability discovery](docs/documentation.md#capability-discovery)

## Architecture

```mermaid
flowchart LR
    CLI["MailCLI<br/>Terminal or agent"]

    subgraph Mac["macOS"]
        Store["Read-only Mail<br/>store adapter"]
        Store -->|"List and search"| Index["Envelope Index"]
        Store -->|"Read originals"| EMLX[".emlx message files"]
        Events["Gated Apple Events"] -->|"Sync or query"| Mail["Running Mail.app"]
        Handoff["AppKit sharing service"] -->|"Hand off draft"| Window["Visible compose window"]
        Fetch["Fetch a missing body<br/>or attachment"]
    end
    CLI --> Store
    CLI --> Events
    CLI --> Handoff
    CLI --> Fetch

    subgraph Linux["Linux · Local IMAP mirror"]
        Sync["IMAP sync<br/>One pass or watch"] --> Mirror["Local mirror"]
        Mirror --> DB["SQLite catalog<br/>and FTS5 search index"]
        Mirror --> Objects["Original messages with attachments<br/>stored by SHA-256"]
    end
    CLI --> Sync
    CLI -->|"Read offline"| Mirror

    subgraph Shared["Both platforms"]
        Draft["Local draft<br/>and reviewed revision"]
        Check["Check for new mail<br/>or compare mailboxes"]
    end
    subgraph Provider["Your mail provider (cloud)"]
        IMAP["IMAP server"]
        SMTP["SMTP server"]
    end
    Fetch -->|"Fetch original"| IMAP
    Sync -->|"Fetch headers<br/>and originals"| IMAP
    CLI --> Check
    Check -->|"messages new / sync --check"| IMAP
    CLI --> Draft
    Draft -->|"Confirm and send"| SMTP
    Draft -->|"Check or file<br/>Sent copy"| IMAP
    CLI -->|"Mark, move,<br/>copy, delete"| IMAP
```

On macOS, direct reads and mutations add no work to the Mail.app process. The bounded integrations with Mail.app cover sync, fallback listing, live diagnostics, and visible draft handoff. If a body or attachment is missing locally, MailCLI can fetch it directly over IMAP. `sync --check` also queries IMAP directly. The Keychain holds the credentials for server access.

On Linux, sync downloads mail from IMAP in batches and saves its progress. Messages with identical original bytes can share one file within an account. Offline reads use the local mirror. `sync --watch` keeps it current while the command runs. Secret Service or the encrypted vault holds the credentials.

On either platform, SMTP submits the reviewed message. MailCLI checks the Sent folder over IMAP and appends a copy if needed. If that step is interrupted, `drafts reconcile` can finish it without another SMTP submission. [Architecture and data flow](docs/documentation.md#architecture)

## Compatibility

- **macOS:** Apple silicon and a supported Apple Mail store. Local search sees new mail after Apple Mail downloads it. [Supported Mail stores](docs/documentation.md#store-access)
- **Linux:** AMD64 and ARM64. Offline reads cover messages and attachments already synced to the machine. [Offline reading](docs/documentation.md#linux-offline-reading)
- **Providers:** Reading from the server uses IMAP and sending uses SMTP. Direct server operations require credentials and protocols allowed by your provider. [Providers and authentication](docs/documentation.md#providers-and-authentication)

## License

MailCLI is available under the [MIT License](LICENSE). Copyright 2026 Christopher Schulze.
