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

	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

const (
	mirrorEffectDispatching = "dispatching"
	mirrorEffectObserved    = "observed"
	mirrorEffectSettled     = "settled"
)

type mirrorEffectIntent struct {
	Epoch       string
	Source      LinuxMirrorMessageKey
	Command     string
	Destination string
	Add         []string
	Remove      []string
}

func (intent mirrorEffectIntent) operationID() (string, error) {
	encoded, err := json.Marshal(intent)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return strings.ToLower(intent.Command) + "_" + hex.EncodeToString(digest[:]), nil
}

type mirrorEffect struct {
	Intent              mirrorEffectIntent
	ProfileRevision     uint64
	SourceWire          string
	SourceRevision      int64
	MembershipRevision  int64
	BeforeFlags         []string
	DestinationWire     string
	DestinationID       int64
	DestinationValidity uint32
	DestinationRevision int64
	DestinationUIDNext  uint32
	Server              transport.MutationEvidence
}

type mirrorEffectRecord struct {
	effect    mirrorEffect
	phase     string
	certainty string
}

func (record mirrorEffectRecord) needsServer(command string) bool {
	if record.phase == mirrorEffectObserved {
		return false
	}
	switch record.certainty {
	case "unknown", "partial":
		return command == "STORE" || record.effect.Server.CopyDestinationUID != 0
	case "complete":
		return command == "STORE"
	default:
		return true
	}
}

func (store *LinuxMirror) readEffect(ctx context.Context, intent mirrorEffectIntent, operationID string) (mirrorEffectRecord, error) {
	var record mirrorEffectRecord
	if err := store.verifyFiles(ctx); err != nil {
		return record, err
	}
	var data []byte
	err := store.database.QueryRowContext(ctx, `SELECT phase, certainty, evidence FROM mirror_effects
WHERE account_id = ? AND operation_id = ?`, intent.Source.AccountID, operationID).Scan(&record.phase, &record.certainty, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorEffectRecord{}, nil
	}
	if err != nil {
		return mirrorEffectRecord{}, classifyMirrorError(err)
	}
	if err := json.Unmarshal(data, &record.effect); err != nil {
		return mirrorEffectRecord{}, fmt.Errorf("decode Linux mailbox effect: %w", err)
	}
	key, err := record.effect.Intent.operationID()
	if err != nil || key != operationID {
		return mirrorEffectRecord{}, errors.Join(ErrLinuxMirrorStale, err)
	}
	switch record.phase {
	case mirrorEffectDispatching, mirrorEffectObserved, mirrorEffectSettled:
		return record, nil
	default:
		return mirrorEffectRecord{}, ErrLinuxMirrorStale
	}
}

func (store *LinuxMirror) saveEffect(ctx context.Context, operationID string, record mirrorEffectRecord, project bool) error {
	data, err := json.Marshal(record.effect)
	if err != nil {
		return err
	}
	source := record.effect.Intent.Source
	return store.write(ctx, func(ctx context.Context, transaction *sql.Tx) error {
		binding, err := readMirrorBinding(ctx, transaction, store.storeID)
		if err != nil {
			return err
		}
		if binding.ReferenceEpoch != record.effect.Intent.Epoch {
			return ErrLinuxMirrorStale
		}
		if project {
			if err := projectMirrorEffect(ctx, transaction, record.effect); err != nil {
				return err
			}
		}
		_, err = transaction.ExecContext(ctx, `INSERT INTO mirror_effects (account_id, operation_id, revision, phase, certainty, evidence)
VALUES (?, ?, 1, ?, ?, ?) ON CONFLICT (account_id, operation_id) DO UPDATE SET
revision = mirror_effects.revision + 1, phase = excluded.phase, certainty = excluded.certainty, evidence = excluded.evidence`,
			source.AccountID, operationID, record.phase, record.certainty, data)
		return err
	})
}

func projectMirrorEffect(ctx context.Context, transaction *sql.Tx, effect mirrorEffect) error {
	source := effect.Intent.Source
	server := effect.Server
	absent := slices.Contains(server.CompletedEffects, "move") || slices.Contains(server.CompletedEffects, "uid_expunge")
	observedFlags := server.FlagsState == transport.FlagObservationObserved
	if absent || observedFlags {
		flags, err := json.Marshal(server.ActualFlags)
		if err != nil {
			return err
		}
		if observedFlags {
			if err := validateMirrorTokens(server.ActualFlags); err != nil {
				return err
			}
		}
		_, err = transaction.ExecContext(ctx, `UPDATE mirror_memberships
SET present = CASE WHEN ? THEN 0 ELSE present END,
    flags = CASE WHEN ? THEN ? ELSE flags END,
    observed_revision = observed_revision + 1
WHERE account_id = ? AND mailbox_id = ? AND uid_validity = ? AND uid = ? AND present = 1 AND observed_revision = ?
AND EXISTS (SELECT 1 FROM mirror_mailboxes b WHERE b.account_id = mirror_memberships.account_id
    AND b.id = mirror_memberships.mailbox_id AND b.uid_validity = mirror_memberships.uid_validity
    AND b.revision = ? AND b.server_name = ? AND b.catalog_state = 'listed' AND b.selectable = 1)`,
			absent, observedFlags, string(flags), source.AccountID, source.MailboxID, source.UIDValidity, source.UID,
			effect.MembershipRevision, effect.SourceRevision, effect.SourceWire)
		if err != nil {
			return err
		}
	}
	if effect.DestinationID == 0 || server.DestinationUID == 0 || server.DestinationUIDValidity != effect.DestinationValidity ||
		server.DestinationUID < effect.DestinationUIDNext || server.DestinationFlags == nil {
		return nil
	}
	if err := validateMirrorTokens(server.DestinationFlags); err != nil {
		return err
	}
	flags, err := json.Marshal(server.DestinationFlags)
	if err != nil {
		return err
	}
	_, err = transaction.ExecContext(ctx, `INSERT INTO mirror_memberships
(account_id, mailbox_id, uid_validity, uid, internal_date, flags, message_id, headers, observed_revision, declared_octets, header_partial)
SELECT src.account_id, dst.id, dst.uid_validity, ?, src.internal_date, ?, src.message_id, src.headers,
       dst.revision, src.declared_octets, src.header_partial
FROM mirror_memberships src JOIN mirror_mailboxes dst ON dst.account_id = src.account_id
WHERE src.account_id = ? AND src.mailbox_id = ? AND src.uid_validity = ? AND src.uid = ?
AND dst.id = ? AND dst.uid_validity = ? AND dst.revision = ? AND dst.server_name = ?
AND dst.catalog_state = 'listed' AND dst.selectable = 1
ON CONFLICT (account_id, mailbox_id, uid_validity, uid) DO NOTHING`,
		server.DestinationUID, string(flags), source.AccountID, source.MailboxID, source.UIDValidity, source.UID,
		effect.DestinationID, effect.DestinationValidity, effect.DestinationRevision, effect.DestinationWire)
	return err
}

func mirrorEffectProof(server transport.MutationEvidence) *mail.ServerMutationEvidence {
	if server.OperationID == "" {
		return nil
	}
	return &mail.ServerMutationEvidence{
		OperationID: server.OperationID, Outcome: mail.ServerMutationOutcome(server.Outcome),
		SourceAccount: server.SourceAccount, Command: server.Command, Mailbox: server.Mailbox, TargetMailbox: server.TargetMailbox,
		UID: server.UID, ExpectedUIDValidity: server.ExpectedUIDValidity, UIDValidity: server.UIDValidity,
		ExpungeBranch: server.ExpungeBranch, ForeignDeletedCount: server.ForeignDeletedCount, FlagsState: string(server.FlagsState),
		ActualFlags: server.ActualFlags, FlagsSource: server.FlagsSource, CompletedEffects: server.CompletedEffects,
		DestinationUIDValidity: server.DestinationUIDValidity, DestinationUID: server.DestinationUID,
		CopyUIDValidity: server.CopyUIDValidity, CopySourceUID: server.CopySourceUID, CopyDestinationUID: server.CopyDestinationUID,
	}
}
