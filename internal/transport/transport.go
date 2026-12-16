package transport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	stdmail "net/mail"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrOAuthAccessRejected marks a server's definitive rejection of an OAuth
// access token, as opposed to an I/O failure during authentication.
var ErrOAuthAccessRejected = errors.New("the server rejected the OAuth access token")

// OAuthRenewer replaces an OAuth access token that a mail server rejected.
// A client calls Renew at most once per connection attempt and only after
// ErrOAuthAccessRejected; an implementation refreshes at most once and then
// returns the same token or error to every later call.
type OAuthRenewer interface {
	Renew(ctx context.Context, rejected string) (string, error)
}

// SubmitConfig carries one SMTP submission target with credentials.
type SubmitConfig struct {
	Host         string
	Port         int
	Username     string
	Password     string
	AccessToken  string
	OAuthRenewer OAuthRenewer
	ImplicitTLS  bool
}

// ImapConfig carries one IMAP mirror target with credentials.
type ImapConfig struct {
	Host            string
	Port            int
	Username        string
	Password        string
	AccessToken     string
	OAuthRevision   uint64
	OAuthExpiry     time.Time
	OAuthRenewer    OAuthRenewer
	RequireStartTLS bool
	ProfileID       string
	ProfileRevision uint64
	SentMailbox     string
	SentUIDValidity uint32
}

// SubmitEvidence records the deterministic proof of an accepted submission.
type SubmitEvidence struct {
	ServerResponse string // final SMTP response line, e.g. "250 2.0.0 OK"
	MessageID      string // Message-ID of the submitted message
}

// AppendEvidence records the result of mirroring a message into the Sent mailbox.
type AppendEvidence struct {
	Mailbox     string // Sent mailbox that holds (or already held) the message
	Appended    bool   // false means the message was already present (provider auto-filed)
	MatchCount  int    // Message-ID matches proven by the mirror search; zero means not checked
	UIDValidity uint32 // SELECT-time UIDVALIDITY of the verified Sent message
	UID         uint32 // UID of the verified Sent message
	AppendUID   bool   // the tagged APPENDUID directly binds the submitted literal to this live UID and generation
	// Listed is the LIST entry that selected Mailbox; nil when the caller pinned the mailbox.
	Listed *MailboxInfo
}

// MailboxEncoding identifies the character encoding negotiated for mailbox
// names on one IMAP session.
type MailboxEncoding string

const (
	MailboxEncodingModifiedUTF7 MailboxEncoding = "modified_utf7"
	MailboxEncodingUTF8         MailboxEncoding = "utf8"
)

// MailboxInfo preserves the server identity and decoded hierarchy of an IMAP
// mailbox. Name remains the historical wire-name field; WireName is the
// explicit form used by new callers. An empty Delimiter represents a NIL LIST
// delimiter and therefore a flat namespace. DisplayPath is decoded hierarchy
// metadata and must not be reconstructed from DisplayName by callers.
type MailboxInfo struct {
	Name        string
	WireName    string
	DisplayName string
	DisplayPath []string
	Delimiter   string
	Encoding    MailboxEncoding
	Flags       []string
}

// MutationEvidence records server proof for an IMAP message mutation.
type MutationEvidence struct {
	// OperationID is stable for one source identity and destination. Callers
	// can use it to correlate a retry with the original mutation attempt.
	OperationID string
	// Outcome is attempted, completed, rejected, or unknown.
	Outcome string
	// SourceAccount is the credential-backed account that owns the source.
	SourceAccount  string
	Command        string // STORE, COPY, MOVE, or DELETE
	ServerResponse string // final server status line
	Mailbox        string // source mailbox
	TargetMailbox  string // destination mailbox (for COPY, MOVE, DELETE)
	UID            uint32 // affected message UID
	UIDValidity    uint32 // SELECT-time UIDVALIDITY of the source mailbox
	// DuplicateMatches counts all UIDs returned by the Message-ID search;
	// zero means the search result was not available.
	DuplicateMatches int
	// ExpungeBranch identifies the MOVE fallback cleanup: uid_expunge,
	// deferred, or plain_expunge. It is empty for native MOVE and other
	// mutations.
	ExpungeBranch string
	// ForeignDeletedCount is populated when expunge is deferred because other
	// deleted UIDs are present in the source mailbox.
	ForeignDeletedCount int
	// ExpectedUIDValidity is the UIDVALIDITY the caller resolved before the
	// mutation; together with UIDValidity it forms the compared pair.
	ExpectedUIDValidity uint32
	// DestinationUIDValidity and DestinationUID identify a destination match
	// observed after COPY. They are zero when the destination was not checked.
	DestinationUIDValidity uint32
	DestinationUID         uint32
	// DestinationFlags is populated for a verified COPYUID destination.
	DestinationFlags []string
	// COPYUID is the optional RFC 3501 response code returned by COPY. The raw
	// response is retained even when its UID mapping cannot be trusted.
	CopyUIDResponse    string
	CopyUIDValidity    uint32
	CopySourceUID      uint32
	CopyDestinationUID uint32
	// CompletedEffects lists independently proven phases of a compound
	// mutation, such as copy and source_flag in a MOVE fallback.
	CompletedEffects []string
	// FlagsState distinguishes an observed empty set from unavailable proof.
	// ActualFlags is populated only for a complete target-specific observation.
	FlagsState  FlagObservationState
	ActualFlags []string
	FlagsSource string // STORE or FETCH; empty before flag verification
}

type FlagObservationState string

const (
	FlagObservationObserved   FlagObservationState = "observed"
	FlagObservationMissing    FlagObservationState = "missing"
	FlagObservationUnverified FlagObservationState = "unverified"
)

const (
	MutationOutcomeNotStarted = "not_started"
	MutationOutcomeAttempted  = "attempted"
	MutationOutcomeCompleted  = "completed"
	MutationOutcomePartial    = "partial"
	MutationOutcomeRejected   = "rejected"
	MutationOutcomeUnknown    = "unknown"
	MutationOutcomeObserved   = "observed"
)

// MutationOperationID returns a deterministic, credential-free identity for
// one mutation intent. UIDVALIDITY is included so a rebuilt source mailbox
// cannot inherit an older operation identity.
func MutationOperationID(command, account, mailbox string, uid, uidvalidity uint32, targetMailbox string) string {
	identity := strings.Join([]string{
		strings.ToUpper(command), account, mailbox, strconv.FormatUint(uint64(uid), 10),
		strconv.FormatUint(uint64(uidvalidity), 10), targetMailbox,
	}, "\x00")
	digest := sha256.Sum256([]byte(identity))
	return strings.ToLower(command) + "_" + hex.EncodeToString(digest[:12])
}

// MailboxStatus records server state from an IMAP STATUS command.
type MailboxStatus struct {
	Mailbox     string
	Messages    int
	UIDNext     uint32
	UIDValidity uint32
	Unseen      int
}

// ImapOperator combines sent mirroring, message mutations, hydration, and status checking.
type ImapOperator interface {
	SentMirror
	ListMailboxes(ctx context.Context, cfg ImapConfig) ([]MailboxInfo, error)
	SearchUID(ctx context.Context, cfg ImapConfig, mailbox string, messageID string) (uid uint32, uidvalidity uint32, matchCount int, err error)
	SetFlags(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32, addFlags, removeFlags []string) (MutationEvidence, error)
	CopyMessage(ctx context.Context, cfg ImapConfig, srcMailbox string, uid uint32, expectedUIDValidity uint32, dstMailbox string) (MutationEvidence, error)
	MoveMessage(ctx context.Context, cfg ImapConfig, srcMailbox string, uid uint32, expectedUIDValidity uint32, dstMailbox, messageID string) (MutationEvidence, error)
	DeleteMessage(ctx context.Context, cfg ImapConfig, srcMailbox string, uid uint32, expectedUIDValidity uint32, messageID string) (MutationEvidence, error)
	FetchMessage(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32, maxBytes int64) ([]byte, error)
	CheckStatus(ctx context.Context, cfg ImapConfig, mailbox string) (MailboxStatus, error)
}

// StreamingFetcher optionally returns an owned, replayable RFC source after
// validating the complete FETCH response. The source is positioned at zero;
// size is nonnegative and bounded by maxBytes. The caller must close it.
type StreamingFetcher interface {
	FetchMessageReader(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32, maxBytes int64) (io.ReadSeekCloser, int64, error)
}

// FlaggedSource is a message source with the server flags that the same
// FETCH returned. FlagsObserved is false when the response carried no FLAGS
// for the message; Flags is then nil.
type FlaggedSource struct {
	Source        io.ReadSeekCloser
	Size          int64
	Flags         []string
	FlagsObserved bool
}

// FlaggedStreamingFetcher optionally reads a message source and its flags
// with one UID FETCH (FLAGS BODY.PEEK[]), with the guarantees of
// StreamingFetcher. The caller must close Source.
type FlaggedStreamingFetcher interface {
	FetchMessageReaderWithFlags(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32, maxBytes int64) (FlaggedSource, error)
}

// MessageHeaderFetcher optionally fetches only a message's RFC header block.
// maxBytes bounds the returned BODY.PEEK[HEADER] literal.
type MessageHeaderFetcher interface {
	FetchMessageHeaders(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32, maxBytes int64) ([]byte, error)
}

// MessageExcerptFetcher reads excerpt sources for several UIDs of one mailbox
// with a single UID FETCH: the top-level MIME header fields and at most
// maxTextBytes of the body text per message. Implementations must not fall
// back to a full-body fetch. UIDs the server does not return are absent from
// the result. The fetched header fields include Message-ID; an
// expectedUIDValidity of 0 skips the UIDVALIDITY check, and the caller must
// then verify each Message-ID.
type MessageExcerptFetcher interface {
	FetchMessageExcerpts(ctx context.Context, cfg ImapConfig, mailbox string, expectedUIDValidity uint32, uids []uint32, maxTextBytes int64) (map[uint32]MessageExcerptSource, error)
}

// MessageExcerptSource is a minimal MIME message: the MIME header fields
// followed by a body-text prefix. Complete reports that the whole body text
// fit in the prefix.
type MessageExcerptSource struct {
	Source   []byte
	Complete bool
}

// DestinationMatch reports the messages a destination mailbox already holds
// for a Message-ID: the UID and UIDVALIDITY of the exact match and how many
// exact matches exist. Count 0 means the destination lacks the message.
type DestinationMatch struct {
	UID         uint32
	UIDValidity uint32
	Count       int
}

// CopyGuardError marks a COPY that did not start because the destination
// could not be checked; the wrapped error is the observation failure.
type CopyGuardError struct {
	Err error
}

func (e *CopyGuardError) Error() string { return "COPY destination check failed: " + e.Err.Error() }
func (e *CopyGuardError) Unwrap() error { return e.Err }

// GuardedCopier copies like CopyMessage, but first searches the destination
// for messageID on the mutation session while the account's cross-process
// mutation lock is held, so two processes cannot both observe an empty
// destination and both copy. When the destination already holds a match, no
// COPY is sent, the evidence is not_started and the match is returned. A
// failed check returns a *CopyGuardError before any COPY.
type GuardedCopier interface {
	CopyMessageIfAbsent(ctx context.Context, cfg ImapConfig, srcMailbox string, uid uint32, expectedUIDValidity uint32, dstMailbox string, messageID string) (MutationEvidence, DestinationMatch, error)
}

// MaximumRecentMessages bounds one recent-message listing.
const MaximumRecentMessages = 200

// RecentMessage is the server view of one message: its UID, whether it is
// marked \Seen and the requested header fields (From, Subject, Date,
// Message-ID) as one bounded header block.
type RecentMessage struct {
	UID    uint32
	Seen   bool
	Header []byte
}

// RecentMailbox lists the newest messages of one mailbox in ascending UID
// order. Exists is the server message count and UIDValidity the value the
// selected mailbox reported.
type RecentMailbox struct {
	Mailbox     string
	UIDValidity uint32
	Exists      int
	Messages    []RecentMessage
}

// RecentMessageLister reads the newest messages of one mailbox with a single
// SELECT and one sequence-number FETCH, header fields only and never a body.
type RecentMessageLister interface {
	ListRecentMessages(ctx context.Context, cfg ImapConfig, mailbox string, count int) (RecentMailbox, error)
}

// ImapConcurrencyProvider optionally reports the configured per-account pool
// capacity so callers can bound independent STATUS work without creating an
// unbounded number of goroutines. Implementations must return a positive limit
// when they provide the interface; callers use a conservative fallback when
// it is absent or invalid.
type ImapConcurrencyProvider interface {
	MaxConnectionsPerAccount() int
}

// FlagState is the verified server-side flag snapshot for one message UID,
// read via UID FETCH ... FLAGS. Missing reports the target UID was absent or
// expunged on the server; Flags carries the observed list otherwise.
type FlagState struct {
	Flags       []string
	UIDValidity uint32
	Missing     bool
}

// FlagStateReader is an optional IMAP extension that reads verified
// server-side flags for one message UID without mutating anything. Keeping it
// separate from ImapOperator preserves existing transport stubs; callers must
// fail closed when the configured operator does not implement it.
type FlagStateReader interface {
	FetchFlags(ctx context.Context, cfg ImapConfig, mailbox string, uid uint32, expectedUIDValidity uint32) (FlagState, error)
}

// Submitter submits a fully composed RFC 5322 message.
type Submitter interface {
	Submit(ctx context.Context, cfg SubmitConfig, from string, rcpts []string, msg []byte) (SubmitEvidence, error)
}

// StreamingSubmitter is an optional transport extension for bounded-memory
// submission of a replayable RFC 5322 source.
type StreamingSubmitter interface {
	SubmitReader(ctx context.Context, cfg SubmitConfig, from string, rcpts []string, messageID string, msg io.ReadSeeker, size int64) (SubmitEvidence, error)
}

// ComposedHeaderFact is an optional extension of a submission source. A
// source composed in this process reports known=true and whether any MIME
// header the composer wrote holds non-ASCII text, which is exactly what a
// header scan of those bytes would find; other sources report known=false and
// are scanned.
type ComposedHeaderFact interface {
	HeadersRequireUTF8() (required, known bool)
}

// SentMirror mirrors an accepted message into the account's Sent mailbox.
type SentMirror interface {
	AppendToSent(ctx context.Context, cfg ImapConfig, msg []byte, messageID string) (AppendEvidence, error)
}

// StreamingSentMirror is an optional mirror extension for replayable sources.
type StreamingSentMirror interface {
	AppendToSentReader(ctx context.Context, cfg ImapConfig, msg io.Reader, size int64, messageID string) (AppendEvidence, error)
}

// CredentialStore reads and stores app-specific passwords in the macOS keychain.
type CredentialStore interface {
	Load(account string) (password string, err error)
	Store(account string, password string) error
	Delete(account string) error
}

// CredentialInvalidator invalidates pooled authenticated sessions for the
// host, port, and username in cfg. Password is deliberately ignored.
type CredentialInvalidator interface {
	InvalidateCredentials(cfg ImapConfig)
}

// ProviderSupport describes one provider family supported by direct SMTP and
// IMAP transport. Domains are exact aliases; subdomains are not included.
type ProviderSupport struct {
	Name    string   `json:"name"`
	Domains []string `json:"domains"`
}

type providerDefinition struct {
	ProviderSupport
	smtpHost string
	smtpPort int
	imapHost string
	imapPort int
}

var providerDefinitions = []providerDefinition{
	{
		Name: "Gmail", Domains: []string{"gmail.com", "googlemail.com"},
		smtpHost: "smtp.gmail.com", smtpPort: 587, imapHost: "imap.gmail.com", imapPort: 993,
	},
	{
		Name: "iCloud", Domains: []string{"icloud.com", "me.com", "mac.com"},
		smtpHost: "smtp.mail.me.com", smtpPort: 587, imapHost: "imap.mail.me.com", imapPort: 993,
	},
}

// SupportedProviders returns the exact provider families and domain aliases
// accepted by ProviderHosts. Callers receive independent slices.
func SupportedProviders() []ProviderSupport {
	providers := make([]ProviderSupport, len(providerDefinitions))
	for index, provider := range providerDefinitions {
		providers[index] = ProviderSupport{
			Name:    provider.Name,
			Domains: append([]string(nil), provider.Domains...),
		}
	}
	return providers
}

// ProviderSupportDescription is the canonical user-facing support boundary.
func ProviderSupportDescription() string {
	providers := SupportedProviders()
	parts := make([]string, len(providers))
	for index, provider := range providers {
		parts[index] = provider.Name + " (" + strings.Join(provider.Domains, ", ") + ")"
	}
	return "Supported providers: " + strings.Join(parts, "; ") + ". Other domains require an account binding with validated explicit hosts and otherwise fail with " + CodeUnsupportedProvider + " before credentials are stored or network connections begin."
}

// ProviderHosts resolves the SMTP and IMAP endpoints for a sender address domain.
// It returns host and port separately so callers can build SubmitConfig/ImapConfig directly.
func ProviderHosts(email string) (smtpHost string, smtpPort int, imapHost string, imapPort int, err error) {
	parsed, parseErr := stdmail.ParseAddress(strings.TrimSpace(email))
	if parseErr != nil || parsed.Address == "" {
		return "", 0, "", 0, &TransportError{Code: CodeInvalidAddress, Message: "sender address has no domain: " + email}
	}
	at := strings.LastIndex(parsed.Address, "@")
	if at <= 0 || at == len(parsed.Address)-1 {
		return "", 0, "", 0, &TransportError{Code: CodeInvalidAddress, Message: "sender address has no domain: " + email}
	}
	domain := strings.ToLower(parsed.Address[at+1:])
	for _, provider := range providerDefinitions {
		if slices.Contains(provider.Domains, domain) {
			return provider.smtpHost, provider.smtpPort, provider.imapHost, provider.imapPort, nil
		}
	}
	return "", 0, "", 0, &TransportError{
		Code:    CodeUnsupportedProvider,
		Message: "no SMTP/IMAP endpoints known for domain: " + domain + "; " + ProviderSupportDescription(),
	}
}
