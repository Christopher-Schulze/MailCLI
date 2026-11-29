package cli

import (
	"context"
	"errors"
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

func publishLinuxAccount(ctx context.Context, paths statepaths.Paths, before, profile accounts.Account,
	previous, backend credentials.Store, planned []linuxCredentialWrite, interactive bool) (saved accounts.Account, resultErr error) {
	profiles := accounts.NewStore(paths)
	retirement := linuxCredentialRetirement(before, profile)
	written := make([]credentials.Slot, 0, len(planned))
	defer func() {
		if resultErr == nil || saved.ID != "" || errorCode(resultErr) == "account_publication_unknown" {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		for _, slot := range written {
			if err := backend.Delete(cleanup, slot, 1, false); err != nil && !errors.Is(err, credentials.ErrNotFound) {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	publish := func() error {
		for _, entry := range planned {
			value := entry.value
			if entry.copyFrom != "" {
				record, err := credentials.Resolve(ctx, previous, before, entry.copyFrom, false, interactive)
				if err != nil {
					return err
				}
				value = record.Value
			}
			created, err := backend.Replace(ctx, entry.slot, 0, value, interactive)
			if err != nil {
				return err
			}
			written = append(written, entry.slot)
			observed, err := backend.Read(ctx, entry.slot, interactive)
			if err != nil {
				return err
			}
			if created.Revision != 1 || observed.Revision != 1 || !reflect.DeepEqual(observed.Value, value) {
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
	index := slices.IndexFunc(profile.CredentialRetirements, func(retirement accounts.CredentialRetirement) bool {
		return retirement.Revision == revision
	})
	if index < 0 {
		return nil
	}
	if backend == nil {
		return credentials.ErrUnlockRequired
	}
	before := profile.CredentialRetirements[index].PreviousProfile(*profile)
	if err := retireLinuxCredentialSlots(ctx, backend, before, interactive); err != nil {
		return err
	}
	if err := accounts.NewStore(paths).CompleteRetirement(ctx, profile.ID, profile.Revision, revision); err != nil {
		return err
	}
	profile.CredentialRetirements = slices.Delete(profile.CredentialRetirements, index, index+1)
	return nil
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
