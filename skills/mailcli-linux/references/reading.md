# Local and server reads

Start with `accounts list --json`. Use `mailboxes list --offline` or exact path segments with `mailboxes resolve` to choose a mailbox. `messages list --offline` reads the remembered inbox inventory. Add `--account REF` or a resolved `--mailbox` to narrow it.

On an empty page, inspect `reason` and `suggested_command` in the coverage object. A verified empty inventory needs no action. Treat `attachment_count` as exact only when `attachment_count_state` is `verified`, including in field-selected output.

A list page's `local_coverage` describes its scoped inventories and the oldest local observation. It survives field selection. For a stale, partial or unobserved scope report the available evidence and age. An online comparison uses `sync --check`. Search and filter have separate `coverage.complete` and `coverage.sources_complete` fields. Continue with the same filters and the emitted cursor. Retain evidence of holes and restarting a stale cursor. Search cost grows with every candidate source it reads: narrow `--mailbox`, `--after`/`--before` (received date) and `--limit` first. `--fields` selects row fields; `--links host` shortens URLs in `messages get`. `--with-threading` adds reply IDs and `--with-excerpt` an excerpt; a nonzero `page.enrichment_missing` counts rows whose `enrichment_error` names the gap.

| Action | Ref | Missing mapping and next step |
| --- | --- | --- |
| `messages get`, `messages raw`, `attachments list/save` | `msg_`, or a current `srv_` from `messages new` | A stale `srv_` fails `stale_reference`: rerun `messages new`. |
| `messages state`, mark, move, copy, delete | `msg_`, or a `srv_` whose store, account, endpoint, epoch and mailbox generation still agree | `stale_reference`: rerun `messages new` or `sync`, then use the fresh ref. |
| `messages thread`, `messages reply`, `messages forward` | `msg_` only | A `srv_` fails `invalid_reference`. Use `summary.local_ref` from `messages new`; when absent, run `sync` and then `messages new` again. |

A missing source can leave valid metadata. Use `--offline` to keep the operation local, and report `offline_source_unavailable` when the bytes are absent.

`messages new` uses IMAP to observe candidate messages and returns scoped `srv_` refs. An allowed online read can hydrate an exact server message before sync. `summary.local_ref` appears once a verified local source holds the same message. Obtain a fresh ref after a binding or epoch change.

Stream or export exact RFC bytes with `messages raw`. Run `mailcli attachments list --ref MESSAGE_REF --json`, then `mailcli attachments save --ref MESSAGE_REF --attachment ATTACHMENT_ID --output /absolute/new/file --json`. Verify `data.saved_attachment.path`, `size` and `sha256`. Add `--offline` to both commands to require a local source.
