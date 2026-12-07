// Package credentials binds private Linux credentials to configured mail endpoints.
package credentials

import (
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
)

const (
	recordVersion    = 1
	maxRecordBytes   = 64 << 10
	maxRevision      = 1<<53 - 1
	maxPasswordBytes = 4096
)

var (
	ErrServiceUnavailable = errors.New("secret service is unavailable in this Linux session")
	ErrLocked             = errors.New("credential collection is locked")
	ErrNotFound           = errors.New("credential slot does not exist")
	ErrAmbiguous          = errors.New("credential slot is ambiguous")
	ErrConflict           = errors.New("credential revision conflict")
	ErrBinding            = errors.New("credential does not match the configured mail account and endpoint")
	ErrInvalidRecord      = errors.New("credential has an invalid format")
	ErrOffline            = errors.New("offline invocations do not read account credentials")
)

type Protocol string

const (
	IMAP Protocol = "imap"
	SMTP Protocol = "smtp"
)

type endpointBinding struct {
	Protocol Protocol          `json:"protocol"`
	Endpoint accounts.Endpoint `json:"endpoint"`
}

// Slot is derived from an account configuration. It contains no secret values.
type Slot struct {
	accountID       string
	id              string
	method          accounts.AuthMethod
	endpoints       []endpointBinding
	vaultIdentityID string
}

func SlotFor(account accounts.Account, protocol Protocol) (Slot, error) {
	account, err := accounts.Normalize(account)
	if err != nil {
		return Slot{}, err
	}
	var target *accounts.Endpoint
	switch protocol {
	case IMAP:
		target = account.IMAP
	case SMTP:
		target = account.SMTP
	}
	if !account.Enabled || target == nil {
		return Slot{}, ErrBinding
	}
	slot := Slot{accountID: account.ID, id: target.CredentialID, method: target.AuthMethod}
	if account.Vault != nil {
		slot.vaultIdentityID = account.Vault.IdentityID
	}
	if account.IMAP != nil && account.IMAP.CredentialID == slot.id {
		slot.endpoints = append(slot.endpoints, endpointBinding{Protocol: IMAP, Endpoint: *account.IMAP})
	}
	if account.SMTP != nil && account.SMTP.CredentialID == slot.id {
		slot.endpoints = append(slot.endpoints, endpointBinding{Protocol: SMTP, Endpoint: *account.SMTP})
	}
	return slot, nil
}

type OAuthGrant struct {
	Provider     string            `json:"provider"`
	ClientID     string            `json:"client_id"`
	Issuer       string            `json:"issuer,omitempty"`
	RefreshToken string            `json:"refresh_token"`
	Scopes       []string          `json:"scopes"`
	RefreshState oauthRefreshState `json:"refresh_state,omitempty"`
	// Access is the access token of the last successful refresh. Later
	// invocations reuse it until shortly before it expires; any refresh,
	// authorization or rejection replaces or drops it.
	Access *OAuthStoredAccess `json:"access,omitempty"`
}

// OAuthStoredAccess is a provider access token with its expiry and the
// scopes the provider issued it for.
type OAuthStoredAccess struct {
	Token  string    `json:"token"`
	Expiry time.Time `json:"expiry"`
	Scopes []string  `json:"scopes"`
	// ProfileRevision is the account profile revision the token was issued
	// under; a changed profile refreshes instead of reusing it.
	ProfileRevision uint64 `json:"profile_revision"`
}

type oauthRefreshState string

const (
	oauthRefreshReady   oauthRefreshState = ""
	oauthRefreshPending oauthRefreshState = "pending"
	oauthRefreshInvalid oauthRefreshState = "invalid"
)

type Value struct {
	Password string      `json:"password,omitempty"`
	OAuth    *OAuthGrant `json:"oauth,omitempty"`
}

type Record struct {
	Revision uint64
	Value    Value
}

type diskRecord struct {
	Version    int                 `json:"version"`
	AccountID  string              `json:"account_id"`
	ID         string              `json:"id"`
	Method     accounts.AuthMethod `json:"method"`
	Endpoints  []endpointBinding   `json:"endpoints"`
	Revision   uint64              `json:"revision"`
	Credential Value               `json:"credential"`
}

type Store interface {
	Read(ctx context.Context, slot Slot, interactive bool) (Record, error)
	Replace(ctx context.Context, slot Slot, expectedRevision uint64, value Value, interactive bool) (Record, error)
	Delete(ctx context.Context, slot Slot, expectedRevision uint64, interactive bool) error
}

func Resolve(ctx context.Context, backend Store, account accounts.Account, protocol Protocol, offline, interactive bool) (Record, error) {
	if offline {
		return Record{}, ErrOffline
	}
	if backend == nil {
		return Record{}, ErrServiceUnavailable
	}
	slot, err := SlotFor(account, protocol)
	if err != nil {
		return Record{}, err
	}
	return backend.Read(ctx, slot, interactive)
}

// ChooseBackend probes only on first auto selection or an explicit switch to
// Secret Service. A saved auto selection survives logout or an absent bus.
func ChooseBackend(ctx context.Context, saved accounts.CredentialBackend, requested string, probe func(context.Context) error) (accounts.CredentialBackend, error) {
	if probe == nil {
		probe = func(context.Context) error { return ErrServiceUnavailable }
	}
	if requested == "" || requested == "auto" {
		if saved != "" {
			return saved, nil
		}
		if err := probe(ctx); err != nil {
			if errors.Is(err, ErrServiceUnavailable) {
				return accounts.CredentialVault, nil
			}
			return "", err
		}
		return accounts.CredentialSecretService, nil
	}
	switch accounts.CredentialBackend(requested) {
	case accounts.CredentialVault:
		return accounts.CredentialVault, nil
	case accounts.CredentialSecretService:
		if err := probe(ctx); err != nil {
			return "", err
		}
		return accounts.CredentialSecretService, nil
	default:
		return "", errors.New("unknown credential storage selection")
	}
}

func encode(slot Slot, record Record) ([]byte, error) {
	if !validRecord(slot, record) {
		return nil, ErrInvalidRecord
	}
	payload, err := json.Marshal(diskRecord{
		Version: recordVersion, AccountID: slot.accountID, ID: slot.id, Method: slot.method,
		Endpoints: slot.endpoints, Revision: record.Revision, Credential: record.Value,
	})
	if err != nil || len(payload) > maxRecordBytes {
		return nil, ErrInvalidRecord
	}
	return payload, nil
}

func decode(slot Slot, payload []byte) (Record, error) {
	var wire diskRecord
	if len(payload) > maxRecordBytes || json.Unmarshal(payload, &wire, json.RejectUnknownMembers(true)) != nil || wire.Version != recordVersion {
		return Record{}, ErrInvalidRecord
	}
	if wire.AccountID != slot.accountID || wire.ID != slot.id || wire.Method != slot.method ||
		!slices.Equal(wire.Endpoints, slot.endpoints) {
		return Record{}, ErrBinding
	}
	record := Record{Revision: wire.Revision, Value: wire.Credential}
	if !validRecord(slot, record) {
		return Record{}, ErrInvalidRecord
	}
	return record, nil
}

func validRecord(slot Slot, record Record) bool {
	if len(slot.endpoints) == 0 || record.Revision == 0 || record.Revision > maxRevision {
		return false
	}
	value := record.Value
	switch slot.method {
	case accounts.AuthPassword:
		return value.OAuth == nil && len(value.Password) > 0 && len(value.Password) <= maxPasswordBytes &&
			!strings.ContainsRune(value.Password, 0)
	case accounts.AuthOAuth:
		return value.Password == "" && value.OAuth != nil && value.OAuth.Provider != "" &&
			value.OAuth.ClientID != "" && value.OAuth.RefreshToken != "" && len(value.OAuth.RefreshToken) <= 32<<10 &&
			(value.OAuth.RefreshState == oauthRefreshReady || value.OAuth.RefreshState == oauthRefreshPending || value.OAuth.RefreshState == oauthRefreshInvalid) &&
			validStoredAccess(value.OAuth)
	default:
		return false
	}
}

// validStoredAccess admits a stored access token only on a ready grant, with
// a bounded token and a known expiry.
func validStoredAccess(grant *OAuthGrant) bool {
	access := grant.Access
	if access == nil {
		return true
	}
	return grant.RefreshState == oauthRefreshReady && access.Token != "" && len(access.Token) <= 16<<10 &&
		!strings.ContainsAny(access.Token, "\x00\r\n") && !access.Expiry.IsZero()
}
