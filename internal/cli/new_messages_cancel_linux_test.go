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

// sync --check stops at a caller cancellation like messages new: no later
// account is checked and the command fails; a cursor that does not match
// carries no partial data.
func TestLinuxSyncCheckStopsOnCallerCancellation(t *testing.T) {
	parent, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	var checked []string
	result, err := collectLinuxSyncCheck(parent, "", newMessagesCancelProfiles, func(ctx context.Context, profile accounts.Account) (mail.SyncCheckResult, error) {
		checked = append(checked, profile.ID)
		if len(checked) == 2 {
			cancel(errors.New("caller stopped"))
			return mail.SyncCheckResult{}, errors.New("IMAP connection closed")
		}
		return mail.SyncCheckResult{Mailboxes: []mail.MailboxDelta{{MailboxRef: "mbx_" + profile.ID[:8]}}}, nil
	}, func(error) string { return "" })
	if errorCode(err) != "operation_canceled" || len(checked) != 2 || len(result.Mailboxes) != 1 || result.Complete {
		t.Fatalf("result = %+v, error = %v, checked %v; want one row, operation_canceled and no later account", result, err, checked)
	}
	var stdout, stderr bytes.Buffer
	if code := failCommandWithData("sync", true, responseData{SyncCheck: &result}, err, &stdout, &stderr); code == 0 {
		t.Fatalf("a canceled sync check exited 0: %s", &stdout)
	}
	result, err = collectLinuxSyncCheck(t.Context(), "", newMessagesCancelProfiles[:1], func(context.Context, accounts.Account) (mail.SyncCheckResult, error) {
		return mail.SyncCheckResult{Failures: []mail.SyncCheckFailure{{Code: "mailbox_catalog_incomplete"}}}, mail.ErrSyncCheckCursor
	}, func(error) string { return "" })
	if !errors.Is(err, mail.ErrSyncCheckCursor) || errorCode(err) != "invalid_argument" || result.Mailboxes != nil || result.Failures != nil {
		t.Fatalf("cursor rejection = %+v, %v; want a plain invalid_argument", result, err)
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
