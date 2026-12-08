//go:build cgo

package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
)

const LinuxMirrorMaximumSource = int64(1 << 30)

var (
	ErrLinuxMirrorSourceLimit    = errors.New("the Linux mail source exceeds the size limit")
	ErrLinuxMirrorSourceQuota    = errors.New("the Linux mail account has reached its raw source budget")
	ErrLinuxMirrorSourceMissing  = errors.New("the Linux mail source is unavailable")
	ErrLinuxMirrorSourceCorrupt  = errors.New("the Linux mail source failed verification")
	ErrLinuxMirrorSourceConflict = errors.New("different source bytes are already committed for this Linux mail membership")
)

type mirrorSourceSnapshot struct {
	revision     int64
	accountBytes int64
	hash         string
}

func sourceSnapshot(ctx context.Context, database mirrorQueryer, key LinuxMirrorMessageKey, revision int64) (mirrorSourceSnapshot, error) {
	var current mirrorSourceSnapshot
	err := database.QueryRowContext(ctx, `SELECT b.revision, a.source_bytes, COALESCE(m.source_hash, '')
FROM mirror_memberships m JOIN mirror_mailboxes b ON b.account_id = m.account_id AND b.id = m.mailbox_id
AND b.uid_validity = m.uid_validity AND b.selectable = 1 AND b.catalog_state = 'listed'
JOIN mirror_accounts a ON a.id = m.account_id
WHERE m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ? AND m.uid = ? AND m.present = 1`,
		key.AccountID, key.MailboxID, key.UIDValidity, key.UID).Scan(&current.revision, &current.accountBytes, &current.hash)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && current.revision != revision) {
		return mirrorSourceSnapshot{}, ErrLinuxMirrorStale
	}
	return current, classifyMirrorError(err)
}

// CommitSource checks the current observation twice, then attaches only durable
// source bytes. It stores the bytes source delivers until EOF, whatever their
// count: more than LinuxMirrorMaximumSource fail with
// ErrLinuxMirrorSourceLimit. advertised, the server's size claim, only plans:
// above LinuxMirrorMaximumSource the source stays unread, and when it exceeds
// the account's room, the source is read only if a stored original of that
// size may match. Bytes that cross the room while they are
// written are hashed to the end instead, and only a stored identical original
// is attached. Zero byteCeiling leaves account usage unrestricted.
func (store *LinuxMirror) CommitSource(ctx context.Context, key LinuxMirrorMessageKey, revision int64, source io.Reader, advertised, byteCeiling int64) (string, error) {
	if store.readOnly {
		return "", ErrLinuxMirrorReadOnly
	}
	if !key.valid() || revision < 1 || source == nil || advertised < 0 || byteCeiling < 0 {
		return "", errors.New("invalid Linux mail source publication")
	}
	if advertised > LinuxMirrorMaximumSource {
		return "", ErrLinuxMirrorSourceLimit
	}
	if err := store.verifyFiles(ctx); err != nil {
		return "", classifyMirrorError(err)
	}
	before, err := sourceSnapshot(ctx, store.database, key, revision)
	if err != nil {
		return "", err
	}
	room := int64(-1)
	if before.hash == "" && byteCeiling > 0 {
		room = max(byteCeiling-before.accountBytes, 0)
	}
	reuseOnly := room >= 0 && advertised > room
	var published privatefile.BlobPublication
	if reuseOnly {
		published, err = store.reusableMirrorSource(ctx, key.AccountID, source, advertised)
	} else {
		counted := &mirrorSourceCounter{ctx: ctx, source: source, room: room}
		if room >= 0 {
			counted.hash = sha256.New()
		}
		published, err = privatefile.PublishBlob(ctx, store.root, key.AccountID, counted, LinuxMirrorMaximumSource)
		if errors.Is(err, privatefile.ErrBlobLength) {
			err = ErrLinuxMirrorSourceLimit
		}
		if errors.Is(err, errMirrorSourceRoom) {
			// The source crossed the room while it was written: only a
			// stored identical original can still be attached.
			reuseOnly = true
			published, err = store.reusableMirrorDigest(ctx, key.AccountID, counted.hash, counted.count)
		}
	}
	if err != nil {
		return "", classifyMirrorError(err)
	}
	if err := store.attachPublishedMirrorSource(ctx, key, revision, published, published.Length, byteCeiling, reuseOnly); err != nil {
		return "", err
	}
	return published.Digest, nil
}

// errMirrorSourceRoom reports that a source crossed the account's room while
// it was written; mirrorSourceCounter then holds its full hash and length.
var errMirrorSourceRoom = errors.New("the Linux mail source crossed the account's room")

// mirrorSourceCounter counts and optionally hashes the bytes it passes on.
// With a room of zero or more, crossing it drains the rest of the source, up
// to LinuxMirrorMaximumSource, into the hash without passing it on.
type mirrorSourceCounter struct {
	ctx    context.Context
	source io.Reader
	hash   hash.Hash
	room   int64
	count  int64
}

func (counter *mirrorSourceCounter) Read(buffer []byte) (int, error) {
	if err := counter.ctx.Err(); err != nil {
		return 0, err
	}
	read, err := counter.source.Read(buffer)
	if counter.room >= 0 && counter.count+int64(read) > counter.room {
		return 0, counter.drain(buffer[:read])
	}
	counter.count += int64(read)
	if counter.hash != nil {
		counter.hash.Write(buffer[:read])
	}
	return read, err
}

func (counter *mirrorSourceCounter) drain(pending []byte) error {
	counter.hash.Write(pending)
	counter.count += int64(len(pending))
	rest, err := io.Copy(counter.hash, io.LimitReader(mimeContextReader{ctx: counter.ctx, reader: counter.source},
		LinuxMirrorMaximumSource-counter.count+1))
	counter.count += rest
	switch {
	case err != nil:
		return err
	case counter.count > LinuxMirrorMaximumSource:
		return ErrLinuxMirrorSourceLimit
	}
	return errMirrorSourceRoom
}

// reusableMirrorSource proves an already accounted content address without
// staging bytes. advertised plans only: when no verified original has that
// size, even a lazy remote source stays unread. The match uses the delivered
// bytes, up to LinuxMirrorMaximumSource.
func (store *LinuxMirror) reusableMirrorSource(ctx context.Context, account string, source io.Reader, advertised int64) (privatefile.BlobPublication, error) {
	var possible bool
	if err := store.database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mirror_sources
WHERE account_id = ? AND octet_length = ? AND health = 'verified')`, account, advertised).Scan(&possible); err != nil {
		return privatefile.BlobPublication{}, err
	}
	if !possible {
		return privatefile.BlobPublication{}, ErrLinuxMirrorSourceQuota
	}
	digest := sha256.New()
	count, err := io.Copy(digest, io.LimitReader(mimeContextReader{ctx: ctx, reader: source}, LinuxMirrorMaximumSource+1))
	if err != nil {
		return privatefile.BlobPublication{}, err
	}
	if count > LinuxMirrorMaximumSource {
		return privatefile.BlobPublication{}, ErrLinuxMirrorSourceLimit
	}
	return store.reusableMirrorDigest(ctx, account, digest, count)
}

// reusableMirrorDigest proves a verified stored original with the hashed
// bytes; without one the source stays over the account's budget.
func (store *LinuxMirror) reusableMirrorDigest(ctx context.Context, account string, sum hash.Hash, length int64) (privatefile.BlobPublication, error) {
	digest := hex.EncodeToString(sum.Sum(nil))
	var verifiedStamp string
	err := store.database.QueryRowContext(ctx, `SELECT file_stamp FROM mirror_sources
WHERE account_id = ? AND sha256 = ? AND octet_length = ? AND health = 'verified'`, account, digest, length).Scan(&verifiedStamp)
	if errors.Is(err, sql.ErrNoRows) {
		return privatefile.BlobPublication{}, ErrLinuxMirrorSourceQuota
	}
	if err != nil {
		return privatefile.BlobPublication{}, err
	}
	stamp, err := privatefile.VerifyBlob(ctx, store.root, account, digest, length, verifiedStamp)
	if err != nil {
		return privatefile.BlobPublication{}, err
	}
	return privatefile.BlobPublication{Digest: digest, Stamp: stamp, Length: length}, nil
}

func (store *LinuxMirror) attachPublishedMirrorSource(ctx context.Context, key LinuxMirrorMessageKey, revision int64,
	published privatefile.BlobPublication, length, byteCeiling int64, reuseOnly bool) error {
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		return store.attachMirrorSource(ctx, transaction, key, revision, published, length, byteCeiling, reuseOnly)
	})
}

// mirrorBatchSource is one fetched source of a batch with its exact bytes.
type mirrorBatchSource struct {
	key  LinuxMirrorMessageKey
	data []byte
}

// mirrorBatchResult reports a batch in source order: handled sources were
// attached or deferred, and err stopped the batch at source handled.
type mirrorBatchResult struct {
	handled  int
	deferred []mirrorBatchDeferral
	err      error
}

type mirrorBatchDeferral struct {
	key   LinuxMirrorMessageKey
	cause error
}

type plannedMirrorSource struct {
	source    mirrorBatchSource
	published privatefile.BlobPublication
	reuseOnly bool
	// quota marks a source over the account budget that reuses no object.
	quota bool
}

// commitSourceBatch attaches sources of one mailbox revision with one blob
// directory sync and one transaction. Sources run in order: one over the
// account quota is deferred and the batch goes on; one that meets a full disk,
// or whose delivered bytes cross the free-space reserve of space, is deferred
// and ends the batch; any other failure ends the batch before that source.
// Sources before the end stay committed.
func (store *LinuxMirror) commitSourceBatch(ctx context.Context, revision int64, sources []mirrorBatchSource, byteCeiling int64, space mirrorSpace) mirrorBatchResult {
	if store.readOnly {
		return mirrorBatchResult{err: ErrLinuxMirrorReadOnly}
	}
	if len(sources) == 0 || revision < 1 || byteCeiling < 0 {
		return mirrorBatchResult{err: errors.New("invalid Linux mail source batch")}
	}
	account := sources[0].key.AccountID
	for _, source := range sources {
		if !source.key.valid() || source.key.AccountID != account || int64(len(source.data)) > LinuxMirrorMaximumSource {
			return mirrorBatchResult{err: errors.New("invalid Linux mail source batch")}
		}
	}
	blobs, err := privatefile.OpenBlobBatch(store.root, account)
	if err != nil {
		return mirrorBatchResult{err: classifyMirrorError(err)}
	}
	// A source whose delivered bytes cross the free-space reserve of space
	// meets a full disk before it is written.
	fit, total := 0, uint64(0)
	for fit < len(sources) && space.fits(total+uint64(len(sources[fit].data))) {
		total += uint64(len(sources[fit].data))
		fit++
	}
	planned, stop, stopErr := store.publishMirrorBatch(ctx, blobs, revision, sources[:fit], byteCeiling)
	if stopErr == nil && fit < len(sources) {
		stop, stopErr = fit, ErrLinuxMirrorSpace
	}
	// Nothing is attached unless every directory entry of the batch is durable.
	if err := errors.Join(blobs.Sync(), blobs.Close()); err != nil {
		return mirrorBatchResult{err: classifyMirrorError(errors.Join(stopErr, err))}
	}
	result := mirrorBatchResult{handled: stop, err: stopErr}
	if len(planned) > 0 {
		attached, err := store.attachMirrorBatch(ctx, revision, planned, byteCeiling)
		if err != nil || attached < len(planned) {
			result = mirrorBatchResult{handled: attached, err: err}
		}
	}
	for _, plan := range planned[:min(result.handled, len(planned))] {
		if plan.quota {
			result.deferred = append(result.deferred, mirrorBatchDeferral{key: plan.source.key, cause: ErrLinuxMirrorSourceQuota})
		}
	}
	if result.handled == len(planned) && errors.Is(stopErr, ErrLinuxMirrorSpace) {
		result.deferred = append(result.deferred, mirrorBatchDeferral{key: sources[stop].key, cause: stopErr})
		result.handled, result.err = stop+1, nil
	}
	return result
}

// publishMirrorBatch stages the sources' blobs in order until one fails; it
// returns the sources to attach and that failure with its position.
func (store *LinuxMirror) publishMirrorBatch(ctx context.Context, blobs *privatefile.BlobBatch, revision int64,
	sources []mirrorBatchSource, byteCeiling int64) ([]plannedMirrorSource, int, error) {
	planned := make([]plannedMirrorSource, 0, len(sources))
	var addedBytes int64
	for index, source := range sources {
		before, err := sourceSnapshot(ctx, store.database, source.key, revision)
		if err != nil {
			return planned, index, err
		}
		length := int64(len(source.data))
		plan := plannedMirrorSource{source: source,
			reuseOnly: before.hash == "" && byteCeiling > 0 && length > byteCeiling-before.accountBytes-addedBytes}
		if plan.reuseOnly {
			plan.published, err = store.reusableMirrorSource(ctx, source.key.AccountID, bytes.NewReader(source.data), length)
			plan.quota = errors.Is(err, ErrLinuxMirrorSourceQuota)
		} else {
			plan.published, err = blobs.Publish(ctx, bytes.NewReader(source.data), length)
			addedBytes += length
		}
		if err != nil && !plan.quota {
			return planned, index, classifyMirrorError(err)
		}
		planned = append(planned, plan)
	}
	return planned, len(sources), nil
}

// attachMirrorBatch attaches planned sources in one transaction, each inside
// its own savepoint, and returns how many it handled before a source failed.
// A source the transaction finds over the quota is marked and skipped.
func (store *LinuxMirror) attachMirrorBatch(ctx context.Context, revision int64, planned []plannedMirrorSource, byteCeiling int64) (int, error) {
	var handled int
	var stopErr error
	quota := make([]bool, len(planned))
	err := store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		handled, stopErr = 0, nil
		for index := range planned {
			quota[index] = planned[index].quota
		}
		for index := range planned {
			plan := &planned[index]
			if quota[index] {
				handled++
				continue
			}
			if _, err := transaction.ExecContext(ctx, "SAVEPOINT mirror_source"); err != nil {
				return err
			}
			err := store.attachMirrorSource(ctx, transaction, plan.source.key, revision, plan.published,
				int64(len(plan.source.data)), byteCeiling, plan.reuseOnly)
			if err != nil {
				if _, rollbackErr := transaction.ExecContext(ctx, "ROLLBACK TO mirror_source"); rollbackErr != nil {
					return errors.Join(err, rollbackErr)
				}
			}
			if _, releaseErr := transaction.ExecContext(ctx, "RELEASE mirror_source"); releaseErr != nil {
				return errors.Join(err, releaseErr)
			}
			switch {
			case errors.Is(err, ErrLinuxMirrorSourceQuota):
				quota[index] = true
			case errors.Is(classifyMirrorError(err), ErrLinuxMirrorBusy):
				// Contention retries the whole transaction.
				return err
			case err != nil:
				stopErr = err
				return nil
			}
			handled++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for index := range planned {
		planned[index].quota = quota[index]
	}
	return handled, stopErr
}

func (store *LinuxMirror) attachMirrorSource(ctx context.Context, transaction *sql.Tx, key LinuxMirrorMessageKey, revision int64,
	published privatefile.BlobPublication, length, byteCeiling int64, reuseOnly bool) error {
	current, err := sourceSnapshot(ctx, transaction, key, revision)
	if err != nil {
		return err
	}
	if err := privatefile.CheckBlobStamp(ctx, store.root, key.AccountID, published.Digest, published.Stamp); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, privatefile.ErrChanged) {
			return errors.Join(ErrLinuxMirrorStale, err)
		}
		return err
	}
	if current.hash != "" {
		if current.hash != published.Digest {
			return ErrLinuxMirrorSourceConflict
		}
		_, err := transaction.ExecContext(ctx, `UPDATE mirror_sources SET file_stamp = ?, health = 'verified'
WHERE account_id = ? AND sha256 = ?`, published.Stamp, key.AccountID, published.Digest)
		return err
	}
	var sourceLength int64
	err = transaction.QueryRowContext(ctx, `SELECT octet_length FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
		key.AccountID, published.Digest).Scan(&sourceLength)
	if errors.Is(err, sql.ErrNoRows) {
		if reuseOnly || byteCeiling > 0 && length > byteCeiling-current.accountBytes {
			return ErrLinuxMirrorSourceQuota
		}
		if _, err := transaction.ExecContext(ctx, `INSERT INTO mirror_sources (account_id, sha256, octet_length, file_stamp)
VALUES (?, ?, ?, ?)`, key.AccountID, published.Digest, length, published.Stamp); err != nil {
			return err
		}
		if _, err := transaction.ExecContext(ctx, `UPDATE mirror_accounts SET source_bytes = source_bytes + ? WHERE id = ?`,
			length, key.AccountID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	} else if sourceLength != length {
		return ErrLinuxMirrorSourceCorrupt
	} else if _, err := transaction.ExecContext(ctx, `UPDATE mirror_sources SET file_stamp = ?, health = 'verified'
WHERE account_id = ? AND sha256 = ?`, published.Stamp, key.AccountID, published.Digest); err != nil {
		return err
	}
	_, err = transaction.ExecContext(ctx, `UPDATE mirror_memberships SET source_hash = ?, raw_state = 'complete'
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?`,
		published.Digest, key.AccountID, key.MailboxID, key.UIDValidity, key.UID)
	return err
}

// CommitRawGap records independent coverage for a source that has not been
// attached. A delayed gap cannot erase a concurrently committed source.
func (store *LinuxMirror) CommitRawGap(ctx context.Context, key LinuxMirrorMessageKey, revision int64, state LinuxMirrorRawState) error {
	switch state {
	case LinuxMirrorRawMissing, LinuxMirrorRawOversize, LinuxMirrorRawDeferred, LinuxMirrorRawUnavailable:
	default:
		return errors.New("invalid Linux mail raw coverage state")
	}
	if !key.valid() || revision < 1 {
		return errors.New("invalid Linux mail raw coverage update")
	}
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		current, err := sourceSnapshot(ctx, transaction, key, revision)
		if err != nil || current.hash != "" {
			return err
		}
		_, err = transaction.ExecContext(ctx, `UPDATE mirror_memberships SET raw_state = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ?`,
			state, key.AccountID, key.MailboxID, key.UIDValidity, key.UID)
		return err
	})
}

func (store *LinuxMirror) openRawSource(ctx context.Context, key LinuxMirrorMessageKey) (io.ReadSeekCloser, int64, error) {
	membership, err := store.Membership(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if membership.RawState != LinuxMirrorRawComplete {
		return nil, 0, ErrLinuxMirrorSourceMissing
	}
	if membership.SourceLength > mail.MaximumRawSourceBytes {
		return nil, 0, ErrLinuxMirrorSourceLimit
	}
	var stamp string
	if err := store.database.QueryRowContext(ctx, `SELECT file_stamp FROM mirror_sources WHERE account_id = ? AND sha256 = ?`,
		key.AccountID, membership.SourceHash).Scan(&stamp); err != nil {
		return nil, 0, classifyMirrorError(err)
	}
	source, err := privatefile.OpenVerifiedBlob(ctx, store.root, key.AccountID, membership.SourceHash, membership.SourceLength, stamp)
	if errors.Is(err, privatefile.ErrBlobHash) || errors.Is(err, privatefile.ErrBlobLength) ||
		errors.Is(err, privatefile.ErrUnsafe) || errors.Is(err, privatefile.ErrChanged) ||
		errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, 0, errors.Join(ErrLinuxMirrorSourceCorrupt, err)
	}
	if err != nil {
		return nil, 0, classifyMirrorError(err)
	}
	if err := store.verifyFiles(ctx); err != nil {
		return nil, 0, errors.Join(classifyMirrorError(err), source.Close())
	}
	return source, membership.SourceLength, nil
}

// RawSource returns verified original bytes for one active account membership.
func (store *LinuxMirror) RawSource(ctx context.Context, key LinuxMirrorMessageKey) (_ []byte, resultErr error) {
	source, size, err := store.openRawSource(ctx, key)
	if err != nil {
		return nil, err
	}
	defer joinCloseError(&resultErr, source, "Linux RFC source")
	payload := make([]byte, int(size))
	if _, err := io.ReadFull(mimeContextReader{ctx: ctx, reader: source}, payload); err != nil {
		if errors.Is(err, privatefile.ErrChanged) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errors.Join(ErrLinuxMirrorSourceCorrupt, err)
		}
		return nil, err
	}
	return payload, nil
}
