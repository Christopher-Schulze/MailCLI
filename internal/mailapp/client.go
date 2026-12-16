package mailapp

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"mailcli/internal/mail"
)

//go:embed scripts/bridge.js
var bridgeScript string

const (
	osaCancellationGrace        = 15 * time.Second
	processGroupTerminationWait = time.Second
	mailSyncOperation           = "mail.sync"
)

type scriptRunner interface {
	Run(ctx context.Context, script string, request string) ([]byte, bool, error)
}

type osaScriptRunner struct {
	started           func(int)
	cancellationGrace time.Duration
}

type Client struct {
	runner                 scriptRunner
	gate                   accessGate
	blockComposeAutomation bool
}

type OperationError struct {
	Code    string
	Message string
}

type bridgeRequest struct {
	Operation          string   `json:"operation"`
	MailPID            int      `json:"mail_pid,omitempty"`
	AccountID          string   `json:"account_id,omitempty"`
	MailboxPath        []string `json:"mailbox_path,omitempty"`
	Offset             int      `json:"offset,omitempty"`
	ExpectedPreviousID string   `json:"expected_previous_id,omitempty"`
	Limit              int      `json:"limit,omitempty"`
}

func (c *Client) ComposeWriteSupportError() error {
	if !c.blockComposeAutomation {
		return nil
	}
	return &OperationError{
		Code:    "compose_automation_unsupported",
		Message: "Mail 16 compose scripting discards reviewed content or creates phantom drafts; use 'drafts send --confirm' for sending and Mail's UI for native draft save",
	}
}

func (c *Client) Sync(ctx context.Context, accountRef string) error {
	request := bridgeRequest{Operation: mailSyncOperation}
	if accountRef != "" {
		account, err := decodeAccountReference(accountRef)
		if err != nil {
			return invalidReference("account ref", err)
		}
		request.AccountID = account.AccountID
	}
	_, err := c.invoke(ctx, request)
	return err
}

type bridgeResponse struct {
	OK               bool            `json:"ok"`
	Error            *bridgeError    `json:"error"`
	Accounts         []bridgeAccount `json:"accounts"`
	Messages         []bridgeMessage `json:"messages"`
	NextOffset       *int            `json:"next_offset"`
	NextPreviousID   *string         `json:"next_previous_id"`
	RecoveryRequired bool            `json:"recovery_required"`
	Dispatched       bool            `json:"dispatched"`
}

// bridgeCancelledBeforeDispatch is the bridge's answer when it saw the
// cancellation marker before any Apple Event with an effect left it. It is a
// bridge protocol value, never published: Go returns the context cause.
const bridgeCancelledBeforeDispatch = "operation_cancelled"

type bridgeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type bridgeAccount struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	EmailAddresses []string `json:"email_addresses"`
	// Unobserved lists properties whose Mail.app read failed; their values
	// are compatibility fallbacks, not observations.
	Unobserved []string `json:"unobserved,omitempty"`
}

var (
	unobservableAccountFields = []string{"enabled", "id", "name", "email_addresses"}
	unobservableMessageFields = []string{"message_id", "subject", "sender", "date_received", "date_sent",
		"read", "flagged", "junk", "deleted", "size", "attachment_count"}
)

// validUnobserved rejects a bridge payload that names a field outside the
// allow-list, so a renamed property can never pass as an observation.
func validUnobserved(fields, allowed []string) error {
	for _, field := range fields {
		if !slices.Contains(allowed, field) {
			return fmt.Errorf("decode Mail.app bridge response: unknown unobserved field %q", field)
		}
	}
	return nil
}

type bridgeMessage struct {
	AccountID       string   `json:"account_id"`
	MailboxPath     []string `json:"mailbox_path"`
	LibraryID       string   `json:"library_id"`
	MessageID       string   `json:"message_id"`
	Subject         string   `json:"subject"`
	Sender          string   `json:"sender"`
	DateReceived    string   `json:"date_received"`
	DateSent        string   `json:"date_sent"`
	Read            bool     `json:"read"`
	Flagged         bool     `json:"flagged"`
	Junk            bool     `json:"junk"`
	Deleted         bool     `json:"deleted"`
	Size            int64    `json:"size"`
	AttachmentCount int      `json:"attachment_count"`
	Unobserved      []string `json:"unobserved,omitempty"`
}

func NewClient() *Client {
	return &Client{
		runner: osaScriptRunner{}, gate: newFileAccessGate(),
		blockComposeAutomation: true,
	}
}

func (e *OperationError) Error() string {
	return e.Message
}

func (e *OperationError) ErrorCode() string {
	return e.Code
}

func (r osaScriptRunner) Run(ctx context.Context, script string, request string) ([]byte, bool, error) {
	return r.run(ctx, script, request)
}

func (r osaScriptRunner) run(
	ctx context.Context,
	script string,
	request string,
) (output []byte, started bool, resultErr error) {
	requestFile, err := os.CreateTemp("", "mailcli-bridge-request-*")
	if err != nil {
		return nil, false, fmt.Errorf("create Mail.app bridge request: %w", err)
	}
	requestPath := requestFile.Name()
	defer func() {
		resultErr = errors.Join(resultErr, bridgeCleanupError("remove private bridge request", os.Remove(requestPath)))
	}()
	if _, err := requestFile.WriteString(request); err != nil {
		return nil, false, errors.Join(
			fmt.Errorf("write Mail.app bridge request: %w", err), requestFile.Close(),
		)
	}
	if err := requestFile.Close(); err != nil {
		return nil, false, fmt.Errorf("close Mail.app bridge request: %w", err)
	}

	cancellationRoot, err := os.MkdirTemp("", "mailcli-bridge-cancellation-*")
	if err != nil {
		return nil, false, fmt.Errorf("create Mail.app bridge cancellation directory: %w", err)
	}
	defer func() {
		resultErr = errors.Join(
			resultErr,
			bridgeCleanupError("remove private bridge cancellation directory", os.RemoveAll(cancellationRoot)),
		)
	}()
	cancellationPath := filepath.Join(cancellationRoot, "requested")

	command := exec.CommandContext(
		ctx, osaScriptPath, "-l", "JavaScript", "-e", script, requestPath, cancellationPath,
	)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.WaitDelay = r.cancellationGrace
	if command.WaitDelay <= 0 {
		command.WaitDelay = osaCancellationGrace
	}
	command.Cancel = func() error {
		marker, createErr := os.OpenFile(cancellationPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(createErr, os.ErrExist) {
			return nil
		}
		if createErr != nil {
			return createErr
		}
		return marker.Close()
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		return nil, false, formatOSAError(ctx, err, nil)
	}
	if r.started != nil {
		r.started(command.Process.Pid)
	}
	err = command.Wait()
	groupErr := terminateOwnedProcessGroup(command.Process.Pid)
	if err == nil || command.ProcessState != nil && command.ProcessState.Success() {
		if groupErr != nil {
			return stdout.Bytes(), true, bridgeCleanupError("terminate owned osascript process group", groupErr)
		}
		return stdout.Bytes(), true, nil
	}
	return nil, true, errors.Join(formatOSAError(ctx, err, stderr.Bytes()), groupErr)
}

func bridgeCleanupError(action string, err error) error {
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return &OperationError{Code: "bridge_cleanup_failed", Message: fmt.Sprintf("%s: %v", action, err)}
}

func terminateOwnedProcessGroup(processID int) error {
	groupID := -processID
	probeErr := syscall.Kill(groupID, syscall.Signal(0))
	if errors.Is(probeErr, syscall.ESRCH) {
		return nil
	}
	if probeErr != nil {
		return fmt.Errorf("inspect osascript process group %d: %w", processID, probeErr)
	}
	if err := syscall.Kill(groupID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("terminate osascript process group %d: %w", processID, err)
	}

	deadline := time.Now().Add(processGroupTerminationWait)
	for {
		err := syscall.Kill(groupID, syscall.Signal(0))
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("verify osascript process group %d termination: %w", processID, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("osascript process group %d remained after termination", processID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func formatOSAError(ctx context.Context, err error, stderr []byte) error {
	contextErr := ctx.Err()
	if exitError, ok := errors.AsType[*exec.ExitError](err); ok {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(exitError.Stderr))
		}
		err = fmt.Errorf("run Mail.app bridge: %w: %s", err, detail)
	} else {
		err = fmt.Errorf("run Mail.app bridge: %w", err)
	}
	if contextErr != nil {
		return errors.Join(contextErr, err)
	}
	return err
}

func (c *Client) Probe(ctx context.Context, live bool) mail.DiagnosticReport {
	return Probe(ctx, live, c.gate)
}

func (c *Client) ListAccounts(ctx context.Context) ([]mail.Account, error) {
	catalog, err := c.ListAccountCatalog(ctx)
	return catalog.Accounts, err
}

// ListAccountCatalog lists Mail.app's enabled accounts. An account with a
// failed property read is listed degraded, one whose ID could not be read
// cannot be listed; either makes the catalog incomplete.
func (c *Client) ListAccountCatalog(ctx context.Context) (mail.AccountCatalog, error) {
	response, err := c.invoke(ctx, bridgeRequest{Operation: "accounts.list"})
	if err != nil {
		return mail.AccountCatalog{}, err
	}

	catalog := mail.AccountCatalog{Accounts: make([]mail.Account, 0, len(response.Accounts)), Complete: true}
	for _, item := range response.Accounts {
		if err := validUnobserved(item.Unobserved, unobservableAccountFields); err != nil {
			return mail.AccountCatalog{}, err
		}
		if slices.Contains(item.Unobserved, "id") {
			catalog.Complete = false
			continue
		}
		ref, err := encodeAccountReference(item.ID)
		if err != nil {
			return mail.AccountCatalog{}, err
		}
		account := mail.Account{
			Ref: ref, Name: item.Name, Type: mail.AccountTypeUnknown, DisplayName: item.Name,
			EmailAddresses: item.EmailAddresses, DiscoveredSenderIdentities: append([]string(nil), item.EmailAddresses...),
			ConfiguredSenderAliases: []string{}, State: "ok",
			IdentityCoverage: mail.SenderIdentityCoverage{
				Source: mail.SenderIdentityCoverageSourceMailApp,
				State:  mail.SenderIdentityCoverageStateComplete,
			},
		}
		if len(item.Unobserved) > 0 {
			catalog.Complete = false
			account.State = "degraded"
			account.DegradedReason = "mail_app_property_unreadable"
			account.DegradedRemediation = "Mail.app could not read " + strings.Join(item.Unobserved, ", ") + "; retry once Mail.app has loaded the account"
			account.IdentityCoverage.State = mail.SenderIdentityCoverageStateUnavailable
		}
		catalog.Accounts = append(catalog.Accounts, account)
	}
	return catalog, nil
}

func (c *Client) ListMessages(ctx context.Context, request mail.ListMessagesRequest) (mail.MessagePage, error) {
	bridge, err := listMessagesBridgeRequest(request)
	if err != nil {
		return mail.MessagePage{}, err
	}
	response, err := c.invoke(ctx, bridge)
	if err != nil {
		return mail.MessagePage{}, err
	}
	page, err := c.messagePage(response.Messages)
	if err != nil {
		return mail.MessagePage{}, err
	}
	return addListCursor(page, response, request.MailboxRef)
}

func listMessagesBridgeRequest(request mail.ListMessagesRequest) (bridgeRequest, error) {
	mailbox, err := decodeMailboxReference(request.MailboxRef)
	if err != nil {
		return bridgeRequest{}, invalidReference("mailbox ref", err)
	}
	bridge := bridgeRequest{
		Operation: "messages.list", AccountID: mailbox.AccountID,
		MailboxPath: mailbox.Path, Limit: request.Limit,
	}
	if request.Cursor != "" {
		cursor, err := decodeListCursor(request.Cursor)
		if err != nil {
			return bridgeRequest{}, invalidCursor(err)
		}
		if cursor.MailboxRef != request.MailboxRef {
			return bridgeRequest{}, invalidCursor(fmt.Errorf("cursor belongs to a different mailbox"))
		}
		bridge.Offset = cursor.Offset
		bridge.ExpectedPreviousID = cursor.PreviousID
	}
	return bridge, nil
}

func addListCursor(page mail.MessagePage, response bridgeResponse, mailboxRef string) (mail.MessagePage, error) {
	if (response.NextOffset == nil) != (response.NextPreviousID == nil) {
		return mail.MessagePage{}, fmt.Errorf("mail bridge returned an incomplete cursor")
	}
	if response.NextOffset != nil && response.NextPreviousID != nil {
		cursor, err := encodeListCursor(listCursor{
			MailboxRef: mailboxRef,
			Offset:     *response.NextOffset, PreviousID: *response.NextPreviousID,
		})
		if err != nil {
			return mail.MessagePage{}, err
		}
		page.NextCursor = cursor
	}
	return page, nil
}

func invalidReference(name string, err error) error {
	return &OperationError{
		Code: "invalid_reference", Message: fmt.Sprintf("invalid %s: %v", name, err),
	}
}

func invalidCursor(err error) error {
	return &OperationError{Code: "invalid_cursor", Message: "invalid cursor: " + err.Error()}
}

func (c *Client) invoke(ctx context.Context, request bridgeRequest) (bridgeResponse, error) {
	response, _, err := c.invokeWithState(ctx, request)
	return response, err
}

func (c *Client) invokeWithState(
	ctx context.Context,
	request bridgeRequest,
) (bridgeResponse, bool, error) {
	release, err := c.acquireAccess(ctx)
	if err != nil {
		return bridgeResponse{}, false, err
	}
	request.MailPID = release.TargetPID()
	mutation := operationCanLeaveUncertainMailState(request.Operation)
	if mutation {
		if armErr := release.ArmUncertainState(); armErr != nil {
			releaseErr := release.Release(false)
			return bridgeResponse{}, false, errors.Join(&OperationError{
				Code: "mail_access_gate_failed",
				Message: fmt.Sprintf(
					"MailCLI could not durably arm recovery state; the Mail.app operation did not start: %v",
					armErr,
				),
			}, releaseErr)
		}
	}
	response, started, completed, invokeErr := c.invokeUnlockedWithState(ctx, request)
	uncertain := response.RecoveryRequired ||
		mutation && response.Dispatched && !response.OK && !isAutomationDenial(invokeErr) ||
		started && !completed && mutation &&
			!isAutomationDenial(invokeErr)
	releaseErr := release.Release(uncertain)
	if releaseErr != nil {
		releaseErr = fmt.Errorf("release Mail.app access gate: %w", releaseErr)
		if invokeErr != nil {
			return bridgeResponse{}, started, errors.Join(invokeErr, releaseErr)
		}
		return bridgeResponse{}, started, releaseErr
	}
	return response, started, invokeErr
}

func operationCanLeaveUncertainMailState(operation string) bool {
	return operation == mailSyncOperation
}

func isAutomationDenial(err error) bool {
	if err == nil {
		return false
	}
	var bridgeFailure *OperationError
	if errors.As(err, &bridgeFailure) && bridgeFailure.Code == "mail_automation_denied" {
		return true
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "-1743") ||
		strings.Contains(detail, "not authorized to send apple events") ||
		strings.Contains(detail, "not authorised to send apple events")
}

func (c *Client) acquireAccess(ctx context.Context) (accessLease, error) {
	if c.gate == nil {
		return noOpAccessLease{}, nil
	}
	release, err := c.gate.Acquire(ctx)
	if err == nil {
		return release, nil
	}
	return nil, mapAccessGateError(ctx, err)
}

// mapAccessGateError reports an ended wait as mail_busy only while the caller's
// context is live: then the gate's own wait budget expired. A canceled caller
// or an expired caller deadline keeps its own code.
func mapAccessGateError(ctx context.Context, err error) error {
	if callerErr := ctx.Err(); callerErr != nil {
		return &OperationError{
			Code:    mail.ContextErrorCode(callerErr),
			Message: "the caller ended the request before Mail.app access was granted; this request did not start",
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &OperationError{
			Code:    "mail_busy",
			Message: "Mail.app access is busy with another MailCLI operation; this request did not start",
		}
	}
	if _, ok := errors.AsType[*uncertainMailStateError](err); ok {
		return &OperationError{
			Code:    "mail_recovery_required",
			Message: "a previous Mail.app operation timed out and may still be running; quit and reopen Mail before retrying",
		}
	}
	if _, ok := errors.AsType[*invalidAccessGateStateError](err); ok {
		return &OperationError{
			Code:    "mail_access_gate_corrupt",
			Message: "MailCLI recovery state is invalid; quit Mail.app and retry this same operation while it is stopped. If repair returns mail_not_running, reopen Mail.app and retry; never remove or replace the access-gate file",
		}
	}
	if _, ok := errors.AsType[*unsafeAccessGatePathError](err); ok {
		return &OperationError{
			Code:    "mail_access_gate_unsafe",
			Message: "MailCLI rejected an unsafe access-gate path before dispatch; inspect the existing directory and lock identity, and do not alter the lock until its origin is verified",
		}
	}
	if _, ok := errors.AsType[*mailNotRunningError](err); ok {
		return &OperationError{
			Code:    "mail_not_running",
			Message: "Mail.app is not running and this operation works only through it; nothing was started. Sending mail and `mailcli messages new` work without Mail.app; ask the user before opening it, then retry this same operation",
		}
	}
	return fmt.Errorf("acquire Mail.app access gate: %w", err)
}

type noOpAccessLease struct{}

func (noOpAccessLease) TargetPID() int           { return 0 }
func (noOpAccessLease) ArmUncertainState() error { return nil }
func (noOpAccessLease) Release(bool) error       { return nil }

func (c *Client) invokeUnlockedWithState(
	ctx context.Context,
	request bridgeRequest,
) (bridgeResponse, bool, bool, error) {
	payload, err := json.Marshal(request)
	if err != nil {
		return bridgeResponse{}, false, false, fmt.Errorf("encode Mail.app bridge request: %w", err)
	}
	output, started, err := c.runner.Run(ctx, bridgeScript, string(payload))
	postflightErr := errorWithCode(err, "bridge_cleanup_failed")
	if err != nil && (postflightErr == nil || len(output) == 0) {
		return bridgeResponse{}, started, false, err
	}

	var response bridgeResponse
	if err := json.Unmarshal(output, &response); err != nil {
		return bridgeResponse{}, true, false, fmt.Errorf("decode Mail.app bridge response: %w", err)
	}
	if !response.OK {
		if response.Error == nil {
			return response, true, true, errors.Join(
				fmt.Errorf("mail bridge failed without an error"), postflightErr,
			)
		}
		if response.Error.Code == bridgeCancelledBeforeDispatch && !response.Dispatched {
			cause := ctx.Err()
			if cause == nil {
				cause = context.Canceled
			}
			return response, true, true, errors.Join(
				fmt.Errorf("stopped before the Mail.app dispatch: %w", cause), postflightErr,
			)
		}
		return response, true, true, errors.Join(&OperationError{
			Code: response.Error.Code, Message: response.Error.Message,
		}, postflightErr)
	}
	return response, true, true, postflightErr
}

func errorWithCode(err error, code string) error {
	if err == nil {
		return nil
	}
	if coded, ok := err.(interface {
		error
		ErrorCode() string
	}); ok && coded.ErrorCode() == code {
		return coded
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if matched := errorWithCode(child, code); matched != nil {
				return matched
			}
		}
		return nil
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return errorWithCode(wrapped.Unwrap(), code)
	}
	return nil
}

func (c *Client) messagePage(items []bridgeMessage) (mail.MessagePage, error) {
	messages := make([]mail.MessageSummary, 0, len(items))
	for _, item := range items {
		summary, err := mapMessageSummary(item)
		if err != nil {
			return mail.MessagePage{}, err
		}
		messages = append(messages, summary)
	}
	return mail.MessagePage{Messages: messages}, nil
}

func mapMessageSummary(item bridgeMessage) (mail.MessageSummary, error) {
	if err := validUnobserved(item.Unobserved, unobservableMessageFields); err != nil {
		return mail.MessageSummary{}, err
	}
	mailboxRef, err := encodeMailboxReference(item.AccountID, item.MailboxPath)
	if err != nil {
		return mail.MessageSummary{}, err
	}
	messageRef, err := encodeMessageReference(messageReference{
		AccountID: item.AccountID, MailboxPath: item.MailboxPath,
		LibraryID: item.LibraryID, ExpectedMessageID: item.MessageID, ExpectedSubject: item.Subject,
	})
	if err != nil {
		return mail.MessageSummary{}, err
	}
	summary := mail.MessageSummary{
		Ref: messageRef, MailboxRef: mailboxRef, MessageID: item.MessageID,
		Subject: item.Subject, Sender: item.Sender, DateReceived: item.DateReceived,
		DateSent: item.DateSent, Read: item.Read, Flagged: item.Flagged,
		Junk: item.Junk, Deleted: item.Deleted,
		Size: item.Size, AttachmentCount: item.AttachmentCount,
	}
	// A failed read keeps its false or zero fallback, which must not stand
	// as an observation.
	for _, field := range item.Unobserved {
		switch field {
		case "read", "flagged", "junk", "deleted":
			summary.FlagsState = mail.MessageServerStateUnverified
		case "attachment_count":
			summary.AttachmentCountState = mail.AttachmentCountUnknown
		}
	}
	return summary, nil
}
