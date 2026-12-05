package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
)

type Request struct {
	Recipients  []string `json:"recipients"`
	Subject     string   `json:"subject"`
	PlainBody   string   `json:"plain_body"`
	HTMLBody    string   `json:"html_body,omitempty"`
	Attachments []string `json:"attachments"`
}

type Result struct {
	Opened          bool   `json:"opened"`
	MailApplication string `json:"mail_application,omitempty"`
	State           State  `json:"state"`
}

// State identifies the external boundary reached by a compose handoff.
// Completion means that the sharing-service delegate confirmed the request;
// it never means that Mail saved or sent the draft.
type State string

const (
	StateConfirmedCompletion    State = "confirmed_completion"
	StateConfirmedFailure       State = "confirmed_failure"
	StateCanceledBeforeDispatch State = "canceled_before_dispatch"
	StateOutcomeUnknown         State = "outcome_unknown"
)

type nativeResponse struct {
	OK              bool   `json:"ok"`
	Code            string `json:"code,omitempty"`
	Message         string `json:"message,omitempty"`
	Opened          bool   `json:"opened,omitempty"`
	MailApplication string `json:"mail_application,omitempty"`
	Dispatched      bool   `json:"dispatched,omitempty"`
}

type Error struct {
	Code       string
	Message    string
	State      State
	Dispatched bool
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) ErrorCode() string {
	return e.Code
}

type nativeComposeInvoker func(string, <-chan struct{}) (string, error)

// DispatchObserver is called immediately before the native sharing-service
// invocation. The observer must persist its own lifecycle marker and return;
// it cannot cancel or close the external Mail compose window.
type DispatchObserver func() error

// HandoffWithDispatch refuses unsupported platforms before any dispatch marker.
func HandoffWithDispatch(ctx context.Context, request Request, observer DispatchObserver) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if !Supported {
		return Result{State: StateConfirmedFailure}, &Error{
			Code: "unsupported_platform", Message: "visible Apple Mail compose requires macOS with AppKit",
			State: StateConfirmedFailure,
		}
	}
	return handoffWithDispatch(ctx, request, observer)
}

// handoffWithDispatch owns the platform-independent native outcome protocol.
func handoffWithDispatch(ctx context.Context, request Request, observer DispatchObserver) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if request.Recipients == nil {
		request.Recipients = []string{}
	}
	if request.Attachments == nil {
		request.Attachments = []string{}
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return Result{}, fmt.Errorf("encode compose handoff: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	cancelRequested := make(chan struct{})
	callDone := make(chan struct{})
	var cancellationObserved atomic.Bool
	cancelWatcherDone := make(chan struct{})
	go func() {
		defer close(cancelWatcherDone)
		select {
		case <-ctx.Done():
			cancellationObserved.Store(true)
			close(cancelRequested)
		case <-callDone:
			if ctx.Err() != nil {
				cancellationObserved.Store(true)
				close(cancelRequested)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		close(callDone)
		<-cancelWatcherDone
		return Result{State: StateCanceledBeforeDispatch}, errors.Join(err, canceledBeforeDispatchError())
	}
	if observer != nil {
		if err := observer(); err != nil {
			close(callDone)
			<-cancelWatcherDone
			return Result{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		close(callDone)
		<-cancelWatcherDone
		return Result{State: StateCanceledBeforeDispatch}, errors.Join(err, canceledBeforeDispatchError())
	}
	raw, invokeErr := invokeNativeCompose(string(payload), cancelRequested)
	close(callDone)
	<-cancelWatcherDone
	if raw != "" {
		result, parseErr := parseHandoffResponse(raw)
		if cancellationObserved.Load() {
			var handoffErr *Error
			if errors.As(parseErr, &handoffErr) && !handoffErr.Dispatched {
				return Result{State: StateCanceledBeforeDispatch}, errors.Join(ctx.Err(), parseErr, invokeErr)
			}
			return Result{State: StateOutcomeUnknown}, errors.Join(outcomeUnknownError(), parseErr, invokeErr)
		}
		// A typed native outcome keeps its state with or without an observer;
		// only an undecodable response after the dispatch mark is unknown.
		var typed *Error
		if parseErr != nil && observer != nil && !errors.As(parseErr, &typed) {
			return Result{State: StateOutcomeUnknown}, errors.Join(parseErr, outcomeUnknownError(), invokeErr)
		}
		if parseErr != nil && invokeErr != nil {
			return result, errors.Join(parseErr, invokeErr)
		}
		if parseErr != nil {
			return result, parseErr
		}
		return result, invokeErr
	}
	if cancellationObserved.Load() {
		return Result{State: StateOutcomeUnknown}, outcomeUnknownError()
	}
	if invokeErr != nil {
		if observer != nil {
			return Result{State: StateOutcomeUnknown}, errors.Join(invokeErr, outcomeUnknownError())
		}
		return Result{}, invokeErr
	}
	if observer != nil {
		// The dispatch mark is durable, so an empty answer cannot prove that
		// Mail.app did not open the compose.
		return Result{State: StateOutcomeUnknown}, outcomeUnknownError()
	}
	return Result{}, fmt.Errorf("compose handoff returned an empty result")
}

// parseHandoffResponse decodes the native JSON response into a typed result or error.
func parseHandoffResponse(raw string) (Result, error) {
	var response nativeResponse
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		return Result{}, fmt.Errorf("decode compose handoff: %w", err)
	}
	if !response.OK {
		state := StateConfirmedFailure
		switch response.Code {
		case "handoff_outcome_unknown":
			state = StateOutcomeUnknown
		case "handoff_canceled_before_dispatch":
			state = StateCanceledBeforeDispatch
		}
		return Result{State: state}, &Error{Code: response.Code, Message: response.Message, State: state, Dispatched: response.Dispatched}
	}
	if !response.Dispatched {
		return Result{State: StateConfirmedFailure}, &Error{
			Code: "handoff_response_invalid", Message: "native handoff reported success without a dispatch boundary",
			State: StateConfirmedFailure, Dispatched: false,
		}
	}
	return Result{Opened: response.Opened, MailApplication: response.MailApplication, State: StateConfirmedCompletion}, nil
}

func (e *Error) DispatchedToNative() bool {
	return e.Dispatched
}

func (e *Error) OutcomeUnknown() bool {
	return e.State == StateOutcomeUnknown || e.Code == "handoff_outcome_unknown"
}

func outcomeUnknownError() error {
	return &Error{
		Code:       "handoff_outcome_unknown",
		Message:    "compose handoff cancellation interrupted the wait; Mail.app may have opened the compose and no window-close operation is available",
		State:      StateOutcomeUnknown,
		Dispatched: true,
	}
}

func canceledBeforeDispatchError() error {
	return &Error{
		Code:       "handoff_canceled_before_dispatch",
		Message:    "compose handoff was canceled before native dispatch; no external compose was initiated",
		State:      StateCanceledBeforeDispatch,
		Dispatched: false,
	}
}
