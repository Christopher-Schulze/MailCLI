package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

func TestDraftListCLIContinuationAndErrors(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	var want []string
	for range 3 {
		draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
			To: []mail.Recipient{{Address: "recipient@example.com"}}, Subject: "Listed", Body: strings.Repeat("private", 10000),
		}})
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, draft.Ref)
	}
	sort.Strings(want)
	var refs []string
	var cursor, revision string
	for pageNumber := range 2 {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), service, []string{"drafts", "list", "--limit", "2", "--cursor", cursor, "--json"}, &stdout, &stderr)
		var response struct {
			OK   bool `json:"ok"`
			Data struct {
				Drafts []draftListEntry     `json:"drafts"`
				Page   mail.DraftPagination `json:"page"`
			} `json:"data"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 0 || !response.OK || stderr.Len() != 0 {
			t.Fatalf("code=%d, decode=%v, stdout=%s, stderr=%s", code, err, stdout.String(), stderr.String())
		}
		if len(response.Data.Drafts) != 2-pageNumber || response.Data.Page.Limit != 2 || strings.Contains(stdout.String(), "private") {
			t.Fatalf("incorrect or unredacted page: %s", stdout.String())
		}
		if pageNumber == 0 {
			revision = response.Data.Page.Revision
		}
		if revision == "" || response.Data.Page.Revision != revision {
			t.Fatal("page revision missing or changed")
		}
		cursor = response.Data.Page.NextCursor
		if (cursor == "") != (pageNumber == 1) {
			t.Fatal("continuation does not describe remaining records")
		}
		for _, draft := range response.Data.Drafts {
			refs = append(refs, draft.Ref)
		}
	}
	if !slices.Equal(refs, want) {
		t.Fatalf("CLI refs=%v, want=%v", refs, want)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), service, []string{"drafts", "list", "--limit", "1"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "next_cursor\t") {
		t.Fatalf("human continuation: code=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestDraftJSONOutputKeepsHTMLCharactersLiteral(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "recipient@example.com"}}, Subject: "<b>&</b>", Body: "<p><b>&</b></p>", BodyFormat: mail.DraftBodyHTML,
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"drafts", "list", "--json"},
		{"drafts", "preview", "--ref", draft.Ref, "--json"},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), service, args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v: code=%d, stdout=%s, stderr=%s", args, code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), `"subject":"<b>&</b>"`) || strings.Contains(stdout.String(), `\`+`u00`) {
			t.Fatalf("%v escaped HTML characters: %s", args, stdout.String())
		}
	}
}

func TestDraftListCLIRejectsInvalidAndCanceledRequests(t *testing.T) {
	for _, test := range []struct {
		name   string
		args   []string
		cancel bool
		code   int
		error  string
	}{
		{"zero limit", []string{"--limit", "0"}, false, 2, "invalid_argument"},
		{"negative limit", []string{"--limit", "-1"}, false, 2, "invalid_argument"},
		{"excessive limit", []string{"--limit", "201"}, false, 2, "invalid_argument"},
		{"malformed limit", []string{"--limit", "nope"}, false, 2, "invalid_argument"},
		{"malformed cursor", []string{"--cursor", "wrong"}, false, 2, "invalid_cursor"},
		{"canceled", nil, true, 1, "draft_operation_canceled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "absent")
			service := mail.NewServiceWithTransport(nil, root, mail.SendTransport{})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancel {
				cancel()
			}
			var stdout, stderr bytes.Buffer
			args := append([]string{"drafts", "list", "--json"}, test.args...)
			code := Run(ctx, service, args, &stdout, &stderr)
			var response envelope
			if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != test.code || response.OK || response.Error == nil || response.Error.Code != test.error || stderr.Len() != 0 {
				t.Fatalf("code=%d, decode=%v, stdout=%s, stderr=%s", code, err, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(root); !os.IsNotExist(err) {
				t.Fatalf("rejected command touched storage: %v", err)
			}
		})
	}
}

func TestDraftListFieldsRejectFixedCoreAndReportAllowedSelectors(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "absent"), mail.SendTransport{})
	want := "--fields contains unknown draft list field \"ref\"; allowed fields: " + strings.Join(projectionFieldNames(projectionTargetDraftList), ", ")
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{"drafts", "list", "--fields", "ref", "--json"}, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 2 || response.OK || response.Error == nil ||
		response.Error.Code != "invalid_argument" || response.Error.Message != want || stderr.Len() != 0 {
		t.Fatalf("fixed field selector: code=%d, decode=%v, stdout=%s, stderr=%s", code, err, stdout.String(), stderr.String())
	}
}

func TestDraftListCLIShowsRecordErrorsWithoutLeakingContent(t *testing.T) {
	root := t.TempDir()
	ref := "draft_000000000000000000000000"
	if err := os.WriteFile(filepath.Join(root, ref+".json"), []byte(`{"body":"private\q"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	service := mail.NewServiceWithTransport(nil, root, mail.SendTransport{})
	for _, args := range [][]string{{"drafts", "list"}, {"drafts", "list", "--json"}} {
		var stdout, stderr bytes.Buffer
		if code := Run(context.Background(), service, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("code=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), ref) || !strings.Contains(stdout.String(), "invalid escape") || strings.Contains(stdout.String(), "private") {
			t.Fatalf("record error absent or content leaked: %s", stdout.String())
		}
		// Unknown metadata is omitted, never shown as year 0001 or a huge age.
		if strings.Contains(stdout.String(), "0001-01-01") || strings.Contains(stdout.String(), "106751") {
			t.Fatalf("record error shows zero metadata: %s", stdout.String())
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), service, []string{"drafts", "list", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	var response struct {
		Data struct {
			Drafts []map[string]json.RawMessage `json:"drafts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || len(response.Data.Drafts) != 1 {
		t.Fatalf("decode %s: %v", stdout.String(), err)
	}
	keys := slices.Sorted(maps.Keys(response.Data.Drafts[0]))
	if !slices.Equal(keys, []string{"ref", "state_error"}) {
		t.Fatalf("error row fields = %v", keys)
	}
}

func TestDraftListSchemaBoundsMatchExecutable(t *testing.T) {
	schema := decodeTestCommandSchema(t, schemaForCommand("drafts.list"))
	flags := schemaFlagsByName(schema)
	limit := flags["--limit"]
	maxBytes := flags["--max-bytes"]
	fields := flags["--fields"]
	if limit.Default != strconv.Itoa(mail.DefaultDraftListLimit) || limit.Minimum == nil || *limit.Minimum != 1 || limit.Maximum == nil || *limit.Maximum != int64(mail.MaximumDraftListLimit) || flags["--cursor"].ValueType != "cursor" ||
		maxBytes.Default != strconv.FormatInt(defaultJSONOutputBytes, 10) || maxBytes.Minimum == nil || *maxBytes.Minimum != 1 || maxBytes.Maximum == nil || *maxBytes.Maximum != maximumJSONOutputBytes ||
		fields.ValueType != "field_list" || !slices.Equal(fields.Values, projectionFieldNames(projectionTargetDraftList)) {
		t.Fatalf("incomplete pagination schema: %+v", schema)
	}
	previewFlags := schemaFlagsByName(decodeTestCommandSchema(t, schemaForCommand("drafts.preview")))
	previewMaxBytes := previewFlags["--max-bytes"]
	if previewMaxBytes.Default != strconv.FormatInt(defaultJSONOutputBytes, 10) || previewMaxBytes.Minimum == nil || *previewMaxBytes.Minimum != 1 || previewMaxBytes.Maximum == nil || *previewMaxBytes.Maximum != maximumJSONOutputBytes {
		t.Fatalf("incomplete preview output schema: %+v", previewFlags)
	}
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{"drafts", "list", "--limit", strconv.FormatInt(*limit.Maximum, 10), "--json"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("published limit rejected: code=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
	}
}

func TestDraftListCustomFieldsPreserveReviewAndCursorState(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	wantRefs := make([]string, 0, 3)
	for index := range 3 {
		draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
			To:      []mail.Recipient{{Address: "recipient" + strconv.Itoa(index) + "@example.com"}},
			Subject: "Reviewed " + strconv.Itoa(index), Body: "complete body",
		}})
		if err != nil {
			t.Fatal(err)
		}
		wantRefs = append(wantRefs, draft.Ref)
	}
	sort.Strings(wantRefs)
	cursor := ""
	var revision string
	var refs []string
	for pageNumber := range 2 {
		var stdout, stderr bytes.Buffer
		args := []string{"drafts", "list", "--limit", "2", "--fields", "age_days", "--cursor", cursor, "--json"}
		if code := Run(context.Background(), service, args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("code=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
		}
		var response envelope
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || !response.OK || response.Data.Projection == nil || response.Data.Projection.View != "custom" || response.Data.Drafts == nil {
			t.Fatalf("invalid projected page: decode=%v response=%+v output=%s", err, response, stdout.String())
		}
		if len(*response.Data.Drafts) != 2-pageNumber || response.Data.Page == nil {
			t.Fatalf("projection lost page metadata or refs: %s", stdout.String())
		}
		var pagination mail.DraftPagination
		if err := json.Unmarshal(encodedPage(t, response.Data.Page), &pagination); err != nil || pagination.Limit != 2 || pagination.Revision == "" {
			t.Fatalf("invalid projected pagination: %v %+v", err, pagination)
		}
		if pageNumber == 0 {
			revision = pagination.Revision
			var allOutput, allStderr bytes.Buffer
			allArgs := []string{"drafts", "list", "--limit", "2", "--fields", "all", "--json"}
			if code := Run(context.Background(), service, allArgs, &allOutput, &allStderr); code != 0 || allStderr.Len() != 0 {
				t.Fatalf("all-fields listing failed: code=%d, stdout=%s, stderr=%s", code, allOutput.String(), allStderr.String())
			}
			if stdout.Len() >= allOutput.Len() {
				t.Fatalf("optional projection did not reduce JSON bytes: age_days=%d all=%d", stdout.Len(), allOutput.Len())
			}
			t.Logf("draft-list projection bytes: age_days=%d, all=%d, omitted optional fields save=%d", stdout.Len(), allOutput.Len(), allOutput.Len()-stdout.Len())
		}
		if pagination.Revision != revision || (pagination.NextCursor == "") != (pageNumber == 1) {
			t.Fatalf("projection changed listing continuation: %+v", pagination)
		}
		for _, draft := range *response.Data.Drafts {
			refs = append(refs, draft.Ref)
		}
		if !strings.Contains(stdout.String(), `"subject":"Reviewed `) || !strings.Contains(stdout.String(), `"to":[`) ||
			!strings.Contains(stdout.String(), `"ever_sent":false`) || !strings.Contains(stdout.String(), `"age_days":`) ||
			strings.Contains(stdout.String(), `"created_at"`) || strings.Contains(stdout.String(), `"updated_at"`) {
			t.Fatalf("custom fields hid review state or retained omitted timestamps: %s", stdout.String())
		}
		cursor = pagination.NextCursor
	}
	if !slices.Equal(refs, wantRefs) {
		t.Fatalf("projected refs=%v, want=%v", refs, wantRefs)
	}
}

func TestDraftListBudgetPreservesDefaultPayloadAndExactBoundary(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	draft, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
		To: []mail.Recipient{{Address: "recipient@example.com"}}, Subject: "Stable payload", Body: "body",
	}})
	if err != nil {
		t.Fatal(err)
	}
	page, err := service.ListDrafts(context.Background(), mail.ListDraftsRequest{Limit: mail.DefaultDraftListLimit})
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), service, []string{"drafts", "list", "--json"}, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("default listing failed: code=%d, stdout=%s, stderr=%s", code, stdout.String(), stderr.String())
	}
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || !response.OK || response.Data.Projection != nil || response.Data.Drafts == nil || len(*response.Data.Drafts) != 1 {
		t.Fatalf("default payload shape changed: decode=%v output=%s", err, stdout.String())
	}
	if (*response.Data.Drafts)[0].Ref != draft.Ref || (*response.Data.Drafts)[0].Subject != draft.Subject {
		t.Fatalf("default summary changed: %+v", (*response.Data.Drafts)[0])
	}
	entries := []draftListEntry{{DraftSummary: page.Drafts[0], AgeDays: (*response.Data.Drafts)[0].AgeDays}}
	want := &bytes.Buffer{}
	if code := writeSuccess(want, "drafts.list", responseData{Drafts: &entries, Page: page.Pagination}); code != 0 || !bytes.Equal(stdout.Bytes(), want.Bytes()) {
		t.Fatalf("default JSON payload changed:\ngot  %s\nwant %s", stdout.String(), want.String())
	}

	largeArgs := []string{"drafts", "list", "--json", "--max-bytes", strconv.FormatInt(maximumJSONOutputBytes, 10)}
	stdout.Reset()
	if code := Run(context.Background(), service, largeArgs, &stdout, &stderr); code != 0 {
		t.Fatalf("large budget listing failed: code=%d, stdout=%s", code, stdout.String())
	}
	boundaryArgs := []string{"drafts", "list", "--json", "--max-bytes", strconv.Itoa(stdout.Len())}
	boundary := append([]byte(nil), stdout.Bytes()...)
	stdout.Reset()
	if code := Run(context.Background(), service, boundaryArgs, &stdout, &stderr); code != 0 || !bytes.Equal(stdout.Bytes(), boundary) {
		t.Fatalf("exact output boundary rejected: code=%d, output=%s", code, stdout.String())
	}
	boundaryArgs[len(boundaryArgs)-1] = strconv.Itoa(len(boundary) - 1)
	limitBelowBoundary := boundaryArgs[len(boundaryArgs)-1]
	stdout.Reset()
	if code := Run(context.Background(), service, boundaryArgs, &stdout, &stderr); code != 1 || json.Unmarshal(stdout.Bytes(), &response) != nil || response.OK || response.Error == nil || response.Error.Code != "output_too_large" {
		t.Fatalf("one-byte-over response lacks structured recovery: code=%d, stdout=%s", code, stdout.String())
	}
	if response.Error.Guidance == nil || response.Error.Guidance.Recovery.Action != mail.RecoveryCorrect ||
		response.Error.Guidance.Recovery.Command != "drafts.list" ||
		!slices.Equal(response.Error.Guidance.Recovery.Args, []string{
			"--limit", strconv.Itoa(max(1, mail.DefaultDraftListLimit/2)), "--max-bytes", limitBelowBoundary, "--json",
		}) {
		t.Fatalf("one-byte-over recovery = %+v", response.Error.Guidance)
	}
	assertOutputSizeEvidence(t, response, int64(len(boundary)), int64(len(boundary)-1), string(outputSizeExact))
}

func TestDraftListOverflowRecoveryPreservesArguments(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	for index := range 80 {
		_, err := service.CreateDraftContext(context.Background(), mail.CreateDraftRequest{Input: mail.DraftInput{
			To:      []mail.Recipient{{Address: "recipient" + strconv.Itoa(index) + "@example.com"}},
			Subject: strings.Repeat("s", 32000), Body: "",
		}})
		if err != nil {
			t.Fatalf("create long summary %d: %v", index, err)
		}
	}
	firstPage, err := service.ListDrafts(context.Background(), mail.ListDraftsRequest{Limit: 40})
	if err != nil || firstPage.Pagination.NextCursor == "" {
		t.Fatalf("first page did not provide a continuation cursor: page=%+v error=%v", firstPage.Pagination, err)
	}
	var stdout, stderr bytes.Buffer
	const maxBytes = "1100000"
	args := []string{
		"drafts", "list", "--limit", "40", "--cursor", firstPage.Pagination.NextCursor,
		"--fields", "age_days", "--max-bytes", maxBytes, "--json",
	}
	code := Run(context.Background(), service, args, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || response.OK || response.Error == nil || response.Error.Code != "output_too_large" ||
		response.Data.Drafts != nil || response.Data.Page != nil || stderr.Len() != 0 {
		t.Fatalf("oversized page returned summaries or pagination: code=%d decode=%v output=%s stderr=%s", code, err, stdout.String(), stderr.String())
	}
	if response.Error.Guidance == nil {
		t.Fatalf("oversized page omitted structured guidance: %+v", response.Error)
	}
	wantArgs := []string{
		"--limit", "20", "--cursor", firstPage.Pagination.NextCursor,
		"--fields", "age_days", "--max-bytes", maxBytes, "--json",
	}
	recovery := response.Error.Guidance.Recovery
	if recovery.Action != mail.RecoveryCorrect || recovery.Command != "drafts.list" || !slices.Equal(recovery.Args, wantArgs) || recovery.Instruction != "" {
		t.Fatalf("recovery = %+v, want smaller page preserving caller options %v", recovery, wantArgs)
	}
	for _, forbidden := range []string{"67108864", "64 MiB", "--export", "inspect/export", "retry with"} {
		if strings.Contains(response.Error.Message, forbidden) {
			t.Fatalf("overflow message contains obsolete advice %q: %q", forbidden, response.Error.Message)
		}
	}
	if strings.Contains(response.Error.Message, "\n") || strings.Contains(response.Error.Message, ";") {
		t.Fatalf("overflow message is not one sentence: %q", response.Error.Message)
	}
	if response.Data.RequiredBytes == nil {
		t.Fatalf("overflow response omitted required_bytes: %+v", response.Data)
	}
	assertOutputSizeEvidence(t, response, *response.Data.RequiredBytes, int64(1100000), string(outputSizeExact))
}

func TestDraftListLimitOneOverflowHasNoIdenticalRetry(t *testing.T) {
	service := mail.NewServiceWithTransport(nil, filepath.Join(t.TempDir(), "drafts"), mail.SendTransport{})
	var stdout, stderr bytes.Buffer
	code := Run(context.Background(), service, []string{"drafts", "list", "--limit", "1", "--max-bytes", "1", "--json"}, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || code != 1 || response.OK || response.Error == nil ||
		response.Error.Code != "output_too_large" || response.Error.Guidance == nil ||
		response.Data.Page != nil || stderr.Len() != 0 {
		t.Fatalf("oversized minimum page was not reported: code=%d decode=%v output=%s stderr=%s", code, err, stdout.String(), stderr.String())
	}
	recovery := response.Error.Guidance.Recovery
	if recovery.Action != mail.RecoveryCorrect || recovery.Command != "" || len(recovery.Args) != 0 ||
		!strings.Contains(recovery.Instruction, "minimum page size") || !strings.Contains(recovery.Instruction, "data.required_bytes") {
		t.Fatalf("minimum-page recovery = %+v, want correction without a retry command", recovery)
	}
	if response.Data.RequiredBytes == nil {
		t.Fatalf("minimum-page overflow omitted required_bytes: %+v", response.Data)
	}
	assertOutputSizeEvidence(t, response, *response.Data.RequiredBytes, 1, string(outputSizeExact))
}
