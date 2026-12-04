package transport

// PickSentMailbox is retained for callers that only accept a string. It
// returns an empty string for missing or ambiguous selection; send paths use
// ResolveSentMailbox so callers receive the typed error and candidate list.
func PickSentMailbox(mailboxes []MailboxInfo) string {
	mailbox, err := ResolveSentMailbox(mailboxes)
	if err != nil {
		return ""
	}
	return mailbox
}

// PickTrashMailbox is the compatibility wrapper for ResolveTrashMailbox.
func PickTrashMailbox(mailboxes []MailboxInfo) string {
	mailbox, err := ResolveTrashMailbox(mailboxes)
	if err != nil {
		return ""
	}
	return mailbox
}
