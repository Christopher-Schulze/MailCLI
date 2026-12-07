package mail

import (
	"path/filepath"
	"testing"
)

func TestAccountBindingLoadsDecodeOncePerFileVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.json")
	store, ok := NewAccountBindingStore(path).(*fileAccountBindingStore)
	if !ok {
		t.Fatal("NewAccountBindingStore did not return the file store")
	}
	binding := AccountBinding{AccountID: "ACCOUNT-1", SenderAliases: []string{"first@gmail.com"}, CredentialAccount: "first@gmail.com"}
	if err := store.UpsertAccountBinding(binding); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	store.decodes = 0
	for range 20 {
		document, err := store.LoadAccountBindings()
		if err != nil || len(document.Bindings) != 1 || document.Bindings[0].CredentialAccount != "first@gmail.com" {
			t.Fatalf("LoadAccountBindings() = %+v, %v", document, err)
		}
		// A caller changing its copy must not change later loads.
		document.Bindings[0].SenderAliases[0] = "changed@gmail.com"
		document.Bindings[0].CredentialAccount = "changed@gmail.com"
	}
	if store.decodes != 1 {
		t.Fatalf("decodes for 20 loads of one file version = %d, want 1", store.decodes)
	}

	// The invocation's own update is visible to the next load.
	binding.CredentialAccount = "second@gmail.com"
	if err := store.UpsertAccountBinding(binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	document, err := store.LoadAccountBindings()
	if err != nil || document.Bindings[0].CredentialAccount != "second@gmail.com" || document.Bindings[0].SenderAliases[0] != "first@gmail.com" {
		t.Fatalf("load after own update = %+v, %v", document, err)
	}

	// An update by another writer is detected through the file identity.
	other := NewAccountBindingStore(path)
	binding.CredentialAccount = "third@gmail.com"
	if err := other.UpsertAccountBinding(binding); err != nil {
		t.Fatalf("external update: %v", err)
	}
	document, err = store.LoadAccountBindings()
	if err != nil || document.Bindings[0].CredentialAccount != "third@gmail.com" {
		t.Fatalf("load after external update = %+v, %v", document, err)
	}
	if store.decodes != 3 {
		t.Fatalf("decodes = %d, want 3 (initial, after own update, after external update)", store.decodes)
	}
}
