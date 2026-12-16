package cli

import (
	"slices"
	"strconv"
	"strings"

	"mailcli/internal/mail"
	"mailcli/internal/transport"
)

type nextAction struct {
	Do          string   `json:"do"`
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	WaitSeconds int      `json:"wait_seconds,omitempty"`
	Why         string   `json:"why"`
}

// envelopeNextAction is the single decision point; it never authorizes replay
// merely because a recovery command or retained reference exists.
func envelopeNextAction(value envelope) *nextAction {
	if value.Data.Finalization != nil {
		next := &nextAction{Do: "check_state", Why: "Cleanup failed; inspect retained operation evidence before taking further action."}
		ref := ""
		switch {
		case value.Data.Draft != nil && value.Data.Draft.Ref != "":
			ref = value.Data.Draft.Ref
		case value.Data.SendResult != nil && value.Data.SendResult.DraftRef != "":
			ref = value.Data.SendResult.DraftRef
		case value.Data.SendReceipt != nil && value.Data.SendReceipt.DraftRef != "":
			ref = value.Data.SendReceipt.DraftRef
		case value.Data.DraftHandoff != nil && value.Data.DraftHandoff.DraftRef != "":
			ref = value.Data.DraftHandoff.DraftRef
		case value.Data.HandoffReconcile != nil && value.Data.HandoffReconcile.DraftRef != "":
			ref = value.Data.HandoffReconcile.DraftRef
		}
		if ref != "" {
			attachNextRecovery(next, draftInspectRecovery(ref, false))
			next.Why = "Cleanup failed; inspect the retained draft before further action. Do not repeat the original write."
		}
		return next
	}
	if value.OK {
		return pendingNextAction(value.Data)
	}
	next := failureNextAction(value.Error, value.Next)
	if next.Do == "fix_input" && next.Command == "" && value.Error != nil {
		if command, why, found := freshListingForStaleInput(value.Command, value.Error.Code); found {
			next.Command, next.Args, next.Why = command, []string{"--json"}, why
		}
	}
	if next.Do == "check_state" && value.Error != nil && value.Error.Guidance != nil && value.Error.Guidance.Recovery.Command == "drafts.handoff-reconcile" && value.Data.DraftHandoff != nil {
		return pendingDraftAction(value.Data.DraftHandoff.DraftRef, false)
	}
	return next
}

// cursorListingCommands accept --cursor; a stale cursor restarts the same
// listing.
var cursorListingCommands = map[string]bool{
	"accounts.list": true, "mailboxes.list": true, "messages.list": true, "messages.filter": true,
	"messages.search": true, "messages.thread": true, "drafts.list": true, "attachments.list": true,
}

// freshListingForStaleInput names the listing that issues a fresh cursor or
// ref, where the failing command and the code determine it unambiguously. A
// stale message ref is left out: its mailbox is not known here.
func freshListingForStaleInput(command, code string) (string, string, bool) {
	switch code {
	case "invalid_cursor", "search_cursor_stale":
		if cursorListingCommands[command] {
			return command, "Rerun this listing with its original filters and without --cursor.", true
		}
	case "stale_reference", "invalid_reference":
		// drafts.list exists on every platform that has draft commands.
		if strings.HasPrefix(command, "drafts.") && command != "drafts.list" {
			return "drafts.list", "Take a fresh draft ref from drafts list, then retry.", true
		}
	}
	return "", "", false
}

func failureNextAction(failure *errorData, previous *nextAction) *nextAction {
	return nativePlatformContract().failureNextAction(failure, previous)
}

func (platform platformContract) failureNextAction(failure *errorData, previous *nextAction) *nextAction {
	if failure == nil || failure.Guidance == nil {
		return &nextAction{Do: "check_state", Why: "Recovery evidence is missing; inspect the state without replaying the operation."}
	}
	guidance := *failure.Guidance
	canceled := failure.callerCanceled || strings.Contains(failure.Code, "canceled") || (failure.Code == "operation_failed" && guidance.Retryability == mail.RetrySafe && previous != nil && previous.Do == "stop")
	next := &nextAction{Do: "check_state", Why: "Inspect retained evidence before any replay."}
	switch {
	case guidance.EffectCertainty != mail.EffectNone:
	case canceled:
		next.Do, next.Why = "stop", "The caller canceled the operation; do not restart it automatically."
	case platform.isLinux() && failure.Code == "restore_quarantine":
	case platform.isLinux() && failure.Code == accountLimitReachedCode:
		next.Do, next.Why = "ask_user", "The account catalog is full and disabled profiles count; ask the user which disabled profile to reconfigure."
	case guidance.Retryability == mail.RetryTerminal:
		next.Do, next.Why = "stop", boundedWhy("Stop: ", failure.Message)
		if why, found := terminalWhy[failure.Code]; found {
			next.Why = why
		}
		if platform.isLinux() && failure.Code == "update_unsupported_platform" {
			next.Why = "Self-update requires a native Linux build for amd64 or arm64."
		}
	case failure.environmentRepair || environmentFailure(failure.Code) || (previous != nil && previous.Do == "ask_user"):
		next.Do, next.Why = "ask_user", genericEnvironmentRepairWhy
		if why, found := environmentRepairWhy[failure.Code]; found {
			next.Why = why
		}
		if platform.isLinux() {
			if why, found := linuxRepairInstructions[failure.Code]; found {
				next.Why = why
			}
		}
	case failure.Code == confirmationRequiredCode:
		next.Do, next.Why = "ask_user", "Ask the user to authorize this action, then rerun with --confirm."
	case platform.isLinux() && failure.Code == linuxVaultSelectionRequiredCode:
		next.Do, next.Why = "ask_user", "Ask the user to enable Secret Service or approve the encrypted vault before retrying."
	case guidance.Retryability == mail.RetryObserveRequired:
	case guidance.Retryability == mail.RetrySafe && guidance.ReplayAllowed:
		next.Do, next.Why = "retry", "The evidence permits retrying the original invocation."
		if failure.Code != "search_index_changed" {
			next.WaitSeconds = 1
		}
		if failure.retryAfterSeconds > 0 {
			next.WaitSeconds = failure.retryAfterSeconds
			next.Why = "The release host rate-limited the request; retry after wait_seconds."
		}
	case guidance.Retryability == mail.RetryUserInputRequired:
		next.Do, next.Why = "fix_input", "Fix the input."
		if failure.failingFlag != "" {
			next.Why = "Fix " + failure.failingFlag + "; error.message has the detail."
		}
		if platform.isLinux() && failure.Code == linuxPrivatePathUnsafeCode {
			next.Why = "Correct the directory permissions or use a private XDG directory. See the path diagnosis."
		}
	}
	attachNextRecovery(next, guidance.Recovery)
	if next.Do == "check_state" && next.Command != "" {
		// The command and its refs are separate fields; a ref inside the
		// sentence would push the replay warning past the length bound.
		next.Why = "Do not replay. Inspect the state with next.command and next.args."
	}
	return next
}

// confirmationRequiredCode marks an action that waits for the user's
// authorization; an agent must ask, never add the flag itself.
const confirmationRequiredCode = "confirmation_required"

// terminalWhy names the outcome for terminal codes whose message alone would
// not tell an agent that there is nothing left to do.
var terminalWhy = map[string]string{
	"message_already_trashed":        "The message is already in Trash; nothing to do.",
	"compose_automation_unsupported": "Scripted Mail compose is unavailable; use drafts create and drafts send, or drafts handoff.",
	"update_unsupported_platform":    "Self-update supports only macOS on Apple silicon; stop.",
}

// boundedWhy keeps next.why to one line of at most 120 runes.
func boundedWhy(prefix, detail string) string {
	why := []rune(prefix + strings.Join(strings.Fields(detail), " "))
	if len(why) > 120 {
		why = append(why[:119], '…')
	}
	return string(why)
}

const genericEnvironmentRepairWhy = "Repair the environment or permissions using the detailed guidance before continuing."

const fullDiskAccessWhy = "Ask the user to grant Full Disk Access to the calling app, or open Mail.app once, then retry."

// environmentRepairWhy is the single list of environment failures and the
// concrete user action each one needs; keep every sentence at most 120 runes.
var environmentRepairWhy = map[string]string{
	"initialization_failed":              "MailCLI could not start; fix the path or permission named in error.message, then retry.",
	"environment_unhealthy":              "Run `mailcli doctor --json`, fix each failing check it reports, then retry.",
	"imap_mutation_lock_unavailable":     "Create or permit the IMAP mutation lock directory named in error.message, then retry.",
	"mail_not_running":                   "This command needs the running Mail.app; sending and `mailcli messages new` do not. Ask the user to open it, then retry.",
	"mail_automation_denied":             "Ask the user to allow Mail control in System Settings > Privacy & Security > Automation, then retry.",
	"mail_recovery_required":             "Ask the user to quit and reopen Mail.app, then retry; inspect prior writes before replaying them.",
	"mail_access_gate_corrupt":           "Quit Mail.app and retry while it is stopped; never delete or replace mail-access.lock.",
	"mail_access_gate_failed":            "The Mail.app access gate failed; ask the user to quit Mail.app and retry; never delete mail-access.lock.",
	"mail_automation_unavailable":        "Mail.app automation is unavailable; ask the user to open Mail.app and allow automation, then retry.",
	"bridge_cleanup_failed":              "The Mail.app bridge could not confirm cleanup; ask the user to quit and reopen Mail.app, then retry.",
	"account_binding_changed":            "The binding changed while the password was entered; nothing was published. Ask the user, then rerun setup.",
	"special_use_mailbox_unresolved":     "Ask the user to fix the account's special-use mailbox in Mail.app; see `mailcli accounts list --json`.",
	"smtp_auth_failed":                   "SMTP rejected the stored password; ask the user to renew it with `mailcli send setup`, then retry.",
	"imap_auth_failed":                   "IMAP rejected the stored password; ask the user to renew it with `mailcli send setup`, then retry.",
	"smtp_tls_failed":                    "The SMTP TLS handshake failed; check the bound host, port and certificate, then retry.",
	"smtp_credentials_missing":           "No app-specific password is stored; ask the user to run `mailcli send setup`, then retry.",
	"imap_credentials_missing":           "No app-specific password is stored; ask the user to run `mailcli send setup`, then retry.",
	"keychain_load_failed":               "Allow or unlock Keychain access, then retry; this is a credential read failure, not a missing password.",
	"keychain_unsupported":               "Use a MailCLI build with Keychain support, then retry.",
	"smtp_utf8_unsupported":              "The SMTP server lacks SMTPUTF8; use ASCII addresses and headers or another account.",
	"transport_unsupported_provider":     "Direct transport supports Gmail and iCloud; bind explicit SMTP/IMAP hosts or use drafts handoff.",
	"editor_unavailable":                 "No editor is available; pass --editor or set VISUAL or EDITOR, then retry.",
	"editor_terminal_unavailable":        "The editor needs an interactive terminal; run this command from a TTY.",
	"account_disabled":                   "Ask the user to enable this account in Mail.app, then retry.",
	"account_degraded":                   "Read the degraded reason in `mailcli accounts list --json`, fix the account in Mail.app, then retry.",
	"account_identity_missing":           "Ask the user to configure the sender identity with `mailcli send setup`, then retry.",
	"account_binding_invalid":            "Correct the account binding with `mailcli send setup`; never replace it with guessed values.",
	"account_binding_host_invalid":       "Correct the bound SMTP/IMAP host and port with `mailcli send setup`, then retry.",
	"account_binding_provider_mismatch":  "Bind the sender alias and credential account to the same provider, then retry.",
	"account_binding_provider_invalid":   "Bind this account to a supported provider or explicit hosts with `mailcli send setup`, then retry.",
	"account_binding_unavailable":        "Fix access to the MailCLI account-binding file or its directory, then retry; keep its contents.",
	"signature_config_invalid":           "Repair or remove the malformed signatures.json file, or manage entries with `mailcli signatures set|remove`.",
	"signature_config_unsafe":            "Ensure the MailCLI config directory is mode 0700 and signatures.json is mode 0600 without symlinks.",
	"signature_config_unavailable":       "Fix access to the MailCLI configuration directory and signatures.json, then retry.",
	"mail_store_unavailable":             fullDiskAccessWhy,
	"mail_store_not_initialized":         "Ask the user to set up an account in Mail.app and finish its initial download, then run `mailcli doctor --json`.",
	"mail_store_preferences_unavailable": fullDiskAccessWhy,
	"mail_store_version_unsupported":     "Ask the user to run `mailcli update`, then retry; if no newer release exists, stop.",
	"ambiguous_mail_store_generation":    "Ask the user to open Mail.app and let it finish loading, then run `mailcli doctor --json`.",
	"safe_write_unavailable":             "Run `mailcli doctor --json`, fix each failing check it reports, then retry.",
	"safe_mailbox_listing_unavailable":   fullDiskAccessWhy,
	"safe_search_unavailable":            fullDiskAccessWhy,
	"safe_message_listing_unavailable":   fullDiskAccessWhy,
	"mail_store_preferences_invalid":     "Ask the user to open Mail.app and restore a valid account configuration, then retry.",
}

var linuxRepairInstructions = map[string]string{
	"account_disabled":                      "Inspect the Linux profile with accounts list and enable the account through accounts setup.",
	"account_degraded":                      "Inspect profile readiness with accounts list and correct the affected endpoint or credential.",
	"special_use_mailbox_unresolved":        "Correct the account's IMAP mailbox roles and refresh its Linux mirror with sync.",
	"transport_unsupported_provider":        "Configure the Linux profile's verified IMAP and SMTP endpoints through accounts setup.",
	"ambiguous_reference":                   "Resolve one account and exact mailbox with accounts list and mailboxes resolve before using a fresh ref.",
	"stale_cursor":                          "Restart the local listing without the stale cursor and continue from its new next_cursor.",
	transport.CodeMailboxUIDValidityChanged: "Synchronize the changed mailbox before resolving a new message reference.",
	"message_source_missing":                "Synchronize the mailbox or retry the read online with access to the configured IMAP account.",
	"content_incomplete":                    "Obtain complete MIME through sync or a verified online read before repeating the export.",
	"raw_source_partial":                    "Obtain a verified complete RFC source through sync or an online read before repeating the export.",
	"adopt_source_incomplete":               "Synchronize the source draft or obtain complete MIME with a verified online read before adopting.",
	"attachment_not_downloaded":             "Synchronize the source message or allow verified online hydration before retrying the attachment save.",
	"imap_auth_failed":                      "IMAP rejected the credentials; ask the user to rerun `accounts setup --expected-revision REV` or `accounts authorize`.",
	"smtp_auth_failed":                      "SMTP login failed; ask the user to rerun `accounts setup --expected-revision REV --smtp-only` or `accounts authorize`.",
	"imap_credentials_missing":              "No IMAP credential is stored; ask the user to run `accounts setup --expected-revision REV` or `accounts authorize`.",
	"smtp_credentials_missing":              "No SMTP credential; ask the user to run `accounts setup --expected-revision REV --smtp-only` or `accounts authorize`.",
}

func linuxPreflightCorrection(command, code string) string {
	switch code {
	case "account_configuration_failed":
		return "Repair access to the private Linux account catalog and verify its schema and ownership."
	case "account_credential_missing":
		return "Provision credentials for the selected protocol through accounts setup or accounts authorize."
	case "account_credential_store_unavailable":
		return "Restore access to the configured keyring or vault before repeating the operation."
	case "account_credential_unlock_required":
		return "Unlock the configured keyring or supply the service vault identity."
	case "account_imap_unavailable":
		return "Use accounts list to select a profile with configured IMAP, or configure IMAP through accounts setup."
	case "disk_space":
		return "Free space on the private Linux mail volume and inspect aggregate storage readiness with doctor."
	case "linux_mail_store_unavailable":
		return "Inspect mirror storage permissions and database readiness with doctor before continuing."
	case "linux_trust_store_unavailable":
		return "Restore the distribution CA bundle, then verify TLS trust locally with doctor."
	case "mailbox_observation_changed":
		return "Inspect current mailbox identities with sync --check before taking further action."
	case "oauth_refresh_deferred":
		return "Wait for the provider's retry window before starting another authentication operation."
	case "offline_source_unavailable":
		return "Synchronize the mailbox or use an authorized online read to obtain the source."
	case "smtp_timeout":
		if command == "doctor" {
			return "Check connectivity to the configured SMTP endpoint before repeating the live diagnostic."
		}
	}
	return ""
}

// batchCommands maps a batch operation to the single command it runs.
var batchCommands = map[mail.BatchOperation]string{
	mail.BatchOperationRead:           "messages.get",
	mail.BatchOperationAttachmentSave: "attachments.save",
	mail.BatchOperationMark:           "messages.mark",
	mail.BatchOperationMove:           "messages.move",
	mail.BatchOperationCopy:           "messages.copy",
	mail.BatchOperationDelete:         "messages.delete",
}

// batchItemError gives a failed item the guidance of its single command. The
// batch publishes one next action for all items, so a step only the user can
// take is named in the item's own instruction. An uncertain item keeps its
// observation-first guidance, and an item that never started has no cause.
func (platform platformContract) batchItemError(operation mail.BatchOperation, item mail.BatchItemResult) *mail.BatchItemError {
	if item.Error == nil || item.Error.Cause == nil || item.State == mail.BatchItemUncertain {
		return item.Error
	}
	single := platform.newErrorData(batchCommands[operation], responseData{}, item.Error.Cause)
	failure, guidance := *item.Error, *single.Guidance
	if next := platform.failureNextAction(single, nil); guidance.Recovery.Instruction == "" && next.Do == "ask_user" {
		guidance.Recovery.Instruction = next.Why
	}
	failure.Guidance, failure.Retryable = &guidance, guidance.ReplayAllowed
	return &failure
}

func environmentFailure(code string) bool {
	_, found := environmentRepairWhy[code]
	return found
}

func attachNextRecovery(next *nextAction, recovery mail.RecoveryGuidance) {
	if next.Do == "stop" || next.Do == "ask_user" || recovery.Command == "" || len(recovery.Args) == 0 {
		return
	}
	// Handoff reconciliation needs a human-observed outcome, and updates need
	// reviewed stdin. Neither is an executable observation command.
	if next.Do == "check_state" && recovery.Action != mail.RecoveryInspect && recovery.Action != mail.RecoveryObserve && recovery.Command != "drafts.reconcile" {
		return
	}
	if recovery.Command == "drafts.handoff-reconcile" || recovery.Command == "drafts.update" {
		return
	}
	next.Command, next.Args = recovery.Command, append([]string(nil), recovery.Args...)
}

func pendingDraftEvidence(data responseData) *nextAction {
	if result := data.SendResult; result != nil && data.sendObservationOnly && result.SentCopyObserved &&
		result.Outcome != mail.SendOutcomeSent && result.Outcome != mail.SendOutcomeObserved && result.DraftRef != "" {
		return &nextAction{
			Do: "ask_user", Command: "drafts.reconcile", Args: []string{"--ref", result.DraftRef, "--json"},
			Why: "Sent copy confirmed. Reconcile would finalize the claim and draft as sent and never resubmit SMTP.",
		}
	}
	if result := data.SendResult; result != nil && result.DraftRef != "" && result.DraftRetained && !result.Reconciled &&
		(result.Outcome == mail.SendOutcomeSent || result.Outcome == mail.SendOutcomeObserved) {
		return &nextAction{
			Do: "ask_user", Command: "drafts.reconcile", Args: []string{"--ref", result.DraftRef, "--json"},
			Why: "The send is recorded as complete, but its claim and draft are retained. Reconcile would finalize them as sent and never resubmit SMTP.",
		}
	}
	if result := data.SendResult; result != nil && result.Outcome != mail.SendOutcomeSent && result.Outcome != mail.SendOutcomeObserved {
		return pendingDraftAction(result.DraftRef, result.AttemptID != "")
	}
	if handoffNeedsReconciliation(data.DraftHandoff, nil) {
		return pendingDraftAction(data.DraftHandoff.DraftRef, false)
	}
	if result := data.HandoffReconcile; result != nil && result.SnapshotsRetained {
		return pendingDraftAction(result.DraftRef, false)
	}
	if draft := data.Draft; draft != nil && (draft.SaveAttempt != nil || draft.SendAttempt != nil || draft.HandoffAttempt != nil) {
		return pendingDraftAction(draft.Ref, false)
	}
	if data.Drafts != nil {
		for _, draft := range *data.Drafts {
			if draft.SaveAttempt != nil || draft.SendAttempt != nil || draft.HandoffAttempt != nil || draft.StateError != "" {
				return pendingDraftAction(draft.Ref, false)
			}
		}
	}
	return nil
}

// enrichmentMissingWhy guides a successful page whose rows lack requested
// threading or excerpt data.
const enrichmentMissingWhy = "Rows with enrichment_error lack requested data; read them with messages get or repeat with a smaller --limit."

func pendingNextAction(data responseData) *nextAction {
	if next := pendingDraftEvidence(data); next != nil {
		return next
	}
	if check := data.SyncCheck; check != nil && !check.Complete {
		if next := syncCheckResumeAction(check); next != nil {
			return next
		}
		return &nextAction{Do: "ask_user", Why: "Synchronization coverage is incomplete; resolve the reported inaccessible or unresolved identities."}
	} else if check != nil && !check.CountsMatch {
		next := &nextAction{Do: "check_state", Command: "sync", Args: []string{"--check"}, Why: "Local and server counts differ; the cause is unverified. Observe counts again before further action."}
		if check.AccountRef != "" {
			next.Args = append(next.Args, "--account", check.AccountRef)
		}
		next.Args = append(next.Args, "--json")
		return next
	}
	if data.enrichmentMissing > 0 {
		return &nextAction{Do: "check_state", Why: enrichmentMissingWhy}
	}
	if discovery := data.ProviderDiscovery; discovery != nil && discovery.OAuthProvider != "" && discovery.address != "" {
		return &nextAction{Do: "ask_user", Command: "accounts.authorize", Args: discovery.authorizeArgs(),
			Why: "The provider requires OAuth; the user approves the authorization in a browser or on another device."}
	}
	if result := data.NewMessages; result != nil {
		switch {
		case !result.Complete:
			return &nextAction{Do: "ask_user", Why: "Discovery is incomplete; inspect failures and mailbox reasons for account, credential, network or generation problems."}
		case result.NewCount > 0:
			return &nextAction{Do: "check_state", Why: "Use the returned server refs directly to read and change mail; sync is only needed to obtain local refs."}
		}
	}
	if data.Complete != nil && !*data.Complete {
		return &nextAction{Do: "ask_user", Why: "The account catalog is degraded; repair the reported account configuration before relying on complete coverage."}
	}
	if data.ContentComplete != nil && !*data.ContentComplete || data.Message != nil && !data.Message.ContentComplete && len(data.Message.MissingParts) > 0 {
		return &nextAction{Do: "ask_user", Why: "Content is incomplete; obtain the missing parts through a verified source before claiming completeness."}
	}
	if sync := data.SyncResult; sync != nil && sync.IndexOnly {
		var pending []string
		for _, report := range sync.Linux {
			if report.Gap == "index_pending" && !slices.Contains(pending, report.AccountRef) {
				pending = append(pending, report.AccountRef)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		args := []string{"--index-only", "--json"}
		if len(pending) == 1 {
			args = []string{"--index-only", "--account", pending[0], "--json"}
		}
		return &nextAction{Do: "check_state", Command: "sync", Args: args,
			Why: "Local search indexing is pending; continue the local pass. It needs no network or credentials."}
	}
	if sync := data.SyncResult; sync != nil && sync.Continuable {
		var args []string
		if sync.AccountRef != "" {
			args = append(args, "--account", sync.AccountRef)
		}
		if sync.MaxSeconds > 0 {
			args = append(args, "--max-seconds", strconv.Itoa(sync.MaxSeconds))
		}
		return &nextAction{Do: "retry", Command: "sync", Args: append(args, "--json"),
			Why: "Synchronization stopped at its per-run bound with work left; run the same command again now."}
	}
	if sync := data.SyncResult; sync != nil && sync.Triggered {
		next := &nextAction{Do: "check_state", Command: "sync", Args: []string{"--check"}, Why: "Synchronization was requested; observe server coverage before claiming it is complete."}
		if sync.AccountRef != "" {
			next.Args = append(next.Args, "--account", sync.AccountRef)
		}
		next.Args = append(next.Args, "--json")
		return next
	}
	return nil
}

// syncCheckResumeAction continues a check whose only gaps are UID
// comparisons stopped at their per-invocation bound.
func syncCheckResumeAction(check *mail.SyncCheckResult) *nextAction {
	for _, failure := range check.Failures {
		if failure.Code != "uid_comparison_incomplete" {
			return nil
		}
	}
	for _, mailbox := range check.Mailboxes {
		if mailbox.Linux != nil && mailbox.Linux.ResumeCursor != "" {
			return &nextAction{Do: "check_state", Command: "sync",
				Args: []string{"--check", "--mailbox", mailbox.MailboxRef, "--cursor", mailbox.Linux.ResumeCursor, "--json"},
				Why:  "The UID comparison stopped at its per-invocation bound; continue it below compared_through_uid."}
		}
	}
	return nil
}

func pendingDraftAction(ref string, reconcile bool) *nextAction {
	next := &nextAction{Do: "check_state", Why: "A retained attempt needs observation; do not repeat the original write."}
	if ref != "" {
		if reconcile {
			next.Command, next.Args = "drafts.reconcile", []string{"--ref", ref, "--json"}
		} else {
			attachNextRecovery(next, draftInspectRecovery(ref, false))
		}
	}
	return next
}
