package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

// goldenSummary carries every string escaping class the CLI encoder handles:
// HTML characters, line and paragraph separators, controls, invalid UTF-8 and
// multi-byte text.
func goldenSummary(index int, threading, excerpt bool) mail.MessageSummary {
	return mail.MessageSummary{
		Ref: fmt.Sprintf("msg_%024x", index), MailboxRef: "mbx_00000000000000000000000a",
		Account: "acct_1", MessageID: fmt.Sprintf("<m%d@example.com>", index),
		Subject: "Quarterly <b>&amp;</b> \"plan\" über \U0001F600 \x01\t" + string([]byte{0xff, 'x'}),
		Sender:  "Example <sender@example.com>", DateReceived: "2026-12-06T10:15:00Z",
		Read: index%2 == 0, Flagged: index%3 == 0, Size: int64(4096 + index), AttachmentCount: index % 2,
		ConversationID: int64(100 + index), InReplyTo: []string{"<parent@example.com>"},
		References: []string{"<root@example.com>", "<parent@example.com>"},
		From:       mail.Recipient{Name: "Example  ", Address: "sender@example.com"},
		Excerpt:    "Line one\r\nline two </script>", ExcerptComplete: true, ExcerptSource: mail.ExcerptSourceUnavailable,
		ThreadingRequested: threading, ExcerptRequested: excerpt,
	}
}

func goldenOutputMessagePage() mail.MessagePage {
	page := mail.MessagePage{NextCursor: "cursor_<&>", EnrichmentMissing: 1,
		LocalCoverage: &mail.MessageListCoverage{State: "complete", ScopedInventories: 2, ObservedInventories: 2, CompleteInventories: 2}}
	for index := range 3 {
		page.Messages = append(page.Messages, goldenSummary(index, index == 1, index == 2))
	}
	return page
}

func goldenSearchPage() mail.SearchPage {
	page := mail.SearchPage{NextCursor: "search_cursor", Coverage: mail.SearchCoverage{Consistency: "exact", IndexRevision: "rev<1>", Backend: "store"}}
	for index := range 3 {
		page.Messages = append(page.Messages, mail.SearchMessage{Summary: goldenSummary(index, index == 0, index == 1), Snippet: "snip <&>  "})
	}
	return page
}

// encodedPage returns the JSON of a response page, either the typed value a
// command built or the generic value decoded from an envelope.
func encodedPage(t testing.TB, page any) []byte {
	t.Helper()
	payload, err := marshalCLIJSON(page)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func goldenFields(names ...string) map[string]struct{} {
	fields := make(map[string]struct{}, len(names))
	for _, name := range names {
		fields[name] = struct{}{}
	}
	return fields
}

// TestJSONOutputGoldenBytes pins the exact success envelope bytes of the page,
// thread, message and draft preview responses.
func TestJSONOutputGoldenBytes(t *testing.T) {
	t.Parallel()
	listPage := goldenOutputMessagePage()
	searchPage := goldenSearchPage()
	thread := mail.MessageThread{Ref: "thread_<1>", ConversationID: 7, Messages: listPage.Messages, Truncated: true, NextCursor: "next"}
	message := mail.Message{
		Summary: goldenSummary(9, true, true), ReplyTo: "reply@example.com",
		To: []mail.Recipient{{Name: "To <x>", Address: "to@example.com"}}, Headers: "Subject: x\r\n",
		Content: "Body <p>&amp;</p> \x00 \U0001F600 " + string([]byte{0xc3, 0x28}), ContentSource: "store",
		ContentComplete: true, MissingParts: []string{}, Attachments: []mail.Attachment{{ID: "1", Name: "a<b>.txt"}},
	}
	preview := draftPreview{
		Ref: "draft_1", Revision: "rev", From: "me@example.com", To: []mail.Recipient{{Address: "to@example.com"}},
		Subject: "Draft <subject>", BodyFormat: mail.DraftBodyFormat("markdown"), View: "plain",
		Body: "# Title\n\n<script>&</script> " + string([]byte{0xfe}), Attachments: []mail.DraftAttachment{}, SendBlockers: []string{},
	}
	exported := preview
	exported.export = &mail.ContentExport{Path: "/tmp/out<1>.txt", Size: 42, SHA256: "abc"}
	listFields := goldenFields("ref", "subject", "from", "excerpt")
	searchFields := goldenFields("ref", "sender", "snippet")
	threadFields := goldenFields("ref", "subject")
	cases := []struct {
		name    string
		command string
		data    responseData
		want    string
	}{
		{"list", "messages.list", responseData{Page: &listPage}, "9d7389d5ba5ed5f119d377444ddc1d83d7930efa04905a5a5334537a8e70abff"},
		{"list-projected", "messages.list", responseData{Page: projectMessageListPage(listPage, listFields), Projection: &projectionInfo{View: "fields", Fields: []string{"ref", "subject"}}}, "02acf0228e0aed865832219c103d01bbcaa6f51386cda3b178a609b883336b30"},
		{"search", "messages.search", responseData{Page: &searchPage}, "6dcd286ab6005d0a1096ae7994b4ccca21b828d317a0522b6402ccd893fd2a80"},
		{"filter-projected", "messages.filter", responseData{Page: projectSearchPage(searchPage, searchFields)}, "a3e2c938bd2c64f0b144e5ef25d0a59abd741972f15ea4538f670e0b3a124da0"},
		{"thread", "messages.thread", responseData{Thread: &thread}, "046c080127ca349fb3dbf6fd2e22e2a5215005568f64007f6d05f34c01bdae44"},
		{"thread-projected", "messages.thread", projectedMessageThreadData(responseData{Thread: &thread}, thread, threadFields), "5355e46d87888de0a0b1dd420984eb30dfd50c5c90926aa1ab60064a33cd4ddf"},
		{"get", "messages.get", dataForProjection(responseData{Message: &message}, outputOptions{target: projectionTargetMessage, view: outputViewFull}, false), "158d556360daa59ea6dd5de92d697a70a4daaf47ed74a62c9d4cf966777ace42"},
		{"get-metadata", "messages.get", dataForProjection(responseData{Message: &message}, outputOptions{target: projectionTargetMessage, view: outputViewMetadata}, false), "88aad6ee9f8362742ae24a1e679b534ef408339473b9e27451d4b9495420c8f5"},
		{"draft-preview", "drafts.preview", responseData{DraftPreview: &preview}, "5ccb7c41099a0597c0f329033f83ce0046e7f8c5915a330b3868d77d5cd51c92"},
		{"draft-preview-export", "drafts.preview", responseData{DraftPreview: &exported, ContentExport: exported.export}, "5d16b8eb7d5bce824036755d8ff159abf0e0ebefe92265e04c778ec08d42b0b0"},
	}
	for _, test := range cases {
		var output bytes.Buffer
		if code := writeSuccess(&output, test.command, test.data); code != 0 {
			t.Fatalf("%s: writeSuccess() = %d", test.name, code)
		}
		digest := sha256.Sum256(output.Bytes())
		if got := hex.EncodeToString(digest[:]); got != test.want {
			t.Errorf("%s: output digest = %s, want %s\n%s", test.name, got, test.want, output.Bytes())
		}
		var finalized bytes.Buffer
		if code := FinalizeJSON(&finalized, []string{"--json"}, output.Bytes(), 0, nil); code != 0 || !bytes.Equal(finalized.Bytes(), output.Bytes()) {
			t.Errorf("%s: FinalizeJSON() = %d changed the success envelope", test.name, code)
		}
	}
}

func TestFinalizeJSONRejectsOutputThatIsNotOneEnvelope(t *testing.T) {
	t.Parallel()
	var success bytes.Buffer
	if code := writeSuccess(&success, "version", responseData{Name: "mailcli"}); code != 0 {
		t.Fatalf("writeSuccess() = %d", code)
	}
	envelope := success.String()
	for name, payload := range map[string]string{
		"concatenated":   envelope + envelope,
		"truncated":      envelope[:len(envelope)-2] + "\n",
		"no newline":     envelope[:len(envelope)-1],
		"version zero":   `{"schema_version":0,"ok":true,"command":"version","data":{},"error":null}` + "\n",
		"negative":       `{"schema_version":-1,"ok":true,"command":"version","data":{},"error":null}` + "\n",
		"other key":      `{"ok":true,"schema_version":1,"command":"version","data":{},"error":null}` + "\n",
		"empty":          "",
		"prefix only":    `{"schema_version":`,
		"closing only":   `{"schema_version":}` + "\n",
		"inner newline":  `{"schema_version":1,` + "\n" + `"ok":true}` + "\n",
		"trailing space": envelope + " ",
	} {
		var stdout bytes.Buffer
		if code := FinalizeJSON(&stdout, []string{"version", "--json"}, []byte(payload), 0, nil); code != 1 {
			t.Errorf("%s: FinalizeJSON() = %d, want 1", name, code)
			continue
		}
		var response struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || response.OK || response.Error.Code != serializationFailureCode {
			t.Errorf("%s: output = %s, want one %s envelope", name, stdout.Bytes(), serializationFailureCode)
		}
	}
}

// allocatedBytes reports the bytes run allocates, averaged over a few runs.
func allocatedBytes(run func()) uint64 {
	const runs = 4
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range runs {
		run()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}

// Over-limit pages and previews are rejected from a lower bound before their
// rows or body are encoded: the rejection allocates far less than the
// response it refuses, and reports the bound as lower_bound evidence.
func TestOverLimitOutputIsRejectedBeforeEncoding(t *testing.T) {
	page := mail.MessagePage{Messages: make([]mail.MessageSummary, 4000)}
	for index := range page.Messages {
		page.Messages[index] = goldenSummary(index, true, true)
	}
	var full bytes.Buffer
	if code := writeSuccess(&full, "messages.list", responseData{Page: &page}); code != 0 || full.Len() < 2<<20 {
		t.Fatalf("fixture page encodes to %d bytes, code %d", full.Len(), code)
	}
	preview := draftPreview{Ref: "draft_1", Body: string(bytes.Repeat([]byte("body <&>\n"), 1<<19)), To: []mail.Recipient{}}
	var refBytes int64
	for _, message := range page.Messages {
		refBytes += jsonStringOutputBytes(message.Ref) + int64(len(`{"ref":}`))
	}
	refBytes += int64(len(page.Messages) - 1)
	cases := []struct {
		name     string
		maxBytes int64
		write    func(*bytes.Buffer) int
		required int64
	}{
		{"messages.list", 4096, func(output *bytes.Buffer) int {
			return writeBoundedListSuccess(output, "messages.list", responseData{Page: &page}, 4096, listOutputRecovery("messages.list"))
		}, refBytes},
		{"messages.thread", 4096, func(output *bytes.Buffer) int {
			thread := mail.MessageThread{Ref: "thread", Messages: page.Messages}
			return writeBoundedListSuccess(output, "messages.thread", responseData{Thread: &thread}, 4096, listOutputRecovery("messages.thread"))
		}, refBytes},
		{"drafts.preview", 4096, func(output *bytes.Buffer) int {
			return writeBoundedDraftPreview(output, io.Discard, preview, 4096)
		}, jsonStringOutputBytes(preview.Body)},
	}
	for _, test := range cases {
		var output bytes.Buffer
		if code := test.write(&output); code != 1 {
			t.Fatalf("%s: code = %d, want 1: %s", test.name, code, output.Bytes())
		}
		var response struct {
			Data struct {
				RequiredBytes int64  `json:"required_bytes"`
				LimitBytes    int64  `json:"limit_bytes"`
				Measured      string `json:"measured"`
			} `json:"data"`
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(output.Bytes(), &response); err != nil || response.Error.Code != "output_too_large" ||
			response.Data.Measured != string(outputSizeLowerBound) || response.Data.RequiredBytes != test.required ||
			response.Data.LimitBytes != test.maxBytes || !strings.Contains(response.Error.Message, "requires at least") {
			t.Fatalf("%s: rejection = %s (decode %v)", test.name, output.Bytes(), err)
		}
		if allocated := allocatedBytes(func() { test.write(&bytes.Buffer{}) }); allocated > 256<<10 {
			t.Errorf("%s: rejection allocated %d bytes, want far below the %d-byte response", test.name, allocated, full.Len())
		}
	}
}
