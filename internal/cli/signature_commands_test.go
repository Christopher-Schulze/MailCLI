package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mailcli/internal/mail"
	"mailcli/internal/mailref"
)

type cliSignatureGateway struct {
	testGateway
	accounts []mail.Account
	source   mail.ThreadSource
}

func (g cliSignatureGateway) ListAccounts(context.Context) ([]mail.Account, error) {
	return g.accounts, nil
}

func (g cliSignatureGateway) MessageThreadSource(context.Context, string) (mail.ThreadSource, error) {
	return g.source, nil
}

func canonicalCLITempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	return dir
}

type doctorInterruption struct {
	ctx  context.Context
	code string
}

func interruptedDoctorContexts(t *testing.T) []doctorInterruption {
	t.Helper()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Unix(1, 0))
	t.Cleanup(stop)
	return []doctorInterruption{{canceled, "operation_canceled"}, {expired, "operation_timeout"}}
}

func TestDoctorSignatureInterruption(t *testing.T) {
	dir := filepath.Join(canonicalCLITempDir(t), "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store := mail.NewSignatureStore(dir)
	if check := inspectSignatureConfigCheck(t.Context(), store); check.Name != "" {
		t.Fatalf("healthy empty store: %+v", check)
	}
	for _, tc := range interruptedDoctorContexts(t) {
		check := inspectSignatureConfigCheck(tc.ctx, store)
		if check.Status != "fail" || check.Code != tc.code || !strings.Contains(check.Detail, "Retry doctor") {
			t.Fatalf("interrupted signature inspection: %+v", check)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if check := inspectSignatureConfigCheck(t.Context(), store); check.Code != "signature_config_unsafe" {
		t.Fatalf("unsafe directory: %+v", check)
	}
}

func TestSignatureCLILifecycleDraftFlowAndDoctor(t *testing.T) {
	ctx := context.Background()
	base := canonicalCLITempDir(t)
	sigDir := filepath.Join(base, "config")
	draftRoot := filepath.Join(base, "drafts")
	store := mail.NewSignatureStore(sigDir)

	acctID := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	acctRef, err := mailref.EncodeAccount(acctID)
	if err != nil {
		t.Fatal(err)
	}
	msgRef, err := mailref.EncodeMessage(mailref.Message{
		ExpectedStoreUUID: "11111111-1111-4111-8111-111111111111", LibraryID: "1",
		AccountID: acctID, MailboxPath: []string{"INBOX"},
		ExpectedStoreMailboxID: 1, ExpectedStoreMessageID: 7, ExpectedStoreGlobalID: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	gateway := cliSignatureGateway{
		accounts: []mail.Account{{Ref: acctRef, Name: "Primary", EmailAddresses: []string{"alice@example.com"}}},
		source: mail.ThreadSource{
			Subject: "Project update", From: "Bob <bob@example.com>",
			To: []mail.Recipient{{Address: "alice@example.com"}}, MessageID: "<orig@example.com>",
		},
	}
	service := mail.NewServiceWithTransport(gateway, draftRoot, mail.SendTransport{Signatures: store})

	runJSON := func(wantCode int, args ...string) envelope {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := Run(ctx, service, append(args, "--json"), &stdout, &stderr)
		if code != wantCode {
			t.Fatalf("Run(%v) code=%d want %d\nstdout=%s\nstderr=%s", args, code, wantCode, stdout.String(), stderr.String())
		}
		var env envelope
		if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
			t.Fatalf("decode %v: %v\nstdout=%s", args, err, stdout.String())
		}
		return env
	}

	// 1. Missing config: show returns empty list, drafts create produces unsigned draft.
	showEmpty := runJSON(0, "signatures", "show")
	if !showEmpty.OK || showEmpty.Data.Signatures == nil || len(*showEmpty.Data.Signatures) != 0 {
		t.Fatalf("showEmpty = %+v", showEmpty)
	}
	unsigned := runJSON(0, "drafts", "create", "--account", acctRef, "--from", "alice@example.com", "--to", "bob@example.com", "--subject", "NoSig", "--body", "Hello")
	if unsigned.Data.Draft == nil || unsigned.Data.Draft.Body != "Hello" {
		t.Fatalf("unsigned draft = %+v", unsigned.Data.Draft)
	}

	// 2. signatures set via --body-file and round-trip with signatures show (also cover --input JSON).
	jsonSigPath := filepath.Join(base, "sig-set.json")
	if err := os.WriteFile(jsonSigPath, []byte(`{"account_ref":"`+acctRef+`","from":"alice@example.com","format":"plain","body":"Initial JSON Sig"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setJSONResp := runJSON(0, "signatures", "set", "--input", jsonSigPath)
	if !setJSONResp.OK || setJSONResp.Data.Signature == nil || setJSONResp.Data.Signature.Body != "Initial JSON Sig" {
		t.Fatalf("setJSONResp = %+v", setJSONResp)
	}

	bodyFile := filepath.Join(base, "sig.md")
	if err := os.WriteFile(bodyFile, []byte("Best regards,\n\n**Alice**"), 0o600); err != nil {
		t.Fatal(err)
	}
	setResp := runJSON(0, "signatures", "set", "--account", acctRef, "--from", "alice@EXAMPLE.COM", "--format", "markdown", "--body-file", bodyFile)
	if !setResp.OK || setResp.Data.Signature == nil || setResp.Data.Signature.AccountID != acctID || setResp.Data.Signature.From != "alice@example.com" {
		t.Fatalf("setResp = %+v", setResp)
	}
	showFiltered := runJSON(0, "signatures", "show", "--account", acctRef, "--from", "alice@example.com")
	if !showFiltered.OK || showFiltered.Data.Signatures == nil || len(*showFiltered.Data.Signatures) != 1 {
		t.Fatalf("showFiltered = %+v", showFiltered)
	}

	// 3. Create, reply, forward each insert signature once; --no-signature and JSON no_signature opt out.
	created := runJSON(0, "drafts", "create", "--account", acctRef, "--from", "alice@example.com", "--to", "bob@example.com", "--subject", "Hi", "--format", "markdown", "--body", "Hello *Bob*", "--view", "full")
	if created.Data.Draft == nil || !strings.Contains(created.Data.Draft.Body, "\n\n-- \nBest regards,\n\nAlice") ||
		strings.Count(created.Data.Draft.BodyHTML, `<div class="mailcli-signature">`) != 1 {
		t.Fatalf("created draft = %+v", created.Data.Draft)
	}

	optOutFlag := runJSON(0, "drafts", "create", "--account", acctRef, "--from", "alice@example.com", "--to", "bob@example.com", "--subject", "OptOut", "--body", "No sig", "--no-signature")
	if optOutFlag.Data.Draft == nil || optOutFlag.Data.Draft.Body != "No sig" {
		t.Fatalf("optOutFlag = %+v", optOutFlag.Data.Draft)
	}

	jsonInputPath := filepath.Join(base, "create.json")
	if err := os.WriteFile(jsonInputPath, []byte(`{"account_ref":"`+acctRef+`","from":"alice@example.com","to":[{"address":"bob@example.com"}],"subject":"OptOutJSON","body":"No sig json","no_signature":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	optOutJSON := runJSON(0, "drafts", "create", "--input", jsonInputPath)
	if optOutJSON.Data.Draft == nil || optOutJSON.Data.Draft.Body != "No sig json" {
		t.Fatalf("optOutJSON = %+v", optOutJSON.Data.Draft)
	}

	replied := runJSON(0, "messages", "reply", "--ref", msgRef, "--body", "Sounds good")
	if replied.Data.Draft == nil || !strings.HasSuffix(replied.Data.Draft.Body, "\n\n-- \nBest regards,\n\nAlice") {
		t.Fatalf("replied = %+v", replied.Data.Draft)
	}
	forwarded := runJSON(0, "messages", "forward", "--ref", msgRef, "--to", "carol@example.com", "--body", "FYI")
	if forwarded.Data.Draft == nil || !strings.HasSuffix(forwarded.Data.Draft.Body, "\n\n-- \nBest regards,\n\nAlice") {
		t.Fatalf("forwarded = %+v", forwarded.Data.Draft)
	}

	// 4. Repeated preview, update and editor round-trip never duplicate the signature.
	draftRef := created.Data.Draft.Ref
	rev := created.Data.Draft.Revision
	previewPlain := runJSON(0, "drafts", "preview", "--ref", draftRef, "--preview-format", "plain")
	if previewPlain.Data.DraftPreview == nil || strings.Count(previewPlain.Data.DraftPreview.Body, "-- \n") != 1 {
		t.Fatalf("previewPlain = %+v", previewPlain.Data.DraftPreview)
	}
	previewSource := runJSON(0, "drafts", "preview", "--ref", draftRef, "--preview-format", "source")
	if previewSource.Data.DraftPreview == nil || previewSource.Data.DraftPreview.Body != "Hello *Bob*" {
		t.Fatalf("previewSource = %+v", previewSource.Data.DraftPreview)
	}
	updatedBody := runJSON(0, "drafts", "update", "--ref", draftRef, "--expected-revision", rev, "--body", "Updated *Bob*", "--view", "full")
	if updatedBody.Data.Draft == nil || strings.Count(updatedBody.Data.Draft.Body, "-- \n") != 1 ||
		strings.Count(updatedBody.Data.Draft.BodyHTML, `<div class="mailcli-signature">`) != 1 {
		t.Fatalf("updatedBody = %+v", updatedBody.Data.Draft)
	}
	rev = updatedBody.Data.Draft.Revision

	// Standalone --remove-signature removes signature without needing --body or stdin.
	removedSig := runJSON(0, "drafts", "update", "--ref", draftRef, "--expected-revision", rev, "--remove-signature", "--view", "full")
	if removedSig.Data.Draft == nil || strings.Contains(removedSig.Data.Draft.Body, "-- \n") ||
		strings.Contains(removedSig.Data.Draft.BodyHTML, "mailcli-signature") {
		t.Fatalf("removedSig = %+v", removedSig.Data.Draft)
	}
	rev = removedSig.Data.Draft.Revision

	// Standalone --apply-signature re-applies signature and creates a new revision.
	reappliedSig := runJSON(0, "drafts", "update", "--ref", draftRef, "--expected-revision", rev, "--apply-signature", "--view", "full")
	if reappliedSig.Data.Draft == nil || !strings.Contains(reappliedSig.Data.Draft.Body, "-- \nBest regards,\n\nAlice") ||
		reappliedSig.Data.Draft.Revision == rev {
		t.Fatalf("reappliedSig = %+v", reappliedSig.Data.Draft)
	}

	// 5. signatures remove deletes entry and leaves existing draft untouched.
	remResp := runJSON(0, "signatures", "remove", "--account", acctRef, "--from", "alice@example.com")
	if !remResp.OK || remResp.Data.Signature == nil || remResp.Data.Signature.From != "alice@example.com" {
		t.Fatalf("remResp = %+v", remResp)
	}
	afterRem := runJSON(0, "drafts", "inspect", "--ref", draftRef, "--view", "full")
	if afterRem.Data.Draft == nil || afterRem.Data.Draft.Revision != reappliedSig.Data.Draft.Revision {
		t.Fatalf("draft changed after signatures remove: %+v", afterRem.Data.Draft)
	}

	// 6. Malformed signatures.json reported by doctor without printing signature contents.
	secret := "PRIVATE_SIGNATURE_CANARY_XYZ123"
	if err := os.WriteFile(filepath.Join(sigDir, "signatures.json"), []byte(`{"schema_version":1,"signatures":[{"body":"`+secret), 0o600); err != nil {
		t.Fatal(err)
	}
	check := inspectSignatureConfigCheck(ctx, store)
	if check.Name != "signatures" || check.Status != "fail" || check.Code != "signature_config_invalid" {
		t.Fatalf("doctor check = %+v", check)
	}
	if strings.Contains(check.Detail, secret) {
		t.Fatalf("doctor leaked signature body: %+v", check)
	}
	if !linuxMirrorAvailable {
		var stdout, stderr bytes.Buffer
		code := Run(ctx, service, []string{"doctor", "--json"}, &stdout, &stderr)
		if code != 1 || strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) ||
			!strings.Contains(stdout.String(), `"signature_config_invalid"`) {
			t.Fatalf("macOS doctor code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
	}
}
