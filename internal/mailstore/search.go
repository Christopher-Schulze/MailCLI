package mailstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

const (
	// searchWorkerCount workers each resolve, open, validate and scan one
	// body-search candidate at a time. Measured on the 603-message fixture,
	// a full scan stops improving above 4 workers.
	searchWorkerCount = 4
	// envelopeIndexConnections gives every search worker its own read
	// connection plus one for the candidate stream and the caller.
	envelopeIndexConnections = searchWorkerCount + 1
	// minimumSearchBatchSize is the smallest batch scanned at once. Batches
	// follow the result window, not the worker count, so a small page never
	// opens candidates beyond the window it needs.
	minimumSearchBatchSize = 2
	searchBatchSize        = 64
	maximumSnippetRunes    = 240
	searchFoldSQLName      = "mailcli_search_fold"
)

type searchPlan struct {
	prefixSQL    string
	fromWhereSQL string
	arguments    []any
	mailbox      *mailref.Mailbox
	// scope binds results of a multi-account selection to the selected
	// mailbox of their account, keyed by account ID.
	scope map[string]*mailref.Mailbox
	// danglingProbeSQL, when set, asks whether the full query scope (no
	// keyset cursor, no subject or sender predicate) holds a message whose
	// subject or sender reference has no row: such a message can neither
	// match nor be proven a non-match, so coverage is not complete.
	danglingProbeSQL       string
	danglingProbeArguments []any
}

// danglingMetadataConditions returns the SQL conditions for messages whose
// subject or sender value is unknown for an active predicate of that kind.
// A NULL reference is a legitimately empty value and stays decidable.
func danglingMetadataConditions(query mail.Query) []string {
	var conditions []string
	if query.Subject != "" {
		conditions = append(conditions, "(m.subject IS NOT NULL AND subject.ROWID IS NULL)")
	}
	if query.Sender != "" {
		conditions = append(conditions, "(m.sender IS NOT NULL AND sender.ROWID IS NULL)")
	}
	return conditions
}

func searchScopeBindings(selected []mail.Mailbox) (map[string]*mailref.Mailbox, error) {
	if len(selected) == 0 {
		return nil, nil
	}
	bindings := make(map[string]*mailref.Mailbox, len(selected))
	for _, mailbox := range selected {
		decoded, err := mailref.DecodeMailbox(mailbox.Ref)
		if err != nil {
			return nil, err
		}
		bindings[decoded.AccountID] = &decoded
	}
	return bindings, nil
}

type candidateScan struct {
	match   bool
	snippet string
	bytes   int64
	// verifiedBytes are read only to verify the source hash beyond bytes.
	verifiedBytes int64
	attachments   int
	full          bool
	partial       bool
	missing       bool
	contentWhole  bool
	// catalogProven marks an attachment-only match decided by the
	// AttachmentCount catalog without opening the source.
	catalogProven bool
	processed     bool
	budgetLimited bool
	requiredBytes int64
}

func (s *Store) SearchMessages(ctx context.Context, prepared mail.PreparedQuery) (mail.SearchPage, error) {
	if prepared.Cursor != nil && prepared.Cursor.StoreUUID != s.storeUUID {
		return mail.SearchPage{}, &mail.ValidationError{Code: "invalid_cursor", Message: "search cursor belongs to a different Mail store"}
	}
	if selector := prepared.Query.MailboxRef; selector != "" && !strings.HasPrefix(selector, "mbx_") {
		// A role or exact path resolves like `messages list --mailbox`; without
		// --account it covers the matching mailbox of every account.
		selected, err := s.selectedSearchMailboxes(ctx, selector, prepared.Query.AccountRef)
		if err != nil {
			return mail.SearchPage{}, err
		}
		if len(selected) == 1 {
			prepared.Query.MailboxRef = selected[0].Ref
		} else {
			prepared.Query.MailboxRef = ""
			prepared.MailboxScope = selected
		}
	}
	indexRevision, err := s.searchIndexRevision(ctx)
	if err != nil {
		return mail.SearchPage{}, err
	}
	if prepared.Cursor != nil && prepared.Cursor.IndexRevision != indexRevision {
		return mail.SearchPage{}, operationError(
			"search_cursor_stale",
			"Mail's Envelope Index changed after the previous search page; restart the search without a cursor",
		)
	}
	prepared.IndexRevision = indexRevision
	plan, empty, err := s.prepareSearchPlan(ctx, prepared)
	if err != nil {
		return mail.SearchPage{}, err
	}
	sourceScan := requiresSourceScan(prepared.Query)
	var page mail.SearchPage
	if empty {
		page = emptySearchPage(sourceScan)
	} else if !sourceScan {
		page, err = s.searchMetadata(ctx, prepared, plan)
	} else {
		page, err = s.searchBodies(ctx, prepared, plan)
	}
	if err != nil {
		if _, ok := errors.AsType[*searchBudgetTooSmallError](err); ok {
			currentRevision, revisionErr := s.searchIndexRevision(ctx)
			if revisionErr != nil {
				return mail.SearchPage{}, revisionErr
			}
			if currentRevision != indexRevision {
				return mail.SearchPage{}, operationError(
					"search_index_changed",
					"Mail's Envelope Index changed during the search; retry the page",
				)
			}
		}
		return mail.SearchPage{}, err
	}
	// The probe runs before the closing revision check, so the page data and
	// its coverage come from one revision bracket.
	if plan.danglingProbeSQL != "" {
		var undecidable bool
		if err := s.database.QueryRowContext(ctx, plan.danglingProbeSQL, plan.danglingProbeArguments...).Scan(&undecidable); err != nil {
			return mail.SearchPage{}, fmt.Errorf("probe Envelope Index dangling metadata: %w", err)
		}
		if undecidable {
			page.Coverage.SourcesComplete, page.Coverage.Complete = false, false
		}
		if s.searchProbeObserved != nil {
			s.searchProbeObserved()
		}
	}
	currentRevision, err := s.searchIndexRevision(ctx)
	if err != nil {
		return mail.SearchPage{}, err
	}
	if currentRevision != indexRevision {
		return mail.SearchPage{}, operationError(
			"search_index_changed",
			"Mail's Envelope Index changed during the search; retry the page",
		)
	}
	page.Coverage.Consistency = mail.SearchConsistencyBestEffort
	page.Coverage.IndexRevision = indexRevision
	return page, nil
}

func requiresSourceScan(query mail.Query) bool {
	return strings.TrimSpace(query.Text) != "" || query.HasAttachment != nil
}

func (s *Store) prepareSearchPlan(
	ctx context.Context,
	prepared mail.PreparedQuery,
) (searchPlan, bool, error) {
	query := prepared.Query
	accountID, mailbox, mailboxRowID, empty, err := s.resolveSearchScope(ctx, query)
	if err != nil || empty {
		return searchPlan{}, empty, err
	}
	cte := ""
	from := `
		FROM messages m
		JOIN mailboxes mb ON mb.ROWID = m.mailbox
		LEFT JOIN subjects subject ON subject.ROWID = m.subject
		LEFT JOIN addresses sender ON sender.ROWID = m.sender
		LEFT JOIN summaries summary ON summary.ROWID = m.summary
	`
	arguments := make([]any, 0, 16)
	where := []string{"m.deleted = 0"}
	scopeRowIDs, err := s.scopeMailboxRowIDs(ctx, prepared.MailboxScope)
	if err != nil {
		return searchPlan{}, false, err
	}
	if len(prepared.MailboxScope) > 0 && len(scopeRowIDs) == 0 {
		return searchPlan{}, true, nil
	}
	if len(scopeRowIDs) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(scopeRowIDs)), ",")
		cte = `WITH membership(id) AS (
			SELECT ROWID FROM messages WHERE mailbox IN (` + placeholders + `)
			UNION
			` + labelMembersSQL("IN ("+placeholders+")") + `
		) `
		from = strings.Replace(from, "FROM messages m", "FROM membership membership JOIN messages m ON m.ROWID = membership.id", 1)
		for range 2 {
			for _, rowID := range scopeRowIDs {
				arguments = append(arguments, rowID)
			}
		}
	} else if mailbox != nil {
		cte = `WITH membership(id) AS (
			SELECT ROWID FROM messages WHERE mailbox = ?
			UNION
			` + labelMembersSQL("= ?") + `
		) `
		from = strings.Replace(from, "FROM messages m", "FROM membership membership JOIN messages m ON m.ROWID = membership.id", 1)
		arguments = append(arguments, mailboxRowID, mailboxRowID)
	} else if accountID != "" {
		where = append(where, "UPPER(mb.url) LIKE ? ESCAPE '\\'")
		arguments = append(arguments, "%://"+escapeLike(strings.ToUpper(accountID))+"/%")
	} else {
		clause, values := s.activeAccountSQL()
		where = append(where, clause)
		arguments = append(arguments, values...)
	}
	scopeWhere, scopeArguments := slices.Clone(where), slices.Clone(arguments)
	appendMetadataFilters(&where, &arguments, prepared)
	scope, err := searchScopeBindings(prepared.MailboxScope)
	if err != nil {
		return searchPlan{}, false, err
	}
	plan := searchPlan{
		prefixSQL: cte, fromWhereSQL: from + " WHERE " + strings.Join(where, " AND "),
		arguments: arguments, mailbox: mailbox, scope: scope,
	}
	if conditions := danglingMetadataConditions(query); len(conditions) > 0 {
		// Probe the full scope on every page: the cursor carries no
		// uncertainty bit, so a later page must rediscover it.
		probe := prepared
		probe.Query.Subject, probe.Query.Sender, probe.Cursor = "", "", nil
		appendMetadataFilters(&scopeWhere, &scopeArguments, probe)
		scopeWhere = append(scopeWhere, "("+strings.Join(conditions, " OR ")+")")
		plan.danglingProbeSQL = cte + "SELECT EXISTS (SELECT 1 " + from + " WHERE " + strings.Join(scopeWhere, " AND ") + ")"
		plan.danglingProbeArguments = scopeArguments
	}
	return plan, false, nil
}

// scopeMailboxRowIDs maps the mailboxes of a multi-account selector to their
// Envelope Index rows; a mailbox with no local rows contributes nothing.
func (s *Store) scopeMailboxRowIDs(ctx context.Context, scope []mail.Mailbox) ([]int64, error) {
	if len(scope) == 0 {
		return nil, nil
	}
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return nil, err
	}
	rowIDs := make([]int64, 0, len(scope))
	for _, candidate := range scope {
		mailbox, err := mailref.DecodeMailbox(candidate.Ref)
		if err != nil {
			return nil, &mail.ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("invalid mailbox ref: %v", err)}
		}
		if record, found := findMailboxRecord(records, mailbox.AccountID, mailbox.Path); found {
			rowIDs = append(rowIDs, record.RowID)
		}
	}
	return rowIDs, nil
}

func (s *Store) resolveSearchScope(
	ctx context.Context,
	query mail.Query,
) (string, *mailref.Mailbox, int64, bool, error) {
	accountID, err := s.requestedAccountID(query.AccountRef)
	if err != nil {
		return "", nil, 0, false, err
	}
	if query.MailboxRef == "" {
		return accountID, nil, 0, false, nil
	}
	mailbox, err := mailref.DecodeMailbox(query.MailboxRef)
	if err != nil {
		return "", nil, 0, false, &mail.ValidationError{Code: "invalid_reference", Message: fmt.Sprintf("invalid mailbox ref: %v", err)}
	}
	if !s.activeAccountID(mailbox.AccountID) {
		return "", nil, 0, false, operationError("stale_reference", "mailbox account is not active")
	}
	if accountID != "" && !strings.EqualFold(accountID, mailbox.AccountID) {
		return "", nil, 0, false, operationError("invalid_argument", "account and mailbox refs select different accounts")
	}
	records, err := s.mailboxRecords(ctx)
	if err != nil {
		return "", nil, 0, false, err
	}
	record, found := findMailboxRecord(records, mailbox.AccountID, mailbox.Path)
	if found {
		return mailbox.AccountID, &mailbox, record.RowID, false, nil
	}
	mailboxes, err := s.ListMailboxes(ctx, mail.ListMailboxesRequest{})
	if err != nil {
		return "", nil, 0, false, err
	}
	for _, candidate := range mailboxes {
		if candidate.Ref == query.MailboxRef && !candidate.LocalMessagesAvailable {
			return mailbox.AccountID, &mailbox, 0, true, nil
		}
	}
	return "", nil, 0, false, operationError("not_found", "mailbox is not present in the local Mail store")
}

func appendMetadataFilters(where *[]string, arguments *[]any, prepared mail.PreparedQuery) {
	query := prepared.Query
	// Subject and sender rows are LEFT JOINed: a missing row folds as the
	// empty string (the fold function takes only text), so it never matches
	// a non-empty pattern; the plan's dangling probe reports that
	// undecidable evidence in coverage instead.
	if query.Sender != "" {
		address, addressArguments := foldedContainsSQL("COALESCE(sender.address, '')", query.Sender)
		comment, commentArguments := foldedContainsSQL("COALESCE(sender.comment, '')", query.Sender)
		*where = append(*where, "("+address+" OR "+comment+")")
		*arguments = append(append(*arguments, addressArguments...), commentArguments...)
	}
	if query.Recipient != "" {
		address, addressArguments := foldedContainsSQL("recipient_address.address", query.Recipient)
		comment, commentArguments := foldedContainsSQL("recipient_address.comment", query.Recipient)
		*where = append(*where, `EXISTS (
			SELECT 1 FROM recipients recipient
			JOIN addresses recipient_address ON recipient_address.ROWID = recipient.address
			WHERE recipient.message = m.ROWID
			AND (`+address+` OR `+comment+`)
		)`)
		*arguments = append(append(*arguments, addressArguments...), commentArguments...)
	}
	if query.Subject != "" {
		subject, subjectArguments := foldedContainsSQL("COALESCE(subject.subject, '')", query.Subject)
		*where = append(*where, subject)
		*arguments = append(*arguments, subjectArguments...)
	}
	appendScalarFilters(where, arguments, prepared)
}

// foldedContainsSQL returns the condition that column contains term under
// the search fold, with its arguments. The Go fold stays the exact filter.
// When the folded term is ASCII, a plain LIKE on the unfolded column runs
// first and rejects most rows without calling into Go. It can only admit
// extra rows, never drop one: SQLite LIKE folds ASCII case, and an ASCII
// character of folded text comes from the same ASCII character in any case
// or from one of the non-ASCII code points of asciiFoldSource, whose
// targets match the single-character wildcard instead. A NULL column makes
// the prefilter NULL, so SQLite still evaluates the exact condition and its
// result is unchanged.
func foldedContainsSQL(column string, term string) (string, []any) {
	exact := searchFoldSQL(column) + " LIKE " + searchFoldSQL("?") + ` ESCAPE '\'`
	exactPattern := containsLike(term)
	prefilter, ok := asciiPrefilterLike(term)
	if !ok {
		return exact, []any{exactPattern}
	}
	return "(" + column + ` LIKE ? ESCAPE '\' AND ` + exact + ")", []any{prefilter, exactPattern}
}

func searchFoldSQL(value string) string {
	return searchFoldSQLName + "(" + value + ")"
}

func appendScalarFilters(where *[]string, arguments *[]any, prepared mail.PreparedQuery) {
	query := prepared.Query
	if prepared.AfterUnix != nil {
		*where = append(*where, "m.date_received >= ?")
		*arguments = append(*arguments, *prepared.AfterUnix)
	}
	if prepared.BeforeUnix != nil {
		*where = append(*where, "m.date_received < ?")
		*arguments = append(*arguments, *prepared.BeforeUnix)
	}
	if query.Read != nil {
		*where = append(*where, "m.read = ?")
		*arguments = append(*arguments, *query.Read)
	}
	if query.Flagged != nil {
		*where = append(*where, "m.flagged = ?")
		*arguments = append(*arguments, *query.Flagged)
	}
	if prepared.Cursor != nil {
		if prepared.Cursor.ReceivedAtNull {
			rowOperator := "<"
			if prepared.Cursor.Inclusive {
				rowOperator = "<="
			}
			*where = append(*where, "m.date_received IS NULL AND m.ROWID "+rowOperator+" ?")
			*arguments = append(*arguments, prepared.Cursor.RowID)
		} else {
			rowOperator := "<"
			if prepared.Cursor.Inclusive {
				rowOperator = "<="
			}
			*where = append(*where,
				"((m.date_received < ? OR (m.date_received = ? AND m.ROWID "+rowOperator+" ?)) OR m.date_received IS NULL)",
			)
			*arguments = append(*arguments, prepared.Cursor.ReceivedAt, prepared.Cursor.ReceivedAt, prepared.Cursor.RowID)
		}
	}
}

func (s *Store) activeAccountSQL() (string, []any) {
	keys := make([]string, 0, len(s.activeAccountKeys))
	for key := range s.activeAccountKeys {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	clauses := make([]string, 0, len(keys))
	values := make([]any, 0, len(keys))
	for _, key := range keys {
		clauses = append(clauses, "UPPER(mb.url) LIKE ? ESCAPE '\\'")
		values = append(values, escapeLike(strings.ToUpper(key))+"/%")
	}
	if len(clauses) == 0 {
		return "0", nil
	}
	return "(" + strings.Join(clauses, " OR ") + ")", values
}

func (s *Store) searchMetadata(
	ctx context.Context,
	prepared mail.PreparedQuery,
	plan searchPlan,
) (mail.SearchPage, error) {
	items, err := s.querySearchRecords(ctx, plan, prepared.Query.Limit+1)
	if err != nil {
		return mail.SearchPage{}, err
	}
	s.searchMetadataRowsLoaded.Add(int64(len(items)))
	hasMore := len(items) > prepared.Query.Limit
	candidateMessages := len(items)
	candidateMessagesExact := !hasMore
	if prepared.Query.ExactCount {
		candidateMessages, err = s.countSearchCandidates(ctx, plan, prepared.Query.MaxMessages)
		if err != nil {
			return mail.SearchPage{}, err
		}
		candidateMessagesExact = true
	}
	if hasMore {
		items = items[:prepared.Query.Limit]
	}
	page, err := s.mapSearchRecords(items, prepared, plan.mailbox, plan.scope)
	if err != nil {
		return mail.SearchPage{}, err
	}
	page.Coverage = mail.SearchCoverage{
		Backend: "envelope_sql", CandidateMessages: candidateMessages,
		CandidateMessagesExact: candidateMessagesExact, SourcesComplete: true, Complete: true,
	}
	if hasMore && len(items) > 0 {
		page.NextCursor, err = searchCursorFor(
			items[len(items)-1], prepared.Fingerprint, s.storeUUID, prepared.IndexRevision,
		)
	}
	return page, err
}
