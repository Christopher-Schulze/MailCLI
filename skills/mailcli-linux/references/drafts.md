# Local drafts and revisions

Use `drafts create` for a new message, or `messages reply` and `messages forward` for an exact source ref. Verify the sender and required headers. `drafts open` inspects a synchronized source draft. `drafts adopt` creates a separate local review draft and requires complete source evidence. Give the user the new local draft ref.

Use `drafts list` to find a ref, `drafts inspect --ref REF --json` to read its state, and `drafts preview` to verify content, recipients and attachments. `drafts update` requires the current revision and authorized changes. Use `drafts edit` when the user wants an interactive editor. Refresh the preview and collect new approval after each changed revision.

Manage per-sender signatures with `signatures set`, `signatures show` and `signatures remove`. Matching signatures attach once at draft, reply or forward creation unless `--no-signature` (or `no_signature:true`) is passed, and stay frozen in the draft across config changes. Use `drafts update --expected-revision REV --apply-signature` or `--remove-signature` to explicitly change a draft's signature.

On `messages forward`, pass `--include-original` (`include_original:true`) for a frozen source quote and `--include-attachments` (`include_attachments:true`) to copy verified source attachments into draft-owned storage, or pass `--as-attachment` (`as_attachment:true`, mutually exclusive with the other two) to attach the exact verified RFC source as a subject-named `.eml` (`forwarded-message.eml` fallback, sent as `application/octet-stream`/Base64). `--offline` uses only complete local mirror sources with no network, keyring or OAuth access and returns `offline_source_unavailable` when missing; incomplete requested parts fail with no draft created. Review the local draft before any `drafts send`.

Use exclusive attachment paths and verify the exact exported bytes before including them in a draft. Request confirmation before irreversible discard or prune. A retained attempt, completion or uncertainty requires inspection and [recovery](output-and-recovery.md).
