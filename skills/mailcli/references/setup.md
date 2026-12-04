# Installation, setup, and diagnostics

The GitHub installer installs binary and skill together and changes no Mail accounts or permissions.

Run `mailcli doctor --json` first and follow its `next`. `mail_store_not_initialized` means the user must open Mail.app, configure the account and let its initial download finish; never create Apple's store. For access failures, request Full Disk Access for the actual calling app in System Settings > Privacy & Security > Full Disk Access. Rerun doctor only after the user reports the step done, then run `mailcli accounts list --json`; ask which account to use when intent is ambiguous. Working installations need no setup rerun. Configure credentials only when a requested direct operation needs them.

Obey conditional dependencies; an empty list means none. Rerun `mailcli doctor --json` after a store, permission, schema, account or read failure. Never cache `doctor --live`; run it before Apple Events or a read fallback, with Mail running and Automation permission granted. Store reads need Full Disk Access and no Automation; direct send needs neither Mail nor Full Disk Access.

Codex ~/.agents/skills/mailcli; Claude Code ~/.claude/skills/mailcli can link verified default. Create only if absent; inspect existing/dangling entries. Links follow updates; copies use original installer/same MAILCLI_SKILL_DESTINATION, ignored by self-update. Other hosts/cloud: documented paths.

Gmail/iCloud: `mailcli send setup --from ALIAS [--account REF] --json`; without REF it binds the one account owning ALIAS (store read) or fails before the prompt, and doctor `send-bindings` warn lists unbound accounts with their command. Other domains add account + SMTP/IMAP host/port; --credential-account LOGIN selects login. Resolve account/alias via accounts list, obey schema; validate public endpoints before password entry. Never guess hosts; never ask the user to paste account passwords in chat.

The first Keychain read of each installed binary (again after `mailcli update` or a rebuild) shows a macOS prompt. One step per status:

| Status | Next step |
| --- | --- |
| stderr `mailcli: waiting for macOS Keychain approval ...` | Ask the user to approve with Always Allow; start no other command meanwhile. |
| Success | Approval holds until the next update or rebuild; no re-check. |
| `operation_canceled` (Ctrl-C) | Stop; rerun only on the user's request. |
| `operation_timeout` | Ask the user to approve, then rerun the same command once. |

Neither failure has a transport effect.

App passwords (no OAuth) need two-factor auth; Google policy may disallow them.

Keychain success invalidates caches. partial_effects: keychain_store:complete, binding_publish:none/unknown/complete, optional lock_release:failed. Unverified rename sync/identity=unknown; lock failure cannot undo complete. account_binding_changed: unpublished binding, inspect accounts list/decide; no auto-retry/credential rollback. Explicit flags win, implicit fields locked; validation/Keychain failure=no effect.

Never unlink binding locks.

`mailcli update --check --json` is read-only (`update_available`). A user-requested `mailcli update --json` verifies the signed binary and skill; afterwards reload the contract ([entry](../SKILL.md)).

Human text output: `MAILCLI_OUTPUT=human mailcli update`.

Failed install: inspect update_result path/latest_version/updated/failed_phase; complete only with verified installed-version, otherwise unknown. Read version --json, no rerun/assumed rollback.

Persistent lock ~/Library/Application Support/MailCLI/update.lock: Direct wait <=30 s; updater deadline/child ownership. Never unlink/steal/age-expire; retain refused recovery/artifacts, cancel whole process group.
