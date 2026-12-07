package mailstore

func buildSearchText(item messageRecord, document mimeDocument) string {
	text, _ := buildSearchTextWithBody(item, document)
	return text
}

func buildSearchTextRepresentations(item messageRecord, document mimeDocument) searchTextRepresentations {
	original, bodyStart := buildSearchTextWithBody(item, document)
	text := newSearchTextRepresentations(original)
	text.bodyStart = bodyStart
	return text
}

// buildLoweredSearchText builds the folded form from the exact original
// representation used for snippets, including attachment-name ordering.
func buildLoweredSearchText(item messageRecord, document mimeDocument) string {
	return buildSearchTextRepresentations(item, document).folded
}

// AddLowered adds value with the shared Unicode search policy and collapsed
// whitespace.
func (b *collapsedSearchTextBuilder) AddLowered(value string) {
	b.add(foldSearchText(value))
}
