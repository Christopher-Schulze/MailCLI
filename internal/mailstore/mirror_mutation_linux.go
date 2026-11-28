//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/transport"
	"mailcli/internal/transport/imapclient"
)

func (gateway *LinuxReadGateway) MarkMessage(ctx context.Context, request mail.MarkMessageRequest) (mail.MessageSummary, error) {
	add, remove := imapFlagChanges(request)
	return gateway.mutateMirror(ctx, request.Ref, mirrorEffectIntent{Command: "STORE", Add: add, Remove: remove}, request.AllowDraftMutation)
}

func (gateway *LinuxReadGateway) TransferMessage(ctx context.Context, request mail.TransferMessageRequest) (mail.MessageSummary, error) {
	intent := mirrorEffectIntent{Command: "MOVE", Destination: request.DestinationMailbox}
	if request.Copy {
		intent.Command = "COPY"
	}
	return gateway.mutateMirror(ctx, request.Ref, intent, request.AllowDraftMutation)
}

func (gateway *LinuxReadGateway) DeleteMessage(ctx context.Context, request mail.DeleteMessageRequest) (mail.DeleteResult, error) {
	message, err := gateway.mutateMirror(ctx, request.Ref, mirrorEffectIntent{Command: "DELETE"}, request.AllowDraftMutation)
	return mail.DeleteResult{MessageRef: request.Ref, Deleted: err == nil, ServerTruth: message.ServerTruth}, err
}

func (gateway *LinuxReadGateway) mutationSource(ctx context.Context, ref string) (mirrorReadTarget, error) {
	if err := gateway.load(ctx); err != nil {
		return mirrorReadTarget{}, err
	}
	if gateway.store == nil {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if mailref.IsServerRef(ref) {
		value, err := mailref.DecodeServer(ref)
		if err != nil {
			return mirrorReadTarget{}, mirrorInvalidReference("supply a valid Linux server reference")
		}
		profile, err := gateway.profiles.Find(value.AccountID)
		if err != nil || value.Scope == nil || value.Scope.StoreUUID != gateway.identity.StoreID ||
			value.Scope.ReferenceEpoch != gateway.identity.ReferenceEpoch || value.Scope.Endpoint != mirrorReceivingScope(profile.IMAP) {
			return mirrorReadTarget{}, mirrorStaleReference()
		}
		mailbox, err := gateway.store.Mailbox(ctx, value.AccountID, value.Scope.MailboxName)
		if errors.Is(err, ErrLinuxMirrorNotFound) {
			return mirrorReadTarget{}, mirrorStaleReference()
		}
		if err != nil {
			return mirrorReadTarget{}, err
		}
		if mailbox.UIDValidity != value.UIDValidity || !slices.Equal(mirrorReadPath(mailbox), value.MailboxPath) {
			return mirrorReadTarget{}, mirrorStaleReference()
		}
		return mirrorReadTarget{ref: ref, profile: profile, mailbox: mailbox, path: value.MailboxPath, wire: mailbox.ServerName,
			uid: value.UID, validity: value.UIDValidity}, nil
	}
	value, err := mailref.DecodeMessage(ref)
	if err != nil || !mailref.ValidUUID(value.AccountID) {
		return mirrorReadTarget{}, mirrorInvalidReference("supply a valid Linux message reference")
	}
	if !value.IsStoreBound() || value.ExpectedIMAPUID == 0 || value.ExpectedStoreUUID != gateway.identity.StoreID ||
		value.LibraryID != mailref.LinuxReferenceLibraryPrefix+gateway.identity.ReferenceEpoch {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	profile, err := gateway.profiles.Find(value.AccountID)
	if err != nil {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	mailbox, err := scanMirrorMailbox(gateway.store.database.QueryRowContext(ctx, `SELECT `+mirrorMailboxColumns+`
FROM mirror_mailboxes WHERE account_id = ? AND id = ?`, value.AccountID, value.ExpectedStoreMailboxID))
	if errors.Is(err, sql.ErrNoRows) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	if err != nil {
		return mirrorReadTarget{}, classifyMirrorError(err)
	}
	if mailbox.UIDValidity != value.ExpectedIMAPUIDValidity || !slices.Equal(mirrorReadPath(mailbox), value.MailboxPath) {
		return mirrorReadTarget{}, mirrorStaleReference()
	}
	return mirrorReadTarget{ref: ref, profile: profile, mailbox: mailbox, path: value.MailboxPath, wire: mailbox.ServerName,
		uid: value.ExpectedIMAPUID, validity: value.ExpectedIMAPUIDValidity}, nil
}

func (gateway *LinuxReadGateway) mutateMirror(ctx context.Context, ref string, intent mirrorEffectIntent, allowDraft bool) (mail.MessageSummary, error) {
	if mail.OfflineRead(ctx) {
		return mail.MessageSummary{}, &mail.ValidationError{Message: "mailbox mutations require online access"}
	}
	source, err := gateway.mutationSource(ctx, ref)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	if err := gateway.paths.RequireRestoredAccount(ctx, source.profile.ID); err != nil {
		return mail.MessageSummary{}, err
	}
	if intent.Destination != "" {
		destination, err := mailref.DecodeMailbox(intent.Destination)
		if err != nil || destination.AccountID != source.profile.ID {
			return mail.MessageSummary{}, mirrorInvalidReference("supply a destination mailbox reference from the same Linux account")
		}
		intent.Destination, err = mailref.EncodeMailbox(destination.AccountID, destination.Path)
		if err != nil {
			return mail.MessageSummary{}, err
		}
	}
	intent.Epoch = gateway.identity.ReferenceEpoch
	intent.Source = LinuxMirrorMessageKey{AccountID: source.profile.ID, MailboxID: source.mailbox.ID, UIDValidity: source.validity, UID: source.uid}
	if err := gateway.store.guardHistoricalEffect(ctx, intent); err != nil {
		return mail.MessageSummary{}, err
	}
	operationID, err := intent.operationID()
	if err != nil {
		return mail.MessageSummary{}, err
	}
	record, err := gateway.store.readEffect(ctx, intent, operationID)
	if err != nil {
		return mail.MessageSummary{}, mirrorMutationStoreError(err)
	}
	needsNetwork := record.needsServer(intent.Command)
	var config transport.ImapConfig
	if needsNetwork {
		config, err = gateway.remoteReadConfig(ctx, source)
		if err != nil {
			return mail.MessageSummary{}, err
		}
	}
	var result mail.MessageSummary
	entered := false
	err = privatefile.WithLock(ctx, filepath.Join(gateway.paths.State, "sync"), source.profile.ID, func() (resultErr error) {
		entered = true
		if err := verifyMirrorProfile(ctx, gateway.paths, source.profile); err != nil {
			return mirrorStaleReference()
		}
		store, err := OpenLinuxMirror(ctx, gateway.paths, LinuxMirrorOpenExisting)
		if err != nil {
			return mirrorMutationStoreError(err)
		}
		defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
		binding, err := store.Identity(ctx)
		if err != nil || binding.ReferenceEpoch != intent.Epoch || binding.StoreID != gateway.identity.StoreID {
			return mirrorMutationStoreError(errors.Join(ErrLinuxMirrorStale, err))
		}
		if err := verifyMirrorCatalogScope(ctx, store.database, source.profile); err != nil {
			return err
		}
		record, err := store.readEffect(ctx, intent, operationID)
		if err != nil {
			return mirrorMutationStoreError(err)
		}
		// Re-read under the sync owner. A resolved result can be projected
		// locally even when the provider or credential store is unavailable.
		var client *imapclient.Client
		if needsNetwork {
			client, err = imapclient.NewWithOptions(imapclient.ClientOptions{MutationLockDir: filepath.Join(gateway.paths.State, "imap-locks")})
			if err != nil {
				return err
			}
			defer func() { resultErr = errors.Join(resultErr, client.Close()) }()
		}
		record, err = gateway.applyMirrorMutation(ctx, store, client, config, source, record, intent, operationID, allowDraft)
		result = gateway.mirrorMutationSummary(ctx, source, record.effect.Server)
		if err == nil && intent.Command == "MOVE" {
			result.MailboxRef = intent.Destination
		}
		return err
	})
	if !entered && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = operationErrorWithCause("imap_account_busy", "the Linux account is busy synchronizing or applying another mailbox change", err)
	}
	return result, err
}

func (gateway *LinuxReadGateway) applyMirrorMutation(ctx context.Context, store *LinuxMirror, client *imapclient.Client,
	config transport.ImapConfig, source mirrorReadTarget, record mirrorEffectRecord, intent mirrorEffectIntent,
	operationID string, allowDraft bool) (mirrorEffectRecord, error) {
	switch {
	case record.phase == mirrorEffectObserved:
		return settleMirrorEffect(ctx, store, operationID, record)
	case record.certainty == "complete" && (intent.Command != "STORE" || client == nil):
		return record, nil
	case record.certainty == "unknown" || record.certainty == "partial":
		return reconcileMirrorEffect(ctx, store, client, config, operationID, record)
	case client == nil:
		return record, mirrorMutationStoreError(ErrLinuxMirrorStale)
	}

	current, err := gateway.readTarget(ctx, source.ref)
	if err != nil {
		return record, err
	}
	if !current.memberKnown || current.member.Key != intent.Source {
		return record, mirrorStaleReference()
	}
	flags, err := client.FetchFlags(ctx, config, current.wire, current.uid, current.validity)
	if err != nil {
		return record, err
	}
	if flags.Missing {
		return record, &transport.TransportError{Code: transport.CodeIMAPMessageNotFound, Message: "the selected source UID is no longer present"}
	}
	effect := mirrorEffect{Intent: intent, ProfileRevision: current.profile.Revision, SourceWire: current.wire,
		SourceRevision: current.mailbox.Revision, MembershipRevision: current.member.ObservedRevision, BeforeFlags: flags.Flags}
	if err := prepareMirrorMutation(ctx, store, client, config, current, &effect, allowDraft); err != nil {
		return record, err
	}
	if err := verifyMirrorProfile(ctx, gateway.paths, current.profile); err != nil {
		return record, mirrorStaleReference()
	}
	effect.Server = transport.MutationEvidence{
		OperationID: operationID, SourceAccount: current.profile.ID, Command: intent.Command, Outcome: transport.MutationOutcomeUnknown,
		Mailbox: current.wire, UID: current.uid, ExpectedUIDValidity: current.validity, TargetMailbox: effect.DestinationWire,
	}
	if intent.Command == "STORE" && mirrorFlagsMatch(flags.Flags, intent) {
		effect.Server.Outcome = transport.MutationOutcomeObserved
		effect.Server.UIDValidity, effect.Server.ActualFlags = flags.UIDValidity, flags.Flags
		effect.Server.FlagsState, effect.Server.FlagsSource = transport.FlagObservationObserved, "FETCH"
		return recordMirrorEffect(ctx, store, operationID, effect, "complete", nil)
	}
	record = mirrorEffectRecord{effect: effect, phase: mirrorEffectDispatching, certainty: "unknown"}
	if err := store.saveEffect(ctx, operationID, record, false); err != nil {
		return mirrorEffectRecord{}, mirrorMutationStoreError(err)
	}

	var evidence transport.MutationEvidence
	if intent.Command == "STORE" {
		evidence, err = client.SetBoundFlags(ctx, config, current.wire, current.uid, current.validity, intent.Add, intent.Remove)
	} else {
		evidence, err = client.TransferBoundMessage(ctx, config, current.wire, current.uid, current.validity,
			effect.DestinationWire, effect.DestinationValidity, intent.Command == "COPY")
	}
	evidence.OperationID, evidence.SourceAccount, evidence.Command = operationID, current.profile.ID, intent.Command
	evidence.Mailbox, evidence.TargetMailbox, evidence.UID, evidence.ExpectedUIDValidity = current.wire, effect.DestinationWire, current.uid, current.validity
	evidence.ServerResponse, evidence.CopyUIDResponse = "", ""
	effect.Server = evidence
	certainty := "unknown"
	switch evidence.Outcome {
	case transport.MutationOutcomeCompleted, transport.MutationOutcomeObserved:
		if err == nil {
			certainty = "complete"
		}
		if evidence.ExpungeBranch == "deferred" || evidence.Outcome == transport.MutationOutcomeObserved && err != nil {
			effect.Server.Outcome, certainty = transport.MutationOutcomePartial, "partial"
		}
	case transport.MutationOutcomePartial:
		certainty = "partial"
	case transport.MutationOutcomeNotStarted, transport.MutationOutcomeRejected:
		certainty = "none"
	}
	return recordMirrorEffect(ctx, store, operationID, effect, certainty, err)
}

func prepareMirrorMutation(ctx context.Context, store *LinuxMirror, client *imapclient.Client, config transport.ImapConfig,
	source mirrorReadTarget, effect *mirrorEffect, allowDraft bool) error {
	values, err := client.ListMirrorMailboxes(ctx, config)
	if err != nil {
		return err
	}
	catalog, err := buildMirrorCatalog(values, source.profile.MailboxPolicy)
	if err != nil {
		return operationErrorWithCause("mailbox_catalog_incomplete", "the IMAP mailbox catalog is ambiguous", err)
	}
	index := slices.IndexFunc(catalog.entries, func(entry mirrorCatalogEntry) bool { return entry.ServerName == source.wire })
	if index < 0 || !catalog.entries[index].Selectable || !slices.Equal(mirrorRefPath(catalog.entries[index]), source.path) {
		return mirrorStaleReference()
	}
	entry := catalog.entries[index]
	draftRole, override := mirrorRecentRole(source.profile.MailboxPolicy.Roles, "drafts")
	if effect.Intent.Command != "COPY" && !allowDraft && (hasServerFlag(effect.BeforeFlags, `\Draft`) ||
		hasServerFlag(entry.Roles, draftRole) || hasServerFlag(source.mailbox.Roles, draftRole) ||
		(override != "" && matchesMirrorMailbox(entry, override))) {
		return operationError("draft_mutation_confirmation_required", "the source is a draft; repeat with --allow-draft after closing its editor")
	}
	if effect.Intent.Command == "STORE" {
		return nil
	}
	cached, err := store.cachedMirrorCatalog(ctx, source.profile.ID)
	if err != nil {
		return mirrorMutationStoreError(err)
	}
	selector := effect.Intent.Destination
	if effect.Intent.Command == "DELETE" {
		selector = "trash"
		catalog.entries = mirrorTrashEntries(source.profile, catalog.entries)
		cached = mirrorTrashEntries(source.profile, cached)
	}
	destination, err := recentMirrorMailbox(source.profile, catalog.entries, selector)
	if err != nil {
		return operationErrorWithCause("mailbox_catalog_incomplete", "select a unique, selectable destination distinct from the source", err)
	}
	if destination.ServerName == source.wire {
		if effect.Intent.Command == "DELETE" {
			return &transport.TransportError{Code: transport.CodeMessageAlreadyTrashed, Message: "message is already in the Trash mailbox"}
		}
		return mirrorInvalidReference("the destination must differ from the source mailbox")
	}
	previous, err := recentMirrorMailbox(source.profile, cached, selector)
	if err != nil || previous.ServerName != destination.ServerName || !slices.Equal(mirrorRefPath(previous), mirrorRefPath(destination)) {
		return operationErrorWithCause("mailbox_catalog_incomplete", "the destination changed; synchronize the account and resolve its mailbox again", err)
	}
	status, err := client.CheckStatus(ctx, config, destination.ServerName)
	if err != nil {
		return err
	}
	if status.UIDValidity == 0 || status.UIDNext == 0 {
		return &transport.TransportError{Code: transport.CodeIMAPUIDValidityUnknown, Message: "destination generation or UIDNEXT is unavailable"}
	}
	box, err := store.Mailbox(ctx, source.profile.ID, destination.ServerName)
	if err != nil && !errors.Is(err, ErrLinuxMirrorNotFound) {
		return mirrorMutationStoreError(err)
	}
	if box.UIDValidity != 0 && box.UIDValidity != status.UIDValidity {
		return mirrorStaleReference()
	}
	effect.DestinationWire, effect.DestinationValidity, effect.DestinationUIDNext = destination.ServerName, status.UIDValidity, status.UIDNext
	effect.DestinationID, effect.DestinationRevision = box.ID, box.Revision
	return nil
}

func mirrorTrashEntries(profile accounts.Account, entries []mirrorCatalogEntry) []mirrorCatalogEntry {
	role, override := mirrorRecentRole(profile.MailboxPolicy.Roles, "trash")
	if override != "" {
		return entries
	}
	trash := make([]mirrorCatalogEntry, 0, 1)
	for _, entry := range entries {
		if hasServerFlag(entry.Roles, role) {
			trash = append(trash, entry)
		}
	}
	return trash
}

func mirrorFlagsMatch(flags []string, intent mirrorEffectIntent) bool {
	for _, flag := range intent.Add {
		if !hasServerFlag(flags, flag) {
			return false
		}
	}
	for _, flag := range intent.Remove {
		if hasServerFlag(flags, flag) {
			return false
		}
	}
	return true
}

func recordMirrorEffect(ctx context.Context, store *LinuxMirror, operationID string, effect mirrorEffect,
	certainty string, cause error) (mirrorEffectRecord, error) {
	record := mirrorEffectRecord{effect: effect, phase: mirrorEffectObserved, certainty: certainty}
	if certainty == "none" {
		record.phase = mirrorEffectSettled
	}
	ctx = context.WithoutCancel(ctx)
	if err := store.saveEffect(ctx, operationID, record, false); err != nil {
		return record, mirrorEffectUnresolved(record, err)
	}
	if certainty == "none" {
		return record, cause
	}
	return settleMirrorEffect(ctx, store, operationID, record)
}

func settleMirrorEffect(ctx context.Context, store *LinuxMirror, operationID string, record mirrorEffectRecord) (mirrorEffectRecord, error) {
	if record.phase == mirrorEffectObserved {
		settled := record
		settled.phase = mirrorEffectSettled
		if err := store.saveEffect(ctx, operationID, settled, true); err != nil {
			return record, mirrorEffectUnresolved(record, err)
		}
		record = settled
	}
	if record.certainty == "complete" {
		return record, nil
	}
	return record, mirrorEffectUnresolved(record, nil)
}

func reconcileMirrorEffect(ctx context.Context, store *LinuxMirror, client *imapclient.Client, config transport.ImapConfig,
	operationID string, record mirrorEffectRecord) (mirrorEffectRecord, error) {
	if client == nil {
		return record, mirrorEffectUnresolved(record, nil)
	}
	effect := record.effect
	source, server := effect.Intent.Source, effect.Server
	if effect.Intent.Command == "STORE" {
		state, err := client.FetchFlags(ctx, config, effect.SourceWire, source.UID, source.UIDValidity)
		if err != nil || state.Missing || !mirrorFlagsMatch(state.Flags, effect.Intent) {
			return record, mirrorEffectUnresolved(record, err)
		}
		effect.Server.ActualFlags, effect.Server.UIDValidity = state.Flags, state.UIDValidity
		effect.Server.FlagsState, effect.Server.FlagsSource = transport.FlagObservationObserved, "FETCH"
	} else {
		if server.CopySourceUID != source.UID || server.CopyDestinationUID < effect.DestinationUIDNext ||
			server.CopyUIDValidity != effect.DestinationValidity || effect.DestinationValidity == 0 {
			return record, mirrorEffectUnresolved(record, nil)
		}
		destination, err := client.FetchFlags(ctx, config, effect.DestinationWire, server.CopyDestinationUID, server.CopyUIDValidity)
		if err != nil || destination.Missing {
			return record, mirrorEffectUnresolved(record, err)
		}
		effect.Server.DestinationFlags = destination.Flags
		effect.Server.DestinationUID, effect.Server.DestinationUIDValidity = server.CopyDestinationUID, server.CopyUIDValidity
		effect.Server.CompletedEffects = []string{"copy"}
		if effect.Intent.Command != "COPY" {
			state, err := client.FetchFlags(ctx, config, effect.SourceWire, source.UID, source.UIDValidity)
			if err != nil || !state.Missing {
				return record, mirrorEffectUnresolved(record, err)
			}
			effect.Server.CompletedEffects = append(effect.Server.CompletedEffects, "move")
		}
	}
	// Reconciliation is a new observation under the sync owner. Bound it
	// to the current projection before settling the older journal entry.
	box, err := store.Mailbox(ctx, source.AccountID, effect.SourceWire)
	if err == nil && box.ID == source.MailboxID && box.UIDValidity == source.UIDValidity {
		effect.SourceRevision = box.Revision
		member, err := store.Membership(ctx, source)
		if err == nil {
			effect.MembershipRevision = member.ObservedRevision
		}
	}
	effect.Server.Outcome = transport.MutationOutcomeObserved
	return recordMirrorEffect(ctx, store, operationID, effect, "complete", nil)
}

func mirrorEffectUnresolved(record mirrorEffectRecord, cause error) error {
	evidence := record.effect.Server
	code := transport.CodeIMAPMoveOutcomeUnknown
	switch evidence.Command {
	case "STORE":
		code = transport.CodeIMAPFlagsOutcomeUnknown
		if record.certainty == "partial" {
			code = transport.CodeIMAPFlagsPartial
		}
	case "COPY":
		code = transport.CodeIMAPCopyOutcomeUnknown
	}
	message := "the Linux mailbox effect needs observation; the journal prevents automatic replay"
	if record.certainty == "complete" {
		message = "the server effect was observed but the local projection could not be settled; retry to recover the projection"
	}
	return &transport.MutationOutcomeError{Code: code, Message: message, Evidence: evidence, Err: cause}
}

func mirrorMutationStoreError(err error) error {
	return operationErrorWithCause(CodeLinuxMirrorStore, "access the Linux mailbox effect journal", err)
}

func (gateway *LinuxReadGateway) mirrorMutationSummary(ctx context.Context, source mirrorReadTarget, proof transport.MutationEvidence) mail.MessageSummary {
	summary := mail.MessageSummary{Ref: source.ref, Account: source.profile.DisplayName}
	if ref, err := mailref.EncodeMailbox(source.profile.ID, source.path); err == nil {
		summary.MailboxRef = ref
	}
	target, err := gateway.readTarget(ctx, source.ref)
	if err == nil {
		if observed, err := gateway.targetSummary(target); err == nil {
			summary = observed
		}
	}
	summary.ServerTruth = mirrorEffectProof(proof)
	if proof.FlagsState == transport.FlagObservationObserved {
		summary.Read = hasServerFlag(proof.ActualFlags, `\Seen`)
		summary.Flagged = hasServerFlag(proof.ActualFlags, `\Flagged`)
		summary.Deleted = hasServerFlag(proof.ActualFlags, `\Deleted`)
		summary.Junk = serverJunkClassification(proof.ActualFlags)
		summary.FlagsState = mail.MessageServerStateObserved
		summary.StalenessNote = "flags observed on the IMAP server; other clients can change them"
	}
	return summary
}
