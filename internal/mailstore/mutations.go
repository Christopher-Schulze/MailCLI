package mailstore

import (
	"context"
	"fmt"
	"strconv"

	"mailcli/internal/mail"
)

func (s *Store) messageInSpecialMailbox(ctx context.Context, messageRef string, attribute int) (bool, error) {
	resolved, err := s.resolveMessage(ctx, messageRef)
	if err != nil {
		return false, err
	}
	var flaggedDraft bool
	if err := s.database.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM server_messages WHERE message = ? AND draft != 0
		)
	`, resolved.Record.RowID).Scan(&flaggedDraft); err != nil {
		return false, fmt.Errorf("inspect message draft state: %w", err)
	}
	if flaggedDraft {
		return true, nil
	}
	identifiers, err := s.accountMailboxIDsWithAttribute(
		ctx, resolved.Reference.AccountID, resolved.PhysicalLocation.Scheme, attribute,
	)
	if err != nil {
		return false, err
	}
	_, protected := identifiers[resolved.Record.StoreMailboxID]
	if protected {
		return true, nil
	}
	sourceMailbox, err := s.mailboxRecordForRef(
		ctx, resolved.Reference.AccountID, resolved.Reference.MailboxPath,
	)
	if err != nil {
		return false, err
	}
	_, protected = identifiers[sourceMailbox.RowID]
	return protected, nil
}

// mailboxHasAttribute reports whether Mail's mailbox catalog gives the mailbox
// at path this special use. A mailbox without a local record has none.
func (s *Store) mailboxHasAttribute(ctx context.Context, accountID string, path []string, attribute int) (bool, error) {
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return false, err
	}
	mailbox, found := findMailboxRecord(records, accountID, path)
	if !found {
		return false, nil
	}
	identifiers, err := s.accountMailboxIDsWithAttribute(ctx, accountID, mailbox.Location.Scheme, attribute)
	if err != nil {
		return false, err
	}
	_, marked := identifiers[mailbox.RowID]
	return marked, nil
}

// accountMailboxIDsWithAttribute returns the account's mailboxes that Mail's
// mailbox catalog gives this special use.
func (s *Store) accountMailboxIDsWithAttribute(
	ctx context.Context,
	accountID string,
	scheme string,
	attribute int,
) (map[int64]struct{}, error) {
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return nil, err
	}
	byPath := make(map[string]mailboxRecord, len(records))
	for _, record := range records {
		byPath[mailboxPathKey(record.Location.AccountID, record.Location.VisiblePath)] = record
	}
	cached, err := s.loadMailboxCache(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("inspect Drafts mailbox identity: %w", err)
	}
	identifiers := make(map[int64]struct{})
	if err := collectMailboxIDs(cached.Mailboxes, nil, accountID, scheme, attribute, byPath, identifiers, 1); err != nil {
		return nil, err
	}
	return identifiers, nil
}

func (s *Store) mailboxRecordForRef(
	ctx context.Context,
	accountID string,
	path []string,
) (mailboxRecord, error) {
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return mailboxRecord{}, err
	}
	record, found := findMailboxRecord(records, accountID, path)
	if !found {
		return mailboxRecord{}, operationError("not_found", "mailbox is not present in the local Mail store")
	}
	return record, nil
}

func (s *Store) messageHasMembership(
	ctx context.Context,
	libraryID string,
	mailboxRowID int64,
) (bool, error) {
	rowID, err := strconv.ParseInt(libraryID, 10, 64)
	if err != nil || rowID < 1 {
		return false, &mail.ValidationError{Code: "invalid_reference", Message: "message ref has an invalid ROWID"}
	}
	var present bool
	err = s.database.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM messages m
			WHERE m.ROWID = ? AND m.deleted = 0
			AND (
				m.mailbox = ? OR `+labelExistsSQL("m", "?")+`
			)
		)
	`, rowID, mailboxRowID, mailboxRowID).Scan(&present)
	if err != nil {
		return false, fmt.Errorf("observe message mailbox membership: %w", err)
	}
	return present, nil
}
