//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/statepaths"
)

func TestVisibleMirrorUIDsResolvesExactlyTheServerWindow(t *testing.T) {
	ctx := t.Context()
	store, err := OpenLinuxMirror(ctx, statepaths.Paths{Data: filepath.Join(t.TempDir(), "data")}, LinuxMirrorCreate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	inbox := mirrorFixtureMailbox(t, store, mirrorFixtureAccountA, "INBOX", 41)
	// 1,000 present local rows; the server later expunged most of them, but
	// the local mirror still shows them until the next synchronization.
	for first := uint32(1); first <= 1000; first += LinuxMirrorInventoryBatch {
		var headers []LinuxMirrorHeader
		for uid := first; uid < first+LinuxMirrorInventoryBatch && uid <= 1000; uid++ {
			headers = append(headers, LinuxMirrorHeader{UID: uid})
		}
		if err := store.CommitInventory(ctx, inbox, headers, nil); err != nil {
			t.Fatal(err)
		}
	}
	inbox, err = store.Mailbox(ctx, mirrorFixtureAccountA, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	gapped := func(first, last uint32) []uint32 {
		var uids []uint32
		for uid := first; uid <= last; uid += 10 {
			uids = append(uids, uid)
		}
		return uids
	}
	tests := []struct {
		name    string
		window  []uint32
		wantNew int
	}{
		{name: "server window with expunged gaps", window: gapped(10, 1000), wantNew: 0},
		{name: "half of the window absent locally", window: append(gapped(510, 1000), gapped(1010, 1500)...), wantNew: 50},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if len(test.window) != 100 {
				t.Fatalf("window has %d UIDs, want the 100-message inventory window", len(test.window))
			}
			known, err := visibleMirrorUIDs(ctx, store.database, inbox, test.window)
			if err != nil {
				t.Fatal(err)
			}
			newCount := 0
			for _, uid := range test.window {
				_, exists := known[uid]
				if !exists {
					newCount++
				}
				if exists != (uid <= 1000) {
					t.Fatalf("UID %d known = %t, want %t", uid, exists, uid <= 1000)
				}
			}
			if newCount != test.wantNew || len(known) != 100-test.wantNew {
				t.Fatalf("new = %d, known = %d; want %d new", newCount, len(known), test.wantNew)
			}
		})
	}

	encoded, err := json.Marshal([]uint32{1, 2})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := store.database.QueryContext(ctx, "EXPLAIN QUERY PLAN "+visibleMirrorUIDsQuery,
		inbox.AccountID, inbox.ID, inbox.UIDValidity, string(encoded))
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "SEARCH mirror_memberships USING") || !strings.Contains(joined, "uid=?") {
		t.Fatalf("membership lookup does not use the primary key per UID:\n%s", joined)
	}
}
