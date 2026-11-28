package cli

func linuxReadCommand(id string) bool {
	switch id {
	case "mailboxes.list", "mailboxes.resolve", "messages.list", "messages.get", "messages.raw", "messages.state", "messages.thread",
		"messages.search", "messages.filter",
		"attachments.list", "attachments.save", "drafts.open", "drafts.adopt", "messages.reply", "messages.forward", "batch":
		return true
	}
	return false
}

func linuxMailboxMutation(id string) bool {
	switch id {
	case "messages.mark", "messages.move", "messages.copy", "messages.delete":
		return true
	}
	return false
}
