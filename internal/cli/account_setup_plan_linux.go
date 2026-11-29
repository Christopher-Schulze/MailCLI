package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
)

type linuxSetupLeg struct {
	protocol credentials.Protocol
	endpoint *accounts.Endpoint
	previous *accounts.Endpoint
	fd       int
	preserve bool
}

func planLinuxSetupLegs(profile *accounts.Account, before accounts.Account, options linuxSetupOptions,
	shared, keepSlotIDs bool) ([]linuxSetupLeg, error) {
	legs := []linuxSetupLeg{{protocol: credentials.IMAP, endpoint: profile.IMAP, previous: before.IMAP, fd: options.input.imap},
		{protocol: credentials.SMTP, endpoint: profile.SMTP, previous: before.SMTP, fd: options.input.smtp}}
	for index := range legs {
		leg := &legs[index]
		if leg.endpoint == nil {
			if leg.fd != -1 {
				return nil, &commandError{code: "invalid_argument", message: "a credential descriptor requires the matching protocol endpoint"}
			}
			continue
		}
		if options.input.shared != -1 {
			leg.fd = options.input.shared
		}
		if options.recoverVault || !before.Enabled || leg.previous == nil || leg.fd != -1 ||
			(leg.protocol == credentials.SMTP && options.replaceSMTP) {
			continue
		}
		if !sameLinuxEndpointIdentity(leg.endpoint, leg.previous) {
			if leg.previous.AuthMethod == accounts.AuthOAuth {
				return nil, &commandError{code: "invalid_argument", message: "changing an OAuth endpoint requires an explicit replacement password from its protocol descriptor"}
			}
			continue
		}
		leg.preserve = true
		leg.endpoint.AuthMethod = leg.previous.AuthMethod
	}
	keepShared := linuxProfileSharesCredential(before) && legs[0].preserve && legs[1].preserve
	for _, leg := range legs {
		if leg.preserve && keepSlotIDs && (!linuxProfileSharesCredential(before) || keepShared) {
			leg.endpoint.CredentialID = leg.previous.CredentialID
		}
	}
	if profile.IMAP != nil && profile.SMTP != nil &&
		(keepShared || shared && !legs[0].preserve && !legs[1].preserve && options.input.imap == -1 &&
			options.input.smtp == -1 && !options.replaceSMTP) {
		profile.SMTP.CredentialID = profile.IMAP.CredentialID
	}
	return legs, nil
}

func sameLinuxEndpointIdentity(left, right *accounts.Endpoint) bool {
	return left != nil && right != nil && left.Host == right.Host && left.Port == right.Port &&
		left.TLSMode == right.TLSMode && left.Username == right.Username
}

func verifyLinuxSetupSource(ctx context.Context, backend credentials.Store, profile accounts.Account, interactive, allSlots bool) error {
	if !profile.Enabled {
		return accounts.ErrProfileNotFound
	}
	verified := false
	for _, leg := range []struct {
		protocol credentials.Protocol
		endpoint *accounts.Endpoint
	}{{credentials.IMAP, profile.IMAP}, {credentials.SMTP, profile.SMTP}} {
		if leg.endpoint == nil || verified && linuxProfileSharesCredential(profile) {
			continue
		}
		_, err := credentials.Resolve(ctx, backend, profile, leg.protocol, false, interactive)
		if err == nil {
			if !allSlots {
				return nil
			}
			verified = true
		} else if !errors.Is(err, credentials.ErrNotFound) {
			return err
		}
	}
	if !verified {
		return fmt.Errorf("verify previous credentials: %w", credentials.ErrNotFound)
	}
	return nil
}

func usesLinuxPassphraseVault(profile accounts.Account) bool {
	return profile.Enabled && profile.CredentialBackend == accounts.CredentialVault &&
		(profile.Vault == nil || profile.Vault.Mode == accounts.VaultInteractive)
}

func usesLegacyLinuxPassphraseVault(profile accounts.Account) bool {
	return usesLinuxPassphraseVault(profile) && (profile.Vault == nil || profile.Vault.IdentityID == "")
}

func observeLinuxSetupLegs(ctx context.Context, profile, before accounts.Account, legs []linuxSetupLeg,
	sameBackend bool, options linuxSetupOptions) ([]linuxCredentialWrite, *accounts.Readiness, error) {
	readiness := accounts.Readiness{IMAP: unobservedLinuxLeg(profile.IMAP), SMTP: unobservedLinuxLeg(profile.SMTP)}
	if before.Readiness != nil && before.Enabled {
		readiness.ObservedAt = before.Readiness.ObservedAt
	}
	var writes []linuxCredentialWrite
	var lastSlot string
	var sharedPassword string
	probed, ready, failed := false, false, false
	for _, leg := range legs {
		if leg.endpoint == nil {
			continue
		}
		result := &readiness.IMAP
		if leg.protocol == credentials.SMTP {
			result = &readiness.SMTP
		}
		entry := linuxCredentialWrite{}
		needsWrite := lastSlot != leg.endpoint.CredentialID
		if leg.preserve {
			prior := unobservedLinuxLeg(leg.previous)
			if before.Readiness != nil {
				prior = before.Readiness.IMAP
				if leg.protocol == credentials.SMTP {
					prior = before.Readiness.SMTP
				}
			}
			*result = prior
			needsWrite = needsWrite && (!sameBackend || leg.endpoint.CredentialID != leg.previous.CredentialID) &&
				prior.Code != "account_credential_missing"
			entry.copyFrom = leg.protocol
		} else {
			password := sharedPassword
			if needsWrite {
				description := strings.ToUpper(string(leg.protocol))
				if linuxProfileSharesCredential(profile) {
					description = "Shared IMAP and SMTP"
				}
				var err error
				password, err = readLinuxProviderPassword(ctx, leg.fd, description, options.interactive)
				if err != nil {
					return nil, nil, err
				}
				if linuxProfileSharesCredential(profile) {
					sharedPassword = password
				}
			}
			entry.value.Password = password
			*result = linuxMailReadiness(ctx, profile, leg.protocol, leg.endpoint, password)
			readiness.ObservedAt = result.ObservedAt
			probed, ready = true, ready || result.State == accounts.LegReady
			failed = failed || result.State != accounts.LegReady
		}
		if needsWrite {
			slot, err := credentials.SlotFor(profile, leg.protocol)
			if err != nil {
				return nil, nil, err
			}
			entry.slot = slot
			writes = append(writes, entry)
			lastSlot = leg.endpoint.CredentialID
		}
	}
	if probed && (!ready || options.recoverVault && failed) {
		return nil, &readiness, &commandError{code: "account_probe_failed", message: "the selected protocols did not meet the authenticated TLS setup requirement"}
	}
	if readiness.ObservedAt.IsZero() {
		return writes, nil, nil
	}
	return writes, &readiness, nil
}
