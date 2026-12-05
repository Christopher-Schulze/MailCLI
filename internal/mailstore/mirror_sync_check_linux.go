//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

const linuxCheckUIDWindows = 64
const linuxUIDComparisonIncompleteCode = "uid_comparison_incomplete"

var errLinuxCheckBudget = errors.New("bounded Linux UID comparison requires another observation")

// CheckAccount compares server and local identities without fetching message
// bodies or publishing an observation. An absent local mirror is a zero-row
// view, so a freshly configured account can still be checked.
//
// A request with MailboxRef checks only that mailbox; its Cursor continues a
// comparison an earlier call stopped at the per-invocation bound.
func (store *LinuxMirror) CheckAccount(ctx context.Context, client *imapclient.Client, profile accounts.Account,
	config transport.ImapConfig, request mail.SyncCheckRequest) (mail.SyncCheckResult, error) {
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		return mail.SyncCheckResult{}, err
	}
	result := mail.SyncCheckResult{AccountRef: ref, Mailboxes: []mail.MailboxDelta{}}
	var resume *mirrorCheckCursor
	if request.Cursor != "" {
		cursor, err := decodeMirrorCheckCursor(request.Cursor)
		if err != nil || request.MailboxRef == "" || cursor.account != mirrorCheckAccountDigest(profile.ID) {
			return result, mail.ErrSyncCheckCursor
		}
		resume = &cursor
	}
	if store != nil {
		if err := verifyMirrorCatalogScope(ctx, store.database, profile); err != nil {
			return result, err
		}
	}
	listed, listErr := client.ListMirrorMailboxes(ctx, config)
	if listErr != nil {
		if len(listed) == 0 {
			return result, listErr
		}
		result.Failures = append(result.Failures, mail.SyncCheckFailure{
			Account: ref, Code: "mailbox_catalog_incomplete", Message: "The IMAP server supplied only a partial mailbox catalog.",
		})
	}
	catalog, err := buildMirrorCatalog(listed, profile.MailboxPolicy)
	if err != nil {
		return result, err
	}
	if request.MailboxRef != "" {
		entry, err := recentMirrorMailbox(profile, catalog.entries, request.MailboxRef)
		if err != nil {
			return result, errors.Join(err, listErr)
		}
		row, err := store.compareMirrorMailbox(ctx, client, profile, config, ref, entry, resume)
		if errors.Is(err, mail.ErrSyncCheckCursor) {
			return result, mail.ErrSyncCheckCursor
		}
		// A continuation of a check over a partial catalog would hide that gap.
		if listErr != nil && row.Linux != nil {
			row.Linux.ResumeCursor = ""
		}
		if err != nil {
			code, message := mirrorCheckFailure(err)
			result.Failures = append(result.Failures, mail.SyncCheckFailure{
				Account: ref, Mailbox: entry.ServerName, Code: code, Message: message,
			})
		}
		result.Mailboxes = append(result.Mailboxes, row)
		finishSyncCheck(&result)
		return result, nil
	}
	if listErr == nil {
		for _, missing := range catalog.unmatchedInclude {
			result.Failures = append(result.Failures, mail.SyncCheckFailure{
				Account: ref, Mailbox: missing, Code: "not_found", Message: "Configured mailbox was absent from the complete IMAP catalog.",
			})
		}
	}
	for _, entry := range catalog.selected {
		row, err := store.compareMirrorMailbox(ctx, client, profile, config, ref, entry, nil)
		if listErr != nil && row.Linux != nil {
			row.Linux.ResumeCursor = ""
		}
		if err != nil {
			code, message := mirrorCheckFailure(err)
			result.Failures = append(result.Failures, mail.SyncCheckFailure{
				Account: ref, Mailbox: entry.ServerName, Code: code, Message: message,
			})
		}
		result.Mailboxes = append(result.Mailboxes, row)
	}
	if store != nil && listErr == nil {
		localOnly, err := store.compareUnlistedMirrorMailboxes(ctx, profile, catalog.entries, ref)
		result.Mailboxes = append(result.Mailboxes, localOnly...)
		if err != nil {
			code, message := mirrorCheckFailure(err)
			result.Failures = append(result.Failures, mail.SyncCheckFailure{Account: ref, Code: code, Message: message})
		}
	}
	finishSyncCheck(&result)
	return result, nil
}

func (store *LinuxMirror) compareUnlistedMirrorMailboxes(ctx context.Context, profile accounts.Account,
	listed []mirrorCatalogEntry, accountRef string) (_ []mail.MailboxDelta, resultErr error) {
	known := make(map[string]struct{}, len(listed))
	for _, entry := range listed {
		known[entry.ServerName] = struct{}{}
	}
	rows, err := store.database.QueryContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND selectable = 1 AND catalog_state = 'listed'
ORDER BY server_name LIMIT ?`, profile.ID, imapclient.MaxListOperationMailboxes+1)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	var missing []mail.MailboxDelta
	processed := 0
	for rows.Next() {
		processed++
		if processed > imapclient.MaxListOperationMailboxes {
			return missing, errLinuxCheckBudget
		}
		mailbox, err := scanMirrorMailbox(rows)
		if err != nil {
			return missing, err
		}
		if _, exists := known[mailbox.ServerName]; exists {
			continue
		}
		entry := mirrorCatalogEntry{ServerName: mailbox.ServerName, DisplayPath: mailbox.DisplayPath, Delimiter: mailbox.Delimiter}
		inScope := len(profile.MailboxPolicy.Include) == 0 || slices.ContainsFunc(profile.MailboxPolicy.Include,
			func(selector string) bool { return matchesMirrorMailbox(entry, selector) })
		excluded := slices.ContainsFunc(profile.MailboxPolicy.Exclude, func(selector string) bool { return matchesMirrorMailbox(entry, selector) })
		if !inScope || excluded {
			continue
		}
		counts, err := store.mirrorCounts(ctx, mailbox)
		if err != nil {
			return missing, err
		}
		path := mirrorRefPath(entry)
		ref, err := mailref.EncodeMailbox(profile.ID, path)
		if err != nil {
			return missing, err
		}
		match := counts.headers == 0
		missing = append(missing, mail.MailboxDelta{
			AccountRef: accountRef, MailboxRef: ref, Name: path[len(path)-1], Path: path, ServerName: mailbox.ServerName,
			State: mail.MailboxDeltaStateLocalOnly, LocalMessagesAvailable: true, LocalMessages: counts.headers,
			ServerMessagesAvailable: true, Delta: -counts.headers, IdentityMatches: &match,
		})
	}
	return missing, classifyMirrorError(rows.Err())
}

func (store *LinuxMirror) compareMirrorMailbox(ctx context.Context, client *imapclient.Client, profile accounts.Account,
	config transport.ImapConfig, ref string, entry mirrorCatalogEntry, resume *mirrorCheckCursor) (mail.MailboxDelta, error) {
	path := mirrorRefPath(entry)
	mailboxRef, err := mailref.EncodeMailbox(profile.ID, path)
	if err != nil {
		return mail.MailboxDelta{}, err
	}
	row := mail.MailboxDelta{
		MailboxRef: mailboxRef, AccountRef: ref, Path: path, Name: path[len(path)-1], ServerName: entry.ServerName,
		State: mail.MailboxDeltaStateUnresolved,
		Linux: &mail.LinuxSyncMailboxReport{ServerName: entry.ServerName, DisplayPath: path,
			ComparedThroughUID: new(uint32), ComparedUpperUID: new(uint32)},
	}
	var mailbox LinuxMirrorMailbox
	if store != nil {
		mailbox, err = store.Mailbox(ctx, profile.ID, entry.ServerName)
		if err != nil && !errors.Is(err, ErrLinuxMirrorNotFound) {
			return row, err
		}
	}
	// A cursor for another local mailbox identity fails before STATUS and EXAMINE.
	if resume != nil && (mailbox.ID != resume.mailboxID || mailbox.UIDValidity != resume.uidValidity) {
		return row, mail.ErrSyncCheckCursor
	}
	status, err := client.CheckStatus(ctx, config, entry.ServerName)
	if err != nil {
		row.State = mail.MailboxDeltaStateInaccessible
		return row, err
	}
	err = client.WithMirrorMailbox(ctx, config, entry.ServerName, imapclient.MirrorObserveOnly,
		imapclient.MirrorCheckpoint{}, func(remote *imapclient.MirrorMailbox) error {
			selection := remote.Selection()
			row.Linux.UIDValidity, row.Linux.UIDNext = selection.UIDValidity, selection.UIDNext
			row.Linux.Protocol, row.Linux.ServerMessages = string(selection.Protocol), &selection.Exists
			row.ServerMessages, row.ServerMessagesAvailable = int(selection.Exists), true
			if status.UIDValidity != selection.UIDValidity || status.UIDNext != selection.UIDNext || status.Messages != int(selection.Exists) {
				return ErrLinuxMirrorStale
			}
			row.Unseen = status.Unseen
			if selection.UIDNext > 0 {
				*row.Linux.ComparedUpperUID = selection.UIDNext - 1
			}
			if resume != nil && (selection.UIDValidity != resume.uidValidity || resume.upper >= selection.UIDNext) {
				return mail.ErrSyncCheckCursor
			}
			if mailbox.ID == 0 {
				match := selection.Exists == 0
				row.State, row.LocalMessagesAvailable, row.IdentityMatches = mail.MailboxDeltaStateServerOnly, true, &match
				row.Delta = row.ServerMessages
				row.Linux.Gap = "local_inventory_empty"
				return nil
			}
			if mailbox.UIDValidity != selection.UIDValidity {
				row.Linux.Gap = "uidvalidity_changed"
				return ErrLinuxMirrorStale
			}
			return store.compareMirrorSnapshot(ctx, mailbox, remote, &row, resume)
		})
	return row, err
}

type mirrorComparisonSnapshot struct {
	mailbox  LinuxMirrorMailbox
	counts   mirrorMailboxCounts
	uids     []uint32
	revision mirrorCheckRevision
}

// mirrorCheckRevision changes whenever a value sync --check reads for one
// mailbox may have changed, and not for writes that touch only other
// accounts: the account's scoped search revision (memberships, mailbox
// identity columns, sources, catalog, documents), the mailbox row revision
// (observation fields) and the global index generation (indexed count).
// Schemas before the scoped revision fall back to the global revision.
type mirrorCheckRevision struct {
	global, account, mailbox, indexGeneration int64
}

// readMirrorCheckRevision includes the global index_generation although it is
// not account-scoped: the indexed count of every mailbox is computed against
// it (m.index_generation = i.index_generation in readMirrorCounts), and only
// RefreshSearchIndex with rebuild raises it, which invalidates every count.
func readMirrorCheckRevision(ctx context.Context, database mirrorQueryer, mailbox LinuxMirrorMailbox) (mirrorCheckRevision, error) {
	var revision mirrorCheckRevision
	var version int
	if err := database.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return revision, classifyMirrorError(err)
	}
	if version < mirrorScopedSearchVersion {
		err := database.QueryRowContext(ctx, "SELECT search_revision FROM mirror_identity WHERE singleton = 1").Scan(&revision.global)
		return revision, classifyMirrorError(err)
	}
	err := database.QueryRowContext(ctx, `SELECT a.search_revision, b.revision, i.index_generation
FROM mirror_accounts a JOIN mirror_mailboxes b ON b.account_id = a.id CROSS JOIN mirror_identity i
WHERE a.id = ? AND b.id = ? AND i.singleton = 1`, mailbox.AccountID, mailbox.ID).Scan(&revision.account, &revision.mailbox, &revision.indexGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return revision, ErrLinuxMirrorStale
	}
	return revision, classifyMirrorError(err)
}

// confirmMirrorComparison rejects a snapshot whose checked mailbox changed
// while the remote side was compared.
func (store *LinuxMirror) confirmMirrorComparison(ctx context.Context, snapshot mirrorComparisonSnapshot) error {
	if err := store.verifyFiles(ctx); err != nil {
		return classifyMirrorError(err)
	}
	confirmed, err := readMirrorCheckRevision(ctx, store.database, snapshot.mailbox)
	if errors.Is(err, ErrLinuxMirrorStale) || err == nil && confirmed != snapshot.revision {
		return ErrLinuxMirrorStale
	}
	return err
}

// compareMirrorSnapshot compares the UIDs below the selection's UIDNEXT, or
// for a continuation exactly the UIDs below the cursor's position, and keeps
// the first call's upper bound in the row.
func (store *LinuxMirror) compareMirrorSnapshot(ctx context.Context, mailbox LinuxMirrorMailbox,
	remote *imapclient.MirrorMailbox, row *mail.MailboxDelta, resume *mirrorCheckCursor) error {
	below := remote.Selection().UIDNext
	var through uint32
	if resume != nil {
		below, through = resume.nextBelow, resume.nextBelow
		*row.Linux.ComparedUpperUID = resume.upper
	}
	snapshot, err := store.readMirrorComparison(ctx, mailbox, below, row.ServerMessages)
	if err != nil {
		return err
	}
	if resume != nil && snapshot.revision != resume.revision {
		return mail.ErrSyncCheckCursor
	}
	delta := row.ServerMessages - snapshot.counts.headers
	var matches bool
	var compareErr error
	if delta == 0 {
		matches, through, compareErr = compareMirrorUIDs(ctx, snapshot.uids, remote, below, through)
		if compareErr != nil && ctx.Err() != nil {
			return compareErr
		}
	} else {
		through = 0
	}
	if err := store.confirmMirrorComparison(ctx, snapshot); err != nil {
		if errors.Is(err, ErrLinuxMirrorStale) {
			row.Linux.Gap = "mailbox_observation_changed"
		}
		return err
	}
	current, counts := snapshot.mailbox, snapshot.counts
	row.LocalMessagesAvailable, row.LocalMessages = true, counts.headers
	row.State, row.Delta = mail.MailboxDeltaStateMatched, delta
	row.Linux.ObservedUnix, row.Linux.InventoryComplete = current.ObservedAt, current.Inventory.Complete
	row.Linux.HeaderCount, row.Linux.OldestUID, row.Linux.NewestUID = counts.headers, counts.lowestUID, counts.highestUID
	row.Linux.RawComplete, row.Linux.RawPending, row.Linux.RawDeferred = counts.rawComplete, counts.rawMissing, counts.deferred
	row.Linux.RawOversize, row.Linux.RawUnavailable, row.Linux.Indexed = counts.oversize, counts.unavailable, counts.indexed
	row.Linux.RawMissing, row.Linux.RawCorrupt, row.Linux.RawInaccessible = counts.missingBlob, counts.corrupt, counts.inaccessible
	row.Linux.Gap = mirrorSyncGap(nil, *row.Linux)
	*row.Linux.ComparedThroughUID = through
	if errors.Is(compareErr, errLinuxCheckBudget) && through > 1 {
		row.Linux.ResumeCursor = encodeMirrorCheckCursor(mirrorCheckCursor{
			account: mirrorCheckAccountDigest(current.AccountID), mailboxID: current.ID, uidValidity: current.UIDValidity,
			revision: snapshot.revision, upper: *row.Linux.ComparedUpperUID, nextBelow: through,
		})
	}
	if compareErr != nil {
		return compareErr
	}
	row.IdentityMatches = &matches
	return nil
}

func (store *LinuxMirror) readMirrorComparison(ctx context.Context, mailbox LinuxMirrorMailbox, upper uint32, serverCount int) (
	snapshot mirrorComparisonSnapshot, resultErr error) {
	connection, err := store.database.Conn(ctx)
	if err != nil {
		return snapshot, err
	}
	defer func() { resultErr = errors.Join(resultErr, connection.Close()) }()
	if _, err := connection.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return snapshot, classifyMirrorError(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_, err := connection.ExecContext(cleanup, "ROLLBACK")
		resultErr = errors.Join(resultErr, classifyMirrorError(err))
	}()
	snapshot.mailbox, err = scanMirrorMailbox(connection.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND id = ?`, mailbox.AccountID, mailbox.ID))
	if err != nil || snapshot.mailbox.Revision != mailbox.Revision || snapshot.mailbox.UIDValidity != mailbox.UIDValidity {
		return snapshot, errors.Join(ErrLinuxMirrorStale, err)
	}
	snapshot.counts, err = readMirrorCounts(ctx, connection, snapshot.mailbox)
	if err != nil {
		return snapshot, err
	}
	if snapshot.revision, err = readMirrorCheckRevision(ctx, connection, snapshot.mailbox); err != nil {
		return snapshot, err
	}
	if serverCount != 0 && snapshot.counts.headers == serverCount {
		snapshot.uids, err = readMirrorComparisonUIDs(ctx, connection, snapshot.mailbox, upper, serverCount)
	}
	return snapshot, err
}

func readMirrorComparisonUIDs(ctx context.Context, connection *sql.Conn, mailbox LinuxMirrorMailbox,
	upper uint32, count int) (_ []uint32, resultErr error) {
	const limit = linuxCheckUIDWindows*LinuxMirrorInventoryBatch + 1
	rows, err := connection.QueryContext(ctx, `SELECT uid FROM mirror_memberships
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid < ? AND present = 1
ORDER BY uid DESC LIMIT ?`, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, upper, limit)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	known := make([]uint32, 0, min(count, limit))
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		known = append(known, uid)
	}
	return known, classifyMirrorError(rows.Err())
}

// compareMirrorUIDs compares the server UIDs below before, newest first, in
// at most linuxCheckUIDWindows windows against known (descending local UIDs
// below before). It returns the lowest UID through which both sides were
// confirmed identical, starting from through; 1 once the base is reached.
func compareMirrorUIDs(ctx context.Context, known []uint32, remote *imapclient.MirrorMailbox, before, through uint32) (bool, uint32, error) {
	for range linuxCheckUIDWindows {
		batch, err := remote.Inventory(ctx, before, 0, LinuxMirrorInventoryBatch, imapclient.MirrorUIDsOnly)
		if err != nil {
			return false, through, err
		}
		for _, found := range slices.Backward(batch.Entries) {
			if len(known) == 0 || known[0] != found.UID {
				return false, through, nil
			}
			known = known[1:]
		}
		if batch.ReachedBase {
			if len(known) != 0 {
				return false, through, nil
			}
			if err := remote.VerifyInventory(ctx); err != nil {
				return false, 0, err
			}
			return true, 1, nil
		}
		before = batch.Entries[0].UID
		through = before
	}
	return false, through, errLinuxCheckBudget
}

type mirrorUIDReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// visibleMirrorUIDsQuery looks up exactly the given UIDs through the
// membership primary key, so local rows between them cannot crowd them out.
const visibleMirrorUIDsQuery = `SELECT uid FROM mirror_memberships WHERE account_id = ? AND mailbox_id = ?
AND uid_validity = ? AND present = 1 AND uid IN (SELECT value FROM json_each(?))`

// visibleMirrorUIDs returns the subset of uids with a present local
// membership; uids is the bounded server inventory window.
func visibleMirrorUIDs(ctx context.Context, database mirrorUIDReader, mailbox LinuxMirrorMailbox, uids []uint32) (_ map[uint32]struct{}, resultErr error) {
	encoded, err := json.Marshal(uids)
	if err != nil {
		return nil, err
	}
	rows, err := database.QueryContext(ctx, visibleMirrorUIDsQuery, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, string(encoded))
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	known := make(map[uint32]struct{})
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		known[uid] = struct{}{}
	}
	return known, rows.Err()
}

func mirrorCheckFailure(err error) (code, message string) {
	switch {
	case errors.Is(err, errLinuxCheckBudget):
		return linuxUIDComparisonIncompleteCode, "The selected mailbox exceeds the bounded UID comparison."
	case errors.Is(err, ErrLinuxMirrorStale):
		return CodeLinuxMirrorChanged, "The mailbox changed before its identity could be compared."
	default:
		if code := transport.ErrorCode(err); code != "" {
			return code, err.Error()
		}
		return "operation_failed", err.Error()
	}
}

// newMessagesServerScope returns the scope of the server refs that
// NewAccountMessages issues, resolved like every reader resolves it, and
// whether the local mirror may be compared (store present and bound to the
// profile's receiving endpoint). A mirror bound to another receiving identity
// returns the scope together with errMirrorReceivingScope.
func (store *LinuxMirror) newMessagesServerScope(ctx context.Context, paths statepaths.Paths, profile accounts.Account) (mailref.ServerScope, bool, error) {
	storeID, err := paths.ReadStoreID(ctx)
	if err != nil {
		return mailref.ServerScope{}, false, err
	}
	identity, err := linuxReferenceIdentity(ctx, paths, store, storeID)
	if err != nil {
		return mailref.ServerScope{}, false, err
	}
	scope := mailref.ServerScope{StoreUUID: identity.StoreID, ReferenceEpoch: identity.ReferenceEpoch, Endpoint: mirrorReceivingScope(profile.IMAP)}
	if store == nil {
		return scope, false, nil
	}
	if err := verifyMirrorCatalogScope(ctx, store.database, profile); err != nil {
		if !errors.Is(err, errMirrorReceivingScope) {
			return mailref.ServerScope{}, false, err
		}
		return scope, false, err
	}
	return scope, true, nil
}

// NewAccountMessages compares the bounded recent server window with local
// membership. The returned server refs remain readable before synchronization.
func (store *LinuxMirror) NewAccountMessages(ctx context.Context, paths statepaths.Paths, client *imapclient.Client, profile accounts.Account,
	config transport.ImapConfig, request mail.NewMessagesRequest) (mail.NewMailbox, error) {
	if request.Limit < 1 || request.Limit > mail.MaximumNewMessagesLimit {
		return mail.NewMailbox{}, errors.New("invalid Linux recent message limit")
	}
	scope, compareLocal, err := store.newMessagesServerScope(ctx, paths, profile)
	foreignIdentity := errors.Is(err, errMirrorReceivingScope)
	if err != nil && !foreignIdentity {
		return mail.NewMailbox{}, err
	}
	listed, err := client.ListMailboxes(ctx, config)
	if err != nil {
		return mail.NewMailbox{}, err
	}
	catalog, err := buildMirrorCatalog(listed, accounts.MailboxPolicy{})
	if err != nil {
		return mail.NewMailbox{}, err
	}
	entry, err := recentMirrorMailbox(profile, catalog.entries, request.MailboxRef)
	if err != nil {
		return mail.NewMailbox{}, err
	}
	scope.MailboxName = entry.ServerName
	path := mirrorRefPath(entry)
	mailboxRef, err := mailref.EncodeMailbox(profile.ID, path)
	if err != nil {
		return mail.NewMailbox{}, err
	}
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		return mail.NewMailbox{}, err
	}
	result := mail.NewMailbox{
		AccountRef: accountRef, MailboxRef: mailboxRef, Name: path[len(path)-1],
		State: mail.NewMailboxStateChecked, MatchedBy: mail.NewMatchedByUID, Messages: []mail.NewMessage{},
	}
	if foreignIdentity {
		// The mirror holds another receiving identity's mail, so its absence
		// proves nothing; the scanned window stays listed but unverified.
		result.State, result.Reason = mail.NewMailboxStateUnresolved, errMirrorReceivingScope.Message
	}
	var mailbox LinuxMirrorMailbox
	if compareLocal {
		mailbox, err = store.Mailbox(ctx, profile.ID, entry.ServerName)
		if err != nil && !errors.Is(err, ErrLinuxMirrorNotFound) {
			return result, err
		}
	}
	err = client.WithMirrorMailbox(ctx, config, entry.ServerName, imapclient.MirrorObserveOnly, imapclient.MirrorCheckpoint{},
		func(remote *imapclient.MirrorMailbox) error {
			selection := remote.Selection()
			batch, err := remote.Inventory(ctx, 0, 0, 100, imapclient.MirrorHeaders)
			if err != nil {
				return err
			}
			result.ServerMessages, result.ScannedMessages = int(selection.Exists), len(batch.Entries)
			result.WindowLimited = result.ScannedMessages < result.ServerMessages
			var known map[uint32]struct{}
			if mailbox.ID != 0 && mailbox.UIDValidity != selection.UIDValidity {
				result.State, result.Reason = mail.NewMailboxStateUIDValidityChange, "The local mirror has a different mailbox generation."
			} else if mailbox.ID != 0 && len(batch.Entries) != 0 {
				uids := make([]uint32, 0, len(batch.Entries))
				for _, entry := range batch.Entries {
					uids = append(uids, entry.UID)
				}
				known, err = visibleMirrorUIDs(ctx, store.database, mailbox, uids)
				if err != nil {
					return err
				}
			}
			for index := len(batch.Entries) - 1; index >= 0; index-- {
				item := batch.Entries[index]
				if _, exists := known[item.UID]; exists {
					continue
				}
				result.NewCount++
				if len(result.Messages) >= request.Limit {
					result.Truncated = true
					continue
				}
				ref, err := mailref.EncodeServer(mailref.Server{
					AccountID: profile.ID, MailboxPath: path, UIDValidity: selection.UIDValidity, UID: item.UID, Scope: &scope,
				})
				if err != nil {
					return err
				}
				seen := slices.ContainsFunc(item.Flags, func(flag string) bool { return strings.EqualFold(flag, "\\Seen") })
				result.Messages = append(result.Messages, mail.NewMessageFromHeader(ref, item.Header, seen))
			}
			if mailbox.ID != 0 {
				current, err := store.Mailbox(ctx, mailbox.AccountID, mailbox.ServerName)
				if err != nil || current.Revision != mailbox.Revision {
					return errors.Join(ErrLinuxMirrorStale, err)
				}
			}
			return nil
		})
	return result, err
}

func recentMirrorMailbox(profile accounts.Account, entries []mirrorCatalogEntry, selector string) (mirrorCatalogEntry, error) {
	if selector == "" {
		selector = "inbox"
	}
	var selection mailref.Mailbox
	if strings.HasPrefix(selector, "mbx_") {
		var err error
		selection, err = mailref.DecodeMailbox(selector)
		if err != nil || selection.AccountID != profile.ID {
			return mirrorCatalogEntry{}, errors.Join(ErrLinuxMirrorNotFound, err)
		}
	}
	role, override := mirrorRecentRole(profile.MailboxPolicy.Roles, selector)
	var match mirrorCatalogEntry
	for _, entry := range entries {
		if !entry.Selectable {
			continue
		}
		matched := matchesMirrorMailbox(entry, selector)
		switch {
		case len(selection.Path) != 0:
			matched = slices.Equal(mirrorRefPath(entry), selection.Path)
		case override != "":
			matched = matchesMirrorMailbox(entry, override)
		case role != "":
			matched = matched || slices.ContainsFunc(entry.Roles, func(value string) bool { return strings.EqualFold(value, role) })
		}
		if matched {
			if match.ServerName != "" {
				return mirrorCatalogEntry{}, errors.New("the Linux mailbox selector matched multiple IMAP mailboxes")
			}
			match = entry
		}
	}
	if match.ServerName == "" {
		return mirrorCatalogEntry{}, ErrLinuxMirrorNotFound
	}
	return match, nil
}

func mirrorRecentRole(roles accounts.MailboxRoles, selector string) (string, string) {
	switch strings.ToLower(selector) {
	case "sent":
		return "\\Sent", roles.Sent
	case "trash":
		return "\\Trash", roles.Trash
	case "drafts":
		return "\\Drafts", roles.Drafts
	case "junk":
		return "\\Junk", roles.Junk
	case "archive":
		return "\\Archive", roles.Archive
	default:
		return "", ""
	}
}

func mirrorRefPath(entry mirrorCatalogEntry) []string {
	if len(entry.DisplayPath) == 0 {
		return []string{entry.ServerName}
	}
	return entry.DisplayPath
}
