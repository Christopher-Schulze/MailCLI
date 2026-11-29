package compose

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestHandoffSuccessWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(payload string, _ <-chan struct{}) (string, error) {
		if !Supported {
			t.Fatal("the public handoff dispatched on an unsupported build")
		}
		if !strings.Contains(payload, "a@example.com") {
			t.Fatalf("payload = %s, want recipient", payload)
		}
		return `{"ok":true,"opened":true,"mail_application":"com.apple.mail","dispatched":true}`, nil
	}

	result, err := Handoff(context.Background(), Request{Recipients: []string{"a@example.com"}})
	if !Supported {
		var unsupported *Error
		if !errors.As(err, &unsupported) || unsupported.Code != "unsupported_platform" || unsupported.Dispatched ||
			result.State != StateConfirmedFailure || result.Opened {
			t.Fatalf("unsupported public handoff = %#v, %v", result, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Handoff() error = %v", err)
	}
	if !result.Opened || result.MailApplication != "com.apple.mail" {
		t.Errorf("Handoff() = %#v", result)
	}
}

func TestHandoffNormalizesEmptyCollectionsForNativeContract(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(payload string, _ <-chan struct{}) (string, error) {
		var request Request
		if err := json.Unmarshal([]byte(payload), &request); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}
		if request.Recipients == nil || request.Attachments == nil {
			t.Fatalf("native collections = recipients %#v, attachments %#v; want arrays", request.Recipients, request.Attachments)
		}
		return `{"ok":true,"opened":true,"mail_application":"com.apple.mail","dispatched":true}`, nil
	}

	if _, err := exerciseNativeHandoff(context.Background(), Request{}, nil); err != nil {
		t.Fatalf("Handoff() error = %v", err)
	}
}

func TestHandoffEscapesEmbeddedNULBeforeNativeCall(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(payload string, _ <-chan struct{}) (string, error) {
		if strings.Contains(payload, "\x00") {
			t.Fatal("native payload contains an embedded NUL")
		}
		if !strings.Contains(payload, `\u0000`) {
			t.Fatalf("payload = %s, want JSON NUL escape", payload)
		}
		return `{"ok":true,"opened":true,"dispatched":true}`, nil
	}

	if _, err := exerciseNativeHandoff(context.Background(), Request{Subject: "before\x00after"}, nil); err != nil {
		t.Fatalf("Handoff() error = %v", err)
	}
}

func TestHandoffNativeErrorWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(string, <-chan struct{}) (string, error) {
		return "", context.DeadlineExceeded
	}

	if _, err := exerciseNativeHandoff(context.Background(), Request{Recipients: []string{"a@example.com"}}, nil); err != context.DeadlineExceeded {
		t.Errorf("Handoff() error = %v, want deadline", err)
	}
}

func TestHandoffNativeFailureJSONWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(string, <-chan struct{}) (string, error) {
		return `{"ok":false,"code":"compose_failed","message":"native failed"}`, nil
	}

	_, err := exerciseNativeHandoff(context.Background(), Request{Recipients: []string{"a@example.com"}}, nil)
	if err == nil {
		t.Fatal("Handoff() error = nil")
	}
	composeErr, ok := err.(*Error)
	if !ok {
		t.Fatalf("error type = %T", err)
	}
	if composeErr.Code != "compose_failed" {
		t.Errorf("Code = %q", composeErr.Code)
	}
}

func exerciseNativeHandoff(ctx context.Context, request Request, observer DispatchObserver) (Result, error) {
	if Supported {
		return HandoffWithDispatch(ctx, request, observer)
	}
	// Headless builds can exercise the isolated wire protocol with the inert
	// invoker after the public unsupported-platform behavior has its own test.
	return handoffWithDispatch(ctx, request, observer)
}
