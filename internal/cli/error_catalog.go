package cli

import (
	"reflect"
	"slices"
	"strings"
	"sync"

	"mailcli/internal/mail"
)

// errorCatalogGuidance is the runtime classification of one code for a group
// of commands, produced by the same classifier that fills error.guidance.
type errorCatalogGuidance struct {
	Commands        []string              `json:"commands"`
	Phase           mail.OperationPhase   `json:"phase"`
	EffectCertainty mail.EffectCertainty  `json:"effect_certainty"`
	Retryability    mail.Retryability     `json:"retryability"`
	ReplayAllowed   bool                  `json:"replay_allowed"`
	Next            string                `json:"next"`
	Recovery        *errorCatalogRecovery `json:"recovery,omitempty"`
}

// errorCatalogRecovery is the observation command a group of failures always
// has at runtime; REF stands for the draft reference the runtime fills in.
type errorCatalogRecovery struct {
	Action  mail.RecoveryAction `json:"action"`
	Command string              `json:"command"`
	Args    []string            `json:"args"`
}

type errorCatalogEntry struct {
	Code     string                 `json:"code"`
	Meaning  string                 `json:"meaning"`
	Commands []string               `json:"commands"`
	Guidance []errorCatalogGuidance `json:"guidance"`
}

var errorCatalog = sync.OnceValue(func() []errorCatalogEntry { return nativePlatformContract().buildErrorCatalog() })

// macOSOnlyErrorCodes come only from Mail.app automation, the Keychain, Mail's
// store client and the macOS send-binding file. The Linux runtime builds none
// of them, so its catalogs omit these codes.
var macOSOnlyErrorCodes = []string{
	"account_binding_account_degraded", "account_binding_busy", "account_binding_host_invalid", "account_binding_invalid",
	"account_binding_provider_invalid", "account_binding_provider_mismatch", "account_binding_stale", "account_binding_unavailable",
	"account_binding_unsafe", "account_binding_version_unsupported",
	"keychain_delete_failed", "keychain_invalid_identifier", "keychain_item_duplicate", "keychain_item_not_found",
	"keychain_load_failed", "keychain_store_failed", "keychain_unsupported",
	"mail_access_gate_corrupt", "mail_access_gate_failed", "mail_access_gate_unsafe", "mail_automation_unavailable",
	"mail_busy", "mail_not_running", "mail_recovery_required", "mail_store_not_initialized",
	"mail_store_version_unsupported", "send_materialization_invalid", "send_materialization_missing",
}

func (platform platformContract) buildErrorCatalog() []errorCatalogEntry {
	allCommands := make([]string, 0, len(commandContracts))
	var linuxReadCommands []string
	for _, contract := range commandContracts {
		if contract.published && platform.commandAvailable(contract) {
			allCommands = append(allCommands, contract.ID)
			if platform.mirror && (contract.ID == "messages.effect" || linuxReadCommand(contract.ID) || linuxMailboxMutation(contract.ID) || linuxDraftSendCommand(contract.ID)) {
				linuxReadCommands = append(linuxReadCommands, contract.ID)
			}
		}
	}
	definitions := errorCodeDefinitions
	if platform.isLinux() {
		definitions = append(slices.Clone(definitions), linuxAccountErrorDefinitions...)
	}
	if platform.mirror {
		definitions = append(definitions, linuxMirrorErrorDefinitions...)
	}
	entries := make([]errorCatalogEntry, 0, len(definitions))
	unpublished := func(command string) bool { return !slices.Contains(allCommands, command) }
	for _, definition := range definitions {
		if platform.isLinux() && slices.Contains(macOSOnlyErrorCodes, definition.Code) {
			continue
		}
		commands := definition.Commands
		if slices.Equal(commands, errorScopeAll) {
			commands = allCommands
		} else if platform.isLinux() {
			commands = slices.Clone(commands)
			switch definition.Code {
			case "account_disabled":
				definition.Meaning = "The target Linux account profile is disabled."
			case "update_unsupported_platform":
				definition.Meaning = "Self-update requires Linux amd64 or arm64."
			case "imap_auth_failed":
				definition.Meaning = "IMAP rejected the stored password or OAuth access."
			case "smtp_auth_failed":
				definition.Meaning = "SMTP rejected the stored password or OAuth access."
			case "imap_credentials_missing":
				definition.Meaning = "No IMAP password or OAuth authorization is stored; run accounts setup or accounts authorize."
			case "smtp_credentials_missing":
				definition.Meaning = "No SMTP password or OAuth authorization is stored; run accounts setup --smtp-only or accounts authorize."
			case "mail_store_unavailable":
				definition.Meaning = "The local mail store is unavailable."
			case "account_binding_missing":
				commands = []string{"drafts.send"}
				definition.Meaning = "No Linux account profile sends for the draft's From address; configure SMTP for it with send setup or select its account in the draft."
			case "confirmation_required":
				commands = append(commands, "accounts.setup", "accounts.remove")
			case "operation_canceled", "operation_timeout":
				commands = append(commands, "accounts.setup", "accounts.authorize", "accounts.remove",
					"vault.unlock", "vault.lock", "vault.generate-service-key", "restore.begin")
			case "account_not_found", "account_binding_changed":
				commands = append(commands, "accounts.setup", "accounts.authorize", "accounts.remove")
				commands = append(commands, "vault.unlock", "vault.lock")
			case "account_configuration_failed", linuxPrivatePathUnsafeCode, "account_credential_missing", "account_credential_unlock_required",
				"account_credential_store_unavailable", "account_credential_publication_unknown", "account_credential_retirement_pending",
				"account_publication_unknown", "account_probe_failed":
				commands = append(commands, "accounts.authorize")
				switch definition.Code {
				case "account_credential_unlock_required":
					commands = append(commands, "vault.unlock")
				case "account_credential_publication_unknown":
					commands = append(commands, "vault.generate-service-key")
				case "account_configuration_failed", linuxPrivatePathUnsafeCode:
					commands = append(commands, "vault.unlock", "vault.lock", "vault.generate-service-key")
				}
			}
			if platform.mirror {
				switch definition.Code {
				case "not_found", "invalid_reference", "stale_reference", "account_not_found", "imap_account_busy",
					"imap_flags_outcome_unknown", "imap_flags_partial", "imap_copy_outcome_unknown", "imap_move_outcome_unknown":
					commands = append(commands, "messages.effect")
				case "confirmation_required":
					commands = append(commands, "restore.begin")
				}
				switch definition.Code {
				case "imap_account_busy":
					commands = append(commands, "sync")
					definition.Meaning = "The requested Linux account work did not start because another operation holds its lock."
				case "restore_quarantine":
					commands = append(commands, "sync", "doctor", "batch", "messages.new", "restore.begin")
					commands = append(commands, linuxReadCommands...)
				case "account_not_found", "draft_state_error", "imap_auth_failed", "smtp_auth_failed", "imap_auth_unavailable", "smtp_auth_unavailable",
					"imap_protocol_unsupported", "imap_tls_failed", "smtp_tls_failed", "smtp_connect_failed",
					"imap_timeout", "smtp_timeout", "mailbox_observation_changed":
					commands = append(commands, "doctor")
				case "adopt_source_incomplete":
					definition.Meaning = "The synchronized draft requires complete local or online MIME evidence before adoption."
				case "account_configuration_failed", linuxPrivatePathUnsafeCode, "account_credential_missing",
					"account_credential_unlock_required", "account_credential_store_unavailable":
					commands = append(commands, "sync", "messages.new", "doctor")
					commands = append(commands, linuxReadCommands...)
				case "account_binding_changed", "account_imap_unavailable", "linux_mail_store_unavailable":
					commands = append(commands, linuxReadCommands...)
					commands = append(commands, "doctor")
					if definition.Code == "account_binding_changed" {
						commands = append(commands, "sync", "messages.new")
						definition.Meaning = "The account revision or the bound receiving endpoint changed."
					}
				case "mailbox_catalog_incomplete":
					commands = append(commands, "sync")
					commands = append(commands, errorScopeMutation...)
				case "oauth_registration_unavailable", "oauth_invalid_binding", "oauth_denied", "oauth_reauthorization_required",
					"oauth_refresh_uncertain", "oauth_refresh_busy", "oauth_refresh_deferred", "oauth_refresh_unsent":
					commands = append(commands, "doctor")
					for _, read := range linuxReadCommands {
						switch read {
						case "mailboxes.list", "mailboxes.resolve", "messages.thread", "messages.search", "messages.filter":
						default:
							commands = append(commands, read)
						}
					}
				}
			}
			seen := make(map[string]bool, len(commands))
			commands = slices.DeleteFunc(commands, func(command string) bool {
				duplicate := seen[command]
				seen[command] = true
				return duplicate || unpublished(command)
			})
		} else if slices.ContainsFunc(commands, unpublished) {
			commands = slices.DeleteFunc(slices.Clone(commands), unpublished)
		}
		if len(commands) == 0 {
			continue
		}
		entry := errorCatalogEntry{Code: definition.Code, Meaning: definition.Meaning, Commands: commands}
		for _, command := range commands {
			guidance := platform.classifyCatalogCode(command, definition.Code)
			index := slices.IndexFunc(entry.Guidance, func(existing errorCatalogGuidance) bool {
				return sameCatalogGuidance(existing, guidance)
			})
			if index >= 0 {
				entry.Guidance[index].Commands = append(entry.Guidance[index].Commands, command)
				continue
			}
			entry.Guidance = append(entry.Guidance, guidance)
		}
		entries = append(entries, entry)
	}
	if platform.isLinux() {
		slices.SortFunc(entries, func(left, right errorCatalogEntry) int { return strings.Compare(left.Code, right.Code) })
	}
	return entries
}

func (platform platformContract) classifyCatalogCode(command, code string) errorCatalogGuidance {
	failure := platform.newErrorData(command, responseData{}, &mail.OperationError{Code: code, Message: code})
	guidance := *failure.Guidance
	return errorCatalogGuidance{
		Commands: []string{command}, Phase: guidance.Phase, EffectCertainty: guidance.EffectCertainty,
		Retryability: guidance.Retryability, ReplayAllowed: guidance.ReplayAllowed,
		Next: platform.failureNextAction(failure, nil).Do, Recovery: platform.catalogRecovery(command, code),
	}
}

// draftLevelCommands act on one local draft, so a busy or conflicting draft
// always has a reference to inspect.
var draftLevelCommands = []string{
	"drafts.inspect", "drafts.preview", "drafts.edit", "drafts.update", "drafts.discard", "drafts.send", "drafts.reconcile",
}

// Failures of these commands leave the identity of the installed binary or of
// the sender binding as the only thing to observe.
var (
	updateObservedCodes = []string{"update_install_failed", "operation_failed", "operation_timeout", "finalization_failed"}
	setupObservedCodes  = []string{"operation_failed", "operation_timeout", "finalization_failed"}
)

func (platform platformContract) catalogRecovery(command, code string) *errorCatalogRecovery {
	fromRuntime := func(recovery mail.RecoveryGuidance) *errorCatalogRecovery {
		return &errorCatalogRecovery{Action: recovery.Action, Command: recovery.Command, Args: recovery.Args}
	}
	if guidance, ok := platform.linuxAccountOperationGuidance(command, code); ok && guidance.Recovery.Command != "" {
		return fromRuntime(guidance.Recovery)
	}
	switch {
	case command == "messages.forward" && code == "draft_adopt_failed":
		return fromRuntime(mail.GuidanceForError(command, &mail.OperationError{Code: code}).Recovery)
	case platform.isLinux() && code == "restore_quarantine":
		return fromRuntime(platform.linuxRestoreRecovery())
	case platform.mirror && command == "messages.effect" && slices.Contains([]string{
		"imap_flags_partial", "imap_flags_outcome_unknown", "imap_copy_outcome_unknown", "imap_move_outcome_unknown",
	}, code):
		return fromRuntime(mail.MailboxEffectRecovery("ACCOUNT_REF", "OPERATION_ID"))
	case code == "draft_revision_conflict":
		return fromRuntime(draftInspectRecovery("REF", true))
	case slices.Contains([]string{"draft_revision_unavailable", "smtp_source_invalid"}, code),
		code == "draft_busy" && slices.Contains(draftLevelCommands, command):
		return fromRuntime(draftInspectRecovery("REF", false))
	case command == "update" && slices.Contains(updateObservedCodes, code):
		return &errorCatalogRecovery{Action: mail.RecoveryObserve, Command: "version", Args: []string{"--json"}}
	case command == "send.setup" && slices.Contains(setupObservedCodes, code):
		return &errorCatalogRecovery{Action: mail.RecoveryObserve, Command: "accounts.list", Args: []string{"--json"}}
	}
	return nil
}

func sameCatalogGuidance(left, right errorCatalogGuidance) bool {
	return left.Phase == right.Phase && left.EffectCertainty == right.EffectCertainty &&
		left.Retryability == right.Retryability && left.ReplayAllowed == right.ReplayAllowed && left.Next == right.Next &&
		reflect.DeepEqual(left.Recovery, right.Recovery)
}

// errorCatalogFor returns the entries whose commands intersect the selected
// commands, restricted to those commands.
func errorCatalogFor(commands []commandCapability) []errorCatalogEntry {
	return selectCatalogErrors(commands, errorCatalog())
}

func selectCatalogErrors(commands []commandCapability, catalog []errorCatalogEntry) []errorCatalogEntry {
	selected := make(map[string]bool, len(commands))
	for _, command := range commands {
		selected[command.ID] = true
	}
	var entries []errorCatalogEntry
	for _, entry := range catalog {
		scoped := errorCatalogEntry{Code: entry.Code, Meaning: entry.Meaning}
		for _, command := range entry.Commands {
			if selected[command] {
				scoped.Commands = append(scoped.Commands, command)
			}
		}
		for _, guidance := range entry.Guidance {
			group := guidance
			group.Commands = nil
			for _, command := range guidance.Commands {
				if selected[command] {
					group.Commands = append(group.Commands, command)
				}
			}
			if len(group.Commands) > 0 {
				scoped.Guidance = append(scoped.Guidance, group)
			}
		}
		if len(scoped.Commands) > 0 {
			entries = append(entries, scoped)
		}
	}
	return entries
}
