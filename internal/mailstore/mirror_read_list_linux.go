//go:build cgo

package mailstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const (
	linuxListCursorVersion     = 4
	linuxInventoryFreshnessAge = 24 * time.Hour
)

func (gateway *LinuxReadGateway) readProfiles(accountRef string) ([]accounts.Account, error) {
	if accountRef == "" {
		return gateway.profiles.Accounts, nil
	}
	account, err := mailref.DecodeAccount(accountRef)
	if err != nil || !mailref.ValidUUID(account.AccountID) {
		return nil, mirrorInvalidReference("supply a valid Linux account reference")
	}
	profile, err := gateway.profiles.Find(account.AccountID)
	if err != nil {
		return nil, operationError("account_not_found", "the account is absent from this Linux installation")
	}
	return []accounts.Account{profile}, nil
}

func (store *LinuxMirror) cachedMirrorCatalog(ctx context.Context, accountID string) ([]mirrorCatalogEntry, error) {
	if store == nil {
		return nil, nil
	}
	return readCachedMirrorCatalog(ctx, store.database, accountID)
}

func readCachedMirrorCatalog(ctx context.Context, database mirrorQueryer, accountID string) ([]mirrorCatalogEntry, error) {
	var encoded string
	err := database.QueryRowContext(ctx, `SELECT entries FROM mirror_sync_catalog WHERE account_id = ?`, accountID).Scan(&encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	var entries []mirrorCatalogEntry
	if err := json.Unmarshal([]byte(encoded), &entries); err != nil {
		return nil, fmt.Errorf("decode Linux mailbox catalog: %w", err)
	}
	return entries, nil
}

func (gateway *LinuxReadGateway) ListMailboxes(ctx context.Context, request mail.ListMailboxesRequest) ([]mail.Mailbox, error) {
	if err := gateway.load(ctx); err != nil {
		return nil, err
	}
	profiles, err := gateway.readProfiles(request.AccountRef)
	if err != nil {
		return nil, err
	}
	rows := []mail.Mailbox{}
	for _, profile := range profiles {
		catalog, err := gateway.store.cachedMirrorCatalog(ctx, profile.ID)
		if err != nil {
			return nil, err
		}
		accountRef, err := mailref.EncodeAccount(profile.ID)
		if err != nil {
			return nil, err
		}
		totals, err := gateway.store.mailboxTotalsForCatalog(ctx, profile.ID, catalog)
		if err != nil {
			return nil, err
		}
		for _, entry := range catalog {
			path := mirrorRefPath(entry)
			ref, err := mailref.EncodeMailbox(profile.ID, path)
			if err != nil {
				return nil, err
			}
			row := mail.Mailbox{Ref: ref, AccountRef: accountRef, Path: path, Name: path[len(path)-1]}
			if count, ok := totals[entry.ServerName]; ok && entry.Selectable && entry.Selected {
				row.LocalMessagesAvailable, row.MessageCount, row.UnreadCount = true, count.messages, count.unread
			}
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(left, right mail.Mailbox) int {
		if order := strings.Compare(left.AccountRef, right.AccountRef); order != 0 {
			return order
		}
		return slices.Compare(left.Path, right.Path)
	})
	return rows, nil
}

type mirrorMailboxTotals struct {
	messages, unread int
}

func (store *LinuxMirror) mailboxTotalsForCatalog(ctx context.Context, account string, catalog []mirrorCatalogEntry) (_ map[string]mirrorMailboxTotals, resultErr error) {
	names := selectedMirrorMailboxNames(catalog)
	if len(names) == 0 {
		return nil, nil
	}
	selected, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	rows, err := store.database.QueryContext(ctx, `SELECT b.server_name, count(m.uid),
count(m.uid) FILTER (WHERE `+mirrorStoredSearchColumns+` THEN m.flag_bits & 1 = 0
ELSE NOT EXISTS (SELECT 1 FROM json_each(m.flags) f WHERE lower(f.value) = '\seen') END)
FROM mirror_mailboxes b LEFT JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id
AND m.uid_validity = b.uid_validity AND m.present = 1
WHERE b.account_id = ? AND b.server_name IN (SELECT value FROM json_each(?))
AND b.catalog_state = 'listed' AND b.selectable = 1 GROUP BY b.id`, account, string(selected))
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	counts := make(map[string]mirrorMailboxTotals, len(names))
	for rows.Next() {
		var name string
		var totals mirrorMailboxTotals
		if err := rows.Scan(&name, &totals.messages, &totals.unread); err != nil {
			return nil, classifyMirrorError(err)
		}
		counts[name] = totals
	}
	return counts, classifyMirrorError(rows.Err())
}

func selectedMirrorMailboxNames(catalog []mirrorCatalogEntry) []string {
	var names []string
	for _, entry := range catalog {
		if entry.Selectable && entry.Selected {
			names = append(names, entry.ServerName)
		}
	}
	return names
}

type mirrorFirstRead struct {
	eligible, excluded, absent int
	lastAccount                string
	hasInventory               bool
}

func (hint *mirrorFirstRead) observe(profile accounts.Account) {
	if profile.Enabled && profile.IMAP != nil {
		hint.eligible++
		hint.lastAccount = profile.ID
	}
}

func (hint *mirrorFirstRead) observeInventory(box LinuxMirrorMailbox) {
	hint.hasInventory = hint.hasInventory || box.Inventory.Complete || box.Inventory.CheckpointUID != nil || (box.ObservedAt != nil && *box.ObservedAt > 0)
}

func (hint mirrorFirstRead) guidance(configured int) (string, string) {
	switch {
	case configured == 0:
		return "account_setup_required", "mailcli accounts setup"
	case hint.eligible == 0:
		return "no_enabled_receiving_account", "mailcli accounts list --json"
	case hint.excluded > 0 && hint.excluded+hint.absent == hint.eligible:
		return "mailbox_excluded", ""
	case hint.absent == hint.eligible:
		return "", ""
	case hint.eligible == 1:
		ref, err := mailref.EncodeAccount(hint.lastAccount)
		if err == nil {
			return "inventory_unobserved", "mailcli sync --account " + ref + " --json"
		}
	}
	return "inventory_unobserved", "mailcli sync --json"
}

func (gateway *LinuxReadGateway) readMailboxProfiles(selector, accountRef string) ([]accounts.Account, bool, error) {
	if strings.HasPrefix(selector, "mbx_") {
		box, err := mailref.DecodeMailbox(selector)
		if err != nil || !mailref.ValidUUID(box.AccountID) {
			return nil, false, mirrorInvalidReference("supply a valid Linux mailbox reference")
		}
		if accountRef != "" {
			required, err := gateway.readProfiles(accountRef)
			if err != nil {
				return nil, false, err
			}
			if required[0].ID != box.AccountID {
				return nil, false, &mail.ValidationError{Message: "mailbox ref does not belong to --account", Flag: "--account"}
			}
		}
		accountRef, err = mailref.EncodeAccount(box.AccountID)
		if err != nil {
			return nil, false, err
		}
	}
	profiles, err := gateway.readProfiles(accountRef)
	if err != nil {
		return nil, false, err
	}
	return profiles, accountRef != "", nil
}

// listMailboxes selects the list scope through snapshot, the page's read
// transaction, or nil when no mirror exists yet.
func (gateway *LinuxReadGateway) listMailboxes(ctx context.Context, snapshot mirrorQueryer, selector, accountRef string, hint *mirrorFirstRead) ([]LinuxMirrorMailbox, int, error) {
	profiles, explicit, err := gateway.readMailboxProfiles(selector, accountRef)
	if err != nil {
		return nil, 0, err
	}
	var boxes []LinuxMirrorMailbox
	matches, scoped := 0, 0
	unknownCatalog := false
	for _, profile := range profiles {
		hint.observe(profile)
		// Without an explicit account only enabled receiving profiles are
		// expected inventories; a send-only profile has none to complete.
		if !explicit && (!profile.Enabled || profile.IMAP == nil) {
			continue
		}
		if selector == "" {
			scoped++
		}
		var catalog []mirrorCatalogEntry
		if snapshot != nil {
			catalog, err = readCachedMirrorCatalog(ctx, snapshot, profile.ID)
			if err != nil {
				return nil, 0, err
			}
		}
		unknownCatalog = unknownCatalog || catalog == nil
		entry, err := recentMirrorMailbox(profile, catalog, selector)
		if errors.Is(err, ErrLinuxMirrorNotFound) {
			if catalog != nil && profile.Enabled && profile.IMAP != nil {
				hint.absent++
			}
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		matches++
		if selector != "" {
			scoped++
		}
		if !entry.Selected {
			if profile.Enabled && profile.IMAP != nil {
				hint.excluded++
			}
			continue
		}
		if !validMirrorName(entry.ServerName) {
			return nil, 0, errors.New("invalid Linux mailbox lookup")
		}
		box, err := readMirrorMailbox(ctx, snapshot, profile.ID, entry.ServerName)
		if errors.Is(err, ErrLinuxMirrorNotFound) {
			continue
		}
		if err != nil {
			return nil, 0, err
		}
		if box.Selectable {
			hint.observeInventory(box)
			boxes = append(boxes, box)
		}
	}
	if selector != "" && matches != 1 {
		if matches == 0 {
			if unknownCatalog {
				return boxes, scoped, nil
			}
			return nil, 0, operationError("not_found", "the selected mailbox is absent from the Linux mirror catalog")
		}
		return nil, 0, &mail.ValidationError{Message: "mailbox selection matches more than one account; pass --account", Flag: "--account"}
	}
	return boxes, scoped, nil
}

func (gateway *LinuxReadGateway) ListMessages(ctx context.Context, request mail.ListMessagesRequest) (_ mail.MessagePage, resultErr error) {
	page := mail.MessagePage{Messages: []mail.MessageSummary{}}
	if request.Limit < 1 || request.Limit > mail.MaximumPageLimit {
		return page, &mail.ValidationError{Message: "limit must be between 1 and 200"}
	}
	if err := gateway.load(ctx); err != nil {
		return page, err
	}
	// Scope selection, cursor fingerprint, rows and coverage read one
	// snapshot: a sync between them must not pair new rows with old coverage.
	var snapshot mirrorQueryer
	var transaction *sql.Tx
	if gateway.store != nil {
		if err := gateway.store.verifyFiles(ctx); err != nil {
			return page, err
		}
		var err error
		transaction, err = gateway.store.database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return page, classifyMirrorError(err)
		}
		defer func() {
			if err := transaction.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				resultErr = errors.Join(resultErr, classifyMirrorError(err))
			}
		}()
		snapshot = transaction
	}
	var hint mirrorFirstRead
	boxes, scoped, err := gateway.listMailboxes(ctx, snapshot, request.MailboxRef, request.AccountRef, &hint)
	if err != nil {
		return page, err
	}
	slices.SortFunc(boxes, func(left, right LinuxMirrorMailbox) int {
		if left.ID < right.ID {
			return -1
		}
		if left.ID > right.ID {
			return 1
		}
		return 0
	})
	byID := make(map[int64]LinuxMirrorMailbox, len(boxes))
	type generation struct {
		Mailbox int64  `json:"id"`
		Valid   uint32 `json:"generation"`
	}
	keys := make([]generation, 0, len(boxes))
	for _, box := range boxes {
		byID[box.ID] = box
		keys = append(keys, generation{Mailbox: box.ID, Valid: box.UIDValidity})
	}
	selected, err := json.Marshal(keys)
	if err != nil {
		return page, err
	}
	scope := sha256.Sum256(fmt.Appendf(nil, "%s\x00%s\x00%s\x00%s", gateway.identity.ReferenceEpoch, request.AccountRef, request.MailboxRef, selected))
	fingerprint := hex.EncodeToString(scope[:])
	cursor, err := gateway.decodeReadCursor("lcur_", request.Cursor, fingerprint, linuxListCursorVersion, listCursorDateNull)
	if err != nil {
		return page, err
	}
	if len(boxes) == 0 {
		page.LocalCoverage = linuxListCoverage(boxes, scoped, time.Now())
		page.LocalCoverage.Reason, page.LocalCoverage.SuggestedCommand = hint.guidance(len(gateway.profiles.Accounts))
		return page, nil
	}
	clause, args := "", []any{string(selected)}
	if cursor != nil {
		if cursor.Flags&listCursorDateNull != 0 {
			clause = ` AND m.internal_date IS NULL AND (m.mailbox_id, m.uid) < (?, ?)`
			args = append(args, cursor.RowID, cursor.ExpectedIMAPUID)
		} else {
			clause = ` AND ((m.internal_date, m.mailbox_id, m.uid) < (?, ?, ?) OR m.internal_date IS NULL)`
			args = append(args, cursor.DateReceived, cursor.RowID, cursor.ExpectedIMAPUID)
		}
	}
	args = append(args, request.Limit+1)
	if gateway.beforeListRows != nil {
		gateway.beforeListRows()
	}
	// One mailbox binds its account, id and generation directly, so SQLite
	// walks mirror_memberships_mailbox_date in order instead of sorting every
	// membership the JSON scope join produces.
	scopeSQL := `json_each(?) j JOIN mirror_mailboxes b ON b.id = json_extract(j.value, '$.id')
AND b.uid_validity = json_extract(j.value, '$.generation') AND b.catalog_state = 'listed' AND b.selectable = 1`
	if len(boxes) == 1 {
		scopeSQL = `mirror_mailboxes b`
		clause = ` AND b.id = ? AND b.uid_validity = ? AND b.catalog_state = 'listed' AND b.selectable = 1
AND m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ?` + clause
		args = append([]any{boxes[0].ID, boxes[0].UIDValidity, boxes[0].AccountID, boxes[0].ID, boxes[0].UIDValidity}, args[1:]...)
	}
	rows, err := transaction.QueryContext(ctx, `SELECT `+mirrorReadRowColumns+", "+gateway.store.attachmentCountSQL()+`
FROM `+scopeSQL+`
JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity
WHERE m.present = 1`+clause+` ORDER BY m.internal_date DESC, m.mailbox_id DESC, m.uid DESC LIMIT ?`, args...)
	if err != nil {
		return page, classifyMirrorError(err)
	}
	page, err = gateway.readListPage(rows, byID, request.Limit, fingerprint)
	page.LocalCoverage = linuxListCoverage(boxes, scoped, time.Now())
	if err == nil && len(page.Messages) == 0 && !hint.hasInventory {
		page.LocalCoverage.Reason, page.LocalCoverage.SuggestedCommand = hint.guidance(len(gateway.profiles.Accounts))
	}
	return page, err
}

func linuxListCoverage(boxes []LinuxMirrorMailbox, scoped int, now time.Time) *mail.MessageListCoverage {
	coverage := &mail.MessageListCoverage{ScopedInventories: scoped}
	var oldest time.Time
	for _, box := range boxes {
		if box.ObservedAt == nil || *box.ObservedAt <= 0 {
			continue
		}
		observed := time.Unix(*box.ObservedAt, 0).UTC()
		if observed.After(now) {
			continue
		}
		coverage.ObservedInventories++
		if box.Inventory.Complete {
			coverage.CompleteInventories++
		}
		if oldest.IsZero() || observed.Before(oldest) {
			oldest = observed
		}
	}
	if oldest.IsZero() {
		coverage.State = "unobserved"
		return coverage
	}
	age := now.Sub(oldest)
	seconds := int64(age / time.Second)
	coverage.AgeSeconds = &seconds
	coverage.OldestObservedAt = oldest.Format(time.RFC3339)
	switch {
	case coverage.CompleteInventories < scoped:
		coverage.State = "partial"
	case age > linuxInventoryFreshnessAge:
		coverage.State = "stale"
	default:
		coverage.State = "fresh"
	}
	return coverage
}

const mirrorReadRowColumns = `m.account_id, m.mailbox_id, m.uid_validity, m.uid, m.internal_date,
m.flags, m.message_id, m.headers, m.declared_octets, m.header_partial`

func readMirrorRow(rows interface{ Scan(...any) error }, extra ...any) (LinuxMirrorMembership, error) {
	var row LinuxMirrorMembership
	var flags string
	columns := []any{&row.Key.AccountID, &row.Key.MailboxID, &row.Key.UIDValidity, &row.Key.UID, &row.Header.InternalDate,
		&flags, &row.Header.MessageID, &row.Header.Headers, &row.Header.DeclaredOctets, &row.Header.HeaderPartial, &row.AttachmentCount}
	err := rows.Scan(append(columns, extra...)...)
	if err != nil {
		return row, err
	}
	row.Header.UID = row.Key.UID
	return row, json.Unmarshal([]byte(flags), &row.Header.Flags)
}

func (gateway *LinuxReadGateway) readListPage(rows *sql.Rows, boxes map[int64]LinuxMirrorMailbox, limit int, scope string) (page mail.MessagePage, resultErr error) {
	defer func() { resultErr = errors.Join(resultErr, classifyMirrorError(rows.Close())) }()
	page.Messages = make([]mail.MessageSummary, 0, limit)
	var last LinuxMirrorMembership
	for rows.Next() {
		if len(page.Messages) == limit {
			var err error
			page.NextCursor, err = gateway.makeReadCursor("lcur_", scope, linuxListCursorVersion, last, 0)
			return page, err
		}
		row, err := readMirrorRow(rows)
		if err != nil {
			return page, err
		}
		summary, err := gateway.memberSummary(boxes[row.Key.MailboxID], row)
		if err != nil {
			return page, err
		}
		page.Messages = append(page.Messages, summary)
		last = row
	}
	return page, classifyMirrorError(rows.Err())
}

func (gateway *LinuxReadGateway) memberSummary(box LinuxMirrorMailbox, row LinuxMirrorMembership) (mail.MessageSummary, error) {
	ref, err := gateway.localRef(box, row)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	profile, err := gateway.profiles.Find(row.Key.AccountID)
	if err != nil {
		return mail.MessageSummary{}, mirrorStaleReference()
	}
	return gateway.targetSummary(mirrorReadTarget{ref: ref, profile: profile, path: mirrorReadPath(box), member: row, memberKnown: true})
}

func mirrorMessageSummary(ref string, header LinuxMirrorHeader) mail.MessageSummary {
	seen := hasServerFlag(header.Flags, `\Seen`)
	metadata := mail.NewMessageFromHeader(ref, header.Headers, seen)
	summary := mail.MessageSummary{Ref: ref, MessageID: header.MessageID, Subject: metadata.Subject, Sender: metadata.Sender,
		DateSent: metadata.DateSent, Read: seen, Flagged: hasServerFlag(header.Flags, `\Flagged`), Deleted: hasServerFlag(header.Flags, `\Deleted`),
		Junk: serverJunkClassification(header.Flags)}
	if header.InternalDate != nil {
		summary.DateReceived = time.Unix(*header.InternalDate, 0).UTC().Format(time.RFC3339)
	}
	if header.DeclaredOctets != nil {
		summary.Size = *header.DeclaredOctets
	}
	return summary
}

func (gateway *LinuxReadGateway) makeReadCursor(prefix, scope string, version byte, row LinuxMirrorMembership, flags uint8) (string, error) {
	cursor := mailref.CompactPayload{StoreUUID: gateway.identity.StoreID, Fingerprint: scope,
		RowID: row.Key.MailboxID, ExpectedIMAPUID: row.Key.UID, Flags: flags}
	if row.Header.InternalDate == nil {
		cursor.Flags |= listCursorDateNull
	} else {
		cursor.DateReceived = *row.Header.InternalDate
	}
	return mailref.EncodeCompactTokenPayload(prefix, &cursor, version)
}

func (gateway *LinuxReadGateway) decodeReadCursor(prefix, value, scope string, version byte, flagMask uint8) (*mailref.CompactPayload, error) {
	if value == "" {
		return nil, nil
	}
	invalid := &mail.ValidationError{Code: "invalid_cursor", Message: "the cursor does not match this Linux store and listing scope"}
	payload, err := mailref.DecodeTokenPayload(prefix, value)
	if err != nil {
		return nil, invalid
	}
	cursor, err := mailref.DecodeCompactPayload(payload, version)
	if err != nil || cursor.StoreUUID != gateway.identity.StoreID || cursor.Fingerprint != scope ||
		cursor.RowID < 1 || cursor.ExpectedIMAPUID == 0 || cursor.Flags&^flagMask != 0 {
		return nil, invalid
	}
	return cursor, nil
}
