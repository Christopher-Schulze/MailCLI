//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"mailcli/internal/mailref"
)

const (
	LinuxMirrorInventoryBatch = 256
	LinuxMirrorMaximumHeaders = 64 << 10
)

var (
	ErrLinuxMirrorNotFound = errors.New("Linux mail record was not found in this account")
	ErrLinuxMirrorStale    = errors.New("Linux mail observation is stale")
)

type LinuxMirrorMailbox struct {
	AccountID   string
	ID          int64
	ServerName  string
	Delimiter   string
	Roles       []string
	Selectable  bool
	UIDValidity uint32
	Revision    int64
	ObservedAt  *int64
	Inventory   LinuxMirrorInventory
}

type LinuxMirrorInventory struct {
	CheckpointUID *uint32
	Complete      bool
}

type LinuxMirrorMessageKey struct {
	AccountID   string
	MailboxID   int64
	UIDValidity uint32
	UID         uint32
}

type LinuxMirrorHeader struct {
	UID              uint32
	InternalDate     *int64
	Flags            []string
	MessageID        string
	ProviderObjectID string
	Headers          []byte
}

type LinuxMirrorRawState string

const (
	LinuxMirrorRawMissing     LinuxMirrorRawState = "missing"
	LinuxMirrorRawComplete    LinuxMirrorRawState = "complete"
	LinuxMirrorRawOversize    LinuxMirrorRawState = "oversize"
	LinuxMirrorRawDeferred    LinuxMirrorRawState = "deferred"
	LinuxMirrorRawUnavailable LinuxMirrorRawState = "unavailable"
)

type LinuxMirrorMembership struct {
	Key              LinuxMirrorMessageKey
	Header           LinuxMirrorHeader
	ObservedRevision int64
	RawState         LinuxMirrorRawState
	SourceHash       string
	SourceLength     int64
	ParseState       string
	IndexGeneration  int64
}

const mirrorMailboxColumns = `account_id, id, server_name, delimiter, roles, selectable, uid_validity,
revision, observed_at, checkpoint_uid, inventory_complete`

// Mailbox resolves an exact server name within the given profile's account.
func (store *LinuxMirror) Mailbox(ctx context.Context, accountID, serverName string) (LinuxMirrorMailbox, error) {
	if !mailref.ValidUUID(accountID) || !validMirrorName(serverName) {
		return LinuxMirrorMailbox{}, errors.New("invalid Linux mailbox lookup")
	}
	if err := store.verifyFiles(ctx); err != nil {
		return LinuxMirrorMailbox{}, err
	}
	row := store.database.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND server_name = ?`, accountID, serverName)
	mailbox, err := scanMirrorMailbox(row)
	if errors.Is(err, sql.ErrNoRows) {
		return LinuxMirrorMailbox{}, ErrLinuxMirrorNotFound
	}
	return mailbox, classifyMirrorError(err)
}

func validMirrorName(name string) bool {
	return name != "" && len(name) <= 16<<10 && !strings.ContainsRune(name, 0)
}

func validateMirrorTokens(tokens []string) error {
	if len(tokens) > 64 {
		return errors.New("too many Linux mail metadata tokens")
	}
	for _, token := range tokens {
		if len(token) == 0 || len(token) > 255 || strings.ContainsRune(token, 0) {
			return errors.New("invalid Linux mail metadata token")
		}
	}
	return nil
}

func scanMirrorMailbox(row *sql.Row) (LinuxMirrorMailbox, error) {
	var mailbox LinuxMirrorMailbox
	var roles string
	if err := row.Scan(&mailbox.AccountID, &mailbox.ID, &mailbox.ServerName, &mailbox.Delimiter, &roles,
		&mailbox.Selectable, &mailbox.UIDValidity, &mailbox.Revision, &mailbox.ObservedAt,
		&mailbox.Inventory.CheckpointUID, &mailbox.Inventory.Complete); err != nil {
		return LinuxMirrorMailbox{}, err
	}
	if err := json.Unmarshal([]byte(roles), &mailbox.Roles); err != nil {
		return LinuxMirrorMailbox{}, fmt.Errorf("decode Linux mailbox roles: %w", err)
	}
	return mailbox, nil
}

// ObserveMailbox starts an observation at the supplied mailbox revision.
// A zero ID and revision are used only for a previously unobserved name.
func (store *LinuxMirror) ObserveMailbox(ctx context.Context, observed LinuxMirrorMailbox) (LinuxMirrorMailbox, error) {
	if !mailref.ValidUUID(observed.AccountID) || !validMirrorName(observed.ServerName) ||
		len(observed.Delimiter) > 4 || strings.ContainsRune(observed.Delimiter, 0) ||
		observed.Selectable != (observed.UIDValidity != 0) ||
		observed.ID < 0 || observed.Revision < 0 || (observed.ID == 0) != (observed.Revision == 0) {
		return LinuxMirrorMailbox{}, errors.New("invalid Linux mailbox observation")
	}
	if err := validateMirrorTokens(observed.Roles); err != nil {
		return LinuxMirrorMailbox{}, err
	}
	roles, err := json.Marshal(observed.Roles)
	if err != nil {
		return LinuxMirrorMailbox{}, err
	}
	var committed LinuxMirrorMailbox
	err = store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		var row *sql.Row
		if observed.ID == 0 {
			if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_accounts (id) VALUES (?)
ON CONFLICT (id) DO NOTHING`, observed.AccountID); err != nil {
				return err
			}
			row = transaction.QueryRowContext(ctx, `INSERT INTO mirror_mailboxes
(account_id, server_name, delimiter, roles, selectable, uid_validity, revision, observed_at)
VALUES (?, ?, ?, ?, ?, ?, 1, ?)
ON CONFLICT (account_id, server_name) DO NOTHING RETURNING `+mirrorMailboxColumns,
				observed.AccountID, observed.ServerName, observed.Delimiter, string(roles),
				observed.Selectable, observed.UIDValidity, observed.ObservedAt)
		} else {
			row = transaction.QueryRowContext(ctx, `UPDATE mirror_mailboxes SET delimiter = ?, roles = ?,
selectable = ?, checkpoint_uid = CASE WHEN uid_validity = ? THEN checkpoint_uid END,
inventory_complete = CASE WHEN uid_validity = ? THEN inventory_complete ELSE 0 END,
uid_validity = ?, revision = revision + 1, observed_at = ?
WHERE account_id = ? AND id = ? AND server_name = ? AND revision = ?
AND (uid_validity = ? OR NOT EXISTS (
    SELECT 1 FROM mirror_mailbox_generations WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?
)) RETURNING `+mirrorMailboxColumns,
				observed.Delimiter, string(roles), observed.Selectable, observed.UIDValidity, observed.UIDValidity,
				observed.UIDValidity, observed.ObservedAt, observed.AccountID, observed.ID, observed.ServerName, observed.Revision,
				observed.UIDValidity, observed.AccountID, observed.ID, observed.UIDValidity)
		}
		var err error
		committed, err = scanMirrorMailbox(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrLinuxMirrorStale
		}
		if err == nil && committed.UIDValidity != 0 {
			_, err = transaction.ExecContext(ctx, `INSERT INTO mirror_mailbox_generations
VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, committed.AccountID, committed.ID, committed.UIDValidity)
		}
		return err
	})
	if err != nil {
		return LinuxMirrorMailbox{}, err
	}
	return committed, nil
}

// CommitInventory publishes a bounded set of headers and its optional
// checkpoint together, against the current mailbox generation and revision.
func (store *LinuxMirror) CommitInventory(ctx context.Context, mailbox LinuxMirrorMailbox, headers []LinuxMirrorHeader, progress *LinuxMirrorInventory) error {
	if !mailref.ValidUUID(mailbox.AccountID) || mailbox.ID < 1 || mailbox.UIDValidity == 0 || mailbox.Revision < 1 ||
		len(headers) > LinuxMirrorInventoryBatch || (progress != nil && progress.CheckpointUID != nil && *progress.CheckpointUID == 0) {
		return errors.New("invalid Linux mail inventory batch")
	}
	flags := make([]string, len(headers))
	seen := make(map[uint32]struct{}, len(headers))
	for index, header := range headers {
		if header.UID == 0 || len(header.Headers) > LinuxMirrorMaximumHeaders ||
			len(header.MessageID) > LinuxMirrorMaximumHeaders || len(header.ProviderObjectID) > 1024 {
			return errors.New("invalid Linux mail inventory header")
		}
		if _, exists := seen[header.UID]; exists {
			return errors.New("duplicate UID in Linux mail inventory batch")
		}
		seen[header.UID] = struct{}{}
		if err := validateMirrorTokens(header.Flags); err != nil {
			return err
		}
		encoded, err := json.Marshal(header.Flags)
		if err != nil {
			return err
		}
		flags[index] = string(encoded)
	}
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) (resultErr error) {
		var current int64
		err := transaction.QueryRowContext(ctx, `SELECT revision FROM mirror_mailboxes
WHERE account_id = ? AND id = ? AND uid_validity = ? AND selectable = 1`,
			mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && current != mailbox.Revision) {
			return ErrLinuxMirrorStale
		}
		if err != nil {
			return err
		}
		if len(headers) != 0 {
			statement, err := transaction.PrepareContext(ctx, `INSERT INTO mirror_memberships
(account_id, mailbox_id, uid_validity, uid, internal_date, flags, message_id, provider_object_id, headers, observed_revision)
VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), COALESCE(?, X''), ?)
ON CONFLICT (account_id, mailbox_id, uid_validity, uid) DO UPDATE SET
internal_date = excluded.internal_date, flags = excluded.flags, message_id = excluded.message_id,
provider_object_id = excluded.provider_object_id, headers = excluded.headers, observed_revision = excluded.observed_revision`)
			if err != nil {
				return err
			}
			defer func() { resultErr = errors.Join(resultErr, statement.Close()) }()
			for index, header := range headers {
				if _, err := statement.ExecContext(ctx, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, header.UID,
					header.InternalDate, flags[index], header.MessageID, header.ProviderObjectID, header.Headers, mailbox.Revision); err != nil {
					return err
				}
			}
		}
		if progress != nil {
			_, err := transaction.ExecContext(ctx, `UPDATE mirror_mailboxes SET checkpoint_uid = ?, inventory_complete = ?
WHERE account_id = ? AND id = ?`, progress.CheckpointUID, progress.Complete, mailbox.AccountID, mailbox.ID)
			return err
		}
		return nil
	})
}

func (key LinuxMirrorMessageKey) valid() bool {
	return mailref.ValidUUID(key.AccountID) && key.MailboxID > 0 && key.UIDValidity != 0 && key.UID != 0
}

// Membership resolves only a current generation in the supplied account.
func (store *LinuxMirror) Membership(ctx context.Context, key LinuxMirrorMessageKey) (LinuxMirrorMembership, error) {
	if !key.valid() {
		return LinuxMirrorMembership{}, errors.New("invalid Linux mail membership key")
	}
	if err := store.verifyFiles(ctx); err != nil {
		return LinuxMirrorMembership{}, err
	}
	return readMirrorMembership(ctx, store.database, key)
}

func readMirrorMembership(ctx context.Context, database mirrorQueryer, key LinuxMirrorMessageKey) (LinuxMirrorMembership, error) {
	membership := LinuxMirrorMembership{Key: key}
	membership.Header.UID = key.UID
	var flags string
	err := database.QueryRowContext(ctx, `SELECT m.internal_date, m.flags, m.message_id, COALESCE(m.provider_object_id, ''),
m.headers, m.observed_revision, m.raw_state, COALESCE(m.source_hash, ''), COALESCE(s.octet_length, 0),
m.parse_state, CASE WHEN m.index_generation = i.index_generation THEN m.index_generation ELSE 0 END
FROM mirror_memberships m
JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity
LEFT JOIN mirror_sources s ON s.account_id = m.account_id AND s.sha256 = m.source_hash
CROSS JOIN mirror_identity i
WHERE m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ? AND m.uid = ? AND b.selectable = 1`,
		key.AccountID, key.MailboxID, key.UIDValidity, key.UID).Scan(
		&membership.Header.InternalDate, &flags, &membership.Header.MessageID, &membership.Header.ProviderObjectID,
		&membership.Header.Headers, &membership.ObservedRevision, &membership.RawState, &membership.SourceHash,
		&membership.SourceLength, &membership.ParseState, &membership.IndexGeneration,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return LinuxMirrorMembership{}, ErrLinuxMirrorNotFound
	}
	if err != nil {
		return LinuxMirrorMembership{}, classifyMirrorError(err)
	}
	if err := json.Unmarshal([]byte(flags), &membership.Header.Flags); err != nil {
		return LinuxMirrorMembership{}, fmt.Errorf("decode Linux mail flags: %w", err)
	}
	return membership, nil
}
