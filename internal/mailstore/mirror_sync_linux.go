//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"errors"
	"io"
	stdmail "net/mail"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

const (
	linuxSyncInventoryWindows = 8
	linuxSyncWindowsPerSelect = 2
	linuxSyncRawBatch         = 16
	linuxSyncRawLimit         = 1024
	linuxSyncDeferredLimit    = 64
	linuxSyncPreviewLimit     = 20
	linuxSyncFreeSpaceReserve = 256 << 20
)

type mirrorRawDeferral struct{ cause error }

func (deferral *mirrorRawDeferral) Error() string { return deferral.cause.Error() }
func (deferral *mirrorRawDeferral) Unwrap() error { return deferral.cause }

// SyncAccount executes a bounded, restartable observation and raw-source pass.
// Profile credentials are resolved by the caller before either owner is held.
func (store *LinuxMirror) SyncAccount(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	profile accounts.Account, config transport.ImapConfig, mode mail.LinuxSyncMode) (mail.LinuxSyncAccountReport, error) {
	report := mail.LinuxSyncAccountReport{AccountID: profile.ID, Mailboxes: []mail.LinuxSyncMailboxReport{}}
	if client == nil || mode > mail.LinuxSyncPreview || !mailref.ValidUUID(profile.ID) || !profile.Enabled {
		return report, errors.New("invalid Linux synchronization request")
	}
	err := paths.WithAccountOwner(ctx, profile.ID, func() error {
		if err := paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
			return err
		}
		if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
			return err
		}
		if err := verifyMirrorCatalogScope(ctx, store.database, profile); err != nil {
			return err
		}
		listed, err := client.ListMirrorMailboxes(ctx, config)
		report.ListedMailboxes = len(listed)
		if err != nil {
			report.Gap = "catalog_incomplete"
			return err
		}
		catalog, err := buildMirrorCatalog(listed, profile.MailboxPolicy)
		if err != nil {
			return err
		}
		if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
			return err
		}
		if err := store.writeMirrorCatalog(ctx, profile, catalog, time.Now().Unix()); err != nil {
			return err
		}
		report.CatalogKnown, report.SelectedMailboxes = true, len(catalog.selected)
		report.UnmatchedIncludes = catalog.unmatchedInclude
		var failures error
		for _, entry := range catalog.selected {
			if mode == mail.LinuxSyncPreview && !strings.EqualFold(entry.ServerName, "INBOX") {
				continue
			}
			if ctx.Err() != nil {
				break
			}
			mailbox, err := store.syncMirrorMailbox(ctx, paths, client, profile, config, entry, mode)
			report.Mailboxes = append(report.Mailboxes, mailbox)
			if mailbox.ServerMessages != nil {
				report.ObservedMailboxes++
			}
			failures = errors.Join(failures, err)
		}
		if mode == mail.LinuxSyncRefresh && failures == nil && ctx.Err() == nil {
			report.Collection, failures = store.collectAbsentMirrorSources(ctx, paths, profile.ID, profile.CreatedRestoreEpoch)
		}
		if mode != mail.LinuxSyncPreview && failures == nil && ctx.Err() == nil {
			_, failures = store.backfillMirrorSearchColumns(ctx, profile.ID, mirrorSearchBackfillBatches)
		}
		if mode != mail.LinuxSyncPreview && failures == nil && ctx.Err() == nil {
			_, failures = store.backfillMirrorSearchTails(ctx, profile.ID, mirrorSearchBackfillBatches, mirrorSearchTailBatch, mirrorSearchTailBytes)
		}
		return errors.Join(failures, ctx.Err())
	})
	return report, err
}

// verifyMirrorProfile rereads the account catalog on every call, so a change
// during the invocation is still seen, but decodes and validates it only when
// its bytes differ from the snapshot the caller's handle shares.
func verifyMirrorProfile(ctx context.Context, paths statepaths.Paths, snapshot *accounts.CatalogSnapshot, expected accounts.Account) error {
	catalog, err := accounts.NewStore(paths).LoadShared(ctx, snapshot)
	if err != nil {
		return err
	}
	current, err := catalog.Find(expected.ID)
	if err != nil || !current.Enabled || current.Revision != expected.Revision {
		return errors.Join(ErrLinuxMirrorStale, err)
	}
	return nil
}

// mirrorProfileError classifies a verifyMirrorProfile failure for a caller
// that reports references: only a missing, disabled or changed profile makes
// the reference stale. Cancellation, deadlines and classified errors keep
// their codes; an unreadable account catalog keeps the code the gateway uses
// when it cannot load the catalog.
func mirrorProfileError(err error) error {
	if errors.Is(err, ErrLinuxMirrorStale) {
		return mirrorStaleReference()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return err
	}
	return operationErrorWithCause("account_configuration_failed", "read the Linux account catalog", err)
}

func (store *LinuxMirror) syncMirrorMailbox(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	profile accounts.Account, config transport.ImapConfig, entry mirrorCatalogEntry, mode mail.LinuxSyncMode) (mail.LinuxSyncMailboxReport, error) {
	report := mail.LinuxSyncMailboxReport{ServerName: entry.ServerName, DisplayPath: entry.DisplayPath}
	windows := linuxSyncInventoryWindows
	if mode == mail.LinuxSyncPreview {
		windows = 1
	}
	var mailbox LinuxMirrorMailbox
	var progress mirrorSyncProgress
	var resultErr error
	var deferredGap string
	var indexPending bool
	for start := 0; start < windows; start += linuxSyncWindowsPerSelect {
		current, saved, finished, err := store.syncInventoryGroup(ctx, paths, client, profile, config, entry,
			mode, start, min(windows, start+linuxSyncWindowsPerSelect), &report)
		if current.ID != 0 {
			mailbox, progress = current, saved
		}
		resultErr = err
		if resultErr != nil || finished {
			break
		}
	}
	if resultErr == nil && mode == mail.LinuxSyncRefresh && mailbox.ID != 0 {
		resultErr = store.materializeMirrorSources(ctx, paths, client, profile, config, mailbox)
		if resultErr == nil {
			report.CheckedSources, resultErr = store.auditMirrorBlobs(ctx, mailbox)
		} else if deferral, ok := errors.AsType[*mirrorRawDeferral](resultErr); ok {
			deferredGap, resultErr = mirrorSyncGap(deferral, report), nil
		}
		if resultErr == nil {
			_, pending, err := store.indexMirrorSearchBatch(ctx, profile, mailbox.ID)
			indexPending = pending
			if errors.Is(err, ErrLinuxMirrorSpace) {
				deferredGap = "disk_space"
			} else {
				resultErr = err
			}
		}
	}
	if mailbox.ID != 0 {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		durable, err := store.Mailbox(readCtx, mailbox.AccountID, mailbox.ServerName)
		if err == nil && durable.UIDValidity == mailbox.UIDValidity {
			mailbox = durable
			progress, err = store.syncProgress(readCtx, mailbox)
		} else if err == nil {
			err = ErrLinuxMirrorStale
		}
		resultErr = errors.Join(resultErr, err)
		counts, err := store.mirrorCounts(readCtx, mailbox)
		resultErr = errors.Join(resultErr, err)
		report.InventoryComplete, report.HeaderCount = mailbox.Inventory.Complete, counts.headers
		report.OldestUID, report.NewestUID = counts.lowestUID, counts.highestUID
		report.BackfillBefore, report.NewBefore = progress.historyBefore, progress.prefixBefore
		report.RawComplete, report.RawPending, report.RawDeferred = counts.rawComplete, counts.rawMissing, counts.deferred
		report.RawOversize, report.RawUnavailable, report.Indexed = counts.oversize, counts.unavailable, counts.indexed
		report.RawMissing, report.RawCorrupt, report.RawInaccessible = counts.missingBlob, counts.corrupt, counts.inaccessible
	}
	report.Gap = mirrorSyncGap(resultErr, report)
	if resultErr == nil && deferredGap != "" {
		report.Gap = deferredGap
	}
	if report.Gap == "" && indexPending {
		report.Gap = "index_pending"
	}
	return report, resultErr
}

func (store *LinuxMirror) syncInventoryGroup(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	profile accounts.Account, config transport.ImapConfig, entry mirrorCatalogEntry, mode mail.LinuxSyncMode,
	firstWindow, endWindow int, report *mail.LinuxSyncMailboxReport) (mailbox LinuxMirrorMailbox, progress mirrorSyncProgress, finished bool, resultErr error) {
	start, err := store.Mailbox(ctx, profile.ID, entry.ServerName)
	if err != nil && !errors.Is(err, ErrLinuxMirrorNotFound) {
		return mailbox, progress, false, err
	}
	saved, err := store.syncProgress(ctx, start)
	if err != nil {
		return mailbox, progress, false, err
	}
	checkpoint := imapclient.MirrorCheckpoint{UIDValidity: start.UIDValidity, HighestModSeq: saved.modSequence}
	if saved.verifyTarget != 0 {
		checkpoint.HighestModSeq = 0
	}
	err = client.WithMirrorMailbox(ctx, config, entry.ServerName, imapclient.MirrorObserveForPublication, checkpoint,
		func(remote *imapclient.MirrorMailbox) error {
			selection := remote.Selection()
			report.UIDValidity, report.UIDNext, report.Protocol = selection.UIDValidity, selection.UIDNext, string(selection.Protocol)
			report.ServerMessages = &selection.Exists
			current, err := store.syncMailboxIdentity(ctx, profile.ID, entry, selection)
			if err != nil {
				return err
			}
			if start.ID != 0 && (start.ID != current.ID || start.Revision != current.Revision) {
				return ErrLinuxMirrorStale
			}
			now := time.Now().Unix()
			current.AccountID, current.ServerName, current.DisplayPath = profile.ID, entry.ServerName, entry.DisplayPath
			current.Delimiter, current.Roles, current.Selectable = entry.Delimiter, entry.Roles, true
			current.ObjectID, current.UIDValidity, current.ObservedAt = selection.MailboxID, selection.UIDValidity, &now
			if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
				return err
			}
			mailbox, err = store.ObserveMailbox(ctx, current)
			if err != nil {
				return err
			}
			report.ObservedUnix = mailbox.ObservedAt
			progress, err = store.syncProgress(ctx, mailbox)
			if err != nil {
				return err
			}
			if progress.coveredUIDNext == 0 {
				progress.coveredUIDNext = selection.UIDNext
				progress.verifyTarget, progress.verifyModSeq = selection.UIDNext, selection.HighestModSeq
			} else if !progress.historyDone && progress.verifyTarget == 0 {
				progress.verifyTarget = progress.coveredUIDNext
			}
			if selection.UIDNext < progress.coveredUIDNext || selection.UIDNext < progress.prefixTarget {
				return ErrLinuxMirrorStale
			}
			if firstWindow == 0 && mode == mail.LinuxSyncRefresh && progress.historyDone && progress.verifyTarget == 0 {
				stillQualified := progress.modSequence != 0 && selection.HighestModSeq == progress.modSequence &&
					selection.UIDNext == progress.coveredUIDNext
				if !stillQualified && selection.DeltaComplete {
					pending := progress
					pending.verifyTarget, pending.verifyModSeq = progress.coveredUIDNext, selection.HighestModSeq
					deltaErr := store.applyMirrorQResync(ctx, mailbox, selection, pending)
					if deltaErr != nil && !errors.Is(deltaErr, ErrLinuxMirrorStale) {
						return deltaErr
					}
					stillQualified = deltaErr == nil
					if stillQualified {
						progress = pending
					}
				}
				if !stillQualified {
					progress.verifyBefore, progress.verifyTarget = progress.coveredUIDNext, progress.coveredUIDNext
					progress.verifyModSeq = selection.HighestModSeq
				}
			}
			for window := firstWindow; window < endWindow; window++ {
				if window > firstWindow {
					if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
						return err
					}
				}
				if progress.prefixTarget == 0 && selection.UIDNext > progress.coveredUIDNext {
					progress.prefixBefore, progress.prefixTarget = selection.UIDNext, selection.UIDNext
				}
				preferHistory := mode == mail.LinuxSyncPreview || window == 1
				if err := store.fetchMirrorInventoryWindow(ctx, remote, &mailbox, &progress, mode, preferHistory); err != nil {
					return err
				}
				if progress.historyDone && progress.prefixTarget == 0 && progress.verifyBefore == 0 && progress.coveredUIDNext == selection.UIDNext {
					if err := remote.VerifyInventory(ctx); err != nil {
						return err
					}
					mailbox.Inventory.Complete, err = store.finishSyncInventory(ctx, mailbox, selection, progress)
					finished = true
					return err
				}
			}
			return nil
		})
	return mailbox, progress, finished, err
}

func (store *LinuxMirror) fetchMirrorInventoryWindow(ctx context.Context, remote *imapclient.MirrorMailbox,
	mailbox *LinuxMirrorMailbox, progress *mirrorSyncProgress, mode mail.LinuxSyncMode, preferHistory bool) error {
	prefix := progress.prefixTarget != 0 && (!preferHistory || (progress.historyDone && progress.verifyBefore == 0))
	verification := progress.historyDone && !prefix && progress.verifyBefore != 0
	if !prefix && progress.historyDone && !verification {
		return nil
	}
	before, after := progress.historyBefore, uint32(0)
	if before == 0 {
		before = progress.coveredUIDNext
	}
	if prefix {
		before, after = progress.prefixBefore, progress.coveredUIDNext-1
	}
	inventoryMode := imapclient.MirrorHeaders
	if verification {
		before, inventoryMode = progress.verifyBefore, imapclient.MirrorFlags
	}
	bound := LinuxMirrorInventoryBatch
	if mode == mail.LinuxSyncPreview {
		bound = linuxSyncPreviewLimit
	}
	batch, err := remote.Inventory(ctx, before, after, bound, inventoryMode)
	if err != nil {
		return err
	}
	first := after + 1
	cursor := uint32(0)
	if !batch.ReachedBase {
		if len(batch.Entries) == 0 {
			return errors.New("IMAP synchronization returned an unbounded empty interval")
		}
		cursor = batch.Entries[0].UID
		first = cursor
	}
	if prefix {
		progress.prefixBefore = cursor
		if batch.ReachedBase {
			progress.coveredUIDNext, progress.prefixTarget = progress.prefixTarget, 0
		}
	} else if verification {
		progress.verifyBefore = cursor
		err := store.commitVerificationWindow(ctx, *mailbox, batch.Entries, first, before, *progress)
		if !errors.Is(err, errMissingMirrorVerificationHeader) {
			if err == nil {
				mailbox.Inventory.Complete = false
			}
			return err
		}
		headers, err := remote.Inventory(ctx, before, after, bound, imapclient.MirrorHeaders)
		if err != nil {
			return err
		}
		if headers.ReachedBase != batch.ReachedBase || !slices.EqualFunc(headers.Entries, batch.Entries,
			func(left, right imapclient.MirrorInventoryEntry) bool { return left.UID == right.UID }) {
			return ErrLinuxMirrorStale
		}
		batch = headers
	} else {
		progress.historyBefore, progress.historyDone = cursor, batch.ReachedBase
	}
	headers := make([]LinuxMirrorHeader, 0, len(batch.Entries))
	for _, entry := range batch.Entries {
		headers = append(headers, mirrorInventoryHeader(entry))
	}
	if err := store.commitSyncWindow(ctx, *mailbox, headers, first, before, *progress); err != nil {
		return err
	}
	mailbox.Inventory.Complete = false
	return nil
}

func mirrorInventoryHeader(entry imapclient.MirrorInventoryEntry) LinuxMirrorHeader {
	var messageID string
	if parsed, err := stdmail.ReadMessage(bytes.NewReader(entry.Header)); err == nil {
		messageID = strings.TrimSpace(parsed.Header.Get("Message-ID"))
	}
	return LinuxMirrorHeader{
		UID: entry.UID, Flags: entry.Flags, InternalDate: &entry.InternalDate, DeclaredOctets: &entry.Size,
		Headers: entry.Header, HeaderPartial: entry.HeaderPartial, MessageID: messageID, ProviderObjectID: entry.ObjectID,
	}
}

func (store *LinuxMirror) materializeMirrorSources(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	profile accounts.Account, config transport.ImapConfig, mailbox LinuxMirrorMailbox) error {
	processed, retryGap, err := store.materializeMirrorQueue(ctx, paths, client, profile, config, mailbox, linuxSyncDeferredLimit, true)
	if err != nil {
		return err
	}
	_, freshGap, err := store.materializeMirrorQueue(ctx, paths, client, profile, config, mailbox, linuxSyncRawLimit-processed, false)
	if err != nil {
		return err
	}
	return errors.Join(retryGap, freshGap)
}

func (store *LinuxMirror) materializeMirrorQueue(ctx context.Context, paths statepaths.Paths, client *imapclient.Client,
	profile accounts.Account, config transport.ImapConfig, mailbox LinuxMirrorMailbox, limit int, deferred bool) (attempted int, deferredGap error, resultErr error) {
	var gap error
	processed, err := store.walkMirrorQueue(ctx, mailbox, limit, deferred, func(jobs []mirrorSourceJob) (int, bool, error) {
		tried, stopForDisk := 0, false
		err := client.WithMirrorMailbox(ctx, config, mailbox.ServerName, imapclient.MirrorObserveForPublication,
			imapclient.MirrorCheckpoint{}, func(remote *imapclient.MirrorMailbox) error {
				if remote.Selection().UIDValidity != mailbox.UIDValidity {
					return ErrLinuxMirrorStale
				}
				if err := verifyMirrorProfile(ctx, paths, &store.catalog, profile); err != nil {
					return err
				}
				var err error
				tried, stopForDisk, err = attemptMirrorJobs(jobs, deferred, &gap, func(jobs []mirrorSourceJob) (int, []error, error) {
					return store.materializeMirrorJobs(ctx, profile, remote, mailbox, jobs)
				})
				return err
			})
		return tried, stopForDisk, err
	})
	return processed, gap, err
}

// attemptMirrorJobs materializes jobs in order; materialize handles a leading
// group of the remaining jobs and reports how many it finished or deferred.
// A job counts as tried only then, so the deferred rotation cursor never
// passes a job that failed with another error: that job is retried first.
func attemptMirrorJobs(jobs []mirrorSourceJob, deferred bool, gap *error,
	materialize func([]mirrorSourceJob) (int, []error, error)) (tried int, stopForDisk bool, resultErr error) {
	for tried < len(jobs) {
		handled, deferrals, err := materialize(jobs[tried:])
		if err == nil && handled < 1 {
			return tried, false, errors.New("the Linux mail source materialization made no progress")
		}
		tried += handled
		for _, deferral := range deferrals {
			if *gap == nil {
				*gap = deferral
			}
			// A larger source cannot satisfy the same disk reserve, but it may
			// reuse an object at the account quota.
			if deferred && errors.Is(deferral, ErrLinuxMirrorSpace) && err == nil {
				return tried, true, nil
			}
		}
		if err != nil {
			return tried, false, err
		}
	}
	return tried, false, nil
}

// materializeMirrorJobs handles the leading jobs that fit one source batch,
// or else the first job alone.
func (store *LinuxMirror) materializeMirrorJobs(ctx context.Context, profile accounts.Account, remote *imapclient.MirrorMailbox,
	mailbox LinuxMirrorMailbox, jobs []mirrorSourceJob) (int, []error, error) {
	batch, err := store.mirrorSourceBatch(ctx, profile, jobs)
	if err != nil {
		return 0, nil, err
	}
	if len(batch) > 0 {
		return store.materializeMirrorBatch(ctx, profile, remote, mailbox, batch)
	}
	err = store.materializeMirrorSource(ctx, profile, remote, mailbox, jobs[0])
	if deferral, ok := errors.AsType[*mirrorRawDeferral](err); ok {
		return 1, []error{deferral}, nil
	}
	if err != nil {
		return 0, nil, err
	}
	return 1, nil, nil
}

// mirrorSourceBatch returns the leading jobs that one source batch can fetch
// and that the disk reserve and the account's source budget can hold
// together. An empty batch leaves the first job to the single-source path,
// which streams large sources and defers sources without disk space, and
// without reading them those over the budget that no stored object can match.
func (store *LinuxMirror) mirrorSourceBatch(ctx context.Context, profile accounts.Account, jobs []mirrorSourceJob) ([]mirrorSourceJob, error) {
	reserve := uint64(linuxSyncFreeSpaceReserve)
	if profile.MailboxPolicy.FreeSpaceReserveBytes != nil {
		reserve = *profile.MailboxPolicy.FreeSpaceReserveBytes
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(store.root.Fd()), &fs); err != nil {
		return nil, classifyMirrorError(err)
	}
	budget := int64(-1)
	if ceiling := int64(profile.MailboxPolicy.MaximumStoredBytes); ceiling > 0 {
		var stored int64
		if err := store.database.QueryRowContext(ctx, "SELECT source_bytes FROM mirror_accounts WHERE id = ?", profile.ID).Scan(&stored); err != nil {
			return nil, classifyMirrorError(err)
		}
		budget = max(ceiling-stored, 0)
	}
	var total, largest int64
	count := 0
	for _, job := range jobs[:min(len(jobs), imapclient.MirrorSourceBatchMessages)] {
		if job.octets < 0 || job.octets > imapclient.MirrorSourceBatchBytes-total || budget >= 0 && job.octets > budget-total ||
			!mirrorSpaceAvailable(fs, reserve, uint64(total+job.octets)) ||
			int64(count+1)*(max(largest, job.octets)+1) > imapclient.MirrorSourceBatchBufferBytes {
			break
		}
		total += job.octets
		largest = max(largest, job.octets)
		count++
	}
	return jobs[:count], nil
}

// materializeMirrorBatch fetches a batch with one IMAP command and commits
// the returned sources together; a UID the server no longer returns becomes
// an unavailable gap. It returns how many jobs it handled in order and the
// deferrals among them.
func (store *LinuxMirror) materializeMirrorBatch(ctx context.Context, profile accounts.Account, remote *imapclient.MirrorMailbox,
	mailbox LinuxMirrorMailbox, batch []mirrorSourceJob) (int, []error, error) {
	lengths := make(map[uint32]int64, len(batch))
	for _, job := range batch {
		lengths[job.uid] = job.octets
	}
	// A failed read returns the complete bodies before it, which are stored.
	fetched, fetchErr := remote.SourceBatch(ctx, lengths)
	if fetchErr != nil && len(fetched.Sources) == 0 {
		return 0, nil, fetchErr
	}
	sources := make([]mirrorBatchSource, 0, len(batch))
	positions := make([]int, 0, len(batch))
	for index, job := range batch {
		if data, ok := fetched.Sources[job.uid]; ok {
			key := LinuxMirrorMessageKey{AccountID: mailbox.AccountID, MailboxID: mailbox.ID, UIDValidity: mailbox.UIDValidity, UID: job.uid}
			sources = append(sources, mirrorBatchSource{key: key, data: data})
			positions = append(positions, index)
		}
	}
	var result mirrorBatchResult
	if len(sources) > 0 {
		// Admission planned the free-space reserve with the advertised sizes;
		// the commit checks it again on the delivered bytes.
		space, err := store.mirrorFreeSpace(profile)
		if err != nil {
			return 0, nil, err
		}
		result = store.commitSourceBatch(ctx, mailbox.Revision, sources, int64(profile.MailboxPolicy.MaximumStoredBytes), space)
	}
	end := len(batch)
	if result.handled < len(sources) {
		end = positions[result.handled]
	}
	if fetchErr != nil {
		// Only the stored prefix counts as tried, so the job without a body
		// is retried first and is never recorded as unavailable.
		if missing := slices.IndexFunc(batch, func(job mirrorSourceJob) bool {
			_, ok := fetched.Sources[job.uid]
			return !ok
		}); missing >= 0 {
			end = min(end, missing)
		}
	}
	deferrals := make([]error, 0, len(result.deferred))
	for _, deferral := range result.deferred {
		if err := store.CommitRawGap(ctx, deferral.key, mailbox.Revision, LinuxMirrorRawDeferred); err != nil {
			return 0, nil, err
		}
		deferrals = append(deferrals, &mirrorRawDeferral{cause: deferral.cause})
	}
	for index, job := range batch[:end] {
		if _, ok := fetched.Sources[job.uid]; ok {
			continue
		}
		if slices.Contains(fetched.Cut, job.uid) {
			// A body at the cut may continue: it is streamed in the same
			// observation, so every run stores it or records its gap.
			err := store.materializeMirrorSource(ctx, profile, remote, mailbox, job)
			if deferral, ok := errors.AsType[*mirrorRawDeferral](err); ok {
				deferrals = append(deferrals, deferral)
				continue
			}
			if err != nil {
				return index, deferrals, errors.Join(err, result.err)
			}
			continue
		}
		key := LinuxMirrorMessageKey{AccountID: mailbox.AccountID, MailboxID: mailbox.ID, UIDValidity: mailbox.UIDValidity, UID: job.uid}
		if err := store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawUnavailable); err != nil {
			return 0, nil, err
		}
	}
	if result.err == nil {
		return end, deferrals, fetchErr
	}
	return end, deferrals, errors.Join(result.err, fetchErr)
}

// mirrorSpace is a free-space snapshot of the store's filesystem with the
// reserve that must stay free.
type mirrorSpace struct {
	fs      unix.Statfs_t
	reserve uint64
}

func (space mirrorSpace) fits(amount uint64) bool {
	return mirrorSpaceAvailable(space.fs, space.reserve, amount)
}

func (store *LinuxMirror) mirrorFreeSpace(profile accounts.Account) (mirrorSpace, error) {
	space := mirrorSpace{reserve: uint64(linuxSyncFreeSpaceReserve)}
	if profile.MailboxPolicy.FreeSpaceReserveBytes != nil {
		space.reserve = *profile.MailboxPolicy.FreeSpaceReserveBytes
	}
	if err := unix.Fstatfs(int(store.root.Fd()), &space.fs); err != nil {
		return mirrorSpace{}, classifyMirrorError(err)
	}
	return space, nil
}

// walkMirrorQueue hands queued sources to attempt in batches until limit
// attempts. attempt reports how many jobs of the batch it tried, in order,
// and whether to stop. The deferred pass rotates: it resumes after the
// persisted position, wraps to the start once and ends at that position, so a
// candidate whose (declared_octets, uid) key stays unchanged is retried within
// ceil((ahead + inserted + 1) / limit) passes.
func (store *LinuxMirror) walkMirrorQueue(ctx context.Context, mailbox LinuxMirrorMailbox, limit int, deferred bool,
	attempt func([]mirrorSourceJob) (int, bool, error)) (processed int, resultErr error) {
	var start, cursor, through, last mirrorSourceJob
	if deferred {
		var err error
		if start, err = store.deferredMirrorCursor(ctx, mailbox); err != nil {
			return 0, err
		}
		cursor = start
		defer func() {
			if last.uid != 0 {
				// The reached position survives a caller timeout or cancellation.
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
				defer cancel()
				resultErr = errors.Join(resultErr, store.saveDeferredMirrorCursor(saveCtx, mailbox, last))
			}
		}()
	}
	wrapped := start.uid == 0
	for processed < limit {
		jobs, err := store.pendingMirrorSources(ctx, mailbox, cursor, through, min(linuxSyncRawBatch, limit-processed), deferred)
		if err != nil {
			return processed, err
		}
		if len(jobs) == 0 {
			if wrapped {
				return processed, nil
			}
			wrapped, cursor, through = true, mirrorSourceJob{}, start
			continue
		}
		tried, stop, err := attempt(jobs)
		processed += tried
		if deferred && tried > 0 {
			last = jobs[tried-1]
		}
		if err != nil || stop {
			return processed, err
		}
		cursor = jobs[len(jobs)-1]
	}
	return processed, nil
}

// Compare in whole blocks without multiplying the filesystem counters.
func mirrorSpaceAvailable(fs unix.Statfs_t, reserve, amount uint64) bool {
	if fs.Bsize <= 0 || amount > ^uint64(0)-reserve {
		return false
	}
	needed := reserve + amount
	block := uint64(fs.Bsize)
	return fs.Bavail > needed/block || (fs.Bavail == needed/block && needed%block == 0)
}

// mirrorSpaceReader fails with ErrLinuxMirrorSpace before the bytes it has
// passed on would cross the free-space reserve of its snapshot.
type mirrorSpaceReader struct {
	source    io.Reader
	space     mirrorSpace
	delivered uint64
}

func (reader *mirrorSpaceReader) Read(buffer []byte) (int, error) {
	read, err := reader.source.Read(buffer)
	if !reader.space.fits(reader.delivered + uint64(read)) {
		return 0, ErrLinuxMirrorSpace
	}
	reader.delivered += uint64(read)
	return read, err
}

func (store *LinuxMirror) materializeMirrorSource(ctx context.Context, profile accounts.Account, remote *imapclient.MirrorMailbox,
	mailbox LinuxMirrorMailbox, job mirrorSourceJob) error {
	key := LinuxMirrorMessageKey{AccountID: mailbox.AccountID, MailboxID: mailbox.ID, UIDValidity: mailbox.UIDValidity, UID: job.uid}
	if job.octets > LinuxMirrorMaximumSource {
		return store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawOversize)
	}
	reserve := uint64(linuxSyncFreeSpaceReserve)
	if profile.MailboxPolicy.FreeSpaceReserveBytes != nil {
		reserve = *profile.MailboxPolicy.FreeSpaceReserveBytes
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(store.root.Fd()), &fs); err != nil {
		return classifyMirrorError(err)
	}
	if fs.Bsize <= 0 {
		return ErrLinuxMirrorFilesystem
	}
	if !mirrorSpaceAvailable(fs, reserve, uint64(job.octets)) {
		if err := store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawDeferred); err != nil {
			return err
		}
		return &mirrorRawDeferral{cause: ErrLinuxMirrorSpace}
	}
	source, err := remote.SourceReader(ctx, job.uid, job.octets)
	if err == nil {
		// The advertised size planned the checks above; the delivered bytes
		// must also stay inside the free-space reserve.
		bounded := &mirrorSpaceReader{source: source, space: mirrorSpace{fs: fs, reserve: reserve}}
		_, err = store.CommitSource(ctx, key, mailbox.Revision, bounded, job.octets, int64(profile.MailboxPolicy.MaximumStoredBytes))
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrLinuxMirrorSourceLimit):
		return store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawOversize)
	case errors.Is(err, ErrLinuxMirrorSpace), errors.Is(err, ErrLinuxMirrorSourceQuota):
		if gapErr := store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawDeferred); gapErr != nil {
			return gapErr
		}
		return &mirrorRawDeferral{cause: err}
	case transport.ErrorCode(err) == transport.CodeIMAPMessageNotFound:
		return store.CommitRawGap(ctx, key, mailbox.Revision, LinuxMirrorRawUnavailable)
	default:
		return err
	}
}

func mirrorSyncGap(err error, report mail.LinuxSyncMailboxReport) string {
	switch {
	case errors.Is(err, ErrLinuxMirrorSourceQuota):
		return "account_source_budget"
	case errors.Is(err, ErrLinuxMirrorSpace):
		return "disk_space"
	case errors.Is(err, ErrLinuxMirrorStale):
		return "mailbox_observation_changed"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "interrupted"
	case err != nil:
		if code := transport.ErrorCode(err); code != "" {
			return code
		}
		return "observation_failed"
	case report.ServerMessages == nil:
		return "unknown_server_count"
	case !report.InventoryComplete:
		return "inventory_pending"
	case report.RawUnavailable != 0:
		return "source_unavailable"
	case report.RawCorrupt != 0:
		return "source_corrupt"
	case report.RawInaccessible != 0:
		return "source_inaccessible"
	case report.RawMissing != 0:
		return "source_missing"
	case report.RawOversize != 0:
		return "source_oversize"
	case report.RawDeferred != 0 || report.RawPending != 0:
		return "source_pending"
	default:
		return ""
	}
}
