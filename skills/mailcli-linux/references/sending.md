# Reviewed send and Sent recovery

Preview the local draft. Check From, To, Cc, Bcc, body, attachment evidence and send blockers. After explicit approval, call `mailcli drafts send REF --expected-revision REV --confirm --json` with the reviewed revision and exact ref. A different revision needs new approval. Use the saved IMAP and SMTP profiles and their configured local credential backend.

Keep the send result, attempt identity and Sent evidence. SMTP acceptance, a local receipt and observation of a Sent copy are separate events. Recipient delivery needs independent evidence.

After an unknown or accepted-but-unmirrored attempt, inspect the draft and run `drafts reconcile --ref REF --observe-only --json` when authorized to observe. A confirmed copy reports `reconciled:false`; finalize with `drafts reconcile --ref REF --json` only after the user agrees. Reconcile the retained attempt, never resubmit SMTP. Verify the current restore epoch before a write. Follow [Output and recovery](output-and-recovery.md) if evidence remains incomplete.
