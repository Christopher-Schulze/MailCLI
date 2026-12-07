//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

func TestLinuxMirrorReadsWithoutNetworkOrCredentials(t *testing.T) {
	root := t.TempDir()
	fixture, port, ca := newLinuxMirrorFixture(t, root, false)
	empty := offlineLinuxJSON(t, root, ca, 0, true, "messages", "list")
	var page mail.MessagePage
	if empty.Data.Page == nil || json.Unmarshal(encodedPage(t, empty.Data.Page), &page) != nil || page.LocalCoverage == nil ||
		page.LocalCoverage.Reason != "account_setup_required" || page.LocalCoverage.SuggestedCommand != "mailcli accounts setup" || page.LocalCoverage.State != "unobserved" || page.LocalCoverage.AgeSeconds != nil || len(page.Messages) != 0 {
		t.Fatalf("empty mirror must identify unobserved local coverage: %+v", page)
	}
	initialSearch := offlineLinuxJSON(t, root, ca, 0, true, "messages", "search", "--query", "initial")
	var emptySearch mail.SearchPage
	if initialSearch.Data.Page == nil || json.Unmarshal(encodedPage(t, initialSearch.Data.Page), &emptySearch) != nil ||
		emptySearch.Coverage.Reason != "account_setup_required" || emptySearch.Coverage.SuggestedCommand != "mailcli accounts setup" {
		t.Fatalf("fresh offline search lost setup guidance: %+v", emptySearch.Coverage)
	}
	attachment := []byte{0, 0x80, 0xff, 0x13, 0, 0x42, 0x0a}
	header := "From: =?ISO-8859-1?Q?Ren=E9?= <sender@example.invalid>\r\n" +
		"To: reader@example.invalid\r\nReply-To: reply@example.invalid\r\n" +
		"Subject: =?ISO-8859-1?Q?Gr=FC=DFe?=\r\nMessage-ID: <offline-source@example.invalid>\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=fixture\r\n\r\n"
	original := header + "--fixture\r\nContent-Type: text/plain; charset=iso-8859-1; format=flowed\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n\r\nGr\xfc\xdfe from \r\nthe Linux mirror.\r\n" +
		"--fixture\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=fixture.bin\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(attachment) + "\r\n--fixture--\r\n"
	fixture.mu.Lock()
	box := fixture.boxes["INBOX"]
	box.messages, box.next = box.messages[:25], 26
	box.messages[4] = mirrorFixtureMessage{uid: 5, modseq: 50, header: header, source: original}
	box.messages[5] = mirrorFixtureMail("INBOX", 6, 50)
	box.messages[5].header = strings.Replace(box.messages[5].header, "\r\n\r\n", "\r\nReferences: <offline-source@example.invalid>\r\n\r\n", 1)
	box.messages[5].source = box.messages[5].header + "thread child\r\n"
	fixture.mu.Unlock()

	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := json.Marshal(linuxSetupDocument{SchemaVersion: 1, PrimarySender: "reader@example.invalid",
		IMAP: &linuxSetupEndpoint{Host: "127.0.0.1", Port: port, Username: "reader", TLSMode: accounts.TLSImplicit}})
	if err != nil {
		t.Fatal(err)
	}
	setup := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, configuration, []string{mirrorFixturePassword, private}, 0, time.Minute, nil,
		"accounts", "setup", "--input", "-", "--credential-store", "vault", "--vault-mode", "service", "--vault-recipient", public,
		"--vault-credential", "fixture-vault-identity",
		"--credential-fd", "3", "--unlock-fd", "4", "--json")
	if setup.Data.AccountChange == nil || setup.Data.AccountChange.InitialSync != "previewed" {
		t.Fatalf("the account did not publish the header preview: %+v", setup.Data.AccountChange)
	}
	account := setup.Data.AccountChange.Ref
	online := func(args ...string) envelope {
		t.Helper()
		return runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, []string{private}, 0, time.Minute, nil,
			append(slices.Clone(args), "--unlock-fd", "3", "--json")...)
	}
	recent := online("messages", "new", "--account", account)
	if recent.Data.NewMessages == nil || len(recent.Data.NewMessages.Mailboxes) != 1 {
		t.Fatalf("missing recent server messages: %+v", recent.Data.NewMessages)
	}
	var serverRef string
	for _, row := range recent.Data.NewMessages.Mailboxes[0].Messages {
		value, err := mailref.DecodeServer(row.ServerRef)
		if err != nil || value.Scope == nil {
			t.Fatalf("recent message lacks a bound server ref: %v", err)
		}
		if value.UID == 5 {
			serverRef = row.ServerRef
		}
	}
	if serverRef == "" {
		t.Fatal("the source before the local preview was absent from recent server results")
	}
	remote := online("messages", "get", serverRef, "--view", "full")
	assertLinuxOfflineBody(t, remote.Data.Message)
	if remote.Data.Message.Summary.LocalRef != "" {
		t.Fatal("server read claimed a local reference before the mirror caught up")
	}
	state := online("messages", "state", serverRef).Data.State
	if state == nil || state.ServerState != mail.MessageServerStateObserved || state.ServerUID != 5 || len(state.ServerFlags) != 0 {
		t.Fatalf("server peek changed the source flags: %+v", state)
	}
	if err := offlineLinuxJSON(t, root, ca, 1, false, "messages", "get", serverRef, "--view", "full").Error; err == nil || err.Code != "offline_source_unavailable" {
		t.Fatalf("an unsynced server source did not report offline unavailability: %+v", err)
	}
	t.Run("batch compatible header-only excerpts", func(t *testing.T) {
		credentialsRoot := filepath.Join(t.TempDir(), "supervisor")
		if err := os.Mkdir(credentialsRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(credentialsRoot, "fixture-vault-identity"), []byte(private+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CREDENTIALS_DIRECTORY", credentialsRoot)
		fixture.mu.Lock()
		before := fixture.excerptReads
		fixture.mu.Unlock()
		excerpts := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, nil, 0, time.Minute, nil,
			"messages", "list", "--account", account, "--limit", "3", "--with-excerpt", "--json")
		var excerptPage mail.MessagePage
		if excerpts.Data.Page == nil || json.Unmarshal(encodedPage(t, excerpts.Data.Page), &excerptPage) != nil || len(excerptPage.Messages) != 3 {
			t.Fatalf("missing partially synchronized rows for excerpt hydration: %+v", excerpts.Data.Page)
		}
		fixture.mu.Lock()
		excerptReads := fixture.excerptReads - before
		fixture.mu.Unlock()
		for index, message := range excerptPage.Messages {
			ref, err := mailref.DecodeMessage(message.Ref)
			if err != nil || ref.ExpectedIMAPUID != uint32(25-index) || message.Excerpt != "original fixture" ||
				!message.ExcerptComplete || message.ExcerptSource != mail.ExcerptSourceIMAPPartial {
				t.Fatalf("batched excerpt changed message evidence: %+v", message)
			}
		}
		if excerptReads != 1 {
			t.Fatalf("three compatible excerpts made %d wire FETCH requests", excerptReads)
		}
	})
	if !online("sync", "--account", account).OK {
		t.Fatal("the controlled mailbox did not synchronize")
	}
	fixture.mu.Lock()
	connections := fixture.connections
	fixture.mu.Unlock()

	counts := offlineLinuxJSON(t, root, ca, 0, true, "messages", "list", "--limit", "40", "--fields", "attachment_count")
	var countsPage mail.MessagePage
	if counts.Data.Page == nil || json.Unmarshal(encodedPage(t, counts.Data.Page), &countsPage) != nil || len(countsPage.Messages) != 25 {
		t.Fatal("missing projected inbox counts")
	}
	for i, row := range countsPage.Messages {
		ref, err := mailref.DecodeMessage(row.Ref)
		want := 0
		if ref.ExpectedIMAPUID == 5 {
			want = 1
		}
		if err != nil || ref.ExpectedIMAPUID != uint32(25-i) || row.AttachmentCount != want || row.AttachmentCountState != mail.AttachmentCountVerified {
			t.Fatalf("incorrect projected count for inbox row %d: %+v, %v", i, row, err)
		}
	}
	listing := offlineLinuxJSON(t, root, ca, 0, true, "messages", "list")
	page = mail.MessagePage{}
	if listing.Data.Page == nil || json.Unmarshal(encodedPage(t, listing.Data.Page), &page) != nil || len(page.Messages) != 20 || page.NextCursor == "" {
		t.Fatalf("metadata listing did not return the default page of 20: %+v", listing.Data.Page)
	}
	if coverage := page.LocalCoverage; coverage == nil || coverage.State != "fresh" || coverage.ScopedInventories != 1 ||
		coverage.ObservedInventories != 1 || coverage.CompleteInventories != 1 || coverage.AgeSeconds == nil || *coverage.AgeSeconds > 120 {
		t.Fatalf("the synchronized inbox did not report its observed coverage: %+v", coverage)
	}
	database, err := sql.Open("sqlite3", filepath.Join(root, "data", "mailcli", "mirror", "mail.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Now().Add(-48 * time.Hour).Unix()
	_, setErr := database.ExecContext(t.Context(), "UPDATE mirror_mailboxes SET observed_at = ?", observed)
	if err := database.Close(); err != nil || setErr != nil {
		t.Fatalf("set the fixture's local observation time: %v / %v", setErr, err)
	}
	stale := offlineLinuxJSON(t, root, ca, 0, true, "messages", "list", "--fields", "subject")
	var projected mail.MessagePage
	if stale.Data.Page == nil || json.Unmarshal(encodedPage(t, stale.Data.Page), &projected) != nil || projected.LocalCoverage == nil ||
		projected.LocalCoverage.State != "stale" || projected.LocalCoverage.OldestObservedAt != time.Unix(observed, 0).UTC().Format(time.RFC3339) ||
		projected.LocalCoverage.AgeSeconds == nil || *projected.LocalCoverage.AgeSeconds < int64((48*time.Hour)/time.Second) {
		t.Fatalf("the projected list did not retain stale local coverage: %+v", projected.LocalCoverage)
	}
	more := offlineLinuxJSON(t, root, ca, 0, true, "messages", "list", "--cursor", page.NextCursor)
	page = mail.MessagePage{}
	if more.Data.Page == nil || json.Unmarshal(encodedPage(t, more.Data.Page), &page) != nil || len(page.Messages) != 5 || page.NextCursor != "" {
		t.Fatalf("metadata continuation did not return the final five rows: %+v", more.Data.Page)
	}
	var localRef string
	for _, row := range page.Messages {
		if row.Subject == "Grüße" {
			localRef = row.Ref
		}
	}
	if localRef == "" {
		t.Fatal("the original mailbox membership was missing from its local page")
	}
	indexedSearch := offlineLinuxJSON(t, root, ca, 0, true, "messages", "search", "--mailbox", "inbox", "--query", "mirror fixture.bin", "--exact-count")
	var search mail.SearchPage
	if indexedSearch.Data.Page == nil || json.Unmarshal(encodedPage(t, indexedSearch.Data.Page), &search) != nil || len(search.Messages) != 1 ||
		search.Messages[0].Summary.Ref != localRef || !search.Coverage.Complete || search.Coverage.Backend != "linux_fts5" ||
		search.Coverage.ScannedBytes != 0 || search.Coverage.CandidateMessages != 25 {
		t.Fatalf("indexed offline search did not return the exact local MIME evidence: %+v", search)
	}
	filtered := offlineLinuxJSON(t, root, ca, 0, true, "messages", "filter", "--subject", "GRÜSSE", "--sender", "René",
		"--attachment", "true", "--mailbox", "inbox")
	search = mail.SearchPage{}
	if filtered.Data.Page == nil || json.Unmarshal(encodedPage(t, filtered.Data.Page), &search) != nil || len(search.Messages) != 0 || !search.Coverage.Complete {
		t.Fatalf("Linux filter changed the simple Unicode lowercasing rule: %+v", search)
	}
	filtered = offlineLinuxJSON(t, root, ca, 0, true, "messages", "filter", "--subject", "GRÜẞE", "--sender", "René",
		"--attachment", "true", "--mailbox", "inbox")
	search = mail.SearchPage{}
	if filtered.Data.Page == nil || json.Unmarshal(encodedPage(t, filtered.Data.Page), &search) != nil || len(search.Messages) != 1 ||
		search.Messages[0].Summary.Ref != localRef || search.Coverage.CatalogProvenMessages != 1 || search.Coverage.ScannedBytes != 0 {
		t.Fatalf("attachment filter did not use local attachment evidence: %+v", search)
	}
	rebuilt := offlineLinuxJSON(t, root, ca, 0, false, "sync", "--index-only", "--rebuild-index")
	if !rebuilt.OK || rebuilt.Data.SyncResult == nil || len(rebuilt.Data.SyncResult.Linux) != 1 ||
		rebuilt.Data.SyncResult.Linux[0].IndexedDocuments == nil || *rebuilt.Data.SyncResult.Linux[0].IndexedDocuments != 27 {
		t.Fatalf("credential-free rebuild did not classify retained originals: %+v", rebuilt.Data.SyncResult)
	}
	mailboxes := offlineLinuxJSON(t, root, ca, 0, true, "mailboxes", "list", "--account", account).Data.Mailboxes
	if mailboxes == nil || len(*mailboxes) != 3 {
		t.Fatalf("the local catalog lost the inbox, Sent or hierarchy: %+v", mailboxes)
	}
	resolved := offlineLinuxJSON(t, root, ca, 0, true, "mailboxes", "resolve", "--account", account, "--path", "INBOX").Data.Mailbox
	if resolved == nil || resolved.MessageCount != 25 || !resolved.LocalMessagesAvailable {
		t.Fatalf("the inbox could not be resolved from local metadata: %+v", resolved)
	}
	local := offlineLinuxJSON(t, root, ca, 0, false, "messages", "get", localRef, "--view", "full")
	assertLinuxOfflineBody(t, local.Data.Message)
	if local.Data.Message.ContentSource != "linux_raw" {
		t.Fatalf("the message did not use its retained source: %q", local.Data.Message.ContentSource)
	}
	if reread := offlineLinuxJSON(t, root, ca, 0, false, "messages", "get", serverRef, "--view", "full"); reread.Data.Message == nil || reread.Data.Message.Summary.LocalRef != localRef {
		t.Fatal("a bound server ref did not resolve to its synchronized local counterpart")
	}
	if state := offlineLinuxJSON(t, root, ca, 0, true, "messages", "state", localRef).Data.State; state == nil || state.ServerState != mail.MessageServerStateUnverified || state.LocalIndexFlags.Read {
		t.Fatalf("offline state overclaimed live flags: %+v", state)
	}
	if thread := offlineLinuxJSON(t, root, ca, 0, true, "messages", "thread", localRef, "--limit", "1").Data.Thread; thread == nil || len(thread.Messages) != 1 || thread.NextCursor == "" || !thread.Truncated {
		t.Fatalf("the RFC thread did not retain a continuation: %+v", thread)
	}
	if output := runOfflineLinuxProcess(t, root, ca, 0, false, "messages", "raw", localRef); sha256.Sum256(output) != sha256.Sum256([]byte(original)) {
		t.Fatal("offline streamed RFC source changed a byte")
	}
	if err := offlineLinuxJSON(t, root, ca, 1, false, "messages", "raw", localRef).Error; err == nil || err.Code != "raw_source_invalid_utf8" {
		t.Fatalf("raw JSON did not report the binary source: %+v", err)
	}
	output := filepath.Join(root, "attachment.bin")
	part := local.Data.Message.Attachments[0]
	saved := offlineLinuxJSON(t, root, ca, 0, false, "attachments", "save", localRef, "--attachment", part.ID, "--output", output).Data.SavedAttachment
	data, err := os.ReadFile(output)
	digest := sha256.Sum256(attachment)
	if err != nil || saved == nil || saved.SHA256 != hex.EncodeToString(digest[:]) || !bytes.Equal(data, attachment) {
		t.Fatalf("attachment bytes or proof changed: %+v, %v", saved, err)
	}
	if err := os.Symlink(output, filepath.Join(root, "existing-link")); err != nil {
		t.Fatal(err)
	}
	for _, existing := range []string{output, filepath.Join(root, "existing-link")} {
		refused := offlineLinuxJSON(t, root, ca, 2, false, "attachments", "save", localRef, "--attachment", part.ID, "--output", existing)
		if refused.Error == nil || refused.Error.Code != "invalid_argument" {
			t.Fatalf("the existing attachment did not fail destination validation: %+v", refused.Error)
		}
		data, err := os.ReadFile(output)
		if err != nil || !bytes.Equal(data, attachment) {
			t.Fatalf("existing attachment was changed: %v", err)
		}
	}
	if target, err := os.Readlink(filepath.Join(root, "existing-link")); err != nil || target != output {
		t.Fatalf("the existing link was changed: %v", err)
	}
	reply := offlineLinuxJSON(t, root, ca, 0, true, "messages", "reply", localRef, "--body", "Reviewed reply text").Data.Draft
	if reply == nil || !strings.HasPrefix(reply.Subject, "Re:") || len(reply.To) != 1 || reply.To[0].Address != "reply@example.invalid" {
		t.Fatalf("offline reply lost its source evidence: %+v", reply)
	}
	batch := filepath.Join(root, "batch.json")
	if err := os.WriteFile(batch, fmt.Appendf(nil, `{"operation":"read","items":[{"id":"example","ref":%q}]}`, localRef), 0o600); err != nil {
		t.Fatal(err)
	}
	if result := offlineLinuxJSON(t, root, ca, 0, false, "batch", "--input", batch); !result.OK {
		t.Fatal("offline read batch failed")
	}
	if err := offlineLinuxJSON(t, root, ca, 2, true, "sync").Error; err == nil || err.Code != "invalid_argument" {
		t.Fatalf("sync accepted an offline request: %+v", err)
	}
	config := accounts.NewStore(statepaths.Paths{Config: filepath.Join(root, "config", "mailcli"), Data: filepath.Join(root, "data", "mailcli")})
	profiles, err := config.Load(t.Context())
	if err != nil || len(profiles.Accounts) != 1 {
		t.Fatalf("fixture account catalog changed unexpectedly: %v", err)
	}
	profile := profiles.Accounts[0]
	profile.IMAP.Host = "127.0.0.2"
	if _, err := config.UpsertWithRetirement(t.Context(), profile, profile.Revision, nil); err != nil {
		t.Fatal(err)
	}
	if stale := offlineLinuxJSON(t, root, ca, 1, true, "messages", "get", serverRef).Error; stale == nil || stale.Code != "stale_reference" {
		t.Fatalf("a server reference survived an unverified endpoint change: %+v", stale)
	}
	blocked := runLinuxFixtureProcess(t, "TestMirrorCLIProcess", root, ca, nil, nil, 1, time.Minute, nil, "messages", "state", localRef, "--json")
	if blocked.Error == nil || blocked.Error.Code != "account_binding_changed" {
		t.Fatalf("online local UID resolution did not reject an unrelated endpoint: %+v", blocked.Error)
	}
	assertLinuxOfflineBody(t, offlineLinuxJSON(t, root, ca, 0, false, "messages", "get", localRef, "--view", "full").Data.Message)

	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	if fixture.connections != connections || fixture.boxes["INBOX"].messages[4].seen {
		t.Fatal("offline activity contacted the IMAP peer or changed its source flags")
	}
}

func assertLinuxOfflineBody(t *testing.T, message *mail.Message) {
	t.Helper()
	if message == nil || message.Summary.Subject != "Grüße" || !strings.Contains(message.Content, "Grüße from the Linux mirror.") ||
		!message.ContentComplete || len(message.Attachments) != 1 || message.Attachments[0].Name != "fixture.bin" {
		t.Fatalf("message decoder lost the body, subject or attachment: %+v", message)
	}
}

func offlineLinuxJSON(t *testing.T, root, ca string, exit int, metadataOnly bool, args ...string) envelope {
	t.Helper()
	out := runOfflineLinuxProcess(t, root, ca, exit, metadataOnly, append(slices.Clone(args), "--json")...)
	var value envelope
	if err := json.Unmarshal(out, &value); err != nil {
		t.Fatalf("invalid offline JSON: %v; %s", err, out)
	}
	return value
}

func runOfflineLinuxProcess(t *testing.T, root, ca string, exit int, metadataOnly bool, args ...string) []byte {
	t.Helper()
	doctor := len(args) > 0 && args[0] == "doctor"
	executable := os.Getenv("MAILCLI_TEST_MIRROR_BINARY")
	if executable == "" {
		var err error
		executable, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		args = append([]string{"-test.run=^TestMirrorCLIProcess$", "--"}, args...)
	} else if !slices.Contains(args, "--json") {
		args = append([]string{"--human"}, args...)
	}
	if !doctor && !slices.Contains(args, "--index-only") {
		args = append(args, "--offline")
	}
	var tracePath string
	if os.Getenv("MAILCLI_TEST_MIRROR_SYSCALLS") == "1" {
		tracer, err := exec.LookPath("strace")
		if err != nil {
			t.Fatal(err)
		}
		tracePath = filepath.Join(t.TempDir(), "calls.log")
		args = append([]string{"-f", "-qq", "-o", tracePath, "-e", "trace=%network,%file", "-e", "inject=socket:error=EACCES:when=1+", executable}, args...)
		executable = tracer
	}
	command := exec.CommandContext(t.Context(), executable, args...)
	command.Env = append(os.Environ(), "MAILCLI_TEST_ACCOUNT_CHILD=1", "SSL_CERT_FILE="+ca,
		"XDG_CONFIG_HOME="+filepath.Join(root, "config"), "XDG_DATA_HOME="+filepath.Join(root, "data"),
		"XDG_STATE_HOME="+filepath.Join(root, "state"), "XDG_CACHE_HOME="+filepath.Join(root, "cache"),
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(root, "blocked-session-bus"),
		"CREDENTIALS_DIRECTORY="+filepath.Join(root, "blocked-supervisor-credentials"))
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	out, err := command.Output()
	if command.ProcessState == nil || command.ProcessState.ExitCode() != exit {
		t.Fatalf("offline CLI expected exit %d: %v; stdout=%s; stderr=%s", exit, err, out, &diagnostics)
	}
	if tracePath != "" {
		trace, err := os.ReadFile(tracePath)
		if err != nil {
			t.Fatal(err)
		}
		attempts := []string{"socket(", "socketpair(", "connect(", "sendto(", "/etc/resolv.conf", "blocked-session-bus",
			"blocked-supervisor-credentials", "fixture-vault-identity", "/dev/tty"}
		if !doctor {
			attempts = append(attempts, `"credentials"`, "/credentials/")
		}
		for _, attempt := range attempts {
			if bytes.Contains(trace, []byte(attempt)) {
				t.Fatalf("offline process attempted %q", attempt)
			}
		}
		if doctor {
			for line := range strings.Lines(string(trace)) {
				if strings.Contains(line, "openat(") && strings.Contains(line, `.age"`) {
					t.Fatal("local doctor opened encrypted credential bytes")
				}
			}
		}
		if metadataOnly && bytes.Contains(trace, []byte("\"objects\"")) {
			t.Fatal("a metadata-only read opened the RFC source directory")
		}
	}
	return out
}
