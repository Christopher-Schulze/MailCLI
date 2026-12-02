# Local and server reads

Start with `accounts list --json`. Use `mailboxes list --offline` or exact path segments with `mailboxes resolve` to choose a mailbox. `messages list --offline` reads the remembered inbox inventory. Add `--account REF` or a resolved `--mailbox` to narrow it.

On an empty page, inspect `reason` and `suggested_command` in the coverage object. A verified empty inventory needs no action. Treat `attachment_count` as exact only when `attachment_count_state` is `verified`, including in field-selected output.

A list page's `local_coverage` describes its scoped inventories and the oldest local observation. It survives field selection. For a stale, partial or unobserved scope report the available evidence and age. An online comparison uses `sync --check`. Search and filter have separate `coverage.complete` and `coverage.sources_complete` fields. Continue with the same filters and the emitted cursor. Retain evidence of holes and restarting a stale cursor.

Use the exact `msg_` ref for message, thread, flag, raw and attachment commands. Check view and field options in capabilities before requesting content. For `messages thread` use the emitted previous and next cursors. A missing source can leave valid metadata. Use `--offline` to keep the operation local, and report `offline_source_unavailable` when the bytes are absent.

`messages new` uses IMAP to observe candidate messages and returns scoped `srv_` refs. An allowed online read can hydrate an exact server message before sync. A verified local source can later supply the same message and its `local_ref`. Store, account, endpoint, epoch and mailbox generation must still agree. Obtain a fresh ref after a binding or epoch change. A server ref can support a reply when its source headers are available, and a mutation when the current mirror and authenticated target agree.

Stream or export exact RFC bytes with `messages raw`. For an attachment use `attachments list` before `attachments save`. Use a new authorized output path and verify the effective path, byte count and digest.

Run `mailcli attachments list --ref MESSAGE_REF --json`, then `mailcli attachments save --ref MESSAGE_REF --attachment ATTACHMENT_ID --output /absolute/new/file --json`. Verify `data.saved_attachment.path`, `size` and `sha256`. Add `--offline` to both commands to require a local source.
