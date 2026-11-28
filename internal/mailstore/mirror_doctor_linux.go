//go:build cgo

package mailstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

// ProbeLinuxSQLite verifies the SQLite core shipped in this executable in
// memory, even before the first account or mail database exists.
func ProbeLinuxSQLite(ctx context.Context) (detail string, resultErr error) {
	version, number, source := sqlite3.Version()
	if number < mirrorMinimumSQLite {
		return "", fmt.Errorf("%w: SQLite %s predates the required WAL fix", ErrLinuxMirrorSchema, version)
	}
	db := sql.OpenDB(&sqliteConnector{driver: &sqlite3.SQLiteDriver{}, dsn: ":memory:"})
	defer func() { resultErr = errors.Join(resultErr, db.Close()) }()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `CREATE VIRTUAL TABLE build_probe USING fts5(content);
INSERT INTO build_probe (content) VALUES ('mailcli runtime');`); err != nil {
		return "", err
	}
	var matched string
	if err := db.QueryRowContext(ctx, `SELECT content FROM build_probe WHERE build_probe MATCH 'mailcli'`).Scan(&matched); err != nil {
		return "", err
	}
	if matched != "mailcli runtime" {
		return "", ErrLinuxMirrorSchema
	}
	return fmt.Sprintf("SQLite %s, source %s. In-memory FTS5 insert and query passed.", version, source), nil
}

// LocalDiagnostics reports aggregate, local evidence. It opens neither
// original messages nor network sessions and does not migrate the store.
func (store *LinuxMirror) LocalDiagnostics(ctx context.Context, profiles []accounts.Account) ([]mail.Check, error) {
	if store == nil {
		return []mail.Check{{Name: "mirror", Status: "skip", Detail: "No local synchronization checkpoint exists. Run sync when IMAP is ready."}}, nil
	}
	identity, err := store.Identity(ctx)
	if err != nil {
		return nil, err
	}
	var integrity string
	if err := store.database.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil {
		return nil, err
	}
	if integrity != "ok" {
		return nil, ErrLinuxMirrorSchema
	}
	checks := []mail.Check{
		{Name: "mirror", Status: "pass", Detail: "Private SQLite database passed the local integrity check."},
		{Name: "search_index", Status: "pass", Detail: fmt.Sprintf("Active local search generation %d. Coverage follows the synchronized mailbox inventory.", identity.IndexGeneration)},
	}
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(store.root.Fd()), &filesystem); err != nil {
		return checks, err
	}
	if filesystem.Bsize <= 0 {
		return checks, ErrLinuxMirrorFilesystem
	}
	for _, profile := range profiles {
		checks, err = store.appendAccountDiagnostics(ctx, checks, profile, filesystem)
		if err != nil {
			return checks, err
		}
	}
	return checks, nil
}

func (store *LinuxMirror) appendAccountDiagnostics(ctx context.Context, checks []mail.Check, profile accounts.Account, filesystem unix.Statfs_t) ([]mail.Check, error) {
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		return checks, err
	}
	prefix := "account/" + accountRef + "/"
	reserve := uint64(linuxSyncFreeSpaceReserve)
	if profile.MailboxPolicy.FreeSpaceReserveBytes != nil {
		reserve = *profile.MailboxPolicy.FreeSpaceReserveBytes
	}
	blockSize := uint64(filesystem.Bsize)
	blocks := reserve / blockSize
	if reserve%blockSize != 0 {
		blocks++
	}
	space := mail.Check{Name: prefix + "disk", Status: "pass", Detail: "Available space meets the configured reserve."}
	if filesystem.Bavail < blocks {
		space.Status, space.Code, space.Detail = "fail", CodeLinuxMirrorDiskSpace, "Free space on the private mail volume before continuing sync."
	}
	checks = append(checks, space)
	if err := verifyMirrorCatalogScope(ctx, store.database, profile); err != nil {
		if errors.Is(err, errMirrorReceivingScope) {
			return append(checks, mail.Check{Name: prefix + "binding", Status: "fail", Code: "account_binding_changed",
				Detail: "The mirror belongs to a different receiving endpoint. Create a separate account for that endpoint."}), nil
		}
		return checks, err
	}
	if ceiling := profile.MailboxPolicy.MaximumStoredBytes; ceiling != 0 {
		var stored uint64
		err := store.database.QueryRowContext(ctx, "SELECT source_bytes FROM mirror_accounts WHERE id = ?", profile.ID).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return checks, err
		}
		quota := mail.Check{Name: prefix + "source_budget", Status: "pass", Detail: fmt.Sprintf("%d of %d configured source bytes stored.", stored, ceiling)}
		if stored >= ceiling {
			quota.Status, quota.Code = "warn", "account_source_budget"
			quota.Detail += " Raise the account's source budget before downloading more mail."
		}
		checks = append(checks, quota)
	}
	var observedAt int64
	var selected, complete int
	err = store.database.QueryRowContext(ctx, `SELECT c.observed_at, c.selected_mailboxes, (
SELECT count(*) FROM json_each(c.entries) entry
JOIN mirror_mailboxes b ON b.account_id = c.account_id AND b.server_name = json_extract(entry.value, '$.server_name')
WHERE json_extract(entry.value, '$.selected') = 1 AND b.catalog_state = 'listed' AND b.inventory_complete = 1)
FROM mirror_sync_catalog c WHERE c.account_id = ?`, profile.ID).Scan(&observedAt, &selected, &complete)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return checks, err
	}
	coverage := mail.Check{Name: prefix + "coverage", Status: "pass", Detail: fmt.Sprintf("%d/%d selected mailbox inventories complete. Last catalog observed %s.",
		complete, selected, time.Unix(observedAt, 0).UTC().Format(time.RFC3339))}
	switch {
	case observedAt == 0:
		coverage.Status, coverage.Detail = "skip", "No local account checkpoint exists. Run sync with this account."
	case complete != selected || time.Since(time.Unix(observedAt, 0)) > linuxInventoryFreshnessAge:
		coverage.Status, coverage.Code = "warn", CodeLinuxMirrorChanged
		coverage.Detail += " Run sync or sync --check to refresh coverage."
	}
	checks = append(checks, coverage)
	var missing, corrupt, inaccessible int
	if err := store.database.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE health = 'missing'),
count(*) FILTER (WHERE health = 'corrupt'), count(*) FILTER (WHERE health = 'inaccessible')
FROM mirror_sources WHERE account_id = ? AND health <> 'verified'`, profile.ID).Scan(&missing, &corrupt, &inaccessible); err != nil {
		return checks, err
	}
	if missing+corrupt+inaccessible > 0 {
		checks = append(checks, mail.Check{Name: prefix + "sources", Status: "warn", Detail: fmt.Sprintf(
			"Last verification found %d missing, %d corrupt and %d inaccessible raw objects. Check the backup manifest and restore verified originals before rebuilding the index.",
			missing, corrupt, inaccessible)})
	}
	var pending int
	if err := store.database.QueryRowContext(ctx, `SELECT count(*) FROM mirror_effects
WHERE account_id = ? AND (phase <> 'settled' OR certainty IN ('partial', 'unknown'))`, profile.ID).Scan(&pending); err != nil {
		return checks, err
	}
	if pending != 0 {
		checks = append(checks, mail.Check{Name: prefix + "pending_effects", Status: "warn",
			Detail: fmt.Sprintf("%d mailbox operations need observation or local projection. Review the operation evidence before acting.", pending)})
	}
	return checks, nil
}
