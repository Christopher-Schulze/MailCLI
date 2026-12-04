// Package accounts owns explicit Linux account configuration and credential references.
package accounts

import (
	"errors"
	"fmt"
	"net/mail"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"

	"mailcli/internal/mailref"
)

type TLSMode string

const (
	TLSImplicit TLSMode = "implicit_tls"
	TLSStart    TLSMode = "starttls"
)

type AuthMethod string

const (
	AuthPassword AuthMethod = "password"
	AuthOAuth    AuthMethod = "oauth2"
)

type CredentialBackend string

const (
	CredentialSecretService CredentialBackend = "secret-service"
	CredentialVault         CredentialBackend = "vault"
)

type Endpoint struct {
	Host         string     `json:"host"`
	Port         int        `json:"port"`
	TLSMode      TLSMode    `json:"tls_mode"`
	Username     string     `json:"username"`
	AuthMethod   AuthMethod `json:"auth_method"`
	CredentialID string     `json:"credential_id"`
}

type MailboxRoles struct {
	Sent    string `json:"sent"`
	Drafts  string `json:"drafts"`
	Trash   string `json:"trash"`
	Junk    string `json:"junk"`
	Archive string `json:"archive"`
}

type MailboxPolicy struct {
	Include               []string     `json:"include"`
	Exclude               []string     `json:"exclude"`
	Roles                 MailboxRoles `json:"roles"`
	MaximumStoredBytes    uint64       `json:"maximum_stored_bytes"`
	FreeSpaceReserveBytes *uint64      `json:"free_space_reserve_bytes,omitempty"`
}

type Account struct {
	CredentialBackend CredentialBackend `json:"credential_backend,omitempty"`
	Vault             *VaultSettings    `json:"vault,omitempty"`
	Readiness         *Readiness        `json:"readiness,omitempty"`
	ID                string            `json:"id"`
	Revision          uint64            `json:"revision"`
	Enabled           bool              `json:"enabled"`
	DisplayName       string            `json:"display_name"`
	SenderAliases     []string          `json:"sender_aliases"`
	PrimarySender     string            `json:"primary_sender"`
	IMAP              *Endpoint         `json:"imap,omitempty"`
	SMTP              *Endpoint         `json:"smtp,omitempty"`
	MailboxPolicy     MailboxPolicy     `json:"mailbox_policy"`

	CreatedRestoreEpoch string `json:"created_restore_epoch,omitempty"`

	CredentialRetirements []CredentialRetirement `json:"credential_retirements,omitempty"`
}

var (
	ErrInvalidProfile  = errors.New("invalid Linux account profile")
	ErrProfileConflict = errors.New("account profile revision conflict")
	ErrProfileNotFound = errors.New("account profile not found")
	ErrAmbiguousSender = errors.New("more than one Linux account owns the sender")
	ErrDifferentStore  = errors.New("account catalog belongs to a different mail store")
)

func invalid(message string) error {
	return fmt.Errorf("%w: %s", ErrInvalidProfile, message)
}

func validCredentialID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, character := range id {
		if character != '-' && character != '_' && (character < 'a' || character > 'z') &&
			(character < 'A' || character > 'Z') && (character < '0' || character > '9') {
			return false
		}
	}
	return true
}

func validText(value string, maximum int, required bool) bool {
	return (!required || strings.TrimSpace(value) != "") && len(value) <= maximum && utf8.ValidString(value) &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func Normalize(account Account) (Account, error) {
	if !mailref.ValidUUID(account.ID) || !validText(account.DisplayName, 256, true) {
		return Account{}, invalid("account requires a canonical UUID and bounded display name")
	}
	if account.CreatedRestoreEpoch != "" && !mailref.ValidUUID(account.CreatedRestoreEpoch) {
		return Account{}, invalid("the profile creation epoch is malformed")
	}
	switch account.CredentialBackend {
	case "", CredentialSecretService, CredentialVault:
	default:
		return Account{}, invalid("unsupported credential storage backend")
	}
	if err := validateVaultSettings(account.CredentialBackend, account.Vault); err != nil {
		return Account{}, err
	}
	aliases, err := normalizeAliases(account.SenderAliases, account.PrimarySender)
	if err != nil {
		return Account{}, err
	}
	account.SenderAliases = aliases
	primary := strings.ToLower(account.PrimarySender)
	for _, alias := range aliases {
		if strings.ToLower(alias) == primary {
			account.PrimarySender = alias
			break
		}
	}
	if account.IMAP == nil && account.SMTP == nil {
		return Account{}, invalid("account requires an IMAP or SMTP endpoint")
	}
	account.IMAP, err = normalizeEndpoint(account.IMAP)
	if err != nil {
		return Account{}, err
	}
	account.SMTP, err = normalizeEndpoint(account.SMTP)
	if err != nil {
		return Account{}, err
	}
	if account.IMAP != nil && account.SMTP != nil && account.IMAP.CredentialID == account.SMTP.CredentialID &&
		account.IMAP.AuthMethod != account.SMTP.AuthMethod {
		return Account{}, invalid("a shared credential identity requires the same authentication method")
	}
	if err := validateReadiness(account); err != nil {
		return Account{}, err
	}
	if account.MailboxPolicy.MaximumStoredBytes > maximumJSONInteger ||
		(account.MailboxPolicy.FreeSpaceReserveBytes != nil && *account.MailboxPolicy.FreeSpaceReserveBytes > maximumJSONInteger) {
		return Account{}, invalid("mailbox space policy exceeds its supported byte range")
	}
	if err := validateMailboxPolicy(account.MailboxPolicy); err != nil {
		return Account{}, err
	}
	return account, nil
}

func normalizeAliases(aliases []string, primary string) ([]string, error) {
	if len(aliases) == 0 || len(aliases) > 64 {
		return nil, invalid("account requires 1 to 64 sender aliases")
	}
	seen := make(map[string]bool, len(aliases))
	result := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		parsed, err := mail.ParseAddress(alias)
		if err != nil || parsed.Name != "" || parsed.Address != alias || !validText(alias, 320, true) {
			return nil, invalid("sender aliases must be plain email addresses")
		}
		key := strings.ToLower(alias)
		if seen[key] {
			return nil, invalid("sender aliases must be unique")
		}
		seen[key] = true
		result = append(result, alias)
	}
	if !seen[strings.ToLower(primary)] || !validText(primary, 320, true) {
		return nil, invalid("primary sender must be an explicit sender alias")
	}
	return result, nil
}

func normalizeEndpoint(value *Endpoint) (*Endpoint, error) {
	if value == nil {
		return nil, nil
	}
	endpoint := *value
	if endpoint.Port < 1 || endpoint.Port > 65535 || (endpoint.TLSMode != TLSImplicit && endpoint.TLSMode != TLSStart) {
		return nil, invalid("endpoint requires a valid port and verified TLS mode")
	}
	if !validText(endpoint.Username, 1024, true) || !validCredentialID(endpoint.CredentialID) ||
		(endpoint.AuthMethod != AuthPassword && endpoint.AuthMethod != AuthOAuth) {
		return nil, invalid("endpoint requires an auth identity, method and credential ID")
	}
	host, err := NormalizeEndpointHost(endpoint.Host)
	if err != nil {
		return nil, err
	}
	endpoint.Host = host
	return &endpoint, nil
}

// NormalizeEndpointHost canonicalizes an explicit Linux mail endpoint host.
func NormalizeEndpointHost(host string) (string, error) {
	if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
		return ip.String(), nil
	}
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil || !validHostname(ascii) {
		return "", invalid("endpoint host must be a hostname or IP address without a port or URL")
	}
	return strings.ToLower(ascii), nil
}

func validHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, character := range label {
			if character != '-' && (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') &&
				(character < '0' || character > '9') {
				return false
			}
		}
	}
	return true
}

func validateMailboxPolicy(policy MailboxPolicy) error {
	seen := make(map[string]bool)
	for _, names := range [][]string{policy.Include, policy.Exclude} {
		if len(names) > 10000 {
			return invalid("mailbox selection exceeds its bound")
		}
		for _, name := range names {
			if !validText(name, 4096, true) || seen[name] {
				return invalid("mailbox selections must be valid, unique and disjoint")
			}
			seen[name] = true
		}
	}
	seen = make(map[string]bool)
	for _, name := range []string{policy.Roles.Sent, policy.Roles.Drafts, policy.Roles.Trash, policy.Roles.Junk, policy.Roles.Archive} {
		if name == "" {
			continue
		}
		if !validText(name, 4096, true) || seen[name] {
			return invalid("mailbox role overrides must be valid and distinct")
		}
		seen[name] = true
	}
	return nil
}
