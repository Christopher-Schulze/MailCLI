package mailstore

import (
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"mailcli/internal/mail"
)

func normalizedSearchTerms(value string) []string {
	value = foldSearchText(value)
	var terms []string
	var current []byte
	flush := func() {
		if len(current) > 0 {
			term := string(current)
			current = current[:0]
			duplicate := slices.Contains(terms, term)
			if !duplicate {
				terms = append(terms, term)
			}
		}
	}
	for _, r := range value {
		if unicode.IsSpace(r) {
			flush()
		} else {
			current = utf8.AppendRune(current, r)
		}
	}
	flush()
	return terms
}

// foldSearchText defines the local search policy: canonical NFC normalization
// followed by Unicode simple lowercasing. Simple lowercasing keeps one rune
// per normalized input rune, so a boundary map is needed only when NFC changes
// the number of runes; full case-fold expansions such as ß -> ss would require
// a separate offset map.
func foldSearchText(value string) string {
	// ASCII is already NFC. ToLower returns unchanged input without allocating.
	for index := range len(value) {
		if value[index] >= utf8.RuneSelf {
			return foldUnicodeSearchText(value)
		}
	}
	return strings.ToLower(value)
}

func foldUnicodeSearchText(value string) string {
	if unicodeFoldUnchanged(value) {
		return value
	}
	value = norm.NFC.String(value)
	var folded strings.Builder
	folded.Grow(len(value))
	for _, r := range value {
		folded.WriteRune(unicode.ToLower(r))
	}
	return folded.String()
}

// unicodeFoldUnchanged reports valid NFC text whose every rune is already
// lowercase, which folding would return byte-identical. U+FFFD is excluded
// because it cannot be told apart from an invalid byte here.
func unicodeFoldUnchanged(value string) bool {
	for _, r := range value {
		if r == utf8.RuneError || unicode.ToLower(r) != r {
			return false
		}
	}
	return norm.NFC.IsNormalString(value)
}

type searchTextRepresentations struct {
	bodyStart int
	original  string
	folded    string
	// A nil map means folded and original text share rune boundaries. The map
	// is populated lazily when normalization changes those boundaries.
	foldedRuneBoundaries []int
}

func buildSearchTextRepresentations(item messageRecord, document mimeDocument) searchTextRepresentations {
	original, bodyStart := buildSearchTextWithBody(item, document)
	text := newSearchTextRepresentations(original)
	text.bodyStart = bodyStart
	return text
}

func newSearchTextRepresentations(original string) searchTextRepresentations {
	folded := foldSearchText(original)
	return searchTextRepresentations{
		original: original,
		folded:   folded,
	}
}

// foldedRuneBoundaries maps folded rune boundaries to original ones. A nil map
// with mapped=true is the identity, proven only when NFC leaves the text
// unchanged (simple lowercasing keeps one rune per rune). Equal rune counts
// alone prove nothing: an NFC contraction and expansion can cancel out.
// mapped=false means the segment walk did not cover the folded text.
func foldedRuneBoundaries(original, folded string) (boundaries []int, mapped bool) {
	if original == folded || norm.NFC.IsNormalString(original) {
		return nil, true
	}
	foldedRunes := utf8.RuneCountInString(folded)
	boundaries = make([]int, 1, foldedRunes+1)
	boundaries[0] = 0
	var iterator norm.Iter
	iterator.InitString(norm.NFC, original)
	originalRune := 0
	for !iterator.Done() {
		start := iterator.Pos()
		segment := iterator.Next()
		if len(segment) == 0 {
			break
		}
		originalRune += utf8.RuneCountInString(original[start:iterator.Pos()])
		for range utf8.RuneCount(segment) {
			boundaries = append(boundaries, originalRune)
		}
	}
	if len(boundaries) != foldedRunes+1 {
		return nil, false
	}
	return boundaries, true
}

func containsAllFoldedSearchTerms(folded string, terms []string) (bool, string) {
	first := ""
	for _, term := range terms {
		if !strings.Contains(folded, term) {
			return false, ""
		}
		if first == "" {
			first = term
		}
	}
	return len(terms) > 0, first
}

func validSearchBodyStart(text string, offset int) bool {
	return offset >= 0 && offset <= len(text) && (offset == 0 || offset == len(text) || text[offset] == ' ')
}

// snippetForMatch cuts the snippet around the first hit in the message body
// when the body contains the term; a hit that exists only in the header text
// (subject, sender, summary, recipients, attachment names) uses that text.
func snippetForMatch(representations *searchTextRepresentations, foldedTerm string) string {
	if foldedTerm != "" && representations.bodyStart < len(representations.original) && validSearchBodyStart(representations.original, representations.bodyStart) {
		offset := representations.bodyStart
		if representations.original[offset] == ' ' {
			offset++
		}
		// Header and body are separated by an ASCII space. Folding them at
		// that boundary is equivalent to folding the entire representation.
		foldedOffset := len(foldSearchText(representations.original[:offset]))
		if foldedOffset > len(representations.folded) {
			return snippetForFoldedSearchText(representations, foldedTerm)
		}
		body := searchTextRepresentations{original: representations.original[offset:], folded: representations.folded[foldedOffset:]}
		if strings.Contains(body.folded, foldedTerm) {
			snippet := snippetForFoldedSearchText(&body, foldedTerm)
			if len(body.original) == len(snippet) && offset > 4096 {
				return strings.Clone(snippet)
			}
			return snippet
		}
	}
	return snippetForFoldedSearchText(representations, foldedTerm)
}

func snippetFor(value string, term string) string {
	value = collapseSearchText(value)
	representations := newSearchTextRepresentations(value)
	return snippetForSearchText(&representations, term)
}

func snippetForSearchText(representations *searchTextRepresentations, term string) string {
	return snippetForFoldedSearchText(representations, foldSearchText(term))
}

func snippetForFoldedSearchText(representations *searchTextRepresentations, foldedTerm string) string {
	value := representations.original
	if value == "" {
		return ""
	}
	runeCount := utf8.RuneCountInString(value)
	foldedRuneCount := utf8.RuneCountInString(representations.folded)
	start := 0
	if foldedTerm != "" {
		byteIndex := strings.Index(representations.folded, foldedTerm)
		if byteIndex > 0 {
			start = max(utf8.RuneCountInString(representations.folded[:byteIndex])-maximumSnippetRunes/3, 0)
		}
	}
	end := min(start+maximumSnippetRunes, foldedRuneCount)
	prefix := ""
	suffix := ""
	boundaries := representations.foldedRuneBoundaries
	if boundaries == nil {
		var mapped bool
		boundaries, mapped = foldedRuneBoundaries(representations.original, representations.folded)
		if !mapped {
			// Shifted positions could cut the hit out of the excerpt; the
			// folded text contains it by construction.
			folded := searchTextRepresentations{original: representations.folded, folded: representations.folded}
			return snippetForFoldedSearchText(&folded, foldedTerm)
		}
		representations.foldedRuneBoundaries = boundaries
	}
	originalStart := originalRuneBoundary(boundaries, start)
	originalEnd := originalRuneBoundary(boundaries, end)
	if originalStart > 0 {
		prefix = "…"
	}
	if originalEnd < runeCount {
		suffix = "…"
	}
	startByte, endByte := runeByteRangeFast(value, originalStart, originalEnd)
	return prefix + value[startByte:endByte] + suffix
}

func originalRuneBoundary(boundaries []int, foldedBoundary int) int {
	if foldedBoundary < 0 {
		return 0
	}
	if len(boundaries) == 0 {
		return foldedBoundary
	}
	if foldedBoundary >= len(boundaries) {
		return boundaries[len(boundaries)-1]
	}
	return boundaries[foldedBoundary]
}

// runeByteRangeFast converts rune indices to byte indices in value.
func runeByteRangeFast(value string, startRune int, endRune int) (int, int) {
	index := 0
	startByte := 0
	for count := 0; count < endRune && index < len(value); count++ {
		if count == startRune {
			startByte = index
		}
		_, size := utf8.DecodeRuneInString(value[index:])
		index += size
	}
	if startRune == endRune {
		startByte = index
	}
	return startByte, index
}

func buildSearchTextWithBody(item messageRecord, document mimeDocument) (text string, bodyStart int) {
	var builder collapsedSearchTextBuilder
	builder.Grow(searchTextCapacity(item, document))
	for _, value := range []string{
		item.Subject, item.SenderName, item.SenderAddress, item.SummaryText,
	} {
		builder.Add(value)
	}
	for _, recipients := range [][]mail.Recipient{document.To, document.CC, document.BCC} {
		for _, recipient := range recipients {
			builder.Add(recipient.Name)
			builder.Add(recipient.Address)
		}
	}
	names := make([]string, 0, len(document.Parts))
	for _, part := range document.Parts {
		names = append(names, part.Name)
	}
	sort.Strings(names)
	for _, name := range names {
		builder.Add(name)
	}
	bodyStart = len(builder.String())
	builder.Add(document.Content)
	return builder.String(), bodyStart
}

func searchTextCapacity(item messageRecord, document mimeDocument) int {
	size := len(item.Subject) + len(item.SenderName) + len(item.SenderAddress) +
		len(item.SummaryText) + len(document.Content) + 5 + len(document.Parts)
	for _, recipients := range [][]mail.Recipient{document.To, document.CC, document.BCC} {
		size += 2 * len(recipients)
		for _, recipient := range recipients {
			size += len(recipient.Name) + len(recipient.Address)
		}
	}
	for _, part := range document.Parts {
		size += len(part.Name)
	}
	return size
}

type collapsedSearchTextBuilder struct {
	output       strings.Builder
	pendingSpace bool
}

func (b *collapsedSearchTextBuilder) Grow(size int) {
	b.output.Grow(size)
}

func (b *collapsedSearchTextBuilder) Add(value string) {
	b.add(norm.NFC.String(value))
}

// isInvisibleFormatRune reports the zero-width and hyphenation characters that
// marketing mail pads its preview text with. They carry no meaning, split words
// and fill snippets, so search text drops them.
func isInvisibleFormatRune(r rune) bool {
	switch r {
	case 0x00AD, 0x034F, 0x200B, 0x200C, 0x200D, 0x2060, 0xFEFF:
		return true
	default:
		return false
	}
}

func (b *collapsedSearchTextBuilder) add(value string) {
	if value != "" && b.output.Len() > 0 {
		b.pendingSpace = true
	}
	for _, r := range value {
		if isInvisibleFormatRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			b.pendingSpace = b.output.Len() > 0
			continue
		}
		if b.pendingSpace {
			b.output.WriteByte(' ')
			b.pendingSpace = false
		}
		b.output.WriteRune(r)
	}
}

func (b *collapsedSearchTextBuilder) String() string {
	return b.output.String()
}

func containsLike(value string) string {
	return "%" + escapeLike(value) + "%"
}

// asciiFoldSource returns the non-ASCII code point foldSearchText turns into
// the ASCII character, or 0 when none does. TestASCIIFoldSourcesAreExhaustive
// proves the list against every Unicode code point.
func asciiFoldSource(character byte) rune {
	switch character {
	case 'i':
		return 'İ' // LATIN CAPITAL LETTER I WITH DOT ABOVE, lowercased
	case 'k':
		return 'K' // KELVIN SIGN, NFC and lowercased
	case ';':
		return ';' // GREEK QUESTION MARK, NFC
	case '`':
		return '`' // GREEK VARIA, NFC
	}
	return 0
}

// asciiPrefilterLike returns a LIKE pattern for the unfolded column that
// every value whose fold contains the folded term also matches, or false when
// the folded term is not ASCII. Characters with a non-ASCII fold source
// become the single-character wildcard.
func asciiPrefilterLike(term string) (string, bool) {
	folded := foldSearchText(term)
	var builder strings.Builder
	builder.Grow(len(folded) + 4)
	builder.WriteByte('%')
	for index := range len(folded) {
		character := folded[index]
		switch {
		case character >= utf8.RuneSelf:
			return "", false
		case asciiFoldSource(character) != 0:
			builder.WriteByte('_')
		case character == '\\' || character == '%' || character == '_':
			builder.WriteByte('\\')
			builder.WriteByte(character)
		default:
			builder.WriteByte(character)
		}
	}
	builder.WriteByte('%')
	return builder.String(), true
}

func escapeLike(value string) string {
	var builder strings.Builder
	builder.Grow(len(value) + strings.Count(value, "\\") + strings.Count(value, "%") + strings.Count(value, "_"))
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			builder.WriteString("\\\\")
		case '%':
			builder.WriteString("\\%")
		case '_':
			builder.WriteString("\\_")
		default:
			builder.WriteByte(value[i])
		}
	}
	return builder.String()
}
