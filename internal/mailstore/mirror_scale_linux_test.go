//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

// mirrorScaleMessages is the corpus size of BenchmarkLinuxMirrorScale. It is
// small by default so the gate only compiles and smoke-runs the benchmark;
// measurements set MAILCLI_BENCH_MIRROR_MESSAGES (for example 50000).
func mirrorScaleMessages(b *testing.B) int {
	b.Helper()
	value := os.Getenv("MAILCLI_BENCH_MIRROR_MESSAGES")
	if value == "" {
		return 512
	}
	count, err := strconv.Atoi(value)
	if err != nil || count < 64 || count > 1_000_000 {
		b.Fatalf("MAILCLI_BENCH_MIRROR_MESSAGES = %q, want 64 to 1000000", value)
	}
	return count
}

// mirrorScaleBody is a deterministic plain-text body of about 2.5 KiB. One
// message in 16 carries each marker term, so present terms are rare enough
// for the scan to read many candidates before a page is full.
func mirrorScaleBody(index int) string {
	words := [...]string{"ordinary", "project", "meeting", "invoice", "schedule", "report", "delivery",
		"review", "budget", "contract", "customer", "support", "release", "travel", "office", "update"}
	var body strings.Builder
	for word := range 320 {
		body.WriteString(words[(index*7+word*3)%len(words)])
		if word%16 == 15 {
			body.WriteString("\r\n")
		} else {
			body.WriteByte(' ')
		}
	}
	switch index % 16 {
	case 0:
		body.WriteString("needle")
	case 1:
		body.WriteString("grüße")
	case 2:
		body.WriteString("zx")
	}
	// Rare terms of at least three and of two characters: fewer hits than
	// one page at 50,000 messages.
	if index%4096 == 5 {
		body.WriteString(" rarity")
	}
	if index%4096 == 9 {
		body.WriteString(" qy")
	}
	body.WriteString("\r\n")
	return body.String()
}

// BenchmarkLinuxMirrorScale measures search on a large mirror, with and
// without a usable FTS term, and reports the mirror's storage by component.
func BenchmarkLinuxMirrorScale(b *testing.B) {
	messages := mirrorScaleMessages(b)
	store, reader, profile := seedLinuxReadStore(b)
	ctx := b.Context()
	var rawBytes int64
	// A second, smaller mailbox makes a search over the account span two
	// mailboxes, and a second account of that size makes an unscoped search
	// span two accounts; their messages interleave with INBOX by date.
	archived := max(64, messages/25)
	paths, err := statepaths.Default()
	if err != nil {
		b.Fatal(err)
	}
	other := profile
	other.ID, other.Revision = mirrorFixtureAccountB, 0
	endpoint := *profile.IMAP
	endpoint.CredentialID = "test-profile-credential-b"
	other.IMAP = &endpoint
	if other, err = accounts.NewStore(paths).UpsertWithRetirement(ctx, other, 0, nil); err != nil {
		b.Fatal(err)
	}
	otherCatalog, err := buildMirrorCatalog([]transport.MailboxInfo{{WireName: "INBOX", DisplayPath: []string{"INBOX"}}}, other.MailboxPolicy)
	if err != nil {
		b.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, other, otherCatalog, 100); err != nil {
		b.Fatal(err)
	}
	for _, mailbox := range []struct {
		account  string
		name     string
		validity uint32
		count    int
		offset   int
	}{{profile.ID, "INBOX", 71, messages, 0}, {profile.ID, "Private Drafts", 72, archived, messages},
		{other.ID, "INBOX", 73, archived, messages + archived}} {
		box := mirrorFixtureMailbox(b, store, mailbox.account, mailbox.name, mailbox.validity)
		headers := make([]LinuxMirrorHeader, 0, LinuxMirrorInventoryBatch)
		sources := make([][]byte, 0, LinuxMirrorInventoryBatch)
		flush := func(last bool) {
			if err := store.CommitInventory(ctx, box, headers, &LinuxMirrorInventory{Complete: last}); err != nil {
				b.Fatal(err)
			}
			for index, raw := range sources {
				if _, err := store.CommitSource(ctx, mirrorFixtureKey(box, headers[index].UID), box.Revision,
					bytes.NewReader(raw), int64(len(raw)), 0); err != nil {
					b.Fatal(err)
				}
			}
			headers, sources = headers[:0], sources[:0]
		}
		for uid := range mailbox.count {
			index := mailbox.offset + uid
			date := int64(1_700_000_000 + uid*messages/mailbox.count)
			message := searchCorpusMessage{subject: fmt.Sprintf("scale-%07d", index), received: &date,
				content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" + mirrorScaleBody(index)}
			raw := []byte(searchCorpusRFC(message))
			end := bytes.Index(raw, []byte("\r\n\r\n"))
			headers = append(headers, LinuxMirrorHeader{UID: uint32(uid + 1), InternalDate: message.received,
				Headers: raw[:end+4], MessageID: "<" + message.subject + "@example.invalid>"})
			sources = append(sources, raw)
			rawBytes += int64(len(raw))
			if len(headers) == cap(headers) {
				flush(false)
			}
		}
		flush(true)
	}
	// Each refresh indexes a bounded number of documents. A rebuild starts a
	// new generation for every account, so only the first refresh asks for it.
	rebuild := true
	indexStarted := time.Now()
	for _, account := range []struct {
		profile accounts.Account
		count   int
	}{{profile, messages + archived}, {other, archived}} {
		indexed := 0
		for ; indexed < account.count; rebuild = false {
			count, _, err := store.RefreshSearchIndex(ctx, paths, account.profile, rebuild)
			if err != nil || count == 0 {
				b.Fatalf("indexed=%d of %d, last refresh=%d error=%v", indexed, account.count, count, err)
			}
			indexed += count
		}
	}
	indexDuration := time.Since(indexStarted)
	if _, err := store.database.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	// A parent benchmark's log is not printed once it has subbenchmarks.
	b.Run(fmt.Sprintf("storage-%d", messages), func(b *testing.B) {
		for b.Loop() {
		}
		reportMirrorScaleStorage(b, store, rawBytes)
		var pairs int
		if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_pairs").Scan(&pairs); err != nil {
			b.Fatal(err)
		}
		b.Logf("refresh_search_index=%s documents=%d search_pairs=%d", indexDuration, messages+2*archived, pairs)
	})
	// Five rounds over one seeded mirror give five samples per query without
	// seeding again; run with -benchtime 1x for single-search samples.
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		b.Fatal(err)
	}
	for round := range 5 {
		mirrorScaleSearches(b, reader, mirrorScaleCases(accountRef), fmt.Sprint(messages), round)
	}
	// Memberships without a current index document stay candidates: 64
	// unindexed messages, one indexer batch, are added to INBOX.
	inbox, err := store.Mailbox(ctx, profile.ID, "INBOX")
	if err != nil {
		b.Fatal(err)
	}
	headers := make([]LinuxMirrorHeader, 0, 64)
	sources := make([][]byte, 0, 64)
	for uid := messages + 1; uid <= messages+64; uid++ {
		date := int64(1_700_000_000 + messages + uid)
		message := searchCorpusMessage{subject: fmt.Sprintf("scale-unindexed-%07d", uid), received: &date,
			content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" + mirrorScaleBody(uid)}
		raw := []byte(searchCorpusRFC(message))
		end := bytes.Index(raw, []byte("\r\n\r\n"))
		headers = append(headers, LinuxMirrorHeader{UID: uint32(uid), InternalDate: message.received,
			Headers: raw[:end+4], MessageID: "<" + message.subject + "@example.invalid>"})
		sources = append(sources, raw)
	}
	if err := store.CommitInventory(ctx, inbox, headers, &LinuxMirrorInventory{Complete: true}); err != nil {
		b.Fatal(err)
	}
	for index, raw := range sources {
		if _, err := store.CommitSource(ctx, mirrorFixtureKey(inbox, headers[index].UID), inbox.Revision,
			bytes.NewReader(raw), int64(len(raw)), 0); err != nil {
			b.Fatal(err)
		}
	}
	var unindexed []mirrorScaleCase
	for _, test := range mirrorScaleCases(accountRef) {
		if strings.Contains(test.name, "rare") || strings.Contains(test.name, "absent") {
			unindexed = append(unindexed, test)
		}
	}
	for round := range 5 {
		mirrorScaleSearches(b, reader, unindexed, fmt.Sprintf("%d-64-unindexed", messages), round)
	}
}

type mirrorScaleCase struct{ name, account, mailbox, text string }

// mirrorScaleCases binds the cases of one account to accountRef, so a second
// account changes only the unscoped all-accounts cases.
func mirrorScaleCases(accountRef string) []mirrorScaleCase {
	return []mirrorScaleCase{
		{"ascii-fts", accountRef, "inbox", "needle"},
		{"non-ascii-present", accountRef, "inbox", "grüße"},
		{"non-ascii-absent", accountRef, "inbox", "ñandú"},
		{"two-character", accountRef, "inbox", "zx"},
		{"two-character-absent", accountRef, "inbox", "qj"},
		{"two-character-rare", accountRef, "inbox", "qy"},
		{"rare-fts", accountRef, "inbox", "rarity"},
		{"absent-fts", accountRef, "inbox", "quokka"},
		{"all-mailboxes-ascii-fts", accountRef, "", "needle"},
		{"all-mailboxes-non-ascii-absent", accountRef, "", "ñandú"},
		{"all-mailboxes-two-character", accountRef, "", "zx"},
		{"all-mailboxes-rare-fts", accountRef, "", "rarity"},
		{"all-mailboxes-absent-fts", accountRef, "", "quokka"},
		{"all-accounts-ascii-fts", "", "", "needle"},
		{"all-accounts-rare-fts", "", "", "rarity"},
		{"all-accounts-absent-fts", "", "", "quokka"},
	}
}

func mirrorScaleSearches(b *testing.B, reader *LinuxReadGateway, cases []mirrorScaleCase, scale string, round int) {
	ctx := b.Context()
	for _, test := range cases {
		b.Run(fmt.Sprintf("%s-%s-round%d", test.name, scale, round), func(b *testing.B) {
			prepared, err := mail.PrepareQuery(mail.Query{AccountRef: test.account, MailboxRef: test.mailbox, Text: test.text, Limit: 20})
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			var page mail.SearchPage
			for b.Loop() {
				if page, err = reader.SearchMessages(ctx, prepared); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(page.Messages)), "results")
			b.ReportMetric(float64(page.Coverage.ScannedMessages), "scanned_messages")
			b.Logf("%s: backend=%s results=%d scanned=%d complete=%t", test.name, page.Coverage.Backend,
				len(page.Messages), page.Coverage.ScannedMessages, page.Coverage.SourcesComplete)
		})
	}
}

// BenchmarkLinuxMirrorScaleMetadata measures header and flag filters that
// match nothing, so each scans every row, and the unread totals of the
// mailbox list, on an inventory without sources.
func BenchmarkLinuxMirrorScaleMetadata(b *testing.B) {
	messages := mirrorScaleMessages(b)
	store, reader, profile := seedLinuxReadStore(b)
	box := mirrorFixtureMailbox(b, store, profile.ID, "INBOX", 71)
	headers := make([]LinuxMirrorHeader, 0, LinuxMirrorInventoryBatch)
	started := time.Now()
	for index := range messages {
		date := int64(1_700_000_000 + index)
		header := LinuxMirrorHeader{UID: uint32(index + 1), InternalDate: &date, MessageID: fmt.Sprintf("<scale-%07d@example.invalid>", index),
			Headers: fmt.Appendf(nil, "From: Sender %d <sender%d@example.org>\r\nTo: Reader <reader@example.invalid>\r\nSubject: scale-%07d\r\n\r\n",
				index%100, index%100, index)}
		switch index % 3 {
		case 0:
			header.Flags = []string{`\Seen`}
		case 1:
			header.Flags = []string{`\Flagged`, "$Label"}
		}
		headers = append(headers, header)
		if len(headers) == cap(headers) || index == messages-1 {
			if err := store.CommitInventory(b.Context(), box, headers, &LinuxMirrorInventory{Complete: index == messages-1}); err != nil {
				b.Fatal(err)
			}
			headers = headers[:0]
		}
	}
	inventory := time.Since(started)
	b.Run(fmt.Sprintf("inventory-%d", messages), func(b *testing.B) {
		for b.Loop() {
		}
		b.ReportMetric(inventory.Seconds(), "inventory_s")
	})
	yes := true
	for round := range 5 {
		for _, test := range []struct {
			name  string
			query mail.Query
		}{
			{"sender-absent", mail.Query{Sender: "nobody"}},
			{"subject-absent", mail.Query{Subject: "scale-x"}},
			{"read-and-flagged", mail.Query{Read: &yes, Flagged: &yes}},
		} {
			b.Run(fmt.Sprintf("%s-%d-round%d", test.name, messages, round), func(b *testing.B) {
				prepared, err := mail.PrepareQuery(test.query)
				if err != nil {
					b.Fatal(err)
				}
				for b.Loop() {
					page, err := reader.SearchMessages(b.Context(), prepared)
					if err != nil || len(page.Messages) != 0 {
						b.Fatalf("%d results, %v", len(page.Messages), err)
					}
				}
			})
		}
		b.Run(fmt.Sprintf("unread-totals-%d-round%d", messages, round), func(b *testing.B) {
			catalog := []mirrorCatalogEntry{{ServerName: "INBOX", Selectable: true, Selected: true}}
			for b.Loop() {
				totals, err := store.mailboxTotalsForCatalog(b.Context(), profile.ID, catalog)
				if err != nil || totals["INBOX"].unread != messages-(messages+2)/3 {
					b.Fatalf("totals %+v, %v", totals, err)
				}
			}
		})
	}
	// A flag verification window writes every message's flags; most keep
	// their value, a changed one renews only its flag bits.
	flags := func(index int, changed bool) []string {
		var value []string
		switch index % 3 {
		case 0:
			value = []string{`\Seen`}
		case 1:
			value = []string{`\Flagged`, "$Label"}
		default:
			value = []string{}
		}
		if changed {
			value = append(value, `\Answered`)
		}
		return value
	}
	writeFlags := func(b *testing.B, changed bool) {
		transaction, err := store.database.BeginTx(b.Context(), nil)
		if err != nil {
			b.Fatal(err)
		}
		for index := range messages {
			if current, err := updateMirrorMembershipFlags(b.Context(), transaction, box, uint32(index+1), flags(index, changed)); err != nil || !current {
				b.Fatal(errors.Join(err, transaction.Rollback()))
			}
		}
		if err := transaction.Commit(); err != nil {
			b.Fatal(err)
		}
	}
	for round := range 5 {
		for _, changed := range []bool{false, true} {
			name := "flag-window-unchanged"
			if changed {
				name = "flag-window-changed"
			}
			// The changed case alternates between both values, so every
			// iteration changes every row.
			altered := false
			b.Run(fmt.Sprintf("%s-%d-round%d", name, messages, round), func(b *testing.B) {
				for b.Loop() {
					altered = changed && !altered
					writeFlags(b, altered)
				}
			})
			if altered {
				writeFlags(b, false)
			}
		}
	}
}

// reportMirrorScaleStorage logs the mirror's bytes: source files beside the
// database, the database file, and per table through dbstat when the SQLite
// build has it (tag sqlite_dbstat).
func reportMirrorScaleStorage(b *testing.B, store *LinuxMirror, rawBytes int64) {
	b.Helper()
	var databasePath string
	if err := store.database.QueryRowContext(b.Context(), "SELECT file FROM pragma_database_list WHERE name='main'").Scan(&databasePath); err != nil {
		b.Fatal(err)
	}
	var databaseBytes, sourceBytes int64
	for _, root := range []string{os.Getenv("XDG_DATA_HOME"), os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_CACHE_HOME")} {
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if strings.HasPrefix(path, databasePath) {
				databaseBytes += info.Size()
			} else {
				sourceBytes += info.Size()
			}
			return nil
		}); err != nil && !os.IsNotExist(err) {
			b.Fatal(err)
		}
	}
	b.Logf("storage: raw_mail=%d source_files=%d database=%d total=%d ratio=%.2f", rawBytes, sourceBytes,
		databaseBytes, sourceBytes+databaseBytes, float64(sourceBytes+databaseBytes)/float64(rawBytes))
	rows, err := store.database.QueryContext(b.Context(), "SELECT name, sum(pgsize) FROM dbstat GROUP BY name ORDER BY 2 DESC")
	if err != nil {
		b.Logf("dbstat unavailable: %v", err)
		return
	}
	defer func() {
		if err := rows.Close(); err != nil {
			b.Error(err)
		}
	}()
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			b.Fatal(err)
		}
		b.Logf("table %s: %d", name, size)
	}
	if err := rows.Err(); err != nil {
		b.Fatal(err)
	}
}
