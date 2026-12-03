package mail

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	stdmail "net/mail"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"
)

const (
	semanticMIMEFingerprintVersion   = "mime-v1"
	semanticMIMEFingerprintVersionV2 = "mime-v2"
	envelopeFingerprintVersionV2     = "envelope-v2"
	maximumTextAttachmentUTF8Bytes   = int64(1 * 1024 * 1024)
	maximumMIMEIdentityDepth         = 32
	maximumMIMEIdentityParts         = 512
)

type outboundAttachmentType struct {
	MediaType string
	Charset   string
}

func (t outboundAttachmentType) formatContentType() string {
	if t.Charset == "" {
		return t.MediaType
	}
	return mime.FormatMediaType(t.MediaType, map[string]string{"charset": t.Charset})
}

// outboundAttachmentExtensionMediaTypes is the deterministic application-owned
// outbound file-attachment table. Every entry is an IANA-registered media type.
// .eml and unknown extensions deliberately fall back to application/octet-stream
// so outbound Base64 attachments never violate RFC 2046 section 5.2.1.
var outboundAttachmentExtensionMediaTypes = map[string]string{
	".avif":     "image/avif",
	".bmp":      "image/bmp",
	".css":      "text/css",
	".csv":      "text/csv",
	".doc":      "application/msword",
	".docx":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".gif":      "image/gif",
	".gz":       "application/gzip",
	".htm":      "text/html",
	".html":     "text/html",
	".ics":      "text/calendar",
	".jpeg":     "image/jpeg",
	".jpg":      "image/jpeg",
	".json":     "application/json",
	".markdown": "text/markdown",
	".md":       "text/markdown",
	".odp":      "application/vnd.oasis.opendocument.presentation",
	".ods":      "application/vnd.oasis.opendocument.spreadsheet",
	".odt":      "application/vnd.oasis.opendocument.text",
	".pdf":      "application/pdf",
	".png":      "image/png",
	".ppt":      "application/vnd.ms-powerpoint",
	".pptx":     "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".rtf":      "application/rtf",
	".svg":      "image/svg+xml",
	".tif":      "image/tiff",
	".tiff":     "image/tiff",
	".txt":      "text/plain",
	".webp":     "image/webp",
	".xls":      "application/vnd.ms-excel",
	".xlsx":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".xml":      "application/xml",
	".zip":      "application/zip",
}

func draftAttachmentFilename(attachment DraftAttachment) string {
	return attachment.EffectiveFilename()
}

func outboundAttachmentBaseType(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if mediaType, ok := outboundAttachmentExtensionMediaTypes[ext]; ok {
		return mediaType
	}
	return "application/octet-stream"
}

func classifyOutboundAttachmentType(filename string, size int64, verifiedUTF8 bool) outboundAttachmentType {
	baseType := outboundAttachmentBaseType(filename)
	if strings.HasPrefix(baseType, "text/") {
		if size >= 0 && size <= maximumTextAttachmentUTF8Bytes && verifiedUTF8 {
			return outboundAttachmentType{MediaType: baseType, Charset: "utf-8"}
		}
		return outboundAttachmentType{MediaType: "application/octet-stream"}
	}
	return outboundAttachmentType{MediaType: baseType}
}

func validSendAttachmentMediaType(value string) bool {
	if value == "" || value != strings.ToLower(strings.TrimSpace(value)) || strings.ContainsAny(value, "; \t\r\n") {
		return false
	}
	base, params, err := mime.ParseMediaType(value)
	if err != nil || len(params) != 0 || base != value || !strings.Contains(base, "/") {
		return false
	}
	if strings.HasPrefix(base, "multipart/") || strings.HasPrefix(base, "message/") {
		return false
	}
	return true
}

func validSendAttachmentCharset(value string) bool {
	if value == "" {
		return true
	}
	if value != strings.ToLower(strings.TrimSpace(value)) || strings.ContainsAny(value, "; \t\r\n\"\\") {
		return false
	}
	for index := 0; index < len(value); index++ {
		ch := value[index]
		if ch <= 0x20 || ch >= 0x7f {
			return false
		}
	}
	formatted := mime.FormatMediaType("text/plain", map[string]string{"charset": value})
	if formatted == "" {
		return false
	}
	_, params, err := mime.ParseMediaType(formatted)
	return err == nil && params["charset"] == value
}

func validSendAttachmentFilename(name string) bool {
	return name != "" && name != "." && name != ".." && filepath.Base(name) == name && !strings.ContainsAny(name, "/\\\x00")
}

func validSendAttachmentMIMEs(policy string, fingerprint string, decisions []sendAttachmentMIME) bool {
	switch policy {
	case "":
		return len(decisions) == 0
	case semanticMIMEFingerprintVersionV2:
		if strings.TrimSpace(fingerprint) == "" {
			return false
		}
		if len(decisions) > MaximumDraftAttachments {
			return false
		}
		var total int64
		for index, decision := range decisions {
			if decision.Index != index || !validSendAttachmentFilename(decision.Filename) {
				return false
			}
			if decision.Size < 0 || decision.Size > MaximumDraftAttachmentBytes-total {
				return false
			}
			total += decision.Size
			if decision.SHA256 != strings.ToLower(strings.TrimSpace(decision.SHA256)) {
				return false
			}
			decoded, err := hex.DecodeString(decision.SHA256)
			if err != nil || len(decoded) != sha256.Size {
				return false
			}
			if !validSendAttachmentMediaType(decision.MediaType) || !validSendAttachmentCharset(decision.Charset) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

type mimeIdentityAttachment struct {
	mediaType  string
	charset    string
	hasCharset bool
	name       string
	size       int64
	sha256     string
}

type mimeIdentity struct {
	plain           string
	html            string
	hasPlain        bool
	hasHTML         bool
	attachments     []mimeIdentityAttachment
	attachmentBytes int64
	partCount       int
	unexpectedPart  bool
}

// envelopeFingerprint is the legacy encoding of claims stored without an
// envelope policy. Its unframed parts cannot tell recipient roles apart, so new
// claims use framedEnvelopeFingerprint.
func envelopeFingerprint(draft Draft, messageID string) string {
	hash := sha256.New()
	parts := []string{messageID, draft.AccountRef, draft.From, draft.Subject}
	for _, recipient := range draft.To {
		parts = append(parts, recipient.Address)
	}
	for _, recipient := range draft.CC {
		parts = append(parts, recipient.Address)
	}
	for _, recipient := range draft.BCC {
		parts = append(parts, recipient.Address)
	}
	parts = append(parts, strings.ReplaceAll(draft.Body, "\r\n", "\n"))
	for _, part := range parts {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// framedEnvelopeFingerprint is the envelope-v2 encoding: every field carries
// its role tag and length and every recipient list its count, so moving a
// recipient between To, Cc and Bcc changes the fingerprint.
func framedEnvelopeFingerprint(draft Draft, messageID string) string {
	encoded := appendIdentityField(nil, "version", envelopeFingerprintVersionV2)
	encoded = appendIdentityField(encoded, "message-id", messageID)
	encoded = appendIdentityField(encoded, "account", draft.AccountRef)
	encoded = appendIdentityField(encoded, "from", draft.From)
	encoded = appendIdentityField(encoded, "subject", draft.Subject)
	encoded = appendIdentityAddresses(encoded, "to", recipientAddresses(draft.To))
	encoded = appendIdentityAddresses(encoded, "cc", recipientAddresses(draft.CC))
	encoded = appendIdentityAddresses(encoded, "bcc", recipientAddresses(draft.BCC))
	encoded = appendIdentityField(encoded, "body", strings.ReplaceAll(draft.Body, "\r\n", "\n"))
	return identityDigest(encoded)
}

// envelopeFingerprintForAttempt recomputes the fingerprint in the encoding the
// claim recorded; readSendAttempt admits only known policies.
func envelopeFingerprintForAttempt(draft Draft, attempt SendAttempt) string {
	if attempt.envelopePolicy == envelopeFingerprintVersionV2 {
		return framedEnvelopeFingerprint(draft, attempt.MessageID)
	}
	return envelopeFingerprint(draft, attempt.MessageID)
}

func recipientAddresses(values []Recipient) []string {
	addresses := make([]string, 0, len(values))
	for _, value := range values {
		addresses = append(addresses, value.Address)
	}
	return addresses
}

func messageIdentityFingerprint(draft Draft, messageID string) string {
	return framedMessageIdentity(
		strings.TrimSpace(messageID),
		canonicalDraftAddress(draft.From),
		canonicalDraftAddresses(draft.To),
		canonicalDraftAddresses(draft.CC),
		strings.TrimSpace(draft.Subject),
		normalizeMessageBody(draft.Body),
	)
}

// framedMessageIdentity is computed fresh on the draft and the Sent side, so
// its encoding needs no stored version.
func framedMessageIdentity(messageID, from string, to, cc []string, subject, body string) string {
	encoded := appendIdentityField(nil, "message-id", messageID)
	encoded = appendIdentityField(encoded, "from", from)
	encoded = appendIdentityAddresses(encoded, "to", to)
	encoded = appendIdentityAddresses(encoded, "cc", cc)
	encoded = appendIdentityField(encoded, "subject", subject)
	encoded = appendIdentityField(encoded, "body", body)
	return identityDigest(encoded)
}

// appendIdentityField appends tag, decimal byte length and value, each
// NUL-terminated, so no field boundary can move without changing the bytes.
func appendIdentityField(encoded []byte, tag string, value string) []byte {
	encoded = append(encoded, tag...)
	encoded = append(encoded, 0)
	encoded = strconv.AppendInt(encoded, int64(len(value)), 10)
	encoded = append(encoded, 0)
	encoded = append(encoded, value...)
	return append(encoded, 0)
}

func appendIdentityAddresses(encoded []byte, tag string, addresses []string) []byte {
	encoded = appendIdentityField(encoded, tag, strconv.Itoa(len(addresses)))
	for _, address := range addresses {
		encoded = appendIdentityField(encoded, tag+"-address", address)
	}
	return encoded
}

func identityDigest(encoded []byte) string {
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func draftMIMEFingerprint(draft Draft) (string, error) {
	identity := mimeIdentity{plain: normalizeMIMEText(draft.Body), hasPlain: true}
	if draft.BodyHTML != "" {
		identity.html = normalizeMIMEText(draft.BodyHTML)
		identity.hasHTML = true
	}
	identity.attachments = make([]mimeIdentityAttachment, 0, len(draft.Attachments))
	for _, attachment := range draft.Attachments {
		name := draftAttachmentFilename(attachment)
		if attachment.Size < 0 || !validSendAttachmentFilename(name) {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the draft has an invalid attachment identity"}
		}
		digest := strings.ToLower(strings.TrimSpace(attachment.SHA256))
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the draft has an invalid attachment fingerprint"}
		}
		identity.attachments = append(identity.attachments, mimeIdentityAttachment{
			mediaType: legacyAttachmentMIMEType(attachment.Path),
			name:      name,
			size:      attachment.Size,
			sha256:    digest,
		})
	}
	return hashMIMEIdentity(identity), nil
}

func draftMIMEFingerprintForDecisions(draft Draft, decisions []sendAttachmentMIME) (string, error) {
	if len(decisions) != len(draft.Attachments) {
		return "", &OperationError{Code: "send_fingerprint_mismatch", Message: "the stored attachment MIME decisions do not match the draft attachments"}
	}
	identity := mimeIdentity{plain: normalizeMIMEText(draft.Body), hasPlain: true}
	if draft.BodyHTML != "" {
		identity.html = normalizeMIMEText(draft.BodyHTML)
		identity.hasHTML = true
	}
	identity.attachments = make([]mimeIdentityAttachment, 0, len(draft.Attachments))
	for index, attachment := range draft.Attachments {
		name := draftAttachmentFilename(attachment)
		if attachment.Size < 0 || !validSendAttachmentFilename(name) {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the draft has an invalid attachment identity"}
		}
		digest := strings.ToLower(strings.TrimSpace(attachment.SHA256))
		decoded, err := hex.DecodeString(digest)
		if err != nil || len(decoded) != sha256.Size {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the draft has an invalid attachment fingerprint"}
		}
		decision := decisions[index]
		if !validSendAttachmentMediaType(decision.MediaType) || !validSendAttachmentCharset(decision.Charset) ||
			!validSendAttachmentFilename(decision.Filename) || decision.Size < 0 {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the send claim has invalid attachment MIME evidence"}
		}
		if decision.Index != index || decision.Filename != name || decision.Size != attachment.Size ||
			!strings.EqualFold(decision.SHA256, digest) {
			return "", &OperationError{Code: "send_fingerprint_mismatch", Message: "the draft attachments no longer match the MIME evidence claimed for this send"}
		}
		identity.attachments = append(identity.attachments, mimeIdentityAttachment{
			mediaType:  decision.MediaType,
			charset:    decision.Charset,
			hasCharset: decision.Charset != "",
			name:       name,
			size:       attachment.Size,
			sha256:     digest,
		})
	}
	return hashMIMEIdentityWithPolicy(identity, semanticMIMEFingerprintVersionV2), nil
}

func draftMIMEFingerprintForAttempt(draft Draft, attempt SendAttempt) (string, error) {
	switch attempt.mimePolicy {
	case "":
		if len(attempt.mimeAttachments) != 0 {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "a legacy send claim cannot carry v2 attachment MIME decisions"}
		}
		return draftMIMEFingerprint(draft)
	case semanticMIMEFingerprintVersionV2:
		if !validSendAttachmentMIMEs(attempt.mimePolicy, attempt.MIMEFingerprint, attempt.mimeAttachments) {
			return "", &OperationError{Code: "send_identity_unverifiable", Message: "the send claim has incomplete or invalid attachment MIME evidence"}
		}
		return draftMIMEFingerprintForDecisions(draft, attempt.mimeAttachments)
	default:
		return "", &OperationError{Code: "send_identity_unverifiable", Message: fmt.Sprintf("the send claim uses unsupported MIME fingerprint policy %q", attempt.mimePolicy)}
	}
}

// legacyAttachmentMIMEType preserves the pre-change mime-v1 host-table lookup
// strictly for verifying historical retained mime-v1 claims. New sends never
// call this function.
func legacyAttachmentMIMEType(path string) string {
	mediaType := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if mediaType == "" {
		return "application/octet-stream"
	}
	baseType, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return strings.ToLower(mediaType)
	}
	return strings.ToLower(baseType)
}

func rawMessageIdentitiesWithPolicy(source io.Reader, policy string) (string, string, error) {
	if policy != "" && policy != semanticMIMEFingerprintVersionV2 {
		return "", "", &OperationError{Code: "send_identity_unverifiable", Message: fmt.Sprintf("unsupported MIME fingerprint policy %q", policy)}
	}
	headers := &io.LimitedReader{R: source, N: MaximumRawSourceBytes}
	message, err := stdmail.ReadMessage(headers)
	if err != nil {
		return "", "", &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate is not a readable RFC 5322 message: %v", err), Err: err}
	}
	if headers.N == 0 {
		return "", "", &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate headers exceed the reconciliation limit"}
	}
	message.Body = io.MultiReader(message.Body, source)
	from, err := canonicalHeaderAddress(message.Header.Get("From"))
	if err != nil {
		return "", "", &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate has an invalid From header: %v", err)}
	}
	to, err := canonicalHeaderAddresses(message.Header.Get("To"))
	if err != nil {
		return "", "", &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate has an invalid To header: %v", err)}
	}
	cc, err := canonicalHeaderAddresses(message.Header.Get("Cc"))
	if err != nil {
		return "", "", &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate has an invalid Cc header: %v", err)}
	}
	identity, err := parseMIMEIdentity(message.Header, message.Body)
	if err != nil {
		return "", "", err
	}
	envelope := framedMessageIdentity(
		strings.TrimSpace(message.Header.Get("Message-ID")),
		from,
		to,
		cc,
		decodeMessageHeader(message.Header.Get("Subject")),
		normalizeMessageBody(identity.plain),
	)
	return envelope, hashMIMEIdentityWithPolicy(identity, policy), nil
}

func verifySentMessageIdentity(source io.Reader, draft Draft, messageID string, expectedMIMEFingerprint ...string) error {
	fingerprint := ""
	if len(expectedMIMEFingerprint) > 0 {
		fingerprint = expectedMIMEFingerprint[0]
	}
	return verifySentMessageIdentityForAttempt(source, draft, SendAttempt{
		MessageID:       messageID,
		MIMEFingerprint: fingerprint,
	})
}

func verifySentMessageIdentityForAttempt(source io.Reader, draft Draft, attempt SendAttempt) error {
	if strings.TrimSpace(attempt.MIMEFingerprint) == "" {
		return &OperationError{Code: "send_identity_unverifiable", Message: "the send claim has no versioned MIME fingerprint; the Sent candidate cannot be adopted safely"}
	}
	expectedDraftMIMEFingerprint, err := draftMIMEFingerprintForAttempt(draft, attempt)
	if err != nil {
		return err
	}
	if expectedDraftMIMEFingerprint != attempt.MIMEFingerprint {
		return &OperationError{Code: "send_fingerprint_mismatch", Message: "the draft no longer matches the MIME content claimed for this send"}
	}
	actual, actualMIMEFingerprint, err := rawMessageIdentitiesWithPolicy(source, attempt.mimePolicy)
	if err != nil {
		return err
	}
	if actual != messageIdentityFingerprint(draft, attempt.MessageID) {
		return &OperationError{
			Code:    "send_identity_mismatch",
			Message: "the Sent candidate does not match the claimed Message-ID, sender, recipient roles, subject, or plain body",
		}
	}
	if actualMIMEFingerprint != attempt.MIMEFingerprint {
		return &OperationError{Code: "send_identity_mismatch", Message: "the Sent candidate MIME alternatives or attachments do not match the claimed content"}
	}
	return nil
}

func verifyFetchedSentIdentity(ctx context.Context, source io.ReadCloser, size int64, draft Draft, attempt SendAttempt) (resultErr error) {
	if source == nil {
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent FETCH returned no source"}
	}
	defer func() { resultErr = errors.Join(resultErr, source.Close()) }()
	if size < 0 || size > maximumAcceptedMessageSpoolBytes {
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent FETCH size exceeds the supported composed-message limit"}
	}
	bounded := &io.LimitedReader{R: contextReader{ctx: ctx, reader: source}, N: size + 1}
	if err := verifySentMessageIdentityForAttempt(bounded, draft, attempt); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, bounded); err != nil {
		return &OperationError{Code: "send_identity_unreadable", Message: "reading the complete Sent candidate failed", Err: err}
	}
	if bounded.N != 1 {
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent FETCH source length differs from its declared size"}
	}
	return ctx.Err()
}

func hashMIMEIdentity(identity mimeIdentity) string {
	return hashMIMEIdentityWithPolicy(identity, "")
}

func hashMIMEIdentityWithPolicy(identity mimeIdentity, policy string) string {
	if policy == semanticMIMEFingerprintVersionV2 {
		parts := []string{semanticMIMEFingerprintVersionV2, "plain", strconv.FormatBool(identity.hasPlain), normalizeMIMEText(identity.plain), "html", strconv.FormatBool(identity.hasHTML), normalizeMIMEText(identity.html), "attachments", strconv.Itoa(len(identity.attachments))}
		for index, attachment := range identity.attachments {
			parts = append(parts,
				strconv.Itoa(index),
				attachment.mediaType,
				strconv.FormatBool(attachment.hasCharset),
				attachment.charset,
				attachment.name,
				strconv.FormatInt(attachment.size, 10),
				strings.ToLower(attachment.sha256),
			)
		}
		return hashMessageIdentity(parts)
	}
	parts := []string{semanticMIMEFingerprintVersion, "plain", strconv.FormatBool(identity.hasPlain), normalizeMIMEText(identity.plain), "html", strconv.FormatBool(identity.hasHTML), normalizeMIMEText(identity.html), "attachments", strconv.Itoa(len(identity.attachments))}
	for index, attachment := range identity.attachments {
		parts = append(parts, strconv.Itoa(index), attachment.mediaType, attachment.name, strconv.FormatInt(attachment.size, 10), strings.ToLower(attachment.sha256))
	}
	return hashMessageIdentity(parts)
}

func parseMIMEIdentity(header stdmail.Header, body io.Reader) (mimeIdentity, error) {
	identity := mimeIdentity{}
	if err := parseMIMEIdentityPart(header, body, &identity, 0); err != nil {
		return mimeIdentity{}, err
	}
	if !identity.hasPlain {
		return mimeIdentity{}, &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate has no text/plain body"}
	}
	if identity.unexpectedPart {
		return mimeIdentity{}, &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate contains an unsupported substantive MIME part"}
	}
	return identity, nil
}

func parseMIMEIdentityPart(header stdmail.Header, body io.Reader, identity *mimeIdentity, depth int) error {
	if depth > maximumMIMEIdentityDepth {
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate MIME nesting exceeds the safety limit"}
	}
	mediaType, parameters, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		if strings.TrimSpace(header.Get("Content-Type")) == "" {
			mediaType = "text/plain"
			parameters = map[string]string{}
		} else {
			return &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate has invalid MIME metadata: %v", err)}
		}
	}
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := parameters["boundary"]
		if boundary == "" {
			return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate multipart body has no boundary"}
		}
		reader := multipart.NewReader(body, boundary)
		for {
			part, nextErr := reader.NextRawPart()
			if errors.Is(nextErr, io.EOF) {
				return nil
			}
			if nextErr != nil {
				return &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate multipart body is malformed: %v", nextErr), Err: nextErr}
			}
			if part == nil {
				return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate multipart body has an empty part"}
			}
			if err := parseMIMEIdentityPart(stdmail.Header(part.Header), part, identity, depth+1); err != nil {
				return err
			}
		}
	}

	identity.partCount++
	if identity.partCount > maximumMIMEIdentityParts {
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate contains too many MIME parts"}
	}
	disposition, dispositionParameters, dispositionErr := mime.ParseMediaType(header.Get("Content-Disposition"))
	if dispositionErr != nil && strings.TrimSpace(header.Get("Content-Disposition")) != "" {
		return &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate has invalid MIME disposition: %v", dispositionErr)}
	}
	name := dispositionParameters["filename"]
	if name == "" {
		name = parameters["name"]
	}
	if strings.EqualFold(disposition, "attachment") || name != "" {
		if len(identity.attachments) >= MaximumDraftAttachments {
			return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate exceeds the supported attachment count"}
		}
		remaining := MaximumDraftAttachmentBytes - identity.attachmentBytes
		digest := sha256.New()
		size, readErr := io.Copy(digest, io.LimitReader(decodedMIMEIdentityPart(header, body), remaining+1))
		if readErr != nil {
			return &OperationError{Code: "send_identity_unreadable", Message: "reading the Sent candidate attachment failed", Err: readErr}
		}
		if size > remaining {
			return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate exceeds the supported aggregate attachment bytes"}
		}
		identity.attachmentBytes += size
		rawCharset, hasCharset := parameters["charset"]
		charset := ""
		if hasCharset {
			charset = strings.ToLower(strings.TrimSpace(rawCharset))
		}
		identity.attachments = append(identity.attachments, mimeIdentityAttachment{
			mediaType: mediaType, charset: charset, hasCharset: hasCharset,
			name: name, size: size, sha256: hex.EncodeToString(digest.Sum(nil)),
		})
		return nil
	}
	switch mediaType {
	case "text/plain", "text/html":
		data, readErr := readMIMEIdentityPart(header, body, MaximumComposeBodyBytes)
		if readErr != nil {
			return readErr
		}
		value := normalizeMIMEText(string(data))
		if mediaType == "text/plain" {
			if identity.hasPlain {
				return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate contains multiple text/plain parts"}
			}
			identity.plain, identity.hasPlain = value, true
		} else {
			if identity.hasHTML {
				return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate contains multiple text/html parts"}
			}
			identity.html, identity.hasHTML = value, true
		}
		return nil
	default:
		identity.unexpectedPart = true
		return &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate contains a non-text MIME part without an attachment identity"}
	}
}

func decodedMIMEIdentityPart(header stdmail.Header, body io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(header.Get("Content-Transfer-Encoding"))) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, body)
	case "quoted-printable":
		return quotedprintable.NewReader(body)
	}
	return body
}

func readMIMEIdentityPart(header stdmail.Header, body io.Reader, maximum int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(decodedMIMEIdentityPart(header, body), maximum+1))
	if err != nil {
		return nil, &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("reading the Sent candidate MIME part failed: %v", err), Err: err}
	}
	if int64(len(data)) > maximum {
		return nil, &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate MIME part exceeds the reconciliation limit"}
	}
	_, parameters, parseErr := mime.ParseMediaType(header.Get("Content-Type"))
	if parseErr == nil {
		charset := strings.TrimSpace(parameters["charset"])
		if charset != "" && !strings.EqualFold(charset, "utf-8") && !strings.EqualFold(charset, "utf8") {
			data, codecErr := decodeMIMECharset(data, charset)
			if codecErr != nil {
				return nil, &OperationError{Code: "send_identity_unreadable", Message: fmt.Sprintf("the Sent candidate uses unsupported charset %q", charset)}
			}
			return validateMIMEText(data)
		}
	}
	return validateMIMEText(data)
}

func decodeMIMECharset(data []byte, charset string) ([]byte, error) {
	var decoder interface {
		Bytes([]byte) ([]byte, error)
	}
	switch strings.ToLower(strings.TrimSpace(charset)) {
	case "iso-8859-1", "iso8859-1", "latin1", "latin-1":
		decoder = charmap.ISO8859_1.NewDecoder()
	case "windows-1252", "cp1252":
		decoder = charmap.Windows1252.NewDecoder()
	default:
		return nil, fmt.Errorf("unsupported charset")
	}
	return decoder.Bytes(data)
}

func validateMIMEText(data []byte) ([]byte, error) {
	if !utf8.Valid(data) {
		return nil, &OperationError{Code: "send_identity_unreadable", Message: "the Sent candidate text part is not valid UTF-8"}
	}
	return data, nil
}

func normalizeMIMEText(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	return strings.Trim(value, "\n")
}

// canonicalIdentityAddress keeps the case-sensitive local part (RFC 5321) and
// lowercases only the domain, like recipientAddressKey.
func canonicalIdentityAddress(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 {
		return address
	}
	return address[:at+1] + strings.ToLower(address[at+1:])
}

func canonicalDraftAddress(value string) string {
	parsed, err := stdmail.ParseAddress(strings.TrimSpace(value))
	if err != nil {
		return canonicalIdentityAddress(strings.TrimSpace(value))
	}
	return canonicalIdentityAddress(parsed.Address)
}

func canonicalDraftAddresses(values []Recipient) []string {
	addresses := make([]string, 0, len(values))
	for _, value := range values {
		addresses = append(addresses, canonicalDraftAddress(value.Address))
	}
	return addresses
}

func canonicalHeaderAddress(value string) (string, error) {
	parsed, err := stdmail.ParseAddress(strings.TrimSpace(value))
	if err != nil {
		return "", err
	}
	return canonicalIdentityAddress(parsed.Address), nil
}

func canonicalHeaderAddresses(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return []string{}, nil
	}
	parsed, err := stdmail.ParseAddressList(value)
	if err != nil {
		return nil, err
	}
	addresses := make([]string, 0, len(parsed))
	for _, address := range parsed {
		addresses = append(addresses, canonicalIdentityAddress(address.Address))
	}
	return addresses, nil
}

func hashMessageIdentity(parts []string) string {
	hash := sha256.New()
	for _, part := range parts {
		hash.Write([]byte(part))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func decodeMessageHeader(value string) string {
	decoded, err := (&mime.WordDecoder{}).DecodeHeader(value)
	if err != nil {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(decoded)
}

func normalizeMessageBody(value string) string {
	return strings.TrimSpace(strings.ReplaceAll(value, "\r\n", "\n"))
}
