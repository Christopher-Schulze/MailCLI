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

func linuxLocalDraftCommand(id string) bool {
	switch id {
	case "drafts.create", "drafts.list", "drafts.inspect", "drafts.preview", "drafts.edit", "drafts.update", "drafts.discard", "drafts.prune",
		"signatures.set", "signatures.show", "signatures.remove":
		return true
	}
	return false
}

func linuxDraftSendCommand(id string) bool {
	return id == "drafts.send" || id == "drafts.reconcile"
}
