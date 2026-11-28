package compose

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHandoffSuccessWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(payload string, _ <-chan struct{}) (string, error) {
		if !strings.Contains(payload, "a@example.com") {
			t.Fatalf("payload = %s, want recipient", payload)
		}
		return `{"ok":true,"opened":true,"mail_application":"com.apple.mail","dispatched":true}`, nil
	}

	result, err := handoffWithDispatch(context.Background(), Request{Recipients: []string{"a@example.com"}}, nil)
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

	if _, err := handoffWithDispatch(context.Background(), Request{}, nil); err != nil {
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

	if _, err := handoffWithDispatch(context.Background(), Request{Subject: "before\x00after"}, nil); err != nil {
		t.Fatalf("Handoff() error = %v", err)
	}
}

func TestHandoffNativeErrorWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(string, <-chan struct{}) (string, error) {
		return "", context.DeadlineExceeded
	}

	if _, err := handoffWithDispatch(context.Background(), Request{Recipients: []string{"a@example.com"}}, nil); err != context.DeadlineExceeded {
		t.Errorf("Handoff() error = %v, want deadline", err)
	}
}

func TestHandoffNativeFailureJSONWithoutAppKit(t *testing.T) {
	original := invokeNativeCompose
	t.Cleanup(func() { invokeNativeCompose = original })
	invokeNativeCompose = func(string, <-chan struct{}) (string, error) {
		return `{"ok":false,"code":"compose_failed","message":"native failed"}`, nil
	}

	_, err := handoffWithDispatch(context.Background(), Request{Recipients: []string{"a@example.com"}}, nil)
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
