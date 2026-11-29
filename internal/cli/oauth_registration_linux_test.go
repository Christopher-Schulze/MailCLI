package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mailcli/internal/mailoauth"
	"mailcli/internal/statepaths"
)

func TestLinuxOAuthRegistrationUsesTheSelectedPublicClient(t *testing.T) {
	google, microsoft, directory := linuxGoogleOAuthClientID, linuxMicrosoftOAuthClientID, linuxMicrosoftOAuthDirectory
	t.Cleanup(func() {
		linuxGoogleOAuthClientID, linuxMicrosoftOAuthClientID, linuxMicrosoftOAuthDirectory = google, microsoft, directory
	})
	linuxGoogleOAuthClientID = "packaged-fixture.apps.googleusercontent.com"
	linuxMicrosoftOAuthClientID = "11111111-1111-4111-8111-111111111111"
	linuxMicrosoftOAuthDirectory = "organizations"
	for _, test := range []struct {
		name, document, id, issuer string
		provider                   mailoauth.ProviderName
		public, invalid            bool
	}{
		{name: "linked Google", provider: mailoauth.Google, id: linuxGoogleOAuthClientID, issuer: "https://accounts.google.com"},
		{name: "linked Microsoft", provider: mailoauth.Microsoft, id: linuxMicrosoftOAuthClientID, issuer: "https://login.microsoftonline.com/organizations"},
		{name: "owner Google override", provider: mailoauth.Google, document: `{"schema_version":1,"google":{"client_id":"owner-fixture.apps.googleusercontent.com"}}`,
			id: "owner-fixture.apps.googleusercontent.com", issuer: "https://accounts.google.com"},
		{name: "owner Microsoft tenant and client", provider: mailoauth.Microsoft, document: `{"schema_version":1,"microsoft":{"client_id":"22222222-2222-4222-8222-222222222222","directory":"consumers"}}`,
			id: "22222222-2222-4222-8222-222222222222", issuer: "https://login.microsoftonline.com/consumers"},
		{name: "unselected registration leaves linked client available", provider: mailoauth.Google, document: `{"schema_version":1,"microsoft":{"client_id":"22222222-2222-4222-8222-222222222222"}}`,
			id: linuxGoogleOAuthClientID, issuer: "https://accounts.google.com"},
		{name: "invalid explicit client never falls back", provider: mailoauth.Google, document: `{"schema_version":1,"google":{"client_id":".apps.googleusercontent.com"}}`, invalid: true},
		{name: "invalid explicit tenant never falls back", provider: mailoauth.Microsoft, document: `{"schema_version":1,"microsoft":{"client_id":"22222222-2222-4222-8222-222222222222","directory":"https://fixture.invalid"}}`, invalid: true},
		{name: "invalid version", provider: mailoauth.Google, document: `{"schema_version":2}`, invalid: true},
		{name: "unexpected credential field", provider: mailoauth.Google, document: `{"schema_version":1,"google":{"client_secret":"fixture-hidden"}}`, invalid: true},
		{name: "public document", provider: mailoauth.Google, document: `{"schema_version":1}`, public: true, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := filepath.Join(t.TempDir(), "config")
			if err := os.Mkdir(config, 0o700); err != nil {
				t.Fatal(err)
			}
			if test.document != "" {
				path := filepath.Join(config, linuxOAuthRegistrationName)
				if err := os.WriteFile(path, []byte(test.document), 0o600); err != nil {
					t.Fatal(err)
				}
				if test.public {
					if err := os.Chmod(path, 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			provider, err := newLinuxOAuthProvider(t.Context(), statepaths.Paths{Config: config}, test.provider, true, false)
			if test.invalid {
				var failure *mailoauth.Error
				if !errors.As(err, &failure) || failure.Code != mailoauth.CodeRegistrationUnavailable || strings.Contains(err.Error(), "fixture-hidden") {
					t.Fatalf("invalid registration returned unqualified or exposed evidence: %v", err)
				}
				return
			}
			if err != nil || provider.ClientID() != test.id || provider.Issuer() != test.issuer {
				t.Fatalf("registration selected the wrong client or authority: %v", err)
			}
		})
	}
}

func TestLinuxOAuthRegistrationFailureStopsBeforeChallenge(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	paths, err := statepaths.Default()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(paths.Config, linuxOAuthRegistrationName)
	if err := os.WriteFile(path, []byte(`{"schema_version":1,"google":{"client_id":"invalid"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), nil, []string{"accounts", "authorize", "--address", "reader@gmail.com", "--json", "--show-challenge"}, &stdout, &stderr)
	var response envelope
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if code == 0 || response.OK || response.Error == nil || response.Error.Code != mailoauth.CodeRegistrationUnavailable ||
		response.Error.Guidance == nil || !strings.Contains(response.Error.Guidance.Recovery.Instruction, linuxOAuthRegistrationName) || stderr.Len() != 0 {
		t.Fatal("invalid private registration did not stop before the challenge")
	}
	if entries, err := os.ReadDir(paths.Config); err != nil || len(entries) != 1 || entries[0].Name() != linuxOAuthRegistrationName {
		t.Fatal("invalid registration touched account state")
	}
	if _, err := os.Stat(paths.Data); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalid registration touched credential state")
	}
}

func TestLinuxOAuthChallengeStreamsBeforeJSONCompletion(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "")
	var output bytes.Buffer
	diagnostics := &commandDiagnosticBuffer{processOutput: &output}
	const address = "https://fixture.invalid/authorize?state=synthetic-challenge"
	if err := presentLinuxOAuthChallenge(t.Context(), mailoauth.Challenge{URL: address}, false, diagnostics); err != nil {
		t.Fatal(err)
	}
	if output.String() != "Open "+address+"\n" || diagnostics.Len() != 0 {
		t.Fatal("the OAuth challenge was buffered with response diagnostics")
	}
}
