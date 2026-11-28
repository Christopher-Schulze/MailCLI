package cli

import (
	"context"
	"errors"
	"reflect"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/privatefile"
)

type linuxCredentialWrite struct {
	slot  credentials.Slot
	value credentials.Value
}

func publishLinuxAccount(ctx context.Context, profiles *accounts.Store, profile accounts.Account, expected uint64,
	backend credentials.Store, planned []linuxCredentialWrite, interactive bool) (saved accounts.Account, resultErr error) {
	written := make([]credentials.Slot, 0, len(planned))
	defer func() {
		if resultErr == nil || errorCode(resultErr) == "account_publication_unknown" {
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
	for _, entry := range planned {
		created, err := backend.Replace(ctx, entry.slot, 0, entry.value, interactive)
		if err != nil {
			return accounts.Account{}, err
		}
		written = append(written, entry.slot)
		observed, err := backend.Read(ctx, entry.slot, interactive)
		if err != nil {
			return accounts.Account{}, err
		}
		if created.Revision != 1 || observed.Revision != 1 || !reflect.DeepEqual(observed.Value, entry.value) {
			return accounts.Account{}, credentials.ErrInvalidRecord
		}
	}
	saved, err := profiles.Upsert(ctx, profile, expected)
	var uncertain *privatefile.PublicationError
	if errors.As(err, &uncertain) {
		return accounts.Account{}, &commandError{code: "account_publication_unknown", message: "account publication requires inspection; run accounts list before retrying", cause: err}
	}
	return saved, err
}

func retireLinuxCredentialSlots(ctx context.Context, backend credentials.Store, before, after accounts.Account,
	interactive bool) error {
	if backend == nil || before.ID == "" || before.CredentialBackend == "" {
		return nil
	}
	before.Enabled = true // Disabling a profile does not erase ownership of its old slots.
	retained := make(map[string]bool)
	if after.Enabled && sameLinuxCredentialBackend(before, after) {
		for _, endpoint := range []*accounts.Endpoint{after.IMAP, after.SMTP} {
			if endpoint != nil {
				retained[endpoint.CredentialID] = true
			}
		}
	}
	var failures []error
	for _, leg := range []struct {
		protocol credentials.Protocol
		endpoint *accounts.Endpoint
	}{{credentials.IMAP, before.IMAP}, {credentials.SMTP, before.SMTP}} {
		if leg.endpoint == nil || retained[leg.endpoint.CredentialID] {
			continue
		}
		retained[leg.endpoint.CredentialID] = true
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
