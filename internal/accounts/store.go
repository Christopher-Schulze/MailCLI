package accounts

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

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

// AccountLimitError reports a catalog that already holds the maximum number
// of profiles. Disabled profiles count toward the limit.
type AccountLimitError struct {
	Maximum  int
	Disabled int
}

func (e *AccountLimitError) Error() string {
	return fmt.Sprintf("the account catalog already holds the maximum of %d profiles, %d of them disabled; disabled profiles count toward the limit", e.Maximum, e.Disabled)
}

// CheckNewAccountCapacity reports whether one more profile fits the catalog.
func (c Catalog) CheckNewAccountCapacity() error {
	if len(c.Accounts) < maximumAccounts {
		return nil
	}
	disabled := 0
	for _, account := range c.Accounts {
		if !account.Enabled {
			disabled++
		}
	}
	return &AccountLimitError{Maximum: maximumAccounts, Disabled: disabled}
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

// CatalogSnapshot lets concurrent readers share one decoded and validated
// catalog while the document bytes stay the same. The zero value is ready.
type CatalogSnapshot struct {
	mu      sync.Mutex
	payload []byte
	catalog Catalog
	decodes int
}

// DecodeCount reports how many catalog documents this snapshot decoded and
// validated.
func (snapshot *CatalogSnapshot) DecodeCount() int {
	snapshot.mu.Lock()
	defer snapshot.mu.Unlock()
	return snapshot.decodes
}

// LoadShared reads the catalog document on every call and decodes and
// validates it only when its bytes differ from the snapshot's. The store
// binding is checked on every call. Callers must not modify the accounts.
func (s *Store) LoadShared(ctx context.Context, snapshot *CatalogSnapshot) (Catalog, error) {
	payload, err := privatefile.Read(ctx, s.paths.Config, catalogFilename, maximumDocumentBytes)
	if errors.Is(err, os.ErrNotExist) && !errors.Is(err, privatefile.ErrChanged) {
		return emptyCatalog(), nil
	}
	if err != nil {
		return Catalog{}, fmt.Errorf("read Linux account catalog: %w", err)
	}
	snapshot.mu.Lock()
	catalog, cached := snapshot.catalog, snapshot.payload != nil && bytes.Equal(snapshot.payload, payload)
	snapshot.mu.Unlock()
	if cached {
		if err := s.requireBoundStore(ctx, catalog); err != nil {
			return Catalog{}, err
		}
		catalog.Accounts = slices.Clone(catalog.Accounts)
		return catalog, nil
	}
	catalog, err = s.readBoundCatalog(ctx, payload)
	if err != nil {
		return Catalog{}, err
	}
	snapshot.mu.Lock()
	snapshot.payload, snapshot.catalog = payload, catalog
	snapshot.decodes++
	snapshot.mu.Unlock()
	catalog.Accounts = slices.Clone(catalog.Accounts)
	return catalog, nil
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
			if err := catalog.CheckNewAccountCapacity(); err != nil {
				return err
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
	if err := s.requireBoundStore(ctx, catalog); err != nil {
		return Catalog{}, err
	}
	return catalog, nil
}

func (s *Store) requireBoundStore(ctx context.Context, catalog Catalog) error {
	id, err := s.paths.ReadStoreID(ctx)
	if err != nil {
		return errors.Join(ErrDifferentStore, err)
	}
	if catalog.StoreID != id {
		return ErrDifferentStore
	}
	return nil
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
