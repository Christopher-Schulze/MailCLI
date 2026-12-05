//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

type mirrorCatalogEntry struct {
	ServerName  string   `json:"server_name"`
	DisplayPath []string `json:"display_path"`
	Delimiter   string   `json:"delimiter"`
	Roles       []string `json:"roles"`
	Selectable  bool     `json:"selectable"`
	Selected    bool     `json:"selected"`
}

type mirrorCatalog struct {
	entries          []mirrorCatalogEntry
	selected         []mirrorCatalogEntry
	unmatchedInclude []string
}

var errMirrorReceivingScope = &mail.OperationError{
	Code:    "account_binding_changed",
	Message: "the selected IMAP endpoint differs from the mirror's receiving identity; configure a separate account to synchronize it",
}

func mirrorReceivingScope(endpoint *accounts.Endpoint) [sha256.Size]byte {
	if endpoint == nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s\x00%s", endpoint.Host, endpoint.Port, endpoint.TLSMode, endpoint.Username))
}

func readMirrorCatalogScope(ctx context.Context, database mirrorQueryer, accountID string) (scope []byte, exists bool, err error) {
	var version int
	if err := database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return nil, false, err
	}
	if version < 3 {
		err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM mirror_sync_catalog WHERE account_id = ?)`, accountID).Scan(&exists)
		return nil, exists, err
	}
	err = database.QueryRowContext(ctx, `SELECT endpoint_scope FROM mirror_sync_catalog WHERE account_id = ?`, accountID).Scan(&scope)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return scope, err == nil, err
}

func verifyMirrorCatalogScope(ctx context.Context, database mirrorQueryer, profile accounts.Account) error {
	scope, exists, err := readMirrorCatalogScope(ctx, database, profile.ID)
	if err != nil || !exists {
		return err
	}
	current := mirrorReceivingScope(profile.IMAP)
	if bytes.Equal(scope, current[:]) || (len(scope) == 0 && profile.Revision == 1) {
		return nil
	}
	return errMirrorReceivingScope
}

func buildMirrorCatalog(values []transport.MailboxInfo, policy accounts.MailboxPolicy) (mirrorCatalog, error) {
	catalog := mirrorCatalog{
		entries: make([]mirrorCatalogEntry, 0, len(values)), selected: make([]mirrorCatalogEntry, 0, len(values)),
	}
	seen := make(map[string]struct{}, len(values))
	included := make(map[string]bool, len(policy.Include))
	for _, info := range values {
		entry := mirrorCatalogEntry{
			ServerName: info.WireName, DisplayPath: info.DisplayPath, Delimiter: info.Delimiter,
			Selectable: true, Roles: make([]string, 0, 4),
		}
		if !validMirrorName(entry.ServerName) {
			return mirrorCatalog{}, errors.New("IMAP catalog has an invalid mailbox name")
		}
		if strings.EqualFold(entry.ServerName, "INBOX") {
			entry.ServerName = "INBOX"
		}
		if _, duplicate := seen[entry.ServerName]; duplicate {
			return mirrorCatalog{}, errors.New("IMAP catalog repeated a mailbox identity")
		}
		seen[entry.ServerName] = struct{}{}
		for _, flag := range info.Flags {
			switch lower := strings.ToLower(flag); lower {
			case "\\noselect", "\\nonexistent":
				entry.Selectable = false
			case "\\all", "\\archive", "\\drafts", "\\flagged", "\\junk", "\\sent", "\\trash", "\\important":
				// Store the canonical spelling so a server's case change is no
				// catalog difference.
				entry.Roles = append(entry.Roles, "\\"+strings.ToUpper(lower[1:2])+lower[2:])
			}
		}
		slices.Sort(entry.Roles)
		entry.Roles = slices.Compact(entry.Roles)
		allow := len(policy.Include) == 0
		for _, selection := range policy.Include {
			if entry.Selectable && matchesMirrorMailbox(entry, selection) {
				allow, included[selection] = true, true
			}
		}
		deny := slices.ContainsFunc(policy.Exclude, func(exclusion string) bool {
			return matchesMirrorMailbox(entry, exclusion)
		})
		entry.Selected = entry.Selectable && allow && !deny
		catalog.entries = append(catalog.entries, entry)
		if entry.Selected {
			catalog.selected = append(catalog.selected, entry)
		}
	}
	for _, selection := range policy.Include {
		if !included[selection] {
			catalog.unmatchedInclude = append(catalog.unmatchedInclude, selection)
		}
	}
	// The stored entries feed the scoped search revision, so a reordered LIST
	// response must serialize to the same bytes. Server names are unique.
	slices.SortFunc(catalog.entries, func(left, right mirrorCatalogEntry) int {
		return strings.Compare(left.ServerName, right.ServerName)
	})
	slices.SortStableFunc(catalog.selected, func(left, right mirrorCatalogEntry) int {
		difference := mirrorMailboxPriority(left, policy) - mirrorMailboxPriority(right, policy)
		if difference != 0 {
			return difference
		}
		return strings.Compare(left.ServerName, right.ServerName)
	})
	return catalog, nil
}

func matchesMirrorMailbox(entry mirrorCatalogEntry, name string) bool {
	if name == entry.ServerName || name == strings.Join(entry.DisplayPath, entry.Delimiter) {
		return true
	}
	return strings.EqualFold(name, "INBOX") && strings.EqualFold(entry.ServerName, "INBOX")
}

func mirrorMailboxPriority(entry mirrorCatalogEntry, policy accounts.MailboxPolicy) int {
	if strings.EqualFold(entry.ServerName, "INBOX") {
		return 0
	}
	if (policy.Roles.Sent != "" && matchesMirrorMailbox(entry, policy.Roles.Sent)) ||
		slices.ContainsFunc(entry.Roles, func(role string) bool { return strings.EqualFold(role, "\\Sent") }) {
		return 1
	}
	return 2
}

func (store *LinuxMirror) writeMirrorCatalog(ctx context.Context, account accounts.Account, catalog mirrorCatalog, observedAt int64) error {
	include, err := json.Marshal(account.MailboxPolicy.Include)
	if err != nil {
		return err
	}
	exclude, err := json.Marshal(account.MailboxPolicy.Exclude)
	if err != nil {
		return err
	}
	entries, err := json.Marshal(catalog.entries)
	if err != nil {
		return err
	}
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		if err := verifyMirrorCatalogScope(ctx, transaction, account); err != nil {
			return err
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_accounts (id) VALUES (?) ON CONFLICT (id) DO NOTHING`, account.ID); err != nil {
			return err
		}
		scope := mirrorReceivingScope(account.IMAP)
		if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_sync_catalog
(account_id, observed_at, include_paths, exclude_paths, entries, listed_mailboxes, selected_mailboxes, endpoint_scope)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (account_id) DO UPDATE SET observed_at = excluded.observed_at, include_paths = excluded.include_paths,
exclude_paths = excluded.exclude_paths, entries = excluded.entries, listed_mailboxes = excluded.listed_mailboxes,
selected_mailboxes = excluded.selected_mailboxes, endpoint_scope = excluded.endpoint_scope`,
			account.ID, observedAt, string(include), string(exclude), string(entries), len(catalog.entries), len(catalog.selected), scope[:]); err != nil {
			return err
		}
		missing, err := missingMirrorMailboxes(ctx, transaction, account.ID, catalog.entries)
		if err != nil || len(missing) == 0 {
			return err
		}
		identifiers, err := json.Marshal(missing)
		if err != nil {
			return err
		}
		_, err = transaction.ExecContext(ctx, `UPDATE mirror_mailboxes
SET catalog_state = 'missing', revision = revision + 1, inventory_complete = 0, checkpoint_uid = NULL
WHERE account_id = ? AND id IN (SELECT value FROM json_each(?))`, account.ID, string(identifiers))
		return err
	})
}

// missingMirrorMailboxes returns the listed local mailboxes the incoming
// catalog no longer names: one set difference instead of a JSON rescan per
// row. INBOX matches case-insensitively on both sides.
func missingMirrorMailboxes(ctx context.Context, transaction *sql.Tx, account string, entries []mirrorCatalogEntry) (_ []int64, resultErr error) {
	listed := make(map[string]struct{}, len(entries))
	incomingInbox := false
	for _, entry := range entries {
		listed[entry.ServerName] = struct{}{}
		incomingInbox = incomingInbox || strings.EqualFold(entry.ServerName, "INBOX")
	}
	rows, err := transaction.QueryContext(ctx, `SELECT id, server_name FROM mirror_mailboxes
WHERE account_id = ? AND catalog_state = 'listed'`, account)
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	var missing []int64
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		if _, found := listed[name]; found || incomingInbox && strings.EqualFold(name, "INBOX") {
			continue
		}
		missing = append(missing, id)
	}
	return missing, rows.Err()
}

func (store *LinuxMirror) syncMailboxIdentity(ctx context.Context, accountID string, entry mirrorCatalogEntry,
	observation imapclient.MirrorSelection) (LinuxMirrorMailbox, error) {
	current, err := store.Mailbox(ctx, accountID, entry.ServerName)
	if err == nil || !errors.Is(err, ErrLinuxMirrorNotFound) {
		return current, err
	}
	if observation.MailboxID == "" {
		return LinuxMirrorMailbox{}, nil
	}
	current, err = scanMirrorMailbox(store.database.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND server_object_id = ? AND uid_validity = ?
AND (SELECT count(*) FROM mirror_mailboxes WHERE account_id = ? AND server_object_id = ?) = 1`,
		accountID, observation.MailboxID, observation.UIDValidity, accountID, observation.MailboxID))
	if errors.Is(err, sql.ErrNoRows) {
		return LinuxMirrorMailbox{}, nil
	}
	return current, classifyMirrorError(err)
}
