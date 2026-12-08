//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"errors"
	"fmt"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/statepaths"
)

// BenchmarkLinuxMirrorProfileVerifications times two unchanged index passes,
// each verifying the profile several times, against a catalog of 1, 3 and 10
// accounts.
func BenchmarkLinuxMirrorProfileVerifications(b *testing.B) {
	for _, count := range []int{1, 3, 10} {
		b.Run(fmt.Sprintf("accounts-%d", count), func(b *testing.B) {
			store, _, profile := seedLinuxReadStore(b)
			paths, err := statepaths.Default()
			if err != nil {
				b.Fatal(err)
			}
			for index := 1; index < count; index++ {
				extra := profile
				extra.Revision, extra.CreatedRestoreEpoch = 0, ""
				extra.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+index)
				extra.DisplayName = fmt.Sprintf("Fixture mailbox %d", index)
				imap := *profile.IMAP
				imap.CredentialID = fmt.Sprintf("bench-profile-credential-%d", index)
				extra.IMAP = &imap
				if _, err := accounts.NewStore(paths).UpsertWithRetirement(b.Context(), extra, 0, nil); err != nil {
					b.Fatal(err)
				}
			}
			for b.Loop() {
				for range 2 {
					if _, _, err := store.RefreshSearchIndex(b.Context(), paths, profile, false); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// Several profile verifications of one store handle decode the account
// catalog once while its bytes stay the same, and a catalog change between
// two verifications is still seen by the next one.
func TestLinuxMirrorProfileVerificationsShareOneCatalogDecode(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := store.RefreshSearchIndex(t.Context(), paths, profile, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := verifyMirrorProfile(t.Context(), paths, &store.catalog, profile); err != nil {
		t.Fatal(err)
	}
	if decodes := store.catalog.DecodeCount(); decodes != 1 {
		t.Fatalf("three verifications decoded the catalog %d times, want 1", decodes)
	}
	changed := profile
	changed.DisplayName = "Renamed mailbox"
	if _, err := accounts.NewStore(paths).UpsertWithRetirement(t.Context(), changed, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	if err := verifyMirrorProfile(t.Context(), paths, &store.catalog, profile); !errors.Is(err, ErrLinuxMirrorStale) {
		t.Fatalf("verification after a catalog change = %v, want ErrLinuxMirrorStale", err)
	}
	if decodes := store.catalog.DecodeCount(); decodes != 2 {
		t.Fatalf("the changed catalog was decoded %d times in total, want 2", decodes)
	}
}
