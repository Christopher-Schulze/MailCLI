//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bytes"
	"database/sql"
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
	if index%4096 == 11 {
		body.WriteString(" ŧ")
	}
	// The hit series of the hit-driven start: about 128, 256, 512, 1,024 and
	// 2,048 hits at 50,000 messages, and a term rare in INBOX that the
	// second account holds in every message (mirrorScaleElsewhere).
	for _, marker := range mirrorScaleHitSeries {
		if index%marker.every == marker.residue {
			body.WriteString(" " + marker.term)
		}
	}
	if index%4096 == 13 {
		body.WriteString(" " + mirrorScaleElsewhere)
	}
	body.WriteString("\r\n")
	return body.String()
}

// mirrorScaleHitSeries places terms of growing hit counts, one message in
// every; mirrorScaleElsewhere is rare in INBOX and frequent in the second
// account.
var mirrorScaleHitSeries = []struct {
	term           string
	every, residue int
}{{"zebrafin", 390, 7}, {"yakmilk", 195, 11}, {"walrusk", 98, 13}, {"vicunax", 49, 17}, {"tapirox", 24, 19}}

const mirrorScaleElsewhere = "okapix"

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
			content := "Content-Type: text/plain; charset=utf-8\r\n\r\n" + mirrorScaleBody(index)
			if mailbox.account == other.ID {
				content += mirrorScaleElsewhere + "\r\n"
			}
			message := searchCorpusMessage{subject: fmt.Sprintf("scale-%07d", index), received: &date, content: content}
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
		var untailed int
		if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_documents WHERE tail IS NULL").Scan(&untailed); err != nil {
			b.Fatal(err)
		}
		b.Logf("refresh_search_index=%s documents=%d without_tail=%d", indexDuration, messages+2*archived, untailed)
		for _, term := range append(mirrorScaleSeriesTerms(), "needle", "rarity") {
			var hits int
			if err := store.database.QueryRowContext(ctx, "SELECT count(*) FROM mirror_search_fts WHERE mirror_search_fts MATCH ?",
				`"`+term+`"`).Scan(&hits); err != nil {
				b.Fatal(err)
			}
			b.Logf("fts_hits %s=%d", term, hits)
		}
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
	inbox, err := store.Mailbox(ctx, profile.ID, "INBOX")
	if err != nil {
		b.Fatal(err)
	}
	// The limit series runs every term of the hit series, the rare terms and
	// the frequent one once through the date walk (limits zero) and once
	// from the index hits (limits unbounded), and the frequent term at
	// growing hit limits, so both paths are measured on one seeded mirror.
	series := []mirrorScaleCase{{"rare-fts", accountRef, "inbox", "rarity"}, {"rare-in-scope", accountRef, "inbox", mirrorScaleElsewhere},
		{"ascii-fts", accountRef, "inbox", "needle"}}
	for _, term := range mirrorScaleSeriesTerms() {
		series = append(series, mirrorScaleCase{"series-" + term, accountRef, "inbox", term})
	}
	unbounded := 1 << 30
	for round := range 5 {
		mirrorScaleSearches(b, reader, series, fmt.Sprintf("%d-default", messages), round)
		mirrorScaleLimitSearches(b, reader, series, fmt.Sprintf("%d-walk", messages), round, 0, 0)
		mirrorScaleLimitSearches(b, reader, series, fmt.Sprintf("%d-hits", messages), round, unbounded, unbounded)
		for _, limit := range []int{128, 256, 512, 1024, 2048, 4096} {
			mirrorScaleLimitSearches(b, reader, series[2:3], fmt.Sprintf("%d-hit-limit-%d", messages, limit), round, limit, mirrorSearchStaleLimit)
		}
		mirrorScaleHitStartChecks(b, store, inbox, profile.ID, fmt.Sprint(messages), round)
	}
	// Memberships without a current index document stay candidates: 64,
	// then 1,000 and 5,000 unindexed messages are added to INBOX. The rare
	// and absent cases run at the default limits, and the stale series once
	// through each path.
	var unindexed []mirrorScaleCase
	for _, test := range mirrorScaleCases(accountRef) {
		if strings.Contains(test.name, "rare") || strings.Contains(test.name, "absent") {
			unindexed = append(unindexed, test)
		}
	}
	stale := []mirrorScaleCase{{"rare-fts", accountRef, "inbox", "rarity"}, {"absent-fts", accountRef, "inbox", "quokka"},
		{"series-yakmilk", accountRef, "inbox", "yakmilk"}, {"series-vicunax", accountRef, "inbox", "vicunax"}}
	added := 0
	for _, total := range []int{64, 1000, 5000} {
		mirrorScaleAddUnindexed(b, store, inbox, messages, added, total)
		added = total
		for round := range 5 {
			mirrorScaleSearches(b, reader, unindexed, fmt.Sprintf("%d-%d-unindexed", messages, total), round)
			mirrorScaleLimitSearches(b, reader, stale, fmt.Sprintf("%d-%d-unindexed-walk", messages, total), round, 0, 0)
			mirrorScaleLimitSearches(b, reader, stale, fmt.Sprintf("%d-%d-unindexed-hits", messages, total), round, unbounded, unbounded)
			mirrorScaleHitStartChecks(b, store, inbox, profile.ID, fmt.Sprintf("%d-%d-unindexed", messages, total), round)
		}
	}
}

func mirrorScaleSeriesTerms() []string {
	terms := make([]string, 0, len(mirrorScaleHitSeries)+1)
	for _, marker := range mirrorScaleHitSeries {
		terms = append(terms, marker.term)
	}
	return append(terms, mirrorScaleElsewhere)
}

// mirrorScaleAddUnindexed adds INBOX messages without an index document
// until the mailbox holds total of them beyond its first messages.
func mirrorScaleAddUnindexed(b *testing.B, store *LinuxMirror, inbox LinuxMirrorMailbox, messages, from, total int) {
	ctx := b.Context()
	for start := from; start < total; start += LinuxMirrorInventoryBatch {
		headers := make([]LinuxMirrorHeader, 0, LinuxMirrorInventoryBatch)
		sources := make([][]byte, 0, LinuxMirrorInventoryBatch)
		for uid := messages + start + 1; uid <= messages+min(total, start+LinuxMirrorInventoryBatch); uid++ {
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
	}
}

// mirrorScaleLimitSearches runs cases with the gateway's hit-start limits
// set to hitLimit and staleLimit and restores the defaults afterwards.
func mirrorScaleLimitSearches(b *testing.B, reader *LinuxReadGateway, cases []mirrorScaleCase, scale string, round, hitLimit, staleLimit int) {
	reader.searchHitLimit, reader.searchStaleLimit = hitLimit, staleLimit
	defer func() { reader.searchHitLimit, reader.searchStaleLimit = mirrorSearchHitLimit, mirrorSearchStaleLimit }()
	mirrorScaleSearches(b, reader, cases, scale, round)
}

// mirrorScaleHitStartChecks measures the checks that decide the hit-driven
// start of a rare term in INBOX at the default limits.
func mirrorScaleHitStartChecks(b *testing.B, store *LinuxMirror, inbox LinuxMirrorMailbox, account, scale string, round int) {
	b.Run(fmt.Sprintf("hit-start-checks-%s-round%d", scale, round), func(b *testing.B) {
		var start bool
		for b.Loop() {
			transaction, err := store.database.BeginTx(b.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				b.Fatal(err)
			}
			var generation int64
			err = transaction.QueryRowContext(b.Context(), "SELECT index_generation FROM mirror_identity").Scan(&generation)
			if err == nil {
				start, _, err = mirrorSearchHitStart(b.Context(), transaction, mirrorSearchHits{boxes: fmt.Sprintf("[%d]", inbox.ID),
					accounts: fmt.Sprintf("[%q]", account), generation: generation, documents: mirrorSearchFTSDocuments, documentArgs: []any{`"rarity"`}},
					mirrorSearchHitLimit, mirrorSearchStaleLimit)
			}
			if err := errors.Join(err, transaction.Rollback()); err != nil {
				b.Fatal(err)
			}
		}
		b.Logf("hit-start-checks: start=%t", start)
	})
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
		{"two-character-frequent", accountRef, "inbox", "re"},
		{"two-characters-frequent-and-rare", accountRef, "inbox", "re qy"},
		{"frequent-fts-and-two-character-rare", accountRef, "inbox", "ordinary qy"},
		{"frequent-fts", accountRef, "inbox", "ordinary"},
		{"one-character", accountRef, "inbox", "x"},
		{"one-character-rare", accountRef, "inbox", "ŧ"},
		{"one-character-absent", accountRef, "inbox", "ŋ"},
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

// mirrorThresholdScopes are the searched scopes of the threshold benchmark:
// three mailboxes holding sixteenths of the fixture, and the account, which
// covers every mailbox of the index.
var mirrorThresholdScopes = []struct {
	name, selector, server string
	validity               uint32
	sixteenths             int
}{{"small", "drafts", "Private Drafts", 72, 1}, {"middle", "Archive", "Archive", 73, 4},
	{"large", "inbox", "INBOX", 71, 11}, {"whole", "", "", 0, 16}}

var mirrorThresholdLevels = []int{128, 256, 512, 1024, 2048, 4096, 8192}

var mirrorThresholdDistributions = []string{"uniform", "new", "old"}

// mirrorThresholdTerm names the term of one scope, distribution and hit
// level. Every term has the same length, so none contains another.
func mirrorThresholdTerm(scope, distribution, level int) string {
	return "qz" + string([]byte{'a' + byte(scope), 'a' + byte(distribution), 'a' + byte(level)}) + "vx"
}

// mirrorThresholdTerms returns the terms of message position, counted from
// the oldest of count messages of one mailbox, for a scope whose hits in this
// mailbox are share/total of each level.
func mirrorThresholdTerms(body *strings.Builder, scope, position, count, share, total int) {
	for level, hits := range mirrorThresholdLevels {
		hits = min(hits*share/total, count)
		for distribution, name := range mirrorThresholdDistributions {
			var holds bool
			switch name {
			case "uniform":
				holds = position*hits/count != (position+1)*hits/count
			case "new":
				holds = position >= count-hits
			case "old":
				holds = position < hits
			}
			if holds {
				body.WriteString(mirrorThresholdTerm(scope, distribution, level) + " ")
			}
		}
	}
}

// mirrorThresholdShortTerms are short terms that only the oldest messages of
// INBOX hold, each repeated in every one of them; a negative count leaves out
// that many of the newest messages.
var mirrorThresholdShortTerms = []struct {
	term              string
	messages, repeats int
}{{"jk", 1, 6000}, {"jv", 2, 20_000}, {"jq", 1024, 20}, {"jw", 4096, 1}, {"jx", 8192, 4}, {"jz", -1024, 10}}

// BenchmarkLinuxMirrorHitThresholds measures where the hit-driven start and
// the date walk meet: each hit level has its own term per searched scope and
// distribution of the hits over the dates, and every term runs once through
// each path. It also measures the size count of each scope, the count of the
// hits in the scope and, for terms beyond the hit count's bound, the bounds
// of the newest messages read before the hits and of the occurrences of short
// terms read after them.
func BenchmarkLinuxMirrorHitThresholds(b *testing.B) {
	messages := mirrorScaleMessages(b)
	store, reader, profile := seedLinuxReadStore(b)
	ctx := b.Context()
	paths, err := statepaths.Default()
	if err != nil {
		b.Fatal(err)
	}
	var listed []transport.MailboxInfo
	for _, scope := range mirrorThresholdScopes[:3] {
		listed = append(listed, transport.MailboxInfo{WireName: scope.server, Delimiter: "/", DisplayPath: []string{scope.server}})
	}
	catalog, err := buildMirrorCatalog(listed, profile.MailboxPolicy)
	if err != nil {
		b.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, profile, catalog, 101); err != nil {
		b.Fatal(err)
	}
	boxes := make([]string, len(mirrorThresholdScopes))
	var ids []string
	seeded := 0
	for scope, mailbox := range mirrorThresholdScopes[:3] {
		box := mirrorFixtureMailbox(b, store, profile.ID, mailbox.server, mailbox.validity)
		boxes[scope] = fmt.Sprintf("[%d]", box.ID)
		ids = append(ids, strconv.FormatInt(box.ID, 10))
		count := messages * mailbox.sixteenths / 16
		for start := 0; start < count; start += LinuxMirrorInventoryBatch {
			var headers []LinuxMirrorHeader
			var sources [][]byte
			for position := start; position < min(count, start+LinuxMirrorInventoryBatch); position++ {
				var body strings.Builder
				body.WriteString(mirrorScaleBody(seeded))
				mirrorThresholdTerms(&body, scope, position, count, 1, 1)
				mirrorThresholdTerms(&body, 3, position, count, mailbox.sixteenths, 16)
				for _, short := range mirrorThresholdShortTerms {
					held := short.messages
					if held < 0 {
						held += count
					}
					if mailbox.server == "INBOX" && position < held {
						body.WriteString(strings.Repeat(short.term+" ", short.repeats))
					}
				}
				date := int64(1_700_000_000 + position*messages/count)
				message := searchCorpusMessage{subject: fmt.Sprintf("threshold-%07d", seeded), received: &date,
					content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" + body.String() + "\r\n"}
				raw := []byte(searchCorpusRFC(message))
				end := bytes.Index(raw, []byte("\r\n\r\n"))
				headers = append(headers, LinuxMirrorHeader{UID: uint32(position + 1), InternalDate: &date,
					Headers: raw[:end+4], MessageID: "<" + message.subject + "@example.invalid>"})
				sources = append(sources, raw)
				seeded++
			}
			if err := store.CommitInventory(ctx, box, headers, &LinuxMirrorInventory{Complete: start+len(headers) == count}); err != nil {
				b.Fatal(err)
			}
			for index, raw := range sources {
				if _, err := store.CommitSource(ctx, mirrorFixtureKey(box, headers[index].UID), box.Revision,
					bytes.NewReader(raw), int64(len(raw)), 0); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	boxes[3] = "[" + strings.Join(ids, ",") + "]"
	for indexed := 0; indexed < seeded; {
		count, _, err := store.RefreshSearchIndex(ctx, paths, profile, indexed == 0)
		if err != nil || count == 0 {
			b.Fatalf("indexed=%d of %d, last refresh=%d error=%v", indexed, seeded, count, err)
		}
		indexed += count
	}
	if _, err := store.database.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		b.Fatal(err)
	}
	count := func(b *testing.B, query string, args ...any) {
		var found int
		for b.Loop() {
			if err := store.database.QueryRowContext(b.Context(), query, args...).Scan(&found); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(found), "counted")
	}
	unbounded := 1 << 30
	for round := range 3 {
		for scope, searched := range mirrorThresholdScopes {
			for name, present := range map[string]string{"index-only": "", "present": " AND m.present = 1"} {
				b.Run(fmt.Sprintf("scope-size-%s-%s-round%d", name, searched.name, round), func(b *testing.B) {
					count(b, `SELECT count(*) FROM json_each(?) j CROSS JOIN mirror_mailboxes b ON b.id = j.value
CROSS JOIN mirror_memberships m ON m.account_id = b.account_id AND m.mailbox_id = b.id AND m.uid_validity = b.uid_validity`+present, boxes[scope])
				})
			}
			for distribution, name := range mirrorThresholdDistributions {
				for level, hits := range mirrorThresholdLevels {
					term := mirrorThresholdTerm(scope, distribution, level)
					cases := []mirrorScaleCase{{fmt.Sprintf("%s-%s-%d", searched.name, name, hits), accountRef, searched.selector, term}}
					mirrorScaleLimitSearches(b, reader, cases, "walk", round, 0, 0)
					mirrorScaleLimitSearches(b, reader, cases, "hits", round, unbounded, unbounded)
					mirrorScaleSearches(b, reader, cases, "default", round)
					b.Run(fmt.Sprintf("scoped-hits-%s-%s-%d-round%d", searched.name, name, hits, round), func(b *testing.B) {
						count(b, mirrorSearchScopedHitsSQL(mirrorSearchFTSDocuments), `"`+term+`"`, unbounded, boxes[scope], unbounded)
					})
				}
			}
		}
		for _, bound := range []struct{ messages, bytes int }{{0, 0}, {64, 1 << 20}, {256, 1 << 18}, {256, 1 << 20}, {1024, 1 << 20}, {1024, 1 << 22}} {
			mode := fmt.Sprintf("newest-%d-%dKiB", bound.messages, bound.bytes>>10)
			reader.searchNewestMessages, reader.searchNewestBytes = bound.messages, bound.bytes
			for scope, searched := range mirrorThresholdScopes[2:] {
				cases := []mirrorScaleCase{{searched.name + "-every", accountRef, searched.selector, "ordinary"},
					{searched.name + "-every-and-rare-short", accountRef, searched.selector, "ordinary qy"}}
				for distribution, name := range mirrorThresholdDistributions {
					for level, hits := range mirrorThresholdLevels {
						if hits >= mirrorSearchHitReadLimit(mirrorSearchHitLimit) {
							cases = append(cases, mirrorScaleCase{fmt.Sprintf("%s-%s-%d", searched.name, name, hits), accountRef, searched.selector,
								mirrorThresholdTerm(scope+2, distribution, level)})
						}
					}
				}
				mirrorScaleSearches(b, reader, cases, mode, round)
			}
		}
		reader.searchNewestMessages, reader.searchNewestBytes = mirrorSearchNewestMessages, mirrorSearchNewestBytes
		cases := []mirrorScaleCase{{"re", accountRef, "inbox", "re"}, {"re-jk", accountRef, "inbox", "re jk"}}
		for _, short := range mirrorThresholdShortTerms {
			cases = append(cases, mirrorScaleCase{short.term, accountRef, "inbox", short.term},
				mirrorScaleCase{"ordinary-" + short.term, accountRef, "inbox", "ordinary " + short.term})
		}
		for _, limit := range []int{0, 10_000, mirrorSearchShortSharedLimit, 200_000} {
			reader.searchShortSharedLimit = limit
			mirrorScaleSearches(b, reader, cases, fmt.Sprintf("short-%d", limit), round)
		}
		reader.searchShortSharedLimit = mirrorSearchShortSharedLimit
	}
}

// mirrorShortTermSeries are the terms of BenchmarkLinuxMirrorShortTerms: a
// mailbox holds each in one message of every, among its oldest messages or,
// when negative, its newest ones; 0 spans the mailbox.
var mirrorShortTermSeries = []struct {
	mailbox, term          string
	every, repeats, within int
}{{"INBOX", "jb", 20, 10, 0}, {"INBOX", "jc", 20, 40, 0}, {"INBOX", "jd", 40, 80, 0}, {"INBOX", "jf", 4, 8, 0}, {"INBOX", "jg", 2, 4, 0},
	{"INBOX", "jh", 1, 1, 0}, {"INBOX", "jk", 1, 3000, 1}, {"INBOX", "jl", 1, 300, -14}, {"INBOX", "jm", 23, 10, 0},
	{"INBOX", "jn", 10, 1, 0}, {"INBOX", "jp", 1, 50, 1}, {"INBOX", "mediumterm", 14, 1, 0},
	{"Archive", "vb", 20, 40, 0}, {"Archive", "vc", 10, 20, 0}, {"Archive", "vd", 5, 10, 0}}

// BenchmarkLinuxMirrorShortTerms measures searches for short terms that
// spread evenly over the dates, that only the oldest or the newest messages
// hold, and for several terms in both orders, at different page sizes, in
// INBOX with messages of about 2.6 KB and in Archive with a tenth as many of
// about 20 KB. The mode "walk" never narrows after the newest messages.
func BenchmarkLinuxMirrorShortTerms(b *testing.B) {
	messages := mirrorScaleMessages(b)
	store, reader, profile := seedLinuxReadStore(b)
	ctx := b.Context()
	paths, err := statepaths.Default()
	if err != nil {
		b.Fatal(err)
	}
	var listed []transport.MailboxInfo
	for _, name := range []string{"INBOX", "Archive"} {
		listed = append(listed, transport.MailboxInfo{WireName: name, Delimiter: "/", DisplayPath: []string{name}})
	}
	catalog, err := buildMirrorCatalog(listed, profile.MailboxPolicy)
	if err != nil {
		b.Fatal(err)
	}
	if err := store.writeMirrorCatalog(ctx, profile, catalog, 101); err != nil {
		b.Fatal(err)
	}
	seeded := 0
	for _, mailbox := range []struct {
		name          string
		validity      uint32
		count, bodies int
	}{{"INBOX", 71, messages, 1}, {"Archive", 73, messages / 10, 8}} {
		box := mirrorFixtureMailbox(b, store, profile.ID, mailbox.name, mailbox.validity)
		for start := 0; start < mailbox.count; start += LinuxMirrorInventoryBatch {
			var headers []LinuxMirrorHeader
			var sources [][]byte
			for position := start; position < min(mailbox.count, start+LinuxMirrorInventoryBatch); position++ {
				var body strings.Builder
				for part := range mailbox.bodies {
					body.WriteString(mirrorScaleBody(seeded + part))
				}
				for _, series := range mirrorShortTermSeries {
					within := series.within == 0 || series.within > 0 && position < series.within || series.within < 0 && position >= mailbox.count+series.within
					if series.mailbox == mailbox.name && within && position%series.every == 0 {
						body.WriteString(strings.Repeat(series.term+" ", series.repeats))
					}
				}
				date := int64(1_700_000_000 + position)
				message := searchCorpusMessage{subject: fmt.Sprintf("short-%07d", seeded), received: &date,
					content: "Content-Type: text/plain; charset=utf-8\r\n\r\n" + body.String() + "\r\n"}
				raw := []byte(searchCorpusRFC(message))
				end := bytes.Index(raw, []byte("\r\n\r\n"))
				headers = append(headers, LinuxMirrorHeader{UID: uint32(position + 1), InternalDate: &date,
					Headers: raw[:end+4], MessageID: "<" + message.subject + "@example.invalid>"})
				sources = append(sources, raw)
				seeded++
			}
			if err := store.CommitInventory(ctx, box, headers, &LinuxMirrorInventory{Complete: start+len(headers) == mailbox.count}); err != nil {
				b.Fatal(err)
			}
			for index, raw := range sources {
				if _, err := store.CommitSource(ctx, mirrorFixtureKey(box, headers[index].UID), box.Revision,
					bytes.NewReader(raw), int64(len(raw)), 0); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	for indexed := 0; indexed < seeded; {
		count, _, err := store.RefreshSearchIndex(ctx, paths, profile, indexed == 0)
		if err != nil || count == 0 {
			b.Fatalf("indexed=%d of %d, last refresh=%d error=%v", indexed, seeded, count, err)
		}
		indexed += count
	}
	if _, err := store.database.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		b.Fatal(err)
	}
	accountRef, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		b.Fatal(err)
	}
	for round := range 3 {
		for _, test := range []struct {
			mailbox, text string
			limits        []int
		}{{"inbox", "jb", []int{20, 100, 200}}, {"inbox", "jc", []int{20, 100}}, {"inbox", "jd", []int{20, 100}}, {"inbox", "jf", []int{100, 200}},
			{"inbox", "jg", []int{20, 200}}, {"inbox", "jh", []int{20}}, {"inbox", "jk", []int{20}}, {"inbox", "jl", []int{20}},
			{"inbox", "jh jk", []int{20}}, {"inbox", "jk jh", []int{20}}, {"inbox", "jh jb", []int{20}}, {"inbox", "jb jm", []int{20}},
			{"inbox", "jn jp", []int{20}}, {"inbox", "jp jn", []int{20}}, {"inbox", "mediumterm jp", []int{20}}, {"inbox", "mediumterm re", []int{20}},
			{"inbox", "mediumterm jn", []int{20}}, {"inbox", "ordinary jb", []int{20}}, {"inbox", "ordinary jk", []int{20}}, {"inbox", "ordinary", []int{20, 100}},
			{"Archive", "vb", []int{10, 20}}, {"Archive", "vc", []int{20, 40}}, {"Archive", "vd", []int{20, 40, 80}}} {
			for _, limit := range test.limits {
				prepared, err := mail.PrepareQuery(mail.Query{AccountRef: accountRef, MailboxRef: test.mailbox, Text: test.text, Limit: limit})
				if err != nil {
					b.Fatal(err)
				}
				for mode, bound := range map[string]int{"walk": 0, "default": mirrorSearchShortSharedLimit} {
					b.Run(fmt.Sprintf("%s-page%d-%s-round%d", strings.ReplaceAll(test.text, " ", "-"), limit, mode, round), func(b *testing.B) {
						reader.searchShortSharedLimit = bound
						var page mail.SearchPage
						for b.Loop() {
							if page, err = reader.SearchMessages(ctx, prepared); err != nil {
								b.Fatal(err)
							}
						}
						b.ReportMetric(float64(len(page.Messages)), "results")
						b.ReportMetric(float64(page.Coverage.CandidateMessages), "candidates")
					})
				}
			}
		}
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
