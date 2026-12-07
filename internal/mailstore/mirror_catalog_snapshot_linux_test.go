//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"errors"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/statepaths"
)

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
