package mailref

import (
	"strconv"
	"strings"

	"golang.org/x/text/unicode/norm"
)

const LinuxReferenceLibraryPrefix = "linux:"

// MessageIdentity excludes token versions and mutable verification hints.
type MessageIdentity struct {
	AccountID string
	StoreUUID string
	MailboxID int64
	MessageID int64
	LibraryID string
	Path      string
	Validity  uint32
	UID       uint32
}

func MessageIdentityKey(token string) (MessageIdentity, error) {
	if IsServerRef(token) {
		ref, err := DecodeServer(token)
		if err != nil {
			return MessageIdentity{}, err
		}
		if ref.Scope == nil {
			// macOS resolves canonically equivalent mailbox paths to one mailbox.
			return MessageIdentity{AccountID: ref.AccountID, Path: mailboxIdentityPath(ref.MailboxPath, true),
				Validity: ref.UIDValidity, UID: ref.UID}, nil
		}
		return MessageIdentity{AccountID: ref.AccountID, StoreUUID: ref.Scope.StoreUUID,
			LibraryID: LinuxReferenceLibraryPrefix + ref.Scope.ReferenceEpoch, Path: mailboxIdentityPath(ref.MailboxPath, false),
			Validity: ref.UIDValidity, UID: ref.UID}, nil
	}
	message, err := DecodeMessage(token)
	if err != nil {
		return MessageIdentity{}, err
	}
	if message.IsStoreBound() && strings.HasPrefix(message.LibraryID, LinuxReferenceLibraryPrefix) {
		return MessageIdentity{AccountID: message.AccountID, StoreUUID: message.ExpectedStoreUUID,
			LibraryID: message.LibraryID, Path: mailboxIdentityPath(message.MailboxPath, false),
			Validity: message.ExpectedIMAPUIDValidity, UID: message.ExpectedIMAPUID}, nil
	}
	key := MessageIdentity{
		AccountID: message.AccountID, StoreUUID: message.ExpectedStoreUUID,
		MailboxID: message.ExpectedStoreMailboxID, MessageID: message.ExpectedStoreMessageID,
	}
	if key.MessageID == 0 {
		key.LibraryID = message.LibraryID
	}
	return key, nil
}

type MailboxIdentity struct {
	AccountID string
	Path      string
}

func MailboxIdentityKey(token string) (MailboxIdentity, error) {
	mailbox, err := DecodeMailbox(token)
	if err != nil {
		return MailboxIdentity{}, err
	}
	return MailboxIdentity{AccountID: mailbox.AccountID, Path: mailboxIdentityPath(mailbox.Path, true)}, nil
}

func mailboxIdentityPath(components []string, normalize bool) string {
	var path strings.Builder
	for _, component := range components {
		if normalize {
			component = norm.NFC.String(component)
		}
		path.WriteString(strconv.Itoa(len(component)))
		path.WriteByte(':')
		path.WriteString(component)
	}
	return path.String()
}
