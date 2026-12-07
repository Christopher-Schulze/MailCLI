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

func (cache *oauthAccessCache) discard(token string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for key, entry := range cache.entries {
		if entry.access.Token == token {
			delete(cache.entries, key)
		}
	}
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
	// A pending grant seen under the lock belongs to an exchange that ended
	// without a recorded outcome; no other process is inside it. The
	// exchange is repeated with the same refresh token: the supported
	// providers keep a used refresh token valid, and a provider that does not
	// rejects it definitively, which marks the grant invalid below.
	if grant.RefreshState == oauthRefreshInvalid {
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
	if access, found := storedOAuthAccess(grant, record.Revision, current.Revision, scopes, time.Now()); found {
		if err := ctx.Err(); err != nil {
			return OAuthAccess{}, err
		}
		return access, nil
	}
	grant.RefreshState, grant.Access = oauthRefreshPending, nil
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
	grant.Access = newStoredOAuthAccess(token, grant.Scopes, current.Revision, time.Now())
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
	return &mailoauth.Error{Code: mailoauth.CodeUncertain, Message: "the OAuth refresh outcome is unknown; the next attempt repeats the exchange with the saved grant"}
}

// storedOAuthAccess returns the grant's stored access token when the grant
// is ready, the token was issued under the current profile revision, stays
// valid beyond the reuse margin and covers the requested scopes. An empty
// scope request never reuses a token, as with the invocation cache.
func storedOAuthAccess(grant OAuthGrant, recordRevision, profileRevision uint64, scopes []string, now time.Time) (OAuthAccess, bool) {
	stored := grant.Access
	if stored == nil || grant.RefreshState != oauthRefreshReady || len(scopes) == 0 ||
		stored.ProfileRevision != profileRevision || !stored.Expiry.After(now.Add(oauthReuseMargin)) {
		return OAuthAccess{}, false
	}
	for _, scope := range scopes {
		if scope != "offline_access" && !slices.Contains(stored.Scopes, scope) {
			return OAuthAccess{}, false
		}
	}
	return OAuthAccess{Token: stored.Token, Revision: recordRevision, Expiry: stored.Expiry}, true
}

// newStoredOAuthAccess keeps a refreshed access token for later invocations
// when it outlives the reuse margin and fits the record bounds.
func newStoredOAuthAccess(token *oauth2.Token, grantScopes []string, profileRevision uint64, now time.Time) *OAuthStoredAccess {
	stored := &OAuthStoredAccess{Token: token.AccessToken, Expiry: token.Expiry, Scopes: slices.Clone(grantScopes), ProfileRevision: profileRevision}
	if reported, ok := token.Extra("scope").(string); ok {
		stored.Scopes = strings.Fields(reported)
	}
	if !stored.Expiry.After(now.Add(oauthReuseMargin)) || !validStoredAccess(&OAuthGrant{Access: stored}) {
		return nil
	}
	return stored
}

// DiscardOAuthAccess drops an access token a mail server rejected from the
// invocation cache and from the credential store, so the next lookup
// refreshes. A stored token that another process already replaced is left
// untouched.
func DiscardOAuthAccess(ctx context.Context, paths statepaths.Paths, backend Store, profile accounts.Account, protocol Protocol, rejected string) error {
	if cache, ok := ctx.Value(oauthAccessContextKey{}).(*oauthAccessCache); ok {
		cache.discard(rejected)
	}
	if backend == nil {
		return ErrServiceUnavailable
	}
	slot, err := SlotFor(profile, protocol)
	if err != nil {
		return err
	}
	lockCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return WithOAuthSlotLock(lockCtx, paths, slot, func() error {
		record, err := backend.Read(lockCtx, slot, false)
		if err != nil {
			return err
		}
		grant := record.Value.OAuth
		if grant == nil || grant.Access == nil || grant.Access.Token != rejected {
			return nil
		}
		updated := *grant
		updated.Access = nil
		_, err = backend.Replace(lockCtx, slot, record.Revision, Value{OAuth: &updated}, false)
		return err
	})
}
