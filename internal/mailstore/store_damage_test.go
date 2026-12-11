//go:build cgo

package mailstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// TestDamagedStoreIsNamed damages the database where the first connection and
// where the schema check notice it.
func TestDamagedStoreIsNamed(t *testing.T) {
	for _, test := range []struct {
		name   string
		damage func(t *testing.T, path string, pageSize int64, propertiesPage int64)
	}{
		{"file header", func(t *testing.T, path string, _, _ int64) { overwriteEnvelopeIndex(t, path, 0, 100) }},
		{"schema page", func(t *testing.T, path string, _, _ int64) { overwriteEnvelopeIndex(t, path, 100, 200) }},
		{"properties page", func(t *testing.T, path string, pageSize, page int64) {
			overwriteEnvelopeIndex(t, path, (page-1)*pageSize, int(pageSize))
		}},
		{"truncated file", func(t *testing.T, path string, pageSize, _ int64) {
			if err := os.Truncate(path, pageSize); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := createSearchFixtureData(t, 0, false)
			path := filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName)
			writer := openTestWriter(t, path)
			var pageSize, propertiesPage int64
			if err := errors.Join(
				writer.QueryRow("PRAGMA page_size").Scan(&pageSize),
				writer.QueryRow("SELECT rootpage FROM sqlite_schema WHERE name='properties'").Scan(&propertiesPage),
				writer.Close(),
			); err != nil {
				t.Fatal(err)
			}
			test.damage(t, path, pageSize, propertiesPage)
			store, err := Open(context.Background(), Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs})
			if err == nil {
				closeTestResourceNow(t, store, "damaged store")
				t.Fatal("opened a damaged store")
			}
			if nestedErrorCode(err) != "unsupported_mail_store_schema" || !strings.Contains(err.Error(), "Envelope Index is damaged") {
				t.Fatalf("open error = %v, want the damage named", err)
			}
		})
	}
}

func TestOnlyDamageIsReportedAsDamage(t *testing.T) {
	for _, err := range []error{
		sqlite3.Error{Code: sqlite3.ErrCantOpen}, sqlite3.Error{Code: sqlite3.ErrBusy}, sqlite3.Error{Code: sqlite3.ErrIoErr},
		sqlite3.Error{Code: sqlite3.ErrPerm}, os.ErrPermission, context.DeadlineExceeded,
	} {
		if damaged := damagedStoreError(err); damaged != nil {
			t.Errorf("%v is reported as damage: %v", err, damaged)
		}
	}
}
