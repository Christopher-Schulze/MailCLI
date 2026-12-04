package mail

import (
	"context"
	"fmt"
	stdhtml "html"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

// markdown is a package-level goldmark instance to avoid re-allocating the
// parser/renderer on every draft body conversion. It accepts the GFM tables,
// strikethrough and autolinks that agents commonly write; task lists stay
// literal because the sanitizer removes form controls.
var markdown = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.Linkify))

// markdownLegacy renders CommonMark only, as drafts stored before the GFM
// extensions were rendered.
var markdownLegacy = goldmark.New()

// matchStoredDraftRendering renders a stored draft's source (and any frozen
// quote/signature snapshots) with the current generation and accepts an exact
// match from a prior generation for snapshot-free rich drafts.
// A draft that matches none keeps the current result or rendering error.
func matchStoredDraftRendering(ctx context.Context, draft *Draft, observer draftContentObserver) (preparedDraftContent, error) {
	if draft.HasSnapshots() {
		return prepareComposedDraftContentWithObserver(
			ctx, draft.BodyFormat, draft.BodySource, draft.quote, draft.signature, observer,
		)
	}
	prepared, err := prepareDraftContentWithObserver(ctx, draft.BodyFormat, draft.BodySource, observer)
	if err == nil && prepared.HTML == draft.BodyHTML && (prepared.Plain == draft.Body || draft.adoptedPlainAlternative) {
		prepared.Plain = draft.Body
		return prepared, nil
	}
	for _, generation := range []draftRenderingGeneration{caseFoldedLinkDraftRendering, singleBreakDraftRendering} {
		// A canceled operation stops before the next rendering generation.
		if contextErr := ctx.Err(); contextErr != nil {
			return preparedDraftContent{}, contextErr
		}
		legacy, legacyErr := prepareDraftContentWithObserver(withDraftRendering(ctx, generation), draft.BodyFormat, draft.BodySource, nil)
		if legacyErr == nil && legacy.HTML == draft.BodyHTML && (legacy.Plain == draft.Body || draft.adoptedPlainAlternative) {
			legacy.Plain = draft.Body
			return legacy, nil
		}
	}
	return prepared, err
}

type draftContentObserver interface {
	ContentRendered()
}

type preparedDraftContent struct {
	Format      DraftBodyFormat
	Source      string
	Plain       string
	HTML        string
	Diagnostics []ContentDiagnostic
}

func prepareDraftContent(format DraftBodyFormat, source string) (preparedDraftContent, error) {
	return prepareDraftContentWithObserver(context.Background(), format, source, nil)
}

func prepareDraftContentWithObserver(
	ctx context.Context,
	format DraftBodyFormat,
	source string,
	observer draftContentObserver,
) (preparedDraftContent, error) {
	if err := ctx.Err(); err != nil {
		return preparedDraftContent{}, err
	}
	if observer != nil {
		observer.ContentRendered()
	}
	if err := ctx.Err(); err != nil {
		return preparedDraftContent{}, err
	}
	if format == "" {
		format = DraftBodyPlain
	}
	if len(source) > MaximumDraftBodyBytes {
		return preparedDraftContent{}, validationError("draft body exceeds 4 MiB")
	}
	switch format {
	case DraftBodyPlain:
		return preparedDraftContent{Format: format, Plain: source}, nil
	case DraftBodyMarkdown:
		return renderMarkdownContent(ctx, source)
	case DraftBodyHTML:
		return canonicalRichContent(ctx, format, source, strings.NewReader(source))
	default:
		return preparedDraftContent{}, validationError("draft body format must be plain, markdown, or html")
	}
}

func prepareComposedDraftContentWithObserver(
	ctx context.Context,
	format DraftBodyFormat,
	authoredSource string,
	quote *DraftQuoteSnapshot,
	signature *DraftSignatureSnapshot,
	observer draftContentObserver,
) (preparedDraftContent, error) {
	if quote == nil && signature == nil {
		return prepareDraftContentWithObserver(ctx, format, authoredSource, observer)
	}
	if err := ctx.Err(); err != nil {
		return preparedDraftContent{}, err
	}
	if observer != nil {
		observer.ContentRendered()
	}
	if err := ctx.Err(); err != nil {
		return preparedDraftContent{}, err
	}
	if format == "" {
		format = DraftBodyPlain
	}
	if format != DraftBodyPlain && format != DraftBodyMarkdown && format != DraftBodyHTML {
		return preparedDraftContent{}, validationError("draft body format must be plain, markdown, or html")
	}
	if len(authoredSource) > MaximumDraftBodyBytes {
		return preparedDraftContent{}, validationError("draft body exceeds 4 MiB")
	}
	if quote != nil {
		if err := validateDraftQuoteSnapshot(*quote); err != nil {
			return preparedDraftContent{}, err
		}
	}
	if signature != nil {
		if err := validateDraftSignatureSnapshot(*signature); err != nil {
			return preparedDraftContent{}, err
		}
	}

	diagnostics := contentDiagnosticCollector{values: []ContentDiagnostic{}}
	var authoredPlain, authoredHTML string
	if format == DraftBodyPlain {
		authoredPlain = authoredSource
	} else {
		prepared, err := prepareDraftContentWithObserver(ctx, format, authoredSource, nil)
		if err != nil {
			return preparedDraftContent{}, err
		}
		authoredPlain, authoredHTML = prepared.Plain, prepared.HTML
		for _, item := range prepared.Diagnostics {
			diagnostics.add(item.Code, item.Element, item.Attribute)
		}
	}

	var quotePlain, quoteHTML string
	if quote != nil {
		var quoteDiag []ContentDiagnostic
		var err error
		quotePlain, quoteHTML, quoteDiag, err = renderQuoteSnapshotFragment(ctx, *quote)
		if err != nil {
			return preparedDraftContent{}, err
		}
		for _, item := range quoteDiag {
			diagnostics.add(item.Code, item.Element, item.Attribute)
		}
	}

	var sigPlain, sigHTML string
	if signature != nil {
		var sigDiag []ContentDiagnostic
		var err error
		sigPlain, sigHTML, sigDiag, err = renderSignatureSnapshotFragment(ctx, *signature)
		if err != nil {
			return preparedDraftContent{}, err
		}
		for _, item := range sigDiag {
			diagnostics.add(item.Code, item.Element, item.Attribute)
		}
	}

	composedPlain := authoredPlain
	if quote != nil {
		if composedPlain != "" {
			composedPlain = strings.TrimRight(composedPlain, "\n") + "\n\n" + quotePlain
		} else {
			composedPlain = quotePlain
		}
	}
	if signature != nil {
		sigBlock := "-- \n" + sigPlain
		if composedPlain != "" {
			composedPlain = strings.TrimRight(composedPlain, "\n") + "\n\n" + sigBlock
		} else {
			composedPlain = sigBlock
		}
	}
	if len(composedPlain) > MaximumDraftBodyBytes {
		return preparedDraftContent{}, validationError("plain-text draft body exceeds 4 MiB")
	}

	composedHTML := ""
	if format != DraftBodyPlain {
		parts := make([]string, 0, 3)
		if authoredHTML != "" {
			parts = append(parts, authoredHTML)
		}
		if quote != nil {
			parts = append(parts, quoteHTML)
		}
		if signature != nil {
			parts = append(parts, `<div class="mailcli-signature">`+sigHTML+`</div>`)
		}
		composedHTML = strings.Join(parts, "\n")
		if len(composedHTML) > MaximumDraftBodyBytes {
			return preparedDraftContent{}, validationError("draft body exceeds 4 MiB")
		}
	}

	return preparedDraftContent{
		Format:      format,
		Source:      authoredSource,
		Plain:       composedPlain,
		HTML:        composedHTML,
		Diagnostics: diagnostics.values,
	}, nil
}

func validateDraftSignatureSnapshot(snapshot DraftSignatureSnapshot) error {
	if _, err := normalizeSignatureAccountIDValue(snapshot.AccountID); err != nil {
		return validationError("stored draft signature has an invalid account_id")
	}
	normalizedFrom, err := NormalizeSignatureFrom(snapshot.From)
	if err != nil || normalizedFrom != snapshot.From {
		return validationError("stored draft signature has an invalid sender address")
	}
	switch snapshot.Format {
	case DraftBodyPlain, DraftBodyMarkdown, DraftBodyHTML:
	default:
		return validationError("stored draft signature has an unsupported format")
	}
	if snapshot.Body == "" || len(snapshot.Body) > MaximumDraftBodyBytes || !utf8.ValidString(snapshot.Body) || strings.ContainsRune(snapshot.Body, 0) {
		return validationError("stored draft signature body is invalid")
	}
	return nil
}

func validateDraftQuoteSnapshot(snapshot DraftQuoteSnapshot) error {
	switch snapshot.Format {
	case DraftBodyPlain, DraftBodyMarkdown, DraftBodyHTML:
	default:
		return validationError("stored draft quote has an unsupported format")
	}
	for _, field := range []string{snapshot.From, snapshot.Date, snapshot.Subject, snapshot.To, snapshot.CC} {
		if strings.ContainsAny(field, "\r\n\x00") || !utf8.ValidString(field) || len(field) > MaximumDraftSubjectBytes {
			return validationError("stored draft quote header is invalid")
		}
	}
	if len(snapshot.Body) > MaximumDraftBodyBytes || !utf8.ValidString(snapshot.Body) || strings.ContainsRune(snapshot.Body, 0) {
		return validationError("stored draft quote body is invalid")
	}
	return nil
}

func renderSignatureSnapshotFragment(ctx context.Context, snapshot DraftSignatureSnapshot) (string, string, []ContentDiagnostic, error) {
	switch snapshot.Format {
	case DraftBodyPlain:
		plain := normalizeFragmentLineEndings(snapshot.Body)
		return plain, renderPlainFragmentAsHTML(plain), nil, nil
	case DraftBodyMarkdown:
		prepared, err := renderMarkdownContent(ctx, snapshot.Body)
		if err != nil {
			return "", "", nil, err
		}
		return prepared.Plain, prepared.HTML, prepared.Diagnostics, nil
	case DraftBodyHTML:
		prepared, err := canonicalRichContent(ctx, DraftBodyHTML, snapshot.Body, strings.NewReader(snapshot.Body))
		if err != nil {
			return "", "", nil, err
		}
		return prepared.Plain, prepared.HTML, prepared.Diagnostics, nil
	default:
		return "", "", nil, validationError("signature format must be plain, markdown, or html")
	}
}

func renderQuoteSnapshotFragment(ctx context.Context, snapshot DraftQuoteSnapshot) (string, string, []ContentDiagnostic, error) {
	headerLines := []string{
		"---------- Forwarded message ----------",
		"From: " + snapshot.From,
		"Date: " + snapshot.Date,
		"Subject: " + snapshot.Subject,
		"To: " + snapshot.To,
	}
	if snapshot.CC != "" {
		headerLines = append(headerLines, "Cc: "+snapshot.CC)
	}
	headerPlain := strings.Join(headerLines, "\n")
	escapedLines := make([]string, len(headerLines))
	for index, line := range headerLines {
		escapedLines[index] = stdhtml.EscapeString(line)
	}
	headerHTML := "<p>" + strings.Join(escapedLines, "<br>") + "</p>"

	var bodyPlain, bodyHTML string
	var diagnostics []ContentDiagnostic
	switch snapshot.Format {
	case DraftBodyPlain:
		bodyPlain = normalizeFragmentLineEndings(snapshot.Body)
		bodyHTML = renderPlainFragmentAsHTML(bodyPlain)
	case DraftBodyMarkdown:
		prepared, err := renderMarkdownContent(ctx, snapshot.Body)
		if err != nil {
			return "", "", nil, err
		}
		bodyPlain, bodyHTML, diagnostics = prepared.Plain, prepared.HTML, prepared.Diagnostics
	case DraftBodyHTML:
		prepared, err := canonicalRichContent(ctx, DraftBodyHTML, snapshot.Body, strings.NewReader(snapshot.Body))
		if err != nil {
			return "", "", nil, err
		}
		bodyPlain, bodyHTML, diagnostics = prepared.Plain, prepared.HTML, prepared.Diagnostics
	default:
		return "", "", nil, validationError("quote format must be plain, markdown, or html")
	}

	plain := headerPlain
	if bodyPlain != "" {
		plain += "\n\n" + bodyPlain
	}
	htmlOut := headerHTML + "<blockquote>" + bodyHTML + "</blockquote>"
	return plain, htmlOut, diagnostics, nil
}

func normalizeFragmentLineEndings(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.ReplaceAll(value, "\r", "\n")
}

func renderPlainFragmentAsHTML(plain string) string {
	if plain == "" {
		return ""
	}
	var rendered strings.Builder
	rendered.Grow(len(plain))
	for paragraph := range strings.SplitSeq(plain, "\n\n") {
		if rendered.Len() > 0 {
			rendered.WriteByte('\n')
		}
		rendered.WriteString("<p>")
		first := true
		for line := range strings.SplitSeq(paragraph, "\n") {
			if !first {
				rendered.WriteString("<br>")
			}
			rendered.WriteString(stdhtml.EscapeString(line))
			first = false
		}
		rendered.WriteString("</p>")
	}
	return rendered.String()
}

func validateStoredDraftContentWithObserver(ctx context.Context, draft *Draft, observer draftContentObserver) error {
	if draft == nil {
		return validationError("stored draft is missing")
	}
	if draft.adoptedPlainAlternative && (draft.BodyFormat != DraftBodyHTML || !utf8.ValidString(draft.Body) || draft.HasSnapshots()) {
		return validationError("stored draft has an invalid adopted plain alternative")
	}
	if draft.HasSnapshots() {
		if draft.BodyFormat != DraftBodyPlain && draft.BodyFormat != DraftBodyMarkdown && draft.BodyFormat != DraftBodyHTML {
			return validationError("stored draft has an unsupported body format")
		}
		if draft.BodyFormat == DraftBodyPlain && draft.BodyHTML != "" {
			return validationError("plain draft contains unexpected HTML content")
		}
		prepared, err := matchStoredDraftRendering(ctx, draft, observer)
		if err != nil {
			return err
		}
		if prepared.Plain != draft.Body || prepared.HTML != draft.BodyHTML {
			return validationError("stored draft does not match its canonical composition")
		}
		if draft.ContentDiagnostics != nil &&
			!contentDiagnosticsEqual(prepared.Diagnostics, draft.ContentDiagnostics) {
			return validationError("stored draft diagnostics do not match its canonical composition")
		}
		draft.ContentDiagnostics = prepared.Diagnostics
		return validateStoredDraftLimits(*draft)
	}
	switch draft.BodyFormat {
	case DraftBodyPlain:
		if draft.BodySource != "" || draft.BodyHTML != "" || len(draft.ContentDiagnostics) > 0 {
			return validationError("plain draft contains unexpected rich content")
		}
	case DraftBodyMarkdown, DraftBodyHTML:
		if draft.BodySource == "" && (draft.Body != "" || draft.BodyHTML != "") {
			return validationError("rich draft is missing its source body")
		}
		prepared, err := matchStoredDraftRendering(ctx, draft, observer)
		if err != nil {
			return err
		}
		if prepared.Plain != draft.Body || prepared.HTML != draft.BodyHTML {
			return validationError("stored rich draft does not match its canonical rendering")
		}
		// Drafts written before diagnostics existed remain readable. New writes
		// always carry the computed values, and a present value is integrity
		// checked against the canonical transformation.
		if draft.ContentDiagnostics != nil &&
			!contentDiagnosticsEqual(prepared.Diagnostics, draft.ContentDiagnostics) {
			return validationError("stored rich draft diagnostics do not match its canonical rendering")
		}
		draft.ContentDiagnostics = prepared.Diagnostics
	default:
		return validationError("stored draft has an unsupported body format")
	}
	return validateStoredDraftLimits(*draft)
}

// validateStoredDraftContentStructuralWithObserver checks stored shape,
// format, and limits without re-rendering rich bodies. A draft whose stored
// diagnostics are absent (legacy layout) still runs the canonical pass so
// display receives computed diagnostics; a present diagnostics value is
// trusted on read paths and re-verified canonically on mutation gates.
func validateStoredDraftContentStructuralWithObserver(ctx context.Context, draft *Draft, observer draftContentObserver) error {
	if draft == nil {
		return validationError("stored draft is missing")
	}
	if draft.adoptedPlainAlternative && (draft.BodyFormat != DraftBodyHTML || !utf8.ValidString(draft.Body) || draft.HasSnapshots()) {
		return validationError("stored draft has an invalid adopted plain alternative")
	}
	if draft.HasSnapshots() {
		if draft.quote != nil {
			if err := validateDraftQuoteSnapshot(*draft.quote); err != nil {
				return err
			}
		}
		if draft.signature != nil {
			if err := validateDraftSignatureSnapshot(*draft.signature); err != nil {
				return err
			}
		}
		switch draft.BodyFormat {
		case DraftBodyPlain:
			if draft.BodyHTML != "" {
				return validationError("plain draft contains unexpected HTML content")
			}
		case DraftBodyMarkdown, DraftBodyHTML:
		default:
			return validationError("stored draft has an unsupported body format")
		}
		if len(draft.BodySource) > MaximumDraftBodyBytes || len(draft.Body) > MaximumDraftBodyBytes || len(draft.BodyHTML) > MaximumDraftBodyBytes {
			return validationError("draft body exceeds 4 MiB")
		}
		if draft.ContentDiagnostics == nil {
			prepared, err := matchStoredDraftRendering(ctx, draft, observer)
			if err != nil {
				return err
			}
			if prepared.Plain != draft.Body || prepared.HTML != draft.BodyHTML {
				return validationError("stored draft does not match its canonical composition")
			}
			draft.ContentDiagnostics = prepared.Diagnostics
		}
		return validateStoredDraftLimits(*draft)
	}
	switch draft.BodyFormat {
	case DraftBodyPlain:
		if draft.BodySource != "" || draft.BodyHTML != "" || len(draft.ContentDiagnostics) > 0 {
			return validationError("plain draft contains unexpected rich content")
		}
	case DraftBodyMarkdown, DraftBodyHTML:
		if draft.BodySource == "" && (draft.Body != "" || draft.BodyHTML != "") {
			return validationError("rich draft is missing its source body")
		}
		if len(draft.BodySource) > MaximumDraftBodyBytes {
			return validationError("draft body exceeds 4 MiB")
		}
		if draft.ContentDiagnostics == nil {
			prepared, err := matchStoredDraftRendering(ctx, draft, observer)
			if err != nil {
				return err
			}
			if prepared.Plain != draft.Body || prepared.HTML != draft.BodyHTML {
				return validationError("stored rich draft does not match its canonical rendering")
			}
			draft.ContentDiagnostics = prepared.Diagnostics
		}
	default:
		return validationError("stored draft has an unsupported body format")
	}
	return validateStoredDraftLimits(*draft)
}

func renderMarkdownContent(ctx context.Context, source string) (preparedDraftContent, error) {
	rendered := draftHTMLWriter{ctx: ctx}
	converter := markdown
	if draftRendering(ctx) == singleBreakDraftRendering {
		converter = markdownLegacy
	}
	if err := converter.Convert([]byte(source), &rendered); err != nil {
		return preparedDraftContent{}, fmt.Errorf("render Markdown body: %w", err)
	}
	return canonicalRichContent(ctx, DraftBodyMarkdown, source, strings.NewReader(rendered.value.String()))
}

func canonicalRichContent(ctx context.Context, format DraftBodyFormat, source string, input io.Reader) (preparedDraftContent, error) {
	body, diagnostics, err := sanitizeEmailHTML(ctx, input)
	if err != nil {
		return preparedDraftContent{}, err
	}
	sanitized, err := renderSanitizedHTML(ctx, body)
	if err != nil {
		return preparedDraftContent{}, err
	}
	plain, err := renderPreparedDraftText(ctx, body, sanitized)
	if err != nil {
		return preparedDraftContent{}, err
	}
	if len(plain) > MaximumDraftBodyBytes {
		return preparedDraftContent{}, validationError("plain-text draft body exceeds 4 MiB")
	}
	return preparedDraftContent{
		Format: format, Source: source, Plain: plain, HTML: sanitized, Diagnostics: diagnostics,
	}, nil
}

type contentDiagnosticCollector struct {
	values []ContentDiagnostic
	seen   map[string]struct{}
}

func (collector *contentDiagnosticCollector) add(code, element, attribute string) {
	if collector == nil || code == "" {
		return
	}
	if collector.seen == nil {
		collector.seen = make(map[string]struct{})
	}
	key := code + "\x00" + element + "\x00" + attribute
	if _, exists := collector.seen[key]; exists {
		return
	}
	collector.seen[key] = struct{}{}
	collector.values = append(collector.values, ContentDiagnostic{
		Code: code, Element: element, Attribute: attribute,
	})
}

func contentDiagnosticsEqual(left, right []ContentDiagnostic) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
