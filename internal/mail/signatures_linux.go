//go:build linux

package mail

import (
	"context"
	"errors"
	"os"

	"mailcli/internal/accounts"
	"mailcli/internal/statepaths"
)

func (s *Service) linuxSignatureAccountCatalog(ctx context.Context) ([]signatureAccountInfo, bool, error) {
	// Isolated draft-root tests with no gateway avoid reading host XDG account state.
	if s != nil && s.draftRoot != "" {
		return nil, false, nil
	}
	paths, err := statepaths.Default()
	if err != nil {
		return nil, false, nil
	}
	store := accounts.NewStore(paths)
	catalog, err := store.Load(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if len(catalog.Accounts) == 0 {
		return nil, false, nil
	}
	result := make([]signatureAccountInfo, 0, len(catalog.Accounts))
	for _, profile := range catalog.Accounts {
		identities := make([]string, 0, 1+len(profile.SenderAliases))
		seen := make(map[string]struct{}, 1+len(profile.SenderAliases))
		for _, raw := range append([]string{profile.PrimarySender}, profile.SenderAliases...) {
			normalized, normErr := normalizeDraftSenderAddress(raw)
			if normErr != nil {
				continue
			}
			if _, exists := seen[normalized]; exists {
				continue
			}
			seen[normalized] = struct{}{}
			identities = append(identities, normalized)
		}
		result = append(result, signatureAccountInfo{
			accountID:  profile.ID,
			disabled:   !profile.Enabled,
			identities: identities,
		})
	}
	return result, true, nil
}
