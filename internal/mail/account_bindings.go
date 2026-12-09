package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdmail "net/mail"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"mailcli/internal/transport"
)

const (
	AccountBindingVersion       = 1
	maximumAccountBindingBytes  = 256 * 1024
	maximumAccountBindings      = 128
	maximumSenderAliasesPerBind = 64
	accountBindingLockWait      = 2 * time.Second
	accountBindingTemporaryAge  = 10 * time.Minute
)

// AccountBinding connects one stable Mail account identity to the sender
// aliases that may be used for it and to the Keychain lookup identity. It
// never contains a password or any other secret. The optional explicit
// endpoint fields pin SMTP submission and IMAP access to validated public
// hosts; when present they take precedence over the provider domain table.
type AccountBinding struct {
	AccountID         string   `json:"account_id"`
	SenderAliases     []string `json:"sender_aliases"`
	CredentialAccount string   `json:"credential_account"`
	SMTPHost          string   `json:"smtp_host,omitempty"`
	SMTPPort          int      `json:"smtp_port,omitempty"`
	IMAPHost          string   `json:"imap_host,omitempty"`
	IMAPPort          int      `json:"imap_port,omitempty"`
}

// AccountBindingFile is the private, versioned on-disk binding document.
type AccountBindingFile struct {
	Version  int              `json:"version"`
	Bindings []AccountBinding `json:"bindings"`
}

// AccountBindingUpdate transforms one validated account-binding document.
// The file store invokes it while holding the cross-process update lock.
type AccountBindingUpdate func(AccountBindingFile) (AccountBindingFile, error)

// AccountBindingPublicationStatus describes whether a failed update reached
// the atomic rename boundary.
type AccountBindingPublicationStatus string

const (
	AccountBindingPublicationNone     AccountBindingPublicationStatus = "none"
	AccountBindingPublicationUnknown  AccountBindingPublicationStatus = "unknown"
	AccountBindingPublicationComplete AccountBindingPublicationStatus = "complete"
)

// AccountBindingStore persists explicit account identity bindings.
type AccountBindingStore interface {
	LoadAccountBindings(context.Context) (AccountBindingFile, error)
	UpdateAccountBindings(context.Context, AccountBindingUpdate) error
	// UpsertAccountBinding replaces one account binding through the same serialized update.
	UpsertAccountBinding(context.Context, AccountBinding) error
}

// AccountBindingError is a typed failure for binding state or validation.
type AccountBindingError struct {
	Code              string
	Message           string
	Err               error
	publicationStatus AccountBindingPublicationStatus
	// Flag has the meaning of ValidationError.Flag.
	Flag string
}

// FailingFlag reports the flag the caller has to change, or "".
func (e *AccountBindingError) FailingFlag() string {
	return e.Flag
}

func (e *AccountBindingError) Error() string {
	if e.Err == nil {
		return e.Code + ": " + e.Message
	}
	return e.Code + ": " + e.Message + ": " + e.Err.Error()
}

func (e *AccountBindingError) Unwrap() error { return e.Err }

func (e *AccountBindingError) ErrorCode() string { return e.Code }

// BindingPublicationStatus reports the publication boundary reached before
// this error. Errors before rename have no published binding; errors after
// rename are conservatively uncertain until the directory sync succeeds.
func (e *AccountBindingError) BindingPublicationStatus() AccountBindingPublicationStatus {
	if e.publicationStatus == AccountBindingPublicationUnknown || e.publicationStatus == AccountBindingPublicationComplete {
		return e.publicationStatus
	}
	return AccountBindingPublicationNone
}

// NewAccountBindingStore returns a file-backed binding store. An empty path
// resolves to the user's private MailCLI application-support directory.
func NewAccountBindingStore(path string) AccountBindingStore {
	return &fileAccountBindingStore{path: path}
}

// DefaultAccountBindingStore returns the standard private binding store.
func DefaultAccountBindingStore() AccountBindingStore {
	return NewAccountBindingStore("")
}

// NormalizeAccountBinding validates and canonicalizes one binding before it
// is persisted or used. Provider aliases and the credential identity must
// belong to the same supported provider family.
func NormalizeAccountBinding(binding AccountBinding) (AccountBinding, error) {
	binding.AccountID = strings.ToUpper(strings.TrimSpace(binding.AccountID))
	if binding.AccountID == "" || strings.ContainsAny(binding.AccountID, "\r\n\x00") {
		return AccountBinding{}, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: "account binding requires a stable account ID without control characters",
		}
	}
	if len(binding.SenderAliases) == 0 || len(binding.SenderAliases) > maximumSenderAliasesPerBind {
		return AccountBinding{}, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: fmt.Sprintf("account binding requires 1 to %d sender aliases", maximumSenderAliasesPerBind),
		}
	}
	credential, err := normalizeBindingAddress(binding.CredentialAccount)
	if err != nil {
		return AccountBinding{}, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: "credential account is invalid",
			Err:     err,
		}
	}
	binding.CredentialAccount = credential
	binding, err = normalizeBindingEndpoints(binding)
	if err != nil {
		return AccountBinding{}, err
	}
	explicitHosts := binding.SMTPHost != "" || binding.IMAPHost != ""
	seen := make(map[string]struct{}, len(binding.SenderAliases))
	aliases := make([]string, 0, len(binding.SenderAliases))
	var providerHost string
	var providerPort int
	for _, value := range binding.SenderAliases {
		alias, err := normalizeBindingAddress(value)
		if err != nil {
			return AccountBinding{}, &AccountBindingError{
				Code:    "account_binding_invalid",
				Message: "sender alias is invalid",
				Err:     err,
			}
		}
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			return AccountBinding{}, &AccountBindingError{
				Code:    "account_binding_invalid",
				Message: "sender aliases must be unique case-insensitively",
			}
		}
		seen[key] = struct{}{}
		if !explicitHosts {
			_, _, imapHost, imapPort, providerErr := transport.ProviderHosts(alias)
			if providerErr != nil {
				return AccountBinding{}, providerBindingError("sender alias", alias, providerErr)
			}
			if providerHost == "" {
				providerHost, providerPort = imapHost, imapPort
			} else if providerHost != imapHost || providerPort != imapPort {
				return AccountBinding{}, &AccountBindingError{
					Code:    "account_binding_provider_mismatch",
					Message: "sender aliases must use one supported provider",
				}
			}
		}
		aliases = append(aliases, alias)
	}
	if !explicitHosts {
		_, _, credentialHost, credentialPort, providerErr := transport.ProviderHosts(credential)
		if providerErr != nil {
			return AccountBinding{}, providerBindingError("credential account", credential, providerErr)
		}
		if providerHost != credentialHost || providerPort != credentialPort {
			return AccountBinding{}, &AccountBindingError{
				Code:    "account_binding_provider_mismatch",
				Message: "credential account must use the same supported provider as its sender aliases",
			}
		}
	}
	sort.Slice(aliases, func(left, right int) bool {
		return strings.ToLower(aliases[left]) < strings.ToLower(aliases[right])
	})
	binding.SenderAliases = aliases
	return binding, nil
}

// ValidateBindingHosts checks one explicit endpoint set without touching a
// binding. CLI validation runs it before credentials are prompted or stored.
func ValidateBindingHosts(smtpHost string, smtpPort int, imapHost string, imapPort int) error {
	_, err := normalizeBindingEndpoints(AccountBinding{
		SMTPHost: smtpHost, SMTPPort: smtpPort,
		IMAPHost: imapHost, IMAPPort: imapPort,
	})
	return err
}

// normalizeBindingEndpoints validates the optional explicit host/port pairs.
// Each leg is independent: a host requires a usable port and a port requires
// a host. Hosts must be public DNS names or public IP literals; loopback,
// private, link-local, multicast, and unspecified targets are rejected.
func normalizeBindingEndpoints(binding AccountBinding) (AccountBinding, error) {
	var err error
	if binding.SMTPHost, binding.SMTPPort, err = normalizeBindingEndpoint("smtp", binding.SMTPHost, binding.SMTPPort); err != nil {
		return AccountBinding{}, err
	}
	if binding.IMAPHost, binding.IMAPPort, err = normalizeBindingEndpoint("imap", binding.IMAPHost, binding.IMAPPort); err != nil {
		return AccountBinding{}, err
	}
	return binding, nil
}

func normalizeBindingEndpoint(protocol, host string, port int) (string, int, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		if port != 0 {
			return "", 0, &AccountBindingError{
				Code:    "account_binding_host_invalid",
				Message: protocol + " port requires an explicit host",
			}
		}
		return "", 0, nil
	}
	if port < 1 || port > 65535 {
		return "", 0, &AccountBindingError{
			Code:    "account_binding_host_invalid",
			Message: protocol + " port must be between 1 and 65535",
		}
	}
	normalized, err := normalizeBindingHost(host)
	if err != nil {
		return "", 0, &AccountBindingError{
			Code:    "account_binding_host_invalid",
			Message: protocol + " host is invalid",
			Err:     err,
		}
	}
	return normalized, port, nil
}

func normalizeBindingHost(host string) (string, error) {
	if len(host) > 253 || strings.ContainsAny(host, " \t\r\n\x00/@") {
		return "", errors.New("host contains invalid characters")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
			addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
			return "", errors.New("host must not be a private, loopback, link-local, multicast, or unspecified address")
		}
		return addr.String(), nil
	}
	if strings.ContainsAny(host, ":") {
		return "", errors.New("host is not a valid DNS name or IP literal")
	}
	if host == "localhost" {
		return "", errors.New("host must not be a private or reserved name")
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa", ".lan", ".corp"} {
		if strings.HasSuffix(host, suffix) {
			return "", errors.New("host must not be a private or reserved name")
		}
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", errors.New("host must be a fully qualified DNS name or a public IP literal")
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return "", errors.New("host label is empty or too long")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("host label must not start or end with a hyphen")
		}
		for _, r := range label {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				return "", errors.New("host contains invalid characters")
			}
		}
	}
	return host, nil
}

// AccountDirectOpsSupport reports whether at least one permitted sender
// identity resolves direct SMTP/IMAP endpoints. It reuses
// ResolveTransportHosts so the annotation mirrors the resolution the
// mutation and send paths perform; a nil binding covers the unbound
// provider-table case. Bound accounts evaluate their binding sender
// aliases; unbound accounts evaluate the union of their sender fields.
func AccountDirectOpsSupport(account Account, binding *AccountBinding) (bool, DirectOpsReason) {
	var candidates []string
	if binding != nil {
		candidates = binding.SenderAliases
	} else {
		candidates = append(candidates, account.EmailAddresses...)
		candidates = append(candidates, account.DiscoveredSenderIdentities...)
		candidates = append(candidates, account.ConfiguredSenderAliases...)
	}
	for _, sender := range candidates {
		if _, _, _, _, err := ResolveTransportHosts(sender, binding); err == nil {
			if binding != nil && (binding.SMTPHost != "" || binding.IMAPHost != "") {
				return true, DirectOpsReasonBindingHosts
			}
			return true, DirectOpsReasonProviderSupported
		}
	}
	return false, DirectOpsReasonUnsupportedProvider
}

// ResolveTransportHosts resolves the SMTP and IMAP endpoints for a sender,
// preferring explicit binding hosts per leg and falling back to the provider
// domain table. Explicit hosts arrive pre-validated by binding normalization;
// when the provider lookup fails, both legs must be explicit to proceed.
func ResolveTransportHosts(email string, binding *AccountBinding) (smtpHost string, smtpPort int, imapHost string, imapPort int, err error) {
	smtpHost, smtpPort, imapHost, imapPort, err = transport.ProviderHosts(email)
	if binding != nil {
		if binding.SMTPHost != "" {
			smtpHost, smtpPort = binding.SMTPHost, binding.SMTPPort
		}
		if binding.IMAPHost != "" {
			imapHost, imapPort = binding.IMAPHost, binding.IMAPPort
		}
	}
	if err != nil && (smtpHost == "" || imapHost == "") {
		return "", 0, "", 0, err
	}
	return smtpHost, smtpPort, imapHost, imapPort, nil
}

func normalizeBindingAddress(value string) (string, error) {
	parsed, err := stdmail.ParseAddress(strings.TrimSpace(value))
	if err != nil || parsed.Address == "" {
		if err == nil {
			err = errors.New("address is empty")
		}
		return "", err
	}
	if strings.ContainsAny(parsed.Address, "\r\n\x00") {
		return "", errors.New("address contains control characters")
	}
	return MailboxAddrSpec(parsed.Address), nil
}

func providerBindingError(kind, address string, cause error) error {
	code := transport.ErrorCode(cause)
	if code == "" {
		code = "account_binding_provider_invalid"
	}
	return &AccountBindingError{
		Code:    code,
		Message: fmt.Sprintf("%s %s is not supported", kind, address),
		Err:     cause,
	}
}

func validateAccountBindingFile(document AccountBindingFile) (AccountBindingFile, error) {
	if document.Version != AccountBindingVersion {
		return AccountBindingFile{}, &AccountBindingError{
			Code:    "account_binding_version_unsupported",
			Message: fmt.Sprintf("account binding file version %d is unsupported; expected %d", document.Version, AccountBindingVersion),
		}
	}
	if len(document.Bindings) > maximumAccountBindings {
		return AccountBindingFile{}, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: fmt.Sprintf("account binding file contains more than %d bindings", maximumAccountBindings),
		}
	}
	seen := make(map[string]struct{}, len(document.Bindings))
	bindings := make([]AccountBinding, 0, len(document.Bindings))
	for _, binding := range document.Bindings {
		normalized, err := NormalizeAccountBinding(binding)
		if err != nil {
			return AccountBindingFile{}, err
		}
		if _, exists := seen[normalized.AccountID]; exists {
			return AccountBindingFile{}, &AccountBindingError{
				Code:    "account_binding_invalid",
				Message: "account binding file contains duplicate account IDs",
			}
		}
		seen[normalized.AccountID] = struct{}{}
		bindings = append(bindings, normalized)
	}
	sort.Slice(bindings, func(left, right int) bool {
		return bindings[left].AccountID < bindings[right].AccountID
	})
	document.Bindings = bindings
	return document, nil
}

// ResolveAccountBinding finds the binding for an alias. A missing binding is
// reported by found=false so callers can retain the legacy sender fallback.
// Without an account ID, multiple matching accounts fail closed.
func ResolveAccountBinding(
	document AccountBindingFile,
	alias string,
	accountID string,
) (binding AccountBinding, found bool, err error) {
	document, err = validateAccountBindingFile(document)
	if err != nil {
		return AccountBinding{}, false, err
	}
	canonical, err := normalizeBindingAddress(alias)
	if err != nil {
		return AccountBinding{}, false, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: "sender alias is invalid",
			Err:     err,
		}
	}
	accountID = strings.ToUpper(strings.TrimSpace(accountID))
	matches := make([]AccountBinding, 0, 2)
	for _, candidate := range document.Bindings {
		if accountID != "" && candidate.AccountID != accountID {
			continue
		}
		for _, candidateAlias := range candidate.SenderAliases {
			if strings.EqualFold(candidateAlias, canonical) {
				matches = append(matches, candidate)
				break
			}
		}
	}
	if len(matches) == 0 {
		return AccountBinding{}, false, nil
	}
	if len(matches) > 1 {
		return AccountBinding{}, false, &AccountBindingError{
			Code:    "account_binding_ambiguous",
			Message: fmt.Sprintf("sender alias %s is bound to multiple Mail accounts; provide an explicit account ref", canonical),
		}
	}
	return matches[0], true, nil
}

// FindAccountBinding returns the binding for one stable account identity.
// It validates the complete document before selecting the entry so callers
// never use a partially trusted mapping.
func FindAccountBinding(
	document AccountBindingFile,
	accountID string,
) (binding AccountBinding, found bool, err error) {
	document, err = validateAccountBindingFile(document)
	if err != nil {
		return AccountBinding{}, false, err
	}
	accountID = strings.ToUpper(strings.TrimSpace(accountID))
	if accountID == "" {
		return AccountBinding{}, false, &AccountBindingError{
			Code:    "account_binding_invalid",
			Message: "account binding lookup requires a stable account ID",
		}
	}
	for _, candidate := range document.Bindings {
		if candidate.AccountID == accountID {
			return candidate, true, nil
		}
	}
	return AccountBinding{}, false, nil
}

type fileAccountBindingStore struct {
	path            string
	publicationHook func(accountBindingPublicationBoundary) error
	// lockWait bounds the wait for the binding lock; zero means
	// accountBindingLockWait.
	lockWait time.Duration

	// memo keeps the last decoded document with the identity of the file it
	// came from, so repeated loads of an unchanged file skip the read and
	// decode. Each load still checks the file with one lstat.
	memoMu sync.Mutex
	memo   *accountBindingMemo
	// decodes counts file reads and decodes; tests use it.
	decodes int
}

type accountBindingMemo struct {
	document AccountBindingFile
	info     os.FileInfo
}

// sameFileVersion reports whether two observations show the same file with
// unchanged size, mode and modification time.
func sameFileVersion(previous os.FileInfo, current os.FileInfo) bool {
	return os.SameFile(previous, current) && previous.Size() == current.Size() &&
		previous.Mode() == current.Mode() && previous.ModTime().Equal(current.ModTime())
}

func cloneAccountBindingFile(document AccountBindingFile) AccountBindingFile {
	clone := AccountBindingFile{Version: document.Version, Bindings: make([]AccountBinding, len(document.Bindings))}
	for index, binding := range document.Bindings {
		binding.SenderAliases = append([]string(nil), binding.SenderAliases...)
		clone.Bindings[index] = binding
	}
	return clone
}

func (s *fileAccountBindingStore) dropMemo() {
	s.memoMu.Lock()
	s.memo = nil
	s.memoMu.Unlock()
}

type accountBindingPublicationBoundary uint8

const (
	accountBindingBeforeRename accountBindingPublicationBoundary = iota
	accountBindingAfterRename
)

func (s *fileAccountBindingStore) bindingPath(create bool) (string, error) {
	path := s.path
	if path == "" {
		configRoot, err := os.UserConfigDir()
		if err != nil {
			return "", &AccountBindingError{Code: "account_binding_unavailable", Message: "resolve MailCLI application-support directory", Err: err}
		}
		path = filepath.Join(configRoot, "MailCLI", "account-bindings.json")
	}
	if !filepath.IsAbs(path) {
		return "", &AccountBindingError{Code: "account_binding_invalid", Message: "account binding path must be absolute"}
	}
	directory := filepath.Dir(path)
	if create {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return "", &AccountBindingError{Code: "account_binding_unavailable", Message: "create private account-binding directory", Err: err}
		}
	}
	info, err := os.Lstat(directory)
	if err != nil {
		if !create && os.IsNotExist(err) {
			return path, nil
		}
		return "", &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect account-binding directory", Err: err}
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", &AccountBindingError{Code: "account_binding_unavailable", Message: "account-binding directory must be a real directory"}
	}
	return path, nil
}

func (s *fileAccountBindingStore) LoadAccountBindings(ctx context.Context) (AccountBindingFile, error) {
	if err := ctx.Err(); err != nil {
		return AccountBindingFile{}, err
	}
	path, err := s.bindingPath(false)
	if err != nil {
		return AccountBindingFile{}, err
	}
	storage := &draftStorage{rootName: filepath.Dir(path)}
	name := filepath.Base(path)
	s.memoMu.Lock()
	defer s.memoMu.Unlock()
	if s.memo != nil {
		if info, err := storage.lstat(name); err == nil && sameFileVersion(s.memo.info, info) {
			return cloneAccountBindingFile(s.memo.document), nil
		}
		s.memo = nil
	}
	document, info, err := loadAccountBindingsFromStorage(ctx, storage, name)
	s.decodes++
	if err == nil && info != nil {
		s.memo = &accountBindingMemo{document: cloneAccountBindingFile(document), info: info}
	}
	return document, err
}

func loadAccountBindingsFromStorage(ctx context.Context, storage *draftStorage, name string) (AccountBindingFile, os.FileInfo, error) {
	info, err := storage.lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return AccountBindingFile{Version: AccountBindingVersion, Bindings: []AccountBinding{}}, nil, nil
	}
	if err != nil {
		return AccountBindingFile{}, nil, &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect account-binding file", Err: err}
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > maximumAccountBindingBytes {
		return AccountBindingFile{}, nil, &AccountBindingError{Code: "account_binding_invalid", Message: "account-binding file must be a bounded regular file"}
	}
	payload, err := readBoundedRegularFile(ctx, name, info, maximumAccountBindingBytes, storage)
	if err != nil {
		return AccountBindingFile{}, nil, &AccountBindingError{Code: "account_binding_unavailable", Message: "read account-binding file", Err: err}
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	var document AccountBindingFile
	if err := decoder.Decode(&document); err != nil {
		return AccountBindingFile{}, nil, &AccountBindingError{Code: "account_binding_invalid", Message: "decode account-binding file", Err: err}
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		return AccountBindingFile{}, nil, &AccountBindingError{Code: "account_binding_invalid", Message: "account-binding file must contain exactly one JSON object", Err: err}
	}
	document, err = validateAccountBindingFile(document)
	if err != nil {
		return AccountBindingFile{}, nil, err
	}
	return document, info, nil
}

func (s *fileAccountBindingStore) UpsertAccountBinding(ctx context.Context, binding AccountBinding) error {
	normalized, err := NormalizeAccountBinding(binding)
	if err != nil {
		return err
	}
	return s.UpdateAccountBindings(ctx, func(document AccountBindingFile) (AccountBindingFile, error) {
		for index := range document.Bindings {
			if document.Bindings[index].AccountID == normalized.AccountID {
				document.Bindings[index] = normalized
				return document, nil
			}
		}
		document.Bindings = append(document.Bindings, normalized)
		return document, nil
	})
}

func (s *fileAccountBindingStore) UpdateAccountBindings(ctx context.Context, update AccountBindingUpdate) (result error) {
	if ctx == nil {
		return &AccountBindingError{Code: "account_binding_invalid", Message: "account-binding update requires a context"}
	}
	if update == nil {
		return &AccountBindingError{Code: "account_binding_invalid", Message: "account-binding update requires an update function"}
	}
	if err := ctx.Err(); err != nil {
		return accountBindingBusyError(err)
	}
	path, err := s.bindingPath(true)
	if err != nil {
		return err
	}
	wait := s.lockWait
	if wait == 0 {
		wait = accountBindingLockWait
	}
	lease, err := acquireAccountBindingLease(ctx, path, wait)
	if err != nil {
		return err
	}
	defer func() {
		result = finishAccountBindingUpdate(result, lease.release())
	}()
	// The update replaces the file; the next load must read it again even if
	// its identity looked unchanged.
	defer s.dropMemo()
	return updateAccountBindingsLocked(ctx, lease.draftLease, filepath.Base(path), update, s.publicationHook)
}

type accountBindingReleaseError struct{ *AccountBindingError }

func (*accountBindingReleaseError) BindingLockReleaseFailed() bool { return true }

func finishAccountBindingUpdate(result error, releaseErr error) error {
	if releaseErr == nil {
		return result
	}
	status := AccountBindingPublicationComplete
	if result != nil {
		status = accountBindingPublicationStatus(result)
	}
	return errors.Join(result, &accountBindingReleaseError{&AccountBindingError{
		Code: "account_binding_unavailable", Message: "warning: account-binding lock release failed", Err: releaseErr,
		publicationStatus: status,
	}})
}

func accountBindingPublicationStatus(err error) AccountBindingPublicationStatus {
	var status interface {
		BindingPublicationStatus() AccountBindingPublicationStatus
	}
	if errors.As(err, &status) {
		return status.BindingPublicationStatus()
	}
	return AccountBindingPublicationNone
}

func acquireAccountBindingLease(ctx context.Context, path string, wait time.Duration) (*accountBindingLease, error) {
	lockContext, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return acquireAccountBindingLeaseWithContext(lockContext, path)
}

type accountBindingLease struct {
	*draftLease
	bindingLock *os.File
	once        sync.Once
	releaseErr  error
}

func (l *accountBindingLease) release() error {
	l.once.Do(func() {
		l.releaseErr = errors.Join(syscall.Flock(int(l.bindingLock.Fd()), syscall.LOCK_UN), l.bindingLock.Close(), l.draftLease.release())
	})
	return l.releaseErr
}

func accountBindingLockName(name string) string {
	if name == "account-bindings.json" {
		return "account-bindings.lock"
	}
	digest := sha256.Sum256([]byte(name))
	return "account-bindings-" + hex.EncodeToString(digest[:]) + ".lock"
}

func acquireAccountBindingLeaseWithContext(ctx context.Context, path string) (*accountBindingLease, error) {
	lockReference, err := accountBindingLockReference(path)
	if err != nil {
		return nil, &AccountBindingError{Code: "account_binding_unavailable", Message: "resolve account-binding lock identity", Err: err}
	}
	// Always acquire legacy before new; retain both inodes for existing waiters.
	lease, err := acquireDraftLease(ctx, filepath.Dir(path), lockReference)
	if err != nil {
		return nil, accountBindingLeaseError(err)
	}
	lock, err := openAccountBindingLock(lease.storage, accountBindingLockName(filepath.Base(path)))
	if err != nil {
		return nil, accountBindingLeaseError(errors.Join(err, lease.release()))
	}
	if err := waitAccountBindingLock(ctx, lock); err != nil {
		return nil, accountBindingLeaseError(errors.Join(err, lock.Close(), lease.release()))
	}
	result := &accountBindingLease{draftLease: lease, bindingLock: lock}
	info, err := lock.Stat()
	if err == nil {
		err = errors.Join(verifyAccountBindingDirectory(lease.storage.rootName, lease.lock.directory), verifyAccountBindingFileIdentity(lease.storage, accountBindingLockName(filepath.Base(path)), info))
	}
	if err != nil {
		return nil, errors.Join(err, result.release())
	}
	return result, nil
}

func openAccountBindingLock(storage *draftStorage, name string) (*os.File, error) {
	var before os.FileInfo
	file, err := storage.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		before, err = storage.lstat(name)
		if err != nil || !before.Mode().IsRegular() {
			return nil, &AccountBindingError{Code: "account_binding_unsafe", Message: "account-binding lock is not a regular file", Err: err}
		}
		file, err = storage.root.OpenFile(name, os.O_RDWR, 0)
	}
	if err != nil {
		if file != nil {
			err = errors.Join(err, file.Close())
		}
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && before != nil && !os.SameFile(before, info) {
		err = &AccountBindingError{Code: "account_binding_changed", Message: "account-binding lock changed while opening"}
	}
	if err == nil {
		err = verifyAccountBindingFileIdentity(storage, name, info)
	}
	if err == nil {
		err = file.Chmod(0o600)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func waitAccountBindingLock(ctx context.Context, file *os.File) error {
	ticker := time.NewTicker(draftLockPoll)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			if err := ctx.Err(); err != nil {
				return errors.Join(err, syscall.Flock(int(file.Fd()), syscall.LOCK_UN))
			}
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func updateAccountBindingsLocked(
	ctx context.Context,
	lease *draftLease,
	name string,
	update AccountBindingUpdate,
	publicationHook func(accountBindingPublicationBoundary) error,
) error {
	directory := lease.storage.rootName
	if err := verifyAccountBindingDirectory(directory, lease.lock.directory); err != nil {
		return err
	}
	if err := lease.lock.directory.Chmod(0o700); err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "restrict account-binding directory", Err: err}
	}
	if err := verifyAccountBindingDirectory(directory, lease.lock.directory); err != nil {
		return err
	}
	if err := sweepAccountBindingTemporaries(ctx, lease.storage, name, lease.lock.directory); err != nil {
		return err
	}
	document, identity, err := loadAccountBindingsFromStorage(ctx, lease.storage, name)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return accountBindingBusyError(err)
	}
	document, err = update(document)
	if err != nil {
		return err
	}
	payload, err := marshalAccountBindingFile(document)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return accountBindingBusyError(err)
	}
	if err := verifyAccountBindingDirectory(directory, lease.lock.directory); err != nil {
		return err
	}
	return writeAccountBindings(lease.storage, name, identity, payload, directory, lease.lock.directory, publicationHook)
}

func marshalAccountBindingFile(document AccountBindingFile) ([]byte, error) {
	document, err := validateAccountBindingFile(document)
	if err != nil {
		return nil, err
	}
	payload, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, &AccountBindingError{Code: "account_binding_invalid", Message: "encode account-binding file", Err: err}
	}
	payload = append(payload, '\n')
	if len(payload) > maximumAccountBindingBytes {
		return nil, &AccountBindingError{Code: "account_binding_invalid", Message: "account-binding file exceeds 256 KiB"}
	}
	return payload, nil
}

func accountBindingTemporaryPrefix(name string) string {
	digest := sha256.Sum256([]byte(name))
	return ".account-bindings-" + hex.EncodeToString(digest[:]) + "-"
}

func accountBindingTemporaryEligible(info os.FileInfo, cutoff time.Time, owner uint32) bool {
	metadata, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode() == 0o600 &&
		info.ModTime().Before(cutoff) && metadata.Uid == owner && metadata.Nlink == 1
}

func sweepAccountBindingTemporaries(ctx context.Context, storage *draftStorage, name string, parent *os.File) error {
	entries, err := draftStorageReadDir(storage, ".")
	if err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "list account-binding temporaries", Err: err}
	}
	prefix := accountBindingTemporaryPrefix(name)
	cutoff := time.Now().Add(-accountBindingTemporaryAge)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return accountBindingBusyError(err)
		}
		temporary := entry.Name()
		if !strings.HasPrefix(temporary, prefix) || !strings.HasSuffix(temporary, ".tmp") || len(temporary) != len(prefix)+32+4 {
			continue
		}
		random := temporary[len(prefix) : len(temporary)-4]
		if strings.IndexFunc(random, func(value rune) bool { return (value < '0' || value > '9') && (value < 'a' || value > 'f') }) != -1 {
			continue
		}
		info, err := storage.lstat(temporary)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect account-binding temporary", Err: err}
		}
		if !accountBindingTemporaryEligible(info, cutoff, uint32(os.Geteuid())) {
			continue
		}
		if err := removeStaleAccountBindingTemporary(storage, temporary, info, cutoff, parent); err != nil {
			return err
		}
	}
	return nil
}

func removeStaleAccountBindingTemporary(storage *draftStorage, name string, expected os.FileInfo, cutoff time.Time, parent *os.File) error {
	if err := verifyAccountBindingDirectory(storage.rootName, parent); err != nil {
		return err
	}
	current, err := storage.lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "reinspect account-binding temporary", Err: err}
	}
	if !os.SameFile(expected, current) || expected.Size() != current.Size() || !expected.ModTime().Equal(current.ModTime()) {
		return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding temporary changed before cleanup"}
	}
	if !accountBindingTemporaryEligible(current, cutoff, uint32(os.Geteuid())) {
		return nil
	}
	return removeDraftStorageFile(storage, name, expected, "account-binding temporary")
}

func accountBindingLockReference(path string) (string, error) {
	// Reuse the descriptor-pinned draft lease with a stable reference per binding file.
	directory, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	identity := filepath.Join(directory, filepath.Base(path))
	digest := sha256.Sum256([]byte(identity))
	return "draft_" + hex.EncodeToString(digest[:12]), nil
}

func accountBindingBusyError(err error) error {
	return &AccountBindingError{
		Code: "account_binding_busy", Message: "account-binding update could not acquire its lock before cancellation or timeout", Err: err,
	}
}

func accountBindingLeaseError(err error) error {
	if _, ok := errors.AsType[*AccountBindingError](err); ok {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return accountBindingBusyError(err)
	}
	if operation, ok := errors.AsType[*OperationError](err); ok {
		switch operation.Code {
		case "draft_busy":
			return accountBindingBusyError(err)
		case "draft_lock_unsafe":
			return &AccountBindingError{Code: "account_binding_unsafe", Message: "account-binding lock path is unsafe", Err: err}
		case "draft_lock_changed":
			return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding lock identity changed", Err: err}
		}
	}
	return &AccountBindingError{Code: "account_binding_unavailable", Message: "acquire account-binding lock", Err: err}
}

func verifyAccountBindingDirectory(path string, pinned *os.File) error {
	pinnedInfo, err := pinned.Stat()
	if err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect pinned account-binding directory", Err: err}
	}
	currentInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding directory identity changed", Err: err}
		}
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect account-binding directory identity", Err: err}
	}
	if !currentInfo.IsDir() || currentInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(pinnedInfo, currentInfo) {
		return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding directory identity changed", Err: err}
	}
	return nil
}

func writeAccountBindings(
	storage *draftStorage,
	name string,
	expected os.FileInfo,
	payload []byte,
	parentPath string,
	pinnedParent *os.File,
	publicationHook func(accountBindingPublicationBoundary) error,
) error {
	if err := verifyAccountBindingFileIdentity(storage, name, expected); err != nil {
		return err
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "create account-binding temporary name", Err: err}
	}
	temporary := accountBindingTemporaryPrefix(name) + hex.EncodeToString(random[:]) + ".tmp"
	temporaryInfo, err := writePrivateTemporaryFile(storage, temporary, payload)
	if err != nil {
		return &AccountBindingError{Code: "account_binding_unavailable", Message: "write account-binding file", Err: err}
	}
	if err := verifyAccountBindingDirectory(parentPath, pinnedParent); err != nil {
		return errors.Join(err, removeDraftStorageFile(storage, temporary, temporaryInfo, ""))
	}
	if err := verifyAccountBindingFileIdentity(storage, name, expected); err != nil {
		return errors.Join(err, removeDraftStorageFile(storage, temporary, temporaryInfo, ""))
	}
	if err := runAccountBindingPublicationHook(publicationHook, accountBindingBeforeRename); err != nil {
		return &AccountBindingError{
			Code: "account_binding_unavailable", Message: "publish account-binding file",
			Err: errors.Join(err, removeDraftStorageFile(storage, temporary, temporaryInfo, "")),
		}
	}
	if err := storage.apply(draftStorageRename, temporary, name, 0); err != nil {
		return &AccountBindingError{
			Code: "account_binding_unavailable", Message: "publish account-binding file",
			Err: errors.Join(err, removeDraftStorageFile(storage, temporary, temporaryInfo, "")),
		}
	}
	if err := runAccountBindingPublicationHook(publicationHook, accountBindingAfterRename); err != nil {
		return &AccountBindingError{
			Code: "account_binding_unavailable", Message: "sync account-binding directory", Err: err,
			publicationStatus: AccountBindingPublicationUnknown,
		}
	}
	if err := syncDraftStorageDirectory(storage); err != nil {
		return &AccountBindingError{
			Code: "account_binding_unavailable", Message: "sync account-binding directory", Err: err,
			publicationStatus: AccountBindingPublicationUnknown,
		}
	}
	if err := errors.Join(verifyAccountBindingDirectory(parentPath, pinnedParent), verifyAccountBindingFileIdentity(storage, name, temporaryInfo)); err != nil {
		return &AccountBindingError{
			Code: "account_binding_changed", Message: "verify published account-binding identity", Err: err,
			publicationStatus: AccountBindingPublicationUnknown,
		}
	}
	return nil
}

func runAccountBindingPublicationHook(
	hook func(accountBindingPublicationBoundary) error,
	boundary accountBindingPublicationBoundary,
) error {
	if hook == nil {
		return nil
	}
	return hook(boundary)
}

func verifyAccountBindingFileIdentity(storage *draftStorage, name string, expected os.FileInfo) error {
	current, err := storage.lstat(name)
	if expected == nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return &AccountBindingError{Code: "account_binding_unavailable", Message: "inspect account-binding file before publication", Err: err}
		}
		return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding file appeared during update"}
	}
	if err != nil || !current.Mode().IsRegular() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(expected, current) {
		return &AccountBindingError{Code: "account_binding_changed", Message: "account-binding file identity changed", Err: err}
	}
	return nil
}
