package mailstore

import (
	"context"
	"testing"

	"mailcli/internal/mail"
)

// BenchmarkRepeatedLocalStateLoads measures the local state one 50-item batch
// reads per item: the account's mailbox cache and the account bindings.
func BenchmarkRepeatedLocalStateLoads(b *testing.B) {
	fixture := newMutationIdentityFixture(b)
	bindings := mail.NewAccountBindingStore(fixture.bindingPath)
	store, err := Open(context.Background(), Config{
		MailRoot: fixture.mailRoot, ActiveAccountURLs: fixture.activeAccountURLs, AccountBindings: bindings,
	})
	if err != nil {
		b.Fatalf("open store: %v", err)
	}
	defer closeTestResource(b, store, "test store")
	b.ReportAllocs()
	for b.Loop() {
		for range 50 {
			if _, err := store.loadMailboxCache(context.Background(), testAccountID); err != nil {
				b.Fatal(err)
			}
			if _, err := bindings.LoadAccountBindings(context.Background()); err != nil {
				b.Fatal(err)
			}
		}
	}
}
