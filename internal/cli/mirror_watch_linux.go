//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/privatefile"
	"mailcli/internal/transport"
)

const (
	linuxWatchAccounts    = 2
	linuxWatchInterval    = 5 * time.Minute
	linuxWatchProfilePoll = 5 * time.Second
	linuxWatchMinBackoff  = time.Second
	linuxWatchMaxBackoff  = 5 * time.Minute
)

func platformSyncWatch(ctx context.Context, accountRef string, options mirrorCommandOptions, stderr io.Writer) (_ mail.SyncResult, resultErr error) {
	options.interactive = false
	command, err := openMirrorCommand(ctx, accountRef, options, true)
	if err != nil {
		return mail.SyncResult{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, command.close()) }()
	var inherited credentials.Store
	if options.unlockFD != -1 {
		inherited, err = openLinuxCredentialBackend(ctx, command.paths, command.profiles[0], options.unlockFD, false, false)
		if err != nil {
			return mail.SyncResult{}, linuxAccountFailure(err)
		}
	}
	results := make([]mail.LinuxWatchAccount, len(command.profiles))
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	slots := make(chan struct{}, linuxWatchAccounts)
	var workers sync.WaitGroup
	for index, profile := range command.profiles {
		workers.Add(1)
		go func() {
			defer workers.Done()
			results[index] = command.watchProfile(ctx, profile, inherited, slots, logger)
		}()
	}
	workers.Wait()
	result := mail.SyncResult{AccountRef: accountRef, Watch: results}
	for _, entry := range results {
		result.Triggered = result.Triggered || entry.CompletedPasses > 0
	}
	for index := range result.Watch {
		if result.Watch[index].State == "watching" {
			result.Watch[index].State = "stopped"
		}
	}
	return result, nil
}

func (command linuxMirrorCommand) watchProfile(ctx context.Context, initial accounts.Account, inherited credentials.Store,
	slots chan struct{}, logger *slog.Logger) mail.LinuxWatchAccount {
	result := mail.LinuxWatchAccount{AccountID: initial.ID, State: "stopped"}
	delay := linuxWatchMinBackoff
	for ctx.Err() == nil {
		err := privatefile.WithLock(ctx, filepath.Join(command.paths.State, "watch"), initial.ID, func() error {
			command.runWatchedProfile(ctx, initial, inherited, slots, logger, &result)
			return nil
		})
		if err == nil || ctx.Err() != nil {
			return result
		}
		code := transport.CodeIMAPLockUnavailable
		if errors.Is(err, context.DeadlineExceeded) {
			code = "imap_account_busy"
		}
		watchStatus(&result, logger, "backoff", code)
		if !waitLinuxWatch(ctx, watchRetryDelay(delay, nil)) {
			break
		}
		delay = min(delay*2, linuxWatchMaxBackoff)
	}
	return result
}

func (command linuxMirrorCommand) runWatchedProfile(ctx context.Context, initial accounts.Account, inherited credentials.Store,
	slots chan struct{}, logger *slog.Logger, result *mail.LinuxWatchAccount) {
	store := accounts.NewStore(command.paths)
	delay := linuxWatchMinBackoff
	var blockedRevision uint64
	var config transport.ImapConfig
	var configuredAt time.Time
	idle := len(command.profiles) <= linuxWatchAccounts
	for ctx.Err() == nil {
		catalog, err := store.Load(ctx)
		if err != nil {
			watchStatus(result, logger, "backoff", watchFailureCode(linuxAccountFailure(err)))
			waitLinuxWatch(ctx, watchRetryDelay(delay, err))
			delay = min(delay*2, linuxWatchMaxBackoff)
			continue
		}
		profile, err := catalog.Find(initial.ID)
		if err != nil || !profile.Enabled || profile.IMAP == nil {
			config = transport.ImapConfig{}
			watchStatus(result, logger, "blocked", "account_imap_unavailable")
			waitLinuxWatch(ctx, linuxWatchProfilePoll)
			continue
		}
		if profile.Revision == blockedRevision {
			waitLinuxWatch(ctx, linuxWatchProfilePoll)
			continue
		}
		if err := command.paths.RequireRestoredAccount(ctx, profile.ID, profile.CreatedRestoreEpoch); err != nil {
			config = transport.ImapConfig{}
			watchStatus(result, logger, "blocked", watchFailureCode(err))
			waitLinuxWatch(ctx, linuxWatchProfilePoll)
			continue
		}
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-slots
			return
		}
		// Only actual work occupies a worker slot. Credential resolution has
		// no terminal prompt and happens before SyncAccount takes ownership.
		pass, cancel := context.WithTimeout(ctx, 2*time.Minute)
		config, configuredAt, err = command.watchConfig(pass, initial, profile, inherited, config, configuredAt)
		if err == nil {
			report, syncErr := command.store.SyncAccount(pass, command.paths, command.client, profile, config, mail.LinuxSyncRefresh)
			if report.CatalogKnown && syncErr == nil {
				result.CompletedPasses++
			}
			if syncErr != nil {
				err = linuxSyncCommandError(syncErr, command.binding.errorCode)
			}
		}
		cancel()
		<-slots
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			code := watchFailureCode(err)
			switch code {
			case transport.CodeIMAPAuthFailed, mailoauth.CodeReauthorizationRequired, mailoauth.CodeUncertain, mailoauth.CodeDenied:
				blockedRevision = profile.Revision
				config = transport.ImapConfig{}
				watchStatus(result, logger, "blocked", code)
				waitLinuxWatch(ctx, linuxWatchProfilePoll)
			default:
				watchStatus(result, logger, "backoff", code)
				waitLinuxWatch(ctx, watchRetryDelay(delay, err))
				delay = min(delay*2, linuxWatchMaxBackoff)
			}
			continue
		}
		delay = linuxWatchMinBackoff
		watchStatus(result, logger, "watching", "")
		if idle {
			started := time.Now()
			supported, changed, err := command.client.WaitForMirrorIdle(ctx, config, "INBOX", linuxWatchInterval)
			if ctx.Err() != nil {
				return
			}
			if supported && err == nil && changed {
				waitLinuxWatch(ctx, linuxWatchMinBackoff)
				continue
			}
			if err == nil {
				idle = supported
			}
			waitLinuxWatch(ctx, linuxWatchInterval-time.Since(started))
			continue
		}
		waitLinuxWatch(ctx, linuxWatchInterval)
	}
}

func (command linuxMirrorCommand) watchConfig(ctx context.Context, initial, profile accounts.Account, inherited credentials.Store,
	previous transport.ImapConfig, configuredAt time.Time) (transport.ImapConfig, time.Time, error) {
	current := time.Now()
	if previous.AccessToken != "" && previous.ProfileRevision == profile.Revision &&
		(previous.OAuthExpiry.After(current.Add(time.Minute)) ||
			previous.OAuthExpiry.IsZero() && current.Before(configuredAt.Add(linuxWatchInterval))) {
		return previous, configuredAt, nil
	}
	if inherited != nil && sameLinuxCredentialBackend(initial, profile) {
		config, err := linuxMirrorIMAPConfig(ctx, command.paths, profile, inherited, false)
		return config, current, err
	}
	// An inherited stream can be consumed only once. A changed profile
	// must provide the replacement key through its supervisor or a restart.
	command.options.unlockFD = -1
	config, err := command.configure(ctx, profile)
	return config, current, err
}

func watchFailureCode(err error) string {
	if code := transport.ErrorCode(err); code != "" {
		return code
	}
	if code := mail.ContextErrorCode(err); code != "" {
		return code
	}
	return "operation_failed"
}

func watchStatus(result *mail.LinuxWatchAccount, logger *slog.Logger, state, code string) {
	if result.State == state && result.Code == code {
		return
	}
	result.State, result.Code = state, code
	logger.Info("mail synchronization", slog.String("account_id", result.AccountID), slog.String("state", state), slog.String("code", code))
}

func watchRetryDelay(base time.Duration, err error) time.Duration {
	jitter := time.Duration(rand.Int64N(int64(base/4) + 1))
	delay := min(base+jitter, linuxWatchMaxBackoff)
	var deferral interface{ RetryAfter() time.Duration }
	if errors.As(err, &deferral) {
		delay = max(delay, deferral.RetryAfter())
	}
	return delay
}

func waitLinuxWatch(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}
