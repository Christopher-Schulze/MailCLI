package mailstore

import (
	"context"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

// A change through a server ref has no local index row to rely on. The server
// supplies what the row gives a local ref: the flags for the draft protection
// and the result, and the headers with the Message-ID that guards the
// destination of a transfer.

// serverOnlyStateNote qualifies a message state without a local counterpart.
const serverOnlyStateNote = "server flags are read over IMAP now; no local copy of this message was found, so local_index_flags carry no information"

// completeServerMutationTarget resolves the mailbox of a server ref and adds
// that evidence. It only reads, so its failure proves that nothing was changed.
func (c *Client) completeServerMutationTarget(
	ctx context.Context,
	server mailref.Server,
	target imapTarget,
	boxes []transport.MailboxInfo,
	options imapTargetOptions,
) (imapTarget, error) {
	var err error
	target.imapMailbox, err = transport.ResolveMailboxPathForMutation(boxes, server.MailboxPath)
	if err != nil {
		return target, staleServerRef(err)
	}
	if options.rejectTrash {
		target.trashMailbox, err = transport.ResolveTrashMailbox(boxes)
		if err != nil {
			return target, err
		}
		if err := rejectAlreadyTrashed(target); err != nil {
			return target, err
		}
	}
	flags, err := c.serverFlagsBeforeMutation(ctx, target)
	if err != nil {
		return target, err
	}
	if options.rejectDraft {
		mailbox, _ := transport.MailboxByWireName(boxes, target.imapMailbox)
		isDraft, err := c.isServerDraft(ctx, server, mailbox, flags)
		if err != nil {
			return target, err
		}
		if isDraft {
			return target, draftMutationConfirmationRequired()
		}
	}
	ref := target.summary.Ref
	headers, summary, err := c.hydrateMessageHeaders(ctx, ref)
	if err != nil {
		return target, staleServerRef(err)
	}
	message := c.finishServerMessage(ctx, ref, messageFromHeaders(mail.Message{}, summary, headers),
		fetchedServerFlags{requested: true, observed: true, flags: flags})
	target.messageID, target.summary = headers.MessageID, message.Summary
	target.summary.Junk = serverJunkClassification(flags)
	target.summary.MailboxRef, err = mailref.EncodeMailbox(server.AccountID, server.MailboxPath)
	return target, err
}

// serverFlagsBeforeMutation reads the flags of a server ref and proves with
// them that the ref still names a message.
func (c *Client) serverFlagsBeforeMutation(ctx context.Context, target imapTarget) ([]string, error) {
	reader, supported := c.send.ImapClient().(transport.FlagStateReader)
	if !supported {
		return nil, flagReadUnsupported()
	}
	state, err := reader.FetchFlags(ctx, target.cfg, target.imapMailbox, target.uid, target.uidvalidity)
	switch {
	case err != nil:
		return nil, staleServerRef(err)
	case state.UIDValidity != target.uidvalidity:
		return nil, staleServerRef(&transport.TransportError{
			Code: transport.CodeMailboxUIDValidityChanged, Message: "the flag read reported another UIDVALIDITY",
		})
	case state.Missing:
		return nil, staleServerRef(serverMessageNotFound())
	}
	return state.Flags, nil
}

// staleServerRef turns the proof that a server ref no longer names its message
// into stale_reference. It is for the reads before a change only: the server
// codes alone would leave open whether something was changed.
func staleServerRef(err error) error {
	var reason string
	switch transport.ErrorCode(err) {
	case transport.CodeIMAPMailboxNotFound:
		reason = "its mailbox is no longer on the server"
	case transport.CodeMailboxUIDValidityChanged:
		reason = "the server renumbered its mailbox"
	case transport.CodeIMAPMessageNotFound:
		reason = "the message was moved or deleted"
	default:
		return err
	}
	return operationError("stale_reference",
		"the server ref is out of date: "+reason+"; nothing was changed; take a current ref from `mailcli messages new`")
}

// isServerDraft reports whether the server or Mail's mailbox catalog marks the
// message or its mailbox as a draft.
func (c *Client) isServerDraft(
	ctx context.Context,
	server mailref.Server,
	mailbox transport.MailboxInfo,
	flags []string,
) (bool, error) {
	if hasServerFlag(flags, `\Draft`) || transport.IsDraftsMailbox(mailbox) {
		return true, nil
	}
	return c.loadStore().mailboxHasAttribute(ctx, server.AccountID, server.MailboxPath, mailboxAttributeDrafts)
}

// LocalCounterpartRef reads the headers of a server ref and returns the local
// ref of the same message, or an empty string if no local copy was found.
func (c *Client) LocalCounterpartRef(ctx context.Context, ref string) (string, error) {
	headers, _, err := c.hydrateMessageHeaders(ctx, ref)
	if err != nil {
		return "", err
	}
	return c.localRefForServerRef(ctx, ref, []byte(headers.Raw)), nil
}

// localIndexSummaryForServerRef returns the local index row of a server
// message, or false if none was found.
func (c *Client) localIndexSummaryForServerRef(ctx context.Context, ref string) (mail.MessageSummary, bool) {
	localRef, err := c.LocalCounterpartRef(ctx, ref)
	if err != nil || localRef == "" {
		return mail.MessageSummary{}, false
	}
	local, err := c.loadStore().GetMessageWithIntent(ctx, localRef, mail.MessageReadIntentIndex)
	return local.Summary, err == nil
}

// movedServerRef names a moved message at its destination, because MOVE ends
// the source UID. Without a proven destination UID the source ref stays.
func movedServerRef(source string, destination mailref.Mailbox, evidence transport.MutationEvidence) string {
	ref, err := mailref.EncodeServer(mailref.Server{
		AccountID: destination.AccountID, MailboxPath: destination.Path,
		UIDValidity: evidence.DestinationUIDValidity, UID: evidence.DestinationUID,
	})
	if err != nil {
		return source
	}
	return ref
}

// retainedFlagsNote names the origin of the summary booleans when a change
// left no flag observation.
func retainedFlagsNote(ref string) string {
	if mailref.IsServerRef(ref) {
		return "summary booleans show the server flags read before the change"
	}
	return "summary booleans retain local cached values"
}
