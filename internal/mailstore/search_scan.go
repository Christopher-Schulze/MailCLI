package mailstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"golang.org/x/sync/errgroup"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

type searchBudgetTooSmallError struct {
	requiredBytes int64
	maximumBytes  int64
}

// FailingFlag names the budget flag the retry has to raise.
func (e *searchBudgetTooSmallError) FailingFlag() string {
	return "--max-scan-bytes"
}

func (e *searchBudgetTooSmallError) Error() string {
	return fmt.Sprintf(
		"reaching the first excluded search source requires %d RFC bytes, above --max-scan-bytes %d; retry the same search page with --max-scan-bytes at least %d, retaining --cursor when supplied",
		e.requiredBytes, e.maximumBytes, e.requiredBytes,
	)
}

func (e *searchBudgetTooSmallError) ErrorCode() string {
	return "search_budget_too_small"
}

func (e *searchBudgetTooSmallError) RequiredBytes() int64 {
	return e.requiredBytes
}

func (s *Store) searchBodies(
	ctx context.Context,
	prepared mail.PreparedQuery,
	plan searchPlan,
) (mail.SearchPage, error) {
	total := 0
	totalExact := false
	if prepared.Query.ExactCount {
		var err error
		total, err = s.countSearchCandidates(ctx, plan, prepared.Query.MaxMessages)
		if err != nil {
			return mail.SearchPage{}, err
		}
		totalExact = true
	}
	maximum := prepared.Query.MaxMessages
	stream := s.newSearchCandidateStream(ctx, plan)
	return s.scanSearchRecordsChunked(ctx, prepared, plan.mailbox, plan.scope, stream, total, totalExact, maximum)
}

// scanSearchRecordsChunked pulls body-search candidates in chunks and
// keeps the previous per-window scan, budget, and coverage semantics.
func (s *Store) scanSearchRecordsChunked(
	ctx context.Context,
	prepared mail.PreparedQuery,
	mailbox *mailref.Mailbox,
	scope map[string]*mailref.Mailbox,
	stream *searchCandidateStream,
	total int,
	totalExact bool,
	maximum int,
) (mail.SearchPage, error) {
	coverage := mail.SearchCoverage{
		Backend: "emlx_stream", CandidateMessages: total, CandidateMessagesExact: totalExact,
		SourcesComplete: true, Complete: true,
	}
	terms := normalizedSearchTerms(prepared.Query.Text)
	results := make([]mail.SearchMessage, 0, prepared.Query.Limit+1)
	var reservedBytes int64
	batchSize := min(searchBatchSize, max(minimumSearchBatchSize, prepared.Query.Limit+1))
	// Small result pages often fill in the first few rows. If the prefix
	// runs out, switch to the normal chunk size to amortize SQLite work.
	const minimumFirstChunkSize = 32
	chunkSize := min(candidateChunkSize, max(minimumFirstChunkSize, 2*prepared.Query.Limit))
	loaded := 0
	// progressCount tracks candidates fully classified by the scan. A
	// byte-blocked candidate stays at an inclusive continuation boundary; if
	// no candidate was classified, the caller receives a terminal budget error.
	progressCount := 0
	var lastScanned *messageRecord
	var budgetCandidate *messageRecord
	var budgetRequiredBytes int64
chunkLoop:
	// A loaded chunk can contain an unscanned tail after the page fills. Keep
	// that tail out of later queries: lastScanned remains the resumable cursor.
	for loaded < maximum && len(results) < prepared.Query.Limit {
		chunkWant := min(chunkSize, maximum-loaded)
		items, err := stream.next(chunkWant)
		if err != nil {
			return mail.SearchPage{}, err
		}
		if len(items) == 0 {
			break
		}
		chunkStart := loaded
		loaded += len(items)
		chunkSize = candidateChunkSize
		for start := 0; start < len(items) && len(results) < prepared.Query.Limit; {
			matchesBefore := len(results)
			// The batch evaluates batchSize candidates even when fewer
			// results remain; matches after the page fills are discarded
			// below so the cursor and coverage end at the last kept match.
			end := min(start+batchSize, len(items))
			scans, budgetLimited, err := s.scanSearchBatch(
				ctx, items[start:end], terms, prepared.Query.HasAttachment,
				prepared.Query.MaxBytes, &reservedBytes,
			)
			if err != nil {
				return mail.SearchPage{}, err
			}
			for index, scan := range scans {
				if len(results) == prepared.Query.Limit {
					// Dispatch stops at a byte-limited candidate, so one
					// in this discarded tail lies after the filled page.
					budgetLimited = false
					break
				}
				if scan.processed && chunkStart+start+index+1 > progressCount {
					progressCount = chunkStart + start + index + 1
					lastScanned = &items[start+index]
				}
				if scan.budgetLimited {
					budgetCandidate = &items[start+index]
					budgetRequiredBytes = scan.requiredBytes
				}
				mergeSearchCoverage(&coverage, scan)
				if !scan.match {
					continue
				}
				summary, err := s.searchSummary(items[start+index], mailbox, scope)
				if err != nil {
					return mail.SearchPage{}, err
				}
				summary.AttachmentCount = scan.attachments
				results = append(results, mail.SearchMessage{Summary: summary, Snippet: scan.snippet})
			}
			if budgetLimited {
				coverage.Complete = false
			}
			start = end
			if len(results) == matchesBefore {
				batchSize = min(searchBatchSize, batchSize*2)
			} else {
				batchSize = min(searchBatchSize, max(minimumSearchBatchSize, prepared.Query.Limit-len(results)))
			}
			if budgetLimited {
				break chunkLoop
			}
		}
	}
	if !totalExact {
		observed := loaded
		if loaded == progressCount && !stream.done {
			lookahead, err := stream.next(1)
			if err != nil {
				return mail.SearchPage{}, err
			}
			observed += len(lookahead)
		}
		coverage.CandidateMessages = observed
		coverage.CandidateMessagesExact = stream.done
	}
	coverage.Complete = coverage.Complete && coverage.CandidateMessagesExact &&
		progressCount == coverage.CandidateMessages
	if budgetCandidate != nil && progressCount == 0 {
		requiredBytes, ok := roundSearchBudgetBytes(budgetRequiredBytes)
		if !ok {
			return mail.SearchPage{}, operationError("search_budget_too_small", "required search byte budget cannot be represented")
		}
		return mail.SearchPage{}, &searchBudgetTooSmallError{
			requiredBytes: requiredBytes,
			maximumBytes:  prepared.Query.MaxBytes,
		}
	}
	page := mail.SearchPage{Messages: results, Coverage: coverage}
	var cursorItem *messageRecord
	cursorInclusive := false
	if budgetCandidate != nil {
		cursorItem = budgetCandidate
		cursorInclusive = true
	} else if coverage.CandidateMessages > progressCount || !coverage.CandidateMessagesExact {
		cursorItem = lastScanned
	}
	if cursorItem != nil {
		var err error
		if cursorInclusive {
			page.NextCursor, err = searchCursorForInclusive(
				*cursorItem, prepared.Fingerprint, s.storeUUID, prepared.IndexRevision,
			)
		} else {
			page.NextCursor, err = searchCursorFor(
				*cursorItem, prepared.Fingerprint, s.storeUUID, prepared.IndexRevision,
			)
		}
		return page, err
	}
	return page, nil
}

func roundSearchBudgetBytes(value int64) (int64, bool) {
	const binaryMiB = int64(1 << 20)
	if value < 0 {
		return 0, false
	}
	remainder := value % binaryMiB
	if remainder == 0 {
		return value, true
	}
	increment := binaryMiB - remainder
	const maxInt64 = int64(^uint64(0) >> 1)
	if value > maxInt64-increment {
		return 0, false
	}
	return value + increment, true
}

func (s *Store) querySearchRecords(
	ctx context.Context,
	plan searchPlan,
	limit int,
) (result []messageRecord, resultErr error) {
	query := searchRecordColumnsSQL + plan.fromWhereSQL + " ORDER BY m.date_received DESC, m.ROWID DESC LIMIT ?"
	query = plan.prefixSQL + query
	arguments := append(append([]any(nil), plan.arguments...), limit)
	rows, err := s.database.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query Envelope Index search candidates: %w", err)
	}
	defer joinCloseError(&resultErr, rows, "search candidate rows")
	var items []messageRecord
	for rows.Next() {
		item, err := scanSearchRecord(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Envelope Index search candidates: %w", err)
	}
	return items, nil
}

func (s *Store) mapSearchRecords(
	items []messageRecord,
	prepared mail.PreparedQuery,
	mailbox *mailref.Mailbox,
	scope map[string]*mailref.Mailbox,
) (mail.SearchPage, error) {
	messages := make([]mail.SearchMessage, 0, len(items))
	for _, item := range items {
		summary, err := s.searchSummary(item, mailbox, scope)
		if err != nil {
			return mail.SearchPage{}, err
		}
		messages = append(messages, mail.SearchMessage{
			Summary: summary, Snippet: snippetFor(item.SummaryText, prepared.Query.Subject),
		})
	}
	return mail.SearchPage{Messages: messages}, nil
}

// searchSummary binds a result to the fixed selected mailbox, else to the
// selected mailbox of its account in a multi-account scope, else to its
// physical location.
func (s *Store) searchSummary(item messageRecord, mailbox *mailref.Mailbox, scope map[string]*mailref.Mailbox) (mail.MessageSummary, error) {
	location, err := parseMailboxURL(item.PhysicalURL)
	if err != nil {
		return mail.MessageSummary{}, operationError("unsupported_mail_store_schema", err.Error())
	}
	accountID := location.AccountID
	path := location.VisiblePath
	if mailbox == nil {
		mailbox = scope[location.AccountID]
	}
	if mailbox != nil {
		accountID = mailbox.AccountID
		path = mailbox.Path
	}
	mailboxRef, err := mailref.EncodeMailbox(accountID, path)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	return mapMessageSummary(item, mailboxRef, accountID, path, s.storeUUID)
}

func (s *Store) scanSearchBatch(
	ctx context.Context,
	items []messageRecord,
	terms []string,
	hasAttachment *bool,
	maximumBytes int64,
	reservedBytes *int64,
) ([]candidateScan, bool, error) {
	batch := &searchBatch{
		items: items, terms: terms, hasAttachment: hasAttachment,
		maximumBytes: maximumBytes, reservedBytes: reservedBytes,
		results: make([]candidateScan, len(items)),
		turns:   make([]chan struct{}, len(items)+1),
	}
	for index := range batch.turns {
		batch.turns[index] = make(chan struct{})
	}
	close(batch.turns[0])
	group, groupContext := errgroup.WithContext(ctx)
	indexes := make(chan int)
	group.Go(func() error {
		defer close(indexes)
		for index := range items {
			select {
			case indexes <- index:
			case <-groupContext.Done():
				return groupContext.Err()
			}
		}
		return nil
	})
	for range min(searchWorkerCount, len(items)) {
		group.Go(func() error {
			for index := range indexes {
				if err := s.processSearchCandidate(groupContext, batch, index); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, false, err
	}
	return batch.results, batch.budgetLimited, nil
}

// searchBatch is the shared state of one scanned batch. Workers prepare and
// scan candidates concurrently, but each candidate decides its byte
// reservation only after turns[index] is closed and closes turns[index+1]
// afterwards, so reservedBytes, stopped and budgetLimited change strictly in
// candidate order exactly as a serial dispatcher would change them.
type searchBatch struct {
	items         []messageRecord
	terms         []string
	hasAttachment *bool
	maximumBytes  int64
	reservedBytes *int64
	results       []candidateScan
	turns         []chan struct{}
	// stopped is set by the first byte-limited candidate; later candidates
	// are left unprocessed as a serial dispatcher would never reach them.
	stopped       bool
	budgetLimited bool
}

// processSearchCandidate resolves, opens and validates the candidate before
// its turn, decides its byte reservation in candidate order, then scans it
// after passing the turn on. Attachment-only queries decidable from the
// catalog skip the source entirely: count > 0 proves a match for
// --attachment true and disproves it for --attachment false (max(catalog,
// parts) is monotone in catalog). Catalog-zero candidates are scanned because
// the catalog can lag behind a newly downloaded attachment. A failed
// candidate returns without passing its turn on, so no later candidate can
// report an error or a result in its place; the canceled group context
// releases the waiting workers.
func (s *Store) processSearchCandidate(ctx context.Context, batch *searchBatch, index int) error {
	item := batch.items[index]
	waitTurn := func() error {
		select {
		case <-batch.turns[index]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	passTurn := func() { close(batch.turns[index+1]) }
	if len(batch.terms) == 0 && batch.hasAttachment != nil && item.AttachmentCount > 0 {
		if err := waitTurn(); err != nil {
			return err
		}
		if !batch.stopped {
			batch.results[index] = candidateScan{
				match: *batch.hasAttachment, attachments: item.AttachmentCount, processed: true,
				contentWhole: true, catalogProven: true,
			}
		}
		passTurn()
		return nil
	}
	source, unavailable, openErr := s.openSearchCandidate(ctx, item)
	if err := waitTurn(); err != nil {
		if source != nil {
			joinCloseError(&err, source, "cancelled search source")
		}
		return err
	}
	if batch.stopped {
		if source != nil {
			if err := source.Close(); err != nil {
				return fmt.Errorf("close search source after the byte limit: %w", err)
			}
		}
		passTurn()
		return nil
	}
	if openErr != nil {
		return openErr
	}
	if source == nil {
		unavailable.processed = true
		unavailable.attachments = item.AttachmentCount
		unavailable.match = len(batch.terms) == 0 && batch.hasAttachment != nil &&
			*batch.hasAttachment && item.AttachmentCount > 0
		batch.results[index] = unavailable
		passTurn()
		return nil
	}
	if source.length < 0 || *batch.reservedBytes > batch.maximumBytes-source.length {
		if err := source.Close(); err != nil {
			return fmt.Errorf("close byte-limited search source: %w", err)
		}
		batch.results[index] = candidateScan{budgetLimited: true, requiredBytes: source.length}
		batch.stopped = true
		batch.budgetLimited = true
		passTurn()
		return nil
	}
	*batch.reservedBytes += source.length
	passTurn()
	// scanCandidate owns and closes the source and checks cancellation.
	scan, err := scanCandidate(ctx, item, batch.terms, batch.hasAttachment, source)
	if err != nil {
		return err
	}
	batch.results[index] = scan
	return nil
}

func (s *Store) openSearchCandidate(ctx context.Context, item messageRecord) (*emlxSource, candidateScan, error) {
	location, err := parseMailboxURL(item.PhysicalURL)
	if err != nil {
		return nil, candidateScan{}, operationError("unsupported_mail_store_schema", err.Error())
	}
	reference, err := messageReference(item, location.AccountID, location.VisiblePath, s.storeUUID)
	if err != nil {
		return nil, candidateScan{}, fmt.Errorf("encode search candidate reference: %w", err)
	}
	messageRef, err := mailref.EncodeMessage(reference)
	if err != nil {
		return nil, candidateScan{}, fmt.Errorf("encode search candidate reference: %w", err)
	}
	// The candidate query loaded the row a moment ago, so the source opens
	// from it without a second resolve; keepStableSource then proves the row
	// still has that identity, so a moved or replaced row never becomes a hit.
	// An inactive account, a failed open or a changed row takes the full
	// resolve below, which reports what a fresh resolve of the ref reports.
	if _, active := s.activeAccountKeys[location.rootKey()]; active {
		resolved := resolvedMessage{Reference: reference, Record: item, PhysicalLocation: location}
		if source, openErr := s.openResolvedSource(ctx, resolved); openErr == nil {
			stable, err := s.keepStableSource(ctx, resolved, source)
			if err != nil {
				return nil, candidateScan{}, err
			}
			if stable {
				return source, candidateScan{}, nil
			}
		}
	}
	_, source, err := s.openMessageSourceWith(ctx, messageRef, messageIdentitySelectSQL)
	if err != nil {
		if isUnavailableSearchSourceError(err) {
			return nil, candidateScan{missing: true}, nil
		}
		return nil, candidateScan{}, err
	}
	return source, candidateScan{}, nil
}

func isUnavailableSearchSourceError(err error) bool {
	if coded, ok := errors.AsType[interface {
		ErrorCode() string
		error
	}](err); ok {
		switch coded.ErrorCode() {
		case "message_source_missing", "invalid_emlx":
			return true
		}
	}
	return errors.Is(err, fs.ErrNotExist)
}

func scanCandidate(
	ctx context.Context,
	item messageRecord,
	terms []string,
	hasAttachment *bool,
	source *emlxSource,
) (result candidateScan, resultErr error) {
	defer joinCloseError(&resultErr, source, "search source")
	if err := ctx.Err(); err != nil {
		return candidateScan{}, err
	}
	document, err := parseMIMEDocumentWithContext(ctx, source.Reader(), source.partial, false, true)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return candidateScan{}, ctxErr
		}
		knownAttachmentMatch := len(terms) == 0 && hasAttachment != nil &&
			*hasAttachment && item.AttachmentCount > 0
		return candidateScan{
			match: knownAttachmentMatch, attachments: item.AttachmentCount,
			bytes: source.length, partial: source.partial, full: !source.partial,
			contentWhole: false, processed: true,
		}, nil
	}
	match := true
	attachmentCount := max(item.AttachmentCount, len(document.Parts))
	if hasAttachment != nil {
		if *hasAttachment {
			match = attachmentCount > 0
		} else {
			match = document.Complete && attachmentCount == 0
		}
	}
	snippet := ""
	if match {
		text, bodyStart := buildSearchTextWithBody(item, document)
		firstTerm := ""
		if len(terms) > 0 {
			match, firstTerm = containsAllSearchTerms(text, terms)
		}
		if match {
			// Only a match pays for the full folded copy its snippet maps from.
			representations := newSearchTextRepresentations(text)
			representations.bodyStart = bodyStart
			snippet = snippetForMatch(&representations, firstTerm)
		}
	}
	return candidateScan{
		match: match, snippet: snippet, bytes: source.length,
		attachments: attachmentCount,
		partial:     source.partial, full: !source.partial, contentWhole: document.Complete,
		processed: true,
	}, nil
}

func mergeSearchCoverage(coverage *mail.SearchCoverage, scan candidateScan) {
	if scan.full || scan.partial || scan.missing {
		coverage.ScannedMessages++
	}
	if scan.catalogProven {
		coverage.CatalogProvenMessages++
	}
	coverage.ScannedBytes += scan.bytes
	coverage.VerifiedBytes += scan.verifiedBytes
	if scan.full {
		coverage.FullSources++
	}
	if scan.partial {
		coverage.PartialSources++
	}
	if scan.missing {
		coverage.MissingSources++
	}
	if (scan.processed || scan.missing) && !scan.catalogProven && (!scan.contentWhole || scan.missing) {
		coverage.SourcesComplete = false
	}
	if !scan.contentWhole || scan.missing {
		coverage.Complete = false
	}
}
