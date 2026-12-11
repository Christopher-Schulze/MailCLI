package mailstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"mailcli/internal/cli"
	"mailcli/internal/mail"
)

// These are generated capability fixtures, not captures from a newer Mail
// installation. They prove the adapter's policy and reads, not Apple's semantics.
func TestSchemaProfileCompatibilityPolicy(t *testing.T) {
	for _, test := range []struct {
		name      string
		version   string
		minor     string
		framework string
		mutation  string
		code      string // empty: accepted
		failure   string
		verified  bool
	}{
		{"verified legacy", "4", "74003", "3826.700.81", "", "", "", true},
		{"legacy writer update", "4", "74003", "9999.1", "", "", "", false},
		{"reported compatible profile", "4", "90006", "3901.200.71.1.16", "", "", "", false},
		{"unknown minor", "4", "99999", "3901.200.71.1.16", "", "", "", false},
		{"unknown writer of a known minor", "4", "90006", "3901.200.71.1.17", "", "", "", false},
		{"crossed legacy writer", "4", "90006", "3826.700.81", "", "", "", false},
		{"newer store version", "5", "90006", "3901.200.71.1.16", "", "mail_store_version_unsupported", "store version", false},
		{"older store version", "3", "90006", "3901.200.71.1.16", "", "mail_store_version_unsupported", "store version", false},
		{"missing store version", "4", "90006", "3901.200.71.1.16", "DELETE FROM properties WHERE key='version'", "unsupported_mail_store_schema", "version", false},
		{"empty store version", "", "90006", "3901.200.71.1.16", "", "unsupported_mail_store_schema", `store version "" is malformed`, false},
		{"malformed store version", "4x", "90006", "3901.200.71.1.16", "", "unsupported_mail_store_schema", `store version "4x" is malformed`, false},
		{"missing writer", "4", "99999", "", "", "unsupported_mail_store_schema", "framework version", false},
		{"malformed minor", "4", "9a006", "3901.200.71.1.16", "", "unsupported_mail_store_schema", "minor version", false},
		{"overlong minor", "4", "12345678901", "3901.200.71.1.16", "", "unsupported_mail_store_schema", "minor version", false},
		{"malformed writer", "4", "99999", "3901..71", "", "unsupported_mail_store_schema", "framework version", false},
		{"lettered writer", "4", "99999", "3901.beta", "", "unsupported_mail_store_schema", "framework version", false},
		{"missing column", "4", "99999", "3901.200.71.1.16", "ALTER TABLE server_messages DROP COLUMN forwarded", "mail_store_version_unsupported", "server_messages.forwarded", false},
		{"mistyped column", "4", "99999", "3901.200.71.1.16", "ALTER TABLE subjects RENAME COLUMN subject TO old_subject; ALTER TABLE subjects ADD COLUMN subject BLOB", "mail_store_version_unsupported", "subjects.subject", false},
		{"missing index", "4", "99999", "3901.200.71.1.16", "DROP INDEX labels_mailbox", "mail_store_version_unsupported", "labels index", false},
		{"missing server message index", "4", "99999", "3901.200.71.1.16", "DROP INDEX server_messages_message_index", "mail_store_version_unsupported", "server_messages index on message", false},
		{"invalid UUID", "4", "99999", "3901.200.71.1.16", "UPDATE properties SET value='invalid' WHERE key='UUID'", "unsupported_mail_store_schema", "store UUID", false},
		{"duplicate property", "4", "99999", "3901.200.71.1.16", "INSERT INTO properties(key,value) VALUES('minor_version','90006')", "unsupported_mail_store_schema", "minor_version", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), envelopeIndexName)
			writer := openTestWriter(t, path)
			createTestSchema(t, writer, "")
			for key, value := range map[string]string{
				"version": test.version, "minor_version": test.minor, "last_write_framework_version": test.framework,
			} {
				if _, err := writer.ExecContext(ctx, "UPDATE properties SET value=? WHERE key=?", value, key); err != nil {
					closeTestResourceNow(t, writer, "profile writer")
					t.Fatal(err)
				}
			}
			if test.mutation != "" {
				if _, err := writer.ExecContext(ctx, test.mutation); err != nil {
					closeTestResourceNow(t, writer, "profile writer")
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			reader, err := openReadOnlyDatabase(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			closeTestResource(t, reader, "profile reader")
			capability, err := validateSchema(ctx, reader)
			if test.code != "" {
				if nestedErrorCode(err) != test.code || !strings.Contains(err.Error(), test.failure) {
					t.Fatalf("want %s naming %q: capability=%+v error=%v", test.code, test.failure, capability, err)
				}
				return
			}
			if err != nil || capability.ProfileVerified != test.verified || capability.Fingerprint == "" {
				t.Fatalf("capability=%+v error=%v", capability, err)
			}
			if _, err := reader.ExecContext(ctx, "UPDATE properties SET value='5' WHERE key='version'"); err == nil {
				t.Fatal("accepted profile permits a database write")
			}
		})
	}
}

func TestCompatibleProfileAdapterReadsAndDisclosure(t *testing.T) {
	for _, generation := range []struct{ minor, framework string }{
		{"90006", "3901.200.71.1.16"},
		{"99999", "4100.1"},
	} {
		t.Run(generation.minor, func(t *testing.T) {
			checkUnverifiedProfileReads(t, generation.minor, generation.framework)
		})
	}
}

func checkUnverifiedProfileReads(t *testing.T, minor, framework string) {
	ctx := context.Background()
	fixture := createSearchFixtureData(t, 0, true)
	writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
	for key, value := range map[string]string{
		"minor_version": minor, "last_write_framework_version": framework,
	} {
		if _, err := writer.ExecContext(ctx, "UPDATE properties SET value=? WHERE key=?", value, key); err != nil {
			closeTestResourceNow(t, writer, "compatible fixture writer")
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	client := NewClient(ctx, nil, Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs}, mail.SendTransport{})
	closeTestResource(t, client, "compatible profile client")
	if client.loadStore() == nil {
		t.Fatalf("compatible profile rejected: %v", client.storeErr)
	}
	profile, known := client.StoreProfile()
	if !known || !profile.Unverified() || profile.Code != mail.StoreProfileUnverifiedCode ||
		profile.MinorVersion != minor || profile.FrameworkVersion != framework ||
		profile.SupportedMinorVersion != supportedMinorVersion || profile.SupportedFrameworkVersion != supportedFrameworkVersion {
		t.Fatalf("compatibility presented as verified: %+v", profile)
	}
	detail := storeProfileDetail(profile)
	if !strings.Contains(detail, "observed 4/"+minor+"/"+framework) || !strings.Contains(detail, "verified 4/74003/3826.700.81") ||
		!strings.Contains(detail, "mailcli update") {
		t.Fatalf("doctor detail = %q", detail)
	}
	var human, warning bytes.Buffer
	if status := cli.Run(ctx, mail.NewService(client), []string{"messages", "list", "--limit", "1"}, &human, &warning); status != 0 ||
		strings.Count(warning.String(), mail.StoreProfileUnverifiedCode) != 1 || !strings.Contains(warning.String(), minor+"/"+framework) {
		t.Fatalf("human status=%d warning=%q", status, &warning)
	}
	page, err := client.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 20})
	if err != nil || len(page.Messages) != 3 {
		t.Fatalf("listing=%+v error=%v", page, err)
	}
	ref := messageRefWithSubject(t, page.Messages, "Status Update")
	message, err := client.GetMessage(ctx, ref)
	if err != nil || !message.ContentComplete || !strings.Contains(message.Content, "needle beta") {
		t.Fatalf("message=%+v error=%v", message, err)
	}
	raw, err := client.GetRawSource(ctx, ref)
	if err != nil || !strings.Contains(raw, "Message-ID: <102@example.com>") {
		t.Fatalf("raw read: %v; raw=%q", err, raw)
	}
	query, err := mail.PrepareQuery(mail.Query{Text: "needle beta", AccountRef: fixture.accountRef, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	found, err := client.SearchMessages(ctx, query)
	if err != nil || len(found.Messages) != 1 || found.Messages[0].Summary.Ref != ref || !found.Coverage.Complete || !found.Coverage.SourcesComplete {
		t.Fatalf("body search=%+v error=%v", found, err)
	}
	service := mail.NewService(client)
	commands := [][]string{
		{"mailboxes", "list", "--limit", "1"}, {"messages", "list", "--limit", "1"},
		{"messages", "filter", "--read", "true"}, {"messages", "search", "--query", "needle beta"},
		{"messages", "get", "--ref", ref, "--view", "plain"}, {"attachments", "list", "--ref", ref},
		{"messages", "raw", "--ref", ref},
	}
	if runtime.GOOS != "linux" {
		commands = append([][]string{{"doctor"}}, commands...)
	}
	for _, args := range commands {
		t.Run(strings.Join(args[:1], " ")+"/"+strings.Join(args[1:], " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			status := cli.Run(ctx, service, append(append([]string(nil), args...), "--json"), &stdout, &stderr)
			var response struct {
				OK   bool `json:"ok"`
				Data struct {
					Profile mail.StoreProfile `json:"store_profile"`
				} `json:"data"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || status != 0 || !response.OK || stderr.Len() != 0 || response.Data.Profile != profile {
				t.Fatalf("status=%d output=%s stderr=%s decode=%v", status, &stdout, &stderr, err)
			}
		})
	}
}

func TestProfileAttachmentExportFidelity(t *testing.T) {
	for _, compatible := range []bool{false, true} {
		for _, external := range []bool{false, true} {
			t.Run(fmt.Sprintf("compatible=%t/external=%t", compatible, external), func(t *testing.T) {
				ctx := context.Background()
				fixture := createSearchFixtureData(t, 0, true)
				if compatible {
					writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
					if _, err := writer.ExecContext(ctx, `UPDATE properties SET value=CASE key
						WHEN 'minor_version' THEN '90006' ELSE '3901.200.71.1.16' END
						WHERE key IN ('minor_version','last_write_framework_version')`); err != nil {
						closeTestResourceNow(t, writer, "attachment profile writer")
						t.Fatal(err)
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
				}
				client := NewClient(ctx, nil, Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs}, mail.SendTransport{})
				closeTestResource(t, client, "attachment profile client")
				if client.loadStore() == nil {
					t.Fatalf("profile refused: %v", client.storeErr)
				}
				profile, known := client.StoreProfile()
				if !known || profile.Unverified() != compatible {
					t.Fatalf("profile=%+v known=%t", profile, known)
				}
				page, err := client.ListMessages(ctx, mail.ListMessagesRequest{MailboxRef: fixture.inboxRef, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				ref := messageRefWithSubject(t, page.Messages, "Quarterly Report")
				original := []byte("attachment\x00\xff\xfe\r\nbytes")
				encoded := base64.StdEncoding.EncodeToString(original)
				if external {
					encoded = ""
				}
				raw := []byte("From: Alice <alice@example.com>\r\nMessage-ID: <101@example.com>\r\n" +
					"Content-Type: multipart/mixed; boundary=b\r\n\r\n" +
					"--b\r\nContent-Type: text/plain; format=flowed; delsp=yes\r\n\r\ninteroper \r\nability\r\n" +
					"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=invoice.pdf\r\n" +
					fmt.Sprintf("X-Apple-Content-Length: %d\r\n", len(original)) +
					"Content-Transfer-Encoding: base64\r\n\r\n" + encoded + "\r\n--b--\r\n")
				writeFixtureEMLX(t, client.store, 101, "imap://"+testAccountID+"/Archive", raw)
				if external {
					resolved, err := client.store.resolveMessage(ctx, ref)
					if err != nil {
						t.Fatal(err)
					}
					directory, err := client.store.attachmentDirectory(resolved, "2")
					if err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(directory, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(directory, "invoice.pdf"), original, 0600); err != nil {
						t.Fatal(err)
					}
				}
				service := mail.NewService(client)
				var stdout, stderr bytes.Buffer
				status := cli.Run(ctx, service, []string{"attachments", "list", "--ref", ref, "--json"}, &stdout, &stderr)
				type attachmentResponse struct {
					OK   bool `json:"ok"`
					Data struct {
						Attachments []mail.Attachment    `json:"attachments"`
						Complete    bool                 `json:"content_complete"`
						Profile     mail.StoreProfile    `json:"store_profile"`
						Saved       mail.SavedAttachment `json:"saved_attachment"`
					} `json:"data"`
				}
				var response attachmentResponse
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || status != 0 || !response.OK || stderr.Len() != 0 || len(response.Data.Attachments) != 1 {
					t.Fatalf("list status=%d output=%s stderr=%s decode=%v", status, &stdout, &stderr, err)
				}
				attachment := response.Data.Attachments[0]
				if attachment.ID != "2" || attachment.Name != "invoice.pdf" || attachment.MIMEType == nil || *attachment.MIMEType != "application/pdf" ||
					!attachment.Downloaded || !attachment.SizeKnown || attachment.Size != int64(len(original)) || response.Data.Complete == external || response.Data.Profile != profile {
					t.Fatalf("metadata=%+v complete=%t profile=%+v", attachment, response.Data.Complete, response.Data.Profile)
				}
				outputPath := filepath.Join(t.TempDir(), "export.pdf")
				stdout.Reset()
				response = attachmentResponse{}
				status = cli.Run(ctx, service, []string{"attachments", "save", "--ref", ref, "--attachment", attachment.ID, "--output", outputPath, "--json"}, &stdout, &stderr)
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || status != 0 || !response.OK || stderr.Len() != 0 {
					t.Fatalf("save status=%d output=%s stderr=%s decode=%v", status, &stdout, &stderr, err)
				}
				saved, err := os.ReadFile(outputPath)
				digest := sha256.Sum256(original)
				if err != nil || !bytes.Equal(saved, original) || response.Data.Saved.Path != outputPath || response.Data.Saved.Size != int64(len(original)) ||
					response.Data.Saved.SHA256 != hex.EncodeToString(digest[:]) || response.Data.Profile != profile {
					t.Fatalf("saved=%+v bytes=%x error=%v", response.Data.Saved, saved, err)
				}
				storedRaw, err := client.GetRawSource(ctx, ref)
				if err != nil || !bytes.Equal([]byte(storedRaw), raw) {
					t.Fatalf("raw MIME changed: error=%v", err)
				}
				message, err := client.GetMessage(ctx, ref)
				if err != nil || message.Content != "interoperability" || message.ContentComplete == external {
					t.Fatalf("normalized body=%q complete=%t error=%v", message.Content, message.ContentComplete, err)
				}
				query, err := mail.PrepareQuery(mail.Query{Text: "interoperability", AccountRef: fixture.accountRef, MailboxRef: fixture.inboxRef, Limit: 10})
				if err != nil {
					t.Fatal(err)
				}
				found, err := client.SearchMessages(ctx, query)
				if err != nil || len(found.Messages) != 1 || found.Messages[0].Summary.Ref != ref || !found.Coverage.SourcesComplete || !found.Coverage.Complete {
					t.Fatalf("flowed search=%+v error=%v", found, err)
				}
			})
		}
	}
}
