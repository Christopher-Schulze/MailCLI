# MailCLI

[![Go 1.27](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://github.com/Christopher-Schulze/MailCLI/blob/main/go.mod)
[![macOS](https://img.shields.io/badge/macOS-Apple%20silicon-000000?logo=apple)](#install-for-macos)
[![Linux](https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-354052?logo=linux&logoColor=white)](#install-for-linux)
[![License](https://img.shields.io/badge/license-MIT-2ea44f)](LICENSE)
[![Documentation](https://img.shields.io/badge/Documentation-0969da)](docs/documentation.md)

Search your mail, save attachments, and review replies before sending them. Use MailCLI from your terminal or with a coding agent. On macOS, it reads mail already downloaded by Apple Mail. On Linux, it syncs directly with your IMAP server and keeps a local copy for offline access.

**[Read the full documentation](docs/documentation.md)**

## Install

### Install for macOS

```bash
/bin/bash -o pipefail -c 'curl -fsSL --proto-redir =https https://raw.githubusercontent.com/Christopher-Schulze/MailCLI/main/scripts/release/install-latest.sh | bash'
```

The first install trusts GitHub over HTTPS. Every later `mailcli update` also verifies the release signature. [Check the signature before the first install](docs/documentation.md#installer)

### Install for Linux

```sh
sh -c 'installer=$(curl -q -fsSL --proto =https --proto-redir =https --max-time 30 --max-filesize 65536 https://raw.githubusercontent.com/Christopher-Schulze/MailCLI/main/scripts/release/verify-install-linux.sh) && sh -c "$installer" mailcli-install --latest'
```

If the signed release has no archive for your CPU, the installer builds that release from source. This needs git, Go and a C compiler, and the release signature doesn't cover the source.

[macOS installer details](docs/documentation.md#installer) · [Linux install options](docs/documentation.md#linux-installation-and-updates)

### Build from source

Use the Go version in [go.mod](https://github.com/Christopher-Schulze/MailCLI/blob/main/go.mod). Install the Xcode Command Line Tools on macOS or a native C compiler on Linux.

```bash
git clone https://github.com/Christopher-Schulze/MailCLI.git
cd MailCLI
./scripts/build/install-local.sh
```

The installers include the agent skill. Add `~/.local/bin` to your `PATH` if needed. Run `mailcli update --check` to check for an update or `mailcli update` to install it. [Install options and updates](docs/documentation.md#install-and-update) · [Uninstall](docs/documentation.md#uninstall)

## First run

For Gmail and iCloud, use an app-specific password, not your normal one. On macOS you need it only for sending, mailbox changes and other direct server access. On Linux you need it for everything.

**macOS.** Run `mailcli doctor --json`. If you haven't set up Apple Mail yet, add your account there and let it download your mail. If the check reports missing Full Disk Access, grant it to the terminal or app that runs MailCLI, then rerun the check. For sending and mailbox changes, run `mailcli send setup --from you@example.com` with your own address. [macOS setup and permissions](docs/documentation.md#setup)

**Linux.** From a terminal, run the two commands below to connect your account and download mail. MailCLI uses the desktop Secret Service for credentials when available. Otherwise, setup offers a local encrypted vault. You can also use MailCLI on a server without a desktop mail client. [Linux account setup](docs/documentation.md#linux-account-setup)

```sh
mailcli accounts setup
mailcli sync
```

For large mailboxes, run `mailcli sync` again to continue where it left off, or let one run keep going with `mailcli sync --max-seconds 300`.

## Using MailCLI

Search for an invoice and show up to five matches.

```sh
mailcli messages search --query "invoice" --limit 5
```

Reply to a message, review the draft and send exactly that version.

```sh
mailcli messages reply REF --body "Thanks, the invoice is paid."
mailcli drafts preview DRAFT
mailcli drafts send DRAFT --expected-revision REVISION --confirm
```

`REF` comes from the search, `DRAFT` from the reply and `REVISION` from the preview. Nothing is sent before the last command.

- **Read and organize.** Open a conversation, save its attachments, or mark, move and copy messages across folders.
- **Compose and review.** Reply, reply all or forward with attachments. Write in plain text, Markdown or HTML and use a signature for each sender.
- **Send the reviewed version.** Creating or editing a draft never sends mail. Preview it first. Sending requires the reviewed revision and explicit confirmation. If the server accepts the message but the Sent copy is interrupted, `mailcli drafts reconcile` can finish the copy without sending again.

[Reading and search](docs/documentation.md#reading-and-search) · [Drafts and signatures](docs/documentation.md#drafts-and-composition) · [Sending](docs/documentation.md#sending)

## Agent skill

The installer puts the skill for your platform in `~/.agents/skills/mailcli`. Start a new agent session so your agent finds it. Agents can request JSON with `--json` and look up a command with `mailcli capabilities --for messages.search --json`. [Skill setup for your agent](docs/documentation.md#agent-skill) · [Capability discovery](docs/documentation.md#capability-discovery)

## Architecture

```mermaid
flowchart LR
    accTitle: How MailCLI accesses mail
    accDescr: macOS reads the Apple Mail store and can open a draft in Mail.app. Linux reads its local mirror. Both connect directly to the provider over IMAP and send reviewed drafts over SMTP.
    subgraph CLI["MailCLI"]
        Mac["macOS"]
        Linux["Linux"]
        Both["Both platforms"]
    end
    subgraph Local["On your computer"]
        Store["Apple Mail store"]
        App["Mail.app"]
        Mirror["Local mail mirror"]
    end
    subgraph Provider["Your mail provider"]
        IMAP["IMAP"]
        SMTP["SMTP"]
    end
    Mac -->|Read and search| Store
    Mac -->|Sync or open a draft| App
    Linux -->|Read and search offline| Mirror
    Linux -->|Sync the mirror| IMAP
    Both -->|"Check and organize mail<br/>Fetch missing content<br/>File Sent copies"| IMAP
    Both -->|Send a reviewed draft| SMTP
```

On macOS, MailCLI reads Apple Mail's local store. It talks to Mail.app only for `sync` without `--check`, `doctor --live`, a fallback listing when the mail store can't be opened, and to open a draft in a compose window. Everything else, including sending, works while Mail.app is closed. On Linux, it reads its own local copy, which `sync` updates. Server checks, mailbox changes and sending go directly to your mail provider. [Architecture and data flow](docs/documentation.md#data-flow)

MailCLI has no telemetry. [Which servers it contacts](docs/documentation.md#network-connections)

## Compatibility

- **macOS:** macOS 15 or later on Apple silicon. Local search sees new mail after Apple Mail downloads it. `mailcli messages new` lists newer mail straight from the server. [Supported Mail stores](docs/documentation.md#store-access)
- **Linux:** AMD64 and ARM64. Offline reads cover messages and attachments already synced to the machine. [Offline reading](docs/documentation.md#linux-offline-reading)
- **Providers:** Reading from the server uses IMAP and sending uses SMTP. Gmail and iCloud work directly. Other domains may need their server settings. Outlook.com and Microsoft 365 need OAuth, which MailCLI supports on Linux with a registered application ID. On macOS you can read these accounts through Apple Mail, but not send from them with MailCLI. [Providers and authentication](docs/documentation.md#providers-and-authentication)

## License

MailCLI is available under the [MIT License](LICENSE). Copyright 2026 Christopher Schulze.
