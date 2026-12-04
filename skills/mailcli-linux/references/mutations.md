# Mailbox mutations and synchronization

Resolve the active profile, mailbox and exact current ref. Inspect cached flags with `messages state --ref REF --offline` and state when they were observed. An online state probe verifies the current provider observation. A mailbox write requires the provider to confirm the current identity and target. Follow the scoped confirmation and draft-mutation rules for the command.

`sync --check --json` compares the observed local state with IMAP. Inspect `complete`, `counts_match` and mailbox identity fields separately. `--require-complete` returns exit 3 with intact partial comparison evidence. One check compares at most 16,384 UIDs per mailbox; a row with `linux.resume_cursor` continues with `sync --check --mailbox MAILBOX_REF --cursor RESUME_CURSOR --json` until `compared_through_uid` is 1. A cursor rejected with `invalid_argument` means the mailbox changed: restart without `--cursor`. An authorized sync advances the local mirror. `sync --index-only` uses retained local data for search index work.

Use `sync --watch` for an explicitly requested foreground worker. Choose an account before passing a dedicated service vault descriptor. A JSON watcher emits its final report on exit. Inspect local Doctor and retained watch diagnostics if work stalls.

Keep mailbox operation outcomes, including uncertain or partially applied effects. Read [Output and recovery](output-and-recovery.md) before issuing another change on an unresolved target.

Use `messages effect --account ACCOUNT_REF --operation-id OPERATION_ID --json` to inspect the exact retained operation without network access. Add `--observe` when authorized to verify its status and finish a proved local projection. Check phase, certainty and observation separately. An unresolved or conflicting observation keeps the original operation fenced.
