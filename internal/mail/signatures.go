package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdmail "net/mail"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	SignatureSchemaVersion        = 1
	signaturesFilename            = "signatures.json"
	maximumSignatureDocumentBytes = 8 * 1024 * 1024
	maximumSignatureEntries       = 256
	maximumSignatureAccountIDLen  = 256
)

// SignatureStore persists per-account, per-sender draft signatures in the
// platform's owner-private MailCLI configuration directory.
type SignatureStore interface {
	Load(ctx context.Context) (SignatureDocument, bool, error)
	Set(ctx context.Context, entry Signature) (Signature, error)
	Remove(ctx context.Context, accountID, from string) (Signature, error)
}

type fileSignatureStore struct {
	configDir string
}

// NewSignatureStore returns a file-backed signature store under configDir.
// An empty configDir resolves to the platform's default MailCLI config root.
func NewSignatureStore(configDir string) SignatureStore {
	return &fileSignatureStore{configDir: configDir}
}

// DefaultSignatureStore returns the standard platform signature store.
func DefaultSignatureStore() SignatureStore {
	return NewSignatureStore("")
}

// DefaultSignatureConfigDir resolves the authoritative directory holding
// signatures.json on the current platform.
func DefaultSignatureConfigDir() (string, error) {
	if runtime.GOOS == "linux" {
		paths, err := statepaths.Default()
		if err != nil {
			return "", fmt.Errorf("resolve Linux signature config directory: %w", err)
		}
		return paths.Config, nil
	}
	configRoot, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve Application Support directory: %w", err)
	}
	return filepath.Join(configRoot, "MailCLI"), nil
}

func (s *fileSignatureStore) resolveDir() (string, error) {
	if s.configDir != "" {
		if !filepath.IsAbs(s.configDir) || strings.ContainsRune(s.configDir, 0) {
			return "", &OperationError{Code: "signature_config_unsafe", Message: "signature configuration directory must be an absolute path"}
		}
		return s.configDir, nil
	}
	dir, err := DefaultSignatureConfigDir()
	if err != nil {
		return "", &OperationError{Code: "signature_config_unavailable", Message: "resolve signature configuration directory", Err: err}
	}
	return dir, nil
}

func (s *fileSignatureStore) Load(ctx context.Context) (SignatureDocument, bool, error) {
	dir, err := s.resolveDir()
	if err != nil {
		return SignatureDocument{}, false, err
	}
	payload, err := privatefile.Read(ctx, dir, signaturesFilename, maximumSignatureDocumentBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptySignatureDocument(), false, nil
		}
		return SignatureDocument{}, false, classifySignatureStoreError(err, "read")
	}
	doc, err := decodeSignatureDocument(payload)
	if err != nil {
		return SignatureDocument{}, true, err
	}
	return doc, true, nil
}

func (s *fileSignatureStore) Set(ctx context.Context, entry Signature) (Signature, error) {
	normalized, err := NormalizeSignatureEntry(entry)
	if err != nil {
		return Signature{}, err
	}
	dir, err := s.resolveDir()
	if err != nil {
		return Signature{}, err
	}
	err = privatefile.Update(ctx, dir, signaturesFilename, maximumSignatureDocumentBytes, func(payload []byte) ([]byte, error) {
		doc := emptySignatureDocument()
		if len(payload) > 0 {
			var decodeErr error
			doc, decodeErr = decodeSignatureDocument(payload)
			if decodeErr != nil {
				return nil, decodeErr
			}
		}
		replaced := false
		for index := range doc.Signatures {
			if signatureEntryMatches(doc.Signatures[index], normalized.AccountID, normalized.From) {
				doc.Signatures[index] = normalized
				replaced = true
				break
			}
		}
		if !replaced {
			if len(doc.Signatures) >= maximumSignatureEntries {
				return nil, &OperationError{
					Code:    "signature_config_invalid",
					Message: fmt.Sprintf("signature configuration exceeds %d entries", maximumSignatureEntries),
				}
			}
			doc.Signatures = append(doc.Signatures, normalized)
		}
		sortSignatures(doc.Signatures)
		return encodeSignatureDocument(doc)
	})
	if err != nil {
		var opErr *OperationError
		if errors.As(err, &opErr) {
			return Signature{}, opErr
		}
		return Signature{}, classifySignatureStoreError(err, "save")
	}
	return normalized, nil
}

func (s *fileSignatureStore) Remove(ctx context.Context, accountID, from string) (Signature, error) {
	normalizedAccountID, err := normalizeSignatureAccountIDValue(accountID)
	if err != nil {
		return Signature{}, err
	}
	normalizedFrom, err := NormalizeSignatureFrom(from)
	if err != nil {
		return Signature{}, err
	}
	dir, err := s.resolveDir()
	if err != nil {
		return Signature{}, err
	}
	// Avoid creating the configuration directory when no configuration exists.
	checkRoot, openErr := privatefile.OpenDirectory(ctx, dir, false)
	if openErr != nil {
		if errors.Is(openErr, os.ErrNotExist) {
			return Signature{}, signatureNotFoundError(normalizedAccountID, normalizedFrom)
		}
		return Signature{}, classifySignatureStoreError(openErr, "open")
	}
	_ = checkRoot.Close()

	var removed Signature
	err = privatefile.Update(ctx, dir, signaturesFilename, maximumSignatureDocumentBytes, func(payload []byte) ([]byte, error) {
		if len(payload) == 0 {
			return nil, signatureNotFoundError(normalizedAccountID, normalizedFrom)
		}
		doc, decodeErr := decodeSignatureDocument(payload)
		if decodeErr != nil {
			return nil, decodeErr
		}
		foundIndex := -1
		for index, existing := range doc.Signatures {
			if signatureEntryMatches(existing, normalizedAccountID, normalizedFrom) {
				foundIndex = index
				removed = existing
				break
			}
		}
		if foundIndex < 0 {
			return nil, signatureNotFoundError(normalizedAccountID, normalizedFrom)
		}
		doc.Signatures = append(doc.Signatures[:foundIndex], doc.Signatures[foundIndex+1:]...)
		sortSignatures(doc.Signatures)
		return encodeSignatureDocument(doc)
	})
	if err != nil {
		var opErr *OperationError
		if errors.As(err, &opErr) {
			return Signature{}, opErr
		}
		return Signature{}, classifySignatureStoreError(err, "update")
	}
	return removed, nil
}

func emptySignatureDocument() SignatureDocument {
	return SignatureDocument{SchemaVersion: SignatureSchemaVersion, Signatures: []Signature{}}
}

func signatureNotFoundError(accountID, from string) error {
	return &OperationError{
		Code:    "signature_not_found",
		Message: fmt.Sprintf("no signature configured for sender %s on account %s", from, accountID),
	}
}

func classifySignatureStoreError(err error, action string) error {
	if err == nil {
		return nil
	}
	var opErr *OperationError
	if errors.As(err, &opErr) {
		return opErr
	}
	var unsafeAncestor *privatefile.UnsafeDirectoryAncestor
	if errors.As(err, &unsafeAncestor) {
		return &OperationError{
			Code:    "signature_config_unsafe",
			Message: "signature configuration directory has an unsafe ancestor; require owner-only 0700 directory and 0600 file without symlinks",
			Err:     err,
		}
	}
	if errors.Is(err, privatefile.ErrUnsafe) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return &OperationError{
			Code:    "signature_config_unsafe",
			Message: "signature configuration directory or file is unsafe; require owner-only 0700 directory and 0600 regular file without symlinks",
			Err:     err,
		}
	}
	return &OperationError{
		Code:    "signature_config_unavailable",
		Message: fmt.Sprintf("could not %s signature configuration; verify directory permissions and retry", action),
		Err:     err,
	}
}

// DecodeSignatureAccountID decodes an account reference and returns its exact
// stable AccountID. Both legacy and compact refs for one account decode to the
// same AccountID.
func DecodeSignatureAccountID(accountRef string) (string, error) {
	accountRef = strings.TrimSpace(accountRef)
	if accountRef == "" {
		return "", validationError("account ref is required")
	}
	decoded, err := mailref.DecodeAccount(accountRef)
	if err != nil {
		var refErr *mailref.AccountReferenceError
		if errors.As(err, &refErr) && refErr.Kind == mailref.AccountReferenceVersionUnsupported {
			return "", &OperationError{
				Code:    "account_reference_version_unsupported",
				Message: fmt.Sprintf("account ref %q uses an unsupported version", accountRef),
				Err:     err,
			}
		}
		return "", &OperationError{
			Code:    "account_reference_invalid",
			Message: fmt.Sprintf("account ref %q cannot be decoded", accountRef),
			Err:     err,
		}
	}
	return normalizeSignatureAccountIDValue(decoded.AccountID)
}

func normalizeSignatureAccountIDValue(accountID string) (string, error) {
	if accountID == "" || strings.TrimSpace(accountID) != accountID || len(accountID) > maximumSignatureAccountIDLen ||
		strings.ContainsAny(accountID, "\r\n\x00") || !utf8.ValidString(accountID) {
		return "", &OperationError{
			Code:    "signature_config_invalid",
			Message: "signature account_id must be a non-empty identifier without control characters or surrounding whitespace",
		}
	}
	return accountID, nil
}

// NormalizeSignatureFrom validates and canonicalizes a signature sender address.
// Local-part case is preserved while the domain is lowercased. Display names are rejected.
func NormalizeSignatureFrom(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") || !utf8.ValidString(trimmed) {
		return "", &OperationError{Code: "invalid_address", Message: "signature sender address is invalid"}
	}
	parsed, err := stdmail.ParseAddress(trimmed)
	if err != nil || parsed.Address == "" || parsed.Name != "" || strings.ContainsAny(trimmed, "<>") {
		return "", &OperationError{Code: "invalid_address", Message: "signature sender must be one plain email address without a display name"}
	}
	return canonicalMailboxAddress(parsed.Address)
}

func normalizeDraftSenderAddress(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n\x00") || !utf8.ValidString(trimmed) {
		return "", &OperationError{Code: "invalid_address", Message: "sender address is invalid"}
	}
	parsed, err := stdmail.ParseAddress(trimmed)
	if err != nil || parsed.Address == "" {
		return "", &OperationError{Code: "invalid_address", Message: "sender address is invalid"}
	}
	return canonicalMailboxAddress(parsed.Address)
}

func canonicalMailboxAddress(address string) (string, error) {
	at := strings.LastIndexByte(address, '@')
	if at <= 0 || at == len(address)-1 {
		return "", &OperationError{Code: "invalid_address", Message: "sender address must include a domain"}
	}
	return MailboxAddrSpec(address[:at+1] + strings.ToLower(address[at+1:])), nil
}

// NormalizeSignatureFormat validates a signature body format.
func NormalizeSignatureFormat(format DraftBodyFormat) (DraftBodyFormat, error) {
	normalized := DraftBodyFormat(strings.ToLower(strings.TrimSpace(string(format))))
	if normalized == "" {
		normalized = DraftBodyPlain
	}
	switch normalized {
	case DraftBodyPlain, DraftBodyMarkdown, DraftBodyHTML:
		return normalized, nil
	default:
		return "", validationError("signature format must be plain, markdown, or html")
	}
}

// NormalizeSignatureEntry validates and canonicalizes one signature entry.
func NormalizeSignatureEntry(entry Signature) (Signature, error) {
	accountID, err := normalizeSignatureAccountIDValue(entry.AccountID)
	if err != nil {
		return Signature{}, err
	}
	from, err := NormalizeSignatureFrom(entry.From)
	if err != nil {
		return Signature{}, err
	}
	format, err := NormalizeSignatureFormat(entry.Format)
	if err != nil {
		return Signature{}, err
	}
	if entry.Body == "" {
		return Signature{}, validationError("signature body must not be empty; use signatures remove to delete an entry")
	}
	if len(entry.Body) > MaximumDraftBodyBytes {
		return Signature{}, validationError("signature body exceeds 4 MiB")
	}
	if !utf8.ValidString(entry.Body) || strings.ContainsRune(entry.Body, 0) {
		return Signature{}, validationError("signature body must be valid UTF-8 without NUL bytes")
	}
	return Signature{
		AccountID: accountID,
		From:      from,
		Format:    format,
		Body:      entry.Body,
	}, nil
}

func decodeSignatureDocument(payload []byte) (SignatureDocument, error) {
	if !utf8.Valid(payload) {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: "signature configuration file is not valid UTF-8",
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var doc SignatureDocument
	if err := decoder.Decode(&doc); err != nil {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: "signature configuration file is malformed JSON",
		}
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: "signature configuration file must contain exactly one JSON object",
		}
	}
	if doc.SchemaVersion != SignatureSchemaVersion {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: fmt.Sprintf("signature configuration schema_version must be %d", SignatureSchemaVersion),
		}
	}
	if doc.Signatures == nil {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: "signature configuration must include a signatures array",
		}
	}
	if len(doc.Signatures) > maximumSignatureEntries {
		return SignatureDocument{}, &OperationError{
			Code:    "signature_config_invalid",
			Message: fmt.Sprintf("signature configuration exceeds %d entries", maximumSignatureEntries),
		}
	}
	normalized := make([]Signature, 0, len(doc.Signatures))
	seen := make(map[string]struct{}, len(doc.Signatures))
	for index, entry := range doc.Signatures {
		if entry.Format == "" {
			return SignatureDocument{}, &OperationError{
				Code:    "signature_config_invalid",
				Message: fmt.Sprintf("signature entry %d is missing format", index),
			}
		}
		clean, err := NormalizeSignatureEntry(entry)
		if err != nil {
			return SignatureDocument{}, &OperationError{
				Code:    "signature_config_invalid",
				Message: fmt.Sprintf("signature entry %d is invalid", index),
			}
		}
		key := signatureKey(clean.AccountID, clean.From)
		if _, duplicate := seen[key]; duplicate {
			return SignatureDocument{}, &OperationError{
				Code:    "signature_config_invalid",
				Message: fmt.Sprintf("signature configuration contains duplicate entry for account %s and sender %s", clean.AccountID, clean.From),
			}
		}
		seen[key] = struct{}{}
		normalized = append(normalized, clean)
	}
	sortSignatures(normalized)
	return SignatureDocument{SchemaVersion: SignatureSchemaVersion, Signatures: normalized}, nil
}

func encodeSignatureDocument(doc SignatureDocument) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return nil, &OperationError{Code: "signature_config_unavailable", Message: "encode signature configuration", Err: err}
	}
	if buffer.Len() > maximumSignatureDocumentBytes {
		return nil, &OperationError{Code: "signature_config_invalid", Message: "signature configuration exceeds 8 MiB"}
	}
	return buffer.Bytes(), nil
}

func signatureKey(accountID, normalizedFrom string) string {
	return strings.ToLower(accountID) + "\x00" + normalizedFrom
}

func signatureEntryMatches(entry Signature, accountID, normalizedFrom string) bool {
	return strings.EqualFold(entry.AccountID, accountID) && entry.From == normalizedFrom
}

func sortSignatures(entries []Signature) {
	sort.Slice(entries, func(i, j int) bool {
		leftID, rightID := strings.ToLower(entries[i].AccountID), strings.ToLower(entries[j].AccountID)
		if leftID != rightID {
			return leftID < rightID
		}
		if entries[i].AccountID != entries[j].AccountID {
			return entries[i].AccountID < entries[j].AccountID
		}
		return entries[i].From < entries[j].From
	})
}

// LookupSignature finds the signature matching exact accountID and normalizedFrom.
func LookupSignature(doc SignatureDocument, accountID, normalizedFrom string) (Signature, bool) {
	for _, entry := range doc.Signatures {
		if signatureEntryMatches(entry, accountID, normalizedFrom) {
			return entry, true
		}
	}
	return Signature{}, false
}

// FilterSignatures returns entries matching the optional accountID and/or normalizedFrom filters.
func FilterSignatures(doc SignatureDocument, accountID, normalizedFrom string) []Signature {
	result := make([]Signature, 0, len(doc.Signatures))
	for _, entry := range doc.Signatures {
		if accountID != "" && !strings.EqualFold(entry.AccountID, accountID) {
			continue
		}
		if normalizedFrom != "" && entry.From != normalizedFrom {
			continue
		}
		result = append(result, entry)
	}
	return result
}

type signatureAccountInfo struct {
	accountID  string
	disabled   bool
	degraded   bool
	identities []string
}

func (s *Service) signatureAccountCatalog(ctx context.Context) ([]signatureAccountInfo, bool, error) {
	if s != nil && s.reads != nil {
		list, err := s.ListAccounts(ctx)
		if err != nil {
			return nil, false, err
		}
		accounts := make([]signatureAccountInfo, 0, len(list))
		for _, account := range list {
			decoded, decodeErr := mailref.DecodeAccount(account.Ref)
			if decodeErr != nil {
				continue
			}
			disabled := account.State == "disabled" || (account.Linux != nil && !account.Linux.Enabled)
			degraded := account.State == "degraded"
			accounts = append(accounts, signatureAccountInfo{
				accountID:  decoded.AccountID,
				disabled:   disabled,
				degraded:   degraded,
				identities: derivedSenderIdentities(account),
			})
		}
		return accounts, true, nil
	}
	return s.linuxSignatureAccountCatalog(ctx)
}

// ValidateSignatureAccountRef decodes accountRef and verifies it against the
// local account catalog when available, rejecting stale, disabled or degraded accounts.
func (s *Service) ValidateSignatureAccountRef(ctx context.Context, accountRef string) (string, error) {
	accountID, err := DecodeSignatureAccountID(accountRef)
	if err != nil {
		return "", err
	}
	catalog, available, err := s.signatureAccountCatalog(ctx)
	if err != nil {
		return "", err
	}
	if !available {
		return accountID, nil
	}
	if err := validateAccountInSignatureCatalog(catalog, accountID); err != nil {
		return "", err
	}
	return accountID, nil
}

func validateAccountInSignatureCatalog(catalog []signatureAccountInfo, accountID string) error {
	for _, account := range catalog {
		if !strings.EqualFold(account.accountID, accountID) {
			continue
		}
		if account.disabled {
			return &OperationError{
				Code:    "account_disabled",
				Message: fmt.Sprintf("account %s is disabled", accountID),
			}
		}
		if account.degraded {
			return &OperationError{
				Code:    "account_degraded",
				Message: fmt.Sprintf("account %s is degraded", accountID),
			}
		}
		return nil
	}
	return &OperationError{
		Code:    "account_not_found",
		Message: fmt.Sprintf("account %s does not exist in the local account catalog", accountID),
	}
}

func (s *Service) resolveSignatureIdentity(ctx context.Context, accountRef, from string) (string, string, bool, error) {
	if strings.TrimSpace(from) == "" {
		return "", "", false, nil
	}
	normalizedFrom, err := normalizeDraftSenderAddress(from)
	if err != nil {
		return "", "", false, err
	}
	if strings.TrimSpace(accountRef) != "" {
		accountID, err := s.ValidateSignatureAccountRef(ctx, accountRef)
		if err != nil {
			return "", "", false, err
		}
		return accountID, normalizedFrom, true, nil
	}
	// Try local account bindings first (macOS send bindings) with zero Mail.app/Keychain access.
	if s != nil && s.send.AccountBindings != nil {
		bindings, err := s.send.AccountBindings.LoadAccountBindings()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			var bindingErr *AccountBindingError
			if !errors.As(err, &bindingErr) || bindingErr.Code != "account_binding_missing" {
				return "", "", false, err
			}
		} else if err == nil && len(bindings.Bindings) > 0 {
			binding, found, resolveErr := ResolveAccountBinding(bindings, normalizedFrom, "")
			if resolveErr != nil {
				return "", "", false, resolveErr
			}
			if found {
				catalog, available, catErr := s.signatureAccountCatalog(ctx)
				if catErr != nil {
					return "", "", false, catErr
				}
				if available {
					if err := validateAccountInSignatureCatalog(catalog, binding.AccountID); err != nil {
						return "", "", false, err
					}
				}
				return binding.AccountID, normalizedFrom, true, nil
			}
		}
	}
	// Fall back to the local account catalog (Linux accounts.json or opened store catalog).
	catalog, available, err := s.signatureAccountCatalog(ctx)
	if err != nil {
		return "", "", false, err
	}
	if !available {
		return "", normalizedFrom, false, nil
	}
	var matched []string
	for _, account := range catalog {
		if account.disabled || account.degraded {
			continue
		}
		for _, identity := range account.identities {
			if identity == normalizedFrom {
				matched = append(matched, account.accountID)
				break
			}
		}
	}
	if len(matched) == 1 {
		return matched[0], normalizedFrom, true, nil
	}
	if len(matched) > 1 {
		return "", "", false, &AccountBindingError{
			Code:    "account_binding_ambiguous",
			Message: fmt.Sprintf("sender %s belongs to multiple accounts; provide an explicit --account ref", normalizedFrom),
		}
	}
	return "", normalizedFrom, false, nil
}

// resolveSignatureForDraft loads signatures.json and selects the matching entry
// for the candidate account/sender. When requireMatch is false (draft creation),
// absent config, unresolved identity or no matching entry returns (nil, nil).
func (s *Service) resolveSignatureForDraft(ctx context.Context, accountRef, from string, requireMatch bool) (*DraftSignatureSnapshot, error) {
	if !requireMatch && strings.TrimSpace(from) == "" {
		return nil, nil
	}
	store := s.SignatureStore()
	if store == nil {
		if requireMatch {
			return nil, &OperationError{Code: "signature_not_found", Message: "no signature configuration is available"}
		}
		return nil, nil
	}
	doc, found, err := store.Load(ctx)
	if err != nil {
		return nil, err
	}
	if !found || len(doc.Signatures) == 0 {
		if requireMatch {
			return nil, &OperationError{Code: "signature_not_found", Message: "no signature is configured; run mailcli signatures set first"}
		}
		return nil, nil
	}
	accountID, normalizedFrom, resolved, err := s.resolveSignatureIdentity(ctx, accountRef, from)
	if err != nil {
		return nil, err
	}
	if !resolved {
		if requireMatch {
			return nil, &OperationError{
				Code:    "account_identity_missing",
				Message: "cannot resolve an account and sender identity for signature selection; supply --account and --from",
			}
		}
		return nil, nil
	}
	match, ok := LookupSignature(doc, accountID, normalizedFrom)
	if !ok {
		if requireMatch {
			return nil, signatureNotFoundError(accountID, normalizedFrom)
		}
		return nil, nil
	}
	return &DraftSignatureSnapshot{
		AccountID: match.AccountID,
		From:      match.From,
		Format:    match.Format,
		Body:      match.Body,
	}, nil
}
