package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

const (
	name          = "mailcli"
	version       = "1.5.8"
	schemaVersion = 1
)

type envelope struct {
	SchemaVersion int          `json:"schema_version"`
	OK            bool         `json:"ok"`
	Command       string       `json:"command"`
	Data          responseData `json:"data"`
	Error         *errorData   `json:"error"`
	Next          *nextAction  `json:"next,omitempty"`
}

type accountChangeResult struct {
	Ref                 string                     `json:"ref,omitempty"`
	Revision            uint64                     `json:"revision,omitempty"`
	State               string                     `json:"state"`
	Committed           *bool                      `json:"committed,omitempty"`
	CredentialBackend   accounts.CredentialBackend `json:"credential_backend,omitempty"`
	Readiness           *accounts.Readiness        `json:"readiness,omitempty"`
	InitialSync         string                     `json:"initial_sync,omitempty"`
	RetirementPending   bool                       `json:"retirement_pending"`
	RetirementRevisions []uint64                   `json:"retirement_revisions,omitempty"`
}

type linuxVaultResult struct {
	State        string `json:"state"`
	AccountRef   string `json:"account_ref,omitempty"`
	Scope        string `json:"scope,omitempty"`
	TTLSeconds   uint64 `json:"ttl_seconds,omitempty"`
	IdentityPath string `json:"identity_path,omitempty"`
	Recipient    string `json:"recipient,omitempty"`
}

type linuxSetupEndpoint struct {
	Host     string           `json:"host"`
	Port     int              `json:"port,omitempty"`
	TLSMode  accounts.TLSMode `json:"tls_mode,omitempty"`
	Username string           `json:"username,omitempty"`
}

type providerDiscoveryResult struct {
	State         string              `json:"state"`
	Source        string              `json:"source,omitempty"`
	AuthMethod    accounts.AuthMethod `json:"auth_method,omitempty"`
	OAuthProvider string              `json:"oauth_provider,omitempty"`
	OAuthProtocol string              `json:"oauth_protocol,omitempty"`
	IMAP          *linuxSetupEndpoint `json:"imap,omitempty"`
	SMTP          *linuxSetupEndpoint `json:"smtp,omitempty"`
	address       string
}

// authorizeArgs is the complete accounts authorize invocation for an OAuth
// candidate.
func (result providerDiscoveryResult) authorizeArgs() []string {
	return []string{"--provider", result.OAuthProvider, "--address", result.address, "--protocol", result.OAuthProtocol}
}

// responseData is the flat per-command payload union. The field set is
// deliberately one struct: MarshalJSON shadows message/draft/attachments with
// projected views, and the envelope layer injects cross-cutting fields.
// commandDataFields in response_fields.go documents which command owns each
// JSON field; keep that table updated when adding or reassigning fields.
type responseData struct {
	Name                     string                       `json:"name,omitempty"`
	Version                  string                       `json:"version,omitempty"`
	ContractSHA256           string                       `json:"contract_sha256,omitempty"`
	Capabilities             *capabilityManifest          `json:"capabilities,omitempty"`
	Checks                   []mail.Check                 `json:"checks,omitempty"`
	Timings                  []mail.DiagnosticTiming      `json:"timings,omitempty"`
	Accounts                 *[]mail.Account              `json:"accounts,omitempty"`
	AccountChange            *accountChangeResult         `json:"account_change,omitempty"`
	ProviderDiscovery        *providerDiscoveryResult     `json:"provider_discovery,omitempty"`
	Vault                    *linuxVaultResult            `json:"vault,omitempty"`
	Complete                 *bool                        `json:"complete,omitempty"`
	IdentityCoverageComplete *bool                        `json:"identity_coverage_complete,omitempty"`
	Mailboxes                *[]mail.Mailbox              `json:"mailboxes,omitempty"`
	Mailbox                  *mail.Mailbox                `json:"mailbox,omitempty"`
	Page                     any                          `json:"page,omitempty"` // encoded in place; outputPageType publishes its shape
	Message                  *mail.Message                `json:"message,omitempty"`
	MessageState             *mail.MessageSummary         `json:"message_state,omitempty"`
	MailboxEffect            *mail.MailboxEffect          `json:"mailbox_effect,omitempty"`
	State                    *mail.MessageState           `json:"state,omitempty"`
	Thread                   *mail.MessageThread          `json:"thread,omitempty"`
	RawSource                *string                      `json:"raw_source,omitempty"`
	Attachments              *[]mail.Attachment           `json:"attachments,omitempty"`
	Projection               *projectionInfo              `json:"projection,omitempty"`
	ContentExport            *mail.ContentExport          `json:"content_export,omitempty"`
	ContentSource            string                       `json:"content_source,omitempty"`
	ContentComplete          *bool                        `json:"content_complete,omitempty"`
	MissingParts             *[]string                    `json:"missing_parts,omitempty"`
	SavedAttachment          *mail.SavedAttachment        `json:"saved_attachment,omitempty"`
	Draft                    *mail.Draft                  `json:"draft,omitempty"`
	DraftPreview             *draftPreview                `json:"draft_preview,omitempty"`
	Signature                *mail.Signature              `json:"signature,omitempty"`
	Signatures               *[]mail.Signature            `json:"signatures,omitempty"`
	DraftHandoff             *draftHandoffResult          `json:"draft_handoff,omitempty"`
	HandoffReconcile         *mail.HandoffReconcileResult `json:"handoff_reconcile,omitempty"`
	Drafts                   *[]draftListEntry            `json:"drafts,omitempty"`
	PruneResult              *mail.PruneDraftsResult      `json:"prune,omitempty"`
	SavedDraft               *mail.SavedDraft             `json:"saved_draft,omitempty"`
	SendResult               *mail.SendResult             `json:"send_result,omitempty"`
	SendReceipt              *mail.SendReceipt            `json:"send_receipt,omitempty"`
	SendSetup                *sendSetupResult             `json:"send_setup,omitempty"`
	PartialEffects           []sendSetupPartialEffect     `json:"partial_effects,omitempty"`
	DeleteResult             *mail.DeleteResult           `json:"delete_result,omitempty"`
	SyncResult               *mail.SyncResult             `json:"sync_result,omitempty"`
	SyncCheck                *mail.SyncCheckResult        `json:"sync_check,omitempty"`
	RestoreBegin             *restoreBeginResult          `json:"restore_begin,omitempty"`
	NewMessages              *mail.NewMessagesResult      `json:"new_messages,omitempty"`
	BatchResult              *mail.BatchResult            `json:"batch_result,omitempty"`
	StoreProfile             *mail.StoreProfile           `json:"store_profile,omitempty"`
	Finalization             *finalizationData            `json:"finalization,omitempty"`
	UpdateResult             *updateResult                `json:"update_result,omitempty"`
	RequiredBytes            *int64                       `json:"required_bytes,omitempty"`
	LimitBytes               *int64                       `json:"limit_bytes,omitempty"`
	Measured                 string                       `json:"measured,omitempty"`
	serialization            *serializedProjection        `json:"-"`
	draftMutationCompleted   bool                         `json:"-"`
	sendObservationOnly      bool                         `json:"-"` // drafts reconcile --observe-only: routing stays read-only
	draftRef                 string                       `json:"-"`
	searchRecoveryArgs       []string                     `json:"-"`
	enrichmentMissing        int                          `json:"-"` // page rows without their requested enrichment
	readRecoveryArgs         []string                     `json:"-"`
	draftListRecovery        *mail.RecoveryGuidance       `json:"-"`
	listRecovery             *mail.RecoveryGuidance       `json:"-"`
}

type errorData struct {
	Code                  string                          `json:"code"`
	Message               string                          `json:"message"`
	Guidance              *mail.OperationGuidance         `json:"guidance"`
	Data                  *unknownSubcommandData          `json:"data,omitempty"`
	IMAPRejection         *transport.IMAPCommandRejection `json:"imap_rejection,omitempty"`
	ValidSubcommands      []string                        `json:"valid_subcommands,omitempty"`
	RequiredBytes         *int64                          `json:"required_bytes,omitempty"`
	Limit                 *transport.ResourceLimit        `json:"limit,omitempty"`
	ObservedAtLeast       *int64                          `json:"observed_at_least,omitempty"`
	DraftRevisionConflict *mail.DraftRevisionConflict     `json:"draft_revision_conflict,omitempty"`
	DraftEditor           *draftEditorEvidence            `json:"draft_editor,omitempty"`
	UnclaimedSpool        *mail.UnclaimedSpoolObservation `json:"unclaimed_spool,omitempty"`
	outputSize            *outputSizeEvidence             `json:"-"`
	environmentRepair     bool                            `json:"-"`
	callerCanceled        bool                            `json:"-"`
	retryAfterSeconds     int                             `json:"-"`
	// failingFlag is the flag a typed input error names as the one to change.
	failingFlag string `json:"-"`
}

type unknownSubcommandData struct {
	Requested string   `json:"requested"`
	Choices   []string `json:"choices"`
}

func newErrorData(command string, data responseData, err error) *errorData {
	return nativePlatformContract().newErrorData(command, data, err)
}

func (platform platformContract) newErrorData(command string, data responseData, err error) *errorData {
	code := errorCode(err)
	if code == transport.CodeIMAPResourceLimitExceeded {
		code = transport.ErrorCode(err)
	}
	guidance := platform.guidanceForResponse(command, data, err)
	if command == "send.setup" {
		guidance = sendSetupErrorGuidance(guidance, data, err)
	}
	if platform.isLinux() && guidance.EffectCertainty == mail.EffectNone {
		if instruction, found := linuxRepairInstructions[code]; found {
			guidance.Recovery.Instruction = instruction
		}
		if guidance.Retryability == mail.RetryObserveRequired && guidance.Recovery.Command == "" {
			if instruction := linuxPreflightCorrection(command, code); instruction != "" {
				guidance.Retryability, guidance.ReplayAllowed = mail.RetryUserInputRequired, false
				guidance.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryCorrect, Instruction: instruction}
			}
		}
	}
	if platform.isLinux() && code == "restore_quarantine" && guidance.Recovery.Command == "" {
		guidance.Retryability, guidance.ReplayAllowed = mail.RetryObserveRequired, false
		guidance.Recovery = platform.linuxRestoreRecovery()
	}
	if command == "update" {
		result := data.UpdateResult
		if result == nil || result.FailedPhase == "" {
			guidance.EffectCertainty = mail.EffectNone
		} else {
			certainty := mail.EffectUnknown
			if result.failureCertainty == string(mail.EffectComplete) {
				certainty = mail.EffectComplete
			}
			guidance = mail.OperationGuidance{
				Phase: mail.OperationPhaseExecution, EffectCertainty: certainty,
				Retryability: mail.RetryObserveRequired,
				Recovery: mail.RecoveryGuidance{
					Action: mail.RecoveryObserve, Command: "version", Args: []string{"--json"},
				},
			}
		}
	}
	var conflict *mail.DraftRevisionConflict
	if errors.As(err, &conflict) && conflict.Ref != "" {
		guidance.Recovery = draftInspectRecovery(conflict.Ref, true)
	}
	var editorEvidence *draftEditorEvidence
	if editor, ok := errors.AsType[*draftEditorError](err); ok {
		editorEvidence = &editor.evidence
		guidance.ReplayAllowed, guidance.Retryability = false, mail.RetryObserveRequired
		guidance.Recovery = draftInspectRecovery(editor.evidence.Ref, true)
		if !editor.updateAttempted {
			guidance.Phase, guidance.EffectCertainty = mail.OperationPhaseExecution, mail.EffectNone
		}
	}
	var requiredBytes *int64
	var limit *transport.ResourceLimit
	var observedAtLeast *int64
	var resourceError *transport.TransportError
	if transport.IsResourceLimitExceeded(err) && errors.As(err, &resourceError) && resourceError.Limit != nil {
		limit = resourceError.Limit
		observedAtLeast = &resourceError.ObservedAtLeast
	}
	var budgetError interface{ RequiredBytes() int64 }
	if errorCode(err) == "search_budget_too_small" && errors.As(err, &budgetError) {
		value := budgetError.RequiredBytes()
		requiredBytes = &value
	}
	var outputSize *outputSizeEvidence
	if oversized, ok := errors.AsType[*outputTooLargeError](err); ok {
		evidence := oversized.sizeEvidence()
		outputSize = &evidence
	}
	var unclaimedSpool *mail.UnclaimedSpoolObservation
	if operation, ok := errors.AsType[*mail.OperationError](err); ok {
		unclaimedSpool = operation.UnclaimedSpool
	}
	var choices *unknownSubcommandData
	if rejected, ok := errors.AsType[*choicesError](err); ok {
		choices = &unknownSubcommandData{Requested: rejected.requested, Choices: rejected.choices}
	}
	retryAfterSeconds := 0
	if limit, ok := errors.AsType[*updateRateLimit](err); ok {
		retryAfterSeconds = limit.RetryAfterSeconds()
	}
	failingFlag := ""
	if flagged, ok := errors.AsType[interface {
		FailingFlag() string
		error
	}](err); ok {
		failingFlag = flagged.FailingFlag()
	}
	imapRejection, _ := transport.TaggedIMAPRejection(err)
	return &errorData{
		Code: code, Message: publicFailureMessage(err), Guidance: &guidance, IMAPRejection: imapRejection, Data: choices,
		RequiredBytes: requiredBytes, DraftRevisionConflict: conflict, DraftEditor: editorEvidence,
		Limit: limit, ObservedAtLeast: observedAtLeast, UnclaimedSpool: unclaimedSpool,
		outputSize: outputSize, environmentRepair: errors.Is(err, fs.ErrPermission) || transport.IsConfigurationFailure(err), callerCanceled: errors.Is(err, context.Canceled),
		retryAfterSeconds: retryAfterSeconds, failingFlag: failingFlag,
	}
}

func (platform platformContract) linuxRestoreRecovery() mail.RecoveryGuidance {
	command := "accounts.list"
	if platform.mirror {
		command = "doctor"
	}
	return mail.RecoveryGuidance{Action: mail.RecoveryInspect, Command: command, Args: []string{"--json"},
		Instruction: "Inspect the local restore and preserve historical operation evidence before repeating a write."}
}

func draftInspectRecovery(ref string, includeFullView bool) mail.RecoveryGuidance {
	args := []string{"--ref", ref}
	if includeFullView {
		args = append(args, "--view", outputViewFull)
	}
	args = append(args, "--json")
	return mail.RecoveryGuidance{Action: mail.RecoveryInspect, Command: "drafts.inspect", Args: args}
}

func (platform platformContract) guidanceForResponse(command string, data responseData, err error) mail.OperationGuidance {
	if guidance, ok := platform.linuxAccountOperationGuidance(command, errorCode(err)); ok {
		return guidance
	}
	guidance := mail.GuidanceForError(command, err)
	if data.ContentExport != nil {
		guidance.Phase, guidance.EffectCertainty = mail.OperationPhaseExecution, mail.EffectComplete
		guidance.Retryability, guidance.ReplayAllowed = mail.RetryObserveRequired, false
		guidance.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryObserve, Instruction: "The export is complete. Verify data.content_export.path, size and SHA-256; do not replay the export."}
	}
	if interactive, ok := errors.AsType[*draftInteractiveRequiredError](err); ok {
		guidance = mail.OperationGuidance{
			Phase: mail.OperationPhaseValidation, EffectCertainty: mail.EffectNone,
			Retryability: mail.RetryUserInputRequired, ReplayAllowed: false,
			Recovery: mail.RecoveryGuidance{
				Action: mail.RecoveryCorrect, Command: "drafts.update",
				Args:        []string{"--ref", interactive.ref, "--expected-revision", interactive.revision, "--input", "-", "--json"},
				Instruction: "Review the local draft with drafts inspect/preview, then supply only the authorized changes as JSON on stdin. A changed revision requires renewed review.",
			},
		}
	}
	if data.listRecovery != nil && (errorCode(err) == "output_too_large" || errorCode(err) == "invalid_cursor") {
		guidance.Recovery = *data.listRecovery
	}
	if command == "drafts.list" && errorCode(err) == "output_too_large" && data.draftListRecovery != nil {
		guidance.Recovery = *data.draftListRecovery
	}
	if (command == "messages.search" || command == "messages.filter") && errorCode(err) == "search_budget_too_small" {
		if len(data.searchRecoveryArgs) > 0 {
			guidance.Recovery.Command = command
			guidance.Recovery.Args = data.searchRecoveryArgs
		} else {
			guidance.Retryability = mail.RetryTerminal
			guidance.Recovery = mail.RecoveryGuidance{
				Action:      mail.RecoveryInspect,
				Instruction: "No valid scan-budget increase within the 8 GiB maximum is available. Narrow the query or inspect the source before starting a new search; do not repeat this page unchanged.",
			}
		}
	}
	if command == "drafts.send" {
		var operation *mail.OperationError
		if errors.As(err, &operation) && operation.DraftRef != "" && operation.UnclaimedSpool != nil {
			guidance = mail.OperationGuidance{
				Phase: mail.OperationPhaseExecution, EffectCertainty: mail.EffectNone,
				Retryability: mail.RetryUserInputRequired, ReplayAllowed: false,
				Recovery: draftInspectRecovery(operation.DraftRef, false),
			}
			guidance.Recovery.Instruction = "SMTP was not contacted. Inspect this draft and confirm that no send claim remains. Remove only the reported path after confirming the draft lock is free and its current type, owner UID, and mode still match this observation. If it is a symlink, unlink only the link and never its target; then retry the send explicitly."
		}
	}
	if command == "drafts.send" && transport.IsSMTPSourceInvalid(err) && data.draftRef != "" {
		guidance.Recovery = draftInspectRecovery(data.draftRef, false)
	}
	if data.draftMutationCompleted && errorCode(err) == "output_too_large" {
		guidance.Phase, guidance.EffectCertainty = mail.OperationPhaseExecution, mail.EffectComplete
		guidance.Retryability, guidance.ReplayAllowed = mail.RetryObserveRequired, false
		guidance.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryObserve}
		if data.Draft != nil && data.Draft.Ref != "" {
			guidance.Recovery = draftInspectRecovery(data.Draft.Ref, true)
		}
	}
	if errorCode(err) == "draft_busy" {
		var operation *mail.OperationError
		if errors.As(err, &operation) && operation.DraftRef != "" {
			guidance.Recovery = draftInspectRecovery(operation.DraftRef, false)
		}
	}
	if errorCode(err) == "account_binding_stale" && guidance.Phase != mail.OperationPhaseRead {
		guidance.Recovery = mail.RecoveryGuidance{
			Action: mail.RecoveryObserve, Command: "accounts.list", Args: []string{"--json"},
		}
	}
	if result := data.DraftHandoff; handoffNeedsReconciliation(result, err) {
		guidance.Phase = mail.OperationPhaseExecution
		guidance.EffectCertainty = mail.EffectUnknown
		guidance.Retryability = mail.RetryObserveRequired
		guidance.ReplayAllowed = false
		guidance.Recovery = mail.RecoveryGuidance{
			Action: mail.RecoveryReconcile, Command: "drafts.handoff-reconcile",
			Args:        []string{"--ref", result.DraftRef, "--attempt", result.AttemptID, "--confirm", "--json"},
			OperationID: result.AttemptID,
			Instruction: "Inspect Mail.app first, then reconcile this exact attempt with --outcome opened or --outcome failed. Never guess the observed outcome or replay the handoff.",
		}
	}
	if result := data.SendResult; result != nil && result.AttemptID != "" {
		guidance.Recovery.Action, guidance.Recovery.OperationID = mail.RecoveryReconcile, result.AttemptID
		if result.DraftRef != "" {
			guidance.Recovery.Command = "drafts.reconcile"
			guidance.Recovery.Args = []string{"--ref", result.DraftRef, "--json"}
			if data.sendObservationOnly {
				// The caller asked to observe only; recovery stays read-only.
				guidance.Recovery.Args = []string{"--ref", result.DraftRef, "--observe-only", "--json"}
			}
		}
		guidance.ReplayAllowed, guidance.Retryability = false, mail.RetryObserveRequired
		switch result.Outcome {
		case mail.SendOutcomeMirrorPending:
			guidance.Phase, guidance.EffectCertainty = mail.OperationPhaseMirror, mail.EffectPartial
		case mail.SendOutcomeSent, mail.SendOutcomeObserved:
			guidance.Phase, guidance.EffectCertainty, guidance.Recovery.Action = mail.OperationPhaseCleanup, mail.EffectComplete, mail.RecoveryInspect
			if result.DraftRef != "" {
				guidance.Recovery = draftInspectRecovery(result.DraftRef, false)
				guidance.Recovery.OperationID = result.AttemptID
			}
		default:
			guidance.Phase = mail.OperationPhaseSubmission
			if result.SubmissionAccepted || result.AcceptedByMail {
				guidance.EffectCertainty = mail.EffectPartial
			} else {
				guidance.EffectCertainty = mail.EffectUnknown
			}
		}
	}
	if message := data.Message; message != nil && message.Hydration != nil && guidance.EffectCertainty == mail.EffectNone {
		guidance.Phase, guidance.EffectCertainty = mail.OperationPhaseHydration, mail.EffectNone
		if message.Summary.Ref != "" && (guidance.Recovery.Action == mail.RecoveryRetry || guidance.Recovery.Action == mail.RecoveryCorrect) &&
			(command == "messages.get" || command == "drafts.open") {
			guidance.Recovery.Command = command
			guidance.Recovery.Args = []string{"--ref", message.Summary.Ref, "--json"}
			if len(data.readRecoveryArgs) > 0 {
				guidance.Recovery.Args = append([]string(nil), data.readRecoveryArgs...)
			}
		}
	}
	return guidance
}

func (platform platformContract) linuxAccountOperationGuidance(command, code string) (mail.OperationGuidance, bool) {
	if !platform.isLinux() {
		return mail.OperationGuidance{}, false
	}
	result := mail.OperationGuidance{Phase: mail.OperationPhaseValidation, EffectCertainty: mail.EffectNone,
		Retryability: mail.RetryUserInputRequired, Recovery: mail.RecoveryGuidance{Action: mail.RecoveryCorrect}}
	switch code {
	case accountLimitReachedCode:
		result.Retryability = mail.RetryTerminal
		result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryInspect, Command: "accounts.list", Args: []string{"--json"},
			Instruction: "Ask the user whether to reconfigure a disabled profile with accounts setup --account; a new profile does not fit the catalog."}
		return result, true
	case linuxVaultSelectionRequiredCode:
		result.Recovery.Instruction = "Ask the user to make Secret Service available or explicitly choose the encrypted vault. For unattended setup, use accounts setup --credential-store vault after approval."
		return result, true
	case "oauth_registration_unavailable":
		result.Recovery.Instruction = "Configure the provider's qualified public client in oauth-registrations.json or use a build with that registration."
		return result, true
	case "oauth_reauthorization_required":
		result.Phase = mail.OperationPhaseRead
		result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryCorrect, Command: "accounts.authorize",
			Instruction: "Authorize the account again before attempting another exchange."}
		return result, true
	case "oauth_refresh_uncertain":
		// Read commands repeat safely; a mutation may have taken effect on an
		// earlier connection, so it keeps the generic guidance.
		switch command {
		case "doctor", "sync", "messages.new", "messages.list", "messages.get", "messages.raw", "messages.state", "messages.effect", "drafts.open", "attachments.list":
			result.Phase, result.Retryability, result.ReplayAllowed = mail.OperationPhaseRead, mail.RetrySafe, true
			result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryRetry,
				Instruction: "Retry; the next attempt repeats the exchange with the saved grant. Authorize again only if the provider then rejects the grant."}
			return result, true
		default:
			return mail.OperationGuidance{}, false
		}
	case "oauth_denied", "oauth_authorization_expired", "oauth_invalid_binding", "oauth_provider_unavailable":
		result.Recovery.Instruction = "Check the provider and account settings before starting a new authorization."
		return result, true
	case "oauth_refresh_busy":
		result.Phase, result.Retryability, result.ReplayAllowed = mail.OperationPhaseRead, mail.RetrySafe, true
		result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryRetry, Instruction: "Wait for the credential refresh owner to finish, then retry."}
		return result, true
	case "oauth_refresh_unsent":
		switch command {
		case "doctor", "sync", "messages.new", "messages.list", "messages.get", "messages.raw", "messages.state", "messages.effect", "drafts.open", "attachments.list":
			result.Phase, result.Retryability, result.ReplayAllowed = mail.OperationPhaseRead, mail.RetrySafe, true
			result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryRetry, Instruction: "Restore connectivity and retry the saved OAuth grant."}
			return result, true
		default:
			return mail.OperationGuidance{}, false
		}
	case "account_publication_unknown", "account_credential_publication_unknown", "account_credential_retirement_pending":
		result.Phase, result.EffectCertainty, result.Retryability = mail.OperationPhaseMutation, mail.EffectUnknown, mail.RetryObserveRequired
		result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryObserve, Command: "accounts.list", Args: []string{"--json"},
			Instruction: "Inspect the saved account and revision before attempting another configuration change."}
		if code == "account_credential_retirement_pending" {
			result.Phase, result.EffectCertainty = mail.OperationPhaseCleanup, mail.EffectPartial
			result.Recovery.Instruction = "Inspect the saved account and pending revisions. Retry only the selected retirement with accounts setup --retire-credentials."
		}
	case "account_binding_changed":
		result.Recovery = mail.RecoveryGuidance{Action: mail.RecoveryInspect, Command: "accounts.list", Args: []string{"--json"},
			Instruction: "Read the account revision again before repeating the requested change."}
	case "account_credential_missing", "account_credential_unlock_required", "account_credential_store_unavailable":
		result.Recovery.Instruction = "Supply the credential or unlock the saved backend before retrying."
	case "vault_keyring_unavailable":
		result.Recovery.Instruction = "Use a private Linux login session for session scope, or unlock the vault through its terminal passphrase or service identity."
	case "account_probe_failed":
		result.Phase = mail.OperationPhaseRead
		result.Recovery.Instruction = "Use the separate IMAP and SMTP readiness results to correct the endpoints or credentials."
	case linuxPrivatePathUnsafeCode:
		result.Recovery.Instruction = "Correct the reported directory's ownership or unintended write access, or configure a private XDG base outside that directory tree."
		return result, true
	case "account_configuration_failed":
		result.Recovery.Instruction = "Check the account configuration directory and its ownership before retrying."
	default:
		return mail.OperationGuidance{}, false
	}
	if command != "accounts.list" && command != "accounts.setup" && command != "accounts.authorize" && command != "accounts.remove" &&
		command != "send.setup" && command != "vault.unlock" && command != "vault.lock" && command != "vault.generate-service-key" {
		return mail.OperationGuidance{}, false
	}
	return result, true
}

func handoffNeedsReconciliation(result *draftHandoffResult, err error) bool {
	if result == nil || result.AttemptID == "" || !result.DispatchStarted {
		return false
	}
	if result.Outcome == draftHandoffUnknown || result.SnapshotsRetained {
		return true
	}
	if cleanupErr, ok := errors.AsType[*mail.OperationError](err); ok {
		return cleanupErr.ErrorCode() == "handoff_attachment_cleanup_failed" || cleanupErr.ErrorCode() == "handoff_claim_cleanup_failed"
	}
	return false
}

const (
	initializationFailureCode = "initialization_failed"
	finalizationFailureCode   = "finalization_failed"
	serializationFailureCode  = "serialization_failed"
)

type finalizationData struct {
	State string     `json:"state"`
	Error *errorData `json:"error"`
}

// withPhaseNotices lets slow network phases name themselves on stderr, but
// only when stderr is an interactive terminal; agents and pipes see no change.
func withPhaseNotices(ctx context.Context, stderr io.Writer, terminal bool) context.Context {
	if !terminal {
		return ctx
	}
	return transport.WithPhaseNotifier(ctx, transport.NewPhaseNotifier(stderr, transport.PhaseNoticeDelay))
}

func Run(
	ctx context.Context,
	mailService *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	args, jsonOutput := NormalizeGlobalJSON(expandDottedCommand(args))
	ctx = withPhaseNotices(ctx, stderr, writerIsTerminal(stderr))
	trackedStdout := &errorTrackingWriter{writer: stdout}
	trackedStderr := &errorTrackingWriter{writer: stderr}
	stdout = trackedStdout
	stderr = trackedStderr

	if contract, _ := commandContractForArgs(args); contract != nil && !commandAvailable(*contract) {
		return failUnavailableCommand(contract.ID, jsonOutput, stdout, stderr)
	}

	invocationStoreProfileSource = mailService
	defer func() { invocationStoreProfileSource = nil }()

	code := 0
	if len(args) == 0 {
		if jsonOutput {
			if WriteFailureEnvelope(stdout, "", "invalid_argument", "command is required") != 0 {
				return 1
			}
			code = 2
		} else {
			writeHelp(stdout)
		}
	} else if !jsonOutput {
		code = runCommand(ctx, mailService, args, stdout, stderr)
	} else {
		code = runJSONCommand(ctx, mailService, args, stdout, stderr)
	}
	// The store opens on first use, so its profile is known only after the
	// command read it; a command that never touched the store warns about nothing.
	if profile := invocationStoreProfile(); !jsonOutput && profile != nil && profile.Unverified() {
		writeFormat(
			stderr,
			"warning: %s: Mail store profile %s/%s differs from verified %s/%s; reads proceed on verified schema capabilities\n",
			mail.StoreProfileUnverifiedCode, profile.MinorVersion, profile.FrameworkVersion,
			profile.SupportedMinorVersion, profile.SupportedFrameworkVersion,
		)
	}
	if trackedStdout.err != nil || trackedStderr.err != nil {
		return 1
	}
	return code
}

// JSONOutputRequested reports whether args request the global JSON output mode.
func JSONOutputRequested(args []string) bool {
	_, requested := NormalizeGlobalJSON(args)
	return requested
}

// InitializationErrorCode returns a typed startup code or the startup fallback.
func InitializationErrorCode(err error) string {
	code := errorCode(err)
	if code == "operation_failed" {
		return initializationFailureCode
	}
	return code
}

// FinalizeJSON writes one command envelope after merging any resource teardown failure.
func FinalizeJSON(writer io.Writer, args []string, payload []byte, code int, cleanupErr error) int {
	normalized, _ := NormalizeGlobalJSON(args)
	command := AttemptedCommand(normalized)
	if helpInvocation(normalized) {
		if writeEnvelopeBytes(writer, payload) != 0 {
			return 1
		}
		return code
	}
	if cleanupErr == nil {
		if !isSingleEncodedEnvelope(payload) {
			WriteFailureEnvelope(writer, command, serializationFailureCode, "invalid JSON")
			return 1
		}
		if writeEnvelopeBytes(writer, payload) != 0 {
			return 1
		}
		return code
	}
	// Only a teardown failure rewrites the envelope, so only it decodes one.
	var value envelope
	if err := json.Unmarshal(payload, &value); err != nil || value.SchemaVersion <= 0 {
		WriteFailureEnvelope(writer, command, finalizationFailureCode, "JSON cleanup: "+cleanupErr.Error())
		return 1
	}
	failureErr := &commandError{code: finalizationFailureCode, message: "close Mail: " + cleanupErr.Error()}
	failure := newErrorData(command, value.Data, failureErr)
	value.Data.Finalization = &finalizationData{State: "failed", Error: failure}
	if value.OK || value.Error == nil {
		value.OK = false
		value.Error = failure
	}
	finalized, err := marshalFinalizedEnvelope(payload, value)
	if err != nil {
		WriteFailureEnvelope(writer, command, serializationFailureCode, err.Error())
		return 1
	}
	if writeEnvelopeBytes(writer, finalized) != 0 {
		return 1
	}
	if code == 0 || code == 3 {
		return 1
	}
	return code
}

// isSingleEncodedEnvelope recognizes the one envelope marshalEnvelope writes
// without decoding it: a positive schema version opens the object, the object
// closes at the only newline, and the encoder escapes every newline inside
// strings, so concatenated or truncated output fails the check.
func isSingleEncodedEnvelope(payload []byte) bool {
	const prefix = `{"schema_version":`
	if !bytes.HasPrefix(payload, []byte(prefix)) || !bytes.HasSuffix(payload, []byte("}\n")) {
		return false
	}
	if version := payload[len(prefix)]; version < '1' || version > '9' {
		return false
	}
	return bytes.IndexByte(payload, '\n') == len(payload)-1
}

func marshalFinalizedEnvelope(payload []byte, value envelope) ([]byte, error) {
	var retained struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(payload, &retained); err != nil {
		return nil, err
	}
	if retained.Data == nil {
		retained.Data = make(map[string]json.RawMessage)
	}
	finalization, err := marshalCLIJSON(value.Data.Finalization)
	if err != nil {
		return nil, err
	}
	retained.Data["finalization"] = finalization
	value.Next = envelopeNextAction(value)
	encoded, err := marshalCLIJSON(struct {
		*envelope
		Data map[string]json.RawMessage `json:"data"`
	}{envelope: &value, Data: retained.Data})
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func RequiresMailService(args []string) bool {
	args, _ = NormalizeGlobalJSON(args)
	if len(args) == 0 || helpOnly(args[1:]) {
		return false
	}
	contract, commandArgs := commandContractForArgs(args)
	return contract != nil && commandAvailable(*contract) && !helpOnly(commandArgs) && commandRequiresMailService(*contract, commandArgs)
}

func RequiresSignalContext(args []string) bool {
	args, _ = NormalizeGlobalJSON(args)
	if len(args) == 0 || helpOnly(args[1:]) {
		return false
	}
	contract, commandArgs := commandContractForArgs(args)
	if contract == nil || !commandAvailable(*contract) || helpOnly(commandArgs) {
		return false
	}
	return commandNeedsSignalFor(*contract) || commandRequiresMailService(*contract, commandArgs)
}

func RequiresMainThread(args []string) bool {
	args, _ = NormalizeGlobalJSON(args)
	if len(args) == 0 || helpOnly(args[1:]) {
		return false
	}
	contract, commandArgs := commandContractForArgs(args)
	return contract != nil && commandAvailable(*contract) && !helpOnly(commandArgs) && commandNeedsMainThreadFor(*contract)
}

func draftReconcileCommandRequired(args []string) bool {
	if len(args) == 0 || helpOnly(args) {
		return false
	}
	ref, found := draftRefArgument(args)
	if !found || ref == "" {
		return true
	}
	return mail.DraftReconcileRequiresMailStore(ref)
}

func draftRefArgument(args []string) (string, bool) {
	flags := newFlagSet("drafts reconcile", io.Discard)
	ref := flags.String("ref", "", "draft ref")
	flags.Bool("json", false, "emit JSON")
	normalized, state := normalizeReferenceArguments(flags, args)
	if err := flags.Parse(normalized); err != nil {
		return "", false
	}
	if err := referenceArgumentError(flags, state); err != nil {
		return "", false
	}
	return *ref, true
}

func runJSONCommand(
	ctx context.Context,
	mailService *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if errorCode, message, command, validSubcommands, requested := jsonSubcommandFailure(args); errorCode != "" {
		var details *unknownSubcommandData
		if requested != "" {
			details = &unknownSubcommandData{Requested: requested, Choices: validSubcommands}
		}
		if writeFailureEnvelope(stdout, command, errorCode, message, validSubcommands, details) != 0 {
			return 1
		}
		return 2
	}
	commandOutput := countingWriter{writer: stdout}
	commandError := commandDiagnosticBuffer{processOutput: stderr}
	code := runCommand(ctx, mailService, args, &commandOutput, &commandError)
	if code == 0 || commandOutput.written > 0 {
		if _, err := io.Copy(stderr, &commandError); err != nil {
			return 1
		}
		return code
	}
	message := firstOutputLine(commandError.String())
	if message == "" {
		message = "command failed"
	}
	// Classify error by exit code: code 2 = usage error, code 1 = runtime error.
	errorCode := "operation_failed"
	if code == 2 {
		errorCode = "invalid_argument"
	}
	if strings.HasPrefix(message, "unknown command ") && len(args) > 0 {
		choices := topLevelCommandChoices()
		if writeFailureEnvelope(stdout, AttemptedCommand(args), "unknown_command", message, choices,
			&unknownSubcommandData{Requested: args[0], Choices: choices}) != 0 {
			return 1
		}
		return code
	}
	if strings.Contains(message, "unknown command") ||
		(strings.HasPrefix(message, "unknown ") && strings.Contains(message, " command ")) {
		errorCode = "unknown_command"
	}
	if WriteFailureEnvelope(stdout, AttemptedCommand(args), errorCode, message) != 0 {
		return 1
	}
	return code
}

func jsonSubcommandFailure(args []string) (string, string, string, []string, string) {
	if len(args) == 0 {
		return "", "", "", nil, ""
	}
	validSubcommands := commandFamilyChoices(args[0])
	if len(validSubcommands) == 0 {
		return "", "", "", nil, ""
	}
	if len(args) == 1 || args[1] == "--json" {
		return "invalid_argument", args[0] + " requires a subcommand", args[0], validSubcommands, ""
	}
	if isHelpArgument(args[1]) {
		return "", "", "", nil, ""
	}
	if slices.Contains(validSubcommands, args[1]) {
		return "", "", "", nil, ""
	}
	return "unknown_command", fmt.Sprintf("unknown %s command %q", args[0], args[1]),
		args[0], validSubcommands, args[1]
}

type countingWriter struct {
	writer  io.Writer
	written int64
}

type errorTrackingWriter struct {
	writer io.Writer
	err    error
}

func (w *errorTrackingWriter) Write(payload []byte) (int, error) {
	written, err := w.writer.Write(payload)
	if err == nil && written != len(payload) {
		err = io.ErrShortWrite
	}
	if err != nil && w.err == nil {
		w.err = err
	}
	return written, err
}

func (w *errorTrackingWriter) WriteString(value string) (int, error) {
	written, err := io.WriteString(w.writer, value)
	if err == nil && written != len(value) {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.recordWriteError(err)
	}
	return written, err
}

func (w *errorTrackingWriter) recordWriteError(err error) {
	if w.err == nil {
		w.err = err
	}
}

func writeRaw(writer io.Writer, values ...any) {
	if _, err := fmt.Fprint(writer, values...); err != nil {
		recordWriteError(writer, err)
	}
}

func writeLine(writer io.Writer, values ...any) {
	if _, err := fmt.Fprintln(writer, values...); err != nil {
		recordWriteError(writer, err)
	}
}

func writeFormat(writer io.Writer, format string, values ...any) {
	if _, err := fmt.Fprintf(writer, format, values...); err != nil {
		recordWriteError(writer, err)
	}
}

func recordWriteError(writer io.Writer, err error) {
	if recorder, ok := writer.(interface{ recordWriteError(error) }); ok {
		recorder.recordWriteError(err)
	}
}

func (w *countingWriter) Write(payload []byte) (int, error) {
	written, err := w.writer.Write(payload)
	w.written += int64(written)
	return written, err
}

func (w *countingWriter) WriteString(value string) (int, error) {
	written, err := io.WriteString(w.writer, value)
	w.written += int64(written)
	return written, err
}

type commandRunner func(context.Context, *mail.Service, []string, io.Writer, io.Writer) int

// invocationStoreProfileSource is the service of the running invocation. It is
// set once by Run before dispatch and cleared on return; the CLI is a
// single-shot process and tests invoke Run serially, so no command can observe
// another invocation's profile.
var invocationStoreProfileSource *mail.Service

// invocationStoreProfile returns the profile of the store this invocation has
// opened so far, or nil before the first store use. Envelopes are written after
// the command's store reads, so they carry the profile of every store they used.
func invocationStoreProfile() *mail.StoreProfile {
	if invocationStoreProfileSource == nil {
		return nil
	}
	profile, known := invocationStoreProfileSource.StoreProfile()
	if !known {
		return nil
	}
	return &profile
}

func runCommand(
	ctx context.Context,
	mailService *mail.Service,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
) int {
	if len(args) == 0 || isHelpArgument(args[0]) {
		writeHelp(stdout)
		return 0
	}
	if args[0] == "--version" {
		args = append([]string(nil), args...)
		args[0] = "version"
	}
	if family := commandFamilyContract(args[0]); family != nil {
		return family.familyHandler(ctx, mailService, args[1:], stdout, stderr)
	}
	contract, commandArgs := commandContractForArgs(args)
	if contract != nil {
		return contract.handler(ctx, mailService, commandArgs, stdout, stderr)
	}
	if len(commandFamilyChoices(args[0])) > 0 {
		return runCommandFamily(ctx, mailService, args[0], args[1:], stdout, stderr, nil)
	}
	writeFormat(stderr, "unknown command %q\nRun 'mailcli help' to list available commands.\n", args[0])
	return 2
}

func runCommandFamily(
	ctx context.Context,
	service *mail.Service,
	family string,
	args []string,
	stdout io.Writer,
	stderr io.Writer,
	handlerOverride commandRunner,
) int {
	choices := commandFamilyChoices(family)
	if len(choices) == 0 {
		writeFormat(stderr, "unknown command %q\nRun 'mailcli help' to list available commands.\n", family)
		return 2
	}
	if len(args) == 0 {
		if commandFamilyShowsHelpWhenEmpty(family) {
			writeCommandFamilyUsage(stdout, family, choices)
			return 0
		}
		writeCommandFamilyUsage(stderr, family, choices)
		return 2
	}
	if isHelpArgument(args[0]) {
		writeCommandFamilyUsage(stdout, family, choices)
		return 0
	}
	contract := commandContractForFamily(family, args[0])
	if contract == nil {
		writeFormat(stderr, "unknown %s command %q\n", family, args[0])
		return 2
	}
	if !commandAvailable(*contract) {
		return failUnavailableCommand(contract.ID, JSONOutputRequested(args[1:]), stdout, stderr)
	}
	handler := contract.handler
	if handlerOverride != nil {
		handler = handlerOverride
	}
	return handler(ctx, service, args[1:], stdout, stderr)
}

func failUnavailableCommand(command string, jsonOutput bool, stdout, stderr io.Writer) int {
	message := nativePlatformContract().unavailableCommandMessage(command)
	return failCommand(command, jsonOutput, &commandError{code: "unsupported_platform", message: message}, stdout, stderr)
}

func (platform platformContract) unavailableCommandMessage(command string) string {
	name := "mailcli " + strings.ReplaceAll(command, ".", " ")
	const hint = " Run mailcli capabilities for supported commands."
	if platform.isLinux() {
		return name + " is unavailable on Linux in this build." + hint
	}
	return name + " requires a Linux build." + hint
}

func writeCommandFamilyUsage(writer io.Writer, family string, choices []string) {
	nativePlatformContract().writeCommandFamilyUsage(writer, family, choices)
}

func (platform platformContract) writeCommandFamilyUsage(writer io.Writer, family string, choices []string) {
	if family == "send" {
		if platform.isLinux() {
			writeFormat(writer, "Usage:\n  mailcli send %s --from <email> [--account <ref>] [--credential-fd <fd>] [--unlock-fd <fd>] [--remove] [--json]\n", strings.Join(choices, "|"))
			return
		}
		writeFormat(
			writer,
			"Usage:\n  mailcli send %s --from <email> [--account <ref>] [--credential-account <email>] [--smtp-host <host> --smtp-port <port>] [--imap-host <host> --imap-port <port>] [--remove] [--json]\n\n%s\n",
			strings.Join(choices, "|"),
			transport.ProviderSupportDescription(),
		)
		return
	}
	choiceText := strings.Join(choices, "|")
	if len(choices) > 1 {
		choiceText = "<" + choiceText + ">"
	}
	writeFormat(writer, "Usage:\n  mailcli %s %s [options]\n", family, choiceText)
}

func runCapabilitiesCommand(_ context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runCapabilities(args, stdout, stderr)
}

func runSendCommandFamily(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runCommandFamily(ctx, service, "send", args, stdout, stderr, nil)
}

func runVaultCommandFamily(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runCommandFamily(ctx, service, "vault", args, stdout, stderr, nil)
}

func runVersionCommand(_ context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runVersion(args, stdout, stderr)
}

func runUpdateCommand(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runUpdate(ctx, args, stdout, stderr)
}

func runDraftInspectCommand(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runDraftInspect(ctx, service, args, stdout, stderr)
}

func runDraftPreviewCommand(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runDraftPreview(ctx, service, args, stdout, stderr)
}

func runAttachmentsSaveCommand(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runAttachmentsSave(ctx, service, args, stdout, stderr)
}

func runMessageMove(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runMessageTransfer(ctx, service, false, args, stdout, stderr)
}

func runMessageCopy(ctx context.Context, service *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runMessageTransfer(ctx, service, true, args, stdout, stderr)
}

// NormalizeGlobalJSON collects global --json flags into one: directly after
// the command words of a published command (before any -- delimiter),
// otherwise at the command tail.
func NormalizeGlobalJSON(args []string) ([]string, bool) {
	if normalized, requested, handled := normalizeCommandGlobalJSON(args); handled {
		return normalized, requested
	}
	requested := false
	normalized := make([]string, 0, len(args)+1)
	for index, argument := range args {
		switch argument {
		case "--json":
			requested = true
			if index == 0 || !strings.HasPrefix(args[index-1], "-") {
				continue
			}
		}
		normalized = append(normalized, argument)
	}
	if !requested {
		return args, false
	}
	if len(normalized) == 0 {
		return nil, true
	}
	if len(normalized) < len(args) || normalized[len(normalized)-1] != "--json" {
		normalized = append(normalized, "--json")
	}
	return normalized, true
}

func normalizeCommandGlobalJSON(args []string) ([]string, bool, bool) {
	contract, commandEnd, found := globalJSONCommandForArgs(args)
	if !found {
		return nil, false, false
	}
	flagArity := commandGlobalJSONFlagArity(contract)
	if flagArity == nil {
		return nil, false, false
	}
	beforeDelimiter, afterDelimiter, requested := separateCommandGlobalJSON(args, commandEnd, flagArity)
	if !requested {
		return args, false, true
	}
	// Directly after the command words, like ResolveOutputMode.
	commandWords := commandEnd
	for _, argument := range args[:commandEnd] {
		if argument == "--json" {
			commandWords--
		}
	}
	beforeDelimiter = slices.Insert(beforeDelimiter, commandWords, "--json")
	return append(beforeDelimiter, afterDelimiter...), true, true
}

func globalJSONCommandForArgs(args []string) (*commandContract, int, bool) {
	commandArgs := make([]string, 0, len(args))
	for _, argument := range args {
		if argument != "--json" {
			commandArgs = append(commandArgs, argument)
		}
	}
	contract, _ := commandContractForArgs(commandArgs)
	if contract == nil {
		return nil, 0, false
	}
	parts := strings.Split(contract.ID, ".")
	commandEnd := globalJSONCommandEnd(args, parts)
	return contract, commandEnd, commandEnd > 0
}

func globalJSONCommandEnd(args, parts []string) int {
	matched := 0
	for index, argument := range args {
		if argument == "--json" {
			continue
		}
		if argument == parts[matched] {
			matched++
			if matched == len(parts) {
				return index + 1
			}
		}
	}
	return 0
}

// Only IDs from commandContracts are admitted. The published maps are immutable.
var commandFlagArities sync.Map

func commandGlobalJSONFlagArity(contract *commandContract) map[string]bool {
	if cached, ok := commandFlagArities.Load(contract.ID); ok {
		return cached.(map[string]bool)
	}
	source, err := readCommandSchema(contract.ID)
	if err != nil {
		return nil
	}
	var schema struct {
		Flags []struct {
			Name       string `json:"name"`
			TakesValue bool   `json:"takes_value"`
		} `json:"flags"`
	}
	if err := json.Unmarshal(source, &schema); err != nil {
		return nil
	}
	flagArity := make(map[string]bool, len(schema.Flags))
	for _, option := range schema.Flags {
		flagArity[strings.TrimPrefix(option.Name, "--")] = option.TakesValue
	}
	commandFlagArities.Store(contract.ID, flagArity)
	return flagArity
}

func separateCommandGlobalJSON(args []string, commandEnd int, flagArity map[string]bool) ([]string, []string, bool) {
	beforeDelimiter := make([]string, 0, len(args)+1)
	afterDelimiter := make([]string, 0, 1)
	requested, parsingOptions := false, true
	for index := 0; index < len(args); index++ {
		argument := args[index]
		if index < commandEnd {
			if argument == "--json" {
				requested = true
				continue
			}
			beforeDelimiter = append(beforeDelimiter, argument)
			continue
		}
		if !parsingOptions {
			afterDelimiter = append(afterDelimiter, argument)
			continue
		}
		if argument == "--" {
			parsingOptions = false
			afterDelimiter = append(afterDelimiter, argument)
			continue
		}
		beforeDelimiter = append(beforeDelimiter, argument)
		if argument == "" || argument == "-" || argument[0] != '-' {
			continue
		}
		name, _, hasValue := flagArgument(argument)
		if takesValue, known := flagArity[name]; known && takesValue && !hasValue && index+1 < len(args) {
			beforeDelimiter = append(beforeDelimiter, args[index+1])
			index++
			continue
		}
		if argument == "--json" {
			beforeDelimiter = beforeDelimiter[:len(beforeDelimiter)-1]
			requested = true
		}
	}
	return beforeDelimiter, afterDelimiter, requested
}

func runVersion(args []string, stdout io.Writer, stderr io.Writer) int {
	if helpOnly(args) {
		writeLine(stdout, "Usage:\n  mailcli version [--json]")
		return 0
	}
	jsonOutput, err := parseBooleanFlags(args, "--json")
	if err != nil {
		writeLine(stderr, err)
		return 2
	}

	if jsonOutput["--json"] {
		// The digest lets an agent check a cached contract without rereading it.
		digest, err := contractDigest()
		if err != nil {
			return failCommand("version", true, err, stdout, stderr)
		}
		return writeJSON(stdout, envelope{
			SchemaVersion: schemaVersion,
			OK:            true,
			Command:       "version",
			Data:          responseData{Name: name, Version: version, ContractSHA256: digest},
		})
	}

	writeFormat(stdout, "%s %s\n", name, version)
	return 0
}

func runDoctor(ctx context.Context, service *mail.Service, args []string, stdout io.Writer, stderr io.Writer) int {
	if linuxMirrorAvailable {
		return runLinuxDoctor(ctx, args, stdout, stderr)
	}
	if helpOnly(args) {
		writeLine(stdout, "Usage:\n  mailcli doctor [--json] [--live] [--diagnostics]")
		return 0
	}
	flags, err := parseBooleanFlags(args, "--json", "--live", "--diagnostics")
	if err != nil {
		writeLine(stderr, err)
		return 2
	}

	operationCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	var report mail.DiagnosticReport
	var timings []mail.DiagnosticTiming
	if flags["--diagnostics"] {
		report, timings = service.ProbeWithDiagnostics(operationCtx, flags["--live"])
	} else {
		report = service.Probe(operationCtx, flags["--live"])
	}
	if check := inspectSignatureConfigCheck(operationCtx, service.SignatureStore()); check.Name != "" {
		report.Checks = append(report.Checks, check)
	}
	cancel()
	return writeDoctorReport(report, timings, flags["--json"], stdout)
}

func writeDoctorReport(report mail.DiagnosticReport, timings []mail.DiagnosticTiming, jsonOutput bool, stdout io.Writer) int {
	healthy := mail.IsHealthy(report)
	if jsonOutput {
		response := envelope{
			SchemaVersion: schemaVersion,
			OK:            healthy,
			Command:       "doctor",
			Data:          responseData{Checks: report.Checks, Timings: timings},
		}
		if !healthy {
			code := "environment_unhealthy"
			message := "one or more required MailCLI checks failed"
			for _, check := range report.Checks {
				if check.Status == "fail" && check.Code != "" {
					code = check.Code
					if code == linuxPrivatePathUnsafeCode {
						message = "a MailCLI state directory is unsafe. See the paths check for its location and how to fix it"
					}
					break
				}
			}
			response.Error = newErrorData("doctor", response.Data, &commandError{
				code: code, message: message,
			})
		}
		if code := writeJSON(stdout, response); code != 0 {
			return code
		}
	} else {
		for _, check := range report.Checks {
			writeFormat(stdout, "%-28s %-7s %s\n", check.Name, check.Status, check.Detail)
		}
		for _, timing := range timings {
			writeFormat(stdout, "%-28s %7.2f ms\n", timing.Phase, timing.Milliseconds)
		}
	}

	if !healthy {
		return 1
	}
	return 0
}

func parseBooleanFlags(args []string, allowed ...string) (map[string]bool, error) {
	values := make(map[string]bool, len(allowed))
	for _, flag := range allowed {
		values[flag] = false
	}

	for _, arg := range args {
		if !strings.HasPrefix(arg, "--") {
			return nil, fmt.Errorf("unexpected argument %q", arg)
		}
		if _, exists := values[arg]; !exists {
			return nil, fmt.Errorf("unknown flag %q", arg)
		}
		values[arg] = true
	}

	return values, nil
}

func writeJSON(writer io.Writer, value envelope) int {
	payload, err := marshalEnvelope(value)
	if err != nil {
		return 1
	}
	return writeEnvelopeBytes(writer, payload)
}

//go:noinline
func WriteFailureEnvelope(writer io.Writer, command string, code string, message string) int {
	return writeFailureEnvelope(writer, command, code, message, nil, nil)
}

func writeFailureEnvelope(
	writer io.Writer,
	command string,
	code string,
	message string,
	validSubcommands []string,
	details *unknownSubcommandData,
) int {
	failure := newErrorData(command, responseData{}, &commandError{code: code, message: message})
	failure.ValidSubcommands = validSubcommands
	failure.Data = details
	return writeJSON(writer, envelope{
		SchemaVersion: schemaVersion,
		OK:            false,
		Command:       command,
		Data:          responseData{},
		Error:         failure,
	})
}

// AttemptedCommand returns the command identifier represented by normalized args.
func AttemptedCommand(args []string) string {
	return nativePlatformContract().attemptedCommand(args)
}

func (platform platformContract) attemptedCommand(args []string) string {
	if len(args) == 0 {
		return ""
	}
	command := strings.TrimLeft(args[0], "-")
	if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
		switch command {
		case "accounts", "attachments", "batch", "drafts", "mailboxes", "messages", "send", "signatures":
			return command + "." + args[1]
		case "vault":
			if platform.isLinux() {
				return command + "." + args[1]
			}
		case "restore":
			if platform.mirror {
				return command + "." + args[1]
			}
		}
	}
	return command
}

// helpInvocation reports whether args request only help at the top level, a
// command family, or the full attempted command path.
func helpInvocation(args []string) bool {
	pathLength := strings.Count(AttemptedCommand(args), ".") + 1
	return helpOnly(args) || (len(args) > 1 && helpOnly(args[1:])) || (len(args) > pathLength && helpOnly(args[pathLength:]))
}

func firstOutputLine(value string) string {
	for line := range strings.SplitSeq(value, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}

func isHelpArgument(argument string) bool {
	return argument == "help" || argument == "--help" || argument == "-h"
}

//go:noinline
func helpOnly(args []string) bool {
	found := false
	for _, argument := range args {
		if isHelpArgument(argument) {
			found = true
			continue
		}
		if argument != "--json" {
			return false
		}
	}
	return found
}

func writeHelp(writer io.Writer) {
	nativePlatformContract().writeHelp(writer)
}

func (platform platformContract) writeHelp(writer io.Writer) {
	writeRaw(writer, `MailCLI
Usage: mailcli <command> [flags]
Commands:
`)
	for _, contract := range platform.commandRootContracts() {
		command, _, _ := strings.Cut(contract.ID, ".")
		writeFormat(writer, "%s: %s\n", command, contract.helpDescription)
	}
	writeLine(writer, "help: Show this command overview")
	writeRaw(writer, `
Output: --json/--human > MAILCLI_OUTPUT=json|human > pipe:JSON, TTY:human.
Details: mailcli <command> --help
Contracts: mailcli capabilities --for <id> --schemas --json
`)
}
