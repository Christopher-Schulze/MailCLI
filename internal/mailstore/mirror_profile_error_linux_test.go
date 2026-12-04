//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/statepaths"
)

// A failed profile check reports stale_reference only when the profile
// really changed; an unreadable catalog or a canceled call keeps its cause,
// on the read gateway and on the mutation path.
func TestLinuxProfileCheckKeepsNonStaleCauses(t *testing.T) {
	read := true
	for _, test := range []struct {
		name   string
		change func(*testing.T, statepaths.Paths, accounts.Account)
		cancel bool
		want   string
	}{
		{name: "revision change", want: "stale_reference", change: func(t *testing.T, paths statepaths.Paths, profile accounts.Account) {
			profile.DisplayName = "Renamed mailbox"
			if _, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unreadable catalog", want: "account_configuration_failed", change: func(t *testing.T, paths statepaths.Paths, _ accounts.Account) {
			catalog := filepath.Join(paths.Config, "accounts.json")
			if err := errors.Join(os.Remove(catalog), os.Mkdir(catalog, 0o700)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "canceled call", cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, reader, profile := seedLinuxReadStore(t)
			box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 71)
			date := int64(100)
			if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{readFixtureHeader(1, &date, "one", "")}, nil); err != nil {
				t.Fatal(err)
			}
			page, err := reader.ListMessages(mail.WithOfflineRead(t.Context()), mail.ListMessagesRequest{Limit: 1})
			if err != nil || len(page.Messages) != 1 {
				t.Fatalf("ListMessages() = %+v, %v", page, err)
			}
			ref := page.Messages[0].Ref
			target, err := reader.readTarget(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			paths, err := statepaths.Default()
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			if test.cancel {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			} else {
				test.change(t, paths, profile)
			}
			_, readErr := reader.remoteReadConfig(ctx, target)
			_, mutationErr := reader.MarkMessage(ctx, mail.MarkMessageRequest{Ref: ref, Read: &read})
			for path, err := range map[string]error{"read gateway": readErr, "mutation": mutationErr} {
				if test.cancel {
					if !errors.Is(err, context.Canceled) || mirrorErrorCode(err) == "stale_reference" {
						t.Fatalf("%s error = %v, want context.Canceled", path, err)
					}
					continue
				}
				if code := mirrorErrorCode(err); code != test.want {
					t.Fatalf("%s error = %v (code %q), want %s", path, err, code, test.want)
				}
			}
		})
	}
}

func mirrorErrorCode(err error) string {
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}
