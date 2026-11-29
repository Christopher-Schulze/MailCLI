package cli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"

	"mailcli/internal/mailoauth"
	"mailcli/internal/privatefile"
	"mailcli/internal/statepaths"
)

const linuxOAuthRegistrationName = "oauth-registrations.json"

type linuxOAuthRegistrations struct {
	SchemaVersion int `json:"schema_version"`
	Google        *struct {
		ClientID string `json:"client_id"`
	} `json:"google"`
	Microsoft *struct {
		ClientID  string `json:"client_id"`
		Directory string `json:"directory"`
	} `json:"microsoft"`
}

func newLinuxOAuthProvider(ctx context.Context, paths statepaths.Paths, name mailoauth.ProviderName, imap, smtp bool) (mailoauth.Provider, error) {
	registration := mailoauth.Registration{ClientID: linuxGoogleOAuthClientID}
	if name == mailoauth.Microsoft {
		registration = mailoauth.Registration{ClientID: linuxMicrosoftOAuthClientID, Directory: linuxMicrosoftOAuthDirectory}
	}
	contents, err := privatefile.Read(ctx, paths.Config, linuxOAuthRegistrationName, 16<<10)
	if errors.Is(err, os.ErrNotExist) {
		return mailoauth.New(name, registration, imap, smtp)
	}
	if ctx.Err() != nil {
		return mailoauth.Provider{}, ctx.Err()
	}
	var overrides linuxOAuthRegistrations
	if err != nil || json.Unmarshal(contents, &overrides, json.RejectUnknownMembers(true)) != nil || overrides.SchemaVersion != 1 {
		return mailoauth.Provider{}, &mailoauth.Error{Code: mailoauth.CodeRegistrationUnavailable,
			Message: "check the private schema_version 1 " + linuxOAuthRegistrationName + " document"}
	}
	switch name {
	case mailoauth.Google:
		if overrides.Google != nil {
			registration.ClientID = overrides.Google.ClientID
		}
	case mailoauth.Microsoft:
		if overrides.Microsoft != nil {
			registration = mailoauth.Registration{ClientID: overrides.Microsoft.ClientID, Directory: overrides.Microsoft.Directory}
		}
	}
	return mailoauth.New(name, registration, imap, smtp)
}
