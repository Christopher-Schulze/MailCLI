//go:build cgo

package mailstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
)

func TestListAccountCatalogKeepsGlobalSchemaFailureHardAndWrapped(t *testing.T) {
	store, _ := newSearchFixture(t)
	closeTestResource(t, store, "test store")
	installImapIdentityFixture(t, store, "identity@example.com")
	writer := openTestWriter(t, filepath.Join(store.versionRoot, "MailData", envelopeIndexName))
	if _, err := writer.Exec(`DROP TABLE addresses`); err != nil {
		closeTestResourceNow(t, writer, "schema writer")
		t.Fatalf("drop addresses table: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close schema writer: %v", err)
	}

	_, err := store.ListAccountCatalog(context.Background())
	if errorCodeForTest(err) != "account_catalog_incomplete" {
		t.Fatalf("ListAccountCatalog() error = %v, want account_catalog_incomplete", err)
	}
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) {
		t.Fatalf("ListAccountCatalog() error = %v, want wrapped sqlite error", err)
	}
}
