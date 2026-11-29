package accounts

import "slices"

// CredentialRetirement records obsolete authenticated bindings, including the
// complete set of endpoints belonging to each retired slot. It stores no keys.
type CredentialRetirement struct {
	Revision uint64            `json:"revision"`
	Backend  CredentialBackend `json:"backend"`
	Vault    *VaultSettings    `json:"vault,omitempty"`
	IMAP     *Endpoint         `json:"imap,omitempty"`
	SMTP     *Endpoint         `json:"smtp,omitempty"`
}

func (retirement CredentialRetirement) PreviousProfile(current Account) Account {
	current.Revision = retirement.Revision
	current.CredentialBackend, current.Vault = retirement.Backend, retirement.Vault
	current.IMAP, current.SMTP = retirement.IMAP, retirement.SMTP
	current.Enabled, current.Readiness, current.CredentialRetirements = true, nil, nil
	return current
}

func (account Account) RetirementRevisions() []uint64 {
	if len(account.CredentialRetirements) == 0 {
		return nil
	}
	revisions := make([]uint64, len(account.CredentialRetirements))
	for index, retirement := range account.CredentialRetirements {
		revisions[index] = retirement.Revision
	}
	return revisions
}

func validateCredentialRetirements(account Account) error {
	var previousRevision uint64
	for _, retirement := range account.CredentialRetirements {
		if retirement.Revision <= previousRevision || retirement.Revision >= account.Revision || retirement.Backend == "" {
			return invalid("invalid credential retirement revision or backend")
		}
		previousRevision = retirement.Revision
		previous, err := Normalize(retirement.PreviousProfile(account))
		if err != nil {
			return err
		}
		active := []*Endpoint{account.IMAP, account.SMTP}
		for _, endpoint := range []*Endpoint{previous.IMAP, previous.SMTP} {
			if endpoint != nil && account.Enabled && sameCredentialNamespace(account, previous) && slices.ContainsFunc(active, func(current *Endpoint) bool {
				return current != nil && current.CredentialID == endpoint.CredentialID
			}) {
				return invalid("active credential cannot be retired")
			}
		}
	}
	return nil
}

func sameCredentialNamespace(left, right Account) bool {
	if left.CredentialBackend != right.CredentialBackend {
		return false
	}
	var leftIdentity, rightIdentity string
	if left.Vault != nil {
		leftIdentity = left.Vault.IdentityID
	}
	if right.Vault != nil {
		rightIdentity = right.Vault.IdentityID
	}
	return leftIdentity == rightIdentity
}
