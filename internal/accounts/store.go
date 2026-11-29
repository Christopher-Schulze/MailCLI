package accounts

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"mailcli/internal/mailref"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const (
	catalogFilename      = "accounts.json"
	catalogVersion       = 1
	maximumDocumentBytes = 1 << 20
	maximumAccounts      = 128
	maximumJSONInteger   = 1<<53 - 1
)

type Catalog struct {
	SchemaVersion int       `json:"schema_version"`
	Revision      uint64    `json:"revision"`
	StoreID       string    `json:"store_id"`
	Accounts      []Account `json:"accounts"`
}

type Store struct {
	paths statepaths.Paths
}

func NewStore(paths statepaths.Paths) *Store {
	return &Store{paths: paths}
}

// Load opens only existing state. A new installation has an empty catalog.
func (s *Store) Load(ctx context.Context) (Catalog, error) {
	payload, err := privatefile.Read(ctx, s.paths.Config, catalogFilename, maximumDocumentBytes)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return emptyCatalog(), nil
	}
	if err != nil {
		return Catalog{}, fmt.Errorf("read Linux account catalog: %w", err)
	}
	return s.readBoundCatalog(ctx, payload)
}

// WithProfileRevision serializes an operation that changes an account's
// identity protection while its catalog binding stays unchanged.
func (s *Store) WithProfileRevision(ctx context.Context, id string, expectedRevision uint64, operation func() error) error {
	if operation == nil {
		return invalid("vault protection change requires an operation")
	}
	return privatefile.WithLock(ctx, s.paths.Config, catalogFilename, func() error {
		catalog, err := s.Load(ctx)
		if err != nil {
			return err
		}
		profile, err := catalog.Find(id)
		if err != nil {
			return err
		}
		if profile.Revision != expectedRevision {
			return ErrProfileConflict
		}
		return operation()
	})
}

// Upsert creates a profile at expected revision zero or replaces the profile
// at exactly the expected revision. Profile identity is supplied by the caller.
func (s *Store) Upsert(ctx context.Context, input Account, expectedRevision uint64) (Account, error) {
	return s.upsert(ctx, input, expectedRevision, nil)
}

func (s *Store) UpsertWithRetirement(ctx context.Context, input Account, expectedRevision uint64, retirement *CredentialRetirement) (Account, error) {
	return s.upsert(ctx, input, expectedRevision, retirement)
}

func (s *Store) upsert(ctx context.Context, input Account, expectedRevision uint64, retirement *CredentialRetirement) (Account, error) {
	if input.Revision != 0 && input.Revision != expectedRevision {
		return Account{}, ErrProfileConflict
	}
	account, err := Normalize(input)
	if err != nil {
		return Account{}, err
	}
	err = s.update(ctx, func(catalog *Catalog) error {
		index := slices.IndexFunc(catalog.Accounts, func(item Account) bool { return item.ID == account.ID })
		if index < 0 {
			if expectedRevision != 0 || retirement != nil {
				return ErrProfileConflict
			}
			epoch, err := s.paths.RestoreEpoch(ctx)
			if err != nil {
				return err
			}
			account.Revision = 1
			account.CreatedRestoreEpoch = epoch
			account.CredentialRetirements = nil
			catalog.Accounts = append(catalog.Accounts, account)
			return nil
		}
		if current := catalog.Accounts[index].Revision; current != expectedRevision || current >= maximumJSONInteger {
			return ErrProfileConflict
		}
		account.Revision = expectedRevision + 1
		account.CreatedRestoreEpoch = catalog.Accounts[index].CreatedRestoreEpoch
		account.CredentialRetirements = catalog.Accounts[index].CredentialRetirements
		if retirement != nil {
			if retirement.Revision != expectedRevision {
				return ErrProfileConflict
			}
			account.CredentialRetirements = append(account.CredentialRetirements, *retirement)
		}
		catalog.Accounts[index] = account
		return nil
	})
	if err != nil {
		return Account{}, err
	}
	return account, nil
}

// CompleteRetirement removes only the specified cleanup record. There is no
// binding change, so the saved account revision remains stable.
func (s *Store) CompleteRetirement(ctx context.Context, id string, expectedRevision, retiredRevision uint64) error {
	return s.update(ctx, func(catalog *Catalog) error {
		for index, account := range catalog.Accounts {
			if account.ID != id {
				continue
			}
			if account.Revision != expectedRevision {
				return ErrProfileConflict
			}
			account.CredentialRetirements = slices.DeleteFunc(account.CredentialRetirements, func(retirement CredentialRetirement) bool {
				return retirement.Revision == retiredRevision
			})
			catalog.Accounts[index] = account
			return nil
		}
		return ErrProfileNotFound
	})
}

// Remove updates configuration only. The caller owns any later credential or
// mailbox policy changes. The identity and mail data remain on disk.
func (s *Store) Remove(ctx context.Context, id string, expectedRevision uint64) error {
	if !mailref.ValidUUID(id) || expectedRevision == 0 {
		return invalid("remove requires an exact account identity and revision")
	}
	return s.update(ctx, func(catalog *Catalog) error {
		index := slices.IndexFunc(catalog.Accounts, func(item Account) bool { return item.ID == id })
		if index < 0 {
			return ErrProfileNotFound
		}
		if catalog.Accounts[index].Revision != expectedRevision {
			return ErrProfileConflict
		}
		catalog.Accounts = slices.Delete(catalog.Accounts, index, index+1)
		return nil
	})
}

// ResolveSender requires a unique enabled submission profile. An explicit ID
// narrows lookup before alias resolution, including aliases shared by profiles.
func (c Catalog) ResolveSender(address, accountID string) (Account, error) {
	var match Account
	sender := strings.ToLower(address)
	for _, account := range c.Accounts {
		if !account.Enabled || account.SMTP == nil || (accountID != "" && account.ID != accountID) {
			continue
		}
		if !slices.ContainsFunc(account.SenderAliases, func(alias string) bool { return strings.ToLower(alias) == sender }) {
			continue
		}
		if match.ID != "" {
			return Account{}, ErrAmbiguousSender
		}
		match = account
	}
	if match.ID == "" {
		return Account{}, ErrProfileNotFound
	}
	return match, nil
}

func (c Catalog) Find(id string) (Account, error) {
	for _, account := range c.Accounts {
		if account.ID == id {
			return account, nil
		}
	}
	return Account{}, ErrProfileNotFound
}

func emptyCatalog() Catalog {
	return Catalog{SchemaVersion: catalogVersion, Accounts: []Account{}}
}

func (s *Store) readBoundCatalog(ctx context.Context, payload []byte) (Catalog, error) {
	var catalog Catalog
	if err := json.Unmarshal(payload, &catalog, json.RejectUnknownMembers(true)); err != nil {
		return Catalog{}, invalid("accounts must be one strict versioned JSON document")
	}
	if err := validateCatalog(&catalog); err != nil {
		return Catalog{}, err
	}
	id, err := s.paths.ReadStoreID(ctx)
	if err != nil {
		return Catalog{}, errors.Join(ErrDifferentStore, err)
	}
	if catalog.StoreID != id {
		return Catalog{}, ErrDifferentStore
	}
	return catalog, nil
}

func validateCatalog(catalog *Catalog) error {
	if catalog.SchemaVersion != catalogVersion || catalog.Revision == 0 || catalog.Revision > maximumJSONInteger ||
		!mailref.ValidUUID(catalog.StoreID) || catalog.Accounts == nil || len(catalog.Accounts) > maximumAccounts {
		return invalid("unsupported account catalog version, revision, store identity or account count")
	}
	ids := make(map[string]bool, len(catalog.Accounts))
	creds := make(map[string]string, len(catalog.Accounts))
	for index, input := range catalog.Accounts {
		if ids[input.ID] || input.Revision == 0 || input.Revision > catalog.Revision {
			return invalid("account identities must be distinct and have a valid revision")
		}
		account, err := Normalize(input)
		if err != nil {
			return err
		}
		if err := validateCredentialRetirements(account); err != nil {
			return err
		}
		for _, leg := range []*Endpoint{account.IMAP, account.SMTP} {
			if leg == nil {
				continue
			}
			if owner := creds[leg.CredentialID]; owner != "" && owner != account.ID {
				return invalid("a credential reference cannot belong to two account identities")
			}
			creds[leg.CredentialID] = account.ID
		}
		ids[account.ID] = true
		catalog.Accounts[index] = account
	}
	return nil
}

func (s *Store) update(ctx context.Context, apply func(*Catalog) error) error {
	return privatefile.Update(ctx, s.paths.Config, catalogFilename, maximumDocumentBytes, func(payload []byte) ([]byte, error) {
		catalog := emptyCatalog()
		if payload != nil {
			current, err := s.readBoundCatalog(ctx, payload)
			if err != nil {
				return nil, err
			}
			catalog = current
		}
		if catalog.Revision >= maximumJSONInteger {
			return nil, ErrProfileConflict
		}
		if err := apply(&catalog); err != nil {
			return nil, err
		}
		if catalog.StoreID == "" {
			id, err := s.paths.EnsureStoreID(ctx)
			if err != nil {
				return nil, err
			}
			catalog.StoreID = id
		}
		catalog.Revision++
		if err := validateCatalog(&catalog); err != nil {
			return nil, err
		}
		return json.Marshal(&catalog)
	})
}
