package mailstore

import (
	"context"
	"database/sql"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
)

// The SQL prefilter is sound only if no non-ASCII code point other than the
// listed ones folds to ASCII. This fails when a Go or Unicode update adds one.
func TestASCIIFoldSourcesAreExhaustive(t *testing.T) {
	t.Parallel()
	found := map[rune]string{}
	for r := rune(utf8.RuneSelf); r <= utf8.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		folded := foldSearchText(string(r))
		for index := range len(folded) {
			if folded[index] < utf8.RuneSelf {
				found[r] = folded
				break
			}
		}
	}
	want := map[rune]string{}
	for character := range byte(utf8.RuneSelf) {
		if source := asciiFoldSource(character); source != 0 {
			want[source] = string(character)
		}
	}
	if len(found) != len(want) {
		t.Fatalf("non-ASCII code points folding to ASCII = %q, want %q", found, want)
	}
	for source, target := range want {
		if found[source] != target {
			t.Fatalf("fold(%U) = %q, want %q (all: %q)", source, found[source], target, found)
		}
	}
}

func TestASCIIPrefilterLikePattern(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		term, want string
		ok         bool
	}{
		{"Status", "%status%", true},
		{"Invoice", "%_nvo_ce%", true},
		{"100%_a\\b", `%100\%\_a\\b%`, true},
		{"İ;`K", "%____%", true},
		{"über", "", false},
	} {
		got, ok := asciiPrefilterLike(test.term)
		if got != test.want || ok != test.ok {
			t.Fatalf("asciiPrefilterLike(%q) = %q, %v; want %q, %v", test.term, got, ok, test.want, test.ok)
		}
	}
}

// Rows holding every fold source, NFD text, LIKE metacharacters and random
// mixes must select the same rows with and without the prefilter, and the
// prefilter must keep the Go fold away from rows that cannot match.
func TestFoldedContainsPrefilterMatchesExactFold(t *testing.T) {
	t.Parallel()
	var foldCalls atomic.Int64
	database := sql.OpenDB(&sqliteConnector{
		driver: &sqlite3.SQLiteDriver{ConnectHook: func(connection *sqlite3.SQLiteConn) error {
			return connection.RegisterFunc(searchFoldSQLName, func(value string) string {
				foldCalls.Add(1)
				return foldSearchText(value)
			}, true)
		}},
		dsn: ":memory:",
	})
	database.SetMaxOpenConns(1)
	closeTestResource(t, database, "prefilter database")
	ctx := context.Background()
	if _, err := database.ExecContext(ctx, "CREATE TABLE value_rows (value TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	pieces := []string{
		"İstanbul", "KELVIN K", "a;b", "x`y", "Café", "Café", "ÜBER", "über",
		"100%_off\\", "Status", "STATUS report", "invoice", "İNVOİCE", "k", ";", "`", " ", "é",
	}
	values := slices.Clone(pieces)
	random := rand.New(rand.NewPCG(1052, 1))
	for range 400 {
		var builder strings.Builder
		for range 1 + random.IntN(4) {
			builder.WriteString(pieces[random.IntN(len(pieces))])
		}
		values = append(values, builder.String())
	}
	for _, value := range values {
		if _, err := database.ExecContext(ctx, "INSERT INTO value_rows (value) VALUES (?)", value); err != nil {
			t.Fatalf("insert %q: %v", value, err)
		}
	}
	terms := []string{
		"i", "k", ";", "`", "istanbul", "kelvin k", "über", "%", "_", "\\", "cafe", "café", "İ", "invoice",
		"status", "a;b", "x`y", "100%_", "é", "absent",
	}
	for range 60 {
		value := values[random.IntN(len(values))]
		runes := []rune(value)
		start := random.IntN(len(runes))
		terms = append(terms, string(runes[start:start+1+random.IntN(len(runes)-start)]))
	}
	selectRows := func(condition string, arguments []any) []string {
		rows, err := database.QueryContext(ctx, "SELECT value FROM value_rows WHERE "+condition+" ORDER BY rowid", arguments...)
		if err != nil {
			t.Fatalf("query %s: %v", condition, err)
		}
		var selected []string
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				t.Fatalf("scan: %v", err)
			}
			selected = append(selected, value)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows: %v", err)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("close rows: %v", err)
		}
		return selected
	}
	exactCondition := searchFoldSQL("value") + " LIKE " + searchFoldSQL("?") + ` ESCAPE '\'`
	for _, term := range terms {
		want := selectRows(exactCondition, []any{containsLike(term)})
		condition, arguments := foldedContainsSQL("value", term)
		if got := selectRows(condition, arguments); !slices.Equal(got, want) {
			t.Fatalf("term %q: prefiltered rows %q, exact rows %q", term, got, want)
		}
	}
	foldCalls.Store(0)
	exactRows := selectRows(exactCondition, []any{containsLike("absent")})
	exactCalls := foldCalls.Swap(0)
	condition, arguments := foldedContainsSQL("value", "absent")
	prefilteredRows := selectRows(condition, arguments)
	prefilteredCalls := foldCalls.Load()
	if len(exactRows) != 0 || len(prefilteredRows) != 0 {
		t.Fatalf("absent term selected rows: exact %q, prefiltered %q", exactRows, prefilteredRows)
	}
	if exactCalls < int64(len(values)) || prefilteredCalls > 1 {
		t.Fatalf("fold calls for a non-matching term: exact %d, prefiltered %d over %d rows; want the prefilter to skip the fold",
			exactCalls, prefilteredCalls, len(values))
	}
	t.Logf("fold calls over %d rows for a non-matching term: exact %d, prefiltered %d", len(values), exactCalls, prefilteredCalls)
}
