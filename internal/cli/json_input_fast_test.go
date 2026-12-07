package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"mailcli/internal/mail"
)

// inputJSONRootShapes pairs every root input schema with a fresh decode target
// and the v1 decode its caller falls back to.
var inputJSONRootShapes = []struct {
	name   string
	shape  inputJSONShape
	target func() any
	strict bool
}{
	{"draft", inputJSONDraft, func() any { return &mail.DraftInput{} }, true},
	{"draft_create", inputJSONDraftCreate, func() any { return &draftCreateJSONInput{} }, true},
	{"forward_create", inputJSONForwardCreate, func() any { return &draftForwardJSONInput{} }, true},
	{"signature_set", inputJSONSignatureSet, func() any { return &signatureSetJSONInput{} }, false},
	{"batch", inputJSONBatch, func() any { return &mail.BatchRequest{} }, true},
}

func decodeInputJSONV1(payload []byte, target any, strict bool) error {
	if !strict {
		return json.Unmarshal(payload, target)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target)
}

// assertInputJSONFastPathAgrees requires that the fast pass accepts only what
// the validating walk accepts, with the same root field set, and that the
// json/v2 decode yields exactly the v1 value whenever it succeeds.
func assertInputJSONFastPathAgrees(t *testing.T, payload []byte) {
	t.Helper()
	for _, root := range inputJSONRootShapes {
		fastFields, fastOK := scanInputJSON(payload, root.shape)
		fields, err := validateInputJSON(payload, root.shape)
		if fastOK && (err != nil || !maps.Equal(fastFields, fields)) {
			t.Fatalf("%s: fast pass accepted %q with %v, walk = %v, %v", root.name, payload, fastFields, fields, err)
		}
		if err != nil {
			continue
		}
		reference, fast := root.target(), root.target()
		referenceErr := decodeInputJSONV1(payload, reference, root.strict)
		if decodeInputJSONFast(payload, fast, root.strict) {
			if referenceErr != nil || !reflect.DeepEqual(reference, fast) {
				t.Fatalf("%s: fast decode of %q = %+v, v1 = %+v, %v", root.name, payload, fast, reference, referenceErr)
			}
		} else if !reflect.ValueOf(fast).Elem().IsZero() {
			t.Fatalf("%s: failed fast decode of %q left %+v", root.name, payload, fast)
		}
	}
}

var inputJSONFastSeeds = []string{
	`{"body":""}`, `{"body":"one","body":"two"}`, `{"body":"","Body":"alias"}`,
	`{"body":"","to":[{"address":"a@example.com"}]}`, `{"body":""} {}`, `{"body":""}` + " \t\r\n",
	`{"operation":"mark","items":[{"id":"one","ref":"msg_ref","read":true}]}`,
	`{"operation":"read","defaults":{"view":"full","fields":["subject"]},"items":[{"id":"a","ref":"r","links":"none"}],"concurrency":3}`,
	`{"operation":"read","items":[],"concurrency":1.5}`, `{"operation":"read","items":[],"concurrency":1e400}`,
	`{"operation":"read","items":[],"concurrency":-0}`, `{"items":[null]}`, `{"defaults":null}`,
	"{\"body\":\"\"} ", `{"body":null}`, "{", "null", `[]`, `{"body":"\ud800"}`, `{"body":"\udc00\ud800"}`,
	`{"body":"😀 é \"q\" \\ \/"}`, "{\"body\":\"\xff\"}", "\xef\xbb\xbf{\"body\":\"\"}",
	`{"body":"x","body":"y"}`, `{"body":"escaped name"}`, `{"subject":"s","body":"b","no_signature":true}`,
	`{"account_ref":"acct","from":"a@example.com","format":"markdown","body":"sig"}`,
	`{"to":[{"name":"A","address":"a@example.com","extra":1}],"body":""}`, `{"to":{},"body":""}`,
	`{"attachments":["/tmp/a","/tmp/b"],"body":""}`, `{"attachments":[1],"body":""}`,
	`{"body":"","include_original":true,"include_attachments":false,"as_attachment":null}`,
	`{"body_format":"html","body":"<p>x</p>"}`, `{"body":"x"`, `{"body":"x",}`, `{,"body":"x"}`,
}

func FuzzInputJSONFastPathAgrees(f *testing.F) {
	for _, payload := range inputJSONFastSeeds {
		f.Add([]byte(payload))
	}
	f.Fuzz(assertInputJSONFastPathAgrees)
}

// Every rejection class still reports the walk's exact message, and the fast
// pass rejects each of them instead of accepting.
func TestInputJSONRejectionClassesKeepExactMessages(t *testing.T) {
	items := make([]string, mail.MaximumBatchItems+1)
	for index := range items {
		items[index] = `{"id":"i` + strings.Repeat("x", index%3) + string(rune('a'+index%26)) + `","ref":"r"}`
	}
	tests := []struct {
		name    string
		shape   inputJSONShape
		payload string
		message string
	}{
		{"invalid_utf8", inputJSONDraft, "{\"body\":\"\xff\"}", "invalid UTF-8 in JSON input at $"},
		{"lone_surrogate", inputJSONDraft, `{"body":"\ud800"}`, "unpaired JSON Unicode surrogate at $ near byte 9"},
		{"reversed_surrogates", inputJSONDraft, `{"body":"\udc00\ud800"}`, "unpaired JSON Unicode surrogate at $ near byte 9"},
		{"duplicate_key", inputJSONDraft, `{"body":"a","body":"b"}`, "duplicate JSON field $.body"},
		{"escaped_duplicate_key", inputJSONDraft, `{"body":"a","body":"b"}`, "duplicate JSON field $.body"},
		{"trailing_object", inputJSONDraft, `{"body":""} {}`, "input must contain exactly one JSON object"},
		{"not_object", inputJSONDraft, `[]`, "input must be one JSON object at $"},
		{"unknown_field", inputJSONDraft, `{"Body":""}`, `unknown JSON field "Body" at $ near byte 7; use exact schema spelling`},
		{"type_mismatch", inputJSONDraft, `{"subject":1}`, "invalid JSON value type at $.subject"},
		{"null_nonnull", inputJSONDraft, `{"subject":null}`, "JSON field $.subject must not be null"},
		{"syntax", inputJSONDraft, `{"body":"x",}`, "invalid JSON at $ near byte 11"},
		{"truncated", inputJSONDraft, `{"body":"x"`, "invalid JSON at $ near byte 11"},
		{"batch_items_limit", inputJSONBatch, `{"items":[` + strings.Join(items, ",") + `]}`,
			"batch contains more than 100 items; maximum is 100"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := []byte(test.payload)
			if _, ok := scanInputJSON(payload, test.shape); ok {
				t.Fatalf("fast pass accepted %q", payload)
			}
			_, walkErr := validateInputJSON(payload, test.shape)
			_, err := checkInputJSON(payload, test.shape)
			if err == nil || walkErr == nil || err.Error() != walkErr.Error() || err.Error() != test.message ||
				errorCode(err) != errorCode(walkErr) {
				t.Fatalf("checkInputJSON() = %v (%s), walk = %v, want %q", err, errorCode(err), walkErr, test.message)
			}
		})
	}
	// A decode-only rejection keeps the v1 decoder's error.
	_, err := readBatchInputPayloadForTest(t, `{"operation":"read","items":[],"concurrency":1.5}`)
	if err == nil || err.Error() != "invalid JSON value at $.concurrency near byte 48" {
		t.Fatalf("fractional concurrency error = %v", err)
	}
}

func readBatchInputPayloadForTest(t *testing.T, payload string) (mail.BatchRequest, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "batch.json")
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	return readBatchInput(t.Context(), path)
}

// Ordinary accepted inputs take the fast path end to end; otherwise the
// single-pass speedup would silently disappear behind the fallback.
func TestInputJSONAcceptedInputsTakeTheFastPath(t *testing.T) {
	for _, payload := range inputJSONFastSeeds {
		for _, root := range inputJSONRootShapes {
			if _, err := validateInputJSON([]byte(payload), root.shape); err != nil {
				continue
			}
			if decodeInputJSONV1([]byte(payload), root.target(), root.strict) != nil {
				continue
			}
			if _, ok := scanInputJSON([]byte(payload), root.shape); !ok {
				t.Fatalf("%s: fast pass rejected accepted %q", root.name, payload)
			}
			if !decodeInputJSONFast([]byte(payload), root.target(), root.strict) {
				t.Fatalf("%s: fast decode rejected accepted %q", root.name, payload)
			}
		}
	}
}

func BenchmarkDraftInputDecode(b *testing.B) {
	for _, size := range []struct {
		name  string
		bytes int
	}{{"1MiB", 1 << 20}, {"15MiB", 15 << 20}} {
		body := strings.Repeat("Line with text é and \\\"quotes\\\"\\n", size.bytes/36)
		payload := []byte(`{"to":[{"name":"A","address":"a@example.com"}],"subject":"S","body":"` + body + `"}`)
		b.Run(size.name, func(b *testing.B) {
			b.SetBytes(int64(len(payload)))
			for b.Loop() {
				if _, err := decodeDraftInputPayload(payload, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
