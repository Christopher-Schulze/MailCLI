package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

type linuxCredentialWrite struct {
	slot     credentials.Slot
	value    credentials.Value
	copyFrom credentials.Protocol
}

// linuxSetupAfterCredentialWrite runs after each recorded credential write;
// tests set it to end the process between the slot writes and the profile
// commit.
var linuxSetupAfterCredentialWrite func()

// publishLinuxAccount first recovers the slots of dead earlier attempts for
// the account, then publishes under a receipt that names every slot this
// attempt writes until the profile commits or the slots are deleted again.
func publishLinuxAccount(ctx context.Context, paths statepaths.Paths, before, profile accounts.Account,
	previous, backend credentials.Store, planned []linuxCredentialWrite, interactive bool) (accounts.Account, error) {
	if err := recoverLinuxSetupReceipts(ctx, paths, profile, backend, interactive); err != nil {
		return accounts.Account{}, fmt.Errorf("recover an interrupted account setup: %w", err)
	}
	if backend == nil || len(planned) == 0 {
		return publishLinuxAccountJournaled(ctx, paths, before, profile, previous, backend, planned, interactive, nil)
	}
	journal, err := newLinuxSetupJournal(paths, profile)
	if err != nil {
		return accounts.Account{}, err
	}
	var saved accounts.Account
	entered := false
	err = privatefile.WithLockWait(ctx, journal.directory, journal.ownerName(), linuxSetupPublishWait, func() error {
		entered = true
		// An attempt that died after the recovery above left its receipt
		// under this name; recover it before this attempt replaces it.
		if err := recoverLinuxSetupReceipt(ctx, paths, journal.directory, journal.name, profile, backend, interactive); err != nil {
			return fmt.Errorf("recover an interrupted account setup: %w", err)
		}
		var publishErr error
		saved, publishErr = publishLinuxAccountJournaled(ctx, paths, before, profile, previous, backend, planned, interactive, journal)
		return publishErr
	})
	if !entered && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return accounts.Account{}, &commandError{code: "account_configuration_failed",
			message: "another change of this account is still being published; retry after it ends", cause: err}
	}
	return saved, err
}

func publishLinuxAccountJournaled(ctx context.Context, paths statepaths.Paths, before, profile accounts.Account,
	previous, backend credentials.Store, planned []linuxCredentialWrite, interactive bool,
	journal *linuxSetupJournal) (saved accounts.Account, resultErr error) {
	profiles := accounts.NewStore(paths)
	retirement := linuxCredentialRetirement(before, profile)
	type writtenCredential struct {
		slot     credentials.Slot
		revision uint64
	}
	written := make([]writtenCredential, 0, len(planned))
	vault, versionedVault := backend.(*credentials.Vault)
	stagedIdentity := false
	defer func() {
		if errorCode(resultErr) == "account_publication_unknown" {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if resultErr == nil || saved.ID != "" {
			// A committed profile is the result even if its receipt stays:
			// the next publication's recovery finds every slot referenced
			// and removes the receipt.
			if journal != nil {
				if err := journal.remove(cleanup); err != nil && saved.ID == "" {
					resultErr = errors.Join(resultErr, err)
				}
			}
			return
		}
		var uncertain *privatefile.PublicationError
		canRetireIdentity := !errors.As(resultErr, &uncertain)
		deleted := true
		for _, entry := range written {
			if err := backend.Delete(cleanup, entry.slot, entry.revision, false); err != nil && !errors.Is(err, credentials.ErrNotFound) {
				canRetireIdentity, deleted = false, false
				resultErr = errors.Join(resultErr, err)
			}
		}
		if stagedIdentity && canRetireIdentity {
			resultErr = errors.Join(resultErr, vault.RetireIdentity(cleanup))
		}
		if journal != nil && deleted {
			resultErr = errors.Join(resultErr, journal.remove(cleanup))
		}
	}()
	publish := func() error {
		if journal != nil {
			if err := journal.save(ctx); err != nil {
				return err
			}
		}
		if versionedVault {
			var err error
			stagedIdentity, err = vault.PublishPreparedIdentity(ctx)
			if err != nil {
				return err
			}
		}
		for _, entry := range planned {
			value := entry.value
			var created credentials.Record
			var err error
			receiptIndex := -1
			if journal != nil {
				if receiptIndex, err = journal.plan(ctx, entry.slot); err != nil {
					return err
				}
			}
			if entry.copyFrom != "" {
				source, err := credentials.SlotFor(before, entry.copyFrom)
				if err != nil {
					return err
				}
				record, err := previous.Read(ctx, source, interactive)
				if err != nil {
					return err
				}
				value = record.Value
				if versionedVault {
					created, err = vault.CopyBoundRecord(ctx, entry.slot, source, record)
					if err != nil {
						return err
					}
				}
			}
			if created.Revision == 0 {
				created, err = backend.Replace(ctx, entry.slot, 0, value, interactive)
				if err != nil {
					return err
				}
			}
			written = append(written, writtenCredential{slot: entry.slot, revision: created.Revision})
			if journal != nil {
				if err := journal.record(ctx, receiptIndex, created.Revision); err != nil {
					return err
				}
			}
			if linuxSetupAfterCredentialWrite != nil {
				linuxSetupAfterCredentialWrite()
			}
			observed, err := backend.Read(ctx, entry.slot, interactive)
			if err != nil {
				return err
			}
			if created.Revision == 0 || observed.Revision != created.Revision || !reflect.DeepEqual(observed.Value, value) {
				return credentials.ErrInvalidRecord
			}
		}
		var err error
		saved, err = profiles.UpsertWithRetirement(ctx, profile, before.Revision, retirement)
		var uncertain *privatefile.PublicationError
		if errors.As(err, &uncertain) {
			return &commandError{code: "account_publication_unknown", message: "account publication requires inspection; run accounts list before retrying", cause: err}
		}
		return err
	}
	type oauthCopy struct {
		id   string
		slot credentials.Slot
	}
	var copies []oauthCopy
	for _, entry := range planned {
		var endpoint *accounts.Endpoint
		switch entry.copyFrom {
		case credentials.IMAP:
			endpoint = before.IMAP
		case credentials.SMTP:
			endpoint = before.SMTP
		}
		if endpoint == nil || endpoint.AuthMethod != accounts.AuthOAuth ||
			slices.ContainsFunc(copies, func(copy oauthCopy) bool { return copy.id == endpoint.CredentialID }) {
			continue
		}
		slot, err := credentials.SlotFor(before, entry.copyFrom)
		if err != nil {
			return accounts.Account{}, err
		}
		copies = append(copies, oauthCopy{id: endpoint.CredentialID, slot: slot})
	}
	slices.SortFunc(copies, func(left, right oauthCopy) int { return strings.Compare(left.id, right.id) })
	for _, copy := range slices.Backward(copies) {
		next := publish
		publish = func() error { return credentials.WithOAuthSlotLock(ctx, paths, copy.slot, next) }
	}
	resultErr = publish()
	return saved, resultErr
}

func linuxCredentialRetirement(before, after accounts.Account) *accounts.CredentialRetirement {
	if !before.Enabled || before.CredentialBackend == "" {
		return nil
	}
	retirement := accounts.CredentialRetirement{Revision: before.Revision, Backend: before.CredentialBackend, Vault: before.Vault}
	var retained []*accounts.Endpoint
	if after.Enabled && sameLinuxCredentialBackend(before, after) {
		retained = []*accounts.Endpoint{after.IMAP, after.SMTP}
	}
	for _, leg := range []struct {
		old *accounts.Endpoint
		out **accounts.Endpoint
	}{{before.IMAP, &retirement.IMAP}, {before.SMTP, &retirement.SMTP}} {
		if leg.old != nil && !slices.ContainsFunc(retained, func(endpoint *accounts.Endpoint) bool {
			return endpoint != nil && endpoint.CredentialID == leg.old.CredentialID
		}) {
			*leg.out = leg.old
		}
	}
	if retirement.IMAP == nil && retirement.SMTP == nil {
		return nil
	}
	return &retirement
}

func completeLinuxRetirement(ctx context.Context, paths statepaths.Paths, profile *accounts.Account,
	revision uint64, backend credentials.Store, interactive bool) error {
	index := linuxRetirementIndex(*profile, revision)
	if index < 0 {
		return nil
	}
	retirement := profile.CredentialRetirements[index]
	profiles := accounts.NewStore(paths)
	if retirement.Vault == nil || retirement.Vault.IdentityID == "" {
		return finishLinuxRetirement(ctx, paths, profiles, profile, index, backend, interactive)
	}
	return privatefile.WithLock(ctx, filepath.Join(paths.State, "credential-retirement"), profile.ID, func() error {
		catalog, err := profiles.Load(ctx)
		if err != nil {
			return err
		}
		current, err := catalog.Find(profile.ID)
		if err != nil {
			return err
		}
		if current.Revision != profile.Revision {
			return accounts.ErrProfileConflict
		}
		profile.CredentialRetirements = current.CredentialRetirements
		index := linuxRetirementIndex(*profile, revision)
		if index < 0 {
			return nil
		}
		return finishLinuxRetirement(ctx, paths, profiles, profile, index, backend, interactive)
	})
}

func linuxRetirementIndex(profile accounts.Account, revision uint64) int {
	return slices.IndexFunc(profile.CredentialRetirements, func(retirement accounts.CredentialRetirement) bool {
		return retirement.Revision == revision
	})
}

func finishLinuxRetirement(ctx context.Context, paths statepaths.Paths, profiles *accounts.Store, profile *accounts.Account,
	index int, backend credentials.Store, interactive bool) error {
	retirement := profile.CredentialRetirements[index]
	before := retirement.PreviousProfile(*profile)
	if backend == nil {
		exists, err := linuxRetirementHasData(ctx, paths, before)
		if err != nil {
			return err
		}
		if exists {
			return credentials.ErrUnlockRequired
		}
	} else {
		if err := retireLinuxCredentialSlots(ctx, backend, before, interactive); err != nil {
			return err
		}
		if vault, ok := backend.(*credentials.Vault); ok && before.Vault != nil && before.Vault.IdentityID != "" &&
			!linuxVaultIdentityReferenced(*profile, retirement) {
			if err := vault.RetireIdentity(ctx); err != nil {
				return err
			}
		}
	}
	if err := profiles.CompleteRetirement(ctx, profile.ID, profile.Revision, retirement.Revision); err != nil {
		return err
	}
	profile.CredentialRetirements = slices.Delete(profile.CredentialRetirements, index, index+1)
	return nil
}

func linuxVaultIdentityReferenced(profile accounts.Account, retired accounts.CredentialRetirement) bool {
	id := retired.Vault.IdentityID
	if profile.Enabled && profile.Vault != nil && profile.Vault.IdentityID == id {
		return true
	}
	return slices.ContainsFunc(profile.CredentialRetirements, func(other accounts.CredentialRetirement) bool {
		return other.Revision != retired.Revision && other.Vault != nil && other.Vault.IdentityID == id
	})
}

func linuxRetirementHasData(ctx context.Context, paths statepaths.Paths, before accounts.Account) (bool, error) {
	if before.Vault == nil || before.Vault.IdentityID == "" {
		return true, nil
	}
	exists, err := credentials.VaultIdentityPresent(ctx, paths, before)
	if exists || err != nil {
		return exists, err
	}
	for _, leg := range []struct {
		protocol credentials.Protocol
		endpoint *accounts.Endpoint
	}{{credentials.IMAP, before.IMAP}, {credentials.SMTP, before.SMTP}} {
		if leg.endpoint == nil {
			continue
		}
		slot, err := credentials.SlotFor(before, leg.protocol)
		if err != nil {
			return false, err
		}
		if exists, err := credentials.VaultSlotPresent(ctx, paths, slot); exists || err != nil {
			return exists, err
		}
	}
	return false, nil
}

func retireLinuxCredentialSlots(ctx context.Context, backend credentials.Store, before accounts.Account, interactive bool) error {
	var failures []error
	for _, leg := range []struct {
		protocol credentials.Protocol
		endpoint *accounts.Endpoint
	}{{credentials.IMAP, before.IMAP}, {credentials.SMTP, before.SMTP}} {
		if leg.endpoint == nil || (leg.protocol == credentials.SMTP && linuxProfileSharesCredential(before)) {
			continue
		}
		slot, err := credentials.SlotFor(before, leg.protocol)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		record, err := backend.Read(ctx, slot, interactive)
		if err == nil {
			err = backend.Delete(ctx, slot, record.Revision, interactive)
		}
		if err != nil && !errors.Is(err, credentials.ErrNotFound) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
