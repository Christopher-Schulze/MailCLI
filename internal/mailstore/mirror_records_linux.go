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
	ErrLinuxMirrorNotFound = errors.New("mail record was not found in this Linux account")
	ErrLinuxMirrorStale    = errors.New("the Linux mail observation is stale")
)

type LinuxMirrorMailbox struct {
	AccountID   string
	ID          int64
	ServerName  string
	Delimiter   string
	Roles       []string
	DisplayPath []string
	ObjectID    string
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
	DeclaredOctets   *int64
	HeaderPartial    bool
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
	AttachmentCount  *int
	RawState         LinuxMirrorRawState
	SourceHash       string
	SourceLength     int64
	ParseState       string
	IndexGeneration  int64
}

const mirrorMailboxColumns = `account_id, id, server_name, delimiter, roles, selectable, uid_validity,
revision, observed_at, checkpoint_uid, inventory_complete, display_path, server_object_id`

// Mailbox resolves an exact server name within the given profile's account.
func (store *LinuxMirror) Mailbox(ctx context.Context, accountID, serverName string) (LinuxMirrorMailbox, error) {
	if !mailref.ValidUUID(accountID) || !validMirrorName(serverName) {
		return LinuxMirrorMailbox{}, errors.New("invalid Linux mailbox lookup")
	}
	if err := store.verifyFiles(ctx); err != nil {
		return LinuxMirrorMailbox{}, err
	}
	return readMirrorMailbox(ctx, store.database, accountID, serverName)
}

// readMirrorMailbox reads one validated mailbox lookup through database,
// which may be a read transaction that must share its snapshot with
// further queries.
func readMirrorMailbox(ctx context.Context, database mirrorQueryer, accountID, serverName string) (LinuxMirrorMailbox, error) {
	row := database.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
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

func scanMirrorMailbox(row interface{ Scan(...any) error }) (LinuxMirrorMailbox, error) {
	var mailbox LinuxMirrorMailbox
	var roles, path string
	if err := row.Scan(&mailbox.AccountID, &mailbox.ID, &mailbox.ServerName, &mailbox.Delimiter, &roles,
		&mailbox.Selectable, &mailbox.UIDValidity, &mailbox.Revision, &mailbox.ObservedAt,
		&mailbox.Inventory.CheckpointUID, &mailbox.Inventory.Complete, &path, &mailbox.ObjectID); err != nil {
		return LinuxMirrorMailbox{}, err
	}
	if err := json.Unmarshal([]byte(roles), &mailbox.Roles); err != nil {
		return LinuxMirrorMailbox{}, fmt.Errorf("decode Linux mailbox roles: %w", err)
	}
	if err := json.Unmarshal([]byte(path), &mailbox.DisplayPath); err != nil {
		return LinuxMirrorMailbox{}, fmt.Errorf("decode Linux mailbox path: %w", err)
	}
	return mailbox, nil
}

// ObserveMailbox starts an observation at the supplied mailbox revision.
// A zero ID and revision are used only for a previously unobserved name.
func (store *LinuxMirror) ObserveMailbox(ctx context.Context, observed LinuxMirrorMailbox) (LinuxMirrorMailbox, error) {
	if !mailref.ValidUUID(observed.AccountID) || !validMirrorName(observed.ServerName) ||
		len(observed.Delimiter) > 4 || strings.ContainsRune(observed.Delimiter, 0) ||
		observed.Selectable != (observed.UIDValidity != 0) ||
		len(observed.ObjectID) > 255 || strings.ContainsRune(observed.ObjectID, 0) || len(observed.DisplayPath) > 128 ||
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
	path, err := json.Marshal(observed.DisplayPath)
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
(account_id, server_name, delimiter, roles, selectable, uid_validity, revision, observed_at, display_path, server_object_id)
VALUES (?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
ON CONFLICT (account_id, server_name) DO NOTHING RETURNING `+mirrorMailboxColumns,
				observed.AccountID, observed.ServerName, observed.Delimiter, string(roles),
				observed.Selectable, observed.UIDValidity, observed.ObservedAt, string(path), observed.ObjectID)
		} else {
			row = transaction.QueryRowContext(ctx, `UPDATE mirror_mailboxes SET server_name = ?, delimiter = ?, roles = ?,
selectable = ?, checkpoint_uid = CASE WHEN uid_validity = ? THEN checkpoint_uid END,
inventory_complete = CASE WHEN uid_validity = ? AND catalog_state = 'listed' THEN inventory_complete ELSE 0 END,
display_path = ?, server_object_id = CASE WHEN ? <> '' THEN ? WHEN uid_validity = ? THEN server_object_id ELSE '' END,
catalog_state = 'listed',
uid_validity = ?, revision = revision + 1, observed_at = ?
WHERE account_id = ? AND id = ? AND revision = ?
AND (server_name = ? OR (server_object_id <> '' AND server_object_id = ? AND uid_validity = ?))
AND (server_object_id = '' OR ? = '' OR server_object_id = ? OR uid_validity <> ?)
AND (uid_validity = ? OR NOT EXISTS (
    SELECT 1 FROM mirror_mailbox_generations WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?
)) RETURNING `+mirrorMailboxColumns,
				observed.ServerName, observed.Delimiter, string(roles), observed.Selectable, observed.UIDValidity, observed.UIDValidity,
				string(path), observed.ObjectID, observed.ObjectID, observed.UIDValidity,
				observed.UIDValidity, observed.ObservedAt, observed.AccountID, observed.ID, observed.Revision,
				observed.ServerName, observed.ObjectID, observed.UIDValidity,
				observed.ObjectID, observed.ObjectID, observed.UIDValidity,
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
	return store.commitInventory(ctx, mailbox, headers, progress, nil)
}

func (store *LinuxMirror) commitInventory(ctx context.Context, mailbox LinuxMirrorMailbox, headers []LinuxMirrorHeader,
	progress *LinuxMirrorInventory, publish func(context.Context, *sql.Tx) error) error {
	if !mailref.ValidUUID(mailbox.AccountID) || mailbox.ID < 1 || mailbox.UIDValidity == 0 || mailbox.Revision < 1 ||
		len(headers) > LinuxMirrorInventoryBatch || (progress != nil && progress.CheckpointUID != nil && *progress.CheckpointUID == 0) {
		return errors.New("invalid Linux mail inventory batch")
	}
	flags := make([]string, len(headers))
	seen := make(map[uint32]struct{}, len(headers))
	for index, header := range headers {
		if header.UID == 0 || len(header.Headers) > LinuxMirrorMaximumHeaders ||
			len(header.MessageID) > LinuxMirrorMaximumHeaders || len(header.ProviderObjectID) > 1024 ||
			(header.DeclaredOctets != nil && *header.DeclaredOctets < 0) {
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
WHERE account_id = ? AND id = ? AND uid_validity = ? AND selectable = 1 AND catalog_state = 'listed'`,
			mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && current != mailbox.Revision) {
			return ErrLinuxMirrorStale
		}
		if err != nil {
			return err
		}
		if len(headers) != 0 {
			statement, err := transaction.PrepareContext(ctx, `INSERT INTO mirror_memberships
(account_id, mailbox_id, uid_validity, uid, internal_date, flags, message_id, provider_object_id, headers, observed_revision, declared_octets, header_partial)
VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), COALESCE(?, X''), ?, ?, ?)
ON CONFLICT (account_id, mailbox_id, uid_validity, uid) DO UPDATE SET
internal_date = excluded.internal_date, flags = excluded.flags, message_id = excluded.message_id,
provider_object_id = COALESCE(excluded.provider_object_id, mirror_memberships.provider_object_id),
headers = excluded.headers, observed_revision = excluded.observed_revision,
declared_octets = COALESCE(excluded.declared_octets, mirror_memberships.declared_octets), header_partial = excluded.header_partial
WHERE mirror_memberships.present = 1`)
			if err != nil {
				return err
			}
			defer func() { resultErr = errors.Join(resultErr, statement.Close()) }()
			for index, header := range headers {
				result, err := statement.ExecContext(ctx, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, header.UID,
					header.InternalDate, flags[index], header.MessageID, header.ProviderObjectID, header.Headers, mailbox.Revision,
					header.DeclaredOctets, header.HeaderPartial)
				if err != nil {
					return err
				}
				if count, err := result.RowsAffected(); err != nil || count != 1 {
					return errors.Join(ErrLinuxMirrorStale, err)
				}
			}
		}
		if progress != nil {
			_, err := transaction.ExecContext(ctx, `UPDATE mirror_mailboxes SET checkpoint_uid = ?, inventory_complete = ?
WHERE account_id = ? AND id = ?`, progress.CheckpointUID, progress.Complete, mailbox.AccountID, mailbox.ID)
			if err != nil {
				return err
			}
		}
		if publish != nil {
			return publish(ctx, transaction)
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
	return store.readMembership(ctx, store.database, key)
}

const mirrorAttachmentCountVerified = `m.raw_state = 'complete' AND m.parse_state = 'complete' AND s.health = 'verified'
AND d.state = 'complete' AND d.file_stamp = s.file_stamp
AND d.generation = i.index_generation AND m.index_generation = i.index_generation`

// attachmentCountSQL is evaluated against the current membership in the same
// read snapshot. Older read-only schemas have no derived document table.
func (store *LinuxMirror) attachmentCountSQL() string {
	if !store.hasSearchDocuments {
		return "NULL"
	}
	return `(SELECT d.attachment_count FROM mirror_search_documents d
JOIN mirror_sources s ON s.account_id = d.account_id AND s.sha256 = d.source_hash
CROSS JOIN mirror_identity i
WHERE d.account_id = m.account_id AND d.source_hash = m.source_hash
AND ` + mirrorAttachmentCountVerified + `)`
}

func (store *LinuxMirror) readMembership(ctx context.Context, database mirrorQueryer, key LinuxMirrorMessageKey) (LinuxMirrorMembership, error) {
	membership := LinuxMirrorMembership{Key: key}
	membership.Header.UID = key.UID
	var flags string
	err := database.QueryRowContext(ctx, `SELECT m.internal_date, m.flags, m.message_id, COALESCE(m.provider_object_id, ''),
m.headers, m.observed_revision, m.raw_state, COALESCE(m.source_hash, ''), COALESCE(s.octet_length, 0),
m.parse_state, CASE WHEN m.index_generation = i.index_generation THEN m.index_generation ELSE 0 END,
m.declared_octets, m.header_partial, `+store.attachmentCountSQL()+`
FROM mirror_memberships m
JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id AND b.uid_validity = m.uid_validity
LEFT JOIN mirror_sources s ON s.account_id = m.account_id AND s.sha256 = m.source_hash
CROSS JOIN mirror_identity i
WHERE m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ? AND m.uid = ? AND m.present = 1
AND b.selectable = 1 AND b.catalog_state = 'listed'`,
		key.AccountID, key.MailboxID, key.UIDValidity, key.UID).Scan(
		&membership.Header.InternalDate, &flags, &membership.Header.MessageID, &membership.Header.ProviderObjectID,
		&membership.Header.Headers, &membership.ObservedRevision, &membership.RawState, &membership.SourceHash,
		&membership.SourceLength, &membership.ParseState, &membership.IndexGeneration,
		&membership.Header.DeclaredOctets, &membership.Header.HeaderPartial, &membership.AttachmentCount,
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
