package mailstore

import (
	"context"
	"testing"

	"mailcli/internal/mail"
)

func TestMailboxCacheParsesOncePerFileVersion(t *testing.T) {
	fixture := newMutationIdentityFixture(t)
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs,
		AccountBindings: mail.NewAccountBindingStore(fixture.bindingPath),
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer closeTestResource(t, store, "test store")
	for range 20 {
		cache, err := store.loadMailboxCache(context.Background(), testAccountID)
		if err != nil || len(cache.Mailboxes) != 3 {
			t.Fatalf("loadMailboxCache() = %d mailboxes, %v; want 3", len(cache.Mailboxes), err)
		}
	}
	if store.mailboxCacheParses != 1 {
		t.Fatalf("parses for 20 loads of one file version = %d, want 1", store.mailboxCacheParses)
	}
	if _, err := store.loadMailboxCache(context.Background(), secondaryCatalogAccountID); err != nil {
		t.Fatalf("load second account: %v", err)
	}
	if store.mailboxCacheParses != 2 {
		t.Fatalf("parses after a second account = %d, want 2", store.mailboxCacheParses)
	}

	// Mail rewrites the file: the next load parses the new content.
	writeMutationIdentityMailboxCache(t, fixture.mailRoot, testAccountID, []string{"INBOX", "Archive", "Sent", "Projects"})
	cache, err := store.loadMailboxCache(context.Background(), testAccountID)
	if err != nil || len(cache.Mailboxes) != 4 {
		t.Fatalf("load after rewrite = %d mailboxes, %v; want 4", len(cache.Mailboxes), err)
	}
	if store.mailboxCacheParses != 3 {
		t.Fatalf("parses after rewrite = %d, want 3", store.mailboxCacheParses)
	}
}
