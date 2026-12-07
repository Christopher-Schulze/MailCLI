# Local drafts and reviewed revisions

Review a local create or update before any authorized send or destruction.

Run `mailcli messages reply --ref MESSAGE_REF --body 'Reply text' --attach /absolute/saved/file --json`. On full inspect match `data.draft.attachments[].path`, `size` and `sha256` to the export. Managed copies may have a separate display `filename`.

A draft ref is given as `--ref` or as a positional REF; when several are supplied they must all match. Open and adopt take store refs, every other command takes local refs, and scripts and recovery commands use `--ref`.

Reply and forward infer `from` from one own To/CC match or the source account's sole identity; ambiguous To/CC leaves it open, and an explicit sender, even empty, wins. Name a sender only from user intent. Reply-all drops own identities from automatic CC; malformed source To/CC fails reply-all with `invalid_message_source`, while ordinary reply and explicit CC still work. Resolve `send_blockers` (`from_missing`, `recipients_missing`); an empty list does not mean sendable.

- A preview never truncates. When a view overflows, run `drafts preview --ref REF --preview-format VIEW --export /absolute/new/path --json`.
- Review rich-draft loss diagnostics and sanitization; a rejected or canceled render is not saved.
- A list cursor survives draft changes; a replaced draft directory fails it (`invalid_cursor`): restart. An overflow's recovery halves the limit; at limit 1 correct the request. Inspect `state_error`. A list page revision is never a review revision.
- Editing is human-only. Agents run `drafts update --ref REF --expected-revision REV --input - --json`. After a failed, canceled or invalid edit, `error.draft_editor` keeps the candidate, revision, exit code and signal: read the current draft and the candidate, merge explicitly, and send a newly reviewed update, never a blind replay.
- JSON input is one object of at most 16 MiB, encoded as valid UTF-8 with paired Unicode surrogate escapes. Invalid encoding, duplicate, aliased, unknown or trailing keys fail before any effect, and rejected input is never guessed. An omitted patch field keeps its value and an empty one clears it, so `attachments:[]` clears all attachments (given as path strings). A changed `body_format` needs a `body`.
- Review the complete `--view full` result or run `drafts inspect --ref REF --view full --json`; metadata, list and truncated output are not a review. Pass `data.draft.revision` (for a preview `data.draft_preview.revision`) as `--expected-revision`, never inside editable JSON. Changes to account, recipients, subject, body, threading or an attachment's path, size or hash invalidate the revision; timestamps do not.
- On a conflict read the full current draft and the candidate, merge, and update with the reviewed revision and `--input CANDIDATE_PATH`, never with the revision from the error. Claims and receipts must match `draft_revision`; a legacy draft with an unavailable revision allows inspect and reconcile only.
- Open hydrates a store ref without an editor; a local `draft_*` ref uses inspect or preview. Close editors before mark, move or delete, which need `--allow-draft`, and delete also `--confirm`.
- Adopt copies a store draft to a local `draft_*` with managed attachments, leaving the original untouched. Recipientless drafts can be adopted but not sent. For incomplete sources open the Mail draft first. After publication/staging failure do not replay: list/inspect the new ref and keep staging.
- After a completed overflow keep the ref and revision, inspect, and never repeat the mutation. After a broken stdout inspect the state before any retry.
- `drafts prune` dry-runs stale never-sent drafts, expired receipts and orphans; `--confirm` cleans up. Partial failure keeps completed work; busy drafts skip; `draft_lock_unsafe` or changed identity is terminal.
- Signatures (`signatures.*`) apply once at create/reply/forward unless `--no-signature`/`no_signature`; snapshots stay frozen (`drafts.update --apply-signature|--remove-signature` changes them).
- `messages forward` takes `--include-original` (quote before the signature, no `Bcc`) and `--include-attachments` (owned copies after `--attach`), or exclusively `--as-attachment` (the exact raw `.eml`). Use `--body ''` for no preface. Incomplete or offline sources fail without a draft.
