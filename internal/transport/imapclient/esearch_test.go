package imapclient

import (
	"bufio"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type inventoryCommandCounts struct {
	mu       sync.Mutex
	searches int
	fetches  int
}

func (counts *inventoryCommandCounts) snapshot() (int, int) {
	counts.mu.Lock()
	defer counts.mu.Unlock()
	return counts.searches, counts.fetches
}

// inventoryServer serves five messages with sparse UIDs. With rejectSearch it
// answers the ESEARCH form with BAD.
func inventoryServer(t *testing.T, capabilities string, rejectSearch bool, counts *inventoryCommandCounts) func(*bufio.Writer, string, string, []string) error {
	t.Helper()
	uids := []int{4, 8, 19, 25, 300}
	return func(w *bufio.Writer, tag, verb string, args []string) error {
		switch verb {
		case "EXAMINE":
			_, err := fmt.Fprintf(w, "* 5 EXISTS\r\n* OK [UIDVALIDITY 303]\r\n* OK [UIDNEXT 301]\r\n%s OK [READ-ONLY] selected\r\n", tag)
			return err
		case "UID":
			counts.mu.Lock()
			counts.searches++
			counts.mu.Unlock()
			if len(args) != 5 || !slices.Equal(args[:4], []string{"SEARCH", "RETURN", "(COUNT)", "UID"}) {
				return fmt.Errorf("unexpected UID command %v", args)
			}
			if rejectSearch {
				_, err := fmt.Fprintf(w, "%s BAD RETURN not supported here\r\n", tag)
				return err
			}
			last, err := strconv.Atoi(strings.TrimPrefix(args[4], "1:"))
			if err != nil {
				return fmt.Errorf("unexpected UID range %q", args[4])
			}
			count := 0
			for _, uid := range uids {
				if uid <= last {
					count++
				}
			}
			_, err = fmt.Fprintf(w, "* ESEARCH (TAG \"%s\") UID COUNT %d\r\n%s OK searched\r\n", tag, count, tag)
			return err
		case "FETCH":
			counts.mu.Lock()
			counts.fetches++
			counts.mu.Unlock()
			var first, last int
			if len(args) != 2 || args[1] != "(UID)" {
				return fmt.Errorf("unexpected inventory arguments %v", args)
			}
			if _, err := fmt.Sscanf(args[0], "%d:%d", &first, &last); err != nil || first < 1 || last < first || last > len(uids) {
				return fmt.Errorf("unexpected inventory range %q", args[0])
			}
			for sequence := first; sequence <= last; sequence++ {
				if _, err := fmt.Fprintf(w, "* %d FETCH (UID %d)\r\n", sequence, uids[sequence-1]); err != nil {
					return err
				}
			}
			_, err := fmt.Fprintf(w, "%s OK fetched\r\n", tag)
			return err
		default:
			return fmt.Errorf("unexpected command %s %v", verb, args)
		}
	}
}

func TestMirrorInventoryLocatesBoundsWithESearch(t *testing.T) {
	for _, test := range []struct {
		name           string
		capabilities   string
		rejectSearch   bool
		wantSearches   int
		wantMinFetches int
		wantMaxFetches int
	}{
		{name: "esearch", capabilities: "IMAP4rev1 ESEARCH", wantSearches: 2, wantMinFetches: 1, wantMaxFetches: 1},
		{name: "no esearch", capabilities: "IMAP4rev1", wantSearches: 0, wantMinFetches: 4, wantMaxFetches: 7},
		{name: "rejected esearch", capabilities: "IMAP4rev1 ESEARCH", rejectSearch: true, wantSearches: 1, wantMinFetches: 4, wantMaxFetches: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			counts := &inventoryCommandCounts{}
			client, config := mirrorProtocolServer(t, test.capabilities, 1, inventoryServer(t, test.capabilities, test.rejectSearch, counts))
			err := client.WithMirrorMailbox(t.Context(), config, "INBOX", MirrorObserveOnly, MirrorCheckpoint{}, func(mailbox *MirrorMailbox) error {
				batch, err := mailbox.Inventory(t.Context(), 300, 8, 256, MirrorUIDsOnly)
				if err != nil {
					return err
				}
				if len(batch.Entries) != 2 || batch.Entries[0].UID != 19 || batch.Entries[1].UID != 25 || !batch.ReachedBase {
					t.Fatalf("inventory between 8 and 300 = %+v", batch)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			searches, fetches := counts.snapshot()
			if searches != test.wantSearches || fetches < test.wantMinFetches || fetches > test.wantMaxFetches {
				t.Fatalf("SEARCH commands = %d, FETCH commands = %d; want %d and %d to %d",
					searches, fetches, test.wantSearches, test.wantMinFetches, test.wantMaxFetches)
			}
		})
	}
}

func TestParseESearchCount(t *testing.T) {
	for _, test := range []struct {
		name    string
		line    string
		count   uint32
		matched bool
		wantErr bool
	}{
		{name: "quoted tag", line: `* ESEARCH (TAG "A7") UID COUNT 17`, count: 17, matched: true},
		{name: "atom tag", line: `* ESEARCH (TAG A7) UID COUNT 0`, count: 0, matched: true},
		{name: "extra items", line: `* esearch (tag "A7") uid MIN 2 COUNT 3 MAX 9`, count: 3, matched: true},
		{name: "other untagged", line: `* 5 EXISTS`},
		{name: "plain search", line: `* SEARCH 1 2`},
		{name: "no correlator", line: `* ESEARCH UID COUNT 3`, matched: true, wantErr: true},
		{name: "other tag", line: `* ESEARCH (TAG "A8") UID COUNT 3`, matched: true, wantErr: true},
		{name: "no UID indicator", line: `* ESEARCH (TAG "A7") COUNT 3`, matched: true, wantErr: true},
		{name: "no count", line: `* ESEARCH (TAG "A7") UID MIN 2`, matched: true, wantErr: true},
		{name: "repeated count", line: `* ESEARCH (TAG "A7") UID COUNT 2 COUNT 3`, matched: true, wantErr: true},
		{name: "signed count", line: `* ESEARCH (TAG "A7") UID COUNT +3`, matched: true, wantErr: true},
		{name: "count overflow", line: `* ESEARCH (TAG "A7") UID COUNT 4294967296`, matched: true, wantErr: true},
		{name: "list value", line: `* ESEARCH (TAG "A7") UID MODSEQ (5) COUNT 3`, matched: true, wantErr: true},
		{name: "odd pairs", line: `* ESEARCH (TAG "A7") UID COUNT`, matched: true, wantErr: true},
		{name: "open quote", line: `* ESEARCH (TAG "A7) UID COUNT 3`, matched: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			count, matched, err := parseESearchCount(test.line, "A7")
			if count != test.count || matched != test.matched || (err != nil) != test.wantErr {
				t.Fatalf("parseESearchCount(%q) = %d, %v, %v", test.line, count, matched, err)
			}
		})
	}
}

func FuzzParseESearchCount(f *testing.F) {
	for _, seed := range []string{
		`* ESEARCH (TAG "A7") UID COUNT 17`,
		`* ESEARCH (TAG A7) UID MIN 2 COUNT 3 MAX 9 ALL 2,10:11`,
		`* ESEARCH (TAG "A7") UID COUNT 4294967295`,
		`* ESEARCH UID COUNT 3`,
		`* 3 EXPUNGE`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, line string) {
		count, matched, err := parseESearchCount(line, "A7")
		if !matched && (err != nil || count != 0) {
			t.Fatalf("unmatched line %q returned %d, %v", line, count, err)
		}
		if err != nil && count != 0 {
			t.Fatalf("rejected line %q returned count %d", line, count)
		}
		if matched && err == nil {
			// An accepted response names COUNT and formats back to the same value.
			if !slices.ContainsFunc(strings.Fields(line), func(field string) bool { return strings.EqualFold(field, "COUNT") }) {
				t.Fatalf("accepted %q without a COUNT item", line)
			}
			again, rematched, reErr := parseESearchCount(fmt.Sprintf(`* ESEARCH (TAG "A7") UID COUNT %d`, count), "A7")
			if again != count || !rematched || reErr != nil {
				t.Fatalf("round trip of COUNT %d = %d, %v, %v", count, again, rematched, reErr)
			}
		}
	})
}
