# Local drafts and revisions

Use `drafts create` for a new message, or `messages reply` and `messages forward` for an exact source ref. Verify the sender and required headers. `drafts open` inspects a synchronized source draft. `drafts adopt` creates a separate local review draft and requires complete source evidence. Give the user the new local draft ref.

Use `drafts list` to find a ref, `drafts inspect --ref REF --json` to read its state, and `drafts preview` to verify content, recipients and attachments. `drafts update` requires the current revision and authorized changes. Use `drafts edit` when the user wants an interactive editor. Refresh the preview and collect new approval after each changed revision.

Use exclusive attachment paths and verify the exact exported bytes before including them in a draft. Request confirmation before irreversible discard or prune. A retained attempt, completion or uncertainty requires inspection and [recovery](output-and-recovery.md).
