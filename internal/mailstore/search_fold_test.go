package mailstore

import (
	"math/rand/v2"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func TestSearchFoldUnicodePolicy(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"", ""}, {"ASCII Words\t123", "ascii words\t123"},
		{"Cafe\u0301", "café"}, {"İKẞΣς", "ikßσς"},
		{"\xffA\xc0\xaf", "�a��"}, {"�", "�"},
	} {
		t.Run(test.input, func(t *testing.T) {
			if got := foldSearchText(test.input); got != test.want {
				t.Fatalf("foldSearchText(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestSearchFoldMatchesStandardUnicodeMapping(t *testing.T) {
	check := func(value string) {
		t.Helper()
		if got, want := foldSearchText(value), strings.ToLower(norm.NFC.String(value)); got != want {
			t.Fatalf("foldSearchText(%q) = %q, want %q", value, got, want)
		}
	}
	for character := rune(0); character <= utf8.MaxRune; character++ {
		check(string(character))
	}
	for first := range 256 {
		for second := range 256 {
			check(string([]byte{byte(first), byte(second)}))
		}
	}
	random := rand.New(rand.NewPCG(17, 91))
	for range 10000 {
		var input [64]byte
		for index := range input {
			input[index] = byte(random.Uint32())
		}
		check(string(input[:]))
	}
}

// TestWindowedSearchMatchEqualsFullFold compares the windowed match against
// containsAllFoldedSearchTerms on the full fold, with windows small enough
// that terms straddle window ends and NFC sequences meet them.
func TestWindowedSearchMatchEqualsFullFold(t *testing.T) {
	runes := func(points ...rune) string { return string(points) }
	alphabet := []string{
		"a", "B", "e", "E", " ", runes(0x0301), runes(0x00e9), runes(0x00c9), "Cafe" + runes(0x0301),
		runes(0x0130), runes(0x212a), runes(0x00df), runes(0x1e9e), runes(0x03a3), runes(0x03c2),
		runes(0x200b), runes(0x00ad), runes(0x1100), runes(0x1161), runes(0x11a8), runes(0xac00),
		runes(0x65e5), runes(0xfffd), "\xff", "\xc0\xaf", runes('q', 0x0301, 0x0323), runes(0x0f73),
		runes(0x0344), runes(0x037e), runes(0x1fef), "K", "i",
	}
	termSources := []string{
		"cafe", runes('c', 'a', 'f', 0x00e9), "a b", runes(0x00e9), "ss", runes(0x00df), runes(0x03c3), "k",
		runes('i', 0x0307), runes(0x1100, 0x1161), runes(0xac00), runes(0x65e5), "ab", runes('e', 0x0301),
	}
	random := rand.New(rand.NewPCG(23, 1098))
	check := func(text string, terms []string, windowBytes int) {
		t.Helper()
		wantMatch, wantFirst := containsAllFoldedSearchTerms(foldSearchText(text), terms)
		gotMatch, gotFirst := containsAllSearchTermsInWindows(text, terms, windowBytes)
		if gotMatch != wantMatch || gotFirst != wantFirst {
			t.Fatalf("window %d, text %q, terms %q: got %t %q, want %t %q", windowBytes, text, terms, gotMatch, gotFirst, wantMatch, wantFirst)
		}
	}
	for range 20000 {
		var text strings.Builder
		for range 1 + random.IntN(40) {
			text.WriteString(alphabet[random.IntN(len(alphabet))])
		}
		terms := normalizedSearchTerms(termSources[random.IntN(len(termSources))] + " " + termSources[random.IntN(len(termSources))])
		for _, windowBytes := range []int{1, 2, 3, 5, 8, 13} {
			check(text.String(), terms, windowBytes)
		}
	}
	japan := runes(0x65e5, 0x672c)
	long := strings.Repeat("Prefix Words ", 6000) + "Cafe" + runes(0x0301) + " Gr" + runes(0x00fc, 0x00df) + "e " +
		strings.Repeat(japan, 30000) + " Needle"
	for _, query := range []string{
		runes('c', 'a', 'f', 0x00e9) + " gr" + runes(0x00fc, 0x00df) + "e needle", "prefix needle", "words absent", japan + " needle",
	} {
		check(long, normalizedSearchTerms(query), searchFoldWindowBytes)
	}
}

func TestWindowedSearchMatchKeepsNoFullFoldedCopy(t *testing.T) {
	text := strings.Repeat("Mixed Case Words ", 1<<16)
	terms := normalizedSearchTerms("absent")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if matched, _ := containsAllSearchTerms(text, terms); matched {
		t.Fatal("absent term matched")
	}
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= uint64(len(text))/4 {
		t.Fatalf("windowed match allocated %d bytes for %d bytes of text", allocated, len(text))
	}
}

func TestSearchFoldUnchangedASCIIAllocatesNothing(t *testing.T) {
	input := strings.Repeat("lowercase words 0123\n", 1024)
	var output string
	allocations := testing.AllocsPerRun(20, func() { output = foldSearchText(input) })
	if output != input || allocations != 0 {
		t.Fatalf("unchanged fold: equal=%t, allocations=%g", output == input, allocations)
	}
}

func BenchmarkSearchFold(b *testing.B) {
	for _, fixture := range []struct{ name, value string }{
		{"ascii_lower_1MiB", strings.Repeat("a", 1<<20)},
		{"ascii_mixed_1MiB", strings.Repeat("Hello World ", 87381)},
		{"unicode_normalization", strings.Repeat("Cafe\u0301 ", 1<<17)},
		{"unicode_unchanged_1MiB", strings.Repeat("caf\u00e9 gr\u00fc\u00dfe \u65e5\u672c\u8a9e ", 1<<16)},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(fixture.value)))
			for b.Loop() {
				if foldSearchText(fixture.value) == "" {
					b.Fatal("folding lost content")
				}
			}
		})
	}
}
