package mail

import (
	"errors"

	"mailcli/internal/accounts"
	"mailcli/internal/mailref"
)

// LinuxAccountCatalog projects the persisted profiles without probing their
// endpoints or opening the credential store.
func LinuxAccountCatalog(profiles accounts.Catalog) (AccountCatalog, error) {
	listing := AccountCatalog{Accounts: make([]Account, 0, len(profiles.Accounts)), Complete: true}
	for _, profile := range profiles.Accounts {
		ref, err := mailref.EncodeAccount(profile.ID)
		if err != nil {
			return AccountCatalog{}, err
		}
		ambiguous := make([]string, 0)
		for _, alias := range profile.SenderAliases {
			if _, err := profiles.ResolveSender(alias, ""); errors.Is(err, accounts.ErrAmbiguousSender) {
				ambiguous = append(ambiguous, alias)
			}
		}
		kind := AccountTypeUnknown
		if profile.IMAP != nil {
			kind = AccountTypeIMAP
		}
		listing.Accounts = append(listing.Accounts, Account{Ref: ref, Name: profile.DisplayName, DisplayName: profile.DisplayName, Type: kind,
			EmailAddresses: profile.SenderAliases, ConfiguredSenderAliases: profile.SenderAliases, DiscoveredSenderIdentities: []string{},
			IdentityCoverage:   SenderIdentityCoverage{Source: SenderIdentityCoverageSourceConfigured, State: SenderIdentityCoverageStateConfigured},
			DirectOpsSupported: profile.Enabled && profile.IMAP != nil && profile.SMTP != nil, DirectOpsReason: DirectOpsReasonBindingHosts,
			State: "ok", Linux: &LinuxAccountState{Revision: profile.Revision, Enabled: profile.Enabled,
				CredentialBackend: profile.CredentialBackend, Readiness: profile.Readiness, AmbiguousSenderAliases: ambiguous,
				RetirementRevisions: profile.RetirementRevisions()}})
	}
	return listing, nil
}
