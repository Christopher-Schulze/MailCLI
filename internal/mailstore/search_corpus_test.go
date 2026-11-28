package mailstore

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"mailcli/internal/mail"
)

type searchCorpusMessage struct {
	subject  string
	received *int64
	read     bool
	flagged  bool
	content  string
}

func searchCorpus() []searchCorpusMessage {
	old, epoch, recent := int64(-20), int64(0), int64(20)
	return []searchCorpusMessage{
		{"Alpha", &epoch, true, false, "Content-Type: text/plain; charset=utf-8\r\n\r\nFoobar Cafe\u0301 İSTANBUL Straße qz 109938\r\n"},
		{"Bravo", &recent, false, true, "Content-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n<html><body><p>caf=E9 foobar</p><script>hiddenapple</script><p>quote &quot; exact</p></body></html>\r\n"},
		{"Charlie", nil, true, true, "Content-Type: multipart/mixed; boundary=fixture-boundary\r\n\r\n--fixture-boundary\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nFoobar text\r\n--fixture-boundary\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=invoice.csv\r\nContent-Transfer-Encoding: base64\r\n\r\nc2VjcmV0YmluYXJ5\r\n--fixture-boundary--\r\n"},
		{"Delta", &old, false, false, "Content-Type: text/plain; charset=utf-8\r\n\r\nDeliberately ordinary text. Percent%_ marker.\r\n"},
	}
}

func searchCorpusRFC(message searchCorpusMessage) string {
	return "From: Alice <alice@example.invalid>\r\nTo: Christopher <christopher@example.invalid>\r\nSubject: " + message.subject +
		"\r\nMessage-ID: <" + message.subject + "@example.invalid>\r\nMIME-Version: 1.0\r\n" + message.content
}

func newSearchCorpusEnvelopeStore(t *testing.T) *Store {
	t.Helper()
	root := t.TempDir()
	version := filepath.Join(root, "V10")
	if err := os.MkdirAll(filepath.Join(version, "MailData"), 0o700); err != nil {
		t.Fatal(err)
	}
	writer := openTestWriter(t, filepath.Join(version, "MailData", envelopeIndexName))
	createTestSchema(t, writer, "")
	mailbox := "imap://" + testAccountID + "/INBOX"
	if _, err := writer.Exec(`INSERT INTO mailboxes(ROWID,url,total_count,unread_count,deleted_count,source) VALUES (1,?,4,2,0,1);
INSERT INTO addresses(ROWID,address,comment) VALUES (1,'alice@example.invalid','Alice'),(2,'christopher@example.invalid','Christopher');
INSERT INTO summaries(ROWID,summary) VALUES (1,'');`, mailbox); err != nil {
		t.Fatal(err)
	}
	sourceStore := &Store{versionRoot: version, storeUUID: testAccountID}
	for index, message := range searchCorpus() {
		id := int64(index + 100)
		if _, err := writer.Exec(`INSERT INTO subjects(ROWID,subject) VALUES (?,?);`, id, message.subject); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Exec(`INSERT INTO messages(ROWID,message_id,global_message_id,sender,subject,summary,date_sent,date_received,mailbox,flags,read,flagged,deleted,size,conversation_id,type,display_date,flag_color)
VALUES (?,?,?,1,?,1,10,?,1,0,?,?,0,100,0,0,10,0)`, id, id+1000, id+2000, id, message.received, message.read, message.flagged); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Exec(`INSERT INTO recipients(message,address,type,position) VALUES (?,2,0,0)`, id); err != nil {
			t.Fatal(err)
		}
		writeFixtureEMLX(t, sourceStore, id, mailbox, []byte(searchCorpusRFC(message)))
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := Open(t.Context(), Config{MailRoot: root, ActiveAccountURLs: []string{"imap://" + testAccountID + "/"}})
	if err != nil {
		t.Fatal(err)
	}
	closeTestResource(t, store, "search corpus envelope store")
	return store
}

func runCanonicalSearchCorpus(t *testing.T, searcher mail.Searcher) {
	t.Helper()
	yes, no := true, false
	for _, test := range []struct {
		name       string
		query      mail.Query
		want       []string
		candidates int
	}{
		{"one character", mail.Query{Text: "q"}, []string{"Bravo", "Alpha"}, 4},
		{"two characters", mail.Query{Text: "qz"}, []string{"Alpha"}, 4},
		{"substring", mail.Query{Text: "oob"}, []string{"Bravo", "Alpha", "Charlie"}, 4},
		{"decomposed normalized equivalence", mail.Query{Text: "CAFE\u0301 foob"}, []string{"Bravo", "Alpha"}, 4},
		{"simple lowercase maps dotted I", mail.Query{Text: "istanbul"}, []string{"Alpha"}, 4},
		{"full casefold expansion stays distinct", mail.Query{Text: "strasse"}, nil, 4},
		{"literal percent and underscore", mail.Query{Text: "%_"}, []string{"Delta"}, 4},
		{"literal quote and AND terms", mail.Query{Text: `" exact`}, []string{"Bravo"}, 4},
		{"literal FTS tokens", mail.Query{Text: `NEAR(*) OR`}, nil, 4},
		{"digit substring", mail.Query{Text: "993"}, []string{"Alpha"}, 4},
		{"sanitized HTML", mail.Query{Text: "hiddenapple"}, nil, 4},
		{"filename", mail.Query{Text: "invoice.csv"}, []string{"Charlie"}, 4},
		{"binary excluded", mail.Query{Text: "secretbinary"}, nil, 4},
		{"attachment positive", mail.Query{HasAttachment: &yes}, []string{"Charlie"}, 4},
		{"attachment negative", mail.Query{HasAttachment: &no}, []string{"Bravo", "Alpha", "Delta"}, 4},
		{"inclusive epoch", mail.Query{After: "1970-01-01T00:00:00Z"}, []string{"Bravo", "Alpha"}, 2},
		{"exclusive epoch", mail.Query{Before: "1970-01-01T00:00:00Z"}, []string{"Delta"}, 1},
		{"sender recipient flags", mail.Query{Sender: "ALI", Recipient: "stoph", Read: &yes, Flagged: &no}, []string{"Alpha"}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, limit := range []int{1, 20, 200} {
				t.Run(fmt.Sprint(limit), func(t *testing.T) {
					query := test.query
					query.Limit, query.ExactCount = limit, true
					var subjects []string
					for attempt := 0; ; attempt++ {
						if attempt > 5 {
							t.Fatal("search continuation did not advance")
						}
						prepared, err := mail.PrepareQuery(query)
						if err != nil {
							t.Fatal(err)
						}
						page, err := searcher.SearchMessages(t.Context(), prepared)
						if err != nil || !page.Coverage.SourcesComplete || !page.Coverage.CandidateMessagesExact {
							t.Fatalf("search lost complete evidence: %+v, %v", page, err)
						}
						if attempt == 0 && page.Coverage.CandidateMessages != test.candidates {
							t.Fatalf("candidate count = %d, want %d", page.Coverage.CandidateMessages, test.candidates)
						}
						for _, message := range page.Messages {
							subjects = append(subjects, message.Summary.Subject)
						}
						if page.NextCursor == "" {
							if !page.Coverage.Complete || !slices.Equal(subjects, test.want) {
								t.Fatalf("seen %v, want %v; final page %+v", subjects, test.want, page)
							}
							return
						}
						query.Cursor = page.NextCursor
					}
				})
			}
		})
	}
}

func TestCanonicalEnvelopeSearchCorpus(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the Envelope Index reference runs on macOS")
	}
	runCanonicalSearchCorpus(t, newSearchCorpusEnvelopeStore(t))
}
