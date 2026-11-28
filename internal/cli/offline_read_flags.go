package cli

func linuxReadCommand(id string) bool {
	switch id {
	case "mailboxes.list", "mailboxes.resolve", "messages.list", "messages.get", "messages.raw", "messages.state", "messages.thread",
		"attachments.list", "attachments.save", "drafts.open", "drafts.adopt", "messages.reply", "messages.forward", "batch":
		return true
	}
	return false
}
