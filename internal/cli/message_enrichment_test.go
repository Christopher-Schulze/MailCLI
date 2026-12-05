package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"mailcli/internal/mail"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func captureOutputFixture(t *testing.T, service *mail.Service, args ...string) []byte {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, append(args, "--json"), &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("%v code=%d stdout=%s stderr=%s", args, code, &stdout, &stderr)
	}
	return stdout.Bytes()
}

func TestRealStorePageEnrichmentFlagMatrix(t *testing.T) {
	service := mail.NewService(goldenWorkflowStore(t))
	for _, command := range []string{"search", "list", "filter"} {
		for mask := 0; mask < 4; mask++ {
			t.Run(command+"/"+strconv.Itoa(mask), func(t *testing.T) {
				args := []string{"messages", command, "--limit", "2"}
				if mask&1 != 0 {
					args = append(args, "--with-threading")
				}
				if mask&2 != 0 {
					args = append(args, "--with-excerpt")
				}
				data := captureOutputFixture(t, service, args...)
				var result struct {
					Data struct {
						Page struct{ Messages []json.RawMessage }
					}
				}
				if err := json.Unmarshal(data, &result); err != nil {
					t.Fatal(err)
				}
				if len(result.Data.Page.Messages) != 2 {
					t.Fatalf("expected 2 real rows: %s", data)
				}
				for _, row := range result.Data.Page.Messages {
					var wrapped struct{ Summary json.RawMessage }
					if err := json.Unmarshal(row, &wrapped); err != nil {
						t.Fatal(err)
					}
					if wrapped.Summary != nil {
						row = wrapped.Summary
					}
					var summary mail.MessageSummary
					if err := json.Unmarshal(row, &summary); err != nil {
						t.Fatal(err)
					}
					if summary.ThreadingComplete != (mask&1 != 0) || (summary.From.Address != "") != (mask&1 != 0) || summary.ExcerptComplete != (mask&2 != 0) || (summary.Excerpt != "") != (mask&2 != 0) {
						t.Fatalf("mask=%d row=%s", mask, row)
					}
					threadingKeys := strings.Contains(string(row), `"in_reply_to"`) || strings.Contains(string(row), `"references"`) ||
						strings.Contains(string(row), `"threading_complete"`) || strings.Contains(string(row), `"from"`)
					excerptKeys := strings.Contains(string(row), `"excerpt"`) || strings.Contains(string(row), `"excerpt_source"`)
					if threadingKeys != (mask&1 != 0) || excerptKeys != (mask&2 != 0) {
						t.Fatalf("mask=%d has unrequested or missing enrichment keys: %s", mask, row)
					}
					if mask&1 != 0 && (summary.InReplyTo == nil || summary.References == nil) {
						t.Fatalf("null metadata arrays: %s", row)
					}
				}
			})
		}
	}
}

func TestPageFieldsRequireTheirEnrichmentFlag(t *testing.T) {
	service := mail.NewService(goldenWorkflowStore(t))
	var list struct {
		Data struct {
			Page struct {
				Messages []struct {
					Ref string `json:"ref"`
				}
			}
		}
	}
	if err := json.Unmarshal(captureOutputFixture(t, service, "messages", "list", "--limit", "1"), &list); err != nil || len(list.Data.Page.Messages) != 1 {
		t.Fatalf("seed list: %v %+v", err, list)
	}
	ref := list.Data.Page.Messages[0].Ref
	rejected := []struct {
		name string
		args []string
		want string
	}{
		{"list threading key without flag", []string{"messages", "list", "--fields", "sender,in_reply_to"}, "--fields in_reply_to requires --with-threading"},
		{"filter excerpt key with the other flag", []string{"messages", "filter", "--with-threading", "--fields", "excerpt"}, "--fields excerpt requires --with-excerpt"},
		{"search threading key with the other flag", []string{"messages", "search", "--with-excerpt", "--fields", "threading_complete"}, "--fields threading_complete requires --with-threading"},
		{"list from without flag", []string{"messages", "list", "--fields", "from"}, "--fields from requires --with-threading"},
		{"thread offers no enrichment", []string{"messages", "thread", "--ref", ref, "--fields", "references"}, `unknown thread page field "references"`},
	}
	for _, test := range rejected {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Run(context.Background(), service, append(test.args, "--json"), &stdout, &stderr)
			var response struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code == 0 ||
				response.Error.Code != "invalid_argument" || !strings.Contains(response.Error.Message, test.want) {
				t.Fatalf("code=%d stdout=%s stderr=%s err=%v", code, &stdout, &stderr, err)
			}
		})
	}
	accepted := []struct {
		name string
		args []string
		key  string
	}{
		{"all without flags", []string{"messages", "list", "--limit", "1", "--fields", "all"}, `"subject"`},
		{"threading key with its flag", []string{"messages", "list", "--limit", "1", "--with-threading", "--fields", "in_reply_to"}, `"in_reply_to"`},
		{"excerpt key with its flag", []string{"messages", "search", "--limit", "1", "--with-excerpt", "--fields", "excerpt_source"}, `"excerpt_source"`},
	}
	for _, test := range accepted {
		t.Run(test.name, func(t *testing.T) {
			if data := captureOutputFixture(t, service, test.args...); !bytes.Contains(data, []byte(test.key)) {
				t.Fatalf("missing %s: %s", test.key, data)
			}
		})
	}
}

// Every --fields value a page schema publishes must run, given only the
// enrichment flag its group requires.
func TestPageSchemaFieldValuesRunWithTheirEnrichmentFlag(t *testing.T) {
	service := mail.NewService(goldenWorkflowStore(t))
	var list struct {
		Data struct {
			Page struct {
				Messages []struct {
					Ref string `json:"ref"`
				}
			}
		}
	}
	if err := json.Unmarshal(captureOutputFixture(t, service, "messages", "list", "--limit", "1"), &list); err != nil || len(list.Data.Page.Messages) != 1 {
		t.Fatalf("seed list: %v %+v", err, list)
	}
	requiredFlag := map[string]string{
		"from": "--with-threading", "in_reply_to": "--with-threading", "references": "--with-threading", "threading_complete": "--with-threading",
		"excerpt": "--with-excerpt", "excerpt_complete": "--with-excerpt", "excerpt_source": "--with-excerpt",
	}
	for _, command := range []string{"list", "filter", "search", "thread"} {
		schema := decodeTestCommandSchema(t, schemaForCommand("messages."+command))
		values := schemaFlagsByName(schema)["--fields"].Values
		if len(values) == 0 {
			t.Fatalf("messages.%s schema publishes no --fields values", command)
		}
		if command != "thread" && !schemaHasFlagConstraint(schema, "conditional", []string{"--fields", "--with-threading", "--with-excerpt"}) {
			t.Fatalf("messages.%s schema omits the enrichment field constraint: %+v", command, schema.Constraints)
		}
		for _, value := range values {
			t.Run(command+"/"+value, func(t *testing.T) {
				args := []string{"messages", command, "--limit", "1", "--fields", value}
				if command == "thread" {
					args = append(args, "--ref", list.Data.Page.Messages[0].Ref)
				}
				if flag := requiredFlag[value]; flag != "" {
					args = append(args, flag)
				}
				captureOutputFixture(t, service, args...)
			})
		}
	}
}

func TestRealStoreMessageExcerptAndOrderedHeaders(t *testing.T) {
	service := mail.NewService(goldenWorkflowStore(t))
	list := captureOutputFixture(t, service, "messages", "list", "--limit", "1")
	var page struct {
		Data struct{ Page mail.MessagePage }
	}
	if err := json.Unmarshal(list, &page); err != nil {
		t.Fatal(err)
	}
	ref := page.Data.Page.Messages[0].Ref
	data := captureOutputFixture(t, service, "messages", "get", "--ref", ref, "--fields", "summary,excerpt", "--excerpt-length", "7")
	var result struct {
		Data struct {
			Message struct {
				Summary         mail.MessageSummary
				Excerpt         string
				ExcerptComplete bool   `json:"excerpt_complete"`
				ExcerptSource   string `json:"excerpt_source"`
				Content         *string
			}
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	message := result.Data.Message
	if message.Excerpt != "Actual " && message.Excerpt != "Actual" {
		t.Fatalf("excerpt=%q", message.Excerpt)
	}
	if utf8.RuneCountInString(message.Excerpt) > 7 || !message.ExcerptComplete || message.ExcerptSource != "local" || message.Content != nil || !message.Summary.ThreadingComplete {
		t.Fatalf("bad excerpt contract: %s", data)
	}
	headers := captureOutputFixture(t, service, "messages", "get", "--ref", ref, "--fields", "header_fields")
	if !strings.Contains(string(headers), `"header_fields":[{"name":"From"`) {
		t.Fatalf("ordered headers=%s", headers)
	}
}

type enrichmentProbeGateway struct {
	testGateway
	calls       int
	lastRefs    []string
	lastRequest mail.MessageEnrichmentRequest
}

func (g *enrichmentProbeGateway) EnrichMessages(_ context.Context, refs []string, request mail.MessageEnrichmentRequest) ([]mail.MessageSummary, error) {
	g.calls++
	g.lastRefs = append([]string(nil), refs...)
	g.lastRequest = request
	summaries := make([]mail.MessageSummary, len(refs))
	for index, ref := range refs {
		summaries[index] = mail.MessageSummary{MessageID: "<" + ref + "@example.com>", ThreadingComplete: request.Threading}
		if request.Excerpt {
			summaries[index].Excerpt, summaries[index].ExcerptSource = "text", mail.ExcerptSourceLocal
		}
	}
	return summaries, nil
}

func enrichmentProbeRows(count int, size int64) []*mail.MessageSummary {
	rows := make([]*mail.MessageSummary, count)
	for index := range rows {
		rows[index] = &mail.MessageSummary{Ref: "row" + strconv.Itoa(index), Size: size}
	}
	return rows
}

func TestEnrichSummariesKeepsOrderInOnePageRequest(t *testing.T) {
	gateway := &enrichmentProbeGateway{}
	rows := enrichmentProbeRows(12, 1024)
	request := mail.MessageEnrichmentRequest{Threading: true, ExcerptLength: mail.DefaultExcerptLength}
	if err := enrichSummaries(context.Background(), context.Background(), mail.NewService(gateway), rows, request); err != nil {
		t.Fatal(err)
	}
	for index, row := range rows {
		if row.MessageID != "<row"+strconv.Itoa(index)+"@example.com>" || !row.ThreadingComplete || row.EnrichmentError != "" {
			t.Fatalf("row %d = %+v", index, row)
		}
	}
	if gateway.calls != 1 || len(gateway.lastRefs) != len(rows) {
		t.Fatalf("gateway calls = %d with %d refs, want one call with %d refs", gateway.calls, len(gateway.lastRefs), len(rows))
	}
}

func TestEnrichSummariesPassesThePageSourceBudgetAndEveryRow(t *testing.T) {
	for _, test := range []struct {
		name       string
		request    mail.MessageEnrichmentRequest
		wantBudget int64
	}{
		{"excerpt", mail.MessageEnrichmentRequest{Excerpt: true, ExcerptLength: mail.DefaultExcerptLength}, enrichmentPageSourceBytes},
		{"threading and excerpt", mail.MessageEnrichmentRequest{Threading: true, Excerpt: true, ExcerptLength: mail.DefaultExcerptLength}, enrichmentPageSourceBytes},
		{"threading only", mail.MessageEnrichmentRequest{Threading: true, ExcerptLength: mail.DefaultExcerptLength}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := enrichmentProbeRows(40, mail.MaximumExcerptSourceBytes)
			gateway := &enrichmentProbeGateway{}
			if err := enrichSummaries(context.Background(), context.Background(), mail.NewService(gateway), rows, test.request); err != nil {
				t.Fatal(err)
			}
			if gateway.calls != 1 || len(gateway.lastRefs) != len(rows) {
				t.Fatalf("gateway calls = %d with %d refs, want one call with all %d rows", gateway.calls, len(gateway.lastRefs), len(rows))
			}
			if gateway.lastRequest.ExcerptSourceBudget != test.wantBudget {
				t.Fatalf("budget = %d, want %d", gateway.lastRequest.ExcerptSourceBudget, test.wantBudget)
			}
			for index, row := range rows {
				if row.EnrichmentError != "" || (test.request.Threading && !row.ThreadingComplete) {
					t.Fatalf("row %d = %+v", index, row)
				}
			}
		})
	}
}

// --excerpt-length carries one contract in every help text and schema: it
// takes effect only when an excerpt is requested, and alone it is valid.
func TestExcerptLengthCarriesOneContractEverywhere(t *testing.T) {
	for _, command := range []string{"get", "search", "filter", "list"} {
		var stdout, stderr bytes.Buffer
		Run(context.Background(), newTestService(), []string{"messages", command, "--help"}, &stdout, &stderr)
		if help := strings.Join(strings.Fields(stdout.String()+stderr.String()), " "); !strings.Contains(strings.ToLower(help), strings.ToLower(excerptLengthContract)) {
			t.Fatalf("messages %s help lacks the excerpt-length contract: %s", command, help)
		}
		var schema struct {
			Flags []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"flags"`
		}
		source, err := commandSchemaFiles.ReadFile("schemas/messages." + command + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(source, &schema); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, flag := range schema.Flags {
			if flag.Name == "--excerpt-length" {
				found = flag.Description == excerptLengthContract
			}
		}
		if !found {
			t.Fatalf("messages.%s schema --excerpt-length description differs from the help contract", command)
		}
	}
	if output := captureOutputFixture(t, newTestService(), "messages", "list", "--excerpt-length", "50"); bytes.Contains(output, []byte(`"excerpt"`)) {
		t.Fatalf("an unrequested excerpt appeared: %s", output)
	}
}

type threadingHeaderGateway struct {
	testGateway
	headers string
}

func (g *threadingHeaderGateway) GetMessage(context.Context, string) (mail.Message, error) {
	return mail.Message{Summary: mail.MessageSummary{Ref: "msg_ref", Sender: "unchanged"}, Headers: g.headers}, nil
}

func TestGetProjectionRetainsPartialThreadingEvidence(t *testing.T) {
	for _, test := range []struct{ name, headers string }{
		{"discarded spans", "From: First <Local@EXAMPLE.COM>\r\nReferences: lost <a@b> between <c@d> trailing\r\n"},
		{"malformed later sender", "From: First <Local@EXAMPLE.COM>\r\nFrom: malformed\r\nReferences: <a@b> <c@d>\r\n"},
		{"ambiguous sender", "From: First <Local@EXAMPLE.COM>, other@example.com\r\nReferences: <a@b> <c@d>\r\n"},
	} {
		for _, fields := range []string{"summary", "summary,header_fields"} {
			t.Run(test.name+"/"+fields, func(t *testing.T) {
				service := mail.NewService(&threadingHeaderGateway{headers: test.headers + "\r\n"})
				data := captureOutputFixture(t, service, "messages", "get", "--ref", "msg_ref", "--fields", fields)
				var response struct {
					OK   bool `json:"ok"`
					Data struct {
						Message struct {
							Summary struct {
								Complete   *bool          `json:"threading_complete"`
								References []string       `json:"references"`
								InReplyTo  []string       `json:"in_reply_to"`
								From       mail.Recipient `json:"from"`
								Sender     string         `json:"sender"`
							}
						}
					}
				}
				if err := json.Unmarshal(data, &response); err != nil {
					t.Fatal(err)
				}
				summary := response.Data.Message.Summary
				if !response.OK || summary.Complete == nil || *summary.Complete || len(summary.References) != 2 || summary.References[0] != "<a@b>" || summary.References[1] != "<c@d>" || summary.InReplyTo == nil || len(summary.InReplyTo) != 0 || summary.From != (mail.Recipient{Name: "First", Address: "Local@example.com"}) || summary.Sender != "unchanged" {
					t.Fatalf("partial metadata lost or overstated: %s", data)
				}
			})
		}
	}
}
