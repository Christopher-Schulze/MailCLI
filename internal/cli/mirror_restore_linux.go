//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport/smtpclient"
)

func platformResumeRestoredAccount(ctx context.Context, paths statepaths.Paths, profile accounts.Account,
	unlock int, interactive bool) (outcome linuxSetupOutcome, resultErr error) {
	epoch, err := paths.RestoreEpoch(ctx)
	if err != nil {
		return outcome, err
	}
	if epoch == "" || !profile.Enabled || profile.IMAP == nil && profile.SMTP == nil {
		return outcome, &mail.ValidationError{Message: "choose one enabled profile in an explicitly marked restored installation"}
	}
	if unlock != -1 && (profile.Vault == nil || profile.Vault.Mode != accounts.VaultService) {
		return outcome, &mail.ValidationError{Message: "--unlock-fd requires a service vault account", Flag: "--unlock-fd"}
	}
	binding, ok := ctx.Value(linuxMirrorContextKey{}).(linuxMirrorBinding)
	if !ok || binding.open == nil {
		return outcome, &mail.OperationError{Code: "linux_mail_store_unavailable", Message: "the native store is unavailable for restore verification"}
	}
	probe, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	resultErr = privatefile.WithLock(probe, filepath.Join(paths.State, "sync"), profile.ID, func() (resultErr error) {
		store, err := binding.open(probe, paths, true)
		if err != nil {
			return linuxSyncCommandError(err, binding.errorCode)
		}
		defer func() { resultErr = errors.Join(resultErr, store.Close()) }()
		restore, ok := store.(interface {
			CommitRestoredAccount(context.Context, statepaths.Paths, accounts.Account) error
		})
		if !ok {
			return &mail.OperationError{Code: "linux_mail_store_unavailable", Message: "the native store cannot commit restore verification"}
		}
		backend, err := openLinuxCredentialBackend(probe, paths, profile, unlock, interactive, false)
		if err != nil {
			return linuxAccountFailure(err)
		}
		readiness := accounts.Readiness{IMAP: unobservedLinuxLeg(profile.IMAP), SMTP: unobservedLinuxLeg(profile.SMTP)}
		var imapErr, smtpErr error
		if profile.IMAP != nil {
			config, err := linuxMirrorIMAPConfig(probe, paths, profile, backend, interactive)
			if err == nil {
				client, openErr := newLinuxMirrorClient(paths)
				err = openErr
				if err == nil {
					err = errors.Join(client.Probe(probe, config), client.Close())
				}
			}
			readiness.IMAP, imapErr = linuxTransportReadiness(err), err
			readiness.ObservedAt = readiness.IMAP.ObservedAt
		}
		if profile.SMTP != nil {
			config, err := linuxSubmissionConfig(probe, paths, profile, backend, interactive)
			if err == nil {
				err = smtpclient.New().Probe(probe, config)
			}
			readiness.SMTP, smtpErr = linuxTransportReadiness(err), err
			readiness.ObservedAt = readiness.SMTP.ObservedAt
		}
		if err := closeLinuxCredentialBackend(backend); err != nil {
			return linuxAccountFailure(err)
		}
		outcome.profile = profile
		outcome.profile.Readiness = &readiness
		if err := errors.Join(imapErr, smtpErr); err != nil {
			return &commandError{code: "account_probe_failed", message: "authenticate every configured leg before resuming the restored account", cause: err}
		}
		if err := restore.CommitRestoredAccount(probe, paths, profile); err != nil {
			return linuxSyncCommandError(err, binding.errorCode)
		}
		outcome.committed = true
		return nil
	})
	return outcome, resultErr
}
