//go:build cgo

package mailstore

import (
	"context"
	"errors"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func (gateway *LinuxReadGateway) MailboxEffect(ctx context.Context, request mail.MailboxEffectRequest) (result mail.MailboxEffect, _ error) {
	account, err := mailref.DecodeAccount(request.AccountRef)
	if err != nil || !mailref.ValidUUID(account.AccountID) {
		return result, mirrorInvalidReference("supply a valid Linux account reference")
	}
	if !mail.ValidMailboxEffectOperationID(request.OperationID) {
		return result, &mail.ValidationError{Message: "supply an exact mailbox effect operation ID"}
	}
	if err := gateway.load(ctx); err != nil {
		return result, err
	}
	missing := operationError("not_found", "no mailbox effect with that operation ID exists for the selected account")
	if gateway.store == nil {
		return result, missing
	}
	record, err := gateway.store.readEffect(ctx, account.AccountID, request.OperationID)
	if err != nil {
		return result, mirrorMutationStoreError(err)
	}
	if record.phase == "" {
		return result, missing
	}
	result, err = gateway.mirrorEffectReport(ctx, gateway.store, request, record)
	if err != nil || !request.Observe {
		return result, err
	}
	if mail.OfflineRead(ctx) {
		return result, &mail.ValidationError{Message: "observing an effect requires explicit online access"}
	}
	if result.Historical {
		return result, statepaths.ErrRestoreEffect
	}
	profile, err := gateway.profiles.Find(account.AccountID)
	if err != nil || profile.IMAP == nil {
		return result, operationError("account_not_found", "the effect's receiving account is unavailable")
	}
	err = gateway.withMirrorEffectStore(ctx, profile, func(store *LinuxMirror) (resultErr error) {
		record, err := store.readEffect(ctx, profile.ID, request.OperationID)
		if err != nil {
			return mirrorMutationStoreError(err)
		}
		if record.phase == "" {
			return missing
		}
		if record.effect.Intent.Epoch != gateway.identity.ReferenceEpoch {
			return statepaths.ErrRestoreEffect
		}
		updated, state, observeErr := gateway.observeRecordedMirrorEffect(ctx, store, profile, request.OperationID, record)
		if observeErr != nil && state == "projection_pending" {
			persisted, err := store.readEffect(ctx, profile.ID, request.OperationID)
			if err != nil {
				return errors.Join(observeErr, mirrorMutationStoreError(err))
			}
			if persisted.phase != "" {
				updated = persisted
			}
		}
		report, reportErr := gateway.mirrorEffectReport(ctx, store, request, updated)
		report.Observation = state
		var outcome *transport.MutationOutcomeError
		if errors.Is(observeErr, ErrLinuxMirrorStale) {
			report.ObservationCode = CodeLinuxMirrorChanged
		} else if errors.As(observeErr, &outcome) && transport.ErrorCode(outcome.Err) != "" {
			report.ObservationCode = transport.ErrorCode(outcome.Err)
		} else {
			report.ObservationCode = transport.ErrorCode(observeErr)
		}
		if state == "conflict" || state == "unresolved" {
			// The operation remains fenced. The typed observation describes
			// the unresolved outcome without repeating the original change.
			observeErr = nil
		}
		result = report
		return errors.Join(observeErr, reportErr)
	})
	return result, err
}

func (gateway *LinuxReadGateway) withMirrorEffectStore(ctx context.Context, profile accounts.Account,
	apply func(*LinuxMirror) error) error {
	return gateway.paths.WithAccountOwner(ctx, profile.ID, func() error {
		if err := verifyMirrorProfile(ctx, gateway.paths, &gateway.catalog, profile); err != nil {
			return mirrorProfileError(err)
		}
		if err := gateway.paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
			return err
		}
		storeID, err := gateway.paths.ReadStoreID(ctx)
		if err != nil || storeID != gateway.identity.StoreID {
			return mirrorMutationStoreError(errors.Join(ErrLinuxMirrorStale, err))
		}
		restoreEpoch, err := gateway.paths.RestoreEpoch(ctx)
		if err != nil {
			return err
		}
		if restoreEpoch == "" {
			restoreEpoch = storeID
		}
		if restoreEpoch != gateway.identity.ReferenceEpoch {
			return mirrorStaleReference()
		}
		store, err := gateway.writableEffectStore(ctx)
		if err != nil {
			return mirrorMutationStoreError(err)
		}
		binding, err := store.Identity(ctx)
		if err != nil || binding.ReferenceEpoch != gateway.identity.ReferenceEpoch || binding.StoreID != gateway.identity.StoreID {
			return mirrorMutationStoreError(errors.Join(ErrLinuxMirrorStale, err))
		}
		if err := verifyMirrorCatalogScope(ctx, store.database, profile); err != nil {
			return err
		}
		return apply(store)
	})
}

func (gateway *LinuxReadGateway) writableEffectStore(ctx context.Context) (*LinuxMirror, error) {
	gateway.effectStoreMu.Lock()
	defer gateway.effectStoreMu.Unlock()
	if gateway.effectStore == nil {
		store, err := OpenLinuxMirror(ctx, gateway.paths, LinuxMirrorOpenExisting)
		if err != nil {
			return nil, err
		}
		gateway.effectStore = store
	}
	return gateway.effectStore, nil
}

func (gateway *LinuxReadGateway) observeRecordedMirrorEffect(ctx context.Context, store *LinuxMirror, profile accounts.Account,
	operationID string, record mirrorEffectRecord) (mirrorEffectRecord, string, error) {
	if record.certainty == "none" || record.phase == mirrorEffectSettled && record.certainty == "complete" {
		return record, "recorded", nil
	}
	if record.phase == mirrorEffectObserved && record.certainty == "complete" {
		settled, err := settleMirrorEffect(ctx, store, operationID, record)
		if err == nil {
			return settled, "projected", nil
		}
		if !errors.Is(err, ErrLinuxMirrorStale) {
			return record, "projection_pending", err
		}
	}
	if _, mapped := record.effect.copyBinding(); record.effect.Intent.Command != "STORE" && !mapped {
		return record, "unresolved", nil
	}
	config, err := gateway.remoteReadConfig(ctx, mirrorReadTarget{profile: profile})
	if err != nil {
		return record, "unavailable", err
	}
	return reconcileMirrorEffect(ctx, store, gateway.client, config, operationID, record)
}

func (gateway *LinuxReadGateway) mirrorEffectReport(ctx context.Context, store *LinuxMirror,
	request mail.MailboxEffectRequest, record mirrorEffectRecord) (mail.MailboxEffect, error) {
	effect := record.effect
	result := mail.MailboxEffect{
		AccountRef: request.AccountRef, OperationID: request.OperationID, Phase: record.phase,
		Certainty: mail.EffectCertainty(record.certainty), Historical: effect.Intent.Epoch != gateway.identity.ReferenceEpoch,
		CauseCode: effect.CauseCode, ServerTruth: mirrorEffectProof(effect.Server),
	}
	if result.Historical {
		return result, nil
	}
	if _, err := gateway.profiles.Find(effect.Intent.Source.AccountID); err != nil {
		return result, nil
	}
	source, err := gateway.summaryForEffectMembership(ctx, store, effect.Intent.Source, effect.SourceWire)
	if err != nil {
		return result, err
	}
	result.SourceRef = source.Ref
	target, err := gateway.mirrorEffectTarget(ctx, store, effect)
	result.TargetRef = target.Ref
	return result, err
}

func (gateway *LinuxReadGateway) mirrorEffectTarget(ctx context.Context, store *LinuxMirror, effect mirrorEffect) (mail.MessageSummary, error) {
	uid, proved := effect.provenDestination()
	if !proved || effect.DestinationID == 0 {
		return mail.MessageSummary{}, nil
	}
	if err := confirmMirrorDestinationProjection(ctx, store.database, effect, uid); errors.Is(err, ErrLinuxMirrorStale) {
		return mail.MessageSummary{}, nil
	} else if err != nil {
		return mail.MessageSummary{}, err
	}
	key := LinuxMirrorMessageKey{AccountID: effect.Intent.Source.AccountID, MailboxID: effect.DestinationID,
		UIDValidity: effect.DestinationValidity, UID: uid}
	return gateway.summaryForEffectMembership(ctx, store, key, effect.DestinationWire)
}

func (gateway *LinuxReadGateway) summaryForEffectMembership(ctx context.Context, store *LinuxMirror, key LinuxMirrorMessageKey,
	wire string) (mail.MessageSummary, error) {
	box, err := store.Mailbox(ctx, key.AccountID, wire)
	if errors.Is(err, ErrLinuxMirrorNotFound) || err == nil && (box.ID != key.MailboxID || box.UIDValidity != key.UIDValidity) {
		return mail.MessageSummary{}, nil
	}
	if err != nil {
		return mail.MessageSummary{}, err
	}
	member, err := store.Membership(ctx, key)
	if errors.Is(err, ErrLinuxMirrorNotFound) {
		return mail.MessageSummary{}, nil
	}
	if err != nil {
		return mail.MessageSummary{}, err
	}
	return gateway.memberSummary(box, member)
}
