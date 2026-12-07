//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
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
			// One account at a time, as in human mode, makes "no account
			// started after the cancellation" observable.
			result, err := collectLinuxNewMessages(operation, newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5}, 1,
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

// Three accounts whose servers each take 200 ms are observed at once: the
// command takes one server delay, not three, and lists the accounts in
// catalog order although they finish in reverse. A failing account is listed
// under that account only. The synctest bubble also proves that no worker
// outlives the call.
func TestLinuxNewMessagesObservesAccountsConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := time.Now()
		result, err := collectLinuxNewMessages(t.Context(), newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5}, mail.AccountConcurrency,
			func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
				index := slices.IndexFunc(newMessagesCancelProfiles, func(candidate accounts.Account) bool { return candidate.ID == profile.ID })
				time.Sleep(200*time.Millisecond - time.Duration(index)*time.Millisecond)
				if index == 1 {
					return mail.NewMailbox{}, errors.New("IMAP connection closed")
				}
				return checkedNewMailbox(t, profile), nil
			}, func(error) string { return "" })
		if elapsed := time.Since(started); elapsed >= 450*time.Millisecond {
			t.Fatalf("three 200 ms accounts took %v", elapsed)
		}
		if err != nil || len(result.Mailboxes) != 2 || len(result.Failures) != 1 || result.Complete || result.NewCount != 2 {
			t.Fatalf("result = %+v, error = %v; want two mailboxes and one failure", result, err)
		}
		for position, index := range []int{0, 2} {
			want, _ := mailref.EncodeAccount(newMessagesCancelProfiles[index].ID)
			if result.Mailboxes[position].AccountRef != want {
				t.Fatalf("mailbox %d belongs to %s, want catalog order %s", position, result.Mailboxes[position].AccountRef, want)
			}
		}
		if failed, _ := mailref.EncodeAccount(newMessagesCancelProfiles[1].ID); result.Failures[0].Account != failed {
			t.Fatalf("failure %+v is not listed under the failing account %s", result.Failures[0], failed)
		}
	})
}

// A caller cancellation while all accounts are in flight returns as soon as
// the observations end and leaves no worker behind.
func TestLinuxNewMessagesConcurrentCancellationReturnsPromptly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var inFlight atomic.Int32
		go func() {
			synctest.Wait()
			cancel()
		}()
		result, err := collectLinuxNewMessages(ctx, newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5}, mail.AccountConcurrency,
			func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
				inFlight.Add(1)
				<-ctx.Done()
				return mail.NewMailbox{}, ctx.Err()
			}, func(error) string { return "" })
		if errorCode(err) != "operation_canceled" || len(result.Mailboxes) != 0 || inFlight.Load() != 3 {
			t.Fatalf("result = %+v, error = %v, in flight %d; want operation_canceled after three concurrent starts", result, err, inFlight.Load())
		}
	})
}

func TestLinuxNewMessagesKeepsPartialResultOnDeadline(t *testing.T) {
	operation, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	var calls atomic.Int32
	result, err := collectLinuxNewMessages(operation, newMessagesCancelProfiles, mail.NewMessagesRequest{Limit: 5}, mail.AccountConcurrency,
		func(ctx context.Context, profile accounts.Account) (mail.NewMailbox, error) {
			if calls.Add(1) == 1 {
				return checkedNewMailbox(t, profile), nil
			}
			<-ctx.Done()
			return mail.NewMailbox{}, ctx.Err()
		}, func(error) string { return "" })
	if err != nil || len(result.Mailboxes) != 1 || len(result.Failures) != 2 || result.Complete || calls.Load() != 3 {
		t.Fatalf("deadline result = %+v, error = %v, calls = %d; want a partial result with two failures", result, err, calls.Load())
	}
	for _, failure := range result.Failures {
		if failure.Code != "operation_timeout" {
			t.Fatalf("deadline failure = %+v, want operation_timeout", failure)
		}
	}
}
