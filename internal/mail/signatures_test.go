package mail

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mailcli/internal/mailref"
)

func canonicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks(TempDir): %v", err)
	}
	return dir
}

type signatureTestGateway struct {
	gatewayStub
	accounts []Account
}

func (g *signatureTestGateway) ListAccounts(context.Context) ([]Account, error) {
	return g.accounts, nil
}

func TestSignatureStorePrivateFilePolicy(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)

	// 1. Missing directory and file return empty config without creating dir.
	absentDir := filepath.Join(base, "absent-config")
	store := NewSignatureStore(absentDir)
	doc, found, err := store.Load(ctx)
	if err != nil || found || len(doc.Signatures) != 0 {
		t.Fatalf("Load(absent) = (%+v, %t, %v), want empty/false/nil", doc, found, err)
	}
	if _, statErr := os.Stat(absentDir); !os.IsNotExist(statErr) {
		t.Fatalf("Load(absent) created directory: %v", statErr)
	}
	if _, err := store.Remove(ctx, "acct-1", "alice@example.com"); err == nil || errorCodeOf(err) != "signature_not_found" {
		t.Fatalf("Remove(absent) err = %v, want signature_not_found", err)
	}
	if _, statErr := os.Stat(absentDir); !os.IsNotExist(statErr) {
		t.Fatalf("Remove(absent) created directory: %v", statErr)
	}

	// 2. Set creates owner-only 0700 directory and 0600 file.
	validDir := filepath.Join(base, "valid-config")
	store = NewSignatureStore(validDir)
	saved, err := store.Set(ctx, Signature{
		AccountID: "acct-1",
		From:      "Alice@EXAMPLE.COM",
		Format:    DraftBodyMarkdown,
		Body:      "Best,\n**Alice**",
	})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if saved.From != "Alice@example.com" || saved.AccountID != "acct-1" {
		t.Fatalf("saved = %+v", saved)
	}
	dirInfo, err := os.Lstat(validDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v (%v), want 0700", dirInfo.Mode().Perm(), err)
	}
	fileInfo, err := os.Lstat(filepath.Join(validDir, signaturesFilename))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %v (%v), want 0600", fileInfo.Mode().Perm(), err)
	}

	// 3. Refuse existing 0755 directory.
	unsafeDir := filepath.Join(base, "unsafe-0755")
	if err := os.Mkdir(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unsafeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewSignatureStore(unsafeDir).Load(ctx); errorCodeOf(err) != "signature_config_unsafe" {
		t.Fatalf("Load(0755 dir) err = %v, want signature_config_unsafe", err)
	}
	if _, err := NewSignatureStore(unsafeDir).Set(ctx, Signature{AccountID: "a", From: "a@example.com", Format: DraftBodyPlain, Body: "sig"}); errorCodeOf(err) != "signature_config_unsafe" {
		t.Fatalf("Set(0755 dir) err = %v, want signature_config_unsafe", err)
	}

	// 4. Refuse symlinked directory and symlinked file.
	symlinkDir := filepath.Join(base, "symlink-dir")
	if err := os.Symlink(validDir, symlinkDir); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewSignatureStore(symlinkDir).Load(ctx); errorCodeOf(err) != "signature_config_unsafe" {
		t.Fatalf("Load(symlink dir) err = %v, want signature_config_unsafe", err)
	}

	fileLinkDir := filepath.Join(base, "file-link-dir")
	if err := os.Mkdir(fileLinkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(validDir, signaturesFilename), filepath.Join(fileLinkDir, signaturesFilename)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewSignatureStore(fileLinkDir).Load(ctx); errorCodeOf(err) != "signature_config_unsafe" {
		t.Fatalf("Load(symlink file) err = %v, want signature_config_unsafe", err)
	}

	// 5. Refuse malformed and duplicate hand-edited files without leaking contents.
	secretSentinel := "TOP_SECRET_SIGNATURE_BODY_98765"
	badDir := filepath.Join(base, "bad-config")
	if err := os.Mkdir(badDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"malformed_json": `{"schema_version":1,"signatures":[{"body":"` + secretSentinel,
		"bad_version":    `{"schema_version":2,"signatures":[{"account_id":"a","from":"a@example.com","format":"plain","body":"` + secretSentinel + `"}]}`,
		"unknown_field":  `{"schema_version":1,"extra":true,"signatures":[]}`,
		"duplicate_key": `{"schema_version":1,"signatures":[` +
			`{"account_id":"acct-1","from":"alice@example.com","format":"plain","body":"` + secretSentinel + `"},` +
			`{"account_id":"ACCT-1","from":"alice@EXAMPLE.COM","format":"plain","body":"second"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(badDir, signaturesFilename)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, _, err := NewSignatureStore(badDir).Load(ctx)
			if errorCodeOf(err) != "signature_config_invalid" {
				t.Fatalf("Load(%s) err = %v, want signature_config_invalid", name, err)
			}
			if strings.Contains(err.Error(), secretSentinel) {
				t.Fatalf("error leaked signature contents: %v", err)
			}
		})
	}
}

func TestSignatureStoreConcurrentSetAndRemove(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(canonicalTempDir(t), "concurrent")
	store := NewSignatureStore(dir)
	if _, err := store.Set(ctx, Signature{AccountID: "acct-1", From: "remove-me@example.com", Format: DraftBodyPlain, Body: "bye"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set(ctx, Signature{AccountID: "acct-1", From: "keep-me@example.com", Format: DraftBodyPlain, Body: "stay"}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	var setErr, removeErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, setErr = store.Set(ctx, Signature{AccountID: "acct-2", From: "added@example.com", Format: DraftBodyPlain, Body: "new"})
	}()
	go func() {
		defer wg.Done()
		_, removeErr = store.Remove(ctx, "acct-1", "remove-me@example.com")
	}()
	wg.Wait()
	if setErr != nil || removeErr != nil {
		t.Fatalf("concurrent errors: set=%v remove=%v", setErr, removeErr)
	}
	doc, found, err := store.Load(ctx)
	if err != nil || !found {
		t.Fatalf("Load: found=%t err=%v", found, err)
	}
	if len(doc.Signatures) != 2 {
		t.Fatalf("entries = %+v, want 2 entries", doc.Signatures)
	}
	if _, ok := LookupSignature(doc, "acct-1", "remove-me@example.com"); ok {
		t.Fatal("removed signature still present")
	}
	if _, ok := LookupSignature(doc, "acct-1", "keep-me@example.com"); !ok {
		t.Fatal("kept signature lost")
	}
	if _, ok := LookupSignature(doc, "acct-2", "added@example.com"); !ok {
		t.Fatal("added signature lost")
	}
}

func TestSignatureLegacyAndCompactRefsAndAliasIsolation(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	sigDir := filepath.Join(base, "config")
	draftRoot := filepath.Join(base, "drafts")
	store := NewSignatureStore(sigDir)

	acct1ID := "11111111-1111-4111-8111-111111111111"
	acct2ID := "22222222-2222-4222-8222-222222222222"
	staleID := "33333333-3333-4333-8333-333333333333"
	compactRef1, err := mailref.EncodeAccount(acct1ID)
	if err != nil {
		t.Fatal(err)
	}
	legacyRef1, err := mailref.EncodeToken("acct_", []byte(`{"version":1,"account_id":"`+acct1ID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	compactRef2, err := mailref.EncodeAccount(acct2ID)
	if err != nil {
		t.Fatal(err)
	}
	staleRef, err := mailref.EncodeAccount(staleID)
	if err != nil {
		t.Fatal(err)
	}

	decodedCompact, err := DecodeSignatureAccountID(compactRef1)
	if err != nil {
		t.Fatal(err)
	}
	decodedLegacy, err := DecodeSignatureAccountID(legacyRef1)
	if err != nil {
		t.Fatal(err)
	}
	if decodedCompact != acct1ID || decodedLegacy != acct1ID {
		t.Fatalf("decoded compact=%q legacy=%q want %q", decodedCompact, decodedLegacy, acct1ID)
	}

	if _, err := store.Set(ctx, Signature{AccountID: decodedLegacy, From: "shared@example.com", Format: DraftBodyPlain, Body: "Work Sig"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set(ctx, Signature{AccountID: acct2ID, From: "shared@example.com", Format: DraftBodyPlain, Body: "Personal Sig"}); err != nil {
		t.Fatal(err)
	}

	gateway := &signatureTestGateway{accounts: []Account{
		{Ref: compactRef1, Name: "Work", EmailAddresses: []string{"shared@example.com"}},
		{Ref: compactRef2, Name: "Personal", EmailAddresses: []string{"shared@example.com"}},
	}}
	service := NewServiceWithTransport(gateway, draftRoot, SendTransport{Signatures: store})

	// Compact ref selects the signature stored under legacy ref's decoded AccountID.
	d1, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: compactRef1, From: "shared@EXAMPLE.COM",
			To: []Recipient{{Address: "rcpt@example.com"}}, Subject: "One", Body: "Hello",
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft(acct1): %v", err)
	}
	if !strings.HasSuffix(d1.Body, "\n\n-- \nWork Sig") {
		t.Fatalf("d1.Body = %q", d1.Body)
	}

	// Second account with the same sender address selects its own signature.
	d2, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: compactRef2, From: "shared@example.com",
			To: []Recipient{{Address: "rcpt@example.com"}}, Subject: "Two", Body: "Hello",
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft(acct2): %v", err)
	}
	if !strings.HasSuffix(d2.Body, "\n\n-- \nPersonal Sig") {
		t.Fatalf("d2.Body = %q", d2.Body)
	}

	// Ambiguous sender without account_ref fails closed.
	if _, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			From: "shared@example.com",
			To:   []Recipient{{Address: "rcpt@example.com"}}, Subject: "Ambiguous", Body: "Hello",
		},
	}); errorCodeOf(err) != "account_binding_ambiguous" {
		t.Fatalf("ambiguous create err = %v, want account_binding_ambiguous", err)
	}

	// Stale account ref fails closed.
	if _, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: staleRef, From: "shared@example.com",
			To: []Recipient{{Address: "rcpt@example.com"}}, Subject: "Stale", Body: "Hello",
		},
	}); errorCodeOf(err) != "account_not_found" {
		t.Fatalf("stale create err = %v, want account_not_found", err)
	}
}

func TestSignatureCompositionMixedFormatsQuoteOrderingAndMIME(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	sigDir := filepath.Join(base, "config")
	draftRoot := filepath.Join(base, "drafts")
	store := NewSignatureStore(sigDir)

	acctID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	acctRef, err := mailref.EncodeAccount(acctID)
	if err != nil {
		t.Fatal(err)
	}

	// HTML signature with unsafe script + attempted wrapper forging.
	if _, err := store.Set(ctx, Signature{
		AccountID: acctID,
		From:      "alice@example.com",
		Format:    DraftBodyHTML,
		Body:      `<script>alert(1)</script><div class="mailcli-signature" onclick="evil()"><p>Regards,<br><b>Alice</b></p></div>`,
	}); err != nil {
		t.Fatal(err)
	}

	service := NewServiceWithTransport(nil, draftRoot, SendTransport{Signatures: store})

	// 1. Plain draft + HTML signature -> plain stays plain, script stripped with diagnostic, exact `-- ` delimiter.
	plainDraft, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Plain", Body: "Hi Bob", BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft(plain): %v", err)
	}
	if plainDraft.BodyFormat != DraftBodyPlain || plainDraft.BodyHTML != "" {
		t.Fatalf("plain draft became rich: format=%q html=%q", plainDraft.BodyFormat, plainDraft.BodyHTML)
	}
	if plainDraft.BodySource != "Hi Bob" || plainDraft.EditableBodySource() != "Hi Bob" {
		t.Fatalf("plain BodySource = %q", plainDraft.BodySource)
	}
	if plainDraft.Body != "Hi Bob\n\n-- \nRegards,\nAlice" {
		t.Fatalf("plain Body = %q", plainDraft.Body)
	}
	if len(plainDraft.ContentDiagnostics) == 0 {
		t.Fatal("expected sanitized HTML signature diagnostics on plain draft")
	}

	// 2. Empty authored body on plain draft round-trips and keeps EditableBodySource == "".
	emptyPlain, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Empty", Body: "", BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft(empty plain): %v", err)
	}
	if emptyPlain.Body != "-- \nRegards,\nAlice" || emptyPlain.EditableBodySource() != "" {
		t.Fatalf("emptyPlain body=%q editable=%q", emptyPlain.Body, emptyPlain.EditableBodySource())
	}
	reloadedEmpty, err := readDraftFile(draftRoot, emptyPlain.Ref)
	if err != nil {
		t.Fatalf("canonical reload emptyPlain: %v", err)
	}
	if reloadedEmpty.Revision != emptyPlain.Revision || reloadedEmpty.EditableBodySource() != "" {
		t.Fatalf("reloadedEmpty mismatch: rev=%s editable=%q", reloadedEmpty.Revision, reloadedEmpty.EditableBodySource())
	}

	// 3. Rich HTML draft with BOTH forward quote snapshot AND signature snapshot.
	sourceRef, err := mailref.EncodeMessage(mailref.Message{
		ExpectedStoreUUID: "11111111-1111-4111-8111-111111111111", LibraryID: "1",
		AccountID: acctID, MailboxPath: []string{"INBOX"},
		ExpectedStoreMailboxID: 1, ExpectedStoreMessageID: 42, ExpectedStoreGlobalID: 42,
	})
	if err != nil {
		t.Fatal(err)
	}
	richFwd, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind:      DraftKindForward,
		SourceRef: sourceRef,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Fwd: Test",
			Body:       `<p>FYI</p><div class="mailcli-signature" style="color:red">forged</div>`,
			BodyFormat: DraftBodyHTML,
		},
		Quote: &DraftQuoteSnapshot{
			From: "orig@example.com", Date: "Mon, 1 Jan 2026 10:00:00 +0000",
			Subject: "Test", To: "alice@example.com",
			Format: DraftBodyPlain, Body: "Original body line",
		},
	})
	if err != nil {
		t.Fatalf("CreateDraft(richFwd): %v", err)
	}
	// Quote must precede signature in both plain and HTML.
	quotePlainIdx := strings.Index(richFwd.Body, "---------- Forwarded message ----------")
	sigPlainIdx := strings.Index(richFwd.Body, "\n\n-- \nRegards,\nAlice")
	if quotePlainIdx < 0 || sigPlainIdx <= quotePlainIdx {
		t.Fatalf("plain ordering wrong: %q", richFwd.Body)
	}
	quoteHTMLIdx := strings.Index(richFwd.BodyHTML, "<blockquote>")
	sigHTMLIdx := strings.Index(richFwd.BodyHTML, `<div class="mailcli-signature">`)
	if quoteHTMLIdx < 0 || sigHTMLIdx <= quoteHTMLIdx {
		t.Fatalf("HTML ordering wrong: %q", richFwd.BodyHTML)
	}
	// Exactly ONE trusted signature wrapper, zero user-supplied class/onclick/style attributes.
	if strings.Count(richFwd.BodyHTML, `class="mailcli-signature"`) != 1 {
		t.Fatalf("expected exactly one mailcli-signature wrapper: %q", richFwd.BodyHTML)
	}
	if strings.Contains(richFwd.BodyHTML, "onclick") || strings.Contains(richFwd.BodyHTML, "<script") {
		t.Fatalf("unsafe markup survived in HTML: %q", richFwd.BodyHTML)
	}

	// 4. MIME composition & transfer decoding preserves exact `-- ` line and single HTML wrapper.
	composed, err := ComposeMessageSpoolContext(ctx, richFwd, "<sig-test@example.com>")
	if err != nil {
		t.Fatalf("ComposeMessageSpoolContext: %v", err)
	}
	defer func() { _ = composed.Remove() }()
	reader, err := composed.Open()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	parsedMsg, err := stdmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(parsedMsg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(parsedMsg.Body, params["boundary"])
	var decodedPlain, decodedHTML string
	for {
		part, nextErr := mr.NextRawPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		rawPartBytes, readErr := io.ReadAll(part)
		if readErr != nil {
			t.Fatal(readErr)
		}
		bodyBytes, readErr := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(rawPartBytes)))
		if readErr != nil {
			t.Fatal(readErr)
		}
		mt, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		switch mt {
		case "text/plain":
			if !strings.Contains(string(rawPartBytes), "--=20\r\n") {
				t.Fatalf("raw MIME text/plain did not protect trailing delimiter space: %q", string(rawPartBytes))
			}
			decodedPlain = string(bodyBytes)
		case "text/html":
			decodedHTML = string(bodyBytes)
		}
	}
	decodedPlain = strings.ReplaceAll(decodedPlain, "\r\n", "\n")
	if !strings.Contains(decodedPlain, "\n-- \nRegards,\nAlice") {
		t.Fatalf("decoded MIME text/plain missing exact RFC 3676 delimiter: %q", decodedPlain)
	}
	if strings.Count(decodedHTML, `<div class="mailcli-signature">`) != 1 {
		t.Fatalf("decoded MIME text/html missing single wrapper: %q", decodedHTML)
	}

	// 5. Tampering stored BodyHTML on disk fails canonical read validation.
	draftFile := filepath.Join(draftRoot, richFwd.Ref+".json")
	onDisk, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(onDisk, []byte(`class=\"mailcli-signature\"`), []byte(`class=\"mailcli-signature\" id=\"x\"`), 1)
	if err := os.WriteFile(draftFile, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readDraftFile(draftRoot, richFwd.Ref); errorCodeOf(err) != "draft_state_error" {
		t.Fatalf("tampered draft read err = %v, want draft_state_error", err)
	}
}

func TestSignatureSnapshotImmutabilityUpdateActionsAndLegacyRevision(t *testing.T) {
	ctx := context.Background()
	base := canonicalTempDir(t)
	sigDir := filepath.Join(base, "config")
	draftRoot := filepath.Join(base, "drafts")
	store := NewSignatureStore(sigDir)

	acctID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	acctRef, err := mailref.EncodeAccount(acctID)
	if err != nil {
		t.Fatal(err)
	}

	// Legacy unsigned draft keeps exact revision with or without signature store configured.
	unsignedService := NewServiceWithDraftRoot(nil, draftRoot)
	unsignedDraft, err := unsignedService.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Legacy", Body: "Plain body",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyRev := unsignedDraft.Revision

	if _, err := store.Set(ctx, Signature{AccountID: acctID, From: "alice@example.com", Format: DraftBodyPlain, Body: "V1 Sig"}); err != nil {
		t.Fatal(err)
	}
	reloadedUnsigned, err := readDraftFile(draftRoot, unsignedDraft.Ref)
	if err != nil || reloadedUnsigned.Revision != legacyRev {
		t.Fatalf("unsigned revision changed: got %q want %q (%v)", reloadedUnsigned.Revision, legacyRev, err)
	}

	service := NewServiceWithTransport(nil, draftRoot, SendTransport{Signatures: store})
	signed, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Signed", Body: "Hello",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	v1Rev := signed.Revision

	// Changing signatures.json never changes existing draft bytes or revision.
	if _, err := store.Set(ctx, Signature{AccountID: acctID, From: "alice@example.com", Format: DraftBodyPlain, Body: "V2 Sig"}); err != nil {
		t.Fatal(err)
	}
	afterConfigChange, err := service.GetDraftContext(context.Background(), signed.Ref)
	if err != nil || afterConfigChange.Revision != v1Rev || !strings.HasSuffix(afterConfigChange.Body, "V1 Sig") {
		t.Fatalf("config edit mutated existing draft: rev=%s body=%q err=%v", afterConfigChange.Revision, afterConfigChange.Body, err)
	}

	// Sender-only edit keeps existing snapshot.
	senderEdited, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref: signed.Ref, ExpectedRevision: v1Rev,
		Input: DraftInput{
			AccountRef: acctRef, From: "other@example.com",
			To: signed.To, Subject: signed.Subject, Body: signed.EditableBodySource(), BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(senderEdited.Body, "V1 Sig") {
		t.Fatalf("sender-only edit changed snapshot: %q", senderEdited.Body)
	}

	// Stale revision fails apply and leaves current revision intact.
	if _, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref: signed.Ref, ExpectedRevision: v1Rev, SignatureAction: DraftSignatureActionApply,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: signed.To, Subject: signed.Subject, Body: signed.EditableBodySource(), BodyFormat: DraftBodyPlain,
		},
	}); errorCodeOf(err) != "draft_revision_conflict" {
		t.Fatalf("stale apply err = %v, want draft_revision_conflict", err)
	}

	// Explicit apply with current revision applies V2 Sig.
	appliedV2, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref: signed.Ref, ExpectedRevision: senderEdited.Revision, SignatureAction: DraftSignatureActionApply,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: signed.To, Subject: signed.Subject, Body: signed.EditableBodySource(), BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(appliedV2.Body, "V2 Sig") || appliedV2.Revision == senderEdited.Revision {
		t.Fatalf("apply V2 failed: rev=%s body=%q", appliedV2.Revision, appliedV2.Body)
	}

	// Explicit remove restores ordinary plain storage shape (BodySource == "", no snapshots).
	removed, err := service.UpdateDraftContext(ctx, UpdateDraftRequest{
		Ref: signed.Ref, ExpectedRevision: appliedV2.Revision, SignatureAction: DraftSignatureActionRemove,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: signed.To, Subject: signed.Subject, Body: appliedV2.EditableBodySource(), BodyFormat: DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed.HasSnapshots() || removed.Body != "Hello" || removed.BodySource != "" || removed.BodyHTML != "" || len(removed.ContentDiagnostics) != 0 {
		t.Fatalf("removed plain shape wrong: %+v", removed)
	}

	// 4 MiB composed body bound is enforced when authored + signature exceeds 4 MiB.
	if _, err := service.CreateDraftContext(ctx, CreateDraftRequest{
		Kind: DraftKindNew,
		Input: DraftInput{
			AccountRef: acctRef, From: "alice@example.com",
			To: []Recipient{{Address: "bob@example.com"}}, Subject: "Oversized",
			Body: strings.Repeat("a", MaximumDraftBodyBytes-2), BodyFormat: DraftBodyPlain,
		},
	}); errorCodeOf(err) != "invalid_argument" {
		t.Fatalf("oversized composed draft err = %v, want invalid_argument", err)
	}
}

func errorCodeOf(err error) string {
	if err == nil {
		return ""
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}
