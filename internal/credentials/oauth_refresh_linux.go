package credentials

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"mailcli/internal/accounts"
	"mailcli/internal/mailoauth"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
	"mailcli/internal/transport"
)

type OAuthAccess struct {
	Token    string
	Revision uint64
	Expiry   time.Time
}

const oauthReuseMargin = time.Minute

type oauthAccessContextKey struct{}

type oauthAccessKey struct {
	state, account, slot string
}

type oauthAccessEntry struct {
	access                     OAuthAccess
	profileRevision            uint64
	provider, issuer, clientID string
	scopes                     []string
}

type oauthAccessCache struct {
	mu      sync.Mutex
	entries map[oauthAccessKey]oauthAccessEntry
}

// WithOAuthAccessCache limits access-token reuse to a single invocation.
func WithOAuthAccessCache(ctx context.Context) (context.Context, func()) {
	cache := &oauthAccessCache{}
	return context.WithValue(ctx, oauthAccessContextKey{}, cache), func() {
		cache.mu.Lock()
		clear(cache.entries)
		cache.mu.Unlock()
	}
}

func (cache *oauthAccessCache) lookup(key oauthAccessKey, profileRevision uint64, record Record, scopes []string) (OAuthAccess, bool) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry, exists := cache.entries[key]
	if !exists {
		return OAuthAccess{}, false
	}
	grant := record.Value.OAuth
	if entry.profileRevision != profileRevision || entry.access.Revision != record.Revision ||
		entry.provider != grant.Provider || entry.issuer != grant.Issuer || entry.clientID != grant.ClientID ||
		!entry.access.Expiry.After(time.Now().Add(oauthReuseMargin)) {
		delete(cache.entries, key)
		return OAuthAccess{}, false
	}
	for _, scope := range scopes {
		if scope != "offline_access" && !slices.Contains(entry.scopes, scope) {
			return OAuthAccess{}, false
		}
	}
	return entry.access, true
}

func (cache *oauthAccessCache) store(key oauthAccessKey, profileRevision uint64, grant OAuthGrant, token *oauth2.Token, access OAuthAccess) {
	cutoff := time.Now().Add(oauthReuseMargin)
	if !access.Expiry.After(cutoff) {
		return
	}
	scopes := grant.Scopes
	if reported, ok := token.Extra("scope").(string); ok {
		scopes = strings.Fields(reported)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.entries == nil {
		cache.entries = make(map[oauthAccessKey]oauthAccessEntry)
	}
	for oldKey, entry := range cache.entries {
		if !entry.access.Expiry.After(cutoff) || (oldKey.state == key.state && oldKey.account == key.account && entry.profileRevision != profileRevision) {
			delete(cache.entries, oldKey)
		}
	}
	cache.entries[key] = oauthAccessEntry{access: access, profileRevision: profileRevision,
		provider: grant.Provider, issuer: grant.Issuer, clientID: grant.ClientID, scopes: scopes}
}

// RefreshOAuth serializes an exchange for one bound private slot. It uses a
// durable pending marker so a crash cannot silently replay a rotated grant.
func RefreshOAuth(ctx context.Context, paths statepaths.Paths, backend Store, profile accounts.Account,
	protocol Protocol, provider mailoauth.Provider, interactive bool) (OAuthAccess, error) {
	var endpoint *accounts.Endpoint
	switch protocol {
	case IMAP:
		endpoint = profile.IMAP
	case SMTP:
		endpoint = profile.SMTP
	}
	if endpoint == nil || endpoint.AuthMethod != accounts.AuthOAuth || !mailoauth.MailEndpoint(provider.Name(), endpoint, protocol == SMTP) {
		return OAuthAccess{}, ErrBinding
	}
	slot, err := SlotFor(profile, protocol)
	if err != nil {
		return OAuthAccess{}, err
	}
	scopes := provider.Scopes()
	bound := func(grant *OAuthGrant) bool {
		if grant == nil || !provider.MatchesGrantBinding(grant.Provider, grant.Issuer, grant.ClientID) {
			return false
		}
		for _, scope := range scopes {
			if !slices.Contains(grant.Scopes, scope) {
				return false
			}
		}
		return true
	}
	return refreshOAuth(ctx, paths, backend, profile, slot, interactive, bound, provider.Refresh, scopes...)
}

// WithOAuthSlotLock also protects a copy of a rotating grant during publication
// of a new binding. Use the same lock as refresh until the revision commits.
func WithOAuthSlotLock(ctx context.Context, paths statepaths.Paths, slot Slot, operation func() error) error {
	if slot.method != accounts.AuthOAuth || len(slot.endpoints) == 0 {
		return ErrBinding
	}
	return privatefile.WithLock(ctx, filepath.Join(paths.State, "oauth-refresh"), slot.accountID+"-"+slot.id, operation)
}

func refreshOAuth(ctx context.Context, paths statepaths.Paths, backend Store, profile accounts.Account, slot Slot, interactive bool,
	bound func(*OAuthGrant) bool, exchange func(context.Context, string) (*oauth2.Token, error), scopes ...string) (OAuthAccess, error) {
	if backend == nil {
		return OAuthAccess{}, ErrServiceUnavailable
	}
	// An interactive refresh unlocks before waiting on the refresh lock, so a
	// prompt never runs while the lock is held. A non-interactive read cannot
	// prompt, so the read under ownership is its only one. Either way the
	// grant is reread under ownership before exchanging, including if another
	// process finished while this one waited.
	if interactive {
		if _, err := backend.Read(ctx, slot, true); err != nil {
			return OAuthAccess{}, err
		}
	}
	lockCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var access OAuthAccess
	for {
		entered := false
		err := WithOAuthSlotLock(lockCtx, paths, slot, func() error {
			entered = true
			var err error
			access, err = exchangeOAuthLocked(lockCtx, paths, backend, profile, slot, bound, exchange, scopes)
			return err
		})
		if entered || !errors.Is(err, context.DeadlineExceeded) {
			if err != nil {
				return OAuthAccess{}, err
			}
			return access, nil
		}
		if ctx.Err() != nil {
			return OAuthAccess{}, ctx.Err()
		}
		if lockCtx.Err() != nil {
			return OAuthAccess{}, &mailoauth.Error{Code: "oauth_refresh_busy", Message: "another process still owns this credential refresh"}
		}
	}
}

func exchangeOAuthLocked(ctx context.Context, paths statepaths.Paths, backend Store, profile accounts.Account, slot Slot,
	bound func(*OAuthGrant) bool, exchange func(context.Context, string) (*oauth2.Token, error), scopes []string) (OAuthAccess, error) {
	catalog, err := accounts.NewStore(paths).Load(ctx)
	if err != nil {
		return OAuthAccess{}, err
	}
	current, err := catalog.Find(profile.ID)
	if err != nil || !current.Enabled || current.Revision != profile.Revision {
		return OAuthAccess{}, ErrBinding
	}
	record, err := backend.Read(ctx, slot, false)
	if err != nil {
		return OAuthAccess{}, err
	}
	if !bound(record.Value.OAuth) {
		return OAuthAccess{}, &mailoauth.Error{Code: mailoauth.CodeReauthorizationRequired, Message: "the stored grant belongs to a different OAuth registration. Authorize the account again."}
	}
	grant := *record.Value.OAuth
	switch grant.RefreshState {
	case oauthRefreshPending:
		return OAuthAccess{}, refreshUncertain()
	case oauthRefreshInvalid:
		return OAuthAccess{}, &mailoauth.Error{Code: mailoauth.CodeReauthorizationRequired, Message: "the provider rejected the saved grant. Authorize the account again."}
	}
	cache, reusable := ctx.Value(oauthAccessContextKey{}).(*oauthAccessCache)
	key := oauthAccessKey{state: paths.State, account: slot.accountID, slot: slot.id}
	if reusable && len(scopes) != 0 {
		if access, found := cache.lookup(key, current.Revision, record, scopes); found {
			if err := ctx.Err(); err != nil {
				return OAuthAccess{}, err
			}
			return access, nil
		}
	}
	grant.RefreshState = oauthRefreshPending
	pending, err := backend.Replace(ctx, slot, record.Revision, Value{OAuth: &grant}, false)
	if err != nil {
		return OAuthAccess{}, err
	}
	stopNotice := transport.StartPhaseNotice(ctx, "the OAuth token refresh", profile.ID)
	token, refreshErr := exchange(ctx, grant.RefreshToken)
	stopNotice()
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if refreshErr != nil {
		if rejected, ok := errors.AsType[*mailoauth.Error](refreshErr); ok {
			switch rejected.Code {
			case mailoauth.CodeReauthorizationRequired, mailoauth.CodeDenied:
				grant.RefreshState = oauthRefreshInvalid
			case mailoauth.CodeRefreshDeferred, mailoauth.CodeRefreshUnsent:
				grant.RefreshState = oauthRefreshReady
			}
			if grant.RefreshState != oauthRefreshPending {
				if _, err := backend.Replace(commitCtx, slot, pending.Revision, Value{OAuth: &grant}, false); err == nil {
					return OAuthAccess{}, refreshErr
				}
			}
		}
		return OAuthAccess{}, refreshUncertain()
	}
	if token == nil || token.AccessToken == "" {
		return OAuthAccess{}, refreshUncertain()
	}
	if token.RefreshToken != "" {
		grant.RefreshToken = token.RefreshToken
	}
	grant.RefreshState = oauthRefreshReady
	updated, err := backend.Replace(commitCtx, slot, pending.Revision, Value{OAuth: &grant}, false)
	if err != nil {
		return OAuthAccess{}, refreshUncertain()
	}
	if err := ctx.Err(); err != nil {
		return OAuthAccess{}, err
	}
	access := OAuthAccess{Token: token.AccessToken, Revision: updated.Revision, Expiry: token.Expiry}
	if reusable && len(scopes) != 0 {
		cache.store(key, current.Revision, grant, token, access)
	}
	return access, nil
}

func refreshUncertain() error {
	return &mailoauth.Error{Code: mailoauth.CodeUncertain, Message: "OAuth refresh outcome requires reauthorization before another exchange"}
}
