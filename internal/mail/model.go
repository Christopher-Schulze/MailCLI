package mail

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"time"

	"mailcli/internal/accounts"
)

const (
	DefaultPageLimit               = 20
	MaximumPageLimit               = 200
	DefaultSenderIdentityScanLimit = 2000
	MaximumSenderIdentityScanLimit = 10000
	MaximumDraftSubjectBytes       = 64 * 1024
	MaximumDraftBodyBytes          = 4 * 1024 * 1024
	MaximumDraftRecipients         = 200
	MaximumDraftAttachments        = 100
	MaximumDraftAttachmentBytes    = int64(512 * 1024 * 1024)
	MaximumComposeBodyBytes        = 16 * 1024 * 1024
	MaximumRawSourceBytes          = int64(64 * 1024 * 1024)
	// LocalReadTimeout bounds one local Mail-store read before any fallback.
	LocalReadTimeout     = 60 * time.Second
	SendReceiptRetention = 30 * 24 * time.Hour
)

type SenderIdentityCoverageSource string

type SenderIdentityCoverageState string

const (
	SenderIdentityCoverageSourceSentHistory    SenderIdentityCoverageSource = "sent_history"
	SenderIdentityCoverageSourceMailApp        SenderIdentityCoverageSource = "mail_app"
	SenderIdentityCoverageSourceAccountBinding SenderIdentityCoverageSource = "account_binding"
	SenderIdentityCoverageSourceConfigured     SenderIdentityCoverageSource = SenderIdentityCoverageSourceAccountBinding
	SenderIdentityCoverageSourceUnknown        SenderIdentityCoverageSource = "unknown"
	SenderIdentityCoverageSourceNotApplicable  SenderIdentityCoverageSource = "not_applicable"

	SenderIdentityCoverageStateComplete      SenderIdentityCoverageState = "complete"
	SenderIdentityCoverageStateBounded       SenderIdentityCoverageState = "bounded"
	SenderIdentityCoverageStateNotObserved   SenderIdentityCoverageState = "not_observed"
	SenderIdentityCoverageStateNoValidSender SenderIdentityCoverageState = "no_valid_sender"
	SenderIdentityCoverageStateNoSentMailbox SenderIdentityCoverageState = "no_sent_mailbox"
	SenderIdentityCoverageStateConfigured    SenderIdentityCoverageState = "configured"
	SenderIdentityCoverageStateUnavailable   SenderIdentityCoverageState = "unavailable"
	SenderIdentityCoverageStateNotApplicable SenderIdentityCoverageState = "not_applicable"
)

type SenderIdentityCoverage struct {
	Source           SenderIdentityCoverageSource `json:"source"`
	State            SenderIdentityCoverageState  `json:"state"`
	ObservedMessages int                          `json:"observed_messages"`
	Limit            int                          `json:"limit"`
	MoreAvailable    bool                         `json:"more_available"`
}

// DirectOpsReason is the machine-readable explanation for
// Account.DirectOpsSupported. The values are part of the accounts.list
// contract and must stay in sync with DirectOpsSupportReasons.
type DirectOpsReason string

const (
	DirectOpsReasonProviderSupported   DirectOpsReason = "provider_supported"
	DirectOpsReasonBindingHosts        DirectOpsReason = "binding_hosts"
	DirectOpsReasonUnsupportedProvider DirectOpsReason = "unsupported_provider"
)

// DirectOpsSupportReasons enumerates every published DirectOpsReason value.
var DirectOpsSupportReasons = []DirectOpsReason{
	DirectOpsReasonProviderSupported,
	DirectOpsReasonBindingHosts,
	DirectOpsReasonUnsupportedProvider,
}

type AccountType string

const (
	AccountTypeIMAP    AccountType = "imap"
	AccountTypeLocal   AccountType = "local"
	AccountTypeUnknown AccountType = "unknown"
)

type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail"`
}

type DiagnosticReport struct {
	Checks []Check `json:"checks"`
}

type DiagnosticTiming struct {
	Phase        string  `json:"phase"`
	Milliseconds float64 `json:"milliseconds"`
}

type Account struct {
	Ref                        string                 `json:"ref"`
	Name                       string                 `json:"name"`
	Type                       AccountType            `json:"type"`
	DisplayName                string                 `json:"display_name"`
	EmailAddresses             []string               `json:"email_addresses"`
	DiscoveredSenderIdentities []string               `json:"discovered_sender_identities"`
	ConfiguredSenderAliases    []string               `json:"configured_sender_aliases"`
	IdentityCoverage           SenderIdentityCoverage `json:"identity_coverage"`
	// DirectOpsSupported reports whether at least one permitted sender
	// identity resolves direct SMTP/IMAP endpoints through the same
	// provider/binding resolution the mutation and send paths use.
	// DirectOpsReason explains the outcome machine-readably.
	DirectOpsSupported bool            `json:"direct_ops_supported"`
	DirectOpsReason    DirectOpsReason `json:"direct_ops_reason"`
	// State is "ok" or "degraded"; degraded accounts carry a reason and
	// keep empty identities rather than breaking the whole listing. The
	// remediation tells callers how to restore a usable account state.
	State               string             `json:"state"`
	DegradedReason      string             `json:"degraded_reason,omitempty"`
	DegradedRemediation string             `json:"degraded_remediation,omitempty"`
	Linux               *LinuxAccountState `json:"linux,omitempty"`
}

type LinuxAccountState struct {
	Revision               uint64                     `json:"revision"`
	Enabled                bool                       `json:"enabled"`
	CredentialBackend      accounts.CredentialBackend `json:"credential_backend,omitempty"`
	Readiness              *accounts.Readiness        `json:"readiness,omitempty"`
	AmbiguousSenderAliases []string                   `json:"ambiguous_sender_aliases"`
	RetirementRevisions    []uint64                   `json:"retirement_revisions,omitempty"`
}

type Mailbox struct {
	Ref                    string   `json:"ref"`
	AccountRef             string   `json:"account_ref"`
	Name                   string   `json:"name"`
	Path                   []string `json:"path"`
	UnreadCount            int      `json:"unread_count"`
	MessageCount           int      `json:"message_count"`
	LocalMessagesAvailable bool     `json:"local_messages_available"`
}

type Recipient struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type Attachment struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	MIMEType   *string `json:"mime_type"`
	Size       int64   `json:"size"`
	SizeKnown  bool    `json:"size_known"`
	Downloaded bool    `json:"downloaded"`
}

type SavedAttachment struct {
	AttachmentID string `json:"attachment_id"`
	Path         string `json:"path"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
}

// AttachmentEvidence is the immutable byte proof returned by an attachment
// writer. Path and Identity bind the proof to the output it owns; callers
// must still recheck that path identity before reusing the proof.
type AttachmentEvidence struct {
	Path     string      `json:"-"`
	Size     int64       `json:"-"`
	SHA256   string      `json:"-"`
	Identity os.FileInfo `json:"-"`
}

// AttachmentEvidenceGateway is an optional extension of Gateway used by
// attachment writers that can return proof from the authoritative copy pass.
// Gateways that do not implement it retain the safe inspect-after-publish
// fallback.
type AttachmentEvidenceGateway interface {
	SaveAttachmentToWithEvidence(
		ctx context.Context,
		messageRef string,
		attachmentID string,
		outputPath string,
	) (AttachmentEvidence, error)
}

// ErrAttachmentWriteLimit reports that an attachment write stopped because the
// bytes would exceed the limit set with WithAttachmentWriteLimit. The partial
// output is removed.
var ErrAttachmentWriteLimit = errors.New("attachment write exceeds the remaining byte budget")

type attachmentWriteLimitKey struct{}

// WithAttachmentWriteLimit bounds the attachment bytes a ReadGateway writes
// with the returned context, so a caller with a running total (draft adoption)
// stops a write as soon as it would cross the remaining budget. Negative
// limits are treated as zero.
func WithAttachmentWriteLimit(ctx context.Context, limit int64) context.Context {
	return context.WithValue(ctx, attachmentWriteLimitKey{}, min(max(limit, 0), math.MaxInt64-1))
}

// AttachmentWriteLimit returns the limit set with WithAttachmentWriteLimit.
func AttachmentWriteLimit(ctx context.Context) (int64, bool) {
	limit, ok := ctx.Value(attachmentWriteLimitKey{}).(int64)
	return limit, ok
}

type SaveAttachmentRequest struct {
	MessageRef   string
	AttachmentID string
	OutputPath   string
}

type DraftKind string

type DraftBodyFormat string

const (
	DraftKindNew     DraftKind = "new"
	DraftKindReply   DraftKind = "reply"
	DraftKindForward DraftKind = "forward"

	DraftBodyPlain    DraftBodyFormat = "plain"
	DraftBodyMarkdown DraftBodyFormat = "markdown"
	DraftBodyHTML     DraftBodyFormat = "html"
)

const (
	ContentDiagnosticRemovedElement   = "removed_element"
	ContentDiagnosticRemovedAttribute = "removed_attribute"
	ContentDiagnosticUnsafeAttribute  = "unsafe_attribute_removed"
	ContentDiagnosticUnsafeURL        = "unsafe_url_removed"
	ContentDiagnosticUnsafeStyle      = "unsafe_style_removed"
	ContentDiagnosticRemoteResource   = "remote_resource_removed"
)

// ContentDiagnostic records a deterministic, value-free transformation made
// while preparing a rich draft. It excludes source values so diagnostics are
// safe to expose in structured output and logs.
type ContentDiagnostic struct {
	Code      string `json:"code"`
	Element   string `json:"element,omitempty"`
	Attribute string `json:"attribute,omitempty"`
}

type DraftInput struct {
	AccountRef  string          `json:"account_ref,omitempty"`
	From        string          `json:"from,omitempty"`
	To          []Recipient     `json:"to,omitempty"`
	CC          []Recipient     `json:"cc,omitempty"`
	BCC         []Recipient     `json:"bcc,omitempty"`
	Subject     string          `json:"subject,omitempty"`
	Body        string          `json:"body"`
	BodyFormat  DraftBodyFormat `json:"body_format,omitempty"`
	Attachments []string        `json:"attachments,omitempty"`
	// The Set fields preserve whether a caller supplied a field. They are
	// intentionally excluded from JSON because the field's presence is
	// carried by the corresponding JSON key itself. SubjectSet, ToSet, and
	// CCSet drive reply derivation; the full set additionally drives
	// patch-merge semantics on draft update.
	AccountRefSet  bool `json:"-"`
	FromSet        bool `json:"-"`
	ToSet          bool `json:"-"`
	CCSet          bool `json:"-"`
	BCCSet         bool `json:"-"`
	SubjectSet     bool `json:"-"`
	BodySet        bool `json:"-"`
	BodyFormatSet  bool `json:"-"`
	AttachmentsSet bool `json:"-"`
}

type DraftAttachment struct {
	Path         string `json:"path"`
	Filename     string `json:"filename,omitempty"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	ModTimeNanos int64  `json:"mod_time_nanos,omitempty"`
}

// EffectiveFilename returns the validated visible attachment name when present,
// falling back to filepath.Base(Path) for caller-owned and legacy entries.
func (a DraftAttachment) EffectiveFilename() string {
	if a.Filename != "" {
		return a.Filename
	}
	return filepath.Base(a.Path)
}

type DraftSignatureAction string

const (
	DraftSignatureActionKeep   DraftSignatureAction = ""
	DraftSignatureActionApply  DraftSignatureAction = "apply"
	DraftSignatureActionRemove DraftSignatureAction = "remove"
)

// Signature configures one per-account, per-sender MailCLI draft signature.
type Signature struct {
	AccountID string          `json:"account_id"`
	From      string          `json:"from"`
	Format    DraftBodyFormat `json:"format"`
	Body      string          `json:"body"`
}

// SignatureDocument is the versioned owner-private signatures.json payload.
type SignatureDocument struct {
	SchemaVersion int         `json:"schema_version"`
	Signatures    []Signature `json:"signatures"`
}

// DraftSignatureSnapshot stores the frozen signature applied to a draft revision.
// Later changes to signatures.json never alter an existing draft's snapshot.
type DraftSignatureSnapshot struct {
	AccountID string          `json:"account_id"`
	From      string          `json:"from"`
	Format    DraftBodyFormat `json:"format"`
	Body      string          `json:"body"`
}

// DraftQuoteSnapshot stores the frozen forwarded-message quote for a draft revision.
type DraftQuoteSnapshot struct {
	From    string          `json:"from,omitempty"`
	Date    string          `json:"date,omitempty"`
	Subject string          `json:"subject,omitempty"`
	To      string          `json:"to,omitempty"`
	CC      string          `json:"cc,omitempty"`
	Format  DraftBodyFormat `json:"format"`
	Body    string          `json:"body"`
}

type Draft struct {
	Ref                           string                   `json:"ref"`
	Revision                      string                   `json:"revision"`
	Kind                          DraftKind                `json:"kind"`
	AccountRef                    string                   `json:"account_ref,omitempty"`
	SourceRef                     string                   `json:"source_ref,omitempty"`
	ReplyAll                      bool                     `json:"reply_all,omitempty"`
	SourceMessageID               string                   `json:"source_message_id,omitempty"`
	SourceReferences              string                   `json:"source_references,omitempty"`
	From                          string                   `json:"from,omitempty"`
	To                            []Recipient              `json:"to"`
	CC                            []Recipient              `json:"cc"`
	BCC                           []Recipient              `json:"bcc"`
	Subject                       string                   `json:"subject,omitempty"`
	Body                          string                   `json:"body"`
	BodyFormat                    DraftBodyFormat          `json:"body_format"`
	BodySource                    string                   `json:"body_source,omitempty"`
	BodyHTML                      string                   `json:"body_html,omitempty"`
	ContentDiagnostics            []ContentDiagnostic      `json:"content_diagnostics"`
	Attachments                   []DraftAttachment        `json:"attachments"`
	CreatedAt                     time.Time                `json:"created_at"`
	UpdatedAt                     time.Time                `json:"updated_at"`
	SendAttempt                   *SendAttempt             `json:"send_attempt,omitempty"`
	SaveAttempt                   *DraftSaveAttempt        `json:"save_attempt,omitempty"`
	HandoffAttempt                *HandoffAttempt          `json:"handoff_attempt,omitempty"`
	PreparedSendBaseline          *SendObservationBaseline `json:"-"`
	PreparedSaveBaseline          *SendObservationBaseline `json:"-"`
	ExpectedNativeAttachmentCount int                      `json:"-"`
	ExpectedAttachmentCount       *int                     `json:"-"`
	ExpectedBody                  *string                  `json:"-"`
	restoreEpoch                  string
	adoptedPlainAlternative       bool
	quote                         *DraftQuoteSnapshot
	signature                     *DraftSignatureSnapshot
}

// HasSnapshots reports whether the draft carries frozen quote or signature snapshots.
func (d Draft) HasSnapshots() bool {
	return d.quote != nil || d.signature != nil
}

// EditableBodySource returns the authored source for editing and update merges.
// Snapshot presence distinguishes an intentionally empty authored body from
// legacy plain storage where BodySource is omitted.
func (d Draft) EditableBodySource() string {
	if d.BodyFormat != DraftBodyPlain || d.HasSnapshots() {
		return d.BodySource
	}
	return d.Body
}

// SignatureSnapshot returns a defensive copy of the draft's frozen signature, if any.
func (d Draft) SignatureSnapshot() *DraftSignatureSnapshot {
	return cloneDraftSignatureSnapshot(d.signature)
}

// QuoteSnapshot returns a defensive copy of the draft's frozen quote, if any.
func (d Draft) QuoteSnapshot() *DraftQuoteSnapshot {
	return cloneDraftQuoteSnapshot(d.quote)
}

func cloneDraftSignatureSnapshot(value *DraftSignatureSnapshot) *DraftSignatureSnapshot {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

func cloneDraftQuoteSnapshot(value *DraftQuoteSnapshot) *DraftQuoteSnapshot {
	if value == nil {
		return nil
	}
	clone := *value
	return &clone
}

type SavedDraft struct {
	LocalDraftRef string         `json:"local_draft_ref"`
	Message       MessageSummary `json:"message"`
}

// DraftSummary is the list-view of a draft: envelope metadata plus
// metadata-only send/save attempt state, never body, HTML, raw MIME, or
// attachment content. Lists must stay cheap: building a summary never
// re-renders Markdown/HTML bodies.
type DraftSummary struct {
	Ref             string                      `json:"ref"`
	Kind            DraftKind                   `json:"kind"`
	AccountRef      string                      `json:"account_ref,omitempty"`
	Subject         string                      `json:"subject,omitempty"`
	From            string                      `json:"from,omitempty"`
	To              []Recipient                 `json:"to"`
	CC              []Recipient                 `json:"cc"`
	CreatedAt       time.Time                   `json:"created_at"`
	UpdatedAt       time.Time                   `json:"updated_at"`
	BodyFormat      DraftBodyFormat             `json:"body_format"`
	AttachmentCount int                         `json:"attachment_count"`
	EverSent        bool                        `json:"ever_sent"`
	SendAttempt     *DraftSendAttemptSummary    `json:"send_attempt,omitempty"`
	SaveAttempt     *DraftSaveAttemptSummary    `json:"save_attempt,omitempty"`
	HandoffAttempt  *DraftHandoffAttemptSummary `json:"handoff_attempt,omitempty"`
	StateError      string                      `json:"state_error,omitempty"`
}

// DraftSendAttemptSummary is the metadata-only list projection of SendAttempt.
// Materialized content is intentionally excluded. AcceptedByMail and
// SentStoreObserved remain compatibility aliases; use SubmissionAccepted and
// SentCopyObserved for precise send evidence.
type DraftSendAttemptSummary struct {
	ID                  string                   `json:"id"`
	DraftRevision       string                   `json:"draft_revision,omitempty"`
	StartedAt           time.Time                `json:"started_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
	MessageID           string                   `json:"message_id,omitempty"`
	EnvelopeFingerprint string                   `json:"envelope_fingerprint,omitempty"`
	MIMEFingerprint     string                   `json:"mime_fingerprint,omitempty"`
	RecoveryIdentity    *SendRecoveryIdentity    `json:"recovery_identity,omitempty"`
	Outcome             SendOutcome              `json:"outcome"`
	InvocationStarted   bool                     `json:"invocation_started"`
	AcceptedByMail      bool                     `json:"accepted_by_mail"`
	SubmissionAccepted  bool                     `json:"submission_accepted"`
	SentStoreObserved   bool                     `json:"sent_store_observed"`
	SentCopyObserved    bool                     `json:"sent_copy_observed"`
	ObservedMessageRef  string                   `json:"observed_message_ref,omitempty"`
	ObservationBaseline *SendObservationBaseline `json:"observation_baseline,omitempty"`
	Transport           *TransportEvidence       `json:"transport,omitempty"`
}

// DraftSaveAttemptSummary is the metadata-only list projection of
// DraftSaveAttempt. Materialized content is intentionally excluded.
type DraftSaveAttemptSummary struct {
	ID                  string                   `json:"id"`
	StartedAt           time.Time                `json:"started_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
	InvocationStarted   bool                     `json:"invocation_started"`
	AcceptedByMail      bool                     `json:"accepted_by_mail"`
	ObservedMessageRef  string                   `json:"observed_message_ref,omitempty"`
	ObservationBaseline *SendObservationBaseline `json:"observation_baseline"`
}

// HandoffOutcome describes the durable lifecycle of a visible compose
// request. A confirmed completion means only that NSSharingService reported
// success; it never proves that Mail saved, sent, or closed a window.
type HandoffOutcome string

const (
	HandoffOutcomePrepared        HandoffOutcome = "prepared"
	HandoffOutcomeDispatched      HandoffOutcome = "dispatched"
	HandoffOutcomeConfirmedOpened HandoffOutcome = "confirmed_opened"
	HandoffOutcomeConfirmedFailed HandoffOutcome = "confirmed_failed"
	HandoffOutcomeCanceled        HandoffOutcome = "canceled_before_dispatch"
	HandoffOutcomeUnknown         HandoffOutcome = "outcome_unknown"
)

type HandoffResolution string

const (
	HandoffResolutionOpened HandoffResolution = "opened"
	HandoffResolutionFailed HandoffResolution = "failed"
)

type HandoffSnapshot struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type HandoffAttempt struct {
	ID                string            `json:"id"`
	DraftRef          string            `json:"draft_ref"`
	StartedAt         time.Time         `json:"started_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
	Outcome           HandoffOutcome    `json:"outcome"`
	DispatchStarted   bool              `json:"dispatch_started"`
	SnapshotsRetained bool              `json:"snapshots_retained"`
	Snapshots         []HandoffSnapshot `json:"snapshots"`
}

// DraftHandoffAttemptSummary is the metadata-only list projection of a
// retained visible-compose attempt. It contains no attachment paths or
// content, only enough evidence to select the required reconciliation.
type DraftHandoffAttemptSummary struct {
	ID                string         `json:"id"`
	StartedAt         time.Time      `json:"started_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
	Outcome           HandoffOutcome `json:"outcome"`
	DispatchStarted   bool           `json:"dispatch_started"`
	SnapshotsRetained bool           `json:"snapshots_retained"`
	SnapshotCount     int            `json:"snapshot_count"`
	SnapshotBytes     int64          `json:"snapshot_bytes"`
}

type HandoffReconcileResult struct {
	DraftRef          string         `json:"draft_ref"`
	AttemptID         string         `json:"attempt_id"`
	Outcome           HandoffOutcome `json:"outcome"`
	SnapshotsRetained bool           `json:"snapshots_retained"`
}

type CreateDraftRequest struct {
	Kind             DraftKind
	SourceRef        string
	ReplyAll         bool
	SourceMessageID  string
	SourceReferences string
	Input            DraftInput
	NoSignature      bool
	Quote            *DraftQuoteSnapshot
	// preassignedRef and allowEmptyRecipients are internal-only options used by
	// store-draft adoption: adopted attachment files live under a ref-derived
	// name inside the draft root, so the ref must exist before the draft is
	// prepared, and an unfinished Mail.app draft may legitimately have no
	// recipients yet. Neither field is reachable through JSON input.
	preassignedRef       string
	allowEmptyRecipients bool
	signature            *DraftSignatureSnapshot
}

type CreateForwardDraftRequest struct {
	SourceRef          string
	Input              DraftInput
	NoSignature        bool
	IncludeOriginal    bool
	IncludeAttachments bool
	AsAttachment       bool
}

// ForwardSource holds one verified, source-bound session for forwarding a
// message's headers, optional quote body, and optional detected attachments
// without performing duplicate full hydrations.
type ForwardSource interface {
	ThreadSource() ThreadSource
	Message() Message
	BodyComplete() bool
	AttachmentsComplete() bool
	SaveAttachmentTo(ctx context.Context, attachmentID string, outputPath string) error
	VerifyIdentity(ctx context.Context) error
	Close() error
}

// ForwardAttachmentStage consumes one decoded MIME part synchronously. The
// callback writes exclusively to the requested path with a remaining byte budget.
type ForwardAttachmentStage func(index int, save func(path string, remaining int64) error) error

type ForwardMIMEAttachmentSource interface {
	StageMIMEAttachments(context.Context, ForwardAttachmentStage) (bool, error)
}

// ForwardSourceProvider is an optional ReadGateway extension implemented by
// store-backed gateways so quote and attachment forwarding share one verified
// source and at most one full hydration per operation.
type ForwardSourceProvider interface {
	OpenForwardSource(ctx context.Context, ref string, includeOriginal bool, includeAttachments bool) (ForwardSource, error)
}

type UpdateDraftRequest struct {
	Ref              string
	ExpectedRevision string
	Input            DraftInput
	SignatureAction  DraftSignatureAction
}

type SendDraftRequest struct {
	Ref              string
	ExpectedRevision string
}

type SendOutcome string

const (
	SendOutcomeObserved      SendOutcome = "sent_store_observed"
	SendOutcomeAccepted      SendOutcome = "accepted_by_mail"
	SendOutcomeSent          SendOutcome = "sent"
	SendOutcomeMirrorPending SendOutcome = "sent_mirror_pending"
	SendOutcomeUnknown       SendOutcome = "outcome_unknown"
)

type SendObservationBaseline struct {
	StoreUUID      string  `json:"store_uuid"`
	MaximumRowID   int64   `json:"maximum_row_id"`
	CapturedUnix   int64   `json:"captured_unix"`
	SentMailboxIDs []int64 `json:"sent_mailbox_ids"`
}

// AcceptedMessageSpool identifies the immutable MIME bytes retained across the
// SMTP submission boundary while Sent mirroring remains unresolved. The spool
// path is derived from the draft reference and is never serialized.
type AcceptedMessageSpool struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// SendRecoveryIdentity pins Sent recovery to the original nonsecret IMAP
// target. Passwords are deliberately excluded so credential rotation is safe.
type SendRecoveryIdentity struct {
	AccountID       string `json:"account_id,omitempty"`
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Username        string `json:"username"`
	StoreUUID       string `json:"store_uuid,omitempty"`
	TLSMode         string `json:"tls_mode,omitempty"`
	AuthMethod      string `json:"auth_method,omitempty"`
	SentMailbox     string `json:"sent_mailbox,omitempty"`
	SentUIDValidity uint32 `json:"sent_uidvalidity,omitempty"`
}

type sendAttachmentMIME struct {
	Index     int    `json:"index"`
	Filename  string `json:"filename"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	Charset   string `json:"charset,omitempty"`
}

type SendAttempt struct {
	ID                  string                   `json:"id"`
	DraftRevision       string                   `json:"draft_revision,omitempty"`
	StartedAt           time.Time                `json:"started_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
	MessageID           string                   `json:"message_id,omitempty"`
	EnvelopeFingerprint string                   `json:"envelope_fingerprint,omitempty"`
	MIMEFingerprint     string                   `json:"mime_fingerprint,omitempty"`
	RecoverySpool       *AcceptedMessageSpool    `json:"recovery_spool,omitempty"`
	RecoveryIdentity    *SendRecoveryIdentity    `json:"recovery_identity,omitempty"`
	Outcome             SendOutcome              `json:"outcome"`
	InvocationStarted   bool                     `json:"invocation_started"`
	AcceptedByMail      bool                     `json:"accepted_by_mail"`
	SentStoreObserved   bool                     `json:"sent_store_observed"`
	ObservedMessageRef  string                   `json:"observed_message_ref,omitempty"`
	ObservationBaseline *SendObservationBaseline `json:"observation_baseline,omitempty"`
	Materialized        *SendMaterialization     `json:"materialized,omitempty"`
	Transport           *TransportEvidence       `json:"transport,omitempty"`

	envelopePolicy  string
	mimePolicy      string
	mimeAttachments []sendAttachmentMIME
}

// TransportEvidence records the deterministic proof of a direct SMTP
// submission and its Sent-mailbox mirror. ServerResponse is the final SMTP
// response line, SubmissionAccepted records that final 2yz response after
// DATA, MessageID the submitted Message-ID, MirrorMailbox the Sent
// mailbox holding the message, MirrorRef the server ref of that message if it
// could be named, MirrorAttemptID identifies the latest durable
// mirror boundary, MirrorAttempted records that boundary, and
// MirrorOutcomeUnknown forbids replay after an ambiguous APPEND.
type TransportEvidence struct {
	ServerResponse       string `json:"server_response,omitempty"`
	MessageID            string `json:"message_id,omitempty"`
	SubmissionStage      string `json:"submission_stage,omitempty"`
	SubmissionAccepted   bool   `json:"submission_accepted,omitempty"`
	MirrorMailbox        string `json:"mirror_mailbox,omitempty"`
	MirrorUIDValidity    uint32 `json:"mirror_uidvalidity,omitempty"`
	MirrorUID            uint32 `json:"mirror_uid,omitempty"`
	MirrorRef            string `json:"mirror_ref,omitempty"`
	MirrorAttemptID      string `json:"mirror_attempt_id,omitempty"`
	MirrorAppended       bool   `json:"mirror_appended,omitempty"`
	MirrorAttempted      bool   `json:"mirror_attempted,omitempty"`
	MirrorOutcomeUnknown bool   `json:"mirror_outcome_unknown,omitempty"`
}

type SendMaterialization struct {
	From            string      `json:"from"`
	To              []Recipient `json:"to"`
	CC              []Recipient `json:"cc"`
	BCC             []Recipient `json:"bcc"`
	Subject         string      `json:"subject"`
	Body            *string     `json:"body,omitempty"`
	AttachmentCount int         `json:"attachment_count"`
}

type SendEvidence struct {
	InvocationStarted   bool
	AcceptedByMail      bool
	SentStoreObserved   bool
	ObservedMessageRef  string
	ObservationBaseline *SendObservationBaseline
	Materialized        *SendMaterialization
}

// SendReceipt is the compact terminal proof retained after a successfully
// observed send has removed the local draft and transient send claim. It never
// contains message bodies or attachment bytes. Accepted remains a compatibility
// alias; the canonical fields separate SMTP submission from Sent persistence.
type SendReceipt struct {
	DraftRef           string      `json:"draft_ref"`
	DraftRevision      string      `json:"draft_revision,omitempty"`
	AttemptID          string      `json:"attempt_id"`
	StartedAt          time.Time   `json:"started_at"`
	CompletedAt        time.Time   `json:"completed_at"`
	ExpiresAt          time.Time   `json:"expires_at"`
	Outcome            SendOutcome `json:"outcome"`
	Accepted           bool        `json:"accepted"`
	SubmissionAccepted bool        `json:"submission_accepted"`
	SentCopyObserved   bool        `json:"sent_copy_observed"`
	ObservedMessageRef string      `json:"observed_message_ref,omitempty"`
	MessageID          string      `json:"message_id,omitempty"`
	ServerResponse     string      `json:"server_response,omitempty"`
	SentMailbox        string      `json:"sent_mailbox,omitempty"`
	UIDValidity        uint32      `json:"uidvalidity,omitempty"`
	UID                uint32      `json:"uid,omitempty"`
	SentRef            string      `json:"sent_ref,omitempty"`
	SentAppended       bool        `json:"sent_appended,omitempty"`
	restoreEpoch       string
}

type DraftSaveAttempt struct {
	ID                  string                   `json:"id"`
	StartedAt           time.Time                `json:"started_at"`
	UpdatedAt           time.Time                `json:"updated_at"`
	InvocationStarted   bool                     `json:"invocation_started"`
	AcceptedByMail      bool                     `json:"accepted_by_mail"`
	ObservedMessageRef  string                   `json:"observed_message_ref,omitempty"`
	ObservationBaseline *SendObservationBaseline `json:"observation_baseline"`
	Materialized        *SendMaterialization     `json:"materialized,omitempty"`
}

type DraftSaveEvidence struct {
	InvocationStarted   bool
	AcceptedByMail      bool
	ObservedMessage     MessageSummary
	ObservationBaseline *SendObservationBaseline
	Materialized        *SendMaterialization
}

// SendResult keeps the legacy Accepted/AcceptedByMail aliases while exposing
// the separate SMTP submission and Sent-copy evidence boundaries. SentRef is
// the server ref of the proven Sent copy; the read commands accept it.
type SendResult struct {
	DraftRef           string       `json:"draft_ref"`
	AttemptID          string       `json:"attempt_id"`
	Outcome            SendOutcome  `json:"outcome"`
	Accepted           bool         `json:"accepted"`
	SubmissionAccepted bool         `json:"submission_accepted"`
	InvocationStarted  bool         `json:"invocation_started"`
	AcceptedByMail     bool         `json:"accepted_by_mail"`
	SentStoreObserved  bool         `json:"sent_store_observed"`
	SentCopyObserved   bool         `json:"sent_copy_observed"`
	SentRef            string       `json:"sent_ref,omitempty"`
	ObservedMessageRef string       `json:"observed_message_ref,omitempty"`
	DraftRetained      bool         `json:"draft_retained"`
	Replayed           bool         `json:"replayed"`
	Reconciled         bool         `json:"reconciled"`
	Receipt            *SendReceipt `json:"receipt,omitempty"`
}

type MailboxEffectRequest struct {
	AccountRef  string
	OperationID string
	Observe     bool
}

type MailboxEffect struct {
	AccountRef      string                  `json:"account_ref"`
	OperationID     string                  `json:"operation_id"`
	Phase           string                  `json:"phase"`
	Certainty       EffectCertainty         `json:"certainty"`
	Historical      bool                    `json:"historical"`
	SourceRef       string                  `json:"source_ref,omitempty"`
	TargetRef       string                  `json:"target_ref,omitempty"`
	CauseCode       string                  `json:"cause_code,omitempty"`
	Observation     string                  `json:"observation,omitempty"`
	ObservationCode string                  `json:"observation_code,omitempty"`
	ServerTruth     *ServerMutationEvidence `json:"server_truth,omitempty"`
}

// ServerMutationOutcome is the transport-neutral outcome vocabulary carried
// by ServerMutationEvidence.Outcome. Adapters at the transport boundary map
// wire-level mutation outcomes onto these values; domain code compares them
// instead of referencing transport outcome constants.
type ServerMutationOutcome string

const (
	ServerMutationOutcomeNotStarted ServerMutationOutcome = "not_started"
	ServerMutationOutcomeAttempted  ServerMutationOutcome = "attempted"
	ServerMutationOutcomeCompleted  ServerMutationOutcome = "completed"
	ServerMutationOutcomePartial    ServerMutationOutcome = "partial"
	ServerMutationOutcomeRejected   ServerMutationOutcome = "rejected"
	ServerMutationOutcomeUnknown    ServerMutationOutcome = "unknown"
	ServerMutationOutcomeObserved   ServerMutationOutcome = "observed"
)

type ServerMutationEvidence struct {
	OperationID    string                `json:"operation_id,omitempty"`
	Outcome        ServerMutationOutcome `json:"outcome,omitempty"`
	SourceAccount  string                `json:"source_account,omitempty"`
	Command        string                `json:"command"`
	ServerResponse string                `json:"server_response"`
	Mailbox        string                `json:"mailbox"`
	TargetMailbox  string                `json:"target_mailbox,omitempty"`
	UID            uint32                `json:"uid"`
	// ExpectedUIDValidity is the UIDVALIDITY resolved before the mutation;
	// with UIDValidity it forms the compared pair (048: fail closed on rebuild).
	ExpectedUIDValidity    uint32   `json:"expected_uidvalidity,omitempty"`
	UIDValidity            uint32   `json:"uidvalidity,omitempty"`
	DuplicateMatches       int      `json:"duplicate_matches,omitempty"`
	ExpungeBranch          string   `json:"expunge_branch,omitempty"`
	ForeignDeletedCount    int      `json:"foreign_deleted_count,omitempty"`
	DestinationUIDValidity uint32   `json:"destination_uidvalidity,omitempty"`
	DestinationUID         uint32   `json:"destination_uid,omitempty"`
	CopyUIDResponse        string   `json:"copyuid_response,omitempty"`
	CopyUIDValidity        uint32   `json:"copyuid_validity,omitempty"`
	CopySourceUID          uint32   `json:"copy_source_uid,omitempty"`
	CopyDestinationUID     uint32   `json:"copy_destination_uid,omitempty"`
	CompletedEffects       []string `json:"completed_effects,omitempty"`
	// FlagsState is observed, missing, or unverified. An observed empty list
	// confirms that no flags were set; other states carry no actual flag claim.
	FlagsState  string   `json:"flags_state,omitempty"`
	ActualFlags []string `json:"actual_flags,omitempty"`
	FlagsSource string   `json:"flags_source,omitempty"`
}

// OutcomeUnknown reports whether the server-truth evidence records a final
// outcome the transport boundary could not prove.
func (e *ServerMutationEvidence) OutcomeUnknown() bool {
	return e != nil && e.Outcome == ServerMutationOutcomeUnknown
}

const (
	AttachmentCountVerified = "verified"
	AttachmentCountUnknown  = "unknown"
)

type MessageSummary struct {
	Ref        string `json:"ref"`
	MailboxRef string `json:"mailbox_ref"`
	// LocalRef is the store-bound ref of the same message, set only when a
	// server ref was read and the local index already holds the message.
	LocalRef             string `json:"local_ref,omitempty"`
	Account              string `json:"account,omitempty"`
	MessageID            string `json:"message_id"`
	Subject              string `json:"subject"`
	Sender               string `json:"sender"`
	DateReceived         string `json:"date_received,omitempty"`
	DateSent             string `json:"date_sent,omitempty"`
	Read                 bool   `json:"read"`
	Flagged              bool   `json:"flagged"`
	Junk                 bool   `json:"junk"`
	Deleted              bool   `json:"deleted"`
	Size                 int64  `json:"size"`
	AttachmentCount      int    `json:"attachment_count"`
	AttachmentCountState string `json:"attachment_count_state,omitempty"`
	// FlagsState qualifies server-ref Read, Flagged and Deleted observations;
	// missing or unverified carries no negative flag claim. Junk is not covered.
	FlagsState string `json:"flags_state,omitempty"`
	// ConversationID is Mail's opaque store-local conversation-grouping key.
	// It is not RFC threading and has no cross-store stability.
	ConversationID    int64                   `json:"conversation_id,omitempty"`
	ServerTruth       *ServerMutationEvidence `json:"server_truth,omitempty"`
	StalenessNote     string                  `json:"staleness_note,omitempty"`
	InReplyTo         []string                `json:"in_reply_to"`
	References        []string                `json:"references"`
	From              Recipient               `json:"from"`
	ThreadingComplete bool                    `json:"threading_complete"`
	Excerpt           string                  `json:"excerpt"`
	ExcerptComplete   bool                    `json:"excerpt_complete"`
	ExcerptSource     ExcerptSource           `json:"excerpt_source"`
	// EnrichmentError names why requested threading or excerpt data is missing.
	EnrichmentError string `json:"enrichment_error,omitempty"`
	// ThreadingRequested and ExcerptRequested record that the reply metadata or
	// excerpt was asked for; only then do their JSON keys appear, because an
	// empty value means unknown and an unrequested one carries no information.
	ThreadingRequested bool `json:"-"`
	ExcerptRequested   bool `json:"-"`
}
type MarkMessageRequest struct {
	Ref                string
	Read               *bool
	Flagged            *bool
	Junk               *bool
	AllowDraftMutation bool
}

// MessageServerState identifies how the server-side flag snapshot resolved.
const (
	MessageServerStateObserved   = "observed"
	MessageServerStateMissing    = "missing"
	MessageServerStateUnverified = "unverified"
)

// LocalIndexFlags mirrors the Envelope Index flag projection the local
// catalog reports. It reflects the last Mail.app synchronization and may lag
// the server.
type LocalIndexFlags struct {
	Read    bool `json:"read"`
	Flagged bool `json:"flagged"`
	Junk    bool `json:"junk"`
	Deleted bool `json:"deleted"`
}

// MessageState separates the verified server-side flag snapshot from the
// local index projection so callers can detect divergence after mutations.
type MessageState struct {
	Ref               string          `json:"ref"`
	ServerFlags       []string        `json:"server_flags"`
	ServerState       string          `json:"server_state"`
	ServerUID         uint32          `json:"server_uid"`
	ServerUIDValidity uint32          `json:"server_uidvalidity"`
	LocalIndexFlags   LocalIndexFlags `json:"local_index_flags"`
	FlagsAgree        bool            `json:"flags_agree"`
	StalenessNote     string          `json:"staleness_note"`
}

type TransferMessageRequest struct {
	Ref                string
	DestinationMailbox string
	Copy               bool
	AllowDraftMutation bool
}

type DeleteMessageRequest struct {
	Ref                string
	AllowDraftMutation bool
}

type DeleteResult struct {
	MessageRef  string                  `json:"message_ref"`
	Deleted     bool                    `json:"deleted"`
	ServerTruth *ServerMutationEvidence `json:"server_truth,omitempty"`
}

const (
	StoreProfileVerified       = "verified"
	StoreProfileUnverified     = "unverified"
	StoreProfileUnverifiedCode = "store_profile_unverified"
)

// StoreProfile reports whether the opened Envelope Index profile is the exact
// verified profile or an unverified-but-capability-compatible one. An
// unverified profile means the minor version or last_write_framework_version
// differs from the verified profile while every required schema capability
// still verifies; the warning code distinguishes that state in JSON
// responses. A missing field means no store profile is attached to the
// invocation at all.
type StoreProfile struct {
	State                     string `json:"state"`
	Code                      string `json:"code,omitempty"`
	MinorVersion              string `json:"minor_version,omitempty"`
	SupportedMinorVersion     string `json:"supported_minor_version,omitempty"`
	FrameworkVersion          string `json:"framework_version,omitempty"`
	SupportedFrameworkVersion string `json:"supported_framework_version,omitempty"`
}

func (p StoreProfile) Unverified() bool {
	return p.State == StoreProfileUnverified
}

// StoreProfiler is an optional gateway extension that exposes the opened
// Mail-store profile state for envelope and diagnostic surfacing.
type StoreProfiler interface {
	StoreProfile() (StoreProfile, bool)
}

type SyncResult struct {
	AccountRef string                   `json:"account_ref,omitempty"`
	Triggered  bool                     `json:"triggered"`
	Linux      []LinuxSyncAccountReport `json:"linux,omitempty"`
	Watch      []LinuxWatchAccount      `json:"watch,omitempty"`
	// Complete reports, for a Linux sync, whether every selected account and
	// mailbox ended without a gap.
	Complete *bool `json:"complete,omitempty"`
	// IndexOnly marks a local index pass, whose continuation needs neither
	// network nor credentials.
	IndexOnly bool `json:"-"`
	// Continuable marks an incomplete Linux sync that another run of the same
	// command advances; MaxSeconds is that run's --max-seconds budget.
	Continuable bool `json:"-"`
	MaxSeconds  int  `json:"-"`
}

// AccountConcurrency is the number of accounts a cross-account command
// (`messages new`, `sync`, `doctor --live`) works on at once; results keep
// the catalog order.
const AccountConcurrency = 3

type LinuxWatchAccount struct {
	WaitMode        string `json:"wait_mode,omitempty"`
	WaitReason      string `json:"wait_reason,omitempty"`
	FallbackSeconds int    `json:"fallback_seconds,omitempty"`
	AccountID       string `json:"account_id"`
	State           string `json:"state"`
	Code            string `json:"code,omitempty"`
	CompletedPasses int    `json:"completed_passes"`
}

type LinuxSyncMode uint8

const (
	LinuxSyncRefresh LinuxSyncMode = iota
	LinuxSyncPreview
)

type LinuxSyncAccountReport struct {
	AccountRef        string                   `json:"account_ref,omitempty"`
	FailureCode       string                   `json:"failure_code,omitempty"`
	AccountID         string                   `json:"account_id"`
	CatalogKnown      bool                     `json:"catalog_known"`
	ListedMailboxes   int                      `json:"listed_mailboxes"`
	SelectedMailboxes int                      `json:"selected_mailboxes"`
	ObservedMailboxes int                      `json:"observed_mailboxes"`
	UnmatchedIncludes []string                 `json:"unmatched_includes,omitempty"`
	IndexedDocuments  *int                     `json:"indexed_documents,omitempty"`
	Gap               string                   `json:"gap,omitempty"`
	Collection        *LinuxSyncCollection     `json:"collection,omitempty"`
	Mailboxes         []LinuxSyncMailboxReport `json:"mailboxes"`
}

// LinuxSyncCollection reports a refresh whose source collection was deferred
// to protect sources that local drafts may still reference.
type LinuxSyncCollection struct {
	State  string `json:"state"`
	Reason string `json:"reason"`
}

type LinuxSyncMailboxReport struct {
	ServerName        string   `json:"server_name"`
	DisplayPath       []string `json:"display_path"`
	UIDValidity       uint32   `json:"uid_validity"`
	UIDNext           uint32   `json:"uid_next"`
	Protocol          string   `json:"protocol"`
	ServerMessages    *uint32  `json:"server_messages"`
	ObservedUnix      *int64   `json:"observed_unix"`
	InventoryComplete bool     `json:"inventory_complete"`
	HeaderCount       int      `json:"header_count"`
	OldestUID         uint32   `json:"oldest_uid,omitempty"`
	NewestUID         uint32   `json:"newest_uid,omitempty"`
	BackfillBefore    uint32   `json:"backfill_before_uid,omitempty"`
	NewBefore         uint32   `json:"new_before_uid,omitempty"`
	RawComplete       int      `json:"raw_complete"`
	RawPending        int      `json:"raw_pending"`
	RawDeferred       int      `json:"raw_deferred"`
	RawOversize       int      `json:"raw_oversize"`
	RawUnavailable    int      `json:"raw_unavailable"`
	RawMissing        int      `json:"raw_missing"`
	RawCorrupt        int      `json:"raw_corrupt"`
	RawInaccessible   int      `json:"raw_inaccessible"`
	CheckedSources    int      `json:"checked_sources,omitempty"`
	Indexed           int      `json:"indexed"`
	Gap               string   `json:"gap,omitempty"`
	// ComparedThroughUID and ComparedUpperUID are set on every sync --check
	// row of a selected mailbox: the UIDs from ComparedThroughUID through
	// ComparedUpperUID were confirmed identical; 0 means none was confirmed.
	// The comparison is complete only at ComparedThroughUID 1.
	ComparedThroughUID *uint32 `json:"compared_through_uid,omitempty"`
	ComparedUpperUID   *uint32 `json:"compared_upper_uid,omitempty"`
	// ResumeCursor continues a comparison stopped only by its per-invocation
	// bound: sync --check --mailbox MAILBOX_REF --cursor RESUME_CURSOR.
	ResumeCursor string `json:"resume_cursor,omitempty"`
}

// MailboxDeltaState describes how a mailbox identity was covered by a sync
// check. Counts are comparable only for matched entries with both catalogs
// available; the other states retain the evidence that prevented comparison.
type MailboxDeltaState string

const (
	MailboxDeltaStateMatched      MailboxDeltaState = "matched"
	MailboxDeltaStateLocalOnly    MailboxDeltaState = "local_only"
	MailboxDeltaStateServerOnly   MailboxDeltaState = "server_only"
	MailboxDeltaStateInaccessible MailboxDeltaState = "inaccessible"
	MailboxDeltaStateUnresolved   MailboxDeltaState = "unresolved"
)

type MailboxDelta struct {
	MailboxRef              string                  `json:"mailbox_ref"`
	AccountRef              string                  `json:"account_ref"`
	State                   MailboxDeltaState       `json:"state"`
	Name                    string                  `json:"name"`
	Path                    []string                `json:"path"`
	ServerName              string                  `json:"server_name,omitempty"`
	LocalMessagesAvailable  bool                    `json:"local_messages_available"`
	ServerMessagesAvailable bool                    `json:"server_messages_available"`
	LocalMessages           int                     `json:"local_messages"`
	ServerMessages          int                     `json:"server_messages"`
	Delta                   int                     `json:"delta"`
	Unseen                  int                     `json:"unseen"`
	IdentityMatches         *bool                   `json:"identity_matches,omitempty"`
	Linux                   *LinuxSyncMailboxReport `json:"linux,omitempty"`
}

type SyncCheckResult struct {
	AccountRef string             `json:"account_ref,omitempty"`
	Mailboxes  []MailboxDelta     `json:"mailboxes"`
	Failures   []SyncCheckFailure `json:"failures,omitempty"`
	// Skipped lists accounts and mailboxes that have nothing to compare and
	// therefore do not make the check incomplete.
	Skipped []SyncCheckSkip `json:"skipped,omitempty"`
	// Complete is true only when every mailbox of every targeted account
	// was checked. False means partial coverage: see Failures.
	Complete bool `json:"complete"`
	// CountsMatch is true when the check is complete and every compared
	// mailbox has equal local and server counts; MismatchedMailboxes counts
	// the mailboxes whose counts differ. Equal counts do not prove equal mail.
	CountsMatch         bool `json:"counts_match"`
	MismatchedMailboxes int  `json:"mismatched_mailboxes"`
}

// SyncCheckSkip reasons.
const (
	SyncCheckSkipLocalAccount           = "local_account"
	SyncCheckSkipEmptyWithoutLocalCount = "empty_without_local_count"
)

// SyncCheckSkip names an account or mailbox the check did not compare and why.
type SyncCheckSkip struct {
	Account string `json:"account"`
	Mailbox string `json:"mailbox,omitempty"`
	Reason  string `json:"reason"`
}

// SyncCheckRequest narrows a Linux sync --check to one mailbox selector
// (mailbox ref, role or exact path) and optionally continues its bounded UID
// comparison from a resume cursor.
type SyncCheckRequest struct {
	MailboxRef string
	Cursor     string
}

// ErrSyncCheckCursor rejects a sync check cursor that does not match the
// current mailbox comparison; callers match it with errors.Is.
var ErrSyncCheckCursor = &OperationError{Code: "invalid_argument",
	Message: "the sync check cursor does not match the current mailbox comparison; restart without --cursor", Flag: "--cursor"}

// SyncCheckFailure records one skipped account or mailbox: the check ran,
// this entry explains what was not verified.
type SyncCheckFailure struct {
	Account string `json:"account"`
	Mailbox string `json:"mailbox,omitempty"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type HydrationState string

const (
	HydrationStateFailed   HydrationState = "failed"
	HydrationStateCanceled HydrationState = "canceled"
)

type HydrationCause struct {
	Code    string `json:"code"`
	Message string `json:"message,omitempty"`
}

type HydrationDiagnostic struct {
	State           HydrationState  `json:"state"`
	AttemptedSource string          `json:"attempted_source"`
	Local           *HydrationCause `json:"local,omitempty"`
	Remote          *HydrationCause `json:"remote,omitempty"`
	Remediation     string          `json:"remediation"`
}

type Message struct {
	Summary          MessageSummary       `json:"summary"`
	ReplyTo          string               `json:"reply_to"`
	To               []Recipient          `json:"to"`
	CC               []Recipient          `json:"cc"`
	BCC              []Recipient          `json:"bcc"`
	Headers          string               `json:"headers"`
	Content          string               `json:"content"`
	DraftHTML        string               `json:"-"`
	DraftPlain       *string              `json:"-"`
	InlineContentIDs map[string]string    `json:"-"`
	ContentSource    string               `json:"content_source"`
	ContentComplete  bool                 `json:"content_complete"`
	MissingParts     []string             `json:"missing_parts"`
	Hydration        *HydrationDiagnostic `json:"hydration,omitempty"`
	Attachments      []Attachment         `json:"attachments"`
}

type MessagePage struct {
	Messages      []MessageSummary     `json:"messages"`
	NextCursor    string               `json:"next_cursor,omitempty"`
	LocalCoverage *MessageListCoverage `json:"local_coverage,omitempty"`
	// EnrichmentMissing counts rows whose requested threading or excerpt
	// is missing; each such row names the reason in enrichment_error.
	EnrichmentMissing int `json:"enrichment_missing,omitempty"`
}

// MessageListCoverage describes the recorded local inventories for a list scope.
type MessageListCoverage struct {
	Reason              string `json:"reason,omitempty"`
	SuggestedCommand    string `json:"suggested_command,omitempty"`
	State               string `json:"state"`
	ScopedInventories   int    `json:"scoped_inventories"`
	ObservedInventories int    `json:"observed_inventories"`
	CompleteInventories int    `json:"complete_inventories"`
	OldestObservedAt    string `json:"oldest_observed_at,omitempty"`
	AgeSeconds          *int64 `json:"age_seconds,omitempty"`
}

type MessageThreadRequest struct {
	Ref    string
	Limit  int
	Cursor string
}

// MessageThread is the bounded chronological member list of one Envelope
// Index conversation. ConversationID is Mail's opaque store-local grouping
// key (zero when the seed message is ungrouped), not RFC threading.
// The initial page contains the seed; cursors page toward newer or older members.
// Truncated reports that more members exist in either direction.
type MessageThread struct {
	Ref            string           `json:"ref"`
	ConversationID int64            `json:"conversation_id"`
	Messages       []MessageSummary `json:"messages"`
	Truncated      bool             `json:"truncated"`
	NextCursor     string           `json:"next_cursor,omitempty"`
	PrevCursor     string           `json:"prev_cursor,omitempty"`
}

type ListMailboxesRequest struct {
	AccountRef string
}

type ListMessagesRequest struct {
	MailboxRef string
	AccountRef string
	Cursor     string
	Limit      int
}

type Gateway interface {
	ReadGateway
	MailboxMutator
	Probe(ctx context.Context, live bool) DiagnosticReport
	SaveDraft(ctx context.Context, draft Draft) (MessageSummary, error)
	Sync(ctx context.Context, accountRef string) error
}

type MailboxMutator interface {
	MarkMessage(ctx context.Context, request MarkMessageRequest) (MessageSummary, error)
	TransferMessage(ctx context.Context, request TransferMessageRequest) (MessageSummary, error)
	DeleteMessage(ctx context.Context, request DeleteMessageRequest) (DeleteResult, error)
}

type FallbackGateway interface {
	Probe(ctx context.Context, live bool) DiagnosticReport
	ListAccounts(ctx context.Context) ([]Account, error)
	ListMessages(ctx context.Context, request ListMessagesRequest) (MessagePage, error)
	Sync(ctx context.Context, accountRef string) error
}
