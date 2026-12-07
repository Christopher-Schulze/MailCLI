package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
)

type catalogPagingGateway struct {
	testGateway
	accounts      []mail.Account
	mailboxes     []mail.Mailbox
	message       mail.Message
	messageLimit  int
	searchLimit   int
	threadRequest mail.MessageThreadRequest
	thread        *mail.MessageThread
	threadCalls   int
}

func (g *catalogPagingGateway) ListAccounts(context.Context) ([]mail.Account, error) {
	return g.accounts, nil
}

func (g *catalogPagingGateway) ListMailboxes(_ context.Context, request mail.ListMailboxesRequest) ([]mail.Mailbox, error) {
	values := make([]mail.Mailbox, 0, len(g.mailboxes))
	for _, mailbox := range g.mailboxes {
		if request.AccountRef == "" || mailbox.AccountRef == request.AccountRef {
			values = append(values, mailbox)
		}
	}
	return values, nil
}

func (g *catalogPagingGateway) ListMessages(_ context.Context, request mail.ListMessagesRequest) (mail.MessagePage, error) {
	g.messageLimit = request.Limit
	return mail.MessagePage{Messages: []mail.MessageSummary{{Ref: "message-result"}}}, nil
}

func (g *catalogPagingGateway) SearchMessages(_ context.Context, query mail.PreparedQuery) (mail.SearchPage, error) {
	g.searchLimit = query.Query.Limit
	return mail.SearchPage{
		Messages: []mail.SearchMessage{{Summary: mail.MessageSummary{Ref: "search-result"}}},
		Coverage: mail.SearchCoverage{Backend: "test", Complete: true, CandidateMessagesExact: true},
	}, nil
}

func (g *catalogPagingGateway) MessageThread(_ context.Context, request mail.MessageThreadRequest) (mail.MessageThread, error) {
	g.threadRequest = request
	g.threadCalls++
	if g.thread != nil {
		return *g.thread, nil
	}
	return mail.MessageThread{Ref: request.Ref, Messages: []mail.MessageSummary{{Ref: "thread-result"}}}, nil
}

func (g *catalogPagingGateway) GetMessage(context.Context, string) (mail.Message, error) {
	return g.message, nil
}

func newCatalogPagingGateway(count int) *catalogPagingGateway {
	gateway := &catalogPagingGateway{message: mail.Message{
		Summary: mail.MessageSummary{Ref: "msg_ref"}, ContentSource: "local", ContentComplete: true,
	}}
	for index := range count {
		gateway.accounts = append(gateway.accounts, mail.Account{
			Ref: fmt.Sprintf("account-%03d", index), Name: "same display name", State: "ok",
		})
		gateway.mailboxes = append(gateway.mailboxes, mail.Mailbox{
			Ref: fmt.Sprintf("mailbox-%03d", index), AccountRef: "account_scope", Name: "same display name",
			Path: []string{"same display path"},
		})
		gateway.message.Attachments = append(gateway.message.Attachments, mail.Attachment{
			ID: fmt.Sprintf("part.%03d", index), Name: "same display name",
		})
	}
	return gateway
}

func seedLinuxPagingAccounts(t *testing.T, count int) (*accounts.Store, []accounts.Account) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "cache"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	store := accounts.NewStore(paths)
	profiles := make([]accounts.Account, 0, count)
	for index := range count {
		address := fmt.Sprintf("catalog-%03d@example.com", index)
		profile, err := store.UpsertWithRetirement(t.Context(), accounts.Account{
			ID: fmt.Sprintf("AAAAAAAA-BBBB-4CCC-8DDD-%012X", index+1), DisplayName: "same display name", Enabled: true,
			PrimarySender: address, SenderAliases: []string{address},
			IMAP: &accounts.Endpoint{Host: "imap.example.com", Port: 993, TLSMode: accounts.TLSImplicit,
				Username: address, AuthMethod: accounts.AuthPassword, CredentialID: fmt.Sprintf("credential-%03d", index)},
		}, 0, nil)

		if err != nil {
			t.Fatal(err)
		}
		profiles = append(profiles, profile)
	}
	return store, profiles
}

func linuxPagingAccountRef(t *testing.T, profile accounts.Account) string {
	t.Helper()
	ref, err := mailref.EncodeAccount(profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func runListJSON(t *testing.T, service *mail.Service, args []string) (envelope, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, args, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatalf("decode %v response (code %d): %v; stdout=%s stderr=%s", args, code, err, stdout.String(), stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr for %v: %s", args, stderr.String())
	}
	return response, code
}

func responsePage(t *testing.T, response envelope) catalogPageMetadata {
	t.Helper()
	if response.Data.Page == nil {
		t.Fatal("list response omitted data.page")
	}
	var page catalogPageMetadata
	if err := json.Unmarshal(encodedPage(t, response.Data.Page), &page); err != nil {
		t.Fatalf("decode data.page: %v", err)
	}
	return page
}

func TestCatalogListsPageStableIdentitiesAboveTwoHundred(t *testing.T) {
	t.Run("accounts", func(t *testing.T) {
		linux := runtime.GOOS == "linux"
		pageLimit := 200
		var gateway *catalogPagingGateway
		var service *mail.Service
		var store *accounts.Store
		var profiles []accounts.Account
		if linux {
			// The native catalog accepts up to 128 profiles.
			pageLimit = 100
			store, profiles = seedLinuxPagingAccounts(t, pageLimit+5)
			service = mail.NewService(nil)
		} else {
			gateway = newCatalogPagingGateway(pageLimit + 5)
			gateway.accounts[pageLimit+4].State = "degraded"
			service = mail.NewService(gateway)
		}
		first, code := runListJSON(t, service, []string{"accounts", "list", "--limit", strconv.Itoa(pageLimit), "--json"})
		if code != 0 || first.Data.Accounts == nil || len(*first.Data.Accounts) != pageLimit {
			t.Fatalf("first account page: code=%d response=%+v", code, first.Data)
		}
		if first.Data.Complete == nil || *first.Data.Complete != linux {
			t.Fatal("account completeness was calculated from the page instead of the full catalog")
		}
		cursor := responsePage(t, first).NextCursor
		if cursor == "" || (*first.Data.Accounts)[0].Name != "same display name" {
			t.Fatalf("account cursor or duplicate display fixture is missing: %q", cursor)
		}
		secondRef := "account-200"
		if linux {
			profiles[0].DisplayName = "mutable account metadata"
			if _, err := store.UpsertWithRetirement(t.Context(), profiles[0], profiles[0].Revision, nil); err != nil {
				t.Fatal(err)
			}
			secondRef = linuxPagingAccountRef(t, profiles[pageLimit])
		} else {
			gateway.accounts[0].Name = "mutable account metadata"
		}
		second, code := runListJSON(t, service, []string{"accounts", "list", "--limit", "5", "--cursor", cursor, "--json"})
		if code != 0 || second.Data.Accounts == nil || len(*second.Data.Accounts) != 5 ||
			(*second.Data.Accounts)[0].Ref != secondRef || responsePage(t, second).NextCursor != "" {
			t.Fatalf("second account page: code=%d response=%+v", code, second.Data)
		}
	})

	t.Run("mailboxes", func(t *testing.T) {
		gateway := newCatalogPagingGateway(205)
		service := mail.NewService(gateway)
		first, code := runListJSON(t, service, []string{"mailboxes", "list", "--account", "account_scope", "--limit", "200", "--json"})
		if code != 0 || first.Data.Mailboxes == nil || len(*first.Data.Mailboxes) != 200 {
			t.Fatalf("first mailbox page: code=%d response=%+v", code, first.Data)
		}
		cursor := responsePage(t, first).NextCursor
		gateway.mailboxes[0].UnreadCount++
		second, code := runListJSON(t, service, []string{"mailboxes", "list", "--account", "account_scope", "--limit", "5", "--cursor", cursor, "--json"})
		if code != 0 || second.Data.Mailboxes == nil || len(*second.Data.Mailboxes) != 5 ||
			(*second.Data.Mailboxes)[0].Ref != "mailbox-200" || responsePage(t, second).NextCursor != "" {
			t.Fatalf("second mailbox page: code=%d response=%+v", code, second.Data)
		}
		wrongScope, code := runListJSON(t, service, []string{"mailboxes", "list", "--account", "another_account", "--cursor", cursor, "--json"})
		if code != 2 || wrongScope.Error == nil || wrongScope.Error.Code != "invalid_cursor" ||
			wrongScope.Error.Guidance == nil || wrongScope.Error.Guidance.Recovery.Instruction != "Restart this list without --cursor." {
			t.Fatalf("mailbox cursor escaped its account scope: code=%d error=%+v", code, wrongScope.Error)
		}
	})

	t.Run("attachments", func(t *testing.T) {
		gateway := newCatalogPagingGateway(205)
		service := mail.NewService(gateway)
		first, code := runListJSON(t, service, []string{"attachments", "list", "--ref", "msg_ref", "--limit", "200", "--json"})
		if code != 0 || first.Data.Attachments == nil || len(*first.Data.Attachments) != 200 {
			t.Fatalf("first attachment page: code=%d response=%+v", code, first.Data)
		}
		cursor := responsePage(t, first).NextCursor
		wrongScope, code := runListJSON(t, service, []string{"attachments", "list", "--ref", "another_message", "--cursor", cursor, "--json"})
		if code != 2 || wrongScope.Error == nil || wrongScope.Error.Code != "invalid_cursor" {
			t.Fatalf("attachment cursor escaped its message scope: code=%d error=%+v", code, wrongScope.Error)
		}
		second, code := runListJSON(t, service, []string{"attachments", "list", "--ref", "msg_ref", "--limit", "5", "--cursor", cursor, "--json"})
		if code != 0 || second.Data.Attachments == nil || len(*second.Data.Attachments) != 5 ||
			(*second.Data.Attachments)[0].ID != "part.200" || responsePage(t, second).NextCursor != "" {
			t.Fatalf("second attachment page: code=%d response=%+v", code, second.Data)
		}
	})
}

func BenchmarkPaginateCatalogSinglePage(b *testing.B) {
	items := make([]string, mail.MaximumPageLimit)
	for index := range items {
		items[index] = "mailbox-" + strconv.Itoa(index)
	}
	identity := func(value string) string { return value }
	b.ReportAllocs()
	for b.Loop() {
		page, next, err := paginateCatalog(items, mail.MaximumPageLimit, "", "mailboxes.list", "account", identity)
		if err != nil || len(page) != len(items) || next != "" {
			b.Fatalf("page %d next %q err %v", len(page), next, err)
		}
	}
}

// A catalog that fits one page without a cursor allocates only the duplicate
// check, never the identity slice that a digest would need.
func TestSinglePageCatalogAllocatesNoIdentitySlice(t *testing.T) {
	items := make([]string, 150)
	for index := range items {
		items[index] = "identity-" + strconv.Itoa(index)
	}
	identity := func(item string) string { return item }
	duplicateCheck := testing.AllocsPerRun(50, func() {
		seen := make(map[string]struct{}, len(items))
		for _, item := range items {
			seen[identity(item)] = struct{}{}
		}
	})
	singlePage := testing.AllocsPerRun(50, func() {
		page, next, err := paginateCatalog(items, 200, "", "accounts.list", "", identity)
		if err != nil || next != "" || len(page) != len(items) {
			t.Fatalf("single page = %d items, next %q, %v", len(page), next, err)
		}
	})
	if singlePage != duplicateCheck {
		t.Fatalf("single-page catalog allocations = %.0f; want %.0f, the duplicate check alone", singlePage, duplicateCheck)
	}
}

func TestCatalogCursorBindsCommand(t *testing.T) {
	service := mail.NewService(newCatalogPagingGateway(205))
	if runtime.GOOS == "linux" {
		seedLinuxPagingAccounts(t, 2)
	}
	first, code := runListJSON(t, service, []string{"accounts", "list", "--limit", "1", "--json"})
	if code != 0 {
		t.Fatalf("first page failed: %+v", first.Error)
	}
	cursor := responsePage(t, first).NextCursor
	if cursor == "" {
		t.Fatal("first account page omitted the cursor")
	}
	response, code := runListJSON(t, service, []string{"mailboxes", "list", "--cursor", cursor, "--json"})
	if code != 2 || response.Error == nil || response.Error.Code != "invalid_cursor" {
		t.Fatalf("account cursor was accepted by mailboxes.list: code=%d error=%+v", code, response.Error)
	}
}

func TestCatalogCursorRejectsChangedIdentityOrder(t *testing.T) {
	gateway := newCatalogPagingGateway(205)
	service := mail.NewService(gateway)
	limit := "200"
	var store *accounts.Store
	var profiles []accounts.Account
	if runtime.GOOS == "linux" {
		limit = "1"
		store, profiles = seedLinuxPagingAccounts(t, 3)
	}
	first, code := runListJSON(t, service, []string{"accounts", "list", "--limit", limit, "--json"})
	if code != 0 {
		t.Fatalf("first page failed: %+v", first.Error)
	}
	cursor := responsePage(t, first).NextCursor
	if cursor == "" {
		t.Fatal("first account page omitted the cursor")
	}
	if store != nil {
		// Profiles are never physically removed, so the test rewrites the
		// catalog file to move the first identity to the end.
		catalog, err := store.Load(t.Context())
		if err != nil || len(catalog.Accounts) != len(profiles) {
			t.Fatalf("catalog = %+v, %v", catalog, err)
		}
		catalog.Accounts = append(catalog.Accounts[1:], catalog.Accounts[0])
		catalog.Revision++
		payload, err := json.Marshal(catalog)
		if err != nil {
			t.Fatal(err)
		}
		paths, err := statepaths.Default()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.Config, "accounts.json"), payload, 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		gateway.accounts[0], gateway.accounts[1] = gateway.accounts[1], gateway.accounts[0]
	}
	changed, code := runListJSON(t, service, []string{"accounts", "list", "--limit", limit, "--cursor", cursor, "--json"})
	if code != 2 || changed.Error == nil || changed.Error.Code != "invalid_cursor" {
		t.Fatalf("changed identity order was accepted: code=%d response=%+v", code, changed)
	}
}

func TestListCommandsSharePageBoundsAndDefaults(t *testing.T) {
	commands := []struct {
		name      string
		commandID string
		args      []string
	}{
		{name: "accounts", commandID: "accounts.list", args: []string{"accounts", "list"}},
		{name: "mailboxes", commandID: "mailboxes.list", args: []string{"mailboxes", "list"}},
		{name: "attachments", commandID: "attachments.list", args: []string{"attachments", "list", "--ref", "msg_ref"}},
		{name: "messages", commandID: "messages.list", args: []string{"messages", "list", "--mailbox", "mailbox-000"}},
		{name: "thread", commandID: "messages.thread", args: []string{"messages", "thread", "--ref", "msg_ref"}},
		{name: "filter", commandID: "messages.filter", args: []string{"messages", "filter", "--read", "true"}},
		{name: "search", commandID: "messages.search", args: []string{"messages", "search", "--query", "needle"}},
		{name: "drafts", commandID: "drafts.list", args: []string{"drafts", "list"}},
	}
	for _, test := range commands {
		t.Run(test.name, func(t *testing.T) {
			flags := schemaFlagsByName(decodeTestCommandSchema(t, schemaForCommand(test.commandID)))
			limitFlag, exists := flags["--limit"]
			if !exists || limitFlag.Default != strconv.Itoa(mail.DefaultPageLimit) ||
				limitFlag.Minimum == nil || *limitFlag.Minimum != 1 ||
				limitFlag.Maximum == nil || *limitFlag.Maximum != mail.MaximumPageLimit ||
				!strings.Contains(limitFlag.Description, "1-200") {
				t.Fatalf("%s --limit schema = %+v", test.commandID, limitFlag)
			}
			maxBytesFlag, exists := flags["--max-bytes"]
			if !exists || maxBytesFlag.Default != strconv.FormatInt(defaultJSONOutputBytes, 10) ||
				maxBytesFlag.Minimum == nil || *maxBytesFlag.Minimum != 1 ||
				maxBytesFlag.Maximum == nil || *maxBytesFlag.Maximum != maximumJSONOutputBytes {
				t.Fatalf("%s --max-bytes schema = %+v", test.commandID, maxBytesFlag)
			}
			if runtime.GOOS == "linux" && test.name == "accounts" {
				seedLinuxPagingAccounts(t, 3)
			}
			for _, limit := range []struct {
				value string
				want  int
			}{{value: "", want: mail.DefaultPageLimit}, {value: "1", want: 1}, {value: "200", want: mail.MaximumPageLimit}} {
				gateway := newCatalogPagingGateway(205)
				service := mail.NewService(gateway)
				args := append([]string(nil), test.args...)
				if limit.value != "" {
					args = append(args, "--limit", limit.value)
				}
				args = append(args, "--json")
				response, code := runListJSON(t, service, args)
				if code != 0 || !response.OK {
					t.Fatalf("limit %q failed: code=%d error=%+v", limit.value, code, response.Error)
				}
				var observed int
				switch test.name {
				case "accounts", "mailboxes", "attachments", "drafts":
					observed = responsePage(t, response).Limit
				case "messages":
					observed = gateway.messageLimit
				case "thread":
					observed = gateway.threadRequest.Limit
				case "filter", "search":
					observed = gateway.searchLimit
				}
				if observed != limit.want {
					t.Fatalf("observed page limit = %d, want %d", observed, limit.want)
				}
			}
			for _, invalid := range []string{"0", "201"} {
				gateway := newCatalogPagingGateway(1)
				service := mail.NewService(gateway)
				args := append(append([]string(nil), test.args...), "--limit", invalid, "--json")
				response, code := runListJSON(t, service, args)
				if code != 2 || response.Error == nil || response.Error.Code != "invalid_argument" {
					t.Fatalf("invalid limit %s was accepted: code=%d error=%+v", invalid, code, response.Error)
				}
			}
		})
	}
}

func TestListOutputOverflowReturnsNoRowsOrContinuation(t *testing.T) {
	commands := []struct {
		name string
		args []string
	}{
		{name: "accounts", args: []string{"accounts", "list"}},
		{name: "mailboxes", args: []string{"mailboxes", "list"}},
		{name: "attachments", args: []string{"attachments", "list", "--ref", "msg_ref"}},
		{name: "messages", args: []string{"messages", "list", "--mailbox", "mailbox-000"}},
		{name: "thread", args: []string{"messages", "thread", "--ref", "msg_ref"}},
		{name: "filter", args: []string{"messages", "filter", "--read", "true"}},
		{name: "search", args: []string{"messages", "search", "--query", "needle"}},
	}
	for _, test := range commands {
		t.Run(test.name, func(t *testing.T) {
			if runtime.GOOS == "linux" && test.name == "accounts" {
				seedLinuxPagingAccounts(t, 3)
			}
			service := mail.NewService(newCatalogPagingGateway(3))
			args := append(append([]string(nil), test.args...), "--max-bytes", "1", "--json")
			response, code := runListJSON(t, service, args)
			if code != 1 || response.OK || response.Error == nil || response.Error.Code != "output_too_large" ||
				response.Data.Page != nil || strings.Contains(string(mustJSON(t, response)), "next_cursor") ||
				response.Error.Guidance == nil || response.Error.Guidance.Recovery.Action != mail.RecoveryCorrect ||
				!strings.Contains(response.Error.Guidance.Recovery.Instruction, "same incoming --cursor") {
				t.Fatalf("overflow returned a partial page or weak recovery: code=%d response=%+v", code, response)
			}
			switch test.name {
			case "accounts":
				if response.Data.Accounts != nil {
					t.Fatal("overflow returned account rows")
				}
			case "mailboxes":
				if response.Data.Mailboxes != nil {
					t.Fatal("overflow returned mailbox rows")
				}
			case "attachments":
				if response.Data.Attachments != nil {
					t.Fatal("overflow returned attachment rows")
				}
			case "thread":
				if response.Data.Thread != nil {
					t.Fatal("overflow returned thread rows")
				}
			}
			// Message rows are refused from their refs before encoding; catalog
			// lists are measured from the complete envelope.
			measured := outputSizeExact
			if test.name == "messages" || test.name == "thread" || test.name == "filter" || test.name == "search" {
				measured = outputSizeLowerBound
			}
			if response.Data.RequiredBytes == nil || *response.Data.RequiredBytes <= 1 ||
				response.Data.LimitBytes == nil || *response.Data.LimitBytes != 1 || response.Data.Measured != string(measured) {
				t.Fatalf("overflow size evidence = %+v", response.Data)
			}
		})
	}
}

func TestListOverflowRecoveryCanRetrySameIncomingCursor(t *testing.T) {
	gateway := newCatalogPagingGateway(205)
	service := mail.NewService(gateway)
	wantRef := "account-001"
	if runtime.GOOS == "linux" {
		_, profiles := seedLinuxPagingAccounts(t, 3)
		wantRef = linuxPagingAccountRef(t, profiles[1])
	}
	first, code := runListJSON(t, service, []string{"accounts", "list", "--limit", "1", "--json"})
	if code != 0 {
		t.Fatalf("first page failed: %+v", first.Error)
	}
	cursor := responsePage(t, first).NextCursor
	if cursor == "" {
		t.Fatal("first account page omitted the cursor")
	}
	args := []string{"accounts", "list", "--limit", "1", "--cursor", cursor, "--max-bytes", "1", "--json"}
	tooLarge, code := runListJSON(t, service, args)
	if code != 1 || tooLarge.Error == nil || tooLarge.Error.Code != "output_too_large" || tooLarge.Data.Page != nil {
		t.Fatalf("oversized continuation retained its page: code=%d response=%+v", code, tooLarge)
	}
	if tooLarge.Data.RequiredBytes == nil {
		t.Fatal("oversized continuation omitted required_bytes")
	}
	args[len(args)-2] = strconv.FormatInt(*tooLarge.Data.RequiredBytes, 10)
	retried, code := runListJSON(t, service, args)
	if code != 0 || retried.Data.Accounts == nil || len(*retried.Data.Accounts) != 1 ||
		(*retried.Data.Accounts)[0].Ref != wantRef || responsePage(t, retried).NextCursor == "" {
		t.Fatalf("same-cursor exact-budget retry failed: code=%d response=%+v", code, retried.Data)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal test response: %v", err)
	}
	return payload
}

func TestMessageThreadFieldProjection(t *testing.T) {
	manifest, outputs := fixtureOutputContracts(t)
	thread := mail.MessageThread{Ref: "seed", ConversationID: 42, Truncated: true, NextCursor: "newer", PrevCursor: "older",
		Messages: []mail.MessageSummary{
			{Ref: "first", Subject: "first subject", Sender: strings.Repeat("sender", 100), FlagsState: "unverified", EnrichmentError: "operation_timeout"},
			{Ref: "second", Subject: "second subject", Sender: "second sender", Read: true},
		}}
	gateway := &catalogPagingGateway{thread: &thread}
	service := mail.NewService(gateway)
	base := []string{"messages", "thread", "--ref", thread.Ref, "--cursor", "incoming", "--limit", "2", "--json"}
	fullBytes := 0
	for _, selection := range []string{"", "all", " Subject , read "} {
		t.Run("fields="+selection, func(t *testing.T) {
			args := append([]string(nil), base...)
			if selection != "" {
				args = append(args, "--fields", selection)
			}
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), service, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
				t.Fatalf("thread failed: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			validateCommandFixture(t, stdout.Bytes(), manifest, outputs)
			var response struct {
				Data struct {
					Thread     json.RawMessage `json:"thread"`
					Projection *projectionInfo `json:"projection"`
				}
			}
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			var projected mail.MessageThread
			if err := json.Unmarshal(response.Data.Thread, &projected); err != nil {
				t.Fatal(err)
			}
			if projected.Ref != thread.Ref || projected.ConversationID != 42 || !projected.Truncated ||
				projected.NextCursor != "newer" || projected.PrevCursor != "older" || len(projected.Messages) != 2 ||
				projected.Messages[0].Ref != "first" || projected.Messages[1].Ref != "second" ||
				gateway.threadRequest.Cursor != "incoming" || gateway.threadRequest.Limit != 2 {
				t.Fatalf("thread identity, order or pagination changed: %s", &stdout)
			}
			if selection == "" || selection == "all" {
				if !bytes.Equal(response.Data.Thread, mustJSON(t, thread)) {
					t.Fatalf("full summaries changed: %s", response.Data.Thread)
				}
				if selection == "" {
					fullBytes = stdout.Len()
					if response.Data.Projection != nil {
						t.Fatal("default output gained projection metadata")
					}
				}
				return
			}
			var members struct {
				Messages []map[string]json.RawMessage `json:"messages"`
			}
			if err := json.Unmarshal(response.Data.Thread, &members); err != nil {
				t.Fatal(err)
			}
			if len(members.Messages[0]) != 5 || len(members.Messages[1]) != 3 || string(members.Messages[0]["read"]) != "false" ||
				string(members.Messages[0]["flags_state"]) != `"unverified"` || string(members.Messages[0]["enrichment_error"]) != `"operation_timeout"` ||
				string(members.Messages[1]["read"]) != "true" || projected.Messages[0].Subject != thread.Messages[0].Subject ||
				response.Data.Projection == nil || response.Data.Projection.View != "custom" ||
				strings.Join(response.Data.Projection.Fields, ",") != "read,subject" {
				t.Fatalf("projection lost selected values/evidence or retained extra fields: %s", &stdout)
			}
			if stdout.Len() >= fullBytes {
				t.Fatalf("narrow fixture grew: full=%d projected=%d", fullBytes, stdout.Len())
			}
			t.Logf("thread fixture bytes including newline: default=%d projected=%d", fullBytes, stdout.Len())
			var finalized bytes.Buffer
			if code := FinalizeJSON(&finalized, args, stdout.Bytes(), 0, fmt.Errorf("cleanup failed")); code != 1 {
				t.Fatalf("cleanup code = %d", code)
			}
			validateCommandFixture(t, finalized.Bytes(), manifest, outputs)
			var after struct {
				Data struct{ Thread json.RawMessage }
			}
			if err := json.Unmarshal(finalized.Bytes(), &after); err != nil || !bytes.Equal(after.Data.Thread, response.Data.Thread) {
				t.Fatalf("cleanup changed projected thread: %v %s", err, &finalized)
			}
			for _, budget := range []int{stdout.Len(), stdout.Len() - 1} {
				boundedArgs := append(append([]string(nil), args...), "--max-bytes", strconv.Itoa(budget))
				bounded, code := runListJSON(t, service, boundedArgs)
				if budget == stdout.Len() {
					if code != 0 || bounded.Data.Thread == nil {
						t.Fatalf("exact projection budget failed: %+v", bounded)
					}
				} else if code != 1 || bounded.Error == nil || bounded.Error.Code != "output_too_large" || bounded.Data.Thread != nil ||
					bounded.Data.RequiredBytes == nil || *bounded.Data.RequiredBytes != int64(stdout.Len()) || bounded.Data.Measured != "exact" {
					t.Fatalf("overflow lost exact projected size or leaked rows: %+v", bounded)
				}
			}
		})
	}
	fields := schemaFlagsByName(decodeTestCommandSchema(t, schemaForCommand("messages.thread")))["--fields"]
	if !fields.TakesValue || strings.Join(fields.Values, ",") != strings.Join(projectionFieldNames(projectionTargetThreadPage), ",") {
		t.Fatalf("thread schema does not expose the thread page field registry: %+v", fields)
	}
}

func TestMessageThreadFieldsValidationAndHumanOutput(t *testing.T) {
	for _, fields := range []string{"", "content", "all,subject", "subject,subject", "--json"} {
		t.Run(fields, func(t *testing.T) {
			gateway := newCatalogPagingGateway(0)
			response, code := runListJSON(t, mail.NewService(gateway), []string{"messages", "thread", "--ref", "seed", "--fields", fields, "--json"})
			if code != 2 || response.Error == nil || response.Error.Code != "invalid_argument" || gateway.threadCalls != 0 {
				t.Fatalf("invalid selection reached retrieval: code=%d calls=%d response=%+v", code, gateway.threadCalls, response)
			}
		})
	}
	service := mail.NewService(newCatalogPagingGateway(0))
	var original, selected, stderr bytes.Buffer
	args := []string{"messages", "thread", "--ref", "seed"}
	if Run(context.Background(), service, args, &original, &stderr) != 0 ||
		Run(context.Background(), service, append(args, "--fields", "subject"), &selected, &stderr) != 0 ||
		!bytes.Equal(original.Bytes(), selected.Bytes()) || stderr.Len() != 0 {
		t.Fatalf("human output changed: before=%s after=%s stderr=%s", &original, &selected, &stderr)
	}
}

func TestMessageThreadProjectionPreservesEmptyCollection(t *testing.T) {
	for _, messages := range [][]mail.MessageSummary{nil, {}} {
		t.Run(string(mustJSON(t, messages)), func(t *testing.T) {
			thread := mail.MessageThread{Ref: "seed", Messages: messages}
			service := mail.NewService(&catalogPagingGateway{thread: &thread})
			var stdout, stderr bytes.Buffer
			if code := Run(context.Background(), service, []string{"messages", "thread", "--ref", "seed", "--fields", "ref", "--json"}, &stdout, &stderr); code != 0 {
				t.Fatalf("empty projection failed: code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			var response struct {
				Data struct {
					Thread struct{ Messages json.RawMessage }
				}
			}
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || !bytes.Equal(response.Data.Thread.Messages, mustJSON(t, messages)) {
				t.Fatalf("empty collection shape changed: %v %s", err, &stdout)
			}
		})
	}
}
