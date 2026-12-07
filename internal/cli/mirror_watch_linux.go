//go:build cgo && (sqlite_fts5 || fts5)

package cli

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/mailoauth"
	"mailcli/internal/privatefile"
	"mailcli/internal/transport"
)

// linuxWatchInterval is the fallback inventory interval. Only the test
// child process shortens it, so its no-hint case finishes in seconds.
var linuxWatchInterval = 5 * time.Minute

const (
	linuxWatchAccounts    = 2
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
		defer func() { resultErr = errors.Join(resultErr, closeLinuxCredentialBackend(inherited)) }()
	}
	results := make([]mail.LinuxWatchAccount, len(command.profiles))
	failures := make([]error, len(command.profiles))
	watchCtx, stop := context.WithCancel(ctx)
	defer stop()
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	slots := make(chan struct{}, linuxWatchAccounts)
	// All profile loops share one decoded catalog while accounts.json is unchanged.
	snapshot := &accounts.CatalogSnapshot{}
	var workers sync.WaitGroup
	for index, profile := range command.profiles {
		workers.Go(func() {
			results[index], failures[index] = command.watchProfile(watchCtx, profile, inherited, snapshot, slots, logger)
			if failures[index] != nil {
				stop()
			}
		})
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
	return result, errors.Join(failures...)
}

func (command linuxMirrorCommand) watchProfile(ctx context.Context, initial accounts.Account, inherited credentials.Store,
	snapshot *accounts.CatalogSnapshot, slots chan struct{}, logger *slog.Logger) (mail.LinuxWatchAccount, error) {
	result := mail.LinuxWatchAccount{AccountID: initial.ID, State: "stopped"}
	delay := linuxWatchMinBackoff
	for ctx.Err() == nil {
		err := privatefile.WithLock(ctx, filepath.Join(command.paths.State, "watch"), initial.ID, func() error {
			return command.runWatchedProfile(ctx, initial, inherited, snapshot, slots, logger, &result)
		})
		if watchFailureCode(err) == "linux_mail_store_unavailable" {
			return result, err
		}
		if err == nil || ctx.Err() != nil {
			return result, nil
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
	return result, nil
}

func (command linuxMirrorCommand) runWatchedProfile(ctx context.Context, initial accounts.Account, inherited credentials.Store,
	snapshot *accounts.CatalogSnapshot, slots chan struct{}, logger *slog.Logger, result *mail.LinuxWatchAccount) error {
	store := accounts.NewStore(command.paths)
	delay := linuxWatchMinBackoff
	var blockedRevision uint64
	var config transport.ImapConfig
	var configuredAt time.Time
	allowIdle := len(command.profiles) <= linuxWatchAccounts
	var previous []watchMailboxProgress
	for ctx.Err() == nil {
		catalog, err := store.LoadShared(ctx, snapshot)
		if err != nil {
			watchStatus(result, logger, "backoff", watchFailureCode(linuxAccountFailure(err)))
			waitLinuxWatch(ctx, watchRetryDelay(delay, err))
			delay = min(delay*2, linuxWatchMaxBackoff)
			continue
		}
		profile, err := catalog.Find(initial.ID)
		if err != nil || !profile.Enabled || profile.IMAP == nil {
			command.client.RefreshCredentials(config, transport.ImapConfig{})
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
			command.client.RefreshCredentials(config, transport.ImapConfig{})
			config = transport.ImapConfig{}
			watchStatus(result, logger, "blocked", watchFailureCode(err))
			waitLinuxWatch(ctx, linuxWatchProfilePoll)
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case slots <- struct{}{}:
		}
		if ctx.Err() != nil {
			<-slots
			return nil
		}
		// Only actual work occupies a worker slot. Credential resolution has
		// no terminal prompt and happens before SyncAccount takes ownership.
		pass, cancel := context.WithTimeout(ctx, 2*time.Minute)
		previousConfig := config
		config, configuredAt, err = command.watchConfig(pass, initial, profile, inherited, config, configuredAt)
		command.client.RefreshCredentials(previousConfig, config)
		var report mail.LinuxSyncAccountReport
		if err == nil {
			var syncErr error
			report, syncErr = command.store.SyncAccount(pass, command.paths, command.client, profile, config, mail.LinuxSyncRefresh)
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
			return nil
		}
		if err != nil {
			code := watchFailureCode(err)
			switch code {
			case "linux_mail_store_unavailable":
				watchStatus(result, logger, "failed", code)
				return err
			case transport.CodeIMAPAuthFailed, mailoauth.CodeReauthorizationRequired, mailoauth.CodeUncertain, mailoauth.CodeDenied:
				blockedRevision = profile.Revision
				command.client.RefreshCredentials(config, transport.ImapConfig{})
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
		progress, pending, blocked, mailbox := inspectWatchPass(report)
		advanced := !slices.Equal(previous, progress)
		previous = progress
		if pending && advanced {
			delay = linuxWatchMinBackoff
			watchStatus(result, logger, "watching", "")
			waitLinuxWatch(ctx, linuxWatchMinBackoff)
			continue
		}
		if blocked != "" {
			watchStatus(result, logger, "backoff", blocked)
			waitLinuxWatch(ctx, watchRetryDelay(delay, nil))
			delay = min(delay*2, linuxWatchMaxBackoff)
			continue
		}
		delay = linuxWatchMinBackoff
		watchStatus(result, logger, "watching", "")
		if allowIdle && mailbox != "" {
			started := time.Now()
			supported, changed, err := command.client.WaitForMirrorIdle(ctx, config, mailbox, linuxWatchInterval, func() {
				watchWaiting(result, logger, "idle", "server_accepted_idle")
			})
			if ctx.Err() != nil {
				return nil
			}
			if changed {
				waitLinuxWatch(ctx, linuxWatchMinBackoff)
				continue
			}
			switch {
			case err != nil:
				watchWaiting(result, logger, "poll", watchFailureCode(err))
				watchStatus(result, logger, "backoff", watchFailureCode(err))
			case !supported:
				watchWaiting(result, logger, "poll", "idle_unavailable")
			case time.Since(started) < linuxWatchInterval:
				watchWaiting(result, logger, "poll", "idle_ended")
			}
			waitLinuxWatch(ctx, linuxWatchInterval-time.Since(started))
			continue
		}
		reason := "no_observed_mailbox"
		if !allowIdle {
			reason = "idle_account_limit"
		}
		watchWaiting(result, logger, "poll", reason)
		waitLinuxWatch(ctx, linuxWatchInterval)
	}
	return nil
}

type watchMailboxProgress struct {
	mailbox                     string
	validity, next              uint32
	backfillBefore, newBefore   uint32
	headers, originals, indexed int
}

func inspectWatchPass(report mail.LinuxSyncAccountReport) ([]watchMailboxProgress, bool, string, string) {
	progress := make([]watchMailboxProgress, 0, len(report.Mailboxes))
	var pending bool
	var blocked, idleMailbox string
	for _, mailbox := range report.Mailboxes {
		if mailbox.ServerMessages != nil && (idleMailbox == "" || strings.EqualFold(mailbox.ServerName, "INBOX")) {
			idleMailbox = mailbox.ServerName
		}
		progress = append(progress, watchMailboxProgress{
			mailbox: mailbox.ServerName, validity: mailbox.UIDValidity, next: mailbox.UIDNext,
			backfillBefore: mailbox.BackfillBefore, newBefore: mailbox.NewBefore, headers: mailbox.HeaderCount,
			originals: mailbox.RawComplete, indexed: mailbox.Indexed,
		})
		switch mailbox.Gap {
		case "inventory_pending", "index_pending":
			pending = true
		case "source_pending":
			pending = pending || mailbox.RawPending > 0
		case "account_source_budget", "disk_space", "source_inaccessible":
			if blocked == "" {
				blocked = mailbox.Gap
			}
		}
	}
	return progress, pending, blocked, idleMailbox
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

// Report the most recently established wait, including in the final report.
func watchWaiting(result *mail.LinuxWatchAccount, logger *slog.Logger, mode, reason string) {
	if result.WaitMode == mode && result.WaitReason == reason {
		return
	}
	result.WaitMode, result.WaitReason, result.FallbackSeconds = mode, reason, int(linuxWatchInterval/time.Second)
	logger.Info("mail synchronization wait", slog.String("account_id", result.AccountID), slog.String("wait_mode", mode), slog.String("reason", reason), slog.Int("fallback_seconds", result.FallbackSeconds))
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
