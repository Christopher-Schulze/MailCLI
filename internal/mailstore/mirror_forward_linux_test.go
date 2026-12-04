//go:build cgo && (sqlite_fts5 || fts5)

package mailstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/mailref"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

func buildLinuxForwardRawMIME() string {
	pdfA := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 linux-one"))
	pdfB := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 linux-two"))
	logo := base64.StdEncoding.EncodeToString([]byte("PNG-LINUX-LOGO"))
	return "Message-ID: <linux-fwd-1@example.invalid>\r\n" +
		"From: =?UTF-8?B?TcOkcnogTGludXg=?= <orig@example.invalid>\r\n" +
		"To: Reader <reader@example.invalid>\r\n" +
		"Cc: Carol <carol@example.invalid>\r\n" +
		"Bcc: Secret <secret@example.invalid>\r\n" +
		"Date: Tue, 29 Sep 2026 10:15:00 +0200\r\n" +
		"Subject: Linux Forward Source\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\n" +
		"Content-Type: multipart/related; boundary=rel\r\n\r\n" +
		"--rel\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n" +
		"<p>Linux body <img src=\"cid:logo@example.invalid\" alt=\"IgnoreAlt\"></p>\r\n" +
		"--rel\r\n" +
		"Content-Type: image/png; name=\"logo.png\"\r\n" +
		"Content-Disposition: inline; filename=\"logo.png\"\r\n" +
		"Content-ID: <logo@example.invalid>\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + logo + "\r\n" +
		"--rel--\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + pdfA + "\r\n" +
		"--outer\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + pdfB + "\r\n" +
		"--outer--\r\n"
}

func TestLinuxMirrorForwardOfflineCompleteAndMissingAndStale(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 88)
	date := int64(1790670900)
	rawComplete := buildLinuxForwardRawMIME()
	headerEnd := strings.Index(rawComplete, "\r\n\r\n") + 4

	completeHeader := LinuxMirrorHeader{
		UID: 10, InternalDate: &date, MessageID: "<linux-fwd-1@example.invalid>",
		Headers: []byte(rawComplete[:headerEnd]),
	}
	missingHeader := LinuxMirrorHeader{
		UID: 11, InternalDate: &date, MessageID: "<linux-fwd-missing@example.invalid>",
		Headers: []byte("From: orig@example.invalid\r\nTo: reader@example.invalid\r\nSubject: Missing Raw\r\nMessage-ID: <linux-fwd-missing@example.invalid>\r\n\r\n"),
	}
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{completeHeader, missingHeader}, nil); err != nil {
		t.Fatal(err)
	}
	commitThreadFixtureSource(t, store, box, 10, rawComplete)

	offlineCtx := mail.WithOfflineRead(t.Context())
	page, err := reader.ListMessages(offlineCtx, mail.ListMessagesRequest{Limit: 10})
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("ListMessages = (%+v, %v)", page, err)
	}
	var completeRef, missingRef string
	for _, msg := range page.Messages {
		if msg.Subject == "Linux Forward Source" {
			completeRef = msg.Ref
		} else {
			missingRef = msg.Ref
		}
	}
	if completeRef == "" || missingRef == "" {
		t.Fatalf("refs not found: %+v", page.Messages)
	}

	// 1. Offline complete source succeeds end-to-end with CreateForwardDraft (0 dials, 0 keyring, 0 OAuth).
	service := mail.NewServiceWithReadTransport(reader, mail.SendTransport{})
	draft, err := service.CreateForwardDraft(offlineCtx, mail.CreateForwardDraftRequest{
		SourceRef:          completeRef,
		IncludeOriginal:    true,
		IncludeAttachments: true,
		NoSignature:        true,
		Input: mail.DraftInput{
			To:         []mail.Recipient{{Address: "bob@example.invalid"}},
			Body:       "Offline Linux forward.",
			BodyFormat: mail.DraftBodyMarkdown,
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(offline complete): %v", err)
	}
	if !strings.Contains(draft.Body, "From: März Linux <orig@example.invalid>") ||
		!strings.Contains(draft.Body, "[image: logo.png]") ||
		strings.Contains(draft.Body, "IgnoreAlt") ||
		strings.Contains(draft.Body, "secret@example.invalid") {
		t.Fatalf("unexpected Linux offline forward body:\n%s", draft.Body)
	}
	if len(draft.Attachments) != 3 {
		t.Fatalf("attachments count = %d, want 3", len(draft.Attachments))
	}
	if draft.Attachments[1].Filename != "report.pdf" || draft.Attachments[2].Filename != "report.pdf" ||
		draft.Attachments[1].Path == draft.Attachments[2].Path {
		t.Fatalf("duplicate Linux attachments not distinct: %+v", draft.Attachments)
	}
	firstBytes, err := os.ReadFile(draft.Attachments[1].Path)
	secondBytes, err2 := os.ReadFile(draft.Attachments[2].Path)
	if err != nil || err2 != nil || string(firstBytes) != "%PDF-1.4 linux-one" || string(secondBytes) != "%PDF-1.4 linux-two" {
		t.Fatalf("Linux attachment bytes mismatch: (%q, %v) (%q, %v)", firstBytes, err, secondBytes, err2)
	}

	// 2. Offline missing raw source fails with offline_source_unavailable and publishes no draft.
	_, err = service.CreateForwardDraft(offlineCtx, mail.CreateForwardDraftRequest{
		SourceRef:       missingRef,
		IncludeOriginal: true,
		NoSignature:     true,
		Input:           mail.DraftInput{To: []mail.Recipient{{Address: "bob@example.invalid"}}, Body: "Try"},
	})
	requireMirrorReadCode(t, err, "offline_source_unavailable")

	// 3. Server ref is rejected with invalid_reference.
	serverRef, err := mailref.EncodeServer(mailref.Server{
		AccountID:   profile.ID,
		MailboxPath: []string{"INBOX"},
		UIDValidity: 88,
		UID:         10,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = reader.OpenForwardSource(offlineCtx, serverRef, true, false)
	requireMirrorReadCode(t, err, "invalid_reference")

	// 4. Stale identity detected before publication.
	opened, err := reader.OpenForwardSource(offlineCtx, completeRef, true, false)
	if err != nil {
		t.Fatalf("OpenForwardSource: %v", err)
	}
	defer func() { _ = opened.Close() }()
	updatedBox := box
	updatedBox.UIDValidity = 89
	if _, err := store.ObserveMailbox(t.Context(), updatedBox); err != nil {
		t.Fatal(err)
	}
	if err := opened.VerifyIdentity(offlineCtx); err == nil {
		t.Fatal("VerifyIdentity succeeded after mailbox UIDVALIDITY changed")
	}
}

func TestLinuxMirrorForwardOnlineSingleHydrationAcrossQuoteAndAttachments(t *testing.T) {
	store, _, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 99)
	date := int64(1790670900)
	raw := buildLinuxForwardRawMIME()
	headerEnd := strings.Index(raw, "\r\n\r\n") + 4
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{{
		UID: 20, InternalDate: &date, MessageID: "<linux-fwd-1@example.invalid>",
		Headers: []byte(raw[:headerEnd]),
	}}, nil); err != nil {
		t.Fatal(err)
	}

	// Start a minimal real loopback TLS IMAP server counting BODY.PEEK[] fetches.
	var bodyFetchCount atomic.Int32
	port, tlsConfig := startSingleHydrationIMAPServer(t, 99, 20, raw, &bodyFetchCount)
	reader := NewLinuxReadGateway(func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error) {
		return transport.ImapConfig{
			Host:     "127.0.0.1",
			Port:     port,
			Username: "reader",
			Password: "secret",
		}, nil
	})
	t.Cleanup(func() { _ = reader.Close() })

	page, err := reader.ListMessages(mail.WithOfflineRead(t.Context()), mail.ListMessagesRequest{Limit: 10})
	if err != nil || len(page.Messages) != 1 {
		t.Fatalf("ListMessages = (%+v, %v)", page, err)
	}
	reader.client.TLSConfig = tlsConfig
	service := mail.NewServiceWithReadTransport(reader, mail.SendTransport{})
	draft, err := service.CreateForwardDraft(t.Context(), mail.CreateForwardDraftRequest{
		SourceRef:          page.Messages[0].Ref,
		IncludeOriginal:    true,
		IncludeAttachments: true,
		NoSignature:        true,
		Input: mail.DraftInput{
			To:         []mail.Recipient{{Address: "bob@example.invalid"}},
			Body:       "Online hydrated forward.",
			BodyFormat: mail.DraftBodyPlain,
		},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(online): %v", err)
	}
	if len(draft.Attachments) != 3 {
		t.Fatalf("attachments count = %d, want 3", len(draft.Attachments))
	}
	if got := bodyFetchCount.Load(); got != 1 {
		t.Fatalf("IMAP full-body FETCH count = %d, want 1", got)
	}
	if !strings.Contains(draft.Body, "---------- Forwarded message ----------") || !strings.Contains(draft.Body, "[image: logo.png]") {
		t.Fatalf("hydrated quote missing expected content:\n%s", draft.Body)
	}
}

func TestLinuxMirrorForwardAsAttachmentOfflineCompleteMissingAndOnline(t *testing.T) {
	store, reader, profile := seedLinuxReadStore(t)
	box := mirrorFixtureMailbox(t, store, profile.ID, "INBOX", 77)
	date := int64(1790670900)
	rawEML := "Message-ID: <linux-eml-1@example.invalid>\r\n" +
		"From: =?UTF-8?B?TcOkcnogTGludXg=?= <orig@example.invalid>\r\n" +
		"To: Reader <reader@example.invalid>\r\n" +
		"Date: Tue, 29 Sep 2026 10:15:00 +0200\r\n" +
		"Subject: =?UTF-8?B?QW5nZWJvdCAvIE3DpHJ6?=\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"Exact Linux RFC bytes.\r\n"
	headerEnd := strings.Index(rawEML, "\r\n\r\n") + 4
	completeHeader := LinuxMirrorHeader{
		UID: 30, InternalDate: &date, MessageID: "<linux-eml-1@example.invalid>",
		Headers: []byte(rawEML[:headerEnd]),
	}
	missingHeader := LinuxMirrorHeader{
		UID: 31, InternalDate: &date, MessageID: "<linux-eml-missing@example.invalid>",
		Headers: []byte("From: orig@example.invalid\r\nTo: reader@example.invalid\r\nSubject: Missing\r\nMessage-ID: <linux-eml-missing@example.invalid>\r\n\r\n"),
	}
	if err := store.CommitInventory(t.Context(), box, []LinuxMirrorHeader{completeHeader, missingHeader}, nil); err != nil {
		t.Fatal(err)
	}
	commitThreadFixtureSource(t, store, box, 30, rawEML)

	offlineCtx := mail.WithOfflineRead(t.Context())
	page, err := reader.ListMessages(offlineCtx, mail.ListMessagesRequest{Limit: 10})
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("ListMessages = (%+v, %v)", page, err)
	}
	var completeRef, missingRef string
	for _, msg := range page.Messages {
		if msg.Subject == "Angebot / März" {
			completeRef = msg.Ref
		} else {
			missingRef = msg.Ref
		}
	}

	// 1. Offline complete Linux source attaches exact raw bytes with 0 dials, 0 keyring, 0 OAuth.
	service := mail.NewServiceWithReadTransport(reader, mail.SendTransport{})
	draft, err := service.CreateForwardDraft(offlineCtx, mail.CreateForwardDraftRequest{
		SourceRef:    completeRef,
		AsAttachment: true,
		NoSignature:  true,
		Input:        mail.DraftInput{To: []mail.Recipient{{Address: "bob@example.invalid"}}, Body: "Offline EML."},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(Linux offline EML): %v", err)
	}
	if len(draft.Attachments) != 1 || draft.Attachments[0].Filename != "Angebot - März.eml" {
		t.Fatalf("Linux offline EML attachments = %+v", draft.Attachments)
	}
	gotBytes, err := os.ReadFile(draft.Attachments[0].Path)
	if err != nil || string(gotBytes) != rawEML {
		t.Fatalf("Linux offline EML bytes mismatch: err=%v got=%q", err, gotBytes)
	}

	// 2. Offline missing raw source fails offline_source_unavailable with 0 network/credentials.
	_, err = service.CreateForwardDraft(offlineCtx, mail.CreateForwardDraftRequest{
		SourceRef:    missingRef,
		AsAttachment: true,
		NoSignature:  true,
		Input:        mail.DraftInput{To: []mail.Recipient{{Address: "bob@example.invalid"}}, Body: ""},
	})
	requireMirrorReadCode(t, err, "offline_source_unavailable")

	// 3. Online fallback fetches exact raw bytes over TLS IMAP and produces byte-exact EML.
	var fetchCount atomic.Int32
	onlineRaw := strings.ReplaceAll(rawEML, "<linux-eml-1@example.invalid>", "<linux-eml-missing@example.invalid>")
	onlineRaw = strings.ReplaceAll(onlineRaw, "=?UTF-8?B?QW5nZWJvdCAvIE3DpHJ6?=", "Missing")
	port, tlsConfig := startSingleHydrationIMAPServer(t, 77, 31, onlineRaw, &fetchCount)
	onlineReader := NewLinuxReadGateway(func(context.Context, statepaths.Paths, accounts.Account) (transport.ImapConfig, error) {
		return transport.ImapConfig{Host: "127.0.0.1", Port: port, Username: "reader", Password: "secret"}, nil
	})
	t.Cleanup(func() { _ = onlineReader.Close() })
	if _, err := onlineReader.ListMessages(offlineCtx, mail.ListMessagesRequest{Limit: 10}); err != nil {
		t.Fatal(err)
	}
	onlineReader.client.TLSConfig = tlsConfig
	onlineService := mail.NewServiceWithReadTransport(onlineReader, mail.SendTransport{})
	onlineDraft, err := onlineService.CreateForwardDraft(t.Context(), mail.CreateForwardDraftRequest{
		SourceRef:    missingRef,
		AsAttachment: true,
		NoSignature:  true,
		Input:        mail.DraftInput{To: []mail.Recipient{{Address: "bob@example.invalid"}}, Body: "Online EML."},
	})
	if err != nil {
		t.Fatalf("CreateForwardDraft(Linux online EML): %v", err)
	}
	if got := fetchCount.Load(); got != 1 {
		t.Fatalf("online EML IMAP FETCH count = %d, want 1", got)
	}
	onlineBytes, err := os.ReadFile(onlineDraft.Attachments[0].Path)
	if err != nil || string(onlineBytes) != onlineRaw {
		t.Fatalf("online EML bytes mismatch: err=%v got=%q", err, onlineBytes)
	}
}

func startSingleHydrationIMAPServer(t *testing.T, uidValidity uint32, uid uint32, raw string, fetchCount *atomic.Int32) (int, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:   tls.VersionTLS12,
	}
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go serveSingleHydrationConn(conn, uidValidity, uid, raw, fetchCount)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port, &tls.Config{RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}
}

func serveSingleHydrationConn(conn net.Conn, uidValidity uint32, uid uint32, raw string, fetchCount *atomic.Int32) {
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("* OK [CAPABILITY IMAP4rev1] ready\r\n"))
	scanner := bufio.NewScanner(conn)
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.SplitN(line, " ", 3)
		if len(parts) < 2 {
			continue
		}
		tag := parts[0]
		cmd := strings.ToUpper(parts[1])
		rest := ""
		if len(parts) > 2 {
			rest = parts[2]
		}
		switch cmd {
		case "CAPABILITY":
			_, _ = fmt.Fprintf(conn, "* CAPABILITY IMAP4rev1\r\n%s OK CAPABILITY completed\r\n", tag)
		case "LOGIN":
			_, _ = fmt.Fprintf(conn, "%s OK LOGIN completed\r\n", tag)
		case "EXAMINE", "SELECT":
			_, _ = fmt.Fprintf(conn, "* 1 EXISTS\r\n* OK [UIDVALIDITY %d] UIDs valid\r\n%s OK [READ-ONLY] EXAMINE completed\r\n", uidValidity, tag)
		case "UID":
			upper := strings.ToUpper(rest)
			switch {
			case strings.Contains(upper, "FETCH") && strings.Contains(upper, "BODY"):
				fetchCount.Add(1)
				var buf bytes.Buffer
				fmt.Fprintf(&buf, "* 1 FETCH (UID %d BODY[] {%d}\r\n", uid, len(raw))
				buf.WriteString(raw)
				fmt.Fprintf(&buf, ")\r\n%s OK UID FETCH completed\r\n", tag)
				_, _ = conn.Write(buf.Bytes())
			case strings.Contains(upper, "FETCH") && strings.Contains(upper, "RFC822.SIZE"):
				_, _ = fmt.Fprintf(conn, "* 1 FETCH (UID %d RFC822.SIZE %d)\r\n%s OK UID FETCH completed\r\n", uid, len(raw), tag)
			default:
				_, _ = fmt.Fprintf(conn, "%s OK UID completed\r\n", tag)
			}
		case "LOGOUT":
			_, _ = fmt.Fprintf(conn, "* BYE logging out\r\n%s OK LOGOUT completed\r\n", tag)
			return
		default:
			_, _ = fmt.Fprintf(conn, "%s OK completed\r\n", tag)
		}
	}
}
