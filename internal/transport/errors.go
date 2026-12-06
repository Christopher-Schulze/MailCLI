package transport

import (
	"errors"
	"fmt"
)

// TransportError is the typed error for all send-transport failures.
type TransportError struct {
	Code            string
	Message         string
	Err             error
	IMAPRejection   *IMAPCommandRejection
	Limit           *ResourceLimit
	ObservedAtLeast int64
}

// IMAPCommandRejection retains bounded evidence from a tagged NO or BAD
// completion without exposing the command tag or unbounded server text.
type IMAPCommandRejection struct {
	Command      string  `json:"command"`
	Status       string  `json:"status"`
	ResponseCode *string `json:"response_code"`
	Text         string  `json:"text"`
}

// ResourceLimit identifies the operation bound exceeded by an IMAP response.
type ResourceLimit struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

// SubmissionError marks a failure after SMTP accepted the DATA command. The
// server may already have stored the message, so callers must not retry it
// automatically.
type SubmissionError struct {
	Stage string
	Err   error
}

// MutationOutcomeError carries the evidence collected before a mutation's
// final result became unavailable. Callers must reconcile the evidence before
// replaying an operation with an unknown outcome.
type MutationOutcomeError struct {
	Code     string
	Message  string
	Evidence MutationEvidence
	Err      error
}

func (e *MutationOutcomeError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
}

func (e *MutationOutcomeError) Unwrap() error { return e.Err }

func (e *MutationOutcomeError) ErrorCode() string { return e.Code }

func (e *MutationOutcomeError) Is(target error) bool {
	code, ok := target.(transportCode)
	return ok && e.Code == string(code)
}

func (e *SubmissionError) Error() string {
	if e.Err == nil {
		return CodeSMTPSubmissionUnknown + ": SMTP submission outcome is unknown during " + e.Stage
	}
	return fmt.Sprintf("%s: SMTP submission outcome is unknown during %s: %v", CodeSMTPSubmissionUnknown, e.Stage, e.Err)
}

func (e *SubmissionError) Unwrap() error { return e.Err }

func (e *SubmissionError) ErrorCode() string { return CodeSMTPSubmissionUnknown }

func (e *SubmissionError) Is(target error) bool {
	code, ok := target.(transportCode)
	return ok && code == transportCode(CodeSMTPSubmissionUnknown)
}

func (e *TransportError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *TransportError) Unwrap() error { return e.Err }

func (e *TransportError) ErrorCode() string { return e.Code }

func (e *TransportError) Is(target error) bool {
	code, ok := target.(transportCode)
	return ok && e.Code == string(code)
}

// ErrorCode resolves typed codes through the standard wrapped or joined error
// tree. An outcome-uncertain transport code takes precedence over ordinary or
// definitive failures so cleanup diagnostics cannot make an external write
// appear safe to replay. When no uncertainty is present, the first code in
// the standard error traversal is retained for compatibility.
func ErrorCode(err error) string {
	type coder interface{ ErrorCode() string }
	var coded coder
	firstCode := ""
	if errors.As(err, &coded) {
		firstCode = coded.ErrorCode()
	}
	for _, code := range [...]string{
		CodeSMTPSubmissionUnknown,
		CodeIMAPAppendOutcomeUnknown,
		CodeIMAPMoveOutcomeUnknown,
		CodeIMAPAmbiguousMessageID,
		CodeIMAPCopyOutcomeUnknown,
		CodeIMAPFlagsOutcomeUnknown,
		CodeIMAPFlagsPartial,
	} {
		if errors.Is(err, transportCode(code)) {
			return code
		}
	}
	return firstCode
}

type transportCode string

func (c transportCode) Error() string { return string(c) }

// Typed error codes for the send transport.
const (
	CodeInvalidAddress            = "invalid_address"
	CodeUnsupportedProvider       = "transport_unsupported_provider"
	CodeSMTPAuthFailed            = "smtp_auth_failed"
	CodeSMTPAuthUnavailable       = "smtp_auth_unavailable"
	CodeSMTPTLSFailed             = "smtp_tls_failed"
	CodeSMTPRejected              = "smtp_rejected"
	CodeSMTPUTF8Unsupported       = "smtp_utf8_unsupported"
	CodeSMTPTimeout               = "smtp_timeout"
	CodeSMTPTransferTimeout       = "smtp_transfer_timeout"
	CodeSMTPSubmissionUnknown     = "smtp_submission_unknown"
	CodeSMTPDataIncomplete        = "smtp_data_incomplete"
	CodeSMTPSourceInvalid         = "smtp_source_invalid"
	CodeSMTPConnectFailed         = "smtp_connect_failed"
	CodeMailboxUIDValidityChanged = "mailbox_uidvalidity_changed"
	CodeIMAPConnectFailed         = "imap_connect_failed"
	CodeIMAPCanceled              = "imap_canceled"
	CodeIMAPDisconnected          = "imap_disconnected"
	CodeSMTPCredentialsMissing    = "smtp_credentials_missing"
	CodeIMAPAuthFailed            = "imap_auth_failed"
	CodeIMAPAuthUnavailable       = "imap_auth_unavailable"
	CodeIMAPProtocolUnsupported   = "imap_protocol_unsupported"
	CodeIMAPSentMailboxNotFound   = "imap_sent_mailbox_not_found"
	CodeIMAPAppendFailed          = "imap_append_failed"
	CodeIMAPAppendOutcomeUnknown  = "imap_append_outcome_unknown"
	CodeIMAPAppendIncomplete      = "imap_append_incomplete"
	CodeIMAPTimeout               = "imap_timeout"
	CodeIMAPAccountBusy           = "imap_account_busy"
	CodeIMAPLockUnavailable       = "imap_mutation_lock_unavailable"
	CodeIMAPMailboxNotFound       = "imap_mailbox_not_found"
	CodeIMAPCommandRejected       = "imap_command_rejected"
	CodeIMAPQuotaExceeded         = "imap_quota_exceeded"
	CodeIMAPMessageNotFound       = "imap_message_not_found"
	CodeIMAPAmbiguousMailbox      = "imap_ambiguous_mailbox"
	CodeIMAPMutationFailed        = "imap_mutation_failed"
	CodeIMAPFetchFailed           = "imap_fetch_failed"
	CodeIMAPResponseMalformed     = "imap_response_malformed"
	CodeIMAPInvalidValue          = "invalid_imap_value"
	CodeIMAPMessageUIDMismatch    = "imap_message_uid_mismatch"
	CodeIMAPAmbiguousMessageID    = "imap_ambiguous_message_id"
	CodeIMAPMoveOutcomeUnknown    = "imap_move_outcome_unknown"
	CodeIMAPCopyOutcomeUnknown    = "imap_copy_outcome_unknown"
	CodeIMAPFlagsOutcomeUnknown   = "imap_flags_outcome_unknown"
	CodeIMAPFlagsMismatch         = "imap_flags_mismatch"
	CodeIMAPFlagsPartial          = "imap_flags_partial"
	CodeIMAPFlagsUnsupported      = "imap_flags_unsupported"
	CodeIMAPMessageUIDUnknown     = "imap_message_uid_unknown"
	CodeIMAPUIDValidityUnknown    = "mailbox_uidvalidity_unknown"
	CodeIMAPRawSourceTooLarge     = "raw_source_too_large"
	CodeLocalOnlyMailbox          = "local_only_mailbox"
	CodeMessageAlreadyTrashed     = "message_already_trashed"

	// CodeIMAPResourceLimitExceeded marks a response beyond an operation bound.
	CodeIMAPResourceLimitExceeded = "imap_resource_limit_exceeded"
)
