# Output and recovery details

Human output sanitizes control characters; JSON keeps decoded values. Exports go to new absolute 0600 files, created exclusively and verified for size and SHA-256; raw exports are the exact MIME. `raw_source_invalid_utf8` means export with `messages raw --ref REF --export /absolute/new/path --json`; never transcode raw bytes. After a completed export an output or cleanup error keeps `content_export`: verify it and never replay; inspect an unknown filesystem effect.

## Batch input

`mailcli batch --input - --json` takes one exact-schema object of at most 16 MiB with `msg_` or `srv_` refs and unique IDs; a change that names one message by both refs is rejected. Duplicate, aliased, unknown or trailing keys fail before dispatch. Move and copy need a mailbox ref, move and delete accept `allow_draft_mutation`, and only delete accepts and requires `--confirm`. Results keep their order and effects, and a successful or uncertain write is never replayed.

Reads default metadata. An item's `view` or `fields` overrides the read-only `defaults.view` or `defaults.fields`, never both. Output obeys `--max-bytes`; an overflow reports `data.required_bytes`, `data.limit_bytes` and `data.measured` (`exact` or `lower_bound`), stops read admission, keeps completed outcomes, marks unstarted items `skipped_budget`, and keeps the first 10 item IDs and states; correct selectors or budget before any replay. Mutation effects stay and get `replay_allowed:false`.

```bash
printf '%s' '{"operation":"read","items":[{"id":"meta","ref":"REF"},{"id":"body","ref":"REF","view":"plain"}]}' | mailcli batch --input - --json
```

A partial batch returns `ok:false`, `batch_partial` and exit 1. Inspect every item and its `message_state`, `delete_result` or `saved_attachment`, not only the exit status. Follow each item's `error.guidance.recovery`, resubmit only items with `retryable:true`, and after a cancellation by the user only when the user asks for it.

## Recovery details

`error.unclaimed_spool` proves that nothing was submitted and no claim exists. Inspect the draft, and clean up the reported object only with a free lock, no claim and unchanged metadata; for a symlink unlink the link, never the target. Reporting deletes nothing. An accepted-send spool is retained and reconciled, never deleted or resubmitted.

Retry an attachment save only when its output is absent and the error is a typed transient; obey `next.do` and never restart a canceled save automatically. TLS, input, missing, ambiguous or undownloaded errors need correction, and integrity, resource or unknown errors need inspection. A published complete, partial or unknown result forbids replay: keep `saved_attachment` and the item guidance.

Never edit tokens; resolve ambiguity uniquely. A UID or Message-ID needs a verified mapping and UIDVALIDITY.

For a corrupt access gate ask the user to quit Mail, retry the stopped operation (a verified cleanup returns `mail_not_running` without dispatch), then ask them to reopen Mail and retry. A running Mail or a failed lookup preserves the corruption. For an unsafe gate inspect owner, type, link count and identity, and keep the inode. Never delete or replace `mail-access.lock` or expire its ownership by age.

`confirmation_required`: ask the user before adding `--confirm`. Effects, uncertainty and acceptance outrank cleanup and rejection; never invent args or replay an accepted or uncertain write.

A resource overflow reports `error.limit{name,value}` and `observed_at_least`; never replay unchanged. Reads may retry after `NO [UNAVAILABLE]`, never automatically after `BAD`.

Follow `recovery.instruction` and never disable TLS verification; retry a FETCH only for a network or truncation cause. For an ambiguous mutation mailbox fix the colliding server names or special-use assignments, refresh the listing, and proceed only when it is unique.

For a read overflow raise the budget, narrow fields or export. A busy draft: inspect, never replay; the emitted command needs a ref (state metadata, conflicts/completed full). A stale search: drop the cursor; after an index change retry with the same filters. A stale binding needs `accounts list` and setup.
