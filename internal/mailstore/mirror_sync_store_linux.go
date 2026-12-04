//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"

	"mailcli/internal/privatefile"
	"mailcli/internal/transport/imapclient"
)

type mirrorSyncProgress struct {
	coveredUIDNext uint32
	prefixTarget   uint32
	prefixBefore   uint32
	historyBefore  uint32
	historyDone    bool
	modSequence    uint64
	verifyBefore   uint32
	verifyTarget   uint32
	verifyModSeq   uint64
}

type mirrorSourceJob struct {
	uid    uint32
	octets int64
}

type mirrorMailboxCounts struct {
	headers      int
	rawComplete  int
	rawMissing   int
	deferred     int
	oversize     int
	unavailable  int
	missingBlob  int
	corrupt      int
	inaccessible int
	indexed      int
	lowestUID    uint32
	highestUID   uint32
}

func (store *LinuxMirror) syncProgress(ctx context.Context, mailbox LinuxMirrorMailbox) (mirrorSyncProgress, error) {
	var progress mirrorSyncProgress
	if mailbox.ID == 0 || mailbox.UIDValidity == 0 {
		return progress, nil
	}
	var modSequence, verifyModSeq string
	err := store.database.QueryRowContext(ctx, `SELECT covered_uid_next, prefix_target, prefix_before,
history_before, history_complete, highest_mod_sequence, verify_before, verify_target, verify_mod_sequence
FROM mirror_sync_progress WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?`,
		mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&progress.coveredUIDNext, &progress.prefixTarget,
		&progress.prefixBefore, &progress.historyBefore, &progress.historyDone, &modSequence,
		&progress.verifyBefore, &progress.verifyTarget, &verifyModSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorSyncProgress{}, nil
	}
	if err != nil {
		return mirrorSyncProgress{}, classifyMirrorError(err)
	}
	progress.modSequence, err = strconv.ParseUint(modSequence, 10, 64)
	var verifyErr error
	progress.verifyModSeq, verifyErr = strconv.ParseUint(verifyModSeq, 10, 64)
	if err != nil || verifyErr != nil || (progress.prefixTarget == 0) != (progress.prefixBefore == 0) ||
		(progress.prefixTarget != 0 && (progress.prefixBefore > progress.prefixTarget || progress.prefixBefore < progress.coveredUIDNext)) ||
		progress.verifyBefore > progress.verifyTarget || progress.verifyTarget > progress.coveredUIDNext ||
		(progress.verifyTarget == 0 && progress.verifyModSeq != 0) || (progress.verifyBefore != 0 && !progress.historyDone) {
		return mirrorSyncProgress{}, errors.Join(ErrLinuxMirrorSchema, err, verifyErr)
	}
	return progress, nil
}

func writeMirrorSyncProgress(ctx context.Context, transaction *sql.Tx, mailbox LinuxMirrorMailbox, progress mirrorSyncProgress) error {
	_, err := transaction.ExecContext(ctx, `INSERT INTO mirror_sync_progress
(account_id, mailbox_id, uid_validity, covered_uid_next, prefix_target, prefix_before, history_before, history_complete, highest_mod_sequence,
verify_before, verify_target, verify_mod_sequence)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (account_id, mailbox_id, uid_validity) DO UPDATE SET
covered_uid_next = excluded.covered_uid_next, prefix_target = excluded.prefix_target, prefix_before = excluded.prefix_before,
history_before = excluded.history_before, history_complete = excluded.history_complete, highest_mod_sequence = excluded.highest_mod_sequence,
verify_before = excluded.verify_before, verify_target = excluded.verify_target, verify_mod_sequence = excluded.verify_mod_sequence`,
		mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, progress.coveredUIDNext, progress.prefixTarget, progress.prefixBefore,
		progress.historyBefore, progress.historyDone, strconv.FormatUint(progress.modSequence, 10),
		progress.verifyBefore, progress.verifyTarget, strconv.FormatUint(progress.verifyModSeq, 10))
	return err
}

// commitSyncWindow publishes the observed UID interval, its headers and its
// durable cursor together. UIDs outside that exact interval stay untouched.
func (store *LinuxMirror) commitSyncWindow(ctx context.Context, mailbox LinuxMirrorMailbox, headers []LinuxMirrorHeader,
	lower, upper uint32, progress mirrorSyncProgress) error {
	if lower == 0 || upper == 0 || lower > upper {
		return errors.New("invalid Linux sync coverage interval")
	}
	uids := make([]uint32, len(headers))
	for i, header := range headers {
		if header.UID < lower || header.UID >= upper {
			return errors.New("the Linux sync header lies outside its verified UID interval")
		}
		uids[i] = header.UID
	}
	encoded, err := json.Marshal(uids)
	if err != nil {
		return err
	}
	checkpoint := LinuxMirrorInventory{}
	if progress.historyBefore != 0 {
		checkpoint.CheckpointUID = &progress.historyBefore
	}
	return store.commitInventory(ctx, mailbox, headers, &checkpoint, func(ctx context.Context, transaction *sql.Tx) error {
		if err := removeAbsentMirrorUIDs(ctx, transaction, mailbox, lower, upper, encoded); err != nil {
			return err
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, progress)
	})
}

var errMissingMirrorVerificationHeader = errors.New("no local header for an observed historical UID")

func (store *LinuxMirror) commitVerificationWindow(ctx context.Context, mailbox LinuxMirrorMailbox,
	entries []imapclient.MirrorInventoryEntry, lower, upper uint32, progress mirrorSyncProgress) error {
	if lower == 0 || upper == 0 || lower > upper || len(entries) > LinuxMirrorInventoryBatch {
		return ErrLinuxMirrorStale
	}
	uids := make([]uint32, len(entries))
	for index, entry := range entries {
		if entry.UID < lower || entry.UID >= upper {
			return ErrLinuxMirrorStale
		}
		uids[index] = entry.UID
	}
	encoded, err := json.Marshal(uids)
	if err != nil {
		return err
	}
	return store.commitInventory(ctx, mailbox, nil, &LinuxMirrorInventory{}, func(ctx context.Context, transaction *sql.Tx) error {
		for _, entry := range entries {
			current, err := updateMirrorMembershipFlags(ctx, transaction, mailbox, entry.UID, entry.Flags)
			if err != nil {
				return err
			}
			if !current {
				return errMissingMirrorVerificationHeader
			}
		}
		if err := removeAbsentMirrorUIDs(ctx, transaction, mailbox, lower, upper, encoded); err != nil {
			return err
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, progress)
	})
}

func removeAbsentMirrorUIDs(ctx context.Context, transaction *sql.Tx, mailbox LinuxMirrorMailbox,
	lower, upper uint32, encoded []byte) error {
	_, err := transaction.ExecContext(ctx, `UPDATE mirror_memberships SET present = 0, observed_revision = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1 AND uid >= ? AND uid < ?
AND uid NOT IN (SELECT value FROM json_each(?))`, mailbox.Revision, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity,
		lower, upper, string(encoded))
	return err
}

func updateMirrorMembershipFlags(ctx context.Context, transaction *sql.Tx, mailbox LinuxMirrorMailbox, uid uint32, flags []string) (bool, error) {
	if err := validateMirrorTokens(flags); err != nil {
		return false, err
	}
	encoded, err := json.Marshal(flags)
	if err != nil {
		return false, err
	}
	result, err := transaction.ExecContext(ctx, `UPDATE mirror_memberships SET flags = ?, observed_revision = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1 AND uid = ?`,
		string(encoded), mailbox.Revision, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, uid)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (store *LinuxMirror) applyMirrorQResync(ctx context.Context, mailbox LinuxMirrorMailbox, selection imapclient.MirrorSelection,
	progress mirrorSyncProgress) error {
	if !selection.DeltaComplete || selection.UIDValidity != mailbox.UIDValidity || selection.HighestModSeq < progress.modSequence ||
		len(selection.Vanished)+len(selection.Changed) > LinuxMirrorInventoryBatch {
		return ErrLinuxMirrorStale
	}
	return store.commitInventory(ctx, mailbox, nil, &LinuxMirrorInventory{}, func(ctx context.Context, transaction *sql.Tx) error {
		for _, vanished := range selection.Vanished {
			if vanished.Last >= selection.UIDNext {
				return ErrLinuxMirrorStale
			}
			if _, err := transaction.ExecContext(ctx, `UPDATE mirror_memberships SET present = 0, observed_revision = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1 AND uid BETWEEN ? AND ?`,
				mailbox.Revision, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, vanished.First, vanished.Last); err != nil {
				return err
			}
		}
		seen := make(map[uint32]struct{}, len(selection.Changed))
		for _, changed := range selection.Changed {
			if changed.UID == 0 || changed.UID >= selection.UIDNext || changed.ModSeq <= progress.modSequence ||
				changed.ModSeq > selection.HighestModSeq {
				return ErrLinuxMirrorStale
			}
			if _, duplicate := seen[changed.UID]; duplicate {
				return ErrLinuxMirrorStale
			}
			seen[changed.UID] = struct{}{}
			current, err := updateMirrorMembershipFlags(ctx, transaction, mailbox, changed.UID, changed.Flags)
			if err != nil {
				return err
			}
			if !current && changed.UID < progress.coveredUIDNext {
				return ErrLinuxMirrorStale
			}
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, progress)
	})
}

func (store *LinuxMirror) finishSyncInventory(ctx context.Context, mailbox LinuxMirrorMailbox, selection imapclient.MirrorSelection,
	progress mirrorSyncProgress) (bool, error) {
	var complete bool
	err := store.commitInventory(ctx, mailbox, nil, nil, func(ctx context.Context, transaction *sql.Tx) error {
		var local uint32
		if err := transaction.QueryRowContext(ctx, `SELECT count(*) FROM mirror_memberships
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1`,
			mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&local); err != nil {
			return err
		}
		complete = progress.historyDone && progress.prefixTarget == 0 && progress.verifyBefore == 0 && progress.coveredUIDNext == selection.UIDNext &&
			selection.UIDValidity == mailbox.UIDValidity && local == selection.Exists
		if complete {
			progress.modSequence = min(progress.modSequence, selection.HighestModSeq)
			if progress.verifyTarget != 0 {
				progress.modSequence = min(progress.verifyModSeq, selection.HighestModSeq)
			}
			progress.verifyTarget, progress.verifyModSeq = 0, 0
		} else if progress.historyDone && progress.prefixTarget == 0 && progress.verifyBefore == 0 {
			progress.modSequence = 0
			progress.verifyBefore, progress.verifyTarget = progress.coveredUIDNext, progress.coveredUIDNext
			progress.verifyModSeq = selection.HighestModSeq
		}
		if _, err := transaction.ExecContext(ctx, `UPDATE mirror_mailboxes SET inventory_complete = ?
WHERE account_id = ? AND id = ?`, complete, mailbox.AccountID, mailbox.ID); err != nil {
			return err
		}
		return writeMirrorSyncProgress(ctx, transaction, mailbox, progress)
	})
	return complete, err
}

func (store *LinuxMirror) mirrorCounts(ctx context.Context, mailbox LinuxMirrorMailbox) (mirrorMailboxCounts, error) {
	return readMirrorCounts(ctx, store.database, mailbox)
}

func readMirrorCounts(ctx context.Context, database mirrorQueryer, mailbox LinuxMirrorMailbox) (mirrorMailboxCounts, error) {
	var counts mirrorMailboxCounts
	if mailbox.ID == 0 || mailbox.UIDValidity == 0 {
		return counts, nil
	}
	err := database.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE raw_state = 'complete' AND s.health = 'verified'),
count(*) FILTER (WHERE raw_state = 'missing'), count(*) FILTER (WHERE raw_state = 'deferred'),
count(*) FILTER (WHERE raw_state = 'oversize'), count(*) FILTER (WHERE raw_state = 'unavailable'),
count(*) FILTER (WHERE raw_state = 'complete' AND s.health = 'missing'),
count(*) FILTER (WHERE raw_state = 'complete' AND s.health = 'corrupt'),
count(*) FILTER (WHERE raw_state = 'complete' AND s.health = 'inaccessible'),
count(*) FILTER (WHERE m.index_generation = i.index_generation), COALESCE(min(uid), 0), COALESCE(max(uid), 0)
FROM mirror_memberships m CROSS JOIN mirror_identity i
LEFT JOIN mirror_sources s ON m.account_id = s.account_id AND m.source_hash = s.sha256
WHERE m.account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1`,
		mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&counts.headers, &counts.rawComplete,
		&counts.rawMissing, &counts.deferred, &counts.oversize, &counts.unavailable,
		&counts.missingBlob, &counts.corrupt, &counts.inaccessible, &counts.indexed,
		&counts.lowestUID, &counts.highestUID)
	return counts, classifyMirrorError(err)
}

// pendingMirrorSources lists queued sources after cursor. In deferred order
// (declared_octets ascending, uid descending) a non-zero through bound stops
// the list at that position inclusive, which closes a wrapped rotation.
func (store *LinuxMirror) pendingMirrorSources(ctx context.Context, mailbox LinuxMirrorMailbox, cursor mirrorSourceJob,
	through mirrorSourceJob, limit int, deferred bool) (_ []mirrorSourceJob, resultErr error) {
	const prefix = `SELECT uid, declared_octets FROM mirror_memberships
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND present = 1 AND declared_octets IS NOT NULL
`
	query := prefix + `AND raw_state IN ('missing', 'unavailable') AND uid < COALESCE(NULLIF(?, 0), 4294967296)
ORDER BY uid DESC LIMIT ?`
	arguments := []any{mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, cursor.uid, limit}
	if deferred {
		query = prefix + `AND raw_state = 'deferred'
AND (? = 0 OR declared_octets > ? OR (declared_octets = ? AND uid < ?))
AND (? = 0 OR declared_octets < ? OR (declared_octets = ? AND uid >= ?))
ORDER BY declared_octets, uid DESC LIMIT ?`
		arguments = []any{mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, cursor.uid, cursor.octets, cursor.octets, cursor.uid,
			through.uid, through.octets, through.octets, through.uid, limit}
	}
	rows, err := store.database.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	jobs := make([]mirrorSourceJob, 0, limit)
	for rows.Next() {
		var job mirrorSourceJob
		if err := rows.Scan(&job.uid, &job.octets); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, classifyMirrorError(rows.Err())
}

// deferredMirrorCursor returns where the previous deferred retry pass of this
// mailbox generation stopped; no progress row means the start.
func (store *LinuxMirror) deferredMirrorCursor(ctx context.Context, mailbox LinuxMirrorMailbox) (mirrorSourceJob, error) {
	var cursor mirrorSourceJob
	err := store.database.QueryRowContext(ctx, `SELECT deferred_after_octets, deferred_after_uid FROM mirror_sync_progress
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?`, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&cursor.octets, &cursor.uid)
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorSourceJob{}, nil
	}
	return cursor, classifyMirrorError(err)
}

func (store *LinuxMirror) saveDeferredMirrorCursor(ctx context.Context, mailbox LinuxMirrorMailbox, cursor mirrorSourceJob) error {
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		_, err := transaction.ExecContext(ctx, `UPDATE mirror_sync_progress SET deferred_after_octets = ?, deferred_after_uid = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?`, cursor.octets, cursor.uid, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity)
		return err
	})
}

type mirrorBlobAudit struct {
	digest string
	length int64
	stamp  string
	health string
}

func (store *LinuxMirror) mirrorBlobAuditJobs(ctx context.Context, mailbox LinuxMirrorMailbox, after string) (_ []mirrorBlobAudit, resultErr error) {
	rows, err := store.database.QueryContext(ctx, `SELECT s.sha256, s.octet_length, s.file_stamp, s.health
FROM mirror_memberships m JOIN mirror_sources s ON m.account_id = s.account_id AND m.source_hash = s.sha256
WHERE m.account_id = ? AND m.mailbox_id = ? AND m.uid_validity = ? AND m.present = 1
AND s.sha256 > ?
GROUP BY s.sha256 ORDER BY s.sha256 LIMIT ?`, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, after, linuxSyncRawLimit+1)
	if err != nil {
		return nil, classifyMirrorError(err)
	}
	defer func() { resultErr = errors.Join(resultErr, rows.Close()) }()
	var jobs []mirrorBlobAudit
	for rows.Next() {
		var job mirrorBlobAudit
		if err := rows.Scan(&job.digest, &job.length, &job.stamp, &job.health); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, classifyMirrorError(rows.Err())
}

func (store *LinuxMirror) auditMirrorBlobs(ctx context.Context, mailbox LinuxMirrorMailbox) (int, error) {
	var previous string
	err := store.database.QueryRowContext(ctx, `SELECT audit_after_digest FROM mirror_sync_progress
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ?`, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, classifyMirrorError(err)
	}
	jobs, err := store.mirrorBlobAuditJobs(ctx, mailbox, previous)
	if err != nil {
		return 0, err
	}
	var next string
	if len(jobs) > linuxSyncRawLimit {
		jobs = jobs[:linuxSyncRawLimit]
		next = jobs[len(jobs)-1].digest
	}
	type update struct {
		previous mirrorBlobAudit
		stamp    string
		health   string
	}
	var changed []update
	for index, job := range jobs {
		if err := ctx.Err(); err != nil {
			return index, err
		}
		stamp, err := privatefile.VerifyBlob(ctx, store.root, mailbox.AccountID, job.digest, job.length, job.stamp)
		health := "verified"
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return index, err
		case errors.Is(err, os.ErrNotExist):
			health = "missing"
		case errors.Is(err, privatefile.ErrBlobHash), errors.Is(err, privatefile.ErrBlobLength):
			health = "corrupt"
		case err != nil:
			health = "inaccessible"
		}
		if health != job.health || stamp != job.stamp {
			changed = append(changed, update{previous: job, stamp: stamp, health: health})
		}
	}
	for batch := range slices.Chunk(changed, LinuxMirrorInventoryBatch) {
		if err := store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
			for _, item := range batch {
				if _, err := transaction.ExecContext(ctx, `UPDATE mirror_sources SET file_stamp = ?, health = ?
WHERE account_id = ? AND sha256 = ? AND file_stamp = ? AND health = ?`,
					item.stamp, item.health, mailbox.AccountID, item.previous.digest, item.previous.stamp, item.previous.health); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return 0, err
		}
	}
	if next != previous {
		err = store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
			_, err := transaction.ExecContext(ctx, `UPDATE mirror_sync_progress SET audit_after_digest = ?
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND audit_after_digest = ?`,
				next, mailbox.AccountID, mailbox.ID, mailbox.UIDValidity, previous)
			return err
		})
	}
	return len(jobs), err
}
