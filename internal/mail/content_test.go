package mail

import (
	"context"
	stdhtml "html"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func referencePlainFragmentHTML(plain string) string {
	if plain == "" {
		return ""
	}
	paragraphs := strings.Split(plain, "\n\n")
	rendered := make([]string, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		lines := strings.Split(paragraph, "\n")
		for index, line := range lines {
			lines[index] = stdhtml.EscapeString(line)
		}
		rendered = append(rendered, "<p>"+strings.Join(lines, "<br>")+"</p>")
	}
	return strings.Join(rendered, "\n")
}

func TestPlainFragmentHTMLMatchesReference(t *testing.T) {
	for _, value := range []string{"", "\n", "\n\n", "\n\n\n", "a\n\nb\n", "界\n\n<&'\" >", "-- \nme", "> quote\n\n> quote"} {
		if got, want := renderPlainFragmentAsHTML(value), referencePlainFragmentHTML(value); got != want {
			t.Fatalf("render(%q) = %q, want %q", value, got, want)
		}
	}
}

func BenchmarkPlainFragmentParagraphs(b *testing.B) {
	for _, item := range []struct {
		name   string
		render func(string) string
	}{{"original", referencePlainFragmentHTML}, {"builder", renderPlainFragmentAsHTML}} {
		for _, fixture := range []struct {
			name  string
			input string
		}{{"short", "hello"}, {"large", strings.Repeat("Text & markup\nsecond line.\n\n", 2048)}} {
			b.Run(item.name+"/"+fixture.name, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					item.render(fixture.input)
				}
			})
		}
	}
}

func TestPrepareDraftContent(t *testing.T) {
	tests := []struct {
		name      string
		format    DraftBodyFormat
		source    string
		wantPlain string
		wantHTML  string
		wantError bool
	}{
		{name: "plain", source: "Hello\n", wantPlain: "Hello\n"},
		{name: "markdown", format: DraftBodyMarkdown, source: "**Hello**\n\n- One\n- Two\n", wantPlain: "Hello\n\n- One\n- Two", wantHTML: "<strong>Hello</strong>"},
		{name: "markdown paragraphs", format: DraftBodyMarkdown, source: "Hello,\n\nthis is a **review test** draft.\n\n- one\n- two\n", wantPlain: "Hello,\n\nthis is a review test draft.\n\n- one\n- two"},
		{name: "markdown heading", format: DraftBodyMarkdown, source: "# Title\n\nbody\n", wantPlain: "Title\n\nbody"},
		{name: "markdown nested list", format: DraftBodyMarkdown, source: "- one\n  - inner\n- two\n\nafter\n", wantPlain: "- one\n  - inner\n- two\n\nafter"},
		{name: "markdown table", format: DraftBodyMarkdown, source: "| a | b |\n|---|---|\n| 1 | 2 |\n\nafter\n", wantPlain: "| a | b |\n| 1 | 2 |\n\nafter", wantHTML: "<table>"},
		{name: "markdown strikethrough", format: DraftBodyMarkdown, source: "~~strike~~ text\n", wantPlain: "strike text", wantHTML: "<del>strike</del>"},
		{name: "markdown autolink", format: DraftBodyMarkdown, source: "see https://example.com now\n", wantPlain: "see https://example.com now", wantHTML: `href="https://example.com"`},
		{name: "html blocks", format: DraftBodyHTML, source: `<p>Hello</p><p>Second <a href="https://example.com">link</a></p><table><tr><td>a</td><td>b</td></tr></table><h2>Head</h2><p>after</p>`, wantPlain: "Hello\n\nSecond link (https://example.com)\n\n| a | b |\n\nHead\n\nafter"},
		{name: "markdown link", format: DraftBodyMarkdown, source: "[Read report](https://example.com/report)", wantPlain: "Read report (https://example.com/report)", wantHTML: `href="https://example.com/report"`},
		{name: "safe html", format: DraftBodyHTML, source: `<p>Hello <a href="https://example.com">there</a></p>`, wantPlain: "Hello there (https://example.com)", wantHTML: `href="https://example.com"`},
		{name: "safe table", format: DraftBodyHTML, source: `<table onclick="alert(1)"><tr><td>A</td><td>2</td></tr></table>`, wantPlain: "| A | 2 |", wantHTML: "<table>"},
		{name: "remote content removed", format: DraftBodyHTML, source: `<p>Hello</p><img src="https://example.com/track.png"><script>alert(1)</script>`, wantPlain: "Hello"},
		{name: "unsafe link removed", format: DraftBodyHTML, source: `<p><a href="javascript:alert(1)" onclick="alert(2)">Click</a></p>`, wantPlain: "Click"},
		{name: "style subtree removed", format: DraftBodyHTML, source: `<style>body { display: none }</style><p>Visible</p>`, wantPlain: "Visible"},
		{name: "invalid format", format: "rtf", source: "Hello", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			content, err := prepareDraftContent(test.format, test.source)
			if test.wantError {
				if err == nil {
					t.Fatal("prepareDraftContent() error = nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if content.Plain != test.wantPlain {
				t.Fatalf("plain = %q, want %q", content.Plain, test.wantPlain)
			}
			if test.wantHTML != "" && !strings.Contains(content.HTML, test.wantHTML) {
				t.Fatalf("html = %q, want substring %q", content.HTML, test.wantHTML)
			}
			if strings.Contains(content.HTML, "img") || strings.Contains(content.HTML, "script") ||
				strings.Contains(content.HTML, "track.png") || strings.Contains(content.HTML, "javascript:") ||
				strings.Contains(content.HTML, "onclick") || strings.Contains(content.HTML, "display: none") {
				t.Fatalf("unsafe HTML survived: %q", content.HTML)
			}
		})
	}
}

func TestStoredRichDraftsFromThePreviousRenderingGenerationStayValid(t *testing.T) {
	const source = "Hello,\n\nthis is **bold**.\n\n- one\n- two\n"
	current, err := prepareDraftContent(DraftBodyMarkdown, source)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := prepareDraftContentWithObserver(withDraftRendering(context.Background(), singleBreakDraftRendering), DraftBodyMarkdown, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.Plain != "Hello,\nthis is bold.\n- one\n- two" || current.Plain == legacy.Plain {
		t.Fatalf("legacy plain = %q, current plain = %q", legacy.Plain, current.Plain)
	}
	for name, content := range map[string]preparedDraftContent{"current": current, "legacy": legacy} {
		draft := Draft{
			BodyFormat: DraftBodyMarkdown, BodySource: content.Source, Body: content.Plain, BodyHTML: content.HTML,
			ContentDiagnostics: content.Diagnostics,
		}
		if err := validateStoredDraftContent(draft); err != nil {
			t.Fatalf("%s rendering: validateStoredDraftContent() error = %v", name, err)
		}
		draft.ContentDiagnostics = nil
		if err := validateStoredDraftContentStructuralWithObserver(context.Background(), &draft, nil); err != nil {
			t.Fatalf("%s rendering: structural validation error = %v", name, err)
		}
	}
	tampered := Draft{BodyFormat: DraftBodyMarkdown, BodySource: source, Body: "Hello", BodyHTML: current.HTML}
	if err := validateStoredDraftContent(tampered); err == nil {
		t.Fatal("validateStoredDraftContent() accepted a body that matches neither rendering generation")
	}
}

func TestPrepareDraftContentReportsDeterministicLoss(t *testing.T) {
	source := `<p style="color:red;background:url(https://remote.example/pixel)" onclick="alert(1)" data-label="ignored"><strong>Visible</strong></p>` +
		`<p><img alt="Logo" src="https://remote.example/logo.png"></p>` +
		`<p><script>alert(2)</script><a href="javascript:alert(3)">Link</a></p>`
	wantDiagnostics := []ContentDiagnostic{
		{Code: ContentDiagnosticUnsafeStyle, Element: "p", Attribute: "style"},
		{Code: ContentDiagnosticUnsafeAttribute, Element: "p", Attribute: "onclick"},
		{Code: ContentDiagnosticRemovedAttribute, Element: "p", Attribute: "data-label"},
		{Code: ContentDiagnosticRemovedElement, Element: "img"},
		{Code: ContentDiagnosticRemoteResource, Element: "img", Attribute: "src"},
		{Code: ContentDiagnosticRemovedElement, Element: "script"},
		{Code: ContentDiagnosticUnsafeURL, Element: "a", Attribute: "href"},
	}
	content, err := prepareDraftContent(DraftBodyHTML, source)
	if err != nil {
		t.Fatal(err)
	}
	if content.Plain != "Visible\n\nLogo\n\nLink" {
		t.Fatalf("plain = %q, want %q", content.Plain, "Visible\n\nLogo\n\nLink")
	}
	if !contentDiagnosticsEqual(content.Diagnostics, wantDiagnostics) {
		t.Fatalf("diagnostics = %+v, want %+v", content.Diagnostics, wantDiagnostics)
	}
	repeated, err := prepareDraftContent(DraftBodyHTML, source)
	if err != nil {
		t.Fatal(err)
	}
	if !contentDiagnosticsEqual(content.Diagnostics, repeated.Diagnostics) || content.HTML != repeated.HTML || content.Plain != repeated.Plain {
		t.Fatal("rich content transformation is not deterministic")
	}
	if strings.Contains(content.HTML, "script") || strings.Contains(content.HTML, "img") ||
		strings.Contains(content.HTML, "onclick") || strings.Contains(content.HTML, "background") ||
		strings.Contains(content.HTML, "remote.example") || strings.Contains(content.HTML, "javascript:") {
		t.Fatalf("unsafe content survived: %q", content.HTML)
	}
}

func TestRichDraftDiagnosticsPersistAndCompose(t *testing.T) {
	content, err := prepareDraftContent(DraftBodyHTML, `<p><strong>Visible</strong></p><p><img alt="Logo" src="https://remote.example/logo.png"></p><table><tr><td>A</td><td>B</td></tr></table>`)
	if err != nil {
		t.Fatal(err)
	}
	draft := Draft{
		Ref: "draft_123456789012345678901234", Kind: DraftKindNew,
		From: "sender@example.com", To: []Recipient{{Address: "recipient@example.com"}},
		Body: content.Plain, BodyFormat: content.Format, BodySource: content.Source,
		BodyHTML: content.HTML, ContentDiagnostics: content.Diagnostics,
	}
	root := t.TempDir()
	if err := writeDraftFile(root, draft); err != nil {
		t.Fatalf("writeDraftFile() error = %v", err)
	}
	stored, err := readDraftFile(root, draft.Ref)
	if err != nil {
		t.Fatalf("readDraftFile() error = %v", err)
	}
	if !contentDiagnosticsEqual(stored.ContentDiagnostics, content.Diagnostics) {
		t.Fatalf("stored diagnostics = %+v, want %+v", stored.ContentDiagnostics, content.Diagnostics)
	}
	message, err := BuildMessage(stored, "<rich-content@mailcli.local>")
	if err != nil {
		t.Fatalf("BuildMessage() error = %v", err)
	}
	messageText := string(message)
	for _, expected := range []string{"Visible", "Logo", "| A | B |", "Content-Type: text/html"} {
		if !strings.Contains(messageText, expected) {
			t.Errorf("composed MIME missing %q: %s", expected, messageText)
		}
	}
	if strings.Contains(messageText, "<img") || strings.Contains(messageText, "remote.example") {
		t.Fatalf("unsafe image survived composed MIME: %s", messageText)
	}
}

func TestHTMLToPlainTextGolden(t *testing.T) {
	source := `<p><a href="https://example.com/report">Read report</a>; <a href="https://example.com">https://example.com</a>; <a href="mailto:alice@example.com">alice@example.com</a>; <a href="mailto:alice@example.com?subject=Hello">alice@example.com</a></p>` +
		`<p>Run <code>go  test</code></p><pre>  first` + "\n" + `    second` + "\n" + `</pre>` +
		`<ul><li>One<ul><li>Nested</li></ul></li></ul>` +
		`<ol><li>First</li><li>Second</li></ol>` +
		`<table><tr><th>Item</th><th>Qty</th><th></th></tr><tr><td><strong>Widget</strong></td><td>2</td><td></td></tr></table>`
	want, err := os.ReadFile(filepath.Join("testdata", "golden", "semantic-rich-text.golden"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if got := HTMLToPlainText([]byte(source)); got != strings.TrimSuffix(string(want), "\n") {
		t.Fatalf("HTMLToPlainText() = %q, want %q", got, strings.TrimSuffix(string(want), "\n"))
	}
}

func TestHTMLToPlainTextPreservesDistinctLinkDestinations(t *testing.T) {
	for _, test := range []struct {
		name, label, target string
		wantTarget          bool
	}{
		{"scheme and host", "HTTPS://Example.COM/Report", "https://example.com/Report", false},
		{"path", "https://example.com/report", "https://example.com/Report", true},
		{"query", "https://example.com/?q=report", "https://example.com/?q=Report", true},
		{"fragment", "https://example.com/#report", "https://example.com/#Report", true},
		{"userinfo", "https://reader@example.com/", "https://Reader@example.com/", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := `<a href="` + test.target + `">` + test.label + `</a>`
			want := test.label
			if test.wantTarget {
				want += " (" + test.target + ")"
			}
			got, err := HTMLToPlainTextContext(context.Background(), []byte(source), maximumIncomingTextBytes)
			if err != nil || got != want {
				t.Fatalf("incoming text = %q, error = %v; want %q", got, err, want)
			}
			if got := HTMLToPlainText([]byte(source)); got != want {
				t.Fatalf("unbounded text = %q, want %q", got, want)
			}
		})
	}
}

func TestStoredRichDraftsWithCaseFoldedLinkTargetsStayValid(t *testing.T) {
	const label = "https://example.com/report"
	const target = "https://example.com/Report"
	const source = `<p>First</p><p><a href="` + target + `">` + label + `</a></p>`
	content, err := prepareDraftContent(DraftBodyHTML, source)
	if err != nil || content.Plain != "First\n\n"+label+" ("+target+")" {
		t.Fatalf("new draft text = %q, error = %v", content.Plain, err)
	}
	for _, text := range []string{"First\n\n" + label, "First\n" + label} {
		draft := Draft{BodyFormat: content.Format, BodySource: source, BodyHTML: content.HTML, Body: text}
		if err := validateStoredDraftContent(draft); err != nil {
			t.Fatalf("stored text %q rejected: %v", text, err)
		}
		if err := validateStoredDraftContentStructuralWithObserver(context.Background(), &draft, nil); err != nil || draft.Body != text {
			t.Fatalf("stored text %q changed to %q, error = %v", text, draft.Body, err)
		}
	}
}

func TestDraftMIMEFingerprintPreservesCodeWhitespace(t *testing.T) {
	withTwoLeadingSpaces := Draft{Body: "  first\n    second"}
	withOneLeadingSpace := Draft{Body: " first\n    second"}
	first, err := draftMIMEFingerprint(withTwoLeadingSpaces)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint(first) error = %v", err)
	}
	second, err := draftMIMEFingerprint(withOneLeadingSpace)
	if err != nil {
		t.Fatalf("draftMIMEFingerprint(second) error = %v", err)
	}
	if first == second {
		t.Fatalf("draftMIMEFingerprint() erased leading code whitespace: %q = %q", first, second)
	}
	if got := normalizeMIMEText("  first\r\n    second  "); got != "  first\n    second  " {
		t.Fatalf("normalizeMIMEText() = %q, want preserved indentation and trailing code spaces", got)
	}
}

func TestHTMLToPlainTextSkipsUnsafeSubtreesAndEscapesTablePipes(t *testing.T) {
	source := `<script>alert(1)</script><p><a href="javascript:alert(2)">Click</a> <a href="data:text/plain,hidden">Data</a></p>` +
		`<img alt="must not be copied" src="https://example.com/pixel.png">` +
		`<table><tr><td>A|B</td><td>1</td></tr></table>`
	want := "Click Data\n\nmust not be copied\n\n| A\\|B | 1 |"
	if got := HTMLToPlainText([]byte(source)); got != want {
		t.Fatalf("HTMLToPlainText() = %q, want %q", got, want)
	}
}

func TestValidateStoredDraftContentRejectsTampering(t *testing.T) {
	content, err := prepareDraftContent(DraftBodyMarkdown, "**Hello**")
	if err != nil {
		t.Fatal(err)
	}
	draft := Draft{
		BodyFormat: content.Format,
		BodySource: content.Source,
		Body:       content.Plain,
		BodyHTML:   content.HTML + "changed",
	}
	if err := validateStoredDraftContent(draft); err == nil {
		t.Fatal("validateStoredDraftContent() error = nil")
	}
}

func TestCollapseHorizontalSpace(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "ascii spaces", input: "hello   world", want: "hello world"},
		{name: "tabs and newlines", input: "hello\t\t\nworld", want: "hello world"},
		{name: "leading trailing", input: "  hello  ", want: "hello"},
		{name: "only spaces", input: "   ", want: ""},
		{name: "empty", input: "", want: ""},
		{name: "unicode nbsp", input: "hello\u00a0world", want: "hello world"},
		{name: "mixed unicode", input: "café  résumé", want: "café résumé"},
		{name: "no collapse needed", input: "hello", want: "hello"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := collapseHorizontalSpace(test.input)
			if got != test.want {
				t.Fatalf("collapseHorizontalSpace(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestNormalizeDraftTextSkipsReplaceAllWhenNoCRLF(t *testing.T) {
	// Input with no \r\n should pass through without ReplaceAll.
	input := "Hello\nWorld\n"
	got := normalizeDraftText(input)
	if got != "Hello\nWorld" {
		t.Fatalf("normalizeDraftText(%q) = %q, want %q", input, got, "Hello\nWorld")
	}
}

func TestNormalizeDraftTextWithCRLF(t *testing.T) {
	input := "Hello\r\nWorld\r\n"
	got := normalizeDraftText(input)
	if got != "Hello\nWorld" {
		t.Fatalf("normalizeDraftText(%q) = %q, want %q", input, got, "Hello\nWorld")
	}
}
