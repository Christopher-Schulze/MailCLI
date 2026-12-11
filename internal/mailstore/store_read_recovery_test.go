package mailstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"mailcli/internal/cli"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/transport"
)

func TestUnavailableStoreReadRecovery(t *testing.T) {
	accountRef, err := mailref.EncodeAccount(testAccountID)
	if err != nil {
		t.Fatal(err)
	}
	mailboxRef, err := mailref.EncodeMailbox(testAccountID, []string{"Archive"})
	if err != nil {
		t.Fatal(err)
	}
	messageRef, err := mailref.EncodeMessage(mailref.Message{
		AccountID: testAccountID, MailboxPath: []string{"INBOX"}, LibraryID: "101",
		ExpectedStoreUUID: "38BF1CB5-482E-4470-9418-2C3F146C62F1", ExpectedStoreMailboxID: 1,
		ExpectedStoreMessageID: 1001, ExpectedStoreGlobalID: 2001,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		mutation string
		prepare  func(t *testing.T, config *Config)
		failure  error
		code     string
	}{
		{name: "newer store version", mutation: "UPDATE properties SET value='5' WHERE key='version'", code: "mail_store_version_unsupported"},
		{name: "missing column", mutation: "ALTER TABLE server_messages DROP COLUMN forwarded", code: "mail_store_version_unsupported"},
		{name: "missing index", mutation: "DROP INDEX labels_mailbox", code: "mail_store_version_unsupported"},
		{name: "newer generation", code: "mail_store_version_unsupported", prepare: func(t *testing.T, config *Config) {
			writeStoreGeneration(t, config.MailRoot, "V11", true)
			writePersistenceInfo(t, config.MailRoot, "V11")
		}},
		{name: "several generations", code: "ambiguous_mail_store_generation", prepare: func(t *testing.T, config *Config) {
			writeStoreGeneration(t, config.MailRoot, "V11", true)
		}},
		{name: "malformed store version", mutation: "UPDATE properties SET value='4x' WHERE key='version'", code: "unsupported_mail_store_schema"},
		{name: "missing store version", mutation: "DELETE FROM properties WHERE key='version'", code: "unsupported_mail_store_schema"},
		{name: "damaged header", code: "unsupported_mail_store_schema", prepare: func(t *testing.T, config *Config) {
			overwriteEnvelopeIndex(t, filepath.Join(config.MailRoot, "V10", "MailData", envelopeIndexName), 0, 100)
		}},
		{name: "not initialized", code: "mail_store_not_initialized", prepare: func(t *testing.T, config *Config) {
			*config = Config{MailRoot: t.TempDir()}
		}},
		{name: "unsafe account ordering", code: "mail_store_preferences_invalid", prepare: func(_ *testing.T, config *Config) {
			config.ActiveAccountURLs = []string{"imap://../unsafe"}
		}},
		{name: "symlinked index", code: "unsafe_message_source", prepare: func(t *testing.T, config *Config) {
			index := filepath.Join(config.MailRoot, "V10", "MailData", envelopeIndexName)
			target := filepath.Join(t.TempDir(), "index")
			if err := errors.Join(os.Rename(index, target), os.Symlink(target, index)); err != nil {
				t.Fatal(err)
			}
		}},
		// These failures need an OS refusal or a concurrent change, so the test
		// injects them instead of depending on privileges or timing.
		{name: "permission denied", code: "mail_store_unavailable", failure: operationErrorWithCause("mail_store_unavailable", "access denied", fs.ErrPermission)},
		{name: "unreadable account ordering", code: "mail_store_preferences_unavailable", failure: operationErrorWithCause("mail_store_preferences_unavailable", "access denied", fs.ErrPermission)},
		{name: "changed while opening", code: "store_changed", failure: operationError("store_changed", "Envelope Index changed while opening")},
		{name: "writable connection", code: "mail_store_not_read_only", failure: operationError("mail_store_not_read_only", "connection is not query-only")},
		{name: "other database path", code: "mail_store_path_mismatch", failure: operationError("mail_store_path_mismatch", "opened path differs")},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ctx := context.Background()
			fallback := &inboxFallbackSpy{}
			fixture := createSearchFixtureData(t, 0, false)
			config := Config{MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs}
			if test.mutation != "" {
				writer := openTestWriter(t, filepath.Join(fixture.mailRoot, "V10", "MailData", envelopeIndexName))
				if _, err := writer.ExecContext(ctx, test.mutation); err != nil {
					closeTestResourceNow(t, writer, "schema writer")
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if test.prepare != nil {
				test.prepare(t, &config)
			}
			// The empty IMAP client panics on any call: no failure below may
			// reach the server.
			client := NewClient(ctx, fallback, config, mail.SendTransport{Imap: struct{ transport.ImapOperator }{}})
			closeTestResource(t, client, "unavailable store client")
			if test.failure != nil {
				client.openStore = func() (*Store, error) { return nil, test.failure }
			}
			if client.loadStore() != nil || nestedErrorCode(client.storeErr) != test.code {
				t.Fatalf("store open error = %v, want %s", client.storeErr, test.code)
			}
			service := mail.NewService(client)
			commands := []struct {
				args        []string
				unavailable string // code of missing access, if not mail_store_unavailable
				write       bool
			}{
				{args: []string{"mailboxes", "list", "--limit", "1"}, unavailable: "safe_mailbox_listing_unavailable"},
				{args: []string{"mailboxes", "resolve", "--account", accountRef, "--path", "INBOX"}, unavailable: "safe_mailbox_listing_unavailable"},
				{args: []string{"messages", "list", "--limit", "1"}, unavailable: "safe_message_listing_unavailable"},
				{args: []string{"messages", "list", "--mailbox", "inbox", "--limit", "1"}, unavailable: "safe_message_listing_unavailable"},
				{args: []string{"messages", "search", "--query", "recovery-probe", "--limit", "1"}, unavailable: "safe_search_unavailable"},
				{args: []string{"messages", "filter", "--read", "false", "--limit", "1"}, unavailable: "safe_search_unavailable"},
			}
			// Linux runs every other command against its native mirror.
			if runtime.GOOS == "darwin" {
				commands = append(commands, []struct {
					args        []string
					unavailable string
					write       bool
				}{
					{args: []string{"doctor"}},
					{args: []string{"messages", "get", messageRef}},
					{args: []string{"messages", "thread", messageRef}},
					{args: []string{"messages", "state", messageRef}},
					{args: []string{"attachments", "list", messageRef}},
					{args: []string{"drafts", "open", messageRef}},
					{args: []string{"drafts", "adopt", messageRef}},
					{args: []string{"messages", "new"}, write: true},
					{args: []string{"messages", "raw", messageRef}, write: true},
					{args: []string{"messages", "reply", messageRef, "--body", "text"}, write: true},
					{args: []string{"messages", "forward", messageRef, "--to", "person@example.com", "--body", "text"}, write: true},
					{args: []string{"messages", "mark", messageRef, "--read", "true"}, write: true},
					{args: []string{"messages", "move", messageRef, "--mailbox", mailboxRef}, write: true},
					{args: []string{"messages", "copy", messageRef, "--mailbox", mailboxRef}, write: true},
					{args: []string{"messages", "delete", messageRef, "--confirm"}, write: true},
					{args: []string{"attachments", "save", messageRef, "--attachment", "2", "--output", filepath.Join(t.TempDir(), "file")}, write: true},
					{args: []string{"sync", "--check"}, write: true},
				}...)
			}
			for _, command := range commands {
				t.Run(strings.Join(command.args[:min(2, len(command.args))], " "), func(t *testing.T) {
					wantCode := test.code
					switch {
					case wantCode == "mail_store_unavailable" && command.unavailable != "":
						wantCode = command.unavailable
					case command.write && (wantCode == "store_changed" || wantCode == "unsafe_message_source"):
						wantCode = "safe_write_unavailable"
					}
					response := runRecoveryCommand(t, service, command.args...)
					if response.Error.Code != wantCode {
						t.Fatalf("code = %s, want %s: %+v", response.Error.Code, wantCode, response)
					}
					checkStoreRecovery(t, response.Error.Guidance, wantCode, response.Next.Why)
					if want := storeRecoveryAdvice[wantCode].next; response.Next.Do != want {
						t.Fatalf("next = %+v, want %s", response.Next, want)
					}
					if runtime.GOOS == "darwin" && !slices.Contains(catalogCommands(t)[wantCode], response.Command) {
						t.Fatalf("the error catalog omits %s for %s", wantCode, response.Command)
					}
				})
			}
			if runtime.GOOS == "darwin" {
				checkBatchStoreRecovery(t, service, test.code, messageRef, mailboxRef)
			}
			if fallback.listCalls != 0 || fallback.mailboxCalls != 0 || fallback.accountCalls != 0 {
				t.Fatalf("refused read called fallback: %+v", fallback)
			}
		})
	}
}

// overwriteEnvelopeIndex destroys length bytes of the closed database file.
func overwriteEnvelopeIndex(t *testing.T, path string, offset int64, length int) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := file.WriteAt(bytes.Repeat([]byte{0xff}, length), offset)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		t.Fatal(err)
	}
}

// storeRecoveryAdvice names, for each code of a failed store open, the next
// action and the words that tell the user what to do.
var storeRecoveryAdvice = map[string]struct{ next, advice string }{
	"mail_store_version_unsupported":     {"ask_user", "`mailcli update`"},
	"ambiguous_mail_store_generation":    {"ask_user", "open Mail.app and let it finish loading"},
	"mail_store_not_initialized":         {"ask_user", "Mail.app"},
	"mail_store_preferences_invalid":     {"ask_user", "Mail.app"},
	"mail_store_preferences_unavailable": {"ask_user", "Full Disk Access"},
	"mail_store_unavailable":             {"ask_user", "Full Disk Access"},
	"safe_mailbox_listing_unavailable":   {"ask_user", "Full Disk Access"},
	"safe_message_listing_unavailable":   {"ask_user", "Full Disk Access"},
	"safe_search_unavailable":            {"ask_user", "Full Disk Access"},
	"safe_write_unavailable":             {"ask_user", "`mailcli doctor --json`"},
	"unsupported_mail_store_schema":      {"stop", ""},
	"unsafe_message_source":              {"stop", ""},
	"store_changed":                      {"stop", ""},
	"mail_store_not_read_only":           {"stop", ""},
	"mail_store_path_mismatch":           {"stop", ""},
}

// checkStoreRecovery checks one failed open: nothing happened, no replay, and
// the advice names the repair of this cause and of no other one.
func checkStoreRecovery(t *testing.T, guidance mail.OperationGuidance, code, why string) {
	t.Helper()
	want := storeRecoveryAdvice[code]
	retry, action := mail.RetryUserInputRequired, mail.RecoveryCorrect
	if want.next == "stop" {
		retry, action = mail.RetryTerminal, mail.RecoveryInspect
	}
	if guidance.EffectCertainty != mail.EffectNone || guidance.ReplayAllowed ||
		guidance.Retryability != retry || guidance.Recovery.Action != action {
		t.Fatalf("%s guidance = %+v", code, guidance)
	}
	if want.advice != "" && !strings.Contains(why, want.advice) {
		t.Fatalf("%s advice %q does not name %q", code, why, want.advice)
	}
	for _, advice := range []string{"Full Disk Access", "`mailcli update`", "open Mail.app and let it finish loading"} {
		if advice != want.advice && strings.Contains(guidance.Recovery.Instruction+why, advice) {
			t.Fatalf("%s asks for the unrelated repair %q: %s %s", code, advice, guidance.Recovery.Instruction, why)
		}
	}
}

// checkBatchStoreRecovery runs every batch operation against the failed store:
// the item alone must name the repair.
func checkBatchStoreRecovery(t *testing.T, service *mail.Service, code, messageRef, mailboxRef string) {
	t.Helper()
	for operation, fields := range map[string]string{
		mail.BatchOperationRead: "", mail.BatchOperationMark: `,"read":true`, mail.BatchOperationDelete: "",
		mail.BatchOperationMove: `,"mailbox":"` + mailboxRef + `"`, mail.BatchOperationCopy: `,"mailbox":"` + mailboxRef + `"`,
		mail.BatchOperationAttachmentSave: `,"attachment_id":"2","output_path":"` + filepath.Join(t.TempDir(), "file") + `"`,
	} {
		t.Run("batch "+operation, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "batch.json")
			request := fmt.Sprintf(`{"operation":%q,"items":[{"id":"item","ref":%q%s}]}`, operation, messageRef, fields)
			if err := os.WriteFile(input, []byte(request), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"batch", "--input", input}
			if operation == mail.BatchOperationDelete {
				args = append(args, "--confirm")
			}
			wantCode := code
			if operation != mail.BatchOperationRead && (code == "store_changed" || code == "unsafe_message_source") {
				wantCode = "safe_write_unavailable"
			}
			response := runRecoveryCommand(t, service, args...)
			items := response.Data.BatchResult.Items
			if len(items) != 1 || items[0].State != mail.BatchItemFailed || items[0].Error == nil || items[0].Error.Guidance == nil ||
				items[0].Error.Code != wantCode || items[0].Error.Retryable {
				t.Fatalf("items = %+v, want one failed item with %s", items, wantCode)
			}
			checkStoreRecovery(t, *items[0].Error.Guidance, wantCode, items[0].Error.Guidance.Recovery.Instruction)
		})
	}
}

type recoveryResponse struct {
	OK      bool   `json:"ok"`
	Command string `json:"command"`
	Data    struct {
		BatchResult struct {
			Items []mail.BatchItemResult `json:"items"`
		} `json:"batch_result"`
		Capabilities struct {
			ErrorCodes []struct {
				Code     string   `json:"code"`
				Commands []string `json:"commands"`
			} `json:"error_codes"`
		} `json:"capabilities"`
	} `json:"data"`
	Error struct {
		Code     string                 `json:"code"`
		Guidance mail.OperationGuidance `json:"guidance"`
	} `json:"error"`
	Next struct {
		Do  string `json:"do"`
		Why string `json:"why"`
	} `json:"next"`
}

// runRecoveryCommand runs one failing command and returns its envelope.
func runRecoveryCommand(t *testing.T, service *mail.Service, args ...string) recoveryResponse {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := cli.Run(context.Background(), service, append(slices.Clone(args), "--json"), &stdout, &stderr)
	var response recoveryResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v; stdout=%s stderr=%s", err, &stdout, &stderr)
	}
	if status != 1 || response.OK || stderr.Len() != 0 {
		t.Fatalf("status=%d response=%s stderr=%s", status, &stdout, &stderr)
	}
	return response
}

// catalogCommands returns the commands the published error catalog lists for
// each code.
func catalogCommands(t *testing.T) map[string][]string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if status := cli.Run(context.Background(), nil, []string{"capabilities", "--errors", "all", "--json"}, &stdout, &stderr); status != 0 {
		t.Fatalf("read the error catalog: status=%d stderr=%s", status, &stderr)
	}
	var response recoveryResponse
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	commands := make(map[string][]string, len(response.Data.Capabilities.ErrorCodes))
	for _, entry := range response.Data.Capabilities.ErrorCodes {
		commands[entry.Code] = entry.Commands
	}
	return commands
}
