package credentials

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/oauth2"

	"mailcli/internal/accounts"
	"mailcli/internal/mailoauth"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

type OAuthAccess struct {
	Token    string
	Revision uint64
	Expiry   time.Time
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
	bound := func(grant *OAuthGrant) bool {
		if grant == nil || grant.Provider != string(provider.Name()) || grant.Issuer != provider.Issuer() || grant.ClientID != provider.ClientID() {
			return false
		}
		for _, scope := range provider.Scopes() {
			if !slices.Contains(grant.Scopes, scope) {
				return false
			}
		}
		return true
	}
	return refreshOAuth(ctx, paths, backend, profile, slot, interactive, bound, provider.Refresh)
}

func refreshOAuth(ctx context.Context, paths statepaths.Paths, backend Store, profile accounts.Account, slot Slot, interactive bool,
	bound func(*OAuthGrant) bool, exchange func(context.Context, string) (*oauth2.Token, error)) (OAuthAccess, error) {
	if backend == nil {
		return OAuthAccess{}, ErrServiceUnavailable
	}
	// Unlock before waiting on the refresh lock. Reread under ownership before
	// exchanging, including if another process finished while this one waited.
	if _, err := backend.Read(ctx, slot, interactive); err != nil {
		return OAuthAccess{}, err
	}
	lockCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var access OAuthAccess
	for {
		entered := false
		err := privatefile.WithLock(lockCtx, filepath.Join(paths.State, "oauth-refresh"), slot.accountID+"-"+slot.id, func() error {
			entered = true
			var err error
			access, err = exchangeOAuthLocked(lockCtx, paths, backend, profile, slot, bound, exchange)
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
	bound func(*OAuthGrant) bool, exchange func(context.Context, string) (*oauth2.Token, error)) (OAuthAccess, error) {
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
	grant.RefreshState = oauthRefreshPending
	pending, err := backend.Replace(ctx, slot, record.Revision, Value{OAuth: &grant}, false)
	if err != nil {
		return OAuthAccess{}, err
	}
	token, refreshErr := exchange(ctx, grant.RefreshToken)
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if refreshErr != nil {
		var rejected *mailoauth.Error
		if errors.As(refreshErr, &rejected) {
			switch rejected.Code {
			case mailoauth.CodeReauthorizationRequired, mailoauth.CodeDenied:
				grant.RefreshState = oauthRefreshInvalid
			case mailoauth.CodeRefreshDeferred:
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
	return OAuthAccess{Token: token.AccessToken, Revision: updated.Revision, Expiry: token.Expiry}, nil
}

func refreshUncertain() error {
	return &mailoauth.Error{Code: mailoauth.CodeUncertain, Message: "OAuth refresh outcome requires reauthorization before another exchange"}
}
