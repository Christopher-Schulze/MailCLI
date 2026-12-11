# Output and recovery

For `raw_source_invalid_utf8`, pipe original RFC bytes with `mailcli messages raw --ref REF --human` or save them with `mailcli messages raw --ref REF --export /absolute/new/path --json`.

Use structured output when consuming refs, revisions, cursor, coverage or effects. Prefer a bounded field selection for multiple reads. A complete or uncertain write forbids replay. An attachment or source export requires a new absolute output path. Verify the emitted evidence before treating the write as complete.

For `batch`, use one schema-valid request with unique item IDs and a uniform operation. Local read and attachment batches accept `--offline`. Inspect each item's outcome after a partial result. Follow each item's `error.guidance.recovery`, resubmit only items with `retryable:true`, and after a cancellation by the user only when the user asks for it. Preserve completed writes and compare their target identities before any further change.

Follow `next.do` and the supplied recovery arguments. Correct known pre-effect refusals, preserve observed effects and inspect unknown outcomes. Use `capabilities --errors CODE --json` for the command's recovery contract. A read retry needs observed transient evidence and the original scope.

On `restore_quarantine`, inspect local Doctor and keep the original backup, epoch marker and historical claims. Resolve fresh refs after a verified restore. Use the supported observe-only path for retained sends. An interrupted OAuth update can require fresh authorization. A changed or unavailable credential backend is a setup decision for the user.
