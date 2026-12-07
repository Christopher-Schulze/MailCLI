package mail

import (
	"context"
	"errors"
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
	if err := store.UpsertAccountBinding(t.Context(), binding); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	store.decodes = 0
	for range 20 {
		document, err := store.LoadAccountBindings(t.Context())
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
	if err := store.UpsertAccountBinding(t.Context(), binding); err != nil {
		t.Fatalf("update binding: %v", err)
	}
	document, err := store.LoadAccountBindings(t.Context())
	if err != nil || document.Bindings[0].CredentialAccount != "second@gmail.com" || document.Bindings[0].SenderAliases[0] != "first@gmail.com" {
		t.Fatalf("load after own update = %+v, %v", document, err)
	}

	// An update by another writer is detected through the file identity.
	other := NewAccountBindingStore(path)
	binding.CredentialAccount = "third@gmail.com"
	if err := other.UpsertAccountBinding(t.Context(), binding); err != nil {
		t.Fatalf("external update: %v", err)
	}
	document, err = store.LoadAccountBindings(t.Context())
	if err != nil || document.Bindings[0].CredentialAccount != "third@gmail.com" {
		t.Fatalf("load after external update = %+v, %v", document, err)
	}
	if store.decodes != 3 {
		t.Fatalf("decodes = %d, want 3 (initial, after own update, after external update)", store.decodes)
	}
}

func TestAccountBindingLoadEndsWithTheCallersCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.json")
	store, ok := NewAccountBindingStore(path).(*fileAccountBindingStore)
	if !ok {
		t.Fatal("NewAccountBindingStore did not return the file store")
	}
	if err := store.UpsertAccountBinding(t.Context(), AccountBinding{AccountID: "ACCOUNT-1", SenderAliases: []string{"first@gmail.com"}, CredentialAccount: "first@gmail.com"}); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	store.decodes = 0
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if document, err := store.LoadAccountBindings(canceled); !errors.Is(err, context.Canceled) || len(document.Bindings) != 0 || store.decodes != 0 {
		t.Fatalf("canceled load = %+v, %v after %d decodes; want context.Canceled before reading", document, err, store.decodes)
	}
	if document, err := store.LoadAccountBindings(t.Context()); err != nil || len(document.Bindings) != 1 {
		t.Fatalf("load after a canceled caller = %+v, %v", document, err)
	}
}
