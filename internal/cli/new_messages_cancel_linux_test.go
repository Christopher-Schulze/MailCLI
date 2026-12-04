//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

var newMessagesCancelProfiles = []accounts.Account{
	{ID: "11111111-1111-4111-8111-111111111111"},
	{ID: "22222222-2222-4222-8222-222222222222"},
	{ID: "33333333-3333-4333-8333-333333333333"},
}

func checkedNewMailbox(t *testing.T, profile accounts.Account) mail.NewMailbox {
	t.Helper()
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	return mail.NewMailbox{AccountRef: ref, State: mail.NewMailboxStateChecked, NewCount: 1}
}

func TestLinuxNewMessagesStopsOnCallerCancellation(t *testing.T) {
	stopped := errors.New("caller stopped")
	tests := []struct {
		name string
		// observe runs for profile index; cancel ends the caller's context.
		observe      func(t *testing.T, index int, cancel func()) (mail.NewMailbox, error)
		wantObserved int
	}{
		{name: "after a successful account", wantObserved: 1, observe: func(t *testing.T, index int, cancel func()) (mail.NewMailbox, error) {
			if index == 0 {
				cancel()
			}
			return checkedNewMailbox(t, newMessagesCancelProfiles[index]), nil
		}},
		{name: "during a later account", wantObserved: 2, observe: func(t *testing.T, index int, cancel func()) (mail.NewMailbox, error) {
			if index == 1 {
				cancel()
				return mail.NewMailbox{}, errors.New("IMAP connection closed")
			}
			return checkedNewMailbox(t, newMessagesCancelProfiles[index]), nil
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parent, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			operation, stop := context.WithTimeout(parent, time.Minute)
			defer stop()
			var observed []string
			result, err := collectLinuxNewMessages(operation, newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5},
				func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
					observed = append(observed, profile.ID)
					return test.observe(t, len(observed)-1, func() { cancel(stopped) })
				}, func(error) string { return "" })
			if errorCode(err) != "operation_canceled" || len(result.Mailboxes) != 1 || result.Complete {
				t.Fatalf("result = %+v, error = %v; want one partial mailbox and operation_canceled", result, err)
			}
			if len(observed) != test.wantObserved {
				t.Fatalf("observed profiles %v; want no account started after the cancellation", observed)
			}
			var stdout, stderr bytes.Buffer
			code := failCommandWithData("messages.new", true, responseData{NewMessages: &result}, err, &stdout, &stderr)
			var response envelope
			if decodeErr := json.Unmarshal(stdout.Bytes(), &response); decodeErr != nil || code != 1 || response.OK ||
				response.Error == nil || response.Error.Code != "operation_canceled" || response.Next == nil || response.Next.Do != "stop" ||
				response.Data.NewMessages == nil || len(response.Data.NewMessages.Mailboxes) != 1 {
				t.Fatalf("exit %d, response %s, decode %v", code, stdout.String(), decodeErr)
			}
		})
	}
}

func TestLinuxNewMessagesKeepsPartialResultOnDeadline(t *testing.T) {
	operation, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	calls := 0
	result, err := collectLinuxNewMessages(operation, newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5},
		func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
			calls++
			if calls == 1 {
				return checkedNewMailbox(t, profile), nil
			}
			<-ctx.Done()
			return mail.NewMailbox{}, ctx.Err()
		}, func(error) string { return "" })
	if err != nil || len(result.Mailboxes) != 1 || len(result.Failures) != 2 || result.Complete || calls != 3 {
		t.Fatalf("deadline result = %+v, error = %v, calls = %d; want a partial result with two failures", result, err, calls)
	}
	for _, failure := range result.Failures {
		if failure.Code != "operation_timeout" {
			t.Fatalf("deadline failure = %+v, want operation_timeout", failure)
		}
	}
}
