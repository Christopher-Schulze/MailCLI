package mailstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"

	"golang.org/x/sync/singleflight"
)

type Client struct {
	// store and storeErr are set once by loadStore; read them only after
	// loadStore, openError or a true storeOpened.
	store       *Store
	storeErr    error
	openStore   func() (*Store, error)
	storeOnce   sync.Once
	storeLoaded atomic.Bool
	// fallback serves explicitly documented Apple Events operations such as
	// live diagnostics, draft workflows, sync, and store-unavailable listing.
	// IMAP mutation target resolution must never consult it.
	fallback          mail.FallbackGateway
	send              mail.SendTransport
	storeOpenDuration time.Duration
	mailboxCacheMu    sync.Mutex
	mailboxCache      map[string]mailboxCacheEntry
	mailboxLoads      singleflight.Group
	mutationMu        sync.Mutex
	copyAttempts      map[string]transport.MutationEvidence
	excerpts          excerptCache
}

type accountBindingSnapshotContextKey struct{}

type accountBindingSnapshot struct {
	client *Client
	// bindingsMu guards the lazily loaded document; a load that ended with
	// its caller's cancellation is not kept, so the next reader loads again.
	bindingsMu       sync.Mutex
	bindingsLoaded   bool
	bindings         mail.AccountBindingFile
	err              error
	mailboxRecordsMu sync.Mutex
	// mailboxRecords holds only successfully queried per-account catalogs.
	mailboxRecords map[string][]mailboxRecord
}

// WithAccountBindingSnapshot scopes one lazily loaded binding document to an invocation context.
func (c *Client) WithAccountBindingSnapshot(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return ctx
	}
	if snapshot, ok := ctx.Value(accountBindingSnapshotContextKey{}).(*accountBindingSnapshot); ok && snapshot.client == c {
		return ctx
	}
	return context.WithValue(ctx, accountBindingSnapshotContextKey{}, &accountBindingSnapshot{client: c})
}

func (c *Client) accountBindingsForResolution(ctx context.Context) (mail.AccountBindingFile, error) {
	snapshot, ok := ctx.Value(accountBindingSnapshotContextKey{}).(*accountBindingSnapshot)
	if !ok || snapshot.client != c {
		return c.loadAccountBindingsForResolution(ctx)
	}
	snapshot.bindingsMu.Lock()
	defer snapshot.bindingsMu.Unlock()
	if !snapshot.bindingsLoaded {
		bindings, err := c.loadAccountBindingsForResolution(ctx)
		if err != nil && ctx.Err() != nil {
			return mail.AccountBindingFile{}, err
		}
		snapshot.bindings, snapshot.err, snapshot.bindingsLoaded = bindings, err, true
	}
	return snapshot.bindings, snapshot.err
}

func accountMailboxRecordsCache(ctx context.Context, store *Store) (*accountBindingSnapshot, bool) {
	if ctx == nil {
		return nil, false
	}
	snapshot, ok := ctx.Value(accountBindingSnapshotContextKey{}).(*accountBindingSnapshot)
	return snapshot, ok && snapshot.client.store == store
}

func (c *Client) loadAccountBindingsForResolution(ctx context.Context) (mail.AccountBindingFile, error) {
	bindingStore := c.send.AccountBindings
	if bindingStore == nil && c.loadStore() != nil {
		bindingStore = c.loadStore().accountBindings
	}
	if bindingStore == nil {
		return mail.AccountBindingFile{Version: mail.AccountBindingVersion, Bindings: []mail.AccountBinding{}}, nil
	}
	return bindingStore.LoadAccountBindings(ctx)
}

// storeOpenTimeout bounds the lazy store open of one invocation.
const storeOpenTimeout = 15 * time.Second

// NewClient prepares a client whose store opens on first use under ctx, so a
// command that fails argument validation or never reads the store does not pay
// for generation discovery, the preference read, the SQLite open or the schema
// check.
func NewClient(ctx context.Context, fallback mail.FallbackGateway, config Config, send mail.SendTransport) *Client {
	if ctx == nil {
		ctx = context.Background()
	}
	if config.AccountBindings == nil {
		config.AccountBindings = send.AccountBindings
	}
	if config.AccountBindings == nil {
		config.AccountBindings = mail.DefaultAccountBindingStore()
	}
	if send.AccountBindings == nil {
		send.AccountBindings = config.AccountBindings
	}
	return &Client{
		openStore: func() (*Store, error) {
			openCtx, cancel := context.WithTimeout(ctx, storeOpenTimeout)
			defer cancel()
			return Open(openCtx, config)
		},
		fallback: fallback, send: send,
		mailboxCache: make(map[string]mailboxCacheEntry),
		copyAttempts: make(map[string]transport.MutationEvidence),
		excerpts:     excerptCache{dir: config.ExcerptCacheDirectory},
	}
}

// loadStore opens the store once, on first use, and returns it; nil means the
// open failed with storeErr. A client built with a store (tests) has no opener.
func (c *Client) loadStore() *Store {
	c.storeOnce.Do(func() {
		if c.openStore != nil {
			started := time.Now()
			c.store, c.storeErr = c.openStore()
			c.storeOpenDuration = time.Since(started)
		}
		c.storeLoaded.Store(true)
	})
	return c.store
}

// openError returns the store open failure after opening the store if needed.
func (c *Client) openError() error {
	c.loadStore()
	return c.storeErr
}

// storeOpened reports whether the store open already ran, without starting it.
func (c *Client) storeOpened() bool {
	return c.openStore == nil || c.storeLoaded.Load()
}

func (c *Client) ComposeWriteSupportError() error {
	capability, ok := c.fallback.(mail.ComposeWriteGate)
	if !ok {
		return nil
	}
	return capability.ComposeWriteSupportError()
}

func (c *Client) Close() error {
	c.invalidateMailboxCache()
	if !c.storeOpened() || c.loadStore() == nil {
		return nil
	}
	return c.loadStore().Close()
}

func (c *Client) Probe(ctx context.Context, live bool) mail.DiagnosticReport {
	report, _ := c.ProbeWithDiagnostics(ctx, live)
	return report
}

func (c *Client) ProbeWithDiagnostics(
	ctx context.Context,
	live bool,
) (mail.DiagnosticReport, []mail.DiagnosticTiming) {
	c.loadStore()
	platformStarted := time.Now()
	checks := c.platformChecks(ctx, live)
	timings := []mail.DiagnosticTiming{
		{Phase: "store_open", Milliseconds: float64(c.storeOpenDuration.Microseconds()) / 1000},
		{Phase: "platform_probe", Milliseconds: float64(time.Since(platformStarted).Microseconds()) / 1000},
	}
	if c.openError() != nil {
		code := "mail_store_unavailable"
		var typed interface{ ErrorCode() string }
		if errors.As(c.openError(), &typed) {
			code = typed.ErrorCode()
		}
		checks = append(checks, mail.Check{
			Name: "mail-store-read", Status: "fail", Code: code, Detail: c.openError().Error(),
		})
		return mail.DiagnosticReport{Checks: checks}, timings
	}
	checks = append(checks, mail.Check{
		Name: "mail-store-read", Status: "pass",
		Detail: "strict read-only WAL access; schema " + c.loadStore().SchemaFingerprint(),
	})
	if profile, known := c.StoreProfile(); known {
		checks = append(checks, mail.Check{
			Name: "mail-store-profile", Status: "pass", Detail: storeProfileDetail(profile),
		})
	}
	checks = append(checks, c.sendBindingCheck(ctx))
	return mail.DiagnosticReport{Checks: checks}, timings
}

// sendBindingCheck warns about IMAP accounts without a send binding: their
// replies and account-scoped drafts fail with account_binding_missing. It
// never fails doctor, because reading mail needs no binding.
func (c *Client) sendBindingCheck(ctx context.Context) mail.Check {
	check := mail.Check{Name: "send-bindings", Status: "pass"}
	catalog, err := c.loadStore().ListAccountCatalog(ctx)
	if err != nil {
		check.Status, check.Detail = "not-run", "account catalog unavailable: "+err.Error()
		return check
	}
	bound := 0
	var commands []string
	for _, account := range catalog.Accounts {
		if account.Type != mail.AccountTypeIMAP {
			continue
		}
		if account.IdentityCoverage.Source == mail.SenderIdentityCoverageSourceAccountBinding {
			bound++
			continue
		}
		address := "ADDRESS"
		if len(account.EmailAddresses) > 0 {
			address = account.EmailAddresses[0]
		}
		commands = append(commands, "mailcli send setup --from "+address+" --account "+account.Ref)
	}
	if len(commands) == 0 {
		check.Detail = fmt.Sprintf("%d IMAP account(s) bound for sending", bound)
		return check
	}
	check.Status = "warn"
	check.Detail = fmt.Sprintf("%d IMAP account(s) cannot send until bound; run: %s", len(commands), strings.Join(commands, "; "))
	return check
}

// StoreProfile reports whether the opened Envelope Index carries the exact
// verified profile or an unverified one whose required capabilities still
// verify. It never opens the store: before the first store use the profile is
// unknown.
func (c *Client) StoreProfile() (mail.StoreProfile, bool) {
	if c == nil || !c.storeOpened() || c.loadStore() == nil {
		return mail.StoreProfile{}, false
	}
	capability := c.loadStore().capability
	profile := mail.StoreProfile{
		State:                     mail.StoreProfileVerified,
		MinorVersion:              capability.MinorVersion,
		SupportedMinorVersion:     supportedMinorVersion,
		FrameworkVersion:          capability.FrameworkVersion,
		SupportedFrameworkVersion: supportedFrameworkVersion,
	}
	if !capability.ProfileVerified {
		profile.State = mail.StoreProfileUnverified
		profile.Code = mail.StoreProfileUnverifiedCode
	}
	return profile, true
}

func storeProfileDetail(profile mail.StoreProfile) string {
	if profile.Unverified() {
		return fmt.Sprintf(
			"profile unverified: observed %s/%s/%s differs from verified %s/%s/%s; schema capabilities verified; run mailcli update for a release that verifies it",
			supportedStoreVersion, profile.MinorVersion, profile.FrameworkVersion,
			supportedStoreVersion, profile.SupportedMinorVersion, profile.SupportedFrameworkVersion,
		)
	}
	return "profile verified"
}

func (c *Client) platformChecks(ctx context.Context, live bool) []mail.Check {
	if c.fallback == nil {
		return nil
	}
	return c.fallback.Probe(ctx, live).Checks
}

func (c *Client) ListAccounts(ctx context.Context) ([]mail.Account, error) {
	if c.loadStore() != nil {
		return c.loadStore().ListAccounts(ctx)
	}
	if c.fallback == nil || nestedErrorCode(c.openError()) == "mail_store_not_initialized" {
		return nil, c.readUnavailableError()
	}
	return c.fallback.ListAccounts(ctx)
}

func (c *Client) ListMailboxes(
	ctx context.Context,
	request mail.ListMailboxesRequest,
) ([]mail.Mailbox, error) {
	if c.loadStore() != nil {
		return c.loadStore().ListMailboxes(ctx, request)
	}
	if err := c.namedOpenError(); err != nil {
		return nil, err
	}
	return nil, operationError(
		"safe_mailbox_listing_unavailable",
		"safe mailbox listing requires the supported local Mail store; no recursive Apple Events scan will be attempted: "+c.readUnavailableError().Error(),
	)
}

func (c *Client) ListMessages(
	ctx context.Context,
	request mail.ListMessagesRequest,
) (mail.MessagePage, error) {
	if c.loadStore() != nil {
		return c.loadStore().ListMessages(ctx, request)
	}
	if nestedErrorCode(c.openError()) == "mail_store_not_initialized" {
		return mail.MessagePage{}, c.openError()
	}
	if !strings.HasPrefix(request.MailboxRef, "mbx_") || request.AccountRef != "" {
		if err := c.namedOpenError(); err != nil {
			return mail.MessagePage{}, err
		}
		return mail.MessagePage{}, operationErrorWithCause("safe_message_listing_unavailable",
			"unified inbox and mailbox selectors require the supported local Mail store; no Apple Events global scan was attempted", c.readUnavailableError())
	}
	if c.fallback == nil {
		return mail.MessagePage{}, c.readUnavailableError()
	}
	return c.fallback.ListMessages(ctx, request)
}

func (c *Client) SearchMessages(
	ctx context.Context,
	query mail.PreparedQuery,
) (mail.SearchPage, error) {
	if c.loadStore() == nil {
		if err := c.namedOpenError(); err != nil {
			return mail.SearchPage{}, err
		}
		return mail.SearchPage{}, operationError(
			"safe_search_unavailable",
			"safe search requires the supported local Mail store; no Apple Events global scan will be attempted: "+c.readUnavailableError().Error(),
		)
	}
	return c.loadStore().SearchMessages(ctx, query)
}

func (c *Client) GetMessage(ctx context.Context, ref string) (mail.Message, error) {
	return c.readMessage(ctx, ref, false)
}

func (c *Client) OpenDraft(ctx context.Context, ref string) (mail.Message, error) {
	return c.readMessage(ctx, ref, true)
}

func (c *Client) readMessage(ctx context.Context, ref string, openDraft bool) (mail.Message, error) {
	if mailref.IsServerRef(ref) {
		if openDraft {
			return mail.Message{}, &mail.ValidationError{
				Code: "invalid_reference", Message: "a server ref cannot open a draft; use the local ref once Mail.app has synced the message",
			}
		}
		return c.readServerMessage(ctx, ref)
	}
	if err := c.unavailableMessageRefError(ref); err != nil {
		return mail.Message{}, err
	}
	var local mail.Message
	hasLocal := false
	var localErr error
	if c.loadStore() != nil {
		localCtx, cancelLocal := localReadOrResolveContext(ctx)
		local, localErr = c.loadStore().GetMessage(localCtx, ref)
		cancelLocal()
		hasLocal = localErr == nil
		if localErr == nil && local.ContentComplete {
			return local, nil
		}
		if localErr == nil && c.send.ImapClient() == nil {
			// No IMAP fallback available; return what we have.
			return local, nil
		}
		if localErr != nil && !safeTargetedFallback(localErr) {
			return mail.Message{}, localErr
		}
	}
	if c.send.ImapClient() != nil {
		rawSource, size, summary, rawErr := c.hydrateMessageSource(ctx, ref)
		if rawErr == nil {
			if size > 0 {
				message, err := messageFromRawReader(ctx, local, summary, rawSource)
				return message, errors.Join(err, rawSource.Close())
			}
			rawErr = rawSource.Close()
		}
		// IMAP fallback failed. Preserve both local and remote causes so the
		// caller sees the full picture.
		if rawErr != nil && hasLocal {
			remoteErr := typedHydrationFailure(rawErr)
			local.Hydration = messageHydrationDiagnostic(ctx, local, remoteErr)
			return local, newHydrationError("read message", incompleteMessageCause(local), remoteErr)
		}
		if rawErr != nil && localErr != nil {
			return mail.Message{}, newHydrationError("read message", localErr, rawErr)
		}
	}
	if hasLocal {
		// Local content is incomplete and no IMAP fallback succeeded.
		return local, nil
	}
	if localErr != nil {
		return mail.Message{}, localErr
	}
	return mail.Message{}, c.readUnavailableError()
}

func messageFromRawReader(ctx context.Context, base mail.Message, summary mail.MessageSummary, raw io.ReadSeeker) (mail.Message, error) {
	return messageFromRawReaderForDraft(ctx, base, summary, raw, false)
}

func messageFromRawReaderForDraft(ctx context.Context, base mail.Message, summary mail.MessageSummary, raw io.ReadSeeker,
	retainDraftHTML bool) (mail.Message, error) {
	// A completed source is replayable local data. Keep its Close ownership
	// with the caller; context-aware reads need no separate close watcher.
	document, err := parseMIMEDocumentWithLimitsAndRetention(ctx, mimeContextReader{ctx: ctx, reader: raw}, false, false, false,
		defaultMIMEParseBudgetLimits(), true, retainDraftHTML)
	if err != nil {
		return mail.Message{}, err
	}
	if _, err := raw.Seek(0, io.SeekStart); err != nil {
		return mail.Message{}, err
	}
	headers, err := readRawHeaders(mimeContextReader{ctx: ctx, reader: raw})
	if err != nil {
		return mail.Message{}, err
	}
	attachments := attachmentsFromMIMEParts(document.Parts)
	base.Summary = summary
	base.ReplyTo = document.ReplyTo
	base.Summary.MessageID = document.MessageID
	base.Summary.AttachmentCount = len(attachments)
	base.To = document.To
	base.CC = document.CC
	base.BCC = document.BCC
	base.Headers = headers
	base.Content = document.Content
	base.DraftHTML = document.DraftHTML
	base.DraftPlain = document.DraftPlain
	base.InlineContentIDs = cloneStringMap(document.InlineContentIDs)
	base.ContentSource = "imap_raw"
	base.ContentComplete = document.Complete
	base.MissingParts = append([]string(nil), document.MissingParts...)
	base.Attachments = attachments
	return base, nil
}

func (c *Client) GetRawSource(ctx context.Context, ref string) (string, error) {
	if mailref.IsServerRef(ref) {
		return c.rawServerSource(ctx, ref)
	}
	if err := c.unavailableMessageRefError(ref); err != nil {
		return "", err
	}
	var localErr error
	if c.loadStore() != nil {
		localCtx, cancelLocal := localReadOrResolveContext(ctx)
		raw, err := c.loadStore().GetRawSource(localCtx, ref)
		cancelLocal()
		if err == nil {
			return raw, nil
		}
		if !safeTargetedFallback(err) {
			return "", err
		}
		localErr = err
	}
	if c.send.ImapClient() != nil {
		source, size, _, rawErr := c.hydrateMessageSource(ctx, ref)
		if rawErr != nil {
			return "", newHydrationError("read raw source", localErr, rawErr)
		}
		raw, rawErr := readHydratedRawSource(ctx, source, size)
		if rawErr != nil {
			return "", newHydrationError("read raw source", localErr, rawErr)
		}
		if size > 0 {
			return raw, nil
		}
	}
	if localErr != nil {
		return "", localErr
	}
	return "", c.readUnavailableError()
}

func (c *Client) WriteRawSource(ctx context.Context, ref string, writer io.Writer) error {
	if mailref.IsServerRef(ref) {
		return c.writeServerRawSource(ctx, ref, writer)
	}
	if err := c.unavailableMessageRefError(ref); err != nil {
		return err
	}
	var localErr error
	if c.loadStore() != nil {
		localCtx, cancelLocal := localReadOrResolveContext(ctx)
		err := c.loadStore().WriteRawSource(localCtx, ref, writer)
		cancelLocal()
		if err == nil {
			return nil
		}
		if !safeTargetedFallback(err) {
			return err
		}
		localErr = err
	}
	if c.send.ImapClient() != nil {
		source, size, _, rawErr := c.hydrateMessageSource(ctx, ref)
		if rawErr != nil {
			return newHydrationError("write raw source", localErr, rawErr)
		}
		if size > 0 {
			return errors.Join(copyHydratedSource(ctx, writer, source, size), source.Close())
		}
		if err := source.Close(); err != nil {
			return err
		}
	}
	if localErr != nil {
		return localErr
	}
	return c.readUnavailableError()
}

func (c *Client) SaveAttachmentTo(
	ctx context.Context,
	messageRef string,
	attachmentID string,
	outputPath string,
) error {
	_, err := c.SaveAttachmentToWithEvidence(ctx, messageRef, attachmentID, outputPath)
	return err
}

func (c *Client) SaveAttachmentToWithEvidence(
	ctx context.Context,
	messageRef string,
	attachmentID string,
	outputPath string,
) (mail.AttachmentEvidence, error) {
	if mailref.IsServerRef(messageRef) {
		return c.saveServerAttachment(ctx, messageRef, attachmentID, outputPath)
	}
	if err := c.unavailableMessageRefError(messageRef); err != nil {
		return mail.AttachmentEvidence{}, err
	}
	var localErr error
	if c.loadStore() != nil {
		localCtx, cancelLocal := localReadOrResolveContext(ctx)
		evidence, err := c.loadStore().saveAttachmentToWithEvidence(localCtx, messageRef, attachmentID, outputPath)
		if err == nil {
			cancelLocal()
			return evidence, nil
		}
		if !safeTargetedFallback(err) {
			cancelLocal()
			return mail.AttachmentEvidence{}, err
		}
		localErr = err
		// Local materialization beats hydration: if Mail stored the
		// attachment as an external file, copying it needs no IMAP traffic
		// even when the .emlx source is partial or missing.
		evidence, saved, materializedErr := c.loadStore().saveMaterializedAttachmentWithEvidence(
			localCtx, messageRef, attachmentID, outputPath,
		)
		cancelLocal()
		if materializedErr != nil {
			return mail.AttachmentEvidence{}, materializedErr
		}
		if saved {
			return evidence, nil
		}
	}
	if c.send.ImapClient() != nil {
		source, size, _, rawErr := c.hydrateMessageSource(ctx, messageRef)
		if rawErr != nil {
			return mail.AttachmentEvidence{}, newHydrationError("save attachment", localErr, rawErr)
		}
		if size > 0 {
			evidence, err := extractMIMEAttachmentWithEvidence(ctx, source, attachmentID, outputPath)
			return evidence, errors.Join(err, source.Close())
		}
		if err := source.Close(); err != nil {
			return mail.AttachmentEvidence{}, err
		}
	}
	if localErr != nil {
		return mail.AttachmentEvidence{}, localErr
	}
	return mail.AttachmentEvidence{}, c.readUnavailableError()
}

func (c *Client) SaveDraft(ctx context.Context, _ mail.Draft) (mail.MessageSummary, error) {
	if err := c.ComposeWriteSupportError(); err != nil {
		return mail.MessageSummary{}, err
	}
	return mail.MessageSummary{}, c.safeWriteUnavailableError()
}

func (c *Client) ReconcileDraftSave(
	ctx context.Context,
	draft mail.Draft,
	attempt mail.DraftSaveAttempt,
) (mail.DraftSaveEvidence, error) {
	baseline, err := c.draftSaveBaseline(ctx, attempt.ObservationBaseline)
	if err != nil {
		return mail.DraftSaveEvidence{}, err
	}
	evidence := mail.DraftSaveEvidence{
		InvocationStarted: attempt.InvocationStarted, AcceptedByMail: attempt.AcceptedByMail,
		ObservationBaseline: c.loadStore().exportSendBaseline(baseline),
		Materialized:        cloneSaveMaterialization(attempt.Materialized),
	}
	observationDraft, err := c.materializedObservationDraft(ctx, draft, attempt.Materialized)
	if err != nil {
		return evidence, err
	}
	observed, found, err := c.loadStore().observeMailboxCandidate(ctx, baseline, observationDraft, false)
	if err != nil || !found {
		return evidence, err
	}
	evidence.InvocationStarted = true
	evidence.AcceptedByMail = true
	evidence.ObservedMessage = observed
	return evidence, nil
}

func (c *Client) draftSaveBaseline(
	ctx context.Context,
	prepared *mail.SendObservationBaseline,
) (sendBaseline, error) {
	if c.loadStore() == nil {
		return sendBaseline{}, c.safeWriteUnavailableError()
	}
	if prepared != nil {
		return c.loadStore().importSendBaseline(prepared)
	}
	return c.loadStore().captureMailboxBaseline(
		ctx, mailboxAttributeDrafts, "draft_store_unavailable",
		"no active Drafts mailbox is available in the local Mail store",
	)
}

func cloneSaveMaterialization(value *mail.SendMaterialization) *mail.SendMaterialization {
	if value == nil {
		return nil
	}
	clone := *value
	clone.To = append([]mail.Recipient(nil), value.To...)
	clone.CC = append([]mail.Recipient(nil), value.CC...)
	clone.BCC = append([]mail.Recipient(nil), value.BCC...)
	if value.Body != nil {
		body := *value.Body
		clone.Body = &body
	}
	return &clone
}

// SendDraft submits the draft over direct SMTP and mirrors it into the
// account's Sent mailbox without touching Mail.app automation. It performs
// no local claim handling and never resubmits after an accepted submission,
// even when the mirror fails; the partial transport evidence is returned
// alongside the mirror error.
func (c *Client) SendDraft(ctx context.Context, draft mail.Draft) (mail.TransportEvidence, error) {
	return mail.DeliverViaTransport(ctx, c.send, draft)
}

func (c *Client) ReconcileSend(
	ctx context.Context,
	draft mail.Draft,
	attempt mail.SendAttempt,
) (mail.SendEvidence, error) {
	if c.loadStore() == nil {
		return mail.SendEvidence{}, c.safeWriteUnavailableError()
	}
	baseline, err := c.loadStore().importSendBaseline(attempt.ObservationBaseline)
	if err != nil {
		return mail.SendEvidence{}, err
	}
	observationDraft, err := c.materializedObservationDraft(ctx, draft, attempt.Materialized)
	if err != nil {
		return mail.SendEvidence{}, err
	}
	observed, found, err := c.loadStore().observeSent(ctx, baseline, observationDraft)
	evidence := mail.SendEvidence{
		InvocationStarted:   attempt.InvocationStarted,
		AcceptedByMail:      attempt.AcceptedByMail,
		ObservationBaseline: c.loadStore().exportSendBaseline(baseline),
	}
	if err != nil || !found {
		return evidence, err
	}
	evidence.InvocationStarted = true
	evidence.AcceptedByMail = true
	evidence.SentStoreObserved = true
	evidence.ObservedMessageRef = observed.Ref
	return evidence, nil
}

func (c *Client) materializedObservationDraft(
	ctx context.Context,
	draft mail.Draft,
	materialized *mail.SendMaterialization,
) (mail.Draft, error) {
	if materialized == nil {
		return mail.Draft{}, operationError(
			"send_materialization_missing",
			"Mail.app did not return the final native headers and body required for exact store observation",
		)
	}
	if materialized.Body == nil {
		return mail.Draft{}, operationError(
			"send_materialization_invalid",
			"Mail.app returned no final native body for exact store observation",
		)
	}
	result := draft
	result.From = materialized.From
	result.To = append([]mail.Recipient(nil), materialized.To...)
	result.CC = append([]mail.Recipient(nil), materialized.CC...)
	result.BCC = append([]mail.Recipient(nil), materialized.BCC...)
	result.Subject = materialized.Subject
	body := *materialized.Body
	result.ExpectedBody = &body
	if parsedAddress(result.From) == "" || len(result.To)+len(result.CC)+len(result.BCC) == 0 {
		return mail.Draft{}, operationError(
			"send_materialization_invalid", "Mail.app returned incomplete native send headers",
		)
	}
	if _, valid := draftRecipientAddressSets(result); !valid {
		return mail.Draft{}, operationError(
			"send_materialization_invalid", "Mail.app returned invalid or duplicate native recipients",
		)
	}
	if draft.Kind == mail.DraftKindForward {
		native, err := c.sourceAttachmentFingerprints(ctx, draft.SourceRef)
		if err != nil {
			return mail.Draft{}, err
		}
		result.Attachments = append(native, draft.Attachments...)
	}
	if materialized.AttachmentCount != len(result.Attachments) {
		if materialized.AttachmentCount < len(result.Attachments) {
			return mail.Draft{}, operationError(
				"send_materialization_invalid",
				fmt.Sprintf("Mail.app materialized %d attachments; at least %d reviewed or forwarded attachments are required", materialized.AttachmentCount, len(result.Attachments)),
			)
		}
	}
	count := materialized.AttachmentCount
	result.ExpectedAttachmentCount = &count
	return result, nil
}

func (c *Client) sourceAttachmentFingerprints(
	ctx context.Context,
	ref string,
) (result []mail.DraftAttachment, resultErr error) {
	if c.loadStore() == nil {
		return nil, c.safeWriteUnavailableError()
	}
	_, source, err := c.loadStore().openMessageSource(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer joinCloseError(&resultErr, source, "forward source")
	if source.partial {
		return nil, operationError(
			"forward_source_incomplete", "forward source is partial; original attachments cannot be proven",
		)
	}
	document, err := parseMIMEDocumentWithContext(ctx, source.Reader(), false, true, false)
	if err != nil {
		return nil, err
	}
	if document.budget != nil && document.budget.error() != nil {
		return nil, operationError(
			"forward_source_incomplete", "forward source MIME budget prevented complete attachment coverage",
		)
	}
	identifiers := make([]string, 0, len(document.Parts))
	for identifier := range document.Parts {
		identifiers = append(identifiers, identifier)
	}
	sort.Strings(identifiers)
	attachments := make([]mail.DraftAttachment, 0, len(identifiers))
	for _, identifier := range identifiers {
		part := document.Parts[identifier]
		if part.Name == "" || !part.Complete || part.Size < 0 || part.SHA256 == "" {
			return nil, operationError(
				"forward_source_incomplete", "forward source attachment bytes cannot be proven",
			)
		}
		attachments = append(attachments, mail.DraftAttachment{
			Path: part.Name, Size: part.Size, SHA256: part.SHA256,
		})
	}
	return attachments, nil
}

// rejectUnconfirmedDraftMutation protects the draft behind a local ref; a
// server ref is checked by completeServerMutationTarget.
func (c *Client) rejectUnconfirmedDraftMutation(ctx context.Context, ref string, allowed bool) error {
	if allowed {
		return nil
	}
	isDraft, err := c.loadStore().messageInSpecialMailbox(ctx, ref, mailboxAttributeDrafts)
	if err != nil {
		return err
	}
	if !isDraft {
		return nil
	}
	return draftMutationConfirmationRequired()
}

func draftMutationConfirmationRequired() error {
	return &Error{
		Code:    "draft_mutation_confirmation_required",
		Message: "source message is in Drafts; repeat with --allow-draft only after closing any editor for that draft",
		Flag:    "--allow-draft",
	}
}

func (c *Client) Sync(ctx context.Context, accountRef string) error {
	if c.fallback == nil {
		return c.writeUnavailableError()
	}
	return c.fallback.Sync(ctx, accountRef)
}

// MessageThreadSource resolves the reply/forward derivation inputs from the
// source message's header block (header-only read, no body scan). The
// message's current membership is revalidated as part of the source open. The
// headers of a server ref are read over IMAP.
func (c *Client) MessageThreadSource(ctx context.Context, ref string) (mail.ThreadSource, error) {
	if mailref.IsServerRef(ref) {
		headers, _, err := c.hydrateMessageHeaders(ctx, ref)
		if err != nil {
			return mail.ThreadSource{}, err
		}
		return threadSourceFromHeaders(headers)
	}
	if c.loadStore() == nil {
		if err := c.unavailableMessageRefError(ref); err != nil {
			return mail.ThreadSource{}, err
		}
		return mail.ThreadSource{}, c.safeWriteUnavailableError()
	}
	localCtx, cancelLocal := localReadOrResolveContext(ctx)
	_, source, localErr := c.loadStore().openMessageSource(localCtx, ref)
	var headers sourceHeaders
	if localErr == nil {
		headers, localErr = sourceHeadersFromReader(mimeContextReader{ctx: localCtx, reader: source.Reader()})
		localErr = errors.Join(localErr, source.Close())
	}
	cancelLocal()
	if localErr != nil {
		_, hasHeaderFetcher := c.send.ImapClient().(transport.MessageHeaderFetcher)
		if !safeTargetedFallback(localErr) || !hasHeaderFetcher {
			return mail.ThreadSource{}, localErr
		}
		var summary mail.MessageSummary
		var remoteErr error
		headers, summary, remoteErr = c.hydrateMessageHeaders(ctx, ref)
		if remoteErr != nil {
			return mail.ThreadSource{}, newHydrationError("read thread source headers", localErr, remoteErr)
		}
		if summary.MessageID != "" && headers.MessageID != summary.MessageID {
			return mail.ThreadSource{}, &transport.TransportError{
				Code: transport.CodeIMAPMessageUIDMismatch, Message: "IMAP thread source Message-ID differs from the bound source",
			}
		}
	}
	return threadSourceFromHeaders(headers)
}

func threadSourceFromHeaders(headers sourceHeaders) (mail.ThreadSource, error) {
	if headers.MessageID == "" {
		return mail.ThreadSource{}, operationError(
			"invalid_message_source", "source message has no Message-ID header",
		)
	}
	// The composer writes threading headers verbatim, so the source message
	// id travels in its bracketed msg-id form; the header reader returns the
	// bare id.
	messageID := headers.MessageID
	if messageID != "" && !strings.HasPrefix(messageID, "<") {
		messageID = "<" + messageID + ">"
	}
	return mail.ThreadSource{
		Subject:             headers.Subject,
		Date:                headers.Date,
		From:                headers.From,
		FromDisplay:         headers.FromDisplay,
		FromParseError:      headers.FromError,
		ReplyTo:             headers.ReplyTo,
		ReplyToParseError:   headers.ReplyToError,
		To:                  headers.To,
		CC:                  headers.CC,
		MessageID:           messageID,
		References:          headers.References,
		InReplyTo:           headers.InReplyTo,
		RecipientParseError: errors.Join(headers.ToError, headers.CCError),
	}, nil
}

// OpenForwardSource opens one source-bound forwarding session for ref. It uses
// local content and locally materialized attachments first and performs at most
// one targeted IMAP hydration reused across quote and attachment extraction. A
// server ref always takes that hydration.
func (c *Client) OpenForwardSource(
	ctx context.Context,
	ref string,
	includeOriginal bool,
	includeAttachments bool,
) (mail.ForwardSource, error) {
	if mailref.IsServerRef(ref) {
		return c.openServerForwardSource(ctx, ref, includeOriginal, includeAttachments)
	}
	if err := c.unavailableMessageRefError(ref); err != nil {
		return nil, err
	}
	if c.loadStore() == nil {
		return nil, c.safeWriteUnavailableError()
	}

	var local localForwardMessage
	hasLocal := false
	var localErr error
	localCtx, cancelLocal := localReadOrResolveContext(ctx)
	local, localErr = c.loadStore().readLocalForwardMessage(localCtx, ref, includeOriginal, includeAttachments)
	cancelLocal()
	if localErr == nil {
		hasLocal = true
		if (!includeOriginal || local.bodyComplete) && (!includeAttachments || local.attachmentsComplete) {
			return &clientForwardSource{
				client:              c,
				ref:                 ref,
				boundResolved:       &local.resolved,
				thread:              local.thread,
				message:             local.message,
				bodyComplete:        local.bodyComplete,
				attachmentsComplete: local.attachmentsComplete,
			}, nil
		}
	} else if !safeTargetedFallback(localErr) {
		return nil, localErr
	}

	if c.send.ImapClient() != nil {
		rawSource, size, summary, remoteErr := c.hydrateMessageSource(ctx, ref)
		if remoteErr == nil && size > 0 {
			forwardSource, parseErr := c.buildHydratedForwardSource(
				ctx, ref, local, hasLocal, summary, rawSource, includeOriginal, includeAttachments,
			)
			if parseErr != nil {
				return nil, errors.Join(parseErr, rawSource.Close())
			}
			return forwardSource, nil
		}
		if remoteErr == nil {
			remoteErr = errors.Join(
				operationError("forward_source_incomplete", "IMAP hydration returned an empty message source"),
				rawSource.Close(),
			)
		}
		if hasLocal {
			remoteCause := typedHydrationFailure(remoteErr)
			local.message.Hydration = messageHydrationDiagnostic(ctx, local.message, remoteCause)
			return nil, newHydrationError("forward message", incompleteMessageCause(local.message), remoteCause)
		}
		return nil, newHydrationError("forward message", localErr, remoteErr)
	}

	if hasLocal {
		return &clientForwardSource{
			client:              c,
			ref:                 ref,
			boundResolved:       &local.resolved,
			thread:              local.thread,
			message:             local.message,
			bodyComplete:        local.bodyComplete,
			attachmentsComplete: local.attachmentsComplete,
		}, nil
	}
	return nil, localErr
}

func (c *Client) buildHydratedForwardSource(
	ctx context.Context,
	ref string,
	local localForwardMessage,
	hasLocal bool,
	summary mail.MessageSummary,
	rawSource io.ReadSeekCloser,
	includeOriginal bool,
	includeAttachments bool,
) (*clientForwardSource, error) {
	headers, err := sourceHeadersFromReader(mimeContextReader{ctx: ctx, reader: rawSource})
	if err != nil {
		return nil, err
	}
	if summary.MessageID != "" && strings.Trim(headers.MessageID, "<>") != strings.Trim(summary.MessageID, "<>") {
		return nil, &transport.TransportError{
			Code:    transport.CodeIMAPMessageUIDMismatch,
			Message: "IMAP forward source Message-ID differs from the bound source",
		}
	}
	thread, err := threadSourceFromHeaders(headers)
	if err != nil {
		return nil, err
	}
	if _, err := rawSource.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	document, err := parseMIMEDocumentWithLimitsAndRetention(
		ctx, mimeContextReader{ctx: ctx, reader: rawSource}, false, false, false,
		defaultMIMEParseBudgetLimits(), includeOriginal, includeOriginal,
	)
	if err != nil {
		return nil, err
	}
	attachments := attachmentsFromMIMEParts(document.Parts)
	base := mail.Message{}
	if hasLocal {
		base = local.message
	}
	base.Summary = summary
	base.Summary.MessageID = document.MessageID
	if base.Summary.MessageID == "" {
		base.Summary.MessageID = headers.MessageID
	}
	base.Summary.AttachmentCount = len(attachments)
	base.ReplyTo = document.ReplyTo
	base.To = document.To
	base.CC = document.CC
	base.BCC = document.BCC
	base.Headers = headers.Raw
	base.Content = document.Content
	base.DraftHTML = document.DraftHTML
	base.DraftPlain = document.DraftPlain
	base.InlineContentIDs = cloneStringMap(document.InlineContentIDs)
	base.ContentSource = "imap_raw"
	base.ContentComplete = document.Complete
	base.MissingParts = append([]string(nil), document.MissingParts...)
	base.Attachments = attachments

	bodyComplete := !includeOriginal || document.bodyComplete(false)
	attachmentsComplete := !includeAttachments || (document.structureComplete() && allAttachmentsDownloaded(attachments))
	var bound *resolvedMessage
	if hasLocal {
		copyResolved := local.resolved
		bound = &copyResolved
	} else {
		resolveCtx, cancelResolve := localReadOrResolveContext(ctx)
		resolved, resolveErr := c.loadStore().resolveMessage(resolveCtx, ref)
		cancelResolve()
		if resolveErr == nil {
			bound = &resolved
		}
	}
	return &clientForwardSource{
		client:              c,
		ref:                 ref,
		boundResolved:       bound,
		thread:              thread,
		message:             base,
		bodyComplete:        bodyComplete,
		attachmentsComplete: attachmentsComplete,
		hydrated:            rawSource,
	}, nil
}

func attachmentsFromMIMEParts(parts map[string]mimePart) []mail.Attachment {
	identifiers := make([]string, 0, len(parts))
	for identifier := range parts {
		identifiers = append(identifiers, identifier)
	}
	sort.Strings(identifiers)
	attachments := make([]mail.Attachment, 0, len(identifiers))
	for _, identifier := range identifiers {
		part := parts[identifier]
		attachment := mail.Attachment{
			ID:         identifier,
			Name:       part.Name,
			Size:       part.Size,
			SizeKnown:  part.Complete,
			Downloaded: part.Complete,
		}
		if part.MIMEType != "" {
			mediaType := part.MIMEType
			attachment.MIMEType = &mediaType
		}
		attachments = append(attachments, attachment)
	}
	return attachments
}

func allAttachmentsDownloaded(attachments []mail.Attachment) bool {
	for _, attachment := range attachments {
		if !attachment.Downloaded {
			return false
		}
	}
	return true
}

type clientForwardSource struct {
	client              *Client
	ref                 string
	boundResolved       *resolvedMessage
	thread              mail.ThreadSource
	message             mail.Message
	bodyComplete        bool
	attachmentsComplete bool
	hydrated            io.ReadSeekCloser
}

func (s *clientForwardSource) ThreadSource() mail.ThreadSource { return s.thread }
func (s *clientForwardSource) Message() mail.Message           { return s.message }
func (s *clientForwardSource) BodyComplete() bool              { return s.bodyComplete }
func (s *clientForwardSource) AttachmentsComplete() bool       { return s.attachmentsComplete }

func (s *clientForwardSource) StageMIMEAttachments(ctx context.Context, stage mail.ForwardAttachmentStage) (bool, error) {
	if s.hydrated == nil {
		return false, nil
	}
	if err := s.VerifyIdentity(ctx); err != nil {
		return true, err
	}
	return true, stageForwardMIMEParts(ctx, s.hydrated, s.message.Attachments, stage)
}

func (s *clientForwardSource) SaveAttachmentTo(ctx context.Context, attachmentID string, outputPath string) error {
	if err := s.VerifyIdentity(ctx); err != nil {
		return err
	}
	if s.hydrated != nil {
		if _, err := s.hydrated.Seek(0, io.SeekStart); err != nil {
			return err
		}
		_, err := extractMIMEAttachmentWithEvidence(ctx, s.hydrated, attachmentID, outputPath)
		return err
	}
	localCtx, cancelLocal := localReadOrResolveContext(ctx)
	defer cancelLocal()
	_, err := s.client.store.saveAttachmentToWithEvidence(localCtx, s.ref, attachmentID, outputPath)
	return err
}

func (s *clientForwardSource) VerifyIdentity(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.client == nil || s.client.store == nil || s.boundResolved == nil {
		return nil
	}
	resolveCtx, cancelResolve := localReadOrResolveContext(ctx)
	current, err := s.client.store.resolveMessage(resolveCtx, s.ref)
	cancelResolve()
	if err != nil {
		return err
	}
	if current.Reference.AccountID != s.boundResolved.Reference.AccountID ||
		!slices.Equal(current.Reference.MailboxPath, s.boundResolved.Reference.MailboxPath) ||
		current.Record.RowID != s.boundResolved.Record.RowID ||
		current.Record.RemoteID != s.boundResolved.Record.RemoteID {
		return operationError("stale_reference", "source message identity changed before forward publication")
	}
	return nil
}

func (s *clientForwardSource) Close() error {
	if s.hydrated == nil {
		return nil
	}
	err := s.hydrated.Close()
	s.hydrated = nil
	return err
}

// unavailableMessageRefError reports a malformed message ref as caller input
// before the unavailable store is reported, so an agent fixes the ref instead
// of asking the user for Full Disk Access.
func (c *Client) unavailableMessageRefError(ref string) error {
	if c.loadStore() != nil {
		return nil
	}
	if _, err := mailref.DecodeMessage(ref); err != nil {
		return &mail.ValidationError{Code: "invalid_reference", Message: "invalid message ref; use a current ref from a listing"}
	}
	return nil
}

func (c *Client) readUnavailableError() error {
	if c.openError() != nil {
		return c.openError()
	}
	return operationError("mail_store_unavailable", "local Mail store is unavailable")
}

// namedOpenError returns the store open failure when its code names the cause.
// Missing access returns nil: the caller's own safe_*_unavailable error asks
// for the same repair.
func (c *Client) namedOpenError() error {
	switch nestedErrorCode(c.openError()) {
	case "", "mail_store_unavailable":
		return nil
	}
	return c.openError()
}

func (c *Client) writeUnavailableError() error {
	return operationError("mail_automation_unavailable", "Mail.app automation backend is unavailable")
}

// safeWriteUnavailableError returns the store open failure. After a dispatched
// write store_changed and unsafe_message_source leave its effect unknown, so a
// failed open, which dispatched nothing, reports them as safe_write_unavailable.
func (c *Client) safeWriteUnavailableError() error {
	switch nestedErrorCode(c.openError()) {
	case "", "store_changed", "unsafe_message_source":
		return operationError(
			"safe_write_unavailable",
			"verified message mutation requires the supported read-only local Mail store; no unverified write was attempted",
		)
	}
	return c.openError()
}

func safeTargetedFallback(err error) bool {
	var typed *Error
	if !errors.As(err, &typed) {
		return false
	}
	switch typed.Code {
	case "raw_source_partial", "message_source_missing", "attachment_not_downloaded", "not_found",
		"store_bound_reference_required", "invalid_emlx":
		return true
	default:
		return false
	}
}
