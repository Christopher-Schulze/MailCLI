package cli

import (
	"encoding/json"
	"runtime"
	"slices"
	"strings"
)

// commandContract is the source of truth for command metadata, help, and
// executable dispatch.
type commandContract struct {
	ID                 string
	audience           commandAudience
	handler            commandRunner
	familyHandler      commandRunner
	helpDescription    string
	linuxHelp          string
	emptyFamilyHelp    bool
	effectClass        string
	confirmation       string
	storeDependency    string
	dependencies       []commandDependency
	resultStates       []string
	limitRefs          []string
	mailService        mailServiceRequirement
	published          bool
	linuxOnly          bool
	requiresSignal     bool
	requiresMainThread bool
}

type commandAudience string

const (
	commandAudienceAgent commandAudience = "agent"
	commandAudienceHuman commandAudience = "human"
)

type mailServiceRequirement uint8

const (
	mailServiceNotRequired mailServiceRequirement = iota
	mailServiceAlwaysRequired
	mailServiceForArguments
	mailServiceForReconcile
	mailServiceForSendSetup
)

func commandRequiresMailService(contract commandContract, args []string) bool {
	if linuxMirrorAvailable && linuxDraftSendCommand(contract.ID) {
		return len(args) > 0 && !helpOnly(args)
	}
	if linuxMirrorAvailable && (contract.ID == "sync" || contract.ID == "messages.new" || contract.ID == "doctor") {
		return false
	}
	switch contract.mailService {
	case mailServiceAlwaysRequired:
		return true
	case mailServiceForArguments:
		return len(args) > 0 && !helpOnly(args)
	case mailServiceForReconcile:
		return draftReconcileCommandRequired(args)
	case mailServiceForSendSetup:
		return sendSetupCommandRequired(args)
	default:
		return false
	}
}

func commandIsPublished(contract commandContract) bool {
	return contract.published && commandAvailable(contract)
}

func commandAvailable(contract commandContract) bool {
	return nativePlatformContract().commandAvailable(contract)
}

func (platform platformContract) commandAvailable(contract commandContract) bool {
	if contract.ID == "messages.effect" || contract.ID == "restore.begin" {
		return platform.mirror
	}
	if !platform.isLinux() {
		return !contract.linuxOnly
	}
	return contract.linuxOnly || contract.ID == "accounts.list" || contract.ID == "capabilities" || contract.ID == "version" ||
		contract.ID == "send.setup" || linuxLocalDraftCommand(contract.ID) || (platform.mirror && (contract.ID == "sync" ||
		contract.ID == "messages.new" || contract.ID == "doctor" ||
		contract.ID == "update" && supportsLinuxUpdateArchitecture(platform.architecture) || linuxReadCommand(contract.ID) ||
		linuxMailboxMutation(contract.ID) || linuxDraftSendCommand(contract.ID)))
}

func commandNeedsSignalFor(contract commandContract) bool {
	return contract.requiresSignal
}

func commandNeedsMainThreadFor(contract commandContract) bool {
	return runtime.GOOS != "linux" && contract.requiresMainThread
}

func (platform platformContract) commandCapabilityFor(contract commandContract, schema json.RawMessage) commandCapability {
	audience := contract.audience
	if audience == "" {
		audience = commandAudienceAgent
	}
	if platform.isLinux() && contract.ID == "accounts.list" {
		contract.storeDependency, contract.dependencies, contract.limitRefs = "account-config", nil, nil
		contract.resultStates = []string{"complete"}
	}
	if platform.isLinux() && contract.ID == "send.setup" {
		contract.effectClass, contract.storeDependency, contract.limitRefs = "local-write", "account-config", nil
		contract.dependencies = []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfIMAPCredentialWritten},
			{Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfSMTPCredentialWritten},
		}
	}
	if platform.mirror && (contract.ID == "sync" || contract.ID == "messages.new") {
		contract.storeDependency = "linux-mail-store"
		contract.dependencies = []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		}
		if contract.ID == "sync" {
			for index := range contract.dependencies {
				contract.dependencies[index].Condition = dependencyConditionIfSyncRemote
			}
			contract.effectClass = "local-write"
			contract.resultStates = []string{"resumable", "checked_complete", "checked_incomplete", "index_refreshed", "watch_stopped"}
			contract.limitRefs = append(slices.Clone(contract.limitRefs), "imap_operation_contract",
				"imap_concurrent_read_operations", "imap_exclusive_operations")
		}
		contract.dependencies = append(contract.dependencies, commandDependency{
			Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline,
		})
	}
	if platform.mirror && contract.ID == "doctor" {
		contract.storeDependency = "account-config+linux-mail-store+draft-store"
		contract.dependencies = []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfDoctorLive},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfDoctorLive},
			{Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfDoctorLive},
			{Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline},
		}
	}
	if platform.mirror && contract.ID == "accounts.setup" {
		contract.resultStates = append(slices.Clone(contract.resultStates), "restored_resumed")
		contract.dependencies = append(slices.Clone(contract.dependencies), commandDependency{
			Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline,
		})
	}
	if platform.mirror && linuxMailboxMutation(contract.ID) {
		contract.storeDependency = "linux-mail-store"
		contract.limitRefs = []string{"mutation_transport", "imap_connections_per_account", "maximum_imap_connections_per_account"}
		contract.dependencies = []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfOnline},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfOnline},
			{Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline},
		}
	}
	if platform.mirror && linuxDraftSendCommand(contract.ID) {
		contract.storeDependency = "draft-store+account-config"
		contract.limitRefs = []string{"send_transport", "raw_mime_send", "maximum_draft_recipients", "maximum_draft_attachments",
			"maximum_draft_attachment_bytes", "imap_connections_per_account", "maximum_imap_connections_per_account"}
		condition := dependencyConditionIfTransportClaimNeedsIMAPReconciliation
		if contract.ID == "drafts.send" {
			condition = dependencyConditionIfSend
		}
		contract.dependencies = []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: condition},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: condition},
			{Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline},
		}
		contract.resultStates = []string{"sent", "sent_mirror_pending", "outcome_unknown"}
		if contract.ID == "drafts.send" {
			contract.dependencies = append(contract.dependencies, commandDependency{
				Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfSend,
			})
		}
	}
	if platform.mirror && linuxReadCommand(contract.ID) {
		contract.storeDependency = "linux-mail-store"
		contract.dependencies = nil
		switch contract.ID {
		case "mailboxes.list", "mailboxes.resolve", "messages.thread":
		case "messages.search", "messages.filter":
			contract.resultStates = []string{"complete", "partial", "search_cursor_stale", "search_count_limit_exceeded", "search_budget_too_small"}
		case "messages.state":
			contract.dependencies = []commandDependency{
				{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfOnline},
				{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfOnline},
			}
		case "batch":
			contract.dependencies = []commandDependency{
				{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfBatchItemRequiresIMAP},
				{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfBatchItemRequiresIMAP},
			}
		default:
			contract.dependencies = []commandDependency{
				{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfOnlineSourceMissing},
				{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfOnlineSourceMissing},
			}
		}
		if contract.ID == "drafts.adopt" {
			contract.storeDependency = "draft-store+linux-mail-store"
		}
		if len(contract.dependencies) != 0 {
			contract.dependencies = append(contract.dependencies, commandDependency{
				Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline,
			})
		}
	}
	return commandCapability{
		ID:              contract.ID,
		Audience:        audience,
		Schema:          schema,
		EffectClass:     contract.effectClass,
		Confirmation:    contract.confirmation,
		StoreDependency: contract.storeDependency,
		Dependencies:    capabilityDependencyList(contract.dependencies),
		ResultStates:    slices.Clone(contract.resultStates),
		LimitRefs:       commandLimitReferences(contract),
	}
}

func capabilityDependencyList(dependencies []commandDependency) []commandDependency {
	if len(dependencies) == 0 {
		return []commandDependency{}
	}
	return slices.Clone(dependencies)
}

// commandContracts stays ordered so the human and JSON manifests remain
// deterministic. Every command ID is also resolved here for pre-dispatch
// dependency checks.
// enrichmentDependencies cover --with-threading and --with-excerpt, which fetch
// headers or a bounded prefix over IMAP when the local source is incomplete.
var enrichmentDependencies = []commandDependency{
	{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfEnrichmentSourceIncomplete},
	{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfEnrichmentSourceIncomplete},
}

var commandContracts = []commandContract{
	{
		ID: "capabilities", helpDescription: "Print command contract",
		effectClass: "read", confirmation: "none",
		storeDependency: "none",
		resultStates:    []string{"available"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "version", helpDescription: "Print the installed version",
		effectClass: "read", confirmation: "none",
		storeDependency: "none",
		resultStates:    []string{"available"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "update", handler: runUpdateCommand, helpDescription: "Check and install latest release",
		effectClass: "local-write", confirmation: "none",
		storeDependency: "none",
		dependencies:    []commandDependency{{Kind: dependencyKindNetwork, Target: dependencyTargetGitHubRelease, Condition: dependencyConditionAlways}},
		resultStates:    []string{"updated", "up_to_date"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "doctor", handler: runDoctor, helpDescription: "Verify the local MailCLI environment",
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies:    []commandDependency{{Kind: dependencyKindApp, Target: dependencyTargetMailApp, Condition: dependencyConditionIfDoctorLive}},
		resultStates:    []string{"healthy", "unhealthy"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "batch", handler: runBatch, helpDescription: "Execute bounded read/mutation batches",
		limitRefs:   []string{"batch_operations", "default_batch_concurrency", "maximum_batch_concurrency", "maximum_batch_items", "maximum_batch_input_bytes", "output_projection.message_fields", "output_projection.message_views"},
		effectClass: "batch", confirmation: "operation-dependent",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfBatchItemRequiresIMAP},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfBatchItemRequiresIMAP},
		},
		resultStates: []string{"complete", "partial"},
		mailService:  mailServiceForArguments,
		published:    true,
	},
	{
		ID: "accounts.list", handler: runAccountsList, helpDescription: "List configured accounts and sender identities",
		linuxHelp:   "Manage mail accounts",
		limitRefs:   []string{"sender_identity_scan_limit", "maximum_sender_identity_scan_limit", "sender_identity_coverage_states", "direct_ops_support_reasons", "supported_providers"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies:    []commandDependency{{Kind: dependencyKindApp, Target: dependencyTargetMailApp, Condition: dependencyConditionIfLocalStoreUnavailable}},
		resultStates:    []string{"complete", "partial", "bounded_identity_coverage"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "accounts.setup", helpDescription: "Configure an account and verify its IMAP and SMTP access",
		effectClass: "local-write", confirmation: "none", storeDependency: "account-config",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfConfiguringAccount},
			{Kind: dependencyKindNetwork, Target: dependencyTargetProviderDiscovery, Condition: dependencyConditionIfProviderDiscovery},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfIMAPConfigured},
			{Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfSMTPConfigured},
		},
		resultStates: []string{"configured", "smtp_removed", "candidate", "unknown_provider", "vault_rekeyed", "credentials_retired", "retirement_pending", "uncommitted", "publication_unknown"},
		linuxOnly:    true, published: true, requiresSignal: true,
	},
	{
		ID: "accounts.authorize", helpDescription: "Authorize a Linux account with Google or Microsoft",
		effectClass: "local-write", confirmation: "none", storeDependency: "account-config",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfIMAPConfigured},
			{Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfSMTPConfigured},
		},
		resultStates: []string{"authorized", "uncommitted", "publication_unknown"}, linuxOnly: true, published: true, requiresSignal: true,
	},
	{
		ID: "accounts.remove", helpDescription: "Disable an account and retire its owned credentials",
		effectClass: "local-write", confirmation: "required-flag", storeDependency: "account-config",
		dependencies: []commandDependency{{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionAlways}},
		resultStates: []string{"disabled", "uncommitted", "publication_unknown"}, linuxOnly: true, published: true, requiresSignal: true,
	},
	{
		ID: "vault.unlock", helpDescription: "Manage vault access",
		effectClass: "local-write", confirmation: "none", storeDependency: "account-config",
		dependencies: []commandDependency{{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionAlways}},
		resultStates: []string{"unlocked"}, linuxOnly: true, published: true, requiresSignal: true, emptyFamilyHelp: true,
	},
	{
		ID: "vault.lock", helpDescription: "Remove an interactive vault identity from the selected Linux keyring",
		effectClass: "local-write", confirmation: "none", storeDependency: "account-config",
		resultStates: []string{"locked"}, linuxOnly: true, published: true,
	},
	{
		ID: "vault.generate-service-key", helpDescription: "Create a protected Linux service vault identity",
		effectClass: "local-write", confirmation: "none", storeDependency: "none",
		resultStates: []string{"created"}, linuxOnly: true, published: true,
	},
	{
		ID: "mailboxes.list", handler: runMailboxesList, helpDescription: "List and resolve exact mailbox paths",
		limitRefs:       []string{"maximum_imap_list_response_bytes", "maximum_imap_list_response_lines", "maximum_imap_list_mailboxes"},
		emptyFamilyHelp: true,
		effectClass:     "read", confirmation: "none",
		storeDependency: "mail-store",
		resultStates:    []string{"complete"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "mailboxes.resolve", handler: runMailboxResolve,
		limitRefs:   []string{"maximum_imap_list_response_bytes", "maximum_imap_list_response_lines", "maximum_imap_list_mailboxes"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		resultStates:    []string{"resolved"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "messages.list", handler: runMessagesList, helpDescription: "List, search, read, reply, forward, organize",
		limitRefs:   []string{"maximum_page_size"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindApp, Target: dependencyTargetMailApp, Condition: dependencyConditionIfLocalStoreUnavailable},
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfEnrichmentSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfEnrichmentSourceIncomplete},
		},
		resultStates: []string{"complete"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.filter", handler: runMessagesFilter,
		limitRefs:   []string{"maximum_page_size", "search_pagination_consistency", "search_cursor_detects_index_drift", "search_candidate_count_default", "search_exact_count_bounded"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies:    enrichmentDependencies,
		resultStates:    []string{"complete", "partial", "search_cursor_stale", "search_index_changed", "search_count_limit_exceeded"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "messages.search", handler: runMessagesSearch,
		limitRefs:   []string{"maximum_page_size", "search_pagination_consistency", "search_cursor_detects_index_drift", "search_candidate_count_default", "search_exact_count_bounded"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies:    enrichmentDependencies,
		resultStates:    []string{"complete", "partial", "search_cursor_stale", "search_index_changed", "search_count_limit_exceeded", "search_budget_too_small"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "messages.get", handler: runMessagesGet,
		limitRefs:   []string{"maximum_raw_source_bytes", "raw_mime_read", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
		},
		resultStates: []string{"complete", "partial"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.raw", handler: runMessagesRaw,
		limitRefs:   []string{"maximum_raw_source_bytes", "raw_mime_read"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
		},
		resultStates: []string{"complete"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.state", handler: runMessageState,
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates: []string{"resolved"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.effect", handler: runMailboxEffect,
		helpDescription: "Inspect or observe an exact mailbox effect",
		effectClass:     "local-write", confirmation: "none", storeDependency: "linux-mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetAccountCredentials, Condition: dependencyConditionIfOnline},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfOnline},
			{Kind: dependencyKindNetwork, Target: dependencyTargetOAuthProvider, Condition: dependencyConditionIfOAuthOnline},
		},
		resultStates: []string{"dispatching", "observed", "settled", "conflict", "unresolved"},
		mailService:  mailServiceAlwaysRequired, published: true, requiresSignal: true,
	},
	{
		ID: "messages.thread", handler: runMessageThread,
		limitRefs:   []string{"maximum_page_size"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		resultStates:    []string{"complete", "partial"},
		mailService:     mailServiceAlwaysRequired,
		published:       true,
	},
	{
		ID: "messages.new", handler: runMessagesNew, helpDescription: "Compare recent IMAP headers with the local mail store",
		limitRefs:   []string{"imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates:   []string{"complete", "partial"},
		mailService:    mailServiceAlwaysRequired,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "attachments.list", handler: runAttachmentsList, helpDescription: "List and save received attachments",
		limitRefs:   []string{"maximum_raw_source_bytes"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
		},
		resultStates: []string{"complete", "partial"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "attachments.save", handler: runAttachmentsSaveCommand,
		limitRefs:   []string{"maximum_raw_source_bytes", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "filesystem-write", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
		},
		resultStates: []string{"saved"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "drafts.create", handler: runDraftCreateContext, helpDescription: "Create, preview, edit, hand off, and prune drafts",
		linuxHelp:   "Create and review drafts",
		limitRefs:   []string{"maximum_draft_input_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "local-write", confirmation: "none",
		storeDependency: "draft-store",
		resultStates:    []string{"created"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "drafts.list", handler: runDraftList,
		limitRefs:   []string{"maximum_page_size"},
		effectClass: "read", confirmation: "none",
		storeDependency: "draft-store",
		resultStates:    []string{"complete"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "drafts.inspect", handler: runDraftInspectCommand,
		effectClass: "read", confirmation: "none",
		storeDependency: "draft-store",
		resultStates:    []string{"complete"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "drafts.preview", handler: runDraftPreviewCommand,
		limitRefs:   []string{"maximum_draft_body_bytes"},
		effectClass: "read", confirmation: "none",
		storeDependency: "draft-store",
		resultStates:    []string{"complete"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "drafts.edit", handler: runDraftEdit,
		limitRefs:   []string{"maximum_draft_input_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		audience:    commandAudienceHuman,
		effectClass: "local-write", confirmation: "none",
		storeDependency: "draft-store",
		dependencies:    []commandDependency{{Kind: dependencyKindApp, Target: dependencyTargetEditor, Condition: dependencyConditionAlways}},
		resultStates:    []string{"updated", "up_to_date"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "drafts.handoff", handler: runDraftHandoff,
		limitRefs:   []string{"visible_compose_handoff", "visible_attachment_handoff", "maximum_compose_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "visible-compose", confirmation: "none",
		storeDependency:    "draft-store",
		dependencies:       []commandDependency{{Kind: dependencyKindApp, Target: dependencyTargetSystemComposeService, Condition: dependencyConditionAlways}},
		resultStates:       []string{"handed_off", "not_handed_off", "unknown"},
		mailService:        mailServiceNotRequired,
		published:          true,
		requiresSignal:     true,
		requiresMainThread: true,
	},
	{
		ID: "drafts.update", handler: runDraftUpdate,
		limitRefs:   []string{"maximum_draft_input_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "local-write", confirmation: "none",
		storeDependency: "draft-store",
		resultStates:    []string{"updated", "up_to_date"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "drafts.open", handler: runMailDraftOpen,
		limitRefs:   []string{"maximum_raw_source_bytes", "raw_mime_read", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "read", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
		},
		resultStates: []string{"complete", "partial"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "drafts.adopt", handler: runDraftAdopt,
		limitRefs:   []string{"maximum_raw_source_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "local-write", confirmation: "none",
		storeDependency: "draft-store+mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
		},
		resultStates:   []string{"created"},
		mailService:    mailServiceAlwaysRequired,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "drafts.send", handler: runDraftSend,
		limitRefs:   []string{"send_transport", "raw_mime_send", "supported_providers", "unsupported_provider_code", "provider_support_description", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "smtp-send", confirmation: "required-flag",
		storeDependency: "draft-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfSend},
			{Kind: dependencyKindNetwork, Target: dependencyTargetSMTP, Condition: dependencyConditionIfSend},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfSMTPAccepted},
		},
		resultStates:   []string{"sent", "sent_mirror_pending"},
		mailService:    mailServiceNotRequired,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "send.setup", handler: runPlatformSendSetup, helpDescription: "Store or remove app-specific SMTP send credentials",
		linuxHelp:   "Manage SMTP credentials",
		limitRefs:   []string{"supported_providers", "unsupported_provider_code", "provider_support_description"},
		effectClass: "keychain-write", confirmation: "none",
		storeDependency: "mail-store-if-no-account",
		dependencies:    []commandDependency{{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways}},
		resultStates:    []string{"stored", "removed"},
		mailService:     mailServiceForSendSetup,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "drafts.reconcile", handler: runDraftReconcile,
		limitRefs:   []string{"imap_connections_per_account", "maximum_imap_connections_per_account", "maximum_compose_body_bytes"},
		effectClass: "local-write+imap-write", confirmation: "none",
		storeDependency: "draft-store+mail-store-if-baseline",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfTransportClaimNeedsIMAPReconciliation},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfTransportClaimNeedsIMAPReconciliation},
		},
		resultStates:   []string{"sent_store_observed", "accepted_by_mail", "sent", "sent_mirror_pending", "outcome_unknown", "native_draft_observed", "draft_save_outcome_unknown"},
		mailService:    mailServiceForReconcile,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "drafts.discard", handler: runDraftDiscard,
		effectClass: "local-write", confirmation: "required-flag",
		storeDependency: "draft-store",
		resultStates:    []string{"discarded"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "drafts.prune", handler: runDraftPrune,
		effectClass: "local-write", confirmation: "required-flag",
		storeDependency: "draft-store",
		resultStates:    []string{"listed", "pruned"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "signatures.set", handler: runSignaturesSet, helpDescription: "Manage draft signatures",
		limitRefs:       []string{"maximum_draft_body_bytes"},
		emptyFamilyHelp: true,
		effectClass:     "local-write", confirmation: "none",
		storeDependency: "signature-config",
		resultStates:    []string{"saved"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "signatures.show", handler: runSignaturesShow,
		effectClass: "read", confirmation: "none",
		storeDependency: "signature-config",
		resultStates:    []string{"complete"},
		mailService:     mailServiceNotRequired,
		published:       true,
	},
	{
		ID: "signatures.remove", handler: runSignaturesRemove,
		effectClass: "local-write", confirmation: "none",
		storeDependency: "signature-config",
		resultStates:    []string{"removed"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "messages.reply", handler: runMessageReply,
		limitRefs:   []string{"maximum_draft_input_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "local-write", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
		},
		resultStates: []string{"created"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.forward", handler: runMessageForward,
		limitRefs:   []string{"maximum_raw_source_bytes", "maximum_draft_input_bytes", "maximum_draft_subject_bytes", "maximum_draft_body_bytes", "maximum_draft_recipients", "maximum_draft_attachments", "maximum_draft_attachment_bytes"},
		effectClass: "local-write", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalSourceIncomplete},
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfLocalAttachmentBytesUnavailable},
		},
		resultStates:   []string{"created"},
		mailService:    mailServiceAlwaysRequired,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "messages.mark", handler: runMessageMark,
		limitRefs:   []string{"mutation_transport", "supported_providers", "unsupported_provider_code", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "imap-write", confirmation: "draft-flag",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates: []string{"updated", "up_to_date"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.move", handler: runMessageMove,
		limitRefs:   []string{"mutation_transport", "supported_providers", "unsupported_provider_code", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "imap-write", confirmation: "draft-flag",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates: []string{"moved"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.copy", handler: runMessageCopy,
		limitRefs:   []string{"mutation_transport", "supported_providers", "unsupported_provider_code", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "imap-write", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates: []string{"copied"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "messages.delete", handler: runMessageDelete,
		limitRefs:   []string{"mutation_transport", "supported_providers", "unsupported_provider_code", "imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "imap-write", confirmation: "required-and-draft-flags",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionAlways},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionAlways},
		},
		resultStates: []string{"deleted"},
		mailService:  mailServiceAlwaysRequired,
		published:    true,
	},
	{
		ID: "sync", handler: runSync, helpDescription: "Refresh local mail via Mail.app; new mail: messages new",
		linuxHelp:   "Sync local mail over IMAP; --check compares",
		limitRefs:   []string{"imap_connections_per_account", "maximum_imap_connections_per_account"},
		effectClass: "mail-write", confirmation: "none",
		storeDependency: "mail-store",
		dependencies: []commandDependency{
			{Kind: dependencyKindCredential, Target: dependencyTargetKeychain, Condition: dependencyConditionIfSyncCheck},
			{Kind: dependencyKindNetwork, Target: dependencyTargetIMAP, Condition: dependencyConditionIfSyncCheck},
			{Kind: dependencyKindApp, Target: dependencyTargetMailApp, Condition: dependencyConditionIfSyncDefault},
		},
		resultStates:   []string{"triggered", "checked_complete", "checked_incomplete"},
		mailService:    mailServiceAlwaysRequired,
		published:      true,
		requiresSignal: true,
	},
	{
		ID: "drafts.handoff-reconcile", handler: runDraftHandoffReconcile,
		effectClass: "local-write", confirmation: "required-flag",
		storeDependency: "draft-store",
		resultStates:    []string{"confirmed_opened", "confirmed_failed"},
		mailService:     mailServiceNotRequired,
		published:       true,
		requiresSignal:  true,
	},
	{
		ID: "restore.begin", handler: runRestoreBegin,
		helpDescription: "Start Linux recovery",
		effectClass:     "local-write", confirmation: "required-flag", storeDependency: "linux-mail-store",
		resultStates: []string{"begun", "already_begun"},
		published:    true, requiresSignal: true,
	},
}

func init() {
	// Capabilities and version read this table, so their handlers are assigned after table initialization.
	for index := range commandContracts {
		switch commandContracts[index].ID {
		case "capabilities":
			commandContracts[index].handler = runCapabilitiesCommand
		case "version":
			commandContracts[index].handler = runVersionCommand
		case "accounts.list":
			commandContracts[index].familyHandler = runAccounts
		case "accounts.setup", "accounts.authorize", "accounts.remove":
			commandContracts[index].handler = platformAccountHandler(commandContracts[index].ID)
		case "vault.unlock", "vault.lock", "vault.generate-service-key":
			commandContracts[index].handler = platformAccountHandler(commandContracts[index].ID)
			if commandContracts[index].ID == "vault.unlock" && commandAvailable(commandContracts[index]) {
				commandContracts[index].familyHandler = runVaultCommandFamily
			}
		case "mailboxes.list":
			commandContracts[index].familyHandler = runMailboxes
		case "messages.list", "messages.new":
			commandContracts[index].familyHandler = runMessages
		case "attachments.list":
			commandContracts[index].familyHandler = runAttachments
		case "drafts.create":
			commandContracts[index].familyHandler = runDrafts
		case "signatures.set":
			commandContracts[index].familyHandler = runSignatures
		case "send.setup":
			commandContracts[index].familyHandler = runSendCommandFamily
		case "restore.begin":
			commandContracts[index].familyHandler = runRestoreFamily
		}
	}
}

func commandContractForArgs(args []string) (*commandContract, []string) {
	if len(args) == 0 {
		return nil, nil
	}
	for index := range commandContracts {
		contract := &commandContracts[index]
		parts := strings.SplitN(contract.ID, ".", 2)
		if parts[0] != args[0] {
			continue
		}
		if len(parts) == 1 {
			return contract, args[1:]
		}
		if len(args) > 1 && args[1] == parts[1] {
			return contract, args[2:]
		}
	}
	return nil, nil
}

// expandDottedCommand rewrites a command written as its published ID
// (messages.raw) into its words (messages raw), so capability IDs and
// next.command values run as given. Only the first argument that is not a
// global output flag is rewritten, and only when its first segment names a
// command family; flag values and operands stay unchanged.
func expandDottedCommand(args []string) []string {
	for index, argument := range args {
		if mode, err := outputFlagMode(argument); err != nil || mode != "" {
			continue
		}
		family, subcommand, dotted := strings.Cut(argument, ".")
		if !dotted || subcommand == "" || len(commandFamilyChoices(family)) == 0 {
			return args
		}
		return slices.Concat(args[:index], []string{family, subcommand}, args[index+1:])
	}
	return args
}

// topLevelCommandChoices lists the first command words available on this
// platform, in contract order.
func topLevelCommandChoices() []string {
	choices := []string{}
	for _, contract := range commandContracts {
		first, _, _ := strings.Cut(contract.ID, ".")
		if commandAvailable(contract) && !slices.Contains(choices, first) {
			choices = append(choices, first)
		}
	}
	return choices
}

func commandFamilyChoices(family string) []string {
	return nativePlatformContract().commandFamilyChoices(family)
}

func (platform platformContract) commandFamilyChoices(family string) []string {
	prefix := family + "."
	choices := make([]string, 0)
	for _, contract := range commandContracts {
		if !platform.commandAvailable(contract) || !strings.HasPrefix(contract.ID, prefix) {
			continue
		}
		choice := strings.TrimPrefix(contract.ID, prefix)
		if !strings.Contains(choice, ".") {
			choices = append(choices, choice)
		}
	}
	return choices
}

func commandFamilyContract(family string) *commandContract {
	prefix := family + "."
	for index := range commandContracts {
		if commandAvailable(commandContracts[index]) && strings.HasPrefix(commandContracts[index].ID, prefix) {
			return &commandContracts[index]
		}
	}
	return nil
}

func commandContractForFamily(family, subcommand string) *commandContract {
	wanted := family + "." + subcommand
	for index := range commandContracts {
		if commandContracts[index].ID == wanted {
			return &commandContracts[index]
		}
	}
	return nil
}

func commandFamilyShowsHelpWhenEmpty(family string) bool {
	contract := commandFamilyContract(family)
	return contract != nil && contract.emptyFamilyHelp
}

func (platform platformContract) commandRootContracts() []commandContract {
	roots := make([]commandContract, 0, len(commandContracts))
	seen := make(map[string]struct{}, len(commandContracts))
	for _, contract := range commandContracts {
		if !platform.commandAvailable(contract) {
			continue
		}
		parts := strings.SplitN(contract.ID, ".", 2)
		if _, exists := seen[parts[0]]; exists {
			continue
		}
		seen[parts[0]] = struct{}{}
		if platform.isLinux() && contract.linuxHelp != "" {
			contract.helpDescription = contract.linuxHelp
		}
		roots = append(roots, contract)
	}
	return roots
}

func publishedCommandCapabilities() ([]commandCapability, error) {
	schemas, err := embeddedCommandSchemaCatalog()
	if err != nil {
		return nil, err
	}
	return nativePlatformContract().publishedCommandCapabilities(schemas)
}

func (platform platformContract) publishedCommandCapabilities(schemas map[string]json.RawMessage) ([]commandCapability, error) {
	commands := make([]commandCapability, 0, len(commandContracts))
	for _, contract := range commandContracts {
		if !contract.published || !platform.commandAvailable(contract) {
			continue
		}
		schema, err := schemaFromCatalog(schemas, contract.ID)
		if err != nil {
			return nil, err
		}
		commands = append(commands, platform.commandCapabilityFor(contract, schema))
	}
	return commands, nil
}
