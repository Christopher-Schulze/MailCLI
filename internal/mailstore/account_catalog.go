package mailstore

import (
	"context"

	"mailcli/internal/mail"
)

func (c *Client) ListAccountCatalog(ctx context.Context) (mail.AccountCatalog, error) {
	if c.loadStore() != nil {
		return c.loadStore().ListAccountCatalog(ctx)
	}
	if c.fallback == nil || nestedErrorCode(c.openError()) == "mail_store_not_initialized" {
		return mail.AccountCatalog{}, c.readUnavailableError()
	}
	complete := true
	var accounts []mail.Account
	var err error
	// The Mail.app bridge reports failed property reads; a gateway without
	// that evidence lists what it could observe.
	if catalog, ok := c.fallback.(interface {
		ListAccountCatalog(context.Context) (mail.AccountCatalog, error)
	}); ok {
		var listing mail.AccountCatalog
		listing, err = catalog.ListAccountCatalog(ctx)
		accounts, complete = listing.Accounts, listing.Complete
	} else {
		accounts, err = c.fallback.ListAccounts(ctx)
	}
	if err != nil {
		return mail.AccountCatalog{}, err
	}
	for index := range accounts {
		if accounts[index].IdentityCoverage.State != "" {
			continue
		}
		accounts[index].IdentityCoverage = mail.SenderIdentityCoverage{
			Source: mail.SenderIdentityCoverageSourceUnknown,
			State:  mail.SenderIdentityCoverageStateUnavailable,
		}
	}
	return mail.AccountCatalog{Accounts: accounts, Complete: complete}, nil
}
