package mailstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"mailcli/internal/mail"
	"mailcli/internal/transport"

	messageMail "github.com/emersion/go-message/mail"
	"golang.org/x/sync/errgroup"
)

// enrichmentConcurrency bounds the per-row local reads and IMAP identity
// resolutions of one page.
const enrichmentConcurrency = 4

// excerptInput is one row's excerpt source before parsing. err is the first
// read or fetch failure, kept even when a partial local source stays usable.
type excerptInput struct {
	data     []byte
	complete bool
	source   mail.ExcerptSource
	err      error
	// readBytes is what the local read took from the source, kept even when
	// the row then goes to IMAP, the cache or fails.
	readBytes int64
	// cached marks an excerpt served from the excerpt cache instead of data.
	cached  bool
	excerpt string
	// cacheKey stores a successful IMAP excerpt for later invocations.
	cacheKey string
}

// remoteExcerpt is a row whose excerpt needs the IMAP text prefix.
type remoteExcerpt struct {
	index  int
	target imapTarget
}

type remoteExcerptMailbox struct {
	accountID   string
	mailbox     string
	uidvalidity uint32
}

// EnrichMessages reads reply metadata for a page of refs, one summary per ref
// in order. Local work runs per row with bounded concurrency; rows that need
// an IMAP excerpt are fetched with one UID FETCH per account and mailbox.
// Failures are reported per row in enrichment_error.
func (c *Client) EnrichMessages(ctx context.Context, refs []string, request mail.MessageEnrichmentRequest) ([]mail.MessageSummary, error) {
	summaries := make([]mail.MessageSummary, len(refs))
	finished := make([]bool, len(refs))
	for index, ref := range refs {
		summaries[index].Ref = ref
	}
	inputs := make([]excerptInput, len(refs))
	skipped := make([]bool, len(refs))
	needsRemoteRow := make([]bool, len(refs))
	var remote []remoteExcerpt
	var remoteMu sync.Mutex
	// Rows run in chunks of the concurrency limit so that the excerpt budget is
	// charged with the bytes actually read: once a chunk used it up, later rows
	// keep their threading data and only skip the excerpt.
	remaining := request.ExcerptSourceBudget
	limited := request.Excerpt && remaining > 0
	for start := 0; start < len(refs); start += enrichmentConcurrency {
		if ctx.Err() != nil {
			break
		}
		end := min(start+enrichmentConcurrency, len(refs))
		exhausted := limited && remaining <= 0
		var rows errgroup.Group
		rows.SetLimit(enrichmentConcurrency)
		for index := start; index < end; index++ {
			ref := refs[index]
			rows.Go(func() error {
				if ctx.Err() != nil {
					return nil
				}
				// A row with threading and an excerpt reads both from one
				// source open; threading alone keeps its header-only read.
				combined := request.Threading && request.Excerpt && !exhausted && c.loadStore() != nil
				if request.Threading && !combined {
					c.enrichThreading(ctx, ref, &summaries[index])
				}
				if !request.Excerpt {
					finished[index] = true
					return nil
				}
				if ctx.Err() != nil {
					if combined {
						c.enrichThreading(ctx, ref, &summaries[index])
					}
					return nil
				}
				if exhausted {
					skipped[index] = true
					if summaries[index].EnrichmentError == "" {
						summaries[index].EnrichmentError = mail.EnrichmentBudgetExhausted
					}
					finished[index] = true
					return nil
				}
				var headers *rowHeaders
				if combined {
					headers = &rowHeaders{}
				}
				input, target, needsRemote := c.localExcerpt(ctx, ref, headers)
				if combined {
					c.applyThreading(ctx, ref, &summaries[index], *headers)
				}
				if needsRemote {
					inputs[index] = input
					needsRemoteRow[index] = true
					remoteMu.Lock()
					remote = append(remote, remoteExcerpt{index: index, target: target})
					remoteMu.Unlock()
				} else {
					c.applyExcerpt(ctx, &summaries[index], input, request.ExcerptLength)
					// Only the byte charge outlives the rendered excerpt; the
					// source is not kept while later rows and IMAP groups run.
					input.data = nil
					inputs[index] = input
					finished[index] = true
				}
				return nil
			})
		}
		if err := rows.Wait(); err != nil {
			return nil, err
		}
		if limited {
			for index := start; index < end; index++ {
				if !skipped[index] {
					remaining -= excerptSourceCharge(inputs[index], needsRemoteRow[index])
				}
			}
		}
	}
	if request.Excerpt {
		if err := c.fetchRemoteExcerpts(ctx, remote, inputs, summaries, finished, request.ExcerptLength); err != nil && err != context.DeadlineExceeded {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		for index := range summaries {
			if !finished[index] {
				noteEnrichmentFailure(&summaries[index], err)
				if request.Excerpt && summaries[index].ExcerptSource == "" {
					summaries[index].ExcerptSource = mail.ExcerptSourceUnavailable
				}
			}
		}
	}
	return summaries, ctx.Err()
}

// excerptSourceCharge is what one row takes from the page's excerpt source
// budget: every local source byte it read, also when the row then fails or goes
// to IMAP, plus the bound of a planned IMAP prefix fetch. A cache hit that
// skipped the local read costs nothing.
func excerptSourceCharge(input excerptInput, needsRemote bool) int64 {
	charge := input.readBytes
	if needsRemote {
		charge += mail.IMAPExcerptTextBytes
	}
	return charge
}

// noteEnrichmentFailure reports the first local or remote failure per row
// instead of hiding it behind threading_complete:false or
// excerpt_source:unavailable.
func noteEnrichmentFailure(summary *mail.MessageSummary, err error) {
	if err != nil && summary.EnrichmentError == "" {
		summary.EnrichmentError = hydrationErrorCode(err)
	}
}

func (c *Client) enrichThreading(ctx context.Context, ref string, summary *mail.MessageSummary) {
	if c.loadStore() == nil {
		noteEnrichmentFailure(summary, c.readUnavailableError())
		return
	}
	// No full-source fallback: production transports implement headers.
	local, err := c.loadStore().GetMessageWithIntent(ctx, ref, mail.MessageReadIntentHeaders)
	c.applyThreading(ctx, ref, summary, rowHeaders{messageID: local.Summary.MessageID, raw: local.Headers, err: err})
}

// applyThreading applies a local header read to the row, falling back to the
// IMAP header fetch where a targeted fallback is safe.
func (c *Client) applyThreading(ctx context.Context, ref string, summary *mail.MessageSummary, local rowHeaders) {
	err := local.err
	switch {
	case err == nil:
		summary.MessageID = local.messageID
		mail.ApplyThreadingHeaders(summary, local.raw)
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		noteEnrichmentFailure(summary, ctx.Err())
	case !safeTargetedFallback(err):
		noteEnrichmentFailure(summary, err)
	default:
		if ctx.Err() != nil {
			noteEnrichmentFailure(summary, ctx.Err())
			return
		}
		if _, ok := c.send.ImapClient().(transport.MessageHeaderFetcher); !ok {
			noteEnrichmentFailure(summary, err)
		} else if headers, _, remoteErr := c.hydrateMessageHeaders(ctx, ref); remoteErr != nil {
			noteEnrichmentFailure(summary, remoteErr)
		} else {
			summary.MessageID = headers.MessageID
			mail.ApplyThreadingHeaders(summary, headers.Raw)
		}
	}
}

// localExcerpt reads the bounded local source. When local content is missing
// and an excerpt fetcher exists, it also resolves the IMAP target; the
// returned input is then the fallback if the remote fetch fails.
// With headers non-nil the same source open also reads the threading header
// block into headers.
func (c *Client) localExcerpt(ctx context.Context, ref string, headers *rowHeaders) (excerptInput, imapTarget, bool) {
	if c.loadStore() == nil {
		return excerptInput{source: mail.ExcerptSourceUnavailable, err: c.readUnavailableError()}, imapTarget{}, false
	}
	_, remoteCapable := c.send.ImapClient().(transport.MessageExcerptFetcher)
	// The cache is asked as soon as the source is known to be partial, before
	// any of its bytes are read; a complete local source never consults it.
	var cacheKey string
	lookedUp := false
	lookup := func() (excerptInput, bool) {
		lookedUp = true
		if ctx.Err() != nil {
			return excerptInput{}, false
		}
		key, keyErr := c.loadStore().excerptCacheKey(ctx, ref)
		if keyErr != nil {
			return excerptInput{}, false
		}
		cacheKey = key
		entry, hit := c.excerpts.load(key)
		if !hit {
			return excerptInput{}, false
		}
		return excerptInput{source: mail.ExcerptSourceIMAPPartial, cached: true, excerpt: entry.Excerpt, complete: entry.Complete}, true
	}
	var cachedInput excerptInput
	skipRead := func(partial bool) bool {
		if !partial || !remoteCapable {
			return false
		}
		var hit bool
		cachedInput, hit = lookup()
		return hit
	}
	var data []byte
	var complete, localPartial, skipped bool
	var err error
	if headers != nil {
		data, complete, localPartial, skipped, err = c.loadStore().readExcerptAndHeadersUnless(ctx, ref, skipRead, headers)
	} else {
		data, complete, localPartial, skipped, err = c.loadStore().readExcerptSourceUnless(ctx, ref, skipRead)
	}
	if skipped {
		return cachedInput, imapTarget{}, false
	}
	fallback := excerptInput{data: data, complete: complete, source: mail.ExcerptSourceLocal, err: err, readBytes: int64(len(data))}
	if err != nil {
		fallback = excerptInput{source: mail.ExcerptSourceUnavailable, err: err, readBytes: int64(len(data))}
	}
	if !excerptNeedsRemote(err, localPartial) || !remoteCapable {
		return fallback, imapTarget{}, false
	}
	if err := ctx.Err(); err != nil {
		fallback.err = err
		return fallback, imapTarget{}, false
	}
	if !lookedUp {
		if cached, hit := lookup(); hit {
			cached.readBytes = fallback.readBytes
			return cached, imapTarget{}, false
		}
	}
	fallback.cacheKey = cacheKey
	target, targetErr := c.resolveImapTargetForExcerpt(ctx, ref)
	if targetErr != nil {
		if ctx.Err() != nil && errors.Is(targetErr, ctx.Err()) {
			targetErr = ctx.Err()
		}
		fallback.err = targetErr
		return fallback, imapTarget{}, false
	}
	return fallback, target, true
}

// fetchRemoteExcerpts replaces the input of every remote row with its IMAP
// text prefix, fetching each account mailbox once. A failed fetch keeps the
// local fallback and records the failure on the affected rows only.
func (c *Client) fetchRemoteExcerpts(
	ctx context.Context, remote []remoteExcerpt, inputs []excerptInput,
	summaries []mail.MessageSummary, finished []bool, length int,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fetcher, supported := c.send.ImapClient().(transport.MessageExcerptFetcher)
	if !supported || len(remote) == 0 {
		return nil
	}
	slices.SortFunc(remote, func(a, b remoteExcerpt) int { return a.index - b.index })
	var order []remoteExcerptMailbox
	groups := make(map[remoteExcerptMailbox][]remoteExcerpt)
	for _, row := range remote {
		key := remoteExcerptMailbox{accountID: row.target.accountID, mailbox: row.target.imapMailbox, uidvalidity: row.target.uidvalidity}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], row)
	}
	var mailboxes errgroup.Group
	mailboxes.SetLimit(enrichmentConcurrency)
	for _, key := range order {
		rows := groups[key]
		mailboxes.Go(func() error {
			if ctx.Err() != nil {
				return nil
			}
			uids := make([]uint32, len(rows))
			for index, row := range rows {
				uids[index] = row.target.uid
			}
			fetchCtx, cancel := hydrationFetchContext(ctx, 2*mail.IMAPExcerptTextBytes*int64(len(rows)))
			defer cancel()
			target := rows[0].target
			fetched, err := fetcher.FetchMessageExcerpts(fetchCtx, target.cfg, target.imapMailbox, target.uidvalidity, uids, mail.IMAPExcerptTextBytes)
			for _, row := range rows {
				source, found := fetched[row.target.uid]
				switch {
				case err != nil:
					inputs[row.index].err = err
				case !found:
					inputs[row.index].err = &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "message not returned by the IMAP excerpt FETCH"}
				case row.target.uidvalidity == 0 && !excerptMatchesMessageID(source.Source, row.target.messageID):
					inputs[row.index].err = &transport.TransportError{Code: transport.CodeIMAPMessageUIDMismatch, Message: "IMAP excerpt Message-ID differs from the local message"}
				default:
					inputs[row.index] = excerptInput{data: source.Source, complete: source.Complete, source: mail.ExcerptSourceIMAPPartial, cacheKey: inputs[row.index].cacheKey}
				}
				if ctx.Err() != nil {
					noteEnrichmentFailure(&summaries[row.index], ctx.Err())
				}
				c.applyExcerpt(ctx, &summaries[row.index], inputs[row.index], length)
				inputs[row.index].data = nil
				finished[row.index] = true
			}
			return nil
		})
	}
	if err := mailboxes.Wait(); err != nil {
		return err
	}
	return ctx.Err()
}

// excerptMatchesMessageID verifies a row fetched by an unverified local UID.
func excerptMatchesMessageID(source []byte, messageID string) bool {
	fetched, err := messageIDFromSource(bytes.NewReader(source))
	return err == nil && messageID != "" && fetched == messageID
}

// applyExcerpt builds the excerpt at the maximum length, stores a successful
// IMAP excerpt in the cache and cuts it to the requested length.
func (c *Client) applyExcerpt(ctx context.Context, summary *mail.MessageSummary, input excerptInput, length int) {
	noteEnrichmentFailure(summary, input.err)
	summary.ExcerptSource = input.source
	if input.source == mail.ExcerptSourceUnavailable {
		return
	}
	excerpt, complete := input.excerpt, input.complete
	if !input.cached {
		text, parsed, conversionErr := excerptText(ctx, input.data)
		excerpt, complete = mail.BuildExcerpt(text, mail.MaximumExcerptLength), input.complete && parsed
		noteEnrichmentFailure(summary, conversionErr)
		if input.source == mail.ExcerptSourceIMAPPartial && input.err == nil && conversionErr == nil && ctx.Err() == nil {
			// The cache is best effort; a failed write only costs a later fetch.
			_ = c.excerpts.store(input.cacheKey, cachedExcerpt{Excerpt: excerpt, Complete: complete})
		}
	}
	summary.Excerpt = cutExcerpt(excerpt, length)
	summary.ExcerptComplete = complete
}

// excerptNeedsRemote allows an IMAP partial fetch only when local content is
// missing. A complete local source larger than the cap already provides the
// same bounded prefix an IMAP partial fetch would return.
func excerptNeedsRemote(localErr error, localPartial bool) bool {
	if localErr != nil {
		return safeTargetedFallback(localErr)
	}
	return localPartial
}

// readExcerptSourceUnless opens the local source and reads at most the excerpt
// cap of it. skip is asked whether the source is partial before any byte is
// read; when it returns true nothing is read and skipped is set. A read error
// returns the bytes read up to it.
func (s *Store) readExcerptSourceUnless(
	ctx context.Context, ref string, skip func(partial bool) bool,
) (data []byte, complete bool, localPartial bool, skipped bool, resultErr error) {
	_, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		return nil, false, false, false, err
	}
	defer joinCloseError(&resultErr, source, "excerpt source")
	if skip != nil && skip(source.partial) {
		return nil, false, source.partial, true, nil
	}
	reader := mimeContextReader{ctx: ctx, reader: s.measuredSourceReader(source)}
	// The section length is exact, so the bounded prefix is read into one
	// buffer of its final size; a shorter file ends the read without error.
	data = make([]byte, min(max(source.length, 0), mail.MaximumExcerptSourceBytes))
	read, err := io.ReadFull(reader, data)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return data[:read], !source.partial && source.length <= mail.MaximumExcerptSourceBytes, source.partial, false, err
}

// rowHeaders carries the threading header result of a combined row read; err
// is what getMessageHeaders would have returned for the same source.
type rowHeaders struct {
	messageID string
	raw       string
	err       error
}

// readExcerptAndHeadersUnless serves a row that needs threading headers and an
// excerpt with one source open. It reads the excerpt prefix exactly like
// readExcerptSourceUnless and parses the header block from the same reader:
// from the prefix when it holds the block, continuing into the source
// otherwise. A declined excerpt read still yields the headers.
func (s *Store) readExcerptAndHeadersUnless(
	ctx context.Context, ref string, skip func(partial bool) bool, headers *rowHeaders,
) (data []byte, complete bool, localPartial bool, skipped bool, resultErr error) {
	resolved, source, err := s.openMessageSource(ctx, ref)
	if err != nil {
		headers.err = err
		return nil, false, false, false, err
	}
	defer func() {
		var closeErr error
		joinCloseError(&closeErr, source, "message source")
		if closeErr != nil {
			headers.err = errors.Join(headers.err, closeErr)
			resultErr = errors.Join(resultErr, closeErr)
		}
	}()
	reader := mimeContextReader{ctx: ctx, reader: s.measuredSourceReader(source)}
	headerSource := io.Reader(reader)
	if skip != nil && skip(source.partial) {
		skipped, localPartial = true, source.partial
	} else {
		data = make([]byte, min(max(source.length, 0), mail.MaximumExcerptSourceBytes))
		read, readErr := io.ReadFull(reader, data)
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			readErr = nil
		}
		data = data[:read]
		complete = !source.partial && source.length <= mail.MaximumExcerptSourceBytes
		localPartial, resultErr = source.partial, readErr
		headerSource = io.MultiReader(bytes.NewReader(data), reader)
	}
	parsed, err := sourceHeadersFromReader(headerSource)
	if err == nil {
		_, err = s.messageSummary(resolved)
	}
	headers.messageID, headers.raw, headers.err = parsed.MessageID, parsed.Raw, err
	return data, complete, localPartial, skipped, resultErr
}

// Input, decoded text and part count are independently bounded. Parsing uses
// original decoded text so the exact signature delimiter is not normalized away.
func excerptText(ctx context.Context, data []byte) (string, bool, error) {
	reader, err := messageMail.CreateReader(bytes.NewReader(data))
	if err != nil || reader == nil {
		return "", false, ctx.Err()
	}
	var plain, html strings.Builder
	remaining := mail.MaximumExcerptSourceBytes
	decodedComplete := true
	for range 64 {
		if ctx.Err() != nil {
			return preferredExcerptText(ctx, plain.String(), html.String(), false)
		}
		part, partErr := reader.NextPart()
		if errors.Is(partErr, io.EOF) {
			return preferredExcerptText(ctx, plain.String(), html.String(), decodedComplete)
		}
		if partErr != nil || part == nil {
			return preferredExcerptText(ctx, plain.String(), html.String(), false)
		}
		header, inline := part.Header.(*messageMail.InlineHeader)
		if !inline {
			continue
		}
		kind, parameters, typeErr := header.ContentType()
		if typeErr != nil {
			return preferredExcerptText(ctx, plain.String(), html.String(), false)
		}
		if kind != "text/plain" && kind != "text/html" {
			continue
		}
		text, readErr := io.ReadAll(io.LimitReader(part.Body, remaining))
		remaining -= int64(len(text))
		if !utf8.Valid(text) {
			decodedComplete = false
		}
		if kind == "text/plain" {
			if plain.Len() > 0 {
				plain.WriteByte('\n')
			}
			plain.WriteString(decodePlainText(text, parameters))
		} else {
			if html.Len() > 0 {
				html.WriteByte('\n')
			}
			html.Write(text)
		}
		if readErr != nil || remaining == 0 {
			return preferredExcerptText(ctx, plain.String(), html.String(), false)
		}
	}
	return preferredExcerptText(ctx, plain.String(), html.String(), false)
}

func preferredExcerptText(ctx context.Context, plain, html string, parsed bool) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return plain, false, err
	}
	if plain != "" {
		return plain, parsed, nil
	}
	text, err := mail.HTMLToPlainTextContext(ctx, []byte(html), int(mail.MaximumExcerptSourceBytes))
	return text, parsed && err == nil, err
}
